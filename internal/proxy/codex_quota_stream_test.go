// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

const quotaFailedFrame = `{"type":"response.failed","response":{"id":"private-marker","status":"failed","error":{"code":"insufficient_quota","message":"private-marker"},"output":[{"type":"web_search_call"}],"usage":{"input_tokens":21,"output_tokens":13}}}`

func TestCodexQuotaStreamSource(t *testing.T) {
	for _, mode := range []string{"redirect", "missing request", "fallback redirect", "past read"} {
		t.Run(mode, func(t *testing.T) {
			tr := domain.CodexResponsesTransportHTTP
			var local http.RoundTripper
			if mode == "fallback redirect" {
				ws, _ := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
				tr, local = domain.CodexResponsesTransportWS, newFirstFrameGuardTransport(t, ws.URL)
			}
			var prior error
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if local != nil && r.Method != http.MethodPost {
					return local.RoundTrip(r)
				}
				_ = r.Body.Close()
				var body io.Reader = strings.NewReader(sseData("", t6RespDelta) + sseData("", quotaFailedFrame))
				switch mode {
				case "past read":
					if prior == nil {
						return &http.Response{Request: r, StatusCode: 429, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(codexWSQuotaNoStatusFrame))}, nil
					}
					body = io.MultiReader(strings.NewReader(sseData("", t6RespDelta)), iotest.ErrReader(prior))
				case "missing request":
					r = nil
				default:
					r.Response = &http.Response{}
				}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(body)}, nil
			}), tr, 1, true)
			if mode == "past read" {
				_, prior = f.streamFailure(t, tr)
			}
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, 200, w.Code)
			require.Contains(t, w.Body.String(), "Hello")
			require.NotContains(t, w.Body.String(), domain.ResponsesQuotaMessage)
			require.NotContains(t, w.Body.String(), "private-marker")
			require.NotContains(t, w.Body.String(), inbandQuotaMsg)
			_, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Len(t, es, 1)
			require.NotContains(t, *es[0].ErrorMessage, inbandQuotaMsg)
			require.NotContains(t, *es[0].ErrorMessage, "private-marker")
			if mode == "past read" {
				require.Equal(t, 429, es[0].StatusCode, "preserve the ordinary transport status, not its body or quota evidence")
			}
			require.EqualValues(t, 1, f.sched.RuleEventsSubmitted(), "unverified source must not enter quota suspension")
		})
	}
}

type quotaCloseBody struct {
	io.Reader
	onClose func()
}

func (b quotaCloseBody) Close() error {
	b.onClose()
	return nil
}

// The refusal was read with a live budget. Only teardown closes the write gate.
func TestCodexQuotaStreamTeardown(t *testing.T) {
	delta := sseData("", t6RespDelta)
	for _, tc := range []struct {
		name, before, wire string
		commit             CommitState
		billable           int
	}{
		{"heartbeat", ": ping\n\n", ": keepalive\n", CommitUpstreamResponded, 0},
		{"delta", delta, delta, CommitSentAmbiguous, 1},
		{"client cancel", delta, delta, CommitResponseStarted, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var budget atomic.Pointer[h7BudgetCtx]
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			closed := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				body := quotaCloseBody{strings.NewReader(tc.before + sseData("", quotaFailedFrame)), func() {
					closed++
					require.NoError(t, r.Context().Err())
					if tc.name == "client cancel" {
						cancel()
					} else {
						budget.Load().trigger()
					}
				}}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
			})
			f, hr, _ := newQuotaProxyTransport(t, rt, "http", codexPATExt(10, "fixture"))
			if tc.name != "client cancel" {
				f.streamBudget = replayBudget(&budget)
			}
			w := f.serve(contResponsesReq(retryRequest).WithContext(ctx))
			require.Equal(t, 1, closed)
			require.Equal(t, 200, w.Code)
			require.Equal(t, tc.wire, w.Body.String(), "no supplementary write after expiry or cancel")
			u, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Len(t, u, tc.billable)
			require.Len(t, es, 1)
			requireCommitState(t, es[0], tc.commit)
			require.Zero(t, es[0].TotalTokens)
			if tc.billable != 0 {
				require.Equal(t, u[0].RequestID, es[0].RequestID)
				requireCommitState(t, u[0], tc.commit)
			}
			require.Empty(t, f.attempts.snapshot())
			f.requireReleased(t)
			require.Zero(t, f.sched.RuleEventsSubmitted())
			hr.requireQuota(t, 10, 7)
			if tc.name == "client cancel" {
				require.Equal(t, domain.ErrAbort, es[0].ErrorType)
			} else {
				require.Equal(t, 429, es[0].StatusCode)
				require.Equal(t, domain.ResponsesQuotaMessage, *es[0].ErrorMessage)
			}
		})
	}
}

func TestCodexQuotaStreamFirstTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, first, later string
		completed          bool
	}{
		{"completed then incomplete", respTermDone, respTermIncomplete, true},
		{"completed twice", respTermDone, respTermDone, true},
		{"incomplete then completed", respTermIncomplete, respTermDone, false},
		{"failed then completed", respTermFailed, respTermDone, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var terminal codexStreamTerminal
			for i, data := range []string{respTermCreated, respTermDelta, tc.first, tc.later} {
				confirm := terminal.observe(classifyResponsesFrame(dataOnlyFrame([]byte(data))))
				require.Equal(t, i == 2 && tc.completed, confirm, "only the first terminal may trigger confirmation")
			}
			require.True(t, terminal.seen())
			require.Equal(t, tc.completed, terminal.completed())
		})
	}
	var terminal codexStreamTerminal
	terminal.observe(classifyResponsesFrame(truncatedFrame("response.completed", []byte(respTermDone))))
	require.Zero(t, terminal, "truncated usage is not proof of a completed generation")
}

func TestCodexQuotaStreamStaleTerminal(t *testing.T) {
	// An explicit generic SSE name can leave the client mapper open even when
	// the Responses payload has already declared the upstream terminal.
	wire := sseData("", respTermDelta) + sseData("message", respTermDone) +
		sseData("message", respTermIncomplete) + sseData("", quotaFailedFrame)
	for _, lane := range rejectionLanes(true) {
		t.Run(lane.path, func(t *testing.T) {
			up, posts := newCodexRawSSESequenceUpstream(t, wire)
			f, hr, _ := newQuotaProxy(t, up.URL, "http", codexPATExt(10, "fixture"))
			w := lane.serve(f)
			require.Equal(t, 1, posts.callsN())
			require.Equal(t, 200, w.Code)
			require.NotContains(t, w.Body.String(), "private-marker")
			require.NotContains(t, w.Body.String(), domain.ResponsesQuotaMessage)
			require.EqualValues(t, 5, f.drain(t, 0, 200).OutputTokens)
			require.Empty(t, hr.statesFor(t, 10))
		})
	}
}

func TestCodexQuotaStream(t *testing.T) {
	const message = "Rate limit exceeded. Please try again later."
	created, delta := sseData("response.created", t6RespCreated), sseData("response.output_text.delta", t6RespDelta)
	failed := sseData("response.failed", quotaFailedFrame)
	pass := domain.Rule{Name: "pass", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("429")}}
	for _, lane := range rejectionLanes(true) {
		for _, source := range []string{"http", "ws", "fallback"} {
			t.Run(lane.path+"/"+source, func(t *testing.T) {
				tr := domain.CodexResponsesTransportHTTP
				var up *httptest.Server
				var ws *codexWSUpstream
				var posts *codexRawUpstream
				if source == "ws" {
					tr = domain.CodexResponsesTransportWS
					up, ws = newCodexWSScriptUpstream(t, t6RespCreated, t6RespDelta, quotaFailedFrame)
				} else {
					up, posts = newCodexRawSSESequenceUpstream(t, created+delta+failed+failed+sseData("", t6RespDone))
					if source == "fallback" {
						tr = domain.CodexResponsesTransportWS
						var get *httptest.Server
						get, ws = newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
						mux := http.NewServeMux()
						mux.Handle("GET /", get.Config.Handler)
						mux.Handle("POST /", up.Config.Handler)
						up = httptest.NewServer(mux)
						t.Cleanup(up.Close)
					}
				}
				f, hr, _ := newQuotaProxy(t, up.URL, tr, codexWSExt(10, "fixture-at", "fixture-rt"), pass)
				q, flow := wireObserverHarness(t, f.Proxy)
				w := lane.serve(f)
				if ws != nil {
					require.Len(t, ws.framesSnapshot(), 1)
				}
				if posts != nil {
					require.Equal(t, 1, posts.callsN())
				}
				body := w.Body.String()
				require.Equal(t, 200, w.Code)
				require.Empty(t, w.Result().Header.Values("Retry-After"))
				require.Contains(t, body, "Hello")
				require.NotContains(t, body, "private-marker")
				require.NotContains(t, body, "insufficient_quota")
				require.NotContains(t, body, "[DONE]")
				switch lane.dir {
				case "":
					require.Equal(t, []string{"response.created", "response.output_text.delta", "error", "response.failed"}, sseTopLevelTypes(body))
					require.Equal(t, 2, strings.Count(body, message))
					require.Equal(t, 2, strings.Count(body, `"type":"rate_limit_error"`))
				case domain.ProtocolConvertGeminiToResp:
					var frames []gjson.Result
					if strings.Contains(lane.path, "alt=sse") {
						frames = sseFrames(t, body)
					} else {
						require.True(t, json.Valid(w.Body.Bytes()))
						frames = gjson.Parse(body).Array()
					}
					require.Len(t, frames, 2)
					require.JSONEq(t, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"`+message+`"}}`, frames[1].Raw)
				default:
					require.Equal(t, 1, strings.Count(body, "event: error\n"))
					require.Equal(t, 1, strings.Count(body, message))
					require.Contains(t, body, `"type":"rate_limit_error"`)
					require.NotContains(t, body, `"finish_reason":"stop"`)
					if lane.dir == domain.ProtocolConvertMessToResp {
						require.Equal(t, []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "error"}, sseTopLevelTypes(body))
					}
				}
				u, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				require.Len(t, u, 1)
				require.Len(t, es, 1)
				require.Equal(t, u[0].RequestID, es[0].RequestID)
				for _, row := range []*domain.UsageLog{u[0], es[0]} {
					requireCommitState(t, row, CommitSentAmbiguous)
					require.NotNil(t, row.TTFTMS)
					require.Equal(t, 429, row.StatusCode)
					require.Equal(t, domain.Err429, row.ErrorType)
					require.Equal(t, message, *row.ErrorMessage)
					require.Zero(t, row.TotalTokens)
					require.Zero(t, row.CallCount)
				}
				require.Empty(t, f.attempts.snapshot())
				require.Len(t, flow.snapshot(), 1)
				require.Equal(t, ResultFailed, flow.snapshot()[0].Result)
				require.Zero(t, q.GlobalInflight())
				require.Zero(t, f.sched.RuleEventsSubmitted())
				hr.requireQuota(t, 10, 7)
				f.requireReleased(t)
			})
		}
	}

	for _, tc := range []struct{ name, wire, hint string }{
		{"sample", sseData("error", codexWSQuotaNoStatusFrame), ""},
		{"large data only", sseData("", strings.Replace(codexWSQuotaNoStatusFrame, inbandQuotaMsg, strings.Repeat("x", 4800), 1)), ""},
		{"type only", typOnlyExhaustionFrame, ""},
		{"named only", sseData("response.failed", `{"response":{"error":{"code":"insufficient_quota"}}}`), ""},
		{"bare", sseData("", `{"error":{"code":"insufficient_quota"}}`), ""},
		{"escaped", sseData("", `{"ty\u0070e":"response.rej\u0065cted","response":{"error":{"code":"billing_hard_limit_reached"}}}`), ""},
		{"no blank line", strings.TrimSpace(sseData("", quotaFailedFrame)), ""},
		{"no newline escaped", `data: {"ty\u0070e":"er\u0072or","error":{"type":"usage_limit_reached"}}`, ""},
		{"no newline bare", `data: {"error":{"type":"usage_limit_reached"}}`, ""},
		{"hint", sseData("", `{"type":"error","headers":{"Retry-After":"37","X-Test":"private-marker"},"error":{"code":"insufficient_quota"}}`), "37"},
	} {
		t.Run("prelude/"+tc.name, func(t *testing.T) {
			up, posts := newCodexRawSSESequenceUpstream(t, created+tc.wire)
			f, hr, _ := newQuotaProxy(t, up.URL, "http", codexPATExt(10, "fixture"), pass)
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, 1, posts.callsN())
			require.Equal(t, 429, w.Code)
			require.JSONEq(t, `{"error":{"type":"rate_limit_error","message":"`+message+`"}}`, w.Body.String())
			require.Empty(t, w.Result().Header.Values("X-Test"))
			require.Equal(t, tc.hint, w.Result().Header.Get("Retry-After"))
			row := f.drain(t, 1, 429)
			requireCommitState(t, row, CommitUpstreamResponded)
			require.Equal(t, message, *row.ErrorMessage)
			require.Equal(t, message, *f.attempts.snapshot()[0].ErrorMessage)
			require.Zero(t, f.sched.RuleEventsSubmitted())
			hr.requireQuota(t, 10, 7)
		})
	}

	for _, mode := range []string{"heartbeat", "ws heartbeat", "error write failed", "first write failed", "cancel", "retained tool"} {
		t.Run(mode, func(t *testing.T) {
			var up *httptest.Server
			var ws *sessionWSUpstream
			tr := domain.CodexResponsesTransportHTTP
			if mode == "ws heartbeat" {
				tr = domain.CodexResponsesTransportWS
				up, ws = newSessionWSUpstream(t, "")
			} else {
				prior := delta
				switch mode {
				case "heartbeat", "error write failed":
					prior = created + ": ping\n\n"
				case "retained tool":
					prior += sseData("", `{"type":"response.output_item.done","item":{"type":"web_search_call","id":"keep"}}`)
				}
				up, _ = newCodexRawSSESequenceUpstream(t, prior+failed)
			}
			f, hr, _ := newQuotaProxy(t, up.URL, tr, codexWSExt(10, "fixture-at", "fixture-rt"), pass)
			switch mode {
			case "first write failed", "error write failed":
				w := &frameFailWriter{header: http.Header{}, failFrom: 1}
				if mode == "error write failed" {
					w.failFrom = 2
				}
				AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
				require.Equal(t, w.failFrom, w.writes)
				if w.failFrom == 1 {
					_, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
					require.Len(t, es, 1)
					require.Equal(t, domain.ErrAbort, es[0].ErrorType)
					requireCommitState(t, es[0], CommitNotSent)
					require.Empty(t, hr.statesFor(t, 10))
					return
				}
			case "cancel":
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := recoveryWriter{httptest.NewRecorder(), cancel}
				AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(ctx))
				require.Equal(t, delta, w.Body.String())
				_, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				require.Len(t, es, 1)
				require.Equal(t, domain.ErrAbort, es[0].ErrorType)
				require.Empty(t, hr.statesFor(t, 10))
				return
			case "retained tool":
				w := f.serve(contResponsesReq(retryRequest))
				require.Contains(t, w.Body.String(), `"id":"keep"`)
				u, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				require.Len(t, u, 1)
				require.Len(t, es, 1)
				require.EqualValues(t, 1, u[0].CallCount)
				require.Zero(t, u[0].TotalTokens)
				hr.requireQuota(t, 10, 7)
				return
			default:
				var wire string
				if ws != nil {
					resp, body := postStreamRejectAfterHeartbeat(t, f.Proxy, ws, wsErrFrame429)
					require.Equal(t, 200, resp.StatusCode)
					wire = body
				} else {
					w := f.serve(contResponsesReq(retryRequest))
					require.Equal(t, 200, w.Code)
					wire = w.Body.String()
				}
				require.Contains(t, wire, ": keepalive")
				require.NotContains(t, wire, "response.created")
				require.Equal(t, 2, strings.Count(wire, message))
			}
			requireCommitState(t, f.drain(t, 0, 429), CommitUpstreamResponded)
			require.Zero(t, f.sched.RuleEventsSubmitted())
			hr.requireQuota(t, 10, 7)
		})
	}

	t.Run("buffered delta write fails after refusal", func(t *testing.T) {
		f, sends := rejectionSSE(t, delta+delta+failed)
		w := &frameFailWriter{header: http.Header{}, failFrom: 2}
		AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
		require.Equal(t, 1, *sends)
		require.Equal(t, delta, w.body.String())
		u, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		require.Len(t, u, 1)
		require.Len(t, es, 1)
		requireCommitState(t, es[0], CommitSentAmbiguous)
		require.Equal(t, domain.Err429, es[0].ErrorType)
		require.Zero(t, f.sched.RuleEventsSubmitted())
	})

	t.Run("stale with read error in same batch", func(t *testing.T) {
		prior := delta + sseData("response.completed", t6RespDone)
		f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			_ = r.Body.Close()
			data := io.MultiReader(strings.NewReader(prior+failed), iotest.ErrReader(io.ErrUnexpectedEOF))
			return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(iotest.DataErrReader(data))}, nil
		}), "http", 1, true)
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, prior, w.Body.String())
		f.drain(t, 0, 200)
	})

	for _, lane := range rejectionLanes(true) {
		t.Run("first/"+lane.path, func(t *testing.T) {
			up, posts := newCodexRawSSESequenceUpstream(t, sseData("", quotaFailedFrame))
			f, hr, _ := newQuotaProxy(t, up.URL, "http", codexPATExt(10, "fixture"), pass)
			w := lane.serve(f)
			require.Equal(t, 1, posts.callsN())
			require.Equal(t, 429, w.Code)
			require.Equal(t, message, gjson.GetBytes(w.Body.Bytes(), "error.message").Str)
			require.Empty(t, w.Result().Header.Values("Retry-After"))
			row := f.drain(t, 1, 429)
			requireCommitState(t, row, CommitUpstreamResponded)
			// The original response.failed was classified before the quota refusal,
			// even though no frame reached the client or a conversion mapper.
			requireStreamObservation(t, row, 0, 0, new(true))
			hr.requireQuota(t, 10, 7)
		})
		t.Run("stale/"+lane.path, func(t *testing.T) {
			prior := created + delta + sseData("response.completed", t6RespDone)
			f, sends := rejectionSSE(t, prior+failed)
			w := lane.serve(f)
			require.Equal(t, 1, *sends)
			require.Equal(t, 200, w.Code)
			require.NotContains(t, w.Body.String(), "private-marker")
			require.NotContains(t, w.Body.String(), message)
			require.Contains(t, w.Body.String(), "Hello")
			if lane.dir == "" {
				require.Equal(t, prior, w.Body.String())
			} else if lane.dir == domain.ProtocolConvertGeminiToResp && !strings.Contains(lane.path, "alt=sse") {
				require.True(t, json.Valid(w.Body.Bytes()))
			}
			row := f.drain(t, 0, 200)
			require.EqualValues(t, 20, row.OutputTokens)
			require.Nil(t, row.Stream)
		})
	}

	for name, raw := range map[string]string{
		"over limit": quotaFailedFrame + strings.Repeat(" ", 256<<10),
		"bad JSON":   strings.TrimSuffix(quotaFailedFrame, "}"),
		"duplicate":  `{"type":"error","error":{"code":"insufficient_quota","code":"invalid_prompt","message":"private-marker"}}`,
	} {
		t.Run("unsafe/"+name, func(t *testing.T) {
			up, _ := newCodexRawSSESequenceUpstream(t, delta+sseData("", raw))
			f, hr, _ := newQuotaProxy(t, up.URL, "http", codexPATExt(10, "fixture"), pass)
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, 200, w.Code)
			require.True(t, strings.Contains(w.Body.String(), "event: error") && !strings.Contains(w.Body.String(), "private-marker"))
			require.NotContains(t, w.Body.String(), message)
			_, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Len(t, es, 1)
			require.NotEqual(t, domain.Err429, es[0].ErrorType)
			require.NotContains(t, *es[0].ErrorMessage, "private-marker")
			require.Empty(t, hr.statesFor(t, 10))
		})
	}

	for _, tr := range []domain.CodexResponsesTransport{"http", "ws"} {
		t.Run("selected object/"+tr.Name(), func(t *testing.T) {
			var up *httptest.Server
			if tr == domain.CodexResponsesTransportWS {
				up, _ = newCodexWSScriptUpstream(t, t6RespDelta, wsQuotaOuterRisk)
			} else {
				up, _ = newCodexRawSSESequenceUpstream(t, delta+sseData("error", wsQuotaOuterRisk))
			}
			f, hr, _ := newQuotaProxy(t, up.URL, tr, codexWSExt(10, "fixture-at", "fixture-rt"), pass)
			f.risk = newGatewayRisk(t, "observe")
			w := riskPost(f.Proxy, siwcGuardPayload, "session")
			require.Equal(t, 2, strings.Count(w.Body.String(), message))
			require.Empty(t, riskMarks(t, f.risk))
			hr.requireQuota(t, 10, 7)
			drainSurface(t, f.Proxy, &f.logs, &f.errs)
		})
	}

	t.Run("event code alone is not SDK evidence", func(t *testing.T) {
		f, sends := rejectionSSE(t, delta+sseData("error", `{"type":"error","code":"insufficient_quota","message":"ordinary rejection"}`))
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 1, *sends)
		require.Contains(t, w.Body.String(), "ordinary rejection")
		require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
		_, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		require.Len(t, es, 1)
		require.Equal(t, "ordinary rejection", *es[0].ErrorMessage)
	})

	t.Run("ordinary content", func(t *testing.T) {
		big := fmt.Sprintf(`{"delta":%q,"type":"response.output_text.delta"}`, strings.Repeat("x", 65536)+"insufficient_quota")
		wire := sseData("", big) + sseData("", `{"type":"response.function_call_arguments.delta","delta":"insufficient_quota"}`) +
			sseData("", `{"type":"response.output_item.done","item":{"error":{"code":"insufficient_quota","message":"ordinary"}}}`) + sseData("", t6RespDone)
		f, sends := rejectionSSE(t, wire)
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 1, *sends)
		require.True(t, w.Body.String() == wire)
		f.drain(t, 0, 200)
	})
}
