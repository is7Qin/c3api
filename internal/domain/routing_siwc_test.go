// SPDX-License-Identifier: AGPL-3.0-or-later
package domain

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
)

// siwc 空 base_url 固定向量：钉死 siwc 分支（"siwc-stable-v1"）与身份字段布局。
const siwcEmptyBaseURLFP = "ff5c11aee115402921d50e72d09937536b392cf6b9f2d794627afcdadf0a2a89"

// TestCandidateFingerprintSIWC 钉住 siwc 候选指纹的可达性与身份语义：
// ① siwc + 空 base_url ⇒ 无错、指纹非零；② siwc + 非空 base_url ⇒ 无错；
// ③ UpstreamKey / PATKey 变化 ⇒ 指纹不变（旋转凭据不进身份）；
// ④ Account 层：CodexAccountID / InstallationID 变化 ⇒ 指纹变化；
// ⑤ Account 层：两个 accountID 不同的 siwc 账号 ⇒ 指纹不同；
// ⑥ siwc 固定向量；⑦ codex-oauth / codex-pat 空 base_url 固定向量逐字节不变；
// ⑧ 静态通道空 base_url 仍报错。
func TestCandidateFingerprintSIWC(t *testing.T) {
	// ① siwc + 空 base_url。
	fp, err := CandidateFingerprint(CandidateKey{
		AccountID:      1,
		TemplateID:     10,
		CredType:       credential.TypeSIWC,
		CodexAccountID: "acc-123",
		InstallationID: "install-1",
	})
	require.NoError(t, err, "siwc with empty base_url must fingerprint")
	require.NotEqual(t, CandidateFingerprintVal{}, fp, "siwc fingerprint must be non-zero")

	// ② siwc + 非空 base_url（domain totality：非生产形态仍须可算）。
	fpWithBase, err := CandidateFingerprint(CandidateKey{
		AccountID:        1,
		TemplateID:       10,
		CredType:         credential.TypeSIWC,
		EffectiveBaseURL: "https://api.openai.com",
		CodexAccountID:   "acc-123",
		InstallationID:   "install-1",
	})
	require.NoError(t, err, "siwc with non-empty base_url must fingerprint")
	require.NotEqual(t, CandidateFingerprintVal{}, fpWithBase, "siwc fingerprint with base_url must be non-zero")
	require.NotEqual(t, fp, fpWithBase, "base_url presence must change siwc fingerprint")

	// ③ 旋转凭据（UpstreamKey / PATKey）不进身份。
	rotated := CandidateKey{
		AccountID:      1,
		TemplateID:     10,
		CredType:       credential.TypeSIWC,
		UpstreamKey:    "sk-rotated",
		PATKey:         "pat-rotated",
		CodexAccountID: "acc-123",
		InstallationID: "install-1",
	}
	fpRotated, err := CandidateFingerprint(rotated)
	require.NoError(t, err)
	require.Equal(t, fp, fpRotated, "UpstreamKey/PATKey must not change siwc fingerprint")

	// ④⑤ Account 层断言。
	newAccount := func(id int64, codexAccountID, installationID string) *Account {
		return &Account{
			ID:                id,
			TemplateID:        10,
			Enabled:           true,
			LifecycleRevision: 1,
			IdentityRevision:  1,
			FailureEpoch:      1,
			MaxConcurrency:    4,
			Template: &Template{
				ID:               10,
				BaseURL:          "",
				CredentialType:   credential.TypeSIWC,
				SupportedFormats: []RequestFormat{FormatOpenAIResponses},
				Models:           []string{"gpt-5"},
			},
			Ext: &AccountExt{
				AccountID:      id,
				CredentialType: credential.TypeSIWC,
				CodexAccountID: new(codexAccountID),
				CodexIdentity:  &CodexIdentity{InstallationID: installationID},
			},
		}
	}
	accBase := newAccount(1, "acc-123", "install-1")
	accFP, err := AccountCandidateFingerprint(accBase)
	require.NoError(t, err, "siwc account must fingerprint")
	require.NotEqual(t, CandidateFingerprintVal{}, accFP, "siwc account fingerprint must be non-zero")

	accCodexAccountIDChanged := newAccount(1, "acc-other", "install-1")
	fpChanged, err := AccountCandidateFingerprint(accCodexAccountIDChanged)
	require.NoError(t, err)
	require.NotEqual(t, accFP, fpChanged, "CodexAccountID must change siwc fingerprint")

	accInstallationIDChanged := newAccount(1, "acc-123", "install-2")
	fpChanged, err = AccountCandidateFingerprint(accInstallationIDChanged)
	require.NoError(t, err)
	require.NotEqual(t, accFP, fpChanged, "InstallationID must change siwc fingerprint")

	accOther := newAccount(2, "acc-123", "install-1")
	fpOther, err := AccountCandidateFingerprint(accOther)
	require.NoError(t, err)
	require.NotEqual(t, accFP, fpOther, "distinct account ids must yield distinct siwc fingerprints")

	// ⑥ 固定向量（Account 层与 CandidateKey 层同值：siwc 不带静态键）。
	require.Equal(t, siwcEmptyBaseURLFP, CandidateFPHex(fp), "siwc fixed vector must not change")
	require.Equal(t, siwcEmptyBaseURLFP, CandidateFPHex(accFP), "siwc account fingerprint must equal the fixed vector")

	// ⑦ codex-oauth / codex-pat 空 base_url 固定向量逐字节不变。
	fpPAT, err := CandidateFingerprint(CandidateKey{
		AccountID:  1,
		TemplateID: 10,
		CredType:   credential.TypeCodexPAT,
		PATKey:     "pat_abc",
	})
	require.NoError(t, err)
	require.Equal(t, codexPATEmptyBaseURLFP, CandidateFPHex(fpPAT), "codex-pat empty base_url fixed vector must not change")
	fpOAuth, err := CandidateFingerprint(CandidateKey{
		AccountID:      1,
		TemplateID:     10,
		CredType:       credential.TypeCodexOAuth,
		CodexEmail:     "user@example.com",
		CodexAccountID: "acc-123",
		InstallationID: "i",
	})
	require.NoError(t, err)
	require.Equal(t, codexOAuthEmptyBaseURLFP, CandidateFPHex(fpOAuth), "codex-oauth empty base_url fixed vector must not change")

	// ⑧ 静态通道空 base_url 仍报错。
	_, err = CandidateFingerprint(CandidateKey{
		AccountID:   1,
		TemplateID:  10,
		CredType:    credential.TypeAPIKey,
		UpstreamKey: "sk-abc123",
	})
	require.Error(t, err, "static-channel empty base_url must still be rejected")
	require.ErrorContains(t, err, "effectiveBaseURL must not be empty")
}

// TestCandidateFingerprintEmptyBaseURLByChannel 表驱动钉住空 base_url 豁免按
// 通道统一判定：codex 通道三种类型（oauth / pat / siwc）都放行，静态通道
// （api_key / responses-special / custom）都不放行。
func TestCandidateFingerprintEmptyBaseURLByChannel(t *testing.T) {
	for _, tc := range []struct {
		name      string
		key       CandidateKey
		wantAllow bool
	}{
		{
			name: "codex-oauth",
			key: CandidateKey{
				AccountID: 1, TemplateID: 10, CredType: credential.TypeCodexOAuth,
				CodexEmail: "user@example.com", CodexAccountID: "acc-123", InstallationID: "i",
			},
			wantAllow: true,
		},
		{
			name: "codex-pat",
			key: CandidateKey{
				AccountID: 1, TemplateID: 10, CredType: credential.TypeCodexPAT, PATKey: "pat_abc",
			},
			wantAllow: true,
		},
		{
			name: "siwc",
			key: CandidateKey{
				AccountID: 1, TemplateID: 10, CredType: credential.TypeSIWC,
				CodexAccountID: "acc-123", InstallationID: "install-1",
			},
			wantAllow: true,
		},
		{
			name: "api_key",
			key: CandidateKey{
				AccountID: 1, TemplateID: 10, CredType: credential.TypeAPIKey, UpstreamKey: "sk-abc123",
			},
			wantAllow: false,
		},
		{
			name: "responses-special",
			key: CandidateKey{
				AccountID: 1, TemplateID: 10, CredType: credential.TypeResponsesSpecial, UpstreamKey: "sk-abc123",
			},
			wantAllow: false,
		},
		{
			name: "custom",
			key: CandidateKey{
				AccountID: 1, TemplateID: 10, CredType: credential.TypeCustom, UpstreamKey: "sk-abc123",
			},
			wantAllow: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CandidateFingerprint(tc.key)
			if tc.wantAllow {
				require.NoError(t, err, "codex-channel empty base_url must be accepted")
				return
			}
			require.Error(t, err, "static-channel empty base_url must be rejected")
			require.ErrorContains(t, err, "effectiveBaseURL must not be empty")
		})
	}
}
