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

// ProbeRuleStore 是探测规则与状态格的持久面（含账号级条件投影）。
type ProbeRuleStore interface {
	// ListProbeRules 作用域内全部规则（含已停用）。逐条携带 targets 解析错误
	// （ProbeRuleRow.TargetsErr）：一条脏规则不该让整页 500。
	ListProbeRules(ctx context.Context) ([]repository.ProbeRuleRow, error)
	// GetProbeRule 单条（越域/缺失都是 repository.ErrNotFound）。
	GetProbeRule(ctx context.Context, id int64) (repository.ProbeRuleRow, error)
	// CreateProbeRule owner 由 ctx 作用域决定。
	CreateProbeRule(ctx context.Context, in domain.ProbeRule) (domain.ProbeRule, error)
	// UpdateProbeRule 全字段更新并推进 revision（**不**刷新条件投影：那一步必须在
	// 提交之后由 service best-effort 执行，见 probe_rule.go）。
	UpdateProbeRule(ctx context.Context, id int64, in domain.ProbeRule) (domain.ProbeRule, error)
	// DeleteProbeRule 删规则（状态格随外键级联消失）并返回它**删除前的历史命中
	// 账号**（去重；越域/缺失返回 repository.ErrNotFound 且不返回任何账号）。
	// 删除与「取回删除前的历史命中集」在同一条语句里完成（没有先读后删的窗口；
	// 删除后状态行已随 CASCADE 消失，事后读不回来）。
	//
	// **刷新不在这里**：删除提交后的条件重算由 service 走唯一的
	// refreshProbeConditions 入口 best-effort 执行（与编辑路径同一份 ctx 构造与
	// 同一个计数落点）。数据层若自己刷新，失败就会回流成已提交删除的 500，且
	// 脱离取消/计数覆盖两条都会丢。
	DeleteProbeRule(ctx context.Context, id int64) ([]int64, error)

	// DueAndMissing 本 tick 该规则的候选账号（含从未探测过的，B1）。候选集由
	// **目标选择器**决定（三维 AND/OR，空 = 该 owner 作用域内全部账号）。
	DueAndMissing(ctx context.Context, ruleID, ruleRevision int64, targets domain.ProbeTargets,
		ownerScope domain.AccountScope, now time.Time, limit int) ([]repository.DueRow, error)
	// SaveState 覆盖写一个状态格（`probe_rule_state` 的**唯一**写点）。
	SaveState(ctx context.Context, state domain.ProbeRuleState) error
	// AdvanceDueBulk 一次推进整批被跳过的账号（B2），返回命中行数。
	AdvanceDueBulk(ctx context.Context, rows []repository.AdvanceDue) (int64, error)
	// ListProbeRuleStates 分页列出状态格 + 总数。
	ListProbeRuleStates(ctx context.Context, q repository.ProbeRuleStateQuery) ([]domain.ProbeRuleState, int64, error)
	// ListProbeRuleGrid 按账号分页，返回整行状态格及账号总数。
	ListProbeRuleGrid(ctx context.Context, grid string, limit, offset int) ([]repository.ProbeRuleGridCell, int64, error)
	// AcquireRuleTickLock 跨实例互斥（按规则）。
	AcquireRuleTickLock(ctx context.Context, ruleID int64) (release func(), ok bool, err error)
	// CountProbeTargetMatches 每个目标引用在该 owner 作用域内命中的账号数
	// （0 = 未命中 ⇒ 读面的 `unmatched`）。
	CountProbeTargetMatches(ctx context.Context, targets domain.ProbeTargets,
		scope domain.AccountScope) (map[repository.ProbeTargetRef]int64, error)
	// RefreshProbeConditions 重算给定账号的 probe.* 条件（唯一聚合语句），返回被
	// 删掉的条件行数。
	RefreshProbeConditions(ctx context.Context, accountIDs []int64) (int64, error)
	// ListAccountConditions 读一个账号的条件行（越域/未观测 ⇒ 空，非 ErrNotFound
	// ——作用域判断必须走账号读面，见 GetAccountConditions）。
	ListAccountConditions(ctx context.Context, accountID int64) ([]domain.AccountCondition, error)
	// AccountConditionLabels 读该账号的**现算** label 集合（key → value）——读面
	// labels 的唯一来源（spec probe-labels-picker §4.3(c)）。判据与条件聚合同一 fresh
	// 片段（probed_at 非空 + 双向 fencing），求值的是**该行规则声明的 labels**
	// 在该行事实上的结果（同 key 多值取最小 rule_id）；**不是**
	// ListProbeRuleStates 的 label 筛选（那条没有 fencing/probed_at，会让 labels 与
	// items 永久错位，见 P7-F1）。空结果 = 无 label（非 nil 空 map）。
	AccountConditionLabels(ctx context.Context, accountID int64) (map[string]string, error)
}

// farFutureNow 返回一个「足够远的 now」，用于**配置事实**查询（规则测试按钮要知道
// 命中集，不该因为「刚好没到期」而报空）。
//
// 调用方是 RunProbeRuleOnce 的命中集判定。用一个显式常量而不是 time.Now().Add(100y)
// 是因为前者读起来就是「我不关心到期时刻」。
func farFutureNow() time.Time {
	return time.Now().Add(100 * 365 * 24 * time.Hour)
}
