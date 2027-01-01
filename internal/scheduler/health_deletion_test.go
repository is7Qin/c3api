// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/redisx"
)

func deletionClient(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("TEST_REENTRY_REDIS_ADDR")
	if addr == "" {
		t.Skip("set TEST_REENTRY_REDIS_ADDR to a dedicated empty Redis 8")
	}
	host, port, err := net.SplitHostPort(addr)
	require.True(t, err == nil && net.ParseIP(host).IsLoopback(), "explicit loopback required")
	p, err := strconv.ParseUint(port, 10, 16)
	require.True(t, err == nil && p != 0, "explicit port required")
	c, err := redisx.Open(redisx.Options{Addr: addr})
	require.True(t, err == nil, "open isolated Redis")
	t.Cleanup(func() { require.NoError(t, redisx.Close(c)) })
	empty := func(ctx context.Context) {
		info, err := c.Info(ctx, "server", "clients", "keyspace").Result()
		require.True(t, err == nil && strings.Contains(info, "\nredis_version:8."), "Redis 8 required")
		require.True(t, strings.Contains(info, "\nconnected_clients:1\r\n"), "exclusive client required")
		_, dbs, ok := strings.Cut(info, "# Keyspace\r\n")
		require.True(t, ok && strings.TrimSpace(dbs) == "", "empty server required")
	}
	empty(t.Context())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, c.Del(ctx, healthEpochKey, healthGenKey, healthQuotaHash, healthActiveZSet,
			healthRecordPrefix+healthKeyFor(2, "*", 3).String(), healthRecordPrefix+healthKeyFor(3, "*", 3).String(),
			healthTombstonePrefix+"account:10", healthTombstonePrefix+"account:11").Err())
		empty(ctx)
	})
	return c
}

// Count commands inside scripts too, not just client round trips.
func deletionStats(t *testing.T, c *redis.Client) map[string]int {
	t.Helper()
	info, err := c.Info(t.Context(), "commandstats").Result()
	require.True(t, err == nil)
	stats := make(map[string]int)
	for _, line := range strings.Fields(info) {
		cmd, rest, ok := strings.Cut(line, ":calls=")
		if ok {
			n, _, _ := strings.Cut(rest, ",")
			stats[cmd], err = strconv.Atoi(n)
			require.NoError(t, err)
		}
	}
	return stats
}

func TestReentryDeletionEvidenceRedis8(t *testing.T) {
	ctx := t.Context()
	c := deletionClient(t)
	writer, reader := NewRuntimeHealth(c, "writer", nil, nil), NewRuntimeHealth(c, "reader", nil, nil)
	writer.now = func() time.Time { return time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC) }
	reader.now = writer.now
	const epoch = int64(1<<53 + 1)
	key := func(id int64) domain.DeletionQuotaKey {
		return domain.DeletionQuotaKey{AccountID: id, Fingerprint: testIdentity, IdentityRevision: 3, FailureEpoch: epoch}
	}
	field := func(id int64) string { return healthKeyFor(id, "*", 3).String() }
	check := func(name string, id int64, want bool) {
		t.Run(name, func(t *testing.T) {
			base := reader.view.Load()
			got := reader.UnblockedAtDeletion(ctx, []domain.DeletionQuotaKey{key(id), key(999)})
			require.Same(t, base, reader.view.Load(), "deletion must not publish anything")
			require.True(t, got[key(999)], "independent healthy sibling")
			_, present := got[key(id)]
			require.Equal(t, want, present)
			require.Equal(t, want, got[key(id)])
		})
	}
	t.Run("no_epoch_no_bootstrap", func(t *testing.T) {
		require.Empty(t, reader.UnblockedAtDeletion(ctx, []domain.DeletionQuotaKey{key(1)}))
		require.ErrorIs(t, c.Get(ctx, healthEpochKey).Err(), redis.Nil)
	})
	require.NoError(t, c.Set(ctx, healthGenKey, int64(1<<53), 0).Err())
	require.NoError(t, writer.Sync(ctx))
	require.NoError(t, reader.Sync(ctx))
	check("two_replicas_empty", 1, true)
	t.Run("invalid_keys", func(t *testing.T) {
		invalid := key(2)
		invalid.Fingerprint = "bad:key"
		got := reader.UnblockedAtDeletion(ctx, []domain.DeletionQuotaKey{invalid, {}, key(1)})
		require.Len(t, got, 1)
		require.True(t, got[key(1)])
	})
	t.Run("empty_or_oversized_or_canceled", func(t *testing.T) {
		before := deletionStats(t, c)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		keys := make([]domain.DeletionQuotaKey, 101)
		for i := range keys {
			keys[i] = key(100 + int64(i))
		}
		require.Empty(t, reader.UnblockedAtDeletion(ctx, nil))
		require.Empty(t, reader.UnblockedAtDeletion(ctx, keys))
		require.Empty(t, reader.UnblockedAtDeletion(cancelled, keys[:1]))
		require.Empty(t, NewRuntimeHealth(nil, "unwired", nil, nil).UnblockedAtDeletion(ctx, keys[:1]))
		require.Equal(t, before["cmdstat_eval"], deletionStats(t, c)["cmdstat_eval"])
	})
	for i, state := range []HealthState{StateOPEN, StateRetryAfter} {
		id := int64(i + 2)
		_, err := writer.Throttle(ctx, healthKeyFor(id, "*", 3), state, time.Hour)
		require.NoError(t, err)
		_, err = writer.ExtendCooldown(ctx, healthKeyFor(id, "*", 3), state, writer.now().Add(2*time.Hour))
		require.NoError(t, err)
		check([]string{"ordinary_open", "bare_429_and_backoff"}[i], id, true)
	}
	exhaust := func(id int64) quotaReceipt {
		t.Helper()
		change := quotaDispatch(writer)
		change.Key.AccountID = id
		return quotaApply(t, writer, change, true)
	}
	active := exhaust(4)
	check("peer_exhausted", 4, false)
	t.Run("other_K", func(t *testing.T) {
		other := key(4)
		other.IdentityRevision++
		require.True(t, reader.UnblockedAtDeletion(ctx, []domain.DeletionQuotaKey{other})[other])
	})
	set := func(field, value string) {
		t.Helper()
		require.NoError(t, c.HSet(ctx, healthQuotaHash, field, value).Err())
	}
	remove := func(field string) { t.Helper(); require.NoError(t, c.HDel(ctx, healthQuotaHash, field).Err()) }
	// Age the shared estimate, then use the real claim and outcome CAS. No
	// timing race with the review clock and no assumption that expiry clears it.
	for _, id := range []int64{5, 6} {
		candidate := exhaust(id)
		gen := candidate.Stamp.gen
		set(field(id), fmt.Sprintf("%d:%d:0:%d:%d:1:1:0:0:0:0:0:1", gen, epoch, gen, gen))
		check("expired_unreviewed", id, false)
		require.NoError(t, reader.Sync(ctx))
		claim := quotaChange{Key: candidate.Key, FailureEpoch: epoch, Origin: candidate.Record.origin(candidate.Stamp), Op: quotaClaim, Quality: "q", Lease: time.Minute}
		lease := quotaApply(t, writer, claim, true)
		check("claimed", id, false)
		outcome := quotaChange{Key: candidate.Key, FailureEpoch: epoch, Origin: lease.leaseOrigin(), Op: quotaUncertain}
		if id == 6 {
			outcome.Op = quotaCompleted
		}
		result := quotaApply(t, writer, outcome, true)
		if id == 5 {
			check("uncertain", id, false)
		} else {
			check("completed_over_local_exhaustion", id, true)
			// An unrelated receipt advances high, not complete coverage.
			require.NoError(t, reader.publishQuota(ctx, exhaust(7)))
			require.Less(t, reader.view.Load().gen, result.Stamp.gen)
			require.Greater(t, reader.view.Load().high, result.Stamp.gen)
			check("new_completion_below_unrelated_high", id, true)
		}
	}
	pending := func(h *RuntimeHealth, id int64) {
		h.publishMu.Lock()
		defer h.publishMu.Unlock()
		v := h.view.Load()
		k := healthKeyFor(id, "*", 3)
		row, ok := v.lookup(k)
		if !ok {
			row.State = StateReady
		}
		row.pending = &pendingQuota{quotaChange: quotaChange{Key: k, FailureEpoch: epoch, Origin: v.origin, Op: quotaExhausted}}
		h.putPending(v, k, row)
	}
	t.Run("pending_on_both_sides_of_completion", func(t *testing.T) {
		h := NewRuntimeHealth(c, "pending", nil, nil)
		h.view.Store(reader.view.Load())
		pending(h, 6)
		require.True(t, h.UnblockedAtDeletion(ctx, []domain.DeletionQuotaKey{key(6)})[key(6)])
		require.NoError(t, h.Sync(ctx))
		pending(h, 6)
		require.Empty(t, h.UnblockedAtDeletion(ctx, []domain.DeletionQuotaKey{key(6)}))
	})
	pending(reader, 10)
	check("local_pending_only", 10, false)
	_, err := writer.ClearAccount(ctx, 10)
	require.NoError(t, err)
	check("clear_covers_pending", 10, true)
	exhaust(11)
	require.NoError(t, reader.Sync(ctx))
	pending(reader, 10)
	check("pending_after_clear", 10, false)
	_, err = writer.ClearAccount(ctx, 11)
	require.NoError(t, err)
	check("clear_covers_uncleaned_record", 11, true)
	require.True(t, c.HExists(ctx, healthQuotaHash, field(11)).Val(), "must not clean the orphan")
	require.NoError(t, reader.Sync(ctx))
	check("clear_after_cleanup", 11, true)
	check("same_completion_within_coverage", 6, true)
	for _, name := range []string{"post_read_clear_and_retirement", "completion_replayed_after_retire", "completion_replayed_after_prune"} {
		t.Run(name, func(t *testing.T) {
			h := NewRuntimeHealth(c, "retiring", nil, nil)
			h.now = reader.now
			h.view.Store(reader.view.Load())
			k := healthKeyFor(6, "*", 3)
			row, ok := h.view.Load().lookup(k)
			require.True(t, ok && row.quota != nil && row.quota.Stage == 0)
			prior, err := c.HGet(ctx, healthQuotaHash, k.String()).Result()
			require.NoError(t, err)
			retire := func() quotaReceipt {
				t.Helper()
				r := quotaApply(t, h, quotaChange{Key: k, FailureEpoch: epoch, Origin: row.origin, Op: quotaRetire}, true)
				require.NoError(t, h.publishQuota(ctx, r))
				return r
			}
			if name == "post_read_clear_and_retirement" {
				afterHealthEval(c, func(*redis.Cmd) {
					retire()
					_, err := h.ClearAccount(ctx, 11)
					require.NoError(t, err)
				})
				got := h.UnblockedAtDeletion(ctx, []domain.DeletionQuotaKey{key(6), key(11)})
				set(field(6), prior)
				require.True(t, h.view.Load().quotaRetired(k, row.quota.Generation))
				require.Equal(t, map[domain.DeletionQuotaKey]bool{key(6): true, key(11): true}, got)
				return
			}
			receipt := retire()
			require.True(t, h.view.Load().quotaRetired(k, row.quota.Generation))
			if name == "completion_replayed_after_prune" {
				require.NoError(t, h.Sync(ctx))
				require.GreaterOrEqual(t, h.view.Load().gen, receipt.Stamp.gen)
				require.False(t, h.view.Load().quotaRetired(k, row.quota.Generation))
			}
			set(field(6), prior)
			require.Empty(t, h.UnblockedAtDeletion(ctx, []domain.DeletionQuotaKey{key(6)}))
		})
	}
	remove("@11")
	check("lost_clear", 11, false)
	t.Run("post_read_receipts_are_per_key", func(t *testing.T) {
		h := NewRuntimeHealth(c, "local", nil, nil)
		h.view.Store(reader.view.Load())
		require.NoError(t, h.publishQuota(ctx, exhaust(13)))
		remove(field(13)) // loss already known to the initial view
		late := exhaust(14)
		remove(field(14)) // loss exposed only by a delayed receipt
		afterHealthEval(c, func(*redis.Cmd) {
			require.NoError(t, h.publishQuota(ctx, late))
			pending(h, 15) // no ordering proof for an unresolved local report
			for _, id := range []int64{13, 15, 16} {
				require.NoError(t, h.publishQuota(ctx, exhaust(id)))
			}
		})
		got := h.UnblockedAtDeletion(ctx, []domain.DeletionQuotaKey{key(13), key(14), key(15), key(16), key(999)})
		require.Equal(t, map[domain.DeletionQuotaKey]bool{key(16): true, key(999): true}, got)
	})
	// A reply that reaches the local view while the read is in flight can
	// expose loss. Re-reading only Redis or only the initial root misses it.
	late := exhaust(12)
	remove(field(12))
	t.Run("late_receipt", func(t *testing.T) {
		afterHealthEval(c, func(*redis.Cmd) { require.NoError(t, reader.publishQuota(ctx, late)) })
		got := reader.UnblockedAtDeletion(ctx, []domain.DeletionQuotaKey{key(12), key(999)})
		require.False(t, got[key(12)])
		require.True(t, got[key(999)])
	})
	require.NoError(t, reader.publishQuota(ctx, late)) // also exercise isolation when running only that subtest
	require.NoError(t, reader.Sync(ctx))
	check("isolated_missing", 12, false)
	require.NoError(t, reader.publishQuota(ctx, late))
	check("late_receipt_cannot_release_isolation", 12, false)
	// Malformed and contradictory evidence is local to a row, not the batch.
	stamp := reader.view.Load().origin.seen
	clear := func(g int64) string { return fmt.Sprintf("%s:%s:%d", stamp.runID, stamp.token, g) }
	completed := func(g, e int64) string { return fmt.Sprintf("%d:%d:%d:0:0:0:0:0:0:0:0:0:0", g, e, g) }
	set(field(4), completed(stamp.gen, epoch))
	check("different_completion_at_coverage", 4, false)
	set(field(4), completed(active.Stamp.gen, epoch))
	check("same_generation_different_record", 4, false)
	set(field(4), completed(active.Stamp.gen-1, epoch))
	check("rewound_completion", 4, false)
	remove(field(6))
	check("lost_completion", 6, false)
	for i, tc := range []struct{ name, row, marker string }{
		{"malformed_record", "broken", ""}, {"malformed_marker", "", "broken"},
		{"future_record", completed(stamp.gen+1, epoch), ""}, {"future_clear", "", clear(stamp.gen + 1)},
		{"other_token", "", stamp.runID + ":foreign:1"}, {"wrong_E", completed(stamp.gen, epoch-1), ""},
		{"clear_conflict", completed(stamp.gen, epoch), clear(stamp.gen)},
	} {
		id := 20 + int64(i)
		if tc.row != "" {
			set(field(id), tc.row)
		}
		if tc.marker != "" {
			set(fmt.Sprintf("@%d", id), tc.marker)
		}
		check(tc.name, id, false)
	}
	for _, tc := range []struct {
		name, k string
		value   any
	}{
		{"rollback", healthGenKey, stamp.gen - 1}, {"broken_generation", healthGenKey, "bad"},
		{"token_changed", healthEpochKey, "other"}, {"missing_token", healthEpochKey, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original, err := c.Get(ctx, tc.k).Result()
			require.NoError(t, err)
			defer func() { require.NoError(t, c.Set(ctx, tc.k, original, 0).Err()) }()
			if tc.value == nil {
				require.NoError(t, c.Del(ctx, tc.k).Err())
			} else {
				require.NoError(t, c.Set(ctx, tc.k, tc.value, 0).Err())
			}
			require.Empty(t, reader.UnblockedAtDeletion(ctx, []domain.DeletionQuotaKey{key(1)}))
			if tc.value == nil {
				require.ErrorIs(t, c.Get(ctx, tc.k).Err(), redis.Nil)
			}
		})
	}
	for _, mode := range []string{"no_reply", "run_changed", "epoch_changed_locally"} {
		t.Run(mode, func(t *testing.T) {
			h := NewRuntimeHealth(c, "stale", nil, nil)
			h.view.Store(reader.view.Load())
			afterHealthEval(c, func(cmd *redis.Cmd) {
				switch mode {
				case "no_reply":
					cmd.SetVal(nil)
				case "run_changed":
					cmd.Val().([]any)[1] = "other"
				case "epoch_changed_locally":
					h.view.Store(&healthView{})
				}
			})
			require.Empty(t, h.UnblockedAtDeletion(ctx, []domain.DeletionQuotaKey{key(1)}))
		})
	}
	t.Run("one_read_only_batch_100", func(t *testing.T) {
		keys := make([]domain.DeletionQuotaKey, 100)
		for i := range keys {
			keys[i] = key(100 + int64(i))
		}
		before := deletionStats(t, c)
		got := reader.UnblockedAtDeletion(ctx, keys)
		after := deletionStats(t, c)
		require.Len(t, got, 100)
		require.Equal(t, 1, after["cmdstat_eval"]-before["cmdstat_eval"])
		require.Equal(t, 1, after["cmdstat_hmget"]-before["cmdstat_hmget"])
		for command, n := range after {
			switch command {
			case "cmdstat_eval", "cmdstat_info", "cmdstat_get", "cmdstat_hmget":
			default:
				require.Equal(t, before[command], n, "unexpected Redis operation: %s", command)
			}
		}
	})
}
