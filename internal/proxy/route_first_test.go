// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

func routeFirstCounts(t *testing.T, p *Proxy) map[string]int64 {
	t.Helper()
	data, err := json.Marshal(NewDispatchObserverStats(p).Stats())
	require.NoError(t, err)
	var counts map[string]int64
	require.NoError(t, json.Unmarshal(data, &counts))
	require.Contains(t, counts, "rejected")
	delete(counts, "rejected")
	return counts
}

func requireRouteFirst(t *testing.T, p *Proxy, want string) {
	t.Helper()
	counts := routeFirstCounts(t, p)
	var sumFirsts int64
	for _, n := range counts {
		sumFirsts += n
	}
	if want == "" {
		require.Zero(t, sumFirsts, counts)
	} else {
		require.Equal(t, int64(1), sumFirsts, counts)
		require.Equal(t, int64(1), counts["route_first_"+want+"_total"], counts)
	}
	require.Len(t, counts, 10, "zero counters must also be present")
}

func (f *admissionFixture) checkFirstRoute(t *testing.T, w *httptest.ResponseRecorder, account int64, want string) {
	t.Helper()
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Len(t, f.calls, 1)
	require.Equal(t, account, f.calls[0].AccountID)
	requireRouteFirst(t, f.Proxy, want)
}

func TestRouteFirstLanes(t *testing.T) {
	const chat = domain.FormatOpenAIChat
	for _, tc := range []struct {
		want                         string
		primary                      []int64
		explore, sticky, rejectFirst bool
		bp                           int
		winner                       int64
	}{
		{"primary_rank", []int64{1}, false, false, false, 0, 1},
		{"primary_affinity", []int64{2, 1}, false, true, false, 0, 1},
		{"primary_spill", []int64{1, 2}, false, true, true, 0, 2},
		{"explore_trial", []int64{1}, true, false, false, 10000, 2},
		{"explore_spill", []int64{1}, true, false, true, 0, 2},
		{"explore_cold", nil, true, false, false, 10000, 2},
		{"explore_cold_affinity", nil, true, true, false, 10000, 2},
		{"degraded", []int64{1}, false, false, true, 0, 3},
	} {
		t.Run(tc.want, func(t *testing.T) {
			f := newAdmissionRoute(t, chat, chat, chat)
			d := &scheduler.RouteDecision{Primary: compiledCandidates(tc.primary), Degraded: compiledCandidates([]int64{3})}
			if tc.explore {
				d.Explore = scheduler.ExploreDecision{Ordered: compiledCandidates([]int64{2}), Weights: map[int64]int{2: 1}, Cumulative: []uint64{1}, Total: 1, Fallback: []uint16{0}, ExploreBP: tc.bp}
			}
			r := chatReq("ck-1")
			if tc.sticky {
				r = stickyChat("ck-1")
				d.CacheDomainRing = scheduler.CacheDomainRing{Nodes: []scheduler.CacheDomainNode{{Domain: "preferred"}}, Domains: []string{"preferred"}}
				d.CacheDomainAccounts = []scheduler.CacheDomainAccount{{AccountID: 1, Domain: "preferred"}, {AccountID: 2, Domain: "other"}}
				if len(tc.primary) == 0 {
					d.CacheDomainAccounts = []scheduler.CacheDomainAccount{{AccountID: 2, Domain: "preferred"}}
				}
			}
			f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(chat), "gpt-4o"), d)
			if tc.rejectFirst {
				f.sched.FailAccount(1)
			}
			w := httptest.NewRecorder()
			f.HandleChat(w, r)
			f.checkFirstRoute(t, w, tc.winner, tc.want)
		})
	}
}

func TestRouteFirstBoundary(t *testing.T) {
	const chat = domain.FormatOpenAIChat
	t.Run("retry", func(t *testing.T) {
		f := newAdmissionRoute(t, chat, chat)
		f.cfg.FailoverAttempts, f.status = 2, 500
		f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(chat), "gpt-4o"), &scheduler.RouteDecision{
			Primary: compiledCandidates([]int64{1}), Degraded: compiledCandidates([]int64{2}),
		})
		require.Equal(t, 502, chatOnce(f.Proxy, "ck-1").Code)
		require.Len(t, f.calls, 2)
		require.EqualValues(t, 2, f.calls[1].Ordinal)
		requireRouteFirst(t, f.Proxy, "primary_rank")
	})
	t.Run("price rejection after reservation", func(t *testing.T) {
		f := newAdmissionRoute(t, chat)
		prices := &fakePriceLookup{}
		f.bill = &BillingHooks{Resolver: prices, Balances: reloadBalances(t, map[int64]int64{1: 10})}
		f.cfg.BillingCapture = true
		require.Equal(t, 402, chatOnce(f.Proxy, "ck-1").Code)
		require.Equal(t, 1, prices.call)
		require.Empty(t, f.calls)
		requireRouteFirst(t, f.Proxy, "")
	})
	t.Run("no plan even with a valid ordinal and a hard flag", func(t *testing.T) {
		p := &Proxy{}
		r := chatReq("ck-1")
		a := foldCompletionAttempt(1, nil)
		require.NoError(t, a.Validate())
		p.failoverLoopWithPlan(r.Context(), httptest.NewRecorder(), r, chat, "req-x", 10, time.Now(), "gpt-4o", nil, &api.Selection{}, scheduler.AttemptPlan{}, a, attemptState{hardContinuation: true}, handledPipelineAttempt{}, &httpSink{}, false)
		requireRouteFirst(t, p, "")
	})
	t.Run("invalid dispatch scope", func(t *testing.T) {
		f := newAdmissionRoute(t, chat)
		sel, plan, a, err := f.selectWithPlan(10, chat, "gpt-4o", api.AttemptPlanIdentity{RequestID: "invalid", UserID: 1}, scheduler.Execution{})
		require.NoError(t, err)
		defer sel.Handle.Release()
		a.AttemptID = ""
		require.Error(t, a.Validate())
		r := chatReq("ck-1")
		f.failoverLoopWithPlan(r.Context(), httptest.NewRecorder(), r, chat, "invalid", 10, time.Now(), "gpt-4o", nil, sel, plan, a, attemptState{}, handledPipelineAttempt{}, &httpSink{}, false)
		requireRouteFirst(t, f.Proxy, "")
	})
	t.Run("conversion winner", func(t *testing.T) {
		const resp = domain.FormatOpenAIResponses
		f := newAdmissionRoute(t, chat, resp)
		f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
		f.hold(t, chat)
		f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(resp), "gpt-4o"), &scheduler.RouteDecision{Degraded: compiledCandidates([]int64{2})})
		f.checkFirstRoute(t, chatOnce(f.Proxy, "ck-1"), 2, "degraded")
	})
	for path, format := range map[string]domain.RequestFormat{
		"/v1/alpha/search":                  domain.FormatOpenAISearch,
		"/v1beta/models/gpt-4o:countTokens": domain.FormatGemini,
	} {
		t.Run(path, func(t *testing.T) {
			f := newAdmissionRoute(t, format)
			f.checkFirstRoute(t, postMedia(f.Proxy, path, `{"model":"gpt-4o","contents":[]}`), 1, "primary_rank")
		})
	}
}

func TestRouteFirstPrefix(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, tc := range []struct {
		name           string
		sample, winner int64
		valid, reject  bool
		want           string
	}{
		{"promoted", 2, 1, true, false, "explore_cold_prefix"},
		{"same as sample", 1, 1, true, false, "explore_cold"},
		{"promotion rejected", 2, 2, true, true, "explore_cold"},
		{"invalid", 2, 2, false, false, "explore_cold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmissionRoute(t, resp, resp)
			// Keep the compiler's validated cold route: hand-built decisions cannot promote a prefix.
			require.NoError(t, f.sched.InvalidateAllSync())
			f.sched.PublishDecisionForTest(scheduler.RouteRef{}, nil)
			body := cacheChatStart + `}`
			if !tc.valid {
				body = `{"model":"gpt-4o","messages":[{"role":"tool","content":"result"}]}`
			}
			in := chatCacheRoute(t, f.Proxy, body, nil)
			// This prefix selects the first equal-weight candidate. Control the independent sample
			// using an unhinted reservation, without copying the scheduler's hash or ranking logic.
			var sample int64
			for i := range 64 {
				in.identity.RequestID = strconv.Itoa(i)
				sel, _, _, err := f.selectWithPlan(10, resp, "gpt-4o", in.identity, in.execution)
				require.NoError(t, err)
				sample = sel.AccountID
				sel.Handle.Release()
				if sample == tc.sample {
					break
				}
			}
			require.Equal(t, tc.sample, sample)
			if tc.reject {
				f.sched.FailAccount(1)
			}
			d := f.admitFirst(&in)
			defer d.release()
			require.Equal(t, tc.valid, in.prefixOK)
			require.True(t, f.promoteFirst(&in, &d))
			require.Equal(t, tc.winner, d.sel.AccountID)
			f.failoverLoopWithPlan(in.ctx, httptest.NewRecorder(), in.r, in.rm.format, in.identity.RequestID, 10, time.Now(), "gpt-4o", nil, d.sel, d.plan, d.attempt, attemptState{routeFormat: resp}, handledPipelineAttempt{}, &httpSink{}, true)
			requireRouteFirst(t, f.Proxy, tc.want)
		})
	}
}

func TestRouteFirstMixedContinuation(t *testing.T) {
	for _, format := range []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS} {
		for _, tc := range []struct {
			name            string
			primary         []int64
			bps             bool
			winner, lookups int
			lane, want      string
		}{
			{"matched", nil, false, 1, 1, "primary", "pinned"},
			{"repin to degraded", []int64{2, 3}, false, 1, 1, "degraded", "pinned"},
			{"SIWC bypass", []int64{3, 2}, false, 3, 0, "primary", "primary_rank"},
			{"BPS bypass", []int64{3, 2}, true, 3, 0, "primary", "primary_rank"},
		} {
			t.Run(string(format)+"/"+tc.name, func(t *testing.T) {
				f := newAdmissionRoute(t, format, format, format)
				ext := siwcGuardExt(3, "at", "rt")
				if tc.bps {
					ext = &domain.AccountExt{AccountID: 3, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON)}
				}
				f.accounts[2].Template.CredentialType, f.accounts[2].Ext = ext.CredentialType, ext
				f.reload(t)
				target, a := f.hold(t, format)
				target.Handle.Release()
				protocol := contProtocolREST
				if format == domain.FormatOpenAIResponsesWS {
					protocol = contProtocolWS
				}
				_, store, hook := contFixture(t)
				f.cont = store
				_, err := store.CreateOrRefresh(t.Context(), 1, 10, domain.RouteClassIDVal(pipelineID(a.RouteClassID)), protocol, "resp_prev", 1, parityFP(t, a.CandidateFingerprint), a.IdentityRevision)
				require.NoError(t, err)
				hook.n.Store(0)
				if tc.primary != nil {
					f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(format), "gpt-4o"), &scheduler.RouteDecision{
						Primary: compiledCandidates(tc.primary), Degraded: compiledCandidates([]int64{1}),
					})
				}
				f.chatAttempt, f.wsAttempt = rejectedPipelineAttempt{code: 500}, rejectedPipelineAttempt{code: 500}
				if format == domain.FormatOpenAIResponsesWS {
					c, done := f.openWS(t, `{"type":"response.create",`+admissionFollowUp[1:])
					require.Contains(t, string(readResponsesWSFrame(t, c)), `"error"`)
					_ = c.CloseNow()
					waitAdmissionWSDone(t, done)
				} else {
					require.Equal(t, 502, postMedia(f.Proxy, "/v1/responses", admissionFollowUp).Code)
				}
				require.EqualValues(t, tc.lookups, hook.n.Load())
				rows := f.attempts.snapshot()
				require.Len(t, rows, 1)
				require.EqualValues(t, 1, rows[0].Ordinal)
				require.EqualValues(t, tc.winner, rows[0].AccountID)
				require.Equal(t, tc.lane, rows[0].Lane, "hard attribution must not overwrite the real lane")
				requireRouteFirst(t, f.Proxy, tc.want)
			})
		}
	}
}

func TestRouteFirstFiles(t *testing.T) {
	p, _, _ := filesFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/files" {
			_, _ = w.Write([]byte(filesMetadata("file-A", 86400)))
			return
		}
		_, _ = w.Write([]byte(`{"model":"gpt-4o","output":[],"usage":{"input_tokens":3,"output_tokens":2}}`))
	})
	filesStatus(t, p, filesUpload(t, "file=audio.wav", "purpose=user_data"), 200)
	requireRouteFirst(t, p, "")
	require.Equal(t, 200, postMedia(p, "/v1/responses", fileInput).Code)
	requireRouteFirst(t, p, "pinned")
}

func TestRouteFirstWSRounds(t *testing.T) {
	s := startWSRounds(t, credential.TypeSIWC)
	s.reply(t, string(roundWireCompleted("a", 3, 2)))
	requireRouteFirst(t, s.p, "primary_rank")
	s.create(t)
	s.reply(t, string(roundWireCompleted("b", 7, 4)))
	rows, _ := s.finish(t, ResultSuccess)
	require.Len(t, rows, 2)
	requireRouteFirst(t, s.p, "primary_rank")
}

func TestRouteFirstHalfOpenReselection(t *testing.T) {
	mr := miniredis.RunT(t)
	up, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespDone}})
	tpl, other := preDeliveryCodexAccount(11)
	tpl.CodexResponsesTransport = "http"
	f, hr := halfOpenProxy(t, mr, up.URL, "http", other)
	suspendForReview(t, mr, f)
	publishAdmissionAffinity(f.Proxy, domain.FormatOpenAIResponses, 10, 11)
	f.cfg.FailoverAttempts = 1
	var reviews atomic.Int32
	hr.client.AddHook(&filesAfterEval{after: func() error {
		reviews.Add(1)
		return context.DeadlineExceeded
	}})
	_, flow := wireObserverHarness(t, f.Proxy)
	r := contResponsesReq(retryRequest)
	r.Header.Set("Session-Id", "sticky")
	w := f.serve(r)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.EqualValues(t, 1, reviews.Load(), "the preferred candidate lost its provisional review")
	require.Equal(t, 1, calls.callsN())
	rows := flow.snapshot()
	require.Len(t, rows, 1)
	require.EqualValues(t, 11, rows[0].AccountID)
	require.EqualValues(t, 1, rows[0].Ordinal)
	requireRouteFirst(t, f.Proxy, "primary_spill")
}

func TestRouteFirstNoAllocs(t *testing.T) {
	p := newAdmissionRoute(t, domain.FormatOpenAIChat).Proxy
	sel, plan, _, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o", api.AttemptPlanIdentity{RequestID: "alloc", UserID: 1}, scheduler.Execution{})
	require.NoError(t, err)
	defer sel.Handle.Release()
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		p.noteFirstRoute(plan.FirstRouteReason(), false)
		p.noteFirstRoute(plan.FirstRouteReason(), true)
	}))
	counts := routeFirstCounts(t, p)
	require.Positive(t, counts["route_first_primary_rank_total"])
	require.Equal(t, counts["route_first_primary_rank_total"], counts["route_first_pinned_total"])
}

func TestRouteFirstConcurrent(t *testing.T) {
	const n, chat = 32, domain.FormatOpenAIChat
	f := newAdmissionRoute(t, chat)
	f.accounts[0].MaxConcurrency = n
	f.reload(t)
	// Reserve sequentially: race only dispatch, not the account CAS.
	var dispatch [n]func()
	for i := range dispatch {
		id := strconv.Itoa(i)
		sel, plan, attempt, err := f.selectWithPlan(10, chat, "gpt-4o", api.AttemptPlanIdentity{RequestID: id, UserID: 1}, scheduler.Execution{})
		require.NoError(t, err)
		t.Cleanup(sel.Handle.Release)
		dispatch[i] = func() {
			r := chatReq("ck-1")
			f.failoverLoopWithPlan(r.Context(), httptest.NewRecorder(), r, chat, id, 10, time.Now(), "gpt-4o", nil, sel, plan, attempt, attemptState{}, handledPipelineAttempt{}, &httpSink{}, false)
		}
	}
	var wg sync.WaitGroup
	for _, run := range dispatch {
		wg.Go(run)
	}
	wg.Wait()
	require.EqualValues(t, n, routeFirstCounts(t, f.Proxy)["route_first_primary_rank_total"])
}
