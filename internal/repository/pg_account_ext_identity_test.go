// SPDX-License-Identifier: AGPL-3.0-or-later
package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/repository/repotest"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// seedCodexAccountWithExt 建一个 codex-oauth 账号 + ext 行（身份面齐备）。
func seedCodexAccountWithExt(t *testing.T, repos *repository.Repository, name string) (*domain.Account, *domain.AccountExt) {
	t.Helper()
	ctx := context.Background()
	tpl := seedPGTemplateOfType(t, repos, "t-ext", credential.TypeCodexOAuth)
	acc, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
		Name: name, TemplateID: tpl.ID, UpstreamKey: "sk-1", MaxConcurrency: 8, Enabled: true,
	})
	require.NoError(t, err)
	ext := &domain.AccountExt{
		AccountID:       acc.ID,
		CredentialType:  "codex-oauth",
		CodexIdentity:   &domain.CodexIdentity{InstallationID: "i1"},
		CodexOAuthToken: new("tok-1"), CodexOAuthRefreshToken: new("rt-1"),
		CodexEmail: new("a@example.com"), CodexAccountID: new("ca-1"),
	}
	_, err = repos.AccountExts.UpsertAccountExt(ctx, ext)
	require.NoError(t, err)
	return acc, ext
}

// TestPGAdminCredentialWriteAdvancesIdentityOnlyOnValueChange 钉住 spec §3.5 的
// ext 写面语义：管理面凭据写入**无条件**推进 C，K 只在凭据面**按值变更**时推进
// （幂等重写不推进）；SDK 自动刷新（WriteOAuthRotationCAS）两个计数器都不动——
// "刷新同一账号的令牌"不是身份写入。
func TestPGAdminCredentialWriteAdvancesIdentityOnlyOnValueChange(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	acc, ext := seedCodexAccountWithExt(t, repos, "ext-identity")

	// 1) SDK 自动刷新：不触 accounts 行 ⇒ C/K 均不动（CAS 谓词 = 库里当前 AT）。
	rotateFromCurrent(t, repos, acc.ID, 1, "tok-sdk", "rt-sdk", nil)
	afterSDK, err := repos.Accounts.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), afterSDK.LifecycleRevision, "SDK refresh must not advance C")
	require.Equal(t, int64(1), afterSDK.IdentityRevision, "SDK refresh must not advance K")

	// 2) 管理面 OAuth 轮转，凭据面**逐值相同**（幂等重写）：只推进 C。
	ext.CodexOAuthToken, ext.CodexOAuthRefreshToken = new("tok-sdk"), new("rt-sdk")
	require.NoError(t, reimportLivePG(t, ctx, repos, ext, 1))
	idem, err := repos.Accounts.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, int64(2), idem.LifecycleRevision, "admin write always advances C")
	require.Equal(t, int64(1), idem.IdentityRevision, "idempotent credential rewrite must not advance K")

	// 3) 管理面 OAuth 轮转，token 真的换了：C 与 K 同时推进。
	ext.CodexOAuthToken, ext.CodexOAuthRefreshToken = new("tok-rotated"), new("rt-rotated")
	require.NoError(t, reimportLivePG(t, ctx, repos, ext, 2))
	rotated, err := repos.Accounts.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, int64(3), rotated.LifecycleRevision)
	require.Equal(t, int64(2), rotated.IdentityRevision, "credential replacement is an identity write")

	// 4) 全量 PUT 逐值相同（幂等）：只推进 C。
	_, err = repos.AccountExts.AdminUpsertAccountExtCAS(ctx, &domain.AccountExt{
		AccountID: acc.ID, CredentialType: "codex-oauth",
		CodexIdentity:   &domain.CodexIdentity{InstallationID: "i1"},
		CodexOAuthToken: new("tok-rotated"), CodexOAuthRefreshToken: new("rt-rotated"),
		CodexEmail: new("a@example.com"), CodexAccountID: new("ca-1"),
	}, 3)
	require.NoError(t, err)
	idemUpsert, err := repos.Accounts.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, int64(4), idemUpsert.LifecycleRevision)
	require.Equal(t, int64(2), idemUpsert.IdentityRevision, "idempotent PUT must not advance K")

	// 5) 全量 PUT 改 installation：C 与 K 同时推进。
	_, err = repos.AccountExts.AdminUpsertAccountExtCAS(ctx, &domain.AccountExt{
		AccountID: acc.ID, CredentialType: "codex-oauth",
		CodexIdentity:   &domain.CodexIdentity{InstallationID: "i2"},
		CodexOAuthToken: new("tok-rotated"), CodexOAuthRefreshToken: new("rt-rotated"),
		CodexEmail: new("a@example.com"), CodexAccountID: new("ca-1"),
	}, 4)
	require.NoError(t, err)
	newIdentity, err := repos.Accounts.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, int64(5), newIdentity.LifecycleRevision)
	require.Equal(t, int64(3), newIdentity.IdentityRevision, "installation change is an identity write")

	// 6) PAT 轮转端点：值变 ⇒ K 推进；值不变 ⇒ 只推进 C。
	pat := seedOwnedAccount(t, repos, acc.TemplateID, 0, "pat-identity")
	seedCodexKeyExtPG(t, repos, pat.ID, "pat@example.com", "pat-key", "pat-0")
	patExt, err := repos.AccountExts.GetAccountExt(ctx, pat.ID)
	require.NoError(t, err)
	patExt.CodexPATKey = new("pat-1")
	require.NoError(t, reimportLivePG(t, ctx, repos, patExt, 1))
	afterPAT, err := repos.Accounts.GetAccount(ctx, pat.ID)
	require.NoError(t, err)
	require.Equal(t, int64(2), afterPAT.LifecycleRevision)
	require.Equal(t, int64(2), afterPAT.IdentityRevision)
	require.NoError(t, reimportLivePG(t, ctx, repos, patExt, 2))
	afterPATSame, err := repos.Accounts.GetAccount(ctx, pat.ID)
	require.NoError(t, err)
	require.Equal(t, int64(3), afterPATSame.LifecycleRevision)
	require.Equal(t, int64(2), afterPATSame.IdentityRevision, "rewriting the same PAT key must not advance K")
	updatedPAT, err := repos.AccountExts.GetAccountExt(ctx, pat.ID)
	require.NoError(t, err)
	require.True(t, updatedPAT.CodexPATKey != nil && *updatedPAT.CodexPATKey == "pat-1")
	require.Nil(t, updatedPAT.CodexOAuthToken)
	require.Equal(t, patExt.CodexIdentity, updatedPAT.CodexIdentity)

	// 7) 只改过期时刻（token/refresh 未变）也是凭据面变更 ⇒ K 推进：过期时刻参与
	//    上游鉴权有效性，不是"无消费者"的展示字段。
	expires := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	ext.CodexOAuthExpiresAt = &expires
	require.NoError(t, reimportLivePG(t, ctx, repos, ext, 5))
	afterExpiry, err := repos.Accounts.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, int64(6), afterExpiry.LifecycleRevision)
	require.Equal(t, int64(4), afterExpiry.IdentityRevision, "expiry change is part of the credential face")
	latest, err := repos.AccountExts.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, "i2", latest.CodexIdentity.InstallationID, "导入不能把安装位改回旧值")
	require.True(t, expires.Equal(*latest.CodexOAuthExpiresAt))
}

// 管理写只改过期时刻。等 PG 确认旧 K 回写已阻塞，再提交管理写，不能用旧语句快照越过新 K。
func TestWriteOAuthRotationCASWaitsForReimportPG(t *testing.T) {
	r, monitor := newPGRepos(t), pgSharedConn(t)
	acc, ext := seedCodexAccountWithExt(t, r, "rotation-order")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	expiry := time.Date(2026, 8, 20, 6, 0, 0, 0, time.UTC)
	ext.CodexOAuthExpiresAt = &expiry
	rotate := func(k int64) error {
		// 这里 AT 不换代（期望值 = 新值 = 夹具里那一版），围栏只由 K 决定——
		// 正是本用例要证明的顺序：写要等管理写提交、再撞新 K。
		return r.AccountExts.WriteOAuthRotationCAS(ctx,
			rotationWrite(acc.ID, k, *ext.CodexOAuthToken, *ext.CodexOAuthToken, *ext.CodexOAuthRefreshToken, nil))
	}
	done := make(chan error, 1)
	seen, err := r.FindAccountExtByCodexKey(ctx, *ext.CodexEmail, *ext.CodexAccountID, ext.CredentialType)
	require.NoError(t, err)
	err = r.WithAccountTx(ctx, func(tx repository.TxStore) error {
		if err := tx.AdminReimportAccountExtCAS(ctx, ext, seen.BindingVersion); err != nil {
			return err
		}
		go func() { done <- rotate(acc.IdentityRevision) }()
		return pgtest.WaitForBlockedWriter(ctx, monitor)
	})
	require.NoError(t, err)
	select {
	case err := <-done:
		require.ErrorIs(t, err, repository.ErrStaleIdentityRevision)
	case <-ctx.Done():
		t.Fatal("rotation did not finish after commit")
	}
	got, err := r.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	require.NotNil(t, got.CodexOAuthExpiresAt)
	require.True(t, got.CodexOAuthExpiresAt.Equal(expiry))
	require.NoError(t, rotate(acc.IdentityRevision+1))
	got, err = r.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	require.Nil(t, got.CodexOAuthExpiresAt)
	after, err := r.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, acc.IdentityRevision+1, after.IdentityRevision)
	require.Equal(t, acc.LifecycleRevision+1, after.LifecycleRevision)
	require.Equal(t, acc.FailureEpoch, after.FailureEpoch)
}

// 重导只按实际能落库的过期时刻推进 K；同一微秒内的不同纳秒、时区不算变化。
func TestPGReimportAccountCASExpiryPrecision(t *testing.T) {
	ctx := t.Context()
	repos := newPGRepos(t)
	acc, ext := seedCodexAccountWithExt(t, repos, "ext-expiry")
	// service/handler 的内存替身必须与真库逐次读回同一时刻和 K。
	accs := map[int64]*domain.Account{acc.ID: new(*acc)}
	exts := map[int64]*domain.AccountExt{acc.ID: new(*ext)}
	base := time.Date(2026, 8, 25, 1, 20, 30, 123456000, time.UTC)
	expires := base.Add(789 * time.Nanosecond)
	for i, tc := range []struct {
		input, stored *time.Time
		delta         int64
	}{
		{&expires, &base, 1},
		{&expires, &base, 0},
		{new(base.Add(time.Nanosecond).In(time.FixedZone("+08", 8*60*60))), &base, 0},
		{new(expires.Add(time.Microsecond)), new(base.Add(time.Microsecond)), 1},
		{nil, nil, 1},
		{nil, nil, 0},
	} {
		ext.CodexOAuthExpiresAt = tc.input
		require.NoError(t, reimportLivePG(t, ctx, repos, ext, acc.LifecycleRevision))
		got, err := repos.AccountExts.GetAccountExt(ctx, acc.ID)
		require.NoError(t, err)
		if tc.stored == nil {
			require.Nil(t, got.CodexOAuthExpiresAt)
		} else {
			require.NotNil(t, got.CodexOAuthExpiresAt)
			require.True(t, tc.stored.Equal(*got.CodexOAuthExpiresAt), "step %d", i)
		}
		after, err := repos.Accounts.GetAccount(ctx, acc.ID)
		require.NoError(t, err)
		require.Equal(t, acc.LifecycleRevision+1, after.LifecycleRevision, "step %d", i)
		require.Equal(t, acc.IdentityRevision+tc.delta, after.IdentityRevision, "step %d", i)
		v := repotest.BindingVersion{BindingID: acc.ID, AccountID: acc.ID, SupplierUserID: acc.SupplierUserID, LifecycleRevision: acc.LifecycleRevision}
		require.NoError(t, repotest.ReimportAccountExtCAS(ctx, accs, exts, ext, v))
		require.Equal(t, after.IdentityRevision, accs[acc.ID].IdentityRevision, "step %d", i)
		stored := exts[acc.ID].CodexOAuthExpiresAt
		if tc.stored == nil {
			require.Nil(t, stored)
		} else {
			require.NotNil(t, stored)
			require.True(t, tc.stored.Equal(*stored), "fixture step %d", i)
		}
		acc = after
	}
}

// TestPGAdminCredentialWriteVoidsOldIdentityVerdict 是上一条的**后果**用例：身份
// 写入推进 K 之后，以旧 K 为前提的失效判决（FailAccountCAS）必须被拒——这正是
// K 推进存在的意义（旧凭据下的判死不能钉住新凭据）。
func TestPGAdminCredentialWriteVoidsOldIdentityVerdict(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	acc, ext := seedCodexAccountWithExt(t, repos, "ext-void")

	ext.CodexOAuthToken, ext.CodexOAuthRefreshToken = new("tok-2"), new("rt-2")
	require.NoError(t, reimportLivePG(t, ctx, repos, ext, 1))
	fresh, err := repos.Accounts.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, int64(2), fresh.IdentityRevision)

	// 旧 K（1）下的判决必须陈旧被拒。
	err = repos.Accounts.FailAccountCAS(ctx, acc.ID, 1, acc.FailureEpoch, "sdk", time.Now(), "old verdict")
	require.ErrorIs(t, err, repository.ErrStaleIdentityRevision, "verdict captured before the credential replacement must be voided")
	// 新 K 下的判决正常落库。
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, acc.ID, 2, acc.FailureEpoch, "sdk", time.Now(), "fresh verdict"))
	after, err := repos.Accounts.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	require.NotNil(t, after.FailedAt)
}
