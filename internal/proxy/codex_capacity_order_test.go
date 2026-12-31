// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

const orderedTurn = `{"type":"error","status":429,"error":{"code":"turn_rate_limit_exceeded","type":"rate_limit_error","message":"` + capacityMessage + `"}}`

var orderedWarm = strings.Replace(orderedTurn, `"status"`, `"headers":{"Retry-After":1},"status"`, 1)

func TestCapacityOrderedCall(t *testing.T) {
	regular := `{"type":"error","status":429,` + capacityBody[1:]
	for _, tc := range []struct {
		name, warm string
		ids        []int64
	}{
		{"regular without unsent", regular, []int64{1}},
		{"conflicting prewarm hints", strings.Replace(orderedTurn, `"error":{`, `"headers":{"Retry-After":30},"error":{"headers":{"retry-after":0},`, 1), []int64{1}},
		{"unsent", orderedWarm, []int64{1, 1, 2}},
	} {
		for i, lane := range rejectionLanes(true)[:2] {
			t.Run(fmt.Sprintf("%s/lane=%d", tc.name, i), func(t *testing.T) {
				up, ws := newCodexWSScriptUpstream(t, responsesWSCompletedFrame)
				ws.prewarmScript = []string{tc.warm}
				f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportWS, 2, false)
				q, flow := wireObserverHarness(t, f.Proxy)
				w := lane.serve(f)
				require.Equal(t, 429, w.Code)
				require.Equal(t, len(tc.ids), ws.upgradesN())
				require.Len(t, ws.prewarmsSnapshot(), len(tc.ids))
				require.Empty(t, ws.framesSnapshot())
				requireCapacityFlow(t, q, flow, tc.ids)
				f.drain(t, len(tc.ids), 429)
			})
		}
	}
}

func TestCapacityOrderedMatrixGuards(t *testing.T) {
	now := time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC)
	a := recoveryInput{outcome: retryBase(CommitUpstreamResponded, ResultFailed, 429, false), now: now, remaining: 7,
		classified: true, default429: true, punish: true, evidence: recoveryEvidence{capacity: capacityCall}}
	a2 := a
	a2.outcome.ID, a2.outcome.Ordinal, a2.outcome.PreviousAttemptID = "a2", 2, &a.outcome.ID
	a2.capacityHop, a2.restrictedUsed, a2.default429 = orderedA2, true, false
	a2.evidence.notBefore = now.Add(time.Second)
	upgrade := a2
	upgrade.evidence.capacity, upgrade.outcome.HTTPStatus, upgrade.classified = capacityUpgrade, 503, false
	read, read2 := a, a2
	read.evidence.capacity, read2.evidence.capacity = capacityRead, capacityRead
	for _, in := range []recoveryInput{a, a2, read, read2, upgrade} {
		var d recoveryDecision
		require.Zero(t, testing.AllocsPerRun(1000, func() { d = decideRecovery(in) }))
		if in.capacityHop == capacityIdle {
			require.Equal(t, recoveryDecision{first: recoveryPrevious, waitBefore: recoveryPrevious, consumeRestricted: true, hop: orderedA2}, d)
		} else {
			require.Equal(t, recoveryDecision{first: recoveryNext, waitBefore: recoveryNext, earliest: now.Add(time.Second), hop: orderedB}, d)
		}
		prefix := in
		prefix.outcome.Timing.TTFTMS = new(int64)
		if in.evidence.capacity == capacityRead {
			require.Equal(t, d, decideRecovery(prefix), "only the verified source prefix preserves TTFT")
			prefix.classified = false
			require.Zero(t, decideRecovery(prefix))
			prefix.classified, prefix.outcome.HTTPStatus = true, 503
			require.Zero(t, decideRecovery(prefix))
		} else {
			require.Zero(t, decideRecovery(prefix))
		}
		for _, change := range []func(*recoveryInput){
			func(i *recoveryInput) { i.evidence.veto = true },
			func(i *recoveryInput) { i.evidence.invalidHint = true },
			func(i *recoveryInput) { i.outcome.Usage.InputTokens = 1 },
			func(i *recoveryInput) { i.outcome.localPressure = true },
			func(i *recoveryInput) { i.outcome.HardContinuation = true },
			func(i *recoveryInput) { i.outcome.AccountFatal = true },
			func(i *recoveryInput) { i.outcome.IsMalformed = true },
			func(i *recoveryInput) { i.outcome.ID = "" },
			func(i *recoveryInput) { i.committed = true },
			func(i *recoveryInput) { i.bound = true },
			func(i *recoveryInput) { i.canceled = true },
			func(i *recoveryInput) { i.correctionUsed = true },
			func(i *recoveryInput) { i.restrictedUsed = !i.restrictedUsed },
			func(i *recoveryInput) { i.capacityHop = orderedB },
			func(i *recoveryInput) { i.remaining = 0 },
		} {
			bad := in
			change(&bad)
			require.Zero(t, decideRecovery(bad))
		}
	}
	for _, source := range []capacitySource{capacityNone, capacityLegacy} {
		a2.evidence.capacity = source
		require.Zero(t, decideRecovery(a2))
	}
	a.outcome.HTTPStatus, a.evidence.capacity = 503, capacityUpgrade
	require.Equal(t, recoveryDecision{first: recoveryNext}, decideRecovery(a), "initial 503 stays ordinary")
	_, e := unwrapRecoveryEvidence(withCodexRecovery(t.Context(), responseDelivery{}, io.EOF, sdkbridge.RetryAdvice{}, sdkbridge.InputCorrection{}, capacityCall))
	require.True(t, e.veto, "no dispatch owner")
}

func TestCapacityOrderedMatrixLink(t *testing.T) {
	a := api.Attempt{AttemptID: "a1", Ordinal: 1, AccountID: 1, IdentityRevision: 7, CandidateFingerprint: "A", MappedModel: "model"}
	a2 := a
	a2.AttemptID, a2.Ordinal, a2.PreviousAttemptID, a2.PreviousAccountID = "a2", 2, &a.AttemptID, &a.AccountID
	b := api.Attempt{AttemptID: "b", Ordinal: 3, AccountID: 2, PreviousAttemptID: &a2.AttemptID, PreviousAccountID: &a2.AccountID}
	require.True(t, orderedA2.follows(&a, &a2))
	require.True(t, orderedB.follows(&a2, &b))
	for _, change := range []func(*api.Attempt){
		func(n *api.Attempt) { n.Ordinal++ }, func(n *api.Attempt) { n.PreviousAccountID = new(int64(3)) },
		func(n *api.Attempt) { n.PreviousAttemptID = &b.AttemptID }, func(n *api.Attempt) { n.AccountID = 2 },
		func(n *api.Attempt) { n.IdentityRevision++ }, func(n *api.Attempt) { n.CandidateFingerprint = "other" },
		func(n *api.Attempt) { n.MappedModel = "other" },
	} {
		n := a2
		change(&n)
		require.False(t, orderedA2.follows(&a, &n))
	}
	b.AccountID = a2.AccountID
	require.False(t, orderedB.follows(&a2, &b))
}

func TestCapacityOrderedMatrix(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		accounts, budget, success int
		ids                       []int64
	}{
		{"one", 2, 1, 0, []int64{1}},
		{"two", 2, 2, 0, []int64{1, 1}},
		{"three", 2, 3, 0, []int64{1, 1, 2}},
		{"eight", 4, 8, 0, []int64{1, 1, 2}},
		{"no B", 1, 8, 0, []int64{1, 1}},
		{"A2 wins", 3, 8, 2, []int64{1, 1}},
		{"B wins", 3, 8, 3, []int64{1, 1, 2}},
		{"previous response", 3, 8, 0, []int64{1}},
		{"conversation", 3, 8, 0, []int64{1}},
		{"blocked", 3, 8, 0, []int64{1}},
		{"expired", 3, 8, 0, []int64{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var gets, posts int
				var limits []time.Time
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					limit, _ := r.Context().Deadline()
					limits = append(limits, limit)
					if r.Method == http.MethodPost {
						posts++
						_ = r.Body.Close()
						return reasoningReply(r, 200, sseData("", responsesWSCompletedFrame)), nil
					}
					gets++
					if gets == tc.success {
						return reasoningReply(r, 426, `{}`), nil
					}
					resp := capacityReply(r, capacityBody, "")
					if tc.name == "blocked" {
						resp.Header.Set("X-Should-Retry", "false")
					}
					if tc.name == "expired" && gets == 1 {
						<-r.Context().Done()
					}
					return resp, nil
				}), domain.CodexResponsesTransportWS, tc.accounts, true)
				f.cfg.FailoverAttempts = tc.budget
				q, flow := wireObserverHarness(t, f.Proxy)
				body := retryRequest
				switch tc.name {
				case "previous response":
					body = `{"previous_response_id":"old",` + body[1:]
				case "conversation":
					body = `{"conversation":"old",` + body[1:]
				}
				start := time.Now()
				w := f.serve(contResponsesReq(body))
				require.Equal(t, len(tc.ids), gets)
				requireCapacityFlow(t, q, flow, tc.ids)
				for _, d := range limits {
					require.Equal(t, start.Add(f.cfg.UpstreamStreamTimeout), d)
				}
				if len(tc.ids) > 1 {
					require.GreaterOrEqual(t, time.Since(start), 5*time.Second)
					require.Less(t, time.Since(start), 6*time.Second)
				} else if tc.name != "expired" {
					require.Zero(t, time.Since(start))
				}
				status := 429
				if tc.success != 0 {
					status = 200
					require.Equal(t, 1, posts)
					require.NotContains(t, w.Body.String(), capacityMessage)
				} else {
					require.Zero(t, posts)
				}
				require.Equal(t, status, w.Code)
				row := f.drain(t, gets-posts, status)
				require.Equal(t, tc.ids[gets-1], row.AccountID)
				for i, a := range f.attempts.snapshot() {
					require.Equal(t, row.RequestID, a.RequestID)
					require.EqualValues(t, i+1, a.Ordinal)
					require.Equal(t, tc.ids[i], a.AccountID)
					require.Equal(t, 429, a.StatusCode)
				}
			})
		})
	}
}

func TestCapacityOrderedWait(t *testing.T) {
	for _, tc := range []struct {
		name             string
		status, attempts int
	}{
		{"disabled", 429, 1}, {"full", 429, 1}, {"short", 429, 1}, {"busy", 429, 1},
		{"health", 429, 1}, {"identity", 429, 1}, {"revoked", 403, 1}, {"price", 402, 1},
		{"cancel", 499, 1}, {"shutdown", 503, 1},
		{"second", 429, 3}, {"second full", 429, 2}, {"second deadline", 429, 2},
		{"second cancel", 499, 2}, {"second shutdown", 503, 2}, {"second revoked", 403, 2},
		{"immediate revoked", 403, 2}, {"expired before B", 429, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					calls++
					hint := ""
					if calls == 2 && tc.name != "immediate revoked" {
						hint = "7"
					}
					return capacityReply(r, capacityBody, hint), nil
				}), domain.CodexResponsesTransportWS, 3, true)
				q, flow := wireObserverHarness(t, f.Proxy)
				revoke := func() {
					m := activeKey(1, 1, 10)
					m.GroupEntitled = false
					f.auth.Upsert("ck-1", m)
				}
				var other *admission.Ticket
				var recorded time.Time
				switch tc.name {
				case "disabled":
					f.waiting = nil
				case "full":
					other = f.waiting.Begin(1, 1, 1, 1, 17)
					require.NotNil(t, other)
				case "short":
					f.cfg.UpstreamStreamTimeout = 5 * time.Second
				case "price":
					f.bill = &BillingHooks{Resolver: &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricing()}, failFrom: 2}}
				case "second deadline":
					f.cfg.UpstreamStreamTimeout = 12 * time.Second
				}
				f.SetAttemptLogs(retryInterrupt{&f.attempts, func() {
					if calls == 2 {
						switch tc.name {
						case "immediate revoked":
							revoke()
						case "second full":
							other = f.waiting.Begin(1, 1, 1, 1, 17)
						case "expired before B":
							<-time.After(8 * time.Second)
							recorded = time.Now()
						}
					}
				}})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				result := make(chan *httptest.ResponseRecorder, 1)
				go func() { result <- f.serve(contResponsesReq(retryRequest).WithContext(ctx)) }()
				var release func()
				if tc.name != "disabled" && tc.name != "full" && tc.name != "short" {
					synctest.Wait()
					n, charge := f.waiting.Depth()
					require.Equal(t, 1, n)
					require.GreaterOrEqual(t, charge, len(retryRequest)+len(capacityBody))
					if tc.name == "second" || tc.name == "second cancel" || tc.name == "second shutdown" || tc.name == "second revoked" {
						<-time.After(6 * time.Second)
						synctest.Wait()
						require.Equal(t, 2, calls)
						requireGateDepth(t, f.Proxy, 1, charge) // same refusal, never charge A twice
					}
					require.EqualValues(t, 1, f.auth.InFlightUsers()[1])
					require.EqualValues(t, 1, f.auth.gate.store.Load().keys[1].Load())
					require.Zero(t, q.GlobalInflight())
					for _, a := range f.accounts {
						ri, ok := f.sched.Runtime(a.ID)
						require.True(t, ok)
						require.Zero(t, ri.Concurrency)
					}
					switch tc.name {
					case "busy":
						sel, _ := f.hold(t, domain.FormatOpenAIResponses)
						require.EqualValues(t, 1, sel.AccountID)
						release = sel.Handle.Release
					case "health":
						f.sched.FailAccount(1)
					case "identity":
						changed := *f.accounts[0]
						changed.IdentityRevision++
						changed.LifecycleRevision++
						f.accounts[0] = &changed
						f.reload(t)
					case "revoked", "second revoked":
						revoke()
					case "cancel", "second cancel":
						cancel()
					case "shutdown", "second shutdown":
						f.StopAdmission()
					}
				}
				w := <-result
				if release != nil {
					release()
				}
				if tc.name == "second full" || tc.name == "full" {
					require.NotNil(t, other)
					requireGateDepth(t, f.Proxy, 1, 17)
					other.Close()
				}
				if tc.name == "expired before B" {
					require.Equal(t, recorded, time.Now())
				}
				require.Equal(t, tc.attempts, calls)
				if tc.status != 499 {
					require.Equal(t, tc.status, w.Code)
				}
				requireCapacityFlow(t, q, flow, []int64{1, 1, 2}[:tc.attempts])
				if tc.attempts == 1 {
					requireCapacityHealth(t, f)
				}
				f.drain(t, tc.attempts, tc.status)
			})
		})
	}
}

func TestCapacityOrderedSuccessor(t *testing.T) {
	for _, tc := range []struct {
		name, raw             string
		status, stored, calls int
	}{
		{"upgrade", "\t{ } \n", 429, 429, 3}, {"empty", "", 502, 503, 2},
		{"no body", "", 502, 503, 2}, {"short", `{}`, 502, 503, 2}, {"nonempty", `{"error":{}}`, 502, 503, 2},
		{"denied", `{}`, 502, 503, 2}, {"mapped", `{}`, 502, 502, 2},
		{"POST 503", `{}`, 502, 503, 2}, {"foreign read", `{}`, 502, 503, 2},
		{"A2 correction", reasoningRejection, 400, 400, 2}, {"B correction", reasoningRejection, 400, 400, 3},
		{"A2 quota", codexWSQuotaNoStatusFrame, 429, 429, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var gets, posts int
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodPost {
						posts++
						_ = r.Body.Close()
						switch tc.name {
						case "A2 correction", "B correction":
							return reasoningReply(r, 400, tc.raw), nil
						case "foreign read":
							resp := reasoningReply(r, 200, "")
							resp.Body = io.NopCloser(iotest.ErrReader(sdkbridge.NewEnvelopeError(503, `{}`, nil)))
							return resp, nil
						}
						return reasoningReply(r, 503, tc.raw), nil
					}
					gets++
					if gets == 1 || gets == 2 && tc.name == "B correction" || gets > 2 && tc.name != "B correction" {
						return capacityReply(r, capacityBody, ""), nil
					}
					resp := reasoningReply(r, 503, tc.raw)
					switch tc.name {
					case "upgrade":
						resp.Header.Set("Retry-After", "2")
					case "denied":
						resp.Header.Set("X-Should-Retry", "false")
					case "no body":
						resp.Body = http.NoBody
					case "short":
						resp.ContentLength++
					case "mapped":
						resp.StatusCode = 201
					case "A2 quota":
						resp.StatusCode = 429
					case "POST 503", "foreign read", "A2 correction", "B correction":
						return reasoningReply(r, 426, `{}`), nil
					}
					return resp, nil
				}), domain.CodexResponsesTransportWS, 4, true)
				f.cfg.FailoverAttempts = 8
				q, flow := wireObserverHarness(t, f.Proxy)
				start := time.Now()
				w := f.serve(contResponsesReq(reasoningRequest(true)))
				require.Equal(t, tc.calls, gets)
				require.Equal(t, tc.status, w.Code)
				if tc.name == "upgrade" {
					require.GreaterOrEqual(t, time.Since(start), 7*time.Second)
					require.Less(t, time.Since(start), 9*time.Second)
				}
				if tc.name == "POST 503" || tc.name == "foreign read" || strings.HasSuffix(tc.name, "correction") {
					require.Equal(t, 1, posts)
				} else {
					require.Zero(t, posts)
				}
				requireCapacityFlow(t, q, flow, []int64{1, 1, 2}[:tc.calls])
				f.drain(t, tc.calls, tc.stored)
			})
		})
	}
}

func TestCapacityOrderedSingleSubmit(t *testing.T) {
	custom := domain.Rule{Name: "size", Enabled: true, Priority: 1,
		When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: new(400), ErrorMessageContains: new("request too large")},
		Then: domain.RuleThen{ResponseCode: new(413), CustomMessage: new("size rejected"), FailAccount: true}}
	for _, tc := range []struct {
		name      string
		hop, lane int
		seed      bool
		rules     []domain.Rule
		status    int
	}{
		{"A2 default", 2, 0, true, nil, 400}, {"B default", 3, 1, true, nil, 400},
		{"A2 no match", 2, 1, false, nil, 502}, {"B custom", 3, 0, false, []domain.Rule{custom, {Name: "pass", Enabled: true, Priority: 2, When: domain.RuleWhen{Kind: new("429")}}}, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, ws := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
			ws.prewarmScript, ws.prewarmScriptLimit = []string{orderedWarm}, tc.hop-1
			local := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
			posts := 0
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					posts++
					_ = r.Body.Close()
					return reasoningReply(r, 200, sseData("", responsesWSCompletedFrame)), nil
				}
				return local.RoundTrip(r)
			}), domain.CodexResponsesTransportWS, 3, tc.seed, tc.rules...)
			f.cfg.FailoverAttempts = 8
			q, flow := wireObserverHarness(t, f.Proxy)
			before := sdkbridge.WSFallbackStatsSnapshot()
			w := rejectionLanes(true)[tc.lane].serve(f)
			require.Equal(t, [4]int{tc.hop, tc.hop, 1, 0}, [4]int{ws.upgradesN(), len(ws.prewarmsSnapshot()), len(ws.framesSnapshot()), posts})
			require.Equal(t, before, sdkbridge.WSFallbackStatsSnapshot())
			require.Equal(t, tc.status, w.Code)
			requireCapacityFlow(t, q, flow, []int64{1, 1, 2}[:tc.hop])
			row := f.drain(t, tc.hop, 400)
			require.Equal(t, domain.Err4xx, row.ErrorType)
			require.Equal(t, "request too large", *row.ErrorMessage)
			a := f.attempts.snapshot()[tc.hop-1]
			require.Equal(t, 400, a.StatusCode)
			require.Equal(t, "upstream_responded", *a.CommitState)
			f.sched.FlushRules()
			if tc.status == 413 {
				require.Contains(t, w.Body.String(), "size rejected")
				require.Equal(t, []int64{2}, f.health.fail)
			} else {
				require.Empty(t, f.health.fail)
				for _, ev := range f.health.throttles() {
					require.Equal(t, rule.Kind429, ev.kind)
				}
			}
		})
	}
}

func TestCapacityOrderedSuccessorWire(t *testing.T) {
	t.Run("after correction", func(t *testing.T) {
		up, ws := newCodexWSScriptUpstream(t, `{"type":"error","status":400,`+reasoningRejection[1:])
		local := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
		gets := 0
		f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			gets++
			if gets == 1 {
				return local.RoundTrip(r)
			}
			return capacityReply(r, capacityBody, ""), nil
		}), domain.CodexResponsesTransportWS, 3, true)
		q, flow := wireObserverHarness(t, f.Proxy)
		w := f.serve(contResponsesReq(reasoningRequest(true)))
		require.Equal(t, 429, w.Code)
		require.Equal(t, 2, gets)
		require.Len(t, ws.framesSnapshot(), 1)
		requireCapacityFlow(t, q, flow, []int64{1, 1})
		require.True(t, flow.snapshot()[0].RevisedInput)
		f.drain(t, 2, 429)
	})
	t.Run("business 503", func(t *testing.T) {
		up, ws := newCodexWSScriptUpstream(t, `{"type":"error","status":503,"error":{"message":"unavailable"}}`)
		ws.prewarmScript, ws.prewarmScriptLimit = []string{orderedWarm}, 1
		f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportWS, 3, true)
		q, flow := wireObserverHarness(t, f.Proxy)
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 2, ws.upgradesN())
		require.Len(t, ws.framesSnapshot(), 1)
		require.Equal(t, 502, w.Code)
		requireCapacityFlow(t, q, flow, []int64{1, 1})
		f.drain(t, 2, 503)
	})
	t.Run("upgrade 503 and owner change", func(t *testing.T) {
		mr := miniredis.RunT(t)
		book := newMiniredisBook(t, mr)
		seed, _ := newConvUpstream(t)
		a := convTestAcc{id: 1, domain: "shared", maxConc: 1}
		prior := newConvTestProxy(t, seed.URL, convTestOpts{book: book, accs: []convTestAcc{a}})
		body, header := reasoningRequest(true), convHdr("synthetic-ordered")
		code, _ := postConv(t, prior, "ck-1", body, header)
		require.Equal(t, 200, code)
		flushBook(t, book)
		key := sdkbridge.TurnRecordKey("shared", 1, "synthetic-ordered", []byte(body))
		require.Equal(t, "ts-0", mr.HGet(key, "ts"))
		var winner convUpstream
		dials := make(chan http.Header, 4)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				winner.serve(w, r)
				return
			}
			dials <- r.Header.Clone()
			if len(dials) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(429)
				_, _ = io.WriteString(w, capacityBody)
				return
			}
			w.WriteHeader(503)
			_, _ = io.WriteString(w, `{}`)
		}))
		defer up.Close()
		a.transport = domain.CodexResponsesTransportWS
		b := convTestAcc{id: 2, domain: a.domain, transport: domain.CodexResponsesTransportHTTP}
		p := newConvTestProxy(t, up.URL, convTestOpts{book: book, accs: []convTestAcc{a, b}, order: []int64{1, 2}})
		p.cfg.FailoverAttempts, p.waiting = 8, admission.New(2)
		q, flow := wireObserverHarness(t, p)
		w := postConvRecorder(t, p, "ck-1", body, header)
		require.Equal(t, 200, w.Code)
		require.Equal(t, "http", w.Header().Get(headerUpstreamTransport))
		requireCapacityFlow(t, q, flow, []int64{1, 1, 2})
		require.Len(t, dials, 2)
		for range 2 {
			h := <-dials
			require.Equal(t, "Bearer pat-1", h.Get("Authorization"))
		}
		require.Equal(t, 1, winner.n())
		wire := winner.wire(t, 0)
		id := wire.identity(0)
		require.Equal(t, "Bearer pat-2", id.auth)
		require.Empty(t, id.turnState)
		require.Empty(t, id.metaTurnState)
		require.True(t, reasoningShape(wire.body, false))
	})
}

func TestCapacityOrderedCrossProvider(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var methods []string
		rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			methods = append(methods, r.Method)
			if r.Method == http.MethodGet {
				return capacityReply(r, capacityBody, ""), nil
			}
			defer r.Body.Close()
			require.Equal(t, "Bearer fixture", r.Header.Get("Authorization"))
			require.True(t, reasoningShape(readFakeUpstreamBody(r), false))
			return reasoningReply(r, 200, sseData("", responsesWSCompletedFrame)), nil
		})
		f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 2, true)
		f.staticSecond(t, rt)
		q, flow := wireObserverHarness(t, f.Proxy)
		w := httptest.NewRecorder()
		w.Header().Set("X-Request-Id", "public")
		AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(reasoningRequest(true)))
		require.Equal(t, 200, w.Code)
		require.Equal(t, []string{"GET", "GET", "POST"}, methods)
		require.Empty(t, w.Result().Header.Get(headerUpstreamTransport))
		require.Equal(t, "public", w.Result().Header.Get("X-Request-Id"))
		requireCapacityFlow(t, q, flow, []int64{1, 1, 2})
		f.drain(t, 2, 200)
	})
}

func TestCapacityOrderedSingleSubmitPOST(t *testing.T) {
	refresh := newCodexWSRefreshMock(t, codexUpStep{status: 200, body: `{"access_token":"updated","expires_in":3600}`})
	for _, tc := range []struct {
		name         string
		hop          int
		httpB, fatal bool
	}{
		{"A2 fallback", 2, false, false}, {"B fallback", 3, false, false}, {"B HTTP", 3, true, false}, {"A2 fatal", 2, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var gets, posts, refreshes int
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet {
						gets++
						if gets < tc.hop {
							return capacityReply(r, capacityBody, ""), nil
						}
						return reasoningReply(r, 426, `{}`), nil
					}
					_ = r.Body.Close()
					if !strings.HasSuffix(r.URL.Path, "/responses") {
						refreshes++
						return reasoningReply(r, 200, `{"access_token":"updated","expires_in":3600}`), nil
					}
					posts++
					if tc.fatal {
						return reasoningReply(r, 401, `{"error":{"code":"token_invalidated"}}`), nil
					}
					return reasoningReply(r, 401, `{"error":{"message":"unauthorized"}}`), nil
				}), domain.CodexResponsesTransportWS, 3, true)
				f.cfg.FailoverAttempts = 8
				before := sdkbridge.WSFallbackStatsSnapshot()
				wantGets := tc.hop
				if tc.httpB {
					tpl := *f.accounts[1].Template
					tpl.ID, tpl.CodexResponsesTransport = 2, domain.CodexResponsesTransportHTTP
					f.accounts[1].TemplateID, f.accounts[1].Template = 2, &tpl
					f.reload(t)
					pinWSRoute(f.Proxy, 1, 2, 3)
					wantGets--
				} else {
					before.Upgrade426++
				}
				q, flow := wireObserverHarness(t, f.Proxy)
				w := rejectionLanes(true)[1].serve(f)
				require.Equal(t, [3]int{wantGets, 1, 0}, [3]int{gets, posts, refreshes + refresh.callsN()})
				require.Equal(t, 502, w.Code)
				require.Equal(t, before, sdkbridge.WSFallbackStatsSnapshot())
				requireCapacityFlow(t, q, flow, []int64{1, 1, 2}[:tc.hop])
				if tc.fatal {
					require.Equal(t, 1, recorderCalls(&f.failures))
					us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
					require.Empty(t, us)
					require.Len(t, es, 2) // account audit and exhausted request
					require.Len(t, f.attempts.snapshot(), tc.hop)
					f.requireReleased(t)
				} else {
					require.Zero(t, recorderCalls(&f.failures))
					f.drain(t, tc.hop, 401)
				}
			})
		})
	}
}

func TestCapacityOrderedHalfOpen(t *testing.T) {
	up, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: 429, body: capacityBody})
	mr := miniredis.RunT(t)
	ext := codexPATExt(11, "fixture-2")
	other := &domain.Account{ID: 11, TemplateID: 2, Enabled: true, IdentityRevision: 1, LifecycleRevision: 1, FailureEpoch: 1, MaxConcurrency: 1, Ext: ext,
		Template: &domain.Template{ID: 2, Name: "other", CredentialType: ext.CredentialType, CodexResponsesTransport: domain.CodexResponsesTransportWS, Models: []string{"gpt-4o"}, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}}}
	f, hr := halfOpenProxy(t, mr, up.URL, domain.CodexResponsesTransportWS, other)
	f.waiting = admission.New(2)
	pinWSRoute(f.Proxy, 10)
	suspendForReview(t, mr, f)
	pinWSRoute(f.Proxy, 10, 11)
	w := f.serve(contResponsesReq(retryRequest))
	require.Equal(t, 429, w.Code)
	require.Equal(t, 1, calls.callsN())
	require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
	stage, _, _ := reviewRecord(t, hr)
	require.Positive(t, stage)
	f.drain(t, 1, 429)
}
