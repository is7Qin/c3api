// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// org_invites_repo.go 组织**邀请**持久面（spec 2026-12-12-org-shared-balance
// §4.5 / §9.3，P4；迁移 0019）。
//
// 与政策轴（org_repo.go）、资金轴（org_funds_repo.go）同一个 *OrgRepo 载体。
// 写面原语只在 `repository.TxStore` 面（事务归属调用方 = service 的
// `orgFundPolicyTx`，首语句 `LockOrganization`）。K7′ 全序里 **organizations 恒为首**；
// org_members 与 org_invites 的相对序按命令形态分别落（不是一条全局序）：
//   - accept：org_invites（LockOrgInviteByToken FOR UPDATE）→ org_members（插/激活），
//     users 的 FK KEY SHARE 在语句末尾 = users 最后；
//   - owner 命令（create/resend/revoke）：org_members（LockOrgOwner 复核）→ org_invites。
//
// 所有邀请写事务都以 organizations FOR UPDATE 开局 ⇒ 同组织完全串行、两条形态不可能
// 交错 ⇒ 无环（P4 设计评审 §4.5-2 的注释漂移订正）。
//
// **token 不是授权判据、id 更不是定位授权**：token_hash 唯一索引 + 明文 token 只出现在
// 邀请邮件里；收件人判据只有一条（service 的 `orgInviteRecipient`，按登录邮箱折叠匹配）。
// `{id}` 分支只用 `GetOrgInviteRef` 读出 `(org_id, token_hash)` 去喂同一个事务闭包。
// 状态机 pending → accepted|declined|revoked|expired；resend 只刷新 pending 行的
// token/expires_at（部分唯一索引 `(org_id, email_normalized) WHERE status='pending'`
// 兜底并发重复邀请 ⇒ 23505 ⇒ service 映射 409）。
//
// `org_audit_log` 的 SQL 写点共**三处**（只有最后一处不过 `Valid()`）：
//   - 本文件的 `InsertOrgAudit`（邀请动作 + org_owner_repo.go 的资金/成员动作都经它，
//     自带 `Action.Valid()` 形状校验）；
//   - org_owner_repo.go 的 `PatchOrganizationAudited` CTE（`org_patch`，**直写 INSERT**
//     但原语自己在写前执行 `if !action.Valid()`）；
//   - `org_repo.go` 的 `CreateOrganizationForOwner` CTE（自建组织 `org_create`，单语句
//     CTE 里**直写 INSERT**，传编译期常量、**不过** `Valid()`；该常量的形状由
//     `domain.TestOrgAuditActionVocabularyShape` 钉住）。
// action 是形状 CHECK，词表在 domain.OrgAuditAction*（别处写字面量 = 拼错没人拦）。

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/is7qin/c3api/internal/domain"
)

// orgInviteColumns 邀请行列序的唯一清单（SELECT/RETURNING 共用）。
const orgInviteColumns = `id, org_id, email_normalized, invited_by, status, token_hash,
	expires_at, accepted_at, created_at, updated_at`

// orgInviteListLimit 本人面待处理邀请列表上限。
const orgInviteListLimit = 200

// ListOrgInvites 组织全部状态的邀请（owner 面）。越界时末行仅携带同一快照的总数，不入页。
func (r *OrgRepo) ListOrgInvites(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgInvite, int64, error) {
	rows, err := r.query(ctx, `WITH scoped AS NOT MATERIALIZED (
		SELECT id, email_normalized, invited_by, status, expires_at, accepted_at, created_at
		FROM public.org_invites WHERE org_id = $1
	), totals AS (SELECT count(*) AS total FROM scoped)
	SELECT scoped.*, total FROM scoped CROSS JOIN totals
	ORDER BY id DESC LIMIT $2 OFFSET (SELECT LEAST($3, GREATEST(total - 1, 0)) FROM totals)`,
		[]any{orgID, limit, offset})
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var total int64
	out := make([]*domain.OrgInvite, 0, 16)
	for rows.Next() {
		inv := &domain.OrgInvite{OrgID: orgID}
		if err := rows.Scan(&inv.ID, &inv.EmailNormalized, &inv.InvitedBy, &inv.Status,
			&inv.ExpiresAt, &inv.AcceptedAt, &inv.CreatedAt, &total); err != nil {
			return nil, 0, err
		}
		if int64(offset) < total {
			out = append(out, inv)
		}
	}
	return out, total, rows.Err()
}

// ListMyInvitations 发给当前登录邮箱的 pending 邀请（本人面；org_name JOIN 回来）。
// 邮箱折叠口径 = `lower(trim(email))`（与 service 的 emailNormalized 同一判据）。
//
// 只回 `status='pending'`（提示条只列还能操作的邀请），并回**邀请 id**——它是会话面
// 提示条的定位键（accept/decline 的 `{id}` 分支）；可见 ≠ 可抢注，授权仍在 service 的
// `orgInviteRecipient`（见 domain.MyInvitation 的注释）。
func (r *OrgRepo) ListMyInvitations(ctx context.Context, emailNormalized string) ([]*domain.MyInvitation, error) {
	rows, err := r.query(ctx,
		`SELECT i.id, i.org_id, o.name, i.status, i.expires_at, i.created_at
		 FROM public.org_invites i
		 JOIN public.organizations o ON o.id = i.org_id
		 WHERE i.email_normalized = $1 AND i.status = 'pending'
		 ORDER BY i.created_at DESC, i.id DESC LIMIT $2`, []any{emailNormalized, orgInviteListLimit})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*domain.MyInvitation, 0, 8)
	for rows.Next() {
		var m domain.MyInvitation
		if err := rows.Scan(&m.ID, &m.OrgID, &m.OrgName, &m.Status, &m.ExpiresAt, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &m)
	}
	return out, rows.Err()
}

// GetOrgInviteRef 按邀请 id 读**定位投影** `(org_id, token_hash)`（无锁；accept/decline
// 的 `{id}` 分支专用）。
//
// 判据边界（结构性，不是注释习惯）：本方法**不做任何授权判定**，也不回邮箱/状态/过期
// 时间——调用方拿到它只能做两件事：① 用 org_id 进事务（`LockOrganization` 锚）；② 把
// token_hash 交给与 token 路径**同一个**闭包里的 `LockOrgInviteByToken`。收件人校验、
// pending 判定、过期判定与状态迁移全部在那个闭包里（唯一判据 `orgInviteRecipient`）。
// 缺失 → ErrNotFound（对外仍是 404，不区分「不存在」与「不是给你的」）。
func (r *OrgRepo) GetOrgInviteRef(ctx context.Context, inviteID int64) (*domain.OrgInviteRef, error) {
	rows, err := r.query(ctx,
		`SELECT id, org_id, token_hash FROM public.org_invites WHERE id = $1`, []any{inviteID})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: org invite id=%d", ErrNotFound, inviteID)
	}
	var ref domain.OrgInviteRef
	if err := rows.Scan(&ref.ID, &ref.OrgID, &ref.TokenHash); err != nil {
		return nil, err
	}
	return &ref, nil
}

// GetOrgInviteByToken 按 token_hash 读邀请（**无锁**；accept/decline 的第一次读，
// 用来定位 org_id——之后在事务内 `LockOrganization` 再 `LockOrgInviteByToken`
// 重新校验，读面无锁不构成授权依据）。缺失 → ErrNotFound。
func (r *OrgRepo) GetOrgInviteByToken(ctx context.Context, tokenHash string) (*domain.OrgInvite, error) {
	rows, err := r.query(ctx,
		`SELECT `+orgInviteColumns+` FROM public.org_invites WHERE token_hash = $1`, []any{tokenHash})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: org invite token", ErrNotFound)
	}
	return scanOrgInvite(rows)
}

// --- 写面原语（**调用方事务内**执行：service.orgFundPolicyTx） ---

// CreateOrgInvite 新建 pending 邀请。tokenHash 是服务端生成的 sha256 hex。
// 23505（`org_invites_pending` 部分唯一索引：同组织同邮箱已有 pending）→ ErrConflict。
func (r *OrgRepo) CreateOrgInvite(ctx context.Context, orgID int64, emailNormalized, tokenHash string, invitedBy int64, expiresAt time.Time) (*domain.OrgInvite, error) {
	rows, err := r.query(ctx,
		`INSERT INTO public.org_invites (org_id, email_normalized, invited_by, token_hash, expires_at)
		 VALUES ($1, $2, $3, $4, $5) RETURNING `+orgInviteColumns,
		[]any{orgID, emailNormalized, invitedBy, tokenHash, expiresAt})
	if err != nil {
		return nil, orgWriteErr("create org invite", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("create org invite: %w", err)
		}
		return nil, fmt.Errorf("create org invite: no row returned")
	}
	return scanOrgInvite(rows)
}

// ResendOrgInvite 刷新 pending 邀请的 token/expires_at（复用同一行：部分唯一索引
// 保证 `(org, email)` 只有一条 pending）。非 pending → ErrConflict（409）。
func (r *OrgRepo) ResendOrgInvite(ctx context.Context, orgID, inviteID int64, tokenHash string, expiresAt time.Time) (*domain.OrgInvite, error) {
	rows, err := r.query(ctx,
		`UPDATE public.org_invites
		 SET token_hash = $3, expires_at = $4, updated_at = now()
		 WHERE org_id = $1 AND id = $2 AND status = 'pending'
		 RETURNING `+orgInviteColumns, []any{orgID, inviteID, tokenHash, expiresAt})
	if err != nil {
		return nil, orgWriteErr("resend org invite", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("resend org invite: %w", err)
		}
		return nil, fmt.Errorf("%w: org invite id=%d is not pending", ErrConflict, inviteID)
	}
	return scanOrgInvite(rows)
}

// RevokeOrgInvite 撤销 pending 邀请（status=revoked 终态）。非 pending → ErrConflict。
func (r *OrgRepo) RevokeOrgInvite(ctx context.Context, orgID, inviteID int64) (*domain.OrgInvite, error) {
	rows, err := r.query(ctx,
		`UPDATE public.org_invites SET status = 'revoked', updated_at = now()
		 WHERE org_id = $1 AND id = $2 AND status = 'pending'
		 RETURNING `+orgInviteColumns, []any{orgID, inviteID})
	if err != nil {
		return nil, orgWriteErr("revoke org invite", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("revoke org invite: %w", err)
		}
		return nil, fmt.Errorf("%w: org invite id=%d is not pending", ErrConflict, inviteID)
	}
	return scanOrgInvite(rows)
}

// LockOrgInviteByToken 事务内按 token 锁邀请行（FOR UPDATE）：accept/decline 的
// 权威读——email 校验、状态、过期判定都基于这一行（无锁的 GetOrgInviteByToken
// 只用于定位 org_id）。缺失 → ErrNotFound。
func (r *OrgRepo) LockOrgInviteByToken(ctx context.Context, orgID int64, tokenHash string) (*domain.OrgInvite, error) {
	rows, err := r.query(ctx,
		`SELECT `+orgInviteColumns+` FROM public.org_invites
		 WHERE org_id = $1 AND token_hash = $2 FOR UPDATE`, []any{orgID, tokenHash})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: org invite token", ErrNotFound)
	}
	return scanOrgInvite(rows)
}

// MarkOrgInviteStatus 状态迁移（终态）：accepted 时同时写 accepted_at。
// caller 已持行锁并校验过 pending，所以这里的 `status='pending'` 是纵深防御；
// 0 行 ⇒ ErrConflict（并发重复 accept/decline 的输家）。
//
// **expired 的判据下沉到语句**（P4 设计评审 D3 的竞态修复）：惰性 expiry 跑在
// accept/decline 事务**回滚之后**的独立短事务里，而同一行可能已被并发的 resend /
// create 的「过期 pending 复用」路径续期到未来——只按 `status='pending'` 迁移会把一条
// **刚续期有效**的邀请标成 expired（用户拿新 token accept 得 409，owner 只能再
// resend）。因此 expired 分支多一个时间谓词 `expires_at <= now()`：0 行 ⇒ ErrConflict，
// service 的 expireOrgInvite 把它当良性 no-op（行已续期或已落终态）。
//
// 时间谓词用 `now()`（事务开始时刻）而不是 clock_timestamp()：等待 organizations 行锁
// 期间 `now()` 可能早于并发 resend 的提交时间 ⇒ 谓词只可能**偏保守**（不误杀），
// 代价是极端交错下真过期行留到下一次 accept 再落终态——正是我们要的方向。
// accepted/declined 不受影响（expired 分支以外的迁移不附加时间条件）。
func (r *OrgRepo) MarkOrgInviteStatus(ctx context.Context, orgID, inviteID int64, status domain.OrgInviteStatus) (*domain.OrgInvite, error) {
	if status == domain.OrgInviteStatusPending || !status.Valid() {
		return nil, fmt.Errorf("%w: invalid invite status transition", ErrInvalidInput)
	}
	rows, err := r.query(ctx,
		`UPDATE public.org_invites
		 SET status = $3, accepted_at = CASE WHEN $3::varchar = 'accepted' THEN now() ELSE accepted_at END, updated_at = now()
		 WHERE org_id = $1 AND id = $2 AND status = 'pending'
		   AND ($3::varchar <> 'expired' OR expires_at <= now())
		 RETURNING `+orgInviteColumns, []any{orgID, inviteID, string(status)})
	if err != nil {
		return nil, orgWriteErr("mark org invite status", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("mark org invite status: %w", err)
		}
		return nil, fmt.Errorf("%w: org invite id=%d already settled", ErrConflict, inviteID)
	}
	return scanOrgInvite(rows)
}

// --- 审计行（org_audit_log） ---

// InsertOrgAudit 写一条组织审计行（调用方事务内；org 锚已由 LockOrganization 持有）。
// 23505（`org_audit_log_request_key` 部分唯一索引）→ ErrConflict（幂等键纵深防御）。
func (r *OrgRepo) InsertOrgAudit(ctx context.Context, e *domain.OrgAuditEntry) error {
	if e == nil || e.OrgID <= 0 || e.ActorID < 0 || !e.Action.Valid() {
		return fmt.Errorf("%w: invalid org audit entry", ErrInvalidInput)
	}
	if err := r.exec(ctx,
		`INSERT INTO public.org_audit_log
			(org_id, actor_id, action, target_user_id, prev_amount, request_key)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		[]any{e.OrgID, e.ActorID, string(e.Action), anyInt64Ptr(e.TargetUserID),
			anyInt64Ptr(e.PrevAmount), anyStringPtr(e.RequestKey)},
		"insert org audit log"); err != nil {
		return err
	}
	return nil
}

// scanOrgInvite 按 orgInviteColumns 列序读一行。
func scanOrgInvite(rows rowScanner) (*domain.OrgInvite, error) {
	var (
		inv        domain.OrgInvite
		acceptedAt sql.NullTime
	)
	if err := rows.Scan(&inv.ID, &inv.OrgID, &inv.EmailNormalized, &inv.InvitedBy, &inv.Status,
		&inv.TokenHash, &inv.ExpiresAt, &acceptedAt, &inv.CreatedAt, &inv.UpdatedAt); err != nil {
		return nil, err
	}
	if acceptedAt.Valid {
		t := acceptedAt.Time
		inv.AcceptedAt = &t
	}
	return &inv, nil
}

// --- Repository 门面转发（service.OrgInviteStore + repository.TxStore） ---

func (r *Repository) ListOrgInvites(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgInvite, int64, error) {
	return r.Orgs.ListOrgInvites(ctx, orgID, limit, offset)
}

func (r *Repository) ListMyInvitations(ctx context.Context, emailNormalized string) ([]*domain.MyInvitation, error) {
	return r.Orgs.ListMyInvitations(ctx, emailNormalized)
}

func (r *Repository) GetOrgInviteByToken(ctx context.Context, tokenHash string) (*domain.OrgInvite, error) {
	return r.Orgs.GetOrgInviteByToken(ctx, tokenHash)
}

// GetOrgInviteRef 邀请定位投影（无锁、无授权判定；accept/decline 的 `{id}` 分支）。
func (r *Repository) GetOrgInviteRef(ctx context.Context, inviteID int64) (*domain.OrgInviteRef, error) {
	return r.Orgs.GetOrgInviteRef(ctx, inviteID)
}

func (r *Repository) CreateOrgInvite(ctx context.Context, orgID int64, emailNormalized, tokenHash string, invitedBy int64, expiresAt time.Time) (*domain.OrgInvite, error) {
	return r.Orgs.CreateOrgInvite(ctx, orgID, emailNormalized, tokenHash, invitedBy, expiresAt)
}

func (r *Repository) ResendOrgInvite(ctx context.Context, orgID, inviteID int64, tokenHash string, expiresAt time.Time) (*domain.OrgInvite, error) {
	return r.Orgs.ResendOrgInvite(ctx, orgID, inviteID, tokenHash, expiresAt)
}

func (r *Repository) RevokeOrgInvite(ctx context.Context, orgID, inviteID int64) (*domain.OrgInvite, error) {
	return r.Orgs.RevokeOrgInvite(ctx, orgID, inviteID)
}

func (r *Repository) LockOrgInviteByToken(ctx context.Context, orgID int64, tokenHash string) (*domain.OrgInvite, error) {
	return r.Orgs.LockOrgInviteByToken(ctx, orgID, tokenHash)
}

func (r *Repository) MarkOrgInviteStatus(ctx context.Context, orgID, inviteID int64, status domain.OrgInviteStatus) (*domain.OrgInvite, error) {
	return r.Orgs.MarkOrgInviteStatus(ctx, orgID, inviteID, status)
}

func (r *Repository) AcceptOrgInviteMembership(ctx context.Context, orgID, inviteID, userID int64) (*domain.OrgMember, error) {
	return r.Orgs.AcceptOrgInviteMembership(ctx, orgID, inviteID, userID)
}

// GetPendingOrgInvite 同组织同邮箱的 pending 邀请（部分唯一索引保证 ≤1 行）。
// create 前判定：存在且未过期 ⇒ 409 重复；存在但已过期 ⇒ 走 resend 刷新同一行
// （否则部分唯一索引会让「过期未落终态」永久挡住重新邀请）。
func (r *OrgRepo) GetPendingOrgInvite(ctx context.Context, orgID int64, emailNormalized string) (*domain.OrgInvite, error) {
	rows, err := r.query(ctx,
		`SELECT `+orgInviteColumns+` FROM public.org_invites
		 WHERE org_id = $1 AND email_normalized = $2 AND status = 'pending' LIMIT 1`,
		[]any{orgID, emailNormalized})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: pending org invite", ErrNotFound)
	}
	return scanOrgInvite(rows)
}

// OrgMemberEmailActive 该邮箱是否已是本组织 active 成员（邮箱折叠口径 =
// lower(trim(email))，与 service.emailNormalized 同一判据）。
func (r *OrgRepo) OrgMemberEmailActive(ctx context.Context, orgID int64, emailNormalized string) (bool, error) {
	rows, err := r.query(ctx,
		`SELECT EXISTS (
		     SELECT 1 FROM public.org_members m
		     JOIN public.users u ON u.id = m.user_id
		     WHERE m.org_id = $1 AND m.status = 'active'
		       AND lower(btrim(u.email)) = $2)`, []any{orgID, emailNormalized})
	if err != nil {
		return false, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return false, err
		}
		return false, nil
	}
	var exists bool
	if err := rows.Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

// --- Repository 门面转发（repository.TxStore 的邀请创建判定读；事务内同连接） ---

func (r *Repository) GetPendingOrgInvite(ctx context.Context, orgID int64, emailNormalized string) (*domain.OrgInvite, error) {
	return r.Orgs.GetPendingOrgInvite(ctx, orgID, emailNormalized)
}

func (r *Repository) OrgMemberEmailActive(ctx context.Context, orgID int64, emailNormalized string) (bool, error) {
	return r.Orgs.OrgMemberEmailActive(ctx, orgID, emailNormalized)
}

// GetOrgInvite 单条邀请（owner 面读；org 作用域内定位：不属于该组织的 id → ErrNotFound）。
func (r *OrgRepo) GetOrgInvite(ctx context.Context, orgID, inviteID int64) (*domain.OrgInvite, error) {
	rows, err := r.query(ctx,
		`SELECT `+orgInviteColumns+` FROM public.org_invites WHERE org_id = $1 AND id = $2`,
		[]any{orgID, inviteID})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: org invite id=%d", ErrNotFound, inviteID)
	}
	return scanOrgInvite(rows)
}

func (r *Repository) GetOrgInvite(ctx context.Context, orgID, inviteID int64) (*domain.OrgInvite, error) {
	return r.Orgs.GetOrgInvite(ctx, orgID, inviteID)
}
