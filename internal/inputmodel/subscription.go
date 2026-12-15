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
// 两个类型都只被 repository 实现与 handler 组装使用，不含任何存储实现依赖
// （本包是只依赖 domain 的叶子，见包注释）。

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
// `UserID` 由 service 强制：管理面 0 = 全部；用户面恒等于 JWT 身份（**不允许**
// 客户端传别人的 id —— 用户面读面在 service 层用 `ListUserSubscriptions` 而不是
// 这个查询，二者是两条入口，避免"忘记覆盖 UserID"这一类越权）。
type SubscriptionListQuery struct {
	// UserID 0 = 全部（管理面）；>0 = 该用户的订阅。
	UserID int64
	// Status 状态精确过滤（nil = 不过滤）。未知值由 repository 判 ErrInvalidInput。
	Status *domain.SubscriptionStatus
	// CreatedFrom / CreatedTo 按 `created_at` 的有界窗口（nil = 不限）。
	CreatedFrom *time.Time
	CreatedTo   *time.Time
	Limit       int
	Offset      int
}
