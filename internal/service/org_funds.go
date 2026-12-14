// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 组织**资金面**的服务层（spec 2026-12-12-org-shared-balance §3 K7′/K8、§9.2 P3：
// 钱包 credit/debit/write_off、台账、成员付款开关/额度两态/budget reset）。
//
// 所有资金写都经 `withOrgWriteRetry`（55P03/40P01 有界重试，**只作兜底**），但事务
// **锚点**按动到的资源分成三种形态（P3 锁序裁决 §8.2 / K7′；第三种是 P4 转账）：
//
//	orgFundWalletTx：动钱包的事务（credit/debit/write_off）
//	    首锁 = 仓储原语里的 org_wallets 行（`SELECT … FOR UPDATE`）；**不**预锁
//	    organizations。组织行的锁由流水插入的外键 KEY SHARE 在语句末尾取得 ⇒
//	    实际序 org_wallets → organizations，与 org 结算车道同向。
//	orgFundPolicyTx：动成员/审计行的事务（budget reset、成员开关/额度，P4 软删/邀请）
//	    **首语句 LockOrganization**，原语随后锁 org_members 并插 org_balance_logs。
//	    不先锁组织行 ⇒ org_members → organizations 的下行序，与 P1 替换写
//	    （organizations → org_members）构成确定性 ABBA（真库 40P01，50/500 量级）。
//	orgFundTransferTx：**转账专用**（同时动钱包 + 成员/用户；见 org_transfer.go）
//	    形态与 walletTx 同构（不预锁 organizations，首锁由
//	    repository.TransferOrgFunds 的前两条语句落成 org_wallets → organizations
//	    KEY SHARE）。语义独立、不可与 wallet/policy 互相复用：转账不是「纯钱包写」
//	    （还动 org_members/users），也不是 policy 形态（那是 O-first = 246/500 40P01）。
//
// 全局全序（K7′ 冻结，`users` 永远最后）：
//
//	org_wallets → organizations(FOR KEY SHARE) → org_members → users
//
// 三种形态都是该全序的前缀；**禁止**第四种顺序（例如钱包/转账事务先锁 organizations）。
// 入口 ↔ 形态的机器判据：TestOrgFundEntryTxForms（orgWriteEntryForms）。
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
	// orgFundsAmountMax 单笔资金操作 / 转账金额 / 成员额度上限（**单位**）：
	// 10_000_000_000_000_000 单位 ÷ domain.MoneyUnitsPerUSD(1e9) = **$10,000,000**。
	// 美元语义随单位变更恢复：旧毫分口径 1e12 毫分 = $1e7；单位从 1e-5 USD 抬到
	// 1e-9 USD 后，同一 USD 金额的数字大了 1e4 倍，所以上限从 1e12 抬到 1e16
	// （保持数值不动会把单笔上限悄悄压到 $1000 = 功能退化，不是 fail-closed 安全）。
	// 作用只是防手滑巨款 / 防溢出，**不是业务额度**（不是单笔限额策略）。
	// 四个校验点共用（钱包 credit/debit/write-off、转账金额、成员 SpendLimitMillis
	// 两处）：语义相同 —— 都是「钱/额度必须落在 int64 可安全相加的量级」，
	// 拆成两个常量只会多出一处需要同步的真相。
	// int64 安全：1e16 + 1e16 = 2e16 ≪ MaxInt64 ≈ 9.22e18（约 460 倍余量）。
	orgFundsAmountMax int64 = 10_000_000_000_000_000 // = 1e16 单位 = $10,000,000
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
// 事务（**首锁钱包行** → 原语；不预锁 organizations，见 orgFundWalletTx）→ 日志。
// kind 由调用点给出（白名单常量，不接受来电字符串）。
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
	txErr := s.orgFundWalletTx(ctx, func(tx repository.TxStore) error {
		var err error
		wallet, created, err = op(tx, kind, key, note, actor)
		return err
	})
	if txErr != nil {
		return nil, false, mapOrgWriteErr(txErr)
	}
	duplicated := !created
	if !duplicated && s.orgFundReload != nil {
		// 钱包写已提交 ⇒ 请求一次资金域异步重载（AX5）：把「充值后 ≤10s 仍 402」
		// 收敛到一次装载（毫秒级）。幂等重放没有改库，不触发（0 成本）。
		// 非阻塞单槽合并；唯一的资金域写者仍是 OrgFundLoader worker（K6）。
		s.orgFundReload.RequestOrgFundReload()
	}
	s.log.Info(logMsg, logx.Int64("org_id", orgID), logx.Int64("amount_millis", amount),
		logx.String("kind", kind), logx.Bool("duplicated", duplicated),
		logx.Int64("actor_id", actorID))
	return wallet, duplicated, nil
}

// ListOrgLedger 组织资金台账（GET /organizations/{id}/ledger 与
// GET /api/user/org/ledger 的**同一实现**；id 降序）。
//
// 分页（spec org-member-selfservice S3.1）：limit 钳 [1,200]（缺省 100）、offset 负数
// 归零。**不返回 total**，「本页不满 limit」即末页信号（与 `ListOrgAudit` 同口径：
// 翻页回看不需要 O(流水行数) 的 COUNT）。
func (s *Service) ListOrgLedger(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgBalanceLog, error) {
	if _, err := s.organizationLive(ctx, orgID); err != nil {
		return nil, err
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
	rows, err := s.store.ListOrgBalanceLogs(ctx, orgID, limit, offset)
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
	txErr := s.orgFundPolicyTx(ctx, orgID, func(tx repository.TxStore) error {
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
	txErr := s.orgFundPolicyTx(ctx, orgID, func(tx repository.TxStore) error {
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

// orgFundWalletTx 动钱包的资金写事务形态（唯一实现）：withOrgWriteRetry 包 WithTx，
// **不**预先锁 organizations 行——资金原语的第一条语句是它真正要改的行锁
// （`org_wallets` 行，见 repository.lockOrgWallet）。
//
// # 为什么钱包事不先锁 organizations（P3 真库裁决 K7′，不是风格）
//
// `org_balance_logs.org_id` 的外键会让**插流水**在同一事务里对 organizations 行取
// `FOR KEY SHARE`（AFTER ROW 触发器，语句末尾）。若先锁 organizations FOR UPDATE，
// 则钱包事务序变成 `organizations → org_wallets`，与 org 结算车道修复后的
// `org_wallets → organizations(KEY SHARE)` 反向 ⇒ credit × settle 确定性 ABBA
// （真库复现 40P01）。不预锁 ⇒ 实际序 `org_wallets → organizations`，与 K7′ 全序
// 同向前缀。
//
// 动成员/审计行的写事务**不要**用本形态：见 orgFundPolicyTx。
func (s *Service) orgFundWalletTx(ctx context.Context, fn func(tx repository.TxStore) error) error {
	return s.withOrgWriteRetry(ctx, func() error {
		return s.store.WithTx(ctx, func(tx repository.TxStore) error {
			return fn(tx)
		})
	})
}

// orgFundPolicyTx 动成员/审计行的资金写事务形态（唯一实现）：**首语句**
// `LockOrganization`（organizations 锚），原语随后锁 `org_members` 行并插
// `org_balance_logs`（外键 KEY SHARE，语句末尾）。
//
// 锚必须先于成员行：不先锁组织行时，事务序是 `org_members(FOR UPDATE) →
// organizations(KEY SHARE，外键)`——与 P1 的 `ReplaceOrgMembers`
// （`organizations FOR UPDATE → org_members`）反向 ⇒ 确定性 ABBA（P3 真库裁决：
// reset × replace 125/500、settle × replace 50/500）。加锁后本事务序 =
// `organizations → org_members`，落在 K7′ 全序的前缀上（与修复后的 org 结算车道
// `org_wallets → organizations → org_members` 同向）。
//
// 新写路径（P4 成员软删/邀请接受/owner budget reset）必须复用本形态，不得自己
// 拼第三份锁序；P4 转账（同时动钱包与成员）不在本形态内——它按
// `org_wallets → organizations(KEY SHARE) → org_members → users` 单独落序。
func (s *Service) orgFundPolicyTx(ctx context.Context, orgID int64, fn func(tx repository.TxStore) error) error {
	return s.withOrgWriteRetry(ctx, func() error {
		return s.store.WithTx(ctx, func(tx repository.TxStore) error {
			// 锁序首项必须是 organizations：本原语随后锁 org_members（budget reset 的
			// prev FOR UPDATE / 成员额度 UPDATE），并在末尾插 org_balance_logs。
			if err := tx.LockOrganization(ctx, orgID); err != nil {
				return err
			}
			return fn(tx)
		})
	})
}

// orgFundTransferTx 动钱包**且**动成员/用户的事务形态（P4 转账专用；唯一实现）：
// withOrgWriteRetry 包 WithTx，**不**预锁 organizations——`repository.TransferOrgFunds`
// 的前两条语句就是 K7′ 权威序的前缀（org_wallets FOR UPDATE → organizations FOR KEY
// SHARE），之后才 org_members → users。
//
// # 为什么不复用 orgFundPolicyTx（K7′ 的顺序约束，不是风格）
//
// orgFundPolicyTx 首语句是 `LockOrganization`（organizations FOR UPDATE）。转账若先锁
// organizations、后锁 org_wallets，与 org 结算车道的 `org_wallets → organizations(KEY
// SHARE)` 反向 ⇒ transfer × settle 的确定性 ABBA。
//
// # brief §五.0「首语句先 LockOrganization」是错误遗留（P4 锁序裁决 2026-12-12）
//
// 同一段 brief 的第一行写的 K7′（钱包先行）才是权威序；第二行的「转账事务首语句必须
// 与 orgFundPolicyTx 同形」**与 spec §3 K7′/§9.3/§19 矛盾**。裁决的真库负对照（不是
// 推断）：把 `TransferOrgFunds` 变异成 organizations-first 后，自然并发
// `transfer-in × credit` = **246/500 事务 40P01**、确定性交错 ×settle/×credit 必现
// 死锁；恢复 K7′ 后同一压测 **0/500**。机理：settle/credit 的首个组织域资源都是
// org_wallets（settle 实测 W→O→M），转账 O→W 就是反序 ABBA。「复用 policy 事务」不能
// 用于任何**动钱包**的事务——policy 形态安全的前提正是它的锁集里没有 W。
//
// ⇒ 后人别"照 policy 事务改回 O-first"。结构性保证：所有 TxStore 裸原语调用点必须
// 词法落在事务封装闭包内（`TestOrgRawPrimitiveCallSiteGate`，F11 硬化：按调用点父链
// 判闭包 + store/Orgs 面 fail-closed）——绕过封装 = 自拼锁序 = P3 实测 132/500 死锁。
func (s *Service) orgFundTransferTx(ctx context.Context, fn func(tx repository.TxStore) error) error {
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
