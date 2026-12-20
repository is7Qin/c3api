// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package inputmodel

import (
	"time"

	"github.com/is7qin/c3api/internal/domain"
)

// 订阅制的两个列表查询入参（任务 spec `subscription-service` §4.1）。
//
// 与 `OrderQuery` 同型：**零值 = 不过滤**，分页字段沿用 `ListQuery` 的既有规则
// （`Limit <= 0 → 20`、`> 上限 → 上限`、`Offset < 0 → 0`），由 repository 侧统一钳制
// ——service 不重复实现分页钳制（分页规则只有一份）。
//
// handler 或 service 组装，repository 执行；本包不依赖存储实现。

// PlanListQuery 套餐目录列表筛选（spec §1「列表/详情」）。
//
// 管理面与用户面的差别是**两个布尔**而不是两个方法：
//   - 管理面：`Enabled = nil`（含停用）、`IncludeDeleted = true`（含软删）；
//   - 用户面：`Enabled = &true`、`IncludeDeleted = false`（只卖上架的）。
type PlanListQuery struct {
	// Name 名称模糊匹配（大小写不敏感；空 = 不过滤）。
	Name string
	// Enabled 三态过滤：nil = 不过滤；&true = 仅上架；&false = 仅下架。
	Enabled *bool
	// IncludeDeleted 是否含软删行（`deleted_at IS NOT NULL`）。用户面恒 false——
	// 软删套餐对用户面不可见（存量订阅不受影响，条款在 subscriptions 上是快照）。
	IncludeDeleted bool
	Limit          int
	Offset         int
}

// SubscriptionListQuery 订阅列表筛选（spec §1「列表/详情」）。
//
// 管理面 UserID=0 表示全部。用户面由 service.ListUserSubscriptionsPage
// 校验当前身份为正后构造本查询；不接受客户端传入的 UserID。
type SubscriptionListQuery struct {
	// UserID 0 = 全部（管理面）；>0 = 该用户的订阅。
	UserID         int64
	SubscriptionID *int64
	ActiveOnly     bool
	// Status 状态精确过滤（nil = 不过滤）。未知值由 repository 判 ErrInvalidInput。
	Status *domain.SubscriptionStatus
	// CreatedFrom / CreatedTo 按 `created_at` 的有界窗口（nil = 不限）。
	CreatedFrom *time.Time
	CreatedTo   *time.Time
	Limit       int
	Offset      int
}

// SubscriptionHistoryWindow 两个参数都未提供才保留旧读法；显式 offset=0 也启用分页。
type SubscriptionHistoryWindow struct {
	Limit, Offset *int
}

// UserSubscriptionQuery 只允许收窄当前用户的订阅；身份独立传入。
type UserSubscriptionQuery struct {
	Limit, Offset  int
	SubscriptionID *int64
	ActiveOnly     bool
	Cycles         SubscriptionHistoryWindow
}
