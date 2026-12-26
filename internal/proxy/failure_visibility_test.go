// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// Observe the same failure on the wire, in the final log and in the dispatch log.
func serveVisibility(t *testing.T, url, body string, transport domain.CodexResponsesTransport, rule *domain.Rule, remove bool) (*httptest.ResponseRecorder, *domain.UsageLog) {
	t.Helper()
	local := newProxyOfficialRewriteTransportWithAssert(t, url)
	var f *retryFixture
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		res, err := local.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		if remove { // publish the empty view between dispatch and classification
			groups, err := f.sched.Loader().LoadGroupsAccounts(t.Context())
			require.NoError(t, err)
			delete(groups, 10)
			f.reload(t)
			pinWSRoute(f.Proxy)
			_, ok := f.sched.Runtime(1)
			require.False(t, ok)
		}
		if res.StatusCode == http.StatusSwitchingProtocols {
			res.Body = &replayWriteBarrier{ReadWriteCloser: res.Body.(io.ReadWriteCloser), skipPrewarm: true, closeBeforeWrite: true}
		}
		return res, nil
	})
	proxy := &domain.Proxy{ID: 7, Scheme: domain.ProxySchemeSOCKS5, Host: "127.0.0.1", Port: 1080, Enabled: true}
	var rules []domain.Rule
	if rule != nil {
		rules = []domain.Rule{*rule}
	}
	f = newRetryFixtureWithProxy(t, rt, transport, 1, proxy, rules...)
	w := f.serve(contResponsesReq(body))
	us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	require.Empty(t, us)
	require.Len(t, es, 1)
	row := es[0]
	require.NotNil(t, row.ErrorMessage)
	attempts := f.attempts.snapshot()
	require.Len(t, attempts, 1)
	require.Equal(t, row.RequestID, attempts[0].RequestID)
	require.Equal(t, row.ErrorMessage, attempts[0].ErrorMessage)
	return w, row
}

func TestFailureVisibility(t *testing.T) {
	pass := &domain.Rule{Name: "pass", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("network")}}
	custom := *pass
	custom.When.ErrorMessageContains = new("proxy_id=7") // rules still see the diagnostic
	custom.Then = domain.RuleThen{ResponseCode: new(503), CustomMessage: new("temporarily unavailable")}
	noMatch := *pass
	noMatch.When.Kind = new("429")
	for _, tc := range []struct {
		name   string
		rule   *domain.Rule
		status int
		want   string
	}{
		{"seed", nil, 502, "Upstream request failed"},
		{"pass", pass, 502, "Upstream request failed"},
		{"custom", &custom, 503, "temporarily unavailable"},
		{"no_match", &noMatch, 502, "upstream rejected request"},
		{"removed", pass, 502, "upstream rejected request"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				up, ws := newCodexWSUpstream(t, nil, 0)
				body := replayAggregate
				if stream {
					body = retryRequest
				}
				w, row := serveVisibility(t, up.URL, body, domain.CodexResponsesTransportWS, tc.rule, tc.name == "removed")
				require.Len(t, ws.prewarmsSnapshot(), 1)
				require.Empty(t, ws.framesSnapshot())
				require.Zero(t, row.StatusCode)
				require.Equal(t, domain.ErrNetwork, row.ErrorType)
				requireCommitState(t, row, CommitNotSent)
				require.Contains(t, *row.ErrorMessage, net.ErrClosed.Error())
				require.Contains(t, *row.ErrorMessage, "proxy_id=7 socks5://127.0.0.1:1080")
				wire := w.Body.String()
				require.NotContains(t, wire, "proxy_id=")
				require.NotContains(t, wire, "codexsdk:")
				require.Equal(t, tc.status, w.Code)
				require.JSONEq(t, fmt.Sprintf(`{"error":{"type":"upstream_error","message":%q}}`, tc.want), wire)
			})
		}
	}

	const rejection = `{"error":{"message":"forbidden by upstream"}}`
	allow403 := &domain.Rule{Name: "pass-403", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: new(403)}}
	for _, tc := range []struct {
		name   string
		rule   *domain.Rule
		status int
	}{
		{"default", nil, 502}, {"allowed", allow403, 403}, {"removed", allow403, 502},
	} {
		t.Run("403/"+tc.name, func(t *testing.T) {
			up, _ := newPatchUpstream(t, 403, rejection)
			w, row := serveVisibility(t, up.URL, replayAggregate, domain.CodexResponsesTransportHTTP, tc.rule, tc.name == "removed")
			require.Equal(t, 403, row.StatusCode)
			require.Equal(t, rejection, *row.ErrorMessage)
			require.Equal(t, tc.status, w.Code)
			if tc.status == 403 {
				require.Equal(t, rejection, w.Body.String())
			} else {
				require.Equal(t, "upstream rejected request", gjsonString(w.Body.Bytes(), "error.message"))
				require.NotContains(t, w.Body.String(), "forbidden by upstream")
			}
		})
	}

	t.Run("zero status discards payload and previous rejection", func(t *testing.T) {
		up, _ := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
			preDeliveryReply{status: 503, body: rejection},
			preDeliveryReply{status: 200, body: sseData("error", `{"type":"error","error":{"message":"private payload"}}`)})
		f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportHTTP, 2, false, *pass)
		w := f.serve(contResponsesReq(retryRequest))
		row := f.drain(t, 2, 0)
		require.NotNil(t, row.ErrorMessage)
		require.Contains(t, *row.ErrorMessage, "private payload")
		require.Equal(t, 502, w.Code)
		require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream request failed"}}`, w.Body.String())
	})
}
