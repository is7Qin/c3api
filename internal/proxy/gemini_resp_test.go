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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// gemini 客户端 → Responses 上游（spec gemini-to-resp T2a）的**接线级**用例：
// 走真实路由（AIRouter）+ 真实 convertedCaller，只把上游换成 mock。
//
// 映射语义的逐帧断言在 internal/protoconv（gemini_resp_*_test.go）；本文件只判
// 三件接线事实：① 上游路径/请求体确实被转成 resp；② 两种帧编码（`?alt=sse` /
// JSON 数组）都合法且终态恰好一次；③ usage 落账（含 `response.incomplete`）。

// newGeminiRespTestProxy 模板同时支持 resp 与 gemini 两种格式（客户端 gemini、
// 上游 resp），组级方向 = gemini_to_resp。
func newGeminiRespTestProxy(t *testing.T, upstream string) *Proxy {
	t.Helper()
	// 模板**不支持** gemini：本轮起 gemini 有原生直通调用器，模板若声明
	// 支持 gemini 就会直通胜出（spec §5.1 直连优先），转换车道将不可达。
	return newConvertedTestProxy(t, upstream,
		[]domain.RequestFormat{domain.FormatOpenAIResponses},
		[]domain.ProtocolConvert{domain.ProtocolConvertGeminiToResp})
}

// newGeminiRespTestProxyLogs 同上，但注入用量捕获。
func newGeminiRespTestProxyLogs(t *testing.T, upstream string, logs *captureLogStore) *Proxy {
	t.Helper()
	// 模板**不支持** gemini：本轮起 gemini 有原生直通调用器，模板若声明
	// 支持 gemini 就会直通胜出（spec §5.1 直连优先），转换车道将不可达。
	return newConvertedTestProxyLogs(t, upstream,
		[]domain.RequestFormat{domain.FormatOpenAIResponses},
		[]domain.ProtocolConvert{domain.ProtocolConvertGeminiToResp}, logs, 30*time.Second)
}

// geminiRespReply 非流式上游：resp 的典型完成体（usage 带缓存命中）。
const geminiRespReply = `{"id":"resp_1","object":"response","created_at":1750000000,"status":"completed",
	"model":"gpt-4o","output":[{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"think"}]},
	{"type":"message","role":"assistant","id":"msg_1","content":[{"type":"output_text","text":"hello"}]},
	{"type":"function_call","id":"fc_1","call_id":"call_abc","name":"f","arguments":"{\"a\":1}"}],
	"usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,"input_tokens_details":{"cached_tokens":6}}}`

// geminiRespStreamFrames 流式上游：resp SSE 事件（文本 → 工具分片 → completed）。
func geminiRespStreamFrames() []string {
	return []string{
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress","model":"gpt-4o"}}`,
		`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"he"}`,
		`{"type":"response.output_text.delta","output_index":0,"content_index":1,"delta":"llo"}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","name":"f"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"a\":1}"}`,
		// SSE 的 data 行必须**逐行**带 `data:` 前缀（多行 JSON 会被 SSE 解析成
		// 多个字段行、只剩首行 ⇒ 非法 JSON）——夹具一律单行。
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":10,"output_tokens":4,"input_tokens_details":{"cached_tokens":6}}}}`,
	}
}

// TestGeminiRespNonStream 非流式：上游 resp → 客户端 gemini 信封；上游收到的
// 请求体是**转换后**的 resp（input/instructions/model），不是 gemini 原生。
func TestGeminiRespNonStream(t *testing.T) {
	up := &geminiUpstream{reply: []byte(geminiRespReply)}
	srv := up.srv(t)
	p := newGeminiRespTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:generateContent", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	out := rec.Body.Bytes()
	require.Equal(t, "think", gjson.GetBytes(out, "candidates.0.content.parts.0.text").String())
	require.True(t, gjson.GetBytes(out, "candidates.0.content.parts.0.thought").Bool())
	require.Equal(t, "hello", gjson.GetBytes(out, "candidates.0.content.parts.1.text").String())
	require.Equal(t, "f", gjson.GetBytes(out, "candidates.0.content.parts.2.functionCall.name").String())
	require.Equal(t, "STOP", gjson.GetBytes(out, "candidates.0.finishReason").String())
	require.Equal(t, float64(10), gjson.GetBytes(out, "usageMetadata.promptTokenCount").Float())
	require.Equal(t, float64(14), gjson.GetBytes(out, "usageMetadata.totalTokenCount").Float())
	require.False(t, gjson.GetBytes(out, "output").Exists(), "上游 resp 形状不外泄")
	// 透传模式（模板无隐式映射）：modelVersion = 上游回显值；映射回填见
	// gemini_model_test.go（与 T1 同一出口）。
	require.Equal(t, "gpt-4o", gjson.GetBytes(out, "modelVersion").String())

	// 上游请求面：路径是 resp 端点、body 是 resp 形状、model 是客户端模型。
	require.Equal(t, "/v1/responses", up.path, "resp 目标的上游路径")
	require.Equal(t, "client-model", gjson.GetBytes(up.body, "model").String())
	require.Equal(t, "hi", gjson.GetBytes(up.body, "input.0.content.0.text").String())
	require.False(t, gjson.GetBytes(up.body, "contents").Exists(), "不得把 gemini 原生体透给上游")
}

// TestGeminiRespStreamArrayMode A8/A10：无 `?alt=sse` → 官方 JSON 数组；终态恰好
// 一次（finishReason 一帧）、整体合法 JSON、无 `data:`/`event:`、无 `[DONE]`。
func TestGeminiRespStreamArrayMode(t *testing.T) {
	up := &geminiUpstream{frames: geminiRespStreamFrames()}
	srv := up.srv(t)
	p := newGeminiRespTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:streamGenerateContent", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	raw := rec.Body.String()
	require.True(t, strings.HasPrefix(raw, "["), "首字符必须是 `[`")
	require.True(t, strings.HasSuffix(raw, "]"), "末字符必须是 `]`")
	require.NotContains(t, raw, "data: ")
	require.NotContains(t, raw, "event: ")
	require.NotContains(t, raw, "[DONE]")

	var frames []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &frames), "数组模式整体必须是合法 JSON：%s", raw)
	require.Len(t, frames, 3, "两个文本增量帧 + 一个终止帧（工具分片不出帧）")
	finish := 0
	for _, f := range frames {
		cands, ok := f["candidates"].([]any)
		require.True(t, ok, "每帧都必须有 candidates")
		c := cands[0].(map[string]any)
		if _, ok := c["finishReason"]; ok {
			finish++
		}
	}
	require.Equal(t, 1, finish, "finishReason 恰好一次")
	last := frames[len(frames)-1]
	cand := last["candidates"].([]any)[0].(map[string]any)
	require.Equal(t, "STOP", cand["finishReason"])
	require.Equal(t, float64(10), last["usageMetadata"].(map[string]any)["promptTokenCount"],
		"终止帧才给 usage（gross）")
	require.Equal(t, "f", gjson.Get(raw, "2.candidates.0.content.parts.0.functionCall.name").String(),
		"工具调用在终止帧一次性给出")
}

// TestGeminiRespStreamSSEMode `?alt=sse` → `data:` 行、无 event 行、无 `[DONE]`。
func TestGeminiRespStreamSSEMode(t *testing.T) {
	up := &geminiUpstream{frames: geminiRespStreamFrames()}
	srv := up.srv(t)
	p := newGeminiRespTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:streamGenerateContent?alt=sse", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
	raw := rec.Body.String()
	require.NotContains(t, raw, "event: ", "gemini 流没有 event 名")
	require.NotContains(t, raw, "[DONE]", "gemini 流不发 [DONE]")
	for _, f := range sseFrames(t, raw) {
		require.True(t, f.IsObject(), "每帧必须是对象")
	}
	require.Equal(t, 1, strings.Count(raw, `"finishReason"`), "finishReason 恰好一次")
}

// TestGeminiRespStreamFinishOnEOF A10：上游干净 EOF 但**没发**终态事件 ⇒ Finish
// 补一次终态；数组模式只闭合一次（`json.Valid`）。
func TestGeminiRespStreamFinishOnEOF(t *testing.T) {
	up := &geminiUpstream{frames: []string{
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress","model":"gpt-4o"}}`,
		`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"he"}`,
	}, noDone: true}
	srv := up.srv(t)
	p := newGeminiRespTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:streamGenerateContent", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	raw := strings.TrimSpace(rec.Body.String())
	require.True(t, strings.HasSuffix(raw, "]"), "数组必须闭合：%q", raw)
	require.True(t, gjson.Valid(raw), "补帧后整体必须是合法 JSON：%s", raw)
	require.Equal(t, "OTHER", gjson.Get(raw, "1.candidates.0.finishReason").String(),
		"缺省终态是 OTHER（不猜 STOP）")
	require.Equal(t, 1, strings.Count(raw, `"finishReason"`))
}

// TestGeminiRespStreamFailedNoFakeTerminal 上游 `response.failed` ⇒ 不伪造成功终态
// （不写 STOP/finishReason），且数组仍闭合（A10）。
func TestGeminiRespStreamFailedNoFakeTerminal(t *testing.T) {
	up := &geminiUpstream{frames: []string{
		`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"par"}`,
		`{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"server_error","message":"boom"}}}`,
	}, noDone: true}
	srv := up.srv(t)
	p := newGeminiRespTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:streamGenerateContent", geminiBody))

	raw := strings.TrimSpace(rec.Body.String())
	require.NotContains(t, raw, `"finishReason":"STOP"`, "失败不得伪装成 STOP：%s", raw)
	require.NotContains(t, raw, `"finishReason":"OTHER"`, "failed 后不补任何终态")
	require.True(t, strings.HasSuffix(raw, "]"), "数组仍须闭合：%s", raw)
}

// TestGeminiRespUsageBilling A9：客户端看到 promptTokenCount **gross**，落账用
// **net**（input_tokens - cached）；非流式与流式同源。
func TestGeminiRespUsageBilling(t *testing.T) {
	t.Run("non-stream", func(t *testing.T) {
		up := &geminiUpstream{reply: []byte(geminiRespReply)}
		srv := up.srv(t)
		logs := &captureLogStore{}
		p := newGeminiRespTestProxyLogs(t, srv.URL, logs)
		rec := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:generateContent", geminiBody))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, float64(10), gjson.GetBytes(rec.Body.Bytes(), "usageMetadata.promptTokenCount").Float())

		require.NoError(t, p.rec.Close(context.Background()))
		logs.mu.Lock()
		defer logs.mu.Unlock()
		require.Len(t, logs.logs, 1, "用量必须落账")
		require.EqualValues(t, 4, logs.logs[0].InputTokens, "记账用净额 = input_tokens - cached_tokens")
		require.EqualValues(t, 6, logs.logs[0].CacheReadTokens)
		require.EqualValues(t, 4, logs.logs[0].OutputTokens)
	})
}

// TestGeminiRespIncompleteUsageBilling A9 的核心：`response.incomplete` 的 usage
// 是这一轮**唯一**的用量——转换车道的 it/ot 必须非零（修复前是 0，等于白送）。
func TestGeminiRespIncompleteUsageBilling(t *testing.T) {
	up := &geminiUpstream{frames: []string{
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress","model":"gpt-4o"}}`,
		`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"pa"}`,
		`{"type":"response.incomplete","response":{"id":"resp_1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":10,"output_tokens":4,"input_tokens_details":{"cached_tokens":2}}}}`,
	}}
	srv := up.srv(t)
	logs := &captureLogStore{}
	p := newGeminiRespTestProxyLogs(t, srv.URL, logs)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:streamGenerateContent", geminiBody))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "MAX_TOKENS", gjson.Get(rec.Body.String(), "1.candidates.0.finishReason").String())

	require.NoError(t, p.rec.Close(context.Background()))
	logs.mu.Lock()
	defer logs.mu.Unlock()
	require.Len(t, logs.logs, 1)
	require.EqualValues(t, 8, logs.logs[0].InputTokens, "incomplete 的 usage 必须落账（净额 10-2）")
	require.EqualValues(t, 4, logs.logs[0].OutputTokens, "incomplete 的 output 必须落账")
}

// TestGeminiRespInvalidBodyEnvelope 请求体非法（空 contents）⇒ 400 + google 错误
// 信封（code/message/status），不是裸 `{"error":{"message":…}}`。
func TestGeminiRespInvalidBodyEnvelope(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	p := newGeminiRespTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:generateContent", `{"contents":[]}`))

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, float64(400), gjson.GetBytes(rec.Body.Bytes(), "error.code").Float())
	require.Equal(t, "INVALID_ARGUMENT", gjson.GetBytes(rec.Body.Bytes(), "error.status").String())
	require.Contains(t, gjson.GetBytes(rec.Body.Bytes(), "error.message").String(), "invalid request body")
	require.Zero(t, up.calls, "转换失败不得拨上游")
}

// geminiRespFailedReply 非流式上游：`status:"failed"`（带一段**只存在于上游**的
// 原文，用于断言它不会漏给客户端）。
const geminiRespFailedReply = `{"id":"resp_f","object":"response","status":"failed","model":"gpt-4o",
	"error":{"code":"server_error","message":"upstream exploded: secret-detail"},
	"usage":{"input_tokens":3,"output_tokens":0}}`

// TestGeminiRespNonStreamFailedEnvelope spec §4.4 裁决（P5 B#6）：非流式
// `status:"failed"` 与上游 5xx 同语义 ⇒ 转换器返回 `errResponsesFailed` 哨兵，
// 交 pipeline 走**换号重试**（不要改成直出信封——那会让客户端失去 failover）；
// 全部失败后由 errors_envelope 出 **502 + google 信封**，且**不含上游原文**
// （哨兵固定文案，与 rule/engine.go 的归一化口径一致）。
func TestGeminiRespNonStreamFailedEnvelope(t *testing.T) {
	up := &geminiUpstream{reply: []byte(geminiRespFailedReply)}
	srv := up.srv(t)
	p := newGeminiRespTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:generateContent", geminiBody))

	// 单账号只拨 1 次即收口（无可换账号）；两账号的换号重试见下一条用例。
	require.GreaterOrEqual(t, up.calls, 1, "failed 必须走重试路径（至少拨一次上游）")
	body := rec.Body.Bytes()
	require.NotEqual(t, http.StatusOK, rec.Code, "failed 不得以 200 直出（会失去 failover）：%s", rec.Body.String())
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	// google 信封三键齐全（code/message/status），不是裸 {"error":{"message":…}}。
	require.Equal(t, float64(http.StatusBadGateway), gjson.GetBytes(body, "error.code").Float(), rec.Body.String())
	require.Equal(t, "UNAVAILABLE", gjson.GetBytes(body, "error.status").String(), rec.Body.String())
	// 归一化文案（不是 errResponsesFailed 的原文，更不是上游原文）。
	require.Equal(t, "Upstream request failed", gjson.GetBytes(body, "error.message").String())
	// 上游原文（含内部细节）不得出现在客户端响应里。
	require.NotContains(t, string(body), "upstream exploded")
	require.NotContains(t, string(body), "secret-detail")
	require.NotContains(t, string(body), "resp_f", "不得回显上游响应 id")
	t.Logf("上游被拨 %d 次（换号重试路径）", up.calls)
}

// TestGeminiRespNonStreamFailedFailover spec §4.4 裁决的另一半：failed 是**可换号
// 重试**的分类——两个账号时上游会被拨两次（第一次的 failed 不终止整条请求），
// 全部失败才收口成 502 信封。这条用例钉住「不要改成直出信封」：改成直出后
// 上游只会被拨 1 次（第一次就 200 返回客户端）。
func TestGeminiRespNonStreamFailedFailover(t *testing.T) {
	up := &geminiUpstream{reply: []byte(geminiRespFailedReply)}
	srv := up.srv(t)
	defer srv.Close()
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: srv.URL,
		CredentialType: credential.TypeAPIKey,
		// 支持 gemini 会让直通胜出 ⇒ 本用例的转换车道不可达，故只声明 resp。
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
	}
	accs := map[int64][]*domain.Account{10: {
		{ID: 1, TemplateID: tpl.ID, Template: tpl, UpstreamKey: "sk-1", Enabled: true,
			LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4},
		{ID: 2, TemplateID: tpl.ID, Template: tpl, UpstreamKey: "sk-2", Enabled: true,
			LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4},
	}}
	p := newConvertedTestProxyAccs(t, accs, []domain.ProtocolConvert{domain.ProtocolConvertGeminiToResp})
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:generateContent", geminiBody))

	t.Logf("两账号：上游被拨 %d 次", up.calls)
	require.GreaterOrEqual(t, up.calls, 2, "failed 必须换号重试（直出信封会让第一次就返回客户端）")
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.Equal(t, "UNAVAILABLE", gjson.GetBytes(rec.Body.Bytes(), "error.status").String())
	require.NotContains(t, rec.Body.String(), "upstream exploded")
}

// TestConvertedCallerErrorEnvelopes A11①：caller_converted 的三处错误必须走
// 格式感知信封——非 gemini 与 BASE **逐字节相同**（形状 1），gemini 是 google
// 信封。三处里有两条在真实请求里不可达（转换后的体恒合法、目标协议恒已接线），
// 故这里两层证据：① helper 的两种客户端字节；② 源码级断言三处调用的确是
// `writeMessageOnlyError(w, client, …)`（不再有裸 `writeJSON`）。
func TestConvertedCallerErrorEnvelopes(t *testing.T) {
	// 非 gemini：与 BASE 的裸 writeJSON 产物逐字节相同。
	rec := httptest.NewRecorder()
	writeMessageOnlyError(rec, domain.FormatOpenAIChat, http.StatusBadRequest, "invalid request body: x")
	require.Equal(t, `{"error":{"message":"invalid request body: x"}}`+"\n", rec.Body.String(),
		"非 gemini 必须与 BASE 逐字节相同（writeJSON 带尾换行）")

	// gemini：google 信封（code + message + status，禁止 code:0）。
	rec = httptest.NewRecorder()
	writeMessageOnlyError(rec, domain.FormatGemini, http.StatusInternalServerError, "protocol conversion target is not wired")
	require.Equal(t, `{"error":{"code":500,"message":"protocol conversion target is not wired","status":"INTERNAL"}}`+"\n",
		rec.Body.String())

	src, err := os.ReadFile("caller_converted.go")
	require.NoError(t, err)
	text := string(src)
	// spec §4 T1遗留①：只改三处（`:67` 的流式 fail-closed 不可达，**不动**）。
	require.NotContains(t, text, `writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "invalid request body: `,
		"请求体校验错误必须走信封")
	require.NotContains(t, text, `writeJSON(w, http.StatusInternalServerError,`,
		"target not wired 必须走信封")
	for _, want := range []string{
		`writeMessageOnlyError(w, client, http.StatusBadRequest, "invalid request body: "+err.Error())`,
		`writeMessageOnlyError(w, client, http.StatusBadRequest, "invalid request body: "+setErr.Error())`,
		`writeMessageOnlyError(w, client, http.StatusInternalServerError, "protocol conversion target is not wired")`,
	} {
		require.Contains(t, text, want, "三处错误必须走格式感知信封")
	}
}
