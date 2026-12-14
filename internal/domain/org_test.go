// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestEffectiveMultiplierMatrix 是三层 precedence 的**参考实现**穷举（spec §6）：
// {user 有/无} × {org 授予 有/无} × {组默认 有/无}。用户覆盖不进候选结构（billing
// 的命中路径早退），所以这里由测试自己表达三层：
//
//	user 命中 → 用户值；否则 domain.EffectiveMultiplier(org ?? group ?? 10000)
//
// 值取 0（免费）与非 0 两组，覆盖「org 授予 0 ⇒ 免费」「user 0 覆盖 org 5000」
// 两个边界。billing.EffectiveMultiplier 的全矩阵对拍门（internal/billing）用同一张
// 表，逐格断言两边逐值相等。
func TestEffectiveMultiplierMatrix(t *testing.T) {
	const (
		userFree = 0    // 用户显式免费
		userMult = 3000 // 用户专属倍率
		orgFree  = 0
		orgMult  = 5000
		grpMult  = 15000
		base     = 10000
	)
	cases := []struct {
		name                 string
		userSet              bool
		userVal              int
		orgSet               bool
		orgVal               int
		groupSet             bool
		groupVal             int
		wantUser             int // 三层合成后的期望值
		wantWithoutUserLayer int // 去掉用户层后的期望值（= domain 纯函数的结果）
		describe             string
	}{
		{"全无", false, 0, false, 0, false, 0, base, base, "三层都没有 → ×1"},
		{"仅组默认", false, 0, false, 0, true, grpMult, grpMult, grpMult, "只有组默认"},
		{"仅组默认 0", false, 0, false, 0, true, orgFree, orgFree, orgFree, "组默认免费"},
		{"仅组织", false, 0, true, orgMult, false, 0, orgMult, orgMult, "组织授予覆盖 ×1"},
		{"仅组织 0", false, 0, true, orgFree, false, 0, orgFree, orgFree, "org 授予 0 ⇒ 免费"},
		{"组织覆盖组默认", false, 0, true, orgMult, true, grpMult, orgMult, orgMult, "org > group"},
		{"组织 0 覆盖组默认", false, 0, true, orgFree, true, grpMult, orgFree, orgFree, "org 0 ⇒ 免费（不是回退组默认）"},
		{"用户覆盖组织与组", true, userMult, true, orgMult, true, grpMult, userMult, orgMult, "user > org > group"},
		{"用户 0 覆盖组织", true, userFree, true, orgMult, true, grpMult, userFree, orgMult, "user 0 覆盖 org 5000"},
		{"用户 0 覆盖组默认", true, userFree, false, 0, true, grpMult, userFree, grpMult, "user 0 覆盖组默认"},
		{"用户覆盖（无组织无组）", true, userMult, false, 0, false, 0, userMult, base, "user 是唯一一层"},
		{"用户 0（无组织无组）", true, userFree, false, 0, false, 0, userFree, base, "user 0 免费"},
		{"用户 + 组（无组织）", true, userMult, false, 0, true, grpMult, userMult, grpMult, "user > group"},
		{"用户 + 组织（无组）", true, userMult, true, orgFree, false, 0, userMult, orgFree, "user 覆盖组织的免费"},
		{"用户 0 + 组织 0", true, userFree, true, orgFree, false, 0, userFree, orgFree, "两层都是 0"},
		{"用户 + 组织 + 组默认全 0", true, userFree, true, orgFree, true, orgFree, userFree, orgFree, "三层都是 0"},
	}
	require.Len(t, cases, 16, "spec §6 的 16 格")

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cand := MultiplierCandidates{
				OrgMult: c.orgVal, OrgSet: c.orgSet,
				GroupMult: c.groupVal, GroupSet: c.groupSet,
			}
			require.Equal(t, c.wantWithoutUserLayer, EffectiveMultiplier(cand), "纯函数（去掉用户层）")
			got := c.wantWithoutUserLayer
			if c.userSet {
				got = c.userVal // 用户覆盖命中即早退（与 billing 的命中路径同形）
			}
			require.Equal(t, c.wantUser, got, "%s", c.describe)
		})
	}
}

// TestOrgStatusAliases statusenum 是唯一权威：别名必须指向同一组值。
func TestOrgStatusAliases(t *testing.T) {
	require.Equal(t, "active", string(OrgStatusActive))
	require.Equal(t, "disabled", string(OrgStatusDisabled))
	require.True(t, OrgStatusActive.Valid())
	require.False(t, OrgStatus("removed").Valid(), "removed 只属于成员状态")
	require.Equal(t, "removed", string(OrgMembershipStatusRemoved))
}

// TestOrgAuditActionVocabularyShape 审计动作词表逐个满足 0019 的**形状** CHECK
// （`^[a-z_]{1,32}$`）：那列只认形状，动作用词拼错/大写/超长在写库时才撞 CHECK。
//
// 为什么必须在这里钉：`InsertOrgAudit` 写之前调 `Action.Valid()`，但
// `CreateOrganizationForOwner` 的单语句 CTE 是**直写** `org_audit_log`（第三处写点，
// 见 org_repo.go），`org_create` 这个常量不过那条校验——所以用本用例把词表、尤其是
// `OrgAuditActionOrgCreate` 钉在 `Valid()` 上。新增动作常量照此补进切片。
func TestOrgAuditActionVocabularyShape(t *testing.T) {
	actions := []OrgAuditAction{
		OrgAuditActionTransferIn, OrgAuditActionTransferOut, OrgAuditActionMemberRemove,
		OrgAuditActionMemberFunds, OrgAuditActionBudgetReset, OrgAuditActionInviteCreate,
		OrgAuditActionInviteRevoke, OrgAuditActionInviteAccept, OrgAuditActionOrgPatch,
		OrgAuditActionOrgCreate,
		// S2 成员自退（org-member-selfservice）：actor = target = 本人，与
		// member_remove（owner 移除别人）语义不同，故是独立动作。
		OrgAuditActionMemberLeave,
	}
	for _, a := range actions {
		require.Truef(t, a.Valid(), "审计动作 %q 必须满足列的形状 CHECK（^[a-z_]{1,32}$）", a)
	}
	require.False(t, OrgAuditAction("Org_Create").Valid(), "形状 CHECK 大小写敏感：大写即非法")
	require.False(t, OrgAuditAction("").Valid(), "空动作非法")
}
