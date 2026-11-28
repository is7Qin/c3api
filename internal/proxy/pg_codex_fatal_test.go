// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// 真实 PG 集成：fatal 标记全链路（§2——OnAuthFatal → 统一回调 →
// failed_at + last_error + StatusDisabled 持久化 → 重启快照重载仍摘除 →
// 管理面恢复 status→active 双清 + 恢复调度）。
//
//	先导出 PG 测试 DSN（见 pgtest 包文档）
//	  go test ./internal/proxy/ -run TestCodexFatalChainPG -v
//
// 独立 schema 与既有 PG 测试隔离（proxy_codex_ws_test 等）；依赖真实 refresh
// mock（CODEX_REFRESH_TOKEN_URL_OVERRIDE）——本地可编程面，真实凭据语义
//（落库 account_ext → 快照 → AccountCredential 派生直供适配层）。

func TestCodexFatalChainPG(t *testing.T) {
	dsn := pgtest.Clone(t)
	ctx := context.Background()
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.New(entsql.OpenDB(dialect.Postgres, db), false)
	require.NoError(t, err)
	require.NoError(t, repos.EnsureUsageLogPartitioned(ctx, time.Now()))
	require.NoError(t, repos.EnsureErrLogPartitioned(ctx, time.Now()))

	// 落库：codex-oauth 模板 + 组 + 账号 + account_ext（oauth 凭据 + 身份四元组）
	tpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "codex-tpl", BaseURL: "",
		CredentialType:   credential.TypeCodexOAuth,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponsesWS},
		Models:           []string{"gpt-4o"},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "g", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)
	acc, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
		Name: "codex-acc", TemplateID: tpl.ID, UpstreamKey: "sk-x", MaxConcurrency: 4,
		Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, repos.Accounts.SetAccountGroups(ctx, acc.ID, []int64{g.ID}))
	const iid = "11111111-2222-3333-4444-555555555555"
	_, err = repos.AccountExts.UpsertAccountExt(ctx, &domain.AccountExt{
		AccountID: acc.ID, CredentialType: credential.TypeCodexOAuth,
		CodexIdentity:   &domain.CodexIdentity{InstallationID: iid},
		CodexOAuthToken: new("at-1"), CodexOAuthRefreshToken: new("rt-1"),
	})
	require.NoError(t, err)

	// 可编程上游：images 端点 401 非判死（触发 SDK 自动轮转）+ refresh 端点
	// 判死（401 invalid_grant → RefreshOAuthError fatal）
	up, _ := newCodexImageUpstream(t, codexUpStep{status: 401, body: `{"error":{"code":"token_expired"}}`})
	codexRefreshMock(t, 401, `{"error":"invalid_grant"}`)

	// 真实失效链：适配层（统一回调）→ HandleFailure（SetAccountFailed 直写
	// PG + FailAccount 快照摘除 + 经 writebackLoop 落库 status=disabled）
	re := rule.New(rule.Config{}, repos.Rules, nil, nil, nil)
	require.NoError(t, re.Reload(ctx))
	// 出口池：调度器快照与 codex 适配层用**同一个**（M3 起 codex 客户端的
	// transport 取自 sel.Egress.HTTP().Transport，两者不同源就等于没接线——
	// 请求会绕过测试替身直接打真实 codex 端点）。
	egPool := testEgressPool(newProxyOfficialRewriteTransportWithAssert(t, up.URL))
	sched := scheduler.New(scheduler.Config{SyncInterval: time.Hour, Egress: egPool}, repos.Groups, re, nil, nil, nil, nil)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)

	sctx, scancel := context.WithCancel(ctx)
	require.NoError(t, sched.Start(sctx, nil))
	t.Cleanup(scancel)
	failure := sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{Store: repos.Accounts, Failer: sched, Log: nil})
	adapter := sdkbridge.NewCodex(failure, egPool, nil, sdkbridge.RotationDeps{})

	// 触发：fatal（refresh 判死）→ 统一回调全链路
	ext, err := repos.AccountExts.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	cred := domain.CredentialFromExt(ext)
	// 来源 (K, E) 与凭据同源补齐（生产等价物 = Selection.Credential()）：CredentialFromExt
	// 只投影 ext 的列，K/E 在账号行上。缺 E ⇒ HandleFailure fail-closed 拒绝，用例就
	// 根本没走到围栏路径（failed_at 永远不落库）。
	loaded, err := repos.Accounts.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	cred.IdentityRevision = loaded.IdentityRevision
	cred.FailureEpoch = loaded.FailureEpoch
	_, err = adapter.GenerateImage(ctx, &cred, adapter.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "refresh 被拒绝", "RefreshOAuthError 透传")

	// ① 失效字段落库（HandleFailure 直写同步）：failed_at + last_error 留痕
	got, err := repos.Accounts.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	require.NotNil(t, got.FailedAt, "failed_at 落库")
	require.NotNil(t, got.LastError, "last_error 留痕（失效原因摘要）")
	require.Contains(t, *got.LastError, "invalid_grant")
	require.LessOrEqual(t, len(*got.LastError), domain.ErrMsgMaxLen, "域内截断 500 生效")

	// ② 调度摘除（FailAccount 内存置位同步生效；持久化事实 = failed_at——
	// 持久 status 列已随 cutover 删除，摘除不再二次落库）
	ri, ok := sched.Runtime(acc.ID)
	require.True(t, ok)
	require.Equal(t, domain.StatusDisabled, ri.Status, "失效上报 → 快照同步摘除")

	// ③ 重启等价：快照全量重建 → 仍摘除（runtimeStatusFor 据 failed_at 置 disabled）
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)

	ri, ok = sched.Runtime(acc.ID)
	require.True(t, ok)
	require.Equal(t, domain.StatusDisabled, ri.Status, "重启快照重载后仍摘除")
	_, err = sched.Select(g.ID, domain.FormatOpenAIResponsesWS, "gpt-4o")
	require.ErrorIs(t, err, api.ErrNoAvailable, "失效账号不可调度")

	// ④ 失效恢复（管理面 fenced 唯一入口）：RecoverAccountCAS 清 failed_at +
	// last_error 双清（恢复断言）+ 调度恢复 active 重服务
	cur, err := repos.Accounts.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	require.NoError(t, repos.Accounts.RecoverAccountCAS(ctx, acc.ID, cur.LifecycleRevision))
	got2, err := repos.Accounts.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	require.Nil(t, got2.FailedAt, "failed_at 双清")
	require.Nil(t, got2.LastError, "last_error 双清")
	require.Greater(t, got2.LifecycleRevision, cur.LifecycleRevision, "恢复 CAS revision +1")
	require.NoError(t, sched.InvalidateAllSync(), "管理面恢复 → 组级重载恢复调度")
	publishTestRoutes(t, sched)

	sel, err := sched.Select(g.ID, domain.FormatOpenAIResponsesWS, "gpt-4o")
	require.NoError(t, err, "恢复调度：账号重新可被选中")
	require.Equal(t, acc.ID, sel.AccountID)
	ri2, ok := sched.Runtime(acc.ID)
	require.True(t, ok)
	require.Equal(t, domain.StatusActive, ri2.Status, "快照恢复 active")
}
