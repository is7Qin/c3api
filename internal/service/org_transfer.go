// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 组织**转账**服务层（spec 2026-12-12-org-shared-balance §9.3 / §19，P4）：
// in = 调用者个人余额 → 组织（先抵应收再入余额）；out = 组织 → 成员/自己（1:1，
// 平台不增值——用户 2026-12-12 裁决「transfer out 是产品决定」）。
//
// 语义（全部在**同一事务**里，锁序由 repository.TransferOrgFunds 落地）：
//   - `request_key` **必填**幂等（作用域 org_id；重放返回当前快照 + duplicated=true，
//     与 P3 credit/debit 的重放语义逐字一致）；
//   - 双分录：`org_balance_logs(kind=transfer_in|transfer_out)` +
//     用户侧 `balance_logs(source=org_transfer)` + `org_audit_log`（actor/target/prev）；
//   - `in` 先抵 receivables 再入 balance；`out` 需 `balance >= amount`（否则 409）；
//   - 任何路径都不得让 balance/receivables 变负（DB CHECK 兜底）。
//
// # 锁序（P4 锁序裁决 2026-12-12）
//
// 权威序 = K7′ **钱包先行**（`org_wallets → organizations(FOR KEY SHARE) → org_members
// → users`，由 repository.TransferOrgFunds 落序）。impl-brief §五.0「转账事务首语句
// 必须与 orgFundPolicyTx 同形（先 LockOrganization）」是**错误遗留**：真库负对照把
// 转账变异成 organizations-first 后 `transfer-in × credit` = 246/500 40P01、确定性
// 交错 ×settle/×credit 必现死锁（K7′ 0/500）。别照 policy 事务改回 O-first。
//
// # 失败面 fail-closed（P3 语义在 P4 沿用）//
// 资金域快照未装配（billing 关闭 / owner 命令不可用）时**直接 503**：不能按「0 余额」
// 或「按个人」静默继续——那会把一条没有结算车道承接的转账记成成功。余额/应收的
// 权威值在事务内从 DB 行读（锁住的那份），**不是**快照值：未装载只影响「是否允许
// 这条命令」，不能让陈旧快照参与金额判定。
//
// # 失效
//
// 转账成功后触发一次资金域异步重载（AX5：把「转账后 ≤10s 仍 402」收敛到一次装载）。
// 资金面**不接 NOTIFY**（K11：spent 每结算就变，广播=风暴）。

import (
	"context"
	"fmt"
	"strings"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/pkg/logx"
)

// TransferOrgFunds 转账（owner 资金命令）。orgID/actorID 来自 OrgScope（中间件已
// 校验 owner；事务内再校验一次，见 repository.TransferOrgFunds 的 ④）。
func (s *Service) TransferOrgFunds(ctx context.Context, orgID, actorID int64, req domain.OrgTransferRequest) (*domain.OrgTransferResult, error) {
	if orgID <= 0 || actorID <= 0 {
		return nil, ErrNotFound
	}
	if !req.Direction.Valid() || req.AmountMillis <= 0 || req.AmountMillis > orgFundsAmountMax {
		return nil, ErrInvalidInput
	}
	key := strings.TrimSpace(req.RequestKey)
	if key == "" || len(key) > orgFundsRequestKeyMax {
		return nil, fmt.Errorf("%w: request_key is required (idempotency key)", ErrInvalidInput)
	}
	memo, err := normalizeOrgMemo(req.Memo)
	if err != nil {
		return nil, err
	}
	target := req.TargetUserID
	if target < 0 {
		return nil, ErrInvalidInput
	}
	switch req.Direction {
	case domain.OrgTransferDirectionIn:
		// in 的方向是「我 → 组织」，收款方只能是调用者自己；显式指别人 = 输入错误。
		if target != 0 && target != actorID {
			return nil, fmt.Errorf("%w: transfer in targets the caller only", ErrInvalidInput)
		}
		target = actorID
	case domain.OrgTransferDirectionOut:
		if target == 0 {
			target = actorID
		}
	}
	// fail-closed：资金域未装配（billing 关闭）⇒ 明确 503，绝不静默按 0 余额/按个人。
	if s.orgFundReload == nil {
		return nil, fmt.Errorf("%w: organization funds are unavailable (billing disabled or fund view not wired)", ErrUnavailable)
	}
	in := &domain.OrgTransferRequest{
		OrgID: orgID, ActorID: actorID, Direction: req.Direction,
		AmountMillis: req.AmountMillis, RequestKey: key,
		TargetUserID: target, Memo: memo,
	}
	var out *domain.OrgTransferResult
	// orgFundTransferTx：withOrgWriteRetry + WithTx；**不**预锁 organizations——
	// repository.TransferOrgFunds 的首两条语句就是 K7′ 权威序的前缀。
	txErr := s.orgFundTransferTx(ctx, func(tx repository.TxStore) error {
		var err error
		out, err = tx.TransferOrgFunds(ctx, in)
		return err
	})
	if txErr != nil {
		return nil, mapOrgWriteErr(txErr)
	}
	if !out.Duplicated {
		// 资金域快照重载（唯一写者是 OrgFundLoader worker；这里只是 kick）。
		s.orgFundReload.RequestOrgFundReload()
	}
	s.log.Info("organization transfer", logx.Int64("org_id", orgID),
		logx.Int64("actor_id", actorID), logx.String("direction", string(out.Direction)),
		logx.Int64("amount_millis", out.AmountMillis), logx.Int64("target_user_id", out.TargetUserID),
		logx.Bool("duplicated", out.Duplicated))
	return out, nil
}
