// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"
)

const (
	reviewCode  = `subscription_sharing_user_not_eligible`
	reviewError = `{"code":"` + reviewCode + `","type":"invalid_request_error"}`
	review403   = `{"error":{"code":"` + reviewCode + `","type":"invalid_request_error","param":null,"message":"private-upstream"}}`
)

type reviewHTTPBody struct {
	*strings.Reader
	endErr        error
	reads, closes int
}

func (b *reviewHTTPBody) Read(p []byte) (int, error) {
	b.reads++
	n, err := b.Reader.Read(p)
	if err == io.EOF && b.endErr != nil {
		return n, b.endErr
	}
	return n, err
}

func (b *reviewHTTPBody) Close() error { b.closes++; return nil }

func TestSIWCReviewHTTP(t *testing.T) {
	const minimal = `{"error":` + reviewError + `}`
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		confirm bool
	}{
		{"fixture_without_content_type", 403, review403, true},
		{"minimal", 403, minimal, true},
		{"optional_members", 403, `{"type":"error","status":403,"error":{"param":"x","code":"` + reviewCode + `","type":"invalid_request_error"}}`, true},
		{"uppercase_code", 403, strings.ReplaceAll(minimal, reviewCode, strings.ToUpper(reviewCode)), true},
		{"exact_limit", 403, review403 + strings.Repeat(" ", 65536-len(review403)), true},
		{"oversized_valid_prefix", 403, review403 + strings.Repeat(" ", 70000), false},
		{"read_error_after_valid_body", 403, review403, false},
		{"wrong_length", 403, review403, false},
		{"wrong_header_length", 403, review403, false},
		{"unknown_length", 403, review403, true},
		{"truncated", 403, minimal[:len(minimal)-1], false},
		{"trailing", 403, minimal + `{}`, false},
		{"array", 403, `[` + minimal + `]`, false},
		{"escaped_duplicate", 403, `{"error":` + reviewError + `,"err\u006fr":` + reviewError + `}`, false},
		{"conflicting_duplicate", 403, strings.ReplaceAll(minimal, `"type"`, `"\u0063ode":"other","type"`), false},
		{"duplicate_type", 403, strings.ReplaceAll(minimal, `"type"`, `"type":"invalid_request_error","type"`), false},
		{"unknown_inner", 403, strings.ReplaceAll(minimal, `"type"`, `"Type":null,"type"`), false},
		{"unknown_outer", 403, `{"error":` + reviewError + `,"code":"other"}`, false},
		{"wrong_status", 403, `{"error":` + reviewError + `,"status":429}`, false},
		{"null_status", 403, `{"error":` + reviewError + `,"status":null}`, false},
		{"fraction_status", 403, `{"error":` + reviewError + `,"status":403.0}`, false},
		{"string_status", 403, `{"error":` + reviewError + `,"status":"403"}`, false},
		{"wrong_outer_type", 403, `{"error":` + reviewError + `,"type":"response.failed"}`, false},
		{"null_type", 403, `{"error":` + reviewError + `,"type":null}`, false},
		{"wrong_inner_type", 403, strings.ReplaceAll(minimal, "invalid_request_error", "other"), false},
		{"missing_type", 403, `{"error":{"code":"` + reviewCode + `"}}`, false},
		{"null_message", 403, strings.ReplaceAll(review403, `"private-upstream"`, "null"), false},
		{"invalid_utf8", 403, strings.ReplaceAll(review403, "private-upstream", "\xff"), false},
		{"wrong_param", 403, strings.ReplaceAll(review403, "null", "false"), false},
		{"empty_code", 403, strings.ReplaceAll(review403, reviewCode, ""), false},
		{"same_message_only", 403, `{"error":{"message":"` + reviewCode + `","type":"invalid_request_error"}}`, false},
		{"other_fatal", 403, strings.ReplaceAll(review403, reviewCode, "deactivated_workspace"), false},
		{"generic", 403, `{"error":{"code":"access_denied","type":"invalid_request_error"}}`, false},
		{"upgrade", 101, review403, false},
		{"no_read_on_success", 200, "event: error\ndata: " + review403 + "\n\n", false},
		{"redirect", 307, review403, false},
		{"unauthorized", 401, review403, false},
		{"rate_limited", 429, review403, false},
		{"server_error", 503, review403, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &reviewHTTPBody{Reader: strings.NewReader(tc.body)}
			posts := 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				posts++
				resp := &http.Response{Request: r, StatusCode: tc.status, Header: make(http.Header), Body: body, ContentLength: int64(len(tc.body))}
				switch tc.name {
				case "redirect":
					resp.Header.Set("Location", "https://redirect.invalid/")
				case "read_error_after_valid_body":
					body.endErr = io.ErrUnexpectedEOF
				case "wrong_length":
					resp.ContentLength++
				case "wrong_header_length":
					resp.Header.Set("Content-Length", "0")
				case "unknown_length", "oversized_valid_prefix", "upgrade":
					resp.ContentLength = -1
				}
				return resp, nil
			})
			status, got := checkSIWCEligibility(t.Context(), rt, "dummy", "test-model")
			require.Equal(t, 1, posts)
			require.Equal(t, 1, body.closes)
			require.LessOrEqual(t, len(tc.body)-body.Len(), 65537)
			if tc.status != http.StatusForbidden {
				require.Zero(t, body.reads)
			}
			require.Equal(t, tc.status, status)
			require.Equal(t, tc.confirm, got != nil)
			if tc.confirm {
				require.Equal(t, &codexsdk.AccountDisabledError{StatusCode: 403, Kind: codexsdk.AccountTerminalIneligible}, got)
			}
		})
	}
}

func TestSIWCReviewHTTPRequest(t *testing.T) {
	var sessions []string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "https://api.openai.com/v1/responses", r.URL.String())
		require.Equal(t, "Bearer dummy", headerValue(r.Header, "authorization"))
		require.Empty(t, headerValue(r.Header, "Chatgpt-Account-Id"))
		session := headerValue(r.Header, "session_id")
		require.NotEmpty(t, session)
		require.Equal(t, session, headerValue(r.Header, "x-client-request-id"))
		sessions = append(sessions, session)
		payload, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.JSONEq(t, `{"model":"m\"\n\\x","input":[{"role":"user","content":[{"type":"input_text","text":"Reply only OK."}]}],"max_output_tokens":64,"stream":true,"store":false}`, string(payload))
		return &http.Response{Request: r, StatusCode: 200, Body: http.NoBody}, nil
	})
	for range 2 {
		status, got := checkSIWCEligibility(t.Context(), rt, "dummy", "m\"\n\\x")
		require.Equal(t, 200, status)
		require.Nil(t, got)
	}
	require.Len(t, sessions, 2)
	require.NotEqual(t, sessions[0], sessions[1])
}

func TestSIWCReviewHTTPLockedPOST(t *testing.T) {
	calls := 0
	base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{Request: r, StatusCode: 200, Body: http.NoBody}, nil
	})
	post, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.openai.com/v1/responses", nil)
	require.NoError(t, err)
	for _, alter := range []func(*http.Request){
		func(r *http.Request) { r.Method = http.MethodGet },
		func(r *http.Request) { r.Host = "elsewhere.invalid" },
		func(r *http.Request) { r.URL.Path = "/v1/other" },
		func(r *http.Request) { r.Response = &http.Response{StatusCode: 307} },
	} {
		req := post.Clone(t.Context())
		alter(req)
		_, err := (&siwcReviewTransport{base: base}).RoundTrip(req)
		require.Error(t, err)
	}
	require.Zero(t, calls)
	wire := &siwcReviewTransport{base: base}
	resp, err := wire.RoundTrip(post)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	_, err = wire.RoundTrip(post)
	require.Error(t, err)
	require.Equal(t, 1, calls)
}

func TestSIWCReviewHTTPRequiresDirectMatchingEvidence(t *testing.T) {
	wire := siwcReviewTransport{status: 403, raw: []byte(review403)}
	err := codexsdk.AccountDisabledError{StatusCode: 403, Kind: codexsdk.AccountTerminalIneligible, Detail: reviewCode, Raw: []byte(review403)}
	require.NotNil(t, wire.confirmed(&err))
	require.Nil(t, wire.confirmed(fmt.Errorf("wrapped: %w", &err)))
	err.StatusCode = 401
	require.Nil(t, wire.confirmed(&err))
	err.StatusCode = 403
	err.Raw = append(err.Raw, ' ')
	require.Nil(t, wire.confirmed(&err), "the SDK must attest the exact bytes read")
	err.Raw = wire.raw
	err.Detail = "not_the_wire_code"
	require.Nil(t, wire.confirmed(&err))
	err.Detail = "ſ" + reviewCode[1:]
	require.Nil(t, wire.confirmed(&err), "a non-ASCII SDK detail cannot witness an ASCII code")
	err.Detail = reviewCode
	wire.raw = []byte(strings.Replace(review403, reviewCode, "ſ"+reviewCode[1:], 1))
	err.Raw = wire.raw
	require.Nil(t, wire.confirmed(&err), "Unicode simple folding is not ASCII folding")
}

func TestSIWCReviewHTTPTransportError(t *testing.T) {
	past := &codexsdk.AccountDisabledError{StatusCode: 403, Kind: codexsdk.AccountTerminalIneligible, Detail: reviewCode, Raw: []byte(review403)}
	for _, err := range []error{context.DeadlineExceeded, io.ErrUnexpectedEOF, past, fmt.Errorf("wrapped: %w", past)} {
		status, got := checkSIWCEligibility(t.Context(), roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, err }), "dummy", "m")
		require.Zero(t, status)
		require.Nil(t, got)
	}
}
