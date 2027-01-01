// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// —— SIWC 登录落库（spec §8 A12b，真实 PG）——
//
// fake store 能测清「写什么」，但测不了 repository 的**合并语义**：`siwc` 子树写进
// `codex_identity` 信封、重登（`CodexIdentity == nil`）时 `mergeIdentityForWrite`
// 对 SIWC 豁免 ⇒ 安装位不被清掉。这两条正是「client_id 与新 RT 同源替换」的另一半，
// 只能在真库上验。

// newSIWCLoginPG 测试私有 clone + siwc 模板 + 脚本化协议面（复用 fake provider）。
func newSIWCLoginPG(t *testing.T) (*Service, *repository.Repository, *fakeSIWCProvider, int64) {
	t.Helper()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithPG(t.Context(), entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	ctx := context.Background()
	tpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "siwc-tpl", CredentialType: credential.TypeSIWC,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	provider := &fakeSIWCProvider{pending: domain.SIWCPending{
		State: "state-1", Nonce: "nonce-1", Verifier: "verifier-1", DeviceID: "device-1",
		RedirectURI: "http://127.0.0.1:1455/auth/callback", AgentName: "c3api",
	}}
	svc := New(Deps{Store: repos, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes, SIWCLogin: provider})
	return svc, repos, provider, tpl.ID
}

// TestSIWCLoginPgReloginKeepsInstallation 同键二次登录 = updated：oauth 三列整体
// 替换、`siwc.client_id` 同源替换、pat 列恒空、安装位不变。
func TestSIWCLoginPgReloginKeepsInstallation(t *testing.T) {
	svc, repos, provider, tplID := newSIWCLoginPG(t)
	ctx := context.Background()
	cb := "http://127.0.0.1:1455/auth/callback?code=c&state=state-1"

	first := siwcCred("siwc-pg@example.com", "sub-pg", "oaiapp_first")
	provider.status, provider.cred = domain.SIWCLoginAuthorized, &first
	res, err := svc.CompleteSIWCLogin(ctx, provider.pending, cb, tplID, nil, nil)
	require.NoError(t, err)
	require.True(t, res.Imported, "首次登录 = 新建")
	accountID := res.AccountID

	binding, err := repos.AccountExts.FindAccountExtByCodexKey(ctx, "siwc-pg@example.com", "sub-pg", credential.TypeSIWC)
	require.NoError(t, err)
	ext, err := repos.GetAccountExt(ctx, binding.AccountID)
	require.NoError(t, err)
	require.Equal(t, accountID, ext.AccountID)
	require.Equal(t, credential.TypeSIWC, ext.CredentialType)
	require.Equal(t, "at-oaiapp_first", *ext.CodexOAuthToken)
	require.Equal(t, "rt-oaiapp_first", *ext.CodexOAuthRefreshToken)
	require.Nil(t, ext.CodexPATKey, "SIWC 行不得有 codex_pat_key")
	require.NotNil(t, ext.CodexIdentity)
	installation := ext.CodexIdentity.InstallationID
	require.NotEmpty(t, installation, "安装位是 codex 通道域不变量")

	var firstSub map[string]any
	require.NoError(t, json.Unmarshal(ext.SIWCProfile, &firstSub))
	require.Equal(t, "oaiapp_first", firstSub["client_id"])
	require.Equal(t, "device-1", firstSub["device_id"])
	require.Equal(t, "http://127.0.0.1:1455/auth/callback", firstSub["redirect_uri"])
	require.Equal(t, "sub-pg", firstSub["subject"])
	require.Equal(t, "siwc-pg@example.com", firstSub["email"])
	require.Equal(t, "id-token-1", firstSub["id_token"])
	require.Equal(t, "openid chatgpt.tokens.use.direct", firstSub["scope"])
	require.Contains(t, firstSub, "earliest_refresh_at")
	// at/rt/expiry 的真值是 oauth 三列，不进子树（两处都是真值 = 迟早分叉）。
	require.NotContains(t, firstSub, "access_token")
	require.NotContains(t, firstSub, "refresh_token")
	require.NotContains(t, firstSub, "expires_at")

	// 第二轮：同账号再登录，回调签发新 client_id + 新 RT（同一幂等键）。
	second := siwcCred("siwc-pg@example.com", "sub-pg", "oaiapp_second")
	second.ExpiresAt = first.ExpiresAt.Add(time.Hour)
	provider.cred = &second
	res2, err := svc.CompleteSIWCLogin(ctx, provider.pending, cb, tplID, nil, nil)
	require.NoError(t, err)
	require.False(t, res2.Imported, "同键二次登录是 updated，不是 409，也不是新建")
	require.Equal(t, accountID, res2.AccountID)

	updated, err := repos.AccountExts.GetAccountExt(ctx, accountID)
	require.NoError(t, err)
	require.Equal(t, "at-oaiapp_second", *updated.CodexOAuthToken)
	require.Equal(t, "rt-oaiapp_second", *updated.CodexOAuthRefreshToken, "新 RT 落库")
	require.WithinDuration(t, second.ExpiresAt, *updated.CodexOAuthExpiresAt, 0)
	require.Nil(t, updated.CodexPATKey, "重登后 pat 列仍为空")
	require.Equal(t, installation, updated.CodexIdentity.InstallationID,
		"重登（CodexIdentity=nil）不得清掉安装位")

	var secondSub map[string]any
	require.NoError(t, json.Unmarshal(updated.SIWCProfile, &secondSub))
	require.Equal(t, "oaiapp_second", secondSub["client_id"],
		"client_id 必须与新 RT 同源替换（旧 client_id + 新 RT 刷新 = invalid_grant）")
	require.Equal(t, "device-1", secondSub["device_id"], "同一设备位，重登不换")

	// 数据面前提：一次解码得到的材料必须是「新 client_id + 新 RT」这套完整组合。
	cred := domain.CredentialFromExt(updated)
	require.NotNil(t, cred.SIWC)
	require.Equal(t, "oaiapp_second", cred.SIWC.ClientID)
	require.Equal(t, "rt-oaiapp_second", cred.OAuthRefreshToken, "RT 的真值在 oauth 列（子树不复制）")
	require.Equal(t, "at-oaiapp_second", cred.OAuthToken)
	require.Equal(t, "sub-pg", cred.SIWC.Subject)

	// 账号行只建了一行，且分组/并发落在创建缺省上（重登不改账号配置）。
	accs, total, err := repos.Accounts.ListAccounts(ctx, repository.ListQuery{})
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, accs, 1)
	require.Equal(t, "siwc-pg@example.com", accs[0].Name)
}
