// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/logx"
)

// gemini `:countTokens`（spec gemini-native-passthrough §5.3/§5.6 S2 行，验收
// A6 / A7 / A10 的 countTokens 部分）。
//
// 三条不可交易的边界：
//   - 直通字节级（不注入 model、URL 带动作词、凭据只在头）；
//   - 零 usage / 零计费（`CountTokensResponse` 没有 usageMetadata，任何一行
//     usage_logs 都只能是编造的数字），但**准入面完整**（配额耗尽 429、零上游）；
//   - 直连车道不可用 + 组配了 gemini_to_* ⇒ 固定 404 + 计数键 + 零上游（不估算、
//     不转换）。

// geminiCountTokensLogLine `:countTokens` fail-closed 的**唯一**日志事实的固定片段
// （spec §14-E11：`gemini_drop ∈ {count_tokens_unsupported}`，两条入口各写一次）。
const geminiCountTokensLogLine = `"gemini_drop":"count_tokens_unsupported"`

// 两条日志的**文案**锚（`gemini_drop` 字段两侧共用，所以按 msg 计数才分得开）：
//   - `geminiCountTokensDropLogMsg`：fail-closed 唯一出口，**每客户端请求一条**；
//   - `geminiCountTokensHopLogMsg`：哨兵跳的逐跳留痕（A/B 双裁次要 2），**每跳一条**
//     ——计数语义不变（`cap_count_tokens_unsupported` 仍只在出口 +1）。
const (
	geminiCountTokensDropLogMsg = "gemini countTokens unsupported"
	geminiCountTokensHopLogMsg  = "gemini countTokens unsupported hop"
)

// countLogMsg 统计日志全文里某条 msg 的出现次数（logx 的 JSON 里 `msg` 是唯一文案锚）。
func countLogMsg(log, msg string) int { return strings.Count(log, `"msg":"`+msg+`"`) }

// captureGeminiLog 把 `p.log` 换成落临时文件的 debug logger，返回「读回全文」的闭包
// （与 `TestGeminiLaneLogFields` 同一抓日志手法：logger 同步写、请求返回即可读）。
func captureGeminiLog(t *testing.T, p *Proxy) func() string {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "gemini-counttokens.log")
	logger, err := logx.New("debug", logPath)
	require.NoError(t, err)
	p.log = logger
	t.Cleanup(func() { _ = logger.Close() })
	return func() string {
		raw, err := os.ReadFile(logPath)
		require.NoError(t, err)
		return string(raw)
	}
}

// geminiCountTokensReply 上游 CountTokensResponse：只带 discovery 承诺必出的
// `totalTokens`（§4）。
const geminiCountTokensReply = `{"totalTokens":42}`

// geminiCountTokensBody CountTokensRequest 的真实形态（contents/tools/generation
// config；**没有 model 字段**——模型在 URL）。
const geminiCountTokensBody = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingBudget":0}}}`

// callCount 上游调用次数（零上游断言用；`captured` 要求至少一次，不能表达 0）。
func (g *geminiNativeUpstream) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

// called 是否被调用过（fail-closed / 准入拒绝的零上游断言用）。
func (c *capturedUpstream) called() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.path != ""
}

// geminiCountTokensRequest countTokens 请求（`auth` 见下：bearer / goog / query）。
func geminiCountTokensRequest(t *testing.T, auth, path, body string) *http.Request {
	t.Helper()
	if path == "" {
		path = "/v1beta/models/gemini-2.5-pro:countTokens"
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	switch auth {
	case "bearer":
		req.Header.Set("Authorization", "Bearer ck-1")
	case "goog":
		// A10：gemini 客户端的官方鉴权头（normalizeGeminiAuth 归一成本仓的
		// Authorization，出站再换成模板凭据）。
		req.Header.Set("X-Goog-Api-Key", "ck-1")
	case "none":
	}
	return req
}

// TestGeminiCountTokensPassthrough A6（直通）：路径动作词 = `countTokens`、无
// `alt=sse`、URL 无 `key=`、出站凭据只在 `x-goog-api-key`、出站体与客户端体
// **逐字节相同**（不注入 model）、响应字节原样写出、零 usage 行。
func TestGeminiCountTokensPassthrough(t *testing.T) {
	up := &geminiNativeUpstream{reply: []byte(geminiCountTokensReply)}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := geminiNativeProxy(t, srv.URL, store)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "goog", "", geminiCountTokensBody))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, geminiCountTokensReply, rec.Body.String(), "响应字节原样写出（不重新序列化）")
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	path, query, hdr, out := up.captured(t)
	require.Equal(t, "/v1beta/models/gemini-2.5-pro:countTokens", path,
		"动作词必须是 countTokens（不是 generateContent：布尔编码会把第三个动作压成 non-stream）")
	require.Empty(t, query, "countTokens 不追加 alt=sse")
	require.Equal(t, "sk-upstream", hdr.Get("X-Goog-Api-Key"), "凭据走模板 key（客户端 key 不外泄）")
	require.Empty(t, hdr.Get("Authorization"), "出站不再带客户端 Authorization")
	require.Equal(t, geminiCountTokensBody, string(out), "出站体与客户端体逐字节相同")
	require.False(t, gjson.GetBytes(out, "model").Exists(), "countTokens 不注入 model（模型只在 URL）")

	// §5.5：无 usageMetadata ⇒ 零 usage 行、零计费；用完即弃（不 flush）。
	require.Zero(t, p.rec.Pending(), "countTokens 不得产生 usage_logs 行")
	require.Empty(t, store.logs)
}

// TestGeminiCountTokensAdmissionIsEnforced A6（准入面）：配额耗尽 = 429 + gemini
// 信封 + **零上游调用**；准入拒绝按既有语义落 err_logs（§5.5 的例外，非新行为）。
func TestGeminiCountTokensAdmissionIsEnforced(t *testing.T) {
	up := &geminiNativeUpstream{reply: []byte(geminiCountTokensReply)}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := geminiNativeProxy(t, srv.URL, store)

	// 准入面真实化：配额开、余额不预检（bill=nil ⇒ 快照分支不进入），配额耗尽
	// 由 key 快照值判定（与 lowbalance_test.go 的 guardPipeline 单元夹具同源）。
	meta := activeKey(1, 1, 10)
	meta.HasQuota, meta.Quota, meta.QuotaUsed = true, 100, 100
	p.auth = NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": meta}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, p.auth.Reload(context.Background()))
	p.cfg.BillingCapture = true
	errlog := usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, BatchSize: 64, FlushInterval: time.Hour}, store, nil)
	p.errlog = errlog

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))

	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	body := rec.Body.String()
	require.Equal(t, 429, int(gjson.Get(body, "error.code").Int()), "gemini 信封：%s", body)
	require.Equal(t, "RESOURCE_EXHAUSTED", gjson.Get(body, "error.status").String(), "google status 词：%s", body)
	require.Zero(t, up.callCount(), "准入拒绝必须零上游调用（它打真上游，不能绕开准入）")
	require.Zero(t, p.rec.Pending(), "准入拒绝不产生 usage 行")

	require.NoError(t, errlog.Close(context.Background()))
	require.Len(t, store.logs, 1, "准入拒绝恰一行 err_logs（§5.5 例外：既有 recordRejected 语义）")
	require.Equal(t, http.StatusTooManyRequests, store.logs[0].StatusCode)
	require.Equal(t, domain.Err429, store.logs[0].ErrorType)
	require.Equal(t, domain.FormatGemini, store.logs[0].Format)
}

// TestGeminiCountTokensConcurrencyGateRejects A6 的第二半（「限流」场景）：两级
// 并发门（key 级）也是准入面的一部分——槽占满 ⇒ 429 + `concurrency limit
// exceeded` + **零上游调用** + 零 usage 行。
//
// 用 `p.auth.Acquire` 直接抢占 key 的唯一槽（确定性屏障，不启 goroutine、不
// 睡等）：门禁被占是既成事实，随后那条请求必然在同一个门禁上被拒。
func TestGeminiCountTokensConcurrencyGateRejects(t *testing.T) {
	up := &geminiNativeUpstream{reply: []byte(geminiCountTokensReply)}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := geminiNativeProxy(t, srv.URL, store)

	meta := activeKey(1, 1, 10)
	meta.KeyMaxConc = 1
	p.auth = NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": meta}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, p.auth.Reload(context.Background()))

	level, ok := p.auth.Acquire(meta)
	require.True(t, ok, "抢占 key 的唯一并发槽")
	defer p.auth.Release(meta, level)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))

	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	require.Equal(t, "RESOURCE_EXHAUSTED", gjson.Get(rec.Body.String(), "error.status").String(), rec.Body.String())
	require.Contains(t, rec.Body.String(), "concurrency limit exceeded", "并发门拒绝文案（既有 errConcurrency）")
	require.Zero(t, up.callCount(), "并发门拒绝零上游调用")
	require.Zero(t, p.rec.Pending(), "并发门拒绝不产生 usage 行")
	require.Empty(t, store.logs, "并发门拒绝走既有 recordRejected（err_logs worker 未挂时只计数）")
}

// TestGeminiCountTokensFailClosedOnConvertedGroup A7：组里只有 `gemini_to_*`
// 方向（无 gemini 模板）⇒ 固定 404 gemini 信封 + `count_tokens_unsupported` 恰计
// 一次 + **零上游调用**（转换车道无法忠实计数，本地估算是造数）。
func TestGeminiCountTokensFailClosedOnConvertedGroup(t *testing.T) {
	up := &capturedUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	// err_logs 面也接上（B-M6）：fail-closed 是**端点能力边界**，不是"上游拒绝了
	// 一个请求"——它既不该记 usage、也不该记错误明细（没有上游参与，记一行
	// err_logs 只会让错误面统计把"客户端用错端点"算成上游故障）。
	store := &captureLogStore{}
	// 模板只支持 chat（gemini 无直连模板），组配了 gemini→chat 方向：这正是
	// generateContent 会走转换、countTokens 必须 fail-closed 的组合。
	p := newConvertedTestProxy(t, srv.URL,
		[]domain.RequestFormat{domain.FormatOpenAIChat},
		[]domain.ProtocolConvert{domain.ProtocolConvertGeminiToChat})
	errlog := usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, BatchSize: 64, FlushInterval: time.Hour}, store, nil)
	p.errlog = errlog
	readLog := captureGeminiLog(t, p)
	before := geminiCountTokensUnsupported.Load()

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))

	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.JSONEq(t,
		`{"error":{"code":404,"message":"countTokens is not supported for this protocol conversion","status":"NOT_FOUND"}}`,
		rec.Body.String(), "文案逐字固定（不带方向/模板/账号等内部信息）")
	require.Equal(t, before+1, geminiCountTokensUnsupported.Load(),
		"drop 键 count_tokens_unsupported 恰计一次（键名固定字面，客户端字节不入键）")
	require.Equal(t, 1, countLogMsg(readLog(), geminiCountTokensDropLogMsg),
		"入口①（选不出 gemini 模板）也写**恰好一行** drop 日志：两条入口的观测面对称")
	require.Zero(t, countLogMsg(readLog(), geminiCountTokensHopLogMsg),
		"入口①没有跳（选不出模板）⇒ 零哨兵跳日志")
	require.False(t, up.called(), "fail-closed 必须零上游调用")
	require.Zero(t, p.rec.Pending(), "fail-closed 不计费")
	require.NoError(t, errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Empty(t, store.logs, "fail-closed 也**不落 err_logs**：没有上游参与，端点能力边界不是上游故障")
}

// TestGeminiCountTokensFailClosedOnlyWhenDirectionConfigured A7 的反面：无 gemini
// 模板**且**无方向 ⇒ 沿用既有选号失败语义（404 选号错误，不计 fail-closed 键）
// ——「组里没配转换」不是「转换不支持」。
func TestGeminiCountTokensFailClosedOnlyWhenDirectionConfigured(t *testing.T) {
	up := &capturedUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	p := newConvertedTestProxy(t, srv.URL, []domain.RequestFormat{domain.FormatOpenAIChat}, nil)
	before := geminiCountTokensUnsupported.Load()

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))

	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Equal(t, before, geminiCountTokensUnsupported.Load(), "无方向不计 count_tokens_unsupported 键")
	require.False(t, up.called(), "零上游调用")
}

// TestGeminiCountTokensUpstreamErrorsVerbatim §5.3.4：上游非 200 —— 状态码与响应体
// **原样**透传（不重写成网关信封、不归一 502），且不落 usage。
func TestGeminiCountTokensUpstreamErrorsVerbatim(t *testing.T) {
	const upstreamErr = `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}`
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(upstreamErr))
	}))
	defer srv.Close()
	p := geminiNativeProxy(t, srv.URL, nil)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, upstreamErr, rec.Body.String(), "上游错误体原样透传（google 形状已是客户端契约）")
	require.Equal(t, 1, calls)
	require.Zero(t, p.rec.Pending(), "上游 4xx 不产生 usage 行")
}

// TestGeminiCountTokensRequestBodyGates §5.3.2 的读后处理硬门：非法 JSON ⇒ 400、
// 重复顶层敏感键 ⇒ 400、以及**空模型名 ⇒ 400**（最后一个只能直调 handler：
// chi 的 `{model}:countTokens` 段要求非空，路由层到不了这条分支）。
func TestGeminiCountTokensRequestBodyGates(t *testing.T) {
	up := &geminiNativeUpstream{reply: []byte(geminiCountTokensReply)}
	srv := up.srv(t)
	defer srv.Close()
	p := geminiNativeProxy(t, srv.URL, nil)

	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"非法 JSON", `{"contents":`, "invalid request body: invalid JSON"},
		{"重复 model 键", `{"model":"a","model":"b","contents":[]}`, "invalid request body: duplicate model key"},
		{"重复 stream 键", `{"stream":true,"stream":false}`, "invalid request body: duplicate stream key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", tc.body))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Equal(t, tc.want, gjson.Get(rec.Body.String(), "error.message").String())
		})
	}

	// 空模型名：直调 handler（无 chi 路由上下文 ⇒ URLParam 为空串）。
	rec := httptest.NewRecorder()
	p.handleGeminiCountTokens(rec, geminiCountTokensRequest(t, "bearer", "/v1beta/models/:countTokens", geminiCountTokensBody))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, "invalid request body: model is required", gjson.Get(rec.Body.String(), "error.message").String())
	require.Zero(t, up.callCount(), "读后处理拒绝必须零上游调用")
}

// TestGeminiCountTokensAuthSurfaces A10（countTokens 部分）：`x-goog-api-key` 与
// `?key=` 两种入站凭据都可用；都缺失 ⇒ 401 + gemini 信封（google 的
// UNAUTHENTICATED），且零上游调用。
func TestGeminiCountTokensAuthSurfaces(t *testing.T) {
	up := &geminiNativeUpstream{reply: []byte(geminiCountTokensReply)}
	srv := up.srv(t)
	defer srv.Close()
	p := geminiNativeProxy(t, srv.URL, nil)

	// `?key=`：gemini SDK 的另一种官方写法（normalizeGeminiAuth 只在 /v1beta*
	// 接受，且归一后必须从 URL 摘除——见下一条断言）。
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "none",
		"/v1beta/models/gemini-2.5-pro:countTokens?key=ck-1", geminiCountTokensBody))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	path, query, _, _ := up.captured(t)
	require.Equal(t, "/v1beta/models/gemini-2.5-pro:countTokens", path)
	require.NotContains(t, query, "key=", "客户端 key 不得随 query 递上游")
	require.NotContains(t, query, "ck-1")

	// 无凭据：401 + google 信封（不是 OpenAI 信封）。
	rec = httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "none", "", geminiCountTokensBody))
	require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	require.Equal(t, 401, int(gjson.Get(rec.Body.String(), "error.code").Int()))
	require.Equal(t, "UNAUTHENTICATED", gjson.Get(rec.Body.String(), "error.status").String())
	require.Equal(t, 1, up.callCount(), "401 不得触达上游（只有上一条成功请求打过上游）")

	// `X-Goog-Api-Key` 形态已有 TestGeminiCountTokensPassthrough 覆盖。
}

// TestGeminiCountTokensFailClosedOnStaticActionTemplate A7/S2 第三半（spec §14-E10）：
// custom 模板把动作**写死**（只有 `{model}` 或干脆是静态值）⇒ `{action}` 无处展开，
// 第三个动作必须 fail-closed——固定 404 gemini 信封 + 同一个计数键（恰计一次）+
// **零上游调用**，不得把 countTokens 展开成写死的 `:generateContent` 打出去。
//
// 两行覆盖两种"写死"形态：模板里带 `{model}`（展开器会替换模型、动作原样）与纯静态
// 值（展开器原样返回）。判据与展开器同源（`domain.UpstreamPathExpandsAction`）。
func TestGeminiCountTokensFailClosedOnStaticActionTemplate(t *testing.T) {
	for _, tc := range []struct {
		name string
		tpl  string
	}{
		{"写死动作（只有 {model}）", "v1beta/models/{model}:generateContent"},
		{"静态值", "models/fixed:generateContent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &geminiNativeUpstream{reply: []byte(geminiCountTokensReply)}
			srv := up.srv(t)
			defer srv.Close()
			tpl := &domain.Template{
				ID: 1, Name: "t", BaseURL: srv.URL,
				CredentialType:   credential.TypeCustom,
				SupportedFormats: []domain.RequestFormat{domain.FormatGemini},
				Models:           []string{"gemini-2.5-pro"},
				Upstream:         domain.NewTemplateUpstream(map[string]string{"gemini": tc.tpl}, nil),
			}
			p := newTestProxyTplTimeoutLogs(t, tpl, 1, true, 30*time.Second, &captureLogStore{}, nil)
			readLog := captureGeminiLog(t, p)
			before := GeminiCountTokensUnsupported()

			rec := httptest.NewRecorder()
			AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))

			require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			body := rec.Body.String()
			require.Equal(t, 404, int(gjson.Get(body, "error.code").Int()), "gemini 信封：%s", body)
			require.Equal(t, "NOT_FOUND", gjson.Get(body, "error.status").String(), body)
			require.Equal(t, geminiCountTokensUnsupportedMsg, gjson.Get(body, "error.message").String(),
				"固定文案（§5.3.3 逐字）：%s", body)
			require.Zero(t, up.callCount(), "模板无法承载动作 ⇒ 零上游调用（不许发成写死的动作）")
			require.Zero(t, p.rec.Pending(), "fail-closed 不产生 usage 行")
			require.Equal(t, before+1, GeminiCountTokensUnsupported(),
				"`%s` 恰计一次（与「组里没有 gemini 模板」同一个键）", geminiCountTokensUnsupportedKey)
			require.Equal(t, 1, countLogMsg(readLog(), geminiCountTokensDropLogMsg),
				"入口②（模板展开不出 {action}）写**恰好一行** drop 日志")
			require.Equal(t, 1, countLogMsg(readLog(), geminiCountTokensHopLogMsg),
				"哨兵跳逐跳留痕：单账号单跳 = 1 行（不落 attempt_logs/err_logs 时的唯一观测点）")
			require.Contains(t, readLog(), `"gemini_action":"countTokens"`,
				"日志沿用具名动作词（值域三值之一，§14-E11）")
		})
	}
}

// TestGeminiCountTokensUnsupportedAccessorReadable B-I4：计数键有**导出读口**
// （`GeminiCountTokensUnsupported`），不是只写不读的私有原子量。这条用例把读口本身
// 钉成可观测事实：fail-closed 后读口递增，且键仍是固定字面（客户端输入不入键）。
func TestGeminiCountTokensUnsupportedAccessorReadable(t *testing.T) {
	up := &capturedUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	p := newConvertedTestProxy(t, srv.URL, []domain.RequestFormat{domain.FormatOpenAIChat},
		[]domain.ProtocolConvert{domain.ProtocolConvertGeminiToChat})

	before := GeminiCountTokensUnsupported()
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Equal(t, before+1, GeminiCountTokensUnsupported())
	require.Equal(t, "cap_count_tokens_unsupported", geminiCountTokensUnsupportedKey,
		"键是固定字面：客户端模型名/方向名/账号都不进键（无界键空间是攻击面）；\n`cap_` 前缀 = 能力边界拒绝（backlog-cleanup-2 §4 S2）")
}

// TestGeminiCountTokensTransportStatusTable geminiTransportStatus 是传输层归一表的
// **唯一实现**（B-M1）：`geminiErrorStatus`（流内错误）与 `:countTokens` 的非流出栈
// 共用它。三条断言把表本身钉死（超时 504 / 其余 502 / 两个调用点同源）。
func TestGeminiCountTokensTransportStatusTable(t *testing.T) {
	require.Equal(t, http.StatusGatewayTimeout, geminiTransportStatus(true))
	require.Equal(t, http.StatusBadGateway, geminiTransportStatus(false))
	// 流内错误的 4xx/5xx 原样优先（上游给过状态码就不是"传输层中断"）。
	require.Equal(t, 429, geminiErrorStatus(streamFailure{Status: 429, ET: domain.Err429}))
	require.Equal(t, http.StatusGatewayTimeout, geminiErrorStatus(streamFailure{ET: domain.ErrTimeout}))
	require.Equal(t, http.StatusBadGateway, geminiErrorStatus(streamFailure{ET: domain.ErrNetwork}))
}

// TestGeminiCountTokensKeepsClientModelAndStreamKeys E9（spec §14）：`:countTokens`
// 的请求体**原样出网**——不注入 model（`CountTokensRequest` 无该字段），也**不
// 剥离**客户端多给的 `model`/`stream` 键。
//
// 为什么与 generateContent 不同：那条车道出网前经 `stripGeminiEnvelope` 剥
// `model`/`stream`（模型在 URL、动作在 URL），因为 gemini 上游不接受这两个键；
// countTokens 走的是 `CountTokensRequest` 形态，本端点**不做任何体改写**（读后
// 硬门只校验 JSON 合法性与重复顶层键）。剥离要靠解析+重写，与「字节直通」相悖；
// 谁要剥谁就得证明 google 真会因此 400（目前没有证据），所以选**保留**并钉住。
func TestGeminiCountTokensKeepsClientModelAndStreamKeys(t *testing.T) {
	up := &geminiNativeUpstream{reply: []byte(geminiCountTokensReply)}
	srv := up.srv(t)
	defer srv.Close()
	p := geminiNativeProxy(t, srv.URL, nil)

	// 客户端多给两个键（SDK 不会发，但同一份 body 复用到两个端点时会带上）。
	const body = `{"model":"gemini-2.5-pro","stream":true,"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", body))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, geminiCountTokensReply, rec.Body.String(), "响应字节原样")

	_, _, _, got := up.captured(t)
	require.Equal(t, body, string(got), "countTokens 的体**逐字节**原样出网（不注入、不剥离 model/stream）")
	require.True(t, gjson.GetBytes(got, "stream").Bool(), "`stream` 键必须仍在（不得被当成流式开关处理）")
}
