// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/storeerr"
)

func expiredOAuthSnapshot(t *testing.T) domain.AccountCredential {
	t.Helper()
	c := *dataPlaneCred(zeroDigestSurfaceCred(t), digestRotateOld)
	c.OAuthExpiresAt = new(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	c.FailureEpoch = 1
	return c
}

func prepareSnapshot(t *testing.T, a *Codex, c domain.AccountCredential) Prepared {
	t.Helper()
	p, err := a.Prepare(&c)
	require.NoError(t, err)
	require.Equal(t, c.IdentityRevision, p.srcRev)
	require.Equal(t, c.FailureEpoch, p.failureEpoch)
	return p
}

// The SDK refresh has no expires_in. Re-reading its committed pair must rebuild
// Auth, but the preserved display expiry belongs to the previous access token.
func TestOAuthReadback(t *testing.T) {
	for _, tc := range []struct {
		name, response, wantRT string
		valid                  bool
	}{
		{"same_rt", `{"access_token":"second"}`, "rt-1", false},
		{"new_rt", `{"access_token":"second","refresh_token":"changed"}`, "changed", false},
		{"valid", `{"access_token":"unexpected"}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refresh := newCodexMockRefresh(t, codexUpstreamStep{200, tc.response}, codexUpstreamStep{200, `{"access_token":"extra"}`})
			store, pub := &fakeRotationStore{}, &fakeGroupPublisher{}
			a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{Store: store, GroupSource: &fakeGroupSource{gids: []int64{1}}, Publisher: pub})
			c := expiredOAuthSnapshot(t)
			if tc.valid {
				c.OAuthExpiresAt = new(c.OAuthExpiresAt.AddDate(100, 0, 0))
			}
			first := prepareSnapshot(t, a, c)
			h, err := first.entry.auth.Authorization(t.Context())
			require.NoError(t, err)
			want := 0
			if !tc.valid {
				want = 1
				calls := store.snapshot()
				require.Equal(t, want, len(calls))
				require.True(t, calls[0].expectedAT == c.OAuthToken && calls[0].at == "second" && calls[0].rt == tc.wantRT)
				require.True(t, calls[0].expiresAt != nil && calls[0].expiresAt.Equal(*c.OAuthExpiresAt))
				c.OAuthToken, c.OAuthRefreshToken = calls[0].at, calls[0].rt
			}
			require.True(t, h == "Bearer "+c.OAuthToken)
			if tc.valid {
				c.OAuthToken = "external"
			}
			c.CredentialDigest = digestRotateNew
			c.OAuthExpiresAt = new(c.OAuthExpiresAt.In(time.FixedZone("offset", 3600)))
			second := prepareSnapshot(t, a, c)
			require.True(t, second.entry != first.entry && second.entry.auth != first.entry.auth)
			h, err = second.entry.auth.Authorization(t.Context())
			require.NoError(t, err)
			require.Equal(t, want, refresh.callsN())
			require.True(t, h == "Bearer "+c.OAuthToken)
			require.Equal(t, want, len(store.snapshot()))
			require.Equal(t, want, len(pub.snapshot()))
		})
	}
}

func TestOAuthRevisionRejectsChangedMaterial(t *testing.T) {
	for _, axis := range []string{"at", "expiry", "no_expiry", "new_expiry", "unknown_k", "stale_at", "stale_rt"} {
		t.Run(axis, func(t *testing.T) {
			store := &fakeRotationStore{}
			a := NewCodex(nil, nil, nil, RotationDeps{Store: store})
			c := expiredOAuthSnapshot(t)
			if axis == "unknown_k" {
				c.IdentityRevision = 0
			}
			expiry := c.OAuthExpiresAt
			if axis == "new_expiry" {
				c.OAuthExpiresAt = nil
			}
			old := prepareSnapshot(t, a, c)
			c.IdentityRevision++
			c.CredentialDigest = [32]byte{} // management read, no lease
			switch axis {
			case "stale_at":
				a.rotateWriteback(old.entry, "changed", c.OAuthRefreshToken)
			case "stale_rt":
				a.rotateWriteback(old.entry, c.OAuthToken, "changed")
			case "at", "unknown_k":
				c.OAuthToken = "changed"
			case "expiry":
				c.OAuthExpiresAt = new(c.OAuthExpiresAt.Add(time.Second))
			case "no_expiry":
				c.OAuthExpiresAt = nil
			case "new_expiry":
				c.OAuthExpiresAt = expiry
			}
			before := len(store.snapshot())
			current := prepareSnapshot(t, a, c)
			a.rotateWriteback(old.entry, "late", "late-rt")
			require.Equal(t, before, len(store.snapshot()), "old Auth may not acquire the new revision")
			require.True(t, old.entry != current.entry && a.clients.isCurrent(current.entry))
			require.Equal(t, old.srcRev, old.entry.srcRev.Load())
		})
	}
}

func TestOAuthLeaseOrder(t *testing.T) {
	for _, source := range []string{"lower_k", "unknown_k", "metadata", "no_generation", "no_digest"} {
		t.Run(source, func(t *testing.T) {
			store := &fakeRotationStore{}
			a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{Store: store})
			b := expiredOAuthSnapshot(t)
			b.IdentityRevision, b.CredentialGeneration = 2, 2
			prior := prepareSnapshot(t, a, b)
			c := b
			c.OAuthToken, c.CredentialDigest, c.CredentialGeneration = "c", digestRotateNew, 3
			current := prepareSnapshot(t, a, c)
			require.True(t, prior.entry != current.entry && prior.Owner() == current.Owner())
			bucket := a.clientOnEgress(current.entry, a.DirectEgress(), domain.CodexResponsesTransportDefault)

			// A hit is also an ordering observation. A late B at 4 must not undo C at 5.
			c.CredentialGeneration, c.FailureEpoch = 5, 3
			require.True(t, prepareSnapshot(t, a, c).entry == current.entry)
			late := b
			late.OAuthRefreshToken, late.FailureEpoch = "other", 9
			switch source {
			case "lower_k":
				late.IdentityRevision = 1
			case "unknown_k":
				late.IdentityRevision, late.CodexAccountID = 0, "other-account"
			case "metadata":
				late.CredentialDigest, late.CredentialGeneration = [32]byte{}, 0
			case "no_generation":
				late.CredentialGeneration = 0
			case "no_digest":
				late.CredentialDigest, late.CredentialGeneration = [32]byte{}, 99
			}
			p := prepareSnapshot(t, a, late)
			if late.IdentityRevision < c.IdentityRevision {
				require.True(t, p.entry != current.entry && p.entry.auth != current.entry.auth && p.Owner() == CredOwner(&late))
				require.True(t, a.clientOnEgress(p.entry, a.DirectEgress(), domain.CodexResponsesTransportDefault) != bucket)
				a.rotateWriteback(p.entry, "late", "late-rt")
				require.Zero(t, len(store.snapshot()))
			} else {
				require.True(t, p.entry == current.entry)
			}
			require.True(t, a.clients.isCurrent(current.entry))
			require.EqualValues(t, 3, current.entry.failureEpoch.Load())
			b.CredentialGeneration = 4
			require.True(t, prepareSnapshot(t, a, b).entry == current.entry)
			require.True(t, a.clientOnEgress(current.entry, a.DirectEgress(), domain.CodexResponsesTransportDefault) == bucket)
			// Even a compatible lower K can't move the ordering fence forward.
			older := c
			older.IdentityRevision, older.CredentialGeneration, older.FailureEpoch = 1, 99, 10
			prepareSnapshot(t, a, older)
			require.EqualValues(t, 3, current.entry.failureEpoch.Load())
			c.CredentialGeneration, c.OAuthRefreshToken, c.CredentialDigest = 6, "newer", [32]byte{3}
			next := prepareSnapshot(t, a, c)
			require.True(t, next.entry != current.entry && a.clients.isCurrent(next.entry))
			require.True(t, a.clientOnEgress(next.entry, a.DirectEgress(), domain.CodexResponsesTransportDefault) != bucket)
		})
	}
}

func TestOAuthPromotionKeepsCASButResetsOrder(t *testing.T) {
	store := &fakeRotationStore{}
	a := NewCodex(nil, nil, nil, RotationDeps{Store: store})
	c := expiredOAuthSnapshot(t)
	c.CredentialGeneration = 99
	first := prepareSnapshot(t, a, c)
	a.rotateWriteback(first.entry, "committed", c.OAuthRefreshToken)
	c.IdentityRevision, c.FailureEpoch = 2, 4
	c.OAuthToken, c.CredentialDigest, c.CredentialGeneration = "committed", [32]byte{}, 0
	c.OAuthExpiresAt = new(c.OAuthExpiresAt.In(time.FixedZone("offset", 3600)))
	current := prepareSnapshot(t, a, c)
	require.True(t, current.entry == first.entry)
	require.EqualValues(t, 4, current.entry.failureEpoch.Load())
	a.rotateWriteback(current.entry, "next", c.OAuthRefreshToken)
	calls := store.snapshot()
	require.Equal(t, 2, len(calls))
	require.True(t, calls[1].expectedAT == "committed" && calls[1].sourceRevision == 2)
	c.OAuthToken, c.CredentialDigest, c.CredentialGeneration = "next", digestRotateNew, 1
	require.True(t, prepareSnapshot(t, a, c).entry != first.entry)
}

func TestOAuthPromotionDuringRotationPreservesCommitAndOrder(t *testing.T) {
	entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	store := &fakeRotationStore{beforeWrite: func(ctx context.Context) {
		close(entered)
		select {
		case <-resume:
		case <-ctx.Done():
			t.Error("rotation write timed out before promotion")
		}
	}}
	a := NewCodex(nil, nil, nil, RotationDeps{Store: store})
	c := expiredOAuthSnapshot(t)
	c.CredentialGeneration = 99
	first := prepareSnapshot(t, a, c)
	go func() {
		defer close(done)
		a.rotateWriteback(first.entry, "committed", c.OAuthRefreshToken)
	}()
	finish := sync.OnceFunc(func() {
		close(resume)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("rotation callback did not finish")
		}
	})
	defer finish()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("rotation write did not start")
	}

	promoted := c
	promoted.IdentityRevision++
	promoted.CredentialGeneration = 7
	current := prepareSnapshot(t, a, promoted)
	require.True(t, current.entry == first.entry)
	require.Equal(t, promoted.IdentityRevision, current.entry.srcRev.Load())
	finish()

	calls := store.snapshot()
	require.Equal(t, 1, len(calls))
	require.Equal(t, c.IdentityRevision, calls[0].sourceRevision)
	receipt := current.entry.rotation.Load()
	require.NotNil(t, receipt)
	require.Equal(t, calls[0].sourceRevision, receipt.revision)

	// Conflicting material is ordered against 7, not the prior revision's 99.
	conflict := promoted
	conflict.OAuthRefreshToken, conflict.CredentialDigest = "different", digestRotateNew
	conflict.CredentialGeneration = 6
	require.True(t, prepareSnapshot(t, a, conflict).entry == current.entry)
	conflict.CredentialGeneration = 8
	next := prepareSnapshot(t, a, conflict)
	require.True(t, next.entry != current.entry && a.clients.isCurrent(next.entry))
}

func TestOAuthExpiryEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		accept bool
	}{
		{"forward", true}, {"two_writers", true}, {"forward_after_failure", true},
		{"unranked", false}, {"unready", false}, {"zero_digest", false}, {"stale_cas", false}, {"failed_cas", false},
		{"wrong_at", false}, {"wrong_rt", false}, {"same_at", false}, {"expiry_only", false}, {"changed_expiry", false},
		{"new_k", false}, {"unknown_k", false}, {"new_upstream", false}, {"different_type", false},
		{"empty_at", false}, {"initial_no_expiry", false}, {"prior_k_commit", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refresh := newCodexMockRefresh(t, codexUpstreamStep{200, `{"access_token":"fresh"}`})
			store := &fakeRotationStore{}
			a := NewCodex(nil, nil, nil, RotationDeps{Store: store})
			old := expiredOAuthSnapshot(t)
			old.CredentialGeneration = 1
			c := old
			c.CredentialGeneration, c.CredentialDigest, c.OAuthToken = 2, digestRotateNew, "incoming"
			switch tc.name {
			case "unranked", "stale_cas", "failed_cas", "wrong_at", "wrong_rt", "prior_k_commit":
				old.CredentialGeneration, c.CredentialGeneration = 0, 0
			case "unready":
				old.CredentialGeneration = 0
			case "zero_digest":
				old.CredentialDigest = [32]byte{}
			case "same_at":
				c.OAuthToken, c.OAuthRefreshToken = old.OAuthToken, "other"
			case "expiry_only":
				c.OAuthToken = old.OAuthToken
				c.OAuthExpiresAt = new(old.OAuthExpiresAt.Add(time.Hour))
			case "changed_expiry":
				c.OAuthExpiresAt = new(old.OAuthExpiresAt.Add(time.Hour))
			case "new_k":
				c.IdentityRevision++
			case "unknown_k":
				old.IdentityRevision, c.IdentityRevision = 0, 0
			case "new_upstream":
				c.CodexAccountID = "different"
			case "different_type":
				old.CredentialType = "" // legacy caller
			case "empty_at":
				c.OAuthToken = ""
			case "initial_no_expiry":
				old.OAuthExpiresAt = nil
			}
			first := prepareSnapshot(t, a, old)
			switch tc.name {
			case "two_writers":
				a.rotateWriteback(first.entry, "local", "local-rt")
				c.OAuthRefreshToken = "remote-rt"
			case "stale_cas":
				store.err = storeerr.ErrStaleCredential
				a.rotateWriteback(first.entry, c.OAuthToken, c.OAuthRefreshToken)
			case "forward_after_failure", "failed_cas":
				store.err = errors.New("test write failed")
				require.PanicsWithValue(t, store.err, func() { a.rotateWriteback(first.entry, c.OAuthToken, c.OAuthRefreshToken) })
			case "wrong_at":
				a.rotateWriteback(first.entry, "different", c.OAuthRefreshToken)
			case "wrong_rt":
				a.rotateWriteback(first.entry, c.OAuthToken, "different")
			case "same_at", "changed_expiry", "new_k":
				a.rotateWriteback(first.entry, c.OAuthToken, c.OAuthRefreshToken)
			case "prior_k_commit":
				a.rotateWriteback(first.entry, c.OAuthToken, c.OAuthRefreshToken)
				c.IdentityRevision++
				metadata := c
				metadata.CredentialDigest = [32]byte{}
				require.True(t, prepareSnapshot(t, a, metadata).entry == first.entry)
			}
			store.err = nil
			next := prepareSnapshot(t, a, c)
			require.True(t, next.entry != first.entry)
			h, err := next.entry.auth.Authorization(t.Context())
			require.NoError(t, err)
			if tc.accept {
				require.Zero(t, refresh.callsN())
				require.True(t, h == "Bearer "+c.OAuthToken)
			} else {
				require.Equal(t, 1, refresh.callsN())
				require.True(t, h == "Bearer fresh")
			}
		})
	}
}

func TestOAuthLeaseDoesNotHideInvalidInput(t *testing.T) {
	a := NewCodex(nil, nil, nil, RotationDeps{})
	c := expiredOAuthSnapshot(t)
	c.CredentialGeneration = 2
	current := prepareSnapshot(t, a, c)
	c.CredentialGeneration, c.CredentialDigest = 0, [32]byte{}
	for _, k := range []int64{1, 0} {
		broken := c
		broken.IdentityRevision, broken.OAuthRefreshToken = k, ""
		_, err := a.Prepare(&broken)
		require.ErrorIs(t, err, errCredentialIncomplete)
		require.True(t, a.clients.isCurrent(current.entry))
	}
	c.CredentialType = credential.TypeSIWC // no SIWC profile; same RT is not enough
	_, err := a.Prepare(&c)
	require.ErrorIs(t, err, errCredentialIncomplete)
}
