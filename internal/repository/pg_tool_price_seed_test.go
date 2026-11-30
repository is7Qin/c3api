// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// 宿主工具按次价种子（spec 2026-11-29 hosted-tool-call-billing §6.1 #59–#61）：
// 真实 PostgreSQL（pgtest 每测试一个隔离库）。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// toolSeedExpectation 三行种子的期望值（唯一来源 = domain 常量）。
var toolSeedExpectation = []struct {
	model string
	price int64
}{
	{domain.ToolPriceKeyWebSearch, domain.DefaultWebSearchToolCallPriceMillis},
	{domain.ToolPriceKeyFileSearch, domain.DefaultFileSearchToolCallPriceMillis},
	{domain.ToolPriceKeyWebFetch, domain.DefaultWebFetchToolCallPriceMillis},
}

// TestToolCallPriceSeed 三行存在（mode=call / source=manual / 值 = 默认价）、
// 第二次运行幂等（行数与值不变）、无告警。
func TestToolCallPriceSeedsIdempotent(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()

	warnings, err := repos.EnsureToolCallPriceSeeds(ctx)
	require.NoError(t, err)
	require.Empty(t, warnings, "干净库：manual+call 齐全 → 无告警")

	for _, want := range toolSeedExpectation {
		pe, err := repos.PriceEntries.GetPriceEntry(ctx, want.model)
		require.NoError(t, err, "%s 种子行必须存在", want.model)
		require.Equal(t, want.model, pe.Model)
		require.Equal(t, domain.PriceModeCall, pe.Mode, "%s 必须 mode=call", want.model)
		require.Equal(t, domain.PricingSourceManual, pe.Source, "%s 必须 source=manual", want.model)
		require.NotNil(t, pe.PricePerCall, "%s 的 price_per_call 必须非 NULL（0 价也要显式 0）", want.model)
		require.Equal(t, want.price, *pe.PricePerCall, "%s 内置价", want.model)
	}

	// 幂等：第二次运行不改行、不新增、无告警。
	second, err := repos.EnsureToolCallPriceSeeds(ctx)
	require.NoError(t, err)
	require.Empty(t, second)
	for _, want := range toolSeedExpectation {
		rows, total, err := repos.PriceEntries.ListPriceEntries(ctx,
			repository.ListQuery{Limit: 10, Offset: 0}, nil, nil, nil, want.model)
		require.NoError(t, err)
		require.Equal(t, int64(1), total, "%s 恒一行（ON CONFLICT DO NOTHING）", want.model)
		require.Len(t, rows, 1)
		require.Equal(t, want.price, *rows[0].PricePerCall)
	}
}

// TestToolCallPriceSeedConflict 保留键被非 manual 行占用 → 不覆盖、读回报
// non_manual_source 告警（组合根只 WARN 不 fatal）。
func TestToolCallPriceSeedWarnsOnForeignRow(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()

	// 先清掉已种下的 manual 行，再放一行 litellm 占用同一个保留键。
	require.NoError(t, repos.PriceEntries.DeleteManual(ctx, domain.ToolPriceKeyWebSearch))
	foreign := int64(9999)
	_, err := repos.PriceEntries.UpsertFromLiteLLM(ctx, []*domain.PriceEntry{{
		Model: domain.ToolPriceKeyWebSearch, Mode: domain.PriceModeCall,
		PricePerCall: &foreign, Source: domain.PricingSourceLitellm,
	}})
	require.NoError(t, err)

	warnings, err := repos.EnsureToolCallPriceSeeds(ctx)
	require.NoError(t, err)
	require.Contains(t, warnings, "non_manual_source:"+domain.ToolPriceKeyWebSearch,
		"非 manual 占用必须读回报警；warnings=%v", warnings)
	require.NotContains(t, warnings, "non_manual_source:"+domain.ToolPriceKeyFileSearch,
		"其余两个保留键仍是新种的 manual 行")

	pe, err := repos.PriceEntries.GetPriceEntry(ctx, domain.ToolPriceKeyWebSearch)
	require.NoError(t, err)
	require.Equal(t, domain.PricingSourceLitellm, pe.Source, "已存在的行一律不覆盖")
	require.Equal(t, foreign, *pe.PricePerCall, "占用行的价保持原值")
}

// TestLiteLLMSyncKeepsToolSeeds litellm 同步守卫（WHERE source != 'manual'）：
// 同步批次即使含同名键也不得改写 manual 种子行。
func TestLiteLLMSyncKeepsToolSeeds(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()

	_, err := repos.EnsureToolCallPriceSeeds(ctx)
	require.NoError(t, err)

	// 同步批次刻意包含三个保留键（错误价）+ 一个普通模型。
	in, out := int64(1), int64(2)
	batch := []*domain.PriceEntry{
		{Model: domain.ToolPriceKeyWebSearch, Mode: domain.PriceModeToken, InputPerM: &in, OutputPerM: &out, Source: domain.PricingSourceLitellm},
		{Model: domain.ToolPriceKeyFileSearch, Mode: domain.PriceModeToken, InputPerM: &in, OutputPerM: &out, Source: domain.PricingSourceLitellm},
		{Model: domain.ToolPriceKeyWebFetch, Mode: domain.PriceModeToken, InputPerM: &in, OutputPerM: &out, Source: domain.PricingSourceLitellm},
		{Model: "pg-litellm-ordinary-model", Mode: domain.PriceModeToken, InputPerM: &in, OutputPerM: &out, Source: domain.PricingSourceLitellm},
	}
	_, err = repos.PriceEntries.UpsertFromLiteLLM(ctx, batch)
	require.NoError(t, err)

	for _, want := range toolSeedExpectation {
		pe, err := repos.PriceEntries.GetPriceEntry(ctx, want.model)
		require.NoError(t, err, "%s 同步后仍必须存在", want.model)
		require.Equal(t, domain.PricingSourceManual, pe.Source, "%s 种子行不得被 litellm 覆盖", want.model)
		require.Equal(t, domain.PriceModeCall, pe.Mode, "%s 必须仍是 mode=call", want.model)
		require.NotNil(t, pe.PricePerCall)
		require.Equal(t, want.price, *pe.PricePerCall, "%s 价不得被同步改写", want.model)
	}
	// 普通模型照常入库（守卫只保护 manual 行）。
	pe, err := repos.PriceEntries.GetPriceEntry(ctx, "pg-litellm-ordinary-model")
	require.NoError(t, err)
	require.Equal(t, domain.PricingSourceLitellm, pe.Source)
}
