// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 复验 F5（裁决 P2-6）：admin 侧成员/owner 变更必须同时失效**授权快照**。
//
// `ReplaceOrgMembers` 是管理面唯一改 owner/成员集合的写面。只发 Multipliers 时，
// 「被撤掉 owner / 移出组织」的用户读面仍能通过 RequireOrgOwner（membership 快照
// 唯一刷新点是 Auth.Reload：invalidate Users 触发 ≤200ms，兜底 auth-sync 60s）。
// 本门钉住「成员集合写 → inv.Users()」这条线；变异：把 invalidateOrgMembership
// 改回 invalidateOrgPolicy ⇒ users 计数 0 ⇒ 红。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReplaceOrgMembersInvalidatesMembershipSnapshotF5 admin 成员替换 ⇒ Users 失效。
func TestReplaceOrgMembersInvalidatesMembershipSnapshotF5(t *testing.T) {
	ctx := context.Background()
	s := orgTestService(t)
	rec, ok := s.inv.(*invRecorder)
	require.True(t, ok)

	org, err := s.CreateOrganization(ctx, "acme-f5", 0)
	require.NoError(t, err)
	require.Zero(t, rec.countKind("users"),
		"创建组织不改变成员集合，不该触发授权快照失效（多余的 User 全量 Reload 是纯负载）")

	_, err = s.ReplaceOrgMembers(ctx, org.ID, 1, []int64{1, 2})
	require.NoError(t, err)
	require.Equal(t, 1, rec.countKind("users"),
		"admin 成员/角色变更必须发 inv.Users()（membership 快照随 Auth.Reload 刷新 ⇒ 撤权读面 ≤200ms，而不是 auth-sync 的 60s）")
	require.GreaterOrEqual(t, rec.countKind("multipliers"), 1,
		"成员变更同时仍是倍率/政策事实（Multipliers 保留）")

	// 对照：分组授予替换不改变成员集合，不得触发 Users（避免顺手全量 Reload）。
	rec.calls = nil
	_, err = s.ReplaceOrgGroupAssignments(ctx, org.ID, nil)
	require.NoError(t, err)
	require.Zero(t, rec.countKind("users"), "授予替换不改变成员集合 ⇒ 不触发授权快照失效")
	require.GreaterOrEqual(t, rec.countKind("multipliers"), 1)
}
