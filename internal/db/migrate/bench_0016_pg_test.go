// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

//go:build pgbench

// 0016 的**耗时**证据（不是正确性证据——正确性在 money_unit_scale_pg_test.go）。
//
// 为什么要有这条用例：0016 是单事务、纯数据的全表 `UPDATE`（每个金额列 ×10000），
// 它的成本由**行数**决定，而这个成本直接决定了两个外部上限能不能容下它：
//
//	Helm Job 的 `migrations.job.activeDeadlineSeconds`（deploy/helm/values.yaml）
//	CLI 的 `migrateTimeout`（cmd/server/migrate_cli.go）
//
// 两个数都必须**大于实测耗时**，否则 k8s/二进制会在迁移中途把它砍掉（事务回滚、
// 副本仍是 0 = 升级失败 + 服务不可用）。所以「实测」必须是可复跑的东西，不能只是
// 报告里的一句话。
//
// 默认不跑（`//go:build pgbench`；耗时 ~10 分钟、要占 1e6 行 → 需要真 PG）。PG 测试
// DSN 走 pgtest（`Clone` 建库 + 建库模板已有 0015/0016 两个方向所需的全部结构），
// **本文件不读也拼写环境变量名**（`TestPGTestsReadDSNOnlyThroughPgtest` 禁止 `*_test.go`
// 出现它，注释也算）——导出方式见 `internal/testsupport/pgtest/AGENTS.md` 的「正确用法」，
// 带 DSN 前缀的完整命令抄在 `internal/db/migrate/AGENTS.md` 的「验证」节：
//
//	go test -tags pgbench -run TestBenchRun0016MillionRowsPG -timeout 40m -v ./internal/db/migrate
//
// 输出一行机读结果（`BENCH0016 …`）：`wall` 是整条 `Up(Target:16)` 的墙钟，
// `ledger_execution_ms` 是迁移账本里记的执行毫秒（两者应接近），
// `max_cost_after` 是缩放后的 `max(usage_logs.cost)`——种子里最大成本 99999（旧单位
// $0.99999）⇒ 缩放后必须是 999990000，否则「耗时对但缩放错」也会被这一行暴露。
//
// 判据口径：本用例**只**验「耗时被记录 + 缩放生效」，不做时间断言（机器快慢差 2×），
// 上限的合理性由 cmd/server 的 `TestDeployMigrateJobAndProbes`（CLI ≥ Job ceiling）
// 与 scripts/verify-helm-render.sh 的契约 l)（Job ceiling ≥ 3600s）钉住。
package migrate_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/db/migrate"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
	_ "github.com/is7qin/c3api/internal/testsupport/pgtest/pgrepo"
)

// bench0016Rows 是种进行数：1e6 ≈ 一个月量级的 `usage_logs`（~33k 请求/天）。
const bench0016Rows = 1_000_000

func TestBenchRun0016MillionRowsPG(t *testing.T) {
	ctx := context.Background()
	dsn := pgtest.Clone(t)
	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, db.PingContext(ctx))

	// 回滚到 15（0015 形状），这样下面写进「旧单位」的数据才是 0016 的输入。
	rolled, err := migrate.Down(ctx, db, migrate.DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled.Rolled, 1)
	require.Equal(t, int64(16), rolled.Rolled[0].Version)

	// 种子：usage_logs 的 6 个价快照列全非 NULL（生产形状），金额列取 g%100000 的真实
	// 分布（含 0 值：`WHERE col <> 0` 的跳过分支要真的被走到）。request_id 唯一只为可读性。
	// 全表 UPDATE 的成本由**行数**决定、不被分区裁剪改变，所以全部落在今天这一个分区即可
	// （模板库的 bootstrap 只建了今明两个日分区；跨 30 天要有 30 个分区，那是 retention 的活）。
	seedStart := time.Now()
	_, err = db.ExecContext(ctx, `
		INSERT INTO public.usage_logs (
			request_id, model, format,
			input_tokens, output_tokens, total_tokens,
			price_input_millis, price_output_millis, price_cache_read_millis,
			price_cache_creation_millis, price_cache_creation_1h_millis, price_per_call_millis,
			cost, raw_cost, created_at)
		SELECT 'bench16-' || g,
		       'bench-model', 'chat', 10, 10, 20,
		       (g % 100000)::bigint, (g % 100000)::bigint, (g % 100000)::bigint,
		       (g % 100000)::bigint, (g % 100000)::bigint, (g % 100000)::bigint,
		       (g % 100000)::bigint, (g % 100000)::bigint,
		       now()
		  FROM generate_series(1, $1) AS g`, bench0016Rows)
	require.NoError(t, err, "种子插入失败（模板库必须已 bootstap 出日分区）")
	seedElapsed := time.Since(seedStart)
	t.Logf("SEED rows=%d elapsed=%s", bench0016Rows, seedElapsed.Round(time.Millisecond))

	// 关掉 usage_logs 各分区的 autovacuum：一次 1e6 行的 UPDATE 立刻产生 1e6 死元组，
	// autovacuum 会与迁移抢 I/O（实测能把 545 s 拖到 1105 s，且它的连接会让 pgtest 的
	// `DROP ... WITH (FORCE)` 撞 55006）。关掉后测的是迁移本身，不是 autovacuum 的调度。
	// 这是**测量夹具**的开关，不改任何被测语义；结束后恢复。
	var benchTables []string
	rows, err := db.QueryContext(ctx,
		`SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname = 'public' AND c.relkind = 'r' AND c.relname LIKE 'usage_logs\_%'`)
	require.NoError(t, err)
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		benchTables = append(benchTables, name)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	for _, name := range benchTables {
		_, err = db.ExecContext(ctx, `ALTER TABLE public."`+name+`" SET (autovacuum_enabled = false)`)
		require.NoError(t, err)
	}
	t.Logf("autovacuum off on %d usage_logs partitions", len(benchTables))

	// 真迁移：只升一步到 16（就是 Job 跑的那一步）。
	start := time.Now()
	up, err := migrate.Up(ctx, db, migrate.UpOptions{Target: 16})
	require.NoError(t, err, "0016 必须在 1e6 行上成功——否则 Job/CLI 的 ceiling 再大也没用")
	wall := time.Since(start)
	require.Len(t, up.Applied, 1)
	require.Equal(t, int64(16), up.Applied[0].Version)

	// 缩放必须真的发生了（耗时对但数据没缩放是更坏的失败）。
	var maxCost int64
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT max(cost) FROM public.usage_logs WHERE request_id LIKE 'bench16-%'`).Scan(&maxCost))
	require.Equal(t, int64(99999*10000), maxCost, "种子最大成本必须被 ×10000")

	for _, name := range benchTables {
		if _, err := db.ExecContext(ctx, `ALTER TABLE public."`+name+`" RESET (autovacuum_enabled)`); err != nil {
			t.Logf("restore autovacuum on %s: %v", name, err)
		}
	}

	fmt.Printf("BENCH0016 rows=%d wall=%s ledger_execution_ms=%d max_cost_after=%d\n",
		bench0016Rows, wall.Round(time.Millisecond), up.Applied[0].ExecutionMS, maxCost)
}
