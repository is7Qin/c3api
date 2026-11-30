// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// probe_rule_forward.go 把 ProbeRules / ProbeRuleStates / AccountConditions 三个 raw
// SQL 子仓库的方法转发到 Repository 上，使 *Repository 直接满足 service.ProbeRuleStore。
//
// 为什么要转发而不是让 service 侧写 repos.ProbeRules.X(ctx, ...)：
// service.Store 是一个**复合接口**（几十个 embed 的子接口），它的每个方法都要
// 有实现。转发让「探测规则会写哪些表」与其它面同形（一个接口 → 一个实现），
// 而不是让 service 的一部分依赖仓库的**字段结构**（那会让子仓库的拆分成为
// service 的编译期依赖）。
//
// 这些方法都是零逻辑委托——**唯一例外是 DeleteProbeRule**（它按 spec §5.3 的顺序
// 跨两个子仓库：删规则取回历史命中集 → 删提交后重算那些账号的条件）。例外写在这里
// 而不是让 service 拼两步，是因为「先读后删」的原子性只可能在数据层保证；把它放在
// 请求路径上会让任何调用方都有机会忘掉第二步。

import (
	"context"
	"time"

	"github.com/is7qin/c3api/internal/domain"
)

// ListProbeRules 见 ProbeRuleRepo.ListProbeRules。
func (r *Repository) ListProbeRules(ctx context.Context) ([]ProbeRuleRow, error) {
	return r.ProbeRules.ListProbeRules(ctx)
}

// GetProbeRule 见 ProbeRuleRepo.GetProbeRule。
func (r *Repository) GetProbeRule(ctx context.Context, id int64) (ProbeRuleRow, error) {
	return r.ProbeRules.GetProbeRule(ctx, id)
}

// CreateProbeRule 见 ProbeRuleRepo.CreateProbeRule。
func (r *Repository) CreateProbeRule(ctx context.Context, in domain.ProbeRule) (domain.ProbeRule, error) {
	return r.ProbeRules.CreateProbeRule(ctx, in)
}

// UpdateProbeRule 见 ProbeRuleRepo.UpdateProbeRule（不刷新条件投影：那一步必须在提交
// 之后由调用方 best-effort 执行，见 service）。
func (r *Repository) UpdateProbeRule(ctx context.Context, id int64, in domain.ProbeRule) (domain.ProbeRule, error) {
	return r.ProbeRules.UpdateProbeRule(ctx, id, in)
}

// DeleteProbeRule 删规则并重算它历史命中账号的条件（spec §5.3 触发点②）。
//
// 顺序：① 删规则并**在同一语句内**取回删除前的历史命中集（见
// probeRuleHistoryDeleteSQL）；② 命中 0 行 ⇒ ErrNotFound，**不做刷新**（他人/不存在
// 的规则 id 不得触发任何写活动，§6）；③ 刷新这些账号的条件——best-effort 的边界
// 在调用方（已提交的删除不该因为派生数据重算失败而回滚）。
//
// 为什么刷新失败仍返回错误：删除本身已经提交，调用方据此区分「删成功但投影滞后」
// 与「删失败」。service 侧把刷新失败降级成日志（不让已提交的删除返回 5xx）。
func (r *Repository) DeleteProbeRule(ctx context.Context, id int64) error {
	accounts, err := r.ProbeRules.DeleteProbeRuleWithHistory(ctx, id)
	if err != nil {
		return err
	}
	if _, err := r.AccountConditions.RefreshProbeConditions(ctx, accounts); err != nil {
		return err
	}
	return nil
}

// ListEnabledProbeRules 见 ProbeRuleRepo.ListEnabledProbeRules（worker 用）。
func (r *Repository) ListEnabledProbeRules(ctx context.Context) ([]ProbeRuleRow, error) {
	return r.ProbeRules.ListEnabledProbeRules(ctx)
}

// CountProbeTargetMatches 见 ProbeRuleRepo.CountProbeTargetMatches（unmatched 摘要）。
func (r *Repository) CountProbeTargetMatches(ctx context.Context, targets domain.ProbeTargets,
	scope domain.AccountScope) (map[ProbeTargetRef]int64, error) {
	return r.ProbeRules.CountProbeTargetMatches(ctx, targets, scope)
}

// DueAndMissing 见 ProbeRuleStateRepo.DueAndMissing。
func (r *Repository) DueAndMissing(ctx context.Context, ruleID, ruleRevision int64,
	targets domain.ProbeTargets, ownerScope domain.AccountScope, now time.Time, limit int) ([]DueRow, error) {
	return r.ProbeRuleStates.DueAndMissing(ctx, ruleID, ruleRevision, targets, ownerScope, now, limit)
}

// SaveState 见 ProbeRuleStateRepo.SaveState。
func (r *Repository) SaveState(ctx context.Context, state domain.ProbeRuleState) error {
	return r.ProbeRuleStates.SaveState(ctx, state)
}

// AdvanceDueBulk 见 ProbeRuleStateRepo.AdvanceDueBulk。
func (r *Repository) AdvanceDueBulk(ctx context.Context, rows []AdvanceDue) (int64, error) {
	return r.ProbeRuleStates.AdvanceDueBulk(ctx, rows)
}

// ListProbeRuleStates 见 ProbeRuleStateRepo.ListProbeRuleStates。
func (r *Repository) ListProbeRuleStates(ctx context.Context, q ProbeRuleStateQuery) ([]domain.ProbeRuleState, int64, error) {
	return r.ProbeRuleStates.ListProbeRuleStates(ctx, q)
}

// AcquireRuleTickLock 见 ProbeRuleStateRepo.AcquireRuleTickLock。
func (r *Repository) AcquireRuleTickLock(ctx context.Context, ruleID int64) (func(), bool, error) {
	return r.ProbeRuleStates.AcquireRuleTickLock(ctx, ruleID)
}

// RefreshProbeConditions 见 AccountConditionsRepo.RefreshProbeConditions（唯一聚合实现）。
func (r *Repository) RefreshProbeConditions(ctx context.Context, accountIDs []int64) (int64, error) {
	return r.AccountConditions.RefreshProbeConditions(ctx, accountIDs)
}

// ListAccountConditions 见 AccountConditionsRepo.ListAccountConditions。
func (r *Repository) ListAccountConditions(ctx context.Context, accountID int64) ([]domain.AccountCondition, error) {
	return r.AccountConditions.ListAccountConditions(ctx, accountID)
}
