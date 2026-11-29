// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_store.go 是探测规则的持久化面契约（Service → repository）。
//
// 单独一个接口、单独一个文件：它让「探测规则会写哪些表」在一处可见，也让
// *repository.Repository 的接线是编译期事实（少一个方法就编不过）。
//
// owner 作用域**不在这里传**：全部经 ctx（domain.AccountScopeFrom）——与账号面
// 同一条纪律，避免出现「调用方忘了传 scope」的第二条路径。

import (
	"context"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// ProbeRuleStore 是探测规则与状态格的持久面。
type ProbeRuleStore interface {
	// ListProbeRules 作用域内全部规则（含已停用）。
	ListProbeRules(ctx context.Context) ([]domain.ProbeRule, error)
	// GetProbeRule 单条（越域/缺失都是 repository.ErrNotFound）。
	GetProbeRule(ctx context.Context, id int64) (domain.ProbeRule, error)
	// CreateProbeRule owner 由 ctx 作用域决定。
	CreateProbeRule(ctx context.Context, in domain.ProbeRule) (domain.ProbeRule, error)
	// UpdateProbeRule 全字段更新并推进 revision。
	UpdateProbeRule(ctx context.Context, id int64, in domain.ProbeRule) (domain.ProbeRule, error)
	// DeleteProbeRule 删规则（状态格级联消失）。
	DeleteProbeRule(ctx context.Context, id int64) error

	// DueAndMissing 本 tick 该规则的候选账号（含从未探测过的，B1）。
	DueAndMissing(ctx context.Context, ruleID, ruleRevision int64, groupID *int64,
		ownerScope domain.AccountScope, now time.Time, limit int) ([]repository.DueRow, error)
	// SaveState 覆盖写一个状态格。
	SaveState(ctx context.Context, state domain.ProbeRuleState) error
	// AdvanceDueBulk 一次推进整批被跳过的账号（B2），返回命中行数。
	AdvanceDueBulk(ctx context.Context, rows []repository.AdvanceDue) (int64, error)
	// ListProbeRuleStates 分页列出状态格 + 总数。
	ListProbeRuleStates(ctx context.Context, q repository.ProbeRuleStateQuery) ([]domain.ProbeRuleState, int64, error)
	// AcquireRuleTickLock 跨实例互斥（按规则）。
	AcquireRuleTickLock(ctx context.Context, ruleID int64) (release func(), ok bool, err error)
}

// farFutureNow 返回一个「足够远的 now」，用于**配置事实**查询（规则测试按钮要知道
// 命中集，不该因为「刚好没到期」而报空）。
//
// 调用方是 RunProbeRuleOnce 的命中集判定。用一个显式常量而不是 time.Now().Add(100y)
// 是因为前者读起来就是「我不关心到期时刻」。
func farFutureNow() time.Time {
	return time.Now().Add(100 * 365 * 24 * time.Hour)
}
