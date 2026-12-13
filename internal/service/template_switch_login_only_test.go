// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// —— 模板切换的「登录专属」边界（P6 F4）——
//
// 围栏的**问题**是「这两个模板之间能不能换」，判据因此必须是能力位
// `credential.Type.LoginOnly()`（BPS 与 SIWC 同时成立），而不是 BPS 位。只比 BPS 位
// 会让 `siwc ↔ codex-oauth` / `siwc ↔ codex-pat` 从服务端漏过去：账号行结构与模板
// 矛盾（登录专属模板的凭据材料只由登录流程签发），服务端反而比前端下拉过滤更弱。
//
// 两条写路径必须同一条判据：单条 PATCH（service 的 PatchAccount）与批量
// （repository 的 batch.go）。四条用例按写入面 × 方向拆开——一条用例里的 require
// 失败会终止该用例，合并写法会让后面的方向再也证明不了。
//
// 判据的**形状**是「登录专属 ↔ 非登录专属」，不是「同一种登录流程」：BPS ↔ SIWC
// 两侧都是 loginOnly ⇒ 这条围栏放行（spec F4 定的口径：只读能力位）。互换后的 ext 行
// 形状差异由 repository 的 `assertExtCredentialType`（只比 BPS 位）在读面判成「凭据
// 类型不一致 ⇒ 账号不可用」兜住，不会静默当成可用账号。

// seedLoginOnlyAccount 把一行登录专属账号直接放进 fake store。
//
// 不能走 `seedAccount`：`CreateAccount` 对 `LoginOnly()` 类型一律 400（F18 围栏），
// 登录流程之外没有合法创建路径。生产里这些行由 device login / SIWC 登录的导入核心
// 建出来。
func seedLoginOnlyAccount(store *fakeStore, id int64, name string, tplID int64) *domain.Account {
	acc := &domain.Account{
		ID: id, Name: name, TemplateID: tplID, Enabled: true,
		MaxConcurrency: 1, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1,
	}
	store.accs[id] = acc
	return acc
}

// templateSwitchFixture 单条 PATCH 用例的原料：四种模板 + 一行 oauth 账号 + 一行
// siwc 账号（登录专属账号只能直接进 store，见 seedLoginOnlyAccount）。
type templateSwitchFixture struct {
	svc      *Service
	store    *fakeStore
	oauth    *domain.Template
	pat      *domain.Template
	siwc     *domain.Template
	siwcAlt  *domain.Template
	oauthAcc *domain.Account
	siwcAcc  *domain.Account
}

func newTemplateSwitchFixture(t *testing.T) templateSwitchFixture {
	t.Helper()
	svc, store, _ := newProxyTestService()
	f := templateSwitchFixture{svc: svc, store: store}
	f.oauth = seedExtTemplate(t, svc, "tpl-lo-oauth", credential.TypeCodexOAuth, domain.FormatOpenAIResponses)
	f.pat = seedExtTemplate(t, svc, "tpl-lo-pat", credential.TypeCodexPAT, domain.FormatOpenAIResponses)
	f.siwc = seedExtTemplate(t, svc, "tpl-lo-siwc", credential.TypeSIWC, domain.FormatOpenAIResponses)
	f.siwcAlt = seedExtTemplate(t, svc, "tpl-lo-siwc-2", credential.TypeSIWC, domain.FormatOpenAIResponses)
	f.oauthAcc = seedLoginOnlyAccount(store, 9201, "acc-lo-oauth", f.oauth.ID)
	f.siwcAcc = seedLoginOnlyAccount(store, 9202, "acc-lo-siwc", f.siwc.ID)
	return f
}

// TestTemplateSwitchLoginOnlyPatchRejectsOAuthToSIWC 单条 PATCH 的切入方向：
// codex-oauth 账号切到 siwc 模板必须 400，且拒绝路径不改模板。
func TestTemplateSwitchLoginOnlyPatchRejectsOAuthToSIWC(t *testing.T) {
	f := newTemplateSwitchFixture(t)
	ctx := context.Background()

	_, err := f.svc.PatchAccount(ctx, f.oauthAcc.ID, repository.AccountPatch{TemplateID: &f.siwc.ID}, nil)
	require.ErrorIs(t, err, ErrInvalidInput, "登录专属边界的切入必须 400")
	require.Contains(t, err.Error(), "login-only credential type", "文案要点明判据是登录专属，不是 BPS")

	unchanged, err := f.svc.GetAccount(ctx, f.oauthAcc.ID)
	require.NoError(t, err)
	require.Equal(t, f.oauth.ID, unchanged.TemplateID, "拒绝路径不得改动模板")
}

// TestTemplateSwitchLoginOnlyPatchRejectsSIWCToOAuth 单条 PATCH 的切出方向：
// siwc 账号切到 codex-oauth 模板必须 400。只比 BPS 位的实现会在这里放行。
func TestTemplateSwitchLoginOnlyPatchRejectsSIWCToOAuth(t *testing.T) {
	f := newTemplateSwitchFixture(t)
	ctx := context.Background()

	_, err := f.svc.PatchAccount(ctx, f.siwcAcc.ID, repository.AccountPatch{TemplateID: &f.oauth.ID}, nil)
	require.ErrorIs(t, err, ErrInvalidInput, "登录专属边界的切出必须 400")

	unchanged, err := f.svc.GetAccount(ctx, f.siwcAcc.ID)
	require.NoError(t, err)
	require.Equal(t, f.siwc.ID, unchanged.TemplateID, "拒绝路径不得改动模板")
}

// TestTemplateSwitchLoginOnlyAllowsOAuthPAT 同列组内切换照旧放行（oauth ↔ pat，
// 以及登录专属 → 同类型另一模板）。没有这一侧，「收紧」会退化成「模板切换整体失效」。
func TestTemplateSwitchLoginOnlyAllowsOAuthPAT(t *testing.T) {
	f := newTemplateSwitchFixture(t)
	ctx := context.Background()

	patched, err := f.svc.PatchAccount(ctx, f.oauthAcc.ID, repository.AccountPatch{TemplateID: &f.pat.ID}, nil)
	require.NoError(t, err, "同列组内 oauth → pat 不跨边界")
	require.Equal(t, f.pat.ID, patched.TemplateID)

	patched, err = f.svc.PatchAccount(ctx, f.oauthAcc.ID, repository.AccountPatch{TemplateID: &f.oauth.ID}, nil)
	require.NoError(t, err, "pat → oauth 同样放行")
	require.Equal(t, f.oauth.ID, patched.TemplateID)

	patched, err = f.svc.PatchAccount(ctx, f.siwcAcc.ID, repository.AccountPatch{TemplateID: &f.siwcAlt.ID}, nil)
	require.NoError(t, err, "登录专属 → 同类型另一模板不跨边界")
	require.Equal(t, f.siwcAlt.ID, patched.TemplateID)
}

// newTemplateSwitchPGSvc 真实 PG 上的 service（批量路径必须打到 repository 的判据，
// fake store 的 UpdateAccountsBatch 只镜像组存在性/BaseURL 规则，不复制围栏）。
func newTemplateSwitchPGSvc(t *testing.T) (*Service, *repository.Repository) {
	t.Helper()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithPG(t.Context(), entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	return New(Deps{Store: repos, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes}), repos
}

// TestTemplateSwitchLoginOnlyBatchRejectsBothDirectionsPG 批量面（repository.batch.go
// 的判据）：两个方向都必须被拒绝，且整批不落库。
//
// 分两层断言是刻意的：service 的 `mapRepoErr` 对 `repository.ErrInvalidInput`
// **丢掉详情**只留哨兵（400 不回显内部文案），所以「判据真的在这里」只能在仓储面读
// 全文案；API 面只能断言哨兵 + 行未变。两层缺一层都会让这条围栏变成"看起来过了"。
func TestTemplateSwitchLoginOnlyBatchRejectsBothDirectionsPG(t *testing.T) {
	svc, repos := newTemplateSwitchPGSvc(t)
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
	oauthTpl := mk("tpl-lo-batch-oauth", credential.TypeCodexOAuth)
	patTpl := mk("tpl-lo-batch-pat", credential.TypeCodexPAT)
	siwcTpl := mk("tpl-lo-batch-siwc", credential.TypeSIWC)

	mkAcc := func(name string, tplID int64) *domain.Account {
		acc, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
			Name: name, TemplateID: tplID, Enabled: true, MaxConcurrency: 1,
		})
		require.NoError(t, err)
		return acc
	}
	oauthAcc := mkAcc("acc-lo-batch-oauth", oauthTpl.ID)
	siwcAcc := mkAcc("acc-lo-batch-siwc", siwcTpl.ID)

	// 仓储面（文案可观测）：切入方向。
	_, err := repos.UpdateAccountsBatch(ctx, []int64{oauthAcc.ID}, repository.AccountPatch{TemplateID: &siwcTpl.ID})
	require.ErrorIs(t, err, repository.ErrInvalidInput, "批量切入登录专属边界必须拒绝")
	require.Contains(t, err.Error(), "login-only credential type",
		"仓储面文案要点明判据是登录专属，不是 BPS")

	// 仓储面：切出方向。
	_, err = repos.UpdateAccountsBatch(ctx, []int64{siwcAcc.ID}, repository.AccountPatch{TemplateID: &oauthTpl.ID})
	require.ErrorIs(t, err, repository.ErrInvalidInput, "批量切出登录专属边界必须拒绝")
	require.Contains(t, err.Error(), "login-only credential type")

	// API 面（service → handler）：同一个拒绝必须投影成 400 的固定哨兵。
	_, err = svc.UpdateAccountsBatch(ctx, []int64{oauthAcc.ID}, repository.AccountPatch{TemplateID: &siwcTpl.ID})
	require.ErrorIs(t, err, ErrInvalidInput, "批量切入登录专属边界必须 400")
	_, err = svc.UpdateAccountsBatch(ctx, []int64{siwcAcc.ID}, repository.AccountPatch{TemplateID: &oauthTpl.ID})
	require.ErrorIs(t, err, ErrInvalidInput, "批量切出登录专属边界必须 400")

	// 整批失败不改任何一行（判据在写事务之前逐行判定）。
	stillOAuth, err := repos.GetAccount(ctx, oauthAcc.ID)
	require.NoError(t, err)
	require.Equal(t, oauthTpl.ID, stillOAuth.TemplateID)
	stillSIWC, err := repos.GetAccount(ctx, siwcAcc.ID)
	require.NoError(t, err)
	require.Equal(t, siwcTpl.ID, stillSIWC.TemplateID)

	// 同侧切换在批量面同样放行：oauth → pat、siwc → 另一个 siwc 模板。
	_, err = svc.UpdateAccountsBatch(ctx, []int64{oauthAcc.ID}, repository.AccountPatch{TemplateID: &patTpl.ID})
	require.NoError(t, err, "同列组内批量换模板不跨边界")
	moved, err := repos.GetAccount(ctx, oauthAcc.ID)
	require.NoError(t, err)
	require.Equal(t, patTpl.ID, moved.TemplateID)

	siwcTpl2 := mk("tpl-lo-batch-siwc-2", credential.TypeSIWC)
	_, err = svc.UpdateAccountsBatch(ctx, []int64{siwcAcc.ID}, repository.AccountPatch{TemplateID: &siwcTpl2.ID})
	require.NoError(t, err, "登录专属 → 同类型另一模板不跨边界")
	movedSIWC, err := repos.GetAccount(ctx, siwcAcc.ID)
	require.NoError(t, err)
	require.Equal(t, siwcTpl2.ID, movedSIWC.TemplateID)
}
