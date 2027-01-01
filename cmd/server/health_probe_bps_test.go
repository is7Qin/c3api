// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/egress"
)

func TestProbeFirstEnabledEgressBPSHealth(t *testing.T) {
	a := probeAcc(7, probeTpl(9, credential.TypeBPS, domain.FormatOpenAIResponses), 3, "")
	a.Ext = &domain.AccountExt{AccountID: 7, CredentialType: credential.TypeBPS}
	a.FailureEpoch, a.BPSAuthEpoch = 5, 2
	require.NoError(t, a.SetProxyIDs([]int64{7, 8, 9}))
	a.Proxy = &domain.Proxy{ID: 7, Scheme: domain.ProxySchemeHTTP, Host: "p7.example", Port: 3128}
	a.AdditionalProxies = []*domain.Proxy{
		{ID: 8, Scheme: domain.ProxySchemeHTTP, Host: "p8.example", Port: 3128, Enabled: true},
		{ID: 9, Scheme: domain.ProxySchemeHTTP, Host: "p9.example", Port: 3128, Enabled: true},
	}
	pool := egress.NewPool(&http.Client{Transport: http.DefaultTransport})
	table := sdkbridge.NewBPSClientTable(pool)
	primary := pool.For(a.AdditionalProxies[0].EgressSpec())
	other := pool.For(a.AdditionalProxies[1].EgressSpec())
	d := domain.AccountResourceDirective{AccountID: a.ID, IdentityRevision: 3, FailureEpoch: 5, BPSAuthEpoch: 2,
		Action: domain.ResourceRetain, PrimaryOK: true, Primary: egress.ResourceKey(primary), BPSClients: []*egress.Client{primary, other},
		Keep: []domain.RetainedEgress{{Key: egress.ResourceKey(primary), Since: 1}, {Key: egress.ResourceKey(other), Since: 1}, {Since: 1}}}
	table.ApplyBatch(domain.ResourceBatch{Gen: 1, Directives: []domain.AccountResourceDirective{d}})
	adapter := sdkbridge.NewBPSWithTable(nil, table, nil)
	var clients []*egress.Client
	var cred domain.AccountCredential
	probe := bpsHealthProbe(adapter.ProbeEgress, func(ctx context.Context, c domain.AccountCredential, eg *egress.Client) error {
		_, ok := ctx.Deadline()
		require.True(t, ok)
		clients = append(clients, eg)
		cred = c
		return nil
	})
	fn := newHealthProber(probeLookup(map[int64]*domain.Account{7: a}), probeRuntimeActive(), nil, time.Second, probe)
	key := scheduler.HealthKey{AccountID: 7, Quality: "*", Identity: healthTestIdentity, IdentityRevision: 3}
	for range 2 {
		require.NoError(t, fn(context.Background(), key))
	}
	require.Len(t, clients, 2)
	require.Equal(t, "p8.example", clients[0].Spec.Host)
	require.Same(t, clients[0], clients[1])
	require.Equal(t, int64(3), cred.IdentityRevision)
	require.Equal(t, int64(5), cred.FailureEpoch)
	require.Equal(t, int64(2), cred.BPSAuthEpoch)
	a.Proxy = &domain.Proxy{ID: 7, Enabled: true}
	require.NoError(t, fn(context.Background(), key))
	require.Len(t, clients, 3)
	require.Same(t, clients[0], clients[2], "零规格首项不得遮住可用尾项")
	a.AdditionalProxies = []*domain.Proxy{{ID: 8, Enabled: true}, {ID: 9, Enabled: true}}
	require.Error(t, fn(context.Background(), key))
	a.Proxy, a.AdditionalProxies = nil, nil
	require.Error(t, fn(context.Background(), key))
	require.Len(t, clients, 3, "全部不可用时不得调用 BPS")
	require.NoError(t, a.SetProxyIDs(nil))
	require.Error(t, fn(context.Background(), key), "a stale probe cannot authorize direct egress")
	d.Primary, d.Keep = domain.EgressResourceKey{}, []domain.RetainedEgress{{Since: 1}}
	d.BPSClients = []*egress.Client{pool.Direct()}
	table.ApplyBatch(domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{d}})
	require.NoError(t, fn(context.Background(), key))
	require.Len(t, clients, 4)
	require.Same(t, pool.Direct(), clients[3])
}

func TestHealthProbeBPSFailsClosedWithoutDedicatedAdapter(t *testing.T) {
	tpl := probeTpl(9, credential.TypeBPS, domain.FormatOpenAIResponses)
	fn := probeFn(t, probeLookup(map[int64]*domain.Account{
		7: probeAcc(7, tpl, 3, ""),
	}), nil)
	err := fn(context.Background(), scheduler.HealthKey{AccountID: 7, Quality: "*", Identity: healthTestIdentity, IdentityRevision: 3})
	require.EqualError(t, err, "health probe: BPS adapter not wired for account 7")
}
