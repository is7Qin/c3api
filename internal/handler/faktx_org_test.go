// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// faktx_org_test.go 让 handler 面的 *fakeTx 满足 repository.TxStore 的编译期
// 契约（组织成员/授予的替换写）。handler 面只转发，组织语义用例在 service 层；
// 这里实现成最小可用的「整份替换」即可。

import (
	"context"

	"github.com/is7qin/c3api/internal/domain"
)

// ReplaceOrgMembers 成员替换写（暂存到 fakeTx，提交由 fakeStore.WithTx 写回）。
func (f *fakeTx) ReplaceOrgMembers(ctx context.Context, orgID int64, ownerUserID int64, userIDs []int64) ([]*domain.OrgMember, error) {
	out := make([]*domain.OrgMember, 0, len(userIDs))
	for _, uid := range userIDs {
		role := domain.OrgRoleMember
		if uid == ownerUserID {
			role = domain.OrgRoleOwner
		}
		out = append(out, &domain.OrgMember{OrgID: orgID, UserID: uid, Role: role, Status: domain.OrgMembershipStatusActive})
	}
	if f.orgMembers == nil {
		f.orgMembers = make(map[int64][]*domain.OrgMember)
	}
	f.orgMembers[orgID] = out
	return out, nil
}

// ReplaceOrgGroupAssignments 授予替换写（同上）。
func (f *fakeTx) ReplaceOrgGroupAssignments(ctx context.Context, orgID int64, assigns []*domain.OrgGroupAssignment) ([]*domain.OrgGroupAssignment, error) {
	out := make([]*domain.OrgGroupAssignment, 0, len(assigns))
	for _, a := range assigns {
		c := *a
		c.OrgID = orgID
		out = append(out, &c)
	}
	if f.orgAssigns == nil {
		f.orgAssigns = make(map[int64][]*domain.OrgGroupAssignment)
	}
	f.orgAssigns[orgID] = out
	return out, nil
}
