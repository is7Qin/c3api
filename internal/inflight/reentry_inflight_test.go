// SPDX-License-Identifier: AGPL-3.0-or-later

package inflight

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestReentryInflightReport(t *testing.T) {
	const id = math.MaxInt64
	calls := 0
	raw, ok := encode(testSource([2]int64{7, 3}), func(account, binding func(int64, int64)) bool {
		calls++
		binding(7, 4)
		account(7, 5)
		binding(id, id)
		return true
	})
	require.Equal(t, 1, calls)
	require.True(t, ok)
	require.Equal(t, []byte{7, 3, 0, 2, 7, 4, 1, 7, 5}, raw[:9])
	u, a, b, ok := decode(string(raw))
	require.True(t, ok)
	require.Equal(t, map[int64]int64{7: 3}, u)
	require.Equal(t, map[int64]int64{7: 5}, a)
	require.Equal(t, map[int64]int64{7: 4, id: id}, b)

	const prefix = "\x07\x01\x00\x02\x07\x04\x01\x07\x05"
	overflow := strings.Repeat("\x80", 9) + "\x01"
	for _, tail := range []string{
		"\x03\x01\x01\x00", "\x02\x07\x01\x00", "\x01\x07\x01\x00", // unknown tag or same-space duplicate
		"\x02\x00\x01\x00", "\x02\x01\x00\x00", "\x02\x81\x00\x01\x00", "\x02\x01\x81\x00\x00",
		"\x02" + overflow + "\x01\x00", "\x02\x01" + overflow + "\x00", "\x02", "\x02\x01", "", "\x00\x00",
	} {
		u, a, b, ok := decode(prefix + tail)
		require.False(t, ok)
		require.Nil(t, u)
		require.Nil(t, a)
		require.Nil(t, b)
	}
	for _, pair := range [][2]int64{{0, 1}, {-1, 1}, {1, 0}, {1, -1}} {
		raw, ok := encode(testSource(), func(_, bind func(int64, int64)) bool { return testSource(pair)(bind) })
		require.False(t, ok)
		require.Nil(t, raw)
	}
}

func TestReentryInflightReportBoundary(t *testing.T) {
	const limit = 4 << 20
	for extra := range 2 {
		raw, ok := encode(testSource(), func(_, bind func(int64, int64)) bool {
			for i := range int64((limit - 2) / 19) {
				bind(math.MaxInt64-i, math.MaxInt64)
			}
			bind(1<<(21+7*extra), math.MaxInt64) // 14 or 15 bytes, including tag
			return true
		})
		require.Equal(t, extra == 0, ok)
		if ok {
			require.Len(t, raw, limit)
			_, _, b, valid := decode(string(raw))
			require.True(t, valid)
			require.Len(t, b, (limit-2)/19+1)
		} else {
			require.Nil(t, raw)
		}
	}
}

func TestReentryInflightObserver(t *testing.T) {
	mr, rdb := testRedis(t)
	ctx := t.Context()
	const high = math.MaxInt64
	now := time.Date(2026, 8, 2, 12, 0, 0, 0, time.UTC)
	o := testReader(rdb, "a", "b")
	o.now = func() time.Time { return now }
	publish := func(src string, plain, bound int64) {
		New(rdb, src, testSource([2]int64{high, 1}), func(account, binding func(int64, int64)) bool {
			if plain > 0 {
				account(high, plain)
			}
			if bound > 0 {
				binding(high, bound)
			}
			return true
		}, nil, nil).publish(ctx)
	}
	read := func(status domain.InflightStatus, users, plain, bound int64) {
		t.Helper()
		now = now.Add(2 * time.Second)
		s := o.Read(ctx)
		require.Equal(t, status, s.Status())
		require.Equal(t, users, userCounts(s)[high])
		require.Equal(t, plain+bound, s.AccountTotal())
		require.Equal(t, bound > 0, s.HasBindings())
		n, ok := s.BindingCount(high)
		require.Equal(t, bound, n)
		require.Equal(t, bound > 0 || status == domain.InflightComplete, ok)
		n, ok = s.AccountCount(high)
		require.Equal(t, plain, n)
		require.Equal(t, plain > 0 || status == domain.InflightComplete, ok)
	}
	const legacy = "c3api:inflight:v1:b"
	require.NoError(t, mr.Set(legacy, "\x01\x02\x00\x01\x04\x00"))
	publish("a", 0, 2)
	read(domain.InflightPartial, 1, 0, 2)
	publish("b", 7, 3)
	require.True(t, mr.Exists(legacy))
	require.EqualValues(t, 2, o.Read(ctx).AccountTotal(), "same cached generation")
	read(domain.InflightComplete, 2, 7, 5)
	require.NoError(t, mr.Set(reportKey("b"), "\x07\x01\x00\x02\x07\x04\x03\x00"))
	read(domain.InflightPartial, 1, 0, 2)
	publish("a", 0, high)
	for _, counts := range [][2]int64{{1, 0}, {0, 1}} {
		publish("b", counts[0], counts[1])
		read(domain.InflightUnavailable, 0, 0, 0)
	}
	publish("a", high, 1)
	publish("b", 0, 0)
	read(domain.InflightUnavailable, 0, 0, 0)
	publish("a", 0, 0)
	read(domain.InflightComplete, 2, 0, 0)
}
