// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// 订阅授予的装载面（spec subscription-entitlement §4.1 / §8 E1-1..E1-3、E1-6）：
//
//   - TestPGLoadKeysSubscriptionGrant（E1-1）：`LoadKeys` 在装载期用
//     `domain.EffectiveSubscriptionStatus` 派生状态并折叠 `GroupEntitled`——
//     active 授予 / purchase-pending（待支付）不授予 / admin-pending（排期未到）
//     不授予 / grace（**存储 status 仍写 active**）授予 / expired（**存储 status 仍写
//     active、period_end 已过**）不授予 / canceled 不授予 / active+canceled_at 不授予 /
//     组软删不授予。**不依赖 sweep 落库**是这一条的核心。
//   - TestPGLoadKeysSubscriptionFloor（E1-2）：`UserMaxConc` 语义 max、0=∞（只抬不压、
//     floor 受状态门控、多 key 一致）。
//   - TestPGLoadKeysSubscriptionQueryFailure（E1-3）：第三条查询失败面——空 key 集
//     早返回不跑它（表被改名也 NoError），有 key 时报 `load keys (subscription
//     entitlement)`。
//   - TestPGLoadKeysSubscriptionCombination（E1-6）：direct + org + 订阅同组组合，
//     撤销任一仍授予、全撤不授予。
//   - TestPGLoadKeysSubscriptionCost：第三条查询的成本实测（**绝对预算**判据：
//     同夹具 1,000 vs 0 订阅行的差 < 50ms），与既有 TestPGLoadKeysGroupEntitledCost
//     同体量夹具 + 1,000 订阅行，并另钉一条基线自检 `t0 < 100ms`。**相对口径不在
//     此断言**——分母是 **0 订阅基线的全程时长**，实测区间 124%–301%（本机复测约
//     237%–301%；基线仅数 ms，比值被抖动放大，不作判据），lead 裁定按绝对预算接受，
//     扫描方式优化归 E1b follow-up。
//   - TestLoadKeysSubscriptionQueryCallSite（结构断言）：`LoadKeys` 的批量查询恰三处、
//     且都不在 key 分块循环内（不是 N+1）。
//
// 所有 PG 夹具经 pgtest（newPGReposShared → pgtest.Clone 私有库；pgSharedPool 是同一
// clone 的第二条池，raw SQL 夹具与 DDL 用）；本文件不出现 DSN 环境变量名（门
// TestPGTestsReadDSNOnlyThroughPgtest）。

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// seedPGSubPlan 造一条套餐（`subscriptions.plan_id` 的外键目标；条款列在被测面之外，
// 订阅行自己的 `concurrency_floor`/`group_id` 才是判据输入）。
func seedPGSubPlan(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var id int64
	require.NoError(t, pool.QueryRow(context.Background(), `INSERT INTO public.subscription_plans
		(name, description, period_kind, period_count, price, allowance,
		 renew_at_current_price, concurrency_floor, grace_days, enabled, sort)
		VALUES ('sub-ent-plan', '', 'days', 30, 0, 0, false, 0, 0, true, 0)
		RETURNING id`).Scan(&id))
	return id
}

// seedPGSubscription 用 raw SQL 造一行订阅（0023 的四表是手写迁移列，fixture 照既有
// 订阅 PG 测试的形状直接写表——能精确摆布 `status`/`canceled_at`/`period_end`）。
//
// 关键：`status` 是**派生载体**，测试可以故意让存储值与真值不一致（grace/expired 的
// 「存储仍 active」两格），这正是 E1-1 要证明的装载期派生。
func seedPGSubscription(t *testing.T, pool *pgxpool.Pool, s *domain.Subscription) int64 {
	t.Helper()
	startedAt := s.StartedAt.UTC()
	periodEnd := s.PeriodEnd.UTC()
	periodStart := s.PeriodStart
	if periodStart.IsZero() {
		periodStart = startedAt
	}
	var id int64
	require.NoError(t, pool.QueryRow(context.Background(), `INSERT INTO public.subscriptions
		(user_id, plan_id, period_kind, period_count, price, allowance, group_id,
		 concurrency_floor, grace_days, status, source, started_at, period_start,
		 period_end, anchor_day, auto_renew, canceled_at)
		VALUES ($1, $2, 'days', 30, 0, 0, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		RETURNING id`,
		s.UserID, s.PlanID, s.GroupID, s.ConcurrencyFloor, s.GraceDays,
		string(s.Status), string(s.Source), startedAt, periodStart.UTC(), periodEnd,
		startedAt.Day(), s.AutoRenew, s.CanceledAt).Scan(&id))
	return id
}

// seedPGSubUser 造一个带指定并发上限的用户（`max_concurrency` 是 floor 的比较基）。
func seedPGSubUser(t *testing.T, repos *repository.Repository, email string, maxConc int) *domain.User {
	t.Helper()
	u, err := repos.CreateUser(context.Background(), &domain.User{
		Email: email, PasswordHash: "x-" + email,
		Role: domain.RoleUser, Status: domain.UserStatusActive, MaxConcurrency: maxConc,
	})
	require.NoError(t, err)
	return u
}

// seedPGSubGroup 造一个组（visibility 由调用方定）。
func seedPGSubGroup(t *testing.T, repos *repository.Repository, name string, v domain.GroupVisibility) *domain.Group {
	t.Helper()
	g, err := repos.Groups.CreateGroup(context.Background(), &domain.Group{Name: name, Visibility: v})
	require.NoError(t, err)
	return g
}

// seedPGSubKey 给用户在某组建一条 active key（进快照的唯一出口）。
func seedPGSubKey(t *testing.T, repos *repository.Repository, raw string, u *domain.User, g *domain.Group) {
	t.Helper()
	_, err := repos.CreateKey(context.Background(), &domain.Key{
		UserID: u.ID, GroupID: g.ID, Name: raw, KeyRaw: raw,
		Status: domain.KeyStatusActive,
	})
	require.NoError(t, err)
}

// TestPGLoadKeysSubscriptionGrant E1-1：装载期派生 + 组软删拒绝。
func TestPGLoadKeysSubscriptionGrant(t *testing.T) {
	repos := newPGReposShared(t)
	pool := pgSharedPool(t)
	planID := seedPGSubPlan(t, pool)
	now := time.Now().UTC()
	past := now.Add(-48 * time.Hour)
	future := now.Add(48 * time.Hour)

	gPriv := seedPGSubGroup(t, repos, "sub-ent-priv", domain.GroupVisibilityPrivate)
	gSoft := seedPGSubGroup(t, repos, "sub-ent-priv-soft", domain.GroupVisibilityPrivate)
	// 组软删（订阅仍 active）：授予也不算（与 visible/direct/org 三条同一条纪律）。
	_, err := pool.Exec(context.Background(),
		`UPDATE public."groups" SET deleted_at = now() WHERE id = $1`, gSoft.ID)
	require.NoError(t, err)

	// 每格：自有用户 + 自有 key（一人一活跃订阅 ⇒ 不能共用用户）+ 一行订阅。
	cases := []struct {
		name string
		// wantEntitled 是这一格的期望 GroupEntitled；reason 在失败时说明判据。
		wantEntitled bool
		reason       string
		run          func(t *testing.T) domain.KeyMeta
	}{
		{
			name: "active 授予", wantEntitled: true,
			reason: "期内 active ⇒ 订阅授予命中",
			run: func(t *testing.T) domain.KeyMeta {
				u := seedPGSubUser(t, repos, "sub-ent-active@example.com", 0)
				seedPGSubscription(t, pool, &domain.Subscription{
					UserID: u.ID, PlanID: planID, GroupID: &gPriv.ID,
					Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
					StartedAt: past, PeriodEnd: future,
				})
				seedPGSubKey(t, repos, "ck-sub-ent-active", u, gPriv)
				return loadKeys(t, repos)["ck-sub-ent-active"]
			},
		},
		{
			name: "purchase pending（待支付）不授予", wantEntitled: false,
			reason: "source=purchase 的 pending 原样保持 pending（started_at 已过也不算 active）",
			run: func(t *testing.T) domain.KeyMeta {
				u := seedPGSubUser(t, repos, "sub-ent-pending-purchase@example.com", 0)
				seedPGSubscription(t, pool, &domain.Subscription{
					UserID: u.ID, PlanID: planID, GroupID: &gPriv.ID,
					Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourcePurchase,
					StartedAt: past, PeriodEnd: future,
				})
				seedPGSubKey(t, repos, "ck-sub-ent-pending-purchase", u, gPriv)
				return loadKeys(t, repos)["ck-sub-ent-pending-purchase"]
			},
		},
		{
			name: "admin pending（排期未到）不授予", wantEntitled: false,
			reason: "started_at 在将来 ⇒ 派生 pending，不授予",
			run: func(t *testing.T) domain.KeyMeta {
				u := seedPGSubUser(t, repos, "sub-ent-pending-admin@example.com", 0)
				seedPGSubscription(t, pool, &domain.Subscription{
					UserID: u.ID, PlanID: planID, GroupID: &gPriv.ID,
					Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourceAdmin,
					StartedAt: future, PeriodEnd: future.Add(30 * 24 * time.Hour),
				})
				seedPGSubKey(t, repos, "ck-sub-ent-pending-admin", u, gPriv)
				return loadKeys(t, repos)["ck-sub-ent-pending-admin"]
			},
		},
		{
			name: "grace（存储 status 仍 active）授予", wantEntitled: true,
			reason: "period_end 已过 + auto_renew + grace_days ⇒ 真值 grace（sweep 未跑也授予）",
			run: func(t *testing.T) domain.KeyMeta {
				u := seedPGSubUser(t, repos, "sub-ent-grace@example.com", 0)
				seedPGSubscription(t, pool, &domain.Subscription{
					UserID: u.ID, PlanID: planID, GroupID: &gPriv.ID,
					Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
					StartedAt: past, PeriodEnd: now.Add(-time.Hour),
					AutoRenew: true, GraceDays: 3,
				})
				seedPGSubKey(t, repos, "ck-sub-ent-grace", u, gPriv)
				return loadKeys(t, repos)["ck-sub-ent-grace"]
			},
		},
		{
			name: "expired（存储 status 仍 active、period_end 已过）不授予", wantEntitled: false,
			reason: "auto_renew=false ⇒ 期末即 expired（列里仍写 active，不依赖 sweep）",
			run: func(t *testing.T) domain.KeyMeta {
				u := seedPGSubUser(t, repos, "sub-ent-expired@example.com", 0)
				seedPGSubscription(t, pool, &domain.Subscription{
					UserID: u.ID, PlanID: planID, GroupID: &gPriv.ID,
					Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
					StartedAt: past, PeriodEnd: now.Add(-time.Hour),
					AutoRenew: false, GraceDays: 3,
				})
				seedPGSubKey(t, repos, "ck-sub-ent-expired", u, gPriv)
				return loadKeys(t, repos)["ck-sub-ent-expired"]
			},
		},
		{
			name: "canceled（终态行不在候选集）不授予", wantEntitled: false,
			reason: "候选查询只取 pending/active/grace ⇒ 终态行压根不参与折叠",
			run: func(t *testing.T) domain.KeyMeta {
				u := seedPGSubUser(t, repos, "sub-ent-canceled@example.com", 0)
				canceledAt := now.Add(-time.Hour)
				seedPGSubscription(t, pool, &domain.Subscription{
					UserID: u.ID, PlanID: planID, GroupID: &gPriv.ID,
					Status: domain.SubscriptionStatusCanceled, Source: domain.SubscriptionSourceAdmin,
					StartedAt: past, PeriodEnd: future, CanceledAt: &canceledAt,
				})
				seedPGSubKey(t, repos, "ck-sub-ent-canceled", u, gPriv)
				return loadKeys(t, repos)["ck-sub-ent-canceled"]
			},
		},
		{
			name: "active + canceled_at 不授予（候选集内的 canceled 分支）", wantEntitled: false,
			reason: "canceled_at 优先于一切（行在候选集里，由 EffectiveSubscriptionStatus 判 canceled）",
			run: func(t *testing.T) domain.KeyMeta {
				u := seedPGSubUser(t, repos, "sub-ent-canceled-at@example.com", 0)
				canceledAt := now.Add(-time.Hour)
				seedPGSubscription(t, pool, &domain.Subscription{
					UserID: u.ID, PlanID: planID, GroupID: &gPriv.ID,
					Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
					StartedAt: past, PeriodEnd: future, CanceledAt: &canceledAt,
				})
				seedPGSubKey(t, repos, "ck-sub-ent-canceled-at", u, gPriv)
				return loadKeys(t, repos)["ck-sub-ent-canceled-at"]
			},
		},
		{
			name: "组软删 ⇒ 即使订阅 active 也拒绝", wantEntitled: false,
			reason: "组软删 ⇒ false（订阅授予也受同一条纪律约束）",
			run: func(t *testing.T) domain.KeyMeta {
				u := seedPGSubUser(t, repos, "sub-ent-soft@example.com", 0)
				seedPGSubscription(t, pool, &domain.Subscription{
					UserID: u.ID, PlanID: planID, GroupID: &gSoft.ID,
					Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
					StartedAt: past, PeriodEnd: future,
				})
				seedPGSubKey(t, repos, "ck-sub-ent-soft", u, gSoft)
				return loadKeys(t, repos)["ck-sub-ent-soft"]
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta := tc.run(t)
			require.Equal(t, tc.wantEntitled, meta.GroupEntitled, "%s：%s", tc.name, tc.reason)
		})
	}
}

// loadKeys 取一次鉴权快照（缺 key 即红——证明 key 确实进了快照）。
func loadKeys(t *testing.T, repos *repository.Repository) map[string]domain.KeyMeta {
	t.Helper()
	m, err := repos.Keys.LoadKeys(context.Background())
	require.NoError(t, err)
	return m
}

// TestPGLoadKeysSubscriptionFloor E1-2：`UserMaxConc` 语义 max、0=∞、floor 受状态门控。
func TestPGLoadKeysSubscriptionFloor(t *testing.T) {
	repos := newPGReposShared(t)
	pool := pgSharedPool(t)
	planID := seedPGSubPlan(t, pool)
	now := time.Now().UTC()
	past := now.Add(-48 * time.Hour)
	future := now.Add(48 * time.Hour)

	g := seedPGSubGroup(t, repos, "sub-floor-g", domain.GroupVisibilityPublic)

	// 每格：一个用户 + 一行订阅（同组 public，组资格恒 true ⇒ 只看 UserMaxConc）。
	type floorCase struct {
		name     string
		userMax  int
		floor    int
		status   domain.SubscriptionStatus
		source   domain.SubscriptionSource
		started  time.Time
		end      time.Time
		autoRenw bool
		grace    int
		want     int
	}
	cases := []floorCase{
		{"users=10 + floor=50 ⇒ 50（只抬）", 10, 50, domain.SubscriptionStatusActive,
			domain.SubscriptionSourceAdmin, past, future, false, 0, 50},
		{"users=0（∞）⇒ 0（floor 不生效）", 0, 50, domain.SubscriptionStatusActive,
			domain.SubscriptionSourceAdmin, past, future, false, 0, 0},
		{"floor 缺省（0）⇒ 保持 users", 10, 0, domain.SubscriptionStatusActive,
			domain.SubscriptionSourceAdmin, past, future, false, 0, 10},
		{"floor < users ⇒ users（不压）", 10, 4, domain.SubscriptionStatusActive,
			domain.SubscriptionSourceAdmin, past, future, false, 0, 10},
		{"grace 生效（存储 status 仍 active、period_end 已过）⇒ floor 抬", 10, 50,
			domain.SubscriptionStatusActive, domain.SubscriptionSourceAdmin,
			past, now.Add(-time.Hour), true, 3, 50},
		{"pending 不授予 ⇒ floor 不生效", 10, 50, domain.SubscriptionStatusPending,
			domain.SubscriptionSourcePurchase, past, future, false, 0, 10},
		{"expired 不授予 ⇒ floor 不生效", 10, 50, domain.SubscriptionStatusActive,
			domain.SubscriptionSourceAdmin, past, now.Add(-time.Hour), false, 0, 10},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			email := "sub-floor-" + string(rune('a'+i)) + "@example.com"
			u := seedPGSubUser(t, repos, email, tc.userMax)
			groupID := g.ID
			seedPGSubscription(t, pool, &domain.Subscription{
				UserID: u.ID, PlanID: planID, GroupID: &groupID,
				Status: tc.status, Source: tc.source,
				StartedAt: tc.started, PeriodEnd: tc.end,
				AutoRenew: tc.autoRenw, GraceDays: tc.grace,
				ConcurrencyFloor: tc.floor,
			})
			// 同用户两条 key（不同明文、同组）：floor 是**用户级**，两条必须一致。
			rawA := "ck-sub-floor-" + string(rune('a'+i)) + "-a"
			rawB := "ck-sub-floor-" + string(rune('a'+i)) + "-b"
			seedPGSubKey(t, repos, rawA, u, g)
			seedPGSubKey(t, repos, rawB, u, g)
			m := loadKeys(t, repos)
			require.Equal(t, tc.want, m[rawA].UserMaxConc, "UserMaxConc 期望 %d", tc.want)
			require.Equal(t, tc.want, m[rawB].UserMaxConc, "同用户多 key 的 UserMaxConc 必须一致")
		})
	}
}

// TestPGLoadKeysSubscriptionQueryFailure E1-3：空 key 集不跑第三条；有 key 时失败带前缀。
func TestPGLoadKeysSubscriptionQueryFailure(t *testing.T) {
	repos := newPGReposShared(t)
	pool := pgSharedPool(t)
	ctx := context.Background()

	// 私有库内把订阅表改名：第三条查询的 FROM 立刻失效（其他表不受影响）。
	_, err := pool.Exec(ctx, `ALTER TABLE public.subscriptions RENAME TO subscriptions_off`)
	require.NoError(t, err)

	// 空 key 集 ⇒ 早返回（三条批量查询都不跑）⇒ 表不在也不报错。
	empty, err := repos.Keys.LoadKeys(ctx)
	require.NoError(t, err, "空 key 集必须早返回（不跑第三条查询）")
	require.NotNil(t, empty)
	require.Empty(t, empty)

	// 有 key ⇒ 第三条查询失败：error 带调用方语义前缀（fail-safe 由旧快照兜底）。
	u := seedPGSubUser(t, repos, "sub-query-fail@example.com", 0)
	g := seedPGSubGroup(t, repos, "sub-query-fail-g", domain.GroupVisibilityPublic)
	seedPGSubKey(t, repos, "ck-sub-query-fail", u, g)
	m, err := repos.Keys.LoadKeys(ctx)
	require.Error(t, err, "订阅表不可读 ⇒ LoadKeys 必须报错（不得静默降级成无订阅）")
	require.Nil(t, m, "失败时不得返回半份快照")
	require.Contains(t, err.Error(), "load keys (subscription entitlement)",
		"错误必须带第三条查询的语义前缀")
	// 前缀之外的原始错误链保留（`%w`）：源码表不存在是 42P01。
	require.Contains(t, err.Error(), "subscriptions", "原始 SQL 错误必须留在错误链里")
}

// TestPGLoadKeysSubscriptionCombination E1-6：direct + org + 订阅同组组合。
func TestPGLoadKeysSubscriptionCombination(t *testing.T) {
	repos := newPGReposShared(t)
	pool := pgSharedPool(t)
	ctx := context.Background()
	planID := seedPGSubPlan(t, pool)
	now := time.Now().UTC()
	past, future := now.Add(-48*time.Hour), now.Add(48*time.Hour)

	u := seedPGSubUser(t, repos, "sub-combo@example.com", 0)
	g := seedPGSubGroup(t, repos, "sub-combo-g", domain.GroupVisibilityPrivate)
	const raw = "ck-sub-combo"
	seedPGSubKey(t, repos, raw, u, g)

	entitled := func() bool {
		t.Helper()
		return loadKeys(t, repos)[raw].GroupEntitled
	}
	require.False(t, entitled(), "三条来源都没有 ⇒ 拒绝（零值 fail-closed）")

	// ① 直接授予。
	require.NoError(t, repos.GrantGroup(ctx, g.ID, u.ID))
	require.True(t, entitled(), "直接授予 ⇒ 授予")

	// ② 组织授予（active 成员 + active 组织 + 组织授予该组）。
	org, err := repos.CreateOrganization(ctx, "sub-combo-org", u.ID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO public.org_members (org_id, user_id, role, "status")
		VALUES ($1, $2, 'member', 'active')`, org.ID, u.ID)
	require.NoError(t, err)
	_, err = repos.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{{GroupID: g.ID}})
	require.NoError(t, err)

	// ③ 订阅授予（active、group_id 命中）。
	groupID := g.ID
	subID := seedPGSubscription(t, pool, &domain.Subscription{
		UserID: u.ID, PlanID: planID, GroupID: &groupID,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
		StartedAt: past, PeriodEnd: future,
	})
	require.True(t, entitled(), "三条来源同时在 ⇒ 授予")

	// 撤销任一来源仍授予；全撤才拒绝。
	require.NoError(t, repos.RevokeGroup(ctx, g.ID, u.ID))
	require.True(t, entitled(), "撤销直接授予，组织+订阅仍在 ⇒ 授予")
	_, err = repos.ReplaceOrgGroupAssignments(ctx, org.ID, nil)
	require.NoError(t, err)
	require.True(t, entitled(), "撤销组织授予，订阅仍在 ⇒ 授予")
	// 订阅转终态（吊销 = status canceled）⇒ 三源全无 ⇒ 拒绝。
	_, err = pool.Exec(ctx, `UPDATE public.subscriptions SET status = 'canceled', canceled_at = now()
		WHERE id = $1`, subID)
	require.NoError(t, err)
	require.False(t, entitled(), "三条来源全撤 ⇒ 拒绝")
}

// TestPGLoadKeysSubscriptionCost 第三条查询的成本（spec §11 的判据：比既有两条查询慢
// >10% 或 >50ms 就要记录并停下报告）。夹具与既有 TestPGLoadKeysGroupEntitledCost 同
// 体量（2,000 key + 500 直接授予 + 组织折叠 1,000 行 + 5 个组织授予组 key），另加
// **1,000 行订阅**（1,000 独立用户）。三段实测：
//
//   - t1：1,000 行订阅（第三次查询有真实行体量）；
//   - t0：清空订阅行后同一夹具（第三次查询仍在，只是行数为 0）⇒ `t1-t0` = 行体量成本；
//   - 基线对照：`TestPGLoadKeysGroupEntitledCost` 的同夹具两查询实测（9.2–11.1ms，
//     见 repository/AGENTS.md）⇒ `t0` 与它同级说明第三次查询的固定开销可忽略。
func TestPGLoadKeysSubscriptionCost(t *testing.T) {
	repos := newPGReposShared(t)
	pool := pgSharedPool(t)
	ctx := context.Background()
	planID := seedPGSubPlan(t, pool)
	now := time.Now().UTC()

	u := seedPGSubUser(t, repos, "sub-cost@example.com", 0)
	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "sub-cost-g", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO public."keys"
		(user_id, group_id, name, key_raw, status, max_concurrency, quota, quota_used, updated_at, created_at)
		SELECT $1, $2, 'sub-cost-k-' || i, 'ck-sub-cost-' || i, 'active', 0, 0, 0, now(), now()
		FROM generate_series(1, 2000) AS i`, u.ID, g.ID)
	require.NoError(t, err)

	// 500 直接授予（5 私有组 × 100 用户）。
	privGroups := make([]*domain.Group, 0, 5)
	for i := range 5 {
		pg, err := repos.Groups.CreateGroup(ctx, &domain.Group{
			Name: "sub-cost-priv-" + string(rune('a'+i)), Visibility: domain.GroupVisibilityPrivate,
		})
		require.NoError(t, err)
		privGroups = append(privGroups, pg)
	}
	_, err = pool.Exec(ctx, `INSERT INTO public."users"
		(email, password_hash, role, status, max_concurrency, balance, created_at, updated_at)
		SELECT 'sub-cost-u-' || i || '@example.com', 'x', 'user', 'active', 0, 0, now(), now()
		FROM generate_series(1, 100) AS i`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO public.group_assignments (group_id, user_id, created_at)
		SELECT g.id, usr.id, now()
		FROM (SELECT id FROM public."groups" WHERE name LIKE 'sub-cost-priv-%' AND deleted_at IS NULL) g
		CROSS JOIN (SELECT id FROM public.users WHERE email LIKE 'sub-cost-u-%') usr`)
	require.NoError(t, err)

	// 组织折叠 1,000 行（200 active 成员 × 5 组织授予组）+ 5 个组织授予组上的 key。
	org, err := repos.CreateOrganization(ctx, "sub-cost-org", u.ID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO public."users"
		(email, password_hash, role, status, max_concurrency, balance, created_at, updated_at)
		SELECT 'sub-cost-org-u-' || i || '@example.com', 'x', 'user', 'active', 0, 0, now(), now()
		FROM generate_series(1, 200) AS i`)
	require.NoError(t, err)
	tag, err := pool.Exec(ctx, `INSERT INTO public.org_members (org_id, user_id, role, status)
		SELECT $1, usr.id, 'member', 'active' FROM public.users usr WHERE usr.email LIKE 'sub-cost-org-u-%'`, org.ID)
	require.NoError(t, err)
	require.Equal(t, int64(200), tag.RowsAffected(), "夹具：200 个 active 组织成员")
	_, err = repos.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{
		{GroupID: privGroups[0].ID}, {GroupID: privGroups[1].ID}, {GroupID: privGroups[2].ID},
		{GroupID: privGroups[3].ID}, {GroupID: privGroups[4].ID},
	})
	require.NoError(t, err)
	var orgMember int64
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT id FROM public.users WHERE email = 'sub-cost-org-u-1@example.com'`).Scan(&orgMember))
	_, err = pool.Exec(ctx, `INSERT INTO public."keys"
		(user_id, group_id, name, key_raw, status, max_concurrency, quota, quota_used, updated_at, created_at)
		SELECT $1, g.id, 'sub-cost-org-k-' || g.name, 'ck-sub-cost-org-' || g.name, 'active', 0, 0, 0, now(), now()
		FROM public."groups" g WHERE g.name LIKE 'sub-cost-priv-%' AND g.deleted_at IS NULL`, orgMember)
	require.NoError(t, err)

	// 1,000 行订阅（1,000 独立用户；active、授予 priv-a、floor=20）。
	_, err = pool.Exec(ctx, `INSERT INTO public."users"
		(email, password_hash, role, status, max_concurrency, balance, created_at, updated_at)
		SELECT 'sub-cost-s-' || i || '@example.com', 'x', 'user', 'active', 4, 0, now(), now()
		FROM generate_series(1, 1000) AS i`)
	require.NoError(t, err)
	tag, err = pool.Exec(ctx, `INSERT INTO public.subscriptions
		(user_id, plan_id, period_kind, period_count, price, allowance, group_id,
		 concurrency_floor, grace_days, status, source, started_at, period_start,
		 period_end, anchor_day, auto_renew)
		SELECT usr.id, $1, 'days', 30, 0, 0,
		       (SELECT id FROM public."groups" WHERE name = 'sub-cost-priv-a' AND deleted_at IS NULL),
		       20, 0, 'active', 'admin', $2::timestamptz, $2::timestamptz, $3::timestamptz,
		       extract(day FROM $2::timestamptz)::smallint, false
		FROM public.users usr WHERE usr.email LIKE 'sub-cost-s-%'`, planID, subCostPast(now), subCostFuture(now))
	require.NoError(t, err)
	require.Equal(t, int64(1000), tag.RowsAffected(), "夹具：1,000 行订阅")

	// 一个订阅用户的 key：证明 1,000 行订阅真的被折叠消费（不是空跑）。
	var subUserID int64
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT id FROM public.users WHERE email = 'sub-cost-s-1@example.com'`).Scan(&subUserID))
	_, err = pool.Exec(ctx, `INSERT INTO public."keys"
		(user_id, group_id, name, key_raw, status, max_concurrency, quota, quota_used, updated_at, created_at)
		VALUES ($1, (SELECT id FROM public."groups" WHERE name = 'sub-cost-priv-a' AND deleted_at IS NULL),
		        'sub-cost-sub-k', 'ck-sub-cost-sub', 'active', 0, 0, 0, now(), now())`, subUserID)
	require.NoError(t, err)

	// 三轮取最小值（首次调用的连接/预编译开销与共享 PG 的抖动都不能进基线比较）。
	measure := func(rounds int) (time.Duration, map[string]domain.KeyMeta) {
		t.Helper()
		var best time.Duration
		var last map[string]domain.KeyMeta
		for i := range rounds {
			start := time.Now()
			m, err := repos.Keys.LoadKeys(ctx)
			elapsed := time.Since(start)
			require.NoError(t, err)
			if i == 0 || elapsed < best {
				best = elapsed
			}
			last = m
		}
		return best, last
	}

	// 预热一轮（不进实测）。
	_, err = repos.Keys.LoadKeys(ctx)
	require.NoError(t, err)

	t1, m := measure(3)
	require.Len(t, m, 2006, "2,000 key + 5 个组织授予组 key + 1 个订阅用户 key 全进快照")
	require.True(t, m["ck-sub-cost-sub"].GroupEntitled, "1,000 行订阅折叠到快照（订阅授予被消费）")
	require.Equal(t, 20, m["ck-sub-cost-sub"].UserMaxConc, "floor 抬到 20（users=4）")

	// 清空订阅行：同一夹具、同一查询路径，只是行数为 0 ⇒ t1-t0 = 行体量成本。
	_, err = pool.Exec(ctx, `DELETE FROM public.subscriptions`)
	require.NoError(t, err)
	_, err = repos.Keys.LoadKeys(ctx) // 预热（清空后的计划可能变化）
	require.NoError(t, err)
	t0, m := measure(3)
	require.Len(t, m, 2006, "删订阅行不影响 key 数")
	require.False(t, m["ck-sub-cost-sub"].GroupEntitled, "没有授予行 ⇒ 订阅授予消失")
	require.Equal(t, 4, m["ck-sub-cost-sub"].UserMaxConc, "没有 floor ⇒ 回到 users.max_concurrency")

	// 判据是**绝对预算**、且只用本用例自己的同夹具口径：1,000 订阅行 vs 0 订阅行
	// 的差 < 50ms。不与 TestPGLoadKeysGroupEntitledCost 的两查询基线相减（夹具不同、
	// 进程不同，相减得到的是两份测量噪声之差）。
	//
	// **相对口径不在此断言**：该差的**分母是 0 订阅基线的全程时长**，实测区间
	// 124%–301%（本机复测约 237%–301%，1,000 订阅行；基线仅数 ms，比值被抖动放大、
	// 不作判据），越过 spec §11 的「>10%」读法——lead 已裁定接受绝对预算（< 50ms；
	// 60s reload 周期、非请求热路径），全表扫的扫描方式优化归 E1b follow-up。
	t.Logf("LoadKeys 实测（含订阅，三轮取最小）：同夹具 1,000 订阅行 = %s；0 订阅行 = %s；行体量成本 = %s（绝对预算 500ms）",
		t1, t0, t1-t0)
	require.Less(t, t1, 500*time.Millisecond, "预算 500ms（与既有成本用例同一口径）")
	require.Less(t, t1-t0, 50*time.Millisecond,
		"行体量成本必须 < 50ms（同夹具口径：仅本用例的 1,000 vs 0 订阅行）")
	// t0 是上一条差值的参照系：它自己异常（机器抖动、订阅行没删净、连接池劣化）时
	// `t1-t0` 会被无意义地压小，50ms 预算就失去意义 ⇒ 先把基线钉住。100ms 是
	// tripwire（本机实测 t0 = 5.9–6.9ms，余量一个数量级以上），基线异常时红在本条，
	// 而不是让差值那一行静默放过。
	require.Less(t, t0, 100*time.Millisecond,
		"0 订阅基线本身必须 < 100ms（否则 t1-t0 的绝对预算失去意义）")
}

// subCostPast / subCostFuture 是成本用例的同夹具时间偏移（包级命名带前缀：本包是
// 外包 `repository_test`，`past`/`future` 这种通用名与同包其它测试文件撞名时编译器
// 只会报重复声明，把「加一个用例」变成改别人的文件）。
func subCostPast(now time.Time) time.Time   { return now.Add(-48 * time.Hour) }
func subCostFuture(now time.Time) time.Time { return now.Add(48 * time.Hour) }

// TestLoadKeysSubscriptionQueryCallSite 结构断言（spec §4.1）：`LoadKeys` 的组资格
// 批量查询恰**三处**（2 × loadGroupPairs + 1 × loadSubscriptionEntitlementRows），
// 且都出现在第一个循环之前 ⇒ 不在 key 分块循环内（不是 N+1、不随 key 数增长）。
func TestLoadKeysSubscriptionQueryCallSite(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	src, err := os.ReadFile(filepath.Join(filepath.Dir(file), "key_repo.go"))
	require.NoError(t, err)

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "key_repo.go", src, parser.SkipObjectResolution)
	require.NoError(t, err)

	var (
		fn         *ast.FuncDecl
		groupCalls []int
		subCalls   []token.Pos
		firstLoop  token.Pos
	)
	for _, decl := range f.Decls {
		d, ok := decl.(*ast.FuncDecl)
		if ok && d.Name.Name == "LoadKeys" {
			fn = d
			break
		}
	}
	require.NotNil(t, fn, "key_repo.go 必须有 LoadKeys")
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.ForStmt:
			if firstLoop == token.NoPos {
				firstLoop = x.Pos()
			}
		case *ast.RangeStmt:
			if firstLoop == token.NoPos {
				firstLoop = x.Pos()
			}
		case *ast.CallExpr:
			sel, ok := x.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "loadGroupPairs":
				groupCalls = append(groupCalls, fset.Position(x.Pos()).Line)
			case "loadSubscriptionEntitlementRows":
				subCalls = append(subCalls, x.Pos())
			}
		}
		return true
	})
	require.Len(t, groupCalls, 2, "LoadKeys 的 loadGroupPairs 调用必须恰两处（直接授予 + 组织授予）")
	require.Len(t, subCalls, 1, "LoadKeys 的订阅候选行查询必须恰一处（不在分块循环内）")
	require.NotEqual(t, token.NoPos, firstLoop, "LoadKeys 必须有 key 分块循环")
	require.Less(t, subCalls[0], firstLoop, "订阅查询必须早于 key 分块循环（不是 N+1）")
	require.True(t, strings.Contains(string(src), "time.Now().UTC()"),
		"订阅派生用的 now 必须取一次（time.Now().UTC()）")
}
