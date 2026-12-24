// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/storeerr"
)

func TestCodex403EvidenceBody(t *testing.T) {
	const code = `{"code":"model_not_found"}`
	limit := code + strings.Repeat(" ", 8192-len(code))
	depth32 := strings.Repeat("[", 32) + strings.Repeat("]", 32)
	for _, tc := range []struct{ name, raw, shape, family string }{
		{"empty", "", "empty", "unknown"},
		{"whitespace", " \t\n\r ", "empty", "unknown"},
		{"non-JSON whitespace only", "\v", "empty", "unknown"},
		{"trimmed HTML", "\v<html>", "html", "unknown"},
		{"leading VT", "\v" + code, "other", "unknown"},
		{"trailing Unicode space", code + "\U00002003", "other", "unknown"},
		{"valid JSON whitespace", " \t" + code + "\r\n", "json", "endpoint"},
		{"doctype", " \n<!dOcTyPe hTmL><body>", "html", "unknown"},
		{"html", `  <HtMl lang="en">`, "html", "unknown"},
		{"text", "permission_denied", "other", "unknown"},
		{"malformed", code + "x", "other", "unknown"},
		{"8192", limit, "json", "endpoint"},
		{"8193", limit + " ", "oversize", "unknown"},
		{"depth32", depth32, "json", "unknown"},
		{"depth33", "[" + depth32 + "]", "other", "unknown"},
		{"scalar", `"permission_denied"`, "json", "unknown"},
		{"credential", `{"error":{"code":"permission_denied"}}`, "json", "credential"},
		{"type", `{"error":{"type":"usage_limit_reached"}}`, "json", "capacity"},
		{"nested wins", `{"error":{"code":"usage_not_included","type":"invalid_request_error"},"code":"model_not_found"}`, "json", "not_included"},
		{"empty fallback", `{"error":{"code":""},"code":"invalid_prompt"}`, "json", "request"},
		{"unknown nested", `{"error":{"code":"unseen"},"code":"invalid_prompt"}`, "json", "unknown"},
		{"non-string nested", `{"error":{"code":42,"type":["server_error"]},"code":"server_error"}`, "json", "unknown"},
		{"non-string top", `{"code":{"value":"server_error"}}`, "json", "unknown"},
		{"wrong paths", `{"type":"server_error","response":{"error":{"code":"permission_denied"}},"error":{"message":"invalid_prompt"}}`, "json", "unknown"},
		{"server", `{"error":{"code":"server_error"}}`, "json", "server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shape, family := codex403Body([]byte(tc.raw))
			require.Equal(t, tc.shape, shape)
			require.Equal(t, tc.family, family)
		})
	}
}

func TestCodex403EvidenceFields(t *testing.T) {
	log, path := newEpochTestLogger(t)
	store := &fakeRotationStore{}
	a := NewCodex(nil, nil, nil, RotationDeps{Log: log, Store: store}, Options{InstanceSrc: "node-a"})
	cred := &domain.AccountCredential{AccountID: 42, IdentityRevision: 7, FailureEpoch: 11,
		CredentialType: credential.TypeCodexOAuth, OAuthToken: "private-at", OAuthRefreshToken: "private-rt",
		CodexAccountID: "private-account", CredentialGeneration: 12345, CredentialDigest: [32]byte{123}}
	p := mustPrepare(t, a, cred)
	cred.IdentityRevision, cred.FailureEpoch = 8, 12
	require.Same(t, p.entry, mustPrepare(t, a, cred).entry)

	// Neither the selected WS option nor wrapper text establishes a handshake failure.
	httpErr := &codexsdk.HTTPError{StatusCode: 403, Code: "permission_denied", Raw: []byte(`{"error":{"message":"private-body"}}`)}
	err := NewEnvelopeError(403, "private-envelope", fmt.Errorf("private-ws-upgrade: %w", httpErr))
	a.ObserveResponses403(p, err, "req-1", 0, RESTNonstream, domain.CodexResponsesTransportWS, Dial403Facts{})
	records := parseWarnLines(t, readEpochLog(t, path))
	require.Len(t, records, 1)
	rec := records[0]
	require.NotEmpty(t, rec["ts"])
	require.NotEmpty(t, rec["caller"])
	delete(rec, "ts")
	delete(rec, "caller")
	require.Equal(t, map[string]any{
		"msg": "codex responses 403 evidence", "level": "warn", "instance_src": "node-a", "request_id": "req-1",
		"account_id": float64(42), "source_identity_revision": float64(7), "source_failure_epoch": float64(11),
		"snapshot_row_xid": float64(0), "entry_current": true, "entry_rotation_committed": false,
		"entrypoint": "rest_nonstream", "selected_transport": "ws", "stage": "sdk_http_error",
		"dial_refreshed": "unknown", "body_shape": "json", "declared_family": "unknown",
		"dial_vs_sdk": "unknown", "dial_vs_snapshot": "unknown", "dial_vs_local_commit": "unknown",
		"dial_auth_hint": "unknown", "dial_error_hint": "unknown", "dial_challenge": "unknown", "dial_length": "unknown",
	}, rec)
	require.Same(t, httpErr, errors.Unwrap(errors.Unwrap(err)))
	require.Equal(t, `{"error":{"message":"private-body"}}`, string(httpErr.Raw))
	require.Empty(t, store.snapshot())

	a.rotateWriteback(p.entry, "private-at2", "private-rt2")
	cred.IdentityRevision, cred.OAuthRefreshToken = 9, "private-replacement"
	require.NotSame(t, p.entry, mustPrepare(t, a, cred).entry)
	dial := &codexsdk.DialError{StatusCode: 403, Refreshed: true, Err: errors.New("private-dial"),
		Body: []byte(`{"error":{"type":"model_not_found","message":"private-email"}}`)}
	wrapped := NewEnvelopeError(403, "private-wrapper", errors.Join(httpErr, fmt.Errorf("wrapped: %w", dial)))
	a.ObserveResponses403(p, wrapped, "req-2", 903, RESTNonstream, domain.CodexResponsesTransportWS, Dial403Facts{})
	raw := readEpochLog(t, path)
	require.NotContains(t, raw, "private-")
	records = parseWarnLines(t, raw)
	require.Len(t, records, 2)
	rec["request_id"], rec["snapshot_row_xid"] = "req-2", float64(903)
	rec["entry_current"], rec["entry_rotation_committed"] = false, true
	rec["stage"], rec["dial_refreshed"], rec["declared_family"] = "ws_upgrade", "yes", "endpoint"
	delete(records[1], "ts")
	delete(records[1], "caller")
	require.Equal(t, rec, records[1])
	require.Len(t, store.snapshot(), 1, "observation must not rotate credentials")
}

func TestCodex403EvidenceCallBoundary(t *testing.T) {
	for _, entry := range []ResponsesEntrypoint{WSDial, RESTStream, RESTNonstream} {
		t.Run(string(entry), func(t *testing.T) {
			var prior *codexsdk.DialError
			calls := 0
			pool := testEgressPool(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if prior != nil {
					return nil, fmt.Errorf("previous upgrade: %w", prior)
				}
				return &http.Response{Request: r, StatusCode: 403, Body: http.NoBody,
					Header: http.Header{"X-Openai-Authorization-Error": {"missing_authorization_header"}}}, nil
			}))
			a := NewCodex(nil, pool, nil, RotationDeps{})
			cred := domain.AccountCredential{AccountID: 42, IdentityRevision: 7, CredentialType: credential.TypeCodexOAuth,
				OAuthToken: "test-at", OAuthRefreshToken: "test-rt"}
			p := mustPrepare(t, a, &cred)
			call := func() error {
				var err error
				body := []byte(`{"model":"gpt-4o","input":"test"}`)
				switch entry {
				case WSDial:
					_, err = a.DialPrepared(t.Context(), p, a.DirectEgress(), codexsdk.Identity{})
				case RESTStream:
					_, err = a.StreamBodyPrepared(t.Context(), p, a.DirectEgress(), body, codexsdk.Identity{}, domain.CodexResponsesTransportWS)
				case RESTNonstream:
					_, err = a.ResponsesPrepared(t.Context(), p, a.DirectEgress(), body, codexsdk.Identity{}, domain.CodexResponsesTransportWS)
				}
				return err
			}
			direct := call()
			require.ErrorAs(t, direct, &prior)
			facts := p.Dial403Facts(direct, &cred)
			require.Equal(t, "same", facts.evidence.VsSnapshot.String())
			require.Equal(t, "missing", facts.evidence.AuthHint.String())
			current := call()
			require.Equal(t, 2, calls)
			require.ErrorIs(t, current, prior)
			var match *codexsdk.DialError
			require.ErrorAs(t, current, &match)
			require.Same(t, prior, match)
			require.Equal(t, direct.Error(), current.Error())
			require.Zero(t, p.Dial403Facts(current, &cred))
			require.Equal(t, facts, p.Dial403Facts(direct, &cred))
		})
	}
}

func TestCodex403EvidenceReferences(t *testing.T) {
	refresh := newCodexMockRefresh(t)
	hint := base64.StdEncoding.EncodeToString([]byte(`{"error":{"code":"token_expired","message":"private-error"}}`))
	var calls atomic.Int32
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer private-current" || r.Header.Get("Upgrade") != "websocket" {
			t.Error("expected a single upgrade with the newer entry's access token")
		}
		w.Header().Set("X-Error-JSON", hint)
		w.Header().Set("WWW-Authenticate", "private-challenge")
		w.Header().Set("X-OpenAI-Authorization-Error", "private-hint")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer up.Close()
	log, path := newEpochTestLogger(t)
	reader, store := &fakeCredentialReader{}, &fakeRotationStore{}
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransportWithDial(t, up.URL, up.Client().Transport)), nil,
		RotationDeps{Log: log, Store: store, ReadPersistedCredential: reader.read}, Options{WarnGate: NewWarnGate(0, nil)})
	current := domain.AccountCredential{AccountID: 42, IdentityRevision: 7, CredentialType: credential.TypeCodexOAuth,
		OAuthToken: "private-current", OAuthRefreshToken: "private-rt", CredentialGeneration: 2, CredentialDigest: [32]byte{2}}
	newer := mustPrepare(t, a, &current)
	lease := current
	lease.OAuthToken, lease.CredentialGeneration, lease.CredentialDigest = "private-old", 1, [32]byte{1}
	p := mustPrepare(t, a, &lease)
	require.Same(t, newer.entry, p.entry)
	_, err := a.DialPrepared(t.Context(), p, a.DirectEgress(), codexsdk.Identity{})
	var refused *codexsdk.DialError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, http.StatusForbidden, refused.StatusCode)

	// An uncommitted (or superseded) write must never fall back to the constructor token.
	absent := p.Dial403Facts(err, &lease)
	store.err = storeerr.ErrStaleCredential
	a.rotateWriteback(p.entry, current.OAuthToken, current.OAuthRefreshToken)
	require.Equal(t, absent, p.Dial403Facts(err, &lease))
	store.err = nil
	store.beforeWrite = func(context.Context) { require.Equal(t, absent, p.Dial403Facts(err, &lease)) }
	a.rotateWriteback(p.entry, current.OAuthToken, current.OAuthRefreshToken)
	store.beforeWrite = nil
	committed := p.Dial403Facts(err, &lease)
	sameAT := lease
	sameAT.OAuthToken, sameAT.OAuthRefreshToken = current.OAuthToken, "private-other-rt"
	same := p.Dial403Facts(err, &sameAT)
	missing := current
	missing.OAuthToken = ""
	require.Equal(t, "same", p.Dial403Facts(err, &missing).evidence.VsLocalCommit.String())
	require.Equal(t, "unknown", p.Dial403Facts(err, &missing).evidence.VsSnapshot.String())
	for _, mutate := range []func(*domain.AccountCredential){
		func(c *domain.AccountCredential) { c.AccountID++ },
		func(c *domain.AccountCredential) { c.CodexAccountID = "private-other-account" },
		func(c *domain.AccountCredential) { c.IdentityRevision++ },
		func(c *domain.AccountCredential) { c.CredentialType = credential.TypeSIWC },
	} {
		wrong := current
		mutate(&wrong)
		require.Equal(t, p.Dial403Facts(err, nil), p.Dial403Facts(err, &wrong))
	}
	unknown := p.Dial403Facts(err, nil)
	zero, noK := p, current
	zero.srcRev, noK.IdentityRevision = 0, 0
	require.Equal(t, unknown, zero.Dial403Facts(err, &noK))
	require.Zero(t, (Prepared{}).Dial403Facts(err, &lease))
	require.Zero(t, p.Dial403Facts(&codexsdk.DialError{StatusCode: 403}, &lease))

	// A compatible promotion changes the entry's K, never the lease's or the commit's K.
	promoted := current
	promoted.IdentityRevision++
	next := mustPrepare(t, a, &promoted)
	require.Same(t, p.entry, next.entry)
	require.Equal(t, committed, p.Dial403Facts(err, &lease))
	require.Equal(t, "unknown", next.Dial403Facts(err, &promoted).evidence.VsLocalCommit.String())
	a.rotateWriteback(next.entry, "private-next", current.OAuthRefreshToken)
	require.Equal(t, absent, p.Dial403Facts(err, &lease))
	require.Equal(t, "different", next.Dial403Facts(err, &promoted).evidence.VsLocalCommit.String())
	promoted.CredentialGeneration, promoted.CredentialDigest = 3, [32]byte{3}
	replacement := mustPrepare(t, a, &promoted)
	require.NotSame(t, p.entry, replacement.entry)
	require.Equal(t, unknown, replacement.Dial403Facts(err, &promoted))
	require.Equal(t, absent, p.Dial403Facts(err, &lease))

	// The gate sees the later table state, while comparisons were frozen before replacement.
	for _, tc := range []struct {
		facts           Dial403Facts
		snapshot, local string
	}{
		{absent, "different", "unknown"}, {committed, "different", "same"},
		{same, "same", "same"}, {unknown, "unknown", "unknown"},
	} {
		a.ObserveResponses403(p, err, "req", 11, WSDial, domain.CodexResponsesTransportWS, tc.facts)
		recs := parseWarnLines(t, readEpochLog(t, path))
		rec := recs[len(recs)-1]
		require.Equal(t, "same", rec["dial_vs_sdk"])
		require.Equal(t, tc.snapshot, rec["dial_vs_snapshot"])
		require.Equal(t, tc.local, rec["dial_vs_local_commit"])
		require.Equal(t, "other", rec["dial_auth_hint"])
		require.Equal(t, "expired", rec["dial_error_hint"])
		require.Equal(t, "www_authenticate", rec["dial_challenge"])
		require.Equal(t, "zero", rec["dial_length"])
		require.Equal(t, false, rec["entry_current"])
		require.Equal(t, true, rec["entry_rotation_committed"])
	}
	raw := readEpochLog(t, path)
	require.NotContains(t, raw, "private-")
	require.NotContains(t, raw, hint)
	require.NotContains(t, fmt.Sprintf("%#v", committed), "private-")
	require.EqualValues(t, 1, calls.Load())
	require.Zero(t, refresh.callsN())
	require.Zero(t, reader.callsN())
	require.Len(t, store.snapshot(), 3, "only explicit writebacks may call the store")
}

// Measure the bridge after one rejected handshake, including comparison on every suppressed sample.
func BenchmarkCodex403Suppressed(b *testing.B) {
	now := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)
	pool := testEgressPool(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{Request: r, StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
	}))
	a := NewCodex(nil, pool, nil, RotationDeps{Store: &fakeRotationStore{}}, Options{
		WarnGate: NewWarnGate(time.Minute, func() time.Time { return now }),
	})
	cred := domain.AccountCredential{AccountID: 42, IdentityRevision: 7, CredentialType: credential.TypeCodexOAuth,
		OAuthToken: strings.Repeat("x", 1024), OAuthRefreshToken: "rt"}
	p, err := a.Prepare(&cred)
	require.NoError(b, err)
	a.rotateWriteback(p.entry, cred.OAuthToken, cred.OAuthRefreshToken)
	_, err = a.DialPrepared(b.Context(), p, a.DirectEgress(), codexsdk.Identity{})
	require.Error(b, err)
	facts := p.Dial403Facts(err, &cred)
	require.Equal(b, "same", facts.evidence.VsLocalCommit.String())
	a.ObserveResponses403(p, err, "req", 1, WSDial, domain.CodexResponsesTransportWS, facts)
	b.ReportAllocs()
	for b.Loop() {
		a.ObserveResponses403(p, err, "req", 1, WSDial, domain.CodexResponsesTransportWS, p.Dial403Facts(err, &cred))
	}
}

func TestCodex403EvidenceIgnoresNonTargets(t *testing.T) {
	a, path := newDropWarnCodex(t)
	p := mustPrepare(t, a, &domain.AccountCredential{AccountID: 42, PATKey: "private-key"})
	for _, err := range []error{
		nil, context.Canceled, errors.New("codexsdk: upstream HTTP 403"), codexsdk.ErrInvalidRequestBody,
		NewEnvelopeError(403, "private", nil), &codexsdk.AccountDisabledError{StatusCode: 403},
		&codexsdk.HTTPError{StatusCode: 401}, &codexsdk.DialError{StatusCode: 429},
		&codexsdk.DialError{StatusCode: 403, Err: codexsdk.ErrInvalidRequestBody},
		errors.Join(&codexsdk.AccountDisabledError{}, &codexsdk.HTTPError{StatusCode: 403}),
	} {
		a.ObserveResponses403(p, err, "ignored", 8, RESTStream, domain.CodexResponsesTransportHTTP, Dial403Facts{})
	}
	err := &codexsdk.HTTPError{StatusCode: 403}
	a.ObserveResponses403(Prepared{}, err, "ignored", 8, RESTStream, domain.CodexResponsesTransportHTTP, Dial403Facts{})
	a.ObserveResponses403(p, err, "ignored", 8, "private-invalid-entrypoint", domain.CodexResponsesTransportHTTP, Dial403Facts{})
	require.Empty(t, readEpochLog(t, path))
}

func TestCodex403EvidenceGate(t *testing.T) {
	now := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)
	gate := NewWarnGate(time.Minute, func() time.Time { return now })
	a, path := newDropWarnCodex(t, Options{WarnGate: gate, InstanceSrc: "a"})
	b, pathB := newDropWarnCodex(t, Options{InstanceSrc: "b"})
	cred := &domain.AccountCredential{AccountID: 42, PATKey: "private-key"}
	p := mustPrepare(t, a, cred)
	dial := &codexsdk.DialError{StatusCode: 403}
	httpErr := &codexsdk.HTTPError{StatusCode: 403}
	emit := func(id string) {
		a.ObserveResponses403(p, dial, id, 1, RESTStream, domain.CodexResponsesTransportWS, Dial403Facts{})
	}
	require.True(t, gate.Allow(42, warnReasonDuplicate))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 32 {
		wg.Go(func() { <-start; emit("burst") })
	}
	close(start)
	wg.Wait()
	require.Len(t, parseWarnLines(t, readEpochLog(t, path)), 1)
	now = now.Add(time.Minute - time.Nanosecond)
	emit("suppressed")
	a.ObserveResponses403(p, dial, "other-entry", 2, WSDial, domain.CodexResponsesTransportWS, Dial403Facts{})
	a.ObserveResponses403(p, httpErr, "other-stage", 3, RESTStream, domain.CodexResponsesTransportWS, Dial403Facts{})
	b.ObserveResponses403(mustPrepare(t, b, cred), dial, "other-instance", 1, RESTStream, domain.CodexResponsesTransportWS, Dial403Facts{})
	cred.AccountID++
	a.ObserveResponses403(mustPrepare(t, a, cred), dial, "other-account", 1, RESTStream, domain.CodexResponsesTransportWS, Dial403Facts{})
	now = now.Add(time.Nanosecond)
	emit("next")
	recs := parseWarnLines(t, readEpochLog(t, path))
	require.Len(t, recs, 5)
	for i, id := range []string{"burst", "other-entry", "other-stage", "other-account", "next"} {
		require.Equal(t, id, recs[i]["request_id"])
	}
	require.Equal(t, "no", recs[0]["dial_refreshed"])
	recsB := parseWarnLines(t, readEpochLog(t, pathB))
	require.Len(t, recsB, 1)
	require.Equal(t, "b", recsB[0]["instance_src"])
}
