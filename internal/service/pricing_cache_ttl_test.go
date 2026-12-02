// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 1h 缓存写价的写面校验（spec 2026-12-01-cache-ttl-billing R2.5 / §6.1 #25）：
// 负值 = 400（ErrInvalidInput，与其余 8 个价格分量同一 nonNeg 表）；nil / 0 合法
// （nil = 未发布 → 成本回退 5m 价；0 = 显式免费）。校验与写库都在同一 service 入口，
// 这里用 fakeStore 断言「拒绝时未落库、合法时 Round-trip」。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// TestPriceEntryNegative1hRejected 是 spec §6.1 #25 的命名落点（R2.5：负值 400 且
// 不落库）；同文件的 nil / 0 / 正价子用例是补充合法路径。
func TestPriceEntryNegative1hRejected(t *testing.T) {
	ctx := context.Background()
	in, out := int64(300_000), int64(1_500_000)

	t.Run("negative 1h rejected", func(t *testing.T) {
		fs := newFakeStore()
		svc := newPricingSvc(t, fs)
		neg := int64(-1)
		_, err := svc.UpsertPriceEntry(ctx, &repository.PriceEntryManual{
			Model: "cache-ttl-neg", Mode: domain.PriceModeToken,
			InputPerM: &in, OutputPerM: &out, CacheWrite1hPerM: &neg,
		})
		require.ErrorIs(t, err, ErrInvalidInput)
		_, err = fs.GetPriceEntry(ctx, "cache-ttl-neg")
		require.ErrorIs(t, err, repository.ErrNotFound, "校验拒绝不得落库")
	})

	t.Run("nil and 0 accepted", func(t *testing.T) {
		fs := newFakeStore()
		svc := newPricingSvc(t, fs)
		// nil = 未发布
		got, err := svc.UpsertPriceEntry(ctx, &repository.PriceEntryManual{
			Model: "cache-ttl-nil", Mode: domain.PriceModeToken,
			InputPerM: &in, OutputPerM: &out,
		})
		require.NoError(t, err)
		require.Nil(t, got.CacheWrite1hPerM)
		// 0 = 显式免费（必须不同于 nil）
		zero := int64(0)
		got, err = svc.UpsertPriceEntry(ctx, &repository.PriceEntryManual{
			Model: "cache-ttl-zero", Mode: domain.PriceModeToken,
			InputPerM: &in, OutputPerM: &out, CacheWrite1hPerM: &zero,
		})
		require.NoError(t, err)
		require.NotNil(t, got.CacheWrite1hPerM)
		require.Zero(t, *got.CacheWrite1hPerM)
	})

	t.Run("positive 1h round-trips", func(t *testing.T) {
		fs := newFakeStore()
		svc := newPricingSvc(t, fs)
		cw1h := int64(600_000)
		got, err := svc.UpsertPriceEntry(ctx, &repository.PriceEntryManual{
			Model: "cache-ttl-pos", Mode: domain.PriceModeToken,
			InputPerM: &in, OutputPerM: &out, CacheWrite1hPerM: &cw1h,
		})
		require.NoError(t, err)
		require.NotNil(t, got.CacheWrite1hPerM)
		require.Equal(t, cw1h, *got.CacheWrite1hPerM)
	})
}
