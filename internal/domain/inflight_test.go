// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestInflightSnapshot(t *testing.T) {
	require.Equal(t, InflightStatus("complete"), InflightComplete)
	require.Equal(t, InflightStatus("partial"), InflightPartial)
	require.Equal(t, InflightStatus("unavailable"), InflightUnavailable)
	until := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	var zero InflightSnapshot
	require.False(t, zero.FreshAt(until))
	require.Equal(t, InflightUnavailable, zero.Status())
	require.Zero(t, zero.Generation())
	n, ok := zero.AccountCount(7)
	require.Zero(t, n)
	require.False(t, ok)
	require.False(t, zero.HasBindings())
	for _, invalid := range []map[int64]int64{{0: 1}, {-1: 1}, {7: 0}, {7: -1}} {
		s := NewInflightSnapshot(41, until, InflightComplete, nil, map[int64]int64{7: 3}, invalid)
		require.Equal(t, InflightUnavailable, s.Status())
		require.False(t, s.HasBindings())
		require.Zero(t, s.AccountTotal())
	}

	for _, status := range []InflightStatus{InflightComplete, InflightPartial, InflightUnavailable} {
		s := NewInflightSnapshot(42, until, status, map[int64]int64{7: 10, 8: 12}, map[int64]int64{7: 3, 9: 2}, nil)
		require.True(t, s.FreshAt(until.Add(-time.Nanosecond)))
		require.False(t, s.FreshAt(until))
		require.Equal(t, uint64(42), s.Generation())
		require.Equal(t, status, s.Status())
		n, ok := s.AccountCount(8)
		require.Zero(t, n)
		require.Equal(t, status == InflightComplete, ok)
		n, ok = s.AccountCount(7)
		calls := 0
		s.RangeUsers(func(id, n int64) bool { calls++; return false })
		if status == InflightUnavailable {
			require.Zero(t, n)
			require.False(t, ok)
			require.Zero(t, s.AccountTotal())
			require.Zero(t, calls)
			continue
		}
		require.True(t, ok)
		require.Equal(t, int64(3), n)
		require.Equal(t, int64(5), s.AccountTotal())
		require.Equal(t, 1, calls, "yield 返回 false 必须停止")
	}
}
