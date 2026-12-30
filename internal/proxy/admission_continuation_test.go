// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

const admissionFollowUp = `{"model":"gpt-4o","input":"hi","previous_response_id":"resp_prev"}`

func (f *admissionFixture) bind(t *testing.T, a api.Attempt) *contHook {
	t.Helper()
	_, store, hook := contFixture(t)
	f.cont = store
	status, err := store.CreateOrRefresh(t.Context(), 1, 10, domain.RouteClassIDVal(pipelineID(a.RouteClassID)), contProtocolREST, "resp_prev", a.AccountID, parityFP(t, a.CandidateFingerprint), a.IdentityRevision)
	require.NoError(t, err)
	require.Equal(t, "created", status)
	hook.n.Store(0)
	return hook
}

// Real Redis client via contFixture, so use a registration barrier, not fake time.
func (f *admissionFixture) follow(t *testing.T, body string) <-chan *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		f.HandleResponses(w, contResponsesReq(body).WithContext(ctx))
		done <- w
	}()
	require.Eventually(t, func() bool { return f.admission.account.Load() != 0 || len(done) > 0 }, 3*time.Second, time.Millisecond)
	select {
	case w := <-done:
		t.Fatalf("expected account wait, got %d: %s", w.Code, w.Body.String())
	default:
	}
	require.Zero(t, f.auth.InFlightUsers()[1])
	require.Zero(t, f.auth.gate.store.Load().keys[1].Load())
	return done
}

func TestAdmissionContinuationExact(t *testing.T) {
	for _, how := range []string{"other free", "all busy default", "stale on wake", "class drift", "timeout", "full", "disabled", "hard failure"} {
		t.Run(how, func(t *testing.T) {
			const format = domain.FormatOpenAIResponses
			f := newAdmissionRoute(t, format, format)
			if how == "all busy default" || how == "class drift" {
				for _, a := range f.accounts {
					a.Template.Models = nil
				}
				f.reload(t)
				f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(format), "gpt-4o"), nil)
			}
			target, attempt := f.hold(t, format)
			require.EqualValues(t, 1, target.AccountID)
			hook := f.bind(t, attempt)
			var other *api.Selection
			switch how {
			case "all busy default", "class drift":
				other, _ = f.hold(t, format)
			case "timeout":
				f.cfg.ConcurrencyWaitTimeout = 50 * time.Millisecond
			case "full":
				ticket := f.waiting.Begin(1, 1, 1, 1, 0)
				require.NotNil(t, ticket)
				defer ticket.Close()
			case "disabled":
				f.waiting = nil
			case "hard failure":
				f.cfg.FailoverAttempts = 2
				f.status = 500
			}
			if how == "timeout" || how == "full" || how == "disabled" {
				w := httptest.NewRecorder()
				f.HandleResponses(w, contResponsesReq(admissionFollowUp))
				require.Equal(t, 429, w.Code, w.Body.String())
				require.Equal(t, "1", w.Header().Get("Retry-After"))
				require.Contains(t, w.Body.String(), "no available account")
				require.Len(t, f.calls, 0)
				require.Zero(t, f.rec.Pending())
				require.Empty(t, f.attempts.snapshot())
				require.EqualValues(t, 1, hook.n.Load())
				return
			}
			done := f.follow(t, admissionFollowUp)
			require.EqualValues(t, 1, hook.n.Load(), "binding-only plan must resolve before parking, with canonical default if matched")
			if other != nil {
				other.Handle.Release()
			}
			otherInfo, _ := f.sched.Runtime(2)
			require.Zero(t, otherInfo.Concurrency, "provisional lease must not be retained")
			want := 200
			switch how {
			case "stale on wake":
				f.accounts[0].IdentityRevision++
				f.reload(t)
				want = 409
			case "class drift":
				f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(format), "gpt-4o"), &scheduler.RouteDecision{Primary: compiledCandidates([]int64{1, 2})})
				want = 409
			case "hard failure":
				want = 502
			}
			target.Handle.Release()
			w := <-done
			require.Equal(t, want, w.Code, w.Body.String())
			require.EqualValues(t, 1, hook.n.Load(), "pin is not re-resolved")
			require.EqualValues(t, 1, f.admission.account.Load(), "wrong-target release and real retry must not requeue")
			n, size := f.waiting.Depth()
			require.Zero(t, n)
			require.Zero(t, size)
			if want == 409 {
				require.Empty(t, f.calls)
			} else {
				require.Len(t, f.calls, 1)
				require.EqualValues(t, 1, f.calls[0].AccountID)
				require.EqualValues(t, 1, f.calls[0].Ordinal)
			}
		})
	}
}

func TestAdmissionContinuationConvertedWinner(t *testing.T) {
	for _, how := range []string{"message binding", "stateful rejection", "ordinary"} {
		t.Run(how, func(t *testing.T) {
			target, conv := domain.FormatAnthropic, domain.ProtocolConvertRespToMess
			if how == "stateful rejection" {
				target, conv = domain.FormatOpenAIChat, domain.ProtocolConvertRespToChat
			}
			f := newAdmissionRoute(t, domain.FormatOpenAIResponses, target)
			f.key("ck-1", 1, conv)
			f.hold(t, domain.FormatOpenAIResponses)
			b, a := f.hold(t, target)
			hook := f.bind(t, a)
			body := admissionFollowUp
			if how == "ordinary" {
				body = `{"model":"gpt-4o","input":"hi"}`
			}
			done := f.follow(t, body)
			require.Zero(t, hook.n.Load(), "cannot guess which of two busy routes will win")
			b.Handle.Release()
			w := <-done
			if how == "stateful rejection" {
				require.Equal(t, 400, w.Code, w.Body.String())
				require.Contains(t, w.Body.String(), "invalid_request_error")
				require.Empty(t, f.calls)
			} else {
				require.Equal(t, 200, w.Code, w.Body.String())
				require.Len(t, f.calls, 1)
				require.EqualValues(t, 2, f.calls[0].AccountID)
				require.Equal(t, a.RouteClassID, string(f.calls[0].RouteClassID))
			}
			if how == "message binding" {
				require.EqualValues(t, 1, hook.n.Load())
			} else {
				require.Zero(t, hook.n.Load())
			}
			ri, _ := f.sched.Runtime(2)
			require.Zero(t, ri.Concurrency)
		})
	}
}

// Intercept only the Redis command; the store, winner policy, and route owner
// run unchanged on the same fake clock, without network goroutines.
type admissionLookupHook struct {
	contHook
	run redis.ProcessHook
}

func (h *admissionLookupHook) ProcessHook(redis.ProcessHook) redis.ProcessHook { return h.run }

func TestAdmissionContinuationLookupAfterWake(t *testing.T) {
	for _, scenario := range []string{"different busy pin", "lookup deadline", "client cancellation"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAdmissionRoute(t, domain.FormatOpenAIResponses, domain.FormatOpenAIResponses)
				// An allowed conversion means the eventual winner determines the lookup class.
				f.key("ck-1", 1, domain.ProtocolConvertRespToMess)
				_, target := f.hold(t, domain.FormatOpenAIResponses)
				other, _ := f.hold(t, domain.FormatOpenAIResponses)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
				defer client.Close()
				var err error
				f.cont, err = continuation.New(client, "cont-test-secret-0123456789")
				require.NoError(t, err)
				client.AddHook(&admissionLookupHook{run: func(op context.Context, cmd redis.Cmder) error {
					switch scenario {
					case "client cancellation":
						cancel()
						return op.Err()
					case "lookup deadline":
						<-op.Done()
						return op.Err()
					default:
						<-time.After(500 * time.Millisecond)
						binding := `{"account_id":"1","fingerprint":"` + target.CandidateFingerprint + `","identity_revision":"1","redis_acked":true}`
						cmd.(*redis.Cmd).SetVal([]any{binding, int64(30000)})
						return nil
					}
				}})
				w := httptest.NewRecorder()
				start := time.Now()
				done := make(chan struct{})
				go func() { f.HandleResponses(w, contResponsesReq(admissionFollowUp).WithContext(ctx)); close(done) }()
				f.parked(t)
				<-time.After(time.Second)
				other.Handle.Release()
				<-done
				want := 429
				if scenario == "client cancellation" {
					want = 499
					require.Empty(t, w.Body.String())
					require.EqualValues(t, 1, f.admission.cancelled.Load())
				} else {
					require.Equal(t, want, w.Code, w.Body.String())
					require.Equal(t, 2*time.Second, time.Since(start), "lookup and exact wait share the first account deadline")
					require.EqualValues(t, 1, f.admission.timeout.Load())
					require.Equal(t, (2 * time.Second).Microseconds(), f.admission.durationUS.Load())
				}
				if scenario == "different busy pin" {
					require.EqualValues(t, 2, f.admission.account.Load())
				}
				_, rows := drainSurface(t, f.Proxy, &captureLogStore{}, &f.logs)
				require.Len(t, rows, 1)
				require.Equal(t, want, rows[0].StatusCode)
				require.Empty(t, f.calls)
				require.Zero(t, f.admission.admitted.Load())
				ri, _ := f.sched.Runtime(2)
				require.Zero(t, ri.Concurrency)
			})
		})
	}
}

func TestAdmissionContinuationFinalSpillLookup(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		status   int
	}{{"winner bound", "2", 200}, {"different free pin", "3", 429}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const direct = domain.FormatOpenAIResponses
				f := newAdmissionRoute(t, direct, domain.FormatAnthropic, domain.FormatAnthropic)
				_, f.accounts[0] = preDeliveryCodexAccount(1)
				f.accounts[0].MaxConcurrency = 1
				f.reload(t)
				f.key("ck-1", 1, domain.ProtocolConvertRespToMess)
				f.cfg.ConcurrencyWaitTimeout = f.cfg.AffinityWaitTimeout
				f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(direct), "gpt-4o"), &scheduler.RouteDecision{
					Primary: []scheduler.CompiledCandidate{{AccountID: 1}}, ContinuationNativeOnly: true,
					CacheDomainRing:     scheduler.CacheDomainRing{Nodes: []scheduler.CacheDomainNode{{Domain: "preferred"}}, Domains: []string{"preferred"}},
					CacheDomainAccounts: []scheduler.CacheDomainAccount{{AccountID: 1, Domain: "preferred"}},
				})
				f.hold(t, direct)
				winner, bound := f.hold(t, domain.FormatAnthropic)
				if tc.id == "3" {
					other, a := f.hold(t, domain.FormatAnthropic)
					bound = a
					other.Handle.Release()
				}
				winner.Handle.Release()
				client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
				defer client.Close()
				var err error
				f.cont, err = continuation.New(client, "cont-test-secret-0123456789")
				require.NoError(t, err)
				lookups, scans := 0, 0
				client.AddHook(&admissionLookupHook{run: func(op context.Context, cmd redis.Cmder) error {
					lookups++
					if op.Err() != nil {
						return op.Err()
					}
					binding := `{"account_id":"` + tc.id + `","fingerprint":"` + bound.CandidateFingerprint + `","identity_revision":"1","redis_acked":true}`
					cmd.(*redis.Cmd).SetVal([]any{binding, int64(30000)})
					return nil
				}})
				start := time.Now()
				f.sched.SetInstancesProvider(gateOnN(func() {
					if time.Since(start) >= 150*time.Millisecond {
						scans++
					}
				}))
				r := contResponsesReq(admissionFollowUp)
				r.Header.Set("Session-Id", "sticky")
				w := httptest.NewRecorder()
				f.HandleResponses(w, r)
				require.Equal(t, tc.status, w.Code, w.Body.String())
				require.Equal(t, 1, lookups, "the ordinary winner gets one healthy lookup")
				require.Equal(t, 2, scans, "one ordinary pass: busy direct then free fallback; no exact rescan")
				require.EqualValues(t, 1, f.admission.account.Load())
				require.Zero(t, f.admission.affinityHit.Load())
				if tc.status == 200 {
					f.dispatched(t, w, 2)
					require.EqualValues(t, 1, f.admission.affinitySpill.Load())
				} else {
					require.Empty(t, f.calls)
					require.Zero(t, f.admission.affinitySpill.Load(), "discarded fallback never promoted")
				}
			})
		})
	}
}

func TestAdmissionContinuationAffinityRepin(t *testing.T) {
	const format = domain.FormatOpenAIResponses
	f := newAdmissionRoute(t, format, format)
	_, f.accounts[0] = preDeliveryCodexAccount(1)
	f.accounts[0].MaxConcurrency = 1
	f.reload(t)
	publishAdmissionAffinity(f.Proxy, format, 1, 2)
	preferred, _ := f.hold(t, format)
	other, bound := f.hold(t, format)
	require.EqualValues(t, 2, bound.AccountID)
	other.Handle.Release()
	hook := f.bind(t, bound)

	// The preferred-only plan is native. By wake it is mixed again: a
	// provisional preferred win must yield to the exact bound account.
	f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(format), "gpt-4o"), &scheduler.RouteDecision{
		Primary: []scheduler.CompiledCandidate{{AccountID: 1}}, ContinuationNativeOnly: true,
		CacheDomainRing:     scheduler.CacheDomainRing{Nodes: []scheduler.CacheDomainNode{{Domain: "same"}}, Domains: []string{"same"}},
		CacheDomainAccounts: []scheduler.CacheDomainAccount{{AccountID: 1, Domain: "same"}},
	})
	f.cfg.AffinityWaitTimeout = f.cfg.ConcurrencyWaitTimeout
	done := f.follow(t, `{"model":"gpt-4o","input":"hi","previous_response_id":"resp_prev","prompt_cache_key":"sticky"}`)
	publishAdmissionAffinity(f.Proxy, format, 1, 2)
	preferred.Handle.Release()
	w := <-done
	require.Equal(t, 200, w.Code, w.Body.String())
	require.EqualValues(t, 1, hook.n.Load())
	require.Len(t, f.calls, 1)
	require.EqualValues(t, 2, f.calls[0].AccountID)
	require.Zero(t, f.admission.affinityHit.Load(), "preferred lease was discarded")
	require.EqualValues(t, 1, f.admission.affinitySpill.Load())
}

func TestAdmissionContinuationRetainsBothBodies(t *testing.T) {
	for name, field := range map[string]string{
		"cache":    `"prompt_cache_key":"keep-original"`,
		"BPS only": `"conversation\u005fid":"keep-original"`,
		"both":     `"prompt_cache_key":"public","conversation\u005fid":"keep-original"`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdmissionRoute(t, domain.FormatOpenAIResponses, domain.FormatOpenAIResponses)
			m := activeKey(1, 1, 10)
			m.ServiceTierForce = domain.ServiceTierForce{"priority": {"gpt-4o"}}.Compile()
			f.auth.Upsert("ck-1", m)
			target, a := f.hold(t, domain.FormatOpenAIResponses)
			f.bind(t, a)
			body := `{"model":"gpt-4o","previous_response_id":"resp_prev",` + field + `,"input":"hi"}`
			done := f.follow(t, body)
			_, size := f.waiting.Depth()
			require.GreaterOrEqual(t, size, 512+len(body), "original ReadAll backing array plus the rewritten wire body")
			require.Less(t, size, 1024, "the two views share the original ReadAll backing array")
			target.Handle.Release()
			require.Equal(t, 200, (<-done).Code)
		})
	}
}

const duplicatePrevious = `{"model":"gpt-4o","previous_response_id":"","previous_response_id":"resp_prev"}`
const escapedDuplicatePrevious = `{"model":"gpt-4o","previous_response_id":"","previous_` + string(byte(92)) + `u0072esponse_id":"resp_prev"}`

func TestAdmissionContinuationDuplicatePrevious(t *testing.T) {
	for _, format := range []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS} {
		for _, tc := range []struct{ name, body string }{
			{"empty first", duplicatePrevious},
			{"null first", `{"model":"gpt-4o","previous_response_id":null,"previous_response_id":"resp_prev"}`},
			{"busy", duplicatePrevious},
			{"mixed static first", duplicatePrevious},
			{"escaped", escapedDuplicatePrevious},
			{"both escaped", `{"model":"gpt-4o","previous_` + string(byte(92)) + `u0072esponse_id":"","previous_response_` + string(byte(92)) + `u0069d":"resp_prev"}`},
			{"nonempty first", `{"model":"gpt-4o","previous_response_id":"resp_prev","previous_response_id":"other"}`},
		} {
			t.Run(string(format)+"/"+tc.name, func(t *testing.T) {
				formats := []domain.RequestFormat{format}
				if tc.name == "mixed static first" {
					formats = append(formats, format)
				}
				f := newAdmissionRoute(t, formats...)
				if tc.name == "mixed static first" {
					f.accounts[1].Template.CredentialType, f.accounts[1].Ext = credential.TypeCodexPAT, codexPATExt(2, "pat")
					f.reload(t)
				}
				if tc.name == "busy" {
					f.hold(t, format)
					ticket := f.waiting.Begin(1, 1, 1, 1, 0)
					require.NotNil(t, ticket)
					defer ticket.Close()
				}
				_, store, hook := contFixture(t)
				f.cont = store
				f.chatAttempt, f.wsAttempt = rejectedPipelineAttempt{code: 500}, rejectedPipelineAttempt{code: 500}
				if format == domain.FormatOpenAIResponsesWS {
					c, done := f.openWS(t, `{"type":"response.create",`+tc.body[1:])
					requireFileWSError(t, readResponsesWSFrame(t, c), 400)
					_ = c.CloseNow()
					waitAdmissionWSDone(t, done)
				} else {
					require.Equal(t, 400, postMedia(f.Proxy, "/v1/responses", tc.body).Code)
				}
				require.Empty(t, f.attempts.snapshot(), "ambiguous predecessor must not reach static dispatch")
				require.Zero(t, hook.n.Load())
			})
		}
	}
}

func TestAdmissionContinuationDuplicateOnWake(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	f := newAdmissionRoute(t, resp, resp)
	f.accounts[1].Template.CredentialType, f.accounts[1].Ext = credential.TypeCodexPAT, codexPATExt(2, "pat")
	f.reload(t)
	static, _ := f.hold(t, resp)
	f.hold(t, resp)
	_, store, hook := contFixture(t)
	f.cont = store
	done := f.follow(t, escapedDuplicatePrevious)
	static.Handle.Release()
	w := <-done
	require.Equal(t, 400, w.Code, w.Body.String())
	require.Empty(t, f.calls)
	require.Zero(t, hook.n.Load())
}

func TestAdmissionContinuationOrdinaryNoAllocs(t *testing.T) {
	body := []byte(`{"model":"gpt-4o","input":"hi","metadata":{"previous_response_id":"nested"}}`)
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		var vals [6][]byte
		dup, hints := scanRequestFields(body, domain.FormatOpenAIResponses, &vals)
		id, ambiguous := hints.previous.materialize(body)
		if dup != "" || id != "" || ambiguous {
			t.Fatal("nested predecessor should not affect routing")
		}
	}))
}

func TestMixedPreviousNoStaticRetry(t *testing.T) {
	for _, format := range []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS} {
		for _, tc := range []struct {
			name, body  string
			first, tail *domain.AccountExt
			lookups     int
			degraded    bool
		}{
			{"bps", admissionFollowUp, &domain.AccountExt{AccountID: 1, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON)}, siwcGuardExt(3, "at", "rt"), 0, false},
			{"siwc", admissionFollowUp, siwcGuardExt(1, "at", "rt"), &domain.AccountExt{AccountID: 3, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON)}, 0, false},
			{"bps degraded tail", admissionFollowUp, &domain.AccountExt{AccountID: 1, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON)}, siwcGuardExt(3, "at", "rt"), 0, true},
			{"siwc degraded tail", admissionFollowUp, siwcGuardExt(1, "at", "rt"), &domain.AccountExt{AccountID: 3, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON)}, 0, true},
			{"codex miss", admissionFollowUp, codexPATExt(1, "pat"), nil, 1, false},
			{"ordinary", `{"model":"gpt-4o","input":"hi"}`, codexPATExt(1, "pat"), nil, 0, false},
			{"bps duplicate", duplicatePrevious, &domain.AccountExt{AccountID: 1, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON)}, nil, 0, false},
			{"siwc duplicate", escapedDuplicatePrevious, siwcGuardExt(1, "at", "rt"), nil, 0, false},
			{"codex duplicate", duplicatePrevious, codexPATExt(1, "pat"), nil, 0, false},
		} {
			t.Run(string(format)+"/"+tc.name, func(t *testing.T) {
				formats := []domain.RequestFormat{format, format}
				if tc.tail != nil {
					formats = append(formats, format)
				}
				f := newAdmissionRoute(t, formats...)
				for _, ext := range []*domain.AccountExt{tc.first, tc.tail} {
					if ext != nil {
						a := f.accounts[ext.AccountID-1]
						a.Template.CredentialType, a.Ext = ext.CredentialType, ext
					}
				}
				f.reload(t)
				if tc.degraded {
					// Both SDKs can bypass lookup. A retry must skip the unbound
					// static account even when it shares its lane with the fallback.
					f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(format), "gpt-4o"), &scheduler.RouteDecision{
						Primary: compiledCandidates([]int64{1}), Degraded: compiledCandidates([]int64{2, 3}),
					})
				}
				_, store, hook := contFixture(t)
				f.cont, f.cfg.FailoverAttempts = store, 2
				f.chatAttempt, f.wsAttempt = rejectedPipelineAttempt{code: 500}, rejectedPipelineAttempt{code: 500}
				if format == domain.FormatOpenAIResponsesWS {
					c, done := f.openWS(t, `{"type":"response.create",`+tc.body[1:])
					require.Contains(t, string(readResponsesWSFrame(t, c)), `"error"`)
					_ = c.CloseNow()
					waitAdmissionWSDone(t, done)
				} else {
					require.Equal(t, 502, postMedia(f.Proxy, "/v1/responses", tc.body).Code)
				}
				require.NotEmpty(t, f.attempts.snapshot(), "SDK must still receive the first attempt")
				require.EqualValues(t, tc.lookups, hook.n.Load())
				first, _ := f.sched.Runtime(1)
				require.NotNil(t, first.LastUsedAt)
				static, _ := f.sched.Runtime(2)
				require.Equal(t, tc.name == "ordinary", static.LastUsedAt != nil, "unverified previous must not reserve a static account")
				if tc.degraded {
					rows := f.attempts.snapshot()
					require.Len(t, rows, 2)
					require.EqualValues(t, 3, rows[1].AccountID)
					require.Equal(t, "degraded", rows[1].Lane)
				}
				if tc.tail != nil {
					tail, _ := f.sched.Runtime(3)
					require.NotNil(t, tail.LastUsedAt, "bypass remains eligible after a skipped static account")
				}
			})
		}
	}
}

func TestAdmissionContinuationMixedBypass(t *testing.T) {
	f := newAdmissionRoute(t, domain.FormatOpenAIResponses, domain.FormatOpenAIResponses)
	_, f.accounts[1] = preDeliveryBPSAccount(2, &domain.AccountExt{AccountID: 2, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON)})
	f.accounts[1].MaxConcurrency = 1
	f.reload(t)
	_, s, hook := contFixture(t)
	f.cont = s
	f.hold(t, domain.FormatOpenAIResponses)
	b, _ := f.hold(t, domain.FormatOpenAIResponses)
	done := f.follow(t, admissionFollowUp)
	require.Zero(t, hook.n.Load())
	b.Handle.Release()
	w := <-done
	require.Equal(t, 503, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "BPS responses unavailable")
	require.Zero(t, hook.n.Load(), "selected BPS bypasses binding lookup")
}
