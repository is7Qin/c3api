// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package org 组织 **owner 面**（`/api/user/org/*`，spec 2026-12-12-org-shared-balance
// §9.1/§9.2 P4）的 HTTP 边界：第 6 个 oapi-codegen 生成包（tag `org`）。
//
// # 一个 handler 一个鉴权模型（K10）
//
// 整组 `auth.RequireIdentity` + `auth.RequireOrgOwner`：路径前缀即授权（`OrgScope`
// 零值拒绝），**没有**逐路由白名单。越域（非 owner / 组织缺失 / 快照未装载）一律
// 404（不 403，避免存在性 Oracle）；写命令另有事务内 owner 二次校验（K9）。
//
// # 本层只做搬运
//
// 严格 decode → service → WriteJSON；余额不足/冲突 = 409、校验 = 400、越域 = 404
// 全部来自 service 哨兵（WriteServiceErr）。金额一律「单位」（int64，1 USD = 1e9 单位）原样搬运。
package org

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/service"
)

// API 组织 owner 面 handler（整组 owner-only；鉴权在 Router 的中间件里）。
type API struct {
	svc *service.Service
}

// Router 组装 `/api/user/org/*` 路由（绝对 spec 路径，无 BaseURL；与 user/supplier
// 包同款）并套上整组中间件：
//
//	RequireIdentity（JWT 或 mk- 统一身份）→ RequireOrgOwner（owner-only / 404）。
func Router(svc *service.Service, iss *auth.Issuer, p auth.SnapshotProvider, memberships auth.OrgMembershipProvider) http.Handler {
	api := &API{svc: svc}
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return auth.RequireIdentity(iss, p)(auth.RequireOrgOwner(memberships)(next))
	})
	return HandlerWithOptions(api, ChiServerOptions{
		BaseRouter: r,
		ErrorHandlerFunc: func(w http.ResponseWriter, req *http.Request, err error) {
			httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		},
	})
}

// scope 取 OrgScope（中间件已保证存在；防御性返 404 而不是 500）。
func scope(w http.ResponseWriter, r *http.Request) (orgID, userID int64, ok bool) {
	s, ok := auth.OrgScopeFrom(r.Context())
	if !ok {
		httpface.WriteErr(w, http.StatusNotFound, "not found")
		return 0, 0, false
	}
	orgID, _ = s.OrgID()
	userID, _ = s.UserID()
	return orgID, userID, true
}

// GetUserOrg 组织摘要（组织 + 钱包 + 成员数 + pending 邀请数）。
func (h *API) GetUserOrg(w http.ResponseWriter, r *http.Request) {
	orgID, _, ok := scope(w, r)
	if !ok {
		return
	}
	summary, err := h.svc.GetOrgOwnerSummary(r.Context(), orgID)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIOrgOwnerSummary(summary))
}

// PatchUserOrg 组织改名（无 revision CAS，last-write-wins + 审计）。
func (h *API) PatchUserOrg(w http.ResponseWriter, r *http.Request) {
	orgID, userID, ok := scope(w, r)
	if !ok {
		return
	}
	var in OrgPatch
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	org, err := h.svc.PatchOwnerOrganization(r.Context(), orgID, userID, in.Name)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIOrganization(org))
}

// GetUserOrgMembers 成员 roster（分页；只回额度计数器，不聚合 usage_logs —— P5 S1/S2）。
// `q` 是 email 子串过滤（org-admin-completeness S3）：本层只搬运，转义与 `total`
// 的过滤后语义都在 service/repository。
func (h *API) GetUserOrgMembers(w http.ResponseWriter, r *http.Request, params GetUserOrgMembersParams) {
	orgID, _, ok := scope(w, r)
	if !ok {
		return
	}
	limit, offset := 0, 0 // 0 = 未提供（service 用缺省 100 / 0）
	if params.Limit != nil {
		limit = *params.Limit
	}
	if params.Offset != nil {
		offset = *params.Offset
	}
	q := ""
	if params.Q != nil {
		q = *params.Q
	}
	rows, total, err := h.svc.ListOrgRoster(r.Context(), orgID, q, limit, offset)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := make([]OrgRosterMember, 0, len(rows))
	for _, m := range rows {
		out = append(out, OrgRosterMember{
			UserId:           m.UserID,
			Email:            m.Email,
			Role:             OrgRosterMemberRole(m.Role),
			UseOrgBalance:    m.UseOrgBalance,
			FallbackPersonal: m.FallbackPersonal,
			SpendLimitMillis: m.SpendLimitMillis,
			SpendUsedMillis:  m.SpendUsedMillis,
		})
	}
	httpface.WriteJSON(w, http.StatusOK, OrgRosterResponse{Members: out, Total: total})
}

// GetUserOrgAudit 组织操作审计（org-admin-completeness S3）：本组织、id 降序、分页。
// 组织 id 恒来自 OrgScope —— 本层不接受任何组织标识参数（越域在中间件 404）。
func (h *API) GetUserOrgAudit(w http.ResponseWriter, r *http.Request, params GetUserOrgAuditParams) {
	orgID, _, ok := scope(w, r)
	if !ok {
		return
	}
	limit, offset := 0, 0 // 0 = 未提供（service 用缺省 50 / 0）
	if params.Limit != nil {
		limit = *params.Limit
	}
	if params.Offset != nil {
		offset = *params.Offset
	}
	rows, err := h.svc.ListOrgAudit(r.Context(), orgID, limit, offset)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := make([]OrgAuditLogEntry, 0, len(rows))
	for _, e := range rows {
		out = append(out, OrgAuditLogEntry{
			Id:           e.ID,
			OrgId:        e.OrgID,
			ActorId:      e.ActorID,
			Action:       string(e.Action),
			TargetUserId: e.TargetUserID,
			PrevAmount:   e.PrevAmount,
			RequestKey:   e.RequestKey,
			CreatedAt:    e.CreatedAt,
		})
	}
	httpface.WriteJSON(w, http.StatusOK, OrgAuditLogResponse{Entries: out})
}

// DeleteUserOrgMembersUserId 成员软删（status='removed'，保留历史与在途结算）。
func (h *API) DeleteUserOrgMembersUserId(w http.ResponseWriter, r *http.Request, userId int64) {
	orgID, actorID, ok := scope(w, r)
	if !ok {
		return
	}
	removal, err := h.svc.RemoveOrgMemberByOwner(r.Context(), orgID, actorID, userId)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrgMemberRemoval{
		UserId: removal.UserID,
		Status: OrgMemberRemovalStatus(removal.Status),
	})
}

// PatchUserOrgMembersUserId 成员资金面（付款开关 + 额度两态）。
func (h *API) PatchUserOrgMembersUserId(w http.ResponseWriter, r *http.Request, userId int64) {
	orgID, actorID, ok := scope(w, r)
	if !ok {
		return
	}
	var in OrganizationMemberFundsPatch
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	m, err := h.svc.UpdateOrgMemberFundsByOwner(r.Context(), orgID, actorID, userId, domain.OrgMemberFundPatch{
		UseOrgBalance:    in.UseOrgBalance,
		FallbackPersonal: in.FallbackPersonal,
		SpendLimitMillis: in.SpendLimitMillis,
	})
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIOrgMemberFunds(m))
}

// PostUserOrgMembersUserIdBudgetReset 成员额度重置（清零 + 审计）。
func (h *API) PostUserOrgMembersUserIdBudgetReset(w http.ResponseWriter, r *http.Request, userId int64) {
	orgID, actorID, ok := scope(w, r)
	if !ok {
		return
	}
	prev, err := h.svc.ResetOrgMemberBudgetByOwner(r.Context(), orgID, actorID, userId)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrganizationMemberBudgetResetResponse{
		OrgId: orgID, UserId: userId, PrevUsedMillis: prev,
	})
}

// GetUserOrgInvites 邀请列表（**永不回显 token**）。
func (h *API) GetUserOrgInvites(w http.ResponseWriter, r *http.Request, params GetUserOrgInvitesParams) {
	orgID, _, ok := scope(w, r)
	if !ok {
		return
	}
	rows, total, err := h.svc.ListOrgInvites(r.Context(), orgID, httpface.Deref(params.Limit), httpface.Deref(params.Offset))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := make([]OrgInvite, 0, len(rows))
	for _, inv := range rows {
		out = append(out, toAPIOrgInvite(inv))
	}
	httpface.WriteJSON(w, http.StatusOK, OrgInviteList{Invites: out, Total: total})
}

// PostUserOrgInvites 创建邀请（重复 pending ⇒ 409；邮件失败不阻断）。
func (h *API) PostUserOrgInvites(w http.ResponseWriter, r *http.Request) {
	orgID, actorID, ok := scope(w, r)
	if !ok {
		return
	}
	var in OrgInviteCreate
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	inv, sent, err := h.svc.CreateOrgInvite(r.Context(), orgID, actorID, in.Email)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrgInviteCreated{Invite: toAPIOrgInvite(inv), EmailSent: sent})
}

// DeleteUserOrgInvitesId 撤销邀请（pending → revoked）。
func (h *API) DeleteUserOrgInvitesId(w http.ResponseWriter, r *http.Request, id int64) {
	orgID, actorID, ok := scope(w, r)
	if !ok {
		return
	}
	inv, err := h.svc.RevokeOrgInvite(r.Context(), orgID, actorID, id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIOrgInvite(inv))
}

// PostUserOrgInvitesIdResend 重发邀请（复用同一 pending 行刷新 token/expires）。
func (h *API) PostUserOrgInvitesIdResend(w http.ResponseWriter, r *http.Request, id int64) {
	orgID, actorID, ok := scope(w, r)
	if !ok {
		return
	}
	inv, sent, err := h.svc.ResendOrgInvite(r.Context(), orgID, actorID, id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrgInviteCreated{Invite: toAPIOrgInvite(inv), EmailSent: sent})
}

// GetUserOrgTransfers 转账记录（transfer_in/transfer_out 的 org 流水；limit/offset 分页）。
func (h *API) GetUserOrgTransfers(w http.ResponseWriter, r *http.Request, params GetUserOrgTransfersParams) {
	orgID, _, ok := scope(w, r)
	if !ok {
		return
	}
	limit, offset := 0, 0
	if params.Limit != nil {
		limit = *params.Limit
	}
	if params.Offset != nil {
		offset = *params.Offset
	}
	rows, err := h.svc.ListOrgTransfers(r.Context(), orgID, limit, offset)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrganizationLedgerResponse{Entries: toAPIOrgLedgerEntries(rows)})
}

// PostUserOrgTransfers 转账（in/out；request_key 必填幂等 + 双分录 + 审计）。
func (h *API) PostUserOrgTransfers(w http.ResponseWriter, r *http.Request) {
	orgID, actorID, ok := scope(w, r)
	if !ok {
		return
	}
	var in OrgTransferRequest
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	req := domain.OrgTransferRequest{
		Direction:    domain.OrgTransferDirection(in.Direction),
		AmountMillis: in.AmountMillis,
		RequestKey:   in.RequestKey,
		Memo:         in.Memo,
	}
	if in.TargetUserId != nil {
		req.TargetUserID = *in.TargetUserId
	}
	res, err := h.svc.TransferOrgFunds(r.Context(), orgID, actorID, req)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrgTransferResult{
		Direction:    OrgTransferResultDirection(res.Direction),
		AmountMillis: res.AmountMillis,
		TargetUserId: res.TargetUserID,
		OrgWallet:    toAPIOrgWallet(res.Wallet),
		Target: OrgTransferTarget{
			UserId:           res.TargetFunds.UserID,
			UseOrgBalance:    res.TargetFunds.UseOrgBalance,
			FallbackPersonal: res.TargetFunds.FallbackPersonal,
			SpendLimitMillis: res.TargetFunds.SpendLimitMillis,
			SpendUsedMillis:  res.TargetFunds.SpendUsedMillis,
		},
		Duplicated: res.Duplicated,
	})
}

// GetUserOrgLedger 组织资金台账（id 降序，limit 默认 100/上限 200 在 service 钳；
// offset 缺省 0，「本页不满 limit」即末页）。
func (h *API) GetUserOrgLedger(w http.ResponseWriter, r *http.Request, params GetUserOrgLedgerParams) {
	orgID, _, ok := scope(w, r)
	if !ok {
		return
	}
	limit, offset := 0, 0
	if params.Limit != nil {
		limit = *params.Limit
	}
	if params.Offset != nil {
		offset = *params.Offset
	}
	rows, err := h.svc.ListOrgLedger(r.Context(), orgID, limit, offset)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrganizationLedgerResponse{Entries: toAPIOrgLedgerEntries(rows)})
}

// --- domain → 契约映射（纯搬运，不做换算） ---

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

func toAPIOrgWallet(w *domain.OrgWallet) OrganizationWallet {
	return OrganizationWallet{
		OrgId:            w.OrgID,
		Balance:          w.Balance,
		Receivables:      w.Receivables,
		SettledCostTotal: w.SettledCostTotal,
		UpdatedAt:        w.UpdatedAt,
	}
}

func toAPIOrgOwnerSummary(s *domain.OrgOwnerSummary) OrgOwnerSummary {
	return OrgOwnerSummary{
		Organization:   toAPIOrganization(s.Organization),
		Wallet:         toAPIOrgWallet(s.Wallet),
		MemberCount:    s.MemberCount,
		PendingInvites: s.PendingInvites,
	}
}

func toAPIOrgInvite(inv *domain.OrgInvite) OrgInvite {
	invitedBy := inv.InvitedBy
	return OrgInvite{
		Id:         inv.ID,
		Email:      inv.EmailNormalized,
		Status:     OrgInviteStatus(inv.Status),
		ExpiresAt:  inv.ExpiresAt,
		AcceptedAt: inv.AcceptedAt,
		InvitedBy:  &invitedBy,
		CreatedAt:  inv.CreatedAt,
	}
}

func toAPIOrgMemberFunds(m *domain.OrgFundMember) OrganizationMemberFunds {
	return OrganizationMemberFunds{
		OrgId:            m.OrgID,
		UserId:           m.UserID,
		UseOrgBalance:    m.UseOrgBalance,
		FallbackPersonal: m.FallbackPersonal,
		SpendLimitMillis: m.SpendLimitMillis,
		SpendUsedMillis:  m.SpendUsedMillis,
	}
}

func toAPIOrgLedgerEntries(rows []*domain.OrgBalanceLog) []OrganizationLedgerEntry {
	out := make([]OrganizationLedgerEntry, 0, len(rows))
	for _, l := range rows {
		out = append(out, OrganizationLedgerEntry{
			Id:               l.ID,
			Kind:             OrganizationLedgerEntryKind(l.Kind),
			Amount:           l.Amount,
			BalanceAfter:     l.BalanceAfter,
			ReceivablesAfter: l.ReceivablesAfter,
			Covered:          l.Covered,
			LastUsageId:      l.LastUsageID,
			RequestKey:       l.RequestKey,
			ActorId:          l.ActorID,
			Memo:             l.Memo,
			CreatedAt:        l.CreatedAt,
		})
	}
	return out
}
