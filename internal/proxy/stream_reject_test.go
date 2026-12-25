// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// Other WARNs (for example fatal reporting) are not rejection fingerprints.
func (f *rejectWarnFixture) rejects(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, r := range f.records(t) {
		if r["msg"] == wantUpstreamRejectWarnMessage {
			out = append(out, r)
		}
	}
	return out
}

// The WS view has no SSE comments. Hold its normal reply until the client has
// read the real heartbeat, then send the rejection on that same connection.
func postStreamRejectAfterHeartbeat(t *testing.T, p *Proxy, up *sessionWSUpstream, last string) (*http.Response, string) {
	t.Helper()
	p.cfg.StreamKeepaliveInterval = 10 * time.Millisecond
	gate := make(chan struct{})
	up.setGate(gate)
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	defer close(gate)
	resp := postResponses(t, srv, siwcGuardPayload)
	defer resp.Body.Close()
	beat := make([]byte, len(": keepalive\n"))
	_, err := io.ReadFull(resp.Body, beat)
	require.NoError(t, err)
	require.Equal(t, ": keepalive\n", string(beat))
	waitArrived(t, up, "response.create")
	up.mu.Lock()
	conn := up.conns[0]
	up.mu.Unlock()
	require.NoError(t, conn.Write(t.Context(), websocket.MessageText, []byte(last)))
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, string(beat) + string(data)
}

func TestStreamRejectDelivery(t *testing.T) {
	const (
		limits   = `{"type":"codex.rate_limits"}`
		wsReject = `{"type":"error","status":400,"error":{"code":"context_length_exceeded","message":"input too long","param":"input"}}`
		conflict = `{"type":"error","code":"context_length_exceeded","message":"outer","param":"tools","error":{"message":"inner"}}`
	)
	for _, lane := range append(preDeliveryLanes(), preDeliveryLane{name: "ws"}) {
		for _, tc := range []struct {
			name, content         string
			http, attempts, usage int
			commit                string
		}{
			{"created", "", 400, 1, 0, ""},
			{"heartbeat", preDeliveryPingFrame, 200, 0, 0, "upstream_responded"},
			{"limits", limits, 200, 0, 1, "sent_ambiguous"},
			{"delta", respTermDelta, 200, 0, 1, "sent_ambiguous"},
			{"conflict", respTermDelta, 200, 0, 1, "sent_ambiguous"},
		} {
			t.Run(lane.name+"/"+tc.name, func(t *testing.T) {
				resetUpstreamRejectGate()
				testHealthSink.reset()
				fx, store := newRejectWarnFixture(t), &captureLogStore{}
				var p *Proxy
				var sink *captureAttemptSink
				var heartbeat *sessionWSUpstream
				var calls func() int
				message, param := "input too long", ""
				if lane.name == "ws" {
					var up *httptest.Server
					param = "input"
					if tc.content == preDeliveryPingFrame {
						up, heartbeat = newSessionWSUpstream(t, "")
						calls = func() int { return len(heartbeat.requests()) }
					} else {
						last := wsReject
						if tc.name == "conflict" {
							last = strings.Replace(conflict, `"type":"error"`, `"type":"error","status":400`, 1)
							message, param = "outer", "tools"
						}
						script := []string{t6RespCreated}
						if tc.content != "" {
							script = append(script, tc.content)
						}
						var mock *codexWSUpstream
						up, mock = newCodexWSScriptUpstream(t, append(script, last)...)
						calls = func() int { return len(mock.framesSnapshot()) }
					}
					p, _ = newWSErrProxy(t, up.URL, map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10"), 20: codexPATExt(20, "pat-20")}, store)
					sink = &captureAttemptSink{}
					p.SetAttemptLogs(sink)
				} else {
					last, content := inputReject, tc.content
					if tc.name == "conflict" {
						last, message = conflict, "inner"
					}
					if tc.usage == 1 {
						content = "data: " + content + "\n\n"
					}
					up, mock := newPreDeliveryUpstream(t, lane.path, preDeliveryReply{200, sseData("response.created", t6RespCreated) + content + sseData("error", last)})
					calls = mock.attempts
					p, sink = lane.newProxy(t, up.URL, store)
				}
				// Keep the running Codex worker under fixture cleanup. This request uses
				// separate stores and a nonstarted errlog so both queues drain synchronously.
				errStore := &captureLogStore{}
				p.errlog = usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, FlushInterval: time.Hour}, errStore, nil)
				pinPreDeliveryRoute(p, 10, 20)
				q, tap := wireObserverHarness(t, fx.attach(p))
				var resp *http.Response
				var body string
				if heartbeat != nil {
					resp, body = postStreamRejectAfterHeartbeat(t, p, heartbeat, wsReject)
				} else {
					resp, body = postPreDelivery(t, p, siwcGuardPayload)
				}
				require.Equal(t, tc.http, resp.StatusCode, body)
				require.Equal(t, 1, calls())
				if tc.http == 400 {
					requireInputErrorHTTP(t, resp, body)
				} else {
					if tc.name == "heartbeat" {
						require.Contains(t, body, ": keepalive\n")
					} else {
						require.Contains(t, body, tc.content)
					}
					requireInputErrorFrames(t, body, "context_length_exceeded", message)
				}
				usageRows, errRows := drainSurface(t, p, store, errStore)
				require.Len(t, usageRows, tc.usage)
				require.Len(t, errRows, 1)
				row := errRows[0]
				if tc.usage == 1 {
					require.Same(t, row, usageRows[0])
				}
				require.Zero(t, row.TotalTokens)
				require.Equal(t, 400, row.StatusCode)
				require.Equal(t, domain.Err4xx, row.ErrorType)
				attempts := sink.snapshot()
				require.Len(t, attempts, tc.attempts)
				if tc.commit == "" {
					require.Nil(t, row.CommitState)
					if lane.name != "ws" {
						for _, msg := range []*string{row.ErrorMessage, attempts[0].ErrorMessage} {
							require.NotNil(t, msg)
							require.JSONEq(t, `{"error":{"type":"error","message":"input too long"}}`, *msg)
						}
					}
				} else {
					require.Equal(t, &tc.commit, row.CommitState)
				}
				p.sched.FlushRules()
				require.Empty(t, testHealthSink.eventsFor(10))
				require.Len(t, tap.snapshot(), 1)
				require.Zero(t, q.GlobalInflight())
				ri, ok := p.sched.Runtime(10)
				require.True(t, ok)
				require.Zero(t, ri.Concurrency)
				rejects := fx.rejects(t)
				require.Len(t, rejects, 1)
				r := rejects[0]
				require.Equal(t, "context_length_exceeded", r["up_code"])
				require.Equal(t, float64(400), r["up_status"])
				require.Equal(t, message, r["up_message"])
				require.Equal(t, param, r["up_param"])
				require.Equal(t, float64(10), r["account_id"])
				require.Equal(t, "primary", r["quality_lane"])
				require.Equal(t, "openai-responses", r["route_format"])
				require.Equal(t, "input,model,stream", r["req_top_keys"])
			})
		}
	}
}

func TestStreamRejectGate(t *testing.T) {
	for _, first := range []string{"created", "delta"} {
		t.Run(first, func(t *testing.T) {
			resetUpstreamRejectGate()
			fx := newRejectWarnFixture(t)
			created := sseData("response.created", t6RespCreated)
			replies := []preDeliveryReply{{200, created + inbandCtxLenFrame}, {200, created + sseData("response.output_text.delta", respTermDelta) + inbandCtxLenFrame}}
			statuses := []int{400, 200}
			if first == "delta" {
				replies[0], replies[1] = replies[1], replies[0]
				statuses = []int{200, 400}
			}
			up, mock := newPreDeliveryUpstream(t, "/v1/responses", replies...)
			p := fx.attach(newTestProxyFormatLogs(t, up.URL, domain.FormatOpenAIResponses, &captureLogStore{}))
			for _, status := range statuses {
				resp, _ := postPreDelivery(t, p, siwcGuardPayload)
				require.Equal(t, status, resp.StatusCode)
				rejects := fx.rejects(t)
				require.Len(t, rejects, 1)
				require.Equal(t, "context_length_exceeded", rejects[0]["up_code"])
			}
			require.Equal(t, 2, mock.attempts())
		})
	}
}

func TestStreamRejectGateOwnership(t *testing.T) {
	resetUpstreamRejectGate()
	fx := newRejectWarnFixture(t)
	p := &Proxy{log: fx.logger}
	up, _ := newCodexWSScriptUpstream(t, inputStatusReject)
	f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportWS, 1, true)
	body, err := f.streamFailure(t, domain.CodexResponsesTransportWS)
	require.Equal(t, 400, statusOf(err))
	const key = "synthetic-static-key"
	short := strings.Repeat("界", 50) + key
	long := strings.Repeat("界", 190) + key
	marked := codexReadHTTPError(body, 400, fmt.Sprintf(`{"type":"error","error":{"code":%q,"type":%q,"param":%q,"message":%q}}`, short, short, short, long))
	observe := func(tpl int64, cause error) {
		p.observeUpstreamReject("id", domain.FormatOpenAIResponses, "", 10, tpl, key, api.AttemptLanePrimary, 400, []byte(siwcGuardPayload), nil, cause)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 16 {
		wg.Go(func() { <-start; observe(1, marked) })
	}
	close(start)
	wg.Wait()
	rejects := fx.rejects(t)
	require.Len(t, rejects, 1)
	for _, field := range []string{"up_code", "up_type", "up_param"} {
		require.Equal(t, strings.Repeat("界", 50)+"[redacted]", rejects[0][field])
	}
	require.Equal(t, strings.Repeat("界", 190)+"[redacted]", rejects[0]["up_message"])
	raw, _ := sdkbridge.ResponsesReadPayload(marked)
	clear(raw)
	observe(1, &sserelay.PayloadError{Code: short + "other suffix"})
	require.Len(t, fx.rejects(t), 1, "门键独立持有原码前 64 rune，跨来源仍限频")
	observe(2, &sserelay.PayloadError{Code: short})
	observe(1, &sserelay.PayloadError{Code: "context_length_exceeded"})
	observe(1, &sserelay.PayloadError{Type: "usage_limit_reached"})
	observe(1, &sserelay.PayloadError{Type: "usage_limit_reached"})
	rejects = fx.rejects(t)
	require.Len(t, rejects, 4)
	require.Empty(t, rejects[3]["up_code"])
	require.Empty(t, rejects[3]["up_message"])
}

func TestStreamRejectSourceBoundary(t *testing.T) {
	t.Run("no direct read evidence", func(t *testing.T) {
		resetUpstreamRejectGate()
		fx := newRejectWarnFixture(t)
		p := &Proxy{log: fx.logger}
		up, _ := newCodexWSScriptUpstream(t, inputStatusReject)
		f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportWS, 1, true)
		body, err := f.streamFailure(t, domain.CodexResponsesTransportWS)
		marked := sdkbridge.MarkWSReadError(body, err)
		raw, _ := sdkbridge.ResponsesReadPayload(marked)
		require.NotEmpty(t, raw)
		pe := &sserelay.PayloadError{Code: "context_length_exceeded", Message: "input too long"}
		for _, cause := range []error{io.ErrUnexpectedEOF, err, fmt.Errorf("old: %w", marked), fmt.Errorf("old: %w", pe),
			sdkbridge.NewEnvelopeError(400, inputStatusReject, marked), bpsTestRawError{body: inputStatusReject}, &streamTruncated{content: true}} {
			code, resp, handled, result := (streamFailure{Status: 400}).handled(cause)
			require.True(t, handled)
			require.Zero(t, code)
			require.Nil(t, resp)
			require.NoError(t, result)
			p.observeUpstreamReject("id", domain.FormatOpenAIResponses, "", 10, 1, "", api.AttemptLanePrimary, 400, []byte(siwcGuardPayload), nil, cause)
		}
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(errGatewayUpstreamTimeout)
		for _, failure := range []streamFailure{streamFailureOf(t.Context(), streamExitClientCancel, pe),
			streamFailureOf(t.Context(), streamExitWriteFailed, pe), streamFailureOf(ctx, streamExitWriteFailed, pe), {Status: 500}} {
			code, resp, handled, result := failure.handled(pe)
			require.True(t, handled)
			require.Zero(t, code)
			require.Nil(t, resp)
			require.NoError(t, result)
		}
		p.observeUpstreamReject("id", domain.FormatOpenAIResponses, "", 10, 1, "", api.AttemptLanePrimary, 400, nil, nil, marked)
		require.Empty(t, fx.rejects(t))
	})
	for _, tc := range []struct {
		name, script  string
		status, warns int
	}{
		{"chat uncommitted without body", inbandCtxLenFrame, 400, 0},
		{"chat 5xx", chatNormalFrame + chatServerErrFrame, 200, 0},
		{"chat 429", chatNormalFrame + preDeliveryRateLimitFrame, 200, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetUpstreamRejectGate()
			testHealthSink.reset()
			fx, store := newRejectWarnFixture(t), &captureLogStore{}
			up, mock := newInbandSSEUpstream(t, "/v1/chat/completions", "Authorization", "Bearer sk-upstream", tc.script)
			p := fx.attach(newInbandChatProxy(t, up.URL, 1, store))
			sink := &captureAttemptSink{}
			p.SetAttemptLogs(sink)
			w := postChatStream(t, p)
			require.Equal(t, tc.status, w.Code)
			require.Equal(t, 1, mock.attempts())
			rows := drainLogs(t, p, store)
			p.sched.FlushRules()
			rejects := fx.rejects(t)
			require.Len(t, rejects, tc.warns)
			if tc.warns != 0 {
				require.Equal(t, "rate_limit_exceeded", rejects[0]["up_code"])
				require.Equal(t, float64(429), rejects[0]["up_status"])
				require.Equal(t, "openai-chat", rejects[0]["format"])
				require.Empty(t, sink.snapshot())
				require.Len(t, rows, 2, "one usage row and one error row")
				require.Equal(t, domain.Err429, inbandErrRowDedup(t, rows).ErrorType)
				events := testHealthSink.eventsFor(1)
				require.Len(t, events, 1)
				require.Equal(t, rule.Kind429, events[0].kind)
				require.Zero(t, events[0].floor)
			}
		})
	}
	t.Run("converted WS", func(t *testing.T) {
		resetUpstreamRejectGate()
		fx := newRejectWarnFixture(t)
		up, mock := newCodexWSScriptUpstream(t, t6RespCreated, respTermDelta,
			`{"type":"error","status":400,"error":{"code":"context_length_exceeded","message":"bad input","param":"tools"},"metadata":"private-marker"}`)
		f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportWS, 2, true)
		f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
		w := postChatStream(t, fx.attach(f.Proxy))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), "private-marker")
		require.Len(t, mock.framesSnapshot(), 1)
		require.Empty(t, f.attempts.snapshot())
		us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		require.Len(t, us, 1)
		require.Len(t, es, 1)
		require.Equal(t, 400, es[0].StatusCode)
		rejects := fx.rejects(t)
		require.Len(t, rejects, 1)
		r := rejects[0]
		require.Equal(t, "openai-chat", r["format"])
		require.Equal(t, "openai-responses", r["route_format"])
		require.Contains(t, r["req_top_keys"], "input")
		require.NotContains(t, r["req_top_keys"], "messages")
		require.Equal(t, "tools", r["up_param"], "the converted envelope lost this field")
	})
}
