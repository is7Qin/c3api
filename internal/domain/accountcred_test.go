// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
)

//go:fix inline
func strP(s string) *string { return new(s) }

// CredentialFromExt 派生单测（§4：AccountExt → AccountCredential 两形态投影）。
func TestCredentialFromExt(t *testing.T) {
	exp := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)

	t.Run("codex-oauth 取 oauth 列组", func(t *testing.T) {
		e := &AccountExt{
			AccountID: 7, CredentialType: credential.TypeCodexOAuth,
			CodexOAuthToken: new("at"), CodexOAuthRefreshToken: new("rt"), CodexOAuthExpiresAt: &exp,
			CodexPATKey: new("patshould-not-leak"), CodexAccountID: new("acc-7"),
		}
		c := CredentialFromExt(e)
		require.Equal(t, int64(7), c.AccountID)
		require.Equal(t, "at", c.OAuthToken)
		require.Equal(t, "rt", c.OAuthRefreshToken)
		require.Equal(t, exp, *c.OAuthExpiresAt)
		require.Empty(t, c.PATKey, "oauth 类型不得投影 pat 列")
		require.Equal(t, "acc-7", c.CodexAccountID, "账号标识两类型共通投影")
	})

	t.Run("codex-pat 取 pat 列组", func(t *testing.T) {
		e := &AccountExt{
			AccountID: 8, CredentialType: credential.TypeCodexPAT,
			CodexPATKey:     new("pk"),
			CodexOAuthToken: new("at-should-not-leak"),
			CodexAccountID:  new("acc-8"),
		}
		c := CredentialFromExt(e)
		require.Equal(t, int64(8), c.AccountID)
		require.Equal(t, "pk", c.PATKey)
		require.Empty(t, c.OAuthToken, "pat 类型不得投影 oauth 列")
		require.Empty(t, c.OAuthRefreshToken)
		require.Nil(t, c.OAuthExpiresAt)
		require.Equal(t, "acc-8", c.CodexAccountID, "账号标识两类型共通投影")
	})

	t.Run("oauth nil 列投影为空值", func(t *testing.T) {
		e := &AccountExt{AccountID: 9, CredentialType: credential.TypeCodexOAuth}
		c := CredentialFromExt(e)
		require.Equal(t, int64(9), c.AccountID)
		require.Empty(t, c.OAuthToken)
		require.Empty(t, c.OAuthRefreshToken)
		require.Nil(t, c.OAuthExpiresAt)
	})

	t.Run("nil ext → 全零值", func(t *testing.T) {
		c := CredentialFromExt(nil)
		require.Zero(t, c)
	})

	t.Run("非 codex 类型 → 全空（调用方按类型分流不触达）", func(t *testing.T) {
		e := &AccountExt{AccountID: 10, CredentialType: credential.TypeResponsesSpecial}
		c := CredentialFromExt(e)
		require.Equal(t, int64(10), c.AccountID)
		require.Empty(t, c.OAuthToken)
		require.Empty(t, c.PATKey)
	})
}

// TestCredentialFromExtSIWC 是 A11b 的 domain 半边（`-run TestCredentialFromExtSIWC`）。
func TestCredentialFromExtSIWC(t *testing.T) {
	// A11b：SIWC 投影必须同时给出 oauth 三列与 `siwc` 子树解码结果——缺这一支时
	// sdkbridge 的 buildAuth 会拿不到被拒死的 client_id/device_id，账号在数据面恒定
	// 失败（`TestCodexSIWCIncompleteCredentialFails` 是那条反例）。
	//
	// 独立成一个顶层用例（而不是 TestCredentialFromExt 的子用例）是为了让
	// `-run TestCredentialFromExtSIWC` 这条验收门禁真的能命中它。
	exp := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)

	t.Run("siwc 取 oauth 列组 + siwc 子树", func(t *testing.T) {
		e := &AccountExt{
			AccountID: 11, CredentialType: credential.TypeSIWC,
			CodexOAuthToken: new("siwc-at"), CodexOAuthRefreshToken: new("siwc-rt"),
			CodexOAuthExpiresAt: &exp, CodexAccountID: new("sub-11"),
			CodexIdentity: &CodexIdentity{InstallationID: "install-11"},
			SIWCProfile: []byte(`{"client_id":"oaiapp_x","device_id":"dev-x","scope":"openid",` +
				`"redirect_uri":"http://127.0.0.1:1455/auth/callback","id_token":"idt",` +
				`"subject":"sub-11","email":"u@example.com","earliest_refresh_at":"2026-08-13T11:00:00Z"}`),
		}
		c := CredentialFromExt(e)
		require.Equal(t, credential.TypeSIWC, c.CredentialType)
		require.Equal(t, "siwc-at", c.OAuthToken)
		require.Equal(t, "siwc-rt", c.OAuthRefreshToken)
		require.Equal(t, exp, *c.OAuthExpiresAt)
		require.Empty(t, c.PATKey, "siwc 不得投影 pat 列")
		require.Equal(t, "sub-11", c.CodexAccountID, "siwc 的账号标识 = id_token sub")
		require.Equal(t, "install-11", c.InstallationID, "codex 通道共用安装位（请求从不发送）")
		require.NotNil(t, c.SIWC, "siwc 子树必须解码进 AccountCredential.SIWC")
		require.Equal(t, "oaiapp_x", c.SIWC.ClientID)
		require.Equal(t, "dev-x", c.SIWC.DeviceID)
		require.Equal(t, "http://127.0.0.1:1455/auth/callback", c.SIWC.RedirectURI)
		require.Equal(t, "sub-11", c.SIWC.Subject)
		require.Equal(t, "u@example.com", c.SIWC.Email)
		require.Equal(t, time.Date(2026, 8, 13, 11, 0, 0, 0, time.UTC), c.SIWC.EarliestRefreshAt)
	})

	t.Run("siwc 空子树投影为 nil", func(t *testing.T) {
		e := &AccountExt{
			AccountID: 12, CredentialType: credential.TypeSIWC,
			CodexOAuthToken: new("siwc-at"), CodexOAuthRefreshToken: new("siwc-rt"),
		}
		c := CredentialFromExt(e)
		require.Nil(t, c.SIWC, "没有登录材料 ⇒ SIWC 为 nil（由消费方报凭据不完整）")
	})
}
