// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 宿主工具分量的计价与快照分支（spec 2026-11-29 hosted-tool-call-billing §6.1
// #20–#31）。全部走真实 applyBilling/buildLog（不重写算式）。
//
// 基准价目：gpt-4o token 价（proxyPricingEntry：in 1e7 / out 2e7 毫分每 1M）
// + usage 3/5 token ⇒ token 分量恒 130 毫分（30 + 100）。

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// toolBillingLog 造一条待计费行（token 3/5，group 10）。
func toolBillingLog(calls int64, tools domain.ToolCallCounts) *domain.UsageLog {
	return &domain.UsageLog{
		RequestID: "r1", GroupID: 10, UserID: 1,
		Model: "gpt-4o", Format: domain.FormatOpenAIResponses,
		StatusCode: 200, ErrorType: domain.ErrNone,
		InputTokens: 3, OutputTokens: 5, TotalTokens: 8,
		CallCount: calls + tools.Total(), ImageCalls: calls, ToolCalls: tools,
	}
}

// toolBillingPrices 基准价表：模型 token 价 + 三个按次价行。
func toolBillingPrices(t *testing.T) map[string]*domain.PriceEntry {
	t.Helper()
	return map[string]*domain.PriceEntry{
		"gpt-4o":      proxyPricingEntry(),
		"web_search":  toolPriceRow(domain.ToolPriceKeyWebSearch, domain.DefaultWebSearchToolCallPriceMillis),
		"file_search": toolPriceRow(domain.ToolPriceKeyFileSearch, domain.DefaultFileSearchToolCallPriceMillis),
		"web_fetch":   toolPriceRow(domain.ToolPriceKeyWebFetch, domain.DefaultWebFetchToolCallPriceMillis),
	}
}

// --- #20 工具分量聚合（2×web 1e7 + 1×file 2.5e6 = 2.25e7） ---

func TestApplyBillingToolCallComponent(t *testing.T) {
	p := toolTestProxy(t, toolBillingPrices(t), nil)
	l := toolBillingLog(0, domain.ToolCallCounts{WebSearch: 2, FileSearch: 1})
	p.applyBilling(t.Context(), l, 0, nil)

	require.Equal(t, int64(22_500_130), l.Cost, "130（token）+ 2.25e7（工具）")
	require.Equal(t, int64(22_500_000), l.Cost-130, "工具分量 = 2×1e7 + 1×2.5e6")
	require.Equal(t, int64(3), l.CallCount)
	require.NotNil(t, l.PricePerCallMillis)
	require.Equal(t, int64(7_500_000), *l.PricePerCallMillis, "生效均价 = (2.25e7 + 3/2) / 3 = 7.5e6")
	require.Equal(t, int64(22_500_130), l.RawCost, "倍率 ×1 → raw == cost")
}

// --- #21 web_fetch 默认价 0：分量 0、快照 0（非 nil） ---

func TestApplyBillingWebFetchZero(t *testing.T) {
	p := toolTestProxy(t, toolBillingPrices(t), nil)
	l := toolBillingLog(0, domain.ToolCallCounts{WebFetch: 1})
	p.applyBilling(t.Context(), l, 0, nil)

	require.Equal(t, int64(130), l.Cost, "0 价工具不增加成本")
	require.Equal(t, int64(1), l.CallCount, "但次数照常计")
	require.NotNil(t, l.PricePerCallMillis, "0 价 ≠ 无价：快照必须是 0 而不是 NULL")
	require.Equal(t, int64(0), *l.PricePerCallMillis)
}

// --- #22 单类工具行缺失 → 免费（0 分量 + 快照 NULL） ---

func TestApplyBillingToolRowMissingIsFree(t *testing.T) {
	entries := toolBillingPrices(t)
	delete(entries, "web_search")
	p := toolTestProxy(t, entries, nil)
	l := toolBillingLog(0, domain.ToolCallCounts{WebSearch: 2})
	p.applyBilling(t.Context(), l, 0, nil)

	require.Equal(t, int64(130), l.Cost, "行缺失 → 该分量 0（无运行时兜底，R3.1）")
	require.Nil(t, l.PricePerCallMillis, "行缺失 → 快照 NULL")
}

// --- #23 行在但 mode≠call → 视为无价 ---

func TestApplyBillingToolRowWrongModeIsFree(t *testing.T) {
	entries := toolBillingPrices(t)
	v := int64(1000)
	entries["web_search"] = &domain.PriceEntry{
		Model: "web_search", Mode: domain.PriceModeToken, PricePerCall: &v,
	}
	p := toolTestProxy(t, entries, nil)
	l := toolBillingLog(0, domain.ToolCallCounts{WebSearch: 2})
	p.applyBilling(t.Context(), l, 0, nil)

	require.Equal(t, int64(130), l.Cost, "mode=token 的按次价不得参与工具计价")
	require.Nil(t, l.PricePerCallMillis, "错 mode → NULL（不是 1000）")
}

// --- #24 多类工具全部无行 → 快照 NULL（不伪造 &0） ---

func TestApplyBillingMultiKindAllMissingSnapshotNull(t *testing.T) {
	entries := map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}
	p := toolTestProxy(t, entries, nil)
	l := toolBillingLog(0, domain.ToolCallCounts{WebSearch: 2, FileSearch: 1})
	p.applyBilling(t.Context(), l, 0, nil)

	require.Equal(t, int64(130), l.Cost)
	require.Equal(t, int64(3), l.CallCount, "次数照常聚合")
	require.Nil(t, l.PricePerCallMillis, "多类全无价 ⇒ NULL（component==0 分支）")
}

// --- #25 图片 + 工具混合：1.00108e7 分量 / 3336933 生效均价 ---

func TestApplyBillingImageAndToolSplit(t *testing.T) {
	entries := toolBillingPrices(t)
	v := int64(5400)
	entries["gpt-4o"].PricePerImage = &v
	p := toolTestProxy(t, entries, nil)
	l := toolBillingLog(2, domain.ToolCallCounts{WebSearch: 1})
	p.applyBilling(t.Context(), l, 0, nil)

	// imageComp = 2×5400 = 10800；toolComp = 1e7 → component = 10_010_800
	require.Equal(t, int64(10_010_930), l.Cost, "130 + 10_010_800")
	require.Equal(t, int64(10_010_800), l.Cost-130, "混合分量")
	require.Equal(t, int64(3), l.CallCount)
	require.NotNil(t, l.PricePerCallMillis)
	require.Equal(t, int64(3_336_933), *l.PricePerCallMillis, "(10_010_800 + 3/2) / 3")
}

// --- #26 图片无按张价 → 快照 NULL（纯图分支别名 nil） ---

func TestApplyBillingImageNoPriceKeepsSnapshotNull(t *testing.T) {
	p := toolTestProxy(t, toolBillingPrices(t), nil) // gpt-4o 无 PricePerImage
	l := toolBillingLog(2, domain.ToolCallCounts{})
	p.applyBilling(t.Context(), l, 0, nil)

	require.Equal(t, int64(130), l.Cost, "无按张价 → 图分量 0（token 照常）")
	require.Equal(t, int64(2), l.CallCount)
	require.Nil(t, l.PricePerCallMillis)
}

// --- #27 中止行同样计工具分量 ---

func TestApplyBillingToolComponentOnAbortRow(t *testing.T) {
	p := toolTestProxy(t, toolBillingPrices(t), nil)
	l := toolBillingLog(0, domain.ToolCallCounts{WebSearch: 1})
	l.ErrorType = domain.ErrAbort
	l.StatusCode = 200
	p.applyBilling(t.Context(), l, 0, nil)

	require.Equal(t, int64(10_000_130), l.Cost, "abort 行 = token + 工具（已交付 attempt 照常计费）")
	require.Equal(t, int64(1), l.CallCount)
}

// --- #28 模型无价：no_price 早退，工具价一次都不查 ---

func TestApplyBillingNoPriceSkipsTools(t *testing.T) {
	prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{}}
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	p := &Proxy{bill: &BillingHooks{Resolver: prices, Balances: bal}}

	l := toolBillingLog(0, domain.ToolCallCounts{WebSearch: 2, FileSearch: 1})
	p.applyBilling(t.Context(), l, 0, nil)

	require.Equal(t, "no_price", l.BillingTier)
	require.Zero(t, l.Cost)
	require.Nil(t, l.PricePerCallMillis)
	require.Equal(t, 1, prices.call, "R3.4：模型无价早退后不得再查表（工具价解析在模型解析之后）")
}

// --- #29 倍率与免费组 ---

func TestApplyBillingToolMultiplier(t *testing.T) {
	p := toolTestProxy(t, toolBillingPrices(t), map[int64]int{10: 15000}) // 组 10 ×1.5
	l := toolBillingLog(0, domain.ToolCallCounts{WebSearch: 2, FileSearch: 1})
	p.applyBilling(t.Context(), l, 0, nil)
	require.Equal(t, int64(33_750_195), l.Cost, "(130 + 2.25e7) × 1.5")
	require.Equal(t, int64(22_500_130), l.RawCost, "raw 保留乘前值（免费组也能看实际消耗）")

	free := toolTestProxy(t, toolBillingPrices(t), map[int64]int{10: 0})
	lf := toolBillingLog(0, domain.ToolCallCounts{WebSearch: 2, FileSearch: 1})
	free.applyBilling(t.Context(), lf, 0, nil)
	require.Zero(t, lf.Cost, "免费组 cost=0")
	require.Equal(t, int64(22_500_130), lf.RawCost, "免费组 raw 仍为实际消耗")
}

func TestApplyBillingWideCallPrices(t *testing.T) {
	const maxPrice = int64(math.MaxInt64)
	const unit = domain.MoneyUnitsPerUSD
	for _, tc := range []struct {
		name                  string
		price, second, tokens int64
		bp                    int
		raw, cost             int64
		overflow              bool
	}{
		{"explicit free tools", 0, 0, 0, 10000, 0, 0, false},
		{"wide multiplier", 50000 * unit, 50000 * unit, 0, 100000, 100000 * unit, 1000000 * unit, false},
		{"average rounding carry", maxPrice - 1, 1, 0, 10000, maxPrice, maxPrice, false},
		{"tool sum overflow", maxPrice, 1, 0, 10000, 0, 0, true},
		{"tokens plus tools overflow", maxPrice - 1, 1, 1, 10000, 0, 0, true},
		{"multiplier overflow", maxPrice - 1, 1, 0, 20000, maxPrice, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := toolBillingPrices(t)
			entries["web_search"].PricePerCall = &tc.price
			entries["file_search"].PricePerCall = &tc.second
			p := toolTestProxy(t, entries, map[int64]int{10: tc.bp})
			l := toolBillingLog(0, domain.ToolCallCounts{WebSearch: 1, FileSearch: 1})
			l.InputTokens, l.OutputTokens = tc.tokens, 0
			p.applyBilling(t.Context(), l, 0, nil)
			require.Equal(t, tc.raw, l.RawCost)
			require.Equal(t, tc.cost, l.Cost)
			require.Equal(t, tc.overflow, l.BillingTier == "price_overflow")
			require.Equal(t, int64(2), l.CallCount)
			if !tc.overflow {
				require.NotNil(t, l.PricePerCallMillis)
				require.Equal(t, tc.raw/2+tc.raw%2, *l.PricePerCallMillis)
			}
		})
	}
}

func TestApplyBillingOverflowIsNotMissingPrice(t *testing.T) {
	const high = int64(math.MaxInt64)
	entries := toolBillingPrices(t)
	entries[domain.CodexSearchModel] = toolPriceRow(domain.CodexSearchModel, high)
	entries["web_search"].PricePerCall = new(high)
	entries["image"] = &domain.PriceEntry{Mode: domain.PriceModeImage, PricePerImage: new(high)}
	bad := []*domain.PriceVariant{{MultBP: new(20000)}}
	prices := &fakePriceLookup{entries: entries, variants: map[string][]*domain.PriceVariant{
		domain.CodexSearchModel: bad, "web_search": bad, "image": bad,
	}}
	p := &Proxy{bill: &BillingHooks{Resolver: prices, Balances: gpUnitBalances(t, nil)}}
	for _, l := range []*domain.UsageLog{
		{Format: domain.FormatOpenAISearch, CallCount: 1},
		{Format: domain.FormatOpenAIImages, Model: "image", ImageCalls: 1, CallCount: 1},
		toolBillingLog(0, domain.ToolCallCounts{WebSearch: 1}),
	} {
		p.applyBilling(t.Context(), l, 0, nil)
		require.Equal(t, "price_overflow", l.BillingTier, l.Format)
		require.Zero(t, l.RawCost)
		require.Zero(t, l.Cost)
		require.Nil(t, l.PricePerCallMillis, "no search fallback on overflow")
		require.Equal(t, int64(1), l.CallCount)
	}
	// All three prices are resolved but an unused tool must not invalidate a bill.
	l := toolBillingLog(0, domain.ToolCallCounts{FileSearch: 1})
	p.applyBilling(t.Context(), l, 0, nil)
	require.Equal(t, 130+domain.DefaultFileSearchToolCallPriceMillis, l.Cost)
}

// --- #30 快照分支分配：纯图/纯工具单类 0，混合 1 ---

func TestApplyBillingSnapshotAllocs(t *testing.T) {
	prices := toolBillingPrices(t)
	v := int64(5400)
	prices["gpt-4o"].PricePerImage = &v
	// 固定价快照解析器：map 读零分配，把分配面收窄到快照分支本身。
	fixed := fixedToolPrices{
		"gpt-4o": {
			Mode: domain.PriceModeToken, InputPerM: new(int64(1e7)), OutputPerM: new(int64(2e7)),
			PricePerImage: &v,
		},
		"web_search": {Mode: domain.PriceModeCall, PricePerCall: new(int64(1000))},
	}

	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	p := &Proxy{bill: &BillingHooks{Resolver: fixed, Balances: bal}}

	cases := []struct {
		name  string
		calls int64
		tools domain.ToolCallCounts
		want  float64
	}{
		{"纯图：别名 rp.PricePerImage", 2, domain.ToolCallCounts{}, 0},
		{"纯工具单类：别名该行指针", 0, domain.ToolCallCounts{WebSearch: 1}, 0},
		{"混合（图+工具）：生效均价 1 alloc", 1, domain.ToolCallCounts{WebSearch: 1}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := toolBillingLog(tc.calls, tc.tools)
			allocs := testing.AllocsPerRun(50, func() { p.applyBilling(t.Context(), l, 0, nil) })
			require.Equal(t, tc.want, allocs, "快照分支分配口径（R4.3）")
			require.NotNil(t, l.PricePerCallMillis)
		})
	}
}

// fixedToolPrices 固定价快照解析器（零分配 map 读）。
type fixedToolPrices map[string]domain.ResolvedPrices

func (f fixedToolPrices) PrecheckPricesForGroup(_ int64, model, _ string, _ time.Time, format domain.RequestFormat) domain.PriceStatus {
	rp, ok := f[model]
	return rp.PriceStatus(format, ok)
}

func (f fixedToolPrices) ResolvePricesForGroup(_ int64, model string, _ int64, _ string, _ time.Time) (domain.ResolvedPrices, bool) {
	rp, ok := f[model]
	return rp, ok
}

// --- #31 buildLog：CallCount ≡ ImageCalls + ToolCalls.Total() ---

func TestBuildLogCallCountEqualsComponents(t *testing.T) {
	p := &Proxy{}
	cases := []struct {
		name  string
		calls int64
		tools domain.ToolCallCounts
		want  int64
	}{
		{"零", 0, domain.ToolCallCounts{}, 0},
		{"纯图", 2, domain.ToolCallCounts{}, 2},
		{"纯工具", 0, domain.ToolCallCounts{WebSearch: 1, FileSearch: 2, WebFetch: 3}, 6},
		{"混合", 2, domain.ToolCallCounts{WebSearch: 1, FileSearch: 1}, 4},
		{"每类钳制（三类合计 3×上限）", 0,
			domain.ToolCallCounts{WebSearch: 1e9, FileSearch: 1e9, WebFetch: 1e9}, 3 * domain.MaxToolCallCountPerAttempt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := p.buildLog("r1", 1, 2, "m", "", domain.FormatOpenAIResponses, 200, domain.ErrNone,
				usageTuple{calls: tc.calls, tools: tc.tools}, time.Now())
			require.Equal(t, tc.want, l.CallCount)
			require.Equal(t, tc.calls, l.ImageCalls)
			require.Equal(t, l.CallCount, l.ImageCalls+l.ToolCalls.Total(),
				"CallCount ≡ ImageCalls + ToolCalls.Total()（自审问题 1）")
			require.LessOrEqual(t, l.ToolCalls.WebSearch, domain.MaxToolCallCountPerAttempt)
			require.LessOrEqual(t, l.ToolCalls.FileSearch, domain.MaxToolCallCountPerAttempt)
			require.LessOrEqual(t, l.ToolCalls.WebFetch, domain.MaxToolCallCountPerAttempt)
		})
	}
}
