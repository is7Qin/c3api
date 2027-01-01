// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package inflight

import (
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func testSource(pairs ...[2]int64) Source {
	return func(emit func(id, n int64)) bool {
		for _, p := range pairs {
			emit(p[0], p[1])
		}
		return true
	}
}

func ordinary(source Source) AccountSource {
	return func(emit, _ func(int64, int64)) bool { return source(emit) }
}

func TestReport(t *testing.T) {
	require.Equal(t, "c3api:inflight:v2:node-a", reportKey("node-a"))
	empty := testSource()
	raw, ok := encode(empty, ordinary(empty))
	require.True(t, ok)
	require.Equal(t, []byte{0, 0}, raw)
	users, accounts, bindings, ok := decode(string(raw))
	require.True(t, ok)
	require.Empty(t, users)
	require.Empty(t, accounts)
	require.Empty(t, bindings)

	raw, ok = encode(testSource([2]int64{1, 2}, [2]int64{math.MaxInt64, math.MaxInt64}), ordinary(testSource([2]int64{1, 3})))
	require.True(t, ok)
	users, accounts, _, ok = decode(string(raw))
	require.True(t, ok)
	require.Equal(t, map[int64]int64{1: 2, math.MaxInt64: math.MaxInt64}, users)
	require.Equal(t, map[int64]int64{1: 3}, accounts)

	for _, pair := range [][2]int64{{0, 1}, {-1, 1}, {1, 0}, {1, -1}} {
		raw, ok := encode(testSource(pair), ordinary(empty))
		require.False(t, ok)
		require.Nil(t, raw)
	}
	overflow := strings.Repeat("\x80", 9) + "\x01" // 1 << 63
	for _, tc := range []struct{ name, wire string }{
		{"missing users", ""},
		{"missing accounts", "\x00"},
		{"duplicate user", "\x01\x01\x01\x02\x00\x00"},
		{"duplicate account", "\x00\x01\x01\x01\x01\x01\x02\x00"},
		{"id overflow", overflow + "\x01\x00\x00"},
		{"zero count", "\x01\x00\x00\x00"},
		{"count overflow", "\x01" + overflow + "\x00\x00"},
		{"truncated id", "\x01\x02\x00\x01\x81"},
		{"truncated count", "\x01\x02\x00\x01\x03\x81"},
		{"missing terminator", "\x01\x02\x00\x01\x03\x04"},
		{"overlong terminator", "\x00\x80\x00"},
		{"trailing bytes", "\x01\x02\x00\x01\x03\x04\x00\x00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, a, b, ok := decode(tc.wire)
			require.False(t, ok)
			require.Nil(t, u)
			require.Nil(t, a)
			require.Nil(t, b)
		})
	}
}

func TestReportByteBudget(t *testing.T) {
	const limit = 4 << 20
	// 18 字节的满宽对，余下 14 字节放一个 5+9 字节的对，再加两个结束符。
	full := func(emit func(id, n int64)) bool {
		for i := range int64((limit - 2) / 18) {
			emit(math.MaxInt64-i, math.MaxInt64)
		}
		emit(1<<28, math.MaxInt64)
		return true
	}
	raw, ok := encode(full, ordinary(testSource()))
	require.True(t, ok)
	require.Len(t, raw, limit)
	u, _, _, ok := decode(string(raw))
	require.True(t, ok)
	require.Len(t, u, (limit-2)/18+1)

	// 超限的值仍是完整的两段，不能靠坏尾校验碰巧拒绝。
	u, a, b, ok := decode(string(raw[:len(raw)-1]) + "\x01\x01\x01\x00")
	require.False(t, ok)
	require.Nil(t, u)
	require.Nil(t, a)
	require.Nil(t, b)
	raw, ok = encode(full, ordinary(testSource([2]int64{1, 1})))
	require.False(t, ok)
	require.Nil(t, raw)
}

func BenchmarkInFlightReport(b *testing.B) {
	const size = 50_000
	for _, active := range []int{50, size} {
		// 每域模拟 5 万个本机计数器；真实 map 和原子读另有来源基准。
		counts := make([]int64, size)
		for i := size / active; i <= size; i += size / active {
			counts[i-1] = 1
		}
		source := func(emit func(id, n int64)) bool {
			for i, n := range counts {
				if n > 0 {
					emit(int64(i+1), n)
				}
			}
			return true
		}
		resources := ordinary(source)
		raw, ok := encode(source, resources)
		require.True(b, ok)
		wire := string(raw)
		b.Run("encode/"+strconv.Itoa(active), func(b *testing.B) {
			for b.Loop() {
				encode(source, resources)
			}
			b.ReportMetric(float64(len(wire)), "bytes/report")
		})
		b.Run("decode/"+strconv.Itoa(active), func(b *testing.B) {
			var users, accounts map[int64]int64
			for b.Loop() {
				users, accounts, _, ok = decode(wire)
			}
			require.True(b, ok)
			require.Len(b, users, active)
			require.Len(b, accounts, active)
		})
	}
}
