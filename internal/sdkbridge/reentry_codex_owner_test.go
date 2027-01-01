// SPDX-License-Identifier: AGPL-3.0-or-later

package sdkbridge

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

func TestReentryCodexOwner(t *testing.T) {
	require.True(t, CredOwner(nil) == [16]byte{} && Prepared{}.Owner() == [16]byte{})
	base := domain.AccountCredential{AccountID: 9, CredentialType: credential.TypeCodexPAT,
		CodexAccountID: "workspace", PATKey: strings.Repeat("p", 513), InstallationID: "install", IdentityRevision: 1, FailureEpoch: 1}
	owner := CredOwner(&base)
	require.True(t, owner != [16]byte{})
	require.Zero(t, testing.AllocsPerRun(100, func() { _ = CredOwner(&base) }))

	t.Run("all_account_bits", func(t *testing.T) {
		for i := range 64 {
			other := base
			other.AccountID ^= int64(uint64(1) << i)
			require.True(t, owner != CredOwner(&other))
		}
	})
	t.Run("cold_rebuild", func(t *testing.T) {
		next := base
		next.IdentityRevision++
		require.True(t, owner == CredOwner(&next))
		next.FailureEpoch++
		require.True(t, owner == CredOwner(&next))
		next.InstallationID = "reinstalled"
		next.ResourceGeneration++
		p := mustPrepare(t, NewCodex(nil, testEgressPool(nil), nil, RotationDeps{}), &next)
		require.True(t, owner == p.Owner())
	})
	t.Run("field_boundaries", func(t *testing.T) {
		left, right := base, base
		right.PATKey = right.PATKey[:len(right.PATKey)-1] + "q"
		require.True(t, CredOwner(&left) != CredOwner(&right))
		left.CodexAccountID, left.PATKey = "ab", "c"
		right.CodexAccountID, right.PATKey = "a", "bc"
		require.True(t, CredOwner(&left) != CredOwner(&right))
		left.CodexAccountID, right.PATKey = "a\xffb", "b\xffc"
		require.True(t, CredOwner(&left) != CredOwner(&right))
	})
}

// A shared thread is not a shared connection. Hold the old Prepared beyond
// retirement and drain it only after the replacement's bucket is already warm.
func TestReentryCodexOwnerBuckets(t *testing.T) {
	up := newWSReuseUpstream(t, "", wsReuseStep{id: "done"})
	a, _ := wsReuseCodex(t, up)
	eg := a.DirectEgress()
	key := clientKey{proxy: egressDigest(eg), transport: domain.CodexResponsesTransportWS.Key()}
	first := wsReuseCred()
	first.CredentialType, first.CodexAccountID = credential.TypeCodexPAT, "workspace"
	first.InstallationID, first.ResourceGeneration = "install", 1
	second := *first
	second.AccountID++
	second.ResourceGeneration++
	thread := newWSReuseSess(first.InstallationID).identity()
	turn := func(p Prepared) {
		t.Helper()
		resp, err := a.StreamBodyPrepared(t.Context(), p, eg, []byte(`{"model":"gpt-5.6","input":[]}`), thread, domain.CodexResponsesTransportWS)
		require.True(t, err == nil)
		require.True(t, strings.Contains(readAndCloseBody(t, resp.Body), "response.completed"))
	}
	apply := func(gen uint64, ds ...domain.AccountResourceDirective) {
		t.Helper()
		require.Equal(t, domain.ResourceInstalled, a.clients.ApplyBatch(domain.ResourceBatch{Gen: gen, Directives: ds}))
	}
	apply(1, retainFrom(*first, 1, 1, eg))
	old := mustPrepare(t, a, first)
	turn(old)
	outgoing := testCachedClient(a, old.entry, key)
	require.True(t, outgoing != nil)
	require.Equal(t, 1, up.upgradeCount())

	apply(2, domain.AccountResourceDirective{Action: domain.ResourceDelete, AccountID: first.AccountID}, retainFrom(second, 2, 2, eg))
	require.Zero(t, len(testEntryBuckets(a, old.entry)))
	up.waitClosed(t, 1, "retired")
	current := mustPrepare(t, a, &second)
	require.True(t, old.entry != current.entry && old.entry.auth != current.entry.auth)
	turn(current)
	warm := testCachedClient(a, current.entry, key)
	require.True(t, warm != nil && warm != outgoing)
	require.Equal(t, 2, up.upgradeCount())

	turn(old)
	up.waitClosed(t, 1, "drained")
	require.Zero(t, len(testEntryBuckets(a, old.entry)))
	require.False(t, a.clients.evictIfCurrent(old.entry))
	turn(current)
	require.True(t, warm == testCachedClient(a, current.entry, key))
	require.Equal(t, 3, up.upgradeCount())
	require.Equal(t, 4, len(up.wsRequestTS()), "one upstream round for each dispatch")
	require.Equal(t, 1, up.openCount())
	require.Zero(t, up.postCount())
	apply(3, domain.AccountResourceDirective{Action: domain.ResourceDelete, AccountID: second.AccountID})
	up.waitClosed(t, 1, "final")
	require.Zero(t, up.openCount())
	require.True(t, old.Owner() != current.Owner())
}
