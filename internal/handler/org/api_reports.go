// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package org

// api_reports.go 组织**只读报表**的 owner 面（spec 2026-12-12-org-shared-balance
// §7.3 / §9.2 / §12-P5，P5）：
//
//	GET /api/user/org/usage?days=            本组织用量（聚合桶读面 + 按模型 + 按分组）
//	GET /api/user/org/usage/by-group?days=&group_id=  本组织×分组用量（有界读面，≤100 组；`?group_id=` 出该组按天序列）
//	GET /api/user/org/reconciliation         本组织对账（R4 恒等式）
//
// 整组由 `Router` 的 `RequireIdentity → RequireOrgOwner` 守卫：越域（非 owner /
// 非成员 / 未登录）在到达本文件之前就是 404/401（`auth.OrgScope` 零值拒绝，
// 没有逐路由白名单）。组织 id 来自 OrgScope，**不**从请求里读——owner 只能看自己的组织。
//
// 本层只做搬运：金额一律「单位」（int64，1 USD = 1e9 单位）；`days` 的运行时上限判定在 service
// （超 `usage.stats_retention_days` ⇒ 400 + `max_days`，K17）。用量读聚合桶
// （K15：不触达 usage_logs）。报表纯只读，不写任何 org 表。
//
// `usage/by-group` 与 admin `GET /organizations/{id}/usage/by-group` **共享同一个
// service 内核**（`orgUsageByGroupReport`）：owner 版本只是把组织 id 换成 OrgScope
// 的值，不复制第二套读面逻辑（形状/上限/截断语义必须两端一致）。

import (
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
)

// GetUserOrgReconciliation 本组织对账报表（owner；delta != 0 ⇒ ok=false）。
func (h *API) GetUserOrgReconciliation(w http.ResponseWriter, r *http.Request) {
	orgID, _, ok := scope(w, r)
	if !ok {
		return
	}
	rec, err := h.svc.GetMyOrgReconciliation(r.Context(), orgID)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIOrgReconciliation(rec))
}

// GetUserOrgUsage 本组织用量报表（owner；days 缺省 30、超运行时上限 ⇒ 400 + max_days）。
// 生成的 `*int` 原样下沉：nil = 未提供（service 取缺省窗口），显式 <=0 ⇒ 400。
func (h *API) GetUserOrgUsage(w http.ResponseWriter, r *http.Request, params GetUserOrgUsageParams) {
	orgID, _, ok := scope(w, r)
	if !ok {
		return
	}
	rep, err := h.svc.GetMyOrgUsageReport(r.Context(), orgID, params.Days)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIOrgUsageReport(rep))
}

// GetUserOrgUsageByGroup 本组织×分组用量（owner；**有界读面 F2**）：默认按组聚合
// ≤100 行（daily 空），`?group_id=` 才出该组按天序列。与 admin 版**同一 service 内核**
// （强制本组织来自 OrgScope）；`days`/`group_id` 两个指针参数原样下沉
// （nil = 未提供；显式 days <=0 ⇒ 400；显式 group_id <1 ⇒ 400，均由 service 判）。
func (h *API) GetUserOrgUsageByGroup(w http.ResponseWriter, r *http.Request, params GetUserOrgUsageByGroupParams) {
	orgID, _, ok := scope(w, r)
	if !ok {
		return
	}
	rep, err := h.svc.GetMyOrgUsageByGroupReport(r.Context(), orgID, params.Days, params.GroupId)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIOrgUsageGroupReport(rep))
}

// --- domain → 契约映射（纯搬运；本包与 handler 根包各有自己的生成类型，按既有先例
// 各自持一份 toAPI* 映射，不引入跨包共享 DTO） ---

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
		groups = append(groups, OrganizationUsageGroup{
			GroupId:      g.GroupID,
			Requests:     g.Requests,
			Errors:       g.Errors,
			InputTokens:  g.InputTokens,
			OutputTokens: g.OutputTokens,
			TotalTokens:  g.TotalTokens,
			Cost:         g.Cost,
		})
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

// toAPIOrgUsageGroupReport 组织×分组用量 → 契约（有界读面：默认模式 groups ≤100 行、
// daily 恒空；group_id 模式 daily = 该组逐日序列、groups 只有该组一行；数组恒非 nil）。
// 形状与 admin 包的映射逐字段同构（两个生成包各持一份，见本文件末尾的分工说明）。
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
		groups = append(groups, OrganizationUsageGroup{
			GroupId:      g.GroupID,
			Requests:     g.Requests,
			Errors:       g.Errors,
			InputTokens:  g.InputTokens,
			OutputTokens: g.OutputTokens,
			TotalTokens:  g.TotalTokens,
			Cost:         g.Cost,
		})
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
