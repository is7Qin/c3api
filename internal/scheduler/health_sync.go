// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
)

const healthBatchSize = 256

const healthBatchStartLua = healthEpochLua + `
local run = serverRun(ARGV[1])
local gen = generation()
ensureEpoch(ARGV[4], gen, run)
if run ~= ARGV[2] or epoch ~= ARGV[3] then error('health: unstable epoch') end
local function record(key)
  return redis.call('HMGET', key, 'state', 'gen', 'rev', 'ttl', 'until')
end
`

// Cleanup is a second observation of just the bounded stale candidates. Use
// its rows too: a recreation seen here supersedes the first observed absence.
const healthBatchLua = healthBatchStartLua + `
local cleanup, indexed = ARGV[5], tonumber(ARGV[6])
local rows = {}
for i = 7, #ARGV do
  local field = ARGV[i]
  local recKey = recPrefix .. field
  local row = record(recKey)
  local tomb = redis.call('HGET', tombHash, field)
  local marker = redis.call('GET', tombPrefix .. field)
  local account = false
  if not row[1] and redis.call('EXISTS', recKey) ~= 0 then error('health: partial record') end
  if not row[1] or i-6 > indexed then account = accountMarker(field) end
  if cleanup == 'active' and not row[1] then redis.call('ZREM', activeKey, field) end
  if cleanup == 'tomb' and not marker then redis.call('HDEL', tombHash, field) end
  row[6], row[7], row[8] = tomb, marker, account
  rows[i-6] = row
end
return {gen, run, epoch, rows}
`

// The clear was already observed in this epoch; its marker may since have
// expired. Validate the whole chunk before deleting any surviving HASH.
const healthOrphanLua = healthBatchStartLua + `
local keys = {}
for i = 5, #ARGV, 6 do
  local field = ARGV[i]
  local key = recPrefix .. field
  if redis.call('ZSCORE', activeKey, field) then error('health: orphan reindexed') end
  local size = redis.call('HLEN', key)
  if size > 0 then
    if size ~= 5 then error('health: orphan changed') end
    local row = record(key)
    for j = 1, 5 do
      if row[j] ~= ARGV[i+j] then error('health: orphan changed') end
    end
    keys[#keys+1] = key
  end
end
if #keys > 0 then redis.call('DEL', unpack(keys)) end
return {gen, run, epoch}
`

// Only a successful full pass certifies start. Later batch generations order
// absences and detect rollback, but never imply coverage of other keys.
type healthSweep struct {
	start, cursor healthStamp
	now           int64
	index         map[HealthKey]int
	fields        []string
	facts         []healthFact
	clears        map[int64]healthStamp
	staleActive   []int
	staleTomb     []int
	activeCount   int
}

func (s *healthSweep) add(k HealthKey, field string) {
	if _, found := s.index[k]; found {
		return
	}
	if field == "" {
		field = k.String()
	}
	s.index[k] = len(s.fields)
	s.fields = append(s.fields, field)
	s.facts = append(s.facts, healthFact{entry: healthEntry{Key: k}})
}

func (s *healthSweep) advance(next healthStamp) error {
	if next.healthEpoch != s.start.healthEpoch || next.gen < s.cursor.gen {
		return errors.New("health: unstable Redis epoch or generation rollback")
	}
	s.cursor = next
	return nil
}

func healthNumber(raw any) (int64, error) {
	str, _ := raw.(string)
	return parseGenStrict(str)
}

func parseHealthTomb(marker string) (healthStamp, error) {
	run, rest, _ := strings.Cut(marker, ":")
	token, gen, _ := strings.Cut(rest, ":")
	n, err := parseGenStrict(gen)
	if err != nil || n <= 0 || token == "" {
		return healthStamp{}, errors.New("health: invalid tombstone")
	}
	return healthStamp{healthEpoch{run, token}, n}, nil
}

func (s *healthSweep) observeClear(accountID int64, raw any) error {
	if raw == nil {
		return nil
	}
	marker, _ := raw.(string)
	stamp, err := parseHealthTomb(marker)
	if err != nil {
		return err
	}
	if stamp.healthEpoch == s.cursor.healthEpoch && stamp.gen > s.cursor.gen {
		return errors.New("health: account tombstone above generation")
	}
	// Keep the strongest current proof for all siblings, including later batches.
	prev := s.clears[accountID]
	if prev.healthEpoch != s.cursor.healthEpoch || (stamp.healthEpoch == prev.healthEpoch && stamp.gen > prev.gen) {
		s.clears[accountID] = stamp
	}
	return nil
}

func (s *healthSweep) observe(i int, raw any, cleanup bool) error {
	row, ok := raw.([]any)
	if !ok || len(row) != 8 {
		return errors.New("health: invalid batch row")
	}
	f := &s.facts[i]
	key := f.entry.Key
	// The decimal HASH can resolve a deletion within the current epoch.
	if row[5] != nil {
		n, err := healthNumber(row[5])
		if err != nil || n <= 0 {
			return errors.New("health: invalid tombstone")
		}
		if f.tomb.token == "" {
			f.tomb.gen = max(f.tomb.gen, n)
		}
	}
	// Any field marker protects the HASH from cleanup, but only a namespaced
	// stamp can establish provenance across epochs.
	if marker, ok := row[6].(string); ok && strings.Contains(marker, ":") {
		stamp, err := parseHealthTomb(marker)
		if err != nil {
			return err
		}
		if stamp.healthEpoch == s.cursor.healthEpoch && stamp.gen > s.cursor.gen {
			return errors.New("health: field tombstone above generation")
		}
		f.tomb = stamp
	}
	if !cleanup && row[5] != nil && row[6] == nil && len(s.staleTomb) < healthCleanupBound {
		s.staleTomb = append(s.staleTomb, i)
	}
	if row[0] == nil {
		if row[1] != nil || row[2] != nil || row[3] != nil || row[4] != nil {
			return errors.New("health: partial record")
		}
		if !cleanup && i < s.activeCount && len(s.staleActive) < healthCleanupBound {
			s.staleActive = append(s.staleActive, i)
		}
		f.entry = healthEntry{Key: key}
		f.observed = s.cursor.gen
		return s.observeClear(key.AccountID, row[7])
	}
	var state HealthState
	switch row[0] {
	case "OPEN":
		state = StateOPEN
	case "RETRY_AFTER":
		state = StateRetryAfter
	case "PROBING":
		state = StateProbing
	default:
		return errors.New("health: invalid state")
	}
	gen, err := healthNumber(row[1])
	if err != nil || gen <= 0 || gen > s.cursor.gen {
		return errors.New("health: invalid record generation")
	}
	rev, err := healthNumber(row[2])
	if err != nil || rev != key.IdentityRevision {
		return errors.New("health: invalid record revision")
	}
	ttl, err := healthNumber(row[3])
	if err != nil || ttl <= 0 || s.now > math.MaxInt64-ttl {
		return errors.New("health: invalid record TTL")
	}
	expires, err := healthNumber(row[4])
	if err != nil || expires <= 0 {
		return errors.New("health: invalid record until")
	}
	f.entry = healthEntry{Key: key, State: state, Generation: gen, Revision: rev, TTLms: ttl, ExpiresAt: expires, UpdatedAt: s.now}
	return s.observeClear(key.AccountID, row[7])
}

func (h *RuntimeHealth) evalHealthBatch(ctx context.Context, s *healthSweep, script string, args []any, replySize int) ([]any, error) {
	run, err := h.injectedRun(ctx)
	if err != nil {
		return nil, err
	}
	args[0], args[1], args[2], args[3] = run, s.start.runID, s.start.token, h.sweepSeed(s)
	res, err := h.client.Eval(ctx, script, healthKeys, args...).Result()
	if err != nil {
		return nil, err
	}
	stamp, vals, err := decodeHealthStamp(res, replySize)
	if err != nil {
		return nil, err
	}
	return vals, s.advance(stamp)
}

func (h *RuntimeHealth) readHealthBatch(ctx context.Context, s *healthSweep, ids []int, cleanup string) error {
	if len(ids) == 0 {
		return nil
	}
	// IDs retain sweep order, so the known indexed members form a prefix.
	args := make([]any, 6, 6+len(ids))
	indexed := 0
	for _, i := range ids {
		if i < s.activeCount {
			indexed++
		}
		args = append(args, s.fields[i])
	}
	args[4], args[5] = cleanup, indexed
	vals, err := h.evalHealthBatch(ctx, s, healthBatchLua, args, 4)
	if err != nil {
		return err
	}
	rows, ok := vals[0].([]any)
	if !ok || len(rows) != len(ids) {
		return errors.New("health: invalid batch size")
	}
	for j, raw := range rows {
		if err := s.observe(ids[j], raw, cleanup != ""); err != nil {
			return fmt.Errorf("%w for %s", err, s.fields[ids[j]])
		}
	}
	return nil
}

func (h *RuntimeHealth) readHealthRange(ctx context.Context, s *healthSweep, from int) error {
	ids := make([]int, len(s.fields)-from)
	for i := range ids {
		ids[i] = from + i
	}
	for batch := range slices.Chunk(ids, healthBatchSize) {
		if err := h.readHealthBatch(ctx, s, batch, ""); err != nil {
			return err
		}
	}
	return nil
}

// Include only local observations that happened before this Redis call.
// Comparing with a later publication would mistake concurrent progress for a rewind.
func (h *RuntimeHealth) sweepSeed(s *healthSweep) string {
	if v := h.view.Load(); v.epoch == s.start.healthEpoch {
		s.cursor.gen = max(s.cursor.gen, v.high)
	}
	return s.cursor.seed(s.cursor.gen)
}

func (h *RuntimeHealth) sweepBoundary(ctx context.Context, s *healthSweep) error {
	stamp, err := h.healthBoundary(ctx, h.sweepSeed(s))
	if err != nil {
		return err
	}
	return s.advance(stamp)
}

// Sync serializes sweeps only. Network IO never holds the publication lock.
func (h *RuntimeHealth) Sync(ctx context.Context) error {
	if h.client == nil {
		return nil
	}
	if !h.syncMu.TryLock() {
		return errors.New("health: sync already running")
	}
	defer h.syncMu.Unlock()
	base := h.view.Load()
	start, err := h.healthBoundary(ctx, base.epochSeed())
	if err != nil {
		return err
	}
	active, err := h.client.ZRange(ctx, healthActiveZSet, 0, -1).Result()
	if err != nil {
		return err
	}
	tombs, err := h.client.HKeys(ctx, healthTombstoneHash).Result()
	if err != nil {
		return err
	}
	n := len(active) + len(tombs)
	s := healthSweep{start: start, cursor: start, now: h.currentMs(),
		index: make(map[HealthKey]int, n), fields: make([]string, 0, n), facts: make([]healthFact, 0, n), clears: make(map[int64]healthStamp)}
	for i, index := range [][]string{active, tombs} {
		for _, field := range index {
			key, ok := parseHealthKey(field)
			if !ok {
				// Outside the schema: neither read nor clean up the member.
				continue
			}
			s.add(key, field)
		}
		if i == 0 {
			s.activeCount = len(s.fields)
		}
	}
	for k := range base.entries {
		s.add(k, "")
	}
	if err := h.readHealthRange(ctx, &s, 0); err != nil {
		return err
	}
	if h.syncHook != nil {
		h.syncHook("beforeGenAfter")
	}
	if err := h.sweepBoundary(ctx, &s); err != nil {
		return err
	}
	if h.syncHook != nil {
		h.syncHook("beforeCleanup")
	}
	if err := h.readHealthBatch(ctx, &s, s.staleActive, "active"); err != nil {
		return err
	}
	if err := h.readHealthBatch(ctx, &s, s.staleTomb, "tomb"); err != nil {
		return err
	}
	if h.syncHook != nil {
		h.syncHook("beforePublish")
	}
	return h.finishSweep(ctx, &s, base)
}

// Return the clears safe to apply to this set of facts. A catch-up can add
// proof or siblings, so keep s.clears intact. Resolved orphans become absences.
func (h *RuntimeHealth) clearHealthOrphans(ctx context.Context, s *healthSweep) (map[int64]healthStamp, error) {
	clears := s.clears
	if len(clears) == 0 {
		return nil, nil
	}
	var ids []int
	var equal map[int64]int
	for i := range s.facts {
		entry := &s.facts[i].entry
		if entry.Generation == 0 {
			continue
		}
		clear := s.clears[entry.Key.AccountID]
		if clear.healthEpoch != s.start.healthEpoch {
			continue
		}
		if entry.Generation == clear.gen {
			if equal == nil {
				equal = make(map[int64]int)
			}
			equal[entry.Key.AccountID] = i
		}
		if i >= s.activeCount && entry.Generation < clear.gen {
			ids = append(ids, i)
		}
	}
	if equal != nil {
		// A clear cannot share a live row's INCR. Exclude such a marker from
		// the inclusive merge only for an isolated key; a sibling makes it a conflict.
		for i := range s.facts {
			if j, ok := equal[s.facts[i].entry.Key.AccountID]; ok && i != j {
				return nil, errors.New("health: account tombstone conflicts with live record")
			}
		}
		clears = maps.Clone(s.clears)
		for id := range equal {
			delete(clears, id)
		}
	}
	for batch := range slices.Chunk(ids, healthCleanupBound) {
		args := make([]any, 4, 4+6*len(batch))
		for _, i := range batch {
			e := &s.facts[i].entry
			args = append(args, s.fields[i], e.State.String(), e.Generation, e.Revision, e.TTLms, e.ExpiresAt)
		}
		if _, err := h.evalHealthBatch(ctx, s, healthOrphanLua, args, 3); err != nil {
			return nil, err
		}
		for _, i := range batch {
			f := &s.facts[i]
			f.entry = healthEntry{Key: f.entry.Key}
			f.observed = s.cursor.gen
		}
	}
	return clears, nil
}

func (h *RuntimeHealth) finishSweep(ctx context.Context, s *healthSweep, base *healthView) error {
	prev := base
	for {
		clears, err := h.clearHealthOrphans(ctx, s)
		if err != nil {
			return err
		}
		if err := h.sweepBoundary(ctx, s); err != nil {
			return err
		}
		h.publishMu.Lock()
		latest := h.view.Load()
		if latest.epoch != base.epoch && latest.epoch != s.start.healthEpoch {
			h.publishMu.Unlock()
			return errors.New("health: epoch changed during sync")
		}
		// A delayed receipt may have arrived for a key already cleared and
		// purged from both indexes. Only pre-start receipts can need a catch-up
		// read; new writes cannot keep the pass running indefinitely.
		from := len(s.fields)
		if latest != prev {
			for i, shard := range latest.shards {
				if shard == nil || shard == prev.shards[i] {
					continue
				}
				for k, row := range shard.entries {
					if row.epoch != s.start.healthEpoch || row.Generation <= s.start.gen {
						s.add(k, "")
					}
				}
			}
		}
		if len(s.fields) == from {
			e := latest.edit(s.cursor)
			e.gen = s.start.gen
			for _, f := range s.facts {
				e.merge(f, s.now)
			}
			e.clearAccounts(clears)
			e.prune()
			h.view.Store(&e.healthView)
			h.publishMu.Unlock()
			return nil
		}
		h.publishMu.Unlock()
		prev = latest
		if err := h.readHealthRange(ctx, s, from); err != nil {
			return err
		}
	}
}
