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
}
