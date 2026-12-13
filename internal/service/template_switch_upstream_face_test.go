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

// —— 模板切换的「上游面」边界（P6b）——
//
// 围栏的问题是「这两个模板之间能不能换」，判据因此必须是**上游面**的相等
// （`credential.Type.SameUpstreamFace`，全仓唯一的消费形状）。这一条轴同时取代了
// 历史上两次错答，每一格在本文件里都有对应的拒绝/放行用例：
//
//   - 只比 BPS 位（P6-F4 之前）：`siwc ↔ codex-oauth` 与 `siwc ↔ codex-pat` 从服务端
//     漏过去——账号行结构与模板矛盾（登录专属模板的凭据材料只由登录流程签发），
//     服务端反而比前端下拉过滤更弱；
//   - 比 LoginOnly 位（P6-F4）：挡住了上一格，却把 `bps ↔ siwc` 放行——两者都是登录
//     专属，但分属 **BPS 自有端点** 与 **SIWC OpenAI 平台面**，是两个上游面。
//
// 判据的形状是「同面 ⇔ 可换」，不是「同通道」「同登录面」或「同列组」：同通道跨面
// （oauth ↔ siwc）、异通道跨面（bps ↔ siwc）都必须拒绝；同面内
// （oauth ↔ pat、api_key ↔ custom ↔ responses-special）照旧放行。
//
// 两条写路径必须同一条判据：单条 PATCH（service 的 PatchAccount）与批量
// （repository 的 batch.go）。

// seedFaceAccount 把一行账号直接放进 fake store（不经过 CreateAccount）。
//
// 不能走 `seedAccount`：`CreateAccount` 对 `LoginOnly()` 类型一律 400（登录专属类型
// 只能由各自登录流程创建）；而且这里需要精确控制 `upstream_key`（静态面必填、BPS 面
// 必须为空）。生产里这些行由 device login / SIWC 登录的导入核心，或管理面创建建出来。
func seedFaceAccount(store *fakeStore, id int64, name string, tplID int64, key string) *domain.Account {
	acc := &domain.Account{
		ID: id, Name: name, TemplateID: tplID, Enabled: true,
		MaxConcurrency: 1, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1,
		UpstreamKey: key,
	}
	store.accs[id] = acc
	return acc
}

// faceSwitchFixture 单条 PATCH 用例的原料：四个上游面各至少一个模板，加上跨面
// 两侧都需要的账号行。
type faceSwitchFixture struct {
	svc   *Service
	store *fakeStore

	tplAPI     *domain.Template // 静态面
	tplCustom  *domain.Template // 静态面（同面不同型）
	tplOAuth   *domain.Template // codex 后端面
	tplPAT     *domain.Template // codex 后端面（同面不同型）
	tplSIWC    *domain.Template // SIWC 平台面
	tplSIWCAlt *domain.Template // SIWC 平台面（同面同型，另一行）
	tplBPS     *domain.Template // BPS 面

	accAPI   *domain.Account
	accOAuth *domain.Account
	accPAT   *domain.Account
	accSIWC  *domain.Account
	accBPS   *domain.Account
}

func newFaceSwitchFixture(t *testing.T) faceSwitchFixture {
	t.Helper()
	svc, store, _ := newProxyTestService()
	f := faceSwitchFixture{svc: svc, store: store}
	resp := domain.FormatOpenAIResponses
	f.tplAPI = seedExtTemplate(t, svc, "tpl-face-api", credential.TypeAPIKey, domain.FormatOpenAIChat)
	f.tplCustom = seedExtTemplate(t, svc, "tpl-face-custom", credential.TypeCustom, domain.FormatOpenAIChat)
	f.tplOAuth = seedExtTemplate(t, svc, "tpl-face-oauth", credential.TypeCodexOAuth, resp)
	f.tplPAT = seedExtTemplate(t, svc, "tpl-face-pat", credential.TypeCodexPAT, resp)
	f.tplSIWC = seedExtTemplate(t, svc, "tpl-face-siwc", credential.TypeSIWC, resp)
	f.tplSIWCAlt = seedExtTemplate(t, svc, "tpl-face-siwc-2", credential.TypeSIWC, resp)
	f.tplBPS = seedExtTemplate(t, svc, "tpl-face-bps", credential.TypeBPS, resp)

	f.accAPI = seedFaceAccount(store, 9301, "acc-face-api", f.tplAPI.ID, "k-api")
	f.accOAuth = seedFaceAccount(store, 9302, "acc-face-oauth", f.tplOAuth.ID, "")
	f.accPAT = seedFaceAccount(store, 9303, "acc-face-pat", f.tplPAT.ID, "")
	f.accSIWC = seedFaceAccount(store, 9304, "acc-face-siwc", f.tplSIWC.ID, "")
	f.accBPS = seedFaceAccount(store, 9305, "acc-face-bps", f.tplBPS.ID, "")
	return f
}

// TestTemplateSwitchUpstreamFacePatch 单条 PATCH（service.PatchAccount）的围栏：
// 同面放行、跨面 400，且拒绝路径不改模板。
//
// 每个方向一个 subtest（而不是一串 require）：一条断言失败只终止它自己那一格，
// 后面的方向照旧被证明；表里的顺序也是 spec 的放行/拒绝清单顺序。
func TestTemplateSwitchUpstreamFacePatch(t *testing.T) {
	f := newFaceSwitchFixture(t)
	ctx := context.Background()

	// —— 放行：同面（含同面不同类型）——
	allowed := []struct {
		name string
		acc  *domain.Account
		to   *domain.Template
		why  string
	}{
		{"oauth→pat", f.accOAuth, f.tplPAT, "同 codex 后端面（既有行为，`IsBPS()` 位比较时代也放行）"},
		{"pat→oauth", f.accPAT, f.tplOAuth, "同 codex 后端面，反向同样放行"},
		{"oauth→oauth", f.accOAuth, f.tplOAuth, "同一类型自身（no-op 之外的模板切换）"},
		{"api_key→custom", f.accAPI, f.tplCustom, "同静态面（api_key ↔ custom ↔ responses-special）"},
		{"siwc→siwc", f.accSIWC, f.tplSIWCAlt, "同 SIWC 平台面的另一行模板"},
	}
	for _, tc := range allowed {
		t.Run("放行/"+tc.name, func(t *testing.T) {
			patched, err := f.svc.PatchAccount(ctx, tc.acc.ID, repository.AccountPatch{TemplateID: &tc.to.ID}, nil)
			require.NoError(t, err, "%s：%s", tc.name, tc.why)
			require.Equal(t, tc.to.ID, patched.TemplateID, "%s：模板必须真的改过去", tc.name)
		})
	}

	// —— 拒绝：跨面 ——
	rejected := []struct {
		name string
		acc  *domain.Account
		to   *domain.Template
		why  string
	}{
		{"oauth→siwc", f.accOAuth, f.tplSIWC, "同通道跨面：只比 BPS 位会漏掉这一格"},
		{"siwc→oauth", f.accSIWC, f.tplOAuth, "同通道跨面（切出方向）"},
		{"siwc→pat", f.accSIWC, f.tplPAT, "同通道跨面：pat 与 oauth 同属 codex 后端面"},
		{"bps→siwc", f.accBPS, f.tplSIWC, "两个不同的登录专属面：只比 LoginOnly 位会漏掉这一格"},
		{"siwc→bps", f.accSIWC, f.tplBPS, "两个不同的登录专属面（切出方向）"},
		{"api_key→oauth", f.accAPI, f.tplOAuth, "静态面 ↔ codex 后端面"},
	}
	for _, tc := range rejected {
		t.Run("拒绝/"+tc.name, func(t *testing.T) {
			before, err := f.svc.GetAccount(ctx, tc.acc.ID)
			require.NoError(t, err)

			_, err = f.svc.PatchAccount(ctx, tc.acc.ID, repository.AccountPatch{TemplateID: &tc.to.ID}, nil)
			require.ErrorIs(t, err, ErrInvalidInput, "%s：跨上游面必须 400——%s", tc.name, tc.why)
			require.Contains(t, err.Error(), "across upstream faces",
				"%s：文案要点明判据是「跨上游面」并列出四个面，不点名单侧类型", tc.name)

			unchanged, err := f.svc.GetAccount(ctx, tc.acc.ID)
			require.NoError(t, err)
			require.Equal(t, before.TemplateID, unchanged.TemplateID, "%s：拒绝路径不得改动模板", tc.name)
		})
	}
}

// newFaceSwitchPGSvc 真实 PG 上的 service（批量路径必须打到 repository 的判据，
// fake store 的 UpdateAccountsBatch 只镜像组存在性/BaseURL 规则，不复制围栏）。
func newFaceSwitchPGSvc(t *testing.T) (*Service, *repository.Repository) {
	t.Helper()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithPG(t.Context(), entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	return New(Deps{Store: repos, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes}), repos
}

// TestTemplateSwitchUpstreamFaceBatchRejectsCrossFacePG 批量面（repository.batch.go
// 的判据）：跨面两个方向都必须被拒绝，同面放行，且整批不落库。
//
// 分两层断言是刻意的：service 的 `mapRepoErr` 对 `repository.ErrInvalidInput`
// **丢掉详情**只留哨兵（400 不回显内部文案），所以「判据真的在这里」只能在仓储面读
// 全文案；API 面只能断言哨兵 + 行未变。两层缺一层都会让这条围栏变成"看起来过了"。
func TestTemplateSwitchUpstreamFaceBatchRejectsCrossFacePG(t *testing.T) {
	svc, repos := newFaceSwitchPGSvc(t)
	ctx := context.Background()

	mk := func(name string, ct credential.Type) *domain.Template {
		baseURL := "https://u"
		if ct.IsResponsesProvider() {
			baseURL = ""
		}
		tpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
			Name: name, BaseURL: baseURL, CredentialType: ct,
			SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
			ModelMapping:     domain.ModelMapping{},
		})
		require.NoError(t, err)
		return tpl
	}
	oauthTpl := mk("tpl-face-batch-oauth", credential.TypeCodexOAuth)
	patTpl := mk("tpl-face-batch-pat", credential.TypeCodexPAT)
	siwcTpl := mk("tpl-face-batch-siwc", credential.TypeSIWC)
	siwcTpl2 := mk("tpl-face-batch-siwc-2", credential.TypeSIWC)
	bpsTpl := mk("tpl-face-batch-bps", credential.TypeBPS)

	mkAcc := func(name string, tplID int64) *domain.Account {
		acc, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
			Name: name, TemplateID: tplID, Enabled: true, MaxConcurrency: 1,
		})
		require.NoError(t, err)
		return acc
	}
	oauthAcc := mkAcc("acc-face-batch-oauth", oauthTpl.ID)
	siwcAcc := mkAcc("acc-face-batch-siwc", siwcTpl.ID)

	// BPS 行的创建面要求 **BPS provider 已装配**（`ErrProviderNotWired`，与共享夹具
	// `repository.NewWithPG(..., useBPS=false, ...)` 一致）——那条门是"别在没有 BPS
	// 实现时建出 BPS 账号"，与本用例要证的**批量换模板围栏**无关。因此这一行直接经
	// ent 落库：本用例只需要"一行挂在 bps 模板上的账号"，不需要走 BPS 创建面。
	bpsAcc, err := repos.Client.Account.Create().
		SetName("acc-face-batch-bps").SetTemplateID(bpsTpl.ID).SetUpstreamKey("").
		SetMaxConcurrency(1).SetEnabled(true).Save(ctx)
	require.NoError(t, err, "BPS 行直接落库（创建面的 provider 门不在本用例的断言范围）")

	// 仓储面（文案可观测）：三条跨面路径 × 两个方向。
	for _, tc := range []struct {
		name string
		acc  int64
		to   int64
	}{
		{"siwc→oauth", siwcAcc.ID, oauthTpl.ID},
		{"oauth→siwc", oauthAcc.ID, siwcTpl.ID},
		{"bps→siwc", bpsAcc.ID, siwcTpl.ID},
		{"siwc→bps", siwcAcc.ID, bpsTpl.ID},
	} {
		_, err := repos.UpdateAccountsBatch(ctx, []int64{tc.acc}, repository.AccountPatch{TemplateID: &tc.to})
		require.ErrorIs(t, err, repository.ErrInvalidInput, "%s：批量跨上游面必须拒绝", tc.name)
		require.Contains(t, err.Error(), "across upstream faces",
			"%s：仓储面文案要点明判据是「跨上游面」", tc.name)
	}

	// API 面（service → handler）：同一个拒绝必须投影成 400 的固定哨兵。
	_, err = svc.UpdateAccountsBatch(ctx, []int64{oauthAcc.ID}, repository.AccountPatch{TemplateID: &siwcTpl.ID})
	require.ErrorIs(t, err, ErrInvalidInput, "批量跨上游面必须 400（切入方向）")
	_, err = svc.UpdateAccountsBatch(ctx, []int64{siwcAcc.ID}, repository.AccountPatch{TemplateID: &oauthTpl.ID})
	require.ErrorIs(t, err, ErrInvalidInput, "批量跨上游面必须 400（切出方向）")
	_, err = svc.UpdateAccountsBatch(ctx, []int64{bpsAcc.ID}, repository.AccountPatch{TemplateID: &siwcTpl.ID})
	require.ErrorIs(t, err, ErrInvalidInput, "bps → siwc 也必须 400（两个登录专属面，不是同一条边界）")

	// 整批失败不改任何一行（判据在写事务之前逐行判定）。
	stillOAuth, err := repos.GetAccount(ctx, oauthAcc.ID)
	require.NoError(t, err)
	require.Equal(t, oauthTpl.ID, stillOAuth.TemplateID)
	stillSIWC, err := repos.GetAccount(ctx, siwcAcc.ID)
	require.NoError(t, err)
	require.Equal(t, siwcTpl.ID, stillSIWC.TemplateID)
	stillBPS, err := repos.GetAccount(ctx, bpsAcc.ID)
	require.NoError(t, err)
	require.Equal(t, bpsTpl.ID, stillBPS.TemplateID)

	// 同面切换在批量面同样放行：oauth → pat、siwc → 另一个 siwc 模板。
	_, err = svc.UpdateAccountsBatch(ctx, []int64{oauthAcc.ID}, repository.AccountPatch{TemplateID: &patTpl.ID})
	require.NoError(t, err, "同面内批量换模板不跨边界")
	moved, err := repos.GetAccount(ctx, oauthAcc.ID)
	require.NoError(t, err)
	require.Equal(t, patTpl.ID, moved.TemplateID)

	_, err = svc.UpdateAccountsBatch(ctx, []int64{siwcAcc.ID}, repository.AccountPatch{TemplateID: &siwcTpl2.ID})
	require.NoError(t, err, "同面 → 同类型另一模板不跨边界")
	movedSIWC, err := repos.GetAccount(ctx, siwcAcc.ID)
	require.NoError(t, err)
	require.Equal(t, siwcTpl2.ID, movedSIWC.TemplateID)
}
