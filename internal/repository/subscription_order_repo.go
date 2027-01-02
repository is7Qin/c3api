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
// 都必须走 `SubscriptionOrderMeta` 或 `orderRawColumns` 整行投影，不得相信 ent 读出的四个字段。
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

	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/domain"
)

// orderRawColumns 是订阅与管理操作共用的订单列清单（比 ent 多出 0023 的四列）。
// 与 `scanSubscriptionOrder` 逐列对应。
const orderRawColumns = `id, out_trade_no, user_id, provider, account_key, status,
	credit_milli, pay_minor, currency, rate_micro, pay_type, trade_no, redemption_code_id,
	raw_notify, fail_reason, fail_count, last_notify_at, resolved_at, created_at, paid_at,
	expires_at, kind, subscription_id, cycle_index, segment, checkout_expires_at`

// scanSubscriptionOrder 按 orderRawColumns 的列序扫描一行到 `domain.Order`
// （含 ent 读不到的四个订阅列）。
func scanSubscriptionOrder(rows rowScanner, extra ...any) (*domain.Order, error) {
	var (
		o        domain.Order
		provider string
		status   string
	)
	dest := []any{&o.ID, &o.OutTradeNo, &o.UserID, &provider, &o.AccountKey, &status,
		&o.CreditMilli, &o.PayMinor, &o.Currency, &o.RateMicro, &o.PayType, &o.TradeNo,
		&o.RedemptionCodeID, &o.RawNotify, &o.FailReason, &o.FailCount, &o.LastNotifyAt,
		&o.ResolvedAt, &o.CreatedAt, &o.PaidAt, &o.ExpiresAt, &o.Kind, &o.SubscriptionID,
		&o.CycleIndex, &o.Segment, &o.CheckoutExpiresAt}
	if err := rows.Scan(append(dest, extra...)...); err != nil {
		return nil, err
	}
	o.Provider = domain.ProviderName(provider)
	o.Status = domain.OrderStatus(status)
	o.CreatedAt = o.CreatedAt.UTC()
	o.ExpiresAt = o.ExpiresAt.UTC()
	if o.CheckoutExpiresAt != nil {
		at := o.CheckoutExpiresAt.UTC()
		o.CheckoutExpiresAt = &at
	}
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
// 已有整行 raw 投影时无需再读；`OrderRepo.GetOrderByID` 的 `Kind` 恒为空串。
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

// --- sweep 的同槽订单读取（spec subscription-sweep §4.1；评审 B 的 M2 / Low 2） ---
//
// 同槽同段（`subscription_id + cycle_index + segment`）的订单读面有**两个**入口，
// 语义刻意不同：
//
//   - `ListPaidOrdersForSlot`：**不按用户过滤**，返回**全部**已付单（`ORDER BY id`）。
//     调用方（sweep）自己挑「属于本订阅用户的最早一张」发放，其余写审计（同用户多余
//     ⇒ `double_pay`、跨用户 ⇒ `late_payment_manual(user_mismatch)`）。为什么不下推到
//     SQL：发放决策必须看得见「别人的单」——否则 A 的订阅挂着一张更早的跨用户脏单时，
//     本用户那张已付单会被永久挡住（每 tick 只写 user_mismatch、一分钱也发不出去）。
//   - `GetPendingOrderForSlot`：**按用户过滤**（`AND user_id = $4`）。未决单是「谁在
//     付款」的载体，只能复用**本用户**的单；别人的未决单不构成对本次扣款的授权。
//     复用而非重建保证「订单价 = 实收价」（F11）。
//
// # 索引现状（0024 之后）
//
// 0024 之前 `orders` 只有 `(user_id, id)` / `(status, created_at)` / `(account_key, id)`
// 等索引，**没有** `subscription_id` ⇒ 下面两条查询各自是一次 `orders` 顺序扫描
// （sweep 一轮最多 A 200 + B 200 个订阅 ⇒ `O(订阅数 × orders)`）。0024 的
// `orders_subscription_slot (subscription_id, cycle_index, segment, status) WHERE
// subscription_id IS NOT NULL` 是它们的载体；**部分**唯一
// `orders_one_pending_segment (subscription_id, cycle_index, segment) WHERE
// subscription_id IS NOT NULL AND status='pending'` 把「同槽双 pending 单」从
// 「锁订阅行 + 事务内查重」升级成 **DB 约束**（`orders_one_pending_subscription_per_user`
// 再兜住「一人一未决订阅单」）。
// ⚠ 由此**同槽不可能再有第二张 pending 单** ⇒ 建单路径的 23505 是可预期失败
// （sweep 侧 Warn），测试也不能再用正常写路径造那种状态。
const (
	// subscriptionPaidOrdersForSlotSQL 同槽同段的**全部**已付订阅单（最早在前）。
	subscriptionPaidOrdersForSlotSQL = `SELECT ` + orderRawColumns + ` FROM public.orders
	 WHERE subscription_id = $1 AND cycle_index = $2 AND segment = $3
	   AND kind = 'subscription' AND status = 'paid'
	 ORDER BY id`

	subscriptionPendingSlot = ` FROM public.orders
	 WHERE subscription_id = $1 AND cycle_index = $2 AND segment = $3
	   AND kind = 'subscription' AND status = 'pending'`

	// subscriptionPendingOrderForSlotSQL 同槽同段**属于该用户**的最早一张未决订阅单。
	subscriptionPendingOrderForSlotSQL = `SELECT ` + orderRawColumns + subscriptionPendingSlot + `
	   AND user_id = $4 ORDER BY id LIMIT 1`

	// subscriptionClosePendingOrdersSQL 终止收口时关闭该订阅的未决订阅单。
	//
	// 谓词是「同订阅 + `kind='subscription'` + `status='pending'`」，槽位/段位是**可选**
	// 收窄（`-1` = 全槽，见下面的哨兵约定）：
	//   - 不按用户过滤——终止是订阅级事实，同槽里**任何**未决单都不该再被支付
	//     （跨用户脏单本来也发不出去，留着只会让「待支付」永远挂在两个用户的列表里）；
	//   - 条件 `status='pending'` 就是幂等闸门：重放/并发下命中 0 行不是错误
	//     （已被付款回调置 paid 的单**不得**被关闭——钱已收，归人工），
	//   - 只改 `status`：`closed` 是终态（`domain.OrderStatus`），不写 `fail_reason`。
	//     那是**通知**失败面的字段（`payment` 回调对 closed 单走 fail+closed），
	//     终止是**业务**决定，不是网关通知失败，混用会让对账把两类单算在一起。
	//
	// # `-1` = 全槽（0024 契约步，spec subscription-contract §1.1）
	//
	// 落在终态的订阅（吊销 / 到期 / 折算不足终止）**任何**槽的未决单都不可能再被发放
	// （`fulfillSubscriptionTx` 的终态分支只写 `late_payment_manual`）⇒ 按槽关单会漏掉
	// 别的槽（续费槽的余额不足单、升级段的历史单），用户侧留下永久「待支付」。
	// 因此 `cycle`/`segment` 为**负**时该维度不参与过滤：负值是「全槽」的哨兵，不新增
	// 方法、不改接口（`SubscriptionTxStore` 与其 fake 都不用动），`0` 仍是真实槽号。
	//
	// `cycle_index`/`segment` 为 NULL 的历史脏行在按槽模式（`$2 >= 0`）下不匹配
	// （`NULL = 0` 是 NULL）；全槽模式不看这两列，因此它们也会被关掉——这正是想要的。
	subscriptionClosePendingOrdersSQL = `UPDATE public.orders SET status = 'closed'
	 WHERE subscription_id = $1 AND kind = 'subscription' AND status = 'pending'
	   AND ($2 < 0 OR cycle_index = $2) AND ($3 < 0 OR segment = $3)`
)

// scanSubscriptionOrders 扫一批订阅单（`ORDER BY id` ⇒ 调用方拿到的顺序稳定）。
func scanSubscriptionOrders(rows *entsql.Rows) ([]*domain.Order, error) {
	defer rows.Close()
	out := make([]*domain.Order, 0, 2)
	for rows.Next() {
		o, err := scanSubscriptionOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListPaidOrdersForSlot 同槽同段的**全部**已付订阅单（`ORDER BY id`，最早在前；
// 没有 → 空切片）。
//
// 返回**全部**而不是最早一张是本方法的契约：sweep 需要「本用户最早一张 + 其余审计」
// （评审 B 的 Low 2：只取最早一张会让跨用户脏单永久挡住本用户的已付单）。**不要**在
// 这里加用户过滤——那会把"有别人付过钱"这个事实从调用方视野里抹掉。
func (r *Repository) ListPaidOrdersForSlot(ctx context.Context, subID int64, cycle, segment int) ([]*domain.Order, error) {
	rows, err := r.subQuery(ctx, subscriptionPaidOrdersForSlotSQL, subID, cycle, segment)
	if err != nil {
		return nil, fmt.Errorf("read paid orders for subscription %d slot %d/%d: %w",
			subID, cycle, segment, err)
	}
	orders, err := scanSubscriptionOrders(rows)
	if err != nil {
		return nil, fmt.Errorf("read paid orders for subscription %d slot %d/%d: %w",
			subID, cycle, segment, err)
	}
	return orders, nil
}

// GetPendingOrderForSlot 同槽同段**属于 `userID`** 的最早一张**未决**订阅单
// （没有 → (nil, nil)）。
//
// sweep 的续费分支用它实现「先复用后新建」：复用时不重算价格、以订单金额为准扣款
// （否则订单价与实收分叉，F11）。`user_id` 过滤是**授权边界**：只允许复用即将被扣款
// 的那个用户自己的单（跨用户脏单不得让本用户替别人付款）。
func (r *Repository) GetPendingOrderForSlot(ctx context.Context, subID, userID int64, cycle, segment int) (*domain.Order, error) {
	rows, err := r.subQuery(ctx, subscriptionPendingOrderForSlotSQL, subID, cycle, segment, userID)
	if err != nil {
		return nil, fmt.Errorf("read pending order for subscription %d slot %d/%d user %d: %w",
			subID, cycle, segment, userID, err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, nil // nolint:nilnil // 「该槽没有本用户的未决单」是正常状态（sweep 据此新建）
	}
	return scanSubscriptionOrder(rows)
}

// TryLockForeignPendingForSlot 只锁同槽的他人未决单，防止独立关单在复核后抢先提交。
// 付款回调先锁订单再锁订阅；本事务已持订阅锁，遇忙必须跳过，不能反向等待。
func (r *Repository) TryLockForeignPendingForSlot(ctx context.Context, subID, userID int64, cycle, segment int) (bool, error) {
	rows, err := r.subQuery(ctx, `SELECT EXISTS (SELECT 1`+subscriptionPendingSlot+` AND user_id <> $4 FOR UPDATE SKIP LOCKED)`,
		subID, cycle, segment, userID)
	if err != nil {
		return false, fmt.Errorf("check pending subscription slot: %w", err)
	}
	defer rows.Close()
	var blocked bool
	if err := entsql.ScanOne(rows, &blocked); err != nil {
		return false, fmt.Errorf("check pending subscription slot: %w", err)
	}
	return blocked, nil
}

// ClosePendingSubscriptionOrders 把该订阅的**未决**订阅单置 `closed`
// （spec subscription-sweep §1.3 的终止收口：验收 L9-2；0024 契约步起支持全槽）。
//
// `cycle`/`segment` 传**负数** = 该维度不过滤（全槽）。终止路径（吊销 / 到期 /
// 折算不足）一律用 `-1, -1`：终态订阅的任何未决单都不可能再被发放，按槽关单会漏掉
// 别的槽（见 `subscriptionClosePendingOrdersSQL` 的注释）。按槽关闭仍然是合法的调用
// 形态（`cycle >= 0`），语义与 0024 之前逐字相同。
//
// 为什么终止必须关单：`sweep` 的余额不足分支会留一张 pending 续费单给用户去外部渠道
// 支付；订阅一旦被收口为终态（到期 / 宽限用尽 / 整周期滞后 / 折算为 0），那张单就
// **永远不可能**再被发放（`fulfillSubscriptionTx` 的 ④ 分支对 `expired/canceled` 只
// 记 `late_payment_manual`）。不关单的后果是用户订单列表里永久挂着一张「待支付」，
// 用户付了钱却什么也拿不到，只剩一条人工事件。
//
// 幂等/并发：`status='pending'` 是条件迁移（0 行 = 已被付款回调置 paid 或已关过），
// 因此重放安全——命中 0 行**不是**错误。
//
// 必须在**事务面**调用（与 `GetSubscriptionForUpdate` 同连接）：终止是
// 「收口 + 状态 + 关单」三件事，任一件失败都要整体回滚。
func (r *Repository) ClosePendingSubscriptionOrders(ctx context.Context, subID int64, cycle, segment int) error {
	if _, err := r.subExec(ctx, subscriptionClosePendingOrdersSQL, subID, cycle, segment); err != nil {
		return subscriptionWriteErr(
			fmt.Sprintf("close pending orders for subscription %d slot %d/%d", subID, cycle, segment), err)
	}
	return nil
}
