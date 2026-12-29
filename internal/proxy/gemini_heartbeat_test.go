// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// A 在 1250ms（首跳保留在 1000ms）；B 在 A 后 3s，即 4250ms。
// 控制器验证 3s、4s 两个 eligible tick（2s < 2250ms）。客户端只在同步调用返回后读录制器。
func geminiIdlePipe(first, last string) *io.PipeReader {
	r, w := io.Pipe()
	go func() {
		defer w.Close()
		<-time.After(1250 * time.Millisecond)
		synctest.Wait()
		if first == "" {
			return
		}
		if _, err := io.WriteString(w, first); err != nil {
			return
		}
		<-time.After(3 * time.Second)
		synctest.Wait()
		_, _ = io.WriteString(w, last)
	}()
	return r
}

func requireGeminiIdleFrames(t *testing.T, wire string, converted bool) {
	t.Helper()
	require.True(t, strings.HasPrefix(wire, "\n\ndata: "), "wire = %q", wire)
	require.NotContains(t, wire, ": keepalive")
	blocks := strings.Split(wire, "\n\n")
	if converted {
		require.Len(t, blocks, 7)
		terminal, ok := strings.CutPrefix(blocks[5], "data: ")
		require.True(t, ok && json.Valid([]byte(terminal)))
		require.Equal(t, "STOP", gjson.Get(terminal, "candidates.0.finishReason").String())
		require.False(t, gjson.Get(terminal, "candidates.0.content").Exists())
	} else {
		require.Len(t, blocks, 6)
	}
	require.Empty(t, blocks[2])
	require.Empty(t, blocks[3])
	require.Empty(t, blocks[len(blocks)-1])
	var texts []string
	for _, block := range []string{blocks[1], blocks[4]} {
		data, ok := strings.CutPrefix(block, "data: ")
		require.True(t, ok && json.Valid([]byte(data)), "block = %q", block)
		texts = append(texts, gjson.Get(data, "candidates.0.content.parts.0.text").String())
	}
	require.Equal(t, []string{"A", "B"}, texts)
}

func TestGeminiIdleWire(t *testing.T) {
	const path = "/v1beta/models/gpt-4o:streamGenerateContent"
	const a = `{"candidates":[{"content":{"parts":[{"text":"A"}],"role":"model"},"index":0}]}`
	const b = `{"candidates":[{"content":{"parts":[{"text":"B"}],"role":"model"},"index":0,"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14}}`
	const first, last = "data: " + a + "\n\n", "data: " + b + "\n\n"
	const chatA = `data: {"choices":[{"delta":{"content":"A"},"index":0}]}` + "\n\n"
	const chatB = `data: {"choices":[{"delta":{"content":"B"},"finish_reason":"stop","index":0}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}` + "\n\n"
	for _, tc := range []struct {
		name        string
		dir         domain.ProtocolConvert
		query       string
		interval    time.Duration
		first, last string
	}{
		{"native", domain.ProtocolConvertOff, "?alt=sse", time.Second, first, last},
		{"converted", domain.ProtocolConvertGeminiToChat, "?alt=sse", time.Second, chatA, chatB},
		{"off", domain.ProtocolConvertOff, "?alt=sse", 0, first, last},
		{"array", domain.ProtocolConvertOff, "", time.Second, first, last},
		{"chat client", domain.ProtocolConvertChatToGemini, "", time.Second, first, last},
		{"heartbeat only", domain.ProtocolConvertOff, "?alt=sse", time.Second, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				req := geminiPost(path+tc.query, geminiBody)
				target := domain.FormatGemini
				var dirs []domain.ProtocolConvert
				if tc.dir != domain.ProtocolConvertOff {
					dirs, target = []domain.ProtocolConvert{tc.dir}, tc.dir.Target()
				}
				if tc.dir == domain.ProtocolConvertChatToGemini {
					req = chatRequest("ck-1", true)
				}
				tpl := customPatchTpl(t, 1, "http://127.0.0.1", []domain.RequestFormat{target}, "")
				store := &captureLogStore{}
				p := newPatchProxy(t, tpl, nil, dirs, store, "", roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					r.Body.Close()
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       geminiIdlePipe(tc.first, tc.last),
					}, nil
				}))
				p.cfg.StreamKeepaliveInterval = tc.interval
				rec := httptest.NewRecorder()
				AIRouter(p).ServeHTTP(rec, req)
				wire := rec.Body.String()
				require.Equal(t, http.StatusOK, rec.Code, wire)
				rows := drainLogs(t, p, store)
				require.Len(t, rows, 1)
				row := rows[0]
				require.Equal(t, domain.ErrNone, row.ErrorType)
				if tc.first == "" {
					require.Nil(t, row.TTFTMS)
					require.Zero(t, row.TotalTokens)
					require.Equal(t, "\n\n", wire)
					return
				}
				require.NotNil(t, row.TTFTMS)
				require.EqualValues(t, 1250, *row.TTFTMS)
				require.EqualValues(t, 10, row.InputTokens)
				require.EqualValues(t, 4, row.OutputTokens)
				require.EqualValues(t, 14, row.TotalTokens)
				if tc.dir == domain.ProtocolConvertOff && tc.query == "" {
					require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
					array := rec.Body.Bytes()
					require.True(t, json.Valid(array))
					require.Equal(t, "["+a+","+b+"]", wire)
					return
				}
				require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
				switch {
				case tc.interval == 0:
					require.Equal(t, first+last, wire)
				case tc.dir == domain.ProtocolConvertChatToGemini:
					require.True(t, strings.HasPrefix(wire, ": keepalive\ndata: "), wire)
					require.Contains(t, wire, "\n\n: keepalive\n: keepalive\ndata: ")
					require.Equal(t, 3, strings.Count(wire, ": keepalive\n"))
					require.True(t, strings.HasSuffix(wire, "data: [DONE]\n\n"))
				default:
					requireGeminiIdleFrames(t, wire, tc.dir == domain.ProtocolConvertGeminiToChat)
					if tc.dir == domain.ProtocolConvertOff {
						require.Equal(t, "\n\n"+first+"\n\n\n\n"+last, wire)
					}
				}
			})
		})
	}
}

func TestGeminiIdleWireCodex(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := codexConvertedStreamPlan(domain.ProtocolConvertGeminiToResp, "gpt-4o")
		r := geminiPost("/v1beta/models/gpt-4o:streamGenerateContent?alt=sse", geminiBody)
		w := httptest.NewRecorder()
		out := newClientStreamOutput(w, r, plan.gw, time.Second, sserelay.OutputOptions{Ctx: t.Context()})
		defer out.Release()
		src := geminiIdlePipe(
			geminiNativeUpstreamBody([]string{convCodexRespCreated, strings.Replace(convCodexRespDelta, "Hello", "A", 1)}),
			geminiNativeUpstreamBody([]string{strings.Replace(convCodexRespDelta, "Hello", "B", 1), convCodexRespDone, "[DONE]"}),
		)
		defer src.Close()
		require.NoError(t, sserelay.Relay(t.Context(), w, src, sserelay.Config{Output: out, Mapper: plan.mapper, Terminal: plan.finish}))
		require.True(t, plan.conversion.Done())
		requireGeminiIdleFrames(t, w.Body.String(), true)
		require.Equal(t, 3, strings.Count(w.Body.String(), `"modelVersion":"gpt-4o"`))
	})
}
