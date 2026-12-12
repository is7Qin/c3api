// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 组织**资金面**的服务层（spec 2026-12-12-org-shared-balance §3 K7/K8、§9.2 P3：
// 钱包 credit/debit/write_off、台账、成员付款开关/额度两态/budget reset）。
//
// 所有资金写都经同一个事务形态 `orgFundTx`：
//
//	WithTx { LockOrganization → 资金原语 } + withOrgWriteRetry（55P03/40P01 有界重试）
//
// 锁序 organizations → org_members → org_wallets（spec §4.3 冻结）由「事务第一条
// 语句锁组织行」变成结构性事实；仓储原语再锁钱包行。45P03/40P01 只作兜底重试。
//
// 失效通路（K11，§10 表）：
//   - 成员开关/额度/重置 → 走 invalidateOrgPolicy（KindMultipliers ≤200ms；资金域
//     装载器由 ReloadMultipliers 末尾的 kick 触发，仍是唯一写者）；
//   - 钱包 credit/debit/write_off → **不接 NOTIFY**（钱包变动是管理面低频动作，
//     广播=风暴；预检最多 10s 陈旧，结算/管理面 DB 是权威）。

import (
	"context"
	"strings"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/pkg/logx"
)

const (
	// orgFundsAmountMax 单笔资金操作上限（毫分；1e12 毫分 = 10 亿分 = 1000 万元…
	// 按本项目口径 1 USD = 100000 毫分 ⇒ 1e12 毫分 = 1000 万美元量级）。作用只是
	// 防溢出/手滑巨款，不是业务额度：balance/amount 在 int64 内安全相加。
	orgFundsAmountMax int64 = 1_000_000_000_000
	// orgFundsRequestKeyMax / orgFundsMemoMax 与 org_balance_logs 列宽一致。
	orgFundsRequestKeyMax = 64
	orgFundsMemoMax       = 200
	// orgLedgerDefaultLimit / orgLedgerMaxLimit 台账分页（id 降序）。
	orgLedgerDefaultLimit = 100
	orgLedgerMaxLimit     = 200
)

// GetOrgWallet 组织钱包（管理面 GET /organizations/{id}/wallet）。
func (s *Service) GetOrgWallet(ctx context.Context, orgID int64) (*domain.OrgWallet, error) {
	if _, err := s.organizationLive(ctx, orgID); err != nil {
		return nil, err
	}
	w, err := s.store.GetOrgWallet(ctx, orgID)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return w, nil
}

// CreditOrgWallet 充值（先抵应收再入余额；requestKey 幂等，org 作用域）。
// 第二个返回值为 true = 幂等重放（未再次入账）。
func (s *Service) CreditOrgWallet(ctx context.Context, orgID, amount int64, requestKey, memo *string, actorID int64) (*domain.OrgWallet, bool, error) {
	return s.orgWalletWrite(ctx, orgID, amount, requestKey, memo, actorID,
		func(tx repository.TxStore, kind string, key, note *string, actor *int64) (*domain.OrgWallet, bool, error) {
			return tx.CreditOrgWallet(ctx, orgID, amount, kind, key, actor, note)
		}, domain.OrgBalanceKindAdminCredit, "org wallet credited")
}

// DebitOrgWallet 扣款（balance >= amount 否则 409；requestKey 幂等）。
func (s *Service) DebitOrgWallet(ctx context.Context, orgID, amount int64, requestKey, memo *string, actorID int64) (*domain.OrgWallet, bool, error) {
	return s.orgWalletWrite(ctx, orgID, amount, requestKey, memo, actorID,
		func(tx repository.TxStore, kind string, key, note *string, actor *int64) (*domain.OrgWallet, bool, error) {
			return tx.DebitOrgWallet(ctx, orgID, amount, kind, key, actor, note)
		}, domain.OrgBalanceKindAdminDebit, "org wallet debited")
}

// WriteOffOrgWallet 核销应收（receivables >= amount 否则 409；requestKey 幂等）。
// spec §9.2 的冻结端点表里没有 write_off 路由——本阶段它是**原语**（P4 转账/
// 运维脚本的复用面），由服务层单测 + PG 矩阵覆盖，不暴露 HTTP。
func (s *Service) WriteOffOrgWallet(ctx context.Context, orgID, amount int64, requestKey, memo *string, actorID int64) (*domain.OrgWallet, bool, error) {
	return s.orgWalletWrite(ctx, orgID, amount, requestKey, memo, actorID,
		func(tx repository.TxStore, kind string, key, note *string, actor *int64) (*domain.OrgWallet, bool, error) {
			return tx.WriteOffOrgWallet(ctx, orgID, amount, key, actor, note)
		}, domain.OrgBalanceKindWriteOff, "org receivables written off")
}

// orgWalletWrite 资金写公共路径：组织存在（404）→ 金额/幂等键/备注校验（400）→
// 事务（锁组织 → 原语）→ 日志。kind 由调用点给出（白名单常量，不接受来电字符串）。
func (s *Service) orgWalletWrite(ctx context.Context, orgID, amount int64, requestKey, memo *string, actorID int64,
	op func(tx repository.TxStore, kind string, key, note *string, actor *int64) (*domain.OrgWallet, bool, error),
	kind, logMsg string) (*domain.OrgWallet, bool, error) {
	if _, err := s.organizationLive(ctx, orgID); err != nil {
		return nil, false, err
	}
	if amount <= 0 || amount > orgFundsAmountMax {
		return nil, false, ErrInvalidInput
	}
	key, err := normalizeOrgRequestKey(requestKey)
	if err != nil {
		return nil, false, err
	}
	note, err := normalizeOrgMemo(memo)
	if err != nil {
		return nil, false, err
	}
	var actor *int64
	if actorID > 0 {
		id := actorID
		actor = &id
	}
	var (
		wallet *domain.OrgWallet
		// created 是仓储原语的返回值语义（true = 本次真的记账）；对外的
		// duplicated 是它的反面（true = request_key 命中已有流水，未再次记账）。
		created bool
	)
	txErr := s.orgFundTx(ctx, orgID, func(tx repository.TxStore) error {
		var err error
		wallet, created, err = op(tx, kind, key, note, actor)
		return err
	})
	if txErr != nil {
		return nil, false, mapOrgWriteErr(txErr)
	}
	duplicated := !created
	s.log.Info(logMsg, logx.Int64("org_id", orgID), logx.Int64("amount_millis", amount),
		logx.String("kind", kind), logx.Bool("duplicated", duplicated),
		logx.Int64("actor_id", actorID))
	return wallet, duplicated, nil
}

// ListOrgLedger 组织资金台账（GET /organizations/{id}/ledger；id 降序）。
func (s *Service) ListOrgLedger(ctx context.Context, orgID int64, limit int) ([]*domain.OrgBalanceLog, error) {
	if _, err := s.organizationLive(ctx, orgID); err != nil {
		return nil, err
	}
	switch {
	case limit <= 0:
		limit = orgLedgerDefaultLimit
	case limit > orgLedgerMaxLimit:
		limit = orgLedgerMaxLimit
	}
	rows, err := s.store.ListOrgBalanceLogs(ctx, orgID, limit)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return rows, nil
}

// UpdateOrgMemberFunds 成员付款开关/额度两态（PATCH /organizations/{id}/members/{userID}）。
//
// **`spend_limit_millis = 0`（改为不限）时同时清 `spend_used_millis`**——判据在
// 仓储单语句里（`UpdateOrgMemberFunds`），与 key_repo 的 quota 先例逐字同构。
func (s *Service) UpdateOrgMemberFunds(ctx context.Context, orgID, userID int64, patch domain.OrgMemberFundPatch) (*domain.OrgFundMember, error) {
	if _, err := s.organizationLive(ctx, orgID); err != nil {
		return nil, err
	}
	if userID <= 0 {
		return nil, ErrInvalidInput
	}
	if patch.SpendLimitMillis != nil && (*patch.SpendLimitMillis < 0 || *patch.SpendLimitMillis > orgFundsAmountMax) {
		return nil, ErrInvalidInput
	}
	patch.OrgID, patch.UserID = orgID, userID
	var out *domain.OrgFundMember
	txErr := s.orgFundTx(ctx, orgID, func(tx repository.TxStore) error {
		var err error
		out, err = tx.UpdateOrgMemberFunds(ctx, &patch)
		return err
	})
	if txErr != nil {
		return nil, mapOrgWriteErr(txErr)
	}
	// 开关/额度是资金域事实，但改的是「谁付钱」的政策面输入：走既有
	// KindMultipliers 失效 ⇒ ReloadMultipliers 末尾 kick 资金域装载（≤200ms）。
	s.invalidateOrgPolicy(ctx)
	s.log.Info("org member funds updated", logx.Int64("org_id", orgID),
		logx.Int64("user_id", userID),
		logx.Any("use_org_balance", patch.UseOrgBalance),
		logx.Any("spend_limit_millis", patch.SpendLimitMillis))
	return out, nil
}

// ResetOrgMemberBudget 额度重置（POST /organizations/{id}/members/{userID}/budget/reset）：
// 清零累计已用 + 审计行（kind=budget_reset，amount=重置前已用额）。返回重置前已用额。
func (s *Service) ResetOrgMemberBudget(ctx context.Context, orgID, userID, actorID int64) (int64, error) {
	if _, err := s.organizationLive(ctx, orgID); err != nil {
		return 0, err
	}
	if userID <= 0 {
		return 0, ErrInvalidInput
	}
	var prev int64
	txErr := s.orgFundTx(ctx, orgID, func(tx repository.TxStore) error {
		var err error
		prev, err = tx.ResetOrgMemberBudget(ctx, orgID, userID, actorID)
		return err
	})
	if txErr != nil {
		return 0, mapOrgWriteErr(txErr)
	}
	s.invalidateOrgPolicy(ctx)
	s.log.Info("org member budget reset", logx.Int64("org_id", orgID),
		logx.Int64("user_id", userID), logx.Int64("prev_used_millis", prev),
		logx.Int64("actor_id", actorID))
	return prev, nil
}

// orgFundTx 资金写事务形态（唯一实现）：withOrgWriteRetry 包 WithTx，**不**预先锁
// organizations 行——资金原语的第一条语句是它真正要改的行锁（org_wallets 行 /
// org_members 行），见下方锁序论证。重试安全性：单事务整体重放；幂等键让重复请求收敛。
//
// # 为什么资金原语不先锁 organizations（P3 真库实测修正，不是风格）
//
// spec §4.3 冻结的锁序 organizations → org_members → org_wallets → users 针对**替换/
// 转账事务**（多表、行集交叠、必须结构性防环）。资金原语只改钱包/成员单行 + 插一条
// org_balance_logs；而 `org_balance_logs.org_id` 的 FK 会让**插流水**在同一事务里对
// organizations 行取 `FOR KEY SHARE`。于是「先锁 organizations FOR UPDATE、再锁
// org_wallets」的资金事务与 org 结算语句（先 wallet_pre FOR UPDATE、arrears_log 插入
// 时对 organizations 取 KEY SHARE）构成 **ABBA 死锁**——P3 并发用例
// `TestPGOrgFundsConcurrentSettleIdentity` 真库实测 40P01：
//
//	credit:  LockOrganization(FOR UPDATE organizations) → lockOrgWallet → 等结算释放钱包
//	settle:  wallet_pre FOR UPDATE(org_wallets) → arrears_log INSERT → 等 credit 释放 organizations
//
// 因此资金原语的**实际顺序**是：行锁（wallet/member）→ FK 的 KEY SHARE（organizations）
// ——与结算语句同序，环不存在。替换/转账事务仍以 `LockOrganization` 开头（它们的行集
// 交叠风险在 org_members/users，不在钱包）；P4 的转账若同时碰组织行与钱包行，也必须
// 按「钱包 → 组织 KEY SHARE → users」落序（在 P4 的设计里再冻结）。
func (s *Service) orgFundTx(ctx context.Context, orgID int64, fn func(tx repository.TxStore) error) error {
	_ = orgID // 组织存在性已由调用方 organizationLive 前置（404），事务内不再取组织行锁
	return s.withOrgWriteRetry(ctx, func() error {
		return s.store.WithTx(ctx, func(tx repository.TxStore) error {
			return fn(tx)
		})
	})
}

// normalizeOrgRequestKey 幂等键三态（nil/空 = 无幂等键；去空白；≤64）。
func normalizeOrgRequestKey(key *string) (*string, error) {
	if key == nil {
		return nil, nil
	}
	k := strings.TrimSpace(*key)
	if k == "" {
		return nil, nil
	}
	if len(k) > orgFundsRequestKeyMax {
		return nil, ErrInvalidInput
	}
	return &k, nil
}

// normalizeOrgMemo 备注三态（nil/空 = 无；≤200）。
func normalizeOrgMemo(memo *string) (*string, error) {
	if memo == nil {
		return nil, nil
	}
	m := strings.TrimSpace(*memo)
	if m == "" {
		return nil, nil
	}
	if len([]rune(m)) > orgFundsMemoMax {
		return nil, ErrInvalidInput
	}
	return &m, nil
}
