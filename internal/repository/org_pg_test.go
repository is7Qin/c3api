// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// 组织政策轴（0016）的真库门禁：
//   - 两个**部分**唯一索引结构性生效（第二组织 23505 / removed 可重入 / 第二 owner 23505）；
//   - 替换语义（成员软移除 + owner 唯一 + 授予撤销）；
//   - 两个装载器的结果形状与 `disabled` 过滤；
//   - 语义 A：组织授予的私有组对成员可见、对非成员与 disabled 组织不可见。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// pgOrgFixture 一个组织 + owner 用户。
type pgOrgFixture struct {
	repos *repository.Repository
	org   *domain.Organization
	owner *domain.User
}

func newPGOrgFixture(t *testing.T) pgOrgFixture {
	t.Helper()
	repos := newPGReposShared(t)
	ctx := context.Background()
	owner, err := repos.CreateUser(ctx, &domain.User{
		Email: "org-owner@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	org, err := repos.CreateOrganization(ctx, "acme", owner.ID)
	require.NoError(t, err)
	return pgOrgFixture{repos: repos, org: org, owner: owner}
}

func (f pgOrgFixture) newUser(t *testing.T, email string) *domain.User {
	t.Helper()
	u, err := f.repos.CreateUser(context.Background(), &domain.User{
		Email: email, PasswordHash: "x", Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	return u
}

// replaceAssignments 在事务面替换授予（TxStore 面：service 的真实调用形状）。
func (f pgOrgFixture) replaceAssignments(t *testing.T, assigns []*domain.OrgGroupAssignment) []*domain.OrgGroupAssignment {
	t.Helper()
	ctx := context.Background()
	var post []*domain.OrgGroupAssignment
	require.NoError(t, f.repos.WithTx(ctx, func(tx repository.TxStore) error {
		var err error
		post, err = tx.ReplaceOrgGroupAssignments(ctx, f.org.ID, assigns)
		return err
	}))
	return post
}

// TestPGOrgMembersActiveUserUnique 一个用户同时只能在**一个**组织里 active；
// removed 行不占名额（可重新入组）。
func TestPGOrgMembersActiveUserUnique(t *testing.T) {
	f := newPGOrgFixture(t)
	ctx := context.Background()
	member := f.newUser(t, "org-member@example.com")

	_, err := f.repos.ReplaceOrgMembers(ctx, f.org.ID, f.owner.ID, []int64{f.owner.ID, member.ID})
	require.NoError(t, err)

	second, err := f.repos.CreateOrganization(ctx, "other", f.owner.ID)
	require.NoError(t, err)
	// 同一用户进第二个组织：部分唯一索引 org_members_active_user 结构性拒绝，
	// 仓储把它归一成 ErrConflict（service 的 mapRepoErr 据此映射 409——绝不能
	// 沿 raw SQL 直穿成 500）。
	_, err = f.repos.ReplaceOrgMembers(ctx, second.ID, f.owner.ID, []int64{f.owner.ID})
	require.ErrorIs(t, err, repository.ErrConflict, "owner 已在一个组织里 active ⇒ 不得再次 active 入组（409 语义）")

	// 软移除后同一用户可进第二个组织（removed 行不占名额）。
	_, err = f.repos.ReplaceOrgMembers(ctx, f.org.ID, member.ID, []int64{member.ID})
	require.NoError(t, err, "换 owner：原 owner 行标 removed")
	_, err = f.repos.ReplaceOrgMembers(ctx, second.ID, f.owner.ID, []int64{f.owner.ID})
	require.NoError(t, err, "removed 行不占 org_members_active_user 名额")
}

// TestPGOrgMembersOneOwner 一个组织同时只有一个 active owner：换 owner 时旧行必须
// 先降级（ReplaceOrgMembers 内建的三步顺序），否则会撞 org_members_one_owner。
func TestPGOrgMembersOneOwner(t *testing.T) {
	f := newPGOrgFixture(t)
	ctx := context.Background()
	member := f.newUser(t, "org-member2@example.com")

	_, err := f.repos.ReplaceOrgMembers(ctx, f.org.ID, f.owner.ID, []int64{f.owner.ID, member.ID})
	require.NoError(t, err)

	members, err := f.repos.ReplaceOrgMembers(ctx, f.org.ID, member.ID, []int64{f.owner.ID, member.ID})
	require.NoError(t, err)
	roles := map[int64]domain.OrgRole{}
	for _, m := range members {
		require.Equal(t, domain.OrgMembershipStatusActive, m.Status)
		roles[m.UserID] = m.Role
	}
	require.Equal(t, domain.OrgRoleMember, roles[f.owner.ID], "旧 owner 降为 member")
	require.Equal(t, domain.OrgRoleOwner, roles[member.ID], "新 owner 唯一")
}

// TestPGOrgReplaceGroupAssignments 授予替换：null = 授予不改价、0 = 免费，
// 装载器只收非 NULL 行；替换为空 = 清空。
func TestPGOrgReplaceGroupAssignments(t *testing.T) {
	f := newPGOrgFixture(t)
	ctx := context.Background()
	g1, err := f.repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "org-g1", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 15000,
	})
	require.NoError(t, err)
	g2, err := f.repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "org-g2", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 15000,
	})
	require.NoError(t, err)

	free := 0
	post := f.replaceAssignments(t, []*domain.OrgGroupAssignment{
		{GroupID: g1.ID}, {GroupID: g2.ID, PriceMultiplier: &free},
	})
	require.Len(t, post, 2)
	byGroup := map[int64]*int{}
	for _, a := range post {
		byGroup[a.GroupID] = a.PriceMultiplier
	}
	require.Nil(t, byGroup[g1.ID], "nil = 授予但不改价")
	require.NotNil(t, byGroup[g2.ID])
	require.Zero(t, *byGroup[g2.ID])

	mults, err := f.repos.LoadOrgGroupMultipliers(ctx)
	require.NoError(t, err)
	require.Equal(t, []domain.OrgGroupGrant{{OrgID: f.org.ID, GroupID: g2.ID, Mult: 0}}, mults,
		"0 = 免费被装载；NULL 倍率不装载（缺失 = 未设置 → 回退组默认）")

	require.Empty(t, f.replaceAssignments(t, nil), "空列表 = 清空授予")
	mults, err = f.repos.LoadOrgGroupMultipliers(ctx)
	require.NoError(t, err)
	require.Empty(t, mults)
}

// TestPGOrgSoftDeletedGroupAssignmentRing 软删组 × 组织授予的读写死环（Z1）：
//   - 组软删后，管理面读面（ListOrgGroupAssignments = GET 详情的唯一授予来源）
//     不再返回该行——否则编辑器整份回写会撞写面 getGroupLive 的 400，该组织的
//     授予永远存不了；
//   - 替换写的撤销差集读同一窄化集合 ⇒ 软删组的存量行**不被静默删除**（P3
//     对账/审计需要），替换其他组、以及纯存量场景的整份保存都成功。
func TestPGOrgSoftDeletedGroupAssignmentRing(t *testing.T) {
	f := newPGOrgFixture(t)
	ctx := context.Background()
	live, err := f.repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "org-live", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 15000,
	})
	require.NoError(t, err)
	doomed, err := f.repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "org-doomed", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 15000,
	})
	require.NoError(t, err)
	discount := 9000
	f.replaceAssignments(t, []*domain.OrgGroupAssignment{
		{GroupID: live.ID}, {GroupID: doomed.ID, PriceMultiplier: &discount},
	})
	require.NoError(t, f.repos.Groups.DeleteGroup(ctx, doomed.ID), "组软删（行保留，授予行也不清）")

	// ① 读面不返回软删组：GET 详情的授予列表因此不会把该死行带回编辑器。
	cur, err := f.repos.ListOrgGroupAssignments(ctx, f.org.ID)
	require.NoError(t, err)
	require.Len(t, cur, 1, "管理面读面只给活组的授予行（与写面资格同判据）")
	require.Equal(t, live.ID, cur[0].GroupID)

	// ② 软删组存在时替换**其他**组必须成功。
	half := 5000
	post := f.replaceAssignments(t, []*domain.OrgGroupAssignment{{GroupID: live.ID, PriceMultiplier: &half}})
	require.Len(t, post, 1)
	require.Equal(t, live.ID, post[0].GroupID)
	require.Equal(t, 5000, *post[0].PriceMultiplier)

	// ③ 纯存量场景：可见授予集为空（GET 回显空列表）时保存空列表照样成功。
	require.Empty(t, f.replaceAssignments(t, nil), "空列表 = 清空可见授予（软删组的存量行不算可见）")

	// 历史行仍在：直连行数锚定「没有被 DELETE」，billing 装载器（冻结形状、不
	// JOIN groups）是第二个观察面。
	conn := pgSharedConn(t)
	var n int
	require.NoError(t, conn.QueryRow(ctx,
		`SELECT count(*) FROM public.org_group_assignments WHERE org_id = $1 AND group_id = $2`,
		f.org.ID, doomed.ID).Scan(&n))
	require.Equal(t, 1, n, "软删组的存量授予行必须保留（P3 对账），不得被替换写静默删除")
	mults, err := f.repos.LoadOrgGroupMultipliers(ctx)
	require.NoError(t, err)
	require.Contains(t, mults, domain.OrgGroupGrant{OrgID: f.org.ID, GroupID: doomed.ID, Mult: discount})
}

// TestPGOrgLoadPolicyDisabled 装载器把 `status='active'` 折成 orgActive：组织
// disabled ⇒ orgActive=false（kill switch 与付款决议同源）。
func TestPGOrgLoadPolicyDisabled(t *testing.T) {
	f := newPGOrgFixture(t)
	ctx := context.Background()
	member := f.newUser(t, "org-member3@example.com")
	_, err := f.repos.ReplaceOrgMembers(ctx, f.org.ID, f.owner.ID, []int64{f.owner.ID, member.ID})
	require.NoError(t, err)

	policy, err := f.repos.LoadOrgPolicy(ctx)
	require.NoError(t, err)
	require.Len(t, policy[member.ID], 1, "V1 单组织：成员身份切片长度 1")
	require.Equal(t, f.org.ID, policy[member.ID][0].OrgID)
	require.True(t, policy[member.ID][0].OrgActive, "active 组织 ⇒ orgActive=true")
	require.Len(t, policy, 2, "两个 active 成员都在快照里")

	disabled := domain.OrgStatusDisabled
	_, err = f.repos.PatchOrganization(ctx, f.org.ID, nil, &disabled)
	require.NoError(t, err)

	policy, err = f.repos.LoadOrgPolicy(ctx)
	require.NoError(t, err)
	require.False(t, policy[member.ID][0].OrgActive, "disabled 组织 ⇒ orgActive=false")
}

// TestPGOrgGrantedGroupsSemanticsA 语义 A 的**唯一判据来源**（X6+X9）：
// ListOrgGrantsForUser 一条 SQL 同时给出「可见性（行存在）」与「展示倍率候选
// （倍率非 nil）」；非成员/disabled 组织都查不到。可见性 union 在 service 层
// （service.TestOrgPGListGroupsForUserSemanticsA 用真库覆盖）。
func TestPGOrgGrantedGroupsSemanticsA(t *testing.T) {
	f := newPGOrgFixture(t)
	ctx := context.Background()
	member := f.newUser(t, "org-member4@example.com")
	outsider := f.newUser(t, "org-outsider@example.com")
	privateG, err := f.repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "org-private", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 10000,
	})
	require.NoError(t, err)
	visibleOnly, err := f.repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "org-null-mult", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 10000,
	})
	require.NoError(t, err)

	_, err = f.repos.ReplaceOrgMembers(ctx, f.org.ID, f.owner.ID, []int64{f.owner.ID, member.ID})
	require.NoError(t, err)
	free := 0
	f.replaceAssignments(t, []*domain.OrgGroupAssignment{
		{GroupID: visibleOnly.ID},                      // 授予但不改价：可见、不进倍率候选
		{GroupID: privateG.ID, PriceMultiplier: &free}, // 授予 + 免费
	})

	grants, err := f.repos.ListOrgGrantsForUser(ctx, member.ID)
	require.NoError(t, err)
	require.Equal(t, []*domain.OrgGrantedGroup{
		{GroupID: privateG.ID, PriceMultiplier: &free}, // 组 id 升序：privateG 先创建
		{GroupID: visibleOnly.ID},                      // NULL 倍率保留为可见行
	}, grants, "成员经组织获得两条授予（升序；NULL 倍率保留为可见行）")

	// base 可见性（public/直接授予）不含组织授予——union 在 service 层（同一条
	// 行集的第二个投影），仓储这里不再写第二套判据。
	base, err := f.repos.ListGroupsForUser(ctx, member.ID)
	require.NoError(t, err)
	require.Empty(t, base, "组织授予不混进 base 可见性（X6：判据只有一份）")

	grants, err = f.repos.ListOrgGrantsForUser(ctx, outsider.ID)
	require.NoError(t, err)
	require.Empty(t, grants, "非成员看不到")

	// disabled ⇒ 授予整体失效（kill switch 在 JOIN 谓词里）。
	disabled := domain.OrgStatusDisabled
	_, err = f.repos.PatchOrganization(ctx, f.org.ID, nil, &disabled)
	require.NoError(t, err)
	grants, err = f.repos.ListOrgGrantsForUser(ctx, member.ID)
	require.NoError(t, err)
	require.Empty(t, grants, "组织 disabled ⇒ 授予不算")
}

// TestPGOrgLoadersDeterministicOrder 政策域装载顺序是确定性来源（X8+X17）：
//   - 授予装载必须 `ORDER BY org_id, group_id`——billing 把授予折进成员值时按
//     org 分桶、切片顺序 = 行序，没有 ORDER BY 时多授予的顺序随堆序漂移；
//   - 成员装载必须 `ORDER BY user_id, org_id`——成员身份是切片，顺序不能靠 map
//     迭代序。
//
// 构造方式：**降序**写入授予（组 id 升序创建），若 SQL 少了 ORDER BY，PG 对小表
// 通常按插入顺序返回 ⇒ 断言直接红。
func TestPGOrgLoadersDeterministicOrder(t *testing.T) {
	f := newPGOrgFixture(t)
	ctx := context.Background()
	member := f.newUser(t, "org-order@example.com")
	_, err := f.repos.ReplaceOrgMembers(ctx, f.org.ID, f.owner.ID, []int64{f.owner.ID, member.ID})
	require.NoError(t, err)

	groups := make([]*domain.Group, 0, 3)
	for i := 1; i <= 3; i++ {
		g, err := f.repos.Groups.CreateGroup(ctx, &domain.Group{
			Name: "org-order-g" + string(rune('0'+i)), Visibility: domain.GroupVisibilityPrivate,
			PriceMultiplier: 10000,
		})
		require.NoError(t, err)
		groups = append(groups, g)
	}
	free, five := 0, 5000
	// 降序写入：g3(NULL) → g2(0) → g1(5000)。写入序与 (group_id) 升序相反。
	f.replaceAssignments(t, []*domain.OrgGroupAssignment{
		{GroupID: groups[2].ID}, {GroupID: groups[1].ID, PriceMultiplier: &free}, {GroupID: groups[0].ID, PriceMultiplier: &five},
	})

	grants, err := f.repos.LoadOrgGroupMultipliers(ctx)
	require.NoError(t, err)
	require.Len(t, grants, 2, "NULL 倍率的授予不装载")
	require.Equal(t, []domain.OrgGroupGrant{
		{OrgID: f.org.ID, GroupID: groups[0].ID, Mult: 5000},
		{OrgID: f.org.ID, GroupID: groups[1].ID, Mult: 0},
	}, grants, "授予行必须按 (org_id, group_id) 升序——折进成员值的切片顺序靠它")
	again, err := f.repos.LoadOrgGroupMultipliers(ctx)
	require.NoError(t, err)
	require.Equal(t, grants, again, "两次装载逐值相同")

	policy, err := f.repos.LoadOrgPolicy(ctx)
	require.NoError(t, err)
	for uid, ms := range policy {
		require.Len(t, ms, 1, "V1 单组织：用户 %d 恰一个成员身份", uid)
	}
}

// TestPGOrgRemovedMemberFiltered 政策域装载必须过滤 `status='removed'` 的成员
// （Y2 / R5 G3）：软移除后
//   - LoadOrgPolicy 不再返回该成员（否则 disabled/kill switch 之外的旧成员会继续
//     享受组织倍率）；
//   - ListOrgGrantsForUser 不再返回该组织的授予（语义 A 的可见性/倍率候选同源失效）；
//   - 重新入组（removed 行可再激活）后恢复。
func TestPGOrgRemovedMemberFiltered(t *testing.T) {
	f := newPGOrgFixture(t)
	ctx := context.Background()
	member := f.newUser(t, "org-removed@example.com")
	g, err := f.repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "org-removed-g", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 10000,
	})
	require.NoError(t, err)
	_, err = f.repos.ReplaceOrgMembers(ctx, f.org.ID, f.owner.ID, []int64{f.owner.ID, member.ID})
	require.NoError(t, err)
	free := 0
	f.replaceAssignments(t, []*domain.OrgGroupAssignment{{GroupID: g.ID, PriceMultiplier: &free}})

	grants, err := f.repos.ListOrgGrantsForUser(ctx, member.ID)
	require.NoError(t, err)
	require.Len(t, grants, 1, "在组时可见")

	// 软移除：成员行保留（removed），但不再算成员。
	_, err = f.repos.ReplaceOrgMembers(ctx, f.org.ID, f.owner.ID, []int64{f.owner.ID})
	require.NoError(t, err)

	policy, err := f.repos.LoadOrgPolicy(ctx)
	require.NoError(t, err)
	_, ok := policy[member.ID]
	require.False(t, ok, "removed 成员不得进政策域装载")
	require.Contains(t, policy, f.owner.ID, "active 成员仍在")

	grants, err = f.repos.ListOrgGrantsForUser(ctx, member.ID)
	require.NoError(t, err)
	require.Empty(t, grants, "removed 成员不再获得组织授予（可见性与倍率一起失效）")

	// 重新入组：removed 行可再激活 ⇒ 恢复授予与装载。
	_, err = f.repos.ReplaceOrgMembers(ctx, f.org.ID, f.owner.ID, []int64{f.owner.ID, member.ID})
	require.NoError(t, err)
	policy, err = f.repos.LoadOrgPolicy(ctx)
	require.NoError(t, err)
	require.Contains(t, policy, member.ID, "重新入组后恢复")
	grants, err = f.repos.ListOrgGrantsForUser(ctx, member.ID)
	require.NoError(t, err)
	require.Len(t, grants, 1, "重新入组后授予恢复")
}
