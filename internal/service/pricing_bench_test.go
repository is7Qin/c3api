// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// 分组级价格覆盖（group price override）的 **BASE 基准**。
//
// 本文件在解析核新增任何覆盖层代码**之前**落地（规格 §8.1 基线测量流程第 1 步）：
// 它测的就是「特性未使用（无覆盖）」路径的等价体——同一个 `Service.ResolvePrices`、
// 同一份快照、同一个 BASE 解析核。S0（§0/§4.3 r4.5）要求成本面函数体与 BASE 逐字节
// 相同，因此本基准就是成本面零损耗的机械锚。
//
// 验收口径按 spec §8.1 r4.5：
//   - 主基准 `BenchmarkResolvePrices`（规格流程要求的观察项）；
//   - 分路径 `BenchmarkResolvePricesMissPath`（无变体命中）与
//     `BenchmarkResolvePricesVariantHit`（全局变体首中）各自对 BASE 求 A/B benchstat，
//     两条都必须 <3%（含噪声）。
//
// A/B 方法学（§8.1 步骤 2，P1 报告贴完整命令/原始输出）：A 侧 = BASE 树
// `97ba0569`（`git archive` 解包）+ **仅前移 HEAD 的测试夹具**（本文件；
// `pricing_test.go` 的 `testing.TB` 放宽在 97ba0569 已含，无需前移），无生产代码差异；
// B 侧 = 被测 HEAD 树；交替二进制 + warmup + `GOMAXPROCS=1` + n≥10 + benchstat。
//
// 数据形态固定（不随 seed 变化）：
//   - bench-base：token 模式基底（input/output/cache_read），全局变体条件不命中
//     ⇒ 纯基底路径（**0 分配**，机器门见 TestResolvePricesNoOverrideAllocs）；
//   - bench-variant：token 模式基底 + 两条全局变体（seq=1 tier 不命中、seq=2 无
//     条件命中并 set_output）⇒ 首中即停的变体路径（set_* 按定义新指针分配，
//     属于现状行为，不参与 0 分配断言）。
//
// 时间固定注入（仓库纪律：不用 time.Now 造不确定输入），tier 取 auto。
func benchmarkResolvePricesAt() time.Time {
	return time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
}

// newPricingBenchSvc 构造带固定价格夹具的 Service（fakeStore + ReloadPricingCtx，
// 与 newPricingSvc 同一入口；首参 testing.TB 以同时服务 benchmark）。
func newPricingBenchSvc(tb testing.TB) *Service {
	tb.Helper()
	fs := newFakeStore()
	ctx := context.Background()
	_, err := fs.UpsertPriceEntriesFromLiteLLM(ctx, []*domain.PriceEntry{
		{
			Model: "bench-base", Mode: domain.PriceModeToken,
			InputPerM: new(int64(100000)), OutputPerM: new(int64(200000)),
			CacheReadPerM: new(int64(50000)),
			Source:        domain.PricingSourceManual,
		},
		{
			Model: "bench-variant", Mode: domain.PriceModeToken,
			InputPerM: new(int64(100000)), OutputPerM: new(int64(200000)),
			Source: domain.PricingSourceManual,
		},
	})
	require.NoError(tb, err)
	// bench-base 的变体**条件不命中**：保证这条路径与「无覆盖」解析核完全同形且 0 分配。
	_, err = fs.ReplacePriceVariants(ctx, "bench-base", []*domain.PriceVariant{
		{Model: "bench-base", Seq: 1, ServiceTier: new("priority"), SetInputPerM: new(int64(150000))},
	})
	require.NoError(tb, err)
	// bench-variant：首条不命中、第二条无条件命中（模拟线上 priority/flex 之外的兜底变体）。
	_, err = fs.ReplacePriceVariants(ctx, "bench-variant", []*domain.PriceVariant{
		{Model: "bench-variant", Seq: 1, ServiceTier: new("priority"), SetInputPerM: new(int64(150000))},
		{Model: "bench-variant", Seq: 2, SetOutputPerM: new(int64(250000))},
	})
	require.NoError(tb, err)
	return newPricingSvc(tb, fs)
}

// TestResolvePricesNoOverrideAllocs 是「特性未使用 ⇒ 热路径 0 分配」的机器门
// （规格 §8.1 / 验收 A5 基线部分）：无覆盖快照 + 无变体命中时，解析核只做指针
// 复制，`AllocsPerRun` 必须是 0。改动 BASE 解析核路径后一旦变红，就是新增了热路径分配。
func TestResolvePricesNoOverrideAllocs(t *testing.T) {
	svc := newPricingBenchSvc(t)
	at := benchmarkResolvePricesAt()

	rp, ok := svc.ResolvePrices("bench-base", 0, "auto", at)
	require.True(t, ok, "基底必须可解析")
	require.Equal(t, int64(100000), *rp.InputPerM)
	require.Nil(t, rp.VariantSeq, "bench-base 的变体条件不命中 ⇒ 不记录 VariantSeq")

	const runs = 100
	allocs := testing.AllocsPerRun(runs, func() {
		_, _ = svc.ResolvePrices("bench-base", 0, "auto", at)
	})
	require.Zero(t, allocs, "无覆盖 + 无变体命中的 ResolvePrices 必须 0 分配（实测 %v）", allocs)
}

// BenchmarkResolvePrices 是 BASE 基线数字（规格 §8.1 基线测量流程第 1 步）。
// 每轮解析两个模型（基底路径 + 变体首中路径）——ns/op 是**两次解析**的合计，
// P2 复测必须沿用同一夹具与同一调用次数，否则数字不可比。
func BenchmarkResolvePrices(b *testing.B) {
	svc := newPricingBenchSvc(b)
	at := benchmarkResolvePricesAt()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := svc.ResolvePrices("bench-base", 0, "auto", at); !ok {
			b.Fatal("bench-base: unexpected no-price")
		}
		if _, ok := svc.ResolvePrices("bench-variant", 0, "auto", at); !ok {
			b.Fatal("bench-variant: unexpected no-price")
		}
	}
}

// BenchmarkResolvePricesMissPath 把混合基准的「基底路径」单独量出来：这是绝大多数
// 模型的形态（无变体命中），也是「特性未使用 ⇒ 热路径零变化」的主判据——S0 下成本面
// 就是 BASE 原体（0 新增指令），本基准对 BASE 的 A/B 必须 <3%（噪声级、0 分配）。
func BenchmarkResolvePricesMissPath(b *testing.B) {
	svc := newPricingBenchSvc(b)
	at := benchmarkResolvePricesAt()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := svc.ResolvePrices("bench-base", 0, "auto", at); !ok {
			b.Fatal("bench-base: unexpected no-price")
		}
	}
}

// BenchmarkResolvePricesVariantHit 是「全局变体首中」路径：S0 下该路径同样完全走
// BASE 内联实现（基底字面量 + 首中循环 + mult/set 内联），本基准对 BASE 的 A/B 必须
// <3%（噪声级），用于证明覆盖层代码没有渗入成本面。
func BenchmarkResolvePricesVariantHit(b *testing.B) {
	svc := newPricingBenchSvc(b)
	at := benchmarkResolvePricesAt()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := svc.ResolvePrices("bench-variant", 0, "auto", at); !ok {
			b.Fatal("bench-variant: unexpected no-price")
		}
	}
}
