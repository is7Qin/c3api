// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

func (p *Proxy) normalizedAttempts() int {
	n := p.cfg.FailoverAttempts
	if n <= 0 {
		return domain.DefaultFailoverAttempts
	}
	return min(n, domain.MaxFailoverAttempts)
}

func (p *Proxy) newPlan(identity api.AttemptPlanIdentity, route api.RouteRef, execution scheduler.Execution, eligibility scheduler.Eligibility) (scheduler.AttemptPlan, error) {
	if p.sched == nil {
		return scheduler.AttemptPlan{}, api.ErrGroupNotFound
	}
	execution.MaxAttempts = uint8(p.normalizedAttempts())
	return p.sched.NewAttemptPlan(identity, route, execution, eligibility)
}

// validatedReservation enforces the canonical
// identity contract: a reserved Attempt that fails validation (e.g. a
// model-less request resolving the default bucket) carries no usable
// route/quality/model identity, so the lease is released and the selection
// fails closed as format-unavailable — never dispatched under a fabricated
// identity.
func validatedReservation(plan *scheduler.AttemptPlan, sel *api.Selection, attempt api.Attempt, err error) (*api.Selection, api.Attempt, error) {
	if err != nil {
		return nil, api.Attempt{}, err
	}
	if attempt.Validate() != nil {
		sel.HandleOrDetached().Release()
		plan.AbandonLastAttempt()
		return nil, api.Attempt{}, api.ErrFormatUnavailable
	}
	// 财务上下文随选中固定（spec 2026-10-09 §4.2/§4.6）：供给准入门放行候选时
	// **同一次视图读取**捕获归属/分成/代数，已由 ReserveAttempt 写入
	// sel.SupplierFinance；此处**不得再 Load**（双读会在两次读取间换代，
	// 把未知记成零或记到旧 uid）。收尾（含 failover 获胜尝试）只按该捕获值落账。
	return sel, attempt, nil
}

// retryableHTTPStatus is shared by the plan and pre-delivery observations.
// The retry matrix still gates migration; foldOwner closes exhausted chains.
func retryableHTTPStatus(code int) bool {
	return code == http.StatusTooManyRequests || IsRetryable5xx(AttemptStatus(code))
}

// retryOutcomeForAttempt projects the real plan-canonical attempt identity
// onto the terminal facts of a handled=false classification — the shape the
// typed retry matrix consumes. Identity comes from the api.Attempt
// (never a placeholder); commit/result/status come from the observed code,
// callErr and client context.
func retryOutcomeForAttempt(attempt api.Attempt, code int, callErr error, ctx context.Context) AttemptOutcome {
	clientCancel := dispatchClientCancel(ctx, code)
	accountFatal := !clientCancel && callErr != nil && (sdkbridge.IsFatal(callErr) || sdkbridge.IsBPSAccountFatal(callErr))
	terminal := clientCancel || !(accountFatal || (code == 0 && callErr != nil) || retryableHTTPStatus(code))
	if !terminal && callErr != nil {
		if bpsErr, ok := errors.AsType[*bpsAttemptError](callErr); ok && bpsErr.noRetry {
			terminal = true
		}
	}
	o := dispatchFailureOutcome(pipelineBase(attempt), code, clientCancel, terminal)
	o.AccountFatal = accountFatal
	return o
}

// shouldRetryWithPlan consults the typed retry matrix with the canonical
// identity of the attempt that just ran (threaded settle value — no
// CurrentAttempt on the hot path). Without attempt identity there is no
// failover. hard marks a hard-continuation dispatch: the bound account is the
// only valid target, so the overlay sets HardContinuation (and the
// terminal-429 shape the outcome contract demands) and the matrix never
// migrates it.
func (p *Proxy) shouldRetryWithPlan(ctx context.Context, o AttemptOutcome, hard bool) bool {
	// Classification and logging can race a disconnect. Check again at the migration gate.
	if o.ID == "" || o.AccountID == 0 || dispatchClientCancel(ctx, int(o.HTTPStatus)) {
		return false
	}
	if hard {
		o.HardContinuation = true
		if o.Result == ResultFailed && o.HTTPStatus == http.StatusTooManyRequests {
			o.Terminal = true
		}
	}
	return CanRetry(o.CallerCategory, o)
}

// selectNextWithPlan advances the request-local plan: a compiled plan's
// verdict is final (ErrAttemptsExhausted / ErrNoAvailable propagate to the
// exhaustion path; reservation rejects consumed no attempt inside
// ReserveAttempt). There is no plan-less fall-through — a nil plan has no
// selection lane and fails closed. The settled Attempt threads alongside the
// selection (session-local projection).
func (p *Proxy) selectNextWithPlan(plan *scheduler.AttemptPlan) (*api.Selection, api.Attempt, error) {
	sel, attempt, err := p.sched.ReserveAttempt(plan)
	return validatedReservation(plan, sel, attempt, err)
}

// The loop has already released the previous lease and checked CanRetry and
// the dispatch budget. Only an unsent turn's positive hint gates all further
// reservations. Other 429 hints affect the final HTTP response only.
// A nil selection with no local rejection keeps the last upstream failure.
func (p *Proxy) reserveRetry(ctx context.Context, r *http.Request, plan *scheduler.AttemptPlan, st *attemptState, model string, started time.Time, a sdkbridge.RetryAdvice, limit limitDecision) (next *api.Selection, attempt api.Attempt, local *formatError) {
	if a.Forbidden || a.Unsent && (!limit.classified || a.InvalidHint || st.turnRetryUsed) {
		return nil, api.Attempt{}, nil
	}
	var earliest time.Time
	if a.Unsent {
		st.turnRetryUsed = true
		if a.NotBefore.After(time.Now()) {
			earliest = a.NotBefore
		}
	}
	// An expired shared budget leaves the last dispatch authoritative. Do not
	// reserve a candidate whose price check could replace that failure.
	if st.turnRetryUsed {
		if ok, e := p.retryReady(ctx, st.retryDeadline); !ok {
			return nil, api.Attempt{}, e
		}
	}
	var err error
	var repeat bool
	if earliest.IsZero() {
		next, attempt, err = p.selectNextWithPlan(plan)
		if err != nil && (!a.Unsent || limit.punish || !errors.Is(err, api.ErrAttemptsExhausted)) {
			return nil, api.Attempt{}, nil
		}
	}
	if next == nil {
		if ok, local := p.waitRetry(ctx, r, st, model, scheduler.PreviousTarget(plan), started, earliest); !ok {
			return nil, api.Attempt{}, local
		}
		if !earliest.IsZero() {
			next, attempt, err = p.selectNextWithPlan(plan)
		}
		if !limit.punish && errors.Is(err, api.ErrAttemptsExhausted) {
			next, attempt, err = p.sched.ReservePrevious(plan)
			next, attempt, _ = validatedReservation(plan, next, attempt, err)
			repeat = true
		}
	}
	if next != nil {
		// 换号即换一份 SDK 派生结果，包含从多出口换到单出口的情况。
		if rm, ok := ctx.Value(ctxKeyReqMeta{}).(*reqMeta); ok {
			rm.bookKey = sdkbridge.BookKey{}
		}
		if repeat {
			if scheduler.SamePreviousEgress(plan, limit.previous, requestEgressHint(ctx, plan, next)) {
				return next, attempt, nil
			}
			// No new attempt: exhaust the original 429 with its own body and hint.
		} else if local = p.finalizeEgress(ctx, plan, next); local == nil {
			return next, attempt, nil
		}
		next.HandleOrDetached().Release()
		plan.AbandonLastAttempt()
		return nil, api.Attempt{}, local
	}
	return next, attempt, nil
}
