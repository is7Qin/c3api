// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

// The same body prefers 20 alone, but 10 when Session-Id wins. A missing
// write-through would send the next POST back to that same exhausted account.
func TestRuntimeHealthAffinityVisibility(t *testing.T) {
	const sessionKey, cacheKey = "quality-session", "test-cache"
	const body = `{"model":"gpt-4o","stream":true,"input":"hi","prompt_cache_key":"` + cacheKey + `"}`
	formats := []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS}
	for _, lane := range []struct {
		name         string
		transport    domain.CodexResponsesTransport
		pair, public bool
	}{
		{"http", domain.CodexResponsesTransportHTTP, true, false},
		{"ws/before", domain.CodexResponsesTransportWS, false, false},
		{"ws/published", domain.CodexResponsesTransportWS, true, true},
	} {
		tr := lane.transport
		for _, tc := range []struct {
			name    string
			headers map[string]string
			a, b    int64
		}{
			{"Session-Id", map[string]string{"Session-Id": sessionKey}, 10, 20},
			{"prompt_cache_key", nil, 20, 10},
		} {
			t.Run(lane.name+"/"+tc.name, func(t *testing.T) {
				a, b := tc.a, tc.b
				testHealthSink.reset()
				t.Cleanup(testHealthSink.reset)
				h := newHealthReadback(t).h // real rule sink and RuntimeHealth, no poller
				up, takeCalls := newAffinityHealthUpstream(t, tr, a, lane.pair)
				prev := testEgressRoundTripper
				testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
				t.Cleanup(func() { testEgressRoundTripper = prev })
				p, _ := newTestCodexRespProxy(t, credential.TypeSIWC, map[int64]*domain.AccountExt{
					10: siwcGuardExt(10, "at-10", "rt-10"),
					20: siwcGuardExt(20, "at-20", "rt-20"),
				}, up.URL, nil, nil, &captureLogStore{}, withCodexResponsesTransport(tr),
					func(tpl *domain.Template, _ *domain.Account, _ *scheduler.Config) { tpl.SupportedFormats = formats })

				decisions, err := scheduler.NewRoutingCompiler().Compile(scheduler.CompilerInputs{Static: p.sched.View().StaticView()})
				require.NoError(t, err)
				for _, f := range formats {
					d, ok := decisions.Route(10, string(f), "gpt-4o")
					require.True(t, ok)
					require.Len(t, d.CacheDomainRing.Domains, 2)
					for key, want := range map[string]string{sessionKey: "private:10", cacheKey: "private:20"} {
						preferred, ok := d.CacheDomainRing.Lookup(scheduler.CacheAffinityHash(key))
						require.True(t, ok)
						require.Equal(t, want, preferred)
					}
					p.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(f), "gpt-4o"), d)
				}

				srv := httptest.NewServer(AIRouter(p))
				t.Cleanup(srv.Close)
				post := func(publicFailure bool) []int64 {
					t.Helper()
					resp := postResponsesWithHeaders(t, srv, body, tc.headers)
					defer resp.Body.Close()
					data, err := io.ReadAll(resp.Body)
					require.NoError(t, err)
					require.Equal(t, http.StatusOK, resp.StatusCode)
					require.Equal(t, string(tr), resp.Header.Get(headerUpstreamTransport))
					if publicFailure {
						requireBoundaryError(t, string(data), domain.ResponsesQuotaMessage)
						require.Equal(t, []string{"response.created", "response.in_progress", "response.metadata", "error", "response.failed"}, sseTopLevelTypes(string(data)))
						require.Contains(t, string(data), "resp_cc")
						require.NotContains(t, string(data), "resp_ok")
						return takeCalls()
					}
					require.Equal(t, "response.completed", lastTypedEvent(sseTopLevelTypes(string(data))))
					require.True(t, strings.Contains(string(data), "resp_ok"))
					require.False(t, strings.Contains(string(data), "resp_cc"), "exhausted account prelude leaked")
					return takeCalls()
				}
				earliest := time.Now().Add(10 * time.Minute).UnixMilli()
				businessCalls := post(lane.public)
				latest := time.Now().Add(10 * time.Minute).UnixMilli()
				want := []int64{a, b}
				if lane.public {
					want = []int64{a}
				}
				require.Equal(t, want, businessCalls, "first POST")
				p.sched.FlushRules() // the only barrier: no health refresh between requests
				secondCalls := post(false)
				require.Equal(t, []int64{b}, secondCalls, "same affinity after first POST %v", businessCalls)

				require.Empty(t, testHealthSink.eventsFor(a), "quota refusals bypass ordinary rules")
				view := h.View()
				require.Len(t, view, 1)
				for key, entry := range view {
					require.Equal(t, a, key.AccountID)
					require.Equal(t, "*", key.Quality)
					require.Equal(t, scheduler.StateRetryAfter, entry.State)
					// Quota projects NextCheckAt, not the ordinary rule's UpdatedAt.
					require.GreaterOrEqual(t, entry.ExpiresAt, earliest)
					require.LessOrEqual(t, entry.ExpiresAt, latest)
				}
				d, _ := decisions.Route(10, string(domain.FormatOpenAIResponses), "gpt-4o")
				require.Len(t, d.Explore.Ordered, 2) // no quality history
				for _, c := range d.Explore.Ordered {
					want := scheduler.StateReady
					if c.AccountID == a {
						want = scheduler.StateRetryAfter
					}
					require.Equal(t, want, h.EffectiveState(c.AccountID, c.Quality, c.Fingerprint, c.IdentityRevision))
				}
			})
		}
	}
}

// The error follows the account, not the attempt number. Record only business
// traffic after the WS prewarm, never request bodies or authorization values.
func newAffinityHealthUpstream(t *testing.T, tr domain.CodexResponsesTransport, exhausted int64, pair bool) (*httptest.Server, func() []int64) {
	t.Helper()
	var mu sync.Mutex
	var calls []int64
	events := func(r *http.Request) []string {
		id := map[string]int64{"Bearer at-10": 10, "Bearer at-20": 20}[r.Header.Get("Authorization")]
		mu.Lock()
		calls = append(calls, id)
		mu.Unlock()
		if id == exhausted {
			if !pair {
				return []string{convCodexRespCreated, codexWSQuotaNoStatusFrame}
			}
			return []string{convCodexRespCreated, convCodexRespInProgress,
				`{"type":"response.metadata","response_id":"resp_cc","headers":{}}`, codexWSQuotaNoStatusFrame}
		}
		return convEvents("resp_ok")
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws := strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
		if r.URL.Path != "/v1/responses" || ws != (tr == domain.CodexResponsesTransportWS) || (!ws && r.Method != http.MethodPost) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !ws {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			for _, ev := range events(r) {
				_, _ = io.WriteString(w, progressWire(ev))
				w.(http.Flusher).Flush()
			}
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, msg, err := c.Read(r.Context())
			if err != nil || gjson.GetBytes(msg, "type").Str != "response.create" {
				return
			}
			if isPrewarmFrame(msg) {
				if writePrewarmResponse(c, typ) != nil {
					return
				}
				continue
			}
			for _, ev := range events(r) {
				if c.Write(r.Context(), typ, []byte(ev)) != nil {
					return
				}
			}
			return
		}
	}))
	t.Cleanup(up.Close)
	return up, func() []int64 {
		mu.Lock()
		defer mu.Unlock()
		out := calls
		calls = nil
		return out
	}
}
