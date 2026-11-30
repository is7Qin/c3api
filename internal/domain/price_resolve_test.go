// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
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
	rp, ok := ResolveEntryPrices(entry, variants, nil, "auto", 0, time.Now())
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
	rp, ok := ResolveEntryPrices(entry, variants, nil, "auto", 0, time.Now())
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
	rp, ok := ResolveEntryPrices(entry, variants, nil, "auto", 0, time.Now())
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
	rp, ok := ResolveEntryPrices(entry, variants, nil, "ultrafast", 1000, time.Now())
	require.True(t, ok)
	require.NotNil(t, rp.VariantSeq)
	require.Equal(t, 3, *rp.VariantSeq, "ultrafast 变体（seq 3）")
	require.Equal(t, ultraIn, *rp.InputPerM)
	require.Equal(t, ultraOut, *rp.OutputPerM)
	require.Equal(t, ultraRead, *rp.CacheReadPerM)
	require.Equal(t, ultraCreation, *rp.CacheWritePerM)

	// tier=auto 且 promptTokens ≥ above 阈值：命中无条件 above 变体
	rp, ok = ResolveEntryPrices(entry, variants, nil, "auto", 300000, time.Now())
	require.True(t, ok)
	require.NotNil(t, rp.VariantSeq)
	require.Equal(t, 4, *rp.VariantSeq, "auto 不命中任何 tier 变体，落 above")
	require.Equal(t, aboveIn, *rp.InputPerM)
	require.Equal(t, aboveOut, *rp.OutputPerM)
}

func TestResolveEntryPrices_MultBPClamp(t *testing.T) {
	base := int64(1000000)
	entry := &PriceEntry{Model: "m", Mode: PriceModeToken, InputPerM: new(base), OutputPerM: new(base)}
	// large valid price with mult 100000 should stay non-negative (no overflow wrap)
	large := int64(1_000_000_000)
	entry2 := &PriceEntry{Model: "m2", Mode: PriceModeToken, InputPerM: new(large), OutputPerM: new(large)}
	variants := []*PriceVariant{{Model: "m2", Seq: 1, MultBP: new(100000)}}
	rp, ok := ResolveEntryPrices(entry2, variants, nil, "auto", 0, time.Now())
	require.True(t, ok)
	require.NotNil(t, rp.InputPerM)
	require.GreaterOrEqual(t, *rp.InputPerM, int64(0))
	// mult negative should be clamped to 0 => price 0, not negative
	variantsNeg := []*PriceVariant{{Model: "m", Seq: 1, MultBP: new(-5000)}}
	rp, ok = ResolveEntryPrices(entry, variantsNeg, nil, "auto", 0, time.Now())
	require.True(t, ok)
	require.NotNil(t, rp.InputPerM)
	require.Equal(t, int64(0), *rp.InputPerM)
	// mult >100000 should be clamped to 100000
	variantsHuge := []*PriceVariant{{Model: "m", Seq: 1, MultBP: new(999999)}}
	rp, ok = ResolveEntryPrices(entry, variantsHuge, nil, "auto", 0, time.Now())
	require.True(t, ok)
	require.NotNil(t, rp.InputPerM)
	// 100000 means ×10: 1_000_000 *10 =10_000_000
	require.Equal(t, int64(10000000), *rp.InputPerM)
	// mult 5000 means ×0.5 (with round): 1_000_000*5000/10000=500000
	variantsHalf := []*PriceVariant{{Model: "m", Seq: 1, MultBP: new(5000)}}
	rp, ok = ResolveEntryPrices(entry, variantsHalf, nil, "auto", 0, time.Now())
	require.True(t, ok)
	require.Equal(t, int64(500000), *rp.InputPerM)
}
