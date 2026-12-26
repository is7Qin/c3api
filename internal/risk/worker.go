// SPDX-License-Identifier: AGPL-3.0-or-later

package risk

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/is7qin/c3api/internal/worker"
)

// Event is passed by value at an attributable rejection. Zero At means now.
// Session, Source and Model may be borrowed until Observe returns.
type Event struct {
	UserID, KeyID, GroupID, AccountID int64
	Session, Source, Model            string
	At                                time.Time `json:"-"`
	seen                              *watermark
}

// NewEvent freezes the release evidence at rejection, before a pending WS
// write can delay confirmation. No request bytes are held while waiting.
func (e *Engine) NewEvent() *Event {
	return &Event{seen: e.view.Load().seen, At: e.now()}
}

type queued struct {
	Event
	until int64
}

func validSource(s string) bool {
	switch s {
	case "session-id", "x-session-id", "thread-id", "prompt_cache_key", "conversation_id", "session_id":
		return true
	}
	return false
}

func (e *Engine) Observe(ev Event) {
	if !e.CanObserve() || ev.KeyID <= 0 || !validSource(ev.Source) || !validSession(ev.Session) {
		return
	}
	v := e.view.Load()
	p := v.policy
	if p.Mode != "observe" && p.Mode != "enforce" {
		return
	}
	if ev.seen == nil {
		ev.seen = v.seen
	}
	if ev.At.IsZero() {
		ev.At = e.now()
	}
	ev.At = ev.At.UTC()
	ev.Session, ev.Source = strings.Clone(ev.Session), strings.Clone(ev.Source)
	if !validSession(ev.Model) {
		ev.Model = "" // oversized or sensitive model metadata cannot suppress a valid rejection
	} else {
		ev.Model = strings.Clone(ev.Model)
	}
	q := queued{ev, ev.At.Add(time.Duration(p.TTLHours) * time.Hour).UnixMicro()}
	// Only rejection producers participate in the one-time shutdown barrier.
	if !e.queueMu.TryRLock() {
		e.queueDropped.Add(1)
		return
	}
	defer e.queueMu.RUnlock()
	if e.closed.Load() {
		return
	}
	select {
	case e.queue <- q:
	default:
		e.queueDropped.Add(1)
	}
}

func (e *Engine) Name() string { return "risk" }

func (e *Engine) Start(ctx context.Context) error {
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	if e.done != nil || e.closed.Load() {
		return errors.New("risk worker already started or closed")
	}
	e.refresh(ctx)
	e.tick(ctx)
	loop, cancel := context.WithCancel(context.WithoutCancel(ctx))
	e.cancel = cancel
	e.done = worker.GoLoop(loop, e.Name(), e.log, e.loop)
	return nil
}

func (e *Engine) Wake() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *Engine) refresh(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	e.reload(ctx)
}

func (e *Engine) loop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	backstop := time.NewTicker(30 * time.Second)
	defer backstop.Stop()
	// A shutdown signal must not masquerade as a policy failure or abort
	// an in-flight write. Each operation imposes its own timeout.
	work := context.WithoutCancel(ctx)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-backstop.C:
			e.refresh(work)
			continue
		case <-e.wake:
			e.refresh(work)
		case <-t.C:
			if e.view.Load().policy.Mode == "" {
				e.refresh(work)
			}
		}
		if ctx.Err() == nil {
			e.tick(work)
		}
	}
}

func (e *Engine) tick(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	if e.flush(ctx) != nil || e.sync(ctx) != nil {
		e.syncErrors.Add(1)
		e.log.Warn("risk session sync failed")
	}
}

// Only coalesce triggers with the same release evidence. Otherwise a stale
// trigger from a fast producer could supply metadata for a fresh one.
type batchKey struct {
	id   sessionID
	seen *watermark
}

type batchRow struct {
	queued
	times []int64
}

// Close can take exclusive ownership of the remaining queue on timeout.
// Producers share this lock; Redis I/O is always outside the barrier.
func (e *Engine) takeBatch() (map[batchKey]*batchRow, int) {
	e.queueMu.RLock()
	defer e.queueMu.RUnlock()
	n := len(e.queue)
	if n == 0 {
		return nil, 0
	}
	rows := make(map[batchKey]*batchRow)
	for range n {
		q := <-e.queue
		key := batchKey{digest(q.KeyID, q.Session), q.seen}
		r := rows[key]
		if r == nil {
			r = &batchRow{}
			rows[key] = r
		}
		if !r.At.After(q.At) {
			r.queued = q
		}
		r.times = append(r.times, q.At.UnixMicro())
	}
	return rows, n
}

func (e *Engine) flush(ctx context.Context) error {
	rows, n := e.takeBatch()
	if n == 0 {
		return nil
	}
	p := e.view.Load().policy
	if ctx.Err() != nil || p.Mode == "" || p.Mode == "off" {
		e.writeLost.Add(int64(n))
		return ctx.Err()
	}
	var batch []any
	pending := n
	for key, r := range rows {
		batch = appendRow(batch, key.id, r)
		n -= len(r.times)
		if n != 0 && len(batch) < batchSize*rowArgs {
			continue
		}
		if _, err := e.mutate(ctx, e.now().UnixMicro(), p.Capacity, "", batch); err != nil {
			e.writeLost.Add(int64(pending))
			return err // an ambiguous result must never be retried
		}
		pending = n
		batch = batch[:0]
	}
	return nil
}

func (e *Engine) Close(ctx context.Context) error {
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	if e.closed.Load() {
		return e.closeErr
	}
	// No producer can pass its final admission check once draining begins.
	e.queueMu.Lock()
	e.closed.Store(true)
	e.queueMu.Unlock()
	if e.cancel != nil {
		e.cancel()
		select {
		case <-e.done:
		case <-ctx.Done():
			// Any in-flight batch is already owned by the worker. Only
			// abandon entries it has not taken, without waiting on I/O.
			e.queueMu.Lock()
			n := len(e.queue)
			for range n {
				<-e.queue
			}
			e.writeLost.Add(int64(n))
			e.queueMu.Unlock()
			e.closeErr = ctx.Err()
			return e.closeErr
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	e.closeErr = e.flush(ctx)
	return e.closeErr
}

type stats struct {
	QueueDropped    int64 `json:"risk_queue_dropped"`
	CapacityDropped int64 `json:"risk_capacity_dropped"`
	StaleDropped    int64 `json:"risk_stale_dropped"`
	WriteLost       int64 `json:"risk_write_lost"`
	SyncErrors      int64 `json:"risk_sync_errors"`
	PolicyErrors    int64 `json:"risk_policy_errors"`
}

func (e *Engine) Stats() any {
	return stats{e.queueDropped.Load(), e.capacityDropped.Load(), e.staleDropped.Load(), e.writeLost.Load(), e.syncErrors.Load(), e.policyErrors.Load()}
}

var _ worker.Worker = (*Engine)(nil)
