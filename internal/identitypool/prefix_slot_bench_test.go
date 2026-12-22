// SPDX-License-Identifier: AGPL-3.0-or-later
package identitypool

import (
	"fmt"
	"testing"
)

// Only this helper changes for the BASE run (return p.Claim()).
func benchPrefixClaim(p *Pool, h uint64) *Session {
	if s := p.TryClaimSlot(h); s != nil {
		return s
	}
	return p.Claim()
}

func BenchmarkChatCacheSlot(b *testing.B) {
	for _, k := range []int{64, 1024} {
		for _, h := range []uint64{1, uint64(k - 1)} {
			b.Run(fmt.Sprintf("K%d/idle/slot%d", k, h), func(b *testing.B) {
				p := newTestPool(k, Policy{})
				b.ReportAllocs()
				for b.Loop() {
					s := benchPrefixClaim(p, h)
					if s == nil {
						b.Fatal("idle claim failed")
					}
					s.Release()
				}
			})
			b.Run(fmt.Sprintf("K%d/held/slot%d", k, h), func(b *testing.B) {
				p := newTestPool(k, Policy{})
				held := make([]*Session, k)
				b.ReportAllocs()
				for b.Loop() {
					p.cursor.Store(0) // same initial rotation on every fill
					for i := range held {
						held[i] = benchPrefixClaim(p, h)
						if held[i] == nil {
							b.Fatalf("pool exhausted after %d claims", i)
						}
					}
					for _, s := range held {
						s.Release()
					}
				}
				b.ReportMetric(float64(b.Elapsed())/float64(b.N*k), "ns/claim")
			})
		}
	}
}
