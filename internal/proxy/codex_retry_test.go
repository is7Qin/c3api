// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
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
	"github.com/is7qin/c3api/pkg/aiclient"
	"github.com/is7qin/c3api/pkg/egressapi"
)

const (
	retryTurn    = `{"type":"error","status":429,"error":{"code":"turn_rate_limit_exceeded","type":"rate_limit_error","message":"busy"}}`
	retryRequest = `{"model":"gpt-4o","input":"fixture","stream":true}`
	retryDelta   = `{"type":"response.output_text.delta","delta":"hello"}`
)

// Run real dispatch and SDK paths, with separate, synchronously drained stores.
type retryFixture struct {
	admissionFixture
	universe   bool // only reentry fixtures certify the complete account set
	errs       captureLogStore
	failures   fakeFailureStore
	health     retryHealthSink
	bpsTable   *sdkbridge.BPSClientTable
	codexTable *sdkbridge.ClientTable
}

// Both adapters need the scheduler's actual resource generation. An unmanaged
// client would lose the 426 cooldown between dispatches on the same thread.
func (f *retryFixture) Accounts() []int64 {
	ids := append(f.bpsTable.Accounts(), f.codexTable.Accounts()...)
	slices.Sort(ids)
	return slices.Compact(ids)
}

func (f *retryFixture) ApplyBatch(batch domain.ResourceBatch) domain.ResourceApplyStatus {
	if status := f.bpsTable.ApplyBatch(batch); status != domain.ResourceInstalled {
		return status
	}
	return f.codexTable.ApplyBatch(batch)
}

type retryHealthSink struct {
	recordingHealthSink
	message atomic.Pointer[string]
}

func (s *retryHealthSink) Throttle(ev rule.Event, th domain.ThrottleAction) error {
	s.message.Store(new(ev.ErrorMessage))
	return s.recordingHealthSink.Throttle(ev, th)
}

func newRetryFixture(t testing.TB, rt http.RoundTripper, transport domain.CodexResponsesTransport, n int, seed bool, rules ...domain.Rule) *retryFixture {
	t.Helper()
	if !seed && len(rules) == 0 {
		rules = []domain.Rule{{Name: "fixture", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("429")}}}
	}
	return newRetryFixtureWithProxy(t, rt, transport, n, nil, rules...)
}

func newRetryFixtureWithProxy(t testing.TB, rt http.RoundTripper, transport domain.CodexResponsesTransport, n int, proxy *domain.Proxy, rules ...domain.Rule) *retryFixture {
	t.Helper()
	store := &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}
	for _, r := range rules {
		_, err := store.CreateRule(t.Context(), r)
		require.NoError(t, err)
	}
	f := &retryFixture{}
	f.setupRetry(t, rt, transport, n, proxy, rule.New(rule.Config{}, store, nil, &f.health, nil))
	return f
}

func (f *retryFixture) setupRetry(t testing.TB, rt http.RoundTripper, transport domain.CodexResponsesTransport, n int, proxy *domain.Proxy, re *rule.RuleEngine) {
	t.Helper()
	require.NotNil(t, rt)
	tpl := &domain.Template{ID: 1, Name: "codex", CredentialType: credential.TypeCodexOAuth, CodexResponsesTransport: transport,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS}, Models: []string{"gpt-4o"}}
	var ids []int64
	for i := range n {
		id := int64(i + 1)
		ids = append(ids, id)
		f.accounts = append(f.accounts, &domain.Account{ID: id, TemplateID: 1, Template: tpl, Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 1,
			Ext: codexWSExt(id, fmt.Sprintf("test-%d", id), fmt.Sprintf("fixture-%d", id))})
	}
	require.NoError(t, re.Reload(t.Context()))
	pool := testEgressPool(rt)
	f.bpsTable = sdkbridge.NewBPSClientTable(pool)
	f.codexTable = sdkbridge.NewClientTable()
	t.Cleanup(func() {
		batch := domain.ResourceBatch{Gen: ^uint64(0)}
		for _, id := range f.codexTable.Accounts() {
			batch.Directives = append(batch.Directives, domain.AccountResourceDirective{AccountID: id, Action: domain.ResourceDelete})
		}
		f.codexTable.ApplyBatch(batch)
		// The fixture can claim a fallback even when no logger is attached.
		wsFallbackGate.Range(func(k, _ any) bool {
			if k.(wsFallbackKey).templateID == tpl.ID {
				wsFallbackGate.Delete(k)
			}
			return true
		})
	})
	scfg := scheduler.Config{SyncInterval: time.Hour, Egress: pool, ClientResources: f, RetireThread: f.codexTable.RetireThread}
	if proxy != nil {
		client := *pool.Direct() // preserve the loopback transport for the named egress
		client.Spec = proxy.EgressSpec()
		scfg.Egress = staticEgressPool{client: &client}
		for _, a := range f.accounts {
			a.ProxyID, a.Proxy = &proxy.ID, proxy
		}
	}
	group := noopLoader{accs: map[int64][]*domain.Account{10: f.accounts}}
	var loader scheduler.Loader = group
	if f.universe {
		for _, a := range f.accounts {
			a.Ext.BindingID = a.ID + 100
		}
		loader = wsUniverse{group}
	}
	s := scheduler.New(scfg, loader, re, nil, nil, nil, nil)
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": activeKey(1, 1, 10)}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(t.Context()))
	cfg := Config{MaxBodySize: 1 << 20, FailoverAttempts: 3, UpstreamTimeout: 15 * time.Second, UpstreamStreamTimeout: 20 * time.Second, UsageCapture: true, ConcurrencyWaitTimeout: time.Second, MaxWaiting: 4}
	rec := usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour}, &f.logs, nil)
	errlog := usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, FlushInterval: time.Hour}, &f.errs, nil)
	codex := sdkbridge.NewCodex(sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{Store: &f.failures, Failer: s}), pool, f.codexTable, sdkbridge.RotationDeps{}, sdkbridge.Options{WSFallbackObserver: CaptureCodexWSFallback})
	f.Proxy = New(cfg, s, rec, nil, auth, nil, nil, errlog, Deps{Codex: codex})
	require.NoError(t, s.InvalidateAllSync())
	publishTestRoutes(t, s)
	pinWSRoute(f.Proxy, ids...)
	f.key("ck-1", 1)
	f.SetAttemptLogs(&f.attempts)
}

func (f *retryFixture) serve(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	AIRouter(f.Proxy).ServeHTTP(w, r)
	return w
}

// Capture the real SDK error and, for read failures, its originating stream.
func (f *retryFixture) streamFailure(t *testing.T, transport domain.CodexResponsesTransport) (io.ReadCloser, error) {
	t.Helper()
	sel, _ := f.hold(t, domain.FormatOpenAIResponses)
	defer sel.HandleOrDetached().Release()
	cred := sel.HandleOrDetached().Credential()
	prep, call, err := f.codexRequestPrep(t.Context(), sel, &cred, []byte(retryRequest))
	require.NoError(t, err)
	resp, err := f.codex.StreamBodyCall(t.Context(), prep, sel.Egress, call, transport)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, resp.Body)
	require.Error(t, err)
	return resp.Body, err
}

func (f *retryFixture) requireReleased(t *testing.T) {
	t.Helper()
	require.Zero(t, f.Inflight())
	require.Zero(t, f.auth.InFlightUsers()[1])
	require.Zero(t, f.auth.gate.store.Load().keys[1].Load())
	if f.waiting != nil {
		n, b := f.waiting.Depth()
		require.Zero(t, n)
		require.Zero(t, b)
	}
	for _, a := range f.accounts {
		ri, ok := f.sched.Runtime(a.ID)
		require.True(t, ok)
		require.Zero(t, ri.Concurrency)
	}
	requireNoAccount(t, f.Proxy, "")
}

func (f *retryFixture) drain(t *testing.T, attempts, status int) *domain.UsageLog {
	t.Helper()
	us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	require.Len(t, f.attempts.snapshot(), attempts)
	f.requireReleased(t)
	if status == 200 {
		require.Empty(t, es)
		require.Len(t, us, 1)
		require.Equal(t, domain.ErrNone, us[0].ErrorType)
		return us[0]
	}
	require.Empty(t, us)
	require.Len(t, es, 1)
	require.Equal(t, status, es[0].StatusCode)
	require.Zero(t, es[0].Cost)
	return es[0]
}

func retryRefusal(r *http.Request, hint string) *http.Response {
	h := http.Header{}
	if hint != "" {
		h.Set("Retry-After", hint)
	}
	return &http.Response{Request: r, StatusCode: 429, Header: h, Body: io.NopCloser(strings.NewReader(retryTurn)), ContentLength: int64(len(retryTurn))}
}

// Exercise the SDK on the selected line without opening a connection.
type retryLineTransport struct {
	ports []string
	post  func(*http.Request) *http.Response
}

func (*retryLineTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected direct request")
}

func (tr *retryLineTransport) CloneWithProxy(proxy func(*http.Request) (*url.URL, error)) http.RoundTripper {
	return roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		u, err := proxy(r)
		if err != nil {
			return nil, err
		}
		tr.ports = append(tr.ports, u.Port())
		if tr.post != nil {
			return tr.post(r), nil
		}
		if len(tr.ports) == 1 {
			return retryRefusal(r, "2"), nil
		}
		return retryRefusal(r, "19"), nil
	})
}

func TestRetryPreviousEgress(t *testing.T) {
	for _, tc := range []struct {
		name           string
		slots          int
		single, change bool
		want           int
	}{
		{"different slot", 2, false, false, 1},
		{"unavailable", 1, false, false, 1},
		{"different spec", 1, false, true, 1},
		{"different spec single", 1, true, true, 1},
		{"same line", 1, false, false, 2},
		{"same line single", 1, true, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tr := &retryLineTransport{}
				f := newRetryFixture(t, tr, domain.CodexResponsesTransportWS, 1, false)
				a := f.accounts[0]
				a.MaxConcurrency = tc.slots
				a.Proxy = &domain.Proxy{ID: 7, Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 7007, Enabled: true}
				a.ProxyID = &a.Proxy.ID
				if !tc.single {
					a.AdditionalProxyIDs = []int64{8}
					a.AdditionalProxies = []*domain.Proxy{{ID: 8, Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 7008, Enabled: true}}
				}
				f.reload(t)
				q, flow := wireObserverHarness(t, f.Proxy)
				started := time.Now()
				result := make(chan *httptest.ResponseRecorder, 1)
				go func() { result <- f.serve(contResponsesReq(retryRequest)) }()
				synctest.Wait()
				n, _ := f.waiting.Depth()
				require.Equal(t, 1, n)
				require.Len(t, f.attempts.snapshot(), 1)
				ri, ok := f.sched.Runtime(a.ID)
				require.True(t, ok)
				require.Zero(t, ri.Concurrency)
				require.Zero(t, q.GlobalInflight())
				if tc.name == "unavailable" {
					sel, plan, _, err := f.selectWithPlan(10, domain.FormatOpenAIResponses, "gpt-4o", scheduler.AttemptPlanIdentity{}, scheduler.Execution{})
					require.NoError(t, err)
					require.NoError(t, scheduler.FinalizeEgress(&plan, sel, scheduler.EgressHint{}))
					require.True(t, scheduler.NoteProxyFailure(&plan, &egressapi.ProxyFailure{Key: a.Proxy.EgressSpec().Key()}, time.Now()))
					sel.Handle.Release()
				}
				if tc.change {
					changed := *a.Proxy
					changed.Port += 10
					a.Proxy = &changed
					f.reload(t)
				}
				w := <-result
				require.Equal(t, 429, w.Code)
				require.GreaterOrEqual(t, time.Since(started), 2*time.Second)
				require.Less(t, time.Since(started), 3*time.Second)
				require.Len(t, tr.ports, tc.want)
				if tc.slots == 2 {
					require.Equal(t, "7008", tr.ports[0]) // ClaimIndexed starts at slot 1.
				} else {
					require.Equal(t, "7007", tr.ports[0])
				}
				require.Len(t, flow.snapshot(), tc.want)
				require.Zero(t, q.GlobalInflight())
				require.Zero(t, f.sched.RuleEventsSubmitted())
				if tc.want == 1 {
					require.Equal(t, "1", w.Header().Get("Retry-After"), "elapsed original hint uses the normal fallback")
				} else {
					require.Equal(t, "7007", tr.ports[1])
					require.Equal(t, "19", w.Header().Get("Retry-After"))
				}
				row := f.drain(t, tc.want, 429)
				require.EqualValues(t, tc.want, *row.AttemptOrdinal)
			})
		})
	}
}

func TestReasoningRecoveryPreviousEgress(t *testing.T) {
	for _, tc := range []struct {
		name   string
		slots  int
		change bool
		ports  []string
		status int
	}{
		{"same line", 1, false, []string{"7007", "7007"}, 200},
		{"rotated slot", 2, false, []string{"7008"}, 400},
		{"same ID changed spec", 1, true, []string{"7007"}, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &retryLineTransport{}
			f := newRetryFixture(t, tr, domain.CodexResponsesTransportHTTP, 1, true)
			a := f.accounts[0]
			a.MaxConcurrency = tc.slots
			bindEgressLines(a, []*domain.Proxy{
				{ID: 7, Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 7007, Enabled: true},
				{ID: 8, Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 7008, Enabled: true},
			})
			f.reload(t)
			tr.post = func(r *http.Request) *http.Response {
				defer r.Body.Close()
				require.Equal(t, http.MethodPost, r.Method)
				require.True(t, reasoningShape(readFakeUpstreamBody(r), len(tr.ports) == 2))
				if len(tr.ports) == 1 {
					if tc.change {
						changed := *a.Proxy
						changed.Port += 10
						a.Proxy = &changed
						f.reload(t)
					}
					return reasoningReply(r, 400, reasoningRejection)
				}
				return reasoningReply(r, 200, sseData("", responsesWSCompletedFrame))
			}
			q, flow := wireObserverHarness(t, f.Proxy)
			w := f.serve(contResponsesReq(reasoningRequest(false)))
			require.Equal(t, tc.ports, tr.ports)
			require.Equal(t, tc.status, w.Code)
			require.Len(t, flow.snapshot(), len(tc.ports))
			edges := collectFlowRows(q)
			require.Len(t, edges, len(tc.ports))
			require.True(t, edges[len(edges)-1].IsTerminal)
			require.Zero(t, q.GlobalInflight())
			row := f.drain(t, 1, tc.status)
			require.Equal(t, 400, f.attempts.snapshot()[0].StatusCode)
			if tc.status == 400 {
				require.EqualValues(t, 1, *row.AttemptOrdinal)
				require.Equal(t, rejectionCode, gjson.GetBytes(w.Body.Bytes(), "error.code").Str)
			}
		})
	}
}

func TestRecoveryCallEvidence(t *testing.T) {
	now := time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC)
	refusal := withRetryAdvice(io.EOF, sdkbridge.RetryAdvice{Unsent: true, NotBefore: now.Add(2 * time.Second)})
	cause, facts := unwrapRecoveryEvidence(refusal)
	require.Same(t, io.EOF, cause)
	require.Equal(t, recoveryEvidence{unsent: true, notBefore: now.Add(2 * time.Second)}, facts)
	_, stale := unwrapRecoveryEvidence(fmt.Errorf("foreign: %w", refusal))
	require.Zero(t, stale, "a nested refusal cannot grant replay or a hint")
	for _, err := range []error{
		withRetryAdvice(io.EOF, sdkbridge.RetryAdvice{Forbidden: true}),
		errBPSDispatched, gatewayBudgetError{err: errBPSDispatched},
	} {
		_, evidence := unwrapRecoveryEvidence(err)
		require.True(t, evidence.veto)
		require.Zero(t, decideRecovery(recoveryInput{outcome: retryBase(CommitUpstreamResponded, ResultFailed, 503, false),
			remaining: 1, evidence: evidence, now: now}))
	}
}

const (
	rejectionCode   = "invalid_encrypted_content"
	rejectionErr    = `{"type":"error","status":400,"headers":{"X-Trace":"private-marker"},"error":{"code":"invalid_encrypted_content","type":"invalid_request_error","message":"rejected"}}`
	rejectionObject = `{"code":"invalid_encrypted_content","message":"private-marker"}`
	rejectionFailed = `{"type":"response.failed","response":{"id":"private-marker","status":"failed","error":` + rejectionObject + `,"output":[{"type":"web_search_call"}],"usage":{"input_tokens":21,"output_tokens":13}}}`
)

type rejectionLane struct {
	dir        domain.ProtocolConvert
	path, body string
}

func rejectionLanes(stream bool) []rejectionLane {
	body := fmt.Sprintf(`{"model":"gpt-4o","stream":%t,"input":[{"type":"reasoning","id":"rs_history","summary":[],"encrypted_content":"opaque"},{"role":"user","content":"hi"}]}`, stream)
	messages := fmt.Sprintf(`{"model":"gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":%t}`, stream)
	lanes := []rejectionLane{
		{"", "/v1/responses", body},
		{domain.ProtocolConvertChatToResp, "/v1/chat/completions", messages},
		{domain.ProtocolConvertMessToResp, "/v1/messages", messages},
	}
	if stream {
		return append(lanes, rejectionLane{domain.ProtocolConvertGeminiToResp, "/v1beta/models/gpt-4o:streamGenerateContent?alt=sse", geminiBody},
			rejectionLane{domain.ProtocolConvertGeminiToResp, "/v1beta/models/gpt-4o:streamGenerateContent", geminiBody})
	}
	return append(lanes, rejectionLane{domain.ProtocolConvertGeminiToResp, "/v1beta/models/gpt-4o:generateContent", geminiBody})
}

func (lane rejectionLane) serve(f *retryFixture) *httptest.ResponseRecorder {
	if lane.dir != "" {
		f.key("ck-1", 1, lane.dir)
	}
	r := httptest.NewRequest(http.MethodPost, lane.path, strings.NewReader(lane.body))
	r.Header.Set("Authorization", "Bearer ck-1")
	return f.serve(r)
}

const (
	reasoningRejection = `{"error":{"code":"invalid_encrypted_content","message":"The encrypted content for item rs_private-marker could not be verified."},"echo":"reflected-prompt"}`
	reasoningHydration = `{"error":{"type":"invalid_request_error","message":"The encrypted content for item rs_private-marker could not be verified. Reason: reasoning hydration failed: Encrypted content could not be decrypted or parsed."}}`
)

func TestReasoningRejectionRedaction(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"post", reasoningRejection, 400},
		{"post-veto", `{"usage":{},` + reasoningRejection[1:], 400},
		{"post-hydration", reasoningHydration, 400},
		{"intercepted", sseData("error", reasoningRejection), 200},
		{"intercepted-hydration", sseData("response.failed", reasoningHydration), 200},
		{"aggregate-selected", sseData("response.failed", `{"type":"response.failed","response":`+reasoningRejection+`}`), 200},
		{"managed-read", `{"type":"error","status":400,` + reasoningRejection[1:], 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetUpstreamRejectGate()
			t.Cleanup(resetUpstreamRejectGate)
			// The health sink only receives this action if the rule matched the safe text.
			policy := domain.Rule{Name: "bounded", Enabled: true, Priority: 1,
				When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: new(400), ErrorMessageContains: new("upstream rejected request")},
				Then: domain.RuleThen{Throttle: &domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeOpen, DurationMs: new(int64(1000))}}}
			transport := domain.CodexResponsesTransportHTTP
			var rt http.RoundTripper = roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				return &http.Response{Request: r, StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			if tc.status == 0 {
				up, _ := newCodexWSScriptUpstream(t, tc.body)
				transport, rt = domain.CodexResponsesTransportWS, newFirstFrameGuardTransport(t, up.URL)
			}
			f := newRetryFixture(t, rt, transport, 1, true, policy,
				domain.Rule{Name: "passthrough", Enabled: true, Priority: 2, When: domain.RuleWhen{Kind: new("4xx")}})
			f.cfg.FailoverAttempts = 1
			warn := newRejectWarnFixture(t)
			warn.attach(f.Proxy)
			body := retryRequest
			if tc.name == "aggregate-selected" {
				body = reasoningRequest(false)
			}
			w := f.serve(contResponsesReq(body))
			u, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.sched.FlushRules()
			require.Equal(t, 400, w.Code)
			require.Equal(t, 1, len(f.attempts.snapshot()))
			require.Zero(t, len(u))
			require.Equal(t, 1, len(es))
			records := warn.records(t)
			require.Equal(t, 1, len(records))
			attempt := f.attempts.snapshot()[0]
			health := f.health.message.Load()
			require.True(t, es[0].ErrorMessage != nil && attempt.ErrorMessage != nil && health != nil)
			for _, text := range []string{w.Body.String(), fmt.Sprint(records), *es[0].ErrorMessage, *attempt.ErrorMessage, *health} {
				leaked := strings.Contains(text, "private-marker") || strings.Contains(text, "reflected-prompt") || strings.Contains(text, "could not be verified")
				require.False(t, leaked)
				require.True(t, strings.Contains(text, rejectionCode))
			}
			require.Equal(t, 1, f.health.throttleCount())
		})
	}
}

func TestReasoningRejectionIncompletePOST(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, source := range []string{"capped", "read-error", "length-mismatch"} {
			t.Run(fmt.Sprintf("%s/stream=%t", source, stream), func(t *testing.T) {
				resetUpstreamRejectGate()
				t.Cleanup(resetUpstreamRejectGate)
				var posts, refreshes atomic.Int32
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					posts.Add(1)
					_ = r.Body.Close()
					resp := reasoningReply(r, 400, reasoningRejection)
					switch source {
					case "capped":
						return reasoningReply(r, 400, reasoningRejection+strings.Repeat(" ", 1024-len(reasoningRejection))), nil
					case "read-error":
						resp.Body = io.NopCloser(io.MultiReader(resp.Body, iotest.ErrReader(io.ErrUnexpectedEOF)))
					case "length-mismatch":
						resp.ContentLength++
					}
					return resp, nil
				}), domain.CodexResponsesTransportHTTP, 1, true)
				if source == "capped" {
					// Missing expiry on the synthetic refresh activates SIWC's bounded 400 pre-read.
					prev := http.DefaultClient.Transport
					t.Cleanup(func() { http.DefaultClient.Transport = prev })
					http.DefaultClient.Transport = roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
						_ = r.Body.Close()
						if r.URL.String() != siwcTokenEndpointURL {
							t.Error("unexpected refresh endpoint")
							return nil, io.ErrUnexpectedEOF
						}
						refreshes.Add(1)
						return reasoningReply(r, 200, `{"access_token":"fixture","refresh_token":"fixture","scope":"openid chatgpt.tokens.use.direct"}`), nil
					})
					f.useSIWC(t)
					f.accounts[0].Ext.CodexOAuthExpiresAt = nil
					f.reload(t)
				}
				warn := newRejectWarnFixture(t)
				warn.attach(f.Proxy)
				w := f.serve(contResponsesReq(reasoningRequest(stream)))
				require.EqualValues(t, 1, posts.Load())
				if source == "capped" {
					require.EqualValues(t, 1, refreshes.Load())
				}
				require.Equal(t, 400, w.Code)
				row := f.drain(t, 1, 400)
				attempt := f.attempts.snapshot()[0]
				records := warn.records(t)
				require.Equal(t, 1, len(records))
				require.True(t, row.ErrorMessage != nil && attempt.ErrorMessage != nil)
				for _, text := range []string{w.Body.String(), fmt.Sprint(records), *row.ErrorMessage, *attempt.ErrorMessage} {
					require.False(t, strings.Contains(text, "private-marker") || strings.Contains(text, "reflected-prompt") || strings.Contains(text, "could not be verified"))
					require.True(t, strings.Contains(text, rejectionCode))
				}
			})
		}
	}
}

func TestCodexResponsesRejectionBoundary(t *testing.T) {
	for _, stream := range []bool{true, false} {
		for _, lane := range rejectionLanes(stream) {
			for _, tc := range []struct {
				phase, frame string
				status       int
			}{
				{"post", rejectionErr, 400}, {"post-selected-object", rejectionObject, 400},
				{"sse-error", rejectionErr, 200}, {"sse-failed", rejectionFailed, 200},
				{"ws-error", rejectionErr, 0}, {"ws-failed", rejectionFailed, 0},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", lane.path, stream, tc.phase), func(t *testing.T) {
					transport := domain.CodexResponsesTransportHTTP
					var sent []string
					var ws *codexWSUpstream
					var rt http.RoundTripper = roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
						sent = append(sent, string(readFakeUpstreamBody(r)))
						_ = r.Body.Close()
						raw := tc.frame
						if tc.status == 200 {
							raw = sseData(gjson.Get(raw, "type").Str, raw)
						}
						return &http.Response{Request: r, StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(raw)), ContentLength: int64(len(raw))}, nil
					})
					if tc.status == 0 {
						up, mock := newCodexWSScriptUpstream(t, tc.frame)
						ws, rt = mock, newFirstFrameGuardTransport(t, up.URL)
						transport = domain.CodexResponsesTransportWS
					}
					f := newRetryFixture(t, rt, transport, 2, true)
					w := lane.serve(f)
					usage, errs := drainSurface(t, f.Proxy, &f.logs, &f.errs)
					require.Equal(t, 400, w.Code)
					require.Len(t, f.attempts.snapshot(), 1)
					require.Empty(t, usage)
					require.Len(t, errs, 1)
					require.Equal(t, domain.Err4xx, errs[0].ErrorType)
					if ws != nil {
						sent = ws.framesSnapshot()
					}
					require.Equal(t, 1, len(sent))
					require.NotEmpty(t, gjson.Get(sent[0], "input").Array())
					if lane.dir == "" {
						require.True(t, gjson.Get(sent[0], `input.#(id=="rs_history").encrypted_content`).Str == "opaque")
					}
					attempt := f.attempts.snapshot()[0]
					require.Equal(t, 400, attempt.StatusCode)
					require.Equal(t, 400, errs[0].StatusCode)
					f.sched.FlushRules()
					require.Empty(t, f.health.throttles())
					if lane.dir == domain.ProtocolConvertGeminiToResp {
						require.EqualValues(t, 400, gjson.Get(w.Body.String(), "error.code").Int())
					} else if tc.status == 400 {
						require.True(t, w.Body.String() == tc.frame, "actual POST response must be unchanged")
					} else {
						require.True(t, gjson.GetBytes(w.Body.Bytes(), "error.code").Str == rejectionCode &&
							gjson.GetBytes(w.Body.Bytes(), "error.message").Str == "upstream rejected request", "missing bounded event projection")
					}
					if tc.status != 400 {
						require.False(t, strings.Contains(w.Body.String(), "private-marker"), "event metadata in response")
						for _, msg := range []*string{errs[0].ErrorMessage, attempt.ErrorMessage} {
							require.True(t, msg != nil && !strings.Contains(*msg, "private-marker"), "event metadata persisted")
						}
					}
				})
			}
		}
	}
}

func TestNativeWSInputRejection(t *testing.T) {
	for _, tc := range []struct{ name, frame string }{
		{"error/status", rejectionErr},
		{"error/no-status", `{"type":"error","error":` + rejectionObject + `}`},
		{"failed/status", `{"type":"response.failed","status":400,"error":` + rejectionObject + `}`},
		{"failed/no-status", rejectionFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, up := newCodexWSScriptUpstream(t, tc.frame)
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, srv.URL), domain.CodexResponsesTransportWS, 2, true)
			_, flow := wireObserverHarness(t, f.Proxy)
			client, done := f.openWS(t, rejectionLanes(true)[0].body)
			require.True(t, string(readResponsesWSFrame(t, client)) == tc.frame, "native failure bytes changed")
			readResponsesWSClose(t, client, websocket.StatusNormalClosure)
			waitAdmissionWSDone(t, done)
			usage, errs := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Equal(t, 1, up.upgradesN())
			frames := up.framesSnapshot()
			require.Equal(t, 1, len(frames))
			require.True(t, gjson.Get(frames[0], `input.#(id=="rs_history").encrypted_content`).Str == "opaque")
			require.Empty(t, usage)
			require.Len(t, errs, 1)
			require.Equal(t, 400, errs[0].StatusCode)
			require.Equal(t, domain.Err4xx, errs[0].ErrorType)
			require.Equal(t, "upstream_responded", *errs[0].CommitState)
			require.Zero(t, errs[0].TotalTokens)
			require.Zero(t, errs[0].CallCount)
			require.True(t, errs[0].ErrorMessage != nil && !strings.Contains(*errs[0].ErrorMessage, "private-marker"), "event details persisted")
			require.Empty(t, f.attempts.snapshot(), "the relay owns the failure")
			outcomes := flow.snapshot()
			require.Len(t, outcomes, 1)
			require.Equal(t, ResultFailed, outcomes[0].Result)
			f.sched.FlushRules()
			require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
			require.Empty(t, f.health.throttles())
		})
	}
}

// Run the identical success fixture before and after installing the relay hook.
func BenchmarkCodexResponsesSuccess(b *testing.B) {
	frames := sseData("", t6RespCreated) + strings.Repeat(sseData("response.output_text.delta", retryDelta), 64) + sseData("", responsesWSCompletedFrame)
	for _, dir := range []domain.ProtocolConvert{"", domain.ProtocolConvertChatToResp} {
		path, payload := "/v1/responses", retryRequest
		if dir != "" {
			path, payload = "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`
		}
		b.Run(path, func(b *testing.B) {
			f := newRetryFixture(b, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(frames))}, nil
			}), domain.CodexResponsesTransportHTTP, 1, true)
			if dir != "" {
				f.key("ck-1", 1, dir)
			}
			router := AIRouter(f.Proxy)
			b.ReportAllocs()
			for b.Loop() {
				r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
				r.Header.Set("Authorization", "Bearer ck-1")
				w := httptest.NewRecorder()
				router.ServeHTTP(w, r)
				if w.Code != 200 || !strings.Contains(w.Body.String(), "hello") {
					b.Fatal("missing successful output")
				}
			}
		})
	}
}

func TestCodexRetryTurn(t *testing.T) {
	checkCodexTurnDispatch(t, retryTurn, 429, 1, "upgrade", "prewarm", "create", "delta", "post", "converted", "sse")
}

// An in-band declaration can veto a second POST, not set the status or hint.
// Converted lanes drop the declarations; only the later read actually fails.
func TestCodexRetrySSEPayloadVeto(t *testing.T) {
	large := `{"error":{"message":"private-` + strings.Repeat("x", 65536) + `","type":"rate_limit_error","code":"turn_rate_limit_exceeded"},"type":"error"}`
	ordinary := strings.Replace(large, "turn_rate_limit_exceeded", "turn_rate_limit_exceeded_extra", 1)
	for _, lane := range []struct {
		dir        domain.ProtocolConvert
		path, body string
	}{
		{"", "/v1/responses", retryRequest},
		{domain.ProtocolConvertChatToResp, "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`},
		{domain.ProtocolConvertMessToResp, "/v1/messages", `{"model":"gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":true}`},
		{domain.ProtocolConvertGeminiToResp, "/v1beta/models/gpt-4o:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	} {
		check := func(name, frames string, wantPosts, wantStatus int) {
			t.Run(lane.path+"/"+name, func(t *testing.T) {
				posts := 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					_ = r.Body.Close()
					require.Equal(t, http.MethodPost, r.Method)
					posts++
					reader := io.MultiReader(strings.NewReader(frames), iotest.ErrReader(io.ErrUnexpectedEOF))
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(reader), ContentLength: -1}, nil
				}), domain.CodexResponsesTransportHTTP, 2, true)
				if lane.dir != "" {
					f.key("ck-1", 1, lane.dir)
				}
				r := httptest.NewRequest(http.MethodPost, lane.path, strings.NewReader(lane.body))
				r.Header.Set("Authorization", "Bearer ck-1")
				w := f.serve(r)
				require.Equal(t, wantPosts, posts)
				require.Equal(t, wantStatus, w.Code)
				require.Empty(t, w.Header().Get("Retry-After"))
				if wantStatus == 200 {
					require.Contains(t, w.Body.String(), frames)
					require.Empty(t, f.attempts.snapshot())
					_, errs := drainSurface(t, f.Proxy, &f.logs, &f.errs)
					require.Len(t, errs, 1)
					return
				}
				require.NotContains(t, w.Body.String(), "private-")
				row := f.drain(t, wantPosts, 0)
				require.Equal(t, domain.ErrNetwork, row.ErrorType)
				require.NotContains(t, *row.ErrorMessage, "private-")
			})
		}
		for _, tc := range []struct {
			name, event, payload string
			posts                int
		}{
			{"small", "error", retryTurn, 1},
			{"large", "error", large, 1},
			{"named only", "error", strings.Replace(large, `,"type":"error"`, "", 1), 1},
			{"inferred", "", retryTurn, 1},
			{"inferred large", "", large, 1},
			{"unrelated", "error", ordinary, 2},
		} {
			if lane.dir == "" && tc.event == "" && len(tc.payload) > 4096 {
				continue // generic relay forwards large data-only frames, already committed
			}
			// A later unrelated error cannot undo the earlier veto.
			frames := sseData(tc.event, tc.payload) + sseData("error", `{"type":"error","error":{"code":"other"}}`)
			check(tc.name, frames, tc.posts, 502)
		}
		if lane.dir == "" {
			continue
		}
		fields := strings.TrimSuffix(strings.TrimPrefix(retryTurn, `{"type":"error",`), `}`)
		fields = strings.Replace(fields, "busy", "private-", 1)
		bare := `{` + fields + `}`
		for _, size := range []int{500, 4800} {
			// A single complete frame followed by unexpected EOF, on both sides of 4 KiB.
			frame := func(name, event, data string, posts, status int) {
				data = strings.Replace(data, "private-", "private-"+strings.Repeat("x", size-len(data)), 1)
				check(fmt.Sprintf("%d/%s", size, name), sseData(event, data), posts, status)
			}
			for _, tc := range []struct{ name, data string }{
				{"key", `{` + fields + `,"ty\u0070e":"error"}`},
				{"value", `{` + fields + `,"type":"er\u0072or"}`},
				{"both", `{` + fields + `,"ty\u0070e":"er\u0072or"}`},
				{"first", `{"type":"\u0065rror",` + fields + `}`},
			} {
				other := strings.Replace(tc.data, "turn_rate_limit_exceeded", "turn_rate_limit_exceeded_extra", 1)
				frame(tc.name, "", tc.data, 1, 502)
				frame(tc.name+" unrelated", "", other, 2, 502)
			}
			frame("nested", "", `{"type":"response.in_progress","item":`+bare+`}`, 2, 502)
			frame("lookalike", "", `{"ty\u0070e":"error_extra",`+fields+`}`, 2, 502)
			frame("progress", "response.in_progress", bare, 2, 502)
			other := strings.Replace(bare, "rate_limit_error", "rate_limit_error_extra", 1)
			if lane.dir == domain.ProtocolConvertGeminiToResp {
				frame("bare", "", bare, 1, 502)
				frame("bare unrelated", "", other, 2, 502)
				frame("bare nested", "", `{"item":`+bare+`}`, 2, 502)
			} else {
				// With no event name these two mappers already delivered the raw frame.
				frame("bare", "", bare, 1, 200)
				frame("bare unrelated", "", other, 1, 200)
			}
		}
	}
}

func TestCodexRetrySubmittedConflict(t *testing.T) {
	conflict := strings.Replace(retryTurn, `"status":429`, `"status":503,"status_code":429`, 1)
	checkCodexTurnDispatch(t, conflict, 503, 1, "create", "delta", "post")
	ordinary := strings.Replace(conflict, "turn_rate_limit_exceeded", "server_error", 1)
	checkCodexTurnDispatch(t, ordinary, 503, 2, "ordinary")
}

func checkCodexTurnDispatch(t *testing.T, refusal string, status, wantCalls int, phases ...string) {
	t.Helper()
	for _, phase := range phases {
		for _, stream := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/stream=%t", phase, stream), func(t *testing.T) {
				transport := domain.CodexResponsesTransportWS
				var calls atomic.Int32
				var up *httptest.Server
				var ws *codexWSUpstream
				delayed := strings.Replace(refusal, `"message"`, `"headers":{"retry-after":13},"message"`, 1)
				switch phase {
				case "prewarm":
					up, ws = newCodexWSUpstream(t, nil, 0)
					ws.prewarmScript = []string{delayed}
				case "create":
					up, ws = newCodexWSScriptUpstream(t, delayed)
				case "delta":
					up, ws = newCodexWSScriptUpstream(t, retryDelta, delayed)
				default:
					if phase != "upgrade" {
						transport = domain.CodexResponsesTransportHTTP
					}
					up = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						calls.Add(1)
						if phase == "sse" {
							w.Header().Set("Content-Type", "text/event-stream")
							fmt.Fprintf(w, "event: error\ndata: %s\n\n", refusal)
							return
						}
						w.Header().Set("Retry-After", "13")
						w.WriteHeader(status)
						_, _ = io.WriteString(w, refusal)
					}))
					t.Cleanup(up.Close)
				}
				f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), transport, 2, true)
				r := contResponsesReq(fmt.Sprintf(`{"model":"gpt-4o","input":"hi","stream":%t}`, stream))
				if phase == "converted" {
					f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
					r = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":%t}`, stream)))
					r.Header.Set("Authorization", "Bearer ck-1")
				}
				w := f.serve(r)
				if ws != nil {
					require.Equal(t, 1, ws.upgradesN())
					if phase == "prewarm" {
						require.Empty(t, ws.framesSnapshot())
					} else {
						require.Len(t, ws.framesSnapshot(), 1)
					}
				} else {
					require.EqualValues(t, wantCalls, calls.Load())
				}
				if stream && phase == "delta" {
					require.Equal(t, 200, w.Code)
					require.Contains(t, w.Body.String(), "hello")
					require.Empty(t, w.Header().Get("Retry-After"))
					require.Empty(t, f.attempts.snapshot())
					_, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
					require.Len(t, es, 1)
					return
				}
				if phase == "sse" {
					// SSE fields only veto replay. The status mapping and network rule stay intact.
					require.Equal(t, 502, w.Code)
					require.Equal(t, domain.ErrNetwork, f.drain(t, 1, 0).ErrorType)
					return
				}
				if status == 503 {
					require.Equal(t, 502, w.Code)
					require.Empty(t, w.Header().Get("Retry-After"))
				} else {
					require.Equal(t, 429, w.Code, w.Body.String())
					require.Equal(t, "13", w.Header().Get("Retry-After"))
				}
				f.drain(t, wantCalls, status)
			})
		}
	}
}

// The same 2s hint gates the turn refusal in TestCodexRetryDeadline. On an
// ordinary 429 it only affects the final response, never retry eligibility.
func TestCodexRetryOrdinary429(t *testing.T) {
	const body = `{"type":"error","status":429,"error":{"code":"rate_limit_exceeded","type":"rate_limit_error","message":"busy"}}`
	for _, tc := range []struct {
		name       string
		candidates int
		seed       bool
		firstTurn  bool
		wantHint   string
		wantEvents int
	}{
		{"no repeat without penalty", 1, false, false, "2", 0},
		{"ordinary failover with cooldown", 2, true, false, "7", 2},
		{"ordinary 429 after an unhinted turn refusal", 3, true, true, "7", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					calls++
					if tc.firstTurn && calls == 1 {
						return retryRefusal(r, ""), nil
					}
					hint := "2"
					if calls > 1 {
						hint = time.Now().Add(7 * time.Second).UTC().Format(http.TimeFormat)
					}
					return &http.Response{Request: r, StatusCode: 429, Header: http.Header{"Retry-After": {hint}},
						Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}, nil
				}), domain.CodexResponsesTransportWS, tc.candidates, tc.seed)
				start := time.Now()
				w := f.serve(contResponsesReq(retryRequest))
				require.Zero(t, time.Since(start))
				require.Equal(t, tc.candidates, calls)
				require.Equal(t, 429, w.Code)
				require.Equal(t, tc.wantHint, w.Header().Get("Retry-After"))
				require.EqualValues(t, tc.wantEvents, f.sched.RuleEventsSubmitted())
				row := f.drain(t, tc.candidates, 429)
				require.EqualValues(t, tc.candidates, row.AccountID)
			})
		})
	}
}

func (f *retryFixture) staticSecond(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	tpl := &domain.Template{ID: 2, Name: "static", BaseURL: "http://127.0.0.1:1", CredentialType: credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS}, Models: []string{"gpt-4o"}}
	f.accounts[1] = contAcc(2, tpl, "fixture", tpl.BaseURL)
	f.reload(t)
	pinWSRoute(f.Proxy, 1, 2)
	f.clients = aiclient.NewFactory(&http.Client{Transport: rt}, aiclient.Config{UpstreamTimeout: f.cfg.UpstreamTimeout, UpstreamStreamTimeout: f.cfg.UpstreamStreamTimeout})
}

// A transport deadline alone is a network failure. Only expiry of the gateway
// budget should select the timeout rule, including while opening a retry.
func TestCodexRetryStreamOpenBudget(t *testing.T) {
	for _, tc := range []struct {
		name          string
		attempts      int
		stall, static bool
	}{
		{"initial upgrade", 1, true, false},
		{"upgrade after delay", 2, true, false},
		{"transport deadline after delay", 2, false, false},
		{"static POST after delay", 2, true, true},
		{"static transport deadline after delay", 2, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				var cause error
				var method string
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 && tc.attempts == 2 {
						return retryRefusal(r, "1"), nil
					}
					method = r.Method
					if r.Body != nil {
						_ = r.Body.Close()
					}
					if tc.stall {
						<-r.Context().Done()
					}
					cause = context.Cause(r.Context())
					return nil, context.DeadlineExceeded
				})
				f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, tc.attempts, true)
				f.cfg.UpstreamStreamTimeout = 4 * time.Second
				if tc.static {
					f.staticSecond(t, rt)
				}
				req := contResponsesReq(retryRequest)
				start := time.Now()
				w := f.serve(req)
				require.NoError(t, req.Context().Err())
				require.Equal(t, http.StatusBadGateway, w.Code)
				require.Equal(t, tc.attempts, calls)
				if tc.static {
					require.Equal(t, http.MethodPost, method)
				}
				want, kind := domain.ErrNetwork, rule.KindNetwork
				if tc.stall {
					require.ErrorIs(t, cause, errGatewayUpstreamTimeout)
					require.Equal(t, f.cfg.UpstreamStreamTimeout, time.Since(start))
					want, kind = domain.ErrTimeout, rule.KindTimeout
				} else {
					require.NoError(t, cause)
					require.Less(t, time.Since(start), f.cfg.UpstreamStreamTimeout)
				}
				row := f.drain(t, tc.attempts, 0)
				require.Equal(t, want, row.ErrorType)
				require.Equal(t, string(want), f.attempts.snapshot()[tc.attempts-1].ErrorType)
				f.sched.FlushRules()
				events := f.health.eventsFor(row.AccountID)
				require.Len(t, events, 1)
				require.Equal(t, kind, events[0].kind)
			})
		})
	}
}

// A real, earlier upgrade refusal is also a perfectly legal RoundTripper or
// Body.Read error. Neither its pre-submit proof nor its deadline belongs here.
func TestCodexRetryTurnStaleAdvice(t *testing.T) {
	for _, phase := range []string{"post", "read", "aggregate", "delivered"} {
		t.Run(phase, func(t *testing.T) {
			var prior error
			var sends int
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					return retryRefusal(r, "13"), nil
				}
				sends++
				_ = r.Body.Close()
				failure := fmt.Errorf("test transport: %w", prior)
				if phase == "post" {
					return nil, failure
				}
				reader := iotest.ErrReader(failure)
				if phase != "read" {
					reader = io.MultiReader(strings.NewReader("event: response.output_text.delta\ndata: "+retryDelta+"\n\n"), reader)
				}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(reader), ContentLength: -1}, nil
			})
			f := newRetryFixture(t, rt, domain.CodexResponsesTransportHTTP, 2, true)
			_, prior = f.streamFailure(t, domain.CodexResponsesTransportWS)
			require.Equal(t, 429, statusOf(prior))
			body := retryRequest
			if phase == "aggregate" {
				body = strings.Replace(body, "true", "false", 1)
			}
			w := f.serve(contResponsesReq(body))
			require.Equal(t, 1, sends)
			require.NotEqual(t, "13", w.Header().Get("Retry-After"))
			if phase == "delivered" {
				require.Contains(t, w.Body.String(), "hello")
			}
		})
	}
}

type customRetryBody struct {
	io.ReadCloser
	fallback bool
}

func (b customRetryBody) HTTPFallback() bool { return b.fallback }

func TestCodexRetryRawReaderHint(t *testing.T) {
	for _, source := range []string{"plain", "custom-false", "custom-true"} {
		t.Run(source, func(t *testing.T) {
			var prior error
			posts := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				posts++
				_ = r.Body.Close()
				if prior == nil {
					return retryRefusal(r, "13"), nil
				}
				body := io.NopCloser(iotest.ErrReader(prior))
				if source != "plain" {
					body = customRetryBody{body, source == "custom-true"}
				}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body, ContentLength: -1}, nil
			})
			f := newRetryFixture(t, rt, domain.CodexResponsesTransportHTTP, 2, true)
			_, prior = f.streamFailure(t, domain.CodexResponsesTransportHTTP)
			advice := sdkbridge.ResponsesRetryAdvice(prior)
			require.True(t, advice.Forbidden)
			require.False(t, advice.NotBefore.IsZero())
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, 2, posts, "one prior POST and one current POST")
			require.Equal(t, 429, w.Code)
			require.Equal(t, "1", w.Header().Get("Retry-After"))
			f.drain(t, 1, 429)
		})
	}
}

func TestCodexRetryConversationWaitCapacity(t *testing.T) {
	id := strings.Repeat("x", 64<<10)
	for _, source := range []string{"body", "frame", "header"} {
		t.Run(source, func(t *testing.T) {
			var calls atomic.Int32
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return retryRefusal(r, "1"), nil
			}), domain.CodexResponsesTransportWS, 1, false)
			f.conversations = newMiniredisBook(t, miniredis.RunT(t))
			// Room for one unmodified body/frame and the refusal, not a second 64 KiB string.
			other := f.waiting.Begin(2, 2, 1, 1, (64<<20)-(96<<10))
			require.NotNil(t, other)
			defer other.Close()
			withID := func(body string) string { return strings.TrimSuffix(body, "}") + `,"conversation_id":"` + id + `"}` }
			want := 1
			if source == "frame" {
				client, done := f.openWS(t, withID(wsRoundCreate))
				require.Contains(t, string(readResponsesWSFrame(t, client)), `"error"`)
				_ = client.CloseNow()
				waitAdmissionWSDone(t, done)
			} else {
				r := contResponsesReq(withID(retryRequest))
				if source == "header" {
					r.Header.Set("Thread-Id", id) // borrowed, even with a body key
					want = 2
				}
				require.Equal(t, http.StatusTooManyRequests, f.serve(r).Code)
			}
			require.EqualValues(t, want, calls.Load())
			n, bytes := f.waiting.Depth()
			require.Equal(t, 1, n)
			require.Equal(t, (64<<20)-(96<<10), bytes)
		})
	}
}

func TestCodexRetryPrewarmWaitCapacity(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			up, ws := newCodexWSScriptUpstream(t, responsesWSCompletedFrame)
			refusal := strings.Replace(retryTurn, `"message"`, `"headers":{"Retry-After":2},"message"`, 1)
			refusal = strings.Replace(refusal, "busy", strings.Repeat("x", 128<<10), 1)
			ws.prewarmScript = []string{refusal}
			ws.prewarmScriptLimit = 1
			f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportWS, 2, false)
			// Room for the tiny request, not the 128 KiB refusal. Stay below
			// the SDK's safety bound so the original response is retained.
			other := f.waiting.Begin(2, 2, 1, 1, (64<<20)-(64<<10))
			require.NotNil(t, other)
			w := f.serve(contResponsesReq(fmt.Sprintf(`{"model":"gpt-4o","input":"hi","stream":%t}`, stream)))
			other.Close()
			require.Len(t, ws.prewarmsSnapshot(), 1)
			require.Empty(t, ws.framesSnapshot())
			require.Equal(t, 429, w.Code)
			require.Equal(t, "2", w.Header().Get("Retry-After"))
			require.True(t, w.Body.String() == refusal, "the original 429 body must survive exhaustion")
			f.drain(t, 1, 429)
		})
	}
}

func TestCodexRetryAudit(t *testing.T) {
	for _, seed := range []bool{false, true} {
		t.Run(fmt.Sprintf("seed=%t", seed), func(t *testing.T) {
			up, ws := newCodexWSScriptUpstream(t, responsesWSCompletedFrame)
			ws.prewarmScript = []string{strings.Replace(retryTurn, `"message"`, `"headers":{"Retry-After":1},"message"`, 1)}
			ws.prewarmScriptLimit = 1
			n, transition := 1, "retry"
			if seed {
				n, transition = 2, "failover"
			}
			f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportWS, n, seed)
			q, flow := wireObserverHarness(t, f.Proxy)
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, 200, w.Code, w.Body.String())
			require.Len(t, ws.prewarmsSnapshot(), 2)
			require.Len(t, ws.framesSnapshot(), 1)
			row := f.drain(t, 1, 200)
			require.EqualValues(t, n, row.AccountID)
			require.EqualValues(t, 11, row.TotalTokens)
			failed := f.attempts.snapshot()[0]
			require.Equal(t, row.RequestID, failed.RequestID)
			require.EqualValues(t, 1, failed.Ordinal)
			require.Equal(t, 429, failed.StatusCode)
			require.Equal(t, "upstream_responded", *failed.CommitState)
			out := flow.snapshot()
			require.Len(t, out, 2)
			require.NotEqual(t, out[0].ID, out[1].ID)
			require.NotNil(t, out[1].PreviousAttemptID)
			require.Equal(t, out[0].ID, *out[1].PreviousAttemptID)
			require.False(t, out[0].Terminal)
			require.Equal(t, ResultSuccess, out[1].Result)
			rows := collectFlowRows(q)
			require.Len(t, rows, 2)
			require.Equal(t, "initial", rows[0].TransitionReason)
			require.Equal(t, transition, rows[1].TransitionReason)
			require.EqualValues(t, 2, rows[1].Ordinal)
			require.EqualValues(t, 1, *rows[1].PreviousAccountID)
			require.Equal(t, "429", rows[1].PreviousOutcome)
			require.Zero(t, q.GlobalInflight())
		})
	}
}

// Account-fatal classification exits before the ordinary 429 health decision.
// Exhaustion must still apply the response rule to that status.
func TestCodexRetryFatal429(t *testing.T) {
	f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		const body = `{"error":{"code":"deactivated_workspace","message":"fixture"}}`
		return &http.Response{Request: r, StatusCode: 429, Header: http.Header{}, ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body))}, nil
	}), domain.CodexResponsesTransportHTTP, 1, true)
	w := f.serve(contResponsesReq(retryRequest))
	require.Equal(t, 429, w.Code)
	require.Contains(t, w.Body.String(), "rate limited")
	require.Len(t, f.attempts.snapshot(), 1)
	us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	require.Empty(t, us)
	require.Len(t, es, 2) // existing account-fatal and exhaustion entries
}

func TestCodexRetryConvertedWS(t *testing.T) {
	for _, stream := range []bool{true, false} {
		for _, phase := range []string{"submitted", "fallback_1009"} {
			t.Run(fmt.Sprintf("%s/stream=%t", phase, stream), func(t *testing.T) {
				var up *httptest.Server
				var ws *codexWSUpstream
				wantPosts := 0
				if phase == "submitted" {
					up, ws = newCodexWSScriptUpstream(t, retryTurn)
				} else {
					up, ws = newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
					wantPosts = 1
				}
				local := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
				const input = `input.#(role=="user").content.0.text`
				posts, postHasInput := 0, false
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodPost {
						posts++
						postHasInput = gjson.GetBytes(readFakeUpstreamBody(r), input).Str == "hi"
						_ = r.Body.Close()
						return retryRefusal(r, "13"), nil
					}
					return local.RoundTrip(r)
				}), domain.CodexResponsesTransportWS, 2, true)
				f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
				w := postChatConv(t, f.Proxy, fmt.Sprintf(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":%t}`, stream), nil)
				require.Equal(t, 1, ws.upgradesN())
				frames := ws.framesSnapshot() // 不含 generate:false 预热
				require.Equal(t, 1, len(frames))
				require.True(t, gjson.Get(frames[0], "type").Str == "response.create" && gjson.Get(frames[0], input).Str == "hi")
				require.Equal(t, wantPosts, posts)
				require.Equal(t, http.StatusTooManyRequests, w.Code)
				if wantPosts == 1 {
					require.True(t, postHasInput, "回退 POST 必须带本轮输入")
					require.Equal(t, "13", w.Header().Get("Retry-After"))
				}
				attempts := f.attempts.snapshot()
				require.Equal(t, 1, len(attempts), "SDK 回退不产生第二次网关派发")
				require.EqualValues(t, 1, attempts[0].AccountID)
				us, errs := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				require.Zero(t, len(us))
				require.Equal(t, 1, len(errs))
			})
		}
	}
}

// Neither status 101 alone nor the absence of DialError proves an upgrade.
func TestCodexConvertedWSRejectedHandshake(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"invalid_101", 101, `{"type":"error","status":400,"message":"rejected"}`},
		{"fatal_400", 400, `{"type":"error","status":400,"error":{"code":"deactivated_workspace","message":"rejected"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				return &http.Response{Request: r, StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body)), ContentLength: int64(len(tc.body))}, nil
			}), domain.CodexResponsesTransportWS, 1, true)
			f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
			w := postChatConv(t, f.Proxy, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, nil)
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Zero(t, len(us))
			if tc.status == 400 {
				require.Equal(t, 400, w.Code)
				require.Len(t, es, 2) // fatal hop and exhaustion
				attempts := f.attempts.snapshot()
				require.Len(t, attempts, 1)
				require.NotNil(t, attempts[0].ErrorMessage)
				require.Contains(t, *attempts[0].ErrorMessage, "deactivated_workspace")
				for _, row := range es {
					require.Equal(t, attempts[0].ErrorMessage, row.ErrorMessage)
				}
				require.JSONEq(t, `{"error":{"type":"upstream_error","message":"upstream rejected request"}}`, w.Body.String())
			} else {
				require.Equal(t, 502, w.Code)
				require.Equal(t, 1, len(es))
				require.True(t, es[0].ErrorMessage != nil && *es[0].ErrorMessage == tc.body, "invalid upgrade treated as an event")
			}
		})
	}
}

// Identical JSON is an event on WS, but an ordinary HTTP rejection on POST
// (including SDK fallback) or a refused handshake. Only events need projection.
func TestCodexConvertedWSRejection(t *testing.T) {
	const (
		flat     = `{"type":"error","status":400,"headers":{"X-Trace":"private-marker"},"code":"invalid_prompt","message":"bad input"}`
		nested   = `{"type":"error","status":400,"metadata":"private-marker","error":{"code":"invalid_prompt","message":"bad input","extra":"private-marker"}}`
		objects  = `{"type":"error","status":400,"error":{"message":{"x":"private-marker"},"code":["private-marker"],"type":{"x":"private-marker"}}}`
		overload = `{"type":"error","status_code":503,"headers":{"X-Trace":"private-marker"},"error":{"message":"overload","extra":"private-marker"}}`
	)
	rate := strings.Replace(retryTurn, `"code"`, `"headers":{"Retry-After":13,"X-Trace":"private-marker"},"param":"turn-only","code"`, 1)
	for _, stream := range []bool{false, true} {
		messages := fmt.Sprintf(`{"model":"gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":%t}`, stream)
		action := "generateContent"
		if stream {
			action = "streamGenerateContent?alt=sse"
		}
		for _, lane := range []struct {
			dir        domain.ProtocolConvert
			path, body string
		}{
			{domain.ProtocolConvertChatToResp, "/v1/chat/completions", messages},
			{domain.ProtocolConvertMessToResp, "/v1/messages", messages},
			{domain.ProtocolConvertGeminiToResp, "/v1beta/models/gpt-4o:" + action, geminiBody},
		} {
			for _, tc := range []struct {
				phase, raw, message string
				status              int
				wire                [4]int // upgrade attempts, prewarms, creates, POSTs
			}{
				{"prewarm", flat, "bad input", 400, [4]int{1, 1, 0, 0}},
				{"create", flat, "bad input", 400, [4]int{1, 1, 1, 0}},
				{"nested", nested, "bad input", 400, [4]int{1, 1, 1, 0}},
				{"capability", capabilityWSReject, "rejected", 400, [4]int{1, 1, 1, 0}},
				{"objects", objects, "upstream rejected request", 400, [4]int{1, 1, 1, 0}},
				{"exhausted", overload, "overload", 503, [4]int{1, 1, 1, 0}},
				{"passthrough_429", rate, "busy", 429, [4]int{1, 1, 1, 0}},
				{"http", flat, "", 400, [4]int{0, 0, 0, 1}},
				{"upgrade", flat, "", 400, [4]int{1, 0, 0, 0}},
				{"fallback_426", flat, "", 400, [4]int{1, 0, 0, 1}},
				{"fallback_1009", flat, "", 400, [4]int{1, 1, 1, 1}},
				{"http", capabilityWSReject, "", 400, [4]int{0, 0, 0, 1}},
				{"upgrade", capabilityWSReject, "", 400, [4]int{1, 0, 0, 0}},
				{"fallback_426", capabilityWSReject, "", 400, [4]int{1, 0, 0, 1}},
				{"fallback_1009", capabilityWSReject, "", 400, [4]int{1, 1, 1, 1}},
			} {
				name := tc.phase
				if tc.raw == capabilityWSReject && tc.message == "" {
					name += "-capability"
				}
				t.Run(fmt.Sprintf("%s/stream=%t/%s", lane.dir, stream, name), func(t *testing.T) {
					var up *httptest.Server
					var ws *codexWSUpstream
					if tc.phase == "fallback_1009" {
						up, ws = newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
					} else {
						up, ws = newCodexWSScriptUpstream(t, tc.raw)
						if tc.phase == "prewarm" {
							ws.prewarmScript = []string{tc.raw}
						}
					}
					local := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
					transport := domain.CodexResponsesTransportWS
					if tc.phase == "http" {
						transport = domain.CodexResponsesTransportHTTP
					}
					accounts := 2 // A 400 must not reach the second account.
					if tc.phase == "exhausted" {
						accounts = 1
					}
					upgrades, posts := 0, 0
					f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
						status := 400
						if r.Method == http.MethodPost {
							posts++
							_ = r.Body.Close()
						} else {
							upgrades++
							switch tc.phase {
							case "fallback_426":
								status = 426
							case "upgrade":
							default:
								return local.RoundTrip(r)
							}
						}
						return &http.Response{Request: r, StatusCode: status, Header: http.Header{}, ContentLength: int64(len(tc.raw)), Body: io.NopCloser(strings.NewReader(tc.raw))}, nil
					}), transport, accounts, tc.phase != "passthrough_429")
					var fx *rejectWarnFixture
					if tc.status == 429 {
						resetUpstreamRejectGate()
						fx = newRejectWarnFixture(t)
						fx.attach(f.Proxy)
					}
					f.key("ck-1", 1, lane.dir)
					r := httptest.NewRequest(http.MethodPost, lane.path, strings.NewReader(lane.body))
					r.Header.Set("Authorization", "Bearer ck-1")
					w := f.serve(r)
					row := f.drain(t, 1, tc.status)
					require.Equal(t, tc.wire, [4]int{upgrades, len(ws.prewarmsSnapshot()), len(ws.framesSnapshot()), posts})
					require.Equal(t, tc.status, w.Code)
					if tc.status == 429 {
						require.Equal(t, "13", w.Header().Get("Retry-After"))
						rejects := fx.rejects(t)
						require.Len(t, rejects, 1)
						require.Equal(t, "turn-only", rejects[0]["up_param"])
						require.NotContains(t, w.Body.String(), "turn-only")
					}
					body := w.Body.String()
					if lane.dir == domain.ProtocolConvertGeminiToResp {
						require.EqualValues(t, tc.status, gjson.Get(body, "error.code").Int())
						require.True(t, gjson.Get(body, "error.message").Str == "upstream rejected request")
					} else if tc.message == "" {
						require.True(t, body == tc.raw, "HTTP rejection changed")
					} else {
						require.True(t, gjson.Valid(body) && gjson.Get(body, "error.message").Str == tc.message, "missing or invalid error envelope")
						if tc.raw == flat || tc.raw == nested {
							require.True(t, gjson.Get(body, "error.code").Str == "invalid_prompt", "lost input diagnostic")
						}
					}
					if tc.message == "" {
						require.Equal(t, &tc.raw, row.ErrorMessage)
						require.Equal(t, &tc.raw, f.attempts.snapshot()[0].ErrorMessage)
					} else {
						if tc.raw == flat || tc.raw == nested || tc.raw == capabilityWSReject {
							want := `{"error":{"type":"invalid_request_error","code":"invalid_prompt","message":"bad input"}}`
							if tc.raw == capabilityWSReject {
								want = `{"error":{"type":"invalid_request_error","code":"subscription_sharing_unsupported_capability","message":"rejected"}}`
							}
							for _, msg := range []*string{row.ErrorMessage, f.attempts.snapshot()[0].ErrorMessage} {
								require.NotNil(t, msg)
								require.JSONEq(t, want, *msg)
							}
							if lane.dir != domain.ProtocolConvertGeminiToResp {
								require.JSONEq(t, want, body)
							}
						}
						require.False(t, strings.Contains(body, "private-marker") || gjson.Get(body, "status").Exists() || gjson.Get(body, "status_code").Exists(), "event fields leaked")
						for _, msg := range []*string{row.ErrorMessage, f.attempts.snapshot()[0].ErrorMessage} {
							require.True(t, msg != nil && strings.Contains(*msg, tc.message) && !strings.Contains(*msg, "private-marker"), "unsafe or missing persisted diagnostic")
						}
					}
				})
			}
		}
	}
}

func TestCodexRetryFallbackHint(t *testing.T) {
	ws, script := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
	local := newProxyOfficialRewriteTransportWithAssert(t, ws.URL)
	posts := 0
	f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			posts++
			_ = r.Body.Close()
			return retryRefusal(r, "13"), nil
		}
		return local.RoundTrip(r)
	}), domain.CodexResponsesTransportWS, 2, true)
	w := f.serve(contResponsesReq(retryRequest))
	require.Equal(t, 429, w.Code, w.Body.String())
	require.Equal(t, "13", w.Header().Get("Retry-After"))
	require.Len(t, script.framesSnapshot(), 1)
	require.Equal(t, 1, posts)
	f.drain(t, 1, 429)
}

// Exercise the real dialers with only the remaining budget. Neither a live
// transport timeout nor a gateway expiry may cancel the ingress context.
func TestCodexRetryWSDialBudget(t *testing.T) {
	for _, static := range []bool{false, true} {
		for _, stall := range []bool{false, true} {
			t.Run(fmt.Sprintf("static=%t/stall=%t", static, stall), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var cause error
					var dialDeadline time.Time
					rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
						dialDeadline, _ = r.Context().Deadline()
						if stall {
							<-r.Context().Done()
						}
						cause = context.Cause(r.Context())
						return nil, context.DeadlineExceeded
					})
					f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 2, true)
					if static {
						f.staticSecond(t, rt)
					}
					f.hold(t, domain.FormatOpenAIResponsesWS)
					sel, _ := f.hold(t, domain.FormatOpenAIResponsesWS)
					require.EqualValues(t, 2, sel.AccountID)
					r := httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
					deadline := time.Now().Add(2 * time.Second)
					st := attemptState{first: []byte(wsRoundCreate), firstTyp: websocket.MessageText, retryDeadline: &deadline, restrictedUsed: true}
					code, _, _, handled, err := f.wsAttempt.call(r.Context(), nil, r, "test", 10, time.Now(), sel, "gpt-4o", nil, st)
					require.Error(t, err)
					require.False(t, handled)
					require.Zero(t, code)
					require.NoError(t, r.Context().Err())
					require.Equal(t, deadline, dialDeadline)
					et, kind := zeroStatusFailureClass(err)
					if stall {
						require.Equal(t, domain.ErrTimeout, et)
						require.Equal(t, rule.KindTimeout, kind)
						require.ErrorIs(t, cause, errGatewayUpstreamTimeout)
					} else {
						require.Equal(t, domain.ErrNetwork, et)
						require.Equal(t, rule.KindNetwork, kind)
						require.NoError(t, cause)
					}
				})
			})
		}
	}
}

// Admission's single Reader may finish during the first dial. A failed read
// stops migration, while an already queued message belongs to the relay.
func TestCodexRetryImmediateWSReader(t *testing.T) {
	testImmediateWSReader(t, false)
}

func TestCapacityImmediateWSReader(t *testing.T) {
	testImmediateWSReader(t, true)
}

func testImmediateWSReader(t *testing.T, full bool) {
	for _, successor := range []bool{false, true} {
		t.Run(fmt.Sprintf("successor=%t", successor), func(t *testing.T) {
			up, ws := newCodexWSUpstream(t, nil, 2)
			local := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
			ready := make(chan *wsAdmissionRead, 1)
			var calls atomic.Int32
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					pending := pendingWSRead(r.Context())
					ready <- pending
					if pending != nil {
						select {
						case <-pending.done:
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
					}
					if full {
						return capacityReply(r, capacityBody, ""), nil
					}
					return retryRefusal(r, ""), nil
				}
				return local.RoundTrip(r)
			}), domain.CodexResponsesTransportWS, 2, true)
			f.cfg.ConcurrencyWaitTimeout = 5 * time.Second
			first, _ := f.hold(t, domain.FormatOpenAIResponsesWS)
			second, _ := f.hold(t, domain.FormatOpenAIResponsesWS)
			client, done := f.openWS(t, wsRoundCreate)
			require.Eventually(t, func() bool { return f.admission.account.Load() == 1 }, 2*time.Second, time.Millisecond)
			first.Handle.Release()
			var pending *wsAdmissionRead
			select {
			case pending = <-ready:
				require.NotNil(t, pending)
			case <-time.After(3 * time.Second):
				t.Fatal("first dial did not start")
			}
			second.Handle.Release()
			var ticket *admission.Ticket
			if full {
				ticket = f.waiting.Begin(1, 1, 1, 1, 17)
				require.NotNil(t, ticket)
			}
			if !successor {
				_ = client.CloseNow()
				waitAdmissionWSDone(t, pending.done)
				require.Error(t, pending.err)
				waitAdmissionWSDone(t, done)
				if full {
					ticket.Close()
				}
				require.EqualValues(t, 1, calls.Load())
				require.Empty(t, ws.framesSnapshot())
				f.drain(t, 1, 499)
				return
			}
			next := strings.Replace(wsRoundCreate, `"hi"`, `"successor"`, 1)
			require.NoError(t, client.Write(t.Context(), websocket.MessageText, []byte(next)))
			waitAdmissionWSDone(t, pending.done)
			require.NoError(t, pending.err)
			frames := wsReadFrames(t, client, 6)
			require.Contains(t, frames[5], "response.completed")
			_ = client.Close(websocket.StatusNormalClosure, "")
			waitAdmissionWSDone(t, done)
			if full {
				ticket.Close()
				f.requireReleased(t)
				requireCapacityHealth(t, f)
			}
			require.EqualValues(t, 2, calls.Load())
			sent := ws.framesSnapshot()
			require.Len(t, sent, 2)
			require.Contains(t, sent[0], `"hi"`)
			require.Contains(t, sent[1], `"successor"`)
		})
	}
}

type retryWSDeadline struct {
	wsRelayTransport
	writes []time.Time
}

func (tr *retryWSDeadline) Write(ctx context.Context, typ websocket.MessageType, b []byte) error {
	d, _ := ctx.Deadline()
	tr.writes = append(tr.writes, d)
	return tr.wsRelayTransport.Write(ctx, typ, b)
}

func TestCodexRetryWSDialOnly(t *testing.T) {
	up, ws := newCodexWSScriptUpstream(t, responsesWSCompletedFrame)
	local := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
	var deadlines []time.Time
	f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		d, _ := r.Context().Deadline()
		deadlines = append(deadlines, d)
		if len(deadlines) == 1 {
			return retryRefusal(r, "1"), nil
		}
		return local.RoundTrip(r)
	}), domain.CodexResponsesTransportWS, 1, false)
	var relay retryWSDeadline
	f.codexWSTransportWrap = func(tr wsRelayTransport) wsRelayTransport { relay.wsRelayTransport = tr; return &relay }
	client, done := f.openWS(t, wsRoundCreate)
	require.Contains(t, string(readResponsesWSFrame(t, client)), "response.completed")
	_ = client.Close(websocket.StatusNormalClosure, "")
	waitAdmissionWSDone(t, done)
	require.Len(t, deadlines, 2)
	require.False(t, deadlines[0].IsZero())
	require.False(t, deadlines[1].IsZero())
	require.False(t, deadlines[1].After(deadlines[0]))
	require.Equal(t, []time.Time{{}}, relay.writes, "the dial timeout must end at upgrade")
	require.Len(t, ws.framesSnapshot(), 1)
	f.drain(t, 1, 200)
}

func TestCodexRetryWSLifecycle(t *testing.T) {
	for _, action := range []string{"close", "stop", "next", "next then close"} {
		t.Run(action, func(t *testing.T) {
			var calls atomic.Int32
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return retryRefusal(r, "7"), nil
			}), domain.CodexResponsesTransportWS, 2, true)
			client, done := f.openWS(t, wsRoundCreate)
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			require.Eventually(t, func() bool {
				n, b := f.waiting.Depth()
				f.wsConns.mu.Lock()
				defer f.wsConns.mu.Unlock()
				for _, parked := range f.wsConns.conns {
					if parked != nil {
						return n == 1 && b >= len(wsRoundCreate)
					}
				}
				return false
			}, 2*time.Second, time.Millisecond)
			status := 499
			switch action {
			case "close":
				_ = client.CloseNow()
			case "stop":
				f.StopAdmission()
				f.CloseAllWS(ctx)
				_, msg, err := client.Read(ctx)
				require.NoError(t, err)
				require.Contains(t, string(msg), errAdmissionStopped.msg)
				status = 503
			default:
				require.NoError(t, client.Write(ctx, websocket.MessageBinary, []byte(wsRoundCreate)))
				if action == "next then close" {
					// The subsequent close is behind a successfully read data header.
					_ = client.Close(websocket.StatusNormalClosure, "")
				} else {
					_, msg, err := client.Read(ctx)
					require.NoError(t, err)
					require.Contains(t, string(msg), `"error"`)
				}
				status = 429
			}
			waitAdmissionWSDone(t, done)
			require.EqualValues(t, 1, calls.Load())
			f.drain(t, 1, status)
		})
	}
}
