// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/pricing"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"

	// Registers pgtest's repository-dependent hooks.
	_ "github.com/is7qin/c3api/internal/testsupport/pgtest/pgrepo"
)

func newPGServiceRepos(t *testing.T) (*repository.Repository, *Service) {
	t.Helper()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	ctx := context.Background()
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	drv := entsql.OpenDB("postgres", db)
	repo, err := repository.NewWithPG(ctx, drv, false, pool)
	require.NoError(t, err)
	require.NoError(t, repo.EnsurePriceVariantsEffectCheck(ctx))
	_, err = pool.Exec(ctx, "DELETE FROM price_variants")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "DELETE FROM price_entries")
	require.NoError(t, err)
	svc := New(Deps{Store: repo, Scheduler: nil, Invalidate: NopInvalidator{}, Publisher: nil, RuleReload: nil, Auth: nil, Log: nil, EmailCodeStore: testEmailCodes})
	require.NoError(t, svc.ReloadPricingCtx(ctx))
	return repo, svc
}

func TestPricingMatrixSyncPG(t *testing.T) {
	repo, svc := newPGServiceRepos(t)
	ctx := t.Context()
	at := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	_, err := svc.UpsertPriceEntry(ctx, &repository.PriceEntryManual{
		Model: "manual", Mode: domain.PriceModeToken, InputPerM: new(int64(1000)), OutputPerM: new(int64(2000)),
	})
	require.NoError(t, err)
	_, err = svc.ReplacePriceVariants(ctx, "manual", []*domain.PriceVariant{{Seq: 99, MultBP: new(5000)}})
	require.NoError(t, err)

	const base = `{"mode":"chat","input_cost_per_token":8e-6,"output_cost_per_token":40e-6`
	const plain = `,"input_cost_per_token_priority":16e-6`
	const long = `,"input_cost_per_token_above_272k_tokens_priority":32e-6,
		"cache_read_input_token_cost_above_272k_tokens_priority":1.6e-6,
		"cache_creation_input_token_cost_above_272k_tokens_priority":40e-6`
	fetcher := &fakePriceFetcher{}
	setPrices := func(conditions string) {
		t.Helper()
		res, err := pricing.Parse([]byte(`{"auto":`+base+conditions+`},"manual":`+base+long+`}}`), nil)
		require.NoError(t, err)
		fetcher.res = res
	}
	w := pricing.NewSyncWorker(pricing.SyncWorkerConfig{
		Fetcher: fetcher, Repo: repo, Settings: svc, Reload: svc.ReloadPricingAndNotifyCompiler, Snapshot: svc,
	})
	setPrices(plain + long)
	preview, err := w.Preview(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, preview.VariantsChanged)
	_, err = repo.GetPriceEntry(ctx, "auto")
	require.ErrorIs(t, err, repository.ErrNotFound)

	// 启动/定时写入，手动重跑同一价格表。两次都只能替换自动来源。
	for run := range 2 {
		if run == 0 {
			require.NoError(t, w.Sync(ctx))
		} else {
			stats, err := w.SyncNow(ctx)
			require.NoError(t, err)
			require.Equal(t, 3, stats.Variants)
			require.Equal(t, 1, stats.Updated)
		}
		manual, err := svc.ListPriceVariants(ctx, "manual")
		require.NoError(t, err)
		require.Len(t, manual, 1)
		require.Equal(t, 99, manual[0].Seq)
		require.Equal(t, 5000, *manual[0].MultBP)
		auto, err := svc.ListPriceVariants(ctx, "auto")
		require.NoError(t, err)
		require.Len(t, auto, 2)
		combo := auto[0]
		require.Equal(t, "priority", *combo.ServiceTier)
		require.Equal(t, int64(272000), *combo.CtxMin)
		require.Equal(t, int64(1_600_000_000), *combo.SetCacheReadPerM)
		require.Equal(t, int64(40_000_000_000), *combo.SetCacheCreationPerM)
		p, ok := svc.ResolvePrices("auto", 272000, "priority", at)
		require.True(t, ok)
		require.Equal(t, int64(32_000_000_000), *p.InputPerM)
		require.Equal(t, combo.SetCacheReadPerM, p.CacheReadPerM)
		require.Equal(t, combo.SetCacheCreationPerM, p.CacheWritePerM)
	}

	setPrices(plain)
	_, err = w.SyncNow(ctx)
	require.NoError(t, err)
	remaining, err := svc.ListPriceVariants(ctx, "auto")
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.Nil(t, remaining[0].CtxMin)
	p, ok := svc.ResolvePrices("auto", 272000, "priority", at)
	require.True(t, ok)
	require.Equal(t, int64(16_000_000_000), *p.InputPerM)

	setPrices("") // 未提供任何有效变体不等于删除。
	require.NoError(t, w.Sync(ctx))
	rows, err := svc.ListPriceVariants(ctx, "auto")
	require.NoError(t, err)
	require.Equal(t, remaining, rows)

	// 第二行含 PG text 不能表示的 NUL。已删除的旧行和先插入的第一行必须一起回滚。
	setPrices(plain + long)
	for _, v := range fetcher.res.Variants {
		if v.Model == "auto" && v.Seq == 2 {
			v.ServiceTier = new("bad\x00tier")
		}
	}
	require.Error(t, w.Sync(ctx))
	rows, err = svc.ListPriceVariants(ctx, "auto")
	require.NoError(t, err)
	require.Equal(t, remaining, rows)
}

// TestSyncPricingGuardsManualVariants_PG 手工变体守卫的 PG 真库回归（后经
// pricing.SyncWorker 驱动：worker 持 fetcher+repo+settings+reload+snapshot，
// service 只出 settings 快照与快照 membership）：手工模型变体存活且 entry 保持
// manual；新模型落库且快照可解析（reload/publish/notify 链真实跑过）。
func TestSyncPricingGuardsManualVariants_PG(t *testing.T) {
	_, svc := newPGServiceRepos(t)
	ctx := context.Background()
	model := "pg-svc-guard-model"
	_, err := svc.UpsertPriceEntry(ctx, &repository.PriceEntryManual{Model: model, Mode: domain.PriceModeToken, InputPerM: new(int64(100000)), OutputPerM: new(int64(200000))})
	require.NoError(t, err)
	mult := 5000
	_, err = svc.ReplacePriceVariants(ctx, model, []*domain.PriceVariant{{Model: model, Seq: 99, MultBP: &mult}})
	require.NoError(t, err)
	// set price_source_url for sync
	_, err = svc.store.(*repository.Repository).Settings.Set(ctx, "price_source_url", domain.SettingTypeString, "http://example.com/prices.json")
	require.NoError(t, err)
	// fake fetcher emits variants for guard model + a brand-new model
	fetcher := &fakePriceFetcher{res: &pricing.FetchResult{
		PriceEntries: []*domain.PriceEntry{
			{Model: model, Mode: domain.PriceModeToken, InputPerM: new(int64(999)), OutputPerM: new(int64(999)), Source: domain.PricingSourceLitellm},
			{Model: "pg-svc-new-model", Mode: domain.PriceModeToken, InputPerM: new(int64(1000)), OutputPerM: new(int64(2000)), Source: domain.PricingSourceLitellm},
		},
		Variants: []*domain.PriceVariant{{Model: model, Seq: 1, MultBP: new(20000)}},
	}}
	w := pricing.NewSyncWorker(pricing.SyncWorkerConfig{
		Fetcher: fetcher, Repo: svc.store.(*repository.Repository), Settings: svc,
		Reload: svc.ReloadPricingAndNotifyCompiler, Snapshot: svc, Log: nil,
	})
	stats, err := w.SyncNow(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, stats.Rows)
	// admin variants must survive
	vars, err := svc.ListPriceVariants(ctx, model)
	require.NoError(t, err)
	require.Len(t, vars, 1)
	require.Equal(t, 99, vars[0].Seq)
	require.Equal(t, 5000, *vars[0].MultBP)
	// entry must remain manual
	pe, err := svc.GetPriceEntry(ctx, model)
	require.NoError(t, err)
	require.Equal(t, domain.PricingSourceManual, pe.Source)
	// new model landed AND snapshot reloaded (reload chain ran)
	_, ok := svc.ResolvePrices("pg-svc-new-model", 0, "auto", time.Now())
	require.True(t, ok, "sync 成功必须刷新快照（reload/publish/notify 链）")
}
