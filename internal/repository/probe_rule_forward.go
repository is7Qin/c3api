// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// probe_rule_forward.go 把 ProbeRules / ProbeRuleStates 两个 raw SQL 子仓库的方法
// 转发到 Repository 上，使 *Repository 直接满足 service.ProbeRuleStore。
//
// 为什么要转发而不是让 service 侧写 repos.ProbeRules.X(ctx, ...)：
// service.Store 是一个**复合接口**（几十个 embed 的子接口），它的每个方法都要
// 有实现。转发让「探测规则会写哪些表」与其它面同形（一个接口 → 一个实现），
// 而不是让 service 的一部分依赖仓库的**字段结构**（那会让子仓库的拆分成为
// service 的编译期依赖）。
//
// 这些方法都是零逻辑委托：任何在这里出现的判断都意味着有第二份真值。

import (
	"context"
	"time"

	"github.com/is7qin/c3api/internal/domain"
)

// ListProbeRules 见 ProbeRuleRepo.ListProbeRules。
func (r *Repository) ListProbeRules(ctx context.Context) ([]domain.ProbeRule, error) {
	return r.ProbeRules.ListProbeRules(ctx)
}

// GetProbeRule 见 ProbeRuleRepo.GetProbeRule。
func (r *Repository) GetProbeRule(ctx context.Context, id int64) (domain.ProbeRule, error) {
	return r.ProbeRules.GetProbeRule(ctx, id)
}

// CreateProbeRule 见 ProbeRuleRepo.CreateProbeRule。
func (r *Repository) CreateProbeRule(ctx context.Context, in domain.ProbeRule) (domain.ProbeRule, error) {
	return r.ProbeRules.CreateProbeRule(ctx, in)
}

// UpdateProbeRule 见 ProbeRuleRepo.UpdateProbeRule。
func (r *Repository) UpdateProbeRule(ctx context.Context, id int64, in domain.ProbeRule) (domain.ProbeRule, error) {
	return r.ProbeRules.UpdateProbeRule(ctx, id, in)
}

// DeleteProbeRule 见 ProbeRuleRepo.DeleteProbeRule。
func (r *Repository) DeleteProbeRule(ctx context.Context, id int64) error {
	return r.ProbeRules.DeleteProbeRule(ctx, id)
}

// ListEnabledProbeRules 见 ProbeRuleRepo.ListEnabledProbeRules（worker 用）。
func (r *Repository) ListEnabledProbeRules(ctx context.Context) ([]domain.ProbeRule, error) {
	return r.ProbeRules.ListEnabledProbeRules(ctx)
}

// DueAndMissing 见 ProbeRuleStateRepo.DueAndMissing。
func (r *Repository) DueAndMissing(ctx context.Context, ruleID, ruleRevision int64, groupID *int64,
	ownerScope domain.AccountScope, now time.Time, limit int) ([]DueRow, error) {
	return r.ProbeRuleStates.DueAndMissing(ctx, ruleID, ruleRevision, groupID, ownerScope, now, limit)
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
