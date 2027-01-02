// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repotest

import (
	"slices"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/storeerr"
)

// OrderActions is append-only. The two fake stores clone the slice with the order map
// for each transaction; pointer fields are copied on ingress and egress.
type OrderActions []domain.OrderAdminAction

func copyPtr[T any](v *T) *T {
	if v == nil {
		return nil
	}
	return new(*v)
}

func RawOrder(o *domain.Order) *domain.Order {
	c := *o
	c.TradeNo, c.RedemptionCodeID = copyPtr(o.TradeNo), copyPtr(o.RedemptionCodeID)
	c.RawNotify, c.FailReason = copyPtr(o.RawNotify), copyPtr(o.FailReason)
	c.LastNotifyAt, c.ResolvedAt = copyPtr(o.LastNotifyAt), copyPtr(o.ResolvedAt)
	c.PaidAt, c.CheckoutExpiresAt = copyPtr(o.PaidAt), copyPtr(o.CheckoutExpiresAt)
	c.SubscriptionID, c.CycleIndex, c.Segment = copyPtr(o.SubscriptionID), copyPtr(o.CycleIndex), copyPtr(o.Segment)
	return &c
}

// EntOrder omits the four raw columns just like repository.toDomainOrder.
func EntOrder(o *domain.Order) *domain.Order {
	c := RawOrder(o)
	c.Kind, c.SubscriptionID, c.CycleIndex, c.Segment = "", nil, nil, nil
	return c
}

func cloneAction(a domain.OrderAdminAction) domain.OrderAdminAction {
	a.FromStatus, a.ReceiptRef = copyPtr(a.FromStatus), copyPtr(a.ReceiptRef)
	a.BalanceLogID, a.OverrideUsed = copyPtr(a.BalanceLogID), copyPtr(a.OverrideUsed)
	a.BalanceLogCreatedAt = copyPtr(a.BalanceLogCreatedAt)
	return a
}

func (actions OrderActions) Detail(o *domain.Order) (*domain.AdminOrder, error) {
	if o == nil {
		return nil, storeerr.ErrNotFound
	}
	out := &domain.AdminOrder{Order: *RawOrder(o), Actions: []domain.OrderAdminAction{}}
	for _, a := range actions {
		if a.OrderID == o.ID {
			out.Actions = append(out.Actions, cloneAction(a))
		}
	}
	if len(out.Actions) == 2 && out.Actions[1].Action == domain.OrderActionClose {
		slices.Reverse(out.Actions)
	}
	return out, nil
}

func (actions OrderActions) Receipt(orders map[int64]*domain.Order, ref string) (*domain.AdminOrder, error) {
	for _, a := range actions {
		if a.ReceiptRef != nil && *a.ReceiptRef == ref {
			return OrderActions{a}.Detail(orders[a.OrderID])
		}
	}
	return nil, nil
}

// The caller owns the store lock and supplies the parent repository's forbidden sentinel.
func CheckOrderUsers(users map[int64]*domain.User, actor domain.FundsActor, beneficiaryID int64, forbidden error) error {
	u := users[actor.UserID]
	if actor.UserID <= 0 || u == nil || u.Status != domain.UserStatusActive || u.Role != domain.RolePlatformAdmin || u.TokenVersion != actor.TokenVersion {
		return forbidden
	}
	if beneficiaryID != 0 {
		if users[beneficiaryID] == nil {
			return storeerr.ErrNotFound
		}
		if users[beneficiaryID].Status != domain.UserStatusActive {
			return domain.ErrUserUnavailable
		}
	}
	return nil
}

func OrderAdjustment(logs []*domain.BalanceLog, id int64) (*domain.BalanceLog, error) {
	for _, l := range logs {
		if l.ID == id {
			c := *l
			c.Note = copyPtr(l.Note)
			return &c, nil
		}
	}
	return nil, storeerr.ErrNotFound
}

func (actions *OrderActions) Claim(a domain.OrderAdminAction, logs []*domain.BalanceLog) (bool, error) {
	for _, prev := range *actions {
		if prev.OrderID == a.OrderID && (prev.Action == domain.OrderActionClose) == (a.Action == domain.OrderActionClose) ||
			prev.ReceiptRef != nil && a.ReceiptRef != nil && *prev.ReceiptRef == *a.ReceiptRef ||
			prev.BalanceLogID != nil && a.BalanceLogID != nil && *prev.BalanceLogID == *a.BalanceLogID {
			return false, nil
		}
	}
	a.CreatedAt, a.BalanceLogCreatedAt = time.Now().UTC(), nil
	if a.BalanceLogID != nil {
		log, err := OrderAdjustment(logs, *a.BalanceLogID)
		if err != nil {
			return false, err
		}
		a.BalanceLogCreatedAt = &log.CreatedAt
	}
	*actions = append(*actions, cloneAction(a))
	return true, nil
}

func (actions OrderActions) MarkPaid(o *domain.Order, from domain.OrderStatus, action string, code *int64) error {
	if o == nil || o.Status != from || o.ResolvedAt != nil || o.PaidAt != nil || o.RedemptionCodeID != nil ||
		(code != nil && *code <= 0) {
		return storeerr.ErrConflict
	}
	claimed := slices.ContainsFunc(actions, func(a domain.OrderAdminAction) bool {
		if a.OrderID != o.ID || a.Action != action {
			return false
		}
		if action == domain.OrderActionForcePay {
			return a.FromStatus != nil && *a.FromStatus == from && o.AccountKey != "" && o.Provider != "manual" && o.Provider != "balance" &&
				((o.Kind == domain.OrderKindTopup && (from == domain.OrderStatusPending || from == domain.OrderStatusClosed) && code != nil) ||
					(o.Kind == domain.OrderKindSubscription && from == domain.OrderStatusPending && code == nil))
		}
		return a.FromStatus == nil && o.Kind == domain.OrderKindTopup && from == domain.OrderStatusPending &&
			o.Provider == "manual" && o.PayType == "manual" && o.AccountKey == "" &&
			((action == domain.OrderActionManualCredit && code != nil) || (action == domain.OrderActionManualLink && code == nil))
	})
	if !claimed {
		return storeerr.ErrConflict
	}
	o.Status, o.PaidAt, o.RedemptionCodeID = domain.OrderStatusPaid, new(time.Now().UTC()), copyPtr(code)
	if action == domain.OrderActionForcePay {
		o.ResolvedAt = copyPtr(o.PaidAt)
	}
	return nil
}

func CloseOrder(o *domain.Order, reason *string) *domain.Order {
	if o == nil || o.Status != domain.OrderStatusPending {
		return nil
	}
	o.Status = domain.OrderStatusClosed
	if reason != nil {
		o.FailReason = copyPtr(reason)
	}
	return RawOrder(o)
}

func InsertManualOrder(orders map[int64]*domain.Order, nextID *int64, in *domain.Order) (*domain.Order, error) {
	for _, o := range orders {
		if o.OutTradeNo == in.OutTradeNo {
			return nil, storeerr.ErrConflict
		}
	}
	id := *nextID
	for orders[id] != nil {
		id++
	}
	now := time.Now().UTC()
	o := &domain.Order{ID: id, OutTradeNo: in.OutTradeNo, UserID: in.UserID, CreditMilli: in.CreditMilli,
		PayMinor: in.PayMinor, Kind: domain.OrderKindTopup, Provider: "manual", PayType: "manual",
		Status: domain.OrderStatusPending, Currency: "USD", RateMicro: 1_000_000, CreatedAt: now, ExpiresAt: now}
	orders[id] = o
	*nextID = id + 1
	return RawOrder(o), nil
}
