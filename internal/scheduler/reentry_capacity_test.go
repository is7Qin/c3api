// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/domain"
)

const reentryBinding int64 = 1<<40 + 8

func reentryAccount(id int64, limit int) *domain.Account {
	a := codexAcc(id, domain.FormatOpenAIResponses, "m", limit, "inst")
	a.Ext.AccountID, a.Ext.BindingID = id, reentryBinding
	a.Ext.CredentialType = a.Template.CredentialType
	return a
}

func reentryPlan(t *testing.T, s *Scheduler, gid int64) *AttemptPlan {
	t.Helper()
	plan, err := s.NewAttemptPlan(AttemptPlanIdentity{RequestID: "reentry"}, RouteRefFor(gid, string(domain.FormatOpenAIResponses), "m"), Execution{MaxAttempts: 3}, Eligibility{})
	require.NoError(t, err)
	return &plan
}

func publishReentry(t *testing.T, s *Scheduler, rows ...*domain.Account) {
	t.Helper()
	m := s.Loader().(*memLoader)
	m.byGroup[10] = rows
	require.NoError(t, s.InvalidateAllSync())
	s.compileOnce()
}

func TestReentryCapacity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gaps    int
		pending bool
	}{
		{"direct", 0, false}, {"one empty root", 1, false}, {"multiple empty roots", 3, false}, {"superseded pending", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestScheduler(t, []*domain.Account{reentryAccount(41, 1)})
			first := reuseByID(s, 41)
			oldPlan := reentryPlan(t, s, 10)
			old, attempt, err := s.ReserveFirst(oldPlan, &FirstReservation{})
			require.NoError(t, err)
			defer old.Handle.Release()
			for range tc.gaps {
				publishReentry(t, s)
				require.Empty(t, s.View().ByID())
			}
			if tc.pending {
				m := s.Loader().(*memLoader)
				m.byGroup[10] = nil
				require.NoError(t, s.InvalidateAllSync())
				m.byGroup[10] = []*domain.Account{reentryAccount(8, 1)}
				s.InvalidateGroup(10)
				require.Same(t, first, reuseByID(s, 41))
				require.Same(t, first.capacity, s.publisher.pending.byID[8].capacity)
				require.NotSame(t, first.runtime, s.publisher.pending.byID[8].runtime)
			}
			publishReentry(t, s, reentryAccount(7, 1))
			secondWhileOldHeld, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
			require.Nil(t, secondWhileOldHeld)
			require.ErrorIs(t, err, RejectBusy)
			publishReentry(t, s, reentryAccount(3, 1))
			third := reuseByID(s, 3)
			firstCapacity, thirdCapacity := first.capacity, third.capacity
			firstRuntime, thirdRuntime := first.runtime, third.runtime
			require.Same(t, firstCapacity, thirdCapacity)
			require.NotSame(t, firstRuntime, thirdRuntime)
			ri, ok := s.Runtime(3)
			require.True(t, ok)
			require.EqualValues(t, 1, ri.Concurrency)
			require.Nil(t, ri.LastUsedAt)
			require.EqualValues(t, 1, s.Runtimes()[0].Concurrency)
			old.Handle.Release()
			old.Handle.Release()
			require.Equal(t, int64(0), firstCapacity.concurrency.Load())
			_, _, err = s.ReservePrevious(oldPlan)
			require.ErrorIs(t, err, ErrAttemptsExhausted)
			require.Equal(t, attempt.Ordinal, oldPlan.ordinal)
			pin := AdmissionPin{AccountID: 41, IdentityRevision: attempt.IdentityRevision, Fingerprint: attempt.CandidateFingerprint}
			stale := FirstReservation{Pin: &pin, Watch: admissionTicket(t)}
			_, _, err = s.ReserveFirst(reentryPlan(t, s, 10), &stale)
			require.ErrorIs(t, err, ErrAttemptsExhausted)
			require.False(t, stale.Busy || stale.Watch.Armed())
			next, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
			require.NoError(t, err)
			require.EqualValues(t, 3, next.AccountID)
			next.Handle.Release()
		})
	}
}

func TestReentryWaitPositions(t *testing.T) {
	s := newTestScheduler(t, []*domain.Account{reentryAccount(41, 1)})
	oldPlan := reentryPlan(t, s, 10)
	old, _, err := s.ReserveAttempt(oldPlan)
	require.NoError(t, err)
	old.Handle.Release()
	q := admission.New(4)
	delay := q.BeginDelay(1, 1, 0, 0, 10, PreviousTarget(oldPlan))
	require.NotNil(t, delay)
	publishReentry(t, s, reentryAccount(7, 1))
	newPlan := reentryPlan(t, s, 10)
	next, _, err := s.ReserveAttempt(newPlan)
	require.NoError(t, err)
	defer next.Handle.Release()
	watch := q.Begin(2, 2, 0, 0, 12)
	first := FirstReservation{Watch: watch}
	_, _, err = s.ReserveFirst(reentryPlan(t, s, 10), &first)
	require.ErrorIs(t, err, RejectBusy)
	require.True(t, first.Busy)
	require.False(t, watch.Armed(), "the old delay already holds the binding's only waiting position")
	watch.Close()
	require.Nil(t, q.BeginDelay(3, 3, 0, 0, 0, PreviousTarget(newPlan)))
	require.Zero(t, delay.Close())
	oldPlan.AbandonLastAttempt()
	require.Zero(t, PreviousTarget(oldPlan))
	delay = q.BeginDelay(3, 3, 0, 0, 0, PreviousTarget(newPlan))
	require.NotNil(t, delay)
	delay.Close()
	waiting, bytes := q.Depth()
	require.Zero(t, waiting)
	require.Zero(t, bytes)
}

func TestReentryCapacityGroupLimits(t *testing.T) {
	old := reentryAccount(41, 1)
	l := newT1Loader(map[int64][]*domain.Account{10: {old}, 20: {old}})
	s := newSchedWithCfg(t, testCfg(), l)
	one, _, err := s.ReserveAttempt(reentryPlan(t, s, 20))
	require.NoError(t, err)
	defer one.Handle.Release()
	l.reset()
	newA := reentryAccount(7, 2)
	l.byGroup[10], l.byGroup[20] = []*domain.Account{newA}, []*domain.Account{newA}
	s.InvalidateGroups([]int64{20, 10, 20})
	require.Equal(t, 1, l.fullCount(), "B owned by another A requires an authoritative scan")
	s.compileOnce()
	two, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
	require.NoError(t, err)
	defer two.Handle.Release()
	_, _, err = s.ReserveAttempt(reentryPlan(t, s, 20))
	require.ErrorIs(t, err, RejectBusy)
	l.reset()
	l.byGroup[10], l.byGroup[20] = nil, []*domain.Account{reentryAccount(7, 1)}
	s.InvalidateGroups([]int64{20, 10})
	s.compileOnce()
	require.Zero(t, l.fullCount())
	require.EqualValues(t, 2, concCur(s, 7))
	two.Handle.Release()
	_, _, err = s.ReserveAttempt(reentryPlan(t, s, 20))
	require.ErrorIs(t, err, RejectBusy)
	one.Handle.Release()
	winner, _, err := s.ReserveAttempt(reentryPlan(t, s, 20))
	require.NoError(t, err)
	winner.Handle.Release()
}

func TestReentryCapacityLastMembership(t *testing.T) {
	original := reentryAccount(41, 1)
	other := acc(2, tpl(2, domain.FormatOpenAIChat, nil), 1)
	l := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {original}, 20: {other}})}
	s := newSchedWithCfg(t, testCfg(), l)
	before, gen := s.View(), s.accounts.gen
	failed := reentryAccount(41, 2)
	failed.FailedAt = new(time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))
	l.byGroup[10], l.byGroup[20] = []*domain.Account{failed}, nil
	// Losing the last edge requires an authoritative load. It exposes a B
	// conflict invisible to both group reads. No earlier fold may survive.
	l.ungrouped = []*domain.Account{reentryAccount(7, 1)}
	s.InvalidateGroups([]int64{10, 20})
	require.True(t, s.reloadRequired)
	require.Nil(t, s.publisher.pending)
	require.Same(t, before, s.View())
	require.Equal(t, gen, s.accounts.gen)
	ri, _ := s.Runtime(41)
	require.Equal(t, domain.StatusActive, ri.Status)
}

func TestReentryCapacityPartialGroups(t *testing.T) {
	a := reentryAccount(41, 1)
	l := newT1Loader(map[int64][]*domain.Account{10: {a}, 20: {a}})
	s := newSchedWithCfg(t, testCfg(), l)
	old := reuseByID(s, 41)
	lease, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
	require.NoError(t, err)
	defer lease.Handle.Release()
	l.byGroup[10], l.failGroup[20] = nil, true
	s.InvalidateGroups([]int64{20, 10})
	partial := s.publisher.pending
	require.NotNil(t, partial)
	require.True(t, s.reloadRequired)
	stripped := partial.groups[20].accounts[0]
	require.NotSame(t, old, stripped)
	require.Same(t, old.runtime, stripped.runtime)
	require.Same(t, old.capacity, stripped.capacity)
	require.Same(t, stripped, partial.bindings[reentryBinding])
	// A conflicting second batch cannot discard a valid pending root or
	// mutate its runtime, even when the authoritative fallback fails.
	l.byGroup[10], l.failFull = []*domain.Account{reentryAccount(7, 1)}, true
	s.InvalidateGroup(10)
	require.Same(t, partial, s.publisher.pending)
	require.True(t, s.reloadRequired)
	s.compileOnce()
	_, _, err = s.ReserveAttempt(reentryPlan(t, s, 20))
	require.ErrorIs(t, err, RejectBusy)
}

func TestReentryCapacityPendingOnly(t *testing.T) {
	m := newMemLoader(map[int64][]*domain.Account{10: nil})
	s := newSched(t, m)
	m.byGroup[10] = []*domain.Account{reentryAccount(41, 1)}
	s.InvalidateGroup(10)
	first := s.publisher.pending.byID[41]
	m.byGroup[10] = []*domain.Account{reentryAccount(7, 1)}
	require.NoError(t, s.InvalidateAllSync())
	next := s.publisher.pending.byID[7]
	require.Same(t, first.capacity, next.capacity)
	require.NotSame(t, first.runtime, next.runtime)
	publishReentry(t, s)
	require.Empty(t, s.View().static.draining, "a never-published binding has no last possible lease")
}

func TestReentryCapacityConcurrent(t *testing.T) {
	s := newTestScheduler(t, []*domain.Account{reentryAccount(41, 1)})
	old, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
	require.NoError(t, err)
	publishReentry(t, s, reentryAccount(7, 1))
	for _, want := range []int{0, 1} {
		start := make(chan struct{})
		results := make(chan *Selection, 16)
		for range cap(results) {
			p := reentryPlan(t, s, 10)
			go func() {
				<-start
				winner, _, _ := s.ReserveFirst(p, &FirstReservation{})
				results <- winner
			}()
		}
		close(start)
		var winners []*Selection
		deadline := time.After(5 * time.Second)
		for range cap(results) {
			select {
			case winner := <-results:
				if winner != nil {
					winners = append(winners, winner)
				}
			case <-deadline:
				t.Fatal("reservation wave did not finish")
			}
		}
		require.Len(t, winners, want)
		for _, winner := range winners {
			winner.Handle.Release()
		}
		old.Handle.Release()
	}
	require.Zero(t, concCur(s, 7))
}

func TestReentryWaitPositionsHandoff(t *testing.T) {
	s := newTestScheduler(t, []*domain.Account{reentryAccount(41, 3)})
	var holders []*Selection
	for range 3 {
		sel, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
		require.NoError(t, err)
		holders = append(holders, sel)
		defer sel.Handle.Release()
	}
	q := admission.New(3)
	watch := func(id int64) *admission.Ticket {
		w := q.Begin(id, id, 0, 0, 10)
		for pass := range 2 {
			if pass == 1 {
				w.Recheck()
			}
			first := FirstReservation{Watch: w}
			_, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &first)
			require.ErrorIs(t, err, RejectBusy)
			require.True(t, w.Armed())
		}
		return w
	}
	one := watch(1)
	for range 3 {
		publishReentry(t, s)
	}
	publishReentry(t, s, reentryAccount(7, 3))
	two := watch(2)
	holders[0].Handle.Release()
	hint := one.Close()
	require.NotNil(t, hint.Signal)
	hint.Signal.Notify()
	select {
	case <-two.Ready():
	default:
		t.Fatal("unused hint from the old waiter was not passed on")
	}
	grant := two.Close()
	require.Same(t, hint.Signal, grant.Signal)
	first := FirstReservation{Grant: grant.Signal}
	sel, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &first)
	require.NoError(t, err)
	require.Nil(t, first.Grant)
	require.False(t, grant.Signal.Pending())
	cancelled := watch(3)
	require.Zero(t, cancelled.Close())
	sel.Handle.Release()
	waiting, bytes := q.Depth()
	require.Zero(t, waiting)
	require.Zero(t, bytes)
}

func TestReentryWaitPositionsRollback(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		grant, matched, other bool
	}{
		{"Grant", true, true, false},
		{"Recheck", false, true, false},
		{"FirstWinOnRollback", false, false, false},
		{"OtherGrant", true, false, true},
		{"OtherWatch", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestScheduler(t, []*domain.Account{reentryAccount(41, 5)})
			signal := &reuseByID(s, 41).capacity.availability.Signal
			var holders [5]*Selection
			for i := range holders {
				sel, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
				require.NoError(t, err)
				holders[i] = sel
				defer sel.Handle.Release()
			}
			q := admission.New(4)
			var tickets [3]*admission.Ticket
			for i := range tickets {
				tickets[i] = q.Begin(1, 1, 0, 0, 10)
				_, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &FirstReservation{Watch: tickets[i]})
				require.ErrorIs(t, err, RejectBusy)
				require.True(t, tickets[i].Armed())
			}
			holders[0].Handle.Release()
			retry, next := tickets[0], tickets[1]
			if !tc.matched {
				// Someone else owns this signal's offer. It cannot stand in for
				// the retrying ticket's own winner.
				retry, next = tickets[1], tickets[2]
			}
			var other *admission.Ticket
			if tc.other {
				target := admission.Target{Signal: new(admission.Signal), ID: 9, Limit: 3}
				other = q.Begin(2, 2, 0, 0, 10)
				retry.Watch(target)
				other.Watch(target)
				target.Signal.Released()
			}
			var first FirstReservation
			if tc.grant {
				first.Grant = retry.Close().Signal
				require.NotNil(t, first.Grant)
			} else {
				retry.Recheck()
				first.Watch = retry
			}
			s.reserveHook = func() { publishReentry(t, s, reentryAccount(7, 5)) }
			sel, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &first)
			require.ErrorIs(t, err, RejectStale)
			require.Nil(t, sel)
			require.False(t, first.Busy)
			require.EqualValues(t, 4, concCur(s, 7))

			// Mirror waitFirst: a stale reservation leaves its hint transferable.
			grant := first.Grant
			if first.Watch != nil {
				grant = retry.Close().Signal
				require.NotSame(t, first.Reserved, grant)
			}
			require.NotNil(t, grant)
			grant.Notify()
			if other != nil {
				require.Same(t, grant, other.Close().Signal, "unused hint on another signal must transfer")
				grant.Settled()
				require.False(t, grant.Pending())
			}
			select {
			case <-next.Ready():
			default:
				t.Fatal("rollback left the next ticket asleep")
			}
			if tc.matched {
				select {
				case <-tickets[2].Ready():
					t.Fatal("one vacant slot woke two successors")
				default:
				}
				require.Zero(t, tickets[2].Close())
			} else {
				require.Same(t, signal, tickets[0].Close().Signal)
				signal.Settled()
			}
			require.Same(t, signal, next.Close().Signal)
			signal.Settled()
			require.False(t, signal.Pending())
			waiting, bytes := q.Depth()
			require.Zero(t, waiting)
			require.Zero(t, bytes)
		})
	}
}

func TestReentryWaitPositionsRollbackLateHint(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		limit, held, waiters, vacancies int
		viaX                            bool // FIFO: W0, [X,] W1, W2, W3 [, W4]
	}{
		{"IndependentRelease", 7, 7, 4, 2, false},
		{"UnsettledGrant", 7, 7, 4, 2, false},
		{"TransferredHint", 7, 7, 4, 1, false},
		{"BorrowedHint", 8, 7, 4, 1, false},
		{"TransferThenRelease", 9, 9, 5, 2, false},
		{"ReleaseThenTransfer", 9, 9, 5, 2, false},
		{"SpentW0PassX", 9, 9, 5, 2, true},
		{"PassW0KeepX", 9, 9, 5, 2, true},
		{"ReserveBelowCeiling", 9, 9, 5, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestScheduler(t, []*domain.Account{reentryAccount(41, tc.limit)})
			signal := &reuseByID(s, 41).capacity.availability.Signal
			holders := make([]*Selection, tc.held)
			for i := range holders {
				sel, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
				require.NoError(t, err)
				holders[i] = sel
			}
			if tc.limit > tc.held { // With a fresh view even remote=0 requires local < limit.
				s.SetInstancesProvider(fixedN(2))
				_, client := newConcTestRedis(t)
				NewConcSyncWorker(s, client, "local", nil).tick(t.Context())
			}
			q := admission.New(tc.waiters)
			busy := func(w *admission.Ticket) {
				t.Helper()
				_, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &FirstReservation{Watch: w})
				require.ErrorIs(t, err, RejectBusy)
				require.True(t, w.Armed())
			}
			pos := 1
			if tc.viaX {
				pos = 2 // FIFO: W0, X, W1, W2, W3
			}
			tickets := make([]*admission.Ticket, tc.waiters)
			for i := range tickets {
				w := q.Begin(1, 1, 0, 0, 10)
				require.NotNil(t, w)
				tickets[i] = w
				busy(w)
				if i != pos { // W1 pauses between registration and recheck.
					w.Recheck()
					busy(w)
				}
			}
			ready := func(w *admission.Ticket) bool {
				select {
				case <-w.Ready():
					return true
				default:
					return false
				}
			}
			holders[0].Handle.Release()
			grant := tickets[0].Close().Signal
			require.Same(t, signal, grant)
			w1, successors := tickets[pos], tickets[pos+1:]
			w1.Recheck()
			first := FirstReservation{Watch: w1}
			take := func(hint *admission.Signal, id int64) *Selection {
				t.Helper()
				require.Same(t, signal, hint)
				retry := FirstReservation{Grant: hint}
				sel, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &retry)
				require.NoError(t, err)
				require.Equal(t, id, sel.AccountID)
				require.Nil(t, retry.Grant)
				return sel
			}
			var retry FirstReservation
			spendW0 := func() {
				t.Helper()
				retry.Grant = grant
				_, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &retry)
				require.ErrorIs(t, err, RejectBusy)
				require.Nil(t, retry.Grant)
			}
			var x *admission.Signal
			wakeX := func() {
				t.Helper()
				holders[1].Handle.Release()
				x = tickets[1].Close().Signal
				require.Same(t, signal, x)
				require.False(t, ready(w1))
			}
			if tc.name == "ReserveBelowCeiling" {
				wakeX()
			}
			s.reserveHook = func() {
				s.reserveHook = nil
				require.False(t, ready(w1))
				switch tc.name {
				case "IndependentRelease", "UnsettledGrant":
					spendW0()
					if tc.name == "IndependentRelease" {
						grant = retry.Grant
					}
					holders[1].Handle.Release()
				case "TransferredHint", "BorrowedHint":
					grant.Notify()
				case "TransferThenRelease":
					grant.Notify()
					require.True(t, ready(w1))
					holders[1].Handle.Release()
				case "ReleaseThenTransfer":
					holders[1].Handle.Release()
					require.True(t, ready(w1))
					grant.Notify()
				case "SpentW0PassX":
					spendW0()
					wakeX()
					x.Notify()
					x = nil
				case "PassW0KeepX":
					wakeX()
					grant.Notify()
				case "ReserveBelowCeiling":
					require.EqualValues(t, 8, concCur(s, 41), "W1 did not fill the last slot")
					xSel := take(x, 41)
					x = nil
					spendW0()
					grant = retry.Grant
					holders[2].Handle.Release()
					holders[2] = xSel
				}
				require.True(t, ready(w1), "W1 wins only after its CAS")
				require.Equal(t, tc.name == "TransferThenRelease" || tc.name == "ReleaseThenTransfer", ready(successors[0]))
				publishReentry(t, s, reentryAccount(7, tc.limit))
			}
			sel, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &first)
			require.ErrorIs(t, err, RejectStale)
			require.Nil(t, sel)
			require.False(t, first.Busy)
			require.EqualValues(t, tc.held-tc.vacancies, concCur(s, 7))
			switch tc.name {
			case "UnsettledGrant", "SpentW0PassX":
				require.Same(t, signal, grant, "W0's owner is still paused after the full retry")
				grant = retry.Grant // waitFirst takes back only an unspent grant
				require.Nil(t, grant)
			case "IndependentRelease", "ReserveBelowCeiling":
				require.Nil(t, grant)
			}
			want := tc.vacancies
			if x != nil {
				want-- // X holds one of the openings until it retries.
			}
			lastAlreadyAwake := ready(successors[want-1])
			unused := w1.Close().Signal
			require.Same(t, signal, unused)
			require.Nil(t, first.Reserved)
			unused.Notify()

			for i, w := range successors {
				require.Equal(t, i < want, ready(w), "%d vacancies, unexpected readiness of W%d", tc.vacancies, i+2)
				if i >= want {
					require.Zero(t, w.Close())
				}
			}
			require.False(t, lastAlreadyAwake, "the last hint should come from W1's handoff")
			for i := range tc.vacancies {
				hint := x
				if i < want {
					hint = successors[i].Close().Signal
				}
				holders[i] = take(hint, 7)
			}
			require.EqualValues(t, tc.held, concCur(s, 7))
			require.False(t, signal.Pending())
			// All positions on B must be available again, not just process slots.
			target := admission.Target{ID: reentryBinding, Kind: admission.BindingResource, Limit: tc.held}
			for i := range tickets {
				tickets[i] = q.BeginDelay(1, 1, tc.held, tc.held, 10, target)
				require.NotNil(t, tickets[i])
			}
			for _, w := range tickets {
				require.Zero(t, w.Close())
			}
			waiting, bytes := q.Depth()
			require.Zero(t, waiting)
			require.Zero(t, bytes)
			for _, sel := range holders {
				sel.Handle.Release()
			}
			require.Zero(t, concCur(s, 7))
		})
	}
}

func TestReentryWaitPositionsReleaseUsesPublishedLimit(t *testing.T) {
	s := newTestScheduler(t, []*domain.Account{reentryAccount(41, 3)})
	take := func(grant *admission.Signal) *Selection {
		t.Helper()
		first := FirstReservation{Grant: grant}
		sel, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &first)
		require.NoError(t, err)
		require.Nil(t, first.Grant)
		t.Cleanup(sel.Handle.Release)
		return sel
	}
	one, two := take(nil), take(nil)
	take(nil)
	q := admission.New(2)
	a, b := q.Begin(1, 1, 0, 0, 0), q.Begin(2, 2, 0, 0, 0)
	for _, w := range []*admission.Ticket{a, b} {
		_, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &FirstReservation{Watch: w})
		require.ErrorIs(t, err, RejectBusy)
		require.True(t, w.Armed())
	}
	publishReentry(t, s, reentryAccount(7, 5))
	take(nil)
	take(nil)
	s.Loader().(*memLoader).byGroup[10] = []*domain.Account{reentryAccount(7, 1)}
	require.NoError(t, s.InvalidateAllSync()) // staged but not published
	one.Handle.Release()
	two.Handle.Release()
	signal := &reuseByID(s, 7).capacity.availability.Signal
	require.True(t, a.Won(signal) && b.Won(signal), "old leases and old waiters must observe both new openings")
	take(a.Close().Signal)
	take(b.Close().Signal)
	require.EqualValues(t, 5, concCur(s, 7))
	require.False(t, signal.Pending())
}

func TestReentryWaitPositionsRollbackOverlappingGrant(t *testing.T) {
	for _, order := range []string{"ConfirmX", "RollbackX", "RollbackXFirst"} {
		t.Run(order, func(t *testing.T) {
			s := newTestScheduler(t, []*domain.Account{reentryAccount(41, 9)})
			resource := reuseByID(s, 41).capacity
			signal := &resource.availability.Signal
			take := func(grant *admission.Signal) *Selection {
				t.Helper()
				retry := FirstReservation{Grant: grant}
				sel, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &retry)
				require.NoError(t, err)
				require.Nil(t, retry.Grant)
				t.Cleanup(sel.Handle.Release)
				return sel
			}
			var holders [9]*Selection
			for i := range holders {
				holders[i] = take(nil)
			}
			q := admission.New(5)
			var tickets [5]*admission.Ticket // FIFO: W0, X, W1, W2, W3
			for i := range tickets {
				w := q.Begin(1, 1, 0, 0, 10)
				require.NotNil(t, w)
				tickets[i] = w
				_, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &FirstReservation{Watch: w})
				require.ErrorIs(t, err, RejectBusy)
				require.True(t, w.Armed())
			}
			grant := func(i int) *admission.Signal {
				t.Helper()
				select {
				case <-tickets[i].Ready():
				default:
					t.Fatalf("ticket %d still asleep with %d/9 occupied", i, resource.concurrency.Load())
				}
				hint := tickets[i].Close().Signal
				require.Same(t, signal, hint)
				return hint
			}
			holders[0].Handle.Release()
			w0 := FirstReservation{Grant: grant(0)}
			holders[1].Handle.Release()
			x := FirstReservation{Grant: grant(1)}
			tickets[2].Recheck()
			w1 := FirstReservation{Watch: tickets[2]}

			// Pause each scan after its CAS and before the single final root check.
			entered := make(chan chan struct{}, 2)
			s.reserveHook = func() {
				resume := make(chan struct{})
				entered <- resume
				select {
				case <-resume:
				case <-t.Context().Done():
				}
			}
			pause := func(first *FirstReservation) func() (*Selection, error) {
				t.Helper()
				plan := reentryPlan(t, s, 10)
				var sel *Selection
				var err error
				done := make(chan struct{})
				go func() {
					sel, _, err = s.ReserveFirst(plan, first)
					close(done)
				}()
				var resume chan struct{}
				select {
				case resume = <-entered:
				case <-time.After(5 * time.Second):
					t.Fatal("reservation did not reach confirmation")
				}
				return func() (*Selection, error) {
					t.Helper()
					close(resume)
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Fatal("reservation did not finish")
					}
					return sel, err
				}
			}
			finishW1 := pause(&w1)
			require.EqualValues(t, 8, resource.concurrency.Load())
			publishReentry(t, s, reentryAccount(7, 9))
			finishX := pause(&x)
			s.reserveHook = nil
			require.EqualValues(t, 9, resource.concurrency.Load())
			_, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &w0)
			require.ErrorIs(t, err, RejectBusy)
			require.Nil(t, w0.Grant)
			holders[2].Handle.Release()
			require.True(t, w1.Watch.Won(signal))
			if order != "ConfirmX" {
				publishReentry(t, s, reentryAccount(3, 9))
			}
			completeX := func() {
				sel, err := finishX()
				if order == "ConfirmX" {
					require.NoError(t, err)
					require.EqualValues(t, 7, sel.AccountID)
					require.Nil(t, x.Grant)
					t.Cleanup(sel.Handle.Release)
				} else {
					require.ErrorIs(t, err, RejectStale)
					require.Nil(t, sel)
					require.Same(t, signal, x.Grant)
				}
			}
			if order == "RollbackXFirst" {
				completeX()
			}
			sel, err := finishW1()
			require.ErrorIs(t, err, RejectStale)
			require.Nil(t, sel)
			require.Nil(t, w1.Reserved)
			grant(2).Notify()
			if order != "RollbackXFirst" {
				completeX()
			}
			if x.Grant != nil {
				take(x.Grant) // a stale X still owns its original hint
			}
			take(grant(3))
			take(grant(4))
			require.EqualValues(t, 9, resource.concurrency.Load())
			require.False(t, signal.Pending())
			waiting, bytes := q.Depth()
			require.Zero(t, waiting)
			require.Zero(t, bytes)
		})
	}
}

type reentryPause func()

func (pause reentryPause) AdmitSupplierAccount(int64, int64) (domain.SupplierFinance, bool) {
	pause()
	return domain.SupplierFinance{}, true
}

func TestReentryReserveSwitch(t *testing.T) {
	for _, phase := range []string{"before CAS", "after CAS", "same A replaced"} {
		t.Run(phase, func(t *testing.T) {
			s := newTestScheduler(t, []*domain.Account{reentryAccount(41, 1)})
			old := reuseByID(s, 41)
			pool := s.View().static.identityPools.Pools[41]
			plan := reentryPlan(t, s, 10)
			beforeOrdinal := plan.ordinal
			staleScan := FirstReservation{Watch: admissionTicket(t)}
			entered, resume := make(chan struct{}), make(chan struct{})
			defer close(resume)
			pause := func() { close(entered); <-resume }
			if phase == "before CAS" {
				s.SetSupplierAdmission(reentryPause(pause))
			} else {
				s.reserveHook = pause
			}
			done := make(chan struct{})
			var sel *Selection
			var err error
			go func() {
				defer close(done)
				sel, _, err = s.ReserveFirst(plan, &staleScan)
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("old scan did not enter the gate")
			}
			if phase == "same A replaced" {
				changed := reentryAccount(41, 1)
				changed.UpstreamKey = "updated"
				publishReentry(t, s, changed)
				require.NotSame(t, old, reuseByID(s, 41))
				require.Same(t, pool, s.View().static.identityPools.Pools[41])
			} else {
				for range 3 {
					publishReentry(t, s)
				}
				publishReentry(t, s, reentryAccount(7, 1))
			}
			var wake *admission.Ticket
			if phase == "after CAS" {
				// Until confirmation rolls back, the provisional count is live
				// on the new A and the waiter must be notified on rollback.
				s.reserveHook = nil // the first scanner is parked inside it
				wake = admissionTicket(t)
				_, _, miss := s.ReserveFirst(reentryPlan(t, s, 10), &FirstReservation{Watch: wake})
				require.ErrorIs(t, miss, RejectBusy)
				require.True(t, wake.Armed())
			}
			resume <- struct{}{}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("old scan did not finish")
			}
			require.Nil(t, sel)
			require.ErrorIs(t, err, RejectStale)
			require.False(t, staleScan.Busy)
			require.False(t, staleScan.Watch.Armed())
			require.Equal(t, beforeOrdinal, plan.ordinal)
			require.Nil(t, old.runtime.lastUsed())
			require.Zero(t, old.capacity.concurrency.Load())
			requirePoolIdle(t, pool)
			if wake != nil {
				hint := wake.Close()
				require.Same(t, &old.capacity.availability.Signal, hint.Signal)
				hint.Signal.Settled()
			}
		})
	}
}

func TestReentryReserveSwitchRoutes(t *testing.T) {
	for _, change := range []string{"unrelated", "removed", "exact replaces default"} {
		t.Run(change, func(t *testing.T) {
			a := reentryAccount(41, 1)
			if change == "exact replaces default" {
				a.Template.Models = nil
			}
			m := newMemLoader(map[int64][]*domain.Account{10: {a}, 20: nil})
			s := newSched(t, m)
			plan := reentryPlan(t, s, 10)
			old := reuseByID(s, 41)
			s.reserveHook = func() {
				s.reserveHook = nil
				switch change {
				case "unrelated":
					m.byGroup[20] = []*domain.Account{acc(2, tpl(2, domain.FormatOpenAIChat, nil), 1)}
					s.InvalidateGroup(20)
				case "removed":
					m.byGroup[10] = nil
					s.InvalidateGroup(10)
				case "exact replaces default":
					m.byGroup[10] = []*domain.Account{a, acc(2, tpl(2, domain.FormatOpenAIResponses, []string{"m"}), 1)}
					s.InvalidateGroup(10)
				}
				s.compileOnce()
			}
			sel, _, err := s.ReserveAttempt(plan)
			require.NotEqual(t, plan.identity.RoutingGeneration, s.View().generation)
			if change == "unrelated" {
				require.NoError(t, err, "unchanged route and leaf")
				sel.Handle.Release()
			} else {
				require.ErrorIs(t, err, RejectStale)
				require.Nil(t, sel)
				require.Zero(t, plan.ordinal)
				require.Nil(t, old.runtime.lastUsed())
			}
			require.Zero(t, old.capacity.concurrency.Load())
		})
	}
}

func TestReentryCapacityDraining(t *testing.T) {
	s := newTestScheduler(t, []*domain.Account{reentryAccount(41, 1)})
	resource := reuseByID(s, 41).capacity
	key := admission.ResourceKey{ID: reentryBinding, Kind: admission.BindingResource}
	require.Equal(t, key, resource.key)
	publishReentry(t, s)
	require.Same(t, resource, s.View().static.draining[reentryBinding], "retain the latest departure even while idle")
	require.Nil(t, s.View().static.capacityReceiver(key))
	q := admission.New(2)
	linked := q.Begin(1, 1, 0, 0, 1)
	linked.Watch(admission.Target{ID: key.ID, Kind: key.Kind, Limit: 1, Signal: &resource.availability.Signal})
	publishReentry(t, s)
	require.Same(t, resource, s.View().static.draining[key.ID], "linked without any active lease or offer")
	linked.Close()
	publishReentry(t, s)
	require.Empty(t, s.View().static.draining)

	// A late watch on the retired signal must not become an orphan. The
	// proxy's second scan observes a different signal and refunds the ticket.
	late := q.Begin(1, 1, 0, 0, 1)
	late.Watch(admission.Target{ID: key.ID, Kind: key.Kind, Limit: 1, Signal: &resource.availability.Signal})
	publishReentry(t, s, reentryAccount(7, 1))
	current := reuseByID(s, 7)
	require.NotSame(t, resource, current.capacity)
	require.Same(t, current, s.View().static.capacityReceiver(key))
	require.Nil(t, s.View().static.capacityReceiver(admission.ResourceKey{ID: 7}))
	plan := reentryPlan(t, s, 10)
	holder, _, err := s.ReserveAttempt(plan)
	require.NoError(t, err)
	defer holder.Handle.Release()
	late.Recheck()
	_, _, err = s.ReserveFirst(reentryPlan(t, s, 10), &FirstReservation{Watch: late})
	require.ErrorIs(t, err, RejectBusy)
	require.True(t, late.Changed())
	require.False(t, late.Armed())
	require.Zero(t, late.Close())
	require.False(t, resource.availability.Pending())

	ticket := q.Begin(1, 1, 0, 0, 1)
	_, _, err = s.ReserveFirst(reentryPlan(t, s, 10), &FirstReservation{Watch: ticket})
	require.ErrorIs(t, err, RejectBusy)
	require.True(t, ticket.Armed())
	// An outstanding hint keeps only the resource live, not the removed leaf.
	holder.Handle.Release()
	hint := ticket.Close()
	require.Equal(t, key, hint.Key())
	require.Same(t, &current.capacity.availability.Signal, hint.Signal)
	for range 3 {
		publishReentry(t, s)
		require.Same(t, current.capacity, s.View().static.draining[key.ID])
	}
	publishReentry(t, s, reentryAccount(3, 1))
	require.Same(t, current.capacity, reuseByID(s, 3).capacity)
	require.Empty(t, s.View().static.draining)
	hint.Signal.Settled()
	publishReentry(t, s)
	publishReentry(t, s)
	require.Empty(t, s.View().static.draining)
}

func TestReentryCapacityOrdinary(t *testing.T) {
	ordinary := acc(reentryBinding, tpl(22, domain.FormatOpenAIResponses, []string{"m"}), 1)
	ordinary.Ext = reentryAccount(reentryBinding, 1).Ext // leftover on a static template
	bound := reentryAccount(41, 1)
	m := newMemLoader(map[int64][]*domain.Account{10: {bound}, 20: {ordinary}})
	s := newSched(t, m)
	ordinaryPlan, boundPlan := reentryPlan(t, s, 20), reentryPlan(t, s, 10)
	one, _, err := s.ReserveAttempt(ordinaryPlan)
	require.NoError(t, err)
	defer one.Handle.Release()
	two, _, err := s.ReserveAttempt(boundPlan)
	require.NoError(t, err)
	defer two.Handle.Release()
	plain, binding := PreviousTarget(ordinaryPlan), PreviousTarget(boundPlan)
	require.Equal(t, admission.ResourceKey{ID: reentryBinding}, plain.Key())
	require.Equal(t, admission.ResourceKey{ID: reentryBinding, Kind: admission.BindingResource}, binding.Key())
	require.Same(t, reuseByID(s, reentryBinding), s.View().static.capacityReceiver(plain.Key()))
	require.Same(t, reuseByID(s, 41), s.View().static.capacityReceiver(binding.Key()))
	m.byGroup[20] = nil
	s.InvalidateGroup(20)
	s.compileOnce()
	require.Empty(t, s.View().static.draining)
	m.byGroup[20] = []*domain.Account{ordinary}
	s.InvalidateGroup(20)
	s.compileOnce()
	require.Zero(t, concCur(s, reentryBinding))
	require.EqualValues(t, 1, concCur(s, 41))
}

func TestReentryCapacityLeafTemplate(t *testing.T) {
	a := reentryAccount(41, 1)
	template := a.Template
	a.Template = nil // snapshotStatic receives its resolved template separately
	leaf := newAccountSnapshot(newSnapshotStatic(*a, template, []int64{10}, directEgress(), nil), &accState{status: domain.StatusActive})
	require.Equal(t, admission.ResourceKey{ID: reentryBinding, Kind: admission.BindingResource}, leaf.capacity.key)
}

func TestReentryCapacityPGProjection(t *testing.T) {
	repos, db := u39PGRepos(t)
	tpl, g := u39SeedBPSTemplate(t, repos)
	// An otherwise valid unconfigured account has no ext. Keep it in the
	// universe and advance only the account sequence.
	unconfigured := u39SeedAccount(t, repos, tpl.ID, g.ID, "unconfigured")
	require.NoError(t, repos.Accounts.SetAccountGroups(t.Context(), unconfigured, nil))
	id := u39SeedAccount(t, repos, tpl.ID, g.ID, "configured")
	u39SeedBPSRow(t, db, id)
	var bindingID int64
	require.NoError(t, db.QueryRow(t.Context(), `SELECT id FROM account_exts WHERE account_id = $1`, id).Scan(&bindingID))
	require.Positive(t, bindingID)
	require.NotEqual(t, id, bindingID)
	s := newSchedWithCfg(t, testCfg(), repos.Groups)
	key := admission.ResourceKey{ID: bindingID, Kind: admission.BindingResource}
	leaf := s.View().static.capacityReceiver(key)
	require.NotNil(t, leaf)
	require.Equal(t, id, leaf.accountID)
	plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, RouteRefFor(g.ID, string(domain.FormatOpenAIResponses), "gpt-5.6-sol"), Execution{}, Eligibility{})
	require.NoError(t, err)
	sel, _, err := s.ReserveAttempt(&plan)
	require.NoError(t, err)
	defer sel.Handle.Release()
	require.Equal(t, key, PreviousTarget(&plan).Key())
	s.InvalidateGroup(g.ID)
	s.compileOnce()
	require.Same(t, leaf.capacity, s.View().static.capacityReceiver(key).capacity)
	require.EqualValues(t, 1, concCur(s, id))
}

func TestReentryCapacityBindingChange(t *testing.T) {
	l := newT1Loader(map[int64][]*domain.Account{10: {reentryAccount(41, 1)}})
	s := newSchedWithCfg(t, testCfg(), l)
	old := reuseByID(s, 41)
	before := reentryPlan(t, s, 10)
	oldLease, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
	require.NoError(t, err)
	defer oldLease.Handle.Release()
	oldSlot := s.View().static.identityPools.Lookup(41).Slot(0)
	require.True(t, oldSlot.Busy())
	newRow := reentryAccount(41, 1)
	newRow.Ext.BindingID = 17
	l.reset()
	l.byGroup[10] = []*domain.Account{newRow}
	s.InvalidateGroup(10)
	require.Equal(t, 1, l.fullCount())
	s.compileOnce()
	current := reuseByID(s, 41)
	require.NotSame(t, old, current)
	require.Same(t, old.runtime, current.runtime)
	require.NotSame(t, old.capacity, current.capacity)
	// The old plan's static identity is still compatible. Retry charges the
	// actual lease's binding, never the old locator's resource.
	winner, _, err := s.ReserveAttempt(before)
	require.NoError(t, err)
	defer winner.Handle.Release()
	currentSlot := s.View().static.identityPools.Lookup(41).Slot(0)
	require.True(t, currentSlot == winner.Handle.(*selection).session, "old binding must not force ephemeral fallback")
	require.NotSame(t, oldSlot, currentSlot)
	oldLease.Handle.Release()
	require.False(t, oldSlot.Busy())
	require.True(t, currentSlot.Busy())
	require.Zero(t, old.capacity.concurrency.Load())
	require.EqualValues(t, 1, current.capacity.concurrency.Load())
	winner.Handle.Release()
	require.False(t, currentSlot.Busy())
	require.Zero(t, current.capacity.concurrency.Load())
	require.Equal(t, admission.Target{ID: 17, Kind: admission.BindingResource, Limit: 1}, PreviousTarget(before))
}

func TestReentryCapacityPoolReclaim(t *testing.T) {
	store := newSlotStoreSpy()
	cfg := withSlotStore(store)
	var s *Scheduler
	var retired []string
	cfg.RetireThread = func(id int64, thread string) {
		require.True(t, s.publisher.mu.TryLock(), "retire only after releasing the publisher lock")
		s.publisher.mu.Unlock()
		require.EqualValues(t, 41, id)
		retired = append(retired, thread)
	}
	m := newMemLoader(map[int64][]*domain.Account{10: {reentryAccount(41, 2)}})
	s = newSchedWithCfg(t, cfg, m)
	old := s.View().static.identityPools.Lookup(41)
	held, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
	require.NoError(t, err)
	defer held.Handle.Release()
	idle := old.Slot(0)
	if idle.Busy() {
		idle = old.Slot(1)
	}
	require.False(t, idle.Busy())
	idleThread := idle.Key()
	replacement := reentryAccount(41, 3)
	replacement.Ext.BindingID = 17
	m.byGroup[10] = []*domain.Account{replacement}
	require.NoError(t, s.InvalidateAllSync())
	pending := s.publisher.pending.identityPools.Lookup(41)
	require.Len(t, retired, 1, "only the idle thread should retire on a binding change")
	require.True(t, retired[0] == idleThread)
	for i := range old.Len() {
		require.NotSame(t, old.Slot(i), pending.Slot(i), "a resize cannot migrate mutable slots across bindings")
	}
	// The pending root, not the older published binding, is now the source.
	require.NoError(t, s.InvalidateAllSync())
	s.compileOnce()
	require.Same(t, pending, s.View().static.identityPools.Lookup(41))
	require.Len(t, retired, 1)
	batches := store.getBatches()
	require.Len(t, batches, 2)
	require.Len(t, batches[1], 3)
	require.Equal(t, batches[0], batches[1][:2], "installation and slot keys stay stable")
	held.Handle.Release()
	requirePoolIdle(t, old)
	// Ordinary same-binding resize still preserves the idle slots.
	shrunk := reentryAccount(41, 2)
	shrunk.Ext.BindingID = 17
	publishReentry(t, s, shrunk)
	for i := range 2 {
		require.Same(t, pending.Slot(i), s.View().static.identityPools.Lookup(41).Slot(i))
	}
	require.Len(t, retired, 2)
	require.True(t, retired[1] == pending.Slot(2).Key())
	require.Len(t, store.getBatches(), 2)
}

func TestReentryCapacityDiagnosticOnly(t *testing.T) {
	one, other := reentryAccount(41, 1), reentryAccount(41, 1)
	l := newT1Loader(map[int64][]*domain.Account{10: {one}, 20: {one}})
	s := newSchedWithCfg(t, testCfg(), l)
	l.reset()
	other.Ext.SnapshotRowXID = 715
	l.byGroup[20] = []*domain.Account{other}
	s.InvalidateGroups([]int64{20, 10})
	require.Zero(t, l.fullCount(), "diagnostic XID is not a version or binding fence")
	require.NotNil(t, s.publisher.pending)
	require.False(t, s.reloadRequired)
}

func TestReentryCapacityRetainedTemplate(t *testing.T) {
	one := acc(1, tpl(1, domain.FormatOpenAIChat, nil), 1)
	two := acc(2, tpl(1, domain.FormatOpenAIChat, nil), 1)
	l := newT1Loader(map[int64][]*domain.Account{10: {one}, 20: {two}})
	s := newSchedWithCfg(t, testCfg(), l)
	l.reset()
	changed := *two.Template
	changed.StripImageTools = true
	l.byGroup[10], l.byGroup[20] = []*domain.Account{acc(1, &changed, 1)}, []*domain.Account{acc(2, &changed, 1)}
	s.InvalidateGroup(10) // group 20 would otherwise retain the old projection
	require.Equal(t, 1, l.fullCount())
	require.False(t, s.reloadRequired)
	s.compileOnce()
	for _, id := range []int64{1, 2} {
		require.True(t, reuseByID(s, id).static.Load().tpl.StripImageTools)
	}
}

func TestReentryCapacityTemplateMetadata(t *testing.T) {
	template := tpl(1, domain.FormatOpenAIChat, nil)
	l := newT1Loader(map[int64][]*domain.Account{10: {acc(1, template, 1)}, 20: {acc(2, template, 1)}})
	s := newSchedWithCfg(t, testCfg(), l)
	renamed := *template
	renamed.Name = "renamed"
	renamed.UpdatedAt = time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	l.byGroup[10], l.byGroup[20] = []*domain.Account{acc(1, &renamed, 1)}, []*domain.Account{acc(2, &renamed, 1)}
	require.NoError(t, s.InvalidateAllSync())
	s.compileOnce()
	l.reset()
	s.InvalidateGroup(10)
	require.Zero(t, l.fullCount(), "a completed authoritative refresh must settle the template discrepancy")
}

func TestReentryCapacityUnboundConflict(t *testing.T) {
	one := acc(1, tpl(1, domain.FormatOpenAIChat, nil), 1)
	two := acc(2, tpl(1, domain.FormatOpenAIChat, nil), 1)
	l := newT1Loader(map[int64][]*domain.Account{10: {one}, 20: {two}})
	s := newSchedWithCfg(t, testCfg(), l)
	l.reset()
	changed := *two.Template
	changed.StripImageTools = true // independent ext projection, same zero timestamps
	l.byGroup[20] = []*domain.Account{acc(2, &changed, 1)}
	s.InvalidateGroups([]int64{20, 10})
	require.Equal(t, 1, l.fullCount())
	require.True(t, s.reloadRequired)
	require.Nil(t, s.publisher.pending)
	require.Nil(t, s.View().static.bindings)
}

func TestReentryCapacityRejectedRuntime(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sticky bool
	}{
		{"full", false}, {"conflictToFull", true}, {"laterGroup", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original, update := reentryAccount(41, 1), reentryAccount(41, 1)
			failed := new(time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))
			if tc.name == "conflictToFull" {
				original.FailedAt = failed
				update.Ext.BindingID = 17 // same A, different B forces the authoritative path
			} else {
				update.FailedAt = failed // same static key, different runtime input
			}
			loader := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {original}, 20: nil})}
			s := newSchedWithCfg(t, testCfg(), loader)
			if tc.sticky {
				s.InvalidateGroup(10)
				require.NotNil(t, s.publisher.pending)
				s.reloadRequired = true
			}
			before, pending, gen := s.View(), s.publisher.pending, s.accounts.gen
			state := reuseByID(s, 41).statePtr()
			loader.set(10, []*domain.Account{update})
			bad := []*domain.Account{proxyAcc(t, 2, egressTestTpl(), egressTestProxy())}
			if tc.name == "laterGroup" {
				loader.set(20, bad)
			} else {
				loader.setUngrouped(bad)
			}
			load := func() error {
				if tc.name == "full" {
					return s.InvalidateAllSync()
				}
				s.InvalidateGroups([]int64{20, 10})
				return nil
			}
			err := load()
			if tc.name == "full" {
				require.ErrorIs(t, err, ErrEgressNotWired)
			}
			require.Same(t, before, s.View())
			require.Same(t, pending, s.publisher.pending)
			require.Equal(t, gen, s.accounts.gen)
			require.Equal(t, tc.sticky, s.reloadRequired)
			ri, _ := s.Runtime(41)
			require.Equal(t, state.status, ri.Status, "rejected configuration changed the serving account")
			require.Same(t, state, reuseByID(s, 41).statePtr())

			// Only remove the unwired proxy. The same status change must now land.
			loader.setUngrouped(nil)
			loader.set(20, nil)
			require.NoError(t, load())
			require.Greater(t, s.accounts.gen, gen)
			require.False(t, s.reloadRequired)
			ri, _ = s.Runtime(41)
			require.NotEqual(t, state.status, ri.Status)
			s.compileOnce()
			sel, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
			if update.FailedAt == nil {
				require.NoError(t, err)
				sel.Handle.Release()
			} else {
				require.ErrorIs(t, err, RejectHealth)
			}
		})
	}
}

type reentryResourceRead func()

func (read reentryResourceRead) Accounts() []int64 { read(); return nil }
func (reentryResourceRead) ApplyBatch(domain.ResourceBatch) domain.ResourceApplyStatus {
	return domain.ResourceInstalled
}

func TestReentryCapacityRuntimeDuringLoad(t *testing.T) {
	m := newMemLoader(map[int64][]*domain.Account{10: {reentryAccount(41, 1)}, 20: {acc(2, egressTestTpl(), 1)}})
	var s *Scheduler
	var during domain.AccountStatus
	cfg := testCfg()
	cfg.ClientResources = reentryResourceRead(func() {
		if s != nil { // after grouped assembly, before fullLocked can still reject
			ri, _ := s.Runtime(41)
			during = ri.Status
			s.FailAccount(2)
		}
	})
	s = newSchedWithCfg(t, cfg, m)
	failed := reentryAccount(41, 1)
	failed.FailedAt = new(time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))
	publishReentry(t, s, failed)
	require.Equal(t, domain.StatusActive, during)
	for _, id := range []int64{41, 2} {
		ri, _ := s.Runtime(id)
		require.Equal(t, domain.StatusDisabled, ri.Status, "keep both accepted and concurrent failures")
	}
}

func TestReentryCapacityPartialRuntime(t *testing.T) {
	original := reentryAccount(41, 1)
	shared := acc(2, egressTestTpl(), 1)
	other := acc(3, shared.Template, 1)
	l := newT1Loader(map[int64][]*domain.Account{10: {original, shared}, 20: {shared, other}})
	s := newSchedWithCfg(t, testCfg(), l)
	for _, id := range []int64{2, 3} {
		s.FailAccount(id) // only in memory; neither succeeds in this load
	}
	update := reentryAccount(41, 1)
	update.FailedAt = new(time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))
	l.byGroup[10], l.failGroup[20] = []*domain.Account{update}, true
	s.InvalidateGroups([]int64{10, 20})
	require.True(t, s.reloadRequired)
	require.NotNil(t, s.publisher.pending)
	s.compileOnce()
	for _, id := range []int64{41, 2, 3} {
		ri, ok := s.Runtime(id)
		require.True(t, ok)
		require.Equal(t, domain.StatusDisabled, ri.Status, "only a loaded row can update status: account %d", id)
	}
}

func TestReentryCapacityConflicts(t *testing.T) {
	for _, conflict := range []string{"base", "duplicate B", "same A different binding", "same A different version", "template", "template linkage", "negative row ID", "invalid account ID", "ungrouped"} {
		t.Run(conflict, func(t *testing.T) {
			original := reentryAccount(41, 1)
			loader := newT1Loader(map[int64][]*domain.Account{10: {original}})
			s := newSchedWithCfg(t, testCfg(), loader)
			before, gen := s.View(), s.accounts.gen
			failed := reentryAccount(41, 2)
			failed.FailedAt = new(time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))
			other := reentryAccount(7, 1)
			loader.byGroup[10], loader.byGroup[20] = []*domain.Account{failed}, []*domain.Account{other}
			switch conflict {
			case "base":
				loader.byGroup[10] = nil
				loader.failFull = true
			case "same A different binding":
				*other = *failed
				other.Ext = new(*failed.Ext)
				other.Ext.BindingID = 17
			case "same A different version":
				*other = *failed
				other.IdentityRevision++
			case "template linkage":
				other.Ext.BindingID, other.TemplateID = 17, 41
			case "negative row ID":
				other.Ext.BindingID = -1
			case "invalid account ID":
				loader.byGroup[20] = []*domain.Account{acc(0, tpl(12, domain.FormatOpenAIChat, nil), 1)}
			case "template":
				other.Ext.BindingID = 17
				other.TemplateID, other.Template.ID = 41, 41
				other.Template.Models = []string{"different"}
			case "ungrouped":
				s.loader = &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {failed}}), ungrouped: []*domain.Account{other}}
				require.Error(t, s.InvalidateAllSync())
			}
			if conflict != "ungrouped" {
				loader.reset()
				s.InvalidateGroups([]int64{20, 10, 20})
				require.Equal(t, 1, loader.fullCount())
			}
			require.True(t, s.reloadRequired)
			require.Nil(t, s.publisher.pending)
			require.Same(t, before, s.View())
			require.Equal(t, gen, s.accounts.gen)
			ri, _ := s.Runtime(41)
			require.Equal(t, domain.StatusActive, ri.Status, "preflight must precede shared runtime writes")
		})
	}
}
