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
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/testsupport/racetest"
	"github.com/is7qin/c3api/internal/usage"
)

const (
	wsRoundCreate = `{"type":"response.create","model":"gpt-4o","input":"hi"}`
	wsRoundBad    = `{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"bad request"}}`
	wsRoundLimit  = `{"type":"error","status":429,"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"no quota"}}`
)

// Drive both ends of a real native session. A received frame is the barrier for
// all observations before client.Write; handler exit fences both stores.
type wsRoundSession struct {
	*roundBillingEnv
	client, peer *websocket.Conn
	flow         *flowCapture
	done         chan struct{}
}

func startWSRounds(t *testing.T, cred credential.Type) *wsRoundSession {
	t.Helper()
	peers := make(chan *websocket.Conn, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := websocket.Accept(w, r, nil); err == nil {
			peers <- c
		}
	}))
	t.Cleanup(up.Close)
	ext := codexPATExt(10, "pat")
	if cred == credential.TypeSIWC {
		testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
		t.Cleanup(func() { testEgressRoundTripper = nil })
		ext = siwcGuardExt(10, "at", "rt")
	}
	logs, errs := &captureLogStore{}, &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, cred,
		map[int64]*domain.AccountExt{10: ext}, up.URL,
		map[string]domain.ModelMappingEntry{"gpt-4o": {MappedModel: "upstream-b", Mode: domain.ModelMappingModeExplicit}}, nil, logs,
		func(tpl *domain.Template, _ *domain.Account, _ *scheduler.Config) {
			tpl.SupportedFormats = []domain.RequestFormat{domain.FormatOpenAIResponsesWS}
		})
	p.errlog = usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, FlushInterval: time.Hour}, errs, nil)
	_, flow := wireObserverHarness(t, p)
	s := &wsRoundSession{roundBillingEnv: &roundBillingEnv{p: p, usage: logs, errs: errs}, flow: flow, done: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(s.done)
		p.HandleResponsesWS(w, r)
	}))
	t.Cleanup(srv.Close)
	s.client = wsDialInbound(t, srv)
	t.Cleanup(func() { _ = s.client.CloseNow() })
	select {
	case s.peer = <-peers:
		t.Cleanup(func() { _ = s.peer.CloseNow() })
	case <-time.After(5 * time.Second):
		t.Fatal("no upstream connection")
	}
	require.Equal(t, "upstream-b", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "model").Str)
	return s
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
	require.Equal(t, frame, string(readResponsesWSFrame(t, s.client)))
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

func TestWSRoundOutcomes(t *testing.T) {
	for _, tc := range []struct {
		frame  string
		status int
		et     domain.ErrorType
		floor  time.Duration
	}{
		{wsRoundBad, 400, domain.Err4xx, 0},
		{wsRoundLimit, 429, domain.Err429, 10 * time.Minute},
		{`{"type":"error","status":429,"error":{"message":"slow down"}}`, 429, domain.Err429, 0},
	} {
		for _, created := range []bool{false, true} {
			for _, next := range []bool{false, true} {
				t.Run(fmt.Sprintf("%d/floor=%s/created=%t/next=%t", tc.status, tc.floor, created, next), func(t *testing.T) {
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
					require.Equal(t, 1, s.p.errlog.Queued(), "settled before forwarding the failure")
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
						require.Equal(t, tc.floor, events[0].floor)
						require.Len(t, states, 1)
						for key, state := range states {
							require.Equal(t, scheduler.StateRetryAfter, state)
							ttl := time.Until(time.UnixMilli(hr.h.View()[key].ExpiresAt))
							require.GreaterOrEqual(t, ttl, tc.floor-5*time.Second)
							require.Less(t, ttl, tc.floor+time.Minute)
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
		`{"type":"response.failed","response":{"id":"wrong","id":"b"}}`,
	} {
		s.reply(t, late)
	}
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
	s := startWSRounds(t, credential.TypeCodexPAT)
	s.reply(t, string(roundWireCompleted("a", 3, 2)))
	for _, f := range []string{`{"model":"gpt-4o"}`, `{"type":"custom.mid","model":"gpt-4o"}`} {
		require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(f)))
		require.Equal(t, "response.create", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "type").Str)
		s.reply(t, wsRoundBad)
	}
	u, e := s.finish(t, ResultFailed)
	require.Len(t, u, 1)
	require.Len(t, e, 2)
	for _, n := range []int{2, 3} {
		require.Equal(t, 400, roundRowOf(t, e, n).StatusCode)
	}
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
			s.reply(t, tc.bad)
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

func TestWSRoundFailures(t *testing.T) {
	s := startWSRounds(t, credential.TypeSIWC)
	cases := []struct {
		frame  string
		status int
		et     domain.ErrorType
	}{
		{`{"type":"response.failed","status":500,"response":{"id":"a","error":{"code":"context_length_exceeded","message":"too long"},"usage":{"output_tokens":999}}}`, 400, domain.Err4xx},
		{`{"type":"error","response_id":null,"status":400,"error":{"type":"usage_limit_reached"}}`, 429, domain.Err429},
		{`{"type":"response.failed","status":422,"response":{"id":null,"error":{"message":"failed"}}}`, 422, domain.Err4xx},
		{`{"type":"error","status":"401"}`, 0, domain.Err5xx},
		{`{"type":"error","status":400.5}`, 0, domain.Err5xx},
		{`{"type":"error","status":600}`, 0, domain.Err5xx},
		{`{"type":"error","status":399}`, 0, domain.Err5xx},
		{`{"type":"error","error":{"type":"invalid_request_error"}}`, 0, domain.Err5xx},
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
		require.Equal(t, tc.status, row.StatusCode, tc.frame)
		require.Equal(t, tc.et, row.ErrorType, tc.frame)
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
