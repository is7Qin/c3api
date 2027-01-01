// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// ---------------------------------------------------------------------------
// codex 批量导入 service 层真实 PG（幂等矩阵/事务回滚/缺省断言/快照生效
// ——基座同 signup_bootstrap_pg_test.go：测试私有 clone）。
// ---------------------------------------------------------------------------

// newCodexImportPG 测试私有 clone 上的服务（模板/组种子齐备）。
func newCodexImportPG(t *testing.T) (*Service, *repository.Repository) {
	t.Helper()
	return codexImportOnPool(t, pgtest.OpenPool(t, pgtest.Clone(t)))
}

func codexImportOnPool(t *testing.T, pool *pgxpool.Pool) (*Service, *repository.Repository) {
	t.Helper()
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithPG(t.Context(), entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	svc := New(Deps{Store: repos, Scheduler: nil, Invalidate: NopInvalidator{}, Publisher: nil, RuleReload: nil, Auth: nil, Log: nil, EmailCodeStore: testEmailCodes})
	return svc, repos
}

func seedCodexImportTemplates(t *testing.T, repos *repository.Repository) (oauthTpl, patTpl int64, groupID int64) {
	t.Helper()
	ctx := context.Background()
	ot, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "codex-oauth-tpl", CredentialType: credential.TypeCodexOAuth,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	pt, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "codex-pat-tpl", CredentialType: credential.TypeCodexPAT,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "codex-import-g", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)
	return ot.ID, pt.ID, g.ID
}

type publicationGroupsUnavailable struct {
	*repository.Repository
	calls int
}

func (s *publicationGroupsUnavailable) GetAccountGroups(context.Context, int64) ([]int64, error) {
	s.calls++
	return nil, context.DeadlineExceeded
}

func TestCodexCreationOwnerPG(t *testing.T) {
	ctx := t.Context()
	seed, repos := newCodexImportPG(t)
	_, tpl, gid := seedCodexImportTemplates(t, repos)
	owner := seedSupplierUserSvc(t, repos, "owner@example.com")
	other := seedSupplierUserSvc(t, repos, "other@example.com")
	private := seedPrivateProxy(t, seed, owner.ID, "owner")
	platform := domain.CodexPATImportItem{CodexEmail: "platform@example.com", CodexAccountID: "old", CodexPATKey: "original"}
	owned := domain.CodexPATImportItem{CodexEmail: "owned@example.com", CodexAccountID: "new", CodexPATKey: "new"}
	res, err := seed.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{platform}, &tpl, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported)
	lookup := func(item domain.CodexPATImportItem) (*domain.Account, *domain.AccountExt) {
		t.Helper()
		binding, err := repos.FindAccountExtByCodexKey(ctx, item.CodexEmail, item.CodexAccountID, credential.TypeCodexPAT)
		require.NoError(t, err)
		ext, err := repos.GetAccountExt(ctx, binding.AccountID)
		require.NoError(t, err)
		acc, err := repos.GetAccount(ctx, ext.AccountID)
		require.NoError(t, err)
		return acc, ext
	}
	original, _ := lookup(platform)
	platform.CodexPATKey = "rejected"
	pub, reload := &notifyRecorder{}, &fakeSupplierViewReloader{}
	svc := New(Deps{Store: repos, Invalidate: NopInvalidator{}, Publisher: pub, SupplierViewReload: reload, EmailCodeStore: testEmailCodes})
	cfg := domain.CodexImportConfig{SupplierUserID: &owner.ID, ProxyID: &private, Enabled: new(false)}
	res, err = svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{platform, owned}, &tpl, &gid, cfg)
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported)
	require.Zero(t, res.Updated)
	require.Len(t, res.Failed, 1)
	require.Zero(t, res.Failed[0].Index)
	require.Equal(t, []notify.Change{{SupplierView: true, Groups: []int64{gid}}}, pub.changes)
	require.Equal(t, 1, reload.calls)
	unchanged, ext := lookup(platform)
	require.Equal(t, original.LifecycleRevision, unchanged.LifecycleRevision)
	require.Zero(t, unchanged.SupplierUserID)
	require.Equal(t, "original", *ext.CodexPATKey)
	checkOwned := func(key string) *domain.Account {
		t.Helper()
		acc, ext := lookup(owned)
		require.Equal(t, key, *ext.CodexPATKey)
		require.Equal(t, owner.ID, acc.SupplierUserID)
		require.Equal(t, &private, acc.ProxyID)
		require.False(t, acc.Enabled)
		groups, err := repos.GetAccountGroups(ctx, acc.ID)
		require.NoError(t, err)
		require.Equal(t, []int64{gid}, groups)
		return acc
	}
	created := checkOwned("new")
	// A supplier cannot discover or take over the same identity owned by someone else.
	pub.changes = nil
	owned.CodexPATKey = "foreign"
	res, err = svc.ImportCodexPATAccounts(supplierScopeCtx(other.ID), []domain.CodexPATImportItem{owned}, &tpl, &gid, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Len(t, res.Failed, 1)
	require.Empty(t, pub.changes)
	require.Equal(t, created.LifecycleRevision, checkOwned("new").LifecycleRevision)
	_, total, err := repos.ListAccounts(ctx, repository.ListQuery{Name: owned.CodexEmail})
	require.NoError(t, err)
	require.Equal(t, int64(1), total, "failed duplicate must not leave an orphan")
	for _, deleted := range []bool{false, true} {
		if deleted {
			require.NoError(t, repos.DeleteAccount(ctx, created.ID))
		}
		before, ext := lookup(owned)
		pub.changes = nil
		owned.CodexPATKey = "wrong-owner"
		res, err = svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{owned}, &tpl, nil, domain.CodexImportConfig{SupplierUserID: &other.ID})
		require.NoError(t, err)
		require.Len(t, res.Failed, 1)
		require.Empty(t, pub.changes)
		after, unchanged := lookup(owned)
		require.Equal(t, before.DeletedAt, after.DeletedAt)
		require.Equal(t, before.LifecycleRevision, after.LifecycleRevision)
		require.Equal(t, ext.CodexPATKey, unchanged.CodexPATKey)
		owned.CodexPATKey = "same-owner"
		if deleted {
			owned.CodexPATKey = "restored"
		}
		res, err = svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{owned}, &tpl, new(int64(999999)), domain.CodexImportConfig{SupplierUserID: &owner.ID, Enabled: new(true)})
		require.NoError(t, err)
		if deleted {
			require.Len(t, res.Failed, 1, "invalid group blocks actual creation")
			require.Empty(t, pub.changes)
			res, err = svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{owned}, &tpl, &gid, domain.CodexImportConfig{SupplierUserID: &owner.ID, ProxyID: &private, Enabled: new(true)})
			require.NoError(t, err)
			require.Equal(t, 1, res.Imported)
			require.Zero(t, res.Updated)
		} else {
			require.Equal(t, 1, res.Updated)
		}
		require.Nil(t, checkOwned(owned.CodexPATKey).DeletedAt)
		require.Len(t, pub.changes, 1)
		require.Equal(t, deleted, pub.changes[0].SupplierView)
	}
	owned.CodexPATKey = "no-owner-specified"
	res, err = svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{owned}, &tpl, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Updated)
	checkOwned(owned.CodexPATKey)
}

func TestCodexCreationOwnerInvalidPG(t *testing.T) {
	ctx := t.Context()
	_, repos := newCodexImportPG(t)
	tpl, _, gid := seedCodexImportTemplates(t, repos)
	rows := []domain.CodexOAuthImportItem{{CodexEmail: "row@example.com", CodexAccountID: "acct", CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"}}
	pub, reload := &notifyRecorder{}, &fakeSupplierViewReloader{}
	svc := New(Deps{Store: repos, Invalidate: NopInvalidator{}, Publisher: pub, SupplierViewReload: reload, EmailCodeStore: testEmailCodes})
	for _, user := range []domain.User{
		{Email: "user@example.com", Role: domain.RoleUser, Status: domain.UserStatusActive},
		{Email: "disabled@example.com", Role: domain.RoleSupplier, Status: domain.UserStatusDisabled},
	} {
		user.PasswordHash = "fixture"
		u, err := repos.CreateUser(ctx, &user)
		require.NoError(t, err)
		res, err := svc.ImportCodexOAuthAccounts(ctx, rows, &tpl, &gid, domain.CodexImportConfig{SupplierUserID: &u.ID})
		require.NoError(t, err)
		require.Len(t, res.Failed, 1)
		require.Zero(t, res.Imported)
	}
	_, err := repos.FindAccountExtByCodexKey(ctx, rows[0].CodexEmail, rows[0].CodexAccountID, credential.TypeCodexOAuth)
	require.ErrorIs(t, err, repository.ErrNotFound)
	_, total, err := repos.ListAccounts(ctx, repository.ListQuery{Name: rows[0].CodexEmail})
	require.NoError(t, err)
	require.Zero(t, total)
	require.Empty(t, pub.changes)
	require.Zero(t, reload.calls)
}

// Synchronously change the owner after preflight and before returning the grant.
type ownerChangeLogin struct {
	fakeSIWCProvider
	fakeBPSLoginProvider
	disable func()
}

func (p *ownerChangeLogin) Complete(context.Context, domain.SIWCPending, string) (domain.SIWCLoginStatus, *domain.SIWCCredential, *domain.SIWCPending, error) {
	p.disable()
	cred := siwcCred("login@example.com", "account", "oaiapp_login")
	return domain.SIWCLoginAuthorized, &cred, nil, nil
}

func (p *ownerChangeLogin) PollDeviceFlow(context.Context, string, string) (domain.CodexLoginStatus, *domain.CodexLoginTokens, error) {
	p.disable()
	return domain.CodexLoginAuthorized, &domain.CodexLoginTokens{Email: "login@example.com", AccountID: "account", AccessToken: "at", RefreshToken: "rt"}, nil
}

func TestCodexLoginOwnerDisabledDuringGrantPG(t *testing.T) {
	for _, typ := range []credential.Type{credential.TypeSIWC, credential.TypeCodexOAuth, credential.TypeBPS} {
		t.Run(string(typ), func(t *testing.T) {
			ctx := t.Context()
			_, repos := newCodexImportPG(t)
			tpl, err := repos.CreateTemplate(ctx, &domain.Template{
				Name: "login", CredentialType: typ, ModelMapping: domain.ModelMapping{},
				SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
			})
			require.NoError(t, err)
			owner := seedSupplierUserSvc(t, repos, "owner@example.com")
			grants := 0
			provider := &ownerChangeLogin{disable: func() {
				grants++
				_, err := repos.UpdateUser(ctx, &repository.UserPatch{ID: owner.ID, Status: new(domain.UserStatusDisabled)})
				require.NoError(t, err)
			}}
			pub, reload := &notifyRecorder{}, &fakeSupplierViewReloader{}
			svc := New(Deps{Store: repos, Invalidate: NopInvalidator{}, Publisher: pub, SupplierViewReload: reload, EmailCodeStore: testEmailCodes, SIWCLogin: provider, CodexLogin: provider, BPSLogin: provider})
			cfg := &domain.CodexImportConfig{SupplierUserID: &owner.ID}
			complete := func() error {
				if typ == credential.TypeSIWC {
					_, err := svc.CompleteSIWCLogin(ctx, domain.SIWCPending{State: "s", Verifier: "v"}, "http://127.0.0.1:1455/auth/callback", tpl.ID, nil, cfg)
					return err
				}
				device := domain.DeviceLoginCodex
				if typ == credential.TypeBPS {
					device = domain.DeviceLoginBPS
				}
				_, err := svc.CompleteDeviceLogin(ctx, device, "id", "code", tpl.ID, nil, cfg)
				return err
			}
			spent := complete()
			require.ErrorIs(t, complete(), ErrInvalidInput, "subsequent preflight must not exchange")
			require.Equal(t, 1, grants)
			_, err = repos.FindAccountExtByCodexKey(ctx, "login@example.com", "account", typ)
			require.ErrorIs(t, err, repository.ErrNotFound)
			_, total, err := repos.ListAccounts(ctx, repository.ListQuery{})
			require.NoError(t, err)
			require.Zero(t, total)
			require.Empty(t, pub.changes)
			require.Zero(t, reload.calls)
			require.ErrorIs(t, spent, ErrConflict)
			require.NotErrorIs(t, spent, ErrInvalidInput)
			require.NotContains(t, spent.Error(), "supplier_user_id")
		})
	}
}

func TestAccountPublicationPG(t *testing.T) {
	t.Run("ungrouped proxy expansion cancellation rolls back creation", func(t *testing.T) {
		pool := pgtest.OpenPool(t, pgtest.Clone(t))
		seed, repos := codexImportOnPool(t, pool)
		tpl, _, _ := seedCodexImportTemplates(t, repos)
		owner := seedSupplierUserSvc(t, repos, "ungrouped@example.com")
		proxyID := seedBindingProxy(t, seed, "bound")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// 仅取消 INSERT 后回显代理的查询，不影响建号前的绑定资格检查。
		db := stdlib.OpenDBFromPool(pool)
		t.Cleanup(func() { _ = db.Close() })
		inserted := false
		drv := dialect.Debug(entsql.OpenDB(dialect.Postgres, db), func(args ...any) {
			stmt, _ := args[0].(string)
			if strings.Contains(stmt, `INSERT INTO "accounts"`) {
				inserted = true
			}
			if inserted && strings.Contains(stmt, `FROM "proxies"`) {
				cancel()
			}
		})
		store, err := repository.NewWithoutMigrate(t.Context(), drv, pool)
		require.NoError(t, err)
		inv, pub, reload := &invRecorder{}, &notifyRecorder{}, &fakeSupplierViewReloader{}
		svc := New(Deps{Store: store, Invalidate: inv, Publisher: pub, SupplierViewReload: reload, EmailCodeStore: testEmailCodes})
		patch := repository.AccountPatch{Name: new("ungrouped"), TemplateID: &tpl, SupplierUserID: &owner.ID, ProxyID: &proxyID}
		_, err = svc.CreateAccount(ctx, patch)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, inv.total())
		require.Zero(t, reload.calls)
		require.Empty(t, pub.changes)
		var accounts int
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM accounts WHERE name = 'ungrouped'`).Scan(&accounts))
		require.Zero(t, accounts, "failed proxy expansion left a committed, unpublished account")
		// A transferred account uses that same in-transaction expansion, even with no group.
		rows := []domain.CodexOAuthImportItem{{CodexEmail: "expand@example.com", CodexAccountID: "expand", CodexOAuthToken: "fixture", CodexOAuthRefreshToken: "fixture"}}
		res, err := seed.ImportCodexOAuthAccounts(t.Context(), rows, &tpl, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 1, res.Imported)
		old, err := repos.FindAccountExtByCodexKey(t.Context(), rows[0].CodexEmail, rows[0].CodexAccountID, credential.TypeCodexOAuth)
		require.NoError(t, err)
		require.NoError(t, repos.DeleteAccount(t.Context(), old.AccountID))
		inserted = false
		ctx, cancel = context.WithCancel(t.Context())
		defer cancel()
		res, err = svc.ImportCodexOAuthAccounts(ctx, rows, &tpl, nil, domain.CodexImportConfig{ProxyID: &proxyID})
		require.NoError(t, err)
		require.True(t, inserted)
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.Len(t, res.Failed, 1)
		require.Zero(t, inv.total())
		require.Zero(t, reload.calls)
		require.Empty(t, pub.changes)
		var intact bool
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM accounts)=1 AND account_id=$1 FROM account_exts`, old.AccountID).Scan(&intact))
		require.True(t, intact)
		created, err := svc.CreateAccount(t.Context(), patch)
		require.NoError(t, err)
		require.NotNil(t, created.Proxy)
		require.Equal(t, proxyID, created.Proxy.ID)
		require.Equal(t, owner.ID, created.SupplierUserID)
		require.Equal(t, 1, reload.calls)
		require.Equal(t, []notify.Change{{SupplierView: true}}, pub.changes)
	})

	t.Run("group write failure rolls back ordinary creation", func(t *testing.T) {
		ctx := t.Context()
		pool := pgtest.OpenPool(t, pgtest.Clone(t))
		_, repos := codexImportOnPool(t, pool)
		tpl, _, gid := seedCodexImportTemplates(t, repos)
		owner := seedSupplierUserSvc(t, repos, "rollback@example.com")
		_, err := pool.Exec(ctx, `ALTER TABLE account_groups ADD CONSTRAINT reject_group CHECK (false) NOT VALID`)
		require.NoError(t, err)
		inv, pub, reload := &invRecorder{}, &notifyRecorder{}, &fakeSupplierViewReloader{}
		svc := New(Deps{Store: repos, Invalidate: inv, Publisher: pub, SupplierViewReload: reload, EmailCodeStore: testEmailCodes})
		_, err = svc.CreateAccount(ctx, repository.AccountPatch{Name: new("no-orphan"), TemplateID: &tpl,
			SupplierUserID: &owner.ID, GroupIDs: &[]int64{gid}})
		require.Error(t, err)
		require.Zero(t, inv.total())
		require.Zero(t, reload.calls)
		require.Empty(t, pub.changes)
		var accounts int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM accounts WHERE name = 'no-orphan'`).Scan(&accounts))
		require.Zero(t, accounts, "failed group write left an orphan account")
	})

	t.Run("only committed owned rows dirty the batch", func(t *testing.T) {
		_, repos := newCodexImportPG(t)
		tpl, _, gid := seedCodexImportTemplates(t, repos)
		owner := seedSupplierUserSvc(t, repos, "batch@example.com")
		ctx := domain.WithAccountScope(t.Context(), domain.SupplierAccountScope(owner.ID))
		inv, pub, reload := &invRecorder{}, &notifyRecorder{}, &fakeSupplierViewReloader{}
		svc := New(Deps{Store: repos, Invalidate: inv, Publisher: pub, SupplierViewReload: reload, EmailCodeStore: testEmailCodes})
		rows := []domain.CodexOAuthImportItem{
			{CodexEmail: "one@example.com", CodexAccountID: "1", CodexOAuthToken: "test", CodexOAuthRefreshToken: "fixture"},
			{CodexEmail: "two@example.com", CodexAccountID: "2", CodexOAuthToken: "test", CodexOAuthRefreshToken: "fixture"},
			{},
		}
		res, err := svc.ImportCodexOAuthAccounts(ctx, rows, &tpl, new(int64(999999)), domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Len(t, res.Failed, 3)
		require.Zero(t, reload.calls, "all writes rolled back")
		require.Zero(t, inv.total())
		require.Empty(t, pub.changes)
		res, err = svc.ImportCodexOAuthAccounts(ctx, rows, &tpl, &gid, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 2, res.Imported)
		require.Len(t, res.Failed, 1)
		require.Equal(t, 1, inv.total())
		require.Equal(t, 1, reload.calls)
		require.Len(t, pub.changes, 1)
		require.NotEmpty(t, pub.changes[0].Groups)
		require.True(t, pub.changes[0].SupplierView)
		res, err = svc.ImportCodexOAuthAccounts(ctx, rows[:2], &tpl, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 2, res.Updated)
		require.Equal(t, 1, reload.calls, "active credential reimport is routing only")
		require.Len(t, pub.changes, 2)
		require.False(t, pub.changes[1].SupplierView)
	})

	for _, tc := range []string{"owned restoration loses to same-key import", "owned restoration without owner or group result"} {
		t.Run(tc, func(t *testing.T) {
			seed, repos := newCodexImportPG(t)
			tpl, _, gid := seedCodexImportTemplates(t, repos)
			owner := seedSupplierUserSvc(t, repos, "restore@example.com")
			ctx := t.Context()
			rows := []domain.CodexOAuthImportItem{{CodexEmail: "restore-account@example.com", CodexAccountID: "3",
				CodexOAuthToken: "test", CodexOAuthRefreshToken: "fixture"}}
			res, err := seed.ImportCodexOAuthAccounts(domain.WithAccountScope(ctx, domain.SupplierAccountScope(owner.ID)), rows, &tpl, &gid, domain.CodexImportConfig{})
			require.NoError(t, err)
			require.Equal(t, 1, res.Imported)
			ext, err := repos.FindAccountExtByCodexKey(ctx, rows[0].CodexEmail, rows[0].CodexAccountID, credential.TypeCodexOAuth)
			require.NoError(t, err)
			require.NoError(t, repos.DeleteAccount(ctx, ext.AccountID))
			pub, reload := &notifyRecorder{}, &fakeSupplierViewReloader{}
			store := &publicationGroupsUnavailable{Repository: repos}
			svc := New(Deps{Store: store, Invalidate: NopInvalidator{}, Publisher: pub, SupplierViewReload: reload, EmailCodeStore: testEmailCodes})
			if tc == "owned restoration loses to same-key import" {
				// 被测请求读到墓碑后，同键竞争者由独立服务提交。不能追随胜者或发布输家的变更。
				competing := rows[0]
				competing.CodexOAuthToken = "winner"
				stale := &reimportStore{Repository: repos, afterRead: func(a *repository.AccountBinding) {
					require.NotNil(t, a.DeletedAt)
					res, err = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{competing}, &tpl, nil, domain.CodexImportConfig{})
					require.NoError(t, err)
				}}
				lostPub, lostReload := &notifyRecorder{}, &fakeSupplierViewReloader{}
				other := New(Deps{Store: stale, Invalidate: NopInvalidator{}, Publisher: lostPub, SupplierViewReload: lostReload, EmailCodeStore: testEmailCodes})
				loser, err := other.ImportCodexOAuthAccounts(ctx, rows, &tpl, nil, domain.CodexImportConfig{})
				require.NoError(t, err)
				require.Equal(t, 1, stale.reads)
				require.Len(t, loser.Failed, 1)
				require.Zero(t, loser.Imported+loser.Updated)
				require.Empty(t, lostPub.changes)
				require.Zero(t, lostReload.calls)
				rows[0] = competing
			} else {
				res, err = svc.ImportCodexOAuthAccounts(ctx, rows, &tpl, nil, domain.CodexImportConfig{})
				require.NoError(t, err)
			}
			require.Equal(t, 1, res.Imported)
			require.Zero(t, res.Updated)
			require.Empty(t, res.Failed)
			latest, err := repos.FindAccountExtByCodexKey(ctx, rows[0].CodexEmail, rows[0].CodexAccountID, credential.TypeCodexOAuth)
			require.NoError(t, err)
			require.NotEqual(t, ext.AccountID, latest.AccountID)
			require.Equal(t, ext.BindingID, latest.BindingID)
			value, err := repos.GetOwnedAccountExt(ctx, latest.AccountID)
			require.NoError(t, err)
			require.True(t, value.CodexOAuthToken != nil && *value.CodexOAuthToken == rows[0].CodexOAuthToken)
			for _, id := range []int64{ext.AccountID, latest.AccountID} {
				acc, err := repos.GetAccount(ctx, id)
				require.NoError(t, err)
				require.Equal(t, id == ext.AccountID, acc.DeletedAt != nil)
				require.Equal(t, owner.ID, acc.SupplierUserID)
			}
			require.Zero(t, store.calls)
			require.Equal(t, 1, reload.calls)
			require.Equal(t, []notify.Change{{SupplierView: true, Templates: true}}, pub.changes)
			res, err = svc.ImportCodexOAuthAccounts(ctx, rows, &tpl, nil, domain.CodexImportConfig{})
			require.NoError(t, err)
			require.Equal(t, 1, res.Updated)
			require.Equal(t, 1, store.calls)
			require.Equal(t, 1, reload.calls)
			require.Equal(t, []notify.Change{{Templates: true}}, pub.changes[1:])
		})
	}
}

// TestImportCodexAccountsPG 幂等矩阵（真实 PG）：新建 → imported（身份生成 +
// 缺省 25/100 落库）；同键重导 → updated（凭据更新、身份沿用、并发/权重不动）；
// 不同键共存；批内同键后者胜；跨类型同键 → 行级 failed 零混写。
func TestImportCodexAccountsPG(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	oauthTpl, patTpl, gid := seedCodexImportTemplates(t, repos)

	t.Run("new key imported with defaults", func(t *testing.T) {
		res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "pg1@example.com", CodexAccountID: "pg-1",
				CodexOAuthToken: "at-1", CodexOAuthRefreshToken: "rt-1",
				CodexOAuthExpiresAt: pgStrPtr(t, "2026-12-31T23:59:59Z")},
		}, &oauthTpl, &gid, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 1, res.Imported)
		require.Empty(t, res.Failed)

		binding, err := repos.AccountExts.FindAccountExtByCodexKey(ctx, "pg1@example.com", "pg-1", credential.TypeCodexOAuth)
		require.NoError(t, err)
		ext, err := repos.GetAccountExt(ctx, binding.AccountID)
		require.NoError(t, err)
		require.Equal(t, "at-1", *ext.CodexOAuthToken)
		require.Equal(t, "rt-1", *ext.CodexOAuthRefreshToken)
		require.NotNil(t, ext.CodexOAuthExpiresAt, "RFC3339 expires roundtrip")
		require.NotNil(t, ext.CodexIdentity)
		require.NotEmpty(t, ext.CodexIdentity.InstallationID, "身份自动生成持久化")

		acc, err := repos.Accounts.GetAccount(ctx, ext.AccountID)
		require.NoError(t, err)
		require.Equal(t, 25, acc.MaxConcurrency, "max_concurrency 缺省 25（非表默认 8红绿）")
		require.Equal(t, "pg1@example.com", acc.Name)
		gs, err := repos.Accounts.GetAccountGroups(ctx, acc.ID)
		require.NoError(t, err)
		require.Equal(t, []int64{gid}, gs, "group_id 传入 → 归组")
	})

	t.Run("same key re-import updated credentials only", func(t *testing.T) {
		res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "pg1@example.com", CodexAccountID: "pg-1",
				CodexOAuthToken: "at-2", CodexOAuthRefreshToken: "rt-2"},
		}, &oauthTpl, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 1, res.Updated)
		require.Empty(t, res.Failed)

		binding, err := repos.AccountExts.FindAccountExtByCodexKey(ctx, "pg1@example.com", "pg-1", credential.TypeCodexOAuth)
		require.NoError(t, err)
		ext, err := repos.GetAccountExt(ctx, binding.AccountID)
		require.NoError(t, err)
		require.Equal(t, "at-2", *ext.CodexOAuthToken, "凭据更新")
		require.Equal(t, "rt-2", *ext.CodexOAuthRefreshToken)
		require.Nil(t, ext.CodexOAuthExpiresAt, "updated 不传 expires → 清 NULL（保旧语义）")
		require.NotNil(t, ext.CodexIdentity, "身份沿用")
		acc, err := repos.Accounts.GetAccount(ctx, ext.AccountID)
		require.NoError(t, err)
		require.Equal(t, 25, acc.MaxConcurrency, "并发不动")
		gs, err := repos.Accounts.GetAccountGroups(ctx, acc.ID)
		require.NoError(t, err)
		require.Equal(t, []int64{gid}, gs, "归属不动")
	})

	t.Run("different keys coexist", func(t *testing.T) {
		res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "pg1@example.com", CodexAccountID: "pg-2",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
			{CodexEmail: "pg2@example.com", CodexAccountID: "pg-1",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
		}, &oauthTpl, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 2, res.Imported)
		require.Empty(t, res.Failed)
		for _, key := range [][2]string{{"pg1@example.com", "pg-2"}, {"pg2@example.com", "pg-1"}} {
			_, err := repos.AccountExts.FindAccountExtByCodexKey(ctx, key[0], key[1], credential.TypeCodexOAuth)
			require.NoError(t, err, "组合键语义共存")
		}
	})

	t.Run("batch duplicate keys last wins", func(t *testing.T) {
		res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "pg3@example.com", CodexAccountID: "pg-3",
				CodexOAuthToken: "at-first", CodexOAuthRefreshToken: "rt-first"},
			{CodexEmail: "pg3@example.com", CodexAccountID: "pg-3",
				CodexOAuthToken: "at-last", CodexOAuthRefreshToken: "rt-last"},
		}, &oauthTpl, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 1, res.Imported)
		require.Equal(t, 1, res.Updated)
		require.Empty(t, res.Failed)
		binding, err := repos.AccountExts.FindAccountExtByCodexKey(ctx, "pg3@example.com", "pg-3", credential.TypeCodexOAuth)
		require.NoError(t, err)
		ext, err := repos.GetAccountExt(ctx, binding.AccountID)
		require.NoError(t, err)
		require.Equal(t, "at-last", *ext.CodexOAuthToken, "批内同键逐行顺序应用后者胜")
	})

	t.Run("cross type same key row failed no mixed write", func(t *testing.T) {
		// pat 端点先导 pg-4
		res, err := svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{
			{CodexEmail: "pg4@example.com", CodexAccountID: "pg-4", CodexPATKey: "pat-1"},
		}, &patTpl, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 1, res.Imported)

		// oauth 端点命中 pat 行 → 行级 failed（不跨类型混写）
		res, err = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "pg4@example.com", CodexAccountID: "pg-4",
				CodexOAuthToken: "at-x", CodexOAuthRefreshToken: "rt-x"},
		}, &oauthTpl, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 0, res.Imported)
		require.Equal(t, 0, res.Updated)
		require.Len(t, res.Failed, 1)
		require.Equal(t, 0, res.Failed[0].Index)
		require.Contains(t, res.Failed[0].Error, "凭据类型不匹配")
		binding, err := repos.AccountExts.FindAccountExtByCodexKey(ctx, "pg4@example.com", "pg-4", credential.TypeCodexOAuth)
		require.NoError(t, err)
		ext, err := repos.GetAccountExt(ctx, binding.AccountID)
		require.NoError(t, err)
		require.Equal(t, credential.TypeCodexPAT, ext.CredentialType, "跨类型不混写")
		require.Nil(t, ext.CodexOAuthToken, "oauth 列零写入")
		require.Equal(t, "pat-1", *ext.CodexPATKey, "pat 凭据保持")
	})
}

// TestImportCodexTemplateTypeMismatchPG 模板类型错配（task review Important 1）：
// oauth 端点配 codex-pat 模板 → 400 整批拒绝，零写入（防违反 ext 类型 ==
// 模板类型硬不变量）。
func TestImportCodexTemplateTypeMismatchPG(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	oauthTpl, patTpl, _ := seedCodexImportTemplates(t, repos)

	_, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "tm@example.com", CodexAccountID: "tm",
			CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
	}, &patTpl, nil, domain.CodexImportConfig{})
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Contains(t, err.Error(), "模板类型不匹配")

	_, err = svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{
		{CodexEmail: "tm@example.com", CodexAccountID: "tm", CodexPATKey: "pat"},
	}, &oauthTpl, nil, domain.CodexImportConfig{})
	require.ErrorIs(t, err, ErrInvalidInput)

	// 整批拒绝零写入
	_, err = repos.AccountExts.FindAccountExtByCodexKey(ctx, "tm@example.com", "tm", credential.TypeCodexOAuth)
	require.ErrorIs(t, err, repository.ErrNotFound, "错配批零写入")
}

// TestImportCodexSoftDeletedPG 软删后的导入创建新账号；旧账号仍删，仅撤销绑定。
func TestImportCodexSoftDeletedPG(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	oauthTpl, _, _ := seedCodexImportTemplates(t, repos)

	res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "sd@example.com", CodexAccountID: "sd",
			CodexOAuthToken: "at-1", CodexOAuthRefreshToken: "rt-1"},
	}, &oauthTpl, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported)
	ext, err := repos.AccountExts.FindAccountExtByCodexKey(ctx, "sd@example.com", "sd", credential.TypeCodexOAuth)
	require.NoError(t, err)

	// 真实软删（deleted_at 置值）
	require.NoError(t, repos.Accounts.DeleteAccount(ctx, ext.AccountID))
	gone, err := repos.Accounts.GetAccount(ctx, ext.AccountID)
	require.NoError(t, err)
	require.NotNil(t, gone.DeletedAt)

	res, err = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "sd@example.com", CodexAccountID: "sd",
			CodexOAuthToken: "at-2", CodexOAuthRefreshToken: "rt-2"},
	}, &oauthTpl, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported)
	require.Zero(t, res.Updated)
	require.Empty(t, res.Failed)

	acc, err := repos.Accounts.GetAccount(ctx, ext.AccountID)
	require.NoError(t, err)
	require.Equal(t, gone.DeletedAt, acc.DeletedAt)
	require.Equal(t, gone.LifecycleRevision+1, acc.LifecycleRevision)
	require.Equal(t, gone.IdentityRevision+1, acc.IdentityRevision)
	require.Equal(t, gone.FailureEpoch, acc.FailureEpoch)
	require.Nil(t, acc.FailedAt, "转交不改失效字段")

	bindingExt2, err := repos.AccountExts.FindAccountExtByCodexKey(ctx, "sd@example.com", "sd", credential.TypeCodexOAuth)
	require.NoError(t, err)
	ext2, err := repos.GetAccountExt(ctx, bindingExt2.AccountID)
	require.NoError(t, err)
	require.NotEqual(t, ext.AccountID, ext2.AccountID)
	require.Equal(t, ext.BindingID, bindingExt2.BindingID)
	require.Equal(t, "at-2", *ext2.CodexOAuthToken, "凭据已换新")
	require.Equal(t, "rt-2", *ext2.CodexOAuthRefreshToken, "refresh 同步换新")

	// 列表只看新账号。
	accs, total, err := repos.Accounts.ListAccounts(ctx, repository.ListQuery{Name: "sd@example.com"})
	require.NoError(t, err)
	require.Equal(t, int64(1), total, "只有新账号出现在存活账号列表")
	require.Len(t, accs, 1)
}

// 在首次读账号后同步插入另一条已提交命令，不用墙钟竞速。
type reimportStore struct {
	*repository.Repository
	reads     int
	afterRead func(*repository.AccountBinding)
}

func (s *reimportStore) FindAccountExtByCodexKey(ctx context.Context, email, subject string, typ credential.Type) (*repository.AccountBinding, error) {
	acc, err := s.Repository.FindAccountExtByCodexKey(ctx, email, subject, typ)
	s.reads++
	if err == nil && s.reads == 1 {
		s.afterRead(acc)
	}
	return acc, err
}

func TestImportCodexOriginalFencePG(t *testing.T) {
	for _, tc := range []string{"restore rejected", "extension rejected", "delete after read", "recover after read"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			pool := pgtest.OpenPool(t, pgtest.Clone(t))
			seed, repos := codexImportOnPool(t, pool)
			tpl, _, gid := seedCodexImportTemplates(t, repos)
			rows := []domain.CodexOAuthImportItem{{CodexEmail: "fence@example.com", CodexAccountID: "synthetic",
				CodexOAuthToken: "fixture-a", CodexOAuthRefreshToken: "fixture-b", CodexOAuthExpiresAt: new("2026-08-30T00:00:00Z")}}
			res, err := seed.ImportCodexOAuthAccounts(ctx, rows, &tpl, &gid, domain.CodexImportConfig{})
			require.NoError(t, err)
			require.Equal(t, 1, res.Imported)
			binding, err := repos.AccountExts.FindAccountExtByCodexKey(ctx, rows[0].CodexEmail, rows[0].CodexAccountID, credential.TypeCodexOAuth)
			require.NoError(t, err)
			ext, err := repos.GetAccountExt(ctx, binding.AccountID)
			require.NoError(t, err)
			if tc == "restore rejected" || tc == "extension rejected" {
				require.NoError(t, repos.Accounts.DeleteAccount(ctx, ext.AccountID))
				// 分别让新建存活行或 ext 更新失败，两个方向都必须整体回滚。
				constraint := `ALTER TABLE accounts ADD CONSTRAINT keep_deleted CHECK (deleted_at IS NOT NULL) NOT VALID`
				if tc == "extension rejected" {
					constraint = `ALTER TABLE account_exts ADD CONSTRAINT keep_ext CHECK (false) NOT VALID`
				}
				_, err = pool.Exec(ctx, constraint)
				require.NoError(t, err)
			}
			var before *domain.Account
			store := &reimportStore{Repository: repos, afterRead: func(acc *repository.AccountBinding) {
				switch tc {
				case "delete after read":
					require.NoError(t, repos.Accounts.DeleteAccount(ctx, acc.AccountID))
				case "recover after read":
					require.NoError(t, repos.Accounts.RecoverAccountCAS(ctx, acc.AccountID, acc.LifecycleRevision))
				}
				before, err = repos.Accounts.GetAccount(ctx, acc.AccountID)
				require.NoError(t, err)
			}}
			inv, pub := &invRecorder{}, &notifyRecorder{}
			svc := New(Deps{Store: store, Invalidate: inv, Publisher: pub, EmailCodeStore: testEmailCodes})
			rows[0].CodexOAuthToken, rows[0].CodexOAuthRefreshToken, rows[0].CodexOAuthExpiresAt = "fixture-c", "fixture-d", nil
			res, err = svc.ImportCodexOAuthAccounts(ctx, rows, &tpl, nil, domain.CodexImportConfig{})
			require.NoError(t, err)
			require.Len(t, res.Failed, 1)
			require.Zero(t, res.Updated)
			after, err := repos.Accounts.GetAccount(ctx, ext.AccountID)
			require.NoError(t, err)
			post, err := repos.AccountExts.GetAccountExt(ctx, ext.AccountID)
			require.NoError(t, err)
			require.True(t, reflect.DeepEqual(ext, post), "失败行的凭据和身份必须全部回滚")
			require.True(t, reflect.DeepEqual(before, after), "失败行不得再改账号、版本或失效状态")
			require.Equal(t, 1, store.reads)
			require.Zero(t, inv.total())
			require.Empty(t, pub.changes)
		})
	}
}

// TestImportCodexTxRollbackPG 单行事务回滚（真实 PG）：group_id 不存在 →
// SetAccountGroups 失败 → account+ext 整体回滚（无孤儿断言——回滚后无
// account 行无 ext 行）。
func TestImportCodexTxRollbackPG(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	oauthTpl, _, _ := seedCodexImportTemplates(t, repos)

	missingGid := int64(999999)
	res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "rbpg@example.com", CodexAccountID: "rbpg",
			CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
	}, &oauthTpl, &missingGid, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 0, res.Imported)
	require.Len(t, res.Failed, 1)
	require.Equal(t, "账号或绑定条件已变化，本行未写入", res.Failed[0].Error)

	// 无孤儿：无 ext 行 + 无 account 行
	_, err = repos.AccountExts.FindAccountExtByCodexKey(ctx, "rbpg@example.com", "rbpg", credential.TypeCodexOAuth)
	require.ErrorIs(t, err, repository.ErrNotFound, "ext 行回滚零残留")
	accs, _, err := repos.Accounts.ListAccounts(ctx, repository.ListQuery{Name: "rbpg@example.com"})
	require.NoError(t, err)
	require.Empty(t, accs, "account 行回滚零残留")
}

// TestImportCodexSnapshotPG 快照生效：导入后调度器数据源（LoadGroupsAccounts）
// 反映新凭据（updated 后重载同样反映——sig 变化重建的 DB 侧数据源）。
func TestImportCodexSnapshotPG(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	oauthTpl, _, gid := seedCodexImportTemplates(t, repos)

	res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "snap@example.com", CodexAccountID: "snap",
			CodexOAuthToken: "at-1", CodexOAuthRefreshToken: "rt-1"},
	}, &oauthTpl, &gid, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported)

	members, err := repos.Groups.LoadGroupAccounts(ctx, gid)
	require.NoError(t, err)
	require.Len(t, members, 1)
	require.NotNil(t, members[0].Ext, "导入账号 ext 合并进调度器快照")
	require.Equal(t, "at-1", *members[0].Ext.CodexOAuthToken, "新凭据进快照（调度器重载后即生效）")

	// updated 后快照反映新凭据（导入即生效——sig 变化重建的数据源）
	_, err = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "snap@example.com", CodexAccountID: "snap",
			CodexOAuthToken: "at-2", CodexOAuthRefreshToken: "rt-2"},
	}, &oauthTpl, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	members, err = repos.Groups.LoadGroupAccounts(ctx, gid)
	require.NoError(t, err)
	require.Equal(t, "at-2", *members[0].Ext.CodexOAuthToken, "updated 后重载快照反映新凭据")
}

// pgStrPtr RFC3339 字符串 → *string（测试构造用）。
func pgStrPtr(t *testing.T, s string) *string {
	t.Helper()
	return &s
}

// TestBPSImportCoexistsWithCodexAccountPG 同一个 ChatGPT 身份（email + 上游
// account id）先作为 codex-oauth 存在时，BPS 登录必须新建独立的 BPS 账号，而不是
// 撞 0001 的两列唯一索引后报「凭据类型不匹配」。
//
// 0002 迁移把导入幂等键拆成两条部分唯一索引（credential_type <> 'bps' 与 = 'bps'）；
// 本用例跑在真实 PG 上，因此同时是那条迁移的回归：没有 0002，第二次插入会 23505。
func TestBPSImportCoexistsWithCodexAccountPG(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()

	oauthTpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "bps-coexist-codex", CredentialType: credential.TypeCodexOAuth,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	bpsTpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "bps-coexist-bps", CredentialType: credential.TypeBPS,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)

	const email, upstream = "coexist@example.com", "acct-shared-1"
	codexRes, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{{
		CodexEmail: email, CodexAccountID: upstream,
		CodexOAuthToken: "at-codex", CodexOAuthRefreshToken: "rt-codex",
	}}, &oauthTpl.ID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, codexRes.Imported)

	svc.bpsLogin = &fakeBPSLoginProvider{fakeCodexLoginProvider: fakeCodexLoginProvider{
		status: domain.CodexLoginAuthorized,
		tokens: &domain.CodexLoginTokens{
			Email: email, AccountID: upstream, AccessToken: "at-bps", RefreshToken: "rt-bps",
		},
		code: domain.CodexDeviceCode{AuthID: "auth-coexist", UserCode: "code"},
	}}
	bpsRes, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginBPS, "auth-coexist", "code", bpsTpl.ID, nil, nil)
	require.NoError(t, err, "同一上游身份不得阻塞 BPS 登录")
	require.Equal(t, domain.CodexLoginAuthorized, bpsRes.Status)
	require.True(t, bpsRes.Imported, "BPS 必须新建独立账号行")
	require.NotZero(t, bpsRes.AccountID)

	bindingCodexExt, err := repos.AccountExts.FindAccountExtByCodexKey(ctx, email, upstream, credential.TypeCodexOAuth)
	require.NoError(t, err)
	codexExt, err := repos.GetAccountExt(ctx, bindingCodexExt.AccountID)
	require.NoError(t, err)
	require.Equal(t, credential.TypeCodexOAuth, codexExt.CredentialType)
	require.Equal(t, "at-codex", *codexExt.CodexOAuthToken, "Codex 行凭据零触碰")

	bindingBpsExt, err := repos.AccountExts.FindAccountExtByCodexKey(ctx, email, upstream, credential.TypeBPS)
	require.NoError(t, err)
	bpsExt, err := repos.GetAccountExt(ctx, bindingBpsExt.AccountID)
	require.NoError(t, err)
	require.Equal(t, credential.TypeBPS, bpsExt.CredentialType)
	require.Equal(t, "at-bps", *bpsExt.CodexOAuthToken)
	require.NotEqual(t, codexExt.AccountID, bpsExt.AccountID, "两个 provider 各自独立账号行")
}

// 转交时只替换对应 profile；新账号再次登录时只换 profile 也要推进身份。
func TestCodexImportLoginProfilePG(t *testing.T) {
	for _, typ := range []credential.Type{credential.TypeBPS, credential.TypeSIWC} {
		t.Run(string(typ), func(t *testing.T) {
			ctx := t.Context()
			svc, repos := newCodexImportPG(t)
			tpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
				Name: string(typ), CredentialType: typ, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, ModelMapping: domain.ModelMapping{},
			})
			require.NoError(t, err)
			makeRow := newBPSOAuthRow
			if typ == credential.TypeSIWC {
				makeRow = newSIWCOAuthRow
			}
			login := func(profile, token string, cfg domain.CodexImportConfig) codexImportOutcome {
				t.Helper()
				row, err := makeRow(0, "profile@example.com", "synthetic", token, "refresh-"+token, nil, []byte(profile))
				require.NoError(t, err)
				out := svc.importCodexAccounts(ctx, []codexImportRow{row}, tpl.ID, nil, typ, cfg)
				require.Len(t, out, 1)
				require.NoError(t, out[0].Err)
				return out[0]
			}
			first := login(`{"fixture":1}`, "first", domain.CodexImportConfig{Enabled: new(false)})
			require.True(t, first.Imported)
			id := first.AccountID
			old, err := repos.AccountExts.GetAccountExt(ctx, id)
			require.NoError(t, err)
			acc, err := repos.Accounts.GetAccount(ctx, id)
			require.NoError(t, err)
			require.NoError(t, repos.Accounts.FailAccountCAS(ctx, id, acc.IdentityRevision, acc.FailureEpoch, "rule", getFixedTime(), "fixture"))
			require.NoError(t, repos.Accounts.DeleteAccount(ctx, id))
			gone, err := repos.Accounts.GetAccount(ctx, id)
			require.NoError(t, err)
			require.NotNil(t, gone.DeletedAt)
			require.NotNil(t, gone.FailedAt)
			const next = `{"fixture":2}`
			fresh := login(next, "first", domain.CodexImportConfig{})
			require.True(t, fresh.Imported)
			require.NotEqual(t, id, fresh.AccountID)
			retired, err := repos.Accounts.GetAccount(ctx, id)
			require.NoError(t, err)
			require.Equal(t, gone.DeletedAt, retired.DeletedAt)
			require.Equal(t, gone.FailedAt, retired.FailedAt)
			require.Equal(t, gone.FailureSource, retired.FailureSource)
			require.Equal(t, gone.LastError, retired.LastError)
			require.Equal(t, gone.FailureEpoch, retired.FailureEpoch)
			require.Equal(t, gone.LifecycleRevision+1, retired.LifecycleRevision)
			require.Equal(t, gone.IdentityRevision+1, retired.IdentityRevision)
			id = fresh.AccountID
			moved, err := repos.AccountExts.GetAccountExt(ctx, id)
			require.NoError(t, err)
			require.True(t, reflect.DeepEqual(old.CodexIdentity, moved.CodexIdentity))
			if typ == credential.TypeSIWC {
				require.True(t, domain.IdentityJSONEqual([]byte(next), moved.SIWCProfile))
			} else {
				require.True(t, domain.IdentityJSONEqual([]byte(next), moved.BPSProfile))
			}
			const replacement = `{"fixture":3}`
			// 只改 profile、原样重放、只改 OAuth 凭据。
			for i, tc := range []struct {
				token         string
				identityDelta int64
			}{{"first", 1}, {"first", 1}, {"next", 2}} {
				out := login(replacement, tc.token, domain.CodexImportConfig{})
				require.False(t, out.Imported)
				require.Equal(t, id, out.AccountID)
				acc, err = repos.Accounts.GetAccount(ctx, id)
				require.NoError(t, err)
				require.Nil(t, acc.DeletedAt)
				require.False(t, acc.Enabled)
				require.Nil(t, acc.FailedAt)
				require.Nil(t, acc.FailureSource)
				require.Nil(t, acc.LastError)
				require.Equal(t, int64(1), acc.FailureEpoch)
				require.Equal(t, int64(i)+2, acc.LifecycleRevision)
				require.Equal(t, int64(1)+tc.identityDelta, acc.IdentityRevision)
			}
			updated, err := repos.AccountExts.GetAccountExt(ctx, id)
			require.NoError(t, err)
			require.True(t, updated.CodexOAuthToken != nil && *updated.CodexOAuthToken == "next")
			require.True(t, updated.CodexOAuthRefreshToken != nil && *updated.CodexOAuthRefreshToken == "refresh-next")
			require.Nil(t, updated.CodexPATKey)
			require.True(t, reflect.DeepEqual(old.CodexIdentity, updated.CodexIdentity))
			if typ == credential.TypeSIWC {
				require.NotNil(t, updated.CodexIdentity)
				require.True(t, domain.IdentityJSONEqual([]byte(replacement), updated.SIWCProfile))
			} else {
				require.Nil(t, updated.CodexIdentity)
				require.True(t, domain.IdentityJSONEqual([]byte(replacement), updated.BPSProfile))
			}
		})
	}
}

// TestCodexIdentityGroupStillExclusivePG 0002 拆索引后，Codex 组内部仍必须互斥：
// 同一 (codex_email, codex_account_id) 再写一条 codex-pat 行要撞部分唯一索引
// （23505）。放宽 BPS 与 Codex 的并存，不能顺手放宽 oauth/pat 混写。
func TestCodexIdentityGroupStillExclusivePG(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()

	oauthTpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "grp-codex-oauth", CredentialType: credential.TypeCodexOAuth,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	patTpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "grp-codex-pat", CredentialType: credential.TypeCodexPAT,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)

	const email, upstream = "group@example.com", "acct-group-1"
	res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{{
		CodexEmail: email, CodexAccountID: upstream,
		CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt",
	}}, &oauthTpl.ID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported, "base oauth row must exist")

	// 直接由 repo 写入第二条同组（不同 Codex 类型）行：import 层的跨类型检查
	// 之外，DB 的部分唯一索引也必须是兜底，而不是只有应用层记得判。
	acc, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
		Name: "pat-duplicate", TemplateID: patTpl.ID, Enabled: true, MaxConcurrency: 1,
	})
	require.NoError(t, err)
	_, err = repos.AccountExts.UpsertAccountExt(ctx, &domain.AccountExt{
		AccountID: acc.ID, CredentialType: credential.TypeCodexPAT,
		CodexEmail: pgStrPtr(t, email), CodexAccountID: pgStrPtr(t, upstream),
		CodexPATKey: pgStrPtr(t, "pat-key"),
	})
	require.Error(t, err, "oauth 与 pat 共用同一身份组，第二行必须被唯一索引拒绝")
	require.Contains(t, err.Error(), "23505")
}
