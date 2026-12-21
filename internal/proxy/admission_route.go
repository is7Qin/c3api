// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

// firstRoute is request-local. Only REST format handlers enable a fallback;
// search, countTokens and WS have exactly one route. No ticket retains this input.
type firstRoute struct {
	r                *http.Request
	rm               *reqMeta
	ref              api.RouteRef
	identity         api.AttemptPlanIdentity
	size             int
	media            mediaInput
	files            []continuation.FileRecord // exact owner snapshot; revalidated after waiting
	fileResource     bool                      // no inference tier or conversion policy on Files operations
	fallback         domain.ProtocolConvert
	skipDirect       bool
	prevID, protocol string
	client           *websocket.Conn // upgraded WS only; no callback allocation on an immediate win
	pin              *scheduler.AdmissionPin
}

func (p *Proxy) firstRoute(r *http.Request, rm *reqMeta, reqID, model string, size int) firstRoute {
	return firstRoute{r: r, rm: rm, size: size,
		ref: scheduler.RouteRefFor(rm.meta.GroupID, string(rm.format), model),
		identity: api.AttemptPlanIdentity{RequestID: reqID, UserID: rm.meta.UserID, ApplyModelMapping: rm.format != domain.FormatOpenAISearch,
			AffinityHash: rm.AffinityHash, HasAffinity: rm.HasAffinity, Conversation: rm.hasConv && p.conversations != nil},
	}
}

type firstDispatch struct {
	sel        *api.Selection
	plan       scheduler.AttemptPlan
	attempt    api.Attempt
	conversion domain.ProtocolConvert
	binding    *continuation.Binding
	err        error // selection errors retain the original protocol/capability handling
	local      *formatError
	wait       *admissionWait // remains live through conversion, binding and final handoff
}

func (d *firstDispatch) dropLease() {
	d.sel.HandleOrDetached().Release()
	d.sel = nil
}

func (d *firstDispatch) finishWait() {
	if d.wait != nil {
		d.wait.finish()
		d.wait = nil
	}
}

// The provisional lease may change after conversion. Always release the current
// owner, including on a conversion panic or a failed binding lookup.
func (d *firstDispatch) release() {
	d.dropLease()
	d.finishWait()
}

// A wake is never permission to deliver a response to a disconnected client.
// Recheck before processing the winner and again before any dispatch or error.
func (d *firstDispatch) checkWait(in *firstRoute) bool {
	a := d.wait
	if a == nil {
		return true
	}
	var e *formatError
	if !a.enforceDeadline() {
		e = a.p.admissionInterrupted(in.r.Context(), a.peer)
	} else {
		_, e = a.check(in.r.Context(), a.peer, time.Time{}, errTooMany)
	}
	if e == nil {
		return true
	}
	d.err, d.local = nil, e
	d.release()
	return false
}

func (p *Proxy) admitFirst(in *firstRoute) (d firstDispatch) {
	native := in.rm.format == domain.FormatOpenAIResponses || in.rm.format == domain.FormatOpenAIResponsesWS
	if native {
		in.identity.Media = in.media.needs // shared by every rescan, repin and real retry
	}
	if p.filesEnabled() {
		in.identity.FilesTemplateID = p.cfg.FilesTemplateID
		in.identity.AllowFilesTemplate = native && !fileHeaderOverride(in.r.Header)
		if len(in.media.files) > 0 || in.fileResource {
			in.identity.RequireFilesTemplate = true
			if d.local = p.admissionInterrupted(in.r.Context(), nil); d.local != nil {
				return
			}
			if d.local = p.prepareFiles(in, &d); d.local != nil {
				return
			}
		}
	}
	p.acquireFirst(in, &d)
	if in.identity.RequireFilesTemplate && d.local == errContStale {
		d.local = errFileStale
	}
	return
}

func (p *Proxy) acquireFirst(in *firstRoute, d *firstDispatch) {
	prefer := p.waiting != nil && p.cfg.AffinityWaitTimeout > 0 && in.identity.HasAffinity && in.pin == nil
	first := p.scanFirst(in, d, prefer, nil, nil)
	if first.Busy && p.waiting == nil && in.identity.RequireFilesTemplate {
		d.err, d.local = nil, errTooMany
	}
	if first.Busy && p.waiting != nil {
		// Even a matched default bucket cannot pass Attempt.Validate without
		// a requested model. Return its normal 404 before charging any wait.
		if in.ref.Model == "" {
			d.err = api.ErrFormatUnavailable
			return
		}
		p.waitFirst(in, d, prefer, first)
		if d.local != nil {
			d.err = nil // A local rejection supersedes the earlier capacity hint.
		}
	}
}

// Each pass starts from a new plan on the current root. A usable fallback
// beats a general wait; a preferred-only miss deliberately stops before spill.
func (p *Proxy) scanFirst(in *firstRoute, d *firstDispatch, prefer bool, watch *admission.Ticket, grant *admission.Signal) scheduler.FirstReservation {
	first := scheduler.FirstReservation{Watch: watch, Grant: grant, Pin: in.pin}
	ref := in.ref
	var busy, headerBlocked bool
	var directErr error
	if in.pin == nil {
		d.conversion = ""
	}
	for {
		d.err = api.ErrFormatUnavailable
		if !in.skipDirect || d.conversion != "" {
			d.plan, d.err = p.newPlan(in.identity, ref)
			if d.err == nil {
				if in.pin != nil && d.plan.CanonicalClass() != ref.RouteClassID {
					d.local = errContStale
					return first
				}
				if p.waiting == nil && in.pin == nil && !in.identity.RequireFilesTemplate {
					d.sel, d.attempt, d.err = p.selectNextWithPlan(&d.plan)
				} else {
					first.Prefer = prefer && !mayRequireBinding(in.prevID, &d.plan)
					d.sel, d.attempt, d.err = validatedReservation(p.sched.ReserveFirst(&d.plan, &first))
				}
			}
		}
		if d.err == nil {
			if d.wait != nil {
				d.wait.preferred = first.Preferred
			}
			return first
		}
		if d.plan.MediaUnsupported() && ref.Model != "" {
			d.err, d.local = nil, errMediaUnsupported
			return first
		}
		if in.pin != nil {
			d.err = nil
			if first.Contended || (first.Busy && p.waiting == nil) {
				d.local = errTooMany
			} else if !first.Busy {
				d.local = errContStale
			}
			return first
		}
		if !errors.Is(d.err, api.ErrFormatUnavailable) && !errors.Is(d.err, api.ErrNoAvailable) && !errors.Is(d.err, api.ErrAttemptsExhausted) {
			first.Busy = false
			return first
		}
		// A Files-excluded fallback is not an alternative. Keep the direct
		// outcome even when the no-wait fast path had no Busy hint. A real
		// fallback (including a busy one) still outranks a header refusal.
		if d.conversion == "" {
			directErr = d.err
			headerBlocked = d.plan.FilesExcluded() && !in.identity.AllowFilesTemplate && ref.Model != "" &&
				(in.rm.format == domain.FormatOpenAIResponses || in.rm.format == domain.FormatOpenAIResponsesWS)
		} else if d.plan.FilesExcluded() {
			d.err = directErr
		}
		if first.PreferredBusy || in.fallback == "" || d.conversion != "" {
			if headerBlocked && d.err == api.ErrFormatUnavailable {
				d.err, d.local = nil, errFileHeaders
			}
			first.Busy = first.Busy || busy
			return first
		}
		busy = first.Busy
		d.conversion = in.fallback
		ref = scheduler.RouteRefFor(ref.GroupID, string(in.fallback.Target()), ref.Model)
	}
}

func (p *Proxy) waitFirst(in *firstRoute, d *firstDispatch, prefer bool, first scheduler.FirstReservation) {
	if d.wait == nil {
		d.wait = p.startWait(in.rm)
		d.wait.ws.client = in.client
	}
	a := d.wait
	// Close subscriptions and forward unused grants before any conversion or
	// lookup. A provisional winner keeps only the clock, not a queue position.
	defer func() {
		a.closeTicket()
		a.pass()
		if d.sel == nil {
			d.finishWait()
		}
	}()
	ctx := in.r.Context()
	var grace time.Time
	var immediate bool
	for first.Busy {
		if first.PreferredBusy && grace.IsZero() {
			grace = time.Now().Add(p.cfg.AffinityWaitTimeout)
		}
		// Only this direct, binding-only class is unambiguous without a winner.
		if in.prevID != "" && in.pin == nil && in.fallback == "" && d.plan.BindingOnly() {
			class := d.plan.CanonicalClass()
			d.binding, d.local = p.contResolveClass(ctx, in.identity.UserID, in.ref.GroupID, in.protocol, in.prevID, class)
			if !d.checkWait(in) || d.local != nil {
				return
			}
			in.pinTo(class, d)
			prefer = false
		}
		// Rebuild once if the fresh view changed the busy set. A second
		// unstable ticket cannot arm; park handles it like a full queue.
		for pass := range 2 {
			ticket := a.begin(in.rm, in.size)
			first = p.scanFirst(in, d, prefer, ticket, nil)
			if !first.Busy || ticket == nil {
				break
			}
			ticket.Recheck()
			first = p.scanFirst(in, d, prefer, ticket, nil)
			if !first.Busy || !ticket.Changed() || pass == 1 {
				break
			}
			a.closeTicket()
		}
		if !first.Busy {
			a.closeTicket()
			if first.Reserved == a.grant {
				a.settle()
			}
			break
		}
		if first.PreferredBusy && grace.IsZero() {
			grace = time.Now().Add(p.cfg.AffinityWaitTimeout)
		}
		if !first.PreferredBusy && !grace.IsZero() {
			grace = time.Time{}
			prefer = false
		}
		spill, e := a.park(ctx, in.rm, a.peer, grace, errTooMany, &p.admission.account)
		if e != nil {
			d.local = e
			return
		}
		if in.rm.held.user == nil {
			// Only an actual park drops the gate. Remember the first delayed
			// lane: its preference can still win after grace in a general wait.
			if !a.delayed && !grace.IsZero() {
				a.delayed, a.delayedLane = true, d.conversion
			}
			if e = p.resumeGate(in.r, in.rm, in.ref.Model, in.size, a.peer, in.identity.RequireGeminiAction || in.fileResource); e != nil {
				d.local = e
				return
			}
		}
		if spill {
			prefer, grace = false, time.Time{}
			immediate = true // even at total expiry grace permits one ordinary scan
		}
		first = p.scanFirst(in, d, prefer, nil, a.grant)
		if first.Grant == nil { // matched lease or confirmed full retry
			a.settle()
		}
		if immediate && first.Busy {
			// No further registration if grace used the entire budget.
			if _, d.local = a.check(ctx, a.peer, time.Time{}, errTooMany); d.local != nil {
				return
			}
			immediate = false
		}
	}
	a.finalSpill = immediate && !time.Now().Before(a.deadline)
	d.checkWait(in)
}

func (in *firstRoute) pinTo(class string, d *firstDispatch) {
	if d.conversion != "" {
		in.ref = scheduler.RouteRefFor(in.ref.GroupID, string(d.conversion.Target()), in.ref.Model)
	}
	in.pinBinding(class, d.binding)
}

func (in *firstRoute) pinBinding(class string, b *continuation.Binding) {
	in.pin = &scheduler.AdmissionPin{AccountID: b.AccountID, Fingerprint: hex.EncodeToString(b.Fingerprint[:]), IdentityRevision: b.IdentityRevision}
	in.ref.RouteClassID = class
}

// Called after the winning route has passed conversion and tier validation.
// Resolve at most once; on mismatch discard the provisional lease and constrain
// a fresh plan BEFORE its first CAS. An early pin is already fully validated.
func (p *Proxy) admitContinuation(in *firstRoute, d *firstDispatch) {
	if in.prevID == "" || d.binding != nil || len(in.files) != 0 || bpsSkipsContinuation(d.sel) {
		return
	}
	if !d.checkWait(in) {
		return
	}
	d.binding, d.local = p.resolveContinuationBinding(in.r.Context(), in.identity.UserID, in.ref.GroupID, in.protocol, in.prevID, d.sel, &d.plan, d.attempt)
	if !d.checkWait(in) || d.binding == nil {
		return
	}
	if d.attempt.AccountID == d.binding.AccountID {
		if d.attempt.CandidateFingerprint != hex.EncodeToString(d.binding.Fingerprint[:]) || d.attempt.IdentityRevision != d.binding.IdentityRevision {
			d.local = errContStale
		}
		return
	}
	in.pinTo(d.attempt.RouteClassID, d)
	d.dropLease()
	if d.wait != nil {
		d.wait.finalSpill = false // the grace exception never authorizes a second scan
	}
	if d.checkWait(in) {
		p.acquireFirst(in, d)
	}
}

// A converted request or a binding lookup may outlive its peer. Check again
// at the dispatch boundary and count only the final lease, not a provisional one.
func (p *Proxy) promoteFirst(in *firstRoute, d *firstDispatch) bool {
	if !d.checkWait(in) || d.err != nil || d.local != nil {
		d.release()
		return false
	}
	if d.wait != nil && len(in.files) != 0 {
		d.local = p.resolveFiles(in)
		if !d.checkWait(in) || d.local != nil {
			d.release()
			return false
		}
	}
	if a := d.wait; a != nil && a.parked {
		p.admission.admitted.Add(1)
		if a.delayed {
			if a.preferred && d.conversion == a.delayedLane {
				p.admission.affinityHit.Add(1)
			} else {
				p.admission.affinitySpill.Add(1)
			}
		}
	}
	d.finishWait()
	return true
}

// A local conversion/tier error is deliverable only if admission is still live.
func (p *Proxy) releaseForLocalError(w http.ResponseWriter, in *firstRoute, d *firstDispatch, start time.Time) bool {
	if !d.checkWait(in) {
		p.rejectFirst(w, in, d, start)
		return false
	}
	d.release()
	return true
}

// WS uses a nil writer and emits its own event. Keep the existing continuation
// audit attribution separate from capacity, revocation and shutdown rejections.
func (p *Proxy) rejectFirst(w http.ResponseWriter, in *firstRoute, d *firstDispatch, start time.Time) {
	r, rm, reqID, model := in.r, in.rm, in.identity.RequestID, in.ref.Model
	e := d.local
	switch e {
	case nil:
		if w != nil {
			p.handleSelectError(w, d.err, rm.format)
		}
		p.recordRejected(r.Context(), reqID, rm.meta.GroupID, 0, model, "", rm.format, statusFor(d.err), domain.ErrNoAccount, 0, usageTuple{}, start, selectErrorMessage(d.err))
	case errFileNotFound, errFileStale, errFileUnavailable:
		if w != nil {
			writeErr(w, e)
		}
	case errMediaUnsupported, errFileHeaders:
		if w != nil {
			writeInvalidRequestError(w, rm.format, e.status, e.msg)
		}
	case errContNotFound, errContStale, errContUnavailable:
		var id int64
		if d.binding != nil {
			id = d.binding.AccountID
		}
		if w != nil {
			writeErr(w, e)
		}
		p.recordRejected(r.Context(), reqID, rm.meta.GroupID, id, model, "", rm.format, e.status, domain.Err4xx, 0, usageTuple{}, start, e.msg)
	default:
		p.rejectAdmission(w, r, rm, reqID, model, start, e)
	}
}
