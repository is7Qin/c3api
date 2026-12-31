// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/quality"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

const (
	capacityMessage = "Codex is at capacity, please try again later"
	capacityBody    = `{"error":{"message":"` + capacityMessage + `","code":"rate_limit_exceeded","type":"rate_limit_error"}}`
)

func capacityReply(r *http.Request, raw, hint string) *http.Response {
	resp := reasoningReply(r, 429, raw)
	resp.Header.Set("Content-Type", "application/json")
	if hint != "" {
		resp.Header.Set("Retry-After", hint)
	}
	return resp
}

func requireCapacityFlow(t *testing.T, q *quality.Recorder, flow *flowCapture, want []int64) {
	t.Helper()
	out := flow.snapshot()
	require.Len(t, out, len(want))
	for i, o := range out {
		require.NoError(t, o.Validate())
		require.EqualValues(t, i+1, o.Ordinal)
		require.Equal(t, want[i], o.AccountID)
		if i == 0 {
			require.Nil(t, o.PreviousAttemptID)
		} else {
			require.NotEqual(t, out[i-1].ID, o.ID)
			require.Equal(t, &out[i-1].ID, o.PreviousAttemptID)
		}
	}
	edges := collectFlowRows(q)
	require.Len(t, edges, len(want))
	for _, edge := range edges {
		i := int(edge.Ordinal) - 1
		require.Equal(t, i == len(want)-1, edge.IsTerminal)
		reason := "initial"
		if i > 0 {
			require.Equal(t, &want[i-1], edge.PreviousAccountID)
			reason = "failover"
			if want[i] == want[i-1] {
				reason = "retry"
			}
		}
		require.Equal(t, reason, edge.TransitionReason)
	}
	require.Zero(t, q.GlobalInflight())
}

func requireCapacityHealth(t *testing.T, f *retryFixture, want ...int64) {
	t.Helper()
	f.sched.FlushRules()
	var got []int64
	for _, event := range f.health.throttles() {
		require.Equal(t, rule.Kind429, event.kind)
		got = append(got, event.accountID)
	}
	require.Equal(t, want, got)
}

func TestCapacityHalfOpen(t *testing.T) {
	up, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: 429, body: capacityBody})
	mr := miniredis.RunT(t)
	f, hr := halfOpenProxy(t, mr, up.URL, domain.CodexResponsesTransportHTTP)
	f.waiting = admission.New(2)
	suspendForReview(t, mr, f)
	w := f.serve(contResponsesReq(retryRequest))
	require.Equal(t, 429, w.Code)
	require.Equal(t, 1, calls.callsN())
	require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
	stage, _, _ := reviewRecord(t, hr)
	require.Positive(t, stage)
	f.drain(t, 1, 429)
}

func TestCapacityDirectEvidence(t *testing.T) {
	const event = `{"type":"error","status":429,` + `"error":{"message":"` + capacityMessage + `","code":"rate_limit_exceeded"}}`
	for _, tc := range []struct {
		name, raw     string
		want, actions int
	}{
		{"missing selectors", `{"error":{"message":"` + capacityMessage + `"}}`, 2, 1},
		{"near miss", strings.Replace(capacityBody, capacityMessage, capacityMessage+".", 1), 1, 1},
		{"unknown code", strings.Replace(capacityBody, "rate_limit_exceeded", "unknown", 1), 1, 1},
		{"duplicate", strings.Replace(capacityBody, `"code"`, `"code":null,"code"`, 1), 1, 1},
		{"mixed", strings.Replace(capacityBody, "rate_limit_error", "invalid_prompt", 1), 1, 1},
		{"truncated", capacityBody[:len(capacityBody)-1], 1, 1},
		{"quota code", strings.Replace(capacityBody, "rate_limit_exceeded", "usage_limit_reached", 1), 1, 0},
		{"quota type", `{"error":{"message":"` + capacityMessage + `","type":"usage_limit_reached"}}`, 1, 0},
		{"conflicting type", strings.Replace(capacityBody, "rate_limit_error", "usage_limit_reached", 1), 1, 1},
		{"wrong face", capacityBody, 1, 1},
		{"raw sse", event, 1, 1},
		{"aggregate sse", event, 1, 1},
		{"budget", capacityBody, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					calls++
					_ = r.Body.Close()
					if strings.HasSuffix(tc.name, "sse") {
						return reasoningReply(r, 200, sseData("error", tc.raw)), nil
					}
					if tc.name == "budget" {
						<-r.Context().Done()
					}
					return capacityReply(r, tc.raw, ""), nil
				}), domain.CodexResponsesTransportHTTP, 1, true)
				if tc.name == "wrong face" {
					f.useSIWC(t)
				}
				start := time.Now()
				w := rejectionLanes(tc.name != "aggregate sse")[0].serve(f)
				require.Equal(t, tc.want, calls)
				if tc.want == 1 && tc.name != "budget" {
					require.Zero(t, time.Since(start))
				}
				status, stored := 429, 429
				if tc.name == "aggregate sse" {
					// A truncated aggregate without response.completed has no HTTP rejection status.
					status, stored = 502, 0
				}
				require.Equal(t, status, w.Code)
				f.drain(t, calls, stored)
				f.sched.FlushRules()
				require.Equal(t, tc.actions, f.health.throttleCount())
			})
		})
	}
}

func TestCapacityBorrowedFailure(t *testing.T) {
	for _, phase := range []string{"transport", "wrapped", "raw read", "converted read"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var prior error
				posts := 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet {
						return capacityReply(r, capacityBody, "2"), nil
					}
					posts++
					_ = r.Body.Close()
					switch phase {
					case "transport":
						return nil, prior
					case "wrapped":
						return nil, fmt.Errorf("prior: %w", prior)
					}
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(iotest.ErrReader(prior)), ContentLength: -1}, nil
				}), domain.CodexResponsesTransportHTTP, 1, true)
				_, old := f.streamFailure(t, domain.CodexResponsesTransportWS)
				require.Equal(t, 429, statusOf(old))
				prior = withCallAdvice(old, sdkbridge.ResponsesRetryAdvice(old), capacityLegacy)
				if phase == "transport" {
					prior = old
				}
				lane := 0
				if phase == "converted read" {
					lane = 1
				}
				start := time.Now()
				w := rejectionLanes(true)[lane].serve(f)
				require.Equal(t, 1, posts)
				require.Zero(t, time.Since(start))
				require.NotEqual(t, "2", w.Header().Get("Retry-After"))
				f.requireReleased(t)
			})
		})
	}
}

func TestCapacityEgress(t *testing.T) {
	testCapacityEgress(t, domain.CodexResponsesTransportHTTP)
}

func TestCapacityOrderedWaitEgress(t *testing.T) {
	testCapacityEgress(t, domain.CodexResponsesTransportWS)
}

func testCapacityEgress(t *testing.T, transport domain.CodexResponsesTransport) {
	for _, tc := range []struct {
		name  string
		slots int
		ports []string
	}{
		{"named", 1, []string{"7007", "7007", "7009"}},
		{"multi", 1, []string{"7007", "7007", "7009"}},
		{"slot rotates", 2, []string{"7008"}},
		{"changed spec", 1, []string{"7007"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tr := &retryLineTransport{post: func(r *http.Request) *http.Response {
					if r.Body != nil {
						_ = r.Body.Close()
					}
					return capacityReply(r, capacityBody, "")
				}}
				f := newRetryFixture(t, tr, transport, 2, true)
				lines := []*domain.Proxy{{ID: 7, Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 7007, Enabled: true}, {ID: 8, Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 7008, Enabled: true}, {ID: 9, Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 7009, Enabled: true}}
				f.accounts[0].MaxConcurrency = tc.slots
				if tc.name == "named" {
					bindEgressLines(f.accounts[0], lines[:1])
				} else {
					bindEgressLines(f.accounts[0], lines[:2])
				}
				bindEgressLines(f.accounts[1], lines[2:])
				f.reload(t)
				pinWSRoute(f.Proxy, 1, 2)
				res := make(chan *httptest.ResponseRecorder, 1)
				go func() { res <- f.serve(contResponsesReq(retryRequest)) }()
				synctest.Wait()
				n, _ := f.waiting.Depth()
				require.Equal(t, 1, n)
				if tc.name == "changed spec" {
					changed := *lines[0]
					changed.Port++
					f.accounts[0].Proxy = &changed
					f.reload(t)
				}
				w := <-res
				require.Equal(t, 429, w.Code)
				require.Equal(t, tc.ports, tr.ports)
				row := f.drain(t, len(tc.ports), 429)
				require.EqualValues(t, len(tc.ports), *row.AttemptOrdinal)
				if len(tc.ports) == 1 {
					requireCapacityHealth(t, f)
				} else {
					requireCapacityHealth(t, f, 1, 2)
				}
			})
		})
	}
}

func TestCapacityIdentity(t *testing.T) {
	ids := make(chan convIdentity, domain.MaxFailoverAttempts)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wire := convWire{header: r.Header, body: readFakeUpstreamBody(r)}
		ids <- wire.identity(0)
		if len(ids) == 1 {
			w.Header().Set("Retry-After", "1")
		}
		w.WriteHeader(429)
		_, _ = io.WriteString(w, capacityBody)
	}))
	defer up.Close()
	f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportHTTP, 2, true)
	f.conversations = newMiniredisBook(t, miniredis.RunT(t))
	f.accounts[0].CacheDomain, f.accounts[1].CacheDomain = new("domain-a"), new("domain-b")
	f.reload(t)
	pinWSRoute(f.Proxy, 1, 2)
	r := contResponsesReq(retryRequest)
	r.Header.Set("Thread-Id", "synthetic-thread")
	w := f.serve(r)
	require.Equal(t, 429, w.Code)
	f.drain(t, 3, 429)
	require.Len(t, ids, 3)
	a, b, c := <-ids, <-ids, <-ids
	for i, id := range []convIdentity{a, b, c} {
		require.True(t, id.auth != "" && id.threadHdr != "" && id.sessionHdr != "" && id.promptCacheKey != "" && id.threadHdr != "synthetic-thread", "dispatch %d must send a synthesized identity", i+1)
	}
	require.True(t, a.auth == b.auth && a.threadHdr == b.threadHdr && a.sessionHdr == b.sessionHdr && a.promptCacheKey == b.promptCacheKey, "same account must use the same book identity")
	require.True(t, b.auth != c.auth && b.threadHdr != c.threadHdr && b.sessionHdr != c.sessionHdr && b.promptCacheKey != c.promptCacheKey, "B must derive its own cache-domain identity")
}

func TestCapacityRules(t *testing.T) {
	for _, tc := range []struct {
		name                string
		ids, throttle, fail []int64
		submitted           int
	}{
		{"renamed", []int64{1}, []int64{1}, nil, 1},
		{"edited", []int64{1}, []int64{1}, nil, 1},
		{"window", []int64{1}, nil, nil, 1},
		{"fail", []int64{1}, nil, []int64{1}, 1},
		{"pass", []int64{1, 1, 2}, nil, nil, 0},
		{"reload after A1", []int64{1, 1, 2}, nil, []int64{1, 2}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}
				f := &retryFixture{}
				re := rule.New(rule.Config{}, store, nil, &f.health, nil)
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					raw := capacityBody
					if tc.name == "reload after A1" {
						raw = strings.Replace(retryTurn, "busy", capacityMessage, 1)
					}
					return capacityReply(r, raw, ""), nil
				})
				accounts := 2
				if tc.name == "reload after A1" {
					accounts = 4
				}
				f.setupRetry(t, rt, domain.CodexResponsesTransportWS, accounts, nil, re)
				f.cfg.FailoverAttempts = 8
				change := func() {
					for id, r := range store.rules {
						if r.Name != "seed-429" {
							continue
						}
						switch tc.name {
						case "renamed":
							r.Name = "custom"
						case "edited":
							r.Priority++
						case "window":
							r.When.WindowSeconds, r.When.Count429GE = new(30), new(2)
						case "pass":
							r.Then = domain.RuleThen{CustomMessage: new("wait elsewhere"), ResponseCode: new(503)}
						case "fail", "reload after A1":
							r.Then = domain.RuleThen{FailAccount: true, CustomMessage: new("wait elsewhere"), ResponseCode: new(503)}
						}
						store.rules[id] = r
						require.NoError(t, re.Reload(t.Context()))
						return
					}
					t.Fatal("429 seed missing")
				}
				if tc.name != "reload after A1" {
					change()
				}
				q, flow := wireObserverHarness(t, f.Proxy)
				start := time.Now()
				res := make(chan *httptest.ResponseRecorder, 1)
				go func() { res <- f.serve(contResponsesReq(retryRequest)) }()
				if tc.name == "reload after A1" {
					synctest.Wait()
					n, _ := f.waiting.Depth()
					require.Equal(t, 1, n)
					require.Zero(t, f.sched.RuleEventsSubmitted())
					change()
				}
				w := <-res
				if len(tc.ids) == 3 {
					require.GreaterOrEqual(t, time.Since(start), 5*time.Second)
					require.Less(t, time.Since(start), 6*time.Second)
				} else {
					require.Zero(t, time.Since(start))
				}
				if tc.name == "pass" || len(tc.fail) != 0 {
					require.Equal(t, 503, w.Code)
					require.Empty(t, w.Header().Get("Retry-After"))
					require.Contains(t, w.Body.String(), "wait elsewhere")
				} else {
					require.Equal(t, 429, w.Code)
				}
				requireCapacityFlow(t, q, flow, tc.ids)
				require.EqualValues(t, tc.submitted, f.sched.RuleEventsSubmitted())
				requireCapacityHealth(t, f, tc.throttle...)
				require.Equal(t, tc.fail, f.health.fail)
				f.drain(t, len(tc.ids), 429)
			})
		})
	}
}

func TestCapacitySuccessor(t *testing.T) {
	for _, tc := range []struct {
		name, firstHint, lastHint string
		ids                       []int64
	}{
		{"future", "2", "1", []int64{1, 1, 2}},
		{"invalid", "2", "1", []int64{1, 1}},
		{"expired", "Fri, 01 Jan 1999 00:00:00 GMT", "1", []int64{1, 1, 2}},
		{"expired before scheduling", "1", "1", []int64{1, 1, 2}},
		{"ordinary with hint", "0", "7", []int64{1, 1}},
		{"restricted", "", "1", []int64{1, 1}},
		{"different 5xx", "", "1", []int64{1, 1, 2}},
		{"different B", "", "", []int64{1, 1, 2}},
		{"late first", "", "1", []int64{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					calls++
					switch {
					case tc.name == "late first" && calls == 1, tc.name == "different 5xx" && calls == 2, tc.name == "different B" && calls == 3:
						return reasoningReply(r, 503, `{}`), nil
					case calls == 1:
						return capacityReply(r, capacityBody, tc.firstHint), nil
					case calls == 2:
						switch tc.name {
						case "ordinary with hint":
							return capacityReply(r, strings.Replace(capacityBody, capacityMessage, "unrelated", 1), "7"), nil
						case "restricted":
							return retryRefusal(r, ""), nil
						case "future":
							return capacityReply(r, capacityBody, "7"), nil
						case "invalid":
							return capacityReply(r, capacityBody, "-2"), nil
						case "expired":
							return capacityReply(r, capacityBody, tc.firstHint), nil
						}
					}
					return capacityReply(r, capacityBody, ""), nil
				}), domain.CodexResponsesTransportWS, 4, true)
				f.cfg.FailoverAttempts = 8
				q, flow := wireObserverHarness(t, f.Proxy)
				start := time.Now()
				if tc.name == "expired before scheduling" {
					f.SetAttemptLogs(retryInterrupt{&f.attempts, func() {
						if calls == 1 {
							<-time.After(2 * time.Second)
							start = time.Now()
						}
					}})
				}
				w := f.serve(contResponsesReq(retryRequest))
				requireCapacityFlow(t, q, flow, tc.ids)
				switch tc.name {
				case "late first":
					require.Zero(t, time.Since(start))
				case "future":
					require.GreaterOrEqual(t, time.Since(start), 9*time.Second)
					require.Less(t, time.Since(start), 11*time.Second)
				case "invalid":
					require.GreaterOrEqual(t, time.Since(start), 2*time.Second)
					require.Less(t, time.Since(start), 3*time.Second)
				default:
					require.GreaterOrEqual(t, time.Since(start), 5*time.Second)
					require.Less(t, time.Since(start), 6*time.Second)
				}
				status, stored := 429, 429
				if tc.name == "different B" {
					status, stored = 502, 503
				}
				require.Equal(t, status, w.Code)
				require.Equal(t, tc.lastHint, w.Header().Get("Retry-After"))
				f.drain(t, len(tc.ids), stored)
				f.sched.FlushRules()
				events := f.health.throttles()
				first := 1
				if tc.name == "late first" {
					first = 0
				}
				require.Len(t, events, len(tc.ids)-first)
				for i, e := range events {
					require.Equal(t, tc.ids[i+first], e.accountID)
				}
			})
		})
	}
}

func TestCapacityWaitMiss(t *testing.T) {
	for _, tc := range []struct {
		name, hint, finalHint string
		want                  int
		ids, punished         []int64
	}{
		{"disabled", "", "", 200, []int64{1, 2}, nil},
		{"full", "", "", 200, []int64{1, 2}, nil},
		{"short", "", "", 200, []int64{1, 2}, nil},
		{"full B refused", "", "9", 429, []int64{1, 2}, []int64{2}},
		{"disabled hinted", "2", "2", 429, []int64{1}, nil},
		{"full hinted", "2", "2", 429, []int64{1}, nil},
		{"short hinted", "4", "4", 429, []int64{1}, nil},
		{"over cap", "11", "11", 429, []int64{1}, nil},
		{"invalid", "-1", "1", 429, []int64{1}, []int64{1}},
		{"expired during recording", "", "1", 429, []int64{1}, nil},
		{"disabled key revoked", "", "", 403, []int64{1}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var deadlines []time.Time
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					_ = r.Body.Close()
					d, _ := r.Context().Deadline()
					deadlines = append(deadlines, d)
					if len(deadlines) == 1 {
						<-time.After(time.Second)
						return capacityReply(r, capacityBody, tc.hint), nil
					}
					if tc.name == "full B refused" {
						return capacityReply(r, capacityBody, "9"), nil
					}
					return reasoningReply(r, 200, sseData("", responsesWSCompletedFrame)), nil
				}), domain.CodexResponsesTransportHTTP, 3, true)
				f.cfg.FailoverAttempts = 8
				q, flow := wireObserverHarness(t, f.Proxy)
				switch {
				case strings.HasPrefix(tc.name, "disabled"):
					f.waiting = nil
					if tc.want == 403 {
						f.SetAttemptLogs(retryInterrupt{&f.attempts, func() {
							m := activeKey(1, 1, 10)
							m.GroupEntitled = false
							f.auth.Upsert("ck-1", m)
						}})
					}
				case strings.HasPrefix(tc.name, "short"):
					f.cfg.UpstreamStreamTimeout = 5 * time.Second
				case tc.name == "expired during recording":
					f.SetAttemptLogs(retryInterrupt{&f.attempts, func() { <-time.After(19 * time.Second) }})
				}
				var other *admission.Ticket
				if strings.HasPrefix(tc.name, "full") {
					other = f.waiting.Begin(1, 1, 1, 1, 17)
					require.NotNil(t, other)
				}
				start := time.Now()
				w := f.serve(contResponsesReq(retryRequest))
				if other != nil {
					requireGateDepth(t, f.Proxy, 1, 17)
					other.Close()
				}
				if tc.name != "expired during recording" {
					require.Equal(t, time.Second, time.Since(start))
				}
				require.Equal(t, tc.want, w.Code)
				require.Equal(t, tc.finalHint, w.Header().Get("Retry-After"))
				require.Len(t, deadlines, len(tc.ids))
				for _, deadline := range deadlines {
					require.Equal(t, start.Add(f.cfg.UpstreamStreamTimeout), deadline)
				}
				requireCapacityFlow(t, q, flow, tc.ids)
				requireCapacityHealth(t, f, tc.punished...)
				failures := 1
				if tc.name == "full B refused" {
					failures = 2
				}
				row := f.drain(t, failures, tc.want)
				if tc.want == 429 {
					require.EqualValues(t, failures, *row.AttemptOrdinal)
				}
			})
		})
	}
}

func TestCapacityDisabledStop(t *testing.T) {
	for _, stage := range []string{"record", "refresh", "precheck", "ordinary next"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				refusal := capacityBody
				if stage == "ordinary next" {
					refusal = strings.Replace(refusal, capacityMessage, "busy", 1)
				}
				calls := 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					_ = r.Body.Close()
					calls++
					if calls == 1 {
						return capacityReply(r, refusal, ""), nil
					}
					return reasoningReply(r, 200, sseData("", responsesWSCompletedFrame)), nil
				}), domain.CodexResponsesTransportHTTP, 2, true)
				f.cfg.ConcurrencyWaitTimeout, f.waiting = 0, nil
				q, flow := wireObserverHarness(t, f.Proxy)
				prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricing()}}
				f.bill = &BillingHooks{Resolver: prices, Balances: reloadBalances(t, map[int64]int64{1: 10})}
				body, policies := retryRequest, 0
				switch stage {
				case "record", "ordinary next":
					f.SetAttemptLogs(retryInterrupt{&f.attempts, f.StopAdmission})
				case "refresh":
					body = strings.Replace(body, `"stream"`, `"service_tier":"priority","stream"`, 1)
					f.bill.TierPolicy = func(billing.Tier) billing.TierPolicyMode {
						policies++
						if policies == 2 {
							f.StopAdmission()
						}
						return billing.TierPolicyPassthrough
					}
				case "precheck":
					f.bill.Resolver = retryPriceInterrupt{prices, f.StopAdmission}
				}
				w := f.serve(contResponsesReq(body))
				if stage == "ordinary next" {
					require.Equal(t, 200, w.Code)
					require.Equal(t, 2, calls)
					requireCapacityFlow(t, q, flow, []int64{1, 2})
					requireCapacityHealth(t, f, 1)
					f.drain(t, 1, 200)
					return
				}
				if stage == "refresh" {
					require.Equal(t, 2, policies)
				}
				require.Equal(t, 503, w.Code)
				require.Equal(t, "1", w.Header().Get("Retry-After"))
				require.Equal(t, 1, calls)
				if stage == "precheck" {
					require.Equal(t, 2, prices.call)
				} else {
					require.Equal(t, 1, prices.call)
				}
				requireCapacityFlow(t, q, flow, []int64{1})
				requireCapacityHealth(t, f)
				require.Zero(t, f.sched.RuleEventsSubmitted())
				require.Nil(t, f.drain(t, 1, 503).AttemptOrdinal)
				require.Equal(t, 429, f.attempts.snapshot()[0].StatusCode)
			})
		})
	}
}

func TestCapacityWake(t *testing.T) {
	for _, tc := range []struct {
		action, hint string
		status       int
		ids          []int64
	}{
		{"busy", "", 200, []int64{1, 2}},
		{"busy after hint", "2", 200, []int64{1, 2}},
		{"busy B refused", "", 429, []int64{1, 2}},
		{"stale", "", 429, []int64{1}},
		{"health", "", 429, []int64{1}},
		{"revoked", "", 403, []int64{1}},
		{"policy", "", 503, []int64{1}},
		{"price", "", 402, []int64{1}},
		{"cancel", "", 499, []int64{1}},
		{"stop", "", 503, []int64{1}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					_ = r.Body.Close()
					calls++
					if calls == 1 {
						return capacityReply(r, capacityBody, tc.hint), nil
					}
					if tc.action == "busy B refused" {
						return capacityReply(r, capacityBody, ""), nil
					}
					return reasoningReply(r, 200, sseData("", responsesWSCompletedFrame)), nil
				}), domain.CodexResponsesTransportHTTP, 3, true)
				if tc.action == "busy" {
					f.cfg.FailoverAttempts = 2
				}
				if tc.action == "price" {
					f.bill = &BillingHooks{Resolver: &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricing()}, failFrom: 2}}
				}
				q, flow := wireObserverHarness(t, f.Proxy)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := time.Now()
				res := make(chan *httptest.ResponseRecorder, 1)
				go func() { res <- f.serve(contResponsesReq(retryRequest).WithContext(ctx)) }()
				synctest.Wait()
				n, charge := f.waiting.Depth()
				require.Equal(t, 1, n)
				require.GreaterOrEqual(t, charge, len(retryRequest)+len(capacityBody))
				require.EqualValues(t, 1, f.auth.InFlightUsers()[1])
				require.EqualValues(t, 1, f.auth.gate.store.Load().keys[1].Load())
				require.Zero(t, q.GlobalInflight())
				require.Zero(t, f.sched.RuleEventsSubmitted())
				for _, a := range f.accounts {
					ri, ok := f.sched.Runtime(a.ID)
					require.True(t, ok)
					require.Zero(t, ri.Concurrency)
				}
				var release func()
				switch tc.action {
				case "busy", "busy after hint", "busy B refused":
					sel, _ := f.hold(t, domain.FormatOpenAIResponses)
					require.EqualValues(t, 1, sel.AccountID)
					release = sel.Handle.Release
				case "stale":
					changed := *f.accounts[0]
					changed.IdentityRevision++
					changed.LifecycleRevision++
					f.accounts[0] = &changed
					f.reload(t)
				case "health":
					f.sched.FailAccount(1)
				case "revoked", "policy":
					m := activeKey(1, 1, 10)
					if tc.action == "revoked" {
						m.GroupEntitled = false
					} else {
						m.ServiceTierForce = domain.ServiceTierForce{"priority": {"gpt-4o"}}.Compile()
					}
					f.auth.Upsert("ck-1", m)
				case "cancel":
					cancel()
				case "stop":
					f.StopAdmission()
				}
				w := <-res
				if release != nil {
					release()
				}
				if tc.action == "cancel" || tc.action == "stop" {
					require.Zero(t, time.Since(start))
				} else {
					delay := 5 * time.Second
					if tc.hint != "" {
						delay = 2 * time.Second
					}
					require.GreaterOrEqual(t, time.Since(start), delay)
					require.Less(t, time.Since(start), delay+time.Second)
				}
				if tc.status != 499 {
					require.Equal(t, tc.status, w.Code)
				}
				require.Equal(t, len(tc.ids), calls)
				requireCapacityFlow(t, q, flow, tc.ids)
				failures := 1
				if tc.action == "busy B refused" {
					failures = 2
					requireCapacityHealth(t, f, 2)
				} else {
					requireCapacityHealth(t, f)
				}
				row := f.drain(t, failures, tc.status)
				if tc.status == 429 {
					require.EqualValues(t, failures, *row.AttemptOrdinal)
				}
			})
		})
	}
}

func TestCapacityNativeDial(t *testing.T) {
	for _, follow := range []bool{false, true} {
		t.Run(fmt.Sprintf("follow=%t", follow), func(t *testing.T) {
			var gets atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && gets.Add(1) == 1 {
					hint := "1"
					if follow {
						hint = "7"
					}
					w.Header().Set("Retry-After", hint)
				}
				w.WriteHeader(429)
				_, _ = io.WriteString(w, capacityBody)
			}))
			defer up.Close()
			// An HTTP-selected template still uses a WS handshake on native dial.
			f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportHTTP, 2, true)
			q, flow := wireObserverHarness(t, f.Proxy)
			client, done := f.openWS(t, wsRoundCreate)
			ids := []int64{1, 1, 2}
			if follow {
				require.Eventually(t, func() bool { n, _ := f.waiting.Depth(); return n == 1 }, 2*time.Second, time.Millisecond)
				require.NoError(t, client.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
				ids = []int64{1}
			}
			msg := string(readResponsesWSFrame(t, client))
			require.Contains(t, msg, `"error"`)
			require.NotContains(t, msg, capacityMessage)
			_ = client.CloseNow()
			waitAdmissionWSDone(t, done)
			require.EqualValues(t, len(ids), gets.Load())
			requireCapacityFlow(t, q, flow, ids)
			f.drain(t, len(ids), 429)
			if follow {
				requireCapacityHealth(t, f)
			} else {
				requireCapacityHealth(t, f, 1, 2)
			}
		})
	}
}

func TestCapacityWire(t *testing.T) {
	const event = `{"type":"error","status":429,` + `"error":{"message":"` + capacityMessage + `","code":"rate_limit_exceeded","type":"rate_limit_error"}}`
	unsent := strings.Replace(retryTurn, `"message":"busy"`, `"headers":{"Retry-After":1},"message":"`+capacityMessage+`"`, 1)
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			phase    string
			wire     [4]int // upgrades, prewarms, business creates, POSTs
			attempts int
		}{
			{"business1009", [4]int{1, 1, 1, 1}, 1},
			{"upgrade426", [4]int{1, 0, 0, 2}, 2},
			{"ordinary prewarm", [4]int{1, 1, 0, 0}, 1},
			{"unsent prewarm", [4]int{2, 2, 0, 0}, 2},
			{"create", [4]int{1, 1, 1, 0}, 1},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.phase, stream), func(t *testing.T) {
				if tc.phase == "create" && stream {
					tc.wire, tc.attempts = [4]int{2, 2, 2, 0}, 2 // one account, no B
				}
				var up *httptest.Server
				var ws *codexWSUpstream
				if tc.phase == "business1009" {
					up, ws = newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
				} else {
					up, ws = newCodexWSScriptUpstream(t, event)
					if tc.phase == "ordinary prewarm" {
						ws.prewarmScript = []string{event}
					}
					if tc.phase == "unsent prewarm" {
						ws.prewarmScript = []string{unsent}
					}
				}
				local := newProxyOfficialRewriteTransportWithAssert(t, up.URL)
				gets, posts := 0, 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodPost {
						posts++
						_ = r.Body.Close()
						return capacityReply(r, capacityBody, "1"), nil
					}
					gets++
					if tc.phase == "upgrade426" {
						return reasoningReply(r, 426, `{}`), nil
					}
					return local.RoundTrip(r)
				}), domain.CodexResponsesTransportWS, 1, true)
				w := rejectionLanes(stream)[1].serve(f) // converted Chat → Responses
				require.Equal(t, 429, w.Code)
				require.Equal(t, tc.wire, [4]int{gets, len(ws.prewarmsSnapshot()), len(ws.framesSnapshot()), posts})
				f.drain(t, tc.attempts, 429)
				requireCapacityHealth(t, f, 1)
			})
		}
	}
}

func TestCapacityMatrix(t *testing.T) {
	now := time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC)
	first := recoveryInput{outcome: retryBase(CommitUpstreamResponded, ResultFailed, 429, false), now: now, remaining: 7,
		classified: true, punish: true, default429: true, evidence: recoveryEvidence{capacity: capacityLegacy}}
	repeat := first
	repeat.outcome.Ordinal, repeat.outcome.PreviousAttemptID = 2, &first.outcome.ID
	repeat.outcome.ID, repeat.capacityHop, repeat.restrictedUsed = "a2", legacyPrevious, true
	repeat.default429, repeat.evidence.unsent = false, true // a punitive reload does not revoke B
	spill := repeat
	spill.outcome.AccountID, spill.capacityHop = 2, legacyNext
	spill.evidence.unsent = false
	for _, in := range []recoveryInput{first, repeat, spill} {
		var got recoveryDecision
		require.Zero(t, testing.AllocsPerRun(1000, func() { got = decideRecovery(in) }))
		switch in.capacityHop {
		case capacityIdle:
			require.Equal(t, recoveryPrevious, got.first)
			require.Equal(t, recoveryPrevious, got.waitBefore)
			require.True(t, got.consumeRestricted)
		case legacyPrevious:
			require.Equal(t, recoveryDecision{first: recoveryNext, hop: legacyNext}, got)
		case legacyNext:
			require.Zero(t, got)
		}
		in.evidence.invalidHint = true
		require.Zero(t, decideRecovery(in))
	}
	for _, change := range []func(*recoveryInput){
		func(in *recoveryInput) { in.committed = true },
		func(in *recoveryInput) { in.outcome.Usage.InputTokens = 1 },
		func(in *recoveryInput) { in.outcome.Timing.TTFTMS = new(int64) },
		func(in *recoveryInput) { in.outcome.AccountFatal = true },
		func(in *recoveryInput) { in.correctionUsed = true },
		func(in *recoveryInput) { in.classified = false },
		func(in *recoveryInput) { in.restrictedUsed = true },
		func(in *recoveryInput) { in.default429 = false },
		func(in *recoveryInput) { in.outcome = repeat.outcome },
	} {
		in := first
		change(&in)
		require.Equal(t, recoveryDecision{first: recoveryNext}, decideRecovery(in), "non-match preserves ordinary 429")
	}
	for _, change := range []func(*recoveryInput){
		func(in *recoveryInput) { in.bound = true },
		func(in *recoveryInput) { in.outcome.HardContinuation = true },
		func(in *recoveryInput) { in.outcome.Terminal = true },
		func(in *recoveryInput) { in.outcome.IsMalformed = true },
		func(in *recoveryInput) { in.evidence.veto = true },
		func(in *recoveryInput) { in.canceled = true },
		func(in *recoveryInput) { in.remaining = 0 },
	} {
		in := first
		change(&in)
		require.Zero(t, decideRecovery(in))
	}
	repeat.evidence.notBefore = now.Add(time.Nanosecond)
	require.Zero(t, decideRecovery(repeat))
	repeat.evidence.capacity = capacityNone
	require.Zero(t, decideRecovery(repeat), "a different restricted turn cannot reuse the spent opportunity")
	repeat.evidence.unsent = false
	require.Equal(t, recoveryDecision{first: recoveryNext}, decideRecovery(repeat), "ordinary hint is advisory")
}

func TestCapacityPriority(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		accounts, budget, success int
		want, punished            []int64
	}{
		{"one", 2, 1, 0, []int64{1}, []int64{1}},
		{"two", 2, 2, 0, []int64{1, 1}, []int64{1}},
		{"default", 2, 3, 0, []int64{1, 1, 2}, []int64{1, 2}},
		{"four", 3, 4, 0, []int64{3, 3, 1}, []int64{3, 1}},
		{"eight", 4, 8, 0, []int64{1, 1, 2}, []int64{1, 2}},
		{"only A", 1, 8, 0, []int64{1, 1}, []int64{1}},
		{"A succeeds", 2, 3, 2, []int64{1, 1}, nil},
		{"B succeeds", 2, 3, 3, []int64{1, 1, 2}, []int64{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				var deadlines []time.Time
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					require.Equal(t, http.MethodPost, r.Method)
					_ = r.Body.Close()
					deadline, ok := r.Context().Deadline()
					require.True(t, ok)
					deadlines = append(deadlines, deadline)
					calls++
					if calls == tc.success {
						return reasoningReply(r, 200, sseData("", responsesWSCompletedFrame)), nil
					}
					return capacityReply(r, capacityBody, ""), nil
				}), domain.CodexResponsesTransportHTTP, tc.accounts, true)
				f.cfg.FailoverAttempts = tc.budget
				if tc.name == "four" {
					pinWSRoute(f.Proxy, 3, 1, 2) // follow the actual predecessor, not fixture order
				}
				q, flow := wireObserverHarness(t, f.Proxy)
				start := time.Now()
				w := f.serve(contResponsesReq(retryRequest))
				elapsed := time.Since(start)
				require.Equal(t, len(tc.want), calls, "elapsed=%s", elapsed)
				requireCapacityFlow(t, q, flow, tc.want)
				for _, d := range deadlines {
					require.Equal(t, start.Add(f.cfg.UpstreamStreamTimeout), d)
				}
				if tc.budget > 1 {
					require.GreaterOrEqual(t, elapsed, 5*time.Second)
					require.Less(t, elapsed, 6*time.Second)
				} else {
					require.Zero(t, elapsed)
				}
				status, failures := 429, calls
				if tc.success != 0 {
					status, failures = 200, calls-1
				}
				require.Equal(t, status, w.Code)
				row := f.drain(t, failures, status)
				require.Equal(t, tc.want[calls-1], row.AccountID)
				if status == 200 {
					require.EqualValues(t, 11, row.TotalTokens)
					require.NotContains(t, w.Body.String(), capacityMessage)
				} else {
					require.EqualValues(t, calls, *row.AttemptOrdinal)
					require.Equal(t, "upstream_responded", *row.CommitState)
				}
				for i, a := range f.attempts.snapshot() {
					require.Equal(t, row.RequestID, a.RequestID)
					require.EqualValues(t, i+1, a.Ordinal)
					require.Equal(t, 429, a.StatusCode)
					require.Equal(t, tc.want[i], a.AccountID)
					require.Equal(t, "upstream_responded", *a.CommitState)
				}
				requireCapacityHealth(t, f, tc.punished...)
			})
		})
	}
}
