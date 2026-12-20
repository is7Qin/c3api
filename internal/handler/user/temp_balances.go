// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package user

import (
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
)

// 我的临时额度（/api/user/temp-balances，spec 2026-08-15）：仅有效额度（未过期且
// 正余额），FEFO 同序展示；amount 单位 → USD 在本包 convert 边界换算（内部
// 单位不动）。

// GetUserTempBalances 我的临时额度（强制 user_id = 当前用户，无 user_id 参数
// ——对齐 /api/user/stats 模式防越权，ServerInterface）。
func (h *UserAPI) GetUserTempBalances(w http.ResponseWriter, r *http.Request, params GetUserTempBalancesParams) {
	limit, offset, err := checkedPageToQuery(params.Page, params.PageSize, 100)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	if params.Page == nil && params.PageSize == nil {
		limit = 0 // 兼容未分页的调用方
	}
	page, err := h.svc.ListUserTempBalances(r.Context(), currentUserID(r), limit, offset)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := make([]TempBalanceRow, 0, len(page.Rows))
	for _, tb := range page.Rows {
		out = append(out, toAPITempBalance(tb))
	}
	httpface.WriteJSON(w, http.StatusOK, TempBalancesResponse{
		Total: page.Total, TotalUsd: httpface.UnitsToUSD(page.ActiveAmount), Rows: out,
	})
}

// toAPITempBalance 临时额度领域对象 → 契约类型（Amount 单位 → USD 经
// httpface.UnitsToUSD；ExpiresAt nil = 永久额度）。
func toAPITempBalance(tb *domain.TempBalance) TempBalanceRow {
	return TempBalanceRow{
		Id:        tb.ID,
		AmountUsd: httpface.UnitsToUSD(tb.Amount),
		ExpiresAt: tb.ExpiresAt,
		Note:      tb.Note,
	}
}
