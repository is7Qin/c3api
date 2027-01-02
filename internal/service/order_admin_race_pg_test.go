// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// 只拦第一次真实事务。可停在凭证预查后（未锁用户），或首个写者已完成、尚未提交时。
type pausedOrderStore struct {
	Store
	beforeCommit     bool
	entered, release chan struct{}
	attempts         atomic.Int64
}

func (s *pausedOrderStore) pause(ctx context.Context) error {
	close(s.entered)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.release:
		return nil
	}
}

func (s *pausedOrderStore) WithTx(ctx context.Context, fn func(repository.TxStore) error) error {
	if s.attempts.Add(1) != 1 {
		return s.Store.WithTx(ctx, fn)
	}
	return s.Store.WithTx(ctx, func(tx repository.TxStore) error {
		if !s.beforeCommit {
			return fn(pausedReceiptTx{tx, s.pause})
		}
		if err := fn(tx); err != nil {
			return err
		}
		return s.pause(ctx)
	})
}

type pausedReceiptTx struct {
	repository.TxStore
	pause func(context.Context) error
}

func (tx pausedReceiptTx) GetOrderReceipt(ctx context.Context, ref string) (*domain.AdminOrder, error) {
	a, err := tx.TxStore.GetOrderReceipt(ctx, ref)
	if err != nil {
		return nil, err
	}
	return a, tx.pause(ctx)
}

type orderResult struct {
	r   OrderReceipt
	err error
}

func runOrder(f func() (OrderReceipt, error)) <-chan orderResult {
	ch := make(chan orderResult, 1)
	go func() { r, err := f(); ch <- orderResult{r, err} }()
	return ch
}

func awaitOrder(t *testing.T, ch <-chan orderResult) orderResult {
	t.Helper()
	select {
	case out := <-ch:
		return out
	case <-time.After(12 * time.Second):
		t.Fatal("order transaction stalled")
	}
	return orderResult{}
}

func (e *orderPG) pauseFirst(t *testing.T, beforeCommit bool, f func() (OrderReceipt, error)) (*pausedOrderStore, <-chan orderResult) {
	t.Helper()
	p := &pausedOrderStore{Store: e.repo, beforeCommit: beforeCommit, entered: make(chan struct{}), release: make(chan struct{})}
	e.svc.store = p
	out := runOrder(f)
	select {
	case <-p.entered:
	case done := <-out:
		t.Fatalf("left before transaction barrier: %v", done.err)
	case <-time.After(8 * time.Second):
		t.Fatal("order transaction did not reach barrier")
	}
	return p, out
}

func TestOrderAdminLostPrecheckPG(t *testing.T) {
	for _, tc := range []struct {
		name, change string
		winner       bool
		want         error
		attempts     int64
	}{
		{"lost claim", "", true, nil, 3}, {"disabled after winner", "payment", true, nil, 3},
		{"inactive after winner", "inactive", true, nil, 3}, {"deleted after winner", "deleted", true, nil, 3},
		{"different winner", "different", true, ErrConflict, 3}, {"revoked after winner", "revoked", true, ErrForbidden, 3},
		{"closed no winner", "payment", false, ErrUnavailable, 2}, {"missing no winner", "deleted", false, ErrNotFound, 2},
		{"inactive no winner", "inactive", false, ErrConflict, 2}, {"rotated password", "password", false, ErrForbidden, 1},
		{"operator disabled", "operator", false, ErrForbidden, 1}, {"operator demoted", "demoted", false, ErrForbidden, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newOrderPG(t)
			ctx := t.Context()
			in := creditInput(e.uid)
			p, b := e.pauseFirst(t, false, func() (OrderReceipt, error) { return e.svc.CreateManualOrder(ctx, e.actor, in) })
			var first OrderReceipt
			if tc.winner {
				a := in
				if tc.change == "different" {
					a.AmountUSD = "10.06"
				}
				var err error
				first, err = e.svc.CreateManualOrder(ctx, e.actor, a)
				require.NoError(t, err)
				require.False(t, first.Replayed)
			}
			switch tc.change {
			case "payment", "revoked":
				e.disablePayment(t)
			case "inactive":
				e.exec(t, `UPDATE users SET status='disabled' WHERE id=$1`, e.uid)
			case "deleted":
				e.exec(t, `DELETE FROM users WHERE id=$1`, e.uid)
			case "password":
				require.NoError(t, e.repo.UpdateUserPassword(ctx, e.actor.UserID, "rotated"))
			case "operator":
				e.exec(t, `UPDATE users SET status='disabled' WHERE id=$1`, e.actor.UserID)
			}
			if tc.change == "revoked" || tc.change == "demoted" {
				e.exec(t, `UPDATE users SET role='user' WHERE id=$1`, e.actor.UserID)
			}
			before := e.books(t)
			close(p.release)
			second := awaitOrder(t, b)
			require.Equal(t, tc.want, second.err)
			if tc.want == nil {
				first.Replayed = true
				require.Equal(t, first, second.r)
			} else {
				require.Zero(t, second.r)
			}
			require.Equal(t, tc.attempts, p.attempts.Load())
			require.Equal(t, before, e.books(t))
			if tc.winner {
				require.Equal(t, 1, before.paid)
				require.Equal(t, 1, before.uses)
				e.published(t, 1)
			} else {
				require.Zero(t, before)
				e.published(t, 0)
			}
		})
	}
}

func TestOrderAdminCrossOrderClaimPG(t *testing.T) {
	e := newOrderPG(t)
	ctx := t.Context()
	left, right := e.topup(t, "first"), e.topup(t, "second")
	before := e.detail(t, left.ID)
	p, ch := e.pauseFirst(t, false, func() (OrderReceipt, error) {
		return e.svc.ForcePayOrder(ctx, e.actor, left.ID, forceInput(left))
	})
	won, err := e.svc.ForcePayOrder(ctx, e.actor, right.ID, forceInput(right))
	require.NoError(t, err)
	require.Equal(t, right.ID, won.ID)
	close(p.release)
	lost := awaitOrder(t, ch)
	require.Equal(t, ErrConflict, lost.err)
	require.Zero(t, lost.r)
	require.Equal(t, before, e.detail(t, left.ID))
	require.Equal(t, orderBooks{orders: 2, paid: 1, actions: 1, codes: 1, uses: 1, logs: 1, balance: right.CreditMilli}, e.books(t))
	e.published(t, 1)
}

func TestOrderAdminReplayRechecksOperatorPG(t *testing.T) {
	e := newOrderPG(t)
	ctx := t.Context()
	in := creditInput(e.actor.UserID) // 操作者即受益人，只锁一行，仍核对两种资格。
	_, err := e.svc.CreateManualOrder(ctx, e.actor, in)
	require.NoError(t, err)
	require.Equal(t, int64(1005)*domain.MoneyUnitsPerCent, pgSweepBalance(t, e.repo, e.actor.UserID))
	p, ch := e.pauseFirst(t, false, func() (OrderReceipt, error) { return e.svc.CreateManualOrder(ctx, e.actor, in) })
	require.NoError(t, e.repo.UpdateUserPassword(ctx, e.actor.UserID, "rotated"))
	close(p.release)
	require.Equal(t, ErrForbidden, awaitOrder(t, ch).err)
	require.Equal(t, 1, e.books(t).orders)
	e.published(t, 1)
}

// 对每个串行隔离库，仅在真实等待关系已建立后才放开先手，不靠调度或墙钟下注。
func (e *orderPG) waitBlocked(t *testing.T, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	for {
		var blocked int
		require.NoError(t, e.conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid))>0`).Scan(&blocked))
		if blocked == n {
			return
		}
	}
}

type orderQueryProvider struct {
	subTestProvider
	event domain.NotifyEvent
}

func (p orderQueryProvider) Query(context.Context, domain.AccountConfig, string) (domain.NotifyEvent, error) {
	return p.event, nil
}

func TestOrderAdminRacePG(t *testing.T) {
	for _, op := range []string{"callback", "sync paid", "sync unpaid", "resolve", "close", "force", "abandon"} {
		for _, first := range []string{"force first", "other first"} {
			t.Run(op+"/"+first, func(t *testing.T) {
				e := newOrderPG(t)
				ctx := t.Context()
				var o *domain.Order
				if op == "abandon" {
					_, o = e.purchase(t)
				} else {
					o = e.topup(t, "original")
				}
				if op == "sync paid" || op == "sync unpaid" || op == "close" {
					ev := domain.NotifyEvent{Status: domain.NotifyStatusOther, Raw: map[string]string{"query": "new"}}
					if op == "sync paid" {
						ev.Status, ev.PaidMinor, ev.TradeNo = domain.NotifyStatusPaid, o.PayMinor, "T-sub"
					}
					reg, err := domain.NewProviderRegistry([]domain.PaymentProvider{orderQueryProvider{subTestProvider{name: o.Provider}, ev}})
					require.NoError(t, err)
					e.svc.paymentRegistry = reg
					_, err = e.repo.CreatePaymentAccount(ctx, &domain.PaymentAccount{Key: o.AccountKey, Provider: o.Provider, MerchantRef: "merchant-sub", DisplayName: "test", Config: []byte(`{}`), Enabled: true})
					require.NoError(t, err)
				}
				force := func() (OrderReceipt, error) { return e.svc.ForcePayOrder(ctx, e.actor, o.ID, forceInput(o)) }
				var already bool
				var syncResult *SyncResult
				var abandoned int64
				worker := pgSweepWorker(t, e.svc, e.repo)
				other := func() (OrderReceipt, error) {
					var err error
					switch op {
					case "callback":
						already, err = e.svc.CompleteOrder(ctx, subPaidInput(o))
					case "sync paid", "sync unpaid":
						syncResult, err = e.svc.SyncOrder(ctx, o.ID)
					case "resolve":
						_, err = e.svc.ResolveOrder(ctx, o.ID)
					case "close":
						_, err = e.svc.CloseOrder(ctx, o.ID, domain.FundsActor{}, nil)
					case "force":
						return force()
					case "abandon":
						abandoned, err = worker.cleanupAbandoned(ctx, e.uid)
					}
					return OrderReceipt{}, err
				}
				forceFirst := first == "force first"
				a, b := force, other
				if !forceFirst {
					a, b = b, a
				}
				var one, two <-chan orderResult
				if op == "abandon" {
					// 清理 SQL 先锁订阅；在先手已拿齐锁、尚未提交时启动后手。
					p, ch := e.pauseFirst(t, true, a)
					one, two = ch, runOrder(b)
					e.waitBlocked(t, 1)
					close(p.release)
				} else {
					lock, err := pgSweepConn(t).Begin(ctx)
					require.NoError(t, err)
					defer lock.Rollback(ctx)
					_, err = lock.Exec(ctx, `SELECT id FROM orders WHERE id=$1 FOR UPDATE`, o.ID)
					require.NoError(t, err)
					one = runOrder(a)
					e.waitBlocked(t, 1)
					two = runOrder(b)
					e.waitBlocked(t, 2)
					require.NoError(t, lock.Commit(ctx))
				}
				winner, loser := awaitOrder(t, one), awaitOrder(t, two)
				require.NoError(t, winner.err)
				if op == "force" || op == "sync unpaid" || forceFirst && op != "resolve" && op != "close" {
					require.NoError(t, loser.err)
				} else {
					require.ErrorIs(t, loser.err, ErrConflict)
				}
				v := e.detail(t, o.ID)
				switch op {
				case "force":
					require.False(t, winner.r.Replayed)
					winner.r.Replayed = true
					require.Equal(t, winner.r, loser.r)
				case "callback":
					require.Equal(t, forceFirst, already)
				case "sync paid":
					require.Equal(t, forceFirst, syncResult.AlreadyPaid)
					require.Equal(t, !forceFirst, syncResult.Credited)
				case "sync unpaid":
					if forceFirst {
						require.Equal(t, domain.OrderStatusPaid, syncResult.Order.Status)
						require.Equal(t, o.RawNotify, v.Detail.Order.RawNotify)
					} else {
						require.NotEqual(t, o.RawNotify, v.Detail.Order.RawNotify)
					}
				case "abandon":
					if forceFirst {
						require.Zero(t, abandoned)
						require.Equal(t, orderBooks{orders: 1, paid: 1, actions: 1, cycles: 1, grants: 1}, e.books(t))
						e.published(t, 1)
					} else {
						require.EqualValues(t, 1, abandoned)
						require.Equal(t, domain.OrderStatusClosed, v.Detail.Order.Status)
						require.Equal(t, orderBooks{orders: 1, events: 1}, e.books(t))
						e.published(t, 0)
					}
					return
				}
				if !forceFirst && (op == "close" || op == "resolve") {
					require.Equal(t, orderBooks{orders: 1}, e.books(t))
					e.published(t, 0)
					return
				}
				want := orderBooks{orders: 1, paid: 1, actions: 1, codes: 1, uses: 1, logs: 1, balance: o.CreditMilli}
				if !forceFirst && (op == "callback" || op == "sync paid") {
					want.actions = 0
				}
				require.Equal(t, want, e.books(t))
				e.published(t, 1)
			})
		}
	}
}
