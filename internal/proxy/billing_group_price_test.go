// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// billing_group_price_test.go：售价面分组级价格覆盖接线的单元验收（spec
// group-price-override §6/§8.2/§12.1 proxy 行）：
//
//   - PriceResolver 只暴露组感知预检与结算，5 处调用点全量传 groupID
//     （预检 = caller 的 groupID 参数（生产 meta.GroupID）；计费/图片/search/工具 = l.GroupID）；
//   - 覆盖价在 token/图片/search/工具三键四面上生效；组倍率仍施加在覆盖价之上；
//   - 无价 402 / 余额 402 语义不变；无覆盖组回归等价于全局价；
//   - 每个阶段的解析次数：每跳预检 1 / 模型 1 / 工具 ≤3 / 图片 1 / search 结算 1。
//
// 组覆盖的端到端语义（真实快照 + S1/S2）在 pg_group_price_override_test.go 的
// PG 集成用例里用真实 service 验证；本文件只钉接线。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// fakeGroupPriceLookup 组感知价格解析器（fake）：base 是全局基底最终价；byGroup
// 是「该组该模型覆盖后的最终价」（镜像 service.ResolvePricesForGroup 的可见结果：
// 覆盖优先，无覆盖回落基底）。groupIDs 记录每次调用的 groupID。
type fakeGroupPriceLookup struct {
	mu       sync.Mutex
	base     map[string]domain.ResolvedPrices
	byGroup  map[int64]map[string]domain.ResolvedPrices
	groupIDs []int64
}

func (f *fakeGroupPriceLookup) PrecheckPricesForGroup(groupID int64, model, tier string, at time.Time, format domain.RequestFormat) domain.PriceStatus {
	rp, ok := f.ResolvePricesForGroup(groupID, model, 0, tier, at)
	return rp.PriceStatus(format, ok)
}

func (f *fakeGroupPriceLookup) ResolvePricesForGroup(groupID int64, model string, _ int64, _ string, _ time.Time) (domain.ResolvedPrices, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groupIDs = append(f.groupIDs, groupID)
	if ov := f.byGroup[groupID]; ov != nil {
		if rp, ok := ov[model]; ok {
			return rp, true
		}
	}
	rp, ok := f.base[model]
	return rp, ok
}

// gpUnitBalances 空余额 + 指定 (user, group) 专属倍率（万分数）的快照。
func gpUnitBalances(t *testing.T, assignments map[billing.AssignmentKey]int) *billing.Balances {
	t.Helper()
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}, am: assignments}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	return bal
}

// TestPrecheckPricePassesGroupID：预检取调用方 groupID（生产为 meta.GroupID，
// 与计费行的 l.GroupID 同源），不是硬编码 0。
func TestPrecheckPricePassesGroupID(t *testing.T) {
	prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{
		"gpt-4o": proxyPricingEntry(),
	}}
	p := &Proxy{bill: &BillingHooks{Resolver: prices}}

	require.NoError(t, p.precheckPrice(domain.FormatOpenAIChat, 10, "gpt-4o", ""))
	prices.mu.Lock()
	got := append([]int64(nil), prices.groupIDs...)
	prices.mu.Unlock()
	require.Equal(t, []int64{10}, got, "预检必须传调用方 groupID")

	// 图片格式：entry 无 image 分量 → 402 语义不变（仍在价格层面判定）。
	err := p.precheckPrice(domain.FormatOpenAIImages, 10, "gpt-4o", "")
	require.ErrorIs(t, err, errNoPrice)
}

// TestApplyBillingPassesUsageLogGroupID：模型价 / 工具价 / 图片 / search 四处都读
// l.GroupID（覆盖价对计费与预检同源；调用次数不变）。
func TestApplyBillingPassesUsageLogGroupID(t *testing.T) {
	prices := &fakeGroupPriceLookup{base: map[string]domain.ResolvedPrices{
		"gpt-4o":                *proxyPricingResolved(),
		"web_search":            {Mode: domain.PriceModeCall, PricePerCall: new(int64(1000))},
		"images-model":          {Mode: domain.PriceModeImage, PricePerImage: new(int64(5400))},
		domain.CodexSearchModel: {Mode: domain.PriceModeCall, PricePerCall: new(int64(1000))},
	}}
	p := &Proxy{bill: &BillingHooks{Resolver: prices, Balances: gpUnitBalances(t, nil)}}

	// 模型价 + 工具价（1 次模型解析 + 3 次工具键解析，与现状同数量）。
	l := &domain.UsageLog{Model: "gpt-4o", GroupID: 10, Format: domain.FormatOpenAIChat,
		InputTokens: 3, OutputTokens: 5, BillingTier: "auto",
		ToolCalls: domain.ToolCallCounts{WebSearch: 1}}
	p.applyBilling(t.Context(), l, 0, nil)

	// 图片面。
	li := &domain.UsageLog{Model: "images-model", GroupID: 10, Format: domain.FormatOpenAIImages,
		ImageCalls: 2, BillingTier: "auto"}
	p.applyImageBilling(li)

	// search 按次面。
	ls := &domain.UsageLog{GroupID: 10, Format: domain.FormatOpenAISearch, CallCount: 1}
	p.applyFunctionBilling(ls)

	prices.mu.Lock()
	got := append([]int64(nil), prices.groupIDs...)
	prices.mu.Unlock()
	// 模型 1 + 工具 3（web/file/fetch 各一次，后两者缺行）+ 图片 1 + search 1。
	require.Len(t, got, 6, "解析调用次数不得增加（模型 1 + 工具 3 + 图片 1 + search 1）")
	for _, gid := range got {
		require.Equal(t, int64(10), gid, "所有调用点都必须携带 l.GroupID")
	}
}

// TestGroupOverrideEffectiveOnAllBillingLanes：覆盖价在 token/图片/search/工具四
// 面生效；组倍率仍施加在覆盖价之上（spec §2.1 裁决 3 / §6）。
func TestGroupOverrideEffectiveOnAllBillingLanes(t *testing.T) {
	prices := &fakeGroupPriceLookup{
		base: map[string]domain.ResolvedPrices{
			"gpt-4o":                *proxyPricingResolved(),
			"web_search":            {Mode: domain.PriceModeCall, PricePerCall: new(int64(1000))},
			"images-model":          {Mode: domain.PriceModeImage, PricePerImage: new(int64(5400))},
			domain.CodexSearchModel: {Mode: domain.PriceModeCall, PricePerCall: new(int64(1000))},
		},
		byGroup: map[int64]map[string]domain.ResolvedPrices{
			10: {
				// 覆盖：input/output 各翻倍。
				"gpt-4o": {
					Mode:          domain.PriceModeToken,
					InputPerM:     new(int64(2e7)),
					OutputPerM:    new(int64(4e7)),
					PricePerImage: nil,
				},
				"web_search":            {Mode: domain.PriceModeCall, PricePerCall: new(int64(700))},
				"images-model":          {Mode: domain.PriceModeImage, PricePerImage: new(int64(10800))},
				domain.CodexSearchModel: {Mode: domain.PriceModeCall, PricePerCall: new(int64(500))},
			},
		},
	}
	// 组 10 专属倍率 ×2（覆盖价之后仍乘组倍率）。
	bal := gpUnitBalances(t, map[billing.AssignmentKey]int{{UserID: 1, GroupID: 10}: 20000})
	p := &Proxy{bill: &BillingHooks{Resolver: prices, Balances: bal}}

	// token：base 1e7/2e7 → 覆盖 2e7/4e7。
	l := &domain.UsageLog{Model: "gpt-4o", UserID: 1, GroupID: 10, Format: domain.FormatOpenAIChat,
		InputTokens: 1000000, OutputTokens: 1000000, BillingTier: "auto"}
	p.applyBilling(t.Context(), l, 0, nil)
	const wantRaw = int64(2e7 + 4e7) // 1M each
	require.Equal(t, wantRaw, l.RawCost, "覆盖价生效（RawCost = 覆盖价计算结果）")
	require.Equal(t, wantRaw*2, l.Cost, "组倍率 ×2 仍施加在覆盖价之上")

	// 工具：web_search 覆盖按次价 700（2 次计数）。
	lt := &domain.UsageLog{Model: "gpt-4o", UserID: 1, GroupID: 10, Format: domain.FormatOpenAIChat,
		BillingTier: "auto", ToolCalls: domain.ToolCallCounts{WebSearch: 2}}
	p.applyBilling(t.Context(), lt, 0, nil)
	require.Equal(t, int64(2*700), lt.RawCost, "工具键覆盖价生效（2 次 × 700）")

	// 图片：每张覆盖价 10800（×2 张）。
	li := &domain.UsageLog{Model: "images-model", UserID: 1, GroupID: 10,
		Format: domain.FormatOpenAIImages, ImageCalls: 2, BillingTier: "auto"}
	p.applyImageBilling(li)
	require.Equal(t, int64(2*10800), li.RawCost, "图片覆盖价生效")
	require.Equal(t, int64(2*10800)*2, li.Cost, "组倍率仍施加在图片覆盖价上")

	// search 按次：codex-search 覆盖价 500。
	ls := &domain.UsageLog{UserID: 1, GroupID: 10, Format: domain.FormatOpenAISearch, CallCount: 1}
	p.applyFunctionBilling(ls)
	require.Equal(t, int64(500), ls.RawCost, "search 按次覆盖价生效")

	// 无覆盖组：全部回落全局价（回归等价）。
	pNo := &Proxy{bill: &BillingHooks{Resolver: &fakeGroupPriceLookup{base: prices.base}, Balances: gpUnitBalances(t, nil)}}
	lg := &domain.UsageLog{Model: "gpt-4o", UserID: 1, GroupID: 11, Format: domain.FormatOpenAIChat,
		InputTokens: 1000000, OutputTokens: 1000000, BillingTier: "auto"}
	pNo.applyBilling(t.Context(), lg, 0, nil)
	const wantGlobal = int64(1e7 + 2e7)
	require.Equal(t, wantGlobal, lg.RawCost, "无覆盖组与全局价逐值一致")
	require.Equal(t, wantGlobal, lg.Cost, "无覆盖组倍率 ×1（无专属倍率）")
}

// TestGroupOverridePrecheckUsesOverridePrice：全局无 entry、仅组覆盖可计价时预检
// 放行（覆盖可独立成价）；无覆盖组仍 402（无价语义不变）。
func TestGroupOverridePrecheckUsesOverridePrice(t *testing.T) {
	prices := &fakeGroupPriceLookup{
		base: map[string]domain.ResolvedPrices{},
		byGroup: map[int64]map[string]domain.ResolvedPrices{
			10: {"only-override": {Mode: domain.PriceModeToken,
				InputPerM: new(int64(1)), OutputPerM: new(int64(2))}},
		},
	}
	p := &Proxy{bill: &BillingHooks{Resolver: prices}}
	require.NoError(t, p.precheckPrice(domain.FormatOpenAIChat, 10, "only-override", ""),
		"组覆盖独立成价：有覆盖即可预检通过")
	err := p.precheckPrice(domain.FormatOpenAIChat, 11, "only-override", "")
	require.ErrorIs(t, err, errNoPrice, "无覆盖组无全局价 ⇒ 402 语义不变")
}

// TestGroupOverrideBalance402Unchanged：余额预检与价格解析无关——装配了返回覆盖价
// 的 resolver 后，余额 ≤0（且倍率非免费）仍 402，余额充足则放行（覆盖价不改变
// 余额门语义，spec §6 402 最终定义）。
func TestGroupOverrideBalance402Unchanged(t *testing.T) {
	overridePrices := &fakeGroupPriceLookup{byGroup: map[int64]map[string]domain.ResolvedPrices{
		10: {"gpt-4o": {Mode: domain.PriceModeToken,
			InputPerM: new(int64(1)), OutputPerM: new(int64(2))}},
	}}

	// 余额 0 + 默认倍率 ×1（非免费）→ 余额 402（与价表/覆盖无关）。
	zeroBal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 0}}, nil)
	require.NoError(t, zeroBal.Reload(context.Background()))
	pZero := guardProxy(t, 0, 0, 1, true, true, zeroBal)
	pZero.bill.Resolver = overridePrices
	code, body, _, ok := guardOnce(t, pZero)
	require.False(t, ok, "余额 0 必须拒绝")
	require.Equal(t, 402, code)
	require.Contains(t, body, "insufficient balance")

	// 余额充足 → 放行（覆盖价不影响余额门）。
	richBal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 1_000_000}}, nil)
	require.NoError(t, richBal.Reload(context.Background()))
	pRich := guardProxy(t, 0, 0, 1, true, true, richBal)
	pRich.bill.Resolver = overridePrices
	code, body, level, ok := guardOnce(t, pRich)
	require.True(t, ok, "余额充足必须放行（code=%d body=%s）", code, body)
	releaseAll(pRich, []int{level})
}

// TestPrecheckUsesMetaGroupIDEndToEnd：预检 groupID 的生产来源是鉴权快照的
// KeyMeta.GroupID（handleFormat: `groupID := rm.meta.GroupID` → failover 预检），
// 不是请求体/常量/0。走完整 HandleChat 链路（真实 auth/scheduler/计费钩子），在
// 「无价 402、零上游拨号」的确定性观测点上断言 fake resolver 收到的 groupID。
func TestPrecheckUsesMetaGroupIDEndToEnd(t *testing.T) {
	var upstreamHits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer up.Close()

	prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{}} // 无价 ⇒ 预检必拒
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, prices, nil, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	require.Equal(t, http.StatusPaymentRequired, rec.Code, "body=%s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "no price", "缺价文案不变")
	require.Zero(t, upstreamHits.Load(), "预检拒绝不得拨上游")

	// ck-1 的 KeyMeta = activeKey(1, 1, 10)（group 10）：预检收到的必须是 meta.GroupID，
	// 而不是 0/UserID(1)/KeyID(1)/请求体里的任何东西。
	wantGroup := activeKey(1, 1, 10).GroupID
	prices.mu.Lock()
	got := append([]int64(nil), prices.groupIDs...)
	prices.mu.Unlock()
	require.Equal(t, []int64{wantGroup}, got,
		"预检 resolver 必须收到鉴权快照 meta.GroupID（%d）", wantGroup)
	require.Zero(t, p.rec.Pending(), "预检拒绝不产生明细 pending")
	require.NoError(t, p.rec.Close(context.Background()))
}

// proxyPricingResolved 是 proxyPricingEntry 的解析核等价结果（base 全局价）。
func proxyPricingResolved() *domain.ResolvedPrices {
	rp, ok := domain.ResolveEntryPrices(proxyPricingEntry(), nil, "", 0, time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC))
	if !ok {
		panic("proxyPricingEntry must resolve")
	}
	return &rp
}
