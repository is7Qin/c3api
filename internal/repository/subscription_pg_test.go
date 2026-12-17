// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// 订阅制四表 + `orders` 四列的**真实 PostgreSQL** 面（任务 spec
// `subscription-service` §4.2 / §8 S3·S4·S9·S10·S12·S15）。
//
// 为什么必须上真库：本切片的持久面是**手写 0023 迁移 + raw SQL**，没有任何 ent
// 实体兜底。fake 无法表达的东西恰好是全部判据：
//   - `ON CONFLICT (subscription_id, cycle_index, segment) DO NOTHING RETURNING id`
//     的 0 行语义（发放幂等闸门）；
//   - `subscription_cycles_order_id` / `subscriptions_one_active_user` 的部分唯一
//     索引（23505）；
//   - `WHERE settled_at IS NULL` + `FOR UPDATE` 的收口幂等；
//   - `UPDATE … WHERE id=$1 AND balance >= $2 RETURNING balance` 的条件扣款；
//   - `orders` 的四个订阅列**只有 raw SQL 读得到**（ent 的 toDomainOrder 恒零值）。
//
// 基座与 order_repo_pg_test.go 同款（`newPGReposShared` → pgtest.Clone）。

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/jackc/pgx/v5/pgconn"
)

// pgSubUser 建一个可挂订阅的用户（`subscriptions.user_id` 有 ON DELETE CASCADE FK）。
func pgSubUser(t *testing.T, repos *repository.Repository, email string, balance int64) *domain.User {
	t.Helper()
	u, err := repos.CreateUser(context.Background(), &domain.User{
		Email: email, PasswordHash: "x", Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	if balance != 0 {
		require.NoError(t, repos.UpdateUserBalance(context.Background(), u.ID, balance))
	}
	return u
}

// pgSubPlan 建一个套餐（period_kind/count 走 domain 词表）。
func pgSubPlan(t *testing.T, repos *repository.Repository, name string, price, allowance int64, months int) *domain.SubscriptionPlan {
	t.Helper()
	p, err := repos.CreatePlan(context.Background(), &domain.SubscriptionPlan{
		Name: name, Description: "pg fixture", PeriodKind: domain.PeriodKindMonths,
		PeriodCount: months, Price: price, Allowance: allowance,
		Enabled: true, GraceDays: 3, ConcurrencyFloor: 2,
	})
	require.NoError(t, err)
	return p
}

// pgSubFor 造一条订阅行的参数（时间基准固定，避免墙上时钟漂移）。
func pgSubFor(t *testing.T, user *domain.User, plan *domain.SubscriptionPlan, startedAt time.Time) *domain.Subscription {
	t.Helper()
	end, err := domain.AdvanceBoundary(startedAt, plan.PeriodKind, plan.PeriodCount, startedAt.Day(), time.UTC)
	require.NoError(t, err)
	return &domain.Subscription{
		UserID: user.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance, GroupID: plan.GroupID,
		ConcurrencyFloor: plan.ConcurrencyFloor, GraceDays: plan.GraceDays,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
		StartedAt: startedAt, PeriodStart: startedAt, PeriodEnd: end,
		AnchorDay: startedAt.Day(), AutoRenew: false,
	}
}

// pgSubInsert 在事务外插订阅行（直接方法即可：`*Repository` 同时实现 Store 与 TxStore）。
func pgSubInsert(t *testing.T, repos *repository.Repository, s *domain.Subscription) *domain.Subscription {
	t.Helper()
	created, err := repos.CreateSubscription(context.Background(), s)
	require.NoError(t, err)
	return created
}

// TestSubscriptionPlanCRUD_PG S1：创建 / 名称唯一冲突 / 更新 / 软删 / 列表过滤。
func TestSubscriptionPlanCRUD_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()

	p := pgSubPlan(t, repos, "pg-plan-basic", 100_000_000, 50_000_000, 1)
	require.NotZero(t, p.ID)
	require.Equal(t, p.ID, p.ID)
	require.Nil(t, p.DeletedAt)

	t.Run("名称唯一冲突 ⇒ ErrConflict", func(t *testing.T) {
		_, err := repos.CreatePlan(ctx, &domain.SubscriptionPlan{
			Name: "pg-plan-basic", PeriodKind: domain.PeriodKindMonths, PeriodCount: 1,
			Price: 1, Allowance: 0, Enabled: true,
		})
		require.ErrorIs(t, err, repository.ErrConflict, "subscription_plans_name_key 必须归一成 ErrConflict")
		// 真库证 409 文案（复核轮 B2）：`httpface` 把 err.Error() 原样写进 body，
		// 所以 PG 的主消息与约束名一个字节都不能出现——只有 curated 的 what。
		require.Contains(t, err.Error(), `create plan "pg-plan-basic"`,
			"409 body 只带 curated detail")
		require.NotContains(t, err.Error(), "duplicate key",
			"PG 主消息不得进 409 响应体")
		require.NotContains(t, err.Error(), "subscription_plans_name_key",
			"库内约束名不得进 409 响应体（诊断走错误链，不走客户端文案）")
		// 链上仍能拿到 PG 约束名 ⇒ 日志/诊断不受影响。
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr, "原始 PG 错误必须留在链上")
		require.Equal(t, "subscription_plans_name_key", pgErr.ConstraintName)
	})

	t.Run("更新可变列", func(t *testing.T) {
		p.Name = "pg-plan-renamed"
		p.Price = 222_000_000
		p.Enabled = false
		got, err := repos.UpdatePlan(ctx, p)
		require.NoError(t, err)
		require.Equal(t, "pg-plan-renamed", got.Name)
		require.Equal(t, int64(222_000_000), got.Price)
		require.False(t, got.Enabled)
	})

	t.Run("列表过滤：停用行/软删行", func(t *testing.T) {
		enabled := true
		avail, total, err := repos.ListPlans(ctx, inputmodel.PlanListQuery{Enabled: &enabled})
		require.NoError(t, err)
		require.Zero(t, total)
		require.Empty(t, avail, "用户面谓词（enabled + 未软删）看不到停用行")

		all, totalAll, err := repos.ListPlans(ctx, inputmodel.PlanListQuery{IncludeDeleted: true})
		require.NoError(t, err)
		require.EqualValues(t, 1, totalAll)
		require.Len(t, all, 1)
	})

	t.Run("软删后用户面不可见、管理面仍可见", func(t *testing.T) {
		require.NoError(t, repos.SoftDeletePlan(ctx, p.ID))
		got, err := repos.GetPlan(ctx, p.ID)
		require.NoError(t, err, "GetPlan 含软删行（存量订阅的 plan_id 仍指向它）")
		require.NotNil(t, got.DeletedAt)
		require.False(t, got.Enabled)

		enabled := true
		_, total, err := repos.ListPlans(ctx, inputmodel.PlanListQuery{Enabled: &enabled})
		require.NoError(t, err)
		require.Zero(t, total)
	})

	t.Run("非法 period_kind ⇒ ErrInvalidInput", func(t *testing.T) {
		_, err := repos.CreatePlan(ctx, &domain.SubscriptionPlan{
			Name: "pg-plan-bad-kind", PeriodKind: "years", PeriodCount: 1,
		})
		require.ErrorIs(t, err, repository.ErrInvalidInput)
	})
}

func TestSubscriptionAdminPages_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := t.Context()
	u := pgSubUser(t, repos, "pages@example.invalid", 0)
	start := time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC)
	conn := pgSharedConn(t)
	seed := func(from, to int) {
		t.Helper()
		_, err := conn.Exec(ctx, `WITH plans AS (
			INSERT INTO subscription_plans (name, period_kind, period_count, price, allowance, sort)
			SELECT 'page-' || i, 'days', 30, 150, 100, i % 2 FROM generate_series($1::int, $2::int) i
			RETURNING id
		) INSERT INTO subscriptions (user_id, plan_id, period_kind, period_count, price, allowance,
			status, source, started_at, period_start, period_end, anchor_day)
		SELECT $3, id, 'days', 30, 150, 100, 'expired', 'admin', $4, $4, $4::timestamptz + interval '30 days', 15
		FROM plans`, from, to, u.ID, start)
		require.NoError(t, err)
	}
	list := func(limit, offset, want, wantTotal int) ([]*domain.SubscriptionPlan, []*domain.Subscription) {
		t.Helper()
		plans, total, err := repos.ListPlans(ctx, inputmodel.PlanListQuery{Limit: limit, Offset: offset})
		require.NoError(t, err)
		require.EqualValues(t, wantTotal, total)
		require.Equal(t, want, len(plans))
		subs, total, err := repos.ListSubscriptions(ctx, inputmodel.SubscriptionListQuery{Limit: limit, Offset: offset})
		require.NoError(t, err)
		require.EqualValues(t, wantTotal, total)
		require.Equal(t, want, len(subs))
		return plans, subs
	}

	seed(1, 250)
	firstPlans, firstSubs := list(200, 0, 200, 250)
	lastPlans, lastSubs := list(200, 200, 50, 250)
	plans, subs := list(1000, 0, 250, 250)
	require.Equal(t, plans, append(firstPlans, lastPlans...))
	require.Equal(t, subs, append(firstSubs, lastSubs...))
	defaultPlans, defaultSubs := list(0, -1, 20, 250)
	require.Equal(t, plans[:20], defaultPlans)
	require.Equal(t, subs[:20], defaultSubs)

	// 多放一行，直接从两个仓储入口验证超限只返回 1000 行，total 不截断。
	seed(251, 1001)
	list(1001, 0, 1000, 1001)
}

func TestSubscriptionLookupMissing_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := t.Context()
	u := pgSubUser(t, repos, "no-active-sub@example.invalid", 0)
	const missingID int64 = 731

	sub, err := repos.GetSubscription(ctx, missingID)
	require.Nil(t, sub)
	require.ErrorIs(t, err, repository.ErrNotFound)
	active, err := repos.GetActiveSubscriptionByUser(ctx, u.ID)
	require.NoError(t, err)
	require.Nil(t, active)

	err = repos.WithTx(ctx, func(tx repository.TxStore) error {
		active, err := tx.GetActiveSubscriptionForUserForUpdate(ctx, u.ID)
		require.NoError(t, err)
		require.Nil(t, active)
		sub, err := tx.GetSubscriptionForUpdate(ctx, missingID)
		require.Nil(t, sub)
		return err
	})
	require.ErrorIs(t, err, repository.ErrNotFound)
}

// TestSubscriptionRowLifecycle_PG 订阅行：一人一活跃（部分唯一）+ 各写原语。
func TestSubscriptionRowLifecycle_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	u := pgSubUser(t, repos, "pg-sub-lifecycle@example.com", 0)
	plan := pgSubPlan(t, repos, "pg-plan-lifecycle", 100, 10, 1)
	started := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	sub := pgSubInsert(t, repos, pgSubFor(t, u, plan, started))
	require.Equal(t, domain.SubscriptionStatusActive, sub.Status)

	t.Run("一人一活跃 ⇒ 23505 归一成 ErrConflict", func(t *testing.T) {
		dup := pgSubFor(t, u, plan, started.Add(24*time.Hour))
		_, err := repos.CreateSubscription(ctx, dup)
		require.ErrorIs(t, err, repository.ErrConflict,
			"subscriptions_one_active_user 必须挡住第二条活跃行")
	})

	t.Run("GetActiveSubscriptionByUser 命中索引谓词", func(t *testing.T) {
		got, err := repos.GetActiveSubscriptionByUser(ctx, u.ID)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, sub.ID, got.ID)
	})

	t.Run("SetAutoRenew 只改一列", func(t *testing.T) {
		require.NoError(t, repos.SetAutoRenew(ctx, sub.ID, true))
		got, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.True(t, got.AutoRenew)
		require.Equal(t, sub.PeriodEnd, got.PeriodEnd, "不碰时间真值")
	})

	t.Run("UpdateSubscriptionTerms 只改条款（含 plan_id）且不动时间真值", func(t *testing.T) {
		target := pgSubPlan(t, repos, "pg-plan-terms-target", 999, 42, 3)
		before, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		before.PlanID = target.ID
		before.PeriodKind, before.PeriodCount = target.PeriodKind, target.PeriodCount
		before.Price, before.Allowance = target.Price, target.Allowance
		require.NoError(t, repos.UpdateSubscriptionTerms(ctx, before))
		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, target.ID, after.PlanID)
		require.Equal(t, int64(42), after.Allowance)
		require.Equal(t, sub.StartedAt, after.StartedAt)
		require.Equal(t, sub.PeriodStart, after.PeriodStart)
		require.Equal(t, sub.PeriodEnd, after.PeriodEnd)
		require.Equal(t, sub.AnchorDay, after.AnchorDay)
	})

	t.Run("SetCanceledAt 同时落 status=canceled ⇒ 释放一人一活跃名额", func(t *testing.T) {
		now := time.Now().UTC()
		require.NoError(t, repos.SetCanceledAt(ctx, sub.ID, now))
		got, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.NotNil(t, got.CanceledAt)
		require.Equal(t, domain.SubscriptionStatusCanceled, got.Status,
			"只写 canceled_at 会让部分唯一索引仍把该行算作活跃")

		next := pgSubFor(t, u, plan, started.Add(48*time.Hour))
		created := pgSubInsert(t, repos, next)
		require.NotZero(t, created.ID, "终态行不占名额 ⇒ 重购是合法新行")
	})

	t.Run("GetSubscriptionForUpdate / GetActiveSubscriptionForUserForUpdate 在事务内可用", func(t *testing.T) {
		var locked *domain.Subscription
		require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
			var err error
			locked, err = tx.GetActiveSubscriptionForUserForUpdate(ctx, u.ID)
			if err != nil {
				return err
			}
			if locked == nil {
				return fmt.Errorf("expected an active subscription")
			}
			byID, err := tx.GetSubscriptionForUpdate(ctx, locked.ID)
			if err != nil {
				return err
			}
			require.NotNil(t, byID)
			require.Equal(t, locked.ID, byID.ID)
			return nil
		}))
		require.NotNil(t, locked)
	})

	t.Run("ListSubscriptions 按用户/状态过滤且 total 与行集一致", func(t *testing.T) {
		rows, total, err := repos.ListSubscriptions(ctx, inputmodel.SubscriptionListQuery{UserID: u.ID})
		require.NoError(t, err)
		require.EqualValues(t, 2, total)
		require.Len(t, rows, 2)

		canceled := domain.SubscriptionStatusCanceled
		rows, total, err = repos.ListSubscriptions(ctx, inputmodel.SubscriptionListQuery{
			UserID: u.ID, Status: &canceled,
		})
		require.NoError(t, err)
		require.EqualValues(t, 1, total)
		require.Len(t, rows, 1)

		// 用户面复用同一条分页查询：旧的终态行在第二页，total 不受分页影响。
		rows, total, err = repos.ListSubscriptions(ctx, inputmodel.SubscriptionListQuery{UserID: u.ID, Limit: 1, Offset: 1})
		require.NoError(t, err)
		require.EqualValues(t, 2, total)
		require.Len(t, rows, 1)
		require.Equal(t, sub.ID, rows[0].ID)
		require.Equal(t, u.ID, rows[0].UserID)
	})
}

// TestSubscriptionCycleUniqueness_PG S15：发放幂等闸门 + 一单两周期 23505 + 8 并发。
func TestSubscriptionCycleUniqueness_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	u := pgSubUser(t, repos, "pg-cycle-unique@example.com", 0)
	plan := pgSubPlan(t, repos, "pg-plan-cycle", 100, 10, 1)
	started := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	sub := pgSubInsert(t, repos, pgSubFor(t, u, plan, started))

	mkCycle := func(n, seg int, orderID *int64) *domain.SubscriptionCycle {
		end := started.AddDate(0, n+1, 0)
		return &domain.SubscriptionCycle{
			SubscriptionID: sub.ID, CycleIndex: n, Segment: seg,
			PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			PeriodStart: started.AddDate(0, n, 0), PeriodEnd: end,
			GrantedAmount: 10, ProrationBP: 10000, OrderID: orderID,
		}
	}

	t.Run("同槽同段第二次 INSERT 返回 inserted=false（不是错误）", func(t *testing.T) {
		id, inserted, err := repos.InsertCycle(ctx, mkCycle(0, 0, nil))
		require.NoError(t, err)
		require.True(t, inserted)
		require.NotZero(t, id)

		id2, inserted2, err := repos.InsertCycle(ctx, mkCycle(0, 0, nil))
		require.NoError(t, err, "ON CONFLICT DO NOTHING 是正常路径")
		require.False(t, inserted2)
		require.Zero(t, id2)
	})

	t.Run("8 并发插同一槽只成功一次", func(t *testing.T) {
		const workers = 8
		start := make(chan struct{})
		inserted := make([]bool, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				_, inserted[i], errs[i] = repos.InsertCycle(ctx, mkCycle(1, 0, nil))
			}(i)
		}
		close(start)
		wg.Wait()
		ok := 0
		for i, err := range errs {
			require.NoError(t, err, "worker %d", i)
			if inserted[i] {
				ok++
			}
		}
		require.Equal(t, 1, ok, "subscription_cycles_slot_key 是发放幂等闸门")
	})

	t.Run("一单两周期 ⇒ subscription_cycles_order_id 23505 → ErrConflict", func(t *testing.T) {
		outTradeNo := "P20261201070000ABCDEFGHIJ"
		order, err := repos.CreateSubscriptionOrder(ctx, &domain.Order{
			OutTradeNo: outTradeNo, UserID: u.ID, Provider: domain.ProviderName("balance"),
			AccountKey: "", Status: domain.OrderStatusPaid, CreditMilli: 100,
			PayMinor: 0, Currency: "USD", RateMicro: 1_000_000, PayType: "balance",
			CreatedAt: started, ExpiresAt: started, Kind: domain.OrderKindSubscription,
			SubscriptionID: &sub.ID, CycleIndex: pgIntp(2), Segment: pgIntp(0),
		})
		require.NoError(t, err)
		_, _, err = repos.InsertCycle(ctx, mkCycle(2, 0, &order.ID))
		require.NoError(t, err)
		_, _, err = repos.InsertCycle(ctx, mkCycle(2, 1, &order.ID))
		require.ErrorIs(t, err, repository.ErrConflict,
			"一个订单只产生一行周期（部分唯一 WHERE order_id IS NOT NULL）")
	})

	t.Run("GetCycleForUpdate / GetOpenCycleForUpdate 的谓词", func(t *testing.T) {
		require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
			c, err := tx.GetCycleForUpdate(ctx, sub.ID, 0, 0)
			require.NoError(t, err)
			require.NotNil(t, c)
			open, err := tx.GetOpenCycleForUpdate(ctx, sub.ID)
			require.NoError(t, err)
			require.NotNil(t, open, "三行都未收口，最新的应是 (2,0)")
			require.Equal(t, 2, open.CycleIndex)
			require.Equal(t, 0, open.Segment,
				"(2,1) 那次 INSERT 被 subscription_cycles_order_id 拒了 ⇒ 最新未收口行仍是 (2,0)")

			missing, err := tx.GetCycleForUpdate(ctx, sub.ID, 99, 0)
			require.NoError(t, err)
			require.Nil(t, missing, "没有该槽 ⇒ (nil, nil)，不是 ErrNotFound")
			return nil
		}))
	})
}

// TestCloseCycleSettlement_PG S4：收口幂等 + unused 快照与授信行一致（同一次
// `FOR UPDATE` 读）+ revoke 零化不倒扣。
func TestCloseCycleSettlement_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	u := pgSubUser(t, repos, "pg-close-cycle@example.com", 0)
	plan := pgSubPlan(t, repos, "pg-plan-close", 100, 1_000, 1)
	started := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	sub := pgSubInsert(t, repos, pgSubFor(t, u, plan, started))

	expires := started.AddDate(0, 1, 0)
	tempID, err := repos.CreateTempBalanceReturningID(ctx, u.ID, 1_000, &expires, pgStrp("sub:grant:0"))
	require.NoError(t, err)
	cycleID, inserted, err := repos.InsertCycle(ctx, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		PeriodStart: started, PeriodEnd: expires,
		GrantedAmount: 1_000, ProrationBP: 10000, GrantTempBalanceID: &tempID,
	})
	require.NoError(t, err)
	require.True(t, inserted)
	// 发放的第二句是回填授信行（`issue` 的伪码：INSERT cycle → INSERT temp → 回填），
	// `InsertCycle` 本身不带 grant_temp_balance_id。
	require.NoError(t, repos.SetCycleGrant(ctx, cycleID, tempID))

	// 模拟 FEFO 消费掉一部分：授信行剩 400。
	require.NoError(t, repos.SetTempBalanceAmount(ctx, tempID, 400))

	t.Run("收口写入 unused 快照（= 授信行当前剩余）", func(t *testing.T) {
		var settlement domain.SubscriptionCycleSettlement
		require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
			c, err := tx.GetOpenCycleForUpdate(ctx, sub.ID)
			require.NoError(t, err)
			require.NotNil(t, c)
			require.NotNil(t, c.GrantTempBalanceID)
			amount, err := tx.LockTempBalanceAmount(ctx, *c.GrantTempBalanceID)
			if err != nil {
				return err
			}
			require.Equal(t, int64(400), amount)
			settlement, err = tx.SetCycleSettled(ctx, cycleID, domain.SubscriptionCloseReasonExpire, amount)
			return err
		}))
		require.True(t, settlement.Applied)
		require.Equal(t, int64(400), settlement.Unused)
		require.Equal(t, int64(1_000), settlement.Granted)
		require.Equal(t, domain.SubscriptionCloseReasonExpire, settlement.Reason)
	})

	t.Run("重放返回既存值且不再改写快照", func(t *testing.T) {
		require.NoError(t, repos.SetTempBalanceAmount(ctx, tempID, 999))
		settlement, err := repos.SetCycleSettled(ctx, cycleID, domain.SubscriptionCloseReasonRevoke, 0)
		require.NoError(t, err)
		require.False(t, settlement.Applied, "已收口 ⇒ applied=false")
		require.Equal(t, int64(400), settlement.Unused, "既存快照不得被第二次调用改写")
		require.Equal(t, domain.SubscriptionCloseReasonExpire, settlement.Reason)

		cycles, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Len(t, cycles, 1)
		require.NotNil(t, cycles[0].SettledAt)
		require.Equal(t, int64(400), cycles[0].UnusedAmount)
	})

	t.Run("GetOpenCycleForUpdate 在全部收口后返回 nil", func(t *testing.T) {
		require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
			open, err := tx.GetOpenCycleForUpdate(ctx, sub.ID)
			require.NoError(t, err)
			require.Nil(t, open)
			return nil
		}))
	})
}

// TestTempBalanceAndDebit_PG 授信行原语 + 条件扣款（升级实收的唯一入口）。
func TestTempBalanceAndDebit_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	u := pgSubUser(t, repos, "pg-debit@example.com", 500)
	expires := time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC)

	tempID, err := repos.CreateTempBalanceReturningID(ctx, u.ID, 300, &expires, pgStrp("sub:1:0"))
	require.NoError(t, err)
	require.NotZero(t, tempID)

	t.Run("LockTempBalanceAmount 读当前金额", func(t *testing.T) {
		require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
			amount, err := tx.LockTempBalanceAmount(ctx, tempID)
			require.NoError(t, err)
			require.Equal(t, int64(300), amount)
			return nil
		}))
	})

	t.Run("SetTempBalanceAmount 落新值（改本期）", func(t *testing.T) {
		require.NoError(t, repos.SetTempBalanceAmount(ctx, tempID, 42))
		got, err := repos.GetTempBalance(ctx, tempID)
		require.NoError(t, err)
		require.Equal(t, int64(42), got.Amount)
		require.Equal(t, "sub:1:0", *got.Note)
		require.NotNil(t, got.ExpiresAt)
	})

	t.Run("ZeroTempBalance 零化 + 置 expires_at=now()（两列一起写）", func(t *testing.T) {
		before := time.Now().UTC()
		require.NoError(t, repos.ZeroTempBalance(ctx, tempID))
		got, err := repos.GetTempBalance(ctx, tempID)
		require.NoError(t, err)
		require.Zero(t, got.Amount)
		// 升级要求旧授信"立即失效"（`amount=0` **且** `expires_at=now`）：只零化会让
		// 这一行以"零额未过期"的形态留在 2027-01-01 那个到期时刻之前。
		require.NotNil(t, got.ExpiresAt)
		require.WithinDuration(t, before, *got.ExpiresAt, time.Second,
			"作废必须把 expires_at 拨到现在（种子期末是 2027-01-01，与 now 差一年以上）")

		require.NoError(t, repos.ZeroTempBalance(ctx, tempID), "已经是 0 ⇒ no-op")
		again, err := repos.GetTempBalance(ctx, tempID)
		require.NoError(t, err)
		require.Equal(t, *got.ExpiresAt, *again.ExpiresAt, "重放不再改时间戳（WHERE amount > 0 之外无行）")
	})

	t.Run("DebitUserBalanceIfEnough 命中/不命中", func(t *testing.T) {
		after, ok, err := repos.DebitUserBalanceIfEnough(ctx, u.ID, 200)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, int64(300), after, "balance_after 是扣款返回的新余额")

		after, ok, err = repos.DebitUserBalanceIfEnough(ctx, u.ID, 1_000)
		require.NoError(t, err)
		require.False(t, ok, "余额不足是 (0,false,nil) 而不是错误")
		require.Zero(t, after)

		user, err := repos.GetUser(ctx, u.ID)
		require.NoError(t, err)
		require.Equal(t, int64(300), user.Balance, "不命中的扣款不得改余额")
	})

	t.Run("负数扣款是参数错误", func(t *testing.T) {
		_, _, err := repos.DebitUserBalanceIfEnough(ctx, u.ID, -1)
		require.ErrorIs(t, err, repository.ErrInvalidInput)
	})
}

// TestCancelAbandonedPurchasePendings_PG S9 的弃单清理（spec §1.1 的单条 `NOT EXISTS`
// SQL）：有效未决单 ⇒ 不清理；过期/缺失/错绑用户的订单 ⇒ 清理。
func TestCancelAbandonedPurchasePendings_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	plan := pgSubPlan(t, repos, "pg-plan-abandon", 100, 10, 1)
	now := time.Now().UTC()

	seedPending := func(email string) *domain.Subscription {
		u := pgSubUser(t, repos, email, 0)
		s := pgSubFor(t, u, plan, now.Add(-time.Hour))
		s.Status = domain.SubscriptionStatusPending
		s.Source = domain.SubscriptionSourcePurchase
		return pgSubInsert(t, repos, s)
	}
	seedOrder := func(sub *domain.Subscription, userID int64, expiresAt time.Time) *domain.Order {
		o, err := repos.CreateSubscriptionOrder(ctx, &domain.Order{
			// 订单号按订阅行唯一（`orders_out_trade_no_key` 是唯一索引）：本用例里
			// 每条订阅行最多挂一张单，用 sub.ID 拼就够，也避免引入额外序列。
			OutTradeNo: fmt.Sprintf("P%s%06d", now.Format("20060102150405"), sub.ID),
			UserID:     userID, Provider: domain.ProviderName("subpay"), AccountKey: "subpay_main",
			Status: domain.OrderStatusPending, CreditMilli: 100, PayMinor: 100,
			Currency: "CNY", RateMicro: 7_200_000, PayType: "alipay",
			CreatedAt: now, ExpiresAt: expiresAt,
			Kind: domain.OrderKindSubscription, SubscriptionID: &sub.ID,
		})
		require.NoError(t, err)
		return o
	}

	// ① 有效未决单（expires_at 在将来）⇒ 不清理。
	live := seedPending("pg-abandon-live@example.com")
	seedOrder(live, live.UserID, now.Add(30*time.Minute))
	canceled, err := repos.CancelAbandonedPurchasePendings(ctx, live.UserID)
	require.NoError(t, err)
	require.Empty(t, canceled, "还有有效未决单 ⇒ 不占名额也不清理")
	got, err := repos.GetSubscription(ctx, live.ID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusPending, got.Status)
	require.Nil(t, got.CanceledAt)

	// ② 订单已过期（expires_at 在过去）⇒ 清理（status 与 canceled_at 成对）。
	expired := seedPending("pg-abandon-expired@example.com")
	expiredOrder := seedOrder(expired, expired.UserID, now.Add(-time.Minute))
	canceled, err = repos.CancelAbandonedPurchasePendings(ctx, expired.UserID)
	require.NoError(t, err)
	require.Equal(t, []int64{expired.ID}, canceled)
	got, err = repos.GetSubscription(ctx, expired.ID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusCanceled, got.Status,
		"只写 canceled_at 会让行继续占一人一活跃名额（5015 的 23505）")
	require.NotNil(t, got.CanceledAt)
	// 0024（spec subscription-contract §1.1）：那张过期单必须**一起关掉**——否则
	// `orders_one_pending_subscription_per_user` 会挡住用户紧接着的 checkout 新单。
	closed, err := repos.GetOrderByID(ctx, expiredOrder.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusClosed, closed.Status,
		"被取消的订阅名下那张未决单必须同语句关掉（数据修改 CTE 的第二半）")

	// ③ 没有任何订单 ⇒ 清理。
	bare := seedPending("pg-abandon-bare@example.com")
	canceled, err = repos.CancelAbandonedPurchasePendings(ctx, bare.UserID)
	require.NoError(t, err)
	require.Equal(t, []int64{bare.ID}, canceled)

	// ④ 订单挂在**别人**名下（脏数据）⇒ 不构成"有效未决单"，照样清理
	//（`o.user_id = s.user_id` 这条谓词的存在意义）。
	mismatched := seedPending("pg-abandon-mismatch@example.com")
	other := pgSubUser(t, repos, "pg-abandon-other@example.com", 0)
	mismatchedOrder := seedOrder(mismatched, other.ID, now.Add(30*time.Minute))
	canceled, err = repos.CancelAbandonedPurchasePendings(ctx, mismatched.UserID)
	require.NoError(t, err)
	require.Equal(t, []int64{mismatched.ID}, canceled,
		"错绑到他人名下的订单不得让弃单永远清不掉")
	closed, err = repos.GetOrderByID(ctx, mismatchedOrder.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusClosed, closed.Status,
		"被取消的订阅名下那张错绑订单也一起关掉（它挂在同一 subscription_id 上）")

	// ⑤ 只动 `source='purchase'` 的 pending 行：管理员排期行（admin）不在此列。
	scheduledUser := pgSubUser(t, repos, "pg-abandon-scheduled@example.com", 0)
	scheduled := pgSubFor(t, scheduledUser, plan, now.Add(24*time.Hour))
	scheduled.Status = domain.SubscriptionStatusPending
	scheduled.Source = domain.SubscriptionSourceAdmin
	scheduled = pgSubInsert(t, repos, scheduled)
	canceled, err = repos.CancelAbandonedPurchasePendings(ctx, scheduledUser.ID)
	require.NoError(t, err)
	require.Empty(t, canceled, "排期未开始的 admin 行由 E 的 sweep 开通，不是弃单")

	// ⑥ 挂在**终态**订阅上的未决单（0024 复核轮 F1）：订阅早已 canceled，名下那张单
	// 永远发不出授信，却占着 `orders_one_pending_subscription_per_user` 的名额 ⇒ 必须
	// 同语句关掉，否则该用户下一次 checkout 永久 409。
	terminalUser := pgSubUser(t, repos, "pg-abandon-terminal@example.com", 0)
	terminalSub := pgSubFor(t, terminalUser, plan, now.AddDate(0, 0, -60))
	terminalSub.Status = domain.SubscriptionStatusCanceled
	canceledAt := now.AddDate(0, 0, -30)
	terminalSub.CanceledAt = &canceledAt
	terminalSub.Source = domain.SubscriptionSourcePurchase
	terminalSub = pgSubInsert(t, repos, terminalSub)
	terminalOrder := seedOrder(terminalSub, terminalUser.ID, now.Add(30*time.Minute))
	canceled, err = repos.CancelAbandonedPurchasePendings(ctx, terminalUser.ID)
	require.NoError(t, err)
	require.Empty(t, canceled, "终态订阅不是弃单：只关它名下的未决单，不动订阅行")
	closed, err = repos.GetOrderByID(ctx, terminalOrder.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusClosed, closed.Status,
		"F1：挂在 canceled 订阅上的未决单必须关掉（否则 user 级部分唯一把它变成永久 409）")

	// ⑦ active/grace 订阅名下的未决单**不动**：那是用户正在付的钱。这是 ⑥ 的反向
	// 判据——没有它，把谓词写成「关掉该用户全部 pending 单」也会全绿。
	activeUser := pgSubUser(t, repos, "pg-abandon-active@example.com", 0)
	activeSub := pgSubFor(t, activeUser, plan, now.Add(-time.Hour))
	activeSub.Source = domain.SubscriptionSourcePurchase
	activeSub = pgSubInsert(t, repos, activeSub)
	activeOrder := seedOrder(activeSub, activeUser.ID, now.Add(30*time.Minute))
	canceled, err = repos.CancelAbandonedPurchasePendings(ctx, activeUser.ID)
	require.NoError(t, err)
	require.Empty(t, canceled)
	kept, err := repos.GetOrderByID(ctx, activeOrder.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPending, kept.Status,
		"active 订阅名下的未决单是用户正在付的钱，清理不得碰它")

	// ⑧ 孤儿（`subscription_id IS NULL`）同样占名额（仓库写面造不出这种行，
	// `CreateSubscriptionOrder` 要求非空 ⇒ 用原生 SQL 把已存在的单改成孤儿）。
	orphanUser := pgSubUser(t, repos, "pg-abandon-orphan@example.com", 0)
	orphanSub := pgSubFor(t, orphanUser, plan, now.Add(-time.Hour))
	orphanSub.Source = domain.SubscriptionSourcePurchase
	orphanSub = pgSubInsert(t, repos, orphanSub)
	orphanOrder := seedOrder(orphanSub, orphanUser.ID, now.Add(30*time.Minute))
	conn := pgSharedConn(t)
	_, err = conn.Exec(ctx, `UPDATE public.orders SET subscription_id = NULL WHERE id = $1`, orphanOrder.ID)
	require.NoError(t, err)
	canceled, err = repos.CancelAbandonedPurchasePendings(ctx, orphanUser.ID)
	require.NoError(t, err)
	require.Empty(t, canceled, "孤儿单不挂在任何订阅上，不该牵连订阅行")
	closed, err = repos.GetOrderByID(ctx, orphanOrder.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusClosed, closed.Status,
		"F1：孤儿（subscription_id IS NULL）未决单也必须关掉")
}

// TestPGSubscriptionContractOrderCleanup 是 0024 契约步两条**仓储原语**的收口证据
// （spec subscription-contract §1.1）：它们保证两条部分唯一索引在运行期可满足。
//
//	① `CancelAbandonedPurchasePendings` —— 判定 + 取消订阅行 + **关掉那张过期单**
//	   （数据修改 CTE 的第二半）；
//	② `ClosePendingSubscriptionOrders(…, -1, -1)` —— **全槽**关单（终止路径用），
//	   已付单与别的订阅一律不动。
//
// 用 `TestPGSubscription…` 命名是为了与 spec §9 的门禁命令
// `go test ./internal/repository -run 'TestPGSubscription'` 对齐。
func TestPGSubscriptionContractOrderCleanup(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	plan := pgSubPlan(t, repos, "pg-contract-cleanup", 1_000, 500, 1)

	t.Run("弃单清理同时关掉那张过期单", func(t *testing.T) {
		u := pgSubUser(t, repos, "pg-contract-dump@example.com", 0)
		sub := pgSubFor(t, u, plan, now.Add(-time.Hour))
		sub.Status = domain.SubscriptionStatusPending
		sub.Source = domain.SubscriptionSourcePurchase
		sub = pgSubInsert(t, repos, sub)
		stale := pgSweepOrder(t, repos, sub, "contract-stale", 0, 0,
			domain.OrderStatusPending, 1_000, now.Add(-time.Minute))

		canceled, err := repos.CancelAbandonedPurchasePendings(ctx, u.ID)
		require.NoError(t, err)
		require.Equal(t, []int64{sub.ID}, canceled)

		row, err := repos.GetOrderByID(ctx, stale.ID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderStatusClosed, row.Status,
			"过期单必须同语句关掉：否则该用户再也下不了单（user 级部分唯一）")

		// 幂等：第二次调用命中 0 行（订阅已 canceled、单已 closed）。
		canceled, err = repos.CancelAbandonedPurchasePendings(ctx, u.ID)
		require.NoError(t, err)
		require.Empty(t, canceled)
	})

	t.Run("全槽关单只关该订阅的未决单", func(t *testing.T) {
		owner := pgSubUser(t, repos, "pg-contract-close@example.com", 0)
		other := pgSubUser(t, repos, "pg-contract-close-other@example.com", 0)
		sub := pgSweepSub(t, repos, owner, plan, domain.SubscriptionStatusActive,
			domain.SubscriptionSourcePurchase, true, 3,
			now.Add(-time.Hour), now.Add(-time.Hour), now.Add(time.Hour))
		// 第三个用户：user 级唯一只允许「每人一张 pending」，所以「别的订阅的未决单」必须
		// 挂在第三个用户名下（owner 与 other 各自已有一张）。
		third := pgSubUser(t, repos, "pg-contract-close-third@example.com", 0)
		sibling := pgSweepSub(t, repos, third, plan, domain.SubscriptionStatusActive,
			domain.SubscriptionSourcePurchase, true, 3,
			now.Add(-time.Hour), now.Add(-time.Hour), now.Add(time.Hour))

		// 已付单先建（user 级唯一只允许一张 pending）。
		paid := pgSweepOrder(t, repos, sub, "contract-paid", 0, 0,
			domain.OrderStatusPaid, 1_000, now.Add(time.Hour))
		slot1 := pgSweepOrder(t, repos, sub, "contract-slot1", 1, 0,
			domain.OrderStatusPending, 1_000, now.Add(time.Hour))
		// 跨用户的同订阅未决单（槽位不同 ⇒ 不撞槽级唯一；用户不同 ⇒ 不撞 user 级唯一）。
		// `pgSweepOrder` 恒用订阅 owner ⇒ 这一张必须直接用仓储创建（user_id = other）。
		slot, segment := 2, 0
		slot2, err := repos.CreateSubscriptionOrder(ctx, &domain.Order{
			OutTradeNo: fmt.Sprintf("SWcontract-slot2%d", sub.ID), UserID: other.ID,
			Provider: domain.ProviderName("balance"), AccountKey: "",
			Status: domain.OrderStatusPending, CreditMilli: 1_000,
			PayMinor: 1_000 / domain.MoneyUnitsPerCent,
			Currency: "USD", RateMicro: 1_000_000, PayType: "balance",
			CreatedAt: now, ExpiresAt: now.Add(time.Hour),
			Kind: domain.OrderKindSubscription, SubscriptionID: &sub.ID,
			CycleIndex: &slot, Segment: &segment,
		})
		require.NoError(t, err)
		// 别的订阅的未决单必须毫发无损。
		neighbour := pgSweepOrder(t, repos, sibling, "contract-neighbour", 0, 0,
			domain.OrderStatusPending, 1_000, now.Add(time.Hour))

		require.NoError(t, repos.ClosePendingSubscriptionOrders(ctx, sub.ID, -1, -1))
		for _, id := range []int64{slot1.ID, slot2.ID} {
			row, err := repos.GetOrderByID(ctx, id)
			require.NoError(t, err)
			require.Equal(t, domain.OrderStatusClosed, row.Status,
				"全槽关单必须覆盖该订阅的每个未决单（id=%d）", id)
		}
		for _, id := range []int64{paid.ID, neighbour.ID} {
			row, err := repos.GetOrderByID(ctx, id)
			require.NoError(t, err)
			require.NotEqual(t, domain.OrderStatusClosed, row.Status,
				"已付单/别的订阅的未决单不得被关闭（id=%d）", id)
		}
	})
}

// TestSubscriptionOrderRawColumns_PG orders 四列只能 raw SQL 读（D2b/F 的交接约束）。
func TestSubscriptionOrderRawColumns_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	u := pgSubUser(t, repos, "pg-sub-order@example.com", 0)
	plan := pgSubPlan(t, repos, "pg-plan-order", 100, 10, 1)
	started := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	sub := pgSubInsert(t, repos, pgSubFor(t, u, plan, started))

	order, err := repos.CreateSubscriptionOrder(ctx, &domain.Order{
		OutTradeNo: "P20261201070000KLMNOPQRST", UserID: u.ID,
		Provider: domain.ProviderName("balance"), AccountKey: "",
		Status: domain.OrderStatusPending, CreditMilli: 100, PayMinor: 0,
		Currency: "USD", RateMicro: 1_000_000, PayType: "balance",
		CreatedAt: started, ExpiresAt: started.Add(30 * time.Minute),
		Kind: domain.OrderKindSubscription, SubscriptionID: &sub.ID,
		CycleIndex: pgIntp(0), Segment: pgIntp(0),
	})
	require.NoError(t, err)
	require.NotZero(t, order.ID)
	require.Equal(t, domain.OrderKindSubscription, order.Kind)
	require.NotNil(t, order.SubscriptionID)
	require.Equal(t, sub.ID, *order.SubscriptionID)
	require.Equal(t, 0, *order.CycleIndex)

	t.Run("SubscriptionOrderMeta 读到四列", func(t *testing.T) {
		meta, err := repos.SubscriptionOrderMeta(ctx, order.ID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderKindSubscription, meta.Kind)
		require.NotNil(t, meta.SubscriptionID)
		require.Equal(t, sub.ID, *meta.SubscriptionID)
		require.NotNil(t, meta.Segment)
		require.Equal(t, 0, *meta.Segment)
	})

	t.Run("ent 的 GetOrderByID 读不到 kind（raw 列陷阱）", func(t *testing.T) {
		entOrder, err := repos.GetOrderByID(ctx, order.ID)
		require.NoError(t, err)
		require.Empty(t, entOrder.Kind,
			"toDomainOrder 基于 ent ⇒ 四个订阅列恒为零值；任何按 kind 分支的路径必须走 raw 投影")
		require.Nil(t, entOrder.SubscriptionID)
	})

	t.Run("GetPendingOrderBySubscription 谓词", func(t *testing.T) {
		pend, err := repos.GetPendingOrderBySubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.NotNil(t, pend)
		require.Equal(t, order.ID, pend.ID)
		require.Equal(t, domain.OrderKindSubscription, pend.Kind)

		other, err := repos.GetPendingOrderBySubscription(ctx, sub.ID+1)
		require.NoError(t, err)
		require.Nil(t, other)
	})

	t.Run("MarkOrderPaidNoCode 置 paid 且 redemption_code_id 为 NULL（两张单不撞唯一）", func(t *testing.T) {
		// 0024：一个用户同时只能有**一张** pending 订阅单（`orders_one_pending_subscription_per_user`）
		// ⇒ 先把第一张置 paid，再建第二张（这正是本子用例要证明的两张单都能置 paid）。
		require.NoError(t, repos.MarkOrderPaidNoCode(ctx, order.ID, "trade-a", nil))
		second, err := repos.CreateSubscriptionOrder(ctx, &domain.Order{
			OutTradeNo: "P20261201070001KLMNOPQRST", UserID: u.ID,
			Provider: domain.ProviderName("balance"), AccountKey: "",
			Status: domain.OrderStatusPending, CreditMilli: 100, Currency: "USD",
			RateMicro: 1_000_000, PayType: "balance", CreatedAt: started,
			ExpiresAt: started.Add(30 * time.Minute), Kind: domain.OrderKindSubscription,
			SubscriptionID: &sub.ID, CycleIndex: pgIntp(1), Segment: pgIntp(0),
		})
		require.NoError(t, err)
		require.NoError(t, repos.MarkOrderPaidNoCode(ctx, second.ID, "trade-b", nil),
			"订阅单传 0 给 MarkOrderPaid 会撞 orders_redemption_code_id_key；本方法置 NULL")

		first, err := repos.GetOrderByID(ctx, order.ID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderStatusPaid, first.Status)
		require.Nil(t, first.RedemptionCodeID)
		require.NotNil(t, first.PaidAt)
		require.NotNil(t, first.TradeNo)

		err = repos.MarkOrderPaidNoCode(ctx, order.ID, "trade-again", nil)
		require.ErrorIs(t, err, repository.ErrConflict, "WHERE status='pending' 命中 0 行")
	})

	t.Run("BackfillOrderSubscription 只补 NULL", func(t *testing.T) {
		other, err := repos.CreateSubscriptionOrder(ctx, &domain.Order{
			OutTradeNo: "P20261201070002KLMNOPQRST", UserID: u.ID,
			Provider: domain.ProviderName("balance"), AccountKey: "",
			Status: domain.OrderStatusPending, CreditMilli: 100, Currency: "USD",
			RateMicro: 1_000_000, PayType: "balance", CreatedAt: started,
			ExpiresAt: started.Add(30 * time.Minute), Kind: domain.OrderKindSubscription,
			SubscriptionID: &sub.ID, CycleIndex: pgIntp(2), Segment: pgIntp(0),
		})
		require.NoError(t, err)
		require.NoError(t, repos.BackfillOrderSubscription(ctx, other.ID, sub.ID))
		meta, err := repos.SubscriptionOrderMeta(ctx, other.ID)
		require.NoError(t, err)
		require.Equal(t, sub.ID, *meta.SubscriptionID, "已绑定的行不被改写")
	})

	t.Run("CreateSubscriptionOrder 拒绝非订阅单/缺 subscription_id", func(t *testing.T) {
		_, err := repos.CreateSubscriptionOrder(ctx, &domain.Order{
			OutTradeNo: "P20261201070003KLMNOPQRST", Kind: domain.OrderKindTopup,
		})
		require.ErrorIs(t, err, repository.ErrInvalidInput)
		_, err = repos.CreateSubscriptionOrder(ctx, &domain.Order{
			OutTradeNo: "P20261201070004KLMNOPQRST", Kind: domain.OrderKindSubscription,
		})
		require.ErrorIs(t, err, repository.ErrInvalidInput)
	})
}

// TestSubscriptionEventsJSONB_PG 事件的 jsonb detail（NULL 与对象都要能落）。
func TestSubscriptionEventsJSONB_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	u := pgSubUser(t, repos, "pg-sub-events@example.com", 0)
	plan := pgSubPlan(t, repos, "pg-plan-events", 100, 10, 1)
	started := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	sub := pgSubInsert(t, repos, pgSubFor(t, u, plan, started))

	require.NoError(t, repos.InsertEvent(ctx, &domain.SubscriptionEvent{
		SubscriptionID: sub.ID, Action: domain.SubscriptionEventAdminGrantNoOrder,
		ActorKind: domain.SubscriptionActorAdmin, ActorID: 7,
	}))
	require.NoError(t, repos.InsertEvent(ctx, &domain.SubscriptionEvent{
		SubscriptionID: sub.ID, Action: domain.SubscriptionEventCycleOverride,
		ActorKind: domain.SubscriptionActorAdmin, ActorID: 7,
		Detail: []byte(`{"old_granted":10,"new_granted":20}`),
	}))
	cycleIdx := 0
	require.NoError(t, repos.InsertEvent(ctx, &domain.SubscriptionEvent{
		SubscriptionID: sub.ID, CycleIndex: &cycleIdx,
		Action: domain.SubscriptionEventCycleSkipped, ActorKind: domain.SubscriptionActorWorker,
	}))

	events, err := repos.ListEvents(ctx, sub.ID, 0)
	require.NoError(t, err)
	require.Len(t, events, 3)
	require.Equal(t, domain.SubscriptionEventCycleSkipped, events[0].Action, "新事件在前")
	require.NotNil(t, events[0].CycleIndex)
	require.Nil(t, events[0].Detail)

	var withDetail *domain.SubscriptionEvent
	for _, e := range events {
		if e.Action == domain.SubscriptionEventCycleOverride {
			withDetail = e
		}
	}
	require.NotNil(t, withDetail)
	require.JSONEq(t, `{"old_granted":10,"new_granted":20}`, string(withDetail.Detail))

	t.Run("action 形状 CHECK：超过 24 字符被 DB 拒", func(t *testing.T) {
		err := repos.InsertEvent(ctx, &domain.SubscriptionEvent{
			SubscriptionID: sub.ID, Action: "late_payment_requires_manual",
			ActorKind: domain.SubscriptionActorWorker,
		})
		require.Error(t, err, "subscription_events_action_shape 是形状闸门（25 字符超限）")
	})

	t.Run("未知 actor_kind 被 DB 值域 CHECK 拒", func(t *testing.T) {
		err := repos.InsertEvent(ctx, &domain.SubscriptionEvent{
			SubscriptionID: sub.ID, Action: domain.SubscriptionEventCycleSkipped,
			ActorKind: domain.SubscriptionActorKind("robot"),
		})
		require.Error(t, err)
	})

	t.Run("空 actor_kind 是输入错误（不静默降级成 worker）", func(t *testing.T) {
		err := repos.InsertEvent(ctx, &domain.SubscriptionEvent{
			SubscriptionID: sub.ID, Action: domain.SubscriptionEventCycleSkipped,
		})
		require.ErrorIs(t, err, repository.ErrInvalidInput,
			"审计行的操作者必须显式给；静默写 worker 会让 user 自助动作与后台 sweep 混账")
	})
}

// pgStrp / pgIntp 是本文件的指针夹具（`strp`/`intp` 在本包已有同名 helper）。
func pgStrp(v string) *string { return &v }
func pgIntp(v int) *int       { return &v }

// ---------- sweep 候选集与指标（spec subscription-sweep §4.1 / E2-9 的仓储面） ----------
//
// 四个动作各一个**独立用例**（每个用例一个私有克隆库）：候选查询是全局谓词，把四组
// 夹具塞进同一个库会让 `ORDER BY … LIMIT` 的断言依赖别的动作的行——那正是「测试凑巧
// 通过」的形态。

// pgSweepExec 在**同一克隆库**的第二条连接上跑一条语句（改 `created_at`/`expires_at`
// 这类 service 不给写的列，夹具需要）。
func pgSweepExec(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := pgSharedPool(t).Exec(context.Background(), query, args...)
	require.NoError(t, err)
}

// pgSweepSub 种一条订阅行（时间真值由调用方给定，避免用真实时钟造「期末已过」）。
func pgSweepSub(t *testing.T, repos *repository.Repository, user *domain.User,
	plan *domain.SubscriptionPlan, status domain.SubscriptionStatus, source domain.SubscriptionSource,
	autoRenew bool, graceDays int, startedAt, periodStart, periodEnd time.Time) *domain.Subscription {
	t.Helper()
	created, err := repos.CreateSubscription(context.Background(), &domain.Subscription{
		UserID: user.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance, GraceDays: graceDays,
		Status: status, Source: source,
		StartedAt: startedAt, PeriodStart: periodStart, PeriodEnd: periodEnd,
		AnchorDay: startedAt.Day(), AutoRenew: autoRenew,
	})
	require.NoError(t, err)
	return created
}

// pgSweepCycle 种一条周期行（`cycle_index` 由调用方给）。
func pgSweepCycle(t *testing.T, repos *repository.Repository, sub *domain.Subscription,
	index int, periodStart, periodEnd time.Time, grant int64) *domain.SubscriptionCycle {
	t.Helper()
	_, inserted, err := repos.InsertCycle(context.Background(), &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: index, Segment: 0,
		PlanID: sub.PlanID, PeriodKind: sub.PeriodKind, PeriodCount: sub.PeriodCount,
		Price: sub.Price, Allowance: sub.Allowance, GraceDays: sub.GraceDays,
		PeriodStart: periodStart, PeriodEnd: periodEnd,
		GrantedAmount: grant, ProrationBP: 10000,
	})
	require.NoError(t, err)
	require.True(t, inserted)
	out, err := repos.GetCycle(context.Background(), sub.ID, index, 0)
	require.NoError(t, err)
	require.NotNil(t, out)
	return out
}

// pgSweepOrder 种一张订阅单（槽号/段号/状态/金额由调用方给）。
func pgSweepOrder(t *testing.T, repos *repository.Repository, sub *domain.Subscription,
	tag string, cycle, segment int, status domain.OrderStatus, credit int64, expiresAt time.Time) *domain.Order {
	t.Helper()
	slot, seg := cycle, segment
	o, err := repos.CreateSubscriptionOrder(context.Background(), &domain.Order{
		OutTradeNo: fmt.Sprintf("SW%s%d", tag, sub.ID),
		UserID:     sub.UserID, Provider: domain.ProviderName("balance"), AccountKey: "",
		Status: status, CreditMilli: credit, PayMinor: credit / domain.MoneyUnitsPerCent,
		Currency: "USD", RateMicro: 1_000_000, PayType: "balance",
		CreatedAt: time.Now().UTC(), ExpiresAt: expiresAt,
		Kind: domain.OrderKindSubscription, SubscriptionID: &sub.ID,
		CycleIndex: &slot, Segment: &seg,
	})
	require.NoError(t, err)
	return o
}

// TestSweepActivationCandidates_PG 动作 A 的谓词（排期到点 ∪ 已付首单，同用户）。
func TestSweepActivationCandidates_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	plan := pgSubPlan(t, repos, "pg-sweep-act", 1_000, 500, 1)
	pastStart := now.AddDate(0, 0, -40)

	adminDue := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-act-a1@example.com", 0), plan,
		domain.SubscriptionStatusPending, domain.SubscriptionSourceAdmin, false, 0,
		now.Add(-time.Hour), now.Add(-time.Hour), now.AddDate(0, 0, 30))
	// 锚点在将来 ⇒ 还没到点。
	pgSweepSub(t, repos, pgSubUser(t, repos, "sw-act-a2@example.com", 0), plan,
		domain.SubscriptionStatusPending, domain.SubscriptionSourceAdmin, false, 0,
		now.Add(time.Hour), now.Add(time.Hour), now.AddDate(0, 0, 30))
	// 已有周期行 ⇒ 已发放。
	withCycle := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-act-a3@example.com", 0), plan,
		domain.SubscriptionStatusActive, domain.SubscriptionSourceAdmin, false, 0,
		pastStart, pastStart, now.Add(-time.Hour))
	pgSweepCycle(t, repos, withCycle, 0, pastStart, now.Add(-time.Hour), 500)
	// 采购但没有已付单。
	pgSweepSub(t, repos, pgSubUser(t, repos, "sw-act-a4@example.com", 0), plan,
		domain.SubscriptionStatusPending, domain.SubscriptionSourcePurchase, false, 0,
		now.Add(-time.Hour), now.Add(-time.Hour), now.AddDate(0, 0, 30))
	// 采购 + 同用户已付单 ⇒ 命中（已付首单未发放）。
	paidSame := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-act-a5@example.com", 0), plan,
		domain.SubscriptionStatusPending, domain.SubscriptionSourcePurchase, false, 0,
		now.Add(-time.Hour), now.Add(-time.Hour), now.AddDate(0, 0, 30))
	pgSweepOrder(t, repos, paidSame, "act", 0, 0, domain.OrderStatusPaid, 1_000, now.Add(time.Hour))
	// 采购 + **他人**名下已付单 ⇒ 不命中（D2a 跨用户越权守卫）。
	paidOther := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-act-a6@example.com", 0), plan,
		domain.SubscriptionStatusPending, domain.SubscriptionSourcePurchase, false, 0,
		now.Add(-time.Hour), now.Add(-time.Hour), now.AddDate(0, 0, 30))
	otherUser := pgSubUser(t, repos, "sw-act-a6-other@example.com", 0)
	mismatched := pgSweepOrder(t, repos, paidOther, "act-other", 0, 0,
		domain.OrderStatusPaid, 1_000, now.Add(time.Hour))
	pgSweepExec(t, `UPDATE orders SET user_id = $1 WHERE id = $2`, otherUser.ID, mismatched.ID)
	// 终态不复活。
	pgSweepSub(t, repos, pgSubUser(t, repos, "sw-act-a7@example.com", 0), plan,
		domain.SubscriptionStatusExpired, domain.SubscriptionSourceAdmin, false, 0,
		now.Add(-time.Hour), now.Add(-time.Hour), now.AddDate(0, 0, 30))

	ids, err := repos.ListSweepActivationIDs(ctx, now, 100)
	require.NoError(t, err)
	require.Equal(t, []int64{adminDue.ID, paidSame.ID}, ids,
		"A = 排期到点（admin）∪ 已付首单（同用户）；终态/未来/已发放/无已付单/跨用户都不命中")

	// 批量夹取（防御）：0/负数落默认 200、超大值钳到硬上限，都不报错。
	_, err = repos.ListSweepActivationIDs(ctx, now, 0)
	require.NoError(t, err)
	_, err = repos.ListSweepActivationIDs(ctx, now, -5)
	require.NoError(t, err)
	_, err = repos.ListSweepActivationIDs(ctx, now, 100000)
	require.NoError(t, err)
}

// TestSweepRenewalCandidates_PG 动作 B 的谓词与排序（active 优先，grace 不饿死）。
func TestSweepRenewalCandidates_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	plan := pgSubPlan(t, repos, "pg-sweep-ren", 1_000, 500, 1)
	pastStart := now.AddDate(0, 0, -40)

	activeDue := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-ren-b1@example.com", 0), plan,
		domain.SubscriptionStatusActive, domain.SubscriptionSourcePurchase, true, 3,
		pastStart, pastStart, now.Add(-time.Hour))
	pgSweepCycle(t, repos, activeDue, 0, pastStart, now.Add(-time.Hour), 500)
	graceDue := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-ren-b2@example.com", 0), plan,
		domain.SubscriptionStatusGrace, domain.SubscriptionSourcePurchase, true, 3,
		pastStart, pastStart, now.AddDate(0, 0, -1))
	pgSweepCycle(t, repos, graceDue, 0, pastStart, now.AddDate(0, 0, -1), 500)
	// 未到期末。
	notDue := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-ren-b3@example.com", 0), plan,
		domain.SubscriptionStatusActive, domain.SubscriptionSourcePurchase, true, 3,
		now, now, now.AddDate(0, 0, 10))
	pgSweepCycle(t, repos, notDue, 0, now, now.AddDate(0, 0, 10), 500)
	// 没有周期行 ⇒ 走动作 A 而不是 B。
	pgSweepSub(t, repos, pgSubUser(t, repos, "sw-ren-b4@example.com", 0), plan,
		domain.SubscriptionStatusActive, domain.SubscriptionSourcePurchase, true, 3,
		pastStart, pastStart, now.Add(-time.Hour))
	// 关掉自动续费。
	offRenew := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-ren-b5@example.com", 0), plan,
		domain.SubscriptionStatusActive, domain.SubscriptionSourcePurchase, false, 3,
		pastStart, pastStart, now.Add(-2*time.Hour))
	pgSweepCycle(t, repos, offRenew, 0, pastStart, now.Add(-2*time.Hour), 500)

	active := repository.SweepRenewalKey{PeriodEnd: activeDue.PeriodEnd, ID: activeDue.ID}
	grace := repository.SweepRenewalKey{IsGrace: true, PeriodEnd: graceDue.PeriodEnd, ID: graceDue.ID}
	keys, err := repos.ListSweepRenewals(ctx, now, 100, repository.SweepRenewalKey{})
	require.NoError(t, err)
	require.Equal(t, []repository.SweepRenewalKey{active, grace}, keys,
		"B = auto_renew 到期 + 有周期；active 排在 grace 之前（grace 饥饿防护）")
	keys, err = repos.ListSweepRenewals(ctx, now, 2, active)
	require.NoError(t, err)
	require.Equal(t, []repository.SweepRenewalKey{grace, active}, keys)

	// The cursor key must survive deleting the row. The older active row belongs after wrap.
	older := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-ren-older@example.invalid", 0), plan,
		domain.SubscriptionStatusActive, domain.SubscriptionSourcePurchase, true, 0,
		pastStart, pastStart, now.Add(-2*time.Hour))
	pgSweepCycle(t, repos, older, 0, pastStart, older.PeriodEnd, 500)
	pgSweepExec(t, `DELETE FROM subscriptions WHERE id=$1`, active.ID)
	keys, err = repos.ListSweepRenewals(ctx, now, 1, active)
	require.NoError(t, err)
	require.Equal(t, []repository.SweepRenewalKey{grace}, keys)
	keys, err = repos.ListSweepRenewals(ctx, now, 1, grace)
	require.NoError(t, err)
	require.Equal(t, []repository.SweepRenewalKey{{PeriodEnd: older.PeriodEnd, ID: older.ID}}, keys)
}

// TestSweepExpiryCandidates_PG 动作 C 的谓词与 `ORDER BY period_end, id`。
func TestSweepExpiryCandidates_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	plan := pgSubPlan(t, repos, "pg-sweep-exp", 1_000, 500, 1)
	pastStart := now.AddDate(0, 0, -60)

	// 关掉自动续费 ⇒ 期末即到期（`period_end` 更早 ⇒ 排前面）。
	autoOffOlder := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-exp-c1@example.com", 0), plan,
		domain.SubscriptionStatusActive, domain.SubscriptionSourcePurchase, false, 0,
		pastStart, pastStart, now.AddDate(0, 0, -5))
	// 宽限用尽 ⇒ 收口。
	graceOver := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-exp-c2@example.com", 0), plan,
		domain.SubscriptionStatusGrace, domain.SubscriptionSourcePurchase, true, 1,
		pastStart, pastStart, now.AddDate(0, 0, -3))
	// 宽限未用尽 ⇒ 留给动作 B。
	pgSweepSub(t, repos, pgSubUser(t, repos, "sw-exp-c3@example.com", 0), plan,
		domain.SubscriptionStatusGrace, domain.SubscriptionSourcePurchase, true, 3,
		pastStart, pastStart, now.Add(-time.Hour))
	// 采购待支付不是到期（订单驱动）。
	pgSweepSub(t, repos, pgSubUser(t, repos, "sw-exp-c4@example.com", 0), plan,
		domain.SubscriptionStatusPending, domain.SubscriptionSourcePurchase, false, 0,
		pastStart, pastStart, now.Add(-time.Hour))
	// 已终态。
	pgSweepSub(t, repos, pgSubUser(t, repos, "sw-exp-c5@example.com", 0), plan,
		domain.SubscriptionStatusExpired, domain.SubscriptionSourcePurchase, false, 0,
		pastStart, pastStart, now.AddDate(0, 0, -9))
	// 已吊销（canceled_at 非空）。
	canceled := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-exp-c6@example.com", 0), plan,
		domain.SubscriptionStatusCanceled, domain.SubscriptionSourcePurchase, false, 0,
		pastStart, pastStart, now.AddDate(0, 0, -7))
	require.NoError(t, repos.SetCanceledAt(ctx, canceled.ID, now.Add(-time.Hour)))

	// Even after grace ends, B alone decides renewal when a cycle exists.
	renew := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-exp-auto@example.invalid", 0), plan,
		domain.SubscriptionStatusGrace, domain.SubscriptionSourcePurchase, true, 1,
		pastStart, pastStart, now.AddDate(0, 0, -3))
	pgSweepCycle(t, repos, renew, 0, pastStart, renew.PeriodEnd, 500)
	ids, err := repos.ListSweepExpiryIDs(ctx, now, 100)
	require.NoError(t, err)
	require.Equal(t, []int64{autoOffOlder.ID, graceOver.ID}, ids,
		"C = 手动到期或无周期且宽限用尽；按 period_end 升序；B 的续费行/待支付/已终态/已吊销都不命中")
}

// TestSweepAbandonedCandidates_PG 动作 D 的候选用户（弃单谓词与清理语句单源）。
func TestSweepAbandonedCandidates_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	plan := pgSubPlan(t, repos, "pg-sweep-aban", 1_000, 500, 1)

	// 陈旧：唯一一张 pending 单已过期。
	staleUser := pgSubUser(t, repos, "sw-aban-d1@example.com", 0)
	stale := pgSweepSub(t, repos, staleUser, plan, domain.SubscriptionStatusPending,
		domain.SubscriptionSourcePurchase, false, 0,
		now.Add(-time.Hour), now.Add(-time.Hour), now.AddDate(0, 0, 30))
	pgSweepOrder(t, repos, stale, "aban", 0, 0, domain.OrderStatusPending, 1_000, now.Add(-time.Minute))
	// 注：`subscriptions_one_active_user`（pending 在索引内）使得同一用户不可能有两行
	// pending ⇒ 本用例无法构造「同一用户多行」。`SELECT DISTINCT` 仍是必要的健壮性：
	// 0024 之后该索引的谓词若收紧（或历史脏数据存在），一次 UPDATE 覆盖全用户比按行
	// 清理更安全（清理语句本身就按 userID 批量）。
	// 有效未决单 ⇒ 不清理。
	live := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-aban-d2@example.com", 0), plan,
		domain.SubscriptionStatusPending, domain.SubscriptionSourcePurchase, false, 0,
		now.Add(-time.Hour), now.Add(-time.Hour), now.AddDate(0, 0, 30))
	pgSweepOrder(t, repos, live, "aban-live", 0, 0, domain.OrderStatusPending, 1_000, now.Add(time.Hour))
	// admin 排期行不是弃单。
	pgSweepSub(t, repos, pgSubUser(t, repos, "sw-aban-d3@example.com", 0), plan,
		domain.SubscriptionStatusPending, domain.SubscriptionSourceAdmin, false, 0,
		now.Add(-time.Hour), now.Add(-time.Hour), now.AddDate(0, 0, 30))
	// 没有任何订单的采购 pending 行同样是弃单（清理语句的 `NOT EXISTS` 为真）。
	bareUser := pgSubUser(t, repos, "sw-aban-d4@example.com", 0)
	bare := pgSweepSub(t, repos, bareUser, plan, domain.SubscriptionStatusPending,
		domain.SubscriptionSourcePurchase, false, 0,
		now.Add(-time.Hour), now.Add(-time.Hour), now.AddDate(0, 0, 30))
	require.NotZero(t, bare.ID)

	users, err := repos.ListSweepAbandonedUserIDs(ctx, now, 100)
	require.NoError(t, err)
	require.Equal(t, []int64{staleUser.ID, bareUser.ID}, users,
		"D = 有陈旧 purchase-pending 行的用户（去重；有效未决单/admin 行都不命中）")
}

// TestSubscriptionSlotOrderReads_PG 同槽订单读面的两条语义（评审 B 的 M2 / Low 2）：
// 已付单**不按用户过滤**且按 `id` 升序（调用方挑「本用户最早一张」）；未决单**按用户
// 过滤**（别人的未决单不构成扣本次用户余额的授权）。
func TestSubscriptionSlotOrderReads_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	plan := pgSubPlan(t, repos, "pg-slot-reads", 1_000, 500, 1)
	owner := pgSubUser(t, repos, "sw-slot-owner@example.com", 0)
	other := pgSubUser(t, repos, "sw-slot-other@example.com", 0)
	sub := pgSweepSub(t, repos, owner, plan, domain.SubscriptionStatusActive,
		domain.SubscriptionSourcePurchase, true, 3,
		now.Add(-time.Hour), now.Add(-time.Hour), now.Add(time.Hour))

	// 槽 1/0：一张**他人**的已付单（更早）+ 两张本用户的已付单。
	foreign := pgSweepOrder(t, repos, sub, "slot-foreign", 1, 0,
		domain.OrderStatusPaid, 900, now.Add(time.Hour))
	pgSweepExec(t, `UPDATE orders SET user_id = $1 WHERE id = $2`, other.ID, foreign.ID)
	mine1 := pgSweepOrder(t, repos, sub, "slot-mine1", 1, 0,
		domain.OrderStatusPaid, 1_000, now.Add(time.Hour))
	mine2 := pgSweepOrder(t, repos, sub, "slot-mine2", 1, 0,
		domain.OrderStatusPaid, 1_000, now.Add(time.Hour))
	// 别的槽 / 别的段 / 未决单都不在已付单列表里。
	pgSweepOrder(t, repos, sub, "slot-other-cycle", 2, 0,
		domain.OrderStatusPaid, 1_000, now.Add(time.Hour))
	pgSweepOrder(t, repos, sub, "slot-other-seg", 1, 1,
		domain.OrderStatusPaid, 1_000, now.Add(time.Hour))
	// 未决单的 user_id 过滤判据（0024 之后同槽不可能有两张 pending：`orders_one_pending_segment`
	// 在 DB 层就拒绝）⇒ 用**不同槽**构造「他人一张 + 本用户一张」：
	//   槽 3/0 = 他人的未决单（`user_id` 被改成 other）；槽 4/0 = 本用户的未决单。
	// 这样 `GetPendingOrderForSlot` 的用户过滤仍有非空判据：本用户在槽 3/0 **没有**未决单。
	foreignPending := pgSweepOrder(t, repos, sub, "slot-foreign-pending", 3, 0,
		domain.OrderStatusPending, 1_000, now.Add(time.Hour))
	pgSweepExec(t, `UPDATE orders SET user_id = $1 WHERE id = $2`, other.ID, foreignPending.ID)
	minePending := pgSweepOrder(t, repos, sub, "slot-mine-pending", 4, 0,
		domain.OrderStatusPending, 1_000, now.Add(time.Hour))

	paids, err := repos.ListPaidOrdersForSlot(ctx, sub.ID, 1, 0)
	require.NoError(t, err)
	require.Len(t, paids, 3, "不按用户过滤：同槽同段全部已付单都返回")
	require.Equal(t, []int64{foreign.ID, mine1.ID, mine2.ID},
		[]int64{paids[0].ID, paids[1].ID, paids[2].ID},
		"ORDER BY id：最早在前（跨用户单也在列表里，由调用方挑选 + 审计）")

	pending, err := repos.GetPendingOrderForSlot(ctx, sub.ID, owner.ID, 4, 0)
	require.NoError(t, err)
	require.NotNil(t, pending)
	require.Equal(t, minePending.ID, pending.ID, "只返回本用户的未决单")

	foreignView, err := repos.GetPendingOrderForSlot(ctx, sub.ID, other.ID, 3, 0)
	require.NoError(t, err)
	require.NotNil(t, foreignView)
	require.Equal(t, foreignPending.ID, foreignView.ID)

	notMine, err := repos.GetPendingOrderForSlot(ctx, sub.ID, owner.ID, 3, 0)
	require.NoError(t, err)
	require.Nil(t, notMine, "别人挂在同一订阅同一槽上的未决单**不得**返回给本用户")
	notOther, err := repos.GetPendingOrderForSlot(ctx, sub.ID, other.ID, 4, 0)
	require.NoError(t, err)
	require.Nil(t, notOther, "本用户的未决单也不得返回给别的用户")

	none, err := repos.GetPendingOrderForSlot(ctx, sub.ID, other.ID, 1, 0)
	require.NoError(t, err)
	require.Nil(t, none, "该槽没有这个用户的未决单 ⇒ (nil, nil)")

	empty, err := repos.ListPaidOrdersForSlot(ctx, sub.ID, 4, 0)
	require.NoError(t, err)
	require.Empty(t, empty, "没有已付单 ⇒ 空切片，不是错误")

	// 终止收口的关单口（整支评审 L9-2 + 0024）：按槽模式只关该槽、
	// **不按用户过滤**；已付单/别的槽一律不动；重放命中 0 行不是错误。
	require.NoError(t, repos.ClosePendingSubscriptionOrders(ctx, sub.ID, 3, 0))
	closedRow, err := repos.GetOrderByID(ctx, foreignPending.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusClosed, closedRow.Status,
		"同槽未决单必须被关闭（不按用户过滤：它是别人的单）")
	require.NoError(t, repos.ClosePendingSubscriptionOrders(ctx, sub.ID, 3, 0),
		"重放安全：已是 closed 的行不命中，不是错误")
	untouched, err := repos.GetOrderByID(ctx, mine1.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, untouched.Status, "已付单不得被关闭（钱已收）")
	stillPending, err := repos.GetOrderByID(ctx, minePending.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPending, stillPending.Status,
		"按槽收口不得碰到别的槽（槽 4/0 的未决单应保持不变）")

	// 0024 的**全槽**哨兵（`-1, -1`，终止路径一律用它）：该订阅**所有**槽的未决单一起关，
	// 已付单仍然不动。0024 之前终止只关一个槽 ⇒ 用户列表里会留下别的槽的永久「待支付」。
	require.NoError(t, repos.ClosePendingSubscriptionOrders(ctx, sub.ID, -1, -1))
	allClosed, err := repos.GetOrderByID(ctx, minePending.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusClosed, allClosed.Status,
		"全槽模式必须关掉每个槽的未决单")
	untouched, err = repos.GetOrderByID(ctx, mine1.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, untouched.Status, "全槽模式也不得关已付单")

	// 全槽模式在**多个槽/段**上同时生效（一个用户同时只能有一张 pending ⇒ 用两个用户
	// 各挂一张不同槽的单，这也是真实脏数据的形态）。
	// 只有段位不同（同一槽）也是合法的：`orders_one_pending_segment` 的键含 segment。
	sameSlotOtherSeg := pgSweepOrder(t, repos, sub, "slot-4-seg1-pending", 4, 1,
		domain.OrderStatusPending, 1_000, now.Add(time.Hour))
	require.NoError(t, repos.ClosePendingSubscriptionOrders(ctx, sub.ID, -1, -1))
	segClosed, err := repos.GetOrderByID(ctx, sameSlotOtherSeg.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusClosed, segClosed.Status,
		"全槽模式必须覆盖同槽的不同段（升级段的历史未决单）")

	// 单维度哨兵：`segment` 为负时不做段过滤（按槽收窄仍然生效）。
	require.NoError(t, repos.ClosePendingSubscriptionOrders(ctx, sub.ID, 3, -1),
		"already-closed 槽上重放全段关单是幂等的")
}

// TestSweepMetrics_PG 四条 `/ops` 指标的口径（spec §1.8；含
// `wallet_credit_age_seconds` 的耗时实测——spec §11 的 100ms 上限）。
func TestSweepMetrics_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	plan := pgSubPlan(t, repos, "pg-sweep-metrics", 1_000, 500, 1)
	pastStart := now.AddDate(0, 0, -40)

	// issue_lag_seconds：只统计 auto_renew、未取消、**未终态**的订阅。
	pgSweepSub(t, repos, pgSubUser(t, repos, "sw-m-lag@example.com", 0), plan,
		domain.SubscriptionStatusGrace, domain.SubscriptionSourcePurchase, true, 7,
		pastStart, pastStart, now.Add(-60*time.Second))
	pgSweepSub(t, repos, pgSubUser(t, repos, "sw-m-lag-off@example.com", 0), plan,
		domain.SubscriptionStatusActive, domain.SubscriptionSourcePurchase, false, 7,
		pastStart, pastStart, now.Add(-90*24*time.Hour))
	canceled := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-m-lag-cx@example.com", 0), plan,
		domain.SubscriptionStatusCanceled, domain.SubscriptionSourcePurchase, true, 7,
		pastStart, pastStart, now.Add(-90*24*time.Hour))
	require.NoError(t, repos.SetCanceledAt(ctx, canceled.ID, now.Add(-time.Hour)))
	// 终态 + auto_renew + 极老的期末：若计入，lag 会恒为 90 天（M1：终态排除）。
	pgSweepSub(t, repos, pgSubUser(t, repos, "sw-m-lag-exp@example.com", 0), plan,
		domain.SubscriptionStatusExpired, domain.SubscriptionSourcePurchase, true, 7,
		pastStart, pastStart, now.Add(-90*24*time.Hour))

	lag, err := repos.SubscriptionIssueLagSeconds(ctx, now)
	require.NoError(t, err)
	require.InDelta(t, 60, lag, 2,
		"lag = max(now − period_end)，只算 auto_renew 且未取消、未终态（终态行会让它单调增长）")

	// renewal_pending_orders：排除 checkout 首单（cycle_index=0）、已付单与**终态订阅**。
	u := pgSubUser(t, repos, "sw-m-orders@example.com", 0)
	sub := pgSweepSub(t, repos, u, plan, domain.SubscriptionStatusActive,
		domain.SubscriptionSourcePurchase, true, 3, pastStart, pastStart, now.Add(-time.Hour))
	pgSweepOrder(t, repos, sub, "m-renew", 1, 0, domain.OrderStatusPending, 1_000, now.Add(time.Hour))
	pgSweepOrder(t, repos, sub, "m-paid", 2, 0, domain.OrderStatusPaid, 1_000, now.Add(time.Hour))
	// checkout 首单（`cycle_index=0`）必须是**另一个用户**的：0024 之后一个用户同时只能
	// 有一张 pending 订阅单（`orders_one_pending_subscription_per_user`）。指标口径仍是
	// 「排除 cycle_index=0」，与它挂在谁名下无关。
	checkoutUser := pgSubUser(t, repos, "sw-m-orders-checkout@example.com", 0)
	checkoutSub := pgSweepSub(t, repos, checkoutUser, plan, domain.SubscriptionStatusActive,
		domain.SubscriptionSourcePurchase, true, 3, pastStart, pastStart, now.Add(-time.Hour))
	pgSweepOrder(t, repos, checkoutSub, "m-checkout", 0, 0, domain.OrderStatusPending, 1_000, now.Add(time.Hour))
	// 终态订阅的未决续费单：永远不会再被推进 ⇒ 不得计入（M1）。
	deadSub := pgSweepSub(t, repos, pgSubUser(t, repos, "sw-m-orders-dead@example.com", 0), plan,
		domain.SubscriptionStatusExpired, domain.SubscriptionSourcePurchase, true, 3,
		pastStart, pastStart, now.AddDate(0, 0, -2))
	pgSweepOrder(t, repos, deadSub, "m-renew-dead", 1, 0, domain.OrderStatusPending, 1_000, now.Add(time.Hour))
	orders, err := repos.RenewalPendingOrderCount(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, orders,
		"只算 cycle_index > 0、订阅未终态的 pending 订阅单")

	// reclaim_backlog_rows：与回收语句**同一谓词**（未收口周期认领的行不计）。
	expired := now.Add(-time.Hour)
	_, err = repos.CreateTempBalanceReturningID(ctx, u.ID, 700, &expired, pgStrp("sw:backlog"))
	require.NoError(t, err)
	claimedID, err := repos.CreateTempBalanceReturningID(ctx, u.ID, 800, &expired, pgStrp("sw:claimed"))
	require.NoError(t, err)
	claimed := pgSweepCycle(t, repos, sub, 0, pastStart, expired, 800)
	require.NoError(t, repos.SetCycleGrant(ctx, claimed.ID, claimedID))
	future := now.Add(time.Hour)
	_, err = repos.CreateTempBalanceReturningID(ctx, u.ID, 900, &future, pgStrp("sw:live"))
	require.NoError(t, err)
	backlog, err := repos.ReclaimBacklogRows(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, backlog, "只有「过期 + 正额 + 未被未收口周期认领」的行计入积压")

	// wallet_credit_age_seconds：最老在用授信的账龄 + 耗时（spec §11 的 100ms 上限）。
	walletUser := pgSubUser(t, repos, "sw-m-wallet@example.com", 0)
	oldID, err := repos.CreateTempBalanceReturningID(ctx, walletUser.ID, 100, &future, pgStrp("sw:old"))
	require.NoError(t, err)
	newerID, err := repos.CreateTempBalanceReturningID(ctx, walletUser.ID, 100, nil, pgStrp("sw:new"))
	require.NoError(t, err)
	expiredID, err := repos.CreateTempBalanceReturningID(ctx, walletUser.ID, 100, &expired, pgStrp("sw:expired"))
	require.NoError(t, err)
	// `created_at` 由 SQL now() 写；夹具需要「120 秒前」⇒ 第二条连接改。
	pgSweepExec(t, `UPDATE temp_balances SET created_at = $1 WHERE id = $2`,
		now.Add(-120*time.Second), oldID)
	pgSweepExec(t, `UPDATE temp_balances SET created_at = $1 WHERE id = $2`,
		now.Add(-30*time.Second), newerID)
	pgSweepExec(t, `UPDATE temp_balances SET created_at = $1 WHERE id = $2`,
		now.Add(-10*time.Hour), expiredID)

	start := time.Now()
	age, err := repos.WalletCreditAgeSeconds(ctx, now)
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.InDelta(t, 120, age, 2, "取最老的在用授信行（过期行不计）")
	// 耗时**只记录、不设上界**：CI 机器负载不可控，墙钟断言会把 flake 变成红灯
	// （spec §11 的 100ms 是"真库放量后停下来报告"的告警线，不是测试门禁）。
	t.Logf("wallet_credit_age_seconds: %s on %d rows (spec §11 alert line 100ms, not a gate)",
		elapsed, 4)
	if elapsed > 100*time.Millisecond {
		t.Logf("WARNING: wallet_credit_age_seconds 超过 spec §11 的 100ms 告警线（%s）——"+
			"真库放量后必须停下来报告，而不是默默压在门禁里", elapsed)
	}
}

// TestSweepMetricsEmpty_PG 空库上四条指标都返回 0（不是 NULL、不是错误）。
func TestSweepMetricsEmpty_PG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	lag, err := repos.SubscriptionIssueLagSeconds(ctx, now)
	require.NoError(t, err)
	require.Zero(t, lag)
	backlog, err := repos.ReclaimBacklogRows(ctx)
	require.NoError(t, err)
	require.Zero(t, backlog)
	orders, err := repos.RenewalPendingOrderCount(ctx)
	require.NoError(t, err)
	require.Zero(t, orders)
	age, err := repos.WalletCreditAgeSeconds(ctx, now)
	require.NoError(t, err)
	require.Zero(t, age)
}
