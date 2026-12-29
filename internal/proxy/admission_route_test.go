// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/supplier"
)

// Exercise real HTTP handlers through dispatch, replacing only the network.
type admissionFixture struct {
	*Proxy
	accounts []*domain.Account
	mu       sync.Mutex // early observations during a wait can precede a timer-driven dispatch
	calls    []AttemptOutcome
	status   int
	attempts captureAttemptSink
	logs     captureLogStore
}

func newAdmissionRoute(t *testing.T, formats ...domain.RequestFormat) *admissionFixture {
	t.Helper()
	f := &admissionFixture{status: 200}
	for i, format := range formats {
		id := int64(i + 1)
		tpl := &domain.Template{ID: id, Name: "t", BaseURL: "https://cont.invalid", CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{format}, Models: []string{"gpt-4o"}}
		a := contAcc(id, tpl, "sk-upstream", tpl.BaseURL)
		a.MaxConcurrency = 1
		f.accounts = append(f.accounts, a)
	}
	f.Proxy = newPatchProxy(t, nil, map[int64][]*domain.Account{10: f.accounts}, nil, &f.logs, "", roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		f.mu.Lock()
		f.calls = append(f.calls, pipelineBase(dispatchFromContext(r.Context()).attempt))
		f.mu.Unlock()
		body := `{"model":"gpt-4o","usage":{"input_tokens":3,"output_tokens":2,"prompt_tokens":3,"completion_tokens":2},"output":[],"content":[{"type":"text","text":"ok"}],"data":[],"totalTokens":5}`
		if f.status != 200 {
			body = `{"error":{"message":"no"}}`
		}
		return &http.Response{StatusCode: f.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	f.cfg.ConcurrencyWaitTimeout, f.cfg.AffinityWaitTimeout = 2*time.Second, 150*time.Millisecond
	f.cfg.FailoverAttempts = 1
	f.waiting = admission.New(8)
	f.SetAttemptLogs(&f.attempts)
	f.key("ck-1", 1)
	return f
}

type admissionOwnerCaller struct {
	UpstreamCaller
	req *http.Request
	ctx context.Context
}

func (c *admissionOwnerCaller) Call(ctx context.Context, w http.ResponseWriter, r *http.Request, id string, group int64,
	start time.Time, sel *api.Selection, cred string, body []byte, stream bool) (int, []byte, bool, error) {
	c.req, c.ctx = r, ctx
	return c.UpstreamCaller.Call(ctx, w, r, id, group, start, sel, cred, body, stream)
}

func TestAdmissionOwnerDispatch(t *testing.T) {
	f := newAdmissionRoute(t, domain.FormatOpenAIChat)
	caller := &admissionOwnerCaller{UpstreamCaller: f.callers[domain.FormatOpenAIChat]}
	f.callers[domain.FormatOpenAIChat] = caller
	r, w := chatReq("ck-1"), httptest.NewRecorder()
	f.HandleChat(w, r)
	require.Equal(t, http.StatusOK, w.Code)
	require.Same(t, r, caller.req, "dispatch must not replace the transport request")
	require.Nil(t, r.Context().Value(ctxKeyReqMeta{}))
	require.NotNil(t, dispatchFromContext(caller.ctx))
	rm, _ := caller.ctx.Value(ctxKeyReqMeta{}).(*reqMeta)
	require.NotNil(t, rm)
	require.EqualValues(t, 1, rm.meta.KeyID)
}

func (f *admissionFixture) key(raw string, id int64, converts ...domain.ProtocolConvert) {
	m := activeKey(id, id, 10)
	m.UserMaxConc, m.KeyMaxConc = 1, 1
	m.ProtocolConverts = converts
	f.auth.Upsert(raw, m)
}

func (f *admissionFixture) reload(t testing.TB) {
	t.Helper()
	require.NoError(t, f.sched.InvalidateAllSync())
	publishTestRoutes(t, f.sched)
}

func (f *admissionFixture) hold(t *testing.T, format domain.RequestFormat) (*api.Selection, api.Attempt) {
	t.Helper()
	s, _, a, err := f.selectWithPlan(10, format, "gpt-4o", api.AttemptPlanIdentity{RequestID: "holder", UserID: 1}, scheduler.Execution{ApplyModelMapping: true})
	require.NoError(t, err)
	t.Cleanup(s.Handle.Release)
	return s, a
}

func (f *admissionFixture) parked(t *testing.T) int {
	t.Helper()
	synctest.Wait()
	n, size := f.waiting.Depth()
	require.Equal(t, 1, n)
	require.Positive(t, size)
	require.Zero(t, f.auth.InFlightUsers()[1])
	require.Zero(t, f.auth.gate.store.Load().keys[1].Load())
	f.mu.Lock()
	n = len(f.calls)
	f.mu.Unlock()
	require.Zero(t, n)
	require.Empty(t, f.attempts.snapshot())
	require.Zero(t, f.rec.Pending())
	return size
}

func (f *admissionFixture) dispatched(t *testing.T, w *httptest.ResponseRecorder, account int64) {
	t.Helper()
	requireGateDepth(t, f.Proxy, 0, 0)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Len(t, f.calls, 1)
	require.Equal(t, account, f.calls[0].AccountID)
	require.EqualValues(t, 1, f.calls[0].Ordinal)
	require.Zero(t, f.auth.InFlightUsers()[1])
	require.Zero(t, f.auth.gate.store.Load().keys[1].Load())
	ri, ok := f.sched.Runtime(account)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency)
}

func requireNoAccount(t *testing.T, p *Proxy, reason string) {
	t.Helper()
	got := map[string]int64{}
	for k, v := range NewAdmissionStats(p).Stats().(map[string]int64) {
		if strings.HasPrefix(k, "no_account_") && v != 0 {
			got[k] = v
		}
	}
	if reason == "" {
		require.Empty(t, got)
	} else {
		require.Equal(t, map[string]int64{"no_account_" + reason + "_total": 1}, got)
	}
}

func TestNoAccountReasons(t *testing.T) {
	const chat, resp = domain.FormatOpenAIChat, domain.FormatOpenAIResponses
	for _, tc := range []struct {
		name, want string
		ids        []int64
	}{
		{"empty plan", "empty", nil}, {"missing leaf", "stale", []int64{99}},
		{"both disabled", "health", []int64{1, 3}}, {"owner mismatch", "supplier", []int64{2}},
		{"different gates", "mixed", []int64{1, 2}}, {"different lanes", "mixed", []int64{1}},
		{"later candidate wins", "", []int64{1, 2, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmissionRoute(t, chat, chat, chat, chat, resp)
			f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(chat), "gpt-4o"), &scheduler.RouteDecision{Primary: compiledCandidates(tc.ids)})
			f.sched.FailAccount(1)
			f.sched.FailAccount(3)
			snap := supplier.NewSupplierSnapshot(time.Minute)
			snap.Store(map[int64]int64{2: 100, 5: 100}, map[int64]int{100: 10000}, time.Unix(0, 0))
			f.sched.SetSupplierAdmission(snap)
			wantScans := 1
			if tc.name == "different lanes" {
				f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
				wantScans = 2
			}
			scans := 0
			f.sched.SetInstancesProvider(gateOnN(func() { scans++ }))
			w := chatOnce(f.Proxy, "ck-1")
			require.Equal(t, wantScans, scans)
			if tc.want == "" {
				require.Equal(t, 200, w.Code, w.Body.String())
				require.EqualValues(t, 4, f.calls[0].AccountID)
			} else {
				require.Equal(t, 429, w.Code, w.Body.String())
				require.Contains(t, w.Body.String(), "no available account")
				require.Empty(t, f.calls)
			}
			requireNoAccount(t, f.Proxy, tc.want)
		})
	}
	t.Run("no scan evidence", func(t *testing.T) {
		f := newAdmissionRoute(t, chat)
		ctx, r, rm := holdAdmissionGate(t, f.Proxy, "ck-1")
		in := f.firstRoute(ctx, r, rm, "no-plan", "gpt-4o", 0)
		for _, tc := range []struct {
			err    error
			status int
			want   string
		}{{api.ErrFormatUnavailable, 404, ""}, {api.ErrPlanNotReady, 503, ""}, {api.ErrAttemptsExhausted, 429, "mixed"}} {
			w := httptest.NewRecorder()
			f.rejectFirst(w, &in, &firstDispatch{err: tc.err}, time.Now())
			require.Equal(t, tc.status, w.Code)
			requireNoAccount(t, f.Proxy, tc.want)
		}
	})
	t.Run("fresh scan after wake", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newAdmissionRoute(t, chat)
			a, _ := f.hold(t, chat)
			w := httptest.NewRecorder()
			go f.HandleChat(w, chatReq("ck-1"))
			f.parked(t)
			requireNoAccount(t, f.Proxy, "")
			f.sched.FailAccount(1)
			a.Handle.Release()
			synctest.Wait()
			require.Equal(t, 429, w.Code)
			requireNoAccount(t, f.Proxy, "health")
		})
	})
	t.Run("countTokens", func(t *testing.T) {
		f := newAdmissionRoute(t, domain.FormatGemini)
		f.sched.FailAccount(1)
		w := postMedia(f.Proxy, "/v1beta/models/gpt-4o:countTokens", `{}`)
		require.Equal(t, 429, w.Code, w.Body.String())
		requireNoAccount(t, f.Proxy, "health")
	})
	t.Run("upgraded WS", func(t *testing.T) {
		f, hooks := newAdmissionWS(t, 1)
		f.sched.FailAccount(1)
		c, done := f.openWS(t, admissionWSFirst)
		require.Contains(t, string(readResponsesWSFrame(t, c)), "no available account")
		_ = c.CloseNow()
		f.wsRejection(t, hooks, done, 429)
		requireNoAccount(t, f.Proxy, "health")
	})
	t.Run("files", func(t *testing.T) {
		f := fileRoute(t, resp)
		_, f.cont, _ = contFixture(t)
		f.waiting = nil
		f.hold(t, resp)
		w := filesDo(f.Proxy, filesUpload(t, "file=audio.wav", "purpose=user_data"))
		require.Equal(t, 429, w.Code, w.Body.String())
		requireNoAccount(t, f.Proxy, "busy")
	})
	t.Run("queue timeout with disabled sibling", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newAdmissionRoute(t, chat, chat)
			f.hold(t, chat)
			f.sched.FailAccount(2)
			w := chatOnce(f.Proxy, "ck-1")
			require.Equal(t, 429, w.Code)
			require.EqualValues(t, 1, f.admission.timeout.Load())
			requireNoAccount(t, f.Proxy, "mixed")
		})
	})
	t.Run("WS queue full with disabled sibling", func(t *testing.T) {
		f, hooks := newAdmissionWS(t, 2)
		f.hold(t, domain.FormatOpenAIResponsesWS)
		f.sched.FailAccount(2)
		ticket := f.waiting.Begin(1, 1, 1, 1, 0)
		require.NotNil(t, ticket)
		defer ticket.Close()
		c, done := f.openWS(t, admissionWSFirst)
		require.Contains(t, string(readResponsesWSFrame(t, c)), "no available account")
		_ = c.CloseNow()
		ticket.Close()
		f.wsRejection(t, hooks, done, 429)
		require.EqualValues(t, 1, f.admission.full.Load())
		requireNoAccount(t, f.Proxy, "mixed")
	})
	t.Run("files template with disabled sibling", func(t *testing.T) {
		f := fileRoute(t, resp, resp)
		f.accounts[1].Template, f.accounts[1].TemplateID = f.accounts[0].Template, 1
		f.reload(t)
		_, f.cont, _ = contFixture(t)
		f.waiting = nil
		f.sched.FailAccount(2)
		upload := func() int {
			return filesDo(f.Proxy, filesUpload(t, "file=audio.wav", "purpose=user_data")).Code
		}
		f.cfg.FilesTemplateID = 99
		require.Equal(t, 503, upload())
		requireNoAccount(t, f.Proxy, "")
		f.cfg.FilesTemplateID = 1
		f.hold(t, resp)
		require.Equal(t, 429, upload())
		requireNoAccount(t, f.Proxy, "mixed")
	})
	t.Run("upstream 429 with busy tail", func(t *testing.T) {
		f := newAdmissionRoute(t, chat, chat)
		f.hold(t, chat)
		publishAdmissionAffinity(f.Proxy, chat, 2, 1) // the busy sibling is checked only on failover
		f.status, f.cfg.FailoverAttempts = 429, 2
		w := chatOnce(f.Proxy, "ck-1")
		require.Len(t, f.calls, 1)
		require.EqualValues(t, 2, f.calls[0].AccountID)
		require.Equal(t, 429, w.Code, w.Body.String())
		requireNoAccount(t, f.Proxy, "")
	})
	for _, userLimit := range []int{1, 2} {
		p := admissionGateProxy(t, userLimit, 1)
		p.waiting = nil
		holdAdmissionGate(t, p, "ck-1")
		require.Equal(t, 429, chatOnce(p, "ck-1").Code)
		requireNoAccount(t, p, "")
	}
}

func TestAdmissionRouteWakeEitherAccount(t *testing.T) {
	for _, id := range []int64{1, 2} {
		synctest.Test(t, func(t *testing.T) {
			f := newAdmissionRoute(t, domain.FormatOpenAIChat, domain.FormatOpenAIChat)
			a, _ := f.hold(t, domain.FormatOpenAIChat)
			b, _ := f.hold(t, domain.FormatOpenAIChat)
			w := httptest.NewRecorder()
			go f.HandleChat(w, chatReq("ck-1"))
			f.parked(t)
			require.EqualValues(t, 1, f.Inflight())
			map[int64]*api.Selection{a.AccountID: a, b.AccountID: b}[id].Handle.Release()
			f.dispatched(t, w, id)
			require.EqualValues(t, 1, f.admission.account.Load())
			require.EqualValues(t, 1, f.admission.admitted.Load())
		})
	}
}

func TestAdmissionRouteRecheckSwitchesTargets(t *testing.T) {
	for _, scenario := range []string{"new target released", "new target queue full", "keeps changing"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const format = domain.FormatOpenAIChat
				f := newAdmissionRoute(t, format, format)
				f.hold(t, format)
				b, _ := f.hold(t, format)
				publish := func(id int64) {
					f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(format), "gpt-4o"),
						&scheduler.RouteDecision{Primary: []scheduler.CompiledCandidate{{AccountID: id}}})
				}
				publish(1)
				if scenario == "new target queue full" {
					q := f.waiting.Begin(2, 2, 1, 1, 0)
					q.Watch(admission.Target{Signal: new(admission.Signal), ID: 2, Limit: 1})
					defer q.Close()
				}
				// instancesN is read after each plan and its root are captured.
				// A is the only candidate during registration; the recheck sees only B.
				scans := 0
				f.sched.SetInstancesProvider(gateOnN(func() {
					scans++
					switch scans {
					case 2:
						publish(2)
					case 4:
						switch scenario {
						case "new target released":
							b.Handle.Release()
						case "keeps changing":
							publish(1)
						}
					}
				}))
				start := time.Now()
				w := chatOnce(f.Proxy, "ck-1")
				require.Zero(t, time.Since(start), "never park on a stale or unconfirmed watch set")
				require.Zero(t, f.admission.account.Load())
				if scenario == "new target released" {
					f.dispatched(t, w, 2)
				} else {
					require.Equal(t, 429, w.Code)
					require.EqualValues(t, 1, f.admission.full.Load())
				}
			})
		})
	}
}

func TestAdmissionRouteTransfersBackToGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAdmissionRoute(t, domain.FormatOpenAIChat)
		a, _ := f.hold(t, domain.FormatOpenAIChat)
		w := httptest.NewRecorder()
		go f.HandleChat(w, chatReq("ck-1"))
		size := f.parked(t)
		_, _, gate := holdAdmissionGate(t, f.Proxy, "ck-1")
		a.Handle.Release()
		requireGateDepth(t, f.Proxy, 1, size)
		require.EqualValues(t, 1, f.admission.user.Load())
		ri, _ := f.sched.Runtime(1)
		require.Zero(t, ri.Concurrency)
		gate.releaseGate()
		f.dispatched(t, w, 1)
		require.EqualValues(t, 1, f.admission.admitted.Load())
	})
}

func TestAdmissionRouteRejection(t *testing.T) {
	for _, how := range []string{"disabled", "full", "bytes", "timeout", "cancel stream", "shutdown", "revoke"} {
		t.Run(how, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAdmissionRoute(t, domain.FormatOpenAIChat)
				a, _ := f.hold(t, domain.FormatOpenAIChat)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := httptest.NewRecorder()
				r := chatRequest("ck-1", true).WithContext(ctx)
				var ticket *admission.Ticket
				switch how {
				case "disabled":
					f.waiting = nil
				case "full":
					ticket = f.waiting.Begin(1, 1, 1, 1, 0)
				case "bytes":
					ticket = f.waiting.Begin(2, 2, 1, 1, 64<<20)
				}
				if ticket != nil {
					defer ticket.Close()
				}
				done := make(chan struct{})
				go func() { f.HandleChat(w, r); close(done) }()
				want := 429
				switch how {
				case "cancel stream":
					f.parked(t)
					cancel()
					a.Handle.Release()
					want = 499
				case "shutdown":
					f.parked(t)
					f.StopAdmission()
					want = 503
				case "revoke":
					f.parked(t)
					f.auth.Delete("ck-1")
					a.Handle.Release()
					want = 401
				}
				<-done
				if want == 499 {
					require.Empty(t, w.Body.String())
				} else {
					require.Equal(t, want, w.Code, w.Body.String())
				}
				if want == 429 {
					require.Equal(t, "1", w.Header().Get("Retry-After"))
					require.Contains(t, w.Body.String(), "no available account")
					requireNoAccount(t, f.Proxy, "busy")
				} else {
					requireNoAccount(t, f.Proxy, "")
				}
				if how == "timeout" {
					require.EqualValues(t, 1, f.admission.timeout.Load())
				}
				if ticket != nil {
					require.EqualValues(t, 1, f.admission.full.Load())
					ticket.Close()
				}
				if f.waiting != nil {
					requireGateDepth(t, f.Proxy, 0, 0)
				}
				require.Zero(t, f.Inflight())
				require.Empty(t, f.calls)
				require.Empty(t, f.attempts.snapshot())
				require.Zero(t, f.rec.Pending())
				_, rows := drainSurface(t, f.Proxy, &captureLogStore{}, &f.logs)
				require.Len(t, rows, 1)
				require.Equal(t, want, rows[0].StatusCode)
			})
		})
	}
}

func (f *admissionFixture) replaceWithBPS(t *testing.T, id int64) {
	t.Helper()
	_, a := preDeliveryBPSAccount(id, &domain.AccountExt{AccountID: id, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON)})
	a.MaxConcurrency = 1
	f.accounts[id-1] = a
	f.reload(t)
}

func TestConvertedResponsesSkipsNativeOnlyProvider(t *testing.T) {
	for _, tc := range []struct {
		dir        domain.ProtocolConvert
		path, body string
	}{
		{domain.ProtocolConvertChatToResp, "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`},
		{domain.ProtocolConvertMessToResp, "/v1/messages", `{"model":"gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
		{domain.ProtocolConvertGeminiToResp, "/v1beta/models/gpt-4o:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	} {
		for _, variant := range []string{"mixed", "only"} {
			t.Run(string(tc.dir)+"/"+variant, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					formats := []domain.RequestFormat{domain.FormatOpenAIResponses}
					if variant == "mixed" {
						formats = append(formats, domain.FormatOpenAIResponses)
					}
					f := newAdmissionRoute(t, formats...)
					f.replaceWithBPS(t, 1)
					f.key("ck-1", 1, tc.dir)
					r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
					r.Header.Set("Authorization", "Bearer ck-1")
					w := httptest.NewRecorder()
					AIRouter(f.Proxy).ServeHTTP(w, r)
					if variant == "mixed" {
						f.dispatched(t, w, 2)
					} else {
						require.Equal(t, 404, w.Code, w.Body.String())
						require.Empty(t, w.Header().Get("Retry-After"))
						require.Empty(t, f.calls)
					}
					ri, ok := f.sched.Runtime(1)
					require.True(t, ok)
					require.Nil(t, ri.LastUsedAt)
					require.Zero(t, ri.Concurrency)
					require.Empty(t, f.attempts.snapshot())
					require.Zero(t, f.admission.account.Load())
				})
			})
		}
	}
}

func TestConvertedResponsesHeldNativeNeverWatched(t *testing.T) {
	f := newAdmissionRoute(t, domain.FormatOpenAIResponses)
	f.replaceWithBPS(t, 1)
	_, a := f.hold(t, domain.FormatOpenAIResponses)
	require.EqualValues(t, 1, a.AccountID, "native Responses can reserve BPS")
	ctx, r, rm := holdAdmissionGate(t, f.Proxy, "ck-1")
	in := f.firstRoute(ctx, r, rm, "converted", "gpt-4o", 32)
	in.fallback = domain.ProtocolConvertChatToResp
	q := f.waiting.Begin(1, 1, 1, 1, 32)
	require.NotNil(t, q)
	defer q.Close()
	var d firstDispatch
	first := f.scanFirst(&in, &d, false, q, nil)
	require.ErrorIs(t, d.err, api.ErrTransportUnsupported)
	require.False(t, first.Busy)
	require.False(t, q.Armed())
}

func TestConvertedResponsesWakeOnlyOnCompatibleCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const format = domain.FormatOpenAIResponses
		f := newAdmissionRoute(t, format, format)
		f.replaceWithBPS(t, 1)
		f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
		publishAdmissionAffinity(f.Proxy, format, 1, 2)
		native, _ := f.hold(t, format)
		other, _ := f.hold(t, format)
		w := httptest.NewRecorder()
		go f.HandleChat(w, stickyChat("ck-1"))
		f.parked(t)
		native.Handle.Release()
		f.parked(t)
		require.EqualValues(t, 1, f.admission.account.Load())
		other.Handle.Release()
		f.dispatched(t, w, 2)
		require.Zero(t, f.admission.affinitySpill.Load(), "incompatible preference cannot trigger grace")
	})
}

func TestConvertedResponsesRetryKeepsUpstreamFailure(t *testing.T) {
	const format = domain.FormatOpenAIResponses
	f := newAdmissionRoute(t, format, format)
	f.replaceWithBPS(t, 1)
	f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
	publishAdmissionAffinity(f.Proxy, format, 2, 1)
	f.waiting = nil
	f.status, f.cfg.FailoverAttempts = 500, 2
	w := chatOnce(f.Proxy, "ck-1")
	require.Equal(t, 502, w.Code, w.Body.String())
	require.Len(t, f.calls, 1)
	require.EqualValues(t, 2, f.calls[0].AccountID)
	require.EqualValues(t, 1, f.calls[0].Ordinal)
	ri, ok := f.sched.Runtime(1)
	require.True(t, ok)
	require.Nil(t, ri.LastUsedAt, "retry must skip the incompatible tail")
}

func TestAdmissionRouteBusyMissingFallback(t *testing.T) {
	for _, target := range []string{"absent", "incompatible"} {
		t.Run(target, func(t *testing.T) {
			formats := []domain.RequestFormat{domain.FormatOpenAIChat}
			if target == "incompatible" {
				formats = append([]domain.RequestFormat{domain.FormatOpenAIResponses}, formats...)
			}
			f := newAdmissionRoute(t, formats...)
			if target == "incompatible" {
				f.replaceWithBPS(t, 1)
			}
			f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
			f.hold(t, domain.FormatOpenAIChat)
			f.waiting = nil
			w := chatOnce(f.Proxy, "ck-1")
			require.Equal(t, 429, w.Code, w.Body.String())
			require.Equal(t, "1", w.Header().Get("Retry-After"))
			require.Empty(t, f.calls)
			requireNoAccount(t, f.Proxy, "busy")
		})
	}
}

func TestAdmissionRouteBlanketMissingFallbackNoWait(t *testing.T) {
	const format = domain.FormatOpenAIChat
	f := newAdmissionRoute(t, format)
	f.accounts[0].Template.Models = nil
	f.reload(t)
	f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(format), "gpt-4o"), nil)
	f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
	f.hold(t, format)
	f.waiting = nil
	for _, tc := range []struct {
		model  string
		status int
		retry  string
	}{
		{"gpt-4o", 429, "1"},
		{"", 404, ""},
	} {
		media := mediaChat
		if tc.model == "" {
			media = strings.Replace(media, `"model":"gpt-4o",`, "", 1)
		}
		for _, body := range []string{`{"model":"` + tc.model + `","messages":[]}`, media} {
			w := postMedia(f.Proxy, "/v1/chat/completions", body)
			require.Equal(t, tc.status, w.Code, "model=%q: %s", tc.model, w.Body.String())
			require.Equal(t, tc.retry, w.Header().Get("Retry-After"))
			require.Empty(t, f.calls)
			require.Empty(t, f.attempts.snapshot())
			require.Zero(t, f.admission.account.Load())
		}
	}
}

func TestAdmissionRouteConvertedFallback(t *testing.T) {
	for _, tc := range []struct {
		name              string
		direct, converted bool
		winner            int64
	}{
		{"both ready", false, false, 1}, {"converted ready", true, false, 2}, {"converted wakes", true, true, 2}, {"direct wakes", true, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAdmissionRoute(t, domain.FormatOpenAIChat, domain.FormatOpenAIResponses)
				f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
				var a, b *api.Selection
				if tc.direct {
					a, _ = f.hold(t, domain.FormatOpenAIChat)
				}
				if tc.converted {
					b, _ = f.hold(t, domain.FormatOpenAIResponses)
				}
				w := httptest.NewRecorder()
				go f.HandleChat(w, chatRequest("ck-1", false))
				if tc.converted {
					f.parked(t)
					if tc.winner == 1 {
						a.Handle.Release()
					} else {
						b.Handle.Release()
					}
				} else {
					require.Zero(t, f.admission.account.Load())
				}
				f.dispatched(t, w, tc.winner)
				requireNoAccount(t, f.Proxy, "")
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		f := newAdmissionRoute(t, domain.FormatOpenAIChat)
		f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
		f.hold(t, domain.FormatOpenAIChat)
		w := chatOnce(f.Proxy, "ck-1")
		require.Equal(t, 429, w.Code, w.Body.String())
		require.EqualValues(t, 1, f.admission.timeout.Load())
	})
}

func TestAdmissionRoutePeerObserverOnlyOnPark(t *testing.T) {
	f := newAdmissionRoute(t, domain.FormatOpenAIChat)
	ctx, r, rm := holdAdmissionGate(t, f.Proxy, "ck-1")
	in := f.firstRoute(ctx, r, rm, "queued", "gpt-4o", 512)
	in.client = dialPatchWS(t, newPatchWSUpstream(t, &patchWSHooks{}), nil)
	defer rm.closeWS(in.client)
	ready := f.admitFirst(&in)
	require.NotNil(t, ready.sel)
	ready.release()
	require.Nil(t, rm.wait)
	f.hold(t, domain.FormatOpenAIChat)
	ticket := f.waiting.Begin(1, 1, 1, 1, 0)
	require.Same(t, errTooMany, f.admitFirst(&in).local)
	require.Nil(t, rm.wait.ws.done, "no reader for a full queue")
	ticket.Close()
	done := make(chan firstDispatch, 1)
	go func() { done <- f.admitFirst(&in) }()
	require.Eventually(t, func() bool { return f.admission.account.Load() == 1 }, time.Second, time.Millisecond)
	n, size := f.waiting.Depth()
	require.Equal(t, 1, n)
	require.Equal(t, 512, size)
	_ = in.client.CloseNow()
	require.Same(t, errAdmissionCancelled, (<-done).local)
	require.NotNil(t, rm.wait.ws.done)
	n, size = f.waiting.Depth()
	require.Zero(t, n)
	require.Zero(t, size)
	require.Zero(t, f.auth.InFlightUsers()[1])
}

func TestAdmissionRouteCancelAfterConversion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAdmissionRoute(t, domain.FormatOpenAIResponses)
		f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
		a, _ := f.hold(t, domain.FormatOpenAIResponses)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		convert := convertRequest
		defer func() { convertRequest = convert }()
		convertRequest = func(body []byte, dir domain.ProtocolConvert) ([]byte, error) {
			cancel()
			return convert(body, dir)
		}
		w := httptest.NewRecorder()
		go f.HandleChat(w, chatReq("ck-1").WithContext(ctx))
		f.parked(t)
		a.Handle.Release()
		requireGateDepth(t, f.Proxy, 0, 0)
		require.Empty(t, f.calls, "cancelled before dispatch handoff")
		require.Empty(t, w.Body.String())
		require.Zero(t, f.admission.admitted.Load())
		require.EqualValues(t, 1, f.admission.cancelled.Load())
		ri, _ := f.sched.Runtime(1)
		require.Zero(t, ri.Concurrency)
	})
}

func TestAdmissionRouteConversionStillInBudget(t *testing.T) {
	for _, scenario := range []string{"late success", "cancel plus error", "shutdown plus error"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAdmissionRoute(t, domain.FormatOpenAIResponses, domain.FormatOpenAIChat)
				f.sched.FailAccount(2) // a losing direct lane is discarded once the converted lane wins
				f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
				publishAdmissionAffinity(f.Proxy, domain.FormatOpenAIResponses, 1)
				a, _ := f.hold(t, domain.FormatOpenAIResponses)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				convert := convertRequest
				defer func() { convertRequest = convert }()
				convertRequest = func(body []byte, dir domain.ProtocolConvert) ([]byte, error) {
					switch scenario {
					case "cancel plus error":
						cancel()
						return nil, context.Canceled
					case "shutdown plus error":
						f.StopAdmission()
						return nil, context.Canceled
					default:
						<-time.After(1100 * time.Millisecond)
						return convert(body, dir)
					}
				}
				w := httptest.NewRecorder()
				done := make(chan struct{})
				go func() { f.HandleChat(w, stickyChat("ck-1").WithContext(ctx)); close(done) }()
				f.parked(t)
				<-time.After(time.Second)
				a.Handle.Release()
				<-done
				require.Zero(t, f.admission.affinityHit.Load()+f.admission.affinitySpill.Load(), "conversion did not reach promotion")
				want := 429
				switch scenario {
				case "cancel plus error":
					want = 499
					require.Empty(t, w.Body.String())
					require.EqualValues(t, 1, f.admission.cancelled.Load())
				case "shutdown plus error":
					want = 503
					require.Equal(t, want, w.Code)
				default:
					require.Equal(t, want, w.Code)
					require.EqualValues(t, 1, f.admission.timeout.Load())
					requireNoAccount(t, f.Proxy, "busy")
				}
				_, rows := drainSurface(t, f.Proxy, &captureLogStore{}, &f.logs)
				require.Len(t, rows, 1)
				require.Equal(t, want, rows[0].StatusCode)
				require.Empty(t, f.calls)
				require.Zero(t, f.admission.admitted.Load())
				ri, _ := f.sched.Runtime(1)
				require.Zero(t, ri.Concurrency)
			})
		})
	}
}

func TestAdmissionRouteNoWaitingOnRealFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAdmissionRoute(t, domain.FormatOpenAIChat, domain.FormatOpenAIChat)
		f.status = 500
		f.cfg.FailoverAttempts = 2
		f.hold(t, domain.FormatOpenAIChat)
		w := chatOnce(f.Proxy, "ck-1")
		require.Equal(t, 502, w.Code, w.Body.String())
		require.Len(t, f.calls, 1)
		require.Len(t, f.attempts.snapshot(), 1)
		require.Zero(t, f.admission.account.Load())
	})
}

func TestAdmissionRouteModelLessDefault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAdmissionRoute(t, domain.FormatOpenAISearch)
		f.accounts[0].Template.Models = nil
		f.reload(t)
		f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(domain.FormatOpenAISearch), "gpt-4o"), nil)
		f.hold(t, domain.FormatOpenAISearch)
		request := func() *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"query":"hi"}`))
			r.Header.Set("Authorization", "Bearer ck-1")
			f.HandleSearch(w, r)
			return w
		}
		// Even after a release, Attempt.Validate would require a model.
		start := time.Now()
		w := request()
		require.Equal(t, 404, w.Code, w.Body.String())
		require.JSONEq(t, searchFormatGate404Body, w.Body.String())
		require.Zero(t, time.Since(start))
		require.Zero(t, f.admission.account.Load())
		requireGateDepth(t, f.Proxy, 0, 0)
		f.waiting = nil
		require.Equal(t, 429, request().Code, "disabled waiting retains the existing busy response")
		require.Empty(t, f.calls)
	})
}

func TestAdmissionContinuationModelLessPin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const format = domain.FormatOpenAIResponsesWS
		f := newAdmissionRoute(t, format)
		f.accounts[0].Template.Models = nil
		f.reload(t)
		f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(format), "gpt-4o"), nil)
		_, bound := f.hold(t, format)
		ctx, r, rm := holdAdmissionGate(t, f.Proxy, "ck-1")
		rm.format = format
		in := f.firstRoute(ctx, r, rm, "req", "", 32)
		in.ref.RouteClassID = bound.RouteClassID
		in.pin = &scheduler.AdmissionPin{AccountID: bound.AccountID, Fingerprint: bound.CandidateFingerprint, IdentityRevision: bound.IdentityRevision}
		d := f.admitFirst(&in)
		require.Nil(t, d.sel)
		require.ErrorIs(t, d.err, api.ErrFormatUnavailable, "a busy exact pin must never look like success without a lease")
		require.Nil(t, d.local)
		require.Zero(t, f.admission.account.Load())
		require.Nil(t, rm.wait, "no queue metadata for an invalid request")
	})
}

func TestAdmissionRouteSpecialFormats(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		format     domain.RequestFormat
		op         domain.OperationTag
	}{
		{"images default bucket", "/v1/images/edits", domain.FormatOpenAIImages, domain.OpImagesEdits},
		{"search", "/v1/alpha/search", domain.FormatOpenAISearch, domain.OpSearch},
		{"count", "/v1beta/models/gpt-4o:countTokens", domain.FormatGemini, domain.OpGeminiGenerate},
		{"generate", "/v1beta/models/gpt-4o:generateContent", domain.FormatGemini, domain.OpGeminiGenerate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAdmissionRoute(t, tc.format)
				tpl := f.accounts[0].Template
				switch tc.format {
				case domain.FormatOpenAIImages:
					tpl.Models = nil
					f.reload(t)
				case domain.FormatOpenAISearch:
					tpl.ModelMapping = map[string]domain.ModelMappingEntry{"gpt-4o": {MappedModel: "other", Mode: domain.ModelMappingModeExplicit}}
					f.reload(t)
				}
				a, _ := f.hold(t, tc.format)
				r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"model":"gpt-4o","contents":[]}`))
				r.Header.Set("Authorization", "Bearer ck-1")
				w := httptest.NewRecorder()
				go AIRouter(f.Proxy).ServeHTTP(w, r)
				f.parked(t)
				a.Handle.Release()
				f.dispatched(t, w, 1)
				require.Equal(t, string(tc.op), string(f.calls[0].OperationTag))
				require.Equal(t, "gpt-4o", f.calls[0].MappedModel)
				if tc.name == "count" {
					require.Zero(t, f.rec.Pending())
					require.Contains(t, w.Body.String(), "totalTokens")
				}
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		f := newAdmissionRoute(t, domain.FormatGemini)
		tpl := f.accounts[0].Template
		tpl.CredentialType = credential.TypeCustom
		tpl.Upstream = domain.NewTemplateUpstream(map[string]string{"gemini": "v1beta/models/{model}:generateContent"}, nil)
		f.reload(t)
		f.hold(t, domain.FormatGemini)
		before := GeminiCountTokensUnsupported()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-4o:countTokens", strings.NewReader(`{}`))
		r.Header.Set("Authorization", "Bearer ck-1")
		AIRouter(f.Proxy).ServeHTTP(w, r)
		require.Equal(t, 404, w.Code, w.Body.String())
		requireNoAccount(t, f.Proxy, "")
		require.EqualValues(t, before+1, GeminiCountTokensUnsupported())
		require.Zero(t, f.admission.account.Load())
	})
}

// A one-node ring makes the preferred domain independent of hash values.
func publishAdmissionAffinity(p *Proxy, format domain.RequestFormat, ids ...int64) {
	accounts := make([]scheduler.CacheDomainAccount, len(ids))
	for i, id := range ids {
		accounts[i] = scheduler.CacheDomainAccount{AccountID: id, Domain: "same"}
	}
	if len(accounts) > 1 {
		accounts[len(accounts)-1].Domain = "other"
	}
	p.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(format), "gpt-4o"), &scheduler.RouteDecision{
		Primary: compiledCandidates(ids), CacheDomainRing: scheduler.CacheDomainRing{Nodes: []scheduler.CacheDomainNode{{Domain: "same"}}, Domains: []string{"same"}}, CacheDomainAccounts: accounts,
	})
}

func stickyChat(raw string) *http.Request {
	r := chatRequest(raw, false)
	r.Header.Set("Session-Id", "sticky")
	return r
}

func TestAdmissionAffinityAfterGrace(t *testing.T) {
	const chat, resp = domain.FormatOpenAIChat, domain.FormatOpenAIResponses
	for _, tc := range []struct {
		name                 string
		a, b                 domain.RequestFormat
		winner, hits, spills int64
	}{
		{"preferred wins general wait", chat, chat, 1, 1, 0},
		{"other domain wins", chat, chat, 2, 0, 1},
		{"converted preference wins", resp, resp, 1, 1, 0},
		{"fallback has its own preferred domain", chat, resp, 2, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAdmissionRoute(t, tc.a, tc.b)
				if tc.b == resp {
					f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
				}
				if tc.a == tc.b {
					publishAdmissionAffinity(f.Proxy, tc.a, 1, 2)
				} else {
					publishAdmissionAffinity(f.Proxy, tc.a, 1)
					publishAdmissionAffinity(f.Proxy, tc.b, 2)
				}
				a, _ := f.hold(t, tc.a)
				b, _ := f.hold(t, tc.b)
				w := httptest.NewRecorder()
				go f.HandleChat(w, stickyChat("ck-1"))
				f.parked(t)
				<-time.After(160 * time.Millisecond)
				f.parked(t)
				require.EqualValues(t, 2, f.admission.account.Load(), "grace elapsed with both routes busy")
				map[int64]*api.Selection{a.AccountID: a, b.AccountID: b}[tc.winner].Handle.Release()
				f.dispatched(t, w, tc.winner)
				require.Equal(t, tc.hits, f.admission.affinityHit.Load())
				require.Equal(t, tc.spills, f.admission.affinitySpill.Load())
			})
		})
	}
}

func TestAdmissionAffinityGraceAtTotalOneOrdinaryScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAdmissionRoute(t, domain.FormatOpenAIChat, domain.FormatOpenAIChat)
		publishAdmissionAffinity(f.Proxy, domain.FormatOpenAIChat, 1, 2)
		f.hold(t, domain.FormatOpenAIChat)
		f.hold(t, domain.FormatOpenAIChat)
		f.cfg.ConcurrencyWaitTimeout = f.cfg.AffinityWaitTimeout
		start := time.Now()
		var scans int
		// Each reservation walk reads the scheduler's share exactly once.
		f.sched.SetInstancesProvider(gateOnN(func() {
			if time.Since(start) >= 150*time.Millisecond {
				scans++
			}
		}))
		w := httptest.NewRecorder()
		f.HandleChat(w, stickyChat("ck-1"))
		require.Equal(t, 429, w.Code)
		require.Equal(t, 1, scans, "a failed final spill must not start another registration cycle")
		require.EqualValues(t, 1, f.admission.account.Load())
		require.EqualValues(t, 1, f.admission.timeout.Load())
		requireGateDepth(t, f.Proxy, 0, 0)
	})
}

func TestAdmissionAffinityGraceNeverRenews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAdmissionRoute(t, domain.FormatOpenAIChat, domain.FormatOpenAIChat)
		publishAdmissionAffinity(f.Proxy, domain.FormatOpenAIChat, 1, 2)
		a, _ := f.hold(t, domain.FormatOpenAIChat)
		w := httptest.NewRecorder()
		start := time.Now()
		done := make(chan struct{})
		go func() { f.HandleChat(w, stickyChat("ck-1")); close(done) }()
		size := f.parked(t)
		<-time.After(100 * time.Millisecond)
		_, _, gate := holdAdmissionGate(t, f.Proxy, "ck-1")
		a.Handle.Release()
		requireGateDepth(t, f.Proxy, 1, size)
		f.hold(t, domain.FormatOpenAIChat) // another request wins the account before gate promotion
		gate.releaseGate()
		f.parked(t)
		<-done
		require.Equal(t, 150*time.Millisecond, time.Since(start))
		f.dispatched(t, w, 2)
		require.EqualValues(t, 2, f.admission.account.Load())
		require.EqualValues(t, 1, f.admission.affinitySpill.Load())
	})
}

func TestAdmissionAffinityDoesNotSerializeSlots(t *testing.T) {
	f := newAdmissionRoute(t, domain.FormatOpenAIResponses)
	_, f.accounts[0] = preDeliveryCodexAccount(1)
	f.accounts[0].MaxConcurrency = 2
	f.reload(t)
	publishAdmissionAffinity(f.Proxy, domain.FormatOpenAIResponses, 1)
	rm := &reqMeta{meta: projectKey(activeKey(1, 1, 10)), format: domain.FormatOpenAIResponses, HasAffinity: true, AffinityHash: 42}
	in := f.firstRoute(t.Context(), contResponsesReq(`{}`), rm, "a", "gpt-4o", 2)
	a := f.admitFirst(&in)
	require.NotNil(t, a.sel)
	defer a.release()
	in.identity.RequestID = "b"
	b := f.admitFirst(&in)
	require.NotNil(t, b.sel)
	defer b.release()
	require.NotZero(t, a.sel.Handle.Thread())
	require.NotZero(t, b.sel.Handle.Thread())
	require.False(t, a.sel.Handle.Thread() == b.sel.Handle.Thread(), "busy slot must not serialize another lease on this account")
	require.Zero(t, f.admission.account.Load())
}

func admissionBench(tb testing.TB, affinity bool) (direct, enabled func()) {
	tb.Helper()
	p := benchProxy(tb, "https://cont.invalid")
	p.cfg.AffinityWaitTimeout, p.cfg.ConcurrencyWaitTimeout = 150*time.Millisecond, 2*time.Second
	p.waiting = admission.New(8)
	publishAdmissionAffinity(p, domain.FormatOpenAIChat, 1)
	rm := &reqMeta{meta: projectKey(activeKey(1, 1, 10)), format: domain.FormatOpenAIChat, HasAffinity: affinity, AffinityHash: 42}
	r := chatReq("ck-1")
	const id = "0123456789abcdef0123456789abcdef"
	direct = func() {
		s, _, _, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o", api.AttemptPlanIdentity{RequestID: id, UserID: 1}, scheduler.Execution{ApplyModelMapping: true, HasAffinity: affinity, AffinityHash: 42})
		if err != nil {
			panic(err)
		}
		s.Handle.Release()
	}
	enabled = func() {
		in := p.firstRoute(r.Context(), r, rm, id, "gpt-4o", 512)
		d := p.admitFirst(&in)
		if d.sel == nil {
			panic("admission failed")
		}
		d.release()
	}
	return
}

func TestAdmissionRouteNoNewAllocs(t *testing.T) {
	for _, affinity := range []bool{false, true} {
		direct, enabled := admissionBench(t, affinity)
		base := testing.AllocsPerRun(500, direct)
		require.Equal(t, base, testing.AllocsPerRun(500, enabled), "affinity=%t", affinity)
	}
}

func BenchmarkAdmissionFirst(b *testing.B) {
	for _, mode := range []string{"ordinary", "affinity"} {
		direct, enabled := admissionBench(b, mode == "affinity")
		b.Run(mode+"/direct", func(b *testing.B) {
			for b.Loop() {
				direct()
			}
		})
		b.Run(mode+"/enabled", func(b *testing.B) {
			for b.Loop() {
				enabled()
			}
		})
	}
}

func TestAdmissionAffinity(t *testing.T) {
	for _, how := range []string{"hit", "grace", "grace at total", "ineligible", "disabled", "no grace", "same domain", "full preference", "full preference then busy spill", "converted"} {
		t.Run(how, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				format := domain.FormatOpenAIChat
				if how == "converted" {
					format = domain.FormatOpenAIResponses
				}
				f := newAdmissionRoute(t, format, format, format)
				if how == "converted" {
					f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
				}
				a, _ := f.hold(t, format)
				publishAdmissionAffinity(f.Proxy, format, 1, 2)
				winner := int64(2)
				var release *api.Selection
				switch how {
				case "ineligible":
					f.sched.FailAccount(1)
				case "disabled":
					f.waiting = nil
				case "no grace":
					f.cfg.AffinityWaitTimeout = 0
				case "same domain":
					publishAdmissionAffinity(f.Proxy, format, 1, 2, 3)
				case "grace at total":
					f.cfg.ConcurrencyWaitTimeout = f.cfg.AffinityWaitTimeout
				case "full preference", "full preference then busy spill":
					f.key("ck-2", 2)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					go f.HandleChat(httptest.NewRecorder(), stickyChat("ck-2").WithContext(ctx))
					f.parked(t)
					if how == "full preference then busy spill" {
						release, _ = f.hold(t, format)
					}
				}
				w := httptest.NewRecorder()
				start := time.Now()
				done := make(chan struct{})
				go func() { f.HandleChat(w, stickyChat("ck-1")); close(done) }()
				switch how {
				case "hit", "converted":
					f.parked(t)
					a.Handle.Release()
					winner = 1
				case "full preference then busy spill":
					synctest.Wait()
					n, _ := f.waiting.Depth()
					require.Equal(t, 2, n)
					release.Handle.Release()
				}
				<-done
				switch how {
				case "hit", "converted":
					require.EqualValues(t, 1, f.admission.affinityHit.Load())
				case "grace", "grace at total":
					require.Equal(t, 150*time.Millisecond, time.Since(start))
					require.EqualValues(t, 1, f.admission.affinitySpill.Load())
				case "full preference", "full preference then busy spill":
					require.EqualValues(t, 1, f.admission.full.Load())
					require.Zero(t, time.Since(start))
					require.Zero(t, f.admission.affinityHit.Load()+f.admission.affinitySpill.Load(), "refused grace is not a delay")
				default:
					require.Zero(t, f.admission.account.Load())
					require.Zero(t, f.admission.affinityHit.Load()+f.admission.affinitySpill.Load(), "no preferential wait")
				}
				require.Equal(t, 200, w.Code, w.Body.String())
				require.Len(t, f.calls, 1)
				require.Equal(t, winner, f.calls[0].AccountID)
			})
		})
	}
}
