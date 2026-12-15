// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// subscriptions_test.go 是订阅制**管理面 14 个端点**的路由层单测（spec
// `subscription-api` D2b §4.1 / §8 A2）：真实 service + fake store（D2a 的四表子面）
// + 生成的 chi 路由（不含 adminAuth——鉴权组归 internal/server，本层不重复测）。
//
// 覆盖的是「接线错了就没人发现」的形状，而不是 service 的业务语义（那在
// internal/service 的 D2a 用例里）：
//   - 每个 op 的入参映射（分页/筛选/金额 USD→单位、七字段全量替换）
//   - 错误状态映射 400/404/409/503（service 哨兵 → httpface.WriteServiceErr）
//   - `include_deleted` 缺省 true、`starts_at` 必填、`skipped ⇒ cycle null`
//   - 金额**不 clamp**：`price_usd:1e300` 必须 400（溢出成 MinInt64 → service 拒）

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/pkg/logx"
)

// subAdminHarness 订阅制管理面测试接线。
type subAdminHarness struct {
	store *fakeStore
	svc   *service.Service
	api   *AdminAPI
}

func newSubAdminHarness(t *testing.T) *subAdminHarness {
	t.Helper()
	store := newFakeStore()
	svc := service.New(service.Deps{
		Store: store, Scheduler: fakeSched{}, Invalidate: service.NopInvalidator{},
		Auth: &fakeKeys{}, EmailCodeStore: store,
	})
	return &subAdminHarness{store: store, svc: svc, api: New(svc)}
}

func (h *subAdminHarness) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.api.Router().ServeHTTP(rec, req)
	return rec
}

func (h *subAdminHarness) createUser(t *testing.T, email string, balance int64) *domain.User {
	t.Helper()
	u, err := h.store.CreateUser(t.Context(), &domain.User{
		Email: email, PasswordHash: "x", Role: domain.RoleUser,
		Status: domain.UserStatusActive, Balance: balance,
	})
	require.NoError(t, err)
	return u
}

// subPlanInput 一份合法的套餐入参（days/30、enabled、grace 3）。
func subPlanInput(name string, priceUSD, allowanceUSD float64) SubscriptionPlanInput {
	return SubscriptionPlanInput{
		Name:                name,
		Description:         new("test plan"),
		PeriodKind:          SubscriptionPlanInputPeriodKind(domain.PeriodKindDays),
		PeriodCount:         30,
		PriceUsd:            priceUSD,
		AllowanceUsd:        allowanceUSD,
		RenewAtCurrentPrice: false,
		ConcurrencyFloor:    0,
		GraceDays:           3,
		Enabled:             true,
		Sort:                0,
	}
}

func subPlanInputJSON(t *testing.T, in SubscriptionPlanInput) string {
	t.Helper()
	raw, err := json.Marshal(in)
	require.NoError(t, err)
	return string(raw)
}

func (h *subAdminHarness) createPlan(t *testing.T, in SubscriptionPlanInput) SubscriptionPlan {
	t.Helper()
	rec := h.do(t, http.MethodPost, "/api/admin/subscription-plans", subPlanInputJSON(t, in))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var plan SubscriptionPlan
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &plan))
	return plan
}

// adminSubBody POST /subscriptions 的请求体。
func adminSubBody(userID, planID int64, startsAt time.Time, autoRenew bool) string {
	body := map[string]any{
		"user_id": userID, "plan_id": planID,
		"starts_at": startsAt.UTC().Format(time.RFC3339), "auto_renew": autoRenew,
	}
	raw, _ := json.Marshal(body)
	return string(raw)
}

func (h *subAdminHarness) createSub(t *testing.T, userID, planID int64, startsAt time.Time) Subscription {
	t.Helper()
	rec := h.do(t, http.MethodPost, "/api/admin/subscriptions", adminSubBody(userID, planID, startsAt, false))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var sub Subscription
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &sub))
	return sub
}

func decodeInto[T any](t *testing.T, rec *httptest.ResponseRecorder, out *T) {
	t.Helper()
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), out), rec.Body.String())
}

// TestSubscriptionAdminPlanCRUD 套餐目录 5 个 op：201/200/204、金额 USD↔单位往返、
// `include_deleted` 缺省 true、软删后详情仍可读（存量订阅的 plan_id 仍指向它）。
func TestSubscriptionAdminPlanCRUD(t *testing.T) {
	h := newSubAdminHarness(t)

	plan := h.createPlan(t, subPlanInput("basic", 12.34, 5))
	require.Equal(t, "basic", plan.Name)
	// 金额往返：USD number（format double ⇒ float64）→ 单位 → USD。12.34 USD =
	// 12_340_000_000 单位（1e-9 USD/单位）。
	require.Equal(t, 12.34, plan.PriceUsd, "price_usd 往返（float64，不是 float32）")
	require.Equal(t, 5.0, plan.AllowanceUsd)
	require.Nil(t, plan.DeletedAt)
	row, err := h.store.GetPlan(t.Context(), plan.Id)
	require.NoError(t, err)
	require.Equal(t, int64(12_340_000_000), row.Price, "存储恒「单位」")
	require.Equal(t, int64(5_000_000_000), row.Allowance)

	// 列表
	rec := h.do(t, http.MethodGet, "/api/admin/subscription-plans", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list SubscriptionPlanList
	decodeInto(t, rec, &list)
	require.Len(t, list.Items, 1)
	require.Equal(t, int64(1), list.Total)

	// 详情 / 缺失
	rec = h.do(t, http.MethodGet, fmt.Sprintf("/api/admin/subscription-plans/%d", plan.Id), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got SubscriptionPlan
	decodeInto(t, rec, &got)
	require.Equal(t, plan.Id, got.Id)
	rec = h.do(t, http.MethodGet, "/api/admin/subscription-plans/999999", "")
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	// 改（整体替换）
	updated := subPlanInput("basic-v2", 20, 8)
	updated.Description = new("")
	rec = h.do(t, http.MethodPut, fmt.Sprintf("/api/admin/subscription-plans/%d", plan.Id),
		subPlanInputJSON(t, updated))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var after SubscriptionPlan
	decodeInto(t, rec, &after)
	require.Equal(t, "basic-v2", after.Name)
	require.Equal(t, 20.0, after.PriceUsd)

	// 名称唯一冲突 → 409（另一行占用）
	h.createPlan(t, subPlanInput("taken", 1, 1))
	rec = h.do(t, http.MethodPut, fmt.Sprintf("/api/admin/subscription-plans/%d", plan.Id),
		subPlanInputJSON(t, subPlanInput("taken", 1, 1)))
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// 软删：204 无 body；详情仍可读；include_deleted=false 时列表不含它（缺省 true 含）
	rec = h.do(t, http.MethodDelete, fmt.Sprintf("/api/admin/subscription-plans/%d", plan.Id), "")
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	require.Empty(t, rec.Body.String(), "204 必须无 body")
	rec = h.do(t, http.MethodGet, fmt.Sprintf("/api/admin/subscription-plans/%d", plan.Id), "")
	require.Equal(t, http.StatusOK, rec.Code, "软删行仍可读（存量订阅的 plan_id 指向它）")
	decodeInto(t, rec, &got)
	require.NotNil(t, got.DeletedAt)

	rec = h.do(t, http.MethodGet, "/api/admin/subscription-plans?include_deleted=false", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	decodeInto(t, rec, &list)
	require.Len(t, list.Items, 1, "只剩 taken")
	rec = h.do(t, http.MethodGet, "/api/admin/subscription-plans", "")
	decodeInto(t, rec, &list)
	require.Len(t, list.Items, 2, "include_deleted 缺省 true")

	// 缺失 id 的删除 → 404
	rec = h.do(t, http.MethodDelete, "/api/admin/subscription-plans/999999", "")
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

// TestSubscriptionAdminPlanValidation 400/409 面：金额不 clamp、周期越界、未知键、
// 下架过滤（enabled 三态）。
func TestSubscriptionAdminPlanValidation(t *testing.T) {
	h := newSubAdminHarness(t)

	// 溢出金额：1e300 USD → USDToUnits 溢出成 MinInt64 ⇒ service 的 price<0 判据 400。
	// handler 一旦自行 clamp 就会静默变成最大合法值（资损级静默），所以这条必须红。
	huge := subPlanInput("huge", 1e300, 0)
	rec := h.do(t, http.MethodPost, "/api/admin/subscription-plans", subPlanInputJSON(t, huge))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// 负价 → 400
	rec = h.do(t, http.MethodPost, "/api/admin/subscription-plans",
		subPlanInputJSON(t, subPlanInput("neg", -1, 0)))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// 上界：$10,000,000 = 1e16 单位可建；再多 1 美元 → 400
	rec = h.do(t, http.MethodPost, "/api/admin/subscription-plans",
		subPlanInputJSON(t, subPlanInput("max", 10_000_000, 0)))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	rec = h.do(t, http.MethodPost, "/api/admin/subscription-plans",
		subPlanInputJSON(t, subPlanInput("over", 10_000_001, 0)))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// 周期越界：period_count 0 / grace_days 31
	bad := subPlanInput("zero-count", 1, 1)
	bad.PeriodCount = 0
	rec = h.do(t, http.MethodPost, "/api/admin/subscription-plans", subPlanInputJSON(t, bad))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	bad = subPlanInput("bad-grace", 1, 1)
	bad.GraceDays = 31
	rec = h.do(t, http.MethodPost, "/api/admin/subscription-plans", subPlanInputJSON(t, bad))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// period_kind 词表外的值 → 400
	bad = subPlanInput("bad-kind", 1, 1)
	bad.PeriodKind = SubscriptionPlanInputPeriodKind("weeks")
	rec = h.do(t, http.MethodPost, "/api/admin/subscription-plans", subPlanInputJSON(t, bad))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// 未知键 → 400（严格解码；`enabled` 必须一起给，否则先被在场校验拦下，
	// 这条用例就不再证明 DisallowUnknownFields 了）
	rec = h.do(t, http.MethodPost, "/api/admin/subscription-plans",
		`{"name":"x","price_usd":1,"enabled":true,"nope":1}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// `enabled` **键缺席** ⇒ 400：bool 的缺席与显式 false 解码后无法区分，零值语义会
	// 把一个"要上架"的套餐静默建成下架（用户面目录里看不见）。schema 的 required
	// 不是运行时校验，所以这里显式判原始 JSON 的键。
	withoutEnabled := fmt.Sprintf(`{"name":"no-enabled","period_kind":"days","period_count":30,` +
		`"price_usd":1,"allowance_usd":0,"renew_at_current_price":false,` +
		`"concurrency_floor":0,"grace_days":3,"sort":0}`)
	rec = h.do(t, http.MethodPost, "/api/admin/subscription-plans", withoutEnabled)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "enabled is required")

	// 显式 false 是合法意图（先建后上架）⇒ 201，且行是下架状态
	hidden := subPlanInput("explicit-off", 1, 0)
	hidden.Enabled = false
	rec = h.do(t, http.MethodPost, "/api/admin/subscription-plans", subPlanInputJSON(t, hidden))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var offPlan SubscriptionPlan
	decodeInto(t, rec, &offPlan)
	require.False(t, offPlan.Enabled)

	// PUT 走同一个解码辅助：键缺席同样 400（整体替换也不许"漏一个字段就静默下架"）
	rec = h.do(t, http.MethodPut, fmt.Sprintf("/api/admin/subscription-plans/%d", offPlan.Id),
		withoutEnabled)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "enabled is required")

	// 显式 `null` 与键缺席**同罪**：`json.Unmarshal(null, &bool)` 静默置零 ⇒ 不判就会
	// 201 建出**下架**套餐——正是这条校验要消灭的静默语义（写面契约里 `null` 不是
	// "给 false"的意思，是"没给"）。
	nullEnabled := `{"name":"null-enabled","period_kind":"days","period_count":30,` +
		`"price_usd":1,"allowance_usd":0,"renew_at_current_price":false,` +
		`"concurrency_floor":0,"grace_days":3,"sort":0,"enabled":null}`
	rec = h.do(t, http.MethodPost, "/api/admin/subscription-plans", nullEnabled)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "enabled is required")
	rec = h.do(t, http.MethodPut, fmt.Sprintf("/api/admin/subscription-plans/%d", offPlan.Id),
		nullEnabled)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "enabled is required")

	// 整体 `null`（不是一个 JSON 对象）⇒ 400：`json.Unmarshal(null, &struct)` 是 no-op，
	// 不判就会当成"全零值入参"静默建出下架套餐。**每个** required 键都不存在 ⇒ 报的是
	// 键清单里的第一个（`name`），而不是 `enabled`——文案随清单走，判据不变。
	rec = h.do(t, http.MethodPost, "/api/admin/subscription-plans", "null")
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "name is required")

	// 分页参数非法 → 400（pageToQuery：page_size 上限 1000）
	rec = h.do(t, http.MethodGet, "/api/admin/subscription-plans?page_size=1001", "")
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// enabled 三态过滤（独立 harness：上面的用例已经建了多个 enabled 套餐）
	fresh := newSubAdminHarness(t)
	on := fresh.createPlan(t, subPlanInput("on", 1, 1))
	off := subPlanInput("off", 1, 1)
	off.Enabled = false
	fresh.createPlan(t, off)
	var list SubscriptionPlanList
	rec = fresh.do(t, http.MethodGet, "/api/admin/subscription-plans?enabled=true", "")
	require.Equal(t, http.StatusOK, rec.Code)
	decodeInto(t, rec, &list)
	require.Len(t, list.Items, 1)
	require.Equal(t, on.Id, list.Items[0].Id)
	rec = fresh.do(t, http.MethodGet, "/api/admin/subscription-plans?enabled=false", "")
	decodeInto(t, rec, &list)
	require.Len(t, list.Items, 1, "enabled=false 只返回下架行")
	require.Equal(t, "off", list.Items[0].Name)
}

// TestSubscriptionAdminPlanListQueryMapping GET /subscription-plans 的四个筛选/分页轴
// **原样下传**（谓词归仓储，D2a 的 PG 用例钉；这里只验搬运——尤其 `search`，
// 它此前只有「不传」的路径被覆盖，`?search=` 到 `PlanListQuery.Name` 的映射没有证据）。
func TestSubscriptionAdminPlanListQueryMapping(t *testing.T) {
	h := newSubAdminHarness(t)
	h.createPlan(t, subPlanInput("alpha", 1, 1))

	rec := h.do(t, http.MethodGet,
		"/api/admin/subscription-plans?search=alp&enabled=true&include_deleted=false&page=3&page_size=7", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotEmpty(t, h.store.planListQueries)
	last := h.store.planListQueries[len(h.store.planListQueries)-1]
	require.Equal(t, "alp", last.Name, "search → PlanListQuery.Name")
	require.NotNil(t, last.Enabled)
	require.True(t, *last.Enabled)
	require.False(t, last.IncludeDeleted, "显式 false 原样下传")
	require.Equal(t, 7, last.Limit)
	require.Equal(t, 14, last.Offset, "page=3 & page_size=7 ⇒ offset 14")

	// 缺省：include_deleted=true（管理面要能排错/审计软删行）、enabled 三态的中态（nil）
	rec = h.do(t, http.MethodGet, "/api/admin/subscription-plans", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	last = h.store.planListQueries[len(h.store.planListQueries)-1]
	require.True(t, last.IncludeDeleted, "include_deleted 缺省 true")
	require.Nil(t, last.Enabled, "不传 enabled ⇒ 不过滤")
	require.Empty(t, last.Name)
	require.Equal(t, 20, last.Limit)
	require.Equal(t, 0, last.Offset)
}

// TestSubscriptionAdminCreateSubscriptions POST /subscriptions：201、starts_at 必填
// （不得默认 now）、排期到将来 ⇒ pending、未知套餐 ⇒ 404、用户缺失 ⇒ 400。
func TestSubscriptionAdminCreateSubscriptions(t *testing.T) {
	h := newSubAdminHarness(t)
	plan := h.createPlan(t, subPlanInput("basic", 10, 10))
	u := h.createUser(t, "sub@example.com", 0)
	now := time.Now().UTC()

	// 立即开通 ⇒ active + 首期已发放
	sub := h.createSub(t, u.ID, plan.Id, now.Add(-time.Minute))
	require.Equal(t, SubscriptionStatus(domain.SubscriptionStatusActive), sub.Status)
	require.Equal(t, u.ID, sub.UserId)
	require.Equal(t, 10.0, sub.PriceUsd)
	require.Equal(t, 10.0, sub.AllowanceUsd)
	require.Equal(t, string(domain.SubscriptionSourceAdmin), string(sub.Source), "后台开通 = source admin")

	// starts_at 缺省 ⇒ 400（不默认 now）
	rec := h.do(t, http.MethodPost, "/api/admin/subscriptions",
		fmt.Sprintf(`{"user_id":%d,"plan_id":%d}`, u.ID, plan.Id))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "starts_at")

	// starts_at 非法 ⇒ 400（严格解码）
	rec = h.do(t, http.MethodPost, "/api/admin/subscriptions",
		fmt.Sprintf(`{"user_id":%d,"plan_id":%d,"starts_at":"not-a-time"}`, u.ID, plan.Id))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// 排期到将来 ⇒ pending（另一用户，避免一人一活跃）
	u2 := h.createUser(t, "later@example.com", 0)
	scheduled := h.createSub(t, u2.ID, plan.Id, now.Add(24*time.Hour))
	require.Equal(t, SubscriptionStatus(domain.SubscriptionStatusPending), scheduled.Status)

	// 未知套餐 ⇒ 404；用户缺失 ⇒ 400
	u3 := h.createUser(t, "u3@example.com", 0)
	rec = h.do(t, http.MethodPost, "/api/admin/subscriptions", adminSubBody(u3.ID, 999999, now, false))
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	rec = h.do(t, http.MethodPost, "/api/admin/subscriptions", adminSubBody(0, plan.Id, now, false))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

// TestSubscriptionAdminListSubscriptions GET /subscriptions：用户/状态过滤、时间窗
// 参数原样下传、「无 plan_id 谓词」的契约（多一条筛选会让 handler 传一个 service
// 不认识的字段）、分页非法值 400。
func TestSubscriptionAdminListSubscriptions(t *testing.T) {
	h := newSubAdminHarness(t)
	plan := h.createPlan(t, subPlanInput("basic", 10, 10))
	u1 := h.createUser(t, "l1@example.com", 0)
	u2 := h.createUser(t, "l2@example.com", 0)
	now := time.Now().UTC()
	active := h.createSub(t, u1.ID, plan.Id, now.Add(-time.Minute))
	scheduled := h.createSub(t, u2.ID, plan.Id, now.Add(24*time.Hour))

	type listResp struct {
		Items []Subscription `json:"items"`
		Total int64          `json:"total"`
	}
	rec := h.do(t, http.MethodGet, "/api/admin/subscriptions", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var all listResp
	decodeInto(t, rec, &all)
	require.Equal(t, int64(2), all.Total)
	require.Equal(t, scheduled.Id, all.Items[0].Id, "新行在前（id 降序）")

	rec = h.do(t, http.MethodGet, fmt.Sprintf("/api/admin/subscriptions?user_id=%d", u1.ID), "")
	decodeInto(t, rec, &all)
	require.Equal(t, int64(1), all.Total)
	require.Equal(t, active.Id, all.Items[0].Id)

	rec = h.do(t, http.MethodGet, "/api/admin/subscriptions?status=active", "")
	decodeInto(t, rec, &all)
	require.Equal(t, int64(1), all.Total)
	rec = h.do(t, http.MethodGet, "/api/admin/subscriptions?status=pending", "")
	decodeInto(t, rec, &all)
	require.Equal(t, int64(1), all.Total)
	require.Equal(t, scheduled.Id, all.Items[0].Id)

	// 未知状态值 ⇒ 400（词表校验在 service，handler 不复制词表）
	rec = h.do(t, http.MethodGet, "/api/admin/subscriptions?status=frozen", "")
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// 时间窗与分页原样下传（谓词归仓储，D2a 的 PG 用例钉；这里只验不丢参数）
	from := now.Add(-24 * time.Hour).UTC().Format(time.RFC3339)
	to := now.UTC().Format(time.RFC3339)
	rec = h.do(t, http.MethodGet,
		"/api/admin/subscriptions?page=2&page_size=5&created_from="+from+"&created_to="+to, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotEmpty(t, h.store.subListQueries)
	last := h.store.subListQueries[len(h.store.subListQueries)-1]
	require.Equal(t, 5, last.Limit)
	require.Equal(t, 5, last.Offset, "page=2 & page_size=5 ⇒ offset 5")
	require.NotNil(t, last.CreatedFrom)
	require.NotNil(t, last.CreatedTo)
	require.Equal(t, from, last.CreatedFrom.UTC().Format(time.RFC3339))
	require.Equal(t, to, last.CreatedTo.UTC().Format(time.RFC3339))
	require.Zero(t, last.UserID, "不传 user_id ⇒ 0 = 全部")

	rec = h.do(t, http.MethodGet, "/api/admin/subscriptions?page_size=0", "")
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

// TestSubscriptionAdminSubscriptionDetail GET /subscriptions/{id}：plan/cycles/events/
// grant 全在；无未收口周期时 `grant` 是 **null 键**（不是省略）；缺失 ⇒ 404。
func TestSubscriptionAdminSubscriptionDetail(t *testing.T) {
	h := newSubAdminHarness(t)
	plan := h.createPlan(t, subPlanInput("basic", 10, 10))
	u := h.createUser(t, "detail@example.com", 0)
	now := time.Now().UTC()
	sub := h.createSub(t, u.ID, plan.Id, now.Add(-time.Minute))

	rec := h.do(t, http.MethodGet, fmt.Sprintf("/api/admin/subscriptions/%d", sub.Id), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail SubscriptionDetail
	decodeInto(t, rec, &detail)
	require.Equal(t, sub.Id, detail.Subscription.Id)
	require.NotNil(t, detail.Plan)
	require.Equal(t, plan.Id, detail.Plan.Id)
	require.Len(t, detail.Cycles, 1)
	require.Equal(t, 0, detail.Cycles[0].CycleIndex)
	require.Equal(t, 10.0, detail.Cycles[0].GrantedAmountUsd)
	require.NotNil(t, detail.Grant, "当前未收口周期的授信")
	require.Equal(t, 10.0, detail.Grant.AmountUsd)
	require.NotEmpty(t, detail.Events)
	actions := make([]string, 0, len(detail.Events))
	for _, e := range detail.Events {
		actions = append(actions, e.Action)
	}
	require.Contains(t, actions, domain.SubscriptionEventAdminGrantNoOrder)

	// 排期到将来（pending、无周期行）⇒ cycles 空、grant 为 null 键
	u2 := h.createUser(t, "detail2@example.com", 0)
	scheduled := h.createSub(t, u2.ID, plan.Id, now.Add(24*time.Hour))
	rec = h.do(t, http.MethodGet, fmt.Sprintf("/api/admin/subscriptions/%d", scheduled.Id), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"grant":null`, "可空字段输出 null，不省略键")
	require.Contains(t, rec.Body.String(), `"plan":{`, "plan 非 null（软删/缺失才是 null）")
	decodeInto(t, rec, &detail)
	require.Empty(t, detail.Cycles)
	require.Nil(t, detail.Grant)

	// 缺失 ⇒ 404
	rec = h.do(t, http.MethodGet, "/api/admin/subscriptions/999999", "")
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

// TestSubscriptionAdminPatchSubscription PATCH /subscriptions/{id}：七字段全量替换
// （缺席即零值 ⇒ 缺 period_kind 直接 400）、金额 USD→单位、缺失 ⇒ 404。
func TestSubscriptionAdminPatchSubscription(t *testing.T) {
	h := newSubAdminHarness(t)
	plan := h.createPlan(t, subPlanInput("basic", 10, 10))
	u := h.createUser(t, "patch@example.com", 0)
	sub := h.createSub(t, u.ID, plan.Id, time.Now().UTC().Add(-time.Minute))

	body := `{"period_kind":"months","period_count":3,"price_usd":30,"allowance_usd":25,` +
		`"group_id":null,"concurrency_floor":4,"grace_days":7}`
	rec := h.do(t, http.MethodPatch, fmt.Sprintf("/api/admin/subscriptions/%d", sub.Id), body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var updated Subscription
	decodeInto(t, rec, &updated)
	require.Equal(t, "months", string(updated.PeriodKind))
	require.Equal(t, 3, updated.PeriodCount)
	require.Equal(t, 30.0, updated.PriceUsd)
	require.Equal(t, 25.0, updated.AllowanceUsd)
	require.Equal(t, 4, updated.ConcurrencyFloor)
	require.Equal(t, 7, updated.GraceDays)
	require.Nil(t, updated.GroupId)

	// 全量替换语义：缺字段 ⇒ 零值 ⇒ service 400（period_kind "" 不在词表）
	rec = h.do(t, http.MethodPatch, fmt.Sprintf("/api/admin/subscriptions/%d", sub.Id), `{}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// 越界 ⇒ 400（grace_days 31）
	rec = h.do(t, http.MethodPatch, fmt.Sprintf("/api/admin/subscriptions/%d", sub.Id),
		`{"period_kind":"days","period_count":30,"price_usd":1,"allowance_usd":1,"group_id":null,"concurrency_floor":0,"grace_days":31}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// 缺失 ⇒ 404
	rec = h.do(t, http.MethodPatch, "/api/admin/subscriptions/999999",
		`{"period_kind":"days","period_count":30,"price_usd":1,"allowance_usd":1,"group_id":null,"concurrency_floor":0,"grace_days":0}`)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

// TestSubscriptionAdminPatchCycle PATCH /subscriptions/{id}/cycles/{n}：改本期额度
// （不动条款）、槽号不匹配 ⇒ 409、负额 ⇒ 400、缺失 ⇒ 404。
func TestSubscriptionAdminPatchCycle(t *testing.T) {
	h := newSubAdminHarness(t)
	plan := h.createPlan(t, subPlanInput("basic", 10, 10))
	u := h.createUser(t, "cycle@example.com", 0)
	sub := h.createSub(t, u.ID, plan.Id, time.Now().UTC().Add(-time.Minute))

	rec := h.do(t, http.MethodPatch,
		fmt.Sprintf("/api/admin/subscriptions/%d/cycles/0", sub.Id), `{"granted_amount_usd":1.5}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var cycle SubscriptionCycle
	decodeInto(t, rec, &cycle)
	require.Equal(t, 1.5, cycle.GrantedAmountUsd)
	require.Equal(t, sub.Id, cycle.SubscriptionId)

	// 槽号不匹配（只有 0 号未收口）⇒ 409
	rec = h.do(t, http.MethodPatch,
		fmt.Sprintf("/api/admin/subscriptions/%d/cycles/3", sub.Id), `{"granted_amount_usd":1}`)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// 负额 ⇒ 400
	rec = h.do(t, http.MethodPatch,
		fmt.Sprintf("/api/admin/subscriptions/%d/cycles/0", sub.Id), `{"granted_amount_usd":-1}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// `granted_amount_usd` **键缺席** ⇒ 400（不能静默清零本期授信：缺席与显式 0 在
	// 解码后同形，而"改成本 0"会让用户下一次请求就花不出去，却回 200 像成功了）
	rec = h.do(t, http.MethodPatch, fmt.Sprintf("/api/admin/subscriptions/%d/cycles/0", sub.Id), `{}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "granted_amount_usd is required")

	// 显式 `null` 与键缺席**同罪**：`json.Unmarshal(null, &number)` 静默置零 ⇒ 不判就会
	// 200 把本期授信清零（正是这条校验要消灭的静默语义）。断言必须看到后果：400 之后
	// 本期授信仍是上一次写进去的 1.5（不是 0）。
	rec = h.do(t, http.MethodPatch,
		fmt.Sprintf("/api/admin/subscriptions/%d/cycles/0", sub.Id), `{"granted_amount_usd":null}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "granted_amount_usd is required")
	rec = h.do(t, http.MethodGet, fmt.Sprintf("/api/admin/subscriptions/%d", sub.Id), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var afterNull SubscriptionDetail
	decodeInto(t, rec, &afterNull)
	require.NotNil(t, afterNull.Grant)
	require.Equal(t, 1.5, afterNull.Grant.AmountUsd, "400 之后本期授信未被清零")

	// 整体 `null` ⇒ 400（不是"空 body 的合法默认"）
	rec = h.do(t, http.MethodPatch,
		fmt.Sprintf("/api/admin/subscriptions/%d/cycles/0", sub.Id), "null")
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "granted_amount_usd is required")

	// 负槽号 ⇒ 400（槽号从 0 起；交给 service 只会得到一条误导性的 409
	// "这一格没有未收口周期"——那是冲突，不是"参数非法"）
	rec = h.do(t, http.MethodPatch,
		fmt.Sprintf("/api/admin/subscriptions/%d/cycles/-1", sub.Id), `{"granted_amount_usd":1}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "invalid cycle index")

	// 显式 0 仍是合法意图（这一期不给授信）⇒ 200
	rec = h.do(t, http.MethodPatch,
		fmt.Sprintf("/api/admin/subscriptions/%d/cycles/0", sub.Id), `{"granted_amount_usd":0}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	decodeInto(t, rec, &cycle)
	require.Zero(t, cycle.GrantedAmountUsd)

	// 缺失订阅 ⇒ 404
	rec = h.do(t, http.MethodPatch, "/api/admin/subscriptions/999999/cycles/0",
		`{"granted_amount_usd":1}`)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

// TestSubscriptionAdminGrant POST /subscriptions/{id}/grant 的三个结局：
// already（期内且该槽已发放）/ skipped（整期已过 ⇒ cycle 为 null）/ 409（期内但没有
// 与 period_end 对齐的周期行）。
func TestSubscriptionAdminGrant(t *testing.T) {
	h := newSubAdminHarness(t)
	plan := h.createPlan(t, subPlanInput("basic", 10, 10))
	now := time.Now().UTC()

	// already：刚发放过的首期（period_end 在将来且已有同 period_end 的周期行）
	u1 := h.createUser(t, "grant-already@example.com", 0)
	sub := h.createSub(t, u1.ID, plan.Id, now.Add(-time.Minute))
	rec := h.do(t, http.MethodPost, fmt.Sprintf("/api/admin/subscriptions/%d/grant", sub.Id), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp PostSubscriptionGrantResponse
	decodeInto(t, rec, &resp)
	require.Equal(t, PostSubscriptionGrantResponseOutcome(service.IssueOutcomeAlready), resp.Outcome)
	require.NotNil(t, resp.Cycle, "already 也回读该槽的周期行")
	require.Equal(t, 0, resp.Cycle.CycleIndex)

	// skipped：1 天周期、锚点在 10 天前 ⇒ 首期整期已过，补发不产生周期行
	tiny := subPlanInput("tiny", 1, 1)
	tiny.PeriodKind = SubscriptionPlanInputPeriodKind(domain.PeriodKindDays)
	tiny.PeriodCount = 1
	tinyPlan := h.createPlan(t, tiny)
	u2 := h.createUser(t, "grant-skip@example.com", 0)
	old := h.createSub(t, u2.ID, tinyPlan.Id, now.Add(-10*24*time.Hour))
	rec = h.do(t, http.MethodPost, fmt.Sprintf("/api/admin/subscriptions/%d/grant", old.Id), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	decodeInto(t, rec, &resp)
	require.Equal(t, PostSubscriptionGrantResponseOutcome(service.IssueOutcomeSkipped), resp.Outcome)
	require.Nil(t, resp.Cycle, "skipped ⇒ cycle null")
	require.Contains(t, rec.Body.String(), `"cycle":null`)

	// issued：把时间真值挪到「上一期已结束、下一期还没到点」——补发真的建一行。
	// 这是三个结局里唯一会**发钱**的分支（此前只有 service 层用例覆盖）。
	u4 := h.createUser(t, "grant-issued@example.com", 0)
	live := h.createSub(t, u4.ID, plan.Id, now.Add(-time.Minute))
	require.NoError(t, h.store.WithTx(t.Context(), func(tx repository.TxStore) error {
		// 首期已发（有周期行 ⇒ 下一槽号 = 1），但时间真值退回到一小时前结束的那一格。
		return tx.UpdateSubscriptionActivation(t.Context(), live.Id,
			now.Add(-31*24*time.Hour), now.Add(-time.Hour), domain.SubscriptionStatusActive)
	}))
	rec = h.do(t, http.MethodPost, fmt.Sprintf("/api/admin/subscriptions/%d/grant", live.Id), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	decodeInto(t, rec, &resp)
	require.Equal(t, PostSubscriptionGrantResponseOutcome(service.IssueOutcomeIssued), resp.Outcome)
	require.NotNil(t, resp.Cycle, "issued ⇒ 该槽的周期行")
	require.Equal(t, 1, resp.Cycle.CycleIndex)
	require.Positive(t, resp.Cycle.GrantedAmountUsd, "issued 必须真的发一笔授信")
	require.Less(t, resp.Cycle.GrantedAmountUsd, 10.0, "迟到只让首期变短，不吞已付时长")

	// 409：排期到将来（pending，period_end 在将来且没有周期行）
	u3 := h.createUser(t, "grant-409@example.com", 0)
	scheduled := h.createSub(t, u3.ID, plan.Id, now.Add(24*time.Hour))
	rec = h.do(t, http.MethodPost, fmt.Sprintf("/api/admin/subscriptions/%d/grant", scheduled.Id), "")
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// 缺失 ⇒ 404
	rec = h.do(t, http.MethodPost, "/api/admin/subscriptions/999999/grant", "")
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

// TestSubscriptionAdminCancelRevoke POST /{id}/cancel 与 /{id}/revoke 是同一动作的
// 两个别名（都把订阅置 canceled、都幂等：第二次不再写事件）。
func TestSubscriptionAdminCancelRevoke(t *testing.T) {
	h := newSubAdminHarness(t)
	plan := h.createPlan(t, subPlanInput("basic", 10, 10))
	now := time.Now().UTC()

	revokedEventCount := func(subID int64) int {
		rec := h.do(t, http.MethodGet, fmt.Sprintf("/api/admin/subscriptions/%d", subID), "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var detail SubscriptionDetail
		decodeInto(t, rec, &detail)
		n := 0
		for _, e := range detail.Events {
			if e.Action == domain.SubscriptionEventRevoked {
				n++
			}
		}
		return n
	}

	u1 := h.createUser(t, "cancel@example.com", 0)
	sub := h.createSub(t, u1.ID, plan.Id, now.Add(-time.Minute))
	rec := h.do(t, http.MethodPost, fmt.Sprintf("/api/admin/subscriptions/%d/cancel", sub.Id), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var canceled Subscription
	decodeInto(t, rec, &canceled)
	require.Equal(t, SubscriptionStatus(domain.SubscriptionStatusCanceled), canceled.Status)
	require.NotNil(t, canceled.CanceledAt)
	require.Equal(t, 1, revokedEventCount(sub.Id))

	// 幂等：再 cancel 一次 ⇒ 200、事件不重复
	rec = h.do(t, http.MethodPost, fmt.Sprintf("/api/admin/subscriptions/%d/cancel", sub.Id), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 1, revokedEventCount(sub.Id), "幂等：不重复写 subscription_revoked")

	// revoke 同一动作
	u2 := h.createUser(t, "revoke@example.com", 0)
	sub2 := h.createSub(t, u2.ID, plan.Id, now.Add(-time.Minute))
	rec = h.do(t, http.MethodPost, fmt.Sprintf("/api/admin/subscriptions/%d/revoke", sub2.Id), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	decodeInto(t, rec, &canceled)
	require.Equal(t, SubscriptionStatus(domain.SubscriptionStatusCanceled), canceled.Status)

	// 缺失 ⇒ 404
	rec = h.do(t, http.MethodPost, "/api/admin/subscriptions/999999/cancel", "")
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	rec = h.do(t, http.MethodPost, "/api/admin/subscriptions/999999/revoke", "")
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

// TestSubscriptionAdminChange POST /subscriptions/{id}/change：仅升级（降级 400
// downgrade_not_allowed、余额不足 400 insufficient_balance）、非 active 409、成功后
// 条款替换而时间真值不动。
func TestSubscriptionAdminChange(t *testing.T) {
	h := newSubAdminHarness(t)
	cheap := h.createPlan(t, subPlanInput("cheap", 10, 10))
	pricey := h.createPlan(t, subPlanInput("pricey", 40, 40))
	now := time.Now().UTC()

	// 降级 ⇒ 400。错误串是**冻结契约**（D3 前端按这两串区分"降级"与"余额不足"，
	// 见 `service/errors/errors.go` 的 `ErrDowngradeNotAllowed`）：断言完整串，
	// 只断子串（`"downgrade"`）会让文案被改成"no downgrade allowed"这类措辞时静默
	// 放过——那正是前端停止识别的时刻。
	u1 := h.createUser(t, "chg-down@example.com", 10_000_000_000)
	sub := h.createSub(t, u1.ID, pricey.Id, now.Add(-time.Minute))
	rec := h.do(t, http.MethodPost, fmt.Sprintf("/api/admin/subscriptions/%d/change", sub.Id),
		fmt.Sprintf(`{"target_plan_id":%d}`, cheap.Id))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "subscription downgrade is not allowed")

	// 升级但余额不足 ⇒ 400（同上：完整冻结串）
	u2 := h.createUser(t, "chg-poor@example.com", 0)
	sub2 := h.createSub(t, u2.ID, cheap.Id, now.Add(-time.Minute))
	rec = h.do(t, http.MethodPost, fmt.Sprintf("/api/admin/subscriptions/%d/change", sub2.Id),
		fmt.Sprintf(`{"target_plan_id":%d}`, pricey.Id))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "insufficient balance for subscription upgrade")

	// 余额充足 ⇒ 200：条款替换为新套餐，时间真值不变
	u3 := h.createUser(t, "chg-ok@example.com", 100*domain.MoneyUnitsPerUSD)
	sub3 := h.createSub(t, u3.ID, cheap.Id, now.Add(-time.Minute))
	rec = h.do(t, http.MethodPost, fmt.Sprintf("/api/admin/subscriptions/%d/change", sub3.Id),
		fmt.Sprintf(`{"target_plan_id":%d}`, pricey.Id))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var upgraded Subscription
	decodeInto(t, rec, &upgraded)
	require.Equal(t, pricey.Id, upgraded.PlanId)
	require.Equal(t, 40.0, upgraded.PriceUsd)
	require.Equal(t, sub3.PeriodStart, upgraded.PeriodStart, "升级不改时间真值")
	require.Equal(t, sub3.PeriodEnd, upgraded.PeriodEnd)

	// 非 active（排期到将来）⇒ 409
	u4 := h.createUser(t, "chg-pending@example.com", 100*domain.MoneyUnitsPerUSD)
	scheduled := h.createSub(t, u4.ID, cheap.Id, now.Add(24*time.Hour))
	rec = h.do(t, http.MethodPost, fmt.Sprintf("/api/admin/subscriptions/%d/change", scheduled.Id),
		fmt.Sprintf(`{"target_plan_id":%d}`, pricey.Id))
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// 目标套餐缺失 ⇒ 404；订阅缺失 ⇒ 404
	rec = h.do(t, http.MethodPost, fmt.Sprintf("/api/admin/subscriptions/%d/change", sub3.Id),
		`{"target_plan_id":999999}`)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	rec = h.do(t, http.MethodPost, "/api/admin/subscriptions/999999/change",
		fmt.Sprintf(`{"target_plan_id":%d}`, pricey.Id))
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

// TestSubscriptionAdminAllOpsImplemented 14 个 op 全实现（编译期已强制，这里用
// 路由表再钉一次「没有 501 占位」）：逐个打一条最小请求，断言不是 501。
func TestSubscriptionAdminOpsRegistered(t *testing.T) {
	h := newSubAdminHarness(t)
	for _, route := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/admin/subscription-plans", ""},
		{http.MethodPost, "/api/admin/subscription-plans", `{}`},
		{http.MethodGet, "/api/admin/subscription-plans/1", ""},
		{http.MethodPut, "/api/admin/subscription-plans/1", `{}`},
		{http.MethodDelete, "/api/admin/subscription-plans/1", ""},
		{http.MethodGet, "/api/admin/subscriptions", ""},
		{http.MethodPost, "/api/admin/subscriptions", `{}`},
		{http.MethodGet, "/api/admin/subscriptions/1", ""},
		{http.MethodPatch, "/api/admin/subscriptions/1", `{}`},
		{http.MethodPost, "/api/admin/subscriptions/1/grant", ""},
		{http.MethodPatch, "/api/admin/subscriptions/1/cycles/0", `{}`},
		{http.MethodPost, "/api/admin/subscriptions/1/cancel", ""},
		{http.MethodPost, "/api/admin/subscriptions/1/revoke", ""},
		{http.MethodPost, "/api/admin/subscriptions/1/change", `{}`},
	} {
		rec := h.do(t, route.method, route.path, route.body)
		// 404/400 都可以（条目不存在/参数非法）；唯一不能出现的是"路由没注册"
		// （chi 的 404 文本）与 Unimplemented 的 501。
		require.NotEqual(t, http.StatusNotImplemented, rec.Code, "%s %s", route.method, route.path)
		if rec.Code == http.StatusNotFound {
			require.Contains(t, rec.Body.String(), "error",
				"%s %s 的 404 必须来自 handler（JSON 信封），不是 chi 未注册", route.method, route.path)
		}
	}
}

// TestFulfilmentWarnsOnNullSlotColumns spec D2b §1.5 的第二处小修：`orders.cycle_index`/
// `segment` 为 NULL 时按 0/0 处理**并留一条 Warn**（`reason=null_slot`）。D2a 的注释
// 承诺了这件事、代码里却没有——这里用真实 service + 日志 sink 把它钉住（只靠 diff
// 复查的话，下一次重构会静默丢掉这行）。
//
// **两个 nil 各自独立**：判据是 `meta.CycleIndex == nil || meta.Segment == nil`，
// 所以「只缺一个」也必须留痕（`&&` 写错成 `||`／反之都会让其中一种"来路不明的单"
// 静默伪装成正常的首期单）。三种形状逐一断言。
//
// 走 `svc.CompleteOrder`（notify 与查单共用的履约入口，同一个行锁与分支矩阵），
// 不需要支付账户/验签：订阅单的履约不涉协议调用。
func TestFulfilmentWarnsOnNullSlotColumns(t *testing.T) {
	slot := func(n int) *int { return &n }
	for _, tc := range []struct {
		name     string
		cycle    *int
		segment  *int
		wantWarn bool
	}{
		{name: "both null", cycle: nil, segment: nil, wantWarn: true},
		{name: "only cycle_index null", cycle: nil, segment: slot(0), wantWarn: true},
		{name: "only segment null", cycle: slot(0), segment: nil, wantWarn: true},
		// 对照：两个都在场 ⇒ **不**留痕（否则这条 WARN 会变成每次都写的噪声）
		{name: "both present", cycle: slot(0), segment: slot(0), wantWarn: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "fulfil.log")
			log, err := logx.New("warn", logPath)
			require.NoError(t, err)
			// 先关 sink 再让 t.TempDir 清理（Windows 上不关闭就删不掉日志文件）。
			t.Cleanup(func() { require.NoError(t, log.Close()) })

			ctx := t.Context()
			store := newFakeStore()
			svc := service.New(service.Deps{
				Store: store, Scheduler: fakeSched{}, Invalidate: service.NopInvalidator{},
				Auth: &fakeKeys{}, EmailCodeStore: store, Log: log,
			})
			u, err := store.CreateUser(ctx, &domain.User{
				Email: "slot@example.com", PasswordHash: "x", Role: domain.RoleUser,
				Status: domain.UserStatusActive,
			})
			require.NoError(t, err)
			plan, err := svc.CreateSubscriptionPlan(ctx, subPlanInputToService("basic", 10, 10))
			require.NoError(t, err)
			sub, err := svc.CreateSubscription(ctx, service.AdminSubscriptionInput{
				UserID: u.ID, PlanID: plan.ID, StartsAt: time.Now().UTC().Add(-time.Minute),
			})
			require.NoError(t, err)

			// 手工造一张 raw 槽号形状受控的订阅单（手写/历史数据的形状）：仓储写面允许
			// `CycleIndex/Segment` 为 nil，履约时按 0/0 处理。
			var ord *domain.Order
			require.NoError(t, store.WithTx(ctx, func(tx repository.TxStore) error {
				created, createErr := tx.CreateSubscriptionOrder(ctx, &domain.Order{
					OutTradeNo: "P20260101000000ABCDEFGHJK", UserID: u.ID,
					Provider: domain.ProviderEpayV2, AccountKey: "acct_slot",
					Status: domain.OrderStatusPending, CreditMilli: plan.Price, PayMinor: 100,
					Currency: "CNY", RateMicro: 1_000_000, PayType: "alipay",
					CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour),
					Kind: domain.OrderKindSubscription, SubscriptionID: &sub.ID,
					CycleIndex: tc.cycle, Segment: tc.segment,
				})
				ord = created
				return createErr
			}))
			require.NotNil(t, ord)

			alreadyPaid, err := svc.CompleteOrder(ctx, service.CompleteInput{
				Provider: domain.ProviderEpayV2, AccountKey: "acct_slot",
				OutTradeNo: ord.OutTradeNo, TradeNo: "GW-SLOT-1", MoneyMinor: 100,
				Status: domain.NotifyStatusPaid,
			})
			require.NoError(t, err)
			require.False(t, alreadyPaid)

			require.NoError(t, log.Sync())
			raw, err := os.ReadFile(logPath)
			require.NoError(t, err)
			if tc.wantWarn {
				require.Contains(t, string(raw), "null_slot",
					"raw 槽号 NULL 必须留痕，不能静默按 0/0")
				return
			}
			require.NotContains(t, string(raw), "null_slot", "两个槽号都在场时不得写 null_slot 噪声")
		})
	}
}

// subPlanInputToService 建套餐用的 service 入参（USD → 单位在测试里自算）。
func subPlanInputToService(name string, priceUSD, allowanceUSD int64) service.SubscriptionPlanInput {
	return service.SubscriptionPlanInput{
		SubscriptionTermsInput: service.SubscriptionTermsInput{
			PeriodKind: domain.PeriodKindDays, PeriodCount: 30,
			Price: priceUSD * domain.MoneyUnitsPerUSD, Allowance: allowanceUSD * domain.MoneyUnitsPerUSD,
			GraceDays: 3,
		},
		Name: name, Description: "test plan", Enabled: true,
	}
}

// TestSubscriptionAdminInvalidPathID spec §4.4：`id` 非法（<=0 / 非数字）⇒ **400**。
// 非数字由生成路由的绑定层拒绝，`<=0` 由 handler 兜（否则会得到一条误导性的 404）。
func TestSubscriptionAdminInvalidPathID(t *testing.T) {
	h := newSubAdminHarness(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/admin/subscription-plans/0"},
		{http.MethodGet, "/api/admin/subscription-plans/-3"},
		{http.MethodGet, "/api/admin/subscription-plans/abc"},
		{http.MethodPut, "/api/admin/subscription-plans/0"},
		{http.MethodDelete, "/api/admin/subscription-plans/0"},
		{http.MethodGet, "/api/admin/subscriptions/0"},
		{http.MethodPatch, "/api/admin/subscriptions/0"},
		{http.MethodPatch, "/api/admin/subscriptions/0/cycles/0"},
		{http.MethodPost, "/api/admin/subscriptions/0/grant"},
		{http.MethodPost, "/api/admin/subscriptions/0/cancel"},
		{http.MethodPost, "/api/admin/subscriptions/0/revoke"},
		{http.MethodPost, "/api/admin/subscriptions/0/change"},
	} {
		rec := h.do(t, tc.method, tc.path, `{}`)
		require.Equal(t, http.StatusBadRequest, rec.Code, "%s %s: %s",
			tc.method, tc.path, rec.Body.String())
	}
}

// --- required 键的表驱动用例（每个写面：缺每个 required 键 ⇒ 400 且无副作用） ---

// subJSON map → JSON 体。**结构体 marshal 表达不了"键缺席"**，逐字段校验的用例必须
// 用 map 删键/置 null（`subPlanInputJSON` 是"合法请求体"的路径，两者别混）。
func subJSON(t *testing.T, body map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	return string(raw)
}

// subPlanBody 一份**合法**套餐 body 的 map 形式：10 个 required 键全在，两个可选列
// （`description`/`group_id`）也在——删键用例因此只会删到被测的那个 required 键。
func subPlanBody() map[string]any {
	return map[string]any{
		"name": "req-keys", "description": "test plan", "period_kind": "days",
		"period_count": 30, "price_usd": 1, "allowance_usd": 0,
		"renew_at_current_price": false, "concurrency_floor": 0, "grace_days": 3,
		"enabled": true, "sort": 0, "group_id": nil,
	}
}

// patchSubBody 一份合法改条款 body（七字段全量替换；`group_id: null` = 不授予组）。
func patchSubBody() map[string]any {
	return map[string]any{
		"period_kind": "months", "period_count": 3, "price_usd": 30, "allowance_usd": 25,
		"group_id": nil, "concurrency_floor": 4, "grace_days": 7,
	}
}

// assertRequiredKeys 表驱动地跑「每个 required 键**缺席**」与「显式 `null`」两态，
// 断言 400 `<key> is required` 并调用 after 验副作用（400 之后不许有任何写）。
// 两态共用一条文案是刻意的：对 required 键而言"没给"才是问题（写面契约里 `null`
// 不是"给零值"的意思）。`after` 每个用例都跑——"400 但没有写"与"400"同等重要。
func assertRequiredKeys(t *testing.T, keys []string, valid func() map[string]any,
	do func(body string) *httptest.ResponseRecorder, after func(t *testing.T, key string),
) {
	t.Helper()
	for _, key := range keys {
		mutations := []struct {
			name   string
			mutate func(map[string]any)
		}{
			{"键缺席", func(b map[string]any) { delete(b, key) }},
			{"显式 null", func(b map[string]any) { b[key] = nil }},
		}
		for _, m := range mutations {
			body := valid()
			m.mutate(body)
			rec := do(subJSON(t, body))
			require.Equal(t, http.StatusBadRequest, rec.Code,
				"%s：%s 必须 400: %s", m.name, key, rec.Body.String())
			require.Contains(t, rec.Body.String(), key+" is required", "%s：%s", m.name, key)
			after(t, key)
		}
	}
}

// planDetail 读套餐详情（400 之后"一列没改"的证据）。
func (h *subAdminHarness) planDetail(t *testing.T, id int64) SubscriptionPlan {
	t.Helper()
	rec := h.do(t, http.MethodGet, fmt.Sprintf("/api/admin/subscription-plans/%d", id), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var plan SubscriptionPlan
	decodeInto(t, rec, &plan)
	return plan
}

// planTotal 套餐总数（400 之后"没有建出来"的证据）。
func (h *subAdminHarness) planTotal(t *testing.T) int64 {
	t.Helper()
	rec := h.do(t, http.MethodGet, "/api/admin/subscription-plans", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list SubscriptionPlanList
	decodeInto(t, rec, &list)
	return list.Total
}

// subDetail 读订阅详情（400 之后"条款没改"的证据）。
func (h *subAdminHarness) subDetail(t *testing.T, id int64) Subscription {
	t.Helper()
	rec := h.do(t, http.MethodGet, fmt.Sprintf("/api/admin/subscriptions/%d", id), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail SubscriptionDetail
	decodeInto(t, rec, &detail)
	return detail.Subscription
}

// subTotal 订阅总数（400 之后"没有建出来"的证据）。
func (h *subAdminHarness) subTotal(t *testing.T) int64 {
	t.Helper()
	rec := h.do(t, http.MethodGet, "/api/admin/subscriptions", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list SubscriptionList
	decodeInto(t, rec, &list)
	return list.Total
}

// TestSubscriptionAdminPlanRequiredKeys POST/PUT 套餐的 **10 个 required 键**：逐个
// 「键缺席」与「显式 `null`」都必须 400 `<key> is required`。只断了 400 是不够的
// ——`period_count`/`price_usd` 等的零值本来就会被 service 拒，而
// `renew_at_current_price`/`sort`/`enabled` 的零值是**合法**的（正是它们需要本层拦）。
// 故每条都断言文案，并在 400 之后验副作用（POST：一个套餐都没建出来；PUT：存量套餐
// 一列没改）。
func TestSubscriptionAdminPlanRequiredKeys(t *testing.T) {
	h := newSubAdminHarness(t)

	post := func(body string) *httptest.ResponseRecorder {
		return h.do(t, http.MethodPost, "/api/admin/subscription-plans", body)
	}
	assertRequiredKeys(t, subscriptionPlanRequiredKeys, subPlanBody, post,
		func(t *testing.T, key string) {
			require.Zero(t, h.planTotal(t), "400 之后不得建出套餐（%s）", key)
		})

	// 显式零值仍然合法——那是真实意图（先建后上架 / 不改并发 / 不排序 / 这一期不授信），
	// 本层只拒"没给"；`description: ""` 与可选列 `group_id: null` 同样合法。
	zero := subPlanBody()
	zero["enabled"] = false
	zero["renew_at_current_price"] = false
	zero["sort"] = 0
	zero["concurrency_floor"] = 0
	zero["allowance_usd"] = 0
	zero["description"] = ""
	rec := post(subJSON(t, zero))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created SubscriptionPlan
	decodeInto(t, rec, &created)
	require.False(t, created.Enabled)
	require.Nil(t, created.GroupId)
	require.Zero(t, created.Sort)

	// `name: ""` 在**本层合法**（空串是"给了个空名字"，不是"没给"）：由 service 判
	// ⇒ 400，且拒绝者是 service（`plan name is required`）而不是本层——本层的文案是
	// `<key> is required`，不做业务判定。
	blank := subPlanBody()
	blank["name"] = ""
	rec = post(subJSON(t, blank))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "plan name is required")

	// PUT 走同一份键清单：整体替换不许"漏一个字段就静默改"，400 后存量套餐一列没改。
	existing := h.createPlan(t, subPlanInput("pinned", 10, 5))
	before := h.planDetail(t, existing.Id)
	put := func(body string) *httptest.ResponseRecorder {
		return h.do(t, http.MethodPut,
			fmt.Sprintf("/api/admin/subscription-plans/%d", existing.Id), body)
	}
	assertRequiredKeys(t, subscriptionPlanRequiredKeys, subPlanBody, put,
		func(t *testing.T, key string) {
			after := h.planDetail(t, existing.Id)
			require.Equal(t, before.Name, after.Name, "400 之后名字被改（%s）", key)
			require.Equal(t, before.PriceUsd, after.PriceUsd, "400 之后价格被改（%s）", key)
			require.Equal(t, before.PeriodCount, after.PeriodCount, "400 之后周期被改（%s）", key)
			require.Equal(t, before.Sort, after.Sort, "400 之后排序被改（%s）", key)
			require.Equal(t, before.Enabled, after.Enabled, "400 之后启停被改（%s）", key)
		})
}

// TestSubscriptionAdminPatchSubscriptionRequiredKeys 七字段全量替换：**6 个标量**必须
// 「在场且不是显式 `null`」，`group_id` **键必须在场**但显式 `null` 合法（= 不授予组，
// 是契约里 required + nullable 的字段）。
func TestSubscriptionAdminPatchSubscriptionRequiredKeys(t *testing.T) {
	h := newSubAdminHarness(t)
	plan := h.createPlan(t, subPlanInput("basic", 10, 10))
	u := h.createUser(t, "patch-required@example.com", 0)
	sub := h.createSub(t, u.ID, plan.Id, time.Now().UTC().Add(-time.Minute))
	before := h.subDetail(t, sub.Id)

	patch := func(body string) *httptest.ResponseRecorder {
		return h.do(t, http.MethodPatch, fmt.Sprintf("/api/admin/subscriptions/%d", sub.Id), body)
	}
	assertRequiredKeys(t, patchSubscriptionRequiredKeys, patchSubBody, patch,
		func(t *testing.T, key string) {
			got := h.subDetail(t, sub.Id)
			require.Equal(t, before.PriceUsd, got.PriceUsd, "400 之后价格被改（%s）", key)
			require.Equal(t, before.PeriodCount, got.PeriodCount, "400 之后周期被改（%s）", key)
			require.Equal(t, before.GraceDays, got.GraceDays, "400 之后 grace_days 被改（%s）", key)
			require.Equal(t, before.AllowanceUsd, got.AllowanceUsd, "400 之后授信被改（%s）", key)
		})

	// `group_id` 键缺席 ⇒ 400（整体替换语义下"缺席"会被静默当成"清空组"）
	missing := patchSubBody()
	delete(missing, "group_id")
	rec := patch(subJSON(t, missing))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "group_id is required")
	require.Nil(t, h.subDetail(t, sub.Id).GroupId)

	// 显式 `group_id: null` 合法 ⇒ 200 且组为 null（"不授予组"是真实意图）
	rec = patch(subJSON(t, patchSubBody()))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var updated Subscription
	decodeInto(t, rec, &updated)
	require.Nil(t, updated.GroupId)
	require.Equal(t, 3, updated.PeriodCount)
	require.Equal(t, 30.0, updated.PriceUsd)
}

// TestSubscriptionAdminCreateSubscriptionRequiredKeys `POST /subscriptions` 的
// `user_id`/`plan_id`/`starts_at` 三个 required 键：缺席/显式 `null` ⇒ 400，且**不留
// 订阅行**；`starts_at` 键在场但值为零时刻由 `IsZero` 守卫拦下（同一条文案）。
func TestSubscriptionAdminCreateSubscriptionRequiredKeys(t *testing.T) {
	h := newSubAdminHarness(t)
	plan := h.createPlan(t, subPlanInput("basic", 10, 10))
	u := h.createUser(t, "create-required@example.com", 0)
	// 合法 body 用**未来**时刻：即使校验漏了也不会立刻发一期授信，副作用仍可辨
	// （订阅行存在与否）。
	valid := func() map[string]any {
		return map[string]any{
			"user_id": u.ID, "plan_id": plan.Id,
			"starts_at":  time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339),
			"auto_renew": false,
		}
	}
	post := func(body string) *httptest.ResponseRecorder {
		return h.do(t, http.MethodPost, "/api/admin/subscriptions", body)
	}
	assertRequiredKeys(t, postSubscriptionsRequiredKeys, valid, post,
		func(t *testing.T, key string) {
			require.Zero(t, h.subTotal(t), "400 之后不得建出订阅（%s）", key)
		})

	// 键在场但是零时刻（`0001-01-01T00:00:00Z`）⇒ 400 `starts_at is required`：
	// 零值兜底会把"计划下月开通"静默变成"现在就开通并发一期授信"。
	zeroTime := valid()
	zeroTime["starts_at"] = "0001-01-01T00:00:00Z"
	rec := post(subJSON(t, zeroTime))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "starts_at is required")
	require.Zero(t, h.subTotal(t))

	// `user_id: 0` 在本层合法（"给了个 0"）：由 service 判 ⇒ 400，文案不是本层的。
	zeroUser := valid()
	zeroUser["user_id"] = 0
	rec = post(subJSON(t, zeroUser))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "user_id is required")
	require.Zero(t, h.subTotal(t))
}

// TestSubscriptionAdminChangeRequiredKeys `POST /subscriptions/{id}/change` 的
// `target_plan_id`：缺席/显式 `null` ⇒ 400，且**订阅仍挂在原套餐上**。
func TestSubscriptionAdminChangeRequiredKeys(t *testing.T) {
	h := newSubAdminHarness(t)
	cheap := h.createPlan(t, subPlanInput("cheap", 10, 10))
	pricey := h.createPlan(t, subPlanInput("pricey", 40, 40))
	u := h.createUser(t, "change-required@example.com", 100*domain.MoneyUnitsPerUSD)
	sub := h.createSub(t, u.ID, cheap.Id, time.Now().UTC().Add(-time.Minute))

	change := func(body string) *httptest.ResponseRecorder {
		return h.do(t, http.MethodPost,
			fmt.Sprintf("/api/admin/subscriptions/%d/change", sub.Id), body)
	}
	valid := func() map[string]any { return map[string]any{"target_plan_id": pricey.Id} }
	assertRequiredKeys(t, postSubscriptionChangeRequiredKeys, valid, change,
		func(t *testing.T, key string) {
			got := h.subDetail(t, sub.Id)
			require.Equal(t, cheap.Id, got.PlanId, "400 之后订阅被换了套餐（%s）", key)
			require.Equal(t, 10.0, got.PriceUsd, "400 之后条款被改（%s）", key)
		})

	// `target_plan_id: 0` 在本层合法（"给了个 0"）：service 找不到套餐 ⇒ 404，
	// 而"没给"是本层的 400——两种"没有目标"必须可区分。
	zeroTarget := valid()
	zeroTarget["target_plan_id"] = 0
	rec := change(subJSON(t, zeroTarget))
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "target_plan_id is required")
	require.Equal(t, cheap.Id, h.subDetail(t, sub.Id).PlanId)
}
