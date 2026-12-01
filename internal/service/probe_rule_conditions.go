// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_conditions.go 是**账号级条件投影**的服务面：唯一刷新入口
// （refreshProbeConditions）、目标摘要（probeTargetSummaries）与条件读面
// （GetAccountConditions）。
//
// 三条纪律（与 repository/account_conditions_repo.go 的聚合实现成对）：
//
//  1. 刷新是**无条件重算**：每次刷新都按当时的已提交状态重算整行，不设任何
//     「旧快照」时间戳守卫（观测集合收缩时 MAX(probed_at) 会变小，那是正确值）。
//  2. 触发点只有两处：worker 每 tick 批末（本 tick 真探过的账号）与规则的编辑/删除
//     （历史命中集，事件驱动）。第 ② 个触发点的两条写路径**同构**：历史命中集一处
//     读状态行（编辑）、一处由删除语句回传（删除），但 ctx 构造与计数落点是同一份。
//  3. 请求路径上的刷新是 **best-effort**：失败只体现为 conditions_refreshed 的差额，
//     不让已提交的编辑/删除返回 500；但读面（GetAccountConditions）的 DB 故障必须
//     500——绝不返回空列表伪装「没有条件」。

import (
	"context"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// probeConditionsRefreshTimeout 是请求路径上条件重算的**上限**。
//
// 重算跑在写请求的路径上（§5.4：调用方接受这段同步开销），但它必须**不跟随请求
// 取消**：编辑已经提交，客户端断连不该让条件停在旧值上（与 publish/reload 同一条
// 纪律）。裸 context.WithoutCancel 无界 ⇒ 与 settings 本地 Apply 同口径加 30s。
const probeConditionsRefreshTimeout = 30 * time.Second

// condition label 词表（§4.3）。只读派生、不落库。
//
// 这里只放**名字**：降智判据（含阈值来源）是仓储那条 fresh SQL 与本包的纯委托，
// service 不认识任何阈值数字。
const (
	probeLabelQuality  = "probe.quality"
	probeLabelDegraded = "degraded"
)

// AccountConditionsView 是 GET /accounts/{id}/conditions 的读面值。
//
// Items 与 Labels 是**不同时点**的同一份观测：Items 是 `account_conditions` 的批末
// 快照，Labels 按**同一 fresh 片段**现算（`HasFreshDegradedCondition`），因此差异只
// 可能来自时间窗（≤1 个探测 interval），且方向恒为 **Labels 不旧于 Items**（现算值
// 不可能落后于上一次刷新）。契约里明示了这一点，调用方不得假定二者同步。
type AccountConditionsView struct {
	Items  []domain.AccountCondition
	Labels map[string]string
}

// GetAccountConditions 读账号级条件投影（items = 批末快照；labels = 现算）。
//
// 越域/缺失一律 404：`account_conditions` 没有 owner 列（归属在 accounts 上），
// 所以作用域判断必须走**既有账号读面**。`ListAccountConditions` 对越域返回空列表
// ——它与「从未观测」同形，**不能**当越域判据（那会把 404 变成 200 []）。
func (s *Service) GetAccountConditions(ctx context.Context, accountID int64) (AccountConditionsView, error) {
	if _, err := s.store.GetAccount(ctx, accountID); err != nil {
		return AccountConditionsView{}, mapRepoErr(err)
	}
	items, err := s.store.ListAccountConditions(ctx, accountID)
	if err != nil {
		// DB 故障 ⇒ 500（不返回空列表伪装「无条件」）。
		return AccountConditionsView{}, mapRepoErr(err)
	}
	if items == nil {
		items = []domain.AccountCondition{}
	}
	// labels **现算**（不是快照），且判据必须与 items 的聚合**同源**：同一 fresh
	// 片段（probed_at 非空 + 双向 fencing）+ 同一域阈值。用 `ListProbeRuleStates` 的
	// degraded 筛选（只有 outcome/计数、没有 fresh 判据）会让两条确定性路径永久错位：
	// ① 规则停用/编辑（revision+1）后投影删行、labels 仍读旧格；② 0008 升级后遗留
	// 格 `probed_at IS NULL`。因此这里只问仓储一个问题：有没有 fresh 的降智格。
	degraded, err := s.store.HasFreshDegradedCondition(ctx, accountID)
	if err != nil {
		return AccountConditionsView{}, mapRepoErr(err)
	}
	labels := make(map[string]string, 1)
	if degraded {
		labels[probeLabelQuality] = probeLabelDegraded
	}
	return AccountConditionsView{Items: items, Labels: labels}, nil
}

// probeTargetSummaries 给一批规则填**只读**目标摘要（列表页**一次往返**）。
//
// 为什么能一次往返：per-id 的命中数（CountProbeTargetMatches）与规则无关——同
// owner 作用域、同基座谓词，一个 id 命中的账号数恒定。因此把整页所有引用取并集、
// 查一次，再逐规则切分「命中 / 未命中」。逐规则查就是 N+1（spec §5.1 明令禁止）。
//
// 读不出（DB 故障）⇒ 整页报错：空摘要会说「全都命中」，那是谎报。
//
// ⚠ ResolvedAccounts 的取数限制见 ProbeTargetSummary 的注释（三维合取基数需要
// 专用聚合语句，属数据层）。
func (s *Service) probeTargetSummaries(ctx context.Context, rules []domain.ProbeRule) (map[int64]ProbeTargetSummary, error) {
	out := make(map[int64]ProbeTargetSummary, len(rules))
	if len(rules) == 0 {
		return out, nil
	}
	scope := domain.AccountScopeFrom(ctx)
	var union domain.ProbeTargets
	for _, rule := range rules {
		union.Groups = append(union.Groups, rule.Targets.Groups...)
		union.Templates = append(union.Templates, rule.Targets.Templates...)
		union.Accounts = append(union.Accounts, rule.Targets.Accounts...)
	}
	union = domain.CanonicalTargets(union)
	matches := map[repository.ProbeTargetRef]int64{}
	if !union.IsZero() {
		m, err := s.store.CountProbeTargetMatches(ctx, union, scope)
		if err != nil {
			return nil, err
		}
		matches = m
	}
	for _, rule := range rules {
		out[rule.ID] = probeTargetSummaryFor(rule.Targets, matches)
	}
	return out, nil
}

// probeTargetSummaryFor 把一条规则的选择器切分成「命中的 id」与「未命中的 id」。
//
// 两个列表都**恒非 nil**（契约里 required，空维度 = 空数组而不是 null）：JSON 的
// null 与 [] 在前端是两种形状，空格子渲染成「未知」比渲染成「没有未命中」更糟。
func probeTargetSummaryFor(targets domain.ProbeTargets, matches map[repository.ProbeTargetRef]int64) ProbeTargetSummary {
	canonical := domain.CanonicalTargets(targets)
	summary := ProbeTargetSummary{
		Groups:    []int64{},
		Templates: []int64{},
		Accounts:  []int64{},
		Unmatched: ProbeTargetUnmatched{
			Groups:    []int64{},
			Templates: []int64{},
			Accounts:  []int64{},
		},
	}
	split := func(dim string, ids []int64) (matched, unmatched []int64) {
		if len(ids) == 0 {
			return []int64{}, []int64{}
		}
		matched = make([]int64, 0, len(ids))
		unmatched = make([]int64, 0, len(ids))
		for _, id := range ids {
			if matches[repository.ProbeTargetRef{Dim: dim, ID: id}] > 0 {
				matched = append(matched, id)
			} else {
				unmatched = append(unmatched, id)
			}
		}
		return matched, unmatched
	}
	summary.Groups, summary.Unmatched.Groups = split(domain.ProbeTargetDimGroups, canonical.Groups)
	summary.Templates, summary.Unmatched.Templates = split(domain.ProbeTargetDimTemplates, canonical.Templates)
	summary.Accounts, summary.Unmatched.Accounts = split(domain.ProbeTargetDimAccounts, canonical.Accounts)
	// 三维合取的基数需要专用语句；accounts 单独成维时合取就退化成逐账号命中 ⇒
	// 这一个形态可以精确给出。其余形态返回 nil（未知），不返回 0（0 = 一个都不探）。
	if len(canonical.Groups) == 0 && len(canonical.Templates) == 0 && len(canonical.Accounts) > 0 {
		resolved := int64(len(summary.Accounts))
		summary.ResolvedAccounts = &resolved
	}
	return summary
}

// refreshProbeConditions 是条件投影的**唯一服务面入口**（worker 批末与规则事件共用）。
//
// best-effort：失败只体现为 `conditions_refreshed` 的差额（§5.3/§7）——不加日志字段、
// 不返回错误。这条「安静」是刻意的：任何一次刷新都在提交之后，重算失败的正确后果
// 是「派生数据滞后一个 interval」，不是让用户的编辑失败。
func (s *Service) refreshProbeConditions(ctx context.Context, accountIDs []int64) {
	if len(accountIDs) == 0 {
		return
	}
	deleted, err := s.store.RefreshProbeConditions(ctx, accountIDs)
	if err != nil {
		return
	}
	s.probeRuleStats.conditionsRefreshed.Add(int64(len(accountIDs)))
	s.probeRuleStats.conditionsDeleted.Add(deleted)
}

// probeRuleHistoryAccounts 取该规则**历史命中集**的账号（= 有状态行的账号）。
//
// 为什么不是「当前目标集」：规则被编辑/删除后掉出目标集的那些账号，恰恰是收缩
// 重算要覆盖的那批（§5.3 触发点②按历史命中集，否则「掉出目标集的账号永远不
// 刷新」）。读面用 ListProbeRuleStates（唯一带 owner 谓词的状态读面）——
// 越域规则 id 在这里读不到任何行，因此也不会触发任何写活动。
func (s *Service) probeRuleHistoryAccounts(ctx context.Context, ruleID int64) ([]int64, error) {
	// 单页 500：一条规则的历史命中集 = 它覆盖过的账号数（上限受每 tick 批大小与
	// 规则数约束），分页只为不把「几千个账号」压进一次查询。
	const pageSize = 500
	out := make([]int64, 0, pageSize)
	seen := make(map[int64]struct{}, pageSize)
	for offset := 0; ; {
		states, total, err := s.store.ListProbeRuleStates(ctx, repository.ProbeRuleStateQuery{
			RuleID: ruleID,
			Limit:  pageSize,
			Offset: offset,
		})
		if err != nil {
			return nil, err
		}
		for _, state := range states {
			if _, dup := seen[state.AccountID]; dup {
				continue
			}
			seen[state.AccountID] = struct{}{}
			out = append(out, state.AccountID)
		}
		offset += len(states)
		if len(states) == 0 || int64(offset) >= total {
			return out, nil
		}
	}
}

// refreshProbeRuleHistory 在规则**编辑**提交后重算它历史命中集的账号条件。
//
// ① 必须提交后调用（否则重算的 CTE 仍看得见旧 revision）；② 不跟随请求取消（编辑
// 已提交，客户端断连不该让条件停在旧值）；③ 有界（30s）且 best-effort——读不出
// 历史命中集时静默跳过，绝不让已提交的编辑变成 500。
//
// 历史命中集走 ListProbeRuleStates：编辑不删状态行，所以事后还读得到（删除路径
// 读不到，见 refreshProbeRuleDeletedAccounts）。
func (s *Service) refreshProbeRuleHistory(ctx context.Context, ruleID int64) {
	rctx, cancel := probeConditionsRefreshContext(ctx)
	defer cancel()
	accounts, err := s.probeRuleHistoryAccounts(rctx, ruleID)
	if err != nil {
		return
	}
	s.refreshProbeConditions(rctx, accounts)
}

// probeConditionsRefreshContext 是两条规则写路径**共用**的刷新 ctx 构造。
//
// 写事务已经提交 ⇒ 刷新必须脱离请求取消（`WithoutCancel`）；裸 WithoutCancel 无界
// ⇒ 与 settings 本地 Apply 同口径加 30s 上限。抽成一个构造函数而不是各写一遍，是
// 为了让「编辑路径与删除路径在取消免疫/有界这两点上同构」是**编译期可见**的事实
// ——复制一份 ctx 拼装就是这两条路径开始分叉的地方。
func probeConditionsRefreshContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), probeConditionsRefreshTimeout)
}

// refreshProbeRuleDeletedAccounts 在规则**删除**提交后重算历史命中集的账号条件。
//
// 与刷新编辑路径的分工只有一处：删除后状态行已随外键 CASCADE 消失，
// ListProbeRuleStates 读不回来，命中集只能由删除语句本身回传
// （store.DeleteProbeRule 的返回值）。除此之外完全同构——同一个 ctx 构造
// （probeConditionsRefreshContext）与同一个唯一入口（refreshProbeConditions，含
// best-effort 吞错与八计数）。
func (s *Service) refreshProbeRuleDeletedAccounts(ctx context.Context, accounts []int64) {
	rctx, cancel := probeConditionsRefreshContext(ctx)
	defer cancel()
	s.refreshProbeConditions(rctx, accounts)
}
