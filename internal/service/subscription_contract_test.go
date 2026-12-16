// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// service 侧 fake 对 0024 清理语义的**镜像断言**（评审 A 的 F2 / 评审 B 的 L1·L6）。
//
// 为什么要有它：`internal/service/fakestore_test.go` 是 service/handler 大量用例的
// 判定基准。仓储的 SQL 里 `cycle`/`segment` 传**负值 = 该维度不过滤（全槽）**，fake 若
// 继续按精确槽号匹配，终止路径的 `-1, -1` 就成了 no-op ⇒ 那些用例会在「别的槽还挂着
// pending」时既不报错也不关单，给出与真库相反的绿灯。这里从 service 的公开方法
// （`RevokeSubscription`）与 TxStore 原语各钉一次，两边都不依赖真库。

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// fakeOrderSeed 在 fake 上种一张订阅单并返回它（fake 内 `orders` 是 map，直接读回）。
func fakeOrderSeed(t *testing.T, store *fakeStore, subID, userID int64, slot int) *domain.Order {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	var out *domain.Order
	require.NoError(t, store.WithTx(ctx, func(tx repository.TxStore) error {
		o, err := tx.CreateSubscriptionOrder(ctx, &domain.Order{
			OutTradeNo: fmt.Sprintf("FT%d-%d-%d", subID, userID, slot),
			UserID:     userID, Provider: domain.ProviderEpayV2, AccountKey: "acct_fake",
			Status: domain.OrderStatusPending, CreditMilli: 1_000, PayMinor: 100,
			Currency: "CNY", RateMicro: 1_000_000, PayType: "alipay",
			CreatedAt: now, ExpiresAt: now.Add(time.Hour),
			Kind: domain.OrderKindSubscription, SubscriptionID: &subID,
			CycleIndex: &slot, Segment: &slot,
		})
		out = o
		return err
	}))
	return out
}

// fakeSubSeed 在 fake 上种一条订阅行。
func fakeSubSeed(t *testing.T, store *fakeStore, userID int64, status domain.SubscriptionStatus) *domain.Subscription {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	var out *domain.Subscription
	require.NoError(t, store.WithTx(ctx, func(tx repository.TxStore) error {
		s, err := tx.CreateSubscription(ctx, &domain.Subscription{
			UserID: userID, PlanID: 1,
			PeriodKind: domain.PeriodKindDays, PeriodCount: 30,
			Status: status, Source: domain.SubscriptionSourceAdmin,
			StartedAt: now.Add(-time.Hour), PeriodStart: now.Add(-time.Hour),
			PeriodEnd: now.AddDate(0, 0, 29), AnchorDay: now.Day(),
		})
		out = s
		return err
	}))
	return out
}

// fakeOrderStatus 读回 fake 里某张订单的状态（同包直接读 map）。
func fakeOrderStatus(t *testing.T, store *fakeStore, orderID int64) domain.OrderStatus {
	t.Helper()
	o, ok := store.orders[orderID]
	require.True(t, ok, "订单 %d 不在 fake 里", orderID)
	return o.Status
}

// TestSubscriptionOrderCleanupFakeMirror 钉住 fake 的两条镜像语义。
func TestSubscriptionOrderCleanupFakeMirror(t *testing.T) {
	ctx := context.Background()

	t.Run("revoke 关掉该订阅**全槽**的未决单（负值不过滤）", func(t *testing.T) {
		store := newFakeStore()
		sub := fakeSubSeed(t, store, 7, domain.SubscriptionStatusActive)
		slot0 := fakeOrderSeed(t, store, sub.ID, 7, 0)
		slot1 := fakeOrderSeed(t, store, sub.ID, 7, 1)
		// 跨用户的未决单也必须关（终止是订阅级事实，不按用户过滤）。
		foreign := fakeOrderSeed(t, store, sub.ID, 8, 2)
		// 已付单不得被关闭（钱已收，归人工）。
		paid := fakeOrderSeed(t, store, sub.ID, 7, 3)
		require.NoError(t, store.WithTx(ctx, func(tx repository.TxStore) error {
			return tx.MarkOrderPaidNoCode(ctx, paid.ID, "TRADE-FAKE-1", nil)
		}))

		svc := &Service{store: store, inv: &invRecorder{}}
		_, err := svc.RevokeSubscription(ctx, sub.ID, 0)
		require.NoError(t, err)

		for _, tc := range []struct {
			ord *domain.Order
			why string
		}{
			{slot0, "槽 0 的未决单"},
			{slot1, "槽 1 的未决单（`-1` 必须不过滤槽号，否则 fake 上是 no-op）"},
			{foreign, "跨用户未决单（不按用户过滤）"},
		} {
			require.Equal(t, domain.OrderStatusClosed, fakeOrderStatus(t, store, tc.ord.ID),
				"revoke 必须关掉该订阅全槽的未决单：%s", tc.why)
		}
		require.Equal(t, domain.OrderStatusPaid, fakeOrderStatus(t, store, paid.ID),
			"已付单不得被终止路径关闭")
	})

	t.Run("弃单清理关掉挂在终态订阅上的未决单、不动 active 的", func(t *testing.T) {
		store := newFakeStore()
		// 先种终态行、再种 active 行（fake 镜像 `subscriptions_one_active_user`）。
		dead := fakeSubSeed(t, store, 11, domain.SubscriptionStatusCanceled)
		live := fakeSubSeed(t, store, 11, domain.SubscriptionStatusActive)
		deadOrder := fakeOrderSeed(t, store, dead.ID, 11, 0)
		liveOrder := fakeOrderSeed(t, store, live.ID, 11, 1)

		require.NoError(t, store.WithTx(ctx, func(tx repository.TxStore) error {
			canceled, err := tx.CancelAbandonedPurchasePendings(ctx, 11)
			require.NoError(t, err)
			require.Empty(t, canceled,
				"两条订阅都不是 source=purchase 的 pending 行 ⇒ 不取消订阅")
			return nil
		}))

		require.Equal(t, domain.OrderStatusClosed, fakeOrderStatus(t, store, deadOrder.ID),
			"挂在 canceled 订阅上的未决单必须关掉（否则 user 级唯一把它变成永久 409）")
		require.Equal(t, domain.OrderStatusPending, fakeOrderStatus(t, store, liveOrder.ID),
			"active 订阅名下的未决单是用户正在付的钱，清理不得碰它")
	})
}
