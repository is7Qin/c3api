// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package user

// 组织**成员本人面**（`/api/user/me/*`，spec 2026-12-12-org-shared-balance §9.2 P4）。
//
// 与 owner 面（独立生成包 `internal/handler/org`，绝对路径 `/api/user/org/*`）分开是
// **结构性**的（K10）：本人面只回**自己的**行——`/api/user/me/org` 的字段白名单是
// domain.MyOrgMembership（role/开关/额度），**没有** org_id/组织余额/应收/其它成员。
// 两个前缀混在一个 handler 里必然要靠逐路由白名单豁免，那正是 K10 禁止的授权模型。
//
// 邀请的 accept/decline 收 `{id}` 或 `{token}` **恰一**：`id` 来自本人面列表（会话面
// 提示条要一键操作），`token` 来自邀请邮件（外部脚本照旧）。**id 只做定位**——本层只
// 搬运两个字段，不做「恰一」判定也不做任何授权；服务层拿到 id 后只无锁读出
// `(org_id, token_hash)`，授权判据仍是闭包内的 `orgInviteRecipient`（登录邮箱折叠匹配，
// 不符 404、大小写变体歧义 409）。

import (
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
)

// GetUserMeOrg 我的组织成员身份（无组织 ⇒ 404）。
func (h *UserAPI) GetUserMeOrg(w http.ResponseWriter, r *http.Request) {
	m, err := h.svc.GetMyOrgMembership(r.Context(), currentUserID(r))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, MyOrgMembership{
		Role:             MyOrgMembershipRole(m.Role),
		UseOrgBalance:    m.UseOrgBalance,
		FallbackPersonal: m.FallbackPersonal,
		SpendLimitMillis: m.SpendLimitMillis,
		SpendUsedMillis:  m.SpendUsedMillis,
	})
}

// PostUserMeOrgCreate 自建组织（org-admin-completeness S1）：创建者成为 owner。
//
// **为什么在 user 面而不是 org 面**（结构性，不是命名偏好）：`/api/user/org/**`
// 整组挂 `RequireIdentity → RequireOrgOwner`，无成员资格即 404 —— 恰好就是本端点
// 的目标用户（还没有组织的人）。放进 org tag 会让创建按钮对所有人 404，
// 而放开 org 组就是 K10 明令禁止的「逐路由白名单豁免」。
//
// 失败面全部来自 service 哨兵：未登录 401（中间件）、已有成员资格 409
// （`org_members_active_user` 的 23505）、name 非法 400、DB 失败 500。
func (h *UserAPI) PostUserMeOrgCreate(w http.ResponseWriter, r *http.Request) {
	var in OrganizationCreate
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	org, err := h.svc.CreateMyOrganization(r.Context(), currentUserID(r), in.Name)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, Organization{
		ID:        org.ID,
		Name:      org.Name,
		Status:    OrganizationStatus(org.Status),
		CreatedBy: org.CreatedBy,
		CreatedAt: org.CreatedAt,
		UpdatedAt: org.UpdatedAt,
	})
}

// PostUserMeOrgLeave 退出组织（普通成员自退；owner ⇒ 409）。
//
// 为什么在 user 面（identity-only，与创建同一条理由）：目标用户是**普通成员**，而
// `/api/user/org/**` 整组 `RequireOrgOwner` 对成员恒 404；成员唯一的「自己的行」通道
// 就是 `/api/user/me/*`。本层零判定（owner 409 / 无资格 404 全在 service）：本层只
// 搬运 `currentUserID(r)`。
func (h *UserAPI) PostUserMeOrgLeave(w http.ResponseWriter, r *http.Request) {
	out, err := h.svc.LeaveMyOrganization(r.Context(), currentUserID(r))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrgMemberRemoval{
		UserId: out.UserID,
		Status: OrgMemberRemovalStatus(out.Status),
	})
}

// GetUserMeInvitations 发给我的 pending 邀请（按登录邮箱匹配）。
//
// `id` 是会话面定位键（提示条按它 accept/decline），**不构成授权依据**：服务端拿 id 后
// 只做无锁定位，收件人判据仍在事务闭包里按邮箱折叠匹配。
func (h *UserAPI) GetUserMeInvitations(w http.ResponseWriter, r *http.Request) {
	rows, err := h.svc.ListMyInvitations(r.Context(), currentUserID(r))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := make([]MyInvitation, 0, len(rows))
	for _, inv := range rows {
		out = append(out, MyInvitation{
			Id:        inv.ID,
			OrgName:   inv.OrgName,
			Status:    MyInvitationStatus(inv.Status),
			ExpiresAt: inv.ExpiresAt,
			CreatedAt: inv.CreatedAt,
		})
	}
	httpface.WriteJSON(w, http.StatusOK, MyInvitationList{Invitations: out})
}

// invitationAction 把生成契约的 `{id?, token?}` 折成服务层入参（缺省 = 0/""）。
//
// 「恰一」判定**不在本层**：service.orgInviteLocator 是唯一判据（都缺/都给 ⇒ 400），
// 在这里再判一次就是第二份契约判据。本函数只做 nil 解引用。
func invitationAction(in MyInvitationAction) (id int64, token string) {
	if in.Id != nil {
		id = *in.Id
	}
	if in.Token != nil {
		token = *in.Token
	}
	return id, token
}

// PostUserMeInvitationsAccept 接受邀请（`id` 或 `token` 恰一；登录邮箱必须等于邀请邮箱）。
func (h *UserAPI) PostUserMeInvitationsAccept(w http.ResponseWriter, r *http.Request) {
	var in MyInvitationAction
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	id, token := invitationAction(in)
	accepted, err := h.svc.AcceptInvitation(r.Context(), currentUserID(r), id, token)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, MyInvitationAcceptance{
		OrgName: accepted.OrgName,
		Role:    MyInvitationAcceptanceRole(accepted.Role),
	})
}

// PostUserMeInvitationsDecline 拒绝邀请（`id` 或 `token` 恰一；登录邮箱必须等于邀请邮箱）。
func (h *UserAPI) PostUserMeInvitationsDecline(w http.ResponseWriter, r *http.Request) {
	var in MyInvitationAction
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	id, token := invitationAction(in)
	orgName, err := h.svc.DeclineInvitation(r.Context(), currentUserID(r), id, token)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, MyInvitationDeclineResult{OrgName: orgName})
}

// 编译期断言：domain.OrgRole 与生成枚举同值（避免映射函数里写字面量）。
var _ = domain.OrgRoleMember
