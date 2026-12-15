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
//   - reclaim 段（spec temp-grant-reclaim §4.5 / A11 的回收语句部分）：孤儿授信回收
//     语句（`reclaimExpiredTempBalancesSQL`，**UPDATE CTE——只有本段会真的执行它**）
//     在「20k 在用 + 300k 非正 + 20k 过期正额 + 50 永久」夹具上：有索引侧断言走
//     0022 部分索引 `tempbalance_active_grant`、无 `temp_balances` Seq Scan、位图
//     索引腿的行数 ∝ amount>0 行数（≤1.5× 且 <0.25× 总行）；**真的执行一次**
//     （`EXPLAIN (ANALYZE, BUFFERS)` 会执行 UPDATE）并事后 `count(*)` 断言恰好
//     5000 行被置 0 / 15000 行过期仍正额 / 非目标行逐列原样；重置夹具（`RowsAffected`
//     == 5000 + ANALYZE）后跑无索引对照（只断言不再出现 `tempbalance_active_grant`，
//     记录实际计划与 buffers；再执行一次并同样事后断言），立即按 0022 DDL 重建索引
//     并核 `indexdef`。记录 `Execution Time`/`shared hit/read`/`Rows Removed by
//     Filter` 进 internal/repository/AGENTS.md「孤儿授信回收」节。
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
	NodeType         string  `json:"Node Type"`
	RelationName     string  `json:"Relation Name"`
	IndexName        string  `json:"Index Name"`
	PlanRows         float64 `json:"Plan Rows"`
	TotalCost        float64 `json:"Total Cost"`
	ActualRows       float64 `json:"Actual Rows"`
	SharedHitBlocks  float64 `json:"Shared Hit Blocks"`
	SharedReadBlocks float64 `json:"Shared Read Blocks"`
	// RowsRemovedByFilter 堆扫描过滤掉的行数（A11 行接触证据：过期正额被
	// `expires_at < now()` 过滤掉多少行，与位图索引腿的 Plan Rows 一起读）。
	RowsRemovedByFilter float64 `json:"Rows Removed by Filter"`
	// Sort 节点三字段（reclaim 段的 `Limit → LockRows → Sort` 形状：Sort 是**全量
	// 排序不是 top-N**，SortMethod/SortSpaceUsed 就是这件事的观测值）。
	SortMethod    string  `json:"Sort Method"`
	SortSpaceType string  `json:"Sort Space Type"`
	SortSpaceUsed float64 `json:"Sort Space Used"`
	// Filter / IndexCond 记录计划实际用的过滤/索引条件（无索引对照的 skip scan
	// 读法提示：`Index Cond: expires_at IS NOT NULL AND expires_at < now()` 落在
	// `(user_id, expires_at)` 的第二列，其节点行数**不是**过期行数——别误读）。
	Filter    string            `json:"Filter"`
	IndexCond string            `json:"Index Cond"`
	Plans     []*walletPlanNode `json:"Plans"`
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
//   - non_positive：amount ∈ {0, -100}（不在索引里 ⇒ 选择性只来自它们）；
//   - permanent：amount=500、expires_at=NULL（永久授信：回收不碰、也不进回收目标）；
//     注意 non_positive 的 expires_at 必须是**未过期**（now()+24h）——reclaim 段的
//     夹具重置按 `amount = 0 AND expires_at < now() - interval '30 minutes'` 选行，
//     若造「零额且已过期」的行会被重置改回 500，破坏「非目标行逐列原样」断言。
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
	case "permanent":
		sqlText = `INSERT INTO temp_balances (user_id, amount, expires_at, created_at)
			SELECT 1 + ((g - 1) % $2::int), 500, NULL, now()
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

// walletPlanNodes 收集满足 match 的计划节点（深度优先，含 CTE 子计划——CTE Scan
// 的 Plans 里挂着 CTE 自身的计划；reclaim 段的 `gone` CTE 就在那里）。
func walletPlanNodes(doc walletPlanDoc, match func(*walletPlanNode) bool) []*walletPlanNode {
	var out []*walletPlanNode
	walkWalletPlanNodes(doc.Plan, func(n *walletPlanNode) {
		if match(n) {
			out = append(out, n)
		}
	})
	return out
}

// walletPlanPathTo 返回从根到首个满足 match 节点的路径（含两端）；找不到 = nil。
func walletPlanPathTo(doc walletPlanDoc, match func(*walletPlanNode) bool) []*walletPlanNode {
	var path []*walletPlanNode
	var walk func(n *walletPlanNode) bool
	walk = func(n *walletPlanNode) bool {
		if n == nil {
			return false
		}
		path = append(path, n)
		if match(n) {
			return true
		}
		for _, c := range n.Plans {
			if walk(c) {
				return true
			}
		}
		path = path[:len(path)-1]
		return false
	}
	if !walk(doc.Plan) {
		return nil
	}
	return path
}

// walletPlanNodeTypes 把路径压成节点类型序列（断言/日志可读）。
func walletPlanNodeTypes(path []*walletPlanNode) []string {
	out := make([]string, 0, len(path))
	for _, n := range path {
		out = append(out, n.NodeType)
	}
	return out
}

// decodeWalletPlanDoc 把 EXPLAIN JSON 原文解成 walletPlanDoc（measureWalletPlan
// 只回 measure + 原文；要读节点细节的调用方走这里）。
func decodeWalletPlanDoc(t *testing.T, raw string) walletPlanDoc {
	t.Helper()
	var docs []walletPlanDoc
	require.NoError(t, json.Unmarshal([]byte(raw), &docs))
	require.Len(t, docs, 1, "EXPLAIN JSON 必须是单元素数组")
	return docs[0]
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

	// 切片 C（spec temp-grant-reclaim §4.5 / A11 的回收语句部分）：孤儿授信回收语句
	// 的计划 + 真执行 + 无索引对照。**唯一**会真的执行 UPDATE 的段（`EXPLAIN
	// (ANALYZE)` 会执行——事后 count(*) 断言见 verifyReclaimPlan）。
	t.Run("reclaim", func(t *testing.T) { verifyReclaimPlan(t) })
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

// —— reclaim 段（spec temp-grant-reclaim §4.5 / A11 的回收语句部分）——

// reclaim 夹具配比（spec §4.5；与 PG 18.7 评审实测同配比）。`active` 夹具是
// `expires_at = now()+24h`（未过期正额，seedWalletPlanGrants 的形状）、`non_positive`
// 是 `expires_at = now()+24h` 的 amount ∈ {0,-100}（**未过期**：过期零额行会被夹具
// 重置改回 500，见 seedWalletPlanGrants 注释）、`expired` 是 amount=500 的过期正额、
// `permanent` 是 amount=500 且 expires_at NULL。
const (
	reclaimUsers       = 20_000
	reclaimInUse       = 20_000
	reclaimNonPositive = 300_000
	reclaimExpired     = 20_000
	reclaimPermanent   = 50
	reclaimBatchLimit  = 5000
)

// reclaimFixtureFingerprints 夹具的四个「原样」指纹（见 reclaimFingerprintsNow）。
type reclaimFixtureFingerprints struct {
	inUse       string // 在用正额行（整行）
	permanent   string // 永久授信行（整行）
	nonPositive string // amount<=0 夹具行（整行）
	expiredID   string // 过期行除 amount 外的各列
}

// reclaimFingerprintsNow 计算当前夹具的四类指纹。整行指纹 = `t::text`（含 id/user_id/
// amount/expires_at/note/created_at 全列）：任何一列变了指纹就变，「逐列原样」因此
// 是可判定的断言而不是口头承诺。
func reclaimFingerprintsNow(t *testing.T, ctx context.Context, pool *pgxpool.Pool) reclaimFixtureFingerprints {
	t.Helper()
	return reclaimFixtureFingerprints{
		inUse:       tempBalancesFingerprint(t, ctx, pool, `t::text`, `amount > 0 AND expires_at > now()`),
		permanent:   tempBalancesFingerprint(t, ctx, pool, `t::text`, `amount > 0 AND expires_at IS NULL`),
		nonPositive: tempBalancesFingerprint(t, ctx, pool, `t::text`, `amount <= 0 AND (expires_at > now() OR expires_at IS NULL)`),
		expiredID: tempBalancesFingerprint(t, ctx, pool,
			`t.id::text || ':' || t.user_id::text || ':' || COALESCE(t.expires_at::text, 'null') || ':' || COALESCE(t.created_at::text, 'null')`,
			`expires_at IS NOT NULL AND expires_at < now()`),
	}
}

// tempBalancesFingerprint 对满足 where 的 temp_balances 行取 md5 指纹（projection
// 是 SQL 表达式，where 是固定谓词——都由测试内常量给出，不接外部输入）。
func tempBalancesFingerprint(t *testing.T, ctx context.Context, pool *pgxpool.Pool, projection, where string) string {
	t.Helper()
	var fp string
	q := `SELECT COALESCE(md5(string_agg(` + projection + `, '|' ORDER BY t.id)), '<empty>') FROM temp_balances t WHERE ` + where
	require.NoError(t, pool.QueryRow(ctx, q).Scan(&fp), "fingerprint %q WHERE %s", projection, where)
	return fp
}

// reclaimExpiredPositiveIDs 回收目标集合：设计 SQL 按 `ORDER BY expires_at` 升序取
// 前 n 个过期正额行（test 侧加 id 兜底，实际 expires_at 由夹具逐秒错开）。
func reclaimExpiredPositiveIDs(t *testing.T, ctx context.Context, pool *pgxpool.Pool, n int) []int64 {
	t.Helper()
	rows, err := pool.Query(ctx,
		`SELECT id FROM temp_balances WHERE amount > 0 AND expires_at IS NOT NULL AND expires_at < now()
		 ORDER BY expires_at, id LIMIT $1`, n)
	require.NoError(t, err)
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

// reclaimAmountsByID 回读给定 id 的 amount（事后断言用）。
func reclaimAmountsByID(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ids []int64) map[int64]int64 {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT id, amount FROM temp_balances WHERE id = ANY($1)`, ids)
	require.NoError(t, err)
	defer rows.Close()
	out := make(map[int64]int64, len(ids))
	for rows.Next() {
		var id, amount int64
		require.NoError(t, rows.Scan(&id, &amount))
		out[id] = amount
	}
	require.NoError(t, rows.Err())
	return out
}

// countReclaimExpiredPositive 「过期且正额」行数（回收目标集合的规模）。
func countReclaimExpiredPositive(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int64 {
	t.Helper()
	var n int64
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM temp_balances WHERE amount > 0 AND expires_at IS NOT NULL AND expires_at < now()`).Scan(&n))
	return n
}

// assertReclaimPostState 一次回收执行之后的事后断言（**EXPLAIN (ANALYZE) 不返回
// affected / `UPDATE n` 标签**：无 RETURNING 时 Update 节点 rows=0.00 ⇒ 只能事后
// `SELECT count(*)` 断言）。
//   - `amount = 0 AND 过期` 的行恰好 = reclaimed（本批 5000）；过期正额仍 > 0 的恰好
//     = reclaimExpired - reclaimed（15000）；
//   - 被置 0 的必须是设计 SQL 选中的那批（`ORDER BY expires_at` 升序前 5000）；
//   - 非目标三类（在用/永久/非正）整行指纹原样 + 过期行除 amount 外各列指纹原样；
//   - 总行数不变（不删行）、`amount > 0` 掉 reclaimed。
func assertReclaimPostState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, expectedIDs []int64, reclaimed int, total, positive int64, base reclaimFixtureFingerprints) {
	t.Helper()
	var zeroedExpired, stillPositive int64
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM temp_balances WHERE amount = 0 AND expires_at IS NOT NULL AND expires_at < now()`).Scan(&zeroedExpired))
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM temp_balances WHERE amount > 0 AND expires_at IS NOT NULL AND expires_at < now()`).Scan(&stillPositive))
	require.EqualValues(t, reclaimed, zeroedExpired, "事后 count(*)：恰好 %d 行被置 0（amount=0 且过期）", reclaimed)
	require.EqualValues(t, reclaimExpired-reclaimed, stillPositive, "事后 count(*)：过期正额仍 amount > 0 的恰好 %d 行", reclaimExpired-reclaimed)

	amounts := reclaimAmountsByID(t, ctx, pool, expectedIDs)
	require.Len(t, amounts, reclaimed, "回读到期望被回收的 %d 行", reclaimed)
	for id, amount := range amounts {
		require.Zero(t, amount, "设计 SQL 选中的过期行（按 expires_at 升序前 %d）必须被置 0；id=%d", reclaimed, id)
	}

	now := reclaimFingerprintsNow(t, ctx, pool)
	require.Equal(t, base.inUse, now.inUse, "在用正额行必须**逐列原样**（不碰未过期行）")
	require.Equal(t, base.permanent, now.permanent, "永久授信行（expires_at IS NULL）必须**逐列原样**（不碰永久）")
	require.Equal(t, base.nonPositive, now.nonPositive, "amount<=0 的夹具行必须**逐列原样**（不碰负额/零额）")
	require.Equal(t, base.expiredID, now.expiredID, "过期行除 amount 外的列必须原样（只置 0：不改到期/归属/时间戳）")

	var totalAfter, positiveAfter int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM temp_balances`).Scan(&totalAfter))
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM temp_balances WHERE amount > 0`).Scan(&positiveAfter))
	require.EqualValues(t, total, totalAfter, "回收不删行：COUNT(*) 不变")
	require.EqualValues(t, positive-int64(reclaimed), positiveAfter, "amount > 0 行数恰好掉 %d（其余正额行原样）", reclaimed)
}

// reclaimHeapFilter 计划里 temp_balances 堆扫描节点的 Filter 文本（记录用）。
func reclaimHeapFilter(doc walletPlanDoc) string {
	heaps := walletPlanNodes(doc, func(n *walletPlanNode) bool {
		return n.RelationName == "temp_balances" && n.NodeType == "Bitmap Heap Scan"
	})
	if len(heaps) == 0 {
		return ""
	}
	return heaps[0].Filter
}

// reclaimHeapRowsRemoved 计划里 temp_balances 堆扫描节点的 `Rows Removed by Filter`
// 最大值（ANALYZE 计划才有此字段：过期正额被 expires_at 过滤掉的行数）。
func reclaimHeapRowsRemoved(doc walletPlanDoc) float64 {
	maxRemoved := 0.0
	walkWalletPlanNodes(doc.Plan, func(n *walletPlanNode) {
		if n.RelationName == "temp_balances" && n.RowsRemovedByFilter > maxRemoved {
			maxRemoved = n.RowsRemovedByFilter
		}
	})
	return maxRemoved
}

// reclaimSortField 取 Sort 节点的字符串观测字段（ANALYZE 计划才有 Sort Method /
// Sort Space Type）。
func reclaimSortField(doc walletPlanDoc, field func(*walletPlanNode) string) string {
	nodes := walletPlanNodes(doc, func(n *walletPlanNode) bool { return n.NodeType == "Sort" })
	if len(nodes) == 0 {
		return ""
	}
	return field(nodes[0])
}

// reclaimSortSpaceKB 取 Sort 节点的 Sort Space Used（kB）。
func reclaimSortSpaceKB(doc walletPlanDoc) float64 {
	nodes := walletPlanNodes(doc, func(n *walletPlanNode) bool { return n.NodeType == "Sort" })
	if len(nodes) == 0 {
		return 0
	}
	return nodes[0].SortSpaceUsed
}

// verifyReclaimPlan 孤儿授信回收语句的计划实测（A11 的回收语句部分）：
//
//	夹具 → 基线（总行数 / amount>0 行数 / 四类指纹 / 期望被回收的 5000 行）→
//	有索引 EXPLAIN (FORMAT JSON)（索引名 / 无 Seq Scan / Plan Rows ∝ amount>0 /
//	Limit→LockRows→Sort 全量排序）→ 有索引 EXPLAIN (ANALYZE, BUFFERS) 真执行
//	（事后 count(*) + 指纹）→ 重置夹具（RowsAffected == 5000 + ANALYZE）→
//	DROP INDEX → 无索引 EXPLAIN (FORMAT JSON)（只断言不再出现索引名，记录实际计划）
//	→ 无索引 EXPLAIN (ANALYZE, BUFFERS) 再执行一次并同样事后断言 → 立即按 0022 DDL
//	重建索引并核 indexdef。
//
// 判别力：索引侧 = 「Bitmap Index Scan 名字 == tempbalance_active_grant 且该节点
// Plan Rows ∝ amount>0 行数」；无索引侧 = 「不含 tempbalance_active_grant」。两侧的
// Execution Time / shared hit/read / Rows Removed by Filter 全部写进
// internal/repository/AGENTS.md（**不对 buffers 做严格数值断言**——受缓存状态影响；
// 判别靠索引名 + 索引腿行数）。
func verifyReclaimPlan(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	_, pool := openWalletPlanDB(t)
	seedWalletPlanUsers(t, ctx, pool, reclaimUsers)
	seedWalletPlanGrants(t, ctx, pool, reclaimUsers, reclaimInUse, "active")
	seedWalletPlanGrants(t, ctx, pool, reclaimUsers, reclaimNonPositive, "non_positive")
	seedWalletPlanGrants(t, ctx, pool, reclaimUsers, reclaimExpired, "expired")
	seedWalletPlanGrants(t, ctx, pool, reclaimUsers, reclaimPermanent, "permanent")
	_, err := pool.Exec(ctx, `ANALYZE users, temp_balances`)
	require.NoError(t, err)

	// 基线先行（第一次执行前）：总行数 / amount>0 行数。执行后 amount>0 会掉 5000 ⇒
	// A11 阈值语义（≤1.5× / <0.25×）必须锚在执行前的基线。
	var total, positive int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM temp_balances`).Scan(&total))
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM temp_balances WHERE amount > 0`).Scan(&positive))
	require.EqualValues(t, reclaimInUse+reclaimNonPositive+reclaimExpired+reclaimPermanent, total, "temp_balances 夹具总行数")
	require.EqualValues(t, reclaimInUse+reclaimExpired+reclaimPermanent, positive, "amount > 0 行数（0022 索引的扫描面）")
	require.EqualValues(t, reclaimExpired, countReclaimExpiredPositive(t, ctx, pool), "基线：过期正额行数")

	base := reclaimFingerprintsNow(t, ctx, pool)
	expectedIDs := reclaimExpiredPositiveIDs(t, ctx, pool, reclaimBatchLimit)
	require.Len(t, expectedIDs, reclaimBatchLimit, "基线：过期正额行必须 ≥ batchLimit（夹具 %d 行）", reclaimExpired)

	t.Logf("A11 reclaim: users=%d in_use=%d non_positive=%d expired=%d permanent=%d total=%d amount_positive=%d",
		reclaimUsers, reclaimInUse, reclaimNonPositive, reclaimExpired, reclaimPermanent, total, positive)

	// —— 有索引：只计划不执行（EXPLAIN (FORMAT JSON)） ——
	doc, _ := explainWalletPlan(t, ctx, pool, reclaimExpiredTempBalancesSQL, reclaimBatchLimit)
	access, seqScan := walletPlanTempBalanceAccess(doc)
	t.Logf("A11 reclaim(index) EXPLAIN: temp_balances access=%v seq_scan=%v | plan: %s",
		access, seqScan, summarizeWalletPlan(doc))
	idxScans := walletPlanNodes(doc, func(n *walletPlanNode) bool {
		return n.NodeType == "Bitmap Index Scan" && n.IndexName == "tempbalance_active_grant"
	})
	require.Len(t, idxScans, 1,
		"回收语句必须走 0022 部分索引 tempbalance_active_grant（Bitmap Index Scan）；actual plan: %s", summarizeWalletPlan(doc))
	require.False(t, seqScan, "回收语句不得对 temp_balances 做 Seq Scan；access=%v", access)
	// A11 行接触：**位图索引腿**的 Plan Rows ∝ amount>0 行数（父 Bitmap Heap Scan 的
	// Plan Rows 是过滤后的 ~2.4k，不是这个数——别拿错节点）。
	require.LessOrEqual(t, idxScans[0].PlanRows, 1.5*float64(positive),
		"A11 行接触：位图索引腿的 Plan Rows 必须 ∝ amount>0 行数（基线 %d；实测 %.0f）", positive, idxScans[0].PlanRows)
	require.Less(t, idxScans[0].PlanRows, 0.25*float64(total),
		"A11 行接触：位图索引腿的 Plan Rows 不得 ∝ 总行数（基线 %d；实测 %.0f）", total, idxScans[0].PlanRows)

	// Sort 是**全量排序不是 top-N** 的结构证据：Limit 在 LockRows 之上、LockRows 在
	// Sort 之上（行锁之后才截断 ⇒ 必须把全部过期正额排完；无 expires_at 首列索引，
	// 不可避免，不是失败）。UPDATE 的计划根是 ModifyTable，`gone` CTE 的子计划
	// （Limit→LockRows→Sort→Bitmap Heap Scan→Bitmap Index Scan）挂在其 Plans 里。
	require.Equal(t, "ModifyTable", doc.Plan.NodeType, "UPDATE 计划根节点必须是 ModifyTable（CTE 子计划挂在其 Plans 里）")
	sortPath := walletPlanPathTo(doc, func(n *walletPlanNode) bool { return n.NodeType == "Sort" })
	require.NotEmpty(t, sortPath, "回收语句必须有 Sort 节点（全量排序不可避免，不是失败）；plan: %s", summarizeWalletPlan(doc))
	pathTypes := walletPlanNodeTypes(sortPath)
	limitIdx, lockIdx, sortIdx := -1, -1, -1
	for i, n := range sortPath {
		switch n.NodeType {
		case "Limit":
			limitIdx = i
		case "LockRows":
			lockIdx = i
		case "Sort":
			sortIdx = i
		}
	}
	require.GreaterOrEqual(t, limitIdx, 0, "CTE 子计划必须经 Limit 截断（LIMIT $1）；path=%v", pathTypes)
	require.GreaterOrEqual(t, lockIdx, 0, "必须经 LockRows 取行（FOR UPDATE SKIP LOCKED）；path=%v", pathTypes)
	require.Less(t, limitIdx, lockIdx, "Limit 必须在 LockRows 之上（截断发生在行锁之后）；path=%v", pathTypes)
	require.Less(t, lockIdx, sortIdx, "LockRows 必须在 Sort 之上 ⇒ Sort 是全量排序不是 top-N；path=%v", pathTypes)
	t.Logf("A11 reclaim(index): plan_path=%v bitmap_index=%s plan_rows=%.0f index_cond=%q heap_filter=%q",
		pathTypes, idxScans[0].IndexName, idxScans[0].PlanRows, idxScans[0].IndexCond, reclaimHeapFilter(doc))

	// —— 有索引：真的执行一次（EXPLAIN (ANALYZE, BUFFERS) 会执行 UPDATE） ——
	m, rawExec := measureWalletPlan(t, ctx, pool, reclaimExpiredTempBalancesSQL, reclaimBatchLimit)
	execDoc := decodeWalletPlanDoc(t, rawExec)
	t.Logf("A11 reclaim(index) EXECUTE: execution_ms=%.2f shared_hit=%d shared_read=%d rows_removed_by_filter=%.0f sort=%s/%s/%dKB",
		m.ExecutionMS, int64(m.SharedHit), int64(m.SharedRead), reclaimHeapRowsRemoved(execDoc),
		reclaimSortField(execDoc, func(n *walletPlanNode) string { return n.SortMethod }),
		reclaimSortField(execDoc, func(n *walletPlanNode) string { return n.SortSpaceType }),
		int64(reclaimSortSpaceKB(execDoc)))
	assertReclaimPostState(t, ctx, pool, expectedIDs, reclaimBatchLimit, total, positive, base)
	t.Logf("A11 reclaim(index) 事后断言：%d 行置 0 / %d 行过期仍正额 / 非目标行逐列原样", reclaimBatchLimit, reclaimExpired-reclaimBatchLimit)

	// —— 重置夹具（两次 ANALYZE 执行之间必须重置，否则第二批只有 15k 过期正额可回收、
	//    buffer 不可比）：把上轮置 0 的 5000 行改回夹具原值 500 + ANALYZE ——
	tag, err := pool.Exec(ctx,
		`UPDATE temp_balances SET amount = 500 WHERE amount = 0 AND expires_at IS NOT NULL AND expires_at < now() - interval '30 minutes'`)
	require.NoError(t, err)
	require.EqualValues(t, reclaimBatchLimit, tag.RowsAffected(), "重置夹具：RowsAffected 必须 == 5000（只改回上轮被置 0 的行）")
	_, err = pool.Exec(ctx, `ANALYZE temp_balances`)
	require.NoError(t, err)
	require.EqualValues(t, reclaimExpired, countReclaimExpiredPositive(t, ctx, pool), "重置后过期正额回到 %d 行", reclaimExpired)
	require.Equal(t, base, reclaimFingerprintsNow(t, ctx, pool), "重置后夹具四类指纹必须与基线一致")

	// —— 无索引对照：DROP INDEX → EXPLAIN (FORMAT JSON)（只断言不再出现索引名，
	//    记录实际计划）→ 再执行一次（同样事后断言）→ 立即按 0022 DDL 重建 ——
	_, err = pool.Exec(ctx, `DROP INDEX tempbalance_active_grant`)
	require.NoError(t, err)
	docNoIdx, rawNoIdx := explainWalletPlan(t, ctx, pool, reclaimExpiredTempBalancesSQL, reclaimBatchLimit)
	require.NotContains(t, rawNoIdx, "tempbalance_active_grant", "索引已 DROP：计划里不得再出现 tempbalance_active_grant")
	accessNoIdx, seqScanNoIdx := walletPlanTempBalanceAccess(docNoIdx)
	t.Logf("A11 reclaim(no_index) EXPLAIN: temp_balances access=%v seq_scan=%v | plan: %s",
		accessNoIdx, seqScanNoIdx, summarizeWalletPlan(docNoIdx))
	for _, n := range walletPlanNodes(docNoIdx, func(n *walletPlanNode) bool { return n.NodeType == "Bitmap Index Scan" }) {
		t.Logf("A11 reclaim(no_index): bitmap_index=%s plan_rows=%.0f index_cond=%q heap_filter=%q",
			n.IndexName, n.PlanRows, n.IndexCond, reclaimHeapFilter(docNoIdx))
	}

	mNoIdx, rawNoIdxExec := measureWalletPlan(t, ctx, pool, reclaimExpiredTempBalancesSQL, reclaimBatchLimit)
	execDocNoIdx := decodeWalletPlanDoc(t, rawNoIdxExec)
	t.Logf("A11 reclaim(no_index) EXECUTE: execution_ms=%.2f shared_hit=%d shared_read=%d rows_removed_by_filter=%.0f sort=%s/%s/%dKB",
		mNoIdx.ExecutionMS, int64(mNoIdx.SharedHit), int64(mNoIdx.SharedRead), reclaimHeapRowsRemoved(execDocNoIdx),
		reclaimSortField(execDocNoIdx, func(n *walletPlanNode) string { return n.SortMethod }),
		reclaimSortField(execDocNoIdx, func(n *walletPlanNode) string { return n.SortSpaceType }),
		int64(reclaimSortSpaceKB(execDocNoIdx)))
	assertReclaimPostState(t, ctx, pool, expectedIDs, reclaimBatchLimit, total, positive, base)
	t.Logf("A11 reclaim(no_index) 事后断言：%d 行置 0 / %d 行过期仍正额 / 非目标行逐列原样", reclaimBatchLimit, reclaimExpired-reclaimBatchLimit)

	// 立即重建同定义索引（DDL 照 0022_wallet_active_grant_index.up.sql），并核对形状。
	_, err = pool.Exec(ctx, walletActiveGrantIndexDDL)
	require.NoError(t, err)
	var def string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT indexdef FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'tempbalance_active_grant'`).Scan(&def))
	require.Contains(t, def, "ON public.temp_balances USING btree (user_id) INCLUDE (expires_at, amount)",
		"重建的索引必须与 0022 同定义（列 + INCLUDE 覆盖列）")
	require.Contains(t, def, "WHERE (amount > 0)", "重建的索引部分谓词必须与 0022 逐字")
	t.Logf("A11 reclaim: 无索引对照后已重建 tempbalance_active_grant（indexdef 与 0022 一致）")
}
