// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

// Only this attempt's SDK call may grant a delay or prove non-submission.
// The host can veto replay at a known WS write or post-write failure.
type attemptRetryFailure struct {
	error
	advice     sdkbridge.RetryAdvice
	correction sdkbridge.InputCorrection // executor only, never an unsent grant
}

func (e *attemptRetryFailure) Unwrap() error { return e.error }

// Only an uncommitted, direct rejection without conflicting advice can
// carry a correction. The envelope itself stays safe even when vetoed.
func withCodexCorrection(ctx context.Context, delivery responseDelivery, err error, a sdkbridge.RetryAdvice, c sdkbridge.InputCorrection) error {
	if _, direct := err.(*codexInputRejection); direct && c.Available() && a == (sdkbridge.RetryAdvice{}) && ctx.Err() == nil && !delivery.isCommitted() {
		return &attemptRetryFailure{error: err, correction: c}
	}
	return withRetryAdvice(err, a)
}

func withRetryAdvice(err error, a sdkbridge.RetryAdvice) error {
	// A borrowed reader may return a prior handoff verbatim. Strip that
	// request-local wrapper before the current call gets classified.
	for {
		f, ok := err.(*attemptRetryFailure)
		if !ok {
			break
		}
		err = f.error
	}
	if a == (sdkbridge.RetryAdvice{}) {
		return err
	}
	return &attemptRetryFailure{error: err, advice: a}
}

// Call-time failures only. An error-chain match is not a handoff.
func currentCorrection(err error) sdkbridge.InputCorrection {
	if f, ok := err.(*attemptRetryFailure); ok {
		return f.correction
	}
	return sdkbridge.InputCorrection{}
}

func retryEvidence(a sdkbridge.RetryAdvice) recoveryEvidence {
	return recoveryEvidence{unsent: a.Unsent, veto: a.Forbidden, invalidHint: a.InvalidHint, notBefore: a.NotBefore}
}

// Only the current call's outer handoff can prove non-submission or supply a hint.
func unwrapRecoveryEvidence(err error) (error, recoveryEvidence) {
	var evidence recoveryEvidence
	if f, ok := err.(*attemptRetryFailure); ok {
		err = f.error
		evidence = retryEvidence(f.advice)
	}
	evidence.veto = evidence.veto || bpsRetryVeto(err)
	return err, evidence
}

// WS keeps the original request context for the first frame and relay.
func wsDialContext(ctx context.Context, deadline *time.Time) (context.Context, context.CancelFunc) {
	if deadline == nil {
		return context.WithTimeout(ctx, wsDialTimeout)
	}
	return context.WithDeadlineCause(ctx, *deadline, errGatewayUpstreamTimeout)
}

// Check interruptions before reserving and again after the price precheck.
// Admission's peer channel signals read failure only. A queued data header
// belongs to the relay on immediate failover, but ends a delayed retry.
func (p *Proxy) retryReady(ctx context.Context, deadline *time.Time) (bool, *formatError) {
	rm, _ := ctx.Value(ctxKeyReqMeta{}).(*reqMeta)
	var peer <-chan struct{}
	if rm != nil && rm.wait != nil {
		peer = rm.wait.peer
	}
	if e := p.admissionInterrupted(ctx, peer); e != nil {
		return false, e
	}
	if deadline == nil {
		return true, nil
	}
	if pending := rm.pendingWS(); pending != nil {
		select {
		case <-pending.done:
			if pending.err != nil {
				return false, errAdmissionCancelled
			}
			return false, nil
		default:
		}
	}
	return time.Now().Before(*deadline), nil
}

// A delay and an input change share the earliest absolute dispatch budget.
func (p *Proxy) retryLimit(ctx context.Context, st *attemptState, started time.Time) time.Time {
	budget := p.cfg.UpstreamTimeout
	if st.client != nil {
		budget = wsDialTimeout
	} else if st.stream {
		budget = p.cfg.UpstreamStreamTimeout
	}
	deadline := started.Add(budget)
	if d := st.retryDeadline; d != nil && d.Before(deadline) {
		deadline = *d
	}
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	return deadline
}

// Wait exactly once, outside the account lease, with the original user and
// key permits. The queue ticket accounts for capacity only. No slot watches
// or grants are involved and the ordinary admission timeout is independent.
func (p *Proxy) waitRetry(ctx context.Context, r *http.Request, st *attemptState, model string, target admission.Target, started, earliest time.Time) (bool, *formatError) {
	rm, _ := ctx.Value(ctxKeyReqMeta{}).(*reqMeta)
	if rm == nil || p.waiting == nil || st.deliveredCommitted() {
		return false, nil
	}
	deadline := p.retryLimit(ctx, st, started)
	now := time.Now()
	if earliest.IsZero() {
		earliest = now.Add(5 * time.Second)
	}
	wake := earliest.Add(rand.N(time.Second))
	if wake.Sub(now) > 10*time.Second || !wake.Before(deadline) {
		return false, nil
	}
	retained := st.retained + cap(st.first)
	// Materializing a body or first-frame identity adds a string. Headers are borrowed.
	if rm.convBody != nil {
		retained += len(rm.convHeader)
	}
	m := &rm.meta
	ticket := p.waiting.BeginDelay(m.UserID, m.KeyID, m.UserMaxConc, m.KeyMaxConc, retained, target)
	if ticket == nil {
		return false, p.admissionInterrupted(ctx, nil)
	}
	defer ticket.Close()
	var next <-chan struct{}
	if st.client != nil {
		if p.wsConns != nil && !p.wsConns.park(st.client, p.waiting.Done()) {
			return false, errAdmissionStopped
		}
		if rm.wait == nil {
			rm.wait = &admissionWait{p: p}
		}
		if rm.pendingWS() == nil {
			rm.wait.ws.client = st.client
			rm.wait.peer = rm.wait.ws.start(ctx, p)
		}
		st.wsQueued = true
		next = rm.wait.ws.done
	}
	timer := time.NewTimer(time.Until(wake))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-p.waiting.Done():
	case <-next:
	case <-timer.C:
	}
	return p.refreshRetry(ctx, r, st, model, deadline)
}

// Revalidate locally after a wait or changed input. Keep the ingress permits
// and frozen payer; ordinary immediate retries do not pass through here.
func (p *Proxy) refreshRetry(ctx context.Context, r *http.Request, st *attemptState, model string, deadline time.Time) (bool, *formatError) {
	if ok, e := p.retryReady(ctx, &deadline); !ok {
		return false, e
	}
	rm, _ := ctx.Value(ctxKeyReqMeta{}).(*reqMeta)
	if rm == nil {
		return false, nil
	}
	if _, e := p.refreshGate(r, rm, &model); e != nil {
		return false, e
	}
	st.retryDeadline = new(deadline)
	return true, nil
}

func (p *Proxy) rejectRetry(ctx context.Context, w http.ResponseWriter, st attemptState, reqID, model string, start time.Time, e *formatError) {
	if st.client != nil {
		w = nil
		if e != errAdmissionCancelled {
			st.writeWSError(e.msg)
		}
	} else if st.deliveredCommitted() {
		if e != errAdmissionCancelled {
			writeCommittedStreamError(w, st.format, e.msg)
		}
		w = nil
	}
	p.rejectAdmission(ctx, w, ctx.Value(ctxKeyReqMeta{}).(*reqMeta), reqID, model, start, e)
}
