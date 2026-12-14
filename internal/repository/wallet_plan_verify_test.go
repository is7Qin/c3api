// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

//go:build walletplan

// 钱包装载 / 结算取批的**计划实测脚本**（spec wallet-spendable-followups §4.3；
// 设计附录 C-1 / A11 / C-5）。不进 CI 默认门（`//go:build walletplan`）：跑法见
// internal/repository/AGENTS.md 的「钱包装载与授信谓词」节，结果落在该节的事实行
// 与评审报告里。
//
// 三段：
//   - C-1 两种行数分布（active_dominant / history_dominant）：结算两条用户车道
//     （balance / FEFO）的 `temp_balances` 子查询计划。**它们是 UPDATE CTE，只能
//     `EXPLAIN (FORMAT JSON)`（不 ANALYZE——ANALYZE 会真的扣余额/打 billed）**；
//     history_dominant 断言命中 0022 部分索引 tempbalance_active_grant 且不对
//     temp_balances 做 Seq Scan（历史非在用行占多数时全扫 = 每结算窗口全表）；
//     active_dominant 只记录（总行数 ≈ 在用行数 ⇒ 全扫亦 ∝ 在用，不断言索引）。
//   - A11 行接触 / buffer：只读的 loadWalletsSQL 走 `EXPLAIN (ANALYZE, BUFFERS,
//     FORMAT JSON)`（记录 Execution Time / Shared Hit Blocks / Shared Read Blocks /
//     Actual Rows）；结算车道只有非 ANALYZE 计划的 Plan Rows / Total Cost，buffer
//     对照用**只读镜像子查询**（`SELECT user_id FROM temp_balances WHERE ` +
//     activeGrantPredicate，明确省略了外层 `COALESCE(user_id,0) % $2 = $3` /
//     `NOT IN` 上下文，只作近似）。另在 history_dominant 跑一次**无索引对照**
//     （DROP INDEX → 同一条 EXPLAIN → 立即按 0022 的定义重建索引再进下一档）。
//   - C-5 档位（users ∈ {1k, 100k, 1M} × 在用授信 ∈ {1k, 100k}）：loadWalletsSQL 与
//     旧形态 `SELECT id, balance FROM users` 各跑 `EXPLAIN (ANALYZE, BUFFERS)`，
//     输出耗时/buffer/相对倍数。**预算 = 刷新周期 10s**：100k 档 >200ms（2% 窗口）
//     或 1M 档 >2s（20% 窗口）⇒ 停下报告（回 spec 裁决降级形态）；否则结论 =
//     **按设计关闭 C-5，不降级**（LoadWallets 保持单 SQL 两分量）。
//
// 建库：`pgtest.CloneEmpty` + 版本化迁移 `migrate.Up(AllowContract: true)` +
// `NewWithoutMigrate`（生产一致 schema，含 0022 的索引）。**不用 `g0InternalDB`**：
// 它走 ent 自动迁移，只建 0001 基线、没有 0022 的索引（history_dominant 的索引
// 断言会必红）。每个子测试各自一个隔离克隆库（pgtest 按子测试名分库、子测试结束
// 即 DROP），无跨档污染。
//
// 夹具：users / temp_balances 都用单条 `INSERT ... SELECT ... generate_series` 批量
// 造（不走逐行 roundtrip）；每档 `ANALYZE users, temp_balances`。夹具只写自己的
// 隔离库，不碰任何生产数据。

package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/db/migrate"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// walletActiveGrantIndexDDL 逐字照
// internal/db/migrate/migrations/0022_wallet_active_grant_index.up.sql 的 CREATE
// INDEX：无索引对照后立即重建**同定义**索引（schema 回到生产形状再进下一档）。
const walletActiveGrantIndexDDL = `CREATE INDEX IF NOT EXISTS tempbalance_active_grant ON public.temp_balances (user_id) INCLUDE (expires_at, amount) WHERE amount > 0`

// walletPlanNode 是 EXPLAIN (FORMAT JSON) / (ANALYZE, BUFFERS, FORMAT JSON) 的计划
// 节点（只取本脚本要断言/记录的字段）。
type walletPlanNode struct {
	NodeType         string            `json:"Node Type"`
	RelationName     string            `json:"Relation Name"`
	IndexName        string            `json:"Index Name"`
	PlanRows         float64           `json:"Plan Rows"`
	TotalCost        float64           `json:"Total Cost"`
	ActualRows       float64           `json:"Actual Rows"`
	SharedHitBlocks  float64           `json:"Shared Hit Blocks"`
	SharedReadBlocks float64           `json:"Shared Read Blocks"`
	Plans            []*walletPlanNode `json:"Plans"`
}

// walletPlanDoc 是 EXPLAIN JSON 的顶层元素（Plan + 计时）。
type walletPlanDoc struct {
	Plan          *walletPlanNode `json:"Plan"`
	PlanningTime  float64         `json:"Planning Time"`
	ExecutionTime float64         `json:"Execution Time"`
}

func walkWalletPlanNodes(n *walletPlanNode, visit func(*walletPlanNode)) {
	if n == nil {
		return
	}
	visit(n)
	for _, c := range n.Plans {
		walkWalletPlanNodes(c, visit)
	}
}

// walletPlanMeasure 一条只读语句的实测三元组（耗时 / 行接触 / buffer）。
type walletPlanMeasure struct {
	PlanningMS  float64
	ExecutionMS float64
	ActualRows  float64
	SharedHit   float64
	SharedRead  float64
}

// openWalletPlanDB 空库 + 版本化迁移（生产一致 schema：含 0022 的
// tempbalance_active_grant）+ 当日/明日分区（生产 `-migrate up` 的尾步）。照
// attempt_chain_pg_test.go 的 openAttemptChainDB；不用 g0InternalDB（ent 自动迁移
// 只建 0001 基线、没有 0022 的索引）。
func openWalletPlanDB(t *testing.T) (*Repository, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	dsn := pgtest.CloneEmpty(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	res, err := migrate.Up(ctx, db, migrate.UpOptions{AllowContract: true})
	require.NoError(t, err)
	require.NotZero(t, res.To, "空库必须真的应用了迁移")
	repos, err := NewWithoutMigrate(ctx, entsql.OpenDB(dialect.Postgres, db), pool)
	require.NoError(t, err)
	now := time.Now().UTC()
	require.NoError(t, repos.Partitions.EnsureAllTablePartitions(ctx, now, now.AddDate(0, 0, 1)))
	return repos, pool
}

// seedWalletPlanUsers 批量造 n 个用户（显式 id = 1..n，email 唯一；
// password_hash / created_at / updated_at 无默认值必须显式给）。单条
// INSERT ... SELECT，不走逐行 roundtrip。
func seedWalletPlanUsers(t *testing.T, ctx context.Context, pool *pgxpool.Pool, n int) {
	t.Helper()
	_, err := pool.Exec(ctx, `INSERT INTO users (id, email, password_hash, created_at, updated_at)
		SELECT g, 'walletplan-' || g || '@example.com', 'walletplan-hash', now(), now()
		FROM generate_series(1, $1::int) AS g`, n)
	require.NoError(t, err, "users 夹具（n=%d）", n)
}

// seedWalletPlanGrants 在 users 1..nUsers 上批量造 n 行 temp_balances。kind 决定行形状：
//   - active：amount=1000、expires_at=now()+24h（未过期正额 → 进 0022 索引、被谓词选中）；
//   - expired：amount=500、expires_at 已过期（**仍在 0022 索引里**——索引谓词只有
//     `amount > 0` ⇒ 过期正额行不提供选择性；被查询侧 expires_at 过滤掉）；
//   - non_positive：amount ∈ {0, -100}（不在索引里 ⇒ 选择性只来自它们）。
func seedWalletPlanGrants(t *testing.T, ctx context.Context, pool *pgxpool.Pool, nUsers, n int, kind string) {
	t.Helper()
	var sqlText string
	switch kind {
	case "active":
		sqlText = `INSERT INTO temp_balances (user_id, amount, expires_at, created_at)
			SELECT 1 + ((g - 1) % $2::int), 1000, now() + interval '24 hours', now()
			FROM generate_series(1, $1::int) AS g`
	case "expired":
		sqlText = `INSERT INTO temp_balances (user_id, amount, expires_at, created_at)
			SELECT 1 + ((g - 1) % $2::int), 500,
				now() - interval '1 hour' - (g * interval '1 second'), now()
			FROM generate_series(1, $1::int) AS g`
	case "non_positive":
		sqlText = `INSERT INTO temp_balances (user_id, amount, expires_at, created_at)
			SELECT 1 + ((g - 1) % $2::int), CASE WHEN g % 2 = 0 THEN 0 ELSE -100 END,
				now() + interval '24 hours', now()
			FROM generate_series(1, $1::int) AS g`
	default:
		t.Fatalf("unknown temp_balances fixture kind %q", kind)
	}
	_, err := pool.Exec(ctx, sqlText, n, nUsers)
	require.NoError(t, err, "%s 授信夹具（n=%d）", kind, n)
}

// explainWalletPlan 跑 `EXPLAIN (FORMAT JSON)`（**只计划、不执行**）。结算两条车道
// 是 UPDATE CTE——带 ANALYZE 会真的扣用户余额并把 usage_logs 标成 billed，所以本
// 脚本对它们**只**用这个函数。
func explainWalletPlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, sqlText string, args ...any) (walletPlanDoc, string) {
	t.Helper()
	var raw string
	require.NoError(t, pool.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+sqlText, args...).Scan(&raw))
	var docs []walletPlanDoc
	require.NoError(t, json.Unmarshal([]byte(raw), &docs))
	require.Len(t, docs, 1, "EXPLAIN JSON 必须是单元素数组")
	return docs[0], raw
}

// measureWalletPlan 跑只读语句的 `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON)`：返回
// 耗时 / 根节点行数 / 全树 buffer 合计（buffer 按节点求和，与
// attempt_chain_pg_test.go 同口径；JSON 里没有 `Buffers` 键，字段是
// `Shared Hit Blocks` / `Shared Read Blocks`）。
func measureWalletPlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, sqlText string, args ...any) (walletPlanMeasure, string) {
	t.Helper()
	var raw string
	require.NoError(t, pool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+sqlText, args...).Scan(&raw))
	var docs []walletPlanDoc
	require.NoError(t, json.Unmarshal([]byte(raw), &docs))
	require.Len(t, docs, 1)
	m := walletPlanMeasure{PlanningMS: docs[0].PlanningTime, ExecutionMS: docs[0].ExecutionTime}
	walkWalletPlanNodes(docs[0].Plan, func(n *walletPlanNode) {
		m.SharedHit += n.SharedHitBlocks
		m.SharedRead += n.SharedReadBlocks
	})
	if docs[0].Plan != nil {
		m.ActualRows = docs[0].Plan.ActualRows
	}
	return m, raw
}

// summarizeWalletPlan 把计划的访问节点压成一行（日志/报告用）：每个带 relation 的
// 节点 → `NodeType on Relation idx=Index(rows=PlanRows cost=TotalCost)`。
func summarizeWalletPlan(doc walletPlanDoc) string {
	var parts []string
	walkWalletPlanNodes(doc.Plan, func(n *walletPlanNode) {
		if n.RelationName == "" {
			return
		}
		part := fmt.Sprintf("%s on %s", n.NodeType, n.RelationName)
		if n.IndexName != "" {
			part += " idx=" + n.IndexName
		}
		parts = append(parts, fmt.Sprintf("%s(rows=%.0f cost=%.0f)", part, n.PlanRows, n.TotalCost))
	})
	return strings.Join(parts, "; ")
}

// walletPlanTempBalanceAccess 收集计划里对 temp_balances 的访问（node|index|rows），
// 并报告是否存在 `Seq Scan on temp_balances`。
func walletPlanTempBalanceAccess(doc walletPlanDoc) (access []string, seqScan bool) {
	walkWalletPlanNodes(doc.Plan, func(n *walletPlanNode) {
		if n.RelationName != "temp_balances" {
			return
		}
		if n.NodeType == "Seq Scan" {
			seqScan = true
		}
		access = append(access, fmt.Sprintf("%s|idx=%s|rows=%.0f|cost=%.0f",
			n.NodeType, n.IndexName, n.PlanRows, n.TotalCost))
	})
	return access, seqScan
}

// c1Fixture C-1 的两档行数分布（配比写死）：过期正额行**也在 0022 索引里**（索引
// 谓词只有 `amount > 0`）⇒ 它不提供选择性；选择性只来自 `amount <= 0` 的行。
// assertIndex：history_dominant 断言命中索引且不 Seq Scan；active_dominant 只记录
// （总行数 ≈ 在用行数 ⇒ 全扫亦 ∝ 在用行）。
type c1Fixture struct {
	name        string
	users       int
	active      int
	expired     int
	nonPositive int
	assertIndex bool
}

func TestWalletPlanVerify(t *testing.T) {
	t.Run("c1", func(t *testing.T) {
		fixtures := []c1Fixture{
			{name: "active_dominant", users: 20_000, active: 20_000, expired: 500, nonPositive: 500},
			{name: "history_dominant", users: 20_000, active: 20_000, expired: 1_000, nonPositive: 300_000, assertIndex: true},
		}
		for _, f := range fixtures {
			t.Run(f.name, func(t *testing.T) { verifyC1(t, f) })
		}
	})

	t.Run("c5", func(t *testing.T) {
		for _, users := range []int{1_000, 100_000, 1_000_000} {
			for _, grants := range []int{1_000, 100_000} {
				t.Run(fmt.Sprintf("users_%d_grants_%d", users, grants), func(t *testing.T) {
					verifyC5(t, users, grants)
				})
			}
		}
		t.Logf("C-5 判定：全部档位在预算内（100k 档 <200ms、1M 档 <2s）⇒ 按设计关闭 C-5，不降级（LoadWallets 保持单 SQL 两分量）")
	})
}

// verifyC1 C-1 的一档：建隔离库 → 灌夹具 → ANALYZE → 两条结算车道 EXPLAIN (FORMAT
// JSON) → A11 的 loadWalletsSQL / 只读镜像 (ANALYZE, BUFFERS) →（history_dominant）
// 无索引对照并立即重建索引。
func verifyC1(t *testing.T, f c1Fixture) {
	t.Helper()
	ctx := context.Background()
	repos, pool := openWalletPlanDB(t)
	seedWalletPlanUsers(t, ctx, pool, f.users)
	seedWalletPlanGrants(t, ctx, pool, f.users, f.active, "active")
	seedWalletPlanGrants(t, ctx, pool, f.users, f.expired, "expired")
	seedWalletPlanGrants(t, ctx, pool, f.users, f.nonPositive, "non_positive")
	_, err := pool.Exec(ctx, `ANALYZE users, temp_balances`)
	require.NoError(t, err)

	// 夹具自检：行数与生产 loader 的授信合计都得对上（否则后面的计划没有解释力）。
	var total, positive, counted int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM temp_balances`).Scan(&total))
	require.EqualValues(t, f.active+f.expired+f.nonPositive, total, "temp_balances 夹具行数")
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM temp_balances WHERE amount > 0`).Scan(&positive))
	require.EqualValues(t, f.active+f.expired, positive, "amount > 0 行数（0022 索引的扫描面）")
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM temp_balances WHERE `+activeGrantPredicate).Scan(&counted))
	require.EqualValues(t, f.active, counted, "谓词命中的行数（在用正额）")

	wallets, err := repos.LoadWallets(ctx)
	require.NoError(t, err)
	require.Len(t, wallets, f.users, "LoadWallets 必须覆盖 users 全表")
	var creditSum int64
	for _, w := range wallets {
		creditSum += w.Credit
	}
	require.Equal(t, int64(f.active)*1000, creditSum, "授信合计 = 在用正额行 × 1000（过期正额与 amount<=0 都不计）")

	t.Logf("C1 %s: users=%d active=%d expired=%d non_positive=%d temp_balances=%d index_surface(amount>0)=%d predicate_rows=%d",
		f.name, f.users, f.active, f.expired, f.nonPositive, total, positive, counted)

	// —— 结算两条用户车道：**只** EXPLAIN (FORMAT JSON)（UPDATE CTE，绝不 ANALYZE） ——
	for _, lane := range []struct {
		name string
		sql  string
	}{
		{"balance", settleBalanceSQL},
		{"fefo", settleFefoSQL},
	} {
		doc, raw := explainWalletPlan(t, ctx, pool, lane.sql, 1000, 1, 0)
		access, seqScan := walletPlanTempBalanceAccess(doc)
		t.Logf("C1 %s settle(%s) EXPLAIN: temp_balances access=%v seq_scan=%v | plan: %s",
			f.name, lane.name, access, seqScan, summarizeWalletPlan(doc))
		if f.assertIndex {
			require.Contains(t, raw, "tempbalance_active_grant",
				"C1 %s settle(%s): history_dominant 必须命中 0022 部分索引；actual plan: %s", f.name, lane.name, raw)
			require.False(t, seqScan,
				"C1 %s settle(%s): history_dominant 不得对 temp_balances 做 Seq Scan；access=%v", f.name, lane.name, access)
		}
	}

	// —— A11：只读的 loadWalletsSQL 与结算子查询的只读镜像（ANALYZE + BUFFERS） ——
	mw, _ := measureWalletPlan(t, ctx, pool, loadWalletsSQL)
	t.Logf("A11 %s loadWalletsSQL: execution_ms=%.2f actual_rows=%.0f shared_hit=%d shared_read=%d",
		f.name, mw.ExecutionMS, mw.ActualRows, int64(mw.SharedHit), int64(mw.SharedRead))
	require.EqualValues(t, f.users, mw.ActualRows, "loadWalletsSQL 的 Actual Rows 必须 = users 行数")

	// 结算车道的 buffer/行接触近似：**只读镜像子查询**，省略了外层
	// `COALESCE(user_id, 0) % $2 = $3` / `NOT IN` 上下文（只作近似，不当结论）。
	mirrorSQL := `SELECT user_id FROM temp_balances WHERE ` + activeGrantPredicate
	mm, _ := measureWalletPlan(t, ctx, pool, mirrorSQL)
	t.Logf("A11 %s settle_mirror(omits outer COALESCE/NOT IN context): execution_ms=%.2f actual_rows=%.0f shared_hit=%d shared_read=%d",
		f.name, mm.ExecutionMS, mm.ActualRows, int64(mm.SharedHit), int64(mm.SharedRead))
	require.EqualValues(t, f.active, mm.ActualRows, "镜像子查询 Actual Rows = 谓词命中的在用正额行数")

	if !f.assertIndex {
		t.Logf("C1 %s: 总行数≈在用行数 ⇒ 全扫亦 ∝ 在用行（不断言索引；实测计划见上）", f.name)
		return
	}

	// —— 无索引对照（A11 的 buffer/行接触对照）：DROP INDEX → 同一条 EXPLAIN → 立即
	// 按 0022 同定义重建索引（不把 DROP 留到档末）。 ——
	_, err = pool.Exec(ctx, `DROP INDEX tempbalance_active_grant`)
	require.NoError(t, err)
	for _, lane := range []struct {
		name string
		sql  string
	}{
		{"balance", settleBalanceSQL},
		{"fefo", settleFefoSQL},
	} {
		doc, raw := explainWalletPlan(t, ctx, pool, lane.sql, 1000, 1, 0)
		access, seqScan := walletPlanTempBalanceAccess(doc)
		t.Logf("C1 %s settle(%s) no_index EXPLAIN: temp_balances access=%v seq_scan=%v | plan: %s",
			f.name, lane.name, access, seqScan, summarizeWalletPlan(doc))
		require.NotContains(t, raw, "tempbalance_active_grant", "索引已 DROP：计划里不得再出现它")
	}
	mwNoIdx, _ := measureWalletPlan(t, ctx, pool, loadWalletsSQL)
	t.Logf("A11 %s loadWalletsSQL no_index: execution_ms=%.2f actual_rows=%.0f shared_hit=%d shared_read=%d",
		f.name, mwNoIdx.ExecutionMS, mwNoIdx.ActualRows, int64(mwNoIdx.SharedHit), int64(mwNoIdx.SharedRead))
	mmNoIdx, _ := measureWalletPlan(t, ctx, pool, mirrorSQL)
	t.Logf("A11 %s settle_mirror no_index: execution_ms=%.2f actual_rows=%.0f shared_hit=%d shared_read=%d",
		f.name, mmNoIdx.ExecutionMS, mmNoIdx.ActualRows, int64(mmNoIdx.SharedHit), int64(mmNoIdx.SharedRead))

	// 立即重建同定义索引（DDL 照 0022_wallet_active_grant_index.up.sql），并核对形状。
	_, err = pool.Exec(ctx, walletActiveGrantIndexDDL)
	require.NoError(t, err)
	var def string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT indexdef FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'tempbalance_active_grant'`).Scan(&def))
	require.Contains(t, def, "ON public.temp_balances USING btree (user_id) INCLUDE (expires_at, amount)",
		"重建的索引必须与 0022 同定义（列 + INCLUDE 覆盖列）")
	require.Contains(t, def, "WHERE (amount > 0)", "重建的索引部分谓词必须与 0022 逐字")
	t.Logf("C1 %s: 无索引对照后已重建 tempbalance_active_grant（indexdef 与 0022 一致）", f.name)
}

// verifyC5 C-5 的一档：users × 在用授信 两轴；loadWalletsSQL（新）vs
// `SELECT id, balance FROM users`（旧形态）各跑 EXPLAIN (ANALYZE, BUFFERS)。
// 预算口径：刷新周期 = BalanceRefreshInterval(10s)；100k 档 >200ms（2% 窗口）或
// 1M 档 >2s（20% 窗口）⇒ 停下报告（spec §11）。
func verifyC5(t *testing.T, users, grants int) {
	t.Helper()
	ctx := context.Background()
	_, pool := openWalletPlanDB(t)
	seedWalletPlanUsers(t, ctx, pool, users)
	seedWalletPlanGrants(t, ctx, pool, users, grants, "active")
	_, err := pool.Exec(ctx, `ANALYZE users, temp_balances`)
	require.NoError(t, err)

	newM, _ := measureWalletPlan(t, ctx, pool, loadWalletsSQL)
	oldM, _ := measureWalletPlan(t, ctx, pool, `SELECT id, balance FROM users`)
	require.EqualValues(t, users, newM.ActualRows, "新 SQL 的 Actual Rows = users 行数")
	require.EqualValues(t, users, oldM.ActualRows, "旧 SQL 的 Actual Rows = users 行数")
	t.Logf("C5 users=%d grants=%d: loadWalletsSQL=%.2fms (hit=%d read=%d) | old SELECT id,balance FROM users=%.2fms (hit=%d read=%d) | ratio=%.2fx",
		users, grants, newM.ExecutionMS, int64(newM.SharedHit), int64(newM.SharedRead),
		oldM.ExecutionMS, int64(oldM.SharedHit), int64(oldM.SharedRead), newM.ExecutionMS/oldM.ExecutionMS)
	switch {
	case users >= 1_000_000:
		require.Less(t, newM.ExecutionMS, 2000.0,
			"C-5 停止条件：1M 档 > 2s（20% of 10s 刷新窗口）⇒ 停下报告，回 spec 裁决降级形态")
	case users >= 100_000:
		require.Less(t, newM.ExecutionMS, 200.0,
			"C-5 停止条件：100k 档 > 200ms（2% of 10s 刷新窗口）⇒ 停下报告")
	}
}
