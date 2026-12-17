// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// subscription_issue.go 是订阅制的**两个原语**（任务 spec §4.3；设计 §7.3「发放与
// 收口：同一事务、同一原语」）：
//
//   - `issueTx`：发放一个周期（周期行 → 授信行 → 回填 → 推进订阅时间真值）；
//   - `closeCycleTx`：收口一个周期（打 `settled_at/close_reason/unused_amount`，
//     revoke 时零化授信）。
//
// 两个原语都在**调用方的事务**里执行，各自**不**开事务。所有调用点只有四处
// （下一周期发放前 / 到期或宽限用尽 / 吊销 / 升级结算 —— 收口；后台开通 / 补发 /
// 履约 / 升级 —— 发放），一份实现。
//
// # 锁序（spec §4.2，冻结）
//
// `subscription_cycles → temp_balances → users → subscriptions`。
// 本文件的两个原语各占前半段：
//   - `lockOpenCycle` 取第一把锁（周期行 `FOR UPDATE`）——A3 并发缝
//     `testBeforeCycleLock/testAfterCycleLock` 就架在它前后；
//   - `closeCycleTx` 在周期行锁之后才 `LockTempBalanceAmount`（第二把锁），**绝不**
//     反向（先锁 temp 再等 cycle = 与 FEFO 结算语句 ABBA）。
//
// # `issueTx` 的三态（spec §1 的 `issued|skipped|already`）
//
//   - `issued`：本次真的建了周期行（唯一键未命中，`RETURNING id` 有行）；
//   - `already`：该槽该段已有周期行（`ON CONFLICT DO NOTHING` 0 行）——**不是错误**，
//     调用方按幂等处理（例如履约分支的 alreadyPaid、补发的"已发放"）；
//   - `skipped`：`B_{n+1} <= now`（整周期已过，不补发）或折算不足
//     （`domain.ShouldSkipCycle`）⇒ **不建行**，写一条 `cycle_skipped` 事件。
//
// 为什么 `skipped` 也必须写事件：它是"付款了但这一期没东西发"的唯一证据，静默丢弃
// 会让管理员无从判断该补开还是退款（设计 §7.2 第 3 条）。

import (
	"context"
	"fmt"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/pkg/logx"
)

// IssueOutcome 一次发放的三种结局（spec §1）。
type IssueOutcome string

const (
	// IssueOutcomeIssued 本次真的发放了（建了周期行）。
	IssueOutcomeIssued IssueOutcome = "issued"
	// IssueOutcomeSkipped 不发放（整周期已过 / 折算不足），已写 `cycle_skipped`。
	IssueOutcomeSkipped IssueOutcome = "skipped"
	// IssueOutcomeAlready 该槽该段已有周期行（唯一键闸门），本次无副作用。
	IssueOutcomeAlready IssueOutcome = "already"
)

// lockOpenCycle 取「最近一个未收口周期」并加行锁——收口/升级/吊销三条路径的**唯一**
// 入口（spec §5 的 A3 并发缝就架在这里）。
//
// 两个钩子的位置是契约：
//   - `testBeforeCycleLock` 在周期行锁**之前**（此时 FEFO 可以抢在收口前面扣费）；
//   - `testAfterCycleLock` 在周期行锁**之后、授信行锁之前**（收口已持有周期行，但
//     授信行还没锁——closeCycle × FEFO 的交错窗口）。
//
// 生产恒 nil；测试用 channel 屏障制造交错（**禁 time.Sleep**）。
func (s *Service) lockOpenCycle(ctx context.Context, tx repository.TxStore, subID int64) (*domain.SubscriptionCycle, error) {
	if s.testBeforeCycleLock != nil {
		s.testBeforeCycleLock(ctx)
	}
	cycle, err := tx.GetOpenCycleForUpdate(ctx, subID)
	if err != nil {
		return nil, err
	}
	if s.testAfterCycleLock != nil {
		s.testAfterCycleLock(ctx)
	}
	return cycle, nil
}

// closeCycleTx 收口周期（设计 §7.3 的唯一原语；spec §4.2 的锁序在实现里可见）：
//
//	① 周期行已由调用方 `FOR UPDATE` 锁住（`lockOpenCycle` / `GetCycleForUpdate`）；
//	② 锁授信行读当前金额（`LockTempBalanceAmount`，**只在周期行之后**）；
//	③ `unused = GREATEST(amount, 0)`（授信行可为负，作废不倒扣）；
//	④ 一次 UPDATE 写 `settled_at/close_reason/unused_amount`（`settled_at IS NULL`
//	   谓词 ⇒ 重放返回既存值、不再零化授信、不改写报表快照）；
//	⑤ `reason='revoke'` 时零化授信（权益立即终止，不追缴已用）。
//
// 参数 `cycle` 允许为 nil（没有未收口周期）：返回零值结果，调用方按"无事可做"处理。
func (s *Service) closeCycleTx(ctx context.Context, tx repository.TxStore, cycle *domain.SubscriptionCycle, reason domain.SubscriptionCloseReason) (domain.SubscriptionCycleSettlement, error) {
	if cycle == nil {
		return domain.SubscriptionCycleSettlement{Applied: false}, nil
	}
	if cycle.SettledAt != nil {
		// 行已被锁且已收口：返回既存值（重放路径；`close_reason` 由 0023 的配对
		// CHECK 保证非空，这里仍按指针判，避免 CHECK 被绕过时 panic）。
		existing := domain.SubscriptionCycleSettlement{
			Applied: false, Granted: cycle.GrantedAmount, Unused: cycle.UnusedAmount,
		}
		if cycle.CloseReason != nil {
			existing.Reason = *cycle.CloseReason
		}
		return existing, nil
	}
	var unused int64
	if cycle.GrantTempBalanceID != nil {
		amount, err := tx.LockTempBalanceAmount(ctx, *cycle.GrantTempBalanceID)
		if err != nil {
			return domain.SubscriptionCycleSettlement{}, err
		}
		if amount > 0 {
			unused = amount
		}
	}
	settlement, err := tx.SetCycleSettled(ctx, cycle.ID, reason, unused)
	if err != nil {
		return domain.SubscriptionCycleSettlement{}, err
	}
	if settlement.Applied && reason == domain.SubscriptionCloseReasonRevoke &&
		cycle.GrantTempBalanceID != nil {
		if err := tx.ZeroTempBalance(ctx, *cycle.GrantTempBalanceID); err != nil {
			return domain.SubscriptionCycleSettlement{}, err
		}
	}
	s.log.Info("subscription: cycle closed", logx.String("lane", "close"),
		logx.Int64("subscription_id", cycle.SubscriptionID),
		logx.Int("cycle_index", cycle.CycleIndex),
		logx.String("close_reason", string(reason)),
		logx.Int64("unused_units", settlement.Unused))
	return settlement, nil
}

// closeExpiredCycleTx 收口当前未结周期；续费时必须在扣款前按 cycles → temp → users 取锁。
func (s *Service) closeExpiredCycleTx(ctx context.Context, tx repository.TxStore, subID int64) error {
	open, err := s.lockOpenCycle(ctx, tx, subID)
	if err != nil {
		return err
	}
	_, err = s.closeCycleTx(ctx, tx, open, domain.SubscriptionCloseReasonExpire)
	return err
}

// hasPaidSlotTx 只判本用户是否已付；重复支付、错绑订单的审计仍由 sweep 负责。
func hasPaidSlotTx(ctx context.Context, tx repository.TxStore, sub *domain.Subscription, n int) (bool, error) {
	orders, err := tx.ListPaidOrdersForSlot(ctx, sub.ID, n, 0)
	if err != nil {
		return false, err
	}
	for _, o := range orders {
		if o.UserID == sub.UserID {
			return true, nil
		}
	}
	return false, nil
}

// renewalPendingTx 仅在命令将自然到期时检查：checkout 要等零宽限的首次尝试；
// 迟付回调只保护此前已付、动作 B 仍能补发的下一槽，不能把本次迟付算进去。
func (s *Service) renewalPendingTx(ctx context.Context, tx repository.TxStore, sub *domain.Subscription, now time.Time, checkout bool) (bool, error) {
	if !sweepRenewalCandidate(sub, now) {
		return false, nil
	}
	next, err := tx.NextCycleIndex(ctx, sub.ID)
	if err != nil {
		return false, err
	}
	if checkout && sub.GraceDays == 0 {
		return next != 0, nil
	}
	return s.hasPaidRenewalTx(ctx, tx, sub, next, now)
}

// hasPaidRenewalTx 只保护动作 B 能补发的已付单：必须已有周期，且下一期未整期错过。
func (s *Service) hasPaidRenewalTx(ctx context.Context, tx repository.TxStore, sub *domain.Subscription, next int, now time.Time) (bool, error) {
	if next == 0 {
		return false, nil
	}
	end, err := s.nextBoundary(sub)
	if err != nil || !end.After(now) {
		return false, err
	}
	return hasPaidSlotTx(ctx, tx, sub, next)
}

// expireSubscriptionTx 调用方已锁订阅并确认本次自然到期；不用于余额不足、吊销或 lag。
func (s *Service) expireSubscriptionTx(ctx context.Context, tx repository.TxStore, sub *domain.Subscription, now time.Time) error {
	if err := s.closeExpiredCycleTx(ctx, tx, sub.ID); err != nil {
		return err
	}
	if err := tx.ClosePendingSubscriptionOrders(ctx, sub.ID, -1, -1); err != nil {
		return err
	}
	if _, err := s.recomputeStatusTx(ctx, tx, sub, now); err != nil {
		return err
	}
	reason := "period_end"
	if sub.GraceDays > 0 && sub.AutoRenew {
		reason = "grace_exhausted"
	}
	return s.insertEventTx(ctx, tx, sub.ID, -1,
		domain.SubscriptionEventExpired, domain.SubscriptionActorWorker, 0,
		map[string]any{"reason": reason})
}

// issueTx 发放一个周期（设计 §7.3 伪码逐条；spec §1 的实现口径）。
//
//	period_start = max(B_n, now)、period_end = B_{n+1}
//	B_{n+1} <= now            ⇒ cycle_skipped，不建行
//	bp = ProrationBP(B_n, B_{n+1}, now, 容差)
//	ShouldSkipCycle(bp, allowance) ⇒ cycle_skipped，不建行
//	amount = GrantedUnits(allowance, bp)
//	INSERT cycle (ON CONFLICT DO NOTHING RETURNING) ⇒ 0 行 = already
//	INSERT temp_balances (amount>0 时) → 回填 grant_temp_balance_id
//	UPDATE subscriptions period_start/period_end/status='active'
//
// `charged` 是本期的**实收**（采购单 = 订单金额；管理员补发 = 0），只在建行时落
// `charged_amount`（升级段走 `UpdateCycleUpgrade` 一次写齐，不走本函数）。
//
// `n` 只能是当前或下一槽。独立读回下标复核，不信任调用方传入的槽号。
func (s *Service) issueTx(
	ctx context.Context, tx repository.TxStore, sub *domain.Subscription,
	n, segment int, orderID *int64, charged int64,
	actor domain.SubscriptionActorKind, actorID int64, now time.Time,
) (IssueOutcome, error) {
	next, err := tx.NextCycleIndex(ctx, sub.ID)
	if err != nil {
		return IssueOutcomeSkipped, err
	}
	boundaryStart, boundaryEnd, err := s.cycleBoundary(sub, max(next-1, 0), n)
	if err != nil {
		return IssueOutcomeSkipped, err
	}
	// ① 整周期已过 ⇒ 不补发（绝不签发已过期授信，设计 §7.2）。
	if !boundaryEnd.After(now) {
		return IssueOutcomeSkipped, s.insertEventTx(ctx, tx, sub.ID, n,
			domain.SubscriptionEventCycleSkipped, actor, actorID,
			map[string]any{"reason": "period_elapsed"})
	}
	// ② 折算（容差 = 2 × sweep_interval，单调来源 `subscriptionTolerance`）。
	bp := domain.ProrationBP(boundaryStart, boundaryEnd, now, s.subscriptionTolerance())
	if domain.ShouldSkipCycle(bp, sub.Allowance) {
		return IssueOutcomeSkipped, s.insertEventTx(ctx, tx, sub.ID, n,
			domain.SubscriptionEventCycleSkipped, actor, actorID,
			map[string]any{"reason": "prorated_to_zero", "proration_bp": bp})
	}
	amount := domain.GrantedUnits(sub.Allowance, bp)
	periodStart := boundaryStart
	if periodStart.Before(now) {
		periodStart = now // 迟到只让首期变短，不吞已付时长
	}
	// `initial_partial` 只在**首期**且不满整周期时写（设计 §6.1）；升级段由
	// `UpdateCycleUpgrade` 写 `upgrade`。
	var changeKind *domain.SubscriptionChangeKind
	if n == 0 && bp < 10000 {
		kind := domain.SubscriptionChangeInitialPartial
		changeKind = &kind
	}
	cycleID, inserted, err := tx.InsertCycle(ctx, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: n, Segment: segment,
		PlanID: sub.PlanID, PeriodKind: sub.PeriodKind, PeriodCount: sub.PeriodCount,
		Price: sub.Price, Allowance: sub.Allowance, GroupID: sub.GroupID,
		ConcurrencyFloor: sub.ConcurrencyFloor, GraceDays: sub.GraceDays,
		PeriodStart: periodStart, PeriodEnd: boundaryEnd,
		GrantedAmount: amount, ProrationBP: bp, ChargedAmount: charged,
		ChangeKind: changeKind, OrderID: orderID,
	})
	if err != nil {
		return IssueOutcomeSkipped, err
	}
	if !inserted {
		return IssueOutcomeAlready, nil
	}
	// ③ 授信行 + 回填。`amount == 0`（纯权益套餐）**不建**授信行：
	// temp_balances 的回收谓词是 `amount > 0`，0 额行永远回收不掉（只会成为永久垃圾），
	// 而 `grant_temp_balance_id` 为 NULL 正好表达"这一期没有可调的授信"——管理员
	// 「改本期」对这类周期返回 409（spec §1）。
	var tempID *int64
	if amount > 0 {
		note := fmt.Sprintf("sub:%d:%d", sub.ID, n)
		id, err := tx.CreateTempBalanceReturningID(ctx, sub.UserID, amount, &boundaryEnd, &note)
		if err != nil {
			return IssueOutcomeSkipped, err
		}
		if err := tx.SetCycleGrant(ctx, cycleID, id); err != nil {
			return IssueOutcomeSkipped, err
		}
		tempID = &id
	}
	// ④ 推进时间真值（`B_n/B_{n+1}`）与状态。**不改** started_at/anchor_day。
	if err := tx.UpdateSubscriptionActivation(ctx, sub.ID, boundaryStart, boundaryEnd,
		domain.SubscriptionStatusActive); err != nil {
		return IssueOutcomeSkipped, err
	}
	sub.PeriodStart, sub.PeriodEnd = boundaryStart, boundaryEnd
	sub.Status = domain.SubscriptionStatusActive
	s.log.Info("subscription: cycle issued", logx.String("lane", "issue"),
		logx.Int64("subscription_id", sub.ID), logx.Int("cycle_index", n),
		logx.Int("segment", segment), logx.Int64("grant_units", amount),
		logx.Int("proration_bp", bp), logx.Int64("charged_units", charged),
		logx.Int64("grant_temp_balance_id", derefInt64(tempID)))
	return IssueOutcomeIssued, nil
}

// derefInt64 日志用的指针解引用（nil ⇒ 0，不 panic）。
func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
