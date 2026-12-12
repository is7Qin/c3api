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
