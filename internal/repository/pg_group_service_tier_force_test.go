// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// TestPGGroupsServiceTierForceRoundtrip 钉住 groups.service_tier_force 的真实 PG
// 语义：nil → SQL NULL（ent 的 JSON 写入对 nil map 会写 JSON null，必须分设置/
// 清除）；三档对象 create/read/update 往返且模型名字节保真；UPDATE 空配置 →
// NULL（Clear 路径）；Set↔Clear 交替收敛。
func TestPGGroupsServiceTierForceRoundtrip(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	conn := pgSharedConn(t)

	rawIsNull := func(t *testing.T, groupID int64) bool {
		t.Helper()
		var isNull bool
		require.NoError(t, conn.QueryRow(ctx,
			`SELECT service_tier_force IS NULL FROM public.groups WHERE id = $1`, groupID).Scan(&isNull))
		return isNull
	}

	// nil → 创建时不调用 Set，落列 SQL NULL。
	gNil, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "tier-nil", Visibility: domain.GroupVisibilityPublic,
	})
	require.NoError(t, err)
	require.True(t, rawIsNull(t, gNil.ID), "无配置必须落 SQL NULL（不是 JSON null）")
	gotNil, err := repos.Groups.GetGroup(ctx, gNil.ID)
	require.NoError(t, err)
	require.True(t, gotNil.ServiceTierForce.IsZero())

	// 三档对象往返（点号/斜杠模型名字节保真）。
	force := domain.ServiceTierForce{
		"priority":  {"gpt-6-astra", "gpt-6.1-sol"},
		"ultrafast": {"gpt-6.2-sol", "org/model.v1"},
		"flex":      {"gpt-6-luna"},
	}
	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "tier-set", Visibility: domain.GroupVisibilityPublic, ServiceTierForce: force,
	})
	require.NoError(t, err)
	require.False(t, rawIsNull(t, g.ID), "有配置不得落 NULL")

	got, err := repos.Groups.GetGroup(ctx, g.ID)
	require.NoError(t, err)
	require.Equal(t, force, got.ServiceTierForce)
	// 列表路径同一映射。
	rows, _, err := repos.Groups.ListGroups(ctx, repository.ListQuery{})
	require.NoError(t, err)
	for _, row := range rows {
		if row.ID == g.ID {
			require.Equal(t, force, row.ServiceTierForce)
		}
	}

	// Update 全量替换。
	updated, err := repos.Groups.UpdateGroup(ctx, &domain.Group{
		ID: g.ID, Name: "tier-set", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000,
		ServiceTierForce: domain.ServiceTierForce{"flex": {"gpt-6.2-astra"}},
	})
	require.NoError(t, err)
	require.Equal(t, domain.ServiceTierForce{"flex": {"gpt-6.2-astra"}}, updated.ServiceTierForce)
	again, err := repos.Groups.GetGroup(ctx, g.ID)
	require.NoError(t, err)
	require.Equal(t, domain.ServiceTierForce{"flex": {"gpt-6.2-astra"}}, again.ServiceTierForce)

	// Update 空配置 → Clear（SQL NULL）。
	cleared, err := repos.Groups.UpdateGroup(ctx, &domain.Group{
		ID: g.ID, Name: "tier-set", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000,
		ServiceTierForce: domain.ServiceTierForce{},
	})
	require.NoError(t, err)
	require.True(t, cleared.ServiceTierForce.IsZero())
	require.True(t, rawIsNull(t, g.ID), "UPDATE 空配置必须 Clear 成 SQL NULL")

	// Set → Clear 交替：每次往返都收敛到同一形态。
	for i := 0; i < 2; i++ {
		set, err := repos.Groups.UpdateGroup(ctx, &domain.Group{
			ID: g.ID, Name: "tier-set", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000,
			ServiceTierForce: domain.ServiceTierForce{"priority": {"gpt-6-astra"}},
		})
		require.NoError(t, err)
		require.Equal(t, domain.ServiceTierForce{"priority": {"gpt-6-astra"}}, set.ServiceTierForce)
		require.False(t, rawIsNull(t, g.ID))

		clear, err := repos.Groups.UpdateGroup(ctx, &domain.Group{
			ID: g.ID, Name: "tier-set", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000,
		})
		require.NoError(t, err)
		require.True(t, clear.ServiceTierForce.IsZero())
		require.True(t, rawIsNull(t, g.ID), "第 %d 轮 Clear 必须复原 SQL NULL", i+1)
	}
}

// TestPGLoadKeysServiceTierForceMatcher 钉住 LoadKeys 的 matcher 编译与共享：
// 组有配置 → 命中/未命中；组无配置 → nil；同组多 key 共享同一枚 matcher 指针
// （require.Same，每组只编译一次）；不同组隔离。
func TestPGLoadKeysServiceTierForceMatcher(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()

	u := seedPGUser(t, repos, "tier-snap@example.com")

	forceA := domain.ServiceTierForce{
		"ultrafast": {"gpt-6.2-sol"},
		"priority":  {"gpt-6-astra"},
	}
	gA, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "tier-a", Visibility: domain.GroupVisibilityPublic, ServiceTierForce: forceA,
	})
	require.NoError(t, err)
	gB, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "tier-b", Visibility: domain.GroupVisibilityPublic,
		ServiceTierForce: domain.ServiceTierForce{"flex": {"gpt-6-luna"}},
	})
	require.NoError(t, err)
	gPlain, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "tier-plain", Visibility: domain.GroupVisibilityPublic,
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		name, raw string
		groupID   int64
	}{
		{"a1", "ck-tf-a1", gA.ID},
		{"a2", "ck-tf-a2", gA.ID},
		{"b1", "ck-tf-b1", gB.ID},
		{"plain", "ck-tf-plain", gPlain.ID},
	} {
		_, err := repos.CreateKey(ctx, &domain.Key{
			UserID: u.ID, GroupID: tc.groupID, Name: tc.name, KeyRaw: tc.raw,
			Status: domain.KeyStatusActive,
		})
		require.NoError(t, err)
	}

	keys, err := repos.Keys.LoadKeys(ctx)
	require.NoError(t, err)

	a1 := keys["ck-tf-a1"]
	require.NotNil(t, a1.ServiceTierForce)
	tier, ok := a1.ServiceTierForce.Resolve("gpt-6.2-sol")
	require.True(t, ok)
	require.Equal(t, "ultrafast", tier)
	tier, ok = a1.ServiceTierForce.Resolve("gpt-6-astra")
	require.True(t, ok)
	require.Equal(t, "priority", tier)
	_, ok = a1.ServiceTierForce.Resolve("gpt-6-luna")
	require.False(t, ok, "跨组模型不得命中（隔离）")

	// 同组多 key 共享同一枚只读 matcher（每组只编译一次）。
	require.Same(t, a1.ServiceTierForce, keys["ck-tf-a2"].ServiceTierForce,
		"同组 key 的 matcher 必须是同一枚指针")

	b1 := keys["ck-tf-b1"]
	require.NotNil(t, b1.ServiceTierForce)
	tier, ok = b1.ServiceTierForce.Resolve("gpt-6-luna")
	require.True(t, ok)
	require.Equal(t, "flex", tier)
	require.NotSame(t, a1.ServiceTierForce, b1.ServiceTierForce, "不同组 matcher 互相隔离")

	// 组无配置 → nil（热路径一次判空即走原逻辑）。
	plain := keys["ck-tf-plain"]
	require.Nil(t, plain.ServiceTierForce)
}
