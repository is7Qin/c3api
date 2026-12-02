// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

// 1h 缓存写价的相等性（spec 2026-12-01-cache-ttl-billing R2.6 / §6.1 #18，I9）：
// EqualResolvedPrices 是「价格快照重建 → 编译道重编译」的**唯一**变更检测清单
// （service 侧委托 maps.EqualFunc，不新建第二份）。漏加 CacheWrite1hPerM 的后果：
// 只改 1h 价的同步不会触发重编译，已编译路由永久持有旧价——静默错价。
//
// 用例形态：逐字段表驱动（8 个既有价格分量 + 1h + VariantSeq/Provider/Mode 各
// 变异一次都必须判「变了」），再加 1h 的 nil/值/0 三态。

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// cacheTTLBaseResolved 返回一个全部字段有值的 ResolvedPrices 基准。
func cacheTTLBaseResolved() domain.ResolvedPrices {
	return domain.ResolvedPrices{
		Mode:             domain.PriceModeToken,
		InputPerM:        int64Ptr(300_000),
		OutputPerM:       int64Ptr(1_500_000),
		CacheReadPerM:    int64Ptr(30_000),
		CacheWritePerM:   int64Ptr(375_000),
		CacheWrite1hPerM: int64Ptr(600_000),
		PricePerCall:     int64Ptr(1_000),
		ImgInTokPerM:     int64Ptr(11_000),
		ImgOutTokPerM:    int64Ptr(22_000),
		PricePerImage:    int64Ptr(33_000),
		VariantSeq:       intPtr(3),
		Provider:         strPtr("anthropic"),
	}
}

func TestEqualResolvedPricesCacheWrite1h(t *testing.T) {
	// 同值 → 相等（全字段）。
	require.True(t, EqualResolvedPrices(cacheTTLBaseResolved(), cacheTTLBaseResolved()))

	// 逐字段变异表：每个字段单独改值都必须判「变了」——这是「新增字段不漏比较」的
	// 机械锁（表里没有的字段 = 评审漏项）。
	mutations := map[string]func(p *domain.ResolvedPrices){
		"InputPerM":        func(p *domain.ResolvedPrices) { p.InputPerM = int64Ptr(1) },
		"OutputPerM":       func(p *domain.ResolvedPrices) { p.OutputPerM = int64Ptr(1) },
		"CacheReadPerM":    func(p *domain.ResolvedPrices) { p.CacheReadPerM = int64Ptr(1) },
		"CacheWritePerM":   func(p *domain.ResolvedPrices) { p.CacheWritePerM = int64Ptr(1) },
		"CacheWrite1hPerM": func(p *domain.ResolvedPrices) { p.CacheWrite1hPerM = int64Ptr(1) },
		"PricePerCall":     func(p *domain.ResolvedPrices) { p.PricePerCall = int64Ptr(1) },
		"ImgInTokPerM":     func(p *domain.ResolvedPrices) { p.ImgInTokPerM = int64Ptr(1) },
		"ImgOutTokPerM":    func(p *domain.ResolvedPrices) { p.ImgOutTokPerM = int64Ptr(1) },
		"PricePerImage":    func(p *domain.ResolvedPrices) { p.PricePerImage = int64Ptr(1) },
		"VariantSeq":       func(p *domain.ResolvedPrices) { p.VariantSeq = intPtr(4) },
		"Provider":         func(p *domain.ResolvedPrices) { p.Provider = strPtr("openai") },
		"Mode":             func(p *domain.ResolvedPrices) { p.Mode = domain.PriceModeCall },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			mod := cacheTTLBaseResolved()
			mutate(&mod)
			require.False(t, EqualResolvedPrices(cacheTTLBaseResolved(), mod), "只改 %s 必须判「变了」", name)
			require.False(t, EqualResolvedPrices(mod, cacheTTLBaseResolved()), "比较必须对称（%s）", name)
		})
	}

	// 1h 三态：nil↔nil 相等；nil↔0 与 0↔正值都判「变了」（nil = 未发布回退 5m，
	// 0 = 显式免费——两者计费结果不同，必须触发重编译）。
	t.Run("nil semantics", func(t *testing.T) {
		a := cacheTTLBaseResolved()
		b := cacheTTLBaseResolved()
		a.CacheWrite1hPerM = nil
		b.CacheWrite1hPerM = nil
		require.True(t, EqualResolvedPrices(a, b), "nil↔nil 相等")

		zero := cacheTTLBaseResolved()
		zero.CacheWrite1hPerM = int64Ptr(0)
		require.False(t, EqualResolvedPrices(a, zero), "nil↔0 必须判变了（免费 vs 回退 5m）")

		pos := cacheTTLBaseResolved() // 600000
		require.False(t, EqualResolvedPrices(zero, pos), "0↔600000 必须判变了")
	})

	// 只改 1h 的「其它字段全等」正向用例（I9 核心）：显式构造两份仅 1h 不同。
	t.Run("only 1h differs", func(t *testing.T) {
		old := cacheTTLBaseResolved()
		next := cacheTTLBaseResolved()
		next.CacheWrite1hPerM = int64Ptr(900_000)
		require.False(t, EqualResolvedPrices(old, next))
	})
}
