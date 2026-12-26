// SPDX-License-Identifier: AGPL-3.0-or-later

package proxy

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/risk"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// The real worker owns the queue, policy transitions and Redis publication.
type riskSettings struct{ atomic.Pointer[domain.Setting] }

func (s *riskSettings) GetSetting(context.Context, string) (*domain.Setting, error) {
	return s.Load(), nil
}

func (s *riskSettings) WriteRiskPolicyCAS(_ context.Context, key string, old *domain.Setting, value string) (bool, error) {
	return s.CompareAndSwap(old, &domain.Setting{Key: key, Type: domain.SettingTypeString, Value: value}), nil
}

func riskMode(t testing.TB, e *risk.Engine, mode string) {
	t.Helper()
	require.NoError(t, e.SavePolicy(t.Context(), domain.RiskPolicy{Mode: mode, TTLHours: 1, Capacity: 100}))
}

func newGatewayRisk(t testing.TB, mode string) *risk.Engine {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr(), ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = rdb.Close() })
	e := risk.New(&riskSettings{}, rdb, nil)
	riskMode(t, e, mode)
	require.NoError(t, e.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, e.Close(context.Background())) })
	return e
}

// Drain even for negative cases: an immediate empty search is not evidence.
func riskMarks(t *testing.T, e *risk.Engine) []domain.RiskRecord {
	t.Helper()
	require.NoError(t, e.Close(t.Context()))
	page, err := e.Search(t.Context(), domain.RiskFilter{})
	require.NoError(t, err)
	return page.Rows
}

func TestRiskSessionSource(t *testing.T) {
	const all = `{"model":"m","prompt_cache_key":"body","conversation_id":"conv","session_id":"sid"}`
	for _, tc := range []struct {
		headers             map[string]string
		body, value, source string
	}{
		{map[string]string{"Thread-Id": "thread", "Session-Id": "session", "X-Session-Id": "other"}, all, "session", "session-id"},
		{map[string]string{"Thread-Id": "thread", "X-Session-Id": "other"}, all, "other", "x-session-id"},
		{map[string]string{"Thread-Id": "thread"}, all, "thread", "thread-id"},
		{nil, all, "body", "prompt_cache_key"},
		{nil, `{"model":"m","prompt_cache_key":"","conversation_id":"ab\/c\"d\\e","session_id":"sid"}`, `ab/c"d\e`, "conversation_id"},
		{nil, `{"model":"m","prompt_cache_key":42,"session_id":"𐍈"}`, "\U00010348", "session_id"},
		{map[string]string{"Session-Id": "opaque", "Authorization": "Bearer opaque"}, all, "", ""},
		{map[string]string{"Cookie": "login=opaque"}, `{"model":"m","session_id":"opaque"}`, "", ""},
		{map[string]string{"Session-Id": "session=synthetic"}, all, "", ""},
		{map[string]string{"Cookie": "session=synthetic", "Authorization": "Bearer ck-fake"}, `{"model":"m","previous_response_id":"not-a-session","messages":[{"role":"user","content":"hello"}]}`, "", ""},
	} {
		for _, rm := range []*reqMeta{parseEntry(t, tc.body, tc.headers), wsEntry(tc.body, tc.headers)} {
			var scratch [6*256 + 2]byte
			value, source := rm.riskSession(scratch[:0])
			require.Equal(t, tc.source, source)
			require.Equal(t, tc.value, value)
			if tc.value == "session" {
				require.Equal(t, "session-id", source)
				require.Equal(t, "thread", rm.conversation())
			}
		}
	}
	e := newGatewayRisk(t, "observe")
	for _, raw := range []string{`"   "`, `"a\nb"`, `"\ud800"`, `"ck-fake"`, `"Bearer synthetic"`, `"session=synthetic; token=synthetic"`, `"` + strings.Repeat("界", 86) + `"`, `"` + string([]byte{0xff}) + `"`} {
		rm := parseEntry(t, `{"model":"m","prompt_cache_key":`+raw+`,"session_id":"not-a-fallback"}`, nil)
		var scratch [6*256 + 2]byte
		value, source := rm.riskSession(scratch[:0])
		e.Observe(risk.Event{KeyID: 1, Session: value, Source: source})
	}
	require.Empty(t, riskMarks(t, e))
}

func TestRiskSessionAfterBookMaterialization(t *testing.T) {
	const body = `{"model":"m","conversation_id":"a\/b","session_id":"other"}`
	for _, tc := range []struct {
		headers                   map[string]string
		body, book, value, source string
	}{
		{nil, body, `a\/b`, "a/b", "conversation_id"},
		{nil, `{"model":"m","session_id":"sid"}`, "sid", "sid", "session_id"},
		{nil, `{"model":"m","prompt_cache_key":"hint","conversation_id":"other"}`, "hint", "hint", "prompt_cache_key"},
		{map[string]string{"Thread-Id": "thread", "Session-Id": "session"}, body, "thread", "session", "session-id"},
	} {
		for _, rm := range []*reqMeta{parseEntry(t, tc.body, tc.headers), wsEntry(tc.body, tc.headers)} {
			t.Run(string(rm.format)+"/"+tc.source, func(t *testing.T) {
				rm.meta = activeKey(1, 1, 10)
				check := func() {
					t.Helper()
					var scratch [riskSessionWireMax]byte
					value, source := rm.riskSession(scratch[:0])
					require.Equal(t, tc.source, source)
					require.Equal(t, tc.value, value)
				}
				check()
				first := rm.bookIdentity("alpha")
				require.Equal(t, tc.book, first.ConversationID)
				key := first.Key()
				check()
				rm.bookKey = sdkbridge.BookKey{} // reserveRetry resets only the per-attempt key.
				retry := rm.bookIdentity("beta")
				require.Equal(t, tc.book, retry.ConversationID)
				require.NotEqual(t, key, retry.Key())
				check()
			})
		}
	}
}

const (
	riskError         = `{"type":"error","error":{"code":"CyBeR_PoLiCy","message":"fixture"}}`
	riskFailed        = `{"type":"response.failed","response":{"id":"a","status":"failed","error":{"code":"cyber_policy","message":"fixture"}}}`
	riskRejected      = `{"type":"response.rejected","code":"cyber_policy","message":"fixture"}`
	riskNonstream     = `{"model":"gpt-4o","input":"hi"}`
	riskWSCreate      = `{"type":"response.create","model":"gpt-4o","input":"hi","conversation_id":"ws"}`
	riskChat          = `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`
	riskChatNonstream = `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
)

func riskPost(p *Proxy, payload, session string) *httptest.ResponseRecorder {
	r, _ := entryRequest(payload, map[string]string{"Authorization": "Bearer ck-1", "Session-Id": session, "Thread-Id": "thread"})
	w := httptest.NewRecorder()
	if payload == riskChat || payload == riskChatNonstream {
		p.HandleChat(w, r)
	} else {
		p.HandleResponses(w, r)
	}
	return w
}

func TestRiskGatewayMarkers(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		step          codexHTTPStep
		want          bool
	}{
		{"HTTP 400", riskNonstream, codexHTTPStep{status: 400, body: riskError}, true},
		{"HTTP stream", siwcGuardPayload, codexHTTPStep{status: 400, body: riskError}, true},
		{"nonstream selected object", riskNonstream, codexHTTPStep{status: 200, events: []string{riskFailed}}, true},
		{"nonstream selected code only", riskNonstream, codexHTTPStep{status: 200, events: []string{`{"type":"response.failed","response":{"id":"a","status":"failed","error":{"code":"cyber_policy"}}}`}}, true},
		{"nonstream selected typed", riskNonstream, codexHTTPStep{status: 200, events: []string{`{"type":"response.failed","response":{"id":"a","status":"failed","error":{"type":"invalid_request_error","code":"cyber_policy","message":"fixture","param":null}}}`}}, true},
		{"stream HTTP malformed type", siwcGuardPayload, codexHTTPStep{status: 400, body: `{"type":42,"code":"cyber_policy"}`}, false},
		{"nonstream HTTP malformed type", riskNonstream, codexHTTPStep{status: 400, body: `{"type":42,"code":"cyber_policy"}`}, false},
		{"nonstream HTTP null type", riskNonstream, codexHTTPStep{status: 400, body: `{"type":null,"code":"cyber_policy","message":"fixture"}`}, false},
		// Same bytes as the selected failure objects above, but no SDK event provenance.
		{"nonstream HTTP bare code", riskNonstream, codexHTTPStep{status: 400, body: `{"code":"cyber_policy"}`}, false},
		{"nonstream HTTP code and message", riskNonstream, codexHTTPStep{status: 400, body: `{"code":"cyber_policy","message":"fixture"}`}, false},
		{"nonstream HTTP flat event", riskNonstream, codexHTTPStep{status: 400, body: `{"type":"error","code":"cyber_policy","message":"fixture"}`}, false},
		{"nonstream selected extras", riskNonstream, codexHTTPStep{status: 200, events: []string{`{"type":"response.failed","response":{"status":"failed","error":{"code":"cyber_policy","message":"fixture","extra":"not-projected"}}}`}}, true},
		{"nonstream HTTP null message", riskNonstream, codexHTTPStep{status: 400, body: `{"message":null,"code":"cyber_policy"}`}, false},
		{"nonstream HTTP metadata", riskNonstream, codexHTTPStep{status: 400, body: `{"code":"cyber_policy","metadata":{"id":"a"}}`}, false},
		{"nonstream HTTP metadata with message", riskNonstream, codexHTTPStep{status: 400, body: `{"object":"event","code":"cyber_policy","message":"fixture"}`}, false},
		{"nonstream HTTP malformed message", riskNonstream, codexHTTPStep{status: 400, body: `{"message":[],"code":"cyber_policy"}`}, false},
		{"precommit", siwcGuardPayload, codexHTTPStep{status: 200, events: []string{riskError}}, true},
		{"postcommit", siwcGuardPayload, codexHTTPStep{status: 200, events: []string{respTermDelta, riskError}}, true},
		{"terminal", siwcGuardPayload, codexHTTPStep{status: 200, events: []string{riskFailed}}, true},
		{"rejected", siwcGuardPayload, codexHTTPStep{status: 200, events: []string{riskRejected}}, true},
		{"event only rejected", siwcGuardPayload, codexHTTPStep{status: 200, raw: []string{sseData("response.rejected", `{"response":{"error":{"code":"cyber_policy"}}}`)}}, true},
		{"rejected owns response", riskChat, codexHTTPStep{status: 200, events: []string{`{"type":"response.rejected","response":{"error":{"code":"cyber_policy"}},"error":{"code":"invalid_prompt"}}`}}, true},
		{"rejected ignores sibling", riskChat, codexHTTPStep{status: 200, events: []string{`{"type":"response.rejected","response":{"error":{"code":"invalid_prompt"}},"code":"cyber_policy"}`}}, false},
		{"converted original error", riskChat, codexHTTPStep{status: 200, events: []string{riskError}}, true},
		{"converted error and failed", riskChat, codexHTTPStep{status: 200, events: []string{riskError, riskFailed}}, true},
		{"converted HTTP 400", riskChat, codexHTTPStep{status: 400, body: riskError}, true},
		{"converted selected object", riskChatNonstream, codexHTTPStep{status: 200, events: []string{riskFailed}}, true},
		{"converted unselected object", riskChatNonstream, codexHTTPStep{status: 400, body: `{"code":"cyber_policy","message":"fixture"}`}, false},
		{"converted HTTP flat code", riskChat, codexHTTPStep{status: 400, body: `{"code":"cyber_policy"}`}, false},
		{"converted terminal", riskChat, codexHTTPStep{status: 200, events: []string{riskFailed}}, true},
		{"large error", siwcGuardPayload, codexHTTPStep{status: 200, raw: []string{sseData("error", `{"code":"cyber_policy","message":"`+strings.Repeat("x", 5000)+`"}`)}}, true},
		{"SIWC typed", siwcGuardPayload, codexHTTPStep{status: 200, events: []string{riskFailed}}, true},
		{"SIWC typed wins", siwcGuardPayload, codexHTTPStep{status: 200, events: []string{`{"type":"response.failed","error":{"code":"invalid_prompt"},"response":{"error":{"code":"cyber_policy"}}}`}}, false},
		{"SIWC guard detail", siwcGuardPayload, codexHTTPStep{status: 200, events: []string{`{"type":"response.failed","detail":{"code":"cyber_policy"},"response":{"error":{"code":"invalid_prompt"}}}`}}, true},
		{"nonstream HTTP not a selected error", riskNonstream, codexHTTPStep{status: 400, body: `{"error":{"message":"other"},"code":"cyber_policy"}`}, false},
		{"HTTP conflicting declarations", riskNonstream, codexHTTPStep{status: 400, body: `{"error":{"code":"cyber_policy"},"error":{"code":"invalid_prompt"}}`}, false},
		{"nonstream event metadata", riskNonstream, codexHTTPStep{status: 400, body: `{"type":"metadata","code":"cyber_policy"}`}, false},
		{"event only terminal", siwcGuardPayload, codexHTTPStep{status: 200, raw: []string{sseData("response.failed", `{"response":{"error":{"code":"cyber_policy"}}}`)}}, true},
		{"terminal selected code", riskChat, codexHTTPStep{status: 200, events: []string{`{"type":"response.failed","response":{"error":{"code":"invalid_prompt"}},"error":{"code":"cyber_policy"}}`}}, false},
		{"other provider", siwcGuardPayload, codexHTTPStep{status: 400, body: riskError}, false},
		{"text only", siwcGuardPayload, codexHTTPStep{status: 400, body: `{"error":{"message":"cyber_policy"}}`}, false},
		{"other code", siwcGuardPayload, codexHTTPStep{status: 200, events: []string{inputReject}}, false},
		{"non-input HTTP", riskNonstream, codexHTTPStep{status: 422, body: riskError}, false},
		{"unrelated field", siwcGuardPayload, codexHTTPStep{status: 400, body: `{"type":"response.metadata","code":"cyber_policy"}`}, false},
		{"inner wins", siwcGuardPayload, codexHTTPStep{status: 200, events: []string{`{"type":"error","code":"cyber_policy","error":{"code":"invalid_prompt"}}`}}, false},
		{"delta", siwcGuardPayload, codexHTTPStep{status: 200, events: []string{`{"type":"response.output_text.delta","delta":"cyber_policy","code":"cyber_policy"}`, string(roundWireCompleted("a", 2, 1))}}, false},
		{"SDK local", `{"model":"gpt-4o","input":42,"stream":true}`, codexHTTPStep{status: 400, body: riskError}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, calls := newCodexHTTPUpstream(t, tc.step)
			logs := &captureLogStore{}
			accounts := map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-fixture")}
			var p *Proxy
			switch {
			case tc.payload == riskChat || tc.payload == riskChatNonstream:
				p, _ = newConvertedCodexTestProxy(t, credential.TypeCodexPAT, accounts, up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, logs)
			case strings.HasPrefix(tc.name, "SIWC"):
				testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
				t.Cleanup(func() { testEgressRoundTripper = nil })
				accounts[10] = siwcGuardExt(10, "at-fixture", "rt-fixture")
				p, _ = newTestCodexRespProxy(t, credential.TypeSIWC, accounts, up.URL, nil, nil, logs)
			case tc.name == "other provider":
				p = newTestProxyFormat(t, up.URL, domain.FormatOpenAIResponses)
			default:
				p, _ = newTestCodexRespProxy(t, credential.TypeCodexPAT, accounts, up.URL, nil, nil, logs)
			}
			p.risk = newGatewayRisk(t, "observe")
			w := riskPost(p, tc.payload, "session")
			if tc.name == "SDK local" {
				require.Equal(t, http.StatusBadRequest, w.Code)
				require.Zero(t, calls.callsN())
			} else {
				require.Equal(t, 1, calls.callsN(), w.Body.String())
				if tc.step.status == http.StatusBadRequest {
					require.Equal(t, http.StatusBadRequest, w.Code)
					require.Equal(t, tc.step.body, w.Body.String())
				}
			}
			switch tc.name {
			case "nonstream selected object", "nonstream selected typed", "nonstream selected extras", "converted selected object", "precommit", "SIWC typed":
				require.Equal(t, http.StatusBadRequest, w.Code)
				require.JSONEq(t, `{"error":{"code":"cyber_policy","message":"fixture","type":"invalid_request_error"}}`, w.Body.String())
			case "nonstream selected code only", "SIWC guard detail":
				require.Equal(t, http.StatusBadRequest, w.Code)
				require.JSONEq(t, `{"error":{"code":"cyber_policy","message":"","type":"invalid_request_error"}}`, w.Body.String())
			case "SIWC typed wins":
				require.Equal(t, http.StatusBadRequest, w.Code)
				require.JSONEq(t, `{"error":{"code":"invalid_prompt","message":"","type":"invalid_request_error"}}`, w.Body.String())
			case "postcommit":
				require.Equal(t, http.StatusOK, w.Code)
				require.Contains(t, w.Body.String(), respTermDelta)
				requireInputErrorFrames(t, w.Body.String(), "cyber_policy", "fixture")
			}
			marks := riskMarks(t, p.risk)
			if !tc.want {
				require.Empty(t, marks)
				return
			}
			require.Len(t, marks, 1, "%d %s", w.Code, w.Body.String())
			r := marks[0]
			require.Equal(t, 1, r.Count)
			require.Equal(t, "session", r.Session)
			require.Equal(t, "session-id", r.Source)
			require.Equal(t, "gpt-4o", r.Model)
			require.Equal(t, []int64{1, 1, 10, 10}, []int64{r.KeyID, r.UserID, r.GroupID, r.AccountID})
			if tc.name == "terminal" {
				require.Equal(t, 200, w.Code)
				require.Contains(t, w.Body.String(), riskFailed)
			}
		})
	}
}

func TestRiskHTTPOverWS(t *testing.T) {
	const flat = `{"type":"error","status":400,"code":"cyber_policy"}`
	for _, tc := range []struct {
		name, payload, frame string
		fallback, want       bool
	}{
		{"precommit", siwcGuardPayload, flat, false, true},
		{"postcommit", siwcGuardPayload, flat, false, true},
		{"converted", riskChat, flat, false, true},
		{"nonstream", riskNonstream, flat, false, true},
		{"error is not a terminal", siwcGuardPayload, `{"type":"error","status":400,"error":{"code":"invalid_prompt"},"response":{"error":{"code":"cyber_policy"}}}`, false, false},
		{"terminal", siwcGuardPayload, riskFailed, false, true},
		{"rejected", siwcGuardPayload, riskRejected, false, true},
		{"rejected status", siwcGuardPayload, `{"type":"response.rejected","status":400,"response":{"error":{"code":"cyber_policy"}}}`, false, true},
		{"HTTP fallback", siwcGuardPayload, riskError, true, true},
		{"HTTP fallback is not a terminal", siwcGuardPayload, riskFailed, true, false},
		{"HTTP fallback flat", siwcGuardPayload, flat, true, false},
		{"converted HTTP fallback", riskChat, riskError, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var up *httptest.Server
			var ws *codexWSUpstream
			var posts *codexHTTPUpstream
			if tc.fallback {
				var get, post *httptest.Server
				get, ws = newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
				post, posts = newCodexHTTPUpstream(t, codexHTTPStep{status: 400, body: tc.frame})
				mux := http.NewServeMux()
				mux.Handle("GET /", get.Config.Handler)
				mux.Handle("POST /", post.Config.Handler)
				up = httptest.NewServer(mux)
				t.Cleanup(up.Close)
			} else if tc.name == "postcommit" {
				up, ws = newCodexWSScriptUpstream(t, respTermDelta, tc.frame)
			} else {
				up, ws = newCodexWSScriptUpstream(t, tc.frame)
			}
			accounts := map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-fixture")}
			var p *Proxy
			if tc.payload == riskChat {
				p, _ = newConvertedCodexTestProxy(t, credential.TypeCodexPAT, accounts, up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, &captureLogStore{}, withCodexResponsesTransport(domain.CodexResponsesTransportWS))
			} else {
				p, _ = newWSErrProxy(t, up.URL, accounts, &captureLogStore{})
			}
			p.risk = newGatewayRisk(t, "enforce")
			w := riskPost(p, tc.payload, "session")
			require.Len(t, ws.framesSnapshot(), 1)
			switch {
			case tc.fallback:
				require.Equal(t, 1, posts.callsN())
				require.Equal(t, http.StatusBadRequest, w.Code)
				require.Equal(t, tc.frame, w.Body.String())
			case tc.name == "terminal" || strings.HasPrefix(tc.name, "rejected"):
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				require.Contains(t, w.Body.String(), tc.frame)
			case tc.name == "postcommit":
				require.Equal(t, http.StatusOK, w.Code)
				require.Contains(t, w.Body.String(), respTermDelta)
				requireInputErrorFrames(t, w.Body.String(), "cyber_policy", "")
			default:
				require.Equal(t, http.StatusBadRequest, w.Code)
				if tc.frame == flat {
					require.JSONEq(t, `{"error":{"code":"cyber_policy","message":"","type":"invalid_request_error"}}`, w.Body.String())
				}
			}
			marks := riskMarks(t, p.risk)
			if tc.want {
				require.Len(t, marks, 1, "%d %s", w.Code, w.Body.String())
				require.Equal(t, 1, marks[0].Count)
			} else {
				require.Empty(t, marks)
			}
		})
	}
}

// An earlier SDK call or relay failure can surface in a transport error chain.
// No new HTTP error response, managed WS read or direct SSE declaration occurred.
func TestRiskIgnoresErrorHistory(t *testing.T) {
	for _, phase := range []string{"call", "aggregate", "read", "payload"} {
		t.Run(phase, func(t *testing.T) {
			var prior error
			posts := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				posts++
				_ = r.Body.Close()
				if prior == nil {
					return &http.Response{Request: r, StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(riskError))}, nil
				}
				err := fmt.Errorf("history: %w", prior)
				if phase == "call" {
					return nil, err
				}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(iotest.ErrReader(err))}, nil
			})
			f := newRetryFixture(t, rt, domain.CodexResponsesTransportHTTP, 1, true)
			if phase == "payload" {
				prior = &sserelay.PayloadError{Code: "cyber_policy"}
			} else {
				_, prior = f.streamFailure(t, domain.CodexResponsesTransportHTTP)
				require.Equal(t, 400, statusOf(prior))
				require.Equal(t, riskError, string(upstreamBody(prior)))
			}
			payload := siwcGuardPayload
			if phase == "aggregate" {
				payload = riskNonstream
			}
			f.risk = newGatewayRisk(t, "observe")
			before := posts
			riskPost(f.Proxy, payload, "session")
			require.Equal(t, before+1, posts)
			require.Empty(t, riskMarks(t, f.risk))
		})
	}
}

func TestRiskWSDeclaration(t *testing.T) {
	for _, tc := range []struct {
		name, frame string
		status      int // existing health/settlement classification, independent of the mark
		want        bool
	}{
		{"plain error ignores response", `{"type":"error","status":400,"error":{"code":"invalid_prompt"},"response":{"error":{"code":"cyber_policy"}}}`, 400, false},
		{"plain error owns code", `{"type":"error","status":400,"error":{"code":"cyber_policy"},"response":{"error":{"code":"invalid_prompt"}}}`, 400, true},
		{"plain error keeps health", `{"type":"error","status":400,"code":"cyber_policy","response":{"error":{"code":"usage_limit_reached"}}}`, 429, true},
		{"failed owns response", `{"type":"response.failed","error":{"code":"invalid_prompt"},"response":{"error":{"code":"cyber_policy"}}}`, 400, true},
		{"rejected ignores sibling", `{"type":"response.rejected","error":{"code":"cyber_policy"},"response":{"error":{"code":"invalid_prompt"}}}`, 400, false},
		{"failed ignores deeper code", `{"type":"response.failed","response":{"error":{"code":"invalid_prompt","error":{"code":"cyber_policy"}}}}`, 400, false},
		{"rejected owns direct code", `{"type":"response.rejected","response":{"error":{"code":"cyber_policy","error":{"code":"usage_limit_reached"}}}}`, 429, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, peers := newWSRoundSession(t, credential.TypeCodexPAT, 4)
			s.p.risk = newGatewayRisk(t, "observe")
			s.client, s.done = (&admissionFixture{Proxy: s.p}).openWS(t, riskWSCreate)
			s.acceptFirst(t, peers)
			s.reply(t, tc.frame)
			_, errs := s.finish(t, ResultFailed)
			require.Len(t, errs, 1)
			require.Equal(t, tc.status, errs[0].StatusCode)
			require.EqualValues(t, 1, s.p.sched.RuleEventsSubmitted())
			marks := riskMarks(t, s.p.risk)
			if tc.want {
				require.Len(t, marks, 1)
				require.Equal(t, 1, marks[0].Count)
			} else {
				require.Empty(t, marks)
			}
		})
	}
}

func TestRiskWSClaim(t *testing.T) {
	s, peers := newWSRoundSession(t, credential.TypeSIWC, 4)
	s.p.risk, s.p.bill = newGatewayRisk(t, "enforce"), riskHooks(t)
	s.client, s.done = (&admissionFixture{Proxy: s.p}).openWS(t, riskWSCreate)
	s.acceptFirst(t, peers)
	s.reply(t, riskFailed)
	s.reply(t, riskFailed)
	s.reply(t, riskError) // no new create
	s.reply(t, string(roundWireCreated("unsolicited")))
	s.reply(t, `{"type":"response.rejected","response_id":"unsolicited","code":"cyber_policy"}`)
	s.create(t)
	s.reply(t, `{"type":"response.rejected","response_id":"b","code":"cyber_policy"}`)
	riskReady(t, s.p.risk, "ws")
	s.create(t)
	s.reply(t, riskCompleted("c"))
	rows, _ := s.finish(t, ResultSuccess)
	checkRiskSplit(t, roundRowOf(t, rows, 4), true)
	marks := riskMarks(t, s.p.risk)
	require.Len(t, marks, 1)
	require.Equal(t, "ws", marks[0].Session)
	require.Equal(t, "conversation_id", marks[0].Source)
	require.Equal(t, 2, marks[0].Count)
}

func TestRiskWSKnownPrior(t *testing.T) {
	for _, tc := range []struct {
		name   string
		replay []string
		errors int
	}{
		{"direct failure", []string{riskFailed}, 2},
		{"created then failure", []string{string(roundWireCreated("a")), riskFailed}, 2},
		{"cached terminal", []string{riskCompleted("a")}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, peers := newWSRoundSession(t, credential.TypeSIWC, 4)
			s.p.risk, s.p.bill = newGatewayRisk(t, "enforce"), riskHooks(t)
			s.client, s.done = (&admissionFixture{Proxy: s.p}).openWS(t, riskWSCreate)
			s.acceptFirst(t, peers)
			s.reply(t, riskFailed) // a
			riskReady(t, s.p.risk, "ws")
			s.create(t)
			s.reply(t, riskCompleted("b"))
			s.create(t)
			for _, frame := range tc.replay {
				s.reply(t, frame) // the relay still consumes the ticket but a is a known prior ID
			}
			s.create(t)
			s.reply(t, riskCompleted("d"))
			rows, errs := s.finish(t, ResultSuccess)
			require.Len(t, errs, tc.errors)
			checkRiskSplit(t, roundRowOf(t, rows, 2), true)
			if tc.errors == 1 {
				checkRiskSplit(t, roundRowOf(t, rows, 3), false)
			}
			checkRiskSplit(t, roundRowOf(t, rows, 4), true)
			marks := riskMarks(t, s.p.risk)
			require.Len(t, marks, 1)
			require.Equal(t, 1, marks[0].Count)
		})
	}
}

func TestRiskWSTentative(t *testing.T) {
	for _, verdict := range []string{"withdrawn", "confirmed", "released"} {
		s, _ := newWSRoundSession(t, credential.TypeCodexPAT, 4)
		p := s.p
		p.risk = newGatewayRisk(t, "observe")
		if verdict == "released" {
			riskMode(t, p.risk, "enforce")
			p.risk.Observe(risk.Event{KeyID: 1, Session: "ws", Source: "session-id"})
			riskReady(t, p.risk, "ws")
		}
		sel, err := p.sched.Select(10, domain.FormatOpenAIResponsesWS, "gpt-4o")
		require.NoError(t, err)
		t.Cleanup(sel.HandleOrDetached().Release)
		rm := wsEntry(wsRoundCreate, map[string]string{"Session-Id": "ws"})
		rm.meta = activeKey(1, 1, 10)
		ctx := context.WithValue(t.Context(), ctxKeyReqMeta{}, rm)
		r := newRound("ws", time.Now())
		require.True(t, r.observeWSFrame(p, ctx, sel, "gpt-4o", 10, roundWireCompleted("old", 1, 1)))
		tr := &firstWriteFailTransport{}
		if verdict == "withdrawn" {
			tr.err = io.ErrClosedPipe
		}
		w := &wsGatedWrite{wsRelayTransport: tr, writes: 1, started: make(chan struct{}), release: make(chan struct{})}
		done := make(chan error, 1)
		go func() { done <- r.ws.creates.write(ctx, w, websocket.MessageText, nil, time.Now().UnixNano()) }()
		select {
		case <-w.started:
		case <-time.After(5 * time.Second):
			t.Fatal("create not started")
		}
		require.False(t, r.observeWSFrame(p, ctx, sel, "gpt-4o", 10, []byte(riskFailed)))
		require.NotNil(t, r.ws.raced)
		if verdict == "released" {
			// Simulate a fast producer. Confirmation must not borrow the newer release.
			rejection := r.ws.raced.failure.riskEvent
			require.NotNil(t, rejection)
			rejection.At = rejection.At.Add(time.Minute)
			page, err := p.risk.Search(ctx, domain.RiskFilter{})
			require.NoError(t, err)
			require.Len(t, page.Rows, 1)
			require.NoError(t, p.risk.Release(ctx, page.Rows[0].ID))
		}
		close(w.release)
		require.ErrorIs(t, <-done, tr.err)
		r.resolveRaced(p, ctx, sel, "gpt-4o", 10, <-r.ws.raced.verdict)
		marks := riskMarks(t, p.risk)
		if verdict != "confirmed" {
			require.Empty(t, marks)
		} else {
			require.Len(t, marks, 1)
		}
	}
}

func TestRiskWSOverlappingCreates(t *testing.T) {
	s, _ := newWSRoundSession(t, credential.TypeCodexPAT, 4)
	p := s.p
	p.risk, p.bill = newGatewayRisk(t, "enforce"), riskHooks(t)
	sel, err := p.sched.Select(10, domain.FormatOpenAIResponsesWS, "gpt-4o")
	require.NoError(t, err)
	t.Cleanup(sel.HandleOrDetached().Release)
	rm := wsEntry(wsRoundCreate, map[string]string{"Session-Id": "ws"})
	rm.meta = activeKey(1, 1, 10)
	ctx := context.WithValue(t.Context(), ctxKeyReqMeta{}, rm)
	r := newRound("ws", time.Now())
	reply := func(id string) {
		require.True(t, r.observeWSFrame(p, ctx, sel, "gpt-4o", 10, []byte(riskCompleted(id))))
	}
	create := func() {
		require.NoError(t, r.ws.creates.write(ctx, &firstWriteFailTransport{}, websocket.MessageText, []byte(wsRoundCreate), time.Now().UnixNano()))
	}
	reply("a")
	create()
	p.risk.Observe(risk.Event{KeyID: 1, Session: "ws", Source: "session-id"})
	riskReady(t, p.risk, "ws")
	create()
	reply("b") // cannot borrow c's later timestamp
	reply("c")
	require.True(t, r.observeWSFrame(p, ctx, sel, "gpt-4o", 10, roundWireCreated("independent")))
	reply("independent") // independent created has no client create ticket
	rows, errs := s.drain(t)
	require.Empty(t, errs)
	require.Len(t, rows, 4)
	for i, marked := range []bool{false, false, true, false} {
		checkRiskSplit(t, roundRowOf(t, rows, i+1), marked)
	}
}

func riskReady(t testing.TB, e *risk.Engine, session string) {
	t.Helper()
	e.Wake()
	require.Eventually(t, func() bool {
		now := time.Now()
		return e.Match(1, session, now, now)
	}, 5*time.Second, time.Millisecond)
}

func riskHooks(t testing.TB) *BillingHooks {
	t.Helper()
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 1000000}}, nil)
	require.NoError(t, bal.Reload(t.Context()))
	rp := domain.ResolvedPrices{Mode: domain.PriceModeToken, InputPerM: new(int64(10_000_000)), OutputPerM: new(int64(20_000_000)), CacheReadPerM: new(int64(1_000_000)), CacheWritePerM: new(int64(4_000_000)), CacheWrite1hPerM: new(int64(7_000_000))}
	return &BillingHooks{Resolver: fixedToolPrices{"gpt-4o": rp, "upstream-b": rp}, Balances: bal}
}

const riskUsage = `{"input_tokens":12,"output_tokens":3,"total_tokens":15,"input_tokens_details":{"cached_tokens":8,"cache_write_tokens":2}}`

func riskCompleted(id string) string {
	return `{"type":"response.completed","response":{"id":"` + id + `","object":"response","status":"completed","usage":` + riskUsage + `}}`
}

func checkRiskSplit(t *testing.T, l *domain.UsageLog, marked bool) {
	t.Helper()
	require.False(t, l.BillCacheAsInput, "the transient decision must not reach the recorder")
	require.Equal(t, int64(2), l.CacheCreationTokens)
	require.Equal(t, int64(3), l.OutputTokens)
	require.Equal(t, int64(15), l.TotalTokens)
	require.Equal(t, int64(4_000_000), *l.PriceCacheCreationMillis)
	if marked {
		require.Equal(t, int64(10), l.InputTokens)
		require.Zero(t, l.CacheReadTokens)
		require.Nil(t, l.PriceCacheReadMillis)
		require.Equal(t, int64(168), l.Cost) // 10×10 + 3×20 + 2×4
	} else {
		require.Equal(t, int64(2), l.InputTokens)
		require.Equal(t, int64(8), l.CacheReadTokens)
		require.Equal(t, int64(1_000_000), *l.PriceCacheReadMillis)
		require.Equal(t, int64(96), l.Cost) // 2×10 + 8×1 + 3×20 + 2×4
	}
}

func TestRiskBillingSplit(t *testing.T) {
	e := newGatewayRisk(t, "enforce")
	reject, _ := newCodexHTTPUpstream(t, codexHTTPStep{status: 400, body: riskError})
	accounts := map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-fixture")}
	trigger, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT, accounts, reject.URL, nil, nil, &captureLogStore{})
	trigger.risk = e
	require.Equal(t, 400, riskPost(trigger, riskNonstream, "session").Code)
	riskReady(t, e, "session")
	for _, tc := range []struct{ name, payload string }{
		{"HTTP", riskNonstream}, {"SSE", siwcGuardPayload}, {"converted", riskChat}, {"other upstream", riskNonstream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := codexHTTPStep{status: 200, events: []string{convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, riskCompleted("resp_cc")}}
			up, _ := newCodexHTTPUpstream(t, steps)
			logs := &captureLogStore{}
			var p *Proxy
			switch tc.name {
			case "converted":
				p, _ = newConvertedCodexTestProxy(t, credential.TypeCodexPAT, accounts, up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, logs)
			case "other upstream":
				static := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"r","object":"response","model":"gpt-4o","status":"completed","output":[],"usage":`+riskUsage+`}`)
				}))
				t.Cleanup(static.Close)
				p = newTestProxyFormatLogs(t, static.URL, domain.FormatOpenAIResponses, logs)
			default:
				p, _ = newTestCodexRespProxy(t, credential.TypeCodexPAT, accounts, up.URL, nil, nil, logs)
			}
			p.risk, p.bill, p.cfg.BillingCapture = e, riskHooks(t), true
			_, flow := wireObserverHarness(t, p)
			w := riskPost(p, tc.payload, "session")
			require.Equal(t, 200, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), `"cached_tokens":8`)
			out := flow.snapshot()
			require.Len(t, out, 1)
			obs, ok := AdaptOutcomeToObservation(out[0])
			require.True(t, ok)
			require.Equal(t, []int64{2, 8, 2, 15}, []int64{obs.InputTokens, obs.CacheReadTokens, obs.CacheCreationTokens, obs.Tokens})
			require.NoError(t, p.rec.Close(t.Context()))
			rows := storeRows(logs)
			require.Len(t, rows, 1)
			checkRiskSplit(t, rows[0], true)
		})
	}
}

// Exercise the production ingress, context stamp and final pricing/commit gates
// with controlled request starts, independent of creation time on the usage row.
func riskBillingCtx(t testing.TB, p *Proxy, body string, start time.Time) (*reqMeta, context.Context) {
	t.Helper()
	r, _ := entryRequest(body, nil)
	rm := &reqMeta{meta: activeKey(1, 1, 10)}
	_, _, _, _, ok := p.readAndParseFormatBody(domain.FormatOpenAIResponses, formatParams{}, httptest.NewRecorder(), r, rm, "request", 10, start)
	require.True(t, ok)
	return rm, context.WithValue(t.Context(), ctxKeyReqMeta{}, rm)
}

func TestRiskBillingBoundaries(t *testing.T) {
	e := newGatewayRisk(t, "enforce")
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}, risk: e, bill: riskHooks(t)}
	const body = `{"model":"gpt-4o","session_id":"a\/b"}`
	start := time.Now()
	e.Observe(risk.Event{KeyID: 1, Session: "expired", Source: "thread-id", At: start.Add(-2 * time.Hour)})
	e.Observe(risk.Event{KeyID: 1, Session: "a/b", Source: "thread-id"})
	riskReady(t, e, "a/b")
	_, early := riskBillingCtx(t, p, body, start) // even the request body arrived after publication
	rm, ctx := riskBillingCtx(t, p, body, time.Now())
	bill := func(c context.Context, u usageTuple, et domain.ErrorType, commit CommitState) *domain.UsageLog {
		l := withCommit(logWithCtx(c, p.buildLog("r", 10, 10, "gpt-4o", "", domain.FormatOpenAIResponses, 200, et, u, time.Now())), commit)
		p.applyBilling(l)
		return l
	}
	u := usageTuple{it: 2, cr: 8, cc: 2, ot: 3}
	checkRiskSplit(t, bill(early, u, domain.ErrNone, CommitResponseStarted), false)
	checkRiskSplit(t, bill(ctx, u, domain.ErrAbort, CommitNotSent), false)
	checkRiskSplit(t, bill(ctx, u, domain.ErrAbort, CommitSentAmbiguous), true)
	for _, session := range []string{"", "other", "expired"} {
		_, other := riskBillingCtx(t, p, `{"model":"gpt-4o","session_id":"`+session+`"}`, time.Now())
		checkRiskSplit(t, bill(other, u, domain.ErrNone, CommitResponseStarted), false)
	}
	for _, format := range []domain.RequestFormat{domain.FormatOpenAIImages, domain.FormatOpenAISearch} {
		row := logWithCtx(ctx, p.buildLog("r", 10, 10, "gpt-4o", "", format, 200, domain.ErrNone, u, time.Now()))
		p.applyBilling(row)
		require.Equal(t, int64(8), row.CacheReadTokens)
		require.False(t, row.BillCacheAsInput)
	}
	hooks := p.bill
	p.bill = nil
	unpriced := bill(ctx, u, domain.ErrNone, CommitResponseStarted)
	require.Equal(t, int64(8), unpriced.CacheReadTokens)
	require.False(t, unpriced.BillCacheAsInput)
	p.bill = hooks
	rm.meta.KeyID = 2
	checkRiskSplit(t, bill(ctx, u, domain.ErrNone, CommitResponseStarted), false)
	rm.meta.KeyID = 1
	zero := bill(ctx, usageTuple{it: 2}, domain.ErrNone, CommitResponseStarted)
	require.Equal(t, int64(20), zero.Cost)
	require.Equal(t, int64(2), zero.InputTokens)
	rm.freeOnly = true
	u.cc1h = 1
	free := bill(ctx, u, domain.ErrNone, CommitResponseStarted)
	require.Zero(t, free.Cost)
	require.Equal(t, int64(171), free.RawCost)
	require.Equal(t, int64(1), free.CacheCreation1hTokens)
	require.Equal(t, int64(7_000_000), *free.PriceCacheCreation1hMillis)
	rm.freeOnly = false
	u.cc1h = 0
	over := bill(ctx, usageTuple{it: math.MaxInt64, cr: 1}, domain.ErrNone, CommitResponseStarted)
	require.Zero(t, over.Cost)
	require.Equal(t, "price_overflow", over.BillingTier)
	require.Equal(t, int64(math.MaxInt64), over.InputTokens)
	for _, mode := range []string{"observe", "off", "enforce"} {
		riskMode(t, e, mode)
		checkRiskSplit(t, bill(ctx, u, domain.ErrNone, CommitResponseStarted), false)
	}
	riskReady(t, e, "a/b") // a start equal to activation is not subsequent
	_, ctx = riskBillingCtx(t, p, body, time.Now())
	checkRiskSplit(t, bill(ctx, u, domain.ErrNone, CommitResponseStarted), true)
}

func TestRiskWSTiming(t *testing.T) {
	s, peers := newWSRoundSession(t, credential.TypeSIWC, 4)
	e := newGatewayRisk(t, "enforce")
	s.p.risk, s.p.bill, s.p.cfg.BillingCapture = e, riskHooks(t), true
	s.client, s.done = (&admissionFixture{Proxy: s.p}).openWS(t, riskWSCreate)
	s.acceptFirst(t, peers)
	s.reply(t, riskCompleted("a"))
	s.create(t) // reached the upstream before the mark; response arrives after it
	e.Observe(risk.Event{KeyID: 1, Session: "ws", Source: "session-id"})
	riskReady(t, e, "ws")
	s.reply(t, riskCompleted("b"))
	s.create(t)
	s.reply(t, riskCompleted("c"))
	s.create(t)
	riskMode(t, e, "off")
	s.reply(t, riskCompleted("d"))
	s.create(t)
	riskMode(t, e, "enforce")
	s.reply(t, riskCompleted("e"))
	riskReady(t, e, "ws")
	s.create(t)
	s.reply(t, riskCompleted("f"))
	rows, errs := s.finish(t, ResultSuccess)
	require.Empty(t, errs)
	require.Len(t, rows, 6)
	for i, marked := range []bool{false, false, true, false, false, true} {
		checkRiskSplit(t, roundRowOf(t, rows, i+1), marked)
	}
	require.Equal(t, int64(8), s.flow.snapshot()[0].Usage.CacheReadTokens)
}

func riskBillingRun(t testing.TB, marked bool) func() {
	t.Helper()
	e := newGatewayRisk(t, "enforce")
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}, risk: e, bill: riskHooks(t)}
	if marked {
		session := strings.Repeat("a", 256)
		e.Observe(risk.Event{KeyID: 1, Session: session, Source: "thread-id"})
		riskReady(t, e, session)
	}
	_, ctx := riskBillingCtx(t, p, `{"model":"gpt-4o","session_id":"`+strings.Repeat("\\u0061", 256)+`"}`, time.Now())
	var l domain.UsageLog
	return func() {
		l = domain.UsageLog{Model: "gpt-4o", Format: domain.FormatOpenAIResponses, GroupID: 10, InputTokens: 2, CacheReadTokens: 8, CacheCreationTokens: 2, OutputTokens: 3, TotalTokens: 15, ErrorType: domain.ErrNone}
		p.applyBilling(logWithCtx(ctx, &l))
		if marked && l.Cost != 168 || !marked && l.Cost != 96 {
			t.Fatalf("unexpected charge: %d", l.Cost)
		}
	}
}

func TestRiskBillingAllocations(t *testing.T) {
	for _, marked := range []bool{false, true} {
		require.Zero(t, testing.AllocsPerRun(200, riskBillingRun(t, marked)))
	}
}

func BenchmarkRiskBilling(b *testing.B) {
	for _, name := range []string{"empty", "marked"} {
		b.Run(name, func(b *testing.B) {
			run := riskBillingRun(b, name == "marked")
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				run()
			}
		})
	}
}
