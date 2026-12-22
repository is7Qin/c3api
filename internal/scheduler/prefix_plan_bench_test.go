// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// For the pre-feature comparison, empty only the body of this helper.
func benchApplyPrefix(p *AttemptPlan, hash uint64) { PreferPrefix(p, hash) }

func prefixAccounts(n int, defaultBucket bool) []*domain.Account {
	template := tpl(1, domain.FormatOpenAIResponses, []string{"m"})
	if defaultBucket {
		template.Models = nil
	}
	accounts := make([]*domain.Account, n)
	for i := range accounts {
		accounts[i] = acc(int64(i+1), template, 1)
	}
	return accounts
}

func prefixScheduler(tb testing.TB, n int, primary, defaultBucket bool) (*Scheduler, RouteRef) {
	tb.Helper()
	accounts := prefixAccounts(n, defaultBucket)
	s := New(testCfg(), newMemLoader(map[int64][]*domain.Account{10: accounts}), newTestRuleEngine(tb), nil, nil, nil, nil)
	require.NoError(tb, s.InvalidateAllSync())
	model := "m"
	if defaultBucket {
		model = ""
	}
	var quality map[CandidateQualityKey]CandidateQualityInput
	var prices map[string]domain.ResolvedPrices
	if primary {
		quality = make(map[CandidateQualityKey]CandidateQualityInput, n)
		for _, a := range accounts {
			quality[qualityKeyFor(10, domain.FormatOpenAIResponses, model, a)] = qualityInput(30, 30, 100, 100)
		}
		prices = map[string]domain.ResolvedPrices{model: {InputPerM: new(int64(1000))}}
	}
	wireSources(s, quality, prices)
	s.compileOnce()
	ref := RouteRefFor(10, string(domain.FormatOpenAIResponses), "m")
	p, err := s.NewAttemptPlan(AttemptPlanIdentity{}, ref, Execution{}, Eligibility{})
	require.NoError(tb, err)
	require.Equal(tb, model, p.route.RequestedModel)
	if primary {
		require.Len(tb, p.route.Primary, n)
	} else {
		require.Len(tb, p.route.Explore.Ordered, n)
	}
	return s, ref
}

// Select 64 different original samples, excluding the first account (hash zero).
func prefixHeldInputs(tb testing.TB, s *Scheduler, ref RouteRef) ([]AttemptPlanIdentity, []int64) {
	tb.Helper()
	seen := map[int64]bool{1: true}
	var ids []AttemptPlanIdentity
	var samples []int64
	for i := 0; i < 5000 && len(ids) < 64; i++ {
		id := AttemptPlanIdentity{RequestID: "held-" + strconv.Itoa(i)}
		p, err := s.NewAttemptPlan(id, ref, Execution{ApplyModelMapping: true}, Eligibility{})
		require.NoError(tb, err)
		require.True(tb, p.sampleValid)
		sample := p.route.Explore.Ordered[p.sampleIdx].AccountID
		if !seen[sample] {
			seen[sample] = true
			ids = append(ids, id)
			samples = append(samples, sample)
		}
	}
	require.Len(tb, ids, 64)
	return ids, samples
}

// One batch is either a single idle reservation or 64 outstanding leases.
func prefixReserveBatch(tb testing.TB, s *Scheduler, ref RouteRef, ids []AttemptPlanIdentity, held []*Selection, first, hint bool) {
	for i, id := range ids {
		p, err := s.NewAttemptPlan(id, ref, Execution{ApplyModelMapping: true}, Eligibility{})
		if err != nil {
			tb.Fatal(err)
		}
		if hint {
			benchApplyPrefix(&p, 0)
		}
		if first {
			held[i], _, err = s.ReserveFirst(&p, &FirstReservation{})
		} else {
			held[i], _, err = s.ReserveAttempt(&p)
		}
		if err != nil {
			tb.Fatal(err)
		}
	}
	for _, sel := range held {
		sel.Handle.Release()
	}
}

func benchmarkPrefixBatch(b *testing.B, name string, s *Scheduler, ref RouteRef, ids []AttemptPlanIdentity) {
	for _, op := range []string{"ReserveFirst", "ReserveAttempt"} {
		b.Run(name+"/"+op, func(b *testing.B) {
			held := make([]*Selection, len(ids))
			first := op == "ReserveFirst"
			b.ReportAllocs()
			for b.Loop() {
				prefixReserveBatch(b, s, ref, ids, held, first, true)
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*len(ids)), "ns/request")
		})
	}
}

func BenchmarkChatCachePlan(b *testing.B) {
	idle := []AttemptPlanIdentity{{RequestID: "idle"}}
	for _, n := range []int{1, 64, 5000} {
		for _, lane := range []string{"Primary", "Explore"} {
			for _, bucket := range []string{"Exact", "Default"} {
				b.Run(fmt.Sprintf("%s/%d/%s", lane, n, bucket), func(b *testing.B) {
					s, ref := prefixScheduler(b, n, lane == "Primary", bucket == "Default")
					benchmarkPrefixBatch(b, "Idle", s, ref, idle)
					if n == 5000 && lane == "Explore" {
						ids, _ := prefixHeldInputs(b, s, ref)
						benchmarkPrefixBatch(b, "Held64", s, ref, ids)
					}
				})
			}
		}
	}
}
