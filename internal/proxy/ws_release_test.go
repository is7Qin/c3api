// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/scheduler"
)

const (
	wsHeldTool  = `{"type":"response.output_item.done","item":` + wsPaidTool + `}`
	wsHeldError = `{"type":"error","response_id":"b","status":429,"error":{"code":"usage_limit_reached"}}`
)

// Existing round tests and benchmarks exercise the unconfigured relay path.
func (r *round) observeWSFrame(p *Proxy, ctx context.Context, sel *api.Selection, reqModel string, groupID int64, f []byte) bool {
	return r.observeWS(p, ctx, sel, reqModel, groupID, f, nil).business
}

// Keep the value-returning fixture for differential and allocation tests.
func wsLifecycleFields(f []byte) (wsLifecycle, bool) {
	var event wsLifecycle
	ok := event.scan(f)
	return event, ok
}

func (r *round) observeTerminal(p *Proxy, event wsLifecycle, sel *api.Selection) bool {
	return r.observeWSTerminal(p, &event, sel)
}

// The server flushes each small WS frame in one Write. Arm only after upgrade.
type wsPrefixListener struct {
	net.Listener
	remaining atomic.Int32
}

func (l *wsPrefixListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &wsPrefixConn{c, &l.remaining}, nil
}

type wsPrefixConn struct {
	net.Conn
	remaining *atomic.Int32
}

func (c *wsPrefixConn) Write(b []byte) (int, error) {
	if c.remaining.Add(-1) == 0 {
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(b)
}

// Real static dispatch supplies both the canonical binding tuple and a quota key.
func startWSStaticACK(t *testing.T, conflict bool, failWrite int32) (*wsRoundSession, *contHook) {
	t.Helper()
	up, peers := wsRoundUpstream(t)
	p, logs, errs, quota, _ := roundBillingProxyAt(t, "", up.URL)
	p.bill.Resolver.(*fakePriceLookup).entries = toolBillingPrices(t)
	_, store, commands := contFixture(t)
	p.cont = store
	if conflict {
		route := contRouteID(t, domain.FormatOpenAIResponsesWS, "gpt-4o", domain.OpResponsesWS)
		_, err := store.CreateOrRefresh(t.Context(), 1, 10, route, contProtocolWS, "b", 2, contFP(t, 2, "other"), 1)
		require.NoError(t, err)
		commands.n.Store(0)
	}
	_, flow := wireObserverHarness(t, p)
	done := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		p.HandleResponsesWS(w, r)
	}))
	listener := &wsPrefixListener{Listener: srv.Listener}
	if failWrite > 0 {
		srv.Listener = listener
	}
	srv.Start()
	t.Cleanup(srv.Close)
	s := &wsRoundSession{roundBillingEnv: &roundBillingEnv{p: p, usage: logs, errs: errs, quota: quota}, flow: flow, done: done, client: wsDialInbound(t, srv)}
	t.Cleanup(func() { _ = s.client.CloseNow() })
	select {
	case s.peer = <-peers:
		t.Cleanup(func() { _ = s.peer.CloseNow() })
	case <-time.After(5 * time.Second):
		t.Fatal("static upstream connection not opened")
	}
	require.Equal(t, wsRoundCreate, string(readResponsesWSFrame(t, s.peer)))
	listener.remaining.Store(failWrite)
	return s, commands
}

func finishWSStaticACK(t *testing.T, s *wsRoundSession, cost int64, result AttemptResult) ([]*domain.UsageLog, []*domain.UsageLog) {
	t.Helper()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Fatal("static relay failed to drain")
	}
	u, e := s.drain(t)
	require.Equal(t, cost, s.consumed(), "online quota")
	require.Equal(t, cost, roundQuotaSum(s.quota), "persistent quota")
	got := s.flow.snapshot()
	require.Len(t, got, 1)
	require.Equal(t, result, got[0].Result)
	require.Zero(t, s.p.observationRejected.Load())
	return u, e
}

func TestWSRoundACKPaidPrefix(t *testing.T) {
	for _, tc := range []struct {
		name, terminal string
		close          websocket.StatusCode
	}{
		{"bind_on_failure", wsHeldError, websocket.StatusNormalClosure},
		{"no_id_eof", "", websocket.StatusInternalError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, commands := startWSStaticACK(t, false, 0)
			require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(wsHeldTool)))
			if tc.terminal != "" {
				require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(tc.terminal)))
				require.Equal(t, wsHeldTool, string(readResponsesWSFrame(t, s.client)))
				require.EqualValues(t, 1, commands.n.Load())
				require.Equal(t, tc.terminal, string(readResponsesWSFrame(t, s.client)))
				s.waitIdleFailure(t)
			}
			require.NoError(t, s.peer.Close(tc.close, ""))
			if tc.terminal == "" {
				require.Equal(t, wsHeldTool, string(readResponsesWSFrame(t, s.client)))
				require.Zero(t, commands.n.Load())
			}
			readResponsesWSClose(t, s.client, tc.close)
			u, e := finishWSStaticACK(t, s, domain.DefaultWebSearchToolCallPriceMillis, ResultFailed)
			require.Len(t, u, 1)
			require.Len(t, e, 1)
			require.Equal(t, e[0].RequestID, u[0].RequestID)
			requireCommitState(t, e[0], CommitSentAmbiguous)
			require.EqualValues(t, 1, u[0].CallCount)
			require.EqualValues(t, domain.DefaultWebSearchToolCallPriceMillis, u[0].Cost)
			require.EqualValues(t, 1, s.p.sched.RuleEventsSubmitted())
			if tc.terminal != "" {
				require.Equal(t, domain.Err429, e[0].ErrorType)
			}
		})
	}
}

func TestWSRoundACKPartialRelease(t *testing.T) {
	const delta = `{"type":"response.output_text.delta","delta":"first"}`
	for _, first := range []struct {
		name, frame string
		tools       int64
	}{{"delta", delta, 0}, {"paid", wsHeldTool, 1}} {
		for _, release := range []struct {
			name, terminal string
			heldSecond     bool
			result         AttemptResult
		}{
			{"failure", wsHeldError, true, ResultFailed},
			{"eof", "", true, ResultClientCancel},
			{"first_id_item", wsToolB, false, ResultClientCancel},
			{"before_first_id_item", wsToolB, true, ResultClientCancel},
			{"success", `{"type":"response.completed","response":{"id":"b"}}`, true, ResultSuccess},
		} {
			t.Run(first.name+"/"+release.name, func(t *testing.T) {
				s, _ := startWSStaticACK(t, false, 2)
				require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(first.frame)))
				if release.heldSecond {
					second := strings.Replace(wsHeldTool, `"x"`, `"y"`, 1)
					require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(second)))
				}
				if release.terminal == "" {
					require.NoError(t, s.peer.Close(websocket.StatusInternalError, ""))
				} else {
					require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(release.terminal)))
				}
				require.Equal(t, first.frame, string(readResponsesWSFrame(t, s.client)))
				tools := first.tools
				if release.result == ResultSuccess {
					// Success absorbs all observed output and closes the peer first.
					tools++
					readResponsesWSClose(t, s.peer, websocket.StatusNormalClosure)
				} else if release.terminal == wsToolB {
					readResponsesWSClose(t, s.peer, websocket.StatusGoingAway)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				_, _, err := s.client.Read(ctx)
				require.Error(t, err)
				require.NotErrorIs(t, err, context.DeadlineExceeded)
				cost := tools * domain.DefaultWebSearchToolCallPriceMillis
				u, e := finishWSStaticACK(t, s, cost, release.result)
				require.Len(t, u, 1)
				require.Equal(t, tools, u[0].CallCount)
				require.Equal(t, cost, u[0].Cost)
				if release.result == ResultSuccess {
					require.Empty(t, e)
					requireCommitState(t, u[0], CommitResponseStarted)
				} else {
					require.Len(t, e, 1)
					require.Equal(t, u[0].RequestID, e[0].RequestID)
					requireCommitState(t, e[0], CommitSentAmbiguous)
				}
			})
		}
	}
}

func TestWSRoundACKProvisionalRelease(t *testing.T) {
	for _, mode := range []string{"confirmed", "withdrawn", "withdrawn_eof"} {
		t.Run(mode, func(t *testing.T) {
			sent, eof := mode == "confirmed", mode == "withdrawn_eof"
			p, logs, errs, quota, key := roundBillingProxy(t, "")
			p.bill.Resolver.(*fakePriceLookup).entries = toolBillingPrices(t)
			_, store, commands := contFixture(t)
			p.cont = store
			sel, _, attempt, err := p.selectWithPlan(10, domain.FormatOpenAIResponsesWS, "gpt-4o",
				scheduler.AttemptPlanIdentity{RequestID: "ws", UserID: 1}, scheduler.Execution{})
			require.NoError(t, err)
			env := &roundBillingEnv{p: p, usage: logs, errs: errs, quota: quota}
			flow := &flowCapture{}
			tap := &dispatchScope{observer: NewAttemptObserver(nil, nil, flow.append, nil), attempt: attempt}
			const cancelled = `{"type":"response.cancelled"}`
			first := `{"type":"response.completed","response":{}}`
			if eof {
				first = cancelled
			}
			ft := &fakeTransport{readQueue: []fakeRead{roundText([]byte(first))}, readBlock: make(chan struct{})}
			if !sent {
				ft.writeErr = io.ErrClosedPipe
			}
			// The first create has already been sent. A partial flush or EOF
			// cancels the relay and releases the second verdict, not a timer.
			w := &wsGatedWrite{wsRelayTransport: ft, writes: 1, started: make(chan struct{}), release: make(chan struct{})}
			done := make(chan bool, 1)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				client, err := websocket.Accept(rw, r, nil)
				if err != nil {
					done <- false
					return
				}
				defer client.CloseNow()
				r = r.WithContext(context.WithValue(r.Context(), ctxKeyReqMeta{}, &reqMeta{meta: projectKey(key)}))
				r = r.WithContext(context.WithValue(r.Context(), ctxKeyDispatch{}, tap))
				handled, _ := p.relayWS(client, w, nil, nil, r, "ws", 10, time.Now(), sel, "gpt-4o", websocket.MessageText, nil)
				done <- handled
			}))
			listener := &wsPrefixListener{Listener: srv.Listener}
			srv.Listener = listener
			srv.Start()
			t.Cleanup(srv.Close)
			c := dialResponsesWS(t, srv)
			t.Cleanup(func() { _ = c.CloseNow() })
			require.Equal(t, first, string(readResponsesWSFrame(t, c)))
			if !eof {
				listener.remaining.Store(2)
			}
			require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
			select {
			case <-w.started:
			case <-time.After(5 * time.Second):
				t.Fatal("create did not reach transport")
			}
			ft.mu.Lock()
			if eof {
				ft.readQueue = []fakeRead{roundText([]byte(wsHeldTool)), roundCloseNormal()}
			} else {
				ft.readQueue = []fakeRead{roundText([]byte(wsHeldTool)), roundText([]byte(wsHeldTool)), roundText([]byte(cancelled))}
			}
			ft.mu.Unlock()
			close(ft.readBlock)
			require.Equal(t, wsHeldTool, string(readResponsesWSFrame(t, c)))
			if eof {
				readResponsesWSClose(t, c, websocket.StatusNormalClosure)
			}
			select {
			case handled := <-done:
				require.True(t, handled)
			case <-time.After(5 * time.Second):
				t.Fatal("provisional write failed to drain")
			}
			u, e := env.drain(t)
			require.Zero(t, commands.n.Load())
			require.Zero(t, p.sched.RuleEventsSubmitted())
			observed := flow.snapshot()
			require.Len(t, observed, 1)
			if eof {
				// A withdrawn create cannot credit its late EOF flush to the
				// restored anonymous cancellation, even in the final observation.
				require.Empty(t, u)
				require.Len(t, e, 1)
				requireCommitState(t, e[0], CommitNotSent)
				require.Equal(t, CommitNotSent, observed[0].Commit)
				require.False(t, observed[0].BusinessFrameSent)
				require.Zero(t, env.consumed())
			} else if sent {
				require.Len(t, u, 2)
				require.Len(t, e, 1)
				requireCommitState(t, e[0], CommitSentAmbiguous)
				require.Equal(t, e[0].RequestID, roundRowOf(t, u, 2).RequestID)
				require.EqualValues(t, 1, roundRowOf(t, u, 2).CallCount)
				require.EqualValues(t, domain.DefaultWebSearchToolCallPriceMillis, env.consumed())
			} else {
				require.Len(t, u, 1)
				require.Empty(t, e)
				require.Zero(t, env.consumed())
			}
			require.Equal(t, env.consumed(), roundQuotaSum(quota))
		})
	}
}

func TestWSRoundACKAnonymousTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, terminal string
		paid, success  bool
	}{
		{"error_only", wsRoundBad, false, false},
		{"paid_failure", `{"type":"response.failed","response":{"id":null,"error":{"code":"usage_limit_reached"}}}`, true, false},
		{"paid_success", `{"type":"response.completed","response":{}}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, commands := startWSStaticACK(t, true, 0)
			var cost int64
			if tc.paid {
				cost = domain.DefaultWebSearchToolCallPriceMillis
				require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(wsHeldTool)))
			}
			require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(tc.terminal)))
			if tc.paid {
				require.Equal(t, wsHeldTool, string(readResponsesWSFrame(t, s.client)))
			}
			require.Equal(t, tc.terminal, string(readResponsesWSFrame(t, s.client))) // peer stays open
			require.Zero(t, commands.n.Load())
			require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
			require.Equal(t, wsRoundCreate, string(readResponsesWSFrame(t, s.peer)))
			require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(wsHeldTool)))
			require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, roundWireCreated("b")))
			require.Equal(t, errContConflict.msg, gjson.GetBytes(readResponsesWSFrame(t, s.client), "error.message").Str)
			u, e := finishWSStaticACK(t, s, cost, ResultFailed)
			require.EqualValues(t, 1, commands.n.Load())
			requireCommitState(t, roundRowOf(t, e, 2), CommitUpstreamResponded)
			if tc.success {
				require.Len(t, e, 1)
				require.Zero(t, s.p.sched.RuleEventsSubmitted())
			} else {
				require.Len(t, e, 2)
				require.EqualValues(t, 1, s.p.sched.RuleEventsSubmitted())
			}
			if tc.paid {
				require.Len(t, u, 1)
				require.Equal(t, cost, roundRowOf(t, u, 1).Cost)
				if !tc.success {
					require.Equal(t, u[0].RequestID, roundRowOf(t, e, 1).RequestID)
					requireCommitState(t, u[0], CommitSentAmbiguous)
				}
			} else {
				require.Empty(t, u)
				requireCommitState(t, roundRowOf(t, e, 1), CommitUpstreamResponded)
			}
		})
	}
}

func TestWSRoundACKSelectors(t *testing.T) {
	for _, acked := range []bool{false, true} {
		for _, tc := range []struct {
			name, fields      string
			conflict, invalid bool
		}{
			{"direct", `"response\u005fid":"\u0062"`, false, false},
			{"nested", `"res\u0070onse":{"\u0069d":"b"},"response_id":null`, false, false},
			{"equal", `"response_id":"b","response":{"id":"\u0062"}`, false, false},
			{"conflict", `"response\u005fid":"b"`, true, false},
			{"different", `"response_id":"b","response":{"id":"other"}`, false, true},
			{"duplicate", `"response_id":"b","response\u005fid":"b"`, false, true},
			{"duplicate_nested", `"response":{"id":"b","id":null}`, false, true},
			{"wrong_type", `"response_id":42`, false, true},
			{"blank", `"response_id":" "`, false, true},
		} {
			t.Run(fmt.Sprintf("acked=%t/%s", acked, tc.name), func(t *testing.T) {
				s, commands := startWSStaticACK(t, tc.conflict, 0)
				var binds int64
				if acked {
					s.reply(t, string(roundWireCreated("a")))
					binds++
				} else {
					require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(wsHeldTool)))
				}
				frame := `{"type":"response.output_text.delta","delta":"text",` + tc.fields + `}`
				require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(frame)))
				if !tc.invalid {
					binds++
				}
				if tc.invalid || tc.conflict {
					_ = s.peer.Close(websocket.StatusNormalClosure, "") // also exercise the EOF escape path
					got := readResponsesWSFrame(t, s.client)
					require.Equal(t, "error", gjson.GetBytes(got, "type").Str, "unbound ID or prefix released")
					require.False(t, strings.Contains(string(got), "response_id"))
					u, e := finishWSStaticACK(t, s, 0, ResultFailed)
					require.Len(t, e, 1)
					if !acked {
						require.Empty(t, u)
					}
					require.Equal(t, binds, commands.n.Load())
					require.Zero(t, s.p.sched.RuleEventsSubmitted())
					return
				}
				require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(frame)))
				require.NoError(t, s.peer.Close(websocket.StatusNormalClosure, ""))
				if !acked {
					require.Equal(t, wsHeldTool, string(readResponsesWSFrame(t, s.client)))
				}
				require.Equal(t, []string{frame, frame}, wsReadFrames(t, s.client, 2))
				readResponsesWSClose(t, s.client, websocket.StatusNormalClosure)
				require.Equal(t, binds, commands.n.Load(), "bind each distinct current ID once")
				route := contRouteID(t, domain.FormatOpenAIResponsesWS, "gpt-4o", domain.OpResponsesWS)
				bound, hit, err := s.p.cont.Lookup(t.Context(), 1, 10, route, contProtocolWS, "b")
				require.NoError(t, err)
				require.True(t, hit)
				require.EqualValues(t, 1, bound.AccountID)
				cost := int64(domain.DefaultWebSearchToolCallPriceMillis)
				if acked {
					cost = 0
				}
				_, e := finishWSStaticACK(t, s, cost, ResultSuccess)
				require.Empty(t, e)
			})
		}
	}
}

// Strings preceding an ID may be long or contain quoted selector lookalikes.
// The value skip must preserve the scalar key scanner's exact endpoint, even
// when the first quote follows a run of backslashes or there is no end quote.
func TestWSRoundACKValueBoundaries(t *testing.T) {
	const prefix = `{"type":"response.output_text.delta","delta":`
	for _, n := range []int{0, 1, 15, 16, 31, 32, 63, 64, 65, 64 << 10} {
		for slashes := range 9 {
			start := prefix + `"` + strings.Repeat("x", n) + strings.Repeat(`\`, slashes)
			for _, suffix := range []string{"", `"`, `"x","response_id":"b"}`} {
				frame := []byte(start + suffix)
				want := skipJSONString(frame, len(prefix))
				require.Equal(t, want, skipValue(frame, len(prefix)), "bytes=%d slashes=%d", n, slashes)
			}
		}
	}
	for _, raw := range []string{`"`, `"\`, `"\q",`, `"\u12`, "\"\xff\x00\n\"x", `"` + strings.Repeat(`\"`, 1<<16) + `"`} {
		f := []byte(prefix + raw)
		require.Equal(t, skipJSONString(f, len(prefix)), skipValue(f, len(prefix)))
	}
	// A large escaped decoy inside deeply nested values must not hide the
	// real selector after them (or its duplicate).
	inner := strings.Repeat("[", 512) + `{"response_id":"` + strings.Repeat(`\"`, 1<<15) + `"}` + strings.Repeat("]", 512)
	var fields [1][]byte
	frame := prefix + inner + `,"response_id":"b"`
	require.Empty(t, scanUniqueTopLevelKeys([]byte(frame+`}`), []string{"response_id"}, fields[:]))
	require.Equal(t, `"b"`, string(fields[0]))
	require.Equal(t, "response_id", scanUniqueTopLevelKeys([]byte(frame+`,"response_id":null}`), []string{"response_id"}, fields[:]))
}

func TestWSRoundACKLongNameAlloc(t *testing.T) {
	// Isolate the changed ID's materialization from the store I/O. A plain
	// long token needs one owned string, not another unquote buffer.
	ctx, p := t.Context(), &Proxy{}
	var ack wsContObservation
	ack.probe([]byte(`{"response_id":"` + strings.Repeat("a", 512) + `"}`))
	require.False(t, ack.invalid)
	require.NotEmpty(t, ack.longID)
	require.LessOrEqual(t, testing.AllocsPerRun(1000, func() {
		if p.bindWSID(ctx, contProtocolWS, &ack, 10) != nil {
			t.Fatal("unexpected bind failure")
		}
	}), 1.0)
}

func TestWSRoundACKLongIdentity(t *testing.T) {
	const stem = "abcdefghijklmnopqrstuvwxyz0123456789"
	for _, first := range []string{
		`{"type":"response.created","response":{"id":"` + stem + `b"}}`,
		`{"type":"response.output_text.delta","response_id":"` + stem + `\u0062"}`,
		`{"type":"response.created","response_id":null,"response":{"id":"` + stem + `\u0062"}}`,
	} {
		s, commands := startWSStaticACK(t, false, 0)
		s.reply(t, first)
		require.EqualValues(t, 1, commands.n.Load())
		s.reply(t, `{"type":"response.output_text.delta","response_id":"`+stem+`b","response":{"id":"`+stem+`\u0062"}}`)
		s.reply(t, string(roundWireCompleted(stem+"b", 0, 0)))
		require.NoError(t, s.peer.Close(websocket.StatusNormalClosure, ""))
		readResponsesWSClose(t, s.client, websocket.StatusNormalClosure)
		require.EqualValues(t, 1, commands.n.Load())
		route := contRouteID(t, domain.FormatOpenAIResponsesWS, "gpt-4o", domain.OpResponsesWS)
		_, hit, err := s.p.cont.Lookup(t.Context(), 1, 10, route, contProtocolWS, stem+"b")
		require.NoError(t, err)
		require.True(t, hit)
		u, e := finishWSStaticACK(t, s, 0, ResultSuccess)
		require.Len(t, u, 1)
		require.Empty(t, e)
	}
}

func wsACKDeltas() []struct {
	name, id string
	f        []byte
} {
	const longID = "abcdefghijklmnopqrstuvwxyz0123456789"
	const flat = `{"type":"response.output_text.delta","response_id":"rsp_1","delta":"`
	return []struct {
		name, id string
		f        []byte
	}{
		{"anonymous", "", []byte(codexWSContentDeltaFrame)},
		{"64KiB", "", benchFrame(64 << 10)},
		{"flat64KiB", "rsp_1", []byte(flat + strings.Repeat("x", (64<<10)-len(flat)-2) + `"}`)},
		{"item", "", []byte(`{"type":"response.output_text.delta","item_id":"msg_1","delta":"abc"}`)},
		{"named", "rsp_1", []byte(`{"type":"response.output_text.delta","response_id":"rsp_1","delta":"abc"}`)},
		{"escaped", "rsp_1", []byte(`{"type":"response.output_text.delta","response\u005fid":"rsp_\u0031","delta":"abc"}`)},
		{"long", longID, []byte(`{"type":"response.output_text.delta","response_id":"` + longID + `","delta":"abc"}`)},
	}
}

func TestWSRoundACKDeltaZeroAlloc(t *testing.T) {
	ctx, p, sel := t.Context(), &Proxy{}, selForWSReport()
	r := openWSRound(t, p, sel)
	for _, tc := range wsACKDeltas() {
		want, _ := wsDecodedID([]byte(tc.id))
		require.Zero(t, testing.AllocsPerRun(1000, func() {
			var ack wsContObservation
			if !r.observeWS(p, ctx, sel, sel.Model, 10, tc.f, &ack).business {
				t.Fatal("lost delta")
			}
			if !ack.checked {
				ack.probe(tc.f)
			}
			if ack.invalid || ack.id != want {
				t.Fatal("incorrect response ID")
			}
		}), tc.name)
	}
}

// Steady-state delta dispatch and binding checks, excluding I/O and a changed
// ID's Redis operation. The REST helper is the old static WS probe for comparison.
func BenchmarkWSRoundACK(b *testing.B) {
	ctx, p, sel := b.Context(), &Proxy{}, selForWSReport()
	r := openWSRound(b, p, sel)
	for _, tc := range wsACKDeltas() {
		want, _ := wsDecodedID([]byte(tc.id))
		b.Run("static/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				var ack wsContObservation
				if !r.observeWS(p, ctx, sel, sel.Model, 10, tc.f, &ack).business {
					b.Fatal("lost delta")
				}
				if !ack.checked {
					ack.probe(tc.f)
				}
				if ack.invalid || ack.id != want {
					b.Fatal("incorrect response ID")
				}
			}
		})
		b.Run("nil/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if !r.observeWS(p, ctx, sel, sel.Model, 10, tc.f, nil).business {
					b.Fatal("lost delta")
				}
			}
		})
		if tc.name != "escaped" { // old literal prefilter missed this selector
			b.Run("previous/"+tc.name, func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					if !r.observeWSFrame(p, ctx, sel, sel.Model, 10, tc.f) || contFrameID(tc.f) != tc.id {
						b.Fatal("incorrect response ID")
					}
				}
			})
		}
	}
}

func TestWSRoundACKFailureOnConflict(t *testing.T) {
	for _, tc := range []struct {
		name, blocked string
		health        int64
	}{
		{"declared", wsHeldError, 1},
		{"undelivered_item", wsToolB, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, commands := startWSStaticACK(t, true, 0)
			if tc.blocked == wsToolB {
				// A statusless legacy declaration releases a delta without settling.
				const legacy = `{"type":"error","error":{"message":"ambiguous"}}`
				require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(codexWSContentDeltaFrame)))
				require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(legacy)))
				require.Equal(t, []string{codexWSContentDeltaFrame, legacy}, wsReadFrames(t, s.client, 2))
			}
			require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(wsHeldTool)))
			require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(tc.blocked)))
			require.Equal(t, errContConflict.msg, gjson.GetBytes(readResponsesWSFrame(t, s.client), "error.message").Str)
			u, e := finishWSStaticACK(t, s, 0, ResultFailed)
			require.EqualValues(t, 1, commands.n.Load())
			require.Len(t, e, 1)
			require.EqualValues(t, tc.health, s.p.sched.RuleEventsSubmitted())
			if tc.blocked == wsToolB {
				require.Len(t, u, 1)
				require.Zero(t, u[0].CallCount)
				requireCommitState(t, e[0], CommitSentAmbiguous)
			} else {
				require.Empty(t, u)
				require.Equal(t, domain.Err429, e[0].ErrorType)
				requireCommitState(t, e[0], CommitUpstreamResponded)
			}
		})
	}
}

func TestWSRoundACKSuccessOnConflict(t *testing.T) {
	for _, tc := range []struct {
		terminal string
		cost     int64
	}{
		{`{"type":"response.completed","response":{"id":"b"}}`, domain.DefaultWebSearchToolCallPriceMillis},
		{`{"type":"response.incomplete","response":{"id":"b","output":[],"usage":{"input_tokens":3}}}`, 30},
	} {
		s, _ := startWSStaticACK(t, true, 0)
		require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(wsHeldTool)))
		require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(tc.terminal)))
		require.Equal(t, errContConflict.msg, gjson.GetBytes(readResponsesWSFrame(t, s.client), "error.message").Str)
		u, e := finishWSStaticACK(t, s, tc.cost, ResultFailed)
		require.Len(t, u, 1)
		require.Empty(t, e)
		require.Equal(t, tc.cost, u[0].Cost)
		requireCommitState(t, u[0], CommitResponseStarted)
		require.Zero(t, s.p.sched.RuleEventsSubmitted())
	}
}

func TestWSRoundContentContinuation(t *testing.T) {
	for _, typ := range []string{"response.output_text.delta", "response.output_text.done", "response.content_part.done", "response.output_item.done"} {
		for _, conflict := range []struct{ name, frame string }{{"error", `{"type":"error","response_id":"wrong","status":429}`}, {"completed", string(roundWireCompleted("wrong", 999, 0))}} {
			t.Run(typ+"/"+conflict.name, func(t *testing.T) {
				s := startWSRounds(t, credential.TypeSIWC)
				s.reply(t, string(roundWireCompleted("a", 3, 2)))
				s.create(t)
				s.reply(t, `{"type":"`+typ+`","response_id":"b","delta":"first"}`)
				s.reply(t, conflict.frame)
				send := func(frame string) {
					require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(frame)))
				}
				// A second known local refusal fences the preceding write without a read timeout.
				const fence = `{"model":"other","input":[]}`
				send(wsRoundCreate)
				send(fence)
				require.Equal(t, codexInvalidBodyMsg, gjson.GetBytes(readResponsesWSFrame(t, s.client), "error.message").Str)
				require.Equal(t, "Reconnect to change the model.", gjson.GetBytes(readResponsesWSFrame(t, s.client), "error.message").Str)
				s.reply(t, string(roundWireCompleted("b", 7, 4)))
				send(`{"model":"gpt-4o","previous_response_id":"wrong","input":[]}`)
				require.JSONEq(t, siwcNotFound, gjson.GetBytes(readResponsesWSFrame(t, s.client), "error").Raw)
				send(`{"model":"gpt-4o","previous_response_id":"b","input":[]}`)
				require.Equal(t, "b", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "previous_response_id").Str)
				s.reply(t, string(roundWireCompleted("c", 8, 5)))
				u, e := s.finish(t, ResultSuccess)
				require.Empty(t, e)
				require.Len(t, u, 3)
				for i, want := range []int64{5, 11, 13} {
					require.Equal(t, want, roundRowOf(t, u, i+1).TotalTokens)
				}
				require.Zero(t, s.p.sched.RuleEventsSubmitted())
			})
		}
	}
}

func wsFailureLog(t *testing.T, shape, text string) *domain.UsageLog {
	t.Helper()
	encoded, err := json.Marshal(text)
	require.NoError(t, err)
	frame := fmt.Sprintf(shape, encoded)
	ft := &fakeTransport{readQueue: []fakeRead{roundText(roundWireCreated("a")), roundText([]byte(frame)), roundCloseNormal()}}
	env, c, _ := newRoundBillingEnv(t, ft, []byte(wsRoundCreate), "")
	_ = readResponsesWSFrame(t, c)
	require.True(t, frame == string(readResponsesWSFrame(t, c)), "upstream bytes changed")
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	require.True(t, (<-env.out).handled)
	u, e := env.drain(t)
	require.Len(t, u, 1)
	require.Len(t, e, 1)
	require.Equal(t, u[0].RequestID, e[0].RequestID)
	require.EqualValues(t, 1, env.p.sched.RuleEventsSubmitted())
	require.NotNil(t, e[0].ErrorMessage)
	return e[0]
}

const wsNestedFailure = `{"type":"response.failed","response":{"id":"a","error":{"code":"usage_limit_reached","message":%s}}}`

func TestWSRoundFailureText(t *testing.T) {
	const key = "sk-upstream" // synthetic roundBillingProxyAt fixture
	for name, shape := range map[string]string{
		"nested": wsNestedFailure,
		"top":    `{"type":"error","status":429,"error":{"message":%s}}`,
		"legacy": `{"type":"error","error":{"message":%s}}`,
	} {
		for _, tc := range []struct{ name, text string }{
			{"cross_cap", strings.Repeat("界", domain.ErrMsgMaxLen-6) + key},
			{"short", "detail " + key}, {"nul", "a\x00b"}, {"ordinary", "upstream message"},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				l := wsFailureLog(t, shape, tc.text)
				msg := *l.ErrorMessage
				require.True(t, utf8.ValidString(msg) && utf8.RuneCountInString(msg) <= domain.ErrMsgMaxLen)
				require.False(t, strings.Contains(msg, key[:4]), "echoed key prefix in error log")
				require.False(t, strings.ContainsRune(msg, 0), "NUL in error log")
				switch tc.name {
				case "ordinary":
					require.Equal(t, tc.text, msg)
				case "short":
					require.True(t, msg == "detail [redacted]")
				case "nul":
					require.True(t, strings.HasPrefix(msg, "a") && strings.HasSuffix(msg, "b") && utf8.RuneCountInString(msg) == 3)
				case "cross_cap":
					require.Equal(t, domain.ErrMsgMaxLen, utf8.RuneCountInString(msg))
				}
				if name == "legacy" {
					require.Zero(t, l.StatusCode)
				} else {
					require.Equal(t, 429, l.StatusCode)
				}
			})
		}
	}
}

func TestWSRoundFailureTextPG(t *testing.T) {
	repos := modelsPGTestDB(t)
	bad := wsFailureLog(t, wsNestedFailure, "a\x00b")
	neighbor := wsFailureLog(t, wsNestedFailure, "safe neighbor")
	require.NoError(t, repos.ErrLogs.InsertBatch(t.Context(), []*domain.UsageLog{bad, neighbor}))
	rows, err := repos.ErrLogs.QueryErrLogs(t.Context(), repository.ErrLogQuery{Limit: 2})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for i, want := range []*domain.UsageLog{neighbor, bad} {
		require.Equal(t, want.RequestID, rows[i].RequestID)
		require.NotNil(t, rows[i].ErrorMessage)
		require.Equal(t, *want.ErrorMessage, *rows[i].ErrorMessage)
	}
}
