// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/egress"
)

func TestBPSEgressResourcesShareBatch(t *testing.T) {
	pool := egress.NewPool(&http.Client{Transport: http.DefaultTransport})
	codex := sdkbridge.NewClientTable()
	bps := sdkbridge.NewBPSClientTable(pool)
	resources := clientResources{codex: codex, bps: bps}
	provider := sdkbridge.NewCodex(nil, pool, codex, sdkbridge.RotationDeps{})
	_, err := provider.Prepare(&domain.AccountCredential{AccountID: 1, PATKey: "test"})
	require.NoError(t, err)
	ad := sdkbridge.NewBPSWithTable(nil, bps, nil)
	defer ad.Close()
	bound := pool.For(egress.Spec{Scheme: "http", Host: "test.invalid", Port: 8000})
	key := domain.EgressResourceKey(egress.ResourceKey(bound))
	old := domain.ResourceBatch{Gen: 1, Directives: []domain.AccountResourceDirective{{AccountID: 2,
		Action: domain.ResourceRetain, Primary: key, PrimaryOK: true, BPSClients: []*egress.Client{bound}, Keep: []domain.RetainedEgress{{Key: key, Since: 1}, {Since: 1}}, IdentityRevision: 7}}}
	resources.ApplyBatch(old)
	require.ElementsMatch(t, []int64{1, 2}, resources.Accounts())
	_, err = provider.Prepare(&domain.AccountCredential{AccountID: 2, PATKey: "test-2"})
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{1, 2}, resources.Accounts(), "shared IDs participate only once")
	require.Same(t, bound, ad.ProbeEgress(2, bound.Spec))
	require.Nil(t, ad.ProbeEgress(2, egress.Spec{}))
	resources.ApplyBatch(domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{
		{AccountID: 1, Action: domain.ResourceDelete}, {AccountID: 2, Action: domain.ResourceDelete},
	}})
	pool.Detach(nil)
	require.Equal(t, domain.ResourceSuperseded, resources.ApplyBatch(old), "a stale batch is never revalidated")
	require.Empty(t, resources.Accounts())
	require.Nil(t, codex.Get(1))
	require.Nil(t, ad.ProbeEgress(2, bound.Spec))
	require.Zero(t, pool.Size(), "late probes must not register an egress after removal")
}
