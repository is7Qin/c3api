// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// organization_reports.go 组织**只读报表**的管理面（spec 2026-12-12-org-shared-balance
// §7.3 / §9.2 / §12-P5，P5）：对账（R4 恒等式）与用量（聚合桶读面）。
//
// 本层只做「严格 decode（query 参数）→ service → WriteJSON」：
//   - `days` 的运行时上限判定在 service（`usage.stats_retention_days` 同源，超出 ⇒ 400
//     且错误体回带 `max_days`，K17）；
//   - 金额一律「单位」（int64，1 USD = 1e9 单位）原样搬运，不做换算；
//   - 对账/用量都是**纯只读**（service 层不写任何 org 表）。
//
// 契约数组字段**恒输出数组**（nil → 空数组）：required 数组不得是 null（前端直接
// `.length` / `.map`，null 会炸）。

import (
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
)

// GetOrganizationsIdReconciliation 对账报表（R4 恒等式；delta != 0 ⇒ ok=false）。
func (h *AdminAPI) GetOrganizationsIdReconciliation(w http.ResponseWriter, r *http.Request, id int64) {
	rec, err := h.svc.GetOrgReconciliation(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIOrgReconciliation(rec))
}

// GetOrganizationsIdUsage 组织用量报表（管理面；聚合桶读面，K15）：
// days 缺省 30、上限 = 运行时 stats_retention_days（K17）；model 可选过滤。
// 把生成的 `*int` 原样下沉：nil = 未提供（service 取缺省窗口），显式 <=0 ⇒ 400
// （与 openapi `minimum: 1` 一致——handler 不定义第二份天数语义）。
func (h *AdminAPI) GetOrganizationsIdUsage(w http.ResponseWriter, r *http.Request, id int64, params GetOrganizationsIdUsageParams) {
	model := ""
	if params.Model != nil {
		model = *params.Model
	}
	rep, err := h.svc.GetOrgUsageReport(r.Context(), id, params.Days, model)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIOrgUsageReport(rep))
}

// GetOrganizationsIdUsageByGroup 组织×分组用量（管理面；usage_org_group_hourly）——
// **有界读面（F2）**：默认按组聚合（≤100 行，daily 空）；`?group_id=` 才出该组按天序列。
// 生成的 `*int64` **原样下沉**（nil = 未提供 ⇒ 默认模式；显式 0/负数 ⇒ service 判 400，
// 与 openapi `minimum: 1` 一致——handler 不定义第二份参数语义）。
func (h *AdminAPI) GetOrganizationsIdUsageByGroup(w http.ResponseWriter, r *http.Request, id int64, params GetOrganizationsIdUsageByGroupParams) {
	rep, err := h.svc.GetOrgUsageByGroupReport(r.Context(), id, params.Days, params.GroupId)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIOrgUsageGroupReport(rep))
}

// --- domain → 契约映射（金额/时间戳纯搬运，不做换算） ---

// toAPIOrgReconciliation 对账事实 → 契约（九个字段一一对应；恒等式在 domain 唯一实现）。
func toAPIOrgReconciliation(rec *domain.OrgReconciliation) OrganizationReconciliation {
	return OrganizationReconciliation{
		Credits:          rec.Credits,
		Debits:           rec.Debits,
		WriteOffs:        rec.WriteOffs,
		Balance:          rec.Balance,
		Receivables:      rec.Receivables,
		SettledCostTotal: rec.SettledCostTotal,
		Expected:         rec.Expected,
		Delta:            rec.Delta,
		Ok:               rec.OK,
	}
}

// toAPIOrgUsageReport 用量报表 → 契约（逐日 + 按模型 + 按分组 + 汇总；数组恒非 nil）。
func toAPIOrgUsageReport(rep *domain.OrgUsageReport) OrganizationUsageReport {
	daily := make([]OrganizationUsageDay, 0, len(rep.Daily))
	for _, d := range rep.Daily {
		daily = append(daily, OrganizationUsageDay{
			Day:          d.Day,
			Requests:     d.Requests,
			Errors:       d.Errors,
			InputTokens:  d.InputTokens,
			OutputTokens: d.OutputTokens,
			TotalTokens:  d.TotalTokens,
			Cost:         d.Cost,
		})
	}
	models := make([]OrganizationUsageModel, 0, len(rep.Models))
	for _, m := range rep.Models {
		models = append(models, OrganizationUsageModel{
			Model:        m.Model,
			Requests:     m.Requests,
			Errors:       m.Errors,
			InputTokens:  m.InputTokens,
			OutputTokens: m.OutputTokens,
			TotalTokens:  m.TotalTokens,
			Cost:         m.Cost,
		})
	}
	groups := make([]OrganizationUsageGroup, 0, len(rep.Groups))
	for _, g := range rep.Groups {
		groups = append(groups, toAPIOrgUsageGroup(g))
	}
	return OrganizationUsageReport{
		Days:            int64(rep.Days),
		From:            rep.From,
		To:              rep.To,
		Model:           rep.Model,
		Requests:        rep.Requests,
		Errors:          rep.Errors,
		InputTokens:     rep.InputTokens,
		OutputTokens:    rep.OutputTokens,
		TotalTokens:     rep.TotalTokens,
		Cost:            rep.Cost,
		Daily:           daily,
		Models:          models,
		Groups:          groups,
		GroupsTotal:     rep.GroupsTotal,
		GroupsTruncated: rep.GroupsTruncated,
	}
}

// toAPIOrgUsageGroup 单个「按分组」汇总行 → 契约。
func toAPIOrgUsageGroup(g domain.OrgUsageGroup) OrganizationUsageGroup {
	return OrganizationUsageGroup{
		GroupId:      g.GroupID,
		Requests:     g.Requests,
		Errors:       g.Errors,
		InputTokens:  g.InputTokens,
		OutputTokens: g.OutputTokens,
		TotalTokens:  g.TotalTokens,
		Cost:         g.Cost,
	}
}

// toAPIOrgUsageGroupReport 组织×分组用量报表 → 契约（有界读面：默认模式 groups ≤100
// 行、daily 恒空；group_id 模式 daily = 该组逐日序列、groups 只有该组一行；数组恒非 nil）。
func toAPIOrgUsageGroupReport(rep *domain.OrgUsageGroupReport) OrganizationUsageGroupReport {
	daily := make([]OrganizationUsageGroupDay, 0, len(rep.Daily))
	for _, d := range rep.Daily {
		daily = append(daily, OrganizationUsageGroupDay{
			Day:          d.Day,
			GroupId:      d.GroupID,
			Requests:     d.Requests,
			Errors:       d.Errors,
			InputTokens:  d.InputTokens,
			OutputTokens: d.OutputTokens,
			TotalTokens:  d.TotalTokens,
			Cost:         d.Cost,
		})
	}
	groups := make([]OrganizationUsageGroup, 0, len(rep.Groups))
	for _, g := range rep.Groups {
		groups = append(groups, toAPIOrgUsageGroup(g))
	}
	return OrganizationUsageGroupReport{
		Days:         int64(rep.Days),
		From:         rep.From,
		To:           rep.To,
		GroupId:      rep.GroupID,
		Requests:     rep.Requests,
		Errors:       rep.Errors,
		InputTokens:  rep.InputTokens,
		OutputTokens: rep.OutputTokens,
		TotalTokens:  rep.TotalTokens,
		Cost:         rep.Cost,
		Daily:        daily,
		Groups:       groups,
		TotalGroups:  rep.TotalGroups,
		Truncated:    rep.Truncated,
	}
}
