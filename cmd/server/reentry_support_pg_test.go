// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"encoding/hex"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/service"
)

// Cancel one real settled read, then let the next call through to PG. A
// same-minute retry would incorrectly make the retained grids available again.
type supportReads struct {
	*repository.PartitionRepo
	calls int
	fail  bool
}

func (p *supportReads) QueryCurrentWindowStats(ctx context.Context, m time.Time) ([]repository.WindowCurrentStat, error) {
	p.calls++
	if p.fail {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		cancel()
		p.fail = false
	}
	return p.PartitionRepo.QueryCurrentWindowStats(ctx, m)
}

func TestReentrySupportPG(t *testing.T) {
	ctx := t.Context()
	repos, pool := newOpsPGRepos(t)
	svc := service.New(service.Deps{Store: repos, Invalidate: service.NopInvalidator{}, EmailCodeStore: testEmailCodes})
	group, err := repos.CreateGroup(ctx, &domain.Group{Name: "support", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000})
	require.NoError(t, err)
	tpl, err := repos.CreateTemplate(ctx, &domain.Template{Name: "support", CredentialType: credential.TypeCodexOAuth,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"m"}, ModelMapping: domain.ModelMapping{}})
	require.NoError(t, err)
	add := func() (int64, int64) {
		return reentryImport(t, svc, pool, tpl.ID, group.ID, "subject", domain.CodexImportConfig{})
	}
	oldA, oldB := add()
	m := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	require.NoError(t, repos.Partitions.EnsureRoutingPartitions(ctx, m))
	at := func(minute int) time.Time { return m.Add(time.Duration(minute) * time.Minute) }
	decode := func(s string) [32]byte {
		b, err := hex.DecodeString(s)
		require.NoError(t, err)
		require.Len(t, b, 32)
		return [32]byte(b)
	}
	index := func(a scheduler.Attempt) scheduler.CandidateQualityKey {
		return scheduler.CandidateQualityKey{RouteClassID: decode(a.RouteClassID), Fingerprint: decode(a.CandidateFingerprint)}
	}
	persist := func(a scheduler.Attempt, minute int, n, ok, ttft int64) {
		t.Helper()
		k := index(a)
		require.NoError(t, repos.Partitions.UpsertQualityRow(ctx, repository.RoutingQualityRow{
			IdentityVersion: int16(domain.RoutingIdentityVersion), RouteClassID: k.RouteClassID, CandidateFingerprint: k.Fingerprint,
			QualityClassID: decode(a.QualityClassID), InstanceSrc: "support", BucketMinute: at(minute), AbsoluteSequence: 1,
			Attempts: n, Successes: ok, Count5xx: n - ok, TTFTN: ttft, TTFTSumLogQ32: ttft * 4 << 32, TTFTSumSqLogQ32: ttft * 16 << 32,
			InputTokens: n * 10, OutputTokens: n * 5,
		}))
	}

	// Advance the real cache on one goroutine, handing immutable snapshots to
	// the compiler so a background fire cannot advance our clock or consume a fault.
	pg := &supportReads{PartitionRepo: repos.Partitions}
	read := NewWindowedQualityProvider(nil, pg)
	var input atomic.Pointer[scheduler.WindowedQuality]
	input.Store(&scheduler.WindowedQuality{})
	var unknown atomic.Bool
	s := scheduler.New(scheduler.Config{SyncInterval: time.Hour}, repos.Groups, rule.New(rule.Config{}, repos.Rules, nil, nil, nil), nil, nil, nil, nil)
	loop, stop := context.WithCancel(ctx)
	t.Cleanup(func() {
		stop()
		closeCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		require.NoError(t, s.Close(closeCtx))
	})
	require.NoError(t, s.Start(loop, &scheduler.CompilerSources{
		Quality: func(time.Time) scheduler.WindowedQuality { return *input.Load() },
		Prices: func() map[string]domain.ResolvedPrices {
			if unknown.Load() {
				return nil
			}
			return map[string]domain.ResolvedPrices{"m": {InputPerM: new(int64(1000)), OutputPerM: new(int64(1000))}}
		},
	}))
	ref := scheduler.RouteRefFor(group.ID, string(domain.FormatOpenAIResponses), "m")
	observe := func(w scheduler.WindowedQuality, id int64, want scheduler.AttemptLane) scheduler.Attempt {
		t.Helper()
		input.Store(&w)
		r := reentryCompile(t, s, ref)
		a := reentryReserve(t, s, r, id)
		k := index(a)
		t.Logf("M=%s current=%d support=%d/%d lane=%s", w.SettledBoundary.Format("15:04"), w.Current[k].Counts.Attempts,
			w.Support[k].Counts.Attempts, w.Support[k].Counts.TTFTCount, a.Lane)
		require.Equal(t, want, a.Lane)
		if want == scheduler.AttemptLaneExplore {
			require.Equal(t, []int64{id}, r.Explore.IDs)
		} else {
			require.Equal(t, []int64{id}, r.Primary)
		}
		return a
	}
	old := observe(read(at(-5)), oldA, scheduler.AttemptLaneExplore)
	persist(old, -1, 30, 30, 30)
	observe(read(at(0)), oldA, scheduler.AttemptLanePrimary)
	w := read(at(5))
	require.Empty(t, w.Current)
	require.Equal(t, 30, w.Support[index(old)].Counts.TTFTCount)
	observe(w, oldA, scheduler.AttemptLanePrimary)
	require.NoError(t, svc.DeleteAccount(ctx, oldA))
	newA, newB := add()
	first := observe(read(at(5)), newA, scheduler.AttemptLaneExplore)
	require.NotContains(t, w.Support, index(first))
	require.NotEqual(t, oldA, newA)
	require.Equal(t, oldB, newB)

	// A late old grid and a thin successor grid arrive together. The latter
	// must reach both thresholds on its own, never by adding Current twice.
	persist(old, 9, 31, 31, 31)
	persist(first, 9, 29, 29, 29)
	w = read(at(10))
	require.Equal(t, 31, w.Support[index(old)].Counts.Attempts)
	require.Equal(t, 29, w.Current[index(first)].Counts.TTFTCount)
	require.NotContains(t, w.Support, index(first))
	observe(w, newA, scheduler.AttemptLaneExplore)
	persist(first, 14, 1, 1, 0)
	w = read(at(15))
	require.NotContains(t, w.Support, index(first))
	observe(w, newA, scheduler.AttemptLaneExplore)
	persist(first, 19, 1, 1, 1)
	w = read(at(20))
	require.Equal(t, 1, w.Current[index(first)].Counts.Attempts)
	require.Equal(t, 31, w.Support[index(first)].Counts.Attempts)
	require.Equal(t, 30, w.Support[index(first)].Counts.TTFTCount)
	observe(w, newA, scheduler.AttemptLanePrimary)
	unknown.Store(true)
	observe(w, newA, scheduler.AttemptLaneExplore)
	unknown.Store(false)
	persist(first, 21, 1, 0, 0)
	w = read(at(22))
	require.Equal(t, 2, w.Current[index(first)].Counts.Attempts)
	require.Equal(t, 1, w.Current[index(first)].Counts.Successes)
	require.Equal(t, 30, w.Support[index(first)].Counts.TTFTCount)
	observe(w, newA, scheduler.AttemptLaneExplore)
	observe(read(at(27)), newA, scheduler.AttemptLanePrimary)
	cold := NewWindowedQualityProvider(nil, repos.Partitions)(at(27))
	require.Empty(t, cold.Support)
	observe(cold, newA, scheduler.AttemptLaneExplore)

	pg.fail = true
	before := pg.calls
	for range 2 {
		w = read(at(28))
		require.Nil(t, w.Support)
		observe(w, newA, scheduler.AttemptLaneExplore)
	}
	require.Equal(t, before+1, pg.calls)
	observe(read(at(29)), newA, scheduler.AttemptLanePrimary)
	observe(read(at(65)), newA, scheduler.AttemptLanePrimary)
	w = read(at(66)) // first contributing grid started at 12:05 UTC
	require.Empty(t, w.Support)
	observe(w, newA, scheduler.AttemptLaneExplore)
}
