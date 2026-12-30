// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func BenchmarkQualityWalk5000(b *testing.B) {
	for _, tc := range []struct {
		name         string
		warm, shared bool
	}{
		{"warm", true, false}, {"cold", false, false},
		{"warm-shared", true, true}, {"cold-shared", false, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s, ref := prefixScheduler(b, 5000, tc.warm, false)
			if tc.shared {
				for i, a := range s.Loader().(*memLoader).byGroup[10] {
					a.CacheDomain = new("shared-" + strconv.Itoa(i%250) + ".example")
				}
				require.NoError(b, s.InvalidateAllSync())
				s.compileOnce()
				require.Len(b, s.View().decision.routes[ref].CacheDomainRing.Domains, 250)
			}
			d := s.View().decision.routes[ref]
			require.Equal(b, tc.warm, len(d.Primary) == 5000)
			require.NotNil(b, d.affinity)
			for _, mode := range []string{"plain", "affinity", "reject-12"} {
				b.Run(mode, func(b *testing.B) {
					id := AttemptPlanIdentity{RequestID: "quality-5000"}
					exec := Execution{HasAffinity: mode != "plain", AffinityHash: CacheAffinityHash("session")}
					if mode == "reject-12" {
						for range 12 {
							plan, err := s.NewAttemptPlan(id, ref, exec, Eligibility{})
							require.NoError(b, err)
							sel, _, err := s.ReserveFirst(&plan, &FirstReservation{})
							require.NoError(b, err)
							defer sel.Handle.Release()
						}
					}
					b.ReportAllocs()
					for b.Loop() {
						plan, err := s.NewAttemptPlan(id, ref, exec, Eligibility{})
						if err != nil {
							b.Fatal(err)
						}
						sel, _, err := s.ReserveFirst(&plan, &FirstReservation{})
						if err != nil {
							b.Fatal(err)
						}
						sel.Handle.Release()
					}
				})
			}
		})
	}
}

func TestQualityWalkAllReady(t *testing.T) {
	accounts := prefixAccounts(4, false)
	s := newTestScheduler(t, accounts)
	prefixQuality(s, accounts, map[int64]CandidateQualityInput{
		1: qualityInput(30, 30, 100, 100),
		3: qualityInput(300, 30, 100, 100),
		4: qualityInput(300, 30, 100, 100),
	})
	ref := RouteRefFor(10, string(domain.FormatOpenAIResponses), "m")
	d := s.View().decision.routes[ref]
	require.Equal(t, []int64{1}, compiledAccountIDs(d.Primary))
	require.Equal(t, []int64{2}, compiledAccountIDs(d.Explore.Ordered))
	require.ElementsMatch(t, []int64{3, 4}, compiledAccountIDs(d.Degraded))
	require.Len(t, d.CacheDomainRing.Domains, 4)
	hashes := []uint64{0}
	for _, domain := range d.CacheDomainRing.Domains {
		hashes = append(hashes, CacheAffinityHashForDomain(t, d.CacheDomainRing, domain))
	}
	pick := func(id AttemptPlanIdentity, execution Execution) Attempt {
		plan, err := s.NewAttemptPlan(id, ref, execution, Eligibility{})
		require.NoError(t, err)
		sel, a, err := s.ReserveFirst(&plan, &FirstReservation{Prefer: true})
		require.NoError(t, err)
		sel.Handle.Release()
		return a
	}
	var nonPinnedDegraded, changed, trials int
	for i := range 10000 {
		id := AttemptPlanIdentity{RequestID: strconv.Itoa(i)}
		plain := pick(id, Execution{})
		if plain.Lane == AttemptLaneExplore {
			trials++
		}
		for _, hash := range hashes {
			a := pick(id, Execution{HasAffinity: true, AffinityHash: hash})
			if a.Lane == AttemptLaneDegraded {
				nonPinnedDegraded++
			}
			if a.AccountID != plain.AccountID || a.Lane != plain.Lane {
				changed++
			}
		}
	}
	t.Logf("trials=%d/10000 changed=%d degraded=%d", trials, changed, nonPinnedDegraded)
	require.Zero(t, nonPinnedDegraded)
	require.Zero(t, changed)
	require.Positive(t, trials)
	require.Less(t, trials, 10000)
}

// The gate sees a complete, duplicate-free tail, even if >8 candidates
// are rejected. Ordered and Fallback deliberately disagree on Explore rank.
func TestQualityWalkSharedDomains(t *testing.T) {
	ring := mustCacheDomainRing(t, []string{"a", "b"})
	exec := Execution{HasAffinity: true, AffinityHash: CacheAffinityHashForDomain(t, ring, "b")}
	var domains []CacheDomainAccount
	for id := int64(1); id <= 24; id++ {
		domains = append(domains, CacheDomainAccount{id, []string{"b", "a"}[id%2]})
	}
	for _, tc := range []struct {
		name        string
		warm, trial bool
		sample      int64
		want        []int64
	}{
		{"trial once then primary", true, true, 15, []int64{15, 2, 4, 6, 8, 10, 1, 3, 5, 7, 9, 22, 21, 20, 19, 18, 17, 16, 14, 13, 12, 11, 23, 24}},
		{"primary before shared explore", true, false, 16, []int64{2, 4, 6, 8, 10, 1, 3, 5, 7, 9, 16, 22, 21, 20, 19, 18, 17, 15, 14, 13, 12, 11, 23, 24}},
		{"cold sample in preferred domain", false, false, 16, []int64{16, 22, 20, 18, 14, 12, 21, 19, 17, 15, 13, 11, 23, 24}},
		{"cold sample in spill", false, false, 15, []int64{22, 20, 18, 16, 14, 12, 15, 21, 19, 17, 13, 11, 23, 24}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &RouteDecision{CacheDomainRing: ring, CacheDomainAccounts: domains, Degraded: ccDegraded(23, 24)}
			if tc.warm {
				d.Primary = ccPrimary(1, 2, 3, 4, 5, 6, 7, 8, 9, 10)
			}
			d.Explore.Weights = make(map[int64]int)
			for i := range 12 {
				id := int64(11 + i)
				d.Explore.Ordered = append(d.Explore.Ordered, ccExplore(id)...)
				d.Explore.Weights[id] = 1
				d.Explore.Total++
				d.Explore.Cumulative = append(d.Explore.Cumulative, d.Explore.Total)
				d.Explore.Fallback = append(d.Explore.Fallback, uint16(11-i))
			}
			if tc.trial {
				d.Explore.ExploreBP = 10000
			}
			for i := range 1000 {
				id := AttemptPlanIdentity{RequestID: strconv.Itoa(i)}
				if int64(exploreHashForPlan(id, 0)%12)+11 != tc.sample {
					continue
				}
				plan, err := newSelectSession(id, d, exec, Eligibility{})
				require.NoError(t, err)
				require.Equal(t, tc.want, prefixOrder(t, plan))
				return
			}
			t.Fatal("no matching sample")
		})
	}
}

func TestQualityWalkReasons(t *testing.T) {
	ring := mustCacheDomainRing(t, []string{"a", "b"})
	exec := Execution{HasAffinity: true, AffinityHash: CacheAffinityHashForDomain(t, ring, "b")}
	for _, tc := range []struct {
		name                string
		warm, trial, affine bool
		winner              int64
		want                FirstRouteReason
	}{
		{"rank", true, false, false, 1, FirstRoutePrimaryRank},
		{"trial follows original sample", true, true, true, 0, FirstRouteExploreTrial},
		{"trial rejected", true, true, true, 2, FirstRoutePrimaryAffinity},
		{"preferred rejected", true, false, true, 1, FirstRoutePrimarySpill},
		{"all primary rejected", true, false, true, 3, FirstRouteExploreSpill},
		{"degraded sibling", true, true, true, 5, FirstRouteDegraded},
		{"cold preferred", false, false, true, 4, FirstRouteExploreColdAffinity},
		{"cold spill", false, false, true, 3, FirstRouteExploreCold},
		{"cold plain", false, false, false, 0, FirstRouteExploreCold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &RouteDecision{CacheDomainRing: ring, CacheDomainAccounts: []CacheDomainAccount{{1, "a"}, {2, "b"}, {3, "a"}, {4, "b"}, {5, "b"}}, Degraded: ccDegraded(5),
				Explore: ExploreDecision{Ordered: ccExplore(3, 4), Weights: map[int64]int{3: 1, 4: 3}, Cumulative: []uint64{1, 4}, Total: 4, Fallback: fallbackIndexes(0, 1)},
			}
			if tc.warm {
				d.Primary = ccPrimary(1, 2)
			}
			if tc.trial {
				d.Explore.ExploreBP = 10000
			}
			execution := exec
			execution.HasAffinity = tc.affine
			for i := range 32 {
				id := AttemptPlanIdentity{RequestID: strconv.Itoa(i)}
				p, err := newSelectSession(id, d, execution, Eligibility{})
				require.NoError(t, err)
				require.Equal(t, FirstRouteNone, p.FirstRouteReason())
				a, err := p.Reserve(func(id int64) bool { return tc.winner == 0 || tc.winner == id })
				require.NoError(t, err)
				if tc.winner == 0 {
					plain, err := mustReserveFirst(t, id, d)
					require.NoError(t, err)
					require.Equal(t, plain, a)
				}
				require.Equal(t, tc.want, p.FirstRouteReason())
				_, err = p.Reserve(func(int64) bool { return false })
				require.ErrorIs(t, err, ErrAttemptsExhausted)
				current, ok := p.CurrentAttempt()
				require.True(t, ok)
				require.Equal(t, a, current)
				require.Equal(t, tc.want, p.FirstRouteReason())
			}
		})
	}
}

func TestQualityWalkPinnedAndAllDegraded(t *testing.T) {
	s := newTestScheduler(t, prefixAccounts(4, false))
	ref := RouteRefFor(10, string(domain.FormatOpenAIResponses), "m")
	ring := mustCacheDomainRing(t, []string{"a", "b"})
	exec := Execution{HasAffinity: true, AffinityHash: CacheAffinityHashForDomain(t, ring, "b")}
	d := &RouteDecision{CacheDomainRing: ring, CacheDomainAccounts: []CacheDomainAccount{{1, "b"}, {2, "a"}, {3, "a"}, {4, "b"}}, Degraded: ccDegraded(3, 4)}
	publishAttemptDecision(s, ref, d)
	plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, ref, exec, Eligibility{})
	require.NoError(t, err)
	require.False(t, plan.affinitySet)
	require.Equal(t, []int64{3, 4}, prefixOrder(t, plan))
	first := FirstReservation{Prefer: true}
	sel, a, err := s.ReserveFirst(&plan, &first)
	require.NoError(t, err)
	sel.Handle.Release()
	require.EqualValues(t, 3, a.AccountID)
	require.Equal(t, FirstRouteDegraded, plan.FirstRouteReason())
	require.False(t, first.Preferred)

	mixed := *d
	mixed.Primary = ccPrimary(1, 2)
	mixed.Degraded = ccDegraded(4, 3)
	publishAttemptDecision(s, ref, &mixed)
	target := mixed.Degraded[0]
	pin := AdmissionPin{AccountID: target.AccountID, Fingerprint: target.Fingerprint, IdentityRevision: target.IdentityRevision}
	base, err := s.NewAttemptPlan(AttemptPlanIdentity{}, ref, exec, Eligibility{})
	require.NoError(t, err)
	first.Pin = &pin
	plan = base
	sel, a, err = s.ReserveFirst(&plan, &first)
	require.NoError(t, err)
	defer sel.Handle.Release()
	require.EqualValues(t, 4, a.AccountID)
	require.Equal(t, AttemptLaneDegraded, a.Lane)
	require.Equal(t, FirstRoutePinned, plan.FirstRouteReason())
	require.False(t, first.Preferred)
	current, ok := plan.CurrentAttempt()
	require.True(t, ok)
	require.Equal(t, a, current)
	_, _, err = s.ReserveAttempt(&plan)
	require.ErrorIs(t, err, ErrAttemptsExhausted, "an established pin cannot spill to another account")
	busy := base
	_, _, err = s.ReserveFirst(&busy, &first)
	require.ErrorIs(t, err, RejectBusy)
	require.True(t, first.Busy)
	require.False(t, first.PreferredBusy)
	pin.IdentityRevision++
	_, _, err = s.ReserveFirst(&base, &first)
	require.ErrorIs(t, err, ErrAttemptsExhausted)
	require.False(t, first.Busy || first.PreferredBusy)
	require.Equal(t, FirstRouteNone, base.FirstRouteReason())
}

func TestQualityWalkAbandonRetryAndGeneration(t *testing.T) {
	s, ref, exec := admissionAffinity(t)
	exec.MaxAttempts = 2
	p, err := s.NewAttemptPlan(AttemptPlanIdentity{RequestID: "refund"}, ref, exec, Eligibility{})
	require.NoError(t, err)
	concSetCur(s, 1, 1)
	sel, a, err := s.ReserveFirst(&p, &FirstReservation{Prefer: true})
	require.NoError(t, err)
	sel.Handle.Release()
	require.EqualValues(t, 2, a.AccountID)
	require.Equal(t, FirstRoutePrimaryAffinity, p.FirstRouteReason())
	p.AbandonLastAttempt()
	require.Zero(t, PreviousTarget(&p))
	require.Equal(t, FirstRouteNone, p.FirstRouteReason())
	_, ok := p.CurrentAttempt()
	require.False(t, ok)
	concSetCur(s, 1, 0)
	sel, a, err = s.ReserveAttempt(&p)
	require.NoError(t, err)
	sel.Handle.Release()
	require.EqualValues(t, 3, a.AccountID, "no rescan of rejected or abandoned siblings")
	require.Equal(t, "refund:1", a.AttemptID)
	require.Equal(t, FirstRoutePrimarySpill, p.FirstRouteReason())
	require.EqualValues(t, 3, PreviousTarget(&p).ID)
	_, _, err = s.ReserveAttempt(&p)
	require.ErrorIs(t, err, ErrAttemptsExhausted)
	old := p
	sel, retry, err := s.ReservePrevious(&p)
	require.NoError(t, err)
	sel.Handle.Release()
	require.Equal(t, "refund:2", retry.AttemptID)
	require.Equal(t, a.AccountID, retry.AccountID)
	require.Equal(t, FirstRoutePrimarySpill, p.FirstRouteReason())
	current, ok := p.CurrentAttempt()
	require.True(t, ok)
	require.Equal(t, retry, current)
	s.PublishDecisionForTest(ref, &RouteDecision{Primary: ccPrimary(3, 2, 1)})
	_, _, err = s.ReservePrevious(&old)
	require.ErrorIs(t, err, ErrAttemptsExhausted)
	current, ok = old.CurrentAttempt()
	require.True(t, ok)
	require.Equal(t, a, current)
	require.Equal(t, FirstRoutePrimarySpill, old.FirstRouteReason())
}

func TestQualityWalkPrefixReason(t *testing.T) {
	s, ref := prefixScheduler(t, 16, false, false)
	base, err := s.NewAttemptPlan(AttemptPlanIdentity{RequestID: "order"}, ref, Execution{}, Eligibility{})
	require.NoError(t, err)
	sample := base.route.Explore.Ordered[base.sampleIdx].AccountID
	require.NotEqualValues(t, 16, sample)
	for _, tc := range []struct {
		name   string
		hash   uint64
		reject int64
		want   int64
		reason FirstRouteReason
	}{
		{"promotion", ^uint64(0), 0, 16, FirstRouteExploreColdPrefix},
		{"same as sample", uint64(base.sampleIdx) << 60, 0, sample, FirstRouteExploreCold},
		{"busy promotion", ^uint64(0), 16, sample, FirstRouteExploreCold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			PreferPrefix(&p, tc.hash)
			if tc.reject > 0 {
				concSetCur(s, tc.reject, 1)
				defer concSetCur(s, tc.reject, 0)
			}
			first := FirstReservation{Prefer: true}
			sel, a, err := s.ReserveFirst(&p, &first)
			require.NoError(t, err)
			defer sel.Handle.Release()
			require.Equal(t, tc.want, a.AccountID)
			require.Equal(t, tc.reason, p.FirstRouteReason())
			require.False(t, first.Preferred || first.PreferredBusy)
		})
	}
}

func TestQualityAdmissionColdSiblings(t *testing.T) {
	accounts := prefixAccounts(3, false)
	for _, a := range accounts[:2] {
		a.CacheDomain = new("shared.example")
	}
	s := newTestScheduler(t, accounts)
	ref := RouteRefFor(10, string(domain.FormatOpenAIResponses), "m")
	d := s.View().decision.routes[ref]
	hash := CacheAffinityHashForDomain(t, d.CacheDomainRing, "shared.example")
	base, err := s.NewAttemptPlan(AttemptPlanIdentity{}, ref, Execution{HasAffinity: true, AffinityHash: hash}, Eligibility{})
	require.NoError(t, err)
	first := FirstReservation{Prefer: true}
	for _, id := range []int64{1, 2} {
		p := base
		concSetCur(s, id, 1)
		sel, a, err := s.ReserveFirst(&p, &first)
		require.NoError(t, err)
		sel.Handle.Release()
		require.Equal(t, 3-id, a.AccountID)
		require.Equal(t, FirstRouteExploreColdAffinity, p.FirstRouteReason())
		require.True(t, first.Preferred)
		require.False(t, first.PreferredBusy)
		concSetCur(s, id, 0)
	}
	concSetCur(s, 1, 1)
	concSetCur(s, 2, 1)
	miss := base
	_, _, err = s.ReserveFirst(&miss, &first)
	require.ErrorIs(t, err, RejectBusy)
	require.True(t, first.PreferredBusy)
	require.Equal(t, FirstRouteNone, miss.FirstRouteReason())
	first.Prefer = false
	sel, a, err := s.ReserveFirst(&base, &first)
	require.NoError(t, err)
	defer sel.Handle.Release()
	require.EqualValues(t, 3, a.AccountID)
	require.Equal(t, FirstRouteExploreCold, base.FirstRouteReason())
	require.False(t, first.Preferred || first.PreferredBusy)
}

func TestQualityAdmissionBoundary(t *testing.T) {
	const format = domain.FormatOpenAIResponses
	ref := RouteRefFor(10, string(format), "m")
	ring := mustCacheDomainRing(t, []string{"a", "b"})
	exec := Execution{HasAffinity: true, AffinityHash: CacheAffinityHashForDomain(t, ring, "a")}
	for _, tc := range []struct {
		name             string
		busy, disabled   []int64
		want             int64
		preferred, grace bool
	}{
		{"trial never preferred even in same domain", nil, nil, 4, false, false},
		{"trial full then preferred sibling", []int64{4, 1}, nil, 2, true, false},
		{"preferred exhausted before degraded sibling", []int64{1, 4}, []int64{2}, 0, false, true},
		{"trial alone cannot arm grace", []int64{4}, []int64{1, 2}, 3, false, false},
		{"nonpreferred full and degraded do not arm grace", []int64{3, 4}, []int64{1, 2}, 5, false, false},
		{"all busy outside preferred lane", []int64{3, 4, 5}, []int64{1, 2}, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestScheduler(t, prefixAccounts(5, false))
			publishAttemptDecision(s, ref, &RouteDecision{
				Primary:  ccPrimary(3, 1, 2),
				Explore:  ExploreDecision{Ordered: ccExplore(4), Weights: map[int64]int{4: 1}, Cumulative: []uint64{1}, Total: 1, Fallback: fallbackIndexes(0), ExploreBP: 10000},
				Degraded: ccDegraded(5), CacheDomainRing: ring,
				CacheDomainAccounts: []CacheDomainAccount{{1, "a"}, {2, "a"}, {3, "b"}, {4, "a"}, {5, "a"}},
			})
			for _, id := range tc.busy {
				concSetCur(s, id, 1)
			}
			for _, id := range tc.disabled {
				s.FailAccount(id)
			}
			plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, ref, exec, Eligibility{})
			require.NoError(t, err)
			first := FirstReservation{Prefer: true}
			sel, a, err := s.ReserveFirst(&plan, &first)
			if sel != nil {
				defer sel.Handle.Release()
			}
			if tc.want == 0 {
				require.ErrorIs(t, err, ErrAttemptsExhausted)
				require.True(t, first.Busy)
				require.Zero(t, plan.ordinal)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, a.AccountID)
				require.EqualValues(t, 1, a.Ordinal)
			}
			require.Equal(t, tc.preferred, first.Preferred)
			require.Equal(t, tc.grace, first.PreferredBusy)
		})
	}
}
