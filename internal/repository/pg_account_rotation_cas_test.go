// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// spec credential-rotation-propagation §N3 / V5：轮转回写的 CAS 是
// `account_id AND identity_revision = $K AND COALESCE(codex_oauth_token,'') = $oldAT`。
//
// 要证明的四件事（缺一条都不算"围栏真的生效"）：
//  1. 首写成功（旧 AT 命中）；
//  2. 第二个写者带**已被换掉的**旧 AT ⇒ ErrStaleCredential，且 DB 不被覆盖；
//  3. legacy 行（`codex_oauth_token IS NULL`）能被空期望值命中——COALESCE 与调度器
//     `derefString` 的 nil→"" 投影逐字对齐，否则老库存量账号的第一次 SDK 轮转会被
//     误判成陈旧、永久停在 NULL 上；
//  4. K 被管理面推进 ⇒ ErrStaleIdentityRevision（身份维优先于凭据维）。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/storeerr"
)

// rotationWrite 造一条 CAS 写：expiresAt 为 nil ⇒ 写 NULL（"未知过期"语义，
// 与 rotateWriteback 读条目槽的既有口径一致）；需要保旧时传原值。
func rotationWrite(accountID, k int64, expectedAT, at, rt string, expiresAt *time.Time) domain.RotationWrite {
	return domain.RotationWrite{
		AccountID:                accountID,
		ExpectedIdentityRevision: k,
		ExpectedAccessToken:      expectedAT,
		AccessToken:              at,
		RefreshToken:             rt,
		ExpiresAt:                expiresAt,
	}
}

// currentAccessToken 读库中那一版 AT（nil 列按 "" 投影，与调度器 `derefString` 的
// nil→"" 口径一致）。轮转写面只剩 K + 旧 AT 双围栏的 CAS 之后，任何调用点都必须先
// 持有"产生这次轮转的那一版 AT"，测试也不例外。
func currentAccessToken(t *testing.T, repos *repository.Repository, accountID int64) string {
	t.Helper()
	ext, err := repos.AccountExts.GetAccountExt(context.Background(), accountID)
	require.NoError(t, err)
	if ext.CodexOAuthToken == nil {
		return ""
	}
	return *ext.CodexOAuthToken
}

// rotateFromCurrent 以库里当前 AT 为 CAS 谓词做一次轮转回写。生产调用方拿的是租借
// 快照里的旧 AT，测试没有快照，故先读一次再写——语义相同：谓词永远是"我这一版凭据"。
func rotateFromCurrent(t *testing.T, repos *repository.Repository, accountID, k int64, at, rt string, expiresAt *time.Time) {
	t.Helper()
	require.NoError(t, repos.AccountExts.WriteOAuthRotationCAS(context.Background(),
		rotationWrite(accountID, k, currentAccessToken(t, repos, accountID), at, rt, expiresAt)))
}

// TestWriteOAuthRotationCAS V5 主判据：成功 / 陈旧凭据 / 同 AT 无害重复 / K 变化 /
// NULL AT legacy 行 / 行缺失。
func TestWriteOAuthRotationCAS(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	expires := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)
	acc, _ := seedPGOAuthExt(t, repos, "rotcas", "at-old", "rt-old", &expires)

	// ① 首写：旧 AT 命中，三列部分更新。
	require.NoError(t, repos.AccountExts.WriteOAuthRotationCAS(ctx,
		rotationWrite(acc.ID, 1, "at-old", "at-new", "rt-new", &expires)))
	got, err := repos.AccountExts.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, "at-new", *got.CodexOAuthToken)
	require.Equal(t, "rt-new", *got.CodexOAuthRefreshToken)
	require.NotNil(t, got.CodexOAuthExpiresAt, "expiry 保旧——不得被 ClearX 清空")
	require.True(t, got.CodexOAuthExpiresAt.Equal(expires))

	// ② 第二个写者（另一实例，快照里仍是旧 AT）⇒ 陈旧凭据，DB 不被覆盖。
	err = repos.AccountExts.WriteOAuthRotationCAS(ctx,
		rotationWrite(acc.ID, 1, "at-old", "at-other", "rt-other", &expires))
	require.Error(t, err, "同一旧 AT 的第二次写必须落空（否则先写者刚落地的 RT 被覆盖）")
	require.ErrorIs(t, err, repository.ErrStaleCredential,
		"同身份下凭据被换 ⇒ ErrStaleCredential（不是身份陈旧）")
	require.ErrorIs(t, err, storeerr.ErrStaleCredential,
		"仓储别名必须与 storeerr canonical 是同一个值（跨包 errors.Is 成立）")
	require.ErrorIs(t, err, storeerr.ErrConflict, "陈旧哨兵是 ErrConflict 的 %w 派生")
	require.NotErrorIs(t, err, repository.ErrStaleIdentityRevision,
		"过期判断必须区分两枚哨兵：K 没变就不是身份陈旧")
	after, err := repos.AccountExts.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, "at-new", *after.CodexOAuthToken, "被拒的写不得覆盖")
	require.Equal(t, "rt-new", *after.CodexOAuthRefreshToken)

	// ③ 同 AT 的无害重复刷新：CAS 命中，写同值/新 RT（无账号风险）。
	require.NoError(t, repos.AccountExts.WriteOAuthRotationCAS(ctx,
		rotationWrite(acc.ID, 1, "at-new", "at-new", "rt-new2", &expires)),
		"同一个 AT 的重复刷新必须命中（上游不下发新 AT 时有发生）")
	again, err := repos.AccountExts.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, "at-new", *again.CodexOAuthToken)
	require.Equal(t, "rt-new2", *again.CodexOAuthRefreshToken, "同 AT 写新 RT 是合法的")

	// ④ K 被管理面推进 ⇒ 身份陈旧（身份维优先）。
	err = repos.AccountExts.WriteOAuthRotationCAS(ctx,
		rotationWrite(acc.ID, 99, "at-new", "at-ghost", "rt-ghost", &expires))
	require.ErrorIs(t, err, repository.ErrStaleIdentityRevision,
		"K 不匹配 ⇒ ErrStaleIdentityRevision（不是凭据陈旧）")
	require.NotErrorIs(t, err, repository.ErrStaleCredential)
}

// TestWriteOAuthRotationCASLegacyNullAT V5 的 legacy 分支：`codex_oauth_token IS NULL`
// 的行在期望旧 AT 为空串时命中（COALESCE 语义），写完之后再带旧 AT 就变成陈旧。
func TestWriteOAuthRotationCASLegacyNullAT(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	acc, _ := seedPGOAuthExt(t, repos, "rotnull", "at-old", "rt-old", nil)

	// 把 AT 清成 NULL（legacy 存量行的形态：只有 RT、没有 AT）。
	_, err := repos.AccountExts.UpsertAccountExt(ctx, &domain.AccountExt{
		AccountID: acc.ID, CredentialType: credential.TypeCodexOAuth,
		CodexOAuthRefreshToken: new("rt-legacy"),
	})
	require.NoError(t, err)
	legacy, err := repos.AccountExts.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	require.Nil(t, legacy.CodexOAuthToken, "夹具必须是 NULL AT（不是空串）")

	// 空期望旧 AT 命中 NULL 行：COALESCE(codex_oauth_token,'') = ''。
	require.NoError(t, repos.AccountExts.WriteOAuthRotationCAS(ctx,
		rotationWrite(acc.ID, 1, "", "at-first", "rt-first", nil)),
		"NULL AT 的 legacy 行必须被空期望值命中（否则老库账号的第一次轮转永久失败)")
	got, err := repos.AccountExts.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, "at-first", *got.CodexOAuthToken)
	require.Equal(t, "rt-first", *got.CodexOAuthRefreshToken)

	// 再带空旧 AT 就是陈旧（这一版凭据已经被本次写换掉了）。
	err = repos.AccountExts.WriteOAuthRotationCAS(ctx,
		rotationWrite(acc.ID, 1, "", "at-second", "rt-second", nil))
	require.ErrorIs(t, err, repository.ErrStaleCredential)
	stale, err := repos.AccountExts.GetAccountExt(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, "at-first", *stale.CodexOAuthToken, "被拒的写不得覆盖")
}

// TestWriteOAuthRotationCASMissingRow 行缺失（配置损坏）⇒ ErrNotFound（fail-closed：
// 调用方按 DB 故障处理，回调重试链最终摘账号；不做 INSERT 路径）。
func TestWriteOAuthRotationCASMissingRow(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	tpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "t-rotcas-missing", BaseURL: "",
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	acc, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
		Name: "rotcas-missing", TemplateID: tpl.ID, UpstreamKey: "sk-miss", MaxConcurrency: 8, Enabled: true})
	require.NoError(t, err)

	err = repos.AccountExts.WriteOAuthRotationCAS(ctx, rotationWrite(acc.ID, 1, "", "at", "rt", nil))
	require.ErrorIs(t, err, repository.ErrNotFound,
		"缺 ext 行 ⇒ ErrNotFound（不做以空身份建行的 INSERT 路径）")
}

// TestWriteOAuthRotationCASWithoutTemplateRow 轮转 CAS 的 0 行分类**不得依赖模板行**
// （spec credential-rotation-propagation §D6）。
//
// 判别力：旧实现回读 `GetOwnedAccountCredential`，而它为了投影凭据类型必须
// `LEFT JOIN templates`——模板行缺失时返回 "account_ext has no template"，于是
// 一次**陈旧轮转**会被翻译成 DB 故障：SDK 回调 panic → pending 重试 → 达阈值
// CallbackDeliveryError fatal，账号被摘掉。窄读（只取 K/AT/RT）把这条依赖切干净。
//
// 夹具：私有 clone 库里删掉被引用的模板行。生产里 `accounts.template_id` 的外键
// （ON DELETE NO ACTION）保证这个形状不会出现，所以本用例先关掉本次会话的 RI 触发器
// 构造它——目标是钉住"分类不依赖它"，不是声称生产会缺模板行。
func TestWriteOAuthRotationCASWithoutTemplateRow(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	acc, _ := seedPGOAuthExt(t, repos, "rotnotpl", "at-old", "rt-old", nil)

	conn := pgSharedConn(t)
	_, err := conn.Exec(ctx, "SET session_replication_role = replica")
	require.NoError(t, err, "关闭本次会话的 RI 触发器（仅本测试私有 clone）")
	_, err = conn.Exec(ctx, "DELETE FROM templates WHERE id = $1", acc.TemplateID)
	require.NoError(t, err, "删掉被 accounts.template_id 引用的模板行")

	// 宽读面（N4 的采纳读面，带模板 JOIN）在这个夹具上必失败——这正是 CAS 0 行分类
	// 不能复用它的原因，也是本用例的判别力所在（去掉窄读 ⇒ 下面的断言全红）。
	_, err = repos.AccountExts.GetOwnedAccountCredential(ctx, acc.ID)
	require.Error(t, err, "GetOwnedAccountCredential 依赖模板行（LEFT JOIN 为 NULL ⇒ 显式错误）")
	require.NotErrorIs(t, err, repository.ErrStaleCredential,
		"宽读面的模板错误**不是**陈旧凭据哨兵：把它塞进 0 行分支就会让 SDK 判死账号")

	// 旧 AT 落空（0 行）+ K 被管理面推进 ⇒ 身份陈旧；模板缺失不影响分类。
	err = repos.AccountExts.WriteOAuthRotationCAS(ctx,
		rotationWrite(acc.ID, 99, "at-gone", "at-x", "rt-x", nil))
	require.ErrorIs(t, err, repository.ErrStaleIdentityRevision,
		"窄读只取 K：模板行缺失时身份陈旧仍必须分类正确")

	// 同一夹具、K 未变 ⇒ 凭据陈旧（另一枚哨兵）。
	err = repos.AccountExts.WriteOAuthRotationCAS(ctx,
		rotationWrite(acc.ID, 1, "at-gone", "at-x", "rt-x", nil))
	require.ErrorIs(t, err, repository.ErrStaleCredential,
		"K 没变 ⇒ ErrStaleCredential（不是 DB 故障，更不是 panic 面）")
	require.NotErrorIs(t, err, repository.ErrStaleIdentityRevision)

	// 被拒的写没有落库（走 raw SQL：ext 单读面同样依赖模板行）。
	var at string
	require.NoError(t, conn.QueryRow(ctx,
		"SELECT COALESCE(codex_oauth_token,'') FROM account_exts WHERE account_id = $1", acc.ID).Scan(&at))
	require.Equal(t, "at-old", at, "被围栏拒绝的写不得覆盖令牌")
}
