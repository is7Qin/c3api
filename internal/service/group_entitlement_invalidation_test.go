// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 组资格失效契约（spec group-entitlement §4.6 / §8 W6）。
//
// 组资格由 LoadKeys 在装载期算好（KeyMeta.GroupEntitled），所以**改变判据输入**
// 的写路径必须让 auth 快照全量重载：① 本地 s.inv.Keys()（NOTIFY 自播被跳过——
// 只 publish 本地不生效）② 跨实例 publish(Change{Keys:true})。六个写路径（表
// 驱动逐条断言；变异 = 删任一处 Keys ⇒ 本条必红）：
//
//	1. SetGroupAssignments       grant/revoke 直接授予
//	2. SetUserGroups             同上（用户维度）
//	3. PatchOrganization(status) kill switch（组织授予活性）
//	4. ReplaceOrgGroupAssignments 组织授予集合
//	5. UpdateGroup               组 visibility（public ↔ private）
//	6. UpdateGroupsBatch(visibility) 批量改 visibility
//
// 反向门：name-only 批量改组仍零失效；PatchOrganization name-only 只 Multipliers
// （不发 Keys）；CreateOrganization 不发 Keys；ReplaceOrgGroupAssignments **不**
// 发 Users（成员集合未变）。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
)

// TestGroupEntitlementInvalidation 六路径的本地 inv.Keys() + 远端 Keys:true。
func TestGroupEntitlementInvalidation(t *testing.T) {
	ctx := context.Background()

	type pathCase struct {
		name string
		// setup 造夹具并返回被测写动作（记录器已在调用前清空——动作内不得有
		// 其它写路径，保证「一次操作一条 NOTIFY」的计数断言有意义）。
		setup func(t *testing.T, svc *Service, fs *fakeStore) func()
		// alsoMultipliers true = 该路径同时保留 Multipliers 位（同一条 NOTIFY）。
		alsoMultipliers bool
	}

	mkGroup := func(t *testing.T, svc *Service, name string, v domain.GroupVisibility) *domain.Group {
		t.Helper()
		g, err := svc.CreateGroup(ctx, name, "", v, nil, nil, nil)
		require.NoError(t, err)
		return g
	}

	cases := []pathCase{
		{
			name: "SetGroupAssignments（直接授予集合变化）",
			setup: func(t *testing.T, svc *Service, fs *fakeStore) func() {
				u := seedUser(t, fs, "inv-sga@example.com", 0, 0)
				g := mkGroup(t, svc, "inv-g-sga", domain.GroupVisibilityPrivate)
				return func() {
					_, _, err := svc.SetGroupAssignments(ctx, g.ID, []int64{u.ID}, nil)
					require.NoError(t, err)
				}
			},
			alsoMultipliers: true,
		},
		{
			name: "SetUserGroups（直接授予集合变化，用户维度）",
			setup: func(t *testing.T, svc *Service, fs *fakeStore) func() {
				u := seedUser(t, fs, "inv-sug@example.com", 0, 0)
				g := mkGroup(t, svc, "inv-g-sug", domain.GroupVisibilityPrivate)
				return func() {
					_, _, err := svc.SetUserGroups(ctx, u.ID, []int64{g.ID}, nil)
					require.NoError(t, err)
				}
			},
			alsoMultipliers: true,
		},
		{
			name: "PatchOrganization(status=disabled)（kill switch）",
			setup: func(t *testing.T, svc *Service, fs *fakeStore) func() {
				org, err := svc.CreateOrganization(ctx, "inv-org-status", 0)
				require.NoError(t, err)
				return func() {
					disabled := domain.OrgStatusDisabled
					_, err := svc.PatchOrganization(ctx, org.ID, nil, &disabled)
					require.NoError(t, err)
				}
			},
			alsoMultipliers: true, // 一条 NOTIFY 合并 Multipliers+Keys
		},
		{
			name: "ReplaceOrgGroupAssignments（组织授予集合）",
			setup: func(t *testing.T, svc *Service, fs *fakeStore) func() {
				org, err := svc.CreateOrganization(ctx, "inv-org-assign", 0)
				require.NoError(t, err)
				g := mkGroup(t, svc, "inv-g-org-assign", domain.GroupVisibilityPrivate)
				return func() {
					_, err := svc.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{{GroupID: g.ID}})
					require.NoError(t, err)
				}
			},
			alsoMultipliers: true,
		},
		{
			name: "UpdateGroup（visibility public→private）",
			setup: func(t *testing.T, svc *Service, fs *fakeStore) func() {
				g := mkGroup(t, svc, "inv-g-update", domain.GroupVisibilityPublic)
				return func() {
					patch := *g
					patch.Visibility = domain.GroupVisibilityPrivate
					_, err := svc.UpdateGroup(ctx, &patch)
					require.NoError(t, err)
				}
			},
			alsoMultipliers: true, // 远端 Change 既有 Multipliers:true
		},
		{
			name: "UpdateGroupsBatch(visibility)（批量改可见性）",
			setup: func(t *testing.T, svc *Service, fs *fakeStore) func() {
				g := mkGroup(t, svc, "inv-g-batch-vis", domain.GroupVisibilityPublic)
				return func() {
					priv := domain.GroupVisibilityPrivate
					err := svc.UpdateGroupsBatch(ctx, []int64{g.ID}, inputmodel.GroupPatch{Visibility: &priv})
					require.NoError(t, err)
				}
			},
			alsoMultipliers: false, // 仅 Keys 一位
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeStore()
			rec, pr := &invRecorder{}, &pubRecorder{}
			svc := &Service{store: fs, inv: rec, pub: pr, log: nil}
			write := tc.setup(t, svc, fs)
			rec.calls = nil
			pr.calls = nil

			write()

			require.GreaterOrEqual(t, rec.countKind("keys"), 1,
				"%s 必须本地调 inv.Keys()（auth 快照全量 Reload——只 publish 本地不生效）", tc.name)
			require.Equal(t, 1, pr.total(), "%s 一次操作恰一条 NOTIFY", tc.name)
			last := pr.last()
			require.NotNil(t, last)
			require.True(t, last.Keys, "%s 的 NOTIFY 必须带 Keys:true（远端实例 auth 快照重载）", tc.name)
			require.Zero(t, rec.countKind("users"), "%s 不得发 Users（成员集合未变，只组资格判据输入变了）", tc.name)
			if tc.alsoMultipliers {
				require.GreaterOrEqual(t, rec.countKind("multipliers"), 1, "%s 保留 Multipliers 失效（倍率权益同源）", tc.name)
				require.True(t, last.Multipliers, "%s 同一条 NOTIFY 合并 Multipliers 位", tc.name)
			} else {
				require.Zero(t, rec.countKind("multipliers"), "%s 不触发 Multipliers（倍率未变）", tc.name)
				require.False(t, last.Multipliers, "%s 只发 Keys 一位", tc.name)
			}
		})
	}
}

// TestGroupEntitlementInvalidationReverseGates 反向门：不改判据输入的写路径不得
// 多失效（name-only 批量改组零失效、PatchOrganization name-only 只 Multipliers、
// CreateOrganization 不发 Keys）——与 TestInvalidatorMatrix / TestBatchUpdateGroups
// 的既有断言同侧（保绿）。
func TestGroupEntitlementInvalidationReverseGates(t *testing.T) {
	ctx := context.Background()

	t.Run("UpdateGroupsBatch(name-only) ⇒ 零失效", func(t *testing.T) {
		fs := newFakeStore()
		rec, pr := &invRecorder{}, &pubRecorder{}
		svc := &Service{store: fs, inv: rec, pub: pr, log: nil}
		g, err := svc.CreateGroup(ctx, "inv-rev-batch", "", domain.GroupVisibilityPublic, nil, nil, nil)
		require.NoError(t, err)
		rec.calls = nil
		pr.calls = nil
		name := "inv-rev-batch-renamed"
		require.NoError(t, svc.UpdateGroupsBatch(ctx, []int64{g.ID}, inputmodel.GroupPatch{Name: &name}))
		require.Zero(t, rec.total(), "name-only 批量改组零失效（Keys 不发）")
		require.Zero(t, pr.total(), "name-only 批量改组零发布")
	})

	t.Run("PatchOrganization(name-only) ⇒ 只 Multipliers，不发 Keys", func(t *testing.T) {
		fs := newFakeStore()
		rec, pr := &invRecorder{}, &pubRecorder{}
		svc := &Service{store: fs, inv: rec, pub: pr, log: nil}
		org, err := svc.CreateOrganization(ctx, "inv-rev-org", 0)
		require.NoError(t, err)
		rec.calls = nil
		pr.calls = nil
		name := "inv-rev-org-renamed"
		_, err = svc.PatchOrganization(ctx, org.ID, &name, nil)
		require.NoError(t, err)
		require.Zero(t, rec.countKind("keys"), "name-only 不改变判据输入 ⇒ 不发 Keys")
		require.Equal(t, 1, rec.countKind("multipliers"), "Multipliers 照旧（invalidateOrgPolicy 不变）")
		require.Equal(t, 1, pr.total())
		last := pr.last()
		require.NotNil(t, last)
		require.True(t, last.Multipliers)
		require.False(t, last.Keys)
	})

	t.Run("CreateOrganization ⇒ 不发 Keys（无成员/无授予）", func(t *testing.T) {
		fs := newFakeStore()
		rec, pr := &invRecorder{}, &pubRecorder{}
		svc := &Service{store: fs, inv: rec, pub: pr, log: nil}
		_, err := svc.CreateOrganization(ctx, "inv-rev-create", 0)
		require.NoError(t, err)
		require.Zero(t, rec.countKind("keys"), "建组织不改变任何组资格判据输入 ⇒ 不发 Keys")
		require.Equal(t, 1, rec.countKind("multipliers"))
		require.Equal(t, 1, pr.total())
	})
}

// TestGroupEntitlementInvalidationPGVisibility 组可见性判据的**端到端**（真实
// PG；fakestore 的 UpdateGroupsBatch 忽略 Visibility ⇒ 端到端只能上 PG）：
// public 组的 key ⇒ LoadKeys 装载期算 GroupEntitled=true → UpdateGroup 转
// private ⇒ 再次 LoadKeys 变 false（撤销/转私有后本实例 Reload 即收敛）→
// UpdateGroupsBatch 批量转回 public ⇒ true。每一步都留下失效痕迹（本地
// inv.Keys() + 远端 Keys:true）。
func TestGroupEntitlementInvalidationPGVisibility(t *testing.T) {
	svc, repos, rec, pr := newBatchGroupPG(t)
	ctx := context.Background()

	u, err := repos.Users.CreateUser(ctx, &domain.User{
		Email: "pg-ent@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive, MaxConcurrency: 8,
	})
	require.NoError(t, err)
	g, err := svc.CreateGroup(ctx, "pg-ent-g", "", domain.GroupVisibilityPublic, nil, nil, nil)
	require.NoError(t, err)
	key, err := svc.CreateKey(ctx, u.ID, "pg-ent-k", g.ID, 0, 0)
	require.NoError(t, err)

	entitled := func() bool {
		t.Helper()
		m, err := repos.Keys.LoadKeys(ctx)
		require.NoError(t, err)
		meta, ok := m[key.KeyRaw]
		require.True(t, ok, "key 必须进鉴权快照")
		return meta.GroupEntitled
	}
	require.True(t, entitled(), "public 组 ⇒ LoadKeys 算 GroupEntitled=true")

	clearRecorders := func() {
		rec.mu.Lock()
		rec.calls = nil
		rec.mu.Unlock()
		pr.mu.Lock()
		pr.calls = nil
		pr.mu.Unlock()
	}

	// 单组 UpdateGroup：public → private（无授予）⇒ 组资格 false。
	clearRecorders()
	patch := *g
	patch.Visibility = domain.GroupVisibilityPrivate
	_, err = svc.UpdateGroup(ctx, &patch)
	require.NoError(t, err)
	require.False(t, entitled(), "转 private（无授予）⇒ LoadKeys 重算 false")
	require.GreaterOrEqual(t, rec.countKind("keys"), 1, "UpdateGroup 本地 inv.Keys()")
	require.GreaterOrEqual(t, pr.countKeys(), 1, "UpdateGroup 远端 Keys:true")

	// 批量 UpdateGroupsBatch：private → public ⇒ 组资格 true。
	clearRecorders()
	pub := domain.GroupVisibilityPublic
	require.NoError(t, svc.UpdateGroupsBatch(ctx, []int64{g.ID}, inputmodel.GroupPatch{Visibility: &pub}))
	require.True(t, entitled(), "批量转回 public ⇒ LoadKeys 重算 true")
	require.GreaterOrEqual(t, rec.countKind("keys"), 1, "UpdateGroupsBatch(visibility) 本地 inv.Keys()")
	require.GreaterOrEqual(t, pr.countKeys(), 1, "UpdateGroupsBatch(visibility) 远端 Keys:true")
}
