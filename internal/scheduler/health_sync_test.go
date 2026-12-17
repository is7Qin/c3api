// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestHealthBatchCleanupRechecks(t *testing.T) {
	ctx := t.Context()
	mr, c := newHealthTestRedis(t)
	h, _ := newFixedClockHealth(t, c, "local")
	peer, _ := newFixedClockHealth(t, c, "peer")
	key, tomb := healthKeyFor(7, "q", 1), healthKeyFor(8, "q", 1)
	_, err := h.Throttle(ctx, key, StateOPEN, time.Second)
	require.NoError(t, err)
	gen, err := peer.Throttle(ctx, tomb, StateOPEN, time.Hour)
	require.NoError(t, err)
	_, err = peer.MarkReady(ctx, tomb, gen, time.Second)
	require.NoError(t, err)
	mr.FastForward(time.Second)
	h.syncHook = func(stage string) {
		if stage != "beforeCleanup" {
			return
		}
		_, err := peer.Throttle(ctx, key, StateRetryAfter, time.Minute)
		require.NoError(t, err)
		gen, err := peer.Throttle(ctx, tomb, StateOPEN, time.Hour)
		require.NoError(t, err)
		_, err = peer.MarkReady(ctx, tomb, gen, time.Minute)
		require.NoError(t, err)
	}
	require.NoError(t, h.Sync(ctx))
	require.Equal(t, StateRetryAfter, h.View()[key].State)
	require.EqualValues(t, 4, h.View()[key].Generation)
	require.NoError(t, c.ZScore(ctx, healthActiveZSet, key.String()).Err())
	require.Equal(t, "6", c.HGet(ctx, healthTombstoneHash, tomb.String()).Val())
	require.Equal(t, ":"+c.Get(ctx, healthEpochKey).Val()+":6", c.Get(ctx, healthTombstonePrefix+tomb.String()).Val())
	require.NotContains(t, h.View(), tomb)
	require.EqualValues(t, 3, h.Stats().(RuntimeHealthStats).Generation)
}

func TestHealthBatchUnchangedShard(t *testing.T) {
	ctx := t.Context()
	_, c := newHealthTestRedis(t)
	h, _ := newFixedClockHealth(t, c, "local")
	for _, id := range []int64{1, 257} {
		_, err := h.Throttle(ctx, healthKeyFor(id, "q", 1), StateOPEN, time.Hour)
		require.NoError(t, err)
	}
	_, err := h.ClearAccount(ctx, 257)
	require.NoError(t, err)
	require.NoError(t, h.Sync(ctx))
	old := h.view.Load()
	require.NoError(t, h.Sync(ctx))
	require.Same(t, old.shards[1], h.view.Load().shards[1], "an already covered marker must not force a shard copy")
	_, err = h.Throttle(ctx, healthKeyFor(2, "q", 1), StateRetryAfter, time.Minute)
	require.NoError(t, err)
	require.Same(t, old.shards[1], h.view.Load().shards[1])
}

func TestHealthBatchClearAccounts(t *testing.T) {
	ctx := t.Context()
	_, c := newHealthTestRedis(t)
	h, _ := newFixedClockHealth(t, c, "local")
	current, prior := healthEpoch{"", "current"}, healthEpoch{"A", "old"}
	require.NoError(t, c.MSet(ctx, healthEpochKey, current.token, healthGenKey, 10).Err())

	covered, newer := healthKeyFor(7, "covered", 1), healthKeyFor(7, "newer", 2)
	retained, foreign := healthKeyFor(263, "retained", 1), healthKeyFor(263, "foreign", 1)
	neighbor, other := healthKeyFor(519, "q", 1), healthKeyFor(8, "q", 1)
	old := healthKeyFor(10, "q", 1)
	base := &healthView{epoch: current, gen: 3, high: 3}
	base.shards[7] = &healthShard{entries: map[HealthKey]healthRow{
		retained: {healthEntry{Key: retained, Generation: 1}, prior},
		foreign:  {healthEntry{Key: foreign, Generation: 1}, healthEpoch{"B", "old"}},
		neighbor: {healthEntry{Key: neighbor, Generation: 2}, current},
	}}
	base.shards[8] = &healthShard{entries: map[HealthKey]healthRow{
		other: {healthEntry{Key: other, Generation: 1}, current},
	}}
	base.shards[10] = &healthShard{entries: map[HealthKey]healthRow{
		old: {healthEntry{Key: old, Generation: 20}, prior},
	}}
	h.view.Store(base)
	s := healthSweep{
		start: healthStamp{current, 5}, cursor: healthStamp{current, 10},
		index:  map[HealthKey]int{covered: 0, newer: 1},
		fields: []string{covered.String(), newer.String()}, activeCount: 2,
		facts: []healthFact{
			{entry: healthEntry{Key: covered, State: StateOPEN, Generation: 3}},
			{entry: healthEntry{Key: newer, State: StateRetryAfter, Generation: 6}},
		},
		clears: map[int64]healthStamp{
			7: {current, 4}, 263: {prior, 12}, // no new fences, but both markers resolve rows
			9: {current, 10}, 265: {current, 8}, // distinct fences on an empty shard
			10: {current, 5}, // covered marker, retained row, no earlier edit to this shard
		},
	}
	require.NoError(t, h.finishSweep(ctx, &s, base))
	after := h.view.Load()
	require.NotContains(t, after.shards[7].entries, covered)
	require.NotContains(t, after.shards[7].entries, retained)
	for _, key := range []HealthKey{newer, foreign, neighbor} {
		require.Contains(t, after.shards[7].entries, key)
	}
	require.Empty(t, after.shards[7].cleared)
	require.Same(t, base.shards[8], after.shards[8])
	require.Contains(t, base.shards[7].entries, retained)
	require.NotContains(t, base.shards[7].entries, newer)
	require.Contains(t, base.shards[10].entries, old)
	require.NotContains(t, after.shards[10].entries, old)
	require.Nil(t, base.shards[9])
	require.NotNil(t, after.shards[9])
	require.Equal(t, map[int64]int64{9: 10, 265: 8}, after.shards[9].cleared)

	// Repeated markers and a weaker fence must not copy the shard or let a
	// pre-clear write through, even though no row was visible at clear time.
	s = healthSweep{start: s.start, cursor: s.cursor, clears: s.clears}
	s.clears[9] = healthStamp{current, 7}
	require.NoError(t, h.finishSweep(ctx, &s, after))
	require.Same(t, after.shards[7], h.view.Load().shards[7])
	require.Same(t, after.shards[9], h.view.Load().shards[9])
	late := healthKeyFor(9, "q", 1)
	require.NoError(t, h.publishReceipt(ctx, healthStamp{current, 9}, healthFact{entry: healthEntry{Key: late, Generation: 9}}, nil))
	require.NotContains(t, h.View(), late)
}

func BenchmarkHealthClearBatch(b *testing.B) {
	for _, n := range []int{256, 1024, 4096} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			epoch := healthEpoch{"a", "b"}
			stamp := healthStamp{epoch, 2}
			v := &healthView{epoch: epoch, gen: 2, high: 2}
			shard := &healthShard{entries: make(map[HealthKey]healthRow, n), fenceEpoch: epoch}
			v.shards[7] = shard
			s := healthSweep{clears: make(map[int64]healthStamp, n), start: stamp, cursor: stamp}
			// Covered markers and unrelated live rows all share shard 7.
			for i := range n {
				k := healthKeyFor(7+int64(i)*256, "q", 1)
				shard.entries[k] = healthRow{healthEntry{Key: k, State: StateOPEN, Generation: 1}, epoch}
				s.clears[k.AccountID+int64(n)*256] = stamp
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				e := v.edit(stamp)
				e.clearAccounts(s.clears)
				e.prune()
				if e.shards[7] != shard || len(shard.entries) != n {
					b.Fatal("covered markers copied the shard or lost unrelated rows")
				}
			}
		})
	}
}

func BenchmarkHealthClearReceipt(b *testing.B) {
	epoch := healthEpoch{"a", "b"}
	stamp := healthStamp{epoch, 2}
	v := &healthView{epoch: epoch, gen: 2, high: 2}
	neighbor := healthKeyFor(263, "q", 1)
	v.shards[7] = &healthShard{fenceEpoch: epoch, entries: map[HealthKey]healthRow{
		neighbor: {healthEntry{Key: neighbor, Generation: 1}, epoch},
	}}
	fact := healthFact{entry: healthEntry{Key: HealthKey{AccountID: 7}}, clear: true, tomb: stamp}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		e := v.edit(stamp)
		e.merge(fact, 0)
		if e.shards[7] != v.shards[7] || len(e.shards[7].entries) != 1 {
			b.Fatal("covered receipt disturbed a same-shard neighbor")
		}
	}
}

func TestHealthBatchRollbackInvalidatesEpoch(t *testing.T) {
	for _, stage := range []string{"beforeCleanup", "beforePublish"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			mr, c := newHealthTestRedis(t)
			h, _ := newFixedClockHealth(t, c, "local")
			peer, _ := newFixedClockHealth(t, c, "peer")
			key := healthKeyFor(1, "q", 1)
			_, err := h.Throttle(ctx, key, StateOPEN, time.Minute)
			require.NoError(t, err)
			_, err = peer.Throttle(ctx, healthKeyFor(2, "q", 1), StateOPEN, time.Second)
			require.NoError(t, err)
			mr.FastForward(time.Second) // force a cleanup batch
			before := h.view.Load()
			h.syncHook = func(at string) {
				if at != stage {
					return
				}
				require.NoError(t, c.Del(ctx, healthRecordPrefix+key.String(), healthGenKey).Err())
				fresh, _ := newFixedClockHealth(t, c, "fresh")
				gen, err := fresh.Throttle(ctx, key, StateRetryAfter, time.Minute)
				require.NoError(t, err)
				require.EqualValues(t, 1, gen)
				require.Equal(t, before.epoch.token, c.Get(ctx, healthEpochKey).Val())
			}
			require.Error(t, h.Sync(ctx), "the sweep observed 2 then 1")
			require.Same(t, before, h.view.Load())
			require.NotEqual(t, before.epoch.token, c.Get(ctx, healthEpochKey).Val(), "the failed sweep alone saw the rollback")
			h.syncHook = nil
			require.NoError(t, h.Sync(ctx))
			require.Equal(t, StateRetryAfter, h.View()[key].State, "gen 1 reused in a new epoch")
		})
	}
}

func TestHealthBatchLocalAdvanceThenRewind(t *testing.T) {
	ctx := t.Context()
	_, c := newHealthTestRedis(t)
	h, _ := newFixedClockHealth(t, c, "local")
	key := healthKeyFor(1, "q", 1)
	_, err := h.Throttle(ctx, key, StateOPEN, time.Minute)
	require.NoError(t, err)
	h.syncHook = func(stage string) {
		if stage == "beforePublish" {
			_, err := h.Throttle(ctx, key, StateRetryAfter, time.Hour)
			require.NoError(t, err)
			require.NoError(t, c.Set(ctx, healthGenKey, 1, 0).Err())
		}
	}
	require.Error(t, h.Sync(ctx), "even a rollback to the start value is observable after a local receipt")
	require.EqualValues(t, 2, h.View()[key].Generation)
	require.Zero(t, h.Stats().(RuntimeHealthStats).Generation)
}

func TestHealthBatchProgress(t *testing.T) {
	ctx := t.Context()
	_, c := newHealthTestRedis(t)
	h, _ := newFixedClockHealth(t, c, "local")
	peer, _ := newFixedClockHealth(t, c, "peer")
	// Three live batches, plus stale members and both live/expired tombstones.
	p := c.Pipeline()
	p.Set(ctx, healthEpochKey, "batch", 0)
	until := fixedHealthNow.Add(time.Minute).UnixMilli()
	for i := int64(1); i <= 905; i++ {
		field := healthKeyFor(i, "q", 1).String()
		switch {
		case i <= 513:
			p.HSet(ctx, healthRecordPrefix+field, "state", "OPEN", "ttl", 60000, "until", until, "rev", 1, "gen", i)
			p.PExpire(ctx, healthRecordPrefix+field, time.Minute)
			p.ZAdd(ctx, healthActiveZSet, redis.Z{Member: field, Score: float64(i)})
		case i <= 635:
			p.ZAdd(ctx, healthActiveZSet, redis.Z{Member: field, Score: float64(i)})
		default:
			p.HSet(ctx, healthTombstoneHash, field, i)
			if i > 755 {
				p.Set(ctx, healthTombstonePrefix+field, ":batch:"+strconv.FormatInt(i, 10), time.Minute)
			}
		}
	}
	p.Set(ctx, healthGenKey, "905", 0)
	_, err := p.Exec(ctx)
	require.NoError(t, err)
	calls := 0
	c.AddHook(healthRedisHook(func(next redis.ProcessHook) redis.ProcessHook {
		return func(ctx context.Context, cmd redis.Cmder) error {
			calls++
			return next(ctx, cmd)
		}
	}))
	for pass := range int64(3) {
		start := 905 + pass
		next := healthKeyFor(1000+pass, "q", 1)
		h.syncHook = func(stage string) {
			if stage == "beforeGenAfter" {
				_, err := peer.Throttle(ctx, next, StateRetryAfter, time.Minute)
				require.NoError(t, err)
			}
		}
		calls = 0
		require.NoError(t, h.Sync(ctx))
		require.LessOrEqual(t, calls, 12, "four batches + cleanup + constant boundaries, including one interleaved peer write")
		require.Equal(t, start, h.Stats().(RuntimeHealthStats).Generation)
		require.EqualValues(t, 1, h.View()[healthKeyFor(1, "q", 1)].Generation)
		require.NotContains(t, h.View(), next)
		if pass == 0 {
			require.EqualValues(t, 536, c.ZCard(ctx, healthActiveZSet).Val(), "100 expired active members removed")
			require.EqualValues(t, 170, c.HLen(ctx, healthTombstoneHash).Val(), "100 expired tombs removed")
		} else {
			require.Equal(t, start, h.View()[healthKeyFor(999+pass, "q", 1)].Generation)
			require.EqualValues(t, 150, c.HLen(ctx, healthTombstoneHash).Val(), "live markers retained")
		}
	}
}

func TestHealthBatchMerge(t *testing.T) {
	ctx := t.Context()
	key := healthKeyFor(4, "q", 1)
	for _, action := range []string{"rewrite", "extend", "ready", "clear", "read error", "counter error", "cleanup error"} {
		t.Run(action, func(t *testing.T) {
			_, c := newHealthTestRedis(t)
			h, now := newFixedClockHealth(t, c, "self")
			peer, _ := newFixedClockHealth(t, c, "peer")
			gen, err := h.Throttle(ctx, key, StateOPEN, time.Minute)
			require.NoError(t, err)
			require.NoError(t, h.Sync(ctx))
			other := healthKeyFor(5, "q", 1)
			_, err = peer.Throttle(ctx, other, StateRetryAfter, time.Minute)
			require.NoError(t, err)
			expectError := action == "counter error" || action == "read error" || action == "cleanup error"
			if action == "cleanup error" {
				require.NoError(t, c.ZAdd(ctx, healthActiveZSet, redis.Z{Member: healthKeyFor(6, "q", 1).String()}).Err())
			}
			h.syncHook = func(stage string) {
				if stage == "beforeGenAfter" {
					var err error
					switch action {
					case "extend":
						_, err = h.ExtendCooldown(ctx, key, StateOPEN, now.Add(time.Hour))
					case "ready":
						_, err = h.MarkReady(ctx, key, gen, time.Minute)
					case "clear":
						_, err = h.ClearAccount(ctx, 4)
					default:
						_, err = h.Throttle(ctx, key, StateRetryAfter, time.Minute)
					}
					require.NoError(t, err)
					if action == "read error" {
						require.NoError(t, c.Close())
					}
				}
				if stage == "beforePublish" && action == "counter error" {
					require.NoError(t, c.Set(ctx, healthGenKey, "3x", 0).Err())
				}
				if stage == "beforeCleanup" && action == "cleanup error" {
					require.NoError(t, c.Set(ctx, healthActiveZSet, "wrong type", 0).Err())
				}
			}
			err = h.Sync(ctx)
			if expectError {
				require.Error(t, err)
				require.NotContains(t, h.View(), other)
				require.EqualValues(t, 1, h.Stats().(RuntimeHealthStats).Generation)
			} else {
				require.NoError(t, err)
				require.Contains(t, h.View(), other)
				require.EqualValues(t, 2, h.Stats().(RuntimeHealthStats).Generation)
			}
			switch action {
			case "ready", "clear":
				require.NotContains(t, h.View(), key)
			case "extend":
				require.Equal(t, now.Add(time.Hour).UnixMilli(), h.View()[key].ExpiresAt)
			default:
				require.EqualValues(t, 3, h.View()[key].Generation)
				require.Equal(t, StateRetryAfter, h.View()[key].State)
			}
		})
	}
}

func TestHealthBatchExpiry(t *testing.T) {
	ctx := t.Context()
	mr, c := newHealthTestRedis(t)
	h, now := newFixedClockHealth(t, c, "local")
	key := healthKeyFor(7, "q", 1)
	peer, _ := newFixedClockHealth(t, c, "peer")
	_, err := peer.Throttle(ctx, key, StateOPEN, time.Minute)
	require.NoError(t, err)
	*now = now.Add(30 * time.Second)
	require.NoError(t, h.Sync(ctx))
	first := h.View()[key]
	require.Equal(t, fixedHealthNow.Add(time.Minute).UnixMilli(), first.ExpiresAt)
	*now = now.Add(time.Hour)
	require.NoError(t, h.Sync(ctx))
	require.Equal(t, first, h.View()[key], "no sliding expiry or wall-clock early release")
	require.NoError(t, c.ZRem(ctx, healthActiveZSet, key.String()).Err())
	require.NoError(t, h.Sync(ctx))
	require.Equal(t, first, h.View()[key], "read local keys even without an index member")
	mr.FastForward(time.Minute)
	require.NoError(t, h.Sync(ctx))
	require.Empty(t, h.View())
	require.EqualValues(t, 1, h.Stats().(RuntimeHealthStats).Generation)
}

func TestHealthOrphanMarkerScope(t *testing.T) {
	for _, tc := range []struct {
		name, account, marker string
		invalid               bool
	}{
		{"none", "", "", false},
		{"prefix", "17", ":current:3", false},
		{"old", "177", ":current:1", false},
		{"equal", "177", ":current:2", false},
		{"equal with missing sibling", "177", ":current:2", true},
		{"indexed with missing sibling", "177", ":current:2", true},
		{"run", "177", "other:current:3", false},
		{"token", "177", ":other:3", false},
		{"malformed", "177", ":current:03", true},
		{"future", "177", ":current:4", true},
		{"overflow", "177", ":current:9223372036854775808", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			mr, c := newHealthTestRedis(t)
			h, now := newFixedClockHealth(t, c, "local")
			require.NoError(t, c.Set(ctx, healthEpochKey, "current", 0).Err())
			missing, live := healthKeyFor(177, "a", 1), healthKeyFor(177, "b", 1)
			if tc.name == "equal with missing sibling" || tc.name == "indexed with missing sibling" {
				_, err := h.Throttle(ctx, missing, StateProbing, time.Hour)
				require.NoError(t, err)
				require.NoError(t, c.Del(ctx, healthRecordPrefix+missing.String()).Err())
			} else {
				require.NoError(t, c.Set(ctx, healthGenKey, "1", 0).Err())
			}
			_, err := h.Throttle(ctx, live, StateOPEN, time.Hour)
			require.NoError(t, err)
			if tc.name == "indexed with missing sibling" {
				require.NoError(t, c.ZRem(ctx, healthActiveZSet, missing.String()).Err())
			} else {
				require.NoError(t, c.Del(ctx, healthActiveZSet).Err())
			}
			require.NoError(t, c.Set(ctx, healthGenKey, "3", 0).Err())
			if tc.marker != "" {
				require.NoError(t, c.Set(ctx, healthTombstonePrefix+"account:"+tc.account, tc.marker, time.Minute).Err())
			}
			before, view := mr.Dump(), h.view.Load()
			err = h.Sync(ctx)
			if tc.invalid {
				require.Error(t, err)
				require.Same(t, view, h.view.Load())
			} else {
				require.NoError(t, err)
				require.NotContains(t, h.View(), missing)
			}
			require.Equal(t, StateOPEN, h.EffectiveState(177, "b", testIdentity, 1))
			require.Same(t, view.shards[177], h.view.Load().shards[177], "a non-covering marker must not dirty the shard")
			require.Equal(t, before, mr.Dump())
			require.Equal(t, time.Hour, mr.TTL(healthRecordPrefix+live.String()))
			_, err = h.Throttle(ctx, live, StateRetryAfter, time.Minute)
			require.NoError(t, err)
			require.Equal(t, now.Add(time.Hour).UnixMilli(), h.View()[live].ExpiresAt)
			require.Equal(t, time.Hour, mr.TTL(healthRecordPrefix+live.String()))
		})
	}
}

func TestHealthOrphanDuringSweep(t *testing.T) {
	for _, when := range []string{"after list", "after first batch", "replacement", "no clear"} {
		t.Run(when, func(t *testing.T) {
			ctx := t.Context()
			mr, c := newHealthTestRedis(t)
			h, now := newFixedClockHealth(t, c, "reader")
			cold, _ := newFixedClockHealth(t, c, "cold")
			key := healthKeyFor(7, "early", 1)
			rec := healthRecordPrefix + key.String()
			_, err := h.Throttle(ctx, key, StateOPEN, time.Hour)
			require.NoError(t, err)
			var siblings int64
			if when == "after first batch" {
				// Only the missing sibling in the second batch can supply the proof.
				for i := 1; i < healthBatchSize; i++ {
					_, err := h.Throttle(ctx, healthKeyFor(8, strconv.Itoa(i), 1), StateOPEN, time.Hour)
					require.NoError(t, err)
				}
				_, err := h.Throttle(ctx, healthKeyFor(7, "late", 1), StateOPEN, time.Hour)
				require.NoError(t, err)
				siblings = 1
			}
			removed := false
			c.AddHook(healthRedisHook(func(next redis.ProcessHook) redis.ProcessHook {
				return func(ctx context.Context, cmd redis.Cmder) error {
					err := next(ctx, cmd)
					trigger := cmd.Name() == "zrange"
					if when == "after first batch" {
						trigger = cmd.Name() == "eval" && cmd.Args()[1] == healthBatchLua
					}
					if err != nil || removed || !trigger {
						return err
					}
					removed = true
					n, err := c.ZRem(ctx, healthActiveZSet, key.String()).Result()
					require.NoError(t, err)
					require.EqualValues(t, 1, n)
					if when != "no clear" {
						n, err = cold.ClearAccount(ctx, key.AccountID)
						require.NoError(t, err)
						require.Equal(t, siblings, n)
					}
					return nil
				}
			}))
			h.syncHook = func(stage string) {
				if when == "replacement" && stage == "beforePublish" {
					_, err := cold.Throttle(ctx, key, StateRetryAfter, time.Minute)
					require.NoError(t, err)
				}
			}
			before := h.view.Load()
			err = h.Sync(ctx)
			require.True(t, removed)
			switch when {
			case "no clear":
				require.NoError(t, err)
				require.Equal(t, StateOPEN, h.EffectiveState(7, "early", testIdentity, 1))
				require.Equal(t, time.Hour, mr.TTL(rec))
				return
			case "replacement":
				require.ErrorContains(t, err, "orphan reindexed")
				require.Same(t, before, h.view.Load())
				h.syncHook = nil
			default:
				require.NoError(t, err)
				require.NotContains(t, h.View(), key)
				require.False(t, mr.Exists(rec))
				mr.FastForward(31 * time.Second)
				gen, err := h.ExtendCooldown(ctx, key, StateOPEN, now.Add(2*time.Hour))
				require.NoError(t, err)
				require.Zero(t, gen)
				_, err = cold.Throttle(ctx, key, StateRetryAfter, time.Minute)
				require.NoError(t, err)
			}
			require.NoError(t, h.Sync(ctx))
			require.Equal(t, StateRetryAfter, h.View()[key].State)
			require.Equal(t, now.Add(time.Minute).UnixMilli(), h.View()[key].ExpiresAt)
			require.Equal(t, time.Minute, mr.TTL(rec))
		})
	}
}

func TestHealthOrphanCrossBatchClear(t *testing.T) {
	ctx := t.Context()
	mr, c := newHealthTestRedis(t)
	h, now := newFixedClockHealth(t, c, "reader")
	cold, _ := newFixedClockHealth(t, c, "cold")
	const n = 513
	p := c.Pipeline()
	p.Set(ctx, healthGenKey, n, 0)
	keys := make([]string, n)
	for i := range n {
		field := healthKeyFor(7, strconv.Itoa(i), 1).String()
		keys[i] = healthRecordPrefix + field
		p.HSet(ctx, keys[i], "state", "OPEN", "gen", i+1, "rev", 1, "ttl", 3600000, "until", now.Add(time.Hour).UnixMilli())
		p.PExpire(ctx, keys[i], time.Hour)
		p.ZAdd(ctx, healthActiveZSet, redis.Z{Member: field, Score: float64(i + 1)})
	}
	_, err := p.Exec(ctx)
	require.NoError(t, err)
	require.NoError(t, h.Sync(ctx))
	require.Len(t, h.View(), n)
	require.NoError(t, c.Del(ctx, healthActiveZSet).Err())
	// Only the middle batch can see the marker. Its evidence covers all three.
	batches, calls := 0, 0
	c.AddHook(healthRedisHook(func(next redis.ProcessHook) redis.ProcessHook {
		return func(ctx context.Context, cmd redis.Cmder) error {
			calls++
			err := next(ctx, cmd)
			if err == nil && cmd.Name() == "eval" && cmd.Args()[1] == healthBatchLua {
				batches++
				switch batches {
				case 1:
					n, err := cold.ClearAccount(ctx, 7)
					require.NoError(t, err)
					require.Zero(t, n)
				case 2:
					mr.FastForward(31 * time.Second)
				}
			}
			return err
		}
	}))
	require.NoError(t, h.Sync(ctx))
	require.Equal(t, 3, batches)
	require.Equal(t, 15, calls, "eight normal calls, one clear and six bounded cleanups")
	require.Empty(t, h.View())
	require.EqualValues(t, n, h.view.Load().gen)
	require.EqualValues(t, n+1, h.view.Load().high)
	remaining, err := c.Exists(ctx, keys...).Result()
	require.NoError(t, err)
	require.Zero(t, remaining)
	gen, err := h.ExtendCooldown(ctx, healthKeyFor(7, "0", 1), StateOPEN, now.Add(2*time.Hour))
	require.NoError(t, err)
	require.Zero(t, gen)
}

func TestHealthOrphanCatchupClear(t *testing.T) {
	for _, proof := range []string{"clear", "equal on catch-up", "equal before catch-up"} {
		t.Run(proof, func(t *testing.T) {
			ctx := t.Context()
			mr, c := newHealthTestRedis(t)
			h, _ := newFixedClockHealth(t, c, "reader")
			w, _ := newFixedClockHealth(t, c, "writer")
			older, newer := healthKeyFor(7, "early", 1), healthKeyFor(7, "late", 1)
			_, err := h.Throttle(ctx, older, StateOPEN, time.Hour)
			require.NoError(t, err)
			gen, err := w.Throttle(ctx, newer, StateRetryAfter, time.Hour)
			require.NoError(t, err)
			require.NoError(t, c.Del(ctx, healthActiveZSet).Err())
			epoch, winner := w.view.Load().epoch, w.View()[newer]
			putEqual := func() {
				marker := epoch.runID + ":" + epoch.token + ":" + strconv.FormatInt(gen, 10)
				require.NoError(t, c.Set(ctx, healthTombstonePrefix+"account:7", marker, 30*time.Second).Err())
			}
			late := winner
			if proof == "equal before catch-up" {
				// The initially isolated equal row sees the marker; its older sibling won't.
				putEqual()
				late, h = h.View()[older], w
			}
			var before *healthView
			var records string
			h.syncHook = func(stage string) {
				if stage != "beforePublish" {
					return
				}
				switch proof {
				case "clear":
					cold, _ := newFixedClockHealth(t, c, "cold")
					n, err := cold.ClearAccount(ctx, 7)
					require.NoError(t, err)
					require.Zero(t, n)
				case "equal on catch-up":
					putEqual()
				case "equal before catch-up":
					mr.FastForward(31 * time.Second)
				}
				require.NoError(t, h.publishReceipt(ctx, healthStamp{epoch, late.Generation}, healthFact{entry: late}, nil))
				require.Len(t, h.View(), 2)
				before, records = h.view.Load(), mr.Dump()
			}
			err = h.Sync(ctx)
			require.NotNil(t, before)
			if proof != "clear" {
				require.Error(t, err)
				require.Same(t, before, h.view.Load())
				require.Equal(t, winner, h.View()[newer])
				require.Equal(t, records, mr.Dump())
				return
			}
			require.NoError(t, err)
			require.Empty(t, h.View())
			remaining, err := c.Exists(ctx, healthRecordPrefix+older.String(), healthRecordPrefix+newer.String()).Result()
			require.NoError(t, err)
			require.Zero(t, remaining)
			require.Equal(t, gen, h.view.Load().gen)
			require.Equal(t, gen+1, h.view.Load().high)
		})
	}
}

func TestHealthOrphanCleanupRechecks(t *testing.T) {
	for _, change := range []string{"rewrite", "reindex", "state", "gen", "rev", "ttl", "until", "epoch", "run", "rollback", "malformed", "unrelated"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			mr, c := newHealthTestRedis(t)
			h, _ := newFixedClockHealth(t, c, "reader")
			cold, _ := newFixedClockHealth(t, c, "cold")
			key := healthKeyFor(7, "q", 1)
			rec := healthRecordPrefix + key.String()
			_, err := h.Throttle(ctx, key, StateOPEN, time.Hour)
			require.NoError(t, err)
			require.NoError(t, c.Del(ctx, healthActiveZSet).Err())
			cleared, err := cold.ClearAccount(ctx, 7)
			require.NoError(t, err)
			require.Zero(t, cleared)
			before := h.view.Load()
			if change == "malformed" {
				require.NoError(t, c.HSet(ctx, rec, "ttl", "01").Err())
			}
			h.syncHook = func(stage string) {
				if stage != "beforePublish" {
					return
				}
				switch change {
				case "rewrite":
					_, err := cold.Throttle(ctx, key, StateRetryAfter, time.Minute)
					require.NoError(t, err)
				case "unrelated":
					_, err := cold.Throttle(ctx, healthKeyFor(77, "q", 1), StateOPEN, time.Hour)
					require.NoError(t, err)
				case "reindex":
					require.NoError(t, c.ZAdd(ctx, healthActiveZSet, redis.Z{Member: key.String(), Score: 1}).Err())
				case "epoch":
					require.NoError(t, c.Set(ctx, healthEpochKey, "other", 0).Err())
				case "run":
					h.runIDHook = func(context.Context) (string, error) { return "other", nil }
				case "rollback":
					require.NoError(t, c.Set(ctx, healthGenKey, "1", 0).Err())
				default:
					values := map[string]string{"state": "RETRY_AFTER", "gen": "2", "rev": "2", "ttl": "60000", "until": "1"}
					require.NoError(t, c.HSet(ctx, rec, change, values[change]).Err())
				}
			}
			err = h.Sync(ctx)
			if change == "unrelated" {
				require.NoError(t, err)
				require.Empty(t, h.View())
				require.False(t, mr.Exists(rec))
				return
			}
			require.Error(t, err)
			require.Same(t, before, h.view.Load())
			require.True(t, mr.Exists(rec))
			if change == "rewrite" {
				h.syncHook = nil
				require.NoError(t, h.Sync(ctx))
				require.Equal(t, StateRetryAfter, h.View()[key].State)
				require.Equal(t, time.Minute, mr.TTL(rec))
			}
		})
	}
}

func TestHealthBatchSkipsUnroutableMembers(t *testing.T) {
	ctx := t.Context()
	mr, c := newHealthTestRedis(t)
	h, now := newFixedClockHealth(t, c, "local")
	peer, _ := newFixedClockHealth(t, c, "peer")
	key := healthKeyFor(7, "q", 1)
	_, err := peer.Throttle(ctx, key, StateRetryAfter, time.Minute)
	require.NoError(t, err)
	invalid := []string{"7:q:1", "7:q:*:1", "7:q::1", "07:q:fp-test:1", "8::fp:1", "8:q:fp:1:extra", "junk"}
	for _, field := range invalid {
		require.NoError(t, c.ZAdd(ctx, healthActiveZSet, redis.Z{Member: field}).Err())
		require.NoError(t, c.HSet(ctx, healthTombstoneHash, field, "invalid").Err())
	}
	// Neither a valid-looking decision for all identities nor unrelated wrong types may be read.
	require.NoError(t, c.HSet(ctx, healthRecordPrefix+"7:q:*:1", "state", "OPEN", "ttl", 60000,
		"until", now.Add(time.Minute).UnixMilli(), "rev", 1, "gen", 1).Err())
	require.NoError(t, c.Set(ctx, healthRecordPrefix+"junk", "wrong type", 0).Err())
	require.NoError(t, c.HSet(ctx, healthTombstonePrefix+"8::fp:1", "wrong", "type").Err())
	before := mr.Dump()
	require.NoError(t, h.Sync(ctx))
	require.Equal(t, peer.View(), h.View())
	require.Equal(t, StateRetryAfter, h.EffectiveState(7, "q", testIdentity, 1))
	require.Equal(t, StateReady, h.EffectiveState(7, "q", "other", 1))
	require.Nil(t, h.view.Load().shards[8], "no facts or fences for invalid members")
	require.Equal(t, before, mr.Dump(), "unsupported members are not cleanup candidates")

	mr.FastForward(time.Minute)
	require.NoError(t, h.Sync(ctx))
	require.Empty(t, h.View())
	require.ElementsMatch(t, invalid, c.ZRange(ctx, healthActiveZSet, 0, -1).Val())
	require.ElementsMatch(t, invalid, c.HKeys(ctx, healthTombstoneHash).Val())
	require.NoError(t, h.Sync(ctx), "neither index has any usable members")
	require.Empty(t, h.View())
}

func TestHealthBatchStrict(t *testing.T) {
	ctx := t.Context()
	_, c := newHealthTestRedis(t)
	h, _ := newFixedClockHealth(t, c, "local")
	key := healthKeyFor(1, "q", 1)
	_, err := h.Throttle(ctx, key, StateOPEN, time.Minute)
	require.NoError(t, err)
	require.NoError(t, h.Sync(ctx))
	before := h.view.Load()
	rec := healthRecordPrefix + key.String()
	for _, field := range []string{"state", "gen", "rev", "ttl", "until"} {
		orig := c.HGet(ctx, rec, field).Val()
		for _, bad := range []string{"eight", "", " 1", "+1", "01", "0", "1.5", "9223372036854775808"} {
			require.NoError(t, c.HSet(ctx, rec, field, bad).Err())
			require.Error(t, h.Sync(ctx), "%s=%q must freeze", field, bad)
			require.Same(t, before, h.view.Load())
		}
		require.NoError(t, c.HDel(ctx, rec, field).Err())
		require.Error(t, h.Sync(ctx), "missing %s", field)
		require.Same(t, before, h.view.Load())
		require.NoError(t, c.HSet(ctx, rec, field, orig).Err())
	}
	require.NoError(t, c.Del(ctx, rec).Err())
	require.NoError(t, c.HSet(ctx, rec, "other", "partial").Err())
	require.Error(t, h.Sync(ctx), "partial hash is not absence")
	require.Same(t, before, h.view.Load())
}

func TestHealthBatchOpaqueFieldMarker(t *testing.T) {
	for _, opaque := range []string{"6", "opaque", ""} {
		t.Run(opaque, func(t *testing.T) {
			ctx := t.Context()
			mr, c := newHealthTestRedis(t)
			h, _ := newFixedClockHealth(t, c, "local")
			retained, _ := newFixedClockHealth(t, c, "retained")
			peer, _ := newFixedClockHealth(t, c, "peer")
			key, other := healthKeyFor(7, "q", 1), healthKeyFor(8, "q", 1)
			require.NoError(t, c.Set(ctx, healthGenKey, 4, 0).Err())
			gen, err := h.Throttle(ctx, key, StateProbing, time.Hour)
			require.NoError(t, err)
			require.NoError(t, retained.Sync(ctx))
			retained.runIDHook = func(context.Context) (string, error) { return "new", nil }
			_, err = peer.MarkReady(ctx, key, gen, time.Minute)
			require.NoError(t, err)
			_, err = peer.Throttle(ctx, other, StateRetryAfter, time.Hour)
			require.NoError(t, err)
			field := key.String()
			require.NoError(t, c.Set(ctx, healthTombstonePrefix+field, opaque, time.Minute).Err())
			require.NoError(t, retained.Sync(ctx))
			require.Contains(t, retained.View(), key, "no cross-epoch evidence")
			require.Equal(t, StateRetryAfter, retained.EffectiveState(8, "q", testIdentity, 1))
			require.Equal(t, "6", c.HGet(ctx, healthTombstoneHash, field).Val())

			// A marker alone cannot supply a generation, even for a local row.
			require.NoError(t, c.HDel(ctx, healthTombstoneHash, field).Err())
			require.NoError(t, h.Sync(ctx))
			require.Contains(t, h.View(), key)
			require.Equal(t, StateRetryAfter, h.EffectiveState(8, "q", testIdentity, 1))
			require.NoError(t, c.HSet(ctx, healthTombstoneHash, field, "6").Err())
			require.NoError(t, h.Sync(ctx))
			require.NotContains(t, h.View(), key, "the HASH resolves a same-epoch row")
			require.Equal(t, "6", c.HGet(ctx, healthTombstoneHash, field).Val())

			mr.FastForward(time.Minute)
			require.NoError(t, retained.Sync(ctx))
			require.Contains(t, retained.View(), key)
			require.ErrorIs(t, c.HGet(ctx, healthTombstoneHash, field).Err(), redis.Nil)
		})
	}
}

func TestHealthBatchTombstoneFormats(t *testing.T) {
	ctx := t.Context()
	mr, c := newHealthTestRedis(t)
	h, _ := newFixedClockHealth(t, c, "local")
	peer, _ := newFixedClockHealth(t, c, "peer")
	key := healthKeyFor(7, "q", 1)
	gen, err := h.Throttle(ctx, key, StateProbing, time.Minute)
	require.NoError(t, err)
	_, err = peer.MarkReady(ctx, key, gen, time.Minute)
	require.NoError(t, err)
	field := key.String()
	marker := healthTombstonePrefix + field
	qualified, err := c.Get(ctx, marker).Result()
	require.NoError(t, err)
	before := h.view.Load()
	for _, bad := range []string{"run:token", "run::2", "run:token:02", qualified + ":extra"} {
		require.NoError(t, c.Set(ctx, marker, bad, time.Minute).Err())
		require.Error(t, h.Sync(ctx), "malformed namespaced marker %q", bad)
		require.Same(t, before, h.view.Load())
	}
	require.NoError(t, c.Set(ctx, marker, qualified, time.Minute).Err())
	account := healthTombstonePrefix + "account:7"
	require.NoError(t, c.Set(ctx, account, "2", time.Minute).Err())
	require.Error(t, h.Sync(ctx), "an account marker must identify its epoch")
	require.Same(t, before, h.view.Load())
	require.NoError(t, c.Del(ctx, account).Err())
	require.NoError(t, c.HSet(ctx, healthTombstoneHash, field, qualified).Err())
	require.Error(t, h.Sync(ctx), "the HASH stores only a decimal generation")
	require.Same(t, before, h.view.Load())
	require.NoError(t, c.HSet(ctx, healthTombstoneHash, field, "2").Err())
	mr.FastForward(time.Minute)
	require.NoError(t, h.Sync(ctx))
	require.Empty(t, h.View(), "a bare HASH still resolves a same-epoch PROBING record")
}

func TestHealthEpochRestartKeepsFreshClear(t *testing.T) {
	for _, first := range []string{"sync", "write"} {
		t.Run(first, func(t *testing.T) {
			ctx := t.Context()
			_, c := newHealthTestRedis(t)
			h, _ := newFixedClockHealth(t, c, "local")
			peer, _ := newFixedClockHealth(t, c, "cold")
			run := "A"
			h.runIDHook = func(context.Context) (string, error) { return run, nil }
			peer.runIDHook = h.runIDHook
			key := healthKeyFor(7, "q", 1)
			require.NoError(t, c.Set(ctx, healthGenKey, 9, 0).Err())
			gen, err := h.Throttle(ctx, key, StateOPEN, time.Hour)
			require.NoError(t, err)
			require.EqualValues(t, 10, gen)
			token := c.Get(ctx, healthEpochKey).Val()

			// The restart restored the scalar but not the record or counter.
			run = "B"
			require.NoError(t, c.Del(ctx, healthRecordPrefix+key.String(), healthActiveZSet, healthGenKey).Err())
			n, err := peer.ClearAccount(ctx, key.AccountID)
			require.NoError(t, err)
			require.Zero(t, n)
			require.Equal(t, "B:"+token+":1", c.Get(ctx, healthTombstonePrefix+"account:7").Val())
			if first == "write" {
				_, err = h.Throttle(ctx, healthKeyFor(8, "q", 1), StateOPEN, time.Minute)
				require.NoError(t, err)
			}
			require.NoError(t, h.Sync(ctx))
			require.NotContains(t, h.View(), key, "the new run's observed clear resolves the old row")
			require.Equal(t, token, c.Get(ctx, healthEpochKey).Val())
		})
	}
}

func TestHealthEpochRestoredDeletion(t *testing.T) {
	for _, action := range []string{"field", "account"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			_, c := newHealthTestRedis(t)
			h, _ := newFixedClockHealth(t, c, "local")
			peer, _ := newFixedClockHealth(t, c, "peer")
			run := "A"
			h.runIDHook = func(context.Context) (string, error) { return run, nil }
			peer.runIDHook = h.runIDHook
			key := healthKeyFor(7, "q", 1)
			gen, err := h.Throttle(ctx, key, StateOPEN, time.Hour)
			require.NoError(t, err)
			if action == "field" {
				_, err = peer.MarkReady(ctx, key, gen, time.Minute)
				require.NoError(t, err)
			} else {
				_, err = peer.ClearAccount(ctx, key.AccountID)
				require.NoError(t, err)
				// Only the account-wide marker survives in the snapshot.
				require.NoError(t, c.Del(ctx, healthTombstoneHash, healthTombstonePrefix+key.String()).Err())
			}
			require.Equal(t, "2", c.Get(ctx, healthGenKey).Val())
			require.EqualValues(t, 1, h.View()[key].Generation)
			run = "B" // restart restores deletion 2 in the retained row's original epoch
			require.NoError(t, h.Sync(ctx))
			require.NotContains(t, h.View(), key, "qualified deletion from the original epoch is conclusive")
		})
	}
}

func TestHealthEpochFieldTombProvenance(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		flush, expire bool
	}{
		{"active marker", false, false},
		{"hash only", false, true},
		{"foreign marker", true, false},
		{"foreign hash only", true, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			mr, c := newHealthTestRedis(t)
			h, _ := newFixedClockHealth(t, c, "local")
			run := "old"
			h.runIDHook = func(context.Context) (string, error) { return run, nil }
			key := healthKeyFor(7, "route", 1)
			field := key.String()
			_, err := h.Throttle(ctx, key, StateOPEN, time.Minute)
			require.NoError(t, err)
			_, err = h.ClearAccount(ctx, 7)
			require.NoError(t, err)
			tomb := c.HGet(ctx, healthTombstoneHash, field).Val()
			marker := c.Get(ctx, healthTombstonePrefix+field).Val()
			token := c.Get(ctx, healthEpochKey).Val()
			account := c.Get(ctx, healthTombstonePrefix+"account:7").Val()
			require.NotEmpty(t, tomb)
			require.NotEmpty(t, marker)
			if scenario.flush {
				require.NoError(t, c.FlushAll(ctx).Err())
			}
			gen, err := h.Throttle(ctx, key, StateOPEN, time.Hour)
			require.NoError(t, err)
			if scenario.flush {
				require.EqualValues(t, 1, gen)
				require.NotEqual(t, token, c.Get(ctx, healthEpochKey).Val())
			} else {
				require.EqualValues(t, 3, gen)
			}

			// Simulate a restart restoring the earlier clear at generation 2,
			// including its field tomb, account marker and original scalar.
			run = "new"
			require.NoError(t, c.Del(ctx, healthRecordPrefix+field, healthActiveZSet).Err())
			require.NoError(t, c.Set(ctx, healthGenKey, 2, 0).Err())
			require.NoError(t, c.Set(ctx, healthEpochKey, token, 0).Err())
			require.NoError(t, c.Set(ctx, healthTombstonePrefix+"account:7", account, 30*time.Second).Err())
			require.NoError(t, c.HSet(ctx, healthTombstoneHash, field, tomb).Err())
			require.NoError(t, c.Set(ctx, healthTombstonePrefix+field, marker, 30*time.Second).Err())
			if scenario.expire {
				mr.FastForward(time.Minute)
			}
			require.NoError(t, h.Sync(ctx))
			require.Equal(t, gen, h.View()[key].Generation, "an old field tomb cannot release a newer OPEN")
			require.NoError(t, h.Sync(ctx))
			require.Contains(t, h.View(), key)

			// Same numerical tomb generation, but a confirmed current-run
			// field deletion. MarkReady emits no account-wide marker.
			require.NoError(t, c.FlushAll(ctx).Err())
			peer, _ := newFixedClockHealth(t, c, "peer")
			peer.runIDHook = h.runIDHook
			gen, err = peer.Throttle(ctx, key, StateOPEN, time.Minute)
			require.NoError(t, err)
			ready, err := peer.MarkReady(ctx, key, gen, time.Minute)
			require.NoError(t, err)
			require.EqualValues(t, 2, ready)
			require.NoError(t, h.Sync(ctx))
			require.NotContains(t, h.View(), key, "a lower current-epoch tomb is authoritative")
		})
	}
}

func TestHealthEpochReconciliation(t *testing.T) {
	ctx := t.Context()
	key := healthKeyFor(4, "q", 1)
	other := healthKeyFor(5, "q", 1)
	const scalar = "c3api:health:epoch"
	t.Run("partial restart and zero-count clear", func(t *testing.T) {
		mr, c := newHealthTestRedis(t)
		run := "old"
		hook := func(context.Context) (string, error) { return run, nil }
		h, now := newFixedClockHealth(t, c, "local")
		peer, _ := newFixedClockHealth(t, c, "peer")
		late, _ := newFixedClockHealth(t, c, "late")
		for _, replica := range []*RuntimeHealth{h, peer, late} {
			replica.runIDHook = hook
		}
		_, err := h.Throttle(ctx, other, StateOPEN, time.Minute)
		require.NoError(t, err)
		_, err = h.Throttle(ctx, key, StateRetryAfter, time.Minute)
		require.NoError(t, err)
		for _, replica := range []*RuntimeHealth{h, peer, late} {
			require.NoError(t, replica.Sync(ctx))
		}
		until := now.Add(time.Minute).UnixMilli()
		run = "new"
		require.NoError(t, c.FlushAll(ctx).Err())
		gen, err := h.Throttle(ctx, other, StateRetryAfter, time.Hour)
		require.NoError(t, err)
		require.EqualValues(t, 1, gen)
		require.Equal(t, StateRetryAfter, h.View()[other].State)
		require.Equal(t, StateRetryAfter, h.View()[key].State)
		for _, replica := range []*RuntimeHealth{h, peer, late} {
			require.NoError(t, replica.Sync(ctx))
			require.Equal(t, until, replica.View()[key].ExpiresAt)
			require.Equal(t, StateRetryAfter, replica.View()[other].State)
		}
		*now = now.Add(time.Minute)
		require.NoError(t, h.Sync(ctx))
		require.Equal(t, StateProbing, h.View()[key].State)
		n, err := peer.ClearAccount(ctx, key.AccountID)
		require.NoError(t, err)
		require.Zero(t, n)
		require.NotContains(t, peer.View(), key)
		require.NoError(t, h.Sync(ctx))
		require.NotContains(t, h.View(), key, "active account tomb releases retained key")
		mr.FastForward(31 * time.Second)
		require.NoError(t, late.Sync(ctx))
		require.Contains(t, late.View(), key, "missed marker fails closed")
		n, err = peer.ClearAccount(ctx, key.AccountID)
		require.NoError(t, err)
		require.Zero(t, n)
		require.NoError(t, late.Sync(ctx))
		require.NotContains(t, late.View(), key)
		require.Contains(t, late.View(), other)
	})
	t.Run("late local zero-count clear below coverage", func(t *testing.T) {
		mr, c := newHealthTestRedis(t)
		h, _ := newFixedClockHealth(t, c, "local")
		run := "old"
		h.runIDHook = func(context.Context) (string, error) { return run, nil }
		_, err := h.Throttle(ctx, key, StateOPEN, time.Hour)
		require.NoError(t, err)
		run = "new"
		require.NoError(t, c.FlushAll(ctx).Err())
		require.NoError(t, h.Sync(ctx))
		afterHealthEval(c, func(*redis.Cmd) {
			mr.FastForward(time.Minute)
			_, err := h.Throttle(ctx, other, StateOPEN, time.Minute)
			require.NoError(t, err)
			require.NoError(t, h.Sync(ctx))
			require.EqualValues(t, 2, h.Stats().(RuntimeHealthStats).Generation)
			require.Contains(t, h.View(), key)
		})
		n, err := h.ClearAccount(ctx, 4)
		require.NoError(t, err)
		require.Zero(t, n)
		require.NotContains(t, h.View(), key)
		require.Contains(t, h.View(), other)
	})
	t.Run("restored old marker predates retained value", func(t *testing.T) {
		_, c := newHealthTestRedis(t)
		h, _ := newFixedClockHealth(t, c, "local")
		run := "old"
		h.runIDHook = func(context.Context) (string, error) { return run, nil }
		_, err := h.ClearAccount(ctx, 4)
		require.NoError(t, err)
		_, err = h.Throttle(ctx, key, StateOPEN, time.Minute)
		require.NoError(t, err)
		require.NoError(t, c.Del(ctx, healthRecordPrefix+key.String(), healthActiveZSet).Err())
		run = "new"
		require.NoError(t, h.Sync(ctx))
		require.Contains(t, h.View(), key)
	})
	for _, reset := range []string{"same run flush", "restart", "rewind"} {
		t.Run(reset, func(t *testing.T) {
			_, c := newHealthTestRedis(t)
			h, _ := newFixedClockHealth(t, c, "local")
			run := "old"
			h.runIDHook = func(context.Context) (string, error) { return run, nil }
			require.NoError(t, c.Set(ctx, healthGenKey, "90", 0).Err())
			_, err := h.Throttle(ctx, key, StateOPEN, time.Hour)
			require.NoError(t, err)
			require.NoError(t, h.Sync(ctx))
			token := c.Get(ctx, scalar).Val()
			afterHealthEval(c, func(*redis.Cmd) {
				if reset == "rewind" {
					require.NoError(t, c.Del(ctx, healthRecordPrefix+key.String(), healthActiveZSet, healthGenKey).Err())
				} else {
					require.NoError(t, c.FlushAll(ctx).Err())
				}
				if reset == "restart" {
					run = "new"
				}
				gen, err := h.Throttle(ctx, key, StateRetryAfter, time.Minute)
				require.NoError(t, err)
				require.EqualValues(t, 1, gen)
				require.Equal(t, StateRetryAfter, h.View()[key].State)
				require.NotEqual(t, token, c.Get(ctx, scalar).Val(), "reset must invalidate old probe tokens")
				require.NoError(t, h.Sync(ctx))
			})
			_, err = h.Throttle(ctx, key, StateOPEN, time.Hour)
			require.NoError(t, err)
			require.Equal(t, StateRetryAfter, h.View()[key].State, "old high receipt cannot rebase")
			require.EqualValues(t, 1, h.View()[key].Generation)
			require.EqualValues(t, 1, h.Stats().(RuntimeHealthStats).Generation)
		})
	}
	t.Run("observed rewind between passes", func(t *testing.T) {
		_, c := newHealthTestRedis(t)
		h, _ := newFixedClockHealth(t, c, "local")
		_, err := h.Throttle(ctx, key, StateOPEN, time.Minute)
		require.NoError(t, err)
		require.NoError(t, h.Sync(ctx))
		token := c.Get(ctx, scalar).Val()
		require.NoError(t, c.Del(ctx, healthRecordPrefix+key.String(), healthActiveZSet, healthGenKey).Err())
		require.NoError(t, h.Sync(ctx))
		require.Empty(t, h.View())
		require.NotEqual(t, token, c.Get(ctx, scalar).Val())
		require.Zero(t, h.Stats().(RuntimeHealthStats).Generation)
	})
	for _, change := range []string{"run", "flush", "rewind", "run error"} {
		t.Run("during pass "+change, func(t *testing.T) {
			_, c := newHealthTestRedis(t)
			h, _ := newFixedClockHealth(t, c, "local")
			run := "old"
			var errRun error
			h.runIDHook = func(context.Context) (string, error) { return run, errRun }
			_, err := h.Throttle(ctx, key, StateOPEN, time.Minute)
			require.NoError(t, err)
			require.NoError(t, h.Sync(ctx))
			before := h.view.Load()
			h.syncHook = func(stage string) {
				if stage != "beforePublish" {
					return
				}
				switch change {
				case "run":
					run = "new"
				case "run error":
					errRun = errors.New("run unavailable")
				case "flush":
					require.NoError(t, c.FlushAll(ctx).Err())
					require.NoError(t, c.Set(ctx, healthGenKey, 1, 0).Err())
				case "rewind":
					require.NoError(t, c.Set(ctx, healthGenKey, 0, 0).Err())
				}
			}
			require.Error(t, h.Sync(ctx))
			require.Same(t, before, h.view.Load())
		})
	}
}
