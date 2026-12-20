// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// org_invites_store.go 组织**邀请**的持久化面契约（Service → repository；
// spec 2026-12-12-org-shared-balance §4.5 / §9.3，P4）。
//
// 写原语（Create/Resend/Revoke/LockByToken/MarkStatus/AcceptMembership）都在
// `repository.TxStore` 面——它们必须与调用方事务同连接（邀请 accept 的完整校验、成员
// 落库与状态迁移是一个原子单元；锁序 = K7′ 前缀
// organizations → org_invites → org_members → users）。定位方式（`{token}` 或 `{id}`）
// 只决定**怎么找到那一行**，授权判据始终是闭包内的 `orgInviteRecipient`。

import (
	"context"

	"github.com/is7qin/c3api/internal/domain"
)

// OrgInviteStore 组织邀请读面。
type OrgInviteStore interface {
	// ListOrgInvites 组织邀请列表（owner 面；id 降序，含已落终态的行）。
	ListOrgInvites(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgInvite, int64, error)
	// ListMyInvitations 发给当前登录邮箱的 pending 邀请（本人面）。
	ListMyInvitations(ctx context.Context, emailNormalized string) ([]*domain.MyInvitation, error)
	// GetOrgInviteByToken 按 token_hash 读邀请（无锁；accept/decline 用它定位 org_id，
	// 之后的权威校验在事务内 LockOrgInviteByToken）。
	GetOrgInviteByToken(ctx context.Context, tokenHash string) (*domain.OrgInvite, error)
	// GetOrgInviteRef 按邀请 id 读**定位投影** `(org_id, token_hash)`（无锁；accept/
	// decline 的 `{id}` 分支专用）。**不做任何授权判定**：它只把定位信息喂给与 token
	// 路径同一个事务闭包，收件人/状态/过期判据全部在闭包内（唯一判据
	// `orgInviteRecipient`）。缺失 → ErrNotFound（对外 404，不区分存在性）。
	GetOrgInviteRef(ctx context.Context, inviteID int64) (*domain.OrgInviteRef, error)
	// GetOrgInvite 单条邀请（owner 面：resend/revoke 前的存在性与状态读；不属于该组织 → ErrNotFound）。
	GetOrgInvite(ctx context.Context, orgID, inviteID int64) (*domain.OrgInvite, error)
	// ⚠ 「重复 pending / 已是成员」的两个判定读（GetPendingOrgInvite /
	// OrgMemberEmailActive）**不在本读面**：它们必须在 CreateOrgInvite 的事务闭包内
	// 用**同一连接**读（`repository.TxStore` 面）——经本面会另取池连接，事务持
	// organizations 行锁时与等锁方互等（F4）。
}
