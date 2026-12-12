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
