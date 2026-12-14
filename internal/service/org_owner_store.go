// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// org_owner_store.go 组织 **owner 面** 的持久化面契约（Service → repository；
// spec 2026-12-12-org-shared-balance §9.2 P4）。
//
// 与 org_store.go（政策轴）/ org_funds_store.go（资金轴）并列声明：P4 的读面
// （组织摘要/roster/转账流水/成员本人面/授权快照装载）只走这几个方法；写命令全部
// 在 `repository.TxStore` 面（事务归属调用方，锁序见 service.org_owner.go 的
// orgFundPolicyTx / orgFundTransferTx）。

import (
	"context"

	"github.com/is7qin/c3api/internal/domain"
)

// OrgOwnerStore 组织 owner 面的读面 + 授权快照装载源。
type OrgOwnerStore interface {
	// GetOrgOwnerSummary owner 组织摘要（组织行 + 钱包 + active 成员数 + pending 邀请数）。
	GetOrgOwnerSummary(ctx context.Context, orgID int64) (*domain.OrgOwnerSummary, error)
	// ListOrgRoster 成员 roster 当前页 + **过滤后**总数（P5 规模硬化 S1/S2：O(成员)
	// 分页读面，**不含任何 usage_logs 聚合**——用量走 30d 组织报表，绝不把全员用量
	// 聚合进翻页）。`q` 非空 ⇒ 按 `users.email` 子串过滤（org-admin-completeness S3）。
	ListOrgRoster(ctx context.Context, orgID int64, q string, limit, offset int) ([]*domain.OrgRosterMember, int64, error)
	// ListOrgAudit 组织操作审计当前页（本组织、id DESC、分页；字段 = 既有列——
	// org-admin-completeness S3）。
	ListOrgAudit(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgAuditEntry, error)
	// ListOrgTransferLogs 转账流水（transfer_in/transfer_out，id 降序，limit/offset 分页）。
	ListOrgTransferLogs(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgBalanceLog, error)
	// GetMyOrgMembership 成员本人面（只回自己的付款/额度事实；无组织 → ErrNotFound）。
	GetMyOrgMembership(ctx context.Context, userID int64) (*domain.MyOrgMembership, error)
	// ActiveOrgMembership 当前用户的 active 成员资格**带 org_id**（成员自退的前置读）。
	// 与 GetMyOrgMembership 的分工：后者是契约投影（无 org_id，K10 白名单），本方法只在
	// 服务层内部用来取事务锚（`orgFundPolicyTx(orgID)`）；无 active 资格 ⇒ ok=false。
	ActiveOrgMembership(ctx context.Context, userID int64) (orgID int64, role domain.OrgRole, ok bool, err error)
	// LoadOrgMemberships 授权快照装载（user → org + role；只含 active 成员）。
	// 与 billing 政策域装载分开（K9：membership 不进 domain.UserSnapshot）。
	LoadOrgMemberships(ctx context.Context) ([]domain.OrgMembershipFact, error)
}
