// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 转换车道的「干净 EOF 补终态」门禁（spec backlog-behavior-fixes S1 / A2 + A2b）。
//
// S1 之后**没有安装规则**了：转换车道恒装 `sserelay.Config.Terminal`，「这个方向
// 有没有终态」只由 `protoconv.StreamMapper.FinishOnce()` 的返回值回答。本文件钉住
// 三件互相独立的事实：
//  1. 三个方向因此**新增**尾部字节（ChatToResp 的 `[DONE]`、ChatToGemini 的
//     finish+usage+`[DONE]` 三帧、MessToResp 的 message_delta+message_stop），且每样
//     **恰好一次**；
//  2. ChatToMess 缺 message_delta 时不补成功——恒装不等于恒产；
//  3. gemini 客户端的 JSON 数组模式在**上游已自产终态**（mapper 已置 done）后仍以
//     `]` 收尾 ⇒ 代理侧**禁止**再写 `if mapper.Done()` 守卫（那会让 `gw.close(nil)`
//     永不可达，体停在 `[{…}` 且 `json.Valid=false`）。

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// rawSSEUpstream 回放调用方给定的**完整 SSE 帧序列**（含 `event:`/`data:` 行与结尾
// 空行）后干净 EOF：A2 的「上游没发终态就关流」形态。
func rawSSEUpstream(t *testing.T, frames ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		for _, f := range frames {
			_, _ = w.Write([]byte(f))
			fl.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A2-1 chat 客户端 + gemini 上游，上游只发内容帧（无 finishReason）就干净关流 ⇒
// 尾部补**三帧**：finish 帧 → usage-only（choices:[]）→ `data: [DONE]`，各恰好一次。
func TestConvertedCleanEOFAppendsTerminalChatToGeminiSSE(t *testing.T) {
	up := &geminiNativeUpstream{frames: []string{
		`{"candidates":[{"content":{"parts":[{"text":"he"}],"role":"model"},"index":0}],"modelVersion":"gemini-2.5-pro"}`,
	}}
	srv := up.srv(t)
	store := &captureLogStore{}
	p := newConvertedTestProxyLogs(t, srv.URL, []domain.RequestFormat{domain.FormatGemini},
		[]domain.ProtocolConvert{domain.ProtocolConvertChatToGemini}, store, 30*time.Second)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	out := rec.Body.String()
	require.Contains(t, out, `"content":"he"`, "上游内容帧照常映射")
	require.Equal(t, 1, strings.Count(out, `"finish_reason":"stop"`),
		"终态第 1 帧：缺 finishReason 的干净 EOF 按 stop 收尾（不冒充 content_filter）：%q", out)
	require.Equal(t, 1, strings.Count(out, `"choices":[]`), "终态第 2 帧：usage-only 恰好一次")
	require.Equal(t, 1, strings.Count(out, "data: [DONE]"), "终态第 3 帧：[DONE] 恰好一次")
	require.True(t, strings.HasSuffix(out, "data: [DONE]\n\n"), "顺序：finish → usage-only → [DONE]：%q", out)
	iFin := strings.Index(out, `"finish_reason":"stop"`)
	iUsage := strings.Index(out, `"choices":[]`)
	require.True(t, iFin < iUsage && iUsage < strings.LastIndex(out, "data: [DONE]"),
		"三帧顺序固定（finish < usage-only < [DONE]）")
}

// A2-2 chat 客户端 + resp 上游，上游只发 created/delta 就干净关流 ⇒ 补一次
// `data: [DONE]`（chat 协议的终态就是它；缺了客户端只能等超时）。
func TestConvertedCleanEOFChatToRespAppendsDoneExactlyOnce(t *testing.T) {
	srv := rawSSEUpstream(t,
		"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"model\":\"gpt-4o\"}}\n\n",
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"he\"}\n\n",
	)
	store := &captureLogStore{}
	p := newConvertedTestProxyLogs(t, srv.URL, []domain.RequestFormat{domain.FormatOpenAIResponses},
		[]domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, store, 30*time.Second)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	out := rec.Body.String()
	require.Contains(t, out, `"content":"he"`)
	require.Equal(t, 1, strings.Count(out, "data: [DONE]"), "[DONE] 恰好一次：%q", out)
	require.True(t, strings.HasSuffix(out, "data: [DONE]\n\n"), "收尾就是 [DONE]：%q", out)
}

// A2-3 mess 客户端 + resp 上游，上游只发 created/delta 就干净关流 ⇒ 补
// `message_delta` + `message_stop`，各恰好一次（修复前干净 EOF 零终态）。
func TestConvertedCleanEOFMessToRespAppendsMessageStopExactlyOnce(t *testing.T) {
	srv := rawSSEUpstream(t,
		"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"model\":\"claude-sonnet-4-5\"}}\n\n",
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"he\"}\n\n",
	)
	store := &captureLogStore{}
	p := newConvertedTestProxyLogs(t, srv.URL, []domain.RequestFormat{domain.FormatOpenAIResponses},
		[]domain.ProtocolConvert{domain.ProtocolConvertMessToResp}, store, 30*time.Second)

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleAnthropic(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	out := rec.Body.String()
	require.Equal(t, 1, strings.Count(out, "event: message_stop"), "message_stop 恰好一次：%q", out)
	require.Equal(t, 1, strings.Count(out, "event: message_delta"), "message_delta 恰好一次：%q", out)
	require.True(t, strings.HasSuffix(out, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"),
		"message_stop 是最后一帧：%q", out)
}

// A2-0 恒装 ≠ 恒产：ChatToMess 没见过 message_delta，干净 EOF 不得凭空多出 `[DONE]`。
func TestConvertedCleanEOFNoTerminalDirectionAppendsNothing(t *testing.T) {
	srv := rawSSEUpstream(t,
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"he\"}}\n\n",
	)
	store := &captureLogStore{}
	p := newConvertedTestProxyLogs(t, srv.URL, []domain.RequestFormat{domain.FormatAnthropic},
		[]domain.ProtocolConvert{domain.ProtocolConvertChatToMess}, store, 30*time.Second)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	out := rec.Body.String()
	require.Contains(t, out, `"content":"he"`)
	require.NotContains(t, out, "[DONE]", "没有 message_delta 不补终态：%q", out)
}

// A 200 stream can fail inside the mapper without ever returning a relay error.
func TestConvertedResponsesFailureFields(t *testing.T) {
	const chat = `{"id":"resp_fixture","choices":[{"index":0,"delta":{"content":"hello"}}]}`
	const messages = `{"type":"message_start","message":{"id":"resp_fixture","usage":{"input_tokens":7}}}`
	const gemini = `{"responseId":"fixture","candidates":[{"content":{"parts":[{"text":"hello"}]}}]}`
	const rejected = "upstream rejected request"
	prefix := strings.Repeat("界", domain.ErrMsgMaxLen-5)
	crossing := prefix + `sk-\u0075pstream extra` // synthetic account key spans the cutoff
	for _, tc := range []struct {
		name                          string
		dir                           domain.ProtocolConvert
		start, failure, code, message string
	}{
		{"chat", domain.ProtocolConvertRespToChat, chat, `{"error":{"code":"bad_request","message":"` + crossing + `"}}`, "bad_request", prefix + "[reda"},
		{"chat_code", domain.ProtocolConvertRespToChat, chat, `{"error":{"code":"sk-upstream","message":["private"]}}`, "[redacted]", ""},
		{"messages", domain.ProtocolConvertRespToMess, messages, `{"type":"error","error":{"type":"sk-upstream","message":"` + crossing + `"}}`, "[redacted]", prefix + "[reda"},
		{"messages_object", domain.ProtocolConvertRespToMess, messages, `{"type":"error","error":{"type":"api_error","message":{"note":"private"}}}`, "api_error", ""},
		{"gemini", domain.ProtocolConvertRespToGemini, gemini, `{"error":{"status":"INVALID_ARGUMENT","message":"private"}}`, "INVALID_ARGUMENT", rejected},
		{"gemini_code", domain.ProtocolConvertRespToGemini, gemini, `{"error":{"status":"` + crossing + `"}}`, prefix + "[reda", rejected},
		{"gemini_object", domain.ProtocolConvertRespToGemini, gemini, `{"error":{"status":{"note":"private"}}}`, "upstream_error", rejected},
		{"gemini_number", domain.ProtocolConvertRespToGemini, gemini, `{"error":{"status":403}}`, "upstream_error", rejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := rawSSEUpstream(t, sseData("", tc.start), sseData("", tc.failure))
			p := newConvertedTestProxy(t, up.URL, []domain.RequestFormat{tc.dir.Target()}, []domain.ProtocolConvert{tc.dir})
			w := httptest.NewRecorder()
			p.HandleResponses(w, respGeminiPost(`{"model":"gpt-4o","input":"hi","max_output_tokens":100,"stream":true}`))
			require.Equal(t, 200, w.Code)
			wire := w.Body.String()
			require.Equal(t, 1, strings.Count(wire, "event: response.failed\n"))
			require.NotContains(t, wire, "response.completed")
			require.NotContains(t, wire, "[DONE]")
			response := frameOfType(t, sseFrames(t, wire), "response.failed").Get("response")
			require.Equal(t, "resp_fixture", response.Get("id").Str)
			require.Equal(t, "failed", response.Get("status").Str)
			switch tc.dir {
			case domain.ProtocolConvertRespToChat:
				require.Equal(t, "hello", response.Get("output.0.content.0.text").Str)
			case domain.ProtocolConvertRespToMess:
				require.EqualValues(t, 7, response.Get("usage.input_tokens").Int())
			}
			require.Equal(t, tc.code, response.Get("error.code").Str)
			require.Equal(t, gjson.String, response.Get("error.message").Type)
			require.Equal(t, tc.message, response.Get("error.message").Str)
		})
	}
}

// 真实的 unexpected EOF：只有 message_stop 已交付后才可忽略读错。
func TestConvertedMessReceiptReadError(t *testing.T) {
	const start = `{"type":"message_start","message":{"id":"m","usage":{"input_tokens":10,"cache_creation":{"ephemeral_1h_input_tokens":300}}}}` + "\n\ndata: " +
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n\ndata: " +
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":20,"output_tokens":4}}`
	for _, tc := range []struct{ name, tail string }{
		{"before stop", ""},
		{"after stop", "\n\ndata: " + `{"type":"message_stop"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, _ := newCodexAbortUpstream(t, start+tc.tail)
			store := &captureLogStore{}
			p := newConvertedTestProxyLogs(t, up.URL, []domain.RequestFormat{domain.FormatAnthropic}, []domain.ProtocolConvert{domain.ProtocolConvertChatToMess}, store, 30*time.Second)
			rec := postChatStream(t, p)
			require.Equal(t, http.StatusOK, rec.Code)
			body := rec.Body.String()
			rows := drainLogs(t, p, store)
			require.Len(t, rows, 1)
			require.Equal(t, int64(20), rows[0].InputTokens)
			require.Equal(t, int64(300), rows[0].CacheCreationTokens)
			require.Equal(t, int64(300), rows[0].CacheCreation1hTokens)
			if tc.tail == "" {
				require.NotEqual(t, domain.ErrNone, rows[0].ErrorType)
				require.Contains(t, body, "event: error")
				require.NotContains(t, body, "[DONE]")
				require.NotContains(t, body, `"usage"`)
			} else {
				require.Equal(t, domain.ErrNone, rows[0].ErrorType)
				require.NotContains(t, body, "event: error")
				requireChatReceipt(t, body, 320, 4, 0, 300)
			}
		})
	}
}

// A2b gemini 客户端三方向的 **JSON 数组模式**收尾：上游**自己发了终态**
// （mapper 已置 done）⇒ FinishOnce 返回 nil，`]` 只能由 gw.close(nil) 写出。
//
// 这是「代理侧禁止写 `if mapper.Done()` 守卫」的唯一可证伪判据：加了这个守卫，
// 三个方向的响应体会停在 `[{…}`（`json.Valid=false`），而 SSE 模式与
// 「上游没发终态」的形态都看不出来。
func TestConvertedCleanEOFArrayModeClosesArrayAfterUpstreamTerminal(t *testing.T) {
	cases := []struct {
		name   string
		proxy  func(t *testing.T, upstream string) *Proxy
		frames []string
		// noDone 上游不写 chat 的 `data: [DONE]`。gemini_to_chat 必须**让上游发它**：
		// 该方向的终态（finish+usage）由 `[DONE]` 那帧产出并置 done，之后干净 EOF
		// 才是「mapper 已自产终态 ⇒ 只剩 `]` 待闭合」的形态；不给 [DONE] 就退化成
		// 「Finish 补终态」的另一种形态（那已由 SSE 用例覆盖）。
		noDone bool
	}{
		{
			name:  "gemini_to_chat",
			proxy: newGeminiTestProxy,
			frames: []string{
				`{"id":"c1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"hi"}}]}`,
				`{"id":"c1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`,
			},
		},
		{
			name:  "gemini_to_resp",
			proxy: newGeminiRespTestProxy,
			frames: []string{
				`{"type":"response.created","response":{"id":"resp_1","status":"in_progress","model":"gpt-4o"}}`,
				`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"he"}`,
				`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":1}}}`,
			},
			noDone: true,
		},
		{
			name:  "gemini_to_mess",
			proxy: newGeminiMessTestProxy,
			frames: []string{
				`{"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-4-5","usage":{"input_tokens":3,"output_tokens":1}}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"he"}}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
				`{"type":"message_stop"}`,
			},
			noDone: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := &geminiUpstream{frames: tc.frames, noDone: tc.noDone}
			srv := up.srv(t)
			p := tc.proxy(t, srv.URL)
			rec := httptest.NewRecorder()
			// 无 `?alt=sse` ⇒ 官方 JSON 数组模式。
			AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:streamGenerateContent", geminiBody))

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			raw := strings.TrimSpace(rec.Body.String())
			require.True(t, strings.HasSuffix(raw, "]"), "数组必须闭合（Done() 守卫会让它永远不闭合）：%q", raw)
			require.True(t, gjson.Valid(raw), "整体必须仍是合法 JSON：%s", raw)
			require.Equal(t, 1, strings.Count(raw, `"finishReason"`), "终态字节恰好一份（Finish 未补第二份）")
		})
	}
}
