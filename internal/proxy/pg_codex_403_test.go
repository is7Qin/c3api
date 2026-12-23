// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

func TestPGCodex403TwoInstances(t *testing.T) {
	const old, fresh, rt = "private-old", "private-new", "private-rt"
	ctx := t.Context()
	repos := modelsPGTestDB(t)
	tpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "codex", CredentialType: credential.TypeCodexOAuth, ModelMapping: domain.ModelMapping{},
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponsesWS}, Models: []string{"gpt-4o"},
	})
	require.NoError(t, err)
	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "g", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)
	acc, err := repos.Accounts.CreateAccount(ctx, &domain.Account{Name: "a", TemplateID: tpl.ID, Enabled: true, MaxConcurrency: 4})
	require.NoError(t, err)
	require.NoError(t, repos.Accounts.SetAccountGroups(ctx, acc.ID, []int64{g.ID}))
	ext := codexOAuthExt(acc.ID, old, rt)
	ext.CodexIdentity.InstallationID = "11111111-2222-3333-4444-555555555555"
	ext.CodexOAuthExpiresAt = nil
	_, err = repos.AccountExts.UpsertAccountExt(ctx, ext)
	require.NoError(t, err)

	// A's first dial refreshes via the SDK and the real CAS. B keeps its original view.
	up, wire := newCodexWSUpstream(t, []int{401, 403}, 0)
	refresh := newCodexWSRefreshMock(t, codexUpStep{status: 200, body: `{"access_token":"private-new","refresh_token":"private-rt"}`})
	fx := newRejectWarnFixture(t)
	now := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)
	instance := func(name string) *Proxy {
		pool := testEgressPool(newProxyOfficialRewriteTransportWithAssert(t, up.URL))
		clients := sdkbridge.NewClientTable()
		sched := scheduler.New(scheduler.Config{SyncInterval: time.Hour, Egress: pool,
			ClientResources: clients, RetireThread: clients.RetireThread}, repos.Groups,
			rule.New(rule.Config{}, repos.Rules, nil, nil, nil), nil, nil, nil, nil)
		require.NoError(t, sched.InvalidateAllSync())
		publishTestRoutes(t, sched)
		adapter := sdkbridge.NewCodex(nil, pool, clients, sdkbridge.RotationDeps{Store: repos.AccountExts, Log: fx.logger},
			sdkbridge.Options{InstanceSrc: name, WarnGate: sdkbridge.NewWarnGate(time.Minute, func() time.Time { return now })})
		return New(Config{}, sched, nil, nil, nil, fx.logger, nil, nil, Deps{Codex: adapter})
	}
	a, b := instance("a"), instance("b")
	lease := func(p *Proxy) *api.Selection {
		t.Helper()
		s, err := p.sched.Select(g.ID, domain.FormatOpenAIResponsesWS, "gpt-4o")
		require.NoError(t, err)
		require.Equal(t, acc.ID, s.AccountID)
		return s
	}
	first, held, remote := lease(a), lease(a), lease(b)
	original := api.SnapshotRowXID(first)
	require.Positive(t, original)
	require.Equal(t, original, api.SnapshotRowXID(remote))
	k := first.HandleOrDetached().Credential().IdentityRevision
	require.Positive(t, k)
	row := func() int64 {
		t.Helper()
		accounts, err := repos.Groups.LoadGroupAccounts(ctx, g.ID)
		require.NoError(t, err)
		require.Len(t, accounts, 1)
		require.Equal(t, k, accounts[0].IdentityRevision)
		require.True(t, *accounts[0].Ext.CodexOAuthToken == fresh && *accounts[0].Ext.CodexOAuthRefreshToken == rt)
		return accounts[0].Ext.SnapshotRowXID
	}

	// Dispatch a real, previously reserved lease. Join the WS handler before inspecting
	// the gate or advancing its clock. The client close frame alone does not fence logging.
	var samples int
	dial := func(p *Proxy, s *api.Selection, node, sent, snapshot, local string, xid int64) {
		t.Helper()
		require.Equal(t, xid, api.SnapshotRowXID(s))
		before := wire.upgradesN()
		id := fmt.Sprintf("request-%d", before)
		done := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			client, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer client.CloseNow()
			_, _, _, handled, err := p.wsAttempt.call(r.Context(), w, r, id, g.ID, time.Now(), s, "gpt-4o", nil,
				attemptState{client: client, firstTyp: websocket.MessageText, first: []byte(wsRoundCreate)})
			if err != nil || !handled {
				t.Error("403 should be handled on the original account")
			}
		}))
		defer server.Close()
		client := dialResponsesWS(t, server)
		defer client.CloseNow()
		require.Equal(t, `{"error":{"message":"upstream rejected request"},"type":"error"}`, string(readResponsesWSFrame(t, client)))
		readResponsesWSClose(t, client, websocket.StatusNormalClosure)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("native handler did not exit")
		}
		refreshed := "no"
		if before == 0 {
			require.True(t, wire.header(0).Get("Authorization") == "Bearer "+old)
			before++
			refreshed = "yes"
		}
		require.Equal(t, before+1, wire.upgradesN())
		require.True(t, wire.header(before).Get("Authorization") == "Bearer "+sent)
		recs := fx.codex403Records(t)
		if node == "" {
			require.Len(t, recs, samples, "repeat on this instance should be suppressed")
			return
		}
		samples++
		require.Len(t, recs, samples)
		rec := recs[samples-1]
		require.NotContains(t, fmt.Sprint(rec), "private-")
		require.Equal(t, id, rec["request_id"])
		require.Equal(t, node, rec["instance_src"])
		require.Equal(t, float64(xid), rec["snapshot_row_xid"])
		require.Equal(t, float64(k), rec["source_identity_revision"])
		require.Equal(t, refreshed, rec["dial_refreshed"])
		require.Equal(t, "same", rec["dial_vs_sdk"])
		require.Equal(t, snapshot, rec["dial_vs_snapshot"])
		require.Equal(t, local, rec["dial_vs_local_commit"])
		require.Equal(t, "positive", rec["dial_length"])
	}
	dial(a, first, "a", fresh, "different", "same", original)
	updated := row()
	require.NotEqual(t, original, updated)
	dial(a, lease(a), "", fresh, "", "", original)
	dial(b, remote, "b", old, "same", "unknown", original)
	now = now.Add(time.Minute)
	a.sched.InvalidateGroup(g.ID)
	publishTestRoutes(t, a.sched) // Flush the staged view without starting a background compiler.
	dial(a, lease(a), "a", fresh, "same", "unknown", updated)
	dial(b, lease(b), "b", old, "same", "unknown", original)

	// Equal material, distinct row version. B first learns of the new AT here.
	require.NoError(t, repos.AccountExts.WriteOAuthRotationCAS(ctx, domain.RotationWrite{
		AccountID: acc.ID, ExpectedIdentityRevision: k, ExpectedAccessToken: fresh, AccessToken: fresh, RefreshToken: rt,
	}))
	rewritten := row()
	require.NotEqual(t, updated, rewritten)
	b.sched.InvalidateGroup(g.ID)
	publishTestRoutes(t, b.sched)
	now = now.Add(time.Minute)
	dial(a, held, "a", fresh, "different", "unknown", original)
	dial(b, lease(b), "b", fresh, "same", "unknown", rewritten)
	now = now.Add(time.Minute)
	dial(a, lease(a), "a", fresh, "same", "unknown", updated)
	dial(b, lease(b), "b", fresh, "same", "unknown", rewritten)
	require.Equal(t, 1, refresh.callsN())
	require.Equal(t, rewritten, row())
}
