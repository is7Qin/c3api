// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// 用升级前的物理残留造墓碑，不让新版删除主动解绑掩盖读写面的回归。
func seedReentryTombstone(t *testing.T, r *repository.Repository, id int64) {
	t.Helper()
	at := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	require.NoError(t, r.Client.Account.UpdateOneID(id).SetDeletedAt(at).Exec(t.Context()))
}

func TestReentryTerminalPG(t *testing.T) {
	t.Run("historical only", func(t *testing.T) {
		r := newPGReposShared(t)
		ctx := t.Context()
		owner := seedSupplierUser(t, r, "history@example.com")
		tpl := seedPGTemplateOfType(t, r, "history", credential.TypeCodexPAT)
		g := seedPGGroup(t, r, "history")
		a := seedOwnedAccount(t, r, tpl.ID, owner.ID, "old")
		seedPATExtPG(t, r, a.ID, "synthetic")
		bindProxy(t, r, a.ID, seedPGProxyOwned(t, r, owner.ID, "private"))
		require.NoError(t, r.SetAccountGroups(ctx, a.ID, []int64{g.ID}))
		before, err := r.GetAccountWithTemplate(ctx, a.ID)
		require.NoError(t, err)
		require.True(t, before.Ext != nil && before.Proxy != nil && before.UpstreamKey != "")
		seedReentryTombstone(t, r, a.ID)
		for _, scope := range []context.Context{ctx, scopeCtx(owner.ID)} {
			for _, get := range []func(context.Context, int64) (*domain.Account, error){r.GetAccount, r.GetAccountWithTemplate} {
				got, err := get(scope, a.ID)
				require.NoError(t, err)
				require.NotNil(t, got.DeletedAt)
				require.Equal(t, owner.ID, got.SupplierUserID)
				require.Equal(t, before.LifecycleRevision, got.LifecycleRevision)
				require.True(t, got.Ext == nil && got.UpstreamKey == "" && got.Proxy == nil && len(got.ProxyIDs()) == 0)
			}
			_, err = r.GetOwnedAccountExt(scope, a.ID)
			require.ErrorIs(t, err, repository.ErrNotFound)
			_, err = r.GetOwnedAccountCredential(scope, a.ID)
			require.ErrorIs(t, err, repository.ErrNotFound)
			groups, err := r.GetAccountGroups(scope, a.ID)
			require.NoError(t, err)
			require.Equal(t, []int64{}, groups)
		}
	})

	t.Run("mixed batch and direct membership", func(t *testing.T) {
		r := newPGReposShared(t)
		ctx := t.Context()
		owner := seedSupplierUser(t, r, "batch@example.com")
		tpl := seedPGTemplate(t, r)
		g := seedPGGroup(t, r, "group")
		live := seedOwnedAccount(t, r, tpl.ID, owner.ID, "live")
		gone := seedOwnedAccount(t, r, tpl.ID, owner.ID, "gone")
		require.NoError(t, r.SetAccountGroups(ctx, gone.ID, []int64{g.ID}))
		seedReentryTombstone(t, r, gone.ID)
		for _, patch := range []repository.AccountPatch{{Enabled: new(false)}, {SupplierUserID: new(int64(0))}, {GroupIDs: &[]int64{g.ID}}} {
			_, deletedBatchEditErr := r.UpdateAccountsBatch(ctx, []int64{live.ID, gone.ID}, patch)
			require.ErrorIs(t, deletedBatchEditErr, repository.ErrNotFound)
		}
		for _, id := range []int64{live.ID, gone.ID} {
			row, err := r.GetAccount(ctx, id)
			require.NoError(t, err)
			require.Equal(t, owner.ID, row.SupplierUserID)
			require.True(t, row.Enabled)
			require.Equal(t, int64(1), row.LifecycleRevision)
		}
		ids, err := r.GetAccountGroups(ctx, live.ID)
		require.NoError(t, err)
		require.Empty(t, ids)
		for _, scope := range []context.Context{ctx, scopeCtx(owner.ID)} {
			require.ErrorIs(t, r.SetAccountGroups(scope, gone.ID, nil), repository.ErrNotFound)
			require.ErrorIs(t, r.SetAccountGroups(scope, gone.ID, []int64{g.ID}), repository.ErrNotFound)
		}
		physical, err := r.Client.Account.QueryGroups(r.Client.Account.GetX(ctx, gone.ID)).IDs(ctx)
		require.NoError(t, err)
		require.Equal(t, []int64{g.ID}, physical)
	})

	t.Run("no first or replacement ext", func(t *testing.T) {
		r := newPGReposShared(t)
		ctx := t.Context()
		a, ext := seedCodexAccountWithExt(t, r, "bound")
		empty := seedPGAccount(t, r, a.TemplateID, "empty")
		for _, row := range []*domain.Account{a, empty} {
			seedReentryTombstone(t, r, row.ID)
			next := *ext
			next.AccountID, next.CodexEmail, next.CodexAccountID = row.ID, nil, nil
			_, err := r.UpsertAccountExt(ctx, &next)
			require.ErrorIs(t, err, repository.ErrNotFound)
			next.CodexEmail, next.CodexAccountID = new("different@example.com"), new("different")
			inserted, err := r.TryInsertAccountExt(ctx, &next)
			require.ErrorIs(t, err, repository.ErrNotFound)
			require.False(t, inserted)
			_, err = r.AdminUpsertAccountExtCAS(ctx, &next, row.LifecycleRevision)
			require.ErrorIs(t, err, repository.ErrNotFound)
		}
		binding, err := r.FindAccountExtByCodexKey(ctx, *ext.CodexEmail, *ext.CodexAccountID, ext.CredentialType)
		require.NoError(t, err)
		require.Equal(t, a.ID, binding.AccountID)
		n, err := r.Client.AccountExt.Query().Count(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, n)
	})

	t.Run("late failures and recovery", func(t *testing.T) {
		r := newPGReposShared(t)
		ctx := t.Context()
		tpl := seedPGTemplate(t, r)
		at := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
		for _, name := range []string{"failed", "healthy"} {
			a := seedPGAccount(t, r, tpl.ID, name)
			fail := func() error {
				return r.FailAccountCAS(ctx, a.ID, a.IdentityRevision, a.FailureEpoch, domain.FailureSourceSDK, at, "fixture")
			}
			if name == "failed" {
				require.NoError(t, fail())
			}
			seedReentryTombstone(t, r, a.ID)
			before, err := r.GetAccount(ctx, a.ID)
			require.NoError(t, err)
			require.ErrorIs(t, fail(), repository.ErrStaleIdentityRevision)
			require.NoError(t, r.Accounts.SetAccountFailed(ctx, a.ID, at, "late"))
			for _, rev := range []int64{before.LifecycleRevision, before.LifecycleRevision + 1} {
				require.ErrorIs(t, r.RecoverAccountCAS(ctx, a.ID, rev), repository.ErrNotFound)
			}
			after, err := r.GetAccount(ctx, a.ID)
			require.NoError(t, err)
			require.Equal(t, before, after)
		}
	})

	for _, first := range []string{"delete", "groups"} {
		t.Run(first+" locks parent first", func(t *testing.T) {
			r := newPGReposShared(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			g := seedPGGroup(t, r, "target")
			a := seedPGAccount(t, r, seedPGTemplate(t, r).ID, "racing")
			done := make(chan error, 1)
			if first == "delete" {
				tx, err := pgSharedConn(t).Begin(ctx)
				require.NoError(t, err)
				defer tx.Rollback(ctx)
				_, err = tx.Exec(ctx, `UPDATE accounts SET deleted_at=$2 WHERE id=$1`, a.ID, time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC))
				require.NoError(t, err)
				go func() { done <- r.SetAccountGroups(ctx, a.ID, []int64{g.ID}) }()
				waitProxyLock(t)
				require.NoError(t, tx.Commit(ctx))
				require.ErrorIs(t, <-done, repository.ErrNotFound)
			} else {
				err := r.WithTx(ctx, func(tx repository.TxStore) error {
					if err := tx.SetAccountGroups(ctx, a.ID, []int64{g.ID}); err != nil {
						return err
					}
					go func() { done <- r.DeleteAccount(ctx, a.ID) }()
					waitProxyLock(t)
					return nil
				})
				require.NoError(t, err)
				require.NoError(t, <-done)
			}
			ids, err := r.GetAccountGroups(ctx, a.ID)
			require.NoError(t, err)
			require.Equal(t, []int64{}, ids)
			if first == "delete" {
				count, err := r.Client.Account.GetX(ctx, a.ID).QueryGroups().Count(ctx)
				require.NoError(t, err)
				require.Zero(t, count)
			}
		})
	}
}

func TestReentryProxyUnbindPG(t *testing.T) {
	for _, which := range []string{"first", "tail", "private only", "foreign account", "rebound"} {
		t.Run(which, func(t *testing.T) {
			r := newPGReposShared(t)
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			owner := seedSupplierUser(t, r, "owner@example.com")
			tpl := seedPGTemplateOfType(t, r, "bps", credential.TypeBPS)
			first := seedPGProxyOwned(t, r, owner.ID, "private")
			var tail int64
			if which == "private only" || which == "foreign account" {
				// 两项都可见时，外域账号的拒绝只能由账号与私池归属不符触发。
				var err error
				tail, err = r.Proxies.CreateProxy(scopeCtx(owner.ID), createOf(domain.Proxy{Name: "second", Scheme: domain.ProxySchemeHTTP, Host: "second.example", Port: 8081, Enabled: true}))
				require.NoError(t, err)
			} else {
				tail = seedPGProxyNamed(t, r, "platform")
			}
			var old *domain.Account
			err := r.WithTx(ctx, func(tx repository.TxStore) error {
				var err error
				old, err = tx.CreateAccount(ctx, &domain.Account{Name: "old", TemplateID: tpl.ID, SupplierUserID: owner.ID,
					MaxConcurrency: 8, Enabled: true, ProxyID: &first, AdditionalProxyIDs: []int64{tail}})
				return err
			})
			require.NoError(t, err)
			seedReentryTombstone(t, r, old.ID)
			if which == "foreign account" {
				other := seedSupplierUser(t, r, "other@example.com")
				require.NoError(t, r.Client.Account.UpdateOneID(old.ID).SetSupplierUserID(other.ID).Exec(ctx))
				// 错配私池即使管理员能看见，也不能作为可分配组合释放。
				require.ErrorIs(t, r.DeleteProxy(ctx, first), repository.ErrConflict)
			}
			if which == "private only" {
				// 上次改线已经冻结 BPS 授权代际，本次不能改写为当前 K。
				require.NoError(t, r.Client.Account.UpdateOneID(old.ID).SetBpsAuthEpoch(old.IdentityRevision).AddIdentityRevision(1).Exec(ctx))
			}
			target, sibling := first, tail
			if which == "tail" || which == "rebound" {
				target, sibling = tail, first
			}
			before := r.Client.Account.GetX(ctx, old.ID)
			if which != "private only" {
				require.ErrorIs(t, r.DeleteProxy(scopeCtx(owner.ID), first), repository.ErrConflict, "hidden or foreign binding")
				_, err := r.GetProxy(ctx, first)
				require.NoError(t, err)
				after := r.Client.Account.GetX(ctx, old.ID)
				require.Equal(t, before.ProxyID, after.ProxyID)
				require.Equal(t, before.AdditionalProxyIds, after.AdditionalProxyIds)
				require.Equal(t, before.LifecycleRevision, after.LifecycleRevision)
				if which == "foreign account" {
					return
				}
			}
			done := make(chan error, 1)
			switch which {
			case "private only":
				require.NoError(t, r.DeleteProxy(scopeCtx(owner.ID), target))
			case "rebound":
				// 初次扫描只看见旧尾项；等待代理时另一个模板的新引用提交。
				other := seedPGTemplate(t, r)
				var liveID int64
				err := r.WithTx(ctx, func(tx repository.TxStore) error {
					live, err := tx.CreateAccount(ctx, &domain.Account{Name: "new", TemplateID: other.ID, MaxConcurrency: 8, Enabled: true, ProxyID: &target})
					if err != nil {
						return err
					}
					liveID = live.ID
					go func() { done <- r.DeleteProxy(ctx, target) }()
					waitProxyLock(t)
					return nil
				})
				require.NoError(t, err)
				require.NoError(t, <-done)
				live, err := r.GetAccount(ctx, liveID)
				require.NoError(t, err)
				require.Empty(t, live.ProxyIDs())
				require.Equal(t, int64(2), live.IdentityRevision)
			case "tail":
				// 整组释放必须等另一项的锁，不只锁待删代理。
				tx, err := pgSharedConn(t).Begin(ctx)
				require.NoError(t, err)
				defer tx.Rollback(ctx)
				_, err = tx.Exec(ctx, `SELECT id FROM proxies WHERE id=$1 FOR UPDATE`, sibling)
				require.NoError(t, err)
				go func() { done <- r.DeleteProxy(ctx, target) }()
				waitProxyLock(t)
				require.NoError(t, tx.Commit(ctx))
				require.NoError(t, <-done)
			default:
				require.NoError(t, r.DeleteProxy(ctx, target))
			}
			after := r.Client.Account.GetX(ctx, old.ID)
			require.Nil(t, after.ProxyID)
			require.Equal(t, []int64{}, after.AdditionalProxyIds)
			require.Equal(t, before.DeletedAt, after.DeletedAt)
			require.Equal(t, before.LifecycleRevision+1, after.LifecycleRevision)
			require.Equal(t, before.IdentityRevision+1, after.IdentityRevision)
			require.Equal(t, before.FailureEpoch, after.FailureEpoch)
			require.Equal(t, &old.IdentityRevision, after.BpsAuthEpoch)
			_, err = r.GetProxy(ctx, target)
			require.ErrorIs(t, err, repository.ErrNotFound)
			_, err = r.GetProxy(ctx, sibling)
			require.NoError(t, err)
		})
	}
}

func TestReentryOldRotationPG(t *testing.T) {
	r := newPGReposShared(t)
	ctx := t.Context()
	a, ext := seedCodexAccountWithExt(t, r, "source")
	live := seedPGAccount(t, r, a.TemplateID, "target")
	store := r.AccountExts
	old := rotationWrite(a.ID, a.IdentityRevision, *ext.CodexOAuthToken, "rotated", "fixture", nil)
	missing := old
	missing.AccountID = live.ID
	liveMissingExtErr := store.WriteOAuthRotationCAS(ctx, missing)
	require.ErrorIs(t, liveMissingExtErr, repository.ErrNotFound)
	seedReentryTombstone(t, r, a.ID)
	require.NoError(t, store.WriteOAuthRotationCAS(ctx, old))
	require.ErrorIs(t, store.WriteOAuthRotationCAS(ctx, old), repository.ErrStaleCredential)
	old.ExpectedAccessToken = old.AccessToken
	old.AccessToken = "newer"
	// 模拟原子转交：旧读已在途，父锁后复核不能覆盖新绑定。
	tx, err := pgSharedConn(t).Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `UPDATE accounts SET identity_revision=identity_revision+1 WHERE id=$1`, a.ID)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- store.WriteOAuthRotationCAS(ctx, old) }()
	waitProxyLock(t)
	tag, err := tx.Exec(ctx, `UPDATE account_exts SET account_id=$2 WHERE account_id=$1`, a.ID, live.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), tag.RowsAffected())
	require.NoError(t, tx.Commit(ctx))
	movedRotationErr := <-done
	require.ErrorIs(t, movedRotationErr, repository.ErrStaleIdentityRevision)
	old.ExpectedIdentityRevision++ // 即使 K 相同，已删且无 ext 仍是 stale。
	require.ErrorIs(t, store.WriteOAuthRotationCAS(ctx, old), repository.ErrStaleIdentityRevision)
	require.ErrorIs(t, store.WriteOAuthRotationCAS(scopeCtx(42), old), repository.ErrNotFound)
	require.True(t, currentAccessToken(t, r, live.ID) == "rotated")
}
