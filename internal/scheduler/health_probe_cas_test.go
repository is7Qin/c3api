// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHealthProbeRechecksBeforeDial(t *testing.T) {
	for _, change := range []string{"cooldown", "clear", "generation", "epoch", "restart-lost", "token-only", "unrelated"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			mr, c := newHealthTestRedis(t)
			h, _ := newFixedClockHealth(t, c, "self")
			run := "A"
			h.runIDHook = func(context.Context) (string, error) { return run, nil }
			a, b := healthKeyFor(1, "q", 1), healthKeyFor(2, "q", 1)
			for _, k := range []HealthKey{a, b} {
				_, err := h.Throttle(ctx, k, StateProbing, time.Minute)
				require.NoError(t, err)
			}
			before := h.view.Load().epoch
			calls := 0
			next := a
			h.probeFn = func(ctx context.Context, k HealthKey) error {
				calls++
				if calls == 1 {
					if k == a {
						next = b
					}
					var err error
					switch change {
					case "cooldown":
						_, err = h.Throttle(ctx, next, StateRetryAfter, time.Hour)
					case "clear":
						_, err = h.ClearAccount(ctx, next.AccountID)
					case "generation":
						_, err = h.Throttle(ctx, next, StateProbing, time.Hour)
					case "epoch", "restart-lost":
						run = "B"
						if change == "restart-lost" {
							// The scalar survives the restart but both records are lost.
							require.NoError(t, c.Del(ctx, healthRecordPrefix+a.String(), healthRecordPrefix+b.String(), healthActiveZSet).Err())
						}
						err = h.Sync(ctx)
					case "token-only":
						require.NoError(t, c.FlushAll(ctx).Err())
						err = h.Sync(ctx)
					case "unrelated":
						_, err = h.Throttle(ctx, healthKeyFor(3, "q", 1), StateOPEN, time.Hour)
					}
					require.NoError(t, err)
				}
				return nil
			}
			h.probeTick(ctx)
			if change == "unrelated" {
				require.Equal(t, 2, calls)
			} else {
				require.Equal(t, 1, calls, "never dial a stale candidate from the tick's initial snapshot")
			}
			if change != "restart-lost" && change != "token-only" {
				return
			}
			after := h.view.Load()
			if change == "token-only" {
				require.Equal(t, before.runID, after.epoch.runID)
				require.True(t, before.token != after.epoch.token)
			} else {
				require.NotEqual(t, before.runID, after.epoch.runID)
				require.True(t, before.token == after.epoch.token)
			}
			for _, k := range []HealthKey{a, b} {
				row, ok := after.lookup(k)
				require.True(t, ok)
				require.Equal(t, StateProbing, row.State)
				require.True(t, row.epoch == before)
			}
			require.NotContains(t, h.firstSuccess, next)

			selections := 0
			h.rendezvous = func(string, []string) string { selections++; return "self" }
			commands := mr.CommandCount()
			h.probeTick(ctx)
			require.Zero(t, selections)
			require.Equal(t, 1, calls, "neither retained key may trigger another dial")
			require.Equal(t, commands, mr.CommandCount())
			require.Empty(t, h.firstSuccess)
		})
	}
}

func TestHealthProbeVersionCAS(t *testing.T) {
	ctx := t.Context()
	key := healthKeyFor(7, "route", 9007199254740993)
	other := healthKeyFor(7, "route", 9007199254740992)
	rec := healthRecordPrefix + key.String()
	ok := func(context.Context, HealthKey) error { return nil }
	fail := func(context.Context, HealthKey) error { return context.DeadlineExceeded }

	t.Run("unrelated write does not reset success", func(t *testing.T) {
		mr, c := newHealthTestRedis(t)
		h, _ := newFixedClockHealth(t, c, "self")
		h.probeFn = ok
		_, err := h.Throttle(ctx, key, StateProbing, time.Minute)
		require.NoError(t, err)
		before := mr.CommandCount()
		h.probeTick(ctx)
		firstCost := mr.CommandCount() - before
		_, err = h.Throttle(ctx, other, StateRetryAfter, time.Minute)
		require.NoError(t, err)
		h.probeTick(ctx)
		require.NotContains(t, h.View(), key)
		require.Equal(t, StateRetryAfter, h.View()[other].State)
		require.Zero(t, c.Exists(ctx, rec).Val())
		require.Equal(t, "3", c.HGet(ctx, healthTombstoneHash, key.String()).Val())
		require.Zero(t, firstCost, "the first success needs no Redis read")
	})

	t.Run("same generation on distinct keys", func(t *testing.T) {
		_, c := newHealthTestRedis(t)
		peer, _ := newFixedClockHealth(t, c, "peer")
		for _, k := range []HealthKey{key, other} {
			_, err := peer.Throttle(ctx, k, StateProbing, time.Minute)
			require.NoError(t, err)
		}
		require.NoError(t, c.HSet(ctx, healthRecordPrefix+other.String(), "gen", "1").Err())
		h, _ := newFixedClockHealth(t, c, "self")
		h.probeFn = ok
		require.NoError(t, h.Sync(ctx))
		h.probeTick(ctx)
		require.Len(t, h.View(), 2, "one success each")
		h.probeTick(ctx)
		require.Empty(t, h.View())
		require.EqualValues(t, 2, c.HLen(ctx, healthTombstoneHash).Val())
	})

	for _, replacement := range []string{"generation", "flush", "restart"} {
		t.Run("restart count/"+replacement, func(t *testing.T) {
			_, c := newHealthTestRedis(t)
			h, _ := newFixedClockHealth(t, c, "self")
			run := "a"
			h.runIDHook = func(context.Context) (string, error) { return run, nil }
			h.probeFn = ok
			_, err := h.Throttle(ctx, key, StateProbing, time.Minute)
			require.NoError(t, err)
			h.probeTick(ctx)
			switch replacement {
			case "flush":
				require.NoError(t, c.FlushAll(ctx).Err())
			case "restart":
				run = "b" // restore the exact same scalar and record on the new run
			}
			if replacement != "restart" {
				_, err = h.Throttle(ctx, key, StateProbing, time.Minute)
				require.NoError(t, err)
			}
			require.NoError(t, h.Sync(ctx))
			h.probeTick(ctx)
			require.Contains(t, h.View(), key, "the replacement needs two of its own successes")
			h.probeTick(ctx)
			require.NotContains(t, h.View(), key)
		})
	}

	// The callback is the interleaving barrier: change Redis after the probe
	// observed a specific record, but before either result can be applied.
	for _, change := range []string{"cooldown", "probing", "clear", "unindexed clear", "expire", "flush", "restart", "flush-unsynced", "restart-unsynced", "empty", "rewind", "state", "revision", "generation"} {
		for _, result := range []string{"success", "failure"} {
			t.Run("delayed/"+change+"/"+result, func(t *testing.T) {
				mr, c := newHealthTestRedis(t)
				h, _ := newFixedClockHealth(t, c, "self")
				peer, _ := newFixedClockHealth(t, c, "peer")
				run := "a"
				h.runIDHook = func(context.Context) (string, error) { return run, nil }
				peer.runIDHook = h.runIDHook
				if change == "generation" {
					require.NoError(t, c.Set(ctx, healthGenKey, "9007199254740992", 0).Err())
				}
				gen, err := h.Throttle(ctx, key, StateProbing, time.Minute)
				require.NoError(t, err)
				h.probeFn = ok
				h.probeTick(ctx)
				var redisBefore string
				var ttlBefore time.Duration
				var before *healthView
				h.probeFn = func(ctx context.Context, k HealthKey) error {
					require.Equal(t, key, k)
					switch change {
					case "cooldown":
						_, err = peer.Throttle(ctx, key, StateRetryAfter, time.Hour)
					case "probing":
						_, err = peer.Throttle(ctx, key, StateProbing, time.Hour)
					case "clear":
						_, err = peer.ClearAccount(ctx, key.AccountID)
					case "unindexed clear":
						require.NoError(t, c.ZRem(ctx, healthActiveZSet, key.String()).Err())
						n, err := peer.ClearAccount(ctx, key.AccountID)
						require.NoError(t, err)
						require.Zero(t, n)
					case "expire":
						mr.FastForward(time.Minute)
					case "flush", "restart", "flush-unsynced", "restart-unsynced":
						if change == "flush" || change == "flush-unsynced" {
							require.NoError(t, c.FlushAll(ctx).Err())
						} else {
							run = "b" // scalar survives, only run_id changes
							require.NoError(t, c.Del(ctx, rec, healthGenKey, healthActiveZSet).Err())
						}
						next, err := peer.Throttle(ctx, key, StateProbing, time.Hour)
						require.NoError(t, err)
						require.Equal(t, gen, next)
					case "empty":
						err = c.FlushAll(ctx).Err()
					case "rewind":
						_, err = h.Throttle(ctx, other, StateOPEN, time.Minute)
						require.NoError(t, err)
						err = c.Set(ctx, healthGenKey, gen, 0).Err()
					case "state":
						err = c.HSet(ctx, rec, "state", "OPEN").Err()
					case "revision":
						err = c.HSet(ctx, rec, "rev", "9007199254740992").Err()
					case "generation":
						err = c.HSet(ctx, rec, "gen", "9007199254740992").Err()
					}
					require.NoError(t, err)
					switch change {
					case "cooldown", "probing", "clear", "expire", "flush", "restart":
						require.NoError(t, h.Sync(ctx))
					}
					// Include generation, epoch, HASHes, active ZSET and tomb markers.
					redisBefore, ttlBefore, before = mr.Dump(), mr.TTL(rec), h.view.Load()
					if result == "failure" {
						return context.DeadlineExceeded
					}
					return nil
				}
				h.probeTick(ctx)
				require.NotNil(t, before, "probe must run")
				require.Equal(t, redisBefore, mr.Dump())
				require.Equal(t, ttlBefore, mr.TTL(rec))
				require.Same(t, before, h.view.Load())
				require.Zero(t, h.probeErrors.Load(), "CAS rejection is not a write failure")
				if change == "flush-unsynced" || change == "restart-unsynced" {
					require.NoError(t, h.Sync(ctx))
					require.Equal(t, StateProbing, h.View()[key].State)
					require.Equal(t, time.Hour.Milliseconds(), h.View()[key].TTLms)
				}
			})
		}
	}

	for _, ttl := range []time.Duration{10 * time.Second, time.Minute} {
		t.Run("live failure/"+ttl.String(), func(t *testing.T) {
			mr, c := newHealthTestRedis(t)
			h, now := newFixedClockHealth(t, c, "self")
			h.probeFn = fail
			_, err := h.Throttle(ctx, key, StateProbing, ttl)
			require.NoError(t, err)
			mr.FastForward(5 * time.Second)
			*now = now.Add(5 * time.Second)
			h.probeTick(ctx)
			want := max(30*time.Second, ttl-5*time.Second)
			entry := h.View()[key]
			require.Equal(t, StateOPEN, entry.State)
			require.EqualValues(t, 2, entry.Generation)
			require.Equal(t, now.Add(want).UnixMilli(), entry.ExpiresAt)
			require.Equal(t, want.Milliseconds(), entry.TTLms)
			require.Equal(t, "OPEN", c.HGet(ctx, rec, "state").Val())
			require.Equal(t, want, mr.TTL(rec))
		})
	}

	t.Run("retained missing stays probing", func(t *testing.T) {
		mr, c := newHealthTestRedis(t)
		h, now := newFixedClockHealth(t, c, "self")
		run := "a"
		h.runIDHook = func(context.Context) (string, error) { return run, nil }
		_, err := h.Throttle(ctx, key, StateOPEN, time.Minute)
		require.NoError(t, err)
		run = "b"
		*now = now.Add(time.Minute)
		require.NoError(t, c.FlushAll(ctx).Err())
		require.NoError(t, h.Sync(ctx))
		before := mr.Dump()
		for _, probe := range []ProbeFunc{ok, ok, fail} {
			h.probeFn = probe
			h.probeTick(ctx)
			require.Equal(t, StateProbing, h.View()[key].State)
			require.Equal(t, before, mr.Dump())
		}
		require.Zero(t, h.probeErrors.Load())
	})
}
