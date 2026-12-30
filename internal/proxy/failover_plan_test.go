// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identityfence"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
)

// selectWithPlan reserves one non-waiting fixture lease. Production first
// dispatch goes through admitFirst, including when waiting is disabled.
func (p *Proxy) selectWithPlan(groupID int64, format domain.RequestFormat, model string, identity api.AttemptPlanIdentity, execution scheduler.Execution) (*api.Selection, scheduler.AttemptPlan, api.Attempt, error) {
	plan, err := p.newPlan(identity, scheduler.RouteRefFor(groupID, string(format), model), execution, scheduler.Eligibility{})
	if err != nil {
		return nil, plan, api.Attempt{}, err
	}
	sel, attempt, err := p.selectNextWithPlan(&plan)
	if err != nil {
		return nil, plan, api.Attempt{}, err
	}
	return sel, plan, attempt, nil
}

func TestAttemptPlanIdentityNoFeatureGetters(t *testing.T) {
	plan := reflect.TypeOf((*scheduler.AttemptPlan)(nil))
	var methods []string
	for i := range plan.NumMethod() {
		methods = append(methods, plan.Method(i).Name)
	}
	require.Equal(t, []string{"AbandonLastAttempt", "BindingOnly", "CanonicalClass", "ContinuationIncompatible", "CurrentAttempt", "FirstRouteReason", "Identity"}, methods,
		"the proxy consumes scan errors and the winning reason, not protocol-specific plan state or a second reservation API")
	// FirstRouteReason exposes only the finite, protocol-independent winning result.
	var _ func(*scheduler.AttemptPlan) scheduler.FirstRouteReason = (*scheduler.AttemptPlan).FirstRouteReason
}

func TestNormalizedFailoverAttempts(t *testing.T) {
	p := &Proxy{cfg: Config{FailoverAttempts: 0}}
	require.Equal(t, 3, p.normalizedAttempts(), "0 must normalize to default 3")
	p.cfg.FailoverAttempts = 10
	require.Equal(t, 8, p.normalizedAttempts(), ">8 must clamp to 8")
	p.cfg.FailoverAttempts = 1
	require.Equal(t, 1, p.normalizedAttempts())
	p.cfg.FailoverAttempts = 8
	require.Equal(t, 8, p.normalizedAttempts())
	p.cfg.FailoverAttempts = 2
	require.Equal(t, 2, p.normalizedAttempts())
}

func TestSelectWithPlan_FirstSelectionUsesPlanWhenIdentityAvailable(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	p := newTestProxy(t, up.URL, 1)
	// add second account for plan lanes
	tpl2 := &domain.Template{ID: 2, Name: "t2", BaseURL: up.URL, CredentialType: "api_key", SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"}}
	loader := p.sched.Loader().(noopLoader)
	loader.accs[10] = append(loader.accs[10], &domain.Account{ID: 2, TemplateID: 2, Template: tpl2, UpstreamKey: "sk-upstream", Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4})
	require.NoError(t, p.sched.InvalidateAllSync())
	publishTestRoutes(t, p.sched)

	schedRoute := scheduler.RouteRefFor(10, string(domain.FormatOpenAIChat), "gpt-4o")
	// 精确模型桶显式编译（默认桶由 publishTestRoutes 武装）——计划身份应携带
	// 命中路由的 canonical RouteClassID。
	p.sched.PublishDecisionForTest(schedRoute, &scheduler.RouteDecision{Primary: []scheduler.CompiledCandidate{{AccountID: 1}, {AccountID: 2}}})
	identity := scheduler.AttemptPlanIdentity{RequestID: "req-123", UserID: 1}
	sel, plan, _, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o", identity, scheduler.Execution{})
	require.NoError(t, err)
	require.NotNil(t, sel)
	// Plan-only contract: a successful selection is plan-backed, never a
	// plan-less selection.
	// the session is a stack value — bound identity echoes the request.
	require.Equal(t, "req-123", plan.Identity().RequestID)
	// RouteClassID is borrowed from the interned published decision.
	dec, ok := p.sched.View().DecisionView().Route(10, string(domain.FormatOpenAIChat), "gpt-4o")
	require.True(t, ok)
	require.NotEmpty(t, dec.RouteClassID)
	require.Equal(t, dec.RouteClassID, plan.Identity().RouteClassID)
	sel.HandleOrDetached().Release()
	next, _, err := p.selectNextWithPlan(&plan)
	require.NoError(t, err)
	next.Handle.Release()
	require.EqualValues(t, 2, next.AccountID)
	_, _, err = p.selectNextWithPlan(&plan)
	require.ErrorIs(t, err, api.ErrAttemptsExhausted)
}

func TestSelectWithPlan_ConvertedRouteUsesTargetIdentity(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	p := newTestProxy(t, up.URL, 1)
	loader := p.sched.Loader().(noopLoader)
	tplResp := &domain.Template{ID: 2, Name: "tr", BaseURL: up.URL, CredentialType: "api_key", SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	loader.accs[10] = append(loader.accs[10], &domain.Account{ID: 2, TemplateID: 2, Template: tplResp, UpstreamKey: "sk-upstream", Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4})
	require.NoError(t, p.sched.InvalidateAllSync())
	publishTestRoutes(t, p.sched)

	respRoute := scheduler.RouteRefFor(10, string(domain.FormatOpenAIResponses), "gpt-4o")
	// 精确模型桶显式编译——转换路由的计划身份携带目标 canonical RouteClassID。
	p.sched.PublishDecisionForTest(respRoute, &scheduler.RouteDecision{Primary: []scheduler.CompiledCandidate{{AccountID: 2}}})
	identity := scheduler.AttemptPlanIdentity{RequestID: "req-conv", UserID: 1}
	sel2, plan2, _, err2 := p.selectWithPlan(10, domain.FormatOpenAIResponses, "gpt-4o", identity, scheduler.Execution{})
	require.NoError(t, err2)
	require.NotNil(t, sel2)
	// the session is a stack value — bound identity echoes the request.
	require.Equal(t, "req-conv", plan2.Identity().RequestID, "plan-only contract: selection is plan-backed")
	// RouteClassID is borrowed from the interned published decision.
	dec2, ok := p.sched.View().DecisionView().Route(10, string(domain.FormatOpenAIResponses), "gpt-4o")
	require.True(t, ok)
	require.Equal(t, dec2.RouteClassID, plan2.Identity().RouteClassID)
	sel2.HandleOrDetached().Release()
}

func retryBase(commit CommitState, result AttemptResult, status AttemptStatus, terminal bool) AttemptOutcome {
	return AttemptOutcome{
		ID: "a1", RouteClassID: "rc", QualityClassID: "qc1", Fingerprint: "fp", TemplateID: 1, AccountID: 1,
		RequestedModel: "gpt-4o", MappedModel: "gpt-4o", CallerCategory: CallerChat, OperationTag: "chat_completions", Ordinal: 1,
		Lane: LanePrimary, Generation: 1, IdentityRevision: 1, Commit: commit, Result: result, HTTPStatus: status, Terminal: terminal,
	}
}

// Legacy matrix tests project one available dispatch with no special evidence.
func (*Proxy) shouldRetryWithPlan(ctx context.Context, o AttemptOutcome, hard bool) bool {
	o.HardContinuation = o.HardContinuation || hard
	return decideRecovery(recoveryInput{
		outcome: o, remaining: 1, canceled: ctx != nil && ctx.Err() != nil,
	}).first != recoveryStop
}

func TestFailoverPlan_RetryGatingViaMatrix(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.False(t, (&Proxy{}).shouldRetryWithPlan(ctx, retryBase(CommitUpstreamResponded, ResultFailed, 503, false), false))
	require.True(t, CanRetry(CallerChat, func() AttemptOutcome { o := retryBase(CommitNotSent, ResultFailed, 0, false); return o }()))
	require.True(t, CanRetry(CallerChat, func() AttemptOutcome {
		o := retryBase(CommitUpstreamResponded, ResultFailed, 429, false)
		o.HardContinuation = false
		return o
	}()))
	require.False(t, CanRetry(CallerChat, func() AttemptOutcome { o := retryBase(CommitUpstreamResponded, ResultFailed, 500, true); return o }()))
	require.False(t, CanRetry(CallerChat, func() AttemptOutcome {
		o := retryBase(CommitResponseStarted, ResultFailed, 500, true)
		o.BusinessFrameSent = true
		return o
	}()))
	require.False(t, CanRetry(CallerChat, func() AttemptOutcome {
		o := retryBase(CommitSentAmbiguous, ResultFailed, 0, true)
		o.BusinessFrameSent = true
		return o
	}()))
	require.False(t, CanRetry(CallerChat, func() AttemptOutcome { o := retryBase(CommitNotSent, ResultClientCancel, 0, true); return o }()))
	require.False(t, CanRetry(CallerChat, func() AttemptOutcome {
		o := retryBase(CommitUpstreamResponded, ResultFailed, 429, true)
		o.HardContinuation = true
		return o
	}()))
	require.False(t, CanRetry(CallerChat, func() AttemptOutcome {
		o := retryBase(CommitUpstreamResponded, ResultFailed, 400, true)
		o.IsMalformed = true
		return o
	}()))
}

func TestFailoverPlan_AttemptsExhaustedVsNoAvailable(t *testing.T) {
	// plan with zero candidates => ErrNoAvailable, plan with candidates but all gates reject => ErrAttemptsExhausted
	s := newTestSchedulerForPlan(t)
	emptyRoute := scheduler.RouteRefFor(10, string(domain.FormatOpenAIChat), "missing")
	_, err := s.NewAttemptPlan(scheduler.AttemptPlanIdentity{RequestID: "r1", UserID: 1}, emptyRoute, scheduler.Execution{}, scheduler.Eligibility{})
	// Sentinel update (plan-not-ready): this scheduler is static-only (no
	// compiled decision ever published), so the miss is compile lag, not an
	// unroutable model — ErrPlanNotReady (503), not ErrFormatUnavailable.
	// The genuinely-unroutable 404 is locked by scheduler_test.go:456,471,490,534
	// on compiled schedulers.
	require.ErrorIs(t, err, api.ErrPlanNotReady)
	s.PublishDecisionForTest(emptyRoute, &scheduler.RouteDecision{})
	emptyPlan, err := s.NewAttemptPlan(api.AttemptPlanIdentity{}, emptyRoute, scheduler.Execution{}, scheduler.Eligibility{})
	require.NoError(t, err)
	_, _, err = s.ReserveAttempt(&emptyPlan)
	require.ErrorIs(t, err, api.ErrNoAvailable)
	require.NotErrorIs(t, err, api.ErrAttemptsExhausted)
	route := scheduler.RouteRefFor(10, string(domain.FormatOpenAIChat), "gpt-4o")
	s.PublishDecisionForTest(route, &scheduler.RouteDecision{Primary: compiledCandidates([]int64{1})})
	fullPlan, err := s.NewAttemptPlan(api.AttemptPlanIdentity{}, route, scheduler.Execution{}, scheduler.Eligibility{})
	require.NoError(t, err)
	s.FailAccount(1)
	_, _, err = s.ReserveAttempt(&fullPlan)
	require.ErrorIs(t, err, api.ErrAttemptsExhausted)
	require.NotErrorIs(t, err, api.ErrNoAvailable)
}

func TestFailoverPlan_ReservationRejectionDoesNotConsumeDispatch(t *testing.T) {
	p := chatProxyWithPlan(t, "https://u.invalid", 3, []int64{1, 2, 3})
	p.sched.FailAccount(1)
	sel, plan, a1, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o", api.AttemptPlanIdentity{}, scheduler.Execution{})
	require.NoError(t, err)
	sel.Handle.Release()
	require.Equal(t, int64(2), a1.AccountID)
	require.Equal(t, uint8(1), a1.Ordinal)
	sel, a2, err := p.selectNextWithPlan(&plan)
	require.NoError(t, err)
	sel.Handle.Release()
	require.Equal(t, int64(3), a2.AccountID)
	require.Equal(t, uint8(2), a2.Ordinal)
	require.Equal(t, a1.AttemptID, *a2.PreviousAttemptID)
}

func TestFailoverPlan_DuplicateIDsRejectedAtPlanBoundary(t *testing.T) {
	// Given
	decision := &scheduler.RouteDecision{
		Primary: []scheduler.CompiledCandidate{{AccountID: 1}, {AccountID: 2}}, Explore: scheduler.ExploreDecision{Ordered: []scheduler.CompiledCandidate{{AccountID: 2}, {AccountID: 3}}, Weights: map[int64]int{2: 100, 3: 100}, Cumulative: []uint64{100, 200}, Total: 200, Fallback: []uint16{1}}, Degraded: []scheduler.CompiledCandidate{{AccountID: 1}, {AccountID: 4}},
	}

	// When
	s := newTestSchedulerForPlan(t)
	route := scheduler.RouteRefFor(10, string(domain.FormatOpenAIChat), "gpt-4o")
	s.PublishDecisionForTest(route, decision)
	_, err := s.NewAttemptPlan(api.AttemptPlanIdentity{}, route, scheduler.Execution{}, scheduler.Eligibility{})

	// Then
	var invalid *scheduler.InvalidRouteDecisionError
	require.ErrorAs(t, err, &invalid)
	require.ErrorIs(t, err, scheduler.ErrInvalidRouteDecision)
}

func TestFailoverPlan_ReleaseExactlyOnceBeforeRetry(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	defer up.Close()
	p := newTestProxy(t, up.URL, 1)
	loader := p.sched.Loader().(noopLoader)
	tpl2 := &domain.Template{ID: 2, Name: "t2", BaseURL: up.URL, CredentialType: "api_key", SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"}}
	loader.accs[10] = append(loader.accs[10], &domain.Account{ID: 2, TemplateID: 2, Template: tpl2, UpstreamKey: "sk-upstream", Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4})
	require.NoError(t, p.sched.InvalidateAllSync())
	publishTestRoutes(t, p.sched)

	p.cfg.FailoverAttempts = 2
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	// both accounts should have released concurrency exactly once
	for _, id := range []int64{1, 2} {
		ri, ok := p.sched.Runtime(id)
		require.True(t, ok)
		require.Equal(t, int64(0), ri.Concurrency, "account %d must be released exactly once", id)
	}
}

// helpers for plan tests
func newTestSchedulerForPlan(t *testing.T) *scheduler.Scheduler {
	t.Helper()
	tpl := &domain.Template{ID: 1, Name: "t", BaseURL: "http://127.0.0.1:9", CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"}}
	accs := map[int64][]*domain.Account{10: {{ID: 1, TemplateID: 1, Template: tpl, UpstreamKey: "k", Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4}}}
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, nil, nil)
	require.NoError(t, re.Reload(context.Background()))
	s := scheduler.New(scheduler.Config{SyncInterval: 1000000000000}, noopLoader{accs: accs}, re, nil, nil, nil, nil)
	require.NoError(t, s.InvalidateAllSync())
	return s
}

// chatProxy builds a proxy on group 10 with n chat accounts (IDs 1..n) all
// pointing at the same upstream, and publishes a compiled plan over them.
func chatProxyWithPlan(t *testing.T, upstream string, n int, primary []int64) *Proxy {
	t.Helper()
	p := newTestProxy(t, upstream, 1)
	loader := p.sched.Loader().(noopLoader)
	for id := int64(2); id <= int64(n); id++ {
		tplx := &domain.Template{ID: id, Name: "t", BaseURL: upstream, CredentialType: "api_key", SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"}}
		loader.accs[10] = append(loader.accs[10], &domain.Account{ID: id, TemplateID: id, Template: tplx, UpstreamKey: "sk-upstream", Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4})
	}
	require.NoError(t, p.sched.InvalidateAllSync())
	publishTestRoutes(t, p.sched)

	route := scheduler.RouteRefFor(10, string(domain.FormatOpenAIChat), "gpt-4o")
	compiled := make([]scheduler.CompiledCandidate, len(primary))
	for i, id := range primary {
		compiled[i] = scheduler.CompiledCandidate{AccountID: id}
	}
	p.sched.PublishDecisionForTest(route, &scheduler.RouteDecision{Primary: compiled})
	return p
}

func TestSelectWithPlan_StampsNormalizedMaxAttempts(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	p := chatProxyWithPlan(t, up.URL, 6, []int64{1, 2, 3, 4, 5, 6})
	for _, limit := range []int{5, 6} { // the sixth candidate is eligible if the budget permits it
		p.cfg.FailoverAttempts = limit
		rm := &reqMeta{meta: projectKey(activeKey(1, 1, 10)), format: domain.FormatOpenAIChat}
		in := p.firstRoute(t.Context(), chatReq("ck-1"), rm, "req-stamp", "gpt-4o", 0)
		d := p.admitFirst(&in)
		require.NoError(t, d.err)
		require.Equal(t, "req-stamp", d.plan.Identity().RequestID)
		for i := 1; i <= limit; i++ {
			require.NoError(t, d.err)
			require.EqualValues(t, i, d.sel.AccountID)
			require.EqualValues(t, i, d.attempt.Ordinal)
			d.dropLease()
			d.sel, d.attempt, d.err = p.selectNextWithPlan(&d.plan)
		}
		require.ErrorIs(t, d.err, api.ErrAttemptsExhausted)
		require.Nil(t, d.sel)
	}
}

func TestSelectWithPlan_LateEligibleOverflowAccount(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	p := chatProxyWithPlan(t, up.URL, 3, []int64{1, 2, 3})
	// Latch the first two plan candidates: the third (late in the tail) must
	// still be reservable — no truncation, no false exhaustion.
	loader := p.sched.Loader().(noopLoader)
	for _, a := range loader.accs[10][:2] {
		fp, err := identityfence.CandidateFingerprint(a)
		require.NoError(t, err)
		require.True(t, p.sched.TryLatch(a.ID, fp, a.IdentityRevision))
	}

	sel, plan, _, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o", scheduler.AttemptPlanIdentity{RequestID: "req-overflow", UserID: 1}, scheduler.Execution{})
	require.NoError(t, err)
	// the session is a stack value — bound identity echoes the request.
	require.Equal(t, "req-overflow", plan.Identity().RequestID)
	require.Equal(t, int64(3), sel.AccountID)
	sel.HandleOrDetached().Release()
}

func TestFailoverLoop_PlanDispatchBoundedByMaxAttempts(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
	}))
	defer up.Close()
	p := chatProxyWithPlan(t, up.URL, 4, []int64{1, 2, 3, 4})
	p.cfg.FailoverAttempts = 2

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	require.Equal(t, int64(2), hits.Load(), "dispatch must stop at max attempts")
	for id := int64(1); id <= 4; id++ {
		ri, ok := p.sched.Runtime(id)
		require.True(t, ok)
		require.Equal(t, int64(0), ri.Concurrency, "account %d lease must be released exactly once", id)
	}
}

// Zero-byte upstream 5xx (retryable set) replays across accounts up to the
// attempt budget: the upstream answered before any business byte was written,
// so another account can still serve the request. Codes outside the retryable
// set (501/505/...) still terminate — see retry_matrix_5xx_test.go.
func TestFailoverLoop_Plan5xxReplaysZeroByteAttempts(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	defer up.Close()
	p := chatProxyWithPlan(t, up.URL, 4, []int64{1, 2, 3, 4})
	p.cfg.FailoverAttempts = 3

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	require.Equal(t, int64(3), hits.Load(), "zero-byte 5xx may replay across accounts within the attempt budget")
	for id := int64(1); id <= 4; id++ {
		ri, ok := p.sched.Runtime(id)
		require.True(t, ok)
		require.Equal(t, int64(0), ri.Concurrency, "account %d lease must be released exactly once", id)
	}
}

func tplForPlan(id int64) *domain.Template {
	return &domain.Template{ID: id, Name: "t", BaseURL: "http://127.0.0.1:9", CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"}}
}
