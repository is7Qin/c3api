// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// chat_to_gemini 的反向接线（spec §4.2/§4.3）：这三条与 T1 冻结在
// `gemini_test.go` 的客户端面用例互补——那边钉「gemini 客户端 => 某上游」，
// 这里钉「某客户端 => gemini 上游」以及 gemini 从「不可路由」变成「可路由」后
// 必须仍然 fail-closed 的那一格。

// TestGeminiRoutableWithCallerPassesThrough A12 的接线前提 + 行为结论（spec
// gemini-native-passthrough v2.1 改写；旧版断言「可路由但无 caller ⇒ 404」的那一
// 格随原生直通落地而消失）：
//
// gemini 早就进了 `RoutableFormats()`（`supported_formats` 含 gemini 的模板能选出
// 账号），本轮又填上了 `p.callers[domain.FormatGemini]` ⇒ **有 caller 即直通**：
// 请求打到上游 gemini 端点，既不 404 也不经协议转换。
//
// 断言顺序刻意是先结构、后行为：`p.callers[gemini] != nil` 是"直通真的接线了"的
// 前提，一旦有人把注册行删掉（回退成 404 兜底），本用例必须在这里红，而不是靠
// 「恰好没崩」通过。
func TestGeminiRoutableWithCallerPassesThrough(t *testing.T) {
	up := &geminiNativeUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	// 组里**没有**任何协议转换方向：直通不需要方向（与 T1 的「无原生 caller ⇒ 404」
	// 相反，A12 的第一半）。
	p := newConvertedTestProxy(t, srv.URL, []domain.RequestFormat{domain.FormatGemini}, nil)

	require.NotNil(t, p.callers[domain.FormatGemini], "gemini 必须有原生直通 caller：本用例的前提")
	require.Contains(t, domain.RoutableFormats(), domain.FormatGemini, "gemini 必须可路由（否则本用例在测另一件事）")

	rec := httptest.NewRecorder()
	require.NotPanics(t, func() {
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:generateContent", geminiBody))
	})
	require.Equal(t, http.StatusOK, rec.Code, "有 caller ⇒ 直通（不是 404、不是转换）：%s", rec.Body.String())
	path, _, _, out := up.captured(t)
	require.Equal(t, "/v1beta/models/gemini-2.5-pro:generateContent", path,
		"直通命中 gemini 原生上游（模型在 URL、动作为 generateContent）")
	require.False(t, gjson.GetBytes(out, "model").Exists(), "出网体不含 model：%s", out)
}

// TestAllHTTPFormatsHaveDirectCaller A12 的结构前提（A-M5 / B-I1）：`caller.go` 的
// `route.caller == nil` 守卫已是**未来格式的 fail-closed 防御**——5 个 HTTP 格式
// （chat / responses / anthropic / images / gemini）在 `p.callers` 里都有非 nil
// 条目，所以它在既有格式上不可达。本用例把那半个防御变成**可证事实**：可路由格式
// 的集合与直连调用器的集合同步漂移时这里先红，而不是等到线上拿到 404 或 nil 接口
// panic。
//
// 遍历 `domain.RoutableFormats()` 而不是写死清单：新格式进表就必须同时注册调用器
// ——或在本循环里**按理由**跳过。两个例外，各有独立机制（不是"漏注册"）：
//   - `FormatOpenAIResponsesWS`：WS 面复用 responses 的调用器、不经 `p.callers`
//     （见 `caller_responses_ws.go`）；
//   - `FormatOpenAISearch`：`/v1/alpha/search` 由 `HandleSearch` 自己编排（选号 →
//     四类型分派 → 按次计费），不走 `handleFormat` 的 `callers` 表（`forward_search.go`）。
func TestAllHTTPFormatsHaveDirectCaller(t *testing.T) {
	up := &geminiNativeUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	p := newConvertedTestProxy(t, srv.URL, []domain.RequestFormat{domain.FormatGemini}, nil)

	checked := 0
	for _, f := range domain.RoutableFormats() {
		switch f {
		case domain.FormatOpenAIResponsesWS:
			require.Nilf(t, p.callers[f], "%s 不经 p.callers（WS 面复用 responses 调用器），这里不该有键", f)
			continue
		case domain.FormatOpenAISearch:
			require.Nilf(t, p.callers[f], "%s 不经 p.callers（HandleSearch 自己编排选号与分派），这里不该有键", f)
			continue
		}
		require.NotNilf(t, p.callers[f],
			"%s 可路由却没有直连 caller：route.caller==nil 守卫会把它 fail-closed 成 404（新格式必须同时注册调用器）", f)
		checked++
	}
	require.Equal(t, 5, checked,
		"HTTP 面应为 5 个格式（chat/responses/anthropic/images/gemini）：RoutableFormats 变了要同步本断言与 forward.go 的注册表")
}

// TestGeminiClientFormatDoesNotStealOtherFormats gemini 进 RoutableFormats 后，
// 四格式的客户端面零变化：模板只支持 chat 时，chat 请求照旧直连（不是被 gemini
// 的路径分支配走）。
func TestGeminiClientFormatDoesNotStealOtherFormats(t *testing.T) {
	up := &capturedUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	p := newConvertedTestProxy(t, srv.URL, []domain.RequestFormat{domain.FormatOpenAIChat}, nil)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	path, _, _ := up.last(t)
	require.Equal(t, "/v1/chat/completions", path, "客户端 chat 直连不得被 gemini 路径影响")
}

// --- chat 客户端 → gemini 原生上游（spec chat-to-gemini §4.3 传输面）---

// geminiNativeUpstream chat→gemini 方向的上游桩：**捕获出站请求**（path/query/
// headers/body）并回 gemini 形态的响应（非流式单 JSON 体 / 流式逐帧 `data:`）。
//
// 与既有两个桩的分工：`capturedUpstream` 回 chat 体（tuk 客户端面用）、
// `geminiUpstream` 回 chat 体（gemini 客户端面用）——本方向的**上游**说 gemini，
// 故单起一个桩，避免把两种帧契约混进同一个 helper。
type geminiNativeUpstream struct {
	mu      sync.Mutex
	calls   int
	path    string
	query   string
	headers http.Header
	body    []byte
	// reply 非流式响应体（nil = 默认单候选 + usageMetadata）。
	reply []byte
	// frames 流式帧（gemini 完整 GenerateContentResponse 的 JSON 体）。
	frames []string
}

func (g *geminiNativeUpstream) srv(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.calls++
		g.path, g.query, g.headers, g.body = r.URL.Path, r.URL.RawQuery, r.Header.Clone(), raw
		reply, frames := g.reply, g.frames
		g.mu.Unlock()
		if strings.Contains(r.URL.RawQuery, "alt=sse") {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, f := range frames {
				_, _ = w.Write([]byte("data: " + f + "\n\n"))
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if len(reply) > 0 {
			_, _ = w.Write(reply)
			return
		}
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":2,"totalTokenCount":16},"modelVersion":"gemini-2.5-pro","responseId":"resp-1"}`))
	}))
}

func (g *geminiNativeUpstream) captured(t *testing.T) (path, query string, h http.Header, body []byte) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	require.NotZero(t, g.calls, "上游未被调用")
	return g.path, g.query, g.headers, append([]byte(nil), g.body...)
}

// TestChatToGeminiNonStreamTransport A4/A5/A9 非流式：路径 `:generateContent`
// （无 `alt=sse`）、鉴权头 `x-goog-api-key`（无 `Authorization`、URL 无 `key=`）、
// 出站体**不含 model/stream**、模型只在 URL、响应映射成 chat 完成体、落账为
// 净额输入 + 含 thoughts 的输出。
func TestChatToGeminiNonStreamTransport(t *testing.T) {
	up := &geminiNativeUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := newConvertedTestProxyLogs(t, srv.URL, []domain.RequestFormat{domain.FormatGemini},
		[]domain.ProtocolConvert{domain.ProtocolConvertChatToGemini}, store, 30*time.Second)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","messages":[{"role":"system","content":"be nice"},{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	path, query, hdr, body := up.captured(t)
	require.Equal(t, "/v1beta/models/gpt-4o:generateContent", path, "模型在 URL、动作为非流式（展开器唯一实现）")
	require.Empty(t, query, "非流式不得带 alt=sse")
	require.NotContains(t, query, "key=", "凭据只在头，URL 不带 key")
	require.Equal(t, "sk-upstream", hdr.Get("X-Goog-Api-Key"), "鉴权头 x-goog-api-key（原值）")
	require.Empty(t, hdr.Get("Authorization"), "不得同时发 Authorization")
	require.False(t, gjson.GetBytes(body, "model").Exists(), "出网体不得含 model（在 URL）: %s", body)
	require.False(t, gjson.GetBytes(body, "stream").Exists(), "出网体不得含 stream: %s", body)
	require.Equal(t, "hi", gjson.GetBytes(body, "contents.0.parts.0.text").String())
	require.Equal(t, "be nice", gjson.GetBytes(body, "systemInstruction.parts.0.text").String())

	// 响应：gemini → chat（content + 停因 + usage gross）。
	require.Equal(t, "hi", gjson.GetBytes(rec.Body.Bytes(), "choices.0.message.content").String())
	require.Equal(t, "assistant", gjson.GetBytes(rec.Body.Bytes(), "choices.0.message.role").String())
	require.Equal(t, "stop", gjson.GetBytes(rec.Body.Bytes(), "choices.0.finish_reason").String())
	require.Equal(t, "gemini-2.5-pro", gjson.GetBytes(rec.Body.Bytes(), "model").String(),
		"model = 上游 modelVersion（与既有方向同口径：只有隐式映射才改写客户端模型）")
	require.Equal(t, int64(10), gjson.GetBytes(rec.Body.Bytes(), "usage.prompt_tokens").Int())
	require.Equal(t, int64(6), gjson.GetBytes(rec.Body.Bytes(), "usage.completion_tokens").Int(), "4 candidates + 2 thoughts")

	// A9 落账：净额输入（gross 10、无缓存 ⇒ 10）、输出含 thoughts、model 非空。
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, int64(10), lg.InputTokens)
	require.Equal(t, int64(6), lg.OutputTokens)
	require.Equal(t, int64(16), lg.TotalTokens, "total = gross 输入 + 输出")
	require.Equal(t, "gpt-4o", lg.Model, "usage_logs.model 非空")
}

// TestChatToGeminiStreamTransport A4/A5 流式：路径追加 `alt=sse`（用 `?` 拼接）、
// 出站体同样剥离 model/stream、客户端拿到 chat 分片 + 终态三帧序列（finish →
// usage-only → `[DONE]`），usage 的 completion 含 thoughtsTokenCount。
func TestChatToGeminiStreamTransport(t *testing.T) {
	up := &geminiNativeUpstream{frames: []string{
		`{"candidates":[{"content":{"parts":[{"text":"he"}],"role":"model"},"index":0}],"modelVersion":"gemini-2.5-pro"}`,
		`{"candidates":[{"content":{"parts":[{"text":"llo"}],"role":"model"},"index":0}],"modelVersion":"gemini-2.5-pro"}`,
		`{"candidates":[{"content":{"parts":[{"text":"llo"}],"role":"model"},"finishReason":"MAX_TOKENS","index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":2}}`,
	}}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := newConvertedTestProxyLogs(t, srv.URL, []domain.RequestFormat{domain.FormatGemini},
		[]domain.ProtocolConvert{domain.ProtocolConvertChatToGemini}, store, 30*time.Second)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	path, query, hdr, body := up.captured(t)
	require.Equal(t, "/v1beta/models/gpt-4o:streamGenerateContent", path)
	require.Equal(t, "alt=sse", query, "流式只用 alt=sse（无其它参数 ⇒ `?` 而非 `&`）")
	require.Equal(t, "sk-upstream", hdr.Get("X-Goog-Api-Key"))
	require.Empty(t, hdr.Get("Authorization"))
	require.False(t, gjson.GetBytes(body, "model").Exists(), "出网体不得含 model: %s", body)
	require.False(t, gjson.GetBytes(body, "stream").Exists(), "出网体不得含 stream: %s", body)

	out := rec.Body.String()
	require.Contains(t, out, `"content":"he"`)
	require.Contains(t, out, `"content":"llo"`)
	require.Contains(t, out, `"finish_reason":"length"`, "MAX_TOKENS → length")
	require.Contains(t, out, `"completion_tokens":6`, "4 + 2 thoughts")
	require.Contains(t, out, `"choices":[]`, "终态 usage-only 帧")
	require.True(t, strings.HasSuffix(out, "data: [DONE]\n\n"), "终态第三帧: %q", out)

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, int64(10), store.logs[0].InputTokens)
	require.Equal(t, int64(6), store.logs[0].OutputTokens, "落账输出含 thoughts")
}

// TestChatToGeminiCustomPathAndQuery A2/A4 的接线面：custom 模板的 gemini 覆盖值
// 里自带 query（`?x=1`）时，流式的 `alt=sse` 必须用 `&` 拼接（否则
// `…?x=1?alt=sse` 会被 parseFullURL 当成一个参数）。
func TestChatToGeminiCustomPathAndQuery(t *testing.T) {
	up := &geminiNativeUpstream{frames: []string{
		`{"candidates":[{"content":{"parts":[{"text":"ok"}],"role":"model"},"finishReason":"STOP","index":0}]}`,
	}}
	srv := up.srv(t)
	defer srv.Close()

	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: srv.URL,
		CredentialType:   credential.TypeCustom,
		SupportedFormats: []domain.RequestFormat{domain.FormatGemini},
		Upstream: &domain.TemplateUpstream{Paths: map[string]string{
			string(domain.UpstreamPathGemini): "proxy/google/models/{model}:{action}?x=1",
		}},
	}
	accs := map[int64][]*domain.Account{10: {{
		ID: 1, TemplateID: 1, Template: tpl, UpstreamKey: "sk-upstream",
		Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
	}}}
	p := newConvertedTestProxyAccs(t, accs, []domain.ProtocolConvert{domain.ProtocolConvertChatToGemini})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	path, query, _, _ := up.captured(t)
	require.Equal(t, "/proxy/google/models/gpt-4o:streamGenerateContent", path)
	require.Equal(t, "x=1&alt=sse", query, "自带 query 时用 & 追加 alt=sse")
}

// TestChatToGeminiBlockedResponseBillsZero I2：`promptFeedback.blockReason` 且**无候选**
// = 上游没产出任何 token ⇒ 客户端拿到 content_filter 空消息，**落账必须为 0**
// （否则按 usageMetadata.promptTokenCount 收一笔不存在的消耗）。
//
// 「无候选」有三种字节形状，必须**同判**（复审 Important）：键缺失、
// `"candidates":[]`（显式空数组）、`"candidates":null`。前两者曾被 proxy 侧的
// 「键存在性」判定漏掉 ⇒ 客户端 `usage.prompt_tokens=0` 而 `usage_logs.InputTokens=9`。
func TestChatToGeminiBlockedResponseBillsZero(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"candidates_missing", `{"promptFeedback":{"blockReason":"SAFETY"},
			"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":0,"totalTokenCount":9}}`},
		{"candidates_empty_array", `{"promptFeedback":{"blockReason":"SAFETY"},"candidates":[],
			"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":0,"totalTokenCount":9}}`},
		{"candidates_null", `{"promptFeedback":{"blockReason":"SAFETY"},"candidates":null,
			"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":0,"totalTokenCount":9}}`},
		// 非规范空数组形态（括号内有空白）：protoconv 侧按 JSON 语义判空，proxy 侧
		// 必须同判——按字节比 `[]` 的旧写法会把它当"有候选"记 9 输入。
		{"candidates_blank_array", `{"promptFeedback":{"blockReason":"SAFETY"},"candidates": [ ],
			"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":0,"totalTokenCount":9}}`},
		{"candidates_newline_array", `{"promptFeedback":{"blockReason":"SAFETY"},"candidates":
			[],
			"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":0,"totalTokenCount":9}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := &geminiNativeUpstream{reply: []byte(tc.body)}
			srv := up.srv(t)
			defer srv.Close()
			store := &captureLogStore{}
			p := newConvertedTestProxyLogs(t, srv.URL, []domain.RequestFormat{domain.FormatGemini},
				[]domain.ProtocolConvert{domain.ProtocolConvertChatToGemini}, store, 30*time.Second)

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
				`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Authorization", "Bearer ck-1")
			rec := httptest.NewRecorder()
			p.HandleChat(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, "content_filter", gjson.GetBytes(rec.Body.Bytes(), "choices.0.finish_reason").String())
			require.Equal(t, int64(0), gjson.GetBytes(rec.Body.Bytes(), "usage.prompt_tokens").Int(),
				"客户端面用量也归零")

			require.NoError(t, p.rec.Close(context.Background()))
			store.mu.Lock()
			defer store.mu.Unlock()
			require.Len(t, store.logs, 1)
			require.Zero(t, store.logs[0].InputTokens, "拦截响应不计输入（与客户端面一致）")
			require.Zero(t, store.logs[0].OutputTokens, "拦截响应不计输出")
		})
	}
}

// TestGeminiUsageBlockedValueShape 上一条用例的**单元层**靶子：`geminiUsage` 对
// 「拦截 + 三种候选形状」都必须返回显式零（存在位全真 = 本帧声明零消耗），
// 对「有候选」则必须**如实读**（否则拦截判定把正常响应也归零）。
func TestGeminiUsageBlockedValueShape(t *testing.T) {
	cases := []struct {
		name           string
		body           string
		blocked, plain bool // blocked: 落痕为零且存在位全真；plain: 正常读数
	}{
		{"missing", `{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":9}}`, true, false},
		{"empty_array", `{"promptFeedback":{"blockReason":"SAFETY"},"candidates":[],"usageMetadata":{"promptTokenCount":9}}`, true, false},
		{"null", `{"promptFeedback":{"blockReason":"SAFETY"},"candidates":null,"usageMetadata":{"promptTokenCount":9}}`, true, false},
		{"blank_array", `{"promptFeedback":{"blockReason":"SAFETY"},"candidates": [ ] ,"usageMetadata":{"promptTokenCount":9}}`, true, false},
		{"has_candidates", `{"promptFeedback":{"blockReason":"SAFETY"},"candidates":[{"content":{"parts":[{"text":"x"}]}}],"usageMetadata":{"promptTokenCount":9}}`, false, true},
		{"has_empty_object_candidate", `{"promptFeedback":{"blockReason":"SAFETY"},"candidates":[{}],"usageMetadata":{"promptTokenCount":9}}`, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := geminiUsage([]byte(tc.body))
			it, ot, _ := f.tuple()
			if tc.blocked {
				require.True(t, f.HasPrompt && f.HasCandidateTokens && f.HasThoughts && f.HasCached,
					"拦截帧的存在位必须全真（本帧明确声明零消耗）")
				require.Zero(t, it, "拦截响应必须归零")
				require.Zero(t, ot, "拦截响应必须归零")
				return
			}
			require.Equal(t, int64(9), it, "有候选 ⇒ 如实读数（拦截判定不得误伤）")
			require.Zero(t, ot)
		})
	}
}

// TestChatToGeminiStreamUsagePerFrame C1 落账面：usageMetadata 是**累计值**，流式
// 必须**逐字段**覆盖——
//
//	① 帧2 只回 promptTokenCount ⇒ 帧1 的输出不得清零（否则少收 500）；
//	② 帧1 有 cachedContentTokenCount、帧2 无该键 ⇒ 净额必须仍是 200（否则多收 800）。
//
// 两条都读 usage_logs 的落账值（不是客户端面字节）：这是计费事实。
func TestChatToGeminiStreamUsagePerFrame(t *testing.T) {
	cases := []struct {
		name       string
		frames     []string
		it, ot, cr int64
	}{
		{name: "missing_usage_not_blocked",
			frames: []string{
				`{"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":4,"thoughtsTokenCount":20}}`,
				`{"promptFeedback":{"blockReason":""}}`,
				`{"candidates":[{"finishReason":"STOP"}]}`,
			},
			it: 100, ot: 24},
		{name: "blocked_without_usage",
			frames: []string{
				`{"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":7,"candidatesTokenCount":4,"thoughtsTokenCount":20}}`,
				`{"promptFeedback":{"blockReason":"SAFETY"}}`,
			}},
		{name: "thoughts_then_candidates",
			frames: []string{
				`{"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":7,"thoughtsTokenCount":20}}`,
				`{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"candidatesTokenCount":4}}`,
			},
			it: 93, ot: 24, cr: 7},
		{name: "candidates_then_thoughts",
			frames: []string{
				`{"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":4}}`,
				`{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"thoughtsTokenCount":20}}`,
			},
			it: 100, ot: 24},
		{name: "reset_thoughts_only",
			frames: []string{
				`{"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":4,"thoughtsTokenCount":20}}`,
				`{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"thoughtsTokenCount":0}}`,
			},
			it: 100, ot: 4},
		{name: "output_survives_prompt_only_frame",
			frames: []string{
				`{"candidates":[{"content":{"parts":[{"text":"a"}],"role":"model"},"index":0}],"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":500}}`,
				`{"candidates":[{"content":{"parts":[{"text":"b"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":1000}}`,
			},
			it: 1000, ot: 500},
		{name: "cached_survives_missing_key",
			frames: []string{
				`{"candidates":[{"content":{"parts":[{"text":"a"}],"role":"model"},"index":0}],"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":10,"cachedContentTokenCount":800}}`,
				`{"candidates":[{"content":{"parts":[{"text":"b"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":1000}}`,
			},
			it: 200, ot: 10, cr: 800},
		{name: "empty_usage_object_keeps_values",
			frames: []string{
				`{"candidates":[{"content":{"parts":[{"text":"a"}],"role":"model"},"index":0}],"usageMetadata":{"promptTokenCount":70,"candidatesTokenCount":30,"cachedContentTokenCount":20}}`,
				`{"candidates":[{"content":{"parts":[{"text":"b"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{}}`,
			},
			it: 50, ot: 30, cr: 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := &geminiNativeUpstream{frames: tc.frames}
			srv := up.srv(t)
			defer srv.Close()
			store := &captureLogStore{}
			p := newConvertedTestProxyLogs(t, srv.URL, []domain.RequestFormat{domain.FormatGemini},
				[]domain.ProtocolConvert{domain.ProtocolConvertChatToGemini}, store, 30*time.Second)

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
				`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
			req.Header.Set("Authorization", "Bearer ck-1")
			rec := httptest.NewRecorder()
			p.HandleChat(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			require.NoError(t, p.rec.Close(context.Background()))
			store.mu.Lock()
			defer store.mu.Unlock()
			require.Len(t, store.logs, 1)
			require.Equal(t, tc.it, store.logs[0].InputTokens, "净额输入")
			require.Equal(t, tc.ot, store.logs[0].OutputTokens, "输出含 thoughts")
			require.Equal(t, tc.cr, store.logs[0].CacheReadTokens)
			require.Equal(t, tc.it+tc.cr+tc.ot, store.logs[0].TotalTokens)
		})
	}
}

// TestGeminiUsageFieldsPerKey C1/I2 的**提取层**靶：geminiUsage 必须给逐字段存在位，
// 否则上层无法区分"缺失"与"归零"。
func TestGeminiUsageFieldsPerKey(t *testing.T) {
	g := geminiUsage([]byte(`{"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":40}}`))
	require.True(t, g.HasPrompt)
	require.True(t, g.HasCached)
	require.False(t, g.HasCandidateTokens || g.HasThoughts, "本帧没有输出键 ⇒ 不得凭空置位")
	it, ot, cr := g.tuple()
	require.Equal(t, int64(60), it, "净额 = 100 − 40")
	require.Equal(t, int64(0), ot)
	require.Equal(t, int64(40), cr)

	// 无 usageMetadata 对象 ⇒ 四个存在位全假（上层保持旧值）。
	require.Zero(t, geminiUsage([]byte(`{"candidates":[]}`)))

	// thoughtsTokenCount 单独出现也算输出更新，但不更新 candidates。
	g2 := geminiUsage([]byte(`{"usageMetadata":{"thoughtsTokenCount":7}}`))
	require.True(t, g2.HasThoughts)
	require.False(t, g2.HasCandidateTokens)
	_, ot2, _ := g2.tuple()
	require.Equal(t, int64(7), ot2)

	// 拦截响应（blockReason + 无 candidates）⇒ 显式零（存在位为真、值为 0），
	// 让流式累计状态也被清零。
	g3 := geminiUsage([]byte(`{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":9}}`))
	require.True(t, g3.HasPrompt && g3.HasCandidateTokens && g3.HasThoughts && g3.HasCached)
	it3, ot3, cr3 := g3.tuple()
	require.Zero(t, it3)
	require.Zero(t, ot3)
	require.Zero(t, cr3)

	// 有 candidates 时 blockReason 不触发归零（候选存在 = 有产出）。
	g4 := geminiUsage([]byte(`{"promptFeedback":{"blockReason":"OTHER"},"candidates":[{"index":0}],"usageMetadata":{"promptTokenCount":9}}`))
	it4, _, _ := g4.tuple()
	require.Equal(t, int64(9), it4)
}

// TestChatToGeminiCustomTemplatePatchApplies A12 第 8 键在**数据面**的接线点：
// custom 模板的 `request_patch` 必须按 `gemini` 键生效（`caller_converted.go` 两条
// gemini 分支都把 `patchKeyGemini` 传进 `headerDecorator` / `bodyPatch`）。
//
// 三件事一起钉：
//
//	① 头：`X-Goog-Api-Key: {api_key}` 展开成**裸 cred**（gemini 无 `Bearer ` 前缀；
//	   `{api_key}` 只能来自当次 attempt 的原始凭据，不能拿 auth 反解）；
//	② body：patch 的 `set` 生效（配置面看到的是转换产物）；
//	③ **剥离在 patch 之后**：patch 若 `set` 了 `model`/`stream`，出网体仍不得含它们
//	   ——剥离点是 `bodyPatch` 之后（spec §4.3 A4），顺序颠倒这条就会红。
func TestChatToGeminiCustomTemplatePatchApplies(t *testing.T) {
	srv, cap := newPatchUpstream(t, http.StatusOK, `{"candidates":[{"content":{"parts":[{"text":"hi"}]},
		"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2},
		"modelVersion":"gemini-2.5-pro"}`)

	tpl := customPatchTpl(t, 1, srv.URL, []domain.RequestFormat{domain.FormatGemini}, `{
		"headers": {"X-Patch": "on"},
		"formats": {"gemini": {
			"headers": {"X-Goog-Api-Key": "{api_key}", "X-Patch-Fmt": "on"},
			"set": {"model": "patched-model", "stream": true, "custom_flag": "on"}
		}}
	}`)
	p := newPatchProxy(t, tpl, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToGemini}, nil, "", nil)

	rec := postViaRouter(p, "/v1/chat/completions",
		map[string]string{"Authorization": "Bearer ck-1"},
		[]byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	got := cap.only(t)
	require.Equal(t, "/v1beta/models/gpt-4o:generateContent", got.Path,
		"gemini 路径由展开器给出（模型在 URL、动作非流式）")
	// ① 头 patch：第 8 键生效 + {api_key} = 裸 cred（自定义模板的 UpstreamKey）。
	//
	// **注意顺序**：`X-Goog-Api-Key` 单独断言是**恒真**的——网关的默认鉴权注入本来
	// 就写 `x-goog-api-key: cred`（正控 `TestChatToGeminiNonStreamTransport` 无 patch
	// 时同样断到 `sk-upstream`），把装饰器的键从 gemini 换成别的层它照样绿。所以
	// **第 8 键头面的真凭据是 `X-Patch-Fmt`**：这个头只在 `formats.gemini.headers`
	// 层出现（全局层是 `X-Patch`），层键选错就取不到 ⇒ 断言必红。
	require.Equal(t, "on", got.Header.Get("X-Patch-Fmt"),
		"第 8 键头面接线：该头只有 formats.gemini 层会注入（层键错则取不到）")
	require.Equal(t, "on", got.Header.Get("X-Patch"), "全局层 patch 已执行（装饰器确实跑过）")
	require.Equal(t, "sk-upstream", got.Header.Get("X-Goog-Api-Key"),
		"{api_key} 展开为裸 cred（此项恒真，仅作文档性断言——真凭据是上一条）")
	// ② body patch：set 生效（在转换产物之上）。
	require.Equal(t, "on", gjson.GetBytes(got.Body, "custom_flag").String(), "gemini 键的 body set 生效: %s", got.Body)
	// ③ 剥离在 patch 之后：patch set 的 model/stream 也必须被剥离。
	require.False(t, gjson.GetBytes(got.Body, "model").Exists(),
		"剥离必须发生在 bodyPatch 之后（patch set 的 model 也不得出网）: %s", got.Body)
	require.False(t, gjson.GetBytes(got.Body, "stream").Exists(), "同上（stream）: %s", got.Body)
	// 转换产物本体仍在（不是把 body 整个换掉）。
	require.Equal(t, "hi", gjson.GetBytes(got.Body, "contents.0.parts.0.text").String())
	// 响应照常映射回 chat 契约。
	require.Equal(t, "hi", gjson.GetBytes(rec.Body.Bytes(), "choices.0.message.content").String())
}
