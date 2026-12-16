// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 0024 契约步的**业务清理**证据（spec subscription-contract §1.1 / C24-8）。
//
// 两条部分唯一索引只有在「业务侧保证不再产生重复的未决单」的前提下才可满足，
// 所以清理逻辑与迁移是同一件事的两半：
//
//   - checkout 先关该用户**旧**的未决订阅单（`CancelAbandonedPurchasePendings` 的单条
//     CTE：判定 + 取消订阅行 + 关掉那张过期单）⇒ 否则 `orders_one_pending_subscription_per_user`
//     会挡住新单，用户永远 409；
//   - 吊销/终止关闭该订阅**全槽**的未决单（`ClosePendingSubscriptionOrders(…, -1, -1)`）⇒
//     终态订阅的任何未决单都不可能再被发放，按槽关单会在用户列表里留下永久「待支付」。
//
// 为什么必须上真库：两条都是 SQL 语义（部分唯一谓词、数据修改 CTE、`-1` 哨兵），
// fake 只能钉住 service 的分支。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// execSubscriptionContractSQL 在**本用例的克隆库**上跑一条原生 SQL（改夹具状态用）。
func execSubscriptionContractSQL(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := pgSweepConn(t).Exec(context.Background(), query, args...)
	require.NoError(t, err)
}

// countPendingSubscriptionOrders 数某用户当前真正「未决」的订阅单（部分唯一的判据）。
func countPendingSubscriptionOrders(t *testing.T, userID int64) int64 {
	t.Helper()
	var n int64
	require.NoError(t, pgSweepConn(t).QueryRow(context.Background(),
		`SELECT count(*) FROM orders
		  WHERE user_id = $1 AND kind = 'subscription' AND status = 'pending'`,
		userID).Scan(&n))
	return n
}

// 余额不足刚建的续费单尚未提交时，吊销第一次关单看不到它，必须等订阅锁后再收口。
func TestRevokeSubscriptionWaitsForSweepPG(t *testing.T) {
	svc, repos, _ := pgSweepSvc(t)
	worker, monitor := pgSweepWorker(t, svc, repos), pgSweepConn(t)
	now := time.Date(2026, 8, 20, 5, 0, 0, 0, time.UTC)
	plan := pgSubPlanRow(t, repos, "sweep-revoke", domain.PeriodKindDays, 30, 2000, 1000)
	u := pgSubUserRow(t, repos, "sweep-revoke@example.invalid", plan.Price-1)
	sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase, true, 3, now.Add(-time.Hour), plan.Allowance)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	paid := pgSubSeedOrder(t, repos, sub.ID, u.ID, 0, 0, plan.Price)
	require.NoError(t, repos.MarkOrderPaidNoCode(ctx, paid.ID, "initial", nil))
	done := make(chan error, 1)
	err := repos.WithTx(ctx, func(tx repository.TxStore) error {
		locked, err := tx.GetSubscriptionForUpdate(ctx, sub.ID)
		if err != nil {
			return err
		}
		outcome, mail, err := worker.renewWithBalanceTx(ctx, tx, locked, 1, now)
		require.NoError(t, err)
		require.Equal(t, sweepInsufficient, outcome)
		require.NotNil(t, mail)
		go func() {
			_, err := svc.RevokeSubscription(ctx, sub.ID, 0)
			done <- err
		}()
		return pgtest.WaitForBlockedWriter(ctx, monitor)
	})
	require.NoError(t, err)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("revoke did not finish after commit")
	}
	after, err := repos.GetSubscription(ctx, sub.ID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusCanceled, after.Status)
	require.NotNil(t, after.CanceledAt)
	require.Zero(t, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPending))
	require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusClosed))

	_, err = svc.RevokeSubscription(ctx, sub.ID, 0)
	require.NoError(t, err)
	outcome, mail, err := worker.renewOne(ctx, sub.ID, now)
	require.NoError(t, err)
	require.Equal(t, sweepRenewNone, outcome)
	require.Nil(t, mail)
	require.Equal(t, 1, countAction(pgSubEventActions(t, repos, sub.ID), domain.SubscriptionEventRevoked))
	require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid))
	require.Equal(t, plan.Price-1, pgSweepBalance(t, repos, u.ID))
}

// TestSubscriptionContractCleanup_PG 是 C24-8 的两条业务清理（checkout / revoke）。
func TestSubscriptionContractCleanup_PG(t *testing.T) {
	ctx := context.Background()

	// —— ① checkout 关闭旧未决订阅单：0024 之后仍能重新下单 ——
	//
	// 场景就是 0024 之前会产生「同 user 两张 pending 单」的那条路径：第一张单已过期
	// （弃单），`CancelAbandonedPurchasePendings` 只把那行 pending 订阅置 canceled；
	// 若不同时关掉那张过期单，紧接着的新单会撞 `orders_one_pending_subscription_per_user`。
	t.Run("checkout 关闭旧未决订阅单（含它的过期单）", func(t *testing.T) {
		svc, repos := pgSubCheckoutSvc(t)
		plan := pgSubPlanRow(t, repos, "contract-checkout-plan", domain.PeriodKindDays, 30,
			500_000_000, 250_000_000)
		u := pgSubUserRow(t, repos, "contract-checkout@example.com", 0)

		first, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
			PlanID: plan.ID, PayType: "alipay",
		})
		require.NoError(t, err)
		require.EqualValues(t, 1, countPendingSubscriptionOrders(t, u.ID))

		// 把未决单拨到过去 = 弃单（库时钟判据 `o.expires_at > now()`）。
		execSubscriptionContractSQL(t,
			`UPDATE orders SET expires_at = now() - interval '1 minute' WHERE id = $1`,
			first.Order.ID)

		second, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
			PlanID: plan.ID, PayType: "alipay",
		})
		require.NoError(t, err,
			"0024 之后 checkout 必须能重新下单：旧 pending 单必须被同一事务关掉，否则撞 user 级部分唯一")
		require.NotEqual(t, first.SubscriptionID, second.SubscriptionID, "新单是另一条 pending 行")

		oldSub, err := repos.GetSubscription(ctx, first.SubscriptionID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusCanceled, oldSub.Status)
		require.NotNil(t, oldSub.CanceledAt, "canceled_at 必须成对写")

		oldOrder, err := repos.GetOrderByID(ctx, first.Order.ID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderStatusClosed, oldOrder.Status,
			"C24-8：被取消的订阅名下那张过期单必须一起关掉（否则 user 级唯一索引挡住下一次 checkout）")

		// 唯一索引的判据：该用户此刻只有**一张** pending 单，且是新的那张。
		require.EqualValues(t, 1, countPendingSubscriptionOrders(t, u.ID))
		var pendingID int64
		require.NoError(t, pgSweepConn(t).QueryRow(ctx,
			`SELECT id FROM orders
			  WHERE user_id = $1 AND kind = 'subscription' AND status = 'pending'`, u.ID).
			Scan(&pendingID))
		require.Equal(t, second.Order.ID, pendingID)

		// 旧单的关闭是**状态迁移**，不是删行：历史行仍在（订单是财务事实）。
		var total int64
		require.NoError(t, pgSweepConn(t).QueryRow(ctx,
			`SELECT count(*) FROM orders WHERE user_id = $1 AND kind = 'subscription'`, u.ID).
			Scan(&total))
		require.EqualValues(t, 2, total, "两张单都保留，只是旧的已 closed")
	})

	// —— ② revoke 关闭该订阅**全槽**的未决单 ——
	//
	// 同槽的第二张 pending 单被 0024 挡在 DB 层，所以「全槽」只能用**不同槽 + 不同
	// 用户**来构造（一个用户同时只能有一张 pending 单）。这正是真实脏数据的形态：
	// A 的订阅上挂着 B 的未决续费单。
	t.Run("revoke 关闭该订阅全槽的未决单", func(t *testing.T) {
		svc, repos := pgSubSvc(t)
		plan := pgSubPlanRow(t, repos, "contract-revoke-plan", domain.PeriodKindDays, 30,
			1_000, 1_000)
		u := pgSubUserRow(t, repos, "contract-revoke@example.com", 5_000)
		now := time.Now().UTC().Truncate(1e6)
		sub := pgSubSeed(t, repos, &domain.Subscription{
			UserID: u.ID, PlanID: plan.ID,
			PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourcePurchase,
			StartedAt: now.AddDate(0, 0, -5), PeriodStart: now.AddDate(0, 0, -5),
			PeriodEnd: now.AddDate(0, 0, 25), AnchorDay: now.Day(),
		})
		_, _ = pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
			SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
			PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			PeriodStart: now.AddDate(0, 0, -5), PeriodEnd: now.AddDate(0, 0, 25),
			GrantedAmount: 1_000, ProrationBP: 10000,
		}, 800)

		// 已付单必须在吊销后**原样保留**（钱已收，归人工）。先建它、先置 paid：
		// user 级部分唯一只允许 this user 同时有一张 pending 单，所以顺序是
		// 「paid → 本用户未决 → 他人未决」。
		paid := pgSubSeedOrder(t, repos, sub.ID, u.ID, 0, 0, plan.Price)
		require.NoError(t, repos.MarkOrderPaidNoCode(ctx, paid.ID, "T-contract-paid", nil))
		mine := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, plan.Price)
		other := pgSubUserRow(t, repos, "contract-revoke-other@example.com", 0)
		foreign := pgSubSeedOrder(t, repos, sub.ID, other.ID, 2, 0, plan.Price)

		_, err := svc.RevokeSubscription(ctx, sub.ID, 0)
		require.NoError(t, err)

		for _, tc := range []struct {
			id  int64
			why string
		}{
			{mine.ID, "本用户未决续费单"},
			{foreign.ID, "跨用户未决单也必须关（终止是订阅级事实）"},
		} {
			row, getErr := repos.GetOrderByID(ctx, tc.id)
			require.NoError(t, getErr)
			require.Equal(t, domain.OrderStatusClosed, row.Status,
				"C24-8：revoke 必须关掉该订阅**全槽**的未决单——%s", tc.why)
		}
		kept, err := repos.GetOrderByID(ctx, paid.ID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderStatusPaid, kept.Status, "已付单不得被关闭（钱已收）")

		canceled, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusCanceled, canceled.Status)

		// 幂等：再吊销一次不报错、不再改任何单。
		_, err = svc.RevokeSubscription(ctx, sub.ID, 0)
		require.NoError(t, err)
		kept, err = repos.GetOrderByID(ctx, paid.ID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderStatusPaid, kept.Status)
	})

	// —— ③ 终态订阅名下的遗留未决单：checkout 必须先清掉它再建单（0024 复核轮 F1）——
	//
	// 这是 0024 之后最容易被漏掉的死路：订阅早已 canceled（吊销/到期/旧版本弃单清理），
	// 名下那张 pending 单还在 ⇒ `orders_one_pending_subscription_per_user` 把它算成
	// 「这个用户已有未决订阅单」，④d 建新单 23505 ⇒ **永久 409**。
	t.Run("checkout 关闭挂在 canceled 订阅上的遗留未决单", func(t *testing.T) {
		svc, repos := pgSubCheckoutSvc(t)
		plan := pgSubPlanRow(t, repos, "contract-terminal-plan", domain.PeriodKindDays, 30,
			500_000_000, 250_000_000)
		u := pgSubUserRow(t, repos, "contract-terminal@example.com", 0)
		now := time.Now().UTC().Truncate(1e6)
		canceledAt := now.Add(-time.Hour)
		dead := pgSubSeed(t, repos, &domain.Subscription{
			UserID: u.ID, PlanID: plan.ID,
			PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			Status: domain.SubscriptionStatusCanceled, Source: domain.SubscriptionSourcePurchase,
			StartedAt: now.AddDate(0, 0, -10), PeriodStart: now.AddDate(0, 0, -10),
			PeriodEnd: now.AddDate(0, 0, -1), AnchorDay: now.Day(),
			CanceledAt: &canceledAt,
		})
		// 遗留单：`expires_at` 还在将来（不是"弃单过期"那条路径），只是订阅已经终态。
		stale := pgSubSeedOrder(t, repos, dead.ID, u.ID, 0, 0, plan.Price)
		require.EqualValues(t, 1, countPendingSubscriptionOrders(t, u.ID))

		res, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
			PlanID: plan.ID, PayType: "alipay",
		})
		require.NoError(t, err,
			"F1：挂在 canceled 订阅上的遗留未决单必须同事务关掉，否则用户永久 409")
		require.NotEqual(t, dead.ID, res.SubscriptionID)

		old, err := repos.GetOrderByID(ctx, stale.ID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderStatusClosed, old.Status,
			"遗留单必须 closed（它的订阅永远发不出授信）")
		require.EqualValues(t, 1, countPendingSubscriptionOrders(t, u.ID),
			"该用户此刻只允许一张 pending 单，且是刚建的那张")
		var pendingID int64
		require.NoError(t, pgSweepConn(t).QueryRow(ctx,
			`SELECT id FROM orders
			  WHERE user_id = $1 AND kind = 'subscription' AND status = 'pending'`, u.ID).
			Scan(&pendingID))
		require.Equal(t, res.Order.ID, pendingID)
	})

	// —— ④ 反向判据：active / grace 订阅 + pending 单 ⇒ **仍然 409**，不得误放行 ——
	//
	// 这一条钉的是「清理不得把仍在授予的订阅当成终态」的**用户面后果**：用户带着一笔
	// 正在付的续费单再来下单，必须还是 409，而不是"清掉旧单 + 建新单"。
	// 注意它**不能**单独证明谓词足够窄：409 会让整个 checkout 事务回滚，所以即使谓词写得
	// 过宽，这里也看不见订单被关。真正钉「active/grace 名下的单不得被清理」的是仓储用例
	// `TestCancelAbandonedPurchasePendings_PG` 的 ⑦（那条语句独立提交）；变异验证：
	// 把谓词放宽成 `s.status <> 'pending'` ⇒ ⑦ 红、本用例仍绿（回滚所致）。
	base := time.Now().UTC().Truncate(1e6)
	for _, tc := range []struct {
		name      string
		startedAt time.Time
		periodEnd time.Time
		// autoRenew 决定 `EffectiveEnd`：只有 autoRenew && graceDays>0 才会派生 grace。
		autoRenew bool
	}{
		{"active", base.AddDate(0, 0, -10), base.AddDate(0, 0, 20), false},
		// period_end 已过、宽限 2 天内且 auto_renew=true ⇒ 派生 grace（存储列仍是 active）。
		{"grace", base.AddDate(0, 0, -31), base.Add(-time.Hour), true},
	} {
		t.Run("active/grace 订阅名下的未决单不动（"+tc.name+"）", func(t *testing.T) {
			svc, repos := pgSubCheckoutSvc(t)
			plan := pgSubPlanRow(t, repos, "contract-live-"+tc.name, domain.PeriodKindDays, 30,
				500_000_000, 250_000_000)
			u := pgSubUserRow(t, repos, "contract-live-"+tc.name+"@example.com", 0)
			live := pgSubSeed(t, repos, &domain.Subscription{
				UserID: u.ID, PlanID: plan.ID,
				PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
				Price: plan.Price, Allowance: plan.Allowance,
				Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourcePurchase,
				StartedAt: tc.startedAt, PeriodStart: tc.startedAt, PeriodEnd: tc.periodEnd,
				AnchorDay: tc.startedAt.Day(), AutoRenew: tc.autoRenew, GraceDays: plan.GraceDays,
			})
			inFlight := pgSubSeedOrder(t, repos, live.ID, u.ID, 1, 0, plan.Price)

			_, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
				PlanID: plan.ID, PayType: "alipay",
			})
			require.ErrorIs(t, err, ErrSubscriptionExists,
				"%s 订阅仍算数 ⇒ checkout 仍是 409（既有行为，不得被清理逻辑误放行）", tc.name)

			// 409 ⇒ 整个事务回滚 ⇒ 用户那张单原样还在（真正钉「谓词足够窄」的是仓储
			// 用例 ⑦；这里钉的是 409 之后用户状态没有被这次尝试改坏）。
			kept, err := repos.GetOrderByID(ctx, inFlight.ID)
			require.NoError(t, err)
			require.Equal(t, domain.OrderStatusPending, kept.Status,
				"%s 订阅名下那张单必须原样保留（checkout 回滚，不得部分提交清理）", tc.name)
		})
	}
}
