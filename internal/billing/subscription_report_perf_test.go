// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

//go:build perf

package billing

// subscription_report_perf_test.go 是 **C-2 车道吞吐实测**（任务 spec
// `subscription-reports` §4.4；设计 `subscription-plans` v14 §5.6/§15/附录 C-2）。
//
// # 要回答的问题
//
// FEFO 车道要不要自己的批上限？设计 §5.6 给了算术（FEFO 语句含窗口函数 + 行级条件
// 更新，每行成本系统性高于余额车道；64000 行批 ≈ 10–21s **持锁** > 别的结算事务的
// lock_timeout=5s，而自适应控制器只对自身 `settleTimeout=10s` 的超时减半 ⇒ 对锁
// 等待失败结构性失明），C-2 要的是**同库同数据量的实测**：
//
//	每批：SettleBalanceBatch vs SettleFefoBatch，同 row 数、单用户单行、单授信行
//
// 记录 ms/批 与每行成本比，并与 `fefoMaxBatchLimit=8000` 的 1.3–2.6s 预算对账。
//
// # 跑法（**不进默认门禁**，build tag = perf）
//
//	go test -tags perf ./internal/billing -run TestFefoBatchPerf -count=1 -v   # 继承测试库 DSN（pgtest 读）
//	C3API_FEFO_PERF_ROWS=1000,8000,64000 …（缺省 1000,8000）
//
// 造数（用户/授信/用量行）不计时；计时区间只包住**结算语句**本身。行数按设计取
// 「单用户单行 + 单授信行」——每行成本与用户数同阶，这是 C-2 的原始口径。

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
	// 数据层测试钩子（pgtest 的 build-time 注册；见 pgrepo/AGENTS.md）。
	_ "github.com/is7qin/c3api/internal/testsupport/pgtest/pgrepo"
)

// fefoPerfDefaultRows C-2 的缺省数据量（64k 只在显式要求时跑：造数本身要分钟级）。
const fefoPerfDefaultRows = "1000,8000"

// fefoPerfRowCost 单行成本（单位）：远小于授信/余额，覆盖点落在第一行 ⇒ 无 spill。
const fefoPerfRowCost int64 = 100

// fefoPerfRows 解析数据量清单（逗号分隔；非法值直接失败，静默忽略会让"跑过 64k"
// 变成一句空话）。
func fefoPerfRows(t *testing.T) []int {
	t.Helper()
	raw := os.Getenv("C3API_FEFO_PERF_ROWS")
	if raw == "" {
		raw = fefoPerfDefaultRows
	}
	parts := strings.Split(raw, ",")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		require.NoError(t, err, "C3API_FEFO_PERF_ROWS 只接受逗号分隔的正整数")
		require.Positive(t, n)
		out = append(out, n)
	}
	return out
}

// newFefoPerfRepos 真实仓 + 池（模板库跑完版本化迁移；分区由 InsertBatch 引导）。
func newFefoPerfRepos(t *testing.T) (*repository.Repository, *pgxpool.Pool) {
	t.Helper()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithPG(context.Background(),
		entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	return repos, pool
}

// fefoPerfSeed 造 n 个用户 + n 行未结算用量（单用户单行）；withGrant 时给每个用户
// 一行授信（FEFO 车道的「单授信行」），否则给余额（余额车道的输入）。
func fefoPerfSeed(t *testing.T, repos *repository.Repository, tag string, n int, withGrant bool) {
	t.Helper()
	ctx := context.Background()
	expires := time.Now().Add(24 * time.Hour).Truncate(time.Second)
	logs := make([]*domain.UsageLog, 0, n)
	for i := 0; i < n; i++ {
		u, err := repos.CreateUser(ctx, &domain.User{
			Email:        fmt.Sprintf("perf-%s-%d@example.com", tag, i),
			PasswordHash: "x", Role: domain.RoleUser, Status: domain.UserStatusActive,
		})
		require.NoError(t, err)
		if withGrant {
			// 授信额 = 成本 + 余量：覆盖点落在第一行，spill=0（不测余额车道开销）。
			require.NoError(t, repos.CreateTempBalance(ctx, u.ID, fefoPerfRowCost+1, &expires, nil))
		} else {
			require.NoError(t, repos.UpdateUserBalance(ctx, u.ID, fefoPerfRowCost*10))
		}
		logs = append(logs, &domain.UsageLog{
			RequestID: fmt.Sprintf("perf-%s-%d", tag, i), UserID: u.ID,
			Model: "gpt-4o", Format: domain.FormatOpenAIChat, StatusCode: 200,
			ErrorType: domain.ErrNone, LatencyMS: 1, InputTokens: 1, OutputTokens: 1,
			TotalTokens: 2, CallCount: 1, Cost: fefoPerfRowCost, BillingTier: "auto",
			CreatedAt: time.Now(),
		})
	}
	// 分块落库：单条 INSERT 的参数上限是 65535（extended protocol），8000 行 ×
	// 全列会超；生产批量也按块走，这里只是把同一写点用两次。
	const chunk = 500
	for start := 0; start < len(logs); start += chunk {
		end := min(start+chunk, len(logs))
		require.NoError(t, repos.Usages.InsertBatch(ctx, logs[start:end]))
	}
}

// fefoPerfLane 车道名（枚举：只允许两条被测车道）。
type fefoPerfLane string

const (
	fefoPerfBalance fefoPerfLane = "balance"
	fefoPerfFefo    fefoPerfLane = "fefo"
)

// measureFefoLane 在**独立克隆库**上造 n 行并计时一条车道的单批结算。
//
// 为什么每条测量都用新克隆：两条车道若共用同一个库，后跑的那条吃的是前一条刚更新过
// 的页与可见性地图（顺序偏差在 8k 行实测里足以把结论反转）。独立库 + `ANALYZE`
// （生产有 autovacuum 统计，刚造完的新库没有）让两侧的输入与计划条件对齐。
//
// 每条测量跑在**自己的子测试**里：`pgtest.Clone` 按测试名的祖先链登记克隆，子测试
// 首次取克隆即独占一个库（父测试从未取过克隆 ⇒ 兄弟之间不会共享）。
func measureFefoLane(t *testing.T, n int, lane fefoPerfLane, rep int) time.Duration {
	t.Helper()
	var d time.Duration
	t.Run(fmt.Sprintf("lane=%s/rows=%d/rep=%d", lane, n, rep), func(t *testing.T) {
		ctx := context.Background()
		repos, pool := newFefoPerfRepos(t)
		fefoPerfSeed(t, repos, fmt.Sprintf("%s-%d", lane, n), n, lane == fefoPerfFefo)
		_, err := pool.Exec(ctx, `ANALYZE public.users, public.temp_balances, public.usage_logs`)
		require.NoError(t, err)

		var rows, marked int64
		start := time.Now()
		switch lane {
		case fefoPerfBalance:
			res, err := repos.SettleBalanceBatch(ctx, n, 1, 0)
			require.NoError(t, err)
			rows, marked = res.BatchRows, res.Marked
		case fefoPerfFefo:
			res, err := repos.SettleFefoBatch(ctx, n, 1, 0)
			require.NoError(t, err)
			rows, marked = res.BatchRows, res.Marked
		default:
			require.FailNow(t, "unknown lane", "%s", lane)
		}
		d = time.Since(start)
		require.Equal(t, int64(n), rows, "整批必须一行不少（否则计时不在同一数据量上）")
		require.Equal(t, int64(n), marked)
	})
	return d
}

// fefoPerfRepeats 每条车道的重复次数（缺省 2：报告里能看出方差）。
func fefoPerfRepeats(t *testing.T) int {
	t.Helper()
	raw := os.Getenv("C3API_FEFO_PERF_REPEATS")
	if raw == "" {
		return 2
	}
	n, err := strconv.Atoi(raw)
	require.NoError(t, err)
	require.Positive(t, n)
	return n
}

// TestFefoBatchPerf C-2：同数据量（独立库）对比两条车道，输出 ms/批、每行成本与
// 控制器在该实测下的收敛点。
func TestFefoBatchPerf(t *testing.T) {
	repeats := fefoPerfRepeats(t)
	for _, n := range fefoPerfRows(t) {
		balDurs := make([]time.Duration, 0, repeats)
		fefoDurs := make([]time.Duration, 0, repeats)
		for i := 0; i < repeats; i++ {
			// 交替顺序（奇数轮先 FEFO）：即便克隆/造数有残余偏差，也不会系统性偏向一侧。
			if i%2 == 0 {
				balDurs = append(balDurs, measureFefoLane(t, n, fefoPerfBalance, i))
				fefoDurs = append(fefoDurs, measureFefoLane(t, n, fefoPerfFefo, i))
			} else {
				fefoDurs = append(fefoDurs, measureFefoLane(t, n, fefoPerfFefo, i))
				balDurs = append(balDurs, measureFefoLane(t, n, fefoPerfBalance, i))
			}
		}
		balMean := meanDuration(balDurs)
		fefoMean := meanDuration(fefoDurs)

		// 控制器收敛点：把实测（均值）喂给**真实**控制器。FEFO 封顶 8000 ⇒
		// 快且满批也只停在 8000；余额车道能一路涨到 64000。
		balCtl := newBatchController()
		fefoCtl := newFefoBatchController()
		balCtl.observe(balMean, nil, true)
		fefoCtl.observe(fefoMean, nil, true)

		t.Logf("C-2 rows=%d repeats=%d | balance: %s mean (runs %s, %.2f µs/行) → ctl=%d (cap %d) | "+
			"fefo: %s mean (runs %s, %.2f µs/行) → ctl=%d (cap %d) | fefo/balance = %.2fx",
			n, repeats,
			formatMS(balMean), formatDurations(balDurs), float64(balMean.Microseconds())/float64(n),
			balCtl.limit(), balCtl.max,
			formatMS(fefoMean), formatDurations(fefoDurs), float64(fefoMean.Microseconds())/float64(n),
			fefoCtl.limit(), fefoCtl.max,
			float64(fefoMean)/float64(balMean))

		// 预算断言（spec §4.4 的 8000 依据）：**封顶值本身**（8000 行）的单批必须留在
		// 别的结算事务的 lock_timeout=5s 以内。
		//
		// 只对 n == fefoMaxBatchLimit 断言：更小的批次必然更快（断言其上限没有信息
		// 量），而 64000 是**故意允许**超出 5s 的实验点——它的结论就是「64000 不可
		// 用」，断言它反而与本切片的结论相反。64000 的实测值由 t.Logf 输出并写进报告。
		if n == int(fefoMaxBatchLimit) {
			require.Less(t, fefoMean, 5*time.Second,
				"FEFO 单批 %d 行必须 < lock_timeout=5s（否则 8000 的车道上限失去依据）", n)
		}
	}
}

// meanDuration 时长均值。
func meanDuration(ds []time.Duration) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	var sum time.Duration
	for _, d := range ds {
		sum += d
	}
	return sum / time.Duration(len(ds))
}

// formatMS 时长 → 「123.4 ms」。
func formatMS(d time.Duration) string {
	return fmt.Sprintf("%.1f ms", float64(d.Microseconds())/1000)
}

// formatDurations 逐轮时长 → 「[123.4 ms, 130.0 ms]」。
func formatDurations(ds []time.Duration) string {
	parts := make([]string, 0, len(ds))
	for _, d := range ds {
		parts = append(parts, formatMS(d))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// —— A 评审的规模 UNVERIFIED 项：可复跑的 365 天规模用例 ——
//
// 评审指出「20k 订阅 / 200k 周期 / 100k 订单 / 365 天 ≈ 162 ms」原先只在实现报告里
// 出现过一次（一次性脚本 + 临时库，复跑不了 ⇒ UNVERIFIED）。本用例把那套夹具搬进
// `//go:build perf` 门，任何人都能复跑并对账。
//
// 造数走四张表的 `INSERT … SELECT … generate_series` 单语句（逐行 CreateUser 会慢到
// 无法接受）；时间锚点是**固定值**（`subReportScaleAnchor`），窗口与周期都相对它算，
// 因此不依赖墙钟、不依赖分区日期。

const (
	// subReportScalePlans 套餐数（20 个，用于 plan_distribution 的分组基数）。
	subReportScalePlans = 20
	// subReportScaleSubs 订阅数（每订阅一个用户：`subscriptions_one_active_user`）。
	subReportScaleSubs = 20_000
	// subReportScaleCyclesPer 每订阅周期行数（10 ⇒ 20 万周期行）。
	subReportScaleCyclesPer = 10
	// subReportScaleOrders 订阅订单行数（10 万）。
	subReportScaleOrders = 100_000
	// subReportScaleDays 报表窗口天数（= 运行时上限的最大档）。
	subReportScaleDays = 365
	// subReportScaleBudget 规模用例的耗时上界（spec §11 的「>2s 停手」线）。
	subReportScaleBudget = 2 * time.Second
)

// subReportScaleAnchor 规模夹具的时间锚点（窗口右端 = 它本身）。
var subReportScaleAnchor = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// subReportScaleUnit 夹具金额（内部单位 = 1e-9 USD）：$1。
const subReportScaleUnit int64 = 1_000_000_000

// seedSubscriptionReportScale 造规模夹具（四张表各一条 `INSERT … SELECT`）。
//
// 显式 id 是安全的：clone 库是空库（模板只建 schema + 价格种子，没有订阅数据），
// 四张表的 id 都是 `GENERATED BY DEFAULT AS IDENTITY` ⇒ 允许显式值。夹具内部的
// 排序/关联全部按这些确定 id 做，不依赖 sequence。
func seedSubscriptionReportScale(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	anchor := subReportScaleAnchor
	price := subReportScaleUnit

	// ① 套餐（id 1..20）。
	_, err := pool.Exec(ctx, `
		INSERT INTO public.subscription_plans (id, name, period_kind, period_count, price, allowance, enabled)
		SELECT g, 'perf-plan-' || g, 'months', 1, $1::bigint, $1::bigint, true
		  FROM generate_series(1, $2::int) AS g`, price, subReportScalePlans)
	require.NoError(t, err)

	// ② 用户（id 1..20k；email 唯一）。
	_, err = pool.Exec(ctx, `
		INSERT INTO public.users (id, email, password_hash, role, status, created_at, updated_at)
		SELECT g, 'perf-scale-' || g || '@example.com', 'x', 'user', 'active', $1::timestamptz, $1::timestamptz
		  FROM generate_series(1, $2::int) AS g`, anchor, subReportScaleSubs)
	require.NoError(t, err)

	// ③ 订阅（id = user_id = 1..20k；20 个套餐轮转；全部 active ⇒ MRR 段全量 20k 行）。
	//    `period_end` 落在窗口右端附近（MRR 的 LATERAL 取未收口周期价）。
	_, err = pool.Exec(ctx, `
		INSERT INTO public.subscriptions
			(id, user_id, plan_id, period_kind, period_count, price, allowance, status, source,
			 started_at, period_start, period_end, anchor_day, auto_renew, created_at, updated_at)
		SELECT g, g, 1 + ((g - 1) % $3::int), 'months', 1, $1::bigint, $1::bigint, 'active', 'admin',
		       $2::timestamptz - interval '300 days',
		       $2::timestamptz - interval '300 days',
		       $2::timestamptz + interval '60 days',
		       1, false, $2::timestamptz, $2::timestamptz
		  FROM generate_series(1, $4::int) AS g`,
		price, anchor, subReportScalePlans, subReportScaleSubs)
	require.NoError(t, err)

	// ④ 周期行（每订阅 10 行 ⇒ 20 万）：9 行已收口（expire + unused 快照），最后
	//    一行未收口（`settled_at IS NULL` ⇒ MRR 取它的价、使用率不计入）。
	//    `period_end` 依次落在窗口内（最早 anchor−329d，最晚 anchor−5d）。
	_, err = pool.Exec(ctx, `
		INSERT INTO public.subscription_cycles
			(subscription_id, cycle_index, segment, plan_id, period_kind, period_count, price,
			 allowance, period_start, period_end, granted_amount, proration_bp, charged_amount,
			 credit_discount, unused_amount, settled_at, close_reason, issued_at)
		SELECT s.id, k, 0, s.plan_id, 'months', 1, s.price, s.allowance,
		       $1::timestamptz - make_interval(days => $2::int - k * 36),
		       $1::timestamptz - make_interval(days => $2::int - k * 36 - 36),
		       $3::bigint, 10000, $3::bigint, 0,
		       CASE WHEN k = $4::int - 1 THEN 0::bigint ELSE $3::bigint / 5 END,
		       CASE WHEN k = $4::int - 1 THEN NULL ELSE $1::timestamptz - interval '1 day' END,
		       CASE WHEN k = $4::int - 1 THEN NULL ELSE 'expire' END,
		       $1::timestamptz
		  FROM public.subscriptions s
		 CROSS JOIN generate_series(0, $4::int - 1) AS k`,
		anchor, subReportScaleDays, price, subReportScaleCyclesPer)
	require.NoError(t, err)

	// ⑤ 订单（10 万张 paid 订阅单，`created_at` 铺满 365 天 ⇒ 现金流 365 个日桶）。
	//    日偏移取 `g % 365 + 1`：窗口是半开 `[from, to)`，落在 `to` 当天的单不计入，
	//    夹具必须全部落在 `[from, to)` 内（否则计数断言与计时不在同一数据量上）。
	_, err = pool.Exec(ctx, `
		INSERT INTO public.orders
			(out_trade_no, user_id, provider, account_key, status, credit_milli, pay_minor,
			 currency, rate_micro, pay_type, created_at, paid_at, expires_at, kind, subscription_id)
		SELECT 'perf-scale-' || g, 1 + ((g - 1) % $2::int), 'epay', 'acc', 'paid',
		       $3::bigint, 1, 'CNY', 1000000, 'alipay',
		       $1::timestamptz - make_interval(days => (g % $4::int) + 1),
		       $1::timestamptz - make_interval(days => (g % $4::int) + 1),
		       $1::timestamptz + interval '1 day', 'subscription',
		       1 + ((g - 1) % $2::int)
		  FROM generate_series(1, $5::int) AS g`,
		anchor, subReportScaleSubs, price, subReportScaleDays, subReportScaleOrders)
	require.NoError(t, err)

	// 统计信息：刚造完的表没有 autovacuum 统计，不 ANALYZE 计时的是"错误计划"。
	_, err = pool.Exec(ctx, `ANALYZE public.users, public.subscription_plans,
		public.subscriptions, public.subscription_cycles, public.orders`)
	require.NoError(t, err)
}

// TestSubscriptionReportScalePerf 365 天规模下的报表读面耗时（A 评审的 UNVERIFIED 项）：
// 20k 订阅 / 200k 周期行 / 100k 订单 / 20 套餐，一次 `SubscriptionReportFacts`（七条
// 只读语句）必须留在 spec §11 的 2s 停手线内；实测值由 `t.Logf` 记录以便对账。
//
// 跑法：`go test -tags perf ./internal/billing -run TestSubscriptionReportScalePerf -count=1 -v`
func TestSubscriptionReportScalePerf(t *testing.T) {
	ctx := context.Background()
	repos, pool := newFefoPerfRepos(t)
	seedSubscriptionReportScale(t, pool)

	from := subReportScaleAnchor.AddDate(0, 0, -subReportScaleDays)
	start := time.Now()
	facts, err := repos.SubscriptionReportFacts(ctx, from, subReportScaleAnchor)
	elapsed := time.Since(start)
	require.NoError(t, err, "七条语句各自有查询级 deadline（5s）：超时即失败，不静默半份报表")

	// 夹具必须真的进了窗口——否则计时不在同一数据量上（空表跑得快毫无意义）。
	var cycles, orders int64
	for _, row := range facts.PlanDistribution {
		cycles += row.Cycles
	}
	for _, day := range facts.CashFlow {
		orders += day.Amount / subReportScaleUnit
	}
	require.Equal(t, int64(subReportScaleSubs*subReportScaleCyclesPer), cycles,
		"窗口内周期行数 = 20 万（套餐分布段）")
	require.Equal(t, int64(subReportScaleOrders), orders,
		"窗口内 paid 订阅单数 = 10 万（现金流段）")
	require.NotEmpty(t, facts.MRR, "MRR 段必须扫到全部在期订阅")
	require.Greater(t, facts.OpeningBase, int64(0), "期初分母段必须扫到周期窗口")

	t.Logf("A15 规模实测：subs=%d cycles=%d orders=%d window=%dd | 七条只读语句合计 %s（预算 %s）",
		subReportScaleSubs, cycles, orders, subReportScaleDays, formatMS(elapsed), formatMS(subReportScaleBudget))

	require.Less(t, elapsed, subReportScaleBudget,
		"365 天窗口（20k 订阅/200k 周期/100k 订单）必须 < 2s——超了就触发 spec §11 的停手条件"+
			"（加索引需要新的迁移切片，不是本切片能顺手做的）")
}
