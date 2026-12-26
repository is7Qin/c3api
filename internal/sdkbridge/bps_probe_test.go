// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	bpssdk "github.com/is7Qin/bps-sdk"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egress"
)

func bpsProbeFixture(t *testing.T, resp func(*http.Request) *http.Response) (*BPS, *egress.Client) {
	t.Helper()
	hc := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return resp(req), nil
	})}
	return directBPS(t, bpsCredential(t), hc.Transport, nil)
}

func bpsProbeSSE(output string) *http.Response {
	body := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r-1\",\"status\":\"completed\",\"output\":" + output + "}}\n\n"
	return &http.Response{
		StatusCode: http.StatusOK, Status: "200 OK",
		Header: http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:   io.NopCloser(strings.NewReader(body)),
	}
}

func bpsProbeError(status int, code string) *http.Response {
	return &http.Response{
		StatusCode: status, Status: http.StatusText(status),
		Header: http.Header{"Content-Type": []string{"application/json"}},
		Body:   io.NopCloser(strings.NewReader(`{"error":{"code":"` + code + `","message":"nope"}}`)),
	}
}

func TestBPSProbeAccountSuccess(t *testing.T) {
	adapter, eg := bpsProbeFixture(t, func(*http.Request) *http.Response {
		return bpsProbeSSE(`[{"type":"message","content":[{"type":"output_text","text":"pong"}]},{"type":"reasoning","content":[{"type":"reasoning_text","text":"hidden"}]}]`)
	})
	res, err := adapter.ProbeAccount(context.Background(), BPSProbeRequest{
		Credential: bpsCredential(t), Egress: eg, Format: domain.FormatOpenAIResponses,
		RequestedModel: "gpt-5.6-sol", UpstreamModel: "gpt-5.6-sol", Input: "ping",
	})
	require.NoError(t, err)
	require.True(t, res.Success)
	require.Equal(t, "pong", res.OutputPreview)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Equal(t, "gpt-5.6-sol", res.UpstreamModel)
	require.Empty(t, res.Detail)
}

func TestBPSProbeAccountMapsFailures(t *testing.T) {
	cred := bpsCredential(t)
	t.Run("auth", func(t *testing.T) {
		adapter, eg := bpsProbeFixture(t, func(*http.Request) *http.Response {
			return bpsProbeError(http.StatusUnauthorized, "invalid_api_key")
		})
		res, err := adapter.ProbeAccount(context.Background(), BPSProbeRequest{Credential: cred, Egress: eg, Format: domain.FormatOpenAIResponses, UpstreamModel: "m", Input: "x"})
		require.NoError(t, err)
		require.False(t, res.Success)
		require.Equal(t, domain.ProbeErrorUpstreamAuth, res.Error)
		require.Equal(t, "invalid_api_key", res.Detail)
		require.Equal(t, http.StatusUnauthorized, res.StatusCode)
	})
	t.Run("rate_limit", func(t *testing.T) {
		adapter, eg := bpsProbeFixture(t, func(*http.Request) *http.Response {
			return bpsProbeError(http.StatusTooManyRequests, "rate_limit_exceeded")
		})
		res, err := adapter.ProbeAccount(context.Background(), BPSProbeRequest{Credential: cred, Egress: eg, Format: domain.FormatOpenAIResponses, UpstreamModel: "m", Input: "x"})
		require.NoError(t, err)
		require.Equal(t, domain.ProbeErrorUpstreamRateLimit, res.Error)
	})
	t.Run("no_usable_output", func(t *testing.T) {
		adapter, eg := bpsProbeFixture(t, func(*http.Request) *http.Response {
			return bpsProbeSSE(`[]`)
		})
		res, err := adapter.ProbeAccount(context.Background(), BPSProbeRequest{Credential: cred, Egress: eg, Format: domain.FormatOpenAIResponses, UpstreamModel: "m", Input: "x"})
		require.NoError(t, err)
		require.Equal(t, domain.ProbeErrorNoUsableOutput, res.Error)
		require.False(t, res.Success)
	})
	t.Run("reasoning_only", func(t *testing.T) {
		body := `[{"type":"reasoning","content":[{"type":"reasoning_text","text":"hidden"}]}]`
		adapter, eg := bpsProbeFixture(t, func(*http.Request) *http.Response {
			return bpsProbeSSE(body)
		})
		res, err := adapter.ProbeAccount(context.Background(), BPSProbeRequest{Credential: cred, Egress: eg, Format: domain.FormatOpenAIResponses, UpstreamModel: "m", Input: "x"})
		require.NoError(t, err)
		require.Equal(t, domain.ProbeErrorNoUsableOutput, res.Error)
	})
}

func TestBPSHealthProbeDoesNotReportFatal(t *testing.T) {
	for _, stage := range []string{"prepare", "catalog"} {
		t.Run(stage, func(t *testing.T) {
			var failures int
			var firstMethod string
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if firstMethod == "" {
					firstMethod = req.Method // 401 后 SDK 还可能刷新；所有请求均由本地替身响应。
				}
				return bpsProbeError(http.StatusUnauthorized, "invalid_api_key"), nil
			})
			cred := bpsCredential(t)
			cred.FailureEpoch, cred.BPSAuthEpoch = 5, 2
			if stage == "prepare" {
				cred.OAuthToken = "not-a-jwt"
			}
			adapter, eg := directBPS(t, cred, rt, func(CredentialFailure) { failures++ })
			err := adapter.Probe(context.Background(), cred, eg)
			require.Error(t, err)
			require.Equal(t, BPSFailureAccountFatal, ClassifyBPSFailure(err).Kind)
			if stage == "catalog" {
				require.Equal(t, http.MethodGet, firstMethod)
			} else {
				require.Empty(t, firstMethod)
			}
			require.Zero(t, failures, "携带真实 K/E 的访问探测不得上报账号判死")
		})
	}
}

func TestBPSProbeDoesNotMutateAccount(t *testing.T) {
	t.Run("probe_401", func(t *testing.T) {
		var failures int
		rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return bpsProbeError(http.StatusUnauthorized, "invalid_api_key"), nil
		})
		adapter, eg := directBPS(t, bpsCredential(t), rt, func(CredentialFailure) { failures++ })
		_, err := adapter.ProbeAccount(context.Background(), BPSProbeRequest{
			Credential: bpsCredential(t), Egress: eg, Format: domain.FormatOpenAIResponses, UpstreamModel: "m", Input: "x",
		})
		require.NoError(t, err)
		require.Zero(t, failures, "probe 401 must not write failed_at")
	})

	t.Run("prepare_claim_mismatch", func(t *testing.T) {
		var failures int
		bad := bpsCredential(t)
		bad.OAuthToken = "not-a-jwt"
		rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return bpsHTTPResponse(), nil
		})
		adapter, eg := directBPS(t, bpsCredential(t), rt, func(CredentialFailure) { failures++ })
		_, err := adapter.ProbeAccount(context.Background(), BPSProbeRequest{
			Credential: bad, Egress: eg, Format: domain.FormatOpenAIResponses, UpstreamModel: "m", Input: "x",
		})
		require.Error(t, err)
		require.Zero(t, failures, "Prepare credential error must not write failed_at")
	})

	t.Run("shared_auth_across_transports", func(t *testing.T) {
		cred := bpsCredential(t)
		adapter, eg := directBPS(t, cred, http.DefaultTransport, nil)
		p1 := prepareBPS(t, adapter, cred, eg, domain.FormatOpenAIResponses)
		p2 := prepareBPS(t, adapter, cred, eg, domain.FormatOpenAIResponsesWS)
		require.NotSame(t, p1.client, p2.client)
		require.Same(t, p1.entry.auth, p2.entry.auth)
	})
}

func TestBPSProbeFailure(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"policy", &bpssdk.PolicyError{APIError: bpssdk.APIError{Status: http.StatusForbidden}}, domain.ProbeErrorUpstreamRejected},
		{"model_denied", &bpssdk.ModelDeniedError{APIError: bpssdk.APIError{Status: http.StatusForbidden}}, domain.ProbeErrorUpstreamRejected},
		{"quota", &bpssdk.QuotaError{APIError: bpssdk.APIError{Status: http.StatusTooManyRequests}}, domain.ProbeErrorUpstreamRateLimit},
		{"rate_limit", &bpssdk.RateLimitError{APIError: bpssdk.APIError{Status: http.StatusTooManyRequests}}, domain.ProbeErrorUpstreamRateLimit},
		{"local_reject", bpssdk.ErrModelNotAllowed, domain.ProbeErrorRequestFailed},
		{"idle_timeout", bpssdk.ErrStreamIdleTimeout, domain.ProbeErrorTimedOut},
		{"incomplete", bpssdk.ErrStreamIncomplete, domain.ProbeErrorStreamFailed},
		{"ambiguous", &bpssdk.AmbiguousCommitError{APIError: bpssdk.APIError{Status: http.StatusBadGateway}}, domain.ProbeErrorUpstream},
		{"transport_undispatched", &bpssdk.TransportError{Err: errors.New("dial")}, domain.ProbeErrorRequestFailed},
		{"transport_dispatched", &bpssdk.TransportError{Err: errors.New("read"), Dispatched: true}, domain.ProbeErrorUpstream},
		{"too_large", bpssdk.ErrResponseTooLarge, domain.ProbeErrorBodyTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := bpsProbeResult(tc.err, BPSResult{}, BPSProbeRequest{Format: domain.FormatOpenAIResponses})
			require.Equal(t, tc.want, res.Error)
			require.False(t, res.Success)
		})
	}
}

func TestBPSProbeTransportUsesTemplate(t *testing.T) {
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return bpsHTTPResponse(), nil
	})
	adapter, eg := directBPS(t, bpsCredential(t), rt, nil)
	// Probe ignores Format for transport: a ws-format probe on a default ("") template
	// must build the HTTP client, not a second WS one.
	p, err := adapter.Prepare(context.Background(), BPSRequestSource{
		Credential: bpsCredential(t), Format: domain.FormatOpenAIResponsesWS, Egress: eg, Probe: true,
	})
	require.NoError(t, err)
	defer p.Close()
	require.Equal(t, BPSTransportHTTP, p.transport)
}

func TestBPSProfileBucketsKeepSharedAuth(t *testing.T) {
	cred := bpsCredential(t)
	adapter, eg := directBPS(t, cred, http.DefaultTransport, nil)
	p := prepareBPS(t, adapter, cred, eg, domain.FormatOpenAIResponses)
	other := cred
	other.BPSProfile = validBPSProfile(t)
	q := prepareBPS(t, adapter, other, eg, domain.FormatOpenAIResponses)
	require.NotSame(t, p.client, q.client)
	require.Same(t, p.entry.auth, q.entry.auth)
	require.Same(t, p.client, prepareBPS(t, adapter, cred, eg, domain.FormatOpenAIResponses).client)
}

func TestBPSProbeReturnsBorrow(t *testing.T) {
	cred := bpsCredential(t)
	adapter, eg := directBPS(t, cred, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			return catalogHTTPResponse(), nil
		}
		return bpsProbeSSE(`[]`), nil
	}), nil)
	p := prepareBPS(t, adapter, cred, eg, domain.FormatOpenAIResponses)
	require.NoError(t, p.Close())
	require.NoError(t, adapter.Probe(t.Context(), cred, eg))
	_, err := adapter.ProbeAccount(t.Context(), BPSProbeRequest{Credential: cred, Egress: eg, UpstreamModel: "m", Input: "hi"})
	require.NoError(t, err)
	require.NoError(t, adapter.Close())
	require.Empty(t, adapter.table.owners, "both probes must have returned their borrows")
	_, err = p.client.Responses(t.Context(), []byte(`{"model":"m","input":"hi"}`))
	require.ErrorIs(t, err, bpssdk.ErrClientClosed)
}
