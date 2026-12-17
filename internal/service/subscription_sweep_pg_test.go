// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 订阅 sweep worker 的**真库**用例（spec subscription-sweep §8 E2-1..E2-8）。
//
// 为什么必须上真库：本切片的判据全部落在 SQL 上——`ON CONFLICT DO NOTHING` 的发放
// 幂等、`FOR UPDATE` 的聚合根锁、条件扣款、部分唯一索引、`settled_at IS NULL` 的收口
// 谓词、行锁下的跨实例去重。fake 只能钉 service 的分支与顺序（见
// `subscription_sweep_test.go`），钉不住这些。
//
// 夹具约定（与 `subscription_pg_test.go` 同款）：
//   - 每个用例一个私有克隆库（`pgtest.Clone`）；
//   - 时间一律 `Truncate(time.Microsecond)`（PG 的 timestamptz 是微秒精度）；
//   - 「期末已过」「整周期已过」这类状态无法用真实时钟造出来 ⇒ 直接种库（`pgSubSeed`）。

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/pgretry"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/settingssnap"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// pgSweepSvc 真仓储 + settings 快照（sweep 只读 `sweep_interval_seconds` 与
// `payment.order_ttl_minutes`；订阅/支付开关无关——sweep 不受它们约束）。
func pgSweepSvc(t *testing.T) (*Service, *repository.Repository, *pubRecorder) {
	t.Helper()
	repos := pgSubRepos(t)
	ctx := context.Background()
	_, err := repos.SetSetting(ctx, domain.SettingOrderTTLMinutes, domain.SettingTypeNumber, "30")
	require.NoError(t, err)
	snap := settingssnap.New(repos, nil)
	require.NoError(t, snap.Load(ctx))
	pr := &pubRecorder{}
	svc := New(Deps{
		Store: repos, Invalidate: &invRecorder{}, EmailCodeStore: newFakeStore(),
		SettingsSnapshot: snap, Publisher: pr,
	})
	return svc, repos, pr
}

// pgSweepWorker 造 sweep worker（真仓储既是端口也是事务载体）。
func pgSweepWorker(t *testing.T, svc *Service, repos *repository.Repository) *SubscriptionSweepWorker {
	t.Helper()
	return NewSubscriptionSweepWorker(svc, repos, sweepTestLogger(t))
}

// pgSweepWorkerWithLog 与 pgSweepWorker 同款，但把 warn 级日志落到临时文件并返回路径
// （「可预期失败只留 Warn」的用例需要读它——那种失败不计 Failures，日志是唯一证据）。
func pgSweepWorkerWithLog(t *testing.T, svc *Service, repos *repository.Repository) (*SubscriptionSweepWorker, string) {
	t.Helper()
	log, path := newWarnFileLogger(t)
	return NewSubscriptionSweepWorker(svc, repos, log), path
}

// readLogFile 读回 warn 级文件 logger 的内容（文件可能还没 flush 完，故用轮询而不是
// 一次读；上限 1s，仍然失败就让断言红——这是测试自身的等待，不是生产语义）。
func readLogFile(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		body, err := os.ReadFile(path)
		if err == nil && len(body) > 0 {
			return string(body)
		}
		if time.Now().After(deadline) {
			require.NoError(t, err, "读 warn 日志失败：%s", path)
			return string(body)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// pgSweepConn 取一条**独立连接**（统计用：订阅侧的读取方法只覆盖点在册的槽）。
func pgSweepConn(t *testing.T) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), pgtest.Clone(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// pgSweepOrderCount 某订阅某状态的订阅单数（同槽多单/双扣的判据）。
func pgSweepOrderCount(t *testing.T, repos *repository.Repository, subID int64, status domain.OrderStatus) int64 {
	t.Helper()
	var n int64
	require.NoError(t, pgSweepConn(t).QueryRow(context.Background(),
		`SELECT count(*) FROM orders
		  WHERE subscription_id = $1 AND kind = 'subscription' AND status = $2`,
		subID, string(status)).Scan(&n))
	return n
}

// pgSweepBalance 用户永久余额。
func pgSweepBalance(t *testing.T, repos *repository.Repository, userID int64) int64 {
	t.Helper()
	u, err := repos.GetUser(context.Background(), userID)
	require.NoError(t, err)
	return u.Balance
}

// pgSweepChartLogs 用户 `subscription_charge` 余额流水（续费扣款的唯一账面证据）。
func pgSweepChartLogs(t *testing.T, repos *repository.Repository, userID int64) []*domain.BalanceLog {
	t.Helper()
	logs, _, err := repos.ListUserBalanceLogs(context.Background(), userID, inputmodel.ListQuery{Limit: 100})
	require.NoError(t, err)
	out := make([]*domain.BalanceLog, 0, 1)
	for _, l := range logs {
		if l.Source == domain.BalanceSourceSubscriptionCharge {
			out = append(out, l)
		}
	}
	return out
}

// pgSweepDueSubscription 种一条「已到期、有一个未收口周期」的订阅（动作 B/C 的夹具）。
//
// `periodEnd <= now` 决定它落在候选集里；`graceDays`/`autoRenew` 决定派生状态与分支。
func pgSweepDueSubscription(t *testing.T, repos *repository.Repository, u *domain.User,
	plan *domain.SubscriptionPlan, source domain.SubscriptionSource, autoRenew bool,
	graceDays int, periodEnd time.Time, grant int64) *domain.Subscription {
	t.Helper()
	periodStart := periodEnd.AddDate(0, 0, -plan.PeriodCount)
	status := domain.SubscriptionStatusActive
	if autoRenew && graceDays > 0 {
		status = domain.SubscriptionStatusGrace
	}
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance, GraceDays: graceDays,
		Status: status, Source: source,
		StartedAt: periodStart, PeriodStart: periodStart, PeriodEnd: periodEnd,
		AnchorDay: periodStart.Day(), AutoRenew: autoRenew,
	})
	pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance, GraceDays: graceDays,
		PeriodStart: periodStart, PeriodEnd: periodEnd,
		GrantedAmount: grant, ProrationBP: 10000, ChargedAmount: plan.Price,
	}, grant)
	return sub
}

// ---------- E2-1 排期开通 / 已付首单补发 ----------

func TestSweepActivation_PG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	t.Run("admin 排期到点：首次发放、无订单、事件 scheduled_activated", func(t *testing.T) {
		svc, repos, pr := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-act-admin", domain.PeriodKindDays, 30,
			1_000_000_000, 500_000_000)
		u := pgSubUserRow(t, repos, "sweep-act-admin@example.com", 0)
		started := now.Add(-time.Hour)
		sub := pgSubSeed(t, repos, &domain.Subscription{
			UserID: u.ID, PlanID: plan.ID,
			PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			// 存储 status 落后于真值（派生已 active）——A 的谓词**不看**它。
			Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourceAdmin,
			StartedAt: started, PeriodStart: started,
			PeriodEnd: started.AddDate(0, 0, 30), AnchorDay: started.Day(),
		})
		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Activated)

		cycles, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Len(t, cycles, 1)
		require.Equal(t, 0, cycles[0].CycleIndex)
		require.Zero(t, cycles[0].ChargedAmount, "管理员开通免单")
		require.Equal(t, plan.Price, cycles[0].Price, "首期 cycles.price = 条款价（与 CreateSubscription 立即开通一致）")
		require.NotNil(t, cycles[0].GrantTempBalanceID, "首期授信行必须存在并回填")

		require.Contains(t, pgSubEventActions(t, repos, sub.ID), domain.SubscriptionEventScheduledActivated)
		require.Zero(t, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid),
			"管理员开通不建订单")
		require.Equal(t, 1, pr.total(), "一批变更只发布一次")

		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusActive, after.Status)
		require.Equal(t, cycles[0].PeriodEnd.UTC(), after.PeriodEnd.UTC())

		// 重复 sweep：已有周期行 ⇒ 幂等跳过，不再发。
		res2, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res2.Activated)
		again, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Len(t, again, 1, "重复 sweep 不得重复发放")
	})

	t.Run("已付首单（paid 未发放）⇒ 补发、不新建单", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-act-paid", domain.PeriodKindDays, 30, 800, 400)
		u := pgSubUserRow(t, repos, "sweep-act-paid@example.com", 0)
		started := now.Add(-time.Hour)
		sub := pgSubSeed(t, repos, &domain.Subscription{
			UserID: u.ID, PlanID: plan.ID,
			PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourcePurchase,
			StartedAt: started, PeriodStart: started,
			PeriodEnd: started.AddDate(0, 0, 30), AnchorDay: started.Day(),
		})
		// 已付的首单（付款回调已置 paid，但发放被停在边界上）。
		ord := pgSubSeedOrder(t, repos, sub.ID, u.ID, 0, 0, plan.Price)
		require.NoError(t, repos.MarkOrderPaidNoCode(ctx, ord.ID, "T-first", nil))

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Activated)

		cycles, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Len(t, cycles, 1)
		require.NotNil(t, cycles[0].OrderID)
		require.Equal(t, ord.ID, *cycles[0].OrderID)
		require.Equal(t, plan.Price, cycles[0].ChargedAmount, "实收 = 订单金额")
		require.Equal(t, plan.Price, cycles[0].Price, "A24：cycles.price 记录实收价")

		require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid),
			"只补发，不新建单")
		require.Contains(t, pgSubEventActions(t, repos, sub.ID), domain.SubscriptionEventScheduledActivated)

		meta, err := repos.SubscriptionOrderMeta(ctx, ord.ID)
		require.NoError(t, err)
		require.Equal(t, sub.ID, *meta.SubscriptionID, "回填保持指向本订阅")
	})

	t.Run("首期整期已过（lag）⇒ 不发放、显式 expired、计 expired", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-act-lag", domain.PeriodKindDays, 30, 700, 300)
		u := pgSubUserRow(t, repos, "sweep-act-lag@example.com", 0)
		// 锚点在 40 天前 ⇒ 首期（B_1 = +30d）整期已过。
		started := now.AddDate(0, 0, -40)
		sub := pgSubSeed(t, repos, &domain.Subscription{
			UserID: u.ID, PlanID: plan.ID,
			PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourcePurchase,
			StartedAt: started, PeriodStart: started,
			PeriodEnd: started.AddDate(0, 0, 30), AnchorDay: started.Day(),
		})
		ord := pgSubSeedOrder(t, repos, sub.ID, u.ID, 0, 0, plan.Price)
		require.NoError(t, repos.MarkOrderPaidNoCode(ctx, ord.ID, "T-act-lag", nil))

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res.Activated, "整期已过不发放")
		require.EqualValues(t, 1, res.Expired, "lag 收口会计入 ops 的 expired")

		cycles, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Empty(t, cycles, "lag 不得建周期行")

		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		// 终止落 `canceled` + `canceled_at`（权益回收）：`status` 单落 `expired` 时，
		// `grace_days>0` 的行在宽限窗口内派生的仍是 `grace` ⇒ 权益没回收、付款回调能把
		// 它写回 `status` 让行重回候选（见 `TestSweepLagTerminalReclaimsEntitlement_PG`）。
		require.Equal(t, domain.SubscriptionStatusCanceled, after.Status,
			"lag 必须显式终止（recompute 在 grace_days>0 时会落 grace，导致每 tick 重命中）")
		require.NotNil(t, after.CanceledAt, "`canceled_at` 必须成对写（权益回收的唯一判据）")

		actions := pgSubEventActions(t, repos, sub.ID)
		require.Contains(t, actions, domain.SubscriptionEventCycleSkipped)
		require.Equal(t, "activation_lag", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventCycleSkipped))
		require.Equal(t, "activation_lag", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventLatePaymentManual))
		require.Equal(t, "activation_lag", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventExpired), "lag 终止必须写 expired 事件（F 终止率来源）")
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventCycleSkipped))
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventExpired),
			"终态事件只写一次")
		// 订单保持 paid（钱已到账，人工处置）。
		require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid))

		// 幂等：下一轮不再命中（事件不增加）。
		res2, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res2.Expired)
		again := pgSubEventActions(t, repos, sub.ID)
		require.Equal(t, 1, countAction(again, domain.SubscriptionEventCycleSkipped))
		require.Equal(t, 1, countAction(again, domain.SubscriptionEventExpired))
	})

	t.Run("admin 排期首期整期已过（lag）⇒ 无周期行、cycle_skipped/expired 各一次", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-act-lag-admin", domain.PeriodKindDays, 30, 600, 300)
		u := pgSubUserRow(t, repos, "sweep-act-lag-admin@example.com", 0)
		// 锚点在 40 天前 ⇒ 首期（B_1 = started_at + 30d）整期已过；admin 行**没有**订单，
		// 因此这条路径只有状态迁移 + 两条事件（没有 late_payment_manual）。
		started := now.AddDate(0, 0, -40)
		sub := pgSubSeed(t, repos, &domain.Subscription{
			UserID: u.ID, PlanID: plan.ID,
			PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourceAdmin,
			StartedAt: started, PeriodStart: started,
			PeriodEnd: started.AddDate(0, 0, 30), AnchorDay: started.Day(),
		})
		require.EqualValues(t, 0, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid))

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res.Activated, "整期已过不发放")
		require.EqualValues(t, 1, res.Expired, "lag 收口计入 ops 的 expired")

		cycles, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Empty(t, cycles, "lag 不得建周期行")

		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusCanceled, after.Status,
			"lag 终止落 canceled（权益回收，见 `terminateSkippedSlotTx`）")
		require.NotNil(t, after.CanceledAt, "`canceled_at` 必须成对写")

		actions := pgSubEventActions(t, repos, sub.ID)
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventCycleSkipped))
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventExpired))
		require.Equal(t, "activation_lag", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventExpired))
		require.NotContains(t, actions, domain.SubscriptionEventLatePaymentManual,
			"admin 行没有已付单 ⇒ 不该有人工处置审计")
		require.NotContains(t, actions, domain.SubscriptionEventScheduledActivated,
			"整期已过不得记成已发放")

		// 幂等：候选谓词排除终态行（`canceled_at` 非空）⇒ 重跑不再写事件。
		res2, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res2.Expired)
		again := pgSubEventActions(t, repos, sub.ID)
		require.Equal(t, 1, countAction(again, domain.SubscriptionEventCycleSkipped),
			"重跑 sweep 后 cycle_skipped 仍恰好一条")
		require.Equal(t, 1, countAction(again, domain.SubscriptionEventExpired),
			"重跑 sweep 后 expired 仍恰好一条")
	})
}

// ---------- E2-2 采购续费成功（grace_days 两档）/ admin 免单 ----------

func TestSweepRenewOneConnection_PG(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 8, 15, 9, 0, 0, 0, time.UTC)
	svc, repos, _ := pgSweepSvc(t)
	plan := pgSubPlanRow(t, repos, "one", domain.PeriodKindDays, 30, 150, 2_000)
	u := pgSubUserRow(t, repos, "one@example.com", 1_000)
	sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase, true, 0, now, 1_000)

	// 事务占住唯一连接，任何绕回池面的查询都会等到 watchdog 取消。
	cfg, err := pgxpool.ParseConfig(pgtest.Clone(t))
	require.NoError(t, err)
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer pool.Close()
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	one, err := repository.NewWithPG(ctx, entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	svc.store = one
	w := pgSweepWorker(t, svc, one)
	guard, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	outcome, _, err := w.renewOne(guard, sub.ID, now)
	require.NoError(t, err, "canceled acquires=%d", pool.Stat().CanceledAcquireCount())
	require.Zero(t, pool.Stat().CanceledAcquireCount())
	require.Equal(t, sweepRenewed, outcome)

	require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid))
	require.EqualValues(t, 850, pgSweepBalance(t, repos, u.ID))
	logs := pgSweepChartLogs(t, repos, u.ID)
	require.Len(t, logs, 1)
	require.EqualValues(t, -150, logs[0].Amount)
	cycles, err := repos.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Len(t, cycles, 2)
	require.NotNil(t, cycles[0].SettledAt)
	require.Equal(t, 1, cycles[1].CycleIndex)
	require.EqualValues(t, 150, cycles[1].ChargedAmount)
}

func TestSweepRenewSuccess_PG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	for _, tc := range []struct {
		name      string
		graceDays int
	}{
		{name: "grace_days=0", graceDays: 0},
		{name: "grace_days=3", graceDays: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, repos, pr := pgSweepSvc(t)
			plan := pgSubPlanRow(t, repos, "sweep-renew-"+tc.name, domain.PeriodKindDays, 30,
				2_000_000_000, 1_000_000_000)
			u := pgSubUserRow(t, repos, "sweep-renew-"+tc.name+"@example.com", plan.Price)
			periodEnd := now.Add(-time.Hour)
			sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
				true, tc.graceDays, periodEnd, plan.Allowance)

			w := pgSweepWorker(t, svc, repos)
			res, err := w.SweepOnce(ctx, now)
			require.NoError(t, err)
			require.EqualValues(t, 1, res.Renewed, "到点必须自动续费（grace_days=0 也要尝试）")
			require.Zero(t, res.Insufficient)

			// 收口上一期（close_reason=expire，unused_amount = 收口时刻剩余）。
			old, err := repos.GetCycle(ctx, sub.ID, 0, 0)
			require.NoError(t, err)
			require.NotNil(t, old.SettledAt, "上一期必须收口")
			require.Equal(t, domain.SubscriptionCloseReasonExpire, *old.CloseReason)
			require.EqualValues(t, plan.Allowance, old.UnusedAmount, "未使用的授信按剩余额快照")

			// 新周期：槽 1、实收 = 订单金额、paid 单、余额流水。
			fresh, err := repos.GetCycle(ctx, sub.ID, 1, 0)
			require.NoError(t, err)
			require.NotNil(t, fresh)
			require.Equal(t, plan.Price, fresh.ChargedAmount)
			require.Equal(t, plan.Price, fresh.Price, "A24：cycles.price = 实收价")
			require.NotNil(t, fresh.OrderID)
			paids, err := repos.ListPaidOrdersForSlot(ctx, sub.ID, 1, 0)
			require.NoError(t, err)
			require.Len(t, paids, 1, "续费成功必须留下恰好一张 paid 订单")
			require.Equal(t, fresh.OrderID, ptrOf(paids[0].ID))
			require.EqualValues(t, plan.Price, paids[0].CreditMilli)

			require.Zero(t, pgSweepBalance(t, repos, u.ID), "余额必须被扣一次")
			logs := pgSweepChartLogs(t, repos, u.ID)
			require.Len(t, logs, 1)
			require.EqualValues(t, -plan.Price, logs[0].Amount)
			require.EqualValues(t, 0, logs[0].BalanceAfter)

			actions := pgSubEventActions(t, repos, sub.ID)
			require.Contains(t, actions, domain.SubscriptionEventRenewed)
			require.NotContains(t, actions, domain.SubscriptionEventRenewalFailed)

			after, err := repos.GetSubscription(ctx, sub.ID)
			require.NoError(t, err)
			require.Equal(t, domain.SubscriptionStatusActive, after.Status)
			require.Equal(t, periodEnd.UTC(), after.PeriodStart.UTC())
			require.Equal(t, periodEnd.AddDate(0, 0, 30).UTC(), after.PeriodEnd.UTC())
			require.Equal(t, 1, pr.total())
		})
	}

	t.Run("admin 免单续发：charged=0、无订单", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-renew-admin", domain.PeriodKindDays, 30,
			5_000, 1_000)
		u := pgSubUserRow(t, repos, "sweep-renew-admin@example.com", 0)
		periodEnd := now.Add(-time.Hour)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourceAdmin,
			true, 0, periodEnd, plan.Allowance)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Renewed)

		fresh, err := repos.GetCycle(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.Zero(t, fresh.ChargedAmount, "管理员免单")
		require.Zero(t, fresh.Price, "A24：cycles.price = 实收价（免单 ⇒ 0）")
		require.Nil(t, fresh.OrderID, "免单不建订单")
		require.Zero(t, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPending))
		require.Zero(t, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid))
		require.Empty(t, pgSweepChartLogs(t, repos, u.ID), "免单不写余额流水")
		require.Contains(t, pgSubEventActions(t, repos, sub.ID), domain.SubscriptionEventRenewed)
	})
}

// ---------- E2-2′ 续费价（D6）与「不可收费」跳过 ----------

// TestSweepRenewPrice_PG 续费价的 D6 分支与最终价 0 的跳过路径（评审 B 的 M3 / Low 1）。
// 这两个分支是扣款金额与 `cycles.price`/`charged_amount` 的**唯一**来源，此前零覆盖。
func TestSweepRenewPrice_PG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// setPlanRenewAtCurrentPrice 打开「按现价续费」（`CreatePlan` 默认 false）。
	setPlanRenewAtCurrentPrice := func(t *testing.T, repos *repository.Repository,
		plan *domain.SubscriptionPlan) *domain.SubscriptionPlan {
		t.Helper()
		plan.RenewAtCurrentPrice = true
		updated, err := repos.UpdatePlan(ctx, plan)
		require.NoError(t, err)
		return updated
	}
	// setLockedPrice 把成交锁定价改成与现价不同的值（`pgSweepDueSubscription` 用 plan 价）。
	setLockedPrice := func(t *testing.T, ctx context.Context, repos *repository.Repository,
		sub *domain.Subscription, price int64) {
		t.Helper()
		require.NoError(t, pgSubExec(ctx, t,
			`UPDATE subscriptions SET price = $1 WHERE id = $2`, price, sub.ID))
	}

	t.Run("RenewAtCurrentPrice=true ⇒ 现价 9000 全链一致", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-price-current", domain.PeriodKindDays, 30,
			9_000, 3_000)
		plan = setPlanRenewAtCurrentPrice(t, repos, plan)
		u := pgSubUserRow(t, repos, "sweep-price-current@example.com", 9_000)
		periodEnd := now.Add(-time.Hour)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 3, periodEnd, plan.Allowance)
		setLockedPrice(t, ctx, repos, sub, 6_000)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Renewed)

		fresh, err := repos.GetCycle(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.NotNil(t, fresh)
		require.EqualValues(t, 9_000, fresh.ChargedAmount, "扣款 = 现价")
		require.EqualValues(t, 9_000, fresh.Price, "A24：cycles.price = 实收价 = 现价")

		paids, err := repos.ListPaidOrdersForSlot(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.Len(t, paids, 1)
		require.EqualValues(t, 9_000, paids[0].CreditMilli, "订单金额 = 现价")

		require.Zero(t, pgSweepBalance(t, repos, u.ID), "余额必须按现价扣一次")
		logs := pgSweepChartLogs(t, repos, u.ID)
		require.Len(t, logs, 1)
		require.EqualValues(t, -9_000, logs[0].Amount)
	})

	t.Run("套餐软删 ⇒ 回落锁定价 6000", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-price-deleted", domain.PeriodKindDays, 30,
			9_000, 3_000)
		plan = setPlanRenewAtCurrentPrice(t, repos, plan)
		u := pgSubUserRow(t, repos, "sweep-price-deleted@example.com", 9_000)
		periodEnd := now.Add(-time.Hour)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 3, periodEnd, plan.Allowance)
		setLockedPrice(t, ctx, repos, sub, 6_000)
		require.NoError(t, repos.SoftDeletePlan(ctx, plan.ID))

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Renewed)

		fresh, err := repos.GetCycle(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.NotNil(t, fresh)
		require.EqualValues(t, 6_000, fresh.ChargedAmount, "软删目录不得影响扣款")
		require.EqualValues(t, 6_000, fresh.Price)

		paids, err := repos.ListPaidOrdersForSlot(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.Len(t, paids, 1)
		require.EqualValues(t, 6_000, paids[0].CreditMilli)
		require.EqualValues(t, 3_000, pgSweepBalance(t, repos, u.ID))
	})

	t.Run("最终价 0 ⇒ 连跑两轮都跳过：不计失败、不建单、不扣款", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-price-zero", domain.PeriodKindDays, 30, 0, 1_000)
		u := pgSubUserRow(t, repos, "sweep-price-zero@example.com", 50_000)
		periodEnd := now.Add(-time.Hour)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 3, periodEnd, plan.Allowance)

		w := pgSweepWorker(t, svc, repos)
		for round := 1; round <= 2; round++ {
			res, err := w.SweepOnce(ctx, now)
			require.NoError(t, err)
			require.Zero(t, res.Failures, "第 %d 轮：最终价 0 只跳过，不是故障", round)
			require.Zero(t, res.Renewed)
			require.Zero(t, res.Insufficient)
		}
		require.EqualValues(t, 50_000, pgSweepBalance(t, repos, u.ID), "不得扣款")
		require.Empty(t, pgSweepChartLogs(t, repos, u.ID), "不得写余额流水")
		require.Zero(t, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPending),
			"不得建 pending 单")
		require.Zero(t, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid))
		require.NotContains(t, pgSubEventActions(t, repos, sub.ID),
			domain.SubscriptionEventRenewalFailed, "跳过不是扣款失败")
		missed, err := repos.GetCycle(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.Nil(t, missed, "不发放新周期")
	})
}

// TestSweepRenewProrationPrecheck_PG 折算预判（评审 A 的 F3）：宽限尾段只剩 0.4% 时
// **先判后扣**——不建单、不扣款、收口为终态并留 `cycle_skipped(proration_zero)`；
// 折算恰好 1%（bp=100）时照常扣款发放。
func TestSweepRenewProrationPrecheck_PG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	t.Run("折算 <1%（剩 3 小时）⇒ 不扣款、不建单、cycle_skipped 一次", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-f3-skip", domain.PeriodKindDays, 30, 4_000, 2_000)
		u := pgSubUserRow(t, repos, "sweep-f3-skip@example.com", 100_000)
		// 30 天套餐：期末 = now-29d21h ⇒ 下一槽只剩 3 小时（bp ≈ 42 < 100）。
		// grace_days=0：否则动作 B 的 ③ 分支（宽限用尽）会先返回，走不到这里。
		periodEnd := now.Add(-(29*24 + 21) * time.Hour)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 0, periodEnd, plan.Allowance)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res.Failures)
		require.Zero(t, res.Insufficient, "不得进入扣款分支")
		require.EqualValues(t, 1, res.Expired, "折算为 0 的收口计入 expired")

		require.EqualValues(t, 100_000, pgSweepBalance(t, repos, u.ID), "不得扣款")
		require.Empty(t, pgSweepChartLogs(t, repos, u.ID), "不得写余额流水")
		require.Zero(t, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPending),
			"不得建 pending 单（收到钱却发不出授信的形态）")
		missed, err := repos.GetCycle(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.Nil(t, missed, "折算为 0 不建周期行")

		old, err := repos.GetCycle(ctx, sub.ID, 0, 0)
		require.NoError(t, err)
		require.NotNil(t, old.SettledAt, "上一期必须收口")
		require.Equal(t, domain.SubscriptionCloseReasonExpire, *old.CloseReason)

		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusCanceled, after.Status,
			"必须**显式**落终态：recompute 在 grace_days>0 时会留在 grace")
		require.NotNil(t, after.CanceledAt,
			"`canceled_at` 必须成对写（否则派生状态仍按真值五元组落 grace ⇒ 权益不回收）")
		require.False(t, domain.SubscriptionGrantsEntitlement(
			domain.EffectiveSubscriptionStatus(after.Status, after.Source, after.StartedAt,
				after.PeriodEnd, after.AutoRenew, after.GraceDays, after.CanceledAt, now)),
			"折算不足终止 ⇒ 不再授予权益（组资格/并发 floor）")

		actions := pgSubEventActions(t, repos, sub.ID)
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventCycleSkipped))
		require.Equal(t, "proration_zero", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventCycleSkipped))
		require.Equal(t, "proration_zero", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventExpired))
		require.NotContains(t, actions, domain.SubscriptionEventRenewalFailed)

		// 幂等：下一轮不再命中，事件不再增加。
		res2, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res2.Expired)
		require.Equal(t, 1, countAction(pgSubEventActions(t, repos, sub.ID),
			domain.SubscriptionEventCycleSkipped))
	})

	t.Run("折算 =1%（剩 7d2h12m）⇒ 正常扣款发放", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-f3-edge", domain.PeriodKindDays, 30, 4_000, 2_000)
		u := pgSubUserRow(t, repos, "sweep-f3-edge@example.com", 100_000)
		// 30 天的 1% = 7h12m ⇒ bp = round(10000 × 7.2h / 720h) = 100（不跳过）。
		periodEnd := now.Add(-(30*24*time.Hour - 7*time.Hour - 12*time.Minute))
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 0, periodEnd, plan.Allowance)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Renewed, "bp=100 必须照常续费")

		fresh, err := repos.GetCycle(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.NotNil(t, fresh)
		require.Equal(t, 100, fresh.ProrationBP, "折算 bp 必须是 100（边界值）")
		require.EqualValues(t, 4_000, fresh.ChargedAmount)
		require.EqualValues(t, 96_000, pgSweepBalance(t, repos, u.ID), "余额只扣一次")
		require.NotContains(t, pgSubEventActions(t, repos, sub.ID),
			domain.SubscriptionEventCycleSkipped)
	})
}

// ---------- E2-3 已付未发放续费单：补发、不双扣 ----------

func TestSweepRenewPaidOrder_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos, _ := pgSweepSvc(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	plan := pgSubPlanRow(t, repos, "sweep-paid-order", domain.PeriodKindDays, 30, 9_000, 3_000)
	// 余额足够：若 sweep 错误地再扣一次，余额会变化 ⇒ 断言「不变」即证明不双扣。
	u := pgSubUserRow(t, repos, "sweep-paid-order@example.com", 50_000)
	periodEnd := now.Add(-time.Hour)
	sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
		true, 3, periodEnd, plan.Allowance)

	// 提前付款的续费单：钱已到账（paid），发放交给边界 sweep。
	const charged = int64(7_000)
	ord := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, charged)
	require.NoError(t, repos.MarkOrderPaidNoCode(ctx, ord.ID, "T-renew", nil))

	w := pgSweepWorker(t, svc, repos)
	res, err := w.SweepOnce(ctx, now)
	require.NoError(t, err)
	require.EqualValues(t, 1, res.Renewed)

	fresh, err := repos.GetCycle(ctx, sub.ID, 1, 0)
	require.NoError(t, err)
	require.Equal(t, charged, fresh.ChargedAmount, "实收 = 订单金额")
	require.Equal(t, charged, fresh.Price, "A24：cycles.price = 订单金额")
	require.NotNil(t, fresh.OrderID)
	require.Equal(t, ord.ID, *fresh.OrderID, "周期行必须指向那张已付单")

	require.EqualValues(t, 50_000, pgSweepBalance(t, repos, u.ID), "补发不得扣余额（不双扣）")
	require.Empty(t, pgSweepChartLogs(t, repos, u.ID), "补发不得写余额流水")
	require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid),
		"不得新建第二张单")
	require.Zero(t, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPending))
	require.Contains(t, pgSubEventActions(t, repos, sub.ID), domain.SubscriptionEventRenewed)

	// 再跑一轮：槽 1 已有周期行 ⇒ 不再补发（幂等）。
	res2, err := w.SweepOnce(ctx, now)
	require.NoError(t, err)
	require.Zero(t, res2.Renewed)
	require.EqualValues(t, 50_000, pgSweepBalance(t, repos, u.ID))
}

// ---------- E2-3′ 同槽多单：只发「本用户最早一张」，其余写审计 ----------

// TestSweepRenewSlotOrders_PG 同槽多张订单的选取与审计（评审 B 的 Low 2 / M2）：
//   - 已付单按 `id` 升序，**本用户最早一张**发放，其余每一张都有审计痕迹；
//   - 未决单按用户过滤：别人的未决单既不能复用、也不能让本用户替它扣款。
func TestSweepRenewSlotOrders_PG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	t.Run("同槽两张 paid：最早属他人 ⇒ 发本用户那张、审计他人、余额不变", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-slot-mixed", domain.PeriodKindDays, 30, 9_000, 3_000)
		u := pgSubUserRow(t, repos, "sweep-slot-mixed@example.com", 50_000)
		other := pgSubUserRow(t, repos, "sweep-slot-mixed-other@example.com", 0)
		periodEnd := now.Add(-time.Hour)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 3, periodEnd, plan.Allowance)

		// 更早的一张**他人**已付单 + 本用户那张（旧实现只取最早一张 ⇒ 本用户的单永远发不出）。
		foreign := pgSubSeedOrder(t, repos, sub.ID, other.ID, 1, 0, 9_000)
		require.NoError(t, repos.MarkOrderPaidNoCode(ctx, foreign.ID, "T-slot-foreign", nil))
		mine := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, 7_000)
		require.NoError(t, repos.MarkOrderPaidNoCode(ctx, mine.ID, "T-slot-mine", nil))

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Renewed, "本用户的已付单必须发放（跨用户脏单不得挡住它）")

		fresh, err := repos.GetCycle(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.NotNil(t, fresh)
		require.Equal(t, mine.ID, *fresh.OrderID, "周期行必须绑定**本用户**那张单")
		require.EqualValues(t, 7_000, fresh.ChargedAmount, "实收 = 本用户那张单的金额")
		require.EqualValues(t, 7_000, fresh.Price, "A24：cycles.price = 实收价")

		require.EqualValues(t, 50_000, pgSweepBalance(t, repos, u.ID), "补发不得扣余额")
		require.Empty(t, pgSweepChartLogs(t, repos, u.ID), "补发不得写余额流水")
		require.EqualValues(t, 2, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid),
			"两张 paid 单都保持原状（他人的那张留给人工）")
		require.Equal(t, "user_mismatch", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventLatePaymentManual), "跨用户单必须留 user_mismatch 审计")

		// 下一轮：槽 1 已发放 ⇒ 不再补发、不再新增审计（幂等）。
		res2, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res2.Renewed)
		require.Equal(t, 1, countAction(pgSubEventActions(t, repos, sub.ID),
			domain.SubscriptionEventLatePaymentManual))
	})

	t.Run("同槽两张 paid 同属本用户 ⇒ 只发最早一张 + double_pay", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-slot-dup", domain.PeriodKindDays, 30, 6_000, 2_000)
		u := pgSubUserRow(t, repos, "sweep-slot-dup@example.com", 30_000)
		periodEnd := now.Add(-time.Hour)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 3, periodEnd, plan.Allowance)

		first := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, 5_000)
		require.NoError(t, repos.MarkOrderPaidNoCode(ctx, first.ID, "T-dup-1", nil))
		second := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, 6_000)
		require.NoError(t, repos.MarkOrderPaidNoCode(ctx, second.ID, "T-dup-2", nil))

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Renewed)

		fresh, err := repos.GetCycle(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.Equal(t, first.ID, *fresh.OrderID, "只发最早的 paid 单")
		require.EqualValues(t, 5_000, fresh.ChargedAmount)

		// 多余那张：`double_pay`（不二次发放，退款归人工）。
		require.Equal(t, "duplicate_paid_order", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventDoublePay))
		require.Equal(t, 1, countAction(pgSubEventActions(t, repos, sub.ID),
			domain.SubscriptionEventDoublePay))
		require.EqualValues(t, 30_000, pgSweepBalance(t, repos, u.ID), "补发不得扣余额")
	})

	// 0024 契约步之后本用例的语义变了（spec subscription-contract §1.1 / C24-8）：
	// `orders_one_pending_segment` 不允许同一个 (订阅, 槽, 段) 出现第二张 pending 单，
	// 而 E2 已裁决**不复用他人单**（别人的未决单不构成扣本用户余额的授权）⇒ 这一槽
	// 现在建不出本用户的单。正确处置 = Warn + 本轮无事可做：
	//   - 不 panic、不计 `Failures`（不是本轮失败，也不污染 /ops 的 last_error）；
	//   - 不计 money 错（本事务一行都没写：取单只读、扣款在建单之后）；
	//   - 别人的单**原样保留**（它是别人的付款授权），本用户没有新单；
	//   - 用户余额与流水都不动。
	//
	// 宽限 `grace_days=3` 是**必要的**：`grace_days=0` 时动作 C（到期）会在同一轮里把
	// 订阅收口成终态并按「全槽」关掉那张别人的 pending 单（0024 的终止语义），本用例
	// 就看不到「B 建单失败、单还在」这个中间态了。带宽限时 B 失败后 C 不命中，终态不出场。
	t.Run("同槽 pending 属他人 ⇒ 不复用、不扣本用户、不建单（Warn）", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-slot-pending", domain.PeriodKindDays, 30, 2_000, 1_000)
		// 余额为 0：若 sweep 错误地复用了别人的单并扣本用户，余额会变成负数（不变量）。
		u := pgSubUserRow(t, repos, "sweep-slot-pending@example.com", 0)
		other := pgSubUserRow(t, repos, "sweep-slot-pending-other@example.com", 100_000)
		periodEnd := now.Add(-time.Hour)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 3, periodEnd, plan.Allowance)

		foreign := pgSubSeedOrder(t, repos, sub.ID, other.ID, 1, 0, plan.Price)

		w, logPath := pgSweepWorkerWithLog(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err, "槽级唯一冲突是**可预期失败**：不得让整轮报错")
		require.Zero(t, res.Failures,
			"不得计入 Failures（否则一条脏数据会把 /ops 的整轮健康面拖红）")
		require.Zero(t, res.Insufficient, "不是余额不足：这一槽根本没走到扣款")
		require.Zero(t, res.Renewed)
		require.Zero(t, res.Expired, "宽限期内不得到期收口（否则别人的单会被全槽关单）")
		current, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusGrace, current.Status,
			"订阅仍在宽限：这一轮只是没建出续费单")

		require.Zero(t, pgSweepBalance(t, repos, u.ID), "不得扣本用户余额（别人的单不构成授权）")
		require.Empty(t, pgSweepChartLogs(t, repos, u.ID), "不得写余额流水")
		missed, err := repos.GetCycle(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.Nil(t, missed, "没有可发放的订单 ⇒ 不得发放新周期")

		// 别人的未决单原样保留；本用户**没有**新单（DB 不允许同槽第二张 pending）。
		foreignStill, err := repos.GetPendingOrderForSlot(ctx, sub.ID, other.ID, 1, 0)
		require.NoError(t, err)
		require.NotNil(t, foreignStill)
		require.Equal(t, foreign.ID, foreignStill.ID)
		ownPending, err := repos.GetPendingOrderForSlot(ctx, sub.ID, u.ID, 1, 0)
		require.NoError(t, err)
		require.Nil(t, ownPending, "0024 之后同槽建不出本用户的第二张 pending 单")
		require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPending),
			"只剩别人那张 pending 单")

		// Warn 是这件事的**唯一**可观测信号（不计 Failures ⇒ 只能靠日志）。
		logged := readLogFile(t, logPath)
		require.Contains(t, logged, "pending_slot_conflict",
			"必须 Warn 并点名原因（pending_slot_conflict）；实际日志：%s", logged)
		require.Contains(t, logged, `"level":"warn"`, "是 Warn 而不是 Error")
	})
}

// ---------- E2-4 余额不足：订单留 pending + grace/expired + renewal_failed ----------

func TestSweepRenewInsufficient_PG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	for _, tc := range []struct {
		name      string
		graceDays int
		wantState domain.SubscriptionStatus
	}{
		{name: "grace_days=0 ⇒ expired", graceDays: 0, wantState: domain.SubscriptionStatusExpired},
		{name: "grace_days=3 ⇒ grace", graceDays: 3, wantState: domain.SubscriptionStatusGrace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, repos, _ := pgSweepSvc(t)
			plan := pgSubPlanRow(t, repos, "sweep-insuf-"+tc.name, domain.PeriodKindDays, 30,
				2_000, 1_000)
			u := pgSubUserRow(t, repos, "sweep-insuf-"+tc.name+"@example.com", plan.Price-1)
			periodEnd := now.Add(-time.Hour)
			sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
				true, tc.graceDays, periodEnd, plan.Allowance)

			w := pgSweepWorker(t, svc, repos)
			res, err := w.SweepOnce(ctx, now)
			require.NoError(t, err)
			require.EqualValues(t, 1, res.Insufficient)
			require.Zero(t, res.Renewed)

			// 订单留 pending（用户可用外部渠道支付）。
			pending, err := repos.GetPendingOrderForSlot(ctx, sub.ID, u.ID, 1, 0)
			require.NoError(t, err)
			require.NotNil(t, pending, "扣款失败必须留下 pending 续费单")
			require.EqualValues(t, plan.Price, pending.CreditMilli)

			// 不发放、不产生负余额（`GetCycle` 缺行返回 (nil, nil)）。
			missed, err := repos.GetCycle(ctx, sub.ID, 1, 0)
			require.NoError(t, err)
			require.Nil(t, missed, "余额不足不得发放新周期")
			require.EqualValues(t, plan.Price-1, pgSweepBalance(t, repos, u.ID), "不得扣成负数")

			after, err := repos.GetSubscription(ctx, sub.ID)
			require.NoError(t, err)
			require.Equal(t, tc.wantState, after.Status)

			require.Contains(t, pgSubEventActions(t, repos, sub.ID), domain.SubscriptionEventRenewalFailed)

			// A-F2（评审 A 的 F2）：grace_days=0 的终态收口必须留 `expired` 事件（F 的
			// 终止率只读事件表）；grace 档不得写（它还没终止）。
			if tc.wantState == domain.SubscriptionStatusExpired {
				require.Equal(t, "insufficient_balance", pgSubEventReason(t, repos, sub.ID,
					domain.SubscriptionEventExpired))
				require.Equal(t, 1, countAction(pgSubEventActions(t, repos, sub.ID),
					domain.SubscriptionEventExpired), "终态事件只在真正落 expired 的那一轮写一次")
			} else {
				require.NotContains(t, pgSubEventActions(t, repos, sub.ID),
					domain.SubscriptionEventExpired, "仍在宽限 ⇒ 不是终止")
			}

			// 重复 sweep：复用同一张 pending 单，不双扣、不重复写 renewal_failed
			// （`expired` 同样不得被复写——这就是 A-F2 要求「写前/写后状态」判据的原因）。
			res2, err := w.SweepOnce(ctx, now)
			require.NoError(t, err)
			require.Zero(t, res2.Renewed)
			require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPending),
				"同一槽只能有一张 pending 续费单")
			require.EqualValues(t, plan.Price-1, pgSweepBalance(t, repos, u.ID))
			require.Equal(t, 1, countAction(pgSubEventActions(t, repos, sub.ID),
				domain.SubscriptionEventRenewalFailed),
				"renewal_failed 只在新建 pending 单时写一次（防宽限期放大）")
			if tc.wantState == domain.SubscriptionStatusExpired {
				require.Equal(t, 1, countAction(pgSubEventActions(t, repos, sub.ID),
					domain.SubscriptionEventExpired), "两轮之后 expired 事件仍必须恰好一条")
				// 已因余额不足终止，迟付只记账和审计，不再做自然到期的全槽清理。
				other := pgSubUserRow(t, repos, "insufficient-other@example.com", 0)
				pgSubSeedOrder(t, repos, sub.ID, other.ID, 0, 1, plan.Price)
				_, err = svc.CompleteOrder(ctx, subPaidInput(pending))
				require.NoError(t, err)
				require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid))
				require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPending))
				actions := pgSubEventActions(t, repos, sub.ID)
				require.Equal(t, 1, countAction(actions, domain.SubscriptionEventExpired))
				require.Equal(t, 1, countAction(actions, domain.SubscriptionEventLatePaymentManual))
			}
		})
	}
}

// ---------- E2-5 整周期滞后：不续费不扣款，close + cycle_skipped + expired ----------

func TestSweepRenewLag_PG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	t.Run("无 paid 单", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-lag", domain.PeriodKindDays, 30, 4_000, 2_000)
		u := pgSubUserRow(t, repos, "sweep-lag@example.com", 100_000)
		periodEnd := now.AddDate(0, 0, -40) // 下一整周期（+30d）也已过去
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 7, periodEnd, plan.Allowance)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Expired)
		require.Zero(t, res.Renewed, "整周期已过不续费")
		require.Zero(t, res.Insufficient, "整周期已过不尝试扣款")

		require.EqualValues(t, 100_000, pgSweepBalance(t, repos, u.ID), "不得扣款")
		require.Zero(t, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPending), "不得建单")
		missed, err := repos.GetCycle(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.Nil(t, missed, "漏掉的槽不补发")

		old, err := repos.GetCycle(ctx, sub.ID, 0, 0)
		require.NoError(t, err)
		require.NotNil(t, old.SettledAt, "lag 必须收口未收口周期")

		actions := pgSubEventActions(t, repos, sub.ID)
		require.Contains(t, actions, domain.SubscriptionEventCycleSkipped)
		require.Equal(t, "renewal_lag", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventCycleSkipped))
		require.Equal(t, "renewal_lag", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventExpired))

		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusCanceled, after.Status,
			"lag 必须显式终止（不是 recompute 落 grace）；落 canceled 才是权益回收")
		require.NotNil(t, after.CanceledAt, "`canceled_at` 必须成对写")

		// 幂等：下一轮不再命中（状态已终态）。
		res2, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res2.Expired)
	})

	t.Run("存在 paid 单 ⇒ 保持 paid + late_payment_manual", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-lag-paid", domain.PeriodKindDays, 30, 4_000, 2_000)
		u := pgSubUserRow(t, repos, "sweep-lag-paid@example.com", 0)
		periodEnd := now.AddDate(0, 0, -40)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 0, periodEnd, plan.Allowance)
		ord := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, 4_000)
		require.NoError(t, repos.MarkOrderPaidNoCode(ctx, ord.ID, "T-lag", nil))

		w := pgSweepWorker(t, svc, repos)
		_, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)

		paids, err := repos.ListPaidOrdersForSlot(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.Len(t, paids, 1, "lag 不得把已付单降级/关闭")
		require.Contains(t, pgSubEventActions(t, repos, sub.ID),
			domain.SubscriptionEventLatePaymentManual)
		require.Equal(t, "renewal_lag", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventLatePaymentManual))
		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusCanceled, after.Status)
		require.NotNil(t, after.CanceledAt, "`canceled_at` 必须成对写")
	})
}

// ---------- E2-6 到期 / 宽限用尽收口 ----------

func TestSweepExpire_PG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	t.Run("auto_renew=false ⇒ 期末即到期；unused_amount 取剩余授信", func(t *testing.T) {
		svc, repos, pr := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-exp-due", domain.PeriodKindDays, 30, 1_000, 8_000)
		u := pgSubUserRow(t, repos, "sweep-exp-due@example.com", 0)
		periodEnd := now.Add(-time.Hour)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			false, 0, periodEnd, plan.Allowance)

		// 用掉一部分授信：收口快照必须记「剩余」而不是「发放额」。
		c, err := repos.GetCycle(ctx, sub.ID, 0, 0)
		require.NoError(t, err)
		require.NotNil(t, c.GrantTempBalanceID)
		require.NoError(t, repos.SetTempBalanceAmount(ctx, *c.GrantTempBalanceID, 3_000))

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Expired)

		closed, err := repos.GetCycle(ctx, sub.ID, 0, 0)
		require.NoError(t, err)
		require.NotNil(t, closed.SettledAt)
		require.Equal(t, domain.SubscriptionCloseReasonExpire, *closed.CloseReason)
		require.EqualValues(t, 3_000, closed.UnusedAmount, "unused_amount = 收口时刻剩余")

		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusExpired, after.Status)
		require.Contains(t, pgSubEventActions(t, repos, sub.ID), domain.SubscriptionEventExpired)
		require.Equal(t, "period_end", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventExpired))
		require.Equal(t, 1, pr.total())

		// 已终态：下一轮不再命中、不再写事件。
		before := countAction(pgSubEventActions(t, repos, sub.ID), domain.SubscriptionEventExpired)
		res2, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res2.Expired)
		require.Equal(t, before, countAction(pgSubEventActions(t, repos, sub.ID),
			domain.SubscriptionEventExpired), "已终态不得重复写事件")
	})

	t.Run("宽限用尽（auto_renew && grace_days）⇒ 收口", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-exp-grace", domain.PeriodKindDays, 30, 1_000, 500)
		u := pgSubUserRow(t, repos, "sweep-exp-grace@example.com", 0)
		periodEnd := now.AddDate(0, 0, -3) // grace_days=2 ⇒ 宽限已用尽
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 2, periodEnd, plan.Allowance)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Expired)
		require.Zero(t, res.Insufficient, "宽限用尽只收口，不再尝试扣款")

		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusExpired, after.Status)
		require.Equal(t, "grace_exhausted", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventExpired))
		require.Zero(t, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPending),
			"宽限用尽不建新单")
	})

	t.Run("采购待支付不是到期（不被 C 收口）", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-exp-pending", domain.PeriodKindDays, 30, 1_000, 500)
		u := pgSubUserRow(t, repos, "sweep-exp-pending@example.com", 0)
		started := now.Add(-time.Hour)
		sub := pgSubSeed(t, repos, &domain.Subscription{
			UserID: u.ID, PlanID: plan.ID,
			PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourcePurchase,
			StartedAt: started, PeriodStart: started,
			PeriodEnd: started.AddDate(0, 0, 30), AnchorDay: started.Day(),
		})
		// 一张**仍有效**的未决单（`expires_at > now`）：否则这行是「弃单」，动作 D 收掉
		// 它是正确行为（见 TestSweepAbandonedPending_PG）。
		pgSubSeedOrder(t, repos, sub.ID, u.ID, 0, 0, plan.Price)
		w := pgSweepWorker(t, svc, repos)
		_, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusPending, after.Status,
			"未付款的采购行由订单驱动，不得被到期收口")
	})
}

// ---------- E2-7 弃单清理 ----------

func TestSweepAbandonedPending_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos, pr := pgSweepSvc(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	plan := pgSubPlanRow(t, repos, "sweep-abandon", domain.PeriodKindDays, 30, 1_000, 500)

	// 陈旧行：唯一一张 pending 单已过期（用户放弃付款）。
	staleUser := pgSubUserRow(t, repos, "sweep-abandon-stale@example.com", 0)
	started := now.Add(-time.Hour)
	staleSub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: staleUser.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourcePurchase,
		StartedAt: started, PeriodStart: started,
		PeriodEnd: started.AddDate(0, 0, 30), AnchorDay: started.Day(),
	})
	staleOrder := pgSubSeedOrder(t, repos, staleSub.ID, staleUser.ID, 0, 0, plan.Price)
	_, err := pgSweepConn(t).Exec(ctx, `UPDATE orders SET expires_at = $1 WHERE id = $2`,
		now.Add(-time.Hour), staleOrder.ID)
	require.NoError(t, err)

	// 对照行：pending 单仍有效 ⇒ 不得清理。
	liveUser := pgSubUserRow(t, repos, "sweep-abandon-live@example.com", 0)
	liveSub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: liveUser.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourcePurchase,
		StartedAt: started, PeriodStart: started,
		PeriodEnd: started.AddDate(0, 0, 30), AnchorDay: started.Day(),
	})
	pgSubSeedOrder(t, repos, liveSub.ID, liveUser.ID, 0, 0, plan.Price)

	w := pgSweepWorker(t, svc, repos)
	res, err := w.SweepOnce(ctx, now)
	require.NoError(t, err)
	require.EqualValues(t, 1, res.Abandoned)

	after, err := repos.GetSubscription(ctx, staleSub.ID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusCanceled, after.Status)
	require.NotNil(t, after.CanceledAt, "必须成对写 canceled_at")

	require.Contains(t, pgSubEventActions(t, repos, staleSub.ID),
		domain.SubscriptionEventCheckoutAbandoned)
	require.Equal(t, "stale_pending_order", pgSubEventReason(t, repos, staleSub.ID,
		domain.SubscriptionEventCheckoutAbandoned))
	detail := pgSubEventDetail(t, repos, staleSub.ID, domain.SubscriptionEventCheckoutAbandoned)
	require.Equal(t, "sweep", detail["lane"], "M7：不新增动作词，detail 标 lane=sweep")

	still, err := repos.GetSubscription(ctx, liveSub.ID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusPending, still.Status, "有效未决单的行不得被清理")
	require.Equal(t, 1, pr.total(), "一批只发布一次")
}

// ---------- E2-8 并发：双 worker / 付款 × sweep（有序两向 + 真并发） ----------

// TestSweepConcurrent_PG 并发面的三段判据（评审 B 的 Low「并发用例可能串行退化」）：
//
//	① 双 worker 同时 sweep：只续发一次、只扣一次；
//	② 先 sweep 后付款（**确定顺序**）：sweep 复用 pending 单扣款发放，回调只走幂等；
//	③ 先付款后 sweep（**确定顺序**）：付款路径发放，sweep 不再扣款；
//	④ 真并发（同一时刻两条路径争同一张单）：只断言「白名单错误 + 不变式」。
//
// ②③ 的存在意义：把④里"谁先跑"的不确定性拆成两个**确定性**断言，同时保留④覆盖真实
// 交错——只留④会让用例在"实际上总是串行"时看起来也绿（那才是评审担心的退化）。
func TestSweepConcurrent_PG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// paidRaceFixture 造「已到期订阅 + 一张 pending 续费单 + 余额刚好够一次」的夹具
	// （履约面需要支付协议替身与设置快照 ⇒ `pgSubCheckoutSvc`）。
	paidRaceFixture := func(t *testing.T, name string) (*Service, *repository.Repository,
		*domain.User, *domain.Subscription, *domain.Order) {
		t.Helper()
		svc, repos := pgSubCheckoutSvc(t)
		plan := pgSubPlanRow(t, repos, name, domain.PeriodKindDays, 30, 6_000, 2_000)
		u := pgSubUserRow(t, repos, name+"@example.com", plan.Price)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 3, now.Add(-time.Hour), plan.Allowance)
		ord := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, plan.Price)
		return svc, repos, u, sub, ord
	}

	t.Run("双 worker：只续发一次、只扣一次", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-race-2w", domain.PeriodKindDays, 30, 6_000, 2_000)
		u := pgSubUserRow(t, repos, "sweep-race-2w@example.com", 2*plan.Price)
		periodEnd := now.Add(-time.Hour)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 3, periodEnd, plan.Allowance)

		w1 := pgSweepWorker(t, svc, repos)
		w2 := pgSweepWorker(t, svc, repos)
		start := make(chan struct{})
		var wg sync.WaitGroup
		results := make([]SweepResult, 2)
		errs := make([]error, 2)
		for i, w := range []*SubscriptionSweepWorker{w1, w2} {
			wg.Add(1)
			go func(i int, w *SubscriptionSweepWorker) {
				defer wg.Done()
				<-start
				results[i], errs[i] = w.SweepOnce(ctx, now)
			}(i, w)
		}
		close(start)
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				// 并发下允许「可预期失败」：40P01 重试耗尽 / 条件迁移不命中。
				// **不是** `require.Error`（那是恒真的死断言，评审 A 的 nit）。
				require.True(t, isSweepExpectedRaceErr(err),
					"slot %d: 并发失败必须是可预期形态（条件迁移不命中/事务冲突）: %v", i, err)
			}
		}
		renewed := results[0].Renewed + results[1].Renewed
		require.EqualValues(t, 1, renewed, "同一 due 订阅只能续发一次")

		cycles, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Len(t, cycles, 2, "槽 0 + 槽 1，不得出现第三行")
		require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid),
			"只允许一张 paid 续费单")
		require.EqualValues(t, 1, len(pgSweepChartLogs(t, repos, u.ID)), "只扣一次")
		require.EqualValues(t, plan.Price, pgSweepBalance(t, repos, u.ID), "余额只被扣一次")
	})

	t.Run("先 sweep 后付款：sweep 扣一次款，付款回调只走幂等", func(t *testing.T) {
		svc, repos, u, sub, ord := paidRaceFixture(t, "sweep-seq-sweep-first")
		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Renewed, "sweep 复用 pending 单扣款并发放")

		alreadyPaid, payErr := svc.CompleteOrder(ctx, subPaidInput(ord))
		require.NoError(t, payErr, "钱已在 sweep 里落定：回调必须成功（幂等，不能报错）")
		require.True(t, alreadyPaid, "已 paid 的订单再收一次通知 ⇒ alreadyPaid")

		cycles, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Len(t, cycles, 2, "只允许一个续费周期")
		require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid))
		logs := pgSweepChartLogs(t, repos, u.ID)
		require.Len(t, logs, 1, "只扣一次")
		require.EqualValues(t, -6_000, logs[0].Amount)
		require.Zero(t, pgSweepBalance(t, repos, u.ID))
	})

	t.Run("先付款后 sweep：付款路径发放，sweep 不再扣款", func(t *testing.T) {
		svc, repos, u, sub, ord := paidRaceFixture(t, "sweep-seq-pay-first")
		alreadyPaid, payErr := svc.CompleteOrder(ctx, subPaidInput(ord))
		require.NoError(t, payErr)
		require.False(t, alreadyPaid, "首次回调不是重放")

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res.Renewed, "槽已被付款路径发放 ⇒ sweep 不得再发")

		cycles, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Len(t, cycles, 2, "只允许一个续费周期")
		require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid))
		require.Empty(t, pgSweepChartLogs(t, repos, u.ID),
			"外部渠道付款不走余额 ⇒ 不得有扣款流水")
		require.EqualValues(t, 6_000, pgSweepBalance(t, repos, u.ID), "余额不变（不双扣）")
	})

	t.Run("真并发：两条路径争同一张单（只断言白名单错误 + 不变式）", func(t *testing.T) {
		svc, repos, u, sub, ord := paidRaceFixture(t, "sweep-race-pay")

		w := pgSweepWorker(t, svc, repos)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var sweepErr, payErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, sweepErr = w.SweepOnce(ctx, now)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, payErr = svc.CompleteOrder(ctx, subPaidInput(ord))
		}()
		close(start)
		wg.Wait()

		// 付款路径必须成功（钱到账了）；sweep 允许「可预期失败」（已被付款路径抢先）。
		require.NoError(t, payErr)
		if sweepErr != nil {
			require.True(t, isSweepExpectedRaceErr(sweepErr),
				"sweep 失败必须是可预期的并发错: %v", sweepErr)
		}

		cycles, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Len(t, cycles, 2, "只能发放一个续费周期")

		// 谁赢是不确定的（两条路径争同一个订单），但**不变式恒成立**：至多一次扣款、
		// 恰好一个续费周期。这里按实际赢家交叉验证——不要写成「必须是某一条」，
		// 那会变成只在特定调度下通过的假门。
		balance := pgSweepBalance(t, repos, u.ID)
		logs := pgSweepChartLogs(t, repos, u.ID)
		switch balance {
		case 0:
			// sweep 赢了：它把 pending 单置 paid 并扣了余额 ⇒ 必须**恰好**一条流水。
			require.Len(t, logs, 1, "sweep 扣款成功必须留下恰好一条 subscription_charge 流水")
		case 6_000:
			// 付款路径赢了：sweep 的扣款随事务回滚（`MarkOrderPaidNoCode` 的
			// `WHERE status='pending'` 不命中）⇒ 不得有流水。
			require.Empty(t, logs, "付款路径赢了就不得有余额扣款流水（不双扣）")
		default:
			require.Failf(t, "unexpected balance",
				"余额只允许 0（sweep 扣一次）或 6000（付款路径发放）；实际 %d", balance)
		}
		require.LessOrEqual(t, len(logs), 1, "至多一条扣款流水（不双扣）")
		require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid),
			"只允许一张 paid 单")
	})
}

// ---------- L9-1：已付单 + 折算不足 ⇒ 终止（事件不放大） ----------

// TestSweepProratedPaidOrderTerminal_PG 整支评审 L9-1：**已付单**挂在一条「折算不足
// 1%」的槽上时，`issueTx` 只能返回 Skipped（不建周期行、不改状态）。
//
// 旧行为：每个 tick 写一遍 `cycle_skipped` + `late_payment_manual`，行永远留在 A/B 的
// 候选集里 ⇒ 宽限越长放大越狠（事件表被同一笔付款写爆）。
//
// 新行为：命中 skipped 立刻终止——收口 + 关同槽未决单 + `SetCanceledAt`
// （`canceled_at` + `status='canceled'`，权益回收见 `terminateSkippedSlotTx`）+
// `late_payment_manual(prorated_to_zero)` + `expired(proration_zero)` **各恰好一次**，
// 之后 A/B 的候选谓词天然排除该行；已收的钱仍留人工处置痕迹。
func TestSweepProratedPaidOrderTerminal_PG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	t.Run("动作 A 已付首单折算 <1% ⇒ 终止、事件各一次、两轮不增长", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-l91-a", domain.PeriodKindDays, 30, 9_000, 3_000)
		u := pgSubUserRow(t, repos, "sweep-l91-a@example.com", 50_000)
		// 首期只剩 3 小时（bp ≈ 42 < 100）：`issueTx` 不可能建行。
		started := now.Add(-(29*24 + 21) * time.Hour)
		periodEnd := now.Add(3 * time.Hour)
		sub := pgSubSeed(t, repos, &domain.Subscription{
			UserID: u.ID, PlanID: plan.ID,
			PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance, GraceDays: 0,
			Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourcePurchase,
			StartedAt: started, PeriodStart: started, PeriodEnd: periodEnd, AnchorDay: started.Day(),
		})
		ord := pgSubSeedOrder(t, repos, sub.ID, u.ID, 0, 0, plan.Price)
		require.NoError(t, repos.MarkOrderPaidNoCode(ctx, ord.ID, "T-l91-a", nil))

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res.Activated, "折算不足不得记成已发放")
		require.EqualValues(t, 1, res.Expired, "终止计入 ops 的 expired")

		cycles, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Empty(t, cycles, "折算不足不建周期行")

		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusCanceled, after.Status,
			"必须显式终止（否则下个 tick 再命中并再写一遍事件）")
		require.NotNil(t, after.CanceledAt, "`canceled_at` 必须成对写（权益回收的唯一判据）")

		actions := pgSubEventActions(t, repos, sub.ID)
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventCycleSkipped))
		require.Equal(t, "prorated_to_zero", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventCycleSkipped))
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventLatePaymentManual),
			"已收的钱必须留恰好一条人工处置痕迹")
		require.Equal(t, "prorated_to_zero", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventLatePaymentManual))
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventExpired),
			"终止事件恰好一次（F 终止率来源）")
		require.Equal(t, "proration_zero", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventExpired))
		require.NotContains(t, actions, domain.SubscriptionEventScheduledActivated,
			"折算不足不得记成已发放")
		require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid),
			"已付单保持 paid（钱已到账，人工处置）")

		// 第二轮：候选谓词排除终态行 ⇒ 事件计数**不增长**。
		res2, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res2.Expired)
		again := pgSubEventActions(t, repos, sub.ID)
		require.Equal(t, 1, countAction(again, domain.SubscriptionEventCycleSkipped),
			"L9-1：重跑不得再写 cycle_skipped")
		require.Equal(t, 1, countAction(again, domain.SubscriptionEventLatePaymentManual),
			"L9-1：重跑不得再写 late_payment_manual")
		require.Equal(t, 1, countAction(again, domain.SubscriptionEventExpired))
	})

	t.Run("动作 B 已付续费单折算 <1% ⇒ 终止、事件各一次、两轮不增长", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-l91-b", domain.PeriodKindDays, 30, 9_000, 3_000)
		u := pgSubUserRow(t, repos, "sweep-l91-b@example.com", 50_000)
		// 期末在 29d21h 前 ⇒ 下一槽边界 = period_end+30d = now+3h：整周期**没**过（不走 lag），
		// 但折算只剩 3 小时（bp ≈ 42 < 100）。grace_days=30 让 ③「宽限用尽」不抢在前面。
		periodEnd := now.Add(-(29*24 + 21) * time.Hour)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 30, periodEnd, plan.Allowance)
		ord := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, plan.Price)
		require.NoError(t, repos.MarkOrderPaidNoCode(ctx, ord.ID, "T-l91-b", nil))

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res.Renewed, "折算不足不得续发")
		require.EqualValues(t, 1, res.Expired)

		missed, err := repos.GetCycle(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.Nil(t, missed, "折算不足不建周期行")
		old, err := repos.GetCycle(ctx, sub.ID, 0, 0)
		require.NoError(t, err)
		require.NotNil(t, old.SettledAt, "终止前必须收口上一期")

		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusCanceled, after.Status,
			"必须显式落终态（grace_days>0 的派生式会留在 grace ⇒ 每 tick 重写事件）")
		require.NotNil(t, after.CanceledAt,
			"`canceled_at` 必须成对写（否则派生状态仍是 grace ⇒ 权益不回收）")

		actions := pgSubEventActions(t, repos, sub.ID)
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventCycleSkipped))
		require.Equal(t, "prorated_to_zero", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventCycleSkipped))
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventLatePaymentManual),
			"已收的续费款必须留恰好一条人工处置痕迹")
		require.Equal(t, "prorated_to_zero", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventLatePaymentManual))
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventExpired))
		require.Equal(t, "proration_zero", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventExpired))
		require.NotContains(t, actions, domain.SubscriptionEventRenewed)
		require.EqualValues(t, 50_000, pgSweepBalance(t, repos, u.ID), "补发分支不得扣款")
		require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid))

		res2, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res2.Expired)
		again := pgSubEventActions(t, repos, sub.ID)
		require.Equal(t, 1, countAction(again, domain.SubscriptionEventCycleSkipped))
		require.Equal(t, 1, countAction(again, domain.SubscriptionEventLatePaymentManual))
		require.Equal(t, 1, countAction(again, domain.SubscriptionEventExpired))
	})
}

// ---------- 权益回收：折算不足终止 ⇒ canceled + canceled_at（rebase 复核的 Low） ----------

// TestSweepProratedTerminalReclaimsEntitlement_PG rebase 复核的 Low（权益回收）。
//
// 终止只写 `status='expired'` 时，`domain.EffectiveSubscriptionStatus` 仍按真值五元组
// 派生——`canceled_at IS NULL` 且 `grace_days>0` 的行在 `period_end + grace` 之内派生的
// 是 **`grace`** ⇒ `SubscriptionGrantsEntitlement` 为真 ⇒ 权益（组资格 + 并发 floor）
// 没有回收；而任何付款回调的 `recomputeStatusTx` 会把派生值（grace/active）写回
// `status` 列 ⇒ 行重新落进动作 B 的候选（`status IN ('active','grace')`）⇒ 再终止一次，
// 每笔付款一对事件、`/ops` 的 `expired` 重复计数。
//
// 现在终止走 `SetCanceledAt`（`canceled_at` + `status='canceled'` 成对写）：
//
//	① 权益回收：派生 `canceled` ⇒ `SubscriptionGrantsEntitlement` 为假；
//	   `checkGroupEligible` 由「授予」变 `ErrGroupNotEligible`（订阅授予的组资格面）。
//	   **变异判据是派生断言**：存储 `expired` 会被 `GetActiveSubscriptionByUser` 的
//	   SQL 谓词挡掉（组面看起来仍「拒绝」），真正泄漏的是宽限窗口内的派生授予与下方 ④；
//	② 两列成对落库（`status='canceled'` + 非空 `canceled_at`）；
//	③ 再跑一轮 sweep 无新增事件（B 候选不再命中）；
//	④ 付款回调不复活（`recomputeStatusTx` 见 `canceled_at` ⇒ 派生恒为 canceled ⇒ 履约
//	   走 ④ 终态分支：置 paid + `late_payment_manual(subscription_canceled)`，不发放）。
//
// 变异：把 `SetCanceledAt` 改回 `UpdateSubscriptionStatus(expired)` ⇒ ①（派生仍是
// `grace` ⇒ 仍在授予面）与 ④（回调把 `status` 写回 `grace`）必红。
func TestSweepProratedTerminalReclaimsEntitlement_PG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	svc, repos, _ := pgSweepSvc(t)
	plan := pgSubPlanRow(t, repos, "sweep-ent-reclaim", domain.PeriodKindDays, 30, 9_000, 3_000)
	u := pgSubUserRow(t, repos, "sweep-ent-reclaim@example.com", 50_000)
	g := seedSubEntitlementGroup(t, repos, "sweep-ent-reclaim-g", domain.GroupVisibilityPrivate)
	gid := g.ID
	// 期末在 29d21h 前 ⇒ 下一槽边界 = period_end+30d = now+3h（整周期**没**过 ⇒ 不走
	// lag），但折算只剩 3 小时（bp ≈ 42 < 100）。grace_days=30 让 ③「宽限用尽」不抢在
	// 前面，同时保证派生状态此刻是 **grace**（权益确实在授予面）。
	periodEnd := now.Add(-(29*24 + 21) * time.Hour)
	periodStart := periodEnd.AddDate(0, 0, -plan.PeriodCount)
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance, GraceDays: 30, GroupID: &gid,
		Status: domain.SubscriptionStatusGrace, Source: domain.SubscriptionSourcePurchase,
		StartedAt: periodStart, PeriodStart: periodStart, PeriodEnd: periodEnd,
		AnchorDay: periodStart.Day(), AutoRenew: true,
	})
	pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance, GraceDays: 30,
		PeriodStart: periodStart, PeriodEnd: periodEnd,
		GrantedAmount: plan.Allowance, ProrationBP: 10000, ChargedAmount: plan.Price,
	}, plan.Allowance)
	// 已付续费单（槽 1）：动作 B 的「已付未发放」分支 ⇒ `issueTx` 只能返回 Skipped。
	ord := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, plan.Price)
	require.NoError(t, repos.MarkOrderPaidNoCode(ctx, ord.ID, "T-ent-reclaim", nil))

	// 前提：终止前派生状态是 grace ⇒ 订阅确实授予该私有组（权益在授予面）。
	_, granted, err := svc.checkGroupEligible(ctx, u.ID, g.ID)
	require.NoError(t, err, "终止前：订阅授予该私有组")
	require.NotNil(t, granted)
	require.Equal(t, domain.SubscriptionStatusGrace,
		domain.EffectiveSubscriptionStatus(sub.Status, sub.Source, sub.StartedAt,
			sub.PeriodEnd, sub.AutoRenew, sub.GraceDays, sub.CanceledAt, now),
		"前提：终止前派生状态是 grace（权益授予面）")

	w := pgSweepWorker(t, svc, repos)
	res, err := w.SweepOnce(ctx, now)
	require.NoError(t, err)
	require.EqualValues(t, 1, res.Expired)

	// ① 权益回收（本轮修复的验收点）：派生 canceled ⇒ 不授予；组资格由「授予」变「拒绝」。
	after, err := repos.GetSubscription(ctx, sub.ID)
	require.NoError(t, err)
	effective := domain.EffectiveSubscriptionStatus(after.Status, after.Source, after.StartedAt,
		after.PeriodEnd, after.AutoRenew, after.GraceDays, after.CanceledAt, now)
	require.Equal(t, domain.SubscriptionStatusCanceled, effective,
		"`canceled_at` 优先于一切 ⇒ 宽限窗口内也必须是 canceled")
	require.False(t, domain.SubscriptionGrantsEntitlement(effective),
		"终止后不得再授予组资格/并发 floor")
	_, _, err = svc.checkGroupEligible(ctx, u.ID, g.ID)
	require.ErrorIs(t, err, ErrGroupNotEligible, "订阅授予必须随终止消失")
	current, err := svc.grantingSubscription(ctx, u.ID)
	require.NoError(t, err)
	require.Nil(t, current, "授予期订阅的唯一读点也必须返回 nil")

	// ② 两列成对落库（`SetCanceledAt` 的契约；只写 status 会让 ① 回退）。
	require.Equal(t, domain.SubscriptionStatusCanceled, after.Status,
		"终止必须落 canceled（不是 expired：状态列要能表达「权益此刻不算数」）")
	require.NotNil(t, after.CanceledAt, "`canceled_at` 必须成对写（权益回收的唯一判据）")

	// ③ 再跑一轮：B 候选（`status IN ('active','grace')`）不再命中 ⇒ 无新增事件。
	before := pgSubEventActions(t, repos, sub.ID)
	require.Equal(t, 1, countAction(before, domain.SubscriptionEventExpired),
		"终止事件恰好一次（F 终止率来源）")
	res2, err := w.SweepOnce(ctx, now)
	require.NoError(t, err)
	require.Zero(t, res2.Expired)
	require.Equal(t, before, pgSubEventActions(t, repos, sub.ID),
		"重跑 sweep 不得新增任何事件")

	// ④ 付款回调不复活：槽 2 的未决单收到成功通知 ⇒ `recomputeStatusTx` 见 `canceled_at`
	// 派生 canceled（不是 grace），履约走 ④ 终态分支：置 paid + 人工处置事件，不发放。
	late := pgSubSeedOrder(t, repos, sub.ID, u.ID, 2, 0, plan.Price)
	_, err = svc.CompleteOrder(ctx, subPaidInput(late))
	require.NoError(t, err)

	revived, err := repos.GetSubscription(ctx, sub.ID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusCanceled, revived.Status,
		"付款回调不得把终止行写回 grace/active")
	require.NotNil(t, revived.CanceledAt)
	missed, err := repos.GetCycle(ctx, sub.ID, 2, 0)
	require.NoError(t, err)
	require.Nil(t, missed, "终态订阅不得发放新周期")
	paidLate, err := repos.GetOrderByID(ctx, late.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, paidLate.Status, "钱已到账 ⇒ 置 paid 止损")
	require.Equal(t, "subscription_canceled",
		pgSubEventReason(t, repos, sub.ID, domain.SubscriptionEventLatePaymentManual),
		"④ 的 reason 由派生状态决定（canceled，不是 expired）")
	require.NotContains(t, pgSubEventActions(t, repos, sub.ID),
		domain.SubscriptionEventRenewed, "终态订阅不得续发")

	// 回调之后再跑一轮 sweep：依然无新增事件（旧实现把 grace 写回 status 后会在这一轮
	// 重新命中动作 B 并再终止一次）。
	afterPay := pgSubEventActions(t, repos, sub.ID)
	res3, err := w.SweepOnce(ctx, now)
	require.NoError(t, err)
	require.Zero(t, res3.Expired)
	require.Equal(t, afterPay, pgSubEventActions(t, repos, sub.ID),
		"付款回调之后 B 候选仍不得命中该行")
}

// ---------- 权益回收：两条 lag 终止 ⇒ canceled + canceled_at ----------

// TestSweepLagTerminalReclaimsEntitlement_PG 两条 **lag** 终止路径的「权益回收」面
// （与 `TestSweepProratedTerminalReclaimsEntitlement_PG` 同形；上一轮登记的同类残留）。
//
// 旧行为：`activationLagTx` / `renewalLagTx` 只写 `UpdateSubscriptionStatus(expired)`。
// lag 的触发条件是「整期已过」，但 `grace_days` 与周期长度是**两个独立条款**——下面两个
// 夹具刻意落在 `period_end <= now < period_end + grace` 的窗口里（A：30 天套餐 + 30 天
// 宽限、期末 1 天前；B：7 天套餐 + 30 天宽限、期末 8 天前 ⇒ 下一整周期也已过）：
// `status='expired'` 且 `canceled_at IS NULL` 的行派生仍是 **`grace`** ⇒ 权益没回收，
// 且付款回调的 `recomputeStatusTx` 把 grace 写回 `status` ⇒ 行重回 A/B 候选再终止一次
// （每笔付款一对事件、`/ops` 的 `expired` 重复计数）。
//
// 现在两条路径都走 `terminateSkippedSlotTx`（`canceled_at` + `status='canceled'` 成对写，
// 照 `payment.go` 的「钱已收但发不出」先例）：
//
//	① 两列成对落库（`status='canceled'` + 非空 `canceled_at`）；
//	② 派生 `canceled` ⇒ `SubscriptionGrantsEntitlement` 为假（宽限窗口内也不授予）；
//	③ 重跑 sweep 无新增事件（候选谓词排除终态行）；
//	④ 付款回调不复活：置 paid + `late_payment_manual(subscription_canceled)`、不发放，
//	   回调之后再跑一轮仍无新增事件。
//
// 事件词**不变**：`cycle_skipped(reason=*_lag)` 与 `expired(reason=*_lag)` 各恰好一次
// （F 终止率的来源；状态列与事件词是两个面）。
//
// 变异：把两条路径改回 `UpdateSubscriptionStatus(expired)` ⇒ ①/②/④ 必红
// （派生 `grace` ⇒ 仍在授予面、回调后 `status=grace`、随后 sweep 重写一对事件）。
func TestSweepLagTerminalReclaimsEntitlement_PG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	t.Run("动作 A 首期滞后 ⇒ canceled + canceled_at、不授予、回调不复活", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-lag-ent-a", domain.PeriodKindDays, 30, 7_000, 3_000)
		u := pgSubUserRow(t, repos, "sweep-lag-ent-a@example.com", 0)
		g := seedSubEntitlementGroup(t, repos, "sweep-lag-ent-a-g", domain.GroupVisibilityPrivate)
		gid := g.ID
		// 锚点 31 天前 ⇒ 首期边界 B_1 = now − 1d：lag 命中（`now >= period_end`），而宽限
		// 窗口（`period_end + 30d` = now + 29d）仍覆盖 now ⇒ 旧行为下终止后派生是 grace。
		started := now.AddDate(0, 0, -31)
		periodEnd := started.AddDate(0, 0, plan.PeriodCount)
		sub := pgSubSeed(t, repos, &domain.Subscription{
			UserID: u.ID, PlanID: plan.ID,
			PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance, GraceDays: 30, GroupID: &gid,
			Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourcePurchase,
			StartedAt: started, PeriodStart: started, PeriodEnd: periodEnd,
			AnchorDay: started.Day(), AutoRenew: true,
		})
		// 已付首单（付款回调已置 paid、发放被停在边界上）⇒ 动作 A 的 lag 分支。
		ord := pgSubSeedOrder(t, repos, sub.ID, u.ID, 0, 0, plan.Price)
		require.NoError(t, repos.MarkOrderPaidNoCode(ctx, ord.ID, "T-lag-ent-a", nil))

		// 前提：待支付行的派生是 `pending`（E1 的唯一例外）⇒ 终止前不在授予面。
		require.Equal(t, domain.SubscriptionStatusPending,
			domain.EffectiveSubscriptionStatus(sub.Status, sub.Source, sub.StartedAt,
				sub.PeriodEnd, sub.AutoRenew, sub.GraceDays, sub.CanceledAt, now),
			"前提：purchase+pending 派生 pending（不按 started_at 派生）")

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res.Activated, "整期已过不发放")
		require.EqualValues(t, 1, res.Expired, "lag 终止计入 ops 的 expired")

		// ① 两列成对落库。
		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusCanceled, after.Status,
			"lag 终止必须落 canceled（不是 expired：状态列要能表达「权益此刻不算数」）")
		require.NotNil(t, after.CanceledAt, "`canceled_at` 必须成对写（权益回收的唯一判据）")

		// ② 派生 canceled ⇒ 不授予（宽限窗口内也必须是 canceled）。
		effective := domain.EffectiveSubscriptionStatus(after.Status, after.Source, after.StartedAt,
			after.PeriodEnd, after.AutoRenew, after.GraceDays, after.CanceledAt, now)
		require.Equal(t, domain.SubscriptionStatusCanceled, effective,
			"`canceled_at` 优先于一切 ⇒ 宽限窗口内也必须是 canceled")
		require.False(t, domain.SubscriptionGrantsEntitlement(effective),
			"终止后不得再授予组资格/并发 floor")
		_, _, err = svc.checkGroupEligible(ctx, u.ID, g.ID)
		require.ErrorIs(t, err, ErrGroupNotEligible, "订阅授予必须随终止消失")

		// 事件词不变：cycle_skipped / late_payment_manual / expired 各恰好一次。
		actions := pgSubEventActions(t, repos, sub.ID)
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventCycleSkipped))
		require.Equal(t, "activation_lag", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventCycleSkipped))
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventLatePaymentManual),
			"已收的钱必须留恰好一条人工处置痕迹")
		require.Equal(t, "activation_lag", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventLatePaymentManual))
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventExpired),
			"终止事件恰好一次（F 终止率来源）")
		require.Equal(t, "activation_lag", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventExpired))
		require.EqualValues(t, 1, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPaid),
			"已付单保持 paid（钱已到账，人工处置）")

		// ③ 重跑：候选谓词（`canceled_at IS NULL`）不再命中 ⇒ 无新增事件。
		res2, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res2.Expired)
		require.Equal(t, actions, pgSubEventActions(t, repos, sub.ID),
			"重跑 sweep 不得新增任何事件")

		// ④ 付款回调不复活：新一张 pending 首单收成功通知 ⇒ ④ 终态分支（paid + 人工处置）。
		late := pgSubSeedOrder(t, repos, sub.ID, u.ID, 0, 0, plan.Price)
		_, err = svc.CompleteOrder(ctx, subPaidInput(late))
		require.NoError(t, err)

		revived, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusCanceled, revived.Status,
			"付款回调不得把终止行写回 grace/active")
		require.NotNil(t, revived.CanceledAt)
		cycles, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Empty(t, cycles, "终态订阅不得发放周期")
		paidLate, err := repos.GetOrderByID(ctx, late.ID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderStatusPaid, paidLate.Status, "钱已到账 ⇒ 置 paid 止损")
		require.Equal(t, "subscription_canceled",
			pgSubEventReason(t, repos, sub.ID, domain.SubscriptionEventLatePaymentManual),
			"④ 的 reason 由派生状态决定（canceled，不是 expired）")

		// 回调之后再跑一轮：旧实现把 grace 写回 status 后会在这一轮重新命中 A 并再写一对事件。
		afterPay := pgSubEventActions(t, repos, sub.ID)
		res3, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res3.Expired)
		require.Equal(t, afterPay, pgSubEventActions(t, repos, sub.ID),
			"付款回调之后 A 候选仍不得命中该行")
	})

	t.Run("动作 B 整周期滞后 ⇒ canceled + canceled_at、不授予、回调不复活", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		// 7 天周期 + 30 天宽限：下一整周期（期末 + 7d = now − 1d）已过 ⇒ 走 lag，而
		// 「期末 + 30d」仍覆盖 now ⇒ 旧行为下终止后派生是 grace（`grace_days > period`）。
		plan := pgSubPlanRow(t, repos, "sweep-lag-ent-b", domain.PeriodKindDays, 7, 4_000, 2_000)
		u := pgSubUserRow(t, repos, "sweep-lag-ent-b@example.com", 50_000)
		g := seedSubEntitlementGroup(t, repos, "sweep-lag-ent-b-g", domain.GroupVisibilityPrivate)
		gid := g.ID
		periodEnd := now.AddDate(0, 0, -8)
		periodStart := periodEnd.AddDate(0, 0, -plan.PeriodCount)
		sub := pgSubSeed(t, repos, &domain.Subscription{
			UserID: u.ID, PlanID: plan.ID,
			PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance, GraceDays: 30, GroupID: &gid,
			Status: domain.SubscriptionStatusGrace, Source: domain.SubscriptionSourcePurchase,
			StartedAt: periodStart, PeriodStart: periodStart, PeriodEnd: periodEnd,
			AnchorDay: periodStart.Day(), AutoRenew: true,
		})
		pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
			SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
			PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance, GraceDays: 30,
			PeriodStart: periodStart, PeriodEnd: periodEnd,
			GrantedAmount: plan.Allowance, ProrationBP: 10000, ChargedAmount: plan.Price,
		}, plan.Allowance)
		// 下一槽（1）的未决续费单：lag 终止必须关掉它（L9-2；同一原语 `terminateSkippedSlotTx`）。
		missedOrder := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, plan.Price)

		// 前提：终止前派生 grace ⇒ 订阅确实授予该私有组（权益在授予面）。
		_, granted, err := svc.checkGroupEligible(ctx, u.ID, g.ID)
		require.NoError(t, err, "终止前：订阅授予该私有组")
		require.NotNil(t, granted)
		require.Equal(t, domain.SubscriptionStatusGrace,
			domain.EffectiveSubscriptionStatus(sub.Status, sub.Source, sub.StartedAt,
				sub.PeriodEnd, sub.AutoRenew, sub.GraceDays, sub.CanceledAt, now),
			"前提：终止前派生状态是 grace（权益授予面）")

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res.Renewed, "整周期已过不续费")
		require.Zero(t, res.Insufficient, "整周期已过不尝试扣款")
		require.EqualValues(t, 1, res.Expired)
		require.EqualValues(t, 50_000, pgSweepBalance(t, repos, u.ID), "不得扣款")

		// ① 两列成对落库 + 未收口周期已收口、同槽未决单已关。
		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusCanceled, after.Status,
			"lag 终止必须落 canceled（不是 expired：状态列要能表达「权益此刻不算数」）")
		require.NotNil(t, after.CanceledAt, "`canceled_at` 必须成对写（权益回收的唯一判据）")
		closedCycle, err := repos.GetCycle(ctx, sub.ID, 0, 0)
		require.NoError(t, err)
		require.NotNil(t, closedCycle.SettledAt, "lag 终止必须收口未收口周期")
		missed, err := repos.GetCycle(ctx, sub.ID, 1, 0)
		require.NoError(t, err)
		require.Nil(t, missed, "漏掉的槽不补发")
		closedOrder, err := repos.GetOrderByID(ctx, missedOrder.ID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderStatusClosed, closedOrder.Status,
			"lag 终止必须关闭同槽未决续费单（L9-2）")

		// ② 派生 canceled ⇒ 不授予（宽限窗口内也必须是 canceled）。
		effective := domain.EffectiveSubscriptionStatus(after.Status, after.Source, after.StartedAt,
			after.PeriodEnd, after.AutoRenew, after.GraceDays, after.CanceledAt, now)
		require.Equal(t, domain.SubscriptionStatusCanceled, effective,
			"`canceled_at` 优先于一切 ⇒ 宽限窗口内也必须是 canceled")
		require.False(t, domain.SubscriptionGrantsEntitlement(effective),
			"终止后不得再授予组资格/并发 floor")
		_, _, err = svc.checkGroupEligible(ctx, u.ID, g.ID)
		require.ErrorIs(t, err, ErrGroupNotEligible, "订阅授予必须随终止消失")

		// 事件词不变。
		actions := pgSubEventActions(t, repos, sub.ID)
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventCycleSkipped))
		require.Equal(t, "renewal_lag", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventCycleSkipped))
		require.Equal(t, 1, countAction(actions, domain.SubscriptionEventExpired))
		require.Equal(t, "renewal_lag", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventExpired))
		require.NotContains(t, actions, domain.SubscriptionEventRenewed)

		// ③ 重跑：候选谓词（`canceled_at IS NULL`）不再命中 ⇒ 无新增事件。
		res2, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res2.Expired)
		require.Equal(t, actions, pgSubEventActions(t, repos, sub.ID),
			"重跑 sweep 不得新增任何事件")

		// ④ 付款回调不复活：下一槽之后的一张 pending 单收成功通知 ⇒ ④ 终态分支。
		late := pgSubSeedOrder(t, repos, sub.ID, u.ID, 2, 0, plan.Price)
		_, err = svc.CompleteOrder(ctx, subPaidInput(late))
		require.NoError(t, err)

		revived, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusCanceled, revived.Status,
			"付款回调不得把终止行写回 grace/active")
		require.NotNil(t, revived.CanceledAt)
		lateCycle, err := repos.GetCycle(ctx, sub.ID, 2, 0)
		require.NoError(t, err)
		require.Nil(t, lateCycle, "终态订阅不得发放新周期")
		paidLate, err := repos.GetOrderByID(ctx, late.ID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderStatusPaid, paidLate.Status, "钱已到账 ⇒ 置 paid 止损")
		require.Equal(t, "subscription_canceled",
			pgSubEventReason(t, repos, sub.ID, domain.SubscriptionEventLatePaymentManual),
			"④ 的 reason 由派生状态决定（canceled，不是 expired）")
		require.NotContains(t, pgSubEventActions(t, repos, sub.ID),
			domain.SubscriptionEventRenewed, "终态订阅不得续发")

		// 回调之后再跑一轮：旧实现把 grace 写回 status 后会在这一轮重新命中 B 并再终止一次。
		afterPay := pgSubEventActions(t, repos, sub.ID)
		res3, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res3.Expired)
		require.Equal(t, afterPay, pgSubEventActions(t, repos, sub.ID),
			"付款回调之后 B 候选仍不得命中该行")
	})
}

// ---------- L9-2：终止收口关闭同槽未决续费单 ----------

// TestSweepTerminationClosesPendingOrders_PG 整支评审 L9-2：四条终止路径（动作 C 到期、
// 动作 B 整周期滞后、折算为 0、动作 A 排期滞后）都必须把**同槽未决续费单**置 `closed`。
//
// 不关单的后果是资损面：订阅已落终态 ⇒ 那一槽永远不会再发放（履约分支对
// expired/canceled 只写 `late_payment_manual`），但用户订单列表里还挂着一张「待支付」，
// 用户付了钱什么也拿不到。
//
// 最后一段顺带钉住「付款回调对 closed 单」的既有口径：`CompleteOrder` 返回
// `ErrOrderClosed`（映射为 `fail_reason=closed` 的 200 fail），订单**保持 closed**。
func TestSweepTerminationClosesPendingOrders_PG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	pendingStatus := domain.OrderStatusPending

	// pendingTotal 用户订单列表里「待支付」的行数（service.ListOrders 的用户面口径）。
	pendingTotal := func(t *testing.T, repos *repository.Repository, userID int64) int64 {
		t.Helper()
		_, total, err := repos.ListOrders(ctx, inputmodel.OrderQuery{
			UserID: userID, Status: &pendingStatus,
		})
		require.NoError(t, err)
		return total
	}
	orderStatus := func(t *testing.T, repos *repository.Repository, orderID int64) domain.OrderStatus {
		t.Helper()
		o, err := repos.GetOrderByID(ctx, orderID)
		require.NoError(t, err)
		return o.Status
	}

	t.Run("动作 C 到期收口 ⇒ 同槽 pending 单 closed", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-l92-c", domain.PeriodKindDays, 30, 4_000, 2_000)
		u := pgSubUserRow(t, repos, "sweep-l92-c@example.com", 0)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			false, 0, now.Add(-time.Hour), plan.Allowance)
		// 余额不足分支留下的续费单（槽 1 = NextCycleIndex）。
		ord := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, plan.Price)
		require.EqualValues(t, 1, pendingTotal(t, repos, u.ID))

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Expired)

		require.Equal(t, domain.OrderStatusClosed, orderStatus(t, repos, ord.ID),
			"终止后同槽未决单必须 closed")
		require.Zero(t, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPending))
		require.Zero(t, pendingTotal(t, repos, u.ID),
			"用户订单列表不得再显示这张「待支付」")

		// 付款回调（closed 是终态）：走既有 fail+closed 口径——返回 ErrOrderClosed，
		// 订单**保持** closed（不复活、不入账）。
		closedOrd, err := repos.GetOrderByID(ctx, ord.ID)
		require.NoError(t, err)
		_, payErr := svc.CompleteOrder(ctx, subPaidInput(closedOrd))
		require.ErrorIs(t, payErr, ErrOrderClosed, "closed 单收到成功通知必须 fail")
		require.Equal(t, domain.OrderFailReasonClosed, OrderFailReason(payErr),
			"fail_reason=closed（handler 按 200 fail 落审计）")
		require.Equal(t, domain.OrderStatusClosed, orderStatus(t, repos, ord.ID),
			"closed 是终态：回调不得把它改回 paid")

		// 幂等：再跑一轮不再动这张单、不再写事件。
		res2, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.Zero(t, res2.Expired)
		require.Equal(t, domain.OrderStatusClosed, orderStatus(t, repos, ord.ID))
		require.Equal(t, 1, countAction(pgSubEventActions(t, repos, sub.ID),
			domain.SubscriptionEventExpired))
	})

	t.Run("动作 B 整周期滞后 ⇒ 同槽 pending 单 closed", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-l92-lag", domain.PeriodKindDays, 30, 4_000, 2_000)
		u := pgSubUserRow(t, repos, "sweep-l92-lag@example.com", 0)
		// 下一整周期（+30d）也已过去 ⇒ 走 renewal_lag。
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 7, now.AddDate(0, 0, -40), plan.Allowance)
		ord := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, plan.Price)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Expired)

		require.Equal(t, domain.OrderStatusClosed, orderStatus(t, repos, ord.ID),
			"lag 终止后同槽未决单必须 closed")
		require.Zero(t, pgSweepOrderCount(t, repos, sub.ID, domain.OrderStatusPending))
		require.Zero(t, pendingTotal(t, repos, u.ID))
		require.Equal(t, "renewal_lag", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventExpired))
	})

	t.Run("折算为 0 收口 ⇒ 同槽 pending 单 closed", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-l92-pro", domain.PeriodKindDays, 30, 4_000, 2_000)
		u := pgSubUserRow(t, repos, "sweep-l92-pro@example.com", 100_000)
		// grace_days=0：否则 ③「宽限用尽」先返回，走不到折算预判。
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 0, now.Add(-(29*24+21)*time.Hour), plan.Allowance)
		ord := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, plan.Price)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Expired)

		require.Equal(t, domain.OrderStatusClosed, orderStatus(t, repos, ord.ID),
			"折算为 0 收口后同槽未决单必须 closed")
		require.Zero(t, pendingTotal(t, repos, u.ID))
		require.Equal(t, "proration_zero", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventExpired))
	})

	t.Run("动作 A 排期滞后 ⇒ 槽 0 pending 单 closed", func(t *testing.T) {
		svc, repos, _ := pgSweepSvc(t)
		plan := pgSubPlanRow(t, repos, "sweep-l92-alag", domain.PeriodKindDays, 30, 600, 300)
		u := pgSubUserRow(t, repos, "sweep-l92-alag@example.com", 0)
		// admin 行没有已付单（A 的候选只看 source='admin'）；这里挂一张历史遗留的未决单，
		// 正是「订阅终止了、单还挂在用户列表上待支付」的形态。
		started := now.AddDate(0, 0, -40)
		sub := pgSubSeed(t, repos, &domain.Subscription{
			UserID: u.ID, PlanID: plan.ID,
			PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourceAdmin,
			StartedAt: started, PeriodStart: started,
			PeriodEnd: started.AddDate(0, 0, 30), AnchorDay: started.Day(),
		})
		ord := pgSubSeedOrder(t, repos, sub.ID, u.ID, 0, 0, plan.Price)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Expired)

		require.Equal(t, domain.OrderStatusClosed, orderStatus(t, repos, ord.ID),
			"activation_lag 终止后槽 0 未决单必须 closed")
		require.Zero(t, pendingTotal(t, repos, u.ID))
		require.Equal(t, "activation_lag", pgSubEventReason(t, repos, sub.ID,
			domain.SubscriptionEventExpired))
	})
}

// ---------- 辅助 ----------

// ptrOf 取地址（断言周期行 order_id 用）。
func ptrOf(v int64) *int64 { return &v }

// countAction 统计某动作出现次数。
func countAction(actions []string, want string) int {
	n := 0
	for _, a := range actions {
		if a == want {
			n++
		}
	}
	return n
}

// pgSubEventDetail 取某动作最近一条事件的 detail（jsonb → map）。
func pgSubEventDetail(t *testing.T, repos *repository.Repository, subID int64, action string) map[string]any {
	t.Helper()
	events, err := repos.ListEvents(context.Background(), subID, 0)
	require.NoError(t, err)
	for _, e := range events {
		if e.Action != action {
			continue
		}
		out := map[string]any{}
		require.NoError(t, json.Unmarshal(e.Detail, &out))
		return out
	}
	t.Fatalf("subscription %d 没有 %q 事件", subID, action)
	return nil
}

// isSweepExpectedRaceErr 并发下允许的失败形态，只有两类：
//
//  1. **事务级冲突重试耗尽**：`withSubscriptionWriteRetry` 只认 `pgretry` 的 SQLSTATE
//     （40P01/55P03），3 次仍冲突时**原样返回裸 `*pgconn.PgError`**——映射成 service 的
//     `ErrConflict` 只发生在 HTTP 边界的 `mapSubscriptionWriteErr`，`SweepOnce` 不经过它。
//     所以判据必须是 `pgretry.IsRetryableTxErr`，`errors.Is` 在这一类上什么也看不到。
//  2. **事务内条件迁移不命中**：另一条路径抢先（例如订单已被付款回调置 paid），
//     `MarkOrderPaidNoCode` 的 `WHERE status='pending'` 0 行 ⇒ 仓储返回包装过的
//     `repository.ErrConflict`。
//
// 刻意**不**接受 `domain.ErrInternal`：那是数据/代码真错（槽号越界、生成 out_trade_no
// 失败、`cycleBoundary` 一类），宽放会把本该红的失败吞成绿。
func isSweepExpectedRaceErr(err error) bool {
	return pgretry.IsRetryableTxErr(err) || errors.Is(err, repository.ErrConflict)
}

// ---------- E3：续费失败/宽限提醒（真库的触发面与幂等） ----------

// pgSweepSvcWithMail 与 `pgSweepSvc` 同款，但装配**邮件面**：
//   - `mailSettings` 覆盖 `mail.*`（nil = `enabled+host+from+port` 四件套齐全）；
//   - `loc` 是订阅锚点时区（`{{period_end}}` 的格式化判据）；
//   - `rec` 是记录型 enqueuer（nil = 未装配 `MailEnqueue`，实现 `Enqueue` 的错误注入）。
func pgSweepSvcWithMail(t *testing.T, mailSettings map[string]string, loc *time.Location, rec MailEnqueuer) (*Service, *repository.Repository) {
	t.Helper()
	repos := pgSubRepos(t)
	ctx := context.Background()
	_, err := repos.SetSetting(ctx, domain.SettingOrderTTLMinutes, domain.SettingTypeNumber, "30")
	require.NoError(t, err)
	defaults := map[string]string{
		"mail.enabled":      "true",
		"mail.smtp_host":    "127.0.0.1",
		"mail.smtp_port":    "2525",
		"mail.from_address": "from@example.com",
		"mail.tls":          "none",
	}
	for k, v := range mailSettings {
		defaults[k] = v
	}
	types := map[string]domain.SettingType{
		"mail.enabled":      domain.SettingTypeSwitch,
		"mail.smtp_host":    domain.SettingTypeString,
		"mail.smtp_port":    domain.SettingTypeNumber,
		"mail.from_address": domain.SettingTypeString,
		"mail.tls":          domain.SettingTypeString,
	}
	for k, v := range defaults {
		_, err := repos.SetSetting(ctx, k, types[k], v)
		require.NoError(t, err)
	}
	snap := settingssnap.New(repos, nil)
	require.NoError(t, snap.Load(ctx))
	svc := New(Deps{
		Store: repos, Invalidate: &invRecorder{}, EmailCodeStore: newFakeStore(),
		SettingsSnapshot: snap, Publisher: &pubRecorder{}, MailEnqueue: rec,
		SubscriptionLocation: loc,
	})
	return svc, repos
}

// pgSweepMailUser 种一个带邮箱的采购用户（余额不足：`plan.Price - 1`）。
func pgSweepMailUser(t *testing.T, repos *repository.Repository, email string, balance int64) *domain.User {
	t.Helper()
	return pgSubUserRow(t, repos, email, balance)
}

// TestSweepRenewalReminderMail_PG 续费失败提醒的触发面（E3-3/E3-4/E3-5）：
//
//	新建 pending 单 ⇒ 恰一封（变量：plan/period_end/grace/amount/purpose/收件人）
//	重跑（复用同一张 pending 单）⇒ 0 封
//	余额足 / admin 免单 / 邮件未配置 / 未装配 enqueuer ⇒ 0 封
//	Enqueue 报错 ⇒ 续费不回滚（订单仍 pending、事件仍在、不计 Failures）
//
// 提醒的**幂等**完全来自「只有新建 pending 单那一轮才产生载荷」，所以这里必须走真库
// 的三个续费分支——fake 只能钉住入队门的真值表（见 `subscription_sweep_test.go`）。
func TestSweepRenewalReminderMail_PG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	// 锚点时区刻意不是 UTC：`{{period_end}}` 必须按 subLocation() 格式化（UTC 会串日）。
	loc := time.FixedZone("CST", 8*3600)

	t.Run("新建 pending 单 ⇒ 恰一封，变量正确", func(t *testing.T) {
		rec := &sweepMailRecorder{}
		svc, repos := pgSweepSvcWithMail(t, nil, loc, rec)
		plan := pgSubPlanRow(t, repos, "sweep-mail-new", domain.PeriodKindDays, 30,
			2_000_000_000, 1_000_000_000)
		u := pgSweepMailUser(t, repos, "sweep-mail-new@example.com", plan.Price-1)
		periodEnd := now.Add(-time.Hour).Truncate(time.Second)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase,
			true, 3, periodEnd, plan.Allowance)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Insufficient)
		require.Zero(t, res.Failures, "邮件面不参与续费失败计数")

		tasks := rec.snapshot()
		require.Len(t, tasks, 1, "新建 pending 单那一次恰一封")
		task := tasks[0]
		require.Equal(t, u.Email, task.To, "收件人是订阅用户本人")
		require.Equal(t, domain.EmailTemplateSubscriptionRenewalFailed, task.Purpose)
		require.Equal(t, plan.Name, task.PlanName, "{{plan_name}} = 套餐名（与价格同一次 GetPlan）")
		require.Equal(t, 3, task.GraceDays)
		require.EqualValues(t, plan.Price, task.AmountMillis, "{{amount}} = 本次应收金额（1e-9 USD）")
		require.Equal(t, periodEnd.In(loc).Format(time.RFC3339), task.PeriodEnd,
			"{{period_end}} = 当前周期上界，按 subLocation() 格式化")
		// 未决单与 `renewal_failed` 事件仍然照写（邮件不改变续费语义）。
		pending, err := repos.GetPendingOrderForSlot(ctx, sub.ID, u.ID, 1, 0)
		require.NoError(t, err)
		require.NotNil(t, pending)
		require.Equal(t, 1, countAction(pgSubEventActions(t, repos, sub.ID),
			domain.SubscriptionEventRenewalFailed))

		// 第二轮：复用同一张 pending 单 ⇒ 不再发（宽限期不得被邮件放大）。
		res2, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res2.Insufficient)
		require.Len(t, rec.snapshot(), 1, "复用 pending 单的 tick 不得重复发信")
		require.Equal(t, 1, countAction(pgSubEventActions(t, repos, sub.ID),
			domain.SubscriptionEventRenewalFailed), "事件同样只写一次")
	})

	t.Run("余额足续费成功 ⇒ 0 封", func(t *testing.T) {
		rec := &sweepMailRecorder{}
		svc, repos := pgSweepSvcWithMail(t, nil, loc, rec)
		plan := pgSubPlanRow(t, repos, "sweep-mail-paid", domain.PeriodKindDays, 30,
			2_000_000_000, 1_000_000_000)
		u := pgSweepMailUser(t, repos, "sweep-mail-paid@example.com", plan.Price)
		pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase, true, 3, now.Add(-time.Hour), plan.Allowance)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Renewed)
		require.Empty(t, rec.snapshot(), "成功续费不是「续费失败」，不发提醒")
	})

	t.Run("admin 免单续发 ⇒ 0 封", func(t *testing.T) {
		rec := &sweepMailRecorder{}
		svc, repos := pgSweepSvcWithMail(t, nil, loc, rec)
		plan := pgSubPlanRow(t, repos, "sweep-mail-admin", domain.PeriodKindDays, 30, 5_000, 1_000)
		u := pgSweepMailUser(t, repos, "sweep-mail-admin@example.com", 0)
		pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourceAdmin, true, 3, now.Add(-time.Hour), plan.Allowance)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Renewed)
		require.Empty(t, rec.snapshot(), "免单续发不会余额不足")
	})

	t.Run("邮件未配置完整 ⇒ 0 封（不阻塞续费）", func(t *testing.T) {
		rec := &sweepMailRecorder{}
		svc, repos := pgSweepSvcWithMail(t, map[string]string{"mail.smtp_host": ""}, loc, rec)
		plan := pgSubPlanRow(t, repos, "sweep-mail-nocfg", domain.PeriodKindDays, 30, 1_000, 500)
		u := pgSweepMailUser(t, repos, "sweep-mail-nocfg@example.com", 0)
		pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase, true, 3, now.Add(-time.Hour), plan.Allowance)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Insufficient, "续费照旧失败并留 pending 单")
		require.Zero(t, res.Failures, "没配 SMTP 不是续费故障")
		require.Empty(t, rec.snapshot())
	})

	t.Run("未装配 MailEnqueue ⇒ 0 封且不报错", func(t *testing.T) {
		svc, repos := pgSweepSvcWithMail(t, nil, loc, nil)
		plan := pgSubPlanRow(t, repos, "sweep-mail-nil", domain.PeriodKindDays, 30, 1_000, 500)
		u := pgSweepMailUser(t, repos, "sweep-mail-nil@example.com", 0)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase, true, 3, now.Add(-time.Hour), plan.Allowance)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Insufficient)
		require.Zero(t, res.Failures)
		require.Equal(t, 1, countAction(pgSubEventActions(t, repos, sub.ID),
			domain.SubscriptionEventRenewalFailed), "没装配邮件不影响事件与订单")
	})

	t.Run("Enqueue 报错（队列满）⇒ 不回滚续费", func(t *testing.T) {
		rec := &sweepMailRecorder{err: ErrMailQueueFull}
		svc, repos := pgSweepSvcWithMail(t, nil, loc, rec)
		plan := pgSubPlanRow(t, repos, "sweep-mail-full", domain.PeriodKindDays, 30,
			2_000_000_000, 1_000_000_000)
		u := pgSweepMailUser(t, repos, "sweep-mail-full@example.com", plan.Price-1)
		sub := pgSweepDueSubscription(t, repos, u, plan, domain.SubscriptionSourcePurchase, true, 3, now.Add(-time.Hour), plan.Allowance)

		w := pgSweepWorker(t, svc, repos)
		res, err := w.SweepOnce(ctx, now)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.Insufficient)
		require.Zero(t, res.Failures, "队列满不是续费故障：丢弃、不补发、不回滚")

		// 续费结果一字不变：pending 单在、事件在、余额未动。
		pending, err := repos.GetPendingOrderForSlot(ctx, sub.ID, u.ID, 1, 0)
		require.NoError(t, err)
		require.NotNil(t, pending)
		require.EqualValues(t, plan.Price-1, pgSweepBalance(t, repos, u.ID))
		require.Equal(t, 1, countAction(pgSubEventActions(t, repos, sub.ID),
			domain.SubscriptionEventRenewalFailed))
		require.Empty(t, rec.snapshot(), "注入错误时记录器不落任务（语义 = 队列满丢弃）")
	})
}
