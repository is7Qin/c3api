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

// Keep the SDK call boundary explicit. Unrelated providers and failures in
// preparation, after a WS dial, or during relay cannot supply replay advice.
type codexRetryFailure struct {
	error
	advice sdkbridge.RetryAdvice
}

func (e *codexRetryFailure) Unwrap() error { return e.error }

func withCodexAdvice(err error, a sdkbridge.RetryAdvice) error {
	if a == (sdkbridge.RetryAdvice{}) {
		return err
	}
	return &codexRetryFailure{err, a}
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

// Wait exactly once, outside the account lease, with the original user and
// key permits. The queue ticket accounts for capacity only. No slot watches
// or grants are involved and the ordinary admission timeout is independent.
func (p *Proxy) waitRetry(r *http.Request, st *attemptState, model string, target admission.Target, started, earliest time.Time) (bool, *formatError) {
	ctx := r.Context()
	rm, _ := ctx.Value(ctxKeyReqMeta{}).(*reqMeta)
	if rm == nil || p.waiting == nil || st.deliveredCommitted() {
		return false, nil
	}
	budget := p.cfg.UpstreamTimeout
	if st.client != nil {
		budget = wsDialTimeout
	} else if st.stream {
		budget = p.cfg.UpstreamStreamTimeout
	}
	deadline := started.Add(budget)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	now := time.Now()
	if earliest.IsZero() {
		earliest = now.Add(5 * time.Second)
	}
	wake := earliest.Add(rand.N(time.Second))
	if wake.Sub(now) > 10*time.Second || !wake.Before(deadline) {
		return false, nil
	}
	retained := st.retained + cap(st.first)
	// Only a materialized body/frame identity owns another string. Header values
	// are borrowed; check their original source here, not on every admission.
	if rm.convHeader != "" && readConvHeaders(r.Header) == (convHeaders{}) {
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
	if ok, e := p.retryReady(ctx, &deadline); !ok {
		return false, e
	}
	if _, e := p.refreshGate(r, rm, &model); e != nil {
		return false, e
	}
	st.retryDeadline = new(deadline)
	return true, nil
}

func (p *Proxy) rejectRetry(w http.ResponseWriter, r *http.Request, st attemptState, reqID, model string, start time.Time, e *formatError) {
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
	p.rejectAdmission(w, r, r.Context().Value(ctxKeyReqMeta{}).(*reqMeta), reqID, model, start, e)
}
