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
func validatedReservation(sel *api.Selection, attempt api.Attempt, err error) (*api.Selection, api.Attempt, error) {
	if err != nil {
		return nil, api.Attempt{}, err
	}
	if attempt.Validate() != nil {
		sel.HandleOrDetached().Release()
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
// callErr and client context.
func retryOutcomeForAttempt(attempt api.Attempt, code int, callErr error, ctx context.Context) AttemptOutcome {
	clientCancel := dispatchClientCancel(ctx, code)
	accountFatal := !clientCancel && callErr != nil && (sdkbridge.IsFatal(callErr) || sdkbridge.IsBPSAccountFatal(callErr))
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
	return validatedReservation(p.sched.ReserveAttempt(plan))
}

// The previous lease has already been released. Only exhaustion of Next can
// reach the fallback; a nil selection without a local rejection keeps the last
// real failure, including its ordinal and response hint.
func (p *Proxy) reserveRetry(r *http.Request, plan *scheduler.AttemptPlan, st *attemptState, model string, started time.Time, d recoveryDecision) (*api.Selection, api.Attempt, *formatError) {
	for _, target := range [...]recoveryTarget{d.first, d.onExhausted} {
		if target == recoveryStop {
			break
		}
		if target == recoveryRevised {
			if ok, e := p.refreshRetry(r, st, model, p.retryLimit(r.Context(), st, started)); !ok {
				return nil, api.Attempt{}, e
			}
		}
		// Observation and logging can race a disconnect after the decision.
		if ok, e := p.retryReady(r.Context(), st.retryDeadline); !ok {
			return nil, api.Attempt{}, e
		}
		if target == d.waitBefore {
			if ok, e := p.waitRetry(r, st, model, scheduler.PreviousTarget(plan), started, d.earliest); !ok {
				return nil, api.Attempt{}, e
			}
		}
		switch target {
		case recoveryNext:
			next, attempt, err := p.selectNextWithPlan(plan)
			if !errors.Is(err, api.ErrAttemptsExhausted) {
				return next, attempt, nil
			}
		case recoveryPrevious, recoveryRevised:
			next, attempt, _ := validatedReservation(p.sched.ReservePrevious(plan))
			return next, attempt, nil
		default:
			return nil, api.Attempt{}, nil
		}
	}
	return nil, api.Attempt{}, nil
}
