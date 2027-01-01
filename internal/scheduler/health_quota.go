// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"
)

const healthQuotaHash = "c3api:health:quota"

type quotaOp string

const (
	quotaExhausted quotaOp = "exhausted"
	quotaClaim     quotaOp = "claim"
	quotaCompleted quotaOp = "completed"
	quotaUncertain quotaOp = "uncertain"
	quotaWindow    quotaOp = "window"
	quotaRetire    quotaOp = "retire"
)

// QuotaOrigin freezes the dispatch view, not the view at error delivery.
// Ordinary dispatches can share one immutable seen stamp per view. Only the
// winning claim receipt grants a lease; reading its record does not.
type QuotaOrigin struct {
	seen                         healthStamp
	version, cycle, round, lease int64
	due                          bool
	clears                       map[int64]int64
	check                        *QuotaCheck // private copy on the winning reservation only
}

// Resolve the account-specific exception only on the error path. A dispatch
// after a clear need not wait for the next full sweep; an unrelated receipt
// must not advance its fence. No extra map lookup or allocation at reservation.
func (e *healthEdit) freezeOrigin(proofs map[int64]healthStamp) {
	o := &QuotaOrigin{seen: healthStamp{e.epoch, e.gen}}
	if e.origin != nil {
		o.clears = e.origin.clears
	}
	// Unlike ordinary receipt fences, these must outlive complete sweeps.
	// Share the map until a verified clear actually advances a watermark.
	copied := false
	for id, proof := range proofs {
		if proof.gen <= o.clears[id] {
			continue
		}
		if !copied {
			prior := o.clears
			o.clears = make(map[int64]int64, len(prior)+1)
			maps.Copy(o.clears, prior)
			copied = true
		}
		o.clears[id] = proof.gen
	}
	e.origin = o
}

// Due identifies an eligible review candidate, never a lease grant.
func (o *QuotaOrigin) Due() bool { return o != nil && o.due }

type quotaChange struct {
	Key                HealthKey
	FailureEpoch       int64
	Origin             *QuotaOrigin
	Op                 quotaOp
	RuleMinimum, Lease time.Duration
	NotBefore, ResetAt time.Time
	Quality            string // route-specific ordinary health gate at claim
}

type quotaReceipt struct {
	Key      HealthKey
	Accepted bool
	Absent   bool // guarded retirement found no field; no write
	Stamp    healthStamp
	Record   quotaRecord
}

// Wire order. Generations stay decimal strings in Lua. Cleared is the most
// recent completion fence, carried into the next cycle to exclude late bounds.
// Lease survives uncertainty with LeaseUntil=0 to close the window-update gate.
// Times are absolute Unix milliseconds; zero means absent.
type quotaRecord struct {
	Generation, FailureEpoch, Cleared       int64
	Cycle, Round, Stage                     int64
	Estimate, ResetAt, NotBefore, RuleUntil int64
	Lease, LeaseUntil, NextCheckAt          int64
}

func (r quotaRecord) origin(stamp healthStamp) *QuotaOrigin {
	stamp.gen = max(stamp.gen, r.Generation)
	return &QuotaOrigin{seen: stamp, version: r.Generation, cycle: r.Cycle, round: r.Round}
}

func (r quotaReceipt) leaseOrigin() *QuotaOrigin {
	if !r.Accepted || r.Record.Lease != r.Stamp.gen || r.Record.LeaseUntil == 0 {
		return nil
	}
	o := r.Record.origin(r.Stamp)
	o.lease = r.Record.Lease
	return o
}

func parseQuotaRecord(raw string) (quotaRecord, error) {
	var r quotaRecord
	fields := [...]*int64{&r.Generation, &r.FailureEpoch, &r.Cleared, &r.Cycle, &r.Round, &r.Stage,
		&r.Estimate, &r.ResetAt, &r.NotBefore, &r.RuleUntil, &r.Lease, &r.LeaseUntil, &r.NextCheckAt}
	for i, field := range fields {
		part, rest, more := strings.Cut(raw, ":")
		n, err := parseGenStrict(part)
		if err != nil || more != (i < len(fields)-1) {
			return quotaRecord{}, errors.New("health: invalid quota encoding")
		}
		*field, raw = n, rest
	}
	if r.Generation == 0 || r.FailureEpoch == 0 {
		return quotaRecord{}, errors.New("health: invalid quota generation")
	}
	if r.Stage == 0 {
		if r != (quotaRecord{Generation: r.Generation, FailureEpoch: r.FailureEpoch, Cleared: r.Generation}) {
			return quotaRecord{}, errors.New("health: invalid quota fence")
		}
		return r, nil
	}
	bound := r.ResetAt
	if bound == 0 {
		bound = r.Estimate
	}
	if max(r.Estimate, r.ResetAt, r.NotBefore, r.RuleUntil, r.LeaseUntil, r.NextCheckAt) >= 1<<53 ||
		r.Stage > 3 || r.Cleared >= r.Cycle || r.Cycle > r.Round || r.Round > r.Generation ||
		(r.Stage == 1) != (r.Round == r.Cycle) || r.Estimate == 0 ||
		r.NextCheckAt != max(bound, r.NotBefore, r.RuleUntil) ||
		(r.Lease == 0 && r.LeaseUntil != 0) ||
		(r.Lease != 0 && (r.Lease <= r.Round || r.Lease > r.Generation || r.LeaseUntil >= r.Estimate || r.ResetAt != 0)) {
		return quotaRecord{}, errors.New("health: invalid quota state")
	}
	return r, nil
}

func validQuotaKey(key HealthKey, field string, failureEpoch int64) bool {
	k, ok := parseHealthKey(field)
	return ok && k == key && k.Quality == "*" && k.AccountID > 0 && k.IdentityRevision > 0 && failureEpoch > 0
}

// applyQuota never establishes an epoch. Even an initial report must prove it
// was dispatched after the last account clear, using the synchronized origin.
func (h *RuntimeHealth) applyQuota(ctx context.Context, c quotaChange) (quotaReceipt, error) {
	if h.client == nil {
		return quotaReceipt{}, errors.New("health: no redis")
	}
	field := c.Key.String()
	if !validQuotaKey(c.Key, field, c.FailureEpoch) {
		return quotaReceipt{}, errors.New("health: invalid quota identity")
	}
	var route string
	switch c.Op {
	case quotaClaim:
		if c.Lease.Milliseconds() <= 0 || c.Quality == "" || c.Quality == "*" || strings.Contains(c.Quality, ":") {
			return quotaReceipt{}, errors.New("health: invalid quota claim")
		}
		key := c.Key
		key.Quality = c.Quality
		route = key.String()
	case quotaExhausted, quotaCompleted, quotaUncertain, quotaWindow, quotaRetire:
	default:
		return quotaReceipt{}, errors.New("health: invalid quota operation")
	}
	o := c.Origin
	if o == nil || o.seen.token == "" || o.seen.gen < 0 || o.version > o.seen.gen {
		return quotaReceipt{}, errors.New("health: invalid quota origin")
	}
	run, err := h.injectedRun(ctx)
	if err != nil {
		return quotaReceipt{}, err
	}
	v := h.view.Load()
	if v.epoch != o.seen.healthEpoch {
		return quotaReceipt{}, nil
	}
	seen := o.observed(c.Key.AccountID)
	// Losing the shared marker cannot authorize a pre-clear delivery.
	// Check the local proof here, not on the ordinary reservation path.
	if v.origin != nil && seen < v.origin.clears[c.Key.AccountID] {
		return quotaReceipt{}, nil
	}
	if row, ok := v.lookup(c.Key); ok && row.isolated && c.Op != quotaRetire {
		return quotaReceipt{}, nil // never reconstruct a lost record from local evidence
	}
	reply, err := h.client.Eval(ctx, healthQuotaLua, healthKeys, field, string(c.Op), c.FailureEpoch,
		seen, max(seen, v.high), run, o.seen.token, o.seen.runID,
		o.version, o.cycle, o.round, o.lease, route, c.Lease.Milliseconds(), c.RuleMinimum.Milliseconds(),
		c.NotBefore.UnixMilli(), c.ResetAt.UnixMilli()).Result()
	if err != nil || reply == int64(0) {
		return quotaReceipt{}, err
	}
	if c.Op == quotaRetire && reply == int64(-1) {
		// Only the version covered by the account scan can be retired locally.
		return quotaReceipt{Key: c.Key, Absent: true, Stamp: healthStamp{o.seen.healthEpoch, o.version}}, nil
	}
	stamp, vals, err := decodeHealthStamp(reply, 4)
	if err != nil || stamp.healthEpoch != o.seen.healthEpoch || stamp.gen <= max(seen, v.high) {
		return quotaReceipt{}, errors.New("health: invalid quota receipt")
	}
	receipt := quotaReceipt{Key: c.Key, Accepted: true, Stamp: stamp}
	if c.Op != quotaRetire {
		raw, _ := vals[0].(string)
		receipt.Record, err = parseQuotaRecord(raw)
		if err != nil || receipt.Record.Generation != stamp.gen || receipt.Record.FailureEpoch != c.FailureEpoch {
			return quotaReceipt{}, errors.New("health: invalid quota receipt record")
		}
	}
	return receipt, nil
}

// CompleteQuotaWindow replaces only the estimate of this confirmed round. The
// shared CAS also checks E, lease status and the 31-day usage horizon.
func (h *RuntimeHealth) CompleteQuotaWindow(ctx context.Context, task QuotaTask, until time.Time) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	r, err := h.applyQuota(ctx, quotaChange{Op: quotaWindow, Key: task.key(), FailureEpoch: task.FailureEpoch, Origin: task.Origin, ResetAt: until})
	if err != nil || !r.Accepted {
		return 0, err
	}
	return r.Stamp.gen, h.publishQuota(ctx, r)
}

// A restart can restore a full record, but a new counter namespace cannot
// certify a reused version. Compare even completed fences, not only suspensions.
func (row healthRow) quotaLost(q *quotaRecord, epoch healthEpoch) bool {
	old := row.quota
	return old != nil && (q == nil || q.Generation < old.Generation ||
		(q.Generation == old.Generation && (*q != *old || row.origin.seen.token != epoch.token)))
}

// A newer local record is concurrent progress, not a rewind of this read.
func (row healthRow) quotaAfter(stamp healthStamp) bool {
	return row.quota != nil && row.origin.seen.healthEpoch == stamp.healthEpoch && row.quota.Generation > stamp.gen
}

func (v *healthView) quotaRetired(k HealthKey, generation int64) bool {
	_, retired := v.quotaRetirement(k, generation)
	return retired
}

func (v *healthView) quotaRetirement(k HealthKey, generation int64) (int64, bool) {
	s := v.shards[uint8(k.AccountID)]
	if s == nil || s.fenceEpoch != v.epoch {
		return 0, false
	}
	gen := s.retired[k]
	return gen, generation <= gen
}

// Unlike ordinary cooldowns, neither absence nor a lower version is expiry.
// Return true for a missing/rewound observation, not for a concurrent receipt
// newer than the batch. Only a complete matching record releases isolation.
func (e *healthEdit) mergeQuota(k HealthKey, q *quotaRecord, observed int64) bool {
	row, ok := e.lookup(k)
	if !ok {
		row.State = StateReady
	}
	if q != nil {
		if e.quotaRetired(k, q.Generation) {
			return false
		}
		if e.origin != nil && q.Generation <= e.origin.clears[k.AccountID] {
			q = nil // stale field under a lost marker, not evidence of a newer cycle
		}
	}
	if old := row.quota; old != nil {
		if row.quotaAfter(healthStamp{e.epoch, observed}) {
			return false
		}
		if row.quotaLost(q, e.epoch) {
			if !row.isolated {
				row.isolated = true
				e.put(k, row)
			}
			return true
		}
		if row.origin.seen.healthEpoch == e.epoch && *q == *old && !row.isolated {
			return false
		}
	}
	if q != nil {
		row.quota, row.isolated = q, false
		row.origin = q.origin(healthStamp{healthEpoch: e.epoch})
		row.origin.due = q.Stage != 0 // only returned to a reservation at/after NextCheckAt
		e.put(k, row)
	}
	return false
}

// applyQuota may only write the dispatch epoch. A late reply can never move
// the root back to it; only a validated sweep can adopt a restored record.
func (h *RuntimeHealth) publishQuota(_ context.Context, receipt quotaReceipt) error {
	if !receipt.Accepted && !receipt.Absent {
		return nil
	}
	h.publishMu.Lock()
	defer h.publishMu.Unlock()
	v := h.view.Load()
	stamp, key := receipt.Stamp, receipt.Key
	if stamp.healthEpoch != v.epoch || (stamp.gen <= v.gen && receipt.Record.Generation != 0) {
		return nil
	}
	e := v.edit(stamp)
	if receipt.Record.Generation != 0 {
		// A sweep may have observed loss *after* its coverage boundary. The
		// original receipt cannot establish that the key is back in Redis.
		if row, ok := v.lookup(key); !ok || !row.isolated {
			e.mergeQuota(key, &receipt.Record, stamp.gen)
		}
	} else { // quotaRetire is the sole guarded field deletion
		if row, ok := v.lookup(key); ok && row.origin != nil && stamp.resolves(row.origin.seen, v.epoch) {
			e.put(key, row.withoutQuota())
		}
		if stamp.gen > v.gen {
			s := e.touch(uint8(key.AccountID))
			if s.retired == nil {
				s.retired = make(map[HealthKey]int64)
			}
			s.retired[key] = max(s.retired[key], stamp.gen)
		}
	}
	h.view.Store(&e.healthView)
	return nil
}
