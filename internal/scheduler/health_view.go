// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"errors"
	"maps"
)

// The map already owns the key and revision. Keep ordinary records inline;
// StateReady means that only the independent wildcard quota is present.
type healthRow struct {
	State                                   HealthState
	Generation, UpdatedAt, TTLms, ExpiresAt int64
	epoch                                   healthEpoch
	quota                                   *quotaRecord
	origin                                  *QuotaOrigin // prebuilt even for completion fences; never a lease
	isolated                                bool
	pending                                 *pendingQuota // unconfirmed local evidence, never a Redis record
}

func ordinaryRow(f healthEntry, epoch healthEpoch) healthRow {
	return healthRow{State: f.State, Generation: f.Generation, UpdatedAt: f.UpdatedAt, TTLms: f.TTLms, ExpiresAt: f.ExpiresAt, epoch: epoch}
}

// Project each key once. Tied constraints on one key must both expire.
func (r healthRow) projection(k HealthKey, now int64) (healthEntry, bool) {
	entry := healthEntry{Key: k, Revision: k.IdentityRevision, State: r.State, Generation: r.Generation,
		UpdatedAt: r.UpdatedAt, TTLms: r.TTLms, ExpiresAt: r.ExpiresAt}
	if q := r.quota; q != nil && (q.Stage != 0 || r.isolated) {
		state, until := StateRetryAfter, q.NextCheckAt
		if r.isolated {
			until = 0
		} else if now >= until {
			state, until = StateProbing, 0
		}
		if state.severity() > r.State.severity() || (state == r.State && until > r.ExpiresAt) {
			entry = healthEntry{Key: k, Revision: k.IdentityRevision, State: state, Generation: q.Generation, ExpiresAt: until}
		}
	}
	if r.pending != nil && entry.State > StateRetryAfter {
		entry = healthEntry{Key: k, Revision: k.IdentityRevision, State: StateRetryAfter}
	}
	return entry, entry.State != StateReady
}

type healthShard struct {
	entries map[HealthKey]healthRow
	// A lone quota has no ordinary route siblings. Point directly at the
	// same immutable evidence so a retained completion needs neither hash.
	loneKey    HealthKey
	loneQuota  *quotaRecord
	loneOrigin *QuotaOrigin
	// Negative facts protect against delayed receipts until the next sweep
	// covers them. A shard from a prior epoch has no applicable fences.
	fenceEpoch healthEpoch
	deleted    map[HealthKey]int64
	retired    map[HealthKey]int64 // quota retirement, independent of MarkReady
	cleared    map[int64]int64
}

type healthView struct {
	shards [256]*healthShard
	epoch  healthEpoch
	gen    int64 // completed coverage, not the highest observed generation
	high   int64
	origin *QuotaOrigin // shared immutable dispatch fence; never retains a root
}

func (v *healthView) lookup(k HealthKey) (healthRow, bool) {
	if s := v.shards[uint8(k.AccountID)]; s != nil {
		e, ok := s.entries[k]
		return e, ok
	}
	return healthRow{}, false
}

func (v *healthView) entries(yield func(HealthKey, healthRow) bool) {
	for _, s := range v.shards {
		if s != nil {
			for k, e := range s.entries {
				if !yield(k, e) {
					return
				}
			}
		}
	}
}

// Copy the root once and clone a touched shard at most once per publication.
type healthEdit struct {
	healthView
	dirty [256]bool
}

func (v *healthView) edit(stamp healthStamp) *healthEdit {
	e := &healthEdit{healthView: *v}
	if stamp.healthEpoch != v.epoch {
		e.epoch, e.gen, e.high = stamp.healthEpoch, 0, 0
		e.origin = &QuotaOrigin{seen: healthStamp{healthEpoch: e.epoch}}
	}
	e.high = max(e.high, stamp.gen)
	return e
}

func (e *healthEdit) touch(id uint8) *healthShard {
	if e.dirty[id] {
		return e.shards[id]
	}
	s := &healthShard{fenceEpoch: e.epoch}
	if old := e.shards[id]; old != nil {
		s.entries = maps.Clone(old.entries)
		s.loneKey, s.loneQuota, s.loneOrigin = old.loneKey, old.loneQuota, old.loneOrigin
		if old.fenceEpoch == e.epoch {
			s.deleted = maps.Clone(old.deleted)
			s.retired = maps.Clone(old.retired)
			s.cleared = maps.Clone(old.cleared)
		}
	}
	e.shards[id], e.dirty[id] = s, true
	return s
}

func (e *healthEdit) put(k HealthKey, row healthRow) {
	s := e.touch(uint8(k.AccountID))
	if row.State == StateReady && row.quota == nil && row.pending == nil {
		delete(s.entries, k)
		if len(s.entries) == 1 {
			for k, row = range s.entries {
				break
			}
		}
	} else {
		if s.entries == nil {
			s.entries = make(map[HealthKey]healthRow)
		}
		s.entries[k] = row
	}
	if len(s.entries) == 1 && row.State == StateReady && row.quota != nil && !row.isolated && row.pending == nil {
		s.loneKey, s.loneQuota, s.loneOrigin = k, row.quota, row.origin
	} else {
		s.loneKey, s.loneQuota, s.loneOrigin = HealthKey{}, nil, nil
	}
}

func (r healthRow) withoutOrdinary() healthRow {
	return healthRow{State: StateReady, quota: r.quota, origin: r.origin, isolated: r.isolated, pending: r.pending}
}

func (r healthRow) withoutQuota() healthRow {
	r.quota, r.origin, r.isolated = nil, nil, false
	return r
}

// A live fact is ordered by record gen. Only absence is ordered by the read
// generation (including equality: TTL expiration need not increment gen).
type healthFact struct {
	entry         healthEntry
	observed      int64
	tomb          healthStamp
	clear         bool
	quota         *quotaRecord
	quotaRaw      string // exact bytes for guarded cleanup, never published
	quotaObserved int64  // an ordinary orphan recheck does not cover quota
}

// Field and account deletions follow the same ordering. A current-epoch
// deletion supersedes retained state. A restored marker can only resolve an
// earlier row of its own origin; bare HASH counters never cross epochs.
func (t healthStamp) resolves(row healthStamp, current healthEpoch) bool {
	switch {
	case t.gen == 0:
		return false
	case t.token == "":
		return row.healthEpoch == current && row.gen <= t.gen
	case t.healthEpoch == current:
		return row.healthEpoch != current || row.gen <= t.gen
	default:
		return row.healthEpoch == t.healthEpoch && row.gen < t.gen
	}
}

type healthClearSource uint8

const (
	ordinaryClear healthClearSource = iota
	quotaClearReceipt
	quotaClearSweep
)

func (e *healthEdit) clearAccounts(clears map[int64]healthStamp) {
	e.applyClears(clears, ordinaryClear)
}

// Only a marker verified against the current token and counter can bridge
// runs. A late clear receipt cannot.
func (stamp healthStamp) clearsQuota(prior healthStamp, current healthEpoch, source healthClearSource) bool {
	ordered := stamp.healthEpoch == prior.healthEpoch || (source == quotaClearSweep && stamp.token == prior.token)
	return (stamp.healthEpoch == current && prior.healthEpoch != current) || (ordered && stamp.gen > prior.gen)
}

// The durable quota watermark does not extend the ordinary 30s tombstone.
func (e *healthEdit) applyClears(clears map[int64]healthStamp, source healthClearSource) {
	var visited [256]bool
	for accountID, stamp := range clears {
		id := uint8(accountID)
		s := e.shards[id]
		if stamp.healthEpoch == e.epoch && stamp.gen > e.gen &&
			(s == nil || s.fenceEpoch != e.epoch || stamp.gen > s.cleared[accountID]) {
			s = e.touch(id)
			if s.cleared == nil {
				s.cleared = make(map[int64]int64)
			}
			s.cleared[accountID] = stamp.gen
		}
		// Fences are per account, but the first visit can resolve the entire
		// shard, including covered or restored markers that need no new fence.
		if s == nil || visited[id] {
			continue
		}
		visited[id] = true
		for key, row := range s.entries {
			stamp, ok := clears[key.AccountID]
			if !ok {
				continue
			}
			next := row
			if source == ordinaryClear && row.State != StateReady && stamp.resolves(healthStamp{row.epoch, row.Generation}, e.epoch) {
				next = next.withoutOrdinary()
			}
			if source != ordinaryClear && row.pending != nil {
				o := row.pending.Origin
				if (stamp.healthEpoch == e.epoch && stamp.token != o.seen.token) ||
					(stamp.token == o.seen.token && stamp.gen > o.observed(key.AccountID)) {
					next.pending = nil
				}
			}
			if source != ordinaryClear && row.quota != nil && stamp.clearsQuota(row.origin.seen, e.epoch, source) {
				next = next.withoutQuota()
			}
			if next != row {
				e.put(key, next)
			}
		}
	}
}

func (e *healthEdit) merge(f healthFact, now int64) {
	k := f.entry.Key
	if f.clear {
		proof := map[int64]healthStamp{k.AccountID: f.tomb}
		e.clearAccounts(proof)
		e.applyClears(proof, quotaClearReceipt)
		return
	}
	id := uint8(k.AccountID)
	s := e.shards[id]
	var deleted, cleared int64
	if s != nil && s.fenceEpoch == e.epoch {
		deleted, cleared = s.deleted[k], s.cleared[k.AccountID]
	}
	old, found := e.lookup(k)
	found = found && old.State != StateReady
	if gen := f.entry.Generation; gen > 0 {
		if gen <= max(deleted, cleared) || (found && old.epoch == e.epoch && old.Generation >= gen) {
			return
		}
		next := ordinaryRow(f.entry, e.epoch)
		next.quota, next.origin, next.isolated, next.pending = old.quota, old.origin, old.isolated, old.pending
		e.put(k, next)
		delete(e.shards[id].deleted, k)
		return
	}
	if found && old.epoch == e.epoch && old.Generation > f.observed {
		return
	}
	if f.observed > max(e.gen, deleted, cleared) {
		s = e.touch(id)
		if s.deleted == nil {
			s.deleted = make(map[HealthKey]int64)
		}
		s.deleted[k] = f.observed
	}
	if !found {
		return
	}
	// Missing current-run OPEN/RETRY is confirmed expiry, not PROBING.
	// A restart can lose data: retain missing keys independently, even in a
	// partial restore. A restored old tomb cannot clear a known later row.
	restart := old.epoch.runID != e.epoch.runID
	if !f.tomb.resolves(healthStamp{old.epoch, old.Generation}, e.epoch) && (restart || old.State == StateProbing) {
		if old.State != StateProbing && now >= old.ExpiresAt {
			old.State = StateProbing
			e.put(k, old)
		}
		return
	}
	e.put(k, old.withoutOrdinary())
}

// Coverage now filters late receipts at or below e.gen, so old negative facts
// can be discarded even if their short-lived Redis markers are long gone.
func (e *healthEdit) prune() {
	for i, shard := range e.shards {
		if shard == nil {
			continue
		}
		for k, gen := range shard.deleted {
			if gen <= e.gen || shard.fenceEpoch != e.epoch {
				delete(e.touch(uint8(i)).deleted, k)
			}
		}
		for k, gen := range shard.retired {
			if gen <= e.gen || shard.fenceEpoch != e.epoch {
				delete(e.touch(uint8(i)).retired, k)
			}
		}
		for id, gen := range shard.cleared {
			if gen <= e.gen || shard.fenceEpoch != e.epoch {
				delete(e.touch(uint8(i)).cleared, id)
			}
		}
	}
}

func (h *RuntimeHealth) publishReceipt(ctx context.Context, stamp healthStamp, f healthFact, beforeClear *healthShard) error {
	// Different does not imply newer. Revalidate outside the lock on a
	// possible rebase; an old response must not resurrect a retired epoch.
	before := h.view.Load().epoch
	retired := false
	if before != stamp.healthEpoch && before.token != "" {
		current, err := h.healthBoundary(ctx, "")
		if err != nil {
			return err
		}
		retired = current.healthEpoch != stamp.healthEpoch
		if retired && f.entry.Generation > 0 {
			return nil // already superseded
		}
	}
	h.publishMu.Lock()
	defer h.publishMu.Unlock()
	v := h.view.Load()
	if v.epoch != before && v.epoch != stamp.healthEpoch {
		return errors.New("health: epoch changed during publication")
	}
	if retired {
		// Only the qualified tomb survives a restart, not its read generation.
		// Account clears already check resolves per row in merge.
		if !f.clear {
			row, ok := v.lookup(f.entry.Key)
			if !ok || !f.tomb.resolves(healthStamp{row.epoch, row.Generation}, v.epoch) {
				return nil
			}
		}
		stamp, f.observed = healthStamp{healthEpoch: v.epoch}, 0
	}
	// Coverage rejects late upserts. A guarded delete or account clear can
	// still resolve a retained row whose markers were already gone at Sync.
	if stamp.healthEpoch == v.epoch && stamp.gen <= v.gen && f.entry.Generation > 0 {
		return nil
	}
	e := v.edit(stamp)
	e.merge(f, 0)
	if retired && f.clear && beforeClear != nil {
		// A clear in B may cover rows retained from A. After another restart
		// the B tomb alone cannot prove that; this call's snapshot can, but
		// only for the same incarnation (even if Sync advanced it to PROBING).
		id := f.entry.Key.AccountID
		for k, old := range beforeClear.entries {
			if k.AccountID != id {
				continue
			}
			row, ok := e.lookup(k)
			if !ok {
				continue
			}
			next := row
			if old.epoch != f.tomb.healthEpoch && row.epoch == old.epoch && row.Generation == old.Generation {
				next = next.withoutOrdinary()
			}
			if old.origin != nil && old.origin.seen.healthEpoch != f.tomb.healthEpoch && row.origin == old.origin {
				next = next.withoutQuota()
			}
			if next != row {
				e.put(k, next)
			}
		}
	}
	if f.clear && !retired {
		e.freezeOrigin(map[int64]healthStamp{f.entry.Key.AccountID: f.tomb})
	}
	h.view.Store(&e.healthView)
	return nil
}
