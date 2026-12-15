// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestListGroupsForUserSubscriptionGrant 用户可见组列表的**订阅分支**（E1 评审 B 的
// M1 / lead 裁决①）：订阅授予的私有组必须出现在 `/api/user/groups` 里，否则「请求期
// 硬判据放行、用户却选不到」（键页选择器与 `/api/user/models` 的按组模型面都从这份
// 列表派生）。
//
// 判据与请求期硬判据同一句话（`grantingSubscription` → `domain.EffectiveSubscriptionStatus`
// → `domain.SubscriptionGrantsEntitlement`）：
//   - active / grace（存储 status 仍 active、period_end 已过 + auto_renew）⇒ 可见；
//   - purchase-pending（待支付）/ admin-pending（排期未到）/ expired（存储 status 仍
//     active）/ canceled（存储 active + canceled_at）/ 存储终态行 ⇒ 不可见；
//   - 组软删 ⇒ 即使订阅在授予期也不可见（软删行由本层过滤：`GetGroupsByIDs` 按 id
//     存在即返回，订阅授予的组 id 没有经过 org 授予 SQL 的软删过滤）；
//   - 无订阅 ⇒ 空列表（零额外行为）。
func TestListGroupsForUserSubscriptionGrant(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	type fixture struct {
		svc  *Service
		fs   *fakeStore
		user *domain.User
		g    *domain.Group
	}
	newFixture := func(t *testing.T) *fixture {
		t.Helper()
		fs := newFakeStore()
		svc := &Service{store: fs, inv: &invRecorder{}, pub: &pubRecorder{}}
		u, err := fs.CreateUser(ctx, &domain.User{
			Email: "visible-groups@example.com", Role: domain.RoleUser, Status: domain.UserStatusActive,
		})
		require.NoError(t, err)
		g, err := fs.CreateGroup(ctx, &domain.Group{
			Name: "sub-visible-priv", Visibility: domain.GroupVisibilityPrivate,
		})
		require.NoError(t, err)
		return &fixture{svc: svc, fs: fs, user: u, g: g}
	}
	seed := func(f *fixture, mut func(*domain.Subscription)) {
		t.Helper()
		groupID := f.g.ID
		sub := domain.Subscription{
			UserID: f.user.ID, GroupID: &groupID,
			Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
			StartedAt: now.Add(-48 * time.Hour), PeriodEnd: now.Add(48 * time.Hour),
			ConcurrencyFloor: 50,
		}
		if mut != nil {
			mut(&sub)
		}
		seedFakeSubscription(t, f.fs, sub)
	}
	visible := func(t *testing.T, f *fixture) []int64 {
		t.Helper()
		groups, orgMult, err := f.svc.ListGroupsForUser(ctx, f.user.ID)
		require.NoError(t, err)
		require.Empty(t, orgMult, "订阅授予不带倍率 ⇒ 不进 org 倍率候选")
		return visibleGroupIDs(groups)
	}

	t.Run("active 授予的私有组可见", func(t *testing.T) {
		f := newFixture(t)
		seed(f, nil)
		require.Equal(t, []int64{f.g.ID}, visible(t, f),
			"active 订阅的 group_id 必须进可见组列表（用户目录 / 键页选择器）")
	})

	t.Run("grace ⇒ 可见（存储 status 仍 active、period_end 已过 + auto_renew）", func(t *testing.T) {
		f := newFixture(t)
		seed(f, func(s *domain.Subscription) {
			s.PeriodEnd = now.Add(-time.Hour)
			s.AutoRenew = true
			s.GraceDays = 3
		})
		require.Equal(t, []int64{f.g.ID}, visible(t, f), "grace 只保留权益 ⇒ 仍可见")
	})

	denied := []struct {
		name string
		mut  func(*domain.Subscription)
	}{
		{"purchase pending（待支付）", func(s *domain.Subscription) {
			s.Source = domain.SubscriptionSourcePurchase
			s.Status = domain.SubscriptionStatusPending
			s.StartedAt = now.Add(-time.Hour) // 存储 status=pending、started_at 已过：不得算 active
		}},
		{"admin pending（排期未到）", func(s *domain.Subscription) {
			s.Status = domain.SubscriptionStatusPending
			s.StartedAt = now.Add(48 * time.Hour)
			s.PeriodEnd = now.Add(30 * 24 * time.Hour)
		}},
		{"expired（存储 status 仍 active、period_end 已过、不续费）", func(s *domain.Subscription) {
			s.PeriodEnd = now.Add(-time.Hour)
		}},
		{"canceled（存储 active + canceled_at）", func(s *domain.Subscription) {
			canceledAt := now.Add(-time.Hour)
			s.CanceledAt = &canceledAt
		}},
		{"canceled（存储终态，不在候选集）", func(s *domain.Subscription) {
			s.Status = domain.SubscriptionStatusCanceled
		}},
		{"expired（存储终态，不在候选集）", func(s *domain.Subscription) {
			s.Status = domain.SubscriptionStatusExpired
		}},
	}
	for _, tc := range denied {
		t.Run(tc.name+" ⇒ 不可见", func(t *testing.T) {
			f := newFixture(t)
			seed(f, tc.mut)
			require.Empty(t, visible(t, f), "不授予期 ⇒ 组不进可见列表（与请求期硬判据一致）")
		})
	}

	t.Run("纯额度套餐（group_id 为空）⇒ 无组可见", func(t *testing.T) {
		f := newFixture(t)
		seed(f, func(s *domain.Subscription) { s.GroupID = nil })
		require.Empty(t, visible(t, f))
	})

	t.Run("无订阅 ⇒ 空列表", func(t *testing.T) {
		f := newFixture(t)
		require.Empty(t, visible(t, f))
	})

	t.Run("组软删 ⇒ 即使订阅在授予期也不可见", func(t *testing.T) {
		f := newFixture(t)
		seed(f, nil)
		deletedAt := now
		// 软删落在「库内」行上（CreateGroup 返回的是入参指针，库内是副本）。
		f.fs.groups[f.g.ID].DeletedAt = &deletedAt
		require.Empty(t, visible(t, f),
			"软删组不可见（订阅授予的组 id 未经 org 授予 SQL 的软删过滤 ⇒ 本层必须丢）")
	})
}

// TestListGroupsForUserSubscriptionDedupe 同一组被多个来源命中时只出现一次，且两个来源
// 的缺失组补取走**同一次** `GetGroupsByIDs`（org + 订阅合并成一批，不是每来源一条）：
// 这条形状是「订阅分支接进既有 union」与「再叠一层查询」的分界。
//
// 订阅**读的次数**同样钉住：每次 `ListGroupsForUser` 恰一次
// `GetActiveSubscriptionByUser`（`grantingSubscription` 单点）。计数包装 `subFetchCounter`
// 让「改成逐组读订阅的 N+1」必红——那条走法在可见性用例里仍然全绿，只有次数能抓住。
//
// 一个用户只有 ≤1 行活跃订阅（`subscriptions_one_active_user`），所以用例按用户拆：
// userA 的订阅组同时是组织授予组（两来源同组），userB 的订阅组是 public 组（已在
// base 列表里）。
func TestListGroupsForUserSubscriptionDedupe(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	fs := newFakeStore()
	fs.fakeStoreOrgs.ensure()
	counter := &groupFetchCounter{fakeStore: fs}
	subs := &subFetchCounter{groupFetchCounter: counter}
	svc := &Service{store: subs, inv: &invRecorder{}, pub: &pubRecorder{}}

	newUser := func(email string) *domain.User {
		u, err := fs.CreateUser(ctx, &domain.User{
			Email: email, Role: domain.RoleUser, Status: domain.UserStatusActive,
		})
		require.NoError(t, err)
		return u
	}
	pub := mustGroup(t, fs, "dedupe-pub", domain.GroupVisibilityPublic)
	orgOwned := mustGroup(t, fs, "dedupe-org", domain.GroupVisibilityPrivate)
	orgSub := mustGroup(t, fs, "dedupe-org-sub", domain.GroupVisibilityPrivate)

	userA := newUser("dedupe-a@example.com")
	mult := 0
	fs.orgs[7] = &domain.Organization{ID: 7, Name: "dedupe-org", Status: domain.OrgStatusActive}
	fs.orgMembers[7] = []*domain.OrgMember{{
		OrgID: 7, UserID: userA.ID, Role: domain.OrgRoleMember, Status: domain.OrgMembershipStatusActive,
	}}
	fs.orgAssigns[7] = []*domain.OrgGroupAssignment{
		{GroupID: orgSub.ID},                           // 组织授予 + 订阅授予（同一组）
		{GroupID: orgOwned.ID, PriceMultiplier: &mult}, // 组织授予 + 倍率
	}
	seedGrantingSub(t, fs, userA.ID, orgSub.ID, now)

	groups, orgMult, err := svc.ListGroupsForUser(ctx, userA.ID)
	require.NoError(t, err)
	requireNoDuplicate(t, visibleGroupIDs(groups))
	require.ElementsMatch(t, []int64{pub.ID, orgOwned.ID, orgSub.ID}, visibleGroupIDs(groups),
		"四个来源的并集：public + 组织授予 + 订阅授予（订阅组与组织组同 id 时只出现一次）")
	require.Equal(t, map[int64]int{orgOwned.ID: 0}, orgMult,
		"倍率候选只来自组织授予（订阅不带倍率）；orgSub 的 nil 倍率不进候选")
	require.Equal(t, 1, counter.count(), "两个来源的缺失组必须合并成一次批量取组")
	require.Equal(t, 1, subs.subCalls(),
		"订阅只读一次（`grantingSubscription` 单点）；逐组读订阅的 N+1 会让这里 >1")
	require.ElementsMatch(t, []int64{orgOwned.ID, orgSub.ID}, counter.batch(0),
		"一次 ID IN 覆盖 org 授予与订阅授予的缺失组")

	// userB 的订阅组是 public 组：已在 base 列表里 ⇒ 不重复、也不额外取组。
	userB := newUser("dedupe-b@example.com")
	seedGrantingSub(t, fs, userB.ID, pub.ID, now)
	groups, orgMult, err = svc.ListGroupsForUser(ctx, userB.ID)
	require.NoError(t, err)
	require.Equal(t, []int64{pub.ID}, visibleGroupIDs(groups), "public + 订阅同组 ⇒ 只出现一次")
	require.Empty(t, orgMult)
	require.Equal(t, 1, counter.count(), "订阅组已在 base 列表 ⇒ 不触发批量取组")
	require.Equal(t, 2, subs.subCalls(), "每次 ListGroupsForUser 恰读一次订阅（本用例第二次调用）")
}

// seedGrantingSub 种一条授予期的订阅行（fake 的 `GetActiveSubscriptionByUser` 取
// id 最大的一行，与真库「每用户 ≤1 行活跃订阅」同形状）。
func seedGrantingSub(t *testing.T, fs *fakeStore, userID, groupID int64, now time.Time) {
	t.Helper()
	seedFakeSubscription(t, fs, domain.Subscription{
		UserID: userID, GroupID: &groupID,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
		StartedAt: now.Add(-48 * time.Hour), PeriodEnd: now.Add(48 * time.Hour),
	})
}

// mustGroup 建一个组（可见性显式给出）。
func mustGroup(t *testing.T, fs *fakeStore, name string, vis domain.GroupVisibility) *domain.Group {
	t.Helper()
	g, err := fs.CreateGroup(context.Background(), &domain.Group{Name: name, Visibility: vis})
	require.NoError(t, err)
	return g
}

// requireNoDuplicate 断言 id 列表没有重复项（多来源命中去重）。
func requireNoDuplicate(t *testing.T, ids []int64) {
	t.Helper()
	seen := make(map[int64]int, len(ids))
	for _, id := range ids {
		seen[id]++
	}
	for id, n := range seen {
		require.Equal(t, 1, n, "组 %d 出现了 %d 次（多来源命中必须去重）", id, n)
	}
}

// groupFetchCounter 包装 fakeStore 记录 `GetGroupsByIDs` 的调用次数与批量内容
// （结构断言：缺失组的补取只有一次）。
type groupFetchCounter struct {
	*fakeStore
	mu      sync.Mutex
	calls   int
	batches [][]int64
}

func (c *groupFetchCounter) GetGroupsByIDs(ctx context.Context, ids []int64) ([]*domain.Group, error) {
	c.mu.Lock()
	c.calls++
	c.batches = append(c.batches, append([]int64(nil), ids...))
	c.mu.Unlock()
	return c.fakeStore.GetGroupsByIDs(ctx, ids)
}

func (c *groupFetchCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *groupFetchCounter) batch(i int) []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i >= len(c.batches) {
		return nil
	}
	return c.batches[i]
}

// subFetchCounter 在组取数计数器之上再记 `GetActiveSubscriptionByUser` 的调用次数
// （结构断言：订阅授予作为第四来源也只读一次，不是逐组重读）。
type subFetchCounter struct {
	*groupFetchCounter
	mu       sync.Mutex
	subReads int
}

func (c *subFetchCounter) GetActiveSubscriptionByUser(ctx context.Context, userID int64) (*domain.Subscription, error) {
	c.mu.Lock()
	c.subReads++
	c.mu.Unlock()
	return c.groupFetchCounter.GetActiveSubscriptionByUser(ctx, userID)
}

func (c *subFetchCounter) subCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.subReads
}

// visibleGroupIDs 取组 id 列表（列表顺序在无批量补取时取决于仓储返回顺序，故断言用集合）。
func visibleGroupIDs(groups []*domain.Group) []int64 {
	out := make([]int64, 0, len(groups))
	for _, g := range groups {
		out = append(out, g.ID)
	}
	return out
}
