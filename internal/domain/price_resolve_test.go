// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

//go:fix inline
func int64PtrD(v int64) *int64 { return new(v) }

//go:fix inline
func intPtrD(v int) *int { return new(v) }

func TestResolveEntryPrices_SetPricePerCall(t *testing.T) {
	entry := &PriceEntry{Model: "search-m", Mode: PriceModeCall, PricePerCall: new(int64(1000))}
	custom := int64(9999)
	variants := []*PriceVariant{{Model: "search-m", Seq: 1, SetPricePerCall: &custom}}
	rp, ok := ResolveEntryPrices(entry, variants, "auto", 0, time.Now())
	require.True(t, ok)
	require.NotNil(t, rp.PricePerCall)
	require.Equal(t, custom, *rp.PricePerCall)
}

func TestResolveEntryPrices_ImageOverrides(t *testing.T) {
	entry := &PriceEntry{Model: "img-m", Mode: PriceModeImage, ImgInTokPerM: new(int64(100)), ImgOutTokPerM: new(int64(200)), PricePerImage: new(int64(300))}
	imgIn := int64(111)
	imgOut := int64(222)
	perImg := int64(333)
	variants := []*PriceVariant{{Model: "img-m", Seq: 1, SetImgInTokPerM: &imgIn, SetImgOutTokPerM: &imgOut, SetPricePerImage: &perImg}}
	rp, ok := ResolveEntryPrices(entry, variants, "auto", 0, time.Now())
	require.True(t, ok)
	require.Equal(t, imgIn, *rp.ImgInTokPerM)
	require.Equal(t, imgOut, *rp.ImgOutTokPerM)
	require.Equal(t, perImg, *rp.PricePerImage)
}

func TestResolveEntryPrices_CacheOverrides(t *testing.T) {
	entry := &PriceEntry{Model: "tok-m", Mode: PriceModeToken, InputPerM: new(int64(1000)), OutputPerM: new(int64(2000)), CacheReadPerM: new(int64(3000)), CacheWritePerM: new(int64(4000))}
	cr := int64(999)
	cw := int64(888)
	variants := []*PriceVariant{{Model: "tok-m", Seq: 1, SetCacheReadPerM: &cr, SetCacheCreationPerM: &cw}}
	rp, ok := ResolveEntryPrices(entry, variants, "auto", 0, time.Now())
	require.True(t, ok)
	require.Equal(t, cr, *rp.CacheReadPerM)
	require.Equal(t, cw, *rp.CacheWritePerM)
	// input/output unchanged
	require.Equal(t, int64(1000), *rp.InputPerM)
}

// TestResolveEntryPricesUltrafastTier ultrafast 独立档解析：tier="ultrafast"
// 命中 ultrafast 变体（不落 priority/flex/above）；tier="auto" 长上下文命中
// 无条件 above 变体（tier 变体不得误命中 auto）。
func TestResolveEntryPricesUltrafastTier(t *testing.T) {
	entry := &PriceEntry{
		Model: "gpt-6.2-sol", Mode: PriceModeToken,
		InputPerM: new(int64(200000)), OutputPerM: new(int64(1000000)),
	}
	priIn := int64(400000)
	flexIn := int64(100000)
	ultraIn, ultraOut := int64(600000), int64(3000000)
	ultraRead, ultraCreation := int64(30000), int64(750000)
	aboveMin := int64(272000)
	aboveIn, aboveOut := int64(400000), int64(1500000)
	variants := []*PriceVariant{
		{Model: "gpt-6.2-sol", Seq: 1, ServiceTier: new("priority"), SetInputPerM: &priIn},
		{Model: "gpt-6.2-sol", Seq: 2, ServiceTier: new("flex"), SetInputPerM: &flexIn},
		{Model: "gpt-6.2-sol", Seq: 3, ServiceTier: new("ultrafast"), SetInputPerM: &ultraIn, SetOutputPerM: &ultraOut, SetCacheReadPerM: &ultraRead, SetCacheCreationPerM: &ultraCreation},
		{Model: "gpt-6.2-sol", Seq: 4, CtxMin: &aboveMin, SetInputPerM: &aboveIn, SetOutputPerM: &aboveOut},
	}

	// tier=ultrafast：命中自己的变体（值 = 该变体 set 值，不落 priority/flex/above）
	rp, ok := ResolveEntryPrices(entry, variants, "ultrafast", 1000, time.Now())
	require.True(t, ok)
	require.NotNil(t, rp.VariantSeq)
	require.Equal(t, 3, *rp.VariantSeq, "ultrafast 变体（seq 3）")
	require.Equal(t, ultraIn, *rp.InputPerM)
	require.Equal(t, ultraOut, *rp.OutputPerM)
	require.Equal(t, ultraRead, *rp.CacheReadPerM)
	require.Equal(t, ultraCreation, *rp.CacheWritePerM)

	// tier=auto 且 promptTokens ≥ above 阈值：命中无条件 above 变体
	rp, ok = ResolveEntryPrices(entry, variants, "auto", 300000, time.Now())
	require.True(t, ok)
	require.NotNil(t, rp.VariantSeq)
	require.Equal(t, 4, *rp.VariantSeq, "auto 不命中任何 tier 变体，落 above")
	require.Equal(t, aboveIn, *rp.InputPerM)
	require.Equal(t, aboveOut, *rp.OutputPerM)
}

func TestResolveEntryPricesWideMultipliers(t *testing.T) {
	base := &PriceEntry{Mode: PriceModeCall, PricePerCall: new(int64(math.MaxInt64)),
		PricePerImage: new(int64(1)), CacheWrite1hPerM: new(int64(math.MaxInt64))}
	half := []*PriceVariant{{MultBP: new(5000)}}
	rp, ok := ResolveEntryPricesForGroup(base, half, &GroupPriceOverride{Rules: half}, "", 0, fixedAt())
	require.True(t, ok)
	require.Equal(t, int64(1)<<61, *rp.PricePerCall, "MaxInt64 / 2 / 2, half-up at each stage")
	require.Equal(t, int64(1), *rp.PricePerImage, "round twice, not once after multiplying factors")
	require.Same(t, base.CacheWrite1hPerM, rp.CacheWrite1hPerM)
	require.Equal(t, int64(math.MaxInt64), *base.PricePerCall)

	// set_* wins even when the unused scaled value would not fit.
	set := []*PriceVariant{{MultBP: new(20000), SetPricePerCall: new(int64(0))}}
	rp, ok = ResolveEntryPrices(base, set, "", 0, fixedAt())
	require.True(t, ok)
	require.NotNil(t, rp.PricePerCall)
	require.Zero(t, *rp.PricePerCall)
}

func TestResolveEntryPricesOverflow(t *testing.T) {
	base := &PriceEntry{Mode: PriceModeCall, PricePerCall: new(int64(math.MaxInt64))}
	double := []*PriceVariant{{MultBP: new(20000)}}
	// An existing base whose global variant overflows must not be mistaken for a missing base.
	standalone := &GroupPriceOverride{Mode: new(PriceModeCall), Rules: []*PriceVariant{{SetPricePerCall: new(int64(50))}}}
	rp, ok := ResolveEntryPricesForGroup(base, double, standalone, "", 0, fixedAt())
	require.False(t, ok)
	require.True(t, rp.Overflow)
	rp, ok = ResolveEntryPricesForGroup(base, nil, &GroupPriceOverride{Rules: double}, "", 0, fixedAt())
	require.False(t, ok)
	require.True(t, rp.Overflow)
	rp, ok = ResolveEntryPrices(nil, nil, "", 0, fixedAt())
	require.False(t, ok)
	require.False(t, rp.Overflow)
}

// 直接断言分界，不用机器耗时判定：不可能首中的规则不能触发下一轮扫描。
func TestFirstMatchPriceProbeBoundaries(t *testing.T) {
	at := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC) // Monday
	fallback := &PriceVariant{MultBP: new(20000)}
	for _, tc := range []struct {
		name string
		rule *PriceVariant
	}{
		{"other tier", &PriceVariant{ServiceTier: new("flex"), CtxMin: new(int64(1))}},
		{"outside window", &PriceVariant{TimeStart: new("18:00"), CtxMin: new(int64(1)), CtxMax: new(int64(9))}},
		{"other weekday", &PriceVariant{DowMask: new(1 << time.Sunday), CtxMax: new(int64(2))}},
		{"empty range", &PriceVariant{CtxMin: new(int64(1)), CtxMax: new(int64(1))}},
		{"reversed range", &PriceVariant{CtxMin: new(int64(2)), CtxMax: new(int64(1))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probe priceProbe
			require.Same(t, fallback, firstMatch([]*PriceVariant{tc.rule, fallback}, nil, "fast", 0, at, &probe))
			require.Zero(t, probe.next)
		})
	}
	future := &PriceVariant{CtxMin: new(int64(4)), CtxMax: new(int64(6))}
	current := &PriceVariant{CtxMax: new(int64(8))}
	rules := []*PriceVariant{future, current, {CtxMin: new(int64(1))}, fallback}
	var probe priceProbe
	require.Same(t, current, firstMatch(rules, nil, "fast", 0, at, &probe))
	require.Equal(t, int64(4), probe.next, "后续规则被遮挡，先于当前首中的规则才可能抢占")
	probe.next = 0
	require.Same(t, future, firstMatch(rules, nil, "fast", 4, at, &probe))
	require.Equal(t, int64(6), probe.next, "当前首中仅在上界退出")
}

func TestPrecheckEntryPricesForGroup(t *testing.T) {
	const high = int64(5_000_000_000_000_000_000)
	entry := &PriceEntry{Mode: PriceModeToken, InputPerM: new(high), OutputPerM: new(int64(1))}
	short := &PriceVariant{CtxMax: new(int64(1)), MultBP: new(20000)}
	fast := &PriceVariant{ServiceTier: new("fast"), MultBP: new(20000)}
	free := &PriceVariant{CtxMin: new(int64(1)), CtxMax: new(int64(2)), SetInputPerM: new(int64(0))}
	group := func(rules ...*PriceVariant) *GroupPriceOverride { return &GroupPriceOverride{Rules: rules} }
	for _, tc := range []struct {
		name     string
		variants []*PriceVariant
		ov       *GroupPriceOverride
		want     PriceStatus
	}{
		{"short only", []*PriceVariant{short}, nil, PriceAvailable},
		{"only middle interval safe", []*PriceVariant{free, fast}, nil, PriceAvailable},
		{"known first hit", []*PriceVariant{fast, free}, nil, PriceOverflow},
		{"other tier cannot shadow", []*PriceVariant{{ServiceTier: new("flex"), CtxMin: new(int64(1)), SetInputPerM: new(int64(0))}, fast}, nil, PriceOverflow},
		{"group cannot fix global overflow", []*PriceVariant{fast}, group(free), PriceOverflow},
		{"group earlier safe hit", nil, group(free, fast), PriceAvailable},
		{"global shields group only for some lengths", []*PriceVariant{free}, group(fast), PriceAvailable},
		{"group overflow on all lengths", []*PriceVariant{short}, group(&PriceVariant{CtxMin: new(int64(1)), MultBP: new(20000)}), PriceOverflow},
		{"second layer scales first layer", []*PriceVariant{{MultBP: new(15000)}}, group(&PriceVariant{MultBP: new(15000)}), PriceOverflow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, PrecheckEntryPricesForGroup(entry, tc.variants, tc.ov, "fast", fixedAt(), FormatOpenAIChat))
		})
	}
	require.Equal(t, PriceMissing, PrecheckEntryPricesForGroup(nil, nil, nil, "", fixedAt(), FormatOpenAIChat))
	require.Equal(t, PriceMissing, PrecheckEntryPricesForGroup(entry, nil, nil, "", fixedAt(), FormatOpenAIImages))
	zero := &PriceVariant{SetPricePerImage: new(int64(0))}
	require.Equal(t, PriceAvailable, PrecheckEntryPricesForGroup(entry, nil, group(zero), "", fixedAt(), FormatOpenAIImages))
	standalone := &GroupPriceOverride{Mode: new(PriceModeImage), Rules: []*PriceVariant{fast, zero}}
	require.Equal(t, PriceAvailable, PrecheckEntryPricesForGroup(nil, nil, standalone, "fast", fixedAt(), FormatOpenAIImages))
	require.Equal(t, PriceOverflow, PrecheckEntryPricesForGroup(entry, []*PriceVariant{short}, nil, "", fixedAt(), FormatOpenAISearch))
	require.Equal(t, high, *entry.InputPerM)
}

func TestResolveEntryPrices_MultBPClamp(t *testing.T) {
	base := int64(1000000)
	entry := &PriceEntry{Model: "m", Mode: PriceModeToken, InputPerM: new(base), OutputPerM: new(base)}
	// large valid price with mult 100000 should stay non-negative (no overflow wrap)
	large := int64(1_000_000_000)
	entry2 := &PriceEntry{Model: "m2", Mode: PriceModeToken, InputPerM: new(large), OutputPerM: new(large)}
	variants := []*PriceVariant{{Model: "m2", Seq: 1, MultBP: new(100000)}}
	rp, ok := ResolveEntryPrices(entry2, variants, "auto", 0, time.Now())
	require.True(t, ok)
	require.NotNil(t, rp.InputPerM)
	require.GreaterOrEqual(t, *rp.InputPerM, int64(0))
	// mult negative should be clamped to 0 => price 0, not negative
	variantsNeg := []*PriceVariant{{Model: "m", Seq: 1, MultBP: new(-5000)}}
	rp, ok = ResolveEntryPrices(entry, variantsNeg, "auto", 0, time.Now())
	require.True(t, ok)
	require.NotNil(t, rp.InputPerM)
	require.Equal(t, int64(0), *rp.InputPerM)
	// mult >100000 should be clamped to 100000
	variantsHuge := []*PriceVariant{{Model: "m", Seq: 1, MultBP: new(999999)}}
	rp, ok = ResolveEntryPrices(entry, variantsHuge, "auto", 0, time.Now())
	require.True(t, ok)
	require.NotNil(t, rp.InputPerM)
	// 100000 means ×10: 1_000_000 *10 =10_000_000
	require.Equal(t, int64(10000000), *rp.InputPerM)
	// mult 5000 means ×0.5 (with round): 1_000_000*5000/10000=500000
	variantsHalf := []*PriceVariant{{Model: "m", Seq: 1, MultBP: new(5000)}}
	rp, ok = ResolveEntryPrices(entry, variantsHalf, "auto", 0, time.Now())
	require.True(t, ok)
	require.Equal(t, int64(500000), *rp.InputPerM)
}
