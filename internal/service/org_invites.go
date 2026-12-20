// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 组织**邀请**服务层（spec 2026-12-12-org-shared-balance §4.5 / §9.3，P4）：
// owner 侧创建/重发/撤销 + 本人侧列表/接受/拒绝。
//
// # accept/decline 的两种定位：token 与 id（r3：id 只定位，不授权）
//
// 授权判据**不是** id 也不是 token，而是「登录邮箱 == email_normalized」：邀请接受
// 必须在同一事务内校验这条，不符一律 404（不暴露邀请是否存在）。
//
// 定位方式有两个入口（会话面提示条要一键操作，列表里只有 id；邮件链接里有 token）：
//   - `{token}`：明文 token → sha256 → 无锁读邀请拿到 org_id；
//   - `{id}`：无锁读**定位投影** `(org_id, token_hash)`（`GetOrgInviteRef`，无授权判定）。
//
// 两条路径汇合后走**同一个事务闭包**（`orgInviteLocator` 之后的那段）：FOR UPDATE 锁定
// 邀请行 → `orgInviteRecipient`（收件人判据）→ pending → 过期 → 状态迁移。所以
// 「按 id accept」**不等于**「枚举即抢」：他人的 id 只会让闭包判出 404，id 分支里
// **没有**任何邮箱比较（第二份判据由 `org_invite_tx_gate_test.go` 钉死）。
// accept 后的成员角色**恒为 member**（org_invites 不存 role 列）。
//
// # 锁序（K7′ 扩展槽位）
//
// 邀请写事务一律 `orgFundPolicyTx`（首语句 LockOrganization = organizations 锚）：
//
//	organizations → {org_invites, org_members} → users
//
// **组织行锁是全序的**（同组织邀请写完全串行）；org_members 与 org_invites 的相对序
// 按命令形态分别声明（不是一条全局序）：
//   - accept：org_invites（LockOrgInviteByToken FOR UPDATE）→ org_members（插/激活），
//     users 的 FK KEY SHARE 在语句末尾 = users 最后；
//   - owner 命令（create/resend/revoke）：org_members（LockOrgOwner 复核）→ org_invites。
//
// 两条路径都以 organizations FOR UPDATE 开局 ⇒ 同组织不可能交错，不存在
// 「先锁 org_members 再锁 org_invites」与反向路径并存的环。
//
// # 邮件失败不阻断
//
// 邀请先落库（事务提交）再投递：mail 未配置/队列满 ⇒ email_sent=false + WARN，
// 邀请仍然有效、可 resend。邮件不是邀请有效性的前置。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/storeerr"
	"github.com/is7qin/c3api/pkg/logx"
)

const (
	// orgInviteTTL 邀请默认有效期（7 天；过期后 accept 4xx，行由惰性 expiry 落终态）。
	orgInviteTTL = 7 * 24 * time.Hour
	// orgInviteTokenBytes 明文 token 随机字节数（32 字节 = 256 bit；hex 后 64 字符，
	// 与 token_hash 列宽 64 一致）。
	orgInviteTokenBytes = 32
	// orgInviteTokenMaxLen accept/decline 入参 token 长度上限（含 hex 64 与未来格式余量）。
	orgInviteTokenMaxLen = 128
	// orgInviteExpireBudget 惰性 expiry 事务的**时限预算**（AGENTS 反模式 #5：裸
	// `context.WithoutCancel` 无界——本地写路径必须包上限）。与 OpenPG 注入的
	// lock_timeout=5s 同量级：锁等待/慢查询不会长期占住连接与 goroutine。
	orgInviteExpireBudget = 5 * time.Second
)

// emailNormalized 邮箱折叠口径（唯一实现）：trim + 小写。注册/登录本身**不折叠**
// （users.email 按用户输入存储），所以邀请与收件人校验（accept/decline）必须两边都过
// 这个函数；`email_normalized` 列存的也是它的输出。
//
// 收件人面的「另一侧」由 SQL 的 `lower(btrim(email))` 表达（repository
// UsersByNormalizedEmail，读点唯一在 orgInviteRecipient）——两处是同一口径的
// Go/SQL 两种书写，不是两份判据：写 `email_normalized` 的地方只有一个（本函数），
// 读 users 的地方只有一个（UsersByNormalizedEmail）。门禁：service 里 invite 面只许
// 经这两条路径比对邮箱。
func emailNormalized(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// errOrgInviteExpired 事务内「邀请已过期」结论：事务回滚后由 expireOrgInvite 在独立
// 短事务里落 expired 终态；对外是 400（ErrInvalidInput）。
var errOrgInviteExpired = fmt.Errorf("%w: invitation expired", ErrInvalidInput)

// orgInviteRecipient 校验「按 token 锁定的邀请」的收件人 = 当前登录用户——accept 与
// decline **共用**的唯一判据（禁止在任一端复制第二份邮箱比较）：
//
//   - 账号集经 `tx.UsersByNormalizedEmail` 读（`lower(btrim(email))`，与 FOR UPDATE
//     的邀请行同一事务连接；事务后态，并发改邮箱/并发接受都在行锁之后串联）；
//   - 不含当前用户 ⇒ 404「invitation not found」（不区分「不存在」与「不是给你的」，
//     防枚举）；
//   - 含**多个**账号 ⇒ 409 歧义 fail-closed：`users.email` 唯一键大小写敏感，注册
//     验证关闭时任何人都能注册大小写变体；歧义是数据/身份面事实，交给管理员清理，
//     不按 id/时间任选其一（F2）。
//
// 为什么 decline 也要同一判据（N1）：decline 不授予任何权限、不建成员行，但会把邀请
// 落到 declined 终态——大小写变体账号因此可以「拒掉别人邮箱的邀请」（griefing：无
// 数据授权，但影响可用性，原收件人无法再接受）。accept/decline 在收件人身份上必须同构。
func orgInviteRecipient(ctx context.Context, tx repository.TxStore, inv *domain.OrgInvite, userID int64) error {
	matched, err := tx.UsersByNormalizedEmail(ctx, inv.EmailNormalized)
	if err != nil {
		return err
	}
	if !slices.Contains(matched, userID) {
		return fmt.Errorf("%w: invitation not found", ErrNotFound)
	}
	if len(matched) > 1 {
		return fmt.Errorf("%w: 邮箱歧义，请联系管理员（多个账号使用同一邮箱的大小写变体）", ErrConflict)
	}
	return nil
}

// newOrgInviteToken 生成明文 token + 库内 sha256 hex（hashCode 是既有唯一实现）。
func newOrgInviteToken() (plain, shaHex string, err error) {
	buf := make([]byte, orgInviteTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	plain = hex.EncodeToString(buf)
	return plain, hashCode(plain), nil
}

// ListOrgInvites 组织邀请列表（owner 面 GET /api/user/org/invites）。
func (s *Service) ListOrgInvites(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgInvite, int64, error) {
	if orgID <= 0 {
		return nil, 0, ErrNotFound
	}
	const maxLimit = 200 // 无参数时保持原先的 200 条窗口。
	if limit <= 0 || limit > maxLimit {
		limit = maxLimit
	}
	rows, total, err := s.store.ListOrgInvites(ctx, orgID, limit, max(0, offset))
	if err != nil {
		return nil, 0, mapRepoErr(err)
	}
	return rows, total, nil
}

// CreateOrgInvite 创建邀请（POST /api/user/org/invites）。返回 (邀请, 邮件是否投递成功)。
//
// 重复判定（部分唯一索引 `org_invites_pending` 兜底）：
//   - 同组织同邮箱已有**未过期** pending ⇒ 409（幂等创建不是本端点的语义；resend 才是）；
//   - 已有 pending 但**已过期**（惰性 expiry 还没落终态）⇒ 复用同一行刷新 token/expires
//     （否则部分唯一索引会让它永久挡住重新邀请）;
//   - 该邮箱已是本组织 active 成员 ⇒ 409。
func (s *Service) CreateOrgInvite(ctx context.Context, orgID, actorID int64, email string) (*domain.OrgInvite, bool, error) {
	if orgID <= 0 || actorID <= 0 {
		return nil, false, ErrNotFound
	}
	email = strings.TrimSpace(email)
	if !validEmail(email) {
		return nil, false, ErrInvalidInput
	}
	normalized := emailNormalized(email)
	org, err := s.organizationLive(ctx, orgID)
	if err != nil {
		return nil, false, err
	}
	plain, shaHex, err := newOrgInviteToken()
	if err != nil {
		return nil, false, err
	}
	tokenHash := shaHex
	expiresAt := time.Now().Add(orgInviteTTL)
	var inv *domain.OrgInvite
	txErr := s.orgFundPolicyTx(ctx, orgID, func(tx repository.TxStore) error {
		if err := tx.LockOrgOwner(ctx, orgID, actorID); err != nil {
			return err
		}
		// F4：重复/已成员判定必须走**同一事务连接**（tx 面）。经 s.store 的池面会
		// 在事务已持 organizations 行锁时申请第二个池连接 ⇒ MaxConns 打满时与等锁
		// 方互等（PG 死锁检测看不见的 Go 侧死锁）。tx 面读到的是本事务快照，
		// 兜底仍是 org_invites_pending 部分唯一索引（23505 ⇒ 409）。
		member, err := tx.OrgMemberEmailActive(ctx, orgID, normalized)
		if err != nil {
			return err
		}
		if member {
			return fmt.Errorf("%w: email is already an active member", ErrConflict)
		}
		existing, err := tx.GetPendingOrgInvite(ctx, orgID, normalized)
		switch {
		case err == nil && time.Now().Before(existing.ExpiresAt):
			return fmt.Errorf("%w: pending invitation already exists", ErrConflict)
		case err == nil:
			// 过期未落终态：复用同一 pending 行（部分唯一索引的唯一出路）。
			inv, err = tx.ResendOrgInvite(ctx, orgID, existing.ID, tokenHash, expiresAt)
		case errors.Is(err, storeerr.ErrNotFound):
			inv, err = tx.CreateOrgInvite(ctx, orgID, normalized, tokenHash, actorID, expiresAt)
		}
		if err != nil {
			return err
		}
		return tx.InsertOrgAudit(ctx, &domain.OrgAuditEntry{
			OrgID: orgID, ActorID: actorID, Action: domain.OrgAuditActionInviteCreate,
		})
	})
	if txErr != nil {
		return nil, false, mapOrgWriteErr(txErr)
	}
	sent := s.enqueueInviteMail(ctx, inv, org.Name, plain)
	s.log.Info("organization invite created", logx.Int64("org_id", orgID),
		logx.Int64("invite_id", inv.ID), logx.Int64("actor_id", actorID),
		logx.Bool("email_sent", sent))
	return inv, sent, nil
}

// ResendOrgInvite 重发邀请（POST /api/user/org/invites/{id}/resend）：复用同一
// pending 行刷新 token/expires（部分唯一索引的结构前提），返回 (邀请, email_sent)。
func (s *Service) ResendOrgInvite(ctx context.Context, orgID, actorID, inviteID int64) (*domain.OrgInvite, bool, error) {
	if orgID <= 0 || actorID <= 0 || inviteID <= 0 {
		return nil, false, ErrNotFound
	}
	org, err := s.organizationLive(ctx, orgID)
	if err != nil {
		return nil, false, err
	}
	cur, err := s.store.GetOrgInvite(ctx, orgID, inviteID)
	if err != nil {
		return nil, false, mapRepoErr(err)
	}
	if cur.Status != domain.OrgInviteStatusPending {
		return nil, false, fmt.Errorf("%w: invitation is not pending", ErrConflict)
	}
	plain, shaHex, err := newOrgInviteToken()
	if err != nil {
		return nil, false, err
	}
	expiresAt := time.Now().Add(orgInviteTTL)
	var inv *domain.OrgInvite
	txErr := s.orgFundPolicyTx(ctx, orgID, func(tx repository.TxStore) error {
		if err := tx.LockOrgOwner(ctx, orgID, actorID); err != nil {
			return err
		}
		var err error
		inv, err = tx.ResendOrgInvite(ctx, orgID, inviteID, shaHex, expiresAt)
		return err
	})
	if txErr != nil {
		return nil, false, mapOrgWriteErr(txErr)
	}
	sent := s.enqueueInviteMail(ctx, inv, org.Name, plain)
	s.log.Info("organization invite resent", logx.Int64("org_id", orgID),
		logx.Int64("invite_id", inviteID), logx.Bool("email_sent", sent))
	return inv, sent, nil
}

// RevokeOrgInvite 撤销邀请（DELETE /api/user/org/invites/{id}）：pending → revoked
// 终态 + 审计行（invite_revoke）。已落终态的邀请 → 409。
func (s *Service) RevokeOrgInvite(ctx context.Context, orgID, actorID, inviteID int64) (*domain.OrgInvite, error) {
	if orgID <= 0 || actorID <= 0 || inviteID <= 0 {
		return nil, ErrNotFound
	}
	var inv *domain.OrgInvite
	txErr := s.orgFundPolicyTx(ctx, orgID, func(tx repository.TxStore) error {
		if err := tx.LockOrgOwner(ctx, orgID, actorID); err != nil {
			return err
		}
		var err error
		if inv, err = tx.RevokeOrgInvite(ctx, orgID, inviteID); err != nil {
			return err
		}
		return tx.InsertOrgAudit(ctx, &domain.OrgAuditEntry{
			OrgID: orgID, ActorID: actorID, Action: domain.OrgAuditActionInviteRevoke,
		})
	})
	if txErr != nil {
		return nil, mapOrgWriteErr(txErr)
	}
	s.log.Info("organization invite revoked", logx.Int64("org_id", orgID),
		logx.Int64("invite_id", inviteID), logx.Int64("actor_id", actorID))
	return inv, nil
}

// ListMyInvitations 发给我的 pending 邀请（GET /api/user/me/invitations）。
func (s *Service) ListMyInvitations(ctx context.Context, userID int64) ([]*domain.MyInvitation, error) {
	user, err := s.store.GetUser(ctx, userID)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	rows, err := s.store.ListMyInvitations(ctx, emailNormalized(user.Email))
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return rows, nil
}

// orgInviteLocator accept/decline 的**定位**步骤（两条路径的唯一汇合点）：
// 入参是 openapi 契约面的二选一（`inviteID > 0` 或 `token != ""`），返回
// `(orgID, tokenHash)` 供后续事务闭包使用。
//
// 判据纪律（**这是整个 id 支持的边界**）：
//   - 「恰一」在此判定：都缺或都给 ⇒ ErrInvalidInput（400）。handler 只搬运，不重复判；
//   - `{id}` 分支**只**经 `GetOrgInviteRef` 无锁读 `(org_id, token_hash)`，**不做任何
//     授权判定**，也不碰邮箱/状态/过期；缺失 ⇒ 404；
//   - `{token}` 分支仍走原来的 `GetOrgInviteByToken`（明文 → sha256 → 无锁读定位 org_id）；
//   - 两条分支返回后由调用方进**同一个** `orgFundPolicyTx` 闭包，权威判据（
//     `orgInviteRecipient` + pending + 过期）在闭包里对 FOR UPDATE 行重做。
//
// 因此「按 id 枚举」拿不到任何额外信息：他人的 id 要么 404（行不存在），要么在闭包里
// 被收件人判据判成 404——与 token 路径逐字同码。
func (s *Service) orgInviteLocator(ctx context.Context, inviteID int64, token string) (orgID int64, tokenHash string, err error) {
	token = strings.TrimSpace(token)
	switch {
	case inviteID > 0 && token != "":
		// 都给 ⇒ 歧义：不猜用户意图（猜错一侧就是「以为按 id 其实按 token」）。
		return 0, "", ErrInvalidInput
	case inviteID > 0:
		ref, err := s.store.GetOrgInviteRef(ctx, inviteID)
		if err != nil {
			return 0, "", mapRepoErr(err)
		}
		return ref.OrgID, ref.TokenHash, nil
	case token != "":
		if len(token) > orgInviteTokenMaxLen {
			return 0, "", ErrInvalidInput
		}
		hash := hashCode(token)
		// 无锁读**只**为定位 org_id；权威校验在事务内对 FOR UPDATE 行重做。
		inv, err := s.store.GetOrgInviteByToken(ctx, hash)
		if err != nil {
			return 0, "", mapRepoErr(err)
		}
		return inv.OrgID, hash, nil
	default:
		// 都缺 ⇒ 无从定位（400，不是 404：请求形状错）。
		return 0, "", ErrInvalidInput
	}
}

// AcceptInvitation 接受邀请（POST /api/user/me/invitations/accept；`id` 或 `token` 恰一）。
//
// 校验顺序（**全部在事务内**、以 `LockOrgInviteByToken` 的 FOR UPDATE 行为锚）：
// 邀请存在 → 登录邮箱 == email_normalized（不符 404，杜绝抢注）→ 状态 pending
// （否则 409）→ 未过期（否则落 expired 终态 + 400）→ 成员落库（role 恒 member）
// → 状态 accepted + accepted_at → 审计。
//
// 定位（token 或 id）在 `orgInviteLocator` 里完成，**之后闭包只有一份**：
// `{id}` 分支与 `{token}` 分支共用本函数下面这段事务闭包（r3 的硬约束：同一闭包、
// 不复写判据）。门禁 `TestAcceptEmailCheckInsideTx` / `TestOrgInviteRecipientSingleImplementation`
// 据此仍要求「本函数恰 1 个事务闭包」「`orgInviteRecipient` 恰 2 调用」。
//
// **登录邮箱校验必须与写在同一事务**（spec §9.3/brief §三 冻结句，复验 F3）：
// 事务外只做「按 token/id 定位 org_id」的无锁读；事务内用
// `tx.UsersByNormalizedEmail`（与锁定邀请行同一连接）把登录用户放进
// `lower(btrim(email)) = email_normalized` 的账号集——账号集是多条 SQL 也读不到的
// 「事务后态」判据（并发改邮箱/并发接受都在行锁之后串联）。
//
// ✗ 不要退回「事务外 GetUser + 比 emailNormalized」：那会让校验与写分处两个连接、
// 校验后状态可变（复验 l 的变异就靠本注释下的 AST 门 TestAcceptEmailCheckInsideTx
// 才拦得住）。
//
// # 收件人判据 = orgInviteRecipient（accept/decline 唯一实现）
//
// 匹配口径是 `lower(btrim(users.email))`，而 `users.email` 的唯一键**大小写敏感** ⇒
// 同一 email_normalized 可能对应多个账号（注册验证关闭时任何人都能注册大小写变体）。
// 这种歧义下 accept **409**（"邮箱歧义，请联系管理员"），不得按 id/时间任选其一；
// 本人面列表仍按折叠口径照常展示（可见 ≠ 可抢注）。decline 用**同一** helper（F2 的
// 抢注保护 + N1 的 griefing 保护），不得各写一份比较。
func (s *Service) AcceptInvitation(ctx context.Context, userID, inviteID int64, token string) (*domain.MyInvitationAcceptance, error) {
	if userID <= 0 {
		return nil, ErrInvalidInput
	}
	orgID, hash, err := s.orgInviteLocator(ctx, inviteID, token)
	if err != nil {
		return nil, err
	}
	org, err := s.organizationLive(ctx, orgID)
	if err != nil {
		return nil, err
	}
	// inv 在闭包内落到锁定行（过期分支要拿它的 id 落 expired 终态、日志要 org_id/invite_id）。
	var inv *domain.OrgInvite
	txErr := s.orgFundPolicyTx(ctx, orgID, func(tx repository.TxStore) error {
		locked, err := tx.LockOrgInviteByToken(ctx, orgID, hash)
		if err != nil {
			return err
		}
		inv = locked
		// F3 + F2：事务内收件人判据（折叠邮箱账号集 + 歧义 409），与 decline 共用
		// orgInviteRecipient——不在这里再写一份比较（结构门 TestAcceptEmailCheckInsideTx）。
		if err := orgInviteRecipient(ctx, tx, locked, userID); err != nil {
			return err
		}
		if locked.Status != domain.OrgInviteStatusPending {
			return fmt.Errorf("%w: invitation is no longer pending", ErrConflict)
		}
		if time.Now().After(locked.ExpiresAt) {
			return errOrgInviteExpired
		}
		if _, err := tx.AcceptOrgInviteMembership(ctx, orgID, locked.ID, userID); err != nil {
			return err
		}
		if _, err := tx.MarkOrgInviteStatus(ctx, orgID, locked.ID, domain.OrgInviteStatusAccepted); err != nil {
			return err
		}
		return tx.InsertOrgAudit(ctx, &domain.OrgAuditEntry{
			OrgID: orgID, ActorID: userID,
			Action: domain.OrgAuditActionInviteAccept, TargetUserID: &userID,
		})
	})
	if txErr != nil {
		if errors.Is(txErr, errOrgInviteExpired) {
			// 过期是 4xx 结论；行落 expired 终态由独立短事务完成（本事务已回滚，
			// 见 expireOrgInvite：脱离请求取消 + 5s 预算）。
			s.expireOrgInvite(ctx, orgID, inv.ID)
		}
		return nil, mapOrgWriteErr(txErr)
	}
	// 成员集合变化 ⇒ 政策域 + 授权快照（Users）双失效。
	s.invalidateOrgMembership(ctx)
	s.log.Info("organization invitation accepted", logx.Int64("org_id", orgID),
		logx.Int64("user_id", userID), logx.Int64("invite_id", inv.ID))
	return &domain.MyInvitationAcceptance{OrgName: org.Name, Role: domain.OrgRoleMember}, nil
}

// DeclineInvitation 拒绝邀请（POST /api/user/me/invitations/decline；`id` 或 `token` 恰一）：
// pending → declined 终态；返回组织名（契约回执）。
//
// 形状与 AcceptInvitation 同构（定位走同一个 `orgInviteLocator`，权威校验全部在
// orgFundPolicyTx 闭包内、以 FOR UPDATE 邀请行为锚）：收件人判据 = **同一** helper
// `orgInviteRecipient`（折叠邮箱账号集 + 大小写变体歧义 409）。decline 不授权、不建
// 成员行，但「把别人邀请拒掉」是大小写变体账号可用的 griefing（邀请落终态后原收件人
// 无法再接受），所以收件人校验必须与 accept 一样 fail-closed（N1）。
func (s *Service) DeclineInvitation(ctx context.Context, userID, inviteID int64, token string) (string, error) {
	if userID <= 0 {
		return "", ErrInvalidInput
	}
	orgID, hash, err := s.orgInviteLocator(ctx, inviteID, token)
	if err != nil {
		return "", err
	}
	org, err := s.organizationLive(ctx, orgID)
	if err != nil {
		return "", err
	}
	var inv *domain.OrgInvite
	txErr := s.orgFundPolicyTx(ctx, orgID, func(tx repository.TxStore) error {
		locked, err := tx.LockOrgInviteByToken(ctx, orgID, hash)
		if err != nil {
			return err
		}
		inv = locked
		// N1：与 accept 同一收件人判据（不得复制第二份邮箱比较）。
		if err := orgInviteRecipient(ctx, tx, locked, userID); err != nil {
			return err
		}
		if locked.Status != domain.OrgInviteStatusPending {
			return fmt.Errorf("%w: invitation is no longer pending", ErrConflict)
		}
		if time.Now().After(locked.ExpiresAt) {
			return errOrgInviteExpired
		}
		_, err = tx.MarkOrgInviteStatus(ctx, orgID, locked.ID, domain.OrgInviteStatusDeclined)
		return err
	})
	if txErr != nil {
		if errors.Is(txErr, errOrgInviteExpired) {
			// 与 accept 同形：事务已回滚，过期终态由独立短事务落库（脱离请求取消 +
			// 5s 预算，见 expireOrgInvite）。
			s.expireOrgInvite(ctx, orgID, inv.ID)
		}
		return "", mapOrgWriteErr(txErr)
	}
	s.log.Info("organization invitation declined", logx.Int64("org_id", orgID),
		logx.Int64("user_id", userID), logx.Int64("invite_id", inv.ID))
	return org.Name, nil
}

// expireOrgInvite 惰性 expiry（best-effort，独立短事务）：pending 且已过期 ⇒
// status='expired'。失败只 WARN——accept 的 4xx 结论不依赖它（行仍是 pending 时
// 下一次 create 会走 resend 复用路径）。
//
// ctx 纪律（AGENTS 反模式 #5）：调用点的事务**已回滚**、行终态仍要落 ⇒ 先脱离请求
// 取消（客户端断连不该让状态机停在中态）；但裸 WithoutCancel 是无界的——本地写路径
// 一律包预算（orgInviteExpireBudget=5s，与 lock_timeout 同量级）。
func (s *Service) expireOrgInvite(ctx context.Context, orgID, inviteID int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orgInviteExpireBudget)
	defer cancel()
	err := s.orgFundPolicyTx(ctx, orgID, func(tx repository.TxStore) error {
		_, err := tx.MarkOrgInviteStatus(ctx, orgID, inviteID, domain.OrgInviteStatusExpired)
		return err
	})
	if err != nil && !errors.Is(err, ErrConflict) {
		s.log.Warn("organization invite expiry failed", logx.Int64("org_id", orgID),
			logx.Int64("invite_id", inviteID), logx.Error(err))
	}
}

// enqueueInviteMail 投递邀请邮件（best-effort）：mail 未配置/入队失败 ⇒ false + WARN，
// **不阻断**已提交的邀请（可 resend）。明文 token 只在这里出现一次（不写日志）。
func (s *Service) enqueueInviteMail(ctx context.Context, inv *domain.OrgInvite, orgName, token string) bool {
	if inv == nil {
		return false
	}
	if _, _, _, _, _, _, ok := s.mailConfig(); !ok {
		return false
	}
	if s.mailEnqueue == nil {
		return false
	}
	err := s.mailEnqueue.Enqueue(MailSendTask{
		To:          inv.EmailNormalized,
		Purpose:     domain.EmailTemplateInvite,
		Token:       token,
		OrgName:     orgName,
		ExpiresDays: int(orgInviteTTL / (24 * time.Hour)),
	})
	if err != nil {
		s.log.Warn("organization invite mail enqueue failed",
			logx.Int64("org_id", inv.OrgID), logx.Int64("invite_id", inv.ID), logx.Error(err))
		return false
	}
	return true
}
