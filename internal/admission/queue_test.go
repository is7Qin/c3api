package admission

import (
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
)

func signaled(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// Stand in for the owner finishing a matching retry, not just unlinking.
func settleTicket(ticket *Ticket) Target {
	won := ticket.Close()
	if won.Signal != nil {
		won.Signal.Settled()
	}
	return won
}

func requireDrained(t *testing.T, q *Queue, signals ...*Signal) {
	t.Helper()
	waiting, bytes := q.Depth()
	require.Zero(t, waiting)
	require.Zero(t, bytes)
	require.Zero(t, q.watching)
	require.Empty(t, q.users)
	require.Empty(t, q.keys)
	require.Empty(t, q.accounts)
	for _, s := range signals {
		require.Nil(t, s.first.Load())
		require.Nil(t, s.last)
		require.Zero(t, s.linked)
		require.Zero(t, s.offers.Load())
	}
}

func requireAccountDrained(t *testing.T, q *Queue, s *AccountSignal) {
	t.Helper()
	requireDrained(t, q, &s.Signal)
	require.Zero(t, s.lent)
	require.Zero(t, s.overlap)
}

func TestAdmissionConcDroppedReport(t *testing.T) {
	q := New(2)
	var s Signal
	one, two := q.Begin(1, 1, 0, 0, 0), q.Begin(2, 2, 0, 0, 0)
	one.Watch(Target{Signal: &s})
	two.Watch(Target{Signal: &s})
	zero := Capacity{Limit: 4, Instances: 2, Fresh: true}
	s.Reconcile(3, zero)
	require.False(t, signaled(one.Ready()), "fresh remote zero still denies the fourth holder")
	zero.Fresh = false
	s.Reconcile(3, zero)
	require.Same(t, &s, settleTicket(one).Signal, "dropping a fresh zero report opens the last slot")
	require.Nil(t, two.Close().Signal, "only one slot opened")
	requireDrained(t, q, &s)
}

func TestAdmissionConcDroppedReportAfterJoin(t *testing.T) {
	q, s := New(1), new(Signal)
	ticket := q.Begin(1, 1, 8, 0, 0)
	ticket.Watch(Target{Signal: s})
	// The receiver may join a peer after the terminal zero publication
	// but before reactivation during a different resource's next pipeline.
	s.Reconcile(4, Capacity{Limit: 8, Instances: 2, Remote: 4})
	require.Same(t, s, settleTicket(ticket).Signal)
	requireDrained(t, q, s)
}

func TestAdmissionConcBorrowerBound(t *testing.T) {
	q := New(1)
	var s Signal
	ticket := q.Begin(1, 1, 0, 0, 0)
	ticket.Watch(Target{Signal: &s, ID: 1, Limit: math.MaxInt})
	view := Capacity{Limit: math.MaxInt, Instances: 1, Fresh: true}
	s.Reconcile(math.MaxInt, view)
	require.False(t, signaled(ticket.Ready()), "N=1 is at the local cap")
	view.Instances, view.Remote = 2, math.MaxInt/2
	s.Reconcile(math.MaxInt/2, view)
	require.False(t, signaled(ticket.Ready()), "N=2 has only the occupied share")
	done := make(chan struct{})
	go func() {
		view.Remote = 0
		s.Reconcile(math.MaxInt/2, view)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("wake work must not scale with an arbitrary numeric delta")
	}
	require.Same(t, &s, settleTicket(ticket).Signal)
	requireDrained(t, q, &s)
}

func TestSignalZeroLimit(t *testing.T) {
	q, s := New(1), new(Signal)
	for _, limit := range []int{0, 4} {
		ticket := q.Begin(1, 1, 0, 0, 0)
		ticket.Watch(Target{Signal: s, ID: 1, Limit: limit})
		s.Reconcile(4, Capacity{Instances: 2, Fresh: true})
		require.Equal(t, limit == 0, settleTicket(ticket).Signal == s, "zero means unlimited only for gates")
	}
	requireDrained(t, q, s)
}

func TestSignalPublicationBudget(t *testing.T) {
	q, s := New(4), new(Signal)
	watch := func() *Ticket {
		ticket := q.Begin(1, 1, 0, 0, 0)
		ticket.Watch(Target{Signal: s, ID: 1, Limit: 8})
		return ticket
	}
	a, b, c, d := watch(), watch(), watch(), watch()
	publish := func(remote int64) {
		s.Reconcile(4, Capacity{Limit: 8, Instances: 2, Remote: remote, Fresh: true})
	}
	publish(2) // strict <8 gives ceiling 5
	publish(2)
	require.True(t, signaled(a.Ready()))
	require.False(t, signaled(b.Ready()))
	publish(1) // only the extra seat through 6
	require.True(t, signaled(b.Ready()))
	require.False(t, signaled(c.Ready()))
	publish(4)
	settleTicket(a) // reblocked while the share was full
	publish(2)
	require.False(t, signaled(c.Ready()), "the delayed second offer still counts")
	settleTicket(b) // second retry also failed
	publish(2)      // 5 is open again
	require.True(t, signaled(c.Ready()))
	require.False(t, signaled(d.Ready()))
	settleTicket(c)
	e := watch() // a lost retry between identical publications re-arms this FIFO
	publish(2)
	publish(2)
	require.True(t, signaled(d.Ready()))
	require.False(t, signaled(e.Ready()))
	settleTicket(d)
	e.Close()
	requireDrained(t, q, s)
	f := watch()
	publish(2)
	require.Same(t, s, settleTicket(f).Signal, "empty queues retain no progress")
	requireDrained(t, q, s)
}

func TestSignalReleaseAfterRequeue(t *testing.T) {
	for _, layer := range []string{"account", "key", "user"} {
		t.Run(layer, func(t *testing.T) {
			q, s := New(6), new(Signal)
			view := Capacity{Limit: 8, Instances: 2, Remote: 1, Fresh: true}
			target := Target{Signal: s}
			switch layer {
			case "account":
				target.ID, target.Limit = 1, 8
			case "user":
				view.UserLimit = func(int64) (int, bool) { return 8, true }
			}
			watch := func() *Ticket {
				ticket := q.Begin(1, 1, 0, 0, 0)
				ticket.Watch(target)
				t.Cleanup(func() { settleTicket(ticket) })
				return ticket
			}
			a, b, c, d := watch(), watch(), watch(), watch()
			s.Reconcile(4, view) // seats 5, 6
			require.Same(t, s, settleTicket(a).Signal)
			require.Same(t, s, settleTicket(b).Signal)
			// Both lose the retry to a transient drop to C=4, then a holder
			// leaves before the next publication. Only seat 4 was re-offered.
			e, f := watch(), watch()
			s.Released()
			require.True(t, signaled(c.Ready()))
			require.False(t, signaled(d.Ready()))
			s.Reconcile(3, view)
			s.Reconcile(3, view)
			require.True(t, signaled(d.Ready()))
			require.True(t, signaled(e.Ready()))
			require.False(t, signaled(f.Ready()))
		})
	}
}

func TestSignalTransferBudget(t *testing.T) {
	q := New(5)
	a := Target{Signal: new(Signal), ID: 1, Limit: 8}
	b := Target{Signal: new(Signal), ID: 2, Limit: 4}
	watch := func() *Ticket {
		ticket := q.Begin(1, 1, 0, 0, 0)
		ticket.Watch(a)
		return ticket
	}
	both, cancelled, next, rest := watch(), watch(), watch(), watch()
	both.Watch(b)
	b.Signal.Released()
	view := Capacity{Limit: 8, Instances: 1, Fresh: true}
	a.Signal.Reconcile(7, view)
	require.Same(t, b.Signal, settleTicket(both).Signal, "another resource already owns the first ticket")
	unused := cancelled.Close()
	require.Same(t, a.Signal, unused.Signal)
	require.False(t, signaled(next.Ready()))
	unused.Signal.Notify()
	a.Signal.Reconcile(7, view)
	require.Same(t, a.Signal, settleTicket(next).Signal)
	require.Nil(t, rest.Close().Signal, "a transferred hint did not free another seat")
	requireDrained(t, q, a.Signal, b.Signal)
}

func TestSignalRollbackTransferBudget(t *testing.T) {
	for _, mode := range []string{"transfer old", "transfer new", "delayed notification"} {
		q, s, tickets, _ := rollbackWaiters(t, 7, 4)
		pass := func(w *Ticket) {
			require.Same(t, &s.Signal, w.Close().Signal)
			s.Notify()
		}
		first, retry, next, last := tickets[0], tickets[1], tickets[2], tickets[3]
		var active atomic.Int64
		active.Store(7)
		active.Add(-1)
		if mode == "transfer old" {
			s.AccountReleased(&active) // first owns the opening that retry takes
		}
		require.False(t, retry.Won(&s.Signal))
		require.True(t, active.CompareAndSwap(6, 7))
		s.BeginRetry(&active, false)
		switch mode {
		case "transfer old":
			pass(first)
		case "delayed notification":
			require.Zero(t, first.Close())
			s.AccountReleased(&active) // the original decrement and notification straddled the CAS
		}
		active.Add(-1)
		s.AccountReleased(&active)
		if mode == "transfer new" {
			pass(first) // pass the new release, not the old opening
		}
		s.FinishRetry(&active, retry, false, false)
		require.True(t, signaled(next.Ready()), "missing rollback hint; %s", mode)
		require.False(t, signaled(last.Ready()), "duplicate rollback hint; %s", mode)
		pass(retry)
		require.Same(t, &s.Signal, settleTicket(next).Signal)
		require.Same(t, &s.Signal, settleTicket(last).Signal)
		requireAccountDrained(t, q, s)
	}
}

func rollbackWaiters(t *testing.T, limit, n int) (*Queue, *AccountSignal, []*Ticket, *Capacity) {
	t.Helper()
	var report Capacity
	q, s, tickets := accountWaiters(t, limit, n, func(ResourceKey) Capacity { return report })
	return q, s, tickets, &report
}

func accountWaiters(t *testing.T, limit, n int, read func(ResourceKey) Capacity) (*Queue, *AccountSignal, []*Ticket) {
	t.Helper()
	q, s := New(n), new(AccountSignal)
	s.PublishReceiver(ResourceKey{ID: 1}, limit, read)
	tickets := make([]*Ticket, n)
	for i := range tickets {
		w := q.Begin(1, 1, 0, 0, 10)
		require.NotNil(t, w)
		w.Watch(Target{ID: 1, Limit: limit, Signal: &s.Signal})
		require.True(t, w.Armed())
		tickets[i] = w
	}
	return q, s, tickets
}

func TestSignalRollbackGateSize(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		return
	}
	// Same layout as proxy.gateCounter, without importing the consumer.
	var gate struct {
		atomic.Int64
		availability        Signal
		userLimit, keyLimit atomic.Int64
	}
	t.Logf("Signal=%d gate=%d AccountSignal=%d receiver=%d overlapSlot=%d", unsafe.Sizeof(Signal{}), unsafe.Sizeof(gate),
		unsafe.Sizeof(AccountSignal{}), unsafe.Sizeof(accountReceiver{}), unsafe.Sizeof(Capacity{}))
	require.LessOrEqual(t, unsafe.Sizeof(Signal{}), uintptr(40))
	require.LessOrEqual(t, unsafe.Sizeof(gate), uintptr(64))
}

func TestSignalRollbackLateScanAfterPublication(t *testing.T) {
	tight := Capacity{Limit: 9, Instances: 2, Remote: 1, Fresh: true} // ceiling 7
	wide := Capacity{Limit: 9, Instances: 2, Fresh: true}             // ceiling 8
	for _, tc := range []struct {
		name      string
		old, next Capacity
		busy      int64
		want      int // additional hints after the later return
	}{
		{"Relaxed", tight, wide, 7, 2},
		{"Tightened", wide, tight, 8, 0},
		{"OneInstance", tight, Capacity{Limit: 9, Instances: 1, Remote: 1, Fresh: true}, 7, 3},
		{"NoReport", tight, Capacity{Limit: 9, Instances: 2}, 7, 3},
		{"Expired", tight, Capacity{Limit: 9, Instances: 2, Remote: 1, Fresh: true, Until: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)}, 7, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, s, w, report := rollbackWaiters(t, 9, 5)
			var active atomic.Int64
			active.Store(tc.busy)
			*report = tc.old
			s.ReconcileAccount(&active)
			active.Add(-1)
			s.AccountReleased(&active)
			require.Same(t, &s.Signal, w[0].Close().Signal)
			require.True(t, active.CompareAndSwap(tc.busy-1, tc.busy)) // independent request won
			// W0 saw full. While it is about to retire the hint, the receiving
			// side publishes a new borrow report for the same local limit.
			*report = tc.next
			s.ReconcileAccount(&active)
			s.Missed(&active)
			active.Add(-1)
			s.AccountReleased(&active)
			for i, ticket := range w[1:] {
				require.Equal(t, i < tc.want, signaled(ticket.Ready()), "wrong readiness of waiter %d after late miss", i+1)
				settleTicket(ticket)
			}
			requireAccountDrained(t, q, s)
		})
	}
}

func duringAccountRead(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("another notification blocked behind the budget read")
	}
}

// A full retry and a reconciliation can each sample before the other owns
// the FIFO. Only one seat opens when the receiving ceiling changes 5 → 6.
func TestSignalRollbackBudgetHandoff(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after int64 // remote counts; local stays at 5
		publishFirst  bool
		second        string
	}{
		{"RelaxDuringMiss", 1, 0, false, ""},
		{"TightenDuringMiss", 0, 1, false, ""},
		{"RelaxDuringPublication", 1, 0, true, ""},
		{"TightenDuringPublication", 0, 1, true, ""},
		{"RelaxDuringResample", 1, 0, false, "report"},
		{"TightenDuringResample", 0, 1, false, "report"},
		{"LowerLimitDuringResample", 0, 1, false, "limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var active atomic.Int64
			active.Store(5)
			report := Capacity{Instances: 2, Remote: 1, Fresh: true}
			var intervene func()
			read := func(ResourceKey) Capacity {
				v := report
				if f := intervene; f != nil {
					intervene = nil
					duringAccountRead(t, f)
				}
				return v
			}
			q, s, tickets := accountWaiters(t, 7, 3, read)
			active.Add(-1)
			s.AccountReleased(&active)
			require.Same(t, &s.Signal, tickets[0].Close().Signal)
			require.True(t, active.CompareAndSwap(4, 5)) // W0 lost its seat and saw full.

			outer, inner := s.Missed, s.ReconcileAccount
			if tc.publishFirst {
				outer, inner = inner, outer
			}
			report.Remote = tc.before
			intervene = func() {
				if tc.second == "limit" {
					s.PublishReceiver(ResourceKey{ID: 1}, 6, read) // Same row, ceiling now 5.
					return
				}
				report.Remote = tc.after
				inner(&active)
			}
			if tc.second != "" {
				second := intervene
				intervene = func() {
					s.ReconcileAccount(&active) // Same-value publication also owns the FIFO.
					intervene = second
				}
			}
			outer(&active)
			require.Nil(t, intervene)
			require.Equal(t, tc.after == 0, signaled(tickets[1].Ready()), "old budget crossed a completed handoff")
			require.False(t, signaled(tickets[2].Ready()), "only one seat could open")
			if tc.after == 1 {
				active.Add(-1) // At 5/5 only a new release can help W1.
				s.AccountReleased(&active)
			}
			require.Same(t, &s.Signal, tickets[1].Close().Signal)
			active.Add(1)
			s.BeginRetry(&active, true)
			s.FinishRetry(&active, nil, true, true)
			require.Zero(t, tickets[2].Close())
			for active.Load() > 0 {
				active.Add(-1)
				s.AccountReleased(&active)
			}
			require.Zero(t, active.Load())
			require.False(t, s.Pending())
			requireAccountDrained(t, q, s)
		})
	}
}

func TestSignalRollbackPublicationRelock(t *testing.T) {
	for _, mode := range []string{"Remote", "Receiver"} {
		t.Run(mode, func(t *testing.T) {
			var active atomic.Int64
			active.Store(4)
			report := Capacity{Instances: 2, Fresh: true} // Two openings at 4/6.
			var tighten func()
			reads := 0
			read := func(ResourceKey) Capacity {
				v := report
				reads++
				if reads == 2 { // First winner claimed, publication dropped the lock.
					duringAccountRead(t, tighten)
				}
				return v
			}
			q, s, w := accountWaiters(t, 7, 2, read)
			tighten = func() {
				if mode == "Receiver" {
					s.PublishReceiver(ResourceKey{ID: 1}, 6, read) // new receiver, same resource
				} else {
					report.Remote = 1
					s.ReconcileAccount(&active)
				}
			}
			s.ReconcileAccount(&active)
			require.Same(t, &s.Signal, w[0].Close().Signal)
			require.False(t, signaled(w[1].Ready()), "resumed publication revived the old second opening")
			active.Add(1)
			s.BeginRetry(&active, true)
			s.FinishRetry(&active, nil, true, true)
			active.Add(-1)
			s.AccountReleased(&active)
			require.Same(t, &s.Signal, settleTicket(w[1]).Signal)
			requireAccountDrained(t, q, s)
		})
	}
}

func TestSignalReceiverLimit(t *testing.T) {
	var s AccountSignal
	key := ResourceKey{ID: 1}
	read := func(ResourceKey) Capacity { return Capacity{} }
	require.True(t, s.NeedsReceiver(0))
	require.Nil(t, s.receiver.Load())
	s.PublishReceiver(key, 0, read)
	zero := s.receiver.Load()
	require.NotNil(t, zero)
	require.False(t, s.NeedsReceiver(0))
	require.True(t, s.NeedsReceiver(3))
	s.PublishReceiver(key, 0, read)
	require.Same(t, zero, s.receiver.Load())
	s.PublishReceiver(key, 3, read)
	higher := s.receiver.Load()
	require.NotSame(t, zero, higher)
	require.Zero(t, zero.limit)
	s.PublishReceiver(key, 0, read)
	require.NotSame(t, higher, s.receiver.Load())
	require.Equal(t, 3, higher.limit)
	require.Zero(t, s.receiver.Load().limit)
}

func TestSignalRollbackIdlePublication(t *testing.T) {
	var s AccountSignal
	var active atomic.Int64
	report := Capacity{Limit: 5, Instances: 2, Fresh: true}
	read := func(ResourceKey) Capacity { return report }
	s.PublishReceiver(ResourceKey{ID: 1}, 5, read)
	active.Store(5)
	s.ReconcileAccount(&active) // before registration
	q := New(2)
	a, b := q.Begin(1, 1, 0, 0, 0), q.Begin(2, 2, 0, 0, 0)
	for _, w := range []*Ticket{a, b} {
		w.Watch(Target{ID: 1, Limit: 5, Signal: &s.Signal})
	}
	active.Add(-1)
	s.AccountReleased(&active)
	require.False(t, signaled(a.Ready()), "the fourth occupied slot is still the borrowed ceiling")
	report.Instances = 1
	s.ReconcileAccount(&active)
	require.Same(t, &s.Signal, settleTicket(a).Signal)
	s.PublishReceiver(ResourceKey{ID: 1}, 0, read)
	active.Add(-1)
	s.AccountReleased(&active)
	require.Zero(t, b.Close(), "a removed limit cannot inherit the old borrowed ceiling")
	requireAccountDrained(t, q, &s)
}

func TestSignalRollbackExpiredBorrow(t *testing.T) {
	q, s, tickets, report := rollbackWaiters(t, 5, 3)
	var active atomic.Int64
	active.Store(5)
	// A report that has passed its own deadline must not cap later returns
	// or the settlement of an old scan that saw the tighter ceiling.
	*report = Capacity{Limit: 5, Instances: 2, Remote: 2, Fresh: true, Until: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)}
	s.ReconcileAccount(&active)
	active.Add(-1)
	s.AccountReleased(&active)
	require.Same(t, &s.Signal, tickets[0].Close().Signal)
	s.Missed(&active)
	require.True(t, signaled(tickets[1].Ready()), "stale borrowing suppressed an open slot")
	active.Add(-1)
	s.AccountReleased(&active)
	require.Same(t, &s.Signal, settleTicket(tickets[1]).Signal)
	require.Same(t, &s.Signal, settleTicket(tickets[2]).Signal)
	requireAccountDrained(t, q, s)
}

func TestSignalRollbackPublicationDuringGrant(t *testing.T) {
	q, s, tickets, report := rollbackWaiters(t, 3, 2)
	a, b := tickets[0], tickets[1]
	var active atomic.Int64
	active.Store(3)
	active.Add(-1)
	s.AccountReleased(&active)
	require.Same(t, &s.Signal, a.Close().Signal)
	local := &active // the publication can start before A's CAS
	require.EqualValues(t, 2, local.Load())
	require.True(t, active.CompareAndSwap(2, 3))
	s.BeginRetry(&active, true)
	*report = Capacity{Limit: 3, Instances: 1}
	s.ReconcileAccount(local)
	require.False(t, signaled(b.Ready()), "publication charged a borrowed grant against a pre-CAS count")
	s.FinishRetry(&active, nil, true, true)
	active.Add(-1)
	s.AccountReleased(&active)
	require.Same(t, &s.Signal, settleTicket(b).Signal)
	requireAccountDrained(t, q, s)
}

func TestSignalRollbackFullRetryAcrossRelease(t *testing.T) {
	q, s, tickets, _ := rollbackWaiters(t, 3, 2)
	a, b := tickets[0], tickets[1]
	var active atomic.Int64
	active.Store(3)
	active.Add(-1)
	s.AccountReleased(&active)
	require.Same(t, &s.Signal, a.Close().Signal)
	require.True(t, active.CompareAndSwap(2, 3)) // independent request takes the opening
	require.EqualValues(t, 3, active.Load())     // A's grant retry observes full
	active.Add(-1)
	s.AccountReleased(&active)
	s.Missed(&active) // A now settles that full retry
	require.True(t, signaled(b.Ready()), "a full retry swallowed the later release")
	require.Same(t, &s.Signal, settleTicket(b).Signal)
	requireAccountDrained(t, q, s)
}

func TestSignalRollbackBeforeGrantHandoff(t *testing.T) {
	q, s, tickets, _ := rollbackWaiters(t, 9, 5) // W0, X, W1, W2, W3
	var active atomic.Int64
	active.Store(9)
	for i := range 2 {
		active.Add(-1)
		s.AccountReleased(&active)
		require.Same(t, &s.Signal, tickets[i].Close().Signal)
	}
	w1 := tickets[2]
	require.True(t, active.CompareAndSwap(7, 8)) // W1
	s.BeginRetry(&active, false)
	require.True(t, active.CompareAndSwap(8, 9)) // X pauses before reporting the successful CAS
	s.Missed(&active)                            // W0 retried against a full resource
	active.Add(-1)
	s.AccountReleased(&active)
	require.True(t, w1.Won(&s.Signal))
	s.FinishRetry(&active, w1, false, false)
	require.Same(t, &s.Signal, w1.Close().Signal)
	s.Notify()
	s.BeginRetry(&active, true) // X resumes and confirms
	s.FinishRetry(&active, nil, true, true)
	for i := 3; i < 5; i++ {
		require.True(t, signaled(tickets[i].Ready()), "X's handoff stranded a vacancy")
		require.Same(t, &s.Signal, settleTicket(tickets[i]).Signal)
	}
	requireAccountDrained(t, q, s)
}

func TestSignalRollbackTwoUnhintedChecks(t *testing.T) {
	t.Run("Registered", func(t *testing.T) { testTwoUnhintedChecks(t, false) })
	t.Run("CASGap", func(t *testing.T) { testTwoUnhintedChecks(t, true) })
}

func testTwoUnhintedChecks(t *testing.T, delayed bool) {
	q, s, w, _ := rollbackWaiters(t, 13, 7) // FIFO: W0, X, W1, W2, W3, W4, Y
	var active atomic.Int64
	active.Store(13)
	for i := range 2 {
		active.Add(-1)
		s.AccountReleased(&active)
		require.Same(t, &s.Signal, w[i].Close().Signal)
	}
	require.True(t, active.CompareAndSwap(11, 12)) // W1
	s.BeginRetry(&active, false)
	require.True(t, active.CompareAndSwap(12, 13)) // Y
	if !delayed {
		s.BeginRetry(&active, false)
	}
	s.Missed(&active) // W0 lost the retry
	s.Notify()        // X passes to W1
	require.True(t, w[2].Won(&s.Signal))
	active.Add(-1) // real release interrupted by W1's rollback
	s.FinishRetry(&active, w[2], false, false)
	if delayed {
		s.BeginRetry(&active, false)
	}
	s.AccountReleased(&active)
	s.FinishRetry(&active, w[6], false, true) // Y wins without spending a hint
	require.Zero(t, w[6].Close())
	require.Same(t, &s.Signal, w[2].Close().Signal)
	s.Notify()
	require.EqualValues(t, 11, active.Load())
	require.True(t, signaled(w[3].Ready()) && signaled(w[4].Ready()))
	require.False(t, signaled(w[5].Ready()), "Y was not carrying a grant")
	settleTicket(w[3])
	settleTicket(w[4])
	require.Zero(t, w[5].Close())
	requireAccountDrained(t, q, s)
}

func TestSignalRollbackBeforeReleaseNotification(t *testing.T) {
	for _, tc := range []struct {
		name string
		view Capacity
	}{
		{"Local", Capacity{Limit: 9, Instances: 1}},
		{"Borrowed", Capacity{Limit: 10, Instances: 2, Fresh: true}},
	} {
		t.Run(tc.name, func(t *testing.T) { testRollbackBeforeReleaseNotification(t, tc.view) })
	}
}

func testRollbackBeforeReleaseNotification(t *testing.T, view Capacity) {
	q, s, tickets, report := rollbackWaiters(t, view.Limit, 5)
	var active atomic.Int64
	active.Store(9)
	*report = view
	s.ReconcileAccount(&active)
	active.Add(-1)
	s.AccountReleased(&active)
	grant := tickets[0].Close().Signal
	require.Same(t, &s.Signal, grant)
	retry := tickets[1]
	require.True(t, active.CompareAndSwap(8, 9))
	s.BeginRetry(&active, false)
	grant.Notify()
	require.True(t, retry.Won(&s.Signal))
	active.Add(-1)                              // H1 has returned its slot, but not yet signaled it.
	s.FinishRetry(&active, retry, false, false) // W1 rolls back with a transferred hint.
	s.AccountReleased(&active)                  // H1 finishes notifying.
	require.Same(t, &s.Signal, retry.Close().Signal)
	s.Notify()
	require.EqualValues(t, 7, active.Load())
	require.True(t, signaled(tickets[2].Ready()) && signaled(tickets[3].Ready()))
	require.False(t, signaled(tickets[4].Ready()), "two vacancies woke three successors")
	require.Same(t, &s.Signal, settleTicket(tickets[2]).Signal)
	require.Same(t, &s.Signal, settleTicket(tickets[3]).Signal)
	require.Zero(t, tickets[4].Close())
	requireAccountDrained(t, q, s)
}

func TestReentryWaitPositionsNamespace(t *testing.T) {
	const id = 1<<40 + 8
	ordinary := Target{ID: id, Signal: new(Signal), Limit: 1}
	bound := Target{ID: id, Kind: BindingResource, Signal: new(Signal), Limit: 1}
	require.NotEqual(t, ordinary.Key(), bound.Key())
	q := New(4)
	delay := q.BeginDelay(1, 1, 0, 0, 1, bound)
	require.NotNil(t, delay)
	require.Nil(t, delay.position.Signal)
	watch := q.Begin(2, 2, 0, 0, 1)
	watch.Watch(ordinary)
	require.True(t, watch.Armed())
	require.Nil(t, q.BeginDelay(3, 3, 0, 0, 0, bound))
	delay.Close()
	require.Nil(t, q.BeginDelay(3, 3, 0, 0, 0, ordinary))
	second := q.Begin(3, 3, 0, 0, 0)
	second.Watch(bound)
	require.True(t, second.Armed())
	require.True(t, bound.Signal.Pending())
	second.Recheck()
	second.Watch(Target{ID: id, Kind: BindingResource, Signal: new(Signal), Limit: 1})
	require.True(t, second.Changed())
	require.False(t, second.Armed())
	second.Close()
	require.False(t, bound.Signal.Pending())
	ordinary.Signal.Released()
	winner := watch.Close()
	require.True(t, ordinary.Signal.Pending(), "the hint is still outstanding")
	winner.Signal.Notify()
	require.False(t, ordinary.Signal.Pending())
	requireDrained(t, q, ordinary.Signal, bound.Signal)
}

func TestReentryWaitPositionsInvalid(t *testing.T) {
	q := New(1)
	for _, id := range []int64{0, -1} {
		ticket := q.Begin(1, 1, 0, 0, 0)
		ticket.Watch(Target{ID: id, Signal: new(Signal), Limit: 1})
		require.False(t, ticket.Armed(), "a busy account must have a positive resource ID")
		ticket.Close()
	}
	requireDrained(t, q)
}

func TestBeginDelay(t *testing.T) {
	b := Target{ID: 2, Limit: 1}
	t.Run("shared positions", func(t *testing.T) {
		a := Target{ID: 1, Limit: 1}
		q := New(3)
		delay := q.BeginDelay(1, 1, 1, 1, 64<<20, a)
		require.NotNil(t, delay)
		require.Nil(t, q.Begin(1, 2, 1, 1, 0), "user full")
		require.Nil(t, q.Begin(2, 1, 1, 1, 0), "key full")
		require.Nil(t, q.Begin(2, 2, 1, 1, 1), "bytes full")
		require.Nil(t, q.BeginDelay(2, 2, 1, 1, 0, a), "account full")
		wait := q.Begin(2, 2, 1, 1, 0)
		require.NotNil(t, wait, "refusal must not charge a position")
		a.Signal = new(Signal)
		wait.Watch(a)
		require.False(t, wait.Armed(), "normal waits share account positions with delays")
		wait.Close()
		require.Zero(t, delay.Close())
		require.Zero(t, delay.Close())
		requireDrained(t, q, a.Signal)

		wait = q.Begin(2, 2, 1, 1, 32<<20)
		wait.Watch(a)
		require.True(t, wait.Armed())
		require.Nil(t, q.BeginDelay(2, 3, 1, 1, 0, b), "user full")
		require.Nil(t, q.BeginDelay(3, 2, 1, 1, 0, b), "key full")
		require.Nil(t, q.BeginDelay(3, 3, 1, 1, 0, a), "account full")
		for _, n := range []int{-1, 32<<20 + 1, math.MaxInt} {
			require.Nil(t, q.BeginDelay(3, 3, 1, 1, n, b))
		}
		delay = q.BeginDelay(3, 3, 1, 1, 32<<20, b)
		require.NotNil(t, delay)
		waiting, bytes := q.Depth()
		require.Equal(t, 2, waiting)
		require.Equal(t, 64<<20, bytes)
		wait.Close()
		delay.Close()
		requireDrained(t, q, a.Signal)
	})
	t.Run("limits and stop", func(t *testing.T) {
		a := Target{ID: 1, Limit: 1}
		q := New(1)
		for _, invalid := range []Target{{}, {ID: 1}, {ID: 1, Limit: -1}, {Limit: 1}, {ID: -1, Limit: 1}} {
			require.Nil(t, q.BeginDelay(1, 1, 0, 0, 1, invalid))
		}
		require.Nil(t, q.BeginDelay(1, 1, -1, 0, 1, a))
		require.Nil(t, q.BeginDelay(1, 1, 0, -1, 1, a))
		delay := q.BeginDelay(1, 1, 0, 0, 1, a)
		require.NotNil(t, delay)
		require.Nil(t, q.Begin(2, 2, 0, 0, 0))
		require.Nil(t, q.BeginDelay(2, 2, 0, 0, 0, b))
		q.Stop()
		require.True(t, signaled(q.Done()))
		require.Zero(t, delay.Close())
		require.Nil(t, q.BeginDelay(1, 1, 0, 0, 1, a))
		requireDrained(t, q)
	})
	t.Run("full account", func(t *testing.T) {
		q := New(2)
		a := Target{ID: 1, Limit: 2}
		owner := q.BeginDelay(1, 1, 0, 0, 0, a)
		require.NotNil(t, owner)
		require.Zero(t, testing.AllocsPerRun(100, func() {
			if q.BeginDelay(2, 2, 0, 0, 0, a) != nil {
				t.Fatal("full account granted a delay")
			}
		}))
		owner.Close()
		requireDrained(t, q)
	})
	t.Run("no grant or handoff", func(t *testing.T) {
		q := New(4)
		account := Target{ID: 1, Limit: 5, Signal: new(Signal)}
		delay := q.BeginDelay(1, 1, 0, 0, 0, account)
		require.NotNil(t, delay)
		delay.Watch(account)
		require.Nil(t, delay.Ready())
		require.Nil(t, delay.watches)
		require.Zero(t, q.watching)
		first, next := q.Begin(2, 2, 0, 0, 0), q.Begin(3, 3, 0, 0, 0)
		first.Watch(account)
		next.Watch(account)
		require.True(t, first.Armed() && next.Armed())
		account.Signal.Released()
		require.True(t, signaled(first.Ready()))
		require.Zero(t, delay.Close())
		require.False(t, signaled(next.Ready()))
		first.Close().Signal.Notify()
		require.Same(t, account.Signal, settleTicket(next).Signal)
		requireDrained(t, q, account.Signal)
	})
}

func TestQueueLimits(t *testing.T) {
	q := New(2)
	a := q.Begin(1, 1, 1, 1, 32<<20)
	require.NotNil(t, a)
	require.False(t, a.Armed())
	for _, n := range []int{-1, 32<<20 + 1, math.MaxInt} {
		require.Nil(t, q.Begin(2, 2, 1, 1, n))
	}
	b := q.Begin(2, 2, 1, 1, 32<<20)
	require.NotNil(t, b)
	require.Nil(t, q.Begin(3, 3, 1, 1, 0))
	waiting, bytes := q.Depth()
	require.Equal(t, 2, waiting)
	require.Equal(t, 64<<20, bytes)
	a.Close()
	a = q.Begin(1, 1, 1, 1, 32<<20)
	require.NotNil(t, a)
	a.Close()
	b.Close()
	requireDrained(t, q)

	for _, tc := range []struct{ limit, users, keys int }{
		{1, 1, 1}, {2, 1, 1}, {3, 2, 2}, {0, 16, 8}, {math.MaxInt, 16, 8},
	} {
		q := New(64)
		var tickets []*Ticket
		for i := range tc.users {
			ticket := q.Begin(1, int64(i+10), tc.limit, 0, 0)
			require.NotNil(t, ticket)
			tickets = append(tickets, ticket)
		}
		require.Nil(t, q.Begin(1, 99, tc.limit, 0, 0), "user cap %d", tc.limit)
		for i := range tc.keys {
			ticket := q.Begin(int64(i+10), 1, 0, tc.limit, 0)
			require.NotNil(t, ticket)
			tickets = append(tickets, ticket)
		}
		require.Nil(t, q.Begin(99, 1, 0, tc.limit, 0), "key cap %d", tc.limit)
		for _, ticket := range tickets {
			ticket.Close()
		}
		requireDrained(t, q)
	}

	q = New(17)
	var tickets []*Ticket
	for i := range 17 {
		ticket := q.Begin(int64(i), int64(i), 1, 1, 0)
		require.NotNil(t, ticket)
		// A replacement signal must not create more positions for the same ID.
		ticket.Watch(Target{Signal: new(Signal), ID: 1, Limit: math.MaxInt})
		require.Equal(t, i < 16, ticket.Armed())
		tickets = append(tickets, ticket)
	}
	for _, ticket := range tickets {
		ticket.Close()
	}
	requireDrained(t, q)
}

func TestSignalHandoff(t *testing.T) {
	q := New(3)
	a := Target{Signal: new(Signal), ID: 1, Limit: 3}
	b := Target{Signal: new(Signal), ID: 2, Limit: 3}
	for i := range 100 {
		both := q.Begin(1, 1, 0, 0, 1)
		both.Watch(a)
		both.Watch(b)
		onlyA := q.Begin(2, 2, 0, 0, 1)
		onlyA.Watch(a)
		onlyB := q.Begin(3, 3, 0, 0, 1)
		onlyB.Watch(b)
		require.True(t, both.Armed() && onlyA.Armed() && onlyB.Armed())

		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, target := range []Target{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				target.Signal.Released()
			}()
		}
		close(start)
		if i == 0 { // Force one unused win; race cancellation on the remaining runs.
			wg.Wait()
			require.True(t, signaled(both.Ready()))
			require.NotEqual(t, signaled(onlyA.Ready()), signaled(onlyB.Ready()))
		}
		if unused := both.Close(); unused.Signal != nil {
			unused.Signal.Notify()
		}
		wg.Wait()
		require.True(t, signaled(onlyA.Ready()) && signaled(onlyB.Ready()))
		require.True(t, settleTicket(onlyA) == a)
		require.True(t, settleTicket(onlyB) == b)
		require.Zero(t, both.Close())
		requireDrained(t, q, a.Signal, b.Signal)
	}
}

func TestAdmissionConcRestrictedHints(t *testing.T) {
	q, s := New(3), new(Signal)
	one, two, other := q.Begin(1, 1, 5, 0, 0), q.Begin(1, 2, 5, 0, 0), q.Begin(1, 3, 6, 0, 0)
	one.Watch(Target{Signal: s, Clamp: 5})
	two.Watch(Target{Signal: s, Clamp: 5})
	other.Watch(Target{Signal: s})
	// N 4 → 2 opens two slots overall, but at most one for a cap of 5.
	next := Capacity{Instances: 4, Remote: 5, Fresh: true, UserLimit: func(int64) (int, bool) { return 6, true }}
	s.Reconcile(1, next)
	require.False(t, signaled(one.Ready()))
	next.Instances = 2
	s.Reconcile(1, next)
	require.Same(t, s, one.Close().Signal)
	require.Same(t, s, other.Close().Signal, "the second restricted waiter cannot use this slot")
	s.Reconcile(1, next)
	require.Nil(t, two.Close().Signal, "no extra or repeated restricted hint")
	s.Settled()
	s.Settled()
	requireDrained(t, q, s)
}

func TestSignalMixedRearm(t *testing.T) {
	q, s := New(3), new(Signal)
	a, b := q.Begin(1, 1, 8, 0, 0), q.Begin(1, 1, 8, 0, 0)
	a.Watch(Target{Signal: s})
	b.Watch(Target{Signal: s})
	view := Capacity{Instances: 2, Remote: 2, Fresh: true, UserLimit: func(int64) (int, bool) { return 8, true }}
	s.Reconcile(4, view)
	require.True(t, signaled(a.Ready()))
	c := q.Begin(1, 2, 5, 0, 0)
	c.Watch(Target{Signal: s, Clamp: 5})
	s.Reconcile(4, view)
	require.False(t, signaled(b.Ready()), "new demand still blocked by its own clamp cannot replay the ordinary offer")
	require.False(t, signaled(c.Ready()))
	settleTicket(a)
	b.Close()
	c.Close()
	requireDrained(t, q, s)
}

func TestSignalClampGrowthCannotReplayDelayedOffer(t *testing.T) {
	q, s := New(3), new(Signal)
	watch := func(clamp int) *Ticket {
		ticket := q.Begin(1, 1, 5, 0, 0)
		ticket.Watch(Target{Signal: s, Clamp: clamp})
		return ticket
	}
	a, b := watch(0), watch(0)
	v := Capacity{Instances: 3, Remote: 2, Fresh: true, UserLimit: func(int64) (int, bool) { return 5, true }}
	s.Reconcile(1, v)
	delayed := a.Close()
	require.Same(t, s, delayed.Signal)
	c := watch(4) // C4's share is still 1; the ordinary C5 ceiling is 2
	v.Instances = 2
	s.Reconcile(1, v) // only C4's share grew, to the same seat already offered
	require.False(t, signaled(b.Ready()), "ordinary offer replayed")
	require.False(t, signaled(c.Ready()), "clamped ticket counted an occupied offer twice")
	delayed.Signal.Notify()
	require.Same(t, s, settleTicket(b).Signal)
	require.Nil(t, c.Close().Signal)
	requireDrained(t, q, s)
}

func TestSignalMixedRelease(t *testing.T) {
	q, s := New(4), new(Signal)
	watch := func(clamp int) *Ticket {
		ticket := q.Begin(1, 1, 0, 0, 0)
		ticket.Watch(Target{Signal: s, Clamp: clamp})
		return ticket
	}
	a, b, c := watch(0), watch(0), watch(0)
	view := Capacity{Instances: 2, Remote: 2, Fresh: true, UserLimit: func(int64) (int, bool) { return 8, true }}
	s.Reconcile(4, view) // one ordinary seat, through 5
	require.True(t, signaled(a.Ready()))
	d := watch(4) // blocked even at L=3, does not invalidate seat 5
	s.Released()
	s.Reconcile(3, view)
	require.Same(t, s, settleTicket(b).Signal)
	require.Nil(t, c.Close().Signal, "the release only created seat 4")
	require.Nil(t, d.Close().Signal)
	settleTicket(a)
	requireDrained(t, q, s)
}

func TestSignalHandoffWithInFlightWinner(t *testing.T) {
	q, s := New(4), new(Signal)
	watch := func(clamp int) *Ticket {
		ticket := q.Begin(1, 1, 0, 0, 0)
		ticket.Watch(Target{Signal: s, Clamp: clamp})
		return ticket
	}
	a, b, c, d := watch(0), watch(4), watch(0), watch(0)
	v := Capacity{Limit: 4, Instances: 1, UserLimit: func(int64) (int, bool) { return 5, true }}
	s.Handoff(4, v)
	s.Notify()
	require.False(t, signaled(a.Ready()), "a transfer without a live hint is not a release")
	s.Released() // L: 5 → 4, A has not retried yet
	first := a.Close().Signal
	require.Same(t, s, first)
	s.Reconcile(4, v)
	require.False(t, signaled(b.Ready()) || signaled(c.Ready()) || signaled(d.Ready()))

	// A's CAS restored L=5. A different release brings it back to 4 before
	// A can finish the retry. B cannot use the independent second hint.
	s.Released()
	second := b.Close().Signal
	require.Same(t, s, second)
	second.Handoff(4, v)
	require.True(t, signaled(c.Ready()))
	first.Settled()
	s.Reconcile(4, v)
	require.Nil(t, d.Close().Signal, "the transferred offer still counts")
	c.Close().Signal.Notify()
	requireDrained(t, q, s)
}

func TestSignalUnrestricted(t *testing.T) {
	q, s := New(3), new(Signal)
	owner := q.Begin(1, 1, 3, 0, 0)
	owner.Watch(Target{Signal: s, Clamp: 3})
	s.Released()
	require.Same(t, s, owner.Close().Signal)
	blocked := q.Begin(1, 1, 3, 0, 0)
	eligible := q.Begin(1, 2, 3, 0, 0) // same registration limit, but not restricted
	alsoEligible := q.Begin(1, 3, 5, 0, 0)
	blocked.Watch(Target{Signal: s, Clamp: 3})
	eligible.Watch(Target{Signal: s})
	alsoEligible.Watch(Target{Signal: s})
	view := Capacity{Limit: 3, UserLimit: func(int64) (int, bool) { return 5, true }}
	s.Handoff(3, view)
	require.False(t, signaled(blocked.Ready()), "restricted waiters must not ping-pong an unused wake")
	require.True(t, signaled(eligible.Ready()), "registration limit can be stale after a reload")
	require.False(t, signaled(alsoEligible.Ready()), "one grant can only wake one waiter")
	eligible.Close().Signal.Handoff(3, view)
	require.True(t, signaled(alsoEligible.Ready()))
	alsoEligible.Close().Signal.Handoff(3, view)
	require.False(t, signaled(blocked.Ready()), "never fall back to another restricted waiter")
	s.Released()
	require.True(t, signaled(blocked.Ready()), "filtered handoff must preserve skipped waiters")
	settleTicket(blocked)
	requireDrained(t, q, s)
}

func TestTicketMultiTarget(t *testing.T) {
	q := New(4)
	a := Target{Signal: new(Signal), ID: 1, Limit: 1}
	b := Target{Signal: new(Signal), ID: 2, Limit: 1}
	c := Target{Signal: new(Signal), ID: 3, Limit: 1}
	first := q.Begin(1, 1, 0, 0, 0)
	second := q.Begin(2, 2, 0, 0, 0)
	full := q.Begin(3, 3, 0, 0, 0)
	other := q.Begin(4, 4, 0, 0, 0)
	first.Watch(a)
	first.Watch(a)
	first.Watch(b)
	second.Watch(a)
	require.False(t, second.Armed(), "the first ticket should have charged A")
	second.Watch(b)
	full.Watch(a)
	full.Watch(b)
	other.Watch(c)
	require.True(t, first.Armed() && second.Armed() && other.Armed())
	require.False(t, full.Armed())
	full.Close()

	b.Signal.Released() // first charged A, but a release of B must wake it too.
	require.True(t, signaled(first.Ready()))
	require.False(t, signaled(second.Ready()))
	a.Signal.Released() // Skip the already notified first ticket, even before Close.
	require.True(t, signaled(second.Ready()))
	require.False(t, signaled(other.Ready()))
	require.True(t, settleTicket(first) == b)
	require.Zero(t, first.Close())
	require.True(t, settleTicket(second) == a)
	require.Zero(t, other.Close())
	requireDrained(t, q, a.Signal, b.Signal, c.Signal)
}

func TestTicketRecheck(t *testing.T) {
	a := Target{Signal: new(Signal), ID: 1, Limit: 1}
	b := Target{Signal: new(Signal), ID: 2, Limit: 1}
	c := Target{Signal: new(Signal), ID: 3, Limit: 1}
	for _, tc := range []struct {
		name    string
		checked []Target
		stable  bool
	}{
		{"reordered with duplicates", []Target{b, b, a}, true},
		{"lost anchor", []Target{b}, false},
		{"new signal", []Target{a, b, c}, false},
		{"switched signal", []Target{b, c}, false},
		{"new limit", []Target{{Signal: a.Signal, ID: 1, Limit: 3}, b}, false},
		{"replacement", []Target{{Signal: c.Signal, ID: 1, Limit: 1}, b}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := New(1)
			ticket := q.Begin(1, 1, 1, 1, 32)
			ticket.Watch(a)
			ticket.Watch(b)
			ticket.Recheck()
			c.Signal.Released() // release before a newly discovered resource could subscribe
			for _, target := range tc.checked {
				ticket.Watch(target)
			}
			require.Equal(t, tc.stable, ticket.Armed())
			require.Equal(t, !tc.stable, ticket.Changed())
			require.Equal(t, 2, q.watching, "a recheck never adds fresh unchecked subscriptions")
			ticket.Close()
			requireDrained(t, q, a.Signal, b.Signal, c.Signal)
		})
	}
}

func TestTicketMultiTargetBounds(t *testing.T) {
	q := New(9)
	signals := make([]Signal, 8193)
	var tickets []*Ticket
	for i := range 8 {
		ticket := q.Begin(int64(i), int64(i), 1, 1, 0)
		require.NotNil(t, ticket)
		for j := range 8192 {
			ticket.Watch(Target{Signal: &signals[j], ID: int64(j + 1), Limit: 16})
		}
		ticket.Watch(Target{Signal: &signals[0], ID: 1, Limit: 16}) // duplicate, not #8193
		require.True(t, ticket.Armed())
		tickets = append(tickets, ticket)
	}
	gate := Target{Signal: &signals[8192]}
	extra := q.Begin(9, 9, 1, 1, 0)
	extra.Watch(gate) // #65537, including gate watches
	require.False(t, extra.Armed())
	extra.Close()
	tickets[0].Close()
	tickets[1].Watch(Target{Signal: &signals[8192], ID: 8193, Limit: 1})
	require.False(t, tickets[1].Armed(), "must not wait on a truncated set")
	for _, ticket := range tickets[1:] {
		ticket.Close()
	}
	requireDrained(t, q, &signals[0], &signals[8191], &signals[8192])
}

func TestQueueStop(t *testing.T) {
	q := New(2)
	ticket := q.Begin(1, 1, 1, 1, 10)
	gate := Target{Signal: new(Signal)}
	ticket.Watch(gate)
	require.True(t, ticket.Armed())
	done := q.Done()
	require.False(t, signaled(done))
	q.Stop()
	q.Stop()
	require.True(t, signaled(done))
	require.False(t, ticket.Armed())
	require.Nil(t, q.Begin(2, 2, 0, 0, 0))
	require.Zero(t, ticket.Close())
	require.Zero(t, ticket.Close())
	requireDrained(t, q, gate.Signal)
}

func TestIdleNotifyAllocs(t *testing.T) {
	var s Signal
	require.Zero(t, testing.AllocsPerRun(1000, s.Notify))
	require.Zero(t, testing.AllocsPerRun(1000, func() { s.Released() }))
	q := New(1)
	first := q.Begin(1, 1, 1, 1, 0)
	first.Watch(Target{Signal: &s})
	s.Released()
	grant := first.Close().Signal
	require.Same(t, &s, grant)
	ticket := q.Begin(1, 1, 1, 1, 0)
	ticket.Watch(Target{Signal: &s})
	require.True(t, ticket.Armed())
	grant.Notify()
	require.True(t, signaled(ticket.Ready()))
	require.Same(t, &s, settleTicket(ticket).Signal)
	requireDrained(t, q, &s)
	require.Zero(t, testing.AllocsPerRun(1000, s.Notify))

	s.mu.Lock()
	defer s.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.Notify()
		s.Released()
		s.Reconcile(0, Capacity{})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("idle notification waited on the signal lock")
	}
}
