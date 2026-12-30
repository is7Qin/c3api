// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestCacheProjectionRing(t *testing.T) {
	t.Run("vectors", func(t *testing.T) {
		require.Equal(t, uint64(0xa430d84680aabd0b), CacheAffinityHash("hello"))
		require.Equal(t, uint64(0x3115cd8b7cbea3a7), cacheDomainNodeHash("private:7", 0))
		require.Equal(t, uint64(0xc54073ca086f10b8), cacheDomainNodeHash("private:7", 31))
		require.Equal(t, uint64(0x0bab262894ca98d3), cacheDomainNodeHash("private:1585", 31))
	})
	for _, ids := range [][2]int64{{1, 4}, {8, 12}, {98, 102}} {
		t.Run(privateCacheDomain(ids[0]), func(t *testing.T) {
			var domains []string
			for id := ids[0]; id <= ids[1]; id++ {
				domains = append(domains, privateCacheDomain(id))
			}
			ring := mustCacheDomainRing(t, domains)
			arcs := make(map[string]uint64)
			segments := make(map[string]int)
			prev := ring.Nodes[len(ring.Nodes)-1]
			for _, node := range ring.Nodes {
				// Each node owns (prev, node], including the unsigned wrap.
				arcs[node.Domain] += node.Hash - prev.Hash
				if prev.Domain != node.Domain {
					segments[node.Domain]++
				}
				prev = node
			}
			for i, domain := range domains {
				share := float64(arcs[domain]) * float64(len(domains)) / (1 << 64)
				t.Logf("%s: %.4fx mean in %d segments", domain, share, segments[domain])
				require.GreaterOrEqual(t, segments[domain], 8)
				require.GreaterOrEqual(t, share, 0.45)
				require.LessOrEqual(t, share, 1.75)
				// All possible ownership changes are covered by these endpoints.
				smaller := mustCacheDomainRing(t, append(domains[:i:i], domains[i+1:]...))
				for _, endpoints := range [][]CacheDomainNode{ring.Nodes, smaller.Nodes} {
					for _, node := range endpoints {
						before, _ := smaller.Lookup(node.Hash)
						after, _ := ring.Lookup(node.Hash)
						if before != after {
							require.Equal(t, domain, after)
						}
					}
				}
			}
		})
	}
}

// Use the production assembler, but specify the lane membership and ordering
// directly so changes to the quality thresholds cannot weaken these cases.
func projectionFacts(names []string) []compilerCandidateFacts {
	facts := make([]compilerCandidateFacts, len(names))
	for i, name := range names {
		acc := domain.Account{ID: int64(i + 1)}
		if name != "" {
			acc.CacheDomain = &name
		}
		facts[i].accountID = acc.ID
		facts[i].static = newSnapshotStatic(acc, nil, nil, directEgress(), nil)
	}
	return facts
}

func projectionDecision(tb testing.TB, sess *ringInterner, facts []compilerCandidateFacts, primary, explore, fallback, degraded []int64) *RouteDecision {
	tb.Helper()
	weights := make(map[int64]int, len(explore))
	cumulative := make([]uint64, len(explore))
	for i, id := range explore {
		weights[id] = 1
		cumulative[i] = uint64(i + 1)
	}
	d, err := assembleRouteDecision(facts, routeKey{}, RouteRef{}, primary, degraded, explore, fallback, weights, cumulative, uint64(len(explore)), 0, sess)
	require.NoError(tb, err)
	return d
}

func TestCacheProjectionLookup(t *testing.T) {
	names := []string{"a", "b", "c", "d", "e"}
	sess := newRingInterner()
	for mask := 1; mask < 1<<len(names); mask++ {
		var primary, degraded []int64
		var serving []string
		for i, name := range names {
			id := int64(i + 1)
			if mask&(1<<i) != 0 {
				primary = append(primary, id)
				serving = append(serving, name)
			} else {
				degraded = append(degraded, id)
			}
		}
		d := projectionDecision(t, sess, projectionFacts(names), primary, nil, nil, degraded)
		restricted := mustCacheDomainRing(t, serving)
		check := func(hash uint64) {
			// Keep this linear oracle independent of the production lower bound.
			want := restricted.Nodes[0].Domain
			for _, node := range restricted.Nodes {
				if node.Hash >= hash {
					want = node.Domain
					break
				}
			}
			idx, ok := d.preferredDomain(hash)
			if !ok || idx < 0 || idx >= len(names) || want != names[idx] {
				t.Fatalf("serving %v hash %x: want %q, got index %d (%v)", serving, hash, want, idx, ok)
			}
		}
		check(0)
		check(^uint64(0))
		for _, node := range d.CacheDomainRing.Nodes {
			check(node.Hash - 1)
			check(node.Hash)
			check(node.Hash + 1)
		}
	}

	// a crosses lanes, c has no serving candidate. Rank and cold fallback
	// both visit b, a, b; cold Ordered positions instead visit b, b, a.
	names = []string{"b", "b", "a", "a", "c", "a"}
	p := projectionDecision(t, sess, projectionFacts(names), []int64{2, 3, 1}, []int64{4}, []int64{4}, []int64{5, 6})
	e := projectionDecision(t, sess, projectionFacts(names), nil, []int64{1, 2, 3}, []int64{2, 3, 1}, []int64{4, 5, 6})
	onlyD := projectionDecision(t, sess, projectionFacts(names), nil, nil, nil, []int64{1, 2, 3, 4, 5, 6})
	view := &DecisionView{routes: map[RouteRef]*RouteDecision{{GroupID: 1}: p, {GroupID: 2}: e}}
	require.Equal(t, baseCanonicalBytesOracle(view), decisionViewBytes(view))
	_, ok := onlyD.preferredDomain(0)
	require.False(t, ok)
	require.Equal(t, -1, onlyD.firstInDomain(0))
	for _, d := range []*RouteDecision{p, e, cloneRouteDecision(p), cloneRouteDecision(e)} {
		require.Equal(t, 1, d.firstInDomain(0))
		require.Equal(t, -1, d.nextInDomain(1))
		require.Equal(t, 0, d.firstInDomain(1))
		require.Equal(t, 2, d.nextInDomain(0))
		require.Equal(t, -1, d.nextInDomain(2))
		require.Equal(t, -1, d.firstInDomain(2))
		require.Equal(t, -1, d.servingDomain(3))
		require.Equal(t, 0, d.servingDomain(1))
		require.Equal(t, 1, d.servingDomain(2))
		if len(d.Primary) == 0 {
			require.Equal(t, 1, d.exploreDomain(1))
			require.Equal(t, 0, d.exploreDomain(2))
		}
		restricted := mustCacheDomainRing(t, []string{"a", "b"})
		for _, node := range d.CacheDomainRing.Nodes {
			want, _ := restricted.Lookup(node.Hash)
			idx, ok := d.preferredDomain(node.Hash)
			require.True(t, ok)
			require.Equal(t, want, d.CacheDomainRing.Domains[idx])
		}
	}
	clone := cloneRouteDecision(e)
	require.Nil(t, clone.affinity)
	clone.Explore.Fallback[0], clone.Explore.Fallback[1] = clone.Explore.Fallback[1], clone.Explore.Fallback[0]
	require.Equal(t, 0, clone.firstInDomain(0))
	require.Equal(t, 1, e.firstInDomain(0))
	hand := &RouteDecision{Primary: ccPrimary(5), CacheDomainRing: p.CacheDomainRing, CacheDomainAccounts: p.CacheDomainAccounts}
	idx, ok := hand.preferredDomain(0)
	require.True(t, ok)
	require.Equal(t, 2, idx)
	require.Equal(t, 0, hand.firstInDomain(idx))
	// A by-value copy can retain the old index when it loses validation.
	changed := *p
	changed.validated = false
	changed.Primary, changed.Degraded = hand.Primary, ccDegraded(1, 2, 3, 6)
	require.NoError(t, validateRouteDecision(&changed))
	idx, ok = changed.preferredDomain(0)
	require.True(t, ok)
	require.Equal(t, 2, idx)
	require.Equal(t, 0, changed.firstInDomain(idx))
	require.Equal(t, -1, changed.nextInDomain(0))
	require.Equal(t, idx, changed.servingDomain(0))
	hand.CacheDomainAccounts = nil
	_, ok = hand.preferredDomain(0)
	require.False(t, ok)

	// The hand-built contract permits a partial fallback. Its missing rank
	// can still be sampled from Ordered, so the domain remains eligible.
	clone.Explore.Fallback = []uint16{0, 1}
	require.NoError(t, validateRouteDecision(clone))
	idx, ok = clone.preferredDomain(CacheAffinityHashForDomain(t, clone.CacheDomainRing, "a"))
	require.True(t, ok)
	require.Equal(t, 0, idx)
	require.Equal(t, -1, clone.firstInDomain(idx))
	require.Equal(t, idx, clone.exploreDomain(2))
	// The compiler, unlike a hand-built decision, always emits a full tail.
	_, err := compileAffinityProjection(clone)
	require.ErrorIs(t, err, ErrInvalidRouteDecision)
	clone = cloneRouteDecision(p)
	clone.CacheDomainAccounts = nil
	_, err = compileAffinityProjection(clone)
	require.ErrorIs(t, err, ErrInvalidRouteDecision)

	hash := CacheAffinityHashForDomain(t, e.CacheDomainRing, "b")
	require.Zero(t, testing.AllocsPerRun(100, func() {
		domain, ok := e.preferredDomain(hash)
		next := e.nextInDomain(e.firstInDomain(domain))
		if !ok || next != 2 || e.servingDomain(next) != e.exploreDomain(0) {
			t.Fatal("cold domain chain changed")
		}
	}))
}

func projectionBytes(d *RouteDecision) int {
	p := d.affinity
	return int(unsafe.Sizeof(*p)) + cap(p.first)*int(unsafe.Sizeof(p.first[0])) +
		cap(p.next)*int(unsafe.Sizeof(p.next[0])) + cap(p.domains)*int(unsafe.Sizeof(p.domains[0])) +
		cap(p.after)*int(unsafe.Sizeof(p.after[0])) + cap(p.words)*int(unsafe.Sizeof(p.words[0]))
}

// Rotate rank over a fixed static domain set. With no omissions all 12 routes
// have the same S; otherwise all 12 have distinct serving subsets.
func projectionBatch(tb testing.TB, facts []compilerCandidateFacts, omitted int) []*RouteDecision {
	tb.Helper()
	sess := newRingInterner()
	batch := make([]*RouteDecision, 12)
	ids := make([]int64, len(facts))
	for i := range batch {
		for j := range ids {
			ids[j] = int64((i+j)%len(ids) + 1)
		}
		batch[i] = projectionDecision(tb, sess, facts, ids[omitted:], nil, nil, ids[:omitted])
	}
	return batch
}

func TestCacheProjectionMemory(t *testing.T) {
	const n = 5000
	facts := projectionFacts(make([]string, n)) // all private, so D=N
	base := &DecisionView{routes: make(map[RouteRef]*RouteDecision)}
	for _, omitted := range []int{0, 1} {
		for i, d := range projectionBatch(t, facts, omitted) {
			base.routes[RouteRef{GroupID: int64(i)}] = d
			require.NotNil(t, d.affinity)
			require.LessOrEqual(t, projectionBytes(d), 256+24*n)
			if omitted == 1 {
				id := privateCacheDomain(int64(i + 1))
				idx, ok := d.preferredDomain(CacheAffinityHashForDomain(t, d.CacheDomainRing, id))
				require.True(t, ok)
				require.NotEqual(t, id, d.CacheDomainRing.Domains[idx])
			}
			for pos := range d.Primary {
				idx := d.servingDomain(pos)
				if idx < 0 || d.CacheDomainRing.Domains[idx] != privateCacheDomain(d.Primary[pos].AccountID) || d.firstInDomain(idx) != pos {
					t.Fatalf("route %d rank %d points to the wrong account", i, pos)
				}
			}
		}
		require.Equal(t, 1, rpmUniqueNodesBackings(base))
	}
	old := base.routes[RouteRef{}]
	scoped := newRingInterner()
	scoped.seedFromView(base)
	degraded := compiledAccountIDs(old.Primary)
	one := projectionDecision(t, scoped, facts, []int64{1}, nil, nil, degraded)
	rebuilt := projectionDecision(t, newRingInterner(), facts, []int64{1}, nil, nil, degraded)
	require.Same(t, &old.CacheDomainRing.Nodes[0], &one.CacheDomainRing.Nodes[0])
	require.NotSame(t, &one.CacheDomainRing.Nodes[0], &rebuilt.CacheDomainRing.Nodes[0])
	require.Equal(t, one.affinity, rebuilt.affinity)
	for _, node := range old.CacheDomainRing.Nodes {
		if idx, ok := one.preferredDomain(node.Hash); !ok || idx != 0 {
			t.Fatalf("sparse ring at %x: want private:1, got index %d (%v)", node.Hash, idx, ok)
		}
	}
	require.Equal(t, -1, old.firstInDomain(0))
	t.Logf("5000×12, %d bytes/route (sparse %d), one shared ring", projectionBytes(old), projectionBytes(one))
}

func BenchmarkCacheProjection(b *testing.B) {
	const n = 5000
	facts := projectionFacts(make([]string, n))
	for _, tc := range []struct {
		name    string
		omitted int
	}{{"reordered", 0}, {"distinct", 1}, {"sparse", n - 1}} {
		b.Run(tc.name, func(b *testing.B) {
			batch := projectionBatch(b, facts, tc.omitted)
			b.ReportAllocs()
			var h uint64
			for b.Loop() {
				h += 0x9e3779b97f4a7c15
				d := batch[h%uint64(len(batch))]
				idx, ok := d.preferredDomain(h)
				if !ok || d.firstInDomain(idx) < 0 {
					b.Fatal("missing serving domain")
				}
			}
			b.ReportMetric(float64(projectionBytes(batch[0])), "bytes/route")
		})
	}
}
