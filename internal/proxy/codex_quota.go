// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"errors"
	"time"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

// Deliberately no Unwrap: after the SDK has frozen replay advice, neither
// diagnostics nor the retry loop should retain a provider body or headers.
type quotaRefusal struct {
	reason    string
	notBefore time.Time
}

func (*quotaRefusal) Error() string { return domain.ResponsesQuotaMessage }

var errUnsafeResponsesFailure = errors.New("upstream rejected request")

// Preserve the original wait-ticket charge for a redacted unsent turn,
// without retaining the body or vetoing an immediate account switch.
type redactedTurnBody int

func (redactedTurnBody) Error() string { return errUnsafeResponsesFailure.Error() }

func responsesRejectionError(r sdkbridge.QuotaRejection) error {
	if r.QuotaReason != "" {
		return &quotaRefusal{reason: r.QuotaReason, notBefore: r.RetryNotBefore}
	}
	if r.Unsafe {
		return errUnsafeResponsesFailure
	}
	return nil
}

// Only the caller knows whether this was an SDK call or a managed body read.
// Preserve the transport status until the pipeline has frozen retry eligibility.
func codexAttemptFailure(err error, advice sdkbridge.RetryAdvice, rejection sdkbridge.QuotaRejection) ([]byte, error) {
	var safe error
	if rejection.QuotaReason != "" {
		safe = responsesRejectionError(rejection)
	} else {
		body := upstreamBody(err)
		// An empty HTTP rejection has no declaration to redact (notably 403).
		if len(body) == 0 || !rejection.RedactBody(err) {
			return body, err
		}
		safe = errUnsafeResponsesFailure
		if advice.Unsent {
			safe = redactedTurnBody(cap(body))
		}
	}
	if evidence, ok := err.(*codex403Failure); ok {
		evidence.original, evidence.err = evidence.err, safe
	} else {
		err = safe
	}
	return nil, err
}

func (p *Proxy) reportQuota(ctx context.Context, sel *api.Selection, origin *scheduler.QuotaOrigin, groupID int64, q *quotaRefusal) {
	p.sched.ReportQuota(ctx, sel, origin, groupID, q.reason, q.notBefore)
}

// Cancellation wins the wire and attempt outcome, not a rejection already
// established by this SDK call. Never inspect an arbitrary stream read here.
func (p *Proxy) canceledCodexCall(ctx context.Context, sel *api.Selection, groupID int64, rejection sdkbridge.QuotaRejection) error {
	if q, ok := responsesRejectionError(rejection).(*quotaRefusal); ok {
		p.reportQuota(ctx, sel, scheduler.QuotaSource(sel), groupID, q)
	}
	return ctx.Err()
}

// Only a provisional due winner reaches this point. A missed handoff is not
// an attempt: continue the existing tail without waiting or trying another CAS.
func (p *Proxy) reviewFirst(in *firstRoute, d *firstDispatch, body []byte, stream bool) {
	if !d.checkWait(in) {
		return
	}
	rm, model := in.rm, in.ref.Model
	// Validate the same mapped model as dispatch. Native WS supplied the
	// prepared first frame; the REST body is still on the request model.
	var err error
	if d.sel.Format != domain.FormatOpenAIResponsesWS {
		body, err = setKnownModel(body, model, d.sel.Model)
	}
	generation := err == nil && sdkbridge.IsNewGeneration(body, d.sel.CredentialType.UpstreamFace(), d.sel.CodexResponsesTransport, d.sel.Format)
	if generation && !p.filesEnabled() {
		// Files-off ingress deliberately skips reference collection. A mixed
		// text/file user turn is still bound, even on an unmanaged gateway.
		media, err := inspectMedia(body, d.sel.Format, true)
		generation = err == nil && len(media.files) == 0
	}
	if generation && p.finalizeEgress(in.ctx, &d.plan, d.sel) == nil {
		if d.local = p.refreshReview(in); d.local != nil {
			return
		}
		if p.failoverPrecheckPrice(in.ctx, rm.format, in.identity.RequestID, in.ref.GroupID, in.entered, model, usageIdentity(rm.format, d.sel, model), d.sel) {
			d.local = errNoPrice
			return
		}
		budget := p.cfg.UpstreamTimeout
		if stream {
			budget = p.cfg.UpstreamStreamTimeout
		}
		var won bool
		d.check, won = p.sched.ClaimQuota(in.ctx, d.sel, d.attempt.QualityClassID, budget)
		if !d.checkWait(in) {
			return
		}
		d.local = p.refreshReview(in)
		if won || d.local != nil {
			return
		}
	}
	d.releaseReservation()
	rm.bookKey = sdkbridge.BookKey{}
	in.entered = time.Time{}
	d.sel, d.attempt, d.err = p.selectNextWithPlan(&d.plan)
	if d.sel != nil {
		return
	}
	if d.conversion == "" && in.canConvert() {
		in.skipDirect = true
		p.scanFirst(in, d, false, nil, nil)
		if d.sel != nil || d.local != nil {
			return
		}
	}
	rejected, _ := errors.AsType[scheduler.RejectionSet](d.err)
	d.rejected |= scheduler.RejectHealth | rejected
	d.err = api.ErrAttemptsExhausted
}

func (p *Proxy) refreshReview(in *firstRoute) *formatError {
	if e := p.admissionInterrupted(in.ctx, nil); e != nil {
		return e
	}
	_, e := p.refreshGate(in.r, in.rm, &in.ref.Model)
	return e
}
