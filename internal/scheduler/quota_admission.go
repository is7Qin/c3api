// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"slices"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/pkg/logx"
)

// QuotaSource is the first dispatch's fence, not a fresh read at failure time.
func QuotaSource(sel *Selection) *QuotaOrigin {
	if sel != nil {
		if pick, ok := sel.Handle.(*selection); ok {
			return pick.lease.quota
		}
	}
	return nil
}

func (p *selection) quotaKey() HealthKey {
	return HealthKey{p.AccountID, "*", p.CandidateFingerprint, p.identityRevision()}
}

func (s *Scheduler) quotaCandidate(k HealthKey, failureEpoch, templateID int64) (credential.Type, *snapshotStatic) {
	typ, current, _ := s.currentCandidate(k, failureEpoch, templateID)
	return typ, current
}

// Only reject against today's view. Never borrow K/E from it for a report.
// The egress runtime must come from the same publication as the static leaf.
func (s *Scheduler) currentCandidate(k HealthKey, failureEpoch, templateID int64) (credential.Type, *snapshotStatic, *sharedRuntime) {
	v := s.view.Load()
	if v == nil || v.static == nil {
		return "", nil, nil
	}
	f, ok := v.static.facts[k.AccountID]
	if !ok || f.fingerprint != k.Identity || f.revision != k.IdentityRevision || f.planKey.failureEpoch != failureEpoch ||
		f.templateID != templateID || !f.planKey.flags.has(planKeyRoutable) || f.account.statePtr().status == domain.StatusDisabled ||
		s.latch.IsLatched(k.AccountID, k.Identity, k.IdentityRevision) {
		return "", nil, nil
	}
	return f.planKey.credentialType, f.static, f.account.runtime
}

// QuotaCheck is a single-use receipt. Only the winning selection carries it;
// neither the published view nor a delayed write owns the dispatch handle.
type QuotaCheck struct {
	s          *Scheduler
	source     quotaChange
	templateID int64
	deadline   time.Time
	done       atomic.Bool
}

func QuotaCheckFor(sel *Selection) *QuotaCheck {
	if o := QuotaSource(sel); o != nil {
		return o.check
	}
	return nil
}

func (q *QuotaCheck) Deadline() time.Time { return q.deadline }

// Read the same local eligibility and both ordinary constraints before and
// after the remote handoff. The second read must see our exact receipt, not
// simply a suspended account (a clear or a newer lease wins).
func (s *Scheduler) reviewCurrent(p *selection, c quotaChange, at time.Time) bool {
	_, current := s.quotaCandidate(c.Key, c.FailureEpoch, p.TemplateID)
	if current == nil || current != p.lease.frozen || p.lease.released.Load() {
		return false
	}
	if _, ok := s.admitSupplier(p.AccountID, current.acc.SupplierUserID); !ok {
		return false
	}
	if set := current.egressSet; set != nil && (p.ProxyID == nil || !set.usable(p.lease.acc.runtime, set.member(*p.ProxyID))) {
		return false
	}
	key := c.Key
	key.Quality = c.Quality
	state, o := s.health.reservationHealth(key, c.FailureEpoch, at)
	return state == StateProbing && o.Due() && o.version == c.Origin.version && o.seen.healthEpoch == c.Origin.seen.healthEpoch
}

// ClaimQuota performs one bounded CAS after final request validation, never
// inside the candidate scan. Use elapsed local time, not a comparison between
// two machines' wall clocks. Redis starts its millisecond lease no earlier.
func (s *Scheduler) ClaimQuota(ctx context.Context, sel *Selection, quality string, budget time.Duration) (*QuotaCheck, bool) {
	o := QuotaSource(sel)
	if !o.Due() || ctx.Err() != nil {
		return nil, false
	}
	pick := sel.Handle.(*selection)
	change := quotaChange{Key: pick.quotaKey(), FailureEpoch: pick.failureEpoch(), Origin: o, Op: quotaClaim, Quality: quality}
	if !s.reviewCurrent(pick, change, s.timeNow()) {
		return nil, false
	}
	start := time.Now()
	if d, ok := ctx.Deadline(); ok {
		budget = min(budget, d.Sub(start))
	}
	if budget <= 0 {
		return nil, false
	}
	deadline := start.Add(budget)
	// Round the duration up and cover Redis TIME's sub-millisecond truncation.
	change.Lease = (budget + time.Millisecond - 1).Truncate(time.Millisecond) + time.Millisecond
	write, cancel := context.WithDeadline(ctx, start.Add(min(budget, time.Second)))
	defer cancel()
	r, err := s.health.applyQuota(write, change)
	if err != nil || !r.Accepted {
		return nil, false
	}
	_ = s.health.publishQuota(write, r)
	change.Origin = r.leaseOrigin()
	check := &QuotaCheck{s: s, source: change, templateID: pick.TemplateID, deadline: deadline}
	if write.Err() != nil || !s.reviewCurrent(pick, change, time.UnixMilli(r.Record.NextCheckAt)) || !time.Now().Before(deadline) {
		check.Finish(ctx, false)
		return nil, false
	}
	private := *change.Origin
	private.check = check
	pick.lease.quota = &private
	return check, true
}

// Finish and ReportQuota share the local gate and Redis's exact lease CAS.
// If the result cannot be committed the lease already contains the fallback.
func (q *QuotaCheck) Finish(ctx context.Context, completed bool) {
	if !q.done.CompareAndSwap(false, true) {
		return
	}
	c := q.source
	if _, current := q.s.quotaCandidate(c.Key, c.FailureEpoch, q.templateID); current == nil {
		return
	}
	c.Op = quotaUncertain
	if completed && ctx.Err() == nil && time.Now().Before(q.deadline) {
		c.Op = quotaCompleted
	}
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if r, err := q.s.health.applyQuota(write, c); err == nil && r.Accepted {
		_ = q.s.health.publishQuota(write, r)
	}
}

// NextQuotaRound is local-only. An established connection can never enter review.
func (s *Scheduler) NextQuotaRound(sel *Selection) (*QuotaOrigin, bool) {
	if s.health == nil {
		return nil, true
	}
	pick, ok := sel.Handle.(*selection)
	if !ok {
		return nil, false
	}
	if o := pick.lease.quota; o != nil && o.check != nil && !o.check.done.Load() {
		return nil, false // even a concurrent manual clear cannot overlap the review round
	}
	key := pick.quotaKey()
	if _, current := s.quotaCandidate(key, pick.failureEpoch(), pick.TemplateID); current == nil {
		return nil, false
	}
	// Ordinary throttles affect new reservations, not an existing connection.
	// With no review time, only a quota barrier withholds the dispatch source.
	_, origin := s.health.reservationHealth(key, pick.failureEpoch(), time.Time{})
	return origin, origin != nil
}

// SameAuthority compares the frozen fences used by applyQuota. A health
// sweep can replace the view without changing this account's evidence.
func (o *QuotaOrigin) SameAuthority(other *QuotaOrigin, accountID int64) bool {
	return o == other || o != nil && other != nil && o.seen.healthEpoch == other.seen.healthEpoch &&
		o.version == other.version && o.cycle == other.cycle && o.round == other.round && o.lease == other.lease &&
		o.due == other.due && o.observed(accountID) == other.observed(accountID)
}

// Immutable after publication. No credential, request, Selection, or routing
// root escapes into pending work.
type pendingQuota struct {
	quotaChange
	templateID int64
	reason     string
	lostAck    bool // a possible new round still needs confirmation by sync
}

type quotaLogKey struct {
	accountID int64
	reason    string
}

// Only keys live in the retry queue. The wildcard health row is the unique
// pending fact. A scheduled key is either being written or waiting, never both.
type quotaWork struct {
	scheduled map[HealthKey]bool
	retry     []HealthKey
	retire    map[HealthKey]quotaChange
	logged    map[quotaLogKey]time.Time
}

func (w *quotaWork) schedule(k HealthKey) bool {
	if w.scheduled[k] {
		return false
	}
	if w.scheduled == nil {
		w.scheduled = make(map[HealthKey]bool)
	}
	w.scheduled[k] = true
	return true
}

func (o *QuotaOrigin) observed(id int64) int64 { return max(o.seen.gen, o.clears[id]) }

// A rejected CAS alone is not a recovery: a lost watermark or a counter
// rewind can also reject it. Require positive coverage in the published view.
func (p *pendingQuota) covered(v *healthView, row healthRow, now int64) bool {
	o := p.Origin
	seen := o.observed(p.Key.AccountID)
	// A successful sweep proves clears in this token even across Redis runs.
	if clear := v.origin.clears[p.Key.AccountID]; clear != 0 && (v.epoch.token != o.seen.token || clear > seen) {
		return true
	}
	q := row.quota
	if q == nil || row.isolated || q.FailureEpoch != p.FailureEpoch || row.origin.seen.healthEpoch != v.epoch {
		return false
	}
	if v.epoch.token != o.seen.token {
		// Counters cannot be compared across tokens. Require a verified completion fence.
		return q.Cleared != 0
	}
	if o.lease != 0 {
		return q.Generation > o.version || (q.Lease == o.lease && q.LeaseUntil <= now)
	}
	if q.Cleared > seen {
		return true
	}
	return q.Stage > 0 && (q.Stage > 1 || q.Lease != 0 || p.NotBefore.UnixMilli() <= max(q.NotBefore, now))
}

// A receipt and a later sweep publish the same round. A clear, an active
// lease or a subsequent cycle can cover pending without confirming its report.
func (p *pendingQuota) confirmed(v *healthView, row healthRow, r quotaReceipt, lostAck bool) bool {
	q, o := row.quota, p.Origin
	if q == nil || row.isolated || q.FailureEpoch != p.FailureEpoch || q.Lease != 0 ||
		row.origin.seen.healthEpoch != v.epoch || v.epoch.token != o.seen.token {
		return false
	}
	if !lostAck {
		return r.Accepted && r.Stamp.gen == q.Round && r.Record.Round == q.Round
	}
	if o.lease != 0 {
		return q.Cycle == o.cycle && q.Round > o.version
	}
	return q.Stage == 1 && q.Cleared <= o.observed(p.Key.AccountID)
}

// ReportQuota receives only the canonical rejection reason from the provider
// adapter. An ordinary rule may lengthen the suspension but never veto it.
func (s *Scheduler) ReportQuota(ctx context.Context, sel *Selection, origin *QuotaOrigin, groupID int64, reason string, notBefore time.Time) {
	h := s.health
	if h == nil || origin == nil {
		return
	}
	if check := origin.check; check != nil {
		if !check.done.CompareAndSwap(false, true) {
			return
		}
		origin = check.source.Origin
	}
	pick := sel.Handle.(*selection)
	key, failureEpoch := pick.quotaKey(), pick.failureEpoch()
	floor := s.rule.QuotaFloor(rule.Event{AccountID: key.AccountID, TemplateID: pick.TemplateID, GroupID: groupIDPtr(groupID),
		Model: pick.Model, Kind: rule.Kind429, HTTPStatus: new(429), ErrorMessage: domain.ResponsesQuotaMessage})
	p := &pendingQuota{quotaChange: quotaChange{Key: key, FailureEpoch: failureEpoch, Origin: origin, Op: quotaExhausted,
		RuleMinimum: floor, NotBefore: notBefore}, templateID: pick.TemplateID, reason: reason}
	now := h.currentMs()
	h.publishMu.Lock()
	v := h.view.Load()
	row, found := v.lookup(key)
	if !found {
		row.State = StateReady
	}
	// Recovery can advance E without changing the health origin. Validate at
	// publication, not before waiting for the lock: stale work cannot rely on
	// the next successful Redis sweep to unblock the recovered account.
	if _, current := s.quotaCandidate(key, failureEpoch, pick.TemplateID); current == nil || p.covered(v, row, now) {
		h.publishMu.Unlock()
		return
	}
	// Only duplicate deliveries in the same E and lease can strengthen a bound.
	if prior := row.pending; prior != nil && prior.FailureEpoch >= failureEpoch {
		if prior.FailureEpoch != failureEpoch || prior.Origin.lease != origin.lease || !notBefore.After(prior.NotBefore) {
			h.publishMu.Unlock()
			return
		}
		*p = *prior
		p.NotBefore = notBefore
	}
	row.pending = p
	h.putPending(v, key, row)
	start := s.quota.schedule(key)
	h.publishMu.Unlock()
	if start {
		write, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		s.writePendingQuota(write, key)
	}
}

// Caller holds publishMu. Local evidence carries no shared generation.
func (h *RuntimeHealth) putPending(v *healthView, key HealthKey, row healthRow) {
	e := v.edit(healthStamp{healthEpoch: v.epoch})
	e.put(key, row)
	h.view.Store(&e.healthView)
}

func (s *Scheduler) writePendingQuota(ctx context.Context, key HealthKey) {
	h := s.health
	h.publishMu.Lock()
	v := h.view.Load()
	row, _ := v.lookup(key)
	p := row.pending
	change, retiring := s.quota.retire[key]
	var canStart bool
	if !retiring && p != nil && !p.covered(v, row, h.currentMs()) {
		change = p.quotaChange
		canStart = p.Origin.lease != 0 || row.quota == nil || row.quota.Stage == 0
	}
	h.publishMu.Unlock()

	var r quotaReceipt
	var err error
	var usage bool
	if retiring {
		r, err = h.applyQuota(ctx, change)
	} else if p != nil {
		if typ, current := s.quotaCandidate(key, p.FailureEpoch, p.templateID); current != nil {
			if change.Origin != nil {
				r, err = h.applyQuota(ctx, change)
			}
			usage = typ.HasUsageFace()
		}
	}
	if r.Accepted || r.Absent {
		err = h.publishQuota(ctx, r)
	}

	h.publishMu.Lock()
	v = h.view.Load()
	row, _ = v.lookup(key)
	now := h.currentMs()
	if retiring && err == nil && s.quota.retire[key].Origin == change.Origin {
		delete(s.quota.retire, key)
	}
	var confirmed bool
	if pending := row.pending; !retiring && p != nil && pending != nil && pending.FailureEpoch == p.FailureEpoch && pending.Origin == p.Origin {
		lostAck := pending.lostAck || canStart && err != nil
		confirmed = pending.confirmed(v, row, r, lostAck)
		lostAck = lostAck && !confirmed
		if pending.covered(v, row, now) {
			row.pending = nil
			h.putPending(v, key, row)
		} else if pending.lostAck != lostAck {
			// Keep a stronger in-flight bound, but consume the window request once.
			next := *pending
			next.lostAck = lostAck
			row.pending = &next
			h.putPending(v, key, row)
		}
	}
	_, retire := s.quota.retire[key]
	if row.pending != nil || retire {
		s.quota.retry = append(s.quota.retry, key)
	} else {
		delete(s.quota.scheduled, key)
	}
	var reason string
	var stage int64
	if confirmed {
		reason, stage = p.reason, row.quota.Stage
	} else if err != nil || row.pending == p && p != nil && !r.Accepted {
		reason = "write_pending"
	}
	logKey := quotaLogKey{key.AccountID, reason}
	log := reason != "" && now-s.quota.logged[logKey].UnixMilli() >= time.Minute.Milliseconds()
	if log {
		if s.quota.logged == nil {
			s.quota.logged = make(map[quotaLogKey]time.Time)
		}
		s.quota.logged[logKey] = time.UnixMilli(now)
	}
	h.publishMu.Unlock()
	if log {
		s.log.Warn("quota suspension", logx.Int64("account_id", key.AccountID), logx.String("reason", reason), logx.Int64("stage", stage))
	}
	if confirmed && usage && s.cfg.QuotaQueue != nil {
		s.cfg.QuotaQueue.Enqueue(QuotaTask{AccountID: key.AccountID, Fingerprint: key.Identity, IdentityRevision: key.IdentityRevision,
			Quality: key.Quality, State: StateRetryAfter, FailureEpoch: p.FailureEpoch, Origin: row.quota.origin(row.origin.seen)})
	}
}

// Both failure and recovery advance E. Only a verified identity with failed_at
// clear can prove an older E obsolete. Never retain the account or credentials.
type quotaAccountProof struct {
	fingerprint              string
	revision, recoveredEpoch int64
}

func quotaProofOf(a *domain.Account, fp string) quotaAccountProof {
	if fp == "" || a.IdentityRevision <= 0 {
		return quotaAccountProof{}
	}
	p := quotaAccountProof{fingerprint: fp, revision: a.IdentityRevision}
	if a.FailedAt == nil {
		p.recoveredEpoch = a.FailureEpoch
	}
	return p
}

func (v *StaticView) quotaProof(id int64) quotaAccountProof {
	if f, ok := v.facts[id]; ok {
		return quotaProofOf(&f.static.acc, f.fingerprint)
	}
	return v.ungroupedQuota[id]
}

func (p quotaAccountProof) recovered(k HealthKey, epoch int64) bool {
	return p.revision == k.IdentityRevision && p.fingerprint == k.Identity && p.recoveredEpoch > epoch
}

// Called under publishMu only after a static publication. A report can arrive
// after staging and finish before or after publication. Drop only local pending
// evidence; shared and isolated records still require their exact retirement CAS.
func (s *Scheduler) releaseRecoveredPending(next *StaticView) {
	if len(s.quota.scheduled) == 0 {
		return
	}
	v := s.health.view.Load()
	var edit *healthEdit
	for k := range s.quota.scheduled {
		row, _ := v.lookup(k)
		if row.pending == nil || !next.quotaProof(k.AccountID).recovered(k, row.pending.FailureEpoch) {
			continue
		}
		if edit == nil {
			edit = v.edit(healthStamp{healthEpoch: v.epoch})
		}
		row.pending = nil
		edit.put(k, row)
	}
	if edit == nil {
		return
	}
	s.health.view.Store(&edit.healthView)
	s.quota.retry = s.quota.pruneIdle(&edit.healthView, s.quota.retry)
}

// Only release idle FIFO owners. A writer already in flight keeps its slot
// until its callback, even if the next E shares its dispatch origin.
func (w *quotaWork) pruneIdle(v *healthView, keys []HealthKey) []HealthKey {
	return slices.DeleteFunc(keys, func(k HealthKey) bool {
		row, _ := v.lookup(k)
		if _, retiring := w.retire[k]; retiring || row.pending != nil {
			return false
		}
		delete(w.scheduled, k)
		return true
	})
}

// stageQuotaRetirement uses a complete universe, not routing membership. A
// damaged account can be absent from both the groups and the universe. Compare
// against the pre-scan view twice: here for pending, and in Redis for records.
func (s *Scheduler) stageQuotaRetirement(before *healthView, all []*domain.Account, next *StaticView) {
	if before == nil || all == nil {
		return
	}
	present := make(map[int64]bool)
	for key, row := range before.entries {
		if row.quota != nil || row.pending != nil {
			present[key.AccountID] = false
		}
	}
	if len(present) == 0 && len(all) == len(next.byID) {
		return
	}
	for _, a := range all {
		if a == nil {
			continue
		}
		if _, ok := present[a.ID]; ok {
			present[a.ID] = true
		}
		// Egress config alone cannot prove a valid identity. Keep the missing
		// facts even when the first peer report has not arrived.
		if a.IdentityRevision <= 0 || next.byID[a.ID] != nil {
			continue
		}
		fp, err := candidateFingerprint(a)
		if err != nil {
			continue
		}
		if next.ungroupedQuota == nil {
			next.ungroupedQuota = make(map[int64]quotaAccountProof)
		}
		next.ungroupedQuota[a.ID] = quotaProofOf(a, fp)
	}
	if source, ok := s.loader.(AccountExtMismatchSource); ok {
		for _, bad := range source.LastAccountExtMismatches() {
			delete(present, bad.AccountID)
			delete(next.ungroupedQuota, bad.AccountID)
		}
	}
	for k, old := range before.entries {
		if old.quota == nil && old.pending == nil {
			continue
		}
		found, ok := present[k.AccountID]
		if !ok {
			continue
		}
		if found {
			p := next.quotaProof(k.AccountID)
			if p.revision < k.IdentityRevision || p.revision == k.IdentityRevision && p.fingerprint == k.Identity {
				continue // same-identity recovery requires published facts
			}
		}
		s.retireQuota(k, old)
	}
}

func (s *Scheduler) retireQuota(k HealthKey, old healthRow) {
	h := s.health
	h.publishMu.Lock()
	defer h.publishMu.Unlock()
	v := h.view.Load()
	row, _ := v.lookup(k)
	if old.pending != nil && row.pending == old.pending {
		row.pending = nil
		h.putPending(v, k, row)
	}
	if old.quota != nil && row.quota == old.quota {
		if s.quota.retire == nil {
			s.quota.retire = make(map[HealthKey]quotaChange)
		}
		s.quota.retire[k] = quotaChange{Key: k, FailureEpoch: old.quota.FailureEpoch, Origin: old.origin, Op: quotaRetire}
		if s.quota.schedule(k) {
			s.quota.retry = append(s.quota.retry, k)
		}
	}
}

// RetryPendingQuota drains one bounded FIFO slice after a successful health
// sweep. A failed identity goes to the tail, behind every other pending key.
func (s *Scheduler) RetryPendingQuota(ctx context.Context) {
	h := s.health
	// Group reloads publish recoveries too. Reconcile after each successful
	// sweep: an older replica can report even after our first clean sweep.
	// Missing routing membership never proves deletion.
	if v := s.view.Load(); v != nil && v.static != nil {
		for k, row := range h.view.Load().entries {
			if row.quota == nil && row.pending == nil {
				continue
			}
			if k.IdentityRevision <= 0 {
				continue
			}
			p := v.static.quotaProof(k.AccountID)
			if p.revision > k.IdentityRevision {
				s.retireQuota(k, row)
			} else if row.quota != nil && p.recovered(k, row.quota.FailureEpoch) {
				row.pending = nil // a separate local report can already be on the new E
				s.retireQuota(k, row)
			}
		}
	}
	// Claim the bounded prefix together: static publication may prune the
	// remaining FIFO while we are outside the lock doing I/O.
	h.publishMu.Lock()
	n := min(len(s.quota.retry), healthCleanupBound)
	batch := s.quota.retry[:n:n]
	s.quota.retry = s.quota.retry[n:]
	h.publishMu.Unlock()
	if n == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	for i, key := range batch {
		if ctx.Err() != nil {
			h.publishMu.Lock()
			unvisited := s.quota.pruneIdle(h.view.Load(), batch[i:])
			s.quota.retry = append(unvisited, s.quota.retry...)
			h.publishMu.Unlock()
			return
		}
		s.writePendingQuota(ctx, key)
	}
}
