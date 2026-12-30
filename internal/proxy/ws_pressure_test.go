// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/egressapi"
)

func pressureFrames(first string) []string {
	frames := make([]string, 257)
	for i := range frames {
		frames[i] = retryDelta
	}
	frames[0] = first
	return frames
}

func TestWSPressureDispatch(t *testing.T) {
	for _, phase := range []string{"prewarm", "prewarm_then_budget", "write", "aggregate", "read", "delivered", "delivered_then_budget", "converted", "budget_first"} {
		t.Run(phase, func(t *testing.T) {
			var budget atomic.Pointer[h7BudgetCtx]
			var posts atomic.Int32
			prewarm := strings.HasPrefix(phase, "prewarm")
			frames := pressureFrames(retryDelta)
			ws := &codexWSUpstream{last: 200, frameScript: frames}
			body := retryRequest
			switch phase {
			case "prewarm", "prewarm_then_budget":
				ws.prewarmScript, ws.prewarmScriptLimit = frames, 1
			case "aggregate":
				body = replayAggregate
			case "read":
				// Hit the byte limit with just one held lifecycle frame. The
				// frame limit would also overflow the relay's prelude hold.
				ws.frameScript = []string{t6RespCreated, strings.Repeat(" ", 8<<20) + retryDelta}
			case "delivered":
				frames[0] = `{"type":"response.output_item.done","item":{"type":"web_search_call","id":"ws_1"}}`
			case "budget_first":
				ws.onCreate = func(*websocket.Conn) { budget.Load().trigger() }
			}
			up := newCodexWSServer(t, ws)
			base := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
			if phase != "budget_first" {
				base = gateReplayWrite(base, !prewarm, nil)
			}
			var line *domain.Proxy
			if phase == "write" {
				line = &domain.Proxy{ID: 7, Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 7007, Enabled: true}
			}
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					posts.Add(1)
					return nil, errors.New("unexpected fallback")
				}
				res, err := base.RoundTrip(r)
				if err == nil && phase == "prewarm_then_budget" {
					res.Body.(*replayWriteBarrier).afterClose = func() error { budget.Load().trigger(); return nil }
				} else if err == nil && line != nil {
					res.Body.(*replayWriteBarrier).afterClose = func() error {
						return &egressapi.ProxyFailure{Key: line.EgressSpec().Key(), Err: io.ErrClosedPipe}
					}
				}
				return res, err
			})
			f := newRetryFixtureWithProxy(t, rt, domain.CodexResponsesTransportWS, 2, line)
			if line != nil {
				bindEgressLines(f.accounts[0], []*domain.Proxy{line, {ID: 8, Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 7008, Enabled: true}})
				f.reload(t)
				pinWSRoute(f.Proxy, 1, 2)
			}
			q, flow := wireObserverHarness(t, f.Proxy)
			if phase == "prewarm" {
				f.qualityRecorder = nil
			}
			if strings.Contains(phase, "budget") {
				f.streamBudget = replayBudget(&budget)
			}
			w := httptest.NewRecorder()
			switch phase {
			case "converted":
				f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
				w = postChatConv(t, f.Proxy, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`, nil)
			case "delivered_then_budget":
				// The relay exits on ctx without asking the body for the cause.
				AIRouter(f.Proxy).ServeHTTP(recoveryWriter{w, func() { budget.Load().trigger() }}, contResponsesReq(body))
			default:
				w = f.serve(contResponsesReq(body))
			}
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.requireReleased(t)
			require.Zero(t, posts.Load())
			if line != nil {
				require.Len(t, es, 1)
				require.Contains(t, *es[0].ErrorMessage, "proxy_id=7")
				require.Contains(t, *es[0].ErrorMessage, "WS 业务帧写失败")
				sel, err := f.sched.Select(10, domain.FormatOpenAIResponses, "gpt-4o")
				require.NoError(t, err)
				defer sel.Handle.Release()
				require.Equal(t, es[0].AccountID, sel.AccountID)
				require.EqualValues(t, 7, *sel.ProxyID, "the selected line must not be isolated")
			}
			require.Equal(t, 1, ws.upgradesN())
			require.Len(t, ws.prewarmsSnapshot(), 1)
			if prewarm {
				require.Empty(t, ws.framesSnapshot())
			} else {
				require.Len(t, ws.framesSnapshot(), 1)
			}
			require.Len(t, es, 1)
			row := es[0]
			wantET := domain.ErrNetwork
			if strings.Contains(phase, "budget") {
				wantET = domain.ErrTimeout
			}
			require.Equal(t, wantET, row.ErrorType)
			require.Zero(t, row.TotalTokens)
			require.NotNil(t, row.ErrorMessage)
			require.NotContains(t, w.Body.String(), "codexsdk:")
			require.NotContains(t, w.Body.String(), "frames_timeout")
			obs := flow.snapshot()
			require.Len(t, obs, 1)
			o := obs[0]
			require.NoError(t, o.Validate())
			require.True(t, o.IsFailed())
			require.Equal(t, row.AccountID, o.AccountID)
			require.Zero(t, o.HTTPStatus)
			delivered := strings.HasPrefix(phase, "delivered") || phase == "converted"
			require.Equal(t, delivered, o.Terminal)
			if delivered {
				require.Equal(t, 200, w.Code)
				require.Contains(t, w.Body.String(), "hello")
				require.Empty(t, f.attempts.snapshot())
				require.Equal(t, CommitSentAmbiguous, o.Commit)
				requireCommitState(t, row, CommitSentAmbiguous)
				require.NotNil(t, row.TTFTMS)
				require.Len(t, us, 1)
				require.Equal(t, row.RequestID, us[0].RequestID)
				require.Equal(t, row.CreatedAt, us[0].CreatedAt)
				if phase == "delivered" {
					require.EqualValues(t, 1, row.CallCount)
					require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.failed"))
				}
			} else {
				require.Equal(t, 502, w.Code)
				require.Empty(t, us)
				require.Equal(t, CommitNotSent, o.Commit)
				requireCommitState(t, row, CommitNotSent)
				attempts := f.attempts.snapshot()
				require.Len(t, attempts, 1)
				require.Equal(t, row.RequestID, attempts[0].RequestID)
				require.Equal(t, string(wantET), attempts[0].ErrorType)
				require.Equal(t, "not_sent", *attempts[0].CommitState)
				if phase == "read" {
					require.NotNil(t, o.Timing.TTFTMS)
					require.Contains(t, *row.ErrorMessage, "bytes_timeout")
				}
			}
			require.Zero(t, q.GlobalInflight())
			require.Zero(t, rejectedOf(NewDispatchObserverStats(f.Proxy)))
			if phase != "prewarm" {
				rows := collectFlowRows(q)
				require.Len(t, rows, 1)
				require.True(t, rows[0].IsTerminal)
			}
			if phase == "budget_first" {
				require.True(t, o.IsCountedForQuality())
				require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
			} else {
				require.Zero(t, f.sched.RuleEventsSubmitted())
				require.False(t, o.IsCountedForQuality())
				require.Zero(t, snapshotQualityAttempts(q))
				if phase != "read" && wantET == domain.ErrNetwork {
					require.Contains(t, *row.ErrorMessage, "frames_timeout")
					require.Contains(t, *row.ErrorMessage, "wait_ms=")
				}
			}
		})
	}
}

// Keep both the real SDK pump and the gateway's own timeout (including the
// non-streaming one) on the same synctest clock. The peer waits for a create
// before writing any WS data, so the HTTP reader cannot buffer the first frame.
func pressureUpgrade(handler http.Handler) http.RoundTripper {
	return roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		server, client := net.Pipe()
		srv := &http.Server{Handler: handler}
		if err := srv.Serve(&filesPipeListener{conn: server}); err != net.ErrClosed {
			return nil, err
		}
		if err := r.Write(client); err != nil {
			return nil, err
		}
		resp, err := http.ReadResponse(bufio.NewReader(client), r)
		if err != nil {
			return nil, err
		}
		resp.Body = client
		return resp, nil
	})
}

func TestWSPressureBudget(t *testing.T) {
	for _, phase := range []string{"prewarm", "write", "aggregate", "relay", "read", "body_read"} {
		for _, order := range []string{"pressure_first", "budget_first"} {
			t.Run(phase+"/"+order, func(t *testing.T) {
				ws := &codexWSUpstream{last: 200, frameScript: pressureFrames(retryDelta)}
				if phase == "prewarm" {
					ws.prewarmScript = ws.frameScript
				}
				up := newCodexWSServer(t, ws)
				synctest.Test(t, func(t *testing.T) {
					testPressureBudget(t, ws, pressureUpgrade(up.Config.Handler), phase, order == "budget_first")
				})
			})
		}
	}
}

// In the read-error case let Relay consume the held prelude and observe the
// gateway deadline when it checks ctx.Err() to normalize the next read error.
// Unlike the early-stop case, that first event must leave a TTFT.
type pressureReadBudget struct {
	*h7BudgetCtx
	retired, triggered atomic.Bool
	reviewDone         <-chan struct{}
}

func (b *pressureReadBudget) Err() error {
	if b.retired.Load() {
		if b.h7BudgetCtx.Err() == nil {
			b.triggered.Store(true)
		}
		b.trigger()
		if b.reviewDone != nil {
			select {
			case <-b.reviewDone:
			case <-time.After(3 * time.Second):
				panic("review budget never expired")
			}
		}
	}
	return b.h7BudgetCtx.Err()
}

type pressureDeadlineWriter struct {
	*httptest.ResponseRecorder
	offsets      []time.Duration
	first        chan struct{}
	rejectExpiry bool
}

func (w *pressureDeadlineWriter) SetWriteDeadline(at time.Time) error {
	w.offsets = append(w.offsets, time.Until(at))
	if w.first != nil && !at.IsZero() && !at.After(time.Now()) {
		close(w.first)
		if w.rejectExpiry {
			return http.ErrNotSupported
		}
	}
	return nil
}

func pressureBudgetFixture(t *testing.T, ws *codexWSUpstream, pipe http.RoundTripper, phase string, budgetFirst bool, first string) (*retryFixture, string) {
	limit := 3 * time.Second
	if budgetFirst {
		limit = time.Second
	}
	prewarm := phase == "prewarm"
	base := gateReplayWrite(pipe, !prewarm, nil)
	var readBudget pressureReadBudget
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, r.Method)
		if phase == "read" && budgetFirst {
			// The relay is already waiting in Body.Read for the second event
			// when the real gateway timer fires, before the peer's burst.
			ws.onCreate = func(c *websocket.Conn) {
				if err := c.Write(t.Context(), websocket.MessageText, []byte(t6RespCreated)); err != nil {
					t.Error(err)
					return
				}
				<-r.Context().Done()
				for _, frame := range ws.frameScript {
					if c.Write(t.Context(), websocket.MessageText, []byte(frame)) != nil {
						return
					}
				}
			}
			return pipe.RoundTrip(r)
		}
		start := time.Now()
		resp, err := base.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		resp.Body.(*replayWriteBarrier).afterClose = func() error {
			require.Equal(t, min(limit, 2*time.Second), time.Since(start), "socket retirement")
			if phase == "read" {
				readBudget.retired.Store(true)
				return nil
			}
			// The upgrade inherited the actual gateway budget (also for aggregate).
			<-r.Context().Done()
			require.ErrorIs(t, r.Context().Err(), context.DeadlineExceeded)
			if phase == "write" {
				return io.ErrClosedPipe
			}
			return nil
		}
		return resp, nil
	})
	f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 2, true)
	body := retryRequest
	if phase == "aggregate" {
		body, f.cfg.UpstreamTimeout = replayAggregate, limit
	} else {
		f.cfg.UpstreamStreamTimeout = limit
	}
	if phase == "read" && !budgetFirst {
		ws.frameScript = []string{first, strings.Repeat(" ", 8<<20) + retryDelta}
		f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
			readBudget.h7BudgetCtx = newH7BudgetCtx(parent)
			return &readBudget, readBudget.trigger
		}
	}
	return f, body
}

func testPressureBudget(t *testing.T, ws *codexWSUpstream, pipe http.RoundTripper, phase string, budgetFirst bool) {
	f, body := pressureBudgetFixture(t, ws, pipe, phase, budgetFirst, t6RespCreated)
	prewarm := phase == "prewarm"
	n := 1
	if prewarm && budgetFirst {
		n = 2 // ordinary prewarm timeout still permits failover
	}
	if phase == "body_read" {
		testPressureBodyRead(t, f, budgetFirst)
	} else {
		_, flow := wireObserverHarness(t, f.Proxy)
		w := &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(body))
		if !budgetFirst {
			require.Equal(t, []time.Duration{10 * time.Second}, w.offsets, "only the final pressure sink owns the idle wire")
		}
		row := f.drain(t, n, 0)
		require.Equal(t, 502, w.Code)
		require.Equal(t, domain.ErrTimeout, row.ErrorType)
		requireCommitState(t, row, CommitNotSent)
		require.Zero(t, row.TotalTokens)
		obs, attempts := flow.snapshot(), f.attempts.snapshot()
		requirePressureFlow(t, f, obs, n, budgetFirst, false)
		require.Equal(t, row.AccountID, obs[n-1].AccountID)
		if n == 2 {
			require.NotEqual(t, obs[0].AccountID, obs[1].AccountID)
		}
		for i, o := range obs {
			require.False(t, o.Terminal)
			require.Equal(t, CommitNotSent, o.Commit)
			a := attempts[i]
			require.Equal(t, row.RequestID, a.RequestID)
			require.Equal(t, o.AccountID, a.AccountID)
			require.Equal(t, string(domain.ErrTimeout), a.ErrorType)
			require.Equal(t, "not_sent", *a.CommitState)
			require.NotNil(t, a.ErrorMessage)
			require.Equal(t, !budgetFirst, strings.Contains(*a.ErrorMessage, "_timeout wait_ms="))
			switch phase {
			case "prewarm":
				require.Contains(t, *a.ErrorMessage, "预热未完成")
			case "write":
				require.Contains(t, *a.ErrorMessage, "WS 业务帧写失败")
			case "aggregate":
				require.Contains(t, *a.ErrorMessage, "读取响应流失败")
			case "read", "relay":
				require.Equal(t, phase == "read", o.Timing.TTFTMS != nil)
				require.True(t, strings.HasPrefix(*a.ErrorMessage, context.DeadlineExceeded.Error()))
			}
		}
	}
	require.Equal(t, n, ws.upgradesN())
	require.Len(t, ws.prewarmsSnapshot(), n)
	if prewarm {
		require.Empty(t, ws.framesSnapshot())
	} else {
		require.Len(t, ws.framesSnapshot(), 1)
	}
}

// The read's budget closes after socket retirement, with no write in progress.
// Pressure must still bound the final sink; quota remains a real refusal.
func TestWSPressureQuotaReview(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix []string
		stage  int64
	}{
		{"pressure", []string{t6RespCreated}, 1},
		{"quota", []string{wsErrFrame429}, 2},
		{"quota_after_content", []string{retryDelta, wsErrFrame429}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, ws := newCodexWSScriptUpstream(t, append(tc.prefix, strings.Repeat(" ", 8<<20)+retryDelta)...)
			base := gateReplayWrite(newFirstFrameGuardTransport(t, up.URL), true, nil)
			w := &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
			b := &pressureReadBudget{}
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				resp, err := base.RoundTrip(r)
				if err == nil {
					resp.Body.(*replayWriteBarrier).afterClose = func() error { b.retired.Store(true); return nil }
				}
				return resp, err
			})
			mr := miniredis.RunT(t)
			f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, "ws", codexPATExt(10, "fixture"), nil)
			now := suspendForReview(t, mr, f)
			f.streamBudget = func(ctx context.Context) (context.Context, context.CancelFunc) {
				b.h7BudgetCtx = newH7BudgetCtx(ctx)
				return b, b.trigger
			}
			_, flow := wireObserverHarness(t, f.Proxy)
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
			require.Len(t, ws.framesSnapshot(), 1)
			require.Zero(t, f.sched.RuleEventsSubmitted())
			stage, until, next := reviewRecord(t, hr)
			require.Equal(t, tc.stage, stage)
			require.Zero(t, until)
			obs := flow.snapshot()
			require.Len(t, obs, 1)
			require.True(t, b.retired.Load())
			require.True(t, b.triggered.Load(), "budget expired at read normalization, not deferred cleanup")
			require.ErrorIs(t, b.h7BudgetCtx.Err(), context.DeadlineExceeded)
			require.NotEmpty(t, w.offsets)
			require.Positive(t, w.offsets[0]) // the only real write
			if tc.stage == 1 {
				require.Len(t, w.offsets, 1, "only the final pressure sink writes")
				require.LessOrEqual(t, w.offsets[0], 10*time.Second)
				require.Equal(t, now.Add(10*time.Minute).UnixMilli(), next)
				require.Equal(t, 502, w.Code)
				require.Equal(t, domain.ErrTimeout, f.drain(t, 1, 0).ErrorType)
				requirePressureFlow(t, f, obs, 1, false, false)
				return
			}
			require.Len(t, w.offsets, 2)
			require.Equal(t, time.Until(time.Time{}), w.offsets[1], "return the live block guard")
			require.Equal(t, now.Add(5*time.Hour).UnixMilli(), next)
			require.True(t, obs[0].IsCountedForQuality())
			if tc.name == "quota_after_content" {
				require.Equal(t, 200, w.Code)
				require.Contains(t, w.Body.String(), "hello")
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				require.Len(t, us, 1)
				require.Len(t, es, 1)
				require.Equal(t, 429, es[0].StatusCode)
				require.Equal(t, domain.ResponsesQuotaMessage, *es[0].ErrorMessage)
				return
			}
			require.Equal(t, 429, w.Code)
			require.Equal(t, domain.ResponsesQuotaMessage, *f.drain(t, 1, 429).ErrorMessage)
		})
	}
}

// An incomplete declaration vetoes disclosure but is not a refusal. The
// SDK's follow-up Next still sees the actual pressure on the next frame.
func TestWSPressurePartialQuota(t *testing.T) {
	const partial = `{"type":"error","headers":{"Retry-After":"5"},"error":{"code":"usage_limit_reached","message":"private-marker"}`
	require.Equal(t, sdkbridge.QuotaRejection{Unsafe: true}, sdkbridge.InspectResponsesFailure([]byte(partial)))
	for _, tc := range []struct{ name, body string }{{"aggregate", replayAggregate}, {"stream", retryRequest}} {
		t.Run(tc.name, func(t *testing.T) {
			frames := []string{partial, strings.Repeat(" ", 8<<20) + retryDelta}
			if tc.body == replayAggregate { // earlier aggregate veto must not mask either fact
				frames = append([]string{strings.Replace(retryTurn, `"status":429,`, "", 1)}, frames...)
			}
			up, ws := newCodexWSScriptUpstream(t, frames...)
			synctest.Test(t, func(t *testing.T) {
				rt := gateReplayWrite(pressureUpgrade(up.Config.Handler), true, nil)
				f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 2, true)
				_, flow := wireObserverHarness(t, f.Proxy)
				w := f.serve(contResponsesReq(tc.body))
				require.Equal(t, 502, w.Code)
				require.Empty(t, w.Header().Values("Retry-After"))
				require.NotContains(t, w.Body.String(), "bytes_timeout")
				row := f.replayFailure(t, ws, 0, CommitNotSent)
				require.Equal(t, domain.ErrNetwork, row.ErrorType)
				require.Contains(t, *row.ErrorMessage, "bytes_timeout")
				for _, text := range []string{w.Body.String(), *row.ErrorMessage, *f.attempts.snapshot()[0].ErrorMessage} {
					require.NotContains(t, text, "private-marker")
					require.NotContains(t, text, "usage_limit_reached")
				}
				requirePressureFlow(t, f, flow.snapshot(), 1, false, false)
				f.requireOneReservation(t, row.AccountID)
			})
		})
	}
}

func TestWSPressureQuotaReviewStatuslessFatal(t *testing.T) {
	up, ws := newCodexWSScriptUpstream(t, codexWSIneligibleFrame, strings.Repeat(" ", 8<<20)+retryDelta)
	base := gateReplayWrite(newFirstFrameGuardTransport(t, up.URL), true, nil)
	var budget pressureReadBudget
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(r)
		if err == nil {
			resp.Body.(*replayWriteBarrier).afterClose = func() error { budget.retired.Store(true); return nil }
		}
		return resp, err
	})
	mr := miniredis.RunT(t)
	f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, "ws", codexPATExt(10, "fixture"), nil)
	f.cfg.UpstreamStreamTimeout = 3 * time.Second
	suspendForReview(t, mr, f)
	var review context.Context
	f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
		review = parent
		budget.h7BudgetCtx = newH7BudgetCtx(parent)
		budget.reviewDone = parent.Done() // both budgets must expire before returning the consumed fatal
		return &budget, budget.trigger
	}
	_, flow := wireObserverHarness(t, f.Proxy)
	w := f.serve(contResponsesReq(retryRequest))
	us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	f.requireReleased(t)
	require.True(t, budget.retired.Load())
	require.ErrorIs(t, context.Cause(review), errGatewayUpstreamTimeout)
	require.ErrorIs(t, context.Cause(&budget), errGatewayUpstreamTimeout)
	require.Equal(t, 502, w.Code)
	require.Len(t, ws.framesSnapshot(), 1)
	require.Zero(t, f.sched.RuleEventsSubmitted())
	require.Empty(t, us)
	require.Len(t, es, 2) // account audit + exhaustion
	attempts, obs := f.attempts.snapshot(), flow.snapshot()
	require.Len(t, attempts, 1)
	require.Len(t, obs, 1)
	require.True(t, obs[0].AccountFatal)
	require.Equal(t, obs[0].AccountID, attempts[0].AccountID)
	require.Zero(t, attempts[0].StatusCode)
	// Fatal disables this candidate. Its receipt may no longer mutate quota state.
	ri, ok := f.sched.Runtime(obs[0].AccountID)
	require.True(t, ok)
	require.Equal(t, domain.StatusDisabled, ri.Status)
	stage, until, _ := reviewRecord(t, hr)
	require.EqualValues(t, 1, stage)
	require.Positive(t, until)
	for _, row := range es {
		require.Equal(t, attempts[0].RequestID, row.RequestID)
	}
	require.Equal(t, []string{"network", "network", "network"}, []string{attempts[0].ErrorType, string(es[0].ErrorType), string(es[1].ErrorType)})
}

func TestWSPressureReadRejectionRetryAfter(t *testing.T) {
	const limit = `{"type":"error","status":429,"headers":{"Retry-After":"37"},"error":{"code":"rate_limit_exceeded","message":"slow down"}}`
	for _, atBudget := range []bool{false, true} {
		t.Run(fmt.Sprintf("budget=%t", atBudget), func(t *testing.T) {
			ws := &codexWSUpstream{last: 200}
			up := newCodexWSServer(t, ws)
			synctest.Test(t, func(t *testing.T) {
				f, body := pressureBudgetFixture(t, ws, pressureUpgrade(up.Config.Handler), "read", false, limit)
				if !atBudget {
					f.streamBudget, f.cfg.FailoverAttempts = nil, 1
				}
				w := f.serve(contResponsesReq(body))
				require.Equal(t, 429, w.Code)
				require.Len(t, ws.framesSnapshot(), 1)
				row := f.drain(t, 1, 429)
				require.Equal(t, domain.Err429, row.ErrorType)
				require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
				f.requireOneReservation(t, row.AccountID)
				require.Equal(t, "37", w.Header().Get("Retry-After"))
			})
		})
	}
}

// Same retirement and budget as read/pressure_first, but the first Read now
// consumes a rejection. The deadline still vetoes replay, not attribution.
func TestWSPressureReadRejectionAtBudget(t *testing.T) {
	for _, tc := range []struct {
		name, first         string
		wire, status, rules int
		et                  domain.ErrorType
		fatal               bool
	}{
		{"ordinary", wsRoundLimit, 429, 429, 1, domain.Err429, false},
		{"ordinary_converted", wsRoundLimit, 429, 429, 1, domain.Err429, false},
		{"quota", wsErrFrame429, 429, 429, 0, domain.Err429, false},
		{"converted", wsErrFrame429, 429, 429, 0, domain.Err429, false},
		{"fatal", codexWSIneligible403Frame, 502, 403, 0, domain.Err4xx, true},
		{"fatal_without_status", codexWSIneligibleFrame, 502, 0, 0, domain.ErrNetwork, true},
		{"rejection", rejectionErr, 400, 400, 0, domain.Err4xx, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := &codexWSUpstream{last: 200}
			up := newCodexWSServer(t, ws)
			synctest.Test(t, func(t *testing.T) {
				f, _ := pressureBudgetFixture(t, ws, pressureUpgrade(up.Config.Handler), "read", false, tc.first)
				q, flow := wireObserverHarness(t, f.Proxy)
				lanes := rejectionLanes(true)
				lane := lanes[0] // includes encrypted reasoning history
				if strings.HasSuffix(tc.name, "converted") {
					lane = lanes[1]
				}
				w := lane.serve(f)
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				require.Empty(t, us)
				require.Equal(t, 1, ws.upgradesN())
				require.Len(t, ws.prewarmsSnapshot(), 1)
				require.Len(t, ws.framesSnapshot(), 1)
				obs, attempts := flow.snapshot(), f.attempts.snapshot()
				require.Len(t, obs, 1)
				require.Len(t, attempts, 1)
				o := obs[0]
				require.NoError(t, o.Validate())
				require.True(t, o.IsFailed())
				require.Equal(t, tc.wire, w.Code)
				require.EqualValues(t, tc.status, o.HTTPStatus)
				require.Equal(t, tc.fatal, o.AccountFatal)
				require.True(t, o.IsCountedForQuality())
				require.EqualValues(t, 1, snapshotQualityAttempts(q))
				require.Zero(t, q.GlobalInflight())
				require.Zero(t, rejectedOf(NewDispatchObserverStats(f.Proxy)))
				require.EqualValues(t, tc.rules, f.sched.RuleEventsSubmitted())
				rows := collectFlowRows(q)
				require.Len(t, rows, 1)
				require.True(t, rows[0].IsTerminal)
				require.Equal(t, string(tc.et), rows[0].Outcome)
				require.Equal(t, tc.status, attempts[0].StatusCode)
				require.Equal(t, string(tc.et), attempts[0].ErrorType)
				calls, id, reason := f.failures.snapshot()
				if tc.fatal {
					require.Equal(t, 1, calls)
					require.Equal(t, o.AccountID, id)
					require.Contains(t, reason, "subscription_sharing_user_not_eligible")
					require.Len(t, es, 2) // separate account audit and exhaustion
				} else {
					require.Zero(t, calls)
					require.Len(t, es, 1)
				}
				for _, row := range es {
					require.Equal(t, tc.status, row.StatusCode)
					require.Equal(t, tc.et, row.ErrorType)
					require.Zero(t, row.TotalTokens)
				}
				if tc.first == wsErrFrame429 {
					require.JSONEq(t, `{"error":{"type":"rate_limit_error","message":"Rate limit exceeded. Please try again later."}}`, w.Body.String())
					require.Empty(t, w.Header().Values("Retry-After"))
					require.Equal(t, domain.ResponsesQuotaMessage, *attempts[0].ErrorMessage)
					require.Equal(t, domain.ResponsesQuotaMessage, *es[0].ErrorMessage)
					requireCommitState(t, es[0], CommitUpstreamResponded)
				}
				require.NotContains(t, w.Body.String(), "subscription_sharing_user_not_eligible")
				require.NotContains(t, w.Body.String(), "private-marker")
				if tc.status == 400 {
					require.Contains(t, w.Body.String(), rejectionCode)
				}
			})
		})
	}
}

func TestWSPressureReadRejectionAfterContent(t *testing.T) {
	for _, tc := range []struct {
		name, first string
		rules       int
	}{
		{"ordinary", wsRoundLimit, 1},
		{"quota", wsErrFrame429, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := &codexWSUpstream{last: 200}
			up := newCodexWSServer(t, ws)
			synctest.Test(t, func(t *testing.T) {
				f, body := pressureBudgetFixture(t, ws, pressureUpgrade(up.Config.Handler), "read", false, tc.first)
				ws.frameScript = append([]string{retryDelta}, ws.frameScript...)
				q, flow := wireObserverHarness(t, f.Proxy)
				w := f.serve(contResponsesReq(body))
				require.Equal(t, 200, w.Code)
				require.Contains(t, w.Body.String(), "hello")
				require.NotContains(t, w.Body.String(), "event: error", "do not write after the budget expired")
				require.NotContains(t, w.Body.String(), "response.failed")
				require.Equal(t, 1, ws.upgradesN())
				require.Len(t, ws.prewarmsSnapshot(), 1)
				require.Len(t, ws.framesSnapshot(), 1)
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				require.Empty(t, f.attempts.snapshot())
				require.Len(t, es, 1)
				require.Len(t, us, 1)
				require.Equal(t, us[0].RequestID, es[0].RequestID)
				requireCommitState(t, es[0], CommitSentAmbiguous)
				require.Equal(t, 429, es[0].StatusCode)
				require.Equal(t, domain.Err429, es[0].ErrorType)
				require.EqualValues(t, tc.rules, f.sched.RuleEventsSubmitted())
				if tc.first == wsErrFrame429 {
					require.Equal(t, domain.ResponsesQuotaMessage, *es[0].ErrorMessage)
					require.Equal(t, domain.ResponsesQuotaMessage, *us[0].ErrorMessage)
					require.NotContains(t, w.Body.String(), "usage_limit_reached")
					require.NotContains(t, w.Body.String(), "You've reached")
				}
				require.NotContains(t, *es[0].ErrorMessage, "wait_ms=")
				require.Zero(t, q.GlobalInflight())
				require.EqualValues(t, 1, snapshotQualityAttempts(q))
				obs := flow.snapshot()
				require.Len(t, obs, 1)
				require.True(t, obs[0].Terminal && obs[0].IsFailed() && obs[0].IsCountedForQuality())
			})
		})
	}
}

type pressureBorrowedRead struct {
	budget *h7BudgetCtx
	prior  error
}

func (b pressureBorrowedRead) Read([]byte) (int, error) {
	b.budget.trigger()
	return 0, b.prior
}

func TestWSPressureBudgetDoesNotRestoreBorrowedFatal(t *testing.T) {
	up, _ := newCodexWSScriptUpstream(t, codexWSIneligible403Frame)
	original := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportWS, 1, true)
	_, prior := original.streamFailure(t, domain.CodexResponsesTransportWS)
	require.True(t, sdkbridge.IsFatal(prior))
	for _, leg := range []domain.CodexResponsesTransport{domain.CodexResponsesTransportHTTP, domain.CodexResponsesTransportWS} {
		t.Run(string(leg), func(t *testing.T) {
			up, ws := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
			base := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
			var budget atomic.Pointer[h7BudgetCtx]
			posts := 0
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost {
					return base.RoundTrip(r)
				}
				posts++
				body := io.NopCloser(pressureBorrowedRead{budget.Load(), prior})
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
			}), leg, 2, true)
			f.streamBudget = replayBudget(&budget)
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, 502, w.Code)
			require.Equal(t, 2, posts, "ordinary HTTP timeout retains failover")
			if leg == domain.CodexResponsesTransportWS {
				require.Len(t, ws.framesSnapshot(), 2, "one lazy POST per real peer 1009")
			} else {
				require.Zero(t, ws.upgradesN())
			}
			require.Zero(t, recorderCalls(&f.failures))
			require.EqualValues(t, 2, f.sched.RuleEventsSubmitted())
			require.Equal(t, domain.ErrTimeout, f.drain(t, 2, 0).ErrorType)
		})
	}
}

// A budget-first failure is sampled, but the original business-byte timeout
// exemption suppresses health only. A pressure-first failure is never sampled.
func requirePressureFlow(t *testing.T, f *retryFixture, obs []AttemptOutcome, n int, budgetFirst, delivered bool) {
	t.Helper()
	require.Len(t, obs, n)
	for _, o := range obs {
		require.NoError(t, o.Validate())
		require.True(t, o.IsFailed())
		require.Zero(t, o.HTTPStatus)
		require.Equal(t, budgetFirst, o.IsCountedForQuality())
	}
	q := f.qualityRecorder
	want := 0
	if budgetFirst {
		want = n
	}
	require.EqualValues(t, want, snapshotQualityAttempts(q))
	if delivered {
		want = 0
	}
	require.EqualValues(t, want, f.sched.RuleEventsSubmitted())
	require.Zero(t, q.GlobalInflight())
	require.Zero(t, rejectedOf(NewDispatchObserverStats(f.Proxy)))
	rows := collectFlowRows(q)
	require.Len(t, rows, n)
	for _, row := range rows {
		require.Equal(t, int(row.Ordinal) == n, row.IsTerminal)
	}
}

// The real relay above stops before calling Body.Read on an expired ctx. Run
// the same exchange directly to verify the other consumer: the accepted prefix
// still precedes DeadlineExceeded; only the actual body can attest the winner.
func testPressureBodyRead(t *testing.T, f *retryFixture, budgetFirst bool) {
	sel, _ := f.hold(t, domain.FormatOpenAIResponses)
	cred := sel.Handle.Credential()
	ctx, cancel := f.streamBudgetCtx(t.Context())
	defer cancel()
	prep, call, err := f.codexRequestPrep(ctx, sel, &cred, []byte(retryRequest))
	require.NoError(t, err)
	resp, err := f.codex.StreamBodyCall(ctx, prep, sel.Egress, call, sel.CodexResponsesTransport)
	require.NoError(t, err)
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.ErrorIs(t, context.Cause(ctx), errGatewayUpstreamTimeout)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, 256, countType(sseTopLevelTypes(string(data)), "response.output_text.delta"))
	require.True(t, codexReadAdvice(ctx, resp.Body, err).Forbidden)
	require.Empty(t, sdkbridge.ResponsesWSBackpressure(err).Reason)
	p := sdkbridge.ResponsesWSBodyBackpressure(resp.Body)
	if budgetFirst {
		require.Zero(t, p)
	} else {
		require.Equal(t, "frames_timeout", p.Reason)
		require.Equal(t, 2*time.Second, p.Wait)
	}
}

// The consumer sees this first event even when the pump has already given up
// on the tail. Neither a real rejection nor a rendering error is backpressure.
func TestWSPressureAcceptedPrefix(t *testing.T) {
	for _, tc := range []struct {
		name, frame    string
		status, tokens int
	}{
		{"refusal", rejectionErr, 400, 0},
		{"render", "{\"type\":\"response.completed\",\"response\":{\"id\":\"resp_\ninvalid\"}}", 0, 0},
		{"incomplete", `{"type":"response.incomplete","response":{"id":"resp_i","status":"incomplete","usage":{"input_tokens":1,"output_tokens":2}}}`, 200, 3},
		{"failed", `{"type":"response.failed","response":{"id":"resp_f","status":"failed","usage":{"input_tokens":1,"output_tokens":2}}}`, 200, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := &codexWSUpstream{last: 200, frameScript: pressureFrames(tc.frame)}
			up := newCodexWSServer(t, ws)
			f := newRetryFixture(t, gateReplayWrite(newProxyOfficialRewriteTransportWithAssert(t, up.URL), true, nil), domain.CodexResponsesTransportWS, 2, true)
			q, flow := wireObserverHarness(t, f.Proxy)
			w := f.serve(contResponsesReq(retryRequest))
			attempts := 1
			if tc.status == 200 {
				attempts = 0
				require.Equal(t, 200, w.Code)
				require.Equal(t, 1, countType(sseTopLevelTypes(w.Body.String()), "response."+tc.name))
			} else if tc.status == 400 {
				require.Equal(t, 400, w.Code)
				require.Contains(t, w.Body.String(), rejectionCode)
			} else {
				require.Equal(t, 502, w.Code)
				require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
			}
			row := f.drain(t, attempts, tc.status)
			require.EqualValues(t, tc.tokens, row.TotalTokens)
			require.Len(t, ws.framesSnapshot(), 1)
			require.Len(t, flow.snapshot(), 1)
			require.EqualValues(t, 1, snapshotQualityAttempts(q))
			require.Zero(t, q.GlobalInflight())
		})
	}
}

// Hold Output after (not before) its first visible write. A heartbeat has
// committed the wire but still has zero business bytes at this point.
type pressureFlushGate struct {
	*httptest.ResponseRecorder
	first, release chan struct{}
}

func (w *pressureFlushGate) Flush() {
	w.ResponseRecorder.Flush()
	select {
	case <-w.first:
	default:
		close(w.first)
		<-w.release
	}
}

type pressureHeartbeatWriter struct {
	*filesBlockedWriter
	started chan struct{}
	stall   bool
}

func (w *pressureHeartbeatWriter) Write(p []byte) (int, error) {
	select {
	case <-w.started:
	default:
		close(w.started)
	}
	if w.stall {
		return w.filesBlockedWriter.Write(p)
	}
	return w.ResponseRecorder.Write(p)
}

// The WS read delivers a real rejection while the heartbeat owns the writer.
// Its side effect must survive the join, not replace the downstream abort.
func TestWSPressureHeartbeatRejection(t *testing.T) {
	for _, tc := range []struct{ name, frame string }{{"fatal", codexWSIneligibleFrame}, {"quota", wsErrFrame429}} {
		for _, stall := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stall=%t", tc.name, stall), func(t *testing.T) {
				server, peer := net.Pipe()
				defer server.Close()
				defer peer.Close()
				watchdog := time.AfterFunc(16*time.Second, func() { _ = peer.Close() })
				defer watchdog.Stop()
				w := &pressureHeartbeatWriter{&filesBlockedWriter{ResponseRecorder: httptest.NewRecorder(), filesDeadlineConn: &filesDeadlineConn{Conn: server}}, make(chan struct{}), stall}
				ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
					select {
					case <-w.started:
					case <-time.After(3 * time.Second):
						t.Error("heartbeat missing")
						return
					}
					if err := c.Write(t.Context(), websocket.MessageText, []byte(tc.frame)); err != nil {
						t.Error(err)
					}
					_, _, _ = c.Read(t.Context())
				}}
				up := newCodexWSServer(t, ws)
				rt := newFirstFrameGuardTransport(t, up.URL)
				var f *retryFixture
				var hr *healthReadback
				if tc.name == "quota" {
					f, hr, _ = newQuotaProxyTransport(t, rt, "ws", codexPATExt(10, "fixture"))
				} else {
					f = newRetryFixture(t, rt, "ws", 1, true)
				}
				f.cfg.StreamKeepaliveInterval = 100 * time.Millisecond
				AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				require.Len(t, ws.framesSnapshot(), 1)
				require.Empty(t, us)
				require.Zero(t, f.sched.RuleEventsSubmitted())
				if stall {
					require.ErrorIs(t, w.err, os.ErrDeadlineExceeded)
					require.Empty(t, f.attempts.snapshot())
					require.Len(t, es, 1)
					require.Equal(t, 200, es[0].StatusCode)
					require.Equal(t, domain.ErrAbort, es[0].ErrorType)
				}
				if hr != nil {
					hr.requireQuota(t, 10, 7)
				} else {
					require.Equal(t, 1, recorderCalls(&f.failures))
				}
			})
		}
	}
}

func TestWSPressureHeartbeat(t *testing.T) {
	t.Run("heartbeat/pressure_only", func(t *testing.T) { testPressureCommit(t, false, "pressure_only") })
	for _, order := range []string{"pressure_first", "budget_first"} {
		t.Run("heartbeat/"+order, func(t *testing.T) { testPressureCommit(t, false, order) })
		t.Run("delivered/"+order, func(t *testing.T) { testPressureCommit(t, true, order) })
	}
}

func testPressureCommit(t *testing.T, delivered bool, order string) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	var budget atomic.Pointer[h7BudgetCtx]
	w := &pressureFlushGate{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
		defer close(w.release)
		if delivered {
			if err := c.Write(ctx, websocket.MessageText, []byte(retryDelta)); err != nil {
				t.Error(err)
				return
			}
		}
		select {
		case <-w.first: // Output owns its write lock; relay cannot drain a second frame.
		case <-ctx.Done():
			return
		}
		// Leave only lifecycle frames in the accepted prefix for the plain
		// heartbeat handoff. A deadline instead stops relay before its next read.
		frames := append(pressureFrames(t6RespCreated), retryDelta)
		if order == "pressure_only" {
			frames = []string{t6RespCreated, t6RespCreated, strings.Repeat(" ", 8<<20) + retryDelta}
		}
		for _, frame := range frames {
			if err := c.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
				t.Error(err)
				return
			}
		}
		if order == "budget_first" {
			budget.Load().trigger()
		}
		_, _, _ = c.Read(ctx) // the SDK retired the socket with Output still locked
		if order == "pressure_first" {
			budget.Load().trigger()
		}
	}}
	up := newCodexWSServer(t, ws)
	rt := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
	f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, r.Method)
		return rt.RoundTrip(r)
	}), domain.CodexResponsesTransportWS, 2, true)
	_, flow := wireObserverHarness(t, f.Proxy)
	if order != "pressure_only" {
		f.streamBudget = replayBudget(&budget)
	}
	if !delivered {
		f.cfg.StreamKeepaliveInterval = 10 * time.Millisecond
	}
	AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(ctx))
	require.NoError(t, ctx.Err())
	require.Equal(t, 200, w.Code)
	require.Equal(t, delivered, strings.Contains(w.Body.String(), "hello"))
	if !delivered {
		require.Contains(t, w.Body.String(), ": keepalive")
	}
	require.NotContains(t, w.Body.String(), "response.created")
	require.Len(t, ws.prewarmsSnapshot(), 1)
	require.Len(t, ws.framesSnapshot(), 1)
	require.Equal(t, 1, ws.upgradesN())
	obs := flow.snapshot()
	requirePressureFlow(t, f, obs, 1, order == "budget_first", delivered)
	o := obs[0]
	f.requireOneReservation(t, o.AccountID)
	if order == "pressure_only" {
		require.Equal(t, 1, strings.Count(w.Body.String(), "event: error"))
		require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.failed"))
		row := f.replayFailure(t, ws, 0, CommitUpstreamResponded)
		require.Equal(t, domain.ErrNetwork, row.ErrorType)
		require.False(t, o.Terminal)
		return
	}
	require.NotContains(t, w.Body.String(), "event: error")
	require.NotContains(t, w.Body.String(), "event: response.failed")
	require.True(t, o.Terminal)
	require.Equal(t, CommitSentAmbiguous, o.Commit)
	us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	f.requireReleased(t)
	require.Empty(t, f.attempts.snapshot())
	require.Len(t, es, 1)
	row := es[0]
	require.Equal(t, domain.ErrTimeout, row.ErrorType)
	require.Zero(t, row.StatusCode)
	require.Zero(t, row.TotalTokens)
	require.Equal(t, o.AccountID, row.AccountID)
	require.NotNil(t, row.ErrorMessage)
	require.Equal(t, order == "pressure_first", strings.Contains(*row.ErrorMessage, "frames_timeout"))
	if delivered {
		require.Equal(t, 1, countType(sseTopLevelTypes(w.Body.String()), "response.output_text.delta"))
		requireCommitState(t, row, CommitSentAmbiguous)
		require.Len(t, us, 1)
		require.NotNil(t, row.TTFTMS)
		require.Equal(t, row.RequestID, us[0].RequestID)
		require.Equal(t, row.CreatedAt, us[0].CreatedAt)
	} else {
		requireCommitState(t, row, CommitUpstreamResponded)
		require.Empty(t, us)
	}
}

func TestWSPressureHandoffOwner(t *testing.T) {
	t.Run("direct_only", func(t *testing.T) {
		var d dispatchScope
		prior := responseDelivery{scope: &d}
		pressure := wsPressure{reason: "frames_timeout"}
		prior.handoff(streamReturn{evidence: recoveryEvidence{veto: true}}, true, pressure, AttemptUsage{}, nil)
		require.Nil(t, d.handoff, "local exits cannot authorize a handoff")
		d.ensureHandoff().pressure = pressure
		d.handoff.writeExpired = true
		require.Equal(t, routeLocal, d.handoff.stream.route)
		prior.handoff(streamReturn{route: routeHeartbeat, evidence: recoveryEvidence{veto: true}}, false, wsPressure{}, AttemptUsage{}, nil)
		require.False(t, prior.isCommitted(), "a later handoff must not mutate a prior dispatch's view")
		require.True(t, d.handoff.stream.evidence.veto)
		require.Equal(t, routeHeartbeat, d.handoff.stream.route)
		require.True(t, d.handoff.writeExpired)
		require.Equal(t, pressure, d.handoff.pressure)
	})
	for _, lane := range []string{"static", "codex", "previous_heartbeat"} {
		t.Run(lane, func(t *testing.T) {
			old := withRetryAdvice(domain.ErrUpstreamBackpressure, sdkbridge.RetryAdvice{Forbidden: true})
			var raw error = old
			if lane != "static" { // nested historical proofs cannot authorize the new reader
				raw = &attemptRetryFailure{error: old, evidence: recoveryEvidence{unsent: true}}
			}
			var calls int
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				calls++
				var body io.Reader = iotest.ErrReader(raw)
				if lane == "previous_heartbeat" && calls == 1 {
					body = strings.NewReader(preDeliveryPingFrame + preDeliveryOverloadFrame)
				}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(body)}, nil
			})
			attempts := 2
			if lane == "previous_heartbeat" {
				attempts++ // the second hop must not use the first one's handoff authority
			}
			f := newRetryFixture(t, rt, domain.CodexResponsesTransportHTTP, attempts, true)
			if lane == "static" {
				f.staticOnly(t, rt, "http://127.0.0.1:1")
			}
			q, flow := wireObserverHarness(t, f.Proxy)
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, attempts, calls, "old veto must not suppress real failover")
			row := f.drain(t, attempts, 0)
			require.Equal(t, domain.ErrNetwork, row.ErrorType)
			require.Len(t, flow.snapshot(), attempts)
			require.EqualValues(t, attempts, snapshotQualityAttempts(q))
			require.Zero(t, q.GlobalInflight())
			require.EqualValues(t, 2, f.sched.RuleEventsSubmitted())
			if lane == "previous_heartbeat" {
				requireCommitState(t, row, CommitUpstreamResponded)
				require.Equal(t, 200, w.Code)
				require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.failed"))
			} else {
				requireCommitState(t, row, CommitNotSent)
				require.Equal(t, 502, w.Code)
				require.NotContains(t, w.Body.String(), "event:")
			}
		})
	}
}

// An actual prior SDK error can survive HTTP Read verbatim. It cannot carry
// an exemption into an ordinary POST, a lazy fallback POST or a new open.
func testBorrowedPressure(t *testing.T, prior error) {
	for _, phase := range []string{"http", "lazy", "open"} {
		t.Run(phase, func(t *testing.T) {
			up, ws := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
			base := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
			leg := domain.CodexResponsesTransportHTTP
			if phase == "lazy" {
				leg = domain.CodexResponsesTransportWS
			}
			posts := 0
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost {
					return base.RoundTrip(r)
				}
				posts++
				if phase == "open" {
					return nil, prior
				}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(iotest.ErrReader(prior))}, nil
			}), leg, 2, true)
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, 502, w.Code)
			require.Equal(t, 2, posts)
			if phase == "lazy" {
				require.Len(t, ws.framesSnapshot(), 2)
			} else {
				require.Zero(t, ws.upgradesN())
			}
			require.EqualValues(t, 2, f.sched.RuleEventsSubmitted())
			require.Equal(t, domain.ErrNetwork, f.drain(t, 2, 0).ErrorType)
		})
	}
}

func TestWSPressureRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	w := &gateWriter{header: http.Header{}, first: make(chan struct{}), release: make(chan struct{})}
	frames := make([]string, 257)
	for i := range frames {
		frames[i] = fmt.Sprintf(`{"type":"response.output_text.delta","delta":"token-%d"}`, i)
	}
	frames = append(frames, responsesWSCompletedFrame)
	ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
		defer close(w.release)
		for i, frame := range frames {
			if i == 1 {
				select {
				case <-w.first:
				case <-ctx.Done():
					return
				}
			}
			if err := c.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
				t.Error(err)
				return
			}
		}
	}}
	up := newCodexWSServer(t, ws)
	f := newReplayFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL))
	AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(ctx))
	require.NoError(t, ctx.Err())
	require.Equal(t, 200, w.status)
	wire := w.body.String()
	kinds := sseTopLevelTypes(wire)
	for _, frame := range frames {
		_, rest, found := strings.Cut(wire, frame)
		require.True(t, found, "missing or out-of-order frame: %s", frame)
		wire = rest
	}
	require.Equal(t, 257, countType(kinds, "response.output_text.delta"))
	require.Equal(t, 1, countType(kinds, "response.completed"))
	require.Equal(t, "response.completed", lastTypedEvent(kinds))
	require.Zero(t, countType(kinds, "response.failed"))
	require.Len(t, ws.framesSnapshot(), 1)
	row := f.drain(t, 0, 200)
	require.EqualValues(t, 11, row.TotalTokens)
	requireCommitState(t, row, CommitResponseStarted)
}

type pressurePanicWriter struct{ *httptest.ResponseRecorder }

func (w pressurePanicWriter) Write([]byte) (int, error) { panic("first write") }

type pressureCountBody struct {
	io.Reader
	closes int
}

func (b *pressureCountBody) Close() error {
	b.closes++
	return nil
}

func TestDispatchScopeStreamLifetime(t *testing.T) {
	// A heartbeat from Codex commits the envelope, not the response. The
	// static successor gets its own writer and a fresh budget, never the old one.
	var current *dispatchScope
	var events []string
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		d := current
		require.NotNil(t, d.write.cancel, "budget registered before opening")
		require.Nil(t, d.write.out, "no writer until 200")
		events = append(events, "open")
		wire := sseData("", responsesWSCompletedFrame)
		if d.attempt.Ordinal == 1 {
			wire = ": ping\n\n" + sseData("", `{"type":"response.created"}`)
		}
		body := quotaCloseBody{strings.NewReader(wire), func() {
			require.NotNil(t, d.write.out)
			require.NotNil(t, d.write.cancel)
			events = append(events, "close")
		}}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
	})
	f := newRetryFixture(t, rt, domain.CodexResponsesTransportHTTP, 2, true)
	f.staticSecond(t, rt)
	f.streamBudget = func(ctx context.Context) (context.Context, context.CancelFunc) {
		d := dispatchFromContext(ctx)
		require.NotNil(t, d)
		if current != nil {
			require.NotSame(t, current, d)
			require.Zero(t, current.write)
		}
		require.Zero(t, d.write)
		current = d
		budget, cancel := context.WithCancel(ctx)
		return budget, func() {
			require.Zero(t, d.write, "detach all references before cancellation")
			events = append(events, "cancel")
			cancel()
		}
	}
	w := f.serve(contResponsesReq(retryRequest))
	require.Equal(t, []string{"open", "close", "cancel", "open", "close", "cancel"}, events)
	require.Nil(t, current.handoff, "ordinary success does not allocate cold storage")
	require.Equal(t, ": keepalive\n"+sseData("", responsesWSCompletedFrame), w.Body.String())
	f.drain(t, 1, 200)
}

// A slow caller diagnostic after an ordinary handoff cannot let the old
// watcher expire an idle wire. The loop still owns all cleanup references.
func TestDispatchScopeHandoffStopsManagedWatcher(t *testing.T) {
	ws := &codexWSUpstream{last: 200, frameScript: []string{t6RespCreated}, closeCode: websocket.StatusInternalError}
	up := newCodexWSServer(t, ws)
	synctest.Test(t, func(t *testing.T) {
		f := newRetryFixture(t, pressureUpgrade(up.Config.Handler), domain.CodexResponsesTransportWS, 1, true)
		sel, _, attempt, err := f.selectWithPlan(10, domain.FormatOpenAIResponses, "gpt-4o", scheduler.AttemptPlanIdentity{RequestID: "handoff", UserID: 1}, scheduler.Execution{})
		require.NoError(t, err)
		defer sel.HandleOrDetached().Release()
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx, d := f.beginDispatch(parent, sel, attempt, nil, domain.EgressPin{})
		require.NotNil(t, d)
		defer d.abandon()
		defer d.write.release()
		w := &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		_, _, handled, err := f.callCodexResponses(ctx, w, contResponsesReq(retryRequest), "handoff", 10, time.Now(), sel, []byte(retryRequest), true, responseDelivery{scope: d})
		require.False(t, handled)
		require.Error(t, err)
		require.Empty(t, w.Body.String())
		require.NotNil(t, d.write.out)
		cancel()
		synctest.Wait()
		require.Empty(t, w.offsets, "watcher outlived the ordinary handoff")
	})
}

func TestDispatchScopeStreamPanic(t *testing.T) {
	for _, phase := range []string{"open", "first write", "read", "non-200 read", "close", "non-200 close", "warn", "rule input", "observation", "final write"} {
		t.Run(phase, func(t *testing.T) {
			want := phase
			if phase == "non-200 read" {
				want = "read"
			}
			var w http.ResponseWriter = httptest.NewRecorder()
			if phase == "first write" || phase == "final write" {
				w, want = pressurePanicWriter{httptest.NewRecorder()}, "first write"
			}
			var budget context.Context
			closes, cancels := 0, 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				status := 200
				var src io.Reader = strings.NewReader(sseData("", responsesWSCompletedFrame))
				switch phase {
				case "open":
					panic(phase)
				case "read", "non-200 read":
					src = admissionPanicBody{}
				case "warn", "rule input":
					// chatAttempt formats the network warning first; classification then reads the diagnostic.
					n := 0
					src = iotest.ErrReader(cancelOnEgressMessage{cause: io.ErrUnexpectedEOF, cancel: func() {
						n++
						if phase == "warn" || n == 2 {
							panic(phase)
						}
					}})
				case "final write":
					src = iotest.ErrReader(io.ErrUnexpectedEOF)
				}
				if strings.HasPrefix(phase, "non-200") {
					status = 400
				}
				body := quotaCloseBody{src, func() {
					closes++
					if strings.HasSuffix(phase, "close") {
						panic(phase)
					}
				}}
				return &http.Response{Request: r, StatusCode: status, Header: http.Header{}, Body: body}, nil
			})
			tpl := customPatchTpl(t, 1, "https://dispatch.invalid", []domain.RequestFormat{domain.FormatOpenAIResponses}, "")
			p := newPatchProxy(t, tpl, nil, nil, nil, "", rt)
			q, _ := wireObserverHarness(t, p)
			p.streamBudget = func(ctx context.Context) (context.Context, context.CancelFunc) {
				var cancel context.CancelFunc
				budget, cancel = context.WithCancel(ctx)
				return budget, func() { cancels++; cancel() }
			}
			if phase == "observation" {
				p.pipelineFlowAppend = func(AttemptOutcome) { panic(phase) }
			}
			require.PanicsWithValue(t, want, func() { p.HandleResponses(w, contResponsesReq(retryRequest)) })
			if phase == "open" {
				require.Zero(t, closes)
			} else {
				require.Equal(t, 1, closes)
			}
			require.Equal(t, 1, cancels)
			require.ErrorIs(t, budget.Err(), context.Canceled)
			require.Zero(t, dispatchFromContext(budget).write)
			require.Zero(t, q.GlobalInflight())
			runtime, ok := p.sched.Runtime(1)
			require.True(t, ok)
			require.Zero(t, runtime.Concurrency)
		})
	}
}

func TestWSPressureWriterPanic(t *testing.T) {
	t.Run("managed", func(t *testing.T) {
		// The first write releases the held prelude once completed is in hand.
		// Only closing that body returns this clean socket; cancel alone kills it.
		up, ws := newSessionWSUpstream(t, "", sessionWSStep{id: "first"}, sessionWSStep{id: "next", usage: true})
		f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportWS, 1, true)
		q, flow := wireObserverHarness(t, f.Proxy)
		require.PanicsWithValue(t, "first write", func() {
			AIRouter(f.Proxy).ServeHTTP(pressurePanicWriter{httptest.NewRecorder()}, contResponsesReq(retryRequest))
		})
		f.requireReleased(t)
		require.Zero(t, q.GlobalInflight())
		require.Empty(t, flow.snapshot())
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 200, w.Code)
		require.Contains(t, w.Body.String(), `"id":"next"`)
		require.Len(t, ws.requests(), 2)
		require.Empty(t, ws.httpBodies())
		require.Equal(t, 1, ws.upgradeCount(), "managed body not returned before cancellation")
		require.EqualValues(t, 5, f.drain(t, 0, 200).TotalTokens)
	})
	t.Run("http", func(t *testing.T) {
		var bodies []*pressureCountBody
		f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			body := &pressureCountBody{Reader: strings.NewReader("data: " + responsesWSCompletedFrame + "\n\n")}
			bodies = append(bodies, body)
			return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
		}), domain.CodexResponsesTransportHTTP, 1, true)
		require.PanicsWithValue(t, "first write", func() {
			AIRouter(f.Proxy).ServeHTTP(pressurePanicWriter{httptest.NewRecorder()}, contResponsesReq(retryRequest))
		})
		require.Len(t, bodies, 1)
		require.Equal(t, 1, bodies[0].closes)
		require.Equal(t, 200, f.serve(contResponsesReq(retryRequest)).Code)
		require.Len(t, bodies, 2)
		require.Equal(t, 1, bodies[1].closes)
		f.drain(t, 0, 200)
	})
}

// A real H1 flush to an unread pipe is blocked even after the SDK has accepted
// completed. The gateway's total budget is deliberately later than the write cap.
func TestWSPressureWriteDeadline(t *testing.T) {
	for _, mode := range []string{"ws", "budget", "http", "upgrade_426", "lazy_1009"} {
		t.Run(mode, func(t *testing.T) {
			ws := &codexWSUpstream{last: 200, frameScript: []string{responsesWSCompletedFrame}}
			if mode == "lazy_1009" {
				ws.closeCode, ws.frameScript = websocket.StatusMessageTooBig, []string{}
			} else if mode == "upgrade_426" {
				ws.last = http.StatusUpgradeRequired
			}
			up := newCodexWSServer(t, ws)
			synctest.Test(t, func(t *testing.T) {
				leg := domain.CodexResponsesTransportWS
				if mode == "http" {
					leg = domain.CodexResponsesTransportHTTP
				}
				posts := 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet {
						return pressureUpgrade(up.Config.Handler).RoundTrip(r)
					}
					posts++
					body := "event: response.completed\ndata: " + responsesWSCompletedFrame + "\n\n"
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
				}), leg, 2, true)
				if mode == "budget" {
					f.cfg.UpstreamStreamTimeout = 3 * time.Second
				}
				server, client := net.Pipe()
				defer client.Close()
				done := make(chan struct{})
				srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					AIRouter(f.Proxy).ServeHTTP(w, r)
					close(done)
				})}
				require.ErrorIs(t, srv.Serve(&filesPipeListener{conn: server}), net.ErrClosed)
				start := time.Now()
				require.NoError(t, contResponsesReq(retryRequest).Write(client))
				select {
				case <-done:
				case <-time.After(12 * time.Second):
					client.Close()
					<-done
				}
				elapsed := time.Since(start)
				want := domain.ErrAbort
				switch mode {
				case "http", "upgrade_426":
					require.Equal(t, 12*time.Second, elapsed, "already HTTP at stream open")
				case "budget":
					require.Equal(t, 3*time.Second, elapsed)
					want = domain.ErrTimeout
				default:
					require.GreaterOrEqual(t, elapsed, 10*time.Second)
					require.LessOrEqual(t, elapsed, 11*time.Second, "H1 write still blocked")
				}
				wantPosts, wantCreates := 0, 1
				if mode == "http" || mode == "upgrade_426" {
					wantPosts, wantCreates = 1, 0
				} else if mode == "lazy_1009" {
					wantPosts = 1
				}
				require.Equal(t, wantPosts, posts)
				require.Len(t, ws.framesSnapshot(), wantCreates)
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				require.Empty(t, f.attempts.snapshot())
				require.Zero(t, f.sched.RuleEventsSubmitted())
				require.Len(t, es, 1)
				require.Equal(t, want, es[0].ErrorType)
				requireCommitState(t, es[0], CommitSentAmbiguous)
				require.Len(t, us, 1)
				require.Equal(t, es[0].RequestID, us[0].RequestID)
				require.EqualValues(t, 11, us[0].TotalTokens)
			})
		})
	}
}

// A deadline wakes the writer, but scheduling can delay its zero-byte error
// until after both budgets. The first cause, not return time, decides health.
type pressureLateWrite struct {
	*httptest.ResponseRecorder
	deadline chan time.Time
	release  chan struct{}
}

func (w *pressureLateWrite) SetWriteDeadline(at time.Time) error {
	w.deadline <- at
	return nil
}

func (w *pressureLateWrite) Write([]byte) (int, error) {
	<-w.release
	return 0, io.ErrClosedPipe
}

func TestWSPressureWriteDeadlineOrder(t *testing.T) {
	for _, first := range []string{"write", "budget"} {
		t.Run(first, func(t *testing.T) {
			ws := &codexWSUpstream{last: 200, frameScript: []string{responsesWSCompletedFrame}}
			up := newCodexWSServer(t, ws)
			synctest.Test(t, func(t *testing.T) {
				f := newRetryFixture(t, pressureUpgrade(up.Config.Handler), domain.CodexResponsesTransportWS, 2, true)
				f.cfg.UpstreamStreamTimeout = 12 * time.Second
				if first == "budget" {
					f.cfg.UpstreamStreamTimeout = 3 * time.Second
				}
				w := &pressureLateWrite{httptest.NewRecorder(), make(chan time.Time, 2), make(chan struct{})}
				start := time.Now()
				done := make(chan struct{})
				go func() {
					defer close(done)
					AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
				}()
				at := <-w.deadline
				<-time.After(time.Until(start.Add(13 * time.Second)))
				close(w.release)
				<-done
				require.Empty(t, w.deadline)
				require.Len(t, ws.framesSnapshot(), 1)
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				require.Empty(t, f.attempts.snapshot())
				require.Empty(t, us)
				require.Len(t, es, 1)
				if first == "write" {
					require.Equal(t, 10*time.Second, at.Sub(start))
					requireStreamObservation(t, es[0], 8|4, 0, new(true))
					require.Equal(t, domain.ErrAbort, es[0].ErrorType)
					require.Equal(t, 200, es[0].StatusCode)
					requireCommitState(t, es[0], CommitNotSent)
					require.Zero(t, f.sched.RuleEventsSubmitted())
				} else {
					require.Equal(t, 3*time.Second, at.Sub(start))
					requireStreamObservation(t, es[0], 64|4, 0, new(true))
					require.Equal(t, domain.ErrTimeout, es[0].ErrorType)
					require.Zero(t, es[0].StatusCode)
					requireCommitState(t, es[0], CommitUpstreamResponded)
					require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
				}
			})
		})
	}
}

// Keep the original business bytes writable. Block only protocol finalization.
type pressureTailWriter struct{ *filesBlockedWriter }

func (w *pressureTailWriter) Write(p []byte) (int, error) {
	if strings.HasSuffix(string(p), "]") || strings.Contains(string(p), "event: error") {
		return w.filesBlockedWriter.Write(p)
	}
	return w.ResponseRecorder.Write(p)
}

func TestWSPressureWriteDeadlineTail(t *testing.T) {
	for _, mode := range []string{"array", "stream_error"} {
		t.Run(mode, func(t *testing.T) {
			ws := &codexWSUpstream{last: 200, frameScript: []string{retryDelta, responsesWSCompletedFrame}}
			if mode == "stream_error" {
				ws.frameScript = pressureFrames(retryDelta)
			}
			up := newCodexWSServer(t, ws)
			synctest.Test(t, func(t *testing.T) {
				rt := pressureUpgrade(up.Config.Handler)
				if mode == "stream_error" {
					rt = gateReplayWrite(rt, true, nil)
				}
				f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 2, true)
				r := contResponsesReq(retryRequest)
				if mode == "array" {
					f.key("ck-1", 1, domain.ProtocolConvertGeminiToResp)
					r = geminiPost("/v1beta/models/gpt-4o:streamGenerateContent", geminiBody)
				}
				server, client := net.Pipe()
				defer client.Close()
				defer server.Close()
				w := &pressureTailWriter{&filesBlockedWriter{ResponseRecorder: httptest.NewRecorder(), filesDeadlineConn: &filesDeadlineConn{Conn: server}}}
				watchdog := time.AfterFunc(15*time.Second, func() { client.Close() })
				defer watchdog.Stop()
				start := time.Now()
				AIRouter(f.Proxy).ServeHTTP(w, r)
				require.Error(t, w.err)
				require.Equal(t, time.Now(), w.deadline)
				require.Contains(t, w.Body.String(), "hello")
				require.Len(t, ws.framesSnapshot(), 1)
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				require.Empty(t, f.attempts.snapshot())
				require.Zero(t, f.sched.RuleEventsSubmitted())
				require.Len(t, es, 1)
				requireCommitState(t, es[0], CommitSentAmbiguous)
				require.Len(t, us, 1)
				require.Equal(t, es[0].RequestID, us[0].RequestID)
				if mode == "stream_error" {
					requireStreamObservation(t, es[0], 0, w.Body.Len(), new(false))
					start = start.Add(2 * time.Second) // pressure won before the error write
					require.Equal(t, domain.ErrNetwork, es[0].ErrorType)
					require.Zero(t, us[0].TotalTokens)
				} else {
					requireStreamObservation(t, es[0], 8|4, w.Body.Len(), new(true))
					require.Equal(t, domain.ErrAbort, es[0].ErrorType)
					require.EqualValues(t, 11, us[0].TotalTokens)
				}
				require.GreaterOrEqual(t, time.Since(start), 10*time.Second)
				require.LessOrEqual(t, time.Since(start), 11*time.Second)
			})
		})
	}
}

// A gateway timeout before a stream opens is not a downstream timeout: no
// Output existed to expire this H1 wire. A reading client must still get 502.
func TestWSPressureWriteDeadlineBeforeOpen(t *testing.T) {
	ws := &codexWSUpstream{last: 200, prewarmScript: pressureFrames(retryDelta)}
	up := newCodexWSServer(t, ws)
	synctest.Test(t, func(t *testing.T) {
		base := gateReplayWrite(pressureUpgrade(up.Config.Handler), false, nil)
		f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			resp, err := base.RoundTrip(r)
			if err == nil {
				resp.Body.(*replayWriteBarrier).afterClose = func() error { <-r.Context().Done(); return nil }
			}
			return resp, err
		}), domain.CodexResponsesTransportWS, 2, true)
		f.cfg.UpstreamStreamTimeout = 3 * time.Second
		server, client := net.Pipe()
		defer client.Close()
		srv := http.Server{Handler: AIRouter(f.Proxy)}
		require.ErrorIs(t, srv.Serve(&filesPipeListener{conn: server}), net.ErrClosed)
		require.NoError(t, client.SetDeadline(time.Now().Add(6*time.Second)))
		require.NoError(t, contResponsesReq(retryRequest).Write(client))
		resp, err := http.ReadResponse(bufio.NewReader(client), nil)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusBadGateway, resp.StatusCode)
		require.Equal(t, domain.ErrTimeout, f.drain(t, 1, 0).ErrorType)
		require.Zero(t, f.sched.RuleEventsSubmitted())
	})
}

func TestWSPressureBeforeOpenBufferedJSON(t *testing.T) {
	ws := &codexWSUpstream{last: 200, prewarmScript: pressureFrames(retryDelta)}
	up := newCodexWSServer(t, ws)
	synctest.Test(t, func(t *testing.T) {
		f, body := pressureBudgetFixture(t, ws, pressureUpgrade(up.Config.Handler), "prewarm", false, retryDelta)
		server, client := net.Pipe()
		defer client.Close()
		wire := &pressureReviewConn{Conn: server}
		srv := http.Server{Handler: AIRouter(f.Proxy)}
		require.ErrorIs(t, srv.Serve(&filesPipeListener{conn: wire}), net.ErrClosed)
		require.NoError(t, client.SetDeadline(time.Now().Add(6*time.Second)))
		require.NoError(t, contResponsesReq(body).Write(client))
		// Read ahead less than the body so the pipe still blocks the socket
		// write at header receipt, whether flushed by the handler or net/http.
		resp, err := http.ReadResponse(bufio.NewReaderSize(client, 16), nil)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusBadGateway, resp.StatusCode)
		synctest.Wait()
		require.Equal(t, []time.Time{time.Now().Add(10 * time.Second)}, wire.deadlines)
		require.Zero(t, f.Inflight(), "early pressure flush: length=%d transfer=%v", resp.ContentLength, resp.TransferEncoding)
		const want = `{"error":{"message":"Upstream request failed","type":"upstream_error"}}` + "\n"
		require.EqualValues(t, len(want), resp.ContentLength)
		require.Empty(t, resp.TransferEncoding)
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, want, string(data))
		require.Equal(t, domain.ErrTimeout, f.drain(t, 1, 0).ErrorType)
		require.Zero(t, f.sched.RuleEventsSubmitted())
	})
}

func TestWSPressureBeforeOpenAfterHeartbeat(t *testing.T) {
	ws := &codexWSUpstream{last: 200, prewarmScript: pressureFrames(retryDelta)}
	up := newCodexWSServer(t, ws)
	synctest.Test(t, func(t *testing.T) {
		base := gateReplayWrite(pressureUpgrade(up.Config.Handler), false, nil)
		rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				return base.RoundTrip(r)
			}
			defer r.Body.Close()
			return reasoningReply(r, 200, preDeliveryPingFrame+preDeliveryOverloadFrame), nil
		})
		f := newRetryFixture(t, rt, "ws", 2, true)
		f.staticSecond(t, rt)
		pinWSRoute(f.Proxy, 2, 1)
		w := &reviewReceiptWriter{ResponseRecorder: httptest.NewRecorder()}
		AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
		require.Equal(t, 2, w.flushes, "heartbeat and pressure error must each flush")
		require.EqualValues(t, 1, w.arms.Load())
		require.Zero(t, w.clears.Load())
		requireResponsesFailure(t, w.Body.String(), "Upstream request failed")
		require.Equal(t, domain.ErrNetwork, f.drain(t, 2, 0).ErrorType)
	})
}

type pressureReviewConn struct {
	net.Conn
	deadlines []time.Time
	expired   chan struct{}
}

func (c *pressureReviewConn) SetWriteDeadline(at time.Time) error {
	c.deadlines = append(c.deadlines, at)
	err := c.Conn.SetWriteDeadline(at)
	if err == nil && c.expired != nil && !at.IsZero() && !at.After(time.Now()) {
		close(c.expired)
		c.expired = nil
	}
	return err
}

// Read the entire chunked body: a 200 and a complete event alone do not prove
// net/http could write the final chunk after the handler returned.
func pressureH1(t *testing.T, p *Proxy, status int, expired chan struct{}) (string, error) {
	t.Helper()
	return pressureHandlerH1(t, AIRouter(p), status, expired)
}

func pressureH1Request(t *testing.T, p *Proxy, status int, expired chan struct{}, r *http.Request) (string, error) {
	t.Helper()
	return servePressureH1(t, AIRouter(p), status, expired, r)
}

func pressureHandlerH1(t *testing.T, handler http.Handler, status int, expired chan struct{}) (string, error) {
	t.Helper()
	return servePressureH1(t, handler, status, expired, contResponsesReq(retryRequest))
}

func servePressureH1(t *testing.T, handler http.Handler, status int, expired chan struct{}, r *http.Request) (string, error) {
	t.Helper()
	server, client := net.Pipe()
	defer client.Close()
	srv := http.Server{Handler: handler}
	wire := &pressureReviewConn{Conn: server, expired: expired}
	require.ErrorIs(t, srv.Serve(&filesPipeListener{conn: wire}), net.ErrClosed)
	require.NoError(t, client.SetDeadline(time.Now().Add(8*time.Second)))
	r.Close = true
	require.NoError(t, r.Write(client))
	resp, err := http.ReadResponse(bufio.NewReader(client), r)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	require.Equal(t, status, resp.StatusCode)
	if status == http.StatusOK {
		require.Equal(t, []string{"chunked"}, resp.TransferEncoding)
	}
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

// Interrupt real account invalidation between the evidence and attribution
// points; cancellation can revoke a write, not undo the observed fatal.
type progressFatalStore struct {
	*fakeFailureStore
	interrupt func()
}

func (s progressFatalStore) SetAccountFailed(ctx context.Context, id int64, until time.Time, reason string) error {
	s.interrupt()
	return s.fakeFailureStore.SetAccountFailed(ctx, id, until, reason)
}

// Wrap the upgraded socket, not the managed body used to establish eligibility.
type progressClose struct {
	io.ReadWriteCloser
	interrupt func()
}

func (c progressClose) Close() error {
	c.interrupt()
	return c.ReadWriteCloser.Close()
}

func TestResponsesProgressRaces(t *testing.T) {
	t.Run("review", testProgressReview)
	for _, mode := range []string{
		"zero", "partial", "flush error", "panic", "managed stall", "flow", "attempt",
		"close", "close_budget", "after_close", "fatal", "after_fatal", "after_warn", "after_rule",
		"budget", "progress_write", "progress_flush",
	} {
		t.Run(mode, func(t *testing.T) {
			last := wsRoundLimit
			if mode == "fatal" || mode == "after_fatal" {
				last = codexWSIneligibleFrame
			}
			if mode == "after_warn" {
				last = inputStatusReject
			}
			onClose := strings.Contains(mode, "close")
			if onClose {
				last = progressPE // intercepted by the relay, not consumed by the SDK
			}
			frames := []string{t6RespCreated, progressFrame, last}
			if strings.HasPrefix(mode, "progress_") {
				frames = []string{t6RespCreated, progressFrame, boundaryAdded, t6RespDone}
			}
			up, ws := newCodexWSScriptUpstream(t, frames...)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var budget *h7BudgetCtx
				var closed atomic.Int32
				rt := pressureUpgrade(up.Config.Handler)
				if onClose {
					ws.onCreate = func(c *websocket.Conn) {
						for _, frame := range frames {
							if err := c.Write(t.Context(), websocket.MessageText, []byte(frame)); err != nil {
								t.Error(err)
								return
							}
						}
						_, _, _ = c.Read(t.Context()) // the gateway must initiate close
					}
					interrupt := func() {
						closed.Add(1)
						switch mode {
						case "close":
							cancel()
						case "close_budget":
							budget.trigger()
						}
					}
					pipe := rt
					rt = roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
						resp, err := pipe.RoundTrip(r)
						if err == nil {
							resp.Body = progressClose{resp.Body.(io.ReadWriteCloser), interrupt}
						}
						return resp, err
					})
				}
				f := newRetryFixture(t, rt, "ws", 2, true)
				f.useSIWC(t)
				f.cfg.FailoverAttempts = 1
				var warn *rejectWarnFixture
				if mode == "after_warn" {
					resetUpstreamRejectGate()
					warn = newRejectWarnFixture(t)
					warn.attach(f.Proxy)
				}
				if mode == "fatal" {
					failure := sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{Store: progressFatalStore{&f.failures, cancel}, Failer: f.sched})
					f.codex = sdkbridge.NewCodex(failure, testEgressPool(rt), f.codexTable, sdkbridge.RotationDeps{})
				}
				q, tap := wireObserverHarness(t, f.Proxy)
				var scope *dispatchScope
				f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
					scope = dispatchFromContext(parent)
					if mode != "budget" && mode != "close_budget" {
						return context.WithCancel(parent) // writer cancellation is not a gateway timeout
					}
					budget = newH7BudgetCtx(parent)
					return budget, budget.trigger
				}
				f.pipelineFlowAppend = func(o AttemptOutcome) {
					tap.append(o)
					switch mode {
					case "after_rule":
						f.sched.FlushRules()
						require.Len(t, f.health.throttles(), 1)
						cancel()
					case "after_warn":
						require.Len(t, warn.records(t), 1)
						cancel()
					case "after_fatal":
						require.Equal(t, 1, recorderCalls(&f.failures))
						cancel()
					case "after_close":
						require.EqualValues(t, 1, closed.Load())
						cancel()
					case "flow":
						cancel()
					case "budget":
						budget.trigger()
					}
				}
				if mode == "attempt" {
					f.SetAttemptLogs(retryInterrupt{&f.attempts, cancel})
				}
				w := &responseEndWriter{mode: mode, pressureDeadlineWriter: &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder(), first: make(chan struct{})}}
				if mode == "progress_write" {
					w.mode = "partial"
				}
				if mode == "progress_flush" {
					w.mode = "flush error"
				}
				start := time.Now()
				run := func() { AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(ctx)) }
				if mode == "panic" {
					require.PanicsWithValue(t, "end write", run)
				} else {
					run()
				}
				synctest.Wait()
				require.Len(t, ws.framesSnapshot(), 1)
				require.NotNil(t, scope)
				require.Zero(t, scope.write)
				require.Zero(t, q.GlobalInflight())
				require.Zero(t, f.observationRejected.Load())
				require.Zero(t, w.headers) // the initial Write commits implicitly
				require.Equal(t, 200, w.Code)
				require.Zero(t, w.clears)
				prefix := progressWire(t6RespCreated, progressFrame)
				if strings.HasPrefix(mode, "progress_") {
					if mode == "progress_write" {
						require.Equal(t, prefix+"ev", w.Body.String())
					} else {
						require.Equal(t, prefix+progressWire(boundaryAdded), w.Body.String())
					}
					us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
					f.requireReleased(t)
					require.Empty(t, f.attempts.snapshot())
					require.Empty(t, us)
					require.Len(t, es, 1)
					require.Equal(t, 200, es[0].StatusCode)
					require.Equal(t, domain.ErrAbort, es[0].ErrorType)
					requireCommitState(t, es[0], CommitNotSent)
					return
				}
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				require.Empty(t, us)
				require.Len(t, tap.snapshot(), 1)
				if onClose {
					require.EqualValues(t, 1, closed.Load())
				}
				if mode == "fatal" || mode == "close" {
					if mode == "fatal" {
						require.Equal(t, 1, recorderCalls(&f.failures))
					}
					require.Empty(t, f.attempts.snapshot())
					require.Len(t, es, 1)
					require.Equal(t, domain.ErrAbort, es[0].ErrorType)
					require.Equal(t, prefix, w.Body.String())
					return
				}
				status, errs := 429, 1
				if mode == "after_warn" {
					status = 400
				}
				if mode == "after_fatal" {
					status, errs = 0, 2
				}
				if onClose {
					status = 0
					require.Len(t, es, 1)
					require.Equal(t, domain.ErrNetwork, es[0].ErrorType)
					requireCommitState(t, es[0], CommitUpstreamResponded)
				}
				require.Len(t, es, errs)
				require.Equal(t, status, es[len(es)-1].StatusCode)
				a := f.attempts.snapshot()
				require.Len(t, a, 1)
				require.Equal(t, status, a[0].StatusCode)
				require.Zero(t, a[0].LatencyMS)
				switch mode {
				case "zero", "partial", "panic", "managed stall":
					require.Equal(t, 2, w.writes)
					require.Equal(t, 1, w.flushes)
					if mode == "partial" {
						prefix += "ev"
					}
					if mode == "managed stall" {
						// This writer accepts the late bytes despite losing the deadline.
						// No flush or attempt to write a second group may follow.
						requireProgressError(t, w.Body.String(), prefix, "rate limited")
						require.GreaterOrEqual(t, time.Since(start), 10*time.Second)
						require.LessOrEqual(t, time.Since(start), 11*time.Second)
						require.Equal(t, []time.Duration{0}, w.offsets)
					} else {
						require.Equal(t, prefix, w.Body.String())
					}
				case "flush error":
					require.Equal(t, 2, w.flushes)
					requireProgressError(t, w.Body.String(), prefix, "rate limited")
				default:
					require.Equal(t, 1, w.writes)
					require.Equal(t, 1, w.flushes)
					require.Equal(t, prefix, w.Body.String())
				}
			})
		})
	}
}

// Read exactly the published chunk on a real HTTP/1.1 connection. Only the
// error group is left blocked; the failed dispatch must already be settled.
func TestResponsesProgressH1(t *testing.T) {
	prefix := progressWire(t6RespCreated, progressFrame)
	for _, mode := range []string{"blocked", "earlier", "shared", "slow_return", "slow_success"} {
		t.Run(mode, func(t *testing.T) {
			last := wsRoundLimit
			if mode == "slow_success" {
				last = t6RespDone
			}
			up, ws := newCodexWSScriptUpstream(t, t6RespCreated, progressFrame, last)
			synctest.Test(t, func(t *testing.T) {
				pipe := pressureUpgrade(up.Config.Handler)
				var deadlines []time.Time
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					d, _ := r.Context().Deadline()
					deadlines = append(deadlines, d)
					if mode == "shared" && len(deadlines) == 1 {
						return retryRefusal(r, "1"), nil
					}
					return pipe.RoundTrip(r)
				})
				attempts := 1
				f := newRetryFixture(t, rt, "ws", 2, true)
				if mode == "shared" {
					// Only the backend's pre-submission refusal grants a delay.
					// The actual generation is a SIWC dispatch on the remaining budget.
					attempts++
					b := f.accounts[1]
					tpl := *b.Template
					tpl.ID, tpl.CredentialType = 2, credential.TypeSIWC
					b.TemplateID, b.Template, b.Ext = tpl.ID, &tpl, siwcGuardExt(b.ID, "at", "rt")
					f.reload(t)
					pinWSRoute(f.Proxy, 1, 2)
				} else {
					f.useSIWC(t)
				}
				f.cfg.FailoverAttempts = attempts
				if mode != "blocked" {
					f.cfg.UpstreamStreamTimeout = 3 * time.Second
				}
				q, flow := wireObserverHarness(t, f.Proxy)
				router := AIRouter(f.Proxy)
				if mode == "slow_return" || mode == "slow_success" {
					f.pipelineFlowAppend = func(o AttemptOutcome) {
						flow.append(o)
						if mode == "slow_success" {
							<-time.After(4 * time.Second)
						}
					}
					body, err := pressureHandlerH1(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						router.ServeHTTP(w, r)
						if mode == "slow_return" {
							<-time.After(4 * time.Second)
						}
					}), 200, nil)
					require.NoError(t, err, "an expired watcher truncated the H1 footer")
					if mode == "slow_return" {
						requireProgressError(t, body, prefix, "rate limited")
						f.drain(t, 1, 429)
					} else {
						require.Equal(t, prefix+progressWire(last)+"data: [DONE]\n\n", body)
						f.drain(t, 0, 200)
					}
				} else {
					server, client := net.Pipe()
					defer client.Close()
					done := make(chan struct{})
					srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						defer close(done)
						router.ServeHTTP(w, r)
					})}
					require.ErrorIs(t, srv.Serve(&filesPipeListener{conn: server}), net.ErrClosed)
					start := time.Now()
					req := contResponsesReq(retryRequest)
					req.Close = true
					require.NoError(t, client.SetDeadline(start.Add(13*time.Second)))
					require.NoError(t, req.Write(client))
					resp, err := http.ReadResponse(bufio.NewReader(client), req)
					require.NoError(t, err)
					require.Equal(t, 200, resp.StatusCode)
					require.Equal(t, []string{"chunked"}, resp.TransferEncoding)
					buf := make([]byte, len(prefix))
					_, err = io.ReadFull(resp.Body, buf)
					require.NoError(t, err)
					require.Equal(t, prefix, string(buf))
					synctest.Wait()
					select {
					case <-done:
						t.Fatal("error flush was not blocked")
					default:
					}
					rows := f.attempts.snapshot()
					require.Len(t, rows, attempts)
					require.Len(t, deadlines, attempts)
					if mode == "shared" {
						require.Equal(t, start.Add(3*time.Second), deadlines[0])
						require.Equal(t, deadlines[0], deadlines[1])
						require.GreaterOrEqual(t, time.Since(start), time.Second)
					}
					last := rows[len(rows)-1]
					require.Zero(t, last.LatencyMS)
					ri, ok := f.sched.Runtime(last.AccountID)
					require.True(t, ok)
					require.Zero(t, ri.Concurrency)
					require.Zero(t, q.GlobalInflight())
					select {
					case <-done:
					case <-time.After(12 * time.Second):
						t.Fatal("managed final flush exceeded write cap")
					}
					if mode != "blocked" {
						require.Equal(t, 3*time.Second, time.Since(start))
					} else {
						require.GreaterOrEqual(t, time.Since(start), 10*time.Second)
						require.LessOrEqual(t, time.Since(start), 11*time.Second)
					}
					requireCommitState(t, f.drain(t, attempts, 429), CommitUpstreamResponded)
				}
				require.Len(t, ws.framesSnapshot(), 1)
				require.Len(t, flow.snapshot(), attempts)
				require.Zero(t, q.GlobalInflight())
			})
		})
	}
}

// An upstream may keep the stream open after a complete, flushed terminal.
// The writer is idle when the budget expires. Expiring the connection here
// would turn a successful HTTP/1.1 response into unexpected EOF.
func TestResponsesTerminalH1(t *testing.T) {
	for _, lane := range []string{"native", "codex", "lazy_1009"} {
		t.Run(lane, func(t *testing.T) {
			up, ws := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
			synctest.Test(t, func(t *testing.T) {
				tr := domain.CodexResponsesTransportHTTP
				if lane == "lazy_1009" {
					tr = domain.CodexResponsesTransportWS
				}
				wire := sseData("", retryDelta) + sseData("", responsesWSCompletedFrame)
				var reads, closed int
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet {
						return pressureUpgrade(up.Config.Handler).RoundTrip(r)
					}
					defer r.Body.Close()
					body := quotaCloseBody{io.MultiReader(strings.NewReader(wire), terminalIdleRead{r.Context(), &reads}), func() { closed++ }}
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
				})
				f := newRetryFixture(t, rt, tr, 2, true)
				if lane == "native" {
					f.staticSecond(t, rt)
					pinPreDeliveryRoute(f.Proxy, 2, 1)
				}
				f.cfg.UpstreamStreamTimeout = 2 * time.Second
				body, err := pressureH1(t, f.Proxy, http.StatusOK, nil)
				require.Equal(t, lane == "lazy_1009", len(ws.framesSnapshot()) == 1)
				require.Equal(t, 1, reads)
				require.Equal(t, 1, closed)
				require.Equal(t, wire, body)
				require.EqualValues(t, 11, f.drain(t, 0, 200).TotalTokens)
				require.NoError(t, err, "idle cancellation must not truncate the footer")
			})
		})
	}
}

type terminalIdleRead struct {
	ctx   context.Context
	reads *int
}

func (r terminalIdleRead) Read([]byte) (int, error) {
	*r.reads++
	<-r.ctx.Done()
	// Let a watcher already woken by cancellation run before the relay joins it.
	<-time.After(time.Second)
	return 0, r.ctx.Err()
}

func TestWSPressureWriteDeadlineSuccessFooter(t *testing.T) {
	for _, mode := range []string{"http", "ws", "lazy_1009", "lazy_1009_tail"} {
		t.Run(mode, func(t *testing.T) {
			ws := &codexWSUpstream{last: 200, frameScript: []string{responsesWSCompletedFrame}}
			if strings.HasPrefix(mode, "lazy_1009") {
				ws.closeCode, ws.frameScript = websocket.StatusMessageTooBig, []string{}
			}
			up := newCodexWSServer(t, ws)
			synctest.Test(t, func(t *testing.T) {
				transport := domain.CodexResponsesTransportWS
				if mode == "http" {
					transport = domain.CodexResponsesTransportHTTP
				}
				closed := 0
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet {
						return pressureUpgrade(up.Config.Handler).RoundTrip(r)
					}
					defer r.Body.Close()
					var stream io.Reader = strings.NewReader(sseData("response.completed", responsesWSCompletedFrame))
					if mode == "lazy_1009_tail" {
						stream = io.MultiReader(stream, iotest.ErrReader(io.ErrUnexpectedEOF))
					}
					body := quotaCloseBody{stream, func() {
						closed++
						<-time.After(3 * time.Second) // lazy fallback cleanup can outlive the budget too
					}}
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
				})
				f := newRetryFixture(t, rt, transport, 1, true)
				f.cfg.UpstreamStreamTimeout = 2 * time.Second
				q, flow := wireObserverHarness(t, f.Proxy)
				f.pipelineFlowAppend = func(o AttemptOutcome) {
					flow.append(o)
					if o.Result == ResultSuccess {
						<-time.After(3 * time.Second) // bookkeeping outlives the stream budget
					}
				}
				body, err := pressureH1(t, f.Proxy, http.StatusOK, nil)
				if mode != "ws" {
					require.Equal(t, 1, closed)
				}
				require.Equal(t, mode != "http", len(ws.framesSnapshot()) == 1)
				require.Contains(t, body, "response.completed")
				require.Len(t, flow.snapshot(), 1)
				require.Equal(t, ResultSuccess, flow.snapshot()[0].Result)
				require.Zero(t, q.GlobalInflight())
				require.EqualValues(t, 11, f.drain(t, 0, 200).TotalTokens)
				require.NoError(t, err, "net/http must still send the successful response's final chunk")
			})
		})
	}
}

// No Output existed during the HTTP open. An ordinary timeout must leave
// the final error writable, even if it is the only downstream write.
func TestWSPressureQuotaReviewNoSuccessor(t *testing.T) {
	var posts atomic.Int32
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		posts.Add(1)
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(4 * time.Second):
			t.Error("review did not cancel the HTTP open")
			return nil, http.ErrHandlerTimeout
		}
	})
	mr := miniredis.RunT(t)
	f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, "http", codexPATExt(10, "fixture"), nil)
	f.cfg.UpstreamStreamTimeout = time.Second
	suspendForReview(t, mr, f)
	body, err := pressureH1(t, f.Proxy, http.StatusBadGateway, nil)
	require.EqualValues(t, 1, posts.Load())
	require.Equal(t, domain.ErrTimeout, f.drain(t, 1, 0).ErrorType)
	stage, until, _ := reviewRecord(t, hr)
	require.EqualValues(t, 1, stage)
	require.Zero(t, until)
	require.NoError(t, err, "the final 502 must not inherit the review deadline")
	require.NotEmpty(t, body)
}

// No eligible successor: the active review deadline still bounds the final
// response, including a price or admission rejection after reservation.
func TestWSPressureQuotaReviewLiveGuard(t *testing.T) {
	for _, tc := range []struct {
		stop        string
		status, row int
	}{
		{"attempts", 502, 503},
		{"no candidate", 502, 0},
		{"heartbeat", 200, 0},
		{"price", 402, 402},
		{"admission", 503, 503},
	} {
		t.Run(tc.stop, func(t *testing.T) {
			w := &reviewWriteDeadline{ResponseRecorder: httptest.NewRecorder()}
			var armed time.Time
			posts := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				posts++
				armed, _ = r.Context().Deadline()
				if !w.current.IsZero() {
					t.Error("downstream pre-armed during POST")
				}
				switch tc.stop {
				case "attempts":
					return reasoningReply(r, 503, ""), nil
				case "heartbeat":
					return reasoningReply(r, 200, preDeliveryPingFrame+preDeliveryPreludeFrames), nil
				}
				return reasoningReply(r, 200, preDeliveryPreludeFrames), nil
			})
			mr := miniredis.RunT(t)
			var extra []*domain.Account
			if tc.stop != "no candidate" && tc.stop != "heartbeat" {
				_, other := preDeliveryCodexAccount(11)
				extra = []*domain.Account{other}
			}
			f, _, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, "http", codexPATExt(10, "fixture"), extra)
			pinWSRoute(f.Proxy, 10)
			suspendForReview(t, mr, f)
			if len(extra) != 0 {
				pinWSRoute(f.Proxy, 10, 11)
			}
			switch tc.stop {
			case "attempts":
				f.cfg.FailoverAttempts = 1
			case "price", "admission":
				prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricing()}}
				f.bill = &BillingHooks{Resolver: prices, Balances: reloadBalances(t, map[int64]int64{1: 10})}
				if tc.stop == "price" {
					prices.failFrom = 2
				} else {
					f.waiting = admission.New(2)
					f.bill.Resolver = retryPriceInterrupt{prices, f.StopAdmission}
				}
			}
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
			require.Equal(t, 1, posts)
			require.Equal(t, tc.status, w.Code)
			require.NotEmpty(t, w.Body.String())
			if tc.stop == "heartbeat" {
				require.Contains(t, w.Body.String(), "event: response.failed")
			}
			f.drain(t, 1, tc.row)
			require.True(t, armed.After(time.Now()))
			require.Equal(t, armed, w.onWrite, "the final write lost the live review guard")
			require.Equal(t, armed, w.onFlush)
			require.Zero(t, w.current)
		})
	}
}

func TestWSPressureQuotaReviewHeartbeatHandoff(t *testing.T) {
	w := &reviewWriteDeadline{ResponseRecorder: httptest.NewRecorder()}
	posts := 0
	var review time.Time
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		require.Zero(t, w.current, "guard while opening provider")
		posts++
		if posts == 1 {
			review, _ = r.Context().Deadline()
			return reasoningReply(r, 200, preDeliveryPingFrame+preDeliveryPreludeFrames), nil
		}
		require.Equal(t, review, w.onWrite)
		require.Equal(t, review, w.onFlush)
		require.True(t, w.onWrite.After(time.Now()), "the first provider wrote a heartbeat under a live guard")
		return reasoningReply(r, 200, sseData("response.completed", responsesWSCompletedFrame)), nil
	})
	mr := miniredis.RunT(t)
	_, other := preDeliveryCodexAccount(11)
	f, _, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, "http", codexPATExt(10, "fixture"), []*domain.Account{other})
	pinWSRoute(f.Proxy, 10)
	suspendForReview(t, mr, f)
	pinWSRoute(f.Proxy, 10, 11)
	AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
	require.Equal(t, 2, posts)
	require.Contains(t, w.Body.String(), ": keepalive")
	require.Contains(t, w.Body.String(), "response.completed")
	require.EqualValues(t, 11, f.drain(t, 1, 200).AccountID)
	require.True(t, w.onWrite.IsZero(), "the successor inherited a live review deadline")
}

type pressureClearFailure struct {
	*pressureDeadlineWriter
	onClear func()
}

func (w pressureClearFailure) SetWriteDeadline(at time.Time) error {
	if at.IsZero() {
		w.onClear()
		return io.ErrClosedPipe
	}
	return w.pressureDeadlineWriter.SetWriteDeadline(at)
}

func TestWSPressureQuotaReviewFailedClear(t *testing.T) {
	for _, mode := range []string{"heartbeat", "expired", "elapsed open"} {
		t.Run(mode, func(t *testing.T) {
			testReviewFailedClear(t, mode)
		})
	}
}

func testReviewFailedClear(t *testing.T, mode string) {
	posts := 0
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		posts++
		if posts == 1 {
			switch mode {
			case "heartbeat":
				return reasoningReply(r, 200, preDeliveryPingFrame+preDeliveryPreludeFrames), nil
			case "elapsed open":
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return idleHTTPResponse(t, r, false), nil
		}
		return reasoningReply(r, 200, sseData("response.completed", responsesWSCompletedFrame)), nil
	})
	mr := miniredis.RunT(t)
	_, other := preDeliveryCodexAccount(11)
	f, _, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, "http", codexPATExt(10, "fixture"), []*domain.Account{other})
	f.cfg.UpstreamStreamTimeout = time.Second
	pinWSRoute(f.Proxy, 10)
	suspendForReview(t, mr, f)
	pinWSRoute(f.Proxy, 10, 11)
	var reservations []int
	w := pressureClearFailure{&pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}, func() {
		ri, _ := f.sched.Runtime(11)
		reservations = append(reservations, int(ri.Concurrency))
	}}
	AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
	f.requireReleased(t)
	if mode == "heartbeat" {
		require.Equal(t, []int{0}, reservations, "one real heartbeat clear before reservation")
		require.Equal(t, 1, posts, "do not dispatch under an unreturned guard")
		require.Equal(t, ": keepalive\n", w.Body.String())
		us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		require.Empty(t, us)
		require.Len(t, es, 1)
		require.Empty(t, f.attempts.snapshot())
		require.Equal(t, domain.ErrAbort, es[0].ErrorType)
		return
	}
	require.Empty(t, reservations, "idle attempts never install a guard")
	require.Equal(t, 2, posts)
	require.EqualValues(t, 11, f.drain(t, 1, 200).AccountID)
}

// Hold an opened body until the upstream attempt expires. In a synctest
// bubble the watcher must also get its turn before the reader can return.
func idleHTTPResponse(t *testing.T, r *http.Request, bubble bool) *http.Response {
	body := terminalTail(func() error {
		select {
		case <-r.Context().Done():
			if bubble {
				synctest.Wait()
			}
			return r.Context().Err()
		case <-time.After(4 * time.Second):
			t.Error("upstream stream never reached its budget")
			return http.ErrHandlerTimeout
		}
	})
	return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(body)}
}

func TestHTTPIdleAttemptDeadline(t *testing.T) {
	for _, provider := range []string{"codex_http", "static"} {
		for _, lane := range rejectionLanes(true)[:2] {
			for _, wantCalls := range []int{1, 2} {
				t.Run(fmt.Sprintf("%s%s/calls=%d", provider, lane.path, wantCalls), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						var posts atomic.Int32
						terminal := sseData("response.completed", t6RespDone)
						rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
							defer r.Body.Close()
							if posts.Add(1) == 1 {
								return idleHTTPResponse(t, r, true), nil
							}
							return reasoningReply(r, 200, terminal), nil
						})
						f := newRetryFixture(t, rt, "http", 2, true)
						if provider == "static" {
							f.staticOnly(t, rt, "http://127.0.0.1:1")
						}
						f.cfg.UpstreamStreamTimeout = 2 * time.Second
						pinWSRoute(f.Proxy, []int64{1, 2}[:wantCalls]...)
						wantStatus := http.StatusBadGateway
						if wantCalls == 2 {
							wantStatus = http.StatusOK
						}
						expired := make(chan struct{})
						var body string
						var readErr error
						if lane.dir == "" {
							body, readErr = pressureH1(t, f.Proxy, wantStatus, expired)
						} else {
							f.key("ck-1", 1, lane.dir)
							r := httptest.NewRequest(http.MethodPost, lane.path, strings.NewReader(lane.body))
							r.Header.Set("Authorization", "Bearer ck-1")
							body, readErr = servePressureH1(t, AIRouter(f.Proxy), wantStatus, expired, r)
						}
						require.Equal(t, wantCalls, int(posts.Load()))
						require.NoError(t, readErr)
						require.NotEmpty(t, body)
						select {
						case <-expired:
							t.Fatal("idle downstream write deadline")
						default:
						}
						if wantCalls == 1 {
							require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream request failed"}}`, body)
							row := f.drain(t, 1, 0)
							require.Equal(t, domain.ErrTimeout, row.ErrorType)
							requireCommitState(t, row, CommitNotSent)
						} else {
							if lane.dir == "" {
								require.Equal(t, terminal, body)
							} else {
								require.Equal(t, 1, strings.Count(body, "data: [DONE]"), body)
							}
							require.EqualValues(t, 2, f.drain(t, 1, 200).AccountID)
						}
						attempt := f.attempts.snapshot()[0]
						require.EqualValues(t, 1, attempt.AccountID)
						require.Equal(t, string(domain.ErrTimeout), attempt.ErrorType)
						require.Equal(t, "not_sent", *attempt.CommitState)
					})
				})
			}
		}
	}
}

func pressureIdleTimeout(t *testing.T, posts *atomic.Int32, bubble bool) http.RoundTripper {
	t.Helper()
	return roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if posts.Add(1) == 1 {
			return idleHTTPResponse(t, r, bubble), nil
		}
		return reasoningReply(r, 200, sseData("response.completed", responsesWSCompletedFrame)), nil
	})
}

// Count attempted calls, not just received bytes: a writer can accept data
// after a deadline attempt, and a failed write must not trigger a bare flush.
type responseEndWriter struct {
	*pressureDeadlineWriter
	mode                             string
	headers, writes, flushes, clears int
}

func (w *responseEndWriter) WriteHeader(status int) {
	w.headers++
	w.ResponseRecorder.WriteHeader(status)
}

func (w *responseEndWriter) SetWriteDeadline(at time.Time) error {
	if at.IsZero() {
		w.clears++
		return nil
	}
	if err := w.pressureDeadlineWriter.SetWriteDeadline(at); err != nil {
		return err
	}
	switch w.mode {
	case "set error":
		return io.ErrClosedPipe
	case "unsupported":
		return http.ErrNotSupported
	}
	return nil
}

func (w *responseEndWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > 1 {
		switch w.mode {
		case "zero", "already failed":
			return 0, io.ErrClosedPipe
		case "partial":
			_, _ = w.ResponseRecorder.Write(p[:2])
			return 2, io.ErrClosedPipe
		case "panic":
			panic("end write")
		case "managed stall":
			select {
			case <-w.first: // the original watcher must still own this write
			case <-time.After(12 * time.Second):
				return 0, io.ErrClosedPipe
			}
		}
	}
	return w.ResponseRecorder.Write(p)
}

func (w *responseEndWriter) FlushError() error {
	w.flushes++
	if w.flushes > 1 && w.mode == "flush error" {
		return io.ErrClosedPipe
	}
	w.ResponseRecorder.Flush()
	return nil
}

func TestResponsesEndTarget(t *testing.T) {
	// net/http writes the terminating chunk only after all handler work. A
	// successful group must not leave a per-write deadline on the connection.
	for _, mode := range []string{"ordinary", "fast", "managed"} {
		t.Run("footer/"+mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newRetryFixture(t, roundTripperFuncProxy(func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF }), "http", 2, true)
				const format = domain.FormatOpenAIResponses
				c := &frozenResponseCaller{UpstreamCaller: f.callers[format], ret: streamReturn{route: routeBound}, cause: io.ErrUnexpectedEOF, budget: 2 * time.Second}
				if mode == "managed" {
					c.writeTimeout = 10 * time.Second
				}
				f.callers[format] = c
				router := AIRouter(f.Proxy)
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					router.ServeHTTP(w, r)
					if mode != "fast" {
						<-time.After(3 * time.Second)
					}
				})
				body, err := pressureHandlerH1(t, handler, http.StatusOK, nil)
				f.drain(t, 1, 0)
				requireResponsesFailure(t, body, "Upstream request failed")
				require.NoError(t, err, "complete H1 terminating chunk after final error flush")
			})
		})
	}
	for _, reject := range []bool{false, true} {
		t.Run(fmt.Sprint("previous/reject expiry=", reject), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := &responseEndWriter{pressureDeadlineWriter: &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder(), first: make(chan struct{}), rejectExpiry: reject}}
				var idleCalls atomic.Int32
				idle := pressureIdleTimeout(t, &idleCalls, true)
				posts := 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					posts++
					if posts == 1 {
						defer r.Body.Close()
						return reasoningReply(r, 200, preDeliveryPingFrame+preDeliveryPreludeFrames), nil
					}
					return idle.RoundTrip(r)
				}), "http", 2, true)
				pinWSRoute(f.Proxy, 1, 2)
				f.chatAttempt = &handoffAttempt{upstreamAttempt: f.chatAttempt, firstID: 2, expireWire: true}
				f.cfg.UpstreamStreamTimeout = time.Second
				AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
				synctest.Wait()
				require.Equal(t, 2, posts)
				require.Equal(t, domain.ErrTimeout, f.drain(t, 2, 0).ErrorType)
				require.Equal(t, []time.Duration{0}, w.offsets)
				require.Zero(t, w.clears)
				require.Contains(t, w.Body.String(), ": keepalive")
				want := 1 // first hop heartbeat only
				if reject {
					want++ // no actual deadline installed: the old envelope is live
				}
				require.Equal(t, want, w.writes)
				require.Equal(t, want, w.flushes)
				require.Equal(t, want-1, strings.Count(w.Body.String(), "event: response.failed"))
			})
		})
	}
	for _, mode := range []string{"plain", "shorter", "unsupported", "set error", "child canceled", "finished", "already failed", "zero", "partial", "flush error", "panic", "managed", "managed stall", "managed canceled", "managed pressure", "rejection", "quota"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newRetryFixture(t, roundTripperFuncProxy(func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF }), "http", 2, true)
				const format = domain.FormatOpenAIResponses
				c := &frozenResponseCaller{UpstreamCaller: f.callers[format], ret: streamReturn{route: routeBound}, cause: io.ErrUnexpectedEOF}
				if strings.HasPrefix(mode, "managed") {
					c.writeTimeout = 10 * time.Second
				}
				wantStatus := 0
				switch mode {
				case "shorter":
					c.budget = 3 * time.Second
				case "managed pressure":
					c.ret = streamReturn{route: routeHeartbeat, capacity: true}
				case "rejection":
					c.code, c.body, c.cause, wantStatus = 400, []byte(inputReject), nil, 400
				case "quota":
					c.cause, wantStatus = &quotaRefusal{reason: "insufficient_quota", notBefore: time.Now().Add(time.Minute)}, 429
				}
				f.callers[format] = c
				q, tap := wireObserverHarness(t, f.Proxy)
				f.SetAttemptLogs(retryInterrupt{&f.attempts, func() {
					switch mode {
					case "finished":
						c.scope.write.out.Finish()
					case "already failed":
						require.ErrorIs(t, c.scope.write.out.Heartbeat(), io.ErrClosedPipe)
					case "child canceled", "managed canceled":
						c.scope.write.cancel()
						synctest.Wait()
					}
				}})
				w := &responseEndWriter{mode: mode, pressureDeadlineWriter: &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder(), first: make(chan struct{})}}
				start := time.Now()
				run := func() { AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest)) }
				if mode == "panic" {
					require.PanicsWithValue(t, "end write", run)
				} else {
					run()
				}
				synctest.Wait()
				f.drain(t, 1, wantStatus)
				require.Zero(t, c.scope.write)
				require.Zero(t, q.GlobalInflight())
				require.Len(t, tap.snapshot(), 1)
				require.Zero(t, w.headers)
				require.Empty(t, w.Header().Get("Retry-After"))
				wire := w.Body.String()
				require.NotContains(t, wire, "[DONE]")
				switch mode {
				case "finished", "child canceled", "managed canceled", "set error":
					require.Equal(t, 1, w.writes)
					require.Equal(t, 1, w.flushes)
					require.Equal(t, ": keepalive\n", wire)
				case "zero", "partial", "already failed", "panic", "managed stall":
					require.Equal(t, 2, w.writes)
					require.Equal(t, 1, w.flushes)
					if mode == "managed stall" {
						require.GreaterOrEqual(t, time.Since(start), 10*time.Second)
						require.LessOrEqual(t, time.Since(start), 11*time.Second) // watcher samples once per second
					} else if mode == "partial" {
						require.Equal(t, ": keepalive\nev", wire)
					} else {
						require.Equal(t, ": keepalive\n", wire)
					}
				default:
					require.Equal(t, 2, w.writes)
					require.Equal(t, 2, w.flushes)
					require.Equal(t, 1, strings.Count(wire, "event: response.failed"))
					require.True(t, strings.HasPrefix(wire, ": keepalive\nevent: error\n"))
					if mode == "quota" {
						requireResponsesFailure(t, wire, domain.ResponsesQuotaMessage)
					} else if mode == "rejection" {
						requireInputErrorFrames(t, wire, "context_length_exceeded", "input too long")
					}
				}
				switch mode {
				case "plain", "shorter", "rejection", "quota":
					require.Equal(t, 1, w.clears)
				default:
					require.Zero(t, w.clears)
				}
				switch mode {
				case "managed stall":
					require.Equal(t, []time.Duration{0}, w.offsets)
				case "finished", "child canceled", "managed canceled", "already failed", "managed", "managed pressure":
					require.Empty(t, w.offsets)
				case "shorter":
					require.Equal(t, []time.Duration{3 * time.Second}, w.offsets)
				default:
					require.Equal(t, []time.Duration{10 * time.Second}, w.offsets)
				}
			})
		})
	}
}

func TestWSPressureBudgetExpiredOrdinaryWire(t *testing.T) {
	expired := make(chan struct{})
	var posts atomic.Int32
	f := newRetryFixture(t, pressureIdleTimeout(t, &posts, false), "http", 2, true)
	pinWSRoute(f.Proxy, 1, 2)
	f.chatAttempt = &handoffAttempt{upstreamAttempt: f.chatAttempt, firstID: 1, expireWire: true}
	f.cfg.UpstreamStreamTimeout = time.Second
	body, err := pressureH1(t, f.Proxy, http.StatusBadGateway, expired)
	waitAdmissionWSDone(t, expired)
	require.EqualValues(t, 1, posts.Load(), "a second, successful dispatch would bill undeliverable bytes")
	require.Error(t, err)
	require.Empty(t, body)
	require.Equal(t, domain.ErrTimeout, f.drain(t, 1, 0).ErrorType)
}

func TestWSPressureQuotaReviewIdleHandoff(t *testing.T) {
	expired := make(chan struct{})
	var posts atomic.Int32
	rt := pressureIdleTimeout(t, &posts, false)
	mr := miniredis.RunT(t)
	_, other := preDeliveryCodexAccount(11)
	f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, "http", codexPATExt(10, "fixture"), []*domain.Account{other})
	f.cfg.UpstreamStreamTimeout = time.Second
	pinWSRoute(f.Proxy, 10)
	now := suspendForReview(t, mr, f)
	pinWSRoute(f.Proxy, 10, 11)
	body, err := pressureH1(t, f.Proxy, http.StatusOK, expired)
	require.EqualValues(t, 2, posts.Load())
	stage, until, next := reviewRecord(t, hr)
	require.EqualValues(t, 1, stage)
	require.Zero(t, until)
	require.Equal(t, now.Add(10*time.Minute).UnixMilli(), next)
	require.NoError(t, err, "the unused review wire must be writable for the healthy provider")
	select {
	case <-expired:
		t.Fatal("idle review must not break the wire")
	default:
	}
	require.Contains(t, body, "response.completed")
	require.EqualValues(t, 11, f.drain(t, 1, 200).AccountID)
	require.Equal(t, string(domain.ErrTimeout), f.attempts.snapshot()[0].ErrorType)
}

// Prewarm pressure stops before Output exists. The final sink must still
// use the original review deadline, even if it has already elapsed.
func TestWSPressureQuotaReviewBeforeOpen(t *testing.T) {
	ws := &codexWSUpstream{last: 200, prewarmScript: pressureFrames(retryDelta)}
	up := newCodexWSServer(t, ws)
	base := gateReplayWrite(newFirstFrameGuardTransport(t, up.URL), false, nil)
	var wire *pressureReviewConn
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		require.Empty(t, wire.deadlines, "no guard while opening upstream")
		resp, err := base.RoundTrip(r)
		if err == nil {
			resp.Body.(*replayWriteBarrier).afterClose = func() error { <-r.Context().Done(); return nil }
		}
		return resp, err
	})
	mr := miniredis.RunT(t)
	f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, "ws", codexPATExt(10, "fixture"), nil)
	f.cfg.UpstreamStreamTimeout = 3 * time.Second
	now := suspendForReview(t, mr, f)
	_, flow := wireObserverHarness(t, f.Proxy)
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	wire = &pressureReviewConn{Conn: server}
	caller := &reviewCaller{}
	caller.wrap(f, "")
	w := &reviewPipeWriter{ResponseRecorder: httptest.NewRecorder(), conn: wire}
	watchdog := time.AfterFunc(5*time.Second, func() { _ = client.Close() })
	defer watchdog.Stop()
	AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
	require.Len(t, ws.prewarmsSnapshot(), 1)
	require.Empty(t, ws.framesSnapshot())
	require.Equal(t, domain.ErrTimeout, f.drain(t, 1, 0).ErrorType)
	requirePressureFlow(t, f, flow.snapshot(), 1, false, false)
	stage, until, next := reviewRecord(t, hr)
	require.EqualValues(t, 1, stage)
	require.Zero(t, until)
	require.Equal(t, now.Add(10*time.Minute).UnixMilli(), next)
	deadline, ok := caller.ctx.Deadline()
	require.True(t, ok)
	require.Equal(t, []time.Time{deadline}, wire.deadlines, "never clear or renew the elapsed review deadline")
	require.Equal(t, http.StatusOK, w.Code, "no late WriteHeader")
	require.NoError(t, w.err, "no write attempt after logical expiry")
	_, err := wire.Write([]byte("probe"))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded, "the underlying deadline remains in force")
}

func TestWSPressureWriteDeadlineAcrossAttempts(t *testing.T) {
	for _, lane := range []string{"codex_http", "static", "converted"} {
		for _, mode := range []string{"expired", "usable", "idle"} {
			t.Run(lane+"/"+mode, func(t *testing.T) {
				ws := &codexWSUpstream{last: 200, prewarmScript: pressureFrames(retryDelta)}
				up := newCodexWSServer(t, ws)
				synctest.Test(t, func(t *testing.T) {
					w := &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder(), first: make(chan struct{}), rejectExpiry: mode == "usable"}
					base := gateReplayWrite(pressureUpgrade(up.Config.Handler), false, nil)
					posts := 0
					rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodGet {
							return base.RoundTrip(r)
						}
						posts++
						return idleHTTPResponse(t, r, true), nil
					})
					f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 2, true)
					f.cfg.UpstreamStreamTimeout = 3 * time.Second
					r := contResponsesReq(retryRequest)
					if lane == "codex_http" {
						tpl := *f.accounts[0].Template
						tpl.ID, tpl.CodexResponsesTransport = 2, domain.CodexResponsesTransportHTTP
						f.accounts[0].TemplateID, f.accounts[0].Template = tpl.ID, &tpl
						f.reload(t)
						pinWSRoute(f.Proxy, 1, 2)
					} else {
						f.staticSecond(t, rt)
						pinWSRoute(f.Proxy, 2, 1)
						if lane == "converted" {
							f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
							r = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
							r.Header.Set("Authorization", "Bearer ck-1")
						}
					}
					if mode != "idle" {
						firstID := int64(2)
						if lane == "codex_http" {
							firstID = 1
						}
						f.chatAttempt = &handoffAttempt{upstreamAttempt: f.chatAttempt, firstID: firstID, expireWire: true}
					}
					limit := time.Now().Add(9 * time.Second)
					ctx, cancel := context.WithDeadline(r.Context(), limit)
					defer cancel()
					AIRouter(f.Proxy).ServeHTTP(w, r.WithContext(ctx))
					require.Equal(t, 1, posts)
					require.Empty(t, ws.framesSnapshot())
					if mode == "expired" {
						require.Zero(t, len(ws.prewarmsSnapshot()), "do not dispatch on an expired wire")
						require.Equal(t, domain.ErrTimeout, f.drain(t, 1, 0).ErrorType)
						require.Equal(t, []time.Duration{0}, w.offsets, "never renew an expired wire")
						return
					}
					require.Len(t, ws.prewarmsSnapshot(), 1)
					row := f.drain(t, 2, 0)
					require.Equal(t, domain.ErrNetwork, row.ErrorType)
					require.Contains(t, *row.ErrorMessage, "frames_timeout")
					require.Positive(t, time.Until(limit))
					require.Equal(t, string(domain.ErrTimeout), f.attempts.snapshot()[0].ErrorType)
					if mode == "idle" {
						require.Equal(t, []time.Duration{time.Until(limit)}, w.offsets, "only the final pressure sink owns the wire")
					} else {
						require.Equal(t, []time.Duration{0, time.Until(limit)}, w.offsets, "prewarm pressure cannot extend the live ingress deadline")
					}
				})
			})
		}
	}
}

func TestWSPressureWriteDeadlineSink(t *testing.T) {
	// A real deadline can expire in SetWriteDeadline, before even a buffered
	// header is allowed. A recorder would still accept these bytes.
	for _, mode := range []string{"json", "heartbeat", "review", "unsupported"} {
		t.Run("arm_expiry/"+mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newRetryFixture(t, roundTripperFuncProxy(func(*http.Request) (*http.Response, error) {
					return nil, errors.New("unexpected upstream")
				}), domain.CodexResponsesTransportWS, 1, true)
				server, client := net.Pipe()
				defer server.Close()
				defer client.Close()
				start := time.Now()
				limit := start.Add(10 * time.Second)
				var review time.Time
				if mode == "review" {
					review = start.Add(3 * time.Second)
					limit = review
				}
				w := &reviewReceiptWriter{ResponseRecorder: httptest.NewRecorder()}
				w.arm = func(d time.Time) {
					require.Equal(t, limit, d)
					if mode == "unsupported" {
						w.armErr = http.ErrNotSupported
					} else {
						require.NoError(t, server.SetWriteDeadline(d))
					}
					<-time.After(time.Until(d))
				}
				st := attemptState{format: domain.FormatOpenAIResponses, wireCommitted: mode == "heartbeat"}
				last := attemptDisposition{localPressure: true, kind: failoverRuleKind(0, io.ErrUnexpectedEOF)}
				f.writeFailoverExhausted(t.Context(), w, st.format, "write", 10, start, "gpt-4o", &api.Selection{AccountID: 1}, 1, nil, last, io.ErrUnexpectedEOF, nil, nil, st, &httpSink{}, time.Time{}, review)
				require.EqualValues(t, 1, w.arms.Load())
				require.Equal(t, limit, time.Now())
				require.Zero(t, w.headers)
				require.Zero(t, w.writes)
				require.Zero(t, w.flushes)
				require.Zero(t, w.clears.Load())
			})
		})
	}
	// The pump has already retired under pressure when the first delta reaches
	// a blocked client. A real breaker must end here, never enter the final sink.
	t.Run("blocked_pressure", func(t *testing.T) {
		up, ws := newCodexWSScriptUpstream(t, pressureFrames(retryDelta)...)
		synctest.Test(t, func(t *testing.T) {
			f := newRetryFixture(t, gateReplayWrite(pressureUpgrade(up.Config.Handler), true, nil), "ws", 2, true)
			f.cfg.UpstreamStreamTimeout = 3 * time.Second
			server, client := net.Pipe()
			defer client.Close()
			defer server.Close()
			w := &filesBlockedWriter{ResponseRecorder: httptest.NewRecorder(), filesDeadlineConn: &filesDeadlineConn{Conn: server}}
			watchdog := time.AfterFunc(12*time.Second, func() { client.Close() })
			defer watchdog.Stop()
			start := time.Now()
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
			require.ErrorIs(t, w.err, os.ErrDeadlineExceeded)
			require.Equal(t, start.Add(3*time.Second), w.deadline)
			require.Equal(t, w.deadline, time.Now(), "no renewal after breaking a real write")
			require.Len(t, ws.framesSnapshot(), 1)
			row := f.drain(t, 0, 0)
			require.Equal(t, domain.ErrTimeout, row.ErrorType)
			require.Contains(t, *row.ErrorMessage, "frames_timeout")
			requireCommitState(t, row, CommitUpstreamResponded)
			require.Zero(t, f.sched.RuleEventsSubmitted())
		})
	})
	for _, mode := range []string{"json", "heartbeat", "request", "review_earlier", "review_same", "review_later", "review_expired", "expired", "canceled", "other_failure"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newRetryFixture(t, roundTripperFuncProxy(func(*http.Request) (*http.Response, error) {
					return nil, errors.New("unexpected upstream")
				}), domain.CodexResponsesTransportWS, 1, true)
				server, client := net.Pipe()
				defer client.Close()
				defer server.Close()
				wire := &pressureReviewConn{Conn: server}
				w := &filesBlockedWriter{ResponseRecorder: httptest.NewRecorder(), filesDeadlineConn: &filesDeadlineConn{Conn: wire}}
				ctx := t.Context()
				st := attemptState{format: domain.FormatOpenAIResponses}
				last := attemptDisposition{localPressure: mode != "other_failure"}
				cause := error(io.ErrUnexpectedEOF)
				start := time.Now()
				var reviewDeadline time.Time
				switch mode {
				case "review_earlier":
					reviewDeadline = start.Add(3 * time.Second)
				case "review_same":
					reviewDeadline = start.Add(10 * time.Second)
				case "review_later":
					reviewDeadline = start.Add(20 * time.Second)
				case "review_expired":
					reviewDeadline = start.Add(-time.Second)
				case "heartbeat":
					st.wireCommitted = true
				case "request":
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
				case "expired":
					st.writeExpired = true
					require.NoError(t, w.SetWriteDeadline(start))
					<-time.After(time.Second)
				case "canceled":
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					cancel()
				}
				last.kind = failoverRuleKind(0, cause)
				watchdog := time.AfterFunc(12*time.Second, func() { client.Close() })
				defer watchdog.Stop()
				before := time.Now()
				f.writeFailoverExhausted(ctx, w, st.format, "write", 10, start, "gpt-4o", &api.Selection{AccountID: 1}, 1, nil, last, cause, nil, nil, st, &httpSink{}, time.Time{}, reviewDeadline)
				switch mode {
				case "expired":
					require.Zero(t, time.Since(before))
					require.Equal(t, []time.Time{start}, wire.deadlines)
					require.NoError(t, w.err)
				case "canceled":
					require.Zero(t, time.Since(before))
					require.Empty(t, wire.deadlines, "a dead wire must not be revived")
				case "review_expired":
					require.Zero(t, time.Since(before))
					require.Equal(t, []time.Time{reviewDeadline}, wire.deadlines)
					require.Equal(t, http.StatusOK, w.Code, "no late WriteHeader")
					require.NoError(t, w.err, "no write attempt after logical expiry")
					_, err := wire.Write([]byte("probe"))
					require.ErrorIs(t, err, os.ErrDeadlineExceeded)
					require.Zero(t, time.Since(before))
				case "other_failure":
					require.Empty(t, wire.deadlines)
					require.Equal(t, 12*time.Second, time.Since(before))
				default:
					limit := 10 * time.Second
					if mode == "request" || mode == "review_earlier" {
						limit = 3 * time.Second
					}
					require.Equal(t, limit, time.Since(before))
					require.Equal(t, []time.Time{before.Add(limit)}, wire.deadlines)
					require.Error(t, w.err)
					require.Equal(t, mode == "heartbeat", w.Code == http.StatusOK)
				}
			})
		})
	}
}

func TestWSPressureHealth(t *testing.T) {
	testHealthSink.reset()
	t.Cleanup(testHealthSink.reset)
	h := newHealthReadback(t).h
	ws := &codexWSUpstream{last: 200, frameScript: pressureFrames(retryDelta)}
	up := newCodexWSServer(t, ws)
	base := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
	blocked := gateReplayWrite(base, true, nil)
	read := make(chan struct{}, 2)
	broken := &codexWSUpstream{last: 200, onCreate: func(*websocket.Conn) { read <- struct{}{} }}
	// As in TestWSReplayBoundary/late_write, fail the write after the peer receives it.
	control := gateReplayWrite(newProxyOfficialRewriteTransportWithAssert(t, newCodexWSServer(t, broken).URL), true, read)
	prior := testEgressRoundTripper
	var calls int
	testEgressRoundTripper = roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls > 2 {
			return control.RoundTrip(r)
		}
		return blocked.RoundTrip(r)
	})
	t.Cleanup(func() { testEgressRoundTripper = prior })
	logs, errs := &captureLogStore{}, &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexOAuth, map[int64]*domain.AccountExt{
		10: codexWSExt(10, "fixture-10", "fixture-A"), 20: codexWSExt(20, "fixture-20", "fixture-B"),
	}, up.URL, nil, nil, logs, withCodexResponsesTransport(domain.CodexResponsesTransportWS))
	p.errlog = usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, FlushInterval: time.Hour}, errs, nil)
	q, flow := wireObserverHarness(t, p)
	const session = "quality-session" // private:10 on the two-domain ring, as in TestRuntimeHealthAffinityVisibility
	format := domain.FormatOpenAIResponses
	decisions, err := scheduler.NewRoutingCompiler().Compile(scheduler.CompilerInputs{Static: p.sched.View().StaticView()})
	require.NoError(t, err)
	d, ok := decisions.Route(10, string(format), "gpt-4o")
	require.True(t, ok)
	p.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(format), "gpt-4o"), d)
	for _, body := range []string{retryRequest, replayAggregate, retryRequest} {
		r := contResponsesReq(body)
		r.Header.Set("Session-Id", session)
		AIRouter(p).ServeHTTP(httptest.NewRecorder(), r)
		p.sched.FlushRules()
		if calls == 2 {
			require.Empty(t, h.View())
			require.Empty(t, testHealthSink.eventsFor(10))
			require.Zero(t, snapshotQualityAttempts(q))
		}
	}
	require.Equal(t, 3, calls)
	require.Len(t, ws.framesSnapshot(), 2)
	obs := flow.snapshot()
	require.Len(t, obs, 3)
	for _, o := range obs {
		require.EqualValues(t, 10, o.AccountID)
	}
	require.Len(t, broken.framesSnapshot(), 1)
	require.Len(t, h.View(), 1)
	events := testHealthSink.eventsFor(10)
	require.Len(t, events, 1)
	require.Equal(t, "network", events[0].kind.String())
	sel, _, _, err := p.selectWithPlan(10, format, "gpt-4o", api.AttemptPlanIdentity{RequestID: "after", UserID: 1}, scheduler.Execution{HasAffinity: true, AffinityHash: scheduler.CacheAffinityHash(session), ApplyModelMapping: true})
	require.NoError(t, err)
	defer sel.HandleOrDetached().Release()
	require.EqualValues(t, 20, sel.AccountID)
	us, es := drainSurface(t, p, logs, errs)
	require.Len(t, us, 1)
	require.Len(t, es, 3)
}
