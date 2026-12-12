// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"errors"
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/inputmodel"
)

// PostGroups 创建分组（平台容量池；key 为独立表，用户面 /api/user/keys 创建，
// ServerInterface）。price_multiplier（正常值 0~10，API 边界换算万分数）：
// 缺省/null = 不设置（×1）；显式 0 = 免费组（恒写入：API 可表达
// 显式 0，repo 不再把 0 当未指定）。
func (h *AdminAPI) PostGroups(w http.ResponseWriter, r *http.Request) {
	var in GroupCreate
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	visibility := domain.GroupVisibilityPublic
	if in.Visibility != nil {
		visibility = domain.GroupVisibility(*in.Visibility)
	}
	mult, err := apiMultiplierToMillis(in.PriceMultiplier) // nil = 未指定；0~10 → 万分数
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// protocol_convert 方向集合（缺省 = 空数组 = off = 不转换；非法值/冲突
	// 校验在 service 层 400）
	var pcs []domain.ProtocolConvert
	if in.ProtocolConvert != nil {
		pcs = make([]domain.ProtocolConvert, 0, len(*in.ProtocolConvert))
		for _, pc := range *in.ProtocolConvert {
			pcs = append(pcs, domain.ProtocolConvert(pc))
		}
	}
	// description 可选（自由文本）：nil/null 与显式 "" 均得 ""（空串 = 无描述）。
	desc := ""
	if in.Description != nil {
		desc = *in.Description
	}
	g, err := h.svc.CreateGroup(r.Context(), in.Name, desc, visibility, mult, pcs, apiServiceTierForce(in.ServiceTierForce))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIGroup(g))
}

// GetGroups 分组列表（分页/筛选/排序，ServerInterface）。
func (h *AdminAPI) GetGroups(w http.ResponseWriter, r *http.Request, params GetGroupsParams) {
	h.getGroups(w, r, params, false)
}

// getGroups 是分组列表的唯一实现。redactServiceTierForce：供应商面只读候选列表
// 复用本实现，但 service_tier_force 只属管理面（创建/更新/读取），不向非管理面
// 输出（置 nil → omitempty 省略键）。
func (h *AdminAPI) getGroups(w http.ResponseWriter, r *http.Request, params GetGroupsParams, redactServiceTierForce bool) {
	q := inputmodel.ListQuery{
		Limit:  httpface.ClampLimit(int(httpface.Deref(params.Limit))),
		Offset: int(httpface.Deref(params.Offset)),
		Name:   httpface.Deref(params.Name),
		Sort:   httpface.Deref(params.Sort),
		Order:  string(httpface.Deref(params.Order)),
	}
	rows, total, err := h.svc.ListGroups(r.Context(), q)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := make([]Group, 0, len(rows))
	for _, g := range rows {
		row := toAPIGroup(g)
		if redactServiceTierForce {
			row.ServiceTierForce = nil
		}
		out = append(out, row)
	}
	httpface.WriteJSON(w, http.StatusOK, GroupListResponse{Total: total, Rows: out})
}

// GetGroupsId 分组详情（ServerInterface）。
func (h *AdminAPI) GetGroupsId(w http.ResponseWriter, r *http.Request, id int64) {
	g, err := h.svc.GetGroup(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIGroup(g))
}

// PutGroupsId 全量更新分组（ServerInterface）。price_multiplier（正常值
// 0~10）提供（含 0 = 免费）即写入；缺省 = 保持原值。
func (h *AdminAPI) PutGroupsId(w http.ResponseWriter, r *http.Request, id int64) {
	var in GroupCreate
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	g, err := h.svc.GetGroup(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	g.Name = in.Name
	// description 缺省（null/省略）= 保持原值（读改写路径携带原值自然保留）；
	// 显式 ""（含非空）= 覆盖/清空，与 visibility/multiplier/protocol 同款语义。
	if in.Description != nil {
		g.Description = *in.Description
	}
	if in.Visibility != nil {
		g.Visibility = domain.GroupVisibility(*in.Visibility)
	}
	if in.PriceMultiplier != nil {
		if *in.PriceMultiplier < 0 || *in.PriceMultiplier > 10 {
			httpface.WriteErr(w, http.StatusBadRequest, "price_multiplier must be in [0, 10]")
			return
		}
		// 换算与「能否用 1bp 表示」的判据只有一处（handler/convert.go 的
		// apiMultiplierToMillis → httpface.NormalToMultBPChecked）。这里曾自写
		// `int(math.Round(v*10000))`：`0.00004` 于是静默变成 0 = 整组免费，而
		// PUT /api/admin/groups/{id} 正是用户实际踩到的入口（spec §S3.3 第 7 个写面）。
		bp, err := apiMultiplierToMillis(in.PriceMultiplier)
		if err != nil {
			httpface.WriteErr(w, http.StatusBadRequest, err.Error())
			return
		}
		g.PriceMultiplier = *bp
	}
	// protocol_convert 缺省（null/省略）= 保持原值（读改写路径携带原值自然
	// 保留）；显式数组（含空数组 = 清空既有方向）→ 覆盖。
	if in.ProtocolConvert != nil {
		g.ProtocolConverts = nil
		for _, pc := range *in.ProtocolConvert {
			g.ProtocolConverts = append(g.ProtocolConverts, domain.ProtocolConvert(pc))
		}
	}
	// service_tier_force 缺省（null/省略）= 保持原值（读改写路径携带原值自然
	// 保留）；显式对象（含空对象 {} = 清空）→ 全量替换。元素保真透传，校验在
	// service 层。
	if in.ServiceTierForce != nil {
		g.ServiceTierForce = apiServiceTierForce(in.ServiceTierForce)
	}
	updated, err := h.svc.UpdateGroup(r.Context(), g)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIGroup(updated))
}

// PutGroupsIdAssignments 设置组的授予用户（platform_admin 专属；替换语义：
// 未列出即撤销，空数组 = 清空；ServerInterface）。multipliers 可选：user_id →
// 该用户在该组的专属价格倍率（正常值 0~10；null = 清除为未设置 → 回退组
// 倍率； 修正：用户专属倍率按组挂载）。
func (h *AdminAPI) PutGroupsIdAssignments(w http.ResponseWriter, r *http.Request, id int64) {
	var in GroupAssignmentsBody
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	var mults map[int64]*int
	if in.Multipliers != nil {
		m, err := apiMultiplierMap(*in.Multipliers) // map[string]*float64 → map[int64]*int（万分数）
		if err != nil {
			httpface.WriteErr(w, http.StatusBadRequest, err.Error())
			return
		}
		mults = m
	}
	applied, postMults, err := h.svc.SetGroupAssignments(r.Context(), id, in.UserIds, mults)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, GroupAssignmentsResponse{
		UserIds:     applied,
		Multipliers: toAPIMultipliers(postMults),
	})
}

// GetGroupsIdAssignments 读取组的授予用户与专属倍率（platform_admin；与 PUT
// 对称，供前端预填充与安全全量写回；ServerInterface）。mults 只含有专属倍率
// 的用户（null/缺省 = 未设置 → 用组倍率）。
func (h *AdminAPI) GetGroupsIdAssignments(w http.ResponseWriter, r *http.Request, id int64) {
	ids, mults, err := h.svc.GetGroupAssignments(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, GroupAssignmentsResponse{
		UserIds:     ids,
		Multipliers: toAPIMultipliers(mults),
	})
}

// DeleteGroupsId 删除分组（ServerInterface）。
func (h *AdminAPI) DeleteGroupsId(w http.ResponseWriter, r *http.Request, id int64) {
	if err := h.svc.DeleteGroup(r.Context(), id); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, DeletedResponse{Deleted: true})
}

// PostGroupsBatchDelete 批量删除分组（事务，全成或全败；key 清理由
// service 完成，ServerInterface）。
func (h *AdminAPI) PostGroupsBatchDelete(w http.ResponseWriter, r *http.Request) {
	var in BatchDeleteBody
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	ids, err := normalizeIDs(in.Ids)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.svc.DeleteGroupsBatch(r.Context(), ids); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, BatchDeleteResponse{Deleted: len(ids)})
}

// PostGroupsBatchUpdate 批量更新分组（fields 任意子集，ServerInterface）。
func (h *AdminAPI) PostGroupsBatchUpdate(w http.ResponseWriter, r *http.Request) {
	var in BatchUpdateGroupsBody
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	ids, err := normalizeIDs(in.Ids)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := groupPatchFromBody(&in.Fields)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.svc.UpdateGroupsBatch(r.Context(), ids, p); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, BatchUpdateResponse{Updated: len(ids)})
}

// groupPatchFromBody 生成类型 fields → repo patch（nil 字段 = 不更新）。
func groupPatchFromBody(f *GroupPatch) (inputmodel.GroupPatch, error) {
	if f.Name == nil && f.Visibility == nil {
		return inputmodel.GroupPatch{}, errors.New("fields must contain at least one field")
	}
	p := inputmodel.GroupPatch{Name: f.Name}
	if f.Visibility != nil {
		v := domain.GroupVisibility(*f.Visibility)
		p.Visibility = &v
	}
	return p, nil
}
