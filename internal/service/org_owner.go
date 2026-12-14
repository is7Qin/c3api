// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 组织 **owner 面**服务层（spec 2026-12-12-org-shared-balance §9.2 P4）：
// 组织摘要 / 成员 roster / 成员软删 / 成员资金面 / 额度重置 / 组织改名 /
// 成员本人面（/api/user/me/org）。
//
// 授权模型（K9/K10）：handler 的整组 `/api/user/org/*` 由 `auth.OrgScope` 中间件
// 守卫（零值拒绝；非 owner 一律 404）。**写命令在事务内二次校验 owner**
// （`tx.LockOrgOwner`）——快照可能陈旧（≤200ms 失效窗口），授权不能只靠快照。
//
// 事务形态复用 P3 的成对封装（K7′ 全序 `org_wallets → organizations(FOR KEY SHARE)
// → org_members → users`）：
//   - 成员/审计类写（软删/开关额度/改名/邀请/接受邀请）→ `orgFundPolicyTx`
//     （**首语句 LockOrganization**；之后 org_members/org_invites/审计行）；
//   - 转账 → `orgFundTransferTx`（首语句锁钱包，见 org_transfer.go）。

import (
	"context"
	"fmt"
	"strings"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/pkg/logx"
)

// orgRosterDefaultLimit / orgRosterMaxLimit 成员 roster 的分页边界（P5 S2）。
//
// 上限 200 与 `httpface.ClampLimit(200)` 是同一个契约（service 是权威，handler
// 解析 query 后原样交给这里；两边都钳不改变语义）。缺省 100：1k 成员的响应也只在
// 1k/10k 规模下翻页取 100 行，响应大小有界。
const (
	orgRosterDefaultLimit = 100
	orgRosterMaxLimit     = 200
)

// orgAuditDefaultLimit / orgAuditMaxLimit 组织审计的分页边界
// （org-admin-completeness S3）：缺省 50、上限 200。比 roster 的缺省更小——审计行
// 增长与资金动作同速（每笔转账 1 行），首屏只需最近的动作。
const (
	orgAuditDefaultLimit = 50
	orgAuditMaxLimit     = 200
)

// GetOrgOwnerSummary owner 组织摘要（GET /api/user/org）。
func (s *Service) GetOrgOwnerSummary(ctx context.Context, orgID int64) (*domain.OrgOwnerSummary, error) {
	if orgID <= 0 {
		return nil, ErrNotFound
	}
	out, err := s.store.GetOrgOwnerSummary(ctx, orgID)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return out, nil
}

// ListOrgRoster 成员 roster（GET /api/user/org/members）：**O(成员) 分页读面**，
// 只返回额度计数器（P5 规模硬化 S1/S2）。limit 缺省 100 / 上限 200（ClampLimit 同源
// 的边界在这里再兜一层：service 是权威，handler 只搬运）；offset 负数归零。
//
// `q`（org-admin-completeness S3）：trim 后空 = 不过滤；非空按 `users.email`
// 大小写不敏感子串过滤（`%`/`_` 在 repository 侧转义），`total` 因此是**过滤后**
// 计数。长度上限与组织搜索同源（orgSearchMaxRunes）：超长 ⇒ 400 而不是静默忽略。
func (s *Service) ListOrgRoster(ctx context.Context, orgID int64, q string, limit, offset int) ([]*domain.OrgRosterMember, int64, error) {
	if orgID <= 0 {
		return nil, 0, ErrNotFound
	}
	q = strings.TrimSpace(q)
	if len([]rune(q)) > orgSearchMaxRunes {
		return nil, 0, ErrInvalidInput
	}
	switch {
	case limit <= 0:
		limit = orgRosterDefaultLimit
	case limit > orgRosterMaxLimit:
		limit = orgRosterMaxLimit
	}
	if offset < 0 {
		offset = 0
	}
	rows, total, err := s.store.ListOrgRoster(ctx, orgID, q, limit, offset)
	if err != nil {
		return nil, 0, mapRepoErr(err)
	}
	return rows, total, nil
}

// ListOrgAudit 组织操作审计（GET /api/user/org/audit，org-admin-completeness S3）：
// 本组织、id 降序、分页。limit 缺省 50 / 上限 200，offset 负数归零。
//
// orgID 只来自 `OrgScope`（handler 从 ctx 取，不接受请求参数）⇒ 越域在中间件层
// 已是 404，本方法只做分页钳制与错误映射。**不返回 total**（翻页回看，见 openapi
// 的 OrgAuditLogResponse 说明）。
func (s *Service) ListOrgAudit(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgAuditEntry, error) {
	if orgID <= 0 {
		return nil, ErrNotFound
	}
	switch {
	case limit <= 0:
		limit = orgAuditDefaultLimit
	case limit > orgAuditMaxLimit:
		limit = orgAuditMaxLimit
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.store.ListOrgAudit(ctx, orgID, limit, offset)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return rows, nil
}

// ListOrgTransfers 转账记录（GET /api/user/org/transfers；id 降序，limit 钳 [1,200]）。
//
// 分页（spec S3.1）：offset 负数归零；**不返回 total**——「本页不满 limit」即末页
// （与 ledger/audit 同口径）。排序键是唯一列 `id`，跨页不会重复/漏行。
func (s *Service) ListOrgTransfers(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgBalanceLog, error) {
	if orgID <= 0 {
		return nil, ErrNotFound
	}
	switch {
	case limit <= 0:
		limit = orgLedgerDefaultLimit
	case limit > orgLedgerMaxLimit:
		limit = orgLedgerMaxLimit
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.store.ListOrgTransferLogs(ctx, orgID, limit, offset)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return rows, nil
}

// GetMyOrgMembership 成员本人面（GET /api/user/me/org）：字段白名单由 domain 类型
// 固化（只有 role/开关/额度；无 org_id、无组织余额）。无成员资格 → 404。
func (s *Service) GetMyOrgMembership(ctx context.Context, userID int64) (*domain.MyOrgMembership, error) {
	if userID <= 0 {
		return nil, ErrInvalidInput
	}
	m, err := s.store.GetMyOrgMembership(ctx, userID)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return m, nil
}

// PatchOwnerOrganization 组织改名（PATCH /api/user/org）：last-write-wins +
// 审计行（org_patch）。**没有 status**——禁停/启用是管理面 kill switch（owner 没有
// 这个权限；openapi 的 OrgPatch 已结构性地不含该字段）。
func (s *Service) PatchOwnerOrganization(ctx context.Context, orgID, actorID int64, name string) (*domain.Organization, error) {
	if orgID <= 0 || actorID <= 0 {
		return nil, ErrNotFound
	}
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 64 {
		return nil, ErrInvalidInput
	}
	var out *domain.Organization
	txErr := s.orgFundPolicyTx(ctx, orgID, func(tx repository.TxStore) error {
		if err := tx.LockOrgOwner(ctx, orgID, actorID); err != nil {
			return err
		}
		var err error
		out, err = tx.PatchOrganizationAudited(ctx, orgID, name, actorID, domain.OrgAuditActionOrgPatch)
		return err
	})
	if txErr != nil {
		return nil, mapOrgWriteErr(txErr)
	}
	s.invalidateOrgPolicy(ctx)
	s.log.Info("owner organization patched", logx.Int64("org_id", orgID),
		logx.Int64("actor_id", actorID))
	return out, nil
}

// RemoveOrgMemberByOwner 成员软删（DELETE /api/user/org/members/{userId}）：
// status='removed'（保留历史与在途结算归属）+ 审计行（member_remove）。
//
// 成员集合变化 ⇒ 政策域与**授权快照**都要失效（invalidateOrgMembership：Users
// 触发 Auth.Reload 重装 membership 快照；端到端窗口取决于 auth_sync/reload 周期，
// 见该函数注释）。
func (s *Service) RemoveOrgMemberByOwner(ctx context.Context, orgID, actorID, targetUserID int64) (*domain.OrgMemberRemoval, error) {
	if orgID <= 0 || actorID <= 0 || targetUserID <= 0 {
		return nil, ErrNotFound
	}
	var out *domain.OrgMember
	txErr := s.orgFundPolicyTx(ctx, orgID, func(tx repository.TxStore) error {
		if err := tx.LockOrgOwner(ctx, orgID, actorID); err != nil {
			return err
		}
		var err error
		out, err = tx.RemoveOrgMember(ctx, orgID, targetUserID, actorID)
		return err
	})
	if txErr != nil {
		return nil, mapOrgWriteErr(txErr)
	}
	s.invalidateOrgMembership(ctx)
	s.log.Info("organization member removed", logx.Int64("org_id", orgID),
		logx.Int64("user_id", targetUserID), logx.Int64("actor_id", actorID))
	return &domain.OrgMemberRemoval{UserID: out.UserID, Status: out.Status}, nil
}

// UpdateOrgMemberFundsByOwner 成员资金面（PATCH /api/user/org/members/{userId}）：
// 付款开关 + 额度两态（写 0 同时清已用——判据在仓储单语句里，与 key_repo 先例
// 逐字同构）。owner 复核 + 目标必须 active 成员 + 审计行（member_funds）。
func (s *Service) UpdateOrgMemberFundsByOwner(ctx context.Context, orgID, actorID, targetUserID int64, patch domain.OrgMemberFundPatch) (*domain.OrgFundMember, error) {
	if orgID <= 0 || actorID <= 0 || targetUserID <= 0 {
		return nil, ErrNotFound
	}
	if patch.SpendLimitMillis != nil && (*patch.SpendLimitMillis < 0 || *patch.SpendLimitMillis > orgFundsAmountMax) {
		return nil, ErrInvalidInput
	}
	patch.OrgID, patch.UserID = orgID, targetUserID
	var out *domain.OrgFundMember
	txErr := s.orgFundPolicyTx(ctx, orgID, func(tx repository.TxStore) error {
		if err := tx.LockOrgOwner(ctx, orgID, actorID); err != nil {
			return err
		}
		target, err := tx.LockOrgMember(ctx, orgID, targetUserID)
		if err != nil {
			return err
		}
		if target.Status != domain.OrgMembershipStatusActive {
			return fmt.Errorf("%w: org member is not active", ErrNotFound)
		}
		if out, err = tx.UpdateOrgMemberFunds(ctx, &patch); err != nil {
			return err
		}
		return tx.InsertOrgAudit(ctx, &domain.OrgAuditEntry{
			OrgID: orgID, ActorID: actorID,
			Action: domain.OrgAuditActionMemberFunds, TargetUserID: &targetUserID,
		})
	})
	if txErr != nil {
		return nil, mapOrgWriteErr(txErr)
	}
	// 开关/额度是资金域事实，但改的是「谁付钱」的政策面输入：KindMultipliers 失效 ⇒
	// ReloadMultipliers 末尾 kick 资金域装载（≤200ms）。
	s.invalidateOrgPolicy(ctx)
	s.log.Info("owner org member funds updated", logx.Int64("org_id", orgID),
		logx.Int64("user_id", targetUserID), logx.Int64("actor_id", actorID))
	return out, nil
}

// ResetOrgMemberBudgetByOwner 额度重置（POST /api/user/org/members/{userId}/budget/reset）：
// 清零累计已用 + 审计双写（org_balance_logs 的 budget_reset 行是 P3 既有语义，
// **保留**；P4 另在 org_audit_log 写 prev_amount——两表职责不同：前者是资金台账，
// 后者是操作审计）。返回重置前已用额。
func (s *Service) ResetOrgMemberBudgetByOwner(ctx context.Context, orgID, actorID, targetUserID int64) (int64, error) {
	if orgID <= 0 || actorID <= 0 || targetUserID <= 0 {
		return 0, ErrNotFound
	}
	var prev int64
	txErr := s.orgFundPolicyTx(ctx, orgID, func(tx repository.TxStore) error {
		if err := tx.LockOrgOwner(ctx, orgID, actorID); err != nil {
			return err
		}
		target, err := tx.LockOrgMember(ctx, orgID, targetUserID)
		if err != nil {
			return err
		}
		if target.Status != domain.OrgMembershipStatusActive {
			return fmt.Errorf("%w: org member is not active", ErrNotFound)
		}
		if prev, err = tx.ResetOrgMemberBudget(ctx, orgID, targetUserID, actorID); err != nil {
			return err
		}
		return tx.InsertOrgAudit(ctx, &domain.OrgAuditEntry{
			OrgID: orgID, ActorID: actorID, Action: domain.OrgAuditActionBudgetReset,
			TargetUserID: &targetUserID, PrevAmount: &prev,
		})
	})
	if txErr != nil {
		return 0, mapOrgWriteErr(txErr)
	}
	s.invalidateOrgPolicy(ctx)
	s.log.Info("owner org member budget reset", logx.Int64("org_id", orgID),
		logx.Int64("user_id", targetUserID), logx.Int64("prev_used_millis", prev),
		logx.Int64("actor_id", actorID))
	return prev, nil
}

// LeaveMyOrganization 成员**自退**（POST /api/user/me/org/leave）。
//
// 形状（spec §6 S2）：
//  1. 前置读 `ActiveOrgMembership(userID)` 拿 org_id + role（无 active 资格 ⇒ 404）；
//  2. **事务前**先判 owner ⇒ 409（U1：owner 不能退出，所有权转让另立单）；
//  3. 事务 = `orgFundPolicyTx`（首语句 LockOrganization，K7′）→ 原语
//     `tx.LeaveOrgMember` 内**再判一次** owner（409）——两次判定的意义不同：事务前那次
//     省掉一次必然失败的事务；事务内那次的判据是 **FOR UPDATE 行**（授权快照的陈旧窗口
//     ≤200ms 足以让「刚被提升为 owner 的成员」自退成功，那会让组织进入无 active owner
//     状态）；
//  4. 提交后 `invalidateOrgMembership`（Multipliers + Users）：与 accept/owner 软删走
//     同一条失效通路（只发 Multipliers 不会重载 membership 快照）。
//
// 不做的事（有意）：**不硬删**行、不清 `spend_used_millis`、不动资金流水与在途
// `payer_kind='org'` 行（付款主体在请求出生时已盖章，结算侧永不重写）。
func (s *Service) LeaveMyOrganization(ctx context.Context, userID int64) (*domain.OrgMemberRemoval, error) {
	if userID <= 0 {
		return nil, ErrInvalidInput
	}
	orgID, role, ok, err := s.store.ActiveOrgMembership(ctx, userID)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	if !ok {
		return nil, fmt.Errorf("%w: org membership user=%d", ErrNotFound, userID)
	}
	if role == domain.OrgRoleOwner {
		// U1：owner 退出会让组织进入「无 active owner」状态（`org_members_one_owner`
		// 只保证至多一个，不保证至少一个），而仓库里没有组织级 owner 转移命令。
		return nil, fmt.Errorf("%w: organization owner cannot leave (transfer ownership first)", ErrConflict)
	}
	var out *domain.OrgMember
	txErr := s.orgFundPolicyTx(ctx, orgID, func(tx repository.TxStore) error {
		var err error
		out, err = tx.LeaveOrgMember(ctx, orgID, userID)
		return err
	})
	if txErr != nil {
		return nil, mapOrgWriteErr(txErr)
	}
	// 成员集合变化 ⇒ 政策域 + 授权快照（Users）双失效。
	s.invalidateOrgMembership(ctx)
	s.log.Info("organization member left", logx.Int64("org_id", orgID),
		logx.Int64("user_id", userID))
	return &domain.OrgMemberRemoval{UserID: out.UserID, Status: out.Status}, nil
}

// invalidateOrgMembership 成员集合变化后的失效（与 invalidateOrgPolicy 的差别：
// **额外发 Users**——授权快照（auth.MembershipProvider）随既有 Auth.Reload 重装；
// accept / owner 软删 / admin 替换成员都走这一条）。
//
// 为什么必须发 Users（F5 的修复点）：只发 Multipliers 时 membership 快照**不会重载**
// （Multipliers 只喂政策域/资金域），被移除的 owner 仍能通过 OrgScope 中间件读组织
// 数据，直到 auth-sync 兜底周期（cmd/server/auth_sync.go 默认 60s）才收敛。接上
// Users 后走既有 Auth.Reload：端到端撤权窗口 = invalidate 去抖触发（
// invalidate.DefaultWindow ≤200ms）+ 一次 Auth.Reload 的实际时长，**以 auth_sync /
// reload 的实际周期为准**，这里不承诺固定毫秒数（F5 修的是「接了 Users 失效」，
// 不是把窗口钉死）。写命令另有事务内 owner 复核（K9），不受本窗口影响。
func (s *Service) invalidateOrgMembership(ctx context.Context) {
	s.inv.Multipliers()
	s.inv.Users()
	// 一次 Change 同时覆盖两域（单条 NOTIFY；dispatcher 按 Users → auth Reload、
	// Multipliers → 政策域装载分别分发）。
	s.publish(ctx, notify.Change{Multipliers: true, Users: true})
}
