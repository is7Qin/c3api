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
	nextOrgID  int64
}

func (o *fakeStoreOrgs) ensureOrgs() {
	if o.orgs == nil {
		o.orgs = make(map[int64]*domain.Organization)
	}
	if o.nextOrgID == 0 {
		o.nextOrgID = 1
	}
}

// ListOrganizations 组织列表（id 升序）。
func (f *fakeStore) ListOrganizations(ctx context.Context) ([]*domain.Organization, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*domain.Organization, 0, len(f.orgs))
	for id := int64(1); id < f.nextOrgID; id++ {
		if org, ok := f.orgs[id]; ok {
			c := *org
			out = append(out, &c)
		}
	}
	return out, nil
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

// ListOrgGrantedGroupIDs 语义 A（handler 面替身：组织授予恒为空）。
func (f *fakeStore) ListOrgGrantedGroupIDs(ctx context.Context, userID int64) ([]int64, error) {
	return nil, nil
}

// ListOrgMultipliersForUser 展示面 org 候选（handler 面替身：恒为空）。
func (f *fakeStore) ListOrgMultipliersForUser(ctx context.Context, userID int64) (map[int64]int, error) {
	return nil, nil
}
