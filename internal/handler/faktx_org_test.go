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

// cloneOrgMemberMap / cloneOrgAssignMap 事务暂存的深拷贝（WithTx 提交/回滚语义）。
func cloneOrgMemberMap(in map[int64][]*domain.OrgMember) map[int64][]*domain.OrgMember {
	out := make(map[int64][]*domain.OrgMember, len(in))
	for k, v := range in {
		cp := make([]*domain.OrgMember, 0, len(v))
		for _, m := range v {
			c := *m
			cp = append(cp, &c)
		}
		out[k] = cp
	}
	return out
}

func cloneOrgAssignMap(in map[int64][]*domain.OrgGroupAssignment) map[int64][]*domain.OrgGroupAssignment {
	out := make(map[int64][]*domain.OrgGroupAssignment, len(in))
	for k, v := range in {
		cp := make([]*domain.OrgGroupAssignment, 0, len(v))
		for _, a := range v {
			c := *a
			cp = append(cp, &c)
		}
		out[k] = cp
	}
	return out
}

// ReplaceOrgMembers 成员替换写（暂存到 fakeTx，提交由 fakeStore.WithTx 写回）。
// orgReplaceErr 注入时直接返回（handler 的 409 状态码映射用例）。
func (f *fakeTx) ReplaceOrgMembers(ctx context.Context, orgID int64, ownerUserID int64, userIDs []int64) ([]*domain.OrgMember, error) {
	if f.orgReplaceErr != nil {
		return nil, f.orgReplaceErr
	}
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
	if f.orgReplaceErr != nil {
		return nil, f.orgReplaceErr
	}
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
