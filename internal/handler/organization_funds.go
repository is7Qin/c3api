// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// organization_funds.go 是组织**资金面**的管理面（spec 2026-12-12-org-shared-balance
// §9.2 P3 行）：钱包读 / 充值 / 扣款 / 台账 / 成员开关+额度 / 额度重置。
//
// 本层只做「严格 decode → service → WriteJSON」，与 organizations.go 同一纪律：
// 金额单位一律「单位」（int64，1 USD = 1e9 单位）原样搬运，不做任何换算（换算面只有倍率的万分数一处）。
// 余额不足/核销超额 = 409（service.ErrConflict 经 WriteServiceErr），不新增 402
// 哨兵（402 只存在于网关 /v1 面）。

import (
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
)

// GetOrganizationsIdWallet 钱包读（platform_admin）。
func (h *AdminAPI) GetOrganizationsIdWallet(w http.ResponseWriter, r *http.Request, id int64) {
	wallet, err := h.svc.GetOrgWallet(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIOrgWallet(wallet))
}

// PostOrganizationsIdWalletCredit 充值（先抵应收再入余额；request_key 幂等）。
func (h *AdminAPI) PostOrganizationsIdWalletCredit(w http.ResponseWriter, r *http.Request, id int64) {
	var in OrganizationWalletCreditRequest
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	wallet, duplicated, err := h.svc.CreditOrgWallet(r.Context(), id, in.AmountMillis, in.RequestKey, in.Memo, h.actorID(r))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrganizationWalletMutation{
		Wallet: toAPIOrgWallet(wallet), Duplicated: duplicated,
	})
}

// PostOrganizationsIdWalletDebit 扣款（balance >= amount 否则 409；request_key 幂等）。
func (h *AdminAPI) PostOrganizationsIdWalletDebit(w http.ResponseWriter, r *http.Request, id int64) {
	var in OrganizationWalletDebitRequest
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	wallet, duplicated, err := h.svc.DebitOrgWallet(r.Context(), id, in.AmountMillis, in.RequestKey, in.Memo, h.actorID(r))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrganizationWalletMutation{
		Wallet: toAPIOrgWallet(wallet), Duplicated: duplicated,
	})
}

// GetOrganizationsIdLedger 资金台账（id 降序，limit 默认 100/上限 200、offset 缺省 0
// 都在 service 钳；「本页不满 limit」即末页——响应不带 total）。
func (h *AdminAPI) GetOrganizationsIdLedger(w http.ResponseWriter, r *http.Request, id int64, params GetOrganizationsIdLedgerParams) {
	limit, offset := 0, 0
	if params.Limit != nil {
		limit = *params.Limit
	}
	if params.Offset != nil {
		offset = *params.Offset
	}
	rows, err := h.svc.ListOrgLedger(r.Context(), id, limit, offset)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	entries := make([]OrganizationLedgerEntry, 0, len(rows))
	for _, row := range rows {
		entries = append(entries, toAPIOrgLedgerEntry(row))
	}
	httpface.WriteJSON(w, http.StatusOK, OrganizationLedgerResponse{Entries: entries})
}

// PatchOrganizationsIdMembersUserId 成员资金面（付款开关 + 额度两态）。
func (h *AdminAPI) PatchOrganizationsIdMembersUserId(w http.ResponseWriter, r *http.Request, id int64, userId int64) {
	var in OrganizationMemberFundsPatch
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	m, err := h.svc.UpdateOrgMemberFunds(r.Context(), id, userId, domain.OrgMemberFundPatch{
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

// PostOrganizationsIdMembersUserIdBudgetReset 额度重置（清零累计已用 + 审计行）。
func (h *AdminAPI) PostOrganizationsIdMembersUserIdBudgetReset(w http.ResponseWriter, r *http.Request, id int64, userId int64) {
	prev, err := h.svc.ResetOrgMemberBudget(r.Context(), id, userId, h.actorID(r))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrganizationMemberBudgetResetResponse{
		OrgId: id, UserId: userId, PrevUsedMillis: prev,
	})
}

// --- domain → 契约映射（金额/时间戳纯搬运，不做换算） ---

func toAPIOrgWallet(w *domain.OrgWallet) OrganizationWallet {
	return OrganizationWallet{
		OrgId:            w.OrgID,
		Balance:          w.Balance,
		Receivables:      w.Receivables,
		SettledCostTotal: w.SettledCostTotal,
		UpdatedAt:        w.UpdatedAt,
	}
}

func toAPIOrgLedgerEntry(l *domain.OrgBalanceLog) OrganizationLedgerEntry {
	return OrganizationLedgerEntry{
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
