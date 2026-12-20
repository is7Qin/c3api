// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
)

func TestSubscriptionRevokedGrant_PG(t *testing.T) {
	for _, tc := range []struct {
		name string
		days int
	}{{"due", -1}, {"future replay", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			svc, r, pub := pgSweepSvc(t)
			p := pgSubPlanRow(t, r, "revoked", domain.PeriodKindDays, 30, 150, 2000)
			u := pgSubUserRow(t, r, "revoked@example.com", 0)
			sub := pgSweepDueSubscription(t, r, u, p, domain.SubscriptionSourcePurchase, true, 2,
				svc.subscriptionNow().AddDate(0, 0, tc.days), p.Allowance)
			revoked, err := svc.RevokeSubscription(ctx, sub.ID, 0)
			require.NoError(t, err)
			out, cycle, err := svc.GrantSubscriptionCycle(ctx, sub.ID, 0)
			require.ErrorIs(t, err, ErrSubscriptionInactive)
			require.Equal(t, IssueOutcomeSkipped, out)
			require.Nil(t, cycle)
			after, err := r.GetSubscription(ctx, sub.ID)
			require.NoError(t, err)
			require.Equal(t, domain.SubscriptionStatusCanceled, after.Status)
			require.NotNil(t, after.CanceledAt)
			require.True(t, after.PeriodEnd.Equal(revoked.PeriodEnd))
			rows, err := r.ListCycles(ctx, sub.ID)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			credits, err := r.ListTempBalances(ctx, inputmodel.ListQuery{Sort: "expires_at"}, u.ID)
			require.NoError(t, err)
			require.Len(t, credits.Rows, 1)
			require.Zero(t, credits.Rows[0].Amount)
			require.Equal(t, []string{domain.SubscriptionEventRevoked}, pgSubEventActions(t, r, sub.ID))
			require.Equal(t, 1, pub.total())
			require.Equal(t, 1, svc.inv.(*invRecorder).total())
		})
	}
}

func TestSubscriptionGrantAfterInsufficient_PG(t *testing.T) {
	ctx := t.Context()
	svc, r, _ := pgSweepSvc(t)
	w := pgSweepWorker(t, svc, r)
	p := pgSubPlanRow(t, r, "grant", domain.PeriodKindDays, 30, 150, 2000)
	u := pgSubUserRow(t, r, "grant@example.com", 0)
	end := svc.subscriptionNow().Truncate(time.Microsecond).AddDate(0, 0, -1)
	sub := pgSweepDueSubscription(t, r, u, p, domain.SubscriptionSourcePurchase, true, 2, end, 1500)
	other := pgSubUserRow(t, r, "other@example.com", 0)
	paid := pgSubSeedOrder(t, r, sub.ID, other.ID, 1, 0, p.Price)
	require.NoError(t, r.MarkOrderPaidNoCode(ctx, paid.ID, "foreign", nil))
	res, err := w.SweepOnce(ctx, end)
	require.NoError(t, err)
	require.EqualValues(t, 1, res.Insufficient)
	pending, err := r.GetPendingOrderForSlot(ctx, sub.ID, u.ID, 1, 0)
	require.NoError(t, err)
	require.NotNil(t, pending)
	foreign := pgSubSeedOrder(t, r, sub.ID, other.ID, 0, 0, p.Price)
	segment := pgSubSeedOrder(t, r, sub.ID, pgSubUserRow(t, r, "segment@example.com", 0).ID, 1, 1, p.Price)

	out, grant, err := svc.GrantSubscriptionCycle(ctx, sub.ID, 0)
	require.NoError(t, err)
	require.Equal(t, IssueOutcomeIssued, out)
	require.NotNil(t, grant)
	require.Equal(t, 1, grant.CycleIndex)
	require.Zero(t, grant.ChargedAmount)
	require.Nil(t, grant.OrderID)
	require.NotNil(t, grant.GrantTempBalanceID)
	out, replay, err := svc.GrantSubscriptionCycle(ctx, sub.ID, 0)
	require.NoError(t, err)
	require.Equal(t, IssueOutcomeAlready, out)
	require.NotNil(t, replay)
	require.Equal(t, grant.ID, replay.ID)
	closed, err := r.GetOrderByID(ctx, pending.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusClosed, closed.Status)
	_, err = svc.CompleteOrder(ctx, subPaidInput(pending))
	require.ErrorIs(t, err, ErrOrderClosed)
	for _, order := range []*domain.Order{foreign, segment} {
		got, err := r.GetOrderByID(ctx, order.ID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderStatusPending, got.Status)
	}
	unchanged, err := r.GetOrderByID(ctx, paid.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, unchanged.Status)
	require.EqualValues(t, 1, pgSweepOrderCount(t, r, sub.ID, domain.OrderStatusPaid))
	require.Empty(t, pgSweepChartLogs(t, r, u.ID))
	require.NoError(t, r.UpdateUserBalance(ctx, u.ID, 1000))
	res, err = w.SweepOnce(ctx, grant.PeriodEnd)
	require.NoError(t, err)
	require.EqualValues(t, 1, res.Renewed)
	res, err = w.SweepOnce(ctx, grant.PeriodEnd)
	require.NoError(t, err)
	require.Zero(t, res.Renewed)
	require.EqualValues(t, 850, pgSweepBalance(t, r, u.ID))
	require.Len(t, pgSweepChartLogs(t, r, u.ID), 1)
	require.EqualValues(t, 2, pgSweepOrderCount(t, r, sub.ID, domain.OrderStatusPaid))
	next, err := r.GetCycle(ctx, sub.ID, 2, 0)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, p.Price, next.ChargedAmount)
	require.NotNil(t, next.OrderID)
}

func TestSubscriptionSkippedGrantStillSwept_PG(t *testing.T) {
	for _, tc := range []struct {
		auto   bool
		reason string
	}{{true, "renewal_lag"}, {false, "period_end"}} {
		t.Run(tc.reason, func(t *testing.T) {
			ctx := t.Context()
			svc, r, _ := pgSweepSvc(t)
			p := pgSubPlanRow(t, r, "skipped", domain.PeriodKindDays, 30, 150, 2000)
			u := pgSubUserRow(t, r, "skip@example.com", 1000)
			now := svc.subscriptionNow().Truncate(time.Microsecond)
			sub := pgSweepDueSubscription(t, r, u, p, domain.SubscriptionSourcePurchase, tc.auto, 2, now.AddDate(0, 0, -32), 1500)
			o := pgSubSeedOrder(t, r, sub.ID, u.ID, 1, 0, p.Price)
			out, cycle, err := svc.GrantSubscriptionCycle(ctx, sub.ID, 0)
			require.NoError(t, err)
			require.Equal(t, IssueOutcomeSkipped, out)
			require.Nil(t, cycle)
			require.Equal(t, []string{domain.SubscriptionEventCycleSkipped}, pgSubEventActions(t, r, sub.ID))
			require.EqualValues(t, 1, pgSweepOrderCount(t, r, sub.ID, domain.OrderStatusPending))
			after, err := r.GetSubscription(ctx, sub.ID)
			require.NoError(t, err)
			require.Equal(t, sub.Status, after.Status)
			res, err := pgSweepWorker(t, svc, r).SweepOnce(ctx, now)
			require.NoError(t, err)
			require.EqualValues(t, 1, res.Expired)
			closed, err := r.GetOrderByID(ctx, o.ID)
			require.NoError(t, err)
			require.Equal(t, domain.OrderStatusClosed, closed.Status)
			require.Equal(t, tc.reason, pgSubEventReason(t, r, sub.ID, domain.SubscriptionEventExpired))
			require.Empty(t, pgSweepChartLogs(t, r, u.ID))
		})
	}
}

func TestSubscriptionCommandRollback_PG(t *testing.T) {
	for _, cmd := range []string{"grant", "checkout"} {
		t.Run(cmd, func(t *testing.T) {
			ctx := t.Context()
			svc, r, pub := pgSubCheckoutSvcWith(t, subTestProvider{name: "subpay"})
			p := pgSubPlanRow(t, r, "rollback", domain.PeriodKindDays, 30, 500_000_000, 250_000_000)
			u := pgSubUserRow(t, r, "rollback@example.com", 0)
			sub := pgSweepDueSubscription(t, r, u, p, domain.SubscriptionSourcePurchase, false, 0,
				svc.subscriptionNow().AddDate(0, 0, -1), 120)
			pgSubSeedOrder(t, r, sub.ID, u.ID, 1, 0, p.Price)
			var err error
			if cmd == "grant" {
				require.NoError(t, pgSubExec(ctx, t, `ALTER TABLE orders ADD CONSTRAINT fail_order_write CHECK (status <> 'closed') NOT VALID`))
				_, _, err = svc.GrantSubscriptionCycle(ctx, sub.ID, 0)
			} else {
				require.NoError(t, pgSubExec(ctx, t, `ALTER TABLE orders ADD CONSTRAINT fail_order_write CHECK (status <> 'pending') NOT VALID`))
				_, err = svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{PlanID: p.ID, PayType: "alipay"})
			}
			require.ErrorContains(t, err, "fail_order_write")
			after, err := r.GetSubscription(ctx, sub.ID)
			require.NoError(t, err)
			require.Equal(t, sub.Status, after.Status)
			require.True(t, sub.PeriodEnd.Equal(after.PeriodEnd))
			rows, err := r.ListCycles(ctx, sub.ID)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Nil(t, rows[0].SettledAt)
			credits, err := r.ListTempBalances(ctx, inputmodel.ListQuery{Sort: "expires_at"}, u.ID)
			require.NoError(t, err)
			require.EqualValues(t, 1, credits.Total)
			require.EqualValues(t, 1, pgSweepOrderCount(t, r, sub.ID, domain.OrderStatusPending))
			require.Empty(t, pgSubEventActions(t, r, sub.ID))
			require.Zero(t, pub.total())
		})
	}
}

func TestSubscriptionCheckoutNaturalExpiry_PG(t *testing.T) {
	for _, tc := range []struct {
		auto   bool
		reason string
	}{{false, "period_end"}, {true, "grace_exhausted"}} {
		t.Run(tc.reason, func(t *testing.T) {
			ctx := t.Context()
			svc, r, pub := pgSubCheckoutSvcWith(t, subTestProvider{name: "subpay"})
			p := pgSubPlanRow(t, r, "checkout", domain.PeriodKindDays, 30, 500_000_000, 250_000_000)
			u := pgSubUserRow(t, r, "checkout@example.com", 0)
			now := svc.subscriptionNow().Truncate(time.Microsecond)
			sub := pgSweepDueSubscription(t, r, u, p, domain.SubscriptionSourcePurchase, tc.auto, 2, now.AddDate(0, 0, -3), 120)
			pgSubSeedOrder(t, r, sub.ID, u.ID, 1, 0, p.Price)
			in := SubscriptionCheckoutInput{PlanID: p.ID, PayType: "alipay"}
			checkout, err := svc.CheckoutSubscription(ctx, u.ID, in)
			require.NoError(t, err)
			require.NotEqual(t, sub.ID, checkout.SubscriptionID)
			require.NotEmpty(t, checkout.PayURL)
			require.EqualValues(t, 1, pgSweepOrderCount(t, r, sub.ID, domain.OrderStatusClosed))
			after, err := r.GetSubscription(ctx, sub.ID)
			require.NoError(t, err)
			require.Equal(t, domain.SubscriptionStatusExpired, after.Status)
			require.Nil(t, after.CanceledAt)
			for _, want := range []int64{1, 0} {
				n, err := r.ReclaimExpiredTempBalances(ctx, 10)
				require.NoError(t, err)
				require.Equal(t, want, n)
			}
			_, err = svc.CheckoutSubscription(ctx, u.ID, in)
			require.ErrorIs(t, err, ErrSubscriptionExists)
			res, err := pgSweepWorker(t, svc, r).SweepOnce(ctx, now)
			require.NoError(t, err)
			require.Zero(t, res.Expired)
			old, err := r.GetCycle(ctx, sub.ID, 0, 0)
			require.NoError(t, err)
			require.NotNil(t, old.SettledAt)
			require.Equal(t, domain.SubscriptionCloseReasonExpire, *old.CloseReason)
			require.EqualValues(t, 120, old.UnusedAmount)
			events, err := r.ListEvents(ctx, sub.ID, 0)
			require.NoError(t, err)
			require.Len(t, events, 1)
			require.Equal(t, domain.SubscriptionActorWorker, events[0].ActorKind)
			require.Equal(t, tc.reason, pgSubEventReason(t, r, sub.ID, domain.SubscriptionEventExpired))
			require.Equal(t, 1, pub.total())
			require.True(t, pub.last().Users)
			require.False(t, pub.last().Keys)
		})
	}
}

func TestSubscriptionCheckoutWaitsForRenewal_PG(t *testing.T) {
	ctx := t.Context()
	svc, r := pgSubCheckoutSvc(t)
	p := pgSubPlanRow(t, r, "delayed", domain.PeriodKindDays, 30, 500_000_000, 250_000_000)
	u := pgSubUserRow(t, r, "delayed@example.com", 2*p.Price)
	end := svc.subscriptionNow().Truncate(time.Microsecond).AddDate(0, 0, -1)
	sub := pgSweepDueSubscription(t, r, u, p, domain.SubscriptionSourcePurchase, true, 0, end, 120)
	in := SubscriptionCheckoutInput{PlanID: p.ID, PayType: "alipay"}
	_, err := svc.CheckoutSubscription(ctx, u.ID, in)
	require.ErrorIs(t, err, ErrSubscriptionExists)
	res, err := pgSweepWorker(t, svc, r).SweepOnce(ctx, end)
	require.NoError(t, err)
	require.EqualValues(t, 1, res.Renewed)
	require.Equal(t, p.Price, pgSweepBalance(t, r, u.ID))
	require.Equal(t, []string{domain.SubscriptionEventRenewed}, pgSubEventActions(t, r, sub.ID))
	_, err = svc.CheckoutSubscription(ctx, u.ID, in)
	require.ErrorIs(t, err, ErrSubscriptionExists)
}

func TestSubscriptionEarlierPaidSlot_PG(t *testing.T) {
	for _, tc := range []struct {
		name        string
		daysOverdue int
	}{
		{"in_grace", 1},
		{"grace_exhausted", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			svc, r := pgSubCheckoutSvc(t)
			p := pgSubPlanRow(t, r, "priority", domain.PeriodKindDays, 30, 500_000_000, 250_000_000)
			u := pgSubUserRow(t, r, "priority@example.com", 2*p.Price)
			now := svc.subscriptionNow().Truncate(time.Microsecond)
			sub := pgSweepDueSubscription(t, r, u, p, domain.SubscriptionSourcePurchase, true, 2, now.AddDate(0, 0, 2), 0)
			first := pgSubSeedOrder(t, r, sub.ID, u.ID, 1, 0, p.Price-1)
			_, err := svc.CompleteOrder(ctx, subPaidInput(first))
			require.NoError(t, err)
			require.Equal(t, []string{domain.SubscriptionEventEarlyPayment}, pgSubEventActions(t, r, sub.ID))
			// 真正提前支付后，分别在宽限内和宽限已尽时让另一张同槽订单到账。
			end := now.AddDate(0, 0, -tc.daysOverdue)
			require.NoError(t, r.UpdateSubscriptionActivation(ctx, sub.ID, sub.PeriodStart, end, domain.SubscriptionStatusActive))
			require.NoError(t, pgSubExec(ctx, t, `UPDATE subscription_cycles SET period_end=$2 WHERE subscription_id=$1`, sub.ID, end))
			_, _, err = svc.GrantSubscriptionCycle(ctx, sub.ID, 0)
			require.ErrorIs(t, err, ErrConflict)
			_, err = svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{PlanID: p.ID, PayType: "alipay"})
			require.ErrorIs(t, err, ErrSubscriptionExists)
			late := pgSubSeedOrder(t, r, sub.ID, u.ID, 1, 0, p.Price)
			for _, replay := range []bool{false, true} {
				already, err := svc.CompleteOrder(ctx, subPaidInput(late))
				require.NoError(t, err)
				require.Equal(t, replay, already)
			}
			require.EqualValues(t, 2, pgSweepOrderCount(t, r, sub.ID, domain.OrderStatusPaid))
			cycles, err := r.ListCycles(ctx, sub.ID)
			require.NoError(t, err)
			require.Len(t, cycles, 1, "后到回调不能抢发提前付款的槽")
			require.Nil(t, cycles[0].SettledAt)
			actions := pgSubEventActions(t, r, sub.ID)
			require.NotContains(t, actions, domain.SubscriptionEventDoublePay)
			if tc.daysOverdue > sub.GraceDays {
				require.Equal(t, "subscription_expired", pgSubEventReason(t, r, sub.ID, domain.SubscriptionEventLatePaymentManual))
			} else {
				require.NotContains(t, actions, domain.SubscriptionEventLatePaymentManual)
			}
			w := pgSweepWorker(t, svc, r)
			for _, renewed := range []int{1, 0} {
				res, err := w.SweepOnce(ctx, now)
				require.NoError(t, err)
				require.EqualValues(t, renewed, res.Renewed)
			}
			actions = pgSubEventActions(t, r, sub.ID)
			require.NotContains(t, actions, domain.SubscriptionEventExpired)
			require.Equal(t, 1, countAction(actions, domain.SubscriptionEventDoublePay))
			detail := pgSubEventDetail(t, r, sub.ID, domain.SubscriptionEventDoublePay)
			require.Equal(t, "duplicate_paid_order", detail["reason"])
			require.EqualValues(t, late.ID, detail["order_id"])
			require.EqualValues(t, late.CreditMilli, detail["charged_units"])
			cycle, err := r.GetCycle(ctx, sub.ID, 1, 0)
			require.NoError(t, err)
			require.NotNil(t, cycle)
			require.NotNil(t, cycle.OrderID)
			require.Equal(t, first.ID, *cycle.OrderID)
			require.Equal(t, first.CreditMilli, cycle.ChargedAmount)
			require.EqualValues(t, 2, pgSweepOrderCount(t, r, sub.ID, domain.OrderStatusPaid))
			require.Equal(t, 2*p.Price, pgSweepBalance(t, r, u.ID))
			require.Empty(t, pgSweepChartLogs(t, r, u.ID))
		})
	}
}

// 宽限比周期长：虽仍在 grace，下一整期已过，B 无法补发，回调仍走原来的跳过和人工处置。
func TestSubscriptionPaidSlotBeyondNextBoundary_PG(t *testing.T) {
	ctx := t.Context()
	svc, r := pgSubCheckoutSvc(t)
	p := pgSubPlanRow(t, r, "lag", domain.PeriodKindDays, 2, 150, 2000)
	u := pgSubUserRow(t, r, "lag@example.com", 0)
	end := svc.subscriptionNow().Truncate(time.Microsecond).AddDate(0, 0, -3)
	sub := pgSweepDueSubscription(t, r, u, p, domain.SubscriptionSourcePurchase, true, 5, end, 0)
	first := pgSubSeedOrder(t, r, sub.ID, u.ID, 1, 0, p.Price-1)
	require.NoError(t, r.MarkOrderPaidNoCode(ctx, first.ID, "earlier", nil))
	late := pgSubSeedOrder(t, r, sub.ID, u.ID, 1, 0, p.Price)
	_, err := svc.CompleteOrder(ctx, subPaidInput(late))
	require.NoError(t, err)
	require.EqualValues(t, 2, pgSweepOrderCount(t, r, sub.ID, domain.OrderStatusPaid))
	require.Equal(t, "period_elapsed", pgSubEventReason(t, r, sub.ID, domain.SubscriptionEventCycleSkipped))
	require.Equal(t, "period_elapsed", pgSubEventReason(t, r, sub.ID, domain.SubscriptionEventLatePaymentManual))
	cycles, err := r.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Len(t, cycles, 1)
	require.NotNil(t, cycles[0].SettledAt)
}

func TestSubscriptionLatePaymentExpiry_PG(t *testing.T) {
	ctx := t.Context()
	svc, r, pub := pgSubCheckoutSvcWith(t, subTestProvider{name: "subpay"})
	p := pgSubPlanRow(t, r, "late", domain.PeriodKindDays, 30, 500_000_000, 250_000_000)
	u := pgSubUserRow(t, r, "late@example.com", 0)
	now := svc.subscriptionNow().Truncate(time.Microsecond)
	sub := pgSweepDueSubscription(t, r, u, p, domain.SubscriptionSourcePurchase, true, 2, now.AddDate(0, 0, -3), 120)
	o := pgSubSeedOrder(t, r, sub.ID, u.ID, 1, 0, p.Price)
	other := pgSubUserRow(t, r, "other@example.com", 0)
	pgSubSeedOrder(t, r, sub.ID, other.ID, 0, 1, p.Price)
	for _, replay := range []bool{false, true} {
		already, err := svc.CompleteOrder(ctx, subPaidInput(o))
		require.NoError(t, err)
		require.Equal(t, replay, already)
	}
	paid, err := r.GetOrderByID(ctx, o.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, paid.Status)
	require.EqualValues(t, 1, pgSweepOrderCount(t, r, sub.ID, domain.OrderStatusClosed))
	res, err := pgSweepWorker(t, svc, r).SweepOnce(ctx, now)
	require.NoError(t, err)
	require.Zero(t, res.Expired)
	require.Zero(t, res.Renewed)
	cycles, err := r.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Len(t, cycles, 1)
	require.NotNil(t, cycles[0].SettledAt)
	require.EqualValues(t, 120, cycles[0].UnusedAmount)
	require.ElementsMatch(t, []string{domain.SubscriptionEventExpired, domain.SubscriptionEventLatePaymentManual}, pgSubEventActions(t, r, sub.ID))
	require.Equal(t, "grace_exhausted", pgSubEventReason(t, r, sub.ID, domain.SubscriptionEventExpired))
	require.Equal(t, "subscription_expired", pgSubEventReason(t, r, sub.ID, domain.SubscriptionEventLatePaymentManual))
	require.Equal(t, 1, pub.total())
}
