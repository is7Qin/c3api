// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
)

func TestChatCachePrefixSlot(t *testing.T) {
	t.Run("zero hash survives second hint and failover", func(t *testing.T) {
		s, route := newConversationSched(t, oauthAcc(1, 4), siwcAcc(2, 4))
		plan, err := s.NewAttemptPlan(AttemptPlanIdentity{RequestID: "r"}, route, Execution{}, Eligibility{})
		require.NoError(t, err)
		before := plan.Identity()
		PreferPrefix(&plan, 0)
		PreferPrefix(&plan, 3)
		require.Equal(t, before, plan.Identity())
		first := FirstReservation{Prefer: true}
		sel, attempt, err := s.ReserveFirst(&plan, &first)
		require.NoError(t, err)
		require.Equal(t, int64(1), attempt.AccountID)
		require.False(t, first.Preferred || first.PreferredBusy)
		pool := s.View().static.identityPools.Lookup(1)
		require.Equal(t, 0, slotIndexOf(pool, handleOf(t, sel).session))
		require.Same(t, pool, handleOf(t, sel).pool)
		require.True(t, pool.Slot(0).Busy())
		sel.Handle.Release()
		requirePoolIdle(t, pool)

		sel, attempt, err = s.ReserveAttempt(&plan)
		require.NoError(t, err)
		require.Equal(t, int64(2), attempt.AccountID)
		require.Equal(t, uint8(2), attempt.Ordinal)
		pool = s.View().static.identityPools.Lookup(2)
		require.Same(t, pool.Slot(0), handleOf(t, sel).session)
		sel.Handle.Release()
		requirePoolIdle(t, pool)
	})

	t.Run("busy falls back to rotation and ordinary capacity wait", func(t *testing.T) {
		s, route := newConversationSched(t, siwcAcc(1, 4))
		pool := s.View().static.identityPools.Lookup(1)
		fresh := func() AttemptPlan {
			plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, Execution{}, Eligibility{})
			require.NoError(t, err)
			PreferPrefix(&plan, 7)
			return plan
		}
		var held []*Selection
		for _, want := range []int{3, 1, 2, 0} { // ClaimAffine would wrap to 0 on the first miss.
			plan := fresh()
			first := FirstReservation{Prefer: true}
			sel, _, err := s.ReserveFirst(&plan, &first)
			require.NoError(t, err)
			require.False(t, first.Preferred || first.PreferredBusy)
			require.Same(t, pool, handleOf(t, sel).pool)
			require.Same(t, pool.Slot(want), handleOf(t, sel).session)
			require.True(t, pool.Slot(want).Busy())
			held = append(held, sel)
		}
		blocked := fresh()
		first := FirstReservation{Prefer: true, Watch: admissionTicket(t)}
		_, _, err := s.ReserveFirst(&blocked, &first)
		require.ErrorIs(t, err, ErrAttemptsExhausted)
		require.True(t, first.Busy && first.Watch.Armed())
		require.False(t, first.Preferred || first.PreferredBusy)
		held[0].Handle.Release()
		wake := first.Watch.Close()
		require.NotNil(t, wake.Signal)
		require.False(t, pool.Slot(3).Busy())
		require.Equal(t, int64(3), concCur(s, 1))
		plan := fresh()
		next, _, err := s.ReserveAttempt(&plan)
		require.NoError(t, err)
		wake.Signal.Settled()
		require.Same(t, pool.Slot(3), handleOf(t, next).session)
		held[0].Handle.Release() // stale owner must not free the new lease
		require.True(t, pool.Slot(3).Busy())
		require.Equal(t, int64(4), concCur(s, 1))
		next.Handle.Release()
		for _, sel := range held[1:] {
			sel.Handle.Release()
		}
		requirePoolIdle(t, pool)
		require.Zero(t, concCur(s, 1))
	})

	t.Run("pool exhausted independently of account capacity", func(t *testing.T) {
		s, route := newConversationSched(t, oauthAcc(1, 1))
		pool := s.View().static.identityPools.Lookup(1)
		held := pool.Claim()
		require.Same(t, pool.Slot(0), held)
		defer held.Release()
		for _, explicit := range []bool{false, true} {
			plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, Execution{HasAffinity: explicit}, Eligibility{})
			require.NoError(t, err)
			PreferPrefix(&plan, 0)
			sel, _, err := s.ReserveAttempt(&plan)
			require.NoError(t, err)
			h := handleOf(t, sel)
			require.Nil(t, h.pool)
			require.NotNil(t, h.session)
			require.NotSame(t, held, h.session)
			sel.Handle.Release()
			require.True(t, held.Busy())
		}
	})

	for _, tc := range []struct {
		name         string
		account      *domain.Account
		conversation bool
	}{
		{"book", oauthAcc(1, 4), true},
		{"no pool", oauthAcc(1, 0), false},
		{"static", acc(1, tpl(1, domain.FormatOpenAIResponses, []string{"m"}), 4), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, route := newConversationSched(t, tc.account)
			plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, Execution{Conversation: tc.conversation}, Eligibility{})
			require.NoError(t, err)
			before := plan.Identity()
			PreferPrefix(&plan, 0)
			require.Equal(t, before, plan.Identity())
			sel, _, err := s.ReserveAttempt(&plan)
			require.NoError(t, err)
			require.Equal(t, tc.conversation, sel.Conversation)
			require.Nil(t, handleOf(t, sel).pool)
			require.Nil(t, handleOf(t, sel).session)
			require.Zero(t, sel.Handle.Thread())
			sel.Handle.Release()
			requirePoolIdle(t, s.View().static.identityPools.Lookup(1))
		})
	}
}

func TestChatCachePrefixSlotExplicit(t *testing.T) {
	for _, ring := range []bool{false, true} {
		s, route := newConversationSched(t, siwcAcc(1, 4))
		if ring {
			publishAttemptDecision(s, route, &RouteDecision{Primary: ccPrimary(1),
				CacheDomainRing:     mustCacheDomainRing(t, []string{"private:1"}),
				CacheDomainAccounts: []CacheDomainAccount{{AccountID: 1, Domain: "private:1"}},
			})
		}
		pool := s.View().static.identityPools.Lookup(1)
		execution := Execution{HasAffinity: true, AffinityHash: 3, Conversation: true}
		original, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, execution, Eligibility{})
		require.NoError(t, err)
		require.Equal(t, ring, original.affinitySet)
		for _, want := range []int{3, 0} {
			var control FirstReservation
			var attempt Attempt
			for _, hint := range []bool{false, true} {
				plan := original
				if hint {
					PreferPrefix(&plan, 1)
					require.Equal(t, original, plan)
				}
				first := FirstReservation{Prefer: true}
				sel, got, err := s.ReserveFirst(&plan, &first)
				require.NoError(t, err)
				require.False(t, sel.Conversation)
				require.Same(t, pool.Slot(want), handleOf(t, sel).session)
				if !hint {
					control, attempt = first, got
				} else {
					require.Equal(t, control, first)
					require.Equal(t, attempt, got)
				}
				sel.Handle.Release()
			}
			if want == 3 {
				held := pool.ClaimAffine(3)
				require.Same(t, pool.Slot(3), held)
				defer held.Release()
			}
		}
	}
}

func TestChatCachePrefixSlotGuards(t *testing.T) {
	s, route := newConversationSched(t, oauthAcc(1, 4))
	for _, execution := range []Execution{{HasAffinity: true}, {Conversation: true}} {
		plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, execution, Eligibility{})
		require.NoError(t, err)
		before := plan
		PreferPrefix(&plan, 2)
		require.Equal(t, before, plan)
	}
	chat := mustNewAttemptPlan(t, AttemptPlanIdentity{}, &RouteDecision{Format: string(domain.FormatOpenAIChat), Primary: ccPrimary(1)})
	before := chat
	PreferPrefix(&chat, 2)
	require.Equal(t, before, chat)

	empty := mustNewAttemptPlan(t, AttemptPlanIdentity{}, &RouteDecision{Format: route.Format})
	_, _, _, ok := empty.next(false)
	require.False(t, ok)
	before = empty
	PreferPrefix(&empty, 2)
	require.Equal(t, before, empty, "an exhausted empty walk has no tried IDs")

	for _, accept := range []bool{false, true} {
		var eligibility Eligibility
		if !accept {
			eligibility.Scope = domain.TemplateScope{ID: 1, Mode: domain.TemplateExclude}
		}
		plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, Execution{}, eligibility)
		require.NoError(t, err)
		sel, _, err := s.ReserveFirst(&plan, &FirstReservation{})
		if accept {
			require.NoError(t, err)
			sel.Handle.Release()
			plan.AbandonLastAttempt()
		} else {
			require.ErrorIs(t, err, api.ErrTemplateExcluded)
			require.Nil(t, sel)
		}
		before := plan
		PreferPrefix(&plan, 2)
		require.Equal(t, before, plan)
	}

	publishAttemptDecision(s, route, &RouteDecision{Primary: ccPrimary(1),
		CacheDomainRing:     mustCacheDomainRing(t, []string{"private:1"}),
		CacheDomainAccounts: []CacheDomainAccount{{AccountID: 1, Domain: "private:1"}},
	})
	for _, hash := range []uint64{0, 3} {
		execution := Execution{HasAffinity: true, AffinityHash: hash}
		plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, execution, Eligibility{})
		require.NoError(t, err)
		before := plan
		PreferPrefix(&plan, 2)
		require.Equal(t, before, plan)
		first := FirstReservation{Prefer: true}
		sel, _, err := s.ReserveFirst(&plan, &first)
		require.NoError(t, err)
		require.True(t, first.Preferred)
		h := handleOf(t, sel)
		require.Equal(t, int(hash), slotIndexOf(h.pool, h.session))
		sel.Handle.Release()
	}
}

func TestChatCachePrefixSlotAllocs(t *testing.T) {
	s, route := newConversationSched(t, oauthAcc(1, 4))
	id := AttemptPlanIdentity{RequestID: "r"}
	base, err := s.NewAttemptPlan(id, route, Execution{}, Eligibility{})
	require.NoError(t, err)
	var plan AttemptPlan
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		plan = base
		PreferPrefix(&plan, 3)
	}))
	hash, mode := plan.slotChoice()
	require.Equal(t, slotPrefix, mode)
	require.Equal(t, uint64(3), hash)
	measure := func(hint bool) float64 {
		return testing.AllocsPerRun(1000, func() {
			p, err := s.NewAttemptPlan(id, route, Execution{}, Eligibility{})
			if err != nil {
				t.Fatal(err)
			}
			if hint {
				PreferPrefix(&p, 3)
			}
			sel, _, err := s.ReserveFirst(&p, &FirstReservation{})
			if err != nil {
				t.Fatal(err)
			}
			sel.Handle.Release()
		})
	}
	for _, busy := range []bool{false, true} {
		if busy {
			held := reserveOnceAffinity(t, s, route, 3)
			defer held.Handle.Release()
		}
		ordinary, hinted := measure(false), measure(true)
		t.Logf("busy=%t ordinary=%.0f hinted=%.0f allocs", busy, ordinary, hinted)
		require.LessOrEqual(t, hinted, ordinary)
		require.LessOrEqual(t, hinted, float64(reserveConversationBaseAllocs))
	}
}

func TestChatCachePrefixSlotStore(t *testing.T) {
	spy := newSlotStoreSpy()
	route := RouteRefFor(10, string(domain.FormatOpenAIResponses), "m")
	build := func() *Scheduler {
		return newSchedWithStore(t, spy, nil, newMemLoader(map[int64][]*domain.Account{10: {siwcAcc(1, 4)}}))
	}
	a, b := build(), build()
	require.Len(t, spy.getBatches(), 2)
	session := func(s *Scheduler, requestID string) string {
		t.Helper()
		plan, err := s.NewAttemptPlan(AttemptPlanIdentity{RequestID: requestID}, route, Execution{}, Eligibility{})
		require.NoError(t, err)
		PreferPrefix(&plan, 6)
		sel, _, err := s.ReserveAttempt(&plan)
		require.NoError(t, err)
		defer sel.Handle.Release()
		h := handleOf(t, sel)
		require.Same(t, s.View().static.identityPools.Lookup(1).Slot(2), h.session)
		require.True(t, h.session.Busy())
		parts := strings.SplitN(h.session.Key(), "|", 3) // installation | persistent session | local thread
		require.Len(t, parts, 3)
		require.Equal(t, "inst-siwc-1", parts[0])
		require.NotEmpty(t, parts[1])
		return parts[1]
	}
	require.Equal(t, session(a, "a"), session(b, "b"))
	require.Len(t, spy.getBatches(), 2)
	require.Empty(t, spy.touchBatches())
}
