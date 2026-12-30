// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"testing"
	"time"

	"github.com/is7qin/c3api/internal/domain"
)

// BenchmarkWindowedQualityProvider5000 pins the provider refresh latency at
// the 5000-candidate budget scale (fake settled source: no PG in this unit).
// Refresh advances M every call (Q1+Q2 fetch + full merge); Cached reuses one
// M (live merge only). Budget: PG ≤1/min/instance is structural (M-keyed
// cache, counted in TestWindowedQualityProvider); the real PG p99 is pinned
// by TestRoutingQualityWindowP99PG in the repository package.
func BenchmarkWindowedQualityProvider5000(b *testing.B) {
	const ncand, nhot = 5000, 400
	var rc domain.RouteClassIDVal
	rc[0] = 0xA1
	cur := make([]WindowSettledCurrent, 0, ncand)
	base := make(map[CandidateQualityKey]WindowSettledBaseline, nhot)
	liveRows := make([]WindowLiveRow, 0, ncand)
	for i := range ncand {
		var fp domain.CandidateFingerprintVal
		fp[0] = byte(i)
		fp[1] = byte(i >> 8)
		fp[2] = 0xC3
		k := CandidateQualityKey{RouteClassID: rc, Fingerprint: fp}
		cur = append(cur, WindowSettledCurrent{Key: k, Attempts: 30, Successes: 21, TTFTN: 20})
		if i < nhot {
			base[k] = WindowSettledBaseline{Key: k, Attempts: 60, Successes: 55}
		}
		liveRows = append(liveRows, WindowLiveRow{
			Minute:          benchMinute.Unix(),
			IdentityVersion: int16(domain.RoutingIdentityVersion),
			RouteClassID:    rc, Fingerprint: fp,
			Attempts: 5, Successes: 4, TTFTCount: 4,
		})
	}
	settled := &fakeSettledSource{cur: cur, base: base}
	live := &fakeLiveSource{rows: liveRows}

	b.Run("Refresh", func(b *testing.B) {
		provider := NewWindowedQualitySource(settled, live)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			wq := provider(benchMinute.Add(time.Duration(i) * time.Minute))
			if len(wq.Current) != ncand {
				b.Fatalf("current rows = %d, want %d", len(wq.Current), ncand)
			}
		}
	})
	b.Run("Cached", func(b *testing.B) {
		provider := NewWindowedQualitySource(settled, live)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			wq := provider(benchMinute)
			if len(wq.Current) != ncand {
				b.Fatalf("current rows = %d, want %d", len(wq.Current), ncand)
			}
		}
	})
}

// Both cases include the provider's normal Current map. Warm all 12 grids;
// three samples per grid require the newest ten for each of the 5000 keys.
func BenchmarkQualitySupport5000(b *testing.B) {
	rows := supportRows(5000, 3)
	for _, tc := range []struct {
		name string
		step time.Duration
	}{{"Grid", 5 * time.Minute}, {"Cached", 0}} {
		b.Run(tc.name, func(b *testing.B) {
			fire := NewWindowedQualitySource(&fakeSettledSource{cur: rows}, nil)
			m := benchMinute
			for range 12 {
				m = m.Add(5 * time.Minute)
				fire(m)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				m = m.Add(tc.step)
				if n := len(fire(m).Support); n != len(rows) {
					b.Fatalf("support rows = %d, want %d", n, len(rows))
				}
			}
		})
	}
}

var benchMinute = time.Date(2026, time.August, 29, 12, 0, 0, 0, time.UTC)
