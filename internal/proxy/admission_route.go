// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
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
	ctx              context.Context // ingress metadata and client cancellation, never an attempt deadline
	entered          time.Time       // ingress before any permit wait, body read or WS upgrade
	r                *http.Request
	rm               *reqMeta
	ref              api.RouteRef
	identity         api.AttemptPlanIdentity
	execution        scheduler.Execution
	direct           scheduler.Eligibility
	nonInference     bool // countTokens and Files have no conversion/tier decision to recheck
	prevAmbiguous    bool // no unambiguous ID to resolve; only an SDK may handle it
	size             int
	media            mediaInput
	files            []continuation.FileRecord // exact owner snapshot; revalidated after waiting
	fallback         domain.ProtocolConvert
	skipDirect       bool
	prevID, protocol string
	client           *websocket.Conn // upgraded WS only; no callback allocation on an immediate win
	pin              *scheduler.AdmissionPin

	prefixMessages []byte // borrowed until the first fallback scan or the end of admitFirst
	prefixHash     uint64
	prefixOK       bool
}

func (in *firstRoute) applyChatPrefix(plan *scheduler.AttemptPlan) {
	if in.rm.format != domain.FormatOpenAIChat || in.pin != nil || in.prevID != "" || in.rm.HasAffinity || in.rm.hasConv {
		return
	}
	if in.prefixMessages != nil {
		in.prefixHash, in.prefixOK = chatPrefixHash(in.prefixMessages, in.rm.meta.KeyID, in.ref.GroupID, in.ref.Model)
		in.prefixMessages = nil // Remember misses too. Each wake builds a fresh plan.
	}
	if in.prefixOK {
		scheduler.PreferPrefix(plan, in.prefixHash)
	}
}

func (p *Proxy) firstRoute(ctx context.Context, r *http.Request, rm *reqMeta, reqID, model string, size int) firstRoute {
	return firstRoute{ctx: ctx, r: r, rm: rm, size: size,
		ref:      scheduler.RouteRefFor(rm.meta.GroupID, string(rm.format), model),
		identity: api.AttemptPlanIdentity{RequestID: reqID, UserID: rm.meta.UserID},
		execution: scheduler.Execution{ApplyModelMapping: rm.format != domain.FormatOpenAISearch,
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
	wait       *admissionWait        // remains live through conversion, binding and final handoff
	check      *scheduler.QuotaCheck // only the winning review; guard handoff failures and panic
	rejected   scheduler.RejectionSet
	promoted   bool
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
	d.releaseReservation()
	d.finishWait()
	if d.check != nil {
		d.check.Finish(context.Background(), false)
	}
}

func (d *firstDispatch) releaseReservation() {
	if d.sel != nil && !d.promoted {
		d.plan.AbandonLastAttempt()
		d.attempt = api.Attempt{}
	}
	d.dropLease()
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
		e = a.p.admissionInterrupted(in.ctx, a.peer)
	} else {
		_, e = a.check(in.ctx, a.peer, time.Time{}, errTooMany)
	}
	if e == nil {
		return true
	}
	d.err, d.local = nil, e
	d.release()
	return false
}

func (in *firstRoute) nativeResponses() bool {
	return (in.rm.format == domain.FormatOpenAIResponses || in.rm.format == domain.FormatOpenAIResponsesWS) && in.ref.Format == string(in.rm.format)
}

// A configured but lossy target can prove model presence, never win a lease.
func (in *firstRoute) canConvert() bool {
	return in.fallback != "" && in.media.needs == 0 && len(in.media.files) == 0
}

func (p *Proxy) admitFirst(in *firstRoute) (d firstDispatch) {
	defer func() { in.prefixMessages = nil }()
	native := in.nativeResponses()
	if native {
		in.direct.Required = domain.MediaTransport(in.media.needs)
	}
	if p.filesEnabled() {
		in.direct.Scope = domain.TemplateScope{ID: p.cfg.FilesTemplateID, Mode: domain.TemplateExclude}
		if native && !fileHeaderOverride(in.r.Header) {
			in.direct.Scope.Mode = domain.TemplateNative
		}
		if len(in.media.files) > 0 || native && in.nonInference { // managed reference or Files operation
			if d.local = p.admissionInterrupted(in.ctx, nil); d.local != nil {
				return
			}
			if in.direct.Scope.Mode != domain.TemplateNative {
				d.local = errFileHeaders
				return
			}
			in.direct.Scope.Mode = domain.TemplateOnly
			if d.local = p.prepareFiles(in, &d); d.local != nil {
				return
			}
		}
	}
	p.acquireFirst(in, &d)
	if in.direct.Scope.Mode == domain.TemplateOnly && d.local == errContStale {
		d.local = errFileStale
	}
	return
}

// A repin retains its conversion; a wake starts over on the direct lane. Derive
// the converted demand by value so neither can change the other's plan.
func (in *firstRoute) eligibility(ref api.RouteRef, conversion domain.ProtocolConvert) scheduler.Eligibility {
	if conversion == "" {
		return in.direct
	}
	var e scheduler.Eligibility
	if ref.Format == string(domain.FormatOpenAIResponses) {
		e.Required = domain.TransportConvertedResponses
	}
	if in.direct.Scope.Mode != domain.TemplateOff {
		e.Scope = domain.TemplateScope{ID: in.direct.Scope.ID, Mode: domain.TemplateExclude}
	}
	return e
}

func (p *Proxy) acquireFirst(in *firstRoute, d *firstDispatch) {
	prefer := p.waiting != nil && p.cfg.AffinityWaitTimeout > 0 && in.execution.HasAffinity && in.pin == nil
	first := p.scanFirst(in, d, prefer, nil, nil)
	if first.Busy && p.waiting == nil && in.direct.Scope.Mode == domain.TemplateOnly {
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
	d.rejected = 0 // combine direct and fallback, never earlier passes or a discarded lease
	ref := in.ref
	var directErr error
	var directBusy bool
	if in.pin == nil {
		d.conversion = ""
	}
	for {
		d.err = api.ErrFormatUnavailable
		if !in.skipDirect || d.conversion != "" {
			d.plan, d.err = p.newPlan(in.identity, ref, in.execution, in.eligibility(ref, d.conversion))
			if d.err == nil {
				if in.prevAmbiguous && d.plan.BindingOnly() {
					d.local = errContAmbiguous // no SDK lane can win, even after waiting
					return first
				}
				if in.pin != nil && d.plan.CanonicalClass() != ref.RouteClassID {
					d.local = errContStale
					return first
				}
				if d.conversion == domain.ProtocolConvertChatToResp {
					in.applyChatPrefix(&d.plan)
				}
				first.Entered = time.Time{}
				if (ref.Format == string(domain.FormatOpenAIResponses) || ref.Format == string(domain.FormatOpenAIResponsesWS)) &&
					!in.nonInference && in.prevID == "" && !in.prevAmbiguous && in.pin == nil && len(in.media.files) == 0 {
					first.Entered = in.entered
				}
				if p.waiting == nil && first.Entered.IsZero() && in.pin == nil && in.direct.Scope.Mode != domain.TemplateOnly {
					d.sel, d.attempt, d.err = p.selectNextWithPlan(&d.plan)
				} else {
					first.Prefer = prefer && !mayRequireBinding(in.prevID, &d.plan)
					sel, attempt, err := p.sched.ReserveFirst(&d.plan, &first)
					d.sel, d.attempt, d.err = validatedReservation(&d.plan, sel, attempt, err)
				}
			}
		}
		if d.err == nil {
			d.rejected = 0 // A later handoff timeout is not a failure of the losing lane.
			return first
		}
		rejected, _ := errors.AsType[scheduler.RejectionSet](d.err)
		d.rejected |= rejected
		staticMiss := errors.Is(d.err, api.ErrFormatUnavailable) || errors.Is(d.err, api.ErrNoAvailable)
		if in.pin == nil && !staticMiss && !errors.Is(d.err, api.ErrAttemptsExhausted) {
			first.Busy = false
			return first
		}
		if d.conversion == "" {
			directErr, directBusy = d.err, first.Busy
			if in.pin == nil && !first.PreferredBusy && in.canConvert() {
				d.conversion = in.fallback
				ref = scheduler.RouteRefFor(ref.GroupID, string(in.fallback.Target()), ref.Model)
				continue
			}
		}
		// Only a real fallback can supersede capacity or a proven direct
		// refusal. An exact pin can prove exclusion too, before stale handling.
		first.Busy = first.Busy || directBusy
		switch {
		case staticMiss && ref.Model != "" && errors.Is(directErr, api.ErrAttemptsExhausted):
			d.err = directErr
		case staticMiss && ref.Model != "" && errors.Is(directErr, api.ErrTemplateExcluded) && in.direct.Scope.Mode == domain.TemplateExclude && in.nativeResponses():
			d.err, d.local = nil, errFileHeaders
		case ref.Model != "" && in.media.needs != 0 && errors.Is(directErr, api.ErrTransportUnsupported):
			d.err, d.local = nil, errMediaUnsupported
		case rejected == scheduler.RejectEgress && (in.pin != nil || in.prevID != "" && d.plan.BindingOnly()):
			d.err, d.local = nil, errContUnavailable
			if in.direct.Scope.Mode == domain.TemplateOnly {
				d.local = errFileUnavailable
			}
		case in.pin != nil:
			d.err = nil
			if first.Contended || (first.Busy && p.waiting == nil) {
				d.local = errTooMany
			} else if !first.Busy {
				d.local = errContStale
			}
		case in.media.needs != 0 && in.fallback != "":
			// Never reserve or watch a lossy target. Only an absent or empty
			// direct route needs this lookup; an empty model cannot validate.
			if ref.Model == "" {
				d.err = api.ErrFormatUnavailable
			} else if staticMiss {
				ref = scheduler.RouteRefFor(ref.GroupID, string(in.fallback.Target()), ref.Model)
				_, d.err = p.newPlan(in.identity, ref, in.execution, in.eligibility(ref, in.fallback))
				if d.err == nil {
					d.local = errMediaUnsupported
				}
			}
		}
		return first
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
	ctx := in.ctx
	var grace time.Time
	var immediate bool
	for first.Busy {
		if first.PreferredBusy && grace.IsZero() {
			grace = time.Now().Add(p.cfg.AffinityWaitTimeout)
		}
		// Only this direct, binding-only class is unambiguous without a winner.
		if in.prevID != "" && in.pin == nil && !in.canConvert() && d.plan.BindingOnly() {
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
			if e = p.resumeGate(ctx, in.r, in.rm, in.ref.Model, in.size, a.peer, in.nonInference); e != nil {
				d.local = e
				return
			}
		}
		if spill {
			prefer, grace = false, time.Time{}
			immediate = true // even at total expiry grace permits one ordinary scan
		}
		first = p.scanFirst(in, d, prefer, nil, a.grant)
		a.grant = first.Grant // the scheduler settled any matching retry; pass only what remains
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
	in.pin = &scheduler.AdmissionPin{AccountID: b.AccountID, Fingerprint: hex.EncodeToString(b.Fingerprint[:]), IdentityRevision: b.IdentityRevision, Egress: b.Egress}
	in.ref.RouteClassID = class
}

// Called after the winning route has passed conversion and tier validation.
// Resolve at most once; on mismatch discard the provisional lease and constrain
// a fresh plan BEFORE its first CAS. An early pin is already fully validated.
func (p *Proxy) admitContinuation(in *firstRoute, d *firstDispatch) {
	if in.prevID == "" && !in.prevAmbiguous || d.binding != nil || len(in.files) != 0 {
		return
	}
	if !bpsSkipsContinuation(d.sel) {
		if !d.checkWait(in) {
			return
		}
		d.binding, d.local = p.resolveContinuationBinding(in, d.sel, &d.plan, d.attempt)
		if !d.checkWait(in) || d.local != nil {
			return
		}
	}
	if d.binding == nil {
		scheduler.ExcludeUnboundStatic(&d.plan)
		return
	}
	if d.attempt.AccountID == d.binding.AccountID {
		if d.attempt.CandidateFingerprint != hex.EncodeToString(d.binding.Fingerprint[:]) || d.attempt.IdentityRevision != d.binding.IdentityRevision {
			d.local = errContStale
			return
		}
		if scheduler.PinReservedEgress(&d.plan, d.binding.Egress) {
			return
		}
	}
	in.pinTo(d.attempt.RouteClassID, d)
	d.releaseReservation()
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
	if in.nonInference && in.direct.Scope.Mode == domain.TemplateOnly && scheduler.NeedsEgressChoice(&d.plan) {
		// Only an upload has no file pin. Do not turn owner affinity into an account preference.
		hint := scheduler.EgressHint{Hash: fileOwnerHash(fileOwner(in.rm)), Set: true}
		if scheduler.FinalizeEgress(&d.plan, d.sel, hint) != nil {
			d.local = errFileUnavailable
		}
	} else if d.check == nil { // a winning review already froze its own line before CAS
		d.local = p.finalizeEgress(in.ctx, &d.plan, d.sel)
	}
	if d.local != nil {
		d.release()
		return false
	}
	d.promoted = true
	if a := d.wait; a != nil && a.parked {
		p.admission.admitted.Add(1)
		if a.delayed {
			// A declined quota review can replace the lease on the same plan.
			if d.plan.FirstRouteReason().Preferred() && d.conversion == a.delayedLane {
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
	ctx, rm, reqID, model := in.ctx, in.rm, in.identity.RequestID, in.ref.Model
	e := d.local
	switch e {
	case nil:
		p.handleSelectError(w, d.err, rm.format, d.rejected)
		p.recordRejected(ctx, reqID, rm.meta.GroupID, 0, model, "", rm.format, statusFor(d.err), domain.ErrNoAccount, 0, usageTuple{}, start, selectErrorMessage(d.err))
	case errNoPrice: // failoverPrecheckPrice already recorded the rejection
		if w != nil {
			writePrecheckError(w, rm.format)
		}
	case errFileNotFound, errFileStale, errFileUnavailable:
		if w != nil {
			writeErr(w, e)
		}
	case errContAmbiguous, errMediaUnsupported, errFileHeaders:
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
		p.recordRejected(ctx, reqID, rm.meta.GroupID, id, model, "", rm.format, e.status, domain.Err4xx, 0, usageTuple{}, start, e.msg)
	default:
		p.admission.busyRejection(e, d.rejected)
		p.rejectAdmission(ctx, w, rm, reqID, model, start, e)
	}
}
