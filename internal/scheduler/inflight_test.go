// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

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
		ok := s.RangeInFlightAccounts(func(id, n int64) { got = append(got, [2]int64{id, n}) })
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

func BenchmarkInFlightAccounts(b *testing.B) {
	const size = 50_000
	s := schedulerWithAccounts(b, size, domain.ModelMapping{})
	for _, active := range []int{50, size} {
		b.Run(strconv.Itoa(active), func(b *testing.B) {
			for id, a := range s.View().byIDReadOnly() {
				a.runtime.concurrency.Store(0)
				if id%int64(size/active) == 0 {
					a.runtime.concurrency.Store(1)
				}
			}
			var total int64
			for b.Loop() {
				s.RangeInFlightAccounts(func(_, n int64) { total += n })
			}
			require.Equal(b, int64(b.N*active), total)
		})
	}
}
