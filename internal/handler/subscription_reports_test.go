// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// subscription_reports_test.go 是订阅运营报表端点的路由层用例（任务 spec
// `subscription-reports` §8 的 F2/F7 证据）：
//
//	GET /api/admin/subscription-reports?from=&to=
//
// 钉四类形状（业务口径在 internal/service 与 internal/repository 的用例里）：
//
//  1. **窗口门的线缆形状**：跨度超上限 ⇒ **手写 400**，错误体逐字节等于
//     `{"error":"subscription report window exceeds max days","max_days":N}`（本仓
//     唯一的手写 400，spec §4.2 批准；`max_days` 让前端收敛选择器）；
//     `to <= from` 走通用 `ErrorResponse`（无 max_days）；非法 RFC3339 由生成路由的
//     绑定层 400。
//  2. **窗口缺省**：不带参数时 `to = now`、`from = to − min(30d, max_days)`，上限来自
//     运行时设置（K17 先例：不写死天数）。
//  3. **契约字段形状**：金额单位 → USD 只在本层发生；数组字段恒为数组（空数据 = `[]`，
//     不是 null）；`as_of`/`window`/`disclaimer` 齐备。
//  4. **管理端点不因 `subscription.enabled=false` 返回 404**（契约：运营保留能力；
//     前端隐藏入口不等于端点消失）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/settingssnap"
)

// subReportFakeStore 报表读面替身：覆盖 fakeStore 的缺省空事实，并记录服务层
// 传下来的窗口（「窗口只在服务层裁定」的断言面）。
type subReportFakeStore struct {
	*fakeStore
	facts   *repository.SubscriptionReportFacts
	err     error
	windows [][2]time.Time
}

func (s *subReportFakeStore) SubscriptionReportFacts(_ context.Context, from, to time.Time) (*repository.SubscriptionReportFacts, error) {
	s.windows = append(s.windows, [2]time.Time{from, to})
	if s.err != nil {
		return nil, s.err
	}
	if s.facts == nil {
		return &repository.SubscriptionReportFacts{}, nil
	}
	cp := *s.facts
	return &cp, nil
}

// subReportHarness 报表端点的接线（真生成路由 + 真 service + 注入的设置快照）。
type subReportHarness struct {
	store *subReportFakeStore
	api   *AdminAPI
}

// newSubReportHarness 建报表端点 harness；maxDays > 0 时把 `subscription.report_max_days`
// 写进设置快照（证明上限来自运行时配置，不是服务层常量）。
func newSubReportHarness(t *testing.T, facts *repository.SubscriptionReportFacts, maxDays int64) *subReportHarness {
	t.Helper()
	ctx := context.Background()
	base := newFakeStore()
	// 管理端点不受订阅总开关约束：显式置 false（缺省也是 false），让 F7 的
	// 「feature=false 不 404」成为**断言**而不是默认值的巧合。
	_, err := base.SetSetting(ctx, domain.SettingSubscriptionEnabled, domain.SettingTypeSwitch, "false")
	require.NoError(t, err)
	if maxDays > 0 {
		_, err = base.SetSetting(ctx, domain.SettingSubscriptionReportMaxDays,
			domain.SettingTypeNumber, itoa(maxDays))
		require.NoError(t, err)
	}
	snap := settingssnap.New(base, nil)
	require.NoError(t, snap.Load(ctx))
	store := &subReportFakeStore{fakeStore: base, facts: facts}
	svc := service.New(service.Deps{
		Store: store, Scheduler: fakeSched{}, Invalidate: service.NopInvalidator{},
		Auth: &fakeKeys{}, EmailCodeStore: store, SettingsSnapshot: snap,
	})
	return &subReportHarness{store: store, api: New(svc)}
}

// do 打一条路由（无 adminAuth——鉴权组归 internal/server，本层不重复测）。
func (h *subReportHarness) do(method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	h.api.Router().ServeHTTP(rec, req)
	return rec
}

// subReportFixture 一份覆盖六段的报表事实（金额用**单位**，金额换算断言在 handler 侧）。
func subReportFixture() *repository.SubscriptionReportFacts {
	const u = domain.MoneyUnitsPerUSD
	return &repository.SubscriptionReportFacts{
		CashFlow: []repository.SubscriptionReportCashFlowDay{
			{Day: "2026-12-01", Amount: 10 * u},
			{Day: "2026-12-02", Amount: 5 * u},
		},
		MRR: []repository.SubscriptionReportMRRRow{
			{PlanID: 1, Name: "pro", PeriodKind: domain.PeriodKindMonths, PeriodCount: 1,
				Price: 10 * u, Active: 2},
		},
		PlanDistribution: []repository.SubscriptionReportPlanRow{
			{PlanID: 1, Name: "pro", Cycles: 3, Granted: 30 * u},
			{PlanID: 2, Name: "", Cycles: 1, Granted: 5 * u},
		},
		CreditUsage: []repository.SubscriptionReportCreditRow{
			{PlanID: 1, Name: "pro", Granted: 100 * u, Unused: 20 * u},
		},
		CloseReasons: []repository.SubscriptionReportCloseReasonRow{
			{Reason: "expire", Unused: 1 * u},
			{Reason: "revoke", Unused: 2 * u},
			{Reason: "upgrade", Unused: 3 * u, CreditDiscount: 4 * u, Charged: 5 * u, Granted: 6 * u},
		},
		StatusCounts: []repository.SubscriptionReportStatusRow{
			{Status: "active", Count: 3},
			{Status: "grace", Count: 2},
			{Status: "pending", Count: 1},
			{Status: "canceled", Count: 4},
		},
		Terminated:  2,
		OpeningBase: 8,
	}
}

// TestSubscriptionReportHTTP 端点的契约形状（200 + 金额换算 + 数组恒非 null）。
func TestSubscriptionReportHTTP(t *testing.T) {
	const u = domain.MoneyUnitsPerUSD
	h := newSubReportHarness(t, subReportFixture(), 0)
	rec := h.do(http.MethodGet, "/api/admin/subscription-reports")
	require.Equal(t, http.StatusOK, rec.Code, "管理端点不受 subscription.enabled=false 约束（spec §4.2/F7）: %s", rec.Body.String())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	var body struct {
		Window struct {
			From    time.Time `json:"from"`
			To      time.Time `json:"to"`
			MaxDays int       `json:"max_days"`
		} `json:"window"`
		AsOf     time.Time `json:"as_of"`
		CashFlow struct {
			TotalUsd float64 `json:"total_usd"`
			Buckets  []struct {
				Date      string  `json:"date"`
				AmountUsd float64 `json:"amount_usd"`
			} `json:"buckets"`
		} `json:"cash_flow"`
		Mrr struct {
			TotalUsd float64 `json:"total_usd"`
			Plans    []struct {
				PlanId int64   `json:"plan_id"`
				Name   string  `json:"name"`
				MrrUsd float64 `json:"mrr_usd"`
				Active int64   `json:"active"`
			} `json:"plans"`
		} `json:"mrr"`
		PlanDistribution []struct {
			PlanId     int64   `json:"plan_id"`
			Name       string  `json:"name"`
			Cycles     int64   `json:"cycles"`
			GrantedUsd float64 `json:"granted_usd"`
		} `json:"plan_distribution"`
		CreditUsage struct {
			GrantedUsd float64 `json:"granted_usd"`
			UsedUsd    float64 `json:"used_usd"`
			RatioBp    int     `json:"ratio_bp"`
			Plans      []struct {
				PlanId  int64  `json:"plan_id"`
				Name    string `json:"name"`
				RatioBp int    `json:"ratio_bp"`
			} `json:"plans"`
		} `json:"credit_usage"`
		CloseReasons struct {
			Expire struct {
				UnusedUsd float64 `json:"unused_usd"`
			} `json:"expire"`
			Revoke struct {
				UnusedUsd float64 `json:"unused_usd"`
			} `json:"revoke"`
			Upgrade struct {
				UnusedUsd         float64 `json:"unused_usd"`
				CreditDiscountUsd float64 `json:"credit_discount_usd"`
				ChargedUsd        float64 `json:"charged_usd"`
				GrantedUsd        float64 `json:"granted_usd"`
			} `json:"upgrade"`
		} `json:"close_reasons"`
		Lifecycle struct {
			Active      int64 `json:"active"`
			Grace       int64 `json:"grace"`
			Pending     int64 `json:"pending"`
			Canceled    int64 `json:"canceled"`
			Terminated  int64 `json:"terminated"`
			OpeningBase int64 `json:"opening_base"`
			ChurnBp     int   `json:"churn_bp"`
			Approximate bool  `json:"approximate"`
		} `json:"lifecycle"`
		Disclaimer []string `json:"disclaimer"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))

	// 金额：单位 → USD 只发生在本层。
	require.Equal(t, 15.0, body.CashFlow.TotalUsd)
	require.Len(t, body.CashFlow.Buckets, 2)
	require.Equal(t, "2026-12-01", body.CashFlow.Buckets[0].Date)
	require.Equal(t, 10.0, body.CashFlow.Buckets[0].AmountUsd)
	require.Equal(t, 240.0, body.Mrr.TotalUsd, "10 USD/月 ×2 订阅 = 240 USD（设计 §12 的 months 公式）")
	require.Len(t, body.Mrr.Plans, 1)
	require.Equal(t, "pro", body.Mrr.Plans[0].Name)
	require.Equal(t, 240.0, body.Mrr.Plans[0].MrrUsd)
	require.Len(t, body.PlanDistribution, 2)
	require.Equal(t, 30.0, body.PlanDistribution[0].GrantedUsd)
	require.Equal(t, "#2", body.PlanDistribution[1].Name, "套餐名缺失回填 #<id>（软删左连接在 repo）")
	require.Equal(t, 100.0, body.CreditUsage.GrantedUsd)
	require.Equal(t, 80.0, body.CreditUsage.UsedUsd)
	require.Equal(t, 8000, body.CreditUsage.RatioBp)
	require.Equal(t, 1.0, body.CloseReasons.Expire.UnusedUsd)
	require.Equal(t, 2.0, body.CloseReasons.Revoke.UnusedUsd)
	require.Equal(t, 3.0, body.CloseReasons.Upgrade.UnusedUsd)
	require.Equal(t, 4.0, body.CloseReasons.Upgrade.CreditDiscountUsd)
	require.Equal(t, 5.0, body.CloseReasons.Upgrade.ChargedUsd)
	require.Equal(t, 6.0, body.CloseReasons.Upgrade.GrantedUsd, "升级组 granted 与 charged 分列")
	require.Equal(t, int64(2), body.Lifecycle.Terminated)
	require.Equal(t, int64(8), body.Lifecycle.OpeningBase)
	require.Equal(t, 2500, body.Lifecycle.ChurnBp)
	require.True(t, body.Lifecycle.Approximate)
	require.Len(t, body.Disclaimer, 4)
	require.False(t, body.AsOf.IsZero(), "as_of 必须回带")
	require.Equal(t, 365, body.Window.MaxDays, "上限缺省 = 365（运行时设置）")

	// 窗口缺省：to = now，from = to − 30d。
	require.WithinDuration(t, time.Now(), body.Window.To, time.Minute)
	require.WithinDuration(t, body.Window.To.AddDate(0, 0, -30), body.Window.From, time.Minute)

	// 服务层传下去的窗口 = 响应回显的窗口。
	require.Len(t, h.store.windows, 1)
	require.Equal(t, body.Window.From, h.store.windows[0][0])
	require.Equal(t, body.Window.To, h.store.windows[0][1])

	// 数组字段恒为数组（空的数据段也不得是 null）。
	h2 := newSubReportHarness(t, nil, 0)
	empty := h2.do(http.MethodGet, "/api/admin/subscription-reports")
	require.Equal(t, http.StatusOK, empty.Code)
	require.Contains(t, empty.Body.String(), `"plan_distribution":[]`)
	require.Contains(t, empty.Body.String(), `"buckets":[]`)
	require.Contains(t, empty.Body.String(), `"plans":[]`)
	require.NotContains(t, empty.Body.String(), "null", "数组不得是 null（前端直接 .map）")
}

// TestSubscriptionReportWindowOverLimitHTTP 窗口越限的**手写 400**：字节级形状
// （spec §4.2 唯一批准的手写 400）+ 运行时上限来自设置。
func TestSubscriptionReportWindowOverLimitHTTP(t *testing.T) {
	h := newSubReportHarness(t, nil, 2)

	rec := h.do(http.MethodGet,
		"/api/admin/subscription-reports?from=2026-12-01T00:00:00Z&to=2026-12-05T00:00:00Z")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.Equal(t,
		"{\"error\":\"subscription report window exceeds max days\",\"max_days\":2}\n",
		rec.Body.String(),
		"手写 400 的字节形状是契约（前端按 max_days 收敛选择器）")

	// 上限恰好内 ⇒ 200（边界不误拒）。
	ok := h.do(http.MethodGet,
		"/api/admin/subscription-reports?from=2026-12-01T00:00:00Z&to=2026-12-03T00:00:00Z")
	require.Equal(t, http.StatusOK, ok.Code, ok.Body.String())
}

// TestSubscriptionReportWindowInvalidHTTP 非法窗口/参数：`to <= from` 走通用信封
// （**没有** max_days——那是"超限"专用字段）；非法 RFC3339 由绑定层 400。
func TestSubscriptionReportWindowInvalidHTTP(t *testing.T) {
	h := newSubReportHarness(t, nil, 365)

	equal := h.do(http.MethodGet,
		"/api/admin/subscription-reports?from=2026-12-10T00:00:00Z&to=2026-12-10T00:00:00Z")
	require.Equal(t, http.StatusBadRequest, equal.Code)
	require.Equal(t,
		"{\"error\":\"service: invalid input: subscription report window from must be strictly before to\"}\n",
		equal.Body.String())
	require.NotContains(t, equal.Body.String(), "max_days",
		"空窗口不是「超限」——不得借用 max_days 字段")

	// 非法时间值：由生成路由的绑定层拒绝（`InvalidParamFormatError` → 契约 ErrorResponse）。
	// 注意绑定层接受的**是** RFC3339 + 裸 `YYYY-MM-DD`（`oapi-codegen` 的 runtime 会
	// 回落到 date-only 布局，解析成 UTC 零点）——所以裸日期不是"非法参数"，本用例
	// 用一个真正无法解析的值。
	bad := h.do(http.MethodGet, "/api/admin/subscription-reports?from=not-a-date")
	require.Equal(t, http.StatusBadRequest, bad.Code, "非法时间值由生成路由的绑定层拒绝")
	require.Contains(t, bad.Body.String(), `"error"`)
}

// TestSubscriptionReportStoreFailureHTTP 存储失败 ⇒ 500（不静默返回半份报表）。
func TestSubscriptionReportStoreFailureHTTP(t *testing.T) {
	h := newSubReportHarness(t, nil, 0)
	h.store.err = context.DeadlineExceeded
	rec := h.do(http.MethodGet, "/api/admin/subscription-reports")
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Contains(t, rec.Body.String(), `"error"`)
}
