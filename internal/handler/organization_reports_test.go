// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// 管理面组织**报表**端点的 HTTP 用例（spec 2026-12-12-org-shared-balance §9.2 / §12-P5）：
//
//	GET /api/admin/organizations/{id}/reconciliation
//	GET /api/admin/organizations/{id}/usage?days=N&model=
//	GET /api/admin/organizations/{id}/usage/by-group?days=N
//
// 钉「路由 + query 参数搬运 + 状态码映射 + 契约字段 + K17 的 max_days 错误体」：
// 恒等式与桶读口径在 repository/service 的真库用例（金额正确性不在本层重复实现）。
// 运行时上限通过注入 `Retention: domain.Retention{Stats: 30}` 证明 service 同源上限
// 真的映射成 400 且错误体带 `max_days`（前端据此刻画选择器，禁写死天数）。

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/service"
)

// reportFakeStore 在 handler fakeStore 之上只覆盖报表三条桶读（其余接口形状与行为
// 沿用 fakeStore：组织存在性/404 走 GetOrganization）。
type reportFakeStore struct {
	*fakeStore
	facts  map[int64]*domain.OrgWalletFacts
	daily  map[int64][]domain.OrgUsageDay
	models map[int64][]domain.OrgUsageModel
	groups map[int64][]domain.OrgUsageGroup
	gdaily map[int64][]domain.OrgUsageGroupDay
}

func (s *reportFakeStore) GetOrgWalletFacts(ctx context.Context, orgID int64) (*domain.OrgWalletFacts, error) {
	if f, ok := s.facts[orgID]; ok {
		c := *f
		return &c, nil
	}
	return nil, service.ErrNotFound
}

func (s *reportFakeStore) OrgUsageByDayAndModel(ctx context.Context, orgID int64, from, to time.Time, model string) ([]domain.OrgUsageDay, []domain.OrgUsageModel, error) {
	return append([]domain.OrgUsageDay(nil), s.daily[orgID]...),
		append([]domain.OrgUsageModel(nil), s.models[orgID]...), nil
}

// OrgUsageByGroup 替身按真实读面的**有界语义（F2）**回包：groupID == 0 ⇒ 只回按组
// 聚合（daily 空）；groupID > 0 ⇒ 只回该组的日行 + 该组汇总。第三个返回值是
// **LIMIT 之前**的精确窗口总量 + 分组总数（G3：服务层不得用截断后的行相加当总额）；
// 替身不截断，但 TotalGroups 必须与 rows 一致，服务层据它算 truncated。
func (s *reportFakeStore) OrgUsageByGroup(ctx context.Context, orgID int64, from, to time.Time, groupID int64) ([]domain.OrgUsageGroupDay, []domain.OrgUsageGroup, domain.OrgUsageGroupWindow, error) {
	groups := append([]domain.OrgUsageGroup(nil), s.groups[orgID]...)
	var window domain.OrgUsageGroupWindow
	if groupID == 0 {
		for _, g := range groups {
			if err := window.Add(g.OrgUsageMeasures); err != nil {
				return nil, nil, domain.OrgUsageGroupWindow{}, err
			}
		}
		window.TotalGroups = int64(len(groups))
		return []domain.OrgUsageGroupDay{}, groups, window, nil
	}
	dayRows := make([]domain.OrgUsageGroupDay, 0, len(s.gdaily[orgID]))
	for _, row := range s.gdaily[orgID] {
		if row.GroupID == groupID {
			dayRows = append(dayRows, row)
		}
	}
	filtered := make([]domain.OrgUsageGroup, 0, 1)
	for _, g := range groups {
		if g.GroupID == groupID {
			filtered = append(filtered, g)
		}
	}
	for _, row := range dayRows {
		if err := window.Add(row.OrgUsageMeasures); err != nil {
			return nil, nil, domain.OrgUsageGroupWindow{}, err
		}
	}
	if len(dayRows) > 0 {
		window.TotalGroups = 1
	}
	return dayRows, filtered, window, nil
}

// newReportAdminRouter 报表端点的管理面路由（真生成包 + 真 service + 注入的保留期）。
func newReportAdminRouter(t *testing.T, retentionStats int) (*reportFakeStore, func(method, path string) *httptest.ResponseRecorder) {
	t.Helper()
	store := &reportFakeStore{fakeStore: newFakeStore()}
	store.mu.Lock()
	store.ensureOrgs()
	store.orgs[1] = &domain.Organization{ID: 1, Name: "report-org", Status: domain.OrgStatusActive}
	store.mu.Unlock()
	svc := service.New(service.Deps{
		Store: store, Invalidate: service.NopInvalidator{}, Auth: &fakeKeys{}, EmailCodeStore: store,
		Retention: domain.Retention{Stats: retentionStats},
	})
	adminH := New(svc)
	r := chi.NewRouter()
	r.Mount("/", adminH.Router())
	do := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	return store, do
}

func TestAdminOrgUsageOverflowHTTP(t *testing.T) {
	store, do := newReportAdminRouter(t, 30)
	day := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	store.daily = map[int64][]domain.OrgUsageDay{1: {
		{Day: day, OrgUsageMeasures: domain.OrgUsageMeasures{TotalTokens: math.MaxInt64}},
		{Day: day.AddDate(0, 0, 1), OrgUsageMeasures: domain.OrgUsageMeasures{TotalTokens: 1}},
	}}
	rec := do(http.MethodGet, "/api/admin/organizations/1/usage?days=2")
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.JSONEq(t, `{"error":"internal error"}`, rec.Body.String())
}

// TestAdminOrganizationReportsHTTP 三个报表端点：200 契约搬运 + 400 运行时上限
// （max_days 错误体）+ 404。
func TestAdminOrganizationReportsHTTP(t *testing.T) {
	store, do := newReportAdminRouter(t, 30)
	store.facts = map[int64]*domain.OrgWalletFacts{
		1: {Credits: 100, Debits: 0, WriteOffs: 0, Balance: 0, Receivables: 50, SettledCostTotal: 150},
	}
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	store.daily = map[int64][]domain.OrgUsageDay{
		1: {{Day: day, OrgUsageMeasures: domain.OrgUsageMeasures{Requests: 2, InputTokens: 10, OutputTokens: 1, TotalTokens: 11, Cost: 300}}},
	}
	store.models = map[int64][]domain.OrgUsageModel{
		1: {{Model: "gpt-5", OrgUsageMeasures: domain.OrgUsageMeasures{Requests: 2, TotalTokens: 11, Cost: 300}}},
	}
	store.groups = map[int64][]domain.OrgUsageGroup{
		1: {{GroupID: 2, OrgUsageMeasures: domain.OrgUsageMeasures{Requests: 2, TotalTokens: 11, Cost: 300}}},
	}
	store.gdaily = map[int64][]domain.OrgUsageGroupDay{
		1: {{Day: day, GroupID: 2, OrgUsageMeasures: domain.OrgUsageMeasures{Requests: 2, TotalTokens: 11, Cost: 300}}},
	}

	// ① 对账：200 + 九字段恒等式结论原样搬运（expected=150 / delta=0 / ok=true）。
	rec := do(http.MethodGet, "/api/admin/organizations/1/reconciliation")
	require.Equal(t, http.StatusOK, rec.Code, "reconciliation: %s", rec.Body.String())
	var recBody map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &recBody))
	require.ElementsMatch(t, []string{
		"credits", "debits", "write_offs", "balance", "receivables",
		"settled_cost_total", "expected", "delta", "ok",
	}, keysOf(recBody), "对账回执键集是契约")
	var recon OrganizationReconciliation
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &recon))
	require.Equal(t, int64(100), recon.Credits)
	require.Equal(t, int64(50), recon.Receivables)
	require.Equal(t, int64(150), recon.SettledCostTotal)
	require.Zero(t, recon.Delta)
	require.True(t, recon.Ok)

	// ② 用量：200 + days/from/to/汇总/逐日/按模型；契约 required 数组恒非 null。
	rec = do(http.MethodGet, "/api/admin/organizations/1/usage")
	require.Equal(t, http.StatusOK, rec.Code, "usage: %s", rec.Body.String())
	var usage OrganizationUsageReport
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &usage))
	require.Equal(t, int64(30), usage.Days, "缺省窗口 = 30（≤ 运行时上限 30）")
	require.Equal(t, int64(2), usage.Requests)
	require.Equal(t, int64(300), usage.Cost)
	require.Len(t, usage.Daily, 1)
	require.Equal(t, int64(11), usage.Daily[0].TotalTokens)
	require.Len(t, usage.Models, 1, "按模型分组恒回带")
	require.NotNil(t, usage.Groups, "groups 是 required 数组：不得 null（admin usage 回空数组）")
	require.Empty(t, usage.Groups)
	require.Zero(t, usage.GroupsTotal, "admin /usage 不请求按分组维度 ⇒ groups_total=0")
	require.False(t, usage.GroupsTruncated, "无分组列表 ⇒ 不可能截断")

	// ③ K17：days=30（等于运行时上限）⇒ 200；days=31 ⇒ 400 且错误体带 max_days。
	rec = do(http.MethodGet, "/api/admin/organizations/1/usage?days=30")
	require.Equal(t, http.StatusOK, rec.Code)
	rec = do(http.MethodGet, "/api/admin/organizations/1/usage?days=31")
	require.Equal(t, http.StatusBadRequest, rec.Code,
		"超 usage.stats_retention_days ⇒ 400（静默裁剪会让「用量变少」被误读成业务下降）：%s", rec.Body.String())
	var errBody map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errBody))
	require.Equal(t, float64(30), errBody["max_days"],
		"K17：400 错误体必须回带 max_days（前端据此收敛天数选择器，禁写死天数）：%s", rec.Body.String())

	// ③′ F6-3：`days` 与 openapi `minimum: 1` 一致——显式 0/负数 ⇒ 400（旧实现把
	// `days<=0` 当「未提供」静默取缺省窗口，契约与实现分叉）。缺省（不带 days）仍 200。
	rec = do(http.MethodGet, "/api/admin/organizations/1/usage")
	require.Equal(t, http.StatusOK, rec.Code, "缺省 days ⇒ 200（默认窗口）")
	for _, invalid := range []string{"0", "-5"} {
		rec = do(http.MethodGet, "/api/admin/organizations/1/usage?days="+invalid)
		require.Equal(t, http.StatusBadRequest, rec.Code,
			"days=%s 必须 400（openapi minimum: 1，不静默取缺省）：%s", invalid, rec.Body.String())
	}

	// ④ by-group（**有界读面 F2**）：默认模式只回按组窗口汇总（daily 恒空）；
	// `?group_id=` 才回该组逐日序列（group_id 由 query 透传到 service/仓储）。
	rec = do(http.MethodGet, "/api/admin/organizations/1/usage/by-group?days=7")
	require.Equal(t, http.StatusOK, rec.Code, "by-group: %s", rec.Body.String())
	var grp OrganizationUsageGroupReport
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &grp))
	require.Equal(t, int64(7), grp.Days)
	require.Zero(t, grp.GroupId, "默认模式 group_id = 0（未请求按天序列）")
	require.NotNil(t, grp.Daily, "daily 是 required 数组：不得 null（默认模式回空数组）")
	require.Empty(t, grp.Daily, "F2：默认模式不得返回天×组全交叉")
	require.Len(t, grp.Groups, 1)
	require.Equal(t, int64(2), grp.Groups[0].GroupId)
	require.Equal(t, int64(300), grp.Cost)
	require.Equal(t, int64(1), grp.TotalGroups, "total_groups = LIMIT 之前的分组数（替身 1 组）")
	require.False(t, grp.Truncated, "1 组 < 100 ⇒ 未截断")

	// group_id 模式：只回该组逐日序列 + 该组一行汇总（query 参数透传被钉住）。
	rec = do(http.MethodGet, "/api/admin/organizations/1/usage/by-group?days=7&group_id=2")
	require.Equal(t, http.StatusOK, rec.Code, "by-group?group_id: %s", rec.Body.String())
	var grpOne OrganizationUsageGroupReport
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &grpOne))
	require.Equal(t, int64(2), grpOne.GroupId, "group_id 必须原样回显（query 透传）")
	require.Len(t, grpOne.Daily, 1)
	require.Equal(t, int64(2), grpOne.Daily[0].GroupId)
	require.Len(t, grpOne.Groups, 1, "group_id 模式只回该组一行汇总")
	require.Equal(t, int64(300), grpOne.Cost)
	// 显式 group_id = 0 / 负数 ⇒ 400（与 openapi `minimum: 1` 一致；0 只是响应哨兵）。
	for _, invalid := range []string{"0", "-1"} {
		rec = do(http.MethodGet, "/api/admin/organizations/1/usage/by-group?days=7&group_id="+invalid)
		require.Equal(t, http.StatusBadRequest, rec.Code,
			"显式 group_id=%s 必须 400（openapi minimum: 1）：%s", invalid, rec.Body.String())
	}

	// ⑤ 组织缺失 ⇒ 404（organizationLive 在 service 层）。
	rec = do(http.MethodGet, "/api/admin/organizations/999/reconciliation")
	require.Equal(t, http.StatusNotFound, rec.Code)
	rec = do(http.MethodGet, "/api/admin/organizations/999/usage")
	require.Equal(t, http.StatusNotFound, rec.Code)
	rec = do(http.MethodGet, "/api/admin/organizations/999/usage/by-group")
	require.Equal(t, http.StatusNotFound, rec.Code)
}
