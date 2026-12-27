// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func fixtureHealthView(gen int64, entries map[HealthKey]healthEntry) *healthView {
	e := &healthEdit{}
	e.gen = gen
	for k, entry := range entries {
		s := e.touch(uint8(k.AccountID))
		if s.entries == nil {
			s.entries = make(map[HealthKey]healthRow)
		}
		s.entries[k] = ordinaryRow(entry, healthEpoch{})
	}
	return &e.healthView
}

func TestHealthWriteThrough(t *testing.T) {
	ctx := t.Context()
	mr, c := newHealthTestRedis(t)
	h, now := newFixedClockHealth(t, c, "local")
	key := healthKeyFor(7, "q", 3)
	rec := healthRecordPrefix + key.String()
	check := func(gen int64, state HealthState, until time.Time) {
		t.Helper()
		entry := h.View()[key]
		require.Equal(t, gen, entry.Generation)
		require.Equal(t, state, entry.State)
		require.Equal(t, key.IdentityRevision, entry.Revision)
		require.Equal(t, until.UnixMilli(), entry.ExpiresAt)
		require.Equal(t, until.Sub(*now).Milliseconds(), entry.TTLms)
		require.Equal(t, strconv.FormatInt(entry.ExpiresAt, 10), c.HGet(ctx, rec, "until").Val())
		require.Equal(t, entry.TTLms, c.PTTL(ctx, rec).Val().Milliseconds())
		require.Equal(t, state, h.EffectiveState(7, "q", testIdentity, 3))
		account, ok := h.AccountHealth(7)
		require.True(t, ok)
		require.Equal(t, AccountHealth{State: accountHealthState(state), Until: until, Routes: 1}, account)
		stats := h.Stats().(RuntimeHealthStats)
		require.Zero(t, stats.Generation)
		require.Zero(t, stats.LastSyncOKUnixMs)
		require.Equal(t, 1, stats.Records)
		if state == StateOPEN {
			require.Equal(t, 1, stats.Open)
		} else {
			require.Equal(t, 1, stats.RetryAfter)
		}
	}
	gen, err := h.Throttle(ctx, key, StateOPEN, time.Minute)
	require.NoError(t, err)
	check(gen, StateOPEN, now.Add(time.Minute))
	old := h.view.Load()
	delete(h.View(), key)
	require.Contains(t, h.View(), key)
	lookup := func() { h.EffectiveState(7, "q", testIdentity, 3) }
	require.Zero(t, testing.AllocsPerRun(1000, lookup))

	gen, err = h.ThrottleUntil(ctx, key, StateRetryAfter, now.Add(time.Second))
	require.NoError(t, err)
	check(gen, StateRetryAfter, now.Add(time.Minute))
	require.NotSame(t, old, h.view.Load())
	original, ok := old.lookup(key)
	require.True(t, ok)
	require.Equal(t, StateOPEN, original.State)
	gen, err = h.ExtendCooldown(ctx, key, StateRetryAfter, now.Add(2*time.Minute))
	require.NoError(t, err)
	check(gen, StateRetryAfter, now.Add(2*time.Minute))
	rejected, err := h.ExtendCooldown(ctx, key, StateOPEN, now.Add(time.Hour))
	require.NoError(t, err)
	require.Zero(t, rejected)
	check(gen, StateRetryAfter, now.Add(2*time.Minute))

	other := healthKeyFor(8, "q", 1)
	_, err = h.Throttle(ctx, other, StateOPEN, time.Hour)
	require.NoError(t, err)
	_, err = h.MarkReady(ctx, key, gen, time.Minute)
	require.NoError(t, err, "unrelated generation must not prevent READY")
	require.Zero(t, c.Exists(ctx, rec).Val())
	require.NotContains(t, h.View(), key)
	require.Equal(t, StateReady, h.EffectiveState(7, "q", testIdentity, 3))
	_, ok = h.AccountHealth(7)
	require.False(t, ok)
	for _, k := range []HealthKey{key, healthKeyFor(7, "*", 1)} {
		_, err = h.Throttle(ctx, k, StateOPEN, time.Minute)
		require.NoError(t, err)
	}
	n, err := h.ClearAccount(ctx, 7)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	require.Len(t, h.View(), 1)
	require.Contains(t, h.View(), other)
	mr.FastForward(time.Hour)
	require.NoError(t, c.ZRem(ctx, healthActiveZSet, other.String()).Err())
	n, err = h.ClearAccount(ctx, 8)
	require.NoError(t, err)
	require.Zero(t, n)
	require.Empty(t, h.View(), "zero-count clear still clears local records")
	require.Zero(t, h.Stats().(RuntimeHealthStats).Generation)
}

type healthRedisHook func(redis.ProcessHook) redis.ProcessHook

func (f healthRedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return f(next) }
func (healthRedisHook) DialHook(next redis.DialHook) redis.DialHook            { return next }
func (healthRedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// Hold the first successful Eval between Redis commit and the caller's receipt.
func afterHealthEval(c *redis.Client, hold func(*redis.Cmd)) {
	var fired atomic.Bool
	c.AddHook(healthRedisHook(func(next redis.ProcessHook) redis.ProcessHook {
		return func(ctx context.Context, cmd redis.Cmder) error {
			err := next(ctx, cmd)
			if err == nil && cmd.Name() == "eval" && fired.CompareAndSwap(false, true) {
				hold(cmd.(*redis.Cmd))
			}
			return err
		}
	}))
}

func TestHealthReceiptOrder(t *testing.T) {
	ctx := t.Context()
	key := healthKeyFor(4, "q", 1)
	other := healthKeyFor(5, "q", 1)
	for _, action := range []string{"overwrite", "ready", "clear", "late clear", "peer clear", "peer cleanup", "unrelated"} {
		t.Run(action, func(t *testing.T) {
			mr, c := newHealthTestRedis(t)
			h, _ := newFixedClockHealth(t, c, "self")
			peer, _ := newFixedClockHealth(t, c, "peer")
			if action == "late clear" {
				_, err := h.Throttle(ctx, key, StateOPEN, time.Minute)
				require.NoError(t, err)
			}
			afterHealthEval(c, func(*redis.Cmd) {
				var err error
				switch action {
				case "overwrite", "late clear":
					_, err = h.Throttle(ctx, key, StateRetryAfter, time.Minute)
				case "ready":
					_, err = h.MarkReady(ctx, key, 1, time.Minute)
				case "clear":
					_, err = h.ClearAccount(ctx, 4)
				case "peer clear", "peer cleanup":
					_, err = peer.ClearAccount(ctx, 4)
					require.NoError(t, err)
					if action == "peer cleanup" {
						mr.FastForward(time.Minute)
						require.NoError(t, peer.Sync(ctx))
						require.Zero(t, c.HLen(ctx, healthTombstoneHash).Val())
					}
					err = h.Sync(ctx)
				case "unrelated":
					_, err = h.Throttle(ctx, other, StateRetryAfter, time.Minute)
				}
				require.NoError(t, err)
			})
			var err error
			if action == "late clear" {
				_, err = h.ClearAccount(ctx, 4)
			} else {
				_, err = h.Throttle(ctx, key, StateOPEN, time.Minute)
			}
			require.NoError(t, err)
			rec := c.HGetAll(ctx, healthRecordPrefix+key.String()).Val()
			switch action {
			case "overwrite", "late clear":
				require.Equal(t, "RETRY_AFTER", rec["state"])
				require.Equal(t, StateRetryAfter, h.View()[key].State)
				require.Equal(t, rec["gen"], strconv.FormatInt(h.View()[key].Generation, 10))
			case "unrelated":
				require.Equal(t, "1", rec["gen"])
				require.EqualValues(t, 1, h.View()[key].Generation)
				require.EqualValues(t, 2, h.View()[other].Generation)
			default:
				require.Empty(t, rec)
				require.NotContains(t, h.View(), key)
			}
		})
	}
}

func TestHealthReceiptReadyBelowCoverage(t *testing.T) {
	for _, action := range []string{"retained", "newer"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			mr, c := newHealthTestRedis(t)
			h, _ := newFixedClockHealth(t, c, "local")
			peer, _ := newFixedClockHealth(t, c, "peer")
			key := healthKeyFor(4, "q", 1)
			gen, err := h.Throttle(ctx, key, StateProbing, time.Minute)
			require.NoError(t, err)
			afterHealthEval(c, func(*redis.Cmd) {
				mr.FastForward(time.Minute)
				require.NoError(t, peer.Sync(ctx))
				require.Zero(t, c.HLen(ctx, healthTombstoneHash).Val())
				require.NoError(t, h.Sync(ctx))
				require.Equal(t, StateProbing, h.View()[key].State)
				require.EqualValues(t, 2, h.Stats().(RuntimeHealthStats).Generation)
				if action == "newer" {
					_, err := h.Throttle(ctx, key, StateOPEN, time.Minute)
					require.NoError(t, err)
				}
			})
			ready, err := h.MarkReady(ctx, key, gen, time.Second)
			require.NoError(t, err)
			require.EqualValues(t, 2, ready)
			if action == "newer" {
				require.EqualValues(t, 3, h.View()[key].Generation)
			} else {
				require.NotContains(t, h.View(), key, "the guarded local delete remains conclusive below coverage")
			}
		})
	}
}

func TestHealthReceiptDeleteAcrossRestart(t *testing.T) {
	for _, action := range []string{"ready", "clear"} {
		for _, row := range []string{"retained", "later", "other scalar", "recreated"} {
			t.Run(action+"/"+row, func(t *testing.T) {
				ctx := t.Context()
				_, c := newHealthTestRedis(t)
				h, _ := newFixedClockHealth(t, c, "local")
				run := "A"
				h.runIDHook = func(context.Context) (string, error) { return run, nil }
				key := healthKeyFor(4, "q", 1)
				gen, err := h.Throttle(ctx, key, StateOPEN, time.Hour)
				require.NoError(t, err)
				var before *healthView
				afterHealthEval(c, func(*redis.Cmd) {
					// The delete committed at A:2, but its receipt has not arrived.
					if row == "other scalar" {
						require.NoError(t, c.FlushAll(ctx).Err())
					}
					if row == "later" || row == "other scalar" {
						_, err := h.Throttle(ctx, key, StateRetryAfter, time.Minute)
						require.NoError(t, err)
					}
					run = "B"
					require.NoError(t, c.FlushAll(ctx).Err())
					require.NoError(t, h.Sync(ctx))
					require.Contains(t, h.View(), key)
					if row == "recreated" {
						_, err := h.Throttle(ctx, key, StateRetryAfter, time.Minute)
						require.NoError(t, err)
					}
					before = h.view.Load()
				})
				if action == "ready" {
					_, err = h.MarkReady(ctx, key, gen, time.Minute)
				} else {
					_, err = h.ClearAccount(ctx, key.AccountID)
				}
				require.NoError(t, err)
				require.Equal(t, before.epoch, h.view.Load().epoch)
				require.Equal(t, before.high, h.view.Load().high)
				if row == "retained" {
					require.NotContains(t, h.View(), key)
					_, err = h.Throttle(ctx, key, StateRetryAfter, time.Minute)
					require.NoError(t, err)
					require.EqualValues(t, 1, h.View()[key].Generation, "no stale fence in B")
				}
				require.Equal(t, StateRetryAfter, h.View()[key].State)
			})
		}
	}
}

func TestHealthReceiptZeroClearAcrossRestarts(t *testing.T) {
	for _, retained := range []HealthState{StateOPEN, StateProbing} {
		t.Run(retained.String(), func(t *testing.T) {
			ctx := t.Context()
			_, c := newHealthTestRedis(t)
			h, now := newFixedClockHealth(t, c, "local")
			run := "A"
			h.runIDHook = func(context.Context) (string, error) { return run, nil }
			key := healthKeyFor(4, "q", 1)
			other := healthKeyFor(260, "q", 1) // same shard
			laterB, laterC := healthKeyFor(4, "b", 1), healthKeyFor(4, "c", 1)
			for _, k := range []HealthKey{laterC, laterB, key, other} {
				_, err := h.Throttle(ctx, k, StateOPEN, time.Minute)
				require.NoError(t, err)
			}
			run = "B"
			require.NoError(t, c.FlushAll(ctx).Err())
			require.NoError(t, h.Sync(ctx))
			before := h.View()
			require.Len(t, before, 4)
			require.Equal(t, StateOPEN, before[key].State)
			var pending *healthView
			afterHealthEval(c, func(*redis.Cmd) {
				// B:1 cleared an empty index. Both replacements reuse A's generations.
				gen, err := h.Throttle(ctx, laterB, StateRetryAfter, time.Hour)
				require.NoError(t, err)
				require.Equal(t, before[laterB].Generation, gen)
				run = "C"
				require.NoError(t, c.FlushAll(ctx).Err())
				if retained == StateProbing {
					*now = now.Add(time.Minute)
				}
				require.NoError(t, h.Sync(ctx))
				gen, err = h.Throttle(ctx, laterC, StateRetryAfter, time.Hour)
				require.NoError(t, err)
				require.Equal(t, before[laterC].Generation, gen)
				pending = h.view.Load()
			})
			n, err := h.ClearAccount(ctx, key.AccountID)
			require.NoError(t, err)
			require.Zero(t, n)
			old, ok := pending.lookup(key)
			require.True(t, ok)
			require.Equal(t, retained, old.State)
			current := h.view.Load()
			require.Equal(t, pending.epoch, current.epoch)
			require.Equal(t, pending.high, current.high)
			require.Equal(t, pending.gen, current.gen)
			require.Empty(t, current.shards[uint8(key.AccountID)].cleared)
			after := h.View()
			require.Contains(t, after, other)
			require.Equal(t, retained, after[other].State)
			require.Equal(t, StateRetryAfter, after[laterB].State)
			require.Equal(t, StateRetryAfter, after[laterC].State)
			require.Equal(t, StateReady, h.EffectiveState(4, "q", testIdentity, 1))
			require.NoError(t, h.Sync(ctx))
			require.NotContains(t, h.View(), key)
		})
	}
}

func TestHealthReceiptOrderMidPass(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	mr, c := newHealthTestRedis(t)
	h, _ := newFixedClockHealth(t, c, "local")
	peer, _ := newFixedClockHealth(t, c, "peer")
	key := healthKeyFor(4, "q", 1)
	committed, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	afterHealthEval(c, func(*redis.Cmd) {
		close(committed)
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	go func() {
		_, err := h.Throttle(ctx, key, StateOPEN, time.Hour)
		done <- err
	}()
	select {
	case <-committed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, err := peer.ClearAccount(ctx, 4)
	require.NoError(t, err)
	mr.FastForward(time.Minute)
	require.NoError(t, peer.Sync(ctx))
	require.Zero(t, c.HLen(ctx, healthTombstoneHash).Val())
	require.Zero(t, c.ZCard(ctx, healthActiveZSet).Val())
	h.syncHook = func(stage string) {
		if stage != "beforePublish" {
			return
		}
		close(release)
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		require.Contains(t, h.View(), key, "the delayed receipt has published, not been silently skipped")
	}
	require.NoError(t, h.Sync(ctx))
	require.NotContains(t, h.View(), key, "the pass must confirm absence before claiming coverage")
	require.EqualValues(t, 2, h.Stats().(RuntimeHealthStats).Generation)
}

func TestHealthOrphanClearGuards(t *testing.T) {
	for _, op := range []string{"extend", "ready", "new"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			mr, c := newHealthTestRedis(t)
			h, now := newFixedClockHealth(t, c, "writer")
			cold, _ := newFixedClockHealth(t, c, "cold")
			key := healthKeyFor(177, "q", 1)
			rec := healthRecordPrefix + key.String()
			// The old generation and clear are indistinguishable as Lua numbers.
			require.NoError(t, c.Set(ctx, healthGenKey, "9007199254740995", 0).Err())
			gen, err := h.Throttle(ctx, key, StateOPEN, time.Hour)
			require.NoError(t, err)
			require.NoError(t, c.ZRem(ctx, healthActiveZSet, key.String()).Err())
			n, err := cold.ClearAccount(ctx, key.AccountID)
			require.NoError(t, err)
			require.Zero(t, n)
			require.Equal(t, time.Hour, mr.TTL(rec))
			before, view := mr.Dump(), h.view.Load()
			switch op {
			case "extend":
				n, err = h.ExtendCooldown(ctx, key, StateOPEN, now.Add(2*time.Hour))
				require.NoError(t, err)
			case "ready":
				n, err = h.MarkReady(ctx, key, gen, time.Minute)
				require.Error(t, err)
			case "new":
				n, err = h.Throttle(ctx, key, StateRetryAfter, time.Minute)
				require.NoError(t, err)
				require.Equal(t, gen+2, n)
				require.Equal(t, time.Minute, mr.TTL(rec))
				require.Equal(t, now.Add(time.Minute).UnixMilli(), h.View()[key].ExpiresAt)
				require.NoError(t, c.ZRem(ctx, healthActiveZSet, key.String()).Err())
				require.NoError(t, h.Sync(ctx))
				require.Equal(t, n, h.View()[key].Generation, "the same clear cannot erase a later decision")
				return
			}
			require.Zero(t, n)
			require.Equal(t, before, mr.Dump())
			require.Equal(t, time.Hour, mr.TTL(rec))
			require.Same(t, view, h.view.Load())
		})
	}
}

func TestHealthReadyRejectsRewoundCounterBeforeDelete(t *testing.T) {
	for _, gen := range []int64{2, 9007199254740993} {
		t.Run(strconv.FormatInt(gen, 10), func(t *testing.T) {
			ctx := t.Context()
			mr, c := newHealthTestRedis(t)
			h, _ := newFixedClockHealth(t, c, "local")
			key := healthKeyFor(7, "q", 1)
			require.NoError(t, c.Set(ctx, healthGenKey, gen-1, 0).Err())
			got, err := h.Throttle(ctx, key, StateOPEN, time.Hour)
			require.NoError(t, err)
			require.Equal(t, gen, got)
			rollback := gen - 1
			if gen == 2 {
				rollback = 0
			}
			require.NoError(t, c.Set(ctx, healthGenKey, rollback, 0).Err())
			before := mr.Dump()
			_, err = h.MarkReady(ctx, key, gen, time.Minute)
			require.Error(t, err)
			require.Equal(t, before, mr.Dump(), "no deletion, tomb, increment or scalar rotation on rejection")
			require.Contains(t, h.View(), key)
			require.NoError(t, c.Set(ctx, healthGenKey, gen+1, 0).Err())
			ready, err := h.MarkReady(ctx, key, gen, time.Minute)
			require.NoError(t, err)
			require.Equal(t, gen+2, ready, "unrelated progress still allowed")
		})
	}
}

func TestHealthReceiptExactDecimal(t *testing.T) {
	ctx := t.Context()
	_, c := newHealthTestRedis(t)
	h, now := newFixedClockHealth(t, c, "self")
	key := healthKeyFor(7, "route", 9007199254740993)
	gen, err := h.ExtendCooldown(ctx, key, StateOPEN, now.Add(time.Minute))
	require.NoError(t, err)
	require.Zero(t, gen)
	_, err = h.MarkReady(ctx, key, 1, time.Minute)
	require.Error(t, err)
	require.Empty(t, c.Keys(ctx, "c3api:health:*").Val(), "guard rejection must not bootstrap epoch")
	require.NoError(t, c.Set(ctx, healthGenKey, "9007199254740992", 0).Err())
	gen, err = h.Throttle(ctx, key, StateOPEN, time.Minute)
	require.NoError(t, err)
	require.EqualValues(t, 9007199254740993, gen)
	rec := healthRecordPrefix + key.String()
	require.Equal(t, "9007199254740993", c.HGet(ctx, rec, "gen").Val())
	_, err = h.MarkReady(ctx, key, gen-1, time.Minute)
	require.Error(t, err)
	require.NoError(t, c.HSet(ctx, rec, "rev", "9007199254740992").Err())
	_, err = h.MarkReady(ctx, key, gen, time.Minute)
	require.Error(t, err)
	require.NoError(t, c.HSet(ctx, rec, "rev", "9007199254740993").Err())
	gen, err = h.MarkReady(ctx, key, gen, time.Minute)
	require.NoError(t, err)
	require.EqualValues(t, 9007199254740994, gen)
	n, err := h.ClearAccount(ctx, 7)
	require.NoError(t, err)
	require.Zero(t, n)
	marker := healthTombstonePrefix + "account:7"
	token := c.Get(ctx, "c3api:health:epoch").Val()
	require.NotEmpty(t, token)
	require.Equal(t, ":"+token+":9007199254740995", c.Get(ctx, marker).Val())
	require.Equal(t, 30*time.Second, c.PTTL(ctx, marker).Val())
}

func TestHealthRejectNonRoundTripKeys(t *testing.T) {
	ctx := t.Context()
	mr, c := newHealthTestRedis(t)
	h, now := newFixedClockHealth(t, c, "local")
	for _, key := range []HealthKey{
		{AccountID: 7, Quality: "q", IdentityRevision: 1},
		{AccountID: 7, Quality: "q", Identity: "*", IdentityRevision: 1},
		{AccountID: 7, Quality: "q", Identity: "a:b", IdentityRevision: 1},
		healthKeyFor(7, "", 1), healthKeyFor(7, "a:b", 1),
		healthKeyFor(-1, "q", 1), healthKeyFor(7, "q", -1),
	} {
		t.Run(key.String(), func(t *testing.T) {
			before := mr.CommandCount()
			_, err := h.Throttle(ctx, key, StateOPEN, time.Minute)
			require.Error(t, err)
			_, err = h.ExtendCooldown(ctx, key, StateOPEN, now.Add(time.Hour))
			require.Error(t, err)
			_, err = h.MarkReady(ctx, key, 1, time.Minute)
			require.Error(t, err)
			require.Equal(t, before, mr.CommandCount())
		})
	}
}

func TestHealthReceiptRejectInvalidStateBeforeRedis(t *testing.T) {
	ctx := t.Context()
	_, c := newHealthTestRedis(t)
	h, _ := newFixedClockHealth(t, c, "self")
	key := healthKeyFor(7, "route", 1)
	for _, state := range []HealthState{StateReady, HealthState(-1)} {
		_, err := h.Throttle(ctx, key, state, time.Minute)
		require.Error(t, err)
		require.Empty(t, c.Keys(ctx, "c3api:health:*").Val(), "invalid state must not poison subsequent syncs")
	}
	rec := healthRecordPrefix + key.String()
	require.NoError(t, c.HSet(ctx, rec, "gen", "0", "rev", "1").Err())
	_, err := h.MarkReady(ctx, key, 0, time.Minute)
	require.Error(t, err)
	require.Equal(t, "0", c.HGet(ctx, rec, "gen").Val(), "zero cannot authorize deletion")
	require.Zero(t, c.Exists(ctx, healthGenKey).Val())
}

func TestHealthReceiptInvalid(t *testing.T) {
	ctx := t.Context()
	key := healthKeyFor(1, "q", 1)
	for _, action := range []string{"upsert", "ready", "clear", "extend"} {
		t.Run(action, func(t *testing.T) {
			_, c := newHealthTestRedis(t)
			h, now := newFixedClockHealth(t, c, "local")
			gen, err := h.Throttle(ctx, key, StateOPEN, time.Minute)
			require.NoError(t, err)
			before := h.view.Load()
			afterHealthEval(c, func(cmd *redis.Cmd) { cmd.SetVal(int64(42)) })
			switch action {
			case "upsert":
				_, err = h.Throttle(ctx, key, StateRetryAfter, time.Minute)
			case "ready":
				_, err = h.MarkReady(ctx, key, gen, time.Minute)
			case "clear":
				_, err = h.ClearAccount(ctx, key.AccountID)
			case "extend":
				_, err = h.ExtendCooldown(ctx, key, StateOPEN, now.Add(time.Hour))
			}
			require.Error(t, err)
			require.Same(t, before, h.view.Load())
		})
	}
}
