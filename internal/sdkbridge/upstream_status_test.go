// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/coder/websocket"
	bpssdk "github.com/is7Qin/bps-sdk"
	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// upstreamInputCodes 输入内容族码集（spec-inband-input-error-kind §11）：
// SDK 的输入内容族 13 码（含 6 个音频输入码），全部映射 400。
//
// 这张表只用于**断言**，不是生产码表——生产码表只有一份，在 SDK 的
// `upstreamInputStatusCodes`（`UpstreamStatusForCode`）。用例专门写了第二处字面量，
// 是为了让「转发结果」与 SDK 的「真值」逐码对照：若哪天有人在网关侧另写一份码集
// （或只转发一部分），这里与 SDK 的差异会立刻变红。
var upstreamInputCodes = []string{
	"context_length_exceeded",
	"subscription_sharing_unsupported_capability",
	"invalid_prompt",
	"content_policy_violation",
	"cyber_policy",
	"bio_policy",
	"misalignment_policy_violation",
	"audio_too_large",
	"audio_too_short",
	"invalid_audio",
	"invalid_audio_data",
	"invalid_audio_format",
	"missing_audio_sample_rate",
}

// upstreamQuotaCodes 配额/限流族码集（spec-siwc-quota-error-semantics D2）：8 码，
// 全部映射 429。与 upstreamInputCodes 同一把尺子——**只用于断言**，生产码表在 SDK 的
// `upstreamQuotaStatusCodes`；两份差异（SDK 增删码而这里没跟上）应立刻变红。
//
// 与 SDK 的**逐码**依据：`subscription_sharing_usage_limit_exceeded`（SIWC 订阅共享
// 额度耗尽，实测 200 + 带内错误）、`usage_limit_reached`（聊天计划额度用完，已固化
// 承载是码落在 `error.type`）、限流族四种既有写法、`insufficient_quota`（额度耗尽可
// 充值）、`billing_hard_limit_reached`（计费硬上限）。过载族与 `usage_not_included`
// **刻意不在**本族里（见下一个负断言）：前者是端点故障、后者是"计划未含该模型"，
// 都不是"稍后重试就好"。
var upstreamQuotaCodes = []string{
	"subscription_sharing_usage_limit_exceeded",
	"usage_limit_reached",
	"rate_limit",
	"rate_limit_exceeded",
	"rate_limit_error",
	"too_many_requests",
	"insufficient_quota",
	"billing_hard_limit_reached",
}

func TestResponsesInputRejection(t *testing.T) {
	body := []byte(`{"error":{"code":"invalid_encrypted_content"}}`)
	code, status := ResponsesInputRejection([]byte("error"), body)
	require.Equal(t, "invalid_encrypted_content", code)
	require.Equal(t, 400, status)
	_, ok := UpstreamStatusFrom(code, "")
	require.False(t, ok, "not a generic status code")
	_, status = ResponsesInputRejection(nil, body)
	require.Zero(t, status, "a POST body does not establish an event")
}

func TestReasoningRejectionSource(t *testing.T) {
	const body = `{"error":{"code":"invalid_encrypted_content","message":"The encrypted content for item rs_fixture could not be verified."}}`
	rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		return &http.Response{Request: r, StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	a := NewCodex(nil, testEgressPool(rt), nil, RotationDeps{})
	_, err := a.StreamBodyPrepared(t.Context(), mustPrepare(t, a, transportTestCred()), a.DirectEgress(),
		[]byte(`{"model":"gpt-4o","input":"hi"}`), codexsdk.Identity{}, domain.CodexResponsesTransportHTTP)
	r := ResponsesCallRejection(nil, err)
	require.True(t, r.Status == 400 && r.Correction.Available())
	require.Zero(t, ResponsesRejectionOf(err))
	resp := &http.Response{Request: &http.Request{Method: http.MethodPost}, StatusCode: 200, Body: http.NoBody}
	for _, borrowed := range []error{err, errors.Unwrap(err), fmt.Errorf("wrapped: %w", err)} {
		require.Zero(t, ResponsesCallRejection(resp, borrowed).Status)
	}
	require.Zero(t, ResponsesCallRejection(nil, fmt.Errorf("wrapped: %w", err)).Status)
	require.Zero(t, ResponsesCallRejection(nil, NewEnvelopeError(400, body, &codexsdk.HTTPError{StatusCode: 400, Raw: []byte(body)})).Status)
	require.True(t, ResponsesStreamRejection(resp, []byte("error"), []byte(body)).Correction.Available())
	resp.Request.Response = &http.Response{}
	require.Zero(t, ResponsesStreamRejection(resp, []byte("error"), []byte(body)).Status)
}

func TestResponsesQuotaOrigin(t *testing.T) {
	const reason = "subscription_sharing_usage_limit_exceeded"
	const frame = `{"type":"error","error":{"type":"invalid_request_error","code":"subscription_sharing_usage_limit_exceeded"}}`
	cred := transportTestCred()
	cred.IdentityRevision, cred.FailureEpoch = 7, 3
	var prior *codexsdk.HTTPError
	until := time.Date(2099, 8, 2, 0, 0, 0, 0, time.UTC)
	a := NewCodex(nil, testEgressPool(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		status := 426
		if !isWebsocketUpgrade(r) {
			_ = r.Body.Close()
			if prior != nil {
				return &http.Response{Request: r, StatusCode: 200, Body: io.NopCloser(iotest.ErrReader(prior)), ContentLength: -1}, nil
			}
			status = 402
		}
		return &http.Response{Request: r, StatusCode: status, Body: io.NopCloser(strings.NewReader(frame)), ContentLength: int64(len(frame)),
			Header: http.Header{"Retry-After": {until.Format(http.TimeFormat)}}}, nil
	})), nil, RotationDeps{})
	p := mustPrepare(t, a, cred)
	body := []byte(`{"model":"gpt-5.6","input":"hello"}`)
	_, rejected := a.StreamBodyPrepared(t.Context(), p, a.DirectEgress(), body, codexsdk.Identity{}, domain.CodexResponsesTransportHTTP)
	require.ErrorAs(t, rejected, &prior)
	want := QuotaRejection{QuotaReason: reason, RetryNotBefore: until}
	t.Run("http-rejection", func(t *testing.T) {
		var env *EnvelopeError
		require.ErrorAs(t, rejected, &env)
		require.Equal(t, 402, env.StatusCode())
		require.Zero(t, ResponsesCallRejection(nil, rejected))
		require.Empty(t, prior.Code, "Code 仅是首帧守卫标记，不能据它判断非 2xx 拒绝")
		require.Equal(t, want, ResponsesRejectionOf(rejected))
		require.False(t, IsWSReadRejection(nil, rejected))
	})
	t.Run("upgrade-426", func(t *testing.T) {
		_, err := a.DialPrepared(t.Context(), p, a.DirectEgress(), codexsdk.Identity{})
		var dial *codexsdk.DialError
		require.ErrorAs(t, err, &dial)
		require.Equal(t, 426, dial.StatusCode)
		require.Equal(t, want, ResponsesRejectionOf(err))
		require.False(t, IsWSReadRejection(nil, err))
		_, err = a.StreamBodyPrepared(t.Context(), p, a.DirectEgress(), body, codexsdk.Identity{}, domain.CodexResponsesTransportWS)
		require.Equal(t, want, ResponsesRejectionOf(err))
		require.ErrorAs(t, err, &dial)
		require.False(t, IsWSReadRejection(nil, err))
	})
	t.Run("raw-http-read-is-not-a-new-rejection", func(t *testing.T) {
		resp := wsReuseStream(t, a, cred, codexsdk.Identity{}, domain.CodexResponsesTransportHTTP)
		defer resp.Body.Close()
		_, err := io.ReadAll(resp.Body)
		require.ErrorIs(t, err, prior)
		require.Equal(t, want, ResponsesRejectionOf(err), "读错链里仍能看到上次调用的真实拒绝")
		require.Zero(t, ResponsesReadRejection(resp.Body, MarkWSReadError(resp.Body, err)))
		require.False(t, IsWSReadRejection(resp.Body, err))
		require.True(t, QuotaRejection{}.RedactBody(err))

		// 聚合读错由 SDK 隔离；翻译信封时不能跳过外层的来源否决。
		_, err = a.ResponsesPrepared(t.Context(), p, a.DirectEgress(), body, codexsdk.Identity{}, domain.CodexResponsesTransportHTTP)
		require.ErrorIs(t, err, prior)
		require.Zero(t, ResponsesRejectionOf(err))
	})

	const failed = `{"type":"response.failed","response":{"error":{"type":"Usage_Limit_Reached"}}}`
	upstream := func(t *testing.T, fallback bool) string {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !isWebsocketUpgrade(r) {
				if fallback {
					w.WriteHeader(402)
					_, _ = io.WriteString(w, frame)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: "+failed+"\n\n")
				return
			}
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			if _, _, err = c.Read(r.Context()); err != nil {
				return
			}
			if fallback {
				_ = c.Close(websocket.StatusMessageTooBig, "too large")
				return
			}
			_ = c.Write(r.Context(), websocket.MessageText, []byte(failed))
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	client := transportTestCodex(t, upstream(t, false))
	prepared := mustPrepare(t, client, cred)
	t.Run("first-frame-guard", func(t *testing.T) {
		siwc := siwcTestCred()
		siwc.IdentityRevision, siwc.FailureEpoch = 7, 3
		_, err := client.StreamBodyPrepared(t.Context(), mustPrepare(t, client, siwc), client.DirectEgress(), body, codexsdk.Identity{}, domain.CodexResponsesTransportHTTP)
		_, guardCode, _ := ResponsesCallEvent(err)
		require.Equal(t, "Usage_Limit_Reached", guardCode)
		require.Equal(t, QuotaRejection{QuotaReason: "usage_limit_reached"}, ResponsesRejectionOf(err))
	})
	t.Run("prewarm", func(t *testing.T) {
		id := newWSReuseSess("inst").identity()
		id.Turn.First = true
		_, err := client.StreamBodyPrepared(t.Context(), prepared, client.DirectEgress(), body, id, domain.CodexResponsesTransportWS)
		require.Error(t, err)
		require.Equal(t, QuotaRejection{QuotaReason: "usage_limit_reached"}, ResponsesRejectionOf(err))
	})
	for _, tr := range []domain.CodexResponsesTransport{domain.CodexResponsesTransportHTTP, domain.CodexResponsesTransportWS} {
		t.Run("aggregate-"+string(tr), func(t *testing.T) {
			_, err := client.ResponsesPrepared(t.Context(), prepared, client.DirectEgress(), body, codexsdk.Identity{}, tr)
			require.Error(t, err)
			require.Equal(t, QuotaRejection{QuotaReason: "usage_limit_reached"}, ResponsesRejectionOf(err))
		})
	}
	for _, tc := range []struct {
		name, want string
		fallback   bool
	}{
		{"ws-read", "usage_limit_reached", false},
		{"lazy-http-read", reason, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := transportTestCodex(t, upstream(t, tc.fallback))
			resp := wsReuseStream(t, client, cred, codexsdk.Identity{}, domain.CodexResponsesTransportWS)
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			require.Empty(t, raw)
			require.Error(t, err)
			// The read gate accepts both real rejections. Only the current
			// transport determines which one is a direct WS refusal.
			require.True(t, IsWSReadRejection(resp.Body, err))
			require.Equal(t, !tc.fallback, ManagedWSBody(resp.Body))
			if tc.fallback {
				require.IsType(t, &codexsdk.HTTPError{}, err)
				require.Equal(t, 402, err.(*codexsdk.HTTPError).StatusCode)
				require.Equal(t, QuotaRejection{QuotaReason: reason}, ResponsesReadRejection(resp.Body, err))
				require.False(t, IsWSReadRejection(resp.Body, fmt.Errorf("historical: %w", err)))
				require.False(t, IsWSReadRejection(resp.Body, MarkWSReadError(resp.Body, err)))
				require.Zero(t, ResponsesReadRejection(resp.Body, &codexsdk.HTTPError{StatusCode: 402, Raw: []byte(frame)}))
			}
			err = MarkWSReadError(resp.Body, err)
			payload, fallback := ResponsesReadPayload(err)
			require.NotEmpty(t, payload)
			require.Equal(t, tc.fallback, fallback)
			require.Equal(t, QuotaRejection{QuotaReason: tc.want}, ResponsesReadRejection(resp.Body, err))
		})
	}
	for _, tc := range []struct {
		name, raw string
		borrowed  error
		redact    bool
	}{
		{"ordinary-429", `{"error":{"code":"rate_limit_exceeded"}}`, nil, false},
		{"unsafe", frame + "junk", nil, true},
		{"borrowed", "", prior, true},
		{"borrowed-wrapped", "", fmt.Errorf("old: %w", prior), true},
	} {
		t.Run("lazy-"+tc.name, func(t *testing.T) {
			ws := newOfficialRewriteTransport(t, upstream(t, true))
			rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if isWebsocketUpgrade(r) {
					return ws.RoundTrip(r)
				}
				defer r.Body.Close()
				if tc.borrowed != nil {
					return &http.Response{Request: r, StatusCode: 200, Body: io.NopCloser(iotest.ErrReader(tc.borrowed)), ContentLength: -1}, nil
				}
				return &http.Response{Request: r, StatusCode: 429, Body: io.NopCloser(strings.NewReader(tc.raw)), ContentLength: int64(len(tc.raw))}, nil
			})
			client := NewCodex(nil, testEgressPool(rt), nil, RotationDeps{})
			resp := wsReuseStream(t, client, cred, codexsdk.Identity{}, domain.CodexResponsesTransportWS)
			defer resp.Body.Close()
			_, err := io.ReadAll(resp.Body)
			require.Error(t, err)
			fallback, managed := codexsdk.ResponsesWSBody(resp.Body)
			require.True(t, fallback && managed)
			if tc.borrowed != nil {
				require.ErrorIs(t, err, prior)
				require.False(t, IsWSReadRejection(resp.Body, err))
				require.Zero(t, ResponsesReadRejection(resp.Body, err))
			} else {
				require.IsType(t, &codexsdk.HTTPError{}, err)
				require.Equal(t, QuotaRejection{Unsafe: tc.redact}, ResponsesReadRejection(resp.Body, err))
			}
			require.Equal(t, tc.redact, QuotaRejection{}.RedactBody(err))
		})
	}
	// A BPS fatal can reach the Codex fallback on either side of POST 200.
	// Only a body read needs isolation here; neither is a Codex verdict.
	for _, tc := range []struct {
		name   string
		err    error
		opened bool
	}{
		{"opening", bpssdk.ErrAuthFatal, false},
		{"sentinel", bpssdk.ErrAuthFatal, true},
		{"empty-401", &bpssdk.AuthFatalError{APIError: bpssdk.APIError{Status: 401, Class: bpssdk.ClassAuthFatal}}, true},
	} {
		t.Run("lazy-bps-"+tc.name, func(t *testing.T) {
			ws := newOfficialRewriteTransport(t, upstream(t, true))
			rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if isWebsocketUpgrade(r) {
					return ws.RoundTrip(r)
				}
				defer r.Body.Close()
				if !tc.opened {
					return nil, tc.err
				}
				return &http.Response{Request: r, StatusCode: 200, Body: io.NopCloser(iotest.ErrReader(tc.err))}, nil
			})
			client := NewCodex(nil, testEgressPool(rt), nil, RotationDeps{})
			resp := wsReuseStream(t, client, cred, codexsdk.Identity{}, domain.CodexResponsesTransportWS)
			defer resp.Body.Close()
			_, err := io.ReadAll(resp.Body)
			require.ErrorIs(t, err, tc.err)
			require.True(t, IsBPSAccountFatal(err))
			require.Equal(t, tc.opened, codexsdk.ResponsesBusinessStream(resp))
			cause, opened := ResponsesExternalRead(resp, err)
			require.Equal(t, tc.opened, opened)
			require.True(t, IsAttemptAccountFatal(cause))
			require.False(t, IsWSReadRejection(resp.Body, err))
			require.False(t, IsFatal(err))
			require.Zero(t, ResponsesReadRejection(resp.Body, err))
		})
	}
	t.Run("declared-failure", func(t *testing.T) {
		require.Equal(t, QuotaRejection{QuotaReason: "usage_limit_reached"}, InspectResponsesFailure([]byte(failed)))
		require.Equal(t, QuotaRejection{Unsafe: true}, InspectResponsesFailure([]byte(failed+"junk")))
		require.Empty(t, QuotaReason("invalid_prompt", "usage_limit_reached"))
		require.Empty(t, QuotaReason("invalid_encrypted_content", "usage_limit_reached"))
		require.Equal(t, reason, QuotaReason(reason, "invalid_request_error"))
	})
	t.Run("generation", func(t *testing.T) {
		const format, tr = domain.FormatOpenAIResponses, domain.CodexResponsesTransportHTTP
		face := cred.CredentialType.UpstreamFace()
		require.True(t, IsNewGeneration(body, face, tr, format))
		require.False(t, IsNewGeneration([]byte(`{"model":"gpt-5.6","input":"hello","generate":false}`), face, tr, format))
	})
}

type fallbackRead struct {
	err    error
	closed int
}

func (b *fallbackRead) Read(p []byte) (int, error) { return copy(p, "x"), b.err }
func (b *fallbackRead) Close() error               { b.closed++; return nil }

func TestResponsesFallbackReadAuthority(t *testing.T) {
	for _, prior := range []error{&codexsdk.AccountDisabledError{}, &codexsdk.AuthPermanentlyRevokedError{}, io.EOF, io.ErrUnexpectedEOF} {
		b := &fallbackRead{err: prior}
		resp := &http.Response{StatusCode: http.StatusOK}
		tr := responsesWSTransport{roundTripperFunc(func(*http.Request) (*http.Response, error) {
			resp.Body = b
			return resp, nil
		})}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		var got *http.Response
		var err error
		run := func() { got, err = tr.RoundTrip(req) }
		require.Zero(t, testing.AllocsPerRun(100, run))
		require.NoError(t, err)
		require.Same(t, b, got.Body)
		req.Method = http.MethodPost
		t.Logf("fallback POST 200 body wrapper: %.0f allocs", testing.AllocsPerRun(100, run))
		require.NoError(t, err)
		n, err := got.Body.Read(make([]byte, 8))
		require.Equal(t, 1, n)
		require.ErrorIs(t, err, prior)
		require.NoError(t, got.Body.Close())
		require.Equal(t, 1, b.closed)
		if IsFatal(prior) {
			require.True(t, IsFatal(err), "preserve the diagnostic chain")
			require.NotSame(t, prior, err, "the SDK must not deliver an external read as a direct POST rejection")
		} else {
			require.Same(t, prior, err)
		}
		resp.StatusCode = http.StatusForbidden
		run()
		require.Same(t, b, got.Body)
	}
}

func TestManagedWSReadCancellation(t *testing.T) {
	for _, mode := range []string{"ws", "1009", "426", "http"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !isWebsocketUpgrade(r) {
					_, _ = io.WriteString(w, "data: [DONE]\n\n")
					return
				}
				if mode == "426" {
					w.WriteHeader(http.StatusUpgradeRequired)
					return
				}
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer c.CloseNow()
				if _, _, err = c.Read(r.Context()); err == nil && mode == "1009" {
					_ = c.Close(websocket.StatusMessageTooBig, "")
					return
				}
				_, _, _ = c.Read(r.Context()) // no frame before cancellation
			}))
			defer srv.Close()
			a := transportTestCodex(t, srv.URL)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tr := domain.CodexResponsesTransportWS
			if mode == "http" {
				tr = domain.CodexResponsesTransportHTTP
			}
			resp, err := a.StreamBodyPrepared(ctx, mustPrepare(t, a, transportTestCred()), a.DirectEgress(), []byte(`{"model":"gpt-5.6","input":[]}`), codexsdk.Identity{}, tr)
			require.NoError(t, err)
			defer resp.Body.Close()
			ws := mode == "ws"
			if ws {
				cancel()
				_, readErr := io.ReadAll(resp.Body)
				require.ErrorIs(t, readErr, context.Canceled)
				require.True(t, ManagedWSReadCancellation(resp.Body, readErr))
			} else {
				require.Equal(t, mode == "1009", ManagedWSBody(resp.Body))
				data, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Equal(t, "data: [DONE]\n\n", string(data))
			}
			wrapped := fmt.Errorf("read: %w", context.Canceled)
			require.Equal(t, ws, ManagedWSReadCancellation(resp.Body, context.Canceled))
			require.Equal(t, ws, ManagedWSReadCancellation(resp.Body, wrapped))
			for _, other := range []error{nil, errors.New("context canceled"), context.DeadlineExceeded, fmt.Errorf("prior: %w", wrapped), errors.Join(context.Canceled, io.ErrClosedPipe)} {
				require.False(t, ManagedWSReadCancellation(resp.Body, other))
			}
		})
	}
}

func TestResponsesWSReadMarker(t *testing.T) {
	const raw = `{"type":"error","status":400,"error":{"code":"invalid_prompt"}}`
	he := &codexsdk.HTTPError{StatusCode: 400, Raw: []byte(raw)}
	for _, err := range []error{he, MarkWSReadError(http.NoBody, he)} {
		got, fallback := ResponsesReadPayload(err)
		require.Nil(t, got, "裸 HTTPError 或 HTTP 流不能证明 WS 错误来源")
		require.False(t, fallback)
	}
	up := newWSReuseUpstream(t, "", wsReuseStep{created: true, id: "r1"})
	a, _ := wsReuseCodex(t, up)
	body := wsReuseStream(t, a, wsReuseCred(), newWSReuseSess("inst").identity(), domain.CodexResponsesTransportWS).Body
	readAndCloseBody(t, body)
	var marked error
	allocs := testing.AllocsPerRun(100, func() { marked = MarkWSReadError(body, he) })
	require.Zero(t, allocs)
	require.ErrorIs(t, marked, he)
	require.Equal(t, he.Error(), marked.Error())
	require.Equal(t, 400, marked.(interface{ StatusCode() int }).StatusCode())
	require.Equal(t, raw, marked.(interface{ RawJSON() string }).RawJSON())
	for _, tc := range []struct {
		err      error
		fallback bool
	}{{marked, false}, {wsFallbackError{wsReadError{he}}, true}} {
		got, fallback := ResponsesReadPayload(tc.err)
		require.Equal(t, tc.fallback, fallback)
		require.Equal(t, raw, string(got))
		require.Same(t, &he.Raw[0], &got[0], "borrow the already owned SDK bytes")
		for _, other := range []error{nil, he, NewEnvelopeError(400, raw, tc.err), &codexsdk.HTTPError{StatusCode: 400, Code: "invalid_prompt", Raw: he.Raw}} {
			got, fallback := ResponsesReadPayload(other)
			require.Nil(t, got, "only the current read marker proves provenance")
			require.False(t, fallback)
		}
	}
}

func TestUpstreamStatusFromCallEvent(t *testing.T) {
	const frame = `{"type":"response.failed","response":{"error":{"code":"Invalid_Prompt","message":"bad"}}}`
	rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader("data: " + frame + "\n\n"))}, nil
	})
	client := codexsdk.NewHTTPClient(codexsdk.SIWCToken("fixture"), codexsdk.WithTransport(rt))
	client.EnableFirstFrameGuard()
	_, err := client.StreamBody(t.Context(), []byte(`{"model":"gpt-4o","input":"hi"}`), codexsdk.Identity{})
	he, ok := err.(*codexsdk.HTTPError)
	require.True(t, ok)
	env := NewEnvelopeError(400, frame, he)
	raw, guardCode, selected := ResponsesCallEvent(env)
	require.Equal(t, frame, string(raw))
	require.Same(t, &he.Raw[0], &raw[0])
	require.Equal(t, "Invalid_Prompt", guardCode)
	require.False(t, selected)
	history := fmt.Errorf("history: %w", he)
	for _, other := range []error{nil, he, fmt.Errorf("history: %w", env), NewEnvelopeError(400, frame, history),
		NewEnvelopeError(400, frame, sdkCause(he, history)), NewEnvelopeError(400, frame, &codexsdk.HTTPError{StatusCode: 400, Code: he.Code, Raw: he.Raw})} {
		raw, guardCode, selected = ResponsesCallEvent(other)
		require.Nil(t, raw)
		require.Empty(t, guardCode)
		require.False(t, selected)
	}
}

// TestUpstreamStatusFromCodeOnly 独立断言输入族 400、配额族 429 与未命中 (0,false)。
func TestUpstreamStatusFromCodeOnly(t *testing.T) {
	t.Run("输入内容族 13 码 ⇒ 400", func(t *testing.T) {
		for _, code := range upstreamInputCodes {
			status, ok := UpstreamStatusFrom(code, "")
			require.True(t, ok, "码 %q 必须命中码表", code)
			require.Equal(t, http.StatusBadRequest, status, "码 %q ⇒ 400", code)
		}
	})

	t.Run("配额/限流族 8 码 ⇒ 429", func(t *testing.T) {
		for _, code := range upstreamQuotaCodes {
			status, ok := UpstreamStatusFrom(code, "")
			require.True(t, ok, "码 %q 必须命中码表", code)
			require.Equal(t, http.StatusTooManyRequests, status, "码 %q ⇒ 429", code)
		}
	})

	t.Run("大小写不敏感", func(t *testing.T) {
		status, ok := UpstreamStatusFrom("Context_Length_Exceeded", "")
		require.True(t, ok, "SDK 侧小写归一")
		require.Equal(t, http.StatusBadRequest, status)

		status, ok = UpstreamStatusFrom("Rate_Limit_Exceeded", "")
		require.True(t, ok, "SDK 侧小写归一（配额族同一条规则）")
		require.Equal(t, http.StatusTooManyRequests, status)
	})

	t.Run("过载族/计划未含/未知拼写不在表内", func(t *testing.T) {
		// 这些码换号有意义，但语义不是「配额/限流」（过载 = 端点坏了；计划未含 =
		// 换模型/升级计划才行；`*access_program*` = 计划未开通）⇒ 必须留在 5xx 现状。
		for _, code := range []string{
			"server_is_overloaded", "overloaded", "usage_not_included",
			"model_not_found", "access_program_not_enabled",
			// 大小写归一只是 `strings.ToLower`：它不会把驼峰拆成 snake
			// （`ratelimitexceeded` ≠ `rate_limit_exceeded`）⇒ 驼峰写法不是任何
			// 码表键的变体，仍属未知码。别把这一行当成「大写变体忘了翻转」而删掉：
			// 删了它，下一个人就会以为码表认驼峰写法。
			"RateLimitExceeded",
		} {
			status, ok := UpstreamStatusFrom(code, "")
			require.False(t, ok, "码 %q 不得进表（过载/计划未含/非码表拼写）", code)
			require.Zero(t, status, "未命中时不得返回任意状态：%q", code)
		}
	})

	t.Run("空码/未知码 ⇒ (0,false)", func(t *testing.T) {
		for _, code := range []string{"", "no_such_code", "request_too_large"} {
			status, ok := UpstreamStatusFrom(code, "")
			require.False(t, ok, "码 %q 不在表内", code)
			require.Zero(t, status)
		}
	})
}

// TestQuotaCodes 枚举访问器（D5 的跨仓门禁数据源）：返回**副本**、内容 = SDK 配额族、
// 顺序稳定（字典序），且调用方改写返回值不影响下一次调用。
func TestQuotaCodes(t *testing.T) {
	got := QuotaCodes()
	require.ElementsMatch(t, upstreamQuotaCodes, got, "转发的键集必须与 SDK 配额族逐码相同")
	require.Len(t, got, len(upstreamQuotaCodes))
	require.IsIncreasing(t, got, "顺序必须是字典序（map 声明序编译期不可依赖）")

	// 副本语义：改写第一次的返回值，第二次调用必须不受影响。期望值用**字面量排序**
	// 得到（不是"再取一次再比对"——那是同源重言：若 SDK 返回的是包级切片本身，
	// 两次取到的就是同一块内存，改动会同时出现在两侧而恒绿）。
	want := append([]string{}, upstreamQuotaCodes...)
	sort.Strings(want)
	first := QuotaCodes()
	require.NotEmpty(t, first)
	first[0] = "tampered"
	require.Equal(t, want, QuotaCodes(), "QuotaCodes 必须返回副本")
}

// TestUpstreamStatusFromDelegatesToSDK 只比对 code 通道与 SDK 的 (状态, 命中)。
func TestUpstreamStatusFromDelegatesToSDK(t *testing.T) {
	codes := []string{
		"server_is_overloaded", "overloaded", "usage_not_included", "model_not_found",
		"access_program_not_enabled", "RateLimitExceeded", "", "no_such_code", "request_too_large", "error",
		"Context_Length_Exceeded", "Rate_Limit_Exceeded", "Usage_Limit_Reached",
	}
	codes = append(codes, upstreamInputCodes...)
	codes = append(codes, upstreamQuotaCodes...)
	for _, code := range codes {
		wantStatus, wantOK := codexsdk.UpstreamStatusForCode(code)
		gotStatus, gotOK := UpstreamStatusFrom(code, "")
		require.Equal(t, wantOK, gotOK, "码 %q 的命中与否必须与 SDK 一致", code)
		require.Equal(t, wantStatus, gotStatus, "码 %q 的状态必须与 SDK 一致", code)
	}
}

// upstreamExhaustionCodes 耗尽族码集（SDK `quotaExhaustionCodes` 的**断言副本**）：
var upstreamExhaustionCodes = []string{
	"subscription_sharing_usage_limit_exceeded",
	"usage_limit_reached",
	"insufficient_quota",
	"billing_hard_limit_reached",
}

func TestQuotaExhaustionCodes(t *testing.T) {
	got := codexsdk.QuotaExhaustionCodes()
	require.ElementsMatch(t, upstreamExhaustionCodes, got, "SDK 耗尽族键集必须与既有形状相同")
	require.IsIncreasing(t, got, "顺序必须是字典序（与 QuotaCodes 同一口径）")

	t.Run("与配额族构成划分", func(t *testing.T) {
		quota := QuotaCodes()
		for _, code := range got {
			require.Contains(t, quota, code, "耗尽码 %q 必须也在配额族里（耗尽 ⊂ 配额）", code)
		}
		require.Len(t, got, 4, "耗尽 4 + 普通限流 4 = 配额族 8（划分，不交不重）")
		require.Len(t, quota, len(got)+4, "普通限流码的数量由划分关系钉住")
	})

	t.Run("判据", func(t *testing.T) {
		for _, code := range got {
			require.Equal(t, code, QuotaReason(code, ""), "耗尽码 %q 必须判真", code)
		}
		require.Equal(t, "usage_limit_reached", QuotaReason("Usage_Limit_Reached", ""), "大小写不敏感（判据在 SDK）")
		for _, code := range []string{"rate_limit", "rate_limit_exceeded", "rate_limit_error", "too_many_requests"} {
			require.Empty(t, QuotaReason(code, ""), "普通限流码 %q 不是耗尽（恢复只有秒级）", code)
		}
		for _, code := range []string{"", "no_such_code", "usage_not_included", "server_is_overloaded"} {
			require.Empty(t, QuotaReason(code, ""), "%q 不属于耗尽族", code)
		}
	})
}

// TestUpstreamStatusFrom 先查 code，未命中时只允许 typ 承载耗尽码。
func TestUpstreamStatusFrom(t *testing.T) {
	t.Run("未知 code 回退到耗尽族 typ", func(t *testing.T) {
		require.Equal(t, http.StatusTooManyRequests, mustStatusFrom(t, "no_such_code", "usage_limit_reached"))
	})

	t.Run("typ 通道只认耗尽族", func(t *testing.T) {
		for _, typ := range upstreamExhaustionCodes {
			status, ok := UpstreamStatusFrom("", typ)
			require.True(t, ok, "耗尽码 %q 落在 error.type 上必须命中", typ)
			require.Equal(t, http.StatusTooManyRequests, status, "等价状态取自码表本身（不写 429 字面量）")
		}
		require.Equal(t, http.StatusTooManyRequests, mustStatusFrom(t, "", "Usage_Limit_Reached"),
			"大小写不敏感")

		// 反例（能力边界）：`error.type` 不是可靠的分档源，回退只覆盖有实证承载形状的
		// 耗尽族。普通限流码落在 typ 上 ⇒ 未命中，调用方退回 BASE 的 5xx 口径。
		for _, typ := range []string{"rate_limit", "rate_limit_exceeded", "rate_limit_error", "too_many_requests", "subscription_sharing_unsupported_capability"} {
			_, ok := UpstreamStatusFrom("", typ)
			require.False(t, ok, "普通限流码 %q 落在 error.type 上不参与归因", typ)
		}
	})

	t.Run("code 优先于 typ", func(t *testing.T) {
		// 两者都在表里时以 `code` 为准：`code` 是"具体类别"，`typ` 只是承载退化形态。
		status, ok := UpstreamStatusFrom("context_length_exceeded", "usage_limit_reached")
		require.True(t, ok)
		require.Equal(t, http.StatusBadRequest, status, "code 命中即不再看 typ")
	})

	t.Run("都未命中 ⇒ (0,false)", func(t *testing.T) {
		for _, tc := range [][2]string{{"", ""}, {"", "error"}, {"no_such_code", "server_is_overloaded"}} {
			status, ok := UpstreamStatusFrom(tc[0], tc[1])
			require.False(t, ok, "code=%q typ=%q 不得命中", tc[0], tc[1])
			require.Zero(t, status, "未命中不得返回任意状态")
		}
	})
}

// mustStatusFrom 取状态或直接失败（表驱动里的读写便利）。
func mustStatusFrom(t *testing.T, code, typ string) int {
	t.Helper()
	status, ok := UpstreamStatusFrom(code, typ)
	require.True(t, ok, "code=%q typ=%q 必须命中码表", code, typ)
	return status
}
