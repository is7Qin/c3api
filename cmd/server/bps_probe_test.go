// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/pkg/egress"
)

// TestBPSAdapterSingleInstance pins the shared-instance wiring: the only
// sdkbridge.NewBPSWithTable call lives in the billing stage, the codex stage consumes
// the injected instance, and the probe adapter is built in billing.
func TestBPSAdapterSingleInstance(t *testing.T) {
	for file, want := range map[string]int{
		"wiring_infra.go":   0,
		"wiring_health.go":  0,
		"wiring_billing.go": 1,
		"wiring_codex.go":   0,
		"main.go":           0,
	} {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, want, strings.Count(string(src), "sdkbridge.NewBPSWithTable("), file)
		wantTables := 0
		if file == "wiring_infra.go" {
			wantTables = 1
			require.Contains(t, string(src), "f.bpsClients = sdkbridge.NewBPSClientTable(egressPool)")
		}
		require.Equal(t, wantTables, strings.Count(string(src), "sdkbridge.NewBPSClientTable("), file)
	}
	health, err := os.ReadFile("wiring_health.go")
	require.NoError(t, err)
	require.Contains(t, string(health), "clientResources{codex: codexClients, bps: d.bpsClients}")
	billing, err := os.ReadFile("wiring_billing.go")
	require.NoError(t, err)
	require.Contains(t, string(billing), "sdkbridge.NewBPSWithTable(rdb, d.bpsClients, bpsFailure)")
	require.Contains(t, string(billing), "bpsProbe := &bpsProber{bps: bpsAdapter")
	require.Contains(t, string(billing), "BPSProbe:           bpsProbe")
	codex, err := os.ReadFile("wiring_codex.go")
	require.NoError(t, err)
	require.Contains(t, string(codex), "bps           *sdkbridge.BPS")
	require.Contains(t, string(codex), "bpsAdapter := d.bps")
	mainSrc, err := os.ReadFile("main.go")
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(string(mainSrc), "bpsClients: in.bpsClients"))
	require.Contains(t, string(mainSrc), "bps: bl.bps")
}

// TestBPSProberMapsPrepareFatalToInvalidInput pins the adapter's fixed-400
// mapping for a stored credential the SDK rejects at construction.
func TestBPSProberMapsPrepareFatalToInvalidInput(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = rdb.Close() })
	pool := egress.NewPool(&http.Client{Transport: http.DefaultTransport})
	table := sdkbridge.NewBPSClientTable(pool)
	table.ApplyBatch(domain.ResourceBatch{Gen: 1, Directives: []domain.AccountResourceDirective{{
		AccountID: 1, IdentityRevision: 1, Action: domain.ResourceRetain, PrimaryOK: true, Keep: []domain.RetainedEgress{{Since: 1}},
		BPSClients: []*egress.Client{pool.Direct()},
	}}})
	adapter := sdkbridge.NewBPSWithTable(rdb, table, nil)
	t.Cleanup(func() { _ = adapter.Close() })
	profile, err := sdkbridge.NewBPSLogin(nil).GenerateProfile()
	require.NoError(t, err)
	p := &bpsProber{bps: adapter}

	_, err = p.ProbeAccount(ctx, service.BPSAccountProbeRequest{
		Credential: &domain.AccountCredential{
			AccountID: 1, CredentialType: credential.TypeBPS, IdentityRevision: 1,
			CodexAccountID: "acct", OAuthToken: "not-a-jwt", OAuthRefreshToken: "rt", BPSProfile: profile,
		},
		Format: domain.FormatOpenAIResponses, UpstreamModel: "m", Input: "x",
	})
	require.ErrorIs(t, err, service.ErrInvalidInput)
	require.Contains(t, err.Error(), "BPS probe credential invalid")
	require.NotContains(t, err.Error(), "malformed JWT")
}
