// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"encoding/hex"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/quality"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/service"
)

// The import counters are not an identity oracle. Read the live pair from PG
// and explicitly enable it if deletion had no positive quota evidence.
func reentryImport(t *testing.T, svc *service.Service, pool *pgxpool.Pool, tpl, group int64, subject string, cfg domain.CodexImportConfig) (a, b int64) {
	t.Helper()
	ctx := t.Context()
	result, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{{CodexEmail: subject + "@example.invalid", CodexAccountID: subject,
		CodexOAuthToken: "fixture", CodexOAuthRefreshToken: "refresh", MaxConcurrency: new(1)}}, &tpl, &group, cfg)
	require.NoError(t, err)
	require.Empty(t, result.Failed)
	var enabled bool
	const pair = `SELECT a.id,e.id,a.enabled FROM accounts a JOIN account_exts e ON e.account_id=a.id WHERE a.deleted_at IS NULL AND e.codex_account_id=$1`
	require.NoError(t, pool.QueryRow(ctx, pair, subject).Scan(&a, &b, &enabled))
	if !enabled {
		_, err = svc.PatchAccount(ctx, a, repository.AccountPatch{Enabled: new(true)}, nil)
		require.NoError(t, err)
		require.NoError(t, pool.QueryRow(ctx, pair, subject).Scan(&a, &b, &enabled))
	}
	require.True(t, enabled)
	return a, b
}

func reentryCompile(t *testing.T, s *scheduler.Scheduler, ref scheduler.RouteRef) scheduler.RoutingPlanRoute {
	t.Helper()
	before := s.CurrentRoutingPlan().Generation
	require.NoError(t, s.InvalidateAllSync())
	waitFlush(t, func() bool { return s.CurrentRoutingPlan().Generation > before && s.View().DecisionView() != nil })
	for _, r := range s.CurrentRoutingPlan().Routes {
		if r.Ref.GroupID == ref.GroupID && r.Ref.Model == ref.Model && r.Ref.Format == ref.Format && r.Ref.OperationTag == ref.OperationTag {
			return r
		}
	}
	t.Fatal("missing Responses route")
	return scheduler.RoutingPlanRoute{}
}

// Occupy the reference as well. This forces even the last degraded candidate
// to be attempted, without guessing an exploration hash or rewriting a plan.
func reentryReserve(t *testing.T, s *scheduler.Scheduler, r scheduler.RoutingPlanRoute, id int64) scheduler.Attempt {
	t.Helper()
	plan := func() scheduler.AttemptPlan {
		p, err := s.NewAttemptPlan(scheduler.AttemptPlanIdentity{RequestID: "learning"}, r.Ref, scheduler.Execution{MaxAttempts: 1}, scheduler.Eligibility{})
		require.NoError(t, err)
		return p
	}
	var chosen *scheduler.Selection
	var att scheduler.Attempt
	for range r.Candidates {
		p := plan()
		sel, attempt, err := s.ReserveFirst(&p, &scheduler.FirstReservation{})
		require.NoError(t, err)
		defer sel.Handle.Release()
		require.Equal(t, sel.AccountID, attempt.AccountID)
		if sel.AccountID == id {
			chosen, att = sel, attempt
		}
	}
	require.NotNil(t, chosen)
	p := plan()
	var blocked scheduler.FirstReservation
	_, _, err := s.ReserveFirst(&p, &blocked)
	require.Error(t, err)
	require.True(t, blocked.Busy)
	chosen.Handle.Release()
	p = plan()
	again, retry, err := s.ReserveAttempt(&p)
	require.NoError(t, err)
	again.Handle.Release()
	require.Equal(t, id, retry.AccountID)
	require.Equal(t, att.Lane, retry.Lane)
	require.Equal(t, att.CandidateFingerprint, retry.CandidateFingerprint)
	return att
}

func TestReentryLearningPG(t *testing.T) {
	for _, source := range []string{"live", "settled"} {
		for _, prior := range []scheduler.AttemptLane{scheduler.AttemptLanePrimary, scheduler.AttemptLaneDegraded} {
			t.Run(source+"/"+string(prior), func(t *testing.T) { reentryLearning(t, source == "live", prior) })
		}
	}
}

func reentryLearning(t *testing.T, live bool, prior scheduler.AttemptLane) {
	ctx := t.Context()
	repos, pool := newOpsPGRepos(t)
	svc := service.New(service.Deps{Store: repos, Invalidate: service.NopInvalidator{}, EmailCodeStore: testEmailCodes})
	group, err := repos.CreateGroup(ctx, &domain.Group{Name: "group", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000})
	require.NoError(t, err)
	tpl, err := repos.CreateTemplate(ctx, &domain.Template{Name: "learning", CredentialType: credential.TypeCodexOAuth,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"m"}, ModelMapping: domain.ModelMapping{}})
	require.NoError(t, err)
	add := func(name string) (int64, int64) {
		return reentryImport(t, svc, pool, tpl.ID, group.ID, name, domain.CodexImportConfig{})
	}
	oldA, oldB := add("subject")
	var peer int64
	if prior == scheduler.AttemptLaneDegraded {
		peer, _ = add("reference")
	}
	m := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	require.NoError(t, repos.Partitions.EnsureRoutingPartitions(ctx, m))
	rec, err := quality.NewRecorder(100)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rec.Close()) })
	ref := scheduler.RouteRefFor(group.ID, string(domain.FormatOpenAIResponses), "m")
	var unknown atomic.Bool
	var s *scheduler.Scheduler
	var window atomic.Pointer[scheduler.WindowedQuality]
	var stopLoop context.CancelFunc
	stop := func() {
		if s != nil {
			stopLoop()
			closeCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			require.NoError(t, s.Close(closeCtx))
		}
	}
	t.Cleanup(stop)
	restart := func(record *quality.Recorder) {
		t.Helper()
		stop()
		provider := NewWindowedQualityProvider(record, repos.Partitions)
		s = scheduler.New(scheduler.Config{SyncInterval: time.Hour}, repos.Groups, rule.New(rule.Config{}, repos.Rules, nil, nil, nil), nil, nil, nil, nil)
		loop, cancel := context.WithCancel(ctx)
		stopLoop = cancel
		require.NoError(t, s.Start(loop, &scheduler.CompilerSources{
			Quality: func(time.Time) scheduler.WindowedQuality { w := provider(m); window.Store(&w); return w },
			Prices: func() map[string]domain.ResolvedPrices {
				if unknown.Load() {
					return nil
				}
				return map[string]domain.ResolvedPrices{"m": {InputPerM: new(int64(1000)), OutputPerM: new(int64(1000))}}
			},
		}))
	}
	decode := func(value string) [32]byte {
		b, err := hex.DecodeString(value)
		require.NoError(t, err)
		require.Len(t, b, 32)
		return [32]byte(b)
	}
	key := func(a scheduler.Attempt) quality.Key {
		return quality.CanonicalKey(decode(a.RouteClassID), decode(a.QualityClassID), decode(a.CandidateFingerprint))
	}
	index := func(k quality.Key) scheduler.CandidateQualityKey {
		return scheduler.CandidateQualityKey{RouteClassID: k.RouteClassID, Fingerprint: k.Fingerprint}
	}
	row := func(k quality.Key, minute time.Time, n, ttft, log int64) *quality.QualityMinute {
		q := quality.NewQualityMinute(minute.Unix(), k)
		q.SetAttempts(n)
		q.SetSuccesses(n)
		q.SetTTFTCount(ttft)
		q.SetSumQ32(ttft * log << 32)
		q.SetSumSqQ32(ttft * log * log << 32)
		q.SetInputTokens(n * 10)
		q.SetOutputTokens(n * 5)
		return q
	}
	persist := func(q *quality.QualityMinute) {
		t.Helper()
		require.NoError(t, repos.Partitions.UpsertQualityRow(ctx, repository.RoutingQualityRow{
			IdentityVersion: q.IdentityVersion(), RouteClassID: q.RouteClassID(), QualityClassID: q.QualityClassID(), CandidateFingerprint: q.Fingerprint(),
			InstanceSrc: "learning", BucketMinute: time.Unix(q.Minute(), 0).UTC(), AbsoluteSequence: q.Attempts() + q.TTFTCount(),
			Attempts: q.Attempts(), Successes: q.Successes(), TTFTN: q.TTFTCount(), TTFTSumLogQ32: q.SumQ32(), TTFTSumSqLogQ32: q.SumSqQ32(),
			InputTokens: q.InputTokens(), OutputTokens: q.OutputTokens(),
		}))
	}
	restart(rec)
	cold := reentryCompile(t, s, ref)
	first := reentryReserve(t, s, cold, oldA)
	require.Equal(t, scheduler.AttemptLaneExplore, first.Lane)
	old := key(first)
	persist(row(old, m.Add(-10*time.Minute), 30, 30, 4)) // incident baseline, never current
	seed := func(k quality.Key, log int64) {
		q := row(k, m.Add(-2*time.Minute), 30, 30, log)
		if live {
			require.NoError(t, rec.EnqueueQualityMinute(q))
		} else {
			persist(q)
		}
	}
	if peer != 0 {
		seed(key(reentryReserve(t, s, cold, peer)), 4)
		seed(old, 8)
	} else {
		seed(old, 4)
	}
	restart(rec)
	warm := reentryCompile(t, s, ref)
	require.Equal(t, prior, reentryReserve(t, s, warm, oldA).Lane)
	if peer != 0 {
		require.Equal(t, []int64{peer}, warm.Primary)
		require.Equal(t, []int64{oldA}, warm.Degraded)
	} else {
		require.Equal(t, []int64{oldA}, warm.Primary)
	}
	require.Equal(t, 30, window.Load().Baseline[index(old)].Attempts)
	require.NoError(t, svc.DeleteAccount(ctx, oldA))
	newA, newB := add("subject")
	var lanes []scheduler.AttemptLane
	observe := func() scheduler.Attempt {
		t.Helper()
		r := reentryCompile(t, s, ref)
		a := reentryReserve(t, s, r, newA)
		require.False(t, r.Incident.Active)
		require.Equal(t, slices.Contains(r.Explore.IDs, newA), a.Lane == scheduler.AttemptLaneExplore)
		require.Equal(t, slices.Contains(r.Primary, newA), a.Lane == scheduler.AttemptLanePrimary)
		require.Equal(t, slices.Contains(r.Degraded, newA), a.Lane == scheduler.AttemptLaneDegraded)
		lanes = append(lanes, a.Lane)
		return a
	}
	fresh := observe() // same minute, old settled half is still cached
	next := key(fresh)
	t.Logf("old30 A=%d %s; new0 A=%d plan=reserved=%s sameA=%t sameB=%t", oldA, prior, newA, fresh.Lane, oldA == newA, oldB == newB)
	// Deliver a late bucket after the successor is already in the plan.
	persist(row(old, m.Add(-3*time.Minute), 1, 1, 4))
	if live {
		for _, rows := range rec.UnflushedMinutes(m) {
			for _, q := range rows {
				persist(q)
			}
		}
	}
	cached := reentryCompile(t, s, ref)
	require.Equal(t, fresh.Lane, reentryReserve(t, s, cached, newA).Lane)
	require.Equal(t, 30, window.Load().Current[index(old)].Counts.Attempts)
	restart(nil)
	disk := reentryCompile(t, s, ref)
	afterRestart := reentryReserve(t, s, disk, newA)
	w := window.Load()
	require.Equal(t, 31, w.Current[index(old)].Counts.Attempts)
	require.Equal(t, 30, w.Baseline[index(old)].Attempts)
	frontier := func() (oldAttributed, newSamples int64) {
		reader := service.New(service.Deps{Store: repos, Scheduler: s, Invalidate: service.NopInvalidator{}, EmailCodeStore: testEmailCodes})
		result, err := reader.QueryRoutingFrontier(ctx, service.RoutingFrontierQuery{RouteID: first.RouteClassID, From: m.Add(-5 * time.Minute), To: m})
		require.NoError(t, err)
		var oldSamples int64
		for _, c := range result.Candidates {
			if c.CandidateFingerprint == first.CandidateFingerprint {
				oldSamples += c.Attempts
				if c.Known || c.AccountID != 0 || c.OnFrontier {
					oldAttributed += c.Attempts
				}
			}
			if c.AccountID == newA {
				newSamples += c.Attempts
			}
		}
		require.Equal(t, int64(31), oldSamples)
		return
	}
	misattributed, inherited := frontier()
	t.Logf("disk=%s old attributed=%d inherited=%d baseline=%d", afterRestart.Lane, misattributed, inherited, w.Baseline[index(next)].Attempts)
	// Change only the successor's evidence, leaving both the peer and the
	// old identity's hot and baseline rows untouched.
	for _, counts := range [][2]int64{{29, 29}, {30, 29}, {30, 30}} {
		persist(row(next, m.Add(-time.Minute), counts[0], counts[1], 4))
		restart(nil)
		observe()
	}
	unknown.Store(true)
	observe()
	t.Logf("plan=first=retry %v", lanes)
	require.Equal(t, []scheduler.AttemptLane{scheduler.AttemptLaneExplore, scheduler.AttemptLaneExplore, scheduler.AttemptLaneExplore, scheduler.AttemptLanePrimary, scheduler.AttemptLaneExplore}, lanes)
	require.Equal(t, scheduler.AttemptLaneExplore, afterRestart.Lane)
	require.Zero(t, misattributed)
	require.Zero(t, inherited)
	require.NotContains(t, w.Current, index(next))
	require.NotContains(t, window.Load().Baseline, index(next))
	oldAttributed, learned := frontier()
	require.Zero(t, oldAttributed)
	require.Equal(t, int64(30), learned)
	require.NotEqual(t, oldA, newA)
	require.Equal(t, oldB, newB)
}
