// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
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
	require.JSONEq(t, fmt.Sprintf(`{"type":"error","error":{"type":"invalid_request_error","code":%q,"message":%s}}`, code, msg), first.Raw)
	created := failed.Get("response.created_at").Int()
	require.Positive(t, created)
	require.JSONEq(t, fmt.Sprintf(`{"type":"response.failed","sequence_number":0,"response":{"id":"","object":"response","created_at":%d,"status":"failed","model":"","output":[],"error":{"code":%q,"message":%s}}}`, created, code, msg), failed.Raw)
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
				resp, body := postPreDelivery(t, p, siwcGuardPayload)
				creates := mock.framesSnapshot()
				require.Len(t, creates, 1, "只算真实 create，不含预热")
				require.Equal(t, "response.create", gjson.Get(creates[0], "type").Str)
				p.sched.FlushRules()
				require.Empty(t, testHealthSink.eventsFor(10))
				if tc.last == inputFailed {
					require.Equal(t, http.StatusOK, resp.StatusCode)
					require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
					require.Equal(t, []string{"response.created", "response.failed"}, sseTopLevelTypes(body))
					require.Contains(t, body, inputFailed, "正常交付的终态不得重建或追加")
					rows := preDeliveryCodexRows(t, p, store, 1)
					require.Equal(t, logTracks{usage: 1}, trackRows(rows))
					require.Zero(t, rows[0].TotalTokens)
					return
				}
				if tc.content == "" {
					row := inbandErrRow(t, preDeliveryCodexRows(t, p, store, 1))
					require.Equal(t, domain.Err4xx, row.ErrorType)
					require.Equal(t, http.StatusBadRequest, row.StatusCode)
					require.Nil(t, row.CommitState)
					requireInputErrorHTTP(t, resp, body)
					return
				}
				require.Equal(t, http.StatusOK, resp.StatusCode, "body=%s", body)
				require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
				require.Contains(t, body, tc.content)
				row := inbandErrRowDedup(t, preDeliveryCodexRows(t, p, store, 2))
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
				requireInputErrorFrames(t, body, "context_length_exceeded", "input too long")
			})
		}
	}
}

// 旧 pin 的 WS body 尚无该可选方法；真实回退的标记契约由 SDK 测试覆盖。
type httpFallbackBody struct{ io.ReadCloser }

func (httpFallbackBody) HTTPFallback() bool { return true }

// 同一份 JSON：WS 事件必须重建，HTTP 错误信封必须原样透传（含 param、原始大小写）。
func TestResponsesInputErrorOrigin(t *testing.T) {
	const raw = `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"Invalid_Prompt","message":"bad","param":"input"}}`
	t.Run("WS event", func(t *testing.T) {
		up, mock := newCodexWSScriptUpstream(t, raw)
		_, _, srv := wsFatalProxy(t, up.URL, &captureLogStore{})
		resp, body := postStreamResponses(t, srv)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		require.Len(t, mock.framesSnapshot(), 1)
		require.JSONEq(t, `{"error":{"type":"invalid_request_error","code":"invalid_prompt","message":"bad"}}`, string(body))
	})
	st := attemptState{format: domain.FormatOpenAIResponses, routeFormat: domain.FormatOpenAIResponses, stream: true}
	t.Run("lazy HTTP fallback", func(t *testing.T) {
		err := codexReadHTTPError(httpFallbackBody{http.NoBody}, 400, raw)
		require.Equal(t, http.StatusBadRequest, upstreamStatusOf(err))
		w := httptest.NewRecorder()
		(&httpSink{}).writeUpstreamRejection(w, st, 400, upstreamBody(err), 400, err)
		require.Equal(t, raw, w.Body.String())
	})
	t.Run("BPS HTTP", func(t *testing.T) {
		w := httptest.NewRecorder()
		code, body, handled, err := (&Proxy{}).bpsHTTPError(t.Context(), w, "req", 1, time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
			&api.Selection{AccountID: 1}, "gpt-4o", bpsTestRawError{body: raw}, nil)
		require.False(t, handled)
		require.Equal(t, http.StatusBadRequest, code)
		(&httpSink{}).writeUpstreamRejection(w, st, 400, body, code, err)
		require.Equal(t, raw, w.Body.String())
	})
	t.Run("fatal after delta", func(t *testing.T) {
		testHealthSink.reset()
		up, _ := newCodexWSScriptUpstream(t, codexWSContentDeltaFrame, `{"type":"error","status":400,"error":{"type":"deactivated_workspace","code":"invalid_prompt","message":"disabled"}}`)
		_, failures, srv := wsFatalProxy(t, up.URL, &captureLogStore{})
		resp, body := postStreamResponses(t, srv)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		calls, account, reason := failures.snapshot()
		require.Equal(t, 1, calls)
		require.Equal(t, int64(10), account)
		require.Contains(t, reason, "deactivated_workspace")
		require.NotContains(t, string(body), "invalid_prompt")
		require.Equal(t, []string{"response.output_text.delta", "", "response.failed"}, sseTopLevelTypes(string(body)))
		frames := sseFrames(t, string(body)) // 网关合成的 data: 行，原始 WS 的 data: 无空格。
		require.Len(t, frames, 2)
		require.JSONEq(t, `{"error":{"type":"server_error","message":"disabled"}}`, frames[0].Raw)
		require.Equal(t, "upstream_error", frames[1].Get("response.error.code").Str)
	})
}

func TestResponsesInputErrorProjection(t *testing.T) {
	for _, code := range []string{"context_length_exceeded", "invalid_prompt", "content_policy_violation", "cyber_policy", "bio_policy", "misalignment_policy_violation"} {
		t.Run(code, func(t *testing.T) {
			const prefix = "bad \"input\"\n"
			payload := &sserelay.PayloadError{Code: strings.ToUpper(code), Message: prefix + strings.Repeat("界", 501)}
			raw := payload.RawJSON()
			require.False(t, gjson.Get(raw, "error.code").Exists())
			got := responsesInputError(fmt.Errorf("relay: %w", payload), []byte(raw), 400, false)
			want := prefix + strings.Repeat("界", 500-len(prefix))
			require.Equal(t, clientStreamError{code: code, message: want}, got)
			requireInputErrorFrames(t, string(buildErrorFrame(domain.FormatOpenAIResponses, got, true)), code, want)
		})
	}
	for _, tc := range []struct {
		name, raw string
		status    int
		want      clientStreamError
	}{
		{"nested", `{"type":"error","code":"invalid_prompt","message":"outer","error":{"code":"Bio_Policy","message":"inner"}}`, 400, clientStreamError{code: "bio_policy", message: "inner"}},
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
			cause := fmt.Errorf("wrapped: %w", codexReadHTTPError(http.NoBody, tc.status, tc.raw))
			got := responsesInputError(cause, nil, tc.status, true)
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
		(&httpSink{}).writeUpstreamRejection(w, st, 400, []byte(pe.RawJSON()), tc.upstream, pe)
		require.Equal(t, `{"error":{"message":"bad"}}`, w.Body.String())
	}
}

func TestResponsesInputErrorSIWCGuard(t *testing.T) {
	up, mock := newCodexRawSSESequenceUpstream(t, sseData("response.created", t6RespCreated)+sseData("response.failed", inputFailed))
	testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
	t.Cleanup(func() { testEgressRoundTripper = nil })
	p, _ := newTestCodexRespProxy(t, credential.TypeSIWC, map[int64]*domain.AccountExt{10: siwcGuardExt(10, "at", "rt")},
		up.URL, nil, nil, &captureLogStore{})
	resp, body := postPreDelivery(t, p, siwcGuardPayload)
	require.Equal(t, 1, mock.callsN())
	requireInputErrorHTTP(t, resp, body)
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
