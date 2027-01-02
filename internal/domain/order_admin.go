// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import "time"

const (
	OrderActionClose        = "close"
	OrderActionForcePay     = "force_pay"
	OrderActionManualCredit = "manual_credit"
	OrderActionManualLink   = "manual_link"
)

// OrderAdminAction 人工操作凭证。关单和收款各至多一次；新建订单没有原状态。
type OrderAdminAction struct {
	OrderID      int64
	Action       string
	ActorID      int64
	FromStatus   *OrderStatus
	Reason       string
	ReceiptRef   *string
	BalanceLogID *int64
	OverrideUsed *bool
	CreatedAt    time.Time

	BalanceLogCreatedAt *time.Time // 只读：关联旧流水的实际时间，不是本次登记时间
}

// AdminOrder 管理详情的单一快照；含订单 raw 列，凭证按关单、收款排序。
type AdminOrder struct {
	Order   Order
	Actions []OrderAdminAction
}
