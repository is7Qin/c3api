// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

func TestReentryBindingIDPG(t *testing.T) {
	r := newPGReposShared(t)
	ctx := t.Context()
	conn := pgSharedConn(t)
	tpl := seedPGTemplateOfType(t, r, "bound", credential.TypeCodexPAT)
	gid := seedPGGroup(t, r, "group").ID
	id := u39CreateAccount(t, r, tpl.ID, "account")
	seedPATExtPG(t, r, id, "fixture")
	require.NoError(t, r.Accounts.SetAccountGroups(ctx, id, []int64{gid}))
	for _, invalid := range []int64{0, -1} {
		tag, err := conn.Exec(ctx, `UPDATE account_exts SET id=$1 WHERE account_id=$2`, invalid, id)
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected())
		t.Run("group", func(t *testing.T) {
			_, err := r.Groups.LoadGroupAccounts(ctx, gid)
			require.Error(t, err, "non-positive binding ID %d", invalid)
		})
		t.Run("full", func(t *testing.T) {
			_, _, err := r.Groups.LoadGroupsAccountsFull(ctx)
			require.Error(t, err, "non-positive binding ID %d", invalid)
		})
		admin, err := r.AccountExts.GetAccountExt(ctx, id)
		require.NoError(t, err)
		require.Zero(t, admin.BindingID)
	}
	// Projection still isolates an incompatible provider first, while a
	// legacy extension on a static template is not a binding at all.
	u39RetypeExt(t, conn, id, credential.TypeBPS)
	rows, err := r.Groups.LoadGroupAccounts(ctx, gid)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.Len(t, r.Groups.LastAccountExtMismatches(), 1)
	u39RetypeExt(t, conn, id, credential.TypeCodexPAT)
	static := seedPGTemplateOfType(t, r, "static", credential.TypeAPIKey)
	require.NoError(t, r.Client.Account.UpdateOneID(id).SetTemplateID(static.ID).Exec(ctx))
	groups, _, err := r.Groups.LoadGroupsAccountsFull(ctx)
	require.NoError(t, err)
	require.Len(t, groups[gid], 1)
	require.NotNil(t, groups[gid][0].Ext)
}

func TestReentrySnapshotPG(t *testing.T) {
	for _, mode := range []string{"full", "group"} {
		t.Run(mode, func(t *testing.T) {
			r := newPGReposShared(t)
			tpl := seedPGTemplateOfType(t, r, "tpl", credential.TypeCodexPAT)
			seedTemplateExt(t, r, &domain.TemplateExt{TemplateID: tpl.ID, CredentialType: tpl.CredentialType, StripImageTools: new(false)})
			gid := seedPGGroup(t, r, "group").ID
			pid := seedPGProxyNamed(t, r, "proxy")
			a1 := u39CreateAccount(t, r, tpl.ID, "before")
			seedPATExtPG(t, r, a1, "before")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			require.NoError(t, r.Client.Account.UpdateOneID(a1).SetProxyID(pid).SetIdentityRevision(7).SetFailureEpoch(8).AddGroupIDs(gid).Exec(ctx))
			originalBindingID, err := r.Client.AccountExt.Query().OnlyID(ctx)
			require.NoError(t, err)

			// 独立连接先准备转交，在读者扫完账号、尚未取模板时才提交。
			tx, err := r.Client.Tx(ctx)
			require.NoError(t, err)
			defer tx.Rollback()
			require.NoError(t, tx.Account.UpdateOneID(a1).ClearGroups().SetDeletedAt(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)).Exec(ctx))
			created, err := tx.Account.Create().SetName("after").SetTemplateID(tpl.ID).SetUpstreamKey("").SetProxyID(pid).AddGroupIDs(gid).Save(ctx)
			require.NoError(t, err)
			a2 := created.ID
			require.NoError(t, tx.AccountExt.UpdateOneID(originalBindingID).SetAccountID(a2).SetCodexPatKey("after").Exec(ctx))
			require.NoError(t, tx.Proxy.UpdateOneID(pid).SetPort(1081).Exec(ctx))
			require.NoError(t, tx.TemplateExt.Update().SetStripImageTools(true).Exec(ctx))

			bar := newQueryBarrier(func(q string) bool { return strings.Contains(q, `FROM "templates"`) })
			defer bar.releaseAll()
			reader := newBarrierRepos(t, bar)
			load := func() ([]*domain.Account, error) {
				if mode == "full" {
					groups, _, err := reader.Groups.LoadGroupsAccountsFull(ctx)
					return groups[gid], err
				}
				return reader.Groups.LoadGroupAccountsScoped(ctx, gid, nil)
			}
			var before []*domain.Account
			done := make(chan error, 1)
			go func() {
				var err error
				before, err = load()
				done <- err
			}()
			select {
			case <-bar.reached:
			case err := <-done:
				require.NoError(t, err)
				t.Fatal("loader skipped the template query")
			case <-ctx.Done():
				t.Fatal("loader did not reach the template query")
			}
			require.NoError(t, tx.Commit())
			bar.releaseAll()
			require.NoError(t, <-done)
			after, err := load()
			require.NoError(t, err)
			loadedBeforeCommit, loadedAfterCommit := fenceAccountIDs(before), fenceAccountIDs(after)
			require.Equal(t, []int64{a1}, loadedBeforeCommit)
			require.Equal(t, []int64{a2}, loadedAfterCommit)
			for _, account := range []*domain.Account{before[0], after[0]} {
				require.NotNil(t, account.Ext)
				require.Equal(t, account.ID, account.Ext.AccountID)
				require.Equal(t, originalBindingID, account.Ext.BindingID)
				require.Equal(t, &account.Name, account.Ext.CodexPATKey)
				require.NotNil(t, account.Proxy)
			}
			require.Equal(t, int64(7), before[0].IdentityRevision)
			require.Equal(t, int64(8), before[0].FailureEpoch)
			require.Equal(t, 1080, before[0].Proxy.Port)
			require.False(t, before[0].Template.StripImageTools)
			require.Equal(t, int64(1), after[0].IdentityRevision)
			require.Equal(t, int64(1), after[0].FailureEpoch)
			require.Equal(t, 1081, after[0].Proxy.Port)
			require.True(t, after[0].Template.StripImageTools)
			admin, err := r.AccountExts.GetAccountExt(ctx, a2)
			require.NoError(t, err)
			require.Zero(t, admin.BindingID, "绑定只在调度投影读取")
		})
	}

	t.Run("active parents", func(t *testing.T) {
		ctx := t.Context()
		var membershipSQL, extSQL string
		// 取实际发出的两条零参数语句，在未变的夹具上验证数据库返回量，而非 Go 过滤后的长度。
		r := newBarrierRepos(t, newQueryBarrier(func(q string) bool {
			switch {
			case matchesAccountExts(q):
				extSQL = q
			case strings.Contains(q, "account_groups"):
				membershipSQL = q
			}
			return false
		}))
		conn := pgSharedConn(t)
		_, empty, err := r.Groups.LoadGroupsAccountsFull(ctx)
		require.NoError(t, err)
		require.NotNil(t, empty, "空全集不等于装载器无全集能力")
		require.Empty(t, empty)
		tpl := seedPGTemplateOfType(t, r, "tpl", credential.TypeCodexPAT)
		gid := seedPGGroup(t, r, "group").ID
		deletedGroup := seedPGGroup(t, r, "deleted").ID
		dead := u39CreateAccount(t, r, tpl.ID, "dead")
		bad := u39CreateAccount(t, r, tpl.ID, "bad")
		live := u39CreateAccount(t, r, tpl.ID, "no-ext")
		ungrouped := u39CreateAccount(t, r, tpl.ID, "ungrouped")
		for _, id := range []int64{dead, bad} {
			seedPATExtPG(t, r, id, "fixture")
			require.NoError(t, r.Accounts.SetAccountGroups(ctx, id, []int64{gid}))
		}
		u39RetypeExt(t, conn, bad, credential.TypeBPS)
		require.NoError(t, r.Client.Account.UpdateOneID(dead).SetDeletedAt(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)).Exec(ctx))
		require.NoError(t, r.Accounts.SetAccountGroups(ctx, live, []int64{gid, deletedGroup}))
		require.NoError(t, r.Groups.DeleteGroup(ctx, deletedGroup))
		membershipSQL, extSQL = "", ""
		groups, all, err := r.Groups.LoadGroupsAccountsFull(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []int64{live, ungrouped}, fenceAccountIDs(all))
		require.Equal(t, []int64{live}, fenceAccountIDs(groups[gid]))
		require.Nil(t, groups[gid][0].Ext)
		require.NotContains(t, groups, deletedGroup)
		require.Len(t, r.Groups.LastAccountExtMismatches(), 1)
		require.Equal(t, bad, r.Groups.LastAccountExtMismatches()[0].AccountID)
		count := func(t *testing.T, query string) int {
			t.Helper()
			require.NotEmpty(t, query)
			var n int
			require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM (`+query+`) AS rows`).Scan(&n))
			return n
		}
		t.Run("membership", func(t *testing.T) {
			const activeEdges = 3 // 两条无 ext 活号边（含已删组）+ 一条错配活号边。
			rowsReturnedByMembershipSQL := count(t, membershipSQL)
			require.Equal(t, activeEdges, rowsReturnedByMembershipSQL)
		})
		t.Run("ext", func(t *testing.T) { require.Equal(t, 1, count(t, extSQL)) })
		rows, err := r.Groups.NewBatch().LoadGroup(ctx, deletedGroup)
		require.NoError(t, err)
		require.Equal(t, []int64{live}, fenceAccountIDs(rows))
		require.Empty(t, r.Groups.LastAccountExtMismatches())
	})

	t.Run("template ext changed without parent edit", func(t *testing.T) {
		ctx := t.Context()
		r := newPGReposShared(t)
		tpl := seedPGTemplateOfType(t, r, "tpl", credential.TypeCodexPAT)
		seedTemplateExt(t, r, &domain.TemplateExt{TemplateID: tpl.ID, CredentialType: tpl.CredentialType, StripImageTools: new(false)})
		g1, g2 := seedPGGroup(t, r, "first"), seedPGGroup(t, r, "second")
		id := u39CreateAccount(t, r, tpl.ID, "shared")
		require.NoError(t, r.Accounts.SetAccountGroups(ctx, id, []int64{g1.ID, g2.ID}))
		batch := r.Groups.NewBatch()
		load := func(gid int64) *domain.Template {
			t.Helper()
			rows, err := batch.LoadGroup(ctx, gid)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			return rows[0].Template
		}
		templateBeforeChange := load(g1.ID)
		require.NoError(t, r.Client.TemplateExt.Update().SetStripImageTools(true).Exec(ctx))
		templateAfterChange := load(g2.ID)
		require.Equal(t, templateBeforeChange.UpdatedAt, templateAfterChange.UpdatedAt)
		require.NotSame(t, templateBeforeChange, templateAfterChange)
		require.False(t, templateBeforeChange.StripImageTools)
		require.True(t, templateAfterChange.StripImageTools)
		require.Same(t, templateAfterChange, load(g1.ID))
	})
}
