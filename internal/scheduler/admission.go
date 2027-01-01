// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"time"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// RejectionSet wraps a failed reservation with the distinct gate reasons seen
// in that scan. It never authorizes waiting; only FirstReservation does.
type RejectionSet uint8

const (
	RejectEmpty RejectionSet = 1 << iota
	RejectStale
	RejectHealth
	RejectSupplier
	RejectBusy
	rejectUnknown
	RejectEgress // temporarily avoided, not a stale binding or a capacity miss
)

func (r RejectionSet) Error() string { return r.Unwrap().Error() }

func (r RejectionSet) Unwrap() error {
	if r == RejectEmpty {
		return ErrNoAvailable
	}
	return ErrAttemptsExhausted
}

// AdmissionPin constrains the first lease to one resolved identity and closes
// the ordinary failover tail on success.
type AdmissionPin struct {
	AccountID        int64
	Fingerprint      string
	IdentityRevision int64
	Egress           domain.EgressPin
}

// FirstReservation is scoped to one nonblocking scan. Pin overrides Prefer.
// Watch is optional: the caller owns the ticket and must close it even on success.
// Busy reports capacity-only misses on failure; PreferredBusy means we stopped
// before spill. Preferred reports a successful preferred-phase reservation.
// Contended means a valid pin lost both CASes with headroom: retryable, not
// stale, but not evidence to wait. The result fields reset on each call.
type FirstReservation struct {
	Entered time.Time // Original ingress, never a wake time. Zero disables quota review.
	Prefer  bool
	Pin     *AdmissionPin
	Watch   *admission.Ticket
	Grant   *admission.Signal // Owned offer from Close. Matching retries settle and clear it.

	Reserved      *admission.Signal // Watched success; a ticket may have won during the recheck.
	Busy          bool
	PreferredBusy bool
	Preferred     bool
	Contended     bool
}

// ReserveFirst uses the ordinary reservation gates. A blocked caller must build
// a fresh plan to retry. FinalizeEgress only after the provisional winner survives
// all admission checks; after dispatch, use ReserveAttempt for real failover.
func (s *Scheduler) ReserveFirst(plan *AttemptPlan, first *FirstReservation) (*Selection, Attempt, error) {
	if first != nil {
		first.Reserved = nil
		first.Busy, first.PreferredBusy, first.Preferred, first.Contended = false, false, false, false
	}
	if plan != nil && plan.reservationStarted {
		return nil, Attempt{}, ErrAttemptsExhausted
	}
	v := s.view.Load()
	sel, attempt, err := s.reserveOnView(plan, v, &reservationScan{first: first})
	if first != nil && err == nil {
		first.Busy, first.PreferredBusy = false, false
		first.Preferred = plan.FirstRouteReason().Preferred()
	}
	return sel, attempt, err
}

// PreviousTarget projects the last reservation's frozen account limit for
// BeginDelay. An absent or abandoned reservation has no chargeable target.
func PreviousTarget(plan *AttemptPlan) admission.Target {
	c, ok := plan.previousCandidate()
	if !ok || plan.reserved == nil || plan.reserved.lease.acc.accountID != c.AccountID {
		return admission.Target{}
	}
	// The locator belongs to the original plan, but a later leaf may have won.
	key := plan.reserved.lease.acc.capacity.key
	return admission.Target{ID: key.ID, Kind: key.Kind, Limit: c.PlanKey.maxConcurrency}
}

// CanonicalClass is the matched route's class, including default-bucket fallback.
func (p *selectSession) CanonicalClass() string {
	if p == nil || p.route == nil {
		return ""
	}
	return p.route.RouteClassID
}

// BindingOnly is a cold, pre-selection check for an unambiguous binding lookup.
// A native or bypass-capable candidate in any lane requires actual selection.
func (p *selectSession) BindingOnly() bool {
	if p == nil || p.route == nil || p.total == 0 {
		return false
	}
	r := p.route
	return allCandidateTypes(r.Primary, r.Explore.Ordered, r.Degraded, needsStaticBinding)
}

func needsStaticBinding(t credential.Type) bool {
	return !t.SupportsContinuation() && !skipContinuationFor(t)
}

// ExcludeUnboundStatic keeps an SDK-owned predecessor out of the static lane.
func ExcludeUnboundStatic(plan *AttemptPlan) {
	plan.excludeUnboundStatic = true
}

func (f *FirstReservation) finishRetry(c *accountCapacity, hinted, accepted bool) {
	watch := f.Watch
	if f.Grant == &c.availability.Signal {
		watch = nil
		if accepted {
			f.Grant = nil
		}
	}
	c.availability.FinishRetry(&c.concurrency, watch, hinted, accepted)
}

// Only a positive cap denial after all the other gates can arm a watch.
func (f *FirstReservation) noteMiss(plan *AttemptPlan, resource *accountCapacity, limit int, full bool) {
	if !full {
		f.Contended = f.Pin != nil
		return
	}
	if limit <= 0 {
		return
	}
	if f.Grant == &resource.availability.Signal {
		resource.availability.Missed(&resource.concurrency)
		f.Grant = nil
	}
	f.Busy = true
	if f.Prefer && f.Pin == nil && plan.scanReason.Preferred() {
		f.PreferredBusy = true
	}
	if f.Watch != nil {
		f.Watch.Watch(admission.Target{ID: resource.key.ID, Kind: resource.key.Kind, Signal: &resource.availability.Signal, Limit: limit})
	}
}
