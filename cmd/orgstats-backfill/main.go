// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// orgstats-backfill 是一次性运维回填工具（spec org-admin-completeness S4）：把
// `usage_logs` 已落库的明细**重新聚合**进三张统计桶（`usage_stats` /
// `usage_entity_stats` / `usage_org_group_hourly`），让组织统计在看板上立即可见。
//
// # 为什么需要它（而不是让 worker 自己回算）
//
// stats-agg worker 是**前向**的：watermark 初始化 = `now − lag`
// （internal/usage/stats_agg.go），**清空 watermark 不会触发历史回算**（K18：
// 产品路径不回填）。所以「已上线但没有组织付款流量」的库，组织报表恒为空——
// 那是数据面的必然，不是 bug。本工具是**显式的运维动作**，不是产品路径：
// 产品语义仍然不回填（K18 不变），接线也不进 server/worker。
//
// # 行为（与 stats-agg 同一条正确性骨架）
//
//   - 窗口：`[from, to)` 按**小时**推进（与 worker 的 `trunc_hour` 边界同源，
//     `usage_org_group_hourly` 本身就是小时桶）；`to` 取当前整点 ⇒ 只写完整小时，
//     不制造部分桶；
//   - 每窗口 `LoadAggRange(w, w+1h)` + `AggregateRange(w, w+1h, 当前 watermark, …)`：
//     **watermark 不变**（`wmTo` 传读到的值）——本工具只做「删除 + 重写这一小时」，
//     不推进水位；worker 之后仍从它自己的位置继续追赶（重叠窗口的 DELETE+INSERT
//     覆盖语义保证两边都幂等）；
//   - 幂等：重跑同一窗口结果不变（`AggregateRange` 是 DELETE [w,w+1h) + INSERT 全量
//     覆盖 + 单事务，崩溃整体回滚 ⇒ 不双计）。
//
// # 两道安全前提（不靠运维记性）
//
// 顺序是**先持锁 → 再预建分区 → 再逐窗口写**（spec §6 S4，P6 修正）：
//
// ① **与 worker 互斥**：持 `StatRepo.AcquireStatsAggLock`（同一个
// `pg_try_advisory_lock` 会话级锁，worker 在 stats_agg.go 也持它）。拿不到 =
// stats-agg 正在跑 ⇒ 直接退出（退出码非零），不做「等一下再试」——
// 半个窗口被两边交替覆盖的诊断成本远高于重跑一次工具。**拿不到锁 ⇒ 什么都没写**：
// 连分区都不建（见 ② 的说明）。
//
// ② **分区必须预先存在**：bootstrap/retention 只建当日+次日分区
// （internal/repository/partition.go 的 EnsureAllTablePartitions），历史日分区不存在
// ⇒ 回填 INSERT 直接撞 23514（no partition of relation found）。本工具在**写之前**
// 对三张桶表调既有导出面 `Ensure*Partitions(ctx, from, to)` 预建（DDL 写；只调用，
// 不改那些生产件）。
//
// 为什么锁必须在前：`CREATE TABLE … PARTITION OF` 要拿父表的 ACCESS EXCLUSIVE，
// 与正在跑的 `AggregateRange` 事务（同一批桶表的 DML）互相阻塞；放在拿锁之前既会
// 卡住 worker，也会让「拿不到锁 ⇒ 什么都没写」这句承诺变成假话（分区 DDL 已经落地）。
//
// # 零 watermark 的库不能直接传 zero
//
// `LoadStatsAggWatermark` 无行时返回 zero，而 `AggregateRange` 无条件
// `UPSERT watermark = wmTo` ⇒ 直接回填会把水位写成零值，撞根 AGENTS 的数据不变量
// 「新鲜库 watermark 初始 = now − lag 而非 epoch」（那等于宣布「水停在 1970」，
// 下一轮 worker 会试图扫全史，被 1h/周期上限拖成长期高负载）。所以 zero 时先
// `InitStatsAggWatermark(now − lag)` 再回填（spec §6 S4 / A9）。
//
// 用法：
//
//	c3api-orgstats-backfill -config config.toml -dry-run        # 先看计划（不写库）
//	c3api-orgstats-backfill -config config.toml -days 30        # 真跑
//
// 建议配合 `usage.stats_agg_interval=0`（停 worker）在低峰执行；但那只是说明性
// 前提，真正的互斥由上面 ② 的 advisory lock 保证。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/is7qin/c3api/internal/config"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/pkg/logx"
)

// 退出码（运维脚本可据此分支；0 = 成功或干跑成功）。
const (
	// exitUsageError 参数/配置/连接/回填失败。
	exitUsageError = 1
	// exitStatsAggBusy stats-agg worker（或其他实例）持有聚合锁 ⇒ 什么都没写
	// （不建分区、不写桶、不动水位：抢锁是回填的第一步）。
	exitStatsAggBusy = 2
)

// backfillWatermarkLag 零水位初始化用的滞后：`now − lag`。
//
// 与 `internal/usage.defaultStatsAggLag`（5s）**同值同义**——那里是未导出的包级
// 变量，且 internal/usage 不在本单允许改动的路径里，故此处是本工具自己的常量而
// 不是引用。它只影响「全新库第一次初始化 watermark 落在哪」（worker 首轮也会做同一
// 件事，两处结果一致才是重点）；滞后 ≥ usage_logs/err_logs flush 节奏（各 500ms）
// 的 2 倍 + 滞留余量，防「初始化瞬间还在队列里的行」永远落在水位之下。
const backfillWatermarkLag = 5 * time.Second

// logTime 时间字段（logx 目前没有 Time 构造器；`Any` 对 time.Time 走 zap.Time，
// 输出与其他时间字段同形）。单点收敛，logx 将来加 Time 只改这里。
func logTime(k string, t time.Time) logx.Field { return logx.Any(k, t) }

// toolLogLevel 工具自己的日志级别：**至少 info**（输出目标仍尊重配置）。
//
// 为什么不能直接沿用 `cfg.Log.Level`：部署默认就是 `warn`（config.defaults），而本
// 工具的每窗口一行（from/to/三桶行数/耗时）与收尾汇总就是它的**唯一**观测面
// （spec §8）。沿用 warn ⇒ 工具"零输出"地把 720 个窗口跑完：运维既看不出它做了什么、
// 也看不出跑了多久，只能靠猜。级别只抬不降：部署配了 debug 就照旧给 debug 细节。
func toolLogLevel(cfgLevel string) string {
	switch cfgLevel {
	case "debug", "info":
		return cfgLevel
	default:
		return "info"
	}
}

func main() {
	cfgPath := flag.String("config", "config.toml", "path to TOML config")
	days := flag.Int("days", 30,
		"回填最近天数（钳制到 min(usage.log_retention_days, usage.stats_retention_days)）")
	dryRun := flag.Bool("dry-run", false, "只打印计划窗口 / 分区预建清单 / 总量估算，不写库")
	flag.Parse()

	os.Exit(run(*cfgPath, *days, *dryRun))
}

// run 工具主体（返回值 = 进程退出码；便于自测与 main 之外的调用点复用）。
func run(cfgPath string, days int, dryRun bool) int {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orgstats-backfill: config: %v (path: %s)\n", err, cfgPath)
		return exitUsageError
	}
	log, err := logx.New(toolLogLevel(cfg.Log.Level), cfg.Log.Output)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orgstats-backfill: logger: %v\n", err)
		return exitUsageError
	}

	plan, err := buildPlan(cfg, days, time.Now())
	if err != nil {
		log.Error("orgstats-backfill: plan", logx.Error(err))
		return exitUsageError
	}

	// 干跑：只打印计划（窗口 / 分区预建清单 / 总量估算），不连库写任何东西。
	// 估算需要读 pg_class（便宜、无副作用），所以干跑也要连库——但只读。
	if dryRun {
		if err := dryRunReport(cfg, log, plan); err != nil {
			log.Error("orgstats-backfill: dry-run", logx.Error(err))
			return exitUsageError
		}
		return 0
	}

	ctx := context.Background()
	pool, err := repository.OpenPG(ctx, cfg.DB.DSN, int32(cfg.DB.MaxConns))
	if err != nil {
		log.Error("orgstats-backfill: open postgres", logx.Error(err))
		return exitUsageError
	}
	defer pool.Close()

	repos, err := openRepository(ctx, pool)
	if err != nil {
		log.Error("orgstats-backfill: repository", logx.Error(err))
		return exitUsageError
	}
	return runBackfill(ctx, repos, plan, log)
}

// runBackfill 回填主体（注入已接线的仓库 ⇒ 真库用例可以直接驱动它，不必经
// `-config` 文件与 os.Exit）。步骤顺序是**必须**的：
//
//	① 抢聚合锁 → ② 分区预建 → ③ watermark 读取/初始化 → ④ 逐小时窗口覆盖写
//
// 为什么锁在最前（P6 修正）：
//   - `Ensure*Partitions` 的 `CREATE TABLE … PARTITION OF` 要拿父表 ACCESS EXCLUSIVE，
//     在锁之外执行会与在跑的 worker `AggregateRange` 事务互相阻塞；
//   - 「拿不到锁 ⇒ 什么都没写」必须为真——分区 DDL 也是写，不能已经落地。
//
// 反过来（先写后建分区）会撞 23514；不抢锁就会与 worker 交替覆盖同一小时。
func runBackfill(ctx context.Context, repos *repository.Repository, plan backfillPlan, log *logx.Logger) int {
	// ① 与 stats-agg 互斥：拿不到锁就是有人在聚合 ⇒ 退出。必须在**任何写之前**：
	// 分区预建也是写（PARTITION OF 要父表 ACCESS EXCLUSIVE，会与在跑的
	// AggregateRange 互相阻塞），不能让「拿不到锁 ⇒ 什么都没写」落空。
	release, ok, err := repos.Stats.AcquireStatsAggLock(ctx)
	if err != nil {
		log.Error("orgstats-backfill: advisory lock", logx.Error(err))
		return exitUsageError
	}
	if !ok {
		log.Error("orgstats-backfill: stats-agg is running (advisory lock busy); " +
			"停掉 worker（usage.stats_agg_interval=0）或等它空闲后重跑")
		return exitStatsAggBusy
	}
	defer release() // 专用连接持有到进程结束（池连接复用即丢锁）

	// ② 分区预建（写之前必须做：历史日分区不在 bootstrap 的窗口里）。
	// 只调用既有导出面（spec §5 规则②）；三张桶表的 DDL 独占在 partition.go。
	for _, step := range []struct {
		table  string
		ensure func(context.Context, time.Time, time.Time) error
	}{
		{"usage_stats", repos.Partitions.EnsureUsageStatsPartitions},
		{"usage_entity_stats", repos.Partitions.EnsureUsageEntityStatsPartitions},
		{"usage_org_group_hourly", repos.Partitions.EnsureUsageOrgGroupPartitions},
	} {
		if err := step.ensure(ctx, plan.From, plan.To); err != nil {
			log.Error("orgstats-backfill: ensure partitions",
				logx.String("table", step.table), logx.Error(err))
			return exitUsageError
		}
		log.Info("orgstats-backfill: partitions ensured",
			logx.String("table", step.table),
			logTime("from", plan.From), logTime("to", plan.To))
	}

	// ③ watermark：**只读不改**。zero ⇒ 先按 now−lag 初始化（不许把水位写成零值）。
	wm, err := repos.Stats.LoadStatsAggWatermark(ctx)
	if err != nil {
		log.Error("orgstats-backfill: load watermark", logx.Error(err))
		return exitUsageError
	}
	if wm.IsZero() {
		init := plan.Start.Add(-backfillWatermarkLag)
		if err := repos.Stats.InitStatsAggWatermark(ctx, init); err != nil {
			log.Error("orgstats-backfill: init watermark", logx.Error(err))
			return exitUsageError
		}
		if wm, err = repos.Stats.LoadStatsAggWatermark(ctx); err != nil {
			log.Error("orgstats-backfill: reload watermark", logx.Error(err))
			return exitUsageError
		}
		if wm.IsZero() {
			log.Error("orgstats-backfill: watermark still missing after init (stats_agg_watermark empty)")
			return exitUsageError
		}
		log.Info("orgstats-backfill: watermark initialized", logTime("watermark", wm),
			logx.Duration("lag", backfillWatermarkLag))
	}
	log.Info("orgstats-backfill: watermark pinned (unchanged by backfill)", logTime("watermark", wm))
	log.Info("orgstats-backfill: backfill start", logTime("from", plan.From),
		logTime("to", plan.To), logx.Int("windows", plan.Windows()),
		logx.Int("days", plan.Days))

	// ④ 逐小时窗口回填：每窗口一次读 + 一次单事务覆盖写。
	started := time.Now()
	var movedBuckets, movedRows int64
	for w := plan.From; w.Before(plan.To); w = w.Add(time.Hour) {
		windowEnd := w.Add(time.Hour)
		t0 := time.Now()
		cube, entity, orgGroup, detailRows, err := repos.Stats.LoadAggRange(ctx, w, windowEnd)
		if err != nil {
			log.Error("orgstats-backfill: load agg range",
				logTime("from", w), logTime("to", windowEnd), logx.Error(err))
			return exitUsageError
		}
		// wmTo = 读到的 watermark（**不是** windowEnd）：本工具不推进水位。
		if err := repos.Stats.AggregateRange(ctx, w, windowEnd, wm, cube, entity, orgGroup); err != nil {
			log.Error("orgstats-backfill: aggregate range",
				logTime("from", w), logTime("to", windowEnd), logx.Error(err))
			return exitUsageError
		}
		buckets := int64(len(cube) + len(entity) + len(orgGroup))
		movedBuckets += buckets
		movedRows += detailRows
		log.Info("orgstats-backfill: window written",
			logTime("from", w), logTime("to", windowEnd),
			logx.Int64("cube_buckets", int64(len(cube))),
			logx.Int64("entity_buckets", int64(len(entity))),
			logx.Int64("org_group_buckets", int64(len(orgGroup))),
			logx.Int64("detail_rows", detailRows),
			logx.Int64("wall_ms", time.Since(t0).Milliseconds()))
	}

	log.Info("orgstats-backfill: done",
		logTime("from", plan.From), logTime("to", plan.To),
		logx.Int("windows", plan.Windows()),
		logx.Int64("buckets", movedBuckets),
		logx.Int64("detail_rows", movedRows),
		logx.Int64("wall_ms", time.Since(started).Milliseconds()),
		logTime("watermark", wm))
	return 0
}

// openRepository 构造仓库（与组合根同一条路径：pgxpool → stdlib → entsql →
// repository.NewWithoutMigrate）。**不建表**：schema 的唯一通道是 `-migrate up`，
// 本工具只写桶数据行。
func openRepository(ctx context.Context, pool *pgxpool.Pool) (*repository.Repository, error) {
	db := stdlib.OpenDBFromPool(pool)
	drv := entsql.OpenDB(dialect.Postgres, db)
	return repository.NewWithoutMigrate(ctx, drv, pool)
}

// backfillPlan 回填窗口计划（纯计算，不碰 DB ⇒ 可单测）。
type backfillPlan struct {
	// From / To 窗口总区间 [From, To)，小时对齐。
	From time.Time
	To   time.Time
	// Days 实际回填天数（**钳制后**；与请求值不同说明被保留期压住了）。
	Days int
	// Start 是"现在"（水位初始化的基准：Start − lag）。测试注入固定时钟。
	Start time.Time
}

// Windows 窗口数（每小时一个）。
func (p backfillPlan) Windows() int {
	if !p.To.After(p.From) {
		return 0
	}
	return int(p.To.Sub(p.From) / time.Hour)
}

// buildPlan 计算窗口区间（org-admin-completeness S4）。
//
// 钳制链：`-days` → min(usage.log_retention_days, usage.stats_retention_days) → ≥1。
// 两个保留期都可能配成 0（= 不删除，见 config 的惯例），此时**不参与钳制**
// （0 不是"回填 0 天"）。`usage_logs` 是被聚合的源表，它的保留期是硬上界：分区已被
// retention DROP 的日期回填出来只会是空桶（更糟：分区不存在 ⇒ 预建 DDL 反而把
// 已删的历史分区重新建出来，白占空间）。
//
// `To` 取**当前整点**（不写部分小时桶）；`From` = `To − days`（小时对齐）。
func buildPlan(cfg *config.Config, days int, now time.Time) (backfillPlan, error) {
	if days <= 0 {
		return backfillPlan{}, fmt.Errorf("days must be > 0 (got %d)", days)
	}
	limit := days
	for _, r := range []int{cfg.Usage.LogRetentionDays, cfg.Usage.StatsRetentionDays} {
		if r > 0 && r < limit {
			limit = r
		}
	}
	if limit < 1 {
		limit = 1
	}
	to := now.UTC().Truncate(time.Hour)
	from := to.AddDate(0, 0, -limit)
	return backfillPlan{From: from, To: to, Days: limit, Start: now.UTC()}, nil
}

// dryRunReport 干跑报告：计划窗口 + 分区预建清单 + 总量估算（**不写库**）。
func dryRunReport(cfg *config.Config, log *logx.Logger, plan backfillPlan) error {
	log.Info("orgstats-backfill: dry-run (nothing will be written)",
		logTime("from", plan.From), logTime("to", plan.To),
		logx.Int("days", plan.Days), logx.Int("windows", plan.Windows()),
		logx.String("window", "1h（与 stats-agg 的 trunc_hour 边界同源）"))

	// 分区预建清单：三张桶表的日分区会被建到 [from, to] 的逐步日界（幂等）。
	// 这里只报**日期区间**而不核算分区名——命名规则的唯一事实源在
	// internal/repository/partition.go（tablePartitionName），工具不复述它。
	dayFrom := plan.From.UTC().Truncate(24 * time.Hour)
	dayTo := plan.To.UTC().Truncate(24 * time.Hour)
	for _, table := range []string{"usage_stats", "usage_entity_stats", "usage_org_group_hourly"} {
		log.Info("orgstats-backfill: partition pre-build", logx.String("table", table),
			logTime("day_from", dayFrom), logTime("day_to", dayTo),
			logx.Int("partitions", int(dayTo.Sub(dayFrom)/(24*time.Hour))+1))
	}

	// 总量估算：读 pg_class 的 reltuples（ANALYZE/autovacuum 维护的估算值），
	// **不做 COUNT(*)** —— 干跑的意义是先看便宜的计划，30 天窗口的 count 在亿级行库
	// 上是分钟级顺序扫，比真跑一个窗口还贵。
	ctx := context.Background()
	pool, err := repository.OpenPG(ctx, cfg.DB.DSN, int32(cfg.DB.MaxConns))
	if err != nil {
		return fmt.Errorf("open postgres: %w", err)
	}
	defer pool.Close()
	estimate, err := estimateUsageRows(ctx, pool, plan)
	if err != nil {
		return fmt.Errorf("estimate usage_logs rows: %w", err)
	}
	log.Info("orgstats-backfill: dry-run summary",
		logx.Int("windows", plan.Windows()),
		logx.Int64("usage_logs_rows_estimate", estimate),
		logx.String("note", "回填期间建议 usage.stats_agg_interval=0；互斥由 advisory lock 保证"))
	return nil
}

// estimateUsageRows 估算 [From, To) 的 usage_logs 行数（reltuples 求和，**不扫行**）。
//
// 判据：`usage_logs_YYYYMMDD` 形态的分区（日分区命名见 partition.go 的
// tablePartitionName），按名字里的日期串落在窗口内求和。命名若变化，这里退化成
// 「估算 0」——只影响干跑的数字，不影响回填正确性（真跑按小时窗口实扫，不依赖估算）。
func estimateUsageRows(ctx context.Context, pool *pgxpool.Pool, plan backfillPlan) (int64, error) {
	const q = `SELECT COALESCE(SUM(c.reltuples), 0)::bigint
	  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	 WHERE n.nspname = 'public'
	   AND c.relname ~ '^usage_logs_[0-9]{8}$'
	   AND substring(c.relname from 12 for 8) BETWEEN $1 AND $2`
	var out int64
	err := pool.QueryRow(ctx, q,
		plan.From.UTC().Format("20060102"),
		plan.To.UTC().Add(-time.Second).Format("20060102")).Scan(&out)
	if err != nil {
		return 0, err
	}
	if out < 0 { // reltuples = -1（从未 ANALYZE 的表）会污染求和
		return 0, nil
	}
	return out, nil
}
