// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"maps"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func anchorSample(n, successes int, ms float64) CandidateQualityInput {
	log, samples := math.Log(ms), float64(successes)
	return CandidateQualityInput{Counts: Counts{Attempts: n, Successes: successes, TTFTCount: successes,
		SumLog: log * samples, SumSq: log * log * samples}, InputTokens: 100}
}

func anchorRoute(t *testing.T, size int, current, support map[int64]CandidateQualityInput) *RouteDecision {
	t.Helper()
	tpl := tplWith(domain.FormatOpenAIChat, []string{"m"})
	accounts := make([]*domain.Account, size)
	for i := range accounts {
		accounts[i] = accWithEnabled(int64(i+1), tpl, true, 10000)
	}
	s := newTestSchedulerStatic(t, accounts)
	w := WindowedQuality{
		Current:         buildQuality(10, domain.FormatOpenAIChat, "m", current, accounts),
		Support:         buildQuality(10, domain.FormatOpenAIChat, "m", support, accounts),
		SettledBoundary: time.Date(2026, time.August, 1, 12, 0, 0, 0, time.UTC),
	}
	before := maps.Clone(w.Current)
	wireSources(s, nil, map[string]domain.ResolvedPrices{"m": {InputPerM: new(int64(1000)), CacheReadPerM: new(int64(50))}})
	s.sources.Quality = func(time.Time) WindowedQuality { return w }
	s.compileOnce()
	require.Equal(t, before, w.Current, "the lane sample must not overwrite incident evidence")
	d := s.View().decision.routes[RouteRefFor(10, string(domain.FormatOpenAIChat), "m")]
	require.NotNil(t, d)
	return d
}

func TestQualityAnchorCurrent(t *testing.T) {
	current := map[int64]CandidateQualityInput{1: anchorSample(100, 95, 100), 2: anchorSample(100, 99, 500)}
	// A perfect history would raise the success anchor past #1's UCB and promote #2.
	d := anchorRoute(t, 3, current, map[int64]CandidateQualityInput{3: anchorSample(300, 300, 1000)})
	require.Equal(t, []int64{1}, compiledAccountIDs(d.Primary))
	require.Equal(t, []int64{2, 3}, compiledAccountIDs(d.Degraded))
	require.Empty(t, d.Explore.Ordered)

	// A very fast historical sample may join P, never replace #2's current
	// sample or set the TTFT anchor.
	d = anchorRoute(t, 3, current, map[int64]CandidateQualityInput{2: anchorSample(300, 300, 1), 3: anchorSample(30, 30, 1)})
	require.Equal(t, []int64{1, 3}, compiledAccountIDs(d.Primary))
	require.Equal(t, []int64{2}, compiledAccountIDs(d.Degraded))
}

func TestQualityAnchorSparse(t *testing.T) {
	unknown := anchorSample(30, 30, 100)
	unknown.InputTokens = 0
	d := anchorRoute(t, 2, map[int64]CandidateQualityInput{2: unknown}, map[int64]CandidateQualityInput{1: anchorSample(30, 30, 500)})
	require.Equal(t, []int64{1}, compiledAccountIDs(d.Primary), "no priced current anchors: use support")
	require.Equal(t, []int64{2}, compiledAccountIDs(d.Explore.Ordered))
	for _, source := range []string{"support", "current"} {
		t.Run(source, func(t *testing.T) {
			current := map[int64]CandidateQualityInput{1: anchorSample(30, 30, 500)}
			support := map[int64]CandidateQualityInput{2: unknown}
			if source == "current" {
				current[2], support[2] = unknown, anchorSample(30, 30, 100)
			}
			d := anchorRoute(t, 2, current, support)
			require.Equal(t, []int64{1}, compiledAccountIDs(d.Primary))
			require.Equal(t, []int64{2}, compiledAccountIDs(d.Explore.Ordered))
			require.Empty(t, d.Degraded)
		})
	}
}

func TestQualityAnchorSupportOnly(t *testing.T) {
	slow, fast := anchorSample(30, 30, 500), anchorSample(30, 30, 100)
	support := map[int64]CandidateQualityInput{1: slow, 2: fast, 3: fast}
	d := anchorRoute(t, 3, nil, support)
	require.Equal(t, []int64{2, 3}, compiledAccountIDs(d.Primary))
	require.Equal(t, []int64{1}, compiledAccountIDs(d.Degraded))

	// #3 uses only its cheap support sample, not the overlapping costly current window.
	cheap := fast
	cheap.InputTokens, cheap.CacheReadTokens = 0, 100
	support[3] = cheap
	thin := anchorSample(40, 40, 1000)
	thin.Counts.TTFTCount = 0
	thin.Counts.SumLog, thin.Counts.SumSq = 0, 0
	thin.InputTokens = math.MaxInt64
	d = anchorRoute(t, 3, map[int64]CandidateQualityInput{3: thin}, support)
	require.Equal(t, []int64{3, 2}, compiledAccountIDs(d.Primary))
}

func TestQualityAnchorCostInputBounds(t *testing.T) {
	wide := anchorSample(30, 30, 100)
	wide.InputTokens, wide.CacheReadTokens = math.MaxInt64, 1
	bad := anchorSample(30, 30, 100)
	bad.CacheReadTokens = -1
	// Current purchase arithmetic uses the full unsigned denominator. The
	// settled support projection, in contrast, must fit its signed sums.
	d := anchorRoute(t, 3, map[int64]CandidateQualityInput{1: wide}, map[int64]CandidateQualityInput{2: wide, 3: bad})
	require.Equal(t, []int64{1}, compiledAccountIDs(d.Primary))
	require.Equal(t, []int64{2, 3}, compiledAccountIDs(d.Explore.Ordered))
}

func TestQualityAnchorRejectsHistoryKeepsCurrentExplore(t *testing.T) {
	good := anchorSample(30, 30, 100)
	unknown := good
	unknown.InputTokens = 0
	invalid := good
	invalid.Counts.SumSq = math.Inf(1)
	d := anchorRoute(t, 4, map[int64]CandidateQualityInput{
		1: anchorSample(2, 1, 100), 2: anchorSample(2, 2, 100), 3: anchorSample(1, 1, 100),
	}, map[int64]CandidateQualityInput{
		1: good, 2: unknown, 3: anchorSample(29, 29, 100), 4: invalid,
	})
	require.Empty(t, d.Primary)
	require.Empty(t, d.Degraded)
	require.Equal(t, 10000, d.Explore.ExploreBP)
	require.Equal(t, map[int64]int{1: 5000, 2: 7500, 3: 6667, 4: 5000}, d.Explore.Weights)
	require.Equal(t, []uint16{1, 2, 3, 0}, d.Explore.Fallback)

	// Invalid evidence is local to its candidate, not an all-route fallback.
	d = anchorRoute(t, 2, map[int64]CandidateQualityInput{1: good}, map[int64]CandidateQualityInput{2: invalid})
	require.Equal(t, []int64{1}, compiledAccountIDs(d.Primary))
	require.Equal(t, []int64{2}, compiledAccountIDs(d.Explore.Ordered))
}
