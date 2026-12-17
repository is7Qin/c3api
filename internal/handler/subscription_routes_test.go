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
//   - subscription.enabled 关/开两态的 503 面（**4 个 op 同口径**，含 auto-renew）
//
// 另钉两条回归：
//   - 分页 `(page-1)*page_size` 的乘前溢出守卫（`?page=MaxInt64` 曾溢出成负偏移 ⇒
//     切片越界 panic = 生产 500 + 栈日志）
//   - pending 订阅单**重签** pay_url 退回充值前缀（`orders.kind` 是 ent 读不到的 raw
//     列）：已知残差，只展示、不参与验签/金额

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	userapi "github.com/is7qin/c3api/internal/handler/user"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/service/epay"
)

// doRecovered 打一条路由并像生产 `internal/server` 的 `recoverer` 一样把 panic 变成
// 500 观测值：分页溢出的历史故障形态是 **500 + 栈日志**（不是进程崩溃），所以回归
// 断言要看得到那个 500，而不是让 panic 把测试二进制打挂。
func doRecovered(do func(method, path, body, token string) *httptest.ResponseRecorder,
	method, path, body, token string,
) (rec *httptest.ResponseRecorder, panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
		}
	}()
	return do(method, path, body, token), false
}

// newUserToken 建一个**没有任何订阅**的用户并签发 JWT（Issuer 的签名密钥与
// newPaymentHarnessBare 内的一致：同一部署只有一个密钥）。
func newUserToken(t *testing.T, p *paymentHarness, email string) string {
	t.Helper()
	u, err := p.store.CreateUser(t.Context(), &domain.User{
		Email: email, PasswordHash: "x", Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	tok, err := auth.NewIssuer("test-secret").Issue(u.ID, u.Email, string(u.Role), u.TokenVersion)
	require.NoError(t, err)
	return tok
}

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
	rec = do(http.MethodGet, "/api/user/subscription-plans?page_size=100", "", tok1)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = do(http.MethodGet, "/api/user/subscription-plans?page_size=101", "", tok1)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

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

	// 分页溢出的回归（B Major）：`page` 由生成路由按 ParseInt(…, 64) 解析，
	// `?page=MaxInt64` 曾经让 `(page-1)*page_size` 溢出成**负数** ⇒
	// `subs[offset:end]` 越界 panic（生产 = 500 + 栈日志，已登录用户可稳定触发）。
	// 乘前守卫后必须 400——"200 空页"也可以，但**绝不允许 500/panic**。
	// 461168601842738792 = MaxInt64/20 + 2：正好跨过商守卫。
	for _, page := range []string{"9223372036854775807", "461168601842738792"} {
		rec, panicked := doRecovered(do, http.MethodGet, "/api/user/subscriptions?page="+page, "", tok1)
		require.False(t, panicked, "page=%s 不得 panic（生产 = 500 + 栈日志）", page)
		require.Equal(t, http.StatusBadRequest, rec.Code,
			"page=%s 必须 400（绝不 500）: %s", page, rec.Body.String())
		require.NotContains(t, rec.Body.String(), "internal error")
	}
	// 守卫边界**以内**仍然合法：p-1 == MaxInt/page_size ⇒ 乘积仍是正数 ⇒ 空页。
	rec = do(http.MethodGet, "/api/user/subscriptions?page=461168601842738791", "", tok1)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Empty(t, list.Items)
	require.Equal(t, int64(1), list.Total, "越界页仍回全量 total")
	// page=0（越下界）按第 1 页——与共享 `pageToQuery` 同口径，不报错（见
	// `subscriptionPageToQuery` 的注释：下界归一、上界 400 是刻意的不对称）。
	rec = do(http.MethodGet, "/api/user/subscriptions?page=0", "", tok1)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Len(t, list.Items, 1)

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

// TestUserSubscriptionAutoRenewRequiresEnabled `enabled` 必须**在场且不是显式
// `null`**：生成类型把它解码成 `bool`，而「键缺席」「显式 `null`」「显式 `false`」
// 解码后**无法区分**（`json.Unmarshal(null, &bool)` 是静默 no-op）⇒ 少写一个字段
// 或写 `null` 会把**已开**的自动续费静默关掉（200 + 一条 `auto_renew_off`）。
// 显式 `false`/`true` 仍然合法——那是真实意图。
func TestUserSubscriptionAutoRenewRequiresEnabled(t *testing.T) {
	do, _, _, svc := newTestUserRouterWithFeatures(t, userapi.Features{})
	tok, uid := registerSubUser(t, do, "renew-required@example.com")
	_, err := svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "true")
	require.NoError(t, err)
	plan, err := svc.CreateSubscriptionPlan(t.Context(), subServicePlanInput("basic", 10, 10, true))
	require.NoError(t, err)
	// 起点 auto_renew=**true**：被静默置 false 才是可观测的写错（起点 false 时
	// "改成 false" 在行上看不出来，只剩事件可辨）。
	sub, err := svc.CreateSubscription(t.Context(), service.AdminSubscriptionInput{
		UserID: uid, PlanID: plan.ID, StartsAt: time.Now().UTC().Add(-time.Minute), AutoRenew: true,
	})
	require.NoError(t, err)
	renew := func(body string) *httptest.ResponseRecorder {
		return do(http.MethodPost, fmt.Sprintf("/api/user/subscriptions/%d/auto-renew", sub.ID), body, tok)
	}

	// 键缺席 / 显式 null / 整体 null 同一文案 400，且**没有副作用**：行仍是 true、
	// 没有 auto_renew_off（校验必须在任何写之前）。
	for _, body := range []string{`{}`, `{"enabled":null}`, `{"enabled": null}`, `null`} {
		rec := renew(body)
		require.Equal(t, http.StatusBadRequest, rec.Code, "body %s 必须 400: %s", body, rec.Body.String())
		require.Contains(t, rec.Body.String(), "enabled is required", "body %s", body)
		detail, err := svc.GetSubscription(t.Context(), sub.ID)
		require.NoError(t, err)
		require.True(t, detail.Subscription.AutoRenew, "body %s：auto_renew 不得被改动", body)
		for _, e := range detail.Events {
			require.NotEqual(t, domain.SubscriptionEventAutoRenewOff, e.Action,
				"body %s：400 必须在任何写之前，不得留下 auto_renew_off", body)
		}
	}

	// 显式 false 仍 200，并写 auto_renew_off
	rec := renew(`{"enabled":false}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out userapi.UserSubscription
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.False(t, out.Subscription.AutoRenew)
	detail, err := svc.GetSubscription(t.Context(), sub.ID)
	require.NoError(t, err)
	require.False(t, detail.Subscription.AutoRenew)
	require.Equal(t, domain.SubscriptionEventAutoRenewOff, detail.Events[0].Action,
		"显式 false 是真写：新事件在前的 auto_renew_off")

	// 显式 true 仍 200，并写 auto_renew_on
	rec = renew(`{"enabled":true}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.True(t, out.Subscription.AutoRenew)
	detail, err = svc.GetSubscription(t.Context(), sub.ID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionEventAutoRenewOn, detail.Events[0].Action)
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

	// 未知套餐 + **已有活跃行** ⇒ 409 先于 404（D2a 的顺序，用户面不得改写）
	rec = p.do(p.user, http.MethodPost, "/api/user/subscriptions/checkout",
		`{"plan_id":999999,"pay_type":"alipay"}`, p.token)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// 未知套餐 + **干净用户** ⇒ 404（真实路由，不是 service 直调：此前这一条只在
	// 服务层被覆盖，handler 把 ErrPlanUnavailable 映射成 404 这件事没有 HTTP 证据）。
	freshTok := newUserToken(t, p, "checkout-404@example.com")
	rec = p.do(p.user, http.MethodPost, "/api/user/subscriptions/checkout",
		`{"plan_id":999999,"pay_type":"alipay"}`, freshTok)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	// 订阅总开关关闭 ⇒ 503（service 的 ErrFeatureDisabled）
	_, err = p.svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "false")
	require.NoError(t, err)
	rec = p.do(p.user, http.MethodPost, "/api/user/subscriptions/checkout",
		fmt.Sprintf(`{"plan_id":%d,"pay_type":%q}`, plan.ID, epay.PayTypeAlipay), p.token)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	_, err = p.svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "true")
	require.NoError(t, err)

	// 支付总开关关闭 ⇒ 503（销售面看开关：F16；handler 面显式拦，service 的
	// checkout 只判订阅开关）。**body 与充值单路径逐字相同**：同一个事实（支付停售）
	// 不该让前端/运维认两套文案。
	_, err = p.svc.UpdateSetting(t.Context(), domain.SettingPaymentEnabled, "false")
	require.NoError(t, err)
	topupOff := p.do(p.user, http.MethodPost, "/api/user/orders",
		`{"amount_usd":"10.00","pay_type":"alipay"}`, p.token)
	require.Equal(t, http.StatusServiceUnavailable, topupOff.Code, topupOff.Body.String())
	rec = p.do(p.user, http.MethodPost, "/api/user/subscriptions/checkout",
		fmt.Sprintf(`{"plan_id":%d,"pay_type":%q}`, plan.ID, epay.PayTypeAlipay), p.token)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Equal(t, topupOff.Body.String(), rec.Body.String(),
		"订阅下单与充值下单的 payment.enabled 503 必须同文案")
	_, err = p.svc.UpdateSetting(t.Context(), domain.SettingPaymentEnabled, "true")
	require.NoError(t, err)
}

// TestUserSubscriptionAutoRenewHonoursSubscriptionSwitch 用户面 4 个 op **同口径**：
// `subscription.enabled=false` 时 auto-renew 也是 503（A F1：此前 handler 少了这道
// 门，关闭后仍能写 `auto_renew` 事件、回 200）。503 body 必须与读面逐字相同
// （同一个 service 哨兵），并且拦截发生在**任何写之前**。
func TestUserSubscriptionAutoRenewHonoursSubscriptionSwitch(t *testing.T) {
	do, _, _, svc := newTestUserRouterWithFeatures(t, userapi.Features{})
	tok, uid := registerSubUser(t, do, "renew-gate@example.com")
	_, err := svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "true")
	require.NoError(t, err)
	plan, err := svc.CreateSubscriptionPlan(t.Context(), subServicePlanInput("basic", 10, 10, true))
	require.NoError(t, err)
	sub, err := svc.CreateSubscription(t.Context(), service.AdminSubscriptionInput{
		UserID: uid, PlanID: plan.ID, StartsAt: time.Now().UTC().Add(-time.Minute),
	})
	require.NoError(t, err)

	// 关掉订阅总开关：读面已经 503（既有行为），auto-renew 必须同口径。
	_, err = svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "false")
	require.NoError(t, err)
	readRec := do(http.MethodGet, "/api/user/subscriptions", "", tok)
	require.Equal(t, http.StatusServiceUnavailable, readRec.Code, readRec.Body.String())

	rec := do(http.MethodPost, fmt.Sprintf("/api/user/subscriptions/%d/auto-renew", sub.ID),
		`{"enabled":true}`, tok)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Equal(t, readRec.Body.String(), rec.Body.String(),
		"503 body 与读面逐字相同（同一条 `feature is disabled` 文案）")

	// 不写事件、不改行：service 面一旦被放行就会写一条 auto_renew_on
	detail, err := svc.GetSubscription(t.Context(), sub.ID)
	require.NoError(t, err)
	for _, e := range detail.Events {
		require.NotEqual(t, domain.SubscriptionEventAutoRenewOn, e.Action,
			"503 必须在任何写之前：关闭期间不得留下 auto_renew_on 事件")
	}
	require.False(t, detail.Subscription.AutoRenew, "自动续费未被改动")

	// 打开开关 ⇒ 恢复可用（同一请求变成 200），证明拦截的是开关而不是端点
	_, err = svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "true")
	require.NoError(t, err)
	rec = do(http.MethodPost, fmt.Sprintf("/api/user/subscriptions/%d/auto-renew", sub.ID),
		`{"enabled":true}`, tok)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// TestPendingSubscriptionOrderResignsWithTopupPrefix 已知残差（spec §1.5 第 1 条小修）：
// 支付主题按 `domain.Order.Kind` 选前缀，而 `orders.kind` 是 ent 读不到的 raw 列 ⇒
// 订单**详情/列表**对 pending 未过期订单实时重签 `pay_url` 时拿到的行 `Kind` 为空，
// 主题退回充值前缀 `Balance_topup_`。checkout 的订阅单正是 pending，所以这条路径
// **可达**（不是"不可达的假想路径"）。主题只是网关账单上的展示串，不参与验签/金额/
// 入账判定；ent 认识 `orders.kind` 后本用例应改成断言 `Subscription_`。
func TestPendingSubscriptionOrderResignsWithTopupPrefix(t *testing.T) {
	p := newPaymentHarness(t)
	_, err := p.svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "true")
	require.NoError(t, err)
	plan, err := p.svc.CreateSubscriptionPlan(t.Context(), subServicePlanInput("basic", 5, 5, true))
	require.NoError(t, err)

	rec := p.do(p.user, http.MethodPost, "/api/user/subscriptions/checkout",
		fmt.Sprintf(`{"plan_id":%d,"pay_type":%q}`, plan.ID, epay.PayTypeAlipay), p.token)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var checkout userapi.PostUserSubscriptionCheckoutResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &checkout))
	require.Contains(t, checkout.PayUrl, "name=Subscription_", "建单路径按 kind 加订阅前缀")

	sub, err := p.store.GetSubscription(t.Context(), checkout.SubscriptionId)
	require.NoError(t, err)
	ord, err := p.store.GetPendingOrderBySubscription(t.Context(), sub.ID)
	require.NoError(t, err)
	require.NotNil(t, ord, "checkout 的订阅单是 pending")

	// 详情面重签（`userOrder`：pending 且未过期 ⇒ 实时重签）
	rec = p.do(p.user, http.MethodGet, fmt.Sprintf("/api/user/orders/%d", ord.ID), "", p.token)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail userapi.UserOrder
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	require.NotNil(t, detail.PayUrl, "pending 且未过期 ⇒ 详情返回重签后的 pay_url")
	require.Contains(t, *detail.PayUrl, "name=Balance_topup_",
		"已知残差：重签读回的行 kind 为空 ⇒ 主题退回充值前缀")
	require.NotContains(t, *detail.PayUrl, "name=Subscription_")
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

// TestUserSubscriptionCheckoutRequiredKeys `plan_id`/`pay_type` 必须有真值：键缺席与
// 显式 `null` 都 400 `<key> is required`，且**不建 pending 订阅行**（校验在任何写之前）。
//
// 键清单在用户面生成包（`user.PostUserSubscriptionCheckoutRequest.required`），但
// handler 侧的键清单一如管理面是具名变量——本用例在根包，跨包取不到那个未导出变量，
// 故这里按契约手抄一份；两者与契约的一致性由 `internal/handler/user` 的
// `TestSubscriptionRequiredKeysMatchOpenAPI` 把守。
func TestUserSubscriptionCheckoutRequiredKeys(t *testing.T) {
	p := newPaymentHarness(t)
	_, err := p.svc.UpdateSetting(t.Context(), domain.SettingSubscriptionEnabled, "true")
	require.NoError(t, err)
	plan, err := p.svc.CreateSubscriptionPlan(t.Context(), subServicePlanInput("basic", 5, 5, true))
	require.NoError(t, err)

	valid := func() map[string]any {
		return map[string]any{"plan_id": plan.ID, "pay_type": epay.PayTypeAlipay}
	}
	checkout := func(body string) *httptest.ResponseRecorder {
		return p.do(p.user, http.MethodPost, "/api/user/subscriptions/checkout", body, p.token)
	}
	assertRequiredKeys(t, []string{"plan_id", "pay_type"}, valid, checkout,
		func(t *testing.T, key string) {
			require.Empty(t, p.store.subs, "400 之后不得建出 pending 订阅行（%s）", key)
		})

	// 显式 `pay_type: ""` 在**本层合法**（空串是"给了个空渠道名"）：由 service 判未知
	// 渠道 ⇒ 400，且不建行。
	blankPay := valid()
	blankPay["pay_type"] = ""
	rec := checkout(subJSON(t, blankPay))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "unknown pay_type")
	require.Empty(t, p.store.subs, "service 拒绝时同样不得留下 pending 行")

	// 显式 `plan_id: 0` 同理（"给了个 0"）：service 找不到套餐 ⇒ 404，而不是本层的 400。
	zeroPlan := valid()
	zeroPlan["plan_id"] = 0
	rec = checkout(subJSON(t, zeroPlan))
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "plan_id is required")
	require.Empty(t, p.store.subs)
}
