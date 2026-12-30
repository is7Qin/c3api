// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func supportRow(k CandidateQualityKey, n int64) WindowSettledCurrent {
	return WindowSettledCurrent{
		Key: k, Attempts: n, Successes: n, TTFTN: n,
		SumLogQ32: q32(2) * n, SumSqQ32: q32(4) * n,
		InputTokens: 10 * n, OutputTokens: 2 * n, CacheReadTokens: 3 * n, CacheCreateTokens: n,
	}
}

func supportRows(size int, n int64) []WindowSettledCurrent {
	rows := make([]WindowSettledCurrent, size)
	for i := range rows {
		k := providerKey(7, byte(i))
		k.Fingerprint[1], k.Fingerprint[2] = byte(i>>8), byte(i>>16)
		rows[i] = supportRow(k, n)
	}
	return rows
}

func TestQualitySupportGrid(t *testing.T) {
	k := providerKey(1, 1)
	pg := &fakeSettledSource{
		cur:  []WindowSettledCurrent{{}},
		base: map[CandidateQualityKey]WindowSettledBaseline{k: {Key: k, Attempts: 90, Successes: 60}},
	}
	live := &fakeLiveSource{rows: []WindowLiveRow{{
		IdentityVersion: int16(domain.RoutingIdentityVersion), RouteClassID: k.RouteClassID, Fingerprint: k.Fingerprint,
		Attempts: 32, Successes: 32, TTFTCount: 32,
	}}}
	fire := NewWindowedQualitySource(pg, live)
	start := providerFixed.In(time.FixedZone("off-grid", 62*60))
	var got WindowedQuality
	for i := 0; i <= 15; i++ {
		now := start.Add(time.Duration(i) * time.Minute)
		live.rows[0].Minute = now.Truncate(time.Minute).Unix()
		pg.cur[0] = supportRow(k, 40) // reused backing; overlapping windows must not enter history
		if i%5 == 0 {
			pg.cur[0] = supportRow(k, 8)
			pg.cur[0].InputTokens = int64(i/5 + 1)
		}
		got = fire(now)
		require.Equal(t, got.Support, fire(now.Add(time.Second)).Support)
		if i < 15 {
			require.Empty(t, got.Support, "minute %d", i)
		}
	}
	require.Equal(t, 16, pg.q1Calls)
	require.Equal(t, 16, pg.q2Calls)
	require.Equal(t, 40, got.Current[k].Counts.Attempts)
	require.Equal(t, 90, got.Baseline[k].Attempts)
	require.Equal(t, 32, got.Support[k].Counts.TTFTCount)
	want := CandidateQualityInput{
		Counts:      Counts{Attempts: 32, Successes: 32, TTFTCount: 32, SumLog: 64, SumSq: 128},
		InputTokens: 10, OutputTokens: 64, CacheReadTokens: 96, CacheCreateTokens: 32,
	}
	require.Equal(t, want, got.Support[k])

	pg.cur[0] = supportRow(k, 7)
	pg.cur[0].Attempts = 30 // still needs three older grids for TTFT, not four
	next := fire(start.Add(20 * time.Minute)).Support[k]
	require.Equal(t, Counts{Attempts: 54, Successes: 31, TTFTCount: 31, SumLog: 62, SumSq: 124}, next.Counts)
	require.Equal(t, int64(79), next.InputTokens)
	require.Equal(t, want, got.Support[k], "held projection changed on rebuild")
}

func TestQualitySupportFailure(t *testing.T) {
	k := providerKey(1, 1)
	live := &fakeLiveSource{rows: []WindowLiveRow{{
		Minute: providerFixed.Add(5 * time.Minute).Unix(), IdentityVersion: int16(domain.RoutingIdentityVersion),
		RouteClassID: k.RouteClassID, Fingerprint: k.Fingerprint, Attempts: 35, Successes: 35, TTFTCount: 35,
	}}}
	require.Nil(t, NewWindowedQualitySource(nil, live)(providerFixed.Add(5*time.Minute)).Support)
	for _, stage := range []string{"current", "baseline"} {
		t.Run(stage, func(t *testing.T) {
			pg := &fakeSettledSource{cur: []WindowSettledCurrent{supportRow(k, 30)}}
			fire := NewWindowedQualitySource(pg, live)
			held := fire(providerFixed).Support
			failure := &pg.q1Err
			if stage == "baseline" {
				failure = &pg.q2Err
			}
			pg.cur[0] = supportRow(k, 80)
			*failure = context.DeadlineExceeded
			bad := fire(providerFixed.Add(5 * time.Minute))
			require.Nil(t, bad.Support)
			require.Empty(t, bad.Baseline)
			require.Equal(t, 35, bad.Current[k].Counts.Attempts)
			*failure = nil
			require.Nil(t, fire(providerFixed.Add(5*time.Minute+time.Second)).Support)
			require.Equal(t, 2, pg.q1Calls)
			require.Equal(t, 30, fire(providerFixed.Add(7 * time.Minute)).Support[k].Counts.Attempts)

			// Rewind on a failed read, even though the retained grid is still in the past.
			*failure = context.DeadlineExceeded
			require.Nil(t, fire(providerFixed.Add(6*time.Minute)).Support)
			*failure = nil
			require.Empty(t, fire(providerFixed.Add(7*time.Minute)).Support)
			require.Equal(t, 30, held[k].Counts.Attempts)
		})
	}
}

func TestQualitySupportInstances(t *testing.T) {
	k := providerKey(1, 1)
	pg := &fakeSettledSource{cur: []WindowSettledCurrent{supportRow(k, 29)}}
	a, b := NewWindowedQualitySource(pg, nil), NewWindowedQualitySource(pg, nil)
	require.Empty(t, a(providerFixed).Support)
	pg.cur[0] = supportRow(k, 30) // late commit between two instances' reads
	require.Equal(t, 30, b(providerFixed).Support[k].Counts.Attempts)
	require.Empty(t, a(providerFixed.Add(time.Second)).Support)
	require.Empty(t, a(providerFixed.Add(time.Minute)).Support)
	require.Empty(t, NewWindowedQualitySource(pg, nil)(providerFixed.Add(time.Minute)).Support)

	pg.cur = []WindowSettledCurrent{supportRow(providerKey(1, 2), 1), supportRow(providerKey(2, 1), 1)}
	require.Empty(t, a(providerFixed.Add(10*time.Minute)).Support, "route/fingerprint isolation")
	pg.cur = nil
	require.Empty(t, a(providerFixed.Add(55*time.Minute)).Support)
	require.Equal(t, 30, b(providerFixed.Add(55 * time.Minute)).Support[k].Counts.Attempts)
	require.Empty(t, b(providerFixed.Add(56*time.Minute)).Support, "expiry is by start, even off grid")
	pg.cur = []WindowSettledCurrent{supportRow(k, 30)}
	require.Equal(t, a(providerFixed.Add(time.Hour)).Support, b(providerFixed.Add(time.Hour)).Support)
}

func TestQualitySupportBounds(t *testing.T) {
	k := providerKey(1, 1)
	pg := &fakeSettledSource{cur: []WindowSettledCurrent{supportRow(k, 8)}}
	fire := NewWindowedQualitySource(pg, nil)
	fire(providerFixed)
	pg.cur[0] = supportRow(k, 2)
	for i := 1; i < 11; i++ {
		require.Empty(t, fire(providerFixed.Add(time.Duration(i)*5*time.Minute)).Support)
	}
	require.Equal(t, 30, fire(providerFixed.Add(55 * time.Minute)).Support[k].Counts.TTFTCount)
	require.Empty(t, fire(providerFixed.Add(time.Hour)).Support, "13th grid must evict the first")
	pg.cur[0] = supportRow(k, 29)
	require.Empty(t, fire(providerFixed.Add(2*time.Hour)).Support, "long gap must not be backfilled")

	fire = NewWindowedQualitySource(pg, nil)
	pg.cur = []WindowSettledCurrent{supportRow(k, 30), supportRow(providerKey(1, 2), 30)}
	fire(providerFixed)
	rows := supportRows(65537, 1)
	rows[0] = supportRow(rows[0].Key, 30)
	pg.cur = rows[:65534]
	require.Len(t, fire(providerFixed.Add(5*time.Minute)).Support, 3, "exact combined cap")
	pg.cur = rows[65534:65535]
	got := fire(providerFixed.Add(10 * time.Minute))
	require.Len(t, got.Support, 1, "evict the entire oldest grid, not just one row")
	require.Contains(t, got.Support, rows[0].Key)
	pg.cur = rows
	rows[65536] = supportRow(rows[65536].Key, 30)
	require.Empty(t, fire(providerFixed.Add(15*time.Minute)).Support, "oversize clears and skips, never truncates")
	pg.cur = rows[1:]
	require.Len(t, fire(providerFixed.Add(20*time.Minute)).Support, 1, "exact single grid cap")
}

func TestQualitySupportAnomalies(t *testing.T) {
	t.Run("TTFT moments", func(t *testing.T) {
		rows := supportRows(4, 30)
		rows[0].SumLogQ32, rows[0].SumSqQ32 = q32(30), 0         // negative variance
		rows[1].SumLogQ32, rows[1].SumSqQ32 = q32(60), q32(2500) // max is ~2174: 43.67² + 16.33²
		// Each measurement is truncated separately. Constant 7 ms gives a slightly
		// negative apparent variance; MaxInt64 exercises the upper boundary.
		for i, ms := range []float64{7, math.MaxInt64} {
			log := math.Log(ms)
			rows[i+2].SumLogQ32, rows[i+2].SumSqQ32 = 30*q32(log), 30*q32(log*log)
		}
		got := NewWindowedQualitySource(&fakeSettledSource{cur: rows}, nil)(providerFixed)
		require.Contains(t, got.Support, rows[2].Key)
		require.Contains(t, got.Support, rows[3].Key)
		require.Equal(t, 2, len(got.Support))
	})

	bad := []func(*WindowSettledCurrent){
		func(r *WindowSettledCurrent) { r.Attempts = math.MaxInt64 },
		func(r *WindowSettledCurrent) { r.Successes++ },
		func(r *WindowSettledCurrent) { r.Successes-- },
		func(r *WindowSettledCurrent) { r.SumLogQ32 = -1 },
		func(r *WindowSettledCurrent) { r.SumSqQ32 = -1 },
		func(r *WindowSettledCurrent) { r.SumLogQ32 = math.MaxInt64 },
		func(r *WindowSettledCurrent) { r.SumSqQ32 = math.MaxInt64 },
		func(r *WindowSettledCurrent) { r.InputTokens = -1 },
		func(r *WindowSettledCurrent) { r.OutputTokens = -1 },
		func(r *WindowSettledCurrent) { r.CacheReadTokens = -1 },
		func(r *WindowSettledCurrent) { r.CacheCreateTokens = -1 },
		func(r *WindowSettledCurrent) { r.InputTokens = math.MaxInt64 },
		func(r *WindowSettledCurrent) { r.OutputTokens = math.MaxInt64 },
		func(r *WindowSettledCurrent) { r.CacheReadTokens = math.MaxInt64 },
		func(r *WindowSettledCurrent) { r.CacheCreateTokens = math.MaxInt64 },
		func(r *WindowSettledCurrent) { r.InputTokens = math.MaxInt64 - 200 }, // combined denominator only
	}
	pg := &fakeSettledSource{cur: supportRows(len(bad)+1, 15)}
	fire := NewWindowedQualitySource(pg, nil)
	fire(providerFixed)
	for i, corrupt := range bad {
		corrupt(&pg.cur[i])
	}
	good := &pg.cur[len(bad)]
	good.InputTokens = math.MaxInt64 - 240 // 150 older input + 90 total cached
	got := fire(providerFixed.Add(5 * time.Minute))
	require.Len(t, got.Support, 1)
	require.Equal(t, int64(math.MaxInt64-90), got.Support[good.Key].InputTokens)
	require.Equal(t, 30, got.Support[good.Key].Counts.TTFTCount)
}
