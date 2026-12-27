// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func quotaReplicas(t *testing.T) (a, b *RuntimeHealth, now *time.Time, advance func(time.Duration)) {
	t.Helper()
	mr, c := newHealthTestRedis(t)
	a, now = newFixedClockHealth(t, c, "a")
	b = NewRuntimeHealth(c, "b", nil, nil)
	b.now = a.now
	*now = time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	mr.SetTime(*now)
	require.NoError(t, c.Set(t.Context(), healthGenKey, int64(1<<53), 0).Err())
	require.NoError(t, a.Sync(t.Context()))
	require.NoError(t, b.Sync(t.Context()))
	return a, b, now, func(d time.Duration) {
		*now = now.Add(d)
		mr.FastForward(d)
		mr.SetTime(*now)
	}
}

func quotaDispatch(h *RuntimeHealth) quotaChange {
	v := h.view.Load()
	return quotaChange{
		Key: healthKeyFor(7, "*", 3), FailureEpoch: 1<<53 + 1, Op: quotaExhausted,
		Origin: &QuotaOrigin{seen: healthStamp{v.epoch, v.gen}},
	}
}

func quotaApply(t *testing.T, h *RuntimeHealth, c quotaChange, want bool) quotaReceipt {
	t.Helper()
	ctx := t.Context()
	before, err := h.client.Get(ctx, healthGenKey).Int64()
	require.NoError(t, err)
	got, err := h.applyQuota(ctx, c)
	require.NoError(t, err)
	require.Equal(t, want, got.Accepted, "op=%v", c.Op)
	if want {
		before++
		require.Equal(t, before, got.Stamp.gen)
	}
	require.Equal(t, strconv.FormatInt(before, 10), h.client.Get(ctx, healthGenKey).Val())
	return got
}

func TestQuotaTransitions(t *testing.T) {
	a, b, now, advance := quotaReplicas(t)
	ctx := t.Context()
	first := quotaDispatch(a)
	replicas := []*RuntimeHealth{a, b}
	var inFlight [150]quotaChange
	for i := range inFlight {
		inFlight[i] = quotaDispatch(replicas[i%2])
	}
	result := quotaApply(t, a, first, true)
	firstUntil := result.Record.NextCheckAt
	anchor := *now
	for i, dup := range inFlight {
		advance(time.Second)
		dup.RuleMinimum = time.Hour
		quotaApply(t, replicas[i%2], dup, false)
	}
	raw, err := b.client.HGet(ctx, healthQuotaHash, first.Key.String()).Result()
	require.NoError(t, err)
	after, err := parseQuotaRecord(raw)
	require.NoError(t, err)
	after150 := after.NextCheckAt
	require.Equal(t, firstUntil, after150)
	quotaApply(t, b, quotaChange{Key: first.Key, FailureEpoch: first.FailureEpoch, Op: quotaCompleted, Origin: first.Origin}, false)
	var waits []time.Duration
	for i := range 4 {
		waits = append(waits, time.UnixMilli(result.Record.NextCheckAt).Sub(anchor))
		require.EqualValues(t, min(i+1, 3), result.Record.Stage)
		claim := first
		claim.Origin, claim.Op, claim.Quality, claim.Lease = result.Record.origin(result.Stamp), quotaClaim, "route", time.Minute
		advance(time.UnixMilli(result.Record.NextCheckAt).Sub(*now) - time.Millisecond)
		quotaApply(t, b, claim, false)
		advance(time.Millisecond)
		lease := quotaApply(t, a, claim, true)
		require.Equal(t, now.Add(time.Minute).UnixMilli(), lease.Record.LeaseUntil)
		advance(time.Second)
		anchor = *now
		outcome := first
		outcome.Origin = lease.leaseOrigin()
		if i == 3 {
			outcome.Op = quotaCompleted
		}
		result = quotaApply(t, b, outcome, true)
		quotaApply(t, a, outcome, false) // lost receipt: retry the same result
	}
	require.Equal(t, []time.Duration{10 * time.Minute, 5 * time.Hour, 7 * 24 * time.Hour, 7 * 24 * time.Hour}, waits)
	require.Zero(t, result.Record.Stage)
	advance(2 * time.Hour) // a 30s tombstone would no longer protect this identity
	first.NotBefore = now.Add(time.Hour)
	quotaApply(t, a, first, false)
	fresh := first
	fresh.Origin, fresh.NotBefore = result.Record.origin(result.Stamp), time.Time{}
	restarted := quotaApply(t, b, fresh, true)
	require.Equal(t, now.Add(10*time.Minute).UnixMilli(), restarted.Record.NextCheckAt)
	quotaApply(t, a, first, false) // previous cycle must not strengthen the new one
}

func TestQuotaCAS(t *testing.T) {
	a, b, now, advance := quotaReplicas(t)
	ctx := t.Context()
	first := quotaDispatch(a)
	active := quotaApply(t, b, first, true)
	claim := first
	claim.Origin, claim.Op, claim.Quality, claim.Lease = active.Record.origin(active.Stamp), quotaClaim, "route", time.Minute
	a.now = func() time.Time { return now.Add(time.Hour) }
	quotaApply(t, a, claim, false) // a fast local clock must not open the gate
	advance(10 * time.Minute)
	wrongE := claim
	wrongE.FailureEpoch--
	quotaApply(t, a, wrongE, false)
	wrongRun := func(context.Context) (string, error) { return "other", nil }
	a.runIDHook = wrongRun
	quotaApply(t, a, claim, false)
	a.runIDHook = nil
	require.NoError(t, a.client.Set(ctx, healthEpochKey, "other", 0).Err())
	quotaApply(t, a, claim, false)
	require.NoError(t, a.client.Set(ctx, healthEpochKey, active.Stamp.token, 0).Err())
	require.NoError(t, a.client.Set(ctx, healthGenKey, active.Stamp.gen-1, 0).Err())
	quotaApply(t, a, claim, false)
	require.NoError(t, a.client.Set(ctx, healthGenKey, active.Stamp.gen, 0).Err())
	start := make(chan struct{})
	type reply struct {
		receipt quotaReceipt
		err     error
	}
	replies := make(chan reply, 2)
	for _, h := range []*RuntimeHealth{a, b} {
		go func() {
			<-start
			r, err := h.applyQuota(ctx, claim)
			replies <- reply{r, err}
		}()
	}
	close(start)
	var lease quotaReceipt
	winners := 0
	for range 2 {
		x := <-replies
		require.NoError(t, x.err)
		if x.receipt.Accepted {
			winners++
			lease = x.receipt
		}
	}
	require.Equal(t, 1, winners)
	require.Equal(t, int64(1<<53+2), lease.Record.Lease)
	require.Equal(t, now.Add(11*time.Minute).UnixMilli(), lease.Record.NextCheckAt)
	late := first
	late.Origin, late.Op = lease.leaseOrigin(), quotaCompleted
	window := first
	window.Origin, window.Op, window.ResetAt = claim.Origin, quotaWindow, now.Add(time.Hour)
	quotaApply(t, b, window, false)
	advance(time.Minute)
	quotaApply(t, a, late, false) // exactly at expiry
	late.Op = quotaExhausted
	quotaApply(t, a, late, false)
	claim.Origin = lease.Record.origin(lease.Stamp)
	advance(10*time.Minute - time.Millisecond)
	quotaApply(t, a, claim, false)
	advance(time.Millisecond)
	next := quotaApply(t, b, claim, true)
	quotaApply(t, a, late, false)
	advance(17 * time.Second)
	uncertain := first
	uncertain.Origin, uncertain.Op = next.leaseOrigin(), quotaUncertain
	wait := quotaApply(t, b, uncertain, true)
	require.EqualValues(t, 1, wait.Record.Stage)
	require.Equal(t, now.Add(10*time.Minute).UnixMilli(), wait.Record.NextCheckAt)
	quotaApply(t, a, uncertain, false)
	quotaApply(t, b, window, false)
	first.NotBefore = now.Add(time.Hour)
	quotaApply(t, a, first, false)
	advance(10 * time.Minute)
	quotaApply(t, b, claim, false) // same round; wrong write version
	claim.Origin = wait.Record.origin(wait.Stamp)
	last := quotaApply(t, a, claim, true)
	advance(time.Minute - time.Millisecond)
	finish := first
	finish.Origin, finish.Op = last.leaseOrigin(), quotaCompleted
	quotaApply(t, a, finish, true)
}

func TestQuotaCASInvalidRecord(t *testing.T) {
	a, _, now, _ := quotaReplicas(t)
	ctx := t.Context()
	fail := quotaDispatch(a)
	fail.NotBefore = now.Add(time.Hour)
	for _, raw := range []string{
		"01:9007199254740993:0:1:1:1:9:0:0:0:0:0:9",                              // non-canonical generation
		"1:9007199254740993:0:1:1:1:9:0:0:0:0:0:8",                               // inconsistent deadline
		"1:9007199254740993:0:1:1:1:9007199254740993:0:0:0:0:0:9007199254740993", // ms would round in Lua
	} {
		require.NoError(t, a.client.HSet(ctx, healthQuotaHash, fail.Key.String(), raw).Err())
		_, err := a.applyQuota(ctx, fail)
		require.Errorf(t, err, "invalid input=%s, persisted=%s", raw, a.client.HGet(ctx, healthQuotaHash, fail.Key.String()).Val())
		require.Equal(t, "9007199254740992", a.client.Get(ctx, healthGenKey).Val())
		require.Equal(t, raw, a.client.HGet(ctx, healthQuotaHash, fail.Key.String()).Val())
		_, err = parseQuotaRecord(raw)
		require.Error(t, err)
	}
}

func TestQuotaCASRetireAndClear(t *testing.T) {
	a, b, _, advance := quotaReplicas(t)
	ctx := t.Context()
	old := quotaDispatch(a)
	active := quotaApply(t, a, old, true)
	retire := old
	retire.Op, retire.Origin = quotaRetire, active.Record.origin(active.Stamp)
	updated := old
	updated.NotBefore = a.now().Add(30 * time.Minute)
	active = quotaApply(t, b, updated, true)
	quotaApply(t, a, retire, false)
	retire.Origin = active.Record.origin(active.Stamp)
	quotaApply(t, a, retire, true)
	require.False(t, a.client.HExists(ctx, healthQuotaHash, old.Key.String()).Val())
	quotaApply(t, a, retire, false)

	// Reproduce the persistent @account proof independently of the 30s ordinary marker.
	_, err := b.ClearAccount(ctx, old.Key.AccountID)
	require.NoError(t, err)
	marker := active.Stamp.runID + ":" + active.Stamp.token + ":" + a.client.Get(ctx, healthGenKey).Val()
	require.NoError(t, a.client.HSet(ctx, healthQuotaHash, "@7", marker).Err())
	advance(time.Hour)
	quotaApply(t, a, old, false)
	require.NoError(t, a.Sync(ctx))
	newE := quotaDispatch(a)
	newE.FailureEpoch++
	quotaApply(t, a, newE, true)
	quotaApply(t, b, old, false)
}

func TestQuotaIndependentBounds(t *testing.T) {
	t.Run("trusted retry is not a usage window", func(t *testing.T) {
		a, _, now, _ := quotaReplicas(t)
		fail := quotaDispatch(a)
		fail.ResetAt = now.Add(time.Minute)
		fail.NotBefore = now.Add(32 * 24 * time.Hour)
		active := quotaApply(t, a, fail, true)
		require.Equal(t, fail.NotBefore.UnixMilli(), active.Record.NextCheckAt)
	})
	t.Run("real reset replaces estimate only", func(t *testing.T) {
		a, b, now, advance := quotaReplicas(t)
		fail := quotaDispatch(a)
		fail.ResetAt = now.Add(2 * time.Minute)
		active := quotaApply(t, a, fail, true)
		require.Equal(t, fail.ResetAt.UnixMilli(), active.Record.NextCheckAt)
		advance(2 * time.Minute)
		claim := fail
		claim.Origin, claim.Op, claim.Quality, claim.Lease = active.Record.origin(active.Stamp), quotaClaim, "q", time.Minute
		owner := quotaApply(t, b, claim, true)
		fail.Origin = owner.leaseOrigin()
		repeat := quotaApply(t, a, fail, true) // reset at now is no longer valid
		require.Equal(t, now.Add(5*time.Hour).UnixMilli(), repeat.Record.NextCheckAt)
		window := fail
		window.Op, window.Origin = quotaWindow, active.Record.origin(active.Stamp)
		window.ResetAt = now.Add(time.Hour)
		quotaApply(t, b, window, false)
		window.Origin = repeat.Record.origin(repeat.Stamp)
		window.ResetAt = now.Add(32 * 24 * time.Hour)
		quotaApply(t, b, window, false)
		window.ResetAt = now.Add(time.Hour)
		corrected := quotaApply(t, b, window, true)
		require.Equal(t, window.ResetAt.UnixMilli(), corrected.Record.NextCheckAt)
	})
	a, b, now, advance := quotaReplicas(t)
	ctx := t.Context()
	anchor := *now
	fail := quotaDispatch(a)
	fail.RuleMinimum, fail.NotBefore = 12*time.Minute, anchor.Add(11*time.Minute)
	active := quotaApply(t, a, fail, true)
	window := fail
	window.Op, window.Origin = quotaWindow, active.Record.origin(active.Stamp)
	window.ResetAt = anchor.Add(2 * time.Minute)
	short := quotaApply(t, b, window, true)
	nextWithShortResetAndRule := time.UnixMilli(short.Record.NextCheckAt).UTC()
	require.Equal(t, anchor.Add(12*time.Minute), nextWithShortResetAndRule)
	advance(time.Minute)
	fail.NotBefore = anchor.Add(15 * time.Minute)
	stronger := quotaApply(t, b, fail, true)
	require.Equal(t, anchor.Add(15*time.Minute).UnixMilli(), stronger.Record.NextCheckAt)
	require.Equal(t, anchor.Add(12*time.Minute).UnixMilli(), stronger.Record.RuleUntil)
	window.ResetAt = anchor.Add(9 * 24 * time.Hour)
	long := quotaApply(t, a, window, true)
	nextWithLongReset := time.UnixMilli(long.Record.NextCheckAt).UTC()
	require.Equal(t, anchor.Add(9*24*time.Hour), nextWithLongReset)
	window.ResetAt = anchor.Add(time.Hour)
	quotaApply(t, b, window, false)
	advance(nextWithLongReset.Sub(*now))
	claim := fail
	claim.Origin, claim.Op, claim.Quality, claim.Lease = long.Record.origin(long.Stamp), quotaClaim, "route", time.Minute
	for _, quality := range []string{"*", "route"} {
		key := fail.Key
		key.Quality = quality
		gen, err := a.Throttle(ctx, key, StateOPEN, time.Hour)
		require.NoError(t, err)
		quotaApply(t, b, claim, false)
		_, err = a.MarkReady(ctx, key, gen, time.Minute)
		require.NoError(t, err)
	}
	owner := quotaApply(t, b, claim, true)
	_, err := a.Throttle(ctx, fail.Key, StateOPEN, 24*time.Hour)
	require.NoError(t, err)
	finish := fail
	finish.Op, finish.Origin = quotaCompleted, owner.leaseOrigin()
	quotaApply(t, b, finish, true)
	require.Equal(t, "OPEN", a.client.HGet(ctx, healthRecordPrefix+fail.Key.String(), "state").Val())
	quotaApply(t, a, window, false)
}
