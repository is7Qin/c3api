// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// 1h 缓存写价的持久化面（spec 2026-12-01-cache-ttl-billing §6.1 #23 / #24，真 PG）：
//
//   - #23 LiteLLM 批量 upsert：`price_entry_repo.go` 是**手写多行 INSERT**（insertCols /
//     updateCols / colsPerRow / `::jsonb` 列位 / args 顺序五处手工同步）。首插往返 +
//     同 model 二次 upsert 改 1h 价（updateCols 覆盖）把「只改一边」的漏法变成红；
//     同批 manual 行不被覆盖。
//   - #24 手工价 ent upsert：SetNillable 首插、nil → Clear（回退 5m 价）、显式 0 →
//     落 0（显式免费）三条语义，走 `GetPriceEntry`（= toDomainPriceEntry）读回。

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// cacheTTLInt64Ptr 局部指针 helper（外部测试包没有 domain 的测试 helper）。
func cacheTTLInt64Ptr(v int64) *int64 { return new(v) }

// TestPriceEntriesUpsertLiteLLMBatchCacheWrite1h 是 spec §6.1 #23。
func TestPriceEntriesUpsertLiteLLMBatchCacheWrite1h(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	pool := pgSharedPool(t)

	const model = "pg-cache-ttl-litellm"
	cw, cw1h := int64(375_000), int64(600_000)
	raw := json.RawMessage(`{"cache_creation_input_token_cost_above_1hr":6e-06}`)
	n, err := repos.PriceEntries.UpsertFromLiteLLM(ctx, []*domain.PriceEntry{{
		Model: model, Mode: domain.PriceModeToken,
		InputPerM: cacheTTLInt64Ptr(300_000), OutputPerM: cacheTTLInt64Ptr(1_500_000),
		CacheReadPerM: cacheTTLInt64Ptr(30_000), CacheWritePerM: &cw, CacheWrite1hPerM: &cw1h,
		Raw: raw, Source: domain.PricingSourceLitellm,
	}})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	// 库内直查：19 列首插的 args 顺序 / ::jsonb 列位（raw 从第 15 列后移成第 16 列）
	// 任一错位都会在这里表现为「值进了相邻列」或 raw 类型错误。
	var dbCW, dbCW1h int64
	var dbRaw string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT cache_write_per_m, cache_write_1h_per_m, raw::text FROM price_entries WHERE model = $1`,
		model).Scan(&dbCW, &dbCW1h, &dbRaw))
	require.Equal(t, cw, dbCW, "5m 价列")
	require.Equal(t, cw1h, dbCW1h, "1h 价列（args 顺序错位会串到相邻列）")
	require.JSONEq(t, string(raw), dbRaw, "raw 的 ::jsonb 位置随 1h 列后移（c==16）")

	// toDomainPriceEntry（经 GetPriceEntry）读到新列。
	got, err := repos.PriceEntries.GetPriceEntry(ctx, model)
	require.NoError(t, err)
	require.NotNil(t, got.CacheWrite1hPerM)
	require.Equal(t, cw1h, *got.CacheWrite1hPerM)

	// 同 model 二次 upsert 改 1h 价 → updateCols 必须覆盖（只改 insertCols 会静默不更新）。
	newCW1h := int64(900_000)
	_, err = repos.PriceEntries.UpsertFromLiteLLM(ctx, []*domain.PriceEntry{{
		Model: model, Mode: domain.PriceModeToken,
		InputPerM: cacheTTLInt64Ptr(300_000), OutputPerM: cacheTTLInt64Ptr(1_500_000),
		CacheWritePerM: &cw, CacheWrite1hPerM: &newCW1h,
		Source: domain.PricingSourceLitellm,
	}})
	require.NoError(t, err)
	got2, err := repos.PriceEntries.GetPriceEntry(ctx, model)
	require.NoError(t, err)
	require.NotNil(t, got2.CacheWrite1hPerM)
	require.Equal(t, newCW1h, *got2.CacheWrite1hPerM, "二次 upsert 必须经 updateCols 覆盖 1h 价")

	// manual 行不被 litellm 整批覆盖（含 1h 列）。
	const manualModel = "pg-cache-ttl-litellm-manual-guard"
	manualCW1h := int64(111_111)
	_, err = repos.PriceEntries.UpsertManual(ctx, &repository.PriceEntryManual{
		Model: manualModel, Mode: domain.PriceModeToken,
		InputPerM: cacheTTLInt64Ptr(100_000), OutputPerM: cacheTTLInt64Ptr(200_000),
		CacheWrite1hPerM: &manualCW1h,
	})
	require.NoError(t, err)
	_, err = repos.PriceEntries.UpsertFromLiteLLM(ctx, []*domain.PriceEntry{{
		Model: manualModel, Mode: domain.PriceModeToken,
		InputPerM: cacheTTLInt64Ptr(300_000), OutputPerM: cacheTTLInt64Ptr(1_500_000),
		CacheWritePerM: &cw, CacheWrite1hPerM: &cw1h,
		Source: domain.PricingSourceLitellm,
	}})
	require.NoError(t, err)
	gotManual, err := repos.PriceEntries.GetPriceEntry(ctx, manualModel)
	require.NoError(t, err)
	require.NotNil(t, gotManual.CacheWrite1hPerM)
	require.Equal(t, manualCW1h, *gotManual.CacheWrite1hPerM, "manual 行的 1h 价不得被 litellm 同步覆盖")
}

// TestPriceEntryUpsertManualCacheWrite1h 是 spec §6.1 #24。
func TestPriceEntryUpsertManualCacheWrite1h(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()

	const model = "pg-cache-ttl-manual"
	in, out := int64(300_000), int64(1_500_000)

	// 首插：SetNillableCacheWrite1hPerM 落值。
	cw1h := int64(450_000)
	got, err := repos.PriceEntries.UpsertManual(ctx, &repository.PriceEntryManual{
		Model: model, Mode: domain.PriceModeToken,
		InputPerM: &in, OutputPerM: &out, CacheWrite1hPerM: &cw1h,
	})
	require.NoError(t, err)
	require.NotNil(t, got.CacheWrite1hPerM)
	require.Equal(t, cw1h, *got.CacheWrite1hPerM)

	// 二次 upsert 不带 1h → Clear（nil = 未发布，成本回退 5m 价；不是 0）。
	got2, err := repos.PriceEntries.UpsertManual(ctx, &repository.PriceEntryManual{
		Model: model, Mode: domain.PriceModeToken,
		InputPerM: &in, OutputPerM: &out,
	})
	require.NoError(t, err)
	require.Nil(t, got2.CacheWrite1hPerM, "nil 输入必须 Clear（回退 5m 价，不是 0）")

	// 显式 0 = 免费（必须落 0，与 nil 语义可判别）。
	zero := int64(0)
	got3, err := repos.PriceEntries.UpsertManual(ctx, &repository.PriceEntryManual{
		Model: model, Mode: domain.PriceModeToken,
		InputPerM: &in, OutputPerM: &out, CacheWrite1hPerM: &zero,
	})
	require.NoError(t, err)
	require.NotNil(t, got3.CacheWrite1hPerM, "显式 0 不是 NULL")
	require.Zero(t, *got3.CacheWrite1hPerM)
}
