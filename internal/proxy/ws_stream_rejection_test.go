// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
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
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/latch"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/storeerr"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// Hold the create until the pump retires the socket. Relay checks Done
// before reading, but consults Err when normalizing the consumed read error.
type finalReadGate struct {
	context.Context
	armed, fired atomic.Bool
	act          context.CancelFunc
}

func (g *finalReadGate) Err() error {
	if g.armed.Load() && g.fired.CompareAndSwap(false, true) && g.act != nil {
		g.act()
	}
	return g.Context.Err()
}

func (g *finalReadGate) budget(ctx context.Context) (context.Context, context.CancelFunc) {
	b := newH7BudgetCtx(ctx)
	g.Context, g.act = b, b.trigger
	return g, b.trigger
}

func TestWSFinalReadAction(t *testing.T) {
	for _, tc := range []struct {
		name, frame  string
		fatal, quota int
	}{
		{"fatal", codexWSIneligibleFrame, 1, 0},
		{"quota", wsErrFrame429, 0, 1},
		{"ordinary", wsRoundLimit, 0, 0},
	} {
		for _, mode := range []string{"live", "budget", "parent", "unread"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
					if err := c.Write(t.Context(), websocket.MessageText, []byte(tc.frame)); err != nil {
						t.Error(err)
					}
				}}
				up := newCodexWSServer(t, ws)
				base := gateReplayWrite(newFirstFrameGuardTransport(t, up.URL), true, nil)
				r := contResponsesReq(retryRequest)
				parent, cancel := context.WithCancel(r.Context())
				defer cancel()
				var gate finalReadGate
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					require.Equal(t, http.MethodGet, r.Method)
					res, err := base.RoundTrip(r)
					if err == nil {
						res.Body.(*replayWriteBarrier).afterClose = func() error {
							gate.armed.Store(true)
							if mode == "unread" {
								cancel() // same queued frame, before the reader can take it
							}
							return nil
						}
					}
					return res, err
				})
				f, hr, _ := newQuotaProxyTransport(t, rt, "ws", codexPATExt(10, "fixture"))
				f.codex = sdkbridge.NewCodex(sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{Store: &f.failures, Failer: f.sched}), testEgressPool(rt), nil, sdkbridge.RotationDeps{})
				q, flow := wireObserverHarness(t, f.Proxy)
				var evals atomic.Int32
				hr.client.AddHook(&filesAfterEval{after: func() error { evals.Add(1); return nil }})
				f.streamBudget = func(ctx context.Context) (context.Context, context.CancelFunc) {
					if mode == "budget" {
						return gate.budget(ctx)
					}
					b, stop := context.WithTimeoutCause(ctx, 15*time.Second, errGatewayUpstreamTimeout)
					gate.Context = b
					if mode == "parent" {
						gate.act = cancel
					}
					return &gate, stop
				}
				w := f.serve(r.WithContext(parent))
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				require.True(t, gate.armed.Load())
				require.True(t, gate.fired.Load())
				require.Equal(t, 1, ws.upgradesN())
				require.Len(t, ws.prewarmsSnapshot(), 1)
				require.Len(t, ws.framesSnapshot(), 1)
				require.Empty(t, us)
				require.Zero(t, q.GlobalInflight())
				require.Zero(t, f.observationRejected.Load())
				obs := flow.snapshot()
				require.Len(t, obs, 1)
				wantFatal, wantQuota := tc.fatal, tc.quota
				if mode == "unread" {
					wantFatal, wantQuota = 0, 0
				}
				if mode == "parent" || mode == "unread" {
					require.ErrorIs(t, parent.Err(), context.Canceled)
					require.Equal(t, ResultClientCancel, obs[0].Result)
					require.Empty(t, f.attempts.snapshot())
					require.Len(t, es, 1)
					require.Equal(t, 200, es[0].StatusCode)
					require.Equal(t, domain.ErrAbort, es[0].ErrorType)
					requireCommitState(t, es[0], CommitNotSent)
					require.Empty(t, w.Body.String())
					require.Zero(t, snapshotQualityAttempts(q))
				} else {
					require.NoError(t, parent.Err())
					if mode == "budget" {
						require.ErrorIs(t, context.Cause(&gate), errGatewayUpstreamTimeout)
					}
					require.Len(t, f.attempts.snapshot(), 1)
					require.Len(t, es, 1+tc.fatal)
					if tc.fatal == 1 {
						require.Equal(t, 502, w.Code)
						require.True(t, obs[0].AccountFatal)
						require.Equal(t, domain.ErrNetwork, es[0].ErrorType)
					} else {
						require.Equal(t, 429, w.Code)
						require.Equal(t, domain.Err429, es[0].ErrorType)
					}
				}
				if tc.name == "ordinary" && parent.Err() == nil {
					require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
				} else {
					require.Zero(t, f.sched.RuleEventsSubmitted())
				}
				require.Equal(t, wantFatal, recorderCalls(&f.failures))
				require.EqualValues(t, wantQuota, evals.Load())
				if wantQuota == 1 {
					hr.requireQuota(t, 10, 7)
				} else {
					require.Empty(t, hr.statesFor(t, 10))
				}
			})
		}
	}

	// Unlike expiry during accounting, the gateway budget here unblocks
	// a real heartbeat write. Preserve timeout and its zero-business policy.
	t.Run("budget_unblocks_heartbeat", func(t *testing.T) {
		server, peer := net.Pipe()
		defer server.Close()
		defer peer.Close()
		w := &pressureHeartbeatWriter{&filesBlockedWriter{ResponseRecorder: httptest.NewRecorder(), filesDeadlineConn: &filesDeadlineConn{Conn: server}}, make(chan struct{}), true}
		var gate finalReadGate
		ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
			select {
			case <-w.started:
			case <-time.After(3 * time.Second):
				t.Error("heartbeat missing")
				return
			}
			gate.armed.Store(true)
			if err := c.Write(t.Context(), websocket.MessageText, []byte(wsErrFrame429)); err != nil {
				t.Error(err)
			}
		}}
		up := newCodexWSServer(t, ws)
		f, hr, _ := newQuotaProxy(t, up.URL, "ws", codexPATExt(10, "fixture"))
		f.cfg.StreamKeepaliveInterval = 100 * time.Millisecond
		f.streamBudget = gate.budget
		var evals atomic.Int32
		hr.client.AddHook(&filesAfterEval{after: func() error { evals.Add(1); return nil }})
		watchdog := time.AfterFunc(6*time.Second, func() { _ = peer.Close() })
		AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
		require.True(t, watchdog.Stop())
		require.True(t, gate.fired.Load())
		require.ErrorIs(t, w.err, os.ErrDeadlineExceeded)
		require.Len(t, ws.framesSnapshot(), 1)
		require.Equal(t, domain.ErrTimeout, f.drain(t, 0, 0).ErrorType)
		require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
		require.EqualValues(t, 1, evals.Load())
		hr.requireQuota(t, 10, 7)
	})
}

// For HTTP, the complete SSE event, not a direct WS read, proved exhaustion.
// Hold only its terminating blank line until the heartbeat owns the writer.
func TestWSFinalHTTPQuotaHeartbeat(t *testing.T) {
	server, peer := net.Pipe()
	defer server.Close()
	defer peer.Close()
	w := &pressureHeartbeatWriter{&filesBlockedWriter{ResponseRecorder: httptest.NewRecorder(), filesDeadlineConn: &filesDeadlineConn{Conn: server}}, make(chan struct{}), true}
	line, send := io.Pipe()
	defer line.Close()
	defer send.Close()
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		body := io.MultiReader(strings.NewReader("data: "+quotaFailedFrame+"\n"), line)
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(body)}, nil
	})
	f, hr, _ := newQuotaProxyTransport(t, rt, "http", codexPATExt(10, "fixture"))
	var budget atomic.Pointer[h7BudgetCtx]
	f.streamBudget = replayBudget(&budget)
	f.cfg.StreamKeepaliveInterval = 100 * time.Millisecond
	var evals atomic.Int32
	hr.client.AddHook(&filesAfterEval{after: func() error { evals.Add(1); return nil }})
	watchdog := time.AfterFunc(6*time.Second, func() { _ = peer.Close(); _ = line.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
	}()
	waitAdmissionWSDone(t, w.started)
	_, err := io.WriteString(send, "\n") // the relay took the complete event before cancellation
	require.NoError(t, err)
	budget.Load().trigger()
	waitAdmissionWSDone(t, done)
	require.True(t, watchdog.Stop())
	require.ErrorIs(t, context.Cause(budget.Load()), errGatewayUpstreamTimeout)
	require.ErrorIs(t, w.err, os.ErrDeadlineExceeded)
	writes := evals.Load() // health readback below performs its own Lua calls
	require.EqualValues(t, 1, writes)
	hr.requireQuota(t, 10, 7)
	us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	f.requireReleased(t)
	require.Empty(t, us)
	require.Empty(t, f.attempts.snapshot())
	require.Len(t, es, 1)
	requireCommitState(t, es[0], CommitUpstreamResponded)
	t.Logf("gateway unblocked heartbeat: quota writes=%d status=%d type=%s rules=%d", writes, es[0].StatusCode, es[0].ErrorType, f.sched.RuleEventsSubmitted())
	require.Equal(t, domain.Err429, es[0].ErrorType)
	require.Equal(t, 429, es[0].StatusCode)
	require.Equal(t, domain.ResponsesQuotaMessage, *es[0].ErrorMessage)
	require.Zero(t, f.sched.RuleEventsSubmitted())
}

// Only storage is a double: HandleFailure has to use the original K/E,
// with a read fence on K and a conditional write on E.
type finalFailureStore struct {
	*fakeFailureStore
	account       *domain.Account
	reads, writes int
}

func (s *finalFailureStore) GetAccount(_ context.Context, id int64) (*domain.Account, error) {
	s.reads++
	if id != s.account.ID {
		return nil, fmt.Errorf("unexpected account %d", id)
	}
	return s.account, nil
}

func (s *finalFailureStore) FailAccountCAS(_ context.Context, id, k, e int64, _ string, _ time.Time, _ string) error {
	s.writes++
	if id != s.account.ID || k != s.account.IdentityRevision || e != s.account.FailureEpoch {
		return storeerr.ErrStaleIdentityRevision
	}
	return nil
}

func TestWSFinalFatalGeneration(t *testing.T) {
	for _, tc := range []struct {
		name, frame string
		status      int
		wantType    domain.ErrorType
	}{
		{"statusless", codexWSIneligibleFrame, 0, domain.ErrNetwork},
		{"403", codexWSIneligible403Frame, 403, domain.Err4xx},
	} {
		for _, generation := range []string{"current", "old_K", "old_E"} {
			for _, phase := range []string{"empty", "delta"} {
				for _, timing := range []string{"live", "expire"} {
					t.Run(tc.name+"/"+generation+"/"+phase+"/"+timing, func(t *testing.T) {
						testFinalGeneration(t, tc.frame, generation, phase, timing, tc.status, tc.wantType)
					})
				}
			}
		}
	}
}

func testFinalGeneration(t *testing.T, frame, generation, phase, timing string, status int, wantType domain.ErrorType) {
	frames := []string{frame}
	if phase == "delta" {
		frames = append([]string{retryDelta}, frames...)
	}
	up, ws := newCodexWSScriptUpstream(t, frames...)
	rt := newFirstFrameGuardTransport(t, up.URL)
	f := newRetryFixture(t, rt, "ws", 1, true)
	q, flow := wireObserverHarness(t, f.Proxy)
	var budget atomic.Pointer[h7BudgetCtx]
	f.streamBudget = replayBudget(&budget)
	store := &finalFailureStore{fakeFailureStore: &f.failures, account: f.accounts[0]}
	deps := sdkbridge.FailureDeps{Store: store, Failer: f.sched, Latch: latch.NewLatchStore(), Invalidator: f.sched}
	var verdict error
	f.codex = sdkbridge.NewCodex(func(e sdkbridge.CredentialFailure) {
		require.EqualValues(t, 1, e.SourceRevision)
		require.EqualValues(t, 1, e.SourceFailureEpoch)
		require.NoError(t, budget.Load().Err())
		if generation != "current" {
			next := *f.accounts[0]
			next.LifecycleRevision++
			if generation == "old_K" {
				next.IdentityRevision++
				next.Ext = codexWSExt(next.ID, "next-synthetic", "new-fixture")
			} else {
				next.FailureEpoch++
			}
			f.accounts[0], store.account = &next, &next
			f.reload(t)
		}
		if timing == "expire" {
			budget.Load().trigger()
			require.ErrorIs(t, context.Cause(budget.Load()), errGatewayUpstreamTimeout)
		}
		verdict = sdkbridge.HandleFailure(t.Context(), deps, e)
	}, testEgressPool(rt), f.codexTable, sdkbridge.RotationDeps{})
	w := f.serve(contResponsesReq(retryRequest))
	us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	f.requireReleased(t)
	f.sched.FlushRules()
	require.Len(t, ws.framesSnapshot(), 1)
	require.Equal(t, 1, store.reads)
	require.Zero(t, recorderCalls(&f.failures))
	ri, ok := f.sched.Runtime(1)
	require.True(t, ok)
	if generation == "current" {
		require.NoError(t, verdict)
		require.Equal(t, 1, store.writes)
		require.Equal(t, domain.StatusDisabled, ri.Status)
	} else {
		require.ErrorIs(t, verdict, sdkbridge.ErrStaleFailureRevision)
		require.NotEqual(t, domain.StatusDisabled, ri.Status)
		a, ok := f.sched.ProbeAccount(1)
		require.True(t, ok)
		if generation == "old_K" {
			require.EqualValues(t, 2, a.IdentityRevision)
			require.EqualValues(t, 1, a.FailureEpoch)
			require.Zero(t, store.writes)
		} else {
			require.EqualValues(t, 1, a.IdentityRevision)
			require.EqualValues(t, 2, a.FailureEpoch)
			require.Equal(t, 1, store.writes)
		}
	}
	obs := flow.snapshot()
	require.Len(t, obs, 1)
	require.True(t, obs[0].IsFailed())
	require.EqualValues(t, 1, snapshotQualityAttempts(q))
	require.Zero(t, q.GlobalInflight())
	require.Zero(t, f.observationRejected.Load())
	require.NotContains(t, w.Body.String(), "subscription_sharing_user_not_eligible")
	attempts := f.attempts.snapshot()
	if phase == "delta" {
		require.Contains(t, w.Body.String(), retryDelta)
		require.Empty(t, attempts)
		require.Len(t, us, 1)
		require.Len(t, es, 1)
		require.Equal(t, us[0].RequestID, es[0].RequestID)
		requireCommitState(t, es[0], CommitSentAmbiguous)
		requireCommitState(t, us[0], CommitSentAmbiguous)
		require.Equal(t, timing == "live", strings.Contains(w.Body.String(), "event: error"))
	} else {
		require.Empty(t, us)
		require.Len(t, es, 2)
		require.Len(t, attempts, 1)
		require.True(t, obs[0].AccountFatal)
		require.Equal(t, status, attempts[0].StatusCode)
		require.Equal(t, string(wantType), attempts[0].ErrorType)
		commit := CommitNotSent
		if status == 403 {
			commit = CommitUpstreamResponded
		}
		for _, row := range es {
			require.Equal(t, attempts[0].RequestID, row.RequestID)
			requireCommitState(t, row, commit)
		}
	}
	for _, row := range es {
		require.Equal(t, wantType, row.ErrorType)
		require.Equal(t, status, row.StatusCode)
	}
	require.Zero(t, f.sched.RuleEventsSubmitted())
	require.Zero(t, f.health.throttleCount())
}

func TestWSFinalHandoffMerge(t *testing.T) {
	t.Run("empty_or_borrowed", func(t *testing.T) {
		d := &dispatchScope{}
		delivery := responseDelivery{scope: d}
		delivery.handoff(streamReturn{}, false, wsPressure{}, AttemptUsage{}, nil)
		require.Nil(t, d.handoff)
		prior := withRetryAdvice(context.Canceled, sdkbridge.RetryAdvice{Forbidden: true})
		err := delivery.externalReadCause(responseExitFacts{err: prior})
		_, advice := unwrapRecoveryEvidence(err)
		require.Zero(t, advice)
		require.Zero(t, currentCorrection(err))
		require.Nil(t, d.handoff)
		require.Equal(t, routeLocal, routeResponsesExit(responseExitFacts{
			state: sserelay.OutputState{Delivery: sserelay.DeliveryEnvelope}, err: prior, recognized: true,
		})) // no owner
	})
	for _, tc := range []struct{ name, frame string }{
		{"fatal", codexWSIneligibleFrame}, {"quota", wsErrFrame429}, {"ordinary", wsRoundLimit}, {"input", rejectionErr},
		{"statusless_quota", codexWSQuotaNoStatusFrame},
		{"unsafe", `{"type":"error","error":{"code":"usage_limit_reached","message":"private-marker"}`},
		{"borrowed", wsRoundLimit}, {"borrowed_raw", wsRoundLimit},
	} {
		t.Run("no_quality/"+tc.name, func(t *testing.T) {
			up, _ := newCodexWSScriptUpstream(t, tc.frame)
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), "ws", 1, true)
			borrowed := tc.name == "borrowed" || tc.name == "borrowed_raw"
			if borrowed {
				original, prior := f.streamFailure(t, "ws")
				require.True(t, sdkbridge.IsWSReadRejection(original, prior))
				if tc.name == "borrowed" {
					prior = withRetryAdvice(prior, sdkbridge.RetryAdvice{Forbidden: true})
				}
				f = newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(iotest.ErrReader(prior))}, nil
				}), "http", 1, true)
			}
			require.Nil(t, f.qualityRecorder)
			sel, attempt := f.hold(t, domain.FormatOpenAIResponses)
			cred := sel.Handle.Credential()
			r := contResponsesReq(retryRequest)
			ctx, d := f.beginDispatch(r.Context(), sel, attempt, nil, domain.EgressPin{})
			require.NotNil(t, d)
			defer d.abandon()
			defer d.write.release()
			code, body, handled, err := f.streamCodexResponsesCore(ctx, httptest.NewRecorder(), r, "handoff", 10, time.Now(), sel,
				"gpt-4o", &cred, []byte(retryRequest), codexDirectStreamPlan(), responseDelivery{scope: d})
			require.Error(t, err)
			require.False(t, handled)
			require.NotNil(t, d.handoff)
			require.Equal(t, routeUncommitted, d.handoff.stream.route)
			require.Equal(t, !borrowed && tc.name != "unsafe", d.handoff.recognized)
			require.False(t, d.handoff.writeExpired)
			require.Zero(t, d.handoff.pressure)
			require.Zero(t, d.handoff.stream.correction)
			if borrowed {
				require.Zero(t, currentCorrection(err))
				_, advice := unwrapRecoveryEvidence(err)
				require.Zero(t, advice)
				require.Zero(t, d.handoff.stream.evidence)
			}
			if tc.name == "unsafe" {
				require.Zero(t, code)
				require.Empty(t, body)
				require.NotContains(t, err.Error(), "private-marker")
				require.False(t, d.handoff.stream.evidence.unsent)
				require.Zero(t, d.handoff.stream.evidence.notBefore)
			}
		})
	}
	for _, order := range []string{"deadline_first", "heartbeat_first"} {
		t.Run(order, func(t *testing.T) {
			d := &dispatchScope{}
			delivery := responseDelivery{scope: d}
			ctx, cancel := context.WithCancel(context.WithValue(t.Context(), ctxKeyDispatch{}, d))
			defer cancel()
			w := &pressureDeadlineWriter{ResponseRecorder: httptest.NewRecorder(), first: make(chan struct{})}
			out := sserelay.NewOutput(w, 0, sserelay.OutputOptions{Ctx: ctx, WriteTimeout: managedWSWriteTimeout})
			require.NoError(t, out.Heartbeat())
			write := dispatchWrite{out: out}
			defer write.release()
			facts := responseExitFacts{state: out.State(), hasOwner: true, recognized: true, err: context.DeadlineExceeded}
			receipt := facts.receipt(routeResponsesExit(facts))
			require.Equal(t, routeHeartbeat, receipt.route)
			pressure := wsPressure{"frames_timeout", time.Second}
			if order == "heartbeat_first" {
				delivery.handoff(receipt, facts.recognized, wsPressure{}, AttemptUsage{}, nil)
			}
			first := d.handoff
			cancel()
			waitAdmissionWSDone(t, w.first)
			write.releaseLocal(ctx)
			require.NotNil(t, d.handoff)
			if order == "deadline_first" {
				first = d.handoff
				pressure.carry(ctx)
				delivery.handoff(receipt, facts.recognized, wsPressure{}, AttemptUsage{}, nil)
			} else {
				pressure.carry(ctx)
			}
			require.True(t, d.handoff.writeExpired)
			require.Equal(t, routeHeartbeat, d.handoff.stream.route)
			require.True(t, d.handoff.recognized)
			require.Equal(t, pressure, d.handoff.pressure)
			require.Same(t, first, d.handoff)
		})
	}
}
