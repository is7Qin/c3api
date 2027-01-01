// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

func loadProxySnapshot(ctx context.Context, r *repository.Repository, gid int64, full bool) ([]*domain.Account, error) {
	if full {
		groups, err := r.Groups.LoadGroupsAccounts(ctx)
		return groups[gid], err
	}
	return r.Groups.LoadGroupAccounts(ctx, gid)
}

// 账号扫描后阻塞模板扩展查询，另一连接可经真实写入口提交改绑，随后才读凭据。
func loadAcrossProxyWrite(t *testing.T, r *repository.Repository, gid int64, full bool, write func()) ([]*domain.Account, error) {
	t.Helper()
	ctx := t.Context()
	tx, err := pgSharedConn(t).Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `LOCK TABLE template_exts IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)
	type result struct {
		rows []*domain.Account
		err  error
	}
	done := make(chan result, 1)
	go func() {
		rows, err := loadProxySnapshot(ctx, r, gid, full)
		done <- result{rows, err}
	}()
	waitProxyLock(t)
	write()
	require.NoError(t, tx.Commit(ctx))
	loaded := <-done
	return loaded.rows, loaded.err
}

func TestPGMultiProxySnapshotTransferRace(t *testing.T) {
	for _, mode := range []string{"full", "group"} {
		t.Run(mode, func(t *testing.T) {
			r := newPGReposShared(t)
			ctx := t.Context()
			id, gid := seedBPSProxyAccount(t, r)
			a := seedSupplierUser(t, r, "owner-a@example.com")
			b := seedSupplierUser(t, r, "owner-b@example.com")
			p := seedPGProxyNamed(t, r, "platform")
			pa := seedPGProxyOwned(t, r, a.ID, "private-a")
			pb := seedPGProxyOwned(t, r, b.ID, "private-b")
			bind := func(owner, tail int64) {
				t.Helper()
				_, err := r.UpdateAccountsBatch(ctx, []int64{id}, repository.AccountPatch{SupplierUserID: &owner, ProxyIDs: &[]int64{p, tail}})
				require.NoError(t, err)
			}
			check := func(rows []*domain.Account, owner, tail, k int64) {
				t.Helper()
				require.Len(t, rows, 1)
				got := rows[0]
				require.Equal(t, owner, got.SupplierUserID)
				require.Equal(t, []int64{p, tail}, got.ProxyIDs())
				require.NotNil(t, got.Proxy)
				require.Equal(t, p, got.Proxy.ID)
				require.Nil(t, got.Proxy.OwnerUID)
				require.Len(t, got.AdditionalProxies, 1)
				require.NotNil(t, got.AdditionalProxies[0])
				require.Equal(t, tail, got.AdditionalProxies[0].ID)
				require.Equal(t, &owner, got.AdditionalProxies[0].OwnerUID)
				require.Equal(t, k, got.IdentityRevision)
				require.Equal(t, int64(7), got.BPSAuthEpoch)
			}
			// 转属在父行扫描后提交：本次仍是旧供应商与旧私池，下次才一起换新。
			bind(a.ID, pa)
			rows, err := loadAcrossProxyWrite(t, r, gid, mode == "full", func() { bind(b.ID, pb) })
			require.NoError(t, err)
			check(rows, a.ID, pa, 8)
			rows, err = loadProxySnapshot(ctx, r, gid, mode == "full")
			require.NoError(t, err)
			check(rows, b.ID, pb, 9)
		})
	}
}

// 即使 C 不变，每次装载也只能得到同一版本的出口、K 与 BPS 凭据代际。
func TestPGMultiProxyWriteSnapshotRace(t *testing.T) {
	r := newPGReposShared(t)
	ctx := t.Context()
	id, gid := seedBPSProxyAccount(t, r)
	a := seedPGProxyNamed(t, r, "a")
	b, err := r.Proxies.CreateProxy(ctx, createOf(domain.Proxy{Name: "b", Scheme: domain.ProxySchemeHTTP, Host: "b.example", Port: 3128, Enabled: true}))
	require.NoError(t, err)
	c, err := r.Proxies.CreateProxy(ctx, createOf(domain.Proxy{Name: "c", Scheme: domain.ProxySchemeHTTP, Host: "c.example", Port: 3128, Enabled: true}))
	require.NoError(t, err)
	check := func(rows []*domain.Account, first, tail, k, epoch int64) {
		t.Helper()
		require.Len(t, rows, 1)
		got := rows[0]
		require.Equal(t, k, got.IdentityRevision)
		require.Equal(t, epoch, got.BPSAuthEpoch)
		require.Equal(t, []int64{first, tail}, got.ProxyIDs())
		require.NotNil(t, got.Proxy)
		require.Equal(t, first, got.Proxy.ID)
		require.Nil(t, got.Proxy.OwnerUID)
		require.Len(t, got.AdditionalProxies, 1)
		require.NotNil(t, got.AdditionalProxies[0])
		require.Equal(t, tail, got.AdditionalProxies[0].ID)
		require.Nil(t, got.AdditionalProxies[0].OwnerUID)
	}
	for _, full := range []bool{true, false} {
		require.NoError(t, r.Client.Account.UpdateOneID(id).SetProxyID(a).SetAdditionalProxyIds([]int64{b}).SetIdentityRevision(7).ClearBpsAuthEpoch().Exec(ctx))
		rows, err := loadAcrossProxyWrite(t, r, gid, full, func() {
			require.NoError(t, r.Client.Account.UpdateOneID(id).SetProxyID(b).SetAdditionalProxyIds([]int64{c}).SetIdentityRevision(8).SetBpsAuthEpoch(7).Exec(ctx))
		})
		require.NoError(t, err)
		check(rows, a, b, 7, 0) // NULL 在装载投影中仍为 0。
		rows, err = loadProxySnapshot(ctx, r, gid, full)
		require.NoError(t, err)
		check(rows, b, c, 8, 7)
	}
}

func TestPGMultiProxyMissingAndCorrupt(t *testing.T) {
	r := newPGReposShared(t)
	ctx := t.Context()
	tpl := seedPGTemplateNamed(t, r, "tpl")
	g := seedPGGroup(t, r, "g")
	acc := seedPGAccount(t, r, tpl.ID, "acct")
	require.NoError(t, r.SetAccountGroups(ctx, acc.ID, []int64{g.ID}))
	p := seedPGProxyNamed(t, r, "p")
	for _, tail := range [][]int64{{999998, p}, {p, p}, {0, p}} {
		require.NoError(t, r.Client.Account.UpdateOneID(acc.ID).SetProxyID(999999).SetAdditionalProxyIds(tail).Exec(ctx))
		groups, err := r.Groups.LoadGroupsAccounts(ctx)
		require.NoError(t, err)
		rows, err := r.Groups.LoadGroupAccounts(ctx, g.ID)
		require.NoError(t, err)
		for _, members := range [][]*domain.Account{groups[g.ID], rows} {
			require.Len(t, members, 1)
			got := members[0]
			require.Nil(t, got.Proxy)
			require.Equal(t, tail, got.AdditionalProxyIDs)
			first, ok := got.FirstEnabledProxy()
			if tail[0] == 999998 {
				require.True(t, ok)
				require.Equal(t, p, first.ID)
				require.Len(t, got.AdditionalProxies, 2)
				require.Nil(t, got.AdditionalProxies[0])
			} else {
				require.False(t, ok, "corrupt bindings must not become direct or partially routable")
			}
		}
	}
	// 历史坏首项 0 不等于 SQL NULL；管理员显式清空必须修复绑定，并推进 K。
	require.NoError(t, r.Client.Account.UpdateOneID(acc.ID).SetProxyID(0).SetAdditionalProxyIds([]int64{}).Exec(ctx))
	bad, err := r.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	_, usable := bad.FirstEnabledProxy()
	require.False(t, usable)
	_, err = r.UpdateAccountsBatch(ctx, []int64{acc.ID}, repository.AccountPatch{ProxyIDs: &[]int64{}})
	require.NoError(t, err)
	fixed, err := r.GetAccount(ctx, acc.ID)
	require.NoError(t, err)
	require.Nil(t, fixed.ProxyID)
	require.Equal(t, bad.IdentityRevision+1, fixed.IdentityRevision)
}

// 装载展开的四状态矩阵（spec-proxy-pool §4.1 / §9.2 第 1 行）：**两个装载器**都必须
// 按 `proxy_id` 把 `Proxy` 展开好，且**都不决定可用性**。
//
//	状态              | ProxyID | Proxy
//	未绑定            | nil     | nil
//	绑定且可用        | id      | 非 nil,Enabled=T
//	绑定但禁用        | id      | 非 nil,Enabled=F
//	绑定但缺失/已软删 | id      | nil
//
// 可用性（enabled ∧（未绑定 ∨ 绑定可用））**不在领域对象上**：唯一派生点是 scheduler
// 的 `newSnapshotStatic` → `snapshotStatic.routable`（C2/S7 搬过去）。此前这里靠
// 「四个状态都必须 false」把"别在装载器里顺手算一个"钉死；字段没了之后这条纪律是
// **结构性的**（本层没有可写的位），故断言退化为上表四行的展开矩阵本身。
func TestPGLoadAccountsExpandsProxy(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	tpl := seedPGTemplateNamed(t, repos, "tpl-proxy-expand")
	g := seedPGGroup(t, repos, "grp-proxy-expand")

	// ① 绑定且可用：凭据一并落库，展开必须带出来（M3 的 Dial 要用）。
	boundProxy, err := repos.Proxies.CreateProxy(ctx, createOf(domain.Proxy{
		Name: "expand-bound", Scheme: domain.ProxySchemeSOCKS5H, Host: "10.9.9.9", Port: 1080,
		Username: "u-exp", Password: "p-exp", Enabled: true,
	}))
	require.NoError(t, err)
	// ② 绑定但 enabled=false：行仍存在 ⇒ Proxy 非 nil（回显/排障用），只是不可用。
	disabledProxy, err := repos.Proxies.CreateProxy(ctx, createOf(domain.Proxy{
		Name: "expand-disabled", Scheme: domain.ProxySchemeHTTP, Host: "10.9.9.8", Port: 3128,
		Enabled: true,
	}))
	require.NoError(t, err)
	cur, err := repos.Proxies.GetProxy(ctx, disabledProxy)
	require.NoError(t, err)
	cur.Enabled = false
	require.NoError(t, repos.Proxies.UpdateProxy(ctx, updateOf(cur, repository.ProxyCredential{})))
	// ③ 绑定但缺失：行被软删**而绑定未清除**。仓库的 DeleteProxy 会在同事务里
	// 解绑，所以这个状态只能由"删除解绑失败/残留窗口"（spec L6/L8）产生——测试
	// 直接改 ent 行伪造该窗口（不经 DeleteProxy，才能留住 proxy_id）。
	missingProxy := seedPGProxyNamed(t, repos, "expand-missing")

	direct := seedPGAccount(t, repos, tpl.ID, "expand-direct")
	bound := seedPGAccount(t, repos, tpl.ID, "expand-bound-acc")
	disabledBound := seedPGAccount(t, repos, tpl.ID, "expand-disabled-acc")
	missingBound := seedPGAccount(t, repos, tpl.ID, "expand-missing-acc")

	bind := func(accID, proxyID int64) {
		t.Helper()
		_, err := repos.Accounts.UpdateAccountsBatch(ctx, []int64{accID}, repository.AccountPatch{ProxyID: &proxyID})
		require.NoError(t, err)
	}
	bind(bound.ID, boundProxy)
	bind(disabledBound.ID, disabledProxy)
	bind(missingBound.ID, missingProxy)
	for _, id := range []int64{direct.ID, bound.ID, disabledBound.ID, missingBound.ID} {
		require.NoError(t, repos.Accounts.SetAccountGroups(ctx, id, []int64{g.ID}))
	}
	require.NoError(t, repos.Client.Proxy.UpdateOneID(missingProxy).SetDeletedAt(time.Now()).Exec(ctx))

	// 两个数据源：全量（LoadGroupsAccounts）与组级（LoadGroupAccounts）。
	loadFull := func(t *testing.T) map[int64]*domain.Account {
		t.Helper()
		m, err := repos.Groups.LoadGroupsAccounts(ctx)
		require.NoError(t, err)
		out := make(map[int64]*domain.Account, len(m[g.ID]))
		for _, a := range m[g.ID] {
			out[a.ID] = a
		}
		return out
	}
	loadGroup := func(t *testing.T) map[int64]*domain.Account {
		t.Helper()
		members, err := repos.Groups.LoadGroupAccounts(ctx, g.ID)
		require.NoError(t, err)
		out := make(map[int64]*domain.Account, len(members))
		for _, a := range members {
			out[a.ID] = a
		}
		return out
	}

	for _, tc := range []struct {
		loader string
		load   func(*testing.T) map[int64]*domain.Account
	}{
		{"LoadGroupsAccounts", loadFull},
		{"LoadGroupAccounts", loadGroup},
	} {
		t.Run(tc.loader, func(t *testing.T) {
			byID := tc.load(t)
			require.Len(t, byID, 4, "四个账号都要在快照里")

			// ① 未绑定 ⇒ ProxyID nil、Proxy nil。
			a := byID[direct.ID]
			require.Nil(t, a.ProxyID, "未绑定：proxy_id 为 NULL")
			require.Nil(t, a.Proxy, "未绑定：不展开")

			// ② 绑定且可用 ⇒ 展开全字段（含凭据）。
			a = byID[bound.ID]
			require.NotNil(t, a.ProxyID)
			require.Equal(t, boundProxy, *a.ProxyID)
			require.NotNil(t, a.Proxy, "绑定且可用：必须展开")
			require.Equal(t, boundProxy, a.Proxy.ID)
			require.Equal(t, domain.ProxySchemeSOCKS5H, a.Proxy.Scheme)
			require.Equal(t, "10.9.9.9", a.Proxy.Host)
			require.Equal(t, 1080, a.Proxy.Port)
			require.Equal(t, "u-exp", a.Proxy.Username)
			require.Equal(t, "p-exp", a.Proxy.Password, "展开必须带凭据（M3 的 Dial 用它）")
			require.True(t, a.Proxy.Enabled)

			// ③ 绑定但禁用 ⇒ 行仍展开（enabled=false 是可判定的回显事实）。
			a = byID[disabledBound.ID]
			require.NotNil(t, a.ProxyID)
			require.NotNil(t, a.Proxy, "禁用 ≠ 缺失：行还在，必须保留回显")
			require.Equal(t, disabledProxy, a.Proxy.ID)
			require.False(t, a.Proxy.Enabled)

			// ④ 绑定但已软删 ⇒ Proxy 留 nil（"绑定缺失"的可判定形态）。
			a = byID[missingBound.ID]
			require.NotNil(t, a.ProxyID, "残留窗口里 proxy_id 仍非空")
			require.Equal(t, missingProxy, *a.ProxyID)
			require.Nil(t, a.Proxy, "已软删 ⇒ 不展开（缺失，与未绑定靠 ProxyID 区分）")
		})
	}
}

// TestPGLoadAccountsProxySharedInstance 钉住展开后的 `*domain.Proxy` 是**同一个
// 指针**（一次全表扫描 → 一份索引 → 按 id 复用）：每个账号各自 new 一个代理对象
// 会让后续"编译事实按摘要比较"退化为按地址比较，且白白多 N 次分配。
func TestPGLoadAccountsProxySharedInstance(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	tpl := seedPGTemplateNamed(t, repos, "tpl-proxy-share")
	g := seedPGGroup(t, repos, "grp-proxy-share")
	proxyID := seedPGProxyNamed(t, repos, "share-one")

	a1 := seedPGAccount(t, repos, tpl.ID, "share-a1")
	a2 := seedPGAccount(t, repos, tpl.ID, "share-a2")
	for _, id := range []int64{a1.ID, a2.ID} {
		_, err := repos.Accounts.UpdateAccountsBatch(ctx, []int64{id}, repository.AccountPatch{ProxyID: &proxyID})
		require.NoError(t, err)
		require.NoError(t, repos.Accounts.SetAccountGroups(ctx, id, []int64{g.ID}))
	}

	m, err := repos.Groups.LoadGroupsAccounts(ctx)
	require.NoError(t, err)
	byID := map[int64]*domain.Account{}
	for _, a := range m[g.ID] {
		byID[a.ID] = a
	}
	require.Len(t, byID, 2)
	require.NotNil(t, byID[a1.ID].Proxy)
	require.Same(t, byID[a1.ID].Proxy, byID[a2.ID].Proxy, "同一代理必须共享同一个展开对象")
}
