// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// fakestore_org_test.go 是组织政策轴（P1）在 handler 面的 store 替身。
//
// handler 只做「严格 decode → svc → WriteJSON」，组织端的语义（替换式、上限、
// owner 必填）全部在 service 层断言（见 internal/service/fakestore_org_test.go）。
// 这里只需要让 *fakeStore 满足 service.Store 的编译期契约，并留一个能回显的
// 最小状态面。

import (
	"context"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// fakeStoreOrgs 组织政策轴替身状态（方法挂在 *fakeStore 上，见下方）。
type fakeStoreOrgs struct {
	orgs       map[int64]*domain.Organization
	orgMembers map[int64][]*domain.OrgMember
	orgAssigns map[int64][]*domain.OrgGroupAssignment
	// orgGrants 语义 A 的 per-user 授予（可见性 union + 展示倍率候选的唯一来源）。
	orgGrants map[int64][]*domain.OrgGrantedGroup
	// orgReplaceErr 注入组织替换写错误（handler 用例只验状态码映射；真实仓储的
	// 23505/23503→ErrConflict 由 repository 的 PG 门禁钉住）。
	orgReplaceErr error
	nextOrgID     int64
	// 组织资金轴（P3）：钱包 / 台账 / 成员资金事实（方法见
	// fakestore_org_funds_test.go；事务暂存见 fakeTx 同名三字段）。
	orgWallets     map[int64]*domain.OrgWallet
	orgLedger      map[int64][]*domain.OrgBalanceLog
	orgFundMembers map[int64]map[int64]*domain.OrgFundMember
}

func (o *fakeStoreOrgs) ensureOrgs() {
	if o.orgs == nil {
		o.orgs = make(map[int64]*domain.Organization)
	}
	if o.nextOrgID == 0 {
		o.nextOrgID = 1
	}
}

// ListOrganizationsPage 组织列表当前页 + 总数（org-admin-completeness S2：管理面
// 响应改为 `{items,total}`）。handler 用例只验契约搬运，搜索/分页语义在 service
// 与 repository 的真库用例里。
func (f *fakeStore) ListOrganizationsPage(ctx context.Context, search string, status *domain.OrgStatus, limit, offset int) ([]*domain.Organization, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*domain.Organization, 0, len(f.orgs))
	for id := int64(1); id < f.nextOrgID; id++ {
		if org, ok := f.orgs[id]; ok {
			c := *org
			out = append(out, &c)
		}
	}
	return out, int64(len(out)), nil
}

// CreateOrganizationForOwner 自建组织（org-admin-completeness S1）：handler 用例
// 只验路由/解码/状态码映射，唯一索引判据（409）在真库用例里。
func (f *fakeStore) CreateOrganizationForOwner(ctx context.Context, name string, ownerUserID int64) (*domain.Organization, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureOrgs()
	org := &domain.Organization{ID: f.nextOrgID, Name: name, Status: domain.OrgStatusActive, CreatedBy: ownerUserID}
	f.nextOrgID++
	f.orgs[org.ID] = org
	c := *org
	return &c, nil
}

// GetOrganization 单组织（缺失 → repository.ErrNotFound ⇒ 404）。
func (f *fakeStore) GetOrganization(ctx context.Context, id int64) (*domain.Organization, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	org, ok := f.orgs[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	c := *org
	return &c, nil
}

// CreateOrganization 建组织。
func (f *fakeStore) CreateOrganization(ctx context.Context, name string, createdBy int64) (*domain.Organization, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureOrgs()
	org := &domain.Organization{ID: f.nextOrgID, Name: name, Status: domain.OrgStatusActive, CreatedBy: createdBy}
	f.nextOrgID++
	f.orgs[org.ID] = org
	c := *org
	return &c, nil
}

// PatchOrganization 改名/改状态。
func (f *fakeStore) PatchOrganization(ctx context.Context, id int64, name *string, status *domain.OrgStatus) (*domain.Organization, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	org, ok := f.orgs[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	if name != nil {
		org.Name = *name
	}
	if status != nil {
		org.Status = *status
	}
	c := *org
	return &c, nil
}

// ListOrgMembers 组织成员。
func (f *fakeStore) ListOrgMembers(ctx context.Context, orgID int64) ([]*domain.OrgMember, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.orgMembers[orgID], nil
}

// ListOrgGroupAssignments 组织级分组授予。
func (f *fakeStore) ListOrgGroupAssignments(ctx context.Context, orgID int64) ([]*domain.OrgGroupAssignment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.orgAssigns[orgID], nil
}

// ListOrgGrantsForUser 语义 A + 展示倍率候选（userID → 组织授予；默认空）。
func (f *fakeStore) ListOrgGrantsForUser(ctx context.Context, userID int64) ([]*domain.OrgGrantedGroup, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.orgGrants[userID], nil
}

// GetGroupsByIDs 批量取组（语义 A union 用；与真实 repo 同口径：缺失 id 省略）。
func (f *fakeStore) GetGroupsByIDs(ctx context.Context, ids []int64) ([]*domain.Group, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*domain.Group, 0, len(ids))
	for _, id := range ids {
		if g, ok := f.groups[id]; ok {
			c := *g
			out = append(out, &c)
		}
	}
	return out, nil
}
