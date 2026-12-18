// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package admission

import "math"

// Share is the guaranteed local share for both acquisition and wake hints.
func Share(limit, instances int) int { return max(1, limit/instances) }

// Capacity describes the receiving side now, not the policy at collection time.
// UserLimit, only for shared user gates, must be a lock-free numeric lookup.
type Capacity struct {
	Limit, Instances int
	Remote           int64
	Fresh            bool
	UserLimit        func(keyID int64) (int, bool)
}

// Beyond the share a fresh report requires local + remote < limit. Missing
// reports and N=1 restore even the final local position.
func (v Capacity) ceiling(limit int) int64 {
	if limit == 0 { // unlimited gate; accounts with a zero cap do not wait
		return math.MaxInt64
	}
	if !v.Fresh || v.Instances <= 1 || v.Remote < 0 {
		return int64(limit)
	}
	return max(int64(Share(limit, v.Instances)), int64(limit)-v.Remote-1)
}

func (v Capacity) userCeiling(w *watch) int64 {
	limit, ok := v.UserLimit(w.ticket.keyID)
	if !ok {
		return 0
	}
	if clamp := w.target.Clamp; clamp > 0 && (limit == 0 || clamp < limit) {
		limit = clamp
	}
	return v.ceiling(limit)
}

// Handoff transfers one existing hint, only uphill to a waiter with room.
// Unlike Reconcile it creates no new offer. Deducting other offers here can
// count a winner twice between its successful CAS and Settled.
func (s *Signal) Handoff(local int64, v Capacity) {
	floor := max(local, v.ceiling(v.Limit)) // Limit is the cap that just failed.
	s.notify(true, func(w *watch) bool { return v.userCeiling(w) > floor })
}

// Reconcile follows Store. Count each issued hint once for this publication,
// even if its owner immediately retries, loses the race and requeues.
func (s *Signal) Reconcile(local int64, v Capacity) {
	if s.first.Load() == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	offers := s.offers.Load()
	if v.UserLimit != nil {
		// All keys and clamps share one budget and a FIFO of at most 16.
		for w := s.first.Load(); w != nil; {
			next := w.next
			if v.userCeiling(w)-local > offers && s.claim(w) {
				offers++
			}
			w = next
		}
		return
	}
	if first := s.first.Load(); first == nil || (first.target.Limit > 0 && v.Limit <= 0) {
		return
	}
	// Account lists can be wide. Don't scan a full resource, and drop the
	// lock between hints. Work is bounded by the starting list, not the cap.
	available := v.ceiling(v.Limit) - local
	for range s.linked {
		w := s.first.Load()
		if w == nil || offers >= available {
			return
		}
		if s.claim(w) {
			offers++
		}
		if s.linked == 0 || offers >= available {
			return
		}
		s.mu.Unlock()
		s.mu.Lock()
	}
}
