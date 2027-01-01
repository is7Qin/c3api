// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// Split the two halves of withPublisherLock at its actual lock boundary.
func stagePublication(t *testing.T, s *Scheduler, groups ...int64) *poolReclaim {
	t.Helper()
	r := s.newReclaim()
	s.publisher.mu.Lock()
	defer s.publisher.mu.Unlock()
	if len(groups) == 0 {
		require.NoError(t, s.reloadLocked(t.Context(), r, s.sampleCompileProbe(t.Context())))
	} else {
		s.invalidateGroupsLocked(groups, r)
	}
	require.NotNil(t, r.config)
	return r
}

func publicationFixture(t *testing.T) (*Scheduler, *universeLoader, *recordingResources) {
	t.Helper()
	ldr := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{
		10: {bpsAcc(1, 4)}, 20: {bpsAcc(2, 4)},
	})}
	table := newRecordingResources()
	cfg := testCfg()
	cfg.Egress, cfg.ClientResources, cfg.StalenessProbe = newFakeEgressPool(), table, &fakeStalenessSource{}
	return newSchedWithCfg(t, cfg, ldr), ldr, table
}

func requirePublishedBPS(t *testing.T, s *Scheduler, id int64, gen uint64) {
	t.Helper()
	sel, err := s.Select(10, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer sel.Handle.Release()
	require.Equal(t, id, sel.AccountID)
	require.Equal(t, gen, sel.HandleOrDetached().Credential().ResourceGeneration)
}

func TestReentryPublication(t *testing.T) {
	t.Run("startup before install", func(t *testing.T) {
		cfg := testCfg()
		cfg.Egress, cfg.ClientResources = newFakeEgressPool(), newRecordingResources()
		cfg.StalenessProbe = &fakeStalenessSource{}
		ldr := newT1Loader(map[int64][]*domain.Account{10: {bpsAcc(3, 4)}})
		s := New(cfg, ldr, newTestRuleEngine(t), nil, nil, nil, nil)
		wireSources(s, nil, nil)
		pending := stagePublication(t, s)
		require.Len(t, s.compileCh, 1)
		<-s.compileCh
		s.compileOnce()
		sel, err := s.Select(10, domain.FormatOpenAIResponses, "m")
		if sel != nil {
			sel.Handle.Release()
			t.Fatalf("selected account %d before ApplyBatch", sel.AccountID)
		}
		require.Error(t, err)
		require.Nil(t, s.View().DecisionView())
		require.Len(t, s.scopeCh, 1)
		s.backstopTick(t.Context())
		require.Empty(t, s.compileCh, "an uninstalled target must not spin")
		require.Equal(t, 1, ldr.fullCount())
		pending.run()
		require.Len(t, s.compileCh, 1, "installation must wake the lane after its first fire")
		<-s.compileCh
		s.compileOnce()
		requirePublishedBPS(t, s, 3, pending.config.gen)
	})

	t.Run("no managed candidates", func(t *testing.T) {
		cfg := testCfg()
		cfg.ClientResources = newRecordingResources()
		ldr := newMemLoader(map[int64][]*domain.Account{10: {acc(1, tpl(1, domain.FormatOpenAIChat, []string{"m"}), 1)}})
		s := New(cfg, ldr, newTestRuleEngine(t), nil, nil, nil, nil)
		wireSources(s, nil, nil)
		batch := stagePublication(t, s)
		s.compileOnce()
		requireGroup10(t, s, 1)
		batch.run()
	})

	t.Run("older success never arms a fresh stage", func(t *testing.T) {
		s, ldr, _ := publicationFixture(t)
		old := s.View()
		ldr.set(10, []*domain.Account{bpsAcc(3, 4)})
		first := stagePublication(t, s)
		second := stagePublication(t, s, 20) // same BPS objects, different configuration
		require.Len(t, s.compileCh, 1)
		<-s.compileCh
		first.run()
		require.Empty(t, s.compileCh)
		s.compileOnce()
		require.Same(t, old, s.View())
		require.Len(t, s.scopeCh, 2)
		// A read failure after issuance cannot be cleared by either receipt.
		ldr.loadErr = context.DeadlineExceeded
		require.Error(t, s.InvalidateAllSync())
		second.run()
		require.True(t, s.reloadRequired)
		require.Len(t, s.compileCh, 1)
		s.compileOnce()
		requirePublishedBPS(t, s, 3, second.config.gen)
		require.True(t, s.reloadRequired)
	})

	for name, late := range map[string]domain.ResourceApplyStatus{"superseded": domain.ResourceSuperseded, "failed": domain.ResourceFailed} {
		t.Run("quiet batch overtakes "+name+" receipt", func(t *testing.T) {
			s, _, table := publicationFixture(t)
			pending := stagePublication(t, s, 20)
			require.Len(t, s.compileCh, 1)
			<-s.compileCh
			table.held = []int64{99}
			s.backstopTick(t.Context())
			require.Equal(t, pending.config.gen+1, table.batch(1).Gen)
			require.Equal(t, []int64{99}, table.deleted(1))
			require.Len(t, s.compileCh, 1, "quiet installation must re-arm this stage")
			<-s.compileCh
			table.status = late
			pending.run()
			require.False(t, s.reloadRequired)
			require.Empty(t, s.compileCh)
			s.compileOnce()
			requirePublishedBPS(t, s, 1, pending.config.gen)
		})
	}

	t.Run("failed quiet install during compile", func(t *testing.T) {
		s, _, table := publicationFixture(t)
		old := s.View()
		s.InvalidateGroup(20)
		require.Len(t, s.compileCh, 1)
		<-s.compileCh
		s.sources.Prices = func() map[string]domain.ResolvedPrices {
			table.held, table.status = []int64{99}, domain.ResourceFailed
			s.backstopTick(t.Context())
			return nil
		}
		s.compileOnce()
		require.True(t, s.reloadRequired)
		require.Same(t, old, s.View(), "must recheck readiness before Store")
		require.Len(t, s.scopeCh, 1)
		require.Empty(t, s.compileCh)
		table.held, table.status = nil, domain.ResourceInstalled
		wireSources(s, nil, nil)
		s.backstopTick(t.Context())
		require.Equal(t, []int64{99}, table.deleted(3))
		s.compileOnce()
		require.True(t, s.publishedViewWhole())
		requirePublishedBPS(t, s, 1, table.batch(3).Gen)
	})
}

func TestReentryPublicationRetry(t *testing.T) {
	for name, status := range map[string]domain.ResourceApplyStatus{
		"failed": domain.ResourceFailed, "closed": domain.ResourceClosed, "no complete receipt": domain.ResourceSuperseded,
	} {
		t.Run(name, func(t *testing.T) {
			s, ldr, table := publicationFixture(t)
			old := s.View()
			ldr.set(10, []*domain.Account{bpsAcc(3, 4)})
			table.status = status
			require.NoError(t, s.InvalidateAllSync())
			require.Equal(t, []int64{1}, table.deleted(1))
			table.status = domain.ResourceInstalled
			s.backstopTick(t.Context())
			require.Equal(t, 3, table.count(), "unconfirmed publication must force a full reload")
			require.Equal(t, []int64{1}, table.deleted(2), "the table did not report the old ID in Accounts")
			require.Same(t, old, s.View())
			sel, err := s.Select(10, domain.FormatOpenAIResponses, "m")
			require.Nil(t, sel)
			require.Error(t, err, "retry cannot reopen a revoked permit")
			s.compileOnce()
			requirePublishedBPS(t, s, 3, table.batch(2).Gen)
			require.NoError(t, s.InvalidateAllSync())
			require.Empty(t, table.deleted(3), "successful removal is not repeated")
		})
	}
}
