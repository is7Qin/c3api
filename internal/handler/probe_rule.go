// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// probe_rule.go 是探测规则的管理面 HTTP 面（spec §5.3 的前七条端点）。
//
// 这一层**只做契约搬运**：解码 → 调 service → 投影。所有校验、归属、判定都在
// service/domain——handler 里出现的任何业务判断都是第二份真值。
//
// 供应商面（/api/user/supplier/probe-rules/*）是同一实现的薄适配（见
// supplier_surface.go），scope 由 SupplierScopeInject 中间件注入 ctx。

import (
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/service"
)

// GetProbeRules 规则列表（作用域内全部，含已停用）。
func (h *AdminAPI) GetProbeRules(w http.ResponseWriter, r *http.Request) {
	rules, err := h.svc.ListProbeRules(r.Context())
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	items := make([]ProbeRule, 0, len(rules))
	for i := range rules {
		items = append(items, probeRuleView(rules[i]))
	}
	httpface.WriteJSON(w, http.StatusOK, ProbeRuleListResponse{Items: items})
}

// PostProbeRules 建规则（owner 由作用域决定，请求体不携带）。
func (h *AdminAPI) PostProbeRules(w http.ResponseWriter, r *http.Request) {
	var in ProbeRuleInput
	if err := httpface.DecodeLimit(r, &in, domain.ProbeMaxRequestBytes); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	rule, err := h.svc.CreateProbeRule(r.Context(), probeRuleInputFrom(in))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, probeRuleView(*rule))
}

// GetProbeRulesId 单条规则。
func (h *AdminAPI) GetProbeRulesId(w http.ResponseWriter, r *http.Request, id int64) {
	rule, err := h.svc.GetProbeRule(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, probeRuleView(*rule))
}

// PatchProbeRulesId 更新规则（全字段；任何写操作推进 revision ⇒ 旧结论作废）。
func (h *AdminAPI) PatchProbeRulesId(w http.ResponseWriter, r *http.Request, id int64) {
	var in ProbeRuleInput
	if err := httpface.DecodeLimit(r, &in, domain.ProbeMaxRequestBytes); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	rule, err := h.svc.UpdateProbeRule(r.Context(), id, probeRuleInputFrom(in))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, probeRuleView(*rule))
}

// DeleteProbeRulesId 删规则（状态格随外键级联消失）。
func (h *AdminAPI) DeleteProbeRulesId(w http.ResponseWriter, r *http.Request, id int64) {
	if err := h.svc.DeleteProbeRule(r.Context(), id); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GetProbeRuleStates 状态格列表（分页 + 筛选）。
func (h *AdminAPI) GetProbeRuleStates(w http.ResponseWriter, r *http.Request, params GetProbeRuleStatesParams) {
	query := service.ProbeRuleStateQuery{DegradedOnly: params.Degraded != nil && *params.Degraded}
	if params.RuleId != nil {
		query.RuleID = *params.RuleId
	}
	if params.AccountId != nil {
		query.AccountID = *params.AccountId
	}
	if params.Outcome != nil {
		// 契约里 outcome 是 enum [pass, fail]，而生成的 params 类型只是 string 的
		// 别名——生成层**不校验值域**。原实现把任意值原样传下去，于是
		// `outcome=bogus` 返回 200 + 空列表：调用方无法区分「这个结论没有格子」
		// 与「你拼错了一个枚举值」，而后者应该是一个立刻可见的 400。
		//
		// 判据只认契约的两个值（domain 的 outcome 词表），不在这里重列字面量。
		if !domain.ProbeOutcomeValid(string(*params.Outcome)) {
			httpface.WriteErr(w, http.StatusBadRequest,
				"invalid outcome: must be one of pass, fail")
			return
		}
		query.Outcome = string(*params.Outcome)
	}
	if params.Limit != nil {
		query.Limit = *params.Limit
	}
	if params.Offset != nil {
		query.Offset = *params.Offset
	}
	states, total, err := h.svc.ListProbeRuleStates(r.Context(), query)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	items := make([]ProbeRuleState, 0, len(states))
	for _, st := range states {
		items = append(items, probeRuleStateView(st))
	}
	httpface.WriteJSON(w, http.StatusOK, ProbeRuleStateListResponse{Items: items, Total: total})
}

// PostProbeRulesIdRun 规则测试：原样回执 + 判定旁注，**不落库、不推进状态机**。
func (h *AdminAPI) PostProbeRulesIdRun(w http.ResponseWriter, r *http.Request, id int64) {
	var in ProbeRuleRunRequest
	// 请求体可选（缺省 = 用规则自身字段）。空 body 不算错误。
	if r.ContentLength > 0 {
		if err := httpface.DecodeLimit(r, &in, domain.ProbeMaxRequestBytes); err != nil {
			httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
	}
	runIn := service.ProbeRuleRunInput{ExpectRegex: in.ExpectRegex}
	if in.Model != nil {
		runIn.Model = *in.Model
	}
	if in.Prompt != nil {
		runIn.Prompt = *in.Prompt
	}
	if in.AccountId != nil {
		runIn.AccountID = *in.AccountId
	}
	res, err := h.svc.RunProbeRuleOnce(r.Context(), id, runIn)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := ProbeRuleRunResult{Skipped: res.Skipped}
	if res.Test != nil {
		test := accountTestResult(res.Test, res.TestRaw, res.Echo)
		out.Test = &test
	}
	if res.Verdict != nil {
		out.Verdict = probeRuleVerdictView(*res.Verdict)
	}
	httpface.WriteJSON(w, http.StatusOK, out)
}

// ---- 契约投影（domain ↔ openapi 生成类型）----

// probeRuleView 把 domain.ProbeRule 投影成契约对象。
func probeRuleView(rule domain.ProbeRule) ProbeRule {
	return ProbeRule{
		Id:          rule.ID,
		OwnerUid:    rule.OwnerUID,
		Name:        rule.Name,
		GroupId:     rule.GroupID,
		Model:       rule.Model,
		Prompt:      rule.Prompt,
		ExpectRegex: rule.ExpectRegex,
		IntervalS:   rule.IntervalS,
		Enabled:     rule.Enabled,
		Revision:    rule.Revision,
		CreatedAt:   rule.CreatedAt,
		UpdatedAt:   rule.UpdatedAt,
		// ScopeEffective 原样透传**后端算好的**有效作用域：界面只渲染，不判断
		// （C1）。这里刻意不做任何 fallback（例如 `if GroupId == nil`）——那会在
		// handler 里再造一份「作用域是什么」的判断，而 handler 拿不到分组行。
		ScopeEffective: probeRuleScopeView(rule.ScopeEffective),
	}
}

// probeRuleScopeView 把 domain 的作用域词翻成契约枚举。
//
// 空串（service 未标注）落到 **all**：那不是「碰巧安全」，而是唯一说得通的方向
// ——「全部账号」是退化态（分组被软删后巡检就是这么做的），报 all 只会让界面
// 提示「作用域可能比你预期的宽」；报 group 则会让界面继续写「分组 #N」，那正是
// C1 的缺陷本身。因此未知值一律保守地报 all。
func probeRuleScopeView(scope string) ProbeRuleScopeEffective {
	if scope == domain.ProbeScopeGroup {
		return ProbeRuleScopeEffectiveGroup
	}
	return ProbeRuleScopeEffectiveAll
}

// probeRuleInputFrom 把契约入参投影成 service 入参。
//
// 三个可选字段的缺省值在这里定（而不是 service）：enabled 缺省 true、interval
// 缺省交给 service（0 ⇒ service 取默认值）、expect_regex 缺省空串。
func probeRuleInputFrom(in ProbeRuleInput) service.ProbeRuleInput {
	out := service.ProbeRuleInput{
		Name:    in.Name,
		GroupID: in.GroupId,
		Model:   in.Model,
		Prompt:  in.Prompt,
		Enabled: true,
	}
	if in.ExpectRegex != nil {
		out.ExpectRegex = *in.ExpectRegex
	}
	if in.IntervalS != nil {
		out.IntervalS = *in.IntervalS
	}
	if in.Enabled != nil {
		out.Enabled = *in.Enabled
	}
	return out
}

// probeRuleStateView 把状态格投影成契约对象（degraded 是派生字段，前端不重复算阈值）。
func probeRuleStateView(state domain.ProbeRuleState) ProbeRuleState {
	reason := state.Reason
	ruleRevision := state.RuleRevision
	identityRevision := state.IdentityRevision
	return ProbeRuleState{
		RuleId:    state.RuleID,
		AccountId: state.AccountID,
		// 名字是展示冗余：状态格的行标要能直接读出「哪个账号」，
		// 只给 id 等于把查找成本转给运维。
		RuleName:                  state.RuleName,
		AccountName:               state.AccountName,
		Outcome:                   ProbeRuleStateOutcome(state.Outcome),
		Reason:                    &reason,
		ConsecutiveFailures:       state.ConsecutiveFailures,
		ConsecutiveAnswerFailures: state.ConsecutiveAnswerFailures,
		Degraded:                  state.IsDegraded(),
		RuleRevision:              &ruleRevision,
		IdentityRevision:          &identityRevision,
		ObservedAt:                state.ObservedAt,
		NextDueAt:                 state.NextDueAt,
	}
}

// probeRuleVerdictView 把判定旁注投影成契约对象。
func probeRuleVerdictView(v domain.ProbeVerdict) *ProbeRuleVerdict {
	reason := v.Reason
	return &ProbeRuleVerdict{
		Outcome:                   ProbeRuleVerdictOutcome(v.Outcome),
		Reason:                    &reason,
		ConsecutiveFailures:       v.ConsecutiveFailures,
		ConsecutiveAnswerFailures: v.ConsecutiveAnswerFailures,
		Degraded: v.Outcome == domain.ProbeOutcomeFail &&
			v.ConsecutiveAnswerFailures >= domain.ProbeDegradedThreshold(),
	}
}
