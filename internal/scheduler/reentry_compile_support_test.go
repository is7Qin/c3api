// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// Stop after the native compiler has evaluated the recovering route, not
// before the provider pull: a superseded fire must discard even a real vote.
type postVoteCompiler struct {
	routeCompiler
	scopedRouteCompiler
	voted  chan struct{}
	resume chan error
}

func (c postVoteCompiler) Compile(in CompilerInputs) (*DecisionView, error) {
	dv, err := c.routeCompiler.Compile(in)
	if err == nil {
		close(c.voted)
		err = <-c.resume
	}
	return dv, err
}

func (c postVoteCompiler) compileSingleRoute(in CompilerInputs, gid int64, rk routeKey, op domain.OperationTag) (*RouteDecision, error) {
	d, err := c.scopedRouteCompiler.compileSingleRoute(in, gid, rk, op)
	if err == nil && gid == 10 && rk.model == "m" && d != nil && d.Incident.Active {
		close(c.voted)
		err = <-c.resume
	}
	return d, err
}

func TestReentryCompileSupport(t *testing.T) {
	ref := RouteRefFor(10, string(domain.FormatOpenAIChat), "m")
	other := RouteRefFor(20, string(domain.FormatOpenAIChat), "m")
	for _, cause := range []string{"full superseded", "scope superseded", "scope error", "lost base", "equal"} {
		t.Run(cause, func(t *testing.T) {
			s, m, current, _, _, minute := incidentLaneFixture(t)
			s.compileOnce()
			before := s.View()
			require.True(t, before.decision.routes[ref].Incident.Active)
			require.False(t, before.decision.whole)
			stamp, eval, ok := s.incidents.keys[ref], s.incidentEvalMs.Load(), s.compileOKMs.Load()
			// Removing the baseline changes the vote but not the lane bytes.
			w := WindowedQuality{Current: current, SettledBoundary: time.Unix(minute+60, 0)}
			s.sources.Quality = func(time.Time) WindowedQuality { return w }
			s.timeNow = func() time.Time { return w.SettledBoundary }
			full := s.fallbackCount.Load()
			if cause != "equal" {
				if cause == "full superseded" {
					m.set(20, nil)
					require.NoError(t, s.reload(t.Context()))
				} else {
					s.enqueueCompileScope([]int64{10}, nil, scopeCauseGroup)
				}
				compiler := NewRoutingCompiler()
				c := postVoteCompiler{compiler, compiler, make(chan struct{}), make(chan error, 1)}
				s.compiler = c
				done := make(chan struct{})
				go func() { defer close(done); s.compileOnce() }()
				select {
				case <-c.voted:
				case <-done:
					t.Fatal("compile returned before evaluating the recovering route")
				case <-time.After(5 * time.Second):
					close(c.resume)
					t.Fatal("vote watchdog")
				}
				var err error
				switch cause {
				case "scope error":
					err = context.DeadlineExceeded
				case "lost base":
					s.PublishDecisionForTest(other, nil)
					before = s.View()
				default:
					s.InvalidateGroup(20)
				}
				c.resume <- err
				<-done
				s.compiler = compiler
				require.Same(t, before, s.View())
				require.NotEmpty(t, s.scopeCh)
				require.NotEmpty(t, s.lastBaseline)
				require.Equal(t, IncidentState{Active: true}, s.incidents.states[ref])
				require.Equal(t, stamp, s.incidents.keys[ref])
				require.Contains(t, s.incidents.states, other, "discarded full result must not prune")
				require.Equal(t, eval, s.incidentEvalMs.Load())
				require.Equal(t, ok, s.compileOKMs.Load())
				w.SettledBoundary = w.SettledBoundary.Add(time.Minute)
			}
			s.compileOnce()
			if cause == "equal" {
				require.Same(t, before, s.View())
			}
			if cause == "full superseded" {
				require.True(t, s.publishedViewWhole())
				require.NotContains(t, s.incidents.states, other)
			} else {
				require.Equal(t, full, s.fallbackCount.Load(), "ordinary retry stays scoped")
			}
			require.Empty(t, s.lastBaseline)
			require.True(t, s.View().decision.routes[ref].Incident.Active)
			require.Equal(t, IncidentState{Active: true, HealthyStreak: 1}, s.incidents.states[ref])
			ok, eval = s.compileOKMs.Load(), s.incidentEvalMs.Load()
			w.SettledBoundary = w.SettledBoundary.Add(time.Minute)
			s.compileOnce() // a true skip does not count as healthy
			require.Equal(t, ok, s.compileOKMs.Load())
			require.Equal(t, eval, s.incidentEvalMs.Load())
			require.Equal(t, 1, s.incidents.states[ref].HealthyStreak)
			s.enqueueCompileScope([]int64{10}, nil, scopeCauseGroup)
			s.compileOnce()
			require.False(t, s.View().decision.routes[ref].Incident.Active)
		})
	}
}

func TestReentryCompileSupportTransfer(t *testing.T) {
	const format = domain.FormatOpenAIResponses
	old := reentryAccount(41, 1)
	fresh := reentryAccount(42, 1)
	fresh.Template, fresh.TemplateID = old.Template, old.TemplateID
	s := newTestScheduler(t, []*domain.Account{old})
	key := qualityKeyFor(10, format, "m", old)
	own := qualityKeyFor(10, format, "m", fresh)
	good := anchorSample(30, 30, 100)
	w := WindowedQuality{Support: map[CandidateQualityKey]CandidateQualityInput{key: good}, SettledBoundary: providerFixed}
	wireSources(s, nil, map[string]domain.ResolvedPrices{"m": {InputPerM: new(int64(1000))}})
	s.sources.Quality = func(time.Time) WindowedQuality { return w }
	s.timeNow = func() time.Time { return w.SettledBoundary }
	reserve := func(id int64, lane AttemptLane, reason FirstRouteReason) Attempt {
		t.Helper()
		plan := reentryPlan(t, s, 10)
		sel, a, err := s.ReserveFirst(plan, &FirstReservation{})
		require.NoError(t, err)
		defer sel.Handle.Release()
		require.Equal(t, id, sel.AccountID)
		require.Equal(t, lane, a.Lane)
		require.Equal(t, reason, plan.FirstRouteReason())
		require.EqualValues(t, 1, a.Ordinal)
		return a
	}
	s.compileOnce()
	first := reserve(41, AttemptLanePrimary, FirstRoutePrimaryRank)
	publishReentry(t, s, fresh)
	next := reserve(42, AttemptLaneExplore, FirstRouteExploreCold)
	pin := AdmissionPin{AccountID: 41, Fingerprint: first.CandidateFingerprint, IdentityRevision: first.IdentityRevision}
	_, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &FirstReservation{Pin: &pin})
	require.ErrorIs(t, err, ErrAttemptsExhausted)
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: good, own: good}
	s.compileOnce()
	reserve(42, AttemptLanePrimary, FirstRoutePrimaryRank)
	pin = AdmissionPin{AccountID: 42, Fingerprint: next.CandidateFingerprint, IdentityRevision: next.IdentityRevision}
	plan := reentryPlan(t, s, 10)
	sel, _, err := s.ReserveFirst(plan, &FirstReservation{Pin: &pin})
	require.NoError(t, err)
	defer sel.Handle.Release()
	require.Equal(t, FirstRoutePinned, plan.FirstRouteReason())
	require.EqualValues(t, 42, sel.AccountID)
}

func TestReentryCompileSupportPendingFull(t *testing.T) {
	s, ldr, probe := coverageFixture(t)
	transferGroup10(ldr, probe)
	require.NoError(t, s.reload(t.Context()))
	s.drainCompileScopes() // the full marker was already consumed
	s.InvalidateGroup(20)
	key := qualityKeyFor(20, domain.FormatOpenAIChat, "m", ldr.byGroup[20][0])
	w := WindowedQuality{Support: map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(30, 30, 100)}}
	s.sources.Quality = func(time.Time) WindowedQuality { return w }
	s.compileOnce()
	require.True(t, s.publishedViewWhole())
	requireGroup10(t, s, 3)
	require.Equal(t, w.Support, s.lastSupport)
}

func TestReentryCompileSupportAcknowledgement(t *testing.T) {
	s, _, w, key := supportScheduler(t)
	retired := key
	retired.RouteClassID[0] ^= 1
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(30, 30, 100)}
	s.compileOnce()
	before := s.View()
	ok, eval := s.compileOKMs.Load(), s.incidentEvalMs.Load()
	w.SettledBoundary = w.SettledBoundary.Add(time.Minute)
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(31, 31, 100), retired: anchorSample(30, 30, 100)}
	s.compileOnce()
	require.Same(t, before, s.View())
	require.Equal(t, w.Support, s.lastSupport)
	require.NotEqual(t, ok, s.compileOKMs.Load())
	require.Equal(t, eval, s.incidentEvalMs.Load())
	ok = s.compileOKMs.Load()
	w.SettledBoundary = w.SettledBoundary.Add(time.Minute)
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: w.Support[key]}
	s.compileOnce()
	require.Same(t, before, s.View())
	require.Equal(t, w.Support, s.lastSupport)
	require.Equal(t, ok, s.compileOKMs.Load())
	require.Equal(t, eval, s.incidentEvalMs.Load())
}
