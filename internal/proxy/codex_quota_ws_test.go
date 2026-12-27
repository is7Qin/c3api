// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

const wsQuotaSafe = `{"type":"error","status":429,"error":{"type":"rate_limit_error","message":"Rate limit exceeded. Please try again later."}}`

func readQuotaWS(t *testing.T, c *websocket.Conn, done <-chan struct{}) {
	t.Helper()
	frame := readResponsesWSFrame(t, c)
	require.JSONEq(t, wsQuotaSafe, string(frame))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, _, err := c.Read(ctx)
	var closeErr websocket.CloseError
	require.True(t, errors.As(err, &closeErr), "expected a single safe frame and close; got %v", err)
	require.Equal(t, websocket.StatusNormalClosure, closeErr.Code)
	require.Empty(t, closeErr.Reason)
	waitAdmissionWSDone(t, done)
}

func TestCodexQuotaNativeWS(t *testing.T) {
	for _, tc := range []struct {
		name, frame string
		ext         *domain.AccountExt
	}{
		{"no status", codexWSQuotaNoStatusFrame, codexPATExt(10, "fixture")},
		{"bare", `{"error": {"code":"usage_limit_reached","message":"private-marker"}}`, codexPATExt(10, "fixture")},
		{"bare large", `{"error":{"code":"usage_limit_reached","message":"` + strings.Repeat("x", 4200) + `"}}`, codexPATExt(10, "fixture")},
		{"type only", wsErrFrame429, codexWSExt(10, "at", "rt")},
		{"nested failed", quotaFailedFrame, siwcGuardExt(10, "at", "rt")},
		{"rejected", `{"type":"response.rejected","response":{"error":{"code":"billing_hard_limit_reached","message":"private-marker"}}}`, codexPATExt(10, "fixture")},
		{"large code", strings.Replace(codexWSQuotaNoStatusFrame, inbandQuotaMsg, strings.Repeat("x", 4100), 1), siwcGuardExt(10, "at", "rt")},
		{"outer risk", wsQuotaOuterRisk, codexPATExt(10, "fixture")},
		{"nested quota before marker", `{"type":"error","status":400,"code":"cyber_policy","response":{"error":{"code":"usage_limit_reached"}}}`, codexPATExt(10, "fixture")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, _ := newCodexWSCloseUpstream(t, websocket.StatusInternalError, tc.frame, tc.frame)
			f, hr, _ := newQuotaProxy(t, up.URL, "ws", tc.ext)
			f.risk = newGatewayRisk(t, "observe")
			_, flow := wireObserverHarness(t, f.Proxy)
			c, done := f.openWS(t, riskWSCreate)
			readQuotaWS(t, c, done)
			f.requireReleased(t)
			require.Zero(t, f.sched.RuleEventsSubmitted())
			require.Empty(t, riskMarks(t, f.risk))
			hr.requireQuota(t, 10, 7)
			for _, entry := range hr.h.View() {
				require.EqualValues(t, 1, entry.Generation, "one transition despite the duplicate tail and close")
			}
			u, e := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Empty(t, u)
			require.Len(t, e, 1)
			require.Equal(t, 429, e[0].StatusCode)
			require.Equal(t, domain.Err429, e[0].ErrorType)
			require.Equal(t, domain.ResponsesQuotaMessage, *e[0].ErrorMessage)
			require.Equal(t, "upstream_responded", *e[0].CommitState)
			require.Zero(t, e[0].TotalTokens)
			require.Zero(t, e[0].Cost)
			require.Len(t, flow.snapshot(), 1)
			require.Equal(t, ResultFailed, flow.snapshot()[0].Result)
		})
	}
	t.Run("eligibility before quota", func(t *testing.T) {
		hr := newHealthReadback(t)
		frame := strings.Replace(codexWSIneligible403Frame, "invalid_request_error", "usage_limit_reached", 1)
		up, _ := newCodexWSScriptUpstream(t, frame)
		p, recorder := newTestCodexWSProxy(t, credential.TypeCodexPAT, map[int64]*domain.AccountExt{10: codexPATExt(10, "fixture")}, up.URL, nil, &captureLogStore{})
		c, done := (&admissionFixture{Proxy: p}).openWS(t, wsRoundCreate)
		wire := drainUntilClose(t, c)
		waitAdmissionWSDone(t, done)
		require.Len(t, wire, 1)
		require.NotContains(t, wire[0], domain.ResponsesQuotaMessage)
		require.NotContains(t, wire[0], "usage_limit_reached")
		require.Equal(t, 1, recorderCalls(recorder))
		require.Empty(t, hr.statesFor(t, 10))
		require.NoError(t, p.rec.Close(t.Context()))
	})
	t.Run("unsafe", func(t *testing.T) {
		frame := wsQuotaOuterRisk + strings.Repeat(" ", 256<<10)
		up, _ := newCodexWSScriptUpstream(t, frame)
		f, hr, _ := newQuotaProxy(t, up.URL, "ws", codexPATExt(10, "fixture"), domain.Rule{Name: "pass", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("5xx")}})
		f.risk = newGatewayRisk(t, "observe")
		c, done := f.openWS(t, riskWSCreate)
		c.SetReadLimit(1 << 20)
		msg := readResponsesWSFrame(t, c)
		require.Equal(t, "upstream rejected request", gjson.GetBytes(msg, "error.message").Str)
		require.NotContains(t, string(msg), "cyber_policy")
		readResponsesWSClose(t, c, websocket.StatusNormalClosure)
		waitAdmissionWSDone(t, done)
		require.Empty(t, riskMarks(t, f.risk))
		f.sched.FlushRules()
		require.Empty(t, hr.statesFor(t, 10))
		u, e := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		require.Empty(t, u)
		require.Len(t, e, 1)
		require.NotEqual(t, domain.Err429, e[0].ErrorType)
		require.Equal(t, "upstream rejected request", *e[0].ErrorMessage)
	})
	t.Run("held connection", func(t *testing.T) {
		hr := newHealthReadback(t)
		s, peers := newWSRoundSession(t, credential.TypeSIWC, 4)
		s.p.bill = riskHooks(t)
		f := admissionFixture{Proxy: s.p}
		s.client, s.done = f.openWS(t, wsRoundCreate)
		s.acceptFirst(t, peers)
		s.reply(t, string(roundWireCreated("active")))
		other, done := f.openWS(t, wsRoundCreate)
		var peer *websocket.Conn
		select {
		case peer = <-peers:
		case <-time.After(3 * time.Second):
			t.Fatal("missing second connection")
		}
		defer peer.CloseNow()
		require.Equal(t, "response.create", gjson.GetBytes(readResponsesWSFrame(t, peer), "type").Str)
		require.NoError(t, peer.Write(t.Context(), websocket.MessageText, []byte(codexWSQuotaNoStatusFrame)))
		readQuotaWS(t, other, done)
		hr.requireQuota(t, 10, 1)
		const interrupt = `{"type":"response.interrupt","response_id":"active","mode":"discard_partial_items"}`
		require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(interrupt)))
		require.JSONEq(t, interrupt, string(readResponsesWSFrame(t, s.peer)))
		s.reply(t, `{"type":"response.interrupt.accepted","response_id":"active"}`)
		s.reply(t, string(roundWireCompleted("active", 3, 2)))
		require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
		require.Equal(t, "no available account", gjson.GetBytes(readResponsesWSFrame(t, s.client), "error.message").Str)
		require.NoError(t, s.client.Close(websocket.StatusNormalClosure, ""))
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		_, _, err := s.peer.Read(ctx)
		require.Error(t, err, "denied create leaked upstream")
		require.NotErrorIs(t, err, context.DeadlineExceeded)
		waitAdmissionWSDone(t, s.done)
		u, e := s.drain(t)
		require.Len(t, u, 1)
		require.EqualValues(t, 5, u[0].TotalTokens)
		require.Positive(t, u[0].Cost)
		require.Len(t, e, 1)
		require.Equal(t, domain.Err429, e[0].ErrorType)
		require.Zero(t, s.p.sched.RuleEventsSubmitted())
		require.Len(t, s.flow.snapshot(), 2)
	})
	t.Run("stale and conflicting selectors", func(t *testing.T) {
		hr := newHealthReadback(t)
		s := startWSRounds(t, credential.TypeSIWC)
		s.reply(t, string(roundWireCompleted("a", 3, 2)))
		for _, id := range []string{"a", "other"} {
			if id != "a" {
				s.create(t)
				s.reply(t, string(roundWireCreated("b")))
			}
			for _, wire := range []string{`{"type":"error","response_id":"` + id + `","error":{"code":"insufficient_quota"}}`, `{"type":"response.failed","response_id":"a","response":{"id":"b","error":{"type":"usage_limit_reached"}}}`} {
				require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(wire)))
			}
			s.reply(t, `{"type":"response.interrupt.accepted","response_id":"a"}`)
		}
		s.reply(t, string(roundWireCompleted("b", 4, 3)))
		s.create(t)
		// The last known predecessor is still stale while C awaits its first frame.
		require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(`{"type":"error","response_id":"a","error":{"code":"usage_limit_reached"}}`)))
		s.reply(t, string(roundWireCompleted("c", 1, 1)))
		u, e := s.finish(t, ResultSuccess)
		require.Len(t, u, 3)
		require.Empty(t, e)
		require.Empty(t, hr.statesFor(t, 10))
	})
}

func TestQuotaWSRaced(t *testing.T) {
	for _, sent := range []bool{false, true} {
		t.Run(fmt.Sprintf("sent=%v", sent), func(t *testing.T) {
			hr := newHealthReadback(t)
			s, release := startWSRacedWrite(t, sent)
			require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(codexWSQuotaNoStatusFrame)))
			s.reply(t, `{"type":"response.interrupt.accepted","response_id":"a"}`)
			require.Empty(t, hr.statesFor(t, 10))
			require.Zero(t, s.p.errlog.Queued())
			close(release)
			if !sent {
				require.JSONEq(t, siwcNotFound, gjson.GetBytes(readResponsesWSFrame(t, s.client), "error").Raw)
				s.create(t)
				s.reply(t, string(roundWireCompleted("b", 2, 3)))
				u, e := s.finish(t, ResultSuccess)
				require.Len(t, u, 2)
				require.Empty(t, e)
				require.Empty(t, hr.statesFor(t, 10))
				return
			}
			readQuotaWS(t, s.client, s.done)
			hr.requireQuota(t, 10, 1)
			u, e := s.finish(t, ResultFailed)
			require.Len(t, u, 1)
			require.Len(t, e, 1)
			require.Equal(t, u[0].RequestID+"#r2", e[0].RequestID)
			require.Equal(t, domain.ResponsesQuotaMessage, *e[0].ErrorMessage)
			require.Zero(t, s.p.sched.RuleEventsSubmitted())
		})
	}
}

func TestQuotaWSOrigin(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(fmt.Sprintf("new source=%v", active), func(t *testing.T) {
			hr := newHealthReadback(t)
			s := startWSRounds(t, credential.TypeCodexPAT)
			send := func() {
				require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
				require.Equal(t, "response.create", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "type").Str)
			}
			s.reply(t, string(roundWireCompleted("a", 3, 2)))
			send()
			_, err := hr.h.ClearAccount(t.Context(), 10)
			require.NoError(t, err)
			send()
			index := 2
			if active {
				s.reply(t, string(roundWireCompleted("b", 4, 3)))
				index++
			}
			s.reply(t, string(roundWireCreated("current")))
			require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(`{"type":"response.failed","response":{"id":"current","error":{"code":"usage_limit_reached","message":"private-marker"},"usage":{"input_tokens":999}}}`)))
			readQuotaWS(t, s.client, s.done)
			if active {
				hr.requireQuota(t, 10, 1)
			} else {
				require.Empty(t, hr.statesFor(t, 10))
			}
			u, e := s.finish(t, ResultFailed)
			require.Len(t, u, index)
			if active {
				require.Len(t, e, 1)
			} else {
				require.Len(t, e, 2)
				require.Equal(t, domain.ErrNetwork, roundRowOf(t, e, 3).ErrorType)
			}
			row := roundRowOf(t, e, index)
			require.Equal(t, roundRowOf(t, u, index).RequestID, row.RequestID)
			require.Equal(t, domain.ResponsesQuotaMessage, *row.ErrorMessage)
			require.Equal(t, "sent_ambiguous", *row.CommitState)
			require.Zero(t, row.TotalTokens)
			require.Zero(t, s.p.sched.RuleEventsSubmitted())
		})
	}
}

// A terminal for A during B's tentative takeover is authoritative only if
// B's write is withdrawn. A terminal for B can also be held behind C.
func TestQuotaWSRacedBinding(t *testing.T) {
	for _, tc := range []struct {
		name, id            string
		sent, held, confirm bool
	}{
		{"fallback restored", "a", false, false, true},
		{"fallback superseded", "a", true, false, false},
		{"held committed", "b", true, true, true},
		{"held withdrawn", "b", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hr := newHealthReadback(t)
			s, _ := newWSRoundSession(t, credential.TypeCodexPAT, 4)
			sel, _ := (&admissionFixture{Proxy: s.p}).hold(t, domain.FormatOpenAIResponsesWS)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := newRound("ws", time.Now())
			r.ws.origin = scheduler.QuotaSource(sel)
			observe := func(frame []byte) wsFrameDecision { return r.observeWS(s.p, ctx, sel, "gpt-4o", 10, frame, nil) }
			if tc.held {
				require.True(t, observe(roundWireCompleted("a", 1, 1)).business)
			} else {
				require.True(t, observe(roundWireCreated("a")).business)
			}
			tr := &firstWriteFailTransport{}
			if !tc.sent {
				tr.err = io.ErrClosedPipe
			}
			w := &wsGatedWrite{wsRelayTransport: tr, writes: 1, started: make(chan struct{}), release: make(chan struct{})}
			origin, ok := s.p.sched.NextQuotaRound(sel)
			require.True(t, ok)
			done := make(chan error, 1)
			go func() { done <- r.ws.creates.write(ctx, w, websocket.MessageText, []byte(wsRoundCreate), 0, origin) }()
			<-w.started
			if !tc.held {
				require.True(t, observe(roundWireCreated("b")).business)
			}
			frame := []byte(`{"type":"error","response_id":"` + tc.id + `","error":{"code":"usage_limit_reached"}}`)
			require.Equal(t, wsDrop, observe(frame).action)
			if tc.held {
				require.True(t, observe(roundWireCreated("c")).business)
				require.True(t, observe(roundWireCompleted("c", 3, 2)).business)
			}
			require.Empty(t, hr.statesFor(t, 10))
			close(w.release)
			require.ErrorIs(t, <-done, tr.err)
			r.resolveRaced(s.p, ctx, sel, "gpt-4o", 10, <-r.ws.raced.verdict)
			if tc.confirm {
				hr.requireQuota(t, 10, 1)
			} else {
				require.Empty(t, hr.statesFor(t, 10))
			}
			u, e := s.drain(t)
			if tc.held {
				require.Len(t, u, 2)
				require.EqualValues(t, 5, u[1].TotalTokens)
			}
			if tc.confirm {
				require.Len(t, e, 1)
				require.Equal(t, domain.Err429, e[0].ErrorType)
				require.Zero(t, s.p.sched.RuleEventsSubmitted())
			} else if tc.held {
				require.Empty(t, e)
			} else {
				require.Len(t, e, 1)
				require.Equal(t, domain.ErrNetwork, e[0].ErrorType)
			}
		})
	}
}

func TestQuotaWSStaleClose(t *testing.T) {
	s := startWSRounds(t, credential.TypeSIWC)
	s.reply(t, string(roundWireCreated("current")))
	require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(quotaFailedFrame)))
	s.reply(t, `{"type":"response.interrupt.accepted","response_id":"current"}`)
	require.NoError(t, s.peer.Close(websocket.StatusInternalError, "private-marker"))
	readResponsesWSClose(t, s.client, websocket.StatusInternalError)
	waitAdmissionWSDone(t, s.done)
	rows, errs := s.drain(t)
	require.Len(t, rows, 1)
	require.Len(t, errs, 1)
	require.Equal(t, domain.ErrNetwork, errs[0].ErrorType)
	require.NotContains(t, *errs[0].ErrorMessage, "private-marker")
	require.NotContains(t, *rows[0].ErrorMessage, "private-marker")
}

// When the local suspension is visible but Redis has not returned, the same
// socket must not get a no-account frame ahead of its pending terminal error.
func TestQuotaWSCreateDuringReport(t *testing.T) {
	hr := newHealthReadback(t)
	s := startWSRounds(t, credential.TypeSIWC)
	s.reply(t, string(roundWireCreated("a")))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	hold := sync.OnceFunc(func() {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	hr.client.AddHook(&filesAfterEval{after: func() error { hold(); return ctx.Err() }})
	require.NoError(t, s.peer.Write(ctx, websocket.MessageText, []byte(codexWSQuotaNoStatusFrame)))
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("quota write not reached")
	}
	require.NoError(t, s.client.Write(ctx, websocket.MessageText, []byte(wsRoundCreate)))
	// The ping follows the create in wire order. Pong proves the relay reader
	// has finished handling that create before the quota write is released.
	ping := make(chan error, 1)
	go func() { ping <- s.client.Ping(ctx); close(release) }()
	readQuotaWS(t, s.client, s.done)
	require.NoError(t, <-ping)
	hr.requireQuota(t, 10, 1)
	rows, errs := s.finish(t, ResultFailed)
	require.Len(t, rows, 1)
	require.Len(t, errs, 1)
	require.Equal(t, rows[0].RequestID, errs[0].RequestID)
	require.Equal(t, domain.Err429, errs[0].ErrorType)
}
