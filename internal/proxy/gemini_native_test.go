// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/logx"
)

// gemini 原生直通（spec gemini-native-passthrough §5.1/§5.2 S1）的验收用例：
// A1（非流式字节直通）、A2（两种编码）、A3（用量落账）、A4（无合成终态 + 帧序列
// 精确比对）、A5（凭据与 URL）、A11（身份零漂移 + 车道字段）、A12（车道优先级）。
//
// 夹具分工：上游桩用 chat_gemini_test.go 的 `geminiNativeUpstream`（记录 path/
// query/headers/body 并回 gemini 形态响应）；客户端面用既有的
// `newConvertedTestProxy*`（模板 supported_formats 决定直连 / 转换车道）。

// geminiNativeReply 非流式上游响应体（A1 逐字节比对）。用量口径见 A3：
// prompt 10（gross）+ cached 3 ⇒ 净额 7；candidates 4 + thoughts 2 ⇒ 输出 6。
const geminiNativeReply = `{"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":3,"candidatesTokenCount":4,"thoughtsTokenCount":2,"totalTokenCount":16},"modelVersion":"gemini-2.5-pro","responseId":"resp-1"}`

// geminiNativeFrames 流式上游帧（gemini 完整 GenerateContentResponse 的 JSON 体）。
// 末帧带累计 usageMetadata（与 A3 同一组数字）。
var geminiNativeFrames = []string{
	`{"candidates":[{"content":{"parts":[{"text":"he"}],"role":"model"},"index":0}],"modelVersion":"gemini-2.5-pro","responseId":"resp-1"}`,
	`{"candidates":[{"content":{"parts":[{"text":"llo"}],"role":"model"},"index":0}],"modelVersion":"gemini-2.5-pro","responseId":"resp-1"}`,
	`{"candidates":[{"content":{"parts":[{"text":"llo"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":3,"candidatesTokenCount":4,"thoughtsTokenCount":2,"totalTokenCount":16},"modelVersion":"gemini-2.5-pro","responseId":"resp-1"}`,
}

// geminiNativeUpstreamBody 上游收到的 SSE 字节（逐帧 `data: <json>` + 空行）。
func geminiNativeUpstreamBody(frames []string) string {
	var b strings.Builder
	for _, f := range frames {
		b.WriteString("data: ")
		b.WriteString(f)
		b.WriteString("\n\n")
	}
	return b.String()
}

// geminiNativeProxy 组里只有 gemini 模板（原生直通车道）的测试代理。
func geminiNativeProxy(t *testing.T, upstream string, logs *captureLogStore) *Proxy {
	t.Helper()
	var ins usage.LogInserter = noopLogStore{}
	if logs != nil {
		ins = logs
	}
	return newConvertedTestProxyLogs(t, upstream, []domain.RequestFormat{domain.FormatGemini}, nil, ins, 30*time.Second)
}

// A1 + A5（非流式）+ A3（非流式用量）：出网体除 model 外零改动（model 不出现在
// 出网体内）、响应字节与上游逐字节相同、凭据只走 `x-goog-api-key`、URL 无 `key=`。
func TestGeminiNativeNonStreamBytePassthrough(t *testing.T) {
	up := &geminiNativeUpstream{reply: []byte(geminiNativeReply)}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := geminiNativeProxy(t, srv.URL, store)

	// 客户端体里**没有** model（模型在 URL），故「除 model 外零改动」= 出网体与
	// 客户端体逐字节相同。
	const clientBody = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"temperature":0.25,"topP":0.9}}`
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(clientBody))
	req.Header.Set("X-Goog-Api-Key", "ck-1") // A5：客户端凭据来自 google 头
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	// A1：上游字节原样写出（不重新序列化、不改写 modelVersion）。
	require.Equal(t, geminiNativeReply, rec.Body.String(), "响应必须与上游字节逐字节相同")
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	path, query, hdr, out := up.captured(t)
	require.Equal(t, "/v1beta/models/gemini-2.5-pro:generateContent", path, "模型在 URL、非流式动作")
	require.Empty(t, query, "非流式不得带 alt=sse")
	require.NotContains(t, query, "key=", "A5：凭据只在头，URL 不带 key")
	require.Equal(t, clientBody, string(out), "A1：出网体除 model 外零改动（model 恒不出现在出网体内）")
	require.False(t, gjson.GetBytes(out, "model").Exists(), "A5：出网体不得含 model（模型在 URL）")
	require.False(t, gjson.GetBytes(out, "stream").Exists(), "A5：出网体不得含 stream")
	require.Equal(t, "sk-upstream", hdr.Get("X-Goog-Api-Key"), "A5：凭据头 x-goog-api-key == cred（原值）")
	require.Empty(t, hdr.Get("Authorization"), "A5：不得同时发 Authorization")
	require.Empty(t, hdr.Values("X-Goog-Api-Key")[1:], "A5：客户端 X-Goog-Api-Key 不得残留（只有一个凭据头）")

	// A3（非流式）：净额输入 7（10-3）、输出 6（4 candidates + 2 thoughts）、
	// 缓存读 3、total = gross 输入 + 输出 = 16、format = gemini（客户端协议）。
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1, "计费落账恰一次")
	lg := store.logs[0]
	require.Equal(t, int64(7), lg.InputTokens, "净额输入 = prompt - cached")
	require.Equal(t, int64(6), lg.OutputTokens, "输出含 thoughtsTokenCount")
	require.Equal(t, int64(3), lg.CacheReadTokens)
	require.Equal(t, int64(16), lg.TotalTokens, "total = gross 输入 + 输出")
	require.Equal(t, domain.FormatGemini, lg.Format, "usage_logs.format = 客户端协议")
	require.Equal(t, "gemini-2.5-pro", lg.Model)
	require.Equal(t, http.StatusOK, lg.StatusCode)
}

func TestGeminiNativeNoEnvelopeRewrite(t *testing.T) {
	body := []byte(`{ "contents": [{"parts":[{"text":"` + strings.Repeat("a", 1<<20) + `"}]}], "nested":{"model":"x","stream":true} }`)
	fp := formatParams{Model: "client-model", Stream: geminiStreamParam(false)}
	w := httptest.NewRecorder()
	model, stream, raw, ok := (&Proxy{}).readGeminiFormatBody(body, fp, w)
	require.True(t, ok)
	require.Equal(t, fp.Model, model)
	require.False(t, stream)
	require.Same(t, &body[0], &raw[0], "原生请求不注入模型")
	require.Same(t, &body[0], &stripGeminiEnvelope(raw)[0], "无顶层信封时不复制请求体")
}

func BenchmarkGeminiNativePrep1M(b *testing.B) {
	body := []byte(`{"contents":[{"parts":[{"text":"` + strings.Repeat("a", 1<<20) + `"}]}]}`)
	fp := formatParams{Model: "gemini", Stream: geminiStreamParam(false)}
	w := httptest.NewRecorder()
	p := &Proxy{}
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, raw, ok := p.readGeminiFormatBody(body, fp, w)
		if !ok || len(stripGeminiEnvelope(raw)) != len(body) {
			b.Fatal("native body changed")
		}
	}
}

func TestGeminiConversionURLModelIsString(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/123:generateContent", `{"model":123,"contents":[{"parts":[{"text":"hi"}]}]}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, _, out := up.last(t)
	require.Equal(t, `"123"`, gjson.GetBytes(out, "model").Raw)
}

func TestGeminiNativeURLMappingAndPatch(t *testing.T) {
	up := &geminiNativeUpstream{reply: []byte(geminiNativeReply)}
	srv := up.srv(t)
	defer srv.Close()
	tpl := customPatchTpl(t, 1, srv.URL, []domain.RequestFormat{domain.FormatGemini}, `{"formats":{"gemini":{"set":{"model":"from-patch","stream":true,"custom_flag":"on"}}}}`)
	tpl.ModelMapping = map[string]domain.ModelMappingEntry{"gpt-4o": {MappedModel: "gemini-2.5-pro", Mode: domain.ModelMappingModeImplicit}}
	store := &captureLogStore{}
	p := newPatchProxy(t, tpl, nil, nil, store, "", nil)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gpt-4o:generateContent", `{"model":"wrong","stream":true,"contents":[],"nested":{"model":"inner","stream":true}}`))
	require.NoError(t, p.rec.Close(t.Context()))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	path, _, _, raw := up.captured(t)
	require.Equal(t, "/v1beta/models/gemini-2.5-pro:generateContent", path)
	require.JSONEq(t, `{"contents":[],"nested":{"model":"inner","stream":true},"custom_flag":"on"}`, string(raw))
	require.Equal(t, geminiNativeReply, rec.Body.String(), "原生响应不得改写 modelVersion")
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "gpt-4o", store.logs[0].Model)
}

// A2（`?alt=sse`）+ A4（帧序列精确比对）+ A3（流式用量）：上游收到 `alt=sse`；
// 客户端拿到**恰好**上游 payload 的 `data:` 帧序列（无合成终态帧、无 keepalive）。
func TestGeminiNativeStreamSSEEncoding(t *testing.T) {
	up := &geminiNativeUpstream{frames: append([]string(nil), geminiNativeFrames...)}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := geminiNativeProxy(t, srv.URL, store)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, query, hdr, out := up.captured(t)
	require.Equal(t, "alt=sse", query, "A2：上游恒 alt=sse")
	require.Equal(t, "sk-upstream", hdr.Get("X-Goog-Api-Key"))
	require.False(t, gjson.GetBytes(out, "model").Exists(), "出网体不得含 model：%s", out)

	// A2/A4：客户端字节 == 上游帧经 `data:` 外框编码后的逐帧字节（全量比对，
	// 不是「没看到额外帧」的弱断言）——没有 Terminal 就没有任何合成帧。
	want := geminiNativeUpstreamBody(geminiNativeFrames)
	require.Equal(t, want, rec.Body.String(), "A4：帧数量与逐帧字节必须精确相等")
	require.Equal(t, len(geminiNativeFrames), strings.Count(rec.Body.String(), "data: "),
		"帧数等于上游帧数（无额外帧）")
	require.NotContains(t, rec.Body.String(), ": keepalive", "SSE 模式保活注释帧不得出现")
	require.NotContains(t, rec.Body.String(), "[DONE]", "gemini 流没有 [DONE]：不得合成")

	// A3（流式）：逐帧 presence 覆盖的累计用量。
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1, "计费落账恰一次")
	lg := store.logs[0]
	require.Equal(t, int64(7), lg.InputTokens)
	require.Equal(t, int64(6), lg.OutputTokens)
	require.Equal(t, int64(3), lg.CacheReadTokens)
	require.Equal(t, int64(16), lg.TotalTokens)
	require.Equal(t, domain.FormatGemini, lg.Format)
}

// A2（缺省 = 官方 JSON 数组）+ A4：首 `[`、帧间 `,`、末 `]`，无 keepalive；
// 逐帧内容与上游 payload 逐字节相同（用 json.RawMessage 逐元素比对）。
func TestGeminiNativeStreamArrayEncoding(t *testing.T) {
	up := &geminiNativeUpstream{frames: append([]string(nil), geminiNativeFrames...)}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := geminiNativeProxy(t, srv.URL, store)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:streamGenerateContent", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, query, _, _ := up.captured(t)
	require.Equal(t, "alt=sse", query, "客户端缺省 JSON 数组时上游仍恒 alt=sse")
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"), "数组模式 Content-Type")

	body := rec.Body.String()
	// 帧外框唯一归属 geminiFrameWriter：`[` + join(",") + `]`，没有尾随空白。
	require.Equal(t, "["+strings.Join(geminiNativeFrames, ",")+"]", body, "A2/A4：数组模式帧序列精确相等")
	require.True(t, json.Valid(rec.Body.Bytes()), "数组模式必须是合法 JSON：%q", body)
	require.NotContains(t, body, ": keepalive", "数组模式不得有保活注释帧")
	var decoded []json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &decoded))
	require.Len(t, decoded, len(geminiNativeFrames))
	for i, f := range geminiNativeFrames {
		require.Equal(t, f, string(decoded[i]), "第 %d 帧必须与上游 payload 逐字节相同", i)
	}

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, int64(7), store.logs[0].InputTokens)
	require.Equal(t, int64(6), store.logs[0].OutputTokens)
}

func TestGeminiNativeStreamMultilineEvent(t *testing.T) {
	const data = "{\n  \"a\":1,\n\n  \"b\":2\n}"
	const event = "data: {\ndata:   \"a\":1,\ndata: \ndata:   \"b\":2\ndata: }\n\n"
	const next = "data: {\"c\":3}\n\n"
	for _, tc := range []struct{ name, query, first, want string }{
		{"sse_lf", "?alt=sse", event, event + next},
		{"sse_crlf", "?alt=sse", strings.ReplaceAll(event, "\n", "\r\n"), event + next},
		{"array", "", event, "[" + data + `,{"c":3}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := rawSSEUpstream(t, tc.first, next)
			p := geminiNativeProxy(t, up.URL, nil)
			rec := httptest.NewRecorder()
			AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:streamGenerateContent"+tc.query, geminiBody))
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, tc.want, rec.Body.String())
		})
	}
	var gw geminiFrameWriter
	require.Equal(t, event, string(gw.frame([]byte(data))))
	require.Equal(t, event, string(gw.close([]byte(data))))
	require.Equal(t, event, string(gw.errFrame([]byte(data))))
}

func TestGeminiNativeStreamComments(t *testing.T) {
	const comments = ": ping\n\n: keepalive\n\n"
	const first = `{"a": 1}`
	const interleaved = comments + "data: " + first + "\n\n" + comments + "data: " + geminiNativeReply + "\n\n" + comments
	for _, tc := range []struct {
		name, query, raw, want string
	}{
		{"array", "", interleaved, "[" + first + "," + geminiNativeReply + "]"},
		{"sse", "?alt=sse", interleaved, geminiNativeUpstreamBody([]string{first, geminiNativeReply})},
		{"comments_only", "", comments, ""},
		{"comments_only_sse", "?alt=sse", comments, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, calls := newCodexRawSSEUpstream(t, tc.raw)
			store := &captureLogStore{}
			p := geminiNativeProxy(t, up.URL, store)
			_, fc := wireObserverHarness(t, p)
			rec := httptest.NewRecorder()
			AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:streamGenerateContent"+tc.query, geminiBody))
			require.Equal(t, 1, calls.callsN())
			require.Equal(t, http.StatusOK, rec.Code)
			rows := drainLogs(t, p, store)
			require.Len(t, rows, 1)
			flow := fc.snapshot()
			require.Len(t, flow, 1)
			if tc.want == "" {
				require.Nil(t, rows[0].TTFTMS, "注释不产生首帧时间")
				require.Nil(t, flow[0].Timing.TTFTMS)
			} else {
				require.NotNil(t, rows[0].TTFTMS)
				require.EqualValues(t, 16, rows[0].TotalTokens)
			}
			require.Equal(t, tc.want, rec.Body.String())
		})
	}
}

// A4 边界：**零帧**的干净 EOF 不得产出孤立括号（`[]` / 落单的 `[` 或 `]`）。
// 这是「`]` 由 closeArrayIfNeeded 补写、并以 g.open 为门」的可执行证据。
func TestGeminiNativeStreamZeroFramesNoLoneBracket(t *testing.T) {
	up := &geminiNativeUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	p := geminiNativeProxy(t, srv.URL, nil)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:streamGenerateContent", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := rec.Body.String()
	require.Empty(t, body, "零帧数组模式：既没有 `[` 也没有 `]`（不产孤立括号）：%q", body)
	require.NotContains(t, body, "[")
	require.NotContains(t, body, "]")
}

// A5：客户端凭据归一（`x-goog-api-key` / `?key=` 两种来源）后不得把网关 key 或
// `X-Goog-Api-Key` 透给上游；出站凭据恒为模板/账号凭据，URL 不带 `key=`。
func TestGeminiNativeCredentialHeaders(t *testing.T) {
	cases := []struct {
		name   string
		path   string
		mutate func(*http.Request)
	}{
		{name: "x_goog_api_key", path: "/v1beta/models/gemini-2.5-pro:generateContent", mutate: func(r *http.Request) {
			r.Header.Set("X-Goog-Api-Key", "ck-1")
		}},
		{name: "query_key", path: "/v1beta/models/gemini-2.5-pro:generateContent?key=ck-1", mutate: func(r *http.Request) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := &geminiNativeUpstream{reply: []byte(geminiNativeReply)}
			srv := up.srv(t)
			defer srv.Close()
			p := geminiNativeProxy(t, srv.URL, nil)

			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(geminiBody))
			req.Header.Del("Authorization")
			tc.mutate(req)
			rec := httptest.NewRecorder()
			AIRouter(p).ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			path, query, hdr, _ := up.captured(t)
			require.Equal(t, "/v1beta/models/gemini-2.5-pro:generateContent", path)
			require.NotContains(t, query, "key=", "A5：出站 URL 不得带 key")
			require.NotContains(t, query, "ck-1", "A5：网关 key 不得进 URL")
			require.NotContains(t, query, "alt=sse", "非流式不得带 alt=sse")
			require.Equal(t, "sk-upstream", hdr.Get("X-Goog-Api-Key"), "出站凭据 == 模板/账号凭据")
			require.NotEqual(t, "ck-1", hdr.Get("X-Goog-Api-Key"), "A5：网关 key 不得出网")
			require.Empty(t, hdr.Get("Authorization"), "A5：gemini 上游只认 x-goog-api-key")
			require.Empty(t, hdr.Get("X-Api-Key"))
		})
	}
}

// geminiIdentityWant 一个目标格式在 BASE 上的编译身份（RouteClassID 的 hex /
// QualityClassID 的 hex / CallerCategory）——**冻结字面量**，由 BASE（`f88e4ac9`）
// 的 `formatSpecs` + `domain.RouteClassID`/`QualityClassID` 产出。
//
// 两个 ID 的模型入参**不同源**（本夹具下的既有事实，不是本切片的取舍）：
// RouteClassID 取**发布桶**的模型（默认桶 `""`，故与请求模型无关）；QualityClassID
// 取候选的 mapped model（= 请求模型 `gemini-2.5-pro`，模板无 ModelMapping）。
// 表里的值就是这两条口径在本夹具下的输出，逐字节冻结。
type geminiIdentityWant struct {
	caller  string
	route   string
	quality string
}

// geminiIdentityByFormat A11 冻结表：12 个转换方向的目标格式 → BASE 身份。
// RouteClassID 不含 callerKind、QualityClassID 含（spec §5.2 事实）；表里逐项是
// BASE 值，任何漂移（改 formatSpecs / 改 domain 哈希入参 / 改编译桶模型口径）都会红。
var geminiIdentityByFormat = map[domain.RequestFormat]geminiIdentityWant{
	domain.FormatOpenAIChat: {
		caller:  "chat",
		route:   "eaa7b88d3a5c3f863a1043614328daf6fb25c50182152fa964bd037287e70a6d",
		quality: "8c02c227d7fe3699f7d621ffb6ce340eaf97b757b34de2be3b1d308105f52d01",
	},
	domain.FormatOpenAIResponses: {
		caller:  "responses",
		route:   "220d89281dd91db2fee24859b13b7e80392d9f7d878e91a9b5862f8a85535ea1",
		quality: "27dbe07ceeddf058710922b8131df7681eb12b39952815cb28c7f3a905ab53dc",
	},
	domain.FormatAnthropic: {
		caller:  "anthropic",
		route:   "54e17a514e2fcfd80a1520da4ecfd61f2ca9ab65ef16d9b88e22654a5a38ce70",
		quality: "220af7fed2069c44c1c5b6a5b9c01d88c8ae21f046db111a8885f20259ad476c",
	},
	domain.FormatGemini: {
		caller:  "converted",
		route:   "c287ce6656ea42abe72390a50e9c459552dfe41b19e78141bdbba255bd5a0a35",
		quality: "bc5e55f0f354a8777efdbce455c90c3087166cc519f51d4683868c44df39e1a5",
	},
}

// TestGeminiLaneIdentityUnchanged A11 第一半：遍历 `domain.AllProtocolConverts()`
// 的 12 个方向，逐个断言 (RouteClassID, QualityClassID, CallerCategory) 与 BASE
// 逐项相同——直通调用器的加入**不动**任何既有方向的编译身份（spec §5.2：不加新
// CallerCategory、`formatSpecs` 不改）。
//
// `［§14-E4］` 为什么是「4 行身份 × 12 方向子测试」而不是 12 行独立身份：
// `RouteClassID`/`QualityClassID` 都是 **per-format** 函数（`domain/routing.go`
// 的入参是 (groupID, clientFormat, model, opTag) / (callerKind, upstreamFormat,
// model, opTag)），12 个方向只落 4 个目标格式 ⇒ 冻结表按**目标格式**列 4 行，
// 子测试才按方向展开（12 个子测试复用 4 行）。信息量等价：任何方向的目标格式
// 换了、或哈希入参口径变了，对应行仍会红。
//
// 两条腿各有主：
//   - 计划腿（路由三元组）取 `p.selectWithPlan` 的真实预留结果（与转换回退
//     `caller.go` 的 `selectWithPlan(groupID, tgt, …)` 同一入口）；
//   - 调用器腿（记录类别与操作标签）取 `convertedOutcome`——`mergeDispatchBase`
//     保留 caller 对 CallerCategory/OperationTag 的权威，故这两个值是**逐方向**
//     可区分的（12 行各自断言），不是按目标格式去重。
func TestGeminiLaneIdentityUnchanged(t *testing.T) {
	mk := func(id int64, f domain.RequestFormat) *domain.Account {
		tpl := &domain.Template{
			ID: id, Name: string(f), BaseURL: "http://127.0.0.1:1",
			CredentialType:   credential.TypeAPIKey,
			SupportedFormats: []domain.RequestFormat{f},
		}
		return &domain.Account{
			ID: id, TemplateID: id, Template: tpl, UpstreamKey: "sk-upstream",
			Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
		}
	}
	// 四个目标格式各一个模板 ⇒ 12 方向的 `tgt` 都能选出账号。
	accs := map[int64][]*domain.Account{10: {
		mk(1, domain.FormatOpenAIChat), mk(2, domain.FormatOpenAIResponses),
		mk(3, domain.FormatAnthropic), mk(4, domain.FormatGemini),
	}}
	p := newConvertedTestProxyAccs(t, accs, nil)

	identity := api.AttemptPlanIdentity{
		RequestID: "00112233445566778899aabbccddeeff", UserID: 1,
	}
	for _, dir := range domain.AllProtocolConverts() {
		t.Run(string(dir), func(t *testing.T) {
			tgt := dir.Target()
			want, ok := geminiIdentityByFormat[tgt]
			require.True(t, ok, "方向 %s 的目标格式 %s 不在冻结表里", dir, tgt)

			sel, _, attempt, err := p.selectWithPlan(10, tgt, "gemini-2.5-pro", identity, scheduler.Execution{ApplyModelMapping: true})
			require.NoError(t, err, "目标格式必须能选出账号：%s", tgt)
			defer sel.HandleOrDetached().Release()

			require.Equal(t, want.route, attempt.RouteClassID, "%s：RouteClassID 与 BASE 不同", dir)
			require.Equal(t, want.quality, attempt.QualityClassID, "%s：QualityClassID 与 BASE 不同", dir)
			require.Equal(t, want.caller, attempt.CallerCategory, "%s：CallerCategory 与 BASE 不同", dir)

			// 调用器腿：转换车道的记录类别恒 CallerConverted，操作标签随客户端格式
			// （`convertedOpTag`）——两个值都逐方向钉住。
			opTag := convertedOpTag(dir)
			o := convertedOutcome("00112233445566778899aabbccddeeff", sel, "gemini-2.5-pro", opTag,
				AttemptTiming{}, AttemptUsage{}, ResultSuccess, 200, CommitResponseStarted, true, true, false)
			require.Equal(t, CallerConverted, o.CallerCategory, "%s：转换车道记录类别漂移", dir)
			require.Equal(t, string(opTag), string(o.OperationTag))
			require.NoError(t, o.Validate())
		})
	}
}

// A11 第二半：车道字段可检索——直通请求日志 `gemini_lane=native`、转换请求
// `gemini_lane=converted`（两个场景各自独立抓日志）。
func TestGeminiLaneLogFields(t *testing.T) {
	t.Run("native", func(t *testing.T) {
		up := &geminiNativeUpstream{reply: []byte(geminiNativeReply)}
		srv := up.srv(t)
		defer srv.Close()
		p := geminiNativeProxy(t, srv.URL, nil)
		logPath := filepath.Join(t.TempDir(), "gemini-native.log")
		logger, err := logx.New("debug", logPath)
		require.NoError(t, err)
		p.log = logger
		t.Cleanup(func() { _ = logger.Close() })

		rec := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:generateContent", geminiBody))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		raw, err := os.ReadFile(logPath)
		require.NoError(t, err)
		out := string(raw)
		require.Contains(t, out, `"gemini_lane":"native"`, "直通车道必须写 gemini_lane=native")
		require.Contains(t, out, `"gemini_action":"generate"`, "沿用既有 gemini_action 字段")
		require.NotContains(t, out, `"gemini_lane":"converted"`)
		require.NotContains(t, out, "sk-upstream", "凭据值不得进日志")
	})

	t.Run("converted", func(t *testing.T) {
		up := &geminiUpstream{}
		srv := up.srv(t)
		defer srv.Close()
		// 只有方向、没有 gemini 模板 ⇒ 选号失败后兜底走转换车道。
		p := newConvertedTestProxy(t, srv.URL, []domain.RequestFormat{domain.FormatOpenAIChat},
			[]domain.ProtocolConvert{domain.ProtocolConvertGeminiToChat})
		logPath := filepath.Join(t.TempDir(), "gemini-converted.log")
		logger, err := logx.New("debug", logPath)
		require.NoError(t, err)
		p.log = logger
		t.Cleanup(func() { _ = logger.Close() })

		rec := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:generateContent", geminiBody))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		raw, err := os.ReadFile(logPath)
		require.NoError(t, err)
		out := string(raw)
		require.Contains(t, out, `"gemini_lane":"converted"`, "转换车道必须写 gemini_lane=converted")
		require.Contains(t, out, `"gemini_action":"generate"`, "转换车道沿用既有 gemini_action 字段")
		// §14-E3 / A-M4：转换车道**只**新增 gemini_lane 一个字段。方向名不再写进
		// 日志（spec §7 授权的字段集不含它），这条断言防它被顺手加回来。
		require.NotContains(t, out, `"protocol_convert"`, "转换车道不得新增 gemini_lane 之外的日志字段")
		require.NotContains(t, out, `"gemini_lane":"native"`)
	})
}

// A12 车道优先级（spec §5.1 沿用既有「直连优先、转换只补差」）：
//
//  1. 组里**同时**有 gemini 模板与 `gemini_to_chat` 方向 ⇒ 直通胜出（上游收到的是
//     gemini 端点，**chat 上游零调用**）；
//  2. 组里**只有**方向、没有 gemini 模板 ⇒ 走转换（字节形态与 T1 一致）。
func TestGeminiLanePrecedence(t *testing.T) {
	t.Run("gemini_template_and_direction_prefers_native", func(t *testing.T) {
		// 双账号（A-I1 / 评审 A-I1）：一个模板支持 gemini（直连计划能选中它）、另一个
		// 只支持 chat（转换车道的落点）。**两组账号 + 两个上游桩**才证明得了「直通胜出」
		// ——单模板且只声明 gemini 时转换车道本就不可达（`convertedRoute` 找不到 chat
		// 账号），那样的用例等于什么都没证。
		gemUp := &geminiNativeUpstream{reply: []byte(geminiNativeReply)}
		gemSrv := gemUp.srv(t)
		defer gemSrv.Close()
		chatUp := &geminiUpstream{}
		chatSrv := chatUp.srv(t)

		mk := func(id int64, f domain.RequestFormat, base string) *domain.Account {
			tpl := &domain.Template{
				ID: id, Name: string(f), BaseURL: base,
				CredentialType:   credential.TypeAPIKey,
				SupportedFormats: []domain.RequestFormat{f},
			}
			return &domain.Account{
				ID: id, TemplateID: id, Template: tpl, UpstreamKey: "sk-upstream",
				Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
			}
		}
		accs := map[int64][]*domain.Account{10: {
			mk(1, domain.FormatGemini, gemSrv.URL),
			mk(2, domain.FormatOpenAIChat, chatSrv.URL),
		}}
		p := newConvertedTestProxyAccs(t, accs, []domain.ProtocolConvert{domain.ProtocolConvertGeminiToChat})
		// 转换车道**确实可达**（chat 模板在位 + 方向已注册）：场景 1 因此不是
		// 「转换不可达」的假绿。
		require.NotNil(t, p.convCallers[domain.ProtocolConvertGeminiToChat])

		rec := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:generateContent", geminiBody))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, geminiNativeReply, rec.Body.String(), "直通：响应字节原样（未经转换）")

		path, _, _, _ := gemUp.captured(t)
		require.Equal(t, "/v1beta/models/gemini-2.5-pro:generateContent", path,
			"有 gemini 模板 ⇒ 直通胜出（不得被方向拉去 chat 端点）")
		require.Zero(t, chatUp.callCount(), "直通胜出 ⇒ chat 侧上游一次都不该被调用")
	})

	t.Run("direction_only_falls_back_to_converted", func(t *testing.T) {
		up := &geminiUpstream{}
		srv := up.srv(t)
		defer srv.Close()
		p := newConvertedTestProxy(t, srv.URL, []domain.RequestFormat{domain.FormatOpenAIChat},
			[]domain.ProtocolConvert{domain.ProtocolConvertGeminiToChat})
		require.NotNil(t, p.callers[domain.FormatGemini], "直通调用器恒注册；本场景靠选号失败兜底")

		rec := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:generateContent", geminiBody))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		gotPath, _, out := up.last(t)
		require.Equal(t, "/v1/chat/completions", gotPath, "无 gemini 模板 ⇒ 转换车道（chat 上游）")
		require.Equal(t, "gemini-2.5-pro", gjson.GetBytes(out, "model").String(), "转换体带 model")
		// 响应是 gemini 形状（T1 的转换产物）。
		require.Equal(t, "hi", gjson.GetBytes(rec.Body.Bytes(), "candidates.0.content.parts.0.text").String())
	})
}

// --- 直通车道的错误面（A-I2 / 评审 A-I2）---

// TestGeminiNativeUpstream5xxGeminiEnvelope 上游 5xx（非流式直通）：
//
//  1. 客户端拿到 **gemini 信封**（`error.code`/`error.status`），不是上游原文、
//     也不是 OpenAI 的 `error.type` 形态；上游原文（"boom"）不透给客户端。
//  2. 落账状态是失败（`Err5xx` + 上游状态码），**不因重试被记成成功**——重试的
//     每一次都失败，耗尽行只有一行且状态非 200。
func TestGeminiNativeUpstream5xxGeminiEnvelope(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":500,"message":"boom","status":"INTERNAL"}}`))
	}))
	defer srv.Close()
	store := &captureLogStore{}
	p := geminiNativeProxy(t, srv.URL, store)
	errlog := usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, BatchSize: 64, FlushInterval: time.Hour}, store, nil)
	p.errlog = errlog

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:generateContent", geminiBody))

	// 客户端面状态由规则引擎的 seed-5xx 规则改写（502 + 统一文案），账本仍保上游
	// 事实（见下面的 StatusCode 断言）——这里只钉「非 200 + 信封自洽」。
	require.NotEqual(t, http.StatusOK, rec.Code, rec.Body.String())
	body := rec.Body.String()
	require.Equal(t, rec.Code, int(gjson.Get(body, "error.code").Int()), "gemini 信封的 code 必须与 HTTP 状态一致：%s", body)
	require.NotEmpty(t, gjson.Get(body, "error.status").String(), "google status 词表必须给出：%s", body)
	require.False(t, gjson.Get(body, "error.type").Exists(), "不得退化成 OpenAI 信封（type 键）：%s", body)
	require.NotContains(t, body, "boom", "上游错误原文不透给客户端：%s", body)
	require.Positive(t, calls, "上游确实被调用过（否则本用例证的是另一件事）")

	// 落账面：耗尽行的交付事实是 upstream_responded（首字节前失败）⇒ routeLog 判
	// 不可计费 ⇒ 只落 **err_logs**，usage_logs 零行。这就是「不重试成功」的证据：
	// 没有可计费行，且错误行的状态/类别是上游事实（500 / 5xx）。
	require.Zero(t, p.rec.Pending(), "失败尝试不得产生 usage_logs 行（不可计费）")
	require.NoError(t, errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1, "耗尽恰落一行 err_logs")
	lg := store.logs[0]
	require.Equal(t, http.StatusInternalServerError, lg.StatusCode, "落账状态 = 上游 500，不是 200（重试不得把失败记成成功）")
	require.Equal(t, domain.Err5xx, lg.ErrorType)
	require.Equal(t, domain.FormatGemini, lg.Format, "落账 format = 客户端协议")
}

// TestGeminiNativeUpstream200NonJSONVerbatim 上游 200 但响应体不是 JSON：
//
// 直通**不解析、不重序列化** ⇒ 客户端拿到的是原样字节（后端日志/计费面只关心
// 能否取到 `usageMetadata`）；取不到用量 ⇒ 一行全 0 的成功落账，且**不 panic**。
func TestGeminiNativeUpstream200NonJSONVerbatim(t *testing.T) {
	const notJSON = `<html><body>upstream says hi</body></html>`
	up := &geminiNativeUpstream{reply: []byte(notJSON)}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := geminiNativeProxy(t, srv.URL, store)

	rec := httptest.NewRecorder()
	require.NotPanics(t, func() {
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:generateContent", geminiBody))
	})

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, notJSON, rec.Body.String(), "非 JSON 响应体也原样写出（直通不解析、不重序列化）")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1, "成功尝试照常落一行（用量全 0）")
	lg := store.logs[0]
	require.Equal(t, http.StatusOK, lg.StatusCode)
	require.Zero(t, lg.InputTokens, "取不到 usageMetadata ⇒ 净输入 0")
	require.Zero(t, lg.OutputTokens)
	require.Zero(t, lg.CacheReadTokens)
	require.Zero(t, lg.TotalTokens, "gross total 同样为 0（不造数）")
}
