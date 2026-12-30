// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

func TestRecoveryWaitKeepsEarlierDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const format = domain.FormatOpenAIChat
		f := newAdmissionRoute(t, format)
		f.cfg.UpstreamTimeout = 15 * time.Second
		start := time.Now()
		r := chatReq("ck-1")
		ctx, rm, _, ok := f.guardPipeline(httptest.NewRecorder(), r, format, "prior", start, true)
		require.True(t, ok)
		defer f.inflight.Add(-1)
		defer rm.releaseGate()
		sel, plan, _, err := f.selectWithPlan(10, format, "gpt-4o", api.AttemptPlanIdentity{RequestID: "prior", UserID: 1}, scheduler.Execution{})
		require.NoError(t, err)
		sel.Handle.Release()
		prior := start.Add(4 * time.Second)
		st := attemptState{retryDeadline: &prior}
		wait, local := f.waitRetry(ctx, r, &st, "gpt-4o", scheduler.PreviousTarget(&plan), start, recoveryDecision{earliest: start.Add(2 * time.Second)})
		require.Nil(t, local)
		require.Equal(t, retryWaitReady, wait)
		require.Equal(t, prior, *st.retryDeadline)
		requireGateDepth(t, f.Proxy, 0, 0)
	})
}

func TestCodexRetryDeadline(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name, hint, last   string
			candidates, budget int
			seed               bool
			want               []int64
			wait               time.Duration
		}{
			{"no budget", "2", "2", 2, 1, false, []int64{1}, 0},
			{"seed single", "", "1", 1, 3, true, []int64{1}, 0},
			{"seed double", "", "1", 2, 2, true, []int64{1, 2}, 0},
			{"other candidate first", "", "1", 2, 2, false, []int64{1, 2}, 0},
			{"repeat after immediate failover with two candidates", "", "1", 2, 3, false, []int64{1, 2}, 0},
			{"repeat after immediate failover with three candidates", "", "1", 3, 3, true, []int64{1, 2}, 0},
			{"repeat after immediate failover with second hint", "", "3", 3, 3, false, []int64{1, 2}, 0},
			{"no hint", "", "1", 1, 3, false, []int64{1, 1}, 5 * time.Second},
			{"expired", "Fri, 01 Jan 1999 00:00:00 GMT", "1", 1, 2, false, []int64{1, 1}, 5 * time.Second},
			{"zero", "0", "1", 1, 2, false, []int64{1, 1}, 5 * time.Second},
			{"hint single", "2", "19", 1, 2, false, []int64{1, 1}, 2 * time.Second},
			{"hint punished single", "2", "1", 1, 2, true, []int64{1}, 2 * time.Second},
			{"hint before failover", "2", "19", 3, 3, true, []int64{1, 2}, 2 * time.Second},
			{"stop after one delay", "2", "1", 3, 3, false, []int64{1, 2}, 2 * time.Second},
			{"invalid", "-2", "1", 2, 3, false, []int64{1}, 0},
			{"too long", "13", "13", 2, 3, false, []int64{1}, 0},
			{"insufficient", "2", "2", 2, 3, false, []int64{1}, 0},
			{"outer deadline", "2", "19", 2, 3, false, []int64{1, 2}, 2 * time.Second},
			{"disabled", "2", "2", 2, 2, false, []int64{1}, 0},
			{"full", "2", "2", 2, 2, false, []int64{1}, 0},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var times, deadlines []time.Time
					f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
						if r.Method != http.MethodGet {
							return nil, fmt.Errorf("unexpected business request")
						}
						d, _ := r.Context().Deadline()
						times = append(times, time.Now())
						deadlines = append(deadlines, d)
						if len(times) == 1 {
							<-time.After(1250 * time.Millisecond)
							return retryRefusal(r, tc.hint), nil
						}
						if len(times) == 2 && tc.last != "1" {
							return retryRefusal(r, tc.last), nil
						}
						return retryRefusal(r, ""), nil
					}), domain.CodexResponsesTransportWS, tc.candidates, tc.seed)
					f.cfg.FailoverAttempts = tc.budget
					r := contResponsesReq(fmt.Sprintf(`{"model":"gpt-4o","input":"sample","stream":%t}`, stream))
					switch tc.name {
					case "insufficient":
						f.cfg.UpstreamTimeout, f.cfg.UpstreamStreamTimeout = 3*time.Second, 3*time.Second
					case "outer deadline":
						ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
						defer cancel()
						r = r.WithContext(ctx)
					case "disabled":
						f.waiting = nil
					case "full":
						ticket := f.waiting.Begin(1, 1, 1, 1, 17)
						require.NotNil(t, ticket)
						defer ticket.Close()
					}
					w := f.serve(r)
					require.Equal(t, 429, w.Code, w.Body.String())
					require.Equal(t, tc.last, w.Header().Get("Retry-After"))
					require.Len(t, times, len(tc.want))
					elapsed := time.Since(times[0]) - 1250*time.Millisecond
					if tc.wait == 0 {
						require.Zero(t, elapsed)
					} else {
						require.GreaterOrEqual(t, elapsed, tc.wait)
						require.Less(t, elapsed, tc.wait+time.Second)
						if len(deadlines) > 1 {
							require.Equal(t, deadlines[0], deadlines[1])
						}
					}
					for i, row := range f.attempts.snapshot() {
						require.Equal(t, tc.want[i], row.AccountID)
						require.EqualValues(t, i+1, row.Ordinal)
						require.Equal(t, 429, row.StatusCode)
					}
					if tc.seed {
						require.EqualValues(t, len(tc.want), f.sched.RuleEventsSubmitted())
					} else {
						require.Zero(t, f.sched.RuleEventsSubmitted())
					}
					if tc.name == "full" {
						requireGateDepth(t, f.Proxy, 1, 17)
						return
					}
					row := f.drain(t, len(tc.want), 429)
					require.EqualValues(t, len(tc.want), *row.AttemptOrdinal)
					require.Equal(t, tc.want[len(tc.want)-1], row.AccountID)
				})
			})
		}
	}
}

func TestCodexRetryHeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deadline := time.Now().Add(13 * time.Second)
		<-time.After(1250 * time.Millisecond)
		for _, tc := range []struct {
			status int
			rule   domain.RuleThen
			want   string
		}{
			{429, domain.RuleThen{}, "12"},
			{429, domain.RuleThen{ResponseCode: new(429)}, ""},
			{503, domain.RuleThen{ResponseCode: new(503)}, ""},
			{502, domain.RuleThen{}, ""},
		} {
			w := httptest.NewRecorder()
			applyPassthroughHeader(w, tc.rule, nil, tc.status, deadline)
			require.Equal(t, tc.want, w.Header().Get("Retry-After"))
		}
	})
}

func TestCodexRetryReadmission(t *testing.T) {
	for _, action := range []string{"cancel", "shutdown", "revoked", "transfer", "precheck", "prepare"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				n := 1
				if action == "prepare" {
					n = 2
				}
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					return retryRefusal(r, "2"), nil
				}), domain.CodexResponsesTransportWS, n, false)
				if action == "prepare" {
					f.accounts[1].Ext = codexWSExt(2, "fixture", "")
					f.reload(t)
					pinWSRoute(f.Proxy, 1, 2)
				}
				prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricing()}}
				if action == "precheck" {
					prices.failFrom = 2 // first lookup succeeds, second sees the missing price
				}
				f.bill = &BillingHooks{Resolver: prices}
				q, _ := wireObserverHarness(t, f.Proxy)
				m := activeKey(1, 1, 10)
				m.UserMaxConc, m.KeyMaxConc = 1, 1
				m.ServiceTierForce = domain.ServiceTierForce{"priority": {"gpt-4o"}}.Compile()
				f.auth.Upsert("ck-1", m)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				body := strings.Replace(retryRequest, `"stream"`, `"conversation_id":"a","stream"`, 1)
				result := make(chan *httptest.ResponseRecorder, 1)
				go func() { result <- f.serve(contResponsesReq(body).WithContext(ctx)) }()
				synctest.Wait()
				require.EqualValues(t, 1, calls.Load())
				count, bytes := f.waiting.Depth()
				require.Equal(t, 1, count)
				require.GreaterOrEqual(t, bytes, 512+len(body), "original conversation bytes and the tier rewrite are both retained")
				require.EqualValues(t, 1, f.Inflight())
				require.EqualValues(t, 1, f.auth.InFlightUsers()[1])
				require.EqualValues(t, 1, f.auth.gate.store.Load().keys[1].Load())
				require.Zero(t, q.GlobalInflight())
				for _, a := range f.accounts {
					ri, ok := f.sched.Runtime(a.ID)
					require.True(t, ok)
					require.Zero(t, ri.Concurrency)
				}
				want, attempts := 429, 1
				switch action {
				case "cancel":
					cancel()
					want = 499
				case "shutdown":
					f.StopAdmission()
					want = 503
				case "revoked":
					m.GroupEntitled = false
					f.auth.Upsert("ck-1", m)
					want = 403
				case "transfer":
					moved := *f.accounts[0]
					moved.SupplierUserID = 12
					f.accounts[0] = &moved
					f.reload(t)
				case "precheck":
					want = 402
				case "prepare":
					want, attempts = 0, 2
				}
				w := <-result
				require.EqualValues(t, 1, calls.Load())
				row := f.drain(t, attempts, want)
				edges := collectFlowRows(q)
				require.Len(t, edges, attempts)
				for i, edge := range edges {
					require.EqualValues(t, i+1, edge.Ordinal)
					require.Equal(t, i == attempts-1, edge.IsTerminal)
				}
				require.Zero(t, q.GlobalInflight())
				require.Zero(t, rejectedOf(NewDispatchObserverStats(f.Proxy)))
				switch action {
				case "prepare":
					require.Equal(t, 502, w.Code)
					require.EqualValues(t, 2, *row.AttemptOrdinal)
					require.Equal(t, domain.ErrNetwork, row.ErrorType)
					require.Equal(t, 2, prices.call)
				case "transfer":
					require.Equal(t, 429, w.Code)
					require.EqualValues(t, 1, *row.AttemptOrdinal)
				default:
					require.Nil(t, row.AttemptOrdinal)
					if want != 499 {
						require.Equal(t, want, w.Code)
					}
					if action == "precheck" {
						require.Equal(t, 2, prices.call)
					} else {
						require.Equal(t, 1, prices.call)
					}
				}
			})
		})
	}
}

// A third price miss is relevant only if the second call left time for a
// reservation. An expired dispatch owns the final error and attempt ordinal.
func TestCodexRetryBudgetBeforePrice(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, expire := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/expire=%t", stream, expire), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					calls := 0
					f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
						calls++
						if calls == 1 {
							return retryRefusal(r, "1"), nil
						}
						if expire {
							<-r.Context().Done()
						}
						return nil, context.DeadlineExceeded
					}), domain.CodexResponsesTransportWS, 3, true)
					f.cfg.UpstreamTimeout, f.cfg.UpstreamStreamTimeout = 4*time.Second, 4*time.Second
					prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricing()}, failFrom: 3}
					f.bill = &BillingHooks{Resolver: prices}
					q, tap := wireObserverHarness(t, f.Proxy)
					w := f.serve(contResponsesReq(fmt.Sprintf(`{"model":"gpt-4o","input":"fixture","stream":%t}`, stream)))
					require.Equal(t, 2, calls)
					obs, edges := tap.snapshot(), collectFlowRows(q)
					require.Len(t, obs, 2)
					require.Equal(t, &obs[0].ID, obs[1].PreviousAttemptID)
					require.Len(t, edges, 2)
					require.False(t, edges[0].IsTerminal)
					require.True(t, edges[1].IsTerminal)
					require.Zero(t, q.GlobalInflight())
					require.Zero(t, rejectedOf(NewDispatchObserverStats(f.Proxy)))
					if expire {
						require.Equal(t, 2, prices.call)
						require.Equal(t, 502, w.Code)
						row := f.drain(t, 2, 0)
						require.Equal(t, domain.ErrTimeout, row.ErrorType)
						require.EqualValues(t, 2, *row.AttemptOrdinal)
					} else {
						require.Equal(t, 3, prices.call)
						require.Equal(t, 402, w.Code)
						require.Nil(t, f.drain(t, 2, 402).AttemptOrdinal)
					}
				})
			})
		}
	}
}

type retryPriceInterrupt struct {
	*fakePriceLookup
	stop func()
}

func (p retryPriceInterrupt) PrecheckPricesForGroup(group int64, model, tier string, at time.Time, format domain.RequestFormat) domain.PriceStatus {
	status := p.fakePriceLookup.PrecheckPricesForGroup(group, model, tier, at, format)
	if p.call == 2 {
		p.stop()
	}
	return status
}

func TestCodexRetryInterruptedDuringPrecheck(t *testing.T) {
	for _, status := range []int{499, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			calls := 0
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				calls++
				return retryRefusal(r, ""), nil
			}), domain.CodexResponsesTransportWS, 2, true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			prices := retryPriceInterrupt{&fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricing()}}, cancel}
			if status == 503 {
				prices.stop = f.StopAdmission
			}
			f.bill = &BillingHooks{Resolver: prices, Balances: reloadBalances(t, map[int64]int64{1: 10})}
			w := f.serve(contResponsesReq(retryRequest).WithContext(ctx))
			require.Equal(t, 1, calls)
			require.Equal(t, 2, prices.call)
			require.Nil(t, f.drain(t, 1, status).AttemptOrdinal)
			require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
			if status == 503 {
				require.Equal(t, status, w.Code)
			}
		})
	}
}

type retryInterrupt struct {
	*captureAttemptSink
	stop func()
}

func (s retryInterrupt) Enqueue(row *domain.AttemptLog) {
	s.captureAttemptSink.Enqueue(row)
	s.stop()
}

func TestRecoveryOrdinaryRetryPeer(t *testing.T) {
	const format = domain.FormatOpenAIChat
	f := newAdmissionRoute(t, format, format)
	f.cfg.FailoverAttempts = 2
	sel, plan, first, err := f.selectWithPlan(10, format, "gpt-4o", api.AttemptPlanIdentity{RequestID: "peer", UserID: 1}, scheduler.Execution{})
	require.NoError(t, err)
	sel.Handle.Release()
	closed := make(chan struct{})
	close(closed)
	rm := &reqMeta{wait: &admissionWait{peer: closed}}
	r := chatReq("ck-1")
	ctx := context.WithValue(r.Context(), ctxKeyReqMeta{}, rm)
	d := recoveryDecision{first: recoveryNext}
	next, _, local := f.reserveRetry(ctx, r, &plan, &attemptState{}, "gpt-4o", time.Now(), d, domain.EgressPin{})
	if next != nil {
		next.Handle.Release()
		t.Fatal("disconnected peer advanced the plan")
	}
	require.Same(t, errAdmissionCancelled, local)
	current, ok := plan.CurrentAttempt()
	require.True(t, ok)
	require.Equal(t, first, current)
	// A queued message header is not a peer disconnect on immediate failover.
	rm.wait.peer = nil
	rm.wait.ws.done = closed
	next, attempt, local := f.reserveRetry(ctx, r, &plan, &attemptState{}, "gpt-4o", time.Now(), d, domain.EgressPin{})
	require.Nil(t, local)
	require.NotNil(t, next)
	next.Handle.Release()
	require.EqualValues(t, 2, attempt.Ordinal)
}

// The upstream 503 is an attempt fact. A disconnected client or shutdown
// ends the request locally, even if it occurs after a new reservation.
func TestRecoveryOrdinaryRetryInterrupted(t *testing.T) {
	for _, stage := range []string{"enqueue", "precheck"} {
		for _, status := range []int{499, 503} {
			t.Run(fmt.Sprintf("%s/%d", stage, status), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				calls := 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					calls++
					return &http.Response{Request: r, StatusCode: 503, Header: http.Header{}, Body: http.NoBody}, nil
				}), domain.CodexResponsesTransportHTTP, 2, true)
				stop := cancel
				if status == 503 {
					stop = f.StopAdmission
				}
				q, tap := wireObserverHarness(t, f.Proxy)
				prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricing()}}
				f.bill = &BillingHooks{Resolver: prices, Balances: reloadBalances(t, map[int64]int64{1: 10})}
				wantPrices := 1
				switch stage {
				case "enqueue":
					f.SetAttemptLogs(retryInterrupt{&f.attempts, stop})
				case "precheck":
					f.bill.Resolver = retryPriceInterrupt{prices, stop}
					wantPrices = 2
				}
				w := f.serve(contResponsesReq(retryRequest).WithContext(ctx))
				require.Equal(t, wantPrices, prices.call)
				require.Equal(t, 1, calls)
				row := f.drain(t, 1, status)
				require.Nil(t, row.AttemptOrdinal)
				require.Zero(t, row.AccountID)
				if status == 499 {
					require.Equal(t, domain.ErrAbort, row.ErrorType)
					require.Zero(t, w.Body.Len())
				} else {
					require.Equal(t, status, w.Code)
					require.Equal(t, "1", w.Header().Get("Retry-After"))
				}
				attempt := f.attempts.snapshot()[0]
				require.Equal(t, 503, attempt.StatusCode)
				require.Equal(t, string(domain.Err5xx), attempt.ErrorType)
				require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
				obs, edges := tap.snapshot(), collectFlowRows(q)
				require.Len(t, obs, 1)
				require.EqualValues(t, 503, obs[0].HTTPStatus)
				require.Equal(t, ResultFailed, obs[0].Result)
				require.Len(t, edges, 1)
				require.True(t, edges[0].IsTerminal)
				require.Zero(t, q.GlobalInflight())
			})
		}
	}
}

func TestCodexRetryInterruptedAfterRefusal(t *testing.T) {
	for _, stop := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			calls := 0
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				calls++
				return retryRefusal(r, ""), nil
			}), domain.CodexResponsesTransportWS, 2, true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			sink := retryInterrupt{&f.attempts, cancel}
			status := 499
			if stop {
				sink.stop = f.StopAdmission
				status = 503
			}
			f.SetAttemptLogs(sink)
			f.serve(contResponsesReq(retryRequest).WithContext(ctx))
			require.Equal(t, 1, calls)
			f.drain(t, 1, status)
		})
	}
}

func TestCodexRetryBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return retryRefusal(r, "2"), nil
		}), domain.CodexResponsesTransportWS, 1, false)
		// One account position. Its slot remains available to other requests,
		// each of which must give up immediately without a second dial.
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() { first <- f.serve(contResponsesReq(retryRequest)) }()
		synctest.Wait()
		count, bytes := f.waiting.Depth()
		require.Equal(t, 1, count)
		require.Positive(t, bytes)
		for i := int64(2); i <= 10; i++ {
			key := fmt.Sprintf("ck-%d", i)
			f.key(key, i)
			r := contResponsesReq(retryRequest)
			r.Header.Set("Authorization", "Bearer "+key)
			w := f.serve(r)
			require.Equal(t, 429, w.Code)
			require.Equal(t, "2", w.Header().Get("Retry-After"))
			requireGateDepth(t, f.Proxy, 1, bytes)
		}
		require.EqualValues(t, 10, calls.Load())
		require.EqualValues(t, 1, f.Inflight())
		require.Equal(t, 429, (<-first).Code)
		require.EqualValues(t, 11, calls.Load())
		require.Len(t, f.attempts.snapshot(), 11)
		requireGateDepth(t, f.Proxy, 0, 0)
		us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		require.Empty(t, us)
		require.Len(t, es, 10)
		requireNoAccount(t, f.Proxy, "")
	})
}

func TestCodexRetryBoundOrHeartbeat(t *testing.T) {
	for _, hard := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			var calls atomic.Int32
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return retryRefusal(r, "2"), nil
			}), domain.CodexResponsesTransportWS, 2, false)
			start, w := time.Now(), httptest.NewRecorder()
			const format = domain.FormatOpenAIResponses
			r := contResponsesReq(retryRequest)
			ctx, rm, _, ok := f.guardPipeline(w, r, format, "bound", start, true)
			require.True(t, ok)
			defer rm.releaseGate()
			defer f.inflight.Add(-1)
			sel, plan, attempt, err := f.selectWithPlan(10, format, "gpt-4o", api.AttemptPlanIdentity{RequestID: "bound", UserID: 1}, scheduler.Execution{ApplyModelMapping: true})
			require.NoError(t, err)
			if !hard {
				w.WriteHeader(200)
			}
			st := attemptState{format: format, routeFormat: format, stream: true, caller: f.callers[format], hardContinuation: hard, wireCommitted: !hard}
			f.failoverLoopWithPlan(ctx, w, r, format, "bound", 10, start, "gpt-4o", []byte(retryRequest), sel, plan, attempt, st, f.chatAttempt, f.httpSink, true)
			require.EqualValues(t, 1, calls.Load())
			require.Zero(t, time.Since(start))
			if hard {
				require.Equal(t, 429, w.Code)
			} else {
				require.Contains(t, w.Body.String(), "event: error")
				require.Empty(t, w.Header().Get("Retry-After"))
			}
		})
	}
}
