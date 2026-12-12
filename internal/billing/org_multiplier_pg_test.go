// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

// **真库对拍门**（X6，spec §6/K5）：billing 的倍率快照查表与 domain 纯函数参考
// 实现在真实 PostgreSQL 资源上逐值相等。三层 precedence 的三个来源都从库里读：
//   - 用户覆盖：group_assignments.price_multiplier（非 NULL）；
//   - 组织授予：org_group_assignments（active 成员 + active 组织）；
//   - 组默认：groups.price_multiplier。
// 覆盖 user > org > group、org 授予 0（免费）、nil（授予不改价）、无组织成员。

import (
	"context"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
	// 数据层测试钩子（pgtest 的 build-time 注册；见 pgrepo/AGENTS.md）。
	_ "github.com/is7qin/c3api/internal/testsupport/pgtest/pgrepo"
)

// newOrgPGRepos 真实仓储（组织政策轴三表 + 组/用户表都在模板库里）。
func newOrgPGRepos(t *testing.T) *repository.Repository {
	t.Helper()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithPG(context.Background(),
		entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	return repos
}

// TestOrgMultiplierParityPG 真库对拍：同一 (user, group) 上
// billing.EffectiveMultiplier == domain.EffectiveMultiplier(参考候选) == 参考期望值。
func TestOrgMultiplierParityPG(t *testing.T) {
	ctx := context.Background()
	repos := newOrgPGRepos(t)

	owner, err := repos.CreateUser(ctx, &domain.User{
		Email: "parity-owner@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	member, err := repos.CreateUser(ctx, &domain.User{
		Email: "parity-member@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	outsider, err := repos.CreateUser(ctx, &domain.User{
		Email: "parity-outsider@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)

	gOrg, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "parity-g-org", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 15000,
	})
	require.NoError(t, err)
	gDefault, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "parity-g-default", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 12000,
	})
	require.NoError(t, err)

	org, err := repos.CreateOrganization(ctx, "parity", owner.ID)
	require.NoError(t, err)
	_, err = repos.ReplaceOrgMembers(ctx, org.ID, owner.ID, []int64{owner.ID, member.ID})
	require.NoError(t, err)
	orgMult := 5000
	free := 0
	// 组织授予：gOrg = ×0.5；gDefault = 0（免费）。
	_, err = repos.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{
		{GroupID: gOrg.ID, PriceMultiplier: &orgMult},
		{GroupID: gDefault.ID, PriceMultiplier: &free},
	})
	require.NoError(t, err)

	// 用户覆盖：owner 在 gOrg 上覆盖 0（免费优先于组织授予）。
	require.NoError(t, repos.GrantGroup(ctx, gOrg.ID, owner.ID))
	require.NoError(t, repos.SetAssignmentMultiplier(ctx, gOrg.ID, owner.ID, &free))

	bal := NewBalances(repos, nil)
	require.NoError(t, bal.ReloadMultipliers(ctx))

	// 参考期望值从**库内三个事实源**独立重建（不复用 billing 快照）。
	referenceWant := func(userID, groupID int64) int {
		assignments, err := repos.ListAssignmentsByUser(ctx, userID)
		require.NoError(t, err)
		for _, a := range assignments {
			if a.GroupID == groupID && a.PriceMultiplier != nil {
				return *a.PriceMultiplier
			}
		}
		grants, err := repos.ListOrgGrantsForUser(ctx, userID)
		require.NoError(t, err)
		for _, g := range grants {
			if g.GroupID == groupID && g.PriceMultiplier != nil {
				return *g.PriceMultiplier
			}
		}
		group, err := repos.GetGroup(ctx, groupID)
		require.NoError(t, err)
		return group.PriceMultiplier
	}
	// 参考候选：把库内事实装成 domain.MultiplierCandidates（用户层用早退表达，
	// 与 K5 同形）。
	referenceCandidates := func(userID, groupID int64) domain.MultiplierCandidates {
		// 用户层在 billing 是早退（K5）：本参考只在没有用户覆盖时使用，故候选
		// 只装 org/group 两层。
		var c domain.MultiplierCandidates
		grants, err := repos.ListOrgGrantsForUser(ctx, userID)
		require.NoError(t, err)
		for _, g := range grants {
			if g.GroupID == groupID && g.PriceMultiplier != nil {
				c.OrgMult, c.OrgSet = *g.PriceMultiplier, true
				break
			}
		}
		group, err := repos.GetGroup(ctx, groupID)
		require.NoError(t, err)
		c.GroupMult, c.GroupSet = group.PriceMultiplier, true
		return c
	}
	hasUserOverride := func(userID, groupID int64) (int, bool) {
		assignments, err := repos.ListAssignmentsByUser(ctx, userID)
		require.NoError(t, err)
		for _, a := range assignments {
			if a.GroupID == groupID && a.PriceMultiplier != nil {
				return *a.PriceMultiplier, true
			}
		}
		return 0, false
	}

	for _, u := range []*domain.User{owner, member, outsider} {
		for _, g := range []*domain.Group{gOrg, gDefault} {
			want := referenceWant(u.ID, g.ID)
			got := bal.EffectiveMultiplier(u.ID, g.ID)
			require.Equal(t, want, got, "billing 快照 vs 库内事实 (user=%d group=%d)", u.ID, g.ID)

			if userVal, ok := hasUserOverride(u.ID, g.ID); ok {
				require.Equal(t, userVal, got, "用户覆盖优先 (user=%d group=%d)", u.ID, g.ID)
				continue
			}
			require.Equal(t, domain.EffectiveMultiplier(referenceCandidates(u.ID, g.ID)), got,
				"domain 参考实现 vs billing 快照 (user=%d group=%d)", u.ID, g.ID)
		}
	}

	// 方格覆盖说明（数值由此断言钉住，避免「全 10000 也能过」）：
	require.Equal(t, 0, bal.EffectiveMultiplier(member.ID, gDefault.ID), "org 授予 0 = 免费")
	require.Equal(t, 5000, bal.EffectiveMultiplier(member.ID, gOrg.ID), "org 授予 ×0.5")
	require.Equal(t, 0, bal.EffectiveMultiplier(owner.ID, gOrg.ID), "用户覆盖 0 优先于 org 授予")
	require.Equal(t, 12000, bal.EffectiveMultiplier(outsider.ID, gDefault.ID), "无组织 ⇒ 组默认")
}
