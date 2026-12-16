// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// pricing_group_test.go：分组级价格覆盖的 service 面验收（spec group-price-override
// §5.1–§5.3 / §8.1 / §16 / §12.1 service 行）：
//
//   - 快照三层装载 + S1 models 快表 / S2 slot.resolved 预计算（§16.1/§16.2）；
//   - 三个解析入口：ResolvePrices（成本面 S1 快路）与 ResolvePricesForGroup
//     （售价面：1 次 nil-map 读 + S2 命中 0 分配），以及同源的 PrecheckPricesForGroup；
//   - alloc 机器门（未启用/其他组/规则未命中 0；命中 k / mult=未覆盖的已定价字段数+k；
//     自立价 token=2 / call=1 / image=k）；
//   - parity：S1 快路 ≡ domain.ResolveEntryPrices；S2 预计算 ≡ 强制慢路径；
//   - 一次解析只读一份快照版本（AST 结构门 + nil 快照语义）；
//   - 语义（A6）：层序/字段继承/mult-on-top/mode 忽略/自立价/402；
//   - 隔离（A8）：成本面 ResolvePrices / ResolvedPricesByModel / frontierCost 不受
//     组覆盖影响。
//
// 测试纪律：只用 require、无 t.Parallel、无 time.Sleep（结构断言与纯内存夹具）。

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// gpAt 固定注入时间（仓库纪律：不用 time.Now 造不确定输入）。
func gpAt() time.Time { return time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC) }

// gpFake 构造基础价格夹具（无覆盖）：
//
//	gp-base      token in=100000 out=200000 cacheRead=50000（无变体 ⇒ S1 预计算）
//	gp-variant   token in=100000 out=200000 + 两条全局变体（首中 seq2 无条件 setOutput）
//	gp-call      call pricePerCall=1000（无变体）
//
// 覆盖夹具由各用例用 setGroupPriceOverride 追加。
func gpFake(tb testing.TB) *fakeStore {
	tb.Helper()
	fs := newFakeStore()
	ctx := context.Background()
	_, err := fs.UpsertPriceEntriesFromLiteLLM(ctx, []*domain.PriceEntry{
		{Model: "gp-base", Mode: domain.PriceModeToken,
			InputPerM: new(int64(100000)), OutputPerM: new(int64(200000)),
			CacheReadPerM: new(int64(50000)), Provider: new("p"),
			Source: domain.PricingSourceManual},
		{Model: "gp-variant", Mode: domain.PriceModeToken,
			InputPerM: new(int64(100000)), OutputPerM: new(int64(200000)),
			Provider: new("p"), Source: domain.PricingSourceManual},
		{Model: "gp-call", Mode: domain.PriceModeCall,
			PricePerCall: new(int64(1000)), Source: domain.PricingSourceManual},
	})
	require.NoError(tb, err)
	_, err = fs.ReplacePriceVariants(ctx, "gp-variant", []*domain.PriceVariant{
		{Model: "gp-variant", Seq: 1, ServiceTier: new("priority"), SetInputPerM: new(int64(150000))},
		{Model: "gp-variant", Seq: 2, SetOutputPerM: new(int64(250000))},
	})
	require.NoError(tb, err)
	return fs
}

// gpSvc 由 fake 构造 Service 并完成一次快照装载（TimeLocation 可注入）。
func gpSvc(tb testing.TB, fs *fakeStore, loc *time.Location) *Service {
	tb.Helper()
	svc := New(Deps{Store: fs, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes, TimeLocation: loc})
	require.NoError(tb, svc.ReloadPricingCtx(context.Background()))
	return svc
}

// gpReload 在 fake 上改夹具后重载快照。
func gpReload(tb testing.TB, svc *Service) {
	tb.Helper()
	require.NoError(tb, svc.ReloadPricingCtx(context.Background()))
}

// gpConditionalRule 构造一条条件规则（tier 匹配时命中）。
func gpConditionalRule(seq int, tier string) *domain.PriceVariant {
	return &domain.PriceVariant{Seq: seq, ServiceTier: new(tier), SetInputPerM: new(int64(123))}
}

func TestResolvedPricesByModelOverflow(t *testing.T) {
	fs := gpFake(t)
	fs.priceEntries["gp-base"].InputPerM = new(int64(math.MaxInt64))
	_, err := fs.ReplacePriceVariants(t.Context(), "gp-base", []*domain.PriceVariant{{Model: "gp-base", Seq: 1, MultBP: new(20000)}})
	require.NoError(t, err)
	svc := gpSvc(t, fs, nil)
	rp, ok := svc.ResolvePrices("gp-base", 0, "", gpAt())
	require.False(t, ok)
	require.True(t, rp.Overflow)
	prices := svc.ResolvedPricesByModel(gpAt())
	require.NotContains(t, prices, "gp-base", "a map entry would signal a known cost to the compiler")
	require.Contains(t, prices, "gp-call")
}

func TestGroupPriceOverflowNotCachedOrDisplayed(t *testing.T) {
	fs := gpFake(t)
	fs.priceEntries["gp-call"].PricePerCall = new(int64(math.MaxInt64))
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{
		GroupID: 7, Model: "gp-call", Rules: []*domain.PriceVariant{{MultBP: new(20000)}},
	})
	svc := gpSvc(t, fs, nil)
	rp, ok := svc.ResolvePricesForGroup(7, "gp-call", 0, "", gpAt())
	require.False(t, ok, "invalid S2 must neither look valid nor fall through to S1")
	require.True(t, rp.Overflow)
	require.Equal(t, domain.PriceOverflow, svc.PrecheckPricesForGroup(7, "gp-call", "", gpAt(), domain.FormatOpenAISearch))
	require.Equal(t, domain.PriceAvailable, svc.PrecheckPricesForGroup(8, "gp-call", "", gpAt(), domain.FormatOpenAISearch))
	base, ok := svc.ResolvePricesForGroup(8, "gp-call", 0, "", gpAt())
	require.True(t, ok)
	require.Equal(t, int64(math.MaxInt64), *base.PricePerCall)
	displays := svc.PriceDisplaysByGroup([]PriceDisplayGroup{{GroupID: 7, Models: []string{"gp-call"}}})
	require.Nil(t, displays[7]["gp-call"].Entry, "no synthetic zero or unscaled base price in catalog")
}

// --- alloc 机器门（spec §8.1） ---

// TestResolvePricesForGroupNoOverridesZeroAlloc：全站无覆盖（overrides == nil）时
// 售价面入口 = 1 次 nil-map 读 + 分支 → S1 快路，必须 0 分配。
func TestResolvePricesForGroupNoOverridesZeroAlloc(t *testing.T) {
	svc := gpSvc(t, gpFake(t), nil)
	at := gpAt()

	rp, ok := svc.ResolvePricesForGroup(7, "gp-base", 0, "auto", at)
	require.True(t, ok)
	require.Equal(t, int64(100000), *rp.InputPerM)

	allocs := testing.AllocsPerRun(200, func() {
		_, _ = svc.ResolvePricesForGroup(7, "gp-base", 0, "auto", at)
	})
	require.Zero(t, allocs, "未启用（overrides nil）时售价面必须 0 分配（实测 %v）", allocs)
	// 与成本面同一数量级：两者都走 S1 快路且 0 分配。
	require.Zero(t, testing.AllocsPerRun(200, func() {
		_, _ = svc.ResolvePrices("gp-base", 0, "auto", at)
	}))
}

// TestResolvePricesForGroupOtherGroupZeroAlloc：特性已启用（有覆盖）时，其他组 /
// 本组其他模型都必须 0 分配（nil map 读 / map miss + S1 快路）。
func TestResolvePricesForGroupOtherGroupZeroAlloc(t *testing.T) {
	fs := gpFake(t)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{
		GroupID: 7, Model: "gp-base",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(999))}},
	})
	svc := gpSvc(t, fs, nil)
	at := gpAt()

	// 其他组（组 8 无覆盖）：nil-map 读。
	allocs := testing.AllocsPerRun(200, func() {
		_, _ = svc.ResolvePricesForGroup(8, "gp-base", 0, "auto", at)
	})
	require.Zero(t, allocs, "其他组无覆盖必须 0 分配（实测 %v）", allocs)

	// 本组有覆盖但本模型无覆盖：g != nil + model miss → S1 快路。
	allocs = testing.AllocsPerRun(200, func() {
		_, _ = svc.ResolvePricesForGroup(7, "gp-call", 0, "", at)
	})
	require.Zero(t, allocs, "本组其他模型无覆盖必须 0 分配（实测 %v）", allocs)
}

// TestResolvePricesForGroupRuleMissAllocs：覆盖存在但条件规则不命中 → 0 分配
// （扫描 ≤16 条规则只做匹配，不写指针）。
func TestResolvePricesForGroupRuleMissAllocs(t *testing.T) {
	fs := gpFake(t)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{
		GroupID: 7, Model: "gp-base",
		Rules: []*domain.PriceVariant{gpConditionalRule(1, "priority")},
	})
	svc := gpSvc(t, fs, nil)
	at := gpAt()

	rp, ok := svc.ResolvePricesForGroup(7, "gp-base", 0, "auto", at)
	require.True(t, ok)
	require.Equal(t, int64(100000), *rp.InputPerM, "未命中 = 基底原值")

	allocs := testing.AllocsPerRun(200, func() {
		_, _ = svc.ResolvePricesForGroup(7, "gp-base", 0, "auto", at)
	})
	require.Zero(t, allocs, "条件规则未命中必须 0 分配（实测 %v）", allocs)
}

// TestResolvePricesForGroupHitAllocs：条件规则命中（无 mult）→ AllocsPerRun == k
// （k = 规则非 nil set_* 数；set_* 按定义逐字段新指针，属现状语义）。
func TestResolvePricesForGroupHitAllocs(t *testing.T) {
	fs := gpFake(t)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{
		GroupID: 7, Model: "gp-base",
		Rules: []*domain.PriceVariant{{
			Seq: 1, ServiceTier: new("auto"),
			SetInputPerM:  new(int64(111)),
			SetOutputPerM: new(int64(222)),
		}},
	})
	svc := gpSvc(t, fs, nil)
	at := gpAt()

	rp, ok := svc.ResolvePricesForGroup(7, "gp-base", 0, "auto", at)
	require.True(t, ok)
	require.Equal(t, int64(111), *rp.InputPerM)
	require.Equal(t, int64(222), *rp.OutputPerM)

	allocs := testing.AllocsPerRun(200, func() {
		_, _ = svc.ResolvePricesForGroup(7, "gp-base", 0, "auto", at)
	})
	require.EqualValues(t, 2, allocs, "命中 2 个 set_* ⇒ 2 分配（实测 %v）", allocs)
}

// TestResolvePricesForGroupHitAllocsMult：命中规则带 mult_bp 时，每个已定价或显式
// set 的分量只分配一次，不为被同层 set 覆盖的乘积再分配指针。
func TestResolvePricesForGroupHitAllocsMult(t *testing.T) {
	fs := gpFake(t)
	// gp-base 有 3 个已定价分量（in/out/cacheRead）；规则 mult 8000 + setInput。
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{
		GroupID: 7, Model: "gp-base",
		Rules: []*domain.PriceVariant{{
			Seq: 1, ServiceTier: new("auto"), MultBP: new(8000), SetInputPerM: new(int64(1)),
		}},
	})
	svc := gpSvc(t, fs, nil)
	at := gpAt()

	rp, ok := svc.ResolvePricesForGroup(7, "gp-base", 0, "auto", at)
	require.True(t, ok)
	require.Equal(t, int64(1), *rp.InputPerM, "set_* 在 mult 之后绝对覆盖 input")
	require.Equal(t, int64(160000), *rp.OutputPerM, "mult 作用在基底 output")
	require.Equal(t, int64(40000), *rp.CacheReadPerM, "mult 作用在基底 cacheRead")

	allocs := testing.AllocsPerRun(200, func() {
		_, _ = svc.ResolvePricesForGroup(7, "gp-base", 0, "auto", at)
	})
	require.EqualValues(t, 2+1, allocs, "mult 2 个分量 + set_* 1 = 3 分配（实测 %v）", allocs)
}

// TestResolvePricesForGroupStandaloneAllocs：自立价（全局无 entry）的命中分配
// token=2 / call=1 / image=k。注意每条夹具都带一条**不命中**的条件规则，使 S2
// 预计算不成立（否则热路径 0 分配，掩盖慢路径分配公式）；语义与预计算无关。
func TestResolvePricesForGroupStandaloneAllocs(t *testing.T) {
	fs := gpFake(t)
	miss := func(seq int) *domain.PriceVariant { return gpConditionalRule(seq, "priority") }
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "sa-token",
		Mode: new(domain.PriceModeToken),
		Rules: []*domain.PriceVariant{
			{Seq: 1, SetInputPerM: new(int64(10)), SetOutputPerM: new(int64(20))},
			miss(2),
		}})
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "sa-call",
		Mode: new(domain.PriceModeCall),
		Rules: []*domain.PriceVariant{
			{Seq: 1, SetPricePerCall: new(int64(30))},
			miss(2),
		}})
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "sa-image",
		Mode: new(domain.PriceModeImage),
		Rules: []*domain.PriceVariant{
			{Seq: 1, SetImgInTokPerM: new(int64(40)), SetPricePerImage: new(int64(50))},
			miss(2),
		}})
	svc := gpSvc(t, fs, nil)
	at := gpAt()

	cases := []struct {
		model string
		want  int
		check func(t *testing.T, rp domain.ResolvedPrices, ok bool)
	}{
		{"sa-token", 2, func(t *testing.T, rp domain.ResolvedPrices, ok bool) {
			require.True(t, ok)
			require.Equal(t, domain.PriceModeToken, rp.Mode)
			require.Equal(t, int64(10), *rp.InputPerM)
			require.Equal(t, int64(20), *rp.OutputPerM)
		}},
		{"sa-call", 1, func(t *testing.T, rp domain.ResolvedPrices, ok bool) {
			require.True(t, ok)
			require.Equal(t, domain.PriceModeCall, rp.Mode)
			require.Equal(t, int64(30), *rp.PricePerCall)
		}},
		{"sa-image", 2, func(t *testing.T, rp domain.ResolvedPrices, ok bool) {
			require.True(t, ok)
			require.Equal(t, domain.PriceModeImage, rp.Mode)
			require.Equal(t, int64(40), *rp.ImgInTokPerM)
			require.Equal(t, int64(50), *rp.PricePerImage)
		}},
	}
	for _, tc := range cases {
		rp, ok := svc.ResolvePricesForGroup(7, tc.model, 0, "auto", at)
		tc.check(t, rp, ok)
		allocs := testing.AllocsPerRun(200, func() {
			_, _ = svc.ResolvePricesForGroup(7, tc.model, 0, "auto", at)
		})
		require.EqualValues(t, tc.want, allocs, "%s 自立价分配数（实测 %v）", tc.model, allocs)
	}
}

// --- S1/S2 parity（spec §16.1/§16.2，A5/A13） ---

// gpArgsMatrix 是 parity 用例的参数矩阵（tier/tokens/时间），覆盖时段/星期/上下文档。
func gpArgsMatrix() []struct {
	tokens int64
	tier   string
	at     time.Time
} {
	return []struct {
		tokens int64
		tier   string
		at     time.Time
	}{
		{0, "auto", time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)},
		{500, "priority", time.Date(2026, 8, 24, 7, 30, 0, 0, time.UTC)},
		{5000, "", time.Date(2026, 8, 25, 23, 30, 0, 0, time.UTC)},
		{100000, "auto", time.Date(2026, 8, 30, 0, 0, 0, 0, time.UTC)},
	}
}

// TestResolvePricesFastPathParity：S1 快路（models 快表 + 无变体预计算）必须与
// domain.ResolveEntryPrices 逐字段相等（含 VariantSeq/Provider/Mode 与全部价字段）；
// 有变体模型走慢路径同样对拍；tzLoc 非 nil 时快路跳过 at.In 也须等价。
func TestResolvePricesFastPathParity(t *testing.T) {
	fs := gpFake(t)
	ctx := context.Background()
	// 追加：带时间条件变体的模型（验证 S1 不预计算有变体模型）、孤儿变体模型。
	_, err := fs.UpsertPriceEntriesFromLiteLLM(ctx, []*domain.PriceEntry{
		{Model: "gp-time", Mode: domain.PriceModeToken,
			InputPerM: new(int64(700)), OutputPerM: new(int64(800)),
			Source: domain.PricingSourceManual},
	})
	require.NoError(t, err)
	_, err = fs.ReplacePriceVariants(ctx, "gp-time", []*domain.PriceVariant{
		{Model: "gp-time", Seq: 1, TimeStart: new("07:00"), TimeEnd: new("09:00"),
			DowMask: new(2), SetInputPerM: new(int64(900))},
	})
	require.NoError(t, err)
	_, err = fs.ReplacePriceVariants(ctx, "orphan", []*domain.PriceVariant{
		{Model: "orphan", Seq: 1, SetInputPerM: new(int64(1))},
	})
	require.NoError(t, err)

	for _, loc := range []*time.Location{nil, time.FixedZone("UTC+8", 8*3600)} {
		svc := gpSvc(t, fs, loc)
		models := []string{"gp-base", "gp-variant", "gp-call", "gp-time", "orphan", "missing"}
		for _, model := range models {
			for _, arg := range gpArgsMatrix() {
				want, wok := domain.ResolveEntryPrices(fs.priceEntries[model], fs.priceVariants[model],
					arg.tier, arg.tokens, gpNormalizeAt(arg.at, loc))
				got, ok := svc.ResolvePrices(model, arg.tokens, arg.tier, arg.at)
				require.Equal(t, wok, ok, "model=%s tz=%v at=%v", model, loc, arg.at)
				require.Equal(t, want, got, "S1 parity：model=%s tier=%q tokens=%d tz=%v",
					model, arg.tier, arg.tokens, loc)
			}
		}
	}
}

// gpNormalizeAt 复刻快路/慢路共用的 tz 归一（nil = 原样）。
func gpNormalizeAt(at time.Time, loc *time.Location) time.Time {
	if loc != nil {
		return at.In(loc)
	}
	return at
}

// TestGroupOverridePrecomputedParity：S2 预计算值必须与**强制慢路径**
// domain.ResolveEntryPricesForGroup 逐字段相等，覆盖三类形态：
//   - 情形 A（有基底无变体 + 首规则无条件）→ 预计算；
//   - 情形 B（自立价 + 单条无条件规则）→ 预计算；
//   - 纯条件规则 / 基底有变体 → 不预计算（走条件层）。
func TestGroupOverridePrecomputedParity(t *testing.T) {
	fs := gpFake(t)
	// 情形 A：gp-base（无变体）首规则无条件 + 后续条件规则。
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "gp-base",
		Rules: []*domain.PriceVariant{
			{Seq: 1, SetInputPerM: new(int64(11)), MultBP: new(9000)},
			{Seq: 2, ServiceTier: new("priority"), SetOutputPerM: new(int64(22))},
		}})
	// 不预计算：基底有全局变体（gp-variant）+ 首规则无条件。
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "gp-variant",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(33))}}})
	// 情形 B：自立价（无基底）+ mode + 单条无条件规则。
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "sa-call",
		Mode: new(domain.PriceModeCall),
		Rules: []*domain.PriceVariant{
			{Seq: 1, SetPricePerCall: new(int64(44)), SetInputPerM: new(int64(45))},
		}})
	// 不预计算：纯条件规则（首规则有条件）。
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "gp-call",
		Rules: []*domain.PriceVariant{gpConditionalRule(1, "priority")}})

	svc := gpSvc(t, fs, nil)
	snap := svc.priceSnapshot.Load()
	require.NotNil(t, snap)

	// 预计算判定与 spec §16.2 逐条一致。
	require.NotNil(t, snap.overrides[7]["gp-base"].resolved, "情形 A 必须预计算")
	require.Nil(t, snap.overrides[7]["gp-variant"].resolved, "基底有变体不预计算")
	require.NotNil(t, snap.overrides[7]["sa-call"].resolved, "情形 B 必须预计算")
	require.Nil(t, snap.overrides[7]["gp-call"].resolved, "纯条件规则不预计算")

	for _, arg := range gpArgsMatrix() {
		for _, model := range []string{"gp-base", "gp-variant", "sa-call", "gp-call"} {
			slot := snap.overrides[7][model]
			mp := snap.models[model]
			var entry *domain.PriceEntry
			var variants []*domain.PriceVariant
			if mp != nil {
				entry, variants = mp.entry, mp.variants
			}
			want, wok := domain.ResolveEntryPricesForGroup(entry, variants, slot.ov,
				arg.tier, arg.tokens, arg.at)
			got, ok := svc.ResolvePricesForGroup(7, model, arg.tokens, arg.tier, arg.at)
			require.Equal(t, wok, ok, "model=%s at=%v", model, arg.at)
			require.Equal(t, want, got, "S2 parity：model=%s tier=%q tokens=%d",
				model, arg.tier, arg.tokens)
		}
	}
}

// TestResolvePricesForGroupReadsOneSnapshotVersion 钉住「一次解析只读一份快照版本」：
//
//	结构门（**包级 AST**：扫描 internal/service 全部非测试 .go）：任何 Service 方法
//	  体内的 priceSnapshot.Load() 调用点都必须落在白名单内，且**每个方法恰好 1 次**
//	  （三个解析入口 + 冷路径 observe 方法；helper 一律 0 次——抽一个自行 Load 的
//	  helper 会让一次解析读两个版本）。旧实现只扫 pricing.go，改 helper 所在文件即
//	  可绕过；现在包级扫描无文件假设。
//	语义门：nil 快照 → 结算与预检均缺价；重载后三个入口都读到新版本。
func TestResolvePricesForGroupReadsOneSnapshotVersion(t *testing.T) {
	// --- 结构门：包级 AST 统计每方法 Load() 调用次数 ---
	counts, strayLoads, files := countServicePriceSnapshotLoads(t)
	require.Positive(t, files, "结构门必须扫到 internal/service 的非测试 .go 文件")
	require.Zero(t, strayLoads, "自由函数/非 Service 方法不得 Load 价格快照（无法白名单豁免）")
	// 允许读价格快照的方法白名单（P4 读面 PriceDisplaysByGroup 落地即受同一约束；
	// 未落地时缺席不算违规，但一旦出现就必须恰好 1 次）。
	allowed := map[string]bool{
		"ResolvePrices": true, "ResolvePricesForGroup": true, "PrecheckPricesForGroup": true,
		"ResolvedPricesByModel": true, "PriceModels": true,
		// PriceDisplaysByGroup 是用户面目录的组感知展示投影（spec §5.4/§10.1：
		// 单次快照读 + 循环外 now，逐组逐模型投影）。
		"PriceDisplaysByGroup": true,
		// ListGroupPriceOverrides 是管理面覆盖列表的 Mode 投影读面（spec §7.3 r4：
		// 列表用单次快照判定，零 N+1）——一次调用只读一份版本。
		"ListGroupPriceOverrides": true,
	}
	for name, n := range counts {
		require.True(t, allowed[name], "%s 不得自行 Load 价格快照（一次解析只读一份版本）", name)
		require.Equal(t, 1, n, "%s 恰好一次快照 Load（多读=可能撕裂版本，少读=未读快照）", name)
	}
	// 当前已知的读面 + 三个解析入口必须在包里被扫到（防扫描退化/改名后空心化）。
	for _, name := range []string{"ResolvePrices", "ResolvePricesForGroup", "PrecheckPricesForGroup", "ResolvedPricesByModel", "PriceModels", "PriceDisplaysByGroup"} {
		require.Contains(t, counts, name, "结构门必须覆盖 %s", name)
	}

	// --- 语义门：nil 快照的三个入口都报告缺价 ---
	bare := New(Deps{Store: newFakeStore(), Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes})
	at := gpAt()
	_, ok := bare.ResolvePrices("gp-base", 0, "auto", at)
	require.False(t, ok)
	_, ok = bare.ResolvePricesForGroup(7, "gp-base", 0, "auto", at)
	require.False(t, ok)
	require.Equal(t, domain.PriceMissing, bare.PrecheckPricesForGroup(7, "gp-base", "auto", at, domain.FormatOpenAIChat))

	// --- 语义门：重载后三个入口同时切到新版本（同一次 Store 换四张视图） ---
	fs := gpFake(t)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "gp-base",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(1000))}}})
	svc := gpSvc(t, fs, nil)
	rp, ok := svc.ResolvePricesForGroup(7, "gp-base", 0, "", at)
	require.True(t, ok)
	require.Equal(t, int64(1000), *rp.InputPerM)
	require.Equal(t, domain.PriceMissing, svc.PrecheckPricesForGroup(7, "gp-base", "", at, domain.FormatOpenAIImages))

	// 改基底 + 覆盖后重载：三个入口必须同时看到新版本。
	fs.priceEntries["gp-base"] = &domain.PriceEntry{Model: "gp-base", Mode: domain.PriceModeToken,
		InputPerM: new(int64(111)), OutputPerM: new(int64(222)), Source: domain.PricingSourceManual}
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "gp-base",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(2000)), SetPricePerImage: new(int64(0))}}})
	gpReload(t, svc)
	require.Equal(t, domain.PriceAvailable, svc.PrecheckPricesForGroup(7, "gp-base", "", at, domain.FormatOpenAIImages))
	require.Equal(t, domain.PriceMissing, svc.PrecheckPricesForGroup(8, "gp-base", "", at, domain.FormatOpenAIImages))
	base, ok := svc.ResolvePrices("gp-base", 0, "", at)
	require.True(t, ok)
	require.Equal(t, int64(111), *base.InputPerM)
	rp, ok = svc.ResolvePricesForGroup(7, "gp-base", 0, "", at)
	require.True(t, ok)
	require.Equal(t, int64(2000), *rp.InputPerM)
	// 未覆盖组的基底路径也应看到同一版本的新基底。
	rp, ok = svc.ResolvePricesForGroup(8, "gp-base", 0, "", at)
	require.True(t, ok)
	require.Equal(t, int64(111), *rp.InputPerM)
}

// countServicePriceSnapshotLoads 包级扫描 internal/service 下全部非测试 .go 文件，
// 返回「Service 方法名 → priceSnapshot.Load() 调用次数」、**非白名单读面**的 Load
// 总次数（必须为 0：自由函数与其它 receiver 方法都无法被白名单豁免）与扫描到的
// 文件数。
//
// 之所以包级而非单文件：helper 可以放在任何文件里，单文件扫描只能守住 pricing.go
// 由代码评审兜底——包级扫描让「新增第二个 Load 点」无论写在哪个文件都会红。
// 方法之外的形态（如 func loadSnap(s *Service) 或其它 receiver 的
// func (x *other) load()）也在扫描面内：出现即红（一次解析只许入口自己 Load 一次）。
func countServicePriceSnapshotLoads(t *testing.T) (map[string]int, int, int) {
	t.Helper()
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	fset := token.NewFileSet()
	counts := map[string]int{}
	strayLoads := 0
	files := 0
	for _, de := range entries {
		name := de.Name()
		if de.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		require.NoError(t, err)
		f, err := parser.ParseFile(fset, name, src, 0)
		require.NoError(t, err)
		files++
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			if fn.Recv == nil || len(fn.Recv.List) == 0 {
				strayLoads += countPriceSnapshotLoads(fn) // 自由函数：出现即违规
				continue
			}
			// 其它 receiver（非 *Service）同样无法白名单：若它 Load 快照就是第二个读面。
			recv, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
			var recvName string
			if ok {
				if id, ok := recv.X.(*ast.Ident); ok {
					recvName = id.Name
				}
			}
			if recvName != "Service" {
				strayLoads += countPriceSnapshotLoads(fn) // 非 Service 方法：出现即违规
				continue
			}
			if n := countPriceSnapshotLoads(fn); n > 0 {
				counts[fn.Name.Name] += n
			}
		}
	}
	return counts, strayLoads, files
}

// countPriceSnapshotLoads 统计函数体内 `s.priceSnapshot.Load()` 形态的调用数。
func countPriceSnapshotLoads(fn *ast.FuncDecl) int {
	n := 0
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Load" {
			return true
		}
		inner, ok := sel.X.(*ast.SelectorExpr)
		if ok && inner.Sel.Name == "priceSnapshot" {
			n++
		}
		return true
	})
	return n
}

// --- 语义（A6：§4.4 层序/继承/mult/自立价/mode 忽略 + §6 402） ---

// TestResolvePricesForGroupLayerOrder：基底 → 全局变体 → 组规则（mult 作用于全局
// 变体结果之上；未提及字段逐层继承）。
func TestResolvePricesForGroupLayerOrder(t *testing.T) {
	fs := gpFake(t)
	// gp-variant 在 auto 档命中 seq2（无条件 setOutput=250000），基底 in=100000/cacheRead 无。
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "gp-variant",
		Rules: []*domain.PriceVariant{{Seq: 1, MultBP: new(8000)}}})
	svc := gpSvc(t, fs, nil)
	require.Nil(t, svc.priceSnapshot.Load().overrides[7]["gp-variant"].resolved,
		"基底有变体 ⇒ 不预计算（走 ForGroup 条件层）")

	rp, ok := svc.ResolvePricesForGroup(7, "gp-variant", 0, "auto", gpAt())
	require.True(t, ok)
	require.Equal(t, int64(80000), *rp.InputPerM, "基底 100000 × 0.8")
	require.Equal(t, int64(200000), *rp.OutputPerM, "全局变体 setOutput=250000 × 0.8")
	require.Nil(t, rp.CacheReadPerM, "基底无 cacheRead，未提及字段保持 nil")
	// VariantSeq 保留全局变体 seq（组规则命中不写）。
	require.NotNil(t, rp.VariantSeq)
	require.Equal(t, 2, *rp.VariantSeq)
	require.Equal(t, domain.PriceModeToken, rp.Mode)
	require.Equal(t, "p", *rp.Provider)
}

// TestResolvePricesForGroupFieldInheritanceAndModeIgnored：字段级 set_* 只覆盖命中
// 字段；有全局基底时 override.Mode 被忽略（陈旧行 tolerated，§4.4.5）。
func TestResolvePricesForGroupFieldInheritanceAndModeIgnored(t *testing.T) {
	fs := gpFake(t)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "gp-base",
		Mode:  new(domain.PriceModeImage), // 陈旧 mode：有基底时忽略
		Rules: []*domain.PriceVariant{{Seq: 1, SetOutputPerM: new(int64(777))}}})
	svc := gpSvc(t, fs, nil)

	rp, ok := svc.ResolvePricesForGroup(7, "gp-base", 0, "auto", gpAt())
	require.True(t, ok)
	require.Equal(t, int64(100000), *rp.InputPerM, "未提及字段继承基底")
	require.Equal(t, int64(777), *rp.OutputPerM, "set_* 命中字段覆盖")
	require.Equal(t, int64(50000), *rp.CacheReadPerM, "未提及字段继承基底")
	require.Equal(t, domain.PriceModeToken, rp.Mode, "有基底时 override.Mode 一律忽略")
}

// TestResolvePricesForGroupStandalone：全局基底缺失时按 override.Mode 自立价：
// 无条件规则合成基底 + 条件规则叠加；不可定价/缺 mode 维持 402（§4.4.6/§6）。
func TestResolvePricesForGroupStandalone(t *testing.T) {
	fs := gpFake(t)
	// 合法自立价：token mode + 完整无条件规则 + 一条命中档位条件规则。
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "sa",
		Mode: new(domain.PriceModeToken),
		Rules: []*domain.PriceVariant{
			{Seq: 1, ServiceTier: new("priority"), SetInputPerM: new(int64(9))},
			{Seq: 2, SetInputPerM: new(int64(10)), SetOutputPerM: new(int64(20))},
		}})
	// 自立价缺 mode：补丁型覆盖但无全局基底 ⇒ 不可计价。
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "no-mode",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(10)), SetOutputPerM: new(int64(20))}}})
	// 自立价不完整（call mode 但无条件规则没配 price_per_call）⇒ 防御 false。
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "incomplete",
		Mode:  new(domain.PriceModeCall),
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(10))}}})
	svc := gpSvc(t, fs, nil)
	at := gpAt()

	// auto 档：无条件规则（seq2）合成基底。
	rp, ok := svc.ResolvePricesForGroup(7, "sa", 0, "auto", at)
	require.True(t, ok)
	require.Equal(t, domain.PriceModeToken, rp.Mode)
	require.Equal(t, int64(10), *rp.InputPerM)
	require.Equal(t, int64(20), *rp.OutputPerM)

	// priority 档：条件规则（seq1）叠加在合成基底上（setInput 覆盖）。
	rp, ok = svc.ResolvePricesForGroup(7, "sa", 0, "priority", at)
	require.True(t, ok)
	require.Equal(t, int64(9), *rp.InputPerM)
	require.Equal(t, int64(20), *rp.OutputPerM, "条件规则未提及字段继承合成基底")

	_, ok = svc.ResolvePricesForGroup(7, "no-mode", 0, "auto", at)
	require.False(t, ok, "无基底 + mode nil ⇒ 402 语义")
	_, ok = svc.ResolvePricesForGroup(7, "incomplete", 0, "auto", at)
	require.False(t, ok, "合成基底不可定价（DB 手改防御）⇒ 402 语义")
	_, ok = svc.ResolvePricesForGroup(7, "missing", 0, "auto", at)
	require.False(t, ok, "无基底无覆盖 ⇒ 402 语义")
}

// TestResolvePricesForGroupTimeZone：条件规则的时间窗按 tzLoc 解释（快路跳过
// tz 归一的前提是「无变体基底与无条件首规则」——条件规则路径必须归一）。
func TestResolvePricesForGroupTimeZone(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	fs := gpFake(t)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "gp-base",
		Rules: []*domain.PriceVariant{
			{Seq: 1, TimeStart: new("07:00"), TimeEnd: new("09:00"), SetInputPerM: new(int64(777)), SetPricePerImage: new(int64(0))},
			{Seq: 2, SetInputPerM: new(int64(555))},
		}})
	svc := gpSvc(t, fs, loc)
	at := time.Date(2026, 8, 24, 23, 30, 0, 0, time.UTC) // UTC+8 = 次日 07:30

	rp, ok := svc.ResolvePricesForGroup(7, "gp-base", 0, "", at)
	require.True(t, ok)
	require.Equal(t, int64(777), *rp.InputPerM, "tzLoc 归一后落入 07:00–09:00 窗口")

	// 对照：同一时刻不配置 tz ⇒ 本地 23:30 不在窗口 → 命中 seq2 无条件。
	fs2 := gpFake(t)
	fs2.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "gp-base",
		Rules: []*domain.PriceVariant{
			{Seq: 1, TimeStart: new("07:00"), TimeEnd: new("09:00"), SetInputPerM: new(int64(777)), SetPricePerImage: new(int64(0))},
			{Seq: 2, SetInputPerM: new(int64(555))},
		}})
	svc2 := gpSvc(t, fs2, nil)
	rp, ok = svc2.ResolvePricesForGroup(7, "gp-base", 0, "", at)
	require.True(t, ok)
	require.Equal(t, int64(555), *rp.InputPerM)
	require.Equal(t, domain.PriceMissing, svc2.PrecheckPricesForGroup(7, "gp-base", "", at, domain.FormatOpenAIImages))
	var status domain.PriceStatus
	allocs := testing.AllocsPerRun(200, func() {
		status = svc.PrecheckPricesForGroup(7, "gp-base", "", at, domain.FormatOpenAIImages)
	})
	require.Equal(t, domain.PriceAvailable, status, "预检同样按 tzLoc 命中显式免费图片价")
	require.Zero(t, allocs, "带时段条件的预检也不能为临时价格分配")
}

// TestResolvePricesForGroupS2FastPathNotAllocIndependence：S2 预计算命中时结果与
// tier/tokens/时间无关（无条件首规则恒命中），且不同调用间值拷贝互不污染。
func TestResolvePricesForGroupS2FastPathNotAllocIndependence(t *testing.T) {
	fs := gpFake(t)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "gp-base",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(42))}}})
	svc := gpSvc(t, fs, nil)
	require.NotNil(t, svc.priceSnapshot.Load().overrides[7]["gp-base"].resolved)

	var first domain.ResolvedPrices
	for i, arg := range gpArgsMatrix() {
		rp, ok := svc.ResolvePricesForGroup(7, "gp-base", arg.tokens, arg.tier, arg.at)
		require.True(t, ok)
		require.Equal(t, int64(42), *rp.InputPerM, "S2 预计算与运行时参数无关")
		require.Equal(t, int64(200000), *rp.OutputPerM, "未提及字段仍来自基底")
		if i == 0 {
			first = rp
		}
		require.Equal(t, first, rp)
	}
}

// --- 隔离（A8） ---

// TestCostFaceUnaffectedByGroupOverrides：成本面 ResolvePrices / ResolvedPricesByModel /
// frontier 成本估算对组覆盖写入完全无感（覆盖只经 ResolvePricesForGroup 消费）。
func TestCostFaceUnaffectedByGroupOverrides(t *testing.T) {
	fs := gpFake(t)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "gp-base",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(99)), SetOutputPerM: new(int64(98))}}})
	svc := gpSvc(t, fs, nil)
	at := gpAt()

	before, ok := svc.ResolvePrices("gp-base", 0, "auto", at)
	require.True(t, ok)
	require.Equal(t, int64(100000), *before.InputPerM)
	byModel := svc.ResolvedPricesByModel(at)
	require.Equal(t, int64(100000), *byModel["gp-base"].InputPerM)

	// 售价面命中覆盖（证明确实启用了覆盖层）。
	rp, ok := svc.ResolvePricesForGroup(7, "gp-base", 0, "auto", at)
	require.True(t, ok)
	require.Equal(t, int64(99), *rp.InputPerM)

	// 成本面三面复核不受影响。
	after, ok := svc.ResolvePrices("gp-base", 0, "auto", at)
	require.True(t, ok)
	require.Equal(t, before, after, "ResolvePrices 不得看见组覆盖")
	require.Equal(t, byModel, svc.ResolvedPricesByModel(at), "编译道价格源不得看见组覆盖")
	_, hasPrice := svc.ResolvePrices("gp-base", 0, "", at)
	require.True(t, hasPrice)
	// frontier 成本估算（成本面）：同一质量行 × 同一倍率在覆盖写入前后相同。
	row := repository.RoutingQualityStat{Successes: 10, InputTokens: 1000, CacheReadTokens: 100}
	mult := 10000
	costBefore, okBefore := svc.frontierCost("gp-base", row, mult, at)
	require.True(t, okBefore)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "gp-base",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(1)), SetOutputPerM: new(int64(1))}}})
	gpReload(t, svc)
	costAfter, okAfter := svc.frontierCost("gp-base", row, mult, at)
	require.True(t, okAfter)
	require.Equal(t, costBefore, costAfter, "frontierCost 走 ResolvePrices（成本面），不受覆盖影响")
}

// TestResolvePricesForGroupS2ZeroAlloc 是 S2「AllocsPerRun==0」的机器门（spec
// §16.2）：无条件首规则覆盖装载期预计算后，热路径 2 次 map 读 + 值拷贝，0 分配。
// 同时锁死「S2 命中不经过任何内核调用」的可观察后果：结果与运行时参数无关。
func TestResolvePricesForGroupS2ZeroAlloc(t *testing.T) {
	fs := gpFake(t)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "gp-base",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(42))}}})
	svc := gpSvc(t, fs, nil)
	at := gpAt()
	require.NotNil(t, svc.priceSnapshot.Load().overrides[7]["gp-base"].resolved, "S2 预计算必须成立")

	rp, ok := svc.ResolvePricesForGroup(7, "gp-base", 0, "auto", at)
	require.True(t, ok)
	require.Equal(t, int64(42), *rp.InputPerM)

	allocs := testing.AllocsPerRun(200, func() {
		_, _ = svc.ResolvePricesForGroup(7, "gp-base", 0, "auto", at)
	})
	require.Zero(t, allocs, "S2 预计算命中必须 0 分配（实测 %v）", allocs)
}

// TestResolvePricesSnapshotNilAndTimeZone：spec §8.1 的 SnapshotNil / TimeZone 行——
// nil 快照两个入口都 false 不 panic；tzLoc 非 nil 时售价面无覆盖组与成本面逐字段
// 相等（同语义），且与手工传入 at.In(tz) 的解析核逐字段相等。
func TestResolvePricesSnapshotNilAndTimeZone(t *testing.T) {
	bare := New(Deps{Store: newFakeStore(), Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes})
	at := gpAt()
	_, ok := bare.ResolvePrices("gp-base", 0, "", at)
	require.False(t, ok, "nil 快照不得 panic，返回 false")
	_, ok = bare.ResolvePricesForGroup(7, "gp-base", 0, "", at)
	require.False(t, ok, "nil 快照不得 panic，返回 false")

	fs := gpFake(t)
	loc := time.FixedZone("UTC+8", 8*3600)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "gp-other",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(1))}}})
	svc := gpSvc(t, fs, loc)
	for _, model := range []string{"gp-base", "gp-variant"} {
		base, bok := svc.ResolvePrices(model, 500, "auto", at)
		require.True(t, bok)
		grp, gok := svc.ResolvePricesForGroup(8, model, 500, "auto", at) // 组 8 无覆盖
		require.True(t, gok)
		want, wok := domain.ResolveEntryPrices(fs.priceEntries[model], fs.priceVariants[model],
			"auto", 500, at.In(loc))
		require.True(t, wok)
		require.Equal(t, want, base, "成本面 tz 归一逐字段")
		require.Equal(t, want, grp, "售价面无覆盖组与成本面同语义（tz 归一逐字段）")
	}
}

// --- S1/S2 装载内存（spec §4.7/§16.1/§16.2；实测记录，不作门槛） ---

// TestPricingSnapshotDerivedViewMemory 用 runtime.ReadMemStats 实测派生视图内存
// （3k 模型 + 20 组 × 500 覆盖 = 10k 预计算 slot），数字入 P2 报告（§16.1/§16.2
// 预算核对；非机器门——GC 噪声不适合断言）。
func TestPricingSnapshotDerivedViewMemory(t *testing.T) {
	const models, groups, perGroup = 3000, 20, 500
	entries := make(map[string]*domain.PriceEntry, models)
	for i := range models {
		model := "mem-model-" + gpItoa(i)
		entries[model] = &domain.PriceEntry{Model: model, Mode: domain.PriceModeToken,
			InputPerM: new(int64(100)), OutputPerM: new(int64(200))}
	}
	variants := map[string][]*domain.PriceVariant{}
	overrides := make([]*domain.GroupPriceOverride, 0, groups*perGroup)
	for g := range int64(groups) {
		for i := range perGroup {
			model := "mem-model-" + gpItoa(i)
			overrides = append(overrides, &domain.GroupPriceOverride{
				GroupID: g + 1, Model: model, Mode: new(domain.PriceModeCall),
				Rules: []*domain.PriceVariant{{Seq: 1, SetPricePerCall: new(int64(10))}},
			})
		}
	}

	var before, after, afterFull runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	// 分两段测量：S1 只建 models 快表（overrides=nil）；S2 再叠加全部预计算覆盖槽。
	snapS1 := buildPricingSnapshot(entries, variants, nil, gpAt())
	runtime.GC()
	runtime.ReadMemStats(&after)
	snap := buildPricingSnapshot(entries, variants, overrides, gpAt())
	runtime.GC()
	runtime.ReadMemStats(&afterFull)
	// 防优化掉 snapS1/snap；同时统计预计算覆盖数。
	require.Len(t, snapS1.models, models)
	precomputed := 0
	for _, byModel := range snap.overrides {
		for _, slot := range byModel {
			if slot.resolved != nil {
				precomputed++
			}
		}
	}
	require.Len(t, snap.models, models)
	require.Equal(t, groups*perGroup, precomputed)

	s1Delta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	fullDelta := int64(afterFull.HeapAlloc) - int64(before.HeapAlloc)
	s2Delta := fullDelta - s1Delta
	// 口径说明：Delta 含 map 桶/size-class 取整的摊销，不是「单条结构体大小」。
	// - S1 行：delta / 模型数 = models 快表 + 预计算 resolved 的**合计摊销**；
	// - 全量行：delta / 模型数 = 含覆盖的**合计摊销**（不可当 S1 成本读）；
	// - S2 增量行：先减 S1 再 / 覆盖数 = 覆盖槽的真实增量摊销（含嵌套 map 桶）。
	t.Logf("S1 models view: models=%d heap_delta=%d bytes (%.2f B/model 摊销)",
		models, s1Delta, float64(s1Delta)/float64(models))
	t.Logf("S1+S2 total: models=%d overrides=%d precomputed=%d heap_delta=%d bytes (%.2f B/model 合计摊销，含覆盖)",
		len(snap.models), groups*perGroup, precomputed, fullDelta,
		float64(fullDelta)/float64(models))
	t.Logf("S2 incremental: overrides=%d heap_delta=%d bytes (%.2f B/override 真实增量摊销)",
		groups*perGroup, s2Delta, float64(s2Delta)/float64(groups*perGroup))
}

// gpItoa 小型十进制转换（避免为测试引 strconv 的额外 import 噪声）。
func gpItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for n > 0 {
		pos--
		buf[pos] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[pos:])
}
