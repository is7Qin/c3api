// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// TestManualEntryModels_PG verifies ManualEntryModels returns only manual source models.
func TestManualEntryModels_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	// clean slate: create two entries via manual and litellm
	manualModel := "pg-guard-manual-model"
	liteModel := "pg-guard-lite-model"
	_, err := repos.PriceEntries.UpsertManual(ctx, &repository.PriceEntryManual{Model: manualModel, Mode: domain.PriceModeToken, InputPerM: new(int64(100000)), OutputPerM: new(int64(200000))})
	require.NoError(t, err)
	_, err = repos.PriceEntries.UpsertFromLiteLLM(ctx, []*domain.PriceEntry{{Model: liteModel, Mode: domain.PriceModeToken, InputPerM: new(int64(100000)), OutputPerM: new(int64(200000)), Source: domain.PricingSourceLitellm}})
	require.NoError(t, err)
	models, err := repos.PriceEntries.ManualEntryModels(ctx)
	require.NoError(t, err)
	require.Contains(t, models, manualModel)
	require.NotContains(t, models, liteModel)
}

func TestVariantGuard_ManualEntrySurvives_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := t.Context()
	_, err := repos.PriceEntries.UpsertManual(ctx, &repository.PriceEntryManual{Model: "manual", Mode: domain.PriceModeToken})
	require.NoError(t, err)
	_, err = repos.UpsertPriceEntriesFromLiteLLM(ctx, []*domain.PriceEntry{{Model: "auto", Mode: domain.PriceModeToken}})
	require.NoError(t, err)
	old, err := repos.PriceVariants.ReplaceBatch(ctx, "manual", []*domain.PriceVariant{{Seq: 99, MultBP: new(5000)}})
	require.NoError(t, err)
	require.Len(t, old, 1)

	n, err := repos.UpsertPriceVariantsFromLiteLLM(ctx, []*domain.PriceVariant{
		{Model: "manual", Seq: 1, MultBP: new(20000)},
		{Model: "orphan", Seq: 1, MultBP: new(20000)},
		{Model: "auto", Seq: 1, MultBP: new(20000)},
		{Model: "auto", Seq: 2, MultBP: new(30000)},
	})
	require.NoError(t, err)
	require.Equal(t, 2, n, "only committed automatic variants count")
	manual, err := repos.ListPriceVariants(ctx, "manual")
	require.NoError(t, err)
	require.Equal(t, old, manual)
	require.Equal(t, 99, manual[0].Seq)
	require.Equal(t, 5000, *manual[0].MultBP)
	orphan, err := repos.ListPriceVariants(ctx, "orphan")
	require.NoError(t, err)
	require.Empty(t, orphan)
	auto, err := repos.ListPriceVariants(ctx, "auto")
	require.NoError(t, err)
	require.Len(t, auto, 2)

	// 管理员仍可直接改写手工模型并读回，也可显式清空。
	edited, err := repos.PriceVariants.ReplaceBatch(ctx, "manual", []*domain.PriceVariant{{Seq: 1, MultBP: new(20000)}})
	require.NoError(t, err)
	require.Len(t, edited, 1)
	require.Equal(t, 1, edited[0].Seq)
	cleared, err := repos.PriceVariants.ReplaceBatch(ctx, "manual", nil)
	require.NoError(t, err)
	require.Empty(t, cleared)
}

func TestVariantGuardConcurrentTakeoverPG(t *testing.T) {
	repos := newPGReposShared(t)
	admin, monitor := pgSharedConn(t), pgSharedConn(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := repos.UpsertPriceEntriesFromLiteLLM(ctx, []*domain.PriceEntry{{Model: "m", Mode: domain.PriceModeToken}})
	require.NoError(t, err)
	old, err := repos.PriceVariants.ReplaceBatch(ctx, "m", []*domain.PriceVariant{{Seq: 99, MultBP: new(5000)}})
	require.NoError(t, err)
	tx, err := admin.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(t.Context())
	_, err = tx.Exec(ctx, `UPDATE price_entries SET source='manual' WHERE model='m'`)
	require.NoError(t, err)

	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := repos.UpsertPriceVariantsFromLiteLLM(ctx, []*domain.PriceVariant{{Model: "m", Seq: 1, MultBP: new(20000)}})
		done <- result{n, err}
	}()
	// 只有 PG 确认导入正在等本事务的锁，才提交接管。
	require.NoError(t, pgtest.WaitForBlockedWriter(ctx, monitor))
	require.NoError(t, tx.Commit(ctx))
	select {
	case r := <-done:
		require.NoError(t, r.err)
		require.Zero(t, r.n)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	rows, err := repos.ListPriceVariants(ctx, "m")
	require.NoError(t, err)
	require.Equal(t, old, rows)
}

// TestDeletePriceEntryCascadeManual_PG verifies manual entry+variant →
// WithTx{DeletePriceVariantsByModel; DeletePriceEntryManual} → both tables empty.
// 冒烟发现 2026-08-24：删条目不清变体致孤儿挂新条目。
func TestDeletePriceEntryCascadeManual_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	model := "pg-cascade-manual-model"
	_, err := repos.PriceEntries.UpsertManual(ctx, &repository.PriceEntryManual{Model: model, Mode: domain.PriceModeToken, InputPerM: new(int64(100000)), OutputPerM: new(int64(200000))})
	require.NoError(t, err)
	mult := 5000
	_, err = repos.PriceVariants.ReplaceBatch(ctx, model, []*domain.PriceVariant{{Model: model, Seq: 1, MultBP: &mult}, {Model: model, Seq: 2, MultBP: &mult}})
	require.NoError(t, err)
	err = repos.WithTx(ctx, func(tx repository.TxStore) error {
		if err := tx.DeletePriceVariantsByModel(ctx, model); err != nil {
			return err
		}
		return tx.DeletePriceEntryManual(ctx, model)
	})
	require.NoError(t, err)
	_, err = repos.PriceEntries.GetPriceEntry(ctx, model)
	require.ErrorIs(t, err, repository.ErrNotFound)
	vars, err := repos.PriceVariants.ListByModel(ctx, model)
	require.NoError(t, err)
	require.Empty(t, vars, "variants must be cascade-deleted with manual entry")
}

// TestVariantImageOverridesRoundTrip_PG verifies image-mode entry +
// img overrides round-trip via ReplaceBatch + ListByModel.
func TestVariantImageOverridesRoundTrip_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	model := "pg-variant-image-model"
	_, err := repos.PriceEntries.UpsertManual(ctx, &repository.PriceEntryManual{Model: model, Mode: domain.PriceModeImage, ImgInTokPerM: new(int64(100)), ImgOutTokPerM: new(int64(200)), PricePerImage: new(int64(300))})
	require.NoError(t, err)
	imgIn := int64(111)
	imgOut := int64(222)
	perImg := int64(333)
	_, err = repos.PriceVariants.ReplaceBatch(ctx, model, []*domain.PriceVariant{{Model: model, Seq: 1, SetImgInTokPerM: &imgIn, SetImgOutTokPerM: &imgOut, SetPricePerImage: &perImg}})
	require.NoError(t, err)
	vars, err := repos.PriceVariants.ListByModel(ctx, model)
	require.NoError(t, err)
	require.Len(t, vars, 1)
	require.Equal(t, imgIn, *vars[0].SetImgInTokPerM)
	require.Equal(t, imgOut, *vars[0].SetImgOutTokPerM)
	require.Equal(t, perImg, *vars[0].SetPricePerImage)
	// resolver yields same
	entry, err := repos.PriceEntries.GetPriceEntry(ctx, model)
	require.NoError(t, err)
	rp, ok := domain.ResolveEntryPrices(entry, vars, "auto", 0, time.Now())
	require.True(t, ok)
	require.Equal(t, imgIn, *rp.ImgInTokPerM)
	require.Equal(t, imgOut, *rp.ImgOutTokPerM)
	require.Equal(t, perImg, *rp.PricePerImage)
}

// TestCodexSearchSeed_Idempotent_PG verifies seed is idempotent and source=manual.
func TestCodexSearchSeed_Idempotent_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	// ensure seed runs
	require.NoError(t, repos.EnsureCodexSearchSeed(ctx))
	pe, err := repos.PriceEntries.GetPriceEntry(ctx, domain.CodexSearchModel)
	require.NoError(t, err)
	require.Equal(t, domain.CodexSearchModel, pe.Model)
	require.Equal(t, domain.PriceModeCall, pe.Mode)
	require.Equal(t, domain.PricingSourceManual, pe.Source)
	require.NotNil(t, pe.PricePerCall)
	require.Equal(t, domain.DefaultCodexSearchPricePerCall, *pe.PricePerCall)
	// idempotent second run
	require.NoError(t, repos.EnsureCodexSearchSeed(ctx))
	// still exactly 1 row for that model (ON CONFLICT DO NOTHING)
	pe2, err := repos.PriceEntries.GetPriceEntry(ctx, domain.CodexSearchModel)
	require.NoError(t, err)
	require.Equal(t, pe.Model, pe2.Model)
	require.Equal(t, *pe.PricePerCall, *pe2.PricePerCall)
	// count via List with model filter
	rows, total, err := repos.PriceEntries.ListPriceEntries(ctx, repository.ListQuery{Limit: 10, Offset: 0}, nil, nil, nil, domain.CodexSearchModel)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, rows, 1)
}

// TestDeletePriceEntryCascadeLitellmConflict_PG verifies guard: litellm
// entry+variant → same cascade → ErrConflict AND variants intact (whole tx rolled back).
func TestDeletePriceEntryCascadeLitellmConflict_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	model := "pg-cascade-litellm-model"
	_, err := repos.PriceEntries.UpsertFromLiteLLM(ctx, []*domain.PriceEntry{{Model: model, Mode: domain.PriceModeToken, InputPerM: new(int64(100000)), OutputPerM: new(int64(200000)), Source: domain.PricingSourceLitellm}})
	require.NoError(t, err)
	mult := 7000
	_, err = repos.PriceVariants.ReplaceBatch(ctx, model, []*domain.PriceVariant{{Model: model, Seq: 1, MultBP: &mult}})
	require.NoError(t, err)
	err = repos.WithTx(ctx, func(tx repository.TxStore) error {
		if err := tx.DeletePriceVariantsByModel(ctx, model); err != nil {
			return err
		}
		return tx.DeletePriceEntryManual(ctx, model)
	})
	require.ErrorIs(t, err, repository.ErrConflict)
	// entry still exists
	pe, err := repos.PriceEntries.GetPriceEntry(ctx, model)
	require.NoError(t, err)
	require.Equal(t, model, pe.Model)
	require.Equal(t, domain.PricingSourceLitellm, pe.Source)
	// variants intact due to rollback
	vars, err := repos.PriceVariants.ListByModel(ctx, model)
	require.NoError(t, err)
	require.Len(t, vars, 1)
	require.Equal(t, 1, vars[0].Seq)
	require.Equal(t, 7000, *vars[0].MultBP)
}
