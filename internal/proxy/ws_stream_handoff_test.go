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

// Sample liveness when Relay consumes the rejection, then let the watcher
// finish its setter before returning the sample. The veto control instead
// returns the new error: that host interruption already forbids replay.
type handoffBudget struct {
	*h7BudgetCtx
	retired, fired atomic.Bool
	setterDone     chan struct{}
	veto           bool
}

func (b *handoffBudget) Err() error {
	err := b.h7BudgetCtx.Err()
	if err == nil && b.retired.Load() && b.fired.CompareAndSwap(false, true) {
		b.trigger()
		select {
		case <-b.setterDone:
		case <-time.After(3 * time.Second):
			panic("write watcher never called the setter")
		}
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
	setterDone      chan struct{}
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
		if w.setterDone != nil {
			defer close(w.setterDone)
			w.setterDone = nil
		}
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

// Keep the real dispatch receipt. For a selected heartbeat only, supply the
// setter result here rather than racing watcher shutdown. Uncommitted returns
// are joined by the loop, so inspect the setter and next reservation there.
type handoffAttempt struct {
	upstreamAttempt
	firstID         int64
	expireHeartbeat bool
	handoff         dispatchHandoff
}

func (a *handoffAttempt) call(ctx context.Context, w http.ResponseWriter, r *http.Request, id string, group int64, start time.Time, sel *api.Selection, model string, body []byte, st attemptState) (int, []byte, http.Header, bool, error) {
	code, resp, hdr, handled, err := a.upstreamAttempt.call(ctx, w, r, id, group, start, sel, model, body, st)
	if sel.AccountID == a.firstID && !handled {
		if d := dispatchFromContext(ctx); d != nil && d.handoff != nil {
			if d.handoff.stream.route == routeHeartbeat && a.expireHeartbeat {
				d.handoff.writeExpired = http.NewResponseController(w).SetWriteDeadline(time.Now()) == nil
			}
			a.handoff = *d.handoff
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
	} {
		t.Run(tc.mode, func(t *testing.T) {
			runFinalHandoff(t, frame, tc.mode, heartbeat, false, tc.wantSecond, tc.setters)
		})
	}
}

func TestWSFinalReviewReclaim(t *testing.T) {
	for _, tc := range []struct {
		mode       string
		wantSecond int
		setters    []string
	}{
		{"live", 1, []string{"arm", "clear"}},
		{"live_decline_clear", 0, []string{"arm", "clear!"}},
		{"applied", 1, []string{"arm", "expire", "clear"}},
		{"decline_clear", 0, []string{"arm", "expire", "clear!"}},
		{"decline_arm", 0, []string{"arm!", "expire"}},
		{"no_successor", 0, []string{"arm", "expire"}},
		{"heartbeat", 0, []string{"arm", "expire"}},
		{"veto", 0, []string{"arm", "expire"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			frame := wsRoundLimit
			if tc.mode == "heartbeat" {
				frame = codexWSIneligibleFrame // known statuses never hand off a committed wire
			}
			runFinalHandoff(t, frame, tc.mode, tc.mode == "heartbeat", true, tc.wantSecond, tc.setters)
		})
	}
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
	budget := &handoffBudget{setterDone: make(chan struct{}), veto: mode == "veto"}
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
		if mode != "no_successor" {
			pinWSRoute(f.Proxy, 10, 11)
		}
	} else {
		f = newRetryFixture(t, rt, "ws", 2, true)
	}
	q, flow := wireObserverHarness(t, f.Proxy)
	probe := &handoffAttempt{upstreamAttempt: f.chatAttempt, firstID: f.accounts[0].ID, expireHeartbeat: heartbeat && expire}
	f.chatAttempt = probe
	if heartbeat {
		f.cfg.StreamKeepaliveInterval = 100 * time.Millisecond
	} else if expire {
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
	w := &handoffWire{fixture: f, refuse: refuse, setterDone: budget.setterDone}
	resp, body, readErr := w.post(t, readHeartbeat)
	us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	f.requireReleased(t)
	require.Zero(t, f.observationRejected.Load())
	require.Zero(t, q.GlobalInflight())
	require.Equal(t, 1, first.upgradesN())
	require.Len(t, first.prewarmsSnapshot(), 1)
	require.Len(t, first.framesSnapshot(), 1)
	require.Equal(t, !heartbeat, budget.retired.Load())
	require.Equal(t, !heartbeat && expire, budget.fired.Load())
	require.True(t, probe.handoff.recognized)
	if heartbeat {
		require.Equal(t, routeHeartbeat, probe.handoff.stream.route)
		require.Equal(t, expire && mode != "decline_expire", probe.handoff.writeExpired)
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
	require.Equal(t, setters, w.setters)
	// Even a live guard can only be cleared for an eligible reservation.
	// A failed clear abandons that reservation without starting an attempt.
	reserved := wantSecond == 1 || mode == "decline_clear" || mode == "live_decline_clear"
	require.Equal(t, review && reserved, w.reservedAtClear)
	require.Equal(t, wantSecond, second.upgradesN())
	require.Len(t, second.prewarmsSnapshot(), wantSecond)
	require.Equal(t, reserved, ri.LastUsedAt != nil)
	require.Equal(t, expire && mode != "decline_expire" && wantSecond == 0, w.expired.Load())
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
	if expire && !heartbeat {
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
	if wantSecond == 1 {
		require.NoError(t, readErr)
		require.Equal(t, "HTTP/1.1", resp.Proto)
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
		require.Error(t, readErr)
		require.Zero(t, w.afterExpiry, "no bare sink after expiry of a committed wire")
		require.NotContains(t, w.writes.String(), "event: error\n")
		require.NotContains(t, w.writes.String(), "event: response.failed\n")
		require.Equal(t, body, w.writes.String())
	} else {
		require.True(t, json.Valid([]byte(w.writes.String())), "one final response attempted")
		if mode == "live_decline_clear" {
			require.NoError(t, readErr)
			require.Equal(t, 429, resp.StatusCode)
			require.Equal(t, body, w.writes.String())
		}
	}
}
