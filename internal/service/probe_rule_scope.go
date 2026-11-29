// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_scope.go 是**有效作用域**（scope_effective）的唯一计算点（C1）。
//
// 缺陷现场：分组被**软删**后，probe_rules.group_id 仍然指着那个 id，而巡检经
// resolveProbeRuleGroupID 把它解析成 nil ⇒ 实际探该 owner 名下**全部**账号。
// 界面当时只按 `group_id == null` 渲染作用域，于是列表写「分组 #N」而实际探全部
// ——方向从 I-1 的「漏探」翻成「静默扩大探测范围 + 成本放大」，且永久。
//
// 解法不是「前端也判一下分组存活」（那是第二份真相，必然与 worker 分叉），而是
// 让后端在规则响应里带上**判定结果**：本文件调的就是 worker 用的那个
// resolveProbeRuleGroupID，一行判断都不重复。

import (
	"context"

	"github.com/is7qin/c3api/internal/domain"
)

// probeRuleScopeEffective 报告该规则的有效作用域（domain.ProbeScopeAll /
// domain.ProbeScopeGroup）。
//
// groupID 是 resolveProbeRuleGroupID 的**产物**（nil = 该 owner 名下全部账号），
// 不是 rule.GroupID：两者的差别正是「分组被软删」这一格——直接看 rule.GroupID
// 会把已软删的分组报成 group，那正是本文件要修的缺陷。
func probeRuleScopeEffective(groupID *int64) string {
	if groupID == nil {
		return domain.ProbeScopeAll
	}
	return domain.ProbeScopeGroup
}

// annotateProbeRuleScope 就地填一条规则的 ScopeEffective。
//
// **不猜**：分组存活状态读不出来（DB 故障）时返回错误，而不是把作用域报成
// 「全部账号」。理由与 worker 同一条（见 resolveProbeRuleGroupID 注释）：一次
// 读库抖动就告诉用户「它现在探全部账号」，是**扩大了**他以为的探测范围。列表
// 因此宁可整页报错——作用域是这一页的主要信息之一，报错好过报错值。
func (s *Service) annotateProbeRuleScope(ctx context.Context, rule *domain.ProbeRule) error {
	groupID, err := resolveProbeRuleGroupID(ctx, s.store, *rule)
	if err != nil {
		return err
	}
	rule.ScopeEffective = probeRuleScopeEffective(groupID)
	return nil
}

// annotateProbeRuleScopes 是列表版（保持输入顺序，逐条填 ScopeEffective）。
//
// 为什么逐条查 GetGroup 而不是一次批量：规则的量级是「几十~几百」（人类手建的
// 配置，见 ProbeRuleTickLockKey 注释），而这里每条读的都是本地已缓存的组行；
// 为它加一个 IN 查询会把「作用域判据唯一实现」拆成两条路径（单条/批量各一份），
// 那正是本文件要避免的第二份真相。
func (s *Service) annotateProbeRuleScopes(ctx context.Context, rules []domain.ProbeRule) ([]domain.ProbeRule, error) {
	for i := range rules {
		if err := s.annotateProbeRuleScope(ctx, &rules[i]); err != nil {
			return nil, err
		}
	}
	return rules, nil
}
