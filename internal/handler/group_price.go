// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// group_price.go：分组级价格覆盖的管理面 4 端点（spec group-price-override §9.1 /
// §7.5）。只做 HTTP 边界：严格解码、单位换算复用 convert.go（USD 正常值 ↔ 单位/
// 万分数）、响应 PascalCase 投影；判定顺序、校验矩阵、上限、404/400 语义全部在
// service（唯一权威）。
//
// 三态 rules（spec §9.1 r4 定稿）：契约把 `rules` 声明为 nullable，生成类型是
// `*[]PriceVariantUpsert`——字段缺失与显式 null 都是 nil 指针（→ 400），`[]` 是
// 非 nil 指针指向空切片（→ 删除覆盖），非空 = 整体替换。

import (
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
)

// GetGroupPriceOverrides 该组全部覆盖（稀疏，无分页）：组不存在/已软删 → 404。
func (h *AdminAPI) GetGroupPriceOverrides(w http.ResponseWriter, r *http.Request, id int64) {
	rows, err := h.svc.ListGroupPriceOverrides(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := make([]GroupPriceOverride, 0, len(rows))
	for _, ov := range rows {
		out = append(out, toAPIGroupPriceOverride(ov))
	}
	httpface.WriteJSON(w, http.StatusOK, GroupPriceOverrideListResponse{Rows: out})
}

// GetGroupPriceOverride 单模型覆盖：无覆盖 → 200 {Model, Mode:null, Rules:[]}（不是
// 404）；Mode 投影权威（基底存在 ⇒ null）在 service 读面。
func (h *AdminAPI) GetGroupPriceOverride(w http.ResponseWriter, r *http.Request, id int64, params GetGroupPriceOverrideParams) {
	ov, err := h.svc.GetGroupPriceOverride(r.Context(), id, params.Model)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIGroupPriceOverride(ov))
}

// PutGroupPriceOverride 整体替换单模型覆盖；`rules: []` = 删除覆盖（200 空结构）。
func (h *AdminAPI) PutGroupPriceOverride(w http.ResponseWriter, r *http.Request, id int64, params PutGroupPriceOverrideParams) {
	var in GroupPriceOverrideUpsert
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	// 三态由生成类型的 `*[]PriceVariantUpsert` 承载：缺失/null = nil → 400。
	// 字段名（rules）属于字段语义，不是「规则内容」校验——由 handler 判定是契约
	// 三态的一部分（spec §9.1），规则效果/seq/mode 矩阵仍在 service。
	if in.Rules == nil {
		httpface.WriteErr(w, http.StatusBadRequest, "rules is required: null/missing is invalid; use [] to delete the override")
		return
	}
	var mode *domain.PriceMode
	if in.Mode != nil {
		m := domain.PriceMode(*in.Mode)
		mode = &m
	}
	rules := make([]*domain.PriceVariant, 0, len(*in.Rules))
	for _, v := range *in.Rules {
		pv := &domain.PriceVariant{Model: params.Model, Seq: httpface.Deref(v.Seq)}
		pv.ServiceTier = v.ServiceTier
		pv.CtxMin = v.CtxMin
		pv.CtxMax = v.CtxMax
		pv.TimeStart = v.TimeStart
		pv.TimeEnd = v.TimeEnd
		pv.DowMask = v.DowMask
		if v.Multiplier != nil {
			m, err := normalToMult(*v.Multiplier)
			if err != nil {
				httpface.WriteErr(w, http.StatusBadRequest, "rules: "+err.Error())
				return
			}
			pv.MultBP = &m
		}
		pv.SetInputPerM = usdToMillisPtr(v.SetInputPerM)
		pv.SetOutputPerM = usdToMillisPtr(v.SetOutputPerM)
		pv.SetCacheReadPerM = usdToMillisPtr(v.SetCacheReadPerM)
		pv.SetCacheCreationPerM = usdToMillisPtr(v.SetCacheCreationPerM)
		pv.SetPricePerCall = usdPerCallToMilliPtr(v.SetPricePerCall)
		pv.SetImgInTokPerM = usdToMillisPtr(v.SetImgInTokPerM)
		pv.SetImgOutTokPerM = usdToMillisPtr(v.SetImgOutTokPerM)
		pv.SetPricePerImage = usdPerImageToMilliPtr(v.SetPricePerImage)
		rules = append(rules, pv)
	}
	ov, err := h.svc.ReplaceGroupPriceOverride(r.Context(), id, params.Model, mode, rules)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIGroupPriceOverride(ov))
}

// DeleteGroupPriceOverride 清除覆盖（幂等：不存在也 200；组不存在/软删 → 404）。
func (h *AdminAPI) DeleteGroupPriceOverride(w http.ResponseWriter, r *http.Request, id int64, params DeleteGroupPriceOverrideParams) {
	if err := h.svc.DeleteGroupPriceOverride(r.Context(), id, params.Model); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, DeletedResponse{Deleted: true})
}

// toAPIGroupPriceOverride 领域覆盖 → 契约（响应 PascalCase；Mode 为 nullable
// enum 生成类型；Rules 恒非 nil 数组——空覆盖响应是 `"Rules": []` 而不是 null）。
func toAPIGroupPriceOverride(ov *domain.GroupPriceOverride) GroupPriceOverride {
	out := GroupPriceOverride{}
	if ov == nil {
		return out
	}
	out.Model = ov.Model
	if ov.Mode != nil {
		m := GroupPriceOverrideMode(*ov.Mode)
		out.Mode = &m
	}
	out.Rules = make([]PriceVariant, 0, len(ov.Rules))
	for _, v := range ov.Rules {
		if v == nil {
			continue
		}
		out.Rules = append(out.Rules, toAPIPriceVariant(v))
	}
	return out
}
