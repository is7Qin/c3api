// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
)

const healthBatchSize = 256

// Cleanup is a second observation of just the bounded stale candidates. Use
// its rows too: a recreation seen here supersedes the first observed absence.
const healthBatchLua = healthEpochLua + `
local run = serverRun(ARGV[1])
local gen = generation()
ensureEpoch(ARGV[4], gen, run)
if run ~= ARGV[2] or epoch ~= ARGV[3] then error('health: unstable epoch') end
local cleanup = ARGV[5]
local last = 6 + tonumber(ARGV[6])
local rows = {}
for i = 7, last do
  local field = ARGV[i]
  local recKey = recPrefix .. field
  local row = redis.call('HMGET', recKey, 'state', 'gen', 'rev', 'ttl', 'until')
  local tomb = redis.call('HGET', tombHash, field)
  local marker = redis.call('GET', tombPrefix .. field)
  local account = false
  if not row[1] then
    if redis.call('EXISTS', recKey) ~= 0 then error('health: partial record') end
    account = redis.call('GET', tombPrefix .. 'account:' .. string.match(field, '^%d+'))
    if cleanup == 'active' then redis.call('ZREM', activeKey, field) end
  end
  if cleanup == 'tomb' and not marker then redis.call('HDEL', tombHash, field) end
  row[6], row[7], row[8] = tomb, marker, account
  rows[i-6] = row
end
-- Legacy members have no fingerprint. Check for expiry without decoding them.
for i = last+1, #ARGV do
  local field = ARGV[i]
  if cleanup == 'active' and redis.call('EXISTS', recPrefix .. field) == 0 then redis.call('ZREM', activeKey, field) end
  if cleanup == 'tomb' and redis.call('EXISTS', tombPrefix .. field) == 0 then redis.call('HDEL', tombHash, field) end
end
return {gen, run, epoch, rows}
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

func (s *healthSweep) observe(i int, raw any, cleanup bool) error {
	row, ok := raw.([]any)
	if !ok || len(row) != 8 {
		return errors.New("health: invalid batch row")
	}
	f := &s.facts[i]
	key := f.entry.Key
	// A restored tomb hash is only a decimal. The expiring marker carries
	// provenance so a fresh deletion can beat a higher pre-restart counter.
	for _, value := range row[5:7] {
		if value == nil {
			continue
		}
		text, _ := value.(string)
		if strings.Contains(text, ":") {
			stamp, err := parseHealthTomb(text)
			if err != nil {
				return err
			}
			if stamp.healthEpoch == s.cursor.healthEpoch && stamp.gen > s.cursor.gen {
				return errors.New("health: field tombstone above generation")
			}
			f.tomb = stamp
			continue
		}
		n, err := parseGenStrict(text)
		if err != nil || n <= 0 {
			return errors.New("health: invalid tombstone")
		}
		if f.tomb.token == "" {
			f.tomb.gen = max(f.tomb.gen, n)
		}
	}
	if !cleanup && row[5] != nil && row[6] == nil && len(s.staleTomb) < healthCleanupBound {
		s.staleTomb = append(s.staleTomb, i)
	}
	if row[0] == nil {
		if row[1] != nil || row[2] != nil || row[3] != nil || row[4] != nil {
			return errors.New("health: partial record")
		}
		if row[7] != nil {
			marker, _ := row[7].(string)
			stamp, err := parseHealthTomb(marker)
			if err != nil {
				return err
			}
			if stamp.healthEpoch == s.cursor.healthEpoch && stamp.gen > s.cursor.gen {
				return errors.New("health: account tombstone above generation")
			}
			s.clears[key.AccountID] = stamp
		}
		if !cleanup && i < s.activeCount && len(s.staleActive) < healthCleanupBound {
			s.staleActive = append(s.staleActive, i)
		}
		f.entry = healthEntry{Key: key}
		f.observed = s.cursor.gen
		return nil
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
	expires := s.now + ttl
	if row[4] != nil {
		expires, err = healthNumber(row[4])
		if err != nil || expires <= 0 {
			return errors.New("health: invalid record until")
		}
	}
	f.entry = healthEntry{Key: key, State: state, Generation: gen, Revision: rev, TTLms: ttl, ExpiresAt: expires, UpdatedAt: s.now}
	return nil
}

func (h *RuntimeHealth) readHealthBatch(ctx context.Context, s *healthSweep, ids []int, cleanup string, legacy []string) error {
	if len(legacy) > 0 {
		legacy = legacy[:min(len(legacy), healthCleanupBound-len(ids))]
	}
	if len(ids)+len(legacy) == 0 {
		return nil
	}
	run, err := h.injectedRun(ctx)
	if err != nil {
		return err
	}
	args := make([]any, 6, 6+len(ids)+len(legacy))
	args[0], args[1], args[2], args[3], args[4], args[5] = run, s.start.runID, s.start.token, h.sweepSeed(s), cleanup, len(ids)
	for _, i := range ids {
		args = append(args, s.fields[i])
	}
	for _, field := range legacy {
		args = append(args, field)
	}
	res, err := h.client.Eval(ctx, healthBatchLua, healthKeys, args...).Result()
	if err != nil {
		return err
	}
	stamp, vals, err := decodeHealthStamp(res, 4)
	if err != nil {
		return err
	}
	if err := s.advance(stamp); err != nil {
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
		if err := h.readHealthBatch(ctx, s, batch, "", nil); err != nil {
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
	var legacy [2][]string
	for i, index := range [][]string{active, tombs} {
		for _, field := range index {
			key, ok := parseHealthKey(field)
			if !ok {
				if strings.Count(field, ":") != 2 { // pre-fingerprint: account:quality:revision
					return errors.New("health: malformed index field")
				}
				if len(legacy[i]) < healthCleanupBound {
					legacy[i] = append(legacy[i], field)
				}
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
	if err := h.readHealthBatch(ctx, &s, s.staleActive, "active", legacy[0]); err != nil {
		return err
	}
	if err := h.readHealthBatch(ctx, &s, s.staleTomb, "tomb", legacy[1]); err != nil {
		return err
	}
	if h.syncHook != nil {
		h.syncHook("beforePublish")
	}
	return h.finishSweep(ctx, &s, base)
}

func (h *RuntimeHealth) finishSweep(ctx context.Context, s *healthSweep, base *healthView) error {
	prev := base
	for {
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
			for id, stamp := range s.clears {
				e.merge(healthFact{entry: healthEntry{Key: HealthKey{AccountID: id}}, clear: true, tomb: stamp}, s.now)
			}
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
