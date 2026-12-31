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

// Only a reservation that never became a dispatch may be refunded.
func abandonReservation(plan *scheduler.AttemptPlan, sel *api.Selection) {
	sel.HandleOrDetached().Release()
	plan.AbandonLastAttempt()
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
		abandonReservation(plan, sel)
		return nil, api.Attempt{}, api.ErrFormatUnavailable
	}
	// 财务上下文随选中固定（spec 2026-10-09 §4.2/§4.6）：供给准入门放行候选时
	// **同一次视图读取**捕获归属/分成/代数，已由 ReserveAttempt 写入
	// sel.SupplierFinance；此处**不得再 Load**（双读会在两次读取间换代，
	// 把未知记成零或记到旧 uid）。收尾（含 failover 获胜尝试）只按该捕获值落账。
	return sel, attempt, nil
}

// retryOutcomeForAttempt projects the real plan-canonical attempt identity
// onto the terminal facts of a handled=false classification — the shape the
// typed retry matrix consumes. Identity comes from the api.Attempt
// (never a placeholder); commit/result/status come from the observed code,
// callErr and the dispatch's frozen cancellation verdict.
func retryOutcomeForAttempt(attempt api.Attempt, code int, callErr error, clientCancel bool) AttemptOutcome {
	accountFatal := !clientCancel && callErr != nil && sdkbridge.IsAttemptAccountFatal(callErr)
	// Only an account-fatal 4xx can override the ordinary status shape.
	// A fatal 501 still has to be terminal, and not_sent needs a real error.
	fatal4xx := accountFatal && code >= 400 && code < 500
	terminal := clientCancel || (code == 0 && callErr == nil) || !retryableFailure(code, fatal4xx)
	o := dispatchFailureOutcome(pipelineBase(attempt), code, clientCancel, terminal)
	o.AccountFatal = accountFatal
	return o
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

// Only the two real adjacent edges are eligible. ReservePrevious and
// SamePreviousEgress independently enforce the live plan and egress fences.
func (h capacityHop) follows(prev, next *api.Attempt) bool {
	if next.Ordinal != prev.Ordinal+1 || next.AttemptID == prev.AttemptID ||
		next.PreviousAttemptID == nil || *next.PreviousAttemptID != prev.AttemptID ||
		next.PreviousAccountID == nil || *next.PreviousAccountID != prev.AccountID {
		return false
	}
	switch h {
	case orderedA2:
		return prev.Ordinal == 1 && next.AccountID == prev.AccountID && next.IdentityRevision == prev.IdentityRevision &&
			next.CandidateFingerprint == prev.CandidateFingerprint && next.MappedModel == prev.MappedModel
	case orderedB:
		return prev.Ordinal == 2 && next.AccountID != prev.AccountID
	}
	return false
}

// A nil selection without a local rejection keeps the last real failure.
// Only legacy capacity can spill on an unstarted default wait or busy Previous.
func (p *Proxy) reserveRetry(ctx context.Context, r *http.Request, plan *scheduler.AttemptPlan, st *attemptState, model string, started time.Time, d recoveryDecision, previous domain.EgressPin) (next *api.Selection, attempt api.Attempt, local *formatError) {
	for _, target := range [...]recoveryTarget{d.first, d.onExhausted} {
		if target == recoveryStop {
			break
		}
		if target == recoveryRevised || d.hop == orderedB && d.waitBefore != target {
			if ok, e := p.refreshRetry(ctx, r, st, model, p.retryLimit(ctx, st, started), d.hop != capacityIdle); !ok {
				return nil, api.Attempt{}, e
			}
		}
		// Observation and logging can race a disconnect after the decision.
		if ok, e := p.retryReady(ctx, st.retryDeadline, st.wsDelayed, d.hop != capacityIdle); !ok {
			return nil, api.Attempt{}, e
		}
		spill := d.hop == legacyPrevious && target == recoveryPrevious && d.onExhausted == recoveryNext
		if target == d.waitBefore {
			wait, e := p.waitRetry(ctx, r, st, model, scheduler.PreviousTarget(plan), started, d)
			if wait == retryWaitUnavailable && spill {
				if ok, e := p.refreshRetry(ctx, r, st, model, p.retryLimit(ctx, st, started), d.hop != capacityIdle); !ok {
					return nil, api.Attempt{}, e
				}
				continue
			}
			if wait != retryWaitReady {
				return nil, api.Attempt{}, e
			}
		}
		var err error
		switch target {
		case recoveryNext:
			next, attempt, err = p.selectNextWithPlan(plan)
			if errors.Is(err, api.ErrAttemptsExhausted) {
				continue
			}
		case recoveryPrevious, recoveryRevised:
			next, attempt, err = p.sched.ReservePrevious(plan)
			if spill && next == nil && err == scheduler.RejectBusy {
				continue
			}
			next, attempt, err = validatedReservation(plan, next, attempt, err)
		default:
			return nil, api.Attempt{}, nil
		}
		if err != nil || next == nil {
			return nil, api.Attempt{}, nil
		}
		// Derive the book key anew for this lease, even on single-line retries.
		if rm, ok := ctx.Value(ctxKeyReqMeta{}).(*reqMeta); ok {
			rm.bookKey = sdkbridge.BookKey{}
		}
		if target == recoveryNext {
			if local = p.finalizeEgress(ctx, plan, next); local == nil {
				return next, attempt, nil
			}
		} else if scheduler.SamePreviousEgress(plan, previous, requestEgressHint(ctx, plan, next)) {
			return next, attempt, nil
		}
		abandonReservation(plan, next)
		return nil, api.Attempt{}, local
	}
	return nil, api.Attempt{}, nil
}
