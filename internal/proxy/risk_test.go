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
	"testing/synctest"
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
				rm.meta = projectKey(activeKey(1, 1, 10))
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
					if tc.name == "HTTP conflicting declarations" {
						// Duplicate error objects are unsafe; neither may be exposed or marked.
						require.Zero(t, p.sched.RuleEventsSubmitted())
						require.JSONEq(t, `{"error":{"message":"upstream rejected request","type":"upstream_error"}}`, w.Body.String())
					} else {
						require.Equal(t, tc.step.body, w.Body.String())
					}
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
		{"unsafe duplicate", siwcGuardPayload, `{"type":"error","status":400,"error":{"code":"cyber_policy"},"error":{"code":"invalid_prompt"}}`, false, false},
		{"confirmed quota", siwcGuardPayload, wsQuotaOuterRisk, false, false},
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
			case tc.name == "unsafe duplicate":
				require.Equal(t, http.StatusBadRequest, w.Code)
				require.JSONEq(t, `{"error":{"message":"upstream rejected request","type":"upstream_error"}}`, w.Body.String())
			case tc.name == "confirmed quota":
				require.Equal(t, http.StatusTooManyRequests, w.Code)
				require.JSONEq(t, `{"error":{"message":"Rate limit exceeded. Please try again later.","type":"rate_limit_error"}}`, w.Body.String())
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
		{"plain error keeps health", `{"type":"error","status":400,"code":"cyber_policy","response":{"error":{"code":"rate_limit_exceeded"}}}`, 429, true},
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
	for _, verdict := range []string{"withdrawn", "confirmed", "released", "withdrawn-cache", "confirmed-cache"} {
		s, _ := newWSRoundSession(t, credential.TypeCodexPAT, 4)
		p := s.p
		p.risk = newGatewayRisk(t, "observe")
		cached := strings.HasSuffix(verdict, "-cache")
		if cached || verdict == "released" {
			p.bill = riskHooks(t)
			riskMode(t, p.risk, "enforce")
			p.risk.Observe(risk.Event{KeyID: 1, Session: "ws", Source: "session-id"})
			riskReady(t, p.risk, "ws")
		}
		sel, err := p.sched.Select(10, domain.FormatOpenAIResponsesWS, "gpt-4o")
		require.NoError(t, err)
		t.Cleanup(sel.HandleOrDetached().Release)
		rm := wsEntry(wsRoundCreate, map[string]string{"Session-Id": "ws"})
		rm.meta = projectKey(activeKey(1, 1, 10))
		ctx := context.WithValue(t.Context(), ctxKeyReqMeta{}, rm)
		r := newRound("ws", time.Now())
		require.True(t, r.observeWSFrame(p, ctx, sel, "gpt-4o", 10, []byte(riskCompleted("old"))))
		tr := &firstWriteFailTransport{}
		if strings.HasPrefix(verdict, "withdrawn") {
			tr.err = io.ErrClosedPipe
		}
		w := &wsGatedWrite{wsRelayTransport: tr, writes: 1, started: make(chan struct{}), release: make(chan struct{})}
		done := make(chan error, 1)
		go func() { done <- r.ws.creates.write(ctx, w, websocket.MessageText, nil, time.Now().UnixNano(), nil) }()
		select {
		case <-w.started:
		case <-time.After(5 * time.Second):
			t.Fatal("create not started")
		}
		frame := riskFailed
		if cached {
			frame = riskCompleted("provisional")
		}
		require.Equal(t, cached, r.observeWSFrame(p, ctx, sel, "gpt-4o", 10, []byte(frame)))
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
		if cached {
			require.NoError(t, r.ws.creates.write(ctx, &firstWriteFailTransport{}, websocket.MessageText, nil, time.Now().UnixNano(), nil))
			require.True(t, r.observeWSFrame(p, ctx, sel, "gpt-4o", 10, []byte(riskCompleted("next"))))
			rows, errs := s.drain(t)
			require.Empty(t, errs)
			want := 2
			if verdict == "confirmed-cache" {
				want++
			}
			require.Len(t, rows, want)
			for i := range want {
				checkRiskSplit(t, roundRowOf(t, rows, i+1), true)
			}
			continue
		}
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
	rm.meta = projectKey(activeKey(1, 1, 10))
	ctx := context.WithValue(t.Context(), ctxKeyReqMeta{}, rm)
	r := newRound("ws", time.Now())
	reply := func(id string) {
		require.True(t, r.observeWSFrame(p, ctx, sel, "gpt-4o", 10, []byte(riskCompleted(id))))
	}
	create := func() {
		require.NoError(t, r.ws.creates.write(ctx, &firstWriteFailTransport{}, websocket.MessageText, []byte(wsRoundCreate), time.Now().UnixNano(), nil))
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
	rm := &reqMeta{meta: projectKey(activeKey(1, 1, 10))}
	_, _, _, _, ok := p.readAndParseFormatBody(r.Context(), domain.FormatOpenAIResponses, formatParams{}, httptest.NewRecorder(), r, rm, "request", 10, start)
	require.True(t, ok)
	return rm, context.WithValue(t.Context(), ctxKeyReqMeta{}, rm)
}

func TestRiskSettlementStampSkipsIdentity(t *testing.T) {
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}, risk: newGatewayRisk(t, "enforce"), bill: riskHooks(t)}
	start := time.Now()
	rm, ctx := riskBillingCtx(t, p, `{"model":"gpt-4o","session_id":"session"}`, start)
	// Poison only the decoder's source selector. A stamp or ineligible bill
	// must not dereference the borrowed input, even in enforce mode.
	rm.headerKey = uint8(len(sessionHeaders) + 1)
	price := func(model string, reads int64, et domain.ErrorType) *domain.UsageLog {
		l := logWithCtx(ctx, &domain.UsageLog{Model: model, CacheReadTokens: reads, ErrorType: et})
		require.Equal(t, rm.meta.KeyID, l.KeyID)
		p.applyBilling(ctx, l, start.UnixNano(), nil)
		require.Equal(t, reads, l.CacheReadTokens)
		return l
	}
	price("gpt-4o", 8, domain.ErrNone) // empty view
	p.risk.Observe(risk.Event{KeyID: 1, Session: "session", Source: "session-id"})
	riskReady(t, p.risk, "session")
	start = time.Now()
	price("gpt-4o", 0, domain.ErrNone)
	price("gpt-4o", 8, domain.ErrAbort)
	price("", 8, domain.ErrNone)
	require.Equal(t, "no_price", price("missing", 8, domain.ErrNone).BillingTier)
	p.bill.Resolver.(fixedToolPrices)["overflow"] = domain.ResolvedPrices{Overflow: true}
	require.Equal(t, "price_overflow", price("overflow", 8, domain.ErrNone).BillingTier)
	rm.riskObserved = true
	price("gpt-4o", 8, domain.ErrNone)
	rm.riskObserved = false
	for _, mode := range []string{"observe", "off"} {
		riskMode(t, p.risk, mode)
		price("gpt-4o", 8, domain.ErrNone)
	}
}

type riskPriceTransition struct {
	PriceResolver
	onResolve func(int64, string, int64, string)
}

func (f riskPriceTransition) ResolvePricesForGroup(group int64, model string, prompt int64, tier string, at time.Time) (domain.ResolvedPrices, bool) {
	rp, ok := f.PriceResolver.ResolvePricesForGroup(group, model, prompt, tier, at)
	f.onResolve(group, model, prompt, tier)
	return rp, ok
}

func TestRiskSettlementUsesPostResolutionView(t *testing.T) {
	e := newGatewayRisk(t, "enforce")
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}, risk: e, bill: riskHooks(t)}
	e.Observe(risk.Event{KeyID: 1, Session: "a/b", Source: "session-id"})
	riskReady(t, e, "a/b")
	start := time.Now()
	_, ctx := riskBillingCtx(t, p, `{"model":"gpt-4o","session_id":"a\/b"}`, start)
	stamp := func() *domain.UsageLog {
		l := logWithCtx(ctx, p.buildLog("r", 10, 10, "gpt-4o", "upstream-b", domain.FormatOpenAIResponses, 200, domain.ErrNone, usageTuple{it: 2, cr: 8, cc: 2, ot: 3}, start))
		l.BillingTier = "priority"
		return l
	}
	marked, normal := stamp(), stamp()
	p.finish(ctx, start, nil, marked)
	checkRiskSplit(t, marked, true)
	p.bill.Resolver = riskPriceTransition{p.bill.Resolver, func(group int64, model string, prompt int64, tier string) {
		require.Equal(t, int64(10), group)
		require.Equal(t, "upstream-b", model)
		require.Equal(t, int64(12), prompt)
		require.Equal(t, "priority", tier)
		riskMode(t, e, "off") // invalidates even a decision taken at entry to pricing
	}}
	p.finish(ctx, start, nil, normal)
	require.Equal(t, int64(96), normal.Cost)
	require.Equal(t, int64(168), marked.Cost)
	require.Equal(t, int64(15), marked.TotalTokens)
	checkRiskSplit(t, normal, false)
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
	bill := func(c context.Context, u usageTuple, et domain.ErrorType, commit CommitState) *domain.UsageLog {
		l := withCommit(logWithCtx(c, p.buildLog("r", 10, 10, "gpt-4o", "", domain.FormatOpenAIResponses, 200, et, u, start)), commit)
		p.finish(c, start, nil, l)
		return l
	}
	u := usageTuple{it: 2, cr: 8, cc: 2, ot: 3}
	checkRiskSplit(t, bill(early, u, domain.ErrNone, CommitResponseStarted), false)
	start = time.Now()
	rm, ctx := riskBillingCtx(t, p, body, start)
	unsent := bill(ctx, u, domain.ErrAbort, CommitNotSent)
	require.EqualValues(t, 2, unsent.InputTokens)
	require.EqualValues(t, 8, unsent.CacheReadTokens)
	require.EqualValues(t, 2, unsent.CacheCreationTokens)
	require.Zero(t, unsent.CacheCreation1hTokens)
	require.EqualValues(t, 3, unsent.OutputTokens)
	require.EqualValues(t, 15, unsent.TotalTokens)
	require.Nil(t, unsent.PriceInputMillis)
	require.Nil(t, unsent.PriceOutputMillis)
	require.Nil(t, unsent.PriceCacheReadMillis)
	require.Nil(t, unsent.PriceCacheCreationMillis)
	require.Nil(t, unsent.PriceCacheCreation1hMillis)
	require.Zero(t, unsent.Cost)
	require.Zero(t, unsent.RawCost)
	checkRiskSplit(t, bill(ctx, u, domain.ErrAbort, CommitSentAmbiguous), true)
	for _, session := range []string{"", "other", "expired"} {
		_, other := riskBillingCtx(t, p, `{"model":"gpt-4o","session_id":"`+session+`"}`, time.Now())
		checkRiskSplit(t, bill(other, u, domain.ErrNone, CommitResponseStarted), false)
	}
	for _, format := range []domain.RequestFormat{domain.FormatOpenAIImages, domain.FormatOpenAISearch} {
		row := logWithCtx(ctx, p.buildLog("r", 10, 10, "gpt-4o", "", format, 200, domain.ErrNone, u, time.Now()))
		p.finish(ctx, start, nil, row)
		require.Equal(t, int64(8), row.CacheReadTokens)
		require.Equal(t, int64(2), row.InputTokens)
	}
	hooks := p.bill
	p.bill = nil
	unpriced := bill(ctx, u, domain.ErrNone, CommitResponseStarted)
	require.Equal(t, int64(8), unpriced.CacheReadTokens)
	require.Zero(t, unpriced.Cost)
	require.Nil(t, unpriced.PriceCacheReadMillis)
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
	start = time.Now()
	_, ctx = riskBillingCtx(t, p, body, start)
	checkRiskSplit(t, bill(ctx, u, domain.ErrNone, CommitResponseStarted), true)
}

func TestRiskSettlementWSIdentity(t *testing.T) {
	e := newGatewayRisk(t, "enforce")
	p := &Proxy{risk: e, bill: riskHooks(t)}
	rm := wsEntry(`{"model":"gpt-4o","session_id":"a\/b"}`, nil)
	rm.meta = projectKey(activeKey(1, 1, 10))
	ctx := context.WithValue(t.Context(), ctxKeyReqMeta{}, rm)
	r := newRound("ws", time.Now())
	settle := func(marked bool) {
		u := usageTuple{it: 2, cr: 8, cc: 2, ot: 3}
		l := logWithCtx(ctx, p.buildRoundLog(r, 10, 10, "gpt-4o", "", domain.FormatOpenAIResponsesWS, 200, domain.ErrNone, u))
		r.settle(ctx, p, nil, l)
		checkRiskSplit(t, l, marked)
		r.roll(time.Now())
	}
	settle(false) // enforce-empty
	// A parked reader publishes the header before the mark. Delivering
	// its body and confirming its write afterwards must not move that start.
	c := dialPatchWS(t, newPatchWSUpstream(t, &patchWSHooks{echo: true}), nil)
	defer c.CloseNow()
	msg := wsAdmissionRead{client: c}
	msg.start(ctx, p)
	require.NoError(t, c.Write(ctx, websocket.MessageText, []byte(riskWSCreate)))
	waitAdmissionWSDone(t, msg.done)
	e.Observe(risk.Event{KeyID: 1, Session: "a/b", Source: "session-id"})
	riskReady(t, e, "a/b")
	typ, frame, err := msg.read()
	require.NoError(t, err)
	require.NoError(t, r.ws.creates.write(ctx, &firstWriteFailTransport{}, typ, frame, msg.started, nil))
	ok, verdict, started, _ := r.ws.creates.claim()
	require.True(t, ok)
	require.Nil(t, verdict)
	require.Positive(t, started)
	r.ws.started = started
	settle(false)
	settle(false) // no known start, even though the row's creation time is available
	r.ws.started = time.Now().UnixNano()
	settle(true)
	// Drop the borrowed token in the fixture: only the verified key-scoped
	// identity can match subsequent rounds; the routing hash alone is unsafe.
	rm.convBody = nil
	r.ws.started = time.Now().UnixNano()
	settle(true)
	rm.meta.KeyID = 2
	r.ws.started = time.Now().UnixNano()
	settle(false)
	rm.meta.KeyID = 1
	settle(false) // even a warmed identity cannot substitute for a confirmed start
	r.ws.started = time.Now().UnixNano()
	settle(true)
}

func TestRiskSettlementWSExpiry(t *testing.T) {
	s, _ := newWSRoundSession(t, credential.TypeCodexPAT, 4)
	p := s.p
	p.risk, p.bill = newGatewayRisk(t, "enforce"), riskHooks(t)
	p.risk.Observe(risk.Event{KeyID: 1, Session: "ws", Source: "session-id"})
	riskReady(t, p.risk, "ws")
	page, err := p.risk.Search(t.Context(), domain.RiskFilter{})
	require.NoError(t, err)
	require.Len(t, page.Rows, 1)
	expires := page.Rows[0].ExpiresAt
	sel, err := p.sched.Select(10, domain.FormatOpenAIResponsesWS, "gpt-4o")
	require.NoError(t, err)
	defer sel.HandleOrDetached().Release()
	rm := wsEntry(riskWSCreate, nil)
	rm.meta = projectKey(activeKey(1, 1, 10))
	// Only the settling reader advances in virtual time. The worker stays on
	// real time, so the mark is still present without a release or purge.
	synctest.Test(t, func(t *testing.T) {
		ctx := context.WithValue(t.Context(), ctxKeyReqMeta{}, rm)
		<-time.After(time.Until(expires.Add(-time.Microsecond)))
		r := newRound("ws", time.Now())
		reply := func(id string) {
			require.True(t, r.observeWSFrame(p, ctx, sel, "gpt-4o", 10, []byte(riskCompleted(id))))
		}
		create := func() {
			require.NoError(t, r.ws.creates.write(ctx, &firstWriteFailTransport{}, websocket.MessageText, []byte(riskWSCreate), time.Now().UnixNano(), nil))
		}
		reply("warm")
		require.NotZero(t, r.ws.creates.identity)
		create()
		<-time.After(time.Microsecond)
		reply("at-expiry") // create preceded expiry; settlement did not
		<-time.After(time.Microsecond)
		create()
		reply("after-expiry")
	})
	rows, errs := s.drain(t)
	require.Empty(t, errs)
	require.Len(t, rows, 3)
	for i, marked := range []bool{true, false, false} {
		checkRiskSplit(t, roundRowOf(t, rows, i+1), marked)
	}
}

func TestRiskWSTiming(t *testing.T) {
	s, peers := newWSRoundSession(t, credential.TypeSIWC, 4)
	e := newGatewayRisk(t, "enforce")
	s.p.risk, s.p.bill, s.p.cfg.BillingCapture = e, riskHooks(t), true
	done := make(chan struct{})
	s.done = done
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		s.p.HandleResponsesWS(w, r)
	}))
	t.Cleanup(gw.Close)
	s.client = dialPatchWS(t, gw, nil)
	t.Cleanup(func() { _ = s.client.CloseNow() })
	mark := func() {
		// Release and the next create can occupy the same wall-clock tick.
		// Place the synthetic trigger strictly past the microsecond fence;
		// riskReady waits until a subsequent request can match.
		e.Observe(risk.Event{KeyID: 1, Session: "ws", Source: "session-id", At: time.Now().Add(time.Microsecond)})
		riskReady(t, e, "ws")
	}
	// Round one starts before admission, not when the first message arrives.
	mark()
	require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(riskWSCreate)))
	s.acceptFirst(t, peers)
	s.reply(t, riskCompleted("a"))
	release := func() {
		page, err := e.Search(t.Context(), domain.RiskFilter{})
		require.NoError(t, err)
		require.Len(t, page.Rows, 1)
		require.NoError(t, e.Release(t.Context(), page.Rows[0].ID))
	}
	release()
	s.create(t) // reached the upstream before the mark; response arrives after it
	mark()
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
	s.create(t)
	release()
	s.reply(t, riskCompleted("g"))
	s.create(t)
	mark()
	s.reply(t, riskCompleted("h"))
	s.create(t)
	s.reply(t, riskCompleted("i"))
	rows, errs := s.finish(t, ResultSuccess)
	require.Empty(t, errs)
	require.Len(t, rows, 9)
	for i, marked := range []bool{false, false, true, false, false, true, false, false, true} {
		checkRiskSplit(t, roundRowOf(t, rows, i+1), marked)
	}
	require.Equal(t, int64(8), s.flow.snapshot()[0].Usage.CacheReadTokens)
}

var riskBillingCases = []string{"header", "plain", "no_cache", "empty", "miss", "marked", "ws_repeated"}

func riskBillingRun(t testing.TB, name string) func() {
	t.Helper()
	e := newGatewayRisk(t, "enforce")
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}, risk: e, bill: riskHooks(t)}
	session, wire := "short", "short"
	reads, want := int64(8), int64(168)
	switch name {
	case "empty", "marked", "ws_repeated": // maximum escaped identity
		session, wire = strings.Repeat("a", 256), strings.Repeat("\\u0061", 256)
	case "miss":
		wire, want = "other", 96
	case "no_cache":
		reads, want = 0, 88
	}
	if name == "empty" {
		want = 96
	} else {
		e.Observe(risk.Event{KeyID: 1, Session: session, Source: "thread-id"})
		riskReady(t, e, session)
	}
	start := time.Now()
	rm, ctx := riskBillingCtx(t, p, `{"model":"gpt-4o","session_id":"`+wire+`"}`, start)
	if name == "header" {
		rm.setEntryIdentity(http.Header{"Session-Id": {session}}, nil, domain.FormatOpenAIResponses)
	}
	r := newRound("ws", start)
	var l domain.UsageLog
	return func() {
		l = domain.UsageLog{Model: "gpt-4o", Format: domain.FormatOpenAIResponses, GroupID: 10, InputTokens: 2, CacheReadTokens: reads, CacheCreationTokens: 2, OutputTokens: 3, TotalTokens: 7 + reads, ErrorType: domain.ErrNone}
		if name == "ws_repeated" {
			l.Format = domain.FormatOpenAIResponsesWS
			r.settle(ctx, p, nil, logWithCtx(ctx, &l))
			r.roll(start)
			r.ws.started = start.UnixNano()
		} else {
			p.finish(ctx, start, nil, logWithCtx(ctx, &l))
		}
		if l.Cost != want {
			t.Fatalf("unexpected charge: %d, want %d", l.Cost, want)
		}
	}
}

func TestRiskBillingAllocations(t *testing.T) {
	for _, name := range riskBillingCases {
		require.Zero(t, testing.AllocsPerRun(200, riskBillingRun(t, name)), name)
	}
}

func BenchmarkRiskBilling(b *testing.B) {
	for _, name := range riskBillingCases {
		b.Run(name, func(b *testing.B) {
			run := riskBillingRun(b, name)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				run()
			}
		})
	}
}
