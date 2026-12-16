// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// 分 TTL 缓存写成本纯函数（spec 2026-12-01-cache-ttl-billing §6.1 #10–#13 /
// R3.1–R3.3）。
//
// 基准价：Claude Sonnet 4.5 示例（input $3/M → 300000 毫分/1M；5m 写 ×1.25 =
// 375000；1h 写 ×2 = 600000）。

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// cacheTTLPrices 基准价（in/out/read 置 0，只让缓存写分量参与，算式更可读）。
func cacheTTLPrices(w5, w1 int64) domain.ResolvedPrices {
	return domain.ResolvedPrices{
		InputPerM:        new(int64(0)),
		OutputPerM:       new(int64(0)),
		CacheReadPerM:    new(int64(0)),
		CacheWritePerM:   &w5,
		CacheWrite1hPerM: &w1,
	}
}

// #10 分价基础：5m 与 1h 各按自己的单价；unattributed（total−Σdetail）按 5m。
func TestCostFromResolvedCacheTTL(t *testing.T) {
	rp := cacheTTLPrices(375_000, 600_000)

	// 200×375000 + 300×600000 = 255,000,000 → /1e6 = 255 毫分。
	cost, ok := CostFromResolvedCacheTTL(rp, 0, 0, 0, 200, 300)
	require.True(t, ok)
	require.Equal(t, int64(255), cost)

	// unattributed 正向例（F2）：扁平 total=700、1h=300 ⇒ cc5m=400（含 200 的
	// 5m 明细 + 200 unattributed），全部按 5m 价：
	// (400×375000 + 300×600000)/1e6 = (150e6 + 180e6)/1e6 = 330 毫分。
	cost, ok = CostFromResolvedCacheTTL(rp, 0, 0, 0, 400, 300)
	require.True(t, ok)
	require.Equal(t, int64(330), cost)

	// 畸形例（M5）：Σdetail>total 时上游 total 已不可信，成本只认调用方给的
	// 拆分（cc5m 含 unattributed）——不回头重算、不吞 5m 明细。
	cost, ok = CostFromResolvedCacheTTL(rp, 0, 0, 0, 600, 0)
	require.True(t, ok)
	require.Equal(t, int64(225), cost,
		"600×375000/1e6 = 225（total 缺失/明细大于 total 时 5m 分量照算）")
	cost, ok = CostFromResolvedCacheTTL(rp, 0, 0, 0, 0, 0)
	require.True(t, ok)
	require.Equal(t, int64(0), cost)
}

// #11 全局只取整一次：1 token@500000 + 1 token@500000 → 1 毫分（逐分量 half-up
// 会得 2）。
func TestCostFromResolvedCacheTTLOnceRounding(t *testing.T) {
	w := int64(500_000)
	rp := domain.ResolvedPrices{CacheWritePerM: &w}
	cost, ok := CostFromResolvedCacheTTL(rp, 0, 0, 0, 1, 1)
	require.True(t, ok)
	require.Equal(t, int64(1), cost,
		"(500000+500000+500000)/1e6 一次取整 = 1")

	// 纯 1h 价 + 1 token 同理（另一分量、同一末次取整）。
	w1 := int64(500_000)
	rp = domain.ResolvedPrices{CacheWrite1hPerM: &w1}
	cost, ok = CostFromResolvedCacheTTL(rp, 0, 0, 0, 0, 1)
	require.True(t, ok)
	require.Equal(t, int64(1), cost)
}

// #12 1h 价回退（R3.2 / I7 语义判别）：
//   - nil（LiteLLM 未发布/同步 0/负 → cacheCost nil）→ 5m 价（收费，不是免费）；
//   - 非 nil 0（手工显式免费）→ 不回退，1h 分量 0；
//   - 两价皆 nil → 0（无价）。
func TestCostFromResolvedCacheTTLFallback(t *testing.T) {
	w5 := int64(375_000)
	no1h := domain.ResolvedPrices{CacheWritePerM: &w5}
	// 1000×375000/1e6 = 375：1h 价缺失时按 5m 收费（LiteLLM 同款回退）。
	cost, ok := CostFromResolvedCacheTTL(no1h, 0, 0, 0, 0, 1000)
	require.True(t, ok)
	require.Equal(t, int64(375), cost,
		"1h 价 nil → 回退 5m（收费，不是免费）")

	zero1h := int64(0)
	manualFree := domain.ResolvedPrices{CacheWritePerM: &w5, CacheWrite1hPerM: &zero1h}
	cost, ok = CostFromResolvedCacheTTL(manualFree, 0, 0, 0, 0, 1000)
	require.True(t, ok)
	require.Equal(t, int64(0), cost,
		"手工 0 = 显式免费，不得回退 5m")
	cost, ok = CostFromResolvedCacheTTL(manualFree, 0, 0, 0, 1000, 1000)
	require.True(t, ok)
	require.Equal(t, int64(375), cost,
		"混合：5m 部分照价、1h 部分免费")

	// 两价皆 nil → 0（不伪造成本）。
	cost, ok = CostFromResolvedCacheTTL(domain.ResolvedPrices{}, 0, 0, 0, 0, 1000)
	require.True(t, ok)
	require.Equal(t, int64(0), cost)
	// 仅 1h 有价：按 1h 价收。
	w1 := int64(600_000)
	only1h := domain.ResolvedPrices{CacheWrite1hPerM: &w1}
	cost, ok = CostFromResolvedCacheTTL(only1h, 0, 0, 0, 0, 1000)
	require.True(t, ok)
	require.Equal(t, int64(600), cost)
}

// #13 单侧 gold：cc1h=0 时对 **BASE 常量金标准** 复跑（不再与已删的无 TTL 入口自比）。
func TestCostFromResolvedZeroOneHourBaseGold(t *testing.T) {
	in, out, cr, cw := int64(1e7), int64(2e7), int64(1e6), int64(3e6)
	rp := domain.ResolvedPrices{InputPerM: &in, OutputPerM: &out, CacheReadPerM: &cr, CacheWritePerM: &cw}
	// BASE gold：gross input 100 = uncached 0 + cache_read 40 + cache_write 60
	// → 0×1e7 + 10×2e7 + 40×1e6 + 60×3e6 = 420,000,000 毫分 / 1e6 = 420。
	cost, ok := CostFromResolvedCacheTTL(rp, 0, 10, 40, 60, 0)
	require.True(t, ok)
	require.Equal(t, int64(420), cost,
		"cc1h=0 时对 BASE 金标准逐值相等")
	require.NotEqual(t, int64(1420), cost,
		"缓存不得再按 input 价计费")

	// 含 1h 价但 cc1h=0：1h 分量不得参与（显式 0 传参）。
	w1 := int64(600_000)
	rpWith1h := rp
	rpWith1h.CacheWrite1hPerM = &w1
	cost, ok = CostFromResolvedCacheTTL(rpWith1h, 0, 10, 40, 60, 0)
	require.True(t, ok)
	require.Equal(t, int64(420), cost,
		"含 1h 价时 cc1h=0 仍按 5m 分量计")
	cost, ok = CostFromResolvedCacheTTL(rpWith1h, 0, 10, 40, 30, 30)
	require.True(t, ok)
	require.Equal(t, int64(348), cost,
		"1h 分量按 1h 价：2e8+4e7+90e6+18e6 = 3.48e8 毫分 → 348")
}
