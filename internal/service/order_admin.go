// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/pgretry"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/storeerr"
)

type OrderConfirmation struct{ Password, Reason string }

type ForcePayInput struct {
	OrderNo        string
	ExpectedStatus domain.OrderStatus
	ReceiptRef     string
	Confirmation   OrderConfirmation
}

type ManualOrderInput struct {
	Mode                  string
	UserID                int64
	AmountUSD, ReceiptRef string
	BalanceLogID          *int64
	Confirmation          OrderConfirmation
}

type OrderReceipt struct {
	ID              int64
	OrderNo, Effect string
	Replayed        bool
}

type AdminOrderView struct {
	Detail      domain.AdminOrder
	CanForcePay bool
}

func (s *Service) GetAdminOrder(ctx context.Context, id int64) (*AdminOrderView, error) {
	if id <= 0 {
		return nil, ErrInvalidInput
	}
	detail, err := s.store.GetAdminOrder(ctx, id)
	if err != nil {
		return nil, orderAdminError(err)
	}
	return &AdminOrderView{Detail: *detail, CanForcePay: s.canForcePay(&detail.Order)}, nil
}

// canForcePay 只看 raw 订单快照与协议能力。动态资格须由收款事务持锁复核。
func (s *Service) canForcePay(o *domain.Order) bool {
	if o.ResolvedAt != nil || o.RedemptionCodeID != nil || o.PaidAt != nil || o.UserID <= 0 ||
		strings.TrimSpace(o.AccountKey) == "" || o.Provider == "manual" || o.Provider == "balance" {
		return false
	}
	p, ok := s.paymentRegistry.Get(o.Provider)
	if !ok {
		return false
	}
	if _, hosted := p.(domain.CheckoutCreator); hosted && (o.TradeNo == nil || strings.TrimSpace(*o.TradeNo) == "") {
		return false
	}
	switch o.Kind {
	case domain.OrderKindTopup:
		return o.Status == domain.OrderStatusPending || o.Status == domain.OrderStatusClosed
	case domain.OrderKindSubscription:
		return o.Status == domain.OrderStatusPending && o.SubscriptionID != nil && *o.SubscriptionID > 0 &&
			o.CycleIndex != nil && *o.CycleIndex == 0 && o.Segment != nil && *o.Segment == 0
	default:
		return false
	}
}

// adminOrderCommand 是进入交易的全部输入。仅保存已校验的意图，不含复核口令。
type adminOrderCommand struct {
	action, ref, reason string
	id                  int64
	orderNo             string
	expected            domain.OrderStatus
	userID, cents       int64
	balanceLogID        *int64
}

func (s *Service) ForcePayOrder(ctx context.Context, actor domain.FundsActor, id int64, in ForcePayInput) (OrderReceipt, error) {
	if id <= 0 || strings.TrimSpace(in.OrderNo) == "" ||
		(in.ExpectedStatus != domain.OrderStatusPending && in.ExpectedStatus != domain.OrderStatusClosed) {
		return OrderReceipt{}, ErrInvalidInput
	}
	return s.confirmAdminOrder(ctx, actor, adminOrderCommand{action: domain.OrderActionForcePay,
		id: id, orderNo: in.OrderNo, expected: in.ExpectedStatus, ref: in.ReceiptRef}, in.Confirmation)
}

func (s *Service) CreateManualOrder(ctx context.Context, actor domain.FundsActor, in ManualOrderInput) (OrderReceipt, error) {
	cents, err := parseUSDAmount(in.AmountUSD)
	if err != nil || in.UserID <= 0 {
		return OrderReceipt{}, ErrInvalidInput
	}
	cmd := adminOrderCommand{userID: in.UserID, cents: cents, ref: in.ReceiptRef}
	switch in.Mode {
	case "credit":
		if in.BalanceLogID != nil {
			return OrderReceipt{}, ErrInvalidInput
		}
		cmd.action = domain.OrderActionManualCredit
	case "link_adjustment":
		if in.BalanceLogID == nil || *in.BalanceLogID <= 0 {
			return OrderReceipt{}, ErrInvalidInput
		}
		cmd.action, cmd.balanceLogID = domain.OrderActionManualLink, new(*in.BalanceLogID)
	default:
		return OrderReceipt{}, ErrInvalidInput
	}
	return s.confirmAdminOrder(ctx, actor, cmd, in.Confirmation)
}

func normalizeOrderReason(raw string) (string, error) {
	reason := strings.TrimSpace(raw)
	if reason == "" || !utf8.ValidString(reason) || utf8.RuneCountInString(reason) > 256 || strings.IndexFunc(reason, unicode.IsControl) >= 0 {
		return "", ErrInvalidInput
	}
	return reason, nil
}

// 必须在大写前限制 ASCII，Unicode 大小写折叠可能把非法字符变成有效凭证号。
var receiptRefPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,15}:[A-Za-z0-9][A-Za-z0-9._/-]{0,79}$`)

func (s *Service) confirmAdminOrder(ctx context.Context, actor domain.FundsActor, cmd adminOrderCommand, c OrderConfirmation) (OrderReceipt, error) {
	cmd.ref = strings.TrimSpace(cmd.ref)
	reason, err := normalizeOrderReason(c.Reason)
	if err != nil || !receiptRefPattern.MatchString(cmd.ref) {
		return OrderReceipt{}, ErrInvalidInput
	}
	cmd.reason, cmd.ref = reason, strings.ToUpper(cmd.ref)
	if err := s.verifyOrderOperator(ctx, actor, c.Password); err != nil {
		return OrderReceipt{}, err
	}
	return s.settleAdminOrder(ctx, actor, cmd)
}

// recheckOrderWinner 让首写回滚（包括临时订单）。只再核对一次并发赢家，不再写入。
type recheckOrderWinner struct{ error }

func (s *Service) settleAdminOrder(ctx context.Context, actor domain.FundsActor, cmd adminOrderCommand) (OrderReceipt, error) {
	var fallback error
	for attempt := 1; ; attempt++ {
		var result OrderReceipt
		err := s.store.WithTx(ctx, func(tx repository.TxStore) error {
			var o *domain.Order
			var err error
			if cmd.id != 0 && fallback == nil {
				o, err = tx.LockAdminOrder(ctx, cmd.id)
				if err != nil {
					return err
				}
			}
			// 必须是等订单锁后的独立语句。已提交的凭证先于状态、支付开关和受益人资格。
			prior, err := tx.GetOrderReceipt(ctx, cmd.ref)
			if err != nil {
				return err
			}
			if prior != nil || fallback != nil {
				if err := tx.LockOrderUsers(ctx, actor, 0); err != nil {
					return err
				}
				if prior == nil {
					return fallback
				}
				if !cmd.matches(actor.UserID, prior) {
					return ErrConflict
				}
				o = &prior.Order
			} else {
				o, err = s.writeAdminOrderTx(ctx, tx, actor, cmd, o)
				if err != nil {
					return err
				}
			}
			result = OrderReceipt{ID: o.ID, OrderNo: o.OutTradeNo, Replayed: prior != nil, Effect: "balance_credited"}
			if cmd.action == domain.OrderActionManualLink {
				result.Effect = "existing_credit_linked"
			} else if o.Kind == domain.OrderKindSubscription {
				result.Effect = "subscription_issued"
			}
			return nil
		})
		if err == nil {
			if !result.Replayed && cmd.action != domain.OrderActionManualLink {
				s.publishOrderFulfillment(ctx)
			}
			return result, nil
		}
		if fallback == nil && ctx.Err() == nil {
			if recheck, ok := errors.AsType[recheckOrderWinner](err); ok {
				fallback = recheck.error
				continue
			}
			_, collision := errors.AsType[orderCollision](err)
			if attempt < completeOrderAttempts && (collision || pgretry.IsRetryableTxErr(err)) {
				continue
			}
		}
		return OrderReceipt{}, orderAdminError(err)
	}
}

func (cmd adminOrderCommand) matches(actorID int64, prior *domain.AdminOrder) bool {
	if len(prior.Actions) != 1 {
		return false
	}
	a, o := prior.Actions[0], &prior.Order
	if a.ActorID != actorID || a.Action != cmd.action || a.Reason != cmd.reason || a.ReceiptRef == nil || *a.ReceiptRef != cmd.ref {
		return false
	}
	if cmd.action == domain.OrderActionForcePay {
		return o.ID == cmd.id && o.OutTradeNo == cmd.orderNo && a.FromStatus != nil && *a.FromStatus == cmd.expected
	}
	if o.UserID != cmd.userID || o.PayMinor != cmd.cents {
		return false
	}
	if cmd.balanceLogID == nil {
		return a.BalanceLogID == nil
	}
	return a.BalanceLogID != nil && *a.BalanceLogID == *cmd.balanceLogID
}

func (s *Service) writeAdminOrderTx(ctx context.Context, tx repository.TxStore, actor domain.FundsActor, cmd adminOrderCommand, o *domain.Order) (*domain.Order, error) {
	a := domain.OrderAdminAction{ActorID: actor.UserID, Action: cmd.action, Reason: cmd.reason, ReceiptRef: &cmd.ref, BalanceLogID: cmd.balanceLogID}
	var sub *domain.Subscription
	var err error
	if cmd.action == domain.OrderActionForcePay {
		if o.ID != cmd.id || o.OutTradeNo != cmd.orderNo || o.Status != cmd.expected || !s.canForcePay(o) {
			return nil, ErrConflict
		}
		a.FromStatus = &cmd.expected
		if o.Kind == domain.OrderKindSubscription {
			sub, err = lockFirstPurchaseTx(ctx, tx, o)
			if err != nil {
				return nil, err
			}
		}
	} else {
		if !s.PaymentEnabled() {
			return nil, recheckOrderWinner{ErrUnavailable}
		}
		no, err := randomOrderNo(time.Now())
		if err != nil {
			return nil, err
		}
		o, err = tx.InsertManualOrder(ctx, &domain.Order{OutTradeNo: no, UserID: cmd.userID,
			PayMinor: cmd.cents, CreditMilli: quoteCreditMilli(cmd.cents)})
		if err != nil {
			if pg, ok := errors.AsType[*pgconn.PgError](err); ok && pg.ConstraintName == "orders_out_trade_no_key" && repository.IsUniqueViolation(err) {
				return nil, orderCollision{err}
			}
			return nil, err
		}
	}
	if err := tx.LockOrderUsers(ctx, actor, o.UserID); err != nil {
		if cmd.id == 0 && (errors.Is(err, storeerr.ErrNotFound) || errors.Is(err, domain.ErrUserUnavailable)) {
			return nil, recheckOrderWinner{err}
		}
		return nil, err
	}
	if cmd.balanceLogID != nil {
		log, err := tx.GetOrderAdjustment(ctx, *cmd.balanceLogID)
		if errors.Is(err, storeerr.ErrNotFound) {
			return nil, ErrConflict
		}
		if err != nil {
			return nil, err
		}
		if log.UserID != o.UserID || log.Source != domain.BalanceSourceAdminAdjust || log.Amount <= 0 || log.Amount != o.CreditMilli {
			return nil, ErrConflict
		}
	}
	a.OrderID = o.ID
	claimed, err := tx.ClaimOrderAction(ctx, a)
	if err != nil {
		return nil, err
	}
	if !claimed {
		return nil, recheckOrderWinner{ErrConflict}
	}
	var codeID *int64
	switch {
	case sub != nil:
		outcome, err := s.issueTx(ctx, tx, sub, 0, 0, &o.ID, o.CreditMilli, domain.SubscriptionActorAdmin, actor.UserID, s.subscriptionNow())
		if err != nil {
			return nil, err
		}
		if outcome != IssueOutcomeIssued {
			return nil, ErrConflict
		}
	case cmd.action != domain.OrderActionManualLink:
		code, err := newOrderCode()
		if err != nil {
			return nil, err
		}
		id, err := s.creditOrderTx(ctx, tx, o, code)
		if err != nil {
			return nil, err
		}
		codeID = &id
	}
	return o, tx.MarkManualPaid(ctx, o.ID, o.Status, cmd.action, codeID)
}

// 首购只接纳仍待付且无人占用的首槽；不走网关晚付的「只记 paid」兜底。
func lockFirstPurchaseTx(ctx context.Context, tx repository.TxStore, o *domain.Order) (*domain.Subscription, error) {
	sub, err := tx.GetSubscriptionForUpdate(ctx, *o.SubscriptionID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	if sub.UserID != o.UserID || sub.Source != domain.SubscriptionSourcePurchase || sub.Status != domain.SubscriptionStatusPending || sub.CanceledAt != nil {
		return nil, ErrConflict
	}
	cycle, err := tx.GetCycleForUpdate(ctx, sub.ID, 0, 0)
	if err != nil {
		return nil, err
	}
	if cycle != nil {
		return nil, ErrConflict
	}
	next, err := tx.NextCycleIndex(ctx, sub.ID)
	if err != nil {
		return nil, err
	}
	if next != 0 {
		return nil, ErrConflict
	}
	paid, err := hasPaidSlotTx(ctx, tx, sub, 0)
	if err != nil {
		return nil, err
	}
	if paid {
		return nil, ErrConflict
	}
	return sub, nil
}

// 只重试实际关闭的写事务；口令和查单均已在事务外完成，override 表示确实越过了查单。
func (s *Service) closeOrderWithAction(ctx context.Context, id int64, actor domain.FundsActor, reason string, override bool) (*domain.Order, error) {
	var failReason *string
	if override {
		failReason = new(domain.OrderFailReasonForced)
	}
	for attempt := 1; ; attempt++ {
		var closed *domain.Order
		err := s.store.WithTx(ctx, func(tx repository.TxStore) error {
			var err error
			closed, err = tx.CloseOrder(ctx, id, failReason)
			if err != nil {
				return err
			}
			if closed == nil {
				return ErrConflict
			}
			if err := tx.LockOrderUsers(ctx, actor, 0); err != nil {
				return err
			}
			claimed, err := tx.ClaimOrderAction(ctx, domain.OrderAdminAction{
				OrderID: id, Action: domain.OrderActionClose, ActorID: actor.UserID,
				FromStatus: new(domain.OrderStatusPending), Reason: reason, OverrideUsed: &override,
			})
			if err == nil && !claimed {
				return ErrConflict
			}
			return err
		})
		if err == nil {
			return closed, nil
		}
		if attempt >= completeOrderAttempts || ctx.Err() != nil || !pgretry.IsRetryableTxErr(err) {
			return nil, err
		}
	}
}

// 只在人工命令完成重试后归一；不把仓储详情或输入回传给调用方。
func orderAdminError(err error) error {
	switch {
	case errors.Is(err, repository.ErrFundsForbidden):
		return ErrForbidden
	case errors.Is(err, storeerr.ErrNotFound):
		return ErrNotFound
	case errors.Is(err, storeerr.ErrConflict), errors.Is(err, domain.ErrUserUnavailable):
		return ErrConflict
	default:
		return err
	}
}
