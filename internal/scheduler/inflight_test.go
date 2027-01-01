// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/domain"
)

func TestRangeInFlightAccounts(t *testing.T) {
	cfg := testCfg()
	cfg.Egress = newFakeEgressPool()
	loader := newT1Loader(nil)
	s := New(cfg, loader, newTestRuleEngine(t), nil, nil, nil, nil)
	sample := func(want ...[2]int64) bool {
		t.Helper()
		var got [][2]int64
		ok := s.RangeInFlightAccounts(func(id, n int64) { got = append(got, [2]int64{id, n}) }, func(int64, int64) { t.Fatal("unexpected binding") })
		require.Equal(t, want, got)
		return ok
	}
	require.False(t, sample())
	loader.failFull = true
	require.Error(t, s.reload(t.Context()))
	require.False(t, sample())
	loader.failFull = false
	require.NoError(t, s.reload(t.Context()))
	require.True(t, sample())

	a := threeEgresses(acc(42, egressTestTpl(), 2))
	loader.byGroup = map[int64][]*domain.Account{10: {a}, 20: {a}}
	require.NoError(t, s.reload(t.Context()))
	wireSources(s, nil, nil)
	s.compileOnce()
	sel, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
	require.NoError(t, err)
	require.True(t, sample([2]int64{42, 1}))

	// 换静态叶，旧租约仍占同一账号的一个槽。
	next := *a
	next.MaxConcurrency++
	loader.byGroup = map[int64][]*domain.Account{10: {&next}, 20: {&next}}
	require.NoError(t, s.reload(t.Context()))
	s.compileOnce()
	runtimes := s.Runtimes()
	require.Len(t, runtimes, 1)
	require.Equal(t, next.MaxConcurrency, runtimes[0].MaxConcurrency)
	require.True(t, sample([2]int64{42, 1}))
	sel.Handle.Release()
	require.True(t, sample())
}

func TestRangeInFlightAccountsBinding(t *testing.T) {
	a := reentryAccount(41, 1)
	ordinary := acc(reentryBinding, tpl(22, domain.FormatOpenAIChat, []string{"m"}), 1)
	m := newMemLoader(map[int64][]*domain.Account{10: {a, ordinary}, 20: {a}})
	s := newSched(t, m)
	old, err := s.Select(10, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer old.Handle.Release()
	plain, err := s.Select(10, domain.FormatOpenAIChat, "m")
	require.NoError(t, err)
	defer plain.Handle.Release()
	worker := AccConcSyncWorker{sched: s}
	bound := concTarget{key: admission.ResourceKey{ID: reentryBinding, Kind: admission.BindingResource}, val: 1}
	key := concTarget{key: admission.ResourceKey{ID: reentryBinding}, val: 1}
	check := func(want ...concTarget) {
		t.Helper()
		var got []concTarget
		require.True(t, s.RangeInFlightAccounts(func(id, n int64) {
			got = append(got, concTarget{key: admission.ResourceKey{ID: id}, val: n})
		}, func(id, n int64) {
			got = append(got, concTarget{key: admission.ResourceKey{ID: id, Kind: admission.BindingResource}, val: n})
		}))
		require.ElementsMatch(t, want, got)
		require.ElementsMatch(t, want, worker.collectAccounts(), "distinct resources, even in the gap")
	}
	check(bound, key)
	m.set(10, []*domain.Account{ordinary})
	m.set(20, nil)
	require.NoError(t, s.reload(t.Context()))
	s.compileOnce()
	check(bound, key)
	m.set(20, []*domain.Account{reentryAccount(42, 1)})
	require.NoError(t, s.reload(t.Context()))
	s.compileOnce()
	check(bound, key)
	old.Handle.Release()
	check(key)
}

func BenchmarkInFlightAccounts(b *testing.B) {
	const size = 50_000
	s := schedulerWithAccounts(b, size, domain.ModelMapping{})
	for _, active := range []int{50, size} {
		b.Run(strconv.Itoa(active), func(b *testing.B) {
			for id, a := range s.View().byIDReadOnly() {
				a.capacity.concurrency.Store(0)
				if id%int64(size/active) == 0 {
					a.capacity.concurrency.Store(1)
				}
			}
			var total int64
			for b.Loop() {
				s.RangeInFlightAccounts(func(_, n int64) { total += n }, func(int64, int64) { b.Fatal("unexpected binding") })
			}
			require.Equal(b, int64(b.N*active), total)
		})
	}
}
