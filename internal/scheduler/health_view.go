// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"errors"
	"maps"
)

// The record's own epoch survives a restart until Redis resolves that key.
// It is deliberately not part of the wire record or the public HealthKey.
type healthRow struct {
	healthEntry
	epoch healthEpoch
}

type healthShard struct {
	entries map[HealthKey]healthRow
	// Negative facts protect against delayed receipts until the next sweep
	// covers them. A shard from a prior epoch has no applicable fences.
	fenceEpoch healthEpoch
	deleted    map[HealthKey]int64
	cleared    map[int64]int64
}

type healthView struct {
	shards [256]*healthShard
	epoch  healthEpoch
	gen    int64 // completed coverage, not the highest observed generation
	high   int64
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
		if old.fenceEpoch == e.epoch {
			s.deleted = maps.Clone(old.deleted)
			s.cleared = maps.Clone(old.cleared)
		}
	}
	e.shards[id], e.dirty[id] = s, true
	return s
}

// A live fact is ordered by record gen. Only absence is ordered by the read
// generation (including equality: TTL expiration need not increment gen).
type healthFact struct {
	entry    healthEntry
	observed int64
	tomb     healthStamp
	clear    bool
}

// Field and account deletions follow the same ordering. A current-epoch
// deletion supersedes retained state. A restored marker can only resolve an
// earlier row of its own origin; bare HASH counters never cross epochs.
func (t healthStamp) resolves(row healthRow, current healthEpoch) bool {
	switch {
	case t.gen == 0:
		return false
	case t.token == "":
		return row.epoch == current && row.Generation <= t.gen
	case t.healthEpoch == current:
		return row.epoch != current || row.Generation <= t.gen
	default:
		return row.epoch == t.healthEpoch && row.Generation < t.gen
	}
}

func (e *healthEdit) clearAccounts(clears map[int64]healthStamp) {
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
			if stamp, ok := clears[key.AccountID]; ok && stamp.resolves(row, e.epoch) {
				delete(e.touch(id).entries, key)
			}
		}
	}
}

func (e *healthEdit) merge(f healthFact, now int64) {
	k := f.entry.Key
	if f.clear {
		e.clearAccounts(map[int64]healthStamp{k.AccountID: f.tomb})
		return
	}
	id := uint8(k.AccountID)
	s := e.shards[id]
	var deleted, cleared int64
	if s != nil && s.fenceEpoch == e.epoch {
		deleted, cleared = s.deleted[k], s.cleared[k.AccountID]
	}
	old, found := e.lookup(k)
	if gen := f.entry.Generation; gen > 0 {
		if gen <= max(deleted, cleared) || (found && old.epoch == e.epoch && old.Generation >= gen) {
			return
		}
		s = e.touch(id)
		if s.entries == nil {
			s.entries = make(map[HealthKey]healthRow)
		}
		s.entries[k] = healthRow{f.entry, e.epoch}
		delete(s.deleted, k)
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
	if !f.tomb.resolves(old, e.epoch) && (restart || old.State == StateProbing) {
		if old.State != StateProbing && now >= old.ExpiresAt {
			old.State = StateProbing
			e.touch(id).entries[k] = old
		}
		return
	}
	delete(e.touch(id).entries, k)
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
			if !ok || !f.tomb.resolves(row, v.epoch) {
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
			if k.AccountID != id || old.epoch == f.tomb.healthEpoch {
				continue // merge already ordered rows from B by generation
			}
			if row, ok := e.lookup(k); ok && row.epoch == old.epoch && row.Generation == old.Generation {
				delete(e.touch(uint8(id)).entries, k)
			}
		}
	}
	h.view.Store(&e.healthView)
	return nil
}
