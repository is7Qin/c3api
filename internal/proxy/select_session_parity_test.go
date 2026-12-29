// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

// §7 G-select-parity, proxy half: golden failover sequences through
// the threaded settle API (selectWithPlan → selectNextWithPlan → admitContinuation →
// shouldRetryWithPlan). The walk itself is oracle-pinned by the scheduler
// select_session parity corpus; this file pins the proxy threading on top:
// every threaded Attempt must coincide with the session derivation
// (require.Equal against CurrentAttempt at each step), and the projected
// [(accountID, ordinal, attemptID)] sequences are byte-identical goldens.
func parityFP(t *testing.T, fpHex string) [32]byte {
	t.Helper()
	raw, err := hex.DecodeString(fpHex)
	require.NoError(t, err)
	var out [32]byte
	copy(out[:], raw)
	return out
}

func TestSelectSessionParity_threadedFailoverSequence(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	p := chatProxyWithPlan(t, up.URL, 3, []int64{1, 2, 3})
	p.cfg.FailoverAttempts = 3

	sel, plan, attempt, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o",
		scheduler.AttemptPlanIdentity{RequestID: "req-px1", UserID: 1}, scheduler.Execution{})
	require.NoError(t, err)
	require.Equal(t, "req-px1", plan.Identity().RequestID)
	dec, ok := p.sched.View().DecisionView().Route(10, string(domain.FormatOpenAIChat), "gpt-4o")
	require.True(t, ok)
	require.Equal(t, dec.RouteClassID, plan.Identity().RouteClassID)
	require.Equal(t, dec.RouteClassID, attempt.RouteClassID)

	var got []string
	rec := func(a scheduler.Attempt) string {
		return fmt.Sprintf("%d|%s|%d|%s", a.AccountID, string(a.Lane), a.Ordinal, a.AttemptID)
	}
	cur, ok := plan.CurrentAttempt()
	require.True(t, ok)
	require.Equal(t, attempt, cur, "threaded settle value coincides with the session derivation")
	got = append(got, rec(attempt))
	sel.HandleOrDetached().Release()

	for range 3 {
		nextSel, nextAttempt, err := p.selectNextWithPlan(&plan)
		if err != nil {
			require.ErrorIs(t, err, api.ErrAttemptsExhausted)
			got = append(got, "ERR:exhausted")
			break
		}
		cur, ok := plan.CurrentAttempt()
		require.True(t, ok)
		require.Equal(t, nextAttempt, cur, "threaded settle value coincides with the session derivation")
		got = append(got, rec(nextAttempt))
		nextSel.Handle.Release()
	}
	require.Equal(t, []string{
		"1|primary|1|req-px1:1",
		"2|primary|2|req-px1:2",
		"3|primary|3|req-px1:3",
		"ERR:exhausted",
	}, got)
}

// Exercise the shared resolver and promotion, including the real binding key
// and exact fresh-plan path. Callers can inject drift on either side of (I,K).
func admitTestBinding(t *testing.T, p *Proxy, plan scheduler.AttemptPlan, sel *api.Selection, a api.Attempt, b *continuation.Binding) firstDispatch {
	t.Helper()
	if p.cont == nil {
		_, p.cont, _ = contFixture(t)
	}
	in := firstRoute{ctx: t.Context(), r: contResponsesReq(admissionFollowUp), identity: plan.Identity(),
		ref: scheduler.RouteRefFor(10, string(sel.Format), a.RequestedModel), prevID: a.AttemptID, protocol: contProtocolREST}
	status, err := p.cont.CreateOrRefresh(t.Context(), 1, 10, domain.RouteClassIDVal(pipelineID(a.RouteClassID)), contProtocolREST, in.prevID, b.AccountID, b.Fingerprint, b.IdentityRevision)
	require.NoError(t, err)
	require.Equal(t, "created", status)
	d := firstDispatch{sel: sel, plan: plan, attempt: a}
	p.admitContinuation(&in, &d)
	p.promoteFirst(&in, &d)
	require.NoError(t, d.err)
	return d
}

func TestSelectSessionParity_hardContinuationPin(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	p := chatProxyWithPlan(t, up.URL, 3, []int64{1, 2, 3})

	// Probe the bound identity for account 2 from a throwaway session.
	probeSel, probePlan, _, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o",
		scheduler.AttemptPlanIdentity{RequestID: "req-probe", UserID: 1}, scheduler.Execution{})
	require.NoError(t, err)
	probeSel.Handle.Release()
	probeSel2, bound, err := p.selectNextWithPlan(&probePlan)
	require.NoError(t, err)
	probeSel2.Handle.Release()
	require.Equal(t, int64(2), bound.AccountID)
	b := &continuation.Binding{AccountID: 2, Fingerprint: parityFP(t, bound.CandidateFingerprint), IdentityRevision: bound.IdentityRevision}

	sel, plan, attempt, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o",
		scheduler.AttemptPlanIdentity{RequestID: "req-pin", UserID: 1}, scheduler.Execution{})
	require.NoError(t, err)
	require.Equal(t, int64(1), attempt.AccountID)

	d := admitTestBinding(t, p, plan, sel, attempt, b)
	require.Nil(t, d.local)
	require.NotNil(t, d.sel)
	require.Equal(t, int64(2), d.sel.AccountID)
	require.Equal(t, uint8(1), d.attempt.Ordinal, "a discarded provisional lease consumes no ordinal")
	require.Equal(t, "req-pin:1", d.attempt.AttemptID)
	cur, ok := d.plan.CurrentAttempt()
	require.True(t, ok)
	require.Equal(t, d.attempt, cur)
	d.release()

	// Stale binding (revision drift on the bound account) fails closed.
	sel2, plan2, attempt2, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o",
		scheduler.AttemptPlanIdentity{RequestID: "req-pin-stale", UserID: 1}, scheduler.Execution{})
	require.NoError(t, err)
	stale := &continuation.Binding{AccountID: attempt2.AccountID, Fingerprint: parityFP(t, attempt2.CandidateFingerprint), IdentityRevision: attempt2.IdentityRevision + 1}
	d = admitTestBinding(t, p, plan2, sel2, attempt2, stale)
	require.Same(t, errContStale, d.local)
	require.Nil(t, d.sel)
}

func TestSelectSessionParity_retryMatrixOnThreadedAttempts(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	p := chatProxyWithPlan(t, up.URL, 2, []int64{1, 2})

	sel, plan, attempt, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o",
		scheduler.AttemptPlanIdentity{RequestID: "req-rm", UserID: 1}, scheduler.Execution{})
	require.NoError(t, err)
	defer sel.HandleOrDetached().Release()
	_ = plan

	ctx := t.Context()
	network := retryOutcomeForAttempt(attempt, 0, errors.New("dial failed"), false)
	limited := retryOutcomeForAttempt(attempt, http.StatusTooManyRequests, nil, false)
	require.True(t, p.shouldRetryWithPlan(ctx, network, false))
	require.True(t, p.shouldRetryWithPlan(ctx, limited, false))
	// 行为变更（spec-retry-5xx）：零字节 500 可换号；非白名单 501 仍然不可。
	require.True(t, p.shouldRetryWithPlan(ctx, retryOutcomeForAttempt(attempt, http.StatusInternalServerError, nil, false), false))
	require.False(t, p.shouldRetryWithPlan(ctx, retryOutcomeForAttempt(attempt, http.StatusNotImplemented, nil, false), false))
	require.False(t, p.shouldRetryWithPlan(ctx, retryOutcomeForAttempt(attempt, http.StatusBadRequest, nil, false), false))
	// Hard continuation never migrates, even on 429.
	require.False(t, p.shouldRetryWithPlan(ctx, limited, true))
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.False(t, p.shouldRetryWithPlan(cancelled, network, false), "cancellation after observation must still veto retry")
}

func TestSelectSessionParity_unwiredContinuationFailsClosed(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	p := chatProxyWithPlan(t, up.URL, 1, []int64{1})
	p.cont = nil
	sel, _, attempt, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o",
		scheduler.AttemptPlanIdentity{RequestID: "req-unwired", UserID: 1}, scheduler.Execution{})
	require.NoError(t, err)
	defer sel.HandleOrDetached().Release()
	_, ferr := p.contResolve(context.Background(), 1, 10, contProtocolREST, "resp-123", attempt)
	require.NotNil(t, ferr)
}
