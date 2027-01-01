// Package admission bounds local waits and signals when to retry acquisition.
// A wake is only a hint; no ticket reserves execution capacity.
package admission

import (
	"sync"
	"sync/atomic"
)

const (
	maxBytes         = 64 << 20
	maxTicketWatches = 8192
	maxQueueWatches  = 65536
)

// Signal is a stable, zero-value-ready FIFO for one resource. Do not copy it.
type Signal struct {
	first  atomic.Pointer[watch] // idle releases need only a load
	offers atomic.Int64          // winners yet to retry or pass their hint
	mu     sync.Mutex
	last   *watch
	linked int // bounds a publication even if woken callers immediately requeue
}

// Target names a busy account (positive Limit) or an already charged gate (zero).
type Target struct {
	Signal *Signal
	ID     int64
	Limit  int
	Clamp  int // Positive only for users subject to a frozen request-local cap.
	Kind   ResourceKind
}

func (t Target) Key() ResourceKey { return ResourceKey{ID: t.ID, Kind: t.Kind} }

// Pending is a cold retirement check. The lock covers unlink → offer and
// transfer → claim: two independent loads could see a false idle interval.
func (s *Signal) Pending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.linked != 0 || s.offers.Load() != 0
}

type watch struct {
	target     Target
	ticket     *Ticket
	prev, next *watch
	confirmed  bool // accessed only by the ticket owner
}

// Released offers the position just vacated to one interested waiter.
func (s *Signal) Released() {
	if s.first.Load() != nil {
		s.notify(false, nil)
	}
}

// Settled ends ownership after retrying this resource, whether acquired or
// still full. Do this before trying to register another ticket.
func (s *Signal) Settled() { s.offers.Add(-1) }

// Notify passes an unused hint to one waiter or retires it if none remain.
func (s *Signal) Notify() {
	if s.offers.Load() != 0 {
		s.notify(true, nil)
	}
}

func (s *Signal) notify(transfer bool, eligible func(*watch) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notifyLocked(transfer, eligible)
}

func (s *Signal) notifyLocked(transfer bool, eligible func(*watch) bool) {
	if transfer {
		if s.offers.Load() == 0 {
			return
		}
		s.Settled() // claim replaces this one hint or it expires here.
	}
	for w := s.first.Load(); w != nil; {
		next := w.next
		if (eligible == nil || eligible(w)) && s.claim(w) {
			return
		}
		w = next
	}
}

// Caller holds s.mu. Another resource may already own the wake.
func (s *Signal) claim(w *watch) bool {
	s.unlink(w)
	if !w.ticket.winner.CompareAndSwap(nil, &w.target) {
		return false
	}
	s.offers.Add(1)
	close(w.ticket.ready)
	return true
}

// Caller holds s.mu. Notify may have already removed the node before Close.
func (s *Signal) unlink(w *watch) {
	if w.prev != nil {
		w.prev.next = w.next
	} else if s.first.Load() == w {
		s.first.Store(w.next)
	} else {
		return
	}
	s.linked--
	if w.next != nil {
		w.next.prev = w.prev
	} else {
		s.last = w.prev
	}
	w.prev, w.next = nil, nil
}

// Queue accounts for waiting tickets and watches across all local resources.
type Queue struct {
	mu         sync.Mutex
	done       chan struct{}
	maxWaiting int
	waiting    int
	bytes      int
	watching   int
	users      map[int64]int
	keys       map[int64]int
	accounts   map[ResourceKey]int
}

func New(maxWaiting int) *Queue {
	return &Queue{
		maxWaiting: maxWaiting,
		done:       make(chan struct{}),
		users:      make(map[int64]int),
		keys:       make(map[int64]int),
		accounts:   make(map[ResourceKey]int),
	}
}

func (q *Queue) Depth() (waiting int, bytes int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.waiting, q.bytes
}

func (q *Queue) Done() <-chan struct{} { return q.done }

func (q *Queue) stopped() bool {
	select {
	case <-q.done:
		return true
	default:
		return false
	}
}

// Stop rejects new tickets and wakes all owners on Done to close their tickets.
func (q *Queue) Stop() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.stopped() {
		close(q.done)
	}
}

func positions(limit, ceiling int) int {
	if limit == 0 {
		return ceiling
	}
	return min(1+(limit-1)/2, ceiling)
}

// Begin charges process and tenant limits before any target collection. Even
// unarmed tickets must be closed. A refusal returns nil without charging.
func (q *Queue) Begin(userID, keyID int64, userLimit, keyLimit, bytes int) *Ticket {
	return q.begin(userID, keyID, userLimit, keyLimit, bytes, nil)
}

// BeginDelay charges the same positions as a wait on this account. The owner
// waits on its own timer, cancellation or Done and must Close on every exit.
func (q *Queue) BeginDelay(userID, keyID int64, userLimit, keyLimit, bytes int, account Target) *Ticket {
	if !account.Key().valid() || account.Limit <= 0 {
		return nil
	}
	return q.begin(userID, keyID, userLimit, keyLimit, bytes, &account)
}

func (q *Queue) begin(userID, keyID int64, userLimit, keyLimit, bytes int, delay *Target) *Ticket {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.stopped() || q.waiting >= q.maxWaiting || bytes < 0 || bytes > maxBytes-q.bytes ||
		userLimit < 0 || keyLimit < 0 ||
		q.users[userID] >= positions(userLimit, 16) || q.keys[keyID] >= positions(keyLimit, 8) {
		return nil
	}
	if delay != nil && !q.chargeAccount(*delay) {
		return nil
	}
	q.waiting++
	q.bytes += bytes
	q.users[userID]++
	q.keys[keyID]++
	t := &Ticket{q: q, userID: userID, keyID: keyID, bytes: bytes}
	if delay == nil {
		t.ready = make(chan struct{})
		t.watches = make(map[*Signal]*watch)
	} else {
		t.position = &Target{ID: delay.ID, Kind: delay.Kind, Limit: delay.Limit}
	}
	return t
}

// Caller holds q.mu and supplies a positive account limit.
func (q *Queue) chargeAccount(account Target) bool {
	k := account.Key()
	if q.accounts[k] >= positions(account.Limit, 16) {
		return false
	}
	q.accounts[k]++
	return true
}

// Ticket has one owner for registration and Close. Only the winner is shared
// between different signals; no two signal locks are ever held together.
type Ticket struct {
	q             *Queue
	userID, keyID int64
	bytes         int
	ready         chan struct{}
	winner        atomic.Pointer[Target]
	watches       map[*Signal]*watch
	position      *Target
	refused       bool
	rechecking    bool
	changed       bool
	unconfirmed   int
}

// Watch registers all distinct signals but charges only the first available
// account position. Overflow invalidates the entire registration, not just its tail.
func (t *Ticket) Watch(target Target) {
	q, s := t.q, target.Signal
	if t.watches == nil || t.refused {
		return
	}
	seen := t.watches[s]
	if t.rechecking {
		if seen == nil || seen.target != target {
			t.changed = true
		} else if !seen.confirmed {
			seen.confirmed = true
			t.unconfirmed--
		}
		return
	}
	if seen != nil {
		return
	}
	if s == nil || target.Limit < 0 || (target.Limit > 0 && !target.Key().valid()) || len(t.watches) >= maxTicketWatches {
		t.refused = true
		return
	}
	q.mu.Lock()
	if q.stopped() || q.watching >= maxQueueWatches {
		q.mu.Unlock()
		t.refused = true
		return
	}
	q.watching++
	w := &watch{target: target, ticket: t}
	if t.position == nil && (target.Limit == 0 || q.chargeAccount(target)) {
		t.position = &w.target
	}
	q.mu.Unlock()
	t.watches[s] = w
	s.mu.Lock()
	w.prev = s.last
	if s.last != nil {
		s.last.next = w
	} else {
		s.first.Store(w)
	}
	s.last = w
	s.linked++
	s.mu.Unlock()
}

// Recheck freezes the subscriptions for one final walk. Watch now confirms
// existing targets only: a new signal has not had a post-subscription check,
// and a missing one may own the charged position. Either requires a new ticket.
func (t *Ticket) Recheck() {
	t.rechecking = true
	t.unconfirmed = len(t.watches)
}

func (t *Ticket) Changed() bool {
	return !t.refused && (t.changed || t.unconfirmed != 0)
}

func (t *Ticket) Armed() bool {
	return t.position != nil && !t.refused && !t.Changed() && !t.q.stopped()
}

func (t *Ticket) Ready() <-chan struct{} { return t.ready }

// Watching is an owner-only check on the cold path. An unrelated candidate
// need not enter a signal's retry protocol just because a ticket exists.
func (t *Ticket) Watching(s *Signal) bool { return t.watches[s] != nil }

// Won reports whether this ticket already owns a hint from s. Close still
// transfers ownership to the caller; a losing watch on s is not a hint.
func (t *Ticket) Won(s *Signal) bool {
	won := t.winner.Load()
	return won != nil && won != &closed && won.Signal == s
}

func refund[K comparable](counts map[K]int, id K) {
	counts[id]--
	if counts[id] == 0 {
		delete(counts, id)
	}
}

var closed Target // non-nil winner prevents claims during cancellation

// Close detaches all watches and refunds all positions. A non-nil returned
// signal is still owned: call Settled after retry, or Notify/Handoff to pass it.
func (t *Ticket) Close() Target {
	q := t.q
	if q == nil {
		return Target{}
	}
	won := t.winner.Swap(&closed)
	for s, w := range t.watches {
		s.mu.Lock()
		s.unlink(w)
		s.mu.Unlock()
	}
	q.mu.Lock()
	q.waiting--
	q.bytes -= t.bytes
	q.watching -= len(t.watches)
	refund(q.users, t.userID)
	refund(q.keys, t.keyID)
	if a := t.position; a != nil && a.Limit > 0 {
		refund(q.accounts, a.Key())
	}
	q.mu.Unlock()
	t.q, t.position, t.watches = nil, nil, nil
	if won != nil {
		return *won
	}
	return Target{}
}
