// SPDX-License-Identifier: AGPL-3.0-or-later
package admission

import (
	"sync/atomic"
	"time"
)

// AccountSignal keeps account-only notification metadata off user and key
// gates. Tickets and grants always refer to the one embedded FIFO.
type AccountSignal struct {
	Signal
	receiver atomic.Pointer[accountReceiver]
	sampled  atomic.Uint64 // changed under Signal.mu when a budget read is handed off

	// Protected by Signal.mu.
	lent    int64     // offers represented by a provisional account CAS
	overlap int64     // unhinted provisional positions overlapping older hints
	budget  *Capacity // raw numbers only, allocated on the first overlapping read
}

type accountReceiver struct {
	key   ResourceKey
	limit int
	read  func(ResourceKey) Capacity
}

// NeedsReceiver compares with the installed limit, not a staged change.
// Even a zero limit needs a receiver on first publication.
func (s *AccountSignal) NeedsReceiver(limit int) bool {
	old := s.receiver.Load()
	return old == nil || old.limit != limit
}

// PublishReceiver updates the limit without taking the queue lock. The key
// and shared numeric reader are fixed for the lifetime of this signal.
func (s *AccountSignal) PublishReceiver(key ResourceKey, limit int, read func(ResourceKey) Capacity) {
	if s.NeedsReceiver(limit) {
		s.receiver.Store(&accountReceiver{key, limit, read})
	}
}

func (r *accountReceiver) budget() Capacity {
	if r == nil {
		return Capacity{}
	}
	v := r.read(r.key)
	v.Limit, v.UserLimit = 0, nil // the current receiver, not the report, owns the limit
	return v
}

// A release or publication may have counted a hint that we are about to
// spend. Never combine that handoff with an earlier, unlocked budget read.
// On collision read once more outside the lock. If that read also loses,
// the winning sample necessarily started after the first handoff: only a
// reader that observed the preceding handoff can replace it. No spinning,
// and the caller still changes ownership exactly once under Signal.mu.
func (s *AccountSignal) lockBudget() int64 {
	seen := s.sampled.Load()
	r := s.receiver.Load()
	v := r.budget()
	s.mu.Lock()
	if seen != s.sampled.Load() || r != s.receiver.Load() {
		if s.budget == nil {
			s.budget = new(Capacity)
		}
		seen = s.sampled.Load()
		s.mu.Unlock()
		v = s.receiver.Load().budget()
		s.mu.Lock()
	}
	if seen == s.sampled.Load() {
		if s.budget != nil {
			*s.budget = v
		}
		s.sampled.Store(seen + 1)
	} else {
		v = *s.budget // a reader filled the slot while we resampled
	}
	current := s.receiver.Load()
	if current == nil || current.limit <= 0 {
		return 0 // unlike an unlimited user gate, a removed account cannot wait
	}
	if v.Fresh && !v.Until.IsZero() {
		v.Fresh = time.Now().Before(v.Until)
	}
	return v.ceiling(current.limit)
}

// ReconcileAccount pairs the live count with the outstanding loans under
// the notification lock. Each publication starts with a fresh budget read.
func (s *AccountSignal) ReconcileAccount(inUse *atomic.Int64) {
	if s.first.Load() == nil {
		return
	}
	ceiling := s.lockBudget()
	defer s.mu.Unlock()
	s.publish(ceiling, inUse.Load(), s.offers.Load()-s.lent, s, inUse)
}

// AccountReleased follows the real decrement. A return or publication may
// already have observed the opening and issued a hint before we got here.
func (s *AccountSignal) AccountReleased(inUse *atomic.Int64) {
	if s.first.Load() != nil {
		s.releaseAccount(inUse)
	}
}

func (s *AccountSignal) releaseAccount(inUse *atomic.Int64) {
	ceiling := s.lockBudget()
	defer s.mu.Unlock()
	// An unhinted recheck may have taken an opening still offered to someone
	// else. Don't let that temporary occupation hide an independent return.
	if ceiling-(inUse.Load()-s.overlap) > s.offers.Load()-s.lent {
		s.notifyLocked(false, nil)
	}
}

// Rollback returns a provisional slot without a matching subscription.
func (s *AccountSignal) Rollback(inUse *atomic.Int64) {
	if s.first.Load() == nil {
		inUse.Add(-1)
		s.AccountReleased(inUse) // a waiter may have joined before the decrement
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	inUse.Add(-1)
	s.notifyLocked(false, nil)
}

// BeginRetry follows a successful cold CAS. The CAS and this handoff can
// straddle a return; recheck the one position that could have been withheld
// while both a matching hint and its CAS were visible.
func (s *AccountSignal) BeginRetry(inUse *atomic.Int64, hinted bool) {
	ceiling := s.lockBudget()
	defer s.mu.Unlock()
	if hinted {
		s.lent++
		s.offerRoom(inUse, ceiling)
	} else if ceiling-(inUse.Load()-s.overlap) < s.offers.Load()-s.lent {
		// Only a hint that no longer fits can overlap this unhinted CAS. A
		// publication in the handoff gap may have already counted the CAS.
		s.overlap++
	}
}

// FinishRetry consumes a successful retry's hint or restores the same owner's
// hint together with the provisional slot. A late winner can pass its hint
// on failure; only supplement it if another position is actually free.
func (s *AccountSignal) FinishRetry(inUse *atomic.Int64, watch *Ticket, hinted, accepted bool) {
	ceiling := s.lockBudget()
	defer s.mu.Unlock()
	if hinted {
		s.lent--
	} else {
		s.overlap = max(0, s.overlap-1)
	}
	if !accepted {
		inUse.Add(-1)
		if hinted {
			return
		}
		if !watch.Won(&s.Signal) {
			s.notifyLocked(false, nil)
			return
		}
	} else {
		if watch != nil {
			if watch.winner.CompareAndSwap(nil, &closed) || !watch.Won(&s.Signal) {
				return
			}
			watch.winner.Store(&closed)
		}
		s.Settled()
		if hinted {
			return
		}
	}
	s.offerRoom(inUse, ceiling)
}

// Missed spends a matching grant after seeing full. A real return might
// have observed that grant between the full check and this acknowledgement.
func (s *AccountSignal) Missed(inUse *atomic.Int64) {
	ceiling := s.lockBudget()
	defer s.mu.Unlock()
	s.Settled()
	s.offerRoom(inUse, ceiling)
}

func (s *AccountSignal) offerRoom(inUse *atomic.Int64, ceiling int64) {
	if s.linked != 0 && ceiling-inUse.Load() > s.offers.Load()-s.lent {
		// A room-based claim already counted every contemporary CAS in full.
		s.overlap = 0
		s.notifyLocked(false, nil)
	}
}
