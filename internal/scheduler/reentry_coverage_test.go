// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func coverageFixture(t *testing.T) (*Scheduler, *t1Loader, *fakeStalenessSource) {
	t.Helper()
	tp := tpl(1, domain.FormatOpenAIChat, []string{"m"})
	ldr := newT1Loader(map[int64][]*domain.Account{10: {acc(1, tp, 4)}, 20: {acc(2, tp, 4)}})
	probe := &fakeStalenessSource{snap: domain.CompileStaleness{
		Accounts: 2, Groups: 2, Templates: 1, MaxLifecycleRevision: 1, Memberships: 2,
	}}
	cfg := testCfg()
	cfg.StalenessProbe = probe
	s := newSchedWithCfg(t, cfg, ldr)
	return s, ldr, probe
}

func transferGroup10(ldr *t1Loader, probe *fakeStalenessSource) {
	ldr.byGroup[10] = []*domain.Account{acc(3, ldr.byGroup[10][0].Template, 4)}
	probe.snap.AccountSetRevision++
}

func requireGroup10(t *testing.T, s *Scheduler, id int64) {
	t.Helper()
	selected, err := s.Select(10, domain.FormatOpenAIChat, "m")
	require.NoError(t, err)
	defer selected.Handle.Release()
	require.Equal(t, id, selected.AccountID)
}

// Commit on either side of the loader's snapshot, never during the probe.
type coverageLoader struct {
	*t1Loader
	commit func()
	before bool
}

func (l *coverageLoader) LoadGroupsAccounts(ctx context.Context) (map[int64][]*domain.Account, error) {
	if l.before {
		l.commit()
	}
	groups, err := l.t1Loader.LoadGroupsAccounts(ctx)
	if !l.before {
		l.commit()
	}
	return groups, err
}

func TestReentryCoverageSampling(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("commitBeforeSnapshot=%t", before), func(t *testing.T) {
			s, ldr, probe := coverageFixture(t)
			s.loader = &coverageLoader{ldr, func() { transferGroup10(ldr, probe) }, before}
			require.NoError(t, s.reload(t.Context()))
			s.loader = ldr
			s.compileOnce()
			if before {
				requireGroup10(t, s, 3)
			} else {
				requireGroup10(t, s, 1)
			}
			ldr.reset()
			s.backstopTick(t.Context())
			require.Equal(t, 1, ldr.fullCount(), "only the pre-scan sample can be certified")
			s.compileOnce()
			requireGroup10(t, s, 3)
		})
	}
	t.Run("commit after group sample", func(t *testing.T) {
		s, ldr, probe := coverageFixture(t)
		require.NoError(t, s.reload(t.Context()))
		ldr.reset()
		read := s.stalenessProbe
		s.stalenessProbe = func(ctx context.Context) (compileProbeCounts, error) {
			c, err := read(ctx)
			transferGroup10(ldr, probe)
			return c, err
		}
		s.InvalidateGroup(20)
		s.stalenessProbe = read
		require.Equal(t, []int64{20}, ldr.groupCallsCopy())
		s.compileOnce()
		require.True(t, s.publishedViewWhole())
		requireGroup10(t, s, 1)
		s.backstopTick(t.Context())
		s.compileOnce()
		requireGroup10(t, s, 3)
		require.Equal(t, 1, ldr.fullCount())
	})
	t.Run("failed sample is not zero", func(t *testing.T) {
		s, ldr, probe := coverageFixture(t)
		ldr.reset()
		probe.err = context.DeadlineExceeded
		s.backstopTick(t.Context())
		s.compileOnce()
		require.Equal(t, 1, ldr.fullCount(), "read failure must still load the full snapshot")
		require.False(t, s.View().static.coverage.valid)
		probe.err = nil
		s.backstopTick(t.Context())
		require.Equal(t, 2, ldr.fullCount(), "the first healthy zero must be covered again")
		s.compileOnce()
		s.backstopTick(t.Context())
		require.Equal(t, 2, ldr.fullCount(), "zero is a valid watermark")
	})
	t.Run("unwired", func(t *testing.T) {
		s, ldr, probe := coverageFixture(t)
		read := s.stalenessProbe
		s.stalenessProbe = nil
		ldr.reset()
		transferGroup10(ldr, probe)
		for range 2 {
			s.backstopTick(t.Context())
			s.compileOnce()
		}
		require.Equal(t, 2, ldr.fullCount())
		requireGroup10(t, s, 3)
		require.False(t, s.View().static.coverage.valid)
		s.stalenessProbe = read
		s.backstopTick(t.Context())
		require.Equal(t, 3, ldr.fullCount(), "whole without a sample does not certify coverage")
	})
}

func TestReentryCoverageHandoff(t *testing.T) {
	t.Run("no target keeps scope", func(t *testing.T) {
		s := New(testCfg(), newMemLoader(nil), newTestRuleEngine(t), nil, nil, nil, nil)
		s.enqueueCompileScope([]int64{10}, nil, scopeCauseGroup)
		s.compileOnce()
		require.Len(t, s.scopeCh, 1)
	})
	t.Run("pending survives drained marker", func(t *testing.T) {
		s, ldr, probe := coverageFixture(t)
		transferGroup10(ldr, probe)
		require.NoError(t, s.reload(t.Context()))
		s.drainCompileScopes() // marker owned by an earlier fire, no longer in the queue
		s.InvalidateGroup(20)
		s.compileOnce()
		require.True(t, s.publishedViewWhole())
		requireGroup10(t, s, 3)
	})
	t.Run("replace after drain", func(t *testing.T) {
		s, ldr, probe := coverageFixture(t)
		old := s.View()
		s.InvalidateGroup(20)
		// The first clock read is after draining. A later full stage must
		// never pair group 20's scope with a new group 10 static leaf.
		clock := s.timeNow
		s.timeNow = func() time.Time {
			s.timeNow = clock
			transferGroup10(ldr, probe)
			require.NoError(t, s.reload(t.Context()))
			return time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
		}
		s.compileOnce()
		require.Same(t, old, s.View(), "a superseded fire must not publish")
		require.Len(t, s.compileCh, 1)
		s.compileOnce()
		require.True(t, s.publishedViewWhole())
		requireGroup10(t, s, 3)
	})
	t.Run("full compile retry", func(t *testing.T) {
		s, ldr, probe := coverageFixture(t)
		old := s.View()
		transferGroup10(ldr, probe)
		require.NoError(t, s.reload(t.Context()))
		ldr.reset()
		require.Len(t, s.compileCh, 1)
		<-s.compileCh
		s.compiler = &failCompiler{err: context.DeadlineExceeded}
		s.compileOnce()
		require.Same(t, old, s.View())
		require.Empty(t, s.compileCh, "failure must not spin")
		s.backstopTick(t.Context())
		require.Len(t, s.compileCh, 1)
		require.Zero(t, ldr.fullCount(), "retry the pending full scan")
		s.InvalidateGroup(20)
		s.compiler = NewRoutingCompiler()
		s.compileOnce()
		require.True(t, s.publishedViewWhole())
		requireGroup10(t, s, 3)
	})
	t.Run("failed group compile", func(t *testing.T) {
		s, ldr, _ := coverageFixture(t)
		old := s.View()
		ldr.byGroup[10] = []*domain.Account{acc(4, ldr.byGroup[10][0].Template, 4)}
		s.InvalidateGroup(10)
		require.Len(t, s.compileCh, 1)
		<-s.compileCh
		s.compiler = &failCompiler{err: context.DeadlineExceeded}
		s.compileOnce()
		require.Same(t, old, s.View())
		require.Empty(t, s.compileCh)
		s.backstopTick(t.Context())
		require.Len(t, s.compileCh, 1, "matching published revision cannot hide a failed group fire")
		s.InvalidateGroup(20)
		s.compiler = NewRoutingCompiler()
		s.compileOnce()
		requireGroup10(t, s, 4)
	})
	t.Run("newer read failure stays sticky", func(t *testing.T) {
		s, ldr, probe := coverageFixture(t)
		transferGroup10(ldr, probe)
		require.NoError(t, s.reload(t.Context()))
		ldr.reset()
		s.sources.Prices = func() map[string]domain.ResolvedPrices {
			ldr.failGroup[20] = true
			s.InvalidateGroup(20)
			return nil
		}
		s.compileOnce()
		require.True(t, s.reloadRequired)
		wireSources(s, nil, nil)
		ldr.failFull = true
		s.backstopTick(t.Context())
		require.True(t, s.reloadRequired)
		ldr.failFull = false
		s.backstopTick(t.Context())
		require.False(t, s.reloadRequired)
		require.Equal(t, 2, ldr.fullCount())
		s.compileOnce()
		requireGroup10(t, s, 3)
	})
}

func TestReentryCoverageInputs(t *testing.T) {
	for _, mode := range []string{"error", "superseded", "base changed"} {
		t.Run(mode, func(t *testing.T) {
			s, ldr, _ := coverageFixture(t)
			key := qualityKeyFor(10, domain.FormatOpenAIChat, "m", ldr.byGroup[10][0])
			q := map[CandidateQualityKey]CandidateQualityInput{key: qualityInput(60, 59, 1, 1)}
			baseline := map[CandidateQualityKey]Counts{key: {Attempts: 2, Successes: 1}}
			prices := map[string]domain.ResolvedPrices{"m": {InputPerM: new(int64(1000))}}
			s.sources.Quality = func(time.Time) WindowedQuality { return WindowedQuality{Current: q, Baseline: baseline} }
			s.sources.Prices = func() map[string]domain.ResolvedPrices { return prices }
			switch mode {
			case "error":
				s.compiler = &failCompiler{err: context.DeadlineExceeded}
			case "superseded":
				s.compiler = &rpmSupersedeCompiler{inner: NewRoutingCompiler(), sched: s}
			case "base changed":
				s.compiler = &rpmAdvanceGenCompiler{inner: NewRoutingCompiler(), sched: s}
			}
			s.compileOnce()
			require.Empty(t, s.lastQuality, "unpublished inputs are not a successful baseline")
			require.Empty(t, s.lastPrices)
			require.Empty(t, s.lastBaseline)
			if mode == "error" {
				require.Empty(t, s.compileCh)
				s.backstopTick(t.Context())
			}
			require.Len(t, s.compileCh, 1)
			s.compiler = NewRoutingCompiler()
			s.compileOnce()
			require.Equal(t, q, s.lastQuality)
			require.Equal(t, prices, s.lastPrices)
			require.Equal(t, baseline, s.lastBaseline)
			oracle, err := s.compiler.Compile(CompilerInputs{Static: s.View().static, Quality: q, Baseline: baseline, Prices: prices})
			require.NoError(t, err)
			require.Equal(t, decisionViewBytes(oracle), decisionViewBytes(s.View().decision))
		})
	}
}

func TestReentryCoverageInstallGate(t *testing.T) {
	for _, mode := range []string{"before drain", "before store", "failed install"} {
		t.Run(mode, func(t *testing.T) {
			_, ldr, probe := coverageFixture(t)
			ldr.byGroup[20] = []*domain.Account{bpsAcc(2, 4)}
			cfg := testCfg()
			cfg.Egress, cfg.ClientResources, cfg.StalenessProbe = newFakeEgressPool(), newRecordingResources(), probe
			s := newSchedWithCfg(t, cfg, ldr)
			old := s.View()
			transferGroup10(ldr, probe)
			pending := stagePublication(t, s)
			wantScopes := 1
			if mode == "before store" {
				pending.run()
				wantScopes++ // the in-flight full scope and its uninstalled successor
				s.sources.Prices = func() map[string]domain.ResolvedPrices {
					pending = stagePublication(t, s)
					require.Len(t, s.compileCh, 1)
					<-s.compileCh
					return nil
				}
			}
			require.Len(t, s.compileCh, 1)
			<-s.compileCh
			fires := s.fallbackCount.Load()
			s.compileOnce()
			if mode != "before store" {
				require.Equal(t, fires, s.fallbackCount.Load(), "unready batches must not run the compiler")
			}
			require.Same(t, old, s.View())
			require.Len(t, s.scopeCh, wantScopes)
			ldr.reset()
			s.backstopTick(t.Context())
			require.Empty(t, s.compileCh, "wait for readiness, not a busy retry")
			require.Zero(t, ldr.fullCount())
			wireSources(s, nil, nil)
			if mode == "failed install" {
				pending.apply = func(domain.ResourceBatch) domain.ResourceApplyStatus { return domain.ResourceFailed }
			}
			pending.run()
			if mode == "failed install" {
				require.Empty(t, s.compileCh)
				s.compileOnce()
				require.Same(t, old, s.View())
				require.Len(t, s.scopeCh, wantScopes)
				s.backstopTick(t.Context())
				require.Equal(t, 1, ldr.fullCount(), "retry a failed installation with a new full stage")
			}
			require.Len(t, s.compileCh, 1)
			s.compileOnce()
			require.True(t, s.publishedViewWhole())
			requireGroup10(t, s, 3)
		})
	}
}

func TestReentryCoverageDelete(t *testing.T) {
	s, ldr, probe := coverageFixture(t)
	ldr.reset()
	ldr.byGroup[10] = nil
	probe.snap.Accounts--
	probe.snap.Memberships--
	probe.snap.AccountSetRevision++
	s.InvalidateGroup(20) // deletion notification lost, unrelated group refreshed
	s.compileOnce()
	require.True(t, s.publishedViewWhole())
	_, err := s.Select(10, domain.FormatOpenAIChat, "m")
	require.Error(t, err)
	require.NotContains(t, s.View().byIDReadOnly(), int64(1))
	s.backstopTick(t.Context())
	require.Equal(t, 1, ldr.fullCount())
}

func TestReentryCoverageStartup(t *testing.T) {
	old, ldr, probe := coverageFixture(t)
	requireGroup10(t, old, 1)
	transferGroup10(ldr, probe)
	ldr.reset()
	cfg := testCfg()
	cfg.StalenessProbe = probe
	s := New(cfg, ldr, newTestRuleEngine(t), nil, nil, nil, nil)
	wireSources(s, nil, nil)
	require.NoError(t, s.reload(t.Context()))
	require.Len(t, s.compileCh, 1)
	<-s.compileCh // verify the tick re-arms a consumed startup wake
	require.False(t, s.publishedViewWhole())
	_, err := s.Select(10, domain.FormatOpenAIChat, "m")
	require.Error(t, err, "static alone grants no route")
	s.backstopTick(t.Context())
	require.Equal(t, 1, ldr.fullCount(), "help the pending full scan; do not overwrite it")
	require.Len(t, s.compileCh, 1)
	s.compileOnce()
	require.True(t, s.publishedViewWhole())
	requireGroup10(t, s, 3)
	s.backstopTick(t.Context())
	require.Equal(t, 1, ldr.fullCount())
}

func TestReentryCoverage(t *testing.T) {
	for _, hintMoved := range []bool{false, true} {
		for _, unrelated := range []bool{false, true} {
			t.Run(fmt.Sprintf("timestamp=%t/group20=%t", hintMoved, unrelated), func(t *testing.T) {
				s, ldr, probe := coverageFixture(t)
				ctx := t.Context()
				requireGroup10(t, s, 1)
				require.NoError(t, s.reload(ctx)) // old full scan still pending
				ldr.reset()
				transferGroup10(ldr, probe) // no notification for group 10
				if hintMoved {
					probe.snap.AccountsUpdatedAtNano++
				}
				if unrelated {
					s.InvalidateGroup(20)
				}
				s.compileOnce()
				require.True(t, s.publishedViewWhole())
				s.backstopTick(ctx)
				s.compileOnce()
				requireGroup10(t, s, 3)
				require.True(t, s.publishedViewWhole())
				require.Equal(t, 1, ldr.fullCount())
				require.Empty(t, ldr.groupCallsCopy(), "observed watermark gap must bypass the group read")

				// Drain coalesced wakeups from the synchronous fires above. Run any
				// new wakeup through the compiler so even a spurious tick is visible.
				select {
				case <-s.compileCh:
				default:
				}
				cc := &countingCompiler{inner: NewRoutingCompiler(), calls: make(chan struct{}, 2)}
				s.compiler = cc
				counts := func() [5]uint64 {
					return [5]uint64{uint64(ldr.fullCount()), uint64(len(cc.calls)), s.accounts.gen, s.View().Generation(), uint64(s.digester.sink.count())}
				}
				beforeQuiet := counts()
				for range 2 {
					s.backstopTick(ctx)
					select {
					case <-s.compileCh:
						s.compileOnce()
					default:
					}
				}
				afterQuiet := counts()
				require.Equal(t, beforeQuiet, afterQuiet)
			})
		}
	}
}
