// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/sserelay"
)

const replayAggregate = `{"model":"gpt-4o","input":"fixture","stream":false}`

// A released second reservation would also leave depth and concurrency at zero.
// Check the scheduler's use stamp, dispatch observations and admission events too.
func newReplayFixture(t *testing.T, rt http.RoundTripper) *retryFixture {
	t.Helper()
	f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 2, true)
	q, flow := wireObserverHarness(t, f.Proxy)
	t.Cleanup(func() {
		require.Zero(t, rejectedOf(NewDispatchObserverStats(f.Proxy)))
		require.Zero(t, q.GlobalInflight())
		if !t.Failed() {
			out := flow.snapshot()
			require.Len(t, out, 1)
			f.requireOneReservation(t, out[0].AccountID)
		}
	})
	return f
}

func (f *retryFixture) requireOneReservation(t *testing.T, accountID int64) {
	t.Helper()
	require.Zero(t, f.admission.account.Load())
	require.LessOrEqual(t, f.sched.RuleEventsSubmitted(), uint64(1))
	for _, a := range f.accounts {
		ri, ok := f.sched.Runtime(a.ID)
		require.True(t, ok)
		require.Equal(t, a.ID == accountID, ri.LastUsedAt != nil, "reservation of account %d", a.ID)
	}
}

func (f *retryFixture) replayFailure(t *testing.T, ws *codexWSUpstream, status int, commit CommitState) *domain.UsageLog {
	t.Helper()
	frames := ws.framesSnapshot() // excludes SDK prewarm
	require.Equal(t, 1, len(frames), "business creates")
	require.Equal(t, "response.create", gjsonString([]byte(frames[0]), "type"))
	require.Equal(t, 1, ws.upgradesN())
	row := f.drain(t, 1, status)
	requireCommitState(t, row, commit)
	require.Zero(t, row.TotalTokens)
	a := f.attempts.snapshot()[0]
	require.NotEmpty(t, row.RequestID)
	require.Equal(t, row.RequestID, a.RequestID)
	require.Equal(t, row.AccountID, a.AccountID)
	require.NotNil(t, row.AttemptOrdinal)
	require.EqualValues(t, 1, *row.AttemptOrdinal)
	require.EqualValues(t, 1, a.Ordinal)
	require.Equal(t, status, a.StatusCode)
	require.Equal(t, string(row.ErrorType), a.ErrorType)
	return row
}

func (f *retryFixture) nativeFailure(t *testing.T, first string) []byte {
	t.Helper()
	c, done := f.openWS(t, first)
	frame := readResponsesWSFrame(t, c)
	require.Equal(t, "error", gjsonString(frame, "type"))
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	waitAdmissionWSDone(t, done)
	return frame
}

// These small frames flush in one write. Close before sending, report failure
// after the peer read the frame, or let the pump fill its queue and close the
// socket before the SDK consumer can start taking frames.
type replayWriteBarrier struct {
	io.ReadWriteCloser
	skipPrewarm      bool
	closeBeforeWrite bool
	read             <-chan struct{}
	closed           chan struct{}
	afterClose       func() error // inject a later deadline or write failure before returning
}

func (b *replayWriteBarrier) Write(p []byte) (int, error) {
	if b.closeBeforeWrite && !b.skipPrewarm {
		_ = b.ReadWriteCloser.Close()
		return b.ReadWriteCloser.Write(p)
	}
	n, err := b.ReadWriteCloser.Write(p)
	if err != nil || b.skipPrewarm {
		b.skipPrewarm = false
		return n, err
	}
	select {
	case <-b.read:
		return n, net.ErrClosed
	case <-b.closed:
		if b.afterClose != nil {
			return n, b.afterClose()
		}
		return n, nil
	case <-time.After(5 * time.Second):
		return n, fmt.Errorf("WS write barrier timed out")
	}
}

func (b *replayWriteBarrier) Close() error {
	if b.closed != nil {
		close(b.closed)
	}
	return b.ReadWriteCloser.Close()
}

func gateReplayWrite(rt http.RoundTripper, skipPrewarm bool, read <-chan struct{}) http.RoundTripper {
	return roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		res, err := rt.RoundTrip(r)
		if err == nil && res.StatusCode == http.StatusSwitchingProtocols {
			b := &replayWriteBarrier{ReadWriteCloser: res.Body.(io.ReadWriteCloser), skipPrewarm: skipPrewarm, read: read}
			if read == nil {
				b.closed = make(chan struct{})
			}
			res.Body = b
		}
		return res, err
	})
}

func (f *retryFixture) staticOnly(t *testing.T, rt http.RoundTripper, url string) {
	t.Helper()
	f.staticSecond(t, rt)
	tpl := *f.accounts[1].Template
	tpl.BaseURL = url
	for i := range f.accounts {
		f.accounts[i] = contAcc(int64(i+1), &tpl, "fixture", url)
	}
	f.reload(t)
}

func TestWSReplayBoundary(t *testing.T) {
	for _, tc := range []struct{ lane, body string }{
		{"aggregate", replayAggregate}, {"stream", retryRequest}, {"native", ""}, {"static", ""},
	} {
		t.Run("late_write/"+tc.lane, func(t *testing.T) {
			read := make(chan struct{}, 2)
			ws := &codexWSUpstream{last: 200, onCreate: func(*websocket.Conn) { read <- struct{}{} }}
			up := newCodexWSServer(t, ws)
			rt := gateReplayWrite(newEgressRewriteTransport(t, up.URL), tc.body != "", read)
			f := newReplayFixture(t, rt)
			if tc.lane == "static" {
				f.staticOnly(t, rt, up.URL)
			}
			if tc.body == "" {
				f.nativeFailure(t, wsRoundCreate)
			} else {
				require.Equal(t, 502, f.serve(contResponsesReq(tc.body)).Code)
			}
			require.Empty(t, read)
			row := f.replayFailure(t, ws, 0, CommitNotSent)
			require.Equal(t, domain.ErrNetwork, row.ErrorType)
			require.NotNil(t, row.ErrorMessage)
			require.Contains(t, *row.ErrorMessage, net.ErrClosed.Error())
		})
	}

	for _, tc := range []struct{ name, body, frame string }{
		{"aggregate", replayAggregate, ""}, {"stream", retryRequest, ""},
		{"native", "", ""}, {"converted", "", ""},
		{"held_prelude", retryRequest, t6RespCreated}, {"no_close_frame", retryRequest, ""},
		{"incomplete_missing_status", replayAggregate, `{"type":"response.incomplete","response":{"id":"resp_t6","usage":{"input_tokens":1,"output_tokens":2}}}`},
		{"multiline_terminal", retryRequest, "{\"type\":\"response.completed\",\"response\":{\"id\":\"resp_\ninvalid\"}}"},
		{"aggregate_marshal", replayAggregate, "{\"type\":\"response.completed\",\"response\":{\"usage\":{\"detail\":\"bad\nfield\"}}}"},
	} {
		t.Run("no_result/"+tc.name, func(t *testing.T) {
			ws := &codexWSUpstream{last: 200, closeCode: websocket.StatusInternalError, frameScript: []string{}}
			if tc.name == "no_close_frame" {
				ws.onCreate = func(*websocket.Conn) {} // CloseNow, no WS close frame
			} else if tc.frame != "" {
				ws.frameScript = []string{tc.frame}
			}
			up := newCodexWSServer(t, ws)
			f := newReplayFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL))
			switch tc.name {
			case "native":
				f.nativeFailure(t, wsRoundCreate)
			case "converted":
				f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
				w := postChatConv(t, f.Proxy, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`, nil)
				require.Equal(t, 502, w.Code)
			default:
				w := f.serve(contResponsesReq(tc.body))
				require.Equal(t, 502, w.Code)
				require.NotContains(t, w.Body.String(), "response.created")
			}
			row := f.replayFailure(t, ws, 0, CommitNotSent)
			require.NotNil(t, row.ErrorMessage)
			switch tc.name {
			case "held_prelude", "stream", "aggregate":
				require.Contains(t, *row.ErrorMessage, "ws close 1011")
			case "incomplete_missing_status":
				require.Contains(t, *row.ErrorMessage, "未收到 response.completed")
				require.NotContains(t, *row.ErrorMessage, "ws close")
			case "multiline_terminal":
				require.Contains(t, *row.ErrorMessage, "多行帧")
			case "aggregate_marshal":
				require.Contains(t, *row.ErrorMessage, "合成 responses 响应失败")
			}
		})
	}

	for _, phase := range []string{"prewarm", "aggregate", "dispatch"} {
		t.Run("backpressure/"+phase, func(t *testing.T) {
			frames := make([]string, 257) // one more than the SDK inbox
			for i := range frames {
				frames[i] = retryDelta
			}
			ws := &codexWSUpstream{last: 200, frameScript: frames}
			if phase == "prewarm" {
				ws.prewarmScript = frames
			}
			up := newCodexWSServer(t, ws)
			rt := gateReplayWrite(newProxyOfficialRewriteTransportWithAssert(t, up.URL), phase != "prewarm", nil)
			if phase == "dispatch" {
				f := newReplayFixture(t, rt)
				require.Equal(t, 502, f.serve(contResponsesReq(replayAggregate)).Code)
				row := f.replayFailure(t, ws, 0, CommitNotSent)
				require.NotNil(t, row.ErrorMessage)
				require.Contains(t, *row.ErrorMessage, domain.ErrUpstreamBackpressure.Error())
				return
			}
			f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 2, true)
			sel, _ := f.hold(t, domain.FormatOpenAIResponses)
			cred := sel.Handle.Credential()
			prep, call, err := f.codexRequestPrep(t.Context(), sel, &cred, []byte(replayAggregate))
			require.NoError(t, err)
			_, err = f.codex.ResponsesCall(t.Context(), prep, sel.Egress, call, sel.CodexResponsesTransport)
			require.ErrorIs(t, err, domain.ErrUpstreamBackpressure)
			pressure := sdkbridge.ResponsesWSBackpressure(err)
			require.Equal(t, "frames_timeout", pressure.Reason)
			require.Equal(t, 256, pressure.Frames)
			require.Positive(t, pressure.Wait)
			require.Zero(t, sdkbridge.ResponsesWSBackpressure(fmt.Errorf("borrowed: %w", err)))
			if phase == "aggregate" {
				require.True(t, sdkbridge.ResponsesRetryAdvice(err).Forbidden)
				require.Len(t, ws.framesSnapshot(), 1)
			} else {
				require.False(t, sdkbridge.ResponsesRetryAdvice(err).Forbidden)
				require.Zero(t, sdkbridge.ResponsesRetryAdvice(err))
				require.Empty(t, ws.framesSnapshot())
				testBorrowedPressure(t, err)
			}
		})
	}

	for _, phase := range []string{"dial", "prewarm", "native_prewrite"} {
		t.Run("before_create/"+phase, func(t *testing.T) {
			ws := &codexWSUpstream{last: 200, frameScript: []string{responsesWSCompletedFrame}}
			switch phase {
			case "dial":
				ws.steps = []int{503, 200}
			case "prewarm":
				ws.prewarmScript, ws.prewarmScriptLimit = []string{}, 1
			}
			up := newCodexWSServer(t, ws)
			f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportWS, 2, true)
			if phase == "native_prewrite" {
				f.codexWSTransportWrap = func(tr wsRelayTransport) wsRelayTransport {
					if ws.upgradesN() == 1 {
						tr.CloseNow() // Send sees a closed SDK connection before entering Write
					}
					return tr
				}
				c, done := f.openWS(t, wsRoundCreate)
				require.Equal(t, "response.completed", gjsonString(readResponsesWSFrame(t, c), "type"))
				readResponsesWSClose(t, c, websocket.StatusNormalClosure)
				waitAdmissionWSDone(t, done)
			} else {
				require.Equal(t, 200, f.serve(contResponsesReq(retryRequest)).Code)
			}
			require.Equal(t, 2, ws.upgradesN())
			require.Len(t, ws.framesSnapshot(), 1)
			row := f.drain(t, 1, 200)
			require.NotEqual(t, f.attempts.snapshot()[0].AccountID, row.AccountID)
		})
	}

	t.Run("native_prewrite_size", func(t *testing.T) {
		up, ws := newCodexWSScriptUpstream(t, responsesWSCompletedFrame)
		limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("x-codex-websocket-max-message-bytes", "16384")
			up.Config.Handler.ServeHTTP(w, r)
		}))
		defer limited.Close()
		// SDK local rejection abandons the dispatch without a flow outcome.
		f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, limited.URL), domain.CodexResponsesTransportWS, 2, true)
		frame := f.nativeFailure(t, strings.Replace(wsRoundCreate, `"hi"`, `"`+strings.Repeat("a", 17500)+`"`, 1))
		require.JSONEq(t, string(codexInvalidBodyFrame), string(frame))
		require.Equal(t, 1, ws.upgradesN())
		require.Empty(t, ws.framesSnapshot())
		require.Zero(t, f.sched.RuleEventsSubmitted())
		row := f.drain(t, 0, 400)
		require.Equal(t, domain.Err4xx, row.ErrorType)
		requireCommitState(t, row, CommitNotSent)
		f.requireOneReservation(t, row.AccountID)
	})

	t.Run("read_advice", testWSReadAdvice)
	t.Run("transport", testWSReplayTransport)
}

func testWSReadAdvice(t *testing.T) {
	up, ws := newCodexWSScriptUpstream(t, retryDelta, responsesWSCompletedFrame)
	f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportWS, 2, true)
	sel, _ := f.hold(t, domain.FormatOpenAIResponses)
	cred := sel.Handle.Credential()
	prep, call, err := f.codexRequestPrep(t.Context(), sel, &cred, []byte(retryRequest))
	require.NoError(t, err)
	resp, err := f.codex.StreamBodyCall(t.Context(), prep, sel.Egress, call, sel.CodexResponsesTransport)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.True(t, sdkbridge.ManagedWSBody(resp.Body))
	err = sserelay.Relay(t.Context(), httptest.NewRecorder(), resp.Body, sserelay.Config{MaxLineBytes: 32})
	require.ErrorIs(t, err, sserelay.ErrLineTooLong)
	require.Len(t, ws.framesSnapshot(), 1)
	require.True(t, codexReadAdvice(t.Context(), resp.Body, err).Forbidden)
	require.False(t, codexReadAdvice(t.Context(), resp.Body, context.DeadlineExceeded).Forbidden)

	// A budget observed after the SDK delivered a real refusal cannot veto it.
	refused, _ := newCodexWSScriptUpstream(t, wsErrFrame429)
	other := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, refused.URL), domain.CodexResponsesTransportWS, 2, true)
	body, err := other.streamFailure(t, domain.CodexResponsesTransportWS)
	require.Equal(t, 429, statusOf(err))
	late := newH7BudgetCtx(t.Context())
	late.trigger()
	require.False(t, codexReadAdvice(late, body, err).Forbidden)
}

func replayBudget(slot *atomic.Pointer[h7BudgetCtx]) streamBudgetFunc {
	return func(parent context.Context) (context.Context, context.CancelFunc) {
		b := newH7BudgetCtx(parent)
		slot.Store(b)
		return b, b.trigger
	}
}

func testWSReplayTransport(t *testing.T) {
	// Valid JSON passes the SDK aggregate but overflows float64 during conversion.
	const overflow = `{"type":"response.completed","response":{"id":"resp_t6","model":"gpt-4o","status":"completed","usage":{"input_tokens":1,"output_tokens":2,"detail":1e1000}}}`
	for _, leg := range []string{"ws", "http", "fallback_1009"} {
		for _, phase := range []string{"budget", "render", "render_partial"} {
			t.Run(leg+"/"+phase, func(t *testing.T) {
				var budget atomic.Pointer[h7BudgetCtx]
				terminal, attempts := overflow, 2
				if phase == "render_partial" {
					terminal, attempts = strings.ReplaceAll(overflow, "completed", "incomplete"), 1
				}
				events := []string{t6RespCreated, terminal}
				ws := &codexWSUpstream{last: 200, frameScript: events}
				if leg == "fallback_1009" {
					ws.frameScript, ws.closeCode = []string{}, websocket.StatusMessageTooBig
				} else if phase == "budget" {
					ws.onCreate = func(*websocket.Conn) { budget.Load().trigger() }
				}
				up := newCodexWSServer(t, ws)
				rt := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
				var f *retryFixture
				if leg == "ws" {
					f = newReplayFixture(t, rt)
				} else {
					post, httpUp := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: events})
					httpRT := newProxyOfficialRewriteTransportWithAssert(t, post.URL)
					transport := domain.CodexResponsesTransportHTTP
					if leg == "fallback_1009" {
						transport = domain.CodexResponsesTransportWS
					}
					f = newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
						if r.Method != http.MethodPost {
							return rt.RoundTrip(r)
						}
						resp, err := httpRT.RoundTrip(r)
						if err == nil && phase == "budget" {
							resp.Body = &replayBudgetBody{resp.Body, budget.Load()}
						}
						return resp, err
					}), transport, 2, true)
					defer func() { require.Equal(t, attempts, httpUp.callsN(), "HTTP POSTs") }()
				}
				var w *httptest.ResponseRecorder
				var status int
				if phase == "budget" {
					f.streamBudget = replayBudget(&budget)
					r := contResponsesReq(retryRequest)
					w = f.serve(r)
					require.NoError(t, r.Context().Err())
				} else {
					status = 500
					f.cfg.BillingCapture = true
					f.bill = riskHooks(t)
					f.key("ck-1", 1, domain.ProtocolConvertMessToResp)
					w = postAnthropicConv(t, f.Proxy, `{"model":"gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
				}
				require.Equal(t, 502, w.Code)
				var row *domain.UsageLog
				switch leg {
				case "ws":
					commit := CommitNotSent
					if phase != "budget" {
						commit = CommitUpstreamResponded
					}
					row = f.replayFailure(t, ws, status, commit)
				case "http":
					require.Zero(t, ws.upgradesN())
					row = f.drain(t, attempts, status)
				case "fallback_1009":
					require.Len(t, ws.framesSnapshot(), attempts)
					row = f.drain(t, attempts, status)
				}
				if phase == "budget" {
					require.Equal(t, domain.ErrTimeout, row.ErrorType)
				} else {
					require.NotNil(t, row.ErrorMessage)
					require.Contains(t, *row.ErrorMessage, "protocol response conversion failed")
					require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream request failed"}}`, w.Body.String())
					for _, a := range f.attempts.snapshot() {
						require.Equal(t, row.ErrorMessage, a.ErrorMessage)
					}
				}
			})
		}
	}
}

// Trigger only once a real POST has opened a 200 response, inside the body read.
type replayBudgetBody struct {
	io.ReadCloser
	budget *h7BudgetCtx
}

func (b *replayBudgetBody) Read([]byte) (int, error) {
	b.budget.trigger()
	return 0, b.budget.Err()
}

func TestWSReplayCancelTiming(t *testing.T) {
	t.Run("before_open", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var dials atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dials.Add(1)
			cancel() // the client cancels during the real upgrade, before any 101
		}))
		defer up.Close()
		f := newReplayFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL))
		w := f.serve(contResponsesReq(retryRequest).WithContext(ctx))
		require.EqualValues(t, 1, dials.Load())
		require.Empty(t, w.Body.String())
		require.Zero(t, f.sched.RuleEventsSubmitted())
		require.Equal(t, domain.ErrAbort, f.drain(t, 1, 499).ErrorType)
	})
	for _, phase := range []string{"after_open", "heartbeat_close", "heartbeat_budget"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var budget atomic.Pointer[h7BudgetCtx]
			w := &gateWriter{header: make(http.Header), first: make(chan struct{}), release: make(chan struct{})}
			close(w.release)
			ws := &codexWSUpstream{last: 200}
			ws.onCreate = func(c *websocket.Conn) {
				select {
				case <-w.first: // the SDK already returned its synthetic 200
				case <-time.After(5 * time.Second):
					t.Error("no heartbeat")
					return
				}
				switch phase {
				case "after_open":
					cancel()
				case "heartbeat_budget":
					budget.Load().trigger()
				case "heartbeat_close":
					_ = c.Close(websocket.StatusInternalError, "")
				}
			}
			up := newCodexWSServer(t, ws)
			f := newReplayFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL))
			if phase == "heartbeat_budget" {
				f.streamBudget = replayBudget(&budget)
			}
			f.cfg.StreamKeepaliveInterval = 10 * time.Millisecond
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(ctx))
			require.Equal(t, http.StatusOK, w.status)
			require.True(t, strings.HasPrefix(w.body.String(), ": keepalive\n"))
			if phase == "heartbeat_close" {
				require.Equal(t, 1, strings.Count(w.body.String(), "event: error"))
				require.Equal(t, 1, countType(sseTopLevelTypes(w.body.String()), "response.failed"))
				f.replayFailure(t, ws, 0, CommitUpstreamResponded)
				return
			}
			require.Empty(t, sseTopLevelTypes(w.body.String()))
			require.Len(t, ws.framesSnapshot(), 1)
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.requireReleased(t)
			require.Empty(t, us)
			require.Len(t, es, 1)
			require.Empty(t, f.attempts.snapshot())
			row := es[0]
			require.Zero(t, row.Cost)
			if phase == "after_open" {
				require.Equal(t, 200, row.StatusCode)
				require.Equal(t, domain.ErrAbort, row.ErrorType)
				require.Zero(t, f.sched.RuleEventsSubmitted())
			} else {
				require.Equal(t, domain.ErrTimeout, row.ErrorType)
			}
		})
	}
}
