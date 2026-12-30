// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func supportScheduler(t *testing.T) (*Scheduler, *countingLoader, *WindowedQuality, CandidateQualityKey) {
	t.Helper()
	tpl := tplWith(domain.FormatOpenAIChat, []string{"m"})
	a, b := accWithEnabled(1, tpl, true, 10000), accWithEnabled(2, tpl, true, 10000)
	m := newMemLoader(map[int64][]*domain.Account{10: {a}, 20: {b}, 30: {accWithEnabled(3, tpl, true, 10000)}})
	s, loader := newProbedSched(t, m, nil, map[string]domain.ResolvedPrices{"m": {InputPerM: new(int64(1000))}})
	w := &WindowedQuality{SettledBoundary: time.Date(2026, time.August, 1, 12, 0, 0, 0, time.UTC)}
	s.timeNow = func() time.Time { return w.SettledBoundary }
	s.sources.Quality = func(time.Time) WindowedQuality { return *w }
	return s, loader, w, qualityKeyFor(10, domain.FormatOpenAIChat, "m", a)
}

func TestCompileSupportScopeAndEquality(t *testing.T) {
	s, loader, w, key := supportScheduler(t)
	a, b := RouteRefFor(10, string(domain.FormatOpenAIChat), "m"), RouteRefFor(20, string(domain.FormatOpenAIChat), "m")
	before := s.View()
	loads, full := loader.loadsN(), s.fallbackCount.Load()
	other := key
	other.Fingerprint[0] ^= 1
	wrongRoute := key
	wrongRoute.RouteClassID[0] ^= 1
	good := anchorSample(30, 30, 100)
	w.Support = map[CandidateQualityKey]CandidateQualityInput{other: good, wrongRoute: good}
	s.compileOnce()
	require.Same(t, before, s.View(), "neither a different identity nor another route may supply evidence")

	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: good}
	s.compileOnce()
	promoted := s.View()
	require.Equal(t, []int64{1}, compiledAccountIDs(promoted.decision.routes[a].Primary))
	require.Same(t, before.decision.routes[b], promoted.decision.routes[b])
	require.True(t, promoted.decision.whole)
	s.backstopTick(context.Background())
	require.Equal(t, loads, loader.loadsN(), "support-only refresh must not force a backstop reload")

	skips := s.skipCount.Load()
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(31, 31, 500)}
	s.compileOnce()
	require.Same(t, promoted, s.View(), "same lane bytes must not publish")
	require.Equal(t, skips, s.skipCount.Load(), "changed support must be checked before acknowledging")
	s.compileOnce()
	require.Equal(t, skips+1, s.skipCount.Load(), "proven equality must acknowledge the new evidence")

	w.Support = nil
	s.compileOnce()
	require.Empty(t, s.View().decision.routes[a].Primary)
	require.Same(t, before.decision.routes[b], s.View().decision.routes[b])
	require.True(t, s.publishedViewWhole())
	require.Equal(t, full, s.fallbackCount.Load())
}

func TestCompileSupportUnindexedSkip(t *testing.T) {
	s, _, w, key := supportScheduler(t)
	key.RouteClassID[0] ^= 1 // the class no longer exists on this root
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(30, 30, 100)}
	s.enqueueCompileScope(nil, nil, scopeCauseFullStage)
	s.compileOnce()
	before := s.View()
	require.Len(t, s.lastSupport, 1)
	w.Support = nil
	s.compileOnce()
	require.Same(t, before, s.View())
	require.Equal(t, uint64(1), s.skipCount.Load())
	require.Nil(t, s.lastSupport, "do not retain or repeatedly diff a retired projection after proving no affected routes")
}

func TestCompileSupportSettledFailureAndExpiry(t *testing.T) {
	s, _, w, key := supportScheduler(t)
	ref := RouteRefFor(10, string(domain.FormatOpenAIChat), "m")
	pg := &fakeSettledSource{cur: []WindowSettledCurrent{supportRow(key, 8)}}
	s.sources.Quality = NewWindowedQualitySource(pg, nil)
	check := func(minute int, primary bool) {
		t.Helper()
		w.SettledBoundary = providerFixed.Add(time.Duration(minute) * time.Minute)
		s.compileOnce()
		require.Equal(t, primary, len(s.View().decision.routes[ref].Primary) == 1, "minute %d", minute)
	}
	for _, minute := range []int{0, 5, 10, 15} {
		check(minute, minute == 15) // 4 × 8 disjoint successes, never more than 8 current
	}
	pg.cur = nil
	check(16, true)
	pg.q1Err = context.DeadlineExceeded
	check(17, false)
	pg.q1Err = nil
	check(18, true)
	check(55, true)
	check(56, false) // oldest contributing grid expired; 24 samples remain
}

func TestCompileSupportIncidentAndMixedScope(t *testing.T) {
	s, m, _, base, _, minute := incidentLaneFixture(t)
	a, b := RouteRefFor(10, string(domain.FormatOpenAIChat), "m"), RouteRefFor(20, string(domain.FormatOpenAIChat), "m")
	s.compileOnce()
	active := s.View().decision.routes[a].Incident
	require.True(t, active.Active)
	w := WindowedQuality{Baseline: base, SettledBoundary: time.Unix(minute+60, 0)}
	s.timeNow = func() time.Time { return w.SettledBoundary }
	s.sources.Quality = func(time.Time) WindowedQuality { return w }
	s.enqueueCompileScope(nil, nil, scopeCauseFullStage)
	s.compileOnce() // healthy once, a second ordinary evaluation would clear the incident
	streak := IncidentState{Active: true, HealthyStreak: 1}
	require.Equal(t, streak, s.incidents.states[a])
	stamp, eval := s.incidents.keys[a], s.incidentEvalMs.Load()
	carry := s.View().decision
	key := qualityKeyFor(10, domain.FormatOpenAIChat, "m", m.byGroup[10][0])
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(30, 30, 100)}
	w.SettledBoundary = w.SettledBoundary.Add(time.Minute)
	s.compileOnce()
	require.Equal(t, []int64{1}, compiledAccountIDs(s.View().decision.routes[a].Primary))
	require.Equal(t, active, s.View().decision.routes[a].Incident)
	require.Equal(t, stamp, s.incidents.keys[a])
	require.Equal(t, streak, s.incidents.states[a])
	require.Equal(t, eval, s.incidentEvalMs.Load())
	require.True(t, s.publishedViewWhole())
	oracle, err := s.compiler.Compile(CompilerInputs{
		Static: s.View().static, Support: w.Support, Baseline: base, Prices: s.sources.Prices(),
		IncidentEval: func(ref RouteRef, vote incidentVote, _ int64) RouteIncident {
			require.Zero(t, vote.comparable, "support must never enter the current incident vote")
			return carry.routes[ref].Incident
		},
	})
	require.NoError(t, err)
	require.Equal(t, decisionViewBytes(oracle), decisionViewBytes(s.View().decision))

	// Recompute A for support only, B for its ordinary scope; never upgrade partial.
	w.Support = nil
	w.SettledBoundary = w.SettledBoundary.Add(time.Minute)
	s.enqueueCompileScope([]int64{20}, nil, scopeCauseGroup)
	s.compileOnce()
	require.Empty(t, s.View().decision.routes[a].Primary)
	require.Equal(t, active, s.View().decision.routes[a].Incident)
	require.Equal(t, stamp, s.incidents.keys[a])
	require.Equal(t, streak, s.incidents.states[a])
	require.Equal(t, w.SettledBoundary.Unix(), s.incidents.keys[b].minute)
	require.False(t, s.publishedViewWhole())
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(30, 30, 100)}
	s.compileOnce()
	require.False(t, s.publishedViewWhole())
	require.Equal(t, streak, s.incidents.states[a])

	// Overlapping ordinary work must still evaluate A normally.
	w.Support = nil
	s.enqueueCompileScope([]int64{10}, nil, scopeCauseGroup)
	s.compileOnce()
	require.False(t, s.View().decision.routes[a].Incident.Active)
	require.Equal(t, w.SettledBoundary.Unix(), s.incidents.keys[a].minute)
}

func TestCompileSupportFullAndPartial(t *testing.T) {
	s, loader, w, key := supportScheduler(t)
	a, b := RouteRefFor(10, string(domain.FormatOpenAIChat), "m"), RouteRefFor(20, string(domain.FormatOpenAIChat), "m")
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(30, 30, 100)}
	s.compileOnce()
	scoped := decisionViewBytes(s.View().decision)
	s.enqueueCompileScope(nil, nil, scopeCauseFullStage)
	s.compileOnce()
	require.Equal(t, scoped, decisionViewBytes(s.View().decision))
	require.Equal(t, []int64{1}, compiledAccountIDs(s.View().decision.routes[a].Primary))
	s.PublishDecisionForTest(b, nil)
	w.Support = nil
	s.compileOnce()
	require.NotContains(t, s.View().decision.routes, b)
	require.False(t, s.publishedViewWhole())
	loads := loader.loadsN()
	s.backstopTick(context.Background())
	require.Equal(t, loads+1, loader.loadsN())
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(30, 30, 100)}
	s.drainCompileScopes() // unscoped staged root must still take full fallback
	s.compileOnce()
	require.Equal(t, fallbackUnscoped, s.lastFallback.Load().cause)
	require.True(t, s.publishedViewWhole())
	require.Equal(t, scoped, decisionViewBytes(s.View().decision))
}

func supersedeSupportFire(t *testing.T, s *Scheduler) {
	t.Helper()
	before := s.View()
	s.InvalidateGroup(20)
	pending := s.publisher.pending
	require.NotNil(t, pending)
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	pull := s.sources.Quality
	s.sources.Quality = func(now time.Time) WindowedQuality {
		close(entered)
		<-release
		return pull(now)
	}
	go func() { s.compileOnce(); close(done) }()
	<-entered // neither staged group names 10, so requeue alone cannot cover the support diff
	s.InvalidateGroup(30)
	close(release)
	<-done
	s.sources.Quality = pull
	require.NotSame(t, pending, s.publisher.pending)
	require.Same(t, before, s.View())
	require.Len(t, s.scopeCh, 2)
	require.False(t, s.scopeOverflow.Load())
}

func TestCompileSupportCurrentFailureRetry(t *testing.T) {
	for _, cause := range []string{"supersede", "error", "staged error"} {
		t.Run(cause, func(t *testing.T) {
			s, loader, w, key := supportScheduler(t)
			a := RouteRefFor(10, string(domain.FormatOpenAIChat), "m")
			w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(30, 30, 100)}
			s.compileOnce()
			before, full := s.View(), s.fallbackCount.Load()
			require.Equal(t, []int64{1}, compiledAccountIDs(before.decision.routes[a].Primary))
			// Support did not change. Only the current failure can revoke promotion.
			w.Current = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(2, 1, 100)}
			if cause == "supersede" {
				supersedeSupportFire(t, s)
			} else {
				if cause == "staged error" {
					m := loader.inner.(*memLoader)
					m.byGroup[20] = append(m.byGroup[20], accWithEnabled(4, m.byGroup[20][0].Template, true, 10000))
					s.InvalidateGroup(20)
					require.Len(t, s.compileCh, 1)
					<-s.compileCh // consume the staging wake, as the compile loop would
				}
				s.compiler = &failCompiler{err: context.DeadlineExceeded}
				s.compileOnce()
				require.Empty(t, s.compileCh, "keep drained scopes without an immediate failure loop")
				s.compiler = NewRoutingCompiler()
			}
			require.Same(t, before, s.View())
			s.compileOnce()
			require.Equal(t, []int64{1}, compiledAccountIDs(s.View().decision.routes[a].Explore.Ordered))
			if cause == "staged error" {
				b := RouteRefFor(20, string(domain.FormatOpenAIChat), "m")
				require.Equal(t, []int64{2, 4}, compiledAccountIDs(s.View().decision.routes[b].Explore.Ordered))
			}
			require.Equal(t, full, s.fallbackCount.Load(), "retry must remain scoped")
			delete(w.Current, key) // the source may reuse its map between fires
			s.compileOnce()
			require.Equal(t, []int64{1}, compiledAccountIDs(s.View().decision.routes[a].Primary))
		})
	}
}

func TestCompileSupportSupersede(t *testing.T) {
	s, _, w, key := supportScheduler(t)
	a := RouteRefFor(10, string(domain.FormatOpenAIChat), "m")
	full := s.fallbackCount.Load()
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(30, 30, 100)}
	supersedeSupportFire(t, s)
	s.compileOnce()
	require.Equal(t, full, s.fallbackCount.Load(), "full fallback would mask a lost support diff")
	require.Equal(t, []int64{1}, compiledAccountIDs(s.View().decision.routes[a].Primary))
	require.False(t, s.publishedViewWhole())
}

func TestCompileSupportEqualityStillRequiresBase(t *testing.T) {
	s, _, w, key := supportScheduler(t)
	a := RouteRefFor(10, string(domain.FormatOpenAIChat), "m")
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(30, 30, 100)}
	s.compileOnce()
	// The changed evidence reproduces the old body, but an intervening publish
	// removes it. Equality against a superseded carry is not an acknowledgement.
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(31, 31, 100)}
	pull := s.sources.Quality
	s.sources.Quality = func(now time.Time) WindowedQuality {
		s.PublishDecisionForTest(a, nil)
		return pull(now)
	}
	s.compileOnce()
	s.sources.Quality = pull
	require.NotContains(t, s.View().decision.routes, a)
	s.compileOnce()
	require.Contains(t, s.View().decision.routes, a)
	require.Equal(t, []int64{1}, compiledAccountIDs(s.View().decision.routes[a].Primary))
	require.False(t, s.publishedViewWhole(), "a repaired hole is not proof of a whole view")
}

// Isolate support scope resolution from provider I/O and route construction:
// 5k candidate keys mapping to a single affected route, then a cached fire.
func BenchmarkCompileSupport5000(b *testing.B) {
	rows := supportRows(5000, 30)
	support := make(map[CandidateQualityKey]CandidateQualityInput, len(rows))
	for _, row := range rows {
		support[row.Key] = CandidateQualityInput{Counts: row.counts(), InputTokens: row.InputTokens}
	}
	ref := RouteRefFor(10, string(domain.FormatOpenAIChat), "m")
	rc := domain.RouteClassIDHex(rows[0].Key.RouteClassID)
	root := &StaticView{routeIndex: &compileRouteIndex{rcRoutes: map[string]RouteRef{rc: ref}}}
	for _, tc := range []struct {
		name string
		want compileFireMode
	}{{"Changed", fireScoped}, {"Cached", fireSkip}} {
		b.Run(tc.name, func(b *testing.B) {
			s := &Scheduler{compiler: NewRoutingCompiler(), lastCompiledStatic: root}
			if tc.want == fireSkip {
				s.lastSupport = support
			}
			b.ReportAllocs()
			for b.Loop() {
				fire := compileFire{input: CompilerInputs{Static: root, Support: support}, carry: &DecisionView{}}
				if mode, _ := s.resolveCompileScope(&fire); mode != tc.want {
					b.Fatalf("scope %d, want %d", mode, tc.want)
				}
			}
		})
	}
}

func TestCompileSupportFailedPublishRetries(t *testing.T) {
	for _, cause := range []string{"compile error", "lost base"} {
		t.Run(cause, func(t *testing.T) {
			s, _, w, key := supportScheduler(t)
			ref := RouteRefFor(10, string(domain.FormatOpenAIChat), "m")
			w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(30, 30, 100)}
			if cause == "compile error" {
				s.compiler = &failCompiler{err: context.DeadlineExceeded}
			} else {
				s.compiler = &rpmAdvanceGenCompiler{inner: NewRoutingCompiler(), sched: s}
			}
			s.compileOnce()
			require.Empty(t, s.View().decision.routes[ref].Primary)
			s.compiler = NewRoutingCompiler()
			s.compileOnce()
			require.Equal(t, []int64{1}, compiledAccountIDs(s.View().decision.routes[ref].Primary))
		})
	}
}
