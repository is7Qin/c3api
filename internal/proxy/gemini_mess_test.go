// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// gemini 客户端 → Messages（anthropic）上游（spec gemini-to-mess T2b）的
// **接线级**用例：走真实路由（AIRouter）+ 真实 convertedCaller，只把上游换成 mock。
//
// 映射语义的逐帧断言在 internal/protoconv（gemini_mess_*_test.go）；本文件只判
// 四件接线事实：① 上游路径/请求体确实被转成 Messages（`/v1/messages` + 无
// `contents`）；② 两种帧编码（`?alt=sse` / JSON 数组）都合法且终态恰好一次；
// ③ 三条收尾路径（message_stop / EOF 补帧 / 流内 error）都能闭合数组；
// ④ usage 落账用 **net**，而客户端看到 **gross**。
//
// 本方向**没有** proxy 侧新增代码：写出层（geminiFrameWriter 的两种编码、三条
// 闭合路径、`rewriteResponseModelJSON` 的 modelVersion 回填）全部复用 T1/T2a 的
// 既有分支（`isGemini := client == FormatGemini`），本文件就是那条"零改动"的证据。

// newGeminiMessTestProxy 模板同时支持 anthropic 与 gemini 两种格式（客户端
// gemini、上游 anthropic），组级方向 = gemini_to_mess。
func newGeminiMessTestProxy(t *testing.T, upstream string) *Proxy {
	t.Helper()
	// 模板**不支持** gemini：本轮起 gemini 有原生直通调用器，模板若声明
	// 支持 gemini 就会直通胜出（spec §5.1 直连优先），转换车道将不可达。
	return newConvertedTestProxy(t, upstream,
		[]domain.RequestFormat{domain.FormatAnthropic},
		[]domain.ProtocolConvert{domain.ProtocolConvertGeminiToMess})
}

// newGeminiMessTestProxyLogs 同上，但注入用量捕获。
func newGeminiMessTestProxyLogs(t *testing.T, upstream string, logs *captureLogStore) *Proxy {
	t.Helper()
	// 模板**不支持** gemini：本轮起 gemini 有原生直通调用器，模板若声明
	// 支持 gemini 就会直通胜出（spec §5.1 直连优先），转换车道将不可达。
	return newConvertedTestProxyLogs(t, upstream,
		[]domain.RequestFormat{domain.FormatAnthropic},
		[]domain.ProtocolConvert{domain.ProtocolConvertGeminiToMess}, logs, 30*time.Second)
}

// geminiMessReply 非流式上游：Messages 的典型完成体（含思考块、工具调用与
// 缓存命中，cache 分量用来验证 net/gross 两套口径不混用）。
const geminiMessReply = `{"id":"msg_1","type":"message","role":"assistant",
	"model":"claude-sonnet-4-5","content":[
		{"type":"thinking","thinking":"plan","signature":"sig"},
		{"type":"text","text":"hello"},
		{"type":"tool_use","id":"toolu_1","name":"f","input":{"a":1}}],
	"stop_reason":"tool_use",
	"usage":{"input_tokens":10,"output_tokens":4,"cache_read_input_tokens":6}}`

// geminiMessStreamFrames 流式上游：Messages SSE 事件（思考 → 文本 → 工具分片 →
// message_delta → message_stop）。
//
// 纪律同 T2a：data 行必须**单行**（多行 JSON 会被 SSE 解析成多个字段行、只剩首行）。
func geminiMessStreamFrames() []string {
	return []string{
		`{"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-4-5","usage":{"input_tokens":10,"cache_read_input_tokens":6,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"he"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"llo"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"f"}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"a\":1}"}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":42}}`,
		`{"type":"message_stop"}`,
	}
}

// TestGeminiMessNonStream 非流式：上游 Messages → 客户端 gemini 信封；上游收到的
// 请求体是**转换后**的 Messages（max_tokens/messages/model），不是 gemini 原生。
func TestGeminiMessNonStream(t *testing.T) {
	up := &geminiUpstream{reply: []byte(geminiMessReply)}
	srv := up.srv(t)
	p := newGeminiMessTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:generateContent", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	out := rec.Body.Bytes()
	require.Equal(t, "plan", gjson.GetBytes(out, "candidates.0.content.parts.0.text").String())
	require.True(t, gjson.GetBytes(out, "candidates.0.content.parts.0.thought").Bool())
	require.Equal(t, "hello", gjson.GetBytes(out, "candidates.0.content.parts.1.text").String())
	require.Equal(t, "f", gjson.GetBytes(out, "candidates.0.content.parts.2.functionCall.name").String())
	require.Equal(t, "STOP", gjson.GetBytes(out, "candidates.0.finishReason").String())
	// 客户端看 gross（10 net + 6 cache_read）；落账看 net（见下面的 billing 用例）。
	require.Equal(t, float64(16), gjson.GetBytes(out, "usageMetadata.promptTokenCount").Float())
	require.Equal(t, float64(4), gjson.GetBytes(out, "usageMetadata.candidatesTokenCount").Float())
	require.False(t, gjson.GetBytes(out, "content").Exists(), "上游 Messages 形状不外泄")
	require.Equal(t, "claude-sonnet-4-5", gjson.GetBytes(out, "modelVersion").String())

	// 上游请求面：路径是 Messages 端点、body 是 Messages 形状、model 是客户端模型。
	require.Equal(t, "/v1/messages", up.path, "Messages 目标的上游路径")
	require.Equal(t, "client-model", gjson.GetBytes(up.body, "model").String())
	require.Equal(t, "hi", gjson.GetBytes(up.body, "messages.0.content.0.text").String())
	require.Equal(t, "user", gjson.GetBytes(up.body, "messages.0.role").String())
	require.NotZero(t, gjson.GetBytes(up.body, "max_tokens").Int(), "max_tokens 必填")
	require.False(t, gjson.GetBytes(up.body, "contents").Exists(), "不得把 gemini 原生体透给上游")
}

// TestGeminiMessStreamArrayMode A9：无 `?alt=sse` → 官方 JSON 数组；终态恰好一次
// （finishReason 一帧）、整体合法 JSON、无 `data:`/`event:`、无 `[DONE]`。
func TestGeminiMessStreamArrayMode(t *testing.T) {
	up := &geminiUpstream{frames: geminiMessStreamFrames()}
	srv := up.srv(t)
	p := newGeminiMessTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:streamGenerateContent", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	raw := rec.Body.String()
	require.True(t, strings.HasPrefix(raw, "["), "首字符必须是 `[`：%s", raw)
	require.True(t, strings.HasSuffix(raw, "]"), "末字符必须是 `]`：%s", raw)
	require.NotContains(t, raw, "data: ")
	require.NotContains(t, raw, "event: ")
	require.NotContains(t, raw, "[DONE]")

	var frames []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &frames), "数组模式整体必须是合法 JSON：%s", raw)
	require.Len(t, frames, 4, "思考一帧 + 两个文本增量帧 + 一个终止帧（工具分片不出帧）")
	finish := 0
	for _, f := range frames {
		cands, ok := f["candidates"].([]any)
		require.True(t, ok, "每帧都必须有 candidates")
		c := cands[0].(map[string]any)
		if _, ok := c["finishReason"]; ok {
			finish++
		}
		if _, ok := f["usageMetadata"]; ok {
			require.NotEmpty(t, cands, "usageMetadata 只随终止帧出现")
		}
	}
	require.Equal(t, 1, finish, "finishReason 恰好一次")
	require.True(t, strings.HasPrefix(raw, `[{"candidates"`), "首帧紧随 `[`（无空帧填充）")

	last := frames[len(frames)-1]
	cand := last["candidates"].([]any)[0].(map[string]any)
	require.Equal(t, "STOP", cand["finishReason"])
	require.Equal(t, "f", gjson.Get(raw, "3.candidates.0.content.parts.0.functionCall.name").String(),
		"工具调用在终止帧一次性给出")
	require.Equal(t, float64(16), last["usageMetadata"].(map[string]any)["promptTokenCount"],
		"终止帧才给 usage，且 promptTokenCount 是 gross")
	require.Equal(t, float64(42), last["usageMetadata"].(map[string]any)["candidatesTokenCount"])
}

// TestGeminiMessStreamSSEMode `?alt=sse` → `data:` 行、无 event 行、无 `[DONE]`。
func TestGeminiMessStreamSSEMode(t *testing.T) {
	up := &geminiUpstream{frames: geminiMessStreamFrames()}
	srv := up.srv(t)
	p := newGeminiMessTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:streamGenerateContent?alt=sse", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
	raw := rec.Body.String()
	require.NotContains(t, raw, "event: ", "gemini 流没有 event 名")
	require.NotContains(t, raw, "[DONE]", "gemini 流不发 [DONE]")
	frames := sseFrames(t, raw)
	require.Len(t, frames, 4, "思考一帧 + 两个文本增量帧 + 一个终止帧")
	for _, f := range frames {
		require.True(t, f.IsObject(), "每帧必须是对象")
		require.Equal(t, "model", f.Get("candidates.0.content.role").String())
	}
	require.Equal(t, 1, strings.Count(raw, `"finishReason"`), "finishReason 恰好一次")
	require.Equal(t, "plan", frames[0].Get("candidates.0.content.parts.0.text").String())
	require.True(t, frames[0].Get("candidates.0.content.parts.0.thought").Bool())
}

// TestGeminiMessStreamFinishOnEOF A9 收尾路径②：上游干净 EOF 但**没发**
// message_stop ⇒ Finish 补一次终态；数组模式只闭合一次（`json.Valid`）。
func TestGeminiMessStreamFinishOnEOF(t *testing.T) {
	up := &geminiUpstream{frames: []string{
		`{"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-4-5","usage":{"input_tokens":10,"output_tokens":1}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"he"}}`,
	}, noDone: true}
	srv := up.srv(t)
	p := newGeminiMessTestProxy(t, srv.URL)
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

// TestGeminiMessStreamErrorNoFakeTerminal A9 收尾路径③：流内 `error` 事件 ⇒
// 不伪造成功终态（不写 STOP/finishReason），数组仍闭合。
func TestGeminiMessStreamErrorNoFakeTerminal(t *testing.T) {
	up := &geminiUpstream{frames: []string{
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"par"}}`,
		`{"type":"error","error":{"type":"overloaded_error","message":"boom"}}`,
	}, noDone: true}
	srv := up.srv(t)
	p := newGeminiMessTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:streamGenerateContent", geminiBody))

	raw := strings.TrimSpace(rec.Body.String())
	require.NotContains(t, raw, `"finishReason":"STOP"`, "失败不得伪装成 STOP：%s", raw)
	require.NotContains(t, raw, `"finishReason":"OTHER"`, "error 后不补任何终态")
	require.NotContains(t, raw, `"finishReason"`, "错误路径不写 finishReason：%s", raw)
	require.True(t, strings.HasSuffix(raw, "]"), "数组仍须闭合：%s", raw)
	require.True(t, gjson.Valid(raw), "闭合后必须是合法 JSON：%s", raw)
}

// TestGeminiMessUsageBilling A8 的落账半边：客户端看到 promptTokenCount **gross**，
// 落账用 **net**（input_tokens - cache_read）；流式与非流式同源。
func TestGeminiMessUsageBilling(t *testing.T) {
	t.Run("non-stream", func(t *testing.T) {
		up := &geminiUpstream{reply: []byte(geminiMessReply)}
		srv := up.srv(t)
		logs := &captureLogStore{}
		p := newGeminiMessTestProxyLogs(t, srv.URL, logs)
		rec := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:generateContent", geminiBody))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, float64(16), gjson.GetBytes(rec.Body.Bytes(), "usageMetadata.promptTokenCount").Float())

		require.NoError(t, p.rec.Close(context.Background()))
		logs.mu.Lock()
		defer logs.mu.Unlock()
		require.Len(t, logs.logs, 1, "用量必须落账")
		require.EqualValues(t, 10, logs.logs[0].InputTokens, "记账用净额 input_tokens（不是 gross 16）")
		require.EqualValues(t, 6, logs.logs[0].CacheReadTokens)
		require.EqualValues(t, 4, logs.logs[0].OutputTokens)
	})
	t.Run("stream", func(t *testing.T) {
		up := &geminiUpstream{frames: geminiMessStreamFrames()}
		srv := up.srv(t)
		logs := &captureLogStore{}
		p := newGeminiMessTestProxyLogs(t, srv.URL, logs)
		rec := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:streamGenerateContent", geminiBody))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		require.NoError(t, p.rec.Close(context.Background()))
		logs.mu.Lock()
		defer logs.mu.Unlock()
		require.Len(t, logs.logs, 1, "流式用量也必须落账（m.ot 来自 message_delta）")
		require.EqualValues(t, 10, logs.logs[0].InputTokens, "流式同样是净额")
		require.EqualValues(t, 6, logs.logs[0].CacheReadTokens)
		require.EqualValues(t, 42, logs.logs[0].OutputTokens, "message_delta 的 output_tokens 必须进 ot")
	})
}

// TestGeminiMessInvalidBodyEnvelope 请求体非法（空 contents）⇒ 400 + google 错误
// 信封（code/message/status），且**不拨上游**。
func TestGeminiMessInvalidBodyEnvelope(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	p := newGeminiMessTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:generateContent", `{"contents":[]}`))

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, float64(400), gjson.GetBytes(rec.Body.Bytes(), "error.code").Float())
	require.Equal(t, "INVALID_ARGUMENT", gjson.GetBytes(rec.Body.Bytes(), "error.status").String())
	require.Contains(t, gjson.GetBytes(rec.Body.Bytes(), "error.message").String(), "invalid request body")
	require.Zero(t, up.calls, "转换失败不得拨上游")
}
