// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	bpssdk "github.com/is7Qin/bps-sdk"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egress"
)

func bpsRedisClient(t *testing.T) *redis.Client {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestBPSLoginGeneratesSDKProfile(t *testing.T) {
	raw, err := NewBPSLogin(nil).GenerateProfile()
	require.NoError(t, err)
	var profile bpssdk.DeviceProfile
	require.NoError(t, json.Unmarshal(raw, &profile))
	require.NoError(t, profile.Validate())
	require.NotEmpty(t, profile.ProfileID)
	require.NotEmpty(t, profile.BPSDeviceID)
}

func validBPSProfile(t *testing.T) []byte {
	t.Helper()
	p, err := bpssdk.GenerateDeviceProfile(bpssdk.ProfileSeed{
		Browser: bpssdk.BrowserProfile{
			Name: "edge", Major: 157,
			UserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/157.0.0.0 Safari/537.36 Edg/157.0.4341.46",
			UABrands:  "Not(A:Brand,Chromium,Microsoft Edge",
			SecCHUA:   `"Not(A:Brand";v="99", "Chromium";v="157", "Microsoft Edge";v="157"`,
		},
		Office: bpssdk.OfficeProfile{Host: "Excel", Platform: "PC", Version: "16.0.20527.20196"},
		Locale: "en-US", AcceptLanguage: "en-US,en;q=0.9", Timezone: "America/New_York",
		Persona: "us-en", Sanitized: true,
	})
	require.NoError(t, err)
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	return raw
}

func bpsJWT(accountID string) string {
	return bpsJWTWithExpiry(accountID, 4102444800)
}

func bpsJWTWithExpiry(accountID string, expiry int64) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + enc([]byte(`{"chatgpt_account_id":"`+accountID+`","exp":`+fmt.Sprint(expiry)+`}`)) + ".sig"
}

func bpsCredential(t *testing.T) domain.AccountCredential {
	return domain.AccountCredential{
		AccountID: 42, CredentialType: credential.TypeBPS, IdentityRevision: 9,
		CodexAccountID: "upstream-acct", OAuthToken: bpsJWT("upstream-acct"),
		OAuthRefreshToken: "refresh-token", BPSProfile: validBPSProfile(t),
	}
}

func bpsRetain(cred domain.AccountCredential, members ...*egress.Client) domain.AccountResourceDirective {
	return retainFrom(cred, 1, 1, members...)
}

func configuredBPS(t *testing.T, rdb *redis.Client, pool *egress.Pool, failure FailureHandler, ds ...domain.AccountResourceDirective) *BPS {
	t.Helper()
	table := NewBPSClientTable(pool)
	require.Equal(t, domain.ResourceInstalled, table.ApplyBatch(domain.ResourceBatch{Gen: 1, Directives: ds}))
	a := NewBPSWithTable(rdb, table, failure)
	t.Cleanup(func() { require.NoError(t, a.Close()) })
	return a
}

func directBPS(t *testing.T, cred domain.AccountCredential, rt http.RoundTripper, failure FailureHandler) (*BPS, *egress.Client) {
	t.Helper()
	pool := egress.NewPool(&http.Client{Transport: rt})
	return configuredBPS(t, bpsRedisClient(t), pool, failure, bpsRetain(cred, pool.Direct())), pool.Direct()
}

func TestBPSPrepareSharesClientAndEvictsFatalGeneration(t *testing.T) {
	var failures []CredentialFailure
	cred := bpsCredential(t)
	adapter, eg := directBPS(t, cred, http.DefaultTransport, func(ev CredentialFailure) { failures = append(failures, ev) })
	p1 := prepareBPS(t, adapter, cred, eg, domain.FormatOpenAIResponses)
	p2 := prepareBPS(t, adapter, cred, eg, domain.FormatOpenAIResponses)
	require.Same(t, p1.client, p2.client, "same account/K/profile/egress shares TokenAuth singleflight")
	p1.report(&bpssdk.AuthFatalError{APIError: bpssdk.APIError{Status: http.StatusUnauthorized, Class: bpssdk.ClassAuthFatal}})
	require.Len(t, failures, 1)
	p3 := prepareBPS(t, adapter, cred, eg, domain.FormatOpenAIResponses)
	require.NotSame(t, p1.client, p3.client, "fatal evicts poisoned client so recovery at same K can rebuild")
	p3.report(&bpssdk.AuthFatalError{APIError: bpssdk.APIError{Status: http.StatusUnauthorized, Class: bpssdk.ClassAuthFatal}})
	require.Len(t, failures, 2, "new cache generation can report a later fatal after recovery")
	require.NoError(t, adapter.Close())
}

func prepareBPS(t *testing.T, adapter *BPS, cred domain.AccountCredential, eg *egress.Client, format domain.RequestFormat) *BPSPrepared {
	t.Helper()
	p, err := adapter.Prepare(t.Context(), BPSRequestSource{Credential: cred, Format: format, Egress: eg})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	return p
}

func TestApplyBatchBPSMembership(t *testing.T) {
	pool, primary, backup := bpsTestPool()
	cred := bpsCredential(t)
	ordinary := cred
	ordinary.CredentialType = credential.TypeCodexOAuth
	adapter := configuredBPS(t, bpsRedisClient(t), pool, nil, retainFrom(ordinary, 1, 1, primary, backup))
	table := adapter.table
	source := BPSRequestSource{Credential: cred, Egress: primary, Format: domain.FormatOpenAIResponses}
	_, err := adapter.Prepare(t.Context(), source)
	require.ErrorIs(t, err, ErrBPSEgressRequired, "Keep alone must not confer BPS membership")

	d := retainFrom(cred, 2, 2, primary, backup)
	apply := func(gen uint64) domain.ResourceApplyStatus {
		return table.ApplyBatch(domain.ResourceBatch{Gen: gen, Directives: []domain.AccountResourceDirective{d}})
	}
	require.Equal(t, domain.ResourceInstalled, apply(2))
	require.NotNil(t, table.accounts[cred.AccountID])
	require.Nil(t, table.accounts[cred.AccountID].entry, "installation is not a request")
	require.Empty(t, table.owners)
	old := prepareBPS(t, adapter, cred, primary, domain.FormatOpenAIResponses)
	for _, invalid := range []domain.AccountResourceDirective{
		{AccountID: cred.AccountID}, // no action is not an explicit withdrawal
		bpsRetain(cred, primary, pool.Direct()),
		{AccountID: cred.AccountID, Action: domain.ResourceRetain, PrimaryOK: true, BPSClients: []*egress.Client{pool.Direct(), backup}},
		{AccountID: cred.AccountID, Action: domain.ResourceRetain, PrimaryOK: true, BPSClients: []*egress.Client{nil}},
	} {
		require.Equal(t, domain.ResourceFailed, table.ApplyBatch(domain.ResourceBatch{Gen: 3, Directives: []domain.AccountResourceDirective{invalid}}))
		require.Same(t, old.client, prepareBPS(t, adapter, cred, primary, domain.FormatOpenAIResponses).client)
	}
	egress.CloseClients(pool.Detach(map[[16]byte]struct{}{egress.ResourceKey(backup): {}}))
	rebuilt := pool.For(primary.Spec)
	require.NotSame(t, primary, rebuilt)
	require.Equal(t, domain.ResourceFailed, apply(3)) // a key match must not substitute the ABA replacement
	require.Same(t, old.entry, table.accounts[cred.AccountID].entry, "failed install must preserve the registration")
	require.Nil(t, adapter.ProbeEgress(cred.AccountID, primary.Spec))
	for _, eg := range []*egress.Client{primary, rebuilt, backup, pool.Direct()} {
		source.Egress = eg
		_, err = adapter.Prepare(t.Context(), source)
		require.ErrorIs(t, err, ErrBPSEgressRequired, "no new borrow without the exact refresh primary")
	}
	d = retainFrom(cred, 3, 2, rebuilt, backup)
	require.Equal(t, domain.ResourceInstalled, apply(3)) // rejected batches cannot consume the generation
	prepareBPS(t, adapter, cred, rebuilt, domain.FormatOpenAIResponses)
	prepareBPS(t, adapter, cred, backup, domain.FormatOpenAIResponsesWS)
}

func TestBPSEgressABA(t *testing.T) {
	pool, egA, egB := bpsTestPool()
	cred := bpsCredential(t)
	peer := cred
	peer.AccountID++
	peer.CodexAccountID, peer.OAuthToken = "peer", bpsJWT("peer")
	shared := &bpsCloseCounter{RoundTripper: egA.HTTP().Transport}
	egA.HTTP().Transport = shared
	d := bpsRetain(cred, egA, egB)
	adapter := configuredBPS(t, bpsRedisClient(t), pool, nil, d, bpsRetain(peer, egA))
	firstPeer := prepareBPS(t, adapter, peer, egA, domain.FormatOpenAIResponses)
	a1 := prepareBPS(t, adapter, cred, egA, domain.FormatOpenAIResponses)
	b := prepareBPS(t, adapter, cred, egB, domain.FormatOpenAIResponses)
	a2 := prepareBPS(t, adapter, cred, egA, domain.FormatOpenAIResponses)
	require.Same(t, a1.client, a2.client)
	require.NotSame(t, a1.client, b.client)
	ws := prepareBPS(t, adapter, cred, egA, domain.FormatOpenAIResponsesWS)
	require.NotSame(t, a1.client, ws.client)
	probe, err := adapter.Prepare(t.Context(), BPSRequestSource{Credential: cred, Egress: egA, Probe: true})
	require.NoError(t, err)
	for _, p := range []*BPSPrepared{b, ws, probe} {
		require.Same(t, a1.entry.auth, p.entry.auth)
	}
	require.NoError(t, probe.Close())
	require.NoError(t, ws.Close())
	require.Same(t, ws.client, prepareBPS(t, adapter, cred, egA, domain.FormatOpenAIResponsesWS).client)

	adapter.table.ApplyBatch(domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{bpsRetain(cred, egB)}})
	adapter.table.ApplyBatch(domain.ResourceBatch{Gen: 1, Directives: []domain.AccountResourceDirective{d}})
	_, err = adapter.Prepare(t.Context(), BPSRequestSource{Credential: cred, Egress: egA, Format: domain.FormatOpenAIResponses})
	require.ErrorIs(t, err, ErrBPSEgressRequired)
	require.Same(t, b.client, prepareBPS(t, adapter, cred, egB, domain.FormatOpenAIResponses).client)
	require.NoError(t, a1.Close())
	require.NoError(t, a1.Close())
	payload := []byte(`{"model":"gpt-6-astra","input":"hi"}`)
	_, err = a2.Responses(t.Context(), payload)
	require.NoError(t, err, "existing borrow drains even after its egress is removed")
	require.NoError(t, a2.Close())
	_, err = a2.client.Responses(t.Context(), payload)
	require.ErrorIs(t, err, bpssdk.ErrClientClosed)
	adapter.table.ApplyBatch(domain.ResourceBatch{Gen: 3, Directives: []domain.AccountResourceDirective{retainFrom(cred, 3, 1, egA, egB)}})
	require.NotSame(t, a1.client, prepareBPS(t, adapter, cred, egA, domain.FormatOpenAIResponses).client)
	require.Same(t, firstPeer.client, prepareBPS(t, adapter, peer, egA, domain.FormatOpenAIResponses).client)
	require.Zero(t, shared.closed.Load(), "retiring a bucket must not drain a borrowed egress pool")
	require.Equal(t, 2, pool.Size())
}

func TestBPSRetiredFatal(t *testing.T) {
	for _, change := range []string{"K", "E", "rebuild"} {
		t.Run(change, func(t *testing.T) {
			var failures []CredentialFailure
			pool, egA, egB := bpsTestPool()
			cred := bpsCredential(t)
			cred.FailureEpoch = 3
			adapter := configuredBPS(t, bpsRedisClient(t), pool, func(ev CredentialFailure) {
				failures = append(failures, ev)
			}, bpsRetain(cred, egA, egB))
			old := prepareBPS(t, adapter, cred, egA, domain.FormatOpenAIResponses)
			late, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				select {
				case <-late:
					old.entry.auth.Invalidate()
					old.entry.auth.Fatal(bpssdk.ErrAuthFatal)
					old.report(bpssdk.ErrAuthFatal)
				case <-t.Context().Done():
				}
			}()
			switch change {
			case "K":
				cred.IdentityRevision++
			case "E":
				cred.FailureEpoch++
			case "rebuild":
				prepareBPS(t, adapter, cred, egB, domain.FormatOpenAIResponsesWS).report(bpssdk.ErrAuthFatal)
				require.Len(t, failures, 1)
				failures = nil
			}
			adapter.table.ApplyBatch(domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{bpsRetain(cred, egA, egB)}})
			current := prepareBPS(t, adapter, cred, egA, domain.FormatOpenAIResponses)
			other := prepareBPS(t, adapter, cred, egB, domain.FormatOpenAIResponsesWS)
			close(late)
			<-done
			require.Empty(t, failures, "retired handle reported a fatal")
			require.NotSame(t, old.client, current.client)
			require.NotSame(t, old.entry.auth, current.entry.auth)
			require.True(t, current.entry.auth.Status().Valid)
			require.Same(t, current.client, prepareBPS(t, adapter, cred, egA, domain.FormatOpenAIResponses).client)
			current.report(bpssdk.ErrAuthFatal)
			other.report(bpssdk.ErrAuthFatal)
			require.Len(t, failures, 1)
			require.Equal(t, cred.IdentityRevision, failures[0].SourceRevision)
			require.Equal(t, cred.FailureEpoch, failures[0].SourceFailureEpoch)
			require.NotSame(t, other.client, prepareBPS(t, adapter, cred, egB, domain.FormatOpenAIResponsesWS).client)
		})
	}
}

func TestBPSFormatTransportOnlyResponses(t *testing.T) {
	httpTransport, err := BPSFormatTransport(domain.FormatOpenAIResponses)
	require.NoError(t, err)
	require.Equal(t, BPSTransportHTTP, httpTransport)
	wsTransport, err := BPSFormatTransport(domain.FormatOpenAIResponsesWS)
	require.NoError(t, err)
	require.Equal(t, BPSTransportWS, wsTransport)
	for _, format := range []domain.RequestFormat{domain.FormatOpenAIChat, domain.FormatOpenAIImages, domain.FormatOpenAISearch, domain.FormatAnthropic} {
		_, err := BPSFormatTransport(format)
		require.ErrorIs(t, err, credential.ErrUnsupported)
	}
}

func TestBPSPrepareClonesProfileUsesFixedEndpointAndFreezesFacts(t *testing.T) {
	hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return bpsHTTPResponse(), nil
	})}
	cred := bpsCredential(t)
	adapter, eg := directBPS(t, cred, hc.Transport, nil)
	prepared, err := adapter.Prepare(context.Background(), BPSRequestSource{Credential: cred, Format: domain.FormatOpenAIResponses, Egress: eg})
	require.NoError(t, err)
	require.Equal(t, int64(42), prepared.AccountID())
	require.Equal(t, int64(9), prepared.IdentityRevision())
	require.Equal(t, BPSTransportHTTP, prepared.Transport())
	require.Same(t, eg, prepared.Egress())
	require.Equal(t, []byte(cred.BPSProfile), prepared.ProfileJSON())
	cred.BPSProfile[0] = 'X'
	require.NotEqual(t, cred.BPSProfile, prepared.ProfileJSON())
	require.NoError(t, prepared.Close())
}

func TestBPSPrepareFailsClosedForMissingStoreProfileAndWrongProvider(t *testing.T) {
	cred := bpsCredential(t)
	_, err := NewBPSWithTable(nil, nil, nil).Prepare(context.Background(), BPSRequestSource{Credential: cred, Format: domain.FormatOpenAIResponses})
	require.ErrorIs(t, err, ErrBPSStoreUnavailable)
	adapter, eg := directBPS(t, cred, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return bpsHTTPResponse(), nil
	}), nil)
	missing := cred
	missing.BPSProfile = nil
	_, err = adapter.Prepare(context.Background(), BPSRequestSource{Credential: missing, Format: domain.FormatOpenAIResponses, Egress: eg})
	require.ErrorIs(t, err, ErrBPSProfileRequired)
	wrong := cred
	wrong.CredentialType = credential.TypeCodexOAuth
	_, err = adapter.Prepare(context.Background(), BPSRequestSource{Credential: wrong, Format: domain.FormatOpenAIResponses, Egress: eg})
	require.ErrorIs(t, err, credential.ErrUnsupported)
	_, err = adapter.Prepare(context.Background(), BPSRequestSource{Credential: cred, Format: domain.FormatOpenAIResponses})
	require.ErrorIs(t, err, ErrBPSEgressRequired)
	_, err = adapter.Prepare(context.Background(), BPSRequestSource{
		Credential: cred, Format: domain.FormatOpenAIResponses,
		Egress: egress.NewPool(&http.Client{}).Direct(),
	})
	require.ErrorIs(t, err, ErrBPSEgressRequired, "nil RoundTripper must not use http.DefaultTransport")
}

func TestBPSHTTPResponsesAndStreamUseFixedEndpoint(t *testing.T) {
	var gotURL string
	hc := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotURL = req.URL.String()
		return bpsHTTPResponse(), nil
	})}
	cred := bpsCredential(t)
	adapter, eg := directBPS(t, cred, hc.Transport, nil)
	prepared := prepareBPS(t, adapter, cred, eg, domain.FormatOpenAIResponses)
	result, err := prepared.Responses(context.Background(), []byte(`{"model":"gpt-6-astra","input":"hi"}`))
	require.NoError(t, err)
	require.Contains(t, string(result.Raw), "r-1")
	require.Equal(t, domain.FormatOpenAIResponses, result.Format)
	require.Equal(t, "https://bps.openai.com/basispoints/api/responses", gotURL)
	resp, err := prepared.StreamBody(context.Background(), []byte(`{"model":"gpt-6-astra","input":"hi"}`))
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Contains(t, string(body), "response.completed")
}

func TestClassifyBPSFailurePolicyDefaultAndWrappedStatus(t *testing.T) {
	policy := &bpssdk.PolicyError{APIError: bpssdk.APIError{Status: 403, Class: bpssdk.ClassPolicyBlock}}
	failure := ClassifyBPSFailure(errors.Join(errors.New("wrapped"), policy))
	require.Equal(t, BPSFailurePolicy, failure.Kind)
	require.Equal(t, 403, failure.Status)
	require.Equal(t, 30*time.Minute, failure.RetryAfter)
	require.False(t, failure.Kind == BPSFailureAccountFatal)

	fatal := &bpssdk.AuthFatalError{APIError: bpssdk.APIError{Status: 401, Class: bpssdk.ClassAuthFatal}}
	require.Equal(t, BPSFailureAccountFatal, ClassifyBPSFailure(fatal).Kind)
	denied := &bpssdk.ModelDeniedError{APIError: bpssdk.APIError{Status: 403, Class: bpssdk.ClassModelDenied}}
	require.Equal(t, BPSFailureModelDenied, ClassifyBPSFailure(denied).Kind)
	changed := &bpssdk.ModelAccessChangedError{APIError: bpssdk.APIError{Status: 403, Class: bpssdk.ClassModelDenied}, RetryAfter: time.Minute}
	classified := ClassifyBPSFailure(changed)
	require.Equal(t, BPSFailureModelDenied, classified.Kind)
	require.Equal(t, time.Minute, classified.RetryAfter)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func bpsHTTPResponse() *http.Response {
	body := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r-1\",\"status\":\"completed\",\"output\":[]}}\n\n"
	return &http.Response{
		StatusCode: http.StatusOK, Status: "200 OK",
		Header: http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-ID": []string{"req-1"}},
		Body:   io.NopCloser(strings.NewReader(body)),
	}
}

// TestBPSPrepareHonoursTemplateTransport HTTP 客户端车道复用 codex 的出站传输
// 开关：模板 ws ⇒ 上游走 WebSocket；未配置/显式 http ⇒ HTTP。WS 客户端车道
// （openai-responses-ws）本来就要求 WS，不受该开关影响。
func TestBPSPrepareHonoursTemplateTransport(t *testing.T) {
	cred := bpsCredential(t)
	adapter, eg := directBPS(t, cred, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return bpsHTTPResponse(), nil
	}), nil)

	for _, tc := range []struct {
		name      string
		transport domain.CodexResponsesTransport
		want      BPSTransport
	}{
		{"default", domain.CodexResponsesTransportDefault, BPSTransportHTTP},
		{"http", domain.CodexResponsesTransportHTTP, BPSTransportHTTP},
		{"ws", domain.CodexResponsesTransportWS, BPSTransportWS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := adapter.Prepare(context.Background(), BPSRequestSource{
				Credential: cred, Format: domain.FormatOpenAIResponses, Egress: eg, Transport: tc.transport,
			})
			require.NoError(t, err)
			defer prepared.Close()
			require.Equal(t, tc.want, prepared.Transport())
		})
	}
	require.NoError(t, adapter.Close())
}

func TestBPSReusePrepared(t *testing.T) {
	cred := bpsCredential(t)
	adapter, eg := directBPS(t, cred, roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("preparing a reuse key must not dial")
		return nil, nil
	}), nil)
	key := [32]byte{0: 1, 31: 2}
	for _, tc := range []struct {
		format    domain.RequestFormat
		transport domain.CodexResponsesTransport
		probe     bool
		want      [32]byte
	}{
		{domain.FormatOpenAIResponses, domain.CodexResponsesTransportWS, true, [32]byte{}},
		{domain.FormatOpenAIResponsesWS, domain.CodexResponsesTransportWS, false, [32]byte{}},
		{domain.FormatOpenAIResponses, domain.CodexResponsesTransportHTTP, false, [32]byte{}},
		{domain.FormatOpenAIResponses, domain.CodexResponsesTransportWS, false, key},
	} {
		source := BPSRequestSource{Credential: cred, Format: tc.format, Egress: eg, Transport: tc.transport, Probe: tc.probe, ReuseKey: key}
		prepared, err := adapter.Prepare(t.Context(), source)
		require.NoError(t, err)
		source.ReuseKey[31]++
		require.Equal(t, tc.want, prepared.reuseKey)
		require.NoError(t, prepared.Close())
	}
}

// TestBPSLocalRejectMessage 本地拒绝必须点名原因，而不是一律 "invalid request
// body"（线上无法据此定位是哪个字段不被支持）。
func TestBPSLocalRejectMessage(t *testing.T) {
	require.Equal(t, "invalid request body", BPSLocalRejectMessage(nil))
	require.Equal(t, "invalid request body", BPSLocalRejectMessage(errors.New("opaque")))

	// 工具目录错误必须点名可执行的原因：之前一律塌成同一句话，调用方无法判断
	// 是类型不支持、名字冲突还是参数非法。
	require.Equal(t, "model not allowed: gpt-6.2-astra",
		BPSLocalRejectMessage(fmt.Errorf("%w: gpt-6.2-astra", bpssdk.ErrModelNotAllowed)))
	require.Equal(t, BPSFailureLocalReject, ClassifyBPSFailure(fmt.Errorf("%w: gpt-6.2-astra", bpssdk.ErrModelNotAllowed)).Kind,
		"模型不在目录 ⇒ 本地拒绝，不换号重试")

	detail := BPSLocalRejectMessage(fmt.Errorf("%w: unsupported tool type %q", bpssdk.ErrToolCatalogInvalid, "functon"))
	require.Contains(t, detail, "tool definitions")
	require.Contains(t, detail, `unsupported tool type "functon"`)
	require.NotContains(t, detail, "bridge:")
}

// TestBPSStreamBodyAcceptsServerSideTools 端到端钉住 SDK 的工具桥行为：客户端
// 声明 web_search（服务端工具，BPS 自己执行）时请求必须照常发出；function 工具
// 仍进 preamble。此前 catalog 阶段把服务端工具当非法条目，整单 400。
func TestBPSStreamBodyAcceptsServerSideTools(t *testing.T) {
	cred := bpsCredential(t)
	adapter, eg := directBPS(t, cred, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return bpsHTTPResponse(), nil
	}), nil)
	prepared, err := adapter.Prepare(context.Background(), BPSRequestSource{
		Credential: cred, Format: domain.FormatOpenAIResponses, Egress: eg,
	})
	require.NoError(t, err)
	defer prepared.Close()

	body := []byte(`{"model":"gpt-6-astra","input":"hi","tools":[` +
		`{"type":"web_search"},` +
		`{"type":"function","name":"probe_echo","parameters":{"type":"object"}}]}`)
	resp, err := prepared.StreamBody(context.Background(), body)
	require.NoError(t, err, "服务端工具声明必须被忽略，而不是 400")
	require.NotNil(t, resp)
	require.NoError(t, resp.Body.Close())
}

// catalogHTTPResponse 是 access/catalog 端点的最小合法响应（JSON，不是 SSE）。
func catalogHTTPResponse() *http.Response {
	body := `{"allowed":true,"model_catalog":{"source":"local","models":[{"id":"m1"}]}}`
	return &http.Response{
		StatusCode: http.StatusOK, Status: "200 OK",
		Header: http.Header{"Content-Type": []string{"application/json"}},
		Body:   io.NopCloser(strings.NewReader(body)),
	}
}

// TestBPSModelsUnderWSTransport 钉住「传输不再被适配器当成 catalog 的前置条件」：
// catalog 是 SDK 的 HTTP 端点，ws 只是 responses 车道；三处 `requires HTTP
// format` 守卫曾让 HTTP 客户端 + ws 上游在适配器层直接失败。
func TestBPSModelsUnderWSTransport(t *testing.T) {
	cred := bpsCredential(t)
	adapter, eg := directBPS(t, cred, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return catalogHTTPResponse(), nil
	}), nil)

	prepared, err := adapter.Prepare(context.Background(), BPSRequestSource{
		Credential: cred, Format: domain.FormatOpenAIResponses, Egress: eg,
		Transport: domain.CodexResponsesTransportWS,
	})
	require.NoError(t, err)
	defer prepared.Close()
	require.Equal(t, BPSTransportWS, prepared.Transport())

	catalog, err := prepared.Models(context.Background())
	require.NoError(t, err, "catalog 走 HTTP，ws 传输不得被适配器拒绝")
	require.NotEmpty(t, catalog.Models)
}

// TestBPSDropsUnsupportedParams 适配器的 HTTP 车道路径必须把不支持的参数交给 SDK
// 丢弃：fake egress 捕获的上行 body 不含 previous_response_id/background/text。
func TestBPSDropsUnsupportedParams(t *testing.T) {
	var got []byte
	cred := bpsCredential(t)
	adapter, eg := directBPS(t, cred, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/responses") {
			body, rerr := io.ReadAll(req.Body)
			if rerr != nil {
				t.Errorf("read upstream body: %v", rerr)
			}
			got = body
		}
		return bpsHTTPResponse(), nil
	}), nil)
	prepared, err := adapter.Prepare(context.Background(), BPSRequestSource{
		Credential: cred, Format: domain.FormatOpenAIResponses, Egress: eg,
	})
	require.NoError(t, err)
	defer prepared.Close()

	body := []byte(`{"model":"gpt-6-astra","input":"hi","previous_response_id":"r","background":true,"text":{"format":{"type":"json_object"}}}`)
	resp, err := prepared.StreamBody(context.Background(), body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	var upstream map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(got, &upstream))
	for _, banned := range []string{"previous_response_id", "background", "text"} {
		_, ok := upstream[banned]
		require.False(t, ok, "unsupported top-level %q must be dropped: %.500s", banned, string(got))
	}
	require.Contains(t, upstream, "model")
	require.Contains(t, upstream, "input")
}
