// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// pricing_bench_novar_test.go：S1 性能增强（spec group-price-override §16.1）的
// **A/B 可移植基准**。
//
// 本文件刻意只依赖 BASE 已存在的测试设施（`newFakeStore` / `newPricingSvc` /
// `Service.ResolvePrices`），因此可以整体前移进 A 侧（`git archive 2ebfa2d6`）树
// 编译——A 侧与 B 侧唯一差异 = 生产代码，基准夹具/调用次数完全一致。
//
// 判据（§16.1）：`BenchmarkResolvePricesMissPathNoVariant` A/B **≤ −10% 且
// p<0.05**；未达标 → revert S1 commit 保留 S0。
//
// 数据形态固定：单个无全局变体模型（无变体 ⇒ 预计算与 tier/tokens/at 无关），
// 时间固定注入。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// benchmarkNoVariantAt 固定注入时间（与 pricing_bench_test.go 的基准同一时刻）。
func benchmarkNoVariantAt() time.Time {
	return time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
}

// newPricingBenchNoVariantSvc 单个无变体模型的基准夹具（S1 A/B 两侧共用）。
func newPricingBenchNoVariantSvc(tb testing.TB) *Service {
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
	return newPricingSvc(tb, fs)
}

// BenchmarkResolvePricesMissPathNoVariant 是 S1 的主判据（§16.1）：无变体模型
// 的基底解析路径。BASE 是 entries+variants 双 map 探测 + 结构体字面量 + 空变体
// 循环；S1 是 models 一次探测直接返回装载期预计算值（且跳过 tz 归一）。
func BenchmarkResolvePricesMissPathNoVariant(b *testing.B) {
	svc := newPricingBenchNoVariantSvc(b)
	at := benchmarkNoVariantAt()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := svc.ResolvePrices("bench-novar", 0, "auto", at); !ok {
			b.Fatal("bench-novar: unexpected no-price")
		}
	}
}
