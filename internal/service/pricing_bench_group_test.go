// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// pricing_bench_group_test.go：S2 性能增强（spec group-price-override §16.2）与
// 未启用售价面的基准（本文件依赖 `ResolvePricesForGroup`，只存在于被测 HEAD，
// 不进 A 侧树）。
//
// 判据（§16.2）：`BenchmarkResolvePricesGroupOverrideUnconditional` 的
// **AllocsPerRun==0 且 ns ≤ BASE 同模型基准 ±3%**（BASE 同模型基准 = A 侧
// `BenchmarkResolvePricesMissPathNoVariant` 的 bench-novar 数字，同一模型名/同一
// 快照形态，故 map 探测成本可比）；未达标 → revert S2（slot.resolved 恒 nil，走
// 条件层），功能不受影响。
//
// 数据形态固定：
//   - 组 7 对 bench-novar 配一条**无条件**规则（唯一规则）⇒ S2 情形 A 可预计算；
//   - 组 8 无覆盖 ⇒ 未启用/本组无覆盖的售价面快路（ResolvePricesForGroup 回落
//     resolveBase）。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// newPricingBenchGroupOverrideSvc 构造「无变体基底 + 组 7 无条件覆盖」夹具。
func newPricingBenchGroupOverrideSvc(tb testing.TB) *Service {
	tb.Helper()
	fs := newFakeStore()
	_, err := fs.UpsertPriceEntriesFromLiteLLM(context.Background(), []*domain.PriceEntry{
		{
			Model: "bench-novar", Mode: domain.PriceModeToken,
			InputPerM: new(int64(100000)), OutputPerM: new(int64(200000)),
			CacheReadPerM: new(int64(50000)), Provider: new("provider"),
			Source: domain.PricingSourceManual,
		},
	})
	require.NoError(tb, err)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{
		GroupID: 7, Model: "bench-novar",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(120000))}},
	})
	// 组 8 故意配另一个模型的覆盖（让 overrides map 非 nil，但不覆盖 bench-novar），
	// 量测「本组有覆盖但本模型无覆盖」的售价面快路。
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{
		GroupID: 8, Model: "bench-other",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(1))}},
	})
	return newPricingSvc(tb, fs)
}

// BenchmarkResolvePricesGroupOverrideUnconditional 是 S2 主判据：无条件首规则
// 覆盖装载期预计算 ⇒ 热路径 2 次 map 读、0 分配、0 内核。
func BenchmarkResolvePricesGroupOverrideUnconditional(b *testing.B) {
	svc := newPricingBenchGroupOverrideSvc(b)
	at := benchmarkNoVariantAt()

	// 机器门自检：预计算必须真的成立（否则基准测的是慢路径，数字没有意义）。
	snap := svc.priceSnapshot.Load()
	if snap == nil || snap.overrides[7]["bench-novar"] == nil ||
		snap.overrides[7]["bench-novar"].resolved == nil {
		b.Fatal("S2 precomputed slot missing: benchmark would measure the slow path")
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := svc.ResolvePricesForGroup(7, "bench-novar", 0, "auto", at); !ok {
			b.Fatal("bench-novar: unexpected no-price")
		}
	}
}

// BenchmarkResolvePricesForGroupNoOverride 未启用 / 本组本模型无覆盖的售价面表现
// （观察项：1 次 nil-map 读 / map miss + S1 快路）。
func BenchmarkResolvePricesForGroupNoOverride(b *testing.B) {
	svc := newPricingBenchGroupOverrideSvc(b)
	at := benchmarkNoVariantAt()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := svc.ResolvePricesForGroup(8, "bench-novar", 0, "auto", at); !ok {
			b.Fatal("bench-novar: unexpected no-price")
		}
	}
}

// BenchmarkResolvePricesGroupOverrideConditional 条件规则覆盖的观察项（未命中
// 0 分配；命中按 set_* 指针数分配）。
func BenchmarkResolvePricesGroupOverrideConditional(b *testing.B) {
	fs := newFakeStore()
	_, err := fs.UpsertPriceEntriesFromLiteLLM(context.Background(), []*domain.PriceEntry{
		{Model: "bench-cond", Mode: domain.PriceModeToken,
			InputPerM: new(int64(100000)), OutputPerM: new(int64(200000)),
			Source: domain.PricingSourceManual},
	})
	require.NoError(b, err)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{
		GroupID: 7, Model: "bench-cond",
		Rules: []*domain.PriceVariant{{Seq: 1, ServiceTier: new("priority"), SetInputPerM: new(int64(1))}},
	})
	svc := newPricingSvc(b, fs)
	at := benchmarkNoVariantAt()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := svc.ResolvePricesForGroup(7, "bench-cond", 0, "auto", at); !ok {
			b.Fatal("bench-cond: unexpected no-price")
		}
	}
}
