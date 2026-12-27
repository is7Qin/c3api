// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"strconv"
	"testing"
	"time"
	"unsafe"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestQuotaHealthMerge(t *testing.T) {
	ctx := t.Context()
	a, b, now, advance := quotaReplicas(t)
	fail := quotaDispatch(a)
	key := fail.Key
	route := key
	route.Quality = "route"
	quotaApply(t, a, fail, true)
	_, err := a.Throttle(ctx, key, StateRetryAfter, time.Minute)
	require.NoError(t, err)
	gen, err := a.Throttle(ctx, route, StateOPEN, time.Hour)
	require.NoError(t, err)
	require.NoError(t, b.Sync(ctx))
	require.LessOrEqual(t, unsafe.Sizeof(healthRow{}), uintptr(128))
	whileOtherOpen := b.EffectiveState(7, "route", key.Identity, 3)
	require.Equal(t, StateOPEN, whileOtherOpen)
	advance(time.Minute)
	require.NoError(t, b.Sync(ctx))
	require.Equal(t, StateRetryAfter, b.EffectiveState(7, "other", key.Identity, 3))
	require.Equal(t, StateReady, b.EffectiveState(263, "route", key.Identity, 3))
	_, err = b.MarkReady(ctx, route, gen, time.Minute)
	require.NoError(t, err)
	paused, ok := b.AccountHealth(7)
	require.True(t, ok)
	require.Equal(t, AccountHealth{State: "retry_after", Until: now.Add(9 * time.Minute), Routes: 1}, paused)
	advance(9 * time.Minute)
	dueProjection, ok := b.AccountHealth(7)
	require.True(t, ok)
	require.Equal(t, "probing", dueProjection.State)
	require.Equal(t, 1, b.Stats().(RuntimeHealthStats).Probing)
	require.NotEqual(t, StateReady, b.EffectiveState(7, "other", key.Identity, 3))
	quotaProbeCalls := 0
	b.probeFn = func(context.Context, HealthKey) error { quotaProbeCalls++; return nil }
	b.probeTick(ctx)
	b.probeTick(ctx)
	require.Zero(t, quotaProbeCalls)
}

func TestQuotaHealthRestart(t *testing.T) {
	ctx := t.Context()
	a, _, _, advance := quotaReplicas(t)
	fail := quotaDispatch(a)
	quotaApply(t, a, fail, true) // lost receipt, never in the ordinary active index
	advance(35 * 24 * time.Hour)
	cold := NewRuntimeHealth(a.client, "cold", nil, nil)
	cold.now = a.now
	require.NoError(t, cold.Sync(ctx))
	projection, ok := cold.AccountHealth(7)
	require.True(t, ok)
	require.Equal(t, "probing", projection.State)
	before := cold.view.Load()
	require.NoError(t, a.client.HSet(ctx, healthQuotaHash, fail.Key.String(), "invalid").Err())
	require.Error(t, cold.Sync(ctx))
	require.Same(t, before, cold.view.Load())
}

func TestQuotaHealthRecover(t *testing.T) {
	ctx := t.Context()
	a, b, _, advance := quotaReplicas(t)
	old := quotaDispatch(a)
	n, err := b.ClearAccount(ctx, old.Key.AccountID)
	require.NoError(t, err)
	require.Zero(t, n)
	advance(time.Hour)
	got, err := a.applyQuota(ctx, old)
	require.NoError(t, err)
	oldDeliveryAcceptedAfterClear := got.Accepted
	require.False(t, oldDeliveryAcceptedAfterClear)
}

func TestQuotaHealthReservation(t *testing.T) {
	ctx := t.Context()
	a, b, now, advance := quotaReplicas(t)
	fail := quotaDispatch(a)
	route := fail.Key
	route.Quality = "route"
	state, first := a.reservationHealth(route, fail.FailureEpoch, *now)
	require.Equal(t, StateReady, state)
	require.False(t, first.Due())
	fail.Origin = first
	receipt := quotaApply(t, a, fail, true)
	require.NoError(t, a.publishQuota(ctx, receipt))
	require.Equal(t, receipt.Stamp.gen-1, a.Stats().(RuntimeHealthStats).Generation)
	require.Equal(t, StateReady, a.EffectiveState(7, "route", route.Identity+"-other", 3))
	require.Equal(t, StateReady, a.EffectiveState(7, "route", route.Identity, 4))
	_, err := a.Throttle(ctx, fail.Key, StateRetryAfter, time.Minute)
	require.NoError(t, err)
	projection, ok := a.AccountHealth(7)
	require.True(t, ok)
	require.Equal(t, AccountHealth{State: "retry_after", Routes: 1, Until: now.Add(10 * time.Minute)}, projection)
	require.Equal(t, 1, a.Stats().(RuntimeHealthStats).Records)
	advance(10 * time.Minute)
	require.NoError(t, a.Sync(ctx))
	for _, entered := range []time.Time{{}, now.Add(-time.Millisecond)} {
		state, origin := a.reservationHealth(route, fail.FailureEpoch, entered)
		require.NotEqual(t, StateReady, state)
		require.False(t, origin.Due())
	}
	gen, err := a.Throttle(ctx, route, StateOPEN, time.Hour)
	require.NoError(t, err)
	state, blocked := a.reservationHealth(route, fail.FailureEpoch, *now)
	require.Equal(t, StateOPEN, state)
	require.False(t, blocked.Due())
	_, err = a.MarkReady(ctx, route, gen, time.Minute)
	require.NoError(t, err)
	_, due := a.reservationHealth(route, fail.FailureEpoch, *now)
	require.True(t, due.Due())
	claim := fail
	claim.Op, claim.Origin, claim.Quality, claim.Lease = quotaClaim, due, route.Quality, time.Minute
	owner := quotaApply(t, a, claim, true)
	require.NoError(t, a.publishQuota(ctx, owner))
	_, blocked = a.reservationHealth(route, fail.FailureEpoch, *now)
	require.False(t, blocked.Due())
	gen, err = a.Throttle(ctx, fail.Key, StateOPEN, time.Hour)
	require.NoError(t, err)
	complete := fail
	complete.Op, complete.Origin = quotaCompleted, owner.leaseOrigin()
	fence := quotaApply(t, b, complete, true)
	require.NoError(t, a.publishQuota(ctx, fence))
	require.NoError(t, a.publishQuota(ctx, receipt))
	require.Equal(t, StateOPEN, a.EffectiveState(7, "route", route.Identity, 3))
	_, err = a.MarkReady(ctx, fail.Key, gen, time.Minute)
	require.NoError(t, err)
	require.Empty(t, a.View())
	_, ok = a.AccountHealth(7)
	require.False(t, ok)
	require.Zero(t, a.Stats().(RuntimeHealthStats).Records)
	advance(24 * time.Hour)
	quotaApply(t, a, fail, false)
	state, fresh := a.reservationHealth(route, fail.FailureEpoch, *now)
	require.Equal(t, StateReady, state)
	require.False(t, fresh.Due())
	// A peer learning only the completion still needs its exact authority.
	// Losing the field before the next sweep must not allow recreation.
	require.NoError(t, b.Sync(ctx))
	state, synced := b.reservationHealth(route, fail.FailureEpoch, *now)
	require.Equal(t, StateReady, state)
	state, blocked = b.reservationHealth(route, fail.FailureEpoch+1, *now)
	require.Equal(t, StateRetryAfter, state)
	require.Nil(t, blocked)
	fail.Origin = synced
	field := fail.Key.String()
	saved, err := b.client.HGet(ctx, healthQuotaHash, field).Result()
	require.NoError(t, err)
	require.NoError(t, b.client.HDel(ctx, healthQuotaHash, field).Err())
	quotaApply(t, b, fail, false)
	require.True(t, fresh.SameAuthority(synced, route.AccountID))
	require.NoError(t, b.Sync(ctx))
	state, blocked = b.reservationHealth(route, fail.FailureEpoch, *now)
	require.Equal(t, StateRetryAfter, state)
	require.Nil(t, blocked)
	require.NoError(t, b.client.HSet(ctx, healthQuotaHash, field, saved).Err())
	fail.Origin = fresh
	quotaApply(t, a, fail, true)
	require.NoError(t, a.Sync(ctx))
	require.Equal(t, StateRetryAfter, a.EffectiveState(7, "other", route.Identity, 3))
}

func TestQuotaHealthRecoveryOrder(t *testing.T) {
	for _, when := range []string{"clear during sweep", "delayed receipt", "clear receipt last", "retire during sweep", "restart before cleanup"} {
		t.Run(when, func(t *testing.T) {
			ctx := t.Context()
			a, b, now, advance := quotaReplicas(t)
			failure := quotaDispatch(a)
			_, failure.Origin = a.reservationHealth(failure.Key, failure.FailureEpoch, *now)
			active := quotaApply(t, a, failure, true)
			if when != "delayed receipt" {
				require.NoError(t, a.publishQuota(ctx, active))
			}
			peer := failure
			peer.Key.AccountID = 263
			require.NoError(t, a.publishQuota(ctx, quotaApply(t, b, peer, true)))
			clear := func(h *RuntimeHealth) {
				t.Helper()
				_, err := h.ClearAccount(ctx, 7)
				require.NoError(t, err)
			}
			if when == "clear receipt last" {
				afterHealthEval(a.client, func(*redis.Cmd) {
					require.NoError(t, b.Sync(ctx))
					fresh := quotaDispatch(b)
					fresh.FailureEpoch++
					require.NoError(t, a.publishQuota(ctx, quotaApply(t, b, fresh, true)))
				})
				clear(a)
				require.NotEqual(t, StateReady, a.EffectiveState(7, "q", testIdentity, 3))
				require.NoError(t, a.Sync(ctx))
				require.NotEqual(t, StateReady, a.EffectiveState(7, "q", testIdentity, 3))
				return
			}
			if when == "delayed receipt" || when == "restart before cleanup" {
				clear(b)
				advance(time.Hour)
				if when == "delayed receipt" {
					require.NoError(t, b.Sync(ctx)) // purged before a enumerates the HASH
				} else {
					a.runIDHook = func(context.Context) (string, error) { return "restart", nil }
				}
			}
			a.syncHook = func(stage string) {
				if stage != "beforePublish" {
					return
				}
				switch when {
				case "clear during sweep":
					clear(a)
				case "retire during sweep":
					retire := failure
					retire.Origin, retire.Op = active.Record.origin(active.Stamp), quotaRetire
					require.NoError(t, a.publishQuota(ctx, quotaApply(t, a, retire, true)))
				case "delayed receipt":
					require.NoError(t, a.publishQuota(ctx, active))
					require.Contains(t, a.View(), failure.Key)
				}
			}
			require.NoError(t, a.Sync(ctx))
			a.syncHook = nil
			require.NoError(t, a.publishQuota(ctx, active))
			require.Equal(t, StateReady, a.EffectiveState(7, "q", testIdentity, 3))
			require.NotEqual(t, StateReady, a.EffectiveState(263, "q", testIdentity, 3))
			if when == "restart before cleanup" {
				require.Equal(t, "restart", a.view.Load().epoch.runID)
				require.False(t, a.client.HExists(ctx, healthQuotaHash, failure.Key.String()).Val())
			}
			if when != "retire during sweep" {
				quotaApply(t, a, failure, false)
				fresh := failure
				fresh.FailureEpoch++
				_, fresh.Origin = a.reservationHealth(fresh.Key, fresh.FailureEpoch, *now)
				result := quotaApply(t, a, fresh, true)
				require.NoError(t, a.publishQuota(ctx, result))
				require.NoError(t, a.Sync(ctx))
				require.Equal(t, result.Record.NextCheckAt, a.View()[failure.Key].ExpiresAt)
			}
		})
	}
}

func TestQuotaHealthIsolation(t *testing.T) {
	for _, cause := range []string{"missing", "older row", "run with missing row", "token reset", "generation rollback"} {
		t.Run(cause, func(t *testing.T) {
			ctx := t.Context()
			a, b, now, advance := quotaReplicas(t)
			failure := quotaDispatch(a)
			first := quotaApply(t, b, failure, true)
			field := failure.Key.String()
			initial := a.client.HGet(ctx, healthQuotaHash, field).Val()
			failure.NotBefore = now.Add(time.Hour)
			latest := quotaApply(t, b, failure, true)
			require.NoError(t, a.publishQuota(ctx, latest))
			good := a.client.HGet(ctx, healthQuotaHash, field).Val()
			advance(2 * time.Hour)
			switch cause {
			case "missing", "run with missing row":
				require.NoError(t, a.client.HDel(ctx, healthQuotaHash, field).Err())
				if cause == "run with missing row" {
					a.runIDHook = func(context.Context) (string, error) { return "different", nil }
				}
			case "older row":
				require.NoError(t, a.client.HSet(ctx, healthQuotaHash, field, initial).Err())
			case "token reset":
				require.NoError(t, a.client.Set(ctx, healthEpochKey, "different", 0).Err())
			case "generation rollback":
				require.NoError(t, a.client.HSet(ctx, healthQuotaHash, field, initial).Err())
				require.NoError(t, a.client.Set(ctx, healthGenKey, first.Stamp.gen, 0).Err())
			}
			before := a.client.HGet(ctx, healthQuotaHash, field).Val()
			for range 2 {
				require.NoError(t, a.Sync(ctx))
				require.NoError(t, a.publishQuota(ctx, first))
				state, origin := a.reservationHealth(failure.Key, failure.FailureEpoch, *now)
				require.NotEqual(t, StateReady, state)
				require.False(t, origin.Due())
				quotaApply(t, a, failure, false)
				require.Equal(t, before, a.client.HGet(ctx, healthQuotaHash, field).Val())
			}
			require.Equal(t, now.UnixMilli(), a.lastQuotaWarn)
			if cause == "missing" || cause == "older row" {
				require.NoError(t, a.client.HSet(ctx, healthQuotaHash, field, good).Err())
				require.NoError(t, a.Sync(ctx))
				_, restored := a.reservationHealth(failure.Key, failure.FailureEpoch, *now)
				require.True(t, restored.Due())
			}
			_, err := a.ClearAccount(ctx, 7)
			require.NoError(t, err)
			require.NoError(t, a.Sync(ctx))
			require.Equal(t, StateReady, a.EffectiveState(7, "q", testIdentity, 3))
		})
	}
}

func TestQuotaHealthClearAcrossThreeRuns(t *testing.T) {
	ctx := t.Context()
	a, b, _, advance := quotaReplicas(t)
	run := "R1"
	a.runIDHook = func(context.Context) (string, error) { return run, nil }
	b.runIDHook = a.runIDHook
	require.NoError(t, a.Sync(ctx))
	failure := quotaDispatch(a)
	active := quotaApply(t, a, failure, true)
	require.NoError(t, a.publishQuota(ctx, active))
	run = "R2"
	_, err := b.ClearAccount(ctx, 7)
	require.NoError(t, err)
	advance(time.Hour)
	run = "R3"
	for range 2 {
		require.NoError(t, a.Sync(ctx))
		require.False(t, a.client.HExists(ctx, healthQuotaHash, failure.Key.String()).Val())
		require.Equal(t, StateReady, a.EffectiveState(7, "q", testIdentity, 3))
	}
}

func TestQuotaHealthLostClearWatermark(t *testing.T) {
	for _, loss := range []string{"missing", "rewound"} {
		t.Run(loss, func(t *testing.T) {
			ctx := t.Context()
			a, b, now, advance := quotaReplicas(t)
			_, err := a.ClearAccount(ctx, 263) // a pre-existing map must not be mutated in place
			require.NoError(t, err)
			old := quotaDispatch(a)
			_, old.Origin = a.reservationHealth(old.Key, old.FailureEpoch, time.Time{})
			n, err := b.ClearAccount(ctx, 7)
			require.NoError(t, err)
			require.Zero(t, n)
			require.NoError(t, a.Sync(ctx))
			advance(time.Hour)
			if loss == "missing" {
				require.NoError(t, a.client.HDel(ctx, healthQuotaHash, "@7").Err())
			} else {
				require.NoError(t, a.client.HSet(ctx, healthQuotaHash, "@7", ":"+old.Origin.seen.token+":1").Err())
			}
			for _, h := range []*RuntimeHealth{a, b} {
				require.NoError(t, h.Sync(ctx))
				quotaApply(t, h, old, false)
				require.Equal(t, now.UnixMilli(), h.lastQuotaWarn)
				require.Empty(t, h.View(), "loss of a clear is not an active quota failure")
			}
			warned := a.lastQuotaWarn
			advance(time.Second)
			require.NoError(t, a.Sync(ctx))
			require.Equal(t, warned, a.lastQuotaWarn)
			quotaApply(t, a, old, false)
			fresh := old
			fresh.FailureEpoch++
			state, origin := a.reservationHealth(fresh.Key, fresh.FailureEpoch, time.Time{})
			require.Equal(t, StateReady, state)
			fresh.Origin = origin
			quotaApply(t, a, fresh, true)
		})
	}
}

func TestQuotaHealthRetiredClearReceipt(t *testing.T) {
	ctx := t.Context()
	a, _, _, _ := quotaReplicas(t)
	afterHealthEval(a.client, func(*redis.Cmd) {
		// A restart restored the scalar but lost the old counter and proof.
		// A's clear must not act on a fresh lower version from B.
		a.runIDHook = func(context.Context) (string, error) { return "new", nil }
		require.NoError(t, a.client.Del(ctx, healthQuotaHash, healthGenKey, healthTombstonePrefix+"account:7").Err())
		require.NoError(t, a.Sync(ctx))
		fresh := quotaDispatch(a)
		result, err := a.applyQuota(ctx, fresh)
		require.NoError(t, err)
		require.True(t, result.Accepted)
		require.NoError(t, a.publishQuota(ctx, result))
	})
	_, err := a.ClearAccount(ctx, 7)
	require.NoError(t, err)
	require.Equal(t, StateRetryAfter, a.EffectiveState(7, "q", testIdentity, 3))
}

func TestQuotaHealthRestoredClearNeedsProof(t *testing.T) {
	for _, proof := range []string{"foreign token", "future generation", "equal generation"} {
		t.Run(proof, func(t *testing.T) {
			ctx := t.Context()
			a, b, _, advance := quotaReplicas(t)
			failure := quotaDispatch(a)
			active := quotaApply(t, a, failure, true)
			require.NoError(t, a.publishQuota(ctx, active))
			_, err := b.ClearAccount(ctx, 7)
			require.NoError(t, err)
			advance(time.Hour)
			require.NoError(t, a.client.HDel(ctx, healthQuotaHash, failure.Key.String()).Err())
			switch proof {
			case "foreign token":
				require.NoError(t, a.client.Set(ctx, healthEpochKey, "different", 0).Err())
			case "future generation":
				a.runIDHook = func(context.Context) (string, error) { return "restart", nil }
				require.NoError(t, a.client.Set(ctx, healthGenKey, active.Stamp.gen, 0).Err())
			case "equal generation":
				require.NoError(t, a.client.HSet(ctx, healthQuotaHash, "@7", ":"+active.Stamp.token+":"+strconv.FormatInt(active.Stamp.gen, 10)).Err())
			}
			if proof == "future generation" {
				require.Error(t, a.Sync(ctx))
			} else {
				require.NoError(t, a.Sync(ctx))
			}
			require.NotEqual(t, StateReady, a.EffectiveState(7, "q", testIdentity, 3))
		})
	}
}

func TestQuotaHealthIsolationLateReceipt(t *testing.T) {
	ctx := t.Context()
	a, _, now, _ := quotaReplicas(t)
	failure := quotaDispatch(a)
	gen, err := a.Throttle(ctx, failure.Key, StateRetryAfter, time.Hour)
	require.NoError(t, err)
	var result quotaReceipt
	afterHealthEval(a.client, func(*redis.Cmd) {
		// Between sweep start and the wildcard read, a committed update was
		// published locally and then lost from the store.
		result = quotaApply(t, a, failure, true)
		require.NoError(t, a.publishQuota(ctx, result))
		require.NoError(t, a.client.HDel(ctx, healthQuotaHash, failure.Key.String()).Err())
	})
	require.NoError(t, a.Sync(ctx))
	require.Less(t, a.Stats().(RuntimeHealthStats).Generation, result.Stamp.gen)
	_, err = a.MarkReady(ctx, failure.Key, gen, time.Minute)
	require.NoError(t, err)
	for range 2 {
		_, origin := a.reservationHealth(failure.Key, failure.FailureEpoch, now.Add(time.Hour))
		require.False(t, origin.Due(), "a delayed receipt cannot prove recovery of the lost record")
		require.NoError(t, a.publishQuota(ctx, result))
	}
}

func TestQuotaHealthOrphanRecheck(t *testing.T) {
	for _, change := range []string{"new cycle", "proof", "unchanged version"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			a, b, now, _ := quotaReplicas(t)
			failure := quotaDispatch(a)
			active := quotaApply(t, a, failure, true)
			require.NoError(t, a.publishQuota(ctx, active))
			_, err := b.ClearAccount(ctx, 7)
			require.NoError(t, err)
			before := a.view.Load()
			a.syncHook = func(stage string) {
				if stage != "beforePublish" {
					return
				}
				switch change {
				case "new cycle":
					_, failure.Origin = b.reservationHealth(failure.Key, failure.FailureEpoch, *now)
					failure.FailureEpoch++
					quotaApply(t, b, failure, true)
				case "proof":
					_, err := b.ClearAccount(ctx, 7)
					require.NoError(t, err)
				case "unchanged version":
					require.NoError(t, a.client.HSet(ctx, healthQuotaHash, failure.Key.String(), "9007199254740993:1:0:1:1:1:9:0:0:0:0:0:9").Err())
				}
			}
			require.Error(t, a.Sync(ctx))
			require.Same(t, before, a.view.Load())
			require.True(t, a.client.HExists(ctx, healthQuotaHash, failure.Key.String()).Val())
		})
	}
}

func TestQuotaHealthClearRejectsInvalidID(t *testing.T) {
	a, _, _, _ := quotaReplicas(t)
	_, err := a.ClearAccount(t.Context(), 0)
	require.Error(t, err)
	require.NoError(t, a.Sync(t.Context()))
}

func TestQuotaHealthReadyPath(t *testing.T) {
	ctx := t.Context()
	a, _, now, _ := quotaReplicas(t)
	fail := quotaDispatch(a)
	require.NoError(t, a.publishQuota(ctx, quotaApply(t, a, fail, true)))
	_, err := a.ClearAccount(ctx, 519)
	require.NoError(t, err)
	key := healthKeyFor(263, "route", 3)
	commands := 0
	a.client.AddHook(healthRedisHook(func(next redis.ProcessHook) redis.ProcessHook {
		return func(ctx context.Context, cmd redis.Cmder) error { commands++; return next(ctx, cmd) }
	}))
	a.now = func() time.Time { panic("reservation read the clock") }
	var state HealthState
	var origin *QuotaOrigin
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		state, origin = a.reservationHealth(key, fail.FailureEpoch, *now)
	}))
	require.Zero(t, commands)
	require.Equal(t, StateReady, state)
	require.NotNil(t, origin)
	require.Equal(t, fail.Origin.seen, origin.seen)
}

func TestQuotaHealthCleanup(t *testing.T) {
	ctx := t.Context()
	a, b, _, advance := quotaReplicas(t)
	for i := 1; i <= 513; i++ {
		n := strconv.Itoa(i)
		field := healthKeyFor(7, "*", int64(i)).String()
		row := n + ":1:0:" + n + ":" + n + ":1:1785543000000:0:0:0:0:0:1785543000000"
		require.NoError(t, a.client.HSet(ctx, healthQuotaHash, field, row).Err())
	}
	_, err := b.ClearAccount(ctx, 7)
	require.NoError(t, err)
	advance(time.Hour)
	var batches, deletes int
	a.client.AddHook(healthRedisHook(func(next redis.ProcessHook) redis.ProcessHook {
		return func(ctx context.Context, cmd redis.Cmder) error {
			if cmd.Name() == "eval" {
				switch cmd.Args()[1] {
				case healthBatchLua:
					batches++
				case healthQuotaOrphanLua:
					deletes++
					require.LessOrEqual(t, len(cmd.Args()), 3+len(healthKeys)+4+100*3)
				}
			}
			return next(ctx, cmd)
		}
	}))
	require.NoError(t, a.Sync(ctx))
	require.Equal(t, 3, batches)
	require.Equal(t, 6, deletes)
	require.Equal(t, []string{"@7"}, a.client.HKeys(ctx, healthQuotaHash).Val())
	require.Empty(t, a.View())
}

func TestQuotaHealthRepeatedReset(t *testing.T) {
	a, b, now, advance := quotaReplicas(t)
	failure := quotaDispatch(a)
	anchor := *now
	failure.ResetAt = anchor.Add(time.Hour)
	quotaApply(t, a, failure, true)
	advance(time.Minute)
	failure.ResetAt = anchor.Add(30 * time.Minute)
	quotaApply(t, b, failure, false)
	failure.ResetAt = anchor.Add(2 * time.Hour)
	long := quotaApply(t, b, failure, true)
	require.Equal(t, anchor.Add(2*time.Hour).UnixMilli(), long.Record.NextCheckAt)
	require.Equal(t, anchor.Add(10*time.Minute).UnixMilli(), long.Record.Estimate)
	require.EqualValues(t, 1, long.Record.Stage)
}
