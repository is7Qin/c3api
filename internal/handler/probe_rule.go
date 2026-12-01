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
	if res.Observation != nil {
		out.Verdict = probeRuleVerdictView(*res.Observation, res.DegradedThreshold)
	}
	httpface.WriteJSON(w, http.StatusOK, out)
}

// ---- 契约投影（domain ↔ openapi 生成类型）----

// probeRuleView 把服务面的读面投影成契约对象。
//
// 这里是**纯搬运**：unmatched/target_summary 的判据在 service/repository（选择器
// 谓词唯一实现），handler 只把 id 列表搬进契约形状；任何「哪些引用算未命中」的判断
// 写在这层都是第二份真值。
//
// **契约必填字段一个都不能漏**（P6 评审 C2）：`degraded_threshold` 在 openapi 里是
// required 且不 omitempty，漏搬时出参是恒 0 的假值——而 0 在契约里是「非 answer 规则」
// 的合法取值，静默错值比缺键更难发现（前端会把 answer 规则的编辑框初始成非法值）。
func probeRuleView(view service.ProbeRuleView) ProbeRule {
	rule := view.Rule
	return ProbeRule{
		Id:                rule.ID,
		OwnerUid:          rule.OwnerUID,
		Name:              rule.Name,
		Targets:           probeTargetsView(rule.Targets),
		Format:            ProbeRuleFormat(rule.Format),
		Kind:              ProbeRuleKind(rule.Kind),
		LatencyBudgetMs:   rule.LatencyBudgetMS,
		DegradedThreshold: rule.DegradedThreshold,
		Model:             rule.Model,
		Prompt:            rule.Prompt,
		ExpectRegex:       rule.ExpectRegex,
		IntervalS:         rule.IntervalS,
		Enabled:           rule.Enabled,
		Revision:          rule.Revision,
		CreatedAt:         rule.CreatedAt,
		UpdatedAt:         rule.UpdatedAt,
		TargetSummary:     probeTargetSummaryView(view.Summary),
		TargetsCorrupt:    view.TargetsCorrupt,
	}
}

// probeTargetsView 把值类型选择器投影成契约对象。
//
// 空维度映射成 **nil 指针**（生成的 `*[]int64` + omitempty ⇒ 省略键）：契约与库内
// 规范形都要求「空维度省略键」，写 null 或 [] 都会让读面的形状与写面分叉（而
// `{"groups":null}` 在库里会被 shape CHECK 判 false）。
//
// 每个 slice 都**拷贝**：契约对象不该与服务面共享底层数组（同一份 rule 会被多次
// 投影，任何一处的 append 都会污染另一处）。
func probeTargetsView(targets domain.ProbeTargets) ProbeTargets {
	out := ProbeTargets{}
	if len(targets.Groups) > 0 {
		ids := append([]int64(nil), targets.Groups...)
		out.Groups = &ids
	}
	if len(targets.Templates) > 0 {
		ids := append([]int64(nil), targets.Templates...)
		out.Templates = &ids
	}
	if len(targets.Accounts) > 0 {
		ids := append([]int64(nil), targets.Accounts...)
		out.Accounts = &ids
	}
	return out
}

// probeTargetsFrom 把契约入参投影成值类型选择器。
//
// `targets` / `groups` / `templates` / `accounts` 缺席或为 null ⇒ nil（= 该维度不设限）。
// 这正是 A6 的「`groups:null` ⇒ 归一为省略键」在 handler 侧的入口：规范化与落库
// 字节由 domain.CanonicalTargets / MarshalTargets 决定，这一层不拼 JSON。
func probeTargetsFrom(in ProbeTargets) domain.ProbeTargets {
	out := domain.ProbeTargets{}
	if in.Groups != nil {
		out.Groups = append([]int64(nil), (*in.Groups)...)
	}
	if in.Templates != nil {
		out.Templates = append([]int64(nil), (*in.Templates)...)
	}
	if in.Accounts != nil {
		out.Accounts = append([]int64(nil), (*in.Accounts)...)
	}
	return out
}

// probeTargetSummaryView 把摘要投影成契约对象（三个维度恒非 nil——契约 required，
// JSON 的 null 与 [] 在前端是两种形状）。
func probeTargetSummaryView(summary service.ProbeTargetSummary) ProbeTargetSummary {
	out := ProbeTargetSummary{
		Groups:           nonNilProbeIDs(summary.Groups),
		Templates:        nonNilProbeIDs(summary.Templates),
		Accounts:         nonNilProbeIDs(summary.Accounts),
		ResolvedAccounts: summary.ResolvedAccounts,
	}
	out.Unmatched.Groups = nonNilProbeIDs(summary.Unmatched.Groups)
	out.Unmatched.Templates = nonNilProbeIDs(summary.Unmatched.Templates)
	out.Unmatched.Accounts = nonNilProbeIDs(summary.Unmatched.Accounts)
	return out
}

// nonNilProbeIDs 把 nil slice 归一成空数组（契约对象里 required 的数组不得是 null）。
func nonNilProbeIDs(ids []int64) []int64 {
	if ids == nil {
		return []int64{}
	}
	return ids
}

// probeRuleInputFrom 把契约入参投影成 service 入参。
//
// 三个可选字段的缺省值在这里定（而不是 service）：enabled 缺省 true、interval
// 缺省交给 service（0 ⇒ service 取默认值）、expect_regex 缺省空串。format/kind 的
// 零值归一也在 service（零值语义 = DB 默认值，两处必须同源）。
func probeRuleInputFrom(in ProbeRuleInput) service.ProbeRuleInput {
	out := service.ProbeRuleInput{
		Name:    in.Name,
		Model:   in.Model,
		Prompt:  in.Prompt,
		Enabled: true,
	}
	// targets 整体缺席/null = 空选择器（该 owner 名下全部账号）；三个维度的
	// 缺席/null 同样 = 不设限（见 probeTargetsFrom）。
	if in.Targets != nil {
		out.Targets = probeTargetsFrom(*in.Targets)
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
	if in.Format != nil {
		out.Format = domain.RequestFormat(*in.Format)
	}
	if in.Kind != nil {
		out.Kind = string(*in.Kind)
	}
	if in.LatencyBudgetMs != nil {
		out.LatencyBudgetMS = *in.LatencyBudgetMs
	}
	// 阈值是**规则级输入**，必须显式搬运：漏了这一行，请求里的 5 会被服务层当成
	// 「未提供」缺省成 3，而写面照旧 200（静默数据丢失，P6 评审 C1）。指针语义保留
	// 三态——缺席/null ⇒ 交给 service 的 kind 相关缺省。
	if in.DegradedThreshold != nil {
		out.DegradedThreshold = *in.DegradedThreshold
	}
	return out
}

// probeRuleStateView 把状态格投影成契约对象（degraded 是派生字段，前端不重复算阈值）。
//
// 七个事实列随行返回（§4.3 允许读面增选）：观测面板要能显示「这次到底看到了什么」，
// 而不只是二值结论。probed_at 可空（0008 之前的遗留行恒 null）。
func probeRuleStateView(state domain.ProbeRuleState) ProbeRuleState {
	ruleRevision := state.RuleRevision
	identityRevision := state.IdentityRevision
	return ProbeRuleState{
		RuleId:    state.RuleID,
		AccountId: state.AccountID,
		// 名字是展示冗余：状态格的行标要能直接读出「哪个账号」，
		// 只给 id 等于把查找成本转给运维。
		RuleName:                  state.RuleName,
		AccountName:               state.AccountName,
		ConsecutiveFailures:       state.ConsecutiveFailures,
		ConsecutiveAnswerFailures: state.ConsecutiveAnswerFailures,
		// 阈值取**这一行所属规则**的列（ListProbeRuleStates 随行带回）：
		// handler 不得内联比较，也不得退回任何包级默认值。
		Degraded:           state.IsDegraded(state.DegradedThreshold),
		RuleRevision:       &ruleRevision,
		IdentityRevision:   &identityRevision,
		ObservedAt:         state.ObservedAt,
		NextDueAt:          state.NextDueAt,
		AvailabilityStatus: probeConditionStatusView(state.AvailabilityStatus),
		AssertionStatus:    probeConditionStatusView(state.AssertionStatus),
		LatencyMs:          state.LatencyMS,
		StatusCode:         state.StatusCode,
		ErrorClass:         state.ErrorClass,
		PreviewTruncated:   state.PreviewTruncated,
		ProbedAt:           state.ProbedAt,
	}
}

// probeRuleVerdictView 把观测旁注投影成契约对象：**只搬运事实 + 派生值**。
//
// 旁注与巡检写入的判定是**同一个** domain.Observe 输出（§5.2）：`degraded` 由 domain
// 的派生判据给出（`Observation.IsDegraded` 转发 `ProbeRuleState.IsDegraded`），阈值与
// 比较表达式不在这一层复制。旁注没有落库行，所以阈值只能来自**规则**
// （service 随回执给出的 `res.DegradedThreshold`）。
func probeRuleVerdictView(obs domain.Observation, degradedThreshold int) *ProbeRuleVerdict {
	return &ProbeRuleVerdict{
		AvailabilityStatus:        probeConditionStatusView(obs.AvailabilityStatus),
		AssertionStatus:           probeConditionStatusView(obs.AssertionStatus),
		LatencyMs:                 obs.LatencyMS,
		StatusCode:                obs.StatusCode,
		ErrorClass:                obs.ErrorClass,
		PreviewTruncated:          obs.PreviewTruncated,
		ConsecutiveFailures:       obs.ConsecutiveFailures,
		ConsecutiveAnswerFailures: obs.ConsecutiveAnswerFailures,
		Degraded:                  obs.IsDegraded(degradedThreshold),
	}
}
