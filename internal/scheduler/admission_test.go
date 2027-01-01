// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

func admissionTicket(t *testing.T) *admission.Ticket {
	t.Helper()
	ticket := admission.New(1).Begin(1, 1, 1, 1, 0)
	require.NotNil(t, ticket)
	t.Cleanup(func() { require.Nil(t, ticket.Close().Signal, "a won hint needs an explicit owner") })
	return ticket
}

func TestAdmissionCapacityOnly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limit  int
		busy   bool
		reason RejectionSet
	}{
		{"full", 1, true, RejectBusy}, {"cluster", 4, true, RejectBusy}, {"zero", 0, false, RejectBusy},
		{"disabled", 1, false, RejectHealth}, {"latched", 1, false, RejectHealth}, {"OPEN", 1, false, RejectHealth},
		{"supplier", 1, false, RejectSupplier}, {"stale", 1, false, RejectStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := acc(1, tpl(1, domain.FormatOpenAIChat, nil), tc.limit)
			s := newTestScheduler(t, []*domain.Account{a})
			route := RouteRefFor(10, string(domain.FormatOpenAIChat), "request-model")
			base := bindStalePlan(t, s, route, "admission")
			concSetCur(s, 1, 1)
			switch tc.name {
			case "cluster":
				// Local 2 < 4, but remote 1 + next 3 == 4 fails strict borrow.
				s.SetInstancesProvider(fixedN(2))
				concSetCur(s, 1, 2)
				s.concView.Store(&clusterView{accounts: map[admission.ResourceKey]concSnap{{ID: 1}: {total: 3, selfLast: 2, at: time.Now()}}})
			case "disabled":
				reuseByID(s, 1).runtime.state.Store(&accState{status: domain.StatusDisabled})
			case "latched":
				k := compilerLatchKeyFor(a)
				require.True(t, s.TryLatch(k.AccountID, k.Fingerprint, k.IdentityRevision))
			case "OPEN":
				k := compilerHealthKeyFor(a, domain.FormatOpenAIChat, route.Model)
				s.health = NewRuntimeHealth(nil, "self", nil, nil)
				s.health.view.Store(fixtureHealthView(0, map[HealthKey]healthEntry{k: {Key: k, State: StateOPEN}}))
			case "supplier":
				s.SetSupplierAdmission(&fakeSupplierAdmission{reject: map[int64]bool{1: true}})
			case "stale":
				m := s.Loader().(*memLoader)
				m.mu.Lock()
				m.byGroup[10][0].UpstreamKey = "changed"
				m.mu.Unlock()
				s.InvalidateGroup(10)
				s.compileOnce()
			}
			for _, watch := range []*admission.Ticket{nil, admissionTicket(t)} {
				plan := base
				first := FirstReservation{Prefer: true, Watch: watch, Busy: !tc.busy, PreferredBusy: true}
				sel, attempt, err := s.ReserveFirst(&plan, &first)
				require.ErrorIs(t, err, ErrAttemptsExhausted)
				require.Nil(t, sel)
				require.Zero(t, attempt)
				_, ok := plan.CurrentAttempt()
				require.False(t, ok)
				require.ErrorIs(t, err, tc.reason)
				require.EqualError(t, err, ErrAttemptsExhausted.Error())
				require.Equal(t, tc.busy, first.Busy)
				require.False(t, first.PreferredBusy, "Prefer without affinity cannot stop spill")
				if watch != nil {
					require.Equal(t, tc.busy, watch.Armed())
				}
				ri, ok := s.Runtime(1)
				require.True(t, ok)
				require.Nil(t, ri.LastUsedAt)
			}
		})
	}
	t.Run("missing action", func(t *testing.T) {
		s, plan := geminiDefaultPlan(t, 1, 0)
		concSetCur(s, 1, 1)
		first := FirstReservation{Watch: admissionTicket(t)}
		_, _, err := s.ReserveFirst(&plan, &first)
		require.ErrorIs(t, err, ErrFormatUnavailable)
		require.ErrorIs(t, err, api.ErrTransportUnsupported)
		require.False(t, first.Busy || first.Watch.Armed())
	})
	t.Run("free then busy tail past eight", func(t *testing.T) {
		tmpl := tpl(1, domain.FormatOpenAIChat, []string{"m"})
		var accounts []*domain.Account
		for i := int64(1); i <= 10; i++ {
			accounts = append(accounts, acc(i, tmpl, 1))
		}
		s := newTestScheduler(t, accounts)
		route := RouteRefFor(10, string(domain.FormatOpenAIChat), "m")
		publishAttemptDecision(s, route, &RouteDecision{Primary: ccPrimary(1, 2, 3, 4, 5, 6, 7, 8), Degraded: ccDegraded(9, 10)})
		for i := int64(1); i <= 9; i++ {
			concSetCur(s, i, 1)
		}
		base, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, Execution{MaxAttempts: 1}, Eligibility{})
		require.NoError(t, err)
		plan := base
		first := FirstReservation{Prefer: true}
		holder, got, err := s.ReserveFirst(&plan, &first)
		require.NoError(t, err)
		require.Equal(t, int64(10), holder.AccountID)
		require.Equal(t, uint8(1), got.Ordinal)
		require.False(t, first.Busy || first.PreferredBusy)
		first.Watch = admissionTicket(t)
		_, _, err = s.ReserveFirst(&base, &first)
		require.ErrorIs(t, err, ErrAttemptsExhausted)
		require.True(t, first.Busy && first.Watch.Armed())
		holder.Handle.Release()
		wake := first.Watch.Close()
		require.Equal(t, int64(10), wake.ID, "also watch the non-anchor tail")
		require.Equal(t, 1, wake.Limit)
		wake.Signal.Notify()
	})
}

func admissionAffinity(t *testing.T) (*Scheduler, RouteRef, Execution) {
	t.Helper()
	tmpl := tpl(1, domain.FormatOpenAIChat, []string{"m"})
	s := newTestScheduler(t, []*domain.Account{acc(1, tmpl, 1), acc(2, tmpl, 1), acc(3, tmpl, 1)})
	route := RouteRefFor(10, string(domain.FormatOpenAIChat), "m")
	ring := mustCacheDomainRing(t, []string{"a", "b"})
	publishAttemptDecision(s, route, &RouteDecision{
		Primary: ccPrimary(3, 1, 2), CacheDomainRing: ring,
		CacheDomainAccounts: []CacheDomainAccount{{AccountID: 1, Domain: "a"}, {AccountID: 2, Domain: "a"}, {AccountID: 3, Domain: "b"}},
	})
	return s, route, Execution{HasAffinity: true, AffinityHash: CacheAffinityHashForDomain(t, ring, "a")}
}

func TestAdmissionPreferred(t *testing.T) {
	s, route, exec := admissionAffinity(t)
	base, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, exec, Eligibility{})
	require.NoError(t, err)
	concSetCur(s, 1, 1)
	plan := base
	first := FirstReservation{Prefer: true}
	sel, _, err := s.ReserveFirst(&plan, &first)
	require.NoError(t, err)
	require.Equal(t, int64(2), sel.AccountID, "free preferred sibling beats spill")
	require.True(t, first.Preferred)
	require.False(t, first.Busy || first.PreferredBusy)

	miss := base
	_, _, err = s.ReserveFirst(&miss, &first)
	require.ErrorIs(t, err, ErrAttemptsExhausted)
	require.True(t, first.Busy && first.PreferredBusy)
	require.False(t, first.Preferred)
	miss = base
	first.Watch = admissionTicket(t)
	_, _, err = s.ReserveFirst(&miss, &first)
	require.ErrorIs(t, err, ErrAttemptsExhausted)
	require.True(t, first.Busy && first.PreferredBusy && first.Watch.Armed())
	ri, _ := s.Runtime(3)
	require.Nil(t, ri.LastUsedAt, "must stop before leasing spill")
	sel.Handle.Release()
	wake := first.Watch.Close()
	require.Equal(t, int64(2), wake.ID)
	wake.Signal.Notify()

	spill, next, err := s.ReserveAttempt(&plan)
	require.NoError(t, err)
	require.Equal(t, int64(3), spill.AccountID, "real failover keeps the spill tail")
	require.Equal(t, uint8(2), next.Ordinal)
	spill.Handle.Release()

	concSetCur(s, 2, 1)
	ordinary := base
	spill, _, err = s.ReserveFirst(&ordinary, &FirstReservation{})
	require.NoError(t, err)
	require.Equal(t, int64(3), spill.AccountID, "grace disabled")
	spill.Handle.Release()
	for _, accountID := range []int64{1, 2} {
		s.FailAccount(accountID)
	}
	first.Watch = nil
	spill, _, err = s.ReserveFirst(&base, &first)
	require.NoError(t, err)
	require.Equal(t, int64(3), spill.AccountID, "no eligible preferred candidate")
	require.False(t, first.Preferred, "losing eligibility during grace is a spill")
	require.False(t, first.Busy || first.PreferredBusy)
	spill.Handle.Release()
}

func TestAdmissionGrantConsumption(t *testing.T) {
	s, route, exec := admissionAffinity(t)
	base, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, exec, Eligibility{})
	require.NoError(t, err)
	issue := func(s *admission.Signal) *admission.Ticket {
		w := admissionTicket(t)
		w.Watch(admission.Target{ID: 1, Limit: 1, Signal: s})
		s.Released()
		require.True(t, w.Won(s))
		return w
	}
	signal := &reuseByID(s, 1).capacity.availability.Signal
	first := FirstReservation{Grant: issue(signal).Close().Signal}
	plan := base
	sel, _, err := s.ReserveFirst(&plan, &first)
	require.NoError(t, err)
	require.Nil(t, first.Grant, "the promoted account consumed its grant")
	require.False(t, signal.Pending(), "a success consumes the offer before caller cleanup")
	defer sel.Handle.Release()
	first.Grant = issue(signal).Close().Signal
	s.reserveHook = func() {
		s.reserveHook = nil
		require.False(t, signal.Pending(), "the full retry must consume its hint before a sibling reserves")
	}
	plan = base
	other, _, err := s.ReserveFirst(&plan, &first)
	require.NoError(t, err)
	require.EqualValues(t, 2, other.AccountID)
	require.Nil(t, first.Grant, "a still-full retry consumes the hint even if a sibling wins")
	require.False(t, signal.Pending(), "a full retry consumes the offer before caller cleanup")
	other.Handle.Release()
	unrelated := &admission.Signal{}
	first.Grant = issue(unrelated).Close().Signal
	first.Watch = admissionTicket(t)
	plan = base
	other, _, err = s.ReserveFirst(&plan, &first)
	require.NoError(t, err)
	require.Same(t, unrelated, first.Grant, "leave unrelated signals transferable")
	require.Same(t, &reuseByID(s, 2).capacity.availability.Signal, first.Reserved, "match the exact capacity on watched success")
	require.Nil(t, first.Watch.Close().Signal)
	other.Handle.Release()
	require.True(t, unrelated.Pending())
	first.Grant.Notify()
	require.False(t, unrelated.Pending())
}

func TestAdmissionWatchedSuccessConsumesHint(t *testing.T) {
	s := newTestScheduler(t, []*domain.Account{reentryAccount(41, 1)})
	signal := &reuseByID(s, 41).capacity.availability.Signal
	holder, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
	require.NoError(t, err)
	first := FirstReservation{Watch: admissionTicket(t)}
	_, _, err = s.ReserveFirst(reentryPlan(t, s, 10), &first)
	require.ErrorIs(t, err, RejectBusy)
	holder.Handle.Release()
	require.True(t, first.Watch.Won(signal))
	first.Watch.Recheck()
	sel, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &first)
	require.NoError(t, err)
	defer sel.Handle.Release()
	require.Same(t, signal, first.Reserved)
	require.False(t, signal.Pending(), "a watched success consumes the offer before Close")
	require.Nil(t, first.Watch.Close().Signal, "the consumed hint cannot be passed or settled twice")
}

func TestAdmissionPin(t *testing.T) {
	t.Run("canonical default bucket", func(t *testing.T) {
		s := newTestScheduler(t, []*domain.Account{acc(1, tpl(1, domain.FormatOpenAIResponses, nil), 1)})
		route := RouteRefFor(10, string(domain.FormatOpenAIResponses), "request-model")
		plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, Execution{}, Eligibility{})
		require.NoError(t, err)
		def, ok := s.View().DecisionView().Route(10, route.Format, "")
		require.True(t, ok)
		require.NotEmpty(t, def.RouteClassID)
		require.Equal(t, def.RouteClassID, plan.CanonicalClass())
		require.True(t, plan.BindingOnly())
	})
	t.Run("mixed lanes", func(t *testing.T) {
		for _, tc := range []struct {
			primary, explore, degraded credential.Type
			binding                    bool
		}{
			{credential.TypeAPIKey, credential.TypeCustom, "", true},
			{credential.TypeCodexOAuth, credential.TypeAPIKey, credential.TypeCustom, false},
			{credential.TypeAPIKey, credential.TypeBPS, credential.TypeCustom, false},
			{credential.TypeAPIKey, credential.TypeCustom, credential.TypeCodexPAT, false},
		} {
			d := &RouteDecision{
				Primary: ccPrimary(1), Degraded: ccDegraded(3),
				Explore: ExploreDecision{Ordered: ccExplore(2), Weights: map[int64]int{2: 1}, Cumulative: []uint64{1}, Total: 1},
			}
			d.Primary[0].PlanKey = planKeyWithType(tc.primary)
			d.Explore.Ordered[0].PlanKey = planKeyWithType(tc.explore)
			d.Degraded[0].PlanKey = planKeyWithType(tc.degraded)
			plan := mustNewAttemptPlan(t, AttemptPlanIdentity{}, d)
			require.Equal(t, tc.binding, plan.BindingOnly(), "%+v", tc)
		}
		require.False(t, (&AttemptPlan{}).BindingOnly())
	})
	t.Run("CAS losses with headroom are neither stale nor full", func(t *testing.T) {
		// Exercise the terminal decision directly, without racing the two CASes.
		first := FirstReservation{Pin: &AdmissionPin{AccountID: 3, Fingerprint: "fp", IdentityRevision: 1}, Watch: admissionTicket(t)}
		first.noteMiss(&AttemptPlan{}, &accountCapacity{}, 4, false)
		require.True(t, first.Contended)
		require.False(t, first.Busy || first.PreferredBusy || first.Watch.Armed())
	})
	t.Run("exact before CAS", func(t *testing.T) {
		s, route, exec := admissionAffinity(t)
		exec.MaxAttempts = 1
		fp, err := candidateFingerprint(&reuseByID(s, 3).static.Load().acc)
		require.NoError(t, err)
		pin := AdmissionPin{AccountID: 3, Fingerprint: fp, IdentityRevision: 1}
		first := FirstReservation{Pin: &pin, Prefer: true}
		base, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, exec, Eligibility{})
		require.NoError(t, err)
		plan := base
		holder, _, err := s.ReserveFirst(&plan, &first)
		require.NoError(t, err)
		require.Equal(t, int64(3), holder.AccountID)
		for _, bad := range []AdmissionPin{
			{AccountID: 99, Fingerprint: fp, IdentityRevision: 1},
			{AccountID: 3, Fingerprint: "wrong", IdentityRevision: 1},
			{AccountID: 3, Fingerprint: fp, IdentityRevision: 2},
		} {
			miss := base
			f := FirstReservation{Pin: &bad, Watch: admissionTicket(t), Contended: true}
			_, _, err = s.ReserveFirst(&miss, &f)
			require.ErrorIs(t, err, ErrAttemptsExhausted)
			require.False(t, f.Busy || f.Contended || f.Watch.Armed(), "stale pin is not busy or contended")
		}
		first.Watch = admissionTicket(t)
		miss := base
		_, _, err = s.ReserveFirst(&miss, &first)
		require.ErrorIs(t, err, ErrAttemptsExhausted)
		require.True(t, first.Busy && first.Watch.Armed())
		require.False(t, first.PreferredBusy)
		holder.Handle.Release()
		wake := first.Watch.Close()
		require.Equal(t, int64(3), wake.ID)
		first.Watch, first.Grant = nil, wake.Signal
		fresh, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, exec, Eligibility{})
		require.NoError(t, err)
		sel, got, err := s.ReserveFirst(&fresh, &first)
		require.NoError(t, err)
		require.Equal(t, pin.AccountID, sel.AccountID)
		require.Nil(t, first.Grant)
		require.False(t, wake.Signal.Pending())
		require.Equal(t, uint8(1), got.Ordinal)
		require.Nil(t, got.PreviousAttemptID)
		sel.Handle.Release()
		for _, other := range []int64{1, 2} {
			ri, _ := s.Runtime(other)
			require.Nil(t, ri.LastUsedAt)
			require.Zero(t, ri.Concurrency)
		}
	})
}

func TestAdmissionRelease(t *testing.T) {
	s, route := newConversationSched(t, codexAcc(1, domain.FormatOpenAIResponses, "m", 1, "inst"))
	holder := reserveOnce(t, s, route, false)
	old := reuseByID(s, 1)
	m := s.Loader().(*memLoader)
	m.mu.Lock()
	m.byGroup[10][0].UpstreamKey = "changed"
	m.mu.Unlock()
	s.InvalidateGroup(10)
	s.compileOnce()
	require.NotSame(t, old, reuseByID(s, 1), "reload must replace the static leaf")
	watch := func() *admission.Ticket {
		plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, Execution{}, Eligibility{})
		require.NoError(t, err)
		first := FirstReservation{Watch: admissionTicket(t)}
		_, _, err = s.ReserveFirst(&plan, &first)
		require.ErrorIs(t, err, ErrAttemptsExhausted)
		require.True(t, first.Watch.Armed())
		return first.Watch
	}
	one, two := watch(), watch()
	holder.Handle.Release()
	select {
	case <-one.Ready():
	default:
		t.Fatal("old lease did not wake current account")
	}
	require.Zero(t, concCur(s, 1))
	requirePoolIdle(t, s.View().static.identityPools.Pools[1])
	wake := one.Close()
	require.Same(t, &reuseByID(s, 1).capacity.availability.Signal, wake.Signal)
	next := reserveOnce(t, s, route, false)
	wake.Signal.Settled()
	require.Same(t, s.View().static.identityPools.Pools[1].Slot(0), handleOf(t, next).session)
	holder.Handle.Release()
	require.Equal(t, int64(1), concCur(s, 1))
	select {
	case <-two.Ready():
		t.Fatal("duplicate release woke another waiter")
	default:
	}
	next.Handle.Release()
	wake = two.Close()
	require.Equal(t, int64(1), wake.ID)
	wake.Signal.Notify()
}

func TestAdmissionConcurrentCapacity(t *testing.T) {
	s := newTestScheduler(t, []*domain.Account{concChatAcc(1, 1)})
	base, err := s.NewAttemptPlan(AttemptPlanIdentity{}, RouteRefFor(10, string(domain.FormatOpenAIChat), "gpt-4o"), Execution{}, Eligibility{})
	require.NoError(t, err)
	type result struct {
		sel  *Selection
		busy bool
		err  error
	}
	const n = 16
	start := make(chan struct{})
	results := make(chan result, n)
	for range n {
		go func() {
			plan, first := base, FirstReservation{}
			<-start
			sel, _, err := s.ReserveFirst(&plan, &first)
			results <- result{sel, first.Busy, err}
		}()
	}
	close(start)
	deadline := time.After(5 * time.Second)
	var winner *Selection
	for range n {
		select {
		case r := <-results:
			if r.err == nil {
				require.Nil(t, winner)
				winner = r.sel
				continue
			}
			require.ErrorIs(t, r.err, ErrAttemptsExhausted)
			require.True(t, r.busy, "winner holds the single slot until all scans finish")
		case <-deadline:
			t.Fatal("capacity scan blocked")
		}
	}
	require.NotNil(t, winner)
	winner.Handle.Release()
}

func TestAdmissionAllocs(t *testing.T) {
	s, route, exec := admissionAffinity(t)
	for _, prefer := range []bool{false, true} {
		exec.HasAffinity = prefer
		measure := func(enabled bool) float64 {
			return testing.AllocsPerRun(1000, func() {
				plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, exec, Eligibility{})
				if err != nil {
					t.Fatal(err)
				}
				var sel *Selection
				if enabled {
					sel, _, err = s.ReserveFirst(&plan, &FirstReservation{Prefer: prefer})
				} else {
					sel, _, err = s.ReserveAttempt(&plan)
				}
				if err != nil {
					t.Fatal(err)
				}
				sel.Handle.Release()
			})
		}
		base, enabled := measure(false), measure(true)
		t.Logf("prefer=%t ordinary=%.0f enabled=%.0f allocs", prefer, base, enabled)
		require.Equal(t, base, enabled)
	}
}
