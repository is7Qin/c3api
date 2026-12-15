// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// subscriptions.go 是订阅制**管理面**的 14 个端点（spec `subscription-api` D2b §4.1；
// 设计 `subscription-plans` v14 §13）。契约唯一来源是 `openapi/openapi.yaml` 的
// tag `subscriptions`（路径不带 /api/admin 前缀，由 `AdminAPI.Router` 的
// BaseURL 拼接；鉴权由 `internal/server` 的 adminAuth 组自动覆盖，本层零鉴权代码）。
//
// # 三条边界（与 D2a 的业务面分工）
//
//  1. **金额只在边界换算**：契约面是 USD `number`（`format: double` ⇒ float64），
//     内部/DB 恒「单位」（1e-9 USD）。入参经 `httpface.USDToUnits`、出参经
//     `httpface.UnitsToUSD`，**本文件不做任何 clamp/截断**：`price_usd:1e300` 让
//     `USDToUnits` 溢出成 MinInt64 ⇒ service 的 `price < 0` 判据给出 400
//     （fail-closed）；自行钳制会把它静默变成"最大合法值"，那是资损级静默。
//  2. **业务判定全部在 service**：本文件只做 JSON 解码、DTO 投影与分页参数搬运。
//     状态映射走 `httpface.WriteServiceErr`（唯一一份；service 哨兵已展开成
//     400/404/409/503）。`cancel` 与 `revoke` 是**同一动作的两个端点别名**，
//     都调 `RevokeSubscription`（设计 v14 注 2），语义与幂等性由 service 保证。
//  3. **`plan`/`grant` 为 null 时不得省略 key**：生成的 `SubscriptionDetail.Plan/Grant`
//     是 required+nullable ⇒ 指针无 `omitempty`，JSON 恒出现（design §11 第 2 条）。
//
// 子面读法（`ListSubscriptions` 无 plan_id 谓词，`include_deleted` 管理面缺省 true）
// 见 `internal/inputmodel/subscription.go` 的类型注释——本层不复制谓词。

import (
	"encoding/json"
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/service"
)

// validSubscriptionID 校验路径里的订阅/套餐 id（spec §4.4：`id` 非法 ⇒ **400**，
// 不落到 404/500）。非数字由生成路由的绑定层直接 400（ErrorHandlerFunc），这里只兜
// `<= 0`：0/负数不是合法主键，让它走到 service 只会得到一条误导性的 404
// （"这个套餐不存在"），而真正的答案是"你给的 id 不合法"。
//
// 只用于**管理面**：用户面的非本人/不存在一律 404（不泄露存在性，spec §6）。
func validSubscriptionID(w http.ResponseWriter, id int64) bool {
	if id <= 0 {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid id")
		return false
	}
	return true
}

// validCycleIndex 校验路径里的周期槽号（`…/cycles/{n}`）：负数不是合法槽号
// （槽号从 0 起），交给 service 只会得到一条误导性的 409（"这一格没有未收口周期"），
// 而真正的答案是"你给的槽号不合法"——与 `validSubscriptionID` 同一条纪律。
func validCycleIndex(w http.ResponseWriter, n int) bool {
	if n < 0 {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid cycle index")
		return false
	}
	return true
}

// decodeRequiredScalarInput 严格解码 body，并强制这些**标量**键在原始 JSON 里出现
// **且不是显式 `null`**。
//
// 为什么需要它：schema 的 `required` 不是运行时校验（`httpface.Decode` 只拒未知键），
// 而 bool/number 的「键缺席」「显式 `null`」与「显式零值」解码后**无法区分** ⇒ 用零值
// 兜底会静默改语义：
//   - `SubscriptionPlanInput.enabled` 缺席或为 `null` ⇒ 一个"要上架"的套餐被建成
//     **下架**（用户面目录里看不见，运营以为建成功了）；
//   - `PatchSubscriptionCycleRequest.granted_amount_usd` 缺席或为 `null` ⇒ 本期授信被
//     **清零**（用户下一次请求就花不出去），却回 200 让人以为改成功了。
//
// 显式零值（`false` / `0`）仍然合法——那是真实意图（"先建后上架"/"这一期不给授信"）；
// 显式 `null` 与键缺席**同罪**（`json.Unmarshal(null, &bool)` / `&number` 都是静默
// no-op，写面契约里 `null` 不是"给零值"的意思，是"没给"）。整体 body 为 `null`（顶层
// 不是对象）同样落到这里 —— 键当然不存在 ⇒ 400，不会退化成"全零值入参"。
//
// 判据只能看原始键（`httpface.HasNonNullJSONKey`：出现且值不是 `null`），故先
// `DecodeRaw` 再看键，最后才走结构校验。三处调用：`PostSubscriptionPlans` /
// `PutSubscriptionPlan`（`enabled`）与 `PatchSubscriptionCycle`（`granted_amount_usd`）。
func decodeRequiredScalarInput[T any](w http.ResponseWriter, r *http.Request, keys ...string) (T, bool) {
	var in T
	body, err := httpface.DecodeRaw(r)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return in, false
	}
	for _, key := range keys {
		// 键缺席与显式 `null` 同一文案：对"必填标量"而言两者都是"没给"，
		// 分文案只会让调用方以为 `null` 有独立语义。
		ok, err := httpface.HasNonNullJSONKey(body, key)
		if err != nil {
			httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return in, false
		}
		if !ok {
			httpface.WriteErr(w, http.StatusBadRequest, key+" is required")
			return in, false
		}
	}
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return in, false
	}
	return in, true
}

// --- 套餐目录 CRUD ---

// GetSubscriptionPlans 套餐目录列表（管理面含停用与软删）。
//
// `include_deleted` 缺省 **true**（管理面要能看到已软删的行才能排错/审计）；
// 显式 `include_deleted=false` 也不排除停用行（`enabled` 才是启停过滤）。
//
// **软删不可逆**：本切片没有恢复端点（`DELETE` 只写 `deleted_at`），且
// `subscription_plans_name_key` 是普通唯一索引 ⇒ 被软删的名字**永久占用**，同名套餐
// 再也建不出来。管理面能看到软删行是为了审计与"名字为什么冲突"，不是"能恢复"。
func (h *AdminAPI) GetSubscriptionPlans(w http.ResponseWriter, r *http.Request, params GetSubscriptionPlansParams) {
	lq, err := pageToQuery(params.Page, params.PageSize)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	includeDeleted := true
	if params.IncludeDeleted != nil {
		includeDeleted = *params.IncludeDeleted
	}
	plans, total, err := h.svc.ListSubscriptionPlans(r.Context(), inputmodel.PlanListQuery{
		Name:           httpface.Deref(params.Search),
		Enabled:        params.Enabled,
		IncludeDeleted: includeDeleted,
		Limit:          lq.Limit,
		Offset:         lq.Offset,
	})
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := make([]SubscriptionPlan, 0, len(plans))
	for _, p := range plans {
		out = append(out, toAPISubscriptionPlan(p))
	}
	httpface.WriteJSON(w, http.StatusOK, SubscriptionPlanList{Items: out, Total: total})
}

// PostSubscriptionPlans 建套餐（201；name 唯一冲突 ⇒ 409，周期/金额越界 ⇒ 400）。
func (h *AdminAPI) PostSubscriptionPlans(w http.ResponseWriter, r *http.Request) {
	// `enabled` 必须**在场**（bool 的缺席与 false 同形，见 `decodeRequiredScalarInput`）。
	in, ok := decodeRequiredScalarInput[SubscriptionPlanInput](w, r, "enabled")
	if !ok {
		return
	}
	plan, err := h.svc.CreateSubscriptionPlan(r.Context(), subscriptionPlanInput(in))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusCreated, toAPISubscriptionPlan(plan))
}

// GetSubscriptionPlan 套餐详情（**含软删行**：存量订阅的 plan_id 仍指向它）。
func (h *AdminAPI) GetSubscriptionPlan(w http.ResponseWriter, r *http.Request, id int64) {
	if !validSubscriptionID(w, id) {
		return
	}
	plan, err := h.svc.GetSubscriptionPlan(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPISubscriptionPlan(plan))
}

// PutSubscriptionPlan 改套餐（整体替换可变列；软删行不许改 ⇒ 400）。
func (h *AdminAPI) PutSubscriptionPlan(w http.ResponseWriter, r *http.Request, id int64) {
	if !validSubscriptionID(w, id) {
		return
	}
	in, ok := decodeRequiredScalarInput[SubscriptionPlanInput](w, r, "enabled")
	if !ok {
		return
	}
	plan, err := h.svc.UpdateSubscriptionPlan(r.Context(), id, subscriptionPlanInput(in))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPISubscriptionPlan(plan))
}

// DeleteSubscriptionPlan 软删套餐（204 无 body；没有硬删入口——四表的 plan_id 是
// NO ACTION 外键，硬删会让历史订阅 23503）。
//
// 软删**不可逆**：没有恢复端点，且 `subscription_plans_name_key` 是普通唯一索引
// （不含 `deleted_at` 谓词）⇒ 名字被永久占用，同名套餐此后一律 409。
func (h *AdminAPI) DeleteSubscriptionPlan(w http.ResponseWriter, r *http.Request, id int64) {
	if !validSubscriptionID(w, id) {
		return
	}
	if err := h.svc.DeleteSubscriptionPlan(r.Context(), id); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- 订阅列表 / 详情 ---

// GetSubscriptions 订阅列表（用户/状态/创建时间窗）。
//
// **没有 `plan_id` 谓词**：D2a 的 `SubscriptionListQuery` 只有 UserID/Status/
// CreatedFrom/CreatedTo 四轴（多条订阅可能同 plan，按 plan 过滤属报表面，见 F 切片）。
// `status` 的合法性由 service 判（未知值 ⇒ 400），本层不复制词表。
func (h *AdminAPI) GetSubscriptions(w http.ResponseWriter, r *http.Request, params GetSubscriptionsParams) {
	lq, err := pageToQuery(params.Page, params.PageSize)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	q := inputmodel.SubscriptionListQuery{
		UserID:      httpface.Deref(params.UserId),
		CreatedFrom: params.CreatedFrom,
		CreatedTo:   params.CreatedTo,
		Limit:       lq.Limit,
		Offset:      lq.Offset,
	}
	if params.Status != nil {
		st := domain.SubscriptionStatus(*params.Status)
		q.Status = &st
	}
	subs, total, err := h.svc.ListSubscriptions(r.Context(), q)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := make([]Subscription, 0, len(subs))
	for _, s := range subs {
		out = append(out, toAPISubscription(s))
	}
	httpface.WriteJSON(w, http.StatusOK, SubscriptionList{Items: out, Total: total})
}

// GetSubscription 订阅详情（条款 + 周期历史 + 事件时间线 + 当前授信余额）。
func (h *AdminAPI) GetSubscription(w http.ResponseWriter, r *http.Request, id int64) {
	if !validSubscriptionID(w, id) {
		return
	}
	detail, err := h.svc.GetSubscription(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPISubscriptionDetail(detail))
}

// PostSubscriptions 后台开通（`source='admin'`、免单无订单；201）。
//
// `starts_at` **必填**：它是锚点时刻（`period_start = B_0 = starts_at`），缺省或
// 非法时**不得**默认 now——那会把"计划下月开通"静默变成"现在就开通并发一期授信"
// （design §11 第 3 条）。schema 的 required 不构成运行时校验（严格解码只拒未知键），
// 故这里显式判零值。
func (h *AdminAPI) PostSubscriptions(w http.ResponseWriter, r *http.Request) {
	var in PostSubscriptionsRequest
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if in.StartsAt.IsZero() {
		httpface.WriteErr(w, http.StatusBadRequest, "starts_at is required")
		return
	}
	sub, err := h.svc.CreateSubscription(r.Context(), service.AdminSubscriptionInput{
		UserID:    in.UserId,
		PlanID:    in.PlanId,
		StartsAt:  in.StartsAt,
		AutoRenew: httpface.Deref(in.AutoRenew),
		ActorID:   createdBy(r),
	})
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusCreated, toAPISubscription(sub))
}

// --- 变更面 ---

// PatchSubscription 改条款（**七字段全量替换**：service 逐字段赋值，缺席即零值 ⇒
// 契约把七字段都标成 required，缺任何一个都不该被理解成"保持不变"）。不改当前
// 周期行与授信（那是 `PATCH …/cycles/{n}` 的职责）。
func (h *AdminAPI) PatchSubscription(w http.ResponseWriter, r *http.Request, id int64) {
	if !validSubscriptionID(w, id) {
		return
	}
	var in PatchSubscriptionRequest
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	sub, err := h.svc.PatchSubscriptionTerms(r.Context(), id, service.SubscriptionTermsInput{
		PeriodKind:       string(in.PeriodKind),
		PeriodCount:      in.PeriodCount,
		Price:            httpface.USDToUnits(in.PriceUsd),
		Allowance:        httpface.USDToUnits(in.AllowanceUsd),
		GroupID:          in.GroupId,
		ConcurrencyFloor: in.ConcurrencyFloor,
		GraceDays:        in.GraceDays,
	}, createdBy(r))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPISubscription(sub))
}

// PatchSubscriptionCycle 改**本期**额度（只改这一期：周期行 granted_amount 与授信
// 行金额同事务；不动条款 ⇒ 下一期回到套餐值）。已收口或 0 额周期 ⇒ 409。
func (h *AdminAPI) PatchSubscriptionCycle(w http.ResponseWriter, r *http.Request, id int64, n int) {
	if !validSubscriptionID(w, id) || !validCycleIndex(w, n) {
		return
	}
	in, ok := decodeRequiredScalarInput[PatchSubscriptionCycleRequest](w, r, "granted_amount_usd")
	if !ok {
		return
	}
	cycle, err := h.svc.PatchSubscriptionCycle(r.Context(), id, n,
		httpface.USDToUnits(in.GrantedAmountUsd), createdBy(r))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPISubscriptionCycle(cycle))
}

// PostSubscriptionGrant 补发一个周期（幂等；时机不合 ⇒ 409）。
//
// `skipped`（整期已过 / 折算不足）**不是错误**：没有周期行可返回，响应里
// `cycle: null`，证据是 service 已写的 `cycle_skipped` 事件。
func (h *AdminAPI) PostSubscriptionGrant(w http.ResponseWriter, r *http.Request, id int64) {
	if !validSubscriptionID(w, id) {
		return
	}
	outcome, cycle, err := h.svc.GrantSubscriptionCycle(r.Context(), id, createdBy(r))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	resp := PostSubscriptionGrantResponse{Outcome: PostSubscriptionGrantResponseOutcome(outcome)}
	if cycle != nil {
		c := toAPISubscriptionCycle(cycle)
		resp.Cycle = &c
	}
	httpface.WriteJSON(w, http.StatusOK, resp)
}

// PostSubscriptionCancel 立即终止 = 吊销的**别名**（设计 v14 注 2：两者是同一动作，
// 都调 `RevokeSubscription`；幂等，已吊销 ⇒ 原样返回且不重复写事件）。
func (h *AdminAPI) PostSubscriptionCancel(w http.ResponseWriter, r *http.Request, id int64) {
	h.revokeSubscription(w, r, id)
}

// PostSubscriptionRevoke 吊销（与 cancel 同一实现；两个端点保留是因为设计 §13 与
// 前端术语都用 revoke，而运营口径常说 cancel）。
func (h *AdminAPI) PostSubscriptionRevoke(w http.ResponseWriter, r *http.Request, id int64) {
	h.revokeSubscription(w, r, id)
}

// revokeSubscription 是 cancel/revoke 两个端点的**唯一**实现（避免两份投影分叉）。
func (h *AdminAPI) revokeSubscription(w http.ResponseWriter, r *http.Request, id int64) {
	if !validSubscriptionID(w, id) {
		return
	}
	sub, err := h.svc.RevokeSubscription(r.Context(), id, createdBy(r))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPISubscription(sub))
}

// PostSubscriptionChange 升级到目标套餐（**仅升级**：降级 ⇒ 400
// `downgrade_not_allowed`、余额不足 ⇒ 400 `insufficient_balance`；非 active 或不在
// 期内 ⇒ 409）。降级只在到期后重新订阅（设计 §7.5 / §13 的 D3 口径）。
func (h *AdminAPI) PostSubscriptionChange(w http.ResponseWriter, r *http.Request, id int64) {
	if !validSubscriptionID(w, id) {
		return
	}
	var in PostSubscriptionChangeRequest
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	sub, err := h.svc.ChangeSubscription(r.Context(), id, in.TargetPlanId, createdBy(r))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPISubscription(sub))
}

// --- 领域对象 → 契约类型（金额单位 → USD 只在三个 toAPI* 里换算） ---

// subscriptionPlanInput 契约入参 → service 入参（USD → 单位，无 clamp）。
func subscriptionPlanInput(in SubscriptionPlanInput) service.SubscriptionPlanInput {
	return service.SubscriptionPlanInput{
		SubscriptionTermsInput: service.SubscriptionTermsInput{
			PeriodKind:       string(in.PeriodKind),
			PeriodCount:      in.PeriodCount,
			Price:            httpface.USDToUnits(in.PriceUsd),
			Allowance:        httpface.USDToUnits(in.AllowanceUsd),
			GroupID:          in.GroupId,
			ConcurrencyFloor: in.ConcurrencyFloor,
			GraceDays:        in.GraceDays,
		},
		Name:                in.Name,
		Description:         httpface.Deref(in.Description),
		RenewAtCurrentPrice: in.RenewAtCurrentPrice,
		Enabled:             in.Enabled,
		Sort:                in.Sort,
	}
}

func toAPISubscriptionPlan(p *domain.SubscriptionPlan) SubscriptionPlan {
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

func toAPISubscription(s *domain.Subscription) Subscription {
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

func toAPISubscriptionCycle(c *domain.SubscriptionCycle) SubscriptionCycle {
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

func toAPISubscriptionCycles(cycles []*domain.SubscriptionCycle) []SubscriptionCycle {
	out := make([]SubscriptionCycle, 0, len(cycles))
	for _, c := range cycles {
		out = append(out, toAPISubscriptionCycle(c))
	}
	return out
}

// toAPISubscriptionEvent 事件行 → 契约（`detail` 是 jsonb 审计旁注：service 用
// json.Marshal 写入受控 map，解不开只可能来自外部改坏行——降级为 null 而不是让
// 整个详情页 500；`action` 是**开放词表**，不加 enum）。
func toAPISubscriptionEvent(e *domain.SubscriptionEvent) SubscriptionEvent {
	out := SubscriptionEvent{
		Id:         e.ID,
		Action:     e.Action,
		ActorKind:  SubscriptionEventActorKind(e.ActorKind),
		ActorId:    e.ActorID,
		CycleIndex: e.CycleIndex,
		CreatedAt:  e.CreatedAt,
	}
	if len(e.Detail) > 0 {
		detail := map[string]any{}
		if err := json.Unmarshal(e.Detail, &detail); err == nil {
			out.Detail = &detail
		}
	}
	return out
}

func toAPISubscriptionEvents(events []*domain.SubscriptionEvent) []SubscriptionEvent {
	out := make([]SubscriptionEvent, 0, len(events))
	for _, e := range events {
		out = append(out, toAPISubscriptionEvent(e))
	}
	return out
}

// subscriptionGrant 授信行 → 契约（nil = 没有未收口周期，或该周期 0 额 ⇒ JSON null）。
func subscriptionGrant(g *domain.TempBalance) *SubscriptionGrant {
	if g == nil {
		return nil
	}
	return &SubscriptionGrant{
		TempBalanceId: g.ID,
		AmountUsd:     httpface.UnitsToUSD(g.Amount),
		ExpiresAt:     g.ExpiresAt,
	}
}

// toAPISubscriptionDetail 详情聚合 → 契约：`plan` 缺失（历史/人工清理）与 `grant`
// 缺失（无未收口周期）都是 null，不是省略（design §11 第 2 条）。
func toAPISubscriptionDetail(d *service.SubscriptionDetail) SubscriptionDetail {
	out := SubscriptionDetail{
		Subscription: toAPISubscription(d.Subscription),
		Cycles:       toAPISubscriptionCycles(d.Cycles),
		Events:       toAPISubscriptionEvents(d.Events),
		Grant:        subscriptionGrant(d.Grant),
	}
	if d.Plan != nil {
		plan := toAPISubscriptionPlan(d.Plan)
		out.Plan = &plan
	}
	return out
}
