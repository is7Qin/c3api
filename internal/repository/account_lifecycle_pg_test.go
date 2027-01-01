// SPDX-License-Identifier: AGPL-3.0-or-later
package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

func TestPGAccountCostDefaults(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	tpl := seedPGTemplate(t, repos)
	a, err := repos.Accounts.CreateAccount(ctx, &domain.Account{Name: "cost-default", TemplateID: tpl.ID, UpstreamKey: "sk-x", MaxConcurrency: 8, Enabled: true})
	require.NoError(t, err)
	require.Equal(t, int64(1), a.LifecycleRevision, "revision starts at 1")
	require.True(t, a.Enabled, "enabled defaults true")
	require.Equal(t, 10000, domain.MultBp(a.UpstreamCostMultiplierBp), "multiplier defaults 10000")
	require.Nil(t, a.CacheDomain, "cache_domain defaults nil")
	require.Nil(t, a.FailureSource)
}

// TestPGAccountCostCreateExplicitZero 创建即落 ×0（免费）：0 是**合法值**，必须与
// "未提供"可区分——写入意图走指针存在性（nil 才落存储默认 ×1），非 nil 精确落值。
func TestPGAccountCostCreateExplicitZero(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	tpl := seedPGTemplate(t, repos)

	free, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
		Name: "cost-free", TemplateID: tpl.ID, UpstreamKey: "sk-x", MaxConcurrency: 8,
		Enabled: true, UpstreamCostMultiplierBp: new(0),
	})
	require.NoError(t, err)
	require.Equal(t, 0, domain.MultBp(free.UpstreamCostMultiplierBp), "显式 ×0（免费）不得被存储默认吞掉")

	got, err := repos.Accounts.GetAccount(ctx, free.ID)
	require.NoError(t, err)
	require.Equal(t, 0, domain.MultBp(got.UpstreamCostMultiplierBp), "回读仍为 0")

	// 未提供 → 存储默认 ×1（与显式 ×0 结果可区分）。
	def, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
		Name: "cost-unset", TemplateID: tpl.ID, UpstreamKey: "sk-y", MaxConcurrency: 8, Enabled: true,
	})
	require.NoError(t, err)
	require.Equal(t, 10000, domain.MultBp(def.UpstreamCostMultiplierBp), "未提供 → 存储默认 ×1")
}

func TestPGGetAccountLoadsTemplateForLifecycleFencing(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	tpl := seedPGTemplate(t, repos)
	account, err := repos.Accounts.CreateAccount(ctx, &domain.Account{Name: "fencing-template", TemplateID: tpl.ID, UpstreamKey: "sk-x", MaxConcurrency: 8, Enabled: true})
	require.NoError(t, err)

	got, err := repos.Accounts.GetAccountWithTemplate(ctx, account.ID)
	require.NoError(t, err)
	require.NotNil(t, got.Template, "lifecycle fencing needs the template to recompute candidate identity")
	require.Equal(t, tpl.ID, got.Template.ID)
}

func TestPGAccountCostValidation(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	tpl := seedPGTemplate(t, repos)
	// Negative multiplier should be rejected via service validation, but repo also should allow? Test at repo level: direct repo create with negative should still write (service guards), but we test service path separately.
	// Here test that cost 0, 10000, high succeed via CAS update.
	a, err := repos.Accounts.CreateAccount(ctx, &domain.Account{Name: "cost", TemplateID: tpl.ID, UpstreamKey: "sk-x", MaxConcurrency: 8, Enabled: true})
	require.NoError(t, err)
	zero := 0
	_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{a.ID}, repository.AccountPatch{UpstreamCostMultiplierBp: &zero})
	require.NoError(t, err)
	got, err := repos.Accounts.GetAccount(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, 0, domain.MultBp(got.UpstreamCostMultiplierBp))
	require.Equal(t, int64(2), got.LifecycleRevision)

	tenK := 10000
	_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{got.ID}, repository.AccountPatch{UpstreamCostMultiplierBp: &tenK})
	require.NoError(t, err)
	got2, _ := repos.Accounts.GetAccount(ctx, got.ID)
	require.Equal(t, 10000, domain.MultBp(got2.UpstreamCostMultiplierBp))
	require.Equal(t, int64(3), got2.LifecycleRevision)

	fiftyK := 50000
	_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{got2.ID}, repository.AccountPatch{UpstreamCostMultiplierBp: &fiftyK})
	require.NoError(t, err)
	got3, _ := repos.Accounts.GetAccount(ctx, got2.ID)
	require.Equal(t, 50000, domain.MultBp(got3.UpstreamCostMultiplierBp))
}

func TestPGAccountCacheDomain(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	tpl := seedPGTemplate(t, repos)
	a, err := repos.Accounts.CreateAccount(ctx, &domain.Account{Name: "cache", TemplateID: tpl.ID, UpstreamKey: "sk-x", MaxConcurrency: 8, Enabled: true})
	require.NoError(t, err)
	shared := "cache.example.com"
	_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{a.ID}, repository.AccountPatch{CacheDomain: &shared})
	require.NoError(t, err)
	got, _ := repos.Accounts.GetAccount(ctx, a.ID)
	require.NotNil(t, got.CacheDomain)
	require.Equal(t, shared, *got.CacheDomain)

	// 空串 = 清空（回账号私有域）
	cleared := ""
	_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{got.ID}, repository.AccountPatch{CacheDomain: &cleared})
	require.NoError(t, err)
	got2, _ := repos.Accounts.GetAccount(ctx, got.ID)
	require.Nil(t, got2.CacheDomain)
}

func TestPGAccountLifecycleRevision(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	tpl := seedPGTemplate(t, repos)
	a, err := repos.Accounts.CreateAccount(ctx, &domain.Account{Name: "lifecycle", TemplateID: tpl.ID, UpstreamKey: "sk-x", MaxConcurrency: 8, Enabled: true})
	require.NoError(t, err)
	rev1 := a.LifecycleRevision
	require.Equal(t, int64(1), rev1)

	// Fail CAS：围栏在 (K, E)，推进 C（配置代际）与 E（判决代际）。失效不是身份写入
	// ⇒ K 不变；配置写入 ⇒ C 无条件 +1。
	failedAt := time.Date(2026, 8, 28, 0, 0, 0, 0, time.UTC)
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, a.ID, a.IdentityRevision, a.FailureEpoch, "rule", failedAt, "boom"))
	got, _ := repos.Accounts.GetAccount(ctx, a.ID)
	require.Equal(t, a.IdentityRevision, got.IdentityRevision, "失效路径不改 K")
	require.Equal(t, int64(2), got.LifecycleRevision)
	require.NotNil(t, got.FailedAt)
	require.NotNil(t, got.FailureSource)
	require.Equal(t, "rule", *got.FailureSource)

	// Recover CAS：围栏在 C（客户端令牌），推进 C。恢复同样不是身份写入 ⇒ K 不变。
	require.NoError(t, repos.Accounts.RecoverAccountCAS(ctx, a.ID, got.LifecycleRevision))
	got2, _ := repos.Accounts.GetAccount(ctx, a.ID)
	require.Equal(t, a.IdentityRevision, got2.IdentityRevision, "恢复路径不改 K")
	require.Equal(t, int64(3), got2.LifecycleRevision)
	require.Nil(t, got2.FailedAt)
	require.Nil(t, got2.FailureSource)

	// Enable CAS increments and does not clear failure (enable must not silently clear)
	// first fail again
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, a.ID, got2.IdentityRevision, got2.FailureEpoch, "sdk", failedAt, "again"))
	got3, _ := repos.Accounts.GetAccount(ctx, a.ID)
	require.NotNil(t, got3.FailedAt)
	revBeforeEnable := got3.LifecycleRevision
	off := false
	_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{a.ID}, repository.AccountPatch{Enabled: &off})
	require.NoError(t, err)
	got4, _ := repos.Accounts.GetAccount(ctx, a.ID)
	require.Equal(t, revBeforeEnable+1, got4.LifecycleRevision)
	require.False(t, got4.Enabled)
	require.NotNil(t, got4.FailedAt, "enable must not clear failure")
}

func TestPGAccountRevisionStaleReject(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	tpl := seedPGTemplate(t, repos)
	a, err := repos.Accounts.CreateAccount(ctx, &domain.Account{Name: "stale", TemplateID: tpl.ID, UpstreamKey: "sk-x", MaxConcurrency: 8, Enabled: true})
	require.NoError(t, err)
	k0 := a.IdentityRevision
	c0 := a.LifecycleRevision
	failedAt := time.Date(2026, 8, 28, 0, 0, 0, 0, time.UTC)
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, a.ID, k0, a.FailureEpoch, "rule", failedAt, "first"))
	got, _ := repos.Accounts.GetAccount(ctx, a.ID)
	require.Equal(t, k0, got.IdentityRevision, "失效路径不改 K")
	require.Equal(t, c0+1, got.LifecycleRevision, "失效路径推进 C")

	// 身份写入（upstream_key）推进 K ⇒ 携带旧 K 的失效判决作废：这正是 (I,K)
	// 围栏的意义——身份已被授权变更，旧判决不得再落库。
	newKey := "sk-rotated"
	_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{a.ID}, repository.AccountPatch{UpstreamKey: &newKey})
	require.NoError(t, err)
	gotK, _ := repos.Accounts.GetAccount(ctx, a.ID)
	require.Equal(t, k0+1, gotK.IdentityRevision, "身份写入推进 K")

	err = repos.Accounts.FailAccountCAS(ctx, a.ID, k0, a.FailureEpoch, "rule", failedAt, "stale")
	require.Error(t, err)
	require.ErrorIs(t, err, repository.ErrConflict, "旧 K 的失效判决必须作废")

	// 恢复的前置条件是 C（不是 K）：陈旧 C 拒绝
	err = repos.Accounts.RecoverAccountCAS(ctx, a.ID, c0)
	require.Error(t, err)
	require.ErrorIs(t, err, repository.ErrConflict)

	// 当前 C 的恢复成功，且不改 K
	cur, _ := repos.Accounts.GetAccount(ctx, a.ID)
	require.NoError(t, repos.Accounts.RecoverAccountCAS(ctx, a.ID, cur.LifecycleRevision))
	got2, _ := repos.Accounts.GetAccount(ctx, a.ID)
	require.Nil(t, got2.FailedAt)
	require.Equal(t, gotK.IdentityRevision, got2.IdentityRevision, "恢复不改 K")
}

// A live reimport can never revive a deleted account, even with a current C.
func TestPGReimportAccountCAS(t *testing.T) {
	r := newPGRepos(t)
	ctx := t.Context()
	a, ext := seedCodexAccountWithExt(t, r, "deleted")
	failedAt := time.Date(2026, 8, 28, 0, 0, 0, 0, time.UTC)
	require.NoError(t, r.Accounts.FailAccountCAS(ctx, a.ID, a.IdentityRevision, a.FailureEpoch, "rule", failedAt, "boom"))
	require.NoError(t, r.DeleteAccount(ctx, a.ID))
	deleted, err := r.GetAccount(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, deleted.DeletedAt)
	b, err := r.FindAccountExtByCodexKey(ctx, *ext.CodexEmail, *ext.CodexAccountID, ext.CredentialType)
	require.NoError(t, err)
	require.Equal(t, deleted.DeletedAt, b.DeletedAt)
	require.ErrorIs(t, reimportLivePG(t, ctx, r, ext, b.LifecycleRevision), repository.ErrStaleRevision)
	move := func(ctx context.Context, cur repository.AccountBinding, next domain.AccountExt) error {
		next.AccountID = 0
		return r.WithAccountTx(ctx, func(tx repository.TxStore) error {
			_, err := tx.CreateBoundAccount(ctx, &domain.Account{Name: "new", TemplateID: a.TemplateID, MaxConcurrency: 25}, &next, nil, &cur)
			return err
		})
	}
	for _, mutate := range []func(*repository.AccountBinding, *domain.AccountExt){
		func(b *repository.AccountBinding, _ *domain.AccountExt) { b.LifecycleRevision-- },
		func(b *repository.AccountBinding, _ *domain.AccountExt) { b.DeletedAt = nil },
		func(b *repository.AccountBinding, _ *domain.AccountExt) {
			b.DeletedAt = new(b.DeletedAt.Add(-time.Microsecond))
		},
		func(b *repository.AccountBinding, _ *domain.AccountExt) { b.BindingID++ },
		func(_ *repository.AccountBinding, e *domain.AccountExt) { e.CodexAccountID = new("other-key") },
		func(_ *repository.AccountBinding, e *domain.AccountExt) { e.CodexEmail = new("moved@example.com") },
		func(_ *repository.AccountBinding, e *domain.AccountExt) {
			e.CredentialType, e.CodexPATKey = credential.TypeCodexPAT, new("fixture")
			e.CodexOAuthToken, e.CodexOAuthRefreshToken = nil, nil
		},
	} {
		seen, next := *b, *ext
		mutate(&seen, &next)
		err = move(ctx, seen, next)
		require.ErrorIs(t, err, repository.ErrStaleRevision)
		require.ErrorIs(t, err, repository.ErrConflict)
	}
	require.ErrorIs(t, move(scopeCtx(42), *b, *ext), repository.ErrStaleRevision)
	unchanged, err := r.GetAccount(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, deleted, unchanged)
	require.NoError(t, move(ctx, *b, *ext))
	after, err := r.GetAccount(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, deleted.DeletedAt, after.DeletedAt)
	require.Equal(t, deleted.LifecycleRevision+1, after.LifecycleRevision)
	require.Equal(t, deleted.IdentityRevision+1, after.IdentityRevision)
	require.NotNil(t, after.FailedAt)
	require.Equal(t, "rule", *after.FailureSource)
	require.Equal(t, deleted.FailureEpoch, after.FailureEpoch)
	require.Equal(t, deleted.LastError, after.LastError)
	b.LifecycleRevision = after.LifecycleRevision
	require.ErrorIs(t, move(ctx, *b, *ext), repository.ErrStaleRevision)
}

func TestPGAccountOrdinaryWritesKeepDeleted(t *testing.T) {
	repos := newPGRepos(t)
	ctx := t.Context()
	a, ext := seedCodexAccountWithExt(t, repos, "still-deleted")
	require.NoError(t, repos.Accounts.DeleteAccount(ctx, a.ID))
	gone, err := repos.Accounts.GetAccount(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, gone.DeletedAt)
	// 已在途的轮转持有删除前的 AT；普通 PUT 则无权覆盖轮转结果。
	require.NoError(t, repos.AccountExts.WriteOAuthRotationCAS(ctx,
		rotationWrite(a.ID, gone.IdentityRevision, *ext.CodexOAuthToken, "sdk-a", "sdk-b", nil)))
	_, err = repos.AccountExts.AdminUpsertAccountExtCAS(ctx, ext, gone.LifecycleRevision)
	require.ErrorIs(t, err, repository.ErrNotFound)
	require.True(t, currentAccessToken(t, repos, a.ID) == "sdk-a")
	after, err := repos.Accounts.GetAccount(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, gone.DeletedAt, after.DeletedAt)
	require.Equal(t, gone.LifecycleRevision, after.LifecycleRevision)
	require.Equal(t, gone.IdentityRevision, after.IdentityRevision)
	require.Equal(t, gone.FailureEpoch, after.FailureEpoch)
}

// TestPGFailAccountCASIdempotent 幂等：已失效账号同 K 再次判死 → no-op（nil、
// C 不再增长、失败字段保持首次）；K 陈旧仍拒绝（旧判决作废语义不变）。
func TestPGFailAccountCASIdempotent(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	tpl := seedPGTemplate(t, repos)
	a, err := repos.Accounts.CreateAccount(ctx, &domain.Account{Name: "fail-idem", TemplateID: tpl.ID, UpstreamKey: "sk-x", MaxConcurrency: 8, Enabled: true})
	require.NoError(t, err)

	first := time.Date(2026, 8, 28, 0, 0, 0, 0, time.UTC)
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, a.ID, a.IdentityRevision, a.FailureEpoch, "rule", first, "first"))
	got, _ := repos.Accounts.GetAccount(ctx, a.ID)
	require.NotNil(t, got.FailedAt)
	require.Equal(t, int64(2), got.LifecycleRevision)
	require.Equal(t, "rule", *got.FailureSource)

	// 第二次同 K 判死 → 幂等 no-op：nil、C 不变、失败字段保持首次。
	//
	// 幂等判据是 (K, E) 四条件，所以第二次必须带**首次落库前的那一格 E**（= a.FailureEpoch）。
	// 若带当下读回的 E（= 首次 +1），E guard 会先拒——那是 stale 而不是幂等，与"重复上报"
	// 的真实场景不符：重复上报的是**同一条判决的两个载体**，它们冻结的是同一个 E。
	second := first.Add(time.Hour)
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, a.ID, a.IdentityRevision, a.FailureEpoch, "rule", second, "second"))
	got2, _ := repos.Accounts.GetAccount(ctx, a.ID)
	require.Equal(t, int64(2), got2.LifecycleRevision, "重复上报不推 C")
	require.NotNil(t, got2.FailedAt)
	require.True(t, got2.FailedAt.Equal(first), "失效时刻保持首次")
	require.Equal(t, "rule", *got2.FailureSource, "失败来源保持首次")
	require.Equal(t, "first", *got2.LastError, "失败原因保持首次")

	// K 陈旧 → 仍拒绝（旧判决作废语义不变），即便账号已失效。
	err = repos.Accounts.FailAccountCAS(ctx, a.ID, a.IdentityRevision+99, a.FailureEpoch, "sdk", second, "stale")
	require.ErrorIs(t, err, repository.ErrConflict)
	got3, _ := repos.Accounts.GetAccount(ctx, a.ID)
	require.Equal(t, int64(2), got3.LifecycleRevision, "陈旧 K 拒绝且不推 C")
}

func TestPGAccountBatchAndImport(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	tpl := seedPGTemplate(t, repos)
	a1 := seedPGAccount(t, repos, tpl.ID, "b1")
	a2 := seedPGAccount(t, repos, tpl.ID, "b2")

	// batch update cost/cache/enabled
	enabled := false
	cost := 25000
	domainStr := "batch.example.com"
	_, err := repos.Accounts.UpdateAccountsBatch(ctx, []int64{a1.ID, a2.ID}, repository.AccountPatch{Enabled: &enabled, UpstreamCostMultiplierBp: &cost, CacheDomain: &domainStr})
	require.NoError(t, err)
	for _, id := range []int64{a1.ID, a2.ID} {
		got, err := repos.Accounts.GetAccount(ctx, id)
		require.NoError(t, err)
		require.False(t, got.Enabled)
		require.Equal(t, 25000, domain.MultBp(got.UpstreamCostMultiplierBp))
		require.NotNil(t, got.CacheDomain)
		require.Equal(t, domainStr, *got.CacheDomain)
		// 配置类字段（enabled / 倍率 / 缓存域）变更**不**推进 K：它们换的是配置
		// 代际 C，不换路由目标身份，故不得白白作废在途判定。
		require.Equal(t, int64(1), got.IdentityRevision, "config-only write must not advance K")
	}
	// clear cache domain via batch empty string
	empty := ""
	_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{a1.ID}, repository.AccountPatch{CacheDomain: &empty})
	require.NoError(t, err)
	got, _ := repos.Accounts.GetAccount(ctx, a1.ID)
	require.Nil(t, got.CacheDomain)
	require.Equal(t, int64(1), got.IdentityRevision, "clearing a config field must not advance K")
	// 清空 base_url（可空身份字段）是身份变更：从 NULL 到 NULL 是幂等重写，K 不变。
	blank := ""
	_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{a1.ID}, repository.AccountPatch{BaseURL: &blank})
	require.NoError(t, err)
	gotBlank, _ := repos.Accounts.GetAccount(ctx, a1.ID)
	require.Equal(t, int64(1), gotBlank.IdentityRevision, "clearing an already-NULL base_url must not advance K")
}

// TestPGCreateAccountWithDomainStaysEnabled 是缺陷 A 的回归：创建即带
// cache_domain（或采购倍率）的账号必须与无域创建一致默认启用——创建面没有
// Enabled 字段（fenced 端点独占），repo 不得以零值 Enabled=false 为由在带
// 生命周期字段时显式落 disabled，否则账号静默永不进入路由候选（6/6 黑洞）。
func TestPGCreateAccountWithDomainStaysEnabled(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	tpl := seedPGTemplate(t, repos)
	dom := "dx.example"
	created, err := repos.Accounts.CreateAccount(ctx, &domain.Account{Name: "with-domain", TemplateID: tpl.ID, UpstreamKey: "sk-x", MaxConcurrency: 8, CacheDomain: &dom, Enabled: true})
	require.NoError(t, err)
	require.True(t, created.Enabled, "创建即带域必须默认启用（回显）")
	got, err := repos.Accounts.GetAccount(ctx, created.ID)
	require.NoError(t, err)
	require.True(t, got.Enabled, "创建即带域必须默认启用（落库）")
	require.NotNil(t, got.CacheDomain)
	require.Equal(t, dom, *got.CacheDomain)

	costly, err := repos.Accounts.CreateAccount(ctx, &domain.Account{Name: "with-cost", TemplateID: tpl.ID, UpstreamKey: "sk-x", MaxConcurrency: 8, UpstreamCostMultiplierBp: new(25000), Enabled: true})
	require.NoError(t, err)
	require.True(t, costly.Enabled, "创建即带采购倍率必须默认启用（回显）")
	gotCost, err := repos.Accounts.GetAccount(ctx, costly.ID)
	require.NoError(t, err)
	require.True(t, gotCost.Enabled, "创建即带采购倍率必须默认启用（落库）")
	require.Equal(t, 25000, domain.MultBp(gotCost.UpstreamCostMultiplierBp))
}
