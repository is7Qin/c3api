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

// OrgStore 组织身份/成员/组织级分组授予的读面与单语句写面（三张表 raw SQL，
// 无 ent 实体：0016 手写迁移）。
type OrgStore interface {
	// ListOrganizations 全量组织（管理面列表，id 升序）。
	ListOrganizations(ctx context.Context) ([]*domain.Organization, error)
	// GetOrganization 单个组织（缺失 → repository.ErrNotFound ⇒ 404）。
	GetOrganization(ctx context.Context, id int64) (*domain.Organization, error)
	// CreateOrganization 建组织（name 不唯一：身份是 id）。
	CreateOrganization(ctx context.Context, name string, createdBy int64) (*domain.Organization, error)
	// PatchOrganization 改名/改状态（nil = 不改；status=disabled 即 kill switch）。
	PatchOrganization(ctx context.Context, id int64, name *string, status *domain.OrgStatus) (*domain.Organization, error)
	// ListOrgMembers 组织成员（含 removed 行；owner 排前）。
	ListOrgMembers(ctx context.Context, orgID int64) ([]*domain.OrgMember, error)
	// ListOrgGroupAssignments 组织级分组授予（group_id 升序）。
	ListOrgGroupAssignments(ctx context.Context, orgID int64) ([]*domain.OrgGroupAssignment, error)
	// ListOrgGrantedGroupIDs 用户经其 active 组织获得的私有组 id（语义 A：组织
	// 授予的私有组对成员可见也可用；组织 disabled ⇒ 不算）。
	ListOrgGrantedGroupIDs(ctx context.Context, userID int64) ([]int64, error)
	// ListOrgMultipliersForUser 用户经其 active 组织在各组的专属倍率（万分数；
	// 仅非 NULL 授予）——展示面 org 候选的唯一来源。
	ListOrgMultipliersForUser(ctx context.Context, userID int64) (map[int64]int, error)
}
