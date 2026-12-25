// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// codexLegUpstream 在上游分别统计握手、HTTP POST 和非预热的 WS 业务帧。
// 两种传输返回同一组事件，不能只看客户端响应推断实际传输。
type codexLegUpstream struct {
	mu       sync.Mutex
	upgrades int
	posts    int
	creates  int
	hasInput bool
}

func newCodexLegUpstream(t *testing.T) (*httptest.Server, *codexLegUpstream) {
	t.Helper()
	u := &codexLegUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(u.handle))
	t.Cleanup(func() {
		// 升级过的连接已 hijack，Close 不会替我们收尾——先断再关，防收尾挂住。
		srv.CloseClientConnections()
		srv.Close()
	})
	return srv, u
}

func (u *codexLegUpstream) handle(w http.ResponseWriter, r *http.Request) {
	events := []string{convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, convCodexRespDone}
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		u.mu.Lock()
		u.upgrades++
		u.mu.Unlock()
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, msg, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if isPrewarmFrame(msg) {
				if writePrewarmResponse(c, typ) != nil {
					return
				}
				continue
			}
			if gjson.GetBytes(msg, "type").Str != "response.create" {
				return
			}
			u.mu.Lock()
			u.creates++
			u.hasInput = strings.Contains(gjson.GetBytes(msg, "input").Raw, `"hi"`)
			u.mu.Unlock()
			for _, ev := range events {
				if c.Write(r.Context(), websocket.MessageText, []byte(ev)) != nil {
					return
				}
			}
			return
		}
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body := readFakeUpstreamBody(r)
	u.mu.Lock()
	u.posts++
	u.hasInput = strings.Contains(gjson.GetBytes(body, "input").Raw, `"hi"`)
	u.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	f := w.(http.Flusher)
	for _, ev := range events {
		_, _ = io.WriteString(w, "data: "+ev+"\n\n")
		f.Flush()
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	f.Flush()
}

func (u *codexLegUpstream) requireRequest(t *testing.T, ws bool) {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	want := [3]int{0, 1, 0}
	if ws {
		want = [3]int{1, 0, 1}
	}
	require.Equal(t, want, [3]int{u.upgrades, u.posts, u.creates}, "upgrades, posts, creates")
	require.True(t, u.hasInput, "业务请求须携带客户端输入")
}

// newCodexTransportProxy 构造 codex 类型 resp 测试代理，模板出站传输 = tr。
func newCodexTransportProxy(t *testing.T, upstream string, tr domain.CodexResponsesTransport) *Proxy {
	t.Helper()
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")},
		upstream, nil, nil, &captureLogStore{}, withCodexResponsesTransport(tr))
	return p
}

// TestCodexResponsesUpstreamTransportHeader 原生车道：每个响应都带
// x-c3api-upstream-transport，值 = Name()（ws / 默认 http），流式与非流式两个
// 入口都覆盖；同时用腿计数钉住"头说的腿 = 真的到达的腿"。
func TestCodexResponsesUpstreamTransportHeader(t *testing.T) {
	cases := []struct {
		name   string
		tr     domain.CodexResponsesTransport
		stream bool
		want   string
		wsLeg  bool
	}{
		{name: "ws-nonstream", tr: domain.CodexResponsesTransportWS, want: "ws", wsLeg: true},
		{name: "default-nonstream", tr: domain.CodexResponsesTransportDefault, want: "http"},
		{name: "ws-stream", tr: domain.CodexResponsesTransportWS, stream: true, want: "ws", wsLeg: true},
		{name: "default-stream", tr: domain.CodexResponsesTransportDefault, stream: true, want: "http"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up, upc := newCodexLegUpstream(t)
			p := newCodexTransportProxy(t, up.URL, tc.tr)
			srv := httptest.NewServer(AIRouter(p))
			defer srv.Close()

			body := `{"model":"gpt-4o","input":"hi"}`
			if tc.stream {
				body = `{"model":"gpt-4o","stream":true,"input":"hi"}`
			}
			resp := postResponses(t, srv, body)
			defer resp.Body.Close()
			_, _ = io.ReadAll(resp.Body)

			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, tc.want, resp.Header.Get(headerUpstreamTransport),
				"生效传输头 = 网关选择的腿（Name()）")
			upc.requireRequest(t, tc.wsLeg)
		})
	}
}

// TestCodexResponsesUpstreamTransportHeaderEarlyExits 两条早退也带头（spec §6
// 明写：一处写点覆盖 501 / errCodexExtMissing）。
func TestCodexResponsesUpstreamTransportHeaderEarlyExits(t *testing.T) {
	t.Run("adapter-missing-501", func(t *testing.T) {
		up, _ := newCodexLegUpstream(t)
		p := newCodexTransportProxy(t, up.URL, domain.CodexResponsesTransportWS)
		p.codex = nil // 装配缺失模拟（main 未 SetCodex）
		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()

		resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
		defer resp.Body.Close()
		_, _ = io.ReadAll(resp.Body)
		require.Equal(t, http.StatusNotImplemented, resp.StatusCode)
		require.Equal(t, "ws", resp.Header.Get(headerUpstreamTransport),
			"501 早退也必须带生效传输头")
	})

	t.Run("ext-missing", func(t *testing.T) {
		up, _ := newCodexLegUpstream(t)
		p, _ := newTestCodexRespProxy(t, credential.TypeCodexOAuth,
			map[int64]*domain.AccountExt{10: nil}, // ext 快照缺失（配置损坏）
			up.URL, nil, nil, &captureLogStore{},
			withCodexResponsesTransport(domain.CodexResponsesTransportWS))
		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()

		resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
		defer resp.Body.Close()
		_, _ = io.ReadAll(resp.Body)
		require.Equal(t, http.StatusBadGateway, resp.StatusCode, "连接级错误耗尽 → 502")
		require.Equal(t, "ws", resp.Header.Get(headerUpstreamTransport),
			"errCodexExtMissing 早退也必须带生效传输头")
	})
}

func TestCodexConvertedResponsesTransport(t *testing.T) {
	const messages = `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"max_tokens":100,"stream":%t}`
	for _, tc := range []struct {
		dir          domain.ProtocolConvert
		mode, action string
	}{
		{domain.ProtocolConvertChatToResp, "json", ""},
		{domain.ProtocolConvertChatToResp, "sse", ""},
		{domain.ProtocolConvertMessToResp, "json", ""},
		{domain.ProtocolConvertMessToResp, "sse", ""},
		{domain.ProtocolConvertGeminiToResp, "json", "generateContent"},
		{domain.ProtocolConvertGeminiToResp, "array", "streamGenerateContent"},
		{domain.ProtocolConvertGeminiToResp, "sse", "streamGenerateContent?alt=sse"},
	} {
		for _, tr := range []domain.CodexResponsesTransport{"", "http", "ws"} {
			t.Run(fmt.Sprintf("%s/%s/transport=%q", tc.dir, tc.mode, tr), func(t *testing.T) {
				up, wire := newCodexLegUpstream(t)
				logs := &captureLogStore{}
				p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
					map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
					up.URL, nil, []domain.ProtocolConvert{tc.dir}, logs, withCodexResponsesTransport(tr))
				var rec *httptest.ResponseRecorder
				switch tc.dir {
				case domain.ProtocolConvertChatToResp:
					rec = postChatConv(t, p, fmt.Sprintf(messages, tc.mode == "sse"), nil)
				case domain.ProtocolConvertMessToResp:
					rec = postAnthropicConv(t, p, fmt.Sprintf(messages, tc.mode == "sse"), nil)
				case domain.ProtocolConvertGeminiToResp:
					rec = httptest.NewRecorder()
					AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gpt-4o:"+tc.action, geminiBody))
				}
				require.NoError(t, p.rec.Close(t.Context()))
				require.Equal(t, http.StatusOK, rec.Code)
				wire.requireRequest(t, tr == "ws")
				require.Empty(t, rec.Header().Get(headerUpstreamTransport))
				requireConvertedCodexReply(t, rec, tc.dir, tc.mode)

				rows := storeRows(logs)
				require.Len(t, rows, 1)
				row := rows[0]
				require.Equal(t, domain.ErrNone, row.ErrorType)
				require.Equal(t, tc.dir.Client(), row.Format)
				require.EqualValues(t, 4, row.InputTokens) // 10 - 2 cached - 4 written
				require.EqualValues(t, 2, row.CacheReadTokens)
				require.EqualValues(t, 4, row.CacheCreationTokens)
				require.EqualValues(t, 20, row.OutputTokens)
				require.EqualValues(t, 30, row.TotalTokens)
			})
		}
	}
}

func requireConvertedCodexReply(t *testing.T, rec *httptest.ResponseRecorder, dir domain.ProtocolConvert, mode string) {
	t.Helper()
	body := rec.Body.String()
	var frames []gjson.Result
	if mode == "sse" {
		require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
		frames = sseFrames(t, body)
	} else {
		require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		require.True(t, gjson.Valid(body), "转换响应必须是合法 JSON")
		payload := gjson.Parse(body)
		require.Equal(t, mode == "array", payload.IsArray())
		frames = payload.Array()
	}
	require.NotEmpty(t, frames)
	last := frames[len(frames)-1]
	switch dir {
	case domain.ProtocolConvertChatToResp:
		if mode == "sse" {
			require.True(t, strings.Contains(body, `"delta":{"content":"Hello"}`), "Chat 增量文本不符")
			require.Equal(t, 1, strings.Count(body, "data: [DONE]"))
		} else {
			require.True(t, last.Get("choices.0.message.content").Str == "Hello", "Chat 文本不符")
		}
		require.Equal(t, 1, strings.Count(body, `"finish_reason":"stop"`))
		require.EqualValues(t, 30, last.Get("usage.total_tokens").Int())
	case domain.ProtocolConvertMessToResp:
		if mode == "sse" {
			require.True(t, frameOfType(t, frames, "content_block_delta").Get("delta.text").Str == "Hello", "Messages 增量文本不符")
			require.Equal(t, 1, strings.Count(body, "event: message_stop"))
			last = frameOfType(t, frames, "message_delta")
		} else {
			require.True(t, last.Get("content.0.text").Str == "Hello", "Messages 文本不符")
		}
		require.Equal(t, 1, strings.Count(body, `"stop_reason":"end_turn"`))
		require.EqualValues(t, 4, last.Get("usage.input_tokens").Int())
		require.EqualValues(t, 20, last.Get("usage.output_tokens").Int())
	case domain.ProtocolConvertGeminiToResp:
		require.True(t, frames[0].Get("candidates.0.content.parts.0.text").Str == "Hello", "Gemini 文本不符")
		require.Equal(t, 1, strings.Count(body, `"finishReason":"STOP"`))
		require.EqualValues(t, 30, last.Get("usageMetadata.totalTokenCount").Int())
	}
}

// TestCodexResponsesWSFailureDoesNotFallBackToHTTP WS 拨号失败不回落（spec §6
// 末段 / §8.2 proxy 条）：假上游不是 WS 端点（对 Upgrade 请求回 200 普通响应
// ⇒ 握手失败）。若 SDK/网关悄悄改走 http，同一上游会以 200 SSE 成功——所以
// "最终 502 且没有 200"就是"错误上抛、不回落"的判据。
func TestCodexResponsesWSFailureDoesNotFallBackToHTTP(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespDone}})
	defer up.Close()
	p := newCodexTransportProxy(t, up.URL, domain.CodexResponsesTransportWS)
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()

	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode,
		"ws 握手失败必须上抛（静默回落 http 会拿到 200）")
	require.Equal(t, "ws", resp.Header.Get(headerUpstreamTransport))
	require.NotZero(t, upc.callsN(), "握手确实到达了上游（只是没升级）")
}
