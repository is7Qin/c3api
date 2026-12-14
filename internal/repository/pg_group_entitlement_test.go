// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// 组资格装载面（spec group-entitlement §8 W2 / W2b）：
//   - TestPGLoadKeysGroupEntitled：LoadKeys 在装载期把三段判据（可见性 / 直接
//     授予 / active 组织授予）折叠成 KeyMeta.GroupEntitled（组软删 ⇒ false；
//     组织停用/成员非 active ⇒ 授予不算；撤销后再次 LoadKeys 变 false；ctx
//     取消/过期 deadline ⇒ error）。
//   - TestPGLoadKeysGroupEntitledCost：装载侧成本（2,000 key + 500 直接授予 +
//     组织折叠 1,000 行 = 200 active 成员 × 5 组织授予组 ⇒ 单次 LoadKeys
//     ≤ 500ms，实测 t.Logf）。
//
// 所有夹具经 pgtest（newPGReposShared → pgtest.Clone 私有库）；本文件不出现
// DSN 环境变量名（门 TestPGTestsReadDSNOnlyThroughPgtest）。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// entitledOf 从快照取指定 key 的组资格（缺 key 即红——证明 key 确实进了快照）。
func entitledOf(t *testing.T, m map[string]domain.KeyMeta, raw string) bool {
	t.Helper()
	meta, ok := m[raw]
	require.True(t, ok, "鉴权快照缺 key %s", raw)
	return meta.GroupEntitled
}

// TestPGLoadKeysGroupEntitled 三段判据 + 失败/降级面（W2）。
func TestPGLoadKeysGroupEntitled(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()

	// 空库（尚无任何 key）⇒ 空快照 + 无 error：`LoadKeys` 在 len(keyIDs)==0 时
	// 早返回空 map，两条授予全表查询根本不跑（无非空快照语义变化）。
	empty, err := repos.Keys.LoadKeys(ctx)
	require.NoError(t, err, "空库 LoadKeys 不得报错")
	require.NotNil(t, empty, "空库返回空 map（不是 nil）")
	require.Empty(t, empty, "空库不得凭空造出 key 元数据")

	uMain := seedPGUser(t, repos, "ent-main@example.com")
	uOff := seedPGUser(t, repos, "ent-off@example.com")
	uRemoved := seedPGUser(t, repos, "ent-removed@example.com")
	uOther := seedPGUser(t, repos, "ent-other@example.com")
	uSoft := seedPGUser(t, repos, "ent-soft@example.com")

	mkGroup := func(name string, v domain.GroupVisibility) *domain.Group {
		g, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: name, Visibility: v})
		require.NoError(t, err)
		return g
	}
	gPub := mkGroup("ent-pub", domain.GroupVisibilityPublic)
	gNone := mkGroup("ent-priv-none", domain.GroupVisibilityPrivate)
	gDirect := mkGroup("ent-priv-direct", domain.GroupVisibilityPrivate)
	gOrg := mkGroup("ent-priv-org", domain.GroupVisibilityPrivate)
	gOrgOff := mkGroup("ent-priv-org-off", domain.GroupVisibilityPrivate)
	gOrgRemoved := mkGroup("ent-priv-org-removed", domain.GroupVisibilityPrivate)
	gSoft := mkGroup("ent-priv-soft", domain.GroupVisibilityPrivate)

	mkKey := func(raw string, u *domain.User, g *domain.Group) {
		t.Helper()
		_, err := repos.CreateKey(ctx, &domain.Key{
			UserID: u.ID, GroupID: g.ID, Name: raw, KeyRaw: raw,
			Status: domain.KeyStatusActive,
		})
		require.NoError(t, err)
	}
	mkKey("ck-ent-pub", uMain, gPub)                   // public ⇒ true
	mkKey("ck-ent-none", uMain, gNone)                 // private 无授予 ⇒ false
	mkKey("ck-ent-direct", uMain, gDirect)             // private + 直接授予 ⇒ true
	mkKey("ck-ent-org", uMain, gOrg)                   // private + active 组织授予 ⇒ true
	mkKey("ck-ent-org-off", uOff, gOrgOff)             // 组织稍后停用 ⇒ false
	mkKey("ck-ent-org-removed", uRemoved, gOrgRemoved) // 成员稍后移出 ⇒ false
	mkKey("ck-ent-soft", uSoft, gSoft)                 // 组软删（即使已授予）⇒ false

	// 直接授予（一组一用户；含软删组的授予行——授予过也不授权）。
	require.NoError(t, repos.GrantGroup(ctx, gDirect.ID, uMain.ID))
	require.NoError(t, repos.GrantGroup(ctx, gSoft.ID, uSoft.ID))

	// 组织授予三套：orgA（active，uMain active 成员）→ gOrg；
	// orgOff（uOff active 成员 → 稍后 disabled）→ gOrgOff；
	// orgC（uRemoved 成员 → 稍后移出）→ gOrgRemoved。
	mkOrg := func(name string, owner *domain.User, grp *domain.Group) *domain.Organization {
		t.Helper()
		// created_by 有 FK → 必须是真的 user id（0 在 PG 上撞外键 ⇒ ErrConflict）。
		org, err := repos.CreateOrganization(ctx, name, owner.ID)
		require.NoError(t, err)
		_, err = repos.ReplaceOrgMembers(ctx, org.ID, owner.ID, []int64{owner.ID})
		require.NoError(t, err)
		_, err = repos.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{{GroupID: grp.ID}})
		require.NoError(t, err)
		return org
	}
	mkOrg("ent-org-a", uMain, gOrg)
	orgOff := mkOrg("ent-org-off", uOff, gOrgOff)
	orgC := mkOrg("ent-org-c", uRemoved, gOrgRemoved)

	m, err := repos.Keys.LoadKeys(ctx)
	require.NoError(t, err)
	require.True(t, entitledOf(t, m, "ck-ent-pub"), "public 组 ⇒ true")
	require.False(t, entitledOf(t, m, "ck-ent-none"), "private 无授予 ⇒ false")
	require.True(t, entitledOf(t, m, "ck-ent-direct"), "private + 直接授予 ⇒ true")
	require.True(t, entitledOf(t, m, "ck-ent-org"), "private + active 组织授予（成员 active + 组织 active）⇒ true")
	require.True(t, entitledOf(t, m, "ck-ent-org-off"), "组织仍 active（停用前对照）⇒ true")
	require.True(t, entitledOf(t, m, "ck-ent-org-removed"), "成员仍 active（移出前对照）⇒ true")
	require.True(t, entitledOf(t, m, "ck-ent-soft"), "软删前已授予（对照）⇒ true")

	// 组织停用（kill switch）⇒ 授予不算。
	disabled := domain.OrgStatusDisabled
	_, err = repos.PatchOrganization(ctx, orgOff.ID, nil, &disabled)
	require.NoError(t, err)
	// 成员移出组织（status='removed'，非 active）⇒ 授予不算。
	_, err = repos.ReplaceOrgMembers(ctx, orgC.ID, uOther.ID, []int64{uOther.ID})
	require.NoError(t, err)
	// 组软删 ⇒ 即使已直接授予也 false。
	require.NoError(t, repos.Groups.DeleteGroup(ctx, gSoft.ID))

	m2, err := repos.Keys.LoadKeys(ctx)
	require.NoError(t, err)
	require.False(t, entitledOf(t, m2, "ck-ent-org-off"), "组织 disabled ⇒ false")
	require.False(t, entitledOf(t, m2, "ck-ent-org-removed"), "成员非 active ⇒ false")
	require.False(t, entitledOf(t, m2, "ck-ent-soft"), "组软删 ⇒ false（即使已授予）")
	require.True(t, entitledOf(t, m2, "ck-ent-org"), "其它判据不受影响（组织授予）")
	require.True(t, entitledOf(t, m2, "ck-ent-direct"), "其它判据不受影响（直接授予）")
	require.True(t, entitledOf(t, m2, "ck-ent-pub"), "其它判据不受影响（public）")

	// 撤销直接授予 ⇒ 再次 LoadKeys 变 false（判据输入每次装载重算，不是缓存）。
	require.NoError(t, repos.RevokeGroup(ctx, gDirect.ID, uMain.ID))
	m3, err := repos.Keys.LoadKeys(ctx)
	require.NoError(t, err)
	require.False(t, entitledOf(t, m3, "ck-ent-direct"), "撤销授予后再次 LoadKeys ⇒ false")
	require.True(t, entitledOf(t, m3, "ck-ent-org"), "撤销直接授予不影响组织授予判定")

	// ctx 取消 ⇒ LoadKeys 返回 error（fail-safe：Auth.Reload 保留旧快照承担）。
	// 注：本实现先扫 key id（IDs(ctx) 首扫），取消/过期在这一步就返回；两条新
	// 批量查询的失败分支同为 `return nil, err` 形状（代码审查覆盖，见报告）。
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = repos.Keys.LoadKeys(cctx)
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled, "ctx 取消必须返回 error，不得返回半份快照")

	// 已过期 deadline（第二形态，同语义）。
	dctx, dcancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer dcancel()
	_, err = repos.Keys.LoadKeys(dctx)
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// TestPGLoadKeysGroupEntitledCost 装载侧成本预算（W2b）：2,000 key + 500 直接
// 授予 + 组织授予 ⇒ 单次 LoadKeys ≤ 500ms（实测值 t.Logf）。夹具本身走批量
// raw SQL（逐条 CreateKey 只会让夹具变成瓶颈，测的就不是 LoadKeys 了）。
func TestPGLoadKeysGroupEntitledCost(t *testing.T) {
	repos := newPGReposShared(t)
	pool := pgSharedPool(t)
	ctx := context.Background()

	u := seedPGUser(t, repos, "cost@example.com")
	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "cost-g", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)

	// 2,000 key（同组同用户；单语句 generate_series）。
	_, err = pool.Exec(ctx, `INSERT INTO public."keys"
		(user_id, group_id, name, key_raw, status, max_concurrency, quota, quota_used, updated_at, created_at)
		SELECT $1, $2, 'cost-k-' || i, 'ck-cost-' || i, 'active', 0, 0, 0, now(), now()
		FROM generate_series(1, 2000) AS i`, u.ID, g.ID)
	require.NoError(t, err)

	// 500 直接授予：5 个私有组 × 100 个用户（单语句造用户 + 单语句造授予行）。
	privGroups := make([]*domain.Group, 0, 5)
	for i := range 5 {
		pg, err := repos.Groups.CreateGroup(ctx, &domain.Group{
			Name: "cost-priv-" + string(rune('a'+i)), Visibility: domain.GroupVisibilityPrivate,
		})
		require.NoError(t, err)
		privGroups = append(privGroups, pg)
	}
	_, err = pool.Exec(ctx, `INSERT INTO public."users"
		(email, password_hash, role, status, max_concurrency, balance, created_at, updated_at)
		SELECT 'cost-u-' || i || '@example.com', 'x', 'user', 'active', 0, 0, now(), now()
		FROM generate_series(1, 100) AS i`)
	require.NoError(t, err)
	tag, err := pool.Exec(ctx, `INSERT INTO public.group_assignments (group_id, user_id, created_at)
		SELECT g.id, usr.id, now()
		FROM (SELECT id FROM public."groups" WHERE name LIKE 'cost-priv-%' AND deleted_at IS NULL) g
		CROSS JOIN (SELECT id FROM public.users WHERE email LIKE 'cost-u-%') usr`)
	require.NoError(t, err)
	require.Equal(t, int64(500), tag.RowsAffected(), "夹具：5 组 × 100 用户 = 500 条直接授予")

	// 组织折叠维：1 个 active 组织 + 200 个 active 成员 × 5 个组织授予组 = 1,000
	// 行折叠（`loadOrgGrantPairsSQL` 的行数 ∝ active 成员 × 组织授予数；不是
	// N+1、不随 key 数增长——1,000 行是这段折叠在成本口径里的全部体量）。
	// 成员是独立用户（与上面 500 条直接授予的用户不重叠）⇒ 直接授予 500 行 +
	// 组织折叠 1,000 行，两集合互不相交。
	org, err := repos.CreateOrganization(ctx, "cost-org", u.ID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO public."users"
		(email, password_hash, role, status, max_concurrency, balance, created_at, updated_at)
		SELECT 'cost-org-u-' || i || '@example.com', 'x', 'user', 'active', 0, 0, now(), now()
		FROM generate_series(1, 200) AS i`)
	require.NoError(t, err)
	tag, err = pool.Exec(ctx, `INSERT INTO public.org_members (org_id, user_id, role, status)
		SELECT $1, usr.id, 'member', 'active' FROM public.users usr WHERE usr.email LIKE 'cost-org-u-%'`, org.ID)
	require.NoError(t, err)
	require.Equal(t, int64(200), tag.RowsAffected(), "夹具：200 个 active 组织成员")
	_, err = repos.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{
		{GroupID: privGroups[0].ID}, {GroupID: privGroups[1].ID}, {GroupID: privGroups[2].ID},
		{GroupID: privGroups[3].ID}, {GroupID: privGroups[4].ID},
	})
	require.NoError(t, err)

	// 组织授予必须真的落进快照：取一个 active 成员，给 5 个组织授予组各绑一个 key
	// （否则「1,000 行折叠」只是没人消费的夹具）。
	var orgMember int64
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT id FROM public.users WHERE email = 'cost-org-u-1@example.com'`).Scan(&orgMember))
	_, err = pool.Exec(ctx, `INSERT INTO public."keys"
		(user_id, group_id, name, key_raw, status, max_concurrency, quota, quota_used, updated_at, created_at)
		SELECT $1, g.id, 'cost-org-k-' || g.name, 'ck-cost-org-' || g.name, 'active', 0, 0, 0, now(), now()
		FROM public."groups" g WHERE g.name LIKE 'cost-priv-%' AND g.deleted_at IS NULL`, orgMember)
	require.NoError(t, err)

	start := time.Now()
	m, err := repos.Keys.LoadKeys(ctx)
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.Len(t, m, 2005, "2,000 key + 5 个组织授予组 key 全进快照")
	require.True(t, m["ck-cost-1"].GroupEntitled, "public 组 key ⇒ GroupEntitled true")
	for _, pg := range privGroups {
		require.True(t, m["ck-cost-org-"+pg.Name].GroupEntitled,
			"组织成员对组织授予组 %s 的 key ⇒ GroupEntitled true（1,000 行折叠被消费）", pg.Name)
	}
	t.Logf("LoadKeys 实测：2,000 keys + 500 direct assignments + 组织折叠 1,000 行（200 active 成员 × 5 授予组）= %s（预算 500ms）", elapsed)
	require.LessOrEqual(t, elapsed, 500*time.Millisecond,
		"W2b 装载预算：单次 LoadKeys ≤ 500ms（实测 %s）", elapsed)
}
