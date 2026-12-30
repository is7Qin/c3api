// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"math"
	"slices"
	"time"
)

const maxQualitySupportRows = 65536

// Only the compile lane mutates history. A published projection is never reused as scratch.
type qualitySupport struct {
	grids []qualitySupportGrid // oldest first
	rows  int
	ready map[CandidateQualityKey]CandidateQualityInput
}

type qualitySupportGrid struct {
	start time.Time
	rows  []WindowSettledCurrent
}

// update runs once per new UTC minute, after the provider's rollback check.
// Aligned, whole windows with starts in the last hour imply at most 12 grids.
func (h *qualitySupport) update(m time.Time, rows []WindowSettledCurrent) {
	if !m.Equal(m.Truncate(CurrentWindowLen)) {
		rows = nil
	}
	if len(rows) > maxQualitySupportRows {
		*h = qualitySupport{}
		return
	}
	cutoff := m.Add(-time.Hour)
	changed := false
	for len(h.grids) > 0 && (h.grids[0].start.Before(cutoff) || h.rows+len(rows) > maxQualitySupportRows) {
		h.rows -= len(h.grids[0].rows)
		h.grids[0] = qualitySupportGrid{}
		h.grids = h.grids[1:]
		changed = true
	}
	if len(rows) > 0 {
		h.grids = append(h.grids, qualitySupportGrid{start: m.Add(-CurrentWindowLen), rows: slices.Clone(rows)})
		h.rows += len(rows)
		changed = true
	}
	if changed {
		h.ready = h.project()
	}
}

func (h *qualitySupport) project() map[CandidateQualityKey]CandidateQualityInput {
	if len(h.grids) == 0 {
		return nil
	}
	last := len(h.grids) - 1
	sums := make(map[CandidateQualityKey]CandidateQualityInput, len(h.grids[last].rows))
	ready := 0
	for i := last; i >= 0; i-- {
		for _, row := range h.grids[i].rows {
			q := sums[row.Key]
			if supportComplete(q.Counts) || !addSupportRow(&q, row) {
				continue
			}
			sums[row.Key] = q
			if supportComplete(q.Counts) {
				ready++
			}
		}
	}
	if ready == 0 {
		return nil
	}
	if ready == len(sums) {
		return sums
	}
	// Keep only the qualifying keys, not a mostly-empty accumulator's backing store.
	out := make(map[CandidateQualityKey]CandidateQualityInput, ready)
	for k, q := range sums {
		if supportComplete(q.Counts) {
			out[k] = q
		}
	}
	return out
}

func supportComplete(c Counts) bool { return c.Attempts >= 30 && c.TTFTCount >= 30 }

func addSupportRow(q *CandidateQualityInput, r WindowSettledCurrent) bool {
	// The recorder samples TTFT only on success. Check the full ordering before narrowing to int.
	if r.Attempts <= 0 || r.Attempts > math.MaxInt || r.Successes > r.Attempts || r.TTFTN > r.Successes || r.TTFTN < 0 {
		return false
	}
	c := r.counts()
	// Each log and square loses <1 Q32 unit per sample. At fixed log sum,
	// equal samples minimize the squares; packing at maxLog then one remainder maximizes them.
	n, maxLog := float64(r.TTFTN), math.Log(math.MaxInt64)
	slack := n / windowQ32Scale
	upper := min(c.SumLog+slack, n*maxLog)
	full := math.Trunc(upper / maxLog)
	rem := upper - full*maxLog
	if c.SumLog > n*maxLog || c.SumLog*c.SumLog > n*(c.SumSq+slack) || c.SumSq > full*maxLog*maxLog+rem*rem {
		return false
	}
	counts, err := q.Counts.Add(c)
	if err != nil || !fitsSupportTokens(q.InputTokens, r.InputTokens) || !fitsSupportTokens(q.OutputTokens, r.OutputTokens) ||
		!fitsSupportTokens(q.CacheReadTokens, r.CacheReadTokens) || !fitsSupportTokens(q.CacheCreateTokens, r.CacheCreateTokens) {
		return false
	}
	in, cached := q.InputTokens+r.InputTokens, q.CacheReadTokens+r.CacheReadTokens
	if !fitsSupportTokens(in, cached) { // purchase-cost denominator
		return false
	}
	q.Counts = counts
	q.InputTokens, q.CacheReadTokens = in, cached
	q.OutputTokens += r.OutputTokens
	q.CacheCreateTokens += r.CacheCreateTokens
	return true
}

func fitsSupportTokens(a, b int64) bool { return b >= 0 && a <= math.MaxInt64-b }
