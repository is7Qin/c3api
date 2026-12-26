// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/sserelay"
)

const (
	inputReject       = `{"type":"error","error":{"code":"context_length_exceeded","message":"input too long","param":"private"}}`
	inputStatusReject = `{"type":"error","status":400,"error":{"code":"Context_Length_Exceeded","message":"input too long","param":"private"}}`
	inputFailed       = `{"type":"response.failed","response":{"id":"resp_failed","status":"failed","error":{"code":"context_length_exceeded","message":"input too long"}}}`
)

func requireInputErrorHTTP(t *testing.T, resp *http.Response, body string) {
	t.Helper()
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, "body=%s", body)
	require.Contains(t, resp.Header.Get("Content-Type"), "application/json")
	require.JSONEq(t, `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"input too long"}}`, body)
}

// 两个客户端各自只读其中一帧；同时钉住顺序、唯一终态及重建字段的闭集。
func requireInputErrorFrames(t *testing.T, body, code, message string) {
	t.Helper()
	frames := sseFrames(t, body)
	require.GreaterOrEqual(t, len(frames), 2, "body=%s", body)
	first, failed := frames[len(frames)-2], frames[len(frames)-1]
	require.Equal(t, code, first.Get("error.code").Str, "body=%s", body)
	require.Equal(t, 1, strings.Count(body, "event: error\n"))
	require.Equal(t, 1, countType(sseTopLevelTypes(body), "response.failed"))
	require.True(t, strings.HasSuffix(body, sseData("error", first.Raw)+sseData("response.failed", failed.Raw)), "body=%s", body)
	msg, err := json.Marshal(message)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf(`{"error":{"code":%q,"message":%s,"type":"invalid_request_error"},"type":"error"}`, code, msg), first.Raw)
	created := failed.Get("response.created_at").Int()
	require.Positive(t, created)
	require.JSONEq(t, fmt.Sprintf(`{"type":"response.failed","sequence_number":0,"response":{"id":"","object":"response","created_at":%d,"status":"failed","model":"","output":[],"error":{"code":%q,"message":%s}}}`, created, code, msg), failed.Raw)
}

func TestStaticFailureProjectionInput(t *testing.T) {
	raw := strings.Replace(inputStatusReject, "input too long", "invalid "+staticFirstKey, 1)
	delta, payload := sseData("response.output_text.delta", retryDelta), sseData("error", raw)
	for _, tc := range []struct {
		name       string
		reply      preDeliveryReply
		wantStatus int
	}{
		{"HTTP", preDeliveryReply{400, raw}, 400},
		{"payload", preDeliveryReply{200, payload}, 400},
		{"after_delta", preDeliveryReply{200, delta + payload}, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, up := newStaticFailureFixture(t, tc.reply)
			w := f.serve(contResponsesReq(retryRequest))
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Equal(t, 1, up.attempts())
			require.Len(t, es, 1)
			require.Equal(t, 400, es[0].StatusCode)
			f.sched.FlushRules()
			require.Empty(t, f.health.throttles())
			require.NotNil(t, es[0].ErrorMessage)
			require.Contains(t, *es[0].ErrorMessage, "invalid [redacted]")
			require.Equal(t, tc.wantStatus, w.Code)
			if tc.wantStatus == 200 {
				require.Len(t, us, 1)
				requireInputErrorFrames(t, w.Body.String(), "context_length_exceeded", "invalid [redacted]")
				return
			}
			require.Empty(t, us)
			if tc.reply.status == 400 {
				require.Equal(t, raw, w.Body.String(), "未提交的真实 HTTP 拒绝原样透传")
			} else {
				require.JSONEq(t, `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"invalid [redacted]"}}`, w.Body.String())
			}
		})
	}
}

func TestStaticFailureProjectionInputOnce(t *testing.T) {
	// The key overlaps the replacement itself. Both delivery paths must project it exactly once.
	const key = "redacted"
	payload := sseData("error", strings.Replace(inputStatusReject, "input too long", "invalid "+key, 1))
	up, script := newPreDeliveryUpstream(t, "/v1/responses", preDeliveryReply{200, payload},
		preDeliveryReply{200, sseData("response.output_text.delta", retryDelta) + payload})
	acc := contAcc(1, preDeliveryNativeTemplate(up.URL, 1), key, up.URL)
	p := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{acc}, nil)
	before := postResponsesStream(t, p)
	after := postResponsesStream(t, p)
	require.Equal(t, []string{"Bearer redacted", "Bearer redacted"}, script.authList())
	require.Equal(t, 200, after.Code)
	requireInputErrorFrames(t, after.Body.String(), "context_length_exceeded", "invalid [redacted]")
	require.Equal(t, 400, before.Code)
	require.JSONEq(t, `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"invalid [redacted]"}}`, before.Body.String())
}

func TestResponsesInputErrorWS(t *testing.T) {
	const limits = `{"type":"codex.rate_limits"}`
	for _, typ := range []credential.Type{credential.TypeCodexPAT, credential.TypeSIWC} {
		for _, tc := range []struct{ name, content, last string }{
			{"created", "", inputReject},
			{"created-status", "", inputStatusReject},
			{"limits", limits, inputReject},
			{"limits-status", limits, inputStatusReject},
			{"delta", respTermDelta, inputReject},
			{"delta-status", respTermDelta, inputStatusReject},
			{"flat", respTermDelta, `{"type":"error","code":"context_length_exceeded","message":"input too long"}`},
			{"flat-null-status", respTermDelta, `{"type":"error","status":400,"code":"context_length_exceeded","message":"input too long","error":{"code":null,"message":"ignored"}}`},
			{"flat-empty-status", "", `{"type":"error","status":400,"code":"context_length_exceeded","message":"input too long","error":{"code":"","message":"ignored"}}`},
			{"tools", respTermDelta, strings.Replace(capabilityWSReject, "param-only", "tools", 1)},
			{"blank", limits, strings.Replace(capabilityWSReject, "rejected", "  ", 1)},
			{"terminal-capability", "", strings.Replace(inputFailed, "context_length_exceeded", "subscription_sharing_unsupported_capability", 1)},
			{"terminal", "", inputFailed},
			{"EOF", respTermDelta, ""},
		} {
			t.Run(string(typ)+"/"+tc.name, func(t *testing.T) {
				testHealthSink.reset()
				script := []string{t6RespCreated}
				if tc.content != "" {
					script = append(script, tc.content)
				}
				if tc.last != "" {
					script = append(script, tc.last)
				}
				up, mock := newCodexWSScriptUpstream(t, script...)
				testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
				t.Cleanup(func() { testEgressRoundTripper = nil })
				ext := codexPATExt(10, "pat-10")
				if typ == credential.TypeSIWC {
					ext = siwcGuardExt(10, "at-siwc", "rt-siwc")
				}
				store := &captureLogStore{}
				p, _ := newTestCodexRespProxy(t, typ, map[int64]*domain.AccountExt{10: ext}, up.URL, nil, nil, store,
					withCodexResponsesTransport(domain.CodexResponsesTransportWS))
				errStore := &captureLogStore{}
				p.errlog = usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, FlushInterval: time.Hour}, errStore, nil)
				resetUpstreamRejectGate()
				fx := newRejectWarnFixture(t)
				resp, body := postPreDelivery(t, fx.attach(p), siwcGuardPayload)
				us, es := drainSurface(t, p, store, errStore)
				terminal := gjson.Get(tc.last, "type").Str == "response.failed"
				if terminal || tc.last == "" {
					require.Empty(t, fx.rejects(t), "正常交付的失败终态与纯断流不采样")
				}
				creates := mock.framesSnapshot()
				require.Len(t, creates, 1, "只算真实 create，不含预热")
				require.Equal(t, "response.create", gjson.Get(creates[0], "type").Str)
				p.sched.FlushRules()
				require.Empty(t, testHealthSink.eventsFor(10))
				if terminal {
					require.Equal(t, http.StatusOK, resp.StatusCode)
					require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
					require.Equal(t, []string{"response.created", "response.failed"}, sseTopLevelTypes(body))
					require.Contains(t, body, tc.last, "正常交付的终态不得重建或追加")
					require.Empty(t, es)
					require.Len(t, us, 1)
					require.Equal(t, domain.ErrNone, us[0].ErrorType)
					require.Zero(t, us[0].TotalTokens)
					return
				}
				require.Len(t, es, 1)
				row := es[0]
				if tc.content == "" {
					require.Empty(t, us)
					require.Equal(t, domain.Err4xx, row.ErrorType)
					require.Equal(t, http.StatusBadRequest, row.StatusCode)
					require.Nil(t, row.CommitState)
					requireInputErrorHTTP(t, resp, body)
					return
				}
				require.Equal(t, http.StatusOK, resp.StatusCode, "body=%s", body)
				require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
				require.Contains(t, body, tc.content)
				require.Len(t, us, 1)
				require.Same(t, row, us[0])
				requireCommitState(t, row, CommitSentAmbiguous)
				if tc.last == "" {
					require.Equal(t, domain.ErrNetwork, row.ErrorType)
					require.Zero(t, row.StatusCode)
					require.Equal(t, "upstream_error", frameOfType(t, sseFrames(t, body), "response.failed").Get("response.error.code").Str)
					return
				}
				require.Equal(t, domain.Err4xx, row.ErrorType)
				require.Equal(t, http.StatusBadRequest, row.StatusCode)
				require.Equal(t, []string{"response.created", gjson.Get(tc.content, "type").Str, "error", "response.failed"}, sseTopLevelTypes(body))
				switch tc.name {
				case "tools":
					requireInputErrorFrames(t, body, "subscription_sharing_unsupported_capability", "rejected")
					rejects := fx.rejects(t)
					require.Len(t, rejects, 1)
					require.Equal(t, "tools", rejects[0]["up_param"])
				case "blank":
					requireInputErrorFrames(t, body, "subscription_sharing_unsupported_capability", "")
				default:
					requireInputErrorFrames(t, body, "context_length_exceeded", "input too long")
				}
			})
		}
	}
}

// 同一份 JSON：WS 事件必须重建；HTTP 拒绝未提交原样透传，已提交只认 error.code。
func TestResponsesInputErrorOrigin(t *testing.T) {
	const raw = `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"Invalid_Prompt","message":"bad","param":"input"}}`
	const fatal = `{"type":"error","status":400,"error":{"type":"deactivated_workspace","code":"invalid_prompt","message":"disabled"}}`
	requireFatalFrames := func(t *testing.T, body string) {
		t.Helper()
		require.NotContains(t, body, "disabled")
		require.NotContains(t, body, "invalid_prompt")
		require.NotContains(t, body, "deactivated_workspace")
		require.Equal(t, 1, strings.Count(body, "event: error\n"))
		require.Equal(t, 1, countType(sseTopLevelTypes(body), "response.failed"))
		frames := sseFrames(t, body) // 只取合成的 data: 行，原始 WS 的 data: 无空格。
		require.Len(t, frames, 2)
		require.JSONEq(t, `{"error":{"type":"server_error","message":"upstream rejected request"}}`, frames[0].Raw)
		require.Equal(t, "upstream_error", frames[1].Get("response.error.code").Str)
		require.Equal(t, "upstream rejected request", frames[1].Get("response.error.message").Str)
	}
	t.Run("WS event", func(t *testing.T) {
		up, mock := newCodexWSScriptUpstream(t, raw)
		_, _, srv := wsFatalProxy(t, up.URL, &captureLogStore{})
		resp, body := postStreamResponses(t, srv)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		require.Len(t, mock.framesSnapshot(), 1)
		require.Equal(t, `{"error":{"code":"invalid_prompt","message":"bad","type":"invalid_request_error"}}`+"\n", string(body))
	})
	for _, tc := range []struct {
		name, body string
		status     int
		heartbeat  bool
	}{
		{"before commit", raw, 400, false},
		{"after heartbeat", raw, 400, true},
		{"flat only", `{"type":"error","code":"invalid_prompt","message":"outer"}`, 400, true},
		{"nested event only", inputFailed, 400, true},
		{"unknown", `{"error":{"code":"unknown","message":"bad"}}`, 400, true},
		{"other status", raw, 422, true},
		{"fatal", fatal, 400, true},
	} {
		t.Run("lazy HTTP fallback/"+tc.name, func(t *testing.T) {
			ws, mock := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
			heartbeat := make(chan struct{})
			var posts atomic.Int32
			mux := http.NewServeMux()
			mux.Handle("GET /", ws.Config.Handler)
			mux.HandleFunc("POST /backend-api/codex/responses", func(w http.ResponseWriter, r *http.Request) {
				posts.Add(1)
				_ = readFakeUpstreamBody(r)
				if tc.heartbeat {
					select {
					case <-heartbeat:
					case <-r.Context().Done():
						return
					case <-time.After(5 * time.Second):
						t.Error("no downstream heartbeat")
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			up := httptest.NewServer(mux)
			defer up.Close()
			p, failures := newWSErrProxy(t, up.URL, map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10")}, &captureLogStore{})
			resetUpstreamRejectGate()
			fx := newRejectWarnFixture(t)
			fx.attach(p)
			if tc.heartbeat {
				p.cfg.StreamKeepaliveInterval = 10 * time.Millisecond
			}
			srv := httptest.NewServer(AIRouter(p))
			defer srv.Close()
			resp := postResponses(t, srv, siwcGuardPayload)
			defer resp.Body.Close()
			reader := bufio.NewReader(resp.Body)
			if tc.heartbeat {
				line, err := reader.ReadString('\n')
				require.NoError(t, err)
				require.Equal(t, ": keepalive\n", line)
				close(heartbeat) // 客户端已读到心跳，才允许回退 POST 返回 HTTP 拒绝。
			}
			data, err := io.ReadAll(reader)
			require.NoError(t, err)
			creates := mock.framesSnapshot()
			require.Len(t, creates, 1, "首个业务 create，不含预热")
			require.Equal(t, "response.create", gjson.Get(creates[0], "type").Str)
			require.Equal(t, int32(1), posts.Load())
			if !tc.heartbeat {
				require.Equal(t, http.StatusBadRequest, resp.StatusCode)
				require.Equal(t, raw, string(data))
				return
			}
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
			rejects := fx.rejects(t)
			if tc.body == fatal {
				require.Empty(t, rejects)
			} else {
				require.Len(t, rejects, 1)
				require.EqualValues(t, tc.status, rejects[0]["up_status"])
				if tc.body == raw {
					require.Equal(t, "Invalid_Prompt", rejects[0]["up_code"])
					require.Equal(t, "input", rejects[0]["up_param"])
					require.Equal(t, "bad", rejects[0]["up_message"])
				} else if tc.body == inputFailed || tc.name == "flat only" {
					require.Empty(t, rejects[0]["up_code"])
					require.Empty(t, rejects[0]["up_message"], "HTTP 回退不读事件字段，也不回落整帧")
				}
			}
			if tc.body == raw && tc.status == 400 {
				requireInputErrorFrames(t, string(data), "invalid_prompt", "bad")
				return
			}
			if tc.body == fatal {
				calls, _, reason := failures.snapshot()
				require.Equal(t, 1, calls)
				require.Contains(t, reason, "deactivated_workspace")
				requireFatalFrames(t, string(data))
				return
			}
			frames := sseFrames(t, string(data))
			require.Len(t, frames, 2)
			require.False(t, frames[0].Get("error.code").Exists())
			require.Equal(t, "upstream_error", frames[1].Get("response.error.code").Str)
		})
	}
	t.Run("fatal with input code", func(t *testing.T) {
		err := sniffCodexWSDeath([]byte(fatal))
		require.Error(t, err)
		require.Empty(t, responsesInputError(err, []byte(fatal), 400, true, ""))
	})
	t.Run("unrelated read error", func(t *testing.T) {
		err := &fakeEnvelope{status: 400, body: raw}
		require.Empty(t, responsesInputError(err, nil, 400, true, ""))
	})
	t.Run("BPS HTTP", func(t *testing.T) {
		st := attemptState{format: domain.FormatOpenAIResponses, routeFormat: domain.FormatOpenAIResponses, stream: true}
		w := httptest.NewRecorder()
		code, body, handled, err := (&Proxy{}).bpsHTTPError(t.Context(), w, "req", 1, time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
			&api.Selection{AccountID: 1}, "gpt-4o", bpsTestRawError{body: raw}, nil)
		require.False(t, handled)
		require.Equal(t, http.StatusBadRequest, code)
		(&httpSink{}).writeUpstreamRejection(w, st, 400, body, code, err, "")
		require.Equal(t, raw, w.Body.String())
	})
	t.Run("fatal after delta", func(t *testing.T) {
		testHealthSink.reset()
		up, _ := newCodexWSScriptUpstream(t, codexWSContentDeltaFrame, fatal)
		_, failures, srv := wsFatalProxy(t, up.URL, &captureLogStore{})
		resp, body := postStreamResponses(t, srv)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		calls, account, reason := failures.snapshot()
		require.Equal(t, 1, calls)
		require.Equal(t, int64(10), account)
		require.Contains(t, reason, "deactivated_workspace")
		require.Equal(t, []string{"response.output_text.delta", "", "response.failed"}, sseTopLevelTypes(string(body)))
		requireFatalFrames(t, string(body))
	})
	t.Run("fatal after prior heartbeat", func(t *testing.T) {
		up, u := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
			preDeliveryReply{status: 200, body: preDeliveryPreludeScript},
			preDeliveryReply{status: 400, body: fatal})
		p, _ := preDeliveryCodexProxy(t, up.URL, &captureLogStore{})
		resp, body := postPreDelivery(t, p, siwcGuardPayload)
		require.Equal(t, 2, u.attempts())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
		require.Contains(t, body, ": keepalive")
		requireFatalFrames(t, body)
	})
}

func TestResponsesInputErrorProjection(t *testing.T) {
	for _, code := range []string{"context_length_exceeded", "invalid_prompt", "content_policy_violation", "cyber_policy", "bio_policy", "misalignment_policy_violation", "invalid_audio_format"} {
		t.Run(code, func(t *testing.T) {
			const prefix = "bad \"input\"\n"
			payload := &sserelay.PayloadError{Code: strings.ToUpper(code), Message: prefix + strings.Repeat("界", 501)}
			raw := payload.RawJSON()
			require.False(t, gjson.Get(raw, "error.code").Exists())
			cause := fmt.Errorf("relay: %w", payload)
			got := responsesInputError(cause, []byte(raw), 400, false, "")
			want := prefix + strings.Repeat("界", 500-len(prefix))
			require.Equal(t, clientStreamError{code: code, message: want}, got)
			requireInputErrorFrames(t, string(buildErrorFrame(domain.FormatOpenAIResponses, got, true)), code, want)

			w := httptest.NewRecorder()
			st := attemptState{format: domain.FormatOpenAIResponses, routeFormat: domain.FormatOpenAIResponses, stream: true}
			status := upstreamStatusOf(cause)
			(&httpSink{}).writeUpstreamRejection(w, st, status, []byte(raw), status, cause, "")
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.Contains(t, w.Header().Get("Content-Type"), "application/json")
			require.JSONEq(t, fmt.Sprintf(`{"error":{"type":"invalid_request_error","code":%q,"message":%q}}`, code, want), w.Body.String())
		})
	}
	// 用真实 WS 读体保留事件来源，下方各行独立检验错误字段投影。
	up, _ := newCodexWSScriptUpstream(t, inputStatusReject)
	f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportWS, 1, true)
	body, err := f.streamFailure(t, domain.CodexResponsesTransportWS)
	require.NotNil(t, body)
	require.Equal(t, 400, statusOf(err))
	for _, tc := range []struct {
		name, raw string
		status    int
		want      clientStreamError
	}{
		{"nested", `{"type":"error","code":"invalid_prompt","message":"outer","error":{"code":"Bio_Policy","message":"inner"}}`, 400, clientStreamError{code: "bio_policy", message: "inner"}},
		{"duplicate parent", `{"type":"error","error":{"code":"invalid_prompt"},"error":{"message":"other-object"}}`, 400, clientStreamError{code: "invalid_prompt"}},
		{"escaped scalar", `{"type":"error","e\u0072ror":{"code":"invalid_\u0070rompt","message":"same\u0020object"}}`, 400, clientStreamError{code: "invalid_prompt", message: "same object"}},
		{"failed", inputFailed, 400, clientStreamError{code: "context_length_exceeded", message: "input too long"}},
		{"object message", `{"type":"error","error":{"code":"invalid_prompt","message":{"private":true}}}`, 400, clientStreamError{code: "invalid_prompt"}},
		{"flat", `{"type":"error","code":"invalid_prompt","message":"outer","error":{"message":"inner"}}`, 400, clientStreamError{code: "invalid_prompt", message: "outer"}},
		{"null nested", `{"type":"error","status":400,"code":"invalid_prompt","message":"outer","error":{"code":null,"message":"inner"}}`, 400, clientStreamError{code: "invalid_prompt", message: "outer"}},
		{"empty nested", `{"type":"error","status":400,"code":"invalid_prompt","message":"outer","error":{"code":"","message":"inner"}}`, 400, clientStreamError{code: "invalid_prompt", message: "outer"}},
		{"unknown nested", `{"type":"error","code":"invalid_prompt","error":{"code":"unknown"}}`, 400, clientStreamError{}},
		{"non-string nested", `{"type":"error","code":"invalid_prompt","error":{"code":17}}`, 400, clientStreamError{}},
		{"empty", `{"type":"error","error":{"code":"invalid_prompt","message":""}}`, 400, clientStreamError{code: "invalid_prompt"}},
		{"blank", `{"type":"error","code":"invalid_prompt","message":" \t "}`, 400, clientStreamError{code: "invalid_prompt"}},
		{"unknown", `{"type":"error","code":"unknown"}`, 400, clientStreamError{}},
		{"number", `{"type":"error","error":{"code":17}}`, 400, clientStreamError{}},
		{"type only", `{"type":"error","error":{"type":"invalid_prompt"}}`, 400, clientStreamError{}},
		{"detail", `{"type":"error","detail":{"code":"invalid_prompt"},"message":"invalid_prompt"}`, 400, clientStreamError{}},
		{"unrelated flat", `{"type":"response.metadata","code":"invalid_prompt"}`, 400, clientStreamError{}},
		{"quota", `{"type":"error","code":"rate_limit_exceeded"}`, 400, clientStreamError{}},
		{"429", inputStatusReject, 429, clientStreamError{}},
		{"unrelated status", inputStatusReject, 403, clientStreamError{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marked := codexReadHTTPError(body, tc.status, tc.raw)
			projected := codexResponsesError(t.Context(), marked, codexReadSource(marked))
			require.ErrorIs(t, projected, marked)
			require.Equal(t, tc.want, responsesInputError(projected, nil, tc.status, true, ""))
			cause := fmt.Errorf("wrapped: %w", projected)
			got := responsesInputError(cause, nil, tc.status, true, "")
			require.Equal(t, tc.want, got)
			if got.code != "" {
				requireInputErrorFrames(t, string(buildErrorFrame(domain.FormatOpenAIResponses, got, true)), tc.want.code, tc.want.message)
			}
		})
	}
	t.Run("converted Responses after commit", func(t *testing.T) {
		w := httptest.NewRecorder()
		out := sserelay.NewOutput(w, 0, sserelay.OutputOptions{Ctx: t.Context()})
		defer out.Release()
		require.NoError(t, out.Commit())
		pe := &sserelay.PayloadError{Code: "invalid_prompt", Message: "bad"}
		writeConvertedStreamError(out, nil, domain.FormatOpenAIResponses, pe, streamFailure{Status: 400}, false)
		frames := sseFrames(t, w.Body.String())
		require.Len(t, frames, 2)
		require.JSONEq(t, `{"error":{"type":"server_error","message":"bad"}}`, frames[0].Raw)
		require.Equal(t, "upstream_error", frames[1].Get("response.error.code").Str)
	})
	// 非直连 / 非流式 / 仅规则改为 400，均不得提升为已知输入错误。
	for _, tc := range []struct {
		format, route domain.RequestFormat
		stream        bool
		upstream      int
	}{
		{domain.FormatOpenAIChat, domain.FormatOpenAIResponses, true, 400},
		{domain.FormatOpenAIResponses, domain.FormatOpenAIChat, true, 400},
		{domain.FormatOpenAIResponses, domain.FormatOpenAIResponses, false, 400},
		{domain.FormatOpenAIResponses, domain.FormatOpenAIResponses, true, 422},
	} {
		w := httptest.NewRecorder()
		st := attemptState{format: tc.format, routeFormat: tc.route, stream: tc.stream}
		pe := &sserelay.PayloadError{Code: "invalid_prompt", Message: "bad"}
		(&httpSink{}).writeUpstreamRejection(w, st, 400, []byte(pe.RawJSON()), tc.upstream, pe, "")
		require.Equal(t, `{"error":{"message":"bad"}}`, w.Body.String())
	}
}

func TestResponsesInputErrorSIWCGuard(t *testing.T) {
	for _, tc := range []struct{ name, failed string }{
		{"nested", inputFailed},
		{"capability", `{"type":"response.failed","response":{"id":"id-only","error":{"code":"Subscription_Sharing_Unsupported_Capability","message":"rejected","param":"tools"}}}`},
		{"top", `{"type":"response.failed","error":{"code":"Context_Length_Exceeded","message":"input too long","param":"private"}}`},
		{"conflict", `{"type":"response.failed","error":{"code":"context_length_exceeded","message":"input too long"},"response":{"error":{"code":"bio_policy","message":"ignored"}}}`},
		{"same code", `{"type":"response.failed","error":{"code":"context_length_exceeded","message":"input too long"},"response":{"error":{"code":"context_length_exceeded","message":"ignored"}}}`},
		{"top message only", `{"type":"response.failed","error":{"message":"ignored"},"response":{"error":{"code":"context_length_exceeded","message":"input too long"}}}`},
		{"guard type", `{"type":"response.failed","error":{"type":"context_length_exceeded","message":"input too long"},"response":{"error":{"code":"bio_policy","message":"ignored"}}}`},
		{"guard detail", `{"type":"response.failed","detail":{"code":"context_length_exceeded","message":"input too long"},"response":{"error":{"code":"bio_policy","message":"ignored"}}}`},
	} {
		for _, face := range []string{"HTTP", "SSE"} {
			t.Run(tc.name+"/"+face, func(t *testing.T) {
				failed := sseData("response.created", t6RespCreated) + sseData("response.failed", tc.failed)
				scripts := []string{failed}
				if face == "SSE" {
					scripts = []string{preDeliveryPreludeScript, failed} // 前跳心跳已提交。
				}
				up, mock := newCodexRawSSESequenceUpstream(t, scripts...)
				testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
				t.Cleanup(func() { testEgressRoundTripper = nil })
				p, _ := newTestCodexRespProxy(t, credential.TypeSIWC, map[int64]*domain.AccountExt{
					10: siwcGuardExt(10, "at-10", "rt-10"), 11: siwcGuardExt(11, "at-11", "rt-11"),
				}, up.URL, nil, nil, &captureLogStore{})
				resp, body := postPreDelivery(t, p, siwcGuardPayload)
				require.Equal(t, len(scripts), mock.callsN())
				if tc.name == "capability" {
					require.NotContains(t, body, "id-only")
					if face == "HTTP" {
						require.Equal(t, 400, resp.StatusCode)
						require.JSONEq(t, `{"error":{"type":"invalid_request_error","code":"subscription_sharing_unsupported_capability","message":"rejected"}}`, body)
					} else {
						require.Equal(t, 200, resp.StatusCode)
						require.Contains(t, body, ": keepalive")
						requireInputErrorFrames(t, body, "subscription_sharing_unsupported_capability", "rejected")
					}
					return
				}
				if face == "HTTP" {
					requireInputErrorHTTP(t, resp, body)
					return
				}
				require.Equal(t, http.StatusOK, resp.StatusCode)
				require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
				require.Contains(t, body, ": keepalive")
				require.Equal(t, []string{"error", "response.failed"}, sseTopLevelTypes(body))
				requireInputErrorFrames(t, body, "context_length_exceeded", "input too long")
			})
		}
	}
}

func TestResponsesInputErrorRulePrecedence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		then   domain.RuleThen
		status int
		want   string
	}{
		{"custom", domain.RuleThen{CustomMessage: new("custom rejection")}, 400, `{"error":{"type":"upstream_error","message":"custom rejection"}}`},
		{"status", domain.RuleThen{ResponseCode: new(422)}, 422, `{"error":{"type":"error","message":"input too long"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, _ := newPreDeliveryUpstream(t, "/v1/responses", preDeliveryReply{status: 200, body: sseData("error", inputReject)})
			p := newTestProxyRules(t, up.URL, domain.FormatOpenAIResponses, domain.Rule{
				Name: "input", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: new(400)}, Then: tc.then,
			})
			resp, body := postPreDelivery(t, p, siwcGuardPayload)
			require.Equal(t, tc.status, resp.StatusCode)
			require.JSONEq(t, tc.want, body)
		})
	}
}
