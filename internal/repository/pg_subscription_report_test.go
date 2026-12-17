// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// 订阅运营报表的**真实 PostgreSQL** 用例（任务 spec `subscription-reports` §8 的
// F1/F3/F4 证据；设计 `subscription-plans` v14 §12）。
//
// 为什么必须上真库：六组口径的判据全在 SQL 里（窗口半开、`settled_at IS NULL` 的
// MRR 取价、`settled_at IS NOT NULL` 的使用率分母、`period_end` 窗口、软删套餐名的
// LEFT JOIN、`canceled_at`/`period_end` 的近似终止计数）——fake 只能验 Go 侧折叠，
// 验不了这些谓词。
//
// 本文件同时在包内跑 **A15 门**：报表读面（`subscription_report_repo.go` /
// `subscription_report_sql.go` / service 的 `subscription_report.go`）必须被
// `TestStatsSurfacesIgnoreUsageLogs` 的扫描面覆盖，且字符串字面量里不得出现
// `usage_logs`（报表只读运营表，不读用量明细、不读聚合桶）。
//
// 时间全部固定（`2026-11` 的窗口），零墙钟依赖。

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// subReportDB 迁移后的真库 + Repository（与 p5StatsDB 同款基座：版本化迁移建出的
// 0023 四表都在；不跑 ent automigrate）。
func subReportDB(t *testing.T) (*Repository, *pgxpool.Pool) {
	t.Helper()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := NewWithPG(context.Background(), entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	return repos, pool
}

// 报表窗口：2026-11-01 → 2026-12-01（UTC，半开区间）。
var (
	subReportFrom = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	subReportTo   = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
)

// subReportUser 建一个用户（`subscriptions_one_active_user` 是 per-user 的部分唯一
// 索引 ⇒ 每个在期订阅都要有独立用户）。
func subReportUser(t *testing.T, repos *Repository, email string) *domain.User {
	t.Helper()
	u, err := repos.CreateUser(context.Background(), &domain.User{
		Email: email, PasswordHash: "x", Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	return u
}

// subReportPlan 建一个套餐（months/1）。
func subReportPlan(t *testing.T, repos *Repository, name string, price int64) *domain.SubscriptionPlan {
	t.Helper()
	p, err := repos.CreatePlan(context.Background(), &domain.SubscriptionPlan{
		Name: name, PeriodKind: domain.PeriodKindMonths, PeriodCount: 1,
		Price: price, Allowance: price, Enabled: true, GraceDays: 3,
	})
	require.NoError(t, err)
	return p
}

// subReportSub 建一条订阅行（`status`/`price`/`period_end` 是报表读的字段）。
func subReportSub(t *testing.T, repos *Repository, user *domain.User, plan *domain.SubscriptionPlan,
	status domain.SubscriptionStatus, price int64, periodStart, periodEnd time.Time,
) *domain.Subscription {
	t.Helper()
	sub, err := repos.CreateSubscription(context.Background(), &domain.Subscription{
		UserID: user.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: price, Allowance: plan.Allowance, GraceDays: plan.GraceDays,
		Status: status, Source: domain.SubscriptionSourceAdmin,
		StartedAt: periodStart, PeriodStart: periodStart, PeriodEnd: periodEnd,
		AnchorDay: periodStart.Day(),
	})
	require.NoError(t, err)
	if status == domain.SubscriptionStatusCanceled {
		require.NoError(t, repos.SetCanceledAt(context.Background(), sub.ID, periodStart.Add(time.Hour)))
	}
	return sub
}

// subReportCycle 插入一个周期行；settle != nil 时按给定原因/未用额收口。
// price == nil ⇒ 用套餐价（否则写入给定**实收价**——MRR 取的就是这一列）。
func subReportCycle(t *testing.T, repos *Repository, sub *domain.Subscription, plan *domain.SubscriptionPlan,
	idx int, periodStart, periodEnd time.Time, granted int64, settle *domain.SubscriptionCloseReason, unused int64,
	price *int64,
) int64 {
	t.Helper()
	effectivePrice := plan.Price
	if price != nil {
		effectivePrice = *price
	}
	id, ok, err := repos.InsertCycle(context.Background(), &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: idx, Segment: 0, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: effectivePrice, Allowance: plan.Allowance,
		PeriodStart: periodStart, PeriodEnd: periodEnd,
		GrantedAmount: granted, ProrationBP: 10000, ChargedAmount: granted,
	})
	require.NoError(t, err)
	require.True(t, ok)
	if settle != nil {
		_, err := repos.SetCycleSettled(context.Background(), id, *settle, unused)
		require.NoError(t, err)
	}
	return id
}

// subReportOrder 直插一张订阅订单（`kind`/`subscription_id` 是 raw 列，ent 写不进去；
// 报表只读这些列，所以用 raw SQL 造夹具是**测量对象本身**，不是绕过被测代码）。
func subReportOrder(t *testing.T, pool *pgxpool.Pool, outTradeNo string, userID int64,
	credit int64, paidAt time.Time, status, kind string, subID *int64,
) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO public.orders
			(out_trade_no, user_id, provider, account_key, status, credit_milli, pay_minor,
			 currency, rate_micro, pay_type, created_at, paid_at, expires_at, kind, subscription_id)
		VALUES ($1, $2, 'epay', 'acc', $3, $4, 1, 'CNY', 1000000, 'alipay', $5, $6, $7, $8, $9)`,
		outTradeNo, userID, status, credit, paidAt.Add(-time.Minute), paidAt, paidAt.Add(time.Hour), kind, subID)
	require.NoError(t, err)
}

func TestPGSubscriptionReportPaymentWindows(t *testing.T) {
	ctx := t.Context()
	repos, pool := subReportDB(t)
	plan := subReportPlan(t, repos, "cash", 100)
	sub := subReportSub(t, repos, subReportUser(t, repos, "cash@example.com"), plan,
		domain.SubscriptionStatusActive, plan.Price, subReportFrom, subReportTo)
	// 两单都在付款前一天的 23:59 创建；恰于 UTC 零点付款，只进右侧窗口。
	from, to := subReportFrom, subReportFrom.AddDate(0, 0, 1)
	subReportOrder(t, pool, "from", sub.UserID, 11, from, "paid", "subscription", &sub.ID)
	subReportOrder(t, pool, "to", sub.UserID, 22, to, "paid", "subscription", &sub.ID)
	subReportOrder(t, pool, "pending", sub.UserID, 33, from, "pending", "subscription", &sub.ID)
	subReportOrder(t, pool, "topup", sub.UserID, 44, from, "paid", "topup", nil)
	subReportOrder(t, pool, "undated", sub.UserID, 55, to, "paid", "subscription", &sub.ID)
	_, err := pool.Exec(ctx, `UPDATE public.orders SET paid_at = NULL WHERE out_trade_no = 'undated'`)
	require.NoError(t, err)

	before, err := repos.SubscriptionReportFacts(ctx, from.AddDate(0, 0, -1), from)
	require.NoError(t, err)
	require.Empty(t, before.CashFlow)
	day, err := repos.SubscriptionReportFacts(ctx, from, to)
	require.NoError(t, err)
	require.Equal(t, []SubscriptionReportCashFlowDay{{Day: "2026-11-01", Amount: 11}}, day.CashFlow)
	next, err := repos.SubscriptionReportFacts(ctx, to, to.AddDate(0, 0, 1))
	require.NoError(t, err)
	require.Equal(t, []SubscriptionReportCashFlowDay{{Day: "2026-11-02", Amount: 22}}, next.CashFlow)
}

func TestPGSubscriptionReportMissingUpgradeSegment(t *testing.T) {
	ctx := t.Context()
	repos, pool := subReportDB(t)
	plan := subReportPlan(t, repos, "gap", 100)
	sub := subReportSub(t, repos, subReportUser(t, repos, "gap@example.com"), plan,
		domain.SubscriptionStatusActive, plan.Price, subReportFrom, subReportTo)
	other := subReportSub(t, repos, subReportUser(t, repos, "other@example.com"), plan,
		domain.SubscriptionStatusActive, plan.Price, subReportFrom, subReportTo)
	// 缺 (sub,0,1)：同槽隔段、同订阅异槽、异订阅同槽都不能借用。最大段号也没有后继。
	_, err := pool.Exec(ctx, `INSERT INTO public.subscription_cycles
		(subscription_id, cycle_index, segment, plan_id, period_kind, period_count, price, allowance,
		 period_start, period_end, unused_amount, settled_at, close_reason, credit_discount, charged_amount, granted_amount)
		VALUES
		($1, 0, 0,          $3, 'days', 30, 100, 1000, $4, $5, 31, $5, 'upgrade', 10, 20, 100),
		($1, 0, 2,          $3, 'days', 30, 100, 1000, $4, $5, 42, $5, 'expire',  11, 21, 101),
		($1, 1, 2147483647, $3, 'days', 30, 100, 1000, $4, $5, 70, $5, 'upgrade', 12, 22, 102),
		($1, 2, 1,          $3, 'days', 30, 100, 1000, $4, $5,  0, NULL, NULL,    13, 23, 103),
		($2, 0, 1,          $3, 'days', 30, 100, 1000, $4, $5,  0, NULL, NULL,    14, 24, 104)`,
		sub.ID, other.ID, plan.ID, subReportFrom.AddDate(0, 0, -30), subReportFrom)
	require.NoError(t, err)
	facts, err := repos.SubscriptionReportFacts(ctx, subReportFrom, subReportTo)
	require.NoError(t, err)
	require.Equal(t, []SubscriptionReportCloseReasonRow{
		{Reason: "expire", Unused: 42, CreditDiscount: 11, Charged: 21, Granted: 101},
		{Reason: "upgrade", Unused: 101},
	}, facts.CloseReasons)
}

// TestPGSubscriptionReportFacts 七段只读事实的**真库**口径（F1）：
//
//   - 现金流：只算 `kind='subscription' AND status='paid'`，按 `paid_at` 的 UTC 日桶；
//   - MRR：`active/grace` 优先取未收口周期价、无未收口周期回退订阅价；pending 不计；
//   - 套餐分布：`period_end ∈ [from,to)`（含未收口周期）；
//   - 授信使用率：**只统计已收口周期**（未收口周期的 unused 恒 0，计入会假报 100%）；
//   - 收口原因：expire/revoke/upgrade 三个分组；
//   - 状态计数：当前派生载体的分布；
//   - 终止/期初分母：近似口径（取消时间 ∪ expired 终态的期末；from 时刻在期内的订阅）。
func TestPGSubscriptionReportFacts(t *testing.T) {
	repos, pool := subReportDB(t)
	ctx := context.Background()
	const u = domain.MoneyUnitsPerUSD

	// 套餐：A（在期订阅多）、B（升级目标）、D（软删，只验名称可读）。
	planA := subReportPlan(t, repos, "plan-A", 10*u)
	planB := subReportPlan(t, repos, "plan-B", 100*u)
	planD := subReportPlan(t, repos, "plan-D", 7*u)
	require.NoError(t, repos.SoftDeletePlan(ctx, planD.ID))

	// 订阅（每个在期订阅一个独立用户——一人一活跃的部分唯一索引）。
	actA := subReportSub(t, repos, subReportUser(t, repos, "a@example.com"), planA,
		domain.SubscriptionStatusActive, 10*u, subReportFrom.AddDate(0, 0, -40), subReportFrom.AddDate(0, 0, 20))
	graceB := subReportSub(t, repos, subReportUser(t, repos, "b@example.com"), planB,
		domain.SubscriptionStatusGrace, planB.Price, subReportFrom.AddDate(0, 0, -3), subReportFrom.AddDate(0, 0, 27))
	noOpen := subReportSub(t, repos, subReportUser(t, repos, "c@example.com"), planA,
		domain.SubscriptionStatusActive, 10*u, subReportFrom.AddDate(0, 0, -60), subReportFrom.AddDate(0, 0, -30))
	_ = subReportSub(t, repos, subReportUser(t, repos, "d@example.com"), planA,
		domain.SubscriptionStatusPending, 10*u, subReportTo.AddDate(0, 0, 5), subReportTo.AddDate(0, 1, 5))
	canceled := subReportSub(t, repos, subReportUser(t, repos, "e@example.com"), planD,
		domain.SubscriptionStatusCanceled, 7*u, subReportFrom.AddDate(0, 0, 1), subReportFrom.AddDate(0, 0, 2))
	expiredIn := subReportSub(t, repos, subReportUser(t, repos, "f@example.com"), planB,
		domain.SubscriptionStatusExpired, 5*u, subReportFrom.AddDate(0, 0, 1), subReportFrom.AddDate(0, 0, 3))
	subReportSub(t, repos, subReportUser(t, repos, "g@example.com"), planB,
		domain.SubscriptionStatusExpired, 5*u, subReportFrom.AddDate(0, 0, -60), subReportFrom.AddDate(0, 0, -30))

	// 周期行：
	//   c1 计划 A：已收口（expire，unused 20u）——使用率与收口原因都计；
	//   c2 计划 A：未收口（period_end 在窗口内）——分布计、使用率**不**计；
	//   c3 计划 A 升 B：旧段收口 unused 4u，新段 granted 90u / discount 4u / charged 86u；
	//   c4 计划 D：revoke（unused 10u）；
	//   c5 计划 B：expire（unused 0）；
	//   c6 计划 A：period_end 在窗口外——分布/使用率都不计。
	expire := domain.SubscriptionCloseReasonExpire
	revoke := domain.SubscriptionCloseReasonRevoke
	upgrade := domain.SubscriptionCloseReasonUpgrade
	// 未收口周期的**实收价**（≠ 订阅锁定价 10u）：MRR 必须取这一列。
	openPrice := int64(12 * u)
	subReportCycle(t, repos, actA, planA, 0,
		subReportFrom.AddDate(0, 0, -30), subReportFrom.AddDate(0, 0, 1), 100*u, &expire, 20*u, nil)
	subReportCycle(t, repos, actA, planA, 1,
		subReportFrom.AddDate(0, 0, -10), subReportFrom.AddDate(0, 0, 10), 100*u, nil, 0, &openPrice)
	subReportCycle(t, repos, graceB, planA, 0,
		graceB.PeriodStart, graceB.PeriodEnd, 10*u, &upgrade, 4*u, nil)
	upgradeID, inserted, err := repos.InsertCycle(ctx, &domain.SubscriptionCycle{
		SubscriptionID: graceB.ID, CycleIndex: 0, Segment: 1, PlanID: planB.ID,
		PeriodKind: planB.PeriodKind, PeriodCount: planB.PeriodCount,
		Price: planB.Price, Allowance: planB.Allowance, PeriodStart: subReportFrom, PeriodEnd: graceB.PeriodEnd,
	})
	require.NoError(t, err)
	require.True(t, inserted)
	require.NoError(t, repos.UpdateCycleUpgrade(ctx, upgradeID, string(domain.SubscriptionChangeUpgrade),
		9000, 90*u, 4*u, 86*u, nil, nil))
	subReportCycle(t, repos, canceled, planD, 0,
		subReportFrom.AddDate(0, 0, 1), subReportFrom.AddDate(0, 0, 2), 100*u, &revoke, 10*u, nil)
	subReportCycle(t, repos, expiredIn, planB, 0,
		subReportFrom.AddDate(0, 0, 1), subReportFrom.AddDate(0, 0, 3), 50*u, &expire, 0, nil)
	subReportCycle(t, repos, noOpen, planA, 0,
		subReportFrom.AddDate(0, 0, -60), subReportFrom.AddDate(0, 0, -30), 100*u, &expire, 0, nil)

	// 订单：两笔同日（11-05，100u+50u）、一笔 11-06（20u）；另有 pending / topup /
	// 窗口外各一笔，都不得进现金流。
	subID := actA.ID
	subReportOrder(t, pool, "rep-1", actA.UserID, 100*u, time.Date(2026, 11, 5, 8, 0, 0, 0, time.UTC),
		"paid", "subscription", &subID)
	subReportOrder(t, pool, "rep-2", actA.UserID, 50*u, time.Date(2026, 11, 5, 20, 0, 0, 0, time.UTC),
		"paid", "subscription", &subID)
	subReportOrder(t, pool, "rep-3", actA.UserID, 20*u, time.Date(2026, 11, 6, 1, 0, 0, 0, time.UTC),
		"paid", "subscription", &subID)
	subReportOrder(t, pool, "rep-pending", actA.UserID, 999*u, time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC),
		"pending", "subscription", &subID)
	subReportOrder(t, pool, "rep-topup", actA.UserID, 777*u, time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC),
		"paid", "topup", nil)
	subReportOrder(t, pool, "rep-out", actA.UserID, 555*u, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
		"paid", "subscription", &subID)

	facts, err := repos.SubscriptionReportFacts(ctx, subReportFrom, subReportTo)
	require.NoError(t, err)

	// ① 现金流：两个 UTC 日桶（同日两笔合并），pending/topup/窗口外全部排除。
	require.Equal(t, []SubscriptionReportCashFlowDay{
		{Day: "2026-11-05", Amount: 150 * u},
		{Day: "2026-11-06", Amount: 20 * u},
	}, facts.CashFlow)

	// ② MRR：active/grace 三行，价按「当前未收口周期价优先、否则订阅价」：
	//    actA 的未收口周期实际价 12u（≠ 订阅价 10u）⇒ 走 12u；noOpen 没有未收口周期
	//    ⇒ 回退订阅价 10u；graceB 的未收口周期价 100u。pending/canceled/expired 全不计。
	require.Equal(t, []SubscriptionReportMRRRow{
		{PlanID: planA.ID, Name: "plan-A", PeriodKind: domain.PeriodKindMonths, PeriodCount: 1,
			Price: 10 * u, Active: 1},
		{PlanID: planA.ID, Name: "plan-A", PeriodKind: domain.PeriodKindMonths, PeriodCount: 1,
			Price: 12 * u, Active: 1},
		{PlanID: planB.ID, Name: "plan-B", PeriodKind: domain.PeriodKindMonths, PeriodCount: 1,
			Price: 100 * u, Active: 1},
	}, facts.MRR)

	// ③ 套餐分布：period_end 在窗口内的周期行（含未收口 c2 和 c3 新段；c6 在窗口外不计）。
	//    planD 已软删，名称仍必须可读（LEFT JOIN 不过滤 deleted_at）。
	require.Equal(t, []SubscriptionReportPlanRow{
		{PlanID: planA.ID, Name: "plan-A", Cycles: 3, Granted: 210 * u},
		{PlanID: planB.ID, Name: "plan-B", Cycles: 2, Granted: 140 * u},
		{PlanID: planD.ID, Name: "plan-D", Cycles: 1, Granted: 100 * u},
	}, facts.PlanDistribution)

	// ④ 授信使用率：只统计**已收口**周期（排除 c2 和 c3 新段）。
	require.Equal(t, []SubscriptionReportCreditRow{
		{PlanID: planA.ID, Name: "plan-A", Granted: 110 * u, Unused: 24 * u},
		{PlanID: planB.ID, Name: "plan-B", Granted: 50 * u, Unused: 0},
		{PlanID: planD.ID, Name: "plan-D", Granted: 100 * u, Unused: 10 * u},
	}, facts.CreditUsage)

	// ⑤ 收口原因：expire（c1 20u + c5 0u）、revoke（c4 10u）、upgrade（c3 四值分列）。
	require.Equal(t, []SubscriptionReportCloseReasonRow{
		{Reason: "expire", Unused: 20 * u, Granted: 150 * u, Charged: 150 * u},
		{Reason: "revoke", Unused: 10 * u, Granted: 100 * u, Charged: 100 * u},
		{Reason: "upgrade", Unused: 4 * u, CreditDiscount: 4 * u, Charged: 86 * u, Granted: 90 * u},
	}, facts.CloseReasons)

	// ⑥ 状态计数（当前派生载体；status 列原样分组）。
	require.Equal(t, []SubscriptionReportStatusRow{
		{Status: "active", Count: 2},
		{Status: "canceled", Count: 1},
		{Status: "expired", Count: 2},
		{Status: "grace", Count: 1},
		{Status: "pending", Count: 1},
	}, facts.StatusCounts)

	// ⑦ 终止（近似：canceled_at ∈ 窗口 1 行 ∪ expired 且 period_end ∈ 窗口 1 行）
	//    与期初分母（from 时刻在期内的 distinct 订阅 = actA 的 c2 + graceB 的 c3）。
	require.Equal(t, int64(2), facts.Terminated)
	require.Equal(t, int64(2), facts.OpeningBase)

	// 窗口外 / 空库：零值 + 空切片（不是错误）。
	empty, err := repos.SubscriptionReportFacts(ctx,
		subReportFrom.AddDate(-2, 0, 0), subReportFrom.AddDate(-1, 0, 0))
	require.NoError(t, err)
	require.Empty(t, empty.CashFlow)
	require.Empty(t, empty.PlanDistribution)
	require.Empty(t, empty.CreditUsage)
	require.Empty(t, empty.CloseReasons)
	require.Zero(t, empty.Terminated)
	require.Zero(t, empty.OpeningBase)
	require.NotEmpty(t, empty.MRR, "MRR 是时点量：与窗口无关（窗口外也返回当前在期订阅）")
	require.NotEmpty(t, empty.StatusCounts, "状态计数同理")
}

// TestPGSubscriptionReportWindowBoundaries 窗口边界：`period_end` 是**半开区间**
// `[from, to)` 判据（`from` 侧含、`to` 侧不含），期初分母用 `period_start <= from
// < period_end`（两侧都严格，`period_end == from` 不算覆盖）。
func TestPGSubscriptionReportWindowBoundaries(t *testing.T) {
	repos, _ := subReportDB(t)
	ctx := context.Background()
	const u = domain.MoneyUnitsPerUSD
	plan := subReportPlan(t, repos, "edge", u)
	sub := subReportSub(t, repos, subReportUser(t, repos, "edge@example.com"), plan,
		domain.SubscriptionStatusActive, u, subReportFrom, subReportTo)
	expire := domain.SubscriptionCloseReasonExpire
	// 四个边界：from−1ns（不含）、from（含）、to−1ns（含）、to（不含）。
	subReportCycle(t, repos, sub, plan, 0,
		subReportFrom.AddDate(0, 0, -30), subReportFrom.Add(-time.Nanosecond), 5*u, &expire, 0, nil)
	subReportCycle(t, repos, sub, plan, 1,
		subReportFrom.AddDate(0, 0, -30), subReportFrom, 10*u, &expire, 0, nil)
	subReportCycle(t, repos, sub, plan, 2,
		subReportFrom.AddDate(0, 0, -1), subReportTo.Add(-time.Nanosecond), 20*u, &expire, 0, nil)
	subReportCycle(t, repos, sub, plan, 3,
		subReportFrom.AddDate(0, 0, -1), subReportTo, 40*u, &expire, 0, nil)

	// 第二订阅：全部周期都在 from 之后（`period_start > from`）⇒ 不进期初分母。
	late := subReportSub(t, repos, subReportUser(t, repos, "late@example.com"), plan,
		domain.SubscriptionStatusActive, u, subReportFrom, subReportTo)
	// 期末落在窗口内（to−1h）：分布要统计它，但 period_start > from ⇒ 不进期初分母。
	subReportCycle(t, repos, late, plan, 0,
		subReportFrom.Add(time.Hour), subReportTo.Add(-time.Hour), 7*u, &expire, 0, nil)

	facts, err := repos.SubscriptionReportFacts(ctx, subReportFrom, subReportTo)
	require.NoError(t, err)
	require.Len(t, facts.PlanDistribution, 1)
	require.Equal(t, int64(3), facts.PlanDistribution[0].Cycles,
		"period_end ∈ [from,to)：from 含、to 不含、from−1ns 不含（3 行）")
	require.Equal(t, 10*u+20*u+7*u, facts.PlanDistribution[0].Granted)

	// 期初分母：只有 `period_start <= from < period_end` 的订阅读入 ⇒ sub 的 idx2
	// 覆盖 from（idx1 的 period_end == from 不算覆盖），late 的周期全部在 from 之后。
	require.Equal(t, int64(1), facts.OpeningBase,
		"period_end == from 的周期不算覆盖 from；period_start > from 的订阅不进分母")
}

// TestPGSubscriptionReportPruneEvents 事件保留期清理（F4 的 repository 面）：
//
//   - 只删 `created_at < cutoff`（保留期内的事件必须留下）；
//   - 单次删除有界（batch 上限生效）：先删最老的 N 行，剩下的下一轮继续；
//   - 只影响 `subscription_events`（账本表不动）。
func TestPGSubscriptionReportPruneEvents(t *testing.T) {
	repos, pool := subReportDB(t)
	ctx := context.Background()
	const u = domain.MoneyUnitsPerUSD
	plan := subReportPlan(t, repos, "prune", u)
	sub := subReportSub(t, repos, subReportUser(t, repos, "prune@example.com"), plan,
		domain.SubscriptionStatusActive, u, subReportFrom, subReportTo)
	cycle := subReportCycle(t, repos, sub, plan, 0, subReportFrom, subReportTo, 10*u, nil, 0, nil)

	cutoff := subReportFrom
	insert := func(action string, at time.Time) int64 {
		var id int64
		require.NoError(t, pool.QueryRow(ctx, `
			INSERT INTO public.subscription_events
				(subscription_id, cycle_index, action, actor_kind, actor_id, detail, created_at)
			VALUES ($1, NULL, $2, 'worker', 0, NULL, $3) RETURNING id`,
			sub.ID, action, at.UTC()).Scan(&id))
		return id
	}
	// 三条过期（cutoff 之前）+ 两条保留期内（cutoff 之后，含边界等于 cutoff 的一条）。
	insert("renewed", cutoff.Add(-3*time.Hour))
	insert("renewed", cutoff.Add(-2*time.Hour))
	old3 := insert("expired", cutoff.Add(-time.Hour))
	keepEdge := insert("expired", cutoff)
	keepNew := insert("canceled_by_user", cutoff.Add(time.Hour))

	// 有界批：batch=2 ⇒ 只删最老的两条，剩一条等下一轮。
	n, err := repos.PruneSubscriptionEvents(ctx, cutoff, 2)
	require.NoError(t, err)
	require.Equal(t, int64(2), n, "单批删除受 batch 约束（有界维护，不是扫全表）")

	var remaining []int64
	rows, err := pool.Query(ctx, `SELECT id FROM public.subscription_events ORDER BY id`)
	require.NoError(t, err)
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		remaining = append(remaining, id)
	}
	require.NoError(t, rows.Err())
	rows.Close()
	require.Equal(t, []int64{old3, keepEdge, keepNew}, remaining,
		"保留期内（含 created_at == cutoff）的事件不得删除；过期行按最老优先")

	// 下一轮继续删剩下的过期行；再下一轮是幂等空操作。
	n, err = repos.PruneSubscriptionEvents(ctx, cutoff, 500)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	n, err = repos.PruneSubscriptionEvents(ctx, cutoff, 500)
	require.NoError(t, err)
	require.Zero(t, n)

	// 账本表不受影响：订阅/周期行仍在。
	var subs, cycles int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM public.subscriptions`).Scan(&subs))
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM public.subscription_cycles`).Scan(&cycles))
	require.Equal(t, 1, subs)
	require.Equal(t, 1, cycles)
	var cycleStillThere int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM public.subscription_cycles WHERE id = $1`, cycle).Scan(&cycleStillThere))
	require.Equal(t, 1, cycleStillThere)
}

// TestPGSubscriptionReportNoUsageLogs A15 门（F3）：报表读面必须被统计面门禁覆盖，
// 且字符串字面量里**没有** `usage_logs`（不读用量明细），也没有新增聚合桶。
//
// 复用 `pg_stats_org_buckets_internal_test.go` 的扫描面（`statsSurfaceGateFiles`）与
// AST 辅助函数——两个门禁盯的是同一件事，夹具不复制第二份。
func TestPGSubscriptionReportNoUsageLogs(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	files := statsSurfaceGateFiles(t, repoRoot)
	for _, rel := range []string{
		"internal/repository/subscription_report_repo.go",
		"internal/repository/subscription_report_sql.go",
		"internal/service/subscription_report.go",
	} {
		require.Contains(t, files, rel,
			"A15：新报表文件必须登记进 TestStatsSurfacesIgnoreUsageLogs 的扫描面（否则该门禁不覆盖它）")
		require.Empty(t, stringLiteralsContaining(t, filepath.Join(repoRoot, rel), "usage_logs"),
			"A15/K15：报表读面 %s 的字符串字面量里出现了 usage_logs（只读运营表）", rel)
	}
}
