// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/coder/websocket"
	"github.com/openai/openai-go/responses"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// Both lanes use the real dispatcher and separate, synchronously drained stores.
func boundaryHTTP(t *testing.T, lane string, scripts ...string) (*retryFixture, *preDeliveryUpstream) {
	t.Helper()
	replies := make([]preDeliveryReply, len(scripts))
	for i, script := range scripts {
		replies[i] = preDeliveryReply{200, script}
	}
	if lane == "native" {
		return newStaticFailureFixture(t, replies...)
	}
	up, sends := newPreDeliveryUpstream(t, "/backend-api/codex/responses", replies...)
	return newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportHTTP, 2, true), sends
}

// A premature [DONE], malformed event or error object can hide the final error
// from the SDK even when a substring check for response.failed would pass.
func requireBoundaryError(t *testing.T, wire, message string) {
	t.Helper()
	_, err := decodeOpenAIEvents[responses.ResponseStreamEventUnion](wire)
	require.ErrorContains(t, err, message)
	require.Equal(t, 1, strings.Count(wire, "event: error\n"))
	require.Equal(t, 1, strings.Count(wire, "event: response.failed\n"))
	frames := sseFrames(t, wire)
	require.GreaterOrEqual(t, len(frames), 2)
	require.Equal(t, message, frames[len(frames)-2].Get("error.message").Str)
	require.Equal(t, message, frames[len(frames)-1].Get("response.error.message").Str)
}

// A public prelude binds the response without authorizing billable usage or correction.
func requireBoundInputFailure(t *testing.T, f *retryFixture, flow *flowCapture, wire string, row *domain.UsageLog) {
	t.Helper()
	require.Len(t, sseTopLevelTypes(wire), 65+2)
	require.Nil(t, row.CommitState)
	require.Equal(t, domain.Err4xx, row.ErrorType)
	attempts := f.attempts.snapshot()
	require.Len(t, attempts, 1)
	attempt := attempts[0]
	require.Equal(t, row.RequestID, attempt.RequestID)
	require.Equal(t, 400, attempt.StatusCode)
	require.Equal(t, string(domain.Err4xx), attempt.ErrorType)
	require.Equal(t, new("upstream_responded"), attempt.CommitState)
	obs := flow.snapshot()
	require.Len(t, obs, 1)
	require.False(t, obs[0].RevisedInput)
	f.requireReleased(t)
}

const boundaryMeta = "data: {\"type\":\"response.metadata\"}\n\n"
const boundaryPending = "data: {\"type\":\"response.metadata\",\"error\":null,\"probe\":\"private\"}\n\n"
const boundaryAdded = `{"type":"response.output_item.added","item":{"type":"message","id":"msg_1","content":[]}}`

func TestResponsesDeliveryBoundary(t *testing.T) {
	for _, lane := range []string{"native", "codex"} {
		delta, done := sseData("", retryDelta), sseData("", t6RespDone)
		residual := strings.TrimSuffix(sseData("", respTermDone), "\n")
		for _, tc := range []struct{ name, script, visible string }{
			{"delta_only", strings.TrimRight(delta, "\n"), preDeliveryOKScript},
			{"json_line_only", `{"object":"response","status":"completed"}` + "\n", preDeliveryOKScript},
			{"done_before_delta", "data:  \t[DONE]ignored\n\n" + delta + done, delta + done},
			{"done_after_delta", delta + "data: [DONE]\n\n" + done, delta + done},
			{"residual_after_content", delta + residual, delta},
			{"residual_after_terminal", done + residual, done},
			{"duplicate", done + sseData("", respTermDone), done + sseData("", respTermDone)},
			{"same_read", delta + done + preDeliveryOverloadFrame, delta + done},
			{"same_read_done", delta + done + "data: [DONE]\n\n" + preDeliveryOverloadFrame, delta + done + "data: [DONE]\n\n"},
		} {
			t.Run(lane+"/tail/"+tc.name, func(t *testing.T) {
				f, sends := boundaryHTTP(t, lane, tc.script, preDeliveryOKScript)
				w := f.serve(contResponsesReq(retryRequest))
				wire := w.Body.String()
				require.Equal(t, 200, w.Code)
				if tc.name == "delta_only" || tc.name == "json_line_only" {
					require.Equal(t, 2, sends.attempts())
					require.Equal(t, tc.visible, wire)
					requireAttemptRow(t, f.attempts.snapshot(), domain.Err5xx, 1)
					f.drain(t, 1, 200)
					return
				}
				require.Equal(t, 1, sends.attempts())
				if tc.name == "residual_after_content" {
					require.True(t, strings.HasPrefix(wire, tc.visible+"event: error\n"))
					requireBoundaryError(t, wire, msgTruncatedAfterContent)
					us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
					f.requireReleased(t)
					require.Len(t, us, 1)
					require.Len(t, es, 1)
					require.EqualValues(t, 5, us[0].OutputTokens)
					require.Equal(t, domain.ErrNetwork, es[0].ErrorType)
					requireStreamObservation(t, es[0], 0, len(delta), new(false))
					return
				}
				require.Equal(t, tc.visible, wire)
				row := f.drain(t, 0, 200)
				if lane == "native" && (tc.name == "residual_after_terminal" || tc.name == "duplicate") {
					require.EqualValues(t, 5, row.OutputTokens)
				} else {
					require.EqualValues(t, 20, row.OutputTokens)
				}
			})
		}
		for _, n := range []int{64, 65} {
			for _, tail := range []frameTail{tailLineOnly, tailNoTerm} {
				t.Run(fmt.Sprintf("%s/residual/%d/%d", lane, n, tail), func(t *testing.T) {
					prefix := strings.Repeat(boundaryMeta, n)
					fragment := string(frameEvent("response.completed", `{"type":"response.completed"`, tail).Raw)
					f, sends := boundaryHTTP(t, lane, prefix+fragment, preDeliveryOKScript)
					resp, wire := postPreDelivery(t, f.Proxy, retryRequest)
					require.Equal(t, 200, resp.StatusCode)
					if n == 64 {
						require.Equal(t, 2, sends.attempts())
						require.Len(t, sends.authSet(), 2)
						require.Equal(t, preDeliveryOKScript, wire)
						require.EqualValues(t, 10, f.drain(t, 1, 200).TotalTokens)
						return
					}
					require.Equal(t, 1, sends.attempts())
					require.True(t, strings.HasPrefix(wire, prefix+"event: error\n"), "residual joined the synthetic error: %q", strings.TrimPrefix(wire, prefix))
					requireBoundaryError(t, wire, "Upstream request failed")
					row := f.drain(t, 1, 0)
					requireCommitState(t, row, CommitUpstreamResponded)
					require.Equal(t, domain.Err5xx, row.ErrorType)
				})
			}
		}
		for _, tc := range []struct{ name, before, after string }{
			{"pending", "", preDeliveryOKScript},
			{"published", strings.Repeat(boundaryMeta, 65), preDeliveryOKScript},
			{"rejected", strings.Repeat(boundaryMeta, 65), sseData("error", inputReject)},
		} {
			t.Run(lane+"/order/"+tc.name, func(t *testing.T) {
				script := tc.before + boundaryPending + sseData("", boundaryAdded) + tc.after
				f, sends := boundaryHTTP(t, lane, script, preDeliveryOKScript)
				w := f.serve(contResponsesReq(retryRequest))
				require.Equal(t, 1, sends.attempts())
				require.Equal(t, 200, w.Code)
				if tc.name == "rejected" {
					require.True(t, strings.HasPrefix(w.Body.String(), tc.before+"event: error\n"))
					requireInputErrorFrames(t, w.Body.String(), "context_length_exceeded", "input too long")
					f.drain(t, 1, 400)
					return
				}
				require.Equal(t, script, w.Body.String())
				f.drain(t, 0, 200)
			})
		}
	}
	for _, tc := range []struct{ name, frame string }{
		{"added", boundaryAdded},
		{"early_done", `[DONE]`},
		{"code", `{"type":"response.metadata","error":{"code":"private-probe"}}`},
		{"null", `{"type":"response.metadata","error":null}`},
		{"mixed", `{"type":"response.metadata","pad":"` + strings.Repeat("x", 5000) + `","response":{"usage":{"probe":"private-probe"}}}`},
	} {
		for _, end := range []string{"1011", "quota"} {
			for _, opening := range []string{"overflow", "pair"} {
				t.Run("managed/"+tc.name+"/"+end+"/"+opening, func(t *testing.T) {
					frames := []string{t6RespCreated, progressFrame}
					if opening == "overflow" {
						frames = make([]string, 65)
						for i := range frames {
							frames[i] = protocolMetadataFrame
						}
					}
					visible := progressWire(frames...)
					if tc.name == "added" {
						visible += progressWire(tc.frame)
					}
					frames = append(frames, tc.frame)
					message, status := "Upstream request failed", 0
					if end == "quota" {
						frames = append(frames, codexWSQuotaNoStatusFrame)
						message, status = domain.ResponsesQuotaMessage, 429
					}
					up, ws := newCodexWSCloseUpstream(t, websocket.StatusInternalError, frames...)
					f, health, _ := newQuotaProxy(t, up.URL, "ws", siwcGuardExt(10, "fixture-at", "fixture-rt"))
					resp, wire := postPreDelivery(t, f.Proxy, reasoningRequest(true))
					require.Len(t, ws.framesSnapshot(), 1)
					require.Equal(t, 200, resp.StatusCode)
					requireBoundaryError(t, wire, message)
					require.NotContains(t, wire, "private-probe")
					require.NotContains(t, wire, "[DONE]")
					require.True(t, strings.HasPrefix(wire, visible+"event: error\n"))
					if opening == "overflow" {
						require.Equal(t, 65, strings.Count(wire, protocolMetadataFrame))
					}
					require.Equal(t, tc.name == "added", strings.Contains(wire, boundaryAdded))
					row := f.drain(t, 1, status)
					requireCommitState(t, row, CommitUpstreamResponded)
					if status == 429 {
						health.requireQuota(t, 10, 7)
					} else {
						require.Equal(t, domain.Err5xx, row.ErrorType)
					}
				})
			}
		}
	}
}

// Exercise identical read and budget boundaries for review and identity.
// Expire on a real Write or after the relay, never by racing a timer.
func terminalStream(t *testing.T, mode, script string, w *deliveryCutWriter) (http.RoundTripper, streamBudgetFunc) {
	t.Helper()
	var slot atomic.Pointer[h7BudgetCtx]
	var budget streamBudgetFunc
	calls, closed, expiryFlushes := 0, 0, -1
	expire := func() {
		expiryFlushes = w.flushes
		slot.Load().trigger()
	}
	switch mode {
	case "before_terminal", "before_flush", "after_flush":
		budget = replayBudget(&slot)
		if mode != "after_flush" {
			w.cancel = expire
			if mode == "before_flush" {
				w.cancelAt = len(script)
			}
		}
	}
	t.Cleanup(func() {
		require.Equal(t, 1, calls)
		require.Equal(t, 1, closed)
		if budget != nil {
			require.Equal(t, map[string]int{"before_terminal": 0, "before_flush": 1, "after_flush": 2}[mode], expiryFlushes)
		}
	})
	return roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		calls++
		var src io.Reader = strings.NewReader(script)
		if mode == "read_error" || mode == "read_error_done" {
			src = iotest.DataErrReader(io.MultiReader(src, iotest.ErrReader(io.ErrUnexpectedEOF)))
		}
		body := quotaCloseBody{src, func() {
			closed++
			if mode == "after_flush" {
				expire()
			}
		}}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
	}), budget
}

func independentResponse(t *testing.T, f *retryFixture, mode string) *responseEndWriter {
	t.Helper()
	const format = domain.FormatOpenAIResponses
	sel, _ := f.hold(t, format)
	w := &responseEndWriter{pressureDeadlineWriter: &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}, mode: mode}
	_, _, handled, _ := f.callers[format].Call(t.Context(), w, contResponsesReq(retryRequest), "no-owner", 10, time.Now(), sel, "fixture", []byte(retryRequest), true)
	require.True(t, handled)
	return w
}

// An independent Call owns even its final write. There is no dispatch to
// provide a deadline, retry or an alternate sink after the relay returns.
func TestResponsesPendingLimitDirectCall(t *testing.T) {
	prefix := strings.Repeat(boundaryMeta, 65)
	limit := boundaryPending + strings.Repeat(boundaryMeta, 64)
	for _, lane := range []string{"native", "codex"} {
		for _, tc := range []struct {
			name, script, visible, message string
			status                         int
		}{
			{"published", prefix + sseData("error", inputReject), prefix, "input too long", 400},
			{"limit", preDeliveryPingFrame + limit, ": keepalive\n", "Upstream request failed", 0},
		} {
			t.Run(lane+"/"+tc.name, func(t *testing.T) {
				f, sends := boundaryHTTP(t, lane, tc.script)
				w := independentResponse(t, f, "")
				require.Equal(t, 1, sends.attempts())
				if tc.name == "limit" {
					require.Zero(t, f.sched.RuleEventsSubmitted())
					f.sched.FlushRules()
					require.Empty(t, f.health.throttles())
				}
				require.True(t, strings.HasPrefix(w.Body.String(), tc.visible+"event: error\n"))
				requireBoundaryError(t, w.Body.String(), tc.message)
				requireCommitState(t, f.drain(t, 0, tc.status), CommitUpstreamResponded)
				require.Len(t, w.offsets, 1)
				require.Positive(t, w.offsets[0])
				require.LessOrEqual(t, w.offsets[0], managedWSWriteTimeout)
				require.Equal(t, 1, w.clears)
			})
		}
		t.Run(lane+"/late_budget", func(t *testing.T) {
			var budget atomic.Pointer[h7BudgetCtx]
			closed := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				body := quotaCloseBody{strings.NewReader(preDeliveryPingFrame + limit), func() {
					closed++
					budget.Load().trigger()
				}}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
			})
			f := newRetryFixture(t, rt, "http", 2, true)
			if lane == "native" {
				f.staticOnly(t, rt, "http://127.0.0.1:1")
			}
			f.streamBudget = replayBudget(&budget)
			w := independentResponse(t, f, "")
			require.Equal(t, 1, closed)
			require.Equal(t, ": keepalive\n", w.Body.String())
			require.Empty(t, w.offsets)
			require.Zero(t, f.sched.RuleEventsSubmitted())
			require.Equal(t, domain.ErrNetwork, f.drain(t, 0, 0).ErrorType, "teardown expiry revokes the write, not the capacity verdict")
		})
		t.Run(lane+"/deadline_failed", func(t *testing.T) {
			f, sends := boundaryHTTP(t, lane, prefix+limit)
			w := independentResponse(t, f, "set error")
			require.Equal(t, 1, sends.attempts())
			require.Equal(t, prefix, w.Body.String(), "a rejected deadline must not fall back to a bare write")
			require.Len(t, w.offsets, 1)
			require.Zero(t, w.clears)
			require.Zero(t, f.sched.RuleEventsSubmitted())
			require.Equal(t, domain.ErrNetwork, f.drain(t, 0, 0).ErrorType)
		})
	}
	for _, tc := range []struct {
		name, frame, message string
		status               int
	}{
		{"quota", quotaFailedFrame, domain.ResponsesQuotaMessage, 429},
		{"unsafe", strings.TrimSuffix(quotaFailedFrame, "}"), "upstream rejected request", 0},
	} {
		t.Run("codex/"+tc.name, func(t *testing.T) {
			up, sends := newCodexRawSSESequenceUpstream(t, prefix+sseData("", tc.frame))
			f, hr, _ := newQuotaProxy(t, up.URL, "http", codexPATExt(10, "fixture"))
			w := independentResponse(t, f, "")
			require.Equal(t, 1, sends.callsN())
			require.True(t, strings.HasPrefix(w.Body.String(), prefix+"event: error\n"))
			require.NotContains(t, w.Body.String(), "private-marker")
			requireBoundaryError(t, w.Body.String(), tc.message)
			requireCommitState(t, f.drain(t, 0, tc.status), CommitUpstreamResponded)
			if tc.status == 429 {
				require.Zero(t, f.sched.RuleEventsSubmitted())
				hr.requireQuota(t, 10, 7)
			} else {
				require.Empty(t, hr.statesFor(t, 10))
			}
			require.Len(t, w.offsets, 1)
			require.Equal(t, 1, w.clears)
		})
	}
}

func TestResponsesPendingLimit(t *testing.T) {
	limit := strings.Repeat(boundaryMeta, 64) + boundaryPending
	for _, lane := range []string{"native", "codex"} {
		for _, mode := range []string{"fresh", "history", "heartbeat", "published", "pending_first"} {
			t.Run(lane+"/"+mode, func(t *testing.T) {
				scripts := []string{limit, preDeliveryOKScript}
				var visible string
				ordinal := 1
				switch mode {
				case "history":
					scripts = append([]string{preDeliveryPreludeScript}, scripts...)
					visible, ordinal = ": keepalive\n", 2
				case "heartbeat":
					scripts[0] = preDeliveryPingFrame + limit
					visible = ": keepalive\n"
				case "published":
					visible = strings.Repeat(boundaryMeta, 65)
					scripts[0] = visible + boundaryPending + strings.Repeat(boundaryMeta, 64)
				case "pending_first":
					scripts[0] = boundaryPending + strings.Repeat(boundaryMeta, 64)
				}
				f, sends := boundaryHTTP(t, lane, scripts...)
				q, flow := wireObserverHarness(t, f.Proxy)
				w := &responseEndWriter{pressureDeadlineWriter: &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}}
				AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
				require.Equal(t, ordinal, sends.attempts())
				wire := w.Body.String()
				if visible == "" {
					require.Equal(t, 502, w.Code)
					require.Contains(t, wire, "Upstream request failed")
				} else {
					require.Equal(t, 200, w.Code)
					require.True(t, strings.HasPrefix(wire, visible+"event: error\n"))
					requireBoundaryError(t, wire, "Upstream request failed")
				}
				require.NotContains(t, wire, "private")
				require.NotContains(t, wire, "second-attempt-ok")
				require.Len(t, w.offsets, 1, "one bounded final write")
				require.Positive(t, w.offsets[0])
				require.LessOrEqual(t, w.offsets[0], managedWSWriteTimeout)
				require.Equal(t, mode == "heartbeat" || mode == "published", w.clears == 1)
				row := f.drain(t, ordinal, 0)
				require.Equal(t, domain.ErrNetwork, row.ErrorType)
				require.Contains(t, *row.ErrorMessage, "prelude")
				if visible == "" {
					requireCommitState(t, row, CommitNotSent)
				} else {
					requireCommitState(t, row, CommitUpstreamResponded)
				}
				attempts := f.attempts.snapshot()
				requireAttemptRow(t, attempts[ordinal-1:], domain.ErrNetwork, int64(ordinal))
				require.EqualValues(t, ordinal, *row.AttemptOrdinal)
				require.Len(t, flow.snapshot(), ordinal)
				require.False(t, flow.snapshot()[ordinal-1].IsCountedForQuality())
				require.Zero(t, q.GlobalInflight())
				f.sched.FlushRules()
				require.Empty(t, f.health.throttles())
			})
		}
	}
	// A reader returning the relay sentinel is a real upstream failure, not
	// this relay's capacity decision. A successor must still be eligible.
	t.Run("borrowed", func(t *testing.T) {
		calls := 0
		f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			calls++
			var body io.Reader = strings.NewReader(preDeliveryOKScript)
			if calls == 1 {
				body = io.MultiReader(strings.NewReader(boundaryMeta), iotest.ErrReader(sserelay.ErrPreludeLimit))
			}
			return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(body)}, nil
		}), "http", 2, true)
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 2, calls)
		require.Equal(t, preDeliveryOKScript, w.Body.String())
		f.drain(t, 1, 200)
	})
}
