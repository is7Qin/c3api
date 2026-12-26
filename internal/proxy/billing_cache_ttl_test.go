// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 缓存写 TTL 计费与快照（spec 2026-12-01-cache-ttl-billing §6.1 #14–#16）：
// 全部走真实 applyBilling / 纯 helper，不重写算式。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// cacheTTLTestLog 造一条待计费行（token 分量置 0，只让缓存写分量参与）。
func cacheTTLTestLog(cc, cc1h int64) *domain.UsageLog {
	return &domain.UsageLog{
		RequestID: "r1", GroupID: 10, UserID: 1,
		Model: "gpt-4o", Format: domain.FormatAnthropic,
		StatusCode: 200, ErrorType: domain.ErrNone,
		CacheCreationTokens: cc, CacheCreation1hTokens: cc1h,
	}
}

// cacheTTLTestProxy 只装计费钩子的 Proxy（固定 ResolvedPrices 快照解析器）。
func cacheTTLTestProxy(t *testing.T, rp domain.ResolvedPrices) *Proxy {
	t.Helper()
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	return &Proxy{bill: &BillingHooks{Resolver: fixedToolPrices{"gpt-4o": rp}, Balances: bal}}
}

// #14 纯 helper：混合 TTL 均价 + 1h 单价；纯 5m 行旧别名（指针恒等）；
// AllocsPerRun 只钉纯 5m 分支 == 0（混合分支受内联/逃逸影响，不做精确断言）。
func TestCacheWriteSnapshotHelper(t *testing.T) {
	w5, w1 := int64(375_000), int64(600_000)
	rp := domain.ResolvedPrices{CacheWritePerM: &w5, CacheWrite1hPerM: &w1}

	// 混合均价（§6.3 算例）：(200×375000 + 300×600000 + 250)/500 = 510000。
	p5, p1 := snapshotCacheWritePrices(rp, 500, 300)
	require.NotNil(t, p5)
	require.Equal(t, int64(510_000), *p5, "生效均价 = 加权均价（int 除法）")
	require.NotNil(t, p1)
	require.Equal(t, w1, *p1, "1h 列 = 价表 1h 单价原值（未打折）")

	// 纯 1h（cc==cc1h）：均价 = 1h 价。
	p5, _ = snapshotCacheWritePrices(rp, 300, 300)
	require.NotNil(t, p5)
	require.Equal(t, int64(600_000), *p5)

	// 纯 5m 行：指针别名零分配（指针恒等——不是值相等）。
	var sink5, sink1 *int64
	allocs := testing.AllocsPerRun(100, func() { sink5, sink1 = snapshotCacheWritePrices(rp, 500, 0) })
	require.Zero(t, allocs, "纯 5m 分支必须零分配（R3.5）")
	require.True(t, sink5 == rp.CacheWritePerM, "纯 5m 行快照 = CacheWritePerM 指针别名")
	require.Nil(t, sink1, "纯 5m 行 1h 列 NULL（本行无 1h 用量）")

	// 无缓存写：双 NULL。
	sink5, sink1 = snapshotCacheWritePrices(rp, 0, 0)
	require.Nil(t, sink5)
	require.Nil(t, sink1)

	// 1h 价 nil 的混合行：均价按 5m 回退；1h 列 NULL（成本已回退）。
	no1h := domain.ResolvedPrices{CacheWritePerM: &w5}
	p5, p1 = snapshotCacheWritePrices(no1h, 500, 300)
	require.NotNil(t, p5)
	require.Equal(t, int64(375_000), *p5, "1h 价 nil → 回退 5m（生效均价 = 5m 价）")
	require.Nil(t, p1, "1h 列 NULL（未发布 1h 价，成本已回退）")

	// 两价皆 nil：双 NULL（无价 ≠ 免费，不伪造 &0）。
	p5, p1 = snapshotCacheWritePrices(domain.ResolvedPrices{}, 500, 300)
	require.Nil(t, p5)
	require.Nil(t, p1)

	// 手工 1h 显式 0：1h 列落 0（非 NULL），均价含免费 1h 分量。
	zero1h := int64(0)
	free1h := domain.ResolvedPrices{CacheWritePerM: &w5, CacheWrite1hPerM: &zero1h}
	p5, p1 = snapshotCacheWritePrices(free1h, 500, 300)
	require.NotNil(t, p5)
	require.Equal(t, int64(150_000), *p5, "(200×375000 + 0 + 250)/500 = 150000")
	require.NotNil(t, p1)
	require.Zero(t, *p1, "显式免费必须落 0（可判别于 NULL）")
}

// #15 快照 NULL/非 NULL 契约（R3.5）：两价皆 nil + cc1h>0 → 双 NULL；
// 仅 5m 有价 → 均价非 nil、1h 快照 NULL；纯 5m 行 1h 列 NULL。
func TestApplyBillingCacheTTLNoPrice(t *testing.T) {
	// ① 两价皆 nil（成本 0）→ 双 NULL，不伪造 &0。
	p := cacheTTLTestProxy(t, domain.ResolvedPrices{})
	l := cacheTTLTestLog(500, 300)
	p.applyBilling(t.Context(), l, 0, nil)
	require.Nil(t, l.PriceCacheCreationMillis, "无价 ⇒ 均价 NULL")
	require.Nil(t, l.PriceCacheCreation1hMillis, "无价 ⇒ 1h 列 NULL")
	require.Zero(t, l.Cost, "两价皆 nil → 缓存写成本 0")

	// ② 仅 5m 有价 + 1h 用量：1h 回退 5m 计成本，但 1h 列仍 NULL（未发布）。
	w5 := int64(375_000)
	p = cacheTTLTestProxy(t, domain.ResolvedPrices{CacheWritePerM: &w5})
	l = cacheTTLTestLog(500, 300)
	p.applyBilling(t.Context(), l, 0, nil)
	require.NotNil(t, l.PriceCacheCreationMillis)
	require.Equal(t, int64(375_000), *l.PriceCacheCreationMillis)
	require.Nil(t, l.PriceCacheCreation1hMillis, "1h 价 nil → 1h 列 NULL（成本已回退 5m）")
	require.Equal(t, int64(188), l.Cost, "500 tokens × 375000 毫分/1M = 187.5 → 一次取整 188")

	// ③ 纯 5m 行（无 1h 用量）：均价 = 5m 指针别名，1h 列 NULL。
	l = cacheTTLTestLog(500, 0)
	p.applyBilling(t.Context(), l, 0, nil)
	require.True(t, l.PriceCacheCreationMillis == (&w5), "纯 5m 行均价 = CacheWritePerM 指针别名")
	require.Nil(t, l.PriceCacheCreation1hMillis, "无 1h 用量 ⇒ 1h 列 NULL")

	// ④ 价表 1h 显式 0（手工免费）：1h 列落 0、均价 5m 部分照价。
	zero1h := int64(0)
	p = cacheTTLTestProxy(t, domain.ResolvedPrices{CacheWritePerM: &w5, CacheWrite1hPerM: &zero1h})
	l = cacheTTLTestLog(500, 300)
	p.applyBilling(t.Context(), l, 0, nil)
	require.NotNil(t, l.PriceCacheCreation1hMillis)
	require.Zero(t, *l.PriceCacheCreation1hMillis)
	require.NotNil(t, l.PriceCacheCreationMillis)
	require.Equal(t, int64(150_000), *l.PriceCacheCreationMillis)
	require.Equal(t, int64(75), l.Cost, "(200×375000 + 0)/1e6 = 75")
}

// #16 中间乘积超过 int64 不截断；只有成本本身不可表示时才放弃扣费，均价仍然可审计。
func TestApplyBillingCacheTTLOverflow(t *testing.T) {
	w5, w1 := int64(375_000), int64(600_000)
	p := cacheTTLTestProxy(t, domain.ResolvedPrices{CacheWritePerM: &w5, CacheWrite1hPerM: &w1})

	const big = int64(1) << 62
	l := cacheTTLTestLog(big, big/2)
	p.applyBilling(t.Context(), l, 0, nil)
	// 两种 TTL 各半 ⇒ 均价 487500；成本 = round(2^62 × 39/80)。
	require.Equal(t, int64(2_248_196_933_983_351_603), l.Cost)
	require.Equal(t, l.Cost, l.RawCost)
	require.NotNil(t, l.PriceCacheCreationMillis)
	require.Equal(t, int64(487_500), *l.PriceCacheCreationMillis)
	require.NotNil(t, l.PriceCacheCreation1hMillis)
	require.Equal(t, w1, *l.PriceCacheCreation1hMillis, "1h 单位价快照不受 token 规模影响")

	// 2^123 / 1e6 超过 int64，但均价仍应恰等于两种 TTL 相同的单价。
	huge := int64(1) << 61
	p = cacheTTLTestProxy(t, domain.ResolvedPrices{CacheWritePerM: &huge, CacheWrite1hPerM: &huge})
	l = cacheTTLTestLog(big, big/2)
	p.applyBilling(t.Context(), l, 0, nil)
	require.Zero(t, l.Cost)
	require.Zero(t, l.RawCost)
	require.Equal(t, "price_overflow", l.BillingTier)
	require.Equal(t, big, l.CacheCreationTokens)
	require.NotNil(t, l.PriceCacheCreationMillis)
	require.Equal(t, huge, *l.PriceCacheCreationMillis)
	require.NotNil(t, l.PriceCacheCreation1hMillis)
	require.Equal(t, huge, *l.PriceCacheCreation1hMillis, "1h 单价快照原值")
}
