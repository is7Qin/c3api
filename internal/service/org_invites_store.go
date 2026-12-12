// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// org_invites_store.go 组织**邀请**的持久化面契约（Service → repository；
// spec 2026-12-12-org-shared-balance §4.5 / §9.3，P4）。
//
// 写原语（Create/Resend/Revoke/LockByToken/MarkStatus/AcceptMembership）都在
// `repository.TxStore` 面——它们必须与调用方事务同连接（邀请**按 token** accept
// 的完整校验、成员落库与状态迁移是一个原子单元；锁序 = K7′ 前缀
// organizations → org_invites → org_members → users）。

import (
	"context"

	"github.com/is7qin/c3api/internal/domain"
)

// OrgInviteStore 组织邀请读面。
type OrgInviteStore interface {
	// ListOrgInvites 组织邀请列表（owner 面；id 降序，含已落终态的行）。
	ListOrgInvites(ctx context.Context, orgID int64) ([]*domain.OrgInvite, error)
	// ListMyInvitations 发给当前登录邮箱的 pending 邀请（本人面）。
	ListMyInvitations(ctx context.Context, emailNormalized string) ([]*domain.MyInvitation, error)
	// GetOrgInviteByToken 按 token_hash 读邀请（无锁；accept/decline 用它定位 org_id，
	// 之后的权威校验在事务内 LockOrgInviteByToken）。
	GetOrgInviteByToken(ctx context.Context, tokenHash string) (*domain.OrgInvite, error)
	// GetOrgInvite 单条邀请（owner 面：resend/revoke 前的存在性与状态读；不属于该组织 → ErrNotFound）。
	GetOrgInvite(ctx context.Context, orgID, inviteID int64) (*domain.OrgInvite, error)
	// GetPendingOrgInvite 同组织同邮箱的 pending 邀请（create 前判定重复/复用；缺失 → ErrNotFound）。
	GetPendingOrgInvite(ctx context.Context, orgID int64, emailNormalized string) (*domain.OrgInvite, error)
	// OrgMemberEmailActive 该邮箱是否已是本组织 active 成员（create 邀请的 409 判据：
	// 邀请一个已在组织里的人没有意义；不依赖 org_members 的唯一索引反查）。
	OrgMemberEmailActive(ctx context.Context, orgID int64, emailNormalized string) (bool, error)
}
