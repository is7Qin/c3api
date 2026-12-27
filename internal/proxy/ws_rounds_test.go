// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/risk"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/testsupport/racetest"
	"github.com/is7qin/c3api/internal/usage"
)

const (
	wsRoundCreate = `{"type":"response.create","model":"gpt-4o","input":"hi"}`
	wsRoundBad    = `{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"bad request"}}`
	wsRoundLimit  = `{"type":"error","status":429,"error":{"code":"rate_limit_exceeded","message":"slow down"}}`
)

// Drive both ends of a real native session. Wire delivery does not fence the
// concurrent upstream Write's verdict; handler exit fences both stores.
type wsRoundSession struct {
	*roundBillingEnv
	client, peer *websocket.Conn
	flow         *flowCapture
	done         <-chan struct{}
}

func startWSRounds(t *testing.T, cred credential.Type) *wsRoundSession {
	t.Helper()
	return startWSRoundsWithTransport(t, cred, nil)
}

func wsRoundUpstream(t *testing.T) (*httptest.Server, <-chan *websocket.Conn) {
	t.Helper()
	peers := make(chan *websocket.Conn, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := websocket.Accept(w, r, nil); err == nil {
			peers <- c
		}
	}))
	t.Cleanup(up.Close)
	return up, peers
}

func newWSRoundSession(t *testing.T, cred credential.Type, slots int) (*wsRoundSession, <-chan *websocket.Conn) {
	t.Helper()
	up, peers := wsRoundUpstream(t)
	ext := codexPATExt(10, "pat")
	if cred == credential.TypeCodexOAuth {
		ext = codexOAuthExt(10, "at", "rt")
	}
	if cred == credential.TypeSIWC {
		testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
		t.Cleanup(func() { testEgressRoundTripper = nil })
		ext = siwcGuardExt(10, "at", "rt")
	}
	logs, errs := &captureLogStore{}, &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, cred,
		map[int64]*domain.AccountExt{10: ext}, up.URL,
		map[string]domain.ModelMappingEntry{"gpt-4o": {MappedModel: "upstream-b", Mode: domain.ModelMappingModeExplicit}}, nil, logs,
		withCodexIdentitySlots(slots), func(tpl *domain.Template, _ *domain.Account, _ *scheduler.Config) {
			tpl.SupportedFormats = []domain.RequestFormat{domain.FormatOpenAIResponsesWS}
		})
	p.errlog = usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, FlushInterval: time.Hour}, errs, nil)
	_, flow := wireObserverHarness(t, p)
	return &wsRoundSession{roundBillingEnv: &roundBillingEnv{p: p, usage: logs, errs: errs}, flow: flow}, peers
}

func startWSRoundsWithTransport(t *testing.T, cred credential.Type, wrap func(wsRelayTransport) wsRelayTransport) *wsRoundSession {
	t.Helper()
	s, peers := newWSRoundSession(t, cred, 4)
	s.p.codexWSTransportWrap = wrap
	done := make(chan struct{})
	s.done = done
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		s.p.HandleResponsesWS(w, r)
	}))
	t.Cleanup(srv.Close)
	s.client = wsDialInbound(t, srv)
	t.Cleanup(func() { _ = s.client.CloseNow() })
	s.acceptFirst(t, peers)
	return s
}

func (s *wsRoundSession) acceptFirst(t *testing.T, peers <-chan *websocket.Conn) {
	t.Helper()
	select {
	case s.peer = <-peers:
		t.Cleanup(func() { _ = s.peer.CloseNow() })
	case <-time.After(5 * time.Second):
		t.Fatal("no upstream connection")
	}
	require.Equal(t, "upstream-b", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "model").Str)
}

func (s *wsRoundSession) create(t *testing.T) {
	t.Helper()
	require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(`{"model":"gpt-4o","input":[]}`)))
	f := readResponsesWSFrame(t, s.peer)
	require.Equal(t, "response.create", gjson.GetBytes(f, "type").Str)
	require.Equal(t, "upstream-b", gjson.GetBytes(f, "model").Str)
}

func (s *wsRoundSession) reply(t *testing.T, frame string) {
	t.Helper()
	require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(frame)))
	require.True(t, frame == string(readResponsesWSFrame(t, s.client)), "native WS frame changed")
}

func (s *wsRoundSession) waitIdleFailure(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		return s.p.errlog.Queued() == 1 && s.p.sched.RuleEventsSubmitted() == 1
	}, 5*time.Second, time.Millisecond, "settlement and health without another frame or close")
}

func (s *wsRoundSession) finish(t *testing.T, result AttemptResult) ([]*domain.UsageLog, []*domain.UsageLog) {
	t.Helper()
	if err := s.client.Close(websocket.StatusNormalClosure, ""); err == nil {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, _, err = s.peer.Read(ctx) // complete the upstream close handshake
		require.Error(t, err)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
	}
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not exit")
	}
	flow := s.flow.snapshot()
	require.Len(t, flow, 1)
	require.Equal(t, result, flow[0].Result)
	require.Zero(t, s.p.observationRejected.Load())
	ri, ok := s.p.sched.Runtime(10)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency)
	s.p.sched.FlushRules()
	return s.drain(t)
}

func TestAdmissionWSSIWCRounds(t *testing.T) {
	park := func(t *testing.T, first string, e *risk.Engine) (*wsRoundSession, <-chan *websocket.Conn, func()) {
		t.Helper()
		s, peers := newWSRoundSession(t, credential.TypeSIWC, 1)
		if e != nil {
			s.p.risk, s.p.bill = e, riskHooks(t)
		}
		f := &admissionFixture{Proxy: s.p}
		f.cfg.ConcurrencyWaitTimeout = 10 * time.Second
		f.waiting = admission.New(1)
		f.key("ck-1", 1)
		holder, _ := f.hold(t, domain.FormatOpenAIResponsesWS)
		s.client, s.done = f.openWS(t, first)
		require.Eventually(t, func() bool { return f.admission.account.Load() == 1 }, 2*time.Second, time.Millisecond)
		require.Empty(t, peers)
		return s, peers, holder.Handle.Release
	}
	t.Run("pending create", func(t *testing.T) {
		s, peers, release := park(t, wsRoundCreate, nil)
		const next = `{"model":"gpt-4o","previous_response_id":"a","input":[]}`
		require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(next)))
		release()
		s.acceptFirst(t, peers)
		// A terminal as the guarded first reply lets the SDK accept the pending
		// create. No created for b: only its actual write can open round two.
		s.reply(t, string(roundWireCompleted("a", 3, 2)))
		got := gjson.ParseBytes(readResponsesWSFrame(t, s.peer))
		require.Equal(t, "response.create", got.Get("type").Str)
		require.Equal(t, "upstream-b", got.Get("model").Str)
		require.Equal(t, "a", got.Get("previous_response_id").Str)
		s.reply(t, string(roundWireCompleted("b", 7, 4)))
		s.create(t) // normal Read resumes after the one pending message
		s.reply(t, string(roundWireCompleted("c", 8, 5)))
		ri, _ := s.p.sched.Runtime(10)
		require.EqualValues(t, 1, ri.Concurrency)
		u, e := s.finish(t, ResultSuccess)
		require.Empty(t, e)
		require.Len(t, u, 3)
		for i, tokens := range []int64{5, 11, 13} {
			require.Equal(t, tokens, roundRowOf(t, u, i+1).TotalTokens)
		}
		require.EqualValues(t, 1, s.p.admission.admitted.Load())
	})
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("marked before admission=%t", before), func(t *testing.T) {
			e := newGatewayRisk(t, "enforce")
			mark := func() {
				e.Observe(risk.Event{KeyID: 1, Session: "ws", Source: "conversation_id"})
				riskReady(t, e, "ws")
			}
			if before {
				mark()
			}
			s, peers, release := park(t, riskWSCreate, e)
			release()
			s.acceptFirst(t, peers)
			s.reply(t, riskCompleted("a"))
			if !before {
				mark()
			}
			s.create(t) // parked Reader receives the header only now
			s.reply(t, riskCompleted("b"))
			s.create(t)
			s.reply(t, riskCompleted("c"))
			rows, errs := s.finish(t, ResultSuccess)
			require.Empty(t, errs)
			require.Len(t, rows, 3)
			for i, want := range []bool{before, true, true} {
				checkRiskSplit(t, roundRowOf(t, rows, i+1), want)
			}
		})
	}
	t.Run("typed pre-dial rejection", func(t *testing.T) {
		s, peers, release := park(t, `{"type":"response.create","model":"gpt-4o",`+siwcStale+`}`, nil)
		release()
		require.JSONEq(t, `{"type":"error","status":400,"error":`+siwcNotFound+`}`, string(readResponsesWSFrame(t, s.client)))
		// Do not acknowledge a close: the idle admission reader must be joined.
		waitAdmissionWSDone(t, s.done)
		require.Empty(t, peers)
		require.Empty(t, s.flow.snapshot())
		require.Zero(t, s.p.sched.RuleEventsSubmitted())
		require.EqualValues(t, 1, s.p.admission.admitted.Load())
		require.Zero(t, s.p.Inflight())
		require.Zero(t, s.p.auth.InFlightUsers()[1])
		require.Zero(t, s.p.auth.gate.store.Load().keys[1].Load())
		ri, ok := s.p.sched.Runtime(10)
		require.True(t, ok)
		require.Zero(t, ri.Concurrency)
		u, e := s.drain(t)
		require.Empty(t, u)
		require.Len(t, e, 1)
		require.Equal(t, 400, e[0].StatusCode)
		require.NotNil(t, e[0].CommitState)
		require.Equal(t, "not_sent", *e[0].CommitState)
	})
}

func TestWSRoundOutcomes(t *testing.T) {
	for _, tc := range []struct {
		frame  string
		status int
		et     domain.ErrorType
	}{
		{wsRoundBad, 400, domain.Err4xx},
		{wsRoundLimit, 429, domain.Err429},
		{`{"type":"error","status":429,"error":{"message":"slow down"}}`, 429, domain.Err429},
	} {
		for _, created := range []bool{false, true} {
			for _, next := range []bool{false, true} {
				t.Run(fmt.Sprintf("%d/created=%t/next=%t", tc.status, created, next), func(t *testing.T) {
					testHealthSink.reset()
					hr := newHealthReadback(t)
					s := startWSRounds(t, credential.TypeSIWC)
					s.reply(t, string(roundWireCreated("a")))
					s.reply(t, string(roundWireCompleted("a", 3, 2)))
					s.create(t)
					if created {
						s.reply(t, string(roundWireCreated("b")))
					}
					s.reply(t, tc.frame)
					s.waitIdleFailure(t)
					require.Equal(t, 1, s.p.errlog.Queued(), "one failure while idle")
					s.p.sched.FlushRules()
					require.Equal(t, uint64(1), s.p.sched.RuleEventsSubmitted(), "failure before close")
					require.Empty(t, s.flow.snapshot(), "no premature connection observation")
					ri, ok := s.p.sched.Runtime(10)
					require.True(t, ok && ri.Concurrency == 1, "no early release")
					states := hr.statesFor(t, 10)
					if tc.status == 400 {
						require.Empty(t, states)
					} else {
						events := testHealthSink.eventsFor(10)
						require.Len(t, events, 1)
						require.Equal(t, rule.Kind429, events[0].kind)
						require.Len(t, states, 1)
						for key, state := range states {
							require.Equal(t, scheduler.StateRetryAfter, state)
							require.EqualValues(t, 30000, hr.h.View()[key].TTLms)
						}
					}
					want := ResultFailed
					wantUsage := 1
					if created {
						wantUsage++
					} // created is a delivered frame, error is not
					if next {
						s.create(t)
						s.reply(t, string(roundWireCompleted("c", 8, 5)))
						want, wantUsage = ResultSuccess, wantUsage+1
					}
					u, e := s.finish(t, want)
					require.Equal(t, uint64(1), s.p.sched.RuleEventsSubmitted())
					require.Len(t, u, wantUsage)
					require.Len(t, e, 1)
					a := roundRowOf(t, u, 1)
					require.Equal(t, int64(5), a.TotalTokens)
					require.Equal(t, a.RequestID+"#r2", e[0].RequestID)
					require.Equal(t, tc.status, e[0].StatusCode)
					require.Equal(t, tc.et, e[0].ErrorType)
					require.Zero(t, e[0].TotalTokens)
					require.Zero(t, e[0].Cost)
					if created {
						require.NotNil(t, e[0].TTFTMS)
						require.Equal(t, e[0].RequestID, roundRowOf(t, u, 2).RequestID)
						require.Equal(t, "sent_ambiguous", *e[0].CommitState)
					} else {
						require.Equal(t, "upstream_responded", *e[0].CommitState)
					}
					if next {
						c := roundRowOf(t, u, 3)
						require.Equal(t, a.RequestID+"#r3", c.RequestID)
						require.Equal(t, int64(13), c.TotalTokens)
						require.Equal(t, domain.ErrNone, c.ErrorType)
					}
				})
			}
		}
	}
}

func TestWSRoundInputRejection(t *testing.T) {
	t.Run("visible create with outstanding successor", func(t *testing.T) {
		s := startWSRounds(t, credential.TypeCodexPAT)
		s.reply(t, string(roundWireCreated("private-marker")))
		require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
		require.Equal(t, "response.create", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "type").Str)
		s.reply(t, rejectionFailed)
		s.waitIdleFailure(t)
		ri, ok := s.p.sched.Runtime(10)
		require.True(t, ok && ri.Concurrency == 1, "round failure released the connection lease")
		require.Empty(t, s.flow.snapshot())
		s.reply(t, rejectionFailed) // duplicate cannot take the successor's ticket
		s.reply(t, string(roundWireCompleted("b", 3, 2)))
		s.reply(t, rejectionFailed) // stale after success
		usage, errs := s.finish(t, ResultSuccess)
		require.Len(t, errs, 1)
		require.Equal(t, 400, errs[0].StatusCode)
		require.Equal(t, "sent_ambiguous", *errs[0].CommitState)
		require.Len(t, usage, 2)
		first := roundRowOf(t, usage, 1)
		require.Equal(t, errs[0].RequestID, first.RequestID)
		require.Zero(t, first.TotalTokens)
		require.Zero(t, first.CallCount)
		second := roundRowOf(t, usage, 2)
		require.Equal(t, first.RequestID+"#r2", second.RequestID)
		require.EqualValues(t, 5, second.TotalTokens)
		require.Equal(t, domain.ErrNone, second.ErrorType)
		require.EqualValues(t, 1, s.p.sched.RuleEventsSubmitted())
	})
	t.Run("SIWC pending write and interrupt", func(t *testing.T) {
		s, release := startWSRacedWrite(t, true)
		s.reply(t, rejectionFailed)
		require.Zero(t, s.p.errlog.Queued())
		require.Zero(t, s.p.sched.RuleEventsSubmitted())
		close(release)
		s.waitIdleFailure(t)
		const next = `{"model":"gpt-4o","previous_response_id":"a","input":[]}`
		require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(next)))
		require.Equal(t, "a", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "previous_response_id").Str)
		s.reply(t, string(roundWireCreated("c")))
		const interrupt = `{"type":"response.interrupt","response_id":"c","mode":"discard_partial_items"}`
		require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(interrupt)))
		require.True(t, string(readResponsesWSFrame(t, s.peer)) == interrupt)
		s.reply(t, `{"type":"response.interrupt.failed","response_id":"c","error":`+rejectionObject+`}`)
		s.reply(t, string(roundWireCompleted("c", 8, 5)))
		usage, errs := s.finish(t, ResultSuccess)
		require.Len(t, usage, 2)
		require.Len(t, errs, 1)
		require.Equal(t, roundRowOf(t, usage, 1).RequestID+"#r2", errs[0].RequestID)
		require.Equal(t, 400, errs[0].StatusCode)
		require.EqualValues(t, 13, roundRowOf(t, usage, 3).TotalTokens)
		require.EqualValues(t, 1, s.p.sched.RuleEventsSubmitted())
	})
}

func TestWSRoundCorrelation(t *testing.T) {
	s := startWSRounds(t, credential.TypeSIWC)
	s.reply(t, string(roundWireCreated("a")))
	s.reply(t, string(roundWireCompleted("a", 3, 2)))
	for _, bad := range []string{`{"model":"other","input":[]}`, `{"model":"gpt-4o",` + siwcStale + `}`} {
		require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(bad)))
		require.Equal(t, int64(400), gjson.GetBytes(readResponsesWSFrame(t, s.client), "status").Int())
		s.reply(t, wsRoundBad) // local refusal must not leave a ticket
	}
	s.create(t)
	for _, late := range []string{
		string(roundWireCreated("a")), string(roundWireCompleted("a", 999, 999)),
		`{"type":"response.failed","response_id":"a"}`,
		`{"type":"response.completed","response":{"usage":{"input_tokens":888}}}`,
		`{"type":"response.failed","response_id":7}`,
		`{"type":"response.failed","response":{"id":"different"},"response_id":"b"}`,
	} {
		s.reply(t, late)
	}
	// A duplicate ID makes this failure unsafe: don't release its bytes or claim the ticket.
	require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(`{"type":"response.failed","response":{"id":"wrong","id":"b"}}`)))
	s.reply(t, `{"type":"response.incomplete","response":{"id":"b","usage":{"input_tokens":7}}}`)
	s.create(t)
	s.reply(t, string(roundWireCreated("c")))
	s.reply(t, string(roundWireCreated("c")))
	s.reply(t, string(roundWireCompleted("wrong", 888, 777)))
	s.reply(t, `{"type":"error","response_id":"wrong","status":400}`)
	const interrupt = `{"type":"response.interrupt","response_id":"c","mode":"discard_partial_items"}`
	require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(interrupt)))
	require.Equal(t, interrupt, string(readResponsesWSFrame(t, s.peer)))
	s.reply(t, `{"type":"response.interrupt.failed","response_id":"c","error":{"message":"refused"}}`)
	s.reply(t, `{"type":"response.interrupt.accepted","response_id":"c"}`)
	s.reply(t, `{"type":"response.incomplete","response":{"id":"c","incomplete_details":{"reason":"interrupted"},"usage":{"input_tokens":9}}}`)
	s.reply(t, wsRoundBad) // no spare ticket from interrupt
	s.create(t)
	s.reply(t, string(roundWireCompleted("d", 4, 8)))
	u, e := s.finish(t, ResultSuccess)
	require.Empty(t, e)
	require.Len(t, u, 4)
	for i, tokens := range []int64{5, 7, 9, 12} {
		require.Equal(t, tokens, roundRowOf(t, u, i+1).TotalTokens)
	}
	require.Zero(t, s.p.sched.RuleEventsSubmitted())
}

func TestWSRoundBackendNormalizedCreate(t *testing.T) {
	for _, cred := range []credential.Type{credential.TypeCodexPAT, credential.TypeCodexOAuth} {
		t.Run(string(cred), func(t *testing.T) {
			s := startWSRounds(t, cred)
			s.reply(t, string(roundWireCreated("a")))
			const interrupt = `{"type":"response.interrupt","response_id":"a","mode":"discard_partial_items"}`
			require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(interrupt)))
			require.Equal(t, interrupt, string(readResponsesWSFrame(t, s.peer)))
			s.reply(t, string(roundWireCompleted("a", 3, 2)))
			s.reply(t, wsRoundBad) // no ticket for a real interrupt
			for _, f := range []string{
				`{"model":"gpt-4o"}`, `{"type":"custom.mid","model":"gpt-4o"}`,
				`{"type":"response.interrupt.accepted","model":"gpt-4o"}`,
				`{"type":"response.interrupt.failed","model":"gpt-4o"}`,
			} {
				require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(f)))
				require.Equal(t, "response.create", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "type").Str)
				s.reply(t, wsRoundBad)
			}
			u, e := s.finish(t, ResultFailed)
			require.Len(t, u, 1)
			require.Len(t, e, 4)
			for _, n := range []int{2, 3, 4, 5} {
				require.Equal(t, 400, roundRowOf(t, e, n).StatusCode)
			}
		})
	}
}

func TestStaticWSPreviousEgress(t *testing.T) {
	for _, how := range []string{"direct", "single", "multi with files"} {
		t.Run(how, func(t *testing.T) {
			var wrongWrites atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer c.CloseNow()
				for n := 0; ; n++ {
					typ, data, err := c.Read(t.Context())
					if err != nil {
						return
					}
					switch {
					case n == 0:
						data = []byte(`{"type":"response.completed","response":{"id":"resp_one","usage":{"input_tokens":1}}}`)
					case gjson.GetBytes(data, "input").Str == "second":
						data = []byte(`{"type":"response.completed","response":{"id":"resp_two","usage":{"input_tokens":1}}}`)
					case gjson.GetBytes(data, "reject").Bool():
						wrongWrites.Add(1)
					}
					if c.Write(t.Context(), typ, data) != nil {
						return
					}
				}
			}))
			t.Cleanup(up.Close)
			f, lines, hook := multiEgressRoute(t, up.URL, domain.FormatOpenAIResponsesWS, domain.FormatOpenAIResponses)
			a := f.accounts[0]
			var pin domain.EgressPin
			wrong := testEgressPin(a.Proxy)
			if how == "multi with files" {
				pin = testEgressPin(a.AdditionalProxies[0])
				f.cfg.FilesModel, f.cfg.FilesTemplateID = "gpt-4o", 1
				rec := fileRecordFor(t, a, "file-A")
				rec.Binding.Egress = pin
				require.NoError(t, f.cont.PublishFile(t.Context(), issuingOwner, rec))
				rec.ID, rec.Binding.Egress = "file-B", wrong
				require.NoError(t, f.cont.PublishFile(t.Context(), issuingOwner, rec))
			} else {
				a.AdditionalProxies, a.AdditionalProxyIDs = nil, nil
				if how == "direct" {
					a.Proxy, a.ProxyID = nil, nil
				}
				f.reload(t)
			}
			bindPreviousEgress(t, f, contProtocolWS, "resp_prev", pin)
			bindPreviousEgress(t, f, contProtocolWS, "wrong", wrong)
			c, _ := f.openWS(t, `{"type":"response.create",`+admissionFollowUp[1:])
			require.Equal(t, "resp_one", gjson.GetBytes(readResponsesWSFrame(t, c), "response.id").Str)
			check := func(frame string, status int, commands int64) {
				t.Helper()
				hook.n.Store(0)
				require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(frame)))
				got := readResponsesWSFrame(t, c)
				require.Zero(t, wrongWrites.Load(), frame)
				if status == 0 {
					require.JSONEq(t, frame, string(got))
				} else {
					requireFileWSError(t, got, status)
				}
				require.Equal(t, commands, hook.n.Load(), frame)
			}
			check(`{"type":"response.cancel","previous_response_id":"wrong"}`, 0, 0)
			check(`{"type":"response.create","metadata":{"previous_response_id":"wrong"}}`, 0, 0)
			check(`{"previous_response_id":"wrong","reject":true}`, 409, 1)
			check(`{"ty\u0070e":"response.\u0063reate","previous_\u0072esponse_id":"wrong","reject":true}`, 409, 1)
			check(`{"previous_response_id":"absent","reject":true}`, 410, 1)
			check(`{"previous_response_id":null,"reject":true}`, 400, 0)
			check(`{"previous_response_id":"resp_one","previous_response_id":"wrong","reject":true}`, 400, 0)
			check(`{"previous_response_id":"resp_one"}`, 0, 1)
			if how == "multi with files" {
				require.Len(t, lines[1].requested(), 1)
				check(`{"previous_response_id":null,"reject":true,`+fileInput[1:], 400, 0)
				check(`{"previous_response_id":"wrong","reject":true,`+fileInput[1:], 409, 2)
				check(`{"reject":true,`+strings.Replace(fileInput[1:], "file-A", "file-B", 1), 409, 1)
				check(`{"previous_response_id":"resp_one",`+fileInput[1:], 0, 2)
				a.AdditionalProxies[0].Enabled = false
				f.reload(t) // the open socket and later ACKs must keep their dispatch identity
			}
			require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(`{"type":"response.create","previous_response_id":"resp_one","input":"second"}`)))
			require.Equal(t, "resp_two", gjson.GetBytes(readResponsesWSFrame(t, c), "response.id").Str)
			for _, id := range []string{"resp_one", "resp_two"} {
				b, ok := contLookupBinding(t, f.cont, contProtocolWS, id)
				require.True(t, ok)
				require.Equal(t, pin, b.Egress)
			}
		})
	}
	t.Run("store unavailable and SDK bypass", func(t *testing.T) {
		mr, store, hook := contFixture(t)
		p := &Proxy{cont: store}
		ctx := context.WithValue(t.Context(), ctxKeyReqMeta{}, &reqMeta{meta: projectKey(activeKey(1, 1, 10))})
		ctx = context.WithValue(ctx, ctxKeyDispatch{}, &dispatchObservation{})
		frame := []byte(admissionFollowUp)
		mr.SetError("ERR unavailable")
		for _, provider := range []credential.Type{credential.TypeBPS, credential.TypeSIWC, credential.TypeCodexPAT} {
			require.Nil(t, p.checkWSFollowup(ctx, frame, provider, nil))
		}
		require.Zero(t, hook.n.Load())
		require.Same(t, errContUnavailable, p.checkWSFollowup(ctx, frame, credential.TypeAPIKey, nil))
		require.EqualValues(t, 1, hook.n.Load())
	})
}

func TestWSRoundStaticEscapedCreate(t *testing.T) {
	ft := &fakeTransport{replyAfterWrite: make(chan struct{}, 1), readQueue: []fakeRead{
		roundText(roundWireCompleted("a", 3, 2)), roundText([]byte(wsRoundBad)),
		roundText(roundWireCompleted("c", 8, 5)), roundCloseNormal(),
	}}
	env, c, _ := newRoundBillingEnv(t, ft, []byte(wsRoundCreate), "")
	require.Equal(t, roundWireCompleted("a", 3, 2), readResponsesWSFrame(t, c))
	for _, f := range []string{
		`{"ty` + string(byte(92)) + `u0070e":"response.create","model":"gpt-4o"}`,
		`{"type":"response` + string(byte(92)) + `u002ecreate","model":"gpt-4o"}`,
	} {
		require.False(t, isResponseCreateFrame([]byte(f)), "request_patch keeps its literal selector")
		require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(f)))
		_ = readResponsesWSFrame(t, c)
		ft.mu.Lock()
		wire := ft.writes[len(ft.writes)-1]
		ft.mu.Unlock()
		require.Equal(t, f, string(wire))
	}
	ft.replyAfterWrite <- struct{}{}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	require.True(t, (<-env.out).handled)
	u, e := env.drain(t)
	require.Len(t, e, 1)
	require.Equal(t, 400, roundRowOf(t, e, 2).StatusCode)
	require.Len(t, u, 2)
	require.EqualValues(t, 13, roundRowOf(t, u, 3).TotalTokens)
}

func TestWSRoundIDBoundary(t *testing.T) {
	for _, n := range []int{1, 31, 32, 33, 512} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			prefix := strings.Repeat("a", n-1)
			raw := []byte(`"` + prefix + `b"`)
			id, ok := wsID(raw)
			require.True(t, ok)
			escaped, ok := wsID(fmt.Appendf(nil, `"%s\u%04x"`, prefix, 'b'))
			require.True(t, ok)
			require.Equal(t, id, escaped)
			raw[n] = 'c'
			other, ok := wsID(raw)
			require.True(t, ok)
			require.NotEqual(t, id, other)
			require.Equal(t, id, escaped, "identity must not alias the source buffer")
			require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = wsID(raw) }))
		})
	}
	_, ok := wsFrameID([]byte(`"a"`), []byte(`"a\u0000"`))
	require.False(t, ok, "a trailing NUL is part of the ID")
	_, ok = wsFrameID([]byte(`"雪"`), fmt.Appendf(nil, `"\u%04x"`, '雪'))
	require.True(t, ok, "escaped and unescaped Unicode IDs must agree")
	for _, raw := range []string{`""`, `"\t "`, `"\ud800"`, `"a\x20"`, `false`, `"ok"1`, "\"\xff\""} {
		_, ok := wsID([]byte(raw))
		require.False(t, ok, "%q", raw)
	}
}

// Exercise the same envelope with escaped, colliding, malformed and truncated
// fields. The strict JSON path is authoritative even for fields we don't read.
func FuzzWSRoundLifecycleFields(f *testing.F) {
	f.Add(roundWireCreated("rsp_1"))
	f.Add(roundWireCompleted("rsp_1", 3, 2))
	f.Add(respToolCompletedFrame(respToolItemsOutput))
	f.Add(respToolCompletedFrame(`[{"type":"message","content":[{"type":"output_text","text":"hello","annotations":[]}]}]`))
	f.Add(respToolCompletedFrame(`[{"id":"a","id":"b"}]`))
	f.Add(respToolCompletedFrame(`[{"id":"a"},]`))
	for _, raw := range []string{
		`{"response_id":"a","response":{"id":"a","error":null,"usage":{"input_tokens":2},"output":[]},"item":{},"status":429}`,
		`{"response":{"id":"a","usage":{"n":1,"n":2}}}`,
		`{"response":{"id":"a","unread":{"a":0,"a":1}}}`,
		`{"response_id":"a","response":{"id":"b","usage":{"input_tokens":5}}}`,
		`{"response_id":"a","response":{"id":"a\u0000"}}`,
		`{"response":{"id":"a","id":"b"}}`,
		`{"abc":0,"abd":1,"response":{"id":"b"}}`,
		`{"response":{"id":null},"response_id":"b"}`,
		`{"response":{"id":"a","usage":{"a":0,"b":1}},"extra":true}`,
		`{"response":{"id":"a"} } garbage`,
		`{"a":"ok","b":00}`, `{"a":1,}`, `{"x":{},"y":{"a":"\x"}}`,
		"{\"response\":{\"id\":\"\xff\"}}",
	} {
		f.Add([]byte(raw))
	}
	f.Fuzz(func(t *testing.T, frame []byte) {
		want, valid := wsStrictLifecycleFields(frame)
		got, ok := wsLifecycleFields(frame)
		require.Equal(t, valid, ok)
		require.Equal(t, want, got)
	})
}

func TestWSRoundLifecycleFieldsZeroAllocs(t *testing.T) {
	for _, frame := range [][]byte{roundWireCreated("a"), []byte(responsesWSCompletedFrame), roundWireIncomplete("b", 7, 5)} {
		var valid bool
		allocs := testing.AllocsPerRun(100, func() { _, valid = wsLifecycleFields(frame) })
		require.True(t, valid)
		if !racetest.Enabled { // -race 随机丢弃 sync.Pool 中的 jsontext decoder。
			require.Zero(t, allocs)
		}
	}
}

const (
	wsPaidTool = `{"type":"web_search_call","id":"x","status":"completed"}`
	wsPaidA    = `{"type":"response.completed","response":{"id":"a","output":[` + wsPaidTool + `]}}`
	wsToolB    = `{"type":"response.output_item.done","response_id":"b","item":` + wsPaidTool + `}`
)

func TestWSRoundACKFailureDrainsConfirmedCreates(t *testing.T) {
	for _, acked := range []bool{false, true} {
		t.Run(fmt.Sprintf("acked=%t", acked), func(t *testing.T) {
			up, peers := wsRoundUpstream(t)
			p, logs, errs, quota, _ := roundBillingProxyAt(t, "", up.URL)
			env := &roundBillingEnv{p: p, usage: logs, errs: errs, quota: quota}
			p.bill.Resolver.(*fakePriceLookup).entries = toolBillingPrices(t)
			_, p.cont, _ = contFixture(t)
			route := contRouteID(t, domain.FormatOpenAIResponsesWS, "gpt-4o", domain.OpResponsesWS)
			_, err := p.cont.CreateOrRefresh(t.Context(), 1, 10, route, contProtocolWS, "b", 2, contFP(t, 2, "other"), 1)
			require.NoError(t, err)
			_, flow := wireObserverHarness(t, p)
			done := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				p.HandleResponsesWS(w, r)
			}))
			t.Cleanup(srv.Close)
			c := wsDialInbound(t, srv)
			defer c.CloseNow()
			var peer *websocket.Conn
			select {
			case peer = <-peers:
			case <-time.After(5 * time.Second):
				t.Fatal("no static upstream connection")
			}
			defer peer.CloseNow()
			_ = readResponsesWSFrame(t, peer)
			if acked {
				require.NoError(t, peer.Write(t.Context(), websocket.MessageText, []byte(wsPaidA)))
				require.Equal(t, wsPaidA, string(readResponsesWSFrame(t, c)))
			}
			for range 2 {
				require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
				require.Equal(t, wsRoundCreate, string(readResponsesWSFrame(t, peer)))
			}
			require.NoError(t, peer.Write(t.Context(), websocket.MessageText, []byte(wsToolB)))
			f := readResponsesWSFrame(t, c)
			require.Equal(t, "error", gjson.GetBytes(f, "type").Str)
			require.NotContains(t, string(f), "web_search_call")
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("ACK failure did not close the relay")
			}
			u, e := env.drain(t)
			var cost int64
			first := 1
			if acked {
				cost, first = domain.DefaultWebSearchToolCallPriceMillis, 2
				require.EqualValues(t, cost, roundRowOf(t, u, 1).Cost)
			}
			require.Equal(t, cost, env.consumed())
			require.Equal(t, cost, roundQuotaSum(quota))
			require.Len(t, u, first-1)
			require.Len(t, e, 4-first)
			for n := first; n <= 3; n++ {
				row := roundRowOf(t, e, n)
				requireCommitState(t, row, CommitUpstreamResponded)
				if n > first {
					require.Nil(t, row.TTFTMS)
					require.Zero(t, row.CallCount)
				}
			}
			require.Zero(t, p.sched.RuleEventsSubmitted())
			require.Zero(t, p.observationRejected.Load())
			got := flow.snapshot()
			require.Len(t, got, 1)
			require.Equal(t, ResultFailed, got[0].Result)
		})
	}
}

// Return an upstream frame already in hand after the real downstream reader
// reports disconnect. The relay's client.Write must fail deterministically.
type wsLateRead struct {
	fakeTransport
	late  []byte
	ready chan struct{}
}

func (tr *wsLateRead) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	if len(tr.readQueue) > 0 {
		return tr.fakeTransport.Read(ctx)
	}
	close(tr.ready)
	<-ctx.Done()
	return websocket.MessageText, tr.late, nil
}

func TestWSRoundDownstreamWriteFailure(t *testing.T) {
	for _, tc := range []struct{ name, first, late string }{
		{"first B frame", wsPaidA, wsToolB},
		{"pipelined A", `{"type":"response.output_item.done","response_id":"a","item":` + wsPaidTool + `}`, codexWSContentDeltaFrame},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &wsLateRead{late: []byte(tc.late), ready: make(chan struct{})}
			tr.replyAfterWrite = make(chan struct{}, 1)
			tr.readQueue = []fakeRead{roundText([]byte(tc.first))}
			env, c, _ := newRoundBillingEnv(t, tr, nil, "")
			env.p.bill.Resolver.(*fakePriceLookup).entries = toolBillingPrices(t)
			tr.replyAfterWrite <- struct{}{}
			require.Equal(t, tc.first, string(readResponsesWSFrame(t, c)))
			select {
			case <-tr.ready:
			case <-time.After(5 * time.Second):
				t.Fatal("first downstream write did not finish")
			}
			require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
			select {
			case <-tr.replyAfterWrite:
			case <-time.After(5 * time.Second):
				t.Fatal("create was not written")
			}
			// Reading a close frame closes the server socket before Read returns;
			// TCP EOF alone can still allow a successful buffered Write.
			require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
			select {
			case got := <-env.out:
				require.True(t, got.handled)
			case <-time.After(5 * time.Second):
				t.Fatal("relay did not exit")
			}
			u, e := env.drain(t)
			require.Len(t, u, 1)
			require.EqualValues(t, domain.DefaultWebSearchToolCallPriceMillis, roundRowOf(t, u, 1).Cost)
			require.EqualValues(t, domain.DefaultWebSearchToolCallPriceMillis, env.consumed())
			require.Equal(t, env.consumed(), roundQuotaSum(env.quota))
			b := roundRowOf(t, e, 2)
			require.Equal(t, 499, b.StatusCode)
			requireCommitState(t, b, CommitNotSent)
			if tc.late == wsToolB {
				require.Len(t, e, 1)
				require.NotNil(t, b.TTFTMS)
			} else {
				require.Len(t, e, 2)
				requireCommitState(t, roundRowOf(t, e, 1), CommitSentAmbiguous)
				require.Nil(t, b.TTFTMS)
			}
			require.Zero(t, env.p.sched.RuleEventsSubmitted())
		})
	}
}

func TestWSRoundStaleItemDoneDoesNotSettleNextCreate(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		created  bool
	}{
		{"late", `"response_id":"a"`, false},
		{"conflicting selectors", `"response_id":"b","response":{"id":"a"}`, false},
		{"wrong active", `"response_id":"wrong"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := `{"type":"response.output_item.done",` + tc.id + `,"item":` + wsPaidTool + `}`
			ft := &fakeTransport{replyAfterWrite: make(chan struct{}, 3)}
			ft.readQueue = []fakeRead{roundText([]byte(wsPaidA))}
			if tc.created {
				ft.readQueue = append(ft.readQueue, roundText(roundWireCreated("b")))
			}
			ft.readQueue = append(ft.readQueue, roundText([]byte(done)), roundText([]byte(wsRoundBad)), roundCloseNormal())
			env, c, _ := newRoundBillingEnv(t, ft, nil, "")
			env.p.bill.Resolver.(*fakePriceLookup).entries = toolBillingPrices(t)
			ft.replyAfterWrite <- struct{}{} // release the pre-read first request
			require.Equal(t, wsPaidA, string(readResponsesWSFrame(t, c)))
			require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
			if tc.created {
				require.Equal(t, roundWireCreated("b"), readResponsesWSFrame(t, c))
				ft.replyAfterWrite <- struct{}{}
			}
			require.Equal(t, done, string(readResponsesWSFrame(t, c)))
			ft.replyAfterWrite <- struct{}{}
			ft.replyAfterWrite <- struct{}{}
			require.Equal(t, wsRoundBad, string(readResponsesWSFrame(t, c)))
			readResponsesWSClose(t, c, websocket.StatusNormalClosure)
			require.True(t, (<-env.out).handled)
			u, e := env.drain(t)
			const price = domain.DefaultWebSearchToolCallPriceMillis
			require.EqualValues(t, price, env.consumed())
			require.EqualValues(t, price, roundQuotaSum(env.quota))
			a := roundRowOf(t, u, 1)
			require.EqualValues(t, price, a.Cost)
			require.EqualValues(t, 1, a.CallCount)
			require.Len(t, e, 1)
			require.Equal(t, a.RequestID+"#r2", e[0].RequestID)
			require.Equal(t, 400, e[0].StatusCode)
			require.Zero(t, e[0].CallCount)
			require.Zero(t, e[0].Cost)
			if tc.created {
				require.Len(t, u, 2)
				require.Equal(t, "sent_ambiguous", *e[0].CommitState)
			} else {
				require.Len(t, u, 1)
				require.Equal(t, "upstream_responded", *e[0].CommitState)
			}
		})
	}
}

func TestWSRoundIdentifiedContentCreditsCommittedRound(t *testing.T) {
	for _, content := range []string{
		`{"type":"response.output_text` + string(byte(92)) + `u002edelta","response_id":"b","delta":"x"}`,
		`{"type":"response.output_text.done","response_id":"b","text":"done"}`,
		`{"type":"response.content_part.done","response_id":"b","part":{"type":"output_text","text":"done"}}`,
	} {
		s := startWSRounds(t, credential.TypeSIWC)
		s.reply(t, string(roundWireCompleted("a", 1, 1)))
		s.create(t)
		s.reply(t, content)
		s.reply(t, `{"type":"error","response_id":"wrong","status":429}`)
		s.reply(t, wsRoundBad)
		u, e := s.finish(t, ResultFailed)
		require.Len(t, u, 2)
		require.Len(t, e, 1)
		require.Equal(t, roundRowOf(t, u, 2).RequestID, e[0].RequestID)
		require.Equal(t, 400, e[0].StatusCode)
		require.Equal(t, "sent_ambiguous", *e[0].CommitState)
		require.NotNil(t, e[0].TTFTMS)
		require.Zero(t, e[0].Cost)
	}
}

func TestWSRoundCancelledNormalUpstreamClose(t *testing.T) {
	s := startWSRounds(t, credential.TypeSIWC)
	s.reply(t, string(roundWireCompleted("a", 1, 1)))
	s.create(t)
	s.reply(t, `{"type":"response.cancelled","response_id":"b"}`)
	require.NoError(t, s.peer.Close(websocket.StatusNormalClosure, ""))
	require.Equal(t, websocket.StatusNormalClosure, wsReadCloseCode(t, s.client))
	u, e := s.finish(t, ResultClientCancel)
	require.Len(t, u, 1)
	require.Len(t, e, 1)
	require.Equal(t, u[0].RequestID+"#r2", e[0].RequestID)
	require.Equal(t, 499, e[0].StatusCode)
	require.Equal(t, domain.ErrAbort, e[0].ErrorType)
	require.Zero(t, s.p.sched.RuleEventsSubmitted())
}

// Hold the second Write's real SDK verdict. Both upstream sessions send the
// same unbound 429; only one actually received the second create.
type wsGatedWrite struct {
	wsRelayTransport
	started, release chan struct{}
	writes           int
}

func (w *wsGatedWrite) Write(ctx context.Context, typ websocket.MessageType, f []byte) error {
	err := w.wsRelayTransport.Write(ctx, typ, f)
	w.writes++
	if w.writes == 2 {
		close(w.started)
		select {
		case <-w.release:
		case <-ctx.Done():
		}
	}
	return err
}

func startWSRacedWrite(t *testing.T, sent bool) (*wsRoundSession, chan struct{}) {
	t.Helper()
	w := &wsGatedWrite{started: make(chan struct{}), release: make(chan struct{})}
	s := startWSRoundsWithTransport(t, credential.TypeSIWC, func(tr wsRelayTransport) wsRelayTransport {
		w.wsRelayTransport = tr
		return w
	})
	s.reply(t, string(roundWireCompleted("a", 1, 1)))
	if sent {
		s.create(t)
	} else {
		require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(`{"model":"gpt-4o",`+siwcStale+`}`)))
	}
	select {
	case <-w.started:
	case <-time.After(5 * time.Second):
		t.Fatal("write did not start")
	}
	return s, w.release
}

func TestWSRoundTakeoverNeedsConfirmedWrite(t *testing.T) {
	for _, tc := range []struct {
		name             string
		cred             credential.Type
		early, successor bool
	}{
		{"rejected", credential.TypeSIWC, false, false},
		{"rejected during terminal", credential.TypeSIWC, true, false},
		{"accepted", credential.TypeCodexPAT, true, false},
		{"rejected with independent successor", credential.TypeSIWC, true, true},
		{"accepted without another ticket", credential.TypeCodexPAT, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &wsGatedWrite{started: make(chan struct{}), release: make(chan struct{})}
			s := startWSRoundsWithTransport(t, tc.cred, func(tr wsRelayTransport) wsRelayTransport {
				w.wsRelayTransport = tr
				return w
			})
			s.reply(t, string(roundWireCreated("a")))
			accepted := tc.cred == credential.TypeCodexPAT
			require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
			if accepted {
				require.Equal(t, "response.create", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "type").Str)
			}
			select {
			case <-w.started:
			case <-time.After(5 * time.Second):
				t.Fatal("overlap did not reach SDK")
			}
			s.reply(t, string(roundWireCreated("b")))
			if tc.early {
				s.reply(t, string(roundWireCompleted("a", 3, 2)))
			}
			if tc.successor {
				// This created follows a's terminal, but cannot take over an open b.
				s.reply(t, string(roundWireCreated("c")))
				s.reply(t, string(roundWireCompleted("c", 10, 7)))
			}
			if accepted {
				s.reply(t, string(roundWireCompleted("b", 8, 5)))
			}
			require.Zero(t, s.p.sched.RuleEventsSubmitted(), "unconfirmed takeover penalized the account")
			require.Zero(t, s.p.errlog.Queued())
			close(w.release)
			if accepted {
				s.waitIdleFailure(t)
			} else {
				require.EqualValues(t, 400, gjson.GetBytes(readResponsesWSFrame(t, s.client), "status").Int())
			}
			if !tc.early {
				s.reply(t, string(roundWireCompleted("a", 3, 2)))
			}
			u, e := s.finish(t, ResultSuccess)
			if accepted {
				require.Len(t, u, 2)
				require.Len(t, e, 1)
				require.Equal(t, domain.ErrNetwork, roundRowOf(t, e, 1).ErrorType)
				require.Zero(t, roundRowOf(t, u, 1).TotalTokens)
				require.EqualValues(t, 13, roundRowOf(t, u, 2).TotalTokens)
				require.EqualValues(t, 1, s.p.sched.RuleEventsSubmitted())
			} else {
				require.Empty(t, e)
				if tc.successor {
					require.Len(t, u, 2)
					require.EqualValues(t, 17, roundRowOf(t, u, 2).TotalTokens)
				} else {
					require.Len(t, u, 1)
				}
				require.EqualValues(t, 5, roundRowOf(t, u, 1).TotalTokens)
				require.Zero(t, s.p.sched.RuleEventsSubmitted())
			}
		})
	}
}

func TestWSRoundSIWCLiveBaseSurvivesFailures(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancel), func(t *testing.T) {
			s := startWSRounds(t, credential.TypeSIWC)
			a := string(roundWireCompleted("a", 3, 2))
			s.reply(t, a)
			s.create(t)
			s.reply(t, string(roundWireCreated("b")))
			s.reply(t, wsRoundBad)
			last := 3
			if cancel {
				s.create(t)
				s.reply(t, string(roundWireCreated("b2")))
				s.reply(t, `{"type":"response.cancelled","response_id":"b2"}`)
				last++
			}
			const continuation = `{"model":"gpt-4o","previous_response_id":"a","input":[]}`
			require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(continuation)))
			require.Equal(t, "a", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "previous_response_id").Str)
			s.reply(t, a)
			if cancel {
				s.reply(t, string(roundWireCreated("c")))
			}
			s.reply(t, string(roundWireCompleted("c", 8, 5)))
			u, e := s.finish(t, ResultSuccess)
			require.Len(t, u, last)
			require.Len(t, e, last-2)
			require.EqualValues(t, 5, roundRowOf(t, u, 1).TotalTokens)
			require.EqualValues(t, 13, roundRowOf(t, u, last).TotalTokens)
			require.EqualValues(t, 1, s.p.sched.RuleEventsSubmitted())
		})
	}
	t.Run("independent created is not a continuation base", func(t *testing.T) {
		s := startWSRounds(t, credential.TypeSIWC)
		s.reply(t, string(roundWireCompleted("a", 3, 2)))
		s.reply(t, string(roundWireCreated("extra")))
		s.reply(t, string(roundWireCompleted("extra", 1, 1)))
		require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(`{"model":"gpt-4o","previous_response_id":"a","input":[]}`)))
		require.Equal(t, "a", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "previous_response_id").Str)
		s.reply(t, string(roundWireCompleted("a", 3, 2)))
		s.reply(t, string(roundWireCompleted("c", 8, 5)))
		u, e := s.finish(t, ResultSuccess)
		require.Empty(t, e)
		require.Len(t, u, 3)
		require.EqualValues(t, 13, roundRowOf(t, u, 3).TotalTokens)
	})
	t.Run("early handoff", func(t *testing.T) {
		s, release := startWSRacedWrite(t, true)
		s.reply(t, `{"type":"error","response_id":"b","status":400}`)
		s.reply(t, `{"type":"response.created","response":{}}`)
		close(release)
		s.waitIdleFailure(t)
		s.reply(t, string(roundWireCompleted("a", 1, 1)))
		s.reply(t, string(roundWireCompleted("c", 8, 5)))
		u, e := s.finish(t, ResultSuccess)
		require.Len(t, u, 2)
		require.Len(t, e, 1)
		require.EqualValues(t, 13, roundRowOf(t, u, 3).TotalTokens)
	})
}

func TestWSRoundWriteRejectAndEarlyReply(t *testing.T) {
	for _, lead := range []struct {
		name, frame string
		delivered   bool
		calls       int64
	}{
		{"direct", "", false, 0},
		{"delta", `{"type":"response.output_text.delta","delta":"text"}`, true, 0},
		{"stale delta", `{"type":"response.output_text.delta","response_id":"a","delta":"old"}`, false, 0},
		{"item", `{"type":"response.output_item.done","item":{"type":"web_search_call","id":"x"}}`, true, 1},
	} {
		for _, sent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/sent=%t", lead.name, sent), func(t *testing.T) {
				s, release := startWSRacedWrite(t, sent)
				if lead.frame != "" {
					s.reply(t, lead.frame)
				}
				s.reply(t, wsRoundLimit)
				s.reply(t, `{"type":"response.interrupt.accepted","response_id":"a"}`) // keep reading before Write returns
				require.Zero(t, s.p.sched.RuleEventsSubmitted())
				require.Zero(t, s.p.errlog.Queued())
				close(release)
				if sent {
					s.waitIdleFailure(t)
					require.Equal(t, uint64(1), s.p.sched.RuleEventsSubmitted())
					u, e := s.finish(t, ResultFailed)
					require.Len(t, e, 1)
					require.Equal(t, roundRowOf(t, u, 1).RequestID+"#r2", e[0].RequestID)
					require.Equal(t, 429, e[0].StatusCode)
					require.Equal(t, lead.calls, e[0].CallCount)
					if lead.delivered {
						require.Len(t, u, 2)
						require.Equal(t, "sent_ambiguous", *e[0].CommitState)
						require.NotNil(t, e[0].TTFTMS)
					} else {
						require.Len(t, u, 1)
						require.Equal(t, "upstream_responded", *e[0].CommitState)
					}
					return
				}
				require.JSONEq(t, siwcNotFound, gjson.GetBytes(readResponsesWSFrame(t, s.client), "error").Raw)
				s.create(t)
				s.reply(t, string(roundWireCompleted("b", 2, 3)))
				u, e := s.finish(t, ResultSuccess)
				require.Empty(t, e)
				require.Len(t, u, 2)
				require.Equal(t, int64(5), roundRowOf(t, u, 2).TotalTokens)
				require.Zero(t, s.p.sched.RuleEventsSubmitted())
			})
		}
	}
}

func TestWSRoundIndependentCreatedBeforeVerdict(t *testing.T) {
	for _, tc := range []struct {
		name, first string
		rejected    bool
	}{
		{"completed", string(roundWireCompleted("b", 2, 3)), false},
		{"failure", wsRoundLimit, false},
		{"local rejection", wsRoundLimit, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, release := startWSRacedWrite(t, !tc.rejected)
			s.reply(t, tc.first)
			s.reply(t, string(roundWireCreated("c")))
			s.reply(t, string(roundWireCompleted("c", 8, 5)))
			require.Zero(t, s.p.sched.RuleEventsSubmitted())
			close(release)
			last := 3
			if tc.rejected {
				require.JSONEq(t, siwcNotFound, gjson.GetBytes(readResponsesWSFrame(t, s.client), "error").Raw)
				last = 2
			} else if tc.first == wsRoundLimit {
				s.waitIdleFailure(t)
			}
			u, e := s.finish(t, ResultSuccess)
			require.Equal(t, int64(2), roundRowOf(t, u, 1).TotalTokens)
			require.Equal(t, int64(13), roundRowOf(t, u, last).TotalTokens)
			if !tc.rejected && tc.first == wsRoundLimit {
				require.Len(t, u, 2)
				require.Len(t, e, 1)
				require.Equal(t, 429, roundRowOf(t, e, 2).StatusCode)
				require.Equal(t, uint64(1), s.p.sched.RuleEventsSubmitted())
			} else {
				require.Len(t, u, last)
				require.Empty(t, e)
				require.Zero(t, s.p.sched.RuleEventsSubmitted())
				if !tc.rejected {
					require.Equal(t, int64(5), roundRowOf(t, u, 2).TotalTokens)
				}
			}
		})
	}
}

func TestWSRoundAnonymousSuccessorRejectsConfirmedID(t *testing.T) {
	for _, stale := range []struct{ name, frame string }{
		{"completed", string(roundWireCompleted("a", 1, 1))},
		{"item", `{"type":"response.output_item.done","response_id":"a","item":{"type":"web_search_call","id":"x"}}`},
		{"failed", `{"type":"response.failed","response":{"id":"a"},"status":429}`},
		{"created", string(roundWireCreated("a"))},
	} {
		t.Run(stale.name, func(t *testing.T) {
			s, release := startWSRacedWrite(t, false)
			s.reply(t, string(roundWireCompleted("b", 4, 1)))
			s.reply(t, `{"type":"response.created","response":{}}`)
			s.reply(t, stale.frame)
			s.reply(t, string(roundWireCompleted("c", 8, 5)))
			close(release)
			require.JSONEq(t, siwcNotFound, gjson.GetBytes(readResponsesWSFrame(t, s.client), "error").Raw)
			u, e := s.finish(t, ResultSuccess)
			require.Empty(t, e)
			require.Len(t, u, 2)
			require.Equal(t, int64(2), roundRowOf(t, u, 1).TotalTokens)
			c := roundRowOf(t, u, 2)
			require.Equal(t, int64(13), c.TotalTokens)
			require.Zero(t, c.CallCount)
			require.Zero(t, s.p.sched.RuleEventsSubmitted())
		})
	}
}

func TestWSRoundIndependentCreatedOverflow(t *testing.T) {
	for _, mode := range []string{"accepted", "withdrawn", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			p, logs, errs, _, _ := roundBillingProxy(t, "")
			sel, err := p.sched.Select(10, domain.FormatOpenAIResponsesWS, "gpt-4o")
			require.NoError(t, err)
			t.Cleanup(sel.HandleOrDetached().Release)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				r := newRound("ws", time.Now())
				observe := func(f []byte) bool { return r.observeWSFrame(p, ctx, sel, "gpt-4o", 10, f) }
				require.True(t, observe(roundWireCompleted("a", 1, 1)))
				tr := &firstWriteFailTransport{}
				if mode == "withdrawn" {
					tr.err = io.ErrClosedPipe
				}
				w := &wsGatedWrite{wsRelayTransport: tr, writes: 1, started: make(chan struct{}), release: make(chan struct{})}
				writeCtx, stopWrite := context.WithCancel(t.Context()) // cancellation can precede the verdict
				defer stopWrite()
				done := make(chan error, 1)
				go func() { done <- r.ws.creates.write(writeCtx, w, websocket.MessageText, nil, 0, nil) }()
				<-w.started
				require.True(t, observe(roundWireCompleted("b", 2, 3)))
				require.True(t, observe(roundWireCreated("c")))
				require.True(t, observe(roundWireCompleted("c", 8, 5)))
				require.False(t, observe(roundWireCreated("c")), "duplicates never wait")
				got := make(chan bool, 1)
				go func() { got <- observe(roundWireCreated("a")) }()
				synctest.Wait()
				require.Len(t, got, 1, "the last confirmed ID must not trigger overflow backpressure")
				require.False(t, <-got)
				go func() { got <- observe(roundWireCreated("d")) }()
				synctest.Wait()
				require.Empty(t, got, "a second successor must wait, not disappear")
				if mode == "cancelled" {
					cancel()
					require.False(t, <-got)
					return
				}
				close(w.release)
				require.ErrorIs(t, <-done, tr.err)
				require.True(t, <-got)
				require.True(t, observe(roundWireCompleted("d", 10, 7)))
			})
			u, e := (&roundBillingEnv{p: p, usage: logs, errs: errs}).drain(t)
			require.Empty(t, e)
			if mode != "cancelled" {
				want := []int64{2, 5, 13, 17}
				if mode == "withdrawn" {
					want = []int64{2, 13, 17}
				}
				require.Len(t, u, len(want))
				for i, tokens := range want {
					require.Equal(t, tokens, roundRowOf(t, u, i+1).TotalTokens)
				}
			}
		})
	}
}

func TestWSRoundFirstDeltaOnlyBindsFreshID(t *testing.T) {
	s := startWSRounds(t, credential.TypeSIWC)
	s.reply(t, string(roundWireCompleted("a", 1, 1)))
	s.create(t)
	for _, fields := range []string{
		`"response_id":"a"`, `"response":{"id":"a"}`,
		`"response_id":"wrong","response":{"id":"b"}`,
		`"response_id":"wrong","response_id":"b"`, `"response_id":7`,
	} {
		s.reply(t, `{"type":"response.output_text.delta","delta":"old",`+fields+`}`)
	}
	s.reply(t, `{"type":"response.output_text.delta","delta":"first","response_id":"b"}`)
	s.reply(t, `{"type":"error","response_id":"wrong","status":429}`)
	s.reply(t, wsRoundBad)
	u, e := s.finish(t, ResultFailed)
	require.Len(t, u, 2)
	require.Len(t, e, 1)
	require.Equal(t, 400, e[0].StatusCode)
	require.Equal(t, "sent_ambiguous", *e[0].CommitState)
	require.Equal(t, roundRowOf(t, u, 2).RequestID, e[0].RequestID)
}

func TestWSRoundConfirmedDeltaDoesNotWaitForWriter(t *testing.T) {
	r := newRound("ws", time.Time{})
	r.state = RoundCompletedWithUsage
	r.ws.active, _ = wsID([]byte(`"a"`))
	c := r.ws.creates
	require.NoError(t, c.write(t.Context(), &fakeTransport{}, websocket.MessageText, []byte(wsRoundCreate), 0, nil))
	c.mu.Lock()
	defer c.mu.Unlock()
	got := make(chan bool, 1)
	go func() {
		got <- r.observeWSFrame(nil, t.Context(), nil, "", 0, []byte(`{"type":"response.output_text.delta","delta":"first"}`))
	}()
	select {
	case delivered := <-got:
		require.True(t, delivered)
		require.Equal(t, 2, r.index)
	case <-time.After(2 * time.Second):
		t.Fatal("a confirmed ticket waited on the writer lock")
	}
}

// Follow the relay's same-model SIWC client loop, including ticket publication.
func (r *round) writeNextWSCreate(ctx context.Context, up wsRelayTransport, sel *api.Selection, frame []byte) error {
	if create, msg := siwcClientCreate(frame, sel.Model); !create || msg != "" {
		return fmt.Errorf("expected SIWC create, got %q", msg)
	}
	return r.ws.creates.write(ctx, up, websocket.MessageText, wsFirstFrameForSel(frame, sel, sel.Model), 0, nil)
}

func TestWSRoundFirstDeltaZeroAlloc(t *testing.T) {
	ctx, p, sel := t.Context(), &Proxy{}, selForWSReport()
	sel.CredentialType = credential.TypeSIWC
	r := newRound("ws", time.Now())
	require.True(t, r.observeWSFrame(p, ctx, sel, sel.Model, 10, roundWireCompleted("a", 3, 4)))
	require.True(t, r.billingSettled)
	prior := *r
	create, up := []byte(wsRoundCreate), &firstWriteFailTransport{}
	for _, tc := range []struct {
		name, frame string
		named       bool
	}{
		{"anonymous", codexWSContentDeltaFrame, false},
		{"named", `{"type":"response.output_text.delta","response_id":"b","delta":"hi"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := []byte(tc.frame)
			require.Zero(t, testing.AllocsPerRun(1000, func() {
				*r = prior
				up.failed.Store(false) // no-op Write, no per-frame capture
				if err := r.writeNextWSCreate(ctx, up, sel, create); err != nil {
					t.Fatal(err)
				}
				if !r.observeWSFrame(p, ctx, sel, sel.Model, 10, frame) || r.index != 2 || r.state != RoundOpen || r.billingSettled {
					t.Fatal("first delta did not open the confirmed second round")
				}
			}))
			require.Equal(t, tc.named, r.ws.active != (wsResponseID{}))
		})
	}
}

// Seed committed writes outside the timer so this measures only the no-created
// first-delta transition, not client writes or subsequent open-round deltas.
func BenchmarkWSRoundFirstDelta(b *testing.B) {
	for _, tc := range []struct{ name, frame string }{
		{"anonymous", `{"type":"response.output_text.delta","delta":"first"}`},
		{"named", `{"type":"response.output_text.delta","response_id":"b","delta":"first"}`},
	} {
		b.Run(tc.name, func(b *testing.B) {
			r := newRound("ws", time.Time{})
			old, _ := wsID([]byte(`"a"`))
			frame := []byte(tc.frame)
			ctx := b.Context()
			ft := &firstWriteFailTransport{} // first Write with a nil error is a no-op
			for range b.N {
				ft.failed.Store(false)
				if err := r.ws.creates.write(ctx, ft, websocket.MessageText, nil, 0, nil); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				r.state, r.ws.active = RoundCompletedWithUsage, old
				if !r.observeWSFrame(nil, ctx, nil, "", 0, frame) {
					b.Fatal("confirmed first delta lost")
				}
			}
		})
	}
}

func TestWSRoundMalformedLifecycle(t *testing.T) {
	for _, tc := range []struct{ name, bad string }{
		{"truncated failure", `{"type":"response.failed","response":{"id":"noise"},"status":429`},
		{"truncated created", `{"type":"response.created","response":{"id":"noise"}`},
		{"trailing garbage", `{"type":"response.completed","response":{"id":"noise","usage":{"input_tokens":999}}} garbage`},
		{"duplicate nested name", `{"type":"response.completed","response":{"id":"noise","usage":{"input_tokens":999,"input_tokens":998}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := startWSRounds(t, credential.TypeSIWC)
			s.reply(t, string(roundWireCompleted("a", 1, 1)))
			s.create(t)
			if tc.name == "truncated failure" {
				require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, []byte(tc.bad)))
			} else {
				s.reply(t, tc.bad)
			}
			s.reply(t, string(roundWireCompleted("b", 2, 3)))
			u, e := s.finish(t, ResultSuccess)
			require.Empty(t, e)
			require.Len(t, u, 2)
			require.Equal(t, int64(5), roundRowOf(t, u, 2).TotalTokens)
			require.Zero(t, s.p.sched.RuleEventsSubmitted())
		})
	}
}

func TestWSRoundEscapedSelectors(t *testing.T) {
	s := startWSRounds(t, credential.TypeSIWC)
	s.reply(t, `{"\u0074ype":"response.created","response":{"\u0069d":"a"}}`)
	s.reply(t, `{"\u0074ype":"response\u002ecompleted","response":{"usage":{"input_tokens":2}}}`)
	s.create(t)
	s.reply(t, `{"\u0074ype":"response.failed","response_\u0069d":"\u0061","status":429}`)
	s.reply(t, `{"\u0074ype":"response\u002ecompleted","res\u0070onse":{"id":"b","us\u0061ge":{"output_tokens":7},"out\u0070ut":[{"type":"web_search_call","id":"x"}]}}`)
	s.reply(t, wsRoundBad)
	u, e := s.finish(t, ResultSuccess)
	require.Empty(t, e)
	require.Len(t, u, 2)
	require.Equal(t, int64(2), roundRowOf(t, u, 1).InputTokens)
	require.Equal(t, int64(7), roundRowOf(t, u, 2).OutputTokens)
	require.EqualValues(t, 1, roundRowOf(t, u, 2).CallCount)
	require.Zero(t, s.p.sched.RuleEventsSubmitted())
}

func TestWSRoundProtocolPrelude(t *testing.T) {
	for _, frame := range []string{protocolMetadataFrame, protocolTimingFrame} {
		name := gjson.Get(frame, "type").Str
		for _, mixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mixed=%t", name, mixed), func(t *testing.T) {
				testHealthSink.reset()
				s := startWSRounds(t, credential.TypeSIWC)
				if mixed {
					s.reply(t, `{"type":"`+name+`","error":{"message":"synthetic","code":"usage_limit_reached"}}`)
				} else {
					s.reply(t, frame)
					s.reply(t, wsRoundLimit)
				}
				s.waitIdleFailure(t)
				u, errs := s.finish(t, ResultFailed)
				require.Empty(t, u)
				require.Len(t, errs, 1)
				require.Equal(t, 429, errs[0].StatusCode)
				requireCommitState(t, errs[0], CommitUpstreamResponded)
				require.Nil(t, errs[0].TTFTMS)
			})
		}
	}
	t.Run("successor ticket", func(t *testing.T) {
		ctx, p, sel := t.Context(), &Proxy{}, selForWSReport()
		sel.CredentialType = credential.TypeSIWC
		r := newRound("ws", time.Time{})
		require.True(t, r.observeWSFrame(p, ctx, sel, sel.Model, 10, roundWireCompleted("a", 1, 1)))
		require.NoError(t, r.writeNextWSCreate(ctx, &fakeTransport{}, sel, []byte(wsRoundCreate)))
		for _, frame := range []string{protocolMetadataFrame, protocolTimingFrame} {
			require.False(t, r.observeWSFrame(p, ctx, sel, sel.Model, 10, []byte(frame)))
			require.Equal(t, 1, r.index)
		}
		require.True(t, r.observeWSFrame(p, ctx, sel, sel.Model, 10, roundWireCompleted("b", 2, 3)))
		require.Equal(t, 2, r.index)
	})
}

func TestWSRoundDeliveredError(t *testing.T) {
	s := startWSRounds(t, credential.TypeSIWC)
	s.reply(t, string(roundWireCompleted("a", 3, 2)))
	s.create(t)
	s.reply(t, `{"type":"response.output_text.delta","delta":"hi"}`)
	s.reply(t, wsRoundBad)
	s.reply(t, wsRoundLimit)
	s.reply(t, string(roundWireCompleted("ignored", 100, 200)))
	u, e := s.finish(t, ResultFailed)
	require.Len(t, u, 2)
	require.Len(t, e, 1)
	require.Equal(t, 400, e[0].StatusCode)
	require.Equal(t, roundRowOf(t, u, 2).RequestID, e[0].RequestID)
	require.Equal(t, "sent_ambiguous", *e[0].CommitState)
	require.Equal(t, uint64(1), s.p.sched.RuleEventsSubmitted())
}

func TestWSRoundLargeFailureDeclaration(t *testing.T) {
	msg := strings.Repeat("x", 4100)
	for _, tc := range []struct {
		name, frame string
		status      int
	}{
		{"code", `{"type":"error","status":429,"error":{"message":"` + msg + `","code":"rate_limit_exceeded"}}`, 429},
		{"nested code", `{"type":"response.failed","status":400,"response":{"error":{"code":"too_many_requests","message":"` + msg + `"}}}`, 429},
		{"top-level code", `{"type":"error","status":500,"code":"context_length_exceeded","message":"` + msg + `"}`, 400},
		{"ordinary", `{"type":"error","status":429,"error":{"code":"rate_limit_exceeded","message":"` + msg + `"}}`, 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testHealthSink.reset()
			s := startWSRounds(t, credential.TypeSIWC)
			s.reply(t, string(roundWireCompleted("a", 3, 2)))
			s.create(t)
			s.reply(t, tc.frame)
			s.waitIdleFailure(t)
			u, e := s.finish(t, ResultFailed)
			require.Len(t, u, 1)
			require.Len(t, e, 1)
			require.Equal(t, tc.status, e[0].StatusCode)
			require.Nil(t, e[0].TTFTMS)
			require.EqualValues(t, 1, s.p.sched.RuleEventsSubmitted())
			if tc.status == 429 {
				events := testHealthSink.eventsFor(10)
				require.Len(t, events, 1)
			}
		})
	}
}

func TestWSRoundDirectTerminalTiming(t *testing.T) {
	s, release := startWSRacedWrite(t, true)
	s.reply(t, string(roundWireCompleted("b", 3, 2)))
	close(release)
	u, e := s.finish(t, ResultSuccess)
	require.Empty(t, e)
	require.Len(t, u, 2)
	for _, n := range []int{1, 2} {
		require.NotNil(t, roundRowOf(t, u, n).TTFTMS, "round %d", n)
	}
}

func TestWSRoundFailures(t *testing.T) {
	s := startWSRounds(t, credential.TypeSIWC)
	cases := []struct {
		frame  string
		status int
		et     domain.ErrorType
	}{
		{`{"type":"response.failed","status":500,"response":{"id":"a","error":{"code":"context_length_exceeded","message":"too long"},"usage":{"output_tokens":999}}}`, 400, domain.Err4xx},
		{`{"type":"error","response_id":null,"status":400,"error":{"code":"rate_limit_error"}}`, 429, domain.Err429},
		{`{"type":"response.failed","status":422,"response":{"id":null,"error":{"message":"failed"}}}`, 422, domain.Err4xx},
		{`{"type":"error","status":"401"}`, 0, domain.Err5xx},
		{`{"type":"error","status":400.5}`, 0, domain.Err5xx},
		{`{"type":"error","status":600}`, 0, domain.Err5xx},
		{`{"type":"error","status":399}`, 0, domain.Err5xx},
		{`{"type":"error","error":{"type":"invalid_request_error"}}`, 0, domain.Err5xx},
		{`{"type":"response.failed","status":422,"response":{"error":` + rejectionObject + `}}`, 422, domain.Err4xx},
		{`{"type":"response.rejected","response":{"id":"reject"},"status":400}`, 400, domain.Err4xx},
	}
	for i, tc := range cases {
		if i > 0 {
			s.create(t)
		}
		s.reply(t, tc.frame)
	}
	s.create(t)
	s.reply(t, `{"type":"response.cancelled","response":{"id":"cancel"}}`)
	u, e := s.finish(t, ResultClientCancel)
	require.Empty(t, u)
	require.Len(t, e, len(cases)+1)
	for i, tc := range cases {
		row := roundRowOf(t, e, i+1)
		require.Equal(t, tc.status, row.StatusCode, "round %d", i+1)
		require.Equal(t, tc.et, row.ErrorType, "round %d", i+1)
		require.Zero(t, row.TotalTokens)
	}
	require.Equal(t, 499, roundRowOf(t, e, len(cases)+1).StatusCode)
	require.Equal(t, uint64(len(cases)), s.p.sched.RuleEventsSubmitted())
}

func TestWSRoundMissingReply(t *testing.T) {
	for _, tc := range []struct {
		name  string
		close websocket.StatusCode
		et    domain.ErrorType
	}{
		{"client", 0, domain.ErrAbort}, {"normal", 1000, domain.ErrNetwork},
		{"error", 1011, domain.ErrNetwork}, {"eof", -1, domain.ErrNetwork},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := startWSRounds(t, credential.TypeSIWC)
			s.reply(t, string(roundWireCompleted("a", 3, 2)))
			s.create(t)
			want, status := ResultFailed, 0
			if tc.close == 0 {
				want, status = ResultClientCancel, 499
			} else {
				if tc.close < 0 {
					_ = s.peer.CloseNow()
				} else {
					require.NoError(t, s.peer.Close(tc.close, ""))
				}
				wantClose := tc.close
				if wantClose < 0 {
					wantClose = websocket.StatusInternalError
				}
				require.Equal(t, wantClose, wsReadCloseCode(t, s.client))
			}
			u, e := s.finish(t, want)
			require.Len(t, u, 1)
			require.Equal(t, int64(5), u[0].TotalTokens)
			require.Len(t, e, 1)
			require.Equal(t, u[0].RequestID+"#r2", e[0].RequestID)
			require.Equal(t, tc.et, e[0].ErrorType)
			require.Equal(t, status, e[0].StatusCode)
			require.Nil(t, e[0].TTFTMS)
			require.Zero(t, e[0].TotalTokens)
			if tc.close == 0 {
				require.Zero(t, s.p.sched.RuleEventsSubmitted())
			}
		})
	}
}

// No sleeps: transport Write blocks after a complete upstream read, before
// returning to relay. A subsequent Read may finish, fail, or be cancelled.
type roundRaceTransport struct {
	fakeTransport
	written chan struct{}
	release chan struct{}
	mode    string
	reads   int
}

func (f *roundRaceTransport) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	f.reads++
	if f.mode == "write-fail" && f.reads == 2 {
		// Client receipt alone does not fence the gateway's previous Write:
		// cancelling during its Flush can tear down the client before Close.
		close(f.release)
	}
	return f.fakeTransport.Read(ctx)
}

func (f *roundRaceTransport) Write(ctx context.Context, _ websocket.MessageType, _ []byte) error {
	f.writesSoFar++ // only client-loop writes (first=nil: already pre-read)
	if (f.mode == "overlap" || f.mode == "queued") && f.writesSoFar == 1 {
		return nil
	}
	close(f.written)
	switch f.mode {
	case "write-fail":
		return io.ErrClosedPipe
	case "close-first":
		<-ctx.Done()
	default:
		select {
		case <-f.release:
		case <-ctx.Done():
		}
	}
	return nil
}

func TestWSRoundPipelinedCreates(t *testing.T) {
	for _, withReplies := range []bool{false, true} {
		t.Run(fmt.Sprint(withReplies), func(t *testing.T) {
			ft := &roundRaceTransport{written: make(chan struct{}), release: make(chan struct{}), mode: "queued"}
			ft.readQueue = []fakeRead{roundText(roundWireCompleted("a", 3, 2))}
			ft.readBlock = make(chan struct{})
			env, c, _ := newRoundBillingEnv(t, ft, nil, "")
			_ = readResponsesWSFrame(t, c)
			for range 2 {
				require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
			}
			select {
			case <-ft.written:
			case <-time.After(5 * time.Second):
				t.Fatal("second write did not start")
			}
			close(ft.release)
			if withReplies {
				ft.mu.Lock()
				ft.readQueue = []fakeRead{roundText(roundWireCreated("b")), roundText(roundWireCreated("c")),
					roundText(roundWireCompleted("b", 100, 999)), roundText(roundWireCompleted("c", 7, 2)), roundCloseNormal()}
				ft.mu.Unlock()
				close(ft.readBlock)
				_ = wsReadFrames(t, c, 4)
				readResponsesWSClose(t, c, websocket.StatusNormalClosure)
			} else {
				require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
			}
			require.True(t, (<-env.out).handled)
			u, e := env.drain(t)
			if withReplies {
				require.Len(t, e, 1)
				require.Equal(t, 2, roundIndexSuffix(e[0].RequestID))
				require.Equal(t, domain.ErrNetwork, e[0].ErrorType)
				require.Len(t, u, 3)
				require.Equal(t, int64(9), roundRowOf(t, u, 3).TotalTokens)
				require.Zero(t, roundRowOf(t, u, 2).TotalTokens)
			} else {
				require.Len(t, u, 1)
				require.Len(t, e, 2)
				for _, n := range []int{2, 3} {
					require.Equal(t, 499, roundRowOf(t, e, n).StatusCode)
				}
			}
		})
	}
}

func TestWSRoundWriteRace(t *testing.T) {
	for _, mode := range []string{"reply-first", "write-fail", "close-first", "overlap"} {
		t.Run(mode, func(t *testing.T) {
			ft := &roundRaceTransport{written: make(chan struct{}), release: make(chan struct{}), mode: mode}
			ft.readQueue = []fakeRead{roundText(roundWireCompleted("a", 3, 2))}
			ft.readBlock = make(chan struct{})
			env, c, _ := newRoundBillingEnv(t, ft, nil, "")
			_ = readResponsesWSFrame(t, c)
			if mode == "write-fail" {
				select {
				case <-ft.release:
				case <-time.After(5 * time.Second):
					t.Fatal("relay did not complete its first downstream write")
				}
			}
			send := func() { require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate))) }
			send()
			if mode == "overlap" {
				send()
			}
			select {
			case <-ft.written:
			case <-time.After(5 * time.Second):
				t.Fatal("write did not start")
			}
			if mode != "write-fail" {
				ft.mu.Lock()
				if mode == "close-first" {
					ft.readQueue = []fakeRead{roundCloseNormal()}
				} else {
					ft.readQueue = []fakeRead{roundText([]byte(wsRoundBad))}
					if mode == "overlap" {
						ft.readQueue = append(ft.readQueue, roundText(roundWireCompleted("c", 5, 6)))
					}
					ft.readQueue = append(ft.readQueue, roundCloseNormal())
				}
				ft.mu.Unlock()
				close(ft.readBlock)
				if mode != "close-first" {
					require.Equal(t, wsRoundBad, string(readResponsesWSFrame(t, c)))
					close(ft.release)
					if mode == "overlap" {
						_ = readResponsesWSFrame(t, c)
					}
				}
			}
			_ = wsReadCloseCode(t, c)
			require.True(t, (<-env.out).handled)
			u, e := env.drain(t)
			wantCost := roundRowOf(t, u, 1).Cost
			if mode == "overlap" {
				require.Len(t, u, 2)
				third := roundRowOf(t, u, 3)
				require.Equal(t, int64(11), third.TotalTokens)
				wantCost += third.Cost
			} else {
				require.Len(t, u, 1)
			}
			require.Positive(t, wantCost)
			require.Equal(t, wantCost, roundQuotaSum(env.quota))
			require.Equal(t, wantCost, env.consumed())
			if mode == "write-fail" {
				require.Empty(t, e)
				return
			}
			require.Len(t, e, 1)
			require.Equal(t, 2, roundIndexSuffix(e[0].RequestID))
			if mode == "close-first" {
				require.Equal(t, domain.ErrNetwork, e[0].ErrorType)
			} else {
				require.Equal(t, 400, e[0].StatusCode)
			}
		})
	}
}
