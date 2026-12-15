// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// subscription_order_repo.go 是 `orders` 上**订阅四列**（`kind` / `subscription_id` /
// `cycle_index` / `segment`，迁移 0023 §⑤）的 raw 读写面（任务 spec §4.2）。
//
// # 为什么必须是 raw SQL（而不是走 OrderRepo 的 ent 构建器）
//
// 四列是手写迁移加的，ent schema **没有**它们（加 ent 列会重写冻结的
// `0001_baseline` ⇒ checksum 漂移）。因此：
//   - `OrderRepo.CreateOrder`（ent）写进去的行，`kind` 取列 DEFAULT `'topup'`；
//     它**无法**写 `subscription_id/cycle_index/segment`；
//   - `OrderRepo.GetOrderByID`/`ListOrders`（`toDomainOrder`）读回来的
//     `domain.Order.Kind/SubscriptionID/CycleIndex/Segment` **恒为零值**。
//
// 结论（D2b/F 的交接约束）：任何要按 `kind` 分支、或要按槽号定位订单的路径，
// 都必须走本文件的 `SubscriptionOrderMeta`，不得相信 ent 读出的四个字段。
//
// # 订阅单的两类写入
//
//  1. **用户 checkout 单**：`status='pending'`，`provider/account_key/currency/
//     rate_micro/pay_minor` 全部来自 `resolveChannel` 的选路快照（与充值单同一份
//     报价算式），`credit_milli = plan.price`（**不入账余额**，它是"买了什么"的载体）；
//  2. **升级内部单**：`status='paid'`（余额支付是同步的，没有回调），
//     `provider='balance'`、`currency='USD'`、`rate_micro=1_000_000`、`pay_type='balance'`、
//     `account_key=''`、`pay_minor=charged/domain.MoneyUnitsPerCent`。它的存在意义是
//     §12 的**现金流唯一口径**：`Σ orders(kind='subscription', status='paid').credit_milli`
//     ——升级的实收必须进 orders，否则报表要开第二套口径。
//
// # 为什么 `MarkOrderPaidNoCode` 不能用既有的 `MarkOrderPaid`
//
// `MarkOrderPaid` 走 ent 的 `SetRedemptionCodeID(codeID)`；订阅单没有兑换码，
// 传 0 会与 `orders_redemption_code_id_key`（id 列上的 UNIQUE，含 0）冲突 ⇒
// 第二张订阅单永远写不进 paid（网关无限重试）。所以订阅履约用的是 raw SQL：
// 置 `status='paid'` 且**显式** `redemption_code_id = NULL`。

import (
	"context"
	"fmt"

	"github.com/is7qin/c3api/internal/domain"
)

// orderRawColumns 是订阅侧订单读取的列清单（比 ent 多出 0023 的四列）。
// 与 `scanSubscriptionOrder` 逐列对应。
const orderRawColumns = `id, out_trade_no, user_id, provider, account_key, status,
	credit_milli, pay_minor, currency, rate_micro, pay_type, trade_no, redemption_code_id,
	raw_notify, fail_reason, fail_count, last_notify_at, resolved_at, created_at, paid_at,
	expires_at, kind, subscription_id, cycle_index, segment`

// scanSubscriptionOrder 按 orderRawColumns 的列序扫描一行到 `domain.Order`
// （含 ent 读不到的四个订阅列）。
func scanSubscriptionOrder(rows rowScanner) (*domain.Order, error) {
	var (
		o        domain.Order
		provider string
		status   string
	)
	err := rows.Scan(&o.ID, &o.OutTradeNo, &o.UserID, &provider, &o.AccountKey, &status,
		&o.CreditMilli, &o.PayMinor, &o.Currency, &o.RateMicro, &o.PayType, &o.TradeNo,
		&o.RedemptionCodeID, &o.RawNotify, &o.FailReason, &o.FailCount, &o.LastNotifyAt,
		&o.ResolvedAt, &o.CreatedAt, &o.PaidAt, &o.ExpiresAt, &o.Kind, &o.SubscriptionID,
		&o.CycleIndex, &o.Segment)
	if err != nil {
		return nil, err
	}
	o.Provider = domain.ProviderName(provider)
	o.Status = domain.OrderStatus(status)
	o.CreatedAt = o.CreatedAt.UTC()
	o.ExpiresAt = o.ExpiresAt.UTC()
	if o.PaidAt != nil {
		at := o.PaidAt.UTC()
		o.PaidAt = &at
	}
	if o.LastNotifyAt != nil {
		at := o.LastNotifyAt.UTC()
		o.LastNotifyAt = &at
	}
	if o.ResolvedAt != nil {
		at := o.ResolvedAt.UTC()
		o.ResolvedAt = &at
	}
	return &o, nil
}

// CreateSubscriptionOrder 插入一张订阅单（checkout 单或升级内部单），返回完整行。
//
// 校验：`Kind` 必须是 `topup|subscription`（DB 有 CHECK，这里先给 400 而不是 23514）；
// `SubscriptionID` 必须非空（订阅单的存在意义就是绑定订阅行；空值只可能是接线错误）。
func (r *Repository) CreateSubscriptionOrder(ctx context.Context, o *domain.Order) (*domain.Order, error) {
	if o.Kind != domain.OrderKindSubscription {
		return nil, fmt.Errorf("%w: subscription order kind=%q", ErrInvalidInput, o.Kind)
	}
	if o.SubscriptionID == nil || *o.SubscriptionID <= 0 {
		return nil, fmt.Errorf("%w: subscription order requires subscription_id", ErrInvalidInput)
	}
	rows, err := r.subQuery(ctx,
		`INSERT INTO public.orders
			(out_trade_no, user_id, provider, account_key, status, credit_milli, pay_minor,
			 currency, rate_micro, pay_type, trade_no, redemption_code_id, raw_notify,
			 fail_reason, fail_count, last_notify_at, resolved_at, created_at, paid_at,
			 expires_at, kind, subscription_id, cycle_index, segment)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16,
			 $17, $18, $19, $20, $21, $22, $23, $24)
		 RETURNING `+orderRawColumns,
		o.OutTradeNo, o.UserID, string(o.Provider), o.AccountKey, string(o.Status),
		o.CreditMilli, o.PayMinor, o.Currency, o.RateMicro, o.PayType, o.TradeNo,
		o.RedemptionCodeID, o.RawNotify, o.FailReason, o.FailCount, o.LastNotifyAt,
		o.ResolvedAt, o.CreatedAt.UTC(), o.PaidAt, o.ExpiresAt.UTC(),
		o.Kind, o.SubscriptionID, o.CycleIndex, o.Segment)
	if err != nil {
		return nil, subscriptionWriteErr(fmt.Sprintf("create subscription order %q", o.OutTradeNo), err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, subscriptionWriteErr("create subscription order", err)
		}
		return nil, fmt.Errorf("%w: create subscription order returned no row", domain.ErrInternal)
	}
	return scanSubscriptionOrder(rows)
}

// SubscriptionOrderMeta 读订单的四列 raw 投影（同事务版供履约分支，非事务版供
// 管理面/报表）。缺失 → ErrNotFound。
//
// 这是**唯一**能安全读到 `kind` 的入口——`OrderRepo.GetOrderByID` 返回的
// `domain.Order.Kind` 恒为空串（ent 不认识该列）。
func (r *Repository) SubscriptionOrderMeta(ctx context.Context, orderID int64) (*domain.SubscriptionOrderMeta, error) {
	rows, err := r.subQuery(ctx,
		`SELECT id, kind, subscription_id, cycle_index, segment
		 FROM public.orders WHERE id = $1`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: order id=%d", ErrNotFound, orderID)
	}
	var m domain.SubscriptionOrderMeta
	if err := rows.Scan(&m.OrderID, &m.Kind, &m.SubscriptionID, &m.CycleIndex, &m.Segment); err != nil {
		return nil, err
	}
	return &m, nil
}

// MarkOrderPaidNoCode 把订阅单置 paid 并**显式**绑 NULL 兑换码（见文件头）。
// 条件迁移 `WHERE status='pending'`，命中 0 行 → ErrConflict（与既有
// `MarkOrderPaid` 同一判据：主判据是行锁 + 状态 switch，条件更新是纵深防御）。
func (r *Repository) MarkOrderPaidNoCode(ctx context.Context, id int64, tradeNo string, rawNotify *string) error {
	n, err := r.subExec(ctx,
		`UPDATE public.orders SET
			status = 'paid', redemption_code_id = NULL, trade_no = $2, paid_at = now(),
			raw_notify = COALESCE($3::text, raw_notify)
		 WHERE id = $1 AND status = 'pending'`, id, tradeNo, rawNotify)
	if err != nil {
		return subscriptionWriteErr(fmt.Sprintf("mark order paid (no code) id=%d", id), err)
	}
	if n == 0 {
		return fmt.Errorf("%w: order id=%d is not pending", ErrConflict, id)
	}
	return nil
}

// BackfillOrderSubscription 回填 `orders.subscription_id`（仅当仍为 NULL：
// 履约重放不会把已绑定的订单改指到别的订阅行）。
func (r *Repository) BackfillOrderSubscription(ctx context.Context, orderID, subID int64) error {
	if _, err := r.subExec(ctx,
		`UPDATE public.orders SET subscription_id = $2
		 WHERE id = $1 AND subscription_id IS NULL`, orderID, subID); err != nil {
		return subscriptionWriteErr(fmt.Sprintf("backfill order subscription id=%d", orderID), err)
	}
	return nil
}

// GetPendingOrderBySubscription 某订阅当前**未决**的订阅单（新单在前，最多一行）；
// 没有 → (nil, nil)。
//
// 谓词**只有** `subscription_id + kind='subscription' + status='pending'`：本方法不过滤
// `expires_at`（"是否还有效"是调用方的时间判据——`expires_at` 与 `now()` 的比较在
// 调用方做，或直接用 `CancelAbandonedPurchasePendings` 的单语句清理口径）。
// 名字里的 "pending" 指的是 `orders.status`，不是"未过期"。
func (r *Repository) GetPendingOrderBySubscription(ctx context.Context, subID int64) (*domain.Order, error) {
	rows, err := r.subQuery(ctx,
		`SELECT `+orderRawColumns+` FROM public.orders
		 WHERE subscription_id = $1 AND kind = 'subscription' AND status = 'pending'
		 ORDER BY id DESC LIMIT 1`, subID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, nil // nolint:nilnil // 「没有未决订阅单」是正常状态（弃单清理据此判定）
	}
	return scanSubscriptionOrder(rows)
}

// --- sweep 的同槽订单读取（spec subscription-sweep §4.1） ---

// subscriptionSlotOrderSQL 读同一 `(subscription_id, cycle_index, segment)` 上某个状态的
// 订单，`ORDER BY id` 取**最早**一张（`LIMIT 1`）。
//
// 为什么只取一张、且取最早：同槽同段的多张单只可能来自历史/并发异常（0024 之前没有
// `(subscription_id, cycle_index, segment) WHERE status='pending'` 的部分唯一）。取最早
// 一张让「补发/扣款」有确定答案，其余单留给 `double_pay` 审计（设计 §9 的幂等清单）——
// 不要在这里自作主张地合并金额（那会把两张单的实收算到一张周期行上）。
const subscriptionSlotOrderSQL = `SELECT ` + orderRawColumns + ` FROM public.orders
 WHERE subscription_id = $1 AND cycle_index = $2 AND segment = $3
   AND kind = 'subscription' AND status = $4
 ORDER BY id LIMIT 1`

// orderForSlot 同槽同段某状态的最早一张订单（没有 → (nil, nil)）。
func (r *Repository) orderForSlot(ctx context.Context, subID int64, cycle, segment int, status domain.OrderStatus) (*domain.Order, error) {
	rows, err := r.subQuery(ctx, subscriptionSlotOrderSQL, subID, cycle, segment, string(status))
	if err != nil {
		return nil, fmt.Errorf("read %s order for subscription %d slot %d/%d: %w",
			status, subID, cycle, segment, err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, nil // nolint:nilnil // 「该槽没有这种单」是正常状态（sweep 据此分支）
	}
	return scanSubscriptionOrder(rows)
}

// GetPendingOrderForSlot 同槽同段的**未决**订阅单（最早一张；没有 → (nil, nil)）。
//
// sweep 的续费分支用它实现「先复用后新建」：复用时不重算价格、以订单金额为准扣款
// （否则订单价与实收分叉，F11）。
func (r *Repository) GetPendingOrderForSlot(ctx context.Context, subID int64, cycle, segment int) (*domain.Order, error) {
	return r.orderForSlot(ctx, subID, cycle, segment, domain.OrderStatusPending)
}

// GetPaidOrderForSlot 同槽同段的**已付**订阅单（最早一张；没有 → (nil, nil)）。
//
// 已付未发放的续费单是「钱已到账、发放被停在边界上」的形态（设计 §9：提前付款只置
// paid，发放交给边界 sweep）。sweep 见到它必须**无条件补发**（不扣款、不建单）。
func (r *Repository) GetPaidOrderForSlot(ctx context.Context, subID int64, cycle, segment int) (*domain.Order, error) {
	return r.orderForSlot(ctx, subID, cycle, segment, domain.OrderStatusPaid)
}
