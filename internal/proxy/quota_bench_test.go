// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/usage"
)

const (
	quotaBenchDispatch = `{"model":"gpt-4o","input":"hi","stream":false}`
	quotaBenchChat     = `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`
	quotaBenchCreate   = `{"type":"response.create","model":"gpt-4o","input":"hi"}`
)

func quotaSuccessSSE(deltas int) string {
	return "event: response.created\ndata: " + convCodexRespCreated + "\n\n" +
		strings.Repeat("event: response.output_text.delta\ndata: "+convCodexRespDelta+"\n\n", deltas) +
		"event: response.output_item.done\ndata: " + convCodexRespItemEv + "\n\n" +
		"event: response.completed\ndata: " + convCodexRespDone + "\n\n"
}

func quotaBenchPAT() *domain.AccountExt {
	ext := codexPATExt(10, convPAT(10))
	ext.CodexIdentity = &domain.CodexIdentity{InstallationID: convInstallation(10)}
	return ext
}

// Keep the managed SDK client table hot. Only health uses this Redis client;
// conversation traffic and periodic sweeps must never enter the measurement.
type quotaBenchFixture struct {
	retryFixture
	hr    *healthReadback
	cmds  contHook
	queue *scheduler.QuotaQueue
}

func newQuotaBenchFixture(tb testing.TB, mr *miniredis.Miniredis, rt http.RoundTripper, ext *domain.AccountExt, book *sdkbridge.Book, rules ...domain.Rule) *quotaBenchFixture {
	tb.Helper()
	f := &quotaBenchFixture{hr: halfOpenHealth(tb, mr), queue: scheduler.NewQuotaQueue(1)}
	store := &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}
	for _, r := range rules {
		_, err := store.CreateRule(tb.Context(), r)
		require.NoError(tb, err)
	}
	re := rule.New(rule.Config{}, store, nil, scheduler.NewLatchSink(f.hr.h, nil, nil, f.queue), nil)
	require.NoError(tb, re.Reload(tb.Context()))
	tpl := &domain.Template{ID: 1, Name: "quota", CredentialType: ext.CredentialType, CodexResponsesTransport: domain.CodexResponsesTransportHTTP,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS}, Models: []string{"gpt-4o", "gpt-4o-mini"}}
	f.accounts = []*domain.Account{{ID: 10, TemplateID: 1, Template: tpl, Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1,
		MaxConcurrency: 1, Ext: ext}}
	pool, clients := testEgressPool(rt), sdkbridge.NewClientTable()
	s := scheduler.New(scheduler.Config{SyncInterval: time.Hour, Egress: pool, RetireThread: clients.RetireThread, ClientResources: clients, QuotaQueue: f.queue},
		noopLoader{accs: map[int64][]*domain.Account{10: f.accounts}}, re, f.hr.h, nil, nil, nil)
	require.NoError(tb, s.InvalidateAllSync())
	publishTestRoutes(tb, s)
	key := activeKey(1, 1, 10)
	key.ProtocolConverts = []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": key}}, noopUserLoader{}, nil, nil, true)
	require.NoError(tb, auth.Reload(tb.Context()))
	codex := sdkbridge.NewCodex(sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{Store: &fakeFailureStore{}, Failer: s}), pool, clients, sdkbridge.RotationDeps{})
	rec := usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour}, &f.logs, nil)
	errs := usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, FlushInterval: time.Hour}, &f.errs, nil)
	f.Proxy = New(Config{MaxBodySize: 1 << 20, FailoverAttempts: 2, UpstreamTimeout: 5 * time.Second, UpstreamStreamTimeout: 30 * time.Second, UsageCapture: true},
		s, rec, nil, auth, nil, nil, errs, Deps{Codex: codex, Conversations: book})
	f.hr.client.AddHook(&f.cmds)
	return f
}

func (f *quotaBenchFixture) requireNoAsyncWork(tb testing.TB) {
	tb.Helper()
	f.sched.FlushRules()
	require.Zero(tb, f.sched.RuleEventsSubmitted())
	enqueued, dropped, _ := f.queue.Stats()
	require.Zero(tb, enqueued+dropped, "unexpected quota-window task")
}

func (f *quotaBenchFixture) requireNoQuotaWork(tb testing.TB) {
	tb.Helper()
	f.requireNoAsyncWork(tb)
	f.sched.RetryPendingQuota(tb.Context())
	require.Zero(tb, f.cmds.n.Load())
}

// A real PAT refusal must reach the usage transport; SIWC must never do so.
func quotaLoopback(t *testing.T, target string, usageCalls *atomic.Int32) http.RoundTripper {
	t.Helper()
	up := newFirstFrameGuardTransport(t, target)
	return roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/backend-api/wham/usage" {
			return up.RoundTrip(r)
		}
		usageCalls.Add(1)
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})
}

func TestQuotaHotPathBudget(t *testing.T) {
	t.Run("WS_followup", func(t *testing.T) {
		up, calls := newConvUpstream(t)
		f := newQuotaBenchFixture(t, miniredis.RunT(t), newFirstFrameGuardTransport(t, up.URL), siwcGuardExt(10, "fixture-at", "fixture-rt"), nil)
		wsConvSession(t, f.Proxy, nil, quotaBenchCreate, quotaBenchCreate)
		require.Equal(t, 1, calls.n())
		require.Len(t, calls.wire(t, 0).frames, 2)
		f.requireNoQuotaWork(t)
		us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		require.Len(t, us, 2)
		require.Empty(t, es)
	})
	bookRedis := miniredis.RunT(t)
	book := newMiniredisBook(t, bookRedis)
	up, calls := newCodexRawSSESequenceUpstream(t, quotaSuccessSSE(32), quotaSuccessSSE(1), quotaSuccessSSE(32), "event: error\ndata: "+codexWSQuotaNoStatusFrame+"\n\n")
	var usageCalls atomic.Int32
	f := newQuotaBenchFixture(t, miniredis.RunT(t), quotaLoopback(t, up.URL, &usageCalls), quotaBenchPAT(), book)
	srv := httptest.NewServer(AIRouter(f.Proxy))
	t.Cleanup(srv.Close)
	before := bookRedis.CommandCount()
	resp := postResponsesWithHeaders(t, srv, siwcGuardPayload, map[string]string{"Session-Id": "quota-fixture"})
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, 200, resp.StatusCode)
	require.Equal(t, 32, bytes.Count(data, []byte(`"delta":"Hello"`)))
	require.Contains(t, string(data), `"type":"response.completed"`)
	flushBook(t, book)
	postResponsesOK(t, srv, quotaBenchDispatch)
	chat := postChatConv(t, f.Proxy, quotaBenchChat, nil)
	require.Equal(t, 200, chat.Code)
	require.Equal(t, 32, strings.Count(chat.Body.String(), `"content":"Hello"`))
	require.Contains(t, chat.Body.String(), "data: [DONE]")
	require.Equal(t, 3, calls.callsN())
	require.Greater(t, bookRedis.CommandCount(), before)
	f.requireNoQuotaWork(t)
	require.Zero(t, usageCalls.Load())
	require.Empty(t, f.hr.h.View())
	t.Logf("success: health_redis=%d book_redis=%d", f.cmds.n.Load(), bookRedis.CommandCount()-before)

	resp = postResponses(t, srv, siwcGuardPayload)
	_, err = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, 429, resp.StatusCode)
	require.Equal(t, 4, calls.callsN())
	f.sched.FlushRules()
	require.Positive(t, f.cmds.n.Load())
	t.Logf("quota control: health_redis_before_sync=%d", f.cmds.n.Load())
	f.hr.requireQuota(t, 10, 1)
	enqueued, dropped, _ := f.queue.Stats()
	require.EqualValues(t, 1, enqueued)
	require.Zero(t, dropped)
	resolvers := scheduler.NewQuotaResolvers()
	resolvers.Register(credential.TypeCodexPAT, f.codex)
	worker := scheduler.NewQuotaWorker(f.queue, f.hr.h, resolvers, f.sched.ProbeAccount, nil, scheduler.QuotaWorkerConfig{})
	require.NoError(t, worker.Start(t.Context()))
	defer worker.Close(t.Context())
	require.Eventually(t, func() bool { return worker.Empty() == 1 }, 3*time.Second, time.Millisecond)
	require.EqualValues(t, 1, usageCalls.Load())
	us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	require.Len(t, us, 3)
	require.Len(t, es, 1)
	for _, row := range us {
		require.EqualValues(t, 20, row.OutputTokens)
		require.Equal(t, domain.ErrNone, row.ErrorType)
	}
	require.Equal(t, domain.Err429, es[0].ErrorType)
}

func BenchmarkQuotaCodexDispatch(b *testing.B) {
	benchQuotaHTTP(b, "/v1/responses", quotaBenchDispatch, 1, `"status":"completed"`)
}

func BenchmarkQuotaCodexStream(b *testing.B) {
	b.Run("direct", func(b *testing.B) {
		benchQuotaHTTP(b, "/v1/responses", siwcGuardPayload, 32, `"type":"response.completed"`)
	})
	b.Run("converted", func(b *testing.B) {
		benchQuotaHTTP(b, "/v1/chat/completions", quotaBenchChat, 32, "data: [DONE]")
	})
}

// Exercise the router, scheduler, first dispatch, SDK and actual relay. Only
// the transport is substituted; the SDK consumes the fixed SSE transcript.
func benchQuotaHTTP(b *testing.B, path, body string, deltas int, terminal string) {
	script := quotaSuccessSSE(deltas)
	calls := 0
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if r.Method != http.MethodPost || r.URL.String() != codexBackendResponsesURL {
			return nil, errors.New("unexpected upstream request")
		}
		calls++
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(script)), ContentLength: int64(len(script))}, nil
	})
	f := newQuotaBenchFixture(b, miniredis.RunT(b), rt, quotaBenchPAT(), nil)
	router := AIRouter(f.Proxy)
	input := []byte(body)
	rd := bytes.NewReader(input)
	req := httptest.NewRequest(http.MethodPost, path, rd)
	req.Header.Set("Authorization", "Bearer ck-1")
	req.Header.Set("Content-Type", "application/json")
	post := func() *httptest.ResponseRecorder {
		rd.Reset(input)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			b.Fatalf("unexpected status %d", w.Code)
		}
		return w
	}
	check := func(w *httptest.ResponseRecorder) {
		require.Contains(b, w.Body.String(), terminal)
		require.GreaterOrEqual(b, strings.Count(w.Body.String(), "Hello"), deltas)
	}
	check(post()) // warm SDK, transport, routing and relay pools
	var last *httptest.ResponseRecorder
	b.ReportAllocs()
	for b.Loop() {
		last = post()
	}
	check(last)
	f.requireNoQuotaWork(b)
	require.Equal(b, b.N+1, calls)
	require.Equal(b, b.N+1, f.rec.Pending())
	require.NoError(b, f.rec.Close(b.Context()))
	require.NoError(b, f.errlog.Close(b.Context()))
	require.Empty(b, f.errs.logs)
}

// Serve one real HTTP upgrade over an unbuffered, in-memory connection.
// Reuse the Files fixture's one-shot listener; no TCP socket is dialed.
func quotaPipe(tb testing.TB, h http.Handler) (http.RoundTripper, <-chan struct{}) {
	tb.Helper()
	server, client := net.Pipe()
	tb.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	done := make(chan struct{})
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		h.ServeHTTP(w, r)
	})}
	require.ErrorIs(tb, srv.Serve(&filesPipeListener{conn: server}), net.ErrClosed)
	tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
	return roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/responses" {
			return nil, errors.New("unexpected websocket request")
		}
		clone := r.Clone(r.Context())
		clone.URL.Scheme = "http"
		return tr.RoundTrip(clone)
	}), done
}

func BenchmarkQuotaWSCreate(b *testing.B) {
	// Alternating IDs distinguish consecutive turns without per-round fixture allocations.
	completed := [2][]byte{[]byte(convCodexRespDone), []byte(strings.Replace(convCodexRespDone, "resp_cc", "resp_dd", 1))}
	calls := 0
	up, upstreamDone := quotaPipe(b, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, data, err := c.Read(r.Context())
			if err != nil || typ != websocket.MessageText || !bytes.Contains(data, []byte(`"type":"response.create"`)) {
				return
			}
			calls++
			if err := c.Write(r.Context(), typ, completed[calls%2]); err != nil {
				return
			}
		}
	}))
	f := newQuotaBenchFixture(b, miniredis.RunT(b), up, siwcGuardExt(10, "fixture-at", "fixture-rt"), nil)
	gw, gatewayDone := quotaPipe(b, AIRouter(f.Proxy))
	ctx, cancel := context.WithTimeout(b.Context(), 15*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://fixture/v1/responses", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: gw}, HTTPHeader: http.Header{"Authorization": {"Bearer ck-1"}},
	})
	require.NoError(b, err)
	defer c.CloseNow()
	frame := []byte(quotaBenchCreate)
	n := 0
	turn := func() {
		if err := c.Write(ctx, websocket.MessageText, frame); err != nil {
			b.Fatal(err)
		}
		n++
		_, data, err := c.Read(ctx)
		if err != nil || !bytes.Equal(data, completed[n%2]) {
			b.Fatalf("unexpected turn %d reply: %q, %v", n, data, err)
		}
	}
	turn() // the first create dispatch and both upgrades are outside the timer
	turn() // warm the actual post-first-create path
	b.ReportAllocs()
	for b.Loop() {
		turn()
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
	for _, done := range []<-chan struct{}{gatewayDone, upstreamDone} {
		select {
		case <-done:
		case <-ctx.Done():
			b.Fatal(ctx.Err())
		}
	}
	f.requireNoQuotaWork(b)
	require.Equal(b, b.N+2, calls)
	require.Equal(b, calls, f.rec.Pending())
	require.NoError(b, f.rec.Close(b.Context()))
	require.NoError(b, f.errlog.Close(b.Context()))
	require.Empty(b, f.errs.logs)
}
