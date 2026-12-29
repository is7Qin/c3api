// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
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

func rejectionSSE(t *testing.T, frames string, rules ...domain.Rule) (*retryFixture, *int) {
	t.Helper()
	posts := 0
	f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		posts++
		_ = r.Body.Close()
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, ContentLength: -1,
			Body: io.NopCloser(iotest.DataErrReader(strings.NewReader(frames)))}, nil
	}), domain.CodexResponsesTransportHTTP, 2, true, rules...)
	return f, &posts
}

func TestReasoningRejectionHandoff(t *testing.T) {
	event := sseData("error", reasoningRejection)
	for _, tc := range []struct {
		name, raw string
		status    int
		want      bool
	}{
		{"post", reasoningRejection, 400, true},
		{"aggregate", event, 200, true},
		{"guard", event, 200, true},
		{"event", event, 200, true},
		{"ws-read", `{"type":"error","status":400,` + reasoningRejection[1:], 0, true},
		{"ws-event", `{"type":"response.failed",` + reasoningHydration[1:], 0, true},
		{"lazy-post", reasoningRejection, 400, true},
		{"lazy-event", event, 200, true},
		{"converted", sseData("response.failed", reasoningHydration), 200, true},
		{"held", sseData("", t6RespCreated) + event, 200, false},
		{"dropped", sseData("", "[DONE]") + event, 200, false},
		{"dropped-veto", sseData("error", retryTurn) + event, 200, false},
		{"post-hint", reasoningRejection, 400, false},
		{"deadline", reasoningRejection, 400, false},
		{"cancel", reasoningRejection, 400, false},
		{"prior-commit", event, 200, false},
		{"prior-commit-post", reasoningRejection, 400, false},
		{"heartbeat", ": ping\n\n" + event, 200, false},
		{"post-veto", `{"output":[{}],` + reasoningRejection[1:], 400, false},
		{"code-only", sseData("", rejectionErr), 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := domain.CodexResponsesTransportHTTP
			var local http.RoundTripper
			if tc.status == 0 {
				up, _ := newCodexWSScriptUpstream(t, tc.raw)
				transport, local = domain.CodexResponsesTransportWS, newFirstFrameGuardTransport(t, up.URL)
			} else if strings.HasPrefix(tc.name, "lazy-") {
				up, _ := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
				transport, local = domain.CodexResponsesTransportWS, newFirstFrameGuardTransport(t, up.URL)
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost && local != nil {
					return local.RoundTrip(r)
				}
				_ = r.Body.Close()
				h := http.Header{}
				switch tc.name {
				case "post-hint":
					h.Set("Retry-After", "12")
				case "deadline":
					cancel(errGatewayUpstreamTimeout)
				case "cancel":
					cancel(nil)
				}
				return &http.Response{Request: r, StatusCode: tc.status, Header: h, Body: io.NopCloser(strings.NewReader(tc.raw))}, nil
			}), transport, 1, true)
			f.cfg.FailoverAttempts = 1
			if tc.name == "guard" {
				f.useSIWC(t)
			}
			sel, _ := f.hold(t, domain.FormatOpenAIResponses)
			stream := tc.name != "aggregate"
			body := []byte(strings.Replace(rejectionLanes(stream)[0].body, "rs_history", "rs_private-marker", 1))
			w, r := httptest.NewRecorder(), contResponsesReq(string(body))
			var code int
			var rb []byte
			var handled bool
			var err error
			if tc.name == "cancel" {
				r = r.WithContext(ctx)
			}
			var owner dispatchScope
			defer owner.write.release()
			if tc.name == "converted" || strings.HasPrefix(tc.name, "dropped") {
				code, rb, handled, err = f.callConvertedCodexResponses(ctx, w, r, "handoff", 10, time.Now(), sel, body, stream, domain.ProtocolConvertChatToResp)
			} else {
				delivery := responseDelivery{scope: &owner, committed: strings.HasPrefix(tc.name, "prior-commit")}
				code, rb, handled, err = f.callCodexResponses(ctx, w, r, "handoff", 10, time.Now(), sel, body, stream, delivery)
			}
			if tc.name == "cancel" {
				require.True(t, errors.Is(err, context.Canceled) && code == 0 && rb == nil)
				return
			}
			if tc.name == "heartbeat" {
				require.True(t, handled && code == 400 && rb == nil)
				require.Equal(t, &sserelay.PayloadError{Code: rejectionCode, Message: "upstream rejected request"}, err)
				require.Equal(t, 200, w.Code)
				require.False(t, strings.Contains(w.Body.String(), "private-marker"))
				return
			}
			require.False(t, handled)
			require.Equal(t, 400, code)
			correction := currentCorrection(err)
			cause, facts := unwrapRecoveryEvidence(err)
			if owner.handoff != nil {
				require.Equal(t, routeUncommitted, owner.handoff.stream.route)
				require.False(t, correction.Available(), "no correction from a read error chain")
				correction, facts = owner.handoff.stream.correction, owner.handoff.stream.evidence
			}
			require.Equal(t, tc.want, correction.Available())
			if tc.want {
				revised, changed := correction.Apply(body)
				require.True(t, changed && !gjson.GetBytes(revised, "input.0.encrypted_content").Exists())
			}
			require.False(t, facts.unsent)
			require.Equal(t, tc.name == "post-hint", !facts.notBefore.IsZero())
			require.Equal(t, tc.name == "dropped-veto", facts.veto)
			if tc.name == "deadline" {
				require.True(t, errors.Is(cause, errGatewayUpstreamTimeout))
				cause = errors.Unwrap(cause)
			}
			_, projected := cause.(*codexInputRejection)
			require.True(t, projected && errors.Unwrap(cause) == nil, "raw upstream errors cannot cross the handoff")
			require.False(t, strings.Contains(string(rb), "private-marker"))
		})
	}
}

func TestReasoningRejectionBorrowedHandoff(t *testing.T) {
	// Even a genuine previous handoff returned directly by an HTTP body is
	// just a read error here. Only its safe diagnostic may reach the owner.
	var prior error
	for _, status := range []int{400, 200} {
		f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			_ = r.Body.Close()
			var src io.Reader = strings.NewReader(reasoningRejection)
			if prior != nil {
				src = iotest.ErrReader(prior)
			}
			return &http.Response{Request: r, StatusCode: status, Header: http.Header{}, Body: io.NopCloser(src)}, nil
		}), domain.CodexResponsesTransportHTTP, 1, true)
		f.cfg.FailoverAttempts = 1
		sel, _ := f.hold(t, domain.FormatOpenAIResponses)
		code, _, handled, err := f.callCodexResponses(t.Context(), httptest.NewRecorder(), contResponsesReq(retryRequest), "read", 10, time.Now(), sel, []byte(retryRequest), true, responseDelivery{})
		require.True(t, !handled && code == 400)
		outer, ok := err.(*attemptRetryFailure)
		require.Equal(t, prior == nil, ok && outer.correction.Available())
		cause, _ := unwrapRecoveryEvidence(err)
		_, stale := cause.(*attemptRetryFailure)
		require.False(t, stale)
		prior = err
	}
}

func TestCodexResponsesRejectionFraming(t *testing.T) {
	const obj = `{"error":{"code":"invalid_encrypted_content"}}`
	for _, tc := range []struct {
		name, frames  string
		status, posts int
	}{
		{"named only", sseData("error", obj), 400, 1},
		{"failed name only", sseData("response.failed", obj), 400, 1},
		{"multiline", "event: error\r\ndata: {\r\n: comment\r\ndata: \"error\":{\"code\":\"invalid_encrypted_content\"}}\r\n\r\n", 400, 1},
		{"escaped key", sseData("", strings.Replace(rejectionFailed, `"type"`, `"ty\u0070e"`, 1)), 400, 1},
		{"escaped value", sseData("", strings.Replace(rejectionFailed, `response.failed`, `response.fa\u0069led`, 1)), 400, 1},
		{"escaped both", sseData("", `{"ty\u0070e":"er\u0072or","error":{"code":"invalid_encrypted_content"}}`), 400, 1},
		{"large", sseData("", strings.Replace(rejectionErr, "rejected", strings.Repeat("private-marker", 512), 1)), 400, 1},
		{"held created", sseData("", t6RespCreated) + sseData("", rejectionFailed), 400, 1},
		{"truncated", strings.TrimSuffix(sseData("", rejectionFailed), "\n"), 502, 2},
		{"truncated name", strings.TrimSpace(sseData("error", obj)), 502, 2},
		{"partial JSON", sseData("error", strings.TrimSuffix(obj, "}")), 502, 2},
		{"conflicting event", sseData("error", rejectionFailed), 502, 2},
		{"reset", sseData("response.created", t6RespCreated) + sseData("", obj), 502, 2},
		{"wrong status", sseData("", strings.Replace(rejectionFailed, `"failed"`, `"completed"`, 1)), 200, 1},
		{"ordinary failed", sseData("", inputFailed), 200, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, sends := rejectionSSE(t, tc.frames)
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, tc.status, w.Code)
			require.Equal(t, tc.posts, *sends)
			switch tc.status {
			case 400:
				row := f.drain(t, 1, 400)
				require.True(t, row.ErrorMessage != nil && !strings.Contains(*row.ErrorMessage, "private-marker"))
				require.Equal(t, rejectionCode, gjson.GetBytes(w.Body.Bytes(), "error.code").Str)
				require.False(t, strings.Contains(w.Body.String(), "private-marker") || strings.Contains(w.Body.String(), "resp_t6"))
			case 502:
				f.drain(t, 2, 0)
			case 200:
				f.drain(t, 0, 200)
				require.True(t, w.Body.String() == tc.frames)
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

func TestCodexResponsesRejectionDelivery(t *testing.T) {
	const tool = `{"type":"response.output_item.done","item":{"type":"web_search_call","id":"search"}}`
	created, reject := sseData("", t6RespCreated), sseData("", rejectionFailed)
	for _, tc := range []struct {
		name, prior string
		usage       int
		calls       int64
	}{
		{"heartbeat", created + ": ping\n\n", 0, 0},
		{"held exhausted", strings.Repeat(created, 65), 0, 0},
		{"delta", created + sseData("", respTermDelta), 1, 0},
		{"tool", sseData("", tool), 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, sends := rejectionSSE(t, tc.prior+reject+reject+sseData("", respTermDone))
			var flow *flowCapture
			if tc.name == "held exhausted" {
				_, flow = wireObserverHarness(t, f.Proxy)
			}
			w := f.serve(contResponsesReq(retryRequest))
			u, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Equal(t, 1, *sends)
			require.Equal(t, 200, w.Code)
			require.False(t, strings.Contains(w.Body.String(), "private-marker"))
			requireInputErrorFrames(t, w.Body.String(), rejectionCode, "upstream rejected request")
			require.Len(t, u, tc.usage)
			require.Len(t, es, 1)
			require.Equal(t, 400, es[0].StatusCode)
			require.Equal(t, domain.Err4xx, es[0].ErrorType)
			require.Zero(t, es[0].TotalTokens)
			require.Equal(t, tc.calls, es[0].CallCount)
			if tc.name == "held exhausted" {
				require.True(t, strings.HasPrefix(w.Body.String(), tc.prior+"event: error\n"))
				requireBoundInputFailure(t, f, flow, w.Body.String(), es[0])
				return
			}
			require.Empty(t, f.attempts.snapshot())
			if tc.usage == 0 {
				requireCommitState(t, es[0], CommitUpstreamResponded)
				require.NotContains(t, w.Body.String(), "response.created")
			} else {
				requireCommitState(t, es[0], CommitSentAmbiguous)
				require.Equal(t, es[0].RequestID, u[0].RequestID)
			}
		})
	}
	t.Run("prior completion wins", func(t *testing.T) {
		prior := sseData("", retryDelta) + sseData("", respTermDone)
		f, sends := rejectionSSE(t, prior+reject)
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 1, *sends)
		require.True(t, w.Body.String() == prior, "retain buffered success, not the late failure")
		row := f.drain(t, 0, 200)
		require.EqualValues(t, 5, row.OutputTokens)
	})
	t.Run("write failed first", func(t *testing.T) {
		f, sends := rejectionSSE(t, sseData("", retryDelta)+reject)
		w := &frameFailWriter{header: http.Header{}, failFrom: 1}
		AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
		require.Equal(t, 1, *sends)
		require.Equal(t, 1, w.writes)
		_, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		require.Len(t, es, 1)
		require.Equal(t, domain.ErrAbort, es[0].ErrorType)
	})
	t.Run("client canceled first", func(t *testing.T) {
		f, sends := rejectionSSE(t, sseData("", retryDelta)+reject)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w := recoveryWriter{httptest.NewRecorder(), cancel}
		AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(ctx))
		require.Equal(t, 1, *sends)
		require.Equal(t, sseData("", retryDelta), w.Body.String())
		_, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		require.Len(t, es, 1)
		require.Equal(t, domain.ErrAbort, es[0].ErrorType)
	})
	t.Run("custom rule", func(t *testing.T) {
		f, sends := rejectionSSE(t, reject, domain.Rule{Name: "input", Enabled: true, Priority: 1,
			When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: new(400)},
			Then: domain.RuleThen{ResponseCode: new(422), CustomMessage: new("custom rejection"),
				Throttle: &domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeOpen, DurationMs: new(int64(1000))}}})
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 1, *sends)
		require.Equal(t, 422, w.Code)
		require.Equal(t, "custom rejection", gjson.GetBytes(w.Body.Bytes(), "error.message").Str)
		f.drain(t, 1, 400)
		f.sched.FlushRules()
		require.Equal(t, 1, f.health.throttleCount())
	})
}

func TestCodexRejectionAfterOutput(t *testing.T) {
	watch := func(t *testing.T, f *retryFixture) *rejectWarnFixture {
		t.Helper()
		resetUpstreamRejectGate()
		t.Cleanup(resetUpstreamRejectGate)
		fx := newRejectWarnFixture(t)
		fx.attach(f.Proxy)
		return fx
	}
	requireBoundedWarn := func(t *testing.T, fx *rejectWarnFixture) {
		t.Helper()
		rejects := fx.rejects(t)
		require.Equal(t, 1, len(rejects))
		r := rejects[0]
		require.Equal(t, float64(400), r["up_status"])
		require.Equal(t, rejectionCode, r["up_code"])
		require.Equal(t, "upstream rejected request", r["up_message"])
		require.Empty(t, r["up_type"])
		require.Empty(t, r["up_param"])
		text := fmt.Sprint(r)
		require.False(t, strings.Contains(text, "private-marker") || strings.Contains(text, "reflected-prompt"))
	}
	t.Run("ws heartbeat", func(t *testing.T) {
		up, ws := newSessionWSUpstream(t, "")
		f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportWS, 2, true)
		fx := watch(t, f)
		resp, body := postStreamRejectAfterHeartbeat(t, f.Proxy, ws, `{"type":"error","status":400,`+reasoningRejection[1:])
		require.Equal(t, 200, resp.StatusCode)
		requireInputErrorFrames(t, body, rejectionCode, "upstream rejected request")
		require.Equal(t, 1, len(ws.requests()))
		requireCommitState(t, f.drain(t, 0, 400), CommitUpstreamResponded)
		requireBoundedWarn(t, fx)
	})
	t.Run("borrowed rejection", func(t *testing.T) {
		prior := newCodexInputRejection(sdkbridge.ResponsesRejection{Code: rejectionCode, Status: 400})
		f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			_ = r.Body.Close()
			src := io.MultiReader(strings.NewReader(": ping\n\n"), iotest.ErrReader(prior))
			return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(src)}, nil
		}), domain.CodexResponsesTransportHTTP, 1, true)
		fx := watch(t, f)
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 200, w.Code)
		requireCommitState(t, f.drain(t, 0, 400), CommitUpstreamResponded)
		require.Empty(t, fx.rejects(t), "a plain HTTP read cannot establish current rejection evidence")
	})
	for _, lane := range rejectionLanes(true) {
		for _, transport := range []domain.CodexResponsesTransport{domain.CodexResponsesTransportHTTP, domain.CodexResponsesTransportWS} {
			for _, last := range []string{rejectionFailed, rejectionErr, strings.Replace(rejectionErr, `"status":400,`, "", 1)} {
				t.Run(lane.path+"/"+transport.Name()+"/"+gjson.Get(last, "type").Str+gjson.Get(last, "status").Raw, func(t *testing.T) {
					var f *retryFixture
					var ws *codexWSUpstream
					var posts *int
					if transport == domain.CodexResponsesTransportHTTP {
						f, posts = rejectionSSE(t, sseData("", t6RespCreated)+sseData("", respTermDelta)+sseData("", last))
					} else {
						up, mock := newCodexWSScriptUpstream(t, t6RespCreated, respTermDelta, last)
						ws = mock
						f = newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), transport, 2, true)
					}
					fx := watch(t, f)
					w := lane.serve(f)
					u, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
					if ws != nil {
						require.Equal(t, 1, len(ws.framesSnapshot()))
					} else {
						require.Equal(t, 1, *posts)
					}
					require.Equal(t, 200, w.Code)
					body := w.Body.String()
					require.False(t, strings.Contains(body, "private-marker"))
					switch lane.dir {
					case "":
						requireInputErrorFrames(t, body, rejectionCode, "upstream rejected request")
					case domain.ProtocolConvertMessToResp:
						require.Equal(t, []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "error"}, sseTopLevelTypes(body))
					case domain.ProtocolConvertChatToResp:
						require.Equal(t, 1, strings.Count(body, `"error":`))
						require.NotContains(t, body, `"finish_reason":"stop"`)
					case domain.ProtocolConvertGeminiToResp:
						if strings.Contains(lane.path, "alt=sse") {
							frames := sseFrames(t, body)
							require.Len(t, frames, 2)
							require.EqualValues(t, 400, frames[1].Get("error.code").Int())
						} else {
							require.True(t, gjson.Valid(body))
							require.EqualValues(t, 2, gjson.Get(body, "#").Int())
							require.EqualValues(t, 400, gjson.Get(body, "1.error.code").Int())
						}
					}
					require.Len(t, u, 1)
					require.Len(t, es, 1)
					require.Equal(t, domain.Err4xx, es[0].ErrorType)
					require.Equal(t, 400, es[0].StatusCode)
					require.Zero(t, u[0].TotalTokens)
					require.Zero(t, u[0].CallCount)
					requireCommitState(t, es[0], CommitSentAmbiguous)
					require.Empty(t, f.attempts.snapshot())
					requireBoundedWarn(t, fx)
				})
			}
		}
	}
}

func (f *retryFixture) useSIWC(t testing.TB) {
	t.Helper()
	for _, a := range f.accounts {
		a.Template.CredentialType = credential.TypeSIWC
		a.Ext = siwcGuardExt(a.ID, "at", "rt")
	}
	f.reload(t)
}

func TestCodexRejectionCarriers(t *testing.T) {
	for _, stream := range []bool{true, false} {
		request := fmt.Sprintf(`{"model":"gpt-4o","input":"hi","stream":%t}`, stream)
		t.Run(fmt.Sprintf("503/stream=%t", stream), func(t *testing.T) {
			posts := 0
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				posts++
				_ = r.Body.Close()
				return &http.Response{Request: r, StatusCode: 503, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(rejectionErr))}, nil
			}), domain.CodexResponsesTransportHTTP, 2, true)
			w := f.serve(contResponsesReq(request))
			require.Equal(t, 502, w.Code)
			require.Equal(t, 2, posts)
			f.drain(t, 2, 503)
		})
		for _, phase := range []string{"426", "1009", "1009-sse"} {
			t.Run(fmt.Sprintf("%s/stream=%t", phase, stream), func(t *testing.T) {
				up, ws := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
				local := newFirstFrameGuardTransport(t, up.URL)
				upgrades, posts := 0, 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					if r.Method != http.MethodPost {
						upgrades++
						if phase == "426" {
							return &http.Response{Request: r, StatusCode: 426, Header: http.Header{}, Body: http.NoBody}, nil
						}
						return local.RoundTrip(r)
					}
					posts++
					_ = r.Body.Close()
					status, raw := 400, rejectionErr
					if phase == "1009-sse" {
						status, raw = 200, sseData("", rejectionFailed)
					}
					return &http.Response{Request: r, StatusCode: status, Header: http.Header{}, ContentLength: int64(len(raw)), Body: io.NopCloser(strings.NewReader(raw))}, nil
				}), domain.CodexResponsesTransportWS, 2, true)
				w := f.serve(contResponsesReq(request))
				require.Equal(t, 400, w.Code)
				require.Equal(t, 1, upgrades)
				require.Equal(t, 1, posts)
				creates := 1
				if phase == "426" {
					creates = 0
				}
				require.Equal(t, creates, len(ws.framesSnapshot()))
				if phase == "1009-sse" {
					require.False(t, strings.Contains(w.Body.String(), "private-marker"))
				} else {
					require.True(t, w.Body.String() == rejectionErr, "real fallback POST changed")
				}
				f.drain(t, 1, 400)
			})
		}
		for _, transport := range []domain.CodexResponsesTransport{domain.CodexResponsesTransportHTTP, domain.CodexResponsesTransportWS} {
			t.Run(fmt.Sprintf("SIWC/%s/stream=%t", transport.Name(), stream), func(t *testing.T) {
				var rt http.RoundTripper
				var sends func() int
				if transport == domain.CodexResponsesTransportHTTP {
					up, mock := newCodexRawSSEUpstream(t, sseData("response.failed", rejectionFailed))
					rt, sends = newFirstFrameGuardTransport(t, up.URL), mock.callsN
				} else {
					up, mock := newCodexWSScriptUpstream(t, rejectionFailed)
					rt = newFirstFrameGuardTransport(t, up.URL)
					sends = func() int { return len(mock.framesSnapshot()) }
				}
				f := newRetryFixture(t, rt, transport, 2, true)
				f.useSIWC(t)
				w := f.serve(contResponsesReq(request))
				require.Equal(t, 400, w.Code)
				require.Equal(t, 1, sends())
				require.False(t, strings.Contains(w.Body.String(), "private-marker"))
				row := f.drain(t, 1, 400)
				require.True(t, row.ErrorMessage != nil && !strings.Contains(*row.ErrorMessage, "private-marker"))
			})
		}
	}
}

func TestCodexRejectionScope(t *testing.T) {
	t.Run("stale guard", func(t *testing.T) {
		const declaration = `{"type":"error","error":{"code":"invalid_encrypted_content","message":"old"}}`
		prev, _ := rejectionSSE(t, sseData("error", declaration))
		prev.useSIWC(t)
		_, prior := prev.streamFailure(t, domain.CodexResponsesTransportHTTP)
		require.Equal(t, 400, statusOf(prior))
		f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			_ = r.Body.Close()
			return nil, fmt.Errorf("transport: %w", prior)
		}), domain.CodexResponsesTransportHTTP, 2, true)
		w := f.serve(contResponsesReq(retryRequest))
		require.True(t, w.Body.String() == declaration, "wrapped external errors retain their old handling, not a new input projection")
		f.drain(t, 1, 400)

		up, ws := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
		local := newFirstFrameGuardTransport(t, up.URL)
		f = newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodPost {
				return local.RoundTrip(r)
			}
			_ = r.Body.Close()
			return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(iotest.ErrReader(prior))}, nil
		}), domain.CodexResponsesTransportWS, 2, true)
		w = f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 1, len(ws.framesSnapshot()))
		require.True(t, w.Body.String() == declaration, "a fallback body read cannot supply a current guard error")
		f.drain(t, 1, 400)
	})
	frames := sseData("response.failed", rejectionFailed)
	for _, lane := range []string{"static", "bps", "redirect", "missing-request", "lazy-redirect", "lazy-missing-request", "lazy-non-post"} {
		t.Run(lane, func(t *testing.T) {
			sends := 0
			transport := domain.CodexResponsesTransportHTTP
			var local http.RoundTripper
			var ws *codexWSUpstream
			if strings.HasPrefix(lane, "lazy-") {
				up, mock := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
				transport, local, ws = domain.CodexResponsesTransportWS, newFirstFrameGuardTransport(t, up.URL), mock
			}
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if local != nil && r.Method != http.MethodPost {
					return local.RoundTrip(r)
				}
				sends++
				_ = r.Body.Close()
				switch strings.TrimPrefix(lane, "lazy-") {
				case "redirect":
					r.Response = &http.Response{}
				case "missing-request":
					r = nil
				case "non-post":
					r = r.Clone(r.Context())
					r.Method = http.MethodGet
				}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(strings.NewReader(frames))}, nil
			})
			f := newRetryFixture(t, rt, transport, 2, true)
			switch lane {
			case "static":
				f.staticSecond(t, rt)
				pinWSRoute(f.Proxy, 2)
			case "bps":
				account := "upstream-bps"
				_, f.accounts[1] = preDeliveryBPSAccount(2, &domain.AccountExt{
					AccountID: 2, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON),
					CodexAccountID: &account, CodexOAuthToken: new(preDeliveryBPSJWT(account)), CodexOAuthRefreshToken: new("rt-bps"),
				})
				f.reload(t)
				_, rdb := newTestGateRedis(t)
				f.bps = sdkbridge.NewBPSWithTable(rdb, f.bpsTable, nil)
				t.Cleanup(func() { _ = f.bps.Close() })
				pinWSRoute(f.Proxy, 2)
			}
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, 1, sends)
			if ws != nil {
				require.Equal(t, 1, len(ws.framesSnapshot()))
			}
			require.Equal(t, 200, w.Code)
			require.Equal(t, []string{"response.failed"}, sseTopLevelTypes(w.Body.String()))
			require.Equal(t, rejectionCode, sseFrames(t, w.Body.String())[0].Get("response.error.code").Str)
			row := f.drain(t, 0, 200)
			if lane == "bps" || lane == "static" {
				require.EqualValues(t, 2, row.AccountID)
			}
		})
	}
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
			&api.Selection{AccountID: 1}, "gpt-4o", bpsTestRawError{body: raw}, responseDelivery{})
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
			require.Empty(t, responsesInputError(cause, []byte(raw), 400, false, ""), "a wrapped payload has lost its original layer")
			event := sserelay.Event{Data: []byte(fmt.Sprintf(`{"type":"error","code":%q,"message":%q}`, payload.Code, payload.Message))}
			got := responsePayloadPublic(event, sserelay.AsPayloadError(event), "")
			clear(event.Data)
			want := prefix + strings.Repeat("界", 500-len(prefix))
			require.Equal(t, clientStreamError{code: code, message: want}, got)
			requireInputErrorFrames(t, string(buildErrorFrame(domain.FormatOpenAIResponses, got, true)), code, want)

			w := httptest.NewRecorder()
			st := attemptState{format: domain.FormatOpenAIResponses, routeFormat: domain.FormatOpenAIResponses, stream: true}
			st.end = &responseEnd{public: got, selected: true}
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
		writeConvertedStreamError(out, nil, domain.FormatOpenAIResponses, pe, streamFailure{Status: 400}, false, "")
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

func TestResponsesPublicErrorSources(t *testing.T) {
	const marker = "private-marker"
	for _, tc := range []struct{ name, raw, want string }{
		{"inner code only", `{"type":"error","error":{"code":"Invalid_Prompt"},"message":"private-marker"}`, ""},
		{"outer code only", `{"type":"error","code":"Invalid_Prompt","error":{"message":"private-marker"}}`, ""},
		{"outer owns both", `{"type":"error","code":"Invalid_Prompt","message":"outer","error":{"message":"private-marker"}}`, "outer"},
		{"inner owns both", `{"type":"error","message":"private-marker","error":{"code":"Invalid_Prompt","message":"inner"}}`, "inner"},
		{"object", `{"type":"error","message":"private-marker","error":{"code":"Invalid_Prompt","message":{"private-marker":1}}}`, ""},
		{"array", `{"type":"error","message":"private-marker","error":{"code":"Invalid_Prompt","message":["private-marker"]}}`, ""},
		{"number", `{"type":"error","message":"private-marker","error":{"code":"Invalid_Prompt","message":71}}`, ""},
		{"missing", `{"type":"error","error":{"code":"Invalid_Prompt"}}`, ""},
	} {
		for _, lane := range []string{"static", "codex"} {
			for _, stage := range []string{"previous", "heartbeat", "business"} {
				t.Run(lane+"/"+stage+"/"+tc.name, func(t *testing.T) {
					prefix := preDeliveryPingFrame
					switch stage {
					case "previous":
						prefix = ""
					case "business":
						prefix = sseData("response.output_text.delta", retryDelta)
					}
					posts := 0
					rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
						defer r.Body.Close()
						posts++
						if stage == "previous" && posts == 1 {
							return reasoningReply(r, 200, preDeliveryPreludeScript), nil
						}
						return reasoningReply(r, 200, prefix+sseData("error", tc.raw)), nil
					})
					f := newRetryFixture(t, rt, "http", 2, true)
					if lane == "static" {
						f.staticOnly(t, rt, "http://127.0.0.1:1")
					}
					w := f.serve(contResponsesReq(retryRequest))
					_, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
					require.Len(t, es, 1)
					require.Equal(t, 400, es[0].StatusCode)
					if tc.name == "inner code only" || tc.name == "outer code only" {
						require.Contains(t, *es[0].ErrorMessage, marker, "the private payload retains per-field fallback")
					}
					wire := w.Body.String()
					require.Equal(t, 200, w.Code)
					require.NotContains(t, wire, marker)
					requireInputErrorFrames(t, wire, "invalid_prompt", tc.want)
					requireResponsesFailure(t, wire, tc.want)
				})
			}
		}
	}
	// The relay's private decoder can select a different object even when
	// its code is identical. Neither the caller nor a later sink may borrow
	// the other object's text. Keep the relay's own last-key diagnostics.
	for _, tc := range []struct{ name, raw, private, want string }{
		{"duplicate error", `{"type":"error","error":{"code":"invalid_prompt","message":"private-marker"},"error":{"code":"invalid_prompt"}}`, "", ""},
		{"duplicate empty error", `{"type":"error","code":"invalid_prompt","message":"private-marker","error":{},"error":{"code":"invalid_prompt"}}`, marker, ""},
		{"escaped error", `{"type":"error","code":"invalid_prompt","message":"private-marker","error":{},"err\u006fr":{"code":"invalid_prompt"}}`, marker, ""},
		{"folded error", `{"type":"error","code":"invalid_prompt","message":"private-marker","Error":{"code":"invalid_prompt"}}`, marker, ""},
		{"folded code", `{"type":"error","code":"invalid_prompt","message":"private-marker","error":{"Code":"invalid_prompt"}}`, marker, ""},
		{"folded code in escaped error", `{"type":"error","code":"invalid_prompt","message":"private-marker","er\u0072or":{"\u0043ode":"invalid_prompt"}}`, marker, ""},
		{"duplicate code", `{"type":"error","code":"invalid_prompt","c\u006fde":"invalid_prompt","message":"private-marker"}`, marker, ""},
		{"duplicate message", `{"type":"error","error":{"code":"invalid_prompt","message":"private-marker","Message":"diagnostic"}}`, "diagnostic", ""},
		{"escaped folded message", `{"type":"error","code":"invalid_prompt","message":"private-marker","me\u017fsage":"diagnostic"}`, "diagnostic", ""},
		{"unique outer", `{"type":"error","code":"invalid_prompt","message":"safe","error":{"message":"private-marker"}}`, marker, "safe"},
		{"unique inner", `{"type":"error","code":"invalid_prompt","message":"private-marker","err\u006fr":{"c\u006fde":"invalid_prompt","message":"safe"}}`, "safe", "safe"},
	} {
		for _, stage := range []string{"heartbeat", "previous"} {
			t.Run("payload/"+stage+"/"+tc.name, func(t *testing.T) {
				frame := sseData("error", tc.raw)
				replies := []preDeliveryReply{{200, preDeliveryPingFrame + frame}}
				attempts := 0
				if stage == "previous" {
					replies = []preDeliveryReply{{200, preDeliveryPreludeScript}, {200, frame}}
					attempts = 2
				}
				f, _ := newStaticFailureFixture(t, replies...)
				w := f.serve(contResponsesReq(retryRequest))
				row := f.drain(t, attempts, 400)
				if tc.private != "" {
					require.NotNil(t, row.ErrorMessage)
					require.Contains(t, *row.ErrorMessage, tc.private)
				} else if row.ErrorMessage != nil {
					require.NotContains(t, *row.ErrorMessage, marker)
				}
				wire := w.Body.String()
				require.Equal(t, 200, w.Code)
				require.NotContains(t, wire, marker)
				requireInputErrorFrames(t, wire, "invalid_prompt", tc.want)
				requireResponsesFailure(t, wire, tc.want)
			})
		}
	}
	t.Run("payload/uncoded", func(t *testing.T) {
		const raw = `{"type":"error","message":"first","Message":"private-marker"}`
		f, _ := newStaticFailureFixture(t, preDeliveryReply{200, sseData("response.output_text.delta", retryDelta) + sseData("error", raw)})
		wire := f.serve(contResponsesReq(retryRequest)).Body.String()
		_, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		require.Len(t, es, 1)
		require.NotNil(t, es[0].ErrorMessage)
		require.Equal(t, marker, *es[0].ErrorMessage)
		require.NotContains(t, wire, marker)
		requireResponsesFailure(t, wire, "upstream connection error")
	})
	for _, value := range []string{`{"private-marker":true}`, `["private-marker"]`, `71`, `null`} {
		raw := `{"error":{"message":` + value + `},"selector":"private-marker"}`
		t.Run("HTTP/"+value, func(t *testing.T) {
			f, _ := newStaticFailureFixture(t, preDeliveryReply{400, raw})
			require.Equal(t, raw, f.serve(contResponsesReq(retryRequest)).Body.String())
			require.Contains(t, *f.drain(t, 1, 400).ErrorMessage, marker)
			f, _ = newStaticFailureFixture(t, preDeliveryReply{200, preDeliveryPreludeScript}, preDeliveryReply{400, raw})
			wire := f.serve(contResponsesReq(retryRequest)).Body.String()
			require.Contains(t, *f.drain(t, 2, 400).ErrorMessage, marker)
			require.NotContains(t, wire, marker)
			requireResponsesFailure(t, wire, "upstream rejected request")
		})
		t.Run("converted/"+value, func(t *testing.T) {
			w := httptest.NewRecorder()
			out := sserelay.NewOutput(w, 0, sserelay.OutputOptions{Ctx: t.Context()})
			defer out.Release()
			require.NoError(t, out.Heartbeat())
			writeConvertedStreamError(out, nil, domain.FormatOpenAIResponses, &fakeEnvelope{400, raw}, streamFailure{Status: 400}, false, "")
			requireResponsesFailure(t, w.Body.String(), "upstream connection error")
		})
	}
	t.Run("converted reader cannot supply a historical payload", func(t *testing.T) {
		const start = `{"type":"message_start","message":{"id":"msg_demo","type":"message","role":"assistant","content":[]}}`
		rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			prior := &sserelay.PayloadError{Code: "invalid_prompt", Message: marker}
			reader := io.MultiReader(strings.NewReader(sseData("message_start", start)), iotest.ErrReader(prior))
			return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(reader)}, nil
		})
		f := newRetryFixture(t, rt, "http", 2, true)
		f.staticOnly(t, rt, "http://127.0.0.1:1")
		f.accounts[0].Template.SupportedFormats = []domain.RequestFormat{domain.FormatAnthropic}
		f.reload(t)
		f.key("ck-1", 1, domain.ProtocolConvertRespToMess)
		wire := f.serve(contResponsesReq(retryRequest)).Body.String()
		require.Contains(t, wire, "response.created")
		require.NotContains(t, wire, marker)
		requireResponsesFailure(t, wire, "upstream connection error")
	})
	t.Run("uncommitted payload", func(t *testing.T) {
		const raw = `{"type":"error","error":{"code":"invalid_prompt"},"message":"private-marker"}`
		f, _ := newStaticFailureFixture(t, preDeliveryReply{200, sseData("error", raw)})
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 400, w.Code)
		require.Contains(t, *f.drain(t, 1, 400).ErrorMessage, marker)
		require.JSONEq(t, `{"error":{"code":"invalid_prompt","message":"","type":"invalid_request_error"}}`, w.Body.String())
	})
	t.Run("redact before clipping", func(t *testing.T) {
		prefix := strings.Repeat("界", 490)
		raw := `{"type":"error","code":"invalid_prompt","message":"` + prefix + staticFirstKey + `"}`
		f, _ := newStaticFailureFixture(t, preDeliveryReply{200, preDeliveryPingFrame + sseData("error", raw)})
		w := f.serve(contResponsesReq(retryRequest))
		requireInputErrorFrames(t, w.Body.String(), "invalid_prompt", prefix+"[redacted]")
		require.Equal(t, prefix+"[redacted]", *f.drain(t, 0, 400).ErrorMessage)
	})
	for _, kind := range []string{"payload", "http", "custom"} {
		t.Run("rule/"+kind, func(t *testing.T) {
			const raw = `{"type":"error","error":{"code":"invalid_prompt"},"message":"private-marker"}`
			then := domain.RuleThen{ResponseCode: new(422)}
			want := "upstream rejected request"
			if kind == "custom" {
				then.CustomMessage = new("rule-message fixture")
				want = "rule-message [redacted]"
			}
			posts := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				posts++
				if posts == 1 {
					return reasoningReply(r, 200, preDeliveryPreludeScript), nil
				}
				if kind == "http" {
					return reasoningReply(r, 400, raw), nil
				}
				return reasoningReply(r, 200, sseData("error", raw)), nil
			})
			f := newRetryFixture(t, rt, "http", 2, true, domain.Rule{Name: "private text matches", Enabled: true, Priority: 1,
				When: domain.RuleWhen{Kind: new("4xx"), ErrorMessageContains: new(marker)}, Then: then})
			f.staticOnly(t, rt, "http://127.0.0.1:1")
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, 200, w.Code)
			require.Contains(t, *f.drain(t, 2, 400).ErrorMessage, marker)
			require.NotContains(t, w.Body.String(), marker)
			require.NotContains(t, w.Body.String(), "invalid_prompt")
			requireResponsesFailure(t, w.Body.String(), want)
		})
	}
	t.Run("unsafe", func(t *testing.T) {
		const raw = `{"type":"error","error":{"code":"insufficient_quota","code":"invalid_prompt","message":"private-marker"}}`
		f, _ := rejectionSSE(t, sseData("", retryDelta)+sseData("error", raw))
		wire := f.serve(contResponsesReq(retryRequest)).Body.String()
		require.NotContains(t, wire, marker)
		requireResponsesFailure(t, wire, "upstream rejected request")
	})
	for _, fatal := range []bool{false, true} {
		t.Run(fmt.Sprint("WS fatal=", fatal), func(t *testing.T) {
			ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
				_ = c.Write(t.Context(), websocket.MessageText, []byte(retryDelta))
				if fatal {
					_ = c.Write(t.Context(), websocket.MessageText, []byte(`{"type":"error","status":400,"error":{"type":"deactivated_workspace","code":"invalid_prompt","message":"private-marker"}}`))
				}
				_ = c.Close(websocket.StatusInternalError, marker)
			}}
			up := newCodexWSServer(t, ws)
			f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), "ws", 1, true)
			wire := f.serve(contResponsesReq(retryRequest)).Body.String()
			require.NotContains(t, wire, marker)
			if fatal {
				require.Equal(t, 1, recorderCalls(&f.failures))
				requireResponsesFailure(t, wire, "upstream rejected request")
			} else {
				requireResponsesFailure(t, wire, "上游在终态前结束（ws close 1011；已交付内容）")
			}
		})
	}
}

func TestResponses429Outlets(t *testing.T) {
	const raw = `{"type":"error","error":{"code":"rate_limit_exceeded","message":"upstream-sample"}}`
	for _, custom := range []bool{false, true} {
		for _, stage := range []string{"uncommitted", "previous", "bound", "heartbeat", "business"} {
			t.Run(fmt.Sprintf("%s/custom=%t", stage, custom), func(t *testing.T) {
				var rules []domain.Rule
				want := "rate limited"
				if custom {
					want = "rule-message"
					rules = []domain.Rule{{Name: "ordinary", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("429"), ErrorMessageContains: new("upstream-sample")}, Then: domain.RuleThen{CustomMessage: new("rule-message")}}}
				}
				posts := 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					posts++
					prefix := ""
					switch stage {
					case "previous":
						if posts == 1 {
							return reasoningReply(r, 200, preDeliveryPreludeScript), nil
						}
					case "heartbeat":
						prefix = preDeliveryPingFrame
					case "business":
						prefix = sseData("response.output_text.delta", retryDelta)
					}
					return reasoningReply(r, 200, prefix+sseData("error", raw)), nil
				}), "http", 2, true, rules...)
				f.cfg.FailoverAttempts = 1
				if stage == "previous" || stage == "bound" {
					f.cfg.FailoverAttempts = 2
				}
				if stage == "bound" {
					const format = domain.FormatOpenAIResponses
					f.callers[format] = &frozenResponseCaller{UpstreamCaller: f.callers[format], ret: streamReturn{route: routeBound}, code: 429, body: []byte(raw)}
				}
				w := f.serve(contResponsesReq(retryRequest))
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				require.Len(t, es, 1)
				require.Equal(t, 429, es[0].StatusCode)
				require.Equal(t, "upstream-sample", *es[0].ErrorMessage)
				if stage == "uncommitted" {
					require.Equal(t, 429, w.Code)
					require.Equal(t, want, gjson.Get(w.Body.String(), "error.message").Str)
					return
				}
				require.Equal(t, 200, w.Code)
				require.Empty(t, w.Header().Get("Retry-After"))
				if stage == "heartbeat" || stage == "business" {
					want = "upstream-sample"
					require.Empty(t, f.attempts.snapshot())
				} else if stage == "bound" {
					require.Len(t, f.attempts.snapshot(), 1)
				} else {
					require.Len(t, f.attempts.snapshot(), 2)
				}
				require.Equal(t, stage == "business", len(us) == 1)
				requireResponsesFailure(t, w.Body.String(), want)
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
