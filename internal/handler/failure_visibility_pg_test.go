// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/service"
)

// 两个 scope 都读到同一条持久诊断，只有管理面响应可见；供应商读取不改原行。
func TestFailureAudiencePG(t *testing.T) {
	repos, _ := probePGBase(t)
	tpl := probePGTemplate(t, repos)
	owner := probePGUser(t, repos, "supplier@example.com")
	acc := probePGAccount(t, repos, tpl.ID, owner.ID, "failed-account")
	const reason = "transport stopped (proxy_id=23 http://proxy.example:3128)"
	at := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	require.NoError(t, repos.Accounts.FailAccountCAS(t.Context(), acc.ID, acc.IdentityRevision, acc.FailureEpoch,
		domain.FailureSourceRule, at, reason))

	api := New(service.New(service.Deps{Store: repos, Invalidate: service.NopInvalidator{}, EmailCodeStore: testEmailCodes}))
	get := func(scope domain.AccountScope) Account {
		t.Helper()
		ctx := domain.WithAccountScope(t.Context(), scope)
		stored, err := repos.Accounts.GetAccount(ctx, acc.ID)
		require.NoError(t, err)
		require.Equal(t, new(reason), stored.LastError)
		req := httptest.NewRequest(http.MethodGet, "/accounts/"+itoa(acc.ID), nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		api.GetAccountsId(rec, req, acc.ID)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var view Account
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &view))
		require.Equal(t, &acc.ID, view.ID)
		require.Equal(t, new(domain.FailureSourceRule), view.FailureSource)
		require.NotNil(t, view.FailedAt)
		require.True(t, view.FailedAt.Equal(at))
		return view
	}
	admin := get(domain.PlatformAccountScope())
	require.NotNil(t, admin.LastError)
	require.Equal(t, reason, *admin.LastError)
	supplier := get(domain.SupplierAccountScope(owner.ID))
	require.Nil(t, supplier.LastError)
	require.Equal(t, new(reason), get(domain.PlatformAccountScope()).LastError)
}
