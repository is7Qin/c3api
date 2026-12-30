// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

func TestGeminiHeaderAffinity(t *testing.T) {
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}, conversations: new(sdkbridge.Book)}
	for _, stream := range []bool{false, true} {
		fp := formatParams{Model: "gpt-4o", Stream: geminiStreamParam(stream)}
		body := fmt.Sprintf(`{"model":"wrong","stream":%t,"contents":[],"messages":[{"role":"user","content":"start"}],"session_id":"sid","conversation_id":"cid","prompt_cache_key":"pck","cachedContent":"cachedContents/1"}`, !stream)
		for _, tc := range []struct {
			name   string
			header http.Header
			want   string
		}{
			{"session first", http.Header{"Session-Id": {"s"}, "X-Session-Id": {"x"}, "Thread-Id": {"t"}}, "s"},
			{"empty first value", http.Header{"Session-Id": {"", "s"}, "X-Session-Id": {"x"}, "Thread-Id": {"t"}}, "x"},
			{"thread only", http.Header{"Thread-Id": {"t"}}, "t"},
			{"absent", nil, ""},
			{"empty", http.Header{"Session-Id": {""}, "X-Session-Id": {""}, "Thread-Id": {""}}, ""},
		} {
			t.Run(geminiAction(stream)+"/"+tc.name, func(t *testing.T) {
				r, _ := entryRequest(body, nil)
				r.Header = tc.header
				rm := &reqMeta{meta: projectKey(activeKey(1, 1, 10)), format: domain.FormatGemini}
				model, gotStream, raw, hints, ok := p.readAndParseFormatBody(r.Context(), domain.FormatGemini, fp, httptest.NewRecorder(), r, rm, "rid", 10, time.Time{})
				require.True(t, ok)
				require.Zero(t, hints)
				require.Equal(t, fp.Model, model)
				require.Equal(t, stream, gotStream)
				require.Equal(t, body, string(raw))
				want := tc.want
				require.Equal(t, want != "", rm.HasAffinity)
				if want != "" {
					require.Equal(t, scheduler.CacheAffinityHash(want), rm.AffinityHash)
				} else {
					require.Zero(t, rm.AffinityHash)
				}
				require.False(t, rm.hasConv)
				in := p.firstRoute(r.Context(), r, rm, "rid", model, cap(raw))
				require.Equal(t, rm.HasAffinity, in.execution.HasAffinity)
				require.Equal(t, rm.AffinityHash, in.execution.AffinityHash)
				require.False(t, in.execution.Conversation)
			})
		}
		t.Run(geminiAction(stream)+"/malformed", func(t *testing.T) {
			r, _ := entryRequest(`{`, convHdr("s"))
			w, rm := httptest.NewRecorder(), &reqMeta{}
			_, _, _, _, ok := p.readAndParseFormatBody(r.Context(), domain.FormatGemini, fp, w, r, rm, "rid", 10, time.Time{})
			require.False(t, ok)
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.False(t, rm.HasAffinity)
			require.Zero(t, rm.AffinityHash)
			require.False(t, rm.hasConv)
		})
	}
}

func TestGeminiHeaderAffinityAllocs(t *testing.T) {
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}}
	fp := formatParams{Model: "gpt-4o", Stream: geminiStreamParam(false)}
	for _, hdr := range []map[string]string{nil, convHdr("s")} {
		r, rd := entryRequest(geminiBody, hdr)
		w, rm := httptest.NewRecorder(), &reqMeta{}
		allocs := testing.AllocsPerRun(200, func() {
			_, _ = rd.Seek(0, 0)
			if _, _, _, _, ok := p.readAndParseFormatBody(r.Context(), domain.FormatGemini, fp, w, r, rm, "rid", 10, time.Time{}); !ok {
				panic("Gemini entry rejected")
			}
		})
		t.Logf("session header=%t: %g allocs/run", hdr != nil, allocs)
		require.LessOrEqual(t, allocs, float64(2))
	}
}

func TestGeminiResponsesAffinity(t *testing.T) {
	const resp, session = domain.FormatOpenAIResponses, "session-10"
	for _, how := range []string{"preferred BPS free", "preferred BPS held", "no header BPS first", "zero grace", "capable wakes", "eligible preference"} {
		t.Run(how, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAdmissionRoute(t, resp, resp)
				f.key("ck-1", 1, domain.ProtocolConvertGeminiToResp)
				if how != "eligible preference" {
					f.replaceWithBPS(t, 2)
				}
				order := []int64{1, 2}
				action := "generateContent"
				var wake func()
				switch how {
				case "preferred BPS held":
					a, _ := f.hold(t, resp)
					b, _ := f.hold(t, resp)
					require.EqualValues(t, 2, b.AccountID)
					a.Handle.Release()
				case "capable wakes":
					a, _ := f.hold(t, resp)
					require.EqualValues(t, 1, a.AccountID)
					wake = a.Handle.Release
				case "no header BPS first":
					order = []int64{2, 1}
				case "zero grace":
					f.cfg.AffinityWaitTimeout = 0
					action = "streamGenerateContent?alt=sse"
				}
				// Use the compiler's sorted domain table and ring, but fix the ordinary order.
				decisions, err := scheduler.NewRoutingCompiler().Compile(scheduler.CompilerInputs{Static: f.sched.View().StaticView()})
				require.NoError(t, err)
				d, ok := decisions.Route(10, string(resp), "gpt-4o")
				require.True(t, ok)
				preferred, ok := d.CacheDomainRing.Lookup(scheduler.CacheAffinityHash(session))
				require.True(t, ok)
				require.Equal(t, "private:2", preferred)
				f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(resp), "gpt-4o"), &scheduler.RouteDecision{
					Primary: compiledCandidates(order), CacheDomainRing: d.CacheDomainRing, CacheDomainAccounts: d.CacheDomainAccounts,
				})
				before, ok := f.sched.Runtime(2)
				require.True(t, ok)
				r := geminiPost("/v1beta/models/gpt-4o:"+action, geminiBody)
				if how != "no header BPS first" {
					r.Header.Set("Session-Id", session)
				}
				w := httptest.NewRecorder()
				start := time.Now()
				if wake != nil {
					go AIRouter(f.Proxy).ServeHTTP(w, r)
					f.parked(t)
					wake()
				} else {
					AIRouter(f.Proxy).ServeHTTP(w, r)
					require.Zero(t, time.Since(start))
					require.Zero(t, f.admission.account.Load())
				}
				if how == "eligible preference" {
					f.dispatched(t, w, 2)
				} else {
					f.dispatched(t, w, 1)
					after, _ := f.sched.Runtime(2)
					require.Equal(t, before, after, "BPS must not reserve or mark used")
				}
				require.Empty(t, f.attempts.snapshot())
				require.Zero(t, f.admission.affinityHit.Load()+f.admission.affinitySpill.Load())
				require.Zero(t, f.Inflight())
			})
		})
	}
}

func TestGeminiResponsesBPSOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAdmissionRoute(t, domain.FormatOpenAIResponses)
		f.key("ck-1", 1, domain.ProtocolConvertGeminiToResp)
		f.replaceWithBPS(t, 1)
		before := GeminiCountTokensUnsupported()
		w := httptest.NewRecorder()
		AIRouter(f.Proxy).ServeHTTP(w, geminiPost("/v1beta/models/gpt-4o:generateContent", geminiBody))
		require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
		require.JSONEq(t, `{"error":{"code":404,"message":"no account supports this request format","status":"NOT_FOUND"}}`, w.Body.String())
		require.Equal(t, before, GeminiCountTokensUnsupported())
		require.Empty(t, f.calls)
		require.Empty(t, f.attempts.snapshot())
		require.Zero(t, f.rec.Pending())
		require.Zero(t, f.admission.account.Load())
		requireGateDepth(t, f.Proxy, 0, 0)
		ri, ok := f.sched.Runtime(1)
		require.True(t, ok)
		require.Nil(t, ri.LastUsedAt)
		require.Zero(t, ri.Concurrency)
	})
}

func TestGeminiResponsesBPSNativeBlocked(t *testing.T) {
	for _, how := range []string{"wake", "no wait", "no wait missing target", "unavailable"} {
		t.Run(how, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := geminiPost("/v1beta/models/gpt-4o:generateContent", geminiBody)
				var f *admissionFixture
				if how == "no wait missing target" {
					f = newAdmissionRoute(t, domain.FormatGemini)
					r.Header.Set("Session-Id", "s")
				} else {
					f = newAdmissionRoute(t, domain.FormatGemini, domain.FormatOpenAIResponses)
					f.replaceWithBPS(t, 2)
				}
				f.key("ck-1", 1, domain.ProtocolConvertGeminiToResp)
				w := httptest.NewRecorder()
				switch how {
				case "wake":
					a, _ := f.hold(t, domain.FormatGemini)
					go AIRouter(f.Proxy).ServeHTTP(w, r)
					f.parked(t)
					a.Handle.Release()
					f.dispatched(t, w, 1)
					return
				case "no wait", "no wait missing target":
					f.waiting = nil
					f.hold(t, domain.FormatGemini)
				case "unavailable":
					f.sched.FailAccount(1)
				}
				AIRouter(f.Proxy).ServeHTTP(w, r)
				require.Equal(t, http.StatusTooManyRequests, w.Code, w.Body.String())
				require.Equal(t, "1", w.Header().Get("Retry-After"))
				require.Zero(t, f.admission.account.Load())
				require.Zero(t, f.admission.affinitySpill.Load())
				require.Empty(t, f.calls)
				require.Empty(t, f.attempts.snapshot())
			})
		})
	}
}

func TestGeminiResponsesBPSFailover(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, formats := range [][]domain.RequestFormat{{resp, resp}, {resp, resp, resp}} {
		f := newAdmissionRoute(t, formats...)
		f.key("ck-1", 1, domain.ProtocolConvertGeminiToResp)
		f.replaceWithBPS(t, 2)
		f.status, f.cfg.FailoverAttempts = 500, 2
		w := httptest.NewRecorder()
		AIRouter(f.Proxy).ServeHTTP(w, geminiPost("/v1beta/models/gpt-4o:generateContent", geminiBody))
		require.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
		require.Len(t, f.calls, len(formats)-1)
		require.Len(t, f.attempts.snapshot(), len(f.calls))
		for i, call := range f.calls {
			require.Equal(t, []int64{1, 3}[i], call.AccountID)
			require.EqualValues(t, i+1, call.Ordinal)
		}
		require.Zero(t, f.admission.account.Load())
		ri, _ := f.sched.Runtime(2)
		require.Nil(t, ri.LastUsedAt)
	}
}

func TestGeminiAdmissionAffinity(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		upstream     domain.RequestFormat
		header       string
	}{
		{"native hit", "streamGenerateContent", domain.FormatGemini, "Session-Id"},
		{"converted hit", "generateContent", domain.FormatOpenAIChat, "X-Session-Id"},
		{"expiry", "generateContent", domain.FormatGemini, "Thread-Id"},
		{"no header", "generateContent", domain.FormatGemini, ""},
		{"count", "countTokens", domain.FormatGemini, "Session-Id"},
		{"same domain", "generateContent", domain.FormatGemini, "Session-Id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAdmissionRoute(t, tc.upstream, tc.upstream, tc.upstream)
				if tc.upstream == domain.FormatOpenAIChat {
					f.key("ck-1", 1, domain.ProtocolConvertGeminiToChat)
				}
				if tc.name == "same domain" {
					publishAdmissionAffinity(f.Proxy, tc.upstream, 1, 2, 3)
				} else {
					publishAdmissionAffinity(f.Proxy, tc.upstream, 1, 2)
				}
				a, _ := f.hold(t, tc.upstream)
				require.EqualValues(t, 1, a.AccountID)
				r := geminiPost("/v1beta/models/gpt-4o:"+tc.action, geminiBody)
				if tc.header != "" {
					r.Header.Set(tc.header, "s")
				}
				w := httptest.NewRecorder()
				start := time.Now()
				switch tc.name {
				case "native hit", "converted hit":
					go AIRouter(f.Proxy).ServeHTTP(w, r)
					f.parked(t)
					a.Handle.Release()
					f.dispatched(t, w, 1)
					require.Less(t, time.Since(start), 150*time.Millisecond)
					require.EqualValues(t, 1, f.admission.affinityHit.Load())
					require.Zero(t, f.admission.affinitySpill.Load())
				case "expiry":
					AIRouter(f.Proxy).ServeHTTP(w, r)
					f.dispatched(t, w, 2)
					require.Equal(t, 150*time.Millisecond, time.Since(start))
					require.EqualValues(t, 1, f.admission.affinitySpill.Load())
					require.Zero(t, f.admission.affinityHit.Load())
				default:
					AIRouter(f.Proxy).ServeHTTP(w, r)
					f.dispatched(t, w, 2)
					require.Zero(t, time.Since(start))
					require.Zero(t, f.admission.account.Load())
					require.Zero(t, f.admission.admitted.Load())
					require.Zero(t, f.admission.affinityHit.Load()+f.admission.affinitySpill.Load())
					if tc.action == "countTokens" {
						require.Zero(t, f.rec.Pending())
						require.Contains(t, w.Body.String(), "totalTokens")
					}
				}
				require.Zero(t, f.Inflight())
			})
		})
	}
}
