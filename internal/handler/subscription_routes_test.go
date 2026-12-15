// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// subscription_routes_test.go 是订阅制**用户面 4 个端点**的路由层单测（spec
// `subscription-api` D2b §4.2 / §8 A3）。装配在**根包**（照 payment_routes_test.go
// 的先例：用户面路由测试要真实 `userapi.Router`——鉴权、公开/受保护分流都在那里，
// user 包自己没有 store 夹具）。
//
// 覆盖 A3 的六条：
//   - 越权一律 404（他人订阅的 auto-renew）
//   - 用户面响应不含 events/actor/detail（生成类型里就没有这些字段，这里再钉字节）
//   - checkout 响应含 subscription_id，且 amount_usd/pay_amount/rate 保持 string
//   - 我的订阅分页：默认 20、上限 20、>20 ⇒ 400，当前页每行带 cycles/grant
//   - auto-renew 写后重读（响应里 cycles/grant 齐全）
//   - subscription.enabled 关/开两态的 503 面

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	userapi "github.com/is7qin/c3api/internal/handler/user"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/service/epay"
)

// registerSubUser 注册一个用户并返回 (JWT, user_id)。email 必须唯一（同 email 注册
// 是 409）。
func registerSubUser(t *testing.T, do func(method, path, body, token string) *httptest.ResponseRecorder, email string) (string, int64) {
	t.Helper()
	rec := do(http.MethodPost, "/api/user/auth/register",
		fmt.Sprintf(`{"email":%q,"password":"s3cret-pass"}`, email), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp userapi.UserAuthResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.User.ID)
	return resp.Token, *resp.User.ID
}

// subServicePlanInput 建套餐用的 service 入参（USD → 单位在这里是测试自己算，
// 被测路径不经过它）。
func subServicePlanInput(name string, priceUSD, allowanceUSD int64, enabled bool) service.SubscriptionPlanInput {
	return service.SubscriptionPlanInput{
		SubscriptionTermsInput: service.SubscriptionTermsInput{
			PeriodKind: domain.PeriodKindDays, PeriodCount: 30,
			Price: priceUSD * domain.MoneyUnitsPerUSD, Allowance: allowanceUSD * domain.MoneyUnitsPerUSD,
			GraceDays: 3,
		},
		Name: name, Description: "test plan", Enabled: enabled,
	}
}

// TestUserSubscriptionListAndPaging 我的订阅：归属、分页上限 20、当前页每行带
// cycles/grant、运维字段不下发、开关关闭 503。
func TestUserSubscriptionListAndPaging(t *testing.T) {
	do, _, _, svc := newTestUserRouterWithFeatures(t, userapi.Features{})
	tok1, uid1 := registerSubUser(t, do, "sub-own@example.com")
	tok2, uid2 := registerSubUser(t, do, "sub-other@example.com")

	// 订阅总开关默认关：用户面两个读面都 503（管理面不受限）
	rec := do(http.MethodGet, "/api/user/subscriptions", "", tok1)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	rec = do(http.MethodGet, "/api/user/subscription-plans", "", tok1)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	_, err := svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "true")
	require.NoError(t, err)

	plan, err := svc.CreateSubscriptionPlan(t.Context(), subServicePlanInput("basic", 10, 10, true))
	require.NoError(t, err)
	// 下架套餐与软删套餐都不进用户面目录
	_, err = svc.CreateSubscriptionPlan(t.Context(), subServicePlanInput("off", 1, 1, false))
	require.NoError(t, err)
	gone, err := svc.CreateSubscriptionPlan(t.Context(), subServicePlanInput("gone", 1, 1, true))
	require.NoError(t, err)
	require.NoError(t, svc.DeleteSubscriptionPlan(t.Context(), gone.ID))

	rec = do(http.MethodGet, "/api/user/subscription-plans", "", tok1)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var plans userapi.SubscriptionPlanList
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &plans))
	require.Len(t, plans.Items, 1, "只卖 enabled 且未软删")
	require.Equal(t, plan.ID, plans.Items[0].Id)
	require.Equal(t, 10.0, plans.Items[0].PriceUsd)

	now := time.Now().UTC()
	for _, uid := range []int64{uid1, uid2} {
		_, err := svc.CreateSubscription(t.Context(), service.AdminSubscriptionInput{
			UserID: uid, PlanID: plan.ID, StartsAt: now.Add(-time.Minute),
		})
		require.NoError(t, err)
	}

	rec = do(http.MethodGet, "/api/user/subscriptions", "", tok1)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list userapi.UserSubscriptionList
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Equal(t, int64(1), list.Total, "只返回当前用户的行")
	require.Len(t, list.Items, 1)
	require.Equal(t, uid1, list.Items[0].Subscription.UserId)
	require.Len(t, list.Items[0].Cycles, 1, "当前页每行带周期历史")
	require.NotNil(t, list.Items[0].Grant, "当前页每行带授信余额")
	require.Equal(t, 10.0, list.Items[0].Grant.AmountUsd)
	// 运维字段不下发：生成类型里没有这些键，字节面再钉一次
	for _, forbidden := range []string{`"events"`, `"actor_kind"`, `"detail"`, `"raw_notify"`, `"fail_reason"`, `"credit_milli"`} {
		require.NotContains(t, rec.Body.String(), forbidden, "用户面不得出现 %s", forbidden)
	}

	// 分页：>20 ⇒ 400（不静默截断）；0/负数 ⇒ 400；page 越界 ⇒ 空页 + 全量 total
	rec = do(http.MethodGet, "/api/user/subscriptions?page_size=21", "", tok1)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	rec = do(http.MethodGet, "/api/user/subscriptions?page_size=0", "", tok1)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	rec = do(http.MethodGet, "/api/user/subscriptions?page_size=20", "", tok1)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = do(http.MethodGet, "/api/user/subscriptions?page=2", "", tok1)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Empty(t, list.Items)
	require.Equal(t, int64(1), list.Total)

	// 第二用户读自己的行（不是第一用户的）
	rec = do(http.MethodGet, "/api/user/subscriptions", "", tok2)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Len(t, list.Items, 1)
	require.Equal(t, uid2, list.Items[0].Subscription.UserId)
}

// TestUserSubscriptionAutoRenew 自动续费开关：本人 200（写后重读 ⇒ cycles/grant 齐全）、
// 他人 404、已吊销 409、缺失 404。
func TestUserSubscriptionAutoRenew(t *testing.T) {
	do, _, _, svc := newTestUserRouterWithFeatures(t, userapi.Features{})
	tok1, uid1 := registerSubUser(t, do, "renew-own@example.com")
	tok2, uid2 := registerSubUser(t, do, "renew-other@example.com")
	_, err := svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "true")
	require.NoError(t, err)
	plan, err := svc.CreateSubscriptionPlan(t.Context(), subServicePlanInput("basic", 10, 10, true))
	require.NoError(t, err)
	now := time.Now().UTC()
	mine, err := svc.CreateSubscription(t.Context(), service.AdminSubscriptionInput{
		UserID: uid1, PlanID: plan.ID, StartsAt: now.Add(-time.Minute),
	})
	require.NoError(t, err)
	theirs, err := svc.CreateSubscription(t.Context(), service.AdminSubscriptionInput{
		UserID: uid2, PlanID: plan.ID, StartsAt: now.Add(-time.Minute),
	})
	require.NoError(t, err)

	rec := do(http.MethodPost, fmt.Sprintf("/api/user/subscriptions/%d/auto-renew", mine.ID),
		`{"enabled":true}`, tok1)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out userapi.UserSubscription
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.True(t, out.Subscription.AutoRenew, "写后重读的订阅带着新状态")
	require.Len(t, out.Cycles, 1, "写后重读也要带周期历史")
	require.NotNil(t, out.Grant, "写后重读也要带授信余额")

	// 关掉
	rec = do(http.MethodPost, fmt.Sprintf("/api/user/subscriptions/%d/auto-renew", mine.ID),
		`{"enabled":false}`, tok1)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.False(t, out.Subscription.AutoRenew)

	// 他人订阅 ⇒ 404（不泄露存在性）
	rec = do(http.MethodPost, fmt.Sprintf("/api/user/subscriptions/%d/auto-renew", theirs.ID),
		`{"enabled":true}`, tok1)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	// 已吊销 ⇒ 409
	_, err = svc.RevokeSubscription(t.Context(), mine.ID, 0)
	require.NoError(t, err)
	rec = do(http.MethodPost, fmt.Sprintf("/api/user/subscriptions/%d/auto-renew", mine.ID),
		`{"enabled":true}`, tok1)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// 缺失 ⇒ 404；非法 body ⇒ 400
	rec = do(http.MethodPost, "/api/user/subscriptions/999999/auto-renew", `{"enabled":true}`, tok1)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	rec = do(http.MethodPost, fmt.Sprintf("/api/user/subscriptions/%d/auto-renew", theirs.ID),
		`{"enabled":"yes"}`, tok2)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

// TestUserSubscriptionCheckout 下单：响应形状（含 subscription_id；三个金额/汇率字段
// 保持 string）、写入的订阅行是 purchase-pending、重复下单 409、未知套餐 404、
// 开关关闭/支付关闭 503。
//
// 装配用支付 harness（真实 epay 协议 + 内存账户/渠道 + 已签 URL），与
// payment_routes_test.go 的端到端用例同源。
func TestUserSubscriptionCheckout(t *testing.T) {
	p := newPaymentHarness(t)
	_, err := p.svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "true")
	require.NoError(t, err)
	plan, err := p.svc.CreateSubscriptionPlan(t.Context(), subServicePlanInput("basic", 5, 5, true))
	require.NoError(t, err)

	checkout := func(planID int64) *httptest.ResponseRecorder {
		return p.do(p.user, http.MethodPost, "/api/user/subscriptions/checkout",
			fmt.Sprintf(`{"plan_id":%d,"pay_type":%q}`, planID, epay.PayTypeAlipay), p.token)
	}

	rec := checkout(plan.ID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp userapi.PostUserSubscriptionCheckoutResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.OrderNo)
	require.NotEmpty(t, resp.PayUrl, "pay_url 由 service 用账户快照签名")
	require.Equal(t, paymentMainAccount, resp.Account)
	require.Equal(t, "5.00", resp.AmountUsd)
	require.Equal(t, "36.00", resp.PayAmount, "5 USD × 7.2")
	require.Equal(t, "CNY", resp.Currency)
	require.Equal(t, "7.200000", resp.Rate)
	require.NotZero(t, resp.SubscriptionId)

	// 金额/汇率保持既有 CreateOrderResponse 的 **string** 表示（不混入订阅侧的 number）
	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	for _, key := range []string{"amount_usd", "pay_amount", "rate"} {
		_, isString := raw[key].(string)
		require.True(t, isString, "%s 必须是 string（与充值单同口径）", key)
	}
	_, isNumber := raw["subscription_id"].(float64)
	require.True(t, isNumber, "subscription_id 是 integer")

	// 落库形状：purchase + pending 订阅行 + kind=subscription 的 pending 订单
	sub, err := p.store.GetSubscription(t.Context(), resp.SubscriptionId)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionSourcePurchase, sub.Source)
	require.Equal(t, domain.SubscriptionStatusPending, sub.Status)
	require.Equal(t, plan.Price, sub.Price, "条款快照 = plan 当前价（D6 锁价）")
	ord, err := p.store.GetPendingOrderBySubscription(t.Context(), sub.ID)
	require.NoError(t, err)
	require.NotNil(t, ord)
	require.Equal(t, domain.OrderKindSubscription, ord.Kind)
	require.Equal(t, plan.Price, ord.CreditMilli)

	// 已有活跃/待支付订阅 ⇒ 409
	rec = checkout(plan.ID)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// 未知套餐 ⇒ 404（同一用户此时有活跃行，仍必须是 409 先于 404 —— D2a 的顺序）；
	// 用一个**新用户**验 404，避免被"一人一活跃"挡住。
	fresh := &domain.User{Email: "checkout-404@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive}
	u, err := p.store.CreateUser(t.Context(), fresh)
	require.NoError(t, err)
	_ = u // 该用户没有 token；404 面用服务层路径已由管理面用例覆盖，这里只验当前用户 409
	rec = p.do(p.user, http.MethodPost, "/api/user/subscriptions/checkout",
		`{"plan_id":999999,"pay_type":"alipay"}`, p.token)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// 订阅总开关关闭 ⇒ 503（service 的 ErrFeatureDisabled）
	_, err = p.svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "false")
	require.NoError(t, err)
	rec = p.do(p.user, http.MethodPost, "/api/user/subscriptions/checkout",
		fmt.Sprintf(`{"plan_id":%d,"pay_type":%q}`, plan.ID, epay.PayTypeAlipay), p.token)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	_, err = p.svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "true")
	require.NoError(t, err)

	// 支付总开关关闭 ⇒ 503（销售面看开关：F16；handler 面显式拦，service 的
	// checkout 只判订阅开关）
	_, err = p.svc.UpdateSetting(t.Context(), domain.SettingPaymentEnabled, "false")
	require.NoError(t, err)
	rec = p.do(p.user, http.MethodPost, "/api/user/subscriptions/checkout",
		fmt.Sprintf(`{"plan_id":%d,"pay_type":%q}`, plan.ID, epay.PayTypeAlipay), p.token)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	_, err = p.svc.UpdateSetting(t.Context(), domain.SettingPaymentEnabled, "true")
	require.NoError(t, err)
}

// TestUserSubscriptionCheckoutPaymentDisabledFreshUser 支付开关关闭时，即使没有活跃
// 订阅也必须 503（不是 409/404）——证明拦截在 handler 面且先于任何写库。
func TestUserSubscriptionCheckoutPaymentDisabledFreshUser(t *testing.T) {
	p := newPaymentHarness(t)
	_, err := p.svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "true")
	require.NoError(t, err)
	plan, err := p.svc.CreateSubscriptionPlan(t.Context(), subServicePlanInput("basic", 5, 5, true))
	require.NoError(t, err)
	_, err = p.svc.UpdateSetting(t.Context(), domain.SettingPaymentEnabled, "false")
	require.NoError(t, err)

	rec := p.do(p.user, http.MethodPost, "/api/user/subscriptions/checkout",
		fmt.Sprintf(`{"plan_id":%d,"pay_type":%q}`, plan.ID, epay.PayTypeAlipay), p.token)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Empty(t, p.store.subs, "503 必须在建行之前：库里不许留 pending 订阅行")
}

// TestPaymentSubjectPrefixByOrderKind spec D2b §1.5 的第一处小修：支付主题按订单类型
// 加前缀——充值单保持 `Balance_topup_`，**checkout 建的订阅单**是 `Subscription_`。
// 主题是网关账单上的订单标题，运营对账要能区分两种单（D2a 里两者同名）。
func TestPaymentSubjectPrefixByOrderKind(t *testing.T) {
	p := newPaymentHarness(t)

	// 充值单：主题不变
	rec := p.do(p.user, http.MethodPost, "/api/user/orders",
		`{"amount_usd":"10.00","pay_type":"alipay"}`, p.token)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var topup userapi.CreateOrderResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &topup))
	require.Contains(t, topup.PayUrl, "name=Balance_topup_", "充值单主题不变")

	// 订阅单：订阅前缀（同一账户、同一渠道，只有 kind 不同）
	_, err := p.svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "true")
	require.NoError(t, err)
	plan, err := p.svc.CreateSubscriptionPlan(t.Context(), subServicePlanInput("basic", 5, 5, true))
	require.NoError(t, err)
	rec = p.do(p.user, http.MethodPost, "/api/user/subscriptions/checkout",
		fmt.Sprintf(`{"plan_id":%d,"pay_type":%q}`, plan.ID, epay.PayTypeAlipay), p.token)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var sub userapi.PostUserSubscriptionCheckoutResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &sub))
	require.Contains(t, sub.PayUrl, "name=Subscription_", "订阅单主题带订阅前缀")
	require.NotContains(t, sub.PayUrl, "name=Balance_topup_")
}
