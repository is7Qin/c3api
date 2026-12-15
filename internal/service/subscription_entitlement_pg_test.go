// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 订阅授予的**服务侧同源**（spec subscription-entitlement §4.2 / E1-4 / E1-6），真
// 仓储上端到端：
//
//   - `groupEntitled` 与 `repository.LoadKeys` 必须对同一行数据得出同一个
//     `(GroupEntitled, UserMaxConc)`——本文件把 **本实例写路径快照**
//     （`upsertKeyMetaInMemory`）与 **装载期快照**（`LoadKeys`）逐字段对比，
//     「首请 200、随后 403」的分叉一旦出现就红；
//   - 四来源并集（public / direct / org / 订阅）+ 撤销任一仍授予、全撤才拒绝；
//   - 私有组 key 的首请（A7）不破。
//
// 为什么必须上真库：假件把订阅表换成了内存 map（`fakeSubState`），
// `subscriptions_one_active_user` 的「一人一活跃」、raw SQL 折叠与 `users.max_concurrency`
// 的真值都只能由 PG 观测；假件面另见 `key_group_entitled_test.go`。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// newSubEntitlementPGEnv 装配「真仓储 + 抓取增量快照的 Auth 替身 + 失效记录器」。
func newSubEntitlementPGEnv(t *testing.T) (*Service, *repository.Repository, *fakeKeyRegistrar) {
	t.Helper()
	repos := pgSubRepos(t)
	keys := &fakeKeyRegistrar{}
	svc := New(Deps{
		Store: repos, Invalidate: &invRecorder{}, Publisher: &pubRecorder{},
		EmailCodeStore: testEmailCodes, Auth: keys,
	})
	return svc, repos, keys
}

// seedSubEntitlementGroup 造一个私有组。
func seedSubEntitlementGroup(t *testing.T, repos *repository.Repository, name string, v domain.GroupVisibility) *domain.Group {
	t.Helper()
	g, err := repos.Groups.CreateGroup(context.Background(), &domain.Group{Name: name, Visibility: v})
	require.NoError(t, err)
	return g
}

// seedSubEntitlementSubscription 种一条订阅行（raw 仓储写；状态/时间真值由用例摆布，
// 这样「存储 status 仍 active 但真值已过期」的形态才造得出来）。
func seedSubEntitlementSubscription(t *testing.T, repos *repository.Repository, s *domain.Subscription) *domain.Subscription {
	t.Helper()
	created, err := repos.CreateSubscription(context.Background(), s)
	require.NoError(t, err)
	return created
}

// assertSnapshotMatchesLoadKeys 断言「本实例写路径快照」与「装载期快照」逐字段同源。
func assertSnapshotMatchesLoadKeys(t *testing.T, repos *repository.Repository, keys *fakeKeyRegistrar, raw string) domain.KeyMeta {
	t.Helper()
	written := keys.lastMeta()
	require.NotNil(t, written, "写路径必须把 key 增量注册进鉴权快照")
	loaded, err := repos.Keys.LoadKeys(context.Background())
	require.NoError(t, err)
	meta, ok := loaded[raw]
	require.True(t, ok, "key 必须进装载期快照")
	require.Equal(t, meta.GroupEntitled, written.GroupEntitled,
		"组资格必须同源（本实例写路径 vs LoadKeys 装载期折叠）")
	require.Equal(t, meta.UserMaxConc, written.UserMaxConc,
		"并发下限必须同源（floor 语义 max、0=∞）")
	return meta
}

// TestGroupEntitledSubscriptionPG E1-4：写路径快照与装载期折叠同源。
func TestGroupEntitledSubscriptionPG(t *testing.T) {
	ctx := context.Background()
	svc, repos, keys := newSubEntitlementPGEnv(t)
	now := time.Now().UTC()
	past, future := now.Add(-48*time.Hour), now.Add(48*time.Hour)

	plan := pgSubPlanRow(t, repos, "sub-ent-plan", domain.PeriodKindDays, 30, 0, 0)
	u := pgSubUserRow(t, repos, "sub-ent-svc@example.com", 0)
	// 并发上限 10：floor 50 必须把它抬到 50（只抬不压）。
	ten := 10
	_, err := repos.UpdateUser(ctx, &repository.UserPatch{
		ID: u.ID, MaxConcurrency: &ten, OldMaxConcurrency: new(0),
	})
	require.NoError(t, err)

	gPriv := seedSubEntitlementGroup(t, repos, "sub-ent-priv", domain.GroupVisibilityPrivate)
	groupID := gPriv.ID
	sub := seedSubEntitlementSubscription(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		GroupID: &groupID, ConcurrencyFloor: 50, GraceDays: 3,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
		StartedAt: past, PeriodStart: past, PeriodEnd: future, AnchorDay: past.Day(),
	})

	// ① 建私有组 key：订阅授予 ⇒ 允许；两个快照同源（首请即 200，不会随后 403）。
	key, err := svc.CreateKey(ctx, u.ID, "k-sub-pg", gPriv.ID, 0, 0)
	require.NoError(t, err, "订阅授予的私有组是合法组（A7）")
	meta := assertSnapshotMatchesLoadKeys(t, repos, keys, key.KeyRaw)
	require.True(t, meta.GroupEntitled, "active 订阅授予 ⇒ 两个快照都 true")
	require.Equal(t, 50, meta.UserMaxConc, "floor 50 > users 10 ⇒ 两边都抬到 50")

	// ② 仅改名（未改组）⇒ 不 400，且 floor 仍然写入（groupEntitled 路径）。
	name := "k-sub-pg-renamed"
	_, err = svc.UpdateKey(ctx, u.ID, key.ID, &name, nil, nil, nil, nil)
	require.NoError(t, err)
	meta = assertSnapshotMatchesLoadKeys(t, repos, keys, key.KeyRaw)
	require.Equal(t, 50, meta.UserMaxConc)

	// ③ 轮换（新明文）⇒ 新明文的快照同样同源。
	rotated, err := svc.RotateKey(ctx, u.ID, key.ID)
	require.NoError(t, err)
	require.NotEqual(t, key.KeyRaw, rotated.KeyRaw, "轮换换了明文")
	meta = assertSnapshotMatchesLoadKeys(t, repos, keys, rotated.KeyRaw)
	require.True(t, meta.GroupEntitled)
	require.Equal(t, 50, meta.UserMaxConc)

	// ④ 续期/改条款把 floor 抬高 ⇒ 下一次写路径与装载期同步看到新值。
	_, err = svc.PatchSubscriptionTerms(ctx, sub.ID, SubscriptionTermsInput{
		PeriodKind: domain.PeriodKindDays, PeriodCount: 30,
		Price: 0, Allowance: 0, GroupID: &groupID, ConcurrencyFloor: 80, GraceDays: 3,
	}, 0)
	require.NoError(t, err)
	_, err = svc.UpdateKey(ctx, u.ID, key.ID, &name, nil, nil, nil, nil)
	require.NoError(t, err)
	meta = assertSnapshotMatchesLoadKeys(t, repos, keys, rotated.KeyRaw)
	require.Equal(t, 80, meta.UserMaxConc, "地板抬到 80 ⇒ 两边同时抬")

	// ⑤ 吊销 ⇒ 组资格与 floor 同时消失（两个快照都降权，不是只降一边）。
	_, err = svc.RevokeSubscription(ctx, sub.ID, 0)
	require.NoError(t, err)
	_, err = svc.UpdateKey(ctx, u.ID, key.ID, &name, nil, nil, nil, nil)
	require.NoError(t, err)
	meta = assertSnapshotMatchesLoadKeys(t, repos, keys, rotated.KeyRaw)
	require.False(t, meta.GroupEntitled, "吊销 ⇒ 订阅授予消失")
	require.Equal(t, 10, meta.UserMaxConc, "吊销 ⇒ 回到 users.max_concurrency=10")

	// ⑥ users.max_concurrency = 0（∞）⇒ floor 不生效（**不是** max(0,floor)）。
	zero := 0
	_, err = repos.UpdateUser(ctx, &repository.UserPatch{
		ID: u.ID, MaxConcurrency: &zero, OldMaxConcurrency: &ten,
	})
	require.NoError(t, err)
	_, err = svc.UpdateKey(ctx, u.ID, key.ID, &name, nil, nil, nil, nil)
	require.NoError(t, err)
	meta = assertSnapshotMatchesLoadKeys(t, repos, keys, rotated.KeyRaw)
	require.Zero(t, meta.UserMaxConc, "0=∞：floor 不生效")
}

// applySubStatusCanceled 把该用户唯一的活动订阅转终态（`canceled` 不再占
// `subscriptions_one_active_user` 名额，也不再进候选集）。
func applySubStatusCanceled(t *testing.T, repos *repository.Repository, userID int64) {
	t.Helper()
	ctx := context.Background()
	sub, err := repos.GetActiveSubscriptionByUser(ctx, userID)
	require.NoError(t, err)
	require.NotNil(t, sub)
	require.NoError(t, repos.SetCanceledAt(ctx, sub.ID, time.Now().UTC()))
}

// TestGroupEntitledSubscriptionCombinationPG E1-6：四来源并集，撤销任一仍授予、全撤
// 才拒绝；每一步 `svc.groupEntitled` 与 `LoadKeys` 都必须一致。
func TestGroupEntitledSubscriptionCombinationPG(t *testing.T) {
	ctx := context.Background()
	svc, repos, _ := newSubEntitlementPGEnv(t)
	now := time.Now().UTC()
	past, future := now.Add(-48*time.Hour), now.Add(48*time.Hour)

	plan := pgSubPlanRow(t, repos, "sub-combo-plan", domain.PeriodKindDays, 30, 0, 0)
	u := pgSubUserRow(t, repos, "sub-combo-svc@example.com", 0)
	g := seedSubEntitlementGroup(t, repos, "sub-combo-g", domain.GroupVisibilityPrivate)

	check := func(want bool, why string) {
		t.Helper()
		entitled, _, err := svc.groupEntitled(ctx, u.ID, g)
		require.NoError(t, err)
		require.Equal(t, want, entitled, "%s：service 判据", why)
		loaded, err := repos.Keys.LoadKeys(ctx)
		require.NoError(t, err)
		require.Equal(t, want, loaded["ck-sub-combo"].GroupEntitled, "%s：装载期折叠", why)
	}

	_, err := repos.CreateKey(ctx, &domain.Key{
		UserID: u.ID, GroupID: g.ID, Name: "combo", KeyRaw: "ck-sub-combo",
		Status: domain.KeyStatusActive,
	})
	require.NoError(t, err)
	check(false, "四来源都没有")

	// ① 直接授予。
	require.NoError(t, repos.GrantGroup(ctx, g.ID, u.ID))
	check(true, "直接授予命中")

	// ② 组织授予（active 成员 + active 组织 + 组织授予该组）。
	org, err := repos.CreateOrganization(ctx, "sub-combo-org", u.ID)
	require.NoError(t, err)
	_, err = repos.ReplaceOrgMembers(ctx, org.ID, u.ID, []int64{u.ID})
	require.NoError(t, err)
	_, err = repos.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{{GroupID: g.ID}})
	require.NoError(t, err)

	// ③ 订阅授予（active + group_id 命中）。
	groupID := g.ID
	seedSubEntitlementSubscription(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		GroupID: &groupID, ConcurrencyFloor: 0, GraceDays: 0,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
		StartedAt: past, PeriodStart: past, PeriodEnd: future, AnchorDay: past.Day(),
	})
	check(true, "三来源同时在")

	// 逐个撤销：任一来源单独存在时仍授予。
	require.NoError(t, repos.RevokeGroup(ctx, g.ID, u.ID))
	check(true, "撤销直接授予，org+sub 仍在")
	_, err = repos.ReplaceOrgGroupAssignments(ctx, org.ID, nil)
	require.NoError(t, err)
	check(true, "撤销组织授予，订阅仍在")
	applySubStatusCanceled(t, repos, u.ID)
	check(false, "三来源全撤 ⇒ 拒绝（fail-closed 零值）")
}
