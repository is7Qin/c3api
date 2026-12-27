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
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/usage"
)

// Use the real selection, SDK and health store, but no asynchronous workers.
func newQuotaProxy(t *testing.T, upstream string, tr domain.CodexResponsesTransport, ext *domain.AccountExt, rules ...domain.Rule) (*retryFixture, *healthReadback, *rule.RuleEngine) {
	t.Helper()
	return newQuotaProxyTransport(t, newFirstFrameGuardTransport(t, upstream), tr, ext, rules...)
}

func newQuotaProxyTransport(t *testing.T, rt http.RoundTripper, tr domain.CodexResponsesTransport, ext *domain.AccountExt, rules ...domain.Rule) (*retryFixture, *healthReadback, *rule.RuleEngine) {
	t.Helper()
	return quotaReplica(t, newHealthReadback(t), rt, tr, ext, nil, rules...)
}

func quotaReplica(t *testing.T, hr *healthReadback, rt http.RoundTripper, tr domain.CodexResponsesTransport, ext *domain.AccountExt, additional []*domain.Account, rules ...domain.Rule) (*retryFixture, *healthReadback, *rule.RuleEngine) {
	t.Helper()
	f := &retryFixture{}
	store := &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}
	for _, r := range rules {
		_, err := store.CreateRule(t.Context(), r)
		require.NoError(t, err)
	}
	re := rule.New(rule.Config{EventQueueSize: 1}, store, nil, testRuleSink, nil)
	require.NoError(t, re.Reload(t.Context()))
	tpl := &domain.Template{ID: 1, Name: "fixture", CredentialType: ext.CredentialType, CodexResponsesTransport: tr,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS}, Models: []string{"gpt-4o"}}
	f.accounts = []*domain.Account{{ID: 10, TemplateID: 1, Template: tpl, Enabled: true, LifecycleRevision: 9, IdentityRevision: 7, FailureEpoch: 3, MaxConcurrency: 1, Ext: ext}}
	f.accounts = append(f.accounts, additional...)
	pool := testEgressPool(rt)
	s := scheduler.New(scheduler.Config{SyncInterval: time.Hour, Egress: pool}, noopLoader{accs: map[int64][]*domain.Account{10: f.accounts}}, re, hr.h, nil, nil, nil)
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": activeKey(1, 1, 10)}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(t.Context()))
	rec := usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour}, &f.logs, nil)
	errs := usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, FlushInterval: time.Hour}, &f.errs, nil)
	codex := sdkbridge.NewCodex(sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{Store: &fakeFailureStore{}, Failer: s}), pool, nil, sdkbridge.RotationDeps{Log: testProxyLog})
	f.Proxy = New(Config{MaxBodySize: 1 << 20, FailoverAttempts: 2, UpstreamTimeout: 5 * time.Second, UpstreamStreamTimeout: 30 * time.Second, UsageCapture: true},
		s, rec, nil, auth, testProxyLog, nil, errs, Deps{Codex: codex})
	f.reload(t)
	f.SetAttemptLogs(&f.attempts)
	return f, hr, re
}

func (hr *healthReadback) requireQuota(t *testing.T, accountID, revision int64) {
	t.Helper()
	states := hr.statesFor(t, accountID)
	require.Len(t, states, 1)
	for key, state := range states {
		require.Equal(t, "*", key.Quality)
		require.Equal(t, revision, key.IdentityRevision)
		require.Equal(t, scheduler.StateRetryAfter, state)
	}
}

func TestReasoningRecoveryQuota(t *testing.T) {
	// The corrected dispatch is independently refused. It alone must suspend
	// the account, without reusing the first failure's input correction.
	up, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: 400, body: reasoningRejection}, codexHTTPStep{status: 403, body: codexWSQuotaNoStatusFrame})
	f, hr, _ := newQuotaProxy(t, up.URL, "http", codexWSExt(10, "fixture-at", "fixture-rt"),
		domain.Rule{Name: "pass", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("429")}})
	q, flow := wireObserverHarness(t, f.Proxy)
	w := f.serve(contResponsesReq(reasoningRequest(true)))
	require.Equal(t, 2, calls.callsN())
	require.True(t, reasoningShape(calls.body(0), false))
	require.True(t, reasoningShape(calls.body(1), true))
	require.Equal(t, 429, w.Code)
	require.Empty(t, w.Header().Values("Retry-After"))
	require.JSONEq(t, `{"error":{"type":"rate_limit_error","message":"Rate limit exceeded. Please try again later."}}`, w.Body.String())
	row := f.drain(t, 2, 429)
	require.Equal(t, domain.ResponsesQuotaMessage, *row.ErrorMessage)
	attempts := f.attempts.snapshot()
	require.Equal(t, 400, attempts[0].StatusCode)
	require.NotContains(t, *attempts[0].ErrorMessage, "private-marker")
	require.Equal(t, 429, attempts[1].StatusCode)
	require.Equal(t, domain.ResponsesQuotaMessage, *attempts[1].ErrorMessage)
	rows := flow.snapshot()
	require.Len(t, rows, 2)
	require.True(t, rows[0].RevisedInput)
	require.False(t, rows[1].RevisedInput)
	require.Zero(t, q.GlobalInflight())
	require.Zero(t, f.sched.RuleEventsSubmitted())
	hr.requireQuota(t, 10, 7)
}

const wsQuotaOuterRisk = `{"type":"error","status":400,"code":"cyber_policy","error":{"type":"usage_limit_reached"}}`

func TestCodexQuotaUnverifiedFrame(t *testing.T) {
	pass := domain.Rule{Name: "pass", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("429")}}
	for _, source := range []string{"missing", "redirect", "direct"} {
		for _, lane := range []string{"guard", "aggregate"} {
			t.Run(source+"/"+lane, func(t *testing.T) {
				resetUpstreamRejectGate()
				warn := newRejectWarnFixture(t)
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					_ = r.Body.Close()
					switch source {
					case "missing":
						r = nil
					case "redirect":
						r.Response = &http.Response{}
					}
					wire := sseData("error", codexWSQuotaNoStatusFrame)
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(wire))}, nil
				})
				f, hr, _ := newQuotaProxyTransport(t, rt, "http", siwcGuardExt(10, "fixture-at", "fixture-rt"), pass)
				warn.attach(f.Proxy)
				f.cfg.FailoverAttempts = 1
				body := retryRequest
				if lane == "aggregate" {
					body = strings.Replace(body, "true", "false", 1)
				}
				w := f.serve(contResponsesReq(body))
				require.Equal(t, 429, w.Code)
				row := f.drain(t, 1, 429)
				for _, output := range []string{w.Body.String(), *row.ErrorMessage, *f.attempts.snapshot()[0].ErrorMessage, fmt.Sprint(warn.records(t))} {
					require.NotContains(t, output, inbandQuotaMsg)
					require.NotContains(t, output, "subscription_sharing_usage_limit_exceeded")
				}
				require.Zero(t, f.sched.RuleEventsSubmitted(), "ordinary 429 pass rule does not punish")
				want := "upstream rejected request"
				if source == "direct" {
					want = domain.ResponsesQuotaMessage
					hr.requireQuota(t, 10, 7)
				} else {
					require.Empty(t, hr.statesFor(t, 10))
				}
				require.Equal(t, want, gjson.GetBytes(w.Body.Bytes(), "error.message").String())
				require.Equal(t, want, *row.ErrorMessage)
				require.Equal(t, want, *f.attempts.snapshot()[0].ErrorMessage)
			})
		}
	}
}

func TestCodexQuotaBeforeCommit(t *testing.T) {
	const message = "Rate limit exceeded. Please try again later."
	const failed = `{"type":"response.failed","response":{"error":{"code":"insufficient_quota","message":"` + inbandQuotaMsg + `"}}}`
	const envelope = `{"error":{"type":"rate_limit_error","message":"` + message + `"}}`
	empty := domain.Rule{Name: "pass", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("429")}}
	window := domain.Rule{Name: "later", Enabled: true, Priority: 50, When: domain.RuleWhen{Kind: new("429"), Ratio429GE: new(0.6), CountTotalGE: new(10), WindowSeconds: new(240)}, Then: domain.RuleThen{FailAccount: true}}
	custom := empty
	custom.Then = domain.RuleThen{ResponseCode: new(503), CustomMessage: new("custom override"), FailAccount: true}
	unmatched := empty
	unmatched.When.Kind = new("5xx")
	for _, tc := range []struct {
		name  string
		rules []domain.Rule
	}{
		{"pass before window", []domain.Rule{empty, window}},
		{"seed", nil},
		{"unmatched", []domain.Rule{unmatched}},
		{"custom", []domain.Rule{custom}},
		{"full", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Previously the upstream body reached the generic reject WARN, then
			// the 429 rule determined both exposure and whether to suspend at all.
			resetUpstreamRejectGate()
			warn := newRejectWarnFixture(t)
			up, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: 429, body: codexWSQuotaNoStatusFrame})
			f, hr, re := newQuotaProxy(t, up.URL, "http", codexPATExt(10, "fixture"), tc.rules...)
			warn.attach(f.Proxy)
			if tc.name == "full" {
				re.Enqueue(rule.Event{Kind: rule.KindOK})
				re.Enqueue(rule.Event{Kind: rule.KindOK})
				require.EqualValues(t, 1, re.AdmissionDropped())
			}
			before := re.AdmissionDropped()
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, 429, w.Code)
			require.Empty(t, w.Header().Values("Retry-After"))
			require.JSONEq(t, envelope, w.Body.String())
			require.Zero(t, f.sched.RuleEventsSubmitted())
			require.Equal(t, before, re.AdmissionDropped())
			f.sched.FlushRules()
			hr.requireQuota(t, 10, 7)
			second := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, 429, second.Code)
			require.Equal(t, "1", second.Header().Get("Retry-After"))
			require.Equal(t, 1, calls.callsN())
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Empty(t, us)
			require.Len(t, es, 2)
			for _, row := range es {
				if row.ErrorType == domain.ErrNoAccount {
					require.Nil(t, row.AttemptOrdinal)
					continue
				}
				require.Equal(t, domain.Err429, row.ErrorType)
				require.Equal(t, message, *row.ErrorMessage)
				require.Equal(t, CommitUpstreamResponded.String(), *row.CommitState)
			}
			attempts := f.attempts.snapshot()
			require.Len(t, attempts, 1)
			require.Equal(t, message, *attempts[0].ErrorMessage)
			require.Equal(t, string(domain.Err429), attempts[0].ErrorType)
			require.Equal(t, CommitUpstreamResponded.String(), *attempts[0].CommitState)
			logs := fmt.Sprint(warn.records(t))
			require.NotContains(t, logs, inbandQuotaMsg)
			require.NotContains(t, logs, "subscription_sharing_usage_limit_exceeded")
		})
	}

	// These paths used to lose the cause behind an HTTP status (or the SDK
	// read wrapper), and a non-429 handshake terminated before the pipeline.
	for _, phase := range []string{"http402", "guard", "aggregate-http", "upgrade426", "dial426", "prewarm", "read", "read400", "aggregate-ws", "http403", "nonstream403", "upgrade403", "dial403"} {
		t.Run(phase, func(t *testing.T) {
			tr := domain.CodexResponsesTransportHTTP
			ext := codexWSExt(10, "fixture-at", "fixture-rt")
			var up *httptest.Server
			var ws *codexWSUpstream
			var calls *codexHTTPUpstream
			var diagnostic *rejectWarnFixture
			switch phase {
			case "http403", "nonstream403", "upgrade403", "dial403":
				// A terminal 403 must still reach the restricted observer even
				// when the quota projection consumes its status and body.
				diagnostic = codex403Fixture(t)
				if phase == "upgrade403" || phase == "dial403" {
					tr = domain.CodexResponsesTransportWS
				}
				up, calls = newCodexHTTPUpstream(t, codexHTTPStep{status: 403, body: codexWSQuotaNoStatusFrame})
			case "guard", "aggregate-http":
				if phase == "guard" {
					ext = siwcGuardExt(10, "fixture-at", "fixture-rt")
				}
				up, calls = newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{failed}})
			case "upgrade426", "dial426":
				tr = domain.CodexResponsesTransportWS
				up, calls = newCodexHTTPUpstream(t, codexHTTPStep{status: 426, body: codexWSQuotaNoStatusFrame})
			case "read400":
				tr = domain.CodexResponsesTransportWS
				up, ws = newCodexWSScriptUpstream(t, wsQuotaOuterRisk)
			case "prewarm", "read", "aggregate-ws":
				tr = domain.CodexResponsesTransportWS
				up, ws = newCodexWSScriptUpstream(t, failed)
				if phase == "prewarm" {
					ws.prewarmScript = []string{codexWSQuotaNoStatusFrame}
				}
			default:
				up, calls = newCodexHTTPUpstream(t, codexHTTPStep{status: 402, body: codexWSQuotaNoStatusFrame})
			}
			f, hr, _ := newQuotaProxy(t, up.URL, tr, ext, empty, window)
			rec, flow := wireObserverHarness(t, f.Proxy)
			if phase == "dial426" || phase == "dial403" {
				c, done := f.openWS(t, wsRoundCreate)
				frame := readResponsesWSFrame(t, c)
				readResponsesWSClose(t, c, websocket.StatusNormalClosure)
				waitAdmissionWSDone(t, done)
				require.JSONEq(t, `{"type":"error","status":429,"error":{"type":"rate_limit_error","message":"`+message+`"}}`, string(frame))
			} else {
				body := retryRequest
				if strings.HasPrefix(phase, "aggregate-") || phase == "nonstream403" {
					body = strings.Replace(body, "true", "false", 1)
				}
				w := f.serve(contResponsesReq(body))
				require.Equal(t, 429, w.Code, w.Body.String())
				require.JSONEq(t, envelope, w.Body.String())
				require.Empty(t, w.Header().Values("Retry-After"))
			}
			if ws != nil {
				require.Equal(t, 1, ws.upgradesN())
				if phase == "prewarm" {
					require.Len(t, ws.prewarmsSnapshot(), 1)
					require.Empty(t, ws.framesSnapshot())
				} else {
					require.Len(t, ws.framesSnapshot(), 1)
				}
			} else {
				require.Equal(t, 1, calls.callsN())
			}
			rows := flow.snapshot()
			require.Len(t, rows, 1)
			require.EqualValues(t, 429, rows[0].HTTPStatus)
			require.Equal(t, CommitUpstreamResponded, rows[0].Commit)
			require.Zero(t, rec.GlobalInflight())
			require.Zero(t, f.sched.RuleEventsSubmitted())
			hr.requireQuota(t, 10, 7)
			row := f.drain(t, 1, 429)
			require.Equal(t, message, *row.ErrorMessage)
			require.Equal(t, message, *f.attempts.snapshot()[0].ErrorMessage)
			if diagnostic != nil {
				records := diagnostic.codex403Records(t)
				require.Len(t, records, 1)
				entry, stage := "rest_stream", "sdk_http_error"
				if tr == domain.CodexResponsesTransportWS {
					stage = "ws_upgrade"
				}
				switch phase {
				case "nonstream403":
					entry = "rest_nonstream"
				case "dial403":
					entry = "ws_dial"
				}
				require.Equal(t, row.RequestID, records[0]["request_id"])
				require.Equal(t, entry, records[0]["entrypoint"])
				require.Equal(t, stage, records[0]["stage"])
				require.Equal(t, "json", records[0]["body_shape"])
				logs := fmt.Sprint(diagnostic.records(t))
				require.NotContains(t, logs, inbandQuotaMsg)
				require.NotContains(t, logs, "subscription_sharing_usage_limit_exceeded")
			}
		})
	}

	for _, tc := range []struct {
		name, path, body string
		dir              domain.ProtocolConvert
	}{
		{"chat", "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, domain.ProtocolConvertChatToResp},
		{"messages", "/v1/messages", `{"model":"gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, domain.ProtocolConvertMessToResp},
		{"gemini", "/v1beta/models/gpt-4o:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, domain.ProtocolConvertGeminiToResp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, _ := newCodexHTTPUpstream(t, codexHTTPStep{status: 402, body: codexWSQuotaNoStatusFrame})
			f, hr, _ := newQuotaProxy(t, up.URL, "http", codexPATExt(10, "fixture"))
			f.key("ck-1", 1, tc.dir)
			r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			r.Header.Set("Authorization", "Bearer ck-1")
			w := f.serve(r)
			require.Equal(t, 429, w.Code, w.Body.String())
			want := envelope
			switch tc.name {
			case "messages":
				want = `{"type":"error","error":{"type":"rate_limit_error","message":"` + message + `"}}`
			case "gemini":
				want = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"` + message + `"}}`
			}
			require.JSONEq(t, want, w.Body.String())
			hr.requireQuota(t, 10, 7)
			f.drain(t, 1, 429)
		})
	}

	t.Run("lazy 1009 fallback", func(t *testing.T) {
		ws, script := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
		post, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: 402, body: codexWSQuotaNoStatusFrame})
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				post.Config.Handler.ServeHTTP(w, r)
				return
			}
			ws.Config.Handler.ServeHTTP(w, r)
		}))
		t.Cleanup(up.Close)
		f, hr, _ := newQuotaProxy(t, up.URL, "ws", codexWSExt(10, "fixture-at", "fixture-rt"))
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 429, w.Code, w.Body.String())
		require.JSONEq(t, envelope, w.Body.String())
		require.Equal(t, 1, calls.callsN())
		require.Len(t, script.framesSnapshot(), 1)
		hr.requireQuota(t, 10, 7)
		f.drain(t, 1, 429)
	})

	t.Run("non Codex same code", func(t *testing.T) {
		up, _ := newSequenceUpstream(t, []int{429}, []string{codexWSQuotaNoStatusFrame})
		var logs captureLogStore
		p := newPatchProxy(t, customPatchTpl(t, 10, up.URL, []domain.RequestFormat{domain.FormatOpenAIResponses}, ""), nil, nil, &logs, "", nil)
		w := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(w, contResponsesReq(retryRequest))
		require.Equal(t, 429, w.Code)
		require.Equal(t, "rate limited", gjson.GetBytes(w.Body.Bytes(), "error.message").String())
		require.Equal(t, "1", w.Header().Get("Retry-After"))
		require.EqualValues(t, 1, p.sched.RuleEventsSubmitted())
		drainSurface(t, p, &logs, &logs)
	})

	t.Run("cancel after observation", func(t *testing.T) {
		up, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: 429, body: codexWSQuotaNoStatusFrame})
		f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), "http", 2, false)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.SetAttemptLogs(retryInterrupt{&f.attempts, cancel})
		f.serve(contResponsesReq(retryRequest).WithContext(ctx))
		require.Equal(t, 1, calls.callsN())
		f.drain(t, 1, 499)
	})

	t.Run("unsafe 403 retains diagnostics", func(t *testing.T) {
		fx := codex403Fixture(t)
		up, _ := newCodexHTTPUpstream(t, codexHTTPStep{status: 403, body: codexWSQuotaNoStatusFrame + "junk"})
		var logs captureLogStore
		p, _ := newWSErrProxy(t, up.URL, map[int64]*domain.AccountExt{10: codexPATExt(10, "fixture")}, &logs)
		w := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(w, contResponsesReq(retryRequest))
		require.Len(t, fx.codex403Records(t), 1)
		require.NotContains(t, fmt.Sprint(fx.records(t)), inbandQuotaMsg)
		require.NotContains(t, w.Body.String(), inbandQuotaMsg)
	})

	// SDK Unsafe withholds an HTML response, not the existing 5xx failover.
	for _, tc := range []struct {
		name, body  string
		code, calls int
	}{
		{"html502", "<html>private-gateway</html>", 502, 2},
		{"html503", "<html>private-gateway</html>", 503, 2},
		{"html501", "<html>private-gateway</html>", 501, 1},
		{"unsafe503 SDK veto", retryTurn + "junk", 503, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: tc.code, body: tc.body}, codexHTTPStep{status: 200, events: []string{responsesWSCompletedFrame}})
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), "http", 2, false)
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, tc.calls, calls.callsN())
			require.NotContains(t, w.Body.String(), tc.body)
			if tc.calls == 2 {
				require.Equal(t, 200, w.Code)
				row := f.drain(t, 1, 200)
				require.NotEqual(t, row.AccountID, f.attempts.snapshot()[0].AccountID)
			} else {
				f.drain(t, 1, tc.code)
			}
			attempt := f.attempts.snapshot()[0]
			require.Equal(t, tc.code, attempt.StatusCode)
			if attempt.ErrorMessage != nil {
				require.NotContains(t, *attempt.ErrorMessage, "private-gateway")
			}
		})
	}

	t.Run("oversize immediate failover", func(t *testing.T) {
		// A second account is already available. No wait ticket is needed.
		up, ws := newCodexWSScriptUpstream(t, responsesWSCompletedFrame)
		ws.prewarmScript = []string{strings.Replace(retryTurn, "busy", strings.Repeat("x", 1<<20), 1)}
		ws.prewarmScriptLimit = 1
		f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), "ws", 2, false)
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 2, ws.upgradesN())
		require.Len(t, ws.framesSnapshot(), 1)
		require.Equal(t, 200, w.Code)
		row := f.drain(t, 1, 200)
		require.NotEqual(t, row.AccountID, f.attempts.snapshot()[0].AccountID)
	})

	for _, lane := range []string{"direct", "converted"} {
		t.Run("oversize prewarm/"+lane, func(t *testing.T) {
			// Withholding a large unsafe refusal must not make a previously
			// over-budget retry admissible by shrinking its retained body to nil.
			up, ws := newCodexWSScriptUpstream(t, responsesWSCompletedFrame)
			raw := strings.Replace(retryTurn, `"message"`, `"headers":{"Retry-After":2},"message"`, 1)
			ws.prewarmScript = []string{strings.Replace(raw, "busy", inbandQuotaMsg+strings.Repeat("x", 1<<20), 1)}
			ws.prewarmScriptLimit = 1
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), "ws", 2, false)
			other := f.waiting.Begin(2, 2, 1, 1, (64<<20)-(512<<10))
			require.NotNil(t, other)
			var w *httptest.ResponseRecorder
			if lane == "converted" {
				f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
				w = postChatConv(t, f.Proxy, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`, nil)
			} else {
				w = f.serve(contResponsesReq(retryRequest))
			}
			other.Close()
			require.Equal(t, 1, ws.upgradesN())
			require.Empty(t, ws.framesSnapshot())
			require.Equal(t, 429, w.Code)
			require.NotContains(t, w.Body.String(), inbandQuotaMsg)
			require.NotContains(t, w.Body.String(), message)
			f.drain(t, 1, 429)
		})
	}

	malformed := strings.TrimSuffix(codexWSQuotaNoStatusFrame, "}")
	require.False(t, gjson.Valid(malformed))
	const ordinary = `{"error":{"type":"authentication_error","message":"ordinary refusal"}}`
	for _, tr := range []domain.CodexResponsesTransport{"http", "ws"} {
		for _, tc := range []struct {
			status         int
			complete       bool
			name, document string
		}{
			{429, false, "structured", codexWSQuotaNoStatusFrame},
			{401, false, "structured", codexWSQuotaNoStatusFrame},
			{401, true, "structured", codexWSQuotaNoStatusFrame},
			{401, false, "malformed", malformed},
			{401, true, "malformed", malformed},
			{401, true, "ordinary", ordinary},
		} {
			t.Run(fmt.Sprintf("unsafe rejection/%s/%d/complete=%t/%s", tr, tc.status, tc.complete, tc.name), func(t *testing.T) {
				resetUpstreamRejectGate()
				warn := newRejectWarnFixture(t)
				calls := 0
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					calls++
					if r.Body != nil {
						_ = r.Body.Close()
					}
					var body io.Reader = strings.NewReader(tc.document)
					if !tc.complete {
						body = io.MultiReader(body, iotest.ErrReader(io.ErrUnexpectedEOF))
					}
					return &http.Response{Request: r, StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(body), ContentLength: int64(len(tc.document))}, nil
				})
				f, hr, _ := newQuotaProxyTransport(t, rt, tr, codexPATExt(10, "fixture"), empty, domain.Rule{Name: "ordinary", Enabled: true, Priority: 2, When: domain.RuleWhen{Kind: new("4xx")}})
				warn.attach(f.Proxy)
				w := f.serve(contResponsesReq(retryRequest))
				require.Equal(t, 1, calls)
				require.Equal(t, tc.status, w.Code)
				require.Empty(t, hr.statesFor(t, 10))
				row := f.drain(t, 1, tc.status)
				attempt := f.attempts.snapshot()[0]
				require.Equal(t, tc.status, attempt.StatusCode)
				if tc.document == ordinary {
					require.JSONEq(t, ordinary, w.Body.String())
				}
				for _, text := range []string{w.Body.String(), *row.ErrorMessage, *attempt.ErrorMessage, fmt.Sprint(warn.records(t))} {
					require.NotContains(t, text, inbandQuotaMsg)
					require.NotContains(t, text, "subscription_sharing_usage_limit_exceeded")
					require.NotContains(t, text, message)
				}
			})
		}
	}

	t.Run("ambiguous declaration", func(t *testing.T) {
		up, _ := newCodexHTTPUpstream(t, codexHTTPStep{status: 400, body: codexWSQuotaNoStatusFrame + "junk"})
		f, hr, _ := newQuotaProxy(t, up.URL, "http", codexPATExt(10, "fixture"))
		w := f.serve(contResponsesReq(retryRequest))
		require.GreaterOrEqual(t, w.Code, 400)
		require.NotContains(t, w.Body.String(), inbandQuotaMsg)
		require.NotContains(t, w.Body.String(), message)
		require.Empty(t, hr.statesFor(t, 10))
		_, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		require.Len(t, es, 1)
		require.NotContains(t, *es[0].ErrorMessage, inbandQuotaMsg)
	})

	for _, tc := range []struct {
		name             string
		status, attempts int
		hint             string
	}{
		{"hint", 429, 1, "37"},
		{"already terminal", 402, 1, "37"},
		{"sdk veto", 429, 1, "37"},
		{"hard continuation", 429, 1, "37"},
		{"previous heartbeat", 429, 1, ""},
		{"last ordinary", 429, 2, "3"},
		{"last quota", 429, 2, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				calls++
				_ = r.Body.Close()
				raw, hint := codexWSQuotaNoStatusFrame, "37"
				if tc.name == "sdk veto" {
					raw = strings.TrimSuffix(raw, "}") + `,"response":{"error":{"code":"turn_rate_limit_exceeded","type":"rate_limit_error"}}}`
				}
				if calls > 1 {
					hint = "invalid"
					if tc.name == "last ordinary" {
						raw, hint = `{"error":{"code":"rate_limit_exceeded","message":"ordinary"}}`, "3"
					}
				}
				return &http.Response{Request: r, StatusCode: tc.status, Header: http.Header{"Retry-After": {hint}, "X-Private": {"untrusted"}}, Body: io.NopCloser(strings.NewReader(raw))}, nil
			})
			n := 2
			if tc.name == "hint" || tc.name == "previous heartbeat" {
				n = 1
			}
			f := newRetryFixture(t, rt, "http", n, false)
			const format = domain.FormatOpenAIResponses
			sel, plan, attempt, err := f.selectWithPlan(10, format, "gpt-4o", scheduler.AttemptPlanIdentity{RequestID: "quota", UserID: 1}, scheduler.Execution{})
			require.NoError(t, err)
			w := httptest.NewRecorder()
			st := attemptState{format: format, routeFormat: format, caller: f.callers[format], stream: true, hardContinuation: tc.name == "hard continuation"}
			if tc.name == "previous heartbeat" {
				st.delivery = &streamDelivery{committed: true}
				_, _ = w.WriteString(": keepalive\n\n")
			}
			r := contResponsesReq(retryRequest)
			f.failoverLoopWithPlan(r.Context(), w, r, format, "quota", 10, time.Now(), "gpt-4o", []byte(retryRequest), sel, plan, attempt, st, &chatAttempt{f.Proxy}, &httpSink{}, false)
			require.Equal(t, tc.attempts, calls)
			require.Equal(t, tc.hint, w.Header().Get("Retry-After"))
			require.Empty(t, w.Header().Get("X-Private"))
			wire := w.Body.String()
			if st.deliveredCommitted() {
				require.Equal(t, 200, w.Code)
				require.Equal(t, 1, strings.Count(wire, "event: error\n"))
				require.Equal(t, 1, strings.Count(wire, "event: response.failed\n"))
				require.Equal(t, 2, strings.Count(wire, message))
				require.Contains(t, wire, `"type":"rate_limit_error"`)
				require.NotContains(t, wire, "invalid_request_error")
			} else if tc.name == "last ordinary" {
				require.Contains(t, wire, "ordinary")
				require.NotContains(t, wire, message)
			} else {
				require.Equal(t, 429, w.Code)
				require.JSONEq(t, envelope, wire)
			}
			f.drain(t, calls, 429)
			require.Equal(t, message, *f.attempts.snapshot()[0].ErrorMessage)
		})
	}

	for _, phase := range []string{"raw", "aggregate", "transport"} {
		t.Run("foreign/"+phase, func(t *testing.T) {
			var prior error
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				if prior == nil {
					return &http.Response{Request: r, StatusCode: 429, Header: http.Header{"Retry-After": {"41"}}, Body: io.NopCloser(strings.NewReader(codexWSQuotaNoStatusFrame))}, nil
				}
				if phase == "transport" {
					return nil, fmt.Errorf("transport: %w", prior)
				}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(iotest.ErrReader(prior))}, nil
			})
			f := newRetryFixture(t, rt, "http", 1, true)
			resetUpstreamRejectGate()
			warn := newRejectWarnFixture(t)
			warn.attach(f.Proxy)
			_, prior = f.streamFailure(t, "http")
			require.NotEmpty(t, sdkbridge.ResponsesRejectionOf(prior).QuotaReason)
			body := retryRequest
			if phase == "aggregate" {
				body = strings.Replace(body, "true", "false", 1)
			}
			w := f.serve(contResponsesReq(body))
			require.NotEqual(t, "41", w.Header().Get("Retry-After"))
			require.NotEqual(t, message, gjson.GetBytes(w.Body.Bytes(), "error.message").String())
			require.EqualValues(t, 1, f.sched.RuleEventsSubmitted(), "foreign errors must not enter the quota channel")
			row := f.drain(t, 1, 429)
			require.NotContains(t, w.Body.String(), inbandQuotaMsg)
			require.NotContains(t, fmt.Sprint(warn.records(t)), inbandQuotaMsg)
			if em := f.attempts.snapshot()[0].ErrorMessage; em != nil {
				require.NotContains(t, *em, inbandQuotaMsg)
			}
			if row.ErrorMessage != nil {
				require.NotContains(t, *row.ErrorMessage, inbandQuotaMsg)
			}
		})
	}
}
