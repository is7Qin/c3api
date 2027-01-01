// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"slices"
	"strconv"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// Reject every candidate to observe the full walk, including the tail beyond the attempt budget.
func prefixOrder(t *testing.T, p AttemptPlan) []int64 {
	t.Helper()
	var ids []int64
	_, err := p.Reserve(func(id int64) bool {
		ids = append(ids, id)
		return false
	})
	require.ErrorIs(t, err, ErrAttemptsExhausted)
	require.Zero(t, p.ordinal)
	return ids
}

func TestChatCachePrefixOrder(t *testing.T) {
	s := newTestScheduler(t, prefixAccounts(16, false))
	route := RouteRefFor(10, string(domain.FormatOpenAIResponses), "m")
	plan, err := s.NewAttemptPlan(AttemptPlanIdentity{RequestID: "order"}, route, Execution{}, Eligibility{})
	require.NoError(t, err)
	require.True(t, plan.route.validated && plan.sampleValid)
	require.Len(t, plan.route.Explore.Ordered, 16)
	orig := prefixOrder(t, plan)
	require.Len(t, orig, 16)
	const hID = int64(16)
	require.GreaterOrEqual(t, slices.Index(orig, hID), 8)
	p := plan
	PreferPrefix(&p, ^uint64(0))
	require.Equal(t, plan.sampleIdx, p.sampleIdx)
	require.Equal(t, plan.sampleValid, p.sampleValid)
	require.Equal(t, plan.exploreFirst, p.exploreFirst)
	require.Equal(t, plan.total, p.total)
	require.Equal(t, plan.Identity(), p.Identity())
	got := prefixOrder(t, p)
	want := []int64{hID}
	for _, id := range orig {
		if id != hID {
			want = append(want, id)
		}
	}
	require.Equal(t, want, got)
	require.Equal(t, len(orig), len(got))

	// A reservation after the fixed tried array fills still owns its actual locator.
	var visited []int64
	scan := func(id int64) bool {
		visited = append(visited, id)
		return len(visited) == 12
	}
	a, err := p.Reserve(scan)
	require.NoError(t, err)
	require.Equal(t, want[11], a.AccountID)
	require.Equal(t, uint8(1), a.Ordinal)
	_, err = p.Reserve(scan)
	require.ErrorIs(t, err, ErrAttemptsExhausted)
	require.Equal(t, want, visited)
	current, ok := p.CurrentAttempt()
	require.True(t, ok)
	require.Equal(t, a, current)
}

func TestChatCachePrefixSize(t *testing.T) {
	if strconv.IntSize == 64 {
		const baseBytes = uintptr(368)
		require.Equal(t, baseBytes, unsafe.Sizeof(RouteDecision{}))
		require.Equal(t, uintptr(464), unsafe.Sizeof(AttemptPlan{}))
	}
}

func TestChatCachePrefixEligibility(t *testing.T) {
	ref := RouteRefFor(10, string(domain.FormatOpenAIResponses), "m")
	for _, tc := range []struct {
		name     string
		accounts []*domain.Account
		eligible bool
	}{
		{"static", prefixAccounts(2, false), true},
		{"codex", []*domain.Account{oauthAcc(1, 1), oauthAcc(2, 1)}, true},
		{"siwc", []*domain.Account{siwcAcc(1, 1), siwcAcc(2, 1)}, true},
		{"mixed", append(prefixAccounts(1, false), oauthAcc(2, 1), siwcAcc(3, 1)), true},
		{"bps", append(prefixAccounts(2, false), bpsAcc(3, 1)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestScheduler(t, tc.accounts)
			d := s.View().decision.routes[ref]
			require.NotNil(t, d)
			require.Len(t, d.Explore.Ordered, len(tc.accounts))
			for i, a := range tc.accounts {
				c := &d.Explore.Ordered[i]
				require.Equal(t, a.ID, c.AccountID)
				require.Equal(t, a.Template.CredentialType, c.PlanKey.credentialType)
				require.NotEmpty(t, c.Fingerprint)
			}
			require.True(t, d.validated)
			require.Equal(t, tc.eligible, d.prefixEligible)
			clone := cloneRouteDecision(d)
			require.Equal(t, tc.eligible, clone.prefixEligible)
			require.False(t, clone.validated)
		})
	}

	// Inject invalid facts at assembly, before any dispatch. Normal filtering may remove them.
	s := newTestScheduler(t, prefixAccounts(2, false))
	sv := s.View().static
	rk := routeKey{format: domain.FormatOpenAIResponses, model: "m"}
	for _, tc := range []struct {
		name      string
		typ       credential.Type
		missingFP bool
	}{
		{"empty", "", false}, {"unknown", "bogus", false}, {"missing fingerprint", credential.TypeAPIKey, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := buildCandidateFacts(sv.groups[10].accounts, sv.facts, rk, domain.OpResponses)
			facts[0].planKey.credentialType = tc.typ
			if tc.missingFP {
				facts[0].fingerprint = ""
			}
			d, err := compileRouteDecision(facts, rk, domain.RouteClassIDVal{}, CompilerInputs{}, ref, nil)
			require.NoError(t, err)
			require.Len(t, d.Explore.Ordered, 2)
			require.False(t, d.prefixEligible)
			requirePrefixUnchanged(t, mustNewAttemptPlan(t, AttemptPlanIdentity{}, d))
		})
	}
	d, err := compileRouteDecision(nil, rk, domain.RouteClassIDVal{}, CompilerInputs{}, ref, nil)
	require.NoError(t, err)
	require.False(t, d.prefixEligible)
	chat := newTestScheduler(t, []*domain.Account{acc(1, tpl(1, domain.FormatOpenAIChat, []string{"m"}), 1)})
	require.False(t, chat.View().decision.routes[RouteRefFor(10, string(domain.FormatOpenAIChat), "m")].prefixEligible)
}

func requirePrefixUnchanged(t *testing.T, original AttemptPlan) {
	t.Helper()
	want := prefixOrder(t, original)
	for _, hash := range []uint64{0, ^uint64(0)} {
		p := original
		PreferPrefix(&p, hash)
		require.Equal(t, want, prefixOrder(t, p))
	}
}

func TestChatCachePrefixEligibilityPublish(t *testing.T) {
	ref := RouteRefFor(10, string(domain.FormatOpenAIResponses), "m")
	m := newMemLoader(map[int64][]*domain.Account{10: {oauthAcc(1, 1), oauthAcc(2, 1)}})
	s := newSched(t, m)
	check := func(eligible bool) *RouteDecision {
		v := s.View()
		d := v.decision.routes[ref]
		require.Len(t, d.Explore.Ordered, 2)
		require.NotEmpty(t, d.Explore.Ordered[1].Fingerprint)
		require.Equal(t, eligible, d.prefixEligible)
		full, err := s.compiler.Compile(CompilerInputs{Static: v.static})
		require.NoError(t, err)
		require.Equal(t, eligible, full.routes[ref].prefixEligible)
		require.Equal(t, baseCanonicalBytesOracle(full), decisionViewBytes(v.decision))
		return d
	}
	require.True(t, s.View().decision.whole)
	check(true)
	// Move to scoped publication once. A second identical scoped fire must not republish.
	s.enqueueCompileScope([]int64{10}, nil, scopeCauseGroup)
	s.compileOnce()
	before := s.View()
	require.False(t, before.decision.whole)
	old := check(true)
	s.enqueueCompileScope([]int64{10}, nil, scopeCauseGroup)
	s.compileOnce()
	require.Same(t, before, s.View())
	bps := bpsAcc(2, 1)
	bps.Template.BaseURL = "" // Keep the serialized template URL identical to the previous OAuth candidate.
	m.byGroup[10] = []*domain.Account{oauthAcc(1, 1), bps}
	s.InvalidateGroup(10)
	s.compileOnce()
	require.Greater(t, s.View().Generation(), before.Generation())
	require.False(t, s.View().decision.whole)
	fresh := check(false)
	require.NotEqual(t, old.Explore.Ordered[1].Fingerprint, fresh.Explore.Ordered[1].Fingerprint)
	require.False(t, s.digester.sameRouteBody(old, fresh))
	clone := cloneRouteDecision(fresh)
	clone.Explore.Ordered[1].Fingerprint = old.Explore.Ordered[1].Fingerprint
	require.True(t, s.digester.sameRouteBody(old, clone), "only the existing fingerprint changes the canonical encoding")
}

func prefixQuality(s *Scheduler, accounts []*domain.Account, raw map[int64]CandidateQualityInput) {
	q := buildQuality(10, domain.FormatOpenAIResponses, "m", raw, accounts)
	wireSources(s, q, map[string]domain.ResolvedPrices{"m": {InputPerM: new(int64(1000))}})
	s.compileOnce()
}

func TestChatCachePrefixWeights(t *testing.T) {
	accounts := []*domain.Account{oauthAcc(1, 1), siwcAcc(2, 1)}
	newInstance := func() *Scheduler {
		s := newTestScheduler(t, accounts)
		prefixQuality(s, accounts, map[int64]CandidateQualityInput{1: qualityInput(2, 0, 0, 0), 2: qualityInput(2, 2, 10, 10)})
		return s
	}
	s := newInstance()
	ref := RouteRefFor(10, string(domain.FormatOpenAIResponses), "m")
	d := s.View().decision.routes[ref]
	require.Equal(t, []uint64{2500, 10000}, d.Explore.Cumulative)
	pick := func(p AttemptPlan, hash uint64) int64 {
		t.Helper()
		PreferPrefix(&p, hash)
		a, err := p.Reserve(func(int64) bool { return true })
		require.NoError(t, err)
		return a.AccountID
	}
	for _, id := range []AttemptPlanIdentity{{RequestID: "r1", RoutingGeneration: 1}, {RequestID: "r2", RoutingGeneration: 42}} {
		p := mustNewAttemptPlan(t, id, d)
		for i, hash := range []uint64{0, (1 << 62) - 1, 1 << 62, ^uint64(0)} {
			idx := []int{0, 0, 1, 1}[i]
			require.Equal(t, d.Explore.Ordered[idx].AccountID, pick(p, hash))
		}
	}
	for i, scheduler := range []*Scheduler{s, newInstance()} {
		p, err := scheduler.NewAttemptPlan(AttemptPlanIdentity{RequestID: strconv.Itoa(i)}, ref, Execution{}, Eligibility{})
		require.NoError(t, err)
		PreferPrefix(&p, 1<<62)
		sel, _, err := scheduler.ReserveAttempt(&p)
		require.NoError(t, err)
		require.Equal(t, int64(2), sel.AccountID)
		require.Equal(t, "private:2", sel.CacheDomain)
		sel.Handle.Release()
	}
	p := mustNewAttemptPlan(t, AttemptPlanIdentity{}, d)
	var distribution [2]int
	for i := range 4096 {
		distribution[pick(p, uint64(i)<<52)-1]++
	}
	require.Equal(t, [2]int{1024, 3072}, distribution)
}

func TestChatCachePrefixFallback(t *testing.T) {
	ref := RouteRefFor(10, string(domain.FormatOpenAIResponses), "m")
	t.Run("ordinary", func(t *testing.T) {
		s := newTestScheduler(t, prefixAccounts(16, false))
		p, err := s.NewAttemptPlan(AttemptPlanIdentity{RequestID: "order"}, ref, Execution{}, Eligibility{})
		require.NoError(t, err)
		same := p
		PreferPrefix(&same, uint64(p.sampleIdx)<<60)
		require.Equal(t, prefixOrder(t, p), prefixOrder(t, same))
		noSample := p
		noSample.sampleValid = false
		requirePrefixUnchanged(t, noSample)
		for _, execution := range []Execution{{Conversation: true}, {HasAffinity: true, AffinityHash: 1}} {
			explicit, err := s.NewAttemptPlan(AttemptPlanIdentity{}, ref, execution, Eligibility{})
			require.NoError(t, err)
			requirePrefixUnchanged(t, explicit)
		}
		one := newTestScheduler(t, prefixAccounts(1, false))
		requirePrefixUnchanged(t, mustNewAttemptPlan(t, AttemptPlanIdentity{}, one.View().decision.routes[ref]))
		// Both the compiler's private bit and its validation are required.
		requirePrefixUnchanged(t, mustNewAttemptPlan(t, AttemptPlanIdentity{}, cloneRouteDecision(p.route)))
		manual := &RouteDecision{Format: ref.Format, Explore: p.route.Explore}
		requirePrefixUnchanged(t, mustNewAttemptPlan(t, AttemptPlanIdentity{}, manual))
		degraded := &RouteDecision{Format: ref.Format, Degraded: ccDegraded(3, 2, 1)}
		requirePrefixUnchanged(t, mustNewAttemptPlan(t, AttemptPlanIdentity{}, degraded))
	})
	t.Run("domains", func(t *testing.T) {
		accounts := prefixAccounts(16, false)
		for _, a := range accounts {
			a.CacheDomain = new("shared.example.com")
		}
		s := newTestScheduler(t, accounts)
		base, err := s.NewAttemptPlan(AttemptPlanIdentity{RequestID: "order"}, ref, Execution{}, Eligibility{})
		require.NoError(t, err)
		require.Len(t, base.route.CacheDomainRing.Domains, 1)
		none := *base.route
		none.CacheDomainRing = CacheDomainRing{}
		for _, d := range []*RouteDecision{base.route, &none} {
			p := mustNewAttemptPlan(t, base.Identity(), d)
			orig := prefixOrder(t, p)
			require.NotEqual(t, int64(16), orig[0])
			PreferPrefix(&p, ^uint64(0))
			require.False(t, p.affinitySet)
			require.Equal(t, append([]int64{16}, orig[:15]...), prefixOrder(t, p))
			explicit, err := newSelectSession(base.Identity(), d, Execution{HasAffinity: true}, Eligibility{})
			require.NoError(t, err)
			require.Equal(t, d != &none, explicit.affinitySet)
			PreferPrefix(&explicit, ^uint64(0))
			require.Equal(t, orig, prefixOrder(t, explicit), "an explicit zero hash excludes promotion even without a ring")
		}
	})
	t.Run("BPS", func(t *testing.T) {
		accounts := append(prefixAccounts(2, false), bpsAcc(3, 1))
		s := newTestScheduler(t, accounts)
		for _, degraded := range []bool{false, true} {
			if degraded {
				// A priced anchor is required to place the BPS candidate in D.
				prefixQuality(s, accounts, map[int64]CandidateQualityInput{1: qualityInput(30, 30, 100, 0), 3: qualityInput(300, 30, 100, 100)})
			}
			d := s.View().decision.routes[ref]
			require.Len(t, allLaneIDs(d), 3)
			if degraded {
				require.Equal(t, []int64{1}, compiledAccountIDs(d.Primary))
				require.Equal(t, []int64{3}, compiledAccountIDs(d.Degraded))
				require.NotEmpty(t, d.Degraded[0].Fingerprint)
			} else {
				require.Len(t, d.Explore.Ordered, 3)
			}
			require.False(t, d.prefixEligible)
			for i := range 16 {
				requirePrefixUnchanged(t, mustNewAttemptPlan(t, AttemptPlanIdentity{RequestID: strconv.Itoa(i)}, d))
			}
		}
	})
	t.Run("Primary", func(t *testing.T) {
		accounts := prefixAccounts(4, false)
		s := newTestScheduler(t, accounts)
		prefixQuality(s, accounts, map[int64]CandidateQualityInput{1: qualityInput(30, 30, 100, 100), 4: qualityInput(300, 30, 100, 100)})
		d := s.View().decision.routes[ref]
		require.Equal(t, []int64{1}, compiledAccountIDs(d.Primary))
		require.Equal(t, []int64{4}, compiledAccountIDs(d.Degraded))
		require.True(t, d.prefixEligible)
		var primaryFirst, exploreFirst bool
		for i := range 512 {
			p, err := s.NewAttemptPlan(AttemptPlanIdentity{RequestID: strconv.Itoa(i)}, ref, Execution{}, Eligibility{})
			require.NoError(t, err)
			requirePrefixUnchanged(t, p)
			if p.exploreFirst {
				exploreFirst = true
			} else if !primaryFirst {
				primaryFirst = true
				hold := p
				sel, _, err := s.ReserveAttempt(&hold)
				require.NoError(t, err)
				defer sel.Handle.Release()
				require.Equal(t, int64(1), sel.AccountID)
				PreferPrefix(&p, 0)
				spill, _, err := s.ReserveAttempt(&p)
				require.NoError(t, err)
				defer spill.Handle.Release()
				require.Equal(t, d.Explore.Ordered[p.sampleIdx].AccountID, spill.AccountID)
			}
			if primaryFirst && exploreFirst {
				break
			}
		}
		require.True(t, primaryFirst && exploreFirst)
	})
}

func TestChatCachePrefixProjection(t *testing.T) {
	// A mapping normally creates an exact route. Exercise the projection's distinct-name case directly.
	s, ref := prefixScheduler(t, 2, false, true)
	p, err := s.NewAttemptPlan(AttemptPlanIdentity{}, ref, Execution{ApplyModelMapping: true}, Eligibility{})
	require.NoError(t, err)
	c := p.route.Explore.Ordered[0]
	mapped := tpl(1, domain.FormatOpenAIResponses, nil)
	mapped.ModelMapping = domain.ModelMapping{"m": {MappedModel: "upstream", Mode: domain.ModelMappingModeExplicit}}
	c.Static = routeAccount(c.AccountID, mapped).static.Load()
	got := p.projectCandidate(c)
	require.Equal(t, "upstream", got.MappedModel)
	require.Equal(t, qualityClassHexForWithOp(domain.FormatOpenAIResponses, "upstream", domain.OpResponses), got.Quality)
	require.Equal(t, qualityClassHexForWithOp(domain.FormatOpenAIResponses, "m", domain.OpResponses), got.QualityRaw)
}

func TestChatCachePrefixRetry(t *testing.T) {
	for _, defaultBucket := range []bool{false, true} {
		s, ref := prefixScheduler(t, 16, false, defaultBucket)
		original, err := s.NewAttemptPlan(AttemptPlanIdentity{RequestID: "order"}, ref, Execution{ApplyModelMapping: true}, Eligibility{})
		require.NoError(t, err)
		orig := prefixOrder(t, original)
		require.NotEqual(t, int64(16), orig[0])
		for _, abandon := range []bool{false, true} {
			p := original
			PreferPrefix(&p, ^uint64(0))
			first := FirstReservation{Prefer: true}
			sel, h, err := s.ReserveFirst(&p, &first)
			require.NoError(t, err)
			sel.Handle.Release()
			require.False(t, first.Preferred || first.PreferredBusy)
			require.Equal(t, int64(16), h.AccountID)
			require.Equal(t, AttemptLaneExplore, h.Lane)
			current, ok := p.CurrentAttempt()
			require.True(t, ok)
			require.Equal(t, h, current)
			if abandon {
				p.AbandonLastAttempt()
				_, ok = p.CurrentAttempt()
				require.False(t, ok)
			}
			sel, next, err := s.ReserveAttempt(&p)
			require.NoError(t, err)
			sel.Handle.Release()
			require.Equal(t, orig[0], next.AccountID)
			if abandon {
				require.Equal(t, uint8(1), next.Ordinal)
				require.Nil(t, next.PreviousAttemptID)
			} else {
				require.Equal(t, uint8(2), next.Ordinal)
				require.Equal(t, h.AttemptID, *next.PreviousAttemptID)
				require.Equal(t, h.AccountID, *next.PreviousAccountID)
			}
			var tail []int64
			_, err = p.Reserve(func(id int64) bool { tail = append(tail, id); return false })
			require.ErrorIs(t, err, ErrAttemptsExhausted)
			require.Equal(t, orig[1:15], tail)
			current, ok = p.CurrentAttempt()
			require.True(t, ok)
			require.Equal(t, next, current, "an empty scan cannot move the locator")
		}
	}
}

func TestChatCachePrefixFilesExclusion(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	files := tpl(41, resp, []string{"m"})
	files.BaseURL = "https://files.example"
	other := tpl(42, resp, []string{"m"})
	s := newTestScheduler(t, []*domain.Account{acc(1, files, 1), acc(2, other, 1)})
	ref := RouteRefFor(10, string(resp), "m")
	p, err := s.NewAttemptPlan(AttemptPlanIdentity{RequestID: "chat-files"}, ref,
		Execution{ApplyModelMapping: true, MaxAttempts: 1},
		Eligibility{Required: domain.TransportConvertedResponses, Scope: domain.TemplateScope{ID: files.ID, Mode: domain.TemplateExclude}})
	require.NoError(t, err)
	require.Empty(t, p.route.Primary)
	require.Equal(t, []int64{1, 2}, compiledAccountIDs(p.route.Explore.Ordered))
	require.Equal(t, []int64{2, 1}, prefixOrder(t, p))

	PreferPrefix(&p, 0) // Promote the excluded Files template ahead of the request's sample.
	sel, got, err := s.ReserveFirst(&p, &FirstReservation{})
	require.NoError(t, err)
	defer sel.Handle.Release()
	require.Equal(t, int64(2), got.AccountID)
	require.Equal(t, other.ID, sel.TemplateID)
	require.Equal(t, uint8(1), got.Ordinal)
	require.Equal(t, []int64{1, 2}, p.tried[:p.triedCnt])
	ri, ok := s.Runtime(1)
	require.True(t, ok)
	require.Nil(t, ri.LastUsedAt)
	require.Zero(t, ri.Concurrency)
}

func TestChatCachePrefixRejection(t *testing.T) {
	for _, gate := range []string{"busy", "cooling", "replaced", "exhausted"} {
		t.Run(gate, func(t *testing.T) {
			accounts := prefixAccounts(3, false)
			m := newMemLoader(map[int64][]*domain.Account{10: accounts})
			s := newSched(t, m)
			ref := RouteRefFor(10, string(domain.FormatOpenAIResponses), "m")
			id := AttemptPlanIdentity{RequestID: "order"}
			p, err := s.NewAttemptPlan(id, ref, Execution{MaxAttempts: 1}, Eligibility{})
			require.NoError(t, err)
			orig := prefixOrder(t, p)
			hash := uint64(0)
			h := accounts[0]
			if h.ID == orig[0] {
				h, hash = accounts[2], ^uint64(0)
			}
			PreferPrefix(&p, hash)
			switch gate {
			case "busy", "exhausted":
				hold, err := s.NewAttemptPlan(id, ref, Execution{}, Eligibility{})
				require.NoError(t, err)
				PreferPrefix(&hold, hash)
				for i := range len(accounts) {
					sel, _, err := s.ReserveAttempt(&hold)
					require.NoError(t, err)
					defer sel.Handle.Release()
					if i == 0 {
						require.Equal(t, h.ID, sel.AccountID)
					}
					if gate == "busy" {
						break
					}
				}
			case "cooling":
				key := compilerHealthKeyFor(h, domain.FormatOpenAIResponses, "m")
				s.health = NewRuntimeHealth(nil, "self", nil, nil)
				s.health.view.Store(fixtureHealthView(0, map[HealthKey]healthEntry{key: {Key: key, State: StateOPEN}}))
			case "replaced":
				fresh := prefixAccounts(3, false)
				fresh[h.ID-1].UpstreamKey = "changed"
				m.byGroup[10] = fresh
				s.InvalidateGroup(10)
				s.compileOnce()
				require.NotEqual(t, p.Identity().RoutingGeneration, s.View().Generation())
			}
			first := FirstReservation{Prefer: true}
			sel, got, err := s.ReserveFirst(&p, &first)
			require.False(t, first.PreferredBusy || first.Preferred)
			require.Equal(t, h.ID, p.tried[0])
			require.Equal(t, orig[0], p.tried[1])
			if gate == "exhausted" {
				require.ErrorIs(t, err, ErrAttemptsExhausted)
				require.True(t, first.Busy)
				require.Zero(t, p.ordinal)
				require.Equal(t, uint8(3), p.triedCnt)
				return
			}
			require.NoError(t, err)
			sel.Handle.Release()
			require.Equal(t, orig[0], got.AccountID)
			require.Equal(t, uint8(1), got.Ordinal)
			_, _, err = s.ReserveAttempt(&p)
			require.ErrorIs(t, err, ErrAttemptsExhausted)
			current, ok := p.CurrentAttempt()
			require.True(t, ok)
			require.Equal(t, got, current)
		})
	}
}

func TestChatCachePrefixHeld(t *testing.T) {
	for _, bucket := range []string{"Exact", "Default"} {
		t.Run(bucket, func(t *testing.T) {
			s, ref := prefixScheduler(t, 5000, false, bucket == "Default")
			ids, samples := prefixHeldInputs(t, s, ref)
			want := slices.Clone(samples)
			want[0] = 1
			checks := func(hint bool, expected []int64) int {
				held := make(map[int64]bool)
				total := 0
				for i, id := range ids {
					p, err := s.NewAttemptPlan(id, ref, Execution{ApplyModelMapping: true}, Eligibility{})
					require.NoError(t, err)
					if hint {
						PreferPrefix(&p, 0)
					}
					count := 0
					a, err := p.Reserve(func(id int64) bool {
						count++
						return !held[id]
					})
					require.NoError(t, err)
					require.LessOrEqual(t, count, 2)
					require.Equal(t, expected[i], a.AccountID)
					held[a.AccountID] = true
					total += count
				}
				require.Len(t, held, 64)
				return total
			}
			baseChecks := checks(false, samples)
			hintChecks := checks(true, want)
			require.Equal(t, 64, baseChecks)
			require.LessOrEqual(t, hintChecks, 127)
			t.Logf("checks ordinary=%d hint=%d", baseChecks, hintChecks)

			p, err := s.NewAttemptPlan(ids[0], ref, Execution{ApplyModelMapping: true}, Eligibility{})
			require.NoError(t, err)
			var hinted AttemptPlan
			require.Zero(t, testing.AllocsPerRun(1000, func() {
				hinted = p
				PreferPrefix(&hinted, 0)
			}))
			orig := prefixOrder(t, p)
			require.Len(t, orig, 5000)
			require.Equal(t, samples[0], orig[0])
			require.Equal(t, int64(1), orig[1])
			orig[0], orig[1] = orig[1], orig[0]
			require.Equal(t, orig, prefixOrder(t, hinted))
			for _, first := range []bool{true, false} {
				held := make([]*Selection, len(ids))
				for _, hint := range []bool{false, true} {
					allocs := testing.AllocsPerRun(20, func() {
						prefixReserveBatch(t, s, ref, ids, held, first, hint)
					})
					expected := samples
					if hint {
						expected = want
					}
					for i, sel := range held {
						require.Equal(t, expected[i], sel.AccountID)
						require.Zero(t, s.View().static.byID[sel.AccountID].capacity.concurrency.Load())
					}
					// Measured before promotion and quality reuse, per batch of 64 leases.
					baseAllocs := 128
					if bucket == "Default" {
						baseAllocs = 1024
					}
					t.Logf("first=%t hint=%t allocs=%.0f per batch", first, hint, allocs)
					require.LessOrEqual(t, allocs, float64(baseAllocs))
				}
			}
		})
	}
}
