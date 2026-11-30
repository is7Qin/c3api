// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// group_price_limit_pg_test.go：分组级价格覆盖上限的**并发** PG 验收（spec
// group-price-override §4.5 ⑤a/§12.1 service 行「上限并发」、brief §2.3 P3 必做项）。
//
// 场景：真实 PG + 真实仓储/事务；预置 499 个覆盖模型（上限 500），两个 goroutine
// 同时写两个**不同**新模型。写路径的 pg_advisory_xact_lock(group) 让两个写事务串行：
// 先到者 afterModels=500 成功提交，后到者 afterModels=501 → 400 ErrInvalidInput；
// 极端等待下（lock_timeout）也允许 55P03 失败侧，但绝不允许两个都成功。
// 终态断言 = 覆盖模型数 ≤ 上限（不允许两侧都写入造成 501）。
//
// 需要 PG（由 pgtest 的 require-PG 开关决定跳过/实跑；跳过不得当绿：报告里记录实跑结果）。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// TestGroupPriceOverrideLimitConcurrentPG 上限并发（一成功一 400/55P03，终态 ≤ 上限）。
func TestGroupPriceOverrideLimitConcurrentPG(t *testing.T) {
	dsn := pgtest.Clone(t)
	ctx := context.Background()
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.New(entsql.OpenDB(dialect.Postgres, db), false)
	require.NoError(t, err)

	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "gpo-limit-pg", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)

	// 预置 499 个覆盖模型（每个 1 条完整无条件 token 规则；单事务 499 次 Replace，
	// 冷路径一次性夹具）。用 TxStore 直写，避免 499 次 service 重载。
	err = repos.WithTx(ctx, func(tx repository.TxStore) error {
		for i := 0; i < domain.GroupPriceMaxModelsPerGroup-1; i++ {
			model := fmt.Sprintf("gpo-pg-%03d", i)
			if _, err := tx.ReplaceGroupPriceOverride(ctx, g.ID, model, gpoTokenMode(),
				[]*domain.PriceVariant{gpoTokenRule(1, 1, 2)}); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)

	svc := New(Deps{Store: repos, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes})
	require.NoError(t, svc.ReloadPricingCtx(ctx))

	models := []string{"gpo-pg-new-a", "gpo-pg-new-b"}
	errs := make([]error, len(models))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, model := range models {
		wg.Add(1)
		go func(i int, model string) {
			defer wg.Done()
			<-start // 屏障：两写尽量同时进入
			_, err := svc.ReplaceGroupPriceOverride(ctx, g.ID, model, gpoTokenMode(),
				[]*domain.PriceVariant{gpoTokenRule(1, 10, 20)})
			errs[i] = err
		}(i, model)
	}
	close(start)
	wg.Wait()

	successes := 0
	var failed error
	for _, err := range errs {
		if err == nil {
			successes++
			continue
		}
		failed = err
	}
	require.Equal(t, 1, successes, "上限并发只允许一个写成功（实际错误：%v）", errs)
	if !errors.Is(failed, ErrInvalidInput) {
		// lock_timeout 路径：极端等待下报 55P03（500）——允许，但必须显式登记而非静默。
		msg := failed.Error()
		require.True(t, strings.Contains(msg, "55P03") || strings.Contains(strings.ToLower(msg), "lock timeout"),
			"失败侧必须是 400 ErrInvalidInput 或 lock_timeout(55P03)：%v", failed)
	}

	// 终态 ≤ 上限：499 预置 + 恰好 1 个新模型 = 500。
	rows, err := repos.ListGroupPriceOverrides(ctx, g.ID)
	require.NoError(t, err)
	require.Equal(t, domain.GroupPriceMaxModelsPerGroup, len(rows), "终态覆盖模型数必须恰为上限，不得 501")
	_, err = repos.GetGroupPriceOverride(ctx, g.ID, models[0])
	if err != nil {
		require.ErrorIs(t, err, repository.ErrNotFound)
	}
	_, err = repos.GetGroupPriceOverride(ctx, g.ID, models[1])
	if err != nil {
		require.ErrorIs(t, err, repository.ErrNotFound)
	}
	// 恰好一个新模式落库。
	present := 0
	for _, model := range models {
		if _, err := repos.GetGroupPriceOverride(ctx, g.ID, model); err == nil {
			present++
		}
	}
	require.Equal(t, 1, present, "两个并发新模型只允许一个落库")
}
