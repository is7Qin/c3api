// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// pg_group_price_override_test.go：分组级价格覆盖的**端到端**验收（spec
// group-price-override §12.3 r4 定稿：不新增 e2e 场景，覆盖层语义由 proxy 的 PG
// 集成测试承担——pgtest 克隆库 → repository.New → service.New（真实定价快照经
// ReloadPricingCtx 装入）→ BillingHooks{Resolver: svc} 驱动售价面四车道）。
//
// 断言：
//   - 两组同模型不同覆盖价：预检/模型价/工具价/图片/search 各自读到**本组**覆盖价；
//   - 组覆盖独立成价（全局无 entry 的模型，仅覆盖可计价 ⇒ 预检放行；其他组仍 402）；
//   - 组倍率仍施加在覆盖价之上（Balances 专属倍率）；
//   - 成本面 svc.ResolvePrices 不受覆盖影响（A8 的端到端复核）；
//   - 无覆盖组与全局价逐值一致（回归等价）。

import (
	"context"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// TestGroupPriceOverrideEndToEndPG 真实 PG + 真实 service 定价快照的组覆盖端到端。
func TestGroupPriceOverrideEndToEndPG(t *testing.T) {
	dsn := pgtest.Clone(t)
	ctx := context.Background()
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.New(entsql.OpenDB(dialect.Postgres, db), false)
	require.NoError(t, err)

	// 两个组：g1 有覆盖、g2 无覆盖。
	g1, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "gpo-e2e-g1", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)
	g2, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "gpo-e2e-g2", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)

	// 全局价：token / image 各真插一行；工具与 codex-search 的全局行来自模板库种子，
	// 这里**故意尝试**用旧单位的价覆盖它们（见下）；「override-only」故意无全局行。
	n, err := repos.UpsertPriceEntriesFromLiteLLM(ctx, []*domain.PriceEntry{
		{Model: "ov-token", Mode: domain.PriceModeToken,
			InputPerM: new(int64(1e7)), OutputPerM: new(int64(2e7)), Source: domain.PricingSourceLitellm},
		{Model: "ov-image", Mode: domain.PriceModeImage,
			PricePerImage: new(int64(5400)), Source: domain.PricingSourceLitellm},
		// 这两个保留键**故意**用旧单位的价（1000）尝试覆盖模板库的内置种子行：
		// litellm 同步的守卫是 `ON CONFLICT (model) DO UPDATE … WHERE
		// price_entries.source != 'manual'`，而种子行正是 manual ⇒ 整行被跳过，g2
		// 仍读种子价。下面 g2 的两条断言因此就是这条守卫的证明：这里写进去的是
		// 1000，读出来必须仍是种子常量（写 10_000_000 的「同值覆盖」证明不了任何事）。
		// ⚠ `Source` 字段在这条路径上**不生效**：SQL 的 VALUES 写死 'litellm'，守卫
		// 比对的是库里既有行的 source。别把它改成 manual 然后以为「这样就能种价」。
		{Model: domain.ToolPriceKeyWebSearch, Mode: domain.PriceModeCall,
			PricePerCall: new(int64(1000)), Source: domain.PricingSourceLitellm},
		{Model: domain.CodexSearchModel, Mode: domain.PriceModeCall,
			PricePerCall: new(int64(1000)), Source: domain.PricingSourceLitellm},
	})
	require.NoError(t, err)
	// 4 条只落地 2 条：两个保留键的覆盖被 manual 守卫整行跳过。这是守卫的**机械**
	// 证据（不是推理）——守卫一旦失效，这里变 4，且下面 g2 的两条断言同时红。
	require.Equal(t, 2, n, "litellm 同步只写入 2 个新模型：web_search/codex-search 的覆盖被 manual 守卫跳过")

	// g1 覆盖：token 翻倍、工具/图片/search 覆盖价、自立价 override-only。
	replaceViaTx := func(model string, mode *domain.PriceMode, rules []*domain.PriceVariant) {
		t.Helper()
		require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
			if err := tx.LockGroupPriceWrites(ctx, g1.ID); err != nil {
				return err
			}
			_, err := tx.ReplaceGroupPriceOverride(ctx, g1.ID, model, mode, rules)
			return err
		}))
	}
	replaceViaTx("ov-token", nil, []*domain.PriceVariant{
		{Seq: 1, SetInputPerM: new(int64(2e7)), SetOutputPerM: new(int64(4e7))},
	})
	replaceViaTx("web_search", nil, []*domain.PriceVariant{
		{Seq: 1, SetPricePerCall: new(int64(700))},
	})
	replaceViaTx("ov-image", nil, []*domain.PriceVariant{
		{Seq: 1, SetPricePerImage: new(int64(10800))},
	})
	replaceViaTx(domain.CodexSearchModel, nil, []*domain.PriceVariant{
		{Seq: 1, SetPricePerCall: new(int64(500))},
	})
	replaceViaTx("override-only", new(domain.PriceModeToken), []*domain.PriceVariant{
		{Seq: 1, SetInputPerM: new(int64(111)), SetOutputPerM: new(int64(222))},
	})

	// 真实 service 定价快照（装载三路，含组覆盖）——同时验证启动期的真实查询链。
	svc := service.New(service.Deps{
		Store: repos, Invalidate: service.NopInvalidator{}, EmailCodeStore: attemptChainEmailCodes{},
	})
	require.NoError(t, svc.ReloadPricingCtx(ctx))

	// 组倍率：g1 专属 ×2（覆盖价之后仍施加；spec 裁决 3）。
	bal := billing.NewBalances(fakeBalanceLoader{
		m:  map[int64]int64{},
		am: map[billing.AssignmentKey]int{{UserID: 1, GroupID: g1.ID}: 20000},
	}, nil)
	require.NoError(t, bal.Reload(ctx))
	hooks := &BillingHooks{Resolver: svc, Balances: bal}
	p := &Proxy{bill: hooks}

	// --- 预检：覆盖价与自立价 ---
	require.NoError(t, p.precheckPrice(domain.FormatOpenAIChat, g1.ID, "ov-token", ""),
		"g1 有覆盖（基底存在 + 补丁型）⇒ 预检放行")
	require.NoError(t, p.precheckPrice(domain.FormatOpenAIChat, g2.ID, "ov-token", ""),
		"g2 无覆盖 ⇒ 回落全局价放行")
	allocs := testing.AllocsPerRun(100, func() {
		err = p.precheckPrice(domain.FormatOpenAIChat, g2.ID, "ov-token", "fast")
	})
	require.NoError(t, err)
	require.Zero(t, allocs, "已知 tier 的无覆盖、无变体价格预检仍须 0 分配")
	require.NoError(t, p.precheckPrice(domain.FormatOpenAIChat, g1.ID, "override-only", ""),
		"g1 自立价覆盖可独立成价 ⇒ 预检放行")
	err = p.precheckPrice(domain.FormatOpenAIChat, g2.ID, "override-only", "")
	require.ErrorIs(t, err, errNoPrice, "g2 无全局价无覆盖 ⇒ 402 语义不变")

	// --- token 价：g1 覆盖价 × 组倍率；g2 全局价 ---
	at := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	g1RP, ok := svc.ResolvePricesForGroup(g1.ID, "ov-token", 0, "auto", at)
	require.True(t, ok)
	require.NotNil(t, g1RP.InputPerM)
	require.Equal(t, int64(2e7), *g1RP.InputPerM, "g1 覆盖价生效")
	g2RP, ok := svc.ResolvePricesForGroup(g2.ID, "ov-token", 0, "auto", at)
	require.True(t, ok)
	require.Equal(t, int64(1e7), *g2RP.InputPerM, "g2 无覆盖 ⇒ 全局价")

	baseRP, ok := svc.ResolvePrices("ov-token", 0, "auto", at)
	require.True(t, ok)
	require.Equal(t, int64(1e7), *baseRP.InputPerM, "成本面 ResolvePrices 不受组覆盖影响（A8）")

	l1 := &domain.UsageLog{Model: "ov-token", UserID: 1, GroupID: g1.ID,
		Format: domain.FormatOpenAIChat, InputTokens: 1000000, OutputTokens: 1000000, BillingTier: "auto"}
	p.applyBilling(t.Context(), l1, 0, nil)
	const wantRaw = int64(2e7 + 4e7) // 1M each
	require.Equal(t, wantRaw, l1.RawCost, "g1 token 计费按覆盖价")
	require.Equal(t, wantRaw*2, l1.Cost, "g1 组倍率 ×2 施加在覆盖价之上")

	l2 := &domain.UsageLog{Model: "ov-token", UserID: 1, GroupID: g2.ID,
		Format: domain.FormatOpenAIChat, InputTokens: 1000000, OutputTokens: 1000000, BillingTier: "auto"}
	p.applyBilling(t.Context(), l2, 0, nil)
	const wantGlobal = int64(1e7 + 2e7)
	require.Equal(t, wantGlobal, l2.RawCost, "g2 无覆盖 ⇒ 全局价（回归等价）")
	require.Equal(t, wantGlobal, l2.Cost, "g2 无专属倍率 ×1")

	// --- 工具价：g1 覆盖按次价，g2 内置种子价 ---
	price, err := p.toolCallPrice(g1.ID, domain.ToolPriceKeyWebSearch)
	require.NoError(t, err)
	require.NotNil(t, price)
	require.Equal(t, int64(700), *price, "g1 工具键覆盖价")
	price, err = p.toolCallPrice(g2.ID, domain.ToolPriceKeyWebSearch)
	require.NoError(t, err)
	require.NotNil(t, price)
	// g2 读的是模板库启动期种下的 manual 行（EnsureToolCallPriceSeeds），期望值直接
	// 引常量（数值本身由 domain 的 TestToolPriceDefaultsPinUSD 钉住）：上面的 1000
	// 覆盖被 litellm 同步守卫（`WHERE source != 'manual'`）整行跳过，写不进种子行。
	require.Equal(t, domain.DefaultWebSearchToolCallPriceMillis, *price,
		"g2 工具键内置种子价（$0.01/次）——1000 的覆盖被 manual 守卫拒绝")

	lt := &domain.UsageLog{Model: "ov-token", UserID: 1, GroupID: g1.ID,
		Format: domain.FormatOpenAIChat, BillingTier: "auto",
		ToolCalls: domain.ToolCallCounts{WebSearch: 2}}
	p.applyBilling(t.Context(), lt, 0, nil)
	// 模型价（无 token 用量=0）+ 工具 2×700。
	require.Equal(t, int64(2*700), lt.RawCost, "工具分量按 g1 覆盖价（2 次 × 700）")

	// --- 图片价：g1 覆盖每张 10800，g2 全局每张 5400 ---
	li := &domain.UsageLog{Model: "ov-image", UserID: 1, GroupID: g1.ID,
		Format: domain.FormatOpenAIImages, ImageCalls: 2, BillingTier: "auto"}
	p.applyImageBilling(li)
	require.Equal(t, int64(2*10800), li.RawCost, "g1 图片覆盖价")
	require.Equal(t, int64(2*10800)*2, li.Cost, "图片覆盖价仍乘组倍率")
	li2 := &domain.UsageLog{Model: "ov-image", UserID: 1, GroupID: g2.ID,
		Format: domain.FormatOpenAIImages, ImageCalls: 2, BillingTier: "auto"}
	p.applyImageBilling(li2)
	require.Equal(t, int64(2*5400), li2.RawCost, "g2 图片全局价")

	// --- search 按次：g1 覆盖 500，g2 内置种子价（codex-search 的 manual 行） ---
	ls := &domain.UsageLog{UserID: 1, GroupID: g1.ID, Format: domain.FormatOpenAISearch, CallCount: 1}
	p.applyFunctionBilling(ls)
	require.Equal(t, int64(500), ls.RawCost, "g1 search 覆盖价")
	ls2 := &domain.UsageLog{UserID: 1, GroupID: g2.ID, Format: domain.FormatOpenAISearch, CallCount: 1}
	p.applyFunctionBilling(ls2)
	// 同上：模板库的 EnsureCodexSearchSeed 行（source=manual）挡住上面那条 1000 覆盖。
	require.Equal(t, domain.DefaultCodexSearchPricePerCall, ls2.RawCost,
		"g2 search 内置种子价（$0.01/次）——1000 的覆盖被 manual 守卫拒绝")

	// --- 自立价：g1 override-only 可解析；成本面无 entry 仍 false ---
	rp, ok := svc.ResolvePricesForGroup(g1.ID, "override-only", 0, "", at)
	require.True(t, ok)
	require.Equal(t, domain.PriceModeToken, rp.Mode)
	require.Equal(t, int64(111), *rp.InputPerM)
	_, ok = svc.ResolvePricesForGroup(g2.ID, "override-only", 0, "", at)
	require.False(t, ok, "g2 无覆盖 ⇒ 402 语义")
	_, ok = svc.ResolvePrices("override-only", 0, "", at)
	require.False(t, ok, "成本面无 entry 仍不可解析（覆盖不污染成本面）")

	// 真实快照：全局与组的两层 ×10，再乘结算组倍率 ×2。
	const unit = domain.MoneyUnitsPerUSD
	_, err = repos.UpsertPriceEntriesFromLiteLLM(ctx, []*domain.PriceEntry{{
		Model: "wide", Mode: domain.PriceModeToken, InputPerM: new(20 * unit), OutputPerM: new(20 * unit),
	}})
	require.NoError(t, err)
	rules := []*domain.PriceVariant{{Seq: 1, Model: "wide", CtxMin: new(int64(1)), MultBP: new(100000)}}
	_, err = repos.ReplacePriceVariants(ctx, "wide", rules)
	require.NoError(t, err)
	replaceViaTx("wide", nil, rules)
	require.NoError(t, svc.ReloadPricingCtx(ctx))
	wide := &domain.UsageLog{Model: "wide", UserID: 1, GroupID: g1.ID,
		Format: domain.FormatOpenAIChat, InputTokens: 1_000_000, BillingTier: "auto"}
	p.applyBilling(t.Context(), wide, 0, nil)
	require.Equal(t, 2000*unit, wide.RawCost)
	require.Equal(t, 4000*unit, wide.Cost)

	// 同一份真实快照：全局与组各有一条 fast 变体。miss / 单层命中 / 双层命中都不应构造结算价指针。
	_, err = repos.UpsertPriceEntriesFromLiteLLM(ctx, []*domain.PriceEntry{{
		Model: "priced", Mode: domain.PriceModeToken, InputPerM: new(int64(15000)),
		OutputPerM: new(int64(30000)), CacheReadPerM: new(int64(20)),
	}})
	require.NoError(t, err)
	tiers := []*domain.PriceVariant{{Seq: 1, Model: "priced", ServiceTier: new("fast"), MultBP: new(15000)}}
	_, err = repos.ReplacePriceVariants(ctx, "priced", append(tiers, &domain.PriceVariant{
		Seq: 2, Model: "priced", ServiceTier: new("priority"), SetInputPerM: new(int64(5_000_000_000_000_000_000)),
	}))
	require.NoError(t, err)
	replaceViaTx("priced", nil, append(tiers, &domain.PriceVariant{
		Seq: 2, Model: "priced", ServiceTier: new("priority"), MultBP: new(20000),
	}))
	require.NoError(t, svc.ReloadPricingCtx(ctx))
	require.NoError(t, p.precheckPrice(domain.FormatOpenAIChat, g2.ID, "priced", "priority"))
	require.ErrorIs(t, p.precheckPrice(domain.FormatOpenAIChat, g1.ID, "priced", "priority"), errPriceOverflow,
		"仅在全局和组同时命中 priority 时溢出")
	for _, tc := range []struct {
		name  string
		group int64
		tier  string
		want  int64
	}{
		{"global miss", g2.ID, "", 15000}, {"group miss", g1.ID, "", 15000},
		{"global hit", g2.ID, "fast", 22500}, {"group hit", g1.ID, "fast", 33750},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rp, ok := svc.ResolvePricesForGroup(tc.group, "priced", 0, tc.tier, at)
			require.True(t, ok)
			require.Equal(t, new(tc.want), rp.InputPerM)
			allocs := testing.AllocsPerRun(1000, func() {
				err = p.precheckPrice(domain.FormatOpenAIChat, tc.group, "priced", tc.tier)
			})
			require.NoError(t, err)
			require.Zero(t, allocs)
		})
	}
}
