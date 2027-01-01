// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identitypool"
)

func requireReceiverChanges(t *testing.T, s *Scheduler, want ...receiverUpdate) {
	t.Helper()
	got := s.publisher.receivers
	if len(want) == 0 {
		require.Nil(t, got, "no stale backing array after consumption or replacement")
		return
	}
	require.Len(t, got, len(want))
	for _, update := range want {
		require.True(t, slices.Contains(got, update), "wrong capacity pointer or effective limit %d", update.limit)
		require.True(t, update.capacity.availability.NeedsReceiver(update.limit), "already installed before Store")
	}
}

func TestReentryReceiversPublication(t *testing.T) {
	s, _, _ := coverageFixture(t)
	before := s.View().static
	s.InvalidateGroup(20)
	target := s.publisher.pending
	require.NotNil(t, target)
	require.NotSame(t, before, target)
	require.Len(t, target.facts, 2)
	requireReceiverChanges(t, s)
	for id, f := range target.facts {
		require.Same(t, before.byID[id].capacity, f.account.capacity)
		require.Equal(t, 4, f.planKey.maxConcurrency)
	}
	s.compileOnce()
	require.Same(t, target, s.View().static)

	// A real Store with zero changes still takes both locks. Pin the work
	// inside them structurally; measuring wall time isn't a reliable gate.
	file, err := parser.ParseFile(token.NewFileSet(), "routing_view.go", nil, parser.SkipObjectResolution)
	require.NoError(t, err)
	store := findFuncDecl(t, file, "storeStaticLocked")
	var order, scans []string
	ast.Inspect(store.Body, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			switch sel.Sel.Name {
			case "facts", "byID", "bindings":
				scans = append(scans, sel.Sel.Name)
			case "PublishReceiver", "releaseRecoveredPending":
				order = append(order, sel.Sel.Name)
			case "Store":
				if dst, ok := sel.X.(*ast.SelectorExpr); ok && dst.Sel.Name == "view" {
					order = append(order, "Store")
				}
			}
		}
		return true
	})
	require.Equal(t, []string{"PublishReceiver", "Store", "releaseRecoveredPending"}, order)
	require.Empty(t, scans, "a zero-delta publication must not visit the full account index under both locks")
}

func TestReentryReceiversInitialAndLimits(t *testing.T) {
	a := reentryAccount(41, 0)
	ordinary := acc(reentryBinding, tpl(22, domain.FormatOpenAIResponses, []string{"m"}), 0)
	m := newMemLoader(map[int64][]*domain.Account{10: {a}, 20: {a}, 30: {ordinary}})
	s := newSchedStatic(t, m)
	first := s.View().static
	require.Nil(t, s.View().decision)
	require.Same(t, first, s.publisher.pending)
	bound, plain := first.byID[41].capacity, first.byID[reentryBinding].capacity
	require.NotSame(t, bound, plain)
	require.False(t, bound.availability.NeedsReceiver(0))
	require.False(t, plain.availability.NeedsReceiver(0))
	requireReceiverChanges(t, s)
	wireSources(s, nil, nil)
	s.compileOnce()
	require.NotSame(t, first, s.View().static)
	require.Same(t, first.byID[41], s.View().static.byID[41])
	requireReceiverChanges(t, s)

	a.MaxConcurrency, ordinary.MaxConcurrency = identitypool.MaxSlots+1, 3
	s.InvalidateGroups([]int64{30, 20, 10, 20})
	requireReceiverChanges(t, s, receiverUpdate{plain, 3}, receiverUpdate{bound, identitypool.MaxSlots})
	s.compileOnce()
	requireReceiverChanges(t, s)
	require.False(t, plain.availability.NeedsReceiver(3))
	require.False(t, bound.availability.NeedsReceiver(identitypool.MaxSlots))
	require.Equal(t, identitypool.MaxSlots, s.View().static.identityPools.Pools[41].Len())

	// Different raw upper bound, same effective one. Even a real leaf
	// replacement on the ordinary side must not reinstall either receiver.
	prior := s.View().static
	a.MaxConcurrency++
	ordinary.Enabled = false
	s.InvalidateGroups([]int64{10, 20, 30})
	require.NotSame(t, prior.byID[ordinary.ID], s.publisher.pending.byID[ordinary.ID])
	requireReceiverChanges(t, s)
	s.compileOnce()
	ordinary.MaxConcurrency = 0
	s.InvalidateGroup(30)
	requireReceiverChanges(t, s, receiverUpdate{plain, 0})
	s.compileOnce()
	require.False(t, plain.availability.NeedsReceiver(0))
	requireReceiverChanges(t, s)
}

func TestReentryReceiversSupersession(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{{"unrelated group", 5}, {"cancel", 3}, {"empty then transfer", 7}} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMemLoader(map[int64][]*domain.Account{10: {reentryAccount(41, 3)}, 20: nil})
			s := newSched(t, m)
			c := reuseByID(s, 41).capacity
			m.set(10, []*domain.Account{reentryAccount(41, 5)})
			s.InvalidateGroup(10)
			first := s.publisher.pending
			requireReceiverChanges(t, s, receiverUpdate{c, 5})
			switch tc.want {
			case 5:
				s.InvalidateGroup(20)
				require.Same(t, first.byID[41], s.publisher.pending.byID[41])
				requireReceiverChanges(t, s, receiverUpdate{c, 5})
			case 3:
				m.set(10, []*domain.Account{reentryAccount(41, 3)})
				s.InvalidateGroup(10)
				requireReceiverChanges(t, s)
			case 7:
				m.set(10, nil)
				require.NoError(t, s.InvalidateAllSync())
				requireReceiverChanges(t, s)
				m.set(10, []*domain.Account{reentryAccount(7, 7)})
				require.NoError(t, s.InvalidateAllSync())
				require.Same(t, c, s.publisher.pending.byID[7].capacity)
				requireReceiverChanges(t, s, receiverUpdate{c, 7})
			}
			require.NotSame(t, first, s.publisher.pending)
			require.False(t, c.availability.NeedsReceiver(3))
			s.compileOnce()
			require.Nil(t, s.publisher.pending)
			requireReceiverChanges(t, s)
			require.False(t, c.availability.NeedsReceiver(tc.want))
			m.set(10, []*domain.Account{reentryAccount(8, tc.want)})
			require.NoError(t, s.InvalidateAllSync())
			requireReceiverChanges(t, s)
			s.compileOnce()
			require.Same(t, c, reuseByID(s, 8).capacity)
			require.False(t, c.availability.NeedsReceiver(tc.want))
		})
	}
}

func TestReentryReceiversReplacedDuringCompile(t *testing.T) {
	m := newMemLoader(map[int64][]*domain.Account{10: nil})
	s := newSched(t, m)
	old := s.View()
	m.set(10, []*domain.Account{reentryAccount(41, 5)})
	s.InvalidateGroup(10)
	discarded := s.publisher.pending.byID[41].capacity
	requireReceiverChanges(t, s, receiverUpdate{discarded, 5})
	s.sources.Prices = func() map[string]domain.ResolvedPrices {
		m.set(10, nil)
		require.NoError(t, s.InvalidateAllSync())
		requireReceiverChanges(t, s)
		m.set(10, []*domain.Account{reentryAccount(7, 7)})
		require.NoError(t, s.InvalidateAllSync())
		return nil
	}
	s.compileOnce()
	require.Same(t, old, s.View())
	next := s.publisher.pending.byID[7].capacity
	require.NotSame(t, discarded, next, "never published, so not retained for draining")
	requireReceiverChanges(t, s, receiverUpdate{next, 7})
	wireSources(s, nil, nil)
	s.compileOnce()
	requireReceiverChanges(t, s)
	require.Empty(t, s.View().static.draining)
	require.False(t, next.availability.NeedsReceiver(7))
	require.True(t, discarded.availability.NeedsReceiver(5))
}

func TestReentryReceiversInstall(t *testing.T) {
	s, ldr, table := publicationFixture(t)
	old := s.View()
	c := old.static.byID[1].capacity
	ldr.set(10, []*domain.Account{bpsAcc(1, 5)})
	late := stagePublication(t, s)
	s.compileOnce()
	require.Same(t, old, s.View())
	requireReceiverChanges(t, s, receiverUpdate{c, 5})
	ldr.set(10, []*domain.Account{bpsAcc(1, 7)})
	latest := stagePublication(t, s)
	late.run()
	s.compileOnce()
	require.Same(t, old, s.View())
	requireReceiverChanges(t, s, receiverUpdate{c, 7})
	table.status = domain.ResourceFailed
	latest.run()
	s.compileOnce()
	require.True(t, s.reloadRequired)
	require.Same(t, old, s.View())
	require.False(t, c.availability.NeedsReceiver(4))
	requireReceiverChanges(t, s, receiverUpdate{c, 7})
	table.status = domain.ResourceInstalled
	s.backstopTick(t.Context())
	requireReceiverChanges(t, s, receiverUpdate{c, 7})
	s.compileOnce()
	requirePublishedBPS(t, s, 1, s.accounts.gen)
	require.False(t, c.availability.NeedsReceiver(7))
	requireReceiverChanges(t, s)
}

func TestReentryReceiversRetry(t *testing.T) {
	s, ldr, _ := coverageFixture(t)
	before := s.View()
	c := before.static.byID[1].capacity
	ldr.byGroup[10][0].MaxConcurrency = 5
	ldr.failGroup[20] = true
	s.InvalidateGroups([]int64{10, 20})
	partial := s.publisher.pending
	require.True(t, s.reloadRequired)
	requireReceiverChanges(t, s, receiverUpdate{c, 5})
	// A failure after an earlier fold must not replace the pending target.
	ldr.failGroup[20] = false
	ldr.byGroup[10][0].MaxConcurrency = 6
	good := ldr.byGroup[20]
	ldr.byGroup[20] = []*domain.Account{proxyAcc(t, 2, good[0].Template, egressTestProxy())}
	ldr.reset()
	s.InvalidateGroups([]int64{10, 20})
	require.Equal(t, []int64{10, 20}, ldr.groupCallsCopy())
	require.Zero(t, ldr.fullCount(), "must reach the second fold, not fail input consistency")
	ldr.byGroup[20] = good
	require.Same(t, partial, s.publisher.pending)
	requireReceiverChanges(t, s, receiverUpdate{c, 5})
	s.compiler = &failCompiler{err: context.DeadlineExceeded}
	s.compileOnce()
	require.Same(t, before, s.View())
	require.Same(t, partial, s.publisher.pending)
	requireReceiverChanges(t, s, receiverUpdate{c, 5})
	s.compiler = &rpmAdvanceGenCompiler{inner: NewRoutingCompiler(), sched: s}
	s.compileOnce() // a decision-only publication changed the base
	require.NotSame(t, before, s.View())
	require.Same(t, before.static, s.View().static)
	require.Same(t, partial, s.publisher.pending)
	require.False(t, c.availability.NeedsReceiver(4))
	requireReceiverChanges(t, s, receiverUpdate{c, 5})
	s.compiler = NewRoutingCompiler()
	s.compileOnce()
	require.Same(t, partial, s.View().static)
	require.True(t, s.reloadRequired)
	require.False(t, c.availability.NeedsReceiver(5))
	requireReceiverChanges(t, s)

	require.NoError(t, s.InvalidateAllSync())
	require.False(t, s.reloadRequired)
	s.sources.Prices = func() map[string]domain.ResolvedPrices {
		ldr.failGroup[10], ldr.failGroup[20] = true, true
		s.InvalidateGroups([]int64{10, 20})
		requireReceiverChanges(t, s, receiverUpdate{c, 6})
		return nil
	}
	s.compileOnce()
	require.True(t, s.reloadRequired, "a late failure survives the earlier full publication")
	require.False(t, c.availability.NeedsReceiver(6))
	requireReceiverChanges(t, s)
}

func TestReentryReceiversQuiet(t *testing.T) {
	s, loader, w, key := supportScheduler(t)
	initial, loads := s.View(), loader.loadsN()
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(30, 30, 100)}
	s.compileOnce()
	decision := s.View()
	require.NotSame(t, initial, decision)
	require.Same(t, initial.static, decision.static)
	requireReceiverChanges(t, s)
	skips := s.skipCount.Load()
	w.Support = map[CandidateQualityKey]CandidateQualityInput{key: anchorSample(31, 31, 500)}
	s.compileOnce()
	require.Same(t, decision, s.View())
	require.Equal(t, skips, s.skipCount.Load())
	s.compileOnce()
	require.Equal(t, skips+1, s.skipCount.Load())
	s.backstopTick(t.Context())
	require.Equal(t, loads, loader.loadsN())
	require.Same(t, decision, s.View())
	require.Nil(t, s.publisher.pending)
	requireReceiverChanges(t, s)
}

func TestReentryReceiversLateWaiters(t *testing.T) {
	s := newTestScheduler(t, []*domain.Account{reentryAccount(41, 3)})
	c := reuseByID(s, 41).capacity
	signal := &c.availability.Signal
	one, two, three := takeReentry(t, s, 10, nil), takeReentry(t, s, 10, nil), takeReentry(t, s, 10, nil)
	_, client := newConcTestRedis(t)
	w := NewConcSyncWorker(s, client, "self", nil)
	tick := func() {
		w.tick(t.Context())
		require.Zero(t, w.errs.Load())
	}
	stage := func(id int64, limit int) {
		s.loader.(*memLoader).set(10, []*domain.Account{reentryAccount(id, limit)})
		s.InvalidateGroup(10)
	}
	stage(41, 5)
	requireReceiverChanges(t, s, receiverUpdate{c, 5})
	a, b := watchReentry(t, s, 10), watchReentry(t, s, 10)
	tick()
	require.False(t, a.Won(signal), "the new limit is not visible at stage")
	s.compileOnce()
	require.False(t, a.Won(signal), "Store alone does not issue hints")
	require.False(t, c.availability.NeedsReceiver(5))
	publishReentry(t, s)
	require.Same(t, c, s.View().static.draining[reentryBinding])
	tick()
	require.False(t, a.Won(signal), "draining capacity has no tick receiver")
	publishReentry(t, s, reentryAccount(7, 4))
	require.Same(t, c, reuseByID(s, 7).capacity)
	require.False(t, a.Won(signal))
	tick()
	tick()
	require.True(t, a.Won(signal))
	require.False(t, b.Won(signal), "only one opening despite repeated ticks")
	newLease := takeReentry(t, s, 10, a.Close().Signal)
	stage(7, 2)
	one.Handle.Release()
	require.True(t, b.Won(signal), "an old lease still releases against the published four")
	takeReentry(t, s, 10, b.Close().Signal)
	last := watchReentry(t, s, 10)
	s.compileOnce()
	two.Handle.Release()
	three.Handle.Release()
	tick()
	require.False(t, last.Won(signal), "both remaining slots are occupied")
	newLease.Handle.Release()
	require.True(t, last.Won(signal))
	takeReentry(t, s, 10, last.Close().Signal)
	require.False(t, signal.Pending())
}

func TestReentryReceiversRecovery(t *testing.T) {
	s, sel, a, _, _ := quotaScheduler(t, credential.TypeCodexOAuth, domain.RuleThen{})
	key := sel.Handle.(*selection).quotaKey()
	before := s.View()
	a.FailureEpoch++
	s.InvalidateGroups([]int64{10, 20}) // only E changed; no receiver work
	requireReceiverChanges(t, s)
	afterHealthEval(s.health.client, func(cmd *redis.Cmd) { cmd.SetVal(nil) })
	s.ReportQuota(t.Context(), sel, QuotaSource(sel), 20, "usage_limit_reached", time.Time{})
	row, _ := s.health.view.Load().lookup(key)
	require.NotNil(t, row.pending)
	require.Contains(t, s.quota.scheduled, key)
	s.compiler = &failCompiler{err: context.DeadlineExceeded}
	s.compileOnce()
	require.Same(t, before, s.View())
	still, _ := s.health.view.Load().lookup(key)
	require.Same(t, row.pending, still.pending)
	require.Contains(t, s.quota.scheduled, key)
	s.compiler = NewRoutingCompiler()
	s.compileOnce()
	require.NotSame(t, before, s.View())
	after, _ := s.health.view.Load().lookup(key)
	require.Nil(t, after.pending)
	require.Empty(t, s.quota.scheduled)
}
