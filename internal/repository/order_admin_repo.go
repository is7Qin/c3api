// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"context"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/domain"
)

// queryRawOrder 只用于至多一行的订单锁读或 RETURNING；缺行语义由调用方决定。
func queryRawOrder(ctx context.Context, drv dialect.Driver, query string, args ...any) (*domain.Order, error) {
	rows := &entsql.Rows{}
	if err := drv.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	o, err := scanSubscriptionOrder(rows)
	if err != nil {
		return nil, err
	}
	return o, rows.Close()
}

// LockAdminOrder 与真实通知锁同一行；等锁后须另起一条语句查收款凭证。
func (r *Repository) LockAdminOrder(ctx context.Context, id int64) (*domain.Order, error) {
	o, err := queryRawOrder(ctx, r.driver, `SELECT `+orderRawColumns+` FROM public.orders WHERE id=$1 FOR UPDATE`, id)
	if err == nil && o == nil {
		return nil, ErrNotFound
	}
	return o, err
}

// GetAdminOrder 一条语句读取订单与至多一次关单、一次收款；业务顺序不依赖时间戳。
func (r *Repository) GetAdminOrder(ctx context.Context, id int64) (*domain.AdminOrder, error) {
	detail, err := r.orderWithActions(ctx, `o.id = $1 ORDER BY (a.action = 'close') DESC`, id)
	if err == nil && detail == nil {
		return nil, ErrNotFound
	}
	return detail, err
}

// GetOrderReceipt 凭证号全站唯一，只返回对应的收款动作；未认领返回 (nil,nil)。
func (r *Repository) GetOrderReceipt(ctx context.Context, ref string) (*domain.AdminOrder, error) {
	return r.orderWithActions(ctx, `a.receipt_ref = $1`, ref)
}

func (r *Repository) orderWithActions(ctx context.Context, where string, arg any) (*domain.AdminOrder, error) {
	const query = `SELECT ` + orderRawColumns + `,
		a.action, a.actor_id, a.from_status, a.reason, a.receipt_ref, a.balance_log_id,
		a.override_used, a.action_at, a.log_at
		FROM public.orders o LEFT JOIN (
			SELECT x.order_id, x.action, x.actor_id, x.from_status, x.reason, x.receipt_ref,
				x.balance_log_id, x.override_used, x.created_at AS action_at, b.created_at AS log_at
			FROM public.order_admin_actions x LEFT JOIN public.balance_logs b ON b.id=x.balance_log_id
		) a ON a.order_id=o.id WHERE `
	rows, err := r.subQuery(ctx, query+where, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var detail *domain.AdminOrder
	for rows.Next() {
		var a domain.OrderAdminAction
		var action, reason *string
		var actorID *int64
		var created *time.Time
		o, err := scanSubscriptionOrder(rows, &action, &actorID, &a.FromStatus, &reason,
			&a.ReceiptRef, &a.BalanceLogID, &a.OverrideUsed, &created, &a.BalanceLogCreatedAt)
		if err != nil {
			return nil, err
		}
		if detail == nil {
			detail = &domain.AdminOrder{Order: *o, Actions: make([]domain.OrderAdminAction, 0, 2)}
		}
		if action != nil { // 其余三列在凭证表同为 NOT NULL。
			a.OrderID, a.Action, a.ActorID, a.Reason, a.CreatedAt = o.ID, *action, *actorID, *reason, created.UTC()
			if a.BalanceLogCreatedAt != nil {
				a.BalanceLogCreatedAt = new(a.BalanceLogCreatedAt.UTC())
			}
			detail.Actions = append(detail.Actions, a)
		}
	}
	return detail, rows.Err()
}

// LockOrderUsers 按 id 升序一次锁定去重后的用户。关单和重放只复核操作者。
func (r *Repository) LockOrderUsers(ctx context.Context, actor domain.FundsActor, beneficiaryID int64) error {
	if actor.UserID <= 0 {
		return ErrFundsForbidden
	}
	rows, err := r.subQuery(ctx, `SELECT id, role, status, token_version FROM public.users
		WHERE id IN ($1, NULLIF($2::bigint, 0)) ORDER BY id FOR UPDATE`, actor.UserID, beneficiaryID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var authorized, found, active bool
	for rows.Next() {
		var id, version int64
		var role domain.Role
		var status domain.UserStatus
		if err := rows.Scan(&id, &role, &status, &version); err != nil {
			return err
		}
		if id == actor.UserID {
			authorized = role == domain.RolePlatformAdmin && status == domain.UserStatusActive && version == actor.TokenVersion
		}
		if id == beneficiaryID {
			found, active = true, status == domain.UserStatusActive
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	switch {
	case !authorized:
		return ErrFundsForbidden
	case beneficiaryID == 0:
		return nil
	case !found:
		return ErrNotFound
	case !active:
		return domain.ErrUserUnavailable
	}
	return nil
}

// InsertManualOrder 只取服务端单号、受益人和整数报价。临时 pending 只能随认领和履约一起提交。
func (r *Repository) InsertManualOrder(ctx context.Context, in *domain.Order) (*domain.Order, error) {
	if in.UserID <= 0 || in.PayMinor <= 0 || in.CreditMilli <= 0 || in.OutTradeNo == "" {
		return nil, ErrInvalidInput
	}
	o, err := queryRawOrder(ctx, r.driver, `INSERT INTO public.orders
		(out_trade_no, user_id, credit_milli, pay_minor, kind, provider, pay_type, account_key,
		 status, currency, rate_micro, created_at, expires_at)
		VALUES ($1, $2, $3, $4, 'topup', 'manual', 'manual', '', 'pending', 'USD', 1000000, now(), now())
		RETURNING `+orderRawColumns, in.OutTradeNo, in.UserID, in.CreditMilli, in.PayMinor)
	if err != nil {
		return nil, subscriptionWriteErr("insert manual order", err)
	}
	if o == nil {
		return nil, domain.ErrInternal
	}
	return o, nil
}

// GetOrderAdjustment 只读不可变流水；用户、来源和有符号金额由服务核对。
func (r *Repository) GetOrderAdjustment(ctx context.Context, id int64) (*domain.BalanceLog, error) {
	rows, err := r.subQuery(ctx, `SELECT id, user_id, amount, balance_after, source, operator_id, note, created_at
		FROM public.balance_logs WHERE id=$1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, ErrNotFound
	}
	var l domain.BalanceLog
	if err := rows.Scan(&l.ID, &l.UserID, &l.Amount, &l.BalanceAfter, &l.Source, &l.OperatorID, &l.Note, &l.CreatedAt); err != nil {
		return nil, err
	}
	l.CreatedAt = l.CreatedAt.UTC()
	return &l, nil
}

// ClaimOrderAction 仅唯一冲突返回 false,nil；调用方必须回滚后再核对赢家。
func (r *Repository) ClaimOrderAction(ctx context.Context, a domain.OrderAdminAction) (bool, error) {
	rows, err := r.subQuery(ctx, `INSERT INTO public.order_admin_actions
		(order_id, action, actor_id, from_status, reason, receipt_ref, balance_log_id, override_used)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING RETURNING order_id`,
		a.OrderID, a.Action, a.ActorID, a.FromStatus, a.Reason, a.ReceiptRef, a.BalanceLogID, a.OverrideUsed)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return false, rows.Err()
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	return true, nil
}

// MarkManualPaid 仅凭本次命令匹配的收款动作迁移。网关证据和失败审计原样保留。
func (r *Repository) MarkManualPaid(ctx context.Context, id int64, from domain.OrderStatus, action string, codeID *int64) error {
	n, err := r.subExec(ctx, `UPDATE public.orders o SET status='paid', paid_at=now(),
		redemption_code_id=$4, resolved_at=CASE WHEN a.action='force_pay' THEN now() END
		FROM public.order_admin_actions a
		WHERE o.id=$1 AND o.status=$2 AND a.order_id=o.id AND a.action=$3
		  AND o.resolved_at IS NULL AND o.paid_at IS NULL AND o.redemption_code_id IS NULL
		  AND (
			(a.action='force_pay' AND a.from_status=o.status AND o.account_key<>''
			 AND o.provider NOT IN ('balance','manual') AND (
				(o.kind='topup' AND o.status IN ('pending','closed') AND $4::bigint > 0)
				OR (o.kind='subscription' AND o.status='pending' AND $4 IS NULL)))
			OR (a.from_status IS NULL AND o.status='pending' AND o.kind='topup'
			 AND o.provider='manual' AND o.pay_type='manual' AND o.account_key='' AND (
				(a.action='manual_credit' AND $4 > 0) OR (a.action='manual_link' AND $4 IS NULL)))
		  )`, id, from, action, codeID)
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}
