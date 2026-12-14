// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// TestSelectSIWCAccount 钉住 siwc 账号进入真实选号路径：生产形态（模板
// base_url 为空）的 siwc 账号必须可产出候选指纹并被 Select 选中；同组
// codex-oauth 对照账号不受影响（仍可选中）。
func TestSelectSIWCAccount(t *testing.T) {
	siwcTpl := &domain.Template{
		ID:               20,
		Name:             "siwc",
		BaseURL:          "",
		CredentialType:   credential.TypeSIWC,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		Models:           []string{"gpt-5"},
	}
	siwcAcc := acc(1, siwcTpl, 4)
	siwcAcc.Ext = &domain.AccountExt{
		AccountID:      1,
		CredentialType: credential.TypeSIWC,
		CodexAccountID: new("ca-siwc"),
		CodexIdentity:  &domain.CodexIdentity{InstallationID: "inst-siwc"},
	}

	oauthTpl := &domain.Template{
		ID:               21,
		Name:             "oauth",
		BaseURL:          "",
		CredentialType:   credential.TypeCodexOAuth,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		Models:           []string{"gpt-4o"},
	}
	oauthAcc := acc(2, oauthTpl, 4)
	oauthAcc.Ext = &domain.AccountExt{
		AccountID:      2,
		CredentialType: credential.TypeCodexOAuth,
		CodexAccountID: new("ca-oauth"),
		CodexIdentity:  &domain.CodexIdentity{InstallationID: "inst-oauth"},
	}

	s := newTestScheduler(t, []*domain.Account{siwcAcc, oauthAcc})

	fp, err := candidateFingerprint(siwcAcc)
	require.NoError(t, err, "siwc account with empty base_url must yield a candidate fingerprint")
	require.NotEmpty(t, fp, "siwc candidate fingerprint must be non-empty")

	// siwc 路由：只有 siwc 模板声明了 gpt-5，选中 siwc 账号，且指纹沿线上传。
	sel, err := s.Select(10, domain.FormatOpenAIResponses, "gpt-5")
	require.NoError(t, err, "siwc account must be selectable")
	require.Equal(t, int64(1), sel.AccountID, "must select the siwc account")
	require.Equal(t, credential.TypeSIWC, sel.CredentialType)
	require.Equal(t, fp, sel.CandidateFingerprint, "selection must carry the siwc candidate fingerprint")
	sel.Handle.Release()

	// 同组 codex-oauth 对照账号仍可选中（豁免按通道统一，不影响既有类型）。
	control, err := s.Select(10, domain.FormatOpenAIResponses, "gpt-4o")
	require.NoError(t, err, "codex-oauth control account must remain selectable")
	require.Equal(t, int64(2), control.AccountID, "must select the codex-oauth control account")
	require.Equal(t, credential.TypeCodexOAuth, control.CredentialType)
	control.Handle.Release()
}
