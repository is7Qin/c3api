// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// 只在被测写点注入故障；真实连接上的事务、约束和回滚都不替换。
type orderFaultStore struct {
	Store
	fault          string
	attempts       int
	numbers, codes []string
	err            error
}

func (s *orderFaultStore) WithTx(ctx context.Context, fn func(repository.TxStore) error) error {
	s.attempts++
	err := s.Store.WithTx(ctx, func(tx repository.TxStore) error {
		return fn(orderFaultTx{tx, s})
	})
	if err == nil && s.fault == "unknown commit" {
		return s.err
	}
	return err
}

type orderFaultTx struct {
	repository.TxStore
	*orderFaultStore
}

func (tx orderFaultTx) InsertManualOrder(ctx context.Context, o *domain.Order) (*domain.Order, error) {
	tx.numbers = append(tx.numbers, o.OutTradeNo)
	if tx.fault == "order number" && tx.attempts == 1 {
		o.OutTradeNo = "taken"
	}
	return tx.TxStore.InsertManualOrder(ctx, o)
}

func (tx orderFaultTx) CreateCodes(ctx context.Context, codes []*domain.RedemptionCode) error {
	tx.codes = append(tx.codes, codes[0].Code)
	if tx.fault == "code" && tx.attempts == 1 {
		codes[0].Code = "taken"
	}
	return tx.TxStore.CreateCodes(ctx, codes)
}

func (tx orderFaultTx) ClaimOrderAction(ctx context.Context, a domain.OrderAdminAction) (bool, error) {
	if tx.fault == "lost claim" {
		return false, nil
	}
	if tx.fault == "claim error" {
		return false, tx.err
	}
	return tx.TxStore.ClaimOrderAction(ctx, a)
}

func (tx orderFaultTx) CreateBalanceLog(ctx context.Context, l *domain.BalanceLog) error {
	if tx.fault == "applier" {
		return repository.ErrConflict
	}
	return tx.TxStore.CreateBalanceLog(ctx, l)
}

func (tx orderFaultTx) CreateUse(ctx context.Context, u *domain.RedemptionUse) error {
	if tx.fault == "use" {
		return repository.ErrConflict
	}
	return tx.TxStore.CreateUse(ctx, u)
}

func (tx orderFaultTx) IncrementUsed(ctx context.Context, id int64) (bool, error) {
	if tx.fault == "exhausted" {
		return false, nil
	}
	return tx.TxStore.IncrementUsed(ctx, id)
}

func (tx orderFaultTx) GetSubscriptionForUpdate(ctx context.Context, id int64) (*domain.Subscription, error) {
	if tx.fault == "missing subscription" {
		return nil, repository.ErrNotFound
	}
	return tx.TxStore.GetSubscriptionForUpdate(ctx, id)
}

func (tx orderFaultTx) InsertCycle(ctx context.Context, cycle *domain.SubscriptionCycle) (int64, bool, error) {
	if tx.fault == "already issued" {
		return 0, false, nil
	}
	return tx.TxStore.InsertCycle(ctx, cycle)
}

func (tx orderFaultTx) MarkManualPaid(ctx context.Context, id int64, from domain.OrderStatus, action string, codeID *int64) error {
	if err := tx.TxStore.MarkManualPaid(ctx, id, from, action, codeID); err != nil {
		return err
	}
	switch tx.fault {
	case "last statement", "cycle last statement":
		return tx.err
	case "locked":
		return &pgconn.PgError{Code: "55P03"}
	case "deadlock":
		if tx.attempts == 1 {
			return &pgconn.PgError{Code: "40P01"}
		}
	}
	return nil
}

func TestOrderAdminRollbackPG(t *testing.T) {
	dbErr := errors.New("synthetic database fault")
	for _, tc := range []struct {
		fault    string
		attempts int
		want     error
	}{
		{"code", 2, nil}, {"order number", 2, nil}, {"deadlock", 2, nil},
		{"applier", 1, ErrConflict}, {"use", 1, ErrConflict}, {"exhausted", 1, ErrConflict},
		{"lost claim", 2, ErrConflict}, // 整笔回滚后短事务查无赢家，不再建单。
		{"claim error", 1, dbErr}, {"last statement", 1, dbErr}, {"cycle last statement", 1, dbErr},
		{"missing subscription", 1, ErrConflict}, {"already issued", 1, ErrConflict},
		{"overflow", 1, &pgconn.PgError{Code: "22003"}}, {"locked", 3, &pgconn.PgError{Code: "55P03"}},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			ctx := t.Context()
			e := newOrderPG(t)
			store := &orderFaultStore{Store: e.repo, fault: tc.fault, err: dbErr}
			e.svc.store = store
			var sub *domain.Subscription
			var o *domain.Order
			var view *AdminOrderView
			switch tc.fault {
			case "order number":
				e.topup(t, "taken")
			case "code":
				require.NoError(t, e.repo.CreateCodes(ctx, []*domain.RedemptionCode{{Code: "taken", Type: domain.RedemptionTypeBalance, Value: 1, MaxUses: 1, Status: domain.RedemptionStatusActive}}))
			case "overflow":
				require.NoError(t, e.repo.UpdateUserBalance(ctx, e.uid, maxInt64))
			case "cycle last statement", "missing subscription", "already issued":
				sub, o = e.purchase(t)
				view = e.detail(t, o.ID)
			}
			before := e.books(t)
			var receipt OrderReceipt
			var err error
			if o != nil {
				receipt, err = e.svc.ForcePayOrder(ctx, e.actor, o.ID, forceInput(o))
			} else {
				receipt, err = e.svc.CreateManualOrder(ctx, e.actor, creditInput(e.uid))
			}
			require.Equal(t, tc.attempts, store.attempts)
			require.EqualValues(t, 1, e.budget.checks.Load())
			if len(store.numbers) > 1 {
				require.NotEqual(t, store.numbers[0], store.numbers[1])
			}
			if len(store.codes) > 1 {
				require.NotEqual(t, store.codes[0], store.codes[1])
			}
			if tc.want == nil {
				require.NoError(t, err)
				require.False(t, receipt.Replayed)
				require.Len(t, store.numbers, 2)
				require.Equal(t, store.numbers[1], receipt.OrderNo)
				before.balance += 1005 * domain.MoneyUnitsPerCent
				before.orders++
				before.paid, before.actions, before.uses, before.logs = 1, 1, 1, 1
				before.codes++
				if tc.fault == "code" {
					require.Len(t, store.codes, 2)
					bait, err := e.repo.GetByCode(ctx, "taken")
					require.NoError(t, err)
					require.Zero(t, bait.UsedCount)
				}
				e.published(t, 1)
			} else {
				if want, ok := tc.want.(*pgconn.PgError); ok {
					var pg *pgconn.PgError
					require.ErrorAs(t, err, &pg)
					require.Equal(t, want.Code, pg.Code)
				} else {
					require.Equal(t, tc.want, err)
				}
				require.Zero(t, receipt)
				if tc.fault == "lost claim" {
					require.Len(t, store.numbers, 1)
				}
				if sub != nil {
					after, err := e.repo.GetSubscription(ctx, sub.ID)
					require.NoError(t, err)
					require.Equal(t, sub, after)
					require.Equal(t, view, e.detail(t, o.ID))
				}
				e.published(t, 0)
			}
			require.Equal(t, before, e.books(t))
		})
	}
}

func TestOrderAdminReceiptLossPG(t *testing.T) {
	for _, fault := range []string{"response lost", "unknown commit"} {
		t.Run(fault, func(t *testing.T) {
			e := newOrderPG(t)
			ctx := t.Context()
			store := &orderFaultStore{Store: e.repo, fault: fault, err: errors.New("commit result unknown")}
			e.svc.store = store
			in := creditInput(e.uid)
			first, err := e.svc.CreateManualOrder(ctx, e.actor, in)
			published := 1
			if fault == "unknown commit" {
				require.Equal(t, store.err, err)
				require.Zero(t, first)
				published = 0
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 1, store.attempts)
			stored, err := e.repo.GetOrderReceipt(ctx, "BANK:TX-123")
			require.NoError(t, err)
			require.NotNil(t, stored)
			e.published(t, published)
			e.svc.store = e.repo
			again, err := e.svc.CreateManualOrder(ctx, e.actor, in)
			require.NoError(t, err)
			require.Equal(t, OrderReceipt{ID: stored.Order.ID, OrderNo: stored.Order.OutTradeNo, Effect: "balance_credited", Replayed: true}, again)
			require.Equal(t, orderBooks{balance: 1005 * domain.MoneyUnitsPerCent, orders: 1, paid: 1, actions: 1, codes: 1, uses: 1, logs: 1}, e.books(t))
			e.published(t, published)
		})
	}
}
