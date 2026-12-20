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
// 这些方法都是零逻辑委托。DeleteProbeRule 也**只是**委托：它把
// ProbeRuleRepo.DeleteProbeRuleWithHistory 的返回值（删除前的历史命中账号）原样
// 上抛，不在数据层做条件投影刷新。
//
// 为什么刷新不在这里：条件是**派生数据**，它的三条纪律——best-effort（失败只体现为
// 计数差额，不让已提交的删除返回 5xx）、脱离请求取消（写已提交，客户端断连不该让
// 条件停在旧值）、计入 service 的八计数——只有 service 的 refreshProbeConditions
// 一处实现。数据层再放一份，删除驱动的刷新就会三条全丢（这正是 P6 修掉的那条缺陷）。
// 数据层只保留它唯一的不可替代职责：「删规则 + 取回历史命中集」在同一条语句里完成
// （见 probeRuleHistoryDeleteSQL：读与删共享同一快照，没有先读后删的窗口）。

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

// DeleteProbeRule 删规则并返回它**删除前**的历史命中账号（去重），供调用方在删除
// 提交后刷新条件投影（spec §5.3 触发点②）。
//
// 顺序：① 删规则并**在同一语句内**取回删除前的历史命中集（见
// probeRuleHistoryDeleteSQL）；② 命中 0 行 ⇒ ErrNotFound 且不返回任何账号（他人/
// 不存在的规则 id 不得触发任何写活动，§6）。
//
// **刷新不在这里**：返回的命中集就是刷新输入，best-effort / 脱离取消 / 计数三条
// 由 service 的 refreshProbeConditions 唯一实现（与编辑路径同构）。删除已经提交，
// 因此刷新失败绝不能回流成本方法的 error——那会把「规则已删」报成 500，重试还变
// 成 404。
func (r *Repository) DeleteProbeRule(ctx context.Context, id int64) ([]int64, error) {
	return r.ProbeRules.DeleteProbeRuleWithHistory(ctx, id)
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

func (r *Repository) ListProbeRuleGrid(ctx context.Context, grid string, limit, offset int) ([]ProbeRuleGridCell, int64, error) {
	return r.ProbeRuleStates.ListProbeRuleGrid(ctx, grid, limit, offset)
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

// AccountConditionLabels 见 AccountConditionsRepo.AccountConditionLabels
// （labels 的现算判据；与条件聚合同一 fresh 片段）。
func (r *Repository) AccountConditionLabels(ctx context.Context, accountID int64) (map[string]string, error) {
	return r.AccountConditions.AccountConditionLabels(ctx, accountID)
}
