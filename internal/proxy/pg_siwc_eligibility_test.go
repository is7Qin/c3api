// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/latch"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/usage"
)

// Interpose a real recovery after all review reads, immediately before the
// real SQL CAS. Never implement the K/E predicate in the test.
type reviewPGStore struct {
	*repository.AccountRepo
	recoverRevision int64
	writes          int
	result          error
}

func (s *reviewPGStore) FailAccountCAS(ctx context.Context, id, k, e int64, source string, at time.Time, reason string) error {
	s.writes++
	if s.recoverRevision != 0 {
		if err := s.RecoverAccountCAS(ctx, id, s.recoverRevision); err != nil {
			return err
		}
	}
	s.result = s.AccountRepo.FailAccountCAS(ctx, id, k, e, source, at, reason)
	return s.result
}

func TestSIWCReviewPG(t *testing.T) {
	for _, phase := range []string{"confirmed", "fast_403", "recover_during_post", "recover_before_cas"} {
		t.Run(phase, func(t *testing.T) { testSIWCReviewPG(t, phase) })
	}
}

func testSIWCReviewPG(t *testing.T, phase string) {
	ctx := t.Context()
	repos := modelsPGTestDB(t)
	tpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "siwc-ws", CredentialType: credential.TypeSIWC,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		Models:           []string{"gpt-4o"}, ModelMapping: domain.ModelMapping{},
	})
	require.NoError(t, err)
	_, _, err = repos.TemplateExts.UpsertTemplateExt(ctx, &domain.TemplateExt{
		TemplateID: tpl.ID, CredentialType: credential.TypeSIWC, StripImageTools: new(true),
		CodexResponsesTransport: domain.CodexResponsesTransportWS,
	}, func(*domain.TemplateExt) (bool, error) { return false, nil })
	require.NoError(t, err)
	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "review", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)
	a, err := repos.Accounts.CreateAccount(ctx, &domain.Account{Name: "review", TemplateID: tpl.ID, MaxConcurrency: 1, Enabled: true})
	require.NoError(t, err)
	require.NoError(t, repos.Accounts.SetAccountGroups(ctx, a.ID, []int64{g.ID}))
	_, err = repos.AccountExts.UpsertAccountExt(ctx, siwcGuardExt(a.ID, "at", "rt"))
	require.NoError(t, err)

	up, ws := newCodexWSCloseUpstream(t, websocket.StatusInternalError, protocolMetadataFrame)
	rt, post := reviewLoopback(t, up.URL, 403)
	pool := testEgressPool(rt)
	var health recordingHealthSink
	re := rule.New(rule.Config{}, repos.Rules, nil, &health, nil)
	require.NoError(t, re.Reload(ctx))
	sched := scheduler.New(scheduler.Config{SyncInterval: time.Hour, Egress: pool}, repos.Groups, re, nil, nil, nil, nil)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)

	// A strip-enabled template must have the same fingerprint on both reads.
	sel, err := sched.Select(g.ID, domain.FormatOpenAIResponses, "gpt-4o")
	require.NoError(t, err)
	ticket, ok := scheduler.SIWCReviewFor(sel)
	sel.HandleOrDetached().Release()
	require.True(t, ok)
	current, err := repos.Accounts.GetAccountWithTemplate(ctx, a.ID)
	require.NoError(t, err)
	fp, err := domain.AccountCandidateFingerprint(current)
	require.NoError(t, err)
	require.Equal(t, ticket.Fingerprint, domain.CandidateFPHex(fp))
	require.True(t, ticket.MatchesAccount(current))

	store := &reviewPGStore{AccountRepo: repos.Accounts}
	if phase == "recover_before_cas" {
		store.recoverRevision = current.LifecycleRevision
	}
	lock := &recordingLatch{LatchStore: latch.NewLatchStore()}
	pub := &recordingGroupPublisher{}
	deps := sdkbridge.FailureDeps{Store: store, Failer: sched, Invalidator: sched, Latch: lock, Publisher: pub}
	adapter := sdkbridge.NewCodex(sdkbridge.NewFailureHandler(deps), pool, nil, sdkbridge.RotationDeps{})
	worker := sdkbridge.NewSIWCEligibilityWorker(deps, repos.AccountExts.GetOwnedAccountCredential, sched.SIWCReviewEgress)
	require.NoError(t, worker.Start(ctx))
	t.Cleanup(func() { require.NoError(t, worker.Close(context.Background())) })
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": activeKey(1, 1, g.ID)}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(ctx))
	require.NoError(t, repos.EnsureUsageLogPartitioned(ctx, time.Now()))
	rec := usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour}, repos.Usages, nil)
	p := New(Config{MaxBodySize: 1 << 20, FailoverAttempts: 2, UpstreamStreamTimeout: 15 * time.Second, UsageCapture: true},
		sched, rec, nil, auth, nil, nil, nil, Deps{Codex: adapter, SIWCEligibility: worker})
	if phase == "fast_403" {
		post.release() // no server-side delay protecting the original submission
		var attempts captureAttemptSink
		checkReviewOrder(t, p, &attempts)
		out := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(out, contResponsesReq(retryRequest))
		require.Equal(t, 502, out.Code)
		rows := attempts.snapshot()
		require.Len(t, rows, 1)
		require.Equal(t, string(domain.Err5xx), rows[0].ErrorType)
		require.Equal(t, a.ID, rows[0].AccountID)
	} else {
		srv := httptest.NewServer(AIRouter(p))
		t.Cleanup(srv.Close)
		resp, _ := postStreamResponses(t, srv)
		require.Equal(t, 502, resp.StatusCode)
		post.wait(t, worker)
		before, err := repos.Accounts.GetAccount(ctx, a.ID)
		require.NoError(t, err)
		require.Nil(t, before.FailedAt, "1011 alone must not disable an account")
		if phase == "recover_during_post" {
			require.NoError(t, repos.Accounts.RecoverAccountCAS(ctx, a.ID, current.LifecycleRevision))
		}
		post.release()
	}
	require.Len(t, ws.framesSnapshot(), 1)
	require.EqualValues(t, 1, sched.RuleEventsSubmitted())
	sched.FlushRules()
	events := health.eventsFor(a.ID)
	require.Len(t, events, 1)
	require.Equal(t, rule.Kind5xx, events[0].kind)
	eventually(t, "review finished", func() bool { return reviewStats(t, worker)["eligibility_inflight"] == 0 })
	require.NoError(t, worker.Close(ctx))
	require.Equal(t, int32(1), post.calls.Load())
	require.NoError(t, rec.Close(ctx))
	bills, err := repos.Usages.QueryUsages(ctx, repository.UsageQuery{})
	require.NoError(t, err)
	require.Empty(t, bills)
	account, err := repos.Accounts.GetAccount(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, ticket.IdentityRevision, account.IdentityRevision)
	require.Equal(t, ticket.FailureEpoch+1, account.FailureEpoch)
	acquired, cleared := lock.snapshot()
	stats := reviewStats(t, worker)
	require.EqualValues(t, 1, stats["eligibility_admitted"])
	require.Zero(t, stats["eligibility_suppressed"])
	if phase == "confirmed" || phase == "fast_403" {
		require.EqualValues(t, 1, stats["eligibility_confirmed"])
		require.Equal(t, 1, store.writes)
		require.NoError(t, store.result)
		require.NotNil(t, account.FailedAt)
		require.NotNil(t, account.FailureSource)
		require.Equal(t, domain.FailureSourceIneligible, *account.FailureSource)
		require.Equal(t, []latchAcquire{{a.ID, ticket.Fingerprint, ticket.IdentityRevision}}, acquired)
		require.Equal(t, []int64{a.ID}, cleared)
		require.Equal(t, [][]int64{{g.ID}}, pub.published())
		runtime, ok := sched.Runtime(a.ID)
		require.True(t, ok)
		require.Equal(t, domain.StatusDisabled, runtime.Status)
		return
	}
	require.Nil(t, account.FailedAt)
	require.Nil(t, account.FailureSource)
	require.Empty(t, acquired)
	require.Empty(t, cleared)
	require.Empty(t, pub.published())
	if phase == "recover_before_cas" {
		require.EqualValues(t, 1, stats["eligibility_confirmed"], "confirmed is not committed")
		require.Equal(t, 1, store.writes)
		require.ErrorIs(t, store.result, repository.ErrStaleIdentityRevision)
	} else {
		require.EqualValues(t, 1, stats["eligibility_stale"])
		require.Zero(t, store.writes)
	}
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)
	again, err := sched.Select(g.ID, domain.FormatOpenAIResponses, "gpt-4o")
	require.NoError(t, err)
	again.HandleOrDetached().Release()
}
