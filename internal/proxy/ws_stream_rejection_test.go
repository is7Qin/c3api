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
		rt, run := finalBlockedHeartbeat(t, wsErrFrame429)
		f, hr, _ := newQuotaProxyTransport(t, rt, "ws", codexPATExt(10, "fixture"))
		var evals atomic.Int32
		hr.client.AddHook(&filesAfterEval{after: func() error { evals.Add(1); return nil }})
		run(f)
		require.EqualValues(t, 1, evals.Load())
		hr.requireQuota(t, 10, 7)
		require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
	})
	t.Run("ordinary_interrupted", func(t *testing.T) {
		rt, run := finalBlockedHeartbeat(t, wsRoundLimit)
		f := newRetryFixture(t, rt, "ws", 2, true)
		run(f)
		require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
	})
}

func finalBlockedHeartbeat(t *testing.T, frame string) (http.RoundTripper, func(*retryFixture)) {
	t.Helper()
	server, peer := net.Pipe()
	t.Cleanup(func() { server.Close(); peer.Close() })
	w := &pressureHeartbeatWriter{&filesBlockedWriter{ResponseRecorder: httptest.NewRecorder(), filesDeadlineConn: &filesDeadlineConn{Conn: server}}, make(chan struct{}), true}
	var gate finalReadGate
	ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
		select {
		case <-w.started:
		case <-time.After(3 * time.Second):
			t.Error("heartbeat missing")
			return
		}
		// Consume just the first byte so the pipe write is definitely in flight.
		var first [1]byte
		if _, err := io.ReadFull(peer, first[:]); err != nil || first[0] != ':' {
			t.Errorf("heartbeat prefix %q: %v", first, err)
			return
		}
		gate.armed.Store(true)
		if err := c.Write(t.Context(), websocket.MessageText, []byte(frame)); err != nil {
			t.Error(err)
		}
	}}
	up := newCodexWSServer(t, ws)
	return newFirstFrameGuardTransport(t, up.URL), func(f *retryFixture) {
		q, flow := wireObserverHarness(t, f.Proxy)
		f.cfg.StreamKeepaliveInterval = 100 * time.Millisecond
		f.streamBudget = gate.budget
		watchdog := time.AfterFunc(6*time.Second, func() { _ = peer.Close() })
		AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
		require.True(t, watchdog.Stop())
		require.True(t, gate.fired.Load())
		require.ErrorIs(t, context.Cause(&gate), errGatewayUpstreamTimeout)
		require.ErrorIs(t, w.err, os.ErrDeadlineExceeded)
		require.False(t, w.deadline.IsZero())
		require.Equal(t, 1, ws.upgradesN())
		require.Len(t, ws.prewarmsSnapshot(), 1)
		require.Len(t, ws.framesSnapshot(), 1)
		row := f.drain(t, 0, 0)
		require.Equal(t, domain.ErrTimeout, row.ErrorType)
		requireCommitState(t, row, CommitUpstreamResponded)
		obs := flow.snapshot()
		require.Len(t, obs, 1)
		require.Equal(t, ResultFailed, obs[0].Result)
		require.Zero(t, q.GlobalInflight())
		require.Zero(t, f.observationRejected.Load())
		if len(f.accounts) > 1 {
			ri, ok := f.sched.Runtime(f.accounts[1].ID)
			require.True(t, ok)
			require.Nil(t, ri.LastUsedAt)
		}
	}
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

// A real write timeout is still logged, but ordinary rules must not target
// the new K/E when the original credential verdict is fenced out.
func TestWSFinalFatalInterrupted(t *testing.T) {
	for _, generation := range []string{"current", "old_K", "old_E"} {
		t.Run(generation, func(t *testing.T) {
			rt, run := finalBlockedHeartbeat(t, codexWSIneligibleFrame)
			f := newRetryFixture(t, rt, "ws", 2, true)
			check := finalGeneration(t, f, rt, generation, nil)
			run(f)
			check()
			t.Logf("status=0 timeout; original verdict checked, rules=%d", f.sched.RuleEventsSubmitted())
			require.Zero(t, f.sched.RuleEventsSubmitted())
			require.Zero(t, f.health.throttleCount())
		})
	}
}

func finalGeneration(t *testing.T, f *retryFixture, rt http.RoundTripper, generation string, action func()) func() {
	t.Helper()
	store := &finalFailureStore{fakeFailureStore: &f.failures, account: f.accounts[0]}
	deps := sdkbridge.FailureDeps{Store: store, Failer: f.sched, Latch: latch.NewLatchStore(), Invalidator: f.sched}
	var verdict error
	var calls int
	f.codex = sdkbridge.NewCodex(func(e sdkbridge.CredentialFailure) {
		calls++
		require.EqualValues(t, 1, e.SourceRevision)
		require.EqualValues(t, 1, e.SourceFailureEpoch)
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
		if action != nil {
			action()
		}
		verdict = sdkbridge.HandleFailure(t.Context(), deps, e)
	}, testEgressPool(rt), f.codexTable, sdkbridge.RotationDeps{})
	return func() {
		f.sched.FlushRules()
		require.Equal(t, 1, calls)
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
	check := finalGeneration(t, f, rt, generation, func() {
		require.NoError(t, budget.Load().Err())
		if timing == "expire" {
			budget.Load().trigger()
			require.ErrorIs(t, context.Cause(budget.Load()), errGatewayUpstreamTimeout)
		}
	})
	w := f.serve(contResponsesReq(retryRequest))
	us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	f.requireReleased(t)
	check()
	require.Len(t, ws.framesSnapshot(), 1)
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

// Take a real BPS verdict through the bridge. It belongs to this attempt only.
func finalBPSFatal(t *testing.T) error {
	t.Helper()
	const frame = `{"type":"error","error":{"code":"token_invalidated","message":"bps-private-marker"}}`
	f, _, _ := terminalFixture(t, "bps", strings.NewReader(sseData("error", frame)))
	sel, attempt := f.hold(t, domain.FormatOpenAIResponses)
	defer sel.Handle.Release()
	prep, err := f.bps.Prepare(t.Context(), sdkbridge.BPSRequestSource{
		Credential: sel.Handle.Credential(), Format: domain.FormatOpenAIResponses, Egress: sel.Egress,
	})
	require.NoError(t, err)
	_, err = prep.Responses(t.Context(), []byte(retryRequest))
	require.NoError(t, prep.Close())
	require.True(t, sdkbridge.IsBPSAccountFatal(err))
	require.False(t, sdkbridge.IsFatal(err))
	require.Contains(t, string(upstreamBody(err)), "bps-private-marker")
	require.Equal(t, 401, statusOf(err))
	require.True(t, retryOutcomeForAttempt(attempt, 401, err, false).AccountFatal)
	return err
}

// A POST 200 reader can return a genuine verdict from a different exchange.
// The visible status survives, but neither the account action nor replay does.
func TestWSFinalExternalFatal(t *testing.T) {
	up, _ := newCodexWSScriptUpstream(t, codexWSIneligible403Frame)
	original := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), "ws", 1, true)
	body, prior := original.streamFailure(t, "ws")
	require.True(t, sdkbridge.IsWSReadRejection(body, prior))
	require.True(t, sdkbridge.IsFatal(prior))
	wrapped := fmt.Errorf("private-marker: %w", prior)
	bps := finalBPSFatal(t)

	// An earlier 426 → POST 200 isolated the bare fatal. Its read error is
	// now the external reader's own wrapper, not this attempt's to strip.
	server, exchange := newCodexWSUpstream(t, []int{426}, 0)
	oldWire := newProxyOfficialRewriteTransportWithAssert(t, server.URL)
	calls := 0
	old := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost {
			return oldWire.RoundTrip(r)
		}
		defer r.Body.Close()
		calls++
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(iotest.ErrReader(prior))}, nil
	}), "ws", 1, true)
	opened, foreign := old.streamFailure(t, "ws")
	require.NotNil(t, opened)
	require.Equal(t, 1, calls)
	require.Equal(t, 1, exchange.upgradesN())
	require.Empty(t, exchange.framesSnapshot())
	require.ErrorIs(t, foreign, prior)
	require.False(t, sdkbridge.IsWSReadRejection(opened, foreign))
	t.Logf("SOURCE %T visible=%d bare=%d body=%T", foreign, statusOf(foreign), statusOf(prior), opened)
	require.Equal(t, 403, statusOf(prior))
	require.Zero(t, statusOf(foreign))

	for _, route := range []struct {
		name              string
		leg               domain.CodexResponsesTransport
		upgrades, creates int
	}{
		{"http", "http", 0, 0}, {"ws", "ws", 1, 1}, {"immediate_426", "ws", 1, 0},
	} {
		for _, tc := range []struct {
			name, prefix  string
			readErr       error
			status, rules int
			et            domain.ErrorType
		}{
			{"bare", "", prior, 403, 0, domain.Err4xx},
			{"wrapped", "", wrapped, 0, 1, domain.ErrNetwork},
			{"previous_fallback", "", foreign, 0, 1, domain.ErrNetwork},
			{"nested_previous_fallback", "", fmt.Errorf("private-marker: %w", foreign), 0, 1, domain.ErrNetwork},
			{"heartbeat", preDeliveryPingFrame, wrapped, 0, 1, domain.ErrNetwork},
			{"bps", "", bps, 401, 0, domain.Err4xx},
			{"bps_wrapped", "", fmt.Errorf("private-marker: %w", bps), 401, 0, domain.Err4xx},
		} {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				var up *httptest.Server
				var ws *codexWSUpstream
				if route.name == "immediate_426" {
					up, ws = newCodexWSUpstream(t, []int{426}, 0)
				} else {
					up, ws = newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
				}
				base := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
				posts := 0
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					if r.Method != http.MethodPost {
						return base.RoundTrip(r)
					}
					defer r.Body.Close()
					posts++
					src := io.MultiReader(strings.NewReader(tc.prefix), iotest.ErrReader(tc.readErr))
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(src)}, nil
				})
				tpl, other := preDeliveryCodexAccount(11)
				tpl.CodexResponsesTransport = route.leg
				f, hr, _ := quotaReplica(t, newHealthReadback(t), rt, route.leg, codexPATExt(10, "fixture"), []*domain.Account{other})
				pinWSRoute(f.Proxy, 10, 11)
				f.codex = sdkbridge.NewCodex(sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{Store: &f.failures, Failer: f.sched}), testEgressPool(rt), nil, sdkbridge.RotationDeps{})
				probe := &handoffAttempt{upstreamAttempt: f.chatAttempt, firstID: 10}
				f.chatAttempt = probe
				q, flow := wireObserverHarness(t, f.Proxy)
				w := &reviewReceiptWriter{ResponseRecorder: httptest.NewRecorder()}
				AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
				obs := flow.snapshot()
				require.NotEmpty(t, obs)
				t.Logf("POST=%d status=%d rules=%d callbacks=%d attempts=%d", posts, obs[0].HTTPStatus, f.sched.RuleEventsSubmitted(), recorderCalls(&f.failures), len(obs))
				require.Equal(t, 1, posts)
				require.Zero(t, recorderCalls(&f.failures))
				require.Len(t, obs, 1)
				require.False(t, obs[0].AccountFatal)
				require.False(t, obs[0].RevisedInput)
				require.EqualValues(t, tc.status, obs[0].HTTPStatus)
				require.Equal(t, ResultFailed, obs[0].Result)
				require.Zero(t, q.GlobalInflight())
				require.Equal(t, route.upgrades, ws.upgradesN())
				require.Len(t, ws.framesSnapshot(), route.creates)
				require.EqualValues(t, tc.rules, f.sched.RuleEventsSubmitted())
				require.Empty(t, hr.statesFor(t, 10))
				heartbeat := tc.prefix != ""
				wantRoute := routeUncommitted
				if heartbeat {
					wantRoute = routeHeartbeat
				}
				require.Equal(t, dispatchHandoff{
					stream:      streamReturn{route: wantRoute, evidence: recoveryEvidence{veto: true}},
					observation: &domain.StreamObservation{BytesKnown: true, SourceTerminal: domain.StreamTerminalUnseen},
				}, probe.handoff)
				row := f.drain(t, 1, tc.status)
				requireStreamObservation(t, row, 0, 0, new(false))
				attempt := f.attempts.snapshot()[0]
				require.Equal(t, tc.status, attempt.StatusCode)
				require.Equal(t, string(tc.et), attempt.ErrorType)
				require.Equal(t, tc.et, row.ErrorType)
				require.Equal(t, new("upstream rejected request"), row.ErrorMessage)
				require.Equal(t, row.ErrorMessage, attempt.ErrorMessage)
				require.Empty(t, w.Header().Values("Retry-After"))
				wire := w.Body.String()
				require.NotContains(t, wire, "private-marker")
				require.NotContains(t, wire, "subscription_sharing_user_not_eligible")
				if heartbeat {
					require.Equal(t, 200, w.Code)
					require.Equal(t, 2, w.flushes)
					require.True(t, strings.HasPrefix(wire, ": keepalive\nevent: error\n"))
					require.Equal(t, []string{"", "response.failed"}, sseTopLevelTypes(wire)) // first event has only error.type
					require.Equal(t, 2, strings.Count(wire, "Upstream request failed"))
					requireCommitState(t, row, CommitUpstreamResponded)
				} else {
					require.Equal(t, 502, w.Code)
					if tc.et == domain.Err4xx {
						require.JSONEq(t, `{"error":{"type":"upstream_error","message":"upstream rejected request"}}`, wire)
					} else {
						require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream request failed"}}`, wire)
					}
				}
			})
		}
	}

	// The external verdict can only veto when it actually survived the
	// read. A genuine substituted gateway timeout keeps ordinary recovery.
	for _, provider := range []string{"static", "converted", "codex", "static_converted"} {
		for _, masked := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/masked=%t", provider, masked), func(t *testing.T) {
				var budget atomic.Pointer[h7BudgetCtx]
				posts := 0
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					posts++
					if posts == 2 {
						return reasoningReply(r, 200, sseData("", t6RespDone)), nil
					}
					resp := reasoningReply(r, 200, "")
					resp.Body = io.NopCloser(terminalTail(func() error {
						if masked {
							budget.Load().trigger()
						}
						return wrapped
					}))
					return resp, nil
				})
				f := newRetryFixture(t, rt, "http", 2, true)
				lane := rejectionLanes(true)[0]
				if provider == "static" || provider == "static_converted" {
					f.staticOnly(t, rt, "http://127.0.0.1:1")
				}
				if provider == "converted" || provider == "static_converted" {
					lane = rejectionLanes(true)[1]
				}
				f.streamBudget = replayBudget(&budget)
				q, flow := wireObserverHarness(t, f.Proxy)
				w := lane.serve(f)
				obs, attempts := flow.snapshot(), f.attempts.snapshot()
				t.Logf("masked=%t POST=%d attempts=%d dispatch=%d", masked, posts, len(attempts), len(obs))
				require.Zero(t, q.GlobalInflight())
				require.Zero(t, recorderCalls(&f.failures))
				require.Len(t, attempts, 1)
				require.Zero(t, attempts[0].StatusCode)
				require.NotContains(t, w.Body.String(), "private-marker")
				require.NotEmpty(t, obs)
				require.False(t, obs[0].AccountFatal || obs[0].RevisedInput)
				if masked {
					require.Equal(t, 2, posts)
					require.Len(t, obs, 2)
					require.Equal(t, ResultSuccess, obs[1].Result)
					require.Equal(t, string(domain.ErrTimeout), attempts[0].ErrorType)
					require.Equal(t, 200, w.Code)
					require.Nil(t, f.drain(t, 1, 200).Stream)
				} else {
					require.Equal(t, 1, posts)
					require.Len(t, obs, 1)
					require.Equal(t, 502, w.Code)
					require.Equal(t, domain.ErrNetwork, f.drain(t, 1, 0).ErrorType)
				}
			})
		}
	}

	// Static conversions own the wire locally. A borrowed verdict must be
	// isolated both before retry classification and after the first flush.
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"bare", prior, 403}, {"bps", bps, 401}, {"bps_wrapped", fmt.Errorf("private-marker: %w", bps), 401},
		{"heartbeat", wrapped, 0}, {"business", bps, 401},
	} {
		t.Run("static_converted/"+tc.name, func(t *testing.T) {
			w := &pressureFlushGate{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
			close(w.release)
			posts := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				posts++
				resp := reasoningReply(r, 200, "")
				var src io.Reader = iotest.ErrReader(tc.err)
				if tc.name == "business" {
					src = io.MultiReader(strings.NewReader(sseData("", t6RespDelta)), src)
				} else if tc.name == "heartbeat" {
					src = terminalTail(func() error {
						select {
						case <-w.first:
							return tc.err
						case <-time.After(5 * time.Second):
							t.Fatal("no converted heartbeat")
							return nil
						}
					})
				}
				resp.Body = io.NopCloser(src)
				return resp, nil
			})
			f := newRetryFixture(t, rt, "http", 2, true)
			f.staticOnly(t, rt, "http://127.0.0.1:1")
			if tc.name == "heartbeat" {
				f.cfg.StreamKeepaliveInterval = 25 * time.Millisecond
			}
			lane := rejectionLanes(true)[1]
			f.key("ck-1", 1, lane.dir)
			caller := &receiptCaller{UpstreamCaller: f.convCallers[lane.dir]}
			f.convCallers[lane.dir] = caller
			q, flow := wireObserverHarness(t, f.Proxy)
			r := httptest.NewRequest(http.MethodPost, lane.path, strings.NewReader(lane.body))
			r.Header.Set("Authorization", "Bearer ck-1")
			AIRouter(f.Proxy).ServeHTTP(w, r)
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.requireReleased(t)
			obs, attempts := flow.snapshot(), f.attempts.snapshot()
			t.Logf("POST=%d dispatch=%d attempts=%d rules=%d", posts, len(obs), len(attempts), f.sched.RuleEventsSubmitted())
			require.Equal(t, 1, posts)
			require.Zero(t, recorderCalls(&f.failures))
			require.Zero(t, q.GlobalInflight())
			require.Len(t, obs, 1)
			require.False(t, obs[0].AccountFatal || obs[0].RevisedInput)
			require.EqualValues(t, tc.status, obs[0].HTTPStatus)
			require.Len(t, es, 1)
			require.Equal(t, tc.status, es[0].StatusCode)
			require.Equal(t, new("upstream rejected request"), es[0].ErrorMessage)
			require.Empty(t, w.Header().Values("Retry-After"))
			require.NotContains(t, w.Body.String(), "private-marker")
			require.NotContains(t, w.Body.String(), "subscription_sharing_user_not_eligible")
			if tc.name == "heartbeat" || tc.name == "business" {
				require.Equal(t, 200, w.Code)
				require.Empty(t, attempts)
				if tc.name == "heartbeat" {
					require.True(t, strings.HasPrefix(w.Body.String(), ": keepalive\n"))
					require.Empty(t, us)
					require.Equal(t, domain.ErrNetwork, es[0].ErrorType)
				} else {
					require.Contains(t, w.Body.String(), "Hello")
					require.Len(t, us, 1)
					require.Equal(t, domain.Err4xx, es[0].ErrorType)
				}
				return
			}
			require.Equal(t, 502, w.Code)
			require.Empty(t, us)
			require.Len(t, attempts, 1)
			require.Equal(t, tc.status, attempts[0].StatusCode)
			require.Equal(t, string(domain.Err4xx), attempts[0].ErrorType)
			require.Equal(t, es[0].ErrorMessage, attempts[0].ErrorMessage)
			require.Zero(t, f.sched.RuleEventsSubmitted())
			require.Len(t, caller.errs, 1)
			cause, evidence := unwrapRecoveryEvidence(caller.errs[0])
			require.Equal(t, recoveryEvidence{veto: true}, evidence)
			require.NotErrorIs(t, cause, tc.err)
			require.Empty(t, upstreamBody(cause))
		})
	}

	// The identical rejection on the actual opening POST or WS must still
	// disable only the rejected account and let the second candidate finish.
	for _, tc := range []struct {
		name           string
		leg            domain.CodexResponsesTransport
		posts, creates int
	}{
		{"open_http", "http", 2, 0}, {"open_lazy", "ws", 2, 2}, {"open_426", "ws", 2, 0}, {"direct_ws", "ws", 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var up *httptest.Server
			var ws *codexWSUpstream
			switch tc.name {
			case "direct_ws":
				up, ws = newCodexWSFatalFirstUpstream(t, codexWSIneligible403Frame)
			case "open_426":
				up, ws = newCodexWSUpstream(t, []int{426, 426}, 0)
			default:
				up, ws = newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
			}
			base := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
			posts := 0
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost {
					return base.RoundTrip(r)
				}
				defer r.Body.Close()
				posts++
				if posts == 1 {
					return reasoningReply(r, 403, codexWSIneligible403Frame), nil
				}
				return reasoningReply(r, 200, sseData("", responsesWSCompletedFrame)), nil
			}), tc.leg, 2, true)
			_, flow := wireObserverHarness(t, f.Proxy)
			w := f.serve(contResponsesReq(retryRequest))
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.requireReleased(t)
			require.Equal(t, tc.posts, posts)
			if tc.name == "open_426" {
				require.Equal(t, 2, ws.upgradesN())
			}
			require.Len(t, ws.framesSnapshot(), tc.creates)
			require.Len(t, f.attempts.snapshot(), 1)
			require.Len(t, es, 1)
			require.Len(t, us, 1)
			obs := flow.snapshot()
			require.Len(t, obs, 2)
			calls, id, _ := f.failures.snapshot()
			require.Equal(t, 1, calls)
			require.Equal(t, obs[0].AccountID, id)
			require.Equal(t, id, es[0].AccountID)
			require.Equal(t, obs[1].AccountID, us[0].AccountID)
			require.True(t, obs[0].AccountFatal)
			require.EqualValues(t, 403, obs[0].HTTPStatus)
			require.NotEqual(t, obs[0].AccountID, obs[1].AccountID)
			require.Equal(t, ResultSuccess, obs[1].Result)
			require.Equal(t, 200, w.Code)
			require.NotContains(t, w.Body.String(), "subscription_sharing_user_not_eligible")
		})
	}
}

func TestWSFinalHandoffMerge(t *testing.T) {
	t.Run("empty_or_borrowed", func(t *testing.T) {
		d := &dispatchScope{}
		delivery := responseDelivery{scope: d}
		delivery.handoff(streamReturn{}, false, wsPressure{}, AttemptUsage{}, nil)
		require.Nil(t, d.handoff)
		prior := withRetryAdvice(context.Canceled, sdkbridge.RetryAdvice{Forbidden: true})
		err, fatal := delivery.externalReadCause(responseExitFacts{err: prior})
		require.False(t, fatal)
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
			require.False(t, d.handoff.reviewSIWC)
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
	t.Run("frame_refused", func(t *testing.T) {
		d := &dispatchScope{}
		ctx := newH7BudgetCtx(context.WithValue(t.Context(), ctxKeyDispatch{}, d))
		out := sserelay.NewOutput(httptest.NewRecorder(), 0, sserelay.OutputOptions{Ctx: ctx, WriteTimeout: managedWSWriteTimeout})
		defer out.Release()
		pressure := wsPressure{"frames_timeout", time.Second}
		pressure.carry(ctx)
		first := d.handoff
		ctx.trigger()
		ok, err := out.WriteFrame([]byte(retryDelta))
		require.False(t, ok)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, streamExitUncommitted, classifyStreamExit(ctx, out, err, AttemptUsage{}, nil))
		read := codexReadEvidence{responseExitFacts: directResponseExit(out, sserelay.RelayResult{Err: err}, d)}
		require.True(t, read.state.FrameRefused)
		route := read.finishRead(ctx, t.Context())
		require.Equal(t, routeUncommitted, route)
		_, _, handled, _ := read.returnFailure(ctx, responseDelivery{scope: d}, route, AttemptUsage{}, nil, true)
		require.False(t, handled)
		require.Same(t, first, d.handoff)
		require.True(t, d.handoff.stream.evidence.veto)
		require.Equal(t, pressure, d.handoff.pressure)
	})
	for _, order := range []string{"deadline_first", "heartbeat_first"} {
		t.Run(order, func(t *testing.T) {
			d := &dispatchScope{}
			delivery := responseDelivery{scope: d}
			ctx, cancel := context.WithCancel(context.WithValue(t.Context(), ctxKeyDispatch{}, d))
			defer cancel()
			server, peer := net.Pipe()
			defer server.Close()
			defer peer.Close()
			w := &pressureHeartbeatWriter{&filesBlockedWriter{ResponseRecorder: httptest.NewRecorder(), filesDeadlineConn: &filesDeadlineConn{Conn: server}}, make(chan struct{}), false}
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
			// Only the second, blocked heartbeat may actually expire this wire.
			w.started, w.stall = make(chan struct{}), true
			watchdog := time.AfterFunc(5*time.Second, func() { _ = peer.Close() })
			done := make(chan error, 1)
			go func() { done <- out.Heartbeat() }()
			waitAdmissionWSDone(t, w.started)
			cancel()
			require.ErrorIs(t, <-done, os.ErrDeadlineExceeded)
			require.True(t, watchdog.Stop())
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
