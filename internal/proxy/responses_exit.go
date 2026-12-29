// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"errors"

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

	through, clientEnded, gatewayExpired  bool
	recognized, hasOwner, capacity, quota bool
	wsRefusal, ingressDeadline            bool
}

func routeResponsesExit(f responseExitFacts) responseRoute {
	switch {
	case f.state.WriteFailed || f.clientEnded || f.through || f.state.Delivery == sserelay.DeliveryBusiness:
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
	case f.status != 0 || f.quota || f.gatewayExpired && (f.wsRefusal || !f.recognized):
		return routeLocal
	default:
		return routeHeartbeat
	}
}

// The relay has already joined heartbeat writes. Only context cancellation
// can change before the final attribution point, after upstream teardown.
func (f *responseExitFacts) sampleEnd(ctx, ingress context.Context) {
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
	f.clientEnded = !f.gatewayExpired && (ingress.Err() != nil || ended && !f.state.SelfCanceled)
}

func (f responseExitFacts) localExit() streamExitKind {
	switch {
	case f.ingressDeadline:
		return streamExitWriteFailed
	case f.clientEnded:
		return streamExitClientCancel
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
func (d responseDelivery) externalReadCause(f responseExitFacts) error {
	err := f.err
	_, payload := errors.AsType[*sserelay.PayloadError](err)
	_, quota := errors.AsType[*quotaRefusal](err)
	_, retry := errors.AsType[*attemptRetryFailure](err)
	_, rejection := errors.AsType[*codexInputRejection](err)
	_, event := errors.AsType[*responsesEventFailure](err)
	_, forbidden := errors.AsType[*codex403Failure](err)
	var raw interface{ RawJSON() string }
	committed := d.isCommitted() || f.state.Delivery != sserelay.DeliveryNone
	if committed && errors.As(err, &raw) || payload || quota || retry || rejection || event || forbidden || errors.Is(err, errGatewayUpstreamTimeout) ||
		sdkbridge.IsFatal(err) || sdkbridge.IsBPSAccountFatal(err) || (sdkbridge.QuotaRejection{}).RedactBody(err) {
		return sdkbridge.NewEnvelopeError(statusOf(err), "", errUnsafeResponsesFailure)
	}
	return err
}
