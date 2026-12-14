// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 邀请 decline 的**收件人判据**与 accept 对称（P4 修复轮 P3 nit N1）真库用例：
//
// accept 已有「折叠邮箱 + 大小写变体歧义 409」（F2/F3），decline 曾仍是事务外的
// `inv.EmailNormalized == emailNormalized(user.Email)` 折叠比较 ⇒ 大小写变体账号可以
// 把**别人邮箱**的邀请拒掉（griefing：不授予任何权限、不建成员行，但邀请落 declined
// 终态后原收件人无法再接受）。修复后两端共用 `orgInviteRecipient`，矩阵：
//
//   - 双大小写变体账号 ⇒ decline 一律 409「邮箱歧义」，状态保持 pending；
//   - 单账号（真收件人）⇒ decline 正常，落 declined 终态（歧义保护不误伤）；
//   - 他人邮箱 ⇒ 404（不暴露邀请存在性），状态保持 pending。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestPGOrgInviteDeclineCaseVariantAmbiguity 双大小写变体账号 ⇒ decline 409（与
// accept 同一判据）：邀请保持 pending，谁也不能替别人把它落到终态。
func TestPGOrgInviteDeclineCaseVariantAmbiguity(t *testing.T) {
	ctx := context.Background()
	s, repos, conn := newOrgOwnerPGService(t)
	f := newOwnerFixture(t, s, repos, "decline-ambiguity")

	upper := createOrgUser(t, repos, "Dcl@example.com")
	lower := createOrgUser(t, repos, "dcl@example.com")
	inv := seedInvite(t, repos, f.org.ID, "dcl@example.com", "token-decline-ambiguous", time.Now().Add(time.Hour))

	for _, u := range []*domain.User{upper, lower} {
		_, err := s.DeclineInvitation(ctx, u.ID, 0, "token-decline-ambiguous")
		require.ErrorIs(t, err, ErrConflict, "%s：歧义邮箱 decline 必须 409（与 accept 同一判据）", u.Email)
		require.Contains(t, err.Error(), "邮箱歧义", "%s：409 文案必须写明歧义（请联系管理员）", u.Email)
	}
	require.Equal(t, string(domain.OrgInviteStatusPending), inviteStatus(t, conn, inv.ID),
		"歧义拒绝不得改邀请状态（declined 是终态，落库后原收件人无法再接受）")
}

// TestPGOrgInviteDeclineRecipientMatrix 他人邮箱 ⇒ 404；单账号真收件人 ⇒ 正常 declined。
func TestPGOrgInviteDeclineRecipientMatrix(t *testing.T) {
	ctx := context.Background()
	s, repos, conn := newOrgOwnerPGService(t)
	f := newOwnerFixture(t, s, repos, "decline-recipient")

	// 他人邮箱：404（不区分「不存在」与「不是给你的」），状态不变。
	wrong := createOrgUser(t, repos, "decline-wrong@example.com")
	otherInv := seedInvite(t, repos, f.org.ID, "decline-other@example.com", "token-decline-other", time.Now().Add(time.Hour))
	_, err := s.DeclineInvitation(ctx, wrong.ID, 0, "token-decline-other")
	require.ErrorIs(t, err, ErrNotFound, "他人邮箱 decline 必须 404（防枚举）")
	require.Equal(t, string(domain.OrgInviteStatusPending), inviteStatus(t, conn, otherInv.ID),
		"非收件人的 decline 尝试不得改状态")

	// 单账号（真收件人）：正常 decline（歧义保护不误伤正常路径）。
	invitee := createOrgUser(t, repos, "decline-ok@example.com")
	inv := seedInvite(t, repos, f.org.ID, "decline-ok@example.com", "token-decline-ok", time.Now().Add(time.Hour))
	orgName, err := s.DeclineInvitation(ctx, invitee.ID, 0, "token-decline-ok")
	require.NoError(t, err)
	require.Equal(t, f.org.Name, orgName, "decline 回执是组织名（契约）")
	require.Equal(t, string(domain.OrgInviteStatusDeclined), inviteStatus(t, conn, inv.ID))

	// 终态后重复 decline ⇒ 409（状态机不变）。
	_, err = s.DeclineInvitation(ctx, invitee.ID, 0, "token-decline-ok")
	require.ErrorIs(t, err, ErrConflict, "declined 是终态")

	// 过期 accepted 同形：4xx + 惰性落 expired 终态（收件人校验搬进事务后语义不变）。
	late := createOrgUser(t, repos, "decline-late@example.com")
	lateInv := seedInvite(t, repos, f.org.ID, "decline-late@example.com", "token-decline-late", time.Now().Add(-time.Minute))
	_, err = s.DeclineInvitation(ctx, late.ID, 0, "token-decline-late")
	require.ErrorIs(t, err, ErrInvalidInput, "过期 decline 必须 4xx")
	require.Equal(t, string(domain.OrgInviteStatusExpired), inviteStatus(t, conn, lateInv.ID),
		"过期行必须落 expired 终态（惰性 expiry，与 accept 同形）")
}
