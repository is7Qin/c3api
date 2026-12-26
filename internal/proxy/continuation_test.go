// SPDX-License-Identifier: AGPL-3.0-or-later
// Hard-continuation wiring: the Responses REST/WS callers bind every produced
// response id to the canonical plan attempt identity (account/fingerprint/
// lifecycle revision) through internal/continuation BEFORE the id becomes
// visible to the client, and resolve previous_response_id to a pinned dispatch
// that never migrates. Ordinary (non-Responses) requests issue zero Redis
// commands. Missing/expired/conflicting/stale/Redis-outage all fail closed.
package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/aiclient"
	"github.com/is7qin/c3api/pkg/redisx"
)

// --- fixtures ---

// contHook counts Redis commands (used by the non-stream command-count proofs).
type contHook struct {
	n atomic.Int64
}

func (h *contHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *contHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.n.Add(1)
		return next(ctx, cmd)
	}
}
func (h *contHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		h.n.Add(int64(len(cmds)))
		return next(ctx, cmds)
	}
}

// contFixture wires a miniredis-backed continuation store plus the counting
// hook, and warms both Lua scripts so production command counts are exact.
func contFixture(t *testing.T) (*miniredis.Miniredis, *continuation.Store, *contHook) {
	t.Helper()
	mr := miniredis.RunT(t)
	c, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c) })
	h := &contHook{}
	c.AddHook(h)
	s, err := continuation.New(c, "cont-test-secret-0123456789")
	require.NoError(t, err)
	ctx := context.Background()
	warm := domain.RouteClassIDVal{}
	_, err = s.CreateOrRefresh(ctx, 1, 1, warm, "warm", "warm-rest", 1, contFP(t, 1, "warm"), 1)
	require.NoError(t, err)
	_, _, err = s.Lookup(ctx, 1, 1, warm, "warm", "warm-lookup")
	require.NoError(t, err)
	h.n.Store(0)
	return mr, s, h
}

func contFP(t *testing.T, accountID int64, key string) domain.CandidateFingerprintVal {
	t.Helper()
	f, err := domain.CandidateFingerprint(domain.CandidateKey{
		AccountID:        accountID,
		TemplateID:       1,
		CredType:         credential.TypeAPIKey,
		EffectiveBaseURL: "https://cont.invalid",
		UpstreamKey:      key,
	})
	require.NoError(t, err)
	return f
}

func contRouteID(t *testing.T, format domain.RequestFormat, model string, op domain.OperationTag) domain.RouteClassIDVal {
	t.Helper()
	id, err := domain.RouteClassID(10, format, model, op)
	require.NoError(t, err)
	return id
}

// contAcc builds a responses-capable account fixture (fingerprint-stable).
func contAcc(id int64, tpl *domain.Template, key, baseURL string) *domain.Account {
	bu := baseURL
	return &domain.Account{ID: id, TemplateID: tpl.ID, Template: tpl, BaseURL: &bu, UpstreamKey: key, Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4}
}

// contProxy builds a Responses (or resp-ws) proxy over the given accounts with
// the continuation store wired (nil store = unwired) and no async bind worker
// (REST stream binding no-op).
func contProxy(t *testing.T, format domain.RequestFormat, accs []*domain.Account, store *continuation.Store) *Proxy {
	t.Helper()
	return contProxyBind(t, format, accs, store, nil)
}

// contProxyBind is contProxy plus an async bind worker (nil = REST stream
// binding no-op). The caller owns the worker lifecycle (Start/Close).
func contProxyBind(t *testing.T, format domain.RequestFormat, accs []*domain.Account, store *continuation.Store, bind *ContBindWorker) *Proxy {
	t.Helper()
	tpl := accs[0].Template
	loader := noopLoader{accs: map[int64][]*domain.Account{10: accs}}
	rec := usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour}, &captureLogStore{}, nil)
	cfg := Config{
		MaxBodySize: 1 << 20, FailoverAttempts: 2,
		UpstreamTimeout: 5 * time.Second, UpstreamStreamTimeout: 30 * time.Second,
		UsageCapture: true,
	}
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, testHealthSink, nil)
	require.NoError(t, re.Reload(context.Background()))
	sched := scheduler.New(scheduler.Config{SyncInterval: time.Hour}, loader, re, nil, nil, nil, nil)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)
	// Production compiler publishes per-model route buckets (scheduler.go
	// buildRoutes); the continuation key is the request-canonical route class,
	// so the plan must resolve the model bucket (publishTestRoutes only covers
	// the "" default bucket).
	ids := make([]int64, 0, len(accs))
	for _, a := range accs {
		ids = append(ids, a.ID)
	}
	nativeByID := make(map[int64]bool, len(accs))
	for _, a := range accs {
		if a != nil && a.Template != nil {
			nativeByID[a.ID] = a.Template.CredentialType.SupportsContinuation()
		}
	}
	for _, m := range tpl.Models {
		compiled := make([]scheduler.CompiledCandidate, len(ids))
		for i, id := range ids {
			compiled[i] = scheduler.CompiledCandidate{AccountID: id}
		}
		// 手工拼装的路由决策必须显式声明续接兼容位（零值 = fail-closed 方向）：
		// 纯 codex 组"不查 Redis"是这些用例的前提，不能让夹具漏设把它测丢。
		sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(format), m),
			&scheduler.RouteDecision{Primary: compiled, ContinuationNativeOnly: continuationNativeOnly(nativeByID, ids)})
	}
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": activeKey(1, 1, 10)}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(context.Background()))
	clients := aiclient.NewFactory(&http.Client{Transport: http.DefaultTransport}, aiclient.Config{UpstreamTimeout: 5 * time.Second, UpstreamStreamTimeout: 30 * time.Second})
	errlogW := usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 4096, FlushInterval: time.Hour}, noopErrLogStore{}, nil)
	p := New(cfg, sched, rec, clients, auth, nil, nil, errlogW, Deps{Continuation: store, ContBind: bind})
	t.Cleanup(func() { _ = p.rec.Close(context.Background()) })
	return p
}

// contUpstream is a Responses fake: records auth header + hit count, returns a
// non-streaming response with the given id (or fails per mode). Modes "500" /
// "429" fail always; "500-after-1" / "429-after-1" fail from the second hit on
// (the first create succeeds, the pinned continuation then fails closed).
func contUpstream(t *testing.T, respID, key, mode string, hits *atomic.Int32, authSeen *atomic.Value) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		authSeen.Store(r.Header.Get("Authorization"))
		failMode := mode
		if strings.HasSuffix(mode, "-after-1") {
			failMode = ""
			if n > 1 {
				failMode = strings.TrimSuffix(mode, "-after-1")
			}
		}
		if failMode == "500" {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
			return
		}
		if failMode == "429" {
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if b, _ := body["stream"].(bool); b {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			fl := w.(http.Flusher)
			fmt.Fprintf(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":%q,\"model\":%q}}\n\n", respID, body["model"])
			fl.Flush()
			fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\""+respID+"\",\"usage\":{\"input_tokens\":3,\"output_tokens\":5,\"total_tokens\":8}}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			fl.Flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": respID, "object": "response", "model": body["model"],
			"usage": map[string]any{"input_tokens": 3, "output_tokens": 5, "total_tokens": 8},
		})
	}))
}

func contResponsesReq(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer ck-1")
	return req
}

func contLookupBinding(t *testing.T, s *continuation.Store, tag string, contID string) (*continuation.Binding, bool) {
	t.Helper()
	format := domain.FormatOpenAIResponses
	op := domain.OperationTag(domain.OpResponses)
	if tag == contProtocolWS {
		format = domain.FormatOpenAIResponsesWS
		op = domain.OperationTag(domain.OpResponsesWS)
	}
	b, ok, err := s.Lookup(context.Background(), 1, 10, contRouteID(t, format, "gpt-4o", op), tag, contID)
	require.NoError(t, err)
	return b, ok
}

// --- frame id extraction (ACK gate prefilter) ---

func TestContFrameID(t *testing.T) {
	// nested response object id (created/in_progress/completed events)
	require.Equal(t, "resp_nested", contFrameID([]byte(`{"type":"response.created","response":{"id":"resp_nested","model":"gpt-4o"}}`)))
	// flat response_id (delta events) must pass the prefilter, not just the parser
	require.Equal(t, "resp_flat", contFrameID([]byte(`{"type":"response.output_text.delta","response_id":"resp_flat"}`)))
	// id-less frames and malformed payloads extract nothing
	require.Empty(t, contFrameID([]byte(`{"type":"response.output_text.delta","delta":"hi"}`)))
	require.Empty(t, contFrameID([]byte(`{"type":"response.refusal.delta","item_id":"ctr_1"}`)))
	require.Empty(t, contFrameID([]byte(`not json at all`)))
	require.Empty(t, contFrameID([]byte(`{"id"`)))
}

// --- REST create side ---

func multiEgressRoute(t *testing.T, upstream string, formats ...domain.RequestFormat) (*admissionFixture, []*egressForwardProxy, *contHook) {
	t.Helper()
	p := newEgressPathProxy(t, upstream, formats, "", false)
	f := &admissionFixture{Proxy: p, accounts: p.sched.Loader().(noopLoader).accs[10]}
	f.accounts[0].MaxConcurrency = 1
	lines := installTestEgresses(t, p)
	mr, store, hook := contFixture(t)
	mr.SetTime(fileTime)
	f.cont, f.waiting, f.cfg.ConcurrencyWaitTimeout = store, admission.New(4), 5*time.Second
	return f, lines, hook
}

func testEgressPin(line *domain.Proxy) domain.EgressPin {
	return domain.EgressPin{ProxyID: line.ID, Key: line.EgressSpec().Key()}
}

func bindPreviousEgress(t *testing.T, f *admissionFixture, protocol, id string, pin domain.EgressPin) {
	t.Helper()
	format, op := domain.FormatOpenAIResponses, domain.OperationTag(domain.OpResponses)
	if protocol == contProtocolWS {
		format, op = domain.FormatOpenAIResponsesWS, domain.OpResponsesWS
	}
	a := f.accounts[0]
	fp, err := domain.AccountCandidateFingerprint(a)
	require.NoError(t, err)
	status, err := f.cont.Bind(t.Context(), continuation.BindRequest{
		UserID: 1, GroupID: 10, RouteClassID: contRouteID(t, format, "gpt-4o", op), ProtocolTag: protocol,
		ContinuationID: id, AccountID: a.ID, IdentityRevision: a.IdentityRevision, Fingerprint: fp, Egress: pin,
	})
	require.NoError(t, err)
	require.Equal(t, "created", status)
}

func TestMultiEgressBindingDispatch(t *testing.T) {
	for _, how := range []string{"sync", "async after wait"} {
		t.Run(how, func(t *testing.T) {
			up := newEgressFaceUpstream(t)
			f, lines, _ := multiEgressRoute(t, up.URL, domain.FormatOpenAIResponses)
			want := testEgressPin(f.accounts[0].Proxy)
			if how == "sync" {
				w := postMedia(f.Proxy, "/v1/responses", mediaUserAudio)
				require.Equal(t, 200, w.Code, w.Body.String())
			} else {
				f.contBinder = NewContBindWorker(f.cont, nil, ContBindConfig{})
				holder, _ := f.hold(t, domain.FormatOpenAIResponses)
				done := f.follow(t, `{"stream":true,`+mediaUserAudio[1:])
				holder.Handle.Release()
				w := <-done
				require.Equal(t, 200, w.Code, w.Body.String())
				require.Equal(t, 1, f.contBinder.Queued())
				require.NoError(t, f.contBinder.Close(t.Context()))
			}
			b, ok := contLookupBinding(t, f.cont, contProtocolREST, "rsp_1")
			require.True(t, ok)
			require.Equal(t, want, b.Egress)
			w := postMedia(f.Proxy, "/v1/responses", `{"previous_response_id":"rsp_1",`+mediaUserAudio[1:])
			require.Equal(t, 200, w.Code, w.Body.String())
			require.Len(t, lines[0].requested(), 2)
			// Another independent call must spend the next turn, not a third one.
			f.cont = nil // fake upstream always returns the same ID
			require.Equal(t, 200, postMedia(f.Proxy, "/v1/responses", mediaUserAudio).Code)
			require.Len(t, lines[1].requested(), 1)
			require.Empty(t, lines[2].requested())
		})
	}
}

func TestMultiEgressFirstHopHardPin(t *testing.T) {
	up := newEgressFaceUpstream(t)
	f, lines, _ := multiEgressRoute(t, up.URL, domain.FormatOpenAIResponses)
	f.SetAttemptLogs(&f.attempts)
	line := f.accounts[0].AdditionalProxies[0]
	bindPreviousEgress(t, f, contProtocolREST, "resp_prev", testEgressPin(line))
	lines[1].Close()
	require.Equal(t, 502, postMedia(f.Proxy, "/v1/responses", admissionFollowUp).Code)
	require.Len(t, f.attempts.snapshot(), 1)
	w := postMedia(f.Proxy, "/v1/responses", admissionFollowUp)
	require.Equal(t, 503, w.Code)
	require.Contains(t, w.Body.String(), errContUnavailable.msg)
	require.Len(t, f.attempts.snapshot(), 1, "an avoided pin must fail before another dispatch")
	hits, _ := up.counts()
	require.Zero(t, hits)
	ri, _ := f.sched.Runtime(1)
	require.Zero(t, ri.Concurrency)
}

func TestMultiEgressBindingExact(t *testing.T) {
	for _, how := range []string{"cold pin", "alias", "legacy", "disabled", "removed", "changed on wake"} {
		t.Run(how, func(t *testing.T) {
			up := newEgressFaceUpstream(t)
			f, lines, hook := multiEgressRoute(t, up.URL, domain.FormatOpenAIResponses)
			a := f.accounts[0]
			line := a.AdditionalProxies[0]
			if how == "alias" {
				line.Host, line.Port = a.Proxy.Host, a.Proxy.Port
				a.AdditionalProxies[1].Enabled = false
				f.reload(t)
			}
			pin := testEgressPin(line)
			if how == "legacy" {
				pin = domain.EgressPin{}
			}
			bindPreviousEgress(t, f, contProtocolREST, "resp_prev", pin)
			hook.n.Store(0)
			var w *httptest.ResponseRecorder
			switch how {
			case "cold pin", "changed on wake":
				holder, _ := f.hold(t, domain.FormatOpenAIResponses)
				done := f.follow(t, admissionFollowUp)
				if how == "changed on wake" {
					line.Port = a.Proxy.Port
					f.reload(t)
				}
				holder.Handle.Release()
				w = <-done
			default:
				if how == "disabled" {
					line.Enabled = false
				} else if how == "removed" {
					a.AdditionalProxyIDs, a.AdditionalProxies = a.AdditionalProxyIDs[1:], a.AdditionalProxies[1:]
				}
				f.reload(t)
				scans := 0
				if how == "alias" {
					f.cfg.FailoverAttempts = 1
					f.sched.SetInstancesProvider(gateOnN(func() { scans++ }))
				}
				w = postMedia(f.Proxy, "/v1/responses", admissionFollowUp)
				if how == "alias" {
					require.Equal(t, 2, scans, "discard the resolved representative and repin, not overwrite it")
				}
			}
			hits, marked := up.counts()
			if how == "cold pin" || how == "alias" {
				require.Equal(t, 200, w.Code, w.Body.String())
				require.Equal(t, 1, marked)
				require.EqualValues(t, 2, hook.n.Load(), "one lookup, one bind")
				b, ok := contLookupBinding(t, f.cont, contProtocolREST, "rsp_1")
				require.True(t, ok)
				require.Equal(t, pin, b.Egress, "exact alias ID, even with a single active spec")
				if how == "cold pin" {
					require.Len(t, lines[1].requested(), 1)
				}
			} else {
				require.Equal(t, 409, w.Code, w.Body.String())
				require.Zero(t, hits)
				require.EqualValues(t, 1, hook.n.Load())
			}
			ri, _ := f.sched.Runtime(a.ID)
			require.Zero(t, ri.Concurrency)
		})
	}
}

func TestContinuationRESTCreateACKCanonicalIdentity(t *testing.T) {
	_, s, hook := contFixture(t)
	var hits atomic.Int32
	var authSeen atomic.Value
	up := contUpstream(t, "resp_create_1", "sk-acc1", "", &hits, &authSeen)
	defer up.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	p := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{contAcc(1, tpl, "sk-acc1", up.URL)}, s)

	w := httptest.NewRecorder()
	p.HandleResponses(w, contResponsesReq(`{"model":"gpt-4o","input":"hi"}`))
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), "resp_create_1")
	// Counted BEFORE the verification lookup: the store is Redis-authoritative
	// (no L1), so the test's own Lookup would add a command of its own.
	require.Equal(t, int64(1), hook.n.Load(), "one create command per Responses request (warm scripts)")

	b, ok := contLookupBinding(t, s, contProtocolREST, "resp_create_1")
	require.True(t, ok, "created response id must be bound before visibility")
	require.Equal(t, int64(1), b.AccountID)
	require.Equal(t, int64(1), b.IdentityRevision)
	wantFP, err := domain.AccountCandidateFingerprint(contAcc(1, tpl, "sk-acc1", up.URL))
	require.NoError(t, err)
	require.Equal(t, wantFP, b.Fingerprint, "binding fingerprint must be the canonical candidate fingerprint")
}

func TestContinuationOrdinaryRequestsZeroRedis(t *testing.T) {
	_, s, hook := contFixture(t)
	var hits atomic.Int32
	var authSeen atomic.Value
	up := contUpstream(t, "resp_x", "sk-upstream", "", &hits, &authSeen)
	defer up.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"}}
	p := contProxy(t, domain.FormatOpenAIChat, []*domain.Account{contAcc(1, tpl, "sk-acc1", up.URL)}, s)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	w := httptest.NewRecorder()
	p.HandleChat(w, req)
	require.Equal(t, 200, w.Code)
	require.Zero(t, hook.n.Load(), "ordinary chat requests must issue zero Redis commands")
}

// waitBinding polls until the async bind worker has persisted a binding (explicit
// write barrier — the handler returning no longer implies the binding landed).
func waitBinding(t *testing.T, s *continuation.Store, tag, id string) *continuation.Binding {
	t.Helper()
	var got *continuation.Binding
	require.Eventually(t, func() bool {
		b, ok := contLookupBinding(t, s, tag, id)
		if ok {
			got = b
		}
		return ok
	}, 5*time.Second, 5*time.Millisecond, "binding %s/%s must land asynchronously", tag, id)
	return got
}

func TestContinuationStreamFramesVisibleImmediately(t *testing.T) {
	_, s, _ := contFixture(t)
	var hits atomic.Int32
	var authSeen atomic.Value
	up := contUpstream(t, "resp_stream_1", "sk-acc1", "", &hits, &authSeen)
	defer up.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	w := startTestContBind(t, s, ContBindConfig{})
	p := contProxyBind(t, domain.FormatOpenAIResponses, []*domain.Account{contAcc(1, tpl, "sk-acc1", up.URL)}, s, w)

	rec := httptest.NewRecorder()
	p.HandleResponses(rec, contResponsesReq(`{"model":"gpt-4o","stream":true,"input":"hi"}`))
	require.Equal(t, 200, rec.Code)
	// No gate: business frames (and the id) are visible as soon as written.
	require.Contains(t, rec.Body.String(), "resp_stream_1", "business frames must not wait for Redis")
	require.Contains(t, rec.Body.String(), "response.created")
	// Binding lands asynchronously via the worker (explicit barrier).
	b := waitBinding(t, s, contProtocolREST, "resp_stream_1")
	require.Equal(t, int64(1), b.AccountID)
}

func TestContinuationStreamIdlessFramesVisible(t *testing.T) {
	_, s, _ := contFixture(t)
	// Upstream streams > the old gate cap of id-less frames before any response id.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		junk := strings.Repeat("x", 2048)
		for range 8 {
			fmt.Fprintf(w, "event: response.keepalive\ndata: {\"type\":\"response.keepalive\",\"pad\":%q}\n\n", junk)
			fl.Flush()
		}
		fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_late\"}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer up.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	w := startTestContBind(t, s, ContBindConfig{})
	p := contProxyBind(t, domain.FormatOpenAIResponses, []*domain.Account{contAcc(1, tpl, "sk-acc1", up.URL)}, s, w)

	rec := httptest.NewRecorder()
	p.HandleResponses(rec, contResponsesReq(`{"model":"gpt-4o","stream":true,"input":"hi"}`))
	require.Equal(t, 200, rec.Code)
	require.Contains(t, rec.Body.String(), "keepalive", "id-less frames must flow to the client immediately")
	require.Contains(t, rec.Body.String(), "resp_late", "the late id frame must not be discarded")
	b := waitBinding(t, s, contProtocolREST, "resp_late")
	require.Equal(t, int64(1), b.AccountID)
}

func TestContinuationStreamRedisDownStillVisible(t *testing.T) {
	mr, s, _ := contFixture(t)
	var hits atomic.Int32
	var authSeen atomic.Value
	up := contUpstream(t, "resp_stream_down", "sk-acc1", "", &hits, &authSeen)
	defer up.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	w := startTestContBind(t, s, ContBindConfig{})
	p := contProxyBind(t, domain.FormatOpenAIResponses, []*domain.Account{contAcc(1, tpl, "sk-acc1", up.URL)}, s, w)

	mr.Close() // Redis 故障：绑定批次失败，但业务帧仍立即下行，失败只计数

	rec := httptest.NewRecorder()
	p.HandleResponses(rec, contResponsesReq(`{"model":"gpt-4o","stream":true,"input":"hi"}`))
	require.Equal(t, 200, rec.Code, "async bind failure must not rewrite the current response")
	require.Contains(t, rec.Body.String(), "resp_stream_down", "unbound id still reaches the client (no gate)")
	require.Contains(t, rec.Body.String(), "response.created")
	require.Eventually(t, func() bool { return w.Failed() > 0 }, 5*time.Second, 5*time.Millisecond, "batch failure must be counted")
}

// TestContinuationStreamCrossInstancePin is the ① acceptance path: a STREAM is
// produced on instance 1, its binding is persisted by the async worker (explicit
// barrier), and instance 2 resolves previous_response_id to the bound account.
func TestContinuationStreamCrossInstancePin(t *testing.T) {
	mr, s1, _ := contFixture(t)
	c2, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c2) })
	s2, err := continuation.New(c2, "cont-test-secret-0123456789")
	require.NoError(t, err)

	var hits1, hits2 atomic.Int32
	var auth1, auth2 atomic.Value
	up1 := contUpstream(t, "resp_stream_gen", "sk-acc1", "", &hits1, &auth1)
	defer up1.Close()
	up2 := contUpstream(t, "resp_stream_other", "sk-acc2", "", &hits2, &auth2)
	defer up2.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up1.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	acc1 := contAcc(1, tpl, "sk-acc1", up1.URL)
	acc2 := contAcc(2, tpl, "sk-acc2", up2.URL)

	// Instance 1 produces a STREAM; the worker persists the binding.
	w := startTestContBind(t, s1, ContBindConfig{})
	p1 := contProxyBind(t, domain.FormatOpenAIResponses, []*domain.Account{acc1, acc2}, s1, w)
	rec := httptest.NewRecorder()
	p1.HandleResponses(rec, contResponsesReq(`{"model":"gpt-4o","stream":true,"input":"hi"}`))
	require.Equal(t, 200, rec.Code)
	require.Contains(t, rec.Body.String(), "resp_stream_gen")
	waitBinding(t, s1, contProtocolREST, "resp_stream_gen") // explicit write barrier

	// Instance 2 continues: pinned to account 1 despite an acc2-first plan.
	p2 := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{acc2, acc1}, s2)
	w2 := httptest.NewRecorder()
	p2.HandleResponses(w2, contResponsesReq(`{"model":"gpt-4o","input":"again","previous_response_id":"resp_stream_gen"}`))
	require.Equal(t, 200, w2.Code, "body=%s", w2.Body.String())
	require.EqualValues(t, 0, hits2.Load(), "pinned continuation must not touch the preferred-but-unbound account")
	require.EqualValues(t, 2, hits1.Load(), "continuation must dispatch to the bound account")
	require.Equal(t, "Bearer sk-acc1", auth1.Load().(string))
}

// --- REST continuation (lookup + pin) side ---

func TestContinuationCrossInstancePin(t *testing.T) {
	mr, s1, _ := contFixture(t)
	c2, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c2) })
	s2, err := continuation.New(c2, "cont-test-secret-0123456789")
	require.NoError(t, err)

	var hits1, hits2 atomic.Int32
	var auth1, auth2 atomic.Value
	up1 := contUpstream(t, "resp_gen_1", "sk-acc1", "", &hits1, &auth1)
	defer up1.Close()
	up2 := contUpstream(t, "resp_gen_2", "sk-acc2", "", &hits2, &auth2)
	defer up2.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up1.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	acc1 := contAcc(1, tpl, "sk-acc1", up1.URL)
	acc2 := contAcc(2, tpl, "sk-acc2", up2.URL)

	// Instance 1 produces the first response (plan prefers account 1).
	p1 := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{acc1, acc2}, s1)
	w := httptest.NewRecorder()
	p1.HandleResponses(w, contResponsesReq(`{"model":"gpt-4o","input":"hi"}`))
	require.Equal(t, 200, w.Code)
	require.EqualValues(t, 1, hits1.Load())

	// Instance 2 continues: the binding pins account 2… wait, account 1 owns
	// the binding; the pin must dispatch to account 1 even though this test
	// asserts cross-instance resolution.
	p2 := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{acc2, acc1}, s2) // plan prefers acc2
	w2 := httptest.NewRecorder()
	p2.HandleResponses(w2, contResponsesReq(`{"model":"gpt-4o","input":"again","previous_response_id":"resp_gen_1"}`))
	require.Equal(t, 200, w2.Code, "body=%s", w2.Body.String())
	require.EqualValues(t, 0, hits2.Load(), "pinned continuation must not touch the preferred-but-unbound account")
	require.EqualValues(t, 2, hits1.Load(), "continuation must dispatch to the bound account")
	require.Equal(t, "Bearer sk-acc1", auth1.Load().(string))
}

// failover_attempts=1: the initial unbound reservation and every skipped
// unbound candidate must not consume the single attempt slot — the pin scan
// reaches the bound account behind them (regression: skipped reservations
// burned ordinal, so the bound candidate failed closed with 409).
func TestContinuationMaxAttemptsOneReachesBoundAccount(t *testing.T) {
	mr, s1, _ := contFixture(t)
	c2, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c2) })
	s2, err := continuation.New(c2, "cont-test-secret-0123456789")
	require.NoError(t, err)

	var hits1, hits2 atomic.Int32
	var auth1, auth2 atomic.Value
	up1 := contUpstream(t, "resp_single", "sk-acc1", "", &hits1, &auth1)
	defer up1.Close()
	up2 := contUpstream(t, "resp_other", "sk-acc2", "", &hits2, &auth2)
	defer up2.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up1.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	acc1 := contAcc(1, tpl, "sk-acc1", up1.URL)
	acc2 := contAcc(2, tpl, "sk-acc2", up2.URL)

	p1 := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{acc1, acc2}, s1)
	w := httptest.NewRecorder()
	p1.HandleResponses(w, contResponsesReq(`{"model":"gpt-4o","input":"hi"}`))
	require.Equal(t, 200, w.Code)
	require.EqualValues(t, 1, hits1.Load())

	p2 := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{acc2, acc1}, s2) // plan prefers acc2
	p2.cfg.FailoverAttempts = 1
	w2 := httptest.NewRecorder()
	p2.HandleResponses(w2, contResponsesReq(`{"model":"gpt-4o","input":"again","previous_response_id":"resp_single"}`))
	require.Equal(t, 200, w2.Code, "body=%s", w2.Body.String())
	require.EqualValues(t, 0, hits2.Load(), "the single attempt slot belongs to the bound account, never the unbound preference")
	require.EqualValues(t, 2, hits1.Load(), "continuation must dispatch to the bound account")
}

func TestContinuationMissingFailClosed(t *testing.T) {
	_, s, _ := contFixture(t)
	var hits atomic.Int32
	var authSeen atomic.Value
	up := contUpstream(t, "resp_nope", "sk-acc1", "", &hits, &authSeen)
	defer up.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	p := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{contAcc(1, tpl, "sk-acc1", up.URL)}, s)

	w := httptest.NewRecorder()
	p.HandleResponses(w, contResponsesReq(`{"model":"gpt-4o","input":"hi","previous_response_id":"resp_missing"}`))
	require.Equal(t, http.StatusGone, w.Code)
	require.Zero(t, hits.Load(), "unresolvable continuation must never dispatch")
	require.NotContains(t, w.Body.String(), "resp_missing", "no raw ids in errors")
}

func TestContinuationExpiredFailClosed(t *testing.T) {
	mr, s, _ := contFixture(t)
	var hits atomic.Int32
	var authSeen atomic.Value
	up := contUpstream(t, "resp_exp", "sk-acc1", "", &hits, &authSeen)
	defer up.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	p := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{contAcc(1, tpl, "sk-acc1", up.URL)}, s)

	w := httptest.NewRecorder()
	p.HandleResponses(w, contResponsesReq(`{"model":"gpt-4o","input":"hi"}`))
	require.Equal(t, 200, w.Code)
	mr.FastForward(continuation.TTL + time.Hour)

	// Fresh binding authority (second instance / cold): the Redis key is
	// gone → 410, never dispatch. The producing store's mirrors the real
	// 24h deadline (putAt start+TTL) — miniredis FastForward cannot expire an
	// in-process deadline, and production never outlives the Redis TTL.
	c2, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c2) })
	s2, err := continuation.New(c2, "cont-test-secret-0123456789")
	require.NoError(t, err)
	p2 := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{contAcc(1, tpl, "sk-acc1", up.URL)}, s2)
	w2 := httptest.NewRecorder()
	p2.HandleResponses(w2, contResponsesReq(`{"model":"gpt-4o","input":"hi","previous_response_id":"resp_exp"}`))
	require.Equal(t, http.StatusGone, w2.Code)
	require.EqualValues(t, 1, hits.Load(), "expired binding must not dispatch")
}

func TestContinuationRevisionStaleFailClosed(t *testing.T) {
	_, s, _ := contFixture(t)
	var hits atomic.Int32
	var authSeen atomic.Value
	up := contUpstream(t, "resp_rev", "sk-acc1", "", &hits, &authSeen)
	defer up.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	acc := contAcc(1, tpl, "sk-acc1", up.URL)
	p := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{acc}, s)

	w := httptest.NewRecorder()
	p.HandleResponses(w, contResponsesReq(`{"model":"gpt-4o","input":"hi"}`))
	require.Equal(t, 200, w.Code)

	// C 是客户端 CAS 令牌，**不是**身份代际：只推进 C 不得使绑定失效
	// （四代模型：绑定按 (I=指纹, K) 围栏，C 只围栏管理员写入）。
	acc.LifecycleRevision = 2
	require.NoError(t, p.sched.InvalidateAllSync())
	publishTestRoutes(t, p.sched)
	wC := httptest.NewRecorder()
	p.HandleResponses(wC, contResponsesReq(`{"model":"gpt-4o","input":"hi","previous_response_id":"resp_rev"}`))
	require.Equal(t, 200, wC.Code, "C bump must not fence the continuation binding")
	require.EqualValues(t, 2, hits.Load(), "C bump must still dispatch on the bound account")

	// K（身份代际）推进才使绑定失效：陈旧绑定 fail closed 且不再派发。
	acc.IdentityRevision = 2
	require.NoError(t, p.sched.InvalidateAllSync())
	publishTestRoutes(t, p.sched)
	w2 := httptest.NewRecorder()
	p.HandleResponses(w2, contResponsesReq(`{"model":"gpt-4o","input":"hi","previous_response_id":"resp_rev"}`))
	require.Equal(t, http.StatusConflict, w2.Code)
	require.EqualValues(t, 2, hits.Load(), "stale identity revision must fail closed without dispatch")
}

func TestContinuationCreateConflictFailClosed(t *testing.T) {
	_, s, _ := contFixture(t)
	// Pre-bind the id to a foreign account identity: the real create conflicts.
	foreign := contFP(t, 999, "sk-foreign")
	_, err := s.CreateOrRefresh(context.Background(), 1, 10, contRouteID(t, domain.FormatOpenAIResponses, "gpt-4o", domain.OpResponses), contProtocolREST, "resp_dup", 999, foreign, 1)
	require.NoError(t, err)

	var hits atomic.Int32
	var authSeen atomic.Value
	up := contUpstream(t, "resp_dup", "sk-acc1", "", &hits, &authSeen)
	defer up.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	p := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{contAcc(1, tpl, "sk-acc1", up.URL)}, s)

	w := httptest.NewRecorder()
	p.HandleResponses(w, contResponsesReq(`{"model":"gpt-4o","input":"hi"}`))
	require.Equal(t, http.StatusBadGateway, w.Code)
	require.NotContains(t, w.Body.String(), "resp_dup", "conflicted id must never become visible")
}

func TestContinuationRedisDownFailClosed(t *testing.T) {
	mr, s, _ := contFixture(t)
	var hits atomic.Int32
	var authSeen atomic.Value
	up := contUpstream(t, "resp_down", "sk-acc1", "", &hits, &authSeen)
	defer up.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	p := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{contAcc(1, tpl, "sk-acc1", up.URL)}, s)

	oldTO := contOpTimeout
	contOpTimeout = 300 * time.Millisecond
	t.Cleanup(func() { contOpTimeout = oldTO })
	mr.Close()

	w := httptest.NewRecorder()
	p.HandleResponses(w, contResponsesReq(`{"model":"gpt-4o","input":"hi"}`))
	require.NotEqual(t, 200, w.Code, "Redis outage must fail closed on create")
	require.NotContains(t, w.Body.String(), "resp_down", "unbound id must not leak")

	w2 := httptest.NewRecorder()
	p.HandleResponses(w2, contResponsesReq(`{"model":"gpt-4o","input":"hi","previous_response_id":"resp_any"}`))
	require.Equal(t, http.StatusServiceUnavailable, w2.Code)
	// The create above consumed exactly one upstream hit (ACK-before-visible
	// dials first, then discards on bind failure); the failed lookup must add
	// no dispatch of its own.
	require.EqualValues(t, 1, hits.Load(), "fail-closed lookup must not dispatch")
}

// --- no migration (hard continuation) ---

func TestContinuationHardFailureNeverMigrates(t *testing.T) {
	mr, s1, _ := contFixture(t)
	c2, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c2) })
	s2, err := continuation.New(c2, "cont-test-secret-0123456789")
	require.NoError(t, err)

	var hits1, hits2 atomic.Int32
	var auth1, auth2 atomic.Value
	upBound := contUpstream(t, "resp_h", "sk-acc1", "500-after-1", &hits1, &auth1)
	defer upBound.Close()
	upOther := contUpstream(t, "resp_other", "sk-acc2", "", &hits2, &auth2)
	defer upOther.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: upBound.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	acc1 := contAcc(1, tpl, "sk-acc1", upBound.URL)
	acc2 := contAcc(2, tpl, "sk-acc2", upOther.URL)

	p1 := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{acc1, acc2}, s1)
	w := httptest.NewRecorder()
	p1.HandleResponses(w, contResponsesReq(`{"model":"gpt-4o","input":"hi"}`))
	require.Equal(t, 200, w.Code)

	// Continuation pinned to account 1 (the bound one, now failing): the
	// request must fail closed on the bound account — never migrate.
	p2 := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{acc2, acc1}, s2)
	w2 := httptest.NewRecorder()
	p2.HandleResponses(w2, contResponsesReq(`{"model":"gpt-4o","input":"hi","previous_response_id":"resp_h"}`))
	// Bound-account 500 reaches the client as the gateway-wide normalized 5xx
	// (seed-5xx: 502 "Upstream request failed") — continuation never changes
	// error normalization. The hard guarantee is the dispatch accounting below.
	require.Equal(t, http.StatusBadGateway, w2.Code)
	require.EqualValues(t, 2, hits1.Load(), "exactly one dispatch on the pinned account")
	require.EqualValues(t, 0, hits2.Load(), "no migration to another account")
}

func TestContinuationHard429NeverMigrates(t *testing.T) {
	mr, s1, _ := contFixture(t)
	c2, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c2) })
	s2, err := continuation.New(c2, "cont-test-secret-0123456789")
	require.NoError(t, err)
	var hits1, hits2 atomic.Int32
	var auth1, auth2 atomic.Value
	upBound := contUpstream(t, "resp_429", "sk-acc1", "429-after-1", &hits1, &auth1)
	defer upBound.Close()
	upOther := contUpstream(t, "resp_other", "sk-acc2", "", &hits2, &auth2)
	defer upOther.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: upBound.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	acc1 := contAcc(1, tpl, "sk-acc1", upBound.URL)
	acc2 := contAcc(2, tpl, "sk-acc2", upOther.URL)
	p1 := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{acc1, acc2}, s1)
	w := httptest.NewRecorder()
	p1.HandleResponses(w, contResponsesReq(`{"model":"gpt-4o","input":"hi"}`))
	require.Equal(t, 200, w.Code)
	p2 := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{acc2, acc1}, s2)
	w2 := httptest.NewRecorder()
	p2.HandleResponses(w2, contResponsesReq(`{"model":"gpt-4o","input":"hi","previous_response_id":"resp_429"}`))
	require.Equal(t, http.StatusTooManyRequests, w2.Code)
	require.EqualValues(t, 2, hits1.Load(), "hard 429 is terminal: no failover")
	require.EqualValues(t, 0, hits2.Load())
}

func TestCanRetry_HardContinuationNetworkNeverMigrates(t *testing.T) {
	o := outcomeForKind("not_sent", CallerResponses, true)
	require.False(t, CanRetry(CallerResponses, o), "hard continuation must never migrate, even pre-send")
	ordinary := outcomeForKind("not_sent", CallerResponses, false)
	require.True(t, CanRetry(CallerResponses, ordinary), "ordinary not-sent network stays retryable")
}

// --- WS side ---

// contFakeWS records the account credential and streams created/completed.
func contFakeWS(t *testing.T, respID string, hits *atomic.Int32, authSeen *atomic.Value, mode string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		authSeen.Store(r.Header.Get("Authorization"))
		if mode == "silent" { // accept, never send a frame
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			<-r.Context().Done()
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := context.Background()
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"response.created","response":{"id":"`+respID+`","model":"gpt-4o"}}`))
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"response.output_text.delta","delta":"hi"}`))
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"`+respID+`","usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`))
		_ = c.Close(websocket.StatusNormalClosure, "")
	}))
}

func contWSServer(t *testing.T, p *Proxy) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(p.HandleResponsesWS))
	t.Cleanup(srv.Close)
	return srv
}

func contWSDial(t *testing.T, srv *httptest.Server) *websocket.Conn {
	t.Helper()
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/responses"
	c, _, err := websocket.Dial(context.Background(), u, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer ck-1"}},
	})
	require.NoError(t, err)
	return c
}

func TestContinuationWSCreateACK(t *testing.T) {
	_, s, _ := contFixture(t)
	var hits atomic.Int32
	var authSeen atomic.Value
	up := contFakeWS(t, "rsp_ws_1", &hits, &authSeen, "")
	defer up.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponsesWS}, Models: []string{"gpt-4o"}}
	p := contProxy(t, domain.FormatOpenAIResponsesWS, []*domain.Account{contAcc(1, tpl, "sk-acc1", up.URL)}, s)
	srv := contWSServer(t, p)

	c := contWSDial(t, srv)
	defer c.CloseNow()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, c.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	for range 3 {
		_, f, err := c.Read(ctx)
		require.NoError(t, err)
		require.NotContains(t, string(f), `"type":"error"`)
	}
	b, ok := contLookupBinding(t, s, contProtocolWS, "rsp_ws_1")
	require.True(t, ok, "WS response id must be bound before frames reach the client")
	require.Equal(t, int64(1), b.AccountID)
	require.Equal(t, int64(1), b.IdentityRevision)
}

func TestContinuationWSPinAndMissingFailClosed(t *testing.T) {
	mr, s1, _ := contFixture(t)
	c2, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c2) })
	s2, err := continuation.New(c2, "cont-test-secret-0123456789")
	require.NoError(t, err)
	var hits1, hits2 atomic.Int32
	var auth1, auth2 atomic.Value
	up1 := contFakeWS(t, "rsp_ws_a", &hits1, &auth1, "")
	defer up1.Close()
	up2 := contFakeWS(t, "rsp_ws_b", &hits2, &auth2, "")
	defer up2.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up1.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponsesWS}, Models: []string{"gpt-4o"}}
	acc1 := contAcc(1, tpl, "sk-acc1", up1.URL)
	acc2 := contAcc(2, tpl, "sk-acc2", up2.URL)

	p1 := contProxy(t, domain.FormatOpenAIResponsesWS, []*domain.Account{acc1, acc2}, s1)
	srv1 := contWSServer(t, p1)
	c := contWSDial(t, srv1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, c.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	for range 3 {
		_, _, err := c.Read(ctx)
		require.NoError(t, err)
	}
	c.CloseNow()
	require.EqualValues(t, 1, hits1.Load())

	// Continuation on another instance: pinned to account 1 despite acc2-first plan.
	p2 := contProxy(t, domain.FormatOpenAIResponsesWS, []*domain.Account{acc2, acc1}, s2)
	srv2 := contWSServer(t, p2)
	c2conn := contWSDial(t, srv2)
	require.NoError(t, c2conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-4o","input":"again","previous_response_id":"rsp_ws_a"}`)))
	for range 3 {
		_, _, err := c2conn.Read(ctx)
		require.NoError(t, err)
	}
	c2conn.CloseNow()
	require.EqualValues(t, 0, hits2.Load(), "pinned WS continuation must not touch the unbound account")
	require.EqualValues(t, 2, hits1.Load())

	// Missing binding: error frame, no dial.
	c3 := contWSDial(t, srv2)
	require.NoError(t, c3.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-4o","input":"x","previous_response_id":"rsp_missing"}`)))
	_, f, err := c3.Read(ctx)
	if err == nil {
		require.Contains(t, string(f), `"type":"error"`, "unresolvable WS continuation must fail closed with an error frame")
		require.NotContains(t, string(f), "rsp_missing")
	}
	c3.CloseNow()
	require.EqualValues(t, 2, hits1.Load(), "fail-closed continuation must not dial upstream")
}

func TestContinuationWSAckFailClosed(t *testing.T) {
	mr, s, _ := contFixture(t)
	var hits atomic.Int32
	var authSeen atomic.Value
	up := contFakeWS(t, "rsp_ws_dead", &hits, &authSeen, "")
	defer up.Close()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponsesWS}, Models: []string{"gpt-4o"}}
	p := contProxy(t, domain.FormatOpenAIResponsesWS, []*domain.Account{contAcc(1, tpl, "sk-acc1", up.URL)}, s)
	srv := contWSServer(t, p)

	oldTO := contOpTimeout
	contOpTimeout = 300 * time.Millisecond
	t.Cleanup(func() { contOpTimeout = oldTO })
	mr.Close() // Redis outage: the created frame must never reach the client

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := contWSDial(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	_, f, err := c.Read(ctx)
	require.NoError(t, err, "gateway must surface a terminal error frame")
	require.Contains(t, string(f), `"type":"error"`)
	require.NotContains(t, string(f), "rsp_ws_dead", "unbound id must not leak")
}
