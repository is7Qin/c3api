// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// sinkSpendable 防止编译器把基准循环里的 SpendableOf 调用优化掉。
var sinkSpendable atomic.Int64

// BenchmarkSpendableOf 热路径判据的基准（spec wallet-spendable W7）：`SpendableOf`
// = 一次 map 读 + 两次 atomic load + 一次整数加 ⇒ **零分配**；与 `BalanceOf` 同形。
//   - hit：健康用户的常态路径（预检健康时只读它、不判倍率）；
//   - missing：快照缺失的安全侧 402 路径。
func BenchmarkSpendableOf(b *testing.B) {
	bal := NewBalances(fakeBalLoader{
		m:      map[int64]int64{7: 500_000},
		credit: map[int64]int64{7: 400_000},
	}, nil)
	if err := bal.Reload(context.Background()); err != nil {
		b.Fatal(err)
	}
	b.Run("hit", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		var n int64
		for i := 0; i < b.N; i++ {
			v, ok := bal.SpendableOf(7)
			if !ok {
				b.Fatal("快照条目缺失")
			}
			n += v
		}
		sinkSpendable.Store(n)
	})
	b.Run("missing", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		var n int64
		for i := 0; i < b.N; i++ {
			v, _ := bal.SpendableOf(8) // 缺失 ⇒ (0,false)
			n += v
		}
		sinkSpendable.Store(n)
	})
}

// TestSpendableOfZeroAlloc W7：热路径零新增分配——guardPipeline 每请求只读一次
// SpendableOf，预检与钳制共读它。
func TestSpendableOfZeroAlloc(t *testing.T) {
	bal := NewBalances(fakeBalLoader{
		m:      map[int64]int64{7: 500_000},
		credit: map[int64]int64{7: 400_000},
	}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		_, _ = bal.SpendableOf(7)
	}), "SpendableOf 命中路径必须零分配")
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		_, _ = bal.SpendableOf(8)
	}), "SpendableOf 缺失路径必须零分配")
}
