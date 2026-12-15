// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestUpsertKeyMetaGroupEntitled 本实例生产者（spec group-entitlement §8 W4）：
// upsertKeyMetaInMemory 的三个调用点把组资格写进增量鉴权快照——
//   - CreateKey 私有组已授予 ⇒ 快照 GroupEntitled=true（首次请求即放行，不等
//     60s auth-sync 兜底；proxy 的请求期判据就是读这一个 bool）；
//   - UpdateKey **仅改名**（老的非授权 key）⇒ 不 400、快照保持 false（不得改调
//     checkGroupEligible 把改名叫成改组校验）；
//   - UpdateKey 改到已授予组 ⇒ true；
//   - RotateKey 非授权 key ⇒ false（轮换不拒绝，只写 false 快照）。
func TestUpsertKeyMetaGroupEntitled(t *testing.T) {
	fs := newFakeStore()
	keys := &fakeKeyRegistrar{}
	svc := &Service{store: fs, inv: &invRecorder{}, keys: keys, pub: &pubRecorder{}, log: nil}
	ctx := context.Background()

	user, err := fs.CreateUser(ctx, &domain.User{
		Email: "ent@example.com", Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	pub, err := fs.CreateGroup(ctx, &domain.Group{Name: "ent-pub", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)
	granted, err := fs.CreateGroup(ctx, &domain.Group{Name: "ent-priv-granted", Visibility: domain.GroupVisibilityPrivate})
	require.NoError(t, err)
	ungranted, err := fs.CreateGroup(ctx, &domain.Group{Name: "ent-priv-none", Visibility: domain.GroupVisibilityPrivate})
	require.NoError(t, err)
	fs.assign[granted.ID] = []int64{user.ID} // 直接授予（唯一判据来源同 fakestore_org）

	// ① CreateKey 私有组已授予 ⇒ 快照 GroupEntitled=true。
	created, err := svc.CreateKey(ctx, user.ID, "k-granted", granted.ID, 0, 0)
	require.NoError(t, err)
	require.NotZero(t, created.ID)
	meta := keys.lastMeta()
	require.NotNil(t, meta)
	require.True(t, meta.GroupEntitled, "CreateKey 已授予私有组 ⇒ 快照 GroupEntitled=true（首请放行）")
	require.Equal(t, granted.ID, meta.GroupID)

	// ② CreateKey 私有组未授予 ⇒ 400（既有可选性校验行为不变：groupEntitled 复用）。
	_, err = svc.CreateKey(ctx, user.ID, "k-none", ungranted.ID, 0, 0)
	require.ErrorIs(t, err, ErrGroupNotEligible)
	require.ErrorIs(t, err, ErrInvalidInput, "未授予私有组 ⇒ 400")

	// ③ UpdateKey 仅改名（老的非授权 key）：不 400，快照保持 false。
	old, err := svc.CreateKey(ctx, user.ID, "k-old", pub.ID, 0, 0)
	require.NoError(t, err)
	// 模拟存量非授权 key：key 行落在未授予私有组（本切片之前建的 key / 授予被
	// 撤销后尚未 Reload 收敛的形态）——只动 fakeStore 的 key 行。
	fs.keys[old.ID].GroupID = ungranted.ID
	name := "k-old-renamed"
	updated, err := svc.UpdateKey(ctx, user.ID, old.ID, &name, nil, nil, nil, nil)
	require.NoError(t, err, "仅改名不得因组未授权而 400（老 key 保命到 Reload 收敛）")
	require.Equal(t, "k-old-renamed", updated.Name)
	meta = keys.lastMeta()
	require.NotNil(t, meta)
	require.False(t, meta.GroupEntitled, "未改组 ⇒ 按当前组重算：未授予 ⇒ false")
	require.Equal(t, ungranted.ID, meta.GroupID)

	// ④ UpdateKey 改到已授予组 ⇒ true（改组走 checkGroupEligible 已过）。
	target := granted.ID
	updated, err = svc.UpdateKey(ctx, user.ID, old.ID, nil, nil, nil, nil, &target)
	require.NoError(t, err)
	require.Equal(t, granted.ID, updated.GroupID)
	meta = keys.lastMeta()
	require.NotNil(t, meta)
	require.True(t, meta.GroupEntitled, "改到已授予私有组 ⇒ GroupEntitled=true")
	require.Equal(t, granted.ID, meta.GroupID)

	// ⑤ RotateKey 非授权 key ⇒ false（不拒绝轮换，只写 false 快照）。
	rot, err := svc.CreateKey(ctx, user.ID, "k-rot", pub.ID, 0, 0)
	require.NoError(t, err)
	fs.keys[rot.ID].GroupID = ungranted.ID
	_, err = svc.RotateKey(ctx, user.ID, rot.ID)
	require.NoError(t, err, "非授权 key 轮换不拒绝（旧明文已替换为新明文）")
	meta = keys.lastMeta()
	require.NotNil(t, meta)
	require.False(t, meta.GroupEntitled, "RotateKey 未授权组 ⇒ GroupEntitled=false")
	require.Equal(t, ungranted.ID, meta.GroupID)
}

// seedFakeSubscription 在 fakeStore 里种一条订阅行（不走 service 的写路径——本用例
// 只测判据与快照，不测写面；写面的失效由 group_entitlement_invalidation_test.go 的
// PG 矩阵承担）。
func seedFakeSubscription(t *testing.T, fs *fakeStore, s domain.Subscription) *domain.Subscription {
	t.Helper()
	fs.fakeSubState.seq++
	cp := s
	cp.ID = fs.fakeSubState.seq
	fs.subs[cp.ID] = &cp
	return &cp
}

// TestUpsertKeyMetaSubscriptionEntitlement 订阅授予是组资格的**第四输入**（spec
// subscription-entitlement §4.2 / E1-4）：service 侧判据（`groupEntitled`）与装载期
// 折叠（repository.LoadKeys）必须同一句话——所以本用例逐格钉住：
//
//   - 状态面：active / grace（存储 status 仍 active）授予；purchase-pending（待支付）、
//     admin-pending（排期未到）、expired（存储 status 仍 active）、canceled（canceled_at）、
//     组软删 ⇒ 不授予；
//   - 并发 floor：**语义 max、0=∞**（users=10+floor=50 ⇒ 50；users=0 ⇒ 0；
//     floor<users ⇒ users；无订阅 ⇒ users）；
//   - 订阅读在 public 短路**之前**（public 组 + 订阅 floor ⇒ 快照 UserMaxConc 已抬）；
//   - 三个写路径（CreateKey / UpdateKey / RotateKey）写出的快照都带同一个 floor；
//   - 建私有组 key **首请即放行**（快照 GroupEntitled=true，不等 Reload）。
func TestUpsertKeyMetaSubscriptionEntitlement(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	past, future := now.Add(-48*time.Hour), now.Add(48*time.Hour)

	type fixture struct {
		svc  *Service
		fs   *fakeStore
		keys *fakeKeyRegistrar
		user *domain.User
		g    *domain.Group
	}
	newFixture := func(t *testing.T, maxConc int) *fixture {
		t.Helper()
		fs := newFakeStore()
		keys := &fakeKeyRegistrar{}
		svc := &Service{store: fs, inv: &invRecorder{}, keys: keys, pub: &pubRecorder{}, log: nil}
		u, err := fs.CreateUser(ctx, &domain.User{
			Email: "sub-ent@example.com", Role: domain.RoleUser,
			Status: domain.UserStatusActive, MaxConcurrency: maxConc,
		})
		require.NoError(t, err)
		g, err := fs.CreateGroup(ctx, &domain.Group{
			Name: "sub-ent-g", Visibility: domain.GroupVisibilityPrivate,
		})
		require.NoError(t, err)
		return &fixture{svc: svc, fs: fs, keys: keys, user: u, g: g}
	}
	granting := func(f *fixture, mut func(*domain.Subscription)) *domain.Subscription {
		groupID := f.g.ID
		sub := domain.Subscription{
			UserID: f.user.ID, GroupID: &groupID,
			Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
			StartedAt: past, PeriodEnd: future, ConcurrencyFloor: 50,
		}
		if mut != nil {
			mut(&sub)
		}
		return seedFakeSubscription(t, f.fs, sub)
	}

	t.Run("active 授予：建私有组 key 首请放行 + floor 抬到 50", func(t *testing.T) {
		f := newFixture(t, 10)
		sub := granting(f, nil)

		// checkGroupEligible 把订阅行一起返回（同一次读，供 floor 复用）。
		g, gotSub, err := f.svc.checkGroupEligible(ctx, f.user.ID, f.g.ID)
		require.NoError(t, err)
		require.Equal(t, f.g.ID, g.ID)
		require.NotNil(t, gotSub, "订阅授予命中 ⇒ checkGroupEligible 必须把订阅行带回来")
		require.Equal(t, sub.ID, gotSub.ID)

		key, err := f.svc.CreateKey(ctx, f.user.ID, "k-sub", f.g.ID, 0, 0)
		require.NoError(t, err, "订阅授予的私有组是合法组（A7：首请不得 400）")
		meta := f.keys.lastMeta()
		require.NotNil(t, meta)
		require.True(t, meta.GroupEntitled, "CreateKey 快照 GroupEntitled=true（首请放行，不等 Reload）")
		require.Equal(t, 50, meta.UserMaxConc, "floor 只抬：max(10,50)=50")
		require.Equal(t, key.GroupID, meta.GroupID)
	})

	t.Run("floor 边界：0=∞ / floor<users / 无订阅", func(t *testing.T) {
		// users=0（不限并发）⇒ floor 不生效（**不是** max(0,floor)）。
		f := newFixture(t, 0)
		granting(f, nil)
		_, err := f.svc.CreateKey(ctx, f.user.ID, "k-inf", f.g.ID, 0, 0)
		require.NoError(t, err)
		require.Zero(t, f.keys.lastMeta().UserMaxConc, "0=∞：floor 不生效")

		// floor < users ⇒ 保持 users（只抬不压）。
		f2 := newFixture(t, 100)
		granting(f2, func(s *domain.Subscription) { s.ConcurrencyFloor = 20 })
		_, err = f2.svc.CreateKey(ctx, f2.user.ID, "k-low", f2.g.ID, 0, 0)
		require.NoError(t, err)
		require.Equal(t, 100, f2.keys.lastMeta().UserMaxConc, "floor<users ⇒ 仍是 users（不压）")

		// 无订阅 ⇒ 无 floor，订阅行 nil。
		f3 := newFixture(t, 10)
		_, sub, err := f3.svc.groupEntitled(ctx, f3.user.ID, f3.g)
		require.NoError(t, err)
		require.Nil(t, sub, "没有订阅 ⇒ 订阅行为 nil")
		pub, err := f3.fs.CreateGroup(ctx, &domain.Group{Name: "pub", Visibility: domain.GroupVisibilityPublic})
		require.NoError(t, err)
		_, err = f3.svc.CreateKey(ctx, f3.user.ID, "k-none", pub.ID, 0, 0)
		require.NoError(t, err)
		require.Equal(t, 10, f3.keys.lastMeta().UserMaxConc, "无订阅 ⇒ users.max_concurrency")
		require.True(t, f3.keys.lastMeta().GroupEntitled, "public 组 ⇒ 授予")
	})

	t.Run("订阅读在 public 短路之前（public 组 + 订阅 floor）", func(t *testing.T) {
		f := newFixture(t, 10)
		pub, err := f.fs.CreateGroup(ctx, &domain.Group{Name: "pub2", Visibility: domain.GroupVisibilityPublic})
		require.NoError(t, err)
		groupID := pub.ID
		seedFakeSubscription(t, f.fs, domain.Subscription{
			UserID: f.user.ID, GroupID: &groupID,
			Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
			StartedAt: past, PeriodEnd: future, ConcurrencyFloor: 50,
		})
		_, err = f.svc.CreateKey(ctx, f.user.ID, "k-pub-sub", pub.ID, 0, 0)
		require.NoError(t, err)
		meta := f.keys.lastMeta()
		require.True(t, meta.GroupEntitled, "public 组 ⇒ 授予")
		require.Equal(t, 50, meta.UserMaxConc,
			"public 组上的订阅用户同样要拿到 floor（订阅读必须早于 public 短路，否则与 LoadKeys 分叉）")
	})

	t.Run("不授予的状态：pending purchase / pending admin / expired / canceled", func(t *testing.T) {
		cases := []struct {
			name string
			mut  func(*domain.Subscription)
		}{
			{"purchase pending（待支付）", func(s *domain.Subscription) {
				s.Source = domain.SubscriptionSourcePurchase
				s.Status = domain.SubscriptionStatusPending
			}},
			{"admin pending（排期未到）", func(s *domain.Subscription) {
				s.Status = domain.SubscriptionStatusPending
				s.StartedAt, s.PeriodEnd = future, future.Add(30*24*time.Hour)
			}},
			{"expired（存储 status 仍 active、period_end 已过）", func(s *domain.Subscription) {
				s.PeriodEnd = now.Add(-time.Hour)
				s.AutoRenew = false
			}},
			{"canceled（canceled_at 非空）", func(s *domain.Subscription) {
				canceledAt := now.Add(-time.Hour)
				s.CanceledAt = &canceledAt
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t, 10)
				granting(f, tc.mut)

				_, _, err := f.svc.checkGroupEligible(ctx, f.user.ID, f.g.ID)
				require.ErrorIs(t, err, ErrGroupNotEligible, "不授予 ⇒ 400（私有组不可用）")
				_, err = f.svc.CreateKey(ctx, f.user.ID, "k-denied", f.g.ID, 0, 0)
				require.ErrorIs(t, err, ErrGroupNotEligible)

				// 快照面同样降权（老 key 保命路径：改名不 400，只写 false 且无 floor）。
				key, err := f.svc.CreateKey(ctx, f.user.ID, "k-old", mustPublic(t, f.fs).ID, 0, 0)
				require.NoError(t, err)
				f.fs.keys[key.ID].GroupID = f.g.ID
				name := "k-old-renamed"
				_, err = f.svc.UpdateKey(ctx, f.user.ID, key.ID, &name, nil, nil, nil, nil)
				require.NoError(t, err)
				meta := f.keys.lastMeta()
				require.False(t, meta.GroupEntitled, "不授予 ⇒ 快照 false")
				require.Equal(t, 10, meta.UserMaxConc, "不授予 ⇒ floor 不生效")
			})
		}
	})

	t.Run("grace（存储 status 仍 active、period_end 已过、auto_renew）⇒ 授予 + floor", func(t *testing.T) {
		f := newFixture(t, 10)
		granting(f, func(s *domain.Subscription) {
			s.PeriodEnd = now.Add(-time.Hour)
			s.AutoRenew = true
			s.GraceDays = 3
		})
		_, err := f.svc.CreateKey(ctx, f.user.ID, "k-grace", f.g.ID, 0, 0)
		require.NoError(t, err, "grace 仍保留权益（设计 §7.1）")
		meta := f.keys.lastMeta()
		require.True(t, meta.GroupEntitled, "grace ⇒ 授予")
		require.Equal(t, 50, meta.UserMaxConc, "grace ⇒ floor 仍生效")
	})

	t.Run("组软删 ⇒ 即使订阅 active 也拒绝", func(t *testing.T) {
		f := newFixture(t, 10)
		granting(f, nil)
		_, err := f.fs.CreateGroup(ctx, &domain.Group{Name: "drop", Visibility: domain.GroupVisibilityPublic})
		require.NoError(t, err)
		deletedAt := now
		f.g.DeletedAt = &deletedAt
		entitled, sub, err := f.svc.groupEntitled(ctx, f.user.ID, f.g)
		require.NoError(t, err)
		require.False(t, entitled, "组软删 ⇒ false（订阅授予也受同一条纪律约束）")
		require.NotNil(t, sub, "订阅行本身仍是授予期（组资格那一支才是否决点）")
	})

	t.Run("同用户多 key ⇒ 快照 floor 一致；UpdateKey/RotateKey 三处都写", func(t *testing.T) {
		f := newFixture(t, 10)
		granting(f, nil)
		k1, err := f.svc.CreateKey(ctx, f.user.ID, "k-a", f.g.ID, 0, 0)
		require.NoError(t, err)
		require.Equal(t, 50, f.keys.lastMeta().UserMaxConc, "CreateKey 写 floor")
		k2, err := f.svc.CreateKey(ctx, f.user.ID, "k-b", f.g.ID, 0, 0)
		require.NoError(t, err)
		require.Equal(t, 50, f.keys.lastMeta().UserMaxConc, "同用户第二个 key 的 floor 必须一致")

		// UpdateKey（仅改名，未改组）⇒ groupEntitled 路径也要带 floor。
		name := "k-a2"
		_, err = f.svc.UpdateKey(ctx, f.user.ID, k1.ID, &name, nil, nil, nil, nil)
		require.NoError(t, err)
		meta := f.keys.lastMeta()
		require.True(t, meta.GroupEntitled, "UpdateKey 未改组 ⇒ 按当前组重算（订阅授予仍成立）")
		require.Equal(t, 50, meta.UserMaxConc, "UpdateKey 写 floor")

		// UpdateKey 改组：checkGroupEligible 路径复用同一行订阅。
		target := f.g.ID
		_, err = f.svc.UpdateKey(ctx, f.user.ID, k2.ID, nil, nil, nil, nil, &target)
		require.NoError(t, err)
		require.Equal(t, 50, f.keys.lastMeta().UserMaxConc, "UpdateKey 改组写 floor")

		// RotateKey ⇒ groupEntitled 路径。
		_, err = f.svc.RotateKey(ctx, f.user.ID, k2.ID)
		require.NoError(t, err)
		require.Equal(t, 50, f.keys.lastMeta().UserMaxConc, "RotateKey 写 floor")
	})
}

// mustPublic 取（或造）fixture 里的 public 组（老 key 保命路径要用一个建得出来的组）。
func mustPublic(t *testing.T, fs *fakeStore) *domain.Group {
	t.Helper()
	g, err := fs.CreateGroup(context.Background(), &domain.Group{
		Name: "pub-keep", Visibility: domain.GroupVisibilityPublic,
	})
	require.NoError(t, err)
	return g
}
