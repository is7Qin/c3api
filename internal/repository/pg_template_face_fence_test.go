// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// —— 模板改型围栏（P6b）——
//
// 模板下面所有账号的 ext 行都归属于模板的**上游面**：读面按模板类型投影身份（见
// mapping.go 的 `projectExtIdentity`），而凭据列布局由 ext 行自己的类型决定。于是
// 把模板从一个面改到另一个面，会让它下面**全部** ext 行瞬间变成「行与模板不同面」的
// 坏行——这不是一次模板编辑，而是一次数据破损。
//
// 判据与「账号换模板」「ext 行 vs 模板」**同一条轴**（`SameUpstreamFace`）：
//   - 只比 BPS 位（P6b 之前）会放行 `codex-oauth → siwc`——同通道跨面，正是 P6 的
//     F4 缺口 1；
//   - 比 LoginOnly 位会放行 `bps ↔ siwc`——两者都登录专属，却分属两个面。
//
// 同面改型照旧放行（`codex-oauth ↔ codex-pat`：列布局由行类型决定，行为等价）。
func TestTemplateSwitchUpstreamFaceUpdatePG(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()

	mk := func(name string, ct credential.Type) *domain.Template {
		tpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
			Name: name, CredentialType: ct,
			SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
			ModelMapping:     domain.ModelMapping{},
		})
		require.NoError(t, err)
		return tpl
	}

	// —— 拒绝：跨面 ——
	oauthTpl := mk("tpl-face-upd-oauth", credential.TypeCodexOAuth)
	retype := *oauthTpl
	retype.CredentialType = credential.TypeSIWC
	_, err := repos.Templates.UpdateTemplate(ctx, &retype)
	require.ErrorIs(t, err, repository.ErrInvalidInput,
		"codex-oauth → siwc：同通道跨面，只比 BPS 位的实现会放行")
	require.Contains(t, err.Error(), "across upstream faces",
		"文案要点明判据是「跨上游面」并列出四个面，不点名单侧类型")

	// 拒绝路径不得留下半改的行（围栏在 UPDATE 之前，写事务整体回滚）。
	unchanged, err := repos.Templates.GetTemplate(ctx, oauthTpl.ID)
	require.NoError(t, err)
	require.Equal(t, credential.TypeCodexOAuth, unchanged.CredentialType,
		"拒绝路径不得改动模板类型")

	// bps ↔ siwc：两个不同的登录专属面（`LoginOnly()` 位比较在这里会放行）。
	bpsTpl := mk("tpl-face-upd-bps", credential.TypeBPS)
	retype = *bpsTpl
	retype.CredentialType = credential.TypeSIWC
	_, err = repos.Templates.UpdateTemplate(ctx, &retype)
	require.ErrorIs(t, err, repository.ErrInvalidInput,
		"bps → siwc：两个登录专属面，`LoginOnly()` 位比较会放行")

	// siwc → codex-pat：同通道跨面（切出方向）。
	siwcTpl := mk("tpl-face-upd-siwc", credential.TypeSIWC)
	retype = *siwcTpl
	retype.CredentialType = credential.TypeCodexPAT
	_, err = repos.Templates.UpdateTemplate(ctx, &retype)
	require.ErrorIs(t, err, repository.ErrInvalidInput, "siwc → codex-pat：同通道跨面（切出方向）")

	// —— 放行：同面 ——
	// codex-oauth → codex-pat：同 codex 后端面，列布局由 ext 行类型决定，行为等价。
	retype = *oauthTpl
	retype.CredentialType = credential.TypeCodexPAT
	updated, err := repos.Templates.UpdateTemplate(ctx, &retype)
	require.NoError(t, err, "同面改型（oauth → pat）必须放行")
	require.Equal(t, credential.TypeCodexPAT, updated.CredentialType,
		"同面改型必须真的落库")
}
