// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
)

func TestPGMultiProxyDeviceLogin(t *testing.T) {
	ctx := t.Context()
	seed, r := newCodexImportPG(t)
	tpl, err := r.CreateTemplate(ctx, &domain.Template{Name: "bps-login", CredentialType: credential.TypeBPS,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, ModelMapping: domain.ModelMapping{}})
	require.NoError(t, err)
	owner := seedSupplierUserSvc(t, r, "device-owner@example.com")
	a := seedPrivateProxy(t, seed, owner.ID, "device-a")
	b := seedPrivateProxy(t, seed, owner.ID, "device-b")
	gone := seedPrivateProxy(t, seed, owner.ID, "device-gone")
	cfg := &domain.CodexImportConfig{SupplierUserID: &owner.ID, ProxyIDs: &[]int64{a, gone}}
	// 预检通过后才失去尾项：授权已消费，写入冲突且不留孤儿。下一次预检仍为 404。
	calls := 0
	changing := &ownerChangeLogin{disable: func() {
		calls++
		require.NoError(t, r.DeleteProxy(ctx, gone))
	}}
	svc := New(Deps{Store: r, Invalidate: NopInvalidator{}, BPSLogin: changing, EmailCodeStore: testEmailCodes})
	_, err = svc.CompleteDeviceLogin(ctx, domain.DeviceLoginBPS, "grant", "code", tpl.ID, nil, cfg)
	require.ErrorIs(t, err, ErrConflict)
	require.Contains(t, err.Error(), "登录成功但账号写入失败——请在账号列表确认或重新登录")
	require.Equal(t, 1, calls)
	_, err = svc.CompleteDeviceLogin(ctx, domain.DeviceLoginBPS, "another", "new-code", tpl.ID, nil, cfg)
	require.ErrorIs(t, err, ErrNotFound)
	require.Equal(t, 1, calls)
	_, count, err := r.ListAccounts(ctx, repository.ListQuery{})
	require.NoError(t, err)
	require.Zero(t, count)

	provider := &fakeBPSLoginProvider{fakeCodexLoginProvider: fakeCodexLoginProvider{
		status: domain.CodexLoginAuthorized, tokens: &domain.CodexLoginTokens{
			Email: "device@example.com", AccountID: "account", AccessToken: "at", RefreshToken: "rt",
		},
	}}
	inv, pub := &invRecorder{}, &notifyRecorder{}
	svc = New(Deps{Store: r, Invalidate: inv, Publisher: pub, BPSLogin: provider, EmailCodeStore: testEmailCodes})
	cfg.ProxyIDs = &[]int64{b, a}
	first, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginBPS, "first", "code", tpl.ID, nil, cfg)
	require.NoError(t, err)
	require.True(t, first.Imported)
	got, err := svc.GetAccount(ctx, first.AccountID)
	require.NoError(t, err)
	require.Equal(t, []int64{b, a}, got.ProxyIDs())
	got, err = svc.PatchAccount(ctx, first.AccountID, repository.AccountPatch{ProxyIDs: &[]int64{a, b}}, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), got.BPSAuthEpoch)
	// Reauthorization ignores a proposed group: the live account stays ungrouped.
	_, _, gid := seedCodexImportTemplates(t, r)
	provider.tokens.RefreshToken = "new-rt"
	second, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginBPS, "second", "code", tpl.ID, &gid, cfg)
	require.NoError(t, err)
	require.False(t, second.Imported)
	require.Equal(t, first.AccountID, second.AccountID)
	groups, err := r.GetAccountGroups(ctx, second.AccountID)
	require.NoError(t, err)
	require.Empty(t, groups)
	got, err = svc.GetAccount(ctx, first.AccountID)
	require.NoError(t, err)
	require.Equal(t, []int64{a, b}, got.ProxyIDs())
	require.Equal(t, int64(3), got.IdentityRevision)
	require.Zero(t, got.BPSAuthEpoch)
	// No groups on any write: both the local and remote schedulers need current
	// route/epoch facts for probes, including on credential-only reauthorization.
	require.Equal(t, 3, inv.countKind("templates"))
	require.Len(t, pub.changes, 3)
	for _, ch := range pub.changes {
		require.True(t, ch.Templates)
	}
	_, err = svc.PatchAccount(ctx, first.AccountID, repository.AccountPatch{ProxyIDs: &[]int64{a, b}}, nil)
	require.NoError(t, err)
	require.Equal(t, 3, inv.countKind("templates"), "idempotent binding")
	require.Len(t, pub.changes, 3)
	provider.tokens.Email, provider.tokens.AccountID = "other@example.com", "other"
	grouped, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginBPS, "grouped", "code", tpl.ID, &gid, cfg)
	require.NoError(t, err)
	require.Equal(t, []int64{gid}, inv.last().gids)
	require.False(t, pub.changes[3].Templates)
	ids := []int64{grouped.AccountID, first.AccountID}
	_, err = svc.UpdateAccountsBatch(ctx, ids, repository.AccountPatch{ProxyIDs: &[]int64{b, a}})
	require.NoError(t, err)
	require.Equal(t, 4, inv.countKind("templates"), "mixed batch must include the ungrouped row")
	require.True(t, pub.changes[4].Templates)
	require.NoError(t, svc.DeleteAccountsBatch(ctx, ids))
	require.Equal(t, 5, inv.countKind("templates"))
	require.True(t, pub.changes[5].Templates)
	provider.tokens.Email, provider.tokens.AccountID = "device@example.com", "account"
	// Reentry creates a new, ungrouped account. Recovery cannot revive its predecessor.
	fresh, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginBPS, "reentry", "code", tpl.ID, nil, cfg)
	require.NoError(t, err)
	require.True(t, fresh.Imported)
	require.NotEqual(t, first.AccountID, fresh.AccountID)
	got, err = svc.GetAccount(ctx, first.AccountID)
	require.NoError(t, err)
	require.NotNil(t, got.DeletedAt)
	_, err = svc.RecoverAccount(ctx, first.AccountID, got.LifecycleRevision)
	require.ErrorIs(t, err, ErrNotFound)
	got, err = svc.GetAccount(ctx, fresh.AccountID)
	require.NoError(t, err)
	recovered, err := svc.RecoverAccount(ctx, fresh.AccountID, got.LifecycleRevision)
	require.NoError(t, err)
	require.Greater(t, recovered.FailureEpoch, got.FailureEpoch)
	require.NoError(t, svc.DeleteAccount(ctx, fresh.AccountID))
	require.Equal(t, 8, inv.countKind("templates"))
	require.Len(t, pub.changes, 9)
	for _, ch := range pub.changes[6:] {
		require.True(t, ch.Templates)
	}
}

func TestPGMultiProxyCodexImport(t *testing.T) {
	svc, r := newCodexImportPG(t)
	ctx := t.Context()
	_, tpl, _ := seedCodexImportTemplates(t, r)
	owner := seedSupplierUserSvc(t, r, "owner@example.com")
	a := seedPrivateProxy(t, svc, owner.ID, "a")
	b := seedPrivateProxy(t, svc, owner.ID, "b")
	p := seedBindingProxy(t, svc, "platform")
	rows := []domain.CodexPATImportItem{{CodexEmail: "id@example.com", CodexAccountID: "id", CodexPATKey: "first"}}
	cfg := domain.CodexImportConfig{SupplierUserID: &owner.ID, ProxyIDs: &[]int64{a, b}}
	_, err := svc.ImportCodexPATAccounts(supplierScopeCtx(owner.ID), rows, &tpl, nil, domain.CodexImportConfig{ProxyIDs: &[]int64{a, p}})
	require.ErrorIs(t, err, ErrNotFound)
	_, err = svc.ImportCodexPATAccounts(ctx, rows, &tpl, nil, domain.CodexImportConfig{ProxyID: &p, ProxyIDs: &[]int64{p}})
	require.ErrorIs(t, err, ErrInvalidInput)
	res, err := svc.ImportCodexPATAccounts(ctx, rows, &tpl, nil, cfg)
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported)
	rows[0].CodexPATKey = "second"
	cfg.ProxyIDs = &[]int64{b, a}
	res, err = svc.ImportCodexPATAccounts(ctx, rows, &tpl, nil, cfg)
	require.NoError(t, err)
	require.Equal(t, 1, res.Updated)
	ext, err := r.FindAccountExtByCodexKey(ctx, "id@example.com", "id", credential.TypeCodexPAT)
	require.NoError(t, err)
	got, err := r.GetAccount(ctx, ext.AccountID)
	require.NoError(t, err)
	require.Equal(t, []int64{a, b}, got.ProxyIDs())
	require.Equal(t, int64(2), got.IdentityRevision)
}

// —— codex 凭据批量导入 service 层（fakeStore——幂等矩阵/行级失败/事务回滚/
// 缺省断言/invalidate 批末一次；真实 PG 见 codex_import_pg_test.go） ——

// importFixture 组装导入用模板/组/服务（invRecorder 断言 invalidate 批末一次）。
func importFixture(t *testing.T) (*Service, *fakeStore, *invRecorder) {
	t.Helper()
	store := newFakeStore()
	tpl := &domain.Template{ID: 1, Name: "t", CredentialType: credential.TypeCodexOAuth}
	store.tpls[1] = tpl
	g := &domain.Group{ID: 7, Name: "g", Visibility: domain.GroupVisibilityPublic}
	store.groups[7] = g
	rec := &invRecorder{}
	svc := New(Deps{Store: store, Scheduler: nil, Invalidate: rec, Publisher: nil, RuleReload: nil, Auth: nil, Log: nil, EmailCodeStore: testEmailCodes})
	return svc, store, rec
}

//go:fix inline
func mcPtr(v int) *int { return new(v) }

// TestImportCodexOAuthAccountsIdempotent 幂等矩阵（oauth）：新建 → imported；
// 同键重导 → updated（凭据更新、身份沿用、并发不动）；不同键共存；批内
// 同键后者胜。
func TestImportCodexOAuthAccountsIdempotent(t *testing.T) {
	ctx := context.Background()
	svc, store, _ := importFixture(t)

	tplID := int64(1)
	gid := int64(7)

	t.Run("new key imported with identity and defaults", func(t *testing.T) {
		res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "a@example.com", CodexAccountID: "acc-1",
				CodexOAuthToken: "at-1", CodexOAuthRefreshToken: "rt-1"},
		}, &tplID, &gid, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 1, res.Imported)
		require.Equal(t, 0, res.Updated)
		require.Empty(t, res.Failed)

		binding, err := store.FindAccountExtByCodexKey(ctx, "a@example.com", "acc-1", credential.TypeCodexOAuth)
		require.NoError(t, err)
		ext, err := store.GetAccountExt(ctx, binding.AccountID)
		require.NoError(t, err)
		require.Equal(t, credential.TypeCodexOAuth, ext.CredentialType)
		require.Equal(t, "at-1", *ext.CodexOAuthToken)
		require.Equal(t, "rt-1", *ext.CodexOAuthRefreshToken)
		require.NotNil(t, ext.CodexIdentity)
		require.NotEmpty(t, ext.CodexIdentity.InstallationID, "身份自动生成")

		acc, err := store.GetAccount(ctx, ext.AccountID)
		require.NoError(t, err)
		require.Equal(t, "a@example.com", acc.Name, "name = codex_email")
		require.Equal(t, 25, acc.MaxConcurrency, "max_concurrency 缺省 25（非 8红绿）")
		require.Equal(t, tplID, acc.TemplateID)
		gs, err := store.GetAccountGroups(ctx, acc.ID)
		require.NoError(t, err)
		require.Equal(t, []int64{gid}, gs, "group_id 传入 → 归组")
	})

	t.Run("same key re-import updated credentials only", func(t *testing.T) {
		res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "a@example.com", CodexAccountID: "acc-1",
				CodexOAuthToken: "at-2", CodexOAuthRefreshToken: "rt-2"},
		}, &tplID, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 0, res.Imported)
		require.Equal(t, 1, res.Updated)
		require.Empty(t, res.Failed)

		binding, err := store.FindAccountExtByCodexKey(ctx, "a@example.com", "acc-1", credential.TypeCodexOAuth)
		require.NoError(t, err)
		ext, err := store.GetAccountExt(ctx, binding.AccountID)
		require.NoError(t, err)
		require.Equal(t, "at-2", *ext.CodexOAuthToken, "凭据更新")
		require.Equal(t, "rt-2", *ext.CodexOAuthRefreshToken)
		require.NotNil(t, ext.CodexIdentity, "身份沿用（部分更新零触碰）")
		acc, err := store.GetAccount(ctx, ext.AccountID)
		require.NoError(t, err)
		require.Equal(t, 25, acc.MaxConcurrency, "并发不动")
		gs, err := store.GetAccountGroups(ctx, acc.ID)
		require.NoError(t, err)
		require.Equal(t, []int64{gid}, gs, "归属不动（updated 不触碰）")
	})

	t.Run("different keys coexist", func(t *testing.T) {
		res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "a@example.com", CodexAccountID: "acc-2",
				CodexOAuthToken: "at-3", CodexOAuthRefreshToken: "rt-3"},
			{CodexEmail: "b@example.com", CodexAccountID: "acc-1",
				CodexOAuthToken: "at-4", CodexOAuthRefreshToken: "rt-4"},
		}, &tplID, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 2, res.Imported)
		require.Equal(t, 0, res.Updated)
		require.Empty(t, res.Failed)
		for _, key := range [][2]string{{"a@example.com", "acc-2"}, {"b@example.com", "acc-1"}} {
			_, err := store.FindAccountExtByCodexKey(ctx, key[0], key[1], credential.TypeCodexOAuth)
			require.NoError(t, err, "组合键语义：同 email 多 account_id / 同 account_id 多 email 共存")
		}
	})

	t.Run("batch duplicate keys last wins", func(t *testing.T) {
		res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "c@example.com", CodexAccountID: "acc-9",
				CodexOAuthToken: "at-first", CodexOAuthRefreshToken: "rt-first"},
			{CodexEmail: "c@example.com", CodexAccountID: "acc-9",
				CodexOAuthToken: "at-last", CodexOAuthRefreshToken: "rt-last"},
		}, &tplID, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 1, res.Imported)
		require.Equal(t, 1, res.Updated)
		require.Empty(t, res.Failed)
		binding, err := store.FindAccountExtByCodexKey(ctx, "c@example.com", "acc-9", credential.TypeCodexOAuth)
		require.NoError(t, err)
		ext, err := store.GetAccountExt(ctx, binding.AccountID)
		require.NoError(t, err)
		require.Equal(t, "at-last", *ext.CodexOAuthToken, "批内同键逐行顺序应用后者胜")
		require.Equal(t, "rt-last", *ext.CodexOAuthRefreshToken)
	})
}

// TestImportCodexPATAccountsIdempotent pat 幂等矩阵（对称：新建 → imported /
// 同键重导 → updated 仅 pat_key / 跨类型同键 → 行级 failed）。
func TestImportCodexPATAccountsIdempotent(t *testing.T) {
	ctx := context.Background()
	svc, store, _ := importFixture(t)
	// pat 端点模板（类型按端点——模板存在性即校验面）
	store.tpls[2] = &domain.Template{ID: 2, Name: "tp", CredentialType: credential.TypeCodexPAT}
	tplID, gid := int64(2), int64(7)

	res, err := svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{
		{CodexEmail: "p@example.com", CodexAccountID: "p-1", CodexPATKey: "pat-1"},
	}, &tplID, &gid, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported)
	require.Empty(t, res.Failed)
	binding, err := store.FindAccountExtByCodexKey(ctx, "p@example.com", "p-1", credential.TypeCodexOAuth)
	require.NoError(t, err)
	ext, err := store.GetAccountExt(ctx, binding.AccountID)
	require.NoError(t, err)
	require.Equal(t, credential.TypeCodexPAT, ext.CredentialType)
	require.Equal(t, "pat-1", *ext.CodexPATKey)
	require.Nil(t, ext.CodexOAuthToken, "pat 行零 oauth 列")
	identity := ext.CodexIdentity

	res, err = svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{
		{CodexEmail: "p@example.com", CodexAccountID: "p-1", CodexPATKey: "pat-2",
			MaxConcurrency: new(3)},
	}, &tplID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 0, res.Imported)
	require.Equal(t, 1, res.Updated)
	require.Empty(t, res.Failed)
	binding, err = store.FindAccountExtByCodexKey(ctx, "p@example.com", "p-1", credential.TypeCodexOAuth)
	require.NoError(t, err)
	ext, err = store.GetAccountExt(ctx, binding.AccountID)
	require.NoError(t, err)
	require.Equal(t, "pat-2", *ext.CodexPATKey, "pat_key 更新")
	require.Equal(t, identity, ext.CodexIdentity, "身份沿用（部分更新零触碰）")
	acc, err := store.GetAccount(ctx, ext.AccountID)
	require.NoError(t, err)
	require.Equal(t, 25, acc.MaxConcurrency, "updated 并发不动（显式传 3 也不动——配置面分离）")

	// 跨类型同键：oauth 端点命中 pat 行 → 行级 failed（不跨类型混写）；
	// oauth 端点须配 oauth 模板（模板类型匹配校验——template 1 为 codex-oauth）
	oauthTplID := int64(1)
	res, err = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "p@example.com", CodexAccountID: "p-1",
			CodexOAuthToken: "at-x", CodexOAuthRefreshToken: "rt-x"},
	}, &oauthTplID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 0, res.Imported)
	require.Equal(t, 0, res.Updated)
	require.Len(t, res.Failed, 1)
	require.Equal(t, 0, res.Failed[0].Index, "failed index = items 原始下标")
	require.Contains(t, res.Failed[0].Error, "凭据类型不匹配")
	binding, err = store.FindAccountExtByCodexKey(ctx, "p@example.com", "p-1", credential.TypeCodexOAuth)
	require.NoError(t, err)
	ext, err = store.GetAccountExt(ctx, binding.AccountID)
	require.NoError(t, err)
	require.Equal(t, credential.TypeCodexPAT, ext.CredentialType, "跨类型不混写（oauth 列零写入）")
	require.Nil(t, ext.CodexOAuthToken)
}

// TestImportCodexRowLevelFailures 行级失败：混合批计数正确 + failed index/error；
// 校验矩阵（必填缺失/成对/expires 格式/email 格式 → 行级 failed）；
// group_id 不存在 → 行级 failed（整体回滚无孤儿）。
func TestImportCodexRowLevelFailures(t *testing.T) {
	ctx := context.Background()
	svc, store, _ := importFixture(t)
	tplID := int64(1)

	t.Run("mixed batch counts and indices", func(t *testing.T) {
		res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "ok1@example.com", CodexAccountID: "a1",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
			{CodexEmail: "bad-email", CodexAccountID: "a2", // index 1：email 非法
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
			{CodexEmail: "ok2@example.com", CodexAccountID: "a3",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
			{CodexEmail: "ok3@example.com", CodexAccountID: "a4", // index 3：成对破坏
				CodexOAuthToken: "at"},
		}, &tplID, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 2, res.Imported)
		require.Equal(t, 0, res.Updated)
		require.Len(t, res.Failed, 2)
		require.Equal(t, 1, res.Failed[0].Index)
		require.Contains(t, res.Failed[0].Error, "codex_email")
		require.Equal(t, 3, res.Failed[1].Index)
		require.Contains(t, res.Failed[1].Error, "成对")
		// 失败行不落库；成功行落库
		_, err = store.FindAccountExtByCodexKey(ctx, "bad-email", "a2", credential.TypeCodexOAuth)
		require.ErrorIs(t, err, repository.ErrNotFound)
		_, err = store.FindAccountExtByCodexKey(ctx, "ok2@example.com", "a3", credential.TypeCodexOAuth)
		require.NoError(t, err)
	})

	t.Run("validation matrix", func(t *testing.T) {
		expiresBad := "not-a-time"
		res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "v1@example.com", CodexAccountID: "v1",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt", CodexOAuthExpiresAt: &expiresBad},
			{CodexEmail: "v2@example.com", CodexAccountID: "", // account_id 必填
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
			{CodexEmail: "", CodexAccountID: "v3", // email 必填
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
		}, &tplID, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 0, res.Imported)
		require.Len(t, res.Failed, 3)
		require.Contains(t, res.Failed[0].Error, "RFC3339")
		require.Contains(t, res.Failed[1].Error, "codex_account_id")
		require.Contains(t, res.Failed[2].Error, "codex_email")
	})

	t.Run("expires valid RFC3339 accepted", func(t *testing.T) {
		exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "v5@example.com", CodexAccountID: "v5",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt", CodexOAuthExpiresAt: &exp},
		}, &tplID, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 1, res.Imported)
		require.Empty(t, res.Failed)
		binding, err := store.FindAccountExtByCodexKey(ctx, "v5@example.com", "v5", credential.TypeCodexOAuth)
		require.NoError(t, err)
		ext, err := store.GetAccountExt(ctx, binding.AccountID)
		require.NoError(t, err)
		require.NotNil(t, ext.CodexOAuthExpiresAt)
		require.Equal(t, exp, ext.CodexOAuthExpiresAt.UTC().Format(time.RFC3339))
	})

	t.Run("missing group row failed no orphan", func(t *testing.T) {
		missingGid := int64(999)
		res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "g1@example.com", CodexAccountID: "g1",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
		}, &tplID, &missingGid, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 0, res.Imported)
		require.Len(t, res.Failed, 1)
		require.Equal(t, "账号或绑定条件已变化，本行未写入", res.Failed[0].Error)
		// 单行事务整体回滚：无 account 行无 ext 行（无孤儿）
		_, err = store.FindAccountExtByCodexKey(ctx, "g1@example.com", "g1", credential.TypeCodexOAuth)
		require.ErrorIs(t, err, repository.ErrNotFound, "ext 无残留")
		for _, a := range store.accs {
			require.NotEqual(t, "g1@example.com", a.Name, "account 无残留")
		}
	})
}

// TestImportCodexTxRollback 单行事务回滚：事务内 ext 写入失败（注入）→ 无
// account 行无 ext 行（无孤儿——不搞补偿软删）。
func TestImportCodexTxRollback(t *testing.T) {
	ctx := context.Background()
	svc, store, _ := importFixture(t)
	store.txUpsertExtErr = errors.New("injected ext failure")
	tplID := int64(1)

	res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "rb@example.com", CodexAccountID: "rb",
			CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
	}, &tplID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 0, res.Imported)
	require.Len(t, res.Failed, 1)
	require.Equal(t, "账号写入失败", res.Failed[0].Error)
	_, err = store.FindAccountExtByCodexKey(ctx, "rb@example.com", "rb", credential.TypeCodexOAuth)
	require.ErrorIs(t, err, repository.ErrNotFound, "ext 回滚")
	for _, a := range store.accs {
		require.NotEqual(t, "rb@example.com", a.Name, "account 回滚（无孤儿）")
	}
}

// TestImportCodexTemplateTypeMismatch 模板 credential_type 与端点类型错配 →
// 400 整批拒绝（task review Important 1——防违反 ext 类型 == 模板类型硬不变量）。
func TestImportCodexTemplateTypeMismatch(t *testing.T) {
	ctx := context.Background()
	svc, store, _ := importFixture(t)
	// pat 类型模板（oauth 端点错误配用）
	store.tpls[2] = &domain.Template{ID: 2, Name: "pat-tpl", CredentialType: credential.TypeCodexPAT}
	patTpl := int64(2)

	t.Run("oauth endpoint with pat template rejected", func(t *testing.T) {
		_, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "m@example.com", CodexAccountID: "m",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
		}, &patTpl, nil, domain.CodexImportConfig{})
		require.ErrorIs(t, err, ErrInvalidInput)
		require.Contains(t, err.Error(), "模板类型不匹配")
	})

	t.Run("pat endpoint with oauth template rejected", func(t *testing.T) {
		oauthTpl := int64(1)
		_, err := svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{
			{CodexEmail: "m@example.com", CodexAccountID: "m", CodexPATKey: "pat"},
		}, &oauthTpl, nil, domain.CodexImportConfig{})
		require.ErrorIs(t, err, ErrInvalidInput)
		require.Contains(t, err.Error(), "模板类型不匹配")
	})

	t.Run("matching template accepted", func(t *testing.T) {
		oauthTpl := int64(1)
		res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "m@example.com", CodexAccountID: "m",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
		}, &oauthTpl, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 1, res.Imported)
	})
}

// 软删后创建新账号，旧账号保留删除标记。
func TestImportCodexSoftDeletedAccount(t *testing.T) {
	ctx := context.Background()
	svc, store, _ := importFixture(t)
	tplID := int64(1)

	// 先导入成功
	res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "del@example.com", CodexAccountID: "del",
			CodexOAuthToken: "at-1", CodexOAuthRefreshToken: "rt-1"},
	}, &tplID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported)
	ext, err := store.FindAccountExtByCodexKey(ctx, "del@example.com", "del", credential.TypeCodexOAuth)
	require.NoError(t, err)

	// 软删（fake 硬删——直接置 DeletedAt 模拟真实 repo 软删形态）
	now := getFixedTime()
	store.mu.Lock()
	store.accs[ext.AccountID].DeletedAt = &now
	revBefore := store.accs[ext.AccountID].LifecycleRevision
	store.mu.Unlock()

	// 重导只转交绑定，不复活旧账号。
	res, err = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "del@example.com", CodexAccountID: "del",
			CodexOAuthToken: "at-2", CodexOAuthRefreshToken: "rt-2"},
	}, &tplID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported)
	require.Zero(t, res.Updated)
	require.Empty(t, res.Failed)

	acc, err := store.GetAccount(ctx, ext.AccountID)
	require.NoError(t, err)
	require.Equal(t, &now, acc.DeletedAt)
	require.Equal(t, revBefore+1, acc.LifecycleRevision, "旧账号撤销仅推进一次")
	bindingExt2, err := store.FindAccountExtByCodexKey(ctx, "del@example.com", "del", credential.TypeCodexOAuth)
	require.NoError(t, err)
	require.NotEqual(t, ext.AccountID, bindingExt2.AccountID)
	require.Equal(t, ext.BindingID, bindingExt2.BindingID)
	ext2, err := store.GetAccountExt(ctx, bindingExt2.AccountID)
	require.NoError(t, err)
	require.Equal(t, "at-2", *ext2.CodexOAuthToken, "凭据已换新")
	require.Equal(t, "rt-2", *ext2.CodexOAuthRefreshToken, "refresh 同步换新")
}

// failCredentialWriteStore 凭据写入故障注入（其余方法沿用 fakeStore）。
type failCredentialWriteStore struct {
	*fakeStore
	calls int
}
type failCredentialTx struct {
	repository.TxStore
	store *failCredentialWriteStore
}

func (s *failCredentialWriteStore) WithAccountTx(ctx context.Context, fn func(repository.TxStore) error) error {
	return s.fakeStore.WithAccountTx(ctx, func(tx repository.TxStore) error { return fn(failCredentialTx{tx, s}) })
}
func (tx failCredentialTx) CreateBoundAccount(ctx context.Context, a *domain.Account, e *domain.AccountExt, g *int64, prev *repository.AccountBinding) (*domain.Account, error) {
	if prev == nil {
		return tx.TxStore.CreateBoundAccount(ctx, a, e, g, prev)
	}
	private := tx.TxStore.(*fakeTx)
	id := private.nextID
	failure := errors.New("credentials write failed")
	private.upsertErr = failure
	out, err := tx.TxStore.CreateBoundAccount(ctx, a, e, g, prev)
	// Count only a failure at the intended seam, not a rejection before creation.
	if errors.Is(err, failure) && private.accs[id] != nil && private.accExts[id] == nil {
		tx.store.calls++
	}
	return out, err
}

// TestImportCodexSoftDeletedAccountCredentialFailureKeepsDeleted 凭据写失败 ⇒
// 账号**保持软删**：未提交的重导不能让账号带着旧凭据回到选号面。
func TestImportCodexSoftDeletedAccountCredentialFailureKeepsDeleted(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	store.tpls[1] = &domain.Template{ID: 1, Name: "t", CredentialType: credential.TypeCodexOAuth}
	broken := &failCredentialWriteStore{fakeStore: store}
	svc := New(Deps{Store: broken, Invalidate: &invRecorder{}, EmailCodeStore: testEmailCodes})
	tplID := int64(1)

	res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "keep@example.com", CodexAccountID: "keep",
			CodexOAuthToken: "at-1", CodexOAuthRefreshToken: "rt-1"},
	}, &tplID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported)
	ext, err := store.FindAccountExtByCodexKey(ctx, "keep@example.com", "keep", credential.TypeCodexOAuth)
	require.NoError(t, err)

	now := getFixedTime()
	store.mu.Lock()
	store.accs[ext.AccountID].DeletedAt = &now
	revBefore := store.accs[ext.AccountID].LifecycleRevision
	store.mu.Unlock()

	res, err = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "keep@example.com", CodexAccountID: "keep",
			CodexOAuthToken: "at-2", CodexOAuthRefreshToken: "rt-2"},
	}, &tplID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 0, res.Updated)
	require.Equal(t, 1, broken.calls)
	require.Zero(t, res.Imported)
	require.Len(t, res.Failed, 1)
	require.Equal(t, "账号写入失败", res.Failed[0].Error)
	require.Equal(t, 1, len(store.accs))
	require.Equal(t, 1, len(store.accExts))
	kept, err := store.GetAccountExt(ctx, ext.AccountID)
	require.NoError(t, err)
	require.Equal(t, ext.BindingID, kept.BindingID)
	require.True(t, *kept.CodexOAuthToken == "at-1" && *kept.CodexOAuthRefreshToken == "rt-1")

	acc, err := store.GetAccount(ctx, ext.AccountID)
	require.NoError(t, err)
	require.NotNil(t, acc.DeletedAt, "凭据写失败 ⇒ 不复活（不可路由，不回到选号面）")
	require.Equal(t, revBefore, acc.LifecycleRevision, "失败行零推进")
}

func TestReentryImportPreflight(t *testing.T) {
	ctx := t.Context()
	svc, repos := newCodexImportPG(t)
	oauth, pat, gid := seedCodexImportTemplates(t, repos)
	owner := seedSupplierUserSvc(t, repos, "owner@example.com")
	private := seedPrivateProxy(t, svc, owner.ID, "private")
	oauthRows := []domain.CodexOAuthImportItem{{CodexEmail: "oauth@example.com", CodexAccountID: "oauth", CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"}}
	patRows := []domain.CodexPATImportItem{{CodexEmail: "pat@example.com", CodexAccountID: "pat", CodexPATKey: "pat"}}
	cfg := domain.CodexImportConfig{ProxyID: &private}
	_, err := svc.ImportCodexOAuthAccounts(ctx, oauthRows, &oauth, nil, cfg)
	require.ErrorIs(t, err, ErrNotFound, "未指定 owner 不能用私池")
	_, err = svc.ImportCodexPATAccounts(ctx, patRows, &pat, nil, cfg)
	require.ErrorIs(t, err, ErrNotFound)

	// 未使用的组不属于批导预检；存活账号只更新凭据。
	res, err := svc.ImportCodexPATAccounts(ctx, patRows, &pat, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported)
	require.NoError(t, svc.DeleteGroup(ctx, gid))
	patRows[0].CodexPATKey = "updated"
	res, err = svc.ImportCodexPATAccounts(ctx, patRows, &pat, &gid, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Updated)

	require.NoError(t, svc.DeleteTemplate(ctx, oauth))
	require.NoError(t, svc.DeleteTemplate(ctx, pat))
	t.Run("history and rule references", func(t *testing.T) {
		tpl, err := svc.GetTemplate(ctx, oauth)
		require.NoError(t, err)
		require.NotNil(t, tpl.DeletedAt)
		group, err := svc.GetGroup(ctx, gid)
		require.NoError(t, err)
		require.NotNil(t, group.DeletedAt)
		targets := domain.ProbeTargets{Groups: []int64{gid}, Templates: []int64{oauth}}
		created, err := svc.CreateProbeRule(ctx, ProbeRuleInput{Name: "historical", Model: "m", Prompt: "hi", Targets: targets})
		require.NoError(t, err)
		got, err := svc.GetProbeRule(ctx, created.Rule.ID)
		require.NoError(t, err)
		require.Equal(t, targets, got.Rule.Targets)
		require.Equal(t, targets.Groups, got.Summary.Unmatched.Groups)
		require.Equal(t, targets.Templates, got.Summary.Unmatched.Templates)
	})

	for _, actor := range preflightScopes(t, owner.ID) {
		for _, tc := range []struct {
			name string
			tpl  *int64
			want error
		}{
			{"absent ID", nil, ErrInvalidInput},
			{"negative ID", new(int64(-1)), ErrInvalidInput},
			{"missing template", new(int64(999)), ErrNotFound},
			{"deleted OAuth", &oauth, ErrNotFound},
			{"deleted PAT", &pat, ErrNotFound},
		} {
			t.Run(actor.name+"/oauth/"+tc.name, func(t *testing.T) {
				res, err := svc.ImportCodexOAuthAccounts(actor.ctx, oauthRows, tc.tpl, nil, domain.CodexImportConfig{})
				require.ErrorIs(t, err, tc.want)
				require.Nil(t, res)
			})
			t.Run(actor.name+"/pat/"+tc.name, func(t *testing.T) {
				res, err := svc.ImportCodexPATAccounts(actor.ctx, patRows, tc.tpl, nil, domain.CodexImportConfig{})
				require.ErrorIs(t, err, tc.want)
				require.Nil(t, res)
			})
		}
	}
}

// TestImportCodexTopLevelValidation template_id 缺/不存在 → 400/404；invalidate/
// publish 批末一次（成功行）或零次（全失败）。
func TestImportCodexTopLevelValidation(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := importFixture(t)

	t.Run("template id missing 400", func(t *testing.T) {
		_, err := svc.ImportCodexOAuthAccounts(ctx, nil, nil, nil, domain.CodexImportConfig{})
		require.ErrorIs(t, err, ErrInvalidInput)
		_, err = svc.ImportCodexPATAccounts(ctx, nil, nil, nil, domain.CodexImportConfig{})
		require.ErrorIs(t, err, ErrInvalidInput)
	})

	t.Run("template missing 404", func(t *testing.T) {
		id := int64(999)
		_, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "x@example.com", CodexAccountID: "x", CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
		}, &id, nil, domain.CodexImportConfig{})
		require.ErrorIs(t, err, ErrNotFound)
	})
}

// TestImportCodexInvalidateOnce 批末 invalidate/publish 一次（成功行并集 gids；
// 全失败零次）。
func TestImportCodexInvalidateOnce(t *testing.T) {
	ctx := context.Background()
	svc, _, rec := importFixture(t)
	tplID, gid := int64(1), int64(7)

	// 成功批：imported（归组 7）+ updated（已有分组 7——updated 行取既有分组）
	res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "i1@example.com", CodexAccountID: "i1", CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
	}, &tplID, &gid, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported)

	res, err = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "i1@example.com", CodexAccountID: "i1", CodexOAuthToken: "at2", CodexOAuthRefreshToken: "rt2"},
	}, &tplID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Updated)

	require.Equal(t, 2, rec.total(), "每批一次（imported 批 + updated 批）")
	last := rec.last()
	require.Equal(t, "accounts", last.kind)
	require.ElementsMatch(t, []int64{gid}, last.gids, "updated 行既有分组并入 gids（凭据变更须重载调度器组快照）")
	require.False(t, last.key, "凭据变更不走 clients 失效（sig 比对重建机制）")

	// 全失败批：invalidate 零次
	store2 := newFakeStore()
	store2.tpls[1] = &domain.Template{ID: 1, Name: "t", CredentialType: credential.TypeCodexOAuth}
	rec2 := &invRecorder{}
	svc2 := New(Deps{Store: store2, Scheduler: nil, Invalidate: rec2, Publisher: nil, RuleReload: nil, Auth: nil, Log: nil, EmailCodeStore: testEmailCodes})
	bad := "bad"
	_, err = svc2.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "z@example.com", CodexAccountID: "z", CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt", CodexOAuthExpiresAt: &bad},
	}, &tplID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 0, rec2.total(), "全失败批 invalidate 零次")
}

// TestImportCodexPublishOnce publish 批末一次（Change{Groups: gids}）。
func TestImportCodexPublishOnce(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := importFixture(t)
	pub := &notifyRecorder{}
	svc.pub = pub
	tplID, gid := int64(1), int64(7)

	_, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "pub@example.com", CodexAccountID: "pub", CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
	}, &tplID, &gid, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, len(pub.changes))
	require.Equal(t, []int64{gid}, pub.changes[0].Groups)

	// 全失败批 publish 零次（空 Change 判空跳过）
	pub.changes = nil
	bad := "bad"
	_, err = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "pub2@example.com", CodexAccountID: "pub2", CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt", CodexOAuthExpiresAt: &bad},
	}, &tplID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Empty(t, pub.changes)
}

// TestImportCodexConfigOnCreate 导入面 body 级账号配置（enabled / cache_domain /
// upstream_cost_multiplier）：只作用于**新建**行（updated 路径零触碰——与
// max_concurrency 同款"仅创建生效"）；缺省取创建默认；非法配置整批 400。
func TestImportCodexConfigOnCreate(t *testing.T) {
	ctx := context.Background()
	tplID := int64(1)

	t.Run("config applied to newly created account", func(t *testing.T) {
		svc, store, _ := importFixture(t)
		res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "cfg@example.com", CodexAccountID: "cfg-1",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
		}, &tplID, nil, domain.CodexImportConfig{
			Enabled:                  new(false),
			CacheDomain:              new("shared.example.com"),
			UpstreamCostMultiplierBp: new(25000),
		})
		require.NoError(t, err)
		require.Equal(t, 1, res.Imported)

		ext, err := store.FindAccountExtByCodexKey(ctx, "cfg@example.com", "cfg-1", credential.TypeCodexOAuth)
		require.NoError(t, err)
		acc, err := store.GetAccount(ctx, ext.AccountID)
		require.NoError(t, err)
		require.False(t, acc.Enabled, "enabled=false 落库")
		require.Equal(t, 25000, domain.MultBp(acc.UpstreamCostMultiplierBp), "×2.5 → 25000 bp")
		require.NotNil(t, acc.CacheDomain)
		require.Equal(t, "shared.example.com", *acc.CacheDomain)
	})

	// 出口代理：导入是**创建语义**（非三态）——>0 落列；谓词与创建面同源。
	t.Run("proxy binds the newly created account", func(t *testing.T) {
		svc, store, _ := importFixture(t)
		proxyID, err := svc.CreateProxy(ctx, validProxyInput())
		require.NoError(t, err)

		_, err = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "px@example.com", CodexAccountID: "px-1",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
		}, &tplID, nil, domain.CodexImportConfig{ProxyID: &proxyID})
		require.NoError(t, err)

		ext, err := store.FindAccountExtByCodexKey(ctx, "px@example.com", "px-1", credential.TypeCodexOAuth)
		require.NoError(t, err)
		acc, err := store.GetAccount(ctx, ext.AccountID)
		require.NoError(t, err)
		require.NotNil(t, acc.ProxyID, "proxy_id 必须落到新建行")
		require.Equal(t, proxyID, *acc.ProxyID)
	})

	// 不可绑（不存在/越界）→ 整批 404，且零落库：谓词在逐行解析与任何写入之前。
	t.Run("unbindable proxy rejects the whole batch before any write", func(t *testing.T) {
		svc, store, _ := importFixture(t)
		missing := int64(4242)
		_, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "nope@example.com", CodexAccountID: "nope-1",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
		}, &tplID, nil, domain.CodexImportConfig{ProxyID: &missing})
		require.ErrorIs(t, err, ErrNotFound)
		require.Empty(t, store.accs, "整批拒绝：零落库")
	})

	// 供应商面：私池代理只能承载其主的账号（成功），平台代理一律 404（不泄露存在性）。
	t.Run("supplier scope binds its own private proxy only", func(t *testing.T) {
		const uid = int64(41)
		sctx := supplierScopeCtx(uid)

		svc, store, _ := importFixture(t)
		private := validProxyInput()
		private.Host = "proxy.example.com" // 供应商自建入口：私网字面量会被拒（spec §3.6）
		privateID, err := svc.CreateProxy(sctx, private)
		require.NoError(t, err)
		_, err = svc.ImportCodexOAuthAccounts(sctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "sup@example.com", CodexAccountID: "sup-1",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
		}, &tplID, nil, domain.CodexImportConfig{ProxyID: &privateID})
		require.NoError(t, err)
		ext, err := store.FindAccountExtByCodexKey(ctx, "sup@example.com", "sup-1", credential.TypeCodexOAuth)
		require.NoError(t, err)
		acc, err := store.GetAccount(ctx, ext.AccountID)
		require.NoError(t, err)
		require.Equal(t, uid, acc.SupplierUserID, "供应商面归属恒为 JWT 本人")
		require.NotNil(t, acc.ProxyID)
		require.Equal(t, privateID, *acc.ProxyID)

		svc2, store2, _ := importFixture(t)
		platformID, err := svc2.CreateProxy(ctx, validProxyInput()) // 管理面 ⇒ 平台池
		require.NoError(t, err)
		_, err = svc2.ImportCodexOAuthAccounts(sctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "sup2@example.com", CodexAccountID: "sup-2",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
		}, &tplID, nil, domain.CodexImportConfig{ProxyID: &platformID})
		require.ErrorIs(t, err, ErrNotFound, "供应商绑平台代理 ⇒ 404")
		require.Empty(t, store2.accs, "整批拒绝：零落库")
	})

	t.Run("absent config keeps create defaults", func(t *testing.T) {
		svc, store, _ := importFixture(t)
		_, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "def@example.com", CodexAccountID: "def-1",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
		}, &tplID, nil, domain.CodexImportConfig{})
		require.NoError(t, err)
		ext, err := store.FindAccountExtByCodexKey(ctx, "def@example.com", "def-1", credential.TypeCodexOAuth)
		require.NoError(t, err)
		acc, err := store.GetAccount(ctx, ext.AccountID)
		require.NoError(t, err)
		require.True(t, acc.Enabled, "缺省启用")
		require.Equal(t, 10000, domain.MultBp(acc.UpstreamCostMultiplierBp), "缺省 ×1")
		require.Nil(t, acc.CacheDomain, "缺省账号私有域")
	})

	t.Run("empty cache domain means private domain", func(t *testing.T) {
		svc, store, _ := importFixture(t)
		_, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "empty@example.com", CodexAccountID: "empty-1",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
		}, &tplID, nil, domain.CodexImportConfig{CacheDomain: new("")})
		require.NoError(t, err)
		ext, err := store.FindAccountExtByCodexKey(ctx, "empty@example.com", "empty-1", credential.TypeCodexOAuth)
		require.NoError(t, err)
		acc, err := store.GetAccount(ctx, ext.AccountID)
		require.NoError(t, err)
		require.Nil(t, acc.CacheDomain, "空串 = 账号私有域")
	})

	t.Run("config does not touch an updated row", func(t *testing.T) {
		svc, store, _ := importFixture(t)
		proxyID, err := svc.CreateProxy(ctx, validProxyInput())
		require.NoError(t, err)
		item := []domain.CodexOAuthImportItem{{
			CodexEmail: "upd@example.com", CodexAccountID: "upd-1",
			CodexOAuthToken: "at-1", CodexOAuthRefreshToken: "rt-1",
		}}
		_, err = svc.ImportCodexOAuthAccounts(ctx, item, &tplID, nil, domain.CodexImportConfig{
			Enabled:                  new(false),
			CacheDomain:              new("first.example.com"),
			UpstreamCostMultiplierBp: new(25000),
			ProxyID:                  &proxyID,
		})
		require.NoError(t, err)

		item[0].CodexOAuthToken = "at-2"
		// 第二次带**另一条**代理：updated 分支只能换凭据，不得改绑。
		other := validProxyInput()
		other.Name = "p2"
		otherID, err := svc.CreateProxy(ctx, other)
		require.NoError(t, err)
		res, err := svc.ImportCodexOAuthAccounts(ctx, item, &tplID, nil, domain.CodexImportConfig{
			Enabled:                  new(true),
			CacheDomain:              new("second.example.com"),
			UpstreamCostMultiplierBp: new(10000),
			ProxyID:                  &otherID,
		})
		require.NoError(t, err)
		require.Equal(t, 1, res.Updated)

		binding, err := store.FindAccountExtByCodexKey(ctx, "upd@example.com", "upd-1", credential.TypeCodexOAuth)
		require.NoError(t, err)
		ext, err := store.GetAccountExt(ctx, binding.AccountID)
		require.NoError(t, err)
		require.Equal(t, "at-2", *ext.CodexOAuthToken, "凭据更新")
		acc, err := store.GetAccount(ctx, ext.AccountID)
		require.NoError(t, err)
		require.False(t, acc.Enabled, "updated 不动 enabled")
		require.Equal(t, 25000, domain.MultBp(acc.UpstreamCostMultiplierBp), "updated 不动倍率")
		require.NotNil(t, acc.CacheDomain)
		require.Equal(t, "first.example.com", *acc.CacheDomain, "updated 不动缓存域")
		require.NotNil(t, acc.ProxyID, "updated 不动出口代理")
		require.Equal(t, proxyID, *acc.ProxyID, "updated 不动出口代理")
	})

	t.Run("explicit zero multiplier is honoured", func(t *testing.T) {
		svc, store, _ := importFixture(t)
		_, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
			{CodexEmail: "free@example.com", CodexAccountID: "free-1",
				CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt"},
		}, &tplID, nil, domain.CodexImportConfig{UpstreamCostMultiplierBp: new(0)})
		require.NoError(t, err)
		ext, err := store.FindAccountExtByCodexKey(ctx, "free@example.com", "free-1", credential.TypeCodexOAuth)
		require.NoError(t, err)
		acc, err := store.GetAccount(ctx, ext.AccountID)
		require.NoError(t, err)
		require.Equal(t, 0, domain.MultBp(acc.UpstreamCostMultiplierBp), "×0（免费）不得被缺省吞掉")
	})

	t.Run("invalid config rejected whole batch", func(t *testing.T) {
		svc, store, _ := importFixture(t)
		item := []domain.CodexOAuthImportItem{{
			CodexEmail: "bad@example.com", CodexAccountID: "bad-1",
			CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt",
		}}
		for _, cfg := range []domain.CodexImportConfig{
			{CacheDomain: new("Bad_Domain")},
			{CacheDomain: new("UPPER.example.com")},
			{UpstreamCostMultiplierBp: new(-1)},
			{UpstreamCostMultiplierBp: new(100001)},
			{ProxyID: new(int64(-1))},
			{SupplierUserID: new(int64(-1))},
			{SupplierUserID: new(int64(0))},
		} {
			_, err := svc.ImportCodexOAuthAccounts(ctx, item, &tplID, nil, cfg)
			require.ErrorIs(t, err, ErrInvalidInput)
		}
		_, err := svc.ImportCodexOAuthAccounts(supplierScopeCtx(77), item, &tplID, nil, domain.CodexImportConfig{SupplierUserID: new(int64(88))})
		require.ErrorIs(t, err, ErrInvalidInput)
		_, err = svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{
			{CodexEmail: "bad@example.com", CodexAccountID: "bad-1", CodexPATKey: "pk"},
		}, &tplID, nil, domain.CodexImportConfig{CacheDomain: new("Bad_Domain")})
		require.ErrorIs(t, err, ErrInvalidInput)
		require.Empty(t, store.accs, "整批拒绝：零落库")
	})
}

// notifyRecorder 记录 publish 调用的测试假件。
type notifyRecorder struct{ changes []notify.Change }

func (n *notifyRecorder) Publish(_ context.Context, ch notify.Change) error {
	n.changes = append(n.changes, ch)
	return nil
}
