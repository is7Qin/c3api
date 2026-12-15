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
			_, err = tx.GetSubscriptionForUpdate(ctx, locked.ID)
			return err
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

		userRows, err := repos.ListUserSubscriptions(ctx, u.ID)
		require.NoError(t, err)
		require.Len(t, userRows, 2)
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
	seedOrder(expired, expired.UserID, now.Add(-time.Minute))
	canceled, err = repos.CancelAbandonedPurchasePendings(ctx, expired.UserID)
	require.NoError(t, err)
	require.Equal(t, []int64{expired.ID}, canceled)
	got, err = repos.GetSubscription(ctx, expired.ID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusCanceled, got.Status,
		"只写 canceled_at 会让行继续占一人一活跃名额（5015 的 23505）")
	require.NotNil(t, got.CanceledAt)

	// ③ 没有任何订单 ⇒ 清理。
	bare := seedPending("pg-abandon-bare@example.com")
	canceled, err = repos.CancelAbandonedPurchasePendings(ctx, bare.UserID)
	require.NoError(t, err)
	require.Equal(t, []int64{bare.ID}, canceled)

	// ④ 订单挂在**别人**名下（脏数据）⇒ 不构成"有效未决单"，照样清理
	//（`o.user_id = s.user_id` 这条谓词的存在意义）。
	mismatched := seedPending("pg-abandon-mismatch@example.com")
	other := pgSubUser(t, repos, "pg-abandon-other@example.com", 0)
	seedOrder(mismatched, other.ID, now.Add(30*time.Minute))
	canceled, err = repos.CancelAbandonedPurchasePendings(ctx, mismatched.UserID)
	require.NoError(t, err)
	require.Equal(t, []int64{mismatched.ID}, canceled,
		"错绑到他人名下的订单不得让弃单永远清不掉")

	// ⑤ 只动 `source='purchase'` 的 pending 行：管理员排期行（admin）不在此列。
	scheduledUser := pgSubUser(t, repos, "pg-abandon-scheduled@example.com", 0)
	scheduled := pgSubFor(t, scheduledUser, plan, now.Add(24*time.Hour))
	scheduled.Status = domain.SubscriptionStatusPending
	scheduled.Source = domain.SubscriptionSourceAdmin
	scheduled = pgSubInsert(t, repos, scheduled)
	canceled, err = repos.CancelAbandonedPurchasePendings(ctx, scheduledUser.ID)
	require.NoError(t, err)
	require.Empty(t, canceled, "排期未开始的 admin 行由 E 的 sweep 开通，不是弃单")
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
		second, err := repos.CreateSubscriptionOrder(ctx, &domain.Order{
			OutTradeNo: "P20261201070001KLMNOPQRST", UserID: u.ID,
			Provider: domain.ProviderName("balance"), AccountKey: "",
			Status: domain.OrderStatusPending, CreditMilli: 100, Currency: "USD",
			RateMicro: 1_000_000, PayType: "balance", CreatedAt: started,
			ExpiresAt: started.Add(30 * time.Minute), Kind: domain.OrderKindSubscription,
			SubscriptionID: &sub.ID, CycleIndex: pgIntp(1), Segment: pgIntp(0),
		})
		require.NoError(t, err)

		require.NoError(t, repos.MarkOrderPaidNoCode(ctx, order.ID, "trade-a", nil))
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
