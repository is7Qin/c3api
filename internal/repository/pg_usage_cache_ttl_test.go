// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// usage_logs 缓存写 1h 两列的真 PG 往返（spec 2026-12-01-cache-ttl-billing
// §6.1 #20 / R4.3 / R4.4）：
//
//   - 写面：`buildUsageLogCreate` 的两个 Set（token 恒落 NOT NULL DEFAULT 0；
//     price 可空 SetNillable）→ SQL 直查确认列值（不经 domain 映射）；
//   - 读面：`QueryUsages` 的 ent→domain 显式字段映射两字段（漏映射无编译错，
//     全链路静默 0/NULL——本用例是唯一 fail-loud 锚）；
//   - 无 1h 行语义：token=0（NOT NULL DEFAULT 0）、price IS NULL；5m token/价
//     不受影响。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// TestUsageLogCacheTTLColumnsRoundTrip 是 spec §6.1 #20。
func TestUsageLogCacheTTLColumnsRoundTrip(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	pool := pgSharedPool(t)

	// 有 1h 行：cc=500（5m 200 + 1h 300）、1h 审计价 600000、5m 审计价 375000。
	l1 := usageLogFor("ttl-1", time.Now().UTC())
	l1.CacheCreationTokens = 500
	l1.CacheCreation1hTokens = 300
	l1.PriceCacheCreationMillis = new(int64(510_000)) // 混合生效均价
	l1.PriceCacheCreation1hMillis = new(int64(600_000))
	require.NoError(t, repos.Usages.InsertBatch(ctx, []*domain.UsageLog{l1}))

	// SQL 直查：两列落值（token NOT NULL / price 可空）。
	var dbCC, dbCC1h int64
	var dbPrice5m, dbPrice1h int64
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT cache_creation_tokens, cache_creation_1h_tokens,
		        price_cache_creation_millis, price_cache_creation_1h_millis
		 FROM usage_logs WHERE request_id = 'ttl-1'`).Scan(&dbCC, &dbCC1h, &dbPrice5m, &dbPrice1h))
	require.Equal(t, int64(500), dbCC, "5m 总量列（既有落值行为不变）")
	require.Equal(t, int64(300), dbCC1h, "1h 明细列")
	require.Equal(t, int64(510_000), dbPrice5m, "5m/均价快照列")
	require.Equal(t, int64(600_000), dbPrice1h, "1h 审计价快照列")

	// 读面 roundtrip：QueryUsages 显式映射两字段。
	rows, err := repos.QueryUsages(ctx, repository.UsageQuery{Limit: 100})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, int64(500), rows[0].CacheCreationTokens)
	require.Equal(t, int64(300), rows[0].CacheCreation1hTokens, "QueryUsages 必须映射 cache_creation_1h_tokens")
	require.NotNil(t, rows[0].PriceCacheCreation1hMillis, "QueryUsages 必须映射 price_cache_creation_1h_millis")
	require.Equal(t, int64(600_000), *rows[0].PriceCacheCreation1hMillis)
	require.NotNil(t, rows[0].PriceCacheCreationMillis)
	require.Equal(t, int64(510_000), *rows[0].PriceCacheCreationMillis)

	// 无 1h 行：token=0（NOT NULL DEFAULT 0）、price IS NULL；5m token/价不变。
	l2 := usageLogFor("ttl-2", time.Now().UTC())
	l2.CacheCreationTokens = 200
	l2.PriceCacheCreationMillis = new(int64(375_000))
	require.NoError(t, repos.Usages.InsertBatch(ctx, []*domain.UsageLog{l2}))

	var dbCC2, dbCC1h2 int64
	var dbPrice1h2 *int64
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT cache_creation_tokens, cache_creation_1h_tokens, price_cache_creation_1h_millis
		 FROM usage_logs WHERE request_id = 'ttl-2'`).Scan(&dbCC2, &dbCC1h2, &dbPrice1h2))
	require.Equal(t, int64(200), dbCC2, "无 1h 行 5m token 不变")
	require.Zero(t, dbCC1h2, "无 1h 行 token 列 = 0（NOT NULL DEFAULT 0）")
	require.Nil(t, dbPrice1h2, "无 1h 行审计价 IS NULL")

	rows, err = repos.QueryUsages(ctx, repository.UsageQuery{Limit: 100})
	require.NoError(t, err)
	for _, r := range rows {
		if r.RequestID != "ttl-2" {
			continue
		}
		require.Zero(t, r.CacheCreation1hTokens, "无 1h 行读回 0")
		require.Nil(t, r.PriceCacheCreation1hMillis, "无 1h 行读回 nil")
		require.Equal(t, int64(200), r.CacheCreationTokens, "无 1h 行 5m token 读回不变")
		require.NotNil(t, r.PriceCacheCreationMillis)
		require.Equal(t, int64(375_000), *r.PriceCacheCreationMillis, "无 1h 行 5m 价快照读回不变")
	}
}
