// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// model_catalog_legacy_test.go：用户面组感知展示投影（PriceDisplaysByGroup）的
// §10.2 五条可机械执行一致性断言（spec group-price-override r4.7）：
//
//  1. 无覆盖等价（回归）：与 test-only 旧参考实现逐字段对拍；孤儿变体仍收录。
//  2. 有覆盖、基底存在：Entry **逐字段显式期望**（禁止用生产 helper 自证）；
//     Variants = 条件规则 ++ 全局变体（顺序/长度/字段）。
//  3. 自立价（基底缺失）：Entry 显式期望 = 内核合成基底；Variants = 条件规则；
//     Entry.Mode = 覆盖 mode。
//  4. mode 时间轴：显示用 base 且忽略陈旧 Mode；读面投影 Mode=null；PUT 归一 NULL。
//  5. 计费/展示同源（前提用例：无全局变体命中且无组条件规则命中）。
//
// 测试纪律：只用 require、无 t.Parallel、无 time.Sleep、固定注入时间。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// displayAt 固定注入时间（展示面自身不注入 at；仅计费侧对照用）。
func displayAt() time.Time { return gpAt() }

// priceDisplayForModelsLegacy 旧 PriceDisplayForModels 的 test-only 参考实现
// （原实现逐字保留；P4 生产侧已删除）：单次快照读，entry+variants 都空 → 跳过，
// 同模型去重，孤儿变体（Entry=nil）仍收录。
func priceDisplayForModelsLegacy(snap *priceSnapshot, models []string) map[string]PriceDisplay {
	if snap == nil {
		return nil
	}
	out := make(map[string]PriceDisplay, len(models))
	for _, m := range models {
		if _, ok := out[m]; ok {
			continue // 同一模型跨组重复：只算一次
		}
		entry := snap.entries[m]
		variants := snap.variants[m]
		if entry == nil && len(variants) == 0 {
			continue
		}
		out[m] = PriceDisplay{Entry: entry, Variants: variants}
	}
	return out
}

// displayFake 展示投影夹具：
//
//	dm-base      token in=1e5 out=2e5 cacheRead=5e4（无全局变体；带元数据）
//	dm-variant   token in=1e5 out=2e5 + 两条全局变体（seq1 priority、seq2 无条件）
//	dm-orphan    仅全局变体（孤儿变体模型：无 entry）
//	dm-call      call perCall=1000（mode 时间轴用例）
//	dm-standalone 全局价表无该模型（自立价覆盖用例）
//
// 覆盖：
//
//	组 7：dm-base（条件 seq1 + 无条件 seq2 带 mult+set）、dm-variant（仅条件规则）、
//	      dm-standalone（mode=token + 条件 + 完整无条件）、dm-call（陈旧 mode=token）
//	组 8：dm-base（不同覆盖价）、dm-standalone（不同自立价）
//	组 9：无覆盖（旧实现等价回归）
func displayFake(t *testing.T) *fakeStore {
	t.Helper()
	fs := newFakeStore()
	ctx := context.Background()
	_, err := fs.UpsertPriceEntriesFromLiteLLM(ctx, []*domain.PriceEntry{
		{ID: 11, Model: "dm-base", Mode: domain.PriceModeToken,
			InputPerM: int64Ptr(100000), OutputPerM: int64Ptr(200000), CacheReadPerM: int64Ptr(50000),
			Provider: new("p"), MaxInputTokens: int64Ptr(128000), MaxOutputTokens: int64Ptr(32000),
			SupportsPromptCaching: new(true), Raw: []byte(`{"src":"test"}`),
			Source:    domain.PricingSourceManual,
			CreatedAt: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
			UpdatedAt: time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)},
		{ID: 12, Model: "dm-variant", Mode: domain.PriceModeToken,
			InputPerM: int64Ptr(100000), OutputPerM: int64Ptr(200000),
			Provider: new("p"), Source: domain.PricingSourceManual},
		{ID: 13, Model: "dm-call", Mode: domain.PriceModeCall,
			PricePerCall: int64Ptr(1000), Source: domain.PricingSourceManual},
	})
	require.NoError(t, err)
	_, err = fs.ReplacePriceVariants(ctx, "dm-variant", []*domain.PriceVariant{
		{Model: "dm-variant", Seq: 1, ServiceTier: new("priority"), SetInputPerM: int64Ptr(150000)},
		{Model: "dm-variant", Seq: 2, SetOutputPerM: int64Ptr(250000)},
	})
	require.NoError(t, err)
	_, err = fs.ReplacePriceVariants(ctx, "dm-orphan", []*domain.PriceVariant{
		{Model: "dm-orphan", Seq: 1, SetInputPerM: int64Ptr(7000)},
	})
	require.NoError(t, err)

	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "dm-base", Rules: []*domain.PriceVariant{
		{Model: "dm-base", Seq: 1, ServiceTier: new("priority"), SetInputPerM: int64Ptr(777)},
		{Model: "dm-base", Seq: 2, MultBP: intPtr(15000), SetInputPerM: int64Ptr(120000)},
	}})
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "dm-variant", Rules: []*domain.PriceVariant{
		{Model: "dm-variant", Seq: 1, ServiceTier: new("flex"), SetOutputPerM: int64Ptr(999)},
	}})
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "dm-standalone",
		Mode: new(domain.PriceModeToken),
		Rules: []*domain.PriceVariant{
			{Model: "dm-standalone", Seq: 1, ServiceTier: new("priority"), SetInputPerM: int64Ptr(100)},
			{Model: "dm-standalone", Seq: 2,
				SetInputPerM: int64Ptr(123000), SetOutputPerM: int64Ptr(456000), SetCacheReadPerM: int64Ptr(7000)},
		}})
	// 陈旧 mode：全局基底存在（call）时 mode 必须被忽略（§4.4.8）。
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 7, Model: "dm-call",
		Mode: new(domain.PriceModeToken),
		Rules: []*domain.PriceVariant{
			{Model: "dm-call", Seq: 1, SetPricePerCall: int64Ptr(2000)},
		}})
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 8, Model: "dm-base", Rules: []*domain.PriceVariant{
		{Model: "dm-base", Seq: 1, SetInputPerM: int64Ptr(888000)},
	}})
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 8, Model: "dm-standalone",
		Mode: new(domain.PriceModeToken),
		Rules: []*domain.PriceVariant{
			{Model: "dm-standalone", Seq: 1, SetInputPerM: int64Ptr(42), SetOutputPerM: int64Ptr(43)},
		}})
	// 组 7/8/9 必须真实存在：管理面读面走 getGroupLive（不存在 ⇒ 404）。
	for i := 1; i <= 9; i++ {
		g, err := fs.CreateGroup(ctx, &domain.Group{Name: "dm-group-" + gpItoa(i)})
		require.NoError(t, err)
		require.Equal(t, int64(i), g.ID)
	}
	return fs
}

// displayGroups 构造三组投影请求（含重复模型/缺失模型/孤儿变体/自立价模型；
// 组 9 无覆盖）。
func displayGroups() []PriceDisplayGroup {
	return []PriceDisplayGroup{
		{GroupID: 7, Models: []string{"dm-base", "dm-variant", "dm-orphan", "dm-standalone", "dm-call", "dm-none", "dm-base"}},
		{GroupID: 8, Models: []string{"dm-base", "dm-standalone"}},
		{GroupID: 9, Models: []string{"dm-base", "dm-orphan", "dm-standalone"}},
	}
}

// TestPriceDisplaysByGroupNoOverrideMatchesLegacy（§10.2 1）：无覆盖快照下与旧实现
// 逐字段相等——Entry/Variants 是快照指针（零复制）；跳过条件 = entry+variants 都空；
// 孤儿变体模型仍收录（Entry=nil, Variants=stored）。
func TestPriceDisplaysByGroupNoOverrideMatchesLegacy(t *testing.T) {
	fs := displayFake(t)
	svc := gpSvc(t, fs, nil)
	snap := svc.priceSnapshot.Load()
	require.NotNil(t, snap)

	models := []string{"dm-base", "dm-orphan", "dm-variant", "dm-none", "dm-base"}
	legacy := priceDisplayForModelsLegacy(snap, models)
	got := svc.PriceDisplaysByGroup([]PriceDisplayGroup{{GroupID: 9, Models: models}})[9]

	require.Equal(t, len(legacy), len(got), "组 9 无覆盖：收录集合必须与旧实现一致")
	for name, lp := range legacy {
		gp, exists := got[name]
		require.True(t, exists, "旧实现收录的模型 %s 必须仍被收录", name)
		require.Same(t, lp.Entry, gp.Entry, "%s Entry 必须是快照指针（零复制）", name)
		require.Equal(t, len(lp.Variants), len(gp.Variants), "%s Variants 长度必须一致", name)
		for i := range lp.Variants {
			require.Same(t, lp.Variants[i], gp.Variants[i], "%s Variants[%d] 必须是快照指针", name, i)
		}
	}

	// 跳过条件与孤儿变体形状（显式，不依赖 legacy 内部）。
	_, none := got["dm-none"]
	require.False(t, none, "entry+variants 都空的模型必须跳过")
	orphan, exists := got["dm-orphan"]
	require.True(t, exists, "孤儿变体模型必须仍收录")
	require.Nil(t, orphan.Entry, "孤儿变体模型 Entry=nil")
	require.Len(t, orphan.Variants, 1)
	require.Equal(t, 1, orphan.Variants[0].Seq)
	require.Equal(t, int64(7000), *orphan.Variants[0].SetInputPerM)

	// 快照未加载 → nil（与旧实现同语义）。
	bare := New(Deps{Store: newFakeStore(), Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes})
	require.Nil(t, bare.PriceDisplaysByGroup(displayGroups()))
}

// TestPriceDisplaysByGroupWithOverrideBase（§10.2 2）：有覆盖且全局基底存在时，
// Entry 逐字段显式期望（set 优先 / mult 取整 / 否则继承 base；元数据逐位 = base），
// Variants = 本组条件规则 ++ 全局变体（顺序/长度/字段）。
//
// 期望值全部是字面量（禁止调用生产 helper / ResolvePricesForGroup 自证）。
func TestPriceDisplaysByGroupWithOverrideBase(t *testing.T) {
	fs := displayFake(t)
	svc := gpSvc(t, fs, nil)
	snap := svc.priceSnapshot.Load()
	require.NotNil(t, snap)
	base := snap.entries["dm-base"]
	require.NotNil(t, base)
	// 在**调用投影之前**深拷贝 base：① 构造显式期望（禁止用生产 helper 自证）；
	// ② 断言投影只复制 entry、不就地改写快照（§5.4 / code 审 M2 回归钉子）。
	baseBefore := deepCopyPriceEntry(base)

	got := svc.PriceDisplaysByGroup(displayGroups())

	// 快照 base 必须逐字段未被投影改写（深拷贝对照可捕获"写回 base 再返回 base"的实现）。
	require.Equal(t, baseBefore, *base, "PriceDisplaysByGroup 不得就地改写快照 entry")
	// 有覆盖时 Entry 必须是投影副本（不得返回快照指针）。
	require.NotSame(t, base, got[7]["dm-base"].Entry, "有覆盖时 Entry 必须是价字段投影副本")

	// —— 组 7 dm-base：u = seq2（无条件，mult 1.5 + set input 120000）——
	pd7 := got[7]["dm-base"]
	require.NotNil(t, pd7.Entry)
	// 逐字段显式期望：set_input 覆盖；无 set 的已定价字段乘 1.5 并取整；未定价字段保持 nil。
	expected7 := baseBefore
	expected7.InputPerM = int64Ptr(120000)    // u.set_input_per_m 直接覆盖
	expected7.OutputPerM = int64Ptr(300000)   // 200000 × 15000/10000
	expected7.CacheReadPerM = int64Ptr(75000) // 50000 × 1.5
	expected7.CacheWritePerM = nil            // base 未定价 ⇒ 仍 nil
	expected7.PricePerCall = nil
	expected7.ImgInTokPerM = nil
	expected7.ImgOutTokPerM = nil
	expected7.PricePerImage = nil
	require.Equal(t, expected7, *pd7.Entry, "Entry 必须按解析核投影：set 优先 > mult > 继承 base，元数据逐位 = base")
	require.Equal(t, domain.PriceModeToken, pd7.Entry.Mode)
	require.Equal(t, "p", *pd7.Entry.Provider)
	require.Equal(t, int64(128000), *pd7.Entry.MaxInputTokens, "未覆盖元数据逐位 = base")
	require.Equal(t, base.CreatedAt, pd7.Entry.CreatedAt)
	// Variants = 本组条件规则（seq1）++ 全局变体（dm-base 无全局变体）。
	require.Len(t, pd7.Variants, 1)
	require.Equal(t, 1, pd7.Variants[0].Seq)
	require.Equal(t, "priority", *pd7.Variants[0].ServiceTier)
	require.Equal(t, int64(777), *pd7.Variants[0].SetInputPerM)
	require.Same(t, snap.overrides[7]["dm-base"].ov.Rules[0], pd7.Variants[0],
		"条件规则直接引用快照规则指针（只读共享）")

	// —— 组 8 dm-base：无条件规则纯 set（无 mult）——
	pd8 := got[8]["dm-base"]
	require.NotNil(t, pd8.Entry)
	expected8 := baseBefore
	expected8.InputPerM = int64Ptr(888000)
	require.Equal(t, expected8, *pd8.Entry, "纯 set 覆盖：只有该字段变，其余逐位 = base")

	// —— 组 7 dm-variant：基底存在但覆盖只有条件规则 ⇒ Entry 原样 base ——
	pdVar := got[7]["dm-variant"]
	require.NotNil(t, pdVar.Entry)
	require.Same(t, snap.entries["dm-variant"], pdVar.Entry, "无无条件规则 ⇒ Entry 用 base 指针（零复制）")
	// Variants = 条件规则 ++ 全局变体（全局两条按 seq 升序）。
	require.Len(t, pdVar.Variants, 3)
	require.Equal(t, 1, pdVar.Variants[0].Seq)
	require.Equal(t, "flex", *pdVar.Variants[0].ServiceTier, "本组条件规则追加在全局变体之前")
	require.Equal(t, int64(999), *pdVar.Variants[0].SetOutputPerM)
	require.Equal(t, 1, pdVar.Variants[1].Seq)
	require.Equal(t, "priority", *pdVar.Variants[1].ServiceTier, "全局变体保持快照 seq 序")
	require.Equal(t, int64(150000), *pdVar.Variants[1].SetInputPerM)
	require.Equal(t, 2, pdVar.Variants[2].Seq)
	require.Equal(t, int64(250000), *pdVar.Variants[2].SetOutputPerM)

	// —— 无覆盖组（9）对照：Entry 同 base 指针 ——
	require.Same(t, base, got[9]["dm-base"].Entry)
}

// TestPriceDisplaysByGroupStandalone（§10.2 3）：全局基底缺失 + 覆盖带 mode ⇒
// Entry 是内核合成的自立价（显式期望值 = 无条件规则效果），Variants = 条件规则，
// Entry.Mode = 覆盖 mode；不同组可各自不同。
func TestPriceDisplaysByGroupStandalone(t *testing.T) {
	fs := displayFake(t)
	svc := gpSvc(t, fs, nil)
	got := svc.PriceDisplaysByGroup(displayGroups())

	pd := got[7]["dm-standalone"]
	require.NotNil(t, pd.Entry, "自立价覆盖必须合成 Entry（否则用户面显示无价）")
	// 显式期望：合成基底 = 无条件规则 seq2 的完整分量；条件规则不并入 Entry。
	require.Equal(t, "dm-standalone", pd.Entry.Model)
	require.Equal(t, domain.PriceModeToken, pd.Entry.Mode)
	require.Equal(t, int64(123000), *pd.Entry.InputPerM)
	require.Equal(t, int64(456000), *pd.Entry.OutputPerM)
	require.Equal(t, int64(7000), *pd.Entry.CacheReadPerM)
	require.Nil(t, pd.Entry.CacheWritePerM)
	require.Nil(t, pd.Entry.PricePerCall)
	require.Nil(t, pd.Entry.ImgInTokPerM)
	require.Nil(t, pd.Entry.ImgOutTokPerM)
	require.Nil(t, pd.Entry.PricePerImage)
	require.Nil(t, pd.Entry.Provider)
	require.Zero(t, pd.Entry.ID, "合成基底不带价格行 ID")
	require.Len(t, pd.Variants, 1, "Variants = 本组条件规则（无条件规则已并入 Entry）")
	require.Equal(t, 1, pd.Variants[0].Seq)
	require.Equal(t, int64(100), *pd.Variants[0].SetInputPerM)

	pd8 := got[8]["dm-standalone"]
	require.NotNil(t, pd8.Entry)
	require.Equal(t, int64(42), *pd8.Entry.InputPerM)
	require.Equal(t, int64(43), *pd8.Entry.OutputPerM)
	require.Empty(t, pd8.Variants, "组 8 自立价只有一条无条件规则 ⇒ 无条件规则变体")

	// 组 9 无覆盖：该模型既无全局基底也无全局变体 ⇒ 跳过。
	_, exists := got[9]["dm-standalone"]
	require.False(t, exists)
}

// TestPriceDisplaysByGroupModeTimeline（§10.2 4）：快照同时含 base 与非空 mode 的
// 陈旧覆盖 → 展示 Entry 用 base（忽略 Mode）；读面 GET 投影 Mode=null；
// 下一次 PUT 写库后 DB mode 归一为 NULL（§4.4.8 三处同一不变量）。
func TestPriceDisplaysByGroupModeTimeline(t *testing.T) {
	fs := displayFake(t)
	svc := gpSvc(t, fs, nil)
	ctx := context.Background()
	at := displayAt()

	// 1) 展示：Entry 用 base（Mode=call），陈旧覆盖 mode=token 被忽略。
	pd := svc.PriceDisplaysByGroup([]PriceDisplayGroup{{GroupID: 7, Models: []string{"dm-call"}}})[7]["dm-call"]
	require.NotNil(t, pd.Entry)
	require.Equal(t, domain.PriceModeCall, pd.Entry.Mode, "基底存在时展示 Mode 取 base（忽略覆盖 mode）")
	require.Equal(t, int64(2000), *pd.Entry.PricePerCall, "无条件规则 set 仍生效")
	require.Nil(t, pd.Entry.InputPerM, "不应把陈旧 token mode 的价格分量合成进来")

	// 2) 计费口径同一不变量（对照）：售价解析同样忽略 mode。
	rp, ok := svc.ResolvePricesForGroup(7, "dm-call", 0, "", at)
	require.True(t, ok)
	require.Equal(t, domain.PriceModeCall, rp.Mode)
	require.Equal(t, int64(2000), *rp.PricePerCall)

	// 3) 读面 GET 投影：列表返回 Mode=null（base 存在）。
	rows, err := svc.ListGroupPriceOverrides(ctx, 7)
	require.NoError(t, err)
	var listed *domain.GroupPriceOverride
	for _, row := range rows {
		if row.Model == "dm-call" {
			listed = row
		}
	}
	require.NotNil(t, listed)
	require.Nil(t, listed.Mode, "读面投影：基底存在 ⇒ Mode=null")

	// 4) 下一次 PUT：写库前归一 mode=NULL（响应回显 + fake DB 双断言）。
	_, err = svc.ReplaceGroupPriceOverride(ctx, 7, "dm-call", new(domain.PriceModeToken),
		[]*domain.PriceVariant{{Model: "dm-call", Seq: 1, SetPricePerCall: int64Ptr(2500)}})
	require.NoError(t, err)
	require.Nil(t, fs.groupPriceOverrides[7]["dm-call"].Mode, "PUT 写库时陈旧 mode 必须归一为 NULL")
	got, err := svc.GetGroupPriceOverride(ctx, 7, "dm-call")
	require.NoError(t, err)
	require.Nil(t, got.Mode)
}

// TestPriceDisplaysByGroupMatchesBilling（§10.2 5）：只有在「无全局变体命中且无组
// 条件规则命中」的前提用例里断言展示 Entry 价字段 == ResolvePricesForGroup 结果
// （避免 flaky；条件规则分支展示口径 ≠ 计费价，是有意行为）。
func TestPriceDisplaysByGroupMatchesBilling(t *testing.T) {
	fs := displayFake(t)
	svc := gpSvc(t, fs, nil)
	snap := svc.priceSnapshot.Load()
	require.NotNil(t, snap)
	at := displayAt()

	got := svc.PriceDisplaysByGroup(displayGroups())

	// —— 前提：dm-base 无全局变体 ⇒ 全局层恒命中基底；组条件规则 seq1 要求
	// tier=priority，计费用空 tier 不命中 ⇒ 只有无条件规则 seq2 生效。 ——
	require.Empty(t, snap.variants["dm-base"], "前提：dm-base 无全局变体命中")
	rp, ok := svc.ResolvePricesForGroup(7, "dm-base", 0, "", at)
	require.True(t, ok)
	entry := got[7]["dm-base"].Entry
	require.NotNil(t, entry)
	require.Equal(t, *rp.InputPerM, *entry.InputPerM)
	require.Equal(t, *rp.OutputPerM, *entry.OutputPerM)
	require.Equal(t, *rp.CacheReadPerM, *entry.CacheReadPerM)
	require.Equal(t, rp.CacheWritePerM, entry.CacheWritePerM)
	require.Equal(t, rp.PricePerCall, entry.PricePerCall)
	require.Equal(t, rp.ImgInTokPerM, entry.ImgInTokPerM)
	require.Equal(t, rp.ImgOutTokPerM, entry.ImgOutTokPerM)
	require.Equal(t, rp.PricePerImage, entry.PricePerImage)
	// 反证前提：条件规则命中时计费价 ≠ 展示价（展示只投影无条件规则）。
	rpTier, ok := svc.ResolvePricesForGroup(7, "dm-base", 0, "priority", at)
	require.True(t, ok)
	require.Equal(t, int64(777), *rpTier.InputPerM, "条件规则命中时计费按首中规则")
	require.NotEqual(t, *rpTier.InputPerM, *entry.InputPerM)

	// —— 自立价前提用例：无全局基底 ⇒ 计费与展示都来自合成基底 + 无条件规则。 ——
	rpStandalone, ok := svc.ResolvePricesForGroup(7, "dm-standalone", 0, "", at)
	require.True(t, ok)
	entryStandalone := got[7]["dm-standalone"].Entry
	require.NotNil(t, entryStandalone)
	require.Equal(t, rpStandalone.Mode, entryStandalone.Mode)
	require.Equal(t, *rpStandalone.InputPerM, *entryStandalone.InputPerM)
	require.Equal(t, *rpStandalone.OutputPerM, *entryStandalone.OutputPerM)
	require.Equal(t, *rpStandalone.CacheReadPerM, *entryStandalone.CacheReadPerM)
	require.Equal(t, rpStandalone.CacheWritePerM, entryStandalone.CacheWritePerM)
	require.Equal(t, rpStandalone.PricePerCall, entryStandalone.PricePerCall)
	require.Equal(t, rpStandalone.ImgInTokPerM, entryStandalone.ImgInTokPerM)
	require.Equal(t, rpStandalone.ImgOutTokPerM, entryStandalone.ImgOutTokPerM)
	require.Equal(t, rpStandalone.PricePerImage, entryStandalone.PricePerImage)
}

// deepCopyPriceEntry 测试用深拷贝：指针字段逐分量复制（浅拷贝会与快照共享指针，
// 无法捕获"通过 *ptr 就地改写快照"的实现污染）。仅测试夹具，不参与生产代码。
func deepCopyPriceEntry(e *domain.PriceEntry) domain.PriceEntry {
	if e == nil {
		return domain.PriceEntry{}
	}
	cp := *e
	cp.InputPerM = cloneInt64Ptr(e.InputPerM)
	cp.OutputPerM = cloneInt64Ptr(e.OutputPerM)
	cp.CacheReadPerM = cloneInt64Ptr(e.CacheReadPerM)
	cp.CacheWritePerM = cloneInt64Ptr(e.CacheWritePerM)
	cp.PricePerCall = cloneInt64Ptr(e.PricePerCall)
	cp.ImgInTokPerM = cloneInt64Ptr(e.ImgInTokPerM)
	cp.ImgOutTokPerM = cloneInt64Ptr(e.ImgOutTokPerM)
	cp.PricePerImage = cloneInt64Ptr(e.PricePerImage)
	cp.Provider = cloneStringPtr(e.Provider)
	cp.MaxInputTokens = cloneInt64Ptr(e.MaxInputTokens)
	cp.MaxOutputTokens = cloneInt64Ptr(e.MaxOutputTokens)
	cp.SupportsPromptCaching = cloneBoolPtr(e.SupportsPromptCaching)
	if e.Raw != nil {
		cp.Raw = append([]byte(nil), e.Raw...)
	}
	return cp
}

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneStringPtr(v *string) *string {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}
