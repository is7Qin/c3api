// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// Only this dispatch can attest delivery. A previous HTTP commitment affects
// rendering and correction, never the current writer's route.
type responseRoute uint8

const (
	routeLocal responseRoute = iota
	routeUncommitted
	routeHeartbeat
	routeBound
)

type responseExitFacts struct {
	state  sserelay.OutputState
	status int
	err    error
	public *clientStreamError // borrowed only until the local write or return by value

	through, clientEnded, gatewayExpired       bool
	recognized, hasOwner, capacity, quota      bool
	wsRefusal, ingressDeadline, verifiedReject bool
	stopped                                    deliveryStop // observed before Close; never inferred from a later cancellation
	denied, generated, stream                  bool         // admission facts, independent of source diagnostics
	otherSource                                bool         // non-Responses conversions also settle trailing read errors
}

type deliveryStop uint8

const (
	deliveryLive deliveryStop = iota
	deliveryTimeout
	deliveryCanceled
)

// Once the write cap has elapsed, only an earlier or equal ingress deadline
// owns that cap. Timer notification order cannot distinguish the two.
func expiredDelivery(ingress context.Context, deadline time.Time) deliveryStop {
	if d, ok := ingress.Deadline(); ok && !deadline.Before(d) {
		return deliveryCanceled
	}
	return deliveryTimeout
}

// Without a physical receipt, read the cause only for the stop we observed.
func deliveryStopped(ctx, ingress context.Context, deadline time.Time) deliveryStop {
	ingressErr := ingress.Err()
	budgetErr := ctx.Err()
	if budgetErr != nil {
		if errors.Is(context.Cause(ctx), errGatewayUpstreamTimeout) {
			return deliveryTimeout
		}
		if budgetErr == context.Canceled {
			// Ingress may have canceled between the two samples.
			ingressErr = ingress.Err()
		}
	}
	if ingressErr == context.Canceled {
		return deliveryCanceled
	}
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return expiredDelivery(ingress, deadline)
	}
	if budgetErr != nil || ingressErr != nil {
		return deliveryCanceled
	}
	return deliveryLive
}

// Sample admission while the original writer and read are still available.
// Neither billing usage nor a source observation proves a generated answer.
func (f *responseExitFacts) stopBeforeClose(ctx, ingress context.Context, deadline time.Time, generated bool) bool {
	if f.through || f.capacity || f.state.WriteFailed && !f.state.WriteDeadlineWon {
		return false
	}
	if !f.state.FrameRefused && !f.state.GuardUnreturned && !f.state.WriteDeadlineWon && !generated && !f.verifiedReject {
		return false
	}
	f.stream, f.generated = true, generated
	if f.state.WriteDeadlineWon {
		// Output saw the cap expire with its child live and canceled it.
		// A later disconnect cannot turn that write into a client abort.
		f.stopped = expiredDelivery(ingress, deadline)
	} else {
		f.stopped = deliveryStopped(ctx, ingress, deadline)
	}
	f.denied = f.stopped != deliveryLive && !f.recognized && f.state.Delivery < sserelay.DeliveryBusiness && (generated || f.state.GuardExpiredBeforeWrite)
	return f.denied
}

// A failed first admission is a real dispatch, but not an upstream failure.
// A previous independent heartbeat may take an SSE error. Never write through
// a retained guard, a published prefix or this revoked Output.
func (p *Proxy) finishDeliveryStop(ctx context.Context, w http.ResponseWriter, ingress context.Context, groupID int64, start time.Time, sel *api.Selection, format domain.RequestFormat, base AttemptOutcome, usage usageTuple, f responseExitFacts, prior bool, observation *domain.StreamObservation) (int, []byte, bool, error) {
	status, et := http.StatusBadGateway, domain.ErrTimeout
	base.Result, base.HTTPStatus, base.Terminal = ResultFailed, 502, true
	base.localDelivery = true
	message := "响应已生成，交付前超时"
	if !f.generated {
		message = msgUpstreamTimeoutNoOutput
	}
	if f.stopped == deliveryCanceled {
		base.Result, base.HTTPStatus = ResultClientCancel, 0
		status, et, message = statusClientClosedRequest, domain.ErrAbort, msgClientAbortedBeforeDone
		if f.stream {
			status = http.StatusOK
		}
	} else if !f.state.GuardUnreturned && f.state.Delivery == sserelay.DeliveryNone && ingress.Err() == nil {
		// Close can outlast ingress. This independent sink retains no review cap.
		st := attemptState{format: format}
		w = st.finalWriter(ingress, w, time.Time{}, false)
		if prior {
			st.writeResponseError(w, clientStreamError{message: msgUpstreamRequestFailed})
		} else {
			writeUpstreamTypeError(w, format, status, msgUpstreamRequestFailed)
		}
	}
	base.Commit = commitStateFor(false, false, f.stopped == deliveryCanceled)
	p.observeDispatchOutcome(ctx, mergeDispatchBase(ctx, base), nil)
	l := logWithCtx(ctx, p.buildLog(string(base.ID), groupID, sel.AccountID, base.RequestedModel, sel.LogMappedModel(base.RequestedModel), format, status, et, usage, start))
	l.TTFTMS, l.Stream, l.ErrorMessage = base.Timing.TTFTMS, observation, optionalMessage(message)
	p.finish(ctx, start, sel, withCommit(l, base.Commit))
	return status, nil, true, nil
}

func routeResponsesExit(f responseExitFacts) responseRoute {
	switch {
	case f.denied || f.state.WriteFailed || f.clientEnded || f.through || f.state.Delivery == sserelay.DeliveryBusiness:
		return routeLocal
	case f.state.GuardExpiredBeforeWrite && f.state.Delivery < sserelay.DeliveryPrelude:
		return routeLocal
	case f.err == nil && !f.capacity:
		return routeLocal
	case f.state.Delivery == sserelay.DeliveryNone:
		return routeUncommitted
	case !f.hasOwner:
		return routeLocal
	case f.state.Delivery == sserelay.DeliveryPrelude:
		return routeBound
	case f.capacity:
		return routeHeartbeat
	case f.status != 0 || f.quota || f.gatewayExpired && (f.wsRefusal || !f.recognized && !f.state.FrameRefused):
		return routeLocal
	default:
		return routeHeartbeat
	}
}

// The relay has already joined heartbeat writes. Only context cancellation
// can change before the final attribution point, after upstream teardown.
func (f *responseExitFacts) sampleEnd(ctx, ingress context.Context) {
	if f.stopped != deliveryLive {
		f.clientEnded, f.gatewayExpired = f.stopped == deliveryCanceled, f.stopped == deliveryTimeout
		return
	}
	if f.wsRefusal {
		// The budget at the read decided heartbeat eligibility. A later
		// timeout can revoke a write, but must not mask the original ingress.
		if !f.state.WriteFailed {
			err := ingress.Err()
			f.clientEnded = err != nil
			f.ingressDeadline = err == context.DeadlineExceeded
		}
		return
	}
	ended := ctx.Err() != nil
	f.gatewayExpired = ended && errors.Is(context.Cause(ctx), errGatewayUpstreamTimeout)
	if f.gatewayExpired {
		// Neither a late budget nor a rejection discarded after a flushed
		// Responses terminal can hide ingress loss during Close.
		f.clientEnded = f.through && !f.otherSource && !f.state.WriteFailed && ingress.Err() != nil
		return
	}
	f.clientEnded = ingress.Err() != nil || ended && !f.state.SelfCanceled
}

func (f responseExitFacts) localExit() streamExitKind {
	switch {
	case f.ingressDeadline:
		return streamExitWriteFailed
	case f.clientEnded:
		return streamExitClientCancel
	case f.verifiedReject && f.gatewayExpired && f.state.WriteDeadlineWon:
		// The rejection's own drain lost D at completion, not a writer error.
		return streamExitCommitted
	case f.state.WriteFailed || f.gatewayExpired && !f.recognized && !f.capacity:
		return streamExitWriteFailed
	default:
		return streamExitCommitted
	}
}

// Cold, one-way receipt. No session, input or provider response is retained.
type streamReturn struct {
	route        responseRoute
	evidence     recoveryEvidence
	correction   sdkbridge.InputCorrection
	public       clientStreamError
	capacity     bool
	selected     bool
	writeBlocked bool // retain the exclusive target, not a revoked writer
}

func (f *responseExitFacts) receipt(route responseRoute) streamReturn {
	s := streamReturn{route: route, capacity: f.capacity}
	// Physical admission vetoes replay before any provider-specific advice.
	s.evidence.veto = f.state.FrameRefused
	if f.public != nil {
		s.public, s.selected = *f.public, true
	}
	return s
}

// The final write requires this dispatch's writer even if writeBlocked
// has already revoked it. A missing target never permits a bare sink write.
func (s streamReturn) activeWrite() bool {
	return s.route == routeBound || s.route == routeHeartbeat && s.capacity
}

func (d responseDelivery) handoff(s streamReturn, recognized bool, pressure wsPressure, usage AttemptUsage, ttft *int64) {
	if d.scope == nil || s.route == routeLocal {
		return
	}
	d.scope.usage, d.scope.ttft = usage, ttft
	h := d.scope.ensureHandoff()
	h.stream = s
	h.recognized = h.recognized || recognized
	if pressure.reason != "" {
		h.pressure = pressure
	}
}

// Keep the public copy on the cold callback result, not in a captured
// per-stream slot. This pair is consumed here, never put on an error chain.
type responseFrameFailure struct {
	payload *sserelay.PayloadError
	public  clientStreamError
}

func (e *responseFrameFailure) Error() string { return e.payload.Error() }

// Only a direct callback result can supply a PE; never a reader or writer.
func directResponseExit(out *sserelay.Output, result sserelay.RelayResult, owner *dispatchScope) responseExitFacts {
	f := responseExitFacts{state: out.State(), err: result.Err, through: result.Through, hasOwner: owner != nil}
	f.capacity = result.PreludeLimit && !f.state.WriteFailed
	if f.through && !f.state.WriteFailed && result.ReadErr != nil && !result.ReadMasked && errors.Is(result.ReadErr, context.Canceled) {
		f.stopped = deliveryCanceled
	}
	if result.ReadErr == nil && !f.state.WriteFailed {
		if pe, ok := result.Err.(*responseFrameFailure); ok {
			f.err, f.recognized, f.public = pe.payload, true, &pe.public
		}
	}
	return f
}

// Normalize after capturing the original provider advice, before selecting
// even an early handoff: clean EOF without a terminal is also a failure.
func (f *responseExitFacts) normalizeResponseRead() truncationDiagnostic {
	if !f.through && !f.state.WriteFailed && !f.capacity {
		// With no terminal or write failure, only a complete, forwarded
		// content event can have reached the first-business flush.
		if t, diag := truncationCause(f.err, f.state.Delivery == sserelay.DeliveryBusiness); t != nil {
			f.err = t
			return diag
		}
	}
	return truncationDiagnostic{}
}

// A later budget can prevent writing, but cannot replace a confirmed rejection.
func (f *responseExitFacts) finishRead(ctx, ingress context.Context) responseRoute {
	f.sampleEnd(ctx, ingress)
	if f.ingressDeadline {
		f.err = context.DeadlineExceeded
	} else if f.clientEnded {
		f.err = context.Canceled
	} else if !f.state.WriteFailed {
		if f.through {
			f.err = nil
		} else if !f.capacity && !f.recognized && f.gatewayExpired {
			f.err = gatewayBudgetError{err: context.DeadlineExceeded}
			f.status = 0
		}
	}
	return routeResponsesExit(*f)
}

// External readers can return errors from older attempts, even verbatim.
// The chain can disqualify a borrowed handoff, never authorize one. Preserve
// plain transport failures (including egress) and the original uncommitted
// HTTP contract, but do not use an external RawJSON to synthesize SSE.
func (d responseDelivery) externalReadCause(f responseExitFacts) (safe error, borrowedFatal bool) {
	err := f.err
	if sdkbridge.IsAttemptAccountFatal(err) {
		return sdkbridge.NewEnvelopeError(statusOf(err), "", errUnsafeResponsesFailure), true
	}
	_, payload := errors.AsType[*sserelay.PayloadError](err)
	_, quota := errors.AsType[*quotaRefusal](err)
	_, retry := errors.AsType[*attemptRetryFailure](err)
	_, rejection := errors.AsType[*codexInputRejection](err)
	_, event := errors.AsType[*responsesEventFailure](err)
	_, forbidden := errors.AsType[*codex403Failure](err)
	var raw interface{ RawJSON() string }
	committed := d.isCommitted() || f.state.Delivery != sserelay.DeliveryNone
	if committed && errors.As(err, &raw) || payload || quota || retry || rejection || event || forbidden || errors.Is(err, errGatewayUpstreamTimeout) ||
		(sdkbridge.QuotaRejection{}).RedactBody(err) {
		return sdkbridge.NewEnvelopeError(statusOf(err), "", errUnsafeResponsesFailure), false
	}
	return err, false
}
