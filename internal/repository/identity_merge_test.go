package repository

import (
	"encoding/json"
	"testing"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/stretchr/testify/require"
)

func TestIdentityWritersPreserveProviderAndUnknownKeys(t *testing.T) {
	cur := &ent.AccountExt{CodexIdentity: &domain.IdentityEnvelope{
		"installation_id": json.RawMessage(`"old-installation"`),
		"bps":             json.RawMessage(`{"profile_id":"old-profile","unknown_profile":true}`),
		"future":          json.RawMessage(`{"keep": [1, 2]}`),
	}}
	codex := &domain.AccountExt{
		CredentialType: credential.TypeCodexOAuth,
		CodexIdentity:  &domain.CodexIdentity{InstallationID: "new-installation"},
	}
	merged, err := mergeIdentityForWrite(cur, codex)
	require.NoError(t, err)
	require.JSONEq(t, `{"installation_id":"new-installation","bps":{"profile_id":"old-profile","unknown_profile":true},"future":{"keep":[1,2]}}`, string(mustCanonicalIdentity(t, merged)))

	at, rt, upstream := "new-at", "new-rt", "chatgpt-account"
	bps := &domain.AccountExt{
		CredentialType:         credential.TypeBPS,
		CodexOAuthToken:        &at,
		CodexOAuthRefreshToken: &rt,
		CodexAccountID:         &upstream,
		BPSProfile:             json.RawMessage(` { "profile_id": "new-profile", "extra": "preserve" } `),
	}
	merged, err = mergeIdentityForWrite(cur, bps)
	require.NoError(t, err)
	require.JSONEq(t, `{"installation_id":"old-installation","bps":{"profile_id":"new-profile","extra":"preserve"},"future":{"keep":[1,2]}}`, string(mustCanonicalIdentity(t, merged)))
}

// TestMergeIdentityForWriteSIWCKeepsInstallationAndSubtree 是 SIWC 豁免的**回归锚点**
// （spec §4.3 第 4 步 + 评审坑 #2）：重登既有 SIWC 账号时调用方可能传 nil
// CodexIdentity（登录材料来自 siwc 子树），而 installation_id 是码通道的域不变量
// ——mergeIdentityForWrite 必须独立应用四步、且对 SIWC 豁免删除分支，否则一次重登
// 就静默删掉安装位（validateAccountExtTemplate 不会拦）。
func TestMergeIdentityForWriteSIWCKeepsInstallationAndSubtree(t *testing.T) {
	cur := &ent.AccountExt{CodexIdentity: &domain.IdentityEnvelope{
		"installation_id": json.RawMessage(`"install-keep"`),
		"bps":             json.RawMessage(`{"profile_id":"old-profile"}`),
		"future":          json.RawMessage(`{"keep":true}`),
	}}
	next := &domain.AccountExt{
		CredentialType: credential.TypeSIWC,
		SIWCProfile: json.RawMessage(`{"client_id":"oaiapp_new","device_id":"dev-new",` +
			`"scope":"openid","redirect_uri":"http://127.0.0.1:1455/auth/callback","subject":"sub-1"}`),
		// 重登路径不携带安装位 ⇒ nil。
	}
	merged, err := mergeIdentityForWrite(cur, next)
	require.NoError(t, err)
	require.NotNil(t, merged)
	require.JSONEq(t, `{"installation_id":"install-keep",`+
		`"bps":{"profile_id":"old-profile"},"future":{"keep":true},`+
		`"siwc":{"client_id":"oaiapp_new","device_id":"dev-new","scope":"openid",`+
		`"redirect_uri":"http://127.0.0.1:1455/auth/callback","subject":"sub-1"}}`,
		string(mustCanonicalIdentity(t, merged)),
		"SIWC 写入必须：合并 siwc 子树 + 保留 installation_id/bps/未知键")

	// 非 SIWC/BPS 类型仍然保持既有 nil-CodexIdentity 清空契约（反向对照：豁免不是
	// 全局放宽）。
	codexNoIdentity := &domain.AccountExt{CredentialType: credential.TypeCodexPAT}
	cleared, err := mergeIdentityForWrite(cur, codexNoIdentity)
	require.NoError(t, err)
	require.NotNil(t, cleared)
	require.JSONEq(t, `{"bps":{"profile_id":"old-profile"},"future":{"keep":true}}`,
		string(mustCanonicalIdentity(t, cleared)),
		"codex-pat 的 nil CodexIdentity 仍清 installation_id（既有语义）")
}

// TestMergeIdentityForWriteSIWCNilProfileRetainsSubtree：nil SIWCProfile = 保留存量
// 子树（spec §4.3"nil 写 = 保留"），且不动 installation_id。
func TestMergeIdentityForWriteSIWCNilProfileRetainsSubtree(t *testing.T) {
	cur := &ent.AccountExt{CodexIdentity: &domain.IdentityEnvelope{
		"installation_id": json.RawMessage(`"install-keep"`),
		"siwc":            json.RawMessage(`{"client_id":"oaiapp_old","device_id":"dev-old"}`),
	}}
	merged, err := mergeIdentityForWrite(cur, &domain.AccountExt{CredentialType: credential.TypeSIWC})
	require.NoError(t, err)
	require.NotNil(t, merged)
	require.JSONEq(t, `{"installation_id":"install-keep","siwc":{"client_id":"oaiapp_old","device_id":"dev-old"}}`,
		string(mustCanonicalIdentity(t, merged)))
}

// TestMergeIdentityForWriteSIWCRejectsNonObjectProfile：siwc 子树必须是 JSON 对象，
// 非对象值以 ErrInvalidInput 拒绝（与 BPS profile 同一条纪律），不得静默写进 envelope。
func TestMergeIdentityForWriteSIWCRejectsNonObjectProfile(t *testing.T) {
	_, err := mergeIdentityForWrite(nil, &domain.AccountExt{
		CredentialType: credential.TypeSIWC,
		SIWCProfile:    json.RawMessage(`[]`),
	})
	require.ErrorIs(t, err, ErrInvalidInput)
}

func TestMalformedBPSIdentityProjectionFailsClosed(t *testing.T) {
	at, rt, upstream := "at", "rt", "account"
	ext := &domain.AccountExt{AccountID: 7, CredentialType: credential.TypeBPS, CodexOAuthToken: &at, CodexOAuthRefreshToken: &rt, CodexAccountID: &upstream}
	err := projectAccountIdentity(ext, &domain.IdentityEnvelope{"bps": json.RawMessage(`[]`)}, credential.TypeBPS)
	require.ErrorIs(t, err, errInvalidBPSAccountExt)
}

func TestBPSIdentityWriteRequiresCompleteStructuralProjection(t *testing.T) {
	at, rt, upstream := "at", "rt", "account"
	_, err := mergeIdentityForWrite(nil, &domain.AccountExt{
		CredentialType:         credential.TypeBPS,
		CodexOAuthToken:        &at,
		CodexOAuthRefreshToken: &rt,
		CodexAccountID:         &upstream,
	})
	require.ErrorIs(t, err, ErrInvalidInput)
}

func TestIdentityEnvelopeSemanticChangeIgnoresJSONFormatting(t *testing.T) {
	cur := &ent.AccountExt{CodexIdentity: &domain.IdentityEnvelope{
		"bps": json.RawMessage(`{"a":1,"b":[true]}`),
	}}
	next := &domain.IdentityEnvelope{
		"bps": json.RawMessage(` { "b": [ true ], "a": 1 } `),
	}
	changed, err := identityEnvelopeChanged(cur, next)
	require.NoError(t, err)
	require.False(t, changed)
}

func mustCanonicalIdentity(t *testing.T, env *domain.IdentityEnvelope) []byte {
	t.Helper()
	raw, err := env.CanonicalJSON()
	require.NoError(t, err)
	return raw
}
