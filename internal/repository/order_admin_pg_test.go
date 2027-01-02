// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

func TestOrderAdminWritePG(t *testing.T) {
	r, witness := newPGReposShared(t), pgSharedPool(t)
	ctx := t.Context()
	count := func(want int) {
		t.Helper()
		var orders, actions int
		require.NoError(t, witness.QueryRow(ctx, `SELECT (SELECT count(*) FROM orders),
			(SELECT count(*) FROM order_admin_actions)`).Scan(&orders, &actions))
		require.Equal(t, want, orders)
		require.Equal(t, want, actions)
	}
	in := &domain.Order{OutTradeNo: "P20260812030405ABCDEFGHIJ", UserID: 42,
		PayMinor: 125, CreditMilli: 125 * domain.MoneyUnitsPerCent}
	_, err := r.CreateOrder(ctx, in)
	require.ErrorIs(t, err, repository.ErrInvalidInput, "普通建单仍须有商户")
	claim := domain.OrderAdminAction{ActorID: 9, Action: "manual_credit", Reason: "counter payment", ReceiptRef: new("POS:CREDIT")}
	code := new(int64(51))
	write := func(tx repository.TxStore) error {
		missing, err := tx.GetOrderReceipt(ctx, *claim.ReceiptRef)
		require.NoError(t, err)
		require.Nil(t, missing)
		o, err := tx.InsertManualOrder(ctx, in)
		require.NoError(t, err)
		require.Positive(t, o.ID)
		require.Equal(t, domain.OrderStatusPending, o.Status)
		require.Equal(t, domain.OrderKindTopup, o.Kind)
		require.Equal(t, domain.ProviderName("manual"), o.Provider)
		require.Equal(t, "manual", o.PayType)
		require.Empty(t, o.AccountKey)
		require.Equal(t, "USD", o.Currency)
		require.EqualValues(t, 1_000_000, o.RateMicro)
		require.Equal(t, in.CreditMilli, o.CreditMilli)
		require.Equal(t, in.PayMinor, o.PayMinor)
		require.NotZero(t, o.CreatedAt)
		require.Equal(t, o.CreatedAt, o.ExpiresAt)
		require.Nil(t, o.PaidAt)
		count(0)
		require.ErrorIs(t, tx.MarkManualPaid(ctx, o.ID, o.Status, claim.Action, code), repository.ErrConflict, "未认领")
		claim.OrderID = o.ID
		ok, err := tx.ClaimOrderAction(ctx, claim)
		require.NoError(t, err)
		require.True(t, ok)
		require.ErrorIs(t, tx.MarkManualPaid(ctx, o.ID, o.Status, claim.Action, nil), repository.ErrConflict, "缺少到账码")
		require.ErrorIs(t, tx.MarkManualPaid(ctx, o.ID, o.Status, "manual_link", nil), repository.ErrConflict, "认领了不同动作")
		require.NoError(t, tx.MarkManualPaid(ctx, o.ID, o.Status, claim.Action, code))
		got, err := tx.GetOrderReceipt(ctx, *claim.ReceiptRef)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Len(t, got.Actions, 1)
		require.Equal(t, o.ID, got.Order.ID)
		require.Equal(t, domain.OrderStatusPaid, got.Order.Status)
		require.Equal(t, code, got.Order.RedemptionCodeID)
		require.NotNil(t, got.Order.PaidAt)
		require.Nil(t, got.Order.ResolvedAt)
		require.Nil(t, got.Order.TradeNo)
		require.Nil(t, got.Order.RawNotify)
		require.Nil(t, got.Actions[0].FromStatus)
		require.NotZero(t, got.Actions[0].CreatedAt)
		count(0)
		return nil
	}
	abort := errors.New("abort order")
	err = r.WithTx(ctx, func(tx repository.TxStore) error {
		require.NoError(t, write(tx))
		return abort
	})
	require.ErrorIs(t, err, abort)
	count(0)
	require.NoError(t, r.WithTx(ctx, write))
	count(1)
	err = r.WithTx(ctx, func(tx repository.TxStore) error {
		_, err := tx.InsertManualOrder(ctx, in)
		return err
	})
	require.ErrorIs(t, err, repository.ErrConflict)
	require.True(t, repository.IsUniqueViolation(err), "可区分单号冲突与凭证失利")

	// 重复收款号不能留下临时订单；CHECK 失败不是凭证重放。
	in.OutTradeNo = "P20260812030405KLMNOPQRST"
	for _, valid := range []bool{true, false} {
		err = r.WithTx(ctx, func(tx repository.TxStore) error {
			o, err := tx.InsertManualOrder(ctx, in)
			require.NoError(t, err)
			other := claim
			other.OrderID = o.ID
			if !valid {
				other.ReceiptRef = nil
			}
			ok, err := tx.ClaimOrderAction(ctx, other)
			require.False(t, ok)
			if err != nil {
				return err
			}
			return abort
		})
		if valid {
			require.ErrorIs(t, err, abort)
		} else {
			require.Error(t, err)
			require.NotErrorIs(t, err, abort)
		}
		count(1)
	}
}

func TestOrderAdminLinkPG(t *testing.T) {
	r, witness := newPGReposShared(t), pgSharedPool(t)
	ctx := t.Context()
	when := time.Date(2026, 8, 1, 1, 2, 3, 0, time.UTC)
	pgExec(t, witness, `INSERT INTO balance_logs(id,user_id,source,amount,balance_after,created_at)
		VALUES (31,4,'admin_adjust',$1,$1,$2)`, domain.MoneyUnitsPerUSD, when)
	link := domain.OrderAdminAction{ActorID: 5, Action: "manual_link", Reason: "old transfer",
		ReceiptRef: new("BANK:LINK"), BalanceLogID: new(int64(31))}
	in := domain.Order{OutTradeNo: "link", UserID: 4, PayMinor: 100, CreditMilli: domain.MoneyUnitsPerUSD}
	require.NoError(t, r.WithTx(ctx, func(tx repository.TxStore) error {
		o, err := tx.InsertManualOrder(ctx, &in)
		require.NoError(t, err)
		_, err = tx.GetOrderAdjustment(ctx, 30)
		require.ErrorIs(t, err, repository.ErrNotFound)
		log, err := tx.GetOrderAdjustment(ctx, 31)
		require.NoError(t, err)
		require.Equal(t, in.UserID, log.UserID)
		require.Equal(t, in.CreditMilli, log.Amount)
		require.Equal(t, domain.BalanceSourceAdminAdjust, log.Source)
		require.Equal(t, when, log.CreatedAt)
		link.OrderID = o.ID
		ok, err := tx.ClaimOrderAction(ctx, link)
		require.NoError(t, err)
		require.True(t, ok)
		require.ErrorIs(t, tx.MarkManualPaid(ctx, o.ID, o.Status, link.Action, new(int64(7))), repository.ErrConflict)
		return tx.MarkManualPaid(ctx, o.ID, o.Status, link.Action, nil)
	}))
	detail, err := r.GetAdminOrder(ctx, link.OrderID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, detail.Order.Status)
	require.Nil(t, detail.Order.RedemptionCodeID)
	require.Nil(t, detail.Order.ResolvedAt)
	require.Len(t, detail.Actions, 1)
	require.Equal(t, &when, detail.Actions[0].BalanceLogCreatedAt)
	require.Equal(t, link.BalanceLogID, detail.Actions[0].BalanceLogID)
	err = r.WithTx(ctx, func(tx repository.TxStore) error {
		in.OutTradeNo = "second-link"
		other, err := tx.InsertManualOrder(ctx, &in)
		require.NoError(t, err)
		link.OrderID, link.ReceiptRef = other.ID, new("BANK:ANOTHER")
		ok, err := tx.ClaimOrderAction(ctx, link)
		require.NoError(t, err)
		require.False(t, ok, "换凭证也不能重复绑定旧流水")
		return repository.ErrConflict
	})
	require.ErrorIs(t, err, repository.ErrConflict)
}

func TestOrderAdminLocksPG(t *testing.T) {
	r, witness := newPGReposShared(t), pgSharedPool(t)
	ctx := t.Context()
	user := seedPGUserRole(t, r, "buyer@example.com", domain.RoleUser)
	admin := seedPGUserRole(t, r, "operator@example.com", domain.RolePlatformAdmin)
	actor := domain.FundsActor{UserID: admin.ID, TokenVersion: admin.TokenVersion}
	check := func(a domain.FundsActor, target int64) error {
		return r.WithTx(ctx, func(tx repository.TxStore) error { return tx.LockOrderUsers(ctx, a, target) })
	}
	require.NoError(t, r.WithTx(ctx, func(tx repository.TxStore) error {
		var n int
		require.NoError(t, tx.LockOrderUsers(ctx, actor, user.ID))
		require.NoError(t, witness.QueryRow(ctx, `SELECT count(*) FROM
			(SELECT id FROM users WHERE id IN ($1,$2) FOR UPDATE SKIP LOCKED) u`, user.ID, admin.ID).Scan(&n))
		require.Zero(t, n, "同一事务持有操作者和受益人的行锁")
		return nil
	}))
	require.NoError(t, check(actor, actor.UserID))
	require.ErrorIs(t, check(domain.FundsActor{UserID: 987}, user.ID), repository.ErrFundsForbidden)
	require.ErrorIs(t, check(domain.FundsActor{UserID: user.ID, TokenVersion: user.TokenVersion}, user.ID), repository.ErrFundsForbidden)
	require.ErrorIs(t, check(actor, 987), repository.ErrNotFound)
	pgExec(t, witness, `UPDATE users SET status='disabled' WHERE id=$1`, user.ID)
	require.ErrorIs(t, check(actor, user.ID), domain.ErrUserUnavailable)
	require.NoError(t, check(actor, 0))
	pgExec(t, witness, `UPDATE users SET token_version=token_version+1 WHERE id=$1`, actor.UserID)
	require.ErrorIs(t, check(actor, 0), repository.ErrFundsForbidden)
	actor.TokenVersion++
	pgExec(t, witness, `UPDATE users SET status='disabled' WHERE id=$1`, actor.UserID)
	require.ErrorIs(t, check(actor, actor.UserID), repository.ErrFundsForbidden)
}

func TestOrderAdminCloseThenForcePayPG(t *testing.T) {
	r, witness := newPGReposShared(t), pgSharedPool(t)
	ctx := t.Context()
	_, err := r.GetAdminOrder(ctx, 123)
	require.ErrorIs(t, err, repository.ErrNotFound)
	in := pgOrderFor("force", domain.OrderStatusPending)
	in.TradeNo, in.RawNotify = new("old-trade"), new(`{"proof":1}`)
	in.FailReason, in.FailCount = new(domain.OrderFailReasonAmount), 3
	in.LastNotifyAt = new(time.Date(2026, 8, 4, 6, 0, 0, 0, time.UTC))
	o, err := r.CreateOrder(ctx, in)
	require.NoError(t, err)
	initial, err := r.GetAdminOrder(ctx, o.ID)
	require.NoError(t, err)
	require.Equal(t, []domain.OrderAdminAction{}, initial.Actions)
	closeAction := domain.OrderAdminAction{OrderID: o.ID, ActorID: 7, Action: "close", FromStatus: new(domain.OrderStatusPending),
		Reason: "not paid", OverrideUsed: new(false)}
	var closed *domain.Order
	require.NoError(t, r.WithTx(ctx, func(tx repository.TxStore) error {
		var err error
		closed, err = tx.CloseOrder(ctx, o.ID, nil)
		require.NoError(t, err)
		require.NotNil(t, closed)
		ok, err := tx.ClaimOrderAction(ctx, closeAction)
		require.NoError(t, err)
		require.True(t, ok)
		var status string
		require.NoError(t, witness.QueryRow(ctx, `SELECT status FROM orders WHERE id=$1`, o.ID).Scan(&status))
		require.Equal(t, "pending", status)
		return nil
	}))
	pay := domain.OrderAdminAction{OrderID: o.ID, ActorID: 8, Action: "force_pay", FromStatus: new(domain.OrderStatusClosed),
		ReceiptRef: new("BANK:FORCE"), Reason: "late transfer"}
	code := new(int64(17))
	require.NoError(t, r.WithTx(ctx, func(tx repository.TxStore) error {
		_, err := tx.LockAdminOrder(ctx, 123)
		require.ErrorIs(t, err, repository.ErrNotFound)
		locked, err := tx.LockAdminOrder(ctx, o.ID)
		require.NoError(t, err)
		require.Equal(t, closed, locked)
		var available bool
		require.NoError(t, witness.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM orders WHERE id=$1 FOR UPDATE SKIP LOCKED)`, o.ID).Scan(&available))
		require.False(t, available)
		require.ErrorIs(t, tx.MarkOrderPaid(ctx, o.ID, *code, "late", nil), repository.ErrConflict)
		require.ErrorIs(t, tx.MarkOrderPaidNoCode(ctx, o.ID, "late", nil), repository.ErrConflict)
		require.ErrorIs(t, tx.MarkManualPaid(ctx, o.ID, locked.Status, closeAction.Action, code), repository.ErrConflict)
		ok, err := tx.ClaimOrderAction(ctx, pay)
		require.NoError(t, err)
		require.True(t, ok)
		require.ErrorIs(t, tx.MarkManualPaid(ctx, o.ID, domain.OrderStatusPending, pay.Action, code), repository.ErrConflict)
		require.ErrorIs(t, tx.MarkManualPaid(ctx, o.ID, locked.Status, pay.Action, nil), repository.ErrConflict)
		return tx.MarkManualPaid(ctx, o.ID, locked.Status, pay.Action, code)
	}))
	detail, err := r.GetAdminOrder(ctx, o.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusClosed, closed.Status)
	require.NotNil(t, detail.Order.PaidAt)
	want := *closed
	want.Status, want.PaidAt, want.ResolvedAt, want.RedemptionCodeID = domain.OrderStatusPaid, detail.Order.PaidAt, detail.Order.PaidAt, code
	require.Equal(t, want, detail.Order, "收款不能改网关快照、单号、金额或失败审计")
	require.Len(t, detail.Actions, 2)
	closeAction.CreatedAt, pay.CreatedAt = detail.Actions[0].CreatedAt, detail.Actions[1].CreatedAt
	require.Equal(t, []domain.OrderAdminAction{closeAction, pay}, detail.Actions)
	require.NoError(t, r.WithTx(ctx, func(tx repository.TxStore) error {
		receipt, err := tx.GetOrderReceipt(ctx, *pay.ReceiptRef)
		require.NoError(t, err)
		require.NotNil(t, receipt)
		require.Equal(t, []domain.OrderAdminAction{pay}, receipt.Actions)
		require.Equal(t, want, receipt.Order)
		return nil
	}))
}

func TestOrderAdminPaidGuardsPG(t *testing.T) {
	r := newPGReposShared(t)
	ctx := t.Context()
	now := time.Date(2026, 8, 1, 1, 2, 3, 0, time.UTC)
	user := pgSubUser(t, r, "sub@example.com", 0)
	plan := pgSubPlan(t, r, "first", 123, 34, 1)
	purchase := pgSubFor(t, user, plan, now)
	purchase.Source, purchase.Status = domain.SubscriptionSourcePurchase, domain.SubscriptionStatusPending
	sub := pgSubInsert(t, r, purchase)
	for _, tc := range []struct {
		name                               string
		subscription, closed, code, accept bool
	}{
		{name: "resolved", code: true},
		{name: "hascode", code: true},
		{name: "paidat", code: true},
		{name: "wrongfrom", code: true},
		{name: "topup", code: true, accept: true},
		{name: "closedsub", subscription: true, closed: true},
		{name: "sub", subscription: true, accept: true},
		{name: "subcode", subscription: true, code: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := pgOrderFor(tc.name, domain.OrderStatusPending)
			if tc.closed {
				in.Status = domain.OrderStatusClosed
			}
			switch tc.name {
			case "resolved":
				in.ResolvedAt = &now
			case "hascode":
				in.RedemptionCodeID = new(int64(66))
			case "paidat":
				in.PaidAt = &now
			}
			var o *domain.Order
			var err error
			if tc.subscription {
				in.Kind, in.UserID, in.SubscriptionID = domain.OrderKindSubscription, user.ID, &sub.ID
				in.CreatedAt, in.CycleIndex, in.Segment = now, new(0), new(0)
				o, err = r.CreateSubscriptionOrder(ctx, in)
			} else {
				o, err = r.CreateOrder(ctx, in)
			}
			require.NoError(t, err)
			err = r.WithTx(ctx, func(tx repository.TxStore) error {
				locked, err := tx.LockAdminOrder(ctx, o.ID)
				require.NoError(t, err)
				if tc.subscription {
					require.Equal(t, o, locked)
				}
				a := domain.OrderAdminAction{OrderID: o.ID, ActorID: 1, Action: "force_pay", Reason: "paid",
					FromStatus: &o.Status, ReceiptRef: new("BANK:" + strings.ToUpper(tc.name))}
				if tc.name == "wrongfrom" {
					a.FromStatus = new(domain.OrderStatusClosed)
				}
				ok, err := tx.ClaimOrderAction(ctx, a)
				require.NoError(t, err)
				require.True(t, ok)
				var code *int64
				if tc.code {
					code = new(o.ID + 100)
				}
				return tx.MarkManualPaid(ctx, o.ID, o.Status, a.Action, code)
			})
			if tc.accept {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, repository.ErrConflict)
			}
			got, err := r.GetAdminOrder(ctx, o.ID)
			require.NoError(t, err)
			if tc.accept {
				require.Equal(t, domain.OrderStatusPaid, got.Order.Status)
				require.NotNil(t, got.Order.ResolvedAt)
				require.Equal(t, tc.code, got.Order.RedemptionCodeID != nil)
				require.Len(t, got.Actions, 1)
			} else {
				require.Empty(t, got.Actions)
				require.Equal(t, o.Status, got.Order.Status)
			}
		})
	}
}
