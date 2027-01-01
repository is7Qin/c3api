// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/latch"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/pkg/redisx"
)

func newTestHealthWithLatch(t *testing.T) (*RuntimeHealth, *latch.LatchStore, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	c, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c) })
	h := NewRuntimeHealth(c, "self-a", nil, nil)
	ls := latch.NewLatchStore()
	return h, ls, mr
}

// newSchedWithLatch 构造期接线版 newSched（无回填）：latch/hub 先行 → sink →
// rule → sched（New 内订阅 onRuleFailure），与 main 装配序一致。
func newSchedWithLatch(t *testing.T, m *memLoader) (*Scheduler, *latch.LatchStore, *LatchSink) {
	t.Helper()
	ls := latch.NewLatchStore()
	hub := latch.NewHub()
	sink := NewLatchSink(nil, ls, hub, nil)
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, sink, nil)
	require.NoError(t, re.Reload(context.Background()))
	s := New(testCfg(), m, re, nil, nil, ls, hub)
	require.NoError(t, s.reload(context.Background()))
	wireSources(s, nil, nil)
	s.compileOnce()
	return s, ls, sink
}

func TestThrottleAccountWildcard(t *testing.T) {
	h, _, mr := newTestHealthWithLatch(t)
	_ = mr
	sink := NewLatchSink(h, latch.NewLatchStore(), latch.NewHub(), nil)
	ev := rule.Event{AccountID: 1, ExpectedIdentityRevision: 5, CandidateFingerprint: testIdentity, RouteClassID: "r1", QualityClassID: "q1"}
	th := domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeOpen, DurationMs: new(int64(5000)), UseReset: false}
	require.NoError(t, sink.Throttle(ev, th))
	require.NoError(t, h.Sync(context.Background()))
	require.Equal(t, StateOPEN, h.EffectiveState(1, "any", testIdentity, 5))
	require.Equal(t, StateOPEN, h.EffectiveState(1, "q1", testIdentity, 5))
	require.Equal(t, StateOPEN, h.EffectiveState(1, "other", testIdentity, 5))
	require.Equal(t, StateReady, h.EffectiveState(1, "any", testIdentity, 6))
}

func TestThrottleAccountRouteRequiresIDsAndPropagation(t *testing.T) {
	h, _, _ := newTestHealthWithLatch(t)
	sink := NewLatchSink(h, latch.NewLatchStore(), latch.NewHub(), nil)
	th := domain.ThrottleAction{Scope: domain.ThrottleScopeAccountRoute, Mode: domain.ThrottleModeOpen, DurationMs: new(int64(5000)), UseReset: false}
	require.NoError(t, sink.Throttle(rule.Event{AccountID: 2, ExpectedIdentityRevision: 3, CandidateFingerprint: testIdentity, RouteClassID: "", QualityClassID: "q1"}, th))
	require.NoError(t, h.Sync(context.Background()))
	require.Equal(t, StateReady, h.EffectiveState(2, "q1", testIdentity, 3))
	require.NoError(t, sink.Throttle(rule.Event{AccountID: 2, ExpectedIdentityRevision: 3, CandidateFingerprint: testIdentity, RouteClassID: "r1", QualityClassID: ""}, th))
	require.NoError(t, h.Sync(context.Background()))
	require.Equal(t, StateReady, h.EffectiveState(2, "q1", testIdentity, 3))
	require.NoError(t, sink.Throttle(rule.Event{AccountID: 2, ExpectedIdentityRevision: 3, CandidateFingerprint: testIdentity, RouteClassID: "r1", QualityClassID: "q1"}, th))
	require.NoError(t, h.Sync(context.Background()))
	require.Equal(t, StateOPEN, h.EffectiveState(2, "q1", testIdentity, 3))
	require.Equal(t, StateReady, h.EffectiveState(2, "other", testIdentity, 3))
	require.Equal(t, StateReady, h.EffectiveState(2, "*", testIdentity, 3))
}

func TestLatchFailClosedAndRevisionFence(t *testing.T) {
	m := newMemLoader(map[int64][]*domain.Account{10: {acc(1, tpl(1, domain.FormatOpenAIChat, []string{"m"}), 4)}})
	s, ls, sink := newSchedWithLatch(t, m)
	fp, err := candidateFingerprint(m.byGroup[10][0])
	require.NoError(t, err)
	ev := rule.Event{AccountID: 1, ExpectedIdentityRevision: 1, ExpectedFailureEpoch: 1, CandidateFingerprint: fp, RouteClassID: "r1", QualityClassID: "q1", ErrorMessage: "boom"}
	require.NoError(t, sink.FailAccount(ev))
	require.True(t, ls.IsLatched(1, fp, 1))
	s.compileOnce() // v5-§5.1A: 锁存账号保留在编译计划内 → reserve 门跳过 → api.ErrAttemptsExhausted（旧“路由空 → api.ErrNoAvailable”已废止）
	_, err = s.Select(10, domain.FormatOpenAIChat, "m")
	require.ErrorIs(t, err, api.ErrAttemptsExhausted)
	// same revision reload must not clear latch
	require.NoError(t, s.reload(context.Background()))
	require.True(t, ls.IsLatched(1, fp, 1))
	s.compileOnce()
	_, err = s.Select(10, domain.FormatOpenAIChat, "m")
	require.ErrorIs(t, err, api.ErrAttemptsExhausted)
	// C 是**客户端 CAS 令牌**，不是在途围栏：只推进 C 不得清锁存
	// （四代模型：C 不围栏在途工件；这正是它与 K 职责分离的意义）。
	m.byGroup[10][0].LifecycleRevision = 2
	require.NoError(t, s.reload(context.Background()))
	require.True(t, ls.IsLatched(1, fp, 1), "C must not fence in-flight artifacts")

	// K（identity_revision）才是身份代际：推进 K 清锁存。
	m.byGroup[10][0].IdentityRevision = 2
	require.NoError(t, s.reload(context.Background()))
	require.False(t, ls.IsLatched(1, fp, 2), "K advance leaves the stored latch stale")
	s.compileOnce()
	sel, err := s.Select(10, domain.FormatOpenAIChat, "m")
	require.NoError(t, err)
	require.Equal(t, int64(1), sel.AccountID)
	sel.Handle.Release()
}

func TestLatchFingerprintAndRemoveReaddFence(t *testing.T) {
	m := newMemLoader(map[int64][]*domain.Account{10: {acc(1, tpl(1, domain.FormatOpenAIChat, []string{"m"}), 4)}})
	s, ls, sink := newSchedWithLatch(t, m)
	fp1, err := candidateFingerprint(m.byGroup[10][0])
	require.NoError(t, err)
	ev := rule.Event{AccountID: 1, ExpectedIdentityRevision: 1, ExpectedFailureEpoch: 1, CandidateFingerprint: fp1, ErrorMessage: "boom"}
	require.NoError(t, sink.FailAccount(ev))
	require.True(t, ls.IsLatched(1, fp1, 1))
	// fingerprint change clears old latch
	m.byGroup[10][0].UpstreamKey = "new-key"
	require.NoError(t, s.reload(context.Background()))
	require.False(t, ls.IsLatched(1, fp1, 1))
	fpNew, err := candidateFingerprint(m.byGroup[10][0])
	require.NoError(t, err)
	require.False(t, ls.IsLatched(1, fpNew, 1))
	// re-latch with new fingerprint
	ev2 := rule.Event{AccountID: 1, ExpectedIdentityRevision: 2, ExpectedFailureEpoch: 1, ErrorMessage: "boom2"}
	m.byGroup[10][0].LifecycleRevision = 2
	m.byGroup[10][0].IdentityRevision = 2
	require.NoError(t, s.reload(context.Background()))
	// Atomic publication: the staged revision pairs on the next compile
	// before the revision-gated FailAccount below can observe it.
	s.compileOnce()
	fp2, err := candidateFingerprint(m.byGroup[10][0])
	require.NoError(t, err)
	ev2.CandidateFingerprint = fp2
	require.NoError(t, sink.FailAccount(ev2))
	require.True(t, ls.IsLatched(1, fp2, 2))
	// remove account clears latch
	delete(m.byGroup, 10)
	require.NoError(t, s.reload(context.Background()))
	require.False(t, ls.IsLatched(1, fp2, 2))
	// re-add same ID with new revision should not be latched
	m.byGroup[10] = []*domain.Account{acc(1, tpl(1, domain.FormatOpenAIChat, []string{"m"}), 4)}
	m.byGroup[10][0].LifecycleRevision = 5
	require.NoError(t, s.reload(context.Background()))
	fpReadd, err := candidateFingerprint(m.byGroup[10][0])
	require.NoError(t, err)
	require.False(t, ls.IsLatched(1, fpReadd, 1))
	s.compileOnce()
	sel, err := s.Select(10, domain.FormatOpenAIChat, "m")
	require.NoError(t, err)
	sel.Handle.Release()
}

func TestReentryFreezeLatch(t *testing.T) {
	t.Run("missing identity, weaker permit and same identity keep stored tuples", func(t *testing.T) {
		plain := acc(1, tpl(1, domain.FormatOpenAIChat, nil), 1)
		codex := codexAcc(2, domain.FormatOpenAIResponses, "m", 1, "original")
		codex.IdentityRevision = 2
		same := acc(3, plain.Template, 1)
		rows := []*domain.Account{plain, codex, same}
		m := newMemLoader(map[int64][]*domain.Account{10: rows})
		s, ls, _ := newSchedWithLatch(t, m)
		before := s.View()
		for _, a := range rows {
			require.True(t, ls.TryAcquire(a.ID, currentFingerprint(t, s, a.ID), a.IdentityRevision))
		}
		stored := ls.Snapshot()
		bad, weak, advanced := *plain, *codex, *same
		bad.BaseURL = new("://invalid")
		weak.IdentityRevision--
		weak.Ext = codexExt("replacement")
		advanced.IdentityRevision++
		m.set(10, []*domain.Account{&bad, &weak, &advanced})
		require.NoError(t, s.reload(t.Context()))
		next := s.publisher.pending
		require.True(t, s.View() == before && s.IsLatched(3))
		require.True(t, next.facts[1].fingerprint == "" && next.byID[1].permit.open())
		fp := next.facts[2].fingerprint
		require.Equal(t, weak.IdentityRevision, next.facts[2].revision)
		require.True(t, fp != "" && fp != currentFingerprint(t, s, 2) && !next.byID[2].permit.open())
		require.Equal(t, advanced.IdentityRevision, next.facts[3].revision)
		require.True(t, next.facts[3].fingerprint == currentFingerprint(t, s, 3) && next.byID[3].permit.open())
		require.True(t, maps.Equal(stored, ls.Snapshot()))
		s.compileOnce()
		require.True(t, s.View().static == next)
		require.False(t, s.IsLatched(3), "only the read fence changes with K")
		require.True(t, maps.Equal(stored, ls.Snapshot()))
	})

	for _, order := range []string{"reuse", "acquire first", "reload first", "together"} {
		t.Run(order, func(t *testing.T) {
			ctx := t.Context()
			a := codexAcc(1, domain.FormatOpenAIResponses, "m", 1, "original")
			m := newMemLoader(map[int64][]*domain.Account{10: {a}})
			s, ls, _ := newSchedWithLatch(t, m)
			before := s.View()
			old := currentFingerprint(t, s, 1)
			middle := *a
			middle.Ext = codexExt("pending")
			m.set(10, []*domain.Account{&middle})
			require.NoError(t, s.reload(ctx))
			pending := s.publisher.pending
			mid := pending.facts[1].fingerprint
			require.True(t, s.View() == before && mid != "" && mid != old)
			require.True(t, ls.TryAcquire(1, old, a.IdentityRevision))
			require.True(t, s.IsLatched(1))
			if order == "reuse" {
				require.NoError(t, s.reload(ctx))
				require.True(t, s.View() == before && s.publisher.pending.byID[1] == pending.byID[1])
				require.Zero(t, len(ls.Snapshot()), "a reused leaf still needs a fresh check")
				return
			}

			target := *a
			target.Ext = codexExt("target")
			fp, err := candidateFingerprint(&target)
			require.True(t, err == nil && fp != "" && fp != old && fp != mid)
			m.set(10, []*domain.Account{&target})
			acquire := func() bool { return ls.TryAcquire(1, fp, target.IdentityRevision) }
			switch order {
			case "acquire first":
				require.True(t, acquire())
				require.NoError(t, s.reload(ctx))
			case "reload first":
				require.NoError(t, s.reload(ctx))
				require.Zero(t, len(ls.Snapshot()))
				require.True(t, acquire())
			case "together":
				var start, workers sync.WaitGroup
				var acquired bool
				var loadErr error
				start.Add(2)
				workers.Go(func() { start.Done(); start.Wait(); acquired = acquire() })
				workers.Go(func() { start.Done(); start.Wait(); loadErr = s.reload(ctx) })
				done := make(chan struct{})
				go func() { workers.Wait(); close(done) }()
				select {
				case <-done:
					require.NoError(t, loadErr)
					require.True(t, acquired)
				case <-time.After(5 * time.Second):
					t.Fatal("reload and acquire did not finish")
				}
			}
			next := s.publisher.pending
			require.True(t, s.View() == before && next.facts[1].fingerprint == fp && next.byID[1].permit.open())
			require.True(t, ls.Snapshot()[latch.LatchKey{AccountID: 1, Fingerprint: fp, IdentityRevision: target.IdentityRevision}])
			require.False(t, s.IsLatched(1))
			s.compileOnce()
			require.True(t, s.View().static == next && s.IsLatched(1))
			require.Equal(t, next.Generation(), s.View().DecisionView().Generation())
		})
	}
}

func TestLatchSinkProbeAndEffectiveStateWithLatch(t *testing.T) {
	mr := miniredis.RunT(t)
	c, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c) })
	h := NewRuntimeHealth(c, "self-a", nil, nil)
	ls := latch.NewLatchStore()
	hub := latch.NewHub()
	sink := NewLatchSink(h, ls, hub, nil)
	// barrier for concurrent throttle and select
	m := newMemLoader(map[int64][]*domain.Account{10: {acc(1, tpl(1, domain.FormatOpenAIChat, []string{"m"}), 4)}})
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, nil, nil)
	require.NoError(t, re.Reload(context.Background()))
	s := New(testCfg(), m, re, h, nil, ls, hub)
	require.NoError(t, s.reload(context.Background()))
	th := domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeOpen, DurationMs: new(int64(3000)), UseReset: false}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = sink.Throttle(rule.Event{AccountID: 1, ExpectedIdentityRevision: 1, CandidateFingerprint: testIdentity}, th)
	}()
	go func() {
		defer wg.Done()
		_, _ = s.Select(10, domain.FormatOpenAIChat, "m")
	}()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "barrier timeout")
	}
	require.NoError(t, h.Sync(context.Background()))
	require.Equal(t, StateOPEN, h.EffectiveState(1, "*", testIdentity, 1))
}

//go:fix inline
func int64Ptr(v int64) *int64 { return new(v) }
