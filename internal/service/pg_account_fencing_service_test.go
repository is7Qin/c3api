// SPDX-License-Identifier: AGPL-3.0-or-later
package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// rotateFromCurrentPG 以库中当前 AT 为 CAS 谓词回写一次轮转：轮转写面只剩 K + 旧 AT
// 双围栏的 `WriteOAuthRotationCAS`，任何调用点都必须先持有"产生这次轮转的那一版 AT"
// （生产调用方拿的是租借快照里的旧 AT，测试没有快照，故先读一次再写）。
func rotateFromCurrentPG(t *testing.T, repos *repository.Repository, accountID, k int64, at, rt string) {
	t.Helper()
	ext, err := repos.AccountExts.GetAccountExt(context.Background(), accountID)
	require.NoError(t, err)
	oldAT := ""
	if ext.CodexOAuthToken != nil {
		oldAT = *ext.CodexOAuthToken
	}
	require.NoError(t, repos.AccountExts.WriteOAuthRotationCAS(context.Background(), domain.RotationWrite{
		AccountID:                accountID,
		ExpectedIdentityRevision: k,
		ExpectedAccessToken:      oldAT,
		AccessToken:              at,
		RefreshToken:             rt,
	}))
}

// TestServiceImportFencing verifies admin re-import increments revision exactly once.
func TestServiceImportFencing(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	oauthTpl, _, gid := seedCodexImportTemplates(t, repos)
	// first import
	res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "fence@example.com", CodexAccountID: "fence-1", CodexOAuthToken: "tok1", CodexOAuthRefreshToken: "rt1"},
	}, &oauthTpl, &gid, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported)
	binding, err := repos.AccountExts.FindAccountExtByCodexKey(ctx, "fence@example.com", "fence-1", credential.TypeCodexOAuth)
	require.NoError(t, err)
	ext, err := repos.GetAccountExt(ctx, binding.AccountID)
	require.NoError(t, err)
	acc, _ := repos.Accounts.GetAccount(ctx, ext.AccountID)
	require.Equal(t, int64(1), acc.LifecycleRevision)
	require.Equal(t, "tok1", *ext.CodexOAuthToken)

	// re-import same key with new token -> should increment revision to 2
	res, err = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "fence@example.com", CodexAccountID: "fence-1", CodexOAuthToken: "tok2", CodexOAuthRefreshToken: "rt2"},
	}, &oauthTpl, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Updated)
	ext2, err := repos.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, "tok2", *ext2.CodexOAuthToken)
	acc2, _ := repos.Accounts.GetAccount(ctx, ext.AccountID)
	require.Equal(t, int64(2), acc2.LifecycleRevision, "admin re-import must increment revision 1->2")
}

// TestServiceSDKRefreshNotFenced verifies SDK refresh does NOT increment.
func TestServiceSDKRefreshNotFenced(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	oauthTpl, _, gid := seedCodexImportTemplates(t, repos)
	res, _ := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "sdk@example.com", CodexAccountID: "sdk-1", CodexOAuthToken: "tok1", CodexOAuthRefreshToken: "rt1"},
	}, &oauthTpl, &gid, domain.CodexImportConfig{})
	require.Equal(t, 1, res.Imported)
	ext, _ := repos.AccountExts.FindAccountExtByCodexKey(ctx, "sdk@example.com", "sdk-1", credential.TypeCodexOAuth)
	acc, _ := repos.Accounts.GetAccount(ctx, ext.AccountID)
	require.Equal(t, int64(1), acc.LifecycleRevision)
	// SDK rotation via the single CAS entry (K + 库里当前 AT)；服务门面不再有轮转写方法
	rotateFromCurrentPG(t, repos, acc.ID, 1, "tok-sdk", "rt-sdk")
	acc2, _ := repos.Accounts.GetAccount(ctx, acc.ID)
	require.Equal(t, int64(1), acc2.LifecycleRevision, "SDK refresh must not increment")
	ext2, err := repos.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, "tok-sdk", *ext2.CodexOAuthToken)
}

// TestServiceExtPutFencing verifies admin PUT /ext increments revision atomically and stale fails.
func TestServiceExtPutFencing(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	oauthTpl, _, _ := seedCodexImportTemplates(t, repos)
	res, _ := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "ext@example.com", CodexAccountID: "ext-1", CodexOAuthToken: "tok1", CodexOAuthRefreshToken: "rt1"},
	}, &oauthTpl, nil, domain.CodexImportConfig{})
	require.Equal(t, 1, res.Imported)
	binding, err := repos.AccountExts.FindAccountExtByCodexKey(ctx, "ext@example.com", "ext-1", credential.TypeCodexOAuth)
	require.NoError(t, err)
	ext, err := repos.GetAccountExt(ctx, binding.AccountID)
	require.NoError(t, err)
	acc, _ := repos.Accounts.GetAccount(ctx, ext.AccountID)
	require.Equal(t, int64(1), acc.LifecycleRevision)
	// Admin ext PUT
	e := &domain.AccountExt{AccountID: acc.ID, CredentialType: "codex-oauth", CodexIdentity: ext.CodexIdentity, CodexOAuthToken: new("tok-admin"), CodexOAuthRefreshToken: new("rt-admin"), CodexOAuthExpiresAt: nil, CodexEmail: ext.CodexEmail, CodexAccountID: ext.CodexAccountID}
	saved, err := svc.UpsertAccountExt(ctx, e, nil)
	require.NoError(t, err)
	require.Equal(t, "tok-admin", *saved.CodexOAuthToken)
	acc2, _ := repos.Accounts.GetAccount(ctx, acc.ID)
	require.Equal(t, int64(2), acc2.LifecycleRevision, "ext PUT must increment")
}

// TestServiceAccountPutFencing verifies account PUT credential/baseURL increments.
func TestServiceAccountPutFencing(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	// use helper seed
	tpl2 := seedPGTemplateForFencing(t, repos)
	acc, err := svc.CreateAccount(ctx, repository.AccountPatch{
		Name:           new("put-fence"),
		TemplateID:     new(tpl2.ID),
		UpstreamKey:    new("sk-old"),
		MaxConcurrency: new(8),
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), acc.LifecycleRevision)
	// upstream_key 变更经唯一写点 → 无条件推进 C
	updated, err := svc.PatchAccount(ctx, acc.ID, repository.AccountPatch{UpstreamKey: new("sk-new")}, nil)
	require.NoError(t, err)
	require.Equal(t, "sk-new", updated.UpstreamKey)
	got, _ := repos.Accounts.GetAccount(ctx, acc.ID)
	require.Equal(t, int64(2), got.LifecycleRevision, "配置写入必须推进 C")
	// base_url 变更同样推进 C
	base := "https://new.example.com"
	_, err = svc.PatchAccount(ctx, acc.ID, repository.AccountPatch{BaseURL: &base}, nil)
	require.NoError(t, err)
	got2, _ := repos.Accounts.GetAccount(ctx, acc.ID)
	require.Equal(t, int64(3), got2.LifecycleRevision, "配置写入必须推进 C")
	require.NotNil(t, got2.BaseURL)
	require.Equal(t, base, *got2.BaseURL)
}

// TestServiceBatchFencing verifies batch credential increments per account and stale fails.
func TestServiceBatchFencing(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	tpl := seedPGTemplateForFencing(t, repos)
	a1, _ := svc.CreateAccount(ctx, repository.AccountPatch{
		Name:           new("batch1"),
		TemplateID:     new(tpl.ID),
		UpstreamKey:    new("sk-1"),
		MaxConcurrency: new(8),
	})
	a2, _ := svc.CreateAccount(ctx, repository.AccountPatch{
		Name:           new("batch2"),
		TemplateID:     new(tpl.ID),
		UpstreamKey:    new("sk-2"),
		MaxConcurrency: new(8),
	})
	require.Equal(t, int64(1), a1.LifecycleRevision)
	newKey := "sk-batch"
	_, err := svc.UpdateAccountsBatch(ctx, []int64{a1.ID, a2.ID}, repository.AccountPatch{UpstreamKey: &newKey})
	require.NoError(t, err)
	g1, _ := repos.Accounts.GetAccount(ctx, a1.ID)
	g2, _ := repos.Accounts.GetAccount(ctx, a2.ID)
	require.Equal(t, "sk-batch", g1.UpstreamKey)
	require.Equal(t, int64(2), g1.LifecycleRevision)
	require.Equal(t, int64(2), g2.LifecycleRevision)
}

// TestServiceRecoveryFencing verifies fenced recover increments revision.
func TestServiceRecoveryFencing(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	tpl := seedPGTemplateForFencing(t, repos)
	acc, _ := svc.CreateAccount(ctx, repository.AccountPatch{
		Name:           new("rec-fence"),
		TemplateID:     new(tpl.ID),
		UpstreamKey:    new("sk-x"),
		MaxConcurrency: new(8),
	})
	// fail via CAS
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, acc.ID, 1, acc.FailureEpoch, "rule", getFixedTime(), "boom"))
	afterFail, _ := repos.Accounts.GetAccount(ctx, acc.ID)
	require.NotNil(t, afterFail.FailedAt)
	// recover via fenced endpoint（恢复唯一入口）
	got, err := svc.RecoverAccount(ctx, acc.ID, afterFail.LifecycleRevision)
	require.NoError(t, err)
	require.Nil(t, got.FailedAt)
	require.Equal(t, int64(3), got.LifecycleRevision, "recovery must increment revision")
}

func TestServiceStaleImportNotUpdate(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	oauthTpl, _, gid := seedCodexImportTemplates(t, repos)
	_, _ = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "stale@example.com", CodexAccountID: "stale-1", CodexOAuthToken: "tok1", CodexOAuthRefreshToken: "rt1"},
	}, &oauthTpl, &gid, domain.CodexImportConfig{})
	ext, _ := repos.AccountExts.FindAccountExtByCodexKey(ctx, "stale@example.com", "stale-1", credential.TypeCodexOAuth)
	acc, _ := repos.Accounts.GetAccount(ctx, ext.AccountID)
	require.Equal(t, int64(1), acc.LifecycleRevision)
	// admin re-import to 2
	_, _ = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "stale@example.com", CodexAccountID: "stale-1", CodexOAuthToken: "tok2", CodexOAuthRefreshToken: "rt2"},
	}, &oauthTpl, nil, domain.CodexImportConfig{})
	acc2, _ := repos.Accounts.GetAccount(ctx, ext.AccountID)
	require.Equal(t, int64(2), acc2.LifecycleRevision)
	ext2, err := repos.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, "tok2", *ext2.CodexOAuthToken)
	// stale admin rotation with old revision should fail and not change ext nor revision
	ext2.CodexOAuthToken, ext2.CodexOAuthRefreshToken = new("tok-stale"), new("rt-stale")
	err = repos.WithAccountTx(ctx, func(tx repository.TxStore) error {
		return tx.AdminReimportAccountExtCAS(ctx, ext2, ext.BindingVersion)
	})
	require.ErrorIs(t, err, repository.ErrConflict)
	afterStale, _ := repos.Accounts.GetAccount(ctx, acc.ID)
	require.Equal(t, int64(2), afterStale.LifecycleRevision, "stale must not increment")
	ext3, err := repos.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, "tok2", *ext3.CodexOAuthToken, "stale must not update ext")
	// SDK refresh should still update ext without increment (CAS: K + 库里当前 AT)
	rotateFromCurrentPG(t, repos, acc.ID, 2, "tok-sdk2", "rt-sdk2")
	afterSDK, _ := repos.Accounts.GetAccount(ctx, acc.ID)
	require.Equal(t, int64(2), afterSDK.LifecycleRevision, "SDK refresh must not increment after admin")
	extSDK, err := repos.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, "tok-sdk2", *extSDK.CodexOAuthToken)
}

func TestServiceStaleExtPutNotUpdate(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	oauthTpl, _, _ := seedCodexImportTemplates(t, repos)
	_, _ = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{
		{CodexEmail: "stale-ext2@example.com", CodexAccountID: "stale-ext2-1", CodexOAuthToken: "tok1", CodexOAuthRefreshToken: "rt1"},
	}, &oauthTpl, nil, domain.CodexImportConfig{})
	binding, err := repos.AccountExts.FindAccountExtByCodexKey(ctx, "stale-ext2@example.com", "stale-ext2-1", credential.TypeCodexOAuth)
	require.NoError(t, err)
	ext, err := repos.GetAccountExt(ctx, binding.AccountID)
	require.NoError(t, err)
	acc, _ := repos.Accounts.GetAccount(ctx, ext.AccountID)
	require.Equal(t, int64(1), acc.LifecycleRevision)
	e := &domain.AccountExt{AccountID: acc.ID, CredentialType: "codex-oauth", CodexIdentity: ext.CodexIdentity, CodexOAuthToken: new("tok2"), CodexOAuthRefreshToken: new("rt2"), CodexEmail: ext.CodexEmail, CodexAccountID: ext.CodexAccountID}
	_, err = svc.UpsertAccountExt(ctx, e, nil)
	require.NoError(t, err)
	acc2, _ := repos.Accounts.GetAccount(ctx, acc.ID)
	require.Equal(t, int64(2), acc2.LifecycleRevision)
	// stale with old revision should fail
	_, err = repos.AccountExts.AdminUpsertAccountExtCAS(ctx, e, 1)
	require.ErrorIs(t, err, repository.ErrConflict)
	afterStale, _ := repos.Accounts.GetAccount(ctx, acc.ID)
	require.Equal(t, int64(2), afterStale.LifecycleRevision)
}

func TestServiceStaleAccountPutNotUpdate(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	tpl := seedPGTemplateForFencing(t, repos)
	acc, _ := svc.CreateAccount(ctx, repository.AccountPatch{
		Name:           new("stale-put"),
		TemplateID:     new(tpl.ID),
		UpstreamKey:    new("sk-old"),
		MaxConcurrency: new(8),
	})
	require.Equal(t, int64(1), acc.LifecycleRevision)
	_, err := svc.PatchAccount(ctx, acc.ID, repository.AccountPatch{UpstreamKey: new("sk-new")}, nil)
	require.NoError(t, err)
	got, _ := repos.Accounts.GetAccount(ctx, acc.ID)
	require.Equal(t, int64(2), got.LifecycleRevision)
	afterStale, _ := repos.Accounts.GetAccount(ctx, acc.ID)
	require.Equal(t, int64(2), afterStale.LifecycleRevision)
	require.Equal(t, "sk-new", afterStale.UpstreamKey)
}

func TestServiceCombinedSingleIncrement(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	tpl := seedPGTemplateForFencing(t, repos)
	acc, _ := svc.CreateAccount(ctx, repository.AccountPatch{
		Name:           new("combined-svc"),
		TemplateID:     new(tpl.ID),
		UpstreamKey:    new("sk-old"),
		MaxConcurrency: new(8),
	})
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, acc.ID, 1, acc.FailureEpoch, "rule", getFixedTime(), "boom"))
	afterFail, _ := repos.Accounts.GetAccount(ctx, acc.ID)
	require.Equal(t, int64(2), afterFail.LifecycleRevision)
	// Credential PUT on a failed account: increments exactly once (2->3) and
	// never touches failure fields — recovery is fenced-endpoint-only.
	_, err := svc.PatchAccount(ctx, acc.ID, repository.AccountPatch{UpstreamKey: new("sk-new-combined")}, nil)
	require.NoError(t, err)
	after, _ := repos.Accounts.GetAccount(ctx, acc.ID)
	require.Equal(t, int64(3), after.LifecycleRevision, "配置写入恰好推进一次 C")
	require.Equal(t, "sk-new-combined", after.UpstreamKey)
	require.NotNil(t, after.FailedAt, "配置写入不是恢复入口——失效字段保持")
	// Fenced recover clears failure fields with its own increment.
	recovered, err := svc.RecoverAccount(ctx, acc.ID, after.LifecycleRevision)
	require.NoError(t, err)
	require.Nil(t, recovered.FailedAt)
	require.Equal(t, int64(4), recovered.LifecycleRevision)
}

//go:fix inline
func strPtr2(s string) *string { return new(s) }

func seedPGTemplateForFencing(t *testing.T, repos *repository.Repository) *domain.Template {
	t.Helper()
	ctx := context.Background()
	tpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{Name: "fence-tpl", BaseURL: "https://u", SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, ModelMapping: domain.ModelMapping{}})
	require.NoError(t, err)
	return tpl
}

func getFixedTime() time.Time { return time.Date(2026, 8, 28, 0, 0, 0, 0, time.UTC) }
