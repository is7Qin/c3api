// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// org_store.go 是组织政策轴的持久化面契约（Service → repository）。
//
// 与 ProbeRuleStore 同款：单独一个接口、单独一个文件，让「组织政策会读写哪些表」
// 在一处可见，*repository.Repository 的接线是编译期事实。
//
// **替换写不在这里**：`ReplaceOrgMembers` / `ReplaceOrgGroupAssignments` 在
// `repository.TxStore` 面（service 在 WithTx 闭包里调用），因为它们必须与调用方
// 事务同连接——「删不在列表的行 + upsert 列表行 + 角色改写」中途失败要整体回滚。

import (
	"context"

	"github.com/is7qin/c3api/internal/domain"
)

// OrgPolicyStore 组织**政策轴**的身份/成员/组织级分组授予读面与单语句写面
// （三张表 raw SQL，无 ent 实体：0016 手写迁移）。
//
// 命名带 Policy 是结构性的（O4-F16）：P3 的钱包/额度（OrgFundsStore）、P4 的
// 邀请/审计（OrgInviteStore）各自并列声明，别让这个接口长成 30 方法 God 接口。
type OrgPolicyStore interface {
	// ListOrganizationsPage 管理面组织列表当前页 + 满足筛选条件的总数
	// （search 命中组织名或成员/owner 邮箱；org-admin-completeness S2）。
	ListOrganizationsPage(ctx context.Context, search string, status *domain.OrgStatus, limit, offset int) ([]*domain.Organization, int64, error)
	// GetOrganization 单个组织（缺失 → repository.ErrNotFound ⇒ 404）。
	GetOrganization(ctx context.Context, id int64) (*domain.Organization, error)
	// CreateOrganization 建组织（name 不唯一：身份是 id）。**管理面语义**：
	// created_by 只做记录、不建成员行（platform_admin 不能被锁进单组织）。
	CreateOrganization(ctx context.Context, name string, createdBy int64) (*domain.Organization, error)
	// CreateOrganizationForOwner 用户自建组织（单条 CTE：组织 + 钱包 + owner 成员行
	// + org_audit_log(org_create)）；已有 active 成员资格 ⇒ ErrConflict（409）。
	CreateOrganizationForOwner(ctx context.Context, name string, ownerUserID int64) (*domain.Organization, error)
	// PatchOrganization 改名/改状态（nil = 不改；status=disabled 即 kill switch）。
	PatchOrganization(ctx context.Context, id int64, name *string, status *domain.OrgStatus) (*domain.Organization, error)
	// ListOrgMembers 组织成员（含 removed 行；owner 排前）。
	ListOrgMembers(ctx context.Context, orgID int64) ([]*domain.OrgMember, error)
	// ListOrgGroupAssignments 组织级分组授予（group_id 升序）。
	ListOrgGroupAssignments(ctx context.Context, orgID int64) ([]*domain.OrgGroupAssignment, error)
	// ListOrgGrantsForUser 用户经其 active 组织获得的分组授予（语义 A 的唯一
	// 判据：组织授予的私有组对成员可见也可用、倍率候选同源；组织 disabled 不算）。
	ListOrgGrantsForUser(ctx context.Context, userID int64) ([]*domain.OrgGrantedGroup, error)
}
