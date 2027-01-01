// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/redisx"
)

// Only this single-group fixture can certify that no ungrouped accounts exist.
type wsUniverse struct{ noopLoader }

func (u wsUniverse) LoadGroupsAccountsFull(context.Context) (map[int64][]*domain.Account, []*domain.Account, error) {
	return u.accs, u.accs[10], nil
}

type reentryWS struct {
	*wsRoundSession
	loader   wsUniverse
	attempts captureAttemptSink
}

func newReentryWS(t testing.TB, rt http.RoundTripper, a *domain.Account, h *scheduler.RuntimeHealth) *reentryWS {
	t.Helper()
	a.Ext.BindingID, a.MaxConcurrency = 84, 2
	a.Template.SupportedFormats = []domain.RequestFormat{domain.FormatOpenAIResponsesWS}
	s := &reentryWS{wsRoundSession: &wsRoundSession{roundBillingEnv: &roundBillingEnv{
		usage: &captureLogStore{}, errs: &captureLogStore{}, quota: &captureQuotaWriter{},
	}}, loader: wsUniverse{noopLoader{accs: map[int64][]*domain.Account{10: {a}}}}}
	pool := testEgressPool(rt)
	sc := scheduler.Config{SyncInterval: time.Hour, Egress: pool}
	var deps Deps
	if a.Template.CredentialType == credential.TypeBPS {
		table := sdkbridge.NewBPSClientTable(pool)
		sc.ClientResources = table
		client, err := redisx.Open(redisx.Options{Addr: miniredis.RunT(t).Addr()})
		require.NoError(t, err)
		t.Cleanup(func() { _ = redisx.Close(client) })
		deps.BPS = sdkbridge.NewBPSWithTable(client, table, nil)
		t.Cleanup(func() { require.NoError(t, deps.BPS.Close()) })
	} else {
		table := sdkbridge.NewClientTable()
		sc.ClientResources, sc.RetireThread = table, table.RetireThread
		deps.Codex = sdkbridge.NewCodex(nil, pool, table, sdkbridge.RotationDeps{})
	}
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, testHealthSink, nil)
	require.NoError(t, re.Reload(t.Context()))
	sched := scheduler.New(sc, s.loader, re, h, nil, nil, nil)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)
	key := activeKey(1, 1, 10)
	key.HasQuota, key.Quota = true, 1<<40
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": key}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(t.Context()))
	rec := usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour, QuotaWriter: s.quota}, s.usage, nil)
	errs := usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, FlushInterval: time.Hour}, s.errs, nil)
	s.p = New(Config{MaxBodySize: 1 << 20, FailoverAttempts: 2, UpstreamTimeout: 5 * time.Second, UpstreamStreamTimeout: 30 * time.Second,
		UsageCapture: true, BillingCapture: true}, sched, rec, nil, auth, nil, riskHooks(t), errs, deps)
	s.p.SetAttemptLogs(&s.attempts)
	return s
}

func (s *reentryWS) open(t *testing.T, peers <-chan *websocket.Conn) {
	t.Helper()
	_, s.flow = wireObserverHarness(t, s.p)
	s.client, s.done = (&admissionFixture{Proxy: s.p}).openWS(t, wsRoundCreate)
	s.accept(t, peers)
	require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, roundWireCreated("active")))
	got := readResponsesWSFrame(t, s.client)
	require.Equal(t, "response.created", gjson.GetBytes(got, "type").Str)
	require.Equal(t, "active", gjson.GetBytes(got, "response.id").Str)
}

func (s *reentryWS) accept(t *testing.T, peers <-chan *websocket.Conn) {
	t.Helper()
	select {
	case s.peer = <-peers:
		t.Cleanup(func() { _ = s.peer.CloseNow() })
	case <-time.After(5 * time.Second):
		t.Fatal("no upstream upgrade")
	}
	first := readResponsesWSFrame(t, s.peer)
	require.Equal(t, "response.create", gjson.GetBytes(first, "type").Str)
	require.Equal(t, "gpt-4o", gjson.GetBytes(first, "model").Str)
}

// A new owner of the same binding. Keep the old pair published until the
// caller explicitly advances compilation; pending alone must close the gate.
func (s *reentryWS) stage(t testing.TB, replace bool) {
	t.Helper()
	before := s.p.sched.View()
	if replace {
		a := *s.loader.accs[10][0]
		ext := *a.Ext
		a.ID, ext.AccountID, a.Ext = 11, 11, &ext
		s.loader.accs[10] = []*domain.Account{&a}
	}
	require.NoError(t, s.p.sched.InvalidateAllSync())
	require.Same(t, before, s.p.sched.View())
}

func (s *reentryWS) capacity(t testing.TB, n int64) {
	t.Helper()
	id := s.loader.accs[10][0].ID
	if id != 10 {
		_, ok := s.p.sched.Runtime(10)
		require.False(t, ok)
	}
	ri, ok := s.p.sched.Runtime(id)
	require.True(t, ok)
	require.Equal(t, n, ri.Concurrency)
}

func (s *reentryWS) settle(t *testing.T, rounds int, reported bool) {
	t.Helper()
	waitAdmissionWSDone(t, s.done)
	s.capacity(t, 0)
	require.Zero(t, s.p.Inflight())
	require.Empty(t, s.attempts.snapshot())
	require.Zero(t, s.p.sched.RuleEventsSubmitted())
	require.Zero(t, s.p.observationRejected.Load())
	u, e := s.drain(t)
	if reported {
		require.Len(t, e, 1)
		require.Equal(t, domain.Err429, e[0].ErrorType)
		require.EqualValues(t, 10, e[0].AccountID)
		require.Zero(t, e[0].Cost)
	} else {
		require.Empty(t, e)
	}
	flow := s.flow.snapshot()
	require.Len(t, flow, 1+len(e))
	if reported {
		require.Equal(t, ResultFailed, flow[0].Result)
	}
	require.Equal(t, ResultSuccess, flow[len(e)].Result)
	require.Len(t, u, rounds)
	var sum int64
	for i := 1; i <= rounds; i++ {
		row := roundRowOf(t, u, i)
		require.EqualValues(t, 10, row.AccountID)
		require.Equal(t, domain.ErrNone, row.ErrorType)
		require.NotNil(t, row.TTFTMS)
		require.EqualValues(t, i+2, row.InputTokens)
		require.EqualValues(t, i+1, row.OutputTokens)
		require.EqualValues(t, []int{5, 7}[i-1], row.TotalTokens)
		require.EqualValues(t, []int{70, 100}[i-1], row.Cost)
		sum += row.Cost
	}
	require.Equal(t, sum, roundQuotaSum(s.quota))
}

// Keep reading through the close handshake: a local error on its own would
// not prove the absence of an upstream write. Reply to any unexpected frame
// so a regression fails on a measured wire event, not a client timeout.
func (s *reentryWS) rejectOnly(t *testing.T) func(string) {
	t.Helper()
	var extra atomic.Int32
	ended := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	go func() {
		for {
			_, data, err := s.peer.Read(ctx)
			if err != nil {
				ended <- err
				return
			}
			extra.Add(1)
			t.Logf("unexpected upstream message: %s", gjson.GetBytes(data, "type").Str)
			_ = s.peer.Write(ctx, websocket.MessageText, roundWireCompleted("extra", 4, 3))
		}
	}()
	return func(frame string) {
		t.Helper()
		if frame == "" {
			require.NoError(t, s.client.Close(websocket.StatusNormalClosure, ""))
			select {
			case err := <-ended:
				require.NotErrorIs(t, err, context.DeadlineExceeded)
			case <-ctx.Done():
				t.Fatal("upstream still open")
			}
		} else {
			require.NoError(t, s.client.Write(ctx, websocket.MessageText, []byte(frame)))
			got := readResponsesWSFrame(t, s.client)
			require.Zero(t, extra.Load(), "upstream received a frame after retirement")
			require.Equal(t, "no available account", gjson.GetBytes(got, "error.message").Str)
		}
		require.Zero(t, extra.Load())
	}
}

func codexReentryWS(t *testing.T, typ credential.Type, h *scheduler.RuntimeHealth, wrap func(wsRelayTransport) wsRelayTransport) (*reentryWS, <-chan *websocket.Conn) {
	t.Helper()
	up, peers := wsRoundUpstream(t)
	tpl, a := preDeliveryCodexAccount(10)
	tpl.CredentialType = typ
	switch typ {
	case credential.TypeCodexOAuth:
		a.Ext = codexWSExt(10, "at", "rt")
	case credential.TypeSIWC:
		a.Ext = siwcGuardExt(10, "at", "rt")
	}
	s := newReentryWS(t, newFirstFrameGuardTransport(t, up.URL), a, h)
	s.p.codexWSTransportWrap = wrap
	s.open(t, peers)
	return s, peers
}

func (s *reentryWS) pending(t *testing.T, peers <-chan *websocket.Conn, hr *healthReadback) func() {
	t.Helper()
	c, done := (&admissionFixture{Proxy: s.p}).openWS(t, wsRoundCreate)
	var peer *websocket.Conn
	select {
	case peer = <-peers:
		t.Cleanup(func() { _ = peer.CloseNow() })
	case <-time.After(5 * time.Second):
		t.Fatal("no second upgrade")
	}
	require.Equal(t, "response.create", gjson.GetBytes(readResponsesWSFrame(t, peer), "type").Str)
	s.capacity(t, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	t.Cleanup(resume)
	hr.client.AddHook(&filesAfterEval{after: func() error {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return ctx.Err()
	}})
	require.NoError(t, peer.Write(ctx, websocket.MessageText, []byte(codexWSQuotaNoStatusFrame)))
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("quota write did not start")
	}
	require.NoError(t, s.client.Write(ctx, websocket.MessageText, []byte(wsRoundCreate)))
	require.Equal(t, "no available account", gjson.GetBytes(readResponsesWSFrame(t, s.client), "error.message").Str)
	return func() {
		// The reporting socket already owns a terminal. Ping fences handling
		// of the denied create before its one safe terminal may be emitted.
		require.NoError(t, c.Write(ctx, websocket.MessageText, []byte(wsRoundCreate)))
		ping := make(chan error, 1)
		go func() { ping <- c.Ping(ctx); resume() }()
		readQuotaWS(t, c, done)
		require.NoError(t, <-ping)
		_, _, err := peer.Read(ctx)
		require.Error(t, err, "terminal socket forwarded another create")
		require.NotErrorIs(t, err, context.DeadlineExceeded)
	}
}

func TestReentryWSControlAllocs(t *testing.T) {
	for _, tc := range []struct {
		frame  string
		cancel bool
	}{
		{`{"type":"response.cancel","nested":{"type":"response.create"}}`, true},
		{`{"\u0074ype":"response\u002ecancel"}`, true},
		{`{"type":"response.cancel","type":"response.cancel"}`, false},
		{`{"type":"response.interrupt"}`, false},
		{wsRoundCreate, false},
	} {
		f := []byte(tc.frame)
		var cancel bool
		require.Zero(t, testing.AllocsPerRun(500, func() { cancel = wsUniqueControl(f, "response.cancel") }))
		require.Equal(t, tc.cancel, cancel)
	}
}

func TestReentryWSWire(t *testing.T) {
	for _, typ := range []credential.Type{credential.TypeCodexOAuth, credential.TypeCodexPAT, credential.TypeSIWC} {
		for _, tc := range []struct {
			name                     string
			health, pending, replace bool
		}{
			{"pending", true, true, true}, {"unchanged pending", true, true, false},
			{"clear", true, false, true}, {"without health", false, false, true}, {"live", true, false, false},
		} {
			t.Run(string(typ)+"/"+tc.name, func(t *testing.T) {
				var hr *healthReadback
				var h *scheduler.RuntimeHealth
				if tc.health {
					hr = halfOpenHealth(t, miniredis.RunT(t))
					h = hr.h
				}
				s, peers := codexReentryWS(t, typ, h, nil)
				var resume func()
				if tc.pending {
					resume = s.pending(t, peers, hr)
				}
				old := s.loader.accs[10]
				gap := tc.pending && tc.replace
				if gap {
					s.loader.accs[10] = []*domain.Account{} // authoritative empty universe
				}
				s.stage(t, tc.replace && !gap)
				interrupt := `{"type":"response.interrupt","response_id":"active","mode":"discard_partial_items"}`
				if !tc.health {
					interrupt = `{"\u0074ype":"response\u002einterrupt","response_id":"active","mode":"discard_partial_items"}`
				}
				require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(interrupt)))
				require.Equal(t, "response.interrupt", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "type").Str)
				s.reply(t, string(roundWireCompleted("active", 3, 2)))
				if !tc.pending && !tc.replace {
					publishTestRoutes(t, s.p.sched)
					require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
					require.Equal(t, "response.create", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "type").Str)
					s.reply(t, string(roundWireCompleted("b", 4, 3)))
					s.rejectOnly(t)("")
					s.settle(t, 2, false)
					return
				}
				reject := s.rejectOnly(t)
				if typ == credential.TypeSIWC && !tc.health {
					// Local selector/model checks retain precedence even on a closed lease.
					for _, bad := range []string{`{"type":"response.interrupt","type":"response.create","model":"gpt-4o"}`, `{"model":"different"}`} {
						require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(bad)))
						require.EqualValues(t, 400, gjson.GetBytes(readResponsesWSFrame(t, s.client), "status").Int())
					}
				}
				reject(`{"model":"gpt-4o","input":[]}`)
				if gap {
					s.p.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(domain.FormatOpenAIResponsesWS), "gpt-4o"), nil)
					_, ok := s.p.sched.Runtime(10)
					require.False(t, ok)
					reject(wsRoundCreate)
					s.loader.accs[10] = old
					s.stage(t, true)
				}
				publishTestRoutes(t, s.p.sched)
				reject(`{"\u0074ype":"response.create","model":"gpt-4o","input":[]}`)
				if tc.pending {
					s.capacity(t, 2)
					resume()
				}
				s.capacity(t, 1)
				reject("")
				s.settle(t, 1, tc.pending)
			})
		}
		if typ != credential.TypeSIWC {
			t.Run(string(typ)+"/ambiguous interrupt", func(t *testing.T) {
				s, _ := codexReentryWS(t, typ, nil, nil)
				s.stage(t, true)
				reject := s.rejectOnly(t)
				reject(`{"type":"response.interrupt","type":"response.create","model":"gpt-4o","input":[]}`)
				reject(`{"type":"response.interrupt","type":"response.interrupt","response_id":"active","mode":"discard_partial_items"}`)
				reject(`{"type":"response.cancel","model":"gpt-4o","input":[]}`)
				reject(`{"\u0074ype":"response.create","type":"response.interrupt","response_id":"active","mode":"discard_partial_items"}`)
				s.reply(t, string(roundWireCompleted("active", 3, 2)))
				publishTestRoutes(t, s.p.sched)
				reject("")
				s.settle(t, 1, false)
			})
		}
	}
}

// Hold the second write after admission/intent, but before SDK I/O. In the
// other direction wsGatedWrite pauses the return of the real SDK verdict.
type reentryWrite struct {
	wsRelayTransport
	gate *wsGatedWrite
	fail bool
}

func (w *reentryWrite) Write(ctx context.Context, typ websocket.MessageType, data []byte) error {
	w.gate.writes++
	if w.gate.writes == 2 {
		close(w.gate.started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.gate.release:
		}
		if w.fail {
			return io.ErrClosedPipe
		}
	}
	return w.wsRelayTransport.Write(ctx, typ, data)
}

func TestReentryWSWireInFlight(t *testing.T) {
	for _, mode := range []string{"before SDK", "write error", "awaiting terminal", "reply first", "reply withdrawn"} {
		t.Run(mode, func(t *testing.T) {
			gate := &wsGatedWrite{started: make(chan struct{}), release: make(chan struct{})}
			wrap := func(tr wsRelayTransport) wsRelayTransport {
				if mode == "before SDK" || mode == "write error" {
					return &reentryWrite{tr, gate, mode == "write error"}
				}
				gate.wsRelayTransport = tr
				return gate
			}
			s, _ := codexReentryWS(t, credential.TypeSIWC, halfOpenHealth(t, miniredis.RunT(t)).h, wrap)
			s.reply(t, string(roundWireCompleted("active", 3, 2)))
			frame := wsRoundCreate
			withdraw := mode == "reply withdrawn"
			if withdraw {
				frame = `{"model":"gpt-4o",` + siwcStale + `}`
			}
			require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(frame)))
			select {
			case <-gate.started:
			case <-time.After(5 * time.Second):
				t.Fatal("second write never started")
			}
			receive := func() {
				t.Helper()
				require.Equal(t, "response.create", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "type").Str)
			}
			if mode == "awaiting terminal" {
				close(gate.release)
				receive()
				s.reply(t, string(roundWireCreated("b")))
				// Reading an interrupt on the peer proves the previous Write has returned.
				require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(`{"type":"response.interrupt","response_id":"b","mode":"discard_partial_items"}`)))
				require.Equal(t, "response.interrupt", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "type").Str)
			}
			s.stage(t, true)
			publishTestRoutes(t, s.p.sched)
			s.capacity(t, 1)
			if mode == "before SDK" || mode == "write error" {
				close(gate.release)
				if mode == "write error" {
					// Withdrawal leaves the completed first round as the close owner.
					readResponsesWSClose(t, s.client, websocket.StatusNormalClosure)
					s.settle(t, 1, false)
					return
				}
				receive()
			}
			if mode == "reply first" {
				receive()
			}
			s.reply(t, string(roundWireCompleted("b", 4, 3)))
			if mode == "reply first" || withdraw {
				require.Equal(t, 1, s.p.rec.Pending(), "unconfirmed write charged")
				close(gate.release)
			}
			rounds := 2
			if withdraw {
				require.JSONEq(t, siwcNotFound, gjson.GetBytes(readResponsesWSFrame(t, s.client), "error").Raw)
				rounds = 1
			}
			reject := s.rejectOnly(t)
			reject(wsRoundCreate)
			s.capacity(t, 1)
			reject("")
			s.settle(t, rounds, false)
		})
	}
}

// A message sent while the first reservation was parked cannot inherit its
// authorization. Hold the first SDK reply until the new pair is published.
func TestReentryWSWireParked(t *testing.T) {
	up, peers := wsRoundUpstream(t)
	_, a := preDeliveryCodexAccount(10)
	s := newReentryWS(t, newFirstFrameGuardTransport(t, up.URL), a, nil)
	_, s.flow = wireObserverHarness(t, s.p)
	f := &admissionFixture{Proxy: s.p}
	f.cfg.ConcurrencyWaitTimeout = 10 * time.Second
	f.waiting = admission.New(1)
	one, _ := f.hold(t, domain.FormatOpenAIResponsesWS)
	two, _ := f.hold(t, domain.FormatOpenAIResponsesWS)
	s.client, s.done = f.openWS(t, wsRoundCreate)
	require.Eventually(t, func() bool { return f.admission.account.Load() == 1 }, 3*time.Second, time.Millisecond)
	require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
	one.Handle.Release()
	s.accept(t, peers)
	two.Handle.Release()
	s.stage(t, true)
	publishTestRoutes(t, s.p.sched)
	reject := s.rejectOnly(t)
	require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, roundWireCompleted("active", 3, 2)))
	var replies []string
	for range 2 {
		frame := readResponsesWSFrame(t, s.client)
		replies = append(replies, gjson.GetBytes(frame, "response.id").Str+gjson.GetBytes(frame, "error.message").Str)
	}
	require.ElementsMatch(t, []string{"active", "no available account"}, replies)
	require.EqualValues(t, 1, f.admission.admitted.Load())
	s.capacity(t, 1)
	reject("")
	s.settle(t, 1, false)
}

// Close immediately behind the denied data message, without waiting for
// the error response. Neither the refusal nor closure can create a ticket.
func TestReentryWSWireClose(t *testing.T) {
	s, _ := codexReentryWS(t, credential.TypeCodexPAT, nil, nil)
	s.reply(t, string(roundWireCompleted("active", 3, 2)))
	s.stage(t, true)
	publishTestRoutes(t, s.p.sched)
	require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
	s.rejectOnly(t)("")
	s.settle(t, 1, false)
}

func TestReentryWSWireStatic(t *testing.T) {
	up, peers := wsRoundUpstream(t)
	p, logs, errs, quota, _ := roundBillingProxyAt(t, "", up.URL)
	s := &reentryWS{wsRoundSession: &wsRoundSession{roundBillingEnv: &roundBillingEnv{p: p, usage: logs, errs: errs, quota: quota}}}
	s.open(t, peers)
	s.reply(t, string(roundWireCompleted("active", 3, 2)))
	accs := p.sched.Loader().(noopLoader).accs
	next := *accs[10][0]
	next.ID = 2
	accs[10] = []*domain.Account{&next}
	require.NoError(t, p.sched.InvalidateAllSync())
	publishTestRoutes(t, p.sched)
	_, ok := p.sched.Runtime(1)
	require.False(t, ok)
	require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
	require.Equal(t, "response.create", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "type").Str)
	s.reply(t, string(roundWireCompleted("b", 4, 3)))
	s.rejectOnly(t)("")
	waitAdmissionWSDone(t, s.done)
	u, e := s.drain(t)
	require.Empty(t, e)
	require.Len(t, u, 2)
	require.EqualValues(t, 1, roundRowOf(t, u, 2).AccountID)
	require.EqualValues(t, 7, roundRowOf(t, u, 2).TotalTokens)
}

func bpsReentryWS(t testing.TB, serve func(http.ResponseWriter, *http.Request)) (*reentryWS, *egressConnections, []*domain.Proxy) {
	t.Helper()
	id := "upstream-bps"
	token, refresh := preDeliveryBPSJWT(id), "rt-bps"
	f := &egressConnections{}
	tr, proxies := f.startLines(t, nil, 2, func(_ int, w http.ResponseWriter, r *http.Request) {
		checkEgressCredentials(t, r.Header, "")
		if !strings.Contains(r.Header.Get("Sec-WebSocket-Protocol"), "openai-bearer."+token) {
			t.Error("missing BPS websocket credential")
			return
		}
		serve(w, r)
	})
	tpl, a := preDeliveryBPSAccount(10, &domain.AccountExt{AccountID: 10, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON),
		CodexAccountID: &id, CodexOAuthToken: &token, CodexOAuthRefreshToken: &refresh})
	tpl.CodexResponsesTransport = domain.CodexResponsesTransportWS
	bindEgressLines(a, proxies[:1])
	return newReentryWS(t, tr, a, nil), f, proxies
}

func TestReentryWSBPS(t *testing.T) {
	for _, mode := range []string{"stage", "published", "ambiguous cancel", "live egress", "live ambiguous cancel", "live escaped cancel"} {
		t.Run(mode, func(t *testing.T) {
			peers := make(chan *websocket.Conn, 1)
			s, lines, proxies := bpsReentryWS(t, func(w http.ResponseWriter, r *http.Request) {
				c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"responses"}, OriginPatterns: []string{"bps.openai.com"}})
				if err == nil {
					peers <- c
				}
			})
			s.open(t, peers)
			live := strings.HasPrefix(mode, "live ")
			if live {
				a := *s.loader.accs[10][0]
				bindEgressLines(&a, proxies[1:])
				a.IdentityRevision++
				s.loader.accs[10] = []*domain.Account{&a}
			}
			s.stage(t, !live)
			if mode != "stage" {
				publishTestRoutes(t, s.p.sched)
				s.capacity(t, 1)
			}
			cancel := `{"type":"response.cancel","response_id":"active"}`
			if mode == "published" || mode == "live escaped cancel" {
				cancel = `{"\u0074ype":"response\u002ecancel","response_id":"active"}`
			}
			require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(cancel)))
			require.Equal(t, "basispoints.response.cancel", gjson.GetBytes(readResponsesWSFrame(t, s.peer), "type").Str)
			// The BPS SDK reformats replies. Check delivered identity and usage, not whitespace.
			completed := func(id string, in, out int64) {
				t.Helper()
				require.NoError(t, s.peer.Write(t.Context(), websocket.MessageText, roundWireCompleted(id, in, out)))
				got := readResponsesWSFrame(t, s.client)
				require.Equal(t, "response.completed", gjson.GetBytes(got, "type").Str)
				require.Equal(t, id, gjson.GetBytes(got, "response.id").Str)
				require.Equal(t, in+out, gjson.GetBytes(got, "response.usage.total_tokens").Int())
			}
			completed("active", 3, 2)
			rounds := 1
			if live {
				var frame string
				switch mode {
				case "live ambiguous cancel":
					frame = `{"type":"response.cancel","type":"response.create","model":"gpt-4o","input":[]}`
				case "live escaped cancel":
					frame = `{"type":"response.cancel","\u0074ype":"response.create","model":"gpt-4o","input":[]}`
				}
				if frame != "" {
					require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(frame)))
				}
				// The real create fences the refusal. Only its input may reach
				// this Session, and its direct completion must have exactly one ticket.
				require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
				up := readResponsesWSFrame(t, s.peer)
				require.Equal(t, "response.create", gjson.GetBytes(up, "type").Str)
				require.Contains(t, gjson.GetBytes(up, "input").Raw, `"hi"`)
				if frame != "" {
					got := readResponsesWSFrame(t, s.client)
					require.Equal(t, "error", gjson.GetBytes(got, "type").Str)
					require.EqualValues(t, 400, gjson.GetBytes(got, "status").Int())
					require.Equal(t, "invalid_request_error", gjson.GetBytes(got, "error.type").Str)
					require.Equal(t, "invalid request body", gjson.GetBytes(got, "error.message").Str)
				}
				completed("b", 4, 3)
				rounds++
			}
			reject := s.rejectOnly(t)
			if mode == "ambiguous cancel" {
				reject(`{"type":"response.cancel","type":"response.create","model":"gpt-4o","input":[]}`)
				reject(`{"type":"response.cancel","type":"response.cancel"}`)
				reject(`{"type":"response.interrupt"}`)
				reject(`{"\u0074ype":"response.create","type":"response.cancel"}`)
			} else if !live {
				reject(wsRoundCreate)
				reject(`{"model":"gpt-4o","input":[]}`)
			}
			if mode == "stage" {
				publishTestRoutes(t, s.p.sched)
			}
			s.capacity(t, 1)
			reject("")
			s.settle(t, rounds, false)
			require.Equal(t, []int{1, 0}, lines.dials())
		})
	}
}
