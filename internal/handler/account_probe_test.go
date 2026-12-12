// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/service"
)

// probeStub 同时实现 service.AccountProber 与 service.RawAccountProber（生产上
// 两者由同一个 *probe.Prober 实现）。两个方法各自计数：门禁要能分辨「本次请求
// 走的是 Probe 还是 ProbeWithRaw」。
type probeStub struct {
	calls    int
	rawCalls int
	spec     domain.ProbeSpec
	result   domain.ProbeResult
	raw      domain.ProbeRawBody
}

func (p *probeStub) Probe(_ context.Context, spec domain.ProbeSpec) domain.ProbeResult {
	p.calls++
	return p.record(spec)
}

func (p *probeStub) ProbeWithRaw(_ context.Context, spec domain.ProbeSpec) (domain.ProbeResult, domain.ProbeRawBody) {
	p.rawCalls++
	return p.record(spec), p.raw
}

// record 每次调用都记下最后一份 spec（两条通道各自计数，见 Probe/ProbeWithRaw）。
func (p *probeStub) record(spec domain.ProbeSpec) domain.ProbeResult {
	p.spec = spec
	res := p.result
	if res.Format == "" {
		res.Format = spec.Format
		res.RequestedModel = spec.RequestedModel
		res.UpstreamModel = spec.UpstreamModel
	}
	return res
}

// newProbeTestHandler 构造带种子模板/账号的 AdminAPI（prober 可注入 nil 验证
// 「未装配 → 500」）。rawProber 传 nil 可单独验证原文通道未装配的显形。
func newProbeTestHandler(t *testing.T, prober service.AccountProber) (*AdminAPI, *fakeStore, int64) {
	t.Helper()
	raw, _ := prober.(service.RawAccountProber)
	return newProbeTestHandlerRaw(t, prober, raw)
}

func newProbeTestHandlerRaw(t *testing.T, prober service.AccountProber, raw service.RawAccountProber) (*AdminAPI, *fakeStore, int64) {
	t.Helper()
	store := newFakeStore()
	tpl := &domain.Template{
		ID:               1,
		Name:             "probe-tpl",
		BaseURL:          "https://upstream.example",
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat},
		Models:           []string{"m1"},
	}
	store.tpls[tpl.ID] = tpl
	acc := &domain.Account{
		ID:          2,
		Name:        "probe-acc",
		TemplateID:  tpl.ID,
		UpstreamKey: "sk-http",
		Enabled:     true,
	}
	store.accs[acc.ID] = acc
	store.nextID = 3
	svc := service.New(service.Deps{
		Store: store, Scheduler: fakeSched{}, Invalidate: service.NopInvalidator{},
		Auth: &fakeKeys{}, EmailCodeStore: store, Prober: prober, RawProber: raw,
	})
	return New(svc), store, acc.ID
}

// doProbe 发一次 /accounts/{id}/test 并解出契约回执。
func doProbe(t *testing.T, api *AdminAPI, accountID int64, body string) (*httptest.ResponseRecorder, AccountTestResult) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/accounts/2/test", strings.NewReader(body))
	rec := httptest.NewRecorder()
	api.PostAccountsIdTest(rec, req, accountID)
	var got AccountTestResult
	if rec.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got), rec.Body.String())
	}
	return rec, got
}

// TestPostAccountsIdTest handler 契约：200 原样回执、400 解码/校验、404 账号
// 缺失、500 探测组件未装配。未拿到上游响应仍是 200（ok=false）。
func TestPostAccountsIdTest(t *testing.T) {
	prober := &probeStub{
		// 固定的判定面串：回执必须逐字等于它（漏搬这一行 ⇒ 控制台只能看原始响应，
		// 而规则判定拿到的却是另一份字节）。
		result: domain.ProbeResult{LatencyMS: 12, StatusCode: 200, OutputPreview: "probe-ok-preview"},
		raw: domain.ProbeRawBody{
			Bytes:       []byte(`{"choices":[{"message":{"content":"probe-ok"}}]}`),
			Encoding:    domain.ProbeRawEncodingUTF8,
			ContentType: "application/json",
		},
	}
	api, _, accID := newProbeTestHandler(t, prober)
	body := `{"model":"m1","format":"openai-chat"}`

	rec, got := doProbe(t, api, accID, body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.True(t, got.Ok)
	require.Equal(t, int64(12), got.LatencyMs)
	require.Equal(t, 200, got.HttpStatus)
	require.Nil(t, got.Error, "拿到响应且 status=200 时 error 不得填")
	require.Equal(t, "openai-chat", got.Request.Format)
	require.Equal(t, "m1", got.Request.Model)
	require.Equal(t, "m1", *got.Request.UpstreamModel)
	require.Equal(t, "probe-ok-preview", got.OutputPreview,
		"output_preview 必须逐字等于 res.OutputPreview（纯搬运，不做归一化）")
	require.False(t, got.PreviewTruncated, "res.PreviewTruncated=false ⇒ 回执位为 false")
	require.Equal(t, `{"choices":[{"message":{"content":"probe-ok"}}]}`, got.Response.Body, "原文必须逐字回执")
	require.Equal(t, int64(len(got.Response.Body)), got.Response.Bytes)
	require.Equal(t, AccountTestResponseEncoding(domain.ProbeRawEncodingUTF8), got.Response.Encoding)
	require.False(t, got.Response.Truncated)
	require.Equal(t, "application/json", *got.Response.ContentType)
	require.Equal(t, 1, prober.rawCalls, "/test 必须走原文通道")
	require.Zero(t, prober.calls, "/test 不得走不携带原文的 Probe（否则拿不到 body）")
	require.Equal(t, "sk-http", prober.spec.Credential)
	require.Equal(t, int64(1), prober.spec.TemplateID)

	// preview_truncated 必须同步 res.PreviewTruncated（置位方向也要钉住：
	// 恒 false 的实现能过上面那条，过不了这条）。它**不是** response.truncated：
	// 此处 raw.Truncated 仍为 false，body 位不得跟着变。
	prober.result = domain.ProbeResult{
		StatusCode: 200, OutputPreview: "probe-truncated-preview", PreviewTruncated: true,
	}
	rec, got = doProbe(t, api, accID, body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "probe-truncated-preview", got.OutputPreview)
	require.True(t, got.PreviewTruncated, "preview_truncated 必须同步 res.PreviewTruncated")
	require.False(t, got.Response.Truncated, "preview 位不得泄漏成 response.truncated（body 上限位）")

	// 上游 4xx：ok=true（拿到了响应）、http_status 真实、error **不填**——真实
	// 状态已在 http_status，重复报错会误导。原文仍是错误体原样。
	prober.result = domain.ProbeResult{StatusCode: 429, Error: domain.ProbeErrorUpstreamRateLimit}
	prober.raw = domain.ProbeRawBody{Bytes: []byte(`{"error":{"type":"rate_limit"}}`), Encoding: domain.ProbeRawEncodingUTF8}
	rec, got = doProbe(t, api, accID, body)
	require.Equal(t, http.StatusOK, rec.Code)
	require.True(t, got.Ok)
	require.Equal(t, 429, got.HttpStatus)
	require.Nil(t, got.Error, "status != 200 时 error 必须为空（真实状态在 http_status）")
	require.Equal(t, `{"error":{"type":"rate_limit"}}`, got.Response.Body, "非 200 的错误体同样是原文")

	// 传输层失败：ok=false、http_status=0、error 非空、body=""（不是 null）。
	prober.result = domain.ProbeResult{StatusCode: 0, Error: domain.ProbeErrorTimedOut}
	prober.raw = domain.ProbeRawBody{}
	rec, got = doProbe(t, api, accID, body)
	require.Equal(t, http.StatusOK, rec.Code)
	require.False(t, got.Ok)
	require.Zero(t, got.HttpStatus)
	require.Equal(t, domain.ProbeErrorTimedOut, *got.Error)
	require.Equal(t, "", got.Response.Body, "空响应体必须是 \"\" 而不是 null")
	require.Zero(t, got.Response.Bytes)
	require.Nil(t, got.Response.ContentType, "没有响应就没有 content_type")
	var rawWire map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rawWire))
	respWire := rawWire["response"].(map[string]any)
	require.Contains(t, respWire, "body", "body 字段必须存在")
	require.Equal(t, "", respWire["body"])

	// 解码失败（未知字段 / 非法 JSON）→ 400。
	for _, bad := range []string{`{"model":"m1","format":"openai-chat","url":"http://evil"}`, `{`} {
		req := httptest.NewRequest(http.MethodPost, "/accounts/2/test", strings.NewReader(bad))
		rec := httptest.NewRecorder()
		api.PostAccountsIdTest(rec, req, accID)
		require.Equal(t, http.StatusBadRequest, rec.Code, bad)
	}

	// 服务层校验失败 → 400。
	rec, _ = doProbe(t, api, accID, `{"model":"","format":"openai-chat"}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)

	// 账号缺失 → 404。
	rec, _ = doProbe(t, api, 999, body)
	require.Equal(t, http.StatusNotFound, rec.Code)

	// Prober 未装配 → 500（装配错误显形，不降级 503）。
	nilAPI, _, nilAccID := newProbeTestHandler(t, nil)
	rec, _ = doProbe(t, nilAPI, nilAccID, body)
	require.Equal(t, http.StatusInternalServerError, rec.Code)

	// 只有 RawProber 未装配 → 同样 500：不许返回空 body 的「成功」回执
	// （TestProbeAccountRawRequiresRawProber 的 handler 侧孪生断言）。
	halfAPI, _, halfAccID := newProbeTestHandlerRaw(t, prober, nil)
	rec, _ = doProbe(t, halfAPI, halfAccID, body)
	require.Equal(t, http.StatusInternalServerError, rec.Code,
		"原文通道未装配必须显形为 500，不得静默返回空 body")
}

// TestAccountTestResponseEchoesBase64 图片族（encoding=base64）在服务端完成
// base64：解码后必须逐字节等于上游原文；bytes 是**编码前**的字节数。
func TestAccountTestResponseEchoesBase64(t *testing.T) {
	upstream := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 0x4a, 0x46}
	prober := &probeStub{
		result: domain.ProbeResult{StatusCode: 200},
		raw:    domain.ProbeRawBody{Bytes: upstream, Encoding: domain.ProbeRawEncodingBase64, ContentType: "image/jpeg"},
	}
	api, _, accID := newProbeTestHandler(t, prober)
	rec, got := doProbe(t, api, accID, `{"model":"m1","format":"openai-chat"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, AccountTestResponseEncoding(domain.ProbeRawEncodingBase64), got.Response.Encoding)
	require.Equal(t, int64(len(upstream)), got.Response.Bytes, "bytes 必须是编码前的原始字节数")
	decoded, err := base64.StdEncoding.DecodeString(got.Response.Body)
	require.NoError(t, err)
	require.Equal(t, upstream, decoded, "解码后必须逐字节等于上游原文")
}

// TestProbeTruncatedIsBodyBitNotPreviewBit response.truncated 是 **body 上限位**，
// 与 ProbeResult.PreviewTruncated（64 KiB preview 截断）是两个不同的位：两个方向
// 都必须独立回执，且**互不派生**。
//
// 变异守卫：把 response.truncated 接到 PreviewTruncated（或反过来）时本用例红
// （preview 被截断而 body 完整会被误报成「原文被截断」，反之亦然）。
func TestProbeTruncatedIsBodyBitNotPreviewBit(t *testing.T) {
	prober := &probeStub{
		// body 完整（未截断），但 preview 被 64 KiB 截断。
		result: domain.ProbeResult{StatusCode: 200, PreviewTruncated: true, OutputPreview: "x"},
		raw:    domain.ProbeRawBody{Bytes: []byte(`{"ok":1}`), Encoding: domain.ProbeRawEncodingUTF8, Truncated: false},
	}
	api, _, accID := newProbeTestHandler(t, prober)
	_, got := doProbe(t, api, accID, `{"model":"m1","format":"openai-chat"}`)
	require.False(t, got.Response.Truncated,
		"PreviewTruncated（64 KiB preview 位）不得泄漏成 response.truncated（body 上限位）")
	require.True(t, got.PreviewTruncated, "preview 位必须如实回执（同一帧里两个位各自独立）")
	require.Equal(t, "x", got.OutputPreview)

	// 反向：body 真的被上限丢弃时 truncated 必须置位，而 preview 位仍取 res——
	// 两个位既不能互相派生，也不能互相覆盖。
	prober.result = domain.ProbeResult{StatusCode: 200, PreviewTruncated: false, OutputPreview: "y"}
	prober.raw = domain.ProbeRawBody{Truncated: true, Encoding: domain.ProbeRawEncodingUTF8}
	_, got = doProbe(t, api, accID, `{"model":"m1","format":"openai-chat"}`)
	require.True(t, got.Response.Truncated, "body 上限截断必须如实置位")
	require.False(t, got.PreviewTruncated, "body 位不得泄漏成 preview 位")
	require.Equal(t, "y", got.OutputPreview)
}

// TestProbeRawBodyNotInProbeResult domain.ProbeResult 不得出现任何 body 承载字段：
// 它仍是规则引擎消费的白名单对象，原文只能走 ProbeRawBody。
func TestProbeRawBodyNotInProbeResult(t *testing.T) {
	typ := reflect.TypeOf(domain.ProbeResult{})
	for i := 0; i < typ.NumField(); i++ {
		name := strings.ToLower(typ.Field(i).Name)
		require.NotContains(t, name, "body",
			"ProbeResult 不得有 body 字段（原文走 ProbeRawBody；规则白名单契约）")
		require.NotContains(t, name, "raw",
			"ProbeResult 不得有 raw 字段（原文走 ProbeRawBody；规则白名单契约）")
	}
	// 原文对象本身必须存在且带齐契约需要的四个事实。
	rawTyp := reflect.TypeOf(domain.ProbeRawBody{})
	for _, f := range []string{"Bytes", "Encoding", "Truncated", "ContentType"} {
		_, ok := rawTyp.FieldByName(f)
		require.True(t, ok, "ProbeRawBody 缺字段 %s", f)
	}
}

// TestProbeSupplierSurfacePassthrough supplier surface 与管理面同一实现（同一
// 组 component/同一 service 路径）。
func TestProbeSupplierSurfacePassthrough(t *testing.T) {
	prober := &probeStub{result: domain.ProbeResult{StatusCode: 200}}
	api, store, accID := newProbeTestHandler(t, prober)
	surface := supplierSurface{api: api}
	store.accs[accID].SupplierUserID = 42

	req := httptest.NewRequest(http.MethodPost, "/api/user/supplier/accounts/2/test", strings.NewReader(`{"model":"m1","format":"openai-chat"}`))
	req = req.WithContext(domain.WithAccountScope(req.Context(), domain.SupplierAccountScope(42)))
	rec := httptest.NewRecorder()
	surface.PostSupplierAccountsIdTest(rec, req, accID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 1, prober.rawCalls, "供应商面复用同一 handler 实现（走原文通道）")
	require.Zero(t, prober.calls)

	// 越域（账号归属 42 ≠ 7）⇒ 404。
	store.accs[accID].SupplierUserID = 7
	req = httptest.NewRequest(http.MethodPost, "/api/user/supplier/accounts/2/test", strings.NewReader(`{"model":"m1","format":"openai-chat"}`))
	req = req.WithContext(domain.WithAccountScope(req.Context(), domain.SupplierAccountScope(42)))
	rec = httptest.NewRecorder()
	surface.PostSupplierAccountsIdTest(rec, req, accID)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Equal(t, 1, prober.rawCalls)
}

// TestPostAccountsIdTestContentFields 三态 input/image_mode/image_url 的线格式
// 投影 + request 段回显：缺席/null 同义、显式空串保留给 service 判 400；回显的
// input 是**实际发出**的值（缺省已按格式填好）。
func TestPostAccountsIdTestContentFields(t *testing.T) {
	prober := &probeStub{result: domain.ProbeResult{StatusCode: 200}}
	api, store, accID := newProbeTestHandler(t, prober)
	tpl := store.tpls[1]
	tpl.SupportedFormats = append(tpl.SupportedFormats, domain.FormatOpenAIImages, domain.FormatOpenAISearch)
	tpl.FormatModels = map[domain.RequestFormat][]string{
		domain.FormatOpenAIChat:   {"m1"},
		domain.FormatOpenAIImages: {"m1"},
		domain.FormatOpenAISearch: {"m1"},
	}
	const dataURL = "data:image/png;base64,iVBORw0KGgo="

	call := func(t *testing.T, body string) (*httptest.ResponseRecorder, AccountTestResult) {
		t.Helper()
		return doProbe(t, api, accID, body)
	}

	// images generations 显式 input + mode；回显实际发出的值。
	rec, got := call(t, `{"model":"m1","format":"openai-images","input":"a cat","image_mode":"generations"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "a cat", prober.spec.Input)
	require.Equal(t, domain.ProbeImageModeGenerations, prober.spec.ImageMode)
	require.Empty(t, prober.spec.ImageURL)
	require.Equal(t, "a cat", *got.Request.Input)
	require.Equal(t, domain.ProbeImageModeGenerations, *got.Request.ImageMode)

	// 缺席/null → 格式默认值；image_mode 缺省 → generations。
	rec, got = call(t, `{"model":"m1","format":"openai-images"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, domain.ProbeDefaultInputImages, prober.spec.Input)
	require.Equal(t, domain.ProbeImageModeGenerations, prober.spec.ImageMode)
	require.Equal(t, domain.ProbeDefaultInputImages, *got.Request.Input, "回显的是实际发出的缺省 input")
	rec, _ = call(t, `{"model":"m1","format":"openai-images","input":null,"image_mode":null}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, domain.ProbeDefaultInputImages, prober.spec.Input)
	require.Equal(t, domain.ProbeImageModeGenerations, prober.spec.ImageMode)

	// 显式空串 input / image_mode → service 400（不被压成缺省）。
	rec, _ = call(t, `{"model":"m1","format":"openai-images","input":""}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), domain.ProbeErrorInputEmpty)
	rec, _ = call(t, `{"model":"m1","format":"openai-images","image_mode":""}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), domain.ProbeErrorImageModeInvalid)

	// edits：image_url 必填且原样进入 spec；回显 image_mode=edits。
	rec, got = call(t, `{"model":"m1","format":"openai-images","image_mode":"edits","image_url":"`+dataURL+`"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, domain.ProbeImageModeEdits, prober.spec.ImageMode)
	require.Equal(t, dataURL, prober.spec.ImageURL)
	require.Equal(t, domain.ProbeDefaultInputEdits, prober.spec.Input)
	require.Equal(t, domain.ProbeImageModeEdits, *got.Request.ImageMode)
	rec, _ = call(t, `{"model":"m1","format":"openai-images","image_mode":"edits"}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), domain.ProbeErrorImageURLRequired)

	// 非 images：任何非 null image_mode/image_url → 400；显式 null 视为缺省。
	rec, _ = call(t, `{"model":"m1","format":"openai-chat","image_mode":"generations"}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), domain.ProbeErrorImageModeUnexpected)
	rec, _ = call(t, `{"model":"m1","format":"openai-chat","image_url":""}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), domain.ProbeErrorImageURLInvalid)
	rec, got = call(t, `{"model":"m1","format":"openai-chat","image_mode":null,"image_url":null}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Empty(t, prober.spec.ImageMode)
	require.Nil(t, got.Request.ImageMode, "非 images 的 image_mode 回显必须是 null（不是空串）")

	// search 缺省 input 与回显。
	rec, got = call(t, `{"model":"m1","format":"openai-search"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, domain.FormatOpenAISearch, prober.spec.Format)
	require.Equal(t, domain.ProbeDefaultInputSearch, prober.spec.Input)
	require.Equal(t, "openai-search", got.Request.Format)

	// 空 body 时必须是 ""（而不是省略 / null）。
	prober.raw = domain.ProbeRawBody{}
	rec, got = call(t, `{"model":"m1","format":"openai-chat"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "", got.Response.Body)

	// ---- 判定面的失败面：output_preview 恒空、preview_truncated 恒 false ----
	//
	// 这里钉的是**安全不变量**：正文只有一个来源（res.OutputPreview），handler
	// 不得从 response.body 反推/解码。判别力由 ① 承担：它的原文**同时含错误体与
	// 可抽取正文**（`choices[0].message.content`），所以「从原文里抠正文」的实现
	// 会在 ① 红；②③ 的原文为空、④ 是 images JSON，抽不出正文（抓不到这类派生）。

	// ① 上游失败（Success=false）+ 原文同时含错误体与可抽取正文：原文照回，正文必须空。
	errBody := `{"error":{"message":"the minimum is 21"},"choices":[{"message":{"content":"leaked-from-raw-body"}}]}`
	prober.result = domain.ProbeResult{StatusCode: 500, Success: false, Error: domain.ProbeErrorUpstream}
	prober.raw = domain.ProbeRawBody{Bytes: []byte(errBody), Encoding: domain.ProbeRawEncodingUTF8}
	rec, got = call(t, `{"model":"m1","format":"openai-chat"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "", got.OutputPreview,
		"失败探测的正文必须为空：handler 不得从 response.body 反推（原文里可抽取的 leaked-from-raw-body 也不能抠出来）")
	require.False(t, got.PreviewTruncated, "失败面 preview_truncated 恒 false")
	require.Equal(t, errBody, got.Response.Body, "原文仍原样回执（诊断视图不受判定面影响）")

	// ②③④ 都由 probeStub 驱动：stub 原样返回 p.result，**不按车道分派**（`record`
	// 只读 `spec.Format`/`RequestedModel`/`UpstreamModel` 回填，不看 format/image_mode），
	// **也不施加 2/8 MiB 上限**，所以它们只覆盖 handler 的搬运，不是车道/上限的真实
	// 守卫。真实守卫在 internal/probe——按车道是：`probeStatic`（文本四格式的 2xx
	// 抽取）、`imagesRawResult`/`searchRawResult`（200-only、images 无文本投影），
	// 以及上限分支：`readLimitedBody` 溢出时**返回前 max 字节**（保留前缀而不是丢弃），
	// `probeStatic` 把该前缀带回并置 `raw.Truncated = true`；只有 `imagesRawResult`/
	// `searchRawResult` 在溢出时丢弃原文。别以为 handler 侧能拦车道或上限的回归。

	// ② 传输层失败（status_code=0）：没有任何上游响应，正文与截断位都为空。
	prober.result = domain.ProbeResult{StatusCode: 0, Success: false, Error: domain.ProbeErrorTimedOut}
	prober.raw = domain.ProbeRawBody{}
	rec, got = call(t, `{"model":"m1","format":"openai-chat"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.False(t, got.Ok)
	require.Zero(t, got.HttpStatus)
	require.Equal(t, "", got.OutputPreview, "传输层失败没有可读文本投影")
	require.False(t, got.PreviewTruncated)

	// ③ body 超限（固定文案 response exceeds 2 MiB）：同样没有正文/截断位。
	prober.result = domain.ProbeResult{StatusCode: 0, Success: false, Error: domain.ProbeErrorBodyTooLarge}
	prober.raw = domain.ProbeRawBody{}
	rec, got = call(t, `{"model":"m1","format":"openai-chat"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.False(t, got.Ok)
	require.Equal(t, domain.ProbeErrorBodyTooLarge, *got.Error)
	require.Equal(t, "", got.OutputPreview, "超限分支不写 OutputPreview ⇒ 正文必须为空")
	require.False(t, got.PreviewTruncated)

	// ④ openai-images 车道：它只有 b64 图片，OutputPreview 恒空（哪怕原文非空）。
	prober.result = domain.ProbeResult{StatusCode: 200, Success: true}
	prober.raw = domain.ProbeRawBody{
		Bytes: []byte(`{"data":[{"b64_json":"iVBORw0KGgo="}]}`), Encoding: domain.ProbeRawEncodingUTF8,
	}
	rec, got = call(t, `{"model":"m1","format":"openai-images"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "", got.OutputPreview, "images 车道没有文本投影（不得拿 b64 原文顶替）")
	require.False(t, got.PreviewTruncated)
	require.Contains(t, got.Response.Body, "b64_json", "原文仍是 images 的上游 JSON")
}

// TestPostAccountsIdTestBodyLimit 探测端点 8 MiB 上限（其他端点仍 1 MiB）：
// 2 MiB 的 input 能通过解码进入 service（400 超长），9 MiB 在解码层即 400。
func TestPostAccountsIdTestBodyLimit(t *testing.T) {
	prober := &probeStub{result: domain.ProbeResult{StatusCode: 200}}
	api, _, accID := newProbeTestHandler(t, prober)

	bigInput := strings.Repeat("a", 2<<20)
	body := `{"model":"m1","format":"openai-chat","input":"` + bigInput + `"}`
	rec, _ := doProbe(t, api, accID, body)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), domain.ProbeErrorInputTooLarge,
		"2 MiB 体必须越过 1 MiB 解码上限、进入 service 的长度校验")
	require.Zero(t, prober.rawCalls)

	hugeInput := strings.Repeat("a", 9<<20)
	body = `{"model":"m1","format":"openai-chat","input":"` + hugeInput + `"}`
	rec, _ = doProbe(t, api, accID, body)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "invalid json", "9 MiB 体必须在 8 MiB 解码上限被拒")
	require.Zero(t, prober.rawCalls)

	// trailing data 仍被 DecodeLimit 拒绝。
	rec, _ = doProbe(t, api, accID, `{"model":"m1","format":"openai-chat"} null`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "trailing")
}

// TestProbeSchemaContract OpenAPI 是探测 API 形状的唯一来源：锁定新契约的
// required/enum/nullable，并**钉住旧字段不再出现**（破坏性变更，无 legacy）。
func TestProbeSchemaContract(t *testing.T) {
	raw, err := os.ReadFile("../../openapi/openapi.yaml")
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, yaml.Unmarshal(raw, &doc))

	components := doc["components"].(map[string]any)
	schemas := components["schemas"].(map[string]any)

	requiredStrings := func(schema map[string]any) []string {
		rawList := schema["required"].([]any)
		out := make([]string, 0, len(rawList))
		for _, v := range rawList {
			out = append(out, v.(string))
		}
		return out
	}

	reqSchema := schemas["AccountTestRequest"].(map[string]any)
	reqProps := reqSchema["properties"].(map[string]any)
	require.Subset(t, requiredStrings(reqSchema), []string{"model", "format"})
	for _, field := range []string{"input", "image_mode", "image_url"} {
		prop := reqProps[field].(map[string]any)
		require.Equal(t, true, prop["nullable"], "%s 必须声明 nullable", field)
	}
	require.Equal(t, 8192, reqProps["input"].(map[string]any)["maxLength"])
	require.Equal(t, 6291456, reqProps["image_url"].(map[string]any)["maxLength"])
	require.Equal(t, []any{"generations", "edits"}, reqProps["image_mode"].(map[string]any)["enum"])
	formatEnum := reqProps["format"].(map[string]any)["enum"].([]any)
	require.Subset(t, formatEnum, []any{"openai-images", "openai-search", "gemini"})
	require.Len(t, formatEnum, 7, "探测面格式全集 = 六格式 + gemini（spec chat-to-gemini）")

	resultSchema := schemas["AccountTestResult"].(map[string]any)
	require.ElementsMatch(t,
		[]string{"ok", "latency_ms", "http_status", "output_preview", "preview_truncated", "request", "response"},
		requiredStrings(resultSchema),
		"AccountTestResult.required 必须是新契约字段（request/response 恒存在，判定面两字段恒存在）")
	resultProps := resultSchema["properties"].(map[string]any)
	require.ElementsMatch(t,
		[]string{"ok", "latency_ms", "http_status", "error", "output_preview", "preview_truncated", "request", "response"},
		keysOf(resultProps),
		"AccountTestResult 只允许新契约字段：%v", keysOf(resultProps))
	// 判定面两字段的类型是契约的一部分：`output_preview` 恒为 string（空串 = 没有
	// 可读文本投影，不是 null），`preview_truncated` 恒为 boolean。
	require.Equal(t, "string", resultProps["output_preview"].(map[string]any)["type"])
	require.Equal(t, "boolean", resultProps["preview_truncated"].(map[string]any)["type"])

	// 旧字段**全部删除**（用户裁决：契约破坏性更改，不留兼容层/deprecation）。
	//
	// 唯一的例外是 `output_preview`：它在 probe-echo-preview 里按新的判定面语义
	// **恢复**（配 `preview_truncated`），因此必须从本清单移出——但其余 7 项是
	// d4720a8 那条破坏性裁决的护栏，一个都不能顺手删。
	for _, gone := range []string{
		"success", "status_code", "format", "requested_model",
		"upstream_model", "detail", "image_previews",
	} {
		require.NotContains(t, keysOf(resultProps), gone,
			"旧字段 %q 必须彻底删除（无 legacy / 无别名 / 无 deprecated）", gone)
	}

	echoSchema := schemas["AccountTestRequestEcho"].(map[string]any)
	echoProps := echoSchema["properties"].(map[string]any)
	require.ElementsMatch(t, []string{"model", "upstream_model", "format", "input", "image_mode"}, keysOf(echoProps))
	require.Subset(t, requiredStrings(echoSchema), []string{"model", "format"})

	respSchema := schemas["AccountTestResponse"].(map[string]any)
	respProps := respSchema["properties"].(map[string]any)
	require.ElementsMatch(t, []string{"encoding", "body", "bytes", "truncated", "content_type"}, keysOf(respProps))
	require.Subset(t, requiredStrings(respSchema), []string{"encoding", "body", "bytes", "truncated"})
	require.Equal(t, []any{"utf8", "base64"}, respProps["encoding"].(map[string]any)["enum"])
	require.Equal(t, "string", respProps["body"].(map[string]any)["type"])
	require.Equal(t, "boolean", respProps["truncated"].(map[string]any)["type"])
}

// keysOf 取 schema properties 的键集合（断言形状用）。
func keysOf(props map[string]any) []string {
	out := make([]string, 0, len(props))
	for k := range props {
		out = append(out, k)
	}
	return out
}
