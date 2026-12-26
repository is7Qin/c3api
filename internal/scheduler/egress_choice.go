// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"errors"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egressapi"
)

// The account runtime outlives a reload. A changed spec gets a different key;
// aliases and other groups of this account share the same local deadline.
type egressDeadlines map[domain.EgressResourceKey]time.Time

// NoteProxyFailure consumes only first-hop evidence for the dispatched spec.
// Copy on failure, never on selection. A late report cannot shorten a deadline.
func NoteProxyFailure(plan *AttemptPlan, err error, now time.Time) bool {
	if plan == nil || plan.egressSet == nil || plan.reserved.ProxyID == nil {
		return false
	}
	var failure *egressapi.ProxyFailure
	if !errors.As(err, &failure) || failure.Key != SelectedPin(plan).Key {
		return false
	}
	deadlines := &plan.reserved.lease.acc.runtime.egressFailures
	until := now.Add(5 * time.Second) // seed-network baseline, independent of account policy
	for {
		old := deadlines.Load()
		if old != nil && !(*old)[failure.Key].Before(until) {
			return true
		}
		next := egressDeadlines{failure.Key: until}
		if old != nil {
			for key, deadline := range *old {
				if key != failure.Key && deadline.After(now) {
					next[key] = deadline
				}
			}
		}
		if deadlines.CompareAndSwap(old, &next) {
			return true
		}
	}
}

// Retire the cold table at expiry so a past failure doesn't permanently add
// clock reads and filtering to every future selection. Never clear a newer report.
func (rt *sharedRuntime) avoidedEgress() (egressDeadlines, time.Time) {
	if d := rt.egressFailures.Load(); d != nil {
		now := time.Now()
		for _, until := range *d {
			if until.After(now) {
				return *d, now
			}
		}
		rt.egressFailures.CompareAndSwap(d, nil)
	}
	return nil, time.Time{}
}

func (s *egressSet) usable(rt *sharedRuntime, pin *egressMember) bool {
	blocked, now := rt.avoidedEgress()
	if blocked == nil {
		return true
	}
	if pin != nil {
		return !blocked[pin.key].After(now)
	}
	for _, i := range s.active {
		if !blocked[s.members[i].key].After(now) {
			return true
		}
	}
	return false
}

// EgressHint carries an already derived affinity, never a raw conversation ID.
// A zero hash is distinct from no hint.
type EgressHint struct {
	Hash uint64
	Set  bool
}

// SelectedPin projects the frozen member, never a newly derived spec or snapshot.
// Only multi-proxy configurations extend the legacy wire format.
func SelectedPin(plan *AttemptPlan) domain.EgressPin {
	if plan == nil || plan.egressSet == nil || plan.reserved.ProxyID == nil {
		return domain.EgressPin{}
	}
	m := plan.egressSet.member(*plan.reserved.ProxyID)
	return domain.EgressPin{ProxyID: m.id, Key: m.key}
}

// DispatchedEgress is the actual line for retry comparison. Unlike a persisted
// pin, a single configured proxy is never interchangeable with direct traffic.
func DispatchedEgress(plan *AttemptPlan) domain.EgressPin {
	if plan.egressSet == nil && plan.reserved != nil && plan.reserved.ProxyID != nil {
		return domain.EgressPin{ProxyID: *plan.reserved.ProxyID, Key: egressapi.ResourceKey(plan.reserved.Egress)}
	}
	return SelectedPin(plan)
}

// Resolve by configured ID, not by active representative: aliases are distinct pins.
func (s *egressSet) member(id int64) *egressMember {
	for i := range s.members {
		if s.members[i].id == id {
			return &s.members[i]
		}
	}
	return nil
}

func (s *egressSet) pinned(pin domain.EgressPin) (*egressMember, bool) {
	if s == nil {
		return nil, pin == (domain.EgressPin{})
	}
	m := s.member(pin.ProxyID)
	return m, m != nil && m.available && m.key == pin.Key
}

// PinReservedEgress accepts an exact match or completes a still undecided
// provisional lease. A conflicting frozen line requires release and a fresh plan.
func PinReservedEgress(plan *AttemptPlan, pin domain.EgressPin) bool {
	m, ok := plan.egressSet.pinned(pin)
	if !ok || m == nil {
		return ok
	}
	sel := plan.reserved
	if !plan.egressSet.usable(sel.lease.acc.runtime, m) {
		return false
	}
	if sel.ProxyID != nil {
		return *sel.ProxyID == m.id
	}
	sel.Egress, sel.ProxyID = m.client, &m.id
	return true
}

// NeedsEgressChoice is false for direct, single-spec and already finalized leases.
func NeedsEgressChoice(plan *AttemptPlan) bool {
	return plan != nil && plan.reserved != nil && plan.reserved.Egress == nil && !plan.reserved.lease.released.Load()
}

// FinalizeEgress freezes the current lease only. A copied plan shares the same
// lease and therefore cannot spend a second turn. Callers own release/refund.
func FinalizeEgress(plan *AttemptPlan, sel *Selection, hint EgressHint) error {
	return finalizeEgress(plan, sel, hint, nil)
}

// SamePreviousEgress finalizes a successful ReservePrevious normally, without
// forcing the old slot or spending an anonymous turn on an abandoned retry.
func SamePreviousEgress(plan *AttemptPlan, previous domain.EgressPin, hint EgressHint) bool {
	return plan != nil && plan.reserved != nil &&
		finalizeEgress(plan, &plan.reserved.Selection, hint, &previous) == nil && DispatchedEgress(plan) == previous
}

func finalizeEgress(plan *AttemptPlan, sel *Selection, hint EgressHint, previous *domain.EgressPin) error {
	if plan == nil || plan.reserved == nil || &plan.reserved.Selection != sel || plan.reserved.lease.released.Load() {
		return ErrNoAvailable
	}
	if sel.Egress != nil {
		return nil
	}
	switch {
	case !plan.egressCodex:
		if !hint.Set {
			hint = EgressHint{Hash: plan.execution.AffinityHash, Set: plan.execution.HasAffinity}
		}
	case sel.Format != domain.FormatOpenAIResponses && sel.Format != domain.FormatOpenAIResponsesWS:
		hint = EgressHint{} // Images and Search do not use a Responses identity.
	case !sel.Conversation:
		hint = EgressHint{Hash: uint64(plan.egressSlot), Set: plan.egressSlot >= 0}
	case !hint.Set:
		return ErrNoAvailable // Never substitute session affinity for the book key.
	}
	m := plan.egressSet.pick(plan.reserved.lease.acc.runtime, hint, previous)
	if m == nil { // last line failed after reservation, or retry lost its turn
		return ErrNoAvailable
	}
	sel.Egress, sel.ProxyID = m.client, &m.id
	return nil
}

// Routable snapshots have at least one active member. Anonymous calls rotate
// over distinct specs. Stable hints retain positions in the full configuration.
func (s *egressSet) pick(rt *sharedRuntime, hint EgressHint, previous *domain.EgressPin) *egressMember {
	blocked, now := rt.avoidedEgress()
	if !hint.Set {
		active := s.active
		if blocked != nil {
			var ready [domain.MaxAccountProxies]int
			active = ready[:0]
			for _, i := range s.active {
				if !blocked[s.members[i].key].After(now) {
					active = append(active, i)
				}
			}
			if len(active) == 0 {
				return nil
			}
		}
		if previous != nil {
			n := rt.egressCursor.Load()
			m := &s.members[active[n%uint64(len(active))]]
			if m.id != previous.ProxyID || m.key != previous.Key || !rt.egressCursor.CompareAndSwap(n, n+1) {
				return nil
			}
			return m
		}
		n := rt.egressCursor.Add(1) - 1
		return &s.members[active[n%uint64(len(active))]]
	}
	i := int(hint.Hash % uint64(len(s.members)))
	for start := i; !s.members[i].available || blocked != nil && blocked[s.members[i].key].After(now); {
		i = (i + 1) % len(s.members)
		if i == start {
			return nil
		}
	}
	// The same spec can have several IDs. Only its first live ID represents it.
	for _, j := range s.active {
		if j >= i {
			break
		}
		if s.members[j].key == s.members[i].key {
			return &s.members[j]
		}
	}
	return &s.members[i]
}
