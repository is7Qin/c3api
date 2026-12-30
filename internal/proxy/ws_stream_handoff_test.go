// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
)

// Sample liveness when Relay consumes the rejection. Canceling this idle
// budget masks the read only for the explicit veto control.
type handoffBudget struct {
	*h7BudgetCtx
	retired, fired atomic.Bool
	veto           bool
}

func (b *handoffBudget) Err() error {
	err := b.h7BudgetCtx.Err()
	if err == nil && b.retired.Load() && b.fired.CompareAndSwap(false, true) {
		b.trigger()
		if b.veto {
			return b.h7BudgetCtx.Err()
		}
	}
	return err
}

// Record the handler's own deadlines and final sink attempts even when H1
// cannot deliver the buffered bytes. Only explicitly refused setters are fake.
type handoffWire struct {
	http.ResponseWriter
	fixture         *retryFixture
	refuse          string
	setters         []string
	reservedAtClear bool
	expired         atomic.Bool
	afterExpiry     int
	writes          strings.Builder
}

func (w *handoffWire) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *handoffWire) Write(p []byte) (int, error) {
	if w.expired.Load() {
		w.afterExpiry++
	}
	w.writes.Write(p)
	return w.ResponseWriter.Write(p)
}
func (w *handoffWire) SetWriteDeadline(at time.Time) error {
	op := "arm"
	switch {
	case at.IsZero():
		op = "clear"
		ri, _ := w.fixture.sched.Runtime(w.fixture.accounts[1].ID)
		w.reservedAtClear = ri.Concurrency == 1
	case !at.After(time.Now()):
		op = "expire"
	}
	if op == w.refuse {
		w.setters = append(w.setters, op+"!")
		return http.ErrNotSupported
	}
	err := http.NewResponseController(w.ResponseWriter).SetWriteDeadline(at)
	if err != nil {
		op += " failed"
	} else {
		w.expired.Store(op == "expire")
	}
	w.setters = append(w.setters, op)
	return err
}

func (w *handoffWire) post(t *testing.T, heartbeat chan struct{}) (*http.Response, string, error) {
	t.Helper()
	done := make(chan struct{})
	h := AIRouter(w.fixture.Proxy)
	peer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		defer close(done)
		w.ResponseWriter = rw
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(peer.Close)
	client := peer.Client()
	client.Timeout = 6 * time.Second
	req, err := http.NewRequest(http.MethodPost, peer.URL+"/v1/responses", strings.NewReader(retryRequest))
	require.NoError(t, err)
	req.Header = contResponsesReq(retryRequest).Header
	req.Header.Set("Content-Type", "application/json")
	resp, readErr := client.Do(req)
	var data []byte
	if readErr == nil {
		if heartbeat != nil {
			close(heartbeat) // onCreate is waiting for the heartbeat flush
		}
		data, readErr = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	waitAdmissionWSDone(t, done)
	require.NotErrorIs(t, readErr, context.DeadlineExceeded, "client watchdog fired")
	return resp, string(data), readErr
}

// Preserve the actual dispatch receipt. Exercise the dead-wire veto separately
// from idle budget expiry: only a successful setter on this very connection
// can supply the expiry fact, for both uncommitted and heartbeat returns.
type handoffAttempt struct {
	upstreamAttempt
	firstID    int64
	expireWire bool
	handoff    dispatchHandoff
}

func (a *handoffAttempt) call(ctx context.Context, w http.ResponseWriter, r *http.Request, id string, group int64, start time.Time, sel *api.Selection, model string, body []byte, st attemptState) (int, []byte, http.Header, bool, error) {
	code, resp, hdr, handled, err := a.upstreamAttempt.call(ctx, w, r, id, group, start, sel, model, body, st)
	if sel.AccountID == a.firstID && !handled {
		if d := dispatchFromContext(ctx); d != nil {
			if a.expireWire && http.NewResponseController(w).SetWriteDeadline(time.Now()) == nil {
				d.ensureHandoff().writeExpired = true
			}
			if d.handoff != nil {
				a.handoff = *d.handoff
			}
		}
	}
	return code, resp, hdr, handled, err
}

func TestWSFinalWireEligibility(t *testing.T) {
	for _, tc := range []struct{ name, frame string }{{"fatal", codexWSIneligibleFrame}, {"429", wsRoundLimit}} {
		t.Run(tc.name, func(t *testing.T) { testFinalWire(t, tc.frame, false) })
	}
}

func TestWSFinalSelectedHeartbeat(t *testing.T) {
	testFinalWire(t, codexWSIneligibleFrame, true)
}

func testFinalWire(t *testing.T, frame string, heartbeat bool) {
	for _, tc := range []struct {
		mode       string
		wantSecond int
		setters    []string
	}{
		{"live", 1, nil},
		{"decline_expire", 1, []string{"expire!"}},
		{"applied", 0, []string{"expire"}},
		{"no_successor", 0, nil},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			runFinalHandoff(t, frame, tc.mode, heartbeat, false, tc.wantSecond, tc.setters)
		})
	}
}

func TestWSFinalReviewReclaim(t *testing.T) {
	for _, mode := range []string{"live", "live_decline_clear", "applied", "decline_clear", "decline_arm", "no_successor", "heartbeat", "heartbeat_decline_arm", "heartbeat_no_successor", "veto"} {
		t.Run(mode, func(t *testing.T) {
			heartbeat := strings.HasPrefix(mode, "heartbeat")
			frame := wsRoundLimit
			if heartbeat {
				frame = codexWSIneligibleFrame // known statuses never hand off a committed wire
			}
			want := 1
			if strings.HasSuffix(mode, "no_successor") || mode == "veto" {
				want = 0
			}
			var setters []string
			if want == 0 {
				setters = []string{"arm", "clear"}
			}
			runFinalHandoff(t, frame, mode, heartbeat, true, want, setters)
		})
	}
	t.Run("reserved_disconnect", func(t *testing.T) {
		// Lose ingress while a successor is actually held but not yet dispatched.
		rt, ws := finalRefusal(t, wsRoundLimit, "empty", nil)
		f, hr := reviewDeliveryFixture(t, rt, "ws", true)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		prices := reviewPrices(t, f)
		f.bill.Resolver = retryPriceInterrupt{prices, func() {
			ri, ok := f.sched.Runtime(11)
			require.True(t, ok)
			require.EqualValues(t, 1, ri.Concurrency)
			cancel()
		}}
		q, flow := wireObserverHarness(t, f.Proxy)
		w := f.serve(contResponsesReq(retryRequest).WithContext(ctx))
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.Empty(t, w.Body.String())
		require.Len(t, ws.framesSnapshot(), 1)
		row := f.drain(t, 1, 499)
		require.Nil(t, row.AttemptOrdinal)
		require.Equal(t, domain.ErrAbort, row.ErrorType)
		require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
		require.Equal(t, 429, f.attempts.snapshot()[0].StatusCode)
		require.Len(t, flow.snapshot(), 1)
		edges := collectFlowRows(q)
		require.Len(t, edges, 1)
		require.True(t, edges[0].IsTerminal)
		require.EqualValues(t, 1, edges[0].Ordinal)
		require.EqualValues(t, 1, snapshotQualityAttempts(q))
		require.Zero(t, q.GlobalInflight())
		stage, until, _ := reviewRecord(t, hr)
		require.EqualValues(t, 1, stage)
		require.Zero(t, until)
	})
	t.Run("interrupted", func(t *testing.T) {
		rt, run := finalBlockedHeartbeat(t, wsRoundLimit)
		f, hr := reviewDeliveryFixture(t, rt, "ws", true)
		f.cfg.UpstreamStreamTimeout = 15 * time.Second
		run(f)
		require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
		stage, until, _ := reviewRecord(t, hr)
		require.EqualValues(t, 1, stage)
		require.Zero(t, until)
	})
	t.Run("heartbeat_decline_clear", func(t *testing.T) {
		ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) { _, _, _ = c.Read(t.Context()) }}
		rt := newFirstFrameGuardTransport(t, newCodexWSServer(t, ws).URL)
		f, hr := reviewDeliveryFixture(t, rt, "ws", true)
		f.cfg.StreamKeepaliveInterval, f.cfg.UpstreamStreamTimeout = 100*time.Millisecond, 15*time.Second
		q, flow := wireObserverHarness(t, f.Proxy)
		w := &handoffWire{fixture: f, refuse: "clear"}
		resp, body, err := w.post(t, nil)
		require.NoError(t, err)
		require.Equal(t, 200, resp.StatusCode)
		require.Equal(t, ": keepalive\n", body)
		require.Equal(t, []string{"arm", "clear!"}, w.setters)
		require.False(t, w.reservedAtClear)
		require.Len(t, ws.framesSnapshot(), 1)
		us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		f.requireReleased(t)
		f.requireOneReservation(t, 10)
		require.Empty(t, us)
		require.Len(t, es, 1)
		require.Equal(t, domain.ErrAbort, es[0].ErrorType)
		requireCommitState(t, es[0], CommitNotSent)
		require.Empty(t, f.attempts.snapshot())
		require.Zero(t, f.sched.RuleEventsSubmitted())
		require.Empty(t, flow.snapshot())
		require.Zero(t, q.GlobalInflight())
		stage, until, _ := reviewRecord(t, hr)
		require.EqualValues(t, 1, stage)
		require.Zero(t, until)
	})
}

func runFinalHandoff(t *testing.T, frame, mode string, heartbeat, review bool, wantSecond int, setters []string) {
	t.Helper()
	var readHeartbeat chan struct{}
	if heartbeat {
		readHeartbeat = make(chan struct{})
	}
	first := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
		if readHeartbeat != nil {
			select {
			case <-readHeartbeat:
			case <-time.After(3 * time.Second):
				t.Error("client did not receive a heartbeat")
				return
			}
		}
		if err := c.Write(t.Context(), websocket.MessageText, []byte(frame)); err != nil {
			t.Error(err)
		}
	}}
	up := newCodexWSServer(t, first)
	next, second := newCodexWSScriptUpstream(t, responsesWSCompletedFrame)
	one, two := newFirstFrameGuardTransport(t, up.URL), newFirstFrameGuardTransport(t, next.URL)
	expire := !strings.HasPrefix(mode, "live")
	noSuccessor := strings.HasSuffix(mode, "no_successor")
	breakWire := !review && (mode == "decline_expire" || mode == "applied")
	budget := &handoffBudget{veto: mode == "veto"}
	if !heartbeat {
		one = gateReplayWrite(one, true, nil)
	}
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Error("unexpected non-WS dispatch")
			return nil, io.ErrUnexpectedEOF
		}
		// SDK wire keys need not be canonical before the upgrade.
		var auth []string
		for key, values := range r.Header {
			if strings.EqualFold(key, "Authorization") {
				auth = append(auth, values...)
			}
		}
		switch strings.Join(auth, ",") { // exactly one fixture identity
		case "Bearer test-1":
			resp, err := one.RoundTrip(r)
			if err == nil && !heartbeat {
				resp.Body.(*replayWriteBarrier).afterClose = func() error { budget.retired.Store(true); return nil }
			}
			return resp, err
		case "Bearer test-2":
			return two.RoundTrip(r)
		default:
			t.Error("unexpected fixture identity")
			return nil, io.ErrUnexpectedEOF
		}
	})
	var f *retryFixture
	var hr *healthReadback
	var now time.Time
	if review {
		mr := miniredis.RunT(t)
		tpl, other := preDeliveryCodexAccount(11)
		tpl.CodexResponsesTransport, other.Ext = "ws", codexPATExt(11, "test-2")
		f, hr, _ = quotaReplica(t, halfOpenHealth(t, mr), rt, "ws", codexPATExt(10, "test-1"), []*domain.Account{other})
		pinWSRoute(f.Proxy, 10)
		now = suspendForReview(t, mr, f)
		if !noSuccessor {
			pinWSRoute(f.Proxy, 10, 11)
		}
	} else {
		f = newRetryFixture(t, rt, "ws", 2, true)
		if noSuccessor {
			pinWSRoute(f.Proxy, 1)
		}
	}
	q, flow := wireObserverHarness(t, f.Proxy)
	probe := &handoffAttempt{upstreamAttempt: f.chatAttempt, firstID: f.accounts[0].ID, expireWire: breakWire}
	f.chatAttempt = probe
	var checkFatal func()
	if heartbeat {
		f.cfg.StreamKeepaliveInterval = 100 * time.Millisecond
		if expire {
			// Expire during the verdict, after Relay has joined the visible heartbeat.
			checkFatal = finalFatalAction(t, f, rt, func() {
				if budget.Err() == nil {
					budget.trigger()
					budget.fired.Store(true)
				}
			})
		}
	}
	if expire {
		f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
			b := newH7BudgetCtx(parent)
			if dispatchFromContext(parent).attempt.AccountID == probe.firstID {
				budget.h7BudgetCtx = b
				return budget, b.trigger
			}
			return b, b.trigger
		}
	}
	_, refuse, _ := strings.Cut(mode, "decline_")
	w := &handoffWire{fixture: f, refuse: refuse}
	resp, body, readErr := w.post(t, readHeartbeat)
	us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	f.requireReleased(t)
	if checkFatal != nil {
		checkFatal()
	}
	require.Zero(t, f.observationRejected.Load())
	require.Zero(t, q.GlobalInflight())
	require.Equal(t, 1, first.upgradesN())
	require.Len(t, first.prewarmsSnapshot(), 1)
	require.Len(t, first.framesSnapshot(), 1)
	require.Equal(t, !heartbeat, budget.retired.Load())
	require.Equal(t, expire, budget.fired.Load())
	if expire {
		require.ErrorIs(t, context.Cause(budget), errGatewayUpstreamTimeout)
	}
	require.Equal(t, mode == "veto", probe.handoff.stream.evidence.veto)
	require.True(t, probe.handoff.recognized)
	require.Equal(t, breakWire && mode != "decline_expire", probe.handoff.writeExpired)
	if heartbeat {
		require.Equal(t, routeHeartbeat, probe.handoff.stream.route)
	} else {
		require.Equal(t, routeUncommitted, probe.handoff.stream.route)
	}
	require.Zero(t, probe.handoff.stream.correction)
	require.Zero(t, probe.handoff.pressure)
	attempts, obs := f.attempts.snapshot(), flow.snapshot()
	fatal := frame == codexWSIneligibleFrame
	status, et, audit, commit := 429, domain.Err429, 0, CommitUpstreamResponded
	if fatal {
		status, et, audit, commit = 0, domain.ErrNetwork, 1, CommitNotSent
	}
	require.Len(t, attempts, 1)
	require.Equal(t, probe.firstID, attempts[0].AccountID)
	require.EqualValues(t, 1, attempts[0].Ordinal)
	require.Equal(t, status, attempts[0].StatusCode)
	require.Equal(t, string(et), attempts[0].ErrorType)
	require.Equal(t, new(commit.String()), attempts[0].CommitState)
	require.EqualValues(t, 1-audit, f.sched.RuleEventsSubmitted())
	if review {
		stage, until, nextAt := reviewRecord(t, hr)
		require.EqualValues(t, 1, stage)
		if fatal {
			ri, ok := f.sched.Runtime(probe.firstID)
			require.True(t, ok)
			require.Equal(t, domain.StatusDisabled, ri.Status)
			require.Positive(t, until)
		} else {
			require.Zero(t, until)
			require.Equal(t, now.Add(10*time.Minute).UnixMilli(), nextAt)
		}
	} else {
		require.Equal(t, audit, recorderCalls(&f.failures))
	}
	secondID := f.accounts[1].ID
	ri, ok := f.sched.Runtime(secondID)
	require.True(t, ok)
	nextCreates := len(second.framesSnapshot())
	t.Logf("setters=%v heldAtClear=%t reserved=%t creates=1+%d first=%s usage=%d errors=%d flow=%d readErr=%v", w.setters, w.reservedAtClear, ri.LastUsedAt != nil, nextCreates, et, len(us), len(es), len(obs), readErr)
	require.Equal(t, wantSecond, nextCreates)
	if review && heartbeat {
		pair := []string{"arm", "clear"}
		if refuse == "arm" {
			pair = []string{"arm!"}
		}
		require.NotEmpty(t, w.setters)
		for i := 0; i < len(w.setters); i += len(pair) {
			require.Equal(t, pair, w.setters[i:min(i+len(pair), len(w.setters))])
		}
	} else {
		require.Equal(t, setters, w.setters)
	}
	require.False(t, w.reservedAtClear, "guard release must precede any reservation")
	require.Equal(t, wantSecond, second.upgradesN())
	require.Len(t, second.prewarmsSnapshot(), wantSecond)
	require.Equal(t, wantSecond == 1, ri.LastUsedAt != nil)
	require.Equal(t, breakWire && mode != "decline_expire", w.expired.Load())
	require.Len(t, obs, 1+wantSecond)
	edges := collectFlowRows(q)
	require.Len(t, edges, 1+wantSecond)
	for _, edge := range edges {
		require.Equal(t, int(edge.Ordinal) == 1+wantSecond, edge.IsTerminal)
	}
	require.EqualValues(t, 1+wantSecond, snapshotQualityAttempts(q))
	require.Equal(t, fatal, obs[0].AccountFatal)
	require.Equal(t, ResultFailed, obs[0].Result)
	require.Len(t, us, wantSecond)
	require.Len(t, es, audit+1-wantSecond)
	var mask domain.StreamSignals
	if expire {
		mask = 64 // fired before handoff, independent of the wire setter
	}
	for _, row := range us {
		require.Nil(t, row.Stream, "success must not inherit an earlier attempt")
	}
	for _, row := range es {
		requireStreamObservation(t, row, mask, 0, new(false))
		require.Equal(t, attempts[0].RequestID, row.RequestID)
		require.Equal(t, probe.firstID, row.AccountID)
		require.Equal(t, new(int16(1)), row.AttemptOrdinal)
		require.Equal(t, status, row.StatusCode)
		require.Equal(t, et, row.ErrorType)
	}
	if fatal {
		requireCommitState(t, es[0], CommitNotSent)
	}
	if heartbeat {
		require.Contains(t, body, ": keepalive")
		commit = CommitUpstreamResponded // only exhaustion reflects the heartbeat
	}
	if w.expired.Load() {
		require.Error(t, readErr)
		require.Zero(t, w.afterExpiry, "no bare sink after expiry")
		require.NotContains(t, w.writes.String(), "event: error\n")
		require.NotContains(t, w.writes.String(), "event: response.failed\n")
		require.Equal(t, body, w.writes.String())
		requireCommitState(t, es[audit], commit)
		return
	}
	require.NoError(t, readErr, "client received the complete H1 response")
	require.Equal(t, "HTTP/1.1", resp.Proto)
	require.Equal(t, w.writes.String(), body)
	require.NotContains(t, body, "subscription_sharing_user_not_eligible")
	if wantSecond == 1 {
		require.Equal(t, 200, resp.StatusCode)
		require.Equal(t, []string{"response.completed", ""}, sseTopLevelTypes(body))
		require.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"))
		require.Equal(t, ResultSuccess, obs[1].Result)
		require.Equal(t, secondID, us[0].AccountID)
		require.EqualValues(t, 11, us[0].TotalTokens)
		return
	}
	requireCommitState(t, es[audit], commit)
	if heartbeat {
		require.Equal(t, 200, resp.StatusCode)
		require.Equal(t, 1, strings.Count(body, "event: error\n"))
		require.Equal(t, 1, strings.Count(body, "event: response.failed\n"))
		require.NotContains(t, body, "[DONE]")
		require.True(t, strings.HasSuffix(body, "\n\n"))
	} else {
		if fatal {
			require.Equal(t, 502, resp.StatusCode)
		} else {
			require.Equal(t, 429, resp.StatusCode)
		}
		require.True(t, json.Valid([]byte(body)), "one final response delivered")
	}
}
