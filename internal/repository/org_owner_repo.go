// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// org_owner_repo.go 组织 **owner 面** 的持久面（spec 2026-12-12-org-shared-balance
// §9.2 / §19，P4）：组织摘要、成员 roster（只聚合 org 付款行）、成员软删、成员本人面、
// 授权快照装载、以及**转账**（双分录 + 幂等 + K7′ 锁序）。
//
// 与 org_funds_repo.go 的分工：那边是管理面资金原语（credit/debit/write_off/额度），
// 这边是 owner 资金命令。两者共用同一 *OrgRepo 载体与同一 driver；事务归属调用方
// （`repository.TxStore` 面），仓储不自开事务。
//
// # 转账锁序（K7′ 权威序，spec §3 K7′ / §19）
//
//	org_wallets(FOR UPDATE) → organizations(FOR KEY SHARE) → org_members → users
//
// `TransferOrgFunds` 的**前两条语句**就是这条序的前缀（service 的
// `orgFundTransferTx` 不预锁 organizations——钱包先行是 P3 真库裁决：先锁
// organizations FOR UPDATE 会与 org 结算车道的 `org_wallets → organizations`
// 反向成确定性 ABBA，真库复现 40P01；P4 锁序裁决（2026-12-12）的负对照：把本方法
// 变异成 organizations-first 后 `transfer-in × credit` **246/500** 40P01、
// 确定性交错 ×settle/×credit 必现死锁，K7′ 恢复后 0/500。impl-brief §五.0 里
// 「转账首语句与 orgFundPolicyTx 同形（先 LockOrganization）」那句是错误遗留，
// 权威是 spec §3 K7′/§9.3/§19——**不要照 policy 事务改回 O-first**）：
//  1. `SELECT … FROM org_wallets WHERE org_id=$1 FOR UPDATE`（lockOrgWallet）；
//  2. `SELECT id FROM organizations WHERE id=$1 FOR KEY SHARE`（本文件的
//     lockOrganizationKeyShare——**必须在 org_members 之前**：成员行锁先于组织行
//     会与 P1 替换写 `organizations → org_members` 成环）；
//  3. 幂等检查（org_balance_logs.request_key；钱包行已锁 ⇒ 同组织并发同 key 串行）；
//  4. `SELECT role … FROM org_members … FOR UPDATE`（owner 复核，K9）；
//  5. 条件 UPDATE users（**users 永远最后**；条件更新 = NO KEY UPDATE，与 FK 的
//     KEY SHARE 兼容，禁止 FOR UPDATE users）。
//
// 双分录：org 侧 `org_balance_logs(kind=transfer_in|transfer_out)` + 用户侧
// `balance_logs(source=org_transfer)` + `org_audit_log`，全部同事务。
// `in` 先抵应收再入余额（与 credit 同一算式）；`out` 需 `balance >= amount`
// 否则 ErrConflict（409）。任何路径都不得让 balance/receivables 变负——DB CHECK 兜底。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent/balancelog"
)

// isNotFoundErr 判「行不存在」（仓储哨兵；与 storeerr 同值别名）。
func isNotFoundErr(err error) bool { return errors.Is(err, ErrNotFound) }

// --- 读面（常驻 repo） ---

// GetOrgOwnerSummary owner 组织摘要（GET /api/user/org）：组织行 + 钱包 +
// active 成员数 + pending 邀请数，一条语句。组织缺失 → ErrNotFound（404）。
func (r *OrgRepo) GetOrgOwnerSummary(ctx context.Context, orgID int64) (*domain.OrgOwnerSummary, error) {
	rows, err := r.query(ctx,
		`SELECT o.id, o.name, o.status, o.created_by, o.created_at, o.updated_at,
		        w.balance, w.receivables, w.settled_cost_total, w.updated_at,
		        (SELECT COUNT(*) FROM public.org_members m
		          WHERE m.org_id = o.id AND m.status = 'active'),
		        (SELECT COUNT(*) FROM public.org_invites i
		          WHERE i.org_id = o.id AND i.status = 'pending')
		 FROM public.organizations o
		 JOIN public.org_wallets w ON w.org_id = o.id
		 WHERE o.id = $1`, []any{orgID})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: organization id=%d", ErrNotFound, orgID)
	}
	org := &domain.Organization{}
	wallet := &domain.OrgWallet{}
	out := &domain.OrgOwnerSummary{Organization: org, Wallet: wallet}
	if err := rows.Scan(&org.ID, &org.Name, &org.Status, &org.CreatedBy, &org.CreatedAt, &org.UpdatedAt,
		&wallet.Balance, &wallet.Receivables, &wallet.SettledCostTotal, &wallet.UpdatedAt,
		&out.MemberCount, &out.PendingInvites); err != nil {
		return nil, err
	}
	wallet.OrgID = org.ID
	return out, nil
}

// orgRosterSQL 成员 roster 的**唯一**语句（P5 规模硬化 S1：O(成员)、分页）。
//
// **绝不 JOIN/子查询 usage_logs**：用量是 30d 日分区表（1k 成员 × 100 请求/天 ≈
// 300 万行/30d），在 roster 里对全员聚合会把每次翻页变成 30 分区的全量扫（P4 遗留
// 缺陷）。用量走独立的组织报表端点（读聚合桶，K15）。旧方案依赖的
// `usagelog_org_payer_created_at` 部分索引**已删除**（0020 明确不建），不要把它当
// 现有索引引用。门禁：TestOrgRosterPlanTouchesNoUsageLogs（真库 EXPLAIN：计划里不得
// 出现 usage_logs）。
//
// 排序：owner 排前、其余按 user_id（与分页的稳定顺序同源）。
//
// `$4` 是 email 子串模式（`orgSearchPattern` 的产物，`%`/`_` 已转义；ILIKE 带显式
// `ESCAPE '\'`，与 org_repo.go 的 orgListWhere 同一约定——语义与 PG 缺省等价，写出来
// 防后人改模式构造器时静默失配）；NULL = 不过滤
// （org-admin-completeness S3）。用 `$4::text IS NULL OR …` 而不是拼两套 SQL：单常量的
// EXPLAIN 门（org_roster_explain_internal_test.go）因此只需覆盖一种语句形态。
const orgRosterSQL = `SELECT m.user_id, u.email, m.role, m.use_org_balance, m.fallback_personal,
        m.spend_limit_millis, m.spend_used_millis
   FROM public.org_members m
   JOIN public.users u ON u.id = m.user_id
  WHERE m.org_id = $1 AND m.status = 'active'
    AND ($4::text IS NULL OR u.email ILIKE $4 ESCAPE '\')
  ORDER BY (m.role = 'owner') DESC, m.user_id
  LIMIT $2 OFFSET $3`

// orgRosterCountSQL 成员总数（**过滤后**计数，S3）：`q` 非空时按 email 子串过滤，
// 与 orgRosterSQL 同一谓词（total 与 members 同行集是契约）。只数不扫行：
// org_members 的 PK (org_id,user_id) 提供 org_id 前缀范围扫描，status 在索引行上过滤
// ⇒ O(该组织成员数)，JOIN users 只为取 email（无 q 时该 JOIN 不产生行数放大——PK
// 唯一）。
const orgRosterCountSQL = `SELECT COUNT(*)::bigint
   FROM public.org_members m
   JOIN public.users u ON u.id = m.user_id
  WHERE m.org_id = $1 AND m.status = 'active'
    AND ($2::text IS NULL OR u.email ILIKE $2 ESCAPE '\')`

// orgRosterQueryPattern 把 roster 的 `q` 折成查询参数：空串 → NULL（SQL 里 = 不过滤）。
func orgRosterQueryPattern(q string) any {
	if pattern := orgSearchPattern(q); pattern != "" {
		return pattern
	}
	return nil
}

// ListOrgRoster 成员 roster（只列 active 成员；owner 排前，其余按 user_id）。
// 返回当前页与**过滤后的总数**（分页响应需要 total；`limit/offset` 由 service 钳制）。
// `q` 非空 ⇒ 按 `users.email` 大小写不敏感子串过滤（`%`/`_` 已转义）。
func (r *OrgRepo) ListOrgRoster(ctx context.Context, orgID int64, q string, limit, offset int) ([]*domain.OrgRosterMember, int64, error) {
	pattern := orgRosterQueryPattern(q)
	rows, err := r.query(ctx, orgRosterSQL, []any{orgID, limit, offset, pattern})
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]*domain.OrgRosterMember, 0, limit)
	for rows.Next() {
		var m domain.OrgRosterMember
		if err := rows.Scan(&m.UserID, &m.Email, &m.Role, &m.UseOrgBalance, &m.FallbackPersonal,
			&m.SpendLimitMillis, &m.SpendUsedMillis); err != nil {
			return nil, 0, err
		}
		out = append(out, &m)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	countRows, err := r.query(ctx, orgRosterCountSQL, []any{orgID, pattern})
	if err != nil {
		return nil, 0, err
	}
	defer countRows.Close()
	var total int64
	if countRows.Next() {
		if err := countRows.Scan(&total); err != nil {
			return nil, 0, err
		}
	}
	if err := countRows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// orgAuditLogColumns 审计行列序的**唯一**清单（SELECT 与扫描共用；0019/0020 建表列序）。
const orgAuditLogColumns = `id, org_id, actor_id, action, target_user_id, prev_amount, request_key, created_at`

// ListOrgAudit 组织操作审计当前页（GET /api/user/org/audit，
// org-admin-completeness S3）：本组织、`id DESC`（最新在前）、limit/offset 分页。
//
// 读的是**既有列**（`orgAuditLogColumns`），不新增审计表、不做投影裁剪：审计面
// 的价值就是「原样回放谁在什么时候对谁做了什么」。索引 `org_audit_log_org_id`
// （0021）覆盖 org_id 过滤；排序键是 PK `id`。
//
// **不返回 total**：审计面是翻页回看（与 ledger 同构），「本页不满 limit」即末页
// 信号——为一个 O(审计行数) 的 COUNT 再加一次扫描不值得（决定记在 spec §6 S3）。
func (r *OrgRepo) ListOrgAudit(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgAuditEntry, error) {
	rows, err := r.query(ctx,
		`SELECT `+orgAuditLogColumns+` FROM public.org_audit_log
		 WHERE org_id = $1 ORDER BY id DESC LIMIT $2 OFFSET $3`, []any{orgID, limit, offset})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*domain.OrgAuditEntry, 0, limit)
	for rows.Next() {
		var (
			e                        domain.OrgAuditEntry
			targetUserID, prevAmount sql.NullInt64
			requestKey               sql.NullString
		)
		if err := rows.Scan(&e.ID, &e.OrgID, &e.ActorID, &e.Action,
			&targetUserID, &prevAmount, &requestKey, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.TargetUserID = int64Ptr(targetUserID)
		e.PrevAmount = int64Ptr(prevAmount)
		e.RequestKey = nullStringPtr(requestKey)
		out = append(out, &e)
	}
	return out, rows.Err()
}

// ListOrgTransferLogs 转账流水（org_balance_logs 里 transfer_in/transfer_out 的行，
// id 降序）。GET /api/user/org/transfers。
//
// `offset`：与台账同一口径的真分页（spec S3.1；排序键是唯一列 `id`，同秒行不会翻页重复）。
func (r *OrgRepo) ListOrgTransferLogs(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgBalanceLog, error) {
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := r.query(ctx,
		`SELECT `+orgBalanceLogColumns+` FROM public.org_balance_logs
		 WHERE org_id = $1 AND kind IN ($2, $3)
		 ORDER BY id DESC LIMIT $4 OFFSET $5`,
		[]any{orgID, domain.OrgBalanceKindTransferIn, domain.OrgBalanceKindTransferOut, limit, offset})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*domain.OrgBalanceLog, 0, limit)
	for rows.Next() {
		l, err := scanOrgBalanceLog(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// GetMyOrgMembership 成员本人面（GET /api/user/me/org）：**只回自己的**付款/额度
// 事实与角色。无 active 成员资格 → ErrNotFound（404）。
func (r *OrgRepo) GetMyOrgMembership(ctx context.Context, userID int64) (*domain.MyOrgMembership, error) {
	rows, err := r.query(ctx,
		`SELECT role, use_org_balance, fallback_personal, spend_limit_millis, spend_used_millis
		 FROM public.org_members WHERE user_id = $1 AND status = 'active' LIMIT 1`, []any{userID})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: org membership user=%d", ErrNotFound, userID)
	}
	var m domain.MyOrgMembership
	if err := rows.Scan(&m.Role, &m.UseOrgBalance, &m.FallbackPersonal,
		&m.SpendLimitMillis, &m.SpendUsedMillis); err != nil {
		return nil, err
	}
	return &m, nil
}

// LoadOrgMemberships 授权快照（auth.OrgMembershipProvider）的数据源：active 成员
// 事实（user → org + role）。**与 billing 政策域装载（LoadOrgPolicy）分开**：
// 后者面向热路径 payer 决议、不含 role；本方法只服务授权快照（K9 专用快照）。
// 顺序无关（装载后进 map），但 ORDER BY 让同一用户的顺序确定。
func (r *OrgRepo) LoadOrgMemberships(ctx context.Context) ([]domain.OrgMembershipFact, error) {
	rows, err := r.query(ctx,
		`SELECT user_id, org_id, role FROM public.org_members
		 WHERE status = 'active' ORDER BY user_id, org_id`, nil)
	if err != nil {
		return nil, fmt.Errorf("load org memberships: %w", err)
	}
	defer rows.Close()
	out := make([]domain.OrgMembershipFact, 0, 64)
	for rows.Next() {
		var f domain.OrgMembershipFact
		if err := rows.Scan(&f.UserID, &f.OrgID, &f.Role); err != nil {
			return nil, fmt.Errorf("load org memberships: %w", err)
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load org memberships: %w", err)
	}
	return out, nil
}

// --- 写面原语（**调用方事务内**；service 的 orgFundPolicyTx / orgFundTransferTx） ---

// LockOrgWallet 锁钱包行（FOR UPDATE）并返回当前值。**转账事务的首条语句**
// （K7′ 权威序 org_wallets 先行；orgFundWalletTx 的 credit/debit 内部也走它）。
func (r *OrgRepo) LockOrgWallet(ctx context.Context, orgID int64) (*domain.OrgWallet, error) {
	return r.lockOrgWallet(ctx, orgID)
}

// LockOrganizationKeyShare 组织行 FOR KEY SHARE（锁序第二项）：转账在锁钱包之后、
// 锁成员之前取它，使 organizations 的锁早于 org_members（否则与 P1 替换写
// `organizations → org_members` 成确定性 ABBA）。KEY SHARE 与结算侧的同名锁兼容，
// 与 `LockOrganization`（FOR UPDATE，成员类事务用）不是一回事。
func (r *OrgRepo) LockOrganizationKeyShare(ctx context.Context, orgID int64) error {
	return r.lockOrganizationKeyShare(ctx, orgID)
}

// LockOrgOwner 事务内二次校验 owner（K9）：`SELECT role … FOR UPDATE` 并确认
// role='owner'；非 active 成员或非 owner **一律 ErrNotFound**（越域 = 404，避免
// 存在性 Oracle）。返回该行 role 之外的成员事实不在这里暴露。
func (r *OrgRepo) LockOrgOwner(ctx context.Context, orgID, userID int64) error {
	m, err := r.LockOrgMember(ctx, orgID, userID)
	if err != nil {
		return err
	}
	if m.Role != domain.OrgRoleOwner {
		return fmt.Errorf("%w: org owner required", ErrNotFound)
	}
	return nil
}

// LockOrgMember 锁单个成员行（FOR UPDATE）并返回行；缺失 → ErrNotFound。
func (r *OrgRepo) LockOrgMember(ctx context.Context, orgID, userID int64) (*domain.OrgMember, error) {
	rows, err := r.query(ctx,
		`SELECT org_id, user_id, role, status, created_at, updated_at
		 FROM public.org_members WHERE org_id = $1 AND user_id = $2 FOR UPDATE`,
		[]any{orgID, userID})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: org member org=%d user=%d", ErrNotFound, orgID, userID)
	}
	var m domain.OrgMember
	if err := rows.Scan(&m.OrgID, &m.UserID, &m.Role, &m.Status, &m.CreatedAt, &m.UpdatedAt); err != nil {
		return nil, err
	}
	return &m, nil
}

// RemoveOrgMember 成员软删（owner 面）：目标行 FOR UPDATE → status='removed' →
// 审计行（member_remove，prev_amount 空）。**不硬删**：行保留历史与在途结算的
// 归属锚，重入组时可原地再激活。目标不存在/非 active → ErrNotFound。
//
// 调用方事务**必须**先 LockOrganization（orgFundPolicyTx）。K9 的 owner 二次校验
// （LockOrgOwner）是**本方法（owner 用命令）的要求**，不是所有成员写的要求：成员**自退**
// 走 `LeaveOrgMember`（actor = 本人），那里没有 owner 可比，判据换成「角色 ≠ owner」。
func (r *OrgRepo) RemoveOrgMember(ctx context.Context, orgID, targetUserID, actorID int64) (*domain.OrgMember, error) {
	m, err := r.LockOrgMember(ctx, orgID, targetUserID)
	if err != nil {
		return nil, err
	}
	if m.Status != domain.OrgMembershipStatusActive {
		return nil, fmt.Errorf("%w: org member org=%d user=%d is not active", ErrNotFound, orgID, targetUserID)
	}
	rows, err := r.query(ctx,
		`UPDATE public.org_members SET status = 'removed', updated_at = now()
		 WHERE org_id = $1 AND user_id = $2
		 RETURNING org_id, user_id, role, status, created_at, updated_at`,
		[]any{orgID, targetUserID})
	if err != nil {
		return nil, orgWriteErr("remove org member", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("remove org member: %w", err)
		}
		return nil, fmt.Errorf("%w: org member org=%d user=%d", ErrNotFound, orgID, targetUserID)
	}
	if err := rows.Scan(&m.OrgID, &m.UserID, &m.Role, &m.Status, &m.CreatedAt, &m.UpdatedAt); err != nil {
		return nil, err
	}
	// 同一事务连接上的下一条语句前必须先关游标（ent sql driver 的 rows 未关时
	// 再查询会拿到 bad connection）。
	rows.Close()
	target := targetUserID
	if err := r.InsertOrgAudit(ctx, &domain.OrgAuditEntry{
		OrgID: orgID, ActorID: actorID,
		Action: domain.OrgAuditActionMemberRemove, TargetUserID: &target,
	}); err != nil {
		return nil, err
	}
	return m, nil
}

// LeaveOrgMember 成员**自退**（POST /api/user/me/org/leave；actor = 本人）：
//
//	① LockOrganization(orgID)  ← K7′ 成员类事务的组织锚（本方法首语句）
//	② LockOrgMember 读 role     ← 与审计/额度行同一把行锁
//	③ role == owner ⇒ ErrConflict（409；U1：owner 不能退出，所有权转让另立单）
//	④ UPDATE org_members SET status='removed' WHERE … AND status='active'
//	⑤ INSERT org_audit_log(action='member_leave', actor=自己)
//
// 为什么①在**原语里**也做一次：`orgFundPolicyTx` 已经把 LockOrganization 作为事务首语句
// （同事务重复获取同一行锁是 no-op），这里再写一遍是让「本原语的锁序」自解释——读者不必
// 回头确认调用方用了哪个封装就知道首锁是 organizations。**顺序**才是判据（K7′ 全序：
// organizations → org_members），重复获取不改变顺序。
//
// 为什么不复用 RemoveOrgMember：①它的审计动作硬编码 `member_remove`（actor = owner、
// target = 别人），自退需要 `member_leave`（actor = target = 本人）；②它的调用方要求
// LockOrgOwner（K9 owner 二次校验），而自退的 actor 就是目标行本人，没有 owner 可比。
// 复用只能靠加 action 参数 + 在 service 层分叉判据，那会造出两套「能不能动这行」的判定。
//
// 状态：`spend_used_millis` 与资金流水**保留**、行**不硬删**（历史与在途
// `payer_kind='org'` 结算行的归属锚）。非 active（无成员资格 / 已退过）⇒ ErrNotFound。
func (r *OrgRepo) LeaveOrgMember(ctx context.Context, orgID, userID int64) (*domain.OrgMember, error) {
	// ① 组织锚（首语句）。
	if err := r.LockOrganization(ctx, orgID); err != nil {
		return nil, err
	}
	// ② 成员行 FOR UPDATE（与后续 UPDATE/审计同一事务连接）。
	m, err := r.LockOrgMember(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	if m.Status != domain.OrgMembershipStatusActive {
		return nil, fmt.Errorf("%w: org member org=%d user=%d is not active", ErrNotFound, orgID, userID)
	}
	// ③ owner 不在这里退出（409，不是 404：他是成员，只是这个动作不允许）。
	if m.Role == domain.OrgRoleOwner {
		return nil, fmt.Errorf("%w: organization owner cannot leave (transfer ownership first)", ErrConflict)
	}
	// ④ 软删（`status='active'` 是纵深防御：行锁已持，这里 0 行只剩数据损坏）。
	rows, err := r.query(ctx,
		`UPDATE public.org_members SET status = 'removed', updated_at = now()
		 WHERE org_id = $1 AND user_id = $2 AND status = 'active'
		 RETURNING org_id, user_id, role, status, created_at, updated_at`,
		[]any{orgID, userID})
	if err != nil {
		return nil, orgWriteErr("leave org member", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("leave org member: %w", err)
		}
		return nil, fmt.Errorf("%w: org member org=%d user=%d", ErrNotFound, orgID, userID)
	}
	if err := rows.Scan(&m.OrgID, &m.UserID, &m.Role, &m.Status, &m.CreatedAt, &m.UpdatedAt); err != nil {
		return nil, err
	}
	// 同一事务连接上的下一条语句前必须先关游标（ent sql driver 的行游标未关时再查询会
	// 拿到 bad connection——与 RemoveOrgMember 同一纪律）。
	rows.Close()
	// ⑤ 审计（actor = target = 本人；形状 CHECK ⇒ 无需迁移）。
	self := userID
	if err := r.InsertOrgAudit(ctx, &domain.OrgAuditEntry{
		OrgID: orgID, ActorID: userID,
		Action: domain.OrgAuditActionMemberLeave, TargetUserID: &self,
	}); err != nil {
		return nil, err
	}
	return m, nil
}

// ActiveOrgMembership 当前用户的 **active 成员资格**（`org_id` + `role`），无资格 ⇒ ok=false。
//
// 与 GetMyOrgMembership 的分工：后者是**契约投影**（字段白名单，`K10` 只回 role/开关/
// 额度，**没有 org_id**）；本方法是自退写路径的前置读——它必须先知道 org_id 才能取
// 事务锚，因此在服务层内部多一个「带 org_id」的读面，而不是把 org_id 塞进契约。
func (r *OrgRepo) ActiveOrgMembership(ctx context.Context, userID int64) (orgID int64, role domain.OrgRole, ok bool, err error) {
	rows, err := r.query(ctx,
		`SELECT org_id, role FROM public.org_members
		 WHERE user_id = $1 AND status = 'active' LIMIT 1`, []any{userID})
	if err != nil {
		return 0, "", false, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, "", false, err
		}
		return 0, "", false, nil
	}
	if err := rows.Scan(&orgID, &role); err != nil {
		return 0, "", false, err
	}
	return orgID, role, true, nil
}

// AcceptOrgInviteMembership 接受邀请后的成员落库（邀请状态迁移由调用方先做，
// 或由本方法一并做）：目标成员行不存在 ⇒ INSERT（role=member）；存在 removed 行 ⇒
// 原地再激活（保留 created_at）；已 active（重复 accept）⇒ no-op。返回成员行。
//
// 23505（`org_members_active_user`：用户已在另一个组织里 active）→ ErrConflict（409）。
// users 的 FK KEY SHARE 在语句末尾取得 ⇒ 锁序最后一项（K7′）。
func (r *OrgRepo) AcceptOrgInviteMembership(ctx context.Context, orgID, inviteID, userID int64) (*domain.OrgMember, error) {
	// 1) 事务内幂等：目标行已 active ⇒ 直接回读（重复 accept 合法）。
	if m, err := r.LockOrgMember(ctx, orgID, userID); err == nil {
		if m.Status == domain.OrgMembershipStatusActive {
			return m, nil
		}
		// removed 行原地再激活（role 恒 member：邀请不存 role）。
		rows, err := r.query(ctx,
			`UPDATE public.org_members SET status = 'active', role = 'member', updated_at = now()
			 WHERE org_id = $1 AND user_id = $2
			 RETURNING org_id, user_id, role, status, created_at, updated_at`,
			[]any{orgID, userID})
		if err != nil {
			return nil, orgWriteErr("reactivate org member", err)
		}
		defer rows.Close()
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return nil, fmt.Errorf("reactivate org member: %w", err)
			}
			return nil, fmt.Errorf("%w: org member org=%d user=%d", ErrNotFound, orgID, userID)
		}
		var out domain.OrgMember
		if err := rows.Scan(&out.OrgID, &out.UserID, &out.Role, &out.Status, &out.CreatedAt, &out.UpdatedAt); err != nil {
			return nil, err
		}
		return &out, nil
	} else if !isNotFoundErr(err) {
		return nil, err
	}
	// 2) 新成员（role 恒 member；邀请表不存 role ⇒ 造不出 owner 邀请）。
	rows, err := r.query(ctx,
		`INSERT INTO public.org_members (org_id, user_id, role, status) VALUES ($1, $2, 'member', 'active')
		 RETURNING org_id, user_id, role, status, created_at, updated_at`, []any{orgID, userID})
	if err != nil {
		return nil, orgWriteErr("insert org member from invite", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("insert org member from invite: %w", err)
		}
		return nil, fmt.Errorf("insert org member from invite: no row returned")
	}
	var out domain.OrgMember
	if err := rows.Scan(&out.OrgID, &out.UserID, &out.Role, &out.Status, &out.CreatedAt, &out.UpdatedAt); err != nil {
		return nil, err
	}
	return &out, nil
}

// TransferOrgFunds 转账（owner 资金命令；spec §19）。**调用方必须用
// service.orgFundTransferTx 包住**（withOrgWriteRetry + WithTx；**不**预锁
// organizations——见文件头 K7′ 说明）。
//
// 语句序（不可交换）：钱包行 FOR UPDATE → organizations FOR KEY SHARE →
// 幂等键检查 → owner 复核 → 成员行/目标校验 → 钱包写 → users 条件更新 →
// org 流水 → 用户流水 → 审计。任何一步失败整事务回滚。
func (r *OrgRepo) TransferOrgFunds(ctx context.Context, req *domain.OrgTransferRequest) (*domain.OrgTransferResult, error) {
	if req == nil || req.OrgID <= 0 || req.ActorID <= 0 ||
		!req.Direction.Valid() || req.AmountMillis <= 0 || req.RequestKey == "" {
		return nil, fmt.Errorf("%w: invalid org transfer", ErrInvalidInput)
	}
	// ① 锁序第一项：org_wallets FOR UPDATE。
	wallet, err := r.lockOrgWallet(ctx, req.OrgID)
	if err != nil {
		return nil, err
	}
	// ② 锁序第二项：organizations FOR KEY SHARE（必须在 org_members 之前）。
	if err := r.lockOrganizationKeyShare(ctx, req.OrgID); err != nil {
		return nil, err
	}
	// ③ 幂等：同组织同 request_key 已有流出 ⇒ 重放（返回当前快照，不动账）。
	key := req.RequestKey
	replay, err := r.orgFundReplay(ctx, req.OrgID, &key)
	if err != nil {
		return nil, err
	}
	if replay {
		return r.orgTransferReplay(ctx, req)
	}
	// ④ 锁序第三项：owner 复核（K9，事务内二次校验；非 owner = 404）。
	if err := r.LockOrgOwner(ctx, req.OrgID, req.ActorID); err != nil {
		return nil, err
	}
	target := req.TargetUserID
	if target == 0 {
		target = req.ActorID
	}
	if req.Direction == domain.OrgTransferDirectionIn && target != req.ActorID {
		// in 的方向是「我 → 组织」：付款方只能是调用者本人。service 已校验，这里是
		// 原语层的纵深防御（仓储不信任来电参数）。
		return nil, fmt.Errorf("%w: transfer in must debit the caller", ErrInvalidInput)
	}
	switch req.Direction {
	case domain.OrgTransferDirectionIn:
		return r.transferIn(ctx, req, wallet, target)
	case domain.OrgTransferDirectionOut:
		return r.transferOut(ctx, req, wallet, target)
	default:
		return nil, fmt.Errorf("%w: invalid transfer direction", ErrInvalidInput)
	}
}

// transferIn 个人余额 → 组织（先抵应收再入余额）。users 的条件 UPDATE 是锁序最后
// 一项（NO KEY UPDATE），余额不足 0 行 ⇒ ErrConflict（409，不落任何行）。
func (r *OrgRepo) transferIn(ctx context.Context, req *domain.OrgTransferRequest, wallet *domain.OrgWallet, target int64) (*domain.OrgTransferResult, error) {
	// ⑤ 锁序第四项：users（条件更新 = NO KEY UPDATE；余额不足 → 0 行）。
	newBalance, err := r.adjustUserBalance(ctx, target, -req.AmountMillis, req.AmountMillis)
	if err != nil {
		return nil, err
	}
	// ⑥ 钱包（先抵应收：与 credit 同一算式）。in 的 amount 全部从个人余额来，
	// 抵掉的应收不回到个人余额（应收是组织欠成员的钱，转账只抵账）。
	toReceivables := min(wallet.Receivables, req.AmountMillis)
	next := &domain.OrgWallet{
		OrgID:            req.OrgID,
		Balance:          wallet.Balance + req.AmountMillis - toReceivables,
		Receivables:      wallet.Receivables - toReceivables,
		SettledCostTotal: wallet.SettledCostTotal,
	}
	if err := r.writeOrgWallet(ctx, next); err != nil {
		return nil, err
	}
	// ⑦ org 流水 + ⑧ 用户流水（双分录）+ ⑨ 审计，同一事务。
	if err := r.insertOrgBalanceLog(ctx, req.OrgID, domain.OrgBalanceKindTransferIn, req.AmountMillis,
		next, &req.RequestKey, &req.ActorID, req.Memo); err != nil {
		return nil, err
	}
	if err := r.insertOrgTransferUserLog(ctx, target, -req.AmountMillis, newBalance, req.ActorID, req.OrgID, "in"); err != nil {
		return nil, err
	}
	prev := wallet.Balance
	if err := r.InsertOrgAudit(ctx, &domain.OrgAuditEntry{
		OrgID: req.OrgID, ActorID: req.ActorID,
		Action: domain.OrgAuditActionTransferIn, TargetUserID: &target,
		PrevAmount: &prev, RequestKey: &req.RequestKey,
	}); err != nil {
		return nil, err
	}
	targetFunds, err := r.getOrgMemberFunds(ctx, req.OrgID, target)
	if err != nil {
		return nil, err
	}
	return &domain.OrgTransferResult{
		Direction: req.Direction, AmountMillis: req.AmountMillis, TargetUserID: target,
		Wallet: next, TargetFunds: *targetFunds,
	}, nil
}

// transferOut 组织余额 → 成员/自己（1:1，平台不增值；spec §19 用户裁决）。目标
// 必须是本组织 active 成员（FOR UPDATE；缺失/removed 一律 404）。
func (r *OrgRepo) transferOut(ctx context.Context, req *domain.OrgTransferRequest, wallet *domain.OrgWallet, target int64) (*domain.OrgTransferResult, error) {
	// ⑤ 目标成员行锁（锁序第三项；owner 行已在 ④ 锁过，同 tx 重复锁同一行安全）。
	m, err := r.LockOrgMember(ctx, req.OrgID, target)
	if err != nil {
		return nil, err
	}
	if m.Status != domain.OrgMembershipStatusActive {
		return nil, fmt.Errorf("%w: org member org=%d user=%d is not active", ErrNotFound, req.OrgID, target)
	}
	if wallet.Balance < req.AmountMillis {
		return nil, fmt.Errorf("%w: organization balance insufficient", ErrConflict)
	}
	// ⑥ users（锁序最后一项）。
	newBalance, err := r.adjustUserBalance(ctx, target, req.AmountMillis, 0)
	if err != nil {
		return nil, err
	}
	// ⑦ 钱包（out 只动余额，不动应收）。
	next := &domain.OrgWallet{
		OrgID:            req.OrgID,
		Balance:          wallet.Balance - req.AmountMillis,
		Receivables:      wallet.Receivables,
		SettledCostTotal: wallet.SettledCostTotal,
	}
	if err := r.writeOrgWallet(ctx, next); err != nil {
		return nil, err
	}
	if err := r.insertOrgBalanceLog(ctx, req.OrgID, domain.OrgBalanceKindTransferOut, req.AmountMillis,
		next, &req.RequestKey, &req.ActorID, req.Memo); err != nil {
		return nil, err
	}
	if err := r.insertOrgTransferUserLog(ctx, target, req.AmountMillis, newBalance, req.ActorID, req.OrgID, "out"); err != nil {
		return nil, err
	}
	prev := wallet.Balance
	if err := r.InsertOrgAudit(ctx, &domain.OrgAuditEntry{
		OrgID: req.OrgID, ActorID: req.ActorID,
		Action: domain.OrgAuditActionTransferOut, TargetUserID: &target,
		PrevAmount: &prev, RequestKey: &req.RequestKey,
	}); err != nil {
		return nil, err
	}
	targetFunds, err := r.getOrgMemberFunds(ctx, req.OrgID, target)
	if err != nil {
		return nil, err
	}
	return &domain.OrgTransferResult{
		Direction: req.Direction, AmountMillis: req.AmountMillis, TargetUserID: target,
		Wallet: next, TargetFunds: *targetFunds,
	}, nil
}

// orgTransferReplay 幂等重放的返回：**不动账**，读当前钱包与目标成员资金事实
// （与 P3 credit/debit 的重放语义逐字一致：返回现状 + duplicated=true）。
//
// **不回显目标成员的 users.balance**（F6）：个人余额是跨用户钱包披露面，回执只给
// 组织侧余额/应收 + 目标成员的额度与用量（roster 白名单同集合）。
func (r *OrgRepo) orgTransferReplay(ctx context.Context, req *domain.OrgTransferRequest) (*domain.OrgTransferResult, error) {
	target := req.TargetUserID
	if target == 0 {
		target = req.ActorID
	}
	cur, err := r.GetOrgWallet(ctx, req.OrgID)
	if err != nil {
		return nil, err
	}
	targetFunds, err := r.getOrgMemberFunds(ctx, req.OrgID, target)
	if err != nil {
		return nil, err
	}
	return &domain.OrgTransferResult{
		Direction: req.Direction, AmountMillis: req.AmountMillis, TargetUserID: target,
		Wallet: cur, TargetFunds: *targetFunds, Duplicated: true,
	}, nil
}

// adjustUserBalance 条件更新个人余额（锁序最后一项）：
//   - delta < 0 且 guard > 0：`balance >= guard` 才扣（不足 → ErrConflict 409）；
//   - 否则无条件加减（目标用户缺失 → ErrNotFound，FK 保证目标存在 ⇒ 只剩数据损坏）。
//
// 用条件 UPDATE 而不是 SELECT … FOR UPDATE：NO KEY UPDATE 与 FK 的 KEY SHARE 兼容，
// 而 `users FOR UPDATE` 会和任何对 users 行的 FK KEY SHARE 成环（P3 K7′ 纪律）。
func (r *OrgRepo) adjustUserBalance(ctx context.Context, userID, delta, guard int64) (int64, error) {
	var q string
	var args []any
	if delta < 0 && guard > 0 {
		q = `UPDATE users SET balance = balance + $2 WHERE id = $1 AND balance >= $3 RETURNING balance`
		args = []any{userID, delta, guard}
	} else {
		q = `UPDATE users SET balance = balance + $2 WHERE id = $1 RETURNING balance`
		args = []any{userID, delta}
	}
	rows, err := r.query(ctx, q, args)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, err
		}
		if delta < 0 {
			return 0, fmt.Errorf("%w: personal balance insufficient", ErrConflict)
		}
		return 0, fmt.Errorf("%w: user id=%d", ErrNotFound, userID)
	}
	var balance int64
	if err := rows.Scan(&balance); err != nil {
		return 0, err
	}
	return balance, nil
}

// insertOrgTransferUserLog 用户侧双分录行（`balance_logs`，source=org_transfer）：
// amount 有符号（in 为负、out 为正），note 带 org 关联（"organization #<id> transfer
// in|out"）。与 users.balance 变更同事务（原子不变量）。走 ent 构建器（同一事务
// client）保持 balance_logs 的唯一写面（先例 repository.BalanceLogRepo）。
func (r *OrgRepo) insertOrgTransferUserLog(ctx context.Context, userID, amount, balanceAfter, actorID, orgID int64, direction string) error {
	if r.client == nil {
		return fmt.Errorf("insert org transfer balance log: ent client not wired")
	}
	note := fmt.Sprintf("organization #%d transfer %s", orgID, direction)
	return r.client.BalanceLog.Create().
		SetUserID(userID).
		SetAmount(amount).
		SetBalanceAfter(balanceAfter).
		SetSource(balancelog.Source(domain.BalanceSourceOrgTransfer)).
		SetOperatorID(actorID).
		SetNote(note).
		Exec(ctx)
}

// lockOrganizationKeyShare organizations 行 FOR KEY SHARE（转账锁序第二项）。
func (r *OrgRepo) lockOrganizationKeyShare(ctx context.Context, orgID int64) error {
	rows, err := r.query(ctx,
		`SELECT id FROM public.organizations WHERE id = $1 FOR KEY SHARE`, []any{orgID})
	if err != nil {
		return fmt.Errorf("lock organization key share: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return fmt.Errorf("lock organization key share: %w", err)
		}
		return fmt.Errorf("%w: organization id=%d", ErrNotFound, orgID)
	}
	return nil
}

// scanOrgBalanceLog 按 orgBalanceLogColumns 列序读一行（与 ListOrgBalanceLogs 同形）。
func scanOrgBalanceLog(rows rowScanner) (*domain.OrgBalanceLog, error) {
	var (
		l                    domain.OrgBalanceLog
		covered, lastUsageID sql.NullInt64
		requestKey, memo     sql.NullString
		actorID              sql.NullInt64
	)
	if err := rows.Scan(&l.ID, &l.OrgID, &l.Kind, &l.Amount, &l.BalanceAfter,
		&l.ReceivablesAfter, &covered, &lastUsageID, &requestKey, &actorID, &memo,
		&l.CreatedAt); err != nil {
		return nil, err
	}
	l.Covered = int64Ptr(covered)
	l.LastUsageID = int64Ptr(lastUsageID)
	l.RequestKey = nullStringPtr(requestKey)
	l.ActorID = int64Ptr(actorID)
	l.Memo = nullStringPtr(memo)
	return &l, nil
}

// --- Repository 门面转发（service.OrgOwnerStore + repository.TxStore） ---

func (r *Repository) GetOrgOwnerSummary(ctx context.Context, orgID int64) (*domain.OrgOwnerSummary, error) {
	return r.Orgs.GetOrgOwnerSummary(ctx, orgID)
}

func (r *Repository) ListOrgRoster(ctx context.Context, orgID int64, q string, limit, offset int) ([]*domain.OrgRosterMember, int64, error) {
	return r.Orgs.ListOrgRoster(ctx, orgID, q, limit, offset)
}

func (r *Repository) ListOrgAudit(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgAuditEntry, error) {
	return r.Orgs.ListOrgAudit(ctx, orgID, limit, offset)
}

func (r *Repository) ListOrgTransferLogs(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgBalanceLog, error) {
	return r.Orgs.ListOrgTransferLogs(ctx, orgID, limit, offset)
}

func (r *Repository) GetMyOrgMembership(ctx context.Context, userID int64) (*domain.MyOrgMembership, error) {
	return r.Orgs.GetMyOrgMembership(ctx, userID)
}

// ActiveOrgMembership 成员自退的前置读（org_id + role；无 active 资格 ⇒ ok=false）。
func (r *Repository) ActiveOrgMembership(ctx context.Context, userID int64) (int64, domain.OrgRole, bool, error) {
	return r.Orgs.ActiveOrgMembership(ctx, userID)
}

// LeaveOrgMember 成员自退（调用方事务内；service.orgFundPolicyTx）。
func (r *Repository) LeaveOrgMember(ctx context.Context, orgID, userID int64) (*domain.OrgMember, error) {
	return r.Orgs.LeaveOrgMember(ctx, orgID, userID)
}

func (r *Repository) LoadOrgMemberships(ctx context.Context) ([]domain.OrgMembershipFact, error) {
	return r.Orgs.LoadOrgMemberships(ctx)
}

func (r *Repository) LockOrgWallet(ctx context.Context, orgID int64) (*domain.OrgWallet, error) {
	return r.Orgs.LockOrgWallet(ctx, orgID)
}

func (r *Repository) LockOrganizationKeyShare(ctx context.Context, orgID int64) error {
	return r.Orgs.LockOrganizationKeyShare(ctx, orgID)
}

func (r *Repository) LockOrgOwner(ctx context.Context, orgID, userID int64) error {
	return r.Orgs.LockOrgOwner(ctx, orgID, userID)
}

func (r *Repository) LockOrgMember(ctx context.Context, orgID, userID int64) (*domain.OrgMember, error) {
	return r.Orgs.LockOrgMember(ctx, orgID, userID)
}

func (r *Repository) TransferOrgFunds(ctx context.Context, req *domain.OrgTransferRequest) (*domain.OrgTransferResult, error) {
	return r.Orgs.TransferOrgFunds(ctx, req)
}

func (r *Repository) RemoveOrgMember(ctx context.Context, orgID, targetUserID, actorID int64) (*domain.OrgMember, error) {
	return r.Orgs.RemoveOrgMember(ctx, orgID, targetUserID, actorID)
}

func (r *Repository) InsertOrgAudit(ctx context.Context, e *domain.OrgAuditEntry) error {
	return r.Orgs.InsertOrgAudit(ctx, e)
}

// PatchOrganizationAudited owner 改名（单语句 CTE）：UPDATE organizations + 插审计行
// （action='org_patch'）同一语句原子。**调用方事务必须**先 LockOrganization +
// LockOrgOwner（K9 二次校验）；本原语不自取锁序锚（与 ReplaceOrgMembers 同一纪律：
// 单语句只负责原子性，锁序在 service 的事务形态里）。
func (r *OrgRepo) PatchOrganizationAudited(ctx context.Context, orgID int64, name string, actorID int64, action domain.OrgAuditAction) (*domain.Organization, error) {
	if !action.Valid() {
		return nil, fmt.Errorf("%w: invalid org audit action", ErrInvalidInput)
	}
	rows, err := r.query(ctx,
		`WITH upd AS (
		     UPDATE public.organizations SET name = $2, updated_at = now()
		     WHERE id = $1
		     RETURNING `+orgColumns+`),
		 aud AS (
		     INSERT INTO public.org_audit_log (org_id, actor_id, action)
		     SELECT id, $3, $4 FROM upd RETURNING org_id)
		 SELECT `+orgColumns+` FROM upd JOIN aud ON aud.org_id = upd.id`,
		[]any{orgID, name, actorID, string(action)})
	if err != nil {
		return nil, orgWriteErr("patch organization audited", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("patch organization audited: %w", err)
		}
		return nil, fmt.Errorf("%w: organization id=%d", ErrNotFound, orgID)
	}
	return scanOrganization(rows)
}

// Repository 门面转发（原本语只在 TxStore 面使用；常驻转发保持签名一致，先例同
// org_funds_repo.go 的 TxStore 原语转发）。
func (r *Repository) PatchOrganizationAudited(ctx context.Context, orgID int64, name string, actorID int64, action domain.OrgAuditAction) (*domain.Organization, error) {
	return r.Orgs.PatchOrganizationAudited(ctx, orgID, name, actorID, action)
}
