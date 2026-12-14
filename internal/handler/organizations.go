// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// organizations.go 是组织政策轴的管理面（spec 2026-12-12-org-shared-balance §9.2
// 前两行，P1）：组织的列表/创建/详情/改名禁停 + 成员替换 + 组织级分组授予替换。
//
// 本层只做「严格 decode → service → WriteJSON」：替换式语义、上限（≤100）、owner
// 必填、倍率越界、不存在引用一律在 service 层判定并映射成哨兵（400/404/409）。
// 倍率在 API 边界是**正常值**（1.5 = ×1.5），内部恒万分数——换算只走 httpface
// 共享实现（normalToMult / MultBPToNormalValue），本文件不写第二套。

import (
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
)

// GetOrganizations 组织列表（platform_admin）：搜索 + 状态筛选 + 分页
// （org-admin-completeness S2：响应从裸数组改为 `{items, total}`）。
//
// 本层只做参数搬运与类型转换：`status` 的**值域判定在 service**（非法值 ⇒ 400），
// 分页钳制也在 service（`limit` 裁剪到 [1,200]、`offset` 负数归零）。生成的参数是
// 裸 string 包装（oapi-codegen 不校验 query 参数的 enum），所以这里不能"顺手"把
// 未知值当空处理——那会让管理台的状态筛选器静默失效。
func (h *AdminAPI) GetOrganizations(w http.ResponseWriter, r *http.Request, params GetOrganizationsParams) {
	search := ""
	if params.Search != nil {
		search = *params.Search
	}
	var status *domain.OrgStatus
	if params.Status != nil && *params.Status != "" {
		s := domain.OrgStatus(*params.Status)
		status = &s
	}
	limit, offset := 0, 0 // 0 = 未提供（service 用缺省 50 / 0）
	if params.Limit != nil {
		limit = *params.Limit
	}
	if params.Offset != nil {
		offset = *params.Offset
	}
	rows, total, err := h.svc.ListOrganizations(r.Context(), search, status, limit, offset)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := make([]Organization, 0, len(rows))
	for _, org := range rows {
		out = append(out, toAPIOrganization(org))
	}
	httpface.WriteJSON(w, http.StatusOK, OrganizationList{Items: out, Total: total})
}

// PostOrganizations 建组织（platform_admin；name 不唯一——身份是 id）。
func (h *AdminAPI) PostOrganizations(w http.ResponseWriter, r *http.Request) {
	var in OrganizationCreate
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	org, err := h.svc.CreateOrganization(r.Context(), in.Name, h.actorID(r))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIOrganization(org))
}

// GetOrganizationsId 组织详情（platform_admin）：组织行 + 成员 + 授予一次带回
// ——编辑器是替换式的（PUT 整份列表），读面必须给同一份形状。
func (h *AdminAPI) GetOrganizationsId(w http.ResponseWriter, r *http.Request, id int64) {
	org, members, assigns, err := h.svc.GetOrganization(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrganizationDetail{
		Organization:     toAPIOrganization(org),
		Members:          toAPIOrganizationMembers(members),
		GroupAssignments: toAPIOrganizationGroupAssignments(assigns),
	})
}

// PatchOrganizationsId 改名/禁停（platform_admin）。status=disabled 即 kill switch。
// 两字段都缺省 → 原样回显当前行（零写库，与其它 no-op PATCH 一致）。
func (h *AdminAPI) PatchOrganizationsId(w http.ResponseWriter, r *http.Request, id int64) {
	var in OrganizationPatch
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	var status *domain.OrgStatus
	if in.Status != nil {
		s := domain.OrgStatus(*in.Status)
		status = &s
	}
	org, err := h.svc.PatchOrganization(r.Context(), id, in.Name, status)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIOrganization(org))
}

// PutOrganizationsIdMembers 替换成员（platform_admin）：未列出即移除，owner 必填
// 且在列表内，≤100，重复 id 由 service 去重。
func (h *AdminAPI) PutOrganizationsIdMembers(w http.ResponseWriter, r *http.Request, id int64) {
	var in OrganizationMembersBody
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	members, err := h.svc.ReplaceOrgMembers(r.Context(), id, in.OwnerUserId, in.UserIds)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrganizationMembersResponse{
		Members: toAPIOrganizationMembers(members),
	})
}

// PutOrganizationsIdGroupAssignments 替换组织级分组授予（platform_admin）：
// 未列出即撤销，空数组 = 清空；price_multiplier null = 授予但不改价（回退组默认）。
func (h *AdminAPI) PutOrganizationsIdGroupAssignments(w http.ResponseWriter, r *http.Request, id int64) {
	var in OrganizationGroupAssignmentsBody
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	assigns := make([]*domain.OrgGroupAssignment, 0, len(in.GroupAssignments))
	for _, a := range in.GroupAssignments {
		mult, err := apiMultiplierToMillis(a.PriceMultiplier)
		if err != nil {
			httpface.WriteErr(w, http.StatusBadRequest, err.Error())
			return
		}
		assigns = append(assigns, &domain.OrgGroupAssignment{GroupID: a.GroupId, PriceMultiplier: mult})
	}
	post, err := h.svc.ReplaceOrgGroupAssignments(r.Context(), id, assigns)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrganizationGroupAssignmentsResponse{
		GroupAssignments: toAPIOrganizationGroupAssignments(post),
	})
}

// actorID 当前管理员的 user id（静态 admin token 场景为 0）：只用于组织行的
// created_by 审计，不做鉴权（鉴权在 adminAuth 中间件）。读的是既有 FundsActor
// ctx 值（管理面鉴权路径已注入），本层不另造一套操作者提取。
func (h *AdminAPI) actorID(r *http.Request) int64 {
	if actor, ok := domain.FundsActorFrom(r.Context()); ok {
		return actor.UserID
	}
	return 0
}

// toAPIOrganization domain.Organization → 契约类型（状态/时间戳纯搬运）。
func toAPIOrganization(org *domain.Organization) Organization {
	return Organization{
		ID:        org.ID,
		Name:      org.Name,
		Status:    OrganizationStatus(org.Status),
		CreatedBy: org.CreatedBy,
		CreatedAt: org.CreatedAt,
		UpdatedAt: org.UpdatedAt,
	}
}

// toAPIOrganizationMembers 成员列表 → 契约类型（owner 排前由仓储 ORDER BY 保证）。
func toAPIOrganizationMembers(in []*domain.OrgMember) []OrganizationMember {
	out := make([]OrganizationMember, 0, len(in))
	for _, m := range in {
		createdAt, updatedAt := m.CreatedAt, m.UpdatedAt
		out = append(out, OrganizationMember{
			OrgId:     m.OrgID,
			UserId:    m.UserID,
			Role:      OrganizationMemberRole(m.Role),
			Status:    OrganizationMemberStatus(m.Status),
			CreatedAt: &createdAt,
			UpdatedAt: &updatedAt,
		})
	}
	return out
}

// toAPIOrganizationGroupAssignments 授予列表 → 契约类型（万分数 → 正常值；
// nil = 授予但不改价）。
func toAPIOrganizationGroupAssignments(in []*domain.OrgGroupAssignment) []OrganizationGroupAssignment {
	out := make([]OrganizationGroupAssignment, 0, len(in))
	for _, a := range in {
		item := OrganizationGroupAssignment{GroupId: a.GroupID}
		if a.PriceMultiplier != nil {
			v := multToNormal(*a.PriceMultiplier)
			item.PriceMultiplier = &v
		}
		if !a.CreatedAt.IsZero() {
			createdAt := a.CreatedAt
			item.CreatedAt = &createdAt
		}
		if !a.UpdatedAt.IsZero() {
			updatedAt := a.UpdatedAt
			item.UpdatedAt = &updatedAt
		}
		out = append(out, item)
	}
	return out
}
