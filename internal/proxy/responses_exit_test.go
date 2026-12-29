// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/logx"
	"github.com/is7qin/c3api/pkg/sserelay"
)

func TestResponsesBoundRecovery(t *testing.T) {
	now := time.Date(2026, 8, 17, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		status   AttemptStatus
		evidence recoveryEvidence
	}{
		{"next", 503, recoveryEvidence{}},
		{"previous", 429, recoveryEvidence{unsent: true}},
		{"wait", 429, recoveryEvidence{unsent: true, notBefore: now.Add(time.Second)}},
		{"revise", 400, recoveryEvidence{}},
		{"projected quota", 429, recoveryEvidence{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := recoveryInput{outcome: retryBase(CommitUpstreamResponded, ResultFailed, tc.status, tc.status == 400),
				remaining: 1, now: now, classified: true, canRevise: tc.status == 400, evidence: tc.evidence}
			require.NotZero(t, decideRecovery(in))
			in.bound = true
			require.Equal(t, recoveryDecision{}, decideRecovery(in))
		})
	}
	in := recoveryInput{outcome: retryOutcomeForAttempt(attemptOpt(), 0, io.EOF, false), remaining: 1, committed: true}
	require.Equal(t, recoveryDecision{first: recoveryNext}, decideRecovery(in), "an envelope is not binding")
}

func TestResponsesExitTable(t *testing.T) {
	for _, tc := range []struct {
		name     string
		delivery sserelay.Delivery
		facts    responseExitFacts
		want     responseRoute
	}{
		{"uncommitted refusal", sserelay.DeliveryNone, responseExitFacts{status: 400, recognized: true}, routeUncommitted},
		{"heartbeat only", sserelay.DeliveryEnvelope, responseExitFacts{}, routeHeartbeat},
		{"heartbeat known code", sserelay.DeliveryEnvelope, responseExitFacts{status: 429}, routeLocal},
		{"heartbeat quota", sserelay.DeliveryEnvelope, responseExitFacts{quota: true}, routeLocal},
		{"heartbeat expired", sserelay.DeliveryEnvelope, responseExitFacts{gatewayExpired: true}, routeLocal},
		{"heartbeat refusal then expiry", sserelay.DeliveryEnvelope, responseExitFacts{recognized: true, gatewayExpired: true}, routeHeartbeat},
		{"disclosed", sserelay.DeliveryPrelude, responseExitFacts{status: 503}, routeBound},
		{"disclosed late deadline", sserelay.DeliveryPrelude, responseExitFacts{gatewayExpired: true}, routeBound},
		{"business", sserelay.DeliveryBusiness, responseExitFacts{status: 429}, routeLocal},
		{"through", sserelay.DeliveryPrelude, responseExitFacts{through: true}, routeLocal},
		{"write failed", sserelay.DeliveryPrelude, responseExitFacts{state: sserelay.OutputState{WriteFailed: true}, quota: true}, routeLocal},
		{"client ended", sserelay.DeliveryPrelude, responseExitFacts{clientEnded: true, capacity: true}, routeLocal},
		{"capacity", sserelay.DeliveryNone, responseExitFacts{capacity: true}, routeUncommitted},
		{"capacity after heartbeat", sserelay.DeliveryEnvelope, responseExitFacts{capacity: true, gatewayExpired: true}, routeHeartbeat},
		{"capacity after disclosure", sserelay.DeliveryPrelude, responseExitFacts{capacity: true}, routeBound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.facts
			f.state.Delivery, f.hasOwner, f.err = tc.delivery, true, io.ErrUnexpectedEOF
			require.Equal(t, tc.want, routeResponsesExit(f))
			if tc.delivery != sserelay.DeliveryNone {
				f.hasOwner = false
				require.Equal(t, routeLocal, routeResponsesExit(f))
			}
		})
	}
	for _, lane := range []string{"codex", "static"} {
		t.Run(lane+"/no dispatch", func(t *testing.T) {
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				return reasoningReply(r, 200, preDeliveryPreludeScript), nil
			})
			f := newRetryFixture(t, rt, "http", 2, true)
			if lane == "static" {
				f.staticOnly(t, rt, "http://127.0.0.1:1")
			}
			const format = domain.FormatOpenAIResponses
			sel, _ := f.hold(t, format)
			w := httptest.NewRecorder()
			_, _, handled, _ := f.callers[format].Call(t.Context(), w, contResponsesReq(retryRequest), "no-owner", 10, time.Now(), sel, "fixture", []byte(retryRequest), true)
			require.True(t, handled, "no owner to take a committed heartbeat")
			require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.failed"))
			require.Empty(t, f.attempts.snapshot())
			used, errs := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Empty(t, used)
			require.Len(t, errs, 1)
			var terminal *bool // static intercepted the payload before classification
			if lane == "codex" {
				terminal = new(false)
			}
			requireStreamObservation(t, errs[0], 0, 0, terminal)
			f.requireReleased(t)
		})
	}
}

// Simulate the upstream's post-relay receipt, not the eligibility decision.
// The real loop still owns the session, selection, observations and sink.
type frozenResponseCaller struct {
	UpstreamCaller
	scope                *dispatchScope
	ret                  streamReturn
	code                 int
	body                 []byte
	cause                error
	budget, writeTimeout time.Duration
}

func (c *frozenResponseCaller) CallWithDelivery(ctx context.Context, w http.ResponseWriter, _ *http.Request, _ string, _ int64, _ time.Time, _ *api.Selection, _ string, _ []byte, _ bool, delivery responseDelivery) (int, []byte, bool, error) {
	c.scope = delivery.scope
	var cancel context.CancelFunc
	if c.budget != 0 {
		ctx, cancel = context.WithTimeout(ctx, c.budget)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	c.scope.write = dispatchWrite{cancel: cancel, out: sserelay.NewOutput(w, 0, sserelay.OutputOptions{Ctx: ctx, Cancel: cancel, WriteTimeout: c.writeTimeout})}
	if c.ret.route != routeUncommitted {
		_ = c.scope.write.out.Heartbeat()
	}
	delivery.handoff(c.ret, true, wsPressure{}, AttemptUsage{}, new(int64(7)))
	return c.code, c.body, false, c.cause
}

type truncationLogBarrier struct {
	context.Context
	observe func()
}

func (c truncationLogBarrier) Err() error {
	c.observe()
	return c.Context.Err()
}

func TestResponsesExitTruncationLogBarrier(t *testing.T) {
	up, _ := newCodexWSCloseUpstream(t, websocket.StatusInternalError, t6RespCreated)
	path := filepath.Join(t.TempDir(), "truncation.log")
	logger, err := logx.New("debug", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = logger.Close() })
	synctest.Test(t, func(t *testing.T) {
		f := newRetryFixture(t, pressureUpgrade(up.Config.Handler), "ws", 1, true)
		var budget atomic.Pointer[h7BudgetCtx]
		f.log, f.streamBudget = logger, replayBudget(&budget)
		sel, _, attempt, err := f.selectWithPlan(10, domain.FormatOpenAIResponses, "gpt-4o", api.AttemptPlanIdentity{RequestID: "close", UserID: 1}, scheduler.Execution{})
		require.NoError(t, err)
		defer sel.HandleOrDetached().Release()
		ctx, d := f.beginDispatch(t.Context(), sel, attempt, nil, domain.EgressPin{})
		require.NotNil(t, d)
		defer d.abandon()
		defer d.write.release()
		// At the first ingress sample after the synchronous log write, force
		// expiry and join any runnable watcher before letting the caller proceed.
		fired := false
		ingress := truncationLogBarrier{t.Context(), func() {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			if !fired && strings.Contains(string(data), "upstream ws closed before terminal") {
				fired = true
				budget.Load().trigger()
				synctest.Wait()
			}
		}}
		w := &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		r := contResponsesReq(retryRequest).WithContext(ingress)
		_, _, handled, cause := f.callCodexResponses(ctx, w, r, "close", 10, time.Now(), sel, []byte(retryRequest), true, responseDelivery{scope: d})
		require.False(t, handled)
		duringAttribution := fired
		ingress.observe() // the diagnostic must have run by return, before release
		require.True(t, fired)
		require.Empty(t, w.offsets, "an idle watcher must not outlive truncation diagnostics")
		require.False(t, duringAttribution, "diagnostics preceded attribution")
		require.Equal(t, &streamTruncated{code: 1011}, cause)
		require.Equal(t, routeUncommitted, d.handoff.stream.route)
	})
}

type refusalFlushWriter struct {
	*responseEndWriter
	firstFlush chan struct{}
}

func (w *refusalFlushWriter) FlushError() error {
	err := w.responseEndWriter.FlushError()
	if w.flushes == 1 {
		close(w.firstFlush)
	}
	return err
}

// The same real refusal after a published pair belongs to the loop. A first
// delta moves quota handling into the caller, before its final ingress sample.
func TestResponsesExitPublishedRefusal(t *testing.T) {
	for _, mode := range []string{"expired read", "fatal cancel", "quota cancel", "delta quota cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var budget pressureReadBudget
			var scope *dispatchScope
			w := &refusalFlushWriter{
				responseEndWriter: &responseEndWriter{
					mode:                   "unsupported",
					pressureDeadlineWriter: &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder()},
				},
				firstFlush: make(chan struct{}),
			}
			frames := []string{t6RespCreated, progressFrame}
			business := mode == "delta quota cancel"
			if business {
				frames = append(frames, retryDelta)
			}
			quota := strings.Contains(mode, "quota")
			refusal := codexWSIneligibleFrame
			if quota {
				refusal = wsErrFrame429
			}
			ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
				for _, frame := range frames {
					if err := c.Write(t.Context(), websocket.MessageText, []byte(frame)); err != nil {
						t.Error(err)
						return
					}
				}
				select {
				case <-w.firstFlush:
				case <-time.After(3 * time.Second):
					t.Error("no published opening")
					return
				}
				if mode == "expired read" {
					// State takes the write lock: let Publish finish its post-flush
					// checks before expiring on normalization of the next read.
					if scope.write.out.State().Delivery != sserelay.DeliveryPrelude {
						t.Error("expected a bound response before the refusal")
						return
					}
					budget.retired.Store(true)
				}
				if err := c.Write(t.Context(), websocket.MessageText, []byte(refusal)); err != nil {
					t.Error(err)
				}
			}}
			rt := newFirstFrameGuardTransport(t, newCodexWSServer(t, ws).URL)
			f, hr, _ := newQuotaProxyTransport(t, rt, "ws", siwcGuardExt(10, "at", "rt"))
			f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
				scope = dispatchFromContext(parent)
				budget.h7BudgetCtx = newH7BudgetCtx(parent)
				return &budget, budget.trigger
			}
			actions := 0
			act := func() {
				actions++
				if mode == "expired read" {
					require.ErrorIs(t, budget.h7BudgetCtx.Err(), context.DeadlineExceeded, "expiry must precede the verdict")
					return
				}
				require.NoError(t, budget.h7BudgetCtx.Err())
				budget.trigger()
				cancel()
			}
			if quota {
				hr.client.AddHook(&filesAfterEval{after: func() error { act(); return nil }})
			} else {
				h := sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{Store: progressFatalStore{&f.failures, act}, Failer: f.sched})
				f.codex = sdkbridge.NewCodex(h, testEgressPool(rt), f.codexTable, sdkbridge.RotationDeps{})
			}
			q, flow := wireObserverHarness(t, f.Proxy)
			var attached bool
			f.pipelineFlowAppend = func(o AttemptOutcome) { attached = scope.write.out != nil; flow.append(o) }
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(ctx))
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.requireReleased(t)
			require.Equal(t, 1, actions)
			require.Len(t, ws.framesSnapshot(), 1)
			require.Equal(t, progressWire(frames...), w.Body.String())
			require.Equal(t, len(frames)-1, w.writes, "no error write after losing the budget")
			require.Zero(t, q.GlobalInflight())
			require.Zero(t, f.sched.RuleEventsSubmitted())
			require.Len(t, flow.snapshot(), 1)
			if mode == "expired read" || mode == "quota cancel" {
				require.Empty(t, us)
				require.Equal(t, ResultFailed, flow.snapshot()[0].Result)
				require.Len(t, f.attempts.snapshot(), 1)
				require.NotNil(t, scope.handoff)
				require.Equal(t, routeBound, scope.handoff.stream.route)
				if quota {
					require.Len(t, es, 1)
					require.Equal(t, 429, es[0].StatusCode)
					requireStreamObservation(t, es[0], 0, 0, new(false)) // only the loop saw cancellation
				} else {
					require.Len(t, es, 2) // fatal audit and exhaustion
					for _, row := range es {
						requireStreamObservation(t, row, 64, 0, new(false))
					}
					require.True(t, flow.snapshot()[0].AccountFatal)
					require.False(t, attached, "an already expired bound refusal must not lend a writer to the loop")
				}
				return
			}
			require.Equal(t, ResultClientCancel, flow.snapshot()[0].Result)
			require.Empty(t, f.attempts.snapshot())
			require.Len(t, es, 1)
			require.Equal(t, domain.ErrAbort, es[0].ErrorType)
			require.Equal(t, 200, es[0].StatusCode)
			if business {
				require.Len(t, us, 1)
				requireStreamObservation(t, es[0], 1|64, len(progressWire(retryDelta)), new(false))
				requireCommitState(t, es[0], CommitResponseStarted)
			} else {
				require.Empty(t, us)
				requireStreamObservation(t, es[0], 1|64, 0, new(false))
				requireCommitState(t, es[0], CommitNotSent)
			}
		})
	}
}

func TestResponsesExitFreeze(t *testing.T) {
	t.Run("clean fallback EOF before slow Close", func(t *testing.T) {
		up, _ := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
		synctest.Test(t, func(t *testing.T) {
			var budget atomic.Pointer[h7BudgetCtx]
			guard := pressureUpgrade(up.Config.Handler)
			closed := 0
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost {
					return guard.RoundTrip(r)
				}
				body := quotaCloseBody{strings.NewReader(preDeliveryPreludeFrames), func() {
					closed++
					budget.Load().trigger()
					synctest.Wait()
				}}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
			}), "ws", 1, true)
			f.streamBudget = replayBudget(&budget)
			w := &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
			require.Equal(t, 1, closed)
			require.Empty(t, w.offsets, "no write left for an idle watcher to expire")
			require.Equal(t, domain.ErrTimeout, f.drain(t, 1, 0).ErrorType)
		})
	})
	for _, stage := range []string{"warn", "flow", "attempt", "capacity", "quota"} {
		t.Run("bound/"+stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := newRetryFixture(t, roundTripperFuncProxy(func(*http.Request) (*http.Response, error) { return nil, io.ErrClosedPipe }), "http", 2, true)
			const format = domain.FormatOpenAIResponses
			c := &frozenResponseCaller{UpstreamCaller: f.callers[format], ret: streamReturn{route: routeBound}, cause: io.ErrUnexpectedEOF}
			f.callers[format] = c
			q, tap := wireObserverHarness(t, f.Proxy)
			active := false
			f.pipelineFlowAppend = func(o AttemptOutcome) {
				tap.append(o)
				active = c.scope.write.out != nil && c.scope.write.cancel != nil
				if stage == "flow" {
					cancel()
				}
			}
			status, et := 0, domain.ErrNetwork
			switch stage {
			case "warn":
				c.cause = cancelOnEgressMessage{io.ErrUnexpectedEOF, cancel}
			case "attempt":
				f.SetAttemptLogs(retryInterrupt{&f.attempts, cancel})
			case "capacity":
				c.ret = streamReturn{route: routeHeartbeat, capacity: true}
			case "quota":
				c.cause = &quotaRefusal{reason: "insufficient_quota"}
				status, et = 429, domain.Err429
			}
			w := f.serve(contResponsesReq(retryRequest).WithContext(ctx))
			require.True(t, active)
			require.Nil(t, c.scope.write.out)
			require.Nil(t, c.scope.write.cancel)
			row := f.drain(t, 1, status)
			requireCommitState(t, row, CommitUpstreamResponded)
			require.Equal(t, et, row.ErrorType)
			require.Nil(t, row.TTFTMS)
			require.Len(t, tap.snapshot(), 1)
			got := tap.snapshot()[0]
			require.Equal(t, ResultFailed, got.Result)
			require.False(t, got.Terminal || got.BusinessFrameSent || got.HardContinuation)
			require.Equal(t, new(int64(7)), got.Timing.TTFTMS)
			require.Equal(t, string(et), f.attempts.snapshot()[0].ErrorType)
			require.Zero(t, q.GlobalInflight())
			if stage == "capacity" || stage == "quota" {
				require.Equal(t, stage != "capacity", got.IsCountedForQuality())
				require.Zero(t, f.sched.RuleEventsSubmitted())
			} else {
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
				require.NotContains(t, w.Body.String(), "event: error", "a late cancellation can only revoke the final write")
			}
		})
	}
	for _, status := range []int{0, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if status == 0 {
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))}, nil
				}
				return reasoningReply(r, status, `{"error":{"message":"busy"}}`), nil
			}), "http", 2, true)
			_, tap := wireObserverHarness(t, f.Proxy)
			wantStatus, wantType := status, "network"
			if status == 0 {
				f.cfg.FailoverAttempts = 1 // no later admission to interrupt
				f.pipelineFlowAppend = func(o AttemptOutcome) { tap.append(o); cancel() }
			} else {
				wantStatus, wantType = 499, "5xx"
				f.SetAttemptLogs(retryInterrupt{&f.attempts, cancel})
			}
			f.serve(contResponsesReq(retryRequest).WithContext(ctx))
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			row := f.drain(t, 1, wantStatus)
			require.Len(t, tap.snapshot(), 1)
			got := tap.snapshot()[0]
			require.Equal(t, ResultFailed, got.Result)
			a := f.attempts.snapshot()[0]
			require.Equal(t, status, a.StatusCode)
			require.Equal(t, wantType, a.Outcome)
			require.Equal(t, wantType, a.ErrorType)
			if status == 503 {
				require.Nil(t, row.AttemptOrdinal)
				require.Zero(t, row.AccountID)
				require.Nil(t, row.Stream)
			} else {
				requireStreamObservation(t, row, 0, 0, new(false)) // cancel after classification
			}
		})
	}
	for _, lane := range []string{"codex", "static"} {
		for _, tc := range []struct {
			name, frames string
			cancel       bool
			status       int
			et           domain.ErrorType
			attempts     int
		}{
			{"payload before budget", preDeliveryOverloadFrame, false, 0, domain.ErrNetwork, 1},
			{"heartbeat refusal before budget", preDeliveryPingFrame + preDeliveryRateLimitFrame, false, 429, domain.Err429, 0},
			{"no refusal before budget", preDeliveryPreludeFrames, false, 0, domain.ErrTimeout, 1},
			{"client ends during close", preDeliveryRateLimitFrame, true, 200, domain.ErrAbort, 0},
		} {
			t.Run(lane+"/"+tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var budget atomic.Pointer[h7BudgetCtx]
				closed := 0
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					body := quotaCloseBody{strings.NewReader(tc.frames), func() {
						closed++
						if tc.cancel {
							cancel()
						} else {
							budget.Load().trigger()
						}
					}}
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
				})
				f := newRetryFixture(t, rt, "http", 2, true)
				if lane == "static" {
					f.staticOnly(t, rt, "http://127.0.0.1:1")
				}
				f.cfg.FailoverAttempts = 1
				if !tc.cancel {
					f.streamBudget = replayBudget(&budget)
				}
				w := f.serve(contResponsesReq(retryRequest).WithContext(ctx))
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				require.Equal(t, 1, closed)
				require.Empty(t, us)
				require.Len(t, es, 1)
				require.Equal(t, tc.et, es[0].ErrorType)
				require.Equal(t, tc.status, es[0].StatusCode)
				require.Len(t, f.attempts.snapshot(), tc.attempts)
				if tc.attempts == 0 {
					require.NotContains(t, w.Body.String(), "event: error")
				}
			})
		}
	}
}

type borrowedErrorWriter struct {
	*httptest.ResponseRecorder
	err error
}

func (w borrowedErrorWriter) Write([]byte) (int, error) { return 0, w.err }

func TestResponsesReadAuthority(t *testing.T) {
	t.Run("unsafe is not a refusal", func(t *testing.T) {
		const ambiguous = `{"type":"error","error":{"code":"insufficient_quota","code":"invalid_prompt","message":"private-marker"}}`
		require.Equal(t, sdkbridge.QuotaRejection{Unsafe: true}, sdkbridge.InspectResponsesFailure([]byte(ambiguous)))
		var budget atomic.Pointer[h7BudgetCtx]
		f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			body := quotaCloseBody{strings.NewReader(sseData("", ambiguous)), budget.Load().trigger}
			return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
		}), "http", 1, true)
		f.streamBudget = replayBudget(&budget)
		w := f.serve(contResponsesReq(retryRequest))
		require.Zero(t, recorderCalls(&f.failures))
		require.NotContains(t, w.Body.String(), "private-marker")
		require.NotContains(t, w.Body.String(), domain.ResponsesQuotaMessage)
		require.Equal(t, domain.ErrTimeout, f.drain(t, 1, 0).ErrorType)
	})
	t.Run("lazy fatal", func(t *testing.T) {
		up, _ := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
		base := newFirstFrameGuardTransport(t, up.URL)
		f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodPost {
				return base.RoundTrip(r)
			}
			return reasoningReply(r, 400, `{"type":"error","status":400,"error":{"type":"deactivated_workspace","code":"invalid_prompt","message":"disabled"}}`), nil
		}), "ws", 1, true)
		body, err := f.streamFailure(t, "ws")
		require.True(t, sdkbridge.IsFatal(err))
		for _, mode := range []string{"real", "same", "wrapped", "missing-request", "redirect"} {
			t.Run(mode, func(t *testing.T) {
				posts := 0
				other := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					if r.Method != http.MethodPost {
						return base.RoundTrip(r)
					}
					posts++
					prior := err
					switch mode {
					case "real":
						return reasoningReply(r, 400, `{"type":"error","status":400,"error":{"type":"deactivated_workspace","code":"invalid_prompt","message":"disabled"}}`), nil
					case "wrapped":
						prior = fmt.Errorf("transport: %w", prior)
					case "missing-request":
						r = nil
					case "redirect":
						r.Response = &http.Response{}
					}
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(iotest.ErrReader(prior))}, nil
				}), "ws", 1, true)
				other.serve(contResponsesReq(retryRequest))
				require.Equal(t, 1, posts)
				other.requireReleased(t)
				if mode == "real" {
					require.Equal(t, 1, recorderCalls(&other.failures))
					require.True(t, sdkbridge.IsWSReadRejection(body, err))
				} else {
					require.Zero(t, recorderCalls(&other.failures))
				}
			})
		}
	})
	for _, tc := range []struct {
		name, frame string
		prior       error
	}{
		{"fatal0", codexWSIneligibleFrame, nil},
		{"fatal403", codexWSIneligible403Frame, nil},
		{"quota", wsErrFrame429, nil},
		{"read marker", strings.Replace(inputStatusReject, "input too long", "private-marker", 1), nil},
		{"old budget", "", gatewayBudgetError{err: context.DeadlineExceeded}},
		{"quota receipt", "", &quotaRefusal{reason: "insufficient_quota", notBefore: time.Now().Add(time.Minute)}},
		{"payload", "", &sserelay.PayloadError{Code: "context_length_exceeded", Message: "private-marker"}},
		{"old retry", "", withRetryAdvice(io.ErrUnexpectedEOF, sdkbridge.RetryAdvice{Unsent: true, NotBefore: time.Now().Add(time.Minute)})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.frame != "" {
				up, _ := newCodexWSScriptUpstream(t, tc.frame)
				original := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), "ws", 1, true)
				body, err := original.streamFailure(t, "ws")
				require.True(t, sdkbridge.IsWSReadRejection(body, err))
				tc.prior = err
				if tc.name == "read marker" {
					tc.prior = sdkbridge.MarkWSReadError(body, err)
					raw, _ := sdkbridge.ResponsesReadPayload(tc.prior)
					require.Contains(t, string(raw), "private-marker")
					t.Run("previous heartbeat", func(t *testing.T) {
						posts := 0
						f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
							posts++
							if posts == 1 {
								return reasoningReply(r, 200, preDeliveryPingFrame+preDeliveryOverloadFrame), nil
							}
							reader := iotest.ErrReader(fmt.Errorf("prior: %w", tc.prior))
							return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(reader)}, nil
						}), "http", 2, true)
						w := f.serve(contResponsesReq(retryRequest))
						require.Equal(t, 2, posts)
						require.Contains(t, w.Body.String(), "event: response.failed")
						require.NotContains(t, w.Body.String(), "private-marker")
						f.drain(t, 2, 400)
					})
				}
			}
			for _, path := range []string{"reader", "wrapped", "writer", "static"} {
				t.Run(path, func(t *testing.T) {
					reader := iotest.ErrReader(tc.prior)
					w := httptest.NewRecorder()
					var writer http.ResponseWriter = w
					switch path {
					case "wrapped":
						reader = iotest.ErrReader(fmt.Errorf("prior: %w", tc.prior))
					case "writer":
						writer = borrowedErrorWriter{w, tc.prior}
						reader = strings.NewReader(sseData("", retryDelta))
					}
					if tc.name == "read marker" && path != "writer" {
						reader = io.MultiReader(strings.NewReader(preDeliveryPingFrame), reader)
					}
					rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
						return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(reader)}, nil
					})
					f := newRetryFixture(t, rt, "http", 2, true)
					if path == "static" {
						f.staticOnly(t, rt, "http://127.0.0.1:1")
					}
					f.cfg.FailoverAttempts = 1
					_, tap := wireObserverHarness(t, f.Proxy)
					AIRouter(f.Proxy).ServeHTTP(writer, contResponsesReq(retryRequest))
					us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
					f.requireReleased(t)
					require.Zero(t, recorderCalls(&f.failures))
					require.Empty(t, us)
					require.Len(t, es, 1)
					require.NotContains(t, w.Body.String(), "private-marker")
					require.NotContains(t, w.Body.String(), domain.ResponsesQuotaMessage)
					require.NotContains(t, w.Body.String(), "subscription_sharing_user_not_eligible")
					if path == "writer" {
						require.Empty(t, f.attempts.snapshot())
						require.Equal(t, domain.ErrAbort, es[0].ErrorType)
					} else if tc.name == "read marker" {
						require.Empty(t, f.attempts.snapshot())
						require.Contains(t, w.Body.String(), "event: response.failed")
					} else {
						if tc.name == "old budget" {
							require.Equal(t, domain.ErrNetwork, es[0].ErrorType)
						}
						require.Len(t, f.attempts.snapshot(), 1)
						require.Len(t, tap.snapshot(), 1)
						require.False(t, tap.snapshot()[0].AccountFatal)
						if tc.name == "payload" || tc.name == "quota receipt" || tc.name == "old retry" {
							require.Zero(t, f.attempts.snapshot()[0].StatusCode)
						}
					}
				})
			}
		})
	}
}
