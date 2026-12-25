// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/service"
)

func supplierBalanceAPI(row *domain.SupplierBalance) (*AdminAPI, func(string) *httptest.ResponseRecorder) {
	store := newFakeStore()
	store.supplierAdmin = &fakeSupplierAdminStore{balances: map[int64]*domain.SupplierBalance{7: row}}
	api := New(service.New(service.Deps{Store: store, Scheduler: fakeSched{}, Invalidate: service.NopInvalidator{}, Auth: &fakeKeys{}, EmailCodeStore: store}))
	return api, func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPatch, "/api/admin/supplier/balances/7", strings.NewReader(body))
		rec := httptest.NewRecorder()
		api.PatchAdminSupplierBalancesUid(rec, req, 7)
		return rec
	}
}

func TestSupplierBalancePercentPatch(t *testing.T) {
	row := &domain.SupplierBalance{SupplierUserID: 7}
	api, patch := supplierBalanceAPI(row)
	// 顺序执行：缺席不覆盖另一字段；null 恢复继承；0 也是显式覆盖。
	for _, tc := range []struct {
		body, percent, hours string
		bp, freeze           *int
	}{
		{`{"share_percent":90,"freeze_hours":12}`, "90", "12", new(9000), new(12)},
		{`{}`, "90", "12", new(9000), new(12)},
		{`{"share_percent":null}`, "null", "12", nil, new(12)},
		{`{"share_percent":0.01}`, "0.01", "12", new(1), new(12)},
		{`{"freeze_hours":null}`, "0.01", "null", new(1), nil},
		{`{"share_percent":0.29}`, "0.29", "null", new(29), nil},
		{`{"share_percent":12.34}`, "12.34", "null", new(1234), nil},
		{`{"share_percent":1.2340e1}`, "12.34", "null", new(1234), nil},
		{`{"share_percent":100}`, "100", "null", new(10000), nil},
		{`{"share_percent":0,"freeze_hours":0}`, "0", "0", new(0), new(0)},
		{`{"share_percent":null,"freeze_hours":null}`, "null", "null", nil, nil},
	} {
		rec := patch(tc.body)
		require.Equal(t, http.StatusOK, rec.Code, "%s: %s", tc.body, rec.Body.String())
		require.Equal(t, tc.bp, row.ShareBp, tc.body)
		require.Equal(t, tc.freeze, row.FreezeHours, tc.body)
		var result map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		require.NotContains(t, result, "share_bp")
		require.Equal(t, tc.percent, string(result["share_percent"]), tc.body)
		require.Equal(t, tc.hours, string(result["freeze_hours"]), tc.body)

		rec = httptest.NewRecorder()
		api.GetAdminSupplierBalances(rec, httptest.NewRequest(http.MethodGet, "/api/admin/supplier/balances", nil), GetAdminSupplierBalancesParams{})
		require.Equal(t, http.StatusOK, rec.Code)
		var list struct{ Items []map[string]json.RawMessage }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
		require.Len(t, list.Items, 1)
		require.Equal(t, result, list.Items[0], tc.body)
	}
}

func TestSupplierBalancePercentInvalid(t *testing.T) {
	row := &domain.SupplierBalance{SupplierUserID: 7, ShareBp: new(9000), FreezeHours: new(12)}
	_, patch := supplierBalanceAPI(row)
	bodies := []string{
		`{"share_bp":1234}`, `{"share_percent":0,"share_bp":0}`, `{"share_percent":1,"other":0}`, `null`,
		`{"share_percent":null,"freeze_hours":-1}`, `{"share_percent":10,"freeze_hours":0.5}`,
		`{"share_percent":10,"freeze_hours":"12"}`, `{"share_percent":0} {}`,
	}
	for _, value := range []string{`"90"`, `""`, `"invalid"`, `true`, `{}`, `[]`, `-0.01`, `100.01`, `0.001`, `12.345`,
		`12.340000000000000001`, `100.00000000000000001`, `1e-400`, `1e1000`, `1e-99999999999999`} {
		bodies = append(bodies, `{"freeze_hours":null,"share_percent":`+value+`}`)
	}
	for _, body := range bodies {
		require.Equal(t, http.StatusBadRequest, patch(body).Code, body)
		require.Equal(t, new(9000), row.ShareBp, body)
		require.Equal(t, new(12), row.FreezeHours, body)
	}
}

func TestSupplierOverviewPercent(t *testing.T) {
	rec := newProxySupplierHarness(t).call(t, 7, http.MethodGet, "/overview", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var result map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	require.Equal(t, "10", string(result["share_percent"])) // fixture: 1000 bp
	require.NotContains(t, result, "share_bp")
}

// TestAdminFundsCommandsRequireNamedJWT I5（spec 2026-10-09 §6.5）：所有资金命令
// 在缺少具名 JWT 操作者（静态 admin token 路径）时一律 403——在触及 service 之前
// 就被 requireFundsActor 拦下（AdminAPI{} 无 svc，若继续执行会 panic；未 panic 即
// 证明已拦下）。
func TestAdminFundsCommandsRequireNamedJWT(t *testing.T) {
	api := &AdminAPI{}
	calls := []struct {
		name string
		fn   func(http.ResponseWriter, *http.Request)
	}{
		{"approve", func(w http.ResponseWriter, r *http.Request) { api.PostAdminSupplierSettlementsIdApprove(w, r, 1) }},
		{"reject", func(w http.ResponseWriter, r *http.Request) { api.PostAdminSupplierSettlementsIdReject(w, r, 1) }},
		{"claim", func(w http.ResponseWriter, r *http.Request) { api.PostAdminSupplierSettlementsIdClaim(w, r, 1) }},
		{"confirm-failed", func(w http.ResponseWriter, r *http.Request) { api.PostAdminSupplierSettlementsIdConfirmFailed(w, r, 1) }},
		{"paid", func(w http.ResponseWriter, r *http.Request) { api.PostAdminSupplierSettlementsIdPaid(w, r, 1) }},
		{"admin-request", func(w http.ResponseWriter, r *http.Request) { api.PostAdminSupplierSettlementsAdminRequest(w, r) }},
	}
	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/admin/supplier/settlements/1/"+tc.name, strings.NewReader(`{}`))
			rec := httptest.NewRecorder()
			tc.fn(rec, req)
			require.Equal(t, http.StatusForbidden, rec.Code, "静态 admin token（无具名操作者）⇒ 403")
		})
	}
}

// TestFundsActorRoundTrip 具名操作者经 context 透传（adminAuth JWT 路径注入）。
func TestFundsActorRoundTrip(t *testing.T) {
	ctx := domain.WithFundsActor(httptest.NewRequest(http.MethodGet, "/", nil).Context(), domain.FundsActor{UserID: 7, TokenVersion: 3})
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	actor, ok := fundsActorFrom(req)
	require.True(t, ok)
	require.Equal(t, int64(7), actor.UserID)
	require.Equal(t, int64(3), actor.TokenVersion)
}

// TestAdminClaimRequestStrictContract A22/I8：风险核对证据在**真实 claim 请求边界**
// 严格拒绝——未知键/错类型（旧实现把任意 record 字符串当不透明 reference 放行）/
// 缺 evidence/错 revision 均 400；只有结构化良构请求到达持久层。
func TestAdminClaimRequestStrictContract(t *testing.T) {
	store := newFakeStore()
	store.supplierAdmin = &fakeSupplierAdminStore{
		settlements: []*domain.SupplierSettlement{{ID: 1, Status: domain.SettlementApproved, Revision: 3, AmountMillis: 1000}},
		balances:    map[int64]*domain.SupplierBalance{},
	}
	svc := service.New(service.Deps{Store: store, Scheduler: fakeSched{}, Invalidate: service.NopInvalidator{}, Auth: &fakeKeys{}, EmailCodeStore: store})
	api := New(svc)

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/admin/supplier/settlements/1/claim", strings.NewReader(body))
		req = req.WithContext(domain.WithFundsActor(req.Context(), domain.FundsActor{UserID: 7, TokenVersion: 1}))
		rec := httptest.NewRecorder()
		api.PostAdminSupplierSettlementsIdClaim(rec, req, 1)
		return rec
	}

	// 良构结构化体 ⇒ 200（到达持久层）。
	good := `{"expected_revision":3,"amount_millis":1000,"payee_snapshot":{"payee_name":"A","account":"1","unit":"millis"},"risk_evidence":{"reference":"r","summary":"s","approved_revision":3}}`
	require.Equal(t, http.StatusOK, post(good).Code, "良构结构化体应放行")

	// 未知键 ⇒ 400。
	unknown := `{"expected_revision":3,"amount_millis":1000,"payee_snapshot":{"payee_name":"A","account":"1","unit":"millis"},"risk_evidence":{"reference":"r","summary":"s","approved_revision":3},"bogus":1}`
	require.Equal(t, http.StatusBadRequest, post(unknown).Code, "未知键必须拒绝")

	// 错类型：risk_evidence 传字符串（旧现状）⇒ 400，不得当不透明 reference 签为放行。
	wrongType := `{"expected_revision":3,"amount_millis":1000,"payee_snapshot":{"payee_name":"A","account":"1","unit":"millis"},"risk_evidence":"plain-record-json"}`
	require.Equal(t, http.StatusBadRequest, post(wrongType).Code, "自由文本证据必须拒绝")

	// 缺 evidence（reference/summary 空）⇒ 400。
	missingEvidence := `{"expected_revision":3,"amount_millis":1000,"payee_snapshot":{"payee_name":"A","account":"1","unit":"millis"},"risk_evidence":{"reference":"","summary":"","approved_revision":3}}`
	require.Equal(t, http.StatusBadRequest, post(missingEvidence).Code, "缺 evidence 必须拒绝")

	// 错 revision（approved_revision != expected_revision）⇒ 400。
	wrongRev := `{"expected_revision":3,"amount_millis":1000,"payee_snapshot":{"payee_name":"A","account":"1","unit":"millis"},"risk_evidence":{"reference":"r","summary":"s","approved_revision":4}}`
	require.Equal(t, http.StatusBadRequest, post(wrongRev).Code, "错 revision 必须拒绝")
}
