// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bpssdk "github.com/is7Qin/bps-sdk"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egress"
)

func bpsTestPool() (*egress.Pool, *egress.Client, *egress.Client) {
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) { return bpsHTTPResponse(), nil })
	pool := egress.NewPool(&http.Client{Transport: rt})
	a := pool.For(egress.Spec{Scheme: "http", Host: "a.invalid", Port: 8000})
	b := pool.For(egress.Spec{Scheme: "http", Host: "b.invalid", Port: 8000})
	a.HTTP().Transport, b.HTTP().Transport = rt, rt
	return pool, a, b
}

func bpsRefreshReply() *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(`{"access_token":"refreshed","refresh_token":"refresh-2","expires_in":3600}`))}
}

func TestBPSRefreshPrimary(t *testing.T) {
	pool, egA, egB := bpsTestPool()
	var refreshes, calls []string
	for name, eg := range map[string]*egress.Client{"A": egA, "B": egB, "direct": pool.Direct()} {
		eg.HTTP().Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "/oauth/token") {
				refreshes = append(refreshes, name)
				return bpsRefreshReply(), nil
			}
			calls = append(calls, name)
			return bpsHTTPResponse(), nil
		})
	}
	cred := bpsCredential(t)
	cred.OAuthToken = bpsJWTWithExpiry(cred.CodexAccountID, 1)
	first := bpsRetain(cred, egA, egB)
	adapter := configuredBPS(t, bpsRedisClient(t), pool, nil, first)
	p := prepareBPS(t, adapter, cred, egB, domain.FormatOpenAIResponses)
	payload := []byte(`{"model":"gpt-6-astra","input":"hi"}`)
	_, err := p.Responses(t.Context(), payload)
	require.NoError(t, err)
	require.Equal(t, []string{"A"}, refreshes)
	require.Equal(t, []string{"B"}, calls)

	require.Equal(t, domain.ResourceInstalled, adapter.table.ApplyBatch(domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{bpsRetain(cred, egB)}}))
	require.Equal(t, domain.ResourceSuperseded, adapter.table.ApplyBatch(domain.ResourceBatch{Gen: 1, Directives: []domain.AccountResourceDirective{first}}))
	require.ErrorIs(t, adapter.Probe(t.Context(), cred, egA), ErrBPSEgressRequired)
	q := prepareBPS(t, adapter, cred, egB, domain.FormatOpenAIResponses)
	require.Same(t, p.client, q.client)
	p.entry.auth.Invalidate()
	_, err = q.Responses(t.Context(), payload)
	require.NoError(t, err)
	require.Equal(t, []string{"A", "B"}, refreshes)
	require.Equal(t, []string{"B", "B"}, calls)

	adapter.table.ApplyBatch(domain.ResourceBatch{Gen: 3, Directives: []domain.AccountResourceDirective{bpsRetain(cred)}})
	require.ErrorIs(t, adapter.Probe(t.Context(), cred, pool.Direct()), ErrBPSEgressRequired)
	q.entry.auth.Invalidate()
	_, err = q.entry.auth.AccessToken(t.Context())
	require.Error(t, err)
	require.False(t, IsBPSAccountFatal(err))
	require.Equal(t, []string{"A", "B"}, refreshes, "no direct refresh fallback")
}

func TestBPSOwnerRebind(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool, egA, egB := bpsTestPool()
	started, release := make(chan struct{}), make(chan struct{})
	var refreshes atomic.Int32
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/oauth/token") {
			if refreshes.Add(1) == 1 {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return bpsRefreshReply(), nil
		}
		return bpsHTTPResponse(), nil
	})
	egA.HTTP().Transport, egB.HTTP().Transport = rt, rt
	rdb := bpsRedisClient(t)
	cred := bpsCredential(t)
	cred.IdentityRevision, cred.FailureEpoch = 7, 2
	cred.OAuthToken = bpsJWTWithExpiry(cred.CodexAccountID, 1)
	adapter := configuredBPS(t, rdb, pool, nil, bpsRetain(cred, egA))
	old := prepareBPS(t, adapter, cred, egA, domain.FormatOpenAIResponses)
	oldDone := make(chan error, 1)
	go func() {
		_, err := old.entry.auth.AccessToken(ctx)
		oldDone <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("refresh did not start")
	}

	// Remove and re-add before the old CAS completes. An intervening retired
	// successor must not orphan the still active refresh owner.
	adapter.table.ApplyBatch(domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{{AccountID: cred.AccountID, Action: domain.ResourceDelete}}})
	cred.IdentityRevision, cred.BPSAuthEpoch = 8, 7
	adapter.table.ApplyBatch(domain.ResourceBatch{Gen: 3, Directives: []domain.AccountResourceDirective{retainFrom(cred, 3, 3, egB)}})
	waiting := prepareBPS(t, adapter, cred, egB, domain.FormatOpenAIResponses)
	waitCtx, stop := context.WithCancel(ctx)
	defer stop()
	barrier := newUsageWaitProbe(waitCtx)
	waitDone := make(chan error, 1)
	go func() {
		_, err := waiting.entry.auth.AccessToken(barrier)
		waitDone <- err
	}()
	select {
	case <-barrier.waited:
	case <-ctx.Done():
		t.Fatal("successor did not wait for predecessor")
	}
	stop()
	require.ErrorIs(t, <-waitDone, context.Canceled)
	require.False(t, waiting.entry.auth.Status().Fatal)
	cred.FailureEpoch++
	adapter.table.ApplyBatch(domain.ResourceBatch{Gen: 4, Directives: []domain.AccountResourceDirective{retainFrom(cred, 3, 3, egB)}})
	require.NoError(t, waiting.Close())
	current := prepareBPS(t, adapter, cred, egB, domain.FormatOpenAIResponses)
	require.NotSame(t, waiting.entry.auth, current.entry.auth)
	require.NotSame(t, old.entry.auth, current.entry.auth)
	barrier = newUsageWaitProbe(ctx)
	go func() {
		at, err := current.entry.auth.AccessToken(barrier)
		if err == nil && at != "refreshed" {
			t.Error("successor failed to read the SDK's committed rotation")
		}
		waitDone <- err
	}()
	select {
	case <-barrier.waited:
	case <-ctx.Done():
		t.Fatal("second successor did not wait for predecessor")
	}
	close(release)
	require.NoError(t, <-oldDone)
	require.NoError(t, <-waitDone)
	_, err := old.entry.auth.AccessToken(ctx)
	require.ErrorIs(t, err, bpssdk.ErrClientClosed)
	require.NoError(t, old.Close())

	cred.IdentityRevision = 9
	adapter.table.ApplyBatch(domain.ResourceBatch{Gen: 5, Directives: []domain.AccountResourceDirective{retainFrom(cred, 5, 3, egA)}})
	rebound := prepareBPS(t, adapter, cred, egA, domain.FormatOpenAIResponses)
	require.NotSame(t, current.entry.auth, rebound.entry.auth)
	at, err := rebound.entry.auth.AccessToken(ctx)
	require.NoError(t, err)
	require.True(t, at == "refreshed")
	require.NoError(t, current.Close())
	require.NoError(t, rebound.Close())
	require.NoError(t, adapter.Close())
	require.Empty(t, adapter.table.owners, "no owner may survive the last retired borrow")

	// Cold start: the login token is fresh, but the persisted one takes precedence.
	cred.OAuthToken = bpsJWT(cred.CodexAccountID)
	restarted := configuredBPS(t, rdb, pool, nil, bpsRetain(cred, egA))
	cold := prepareBPS(t, restarted, cred, egA, domain.FormatOpenAIResponses)
	at, err = cold.entry.auth.AccessToken(ctx)
	require.NoError(t, err)
	require.True(t, at == "refreshed")
	cred.IdentityRevision, cred.BPSAuthEpoch = 10, 0
	cred.OAuthRefreshToken = "new-login"
	restarted.table.ApplyBatch(domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{retainFrom(cred, 2, 1, egB)}})
	login := prepareBPS(t, restarted, cred, egB, domain.FormatOpenAIResponses)
	at, err = login.entry.auth.AccessToken(ctx)
	require.NoError(t, err)
	require.True(t, at == cred.OAuthToken, "new login must not inherit the previous rotation")
	require.EqualValues(t, 1, refreshes.Load())
}

func TestBPSRefreshUsesPreparedEgressHTTPClient(t *testing.T) {
	var urls []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		urls = append(urls, req.URL.String())
		if strings.Contains(req.URL.Path, "/oauth/token") {
			return bpsRefreshReply(), nil
		}
		return bpsHTTPResponse(), nil
	})
	cred := bpsCredential(t)
	cred.OAuthToken = bpsJWTWithExpiry("upstream-acct", 1)
	adapter, eg := directBPS(t, cred, rt, nil)
	prepared := prepareBPS(t, adapter, cred, eg, domain.FormatOpenAIResponses)
	_, err := prepared.Responses(t.Context(), []byte(`{"model":"gpt-6-astra","input":"hi"}`))
	require.NoError(t, err)
	var sawRefresh, sawBPS bool
	for _, url := range urls {
		sawRefresh = sawRefresh || strings.Contains(url, "auth.openai.com/oauth/token")
		sawBPS = sawBPS || strings.HasPrefix(url, domain.BPSDefaultEndpoint)
	}
	require.True(t, sawRefresh, "refresh must use the prepared egress HTTP client: %v", urls)
	require.True(t, sawBPS, "upstream call must use the fixed BPS endpoint: %v", urls)
}
