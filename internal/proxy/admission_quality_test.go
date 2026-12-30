// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

func TestQualityAdmissionReviewUsesFinalWinner(t *testing.T) {
	const format = domain.FormatOpenAIResponses
	tpl := &domain.Template{ID: 2, BaseURL: "https://cont.invalid", CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{format}, Models: []string{"gpt-4o"}}
	a, c := contAcc(1, tpl, "test-a", tpl.BaseURL), contAcc(11, tpl, "test-c", tpl.BaseURL)
	a.MaxConcurrency, c.MaxConcurrency = 1, 1
	mr := miniredis.RunT(t)
	f, _ := halfOpenProxy(t, mr, tpl.BaseURL, "http", a, c)
	pinWSRoute(f.Proxy, 10)
	due := suspendForReview(t, mr, f)
	publishAdmissionAffinity(f.Proxy, format, 1, 11)
	held, _ := f.hold(t, format)
	require.EqualValues(t, 1, held.AccountID)

	// No network inside the bubble. Grace expires into a fresh plan: A is
	// still full, new sibling B is due but cannot review tool output, C can serve.
	synctest.Test(t, func(t *testing.T) {
		f.waiting = admission.New(2)
		f.cfg.AffinityWaitTimeout, f.cfg.ConcurrencyWaitTimeout = time.Second, 2*time.Second
		const body = `{"model":"gpt-4o","input":[{"type":"function_call_output","output":"result"}]}`
		r := contResponsesReq(body)
		ctx, rm, _, ok := f.guardPipeline(httptest.NewRecorder(), r, format, "review", due, true)
		require.True(t, ok)
		defer f.inflight.Add(-1)
		defer rm.releaseGate()
		rm.HasAffinity = true
		in := f.firstRoute(ctx, r, rm, "review", "gpt-4o", len(body))
		in.entered = due
		var d firstDispatch
		go func() { d = f.admitFirst(&in) }()
		f.parked(t)
		publishAdmissionAffinity(f.Proxy, format, 1, 10, 11)
		<-time.After(f.cfg.AffinityWaitTimeout)
		synctest.Wait()
		defer d.release()
		require.EqualValues(t, 10, d.attempt.AccountID)
		require.True(t, scheduler.QuotaSource(d.sel).Due())
		require.Equal(t, scheduler.FirstRoutePrimaryAffinity, d.plan.FirstRouteReason())
		f.reviewFirst(&in, &d, []byte(body), false)
		require.EqualValues(t, 11, d.attempt.AccountID)
		require.Equal(t, scheduler.FirstRoutePrimarySpill, d.plan.FirstRouteReason())
		require.EqualValues(t, 1, d.attempt.Ordinal)
		spills, hits := f.admission.affinitySpill.Load(), f.admission.affinityHit.Load()
		require.True(t, f.promoteFirst(&in, &d))
		require.Equal(t, int64(1), f.admission.affinitySpill.Load()-spills)
		require.Zero(t, f.admission.affinityHit.Load()-hits)
	})
}

func qualityTrialWait(t *testing.T) (*admissionFixture, *api.Selection) {
	t.Helper()
	const chat = domain.FormatOpenAIChat
	f := newAdmissionRoute(t, chat, chat, chat)
	p, _ := f.hold(t, chat)
	e, _ := f.hold(t, chat)
	require.EqualValues(t, 1, p.AccountID)
	require.EqualValues(t, 2, e.AccountID)
	f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(chat), "gpt-4o"), &scheduler.RouteDecision{
		Primary:             compiledCandidates([]int64{1, 3}),
		Explore:             scheduler.ExploreDecision{Ordered: compiledCandidates([]int64{2}), Weights: map[int64]int{2: 1}, Cumulative: []uint64{1}, Total: 1, Fallback: []uint16{0}, ExploreBP: 10000},
		CacheDomainRing:     scheduler.CacheDomainRing{Nodes: []scheduler.CacheDomainNode{{Domain: "a"}}, Domains: []string{"a", "b"}},
		CacheDomainAccounts: []scheduler.CacheDomainAccount{{AccountID: 1, Domain: "a"}, {AccountID: 2, Domain: "b"}, {AccountID: 3, Domain: "b"}},
	})
	return f, e
}

func TestQualityAdmissionTrialWakeDoesNotRenewGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, e := qualityTrialWait(t)
		w := httptest.NewRecorder()
		start := time.Now()
		go f.HandleChat(w, stickyChat("ck-1"))
		size := f.parked(t)
		<-time.After(f.cfg.AffinityWaitTimeout / 2)
		_, _, gate := holdAdmissionGate(t, f.Proxy, "ck-1")
		e.Handle.Release()
		requireGateDepth(t, f.Proxy, 1, size)
		trial, _ := f.hold(t, domain.FormatOpenAIChat)
		require.Equal(t, e.AccountID, trial.AccountID)
		gate.releaseGate()
		f.parked(t)
		require.EqualValues(t, 2, f.admission.account.Load())
		<-time.After(f.cfg.AffinityWaitTimeout / 2)
		f.dispatched(t, w, 3)
		require.Equal(t, f.cfg.AffinityWaitTimeout, time.Since(start))
		require.EqualValues(t, 1, f.admission.affinitySpill.Load())
	})
}

func TestQualityAdmissionTrialWatch(t *testing.T) {
	const chat = domain.FormatOpenAIChat
	for _, tc := range []struct {
		name           string
		full, ordinary bool
	}{
		{"release during grace", false, false},
		{"full primary queue", true, false},
		{"release after grace", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, e := qualityTrialWait(t)
				if tc.ordinary {
					other, _ := f.hold(t, chat)
					require.EqualValues(t, 3, other.AccountID)
				}
				if tc.full {
					block := f.waiting.BeginDelay(2, 2, 1, 1, 0, admission.Target{ID: 1, Limit: 1})
					require.NotNil(t, block)
					defer block.Close()
				}
				start := time.Now()
				w := httptest.NewRecorder()
				go f.HandleChat(w, stickyChat("ck-1"))
				synctest.Wait()
				require.EqualValues(t, 1, f.admission.account.Load())
				require.Zero(t, f.admission.full.Load(), "a watched trial can supply the queue position")
				if tc.ordinary {
					<-time.After(f.cfg.AffinityWaitTimeout)
					f.parked(t)
					require.EqualValues(t, 2, f.admission.account.Load())
				}
				e.Handle.Release()
				synctest.Wait()
				require.Len(t, f.calls, 1, "release of the trial must wake both kinds of wait")
				require.Equal(t, e.AccountID, f.calls[0].AccountID)
				require.EqualValues(t, 1, f.calls[0].Ordinal)
				require.EqualValues(t, 1, f.admission.affinitySpill.Load())
				require.Zero(t, f.admission.affinityHit.Load())
				require.LessOrEqual(t, time.Since(start), f.cfg.AffinityWaitTimeout)
			})
		})
	}
}
