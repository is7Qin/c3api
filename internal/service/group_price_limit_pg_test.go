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
	// 与生产组合根同款：NewWithPG 带上 pgxpool，事务面（WithTx/advisory lock）走真池。
	repos, err := repository.NewWithPG(t.Context(), entsql.OpenDB(dialect.Postgres, db), false, pool)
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

// TestGroupPriceOverrideReplaceEchoTimestampsPG P3 审 I1 的 service 面（PUT 响应
// 回显源）：ReplaceGroupPriceOverride 的返回值规则 CreatedAt/UpdatedAt 必须非零，
// 且与随后 GetGroupPriceOverride（管理面 GET 的权威读）逐字段相等：
// Mode / Seq / 每条规则效果 / 时间戳。
func TestGroupPriceOverrideReplaceEchoTimestampsPG(t *testing.T) {
	dsn := pgtest.Clone(t)
	ctx := context.Background()
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithPG(t.Context(), entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	svc := New(Deps{Store: repos, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes})

	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "gpo-echo-pg", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)

	// 无基底模型（standalone）：条件规则两条（其一带 multiplier）+ 恰好一条无条件
	// 规则排最后且 token 面完整（④c/④d/④e/④f）。
	mult := 12000
	ctxMin := int64(1000)
	input, output := int64(3), int64(7)
	rules := []*domain.PriceVariant{
		{Seq: 1, ServiceTier: new("priority"), SetInputPerM: new(int64(900000))},
		{Seq: 2, CtxMin: &ctxMin, MultBP: &mult},
		{Seq: 3, SetInputPerM: &input, SetOutputPerM: &output},
	}
	mode := domain.PriceModeToken
	echo, err := svc.ReplaceGroupPriceOverride(ctx, g.ID, "gpo-echo-pg-model", &mode, rules)
	require.NoError(t, err)
	require.NotNil(t, echo)
	require.Equal(t, g.ID, echo.GroupID)
	require.Equal(t, "gpo-echo-pg-model", echo.Model)
	require.NotNil(t, echo.Mode)
	require.Equal(t, mode, *echo.Mode)
	require.Len(t, echo.Rules, 3)
	for i, rule := range echo.Rules {
		require.False(t, rule.CreatedAt.IsZero(), "PUT 回显规则 %d 的 created_at 不得为零值", i)
		require.False(t, rule.UpdatedAt.IsZero(), "PUT 回显规则 %d 的 updated_at 不得为零值", i)
	}

	got, err := svc.GetGroupPriceOverride(ctx, g.ID, "gpo-echo-pg-model")
	require.NoError(t, err)
	require.Equal(t, echo.Mode, got.Mode, "PUT 回显 Mode 必须等于随后 GET（含 nil 归一语义）")
	require.Len(t, got.Rules, len(echo.Rules))
	for i := range echo.Rules {
		require.Equal(t, echo.Rules[i].Seq, got.Rules[i].Seq)
		require.Equal(t, echo.Rules[i].ServiceTier, got.Rules[i].ServiceTier)
		require.Equal(t, echo.Rules[i].SetInputPerM, got.Rules[i].SetInputPerM)
		require.Equal(t, echo.Rules[i].SetOutputPerM, got.Rules[i].SetOutputPerM)
		require.Equal(t, echo.Rules[i].MultBP, got.Rules[i].MultBP)
		require.Equal(t, echo.Rules[i].CreatedAt, got.Rules[i].CreatedAt,
			"PUT 回显 created_at 必须等于随后 GET 的持久化真值")
		require.Equal(t, echo.Rules[i].UpdatedAt, got.Rules[i].UpdatedAt,
			"PUT 回显 updated_at 必须等于随后 GET 的持久化真值")
	}
}
