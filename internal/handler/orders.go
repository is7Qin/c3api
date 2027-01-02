// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// orders.go 支付订单管理面（spec 支付网关 §7-3，tag orders；paths **不带**
// /api/admin 前缀，路由由生成的 chi-server 提供）。
//
// 与 notify 面的关键区别：这里**绝不回 200 fail**。管理台要的是"这次动作成没成"，
// 所以按 §7-4 回 400/404/409/500/502/503；「已付款未入账」这类资损信号额外用
// 502 + `fail_reason` 机读字段表达（§8：sync/close 只与 notify **共用副作用**，
// 不共用网关语义）。

import (
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/pkg/logx"
)

// GetOrders 订单列表（全量；user_id/status/out_trade_no/created 区间筛选）。
// limit 默认 20、上限 100（service 侧归一，与 §7-3 一致）。
func (h *AdminAPI) GetOrders(w http.ResponseWriter, r *http.Request, params GetOrdersParams) {
	q := inputmodel.OrderQuery{
		UserID:      httpface.Deref(params.UserId),
		OutTradeNo:  httpface.Deref(params.OutTradeNo),
		CreatedFrom: params.CreatedFrom,
		CreatedTo:   params.CreatedTo,
		Limit:       int(httpface.Deref(params.Limit)),
		Offset:      int(httpface.Deref(params.Offset)),
	}
	if params.Status != nil {
		st := domain.OrderStatus(*params.Status)
		if !st.Valid() {
			// 生成器不校验 enum：非法状态必须 400，不能静默当成"不过滤"。
			httpface.WriteErr(w, http.StatusBadRequest, "invalid status")
			return
		}
		q.Status = &st
	}
	rows, total, err := h.svc.ListOrders(r.Context(), q)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := make([]OrderDetail, 0, len(rows))
	for _, o := range rows {
		out = append(out, toOrderDetail(o))
	}
	httpface.WriteJSON(w, http.StatusOK, OrderListResponse{Total: total, Rows: out})
}

// GetOrdersId 仅详情扩展人工凭证、精确金额与静态资格；不为列表逐单读凭证。
func (h *AdminAPI) GetOrdersId(w http.ResponseWriter, r *http.Request, id int64) {
	view, err := h.svc.GetAdminOrder(r.Context(), id)
	if err != nil {
		writeOrderCommandErr(w, err)
		return
	}
	o := &view.Detail.Order
	out := toOrderDetail(o)
	out.Kind = new(OrderDetailKind(o.Kind))
	out.ExactAmountUsd = new(httpface.FormatOrderUSDExact(o.CreditMilli))
	out.CanForcePay = &view.CanForcePay
	actions := make([]OrderAdminAction, 0, len(view.Detail.Actions))
	for _, a := range view.Detail.Actions {
		actions = append(actions, OrderAdminAction{
			Action: OrderAdminActionAction(a.Action), ActorId: a.ActorID, Reason: a.Reason,
			FromStatus: (*string)(a.FromStatus), ReceiptRef: a.ReceiptRef,
			BalanceLogId: a.BalanceLogID, BalanceLogCreatedAt: a.BalanceLogCreatedAt,
			OverrideUsed: a.OverrideUsed, CreatedAt: a.CreatedAt,
		})
	}
	out.AdminActions = &actions
	httpface.WriteJSON(w, http.StatusOK, out)
}

func (h *AdminAPI) PostOrdersManual(w http.ResponseWriter, r *http.Request) {
	var in ManualOrderRequest
	if !decodeOrderBody(r, &in, false) {
		writeOrderCommandErr(w, service.ErrInvalidInput)
		return
	}
	actor, ok := requireFundsActor(w, r)
	if !ok {
		return
	}
	receipt, err := h.svc.CreateManualOrder(r.Context(), actor, service.ManualOrderInput{
		Mode: string(in.Mode), UserID: in.UserId, AmountUSD: in.AmountUsd,
		ReceiptRef: in.ReceiptRef, BalanceLogID: in.BalanceLogId,
		Confirmation: service.OrderConfirmation{Password: httpface.Deref(in.Password), Reason: in.Reason},
	})
	writeOrderReceipt(w, receipt, err)
}

func (h *AdminAPI) PostOrdersIdForcePay(w http.ResponseWriter, r *http.Request, id int64) {
	var in ForcePayOrderRequest
	if !decodeOrderBody(r, &in, false) {
		writeOrderCommandErr(w, service.ErrInvalidInput)
		return
	}
	actor, ok := requireFundsActor(w, r)
	if !ok {
		return
	}
	receipt, err := h.svc.ForcePayOrder(r.Context(), actor, id, service.ForcePayInput{
		OrderNo: in.OrderNo, ExpectedStatus: domain.OrderStatus(in.ExpectedStatus), ReceiptRef: in.ReceiptRef,
		Confirmation: service.OrderConfirmation{Password: httpface.Deref(in.Password), Reason: in.Reason},
	})
	writeOrderReceipt(w, receipt, err)
}

func writeOrderReceipt(w http.ResponseWriter, receipt service.OrderReceipt, err error) {
	if err != nil {
		writeOrderCommandErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrderReceipt{Id: receipt.ID, OrderNo: receipt.OrderNo,
		Effect: OrderReceiptEffect(receipt.Effect), Replayed: receipt.Replayed})
}

// PostOrdersIdSync 手动查单（§7-3 sync 流程）：非 pending / 无查单能力 → 409；
// 查单故障或入账失败 → 502（订单不变，可人工处置）。
func (h *AdminAPI) PostOrdersIdSync(w http.ResponseWriter, r *http.Request, id int64) {
	res, err := h.svc.SyncOrder(r.Context(), id)
	if err != nil {
		h.writeOrderErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrderSyncResponse{
		Status:      OrderStatus(res.Order.Status),
		Credited:    res.Credited,
		AlreadyPaid: res.AlreadyPaid,
		Order:       toOrderDetail(res.Order),
	})
}

// PostOrdersIdClose 关单（§4-2 三态，force 的优先级写死在 service）：
//
//	paid → 不关单，处理成功返回 paid（credited 不表示订阅已发放），失败返回 502
//	非 paid → 200 {status: closed}（0 行 → 409）
func (h *AdminAPI) PostOrdersIdClose(w http.ResponseWriter, r *http.Request, id int64) {
	var in OrderCloseRequest
	if !decodeOrderBody(r, &in, true) {
		writeOrderCommandErr(w, service.ErrInvalidInput)
		return
	}
	var actor domain.FundsActor
	var force *service.OrderConfirmation
	if httpface.Deref(in.Force) {
		if in.Password == nil || in.Reason == nil {
			writeOrderCommandErr(w, service.ErrInvalidInput)
			return
		}
		var ok bool
		actor, ok = requireFundsActor(w, r)
		if !ok {
			return
		}
		force = &service.OrderConfirmation{Password: *in.Password, Reason: *in.Reason}
	} else if in.Password != nil || in.Reason != nil {
		writeOrderCommandErr(w, service.ErrInvalidInput)
		return
	}
	res, err := h.svc.CloseOrder(r.Context(), id, actor, force)
	if err != nil {
		writeOrderCommandErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrderCloseResponse{
		Status:   OrderStatus(res.Status),
		Credited: res.Credited,
		Order:    toOrderDetail(res.Order),
	})
}

// PostOrdersIdResolve 标记人工处置完成（§7-3 / F48）：写 resolved_at，防止同一
// 订单被补两次（已标记 → 409，B41）。补码本身仍走兑换码生成（created_by=admin）。
func (h *AdminAPI) PostOrdersIdResolve(w http.ResponseWriter, r *http.Request, id int64) {
	o, err := h.svc.ResolveOrder(r.Context(), id)
	if err != nil {
		h.writeOrderErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, OrderResolveResponse{Resolved: true, Order: toOrderDetail(o)})
}

// 不复原含口令的正文。拒绝重复键、未知键、非法 UTF-8 和显式 null（不能等价于未提供）。
func decodeOrderBody(r *http.Request, dst any, allowEmpty bool) bool {
	if r.URL.RawQuery != "" {
		return false
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 4096))
	if err != nil {
		return false
	}
	if len(body) == 0 {
		return allowEmpty
	}
	if json.Unmarshal(body, dst, json.RejectUnknownMembers(true)) != nil {
		return false
	}
	var fields map[string]any
	if json.Unmarshal(body, &fields) != nil || fields == nil {
		return false
	}
	for _, value := range fields {
		if value == nil {
			return false
		}
	}
	return true
}

// 人工写只接受服务层归一后的哨兵，不能把错误链里的输入、商户或 SQL 详情写到响应。
func writeOrderCommandErr(w http.ResponseWriter, err error) {
	switch err {
	case service.ErrInvalidInput:
		httpface.WriteErr(w, http.StatusBadRequest, "invalid order request")
	case service.ErrForbidden:
		httpface.WriteErr(w, http.StatusForbidden, "order confirmation failed")
	case service.ErrNotFound:
		httpface.WriteErr(w, http.StatusNotFound, "order or user not found")
	case service.ErrConflict:
		httpface.WriteErr(w, http.StatusConflict, "order conflict")
	case service.ErrTooManyRequests:
		httpface.WriteErr(w, http.StatusTooManyRequests, "too many order confirmations")
	case service.ErrUnavailable:
		httpface.WriteErr(w, http.StatusServiceUnavailable, "order service unavailable")
	default:
		if errors.Is(err, service.ErrUpstream) {
			out := map[string]string{"error": "order payment failed"}
			if reason := service.OrderFailReason(err); isOrderSignalReason(reason) {
				out["fail_reason"] = reason
			}
			httpface.WriteJSON(w, http.StatusBadGateway, out)
			return
		}
		httpface.WriteErr(w, http.StatusInternalServerError, "internal error")
	}
}

// writeOrderErr 管理面订单端点的错误映射（§7-4 + §8 的共用副作用）：
//
//	fail_reason ∈ {provider, amount, status, closed, user} → 502 + fail_reason
//	   ——「钱已收/可疑，但这次没入账」，管理台据此提示改用 sync 或人工补账；
//	其余 → 统一表 httpface.WriteServiceErr（400/404/409/500/502/503）。
//
// 顺序不能反：ErrConflict 在 service.OrderFailReason 里归为 internal（因为它对
// notify 面意味着 5xx），但在管理面它必须先是 409（状态冲突）。
func (h *AdminAPI) writeOrderErr(w http.ResponseWriter, err error) {
	reason := service.OrderFailReason(err)
	if !isOrderSignalReason(reason) {
		httpface.WriteServiceErr(w, err)
		return
	}
	if reason == domain.OrderFailReasonClosed {
		// closed 分支的拒绝必须留 ERROR 日志（§4-2/B11）：这是"已付款未入账"。
		h.log.Error("orders: paid but order is closed (manual follow-up required)",
			logx.String("reason", reason), logx.Error(err))
	}
	httpface.WriteJSON(w, http.StatusBadGateway, map[string]any{
		"error":       err.Error(),
		"fail_reason": reason,
	})
}

// isOrderSignalReason 报告该 fail_reason 是否属于"可判定但没入账"的信号族
// （internal 不算：它要么已由 ErrConflict/ErrUpstream 映射成 409/502，要么是
// 真内部错误 → 500）。
func isOrderSignalReason(reason string) bool {
	switch reason {
	case domain.OrderFailReasonProvider,
		domain.OrderFailReasonAmount,
		domain.OrderFailReasonStatus,
		domain.OrderFailReasonClosed,
		domain.OrderFailReasonUser:
		return true
	}
	return false
}

// toOrderDetail 领域订单 → 管理面契约（金额全部走定点字符串，整数账本字段并存）。
func toOrderDetail(o *domain.Order) OrderDetail {
	return OrderDetail{
		Id:               o.ID,
		OrderNo:          o.OutTradeNo,
		UserId:           o.UserID,
		Provider:         string(o.Provider),
		AccountKey:       o.AccountKey,
		PayType:          o.PayType,
		Status:           OrderStatus(o.Status),
		AmountUsd:        httpface.FormatUSDFromMilli(o.CreditMilli),
		PayAmount:        httpface.FormatMinor(o.PayMinor),
		Currency:         o.Currency,
		Rate:             httpface.FormatRateMicro(o.RateMicro),
		CreditMilli:      o.CreditMilli,
		PayMinor:         o.PayMinor,
		TradeNo:          o.TradeNo,
		RedemptionCodeId: o.RedemptionCodeID,
		RawNotify:        o.RawNotify,
		FailReason:       o.FailReason,
		FailCount:        o.FailCount,
		LastNotifyAt:     o.LastNotifyAt,
		ResolvedAt:       o.ResolvedAt,
		CreatedAt:        o.CreatedAt,
		PaidAt:           o.PaidAt,
		ExpiresAt:        o.ExpiresAt,
	}
}
