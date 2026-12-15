// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package user

// subscriptions.go 是订阅制**用户面**的 4 个端点（spec `subscription-api` D2b §4.2；
// 设计 `subscription-plans` v14 §13）。契约来源 = openapi 的 tag user，本包由
// `internal/handler/generate.go` 的 `-include-tags user` 生成；鉴权是 Router 的
// RequireIdentity（JWT 或 mk-），本层零鉴权代码，**归属一律取当前身份**。
//
// # 三条纪律（照 orders.go 的用户面先例）
//
//  1. **归属在 handler 判**：列表不接任何 user_id 参数（service 的
//     `ListUserSubscriptions(userID)` 只有一条入口）；`auto-renew` 把当前用户 id
//     传进 service，他人订阅由 service 判 NotFound ⇒ 404（与"不存在"同形，不泄露
//     存在性）；`checkout` 同理。
//  2. **运维字段不下发**：`UserSubscription` 只有 `{subscription, cycles, grant}`——
//     没有 events / actor / detail / raw_notify / fail_reason / credit_milli。
//     用户只需要"买了什么 / 还能花多少 / 什么时候到期"。
//  3. **分页上限 20**：`GetUserSubscriptions` 当前页每行都要经 `GetSubscription`
//     组装周期历史 + 授信行（4–5 次往返，且会读全部 events）⇒ 每页上限压在默认值
//     20，`page_size > 20` 直接 400（照 `redemptions.go` 的 `pageToQuery` 先例：
//     越界拒绝，不静默截断——静默截断会让前端以为还有下一页）。
//
// 金额：契约面 USD（`number` + `format: double`），内部恒「单位」，只用
// `httpface.UnitsToUSD` 出参；checkout 响应的三个金额/汇率字段保持既有
// `CreateOrderResponse` 的 **string** 表示（`FormatUSDFromMilli`/`FormatMinor`/
// `FormatRateMicro`，全程整数、不经 float）。

import (
	"fmt"
	"math"
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/service"
)

// maxUserSubscriptionPageSize 用户面「我的订阅」的每页上限（= 缺省值）。
const maxUserSubscriptionPageSize = 20

// subscriptionPageToQuery 用户面订阅列表分页（page 1-based + page_size）→ limit/offset。
// 缺省 20、上限 **20**：与 `pageToQuery`（上限 100）分成两个函数是刻意的——两者
// 的上限来自不同的成本理由（订阅列表的每行是 N+1 次往返），共用一个常量会让
// 「调大模型目录页大小」顺手放宽订阅列表的成本上界。
//
// # page 越界的两种处置（刻意不对称）
//
//   - **下界**（`page <= 0`）：按第 1 页，与共享 `pageToQuery` 同口径（"没写/写错
//     页码"最常见的意图是"第一页"，报 400 只会让前端多一次往返）。
//   - **上界**（`(p-1)*size` 会溢出的极大 page）：**400**。`page` 由生成路由的
//     绑定层按 `strconv.ParseInt(..., 10, 64)` 解析，`?page=9223372036854775807`
//     是合法入站值，而 `(p-1)*size` 会溢出成**负数** ⇒ 切片下界越界 panic（生产
//     = 500 + 栈日志，一个已登录用户就能稳定触发）。乘前用商判溢出（先判
//     `p-1 > MaxInt/size`），不"夹到最后一页"——静默给出错位的数据切片比 400 更坏。
func subscriptionPageToQuery(page, pageSize *int) (limit, offset int, err error) {
	p := 1
	if page != nil && *page > 1 {
		p = *page
	}
	size := maxUserSubscriptionPageSize
	if pageSize != nil {
		size = *pageSize
	}
	if size < 1 || size > maxUserSubscriptionPageSize {
		return 0, 0, service.ErrInvalidInput
	}
	// 乘前溢出守卫（见上）：商比较不会溢出，乘积会。
	if p-1 > math.MaxInt/size {
		return 0, 0, service.ErrInvalidInput
	}
	return size, (p - 1) * size, nil
}

// subscriptionDisabledErr 用户面订阅端点的 503 原因，与 service 读面**逐字相同**
// （`feature is disabled: subscription.enabled`）：用户面 4 个 op 共用一条判定，
// 前端只需要认一条文案。service 的 `SetSubscriptionAutoRenew` 不判这个开关（它
// 属于"用户面能不能用"，不是业务语义）⇒ 本层在**任何写之前**拦。
func subscriptionDisabledErr() error {
	return fmt.Errorf("%w: %s", service.ErrFeatureDisabled, domain.SettingSubscriptionEnabled)
}

// paymentDisabledErr 与充值单路径（`service.CreateOrder`）**逐字相同**的 503 原因：
// `service: unavailable: payment disabled (payment.enabled)`。订阅下单的支付开关门
// 在 handler（D2a 的 `CheckoutSubscription` 只判订阅总开关），两条销售面路径的
// 503 body 必须字节相同，否则前端/运维要对"同一个事实"认两套文案
// （`TestUserSubscriptionCheckout` 里那条跨路径 body 比对冻结这一致性）。
func paymentDisabledErr() error {
	return fmt.Errorf("%w: payment disabled (%s)", service.ErrUnavailable, domain.SettingPaymentEnabled)
}

// --- 请求体解码：required 键的「在场」判据 ---
//
// 两个写面的 body 都只有 required 键，而 schema 的 `required` **不是运行时校验**
// （严格解码只拒未知键）：bool/number/string 的「键缺席」「显式 `null`」「显式零值」
// 解码到结构体后**无法区分** ⇒ 漏一个键就被零值静默接受。判据唯一实现在
// `httpface`（`DecodeRequiredScalar`/`DecodeRequiredKeys`），本包不再自建副本。
//
// 键清单是**具名变量**并与 `openapi/openapi.yaml` 的 `required` 逐字对应：
// `internal/handler/user/subscriptions_contract_test.go` 机械比对，契约加字段而这里
// 漏判即红。
var (
	// PostUserSubscriptionCheckoutRequest.required。
	postUserSubscriptionCheckoutRequiredKeys = []string{"plan_id", "pay_type"}

	// PostUserSubscriptionAutoRenewRequest.required。
	postUserSubscriptionAutoRenewRequiredKeys = []string{"enabled"}
)

// decodePostUserSubscriptionCheckoutRequest 下单体：`plan_id`/`pay_type` 必须有真值。
// `pay_type: ""` 在本层**合法**（空串是"给了个空渠道名"，由 service 判未知渠道 ⇒ 400），
// 本层只拒「没给」（键缺席 / 显式 `null`）。
func decodePostUserSubscriptionCheckoutRequest(w http.ResponseWriter, r *http.Request) (PostUserSubscriptionCheckoutRequest, bool) {
	return httpface.DecodeRequiredScalar[PostUserSubscriptionCheckoutRequest](w, r,
		postUserSubscriptionCheckoutRequiredKeys...)
}

// GetUserSubscriptionPlans 可售套餐（service 收口：只 enabled 且未软删；订阅总开关
// 关闭 ⇒ 503 `subscription.enabled`）。分页沿用用户面 `pageToQuery`（上限 100）。
func (h *UserAPI) GetUserSubscriptionPlans(w http.ResponseWriter, r *http.Request, params GetUserSubscriptionPlansParams) {
	lq, err := pageToQuery(params.Page, params.PageSize)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	plans, total, err := h.svc.ListAvailableSubscriptionPlans(r.Context(), lq.Limit, lq.Offset)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	items := make([]SubscriptionPlan, 0, len(plans))
	for _, p := range plans {
		items = append(items, toAPIUserSubscriptionPlan(p))
	}
	httpface.WriteJSON(w, http.StatusOK, SubscriptionPlanList{Items: items, Total: total})
}

// GetUserSubscriptions 我的订阅（含历史与终态；新行在前）。
//
// 分页在 handler（service 的 `ListUserSubscriptions` 无分页参数，且**不接受**
// user_id —— 它只认调用方身份）：先取全量算 `total`，再切当前页，然后**当前页
// 每行**经 `GetSubscription` 组装 cycles/grant（N+1 有界于 page_size ≤ 20）。
// 不为了少打几次往返把 cycles/grant 省掉：设计 §13 的「我的订阅 + 周期历史 +
// 授信余额」是一个不可拆的读面（少了授信余额，用户就不知道还能花多少）。
func (h *UserAPI) GetUserSubscriptions(w http.ResponseWriter, r *http.Request, params GetUserSubscriptionsParams) {
	limit, offset, err := subscriptionPageToQuery(params.Page, params.PageSize)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	subs, err := h.svc.ListUserSubscriptions(r.Context(), currentUserID(r))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	total := len(subs)
	// offset 夹进 **[0, total]**：上界让"页越界"退化成空页；下界是防御性的
	// ——`subscriptionPageToQuery` 的乘前守卫已保证非负，但 `subs[offset:end]` 的
	// 越界是 **panic**（不是错误返回），"上游已保证"不该是切片下界的唯一防线。
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	page := subs[offset:end]
	items := make([]UserSubscription, 0, len(page))
	for _, sub := range page {
		detail, err := h.svc.GetSubscription(r.Context(), sub.ID)
		if err != nil {
			httpface.WriteServiceErr(w, err)
			return
		}
		items = append(items, toAPIUserSubscriptionFromDetail(detail))
	}
	httpface.WriteJSON(w, http.StatusOK, UserSubscriptionList{Items: items, Total: int64(total)})
}

// PostUserSubscriptionCheckout 订阅下单（service 在单事务里建 pending 订阅行 +
// 订阅订单，然后签 pay_url）。响应与充值单 `CreateOrderResponse` 同形 + 订阅行 id：
// 三个金额/汇率字段保持 string（`FormatUSDFromMilli`/`FormatMinor`/`FormatRateMicro`），
// 订阅侧的 USD number 字段**不混入**这个响应。
//
// `plan_id`/`pay_type` 都是 required（`decodePostUserSubscriptionCheckoutRequest` 判
// 「键在场且不是显式 `null`」）：缺席的 `plan_id` 会被零值兜成 `0`，service 只会回一条
// 误导性的 404（"套餐不可用"），而答案是"你没给"。
func (h *UserAPI) PostUserSubscriptionCheckout(w http.ResponseWriter, r *http.Request) {
	// 销售面看**支付总开关**（F16：开关管"能不能卖"，不管"能不能结算"）。D2a 的
	// `CheckoutSubscription` 只判订阅总开关，不判 `payment.enabled`：若本层不拦，
	// 关掉支付后用户仍能下订阅单并拿到已签名的 pay_url（钱收得到，而运营以为已停售）。
	// 这是 handler 面的门（spec §4.2 的 503 面），不改 service 语义。
	if !h.svc.PaymentEnabled() {
		httpface.WriteServiceErr(w, paymentDisabledErr())
		return
	}
	in, ok := decodePostUserSubscriptionCheckoutRequest(w, r)
	if !ok {
		return
	}
	res, err := h.svc.CheckoutSubscription(r.Context(), currentUserID(r), service.SubscriptionCheckoutInput{
		PlanID:  in.PlanId,
		PayType: in.PayType,
	})
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, PostUserSubscriptionCheckoutResponse{
		OrderNo:        res.Order.OutTradeNo,
		PayUrl:         res.PayURL,
		Account:        res.Order.AccountKey,
		AmountUsd:      httpface.FormatUSDFromMilli(res.Order.CreditMilli),
		PayAmount:      httpface.FormatMinor(res.Order.PayMinor),
		Currency:       res.Order.Currency,
		Rate:           httpface.FormatRateMicro(res.Order.RateMicro),
		ExpiresAt:      res.Order.ExpiresAt,
		SubscriptionId: res.SubscriptionID,
	})
}

// PostUserSubscriptionAutoRenew 开/关自动续费（关 = 不再续订，≠ 吊销）。
//
// 写成功后**重读**一次 `GetSubscription` 再组装：`SetSubscriptionAutoRenew` 返回的
// 行没有周期历史与授信余额，直接下发会让前端拿到一个比其他端点少两块数据的同名字段
// （同一契约类型 `UserSubscription` 的形状不该随端点变）。
//
// `subscription.enabled` 闸门与读面/checkout **同口径**（spec §4.4/§5：关闭时用户面
// 4 个 op 全 503）：这层门只能在 handler，因为 service 的 `SetSubscriptionAutoRenew`
// 只认订阅状态（业务语义），不认"用户面是否开放"。拦截在任何写之前 ⇒ 关闭期间
// 不会留下 `auto_renew` 事件。
//
// `enabled` **必须在场且不是显式 `null`**（`httpface.DecodeRequiredScalar`）：生成类型是
// `bool`，而「键缺席」「显式 `null`」「显式 `false`」解码后**无法区分**
// （`json.Unmarshal(null, &bool)` 是静默 no-op）⇒ 少写这个字段或写 `null` 会把**已开**的
// 自动续费静默关掉（200 + 一条 `auto_renew_off`），用户下次到期就不再续订。显式
// `false`/`true` 仍然合法——那是真实意图。这条校验同样在**任何写之前**（400 不留事件）。
func (h *UserAPI) PostUserSubscriptionAutoRenew(w http.ResponseWriter, r *http.Request, id int64) {
	if !h.svc.SubscriptionEnabled() {
		httpface.WriteServiceErr(w, subscriptionDisabledErr())
		return
	}
	in, ok := httpface.DecodeRequiredScalar[PostUserSubscriptionAutoRenewRequest](w, r,
		postUserSubscriptionAutoRenewRequiredKeys...)
	if !ok {
		return
	}
	userID := currentUserID(r)
	if _, err := h.svc.SetSubscriptionAutoRenew(r.Context(), userID, id, in.Enabled); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	detail, err := h.svc.GetSubscription(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIUserSubscriptionFromDetail(detail))
}

// --- 领域对象 → 契约类型（用户面自有生成包，投影与 bytes 形状都在本包） ---

func toAPIUserSubscriptionPlan(p *domain.SubscriptionPlan) SubscriptionPlan {
	return SubscriptionPlan{
		Id:                  p.ID,
		Name:                p.Name,
		Description:         p.Description,
		PeriodKind:          SubscriptionPlanPeriodKind(p.PeriodKind),
		PeriodCount:         p.PeriodCount,
		PriceUsd:            httpface.UnitsToUSD(p.Price),
		AllowanceUsd:        httpface.UnitsToUSD(p.Allowance),
		RenewAtCurrentPrice: p.RenewAtCurrentPrice,
		GroupId:             p.GroupID,
		ConcurrencyFloor:    p.ConcurrencyFloor,
		GraceDays:           p.GraceDays,
		Enabled:             p.Enabled,
		Sort:                p.Sort,
		DeletedAt:           p.DeletedAt,
		CreatedAt:           p.CreatedAt,
		UpdatedAt:           p.UpdatedAt,
	}
}

func toAPIUserSubscription(s *domain.Subscription) Subscription {
	return Subscription{
		Id:               s.ID,
		UserId:           s.UserID,
		PlanId:           s.PlanID,
		PeriodKind:       SubscriptionPeriodKind(s.PeriodKind),
		PeriodCount:      s.PeriodCount,
		PriceUsd:         httpface.UnitsToUSD(s.Price),
		AllowanceUsd:     httpface.UnitsToUSD(s.Allowance),
		GroupId:          s.GroupID,
		ConcurrencyFloor: s.ConcurrencyFloor,
		GraceDays:        s.GraceDays,
		Status:           SubscriptionStatus(s.Status),
		Source:           SubscriptionSource(s.Source),
		StartedAt:        s.StartedAt,
		PeriodStart:      s.PeriodStart,
		PeriodEnd:        s.PeriodEnd,
		AnchorDay:        s.AnchorDay,
		AutoRenew:        s.AutoRenew,
		CanceledAt:       s.CanceledAt,
		CreatedAt:        s.CreatedAt,
		UpdatedAt:        s.UpdatedAt,
	}
}

func toAPIUserSubscriptionCycle(c *domain.SubscriptionCycle) SubscriptionCycle {
	out := SubscriptionCycle{
		Id:                 c.ID,
		SubscriptionId:     c.SubscriptionID,
		CycleIndex:         c.CycleIndex,
		Segment:            c.Segment,
		PlanId:             c.PlanID,
		PeriodKind:         SubscriptionCyclePeriodKind(c.PeriodKind),
		PeriodCount:        c.PeriodCount,
		PriceUsd:           httpface.UnitsToUSD(c.Price),
		AllowanceUsd:       httpface.UnitsToUSD(c.Allowance),
		GrantedAmountUsd:   httpface.UnitsToUSD(c.GrantedAmount),
		ProrationBp:        c.ProrationBP,
		ChargedAmountUsd:   httpface.UnitsToUSD(c.ChargedAmount),
		CreditDiscountUsd:  httpface.UnitsToUSD(c.CreditDiscount),
		UnusedAmountUsd:    httpface.UnitsToUSD(c.UnusedAmount),
		GroupId:            c.GroupID,
		ConcurrencyFloor:   c.ConcurrencyFloor,
		GraceDays:          c.GraceDays,
		GrantTempBalanceId: c.GrantTempBalanceID,
		OrderId:            c.OrderID,
		PeriodStart:        c.PeriodStart,
		PeriodEnd:          c.PeriodEnd,
		IssuedAt:           c.IssuedAt,
		SettledAt:          c.SettledAt,
	}
	if c.ChangeKind != nil {
		kind := SubscriptionCycleChangeKind(*c.ChangeKind)
		out.ChangeKind = &kind
	}
	if c.CloseReason != nil {
		reason := SubscriptionCycleCloseReason(*c.CloseReason)
		out.CloseReason = &reason
	}
	return out
}

// userSubscriptionGrant 授信行 → 契约（nil = 无未收口周期 / 0 额周期 ⇒ JSON null）。
func userSubscriptionGrant(g *domain.TempBalance) *SubscriptionGrant {
	if g == nil {
		return nil
	}
	return &SubscriptionGrant{
		TempBalanceId: g.ID,
		AmountUsd:     httpface.UnitsToUSD(g.Amount),
		ExpiresAt:     g.ExpiresAt,
	}
}

// toAPIUserSubscriptionFromDetail 详情聚合 → 用户面契约。**只投影三块**：
// subscription / cycles / grant——events、actor、detail 在类型上就不存在
// （用户面运维字段的防线是生成类型，不是运行时白名单）。
func toAPIUserSubscriptionFromDetail(d *service.SubscriptionDetail) UserSubscription {
	out := UserSubscription{
		Subscription: toAPIUserSubscription(d.Subscription),
		Cycles:       make([]SubscriptionCycle, 0, len(d.Cycles)),
		Grant:        userSubscriptionGrant(d.Grant),
	}
	for _, c := range d.Cycles {
		out.Cycles = append(out.Cycles, toAPIUserSubscriptionCycle(c))
	}
	return out
}
