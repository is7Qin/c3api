// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repotest

import (
	"cmp"
	"slices"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
)

// ListSubscriptions mirrors the sorted page and pre-pagination count under the store lock.
func ListSubscriptions(subs map[int64]*domain.Subscription, q inputmodel.SubscriptionListQuery) ([]*domain.Subscription, int64, error) {
	out := make([]*domain.Subscription, 0, len(subs))
	for _, s := range subs {
		if q.UserID != 0 && s.UserID != q.UserID || q.Status != nil && s.Status != *q.Status ||
			q.SubscriptionID != nil && s.ID != *q.SubscriptionID ||
			q.ActiveOnly && s.Status != domain.SubscriptionStatusPending && s.Status != domain.SubscriptionStatusActive && s.Status != domain.SubscriptionStatusGrace {
			continue
		}
		c := *s
		out = append(out, &c)
	}
	slices.SortFunc(out, func(a, b *domain.Subscription) int { return cmp.Compare(b.ID, a.ID) })
	if q.Limit <= 0 {
		q.Limit = 20
	}
	start := min(max(q.Offset, 0), len(out))
	limit := min(q.Limit, 1000, len(out)-start)
	return out[start : start+limit], int64(len(out)), nil
}

// NextCycleIndex mirrors the transaction's max across all segments, including settled ones.
func NextCycleIndex(cycles map[int64]*domain.SubscriptionCycle, subID int64) int {
	next := 0
	for _, c := range cycles {
		if c.SubscriptionID == subID {
			next = max(next, c.CycleIndex+1)
		}
	}
	return next
}

// HasForeignOrder checks the user boundary on a prefiltered slot.
func HasForeignOrder(orders []*domain.Order, userID int64) bool {
	return slices.ContainsFunc(orders, func(o *domain.Order) bool { return o.UserID != userID })
}

// BindOrderCheckout mirrors the conditional update under the fake store lock.
func BindOrderCheckout(o *domain.Order, c domain.Checkout) bool {
	now := time.Now()
	if o == nil || o.Status != domain.OrderStatusPending || o.TradeNo != nil || c.TradeNo == "" ||
		!o.ExpiresAt.After(now) || !c.ExpiresAt.After(now) ||
		(o.Kind == domain.OrderKindSubscription && !c.ExpiresAt.Before(o.ExpiresAt)) {
		return false
	}
	o.TradeNo, o.CheckoutExpiresAt = &c.TradeNo, &c.ExpiresAt
	return true
}

// CloseUnboundOrder compensates on the transaction's private copy only.
func CloseUnboundOrder(o *domain.Order) bool {
	if o == nil || o.Status != domain.OrderStatusPending || o.TradeNo != nil {
		return false
	}
	reason := domain.OrderFailReasonInternal
	o.Status, o.FailReason = domain.OrderStatusClosed, &reason
	return true
}

// ClosePendingSubscriptionOrders mirrors subscriptionClosePendingOrdersSQL in place.
// A negative cycle or segment disables just that filter; zero is a real slot.
func ClosePendingSubscriptionOrders(orders map[int64]*domain.Order, subID int64, cycle, segment int) {
	for _, o := range orders {
		if o.SubscriptionID == nil || *o.SubscriptionID != subID {
			continue
		}
		if o.Kind != domain.OrderKindSubscription || o.Status != domain.OrderStatusPending {
			continue
		}
		if cycle >= 0 && (o.CycleIndex == nil || *o.CycleIndex != cycle) {
			continue
		}
		if segment >= 0 && (o.Segment == nil || *o.Segment != segment) {
			continue
		}
		o.Status = domain.OrderStatusClosed
	}
}

// Cycles returns copies in slot and segment order, including closed segments.
func Cycles(cycles map[int64]*domain.SubscriptionCycle, subID int64) []*domain.SubscriptionCycle {
	out := make([]*domain.SubscriptionCycle, 0, 4)
	for _, c := range cycles {
		if c.SubscriptionID == subID {
			cp := *c
			out = append(out, &cp)
		}
	}
	slices.SortFunc(out, func(a, b *domain.SubscriptionCycle) int {
		return cmp.Or(cmp.Compare(a.CycleIndex, b.CycleIndex), cmp.Compare(a.Segment, b.Segment))
	})
	return out
}

func ListCyclesBySubscriptionIDs(cycles map[int64]*domain.SubscriptionCycle, subIDs []int64) map[int64][]*domain.SubscriptionCycle {
	out := make(map[int64][]*domain.SubscriptionCycle, len(subIDs))
	for _, id := range subIDs {
		out[id] = Cycles(cycles, id)
	}
	return out
}

func ListCyclePages(cycles map[int64]*domain.SubscriptionCycle, ids []int64, limit, offset int) map[int64]domain.SubscriptionCyclePage {
	out := make(map[int64]domain.SubscriptionCyclePage, len(ids))
	for _, id := range ids {
		rows := Cycles(cycles, id)
		slices.Reverse(rows)
		start := min(len(rows), offset)
		p := domain.SubscriptionCyclePage{Total: int64(len(rows)), Cycles: rows[start:min(len(rows), start+limit)]}
		for _, c := range rows {
			if c.SettledAt == nil && c.GrantTempBalanceID != nil {
				p.GrantID = c.GrantTempBalanceID
				break
			}
		}
		out[id] = p
	}
	return out
}

func GetOpenCycle(cycles map[int64]*domain.SubscriptionCycle, id int64) *domain.SubscriptionCycle {
	for _, c := range slices.Backward(Cycles(cycles, id)) {
		if c.SettledAt == nil {
			return c
		}
	}
	return nil
}

func GetUserTempBalancesByIDs(grants map[int64]*domain.TempBalance, userID int64, ids []int64) map[int64]*domain.TempBalance {
	out := make(map[int64]*domain.TempBalance, len(ids))
	for _, id := range ids {
		if g := grants[id]; g != nil && g.UserID == userID {
			cp := *g
			out[id] = &cp
		}
	}
	return out
}
