// SPDX-License-Identifier: AGPL-3.0-or-later
package repository_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

func seedBPSProxyAccount(t *testing.T, repos *repository.Repository) (int64, int64) {
	t.Helper()
	tpl := u39CreateTemplate(t, repos, "bps-egress", credential.TypeBPS, domain.FormatOpenAIResponses)
	id := u39CreateAccount(t, repos, tpl.ID, "bps-egress")
	u39InsertExt(t, pgSharedConn(t), u39ExtRow{AccountID: id, Type: credential.TypeBPS, Identity: u39BPSIdentity("initial"),
		OAuthToken: "at", OAuthRefresh: "rt", Email: "bps@example.com", CodexAccountID: "bps-1"})
	require.NoError(t, repos.Client.Account.UpdateOneID(id).SetIdentityRevision(7).Exec(t.Context()))
	g := seedPGGroup(t, repos, "bps-egress")
	require.NoError(t, repos.SetAccountGroups(t.Context(), id, []int64{g.ID}))
	return id, g.ID
}

func TestPGBPSAuthEpoch(t *testing.T) {
	r := newPGReposShared(t)
	ctx := t.Context()
	id, gid := seedBPSProxyAccount(t, r)
	a := seedPGProxyNamed(t, r, "a")
	b, err := r.Proxies.CreateProxy(ctx, createOf(domain.Proxy{Name: "b", Scheme: domain.ProxySchemeHTTP, Host: "second.example", Port: 3128, Enabled: true}))
	require.NoError(t, err)
	patch := func(p repository.AccountPatch) {
		t.Helper()
		_, err := r.UpdateAccountsBatch(ctx, []int64{id}, p)
		require.NoError(t, err)
	}
	check := func(k, epoch int64) int64 {
		t.Helper()
		row, err := r.Client.Account.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, k, row.IdentityRevision)
		if epoch == 0 {
			require.Nil(t, row.BpsAuthEpoch)
		} else {
			require.Equal(t, &epoch, row.BpsAuthEpoch)
		}
		return row.LifecycleRevision
	}
	check(7, 0)
	patch(repository.AccountPatch{ProxyID: &a})
	check(8, 7)
	patch(repository.AccountPatch{ProxyIDs: &[]int64{a, b}, Name: new("renamed")})
	check(9, 7)
	patch(repository.AccountPatch{Name: new("C-only")})
	c := check(9, 7)
	cred, err := r.GetOwnedAccountCredential(ctx, id)
	require.NoError(t, err)
	require.Equal(t, int64(9), cred.IdentityRevision)
	require.Equal(t, int64(7), cred.BPSAuthEpoch)
	all, err := r.Groups.LoadGroupsAccounts(ctx)
	require.NoError(t, err)
	group, err := r.Groups.LoadGroupAccounts(ctx, gid)
	require.NoError(t, err)
	for _, rows := range [][]*domain.Account{all[gid], group} {
		require.Len(t, rows, 1)
		got := rows[0]
		require.Equal(t, []int64{a, b}, got.ProxyIDs())
		require.Len(t, got.AdditionalProxies, 1)
		require.Equal(t, b, got.AdditionalProxies[0].ID)
		require.Equal(t, int64(9), got.IdentityRevision)
		require.Equal(t, int64(7), got.BPSAuthEpoch)
	}
	ext, err := r.GetOwnedAccountExt(ctx, id)
	require.NoError(t, err)
	_, err = r.AdminUpsertAccountExtCAS(ctx, ext, c)
	require.NoError(t, err)
	c = check(9, 7) // 幂等凭据写只动 C，不能丢掉此前冻结的代际。
	ext.CodexOAuthRefreshToken = new("rt2")
	require.NoError(t, r.AdminReimportAccountExtCAS(ctx, ext, c, nil))
	check(10, 0)
	patch(repository.AccountPatch{ProxyIDs: &[]int64{a}})
	c = check(11, 10)
	require.NoError(t, r.Proxies.DeleteProxy(ctx, a))
	require.Equal(t, c+1, check(12, 10))
	ext.CodexOAuthRefreshToken = new("rt3")
	_, err = r.AdminUpsertAccountExtCAS(ctx, ext, c+1)
	require.NoError(t, err)
	check(13, 0)
	patch(repository.AccountPatch{ProxyID: &b})
	check(14, 13)
	alt := u39CreateTemplate(t, r, "alt", credential.TypeBPS, domain.FormatOpenAIResponses)
	patch(repository.AccountPatch{TemplateID: &alt.ID, ProxyID: new(int64(0))})
	check(15, 0)
}

// seedPGTemplateNamed 建指定名的模板（accounts.template_id 有外键，必先建；
// 模板名唯一，故表驱动的每个子用例用自己的模板名）。
func seedPGTemplateNamed(t *testing.T, repos *repository.Repository, name string) *domain.Template {
	t.Helper()
	tpl, err := repos.Templates.CreateTemplate(context.Background(), &domain.Template{
		Name: name, BaseURL: "https://u/v1",
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	return tpl
}

// fieldPatchForSpec 为声明表的一行构造"单独改这一个字段"的补丁。新值恒与种子
// 不同（否则首次写入即幂等，身份类行的 K 断言被掏空）。default 分支直接失败：
// 声明表新增字段而此处未补分支时，测试必须失败而不是静默跳过（与 ChangedFields
// 完备门同构）。
func fieldPatchForSpec(t *testing.T, repos *repository.Repository, spec domain.AccountFieldSpec) repository.AccountPatch {
	t.Helper()
	switch spec.Field {
	case domain.FieldName:
		return repository.AccountPatch{Name: new("renamed-" + spec.Name)}
	case domain.FieldTemplateID:
		alt := seedPGTemplateNamed(t, repos, "tpl-alt-"+spec.Name)
		return repository.AccountPatch{TemplateID: &alt.ID}
	case domain.FieldBaseURL:
		return repository.AccountPatch{BaseURL: new("https://acc-" + spec.Name + ".example.com")}
	case domain.FieldUpstreamKey:
		return repository.AccountPatch{UpstreamKey: new("sk-rotated-" + spec.Name)}
	case domain.FieldMaxConcurrency:
		return repository.AccountPatch{MaxConcurrency: new(16)}
	case domain.FieldGroupIDs:
		g := seedPGGroup(t, repos, "g-"+spec.Name)
		return repository.AccountPatch{GroupIDs: &[]int64{g.ID}}
	case domain.FieldEnabled:
		return repository.AccountPatch{Enabled: new(false)}
	case domain.FieldCacheDomain:
		return repository.AccountPatch{CacheDomain: new("cache-" + spec.Name + ".example")}
	case domain.FieldUpstreamCostMultiplier:
		return repository.AccountPatch{UpstreamCostMultiplierBp: new(25000)}
	case domain.FieldSupplierUserID:
		owner := seedPGUserRole(t, repos, "owner-"+spec.Name, domain.RoleSupplier)
		return repository.AccountPatch{SupplierUserID: &owner.ID}
	case domain.FieldProxyID:
		id := seedPGProxyNamed(t, repos, "proxy-"+spec.Name)
		return repository.AccountPatch{ProxyID: &id}
	default:
		t.Fatalf("declared field %q has no patch constructor: add one, do not skip", spec.Name)
		return repository.AccountPatch{}
	}
}

// idempotentPatchForSpec 按读回的账号行构造"同值再写"补丁：每个字段都取当前
// 落库值（可空字段 nil 即传 nil，也就是"不变"；ChangedFields 把它判为无变更）。
func idempotentPatchForSpec(spec domain.AccountFieldSpec, got *domain.Account, groups []int64) repository.AccountPatch {
	switch spec.Field {
	case domain.FieldName:
		return repository.AccountPatch{Name: &got.Name}
	case domain.FieldTemplateID:
		return repository.AccountPatch{TemplateID: &got.TemplateID}
	case domain.FieldBaseURL:
		return repository.AccountPatch{BaseURL: got.BaseURL}
	case domain.FieldUpstreamKey:
		return repository.AccountPatch{UpstreamKey: &got.UpstreamKey}
	case domain.FieldMaxConcurrency:
		return repository.AccountPatch{MaxConcurrency: &got.MaxConcurrency}
	case domain.FieldGroupIDs:
		return repository.AccountPatch{GroupIDs: &groups}
	case domain.FieldEnabled:
		return repository.AccountPatch{Enabled: &got.Enabled}
	case domain.FieldCacheDomain:
		return repository.AccountPatch{CacheDomain: got.CacheDomain}
	case domain.FieldUpstreamCostMultiplier:
		return repository.AccountPatch{UpstreamCostMultiplierBp: got.UpstreamCostMultiplierBp}
	case domain.FieldSupplierUserID:
		if got.SupplierUserID == 0 {
			return repository.AccountPatch{}
		}
		uid := got.SupplierUserID
		return repository.AccountPatch{SupplierUserID: &uid}
	case domain.FieldProxyID:
		// nil = 直连 = 不变（传 nil 即不变）；非 nil = 同值重写。
		return repository.AccountPatch{ProxyID: got.ProxyID}
	default:
		return repository.AccountPatch{}
	}
}

// TestPGAccountFieldPatchAdvancesGeneration 是逐字段表驱动：遍历字段声明表
// （domain.AccountFieldSpecs，账号写面的唯一事实来源）的每一行，单独 PATCH
// 该字段，断言配置代际 C +1。身份类字段真变时身份代际 K +1，非身份字段真变
// 时 K 不变；随后同值再写一遍，断言只推进 C、不额外推进 K。
//
// 遍历范围就是"类为配置或身份的字段"的全集：声明表只含这两类，运行时拥有的
// 三个字段与生成只读的 K 都不在表里，故不在此列（用声明表的 Identity 分类判
// 断，不手写字段清单）。
//
// "静态快照被更新"的一半由调度器侧的静态键逐字段子用例覆盖（每个配置或身份
// 字段改了就换键），本包不再重复实现快照断言，只钉住代际推进。
//
// 真实 PostgreSQL 基座（PG 测试 DSN 未设则跳过）。
func TestPGAccountFieldPatchAdvancesGeneration(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	specs := domain.AccountFieldSpecs()
	require.NotEmpty(t, specs, "field declaration table must not be empty")
	for _, spec := range specs {
		t.Run(spec.Name, func(t *testing.T) {
			tpl := seedPGTemplateNamed(t, repos, "tpl-"+spec.Name)
			acc, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
				Name: "seed", TemplateID: tpl.ID, UpstreamKey: "sk-seed",
				MaxConcurrency: 8, Enabled: true,
			})
			require.NoError(t, err)
			require.Equal(t, int64(1), acc.LifecycleRevision)
			require.Equal(t, int64(1), acc.IdentityRevision)

			// 1) 单独 PATCH 该字段：C 必 +1；K 按声明表的身份分类推进。
			_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{acc.ID}, fieldPatchForSpec(t, repos, spec))
			require.NoError(t, err)
			after, err := repos.Accounts.GetAccount(ctx, acc.ID)
			require.NoError(t, err)
			require.Equal(t, int64(2), after.LifecycleRevision, "patching %q must advance C", spec.Name)
			wantK := int64(1)
			if spec.Identity {
				wantK = 2
			}
			require.Equal(t, wantK, after.IdentityRevision, "patching %q: identity field must advance K, config field must not", spec.Name)

			// 2) 幂等重写（同值再写）：C 再 +1，K 不动。
			var groups []int64
			if spec.Field == domain.FieldGroupIDs {
				groups, err = repos.Accounts.GetAccountGroups(ctx, acc.ID)
				require.NoError(t, err)
			}
			_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{acc.ID}, idempotentPatchForSpec(spec, after, groups))
			require.NoError(t, err)
			idem, err := repos.Accounts.GetAccount(ctx, acc.ID)
			require.NoError(t, err)
			require.Equal(t, int64(3), idem.LifecycleRevision, "idempotent rewrite of %q must still advance C", spec.Name)
			require.Equal(t, wantK, idem.IdentityRevision, "idempotent rewrite of %q must not advance K", spec.Name)
		})
	}
}
