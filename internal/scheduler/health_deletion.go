// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"strconv"

	"github.com/is7qin/c3api/internal/domain"
)

// One atomic observation: run, token, generation, and exactly two fields per
// identity. Unlike Sync, deletion must not establish an epoch or clean orphans.
const deletionQuotaLua = healthEpochReadLua + `
return {generation(), serverRun(ARGV[1]), epoch,
        redis.call('HMGET', '` + healthQuotaHash + `', unpack(ARGV, 2))}
`

// UnblockedAtDeletion grants evidence only for the original identity. Neither
// ordinary cooldowns nor elapsed deadlines participate in this decision.
func (h *RuntimeHealth) UnblockedAtDeletion(ctx context.Context, keys []domain.DeletionQuotaKey) map[domain.DeletionQuotaKey]bool {
	if h == nil || h.client == nil || len(keys) == 0 || len(keys) > 100 || ctx.Err() != nil {
		return nil
	}
	before := h.view.Load()
	if before == nil || before.epoch.token == "" {
		return nil
	}
	run, err := h.injectedRun(ctx)
	if err != nil {
		return nil
	}
	args := make([]any, 1, 1+2*len(keys))
	args[0] = run
	targets := make([]HealthKey, len(keys))
	for i, key := range keys {
		k := HealthKey{key.AccountID, "*", key.Fingerprint, key.IdentityRevision}
		field := k.String()
		if !validQuotaKey(k, field, key.FailureEpoch) {
			continue
		}
		targets[i] = k
		args = append(args, field, "@"+strconv.FormatInt(k.AccountID, 10))
	}
	if len(args) == 1 {
		return nil
	}
	reply, err := h.client.Eval(ctx, deletionQuotaLua, healthKeys, args...).Result()
	if err != nil || ctx.Err() != nil {
		return nil
	}
	stamp, values, err := decodeHealthStamp(reply, 4)
	after := h.view.Load()
	if err != nil || stamp.healthEpoch != before.epoch || stamp.healthEpoch != after.epoch || stamp.gen < before.high {
		return nil
	}
	fields, ok := values[0].([]any)
	if !ok || len(fields) != len(args)-1 {
		return nil
	}
	observed := healthSweep{cursor: stamp, quotaClears: make(map[int64]healthStamp)}
	allowed := make(map[domain.DeletionQuotaKey]bool, len(keys))
	for i, k := range targets {
		if k.AccountID == 0 {
			continue
		}
		raw, marker := fields[0], fields[1]
		fields = fields[2:]
		if err := observed.observeClear(k.AccountID, marker, true); err != nil {
			continue
		}
		clear := observed.quotaClears[k.AccountID]
		if marker != nil && clear.gen == 0 {
			continue // restored marker from a different counter namespace
		}
		q, err := observedQuota(raw, stamp.gen)
		if err != nil {
			continue
		}
		cleared, err := q.clearedBy(clear.gen)
		if err != nil {
			continue
		}
		if cleared {
			q = nil
		}
		if q != nil && (q.Stage != 0 || q.FailureEpoch != keys[i].FailureEpoch) {
			continue
		}
		// A concurrent receipt can expose local loss or pending exhaustion.
		// An unrelated publication must not invalidate healthy siblings.
		if before.permitsDeletion(k, stamp, clear, q) && (before == after || after.permitsDeletion(k, stamp, clear, q)) {
			allowed[keys[i]] = true
		}
	}
	return allowed
}

// At this point q is either absent or a verified completion, never a lease.
func (v *healthView) permitsDeletion(k HealthKey, stamp, clear healthStamp, q *quotaRecord) bool {
	// Only this identity's receipts in the read epoch can be ordered against
	// the cut. A higher global watermark might belong to an unrelated write.
	var localClear int64
	if v.origin != nil {
		localClear = v.origin.clears[k.AccountID]
	}
	if clear.gen < localClear && localClear <= stamp.gen {
		return false // lost or rewound durable clear
	}
	row, _ := v.lookup(k)
	laterQuota := !row.isolated && row.quotaAfter(stamp)
	if q != nil {
		retiredAt, retired := v.quotaRetirement(k, q.Generation)
		if retired && retiredAt <= stamp.gen {
			return false
		}
		// Complete coverage replaces pruned retirement fences. A covered
		// completion must still match, unless replaced after this read.
		replaced := laterQuota || max(retiredAt, localClear) > stamp.gen
		if !replaced && q.Generation <= v.gen && (row.quota == nil || *row.quota != *q) {
			return false
		}
	}
	if !laterQuota && row.quotaLost(q, v.epoch) && !clear.clearsQuota(row.origin.seen, v.epoch, quotaClearSweep) {
		return false
	}
	if row.pending != nil {
		// Pending has no shared version. Only the observed clear or completion
		// can cover it, never a later receipt or elapsed time.
		proof := healthRow{quota: q, origin: &QuotaOrigin{seen: stamp}}
		return row.pending.coveredBy(v.epoch, clear.gen, proof, 0)
	}
	return true
}
