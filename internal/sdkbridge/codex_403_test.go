// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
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
	a.ObserveResponses403(p, err, "req-1", 0, RESTNonstream, domain.CodexResponsesTransportWS)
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
	a.ObserveResponses403(p, wrapped, "req-2", 903, RESTNonstream, domain.CodexResponsesTransportWS)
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
		a.ObserveResponses403(p, err, "ignored", 8, RESTStream, domain.CodexResponsesTransportHTTP)
	}
	err := &codexsdk.HTTPError{StatusCode: 403}
	a.ObserveResponses403(Prepared{}, err, "ignored", 8, RESTStream, domain.CodexResponsesTransportHTTP)
	a.ObserveResponses403(p, err, "ignored", 8, "private-invalid-entrypoint", domain.CodexResponsesTransportHTTP)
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
	emit := func(id string) { a.ObserveResponses403(p, dial, id, 1, RESTStream, domain.CodexResponsesTransportWS) }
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
	a.ObserveResponses403(p, dial, "other-entry", 2, WSDial, domain.CodexResponsesTransportWS)
	a.ObserveResponses403(p, httpErr, "other-stage", 3, RESTStream, domain.CodexResponsesTransportWS)
	b.ObserveResponses403(mustPrepare(t, b, cred), dial, "other-instance", 1, RESTStream, domain.CodexResponsesTransportWS)
	cred.AccountID++
	a.ObserveResponses403(mustPrepare(t, a, cred), dial, "other-account", 1, RESTStream, domain.CodexResponsesTransportWS)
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
