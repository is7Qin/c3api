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
	retired atomic.Bool
	expired <-chan struct{}
}

func (b *pressureReadBudget) Err() error {
	if b.retired.Load() {
		b.trigger()
		if b.expired != nil { // force the watcher to win before Release
			select {
			case <-b.expired:
			case <-time.After(3 * time.Second):
				panic("write watcher never expired the wire")
			}
		}
	}
	return b.h7BudgetCtx.Err()
}

type pressureDeadlineWriter struct {
	*httptest.ResponseRecorder
	offsets []time.Duration
	first   chan struct{}
}

func (w *pressureDeadlineWriter) SetWriteDeadline(at time.Time) error {
	w.offsets = append(w.offsets, time.Until(at))
	if w.first != nil && !at.IsZero() && !at.After(time.Now()) {
		close(w.first)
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
			// The watcher can lose to Release. Only an actual deadline(now)
			// precludes the final sink's +10s deadline, never a timeout alone.
			require.Len(t, w.offsets, 1)
			if phase == "relay" || phase == "read" {
				require.Contains(t, []time.Duration{0, 10 * time.Second}, w.offsets[0])
			} else {
				require.Equal(t, 10*time.Second, w.offsets[0], "no downstream Output before open")
			}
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

// A half-open attempt owns a review deadline, but the watcher can already
// have shortened it. A pressure stop must not clear it before the final sink.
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
			w := &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder(), first: make(chan struct{})}
			b := &pressureReadBudget{expired: w.first}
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
			require.Len(t, w.offsets, 2, "review deadline, then watcher expiry only: %v", w.offsets)
			require.Positive(t, w.offsets[0])
			require.LessOrEqual(t, w.offsets[1], time.Duration(0))
			if tc.stage == 1 {
				require.Equal(t, now.Add(10*time.Minute).UnixMilli(), next)
				require.Equal(t, 502, w.Code)
				require.Equal(t, domain.ErrTimeout, f.drain(t, 1, 0).ErrorType)
				requirePressureFlow(t, f, obs, 1, false, false)
				return
			}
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
		budget.expired = parent.Done() // both budgets must expire before returning the consumed fatal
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
		prior := preDeliveryFailure{err: withRetryAdvice(io.ErrUnexpectedEOF, sdkbridge.RetryAdvice{Forbidden: true})}
		st := attemptState{delivery: &streamDelivery{}}
		carryPreDelivery(t.Context(), true, wsPressure{}, AttemptUsage{}, nil) // no dispatch owner
		for _, x := range []struct {
			err       error
			committed bool
		}{{prior, false}, {gatewayBudgetError{prior}, true}} {
			got := unwrapPreDelivery(x.err, st, x.committed)
			require.Equal(t, x.err, got)
			require.False(t, st.deliveredCommitted())
			_, evidence := unwrapRecoveryEvidence(got)
			require.Zero(t, evidence)
		}
		got := unwrapPreDelivery(prior, st, true)
		require.True(t, st.deliveredCommitted())
		_, evidence := unwrapRecoveryEvidence(got)
		require.True(t, evidence.veto)
	})
	for _, lane := range []string{"static", "codex", "previous_heartbeat"} {
		t.Run(lane, func(t *testing.T) {
			old := preDeliveryFailure{err: withRetryAdvice(domain.ErrUpstreamBackpressure, sdkbridge.RetryAdvice{Forbidden: true})}
			var raw error = old
			if lane != "static" { // zero current advice strips this prior attempt wrapper
				raw = withRetryAdvice(old, sdkbridge.RetryAdvice{Unsent: true})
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
					require.Equal(t, domain.ErrAbort, es[0].ErrorType)
					require.Equal(t, 200, es[0].StatusCode)
					requireCommitState(t, es[0], CommitNotSent)
					require.Zero(t, f.sched.RuleEventsSubmitted())
				} else {
					require.Equal(t, 3*time.Second, at.Sub(start))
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
	if string(p) == "]" || strings.Contains(string(p), "event: error") {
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
					start = start.Add(2 * time.Second) // pressure won before the error write
					require.Equal(t, domain.ErrNetwork, es[0].ErrorType)
					require.Zero(t, us[0].TotalTokens)
				} else {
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
	server, client := net.Pipe()
	defer client.Close()
	srv := http.Server{Handler: AIRouter(p)}
	wire := &pressureReviewConn{Conn: server, expired: expired}
	require.ErrorIs(t, srv.Serve(&filesPipeListener{conn: wire}), net.ErrClosed)
	require.NoError(t, client.SetDeadline(time.Now().Add(8*time.Second)))
	r := contResponsesReq(retryRequest)
	r.Close = true
	require.NoError(t, r.Write(client))
	resp, err := http.ReadResponse(bufio.NewReader(client), r)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	require.Equal(t, status, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	return string(body), err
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

// No Output existed during the HTTP open. An ordinary review timeout must
// release the pre-arm even if the final error is the only downstream write.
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

func TestWSPressureQuotaReviewHeartbeatHandoff(t *testing.T) {
	w := &reviewWriteDeadline{ResponseRecorder: httptest.NewRecorder()}
	posts := 0
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		posts++
		if posts == 1 {
			return reasoningReply(r, 200, preDeliveryPingFrame+preDeliveryPreludeFrames), nil
		}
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

func TestWSPressureQuotaReviewIdleHandoff(t *testing.T) {
	expired := make(chan struct{})
	var posts atomic.Int32
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if posts.Add(1) == 1 {
			body, writer := io.Pipe()
			go func() {
				select {
				case <-expired: // idle relay actually expired the review wire
				case <-time.After(4 * time.Second):
					t.Error("review watcher never expired the idle wire")
				}
				_ = writer.CloseWithError(context.DeadlineExceeded)
			}()
			return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
		}
		return reasoningReply(r, 200, sseData("response.completed", responsesWSCompletedFrame)), nil
	})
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
	require.Contains(t, body, "response.completed")
	require.EqualValues(t, 11, f.drain(t, 1, 200).AccountID)
}

// Prewarm pressure stops before Output exists. The review itself armed the
// downstream wire, so an elapsed review cannot grant the final sink more time.
func TestWSPressureQuotaReviewBeforeOpen(t *testing.T) {
	ws := &codexWSUpstream{last: 200, prewarmScript: pressureFrames(retryDelta)}
	up := newCodexWSServer(t, ws)
	base := gateReplayWrite(newFirstFrameGuardTransport(t, up.URL), false, nil)
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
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
	wire := &pressureReviewConn{Conn: server}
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
	require.Len(t, wire.deadlines, 1, "never clear or renew the elapsed pre-arm")
	require.ErrorIs(t, w.err, os.ErrDeadlineExceeded)
}

func TestWSPressureWriteDeadlineAcrossAttempts(t *testing.T) {
	for _, lane := range []string{"codex_http", "static", "converted"} {
		t.Run(lane, func(t *testing.T) {
			ws := &codexWSUpstream{last: 200, prewarmScript: pressureFrames(retryDelta)}
			up := newCodexWSServer(t, ws)
			synctest.Test(t, func(t *testing.T) {
				w := &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder(), first: make(chan struct{})}
				base := gateReplayWrite(pressureUpgrade(up.Config.Handler), false, nil)
				posts := 0
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet {
						return base.RoundTrip(r)
					}
					posts++
					body, writer := io.Pipe()
					go func() {
						<-w.first // fail the read only after the first watcher expires this wire
						_ = writer.CloseWithError(context.DeadlineExceeded)
					}()
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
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
				AIRouter(f.Proxy).ServeHTTP(w, r)
				require.Equal(t, 1, posts)
				require.Len(t, ws.prewarmsSnapshot(), 1)
				require.Empty(t, ws.framesSnapshot())
				row := f.drain(t, 2, 0)
				require.Equal(t, domain.ErrNetwork, row.ErrorType)
				require.Contains(t, *row.ErrorMessage, "frames_timeout")
				require.Equal(t, []time.Duration{0}, w.offsets, "later prewarm must not renew the first deadline")
			})
		})
	}
}

func TestWSPressureWriteDeadlineSink(t *testing.T) {
	for _, mode := range []string{"json", "heartbeat", "request", "review_earlier", "review_later", "canceled", "expired", "other_failure"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newRetryFixture(t, roundTripperFuncProxy(func(*http.Request) (*http.Response, error) {
					return nil, errors.New("unexpected upstream")
				}), domain.CodexResponsesTransportWS, 1, true)
				server, client := net.Pipe()
				defer client.Close()
				defer server.Close()
				w := &filesBlockedWriter{ResponseRecorder: httptest.NewRecorder(), filesDeadlineConn: &filesDeadlineConn{Conn: server}}
				ctx := t.Context()
				st := attemptState{format: domain.FormatOpenAIResponses}
				last := attemptDisposition{localPressure: mode != "other_failure"}
				cause := error(io.ErrUnexpectedEOF)
				start := time.Now()
				var reviewDeadline time.Time
				switch mode {
				case "review_earlier", "review_later":
					reviewDeadline = start.Add(3 * time.Second)
					if mode == "review_later" {
						reviewDeadline = start.Add(20 * time.Second)
					}
					require.NoError(t, w.SetWriteDeadline(reviewDeadline))
				case "heartbeat":
					st.delivery = &streamDelivery{committed: true}
				case "request":
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
				case "canceled":
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					cancel()
				case "expired":
					// The relay already broke the wire on the gateway budget.
					cause = gatewayBudgetError{context.DeadlineExceeded}
					st.writeExpired = true
					require.NoError(t, w.SetWriteDeadline(start))
					<-time.After(time.Second)
				}
				last.kind = failoverRuleKind(0, cause)
				watchdog := time.AfterFunc(12*time.Second, func() { client.Close() })
				defer watchdog.Stop()
				before := time.Now()
				f.writeFailoverExhausted(ctx, w, st.format, "write", 10, start, "gpt-4o", &api.Selection{AccountID: 1}, 1, last, cause, nil, nil, st, &httpSink{}, time.Time{}, reviewDeadline)
				switch mode {
				case "canceled", "expired":
					require.Zero(t, time.Since(before))
					require.False(t, w.deadline.After(start), "a dead wire must not be revived")
				case "other_failure":
					require.Zero(t, w.deadline)
					require.Equal(t, 12*time.Second, time.Since(before))
				default:
					limit := 10 * time.Second
					if mode == "request" || mode == "review_earlier" {
						limit = 3 * time.Second
					}
					require.Equal(t, limit, time.Since(before))
					require.Equal(t, before.Add(limit), w.deadline)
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
	const session = "test-session"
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
