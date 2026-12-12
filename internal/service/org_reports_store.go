// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// org_reports_store.go 组织**对账**的持久化面契约（Service → repository；spec
// 2026-12-12-org-shared-balance §7.3 / §9.2 / §12-P5，P5）。
//
// 与 org_funds_store.go / org_owner_store.go 并列声明（O4-F16：别让政策接口长成
// 30 方法 God 接口）。本面只有**一条** SELECT：对账事实（钱包行 + 资金流水三面聚合；
// **不读任何明细日志**）。P5 r2 起**用量报表读聚合桶**，其读方法在 StatStore 面
// （stat_org_query_repo.go：usage_entity_stats / usage_org_group_hourly）——报表
// 不再有「对 usage_logs 现聚合」的持久化方法（r1 的 ListOrgUsageDaily 已删除，K15）。
//
// 报表是纯只读：**没有** TxStore 面（不得在报表事务里 UPDATE 任何 org 表；也不与
// K7′ 锁序发生关系——AccessShare 不参与写锁序）。

import (
	"context"

	"github.com/is7qin/c3api/internal/domain"
)

// OrgReportStore 组织对账读面（R4 恒等式的事实来源）。
type OrgReportStore interface {
	// GetOrgWalletFacts 对账事实：钱包 balance/receivables/settled_cost_total +
	// 资金流水按 kind 词表的三面求和（I/O/WO）。钱包行缺失 → ErrNotFound。
	GetOrgWalletFacts(ctx context.Context, orgID int64) (*domain.OrgWalletFacts, error)
}
