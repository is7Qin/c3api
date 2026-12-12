// SPDX-License-Identifier: AGPL-3.0-or-later

package service

// 组织替换写的**并发真库**门禁（X4）：两个会话按相反顺序替换同一对成员行时
// 不得 ABBA 死锁（40P01 ⇒ handler 500）。修复点就在本包的入口排序
// （normalizeOrgUserIDs / normalizeOrgAssignments）：所有事务按同一全序加锁。
// 删掉任一处的排序，本用例以 `deadlock detected` 收场。

import (
	"context"
	"sync"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/pgretry"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// newOrgPGService 造一个「真实仓储 + 最小 Service」：组织写面只用到 store/inv/log，
// inv 用既有测试替身（本用例断言的是事务并发，不是失效广播）。
func newOrgPGService(t *testing.T) (*Service, *repository.Repository) {
	t.Helper()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithPG(context.Background(),
		entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	return &Service{store: repos, inv: &invRecorder{}}, repos
}

// TestOrgPGConcurrentReplaceReversedOrderNoDeadlock 反序并发替换同一对成员：
// 两侧都必须成功（入口排序后按同一顺序加锁），任何 40P01 都是回归。
func TestOrgPGConcurrentReplaceReversedOrderNoDeadlock(t *testing.T) {
	ctx := context.Background()
	s, repos := newOrgPGService(t)
	owner, err := repos.CreateUser(ctx, &domain.User{
		Email: "org-race-owner@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	member, err := repos.CreateUser(ctx, &domain.User{
		Email: "org-race-member@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	org, err := s.CreateOrganization(ctx, "race", owner.ID)
	require.NoError(t, err)

	for round := 0; round < 20; round++ {
		start := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		for _, order := range [][]int64{{owner.ID, member.ID}, {member.ID, owner.ID}} {
			order := order
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := s.ReplaceOrgMembers(ctx, org.ID, owner.ID, order)
				errs <- err
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err, "第 %d 轮：反序并发替换同一对成员必须都成功（入口排序缺失 ⇒ 40P01）", round)
		}
	}

	_, members, _, err := s.GetOrganization(ctx, org.ID)
	require.NoError(t, err)
	require.Len(t, members, 2, "组织行/成员列表不变")
}

// TestOrgPGListGroupsForUserSemanticsA 语义 A 的展示面合并（X6+X9+X10）：
//   - 组织授予的**私有**组经同一条 org 授予查询进入可见组列表（成员可见、非成员不可见）；
//   - 同一次调用的 orgMult 候选只含非 NULL 倍率（nil = 授予但不改价 → 回退组默认）；
//   - 组织 disabled ⇒ 组与候选一起消失（kill switch 同源）；
//   - 授予组不在 base 列表时走 GetGroupsByIDs 批量取组（N+1 已消除）。
func TestOrgPGListGroupsForUserSemanticsA(t *testing.T) {
	ctx := context.Background()
	s, repos := newOrgPGService(t)
	newUser := func(email string) *domain.User {
		u, err := repos.CreateUser(ctx, &domain.User{
			Email: email, PasswordHash: "x", Role: domain.RoleUser, Status: domain.UserStatusActive,
		})
		require.NoError(t, err)
		return u
	}
	owner := newUser("org-display-owner@example.com")
	member := newUser("org-display-member@example.com")
	outsider := newUser("org-display-outsider@example.com")

	gFree, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "org-display-free", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 15000,
	})
	require.NoError(t, err)
	gKeep, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "org-display-keep", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 15000,
	})
	require.NoError(t, err)
	org, err := s.CreateOrganization(ctx, "display", owner.ID)
	require.NoError(t, err)
	_, err = s.ReplaceOrgMembers(ctx, org.ID, owner.ID, []int64{owner.ID, member.ID})
	require.NoError(t, err)
	free := 0
	_, err = s.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{
		{GroupID: gKeep.ID},                         // 授予但不改价 → 可见、无倍率候选
		{GroupID: gFree.ID, PriceMultiplier: &free}, // 授予 + 免费
	})
	require.NoError(t, err)

	groups, orgMult, err := s.ListGroupsForUser(ctx, member.ID)
	require.NoError(t, err)
	require.Len(t, groups, 2, "两个组织授予的私有组都可见（成员本无 public/直接授予）")
	require.Equal(t, gFree.ID, groups[0].ID, "返回按组 id 升序（批量取组后排序）")
	require.Equal(t, gKeep.ID, groups[1].ID)
	require.Equal(t, map[int64]int{gFree.ID: 0}, orgMult,
		"候选只含非 NULL 倍率：gFree=0（免费）、gKeep=nil（授予不改价，回退组默认）")

	groups, orgMult, err = s.ListGroupsForUser(ctx, outsider.ID)
	require.NoError(t, err)
	require.Empty(t, groups, "非成员看不到组织授予的私有组")
	require.Empty(t, orgMult)

	disabled := domain.OrgStatusDisabled
	_, err = s.PatchOrganization(ctx, org.ID, nil, &disabled)
	require.NoError(t, err)
	groups, orgMult, err = s.ListGroupsForUser(ctx, member.ID)
	require.NoError(t, err)
	require.Empty(t, groups, "组织 disabled ⇒ 授予的私有组不可见")
	require.Empty(t, orgMult)
}

// seedOrgPGUser 建一个 active 用户（并发用例共用）。
func seedOrgPGUser(t *testing.T, repos *repository.Repository, email string) *domain.User {
	t.Helper()
	u, err := repos.CreateUser(context.Background(), &domain.User{
		Email: email, PasswordHash: "x", Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	return u
}

// mustSucceedConcurrently 并发跑 n 个写入并断言：**没有任何一个以 PG 事务级冲突
// （40P01/55P03）收场**，且返回值只有 nil 或 service.ErrConflict（重试兜底耗尽）。
// 组织行锁生效时应全部为 nil；万一兜底重试也耗尽，409 是可接受的上界（绝不 500）。
func mustSucceedConcurrently(t *testing.T, what string, fns []func() error) []error {
	t.Helper()
	start := make(chan struct{})
	errs := make([]error, len(fns))
	var wg sync.WaitGroup
	for i, fn := range fns {
		i, fn := i, fn
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = fn()
		}()
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		require.False(t, pgretry.IsRetryableTxErr(err),
			"%s：第 %d 路仍以事务级冲突（40P01/55P03）收场 ⇒ 组织行锁未生效", what, i)
		if err != nil {
			require.ErrorIs(t, err, ErrConflict,
				"%s：第 %d 路错误必须是 409 语义（可重试冲突耗尽），实际 %v", what, i, err)
		}
	}
	return errs
}

// TestOrgPGConcurrentReplaceDifferentMemberSets 同组织、**不同成员集合**并发替换：
// 两个事务的行集不同（交集只有 owner），逐行加锁的先后会成环（R4 实测 238/300 次
// 40P01）。组织行锁把它们串行化 ⇒ 20 轮 ×2 路零事务级冲突。
func TestOrgPGConcurrentReplaceDifferentMemberSets(t *testing.T) {
	ctx := context.Background()
	s, repos := newOrgPGService(t)
	owner := seedOrgPGUser(t, repos, "race-set-owner@example.com")
	m1 := seedOrgPGUser(t, repos, "race-set-m1@example.com")
	m2 := seedOrgPGUser(t, repos, "race-set-m2@example.com")
	org, err := s.CreateOrganization(ctx, "race-member-sets", owner.ID)
	require.NoError(t, err)

	for round := 0; round < 20; round++ {
		fns := []func() error{
			func() error {
				_, err := s.ReplaceOrgMembers(ctx, org.ID, owner.ID, []int64{owner.ID, m1.ID})
				return err
			},
			func() error {
				_, err := s.ReplaceOrgMembers(ctx, org.ID, owner.ID, []int64{owner.ID, m2.ID})
				return err
			},
		}
		mustSucceedConcurrently(t, "不同成员集合并发替换", fns)
	}
}

// TestOrgPGConcurrentReplaceDifferentAssignmentSets 同组织、不同授予集合并发替换。
func TestOrgPGConcurrentReplaceDifferentAssignmentSets(t *testing.T) {
	ctx := context.Background()
	s, repos := newOrgPGService(t)
	owner := seedOrgPGUser(t, repos, "race-asg-owner@example.com")
	org, err := s.CreateOrganization(ctx, "race-assignment-sets", owner.ID)
	require.NoError(t, err)
	g1, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "race-asg-g1", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 10000,
	})
	require.NoError(t, err)
	g2, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "race-asg-g2", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 10000,
	})
	require.NoError(t, err)
	free := 0
	for round := 0; round < 20; round++ {
		fns := []func() error{
			func() error {
				_, err := s.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{
					{GroupID: g1.ID, PriceMultiplier: &free},
				})
				return err
			},
			func() error {
				_, err := s.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{
					{GroupID: g2.ID},
				})
				return err
			},
		}
		mustSucceedConcurrently(t, "不同授予集合并发替换", fns)
	}
}

// TestOrgPGConcurrentReplaceCrossOrganizations 跨组织并发替换：锁不同 organizations
// 行 ⇒ 互不阻塞，两路都成功（锁粒度不能退化成全库串行）。
func TestOrgPGConcurrentReplaceCrossOrganizations(t *testing.T) {
	ctx := context.Background()
	s, repos := newOrgPGService(t)
	ownerA := seedOrgPGUser(t, repos, "race-cross-owner-a@example.com")
	ownerB := seedOrgPGUser(t, repos, "race-cross-owner-b@example.com")
	orgA, err := s.CreateOrganization(ctx, "race-cross-a", ownerA.ID)
	require.NoError(t, err)
	orgB, err := s.CreateOrganization(ctx, "race-cross-b", ownerB.ID)
	require.NoError(t, err)
	for round := 0; round < 10; round++ {
		fns := []func() error{
			func() error {
				_, err := s.ReplaceOrgMembers(ctx, orgA.ID, ownerA.ID, []int64{ownerA.ID})
				return err
			},
			func() error {
				_, err := s.ReplaceOrgMembers(ctx, orgB.ID, ownerB.ID, []int64{ownerB.ID})
				return err
			},
		}
		mustSucceedConcurrently(t, "跨组织并发替换", fns)
	}
}

// TestOrgPGSoftDeletedGroupAssignmentRing 管理面读写死环的端到端真库回归（Z1）：
// 组被软删后，编辑器回显来源（GetOrganization）不再带回该授予行，因此整份保存
// （前端三连写的最后一步：PUT group-assignments）成功——修复前该行会被回写、
// 写面 getGroupLive 判 400，管理员连与该组无关的授予变更都存不了；而 PATCH+
// members 可能已先落库（半保存态）。软删组的存量行原地保留（P3 对账）。
func TestOrgPGSoftDeletedGroupAssignmentRing(t *testing.T) {
	ctx := context.Background()
	s, repos := newOrgPGService(t)
	owner := seedOrgPGUser(t, repos, "org-softdel-owner@example.com")
	org, err := s.CreateOrganization(ctx, "softdel", owner.ID)
	require.NoError(t, err)
	_, err = s.ReplaceOrgMembers(ctx, org.ID, owner.ID, []int64{owner.ID})
	require.NoError(t, err)
	live, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "org-softdel-live", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 15000,
	})
	require.NoError(t, err)
	doomed, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "org-softdel-doomed", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 15000,
	})
	require.NoError(t, err)
	discount := 8000
	_, err = s.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{
		{GroupID: live.ID}, {GroupID: doomed.ID, PriceMultiplier: &discount},
	})
	require.NoError(t, err)
	require.NoError(t, repos.Groups.DeleteGroup(ctx, doomed.ID))

	// ① GET 详情（编辑器预填的唯一来源）不回显软删组。
	_, _, assigns, err := s.GetOrganization(ctx, org.ID)
	require.NoError(t, err)
	require.Len(t, assigns, 1, "GET 不得回显软删组的存量授予行")
	require.Equal(t, live.ID, assigns[0].GroupID)

	// ② 软删组存在时，保存与它无关的授予成功。
	half := 5000
	post, err := s.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{
		{GroupID: live.ID, PriceMultiplier: &half},
	})
	require.NoError(t, err, "软删组存在时整份保存必须成功（否则该组织的授予永远存不了）")
	require.Len(t, post, 1)
	require.Equal(t, live.ID, post[0].GroupID)

	// ③ 纯存量场景：可见授予集为空时保存空列表成功。
	post, err = s.ReplaceOrgGroupAssignments(ctx, org.ID, nil)
	require.NoError(t, err)
	require.Empty(t, post)

	// 历史行保留：billing 装载器（冻结形状）仍能看见该授予（键随组删不可达，但行
	// 是 P3 对账依据）。
	mults, err := repos.LoadOrgGroupMultipliers(ctx)
	require.NoError(t, err)
	require.Contains(t, mults, domain.OrgGroupGrant{OrgID: org.ID, GroupID: doomed.ID, Mult: discount})
}
