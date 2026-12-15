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
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/settingssnap"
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

// --- 订阅权益（spec subscription-entitlement E1-5） ---------------------------

// 订阅授予是组资格与并发下限的**第四输入**，所以订阅写路径也必须让 auth 快照
// 全量重载——与上面六条组/授予路径同一条纪律（本地 `inv.Keys()` + 跨实例
// `publish{Keys:true}`）。七条路径逐条断言（变异 = 删任一处 Keys ⇒ 本条必红）：
//
//	1. CreateSubscription        后台开通（建行 / 立即发放）
//	2. PatchSubscriptionTerms    改条款（组 / concurrency_floor / grace_days）
//	3. GrantSubscriptionCycle    补发（推进 period_end ⇒ 派生状态变化）
//	4. RevokeSubscription        吊销（订阅授予立即收回）
//	5. ChangeSubscription        升级（条款整体替换 + 扣余额）
//	6. SetSubscriptionAutoRenew  自动续费开关（期末是否进 grace ⇒ 是否保留权益）
//	7. CompleteOrder             履约尾部（`if !alreadyPaid` 内）
//
// 反向门：`PatchSubscriptionCycle`（只改本期授信额度）与 `CheckoutSubscription`
// （建 pending 采购行，pending **不授予**）都只发 `Users`、**不**发 `Keys`。

// subInvalidationPGEnv 一条矩阵用例的运行场（真仓储 + 两侧记录器 + 支付替身）。
type subInvalidationPGEnv struct {
	svc   *Service
	repos *repository.Repository
	rec   *invRecorder
	pr    *pubRecorder
	plan  *domain.SubscriptionPlan
	user  *domain.User
	group *domain.Group
}

// clear 清空两侧记录器（播种阶段的失效不算被测写路径的账）。
func (e *subInvalidationPGEnv) clear() {
	e.rec.mu.Lock()
	e.rec.calls = nil
	e.rec.mu.Unlock()
	e.pr.mu.Lock()
	e.pr.calls = nil
	e.pr.mu.Unlock()
}

// newSubInvalidationPGEnv 造一条矩阵用例的场：订阅+支付设置、可售渠道、订阅套餐
// （带私有组与 floor）与一个用户。
func newSubInvalidationPGEnv(t *testing.T) *subInvalidationPGEnv {
	t.Helper()
	repos := pgSubRepos(t)
	ctx := context.Background()
	_, err := repos.SetSetting(ctx, domain.SettingSubscriptionEnabled, domain.SettingTypeSwitch, "true")
	require.NoError(t, err)
	_, err = repos.SetSetting(ctx, domain.SettingPaymentEnabled, domain.SettingTypeSwitch, "true")
	require.NoError(t, err)
	_, err = repos.SetSetting(ctx, domain.SettingNotifyBaseURL, domain.SettingTypeString, "https://api.example.com")
	require.NoError(t, err)
	_, err = repos.SetSetting(ctx, domain.SettingOrderTTLMinutes, domain.SettingTypeNumber, "30")
	require.NoError(t, err)

	pay := &paymentAccountStore{
		fakeStore: newFakeStore(),
		accounts: []*domain.PaymentAccount{{
			ID: 1, Key: "subpay_main", Provider: "subpay", MerchantRef: "merchant-sub",
			DisplayName: "sub", Enabled: true, Priority: 0,
			Config: json.RawMessage(`{"token":"tok"}`), ConfigRevision: 1,
		}},
		channels: map[int64][]*domain.PaymentChannel{
			1: {{AccountID: 1, PayType: "alipay", Enabled: true, Currency: "CNY",
				RateMicro: 7_200_000, MinUSD: 0, MaxUSD: 100_000}},
		},
	}
	store := &subPGStore{Repository: repos, pay: pay}
	snap := settingssnap.New(store, nil)
	require.NoError(t, snap.Load(ctx))
	reg, err := domain.NewProviderRegistry([]domain.PaymentProvider{subTestProvider{name: "subpay"}})
	require.NoError(t, err)
	rec, pr := &invRecorder{}, &pubRecorder{}
	svc := New(Deps{
		Store: store, Invalidate: rec, EmailCodeStore: newFakeStore(),
		SettingsSnapshot: snap, PaymentRegistry: reg, Publisher: pr,
	})

	group, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "sub-inv-g", Visibility: domain.GroupVisibilityPrivate,
	})
	require.NoError(t, err)
	// 套餐条款：price>0（checkout 拒绝零价）与 allowance>0（补发需要正额授信才不 skip）。
	plan := pgSubPlanRow(t, repos, "sub-inv-plan", domain.PeriodKindDays, 30, 1_000_000, 1_000_000)
	plan.GroupID, plan.ConcurrencyFloor = &group.ID, 20
	_, err = repos.UpdatePlan(ctx, plan)
	require.NoError(t, err)
	user := pgSubUserRow(t, repos, "sub-inv@example.com", 10_000_000_000)
	return &subInvalidationPGEnv{svc: svc, repos: repos, rec: rec, pr: pr, plan: plan, user: user, group: group}
}

// seedSubInvalidationSubscription 直接种一行订阅（绕开 service 的时间推导，用来造
// 「周期已过去」这类真实时钟造不出的形态）。
func seedSubInvalidationSubscription(t *testing.T, e *subInvalidationPGEnv, periodStart, periodEnd time.Time) *domain.Subscription {
	t.Helper()
	sub, err := e.repos.CreateSubscription(context.Background(), &domain.Subscription{
		UserID: e.user.ID, PlanID: e.plan.ID,
		PeriodKind: e.plan.PeriodKind, PeriodCount: e.plan.PeriodCount,
		Price: e.plan.Price, Allowance: e.plan.Allowance,
		GroupID: e.plan.GroupID, ConcurrencyFloor: e.plan.ConcurrencyFloor, GraceDays: 2,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
		StartedAt: periodStart, PeriodStart: periodStart, PeriodEnd: periodEnd,
		AnchorDay: periodStart.Day(),
	})
	require.NoError(t, err)
	return sub
}

// seedSubInvalidationCycle 种一条已发放的周期行（含授信行——升级/改本期要用它）。
func seedSubInvalidationCycle(t *testing.T, e *subInvalidationPGEnv, subID int64, periodStart, periodEnd time.Time, granted int64) {
	t.Helper()
	ctx := context.Background()
	id, inserted, err := e.repos.InsertCycle(ctx, &domain.SubscriptionCycle{
		SubscriptionID: subID, CycleIndex: 0, Segment: 0, PlanID: e.plan.ID,
		PeriodKind: e.plan.PeriodKind, PeriodCount: e.plan.PeriodCount,
		Price: e.plan.Price, Allowance: e.plan.Allowance,
		GroupID: e.plan.GroupID, ConcurrencyFloor: e.plan.ConcurrencyFloor, GraceDays: 2,
		PeriodStart: periodStart, PeriodEnd: periodEnd, GrantedAmount: granted,
	})
	require.NoError(t, err)
	require.True(t, inserted)
	if granted == 0 {
		return
	}
	note := "sub-inv:" + strconv.FormatInt(subID, 10)
	tid, err := e.repos.CreateTempBalanceReturningID(ctx, e.user.ID, granted, &periodEnd, &note)
	require.NoError(t, err)
	require.NoError(t, e.repos.SetCycleGrant(ctx, id, tid))
}

// TestSubscriptionEntitlementInvalidation 七条订阅写路径的本地 `inv.Keys()` +
// 远端 `Keys:true`（spec subscription-entitlement §1.4 / E1-5）。
func TestSubscriptionEntitlementInvalidation(t *testing.T) {
	ctx := context.Background()
	rows := []struct {
		name string
		act  func(t *testing.T, e *subInvalidationPGEnv)
	}{
		{
			name: "CreateSubscription（后台开通）",
			act: func(t *testing.T, e *subInvalidationPGEnv) {
				_, err := e.svc.CreateSubscription(ctx, AdminSubscriptionInput{
					UserID: e.user.ID, PlanID: e.plan.ID,
				})
				require.NoError(t, err)
			},
		},
		{
			name: "PatchSubscriptionTerms（改条款：组/floor/宽限）",
			act: func(t *testing.T, e *subInvalidationPGEnv) {
				now := time.Now().UTC()
				sub := seedSubInvalidationSubscription(t, e, now.AddDate(0, 0, -10), now.AddDate(0, 0, 20))
				e.clear()
				_, err := e.svc.PatchSubscriptionTerms(ctx, sub.ID, SubscriptionTermsInput{
					PeriodKind: domain.PeriodKindDays, PeriodCount: 30,
					Price: 0, Allowance: 0, GroupID: &e.group.ID, ConcurrencyFloor: 40, GraceDays: 3,
				}, 0)
				require.NoError(t, err)
			},
		},
		{
			name: "GrantSubscriptionCycle（补发推进 period_end）",
			act: func(t *testing.T, e *subInvalidationPGEnv) {
				now := time.Now().UTC()
				// 当前周期已过去、下一期边界（period_end+30d）在将来 ⇒ 到点补发。
				periodStart, periodEnd := now.AddDate(0, 0, -35), now.AddDate(0, 0, -5)
				sub := seedSubInvalidationSubscription(t, e, periodStart, periodEnd)
				seedSubInvalidationCycle(t, e, sub.ID, periodStart, periodEnd, 700)
				e.clear()
				outcome, _, err := e.svc.GrantSubscriptionCycle(ctx, sub.ID, 0)
				require.NoError(t, err)
				require.NotEqual(t, IssueOutcomeSkipped, outcome, "补发必须真的写了一条周期行")
			},
		},
		{
			name: "RevokeSubscription（吊销）",
			act: func(t *testing.T, e *subInvalidationPGEnv) {
				now := time.Now().UTC()
				sub := seedSubInvalidationSubscription(t, e, now.AddDate(0, 0, -10), now.AddDate(0, 0, 20))
				e.clear()
				_, err := e.svc.RevokeSubscription(ctx, sub.ID, 0)
				require.NoError(t, err)
			},
		},
		{
			name: "ChangeSubscription（升级：条款整体替换）",
			act: func(t *testing.T, e *subInvalidationPGEnv) {
				now := time.Now().UTC()
				// 目标套餐日价更高 ⇒ 升级；用户余额足够覆盖折算后的实收。
				up := pgSubPlanRow(t, e.repos, "sub-inv-up", domain.PeriodKindMonths, 1, 5_000_000, 2_000)
				sub := seedSubInvalidationSubscription(t, e, now.AddDate(0, 0, -10), now.AddDate(0, 0, 20))
				seedSubInvalidationCycle(t, e, sub.ID, now.AddDate(0, 0, -8), now.AddDate(0, 0, 20), 300)
				e.clear()
				_, err := e.svc.ChangeSubscription(ctx, sub.ID, up.ID, 0)
				require.NoError(t, err)
			},
		},
		{
			name: "SetSubscriptionAutoRenew（auto_renew 是派生输入）",
			act: func(t *testing.T, e *subInvalidationPGEnv) {
				now := time.Now().UTC()
				sub := seedSubInvalidationSubscription(t, e, now.AddDate(0, 0, -10), now.AddDate(0, 0, 20))
				e.clear()
				_, err := e.svc.SetSubscriptionAutoRenew(ctx, e.user.ID, sub.ID, true)
				require.NoError(t, err)
			},
		},
		{
			name: "CompleteOrder（履约尾部 if !alreadyPaid）",
			act: func(t *testing.T, e *subInvalidationPGEnv) {
				res, err := e.svc.CheckoutSubscription(ctx, e.user.ID, SubscriptionCheckoutInput{
					PlanID: e.plan.ID, PayType: "alipay",
				})
				require.NoError(t, err)
				e.clear()
				already, err := e.svc.CompleteOrder(ctx, subPaidInput(res.Order))
				require.NoError(t, err)
				require.False(t, already, "首次履约不是幂等重放")
			},
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			e := newSubInvalidationPGEnv(t)
			e.clear()
			row.act(t, e)
			require.GreaterOrEqual(t, e.rec.countKind("keys"), 1,
				"%s 必须本地调 inv.Keys()（auth 快照全量 Reload——NOTIFY 自播被跳过）", row.name)
			require.Equal(t, 1, e.pr.total(), "%s 一次操作恰一条 NOTIFY", row.name)
			last := e.pr.last()
			require.NotNil(t, last)
			require.True(t, last.Keys, "%s 的 NOTIFY 必须带 Keys:true（远端实例快照重载）", row.name)
			require.True(t, last.Users, "%s 同时保留 Users 位（订阅行/余额都是用户面事实）", row.name)
		})
	}
}

// TestSubscriptionEntitlementInvalidationReverseGates 反向门：不改权益输入的订阅
// 写面不得多发 Keys（`PatchSubscriptionCycle` 只改本期授信额度；checkout 建的是
// pending 采购行——pending 不授予，落到快照上没有任何变化）。
func TestSubscriptionEntitlementInvalidationReverseGates(t *testing.T) {
	ctx := context.Background()

	t.Run("PatchSubscriptionCycle（只改本期额度）⇒ 只 Users", func(t *testing.T) {
		e := newSubInvalidationPGEnv(t)
		now := time.Now().UTC()
		sub := seedSubInvalidationSubscription(t, e, now.AddDate(0, 0, -10), now.AddDate(0, 0, 20))
		seedSubInvalidationCycle(t, e, sub.ID, now.AddDate(0, 0, -10), now.AddDate(0, 0, 20), 300)
		e.clear()
		_, err := e.svc.PatchSubscriptionCycle(ctx, sub.ID, 0, 500, 0)
		require.NoError(t, err)
		require.Zero(t, e.rec.countKind("keys"),
			"改本期额度不改组资格/floor 输入 ⇒ 不发 Keys（多余的全量 Reload 是纯负载）")
		require.Equal(t, 1, e.pr.total())
		last := e.pr.last()
		require.NotNil(t, last)
		require.True(t, last.Users)
		require.False(t, last.Keys, "只发 Users 一位")
	})

	t.Run("CheckoutSubscription（pending 采购行不授予）⇒ 只 Users", func(t *testing.T) {
		e := newSubInvalidationPGEnv(t)
		e.clear()
		_, err := e.svc.CheckoutSubscription(ctx, e.user.ID, SubscriptionCheckoutInput{
			PlanID: e.plan.ID, PayType: "alipay",
		})
		require.NoError(t, err)
		require.Zero(t, e.rec.countKind("keys"),
			"pending 采购行不授予权益 ⇒ checkout 不需要 Keys（履约尾部才需要）")
		require.Equal(t, 1, e.pr.total())
		last := e.pr.last()
		require.NotNil(t, last)
		require.True(t, last.Users)
		require.False(t, last.Keys)
	})

	t.Run("CompleteOrder 幂等重放（alreadyPaid）⇒ 不再失效", func(t *testing.T) {
		e := newSubInvalidationPGEnv(t)
		res, err := e.svc.CheckoutSubscription(ctx, e.user.ID, SubscriptionCheckoutInput{
			PlanID: e.plan.ID, PayType: "alipay",
		})
		require.NoError(t, err)
		_, err = e.svc.CompleteOrder(ctx, subPaidInput(res.Order))
		require.NoError(t, err)
		e.clear()
		already, err := e.svc.CompleteOrder(ctx, subPaidInput(res.Order))
		require.NoError(t, err)
		require.True(t, already, "重放走幂等分支")
		require.Zero(t, e.rec.total(), "幂等重放不产生任何失效（`if !alreadyPaid` 守卫）")
		require.Zero(t, e.pr.total(), "幂等重放不发布 NOTIFY")
	})
}
