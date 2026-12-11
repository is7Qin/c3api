// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package user

import (
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
)

// GetUserGroups 可选组列表（public 全部 + 已授予 private + 该用户 active 组织
// 授予的 private；只读——组管理是平台面职责，key 创建时在此选组，
// ServerInterface）。逐组附该用户在该组的**有效倍率**
// （UserGroup.EffectiveMultiplier = 专属覆盖 ?? 组织授予 ?? 组默认）。
func (h *UserAPI) GetUserGroups(w http.ResponseWriter, r *http.Request) {
	uid := currentUserID(r)
	rows, err := h.svc.ListGroupsForUser(r.Context(), uid)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	overrides, err := h.svc.GroupMultiplierOverrides(r.Context(), uid)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	orgOverrides, err := h.svc.OrgMultiplierOverrides(r.Context(), uid)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := make([]UserGroup, 0, len(rows))
	for _, g := range rows {
		out = append(out, toAPIUserGroup(g, effectiveMultiplier(g, overrides, orgOverrides)))
	}
	httpface.WriteJSON(w, http.StatusOK, out)
}

// effectiveMultiplier 该用户在该组的有效倍率（正常值 *float64，万分数 → 倍率）：
// 专属覆盖（group_assignments.price_multiplier）优先，否则「组织授予 → 组默认」两层
// 由 domain.EffectiveMultiplier 定序（与 billing 热路径**同一个**函数，早退形态也
// 与之一致：用户覆盖命中即返回，不进候选结构）。
func effectiveMultiplier(g *domain.Group, overrides, orgOverrides map[int64]int) *float64 {
	if o, ok := overrides[g.ID]; ok {
		return httpface.MultBPToNormal(&o)
	}
	c := domain.MultiplierCandidates{GroupMult: g.PriceMultiplier, GroupSet: true}
	if o, ok := orgOverrides[g.ID]; ok {
		c.OrgMult, c.OrgSet = o, true
	}
	mult := domain.EffectiveMultiplier(c)
	return httpface.MultBPToNormal(&mult)
}
