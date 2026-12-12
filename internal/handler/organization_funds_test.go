// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// 管理面组织**资金面**端点的 HTTP 用例（spec 2026-12-12-org-shared-balance §9.2 P3）：
// 6 个端点各一条成功路径 + 代表错误码（400 校验 / 404 越域 / 409 余额不足）。语义
// 矩阵在 service 层（internal/service/org_funds_test.go）、金额正确性在 repository
// 的 PG 门禁——这里只钉「路由 + 严格 decode + 状态码映射 + 契约字段搬运」。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// seedOrgFunds 给 fakeStore 的组织 1 种上钱包与成员资金事实（fake 没有真实的
// 「建组织顺带插钱包」语义——那不是 handler 层的事）。
func seedOrgFunds(store *fakeStore) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.seedOrgWallet(1, 100, 50)
	store.seedOrgFundMember(1, 2, true, false, 1000, 400)
	store.orgLedger = map[int64][]*domain.OrgBalanceLog{
		1: {{ID: 1, OrgID: 1, Kind: domain.OrgBalanceKindAdminCredit, Amount: 100,
			BalanceAfter: 100, ReceivablesAfter: 0}},
	}
}

func TestAdminOrganizationFundsHTTP(t *testing.T) {
	store, do := newOrgAdminRouter(t)
	rec := do(http.MethodPost, "/api/admin/organizations", `{"name":"funds-org"}`)
	require.Equal(t, http.StatusOK, rec.Code, "create: %s", rec.Body.String())
	seedOrgFunds(store)

	// ① 钱包读：200 + 金额原样（单位，不做换算）；组织缺失 → 404。
	rec = do(http.MethodGet, "/api/admin/organizations/1/wallet", "")
	require.Equal(t, http.StatusOK, rec.Code, "wallet: %s", rec.Body.String())
	var wallet OrganizationWallet
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &wallet))
	require.Equal(t, int64(100), wallet.Balance)
	require.Equal(t, int64(50), wallet.Receivables)
	require.Equal(t, OrganizationWallet{}.OrgId+1, wallet.OrgId)
	rec = do(http.MethodGet, "/api/admin/organizations/999/wallet", "")
	require.Equal(t, http.StatusNotFound, rec.Code)

	// ② 充值：成功 200（duplicated=false）；同 request_key 重放 → duplicated=true
	//    且余额不变；amount<=0 → 400。
	rec = do(http.MethodPost, "/api/admin/organizations/1/wallet/credit",
		`{"amount_millis":80,"request_key":"k1"}`)
	require.Equal(t, http.StatusOK, rec.Code, "credit: %s", rec.Body.String())
	var mut OrganizationWalletMutation
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &mut))
	require.False(t, mut.Duplicated)
	require.Zero(t, mut.Wallet.Receivables, "先抵应收 50")
	require.Equal(t, int64(130), mut.Wallet.Balance, "余量 30 入余额")
	rec = do(http.MethodPost, "/api/admin/organizations/1/wallet/credit",
		`{"amount_millis":80,"request_key":"k1"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &mut))
	require.True(t, mut.Duplicated, "同 request_key ⇒ 幂等重放")
	require.Equal(t, int64(130), mut.Wallet.Balance, "重放不得二次入账")
	rec = do(http.MethodPost, "/api/admin/organizations/1/wallet/credit", `{"amount_millis":0}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	// 单笔上限 = $10,000,000 = 1e16 单位（money-unit-scale 后同一 USD 金额的数字 ×1e4）。
	// 旧用例的 999999999999999（≈$1,000,000 单位）在新口径下是**合法金额**——它只
	// 能证明「旧上限还在」，正是本单要消灭的功能退化，所以这里改成真正的越界值。
	rec = do(http.MethodPost, "/api/admin/organizations/1/wallet/credit",
		`{"amount_millis":10000000000000001}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "超过单笔上限（1e16 单位 = $10M）⇒ 400")

	// ③ 扣款：余额不足 → 409；足额 → 200。
	rec = do(http.MethodPost, "/api/admin/organizations/1/wallet/debit", `{"amount_millis":999999}`)
	require.Equal(t, http.StatusConflict, rec.Code, "balance < amount ⇒ 409")
	rec = do(http.MethodPost, "/api/admin/organizations/1/wallet/debit", `{"amount_millis":30}`)
	require.Equal(t, http.StatusOK, rec.Code, "debit: %s", rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &mut))
	require.Equal(t, int64(100), mut.Wallet.Balance)

	// ④ 台账：200 + 条目字段（amount/kind 原样搬运）。
	rec = do(http.MethodGet, "/api/admin/organizations/1/ledger?limit=10", "")
	require.Equal(t, http.StatusOK, rec.Code, "ledger: %s", rec.Body.String())
	var ledger OrganizationLedgerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ledger))
	require.NotEmpty(t, ledger.Entries)
	kinds := make([]OrganizationLedgerEntryKind, 0, len(ledger.Entries))
	for _, e := range ledger.Entries {
		kinds = append(kinds, e.Kind)
	}
	require.Contains(t, kinds, OrganizationLedgerEntryKind(domain.OrgBalanceKindAdminCredit))
	require.Contains(t, kinds, OrganizationLedgerEntryKind(domain.OrgBalanceKindAdminDebit))

	// ⑤ 成员资金面：PATCH limit=0（改为不限）⇒ used 清零；负额度 → 400；成员缺失 → 404。
	rec = do(http.MethodPatch, "/api/admin/organizations/1/members/2", `{"spend_limit_millis":0}`)
	require.Equal(t, http.StatusOK, rec.Code, "patch member: %s", rec.Body.String())
	var funds OrganizationMemberFunds
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &funds))
	require.Zero(t, funds.SpendLimitMillis)
	require.Zero(t, funds.SpendUsedMillis, "写 0 必须同时清已用")
	require.True(t, funds.UseOrgBalance, "未提供的字段不变")
	rec = do(http.MethodPatch, "/api/admin/organizations/1/members/2", `{"spend_limit_millis":-1}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	rec = do(http.MethodPatch, "/api/admin/organizations/1/members/999", `{"use_org_balance":true}`)
	require.Equal(t, http.StatusNotFound, rec.Code)

	// ⑥ 额度重置：200 + 返回重置前已用额。
	store.mu.Lock()
	store.orgFundMembers[1][2].SpendUsedMillis = 400
	store.mu.Unlock()
	rec = do(http.MethodPost, "/api/admin/organizations/1/members/2/budget/reset", "")
	require.Equal(t, http.StatusOK, rec.Code, "reset: %s", rec.Body.String())
	var reset OrganizationMemberBudgetResetResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reset))
	require.Equal(t, int64(400), reset.PrevUsedMillis)
	require.Equal(t, int64(1), reset.OrgId)
	require.Equal(t, int64(2), reset.UserId)
	rec = do(http.MethodPost, "/api/admin/organizations/999/members/2/budget/reset", "")
	require.Equal(t, http.StatusNotFound, rec.Code)

	// 路由不存在（旧的 owner 面前缀在 P3 仍未生成）：404 而不是 405。
	rec = do(http.MethodGet, fmt.Sprintf("/api/admin/organizations/%d/wallet/credit", 1), "")
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code, "路径存在但方法不允许 ⇒ 405")
}
