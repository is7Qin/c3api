// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

func TestSweepRenewalPage_PG(t *testing.T) {
	end := time.Date(2026, 8, 15, 9, 0, 0, 0, time.UTC)
	start := end.AddDate(0, 0, -30)
	for _, tc := range []struct {
		name                           string
		grace, balance                 int
		paidTail                       bool
		first, second                  SweepResult
		paid, pending, debits, expired int
	}{
		{"zero grace", 0, 1000, false, SweepResult{Renewed: 200}, SweepResult{Renewed: 1}, 201, 0, 201, 0},
		{"retry past a short head", 2, 0, false, SweepResult{Insufficient: 200}, SweepResult{Renewed: 1, Insufficient: 199}, 1, 200, 1, 0},
		{"paid tail at grace exhaustion", 2, 1000, true, SweepResult{Expired: 200}, SweepResult{Renewed: 1}, 1, 0, 0, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			svc, r, pub := pgSweepSvc(t)
			w, db := pgSweepWorker(t, svc, r), pgSweepConn(t)
			plan := pgSubPlanRow(t, r, "batch", domain.PeriodKindDays, 30, 150, 2000)
			// One clone, same due date: exercise the status and id tie-breakers.
			tag, err := db.Exec(ctx, `WITH owners AS (
				INSERT INTO users(id,email,password_hash,balance,created_at,updated_at)
				SELECT i,'batch'||i||'@example.invalid','x',$1,$2,$2 FROM generate_series(1,201) AS i RETURNING id
			), due AS (
				INSERT INTO subscriptions(id,user_id,plan_id,period_kind,period_count,price,allowance,
					grace_days,status,source,started_at,period_start,period_end,anchor_day,auto_renew)
				SELECT id,id,$3,'days',30,150,2000,$4,CASE WHEN $4=0 THEN 'active' ELSE 'grace' END,
					'purchase',$2,$2,$5,$6,true FROM owners RETURNING *
			)
			INSERT INTO subscription_cycles(subscription_id,cycle_index,plan_id,period_kind,period_count,
				price,allowance,grace_days,period_start,period_end)
			SELECT id,0,plan_id,period_kind,period_count,price,allowance,grace_days,period_start,period_end FROM due`,
				tc.balance, start, plan.ID, tc.grace, end, start.Day())
			require.NoError(t, err)
			require.EqualValues(t, 201, tag.RowsAffected())
			now, tail := end, int64(201)
			if tc.paidTail {
				// A stored grace row follows 200 active rows in B, but would sort first in C.
				now, tail = end.AddDate(0, 0, 2), 1
				execSubscriptionContractSQL(t, `UPDATE subscriptions SET status='active' WHERE id>1`)
				o := pgSubSeedOrder(t, r, tail, tail, 1, 0, plan.Price)
				require.NoError(t, r.MarkOrderPaidNoCode(ctx, o.ID, "prepaid", nil))
			}
			first, err := w.SweepOnce(ctx, now)
			require.NoError(t, err)
			require.Equal(t, tc.first, first)
			require.Empty(t, pgSubEventActions(t, r, tail), "C must not take the unscanned tail")
			require.Equal(t, 1, pub.total())
			if tc.balance == 0 {
				require.NoError(t, r.UpdateUserBalance(ctx, tail, 1000))
			}
			second, err := w.SweepOnce(ctx, now.Add(time.Minute))
			require.NoError(t, err)
			require.Equal(t, tc.second, second)
			require.Equal(t, []string{domain.SubscriptionEventRenewed}, pgSubEventActions(t, r, tail))
			require.Equal(t, 2, pub.total())
			var paid, pending, debits, chargedUsers, expired int
			require.NoError(t, db.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM orders o JOIN subscription_cycles c ON c.order_id=o.id
				 WHERE c.cycle_index=1 AND c.charged_amount=150 AND o.status='paid' AND o.credit_milli=150),
				(SELECT count(*) FROM orders WHERE status='pending'),
				(SELECT count(*) FROM balance_logs WHERE source='subscription_charge'),
				(SELECT count(DISTINCT user_id) FROM balance_logs l JOIN users u ON u.id=l.user_id
				 WHERE l.amount=-150 AND l.balance_after=850 AND u.balance=850),
				(SELECT count(*) FROM subscription_events WHERE action='expired' AND detail->>'reason'='grace_exhausted')`).
				Scan(&paid, &pending, &debits, &chargedUsers, &expired))
			t.Logf("first=%+v second=%+v paid cycles=%d pending=%d charges=%d users at 850=%d expired=%d", first, second, paid, pending, debits, chargedUsers, expired)
			require.Equal(t, tc.paid, paid)
			require.Equal(t, tc.pending, pending)
			require.Equal(t, tc.debits, debits)
			require.Equal(t, tc.debits, chargedUsers)
			require.Equal(t, tc.expired, expired)
		})
	}
}

func TestSweepExpiryRechecksRenewalOwnership_PG(t *testing.T) {
	ctx := t.Context()
	svc, r, pub := pgSweepSvc(t)
	now := time.Date(2026, 8, 15, 9, 0, 0, 0, time.UTC)
	plan := pgSubPlanRow(t, r, "ownership", domain.PeriodKindDays, 30, 150, 2000)
	u := pgSubUserRow(t, r, "owner@example.invalid", 1000)
	s := pgSweepDueSubscription(t, r, u, plan, domain.SubscriptionSourcePurchase, false, 0, now, 0)
	other := pgSubUserRow(t, r, "no-cycle@example.invalid", 1000)
	noCycle := pgSweepDueSubscription(t, r, other, plan, domain.SubscriptionSourcePurchase, true, 0, now, 0)
	execSubscriptionContractSQL(t, `DELETE FROM subscription_cycles WHERE subscription_id=$1`, noCycle.ID)
	ids, err := r.ListSweepExpiryIDs(ctx, now, 200)
	require.NoError(t, err)
	require.Equal(t, []int64{s.ID, noCycle.ID}, ids)

	// Another worker sees auto-renew enabled after C's SELECT. Even settled history belongs to B.
	require.NoError(t, r.SetAutoRenew(ctx, s.ID, true))
	execSubscriptionContractSQL(t, `UPDATE subscription_cycles SET settled_at=$1,close_reason='expire'`, now)
	stale := pgSweepWorker(t, svc, r)
	expired, err := stale.expireOne(ctx, ids[0], now)
	require.NoError(t, err)
	require.False(t, expired)
	ids, err = r.ListSweepExpiryIDs(ctx, now, 200)
	require.NoError(t, err)
	require.Equal(t, []int64{noCycle.ID}, ids)
	res, err := pgSweepWorker(t, svc, r).SweepOnce(ctx, now)
	require.NoError(t, err)
	require.Equal(t, SweepResult{Renewed: 1, Expired: 1}, res)
	require.Equal(t, []string{domain.SubscriptionEventExpired}, pgSubEventActions(t, r, noCycle.ID))
	require.Equal(t, []string{domain.SubscriptionEventRenewed}, pgSubEventActions(t, r, s.ID))
	require.Equal(t, 2, pub.total())
}

func TestSweepRenewalUnpayable_PG(t *testing.T) {
	for _, tc := range []struct {
		name  string
		price int64
		grace int
	}{
		{"zero final price", 0, 0}, {"zero pending amount", 150, 0},
		{"zero pending in grace", 150, 2}, {"zero final price in grace", 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			svc, r, _ := pgSweepSvc(t)
			now := time.Date(2026, 8, 15, 9, 0, 0, 0, time.UTC)
			p := pgSubPlanRow(t, r, "unpayable", domain.PeriodKindDays, 30, tc.price, 2000)
			u := pgSubUserRow(t, r, "unpayable@example.invalid", 1000)
			s := pgSweepDueSubscription(t, r, u, p, domain.SubscriptionSourcePurchase, true, tc.grace, now, 500)
			if tc.price > 0 {
				pgSubSeedOrder(t, r, s.ID, u.ID, 1, 0, 0)
			}
			w := pgSweepWorker(t, svc, r)
			out, mail, err := w.renewOne(ctx, s.ID, now)
			require.NoError(t, err)
			require.Nil(t, mail)
			require.EqualValues(t, 1000, pgSweepBalance(t, r, u.ID))
			require.Empty(t, pgSweepChartLogs(t, r, u.ID))
			require.Zero(t, pgSweepOrderCount(t, r, s.ID, domain.OrderStatusPaid))
			old, err := r.GetCycle(ctx, s.ID, 0, 0)
			require.NoError(t, err)
			if tc.grace > 0 {
				require.Equal(t, sweepRenewNone, out)
				require.Nil(t, old.SettledAt)
				require.Empty(t, pgSubEventActions(t, r, s.ID))
				if tc.price > 0 {
					require.EqualValues(t, 1, pgSweepOrderCount(t, r, s.ID, domain.OrderStatusPending))
				}
				return
			}
			require.Equal(t, sweepRenewExpired, out)
			require.NotNil(t, old.SettledAt)
			require.EqualValues(t, 500, old.UnusedAmount)
			require.Zero(t, pgSweepOrderCount(t, r, s.ID, domain.OrderStatusPending))
			require.Equal(t, []string{domain.SubscriptionEventExpired}, pgSubEventActions(t, r, s.ID))
			require.Equal(t, "period_end", pgSubEventReason(t, r, s.ID, domain.SubscriptionEventExpired))
		})
	}
}

// Interleave after a real commit (match == nil) or the specified rollback.
type sweepAfterTx struct {
	*repository.Repository
	match error
	after func()
}

func (s sweepAfterTx) WithTx(ctx context.Context, fn func(repository.TxStore) error) error {
	err := s.Repository.WithTx(ctx, fn)
	if errors.Is(err, s.match) {
		s.after()
	}
	return err
}

func TestSweepInterruptedBatchPublishes_PG(t *testing.T) {
	for _, tc := range []struct {
		action, event string
		want          SweepResult
	}{
		{"activate", domain.SubscriptionEventScheduledActivated, SweepResult{Activated: 1}},
		{"renew", domain.SubscriptionEventExpired, SweepResult{Expired: 1}},
		{"expire", domain.SubscriptionEventExpired, SweepResult{Expired: 1}},
		{"abandon", domain.SubscriptionEventCheckoutAbandoned, SweepResult{Abandoned: 1}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			svc, r, pub := pgSweepSvc(t)
			now := time.Date(2026, 8, 15, 9, 0, 0, 0, time.UTC)
			p := pgSubPlanRow(t, r, "interrupted", domain.PeriodKindDays, 30, 150, 2000)
			var ids [2]int64
			for i, email := range []string{"first@example.invalid", "second@example.invalid"} {
				u := pgSubUserRow(t, r, email, 0)
				if tc.action == "renew" || tc.action == "expire" {
					ids[i] = pgSweepDueSubscription(t, r, u, p, domain.SubscriptionSourcePurchase,
						tc.action == "renew", 1, now.AddDate(0, 0, -2), 0).ID
					continue
				}
				source := domain.SubscriptionSourceAdmin
				if tc.action == "abandon" {
					source = domain.SubscriptionSourcePurchase
				}
				ids[i] = pgSubSeed(t, r, &domain.Subscription{
					UserID: u.ID, PlanID: p.ID, PeriodKind: p.PeriodKind, PeriodCount: p.PeriodCount,
					Price: p.Price, Allowance: p.Allowance, Status: domain.SubscriptionStatusPending, Source: source,
					StartedAt: now, PeriodStart: now, PeriodEnd: now.AddDate(0, 0, 30), AnchorDay: now.Day(),
				}).ID
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			svc.store = sweepAfterTx{r, nil, cancel}
			res, err := pgSweepWorker(t, svc, r).SweepOnce(ctx, now)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, tc.want, res)
			require.Contains(t, pgSubEventActions(t, r, ids[0]), tc.event)
			require.Empty(t, pgSubEventActions(t, r, ids[1]))
			require.Equal(t, 1, pub.total())
			require.True(t, pub.last().Users && pub.last().Keys)
			require.False(t, pub.cancelled)
			require.Equal(t, 1, svc.inv.(*invRecorder).countKind("keys"))
		})
	}
}

func TestSweepRenewalSlotConflict_PG(t *testing.T) {
	for _, tc := range []struct {
		name, change string
	}{
		{"still blocked", ""},
		{"new period", `UPDATE subscriptions SET period_end=period_end-interval '1 minute'`},
		{"new slot", `UPDATE subscription_cycles SET cycle_index=1; UPDATE orders SET cycle_index=2 WHERE status='pending'`},
		{"no blocker", `UPDATE orders SET status='closed' WHERE status='pending'`},
		{"payable", `UPDATE orders SET user_id=(SELECT user_id FROM subscriptions) WHERE status='pending'`},
		{"paid", `UPDATE orders SET cycle_index=1 WHERE status='paid'`},
		{"grace", `UPDATE subscriptions SET grace_days=3`},
		{"lag", `UPDATE subscriptions SET period_count=1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			svc, r, pub := pgSweepSvc(t)
			now := time.Date(2026, 8, 15, 9, 0, 0, 0, time.UTC)
			p := pgSubPlanRow(t, r, "collision", domain.PeriodKindDays, 30, 150, 2000)
			u := pgSubUserRow(t, r, "due@example.invalid", 1000)
			other := pgSubUserRow(t, r, "other@example.invalid", 1000)
			s := pgSweepDueSubscription(t, r, u, p, domain.SubscriptionSourcePurchase, true, 0, now.AddDate(0, 0, -2), 500)
			prev := pgSubSeedOrder(t, r, s.ID, u.ID, 0, 0, p.Price)
			require.NoError(t, r.MarkOrderPaidNoCode(ctx, prev.ID, "prior", nil))
			pgSubSeedOrder(t, r, s.ID, other.ID, 1, 0, p.Price)
			rolledBack := false
			svc.store = sweepAfterTx{r, errPendingSlotConflict, func() {
				rolledBack = true
				if tc.change != "" {
					execSubscriptionContractSQL(t, tc.change)
				}
			}}
			w := pgSweepWorker(t, svc, r)
			res, err := w.SweepOnce(ctx, now)
			require.NoError(t, err)
			require.True(t, rolledBack)
			require.EqualValues(t, 1000, pgSweepBalance(t, r, u.ID))
			require.Empty(t, pgSweepChartLogs(t, r, u.ID))
			require.EqualValues(t, 1, pgSweepOrderCount(t, r, s.ID, domain.OrderStatusPaid))
			if tc.change != "" {
				require.Equal(t, SweepResult{}, res)
				require.Zero(t, pub.total())
				require.Empty(t, pgSubEventActions(t, r, s.ID))
				return
			}
			require.Equal(t, SweepResult{Expired: 1}, res)
			require.EqualValues(t, 1, pgSweepOrderCount(t, r, s.ID, domain.OrderStatusClosed))
			require.Equal(t, []string{domain.SubscriptionEventExpired}, pgSubEventActions(t, r, s.ID))
			current, err := r.GetSubscription(ctx, s.ID)
			require.NoError(t, err)
			require.Equal(t, domain.SubscriptionStatusExpired, current.Status)
			require.Nil(t, current.CanceledAt)
			replay, err := w.SweepOnce(ctx, now)
			require.NoError(t, err)
			require.Equal(t, SweepResult{}, replay)
			require.Equal(t, 1, pub.total())
		})
	}
}

func TestSweepRenewalBlockerAtomicity_PG(t *testing.T) {
	svc, r, pub := pgSweepSvc(t)
	w, db := pgSweepWorker(t, svc, r), pgSweepConn(t)
	now := time.Date(2026, 8, 15, 9, 0, 0, 0, time.UTC)
	p := pgSubPlanRow(t, r, "lock", domain.PeriodKindDays, 30, 150, 2000)
	u := pgSubUserRow(t, r, "owner@example.invalid", 1000)
	other := pgSubUserRow(t, r, "other@example.invalid", 1000)
	s := pgSweepDueSubscription(t, r, u, p, domain.SubscriptionSourcePurchase, true, 0, now, 500)
	o := pgSubSeedOrder(t, r, s.ID, other.ID, 1, 0, p.Price)

	// The callback already owns the order when B re-locks the subscription: defer, never wait.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := db.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(context.Background())
	svc.store = sweepAfterTx{r, errPendingSlotConflict, func() {
		_, err := tx.Exec(ctx, `SELECT id FROM orders WHERE id=$1 FOR UPDATE`, o.ID)
		require.NoError(t, err)
	}}
	res, err := w.SweepOnce(ctx, now)
	require.NoError(t, err)
	require.Equal(t, SweepResult{}, res)
	require.Zero(t, pub.total())
	require.NoError(t, tx.Rollback(ctx))

	// B wins the recheck: a concurrent pending-only close must not win too.
	svc.store = r
	var attempted, closed bool
	svc.testBeforeCycleLock = func(ctx context.Context) {
		attempted = true
		tag, err := db.Exec(ctx, `UPDATE orders SET status='closed' WHERE id IN
			(SELECT id FROM orders WHERE id=$1 AND status='pending' FOR UPDATE SKIP LOCKED)`, o.ID)
		require.NoError(t, err)
		closed = tag.RowsAffected() != 0
	}
	res, err = w.SweepOnce(ctx, now)
	require.NoError(t, err)
	require.True(t, attempted)
	require.False(t, closed)
	require.Equal(t, SweepResult{Expired: 1}, res)
	require.EqualValues(t, 1, pgSweepOrderCount(t, r, s.ID, domain.OrderStatusClosed))
	require.Equal(t, 1, pub.total())
}

func TestSweepRenewalRollback_PG(t *testing.T) {
	ctx := t.Context()
	svc, r, pub := pgSweepSvc(t)
	now := time.Date(2026, 8, 15, 9, 0, 0, 0, time.UTC)
	p := pgSubPlanRow(t, r, "blocked", domain.PeriodKindDays, 30, 150, 2000)
	u := pgSubUserRow(t, r, "blocked@example.invalid", 1000)
	s := pgSweepDueSubscription(t, r, u, p, domain.SubscriptionSourcePurchase, true, 0, now, 500)
	w := pgSweepWorker(t, svc, r)
	pgSubSeedOrder(t, r, s.ID, u.ID, 2, 0, p.Price)
	res, err := w.SweepOnce(ctx, now)
	require.NoError(t, err)
	require.Equal(t, SweepResult{}, res, "an unrelated per-user conflict is not expiry")
	require.EqualValues(t, 1, pgSweepOrderCount(t, r, s.ID, domain.OrderStatusPending))
	require.NoError(t, r.ClosePendingSubscriptionOrders(ctx, s.ID, 2, 0))

	// Even a foreign blocker cannot authorize expiry on a different unique violation.
	other := pgSubUserRow(t, r, "other@example.invalid", 1000)
	pgSubSeedOrder(t, r, s.ID, other.ID, 1, 0, p.Price)
	execSubscriptionContractSQL(t, `ALTER INDEX orders_one_pending_segment RENAME TO unrelated_unique`)
	res, err = w.SweepOnce(ctx, now)
	require.NoError(t, err)
	require.Equal(t, SweepResult{}, res)
	require.NoError(t, r.ClosePendingSubscriptionOrders(ctx, s.ID, 1, 0))

	// Fail on plan read, order insert, then after debit/issue. C must never substitute a decision.
	for _, fault := range []struct{ state, setup, undo string }{
		{"42703", `ALTER TABLE subscription_plans RENAME COLUMN description TO unavailable`,
			`ALTER TABLE subscription_plans RENAME COLUMN unavailable TO description`},
		{"23503", `ALTER TABLE orders ADD CONSTRAINT slot_fk FOREIGN KEY (subscription_id) REFERENCES subscription_events(id) NOT VALID`,
			`ALTER TABLE orders DROP CONSTRAINT slot_fk`},
		{"23514", `ALTER TABLE subscription_events ADD CONSTRAINT no_renew CHECK (action <> 'renewed')`,
			`ALTER TABLE subscription_events DROP CONSTRAINT no_renew`},
	} {
		execSubscriptionContractSQL(t, fault.setup)
		res, err = w.SweepOnce(ctx, now)
		var sqlErr interface{ SQLState() string }
		require.ErrorAs(t, err, &sqlErr, fault.setup)
		require.Equal(t, fault.state, sqlErr.SQLState())
		require.Equal(t, SweepResult{Failures: 1}, res)
		require.Zero(t, pub.total())
		require.Empty(t, pgSubEventActions(t, r, s.ID))
		require.EqualValues(t, 1000, pgSweepBalance(t, r, u.ID))
		require.Empty(t, pgSweepChartLogs(t, r, u.ID))
		cycles, err := r.ListCycles(ctx, s.ID)
		require.NoError(t, err)
		require.Len(t, cycles, 1)
		require.Nil(t, cycles[0].SettledAt)
		execSubscriptionContractSQL(t, fault.undo)
	}
	res, err = w.SweepOnce(ctx, now)
	require.NoError(t, err)
	require.Equal(t, SweepResult{Renewed: 1}, res)
	require.EqualValues(t, 850, pgSweepBalance(t, r, u.ID))
	require.Len(t, pgSweepChartLogs(t, r, u.ID), 1)
	require.EqualValues(t, 1, pgSweepOrderCount(t, r, s.ID, domain.OrderStatusPaid))
	require.Equal(t, 1, pub.total())
}
