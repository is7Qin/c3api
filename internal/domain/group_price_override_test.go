// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

// 分组级价格覆盖（spec 2026-11-30 group-price-override §4.2/§4.3 r4.5）的 domain 面：
// 类型语义（无条件/条件规则视图）+ 售价面解析核 `ResolveEntryPricesForGroup` 的覆盖层语义。
//
// **S0 严格短路**（§0/§4.3）：成本面 `ResolveEntryPrices` 保持 BASE 签名与函数体逐字节
// 不变；`override == nil` 时 `ForGroup` 在第一判断直接短路回 BASE 实现（0 分配）。
// 本文件同时承载 BASE 行为对照：legacyResolveEntryPrices 是 BASE 实现的逐字副本，
// `TestResolveEntryPricesExtractionParity` 用它钉住「成本面函数体不得漂移」。

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func strPtrD(v string) *string { return new(v) }

// fixedAt 是固定注入时间（周一 12:00 UTC）：周一 = Weekday 1，dow_mask 位 1；
// 12:00 = 720 分钟，便于时间窗用例。
func fixedAt() time.Time { return time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC) }

// --- 类型语义 ---------------------------------------------------------------

func TestGroupPriceOverrideUnconditionalRule(t *testing.T) {
	require.Nil(t, (*GroupPriceOverride)(nil).UnconditionalRule(), "nil receiver 必须安全")

	cond := &PriceVariant{Model: "m", Seq: 1, ServiceTier: strPtrD("priority"), SetInputPerM: int64PtrD(1)}
	uncond := &PriceVariant{Model: "m", Seq: 2, SetOutputPerM: int64PtrD(2)}

	o := &GroupPriceOverride{Model: "m", Rules: []*PriceVariant{cond, uncond}}
	require.Same(t, uncond, o.UnconditionalRule(), "返回首条条件全空规则")

	onlyCond := &GroupPriceOverride{Model: "m", Rules: []*PriceVariant{cond}}
	require.Nil(t, onlyCond.UnconditionalRule(), "无条件规则不存在时返回 nil")

	// 每个条件字段单独非空都不算无条件；nil 规则条目跳过。
	conditionalFields := []*PriceVariant{
		{Seq: 1, CtxMin: int64PtrD(1)},
		{Seq: 2, CtxMax: int64PtrD(1)},
		{Seq: 3, TimeStart: strPtrD("09:00")},
		{Seq: 4, TimeEnd: strPtrD("17:00")},
		{Seq: 5, DowMask: intPtrD(1)},
	}
	mixed := &GroupPriceOverride{Model: "m", Rules: append([]*PriceVariant{nil}, conditionalFields...)}
	require.Nil(t, mixed.UnconditionalRule(), "任一条件非空即非无条件（nil 条目跳过）")
}

func TestGroupPriceOverrideConditionalRules(t *testing.T) {
	require.Nil(t, (*GroupPriceOverride)(nil).ConditionalRules(), "nil receiver 必须安全")
	require.Nil(t, (&GroupPriceOverride{}).ConditionalRules(), "空规则集返回 nil")

	uncond := &PriceVariant{Seq: 1, SetInputPerM: int64PtrD(1)}
	condA := &PriceVariant{Seq: 2, ServiceTier: strPtrD("priority")}
	condB := &PriceVariant{Seq: 3, CtxMin: int64PtrD(100)}
	o := &GroupPriceOverride{Model: "m", Rules: []*PriceVariant{uncond, nil, condA, condB}}
	got := o.ConditionalRules()
	require.Equal(t, []*PriceVariant{condA, condB}, got, "排除无条件与 nil 条目，保持 seq 序")

	// 返回切片不得与快照 Rules 共享底层数组：append/改写元素不影响原配置。
	require.NotSame(t, &o.Rules[0], &got[0], "返回视图必须另起底层数组")
	got[0] = condB
	got = append(got, uncond)
	require.Equal(t, condA, o.ConditionalRules()[0], "调用方改写返回切片不得污染覆盖配置")
	require.Same(t, uncond, o.Rules[0])
}

// --- 成本面：BASE 内联行为对照（S0 函数体不得漂移） -------------------------

// legacyResolveEntryPrices 是 BASE price_resolve.go 的逐字实现（内联基底字面量 +
// 内联首中变体循环）。成本面 ResolveEntryPrices 按 spec §4.3 r4.5 必须与它逐值相等；
// 谁改了 BASE 函数体（想抽 helper/改写语义），`TestResolveEntryPricesExtractionParity`
// 当场变红——这是「成本面函数体 diff=0」之外的第二条行为锚。
func legacyResolveEntryPrices(entry *PriceEntry, variants []*PriceVariant, tier string, promptTokens int64, at time.Time) (ResolvedPrices, bool) {
	if entry == nil {
		return ResolvedPrices{}, false
	}
	rp := ResolvedPrices{
		Mode:           entry.Mode,
		InputPerM:      entry.InputPerM,
		OutputPerM:     entry.OutputPerM,
		CacheReadPerM:  entry.CacheReadPerM,
		CacheWritePerM: entry.CacheWritePerM,
		PricePerCall:   entry.PricePerCall,
		ImgInTokPerM:   entry.ImgInTokPerM,
		ImgOutTokPerM:  entry.ImgOutTokPerM,
		PricePerImage:  entry.PricePerImage,
		Provider:       entry.Provider,
	}
	for _, v := range variants {
		if !variantMatches(v, tier, promptTokens, at) {
			continue
		}
		seq := v.Seq
		rp.VariantSeq = &seq
		if v.MultBP != nil {
			mult := int64(*v.MultBP)
			if mult < 0 {
				mult = 0
			} else if mult > 100000 {
				mult = 100000
			}
			applyMult := func(p **int64) {
				if *p != nil {
					val := (**p*mult + 5000) / 10000
					if val < 0 {
						return
					}
					setInt64Ptr(p, &val)
				}
			}
			applyMult(&rp.InputPerM)
			applyMult(&rp.OutputPerM)
			applyMult(&rp.CacheReadPerM)
			applyMult(&rp.CacheWritePerM)
			applyMult(&rp.PricePerCall)
			applyMult(&rp.ImgInTokPerM)
			applyMult(&rp.ImgOutTokPerM)
			applyMult(&rp.PricePerImage)
		}
		setInt64Ptr(&rp.InputPerM, v.SetInputPerM)
		setInt64Ptr(&rp.OutputPerM, v.SetOutputPerM)
		setInt64Ptr(&rp.CacheReadPerM, v.SetCacheReadPerM)
		setInt64Ptr(&rp.CacheWritePerM, v.SetCacheCreationPerM)
		setInt64Ptr(&rp.PricePerCall, v.SetPricePerCall)
		setInt64Ptr(&rp.ImgInTokPerM, v.SetImgInTokPerM)
		setInt64Ptr(&rp.ImgOutTokPerM, v.SetImgOutTokPerM)
		setInt64Ptr(&rp.PricePerImage, v.SetPricePerImage)
		break
	}
	return rp, true
}

// entryPriceCase 是成本面 fixture 全集（21 例）：覆盖基底/变体条件/多字段 set/
// mult 钳制与取整/各 mode。成本面 legacy 对拍与 ForGroup(nil) parity 共用同一批。
type entryPriceCase struct {
	name     string
	entry    *PriceEntry
	variants []*PriceVariant
	tier     string
	tokens   int64
}

func entryPriceFixtures() []entryPriceCase {
	tokenEntry := &PriceEntry{
		Model: "tok", Mode: PriceModeToken,
		InputPerM: int64PtrD(1_000_000), OutputPerM: int64PtrD(2_000_000),
		CacheReadPerM: int64PtrD(300_000), CacheWritePerM: int64PtrD(400_000),
		Provider: strPtrD("openai"),
	}
	imageEntry := &PriceEntry{
		Model: "img", Mode: PriceModeImage,
		ImgInTokPerM: int64PtrD(100), ImgOutTokPerM: int64PtrD(200), PricePerImage: int64PtrD(300),
	}
	callEntry := &PriceEntry{Model: "call", Mode: PriceModeCall, PricePerCall: int64PtrD(1000)}
	sparseEntry := &PriceEntry{Model: "sparse", Mode: PriceModeToken, InputPerM: int64PtrD(10)}
	return []entryPriceCase{
		{name: "nil entry"},
		{name: "base only", entry: tokenEntry},
		{name: "unconditional variant sets all fields", entry: tokenEntry, variants: []*PriceVariant{
			{Seq: 1, SetInputPerM: int64PtrD(11), SetOutputPerM: int64PtrD(22), SetCacheReadPerM: int64PtrD(33), SetCacheCreationPerM: int64PtrD(44), SetPricePerCall: int64PtrD(55), SetImgInTokPerM: int64PtrD(66), SetImgOutTokPerM: int64PtrD(77), SetPricePerImage: int64PtrD(88)},
		}},
		{name: "mult only", entry: tokenEntry, variants: []*PriceVariant{{Seq: 2, MultBP: intPtrD(5000)}}},
		{name: "mult plus set", entry: tokenEntry, variants: []*PriceVariant{{Seq: 3, MultBP: intPtrD(25000), SetOutputPerM: int64PtrD(42)}}},
		{name: "mult clamp negative", entry: tokenEntry, variants: []*PriceVariant{{Seq: 4, MultBP: intPtrD(-5000)}}},
		{name: "mult clamp huge", entry: tokenEntry, variants: []*PriceVariant{{Seq: 5, MultBP: intPtrD(999999)}}},
		{name: "mult rounding odd", entry: &PriceEntry{Model: "odd", Mode: PriceModeToken, InputPerM: int64PtrD(333), OutputPerM: int64PtrD(1)}, variants: []*PriceVariant{{Seq: 1, MultBP: intPtrD(5000)}}},
		{name: "tier match", entry: tokenEntry, variants: []*PriceVariant{
			{Seq: 1, ServiceTier: strPtrD("priority"), SetInputPerM: int64PtrD(9)},
			{Seq: 2, SetInputPerM: int64PtrD(8)},
		}, tier: "priority"},
		{name: "tier mismatch falls to next", entry: tokenEntry, variants: []*PriceVariant{
			{Seq: 1, ServiceTier: strPtrD("priority"), SetInputPerM: int64PtrD(9)},
			{Seq: 2, SetInputPerM: int64PtrD(8)},
		}, tier: "auto"},
		{name: "ctx_min inclusive", entry: tokenEntry, variants: []*PriceVariant{{Seq: 1, CtxMin: int64PtrD(1000), SetOutputPerM: int64PtrD(1)}}, tokens: 1000},
		{name: "ctx_max exclusive", entry: tokenEntry, variants: []*PriceVariant{{Seq: 1, CtxMax: int64PtrD(1000), SetOutputPerM: int64PtrD(1)}}, tokens: 1000},
		{name: "dow match monday", entry: tokenEntry, variants: []*PriceVariant{{Seq: 1, DowMask: intPtrD(1 << 1), SetInputPerM: int64PtrD(7)}}},
		{name: "dow mismatch tuesday", entry: tokenEntry, variants: []*PriceVariant{{Seq: 1, DowMask: intPtrD(1 << 2), SetInputPerM: int64PtrD(7)}}},
		{name: "time window inside", entry: tokenEntry, variants: []*PriceVariant{{Seq: 1, TimeStart: strPtrD("09:00"), TimeEnd: strPtrD("17:00"), SetInputPerM: int64PtrD(5)}}},
		{name: "time window start only", entry: tokenEntry, variants: []*PriceVariant{{Seq: 1, TimeStart: strPtrD("12:00"), SetInputPerM: int64PtrD(5)}}},
		{name: "time window end only", entry: tokenEntry, variants: []*PriceVariant{{Seq: 1, TimeEnd: strPtrD("12:00"), SetInputPerM: int64PtrD(5)}}},
		{name: "image mode", entry: imageEntry, variants: []*PriceVariant{{Seq: 1, MultBP: intPtrD(5000), SetPricePerImage: int64PtrD(999)}}},
		{name: "call mode", entry: callEntry, variants: []*PriceVariant{{Seq: 1, SetPricePerCall: int64PtrD(2)}}},
		{name: "sparse entry", entry: sparseEntry, variants: []*PriceVariant{{Seq: 1, MultBP: intPtrD(20000)}}},
		{name: "condition only variant records seq", entry: tokenEntry, variants: []*PriceVariant{{Seq: 9, CtxMin: int64PtrD(0)}}},
	}
}

func TestResolveEntryPricesExtractionParity(t *testing.T) {
	at := fixedAt()
	for _, tc := range entryPriceFixtures() {
		t.Run(tc.name, func(t *testing.T) {
			want, wantOK := legacyResolveEntryPrices(tc.entry, tc.variants, tc.tier, tc.tokens, at)
			got, gotOK := ResolveEntryPrices(tc.entry, tc.variants, tc.tier, tc.tokens, at)
			require.Equal(t, wantOK, gotOK, "ok 必须与 BASE 实现一致")
			require.Equal(t, want, got, "ResolvedPrices 必须与 BASE 实现逐值一致")
		})
	}
}

// TestResolveEntryPricesTimeConditionParityAcrossDay 段落回归：时间窗/星期条件在
// 一天 24 个小时上逐值对拍 BASE 实现（含跨午夜窗口）。
func TestResolveEntryPricesTimeConditionParityAcrossDay(t *testing.T) {
	entry := &PriceEntry{Model: "m", Mode: PriceModeToken, InputPerM: int64PtrD(1000), OutputPerM: int64PtrD(2000)}
	variants := []*PriceVariant{
		{Seq: 1, TimeStart: strPtrD("09:00"), TimeEnd: strPtrD("17:00"), SetInputPerM: int64PtrD(1)},
		{Seq: 2, TimeStart: strPtrD("22:00"), TimeEnd: strPtrD("06:00"), SetInputPerM: int64PtrD(2)},
		{Seq: 3, DowMask: intPtrD(1<<1 | 1<<2), SetOutputPerM: int64PtrD(3)},
	}
	days := []time.Time{
		time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC), // 周一
		time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC), // 周二
		time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC), // 周三
		time.Date(2026, 8, 27, 0, 0, 0, 0, time.UTC), // 周四
	}
	for _, day := range days {
		for hour := 0; hour < 24; hour++ {
			at := day.Add(time.Duration(hour) * time.Hour)
			want, wantOK := legacyResolveEntryPrices(entry, variants, "auto", 0, at)
			got, gotOK := ResolveEntryPrices(entry, variants, "auto", 0, at)
			require.Equal(t, wantOK, gotOK, "at=%s ok", at)
			require.Equal(t, want, got, "at=%s ResolvedPrices", at)
		}
	}
}

// --- 售价面：S0 短路 + 分配门 ----------------------------------------------

// TestResolveEntryPricesForGroupNilOverrideParity 钉住 S0 短路语义：override == nil 时
// ForGroup 与成本面 ResolveEntryPrices 对 fixture 全集**逐字段相等**（不是"近似"）。
func TestResolveEntryPricesForGroupNilOverrideParity(t *testing.T) {
	at := fixedAt()
	for _, tc := range entryPriceFixtures() {
		t.Run(tc.name, func(t *testing.T) {
			want, wantOK := ResolveEntryPrices(tc.entry, tc.variants, tc.tier, tc.tokens, at)
			got, gotOK := ResolveEntryPricesForGroup(tc.entry, tc.variants, nil, tc.tier, tc.tokens, at)
			require.Equal(t, wantOK, gotOK)
			require.Equal(t, want, got, "override==nil 必须逐字段等同 ResolveEntryPrices")
		})
	}
}

// TestResolveEntryPricesForGroupDisabledAllocs 是 S0「未启用 0 分配」的机器门：
// 特性未启用（override == nil）时 ForGroup 只做一次 nil 判断并短路回 BASE 内核。
// 夹具取「无变体命中」形态（多数模型形态；BASE 该路径本身 0 分配）。
func TestResolveEntryPricesForGroupDisabledAllocs(t *testing.T) {
	at := fixedAt()
	entry := &PriceEntry{Model: "m", Mode: PriceModeToken, InputPerM: int64PtrD(100000), OutputPerM: int64PtrD(200000), CacheReadPerM: int64PtrD(50000)}
	variants := []*PriceVariant{
		{Seq: 1, ServiceTier: strPtrD("priority"), SetInputPerM: int64PtrD(150000)},
	}

	// 先做一次正确性检查，避免"分配为 0 但路径根本没走"。
	rp, ok := ResolveEntryPricesForGroup(entry, variants, nil, "auto", 0, at)
	require.True(t, ok)
	require.Nil(t, rp.VariantSeq, "tier 不命中 ⇒ 无变体 seq")
	require.Equal(t, int64(100000), *rp.InputPerM)

	const runs = 100
	allocs := testing.AllocsPerRun(runs, func() {
		_, _ = ResolveEntryPricesForGroup(entry, variants, nil, "auto", 0, at)
	})
	require.Zero(t, allocs, "未启用（override==nil）ForGroup 必须 0 分配（实测 %v）", allocs)
}

// TestResolveEntryPricesForGroupRuleMissAllocs 钉住「有覆盖但条件规则不命中」0 分配：
// 只做 firstMatch 扫描（≤16 条），不产生切片/新指针。
func TestResolveEntryPricesForGroupRuleMissAllocs(t *testing.T) {
	at := fixedAt()
	entry := &PriceEntry{Model: "m", Mode: PriceModeToken, InputPerM: int64PtrD(100000), OutputPerM: int64PtrD(200000)}
	override := &GroupPriceOverride{Model: "m", Rules: []*PriceVariant{
		{Seq: 1, ServiceTier: strPtrD("priority"), SetInputPerM: int64PtrD(1)},
		{Seq: 2, CtxMin: int64PtrD(10000), SetOutputPerM: int64PtrD(2)},
	}}

	rp, ok := ResolveEntryPricesForGroup(entry, nil, override, "auto", 0, at)
	require.True(t, ok)
	require.Equal(t, int64(100000), *rp.InputPerM, "条件规则不命中 ⇒ 保持全局基底")

	const runs = 100
	allocs := testing.AllocsPerRun(runs, func() {
		_, _ = ResolveEntryPricesForGroup(entry, nil, override, "auto", 0, at)
	})
	require.Zero(t, allocs, "组规则未命中必须 0 分配（实测 %v）", allocs)
}

// TestResolveEntryPricesStandaloneAllocs 钉住自立价路径的分量分配口径（指针排除
// 无条件规则，不调用 ConditionalRules()）：
//
//	token: input+output = 2；call: price_per_call = 1；image: k 个非 nil 图像字段。
func TestResolveEntryPricesStandaloneAllocs(t *testing.T) {
	at := fixedAt()
	cases := []struct {
		name     string
		override *GroupPriceOverride
		want     float64
	}{
		{
			name: "token synthetic base pays input+output",
			override: &GroupPriceOverride{Model: "m", Mode: new(PriceModeToken), Rules: []*PriceVariant{
				{Seq: 1, SetInputPerM: int64PtrD(100), SetOutputPerM: int64PtrD(200)},
			}},
			want: 2,
		},
		{
			name: "call synthetic base pays per_call",
			override: &GroupPriceOverride{Model: "m", Mode: new(PriceModeCall), Rules: []*PriceVariant{
				{Seq: 1, SetPricePerCall: int64PtrD(999)},
			}},
			want: 1,
		},
		{
			name: "image synthetic base pays k image components",
			override: &GroupPriceOverride{Model: "m", Mode: new(PriceModeImage), Rules: []*PriceVariant{
				{Seq: 1, SetImgInTokPerM: int64PtrD(10), SetPricePerImage: int64PtrD(20)},
			}},
			want: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rp, ok := ResolveEntryPricesForGroup(nil, nil, tc.override, "auto", 0, at)
			require.True(t, ok, "自立价必须可计价")
			require.Equal(t, *tc.override.Mode, rp.Mode)
			require.Nil(t, rp.VariantSeq, "自立价不写 VariantSeq")

			const runs = 100
			allocs := testing.AllocsPerRun(runs, func() {
				_, _ = ResolveEntryPricesForGroup(nil, nil, tc.override, "auto", 0, at)
			})
			require.Equal(t, tc.want, allocs, "自立价分配数必须等于非 nil set 分量数")
		})
	}
}

// --- 售价面：覆盖层语义（ForGroup 启用分支） --------------------------------

func TestResolveEntryPricesForGroupLayerOrder(t *testing.T) {
	at := fixedAt()
	entry := &PriceEntry{Model: "m", Mode: PriceModeToken, InputPerM: int64PtrD(100000), OutputPerM: int64PtrD(200000)}
	variants := []*PriceVariant{
		{Model: "m", Seq: 1, SetInputPerM: int64PtrD(150000)}, // 全局变体先应用
	}
	override := &GroupPriceOverride{Model: "m", Rules: []*PriceVariant{
		{Model: "m", Seq: 1, MultBP: intPtrD(5000), SetOutputPerM: int64PtrD(300000)}, // 组规则后叠加
	}}
	rp, ok := ResolveEntryPricesForGroup(entry, variants, override, "auto", 0, at)
	require.True(t, ok)
	require.Equal(t, PriceModeToken, rp.Mode)
	// 组 mult 作用在「全局变体 set 之后」的 input 上：150000*0.5 = 75000；
	// output 未被变体覆盖，仍为 200000，被组 mult 乘成 100000，再被组 set 覆盖为 300000。
	require.Equal(t, int64(75000), *rp.InputPerM, "组 mult 必须作用在全局变体结果之上")
	require.Equal(t, int64(300000), *rp.OutputPerM, "组 set_* 是组层内的最后一步")
	require.NotNil(t, rp.VariantSeq)
	require.Equal(t, 1, *rp.VariantSeq, "VariantSeq 只记录全局变体 seq")
}

func TestResolveEntryPricesForGroupOnlyMultOnTop(t *testing.T) {
	at := fixedAt()
	entry := &PriceEntry{
		Model: "m", Mode: PriceModeToken,
		InputPerM: int64PtrD(1000), OutputPerM: int64PtrD(2000), CacheReadPerM: int64PtrD(4000),
	}
	override := &GroupPriceOverride{Model: "m", Rules: []*PriceVariant{{Seq: 1, MultBP: intPtrD(5000)}}}
	rp, ok := ResolveEntryPricesForGroup(entry, nil, override, "auto", 0, at)
	require.True(t, ok)
	require.Equal(t, int64(500), *rp.InputPerM)
	require.Equal(t, int64(1000), *rp.OutputPerM)
	require.Equal(t, int64(2000), *rp.CacheReadPerM)
	require.Nil(t, rp.VariantSeq, "组规则命中不写 VariantSeq")
}

func TestResolveEntryPricesForGroupConditionalFirstMatch(t *testing.T) {
	at := fixedAt()
	entry := &PriceEntry{Model: "m", Mode: PriceModeToken, InputPerM: int64PtrD(1000), OutputPerM: int64PtrD(2000)}
	override := &GroupPriceOverride{Model: "m", Rules: []*PriceVariant{
		{Seq: 1, ServiceTier: strPtrD("priority"), SetInputPerM: int64PtrD(111)},
		{Seq: 2, CtxMin: int64PtrD(1000), SetInputPerM: int64PtrD(222)},
		{Seq: 3, SetInputPerM: int64PtrD(333)},
	}}
	// 优先级档命中 seq1（条件首中）。
	rp, ok := ResolveEntryPricesForGroup(entry, nil, override, "priority", 0, at)
	require.True(t, ok)
	require.Equal(t, int64(111), *rp.InputPerM)
	// auto + 长上下文命中 seq2。
	rp, ok = ResolveEntryPricesForGroup(entry, nil, override, "auto", 2000, at)
	require.True(t, ok)
	require.Equal(t, int64(222), *rp.InputPerM)
	// auto + 短上下文落到兜底无条件规则 seq3。
	rp, ok = ResolveEntryPricesForGroup(entry, nil, override, "auto", 0, at)
	require.True(t, ok)
	require.Equal(t, int64(333), *rp.InputPerM)
}

// TestResolveEntryPricesForGroupRuleMultClamp 覆盖 applyEffect 在**组规则层**的
// mult_bp 钳制（[0,100000]）与取整分支（双审 r1 M-5 / r2 code m5）：
// 合法写面可出现任意 0..100000 的 mult，钳制分支只服务 DB 手改（§4.5 ④f 等防御）。
func TestResolveEntryPricesForGroupRuleMultClamp(t *testing.T) {
	at := fixedAt()
	cases := []struct {
		name string
		mult int
		in   int64
		want int64
	}{
		{name: "negative clamps to zero", mult: -5000, in: 1000, want: 0},
		{name: "huge clamps to 100000", mult: 200000, in: 1000, want: 10000},
		{name: "rounding half up", mult: 5000, in: 333, want: 167},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mult := tc.mult // 每子用例取址，避免共享 range 变量
			entry := &PriceEntry{Model: "m", Mode: PriceModeToken, InputPerM: int64PtrD(tc.in)}
			override := &GroupPriceOverride{Model: "m", Rules: []*PriceVariant{{Seq: 1, MultBP: &mult}}}
			rp, ok := ResolveEntryPricesForGroup(entry, nil, override, "auto", 0, at)
			require.True(t, ok)
			require.Equal(t, tc.want, *rp.InputPerM)
			require.Nil(t, rp.OutputPerM, "未定价分量不被 mult 触碰")
			require.Nil(t, rp.VariantSeq, "组规则命中不写 VariantSeq")
			require.Equal(t, PriceModeToken, rp.Mode)
		})
	}

	// 自立价防御：写面 ④f 禁止自立价规则带 mult_bp；若 DB 手改带上，mult 在合成
	// 基底（尚无已定价字段）上是 no-op，set_* 值仍按原样生效、不产生错价。
	t.Run("standalone unconditional mult is no-op defense", func(t *testing.T) {
		override := &GroupPriceOverride{Model: "m", Mode: new(PriceModeToken), Rules: []*PriceVariant{
			{Seq: 1, MultBP: intPtrD(5000), SetInputPerM: int64PtrD(100), SetOutputPerM: int64PtrD(200)},
		}}
		rp, ok := ResolveEntryPricesForGroup(nil, nil, override, "auto", 0, at)
		require.True(t, ok)
		require.Equal(t, int64(100), *rp.InputPerM, "自立价 mult 防御性 no-op")
		require.Equal(t, int64(200), *rp.OutputPerM)
	})
}

func TestResolveEntryPricesForGroupNoRuleHit(t *testing.T) {
	at := fixedAt()
	entry := &PriceEntry{Model: "m", Mode: PriceModeToken, InputPerM: int64PtrD(1000), OutputPerM: int64PtrD(2000)}
	variants := []*PriceVariant{{Seq: 1, SetInputPerM: int64PtrD(1500)}}
	override := &GroupPriceOverride{Model: "m", Rules: []*PriceVariant{
		{Seq: 1, ServiceTier: strPtrD("flex"), SetInputPerM: int64PtrD(42)},
	}}
	rp, ok := ResolveEntryPricesForGroup(entry, variants, override, "auto", 0, at)
	require.True(t, ok)
	require.Equal(t, int64(1500), *rp.InputPerM, "组规则无命中 ⇒ 只保留全局变体结果")
	require.Equal(t, int64(2000), *rp.OutputPerM)
	require.Equal(t, 1, *rp.VariantSeq)
}

func TestResolveEntryPricesForGroupFieldInheritance(t *testing.T) {
	at := fixedAt()
	entry := &PriceEntry{Model: "m", Mode: PriceModeToken, InputPerM: int64PtrD(1000), OutputPerM: int64PtrD(2000), CacheReadPerM: int64PtrD(3000)}
	override := &GroupPriceOverride{Model: "m", Rules: []*PriceVariant{{Seq: 1, SetCacheReadPerM: int64PtrD(777)}}}
	rp, ok := ResolveEntryPricesForGroup(entry, nil, override, "auto", 0, at)
	require.True(t, ok)
	require.Equal(t, int64(1000), *rp.InputPerM, "未提及字段继承下层")
	require.Equal(t, int64(2000), *rp.OutputPerM)
	require.Equal(t, int64(777), *rp.CacheReadPerM)
}

func TestResolveEntryPricesForGroupEmptyRules(t *testing.T) {
	at := fixedAt()
	entry := &PriceEntry{Model: "m", Mode: PriceModeToken, InputPerM: int64PtrD(1000), OutputPerM: int64PtrD(2000)}
	variants := []*PriceVariant{{Seq: 1, SetInputPerM: int64PtrD(1500)}}

	base, ok := ResolveEntryPrices(entry, variants, "auto", 0, at)
	require.True(t, ok)
	for _, override := range []*GroupPriceOverride{
		nil,
		{Model: "m"},
		{Model: "m", Rules: []*PriceVariant{}},
	} {
		got, gotOK := ResolveEntryPricesForGroup(entry, variants, override, "auto", 0, at)
		require.True(t, gotOK)
		require.Equal(t, base, got, "空规则集 = 无效果，与 nil override 等价")
	}
}

// TestResolveEntryPricesForGroupStaleModeIgnoredWithEntry 钉住 §4.4.5/§4.4.8 的 mode
// 时间轴不变量：全局基底存在时 override.Mode 一律忽略（陈旧自立价行 tolerated），但
// 规则层（含无条件规则）照常作为普通规则层参与首中。
func TestResolveEntryPricesForGroupStaleModeIgnoredWithEntry(t *testing.T) {
	at := fixedAt()
	entry := &PriceEntry{Model: "m", Mode: PriceModeCall, PricePerCall: int64PtrD(1000)}
	override := &GroupPriceOverride{
		Model: "m",
		Mode:  new(PriceModeToken), // 陈旧/矛盾：基底存在时必须忽略
		Rules: []*PriceVariant{{Seq: 1, SetPricePerCall: int64PtrD(2500)}},
	}
	rp, ok := ResolveEntryPricesForGroup(entry, nil, override, "auto", 0, at)
	require.True(t, ok)
	require.Equal(t, PriceModeCall, rp.Mode, "全局基底存在 ⇒ 忽略 override.Mode")
	require.Equal(t, int64(2500), *rp.PricePerCall, "无条件规则作为普通规则层照常命中")
}

func TestResolveEntryPricesForGroupStandaloneSyntheticBase(t *testing.T) {
	at := fixedAt()
	override := &GroupPriceOverride{
		Model: "solo",
		Mode:  new(PriceModeToken),
		Rules: []*PriceVariant{
			{Model: "solo", Seq: 1, CtxMin: int64PtrD(1000), SetCacheReadPerM: int64PtrD(50)},
			{Model: "solo", Seq: 2, SetInputPerM: int64PtrD(100), SetOutputPerM: int64PtrD(200)},
		},
	}

	// 短上下文：无条件规则合成基底（input+output 可定价），条件规则不命中。
	rp, ok := ResolveEntryPricesForGroup(nil, nil, override, "auto", 0, at)
	require.True(t, ok, "自立价：全局无 entry 但组配置完整 ⇒ 可计价（不 402）")
	require.Equal(t, PriceModeToken, rp.Mode)
	require.Equal(t, int64(100), *rp.InputPerM)
	require.Equal(t, int64(200), *rp.OutputPerM)
	require.Nil(t, rp.CacheReadPerM, "条件规则未命中")
	require.Nil(t, rp.VariantSeq, "自立价不写 VariantSeq")

	// 长上下文：条件规则叠加在合成基底上。
	rp, ok = ResolveEntryPricesForGroup(nil, nil, override, "auto", 2000, at)
	require.True(t, ok)
	require.Equal(t, int64(100), *rp.InputPerM)
	require.Equal(t, int64(50), *rp.CacheReadPerM, "条件规则叠加在合成基底上")
}

func TestResolveEntryPricesForGroupStandaloneModes(t *testing.T) {
	at := fixedAt()

	// call：按次价。
	callOverride := &GroupPriceOverride{
		Model: "m", Mode: new(PriceModeCall),
		Rules: []*PriceVariant{{Seq: 1, SetPricePerCall: int64PtrD(999)}},
	}
	rp, ok := ResolveEntryPricesForGroup(nil, nil, callOverride, "auto", 0, at)
	require.True(t, ok)
	require.Equal(t, PriceModeCall, rp.Mode)
	require.Equal(t, int64(999), *rp.PricePerCall)

	// image：任一图像分量即可定价。
	imageOverride := &GroupPriceOverride{
		Model: "m", Mode: new(PriceModeImage),
		Rules: []*PriceVariant{{Seq: 1, SetImgInTokPerM: int64PtrD(10), SetPricePerImage: int64PtrD(20)}},
	}
	rp, ok = ResolveEntryPricesForGroup(nil, nil, imageOverride, "auto", 0, at)
	require.True(t, ok)
	require.Equal(t, PriceModeImage, rp.Mode)
	require.Equal(t, int64(10), *rp.ImgInTokPerM)
	require.Equal(t, int64(20), *rp.PricePerImage)
}

func TestResolveEntryPricesForGroupStandaloneDefenses(t *testing.T) {
	at := fixedAt()
	cases := []struct {
		name     string
		override *GroupPriceOverride
	}{
		{name: "nil override", override: nil},
		{name: "patch-type override without base", override: &GroupPriceOverride{
			Model: "m",
			Rules: []*PriceVariant{{Seq: 1, SetInputPerM: int64PtrD(1), SetOutputPerM: int64PtrD(2)}},
		}},
		{name: "mode without unconditional rule", override: &GroupPriceOverride{
			Model: "m", Mode: new(PriceModeToken),
			Rules: []*PriceVariant{{Seq: 1, CtxMin: int64PtrD(1), SetInputPerM: int64PtrD(1), SetOutputPerM: int64PtrD(2)}},
		}},
		{name: "token base missing output", override: &GroupPriceOverride{
			Model: "m", Mode: new(PriceModeToken),
			Rules: []*PriceVariant{{Seq: 1, SetInputPerM: int64PtrD(1)}},
		}},
		{name: "call base missing per_call", override: &GroupPriceOverride{
			Model: "m", Mode: new(PriceModeCall),
			Rules: []*PriceVariant{{Seq: 1, SetInputPerM: int64PtrD(1)}},
		}},
		{name: "image base with token-only field", override: &GroupPriceOverride{
			Model: "m", Mode: new(PriceModeImage),
			Rules: []*PriceVariant{{Seq: 1, SetInputPerM: int64PtrD(1)}},
		}},
		{name: "invalid mode", override: &GroupPriceOverride{
			Model: "m", Mode: new(PriceMode("bogus")),
			Rules: []*PriceVariant{{Seq: 1, SetInputPerM: int64PtrD(1), SetOutputPerM: int64PtrD(2)}},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rp, ok := ResolveEntryPricesForGroup(nil, nil, tc.override, "auto", 0, at)
			require.False(t, ok, "不可定价 ⇒ false（402 语义），不得错价")
			require.Equal(t, ResolvedPrices{}, rp)
		})
	}
}

// TestFirstMatchReusesVariantMatches 钉住首中语义 = 按序第一条 variantMatches 为真
// （ForGroup 组规则层复用同一 matcher）。
func TestFirstMatchReusesVariantMatches(t *testing.T) {
	at := fixedAt()
	list := []*PriceVariant{
		nil,
		{Seq: 1, ServiceTier: strPtrD("priority")},
		{Seq: 2, CtxMin: int64PtrD(500)},
		{Seq: 3, SetInputPerM: int64PtrD(1)},
	}
	for _, tc := range []struct {
		tier   string
		tokens int64
		want   *PriceVariant
	}{
		{tier: "auto", tokens: 0, want: list[3]},
		{tier: "auto", tokens: 500, want: list[2]},
		{tier: "priority", tokens: 0, want: list[1]},
	} {
		var first *PriceVariant
		for _, v := range list {
			if v != nil && variantMatches(v, tc.tier, tc.tokens, at) {
				first = v
				break
			}
		}
		require.Same(t, first, firstMatch(list, tc.tier, tc.tokens, at))
	}
	require.Nil(t, firstMatch(nil, "auto", 0, at))
}
