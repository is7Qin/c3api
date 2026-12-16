// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// pg_stats_org_buckets_internal_test.go P5 统计面的九条**内部门禁**（真库 + AST）：
//
//  1. `TestStatsSurfacesIgnoreUsageLogs`（K15，AST）：统计面**查询**文件不得引用
//     `usage_logs`——豁免清单只放写侧聚合源与存量 raw 降级路径（逐条给理由）；
//  2. `TestOrgStatsBucketCardinalityBound`（K16-④）：100 组 × 24 小时 ⇒ 组织小时桶
//     行数 ≤ 活跃 (org,group) 组合 × **24 × 天数**（小时桶的正确公式；旧 spec 文本
//     「组织数 × 100 × 天数」漏了小时粒度，见 F6-4）、组织实体桶行数 ≤ 模型数 × 小时数；表
//     **不**含 model/key/user 列、`bucket_time` 是 **timestamptz 且整点对齐**、
//     PK = (org_id, bucket_time, group_id)（K16-①/②/③ 的维度预算）；
//  3. `TestOrgGroupHourlyAggregateWindowBounded`（round-1 **成本门**）：一次
//     LoadAggRange/AggregateRange 的写入桶必须**全部落在 `[delFrom, delTo)`** 且桶值
//     只含窗口内行——把 loader/删除范围扩成整天（旧日桶写法的 240× 重复扫描）直接红；
//  4. `TestOrgGroupHourlyAggregateIdempotent`（§六.5）：同一窗口重复聚合 ⇒ 行数不变、
//     值不翻倍（ON CONFLICT DO UPDATE 是**覆盖**不是累加；形状门同用例）；
//  5. `TestOrgUsageByGroupFoldsUTCDays`（K16-③ 读侧合成 + F2 有界读面）：24 个小时桶
//     ⇒ 1 个日行且值正确（`group_id=` 模式）；默认模式只回按组聚合、daily 恒空；
//  6. `TestOrgUsageReportPlanUsesEntityStatsPartitions`（§六.3）：报表 SQL 的计划
//     relation 集只含 usage_entity_stats / usage_org_group_hourly 的**分区**（不出现
//     usage_logs），且窗口外的分区被裁掉（bucket_time 上界可下推）；
//  7. `TestOrgUsageByGroupReadSurfaceBounded`（F2）：100 组 × 180 天 = 18,000 桶行 ⇒
//     默认响应 ≤100 行且 daily 空；group_id 模式 ≤ 窗口日数且不混组——「改回全交叉」必红；
//  8. `TestOrgGroupHourlyExcludesUngrouped`（F4）：未分组请求（group_id IS NULL）不进
//     by-group 桶、但仍进组织总量/按模型；删写侧 `group_id IS NOT NULL` ⇒ 整轮回滚必红；
//  9. `TestOrgGroupHourlyDimensionWhitelist`（F5 维度白名单）：列集/PK **逐字**白名单
//     （加列或改 PK ⇒ 红）+ 全库不存在 `(org, model, group)` 交叉桶（新开 0021 建一张
//     交叉表同样红，不止本表加列）。
//
// 第 10 条是**通用维度预算门**，在独立文件 `pg_stats_bucket_budget_internal_test.go`
// （G2：桶表允许清单 + 每桶 ≤2 维 + 高基数不互交 + 基数用例注册；本文件的门是它的
// 「本表逐字白名单」更严局部版本，二者互补）。
//
// 为什么在 internal 包：EXPLAIN 需要直读 SQL 常量（生产事实源，避免测试里再抄一份
// 会漂移的文本）；DB 基座用 pgtest.Clone（跑完版本化迁移的模板库，0020 的表与两套桶
// 都真实存在）。

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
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
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// p5StatsDB 迁移后的真库 + Repository（版本化迁移建的桶表都在；不跑 ent automigrate）。
func p5StatsDB(t *testing.T) (*Repository, *pgxpool.Pool) {
	t.Helper()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := NewWithPG(context.Background(), entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	return repos, pool
}

// p5SeedDay 固定种子日（UTC）：分区确定性 + 与时区无关。
var p5SeedDay = time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC)

// ensureP5SeedPartitions 建种子日与次日分区（usage_logs / usage_entity_stats /
// usage_stats / usage_org_group_hourly 四表）。bootstrap 的 Ensure* 以「now 起 1 天」
// 为单位建分区，所以按种子日调用一次即覆盖当天与次日。
// usage_org_group_hourly（P5 fix round1 F1 起按天分区）也走同一入口：种子日的 org×group
// 行必须落进当天的分区，否则聚合 INSERT 会报「no partition of relation found」。
func ensureP5SeedPartitions(t *testing.T, repos *Repository, day time.Time) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, repos.EnsureUsageLogPartitioned(ctx, day))
	require.NoError(t, repos.EnsureUsageStatsPartitioned(ctx, day))
	require.NoError(t, repos.EnsureUsageEntityStatsPartitioned(ctx, day))
	require.NoError(t, repos.EnsureUsageOrgGroupPartitioned(ctx, day))
}

// p5OrgAndGroups 建**真实**组织与 n 个真实分组：`usage_org_group_hourly` 的两个外键
// （org_id → organizations(id)、group_id → groups(id)）是 0020 的结构约束——
// 桶写失败不是「测试数据脏」，而是写侧必须满足的完整性条件，所以门禁用例站在真实行上。
func p5OrgAndGroups(t *testing.T, repos *Repository, label string, n int) (orgID int64, groupIDs []int64) {
	t.Helper()
	ctx := context.Background()
	owner, err := repos.CreateUser(ctx, &domain.User{
		Email: label + "-owner@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	org, err := repos.CreateOrganization(ctx, label+"-org", owner.ID)
	require.NoError(t, err)
	groupIDs = make([]int64, 0, n)
	for i := 0; i < n; i++ {
		g, err := repos.Groups.CreateGroup(ctx, &domain.Group{
			Name:            label + "-g" + strconv.Itoa(i),
			Visibility:      domain.GroupVisibilityPrivate,
			PriceMultiplier: 10000,
		})
		require.NoError(t, err)
		groupIDs = append(groupIDs, g.ID)
	}
	return org.ID, groupIDs
}

// —— 门禁 1：K15 AST/import 门 ——

// statsSurfaceUsageLogsGate 统计面查询文件（相对仓库根的路径模式）→ 是否允许出现
// `usage_logs` 字面量。**豁免清单 = 写侧聚合源 + 存量 raw 降级路径**（逐条理由），
// 其余统计/报表文件必须干净。
var statsSurfaceUsageLogsGate = map[string]string{
	// 豁免：写侧聚合源——stats-agg worker 从 usage_logs 建桶（K15 禁的是**报表查询**
	// 触达 usage_logs，不是写侧聚合本身；桶只有写进去才有得读）。
	"internal/repository/stat_repo.go":       "exempt: write-side cube aggregation source (worker builds buckets)",
	"internal/repository/stat_entity_agg.go": "exempt: write-side entity/org aggregation source (worker builds buckets)",
	// 豁免：存量 raw 降级读路径（spec K15 明示的豁免清单：P1–P4 语义，P5 不触碰；
	// 它们由 domain.Admit 在「无法用卷积表精确表达」的窗口上选中）。
	"internal/repository/stat_raw_read.go": "exempt: legacy raw degradation read path (unchanged by P5)",
	"internal/repository/stat_raw_expr.go": "exempt: legacy raw SQL fragments (unchanged by P5)",
	// 豁免：实体级 TTFT 精确分位（KindTTFTExact）——P1–P4 冻结契约就是 percentile_cont
	// 直算明细；单独成文件是为了让豁免不外溢到桶读 SQL（同文件的 trend/top 不得被豁免）。
	"internal/repository/stat_ttft_exact.go": "exempt: exact TTFT (KindTTFTExact) P1-P4 contract reads detail rows by design",
}

// statsSurfaceGateFiles 收集统计面**查询**文件：repository 的 stat_* + org 报表 repo
// + 订阅运营报表 repo/SQL，service 的 stat* + org 报表 service + 订阅报表 service。
func statsSurfaceGateFiles(t *testing.T, repoRoot string) []string {
	t.Helper()
	var out []string
	collect := func(dir, prefix string, extra ...string) {
		entries, err := os.ReadDir(filepath.Join(repoRoot, dir))
		require.NoError(t, err)
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			name := e.Name()
			if strings.HasPrefix(name, prefix) || slicesContains(extra, name) {
				// 统一成 slash 分隔：豁免清单的键是仓库根相对路径（跨平台稳定）。
				out = append(out, filepath.ToSlash(filepath.Join(dir, name)))
			}
		}
	}
	collect("internal/repository", "stat_", "org_reports_repo.go",
		// 订阅运营报表（spec subscription-reports §4.1/§4.2）：只读运营表的六段口径，
		// 同样**不得**触达用量明细（K15 / A15）。SQL 文本单独成文件，故两个都要登记。
		"subscription_report_repo.go", "subscription_report_sql.go")
	collect("internal/service", "stat", "org_reports.go", "subscription_report.go")
	require.NotEmpty(t, out)
	return out
}

func slicesContains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// stringLiteralsContaining 用 AST 扫出**字符串字面量**里包含 needle 的位置
// （注释不算——报表文件的注释会写「不读 usage_logs」这类规则说明，那正是本门禁的
// 设计意图说明，不是违规）。
func stringLiteralsContaining(t *testing.T, path, needle string) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	require.NoError(t, err, "解析 %s", path)
	var hits []string
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		s, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		if strings.Contains(s, needle) {
			hits = append(hits, fset.Position(lit.Pos()).String())
		}
		return true
	})
	return hits
}

// TestStatsSurfacesIgnoreUsageLogs K15 的 AST 门：统计面**查询**文件不得在字符串
// 字面量（即 SQL/表名）里出现 usage_logs；豁免清单只放写侧聚合源与存量 raw 降级路径
// （spec K15 原文要求的清单），且豁免项必须**真的**还引用它——否则清单会变成
// 『空头豁免』，将来回归检测被静默削弱。
func TestStatsSurfacesIgnoreUsageLogs(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	files := statsSurfaceGateFiles(t, repoRoot)
	require.NotEmpty(t, files)

	var checked, exempt int
	for _, rel := range files {
		abs := filepath.Join(repoRoot, rel)
		hits := stringLiteralsContaining(t, abs, "usage_logs")
		reason, allowed := statsSurfaceUsageLogsGate[rel]
		if allowed {
			require.NotEmpty(t, hits, "豁免项 %s（%s）已不再引用 usage_logs —— 请从豁免清单删除（空头豁免会削弱本门禁）", rel, reason)
			exempt++
			continue
		}
		require.Empty(t, hits,
			"K15：统计面查询文件 %s 的字符串字面量里出现了 usage_logs（命中 %v）——统计面只读聚合桶，禁现聚合 usage_logs", rel, hits)
		checked++
	}
	// 报表读面的四个关键文件必须被本门禁覆盖（新增/改名时点名报错，不静默漏检）。
	for _, must := range []string{
		"internal/repository/stat_org_query_repo.go",
		"internal/repository/org_reports_repo.go",
		"internal/service/stat.go",
		"internal/service/org_reports.go",
		// 订阅运营报表（spec subscription-reports 切片 F）：三个文件一个都不能漏，
		// 漏登记 = 该文件不在扫描面里，K15 的门禁对它静默失效。
		"internal/repository/subscription_report_repo.go",
		"internal/repository/subscription_report_sql.go",
		"internal/service/subscription_report.go",
	} {
		require.Contains(t, files, must, "统计面门禁必须覆盖 %s", must)
		_, exempted := statsSurfaceUsageLogsGate[must]
		require.False(t, exempted, "%s 是 P5 报表读面，不得进入豁免清单", must)
	}
	require.Positive(t, checked, "至少要有文件被真检查（否则本门禁是空话）")
	require.Equal(t, len(statsSurfaceUsageLogsGate), exempt, "豁免清单每一项都必须命中一个真实文件")
}

// —— 门禁 2：K16-④ 基数上界（小时桶） ——

// TestOrgStatsBucketCardinalityBound 造 100 组 × 24 小时（单组织）⇒ 断言两套新桶的
// 行数上界与结构约束：
//
//	org × group × hour ≤ 活跃 (org,group) 组合 × **24 × 天数**（≤100 组来自
//	                     group-assignments；"天数"= stats_retention_days，本用例只造 1 天）
//	org × model × hour ≤ 模型数 × 小时数（既有 entity 桶，零 DDL）
//
// K16-③：表必须是**小时**桶（`bucket_time timestamptz` 且整点对齐）——日粒度只在
// 读取面合成（门禁 5），写侧日桶会被成本门（门禁 3）与这里的结构门同时抓住。
func TestOrgStatsBucketCardinalityBound(t *testing.T) {
	ctx := context.Background()
	repos, pool := p5StatsDB(t)
	ensureP5SeedPartitions(t, repos, p5SeedDay)

	const groups = 100
	const hours = 24
	const models = 50
	orgID, groupIDs := p5OrgAndGroups(t, repos, "p5-card", groups)

	// 100 组 × 24 小时，每小时每组件 1 行（2400 行 usage_logs；模型按 g%50 轮转）。
	_, err := pool.Exec(ctx, `INSERT INTO usage_logs
		(request_id, format, created_at, cost, billed, payer_kind, payer_id, group_id, model,
		 input_tokens, output_tokens, total_tokens)
		SELECT 'p5-card-' || g || '-' || h, 'openai-chat',
		       $1::timestamptz + (h || ' hours')::interval,
		       1, TRUE, 'org', $2, ($4::bigint[])[g], 'model-' || (g % $5::int), 1, 1, 2
		FROM generate_series(1, $3::int) AS g, generate_series(0, $6::int - 1) AS h`,
		p5SeedDay, orgID, groups, groupIDs, models, hours)
	require.NoError(t, err)

	from, to := p5SeedDay, p5SeedDay.AddDate(0, 0, 1)
	cube, entity, orgGroup, _, err := repos.Stats.LoadAggRange(ctx, from, to)
	require.NoError(t, err)
	require.NoError(t, repos.Stats.AggregateRange(ctx, from, to, to, cube, entity, orgGroup))

	// ① 组织小时桶行数 = 组数 × 小时数（每个活跃组合每小一行），上界同值。
	var groupRows int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM usage_org_group_hourly WHERE org_id = $1`, orgID).Scan(&groupRows))
	require.LessOrEqual(t, groupRows, groups*hours,
		"org×group×hour 行数必须 ≤ 活跃 (org,group) 组合 × 小时数（K16-④）")
	require.Equal(t, groups*hours, groupRows, "每 (组,小时) 一行（模型维不进本桶）")
	// 每个小时桶的宽度 ≤ 组数（没有把 model 折进键里）。
	var maxPerHour int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT COALESCE(max(cnt), 0) FROM (
		   SELECT bucket_time, count(*) AS cnt FROM usage_org_group_hourly
		    WHERE org_id = $1 GROUP BY bucket_time) s`, orgID).Scan(&maxPerHour))
	require.LessOrEqual(t, maxPerHour, groups, "单小时桶的组数不得超过 100（K16-④ 的每组织结构性上限）")

	// ② 组织实体桶行数 ≤ 模型数 × 小时数（entity_type='org' 单源）。
	var orgEntityRows int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM usage_entity_stats
		  WHERE entity_type = 'org' AND entity_id = $1 AND bucket_time >= $2 AND bucket_time < $3`,
		orgID, from, to).Scan(&orgEntityRows))
	require.LessOrEqual(t, orgEntityRows, models*hours, "org×model×hour 行数必须 ≤ 模型数 × 小时数")
	require.Positive(t, orgEntityRows)

	// ②′ 平台 cube 桶（usage_stats）行数上界（K16-④ 覆盖**第三张**桶表；G2 的
	// 桶表允许清单要求每条登记都绑定一个真实基数用例，且用例源码点名本表）：
	// 维度 = (group,model)，行数 ≤ 活跃组合 × 小时数。本种子每个 group 恰一个 model
	// ⇒ 活跃组合 = groups ⇒ 行数 = groups × hours。
	var cubeRows int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM usage_stats WHERE bucket_time >= $1 AND bucket_time < $2`,
		from, to).Scan(&cubeRows))
	require.LessOrEqual(t, cubeRows, groups*models*hours,
		"usage_stats 行数必须 ≤ 活跃 (group,model) 组合 × 小时数（K16-④）")
	require.Equal(t, groups*hours, cubeRows, "每 (group,model,小时) 一行 ⇒ 本种子 = 组数 × 小时数")

	// ③ 结构门（K16-①/②/③）：无 model/key/user 列（三维交叉与高基数轴在建表层不可能）、
	// `bucket_time` 是 **timestamptz 且整点对齐**（小时存；日读由门禁 5 证）。
	type columnInfo struct {
		name string
		typ  string
	}
	cols, err := pool.Query(ctx,
		`SELECT column_name, data_type FROM information_schema.columns
		  WHERE table_schema = 'public' AND table_name = 'usage_org_group_hourly'
		  ORDER BY column_name`)
	require.NoError(t, err)
	columns := make([]columnInfo, 0, 12)
	for cols.Next() {
		var c columnInfo
		require.NoError(t, cols.Scan(&c.name, &c.typ))
		columns = append(columns, c)
	}
	require.NoError(t, cols.Err())
	cols.Close()
	names := make([]string, 0, len(columns))
	types := map[string]string{}
	for _, c := range columns {
		names = append(names, c.name)
		types[c.name] = c.typ
	}
	require.NotContains(t, names, "model", "组织小时桶不得含 model 维（K16-①：单桶 ≤2 维）")
	require.NotContains(t, names, "key_id", "高基数轴不得与组织桶相交（K16-②）")
	require.NotContains(t, names, "user_id", "高基数轴不得与组织桶相交（K16-②）")
	require.Subset(t, names, []string{"org_id", "bucket_time", "group_id", "request_count", "error_count", "cost"})
	require.Equal(t, "timestamp with time zone", types["bucket_time"],
		"组织切片写**小时**桶（K16-③「小时存、日读」）：timestamptz + 读侧合成日")
	for _, col := range []string{"org_id", "group_id"} {
		require.Contains(t, types[col], "bigint", "%s 必须是 bigint 实体 id", col)
	}
	var misaligned int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM usage_org_group_hourly WHERE bucket_time <> date_trunc('hour', bucket_time)`).
		Scan(&misaligned))
	require.Zero(t, misaligned, "bucket_time 必须恒为 UTC 整点（date_trunc('hour', …)）")

	var pkCols string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT string_agg(a.attname, ',' ORDER BY array_position(i.indkey, a.attnum))
		   FROM pg_index i
		   JOIN pg_class c ON c.oid = i.indrelid
		   JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = ANY(i.indkey)
		  WHERE c.relname = 'usage_org_group_hourly' AND i.indisprimary`).Scan(&pkCols))
	require.Equal(t, "org_id,bucket_time,group_id", pkCols,
		"唯一键 = (org_id, bucket_time, group_id)（K16 的维度预算 + 小时可覆盖）")
}

// —— 门禁 3：成本门（聚合输入范围必须 = [delFrom, delTo)，不许扩窗） ——

// TestOrgGroupHourlyAggregateWindowBounded round-1 修复的**成本门**：
// 一次 LoadAggRange/AggregateRange 的组织桶输入与写入范围必须恰是 `[delFrom, delTo)`。
//
// 变异（真红）：把 loader / DELETE 范围改回「窗口触达的整天」——窗口外的同小时行会
// 混进桶值、窗口外的小时会出现新桶行，本用例两处断言同时红。这正是旧日桶写法每轮
// 重算「今天 00:00 → now」的形态（288 轮/天 ≈ 240× 重复扫描），必须被门禁钉死。
func TestOrgGroupHourlyAggregateWindowBounded(t *testing.T) {
	ctx := context.Background()
	repos, pool := p5StatsDB(t)
	ensureP5SeedPartitions(t, repos, p5SeedDay)

	orgID, groupIDs := p5OrgAndGroups(t, repos, "p5-window", 1)
	groupID := groupIDs[0]
	hour := p5SeedDay.Add(9 * time.Hour)
	insert := func(rid string, at time.Time, cost int64) {
		_, err := pool.Exec(ctx, `INSERT INTO usage_logs
			(request_id, format, created_at, cost, billed, payer_kind, payer_id, group_id, model)
			VALUES ($1, 'openai-chat', $2::timestamptz, $3, TRUE, 'org', $4, $5, 'gpt-5')`,
			rid, at, cost, orgID, groupID)
		require.NoError(t, err)
	}
	// 窗口 = [hour+10m, hour+15m)。种子覆盖：窗口前一小时（当天更早，成本 7）、
	// 同小时窗口前（成本 100）、窗口内两行（成本 1+2）。
	insert("p5-win-prev-hour", hour.Add(-time.Hour), 7)
	insert("p5-win-same-hour-before", hour.Add(time.Minute), 100)
	insert("p5-win-inside-1", hour.Add(11*time.Minute), 1)
	insert("p5-win-inside-2", hour.Add(14*time.Minute), 2)

	from, to := hour.Add(10*time.Minute), hour.Add(15*time.Minute)
	cube, entity, orgGroup, _, err := repos.Stats.LoadAggRange(ctx, from, to)
	require.NoError(t, err)
	require.NoError(t, repos.Stats.AggregateRange(ctx, from, to, to, cube, entity, orgGroup))

	// ① 输入范围：loader 只应加载**窗口覆盖的那个小时桶**（`trunc_hour(from)`）。
	// 注意小时桶的桶界可以早于窗口下界（同一小时内的窗口，桶时间 = 该小时整点）——
	// 这不是扩窗；扩窗（旧日桶写法）会把当天更早的小时（08:00）也加载进来。
	require.Len(t, orgGroup, 1, "5 分钟窗口只应加载 1 个小时桶（扩窗会多出更早的小时桶）")
	require.Equal(t, utcHour(from), orgGroup[0].BucketTime.UTC(), "输入桶 = trunc_hour(from)")
	require.Equal(t, int64(2), orgGroup[0].RequestCount, "loader 只消费窗口内行（1+2，不含同小时窗口前的 100）")
	require.Equal(t, int64(3), orgGroup[0].Cost)

	// ② 写入范围：落库的桶时间同样必须落在 `[from, to)`（小时桶 = trunc_hour(from) 落在窗口内）。
	rows, err := pool.Query(ctx,
		`SELECT bucket_time, request_count, cost FROM usage_org_group_hourly
		  WHERE org_id = $1 ORDER BY bucket_time`, orgID)
	require.NoError(t, err)
	type hourlyRow struct {
		bucketTime time.Time
		requests   int64
		cost       int64
	}
	var got []hourlyRow
	for rows.Next() {
		var r hourlyRow
		require.NoError(t, rows.Scan(&r.bucketTime, &r.requests, &r.cost))
		got = append(got, r)
	}
	require.NoError(t, rows.Err())
	rows.Close()
	require.Len(t, got, 1, "5 分钟窗口只应写 1 个小时桶（扩窗会多出更早小时/第二日桶）")
	require.Equal(t, utcHour(from), got[0].bucketTime.UTC(), "桶时间 = trunc_hour(from)")

	// ③ 桶值只含窗口内行：2 个请求 / 成本 3（同小时窗口前的 100 + 前一小时的 7 不得混入）。
	require.Equal(t, int64(2), got[0].requests, "窗口外的同小时行不得混入（整日重算会把它加进来）")
	require.Equal(t, int64(3), got[0].cost, "窗口外的行不得混入（成本应是 1+2）")

	// ④ 与 cube/entity 同范围：三桶的桶时间集合一致（同一 `[delFrom,delTo)` 的小时桶）。
	// 比较用「窗口覆盖的整点区间」（`[trunc_hour(from), trunc_hour(to−1ns)+1h)`）——
	// 桶时间本身是整点，用窗口原值做 WHERE 会漏掉同小时内早于 from 的桶界。
	hFrom := utcHour(from)
	hTo := utcHour(to.Add(-time.Nanosecond)).Add(time.Hour)
	var cubeBuckets, entityBuckets []time.Time
	{
		q, err := pool.Query(ctx, `SELECT bucket_time FROM usage_stats WHERE bucket_time >= $1 AND bucket_time < $2 ORDER BY bucket_time`, hFrom, hTo)
		require.NoError(t, err)
		for q.Next() {
			var bt time.Time
			require.NoError(t, q.Scan(&bt))
			cubeBuckets = append(cubeBuckets, bt.UTC())
		}
		require.NoError(t, q.Err())
		q.Close()
		q, err = pool.Query(ctx, `SELECT DISTINCT bucket_time FROM usage_entity_stats WHERE bucket_time >= $1 AND bucket_time < $2 ORDER BY bucket_time`, hFrom, hTo)
		require.NoError(t, err)
		for q.Next() {
			var bt time.Time
			require.NoError(t, q.Scan(&bt))
			entityBuckets = append(entityBuckets, bt.UTC())
		}
		require.NoError(t, q.Err())
		q.Close()
	}
	require.Equal(t, []time.Time{hFrom}, cubeBuckets, "cube 已在同一窗口内写小时桶（既有模式）")
	require.Equal(t, []time.Time{hFrom}, entityBuckets, "entity 已在同一窗口内写小时桶（既有模式）")
	require.Equal(t, cubeBuckets, []time.Time{got[0].bucketTime.UTC()},
		"组织桶必须与 cube/entity 同范围（同一次重算窗口）")
}

// —— 门禁 4：幂等（重复聚合不翻倍） ——

// TestOrgGroupHourlyAggregateIdempotent 同一窗口重复聚合 ⇒ 行数与值都不变：
// 覆盖语义由「DELETE `[delFrom,delTo)` + INSERT ... ON CONFLICT DO UPDATE
// （= EXCLUDED.*）」保证（把 DO UPDATE 改成 `+ EXCLUDED` 累加，本用例立刻红）。
func TestOrgGroupHourlyAggregateIdempotent(t *testing.T) {
	ctx := context.Background()
	repos, pool := p5StatsDB(t)
	ensureP5SeedPartitions(t, repos, p5SeedDay)

	orgID, groupIDs := p5OrgAndGroups(t, repos, "p5-idem", 3)
	hour := p5SeedDay.Add(14 * time.Hour)
	_, err := pool.Exec(ctx, `INSERT INTO usage_logs
		(request_id, format, created_at, cost, billed, payer_kind, payer_id, group_id, model,
		 input_tokens, output_tokens, total_tokens)
		SELECT 'p5-idem-' || g, 'openai-chat', $1::timestamptz,
		       10, TRUE, 'org', $2, ($3::bigint[])[g], 'gpt-5', 3, 2, 5
		FROM generate_series(1, 3) AS g`, hour, orgID, groupIDs)
	require.NoError(t, err)

	from, to := hour, hour.Add(time.Hour)
	agg := func() {
		cube, entity, orgGroup, _, err := repos.Stats.LoadAggRange(ctx, from, to)
		require.NoError(t, err)
		require.NoError(t, repos.Stats.AggregateRange(ctx, from, to, to, cube, entity, orgGroup))
	}
	agg()
	read := func() (rows int, requests, cost int64) {
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*), COALESCE(sum(request_count), 0)::bigint, COALESCE(sum(cost), 0)::bigint
			   FROM usage_org_group_hourly WHERE org_id = $1`, orgID).Scan(&rows, &requests, &cost))
		return
	}
	rows1, req1, cost1 := read()
	require.Equal(t, 3, rows1)
	require.Equal(t, int64(3), req1)
	require.Equal(t, int64(30), cost1)

	// 形状门（与行为断言同一条用例）：幂等的**第二道**保障是 upsert 的覆盖语义
	// （`ON CONFLICT … DO UPDATE SET x = EXCLUDED.x`）。删掉 ON CONFLICT 或把
	// `= EXCLUDED` 改成 `+ EXCLUDED`（累加）都让本门禁红——行为路径里 DELETE 先清，
	// 单跑一次看不出差别，正是「靠行为断言抓不到」的那类漂移。
	require.Contains(t, orgGroupHourlyUpsert, "ON CONFLICT (org_id, bucket_time, group_id) DO UPDATE SET",
		"组织小时桶写入必须是唯一键上的覆盖 upsert（幂等第二道保障）")
	require.NotContains(t, orgGroupHourlyUpsert, "+ EXCLUDED",
		"覆盖写不得累加：+ EXCLUDED 会让重放翻倍（幂等门）")
	require.Contains(t, orgGroupHourlyUpsert, "request_count = EXCLUDED.request_count")
	require.Contains(t, orgGroupHourlyUpsert, "cost = EXCLUDED.cost")

	agg() // 重复聚合同一窗口（重放/重算路径）
	rows2, req2, cost2 := read()
	require.Equal(t, rows1, rows2, "重复聚合行数必须不变")
	require.Equal(t, req1, req2, "重复聚合值不得翻倍（DO UPDATE 是覆盖，不是累加）")
	require.Equal(t, cost1, cost2)
}

// —— 门禁 5：读侧把小时桶合成 UTC 日（K16-③ 的另一半） ——

// TestOrgUsageByGroupFoldsUTCDays 直插小时桶 ⇒ 读面按 UTC 日合成（**仅 `group_id=`
// 模式**；F2 有界读面的可选模式）：
//   - 24 个小时桶 → 1 个日行，值 = 24 桶之和（读时对 ≤24 个桶求和）；
//   - 跨日两行；窗口谓词写在小时间列上（半开区间 `[from,to)`）；
//   - **默认模式（无 group_id）不返日行**——只回按组聚合的窗口汇总（≤100 行）。
func TestOrgUsageByGroupFoldsUTCDays(t *testing.T) {
	ctx := context.Background()
	repos, pool := p5StatsDB(t)
	orgID, groupIDs := p5OrgAndGroups(t, repos, "p5-fold", 2)
	g1, g2 := groupIDs[0], groupIDs[1]
	dayA := p5SeedDay
	dayB := dayA.AddDate(0, 0, 1)
	// F1 起本表按天分区：直插桶行前必须建 dayA/dayB 两个日分区（bootstrap 从 now
	// 起 1 天，所以传 dayA 即覆盖 dayA 与 dayB）。
	require.NoError(t, repos.EnsureUsageOrgGroupPartitioned(ctx, dayA))

	insert := func(at time.Time, groupID, req, cost int64) {
		_, err := pool.Exec(ctx, `INSERT INTO usage_org_group_hourly
			(org_id, bucket_time, group_id, request_count, error_count,
			 input_tokens, output_tokens, total_tokens, cost)
			VALUES ($1, $2::timestamptz, $3, $4, 0, 10, 1, 11, $5)`,
			orgID, at, groupID, req, cost)
		require.NoError(t, err)
	}
	// 日 A：组 1 的 24 个小时桶（每个 1 请求 / 成本 2）+ 组 2 的正午一个桶（5 请求 / 成本 5）。
	for h := 0; h < 24; h++ {
		insert(dayA.Add(time.Duration(h)*time.Hour), g1, 1, 2)
	}
	insert(dayA.Add(12*time.Hour), g2, 5, 5)
	// 日 B：组 1 一个桶（7 请求 / 成本 7）。
	insert(dayB.Add(time.Hour), g1, 7, 7)

	// —— 可选模式（?group_id=g1）：该组的按日序列（24 个小时桶折成 1 行/天） ——
	daily, groups, _, err := repos.Stats.OrgUsageByGroup(ctx, orgID, dayA, dayB.AddDate(0, 0, 1), g1)
	require.NoError(t, err)
	require.Len(t, daily, 2, "组 1 的日 A/日 B 各一行（24 个小时桶折成 1 行）")
	require.True(t, daily[0].Day.Equal(dayA), "日行按 UTC 日界：%v", daily[0].Day)
	require.Equal(t, g1, daily[0].GroupID)
	require.Equal(t, int64(24), daily[0].Requests, "读时对 24 个小时桶求和")
	require.Equal(t, int64(48), daily[0].Cost)
	require.Equal(t, int64(264), daily[0].TotalTokens, "11 tokens × 24 个小时桶")
	require.True(t, daily[1].Day.Equal(dayB))
	require.Equal(t, int64(7), daily[1].Requests)
	// group_id 模式只回该组一行窗口汇总（由同一份日行折叠）。
	require.Len(t, groups, 1, "group_id 模式只回该组一行汇总")
	require.Equal(t, g1, groups[0].GroupID)
	require.Equal(t, int64(31), groups[0].Requests, "组 1 窗口汇总 = 24 + 7")
	require.Equal(t, int64(55), groups[0].Cost)

	// —— 默认模式（groupID=0）：只回按组窗口汇总，**不返日行**（F2 禁天×组全交叉） ——
	defaultDaily, defaultGroups, _, err := repos.Stats.OrgUsageByGroup(ctx, orgID, dayA, dayB.AddDate(0, 0, 1), 0)
	require.NoError(t, err)
	require.Empty(t, defaultDaily, "默认模式不得返回「天 × 组」全交叉（daily 恒空）")
	require.Len(t, defaultGroups, 2, "默认模式按组聚合：组 1 + 组 2（≤100 行）")
	byGroup := map[int64]domain.OrgUsageGroup{}
	for _, g := range defaultGroups {
		byGroup[g.GroupID] = g
	}
	require.Equal(t, int64(31), byGroup[g1].Requests)
	require.Equal(t, int64(55), byGroup[g1].Cost)
	require.Equal(t, int64(5), byGroup[g2].Requests)
	require.NotContains(t, byGroup, int64(0), "未分组（group_id IS NULL）不进 by-group；不存在 0 号组")

	// 半开窗口（可选模式）：只看日 A 13:00 之后 ⇒ 小时桶 13..23（11 行）+ 日 B 的 7。
	from := dayA.Add(13 * time.Hour)
	daily, _, _, err = repos.Stats.OrgUsageByGroup(ctx, orgID, from, dayB.AddDate(0, 0, 1), g1)
	require.NoError(t, err)
	require.Len(t, daily, 2)
	require.Equal(t, int64(11), daily[0].Requests, "窗口过滤写在 bucket_time 原列上（11 个小时桶）")
	require.Equal(t, int64(22), daily[0].Cost)
	require.Equal(t, int64(7), daily[1].Requests)

	// 空窗口 ⇒ 空数组（不是错误；K18 空数据按空数据渲染），两种模式一致。
	daily, groups, _, err = repos.Stats.OrgUsageByGroup(ctx, orgID, dayB.AddDate(0, 0, 2), dayB.AddDate(0, 0, 3), g1)
	require.NoError(t, err)
	require.Empty(t, daily)
	require.Empty(t, groups)
	daily, groups, _, err = repos.Stats.OrgUsageByGroup(ctx, orgID, dayB.AddDate(0, 0, 2), dayB.AddDate(0, 0, 3), 0)
	require.NoError(t, err)
	require.Empty(t, daily)
	require.Empty(t, groups)
}

// TestOrgUsageByGroupReadSurfaceBounded（F2 门禁）造 **100 组 × 180 天**的真实桶行
// （每小时每组件 1 行 = 18,000 行；若读面回到「天 × 组全交叉」就是 18,000 行 / ≈2.3MB，
// 正是裁决实测的病态形态），断言：
//
//   - **默认响应行数 ≤100**（按组聚合；行数上界来自 PUT group-assignments 的结构性
//     上限，另加防御性 LIMIT domain.OrgMaxGroups）；
//   - 默认模式 daily 恒空（**不得**返回天×组全交叉）；
//   - `group_id=` 模式 ≤ 窗口覆盖的 UTC 日数（本用例窗口对齐 180 天 ⇒ ≤180 行），
//     且每行都是该组；
//   - 组数 = 100（100 个真实分组都有桶行）。
//
// 变异（把默认读面改回全交叉 / 忽略 group_id）⇒ 本用例红：默认 daily 非空、或
// group_id 模式出现别的组 / 行数超界。
func TestOrgUsageByGroupReadSurfaceBounded(t *testing.T) {
	ctx := context.Background()
	repos, pool := p5StatsDB(t)

	const groups = 100
	const days = 180
	orgID, groupIDs := p5OrgAndGroups(t, repos, "p5-bounded", groups)
	dayA := p5SeedDay
	// 180 个日分区（F1 起按天分区；一次性预建 [dayA, dayA+179d]）。
	require.NoError(t, repos.EnsureUsageOrgGroupPartitions(ctx, dayA, dayA.AddDate(0, 0, days-1)))

	// 100 组 × 180 天 × 1 个小时桶（12:00 UTC）= 18,000 行真实桶行。
	_, err := pool.Exec(ctx, `INSERT INTO usage_org_group_hourly
		(org_id, bucket_time, group_id, request_count, error_count,
		 input_tokens, output_tokens, total_tokens, cost)
		SELECT $1::bigint,
		       $2::timestamptz + (d || ' days')::interval + interval '12 hours',
		       ($3::bigint[])[g], 1, 0, 10, 1, 11, 2
		FROM generate_series(1, $4::int) AS g, generate_series(0, $5::int - 1) AS d`,
		orgID, dayA, groupIDs, groups, days)
	require.NoError(t, err)
	var total int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM usage_org_group_hourly WHERE org_id = $1`, orgID).Scan(&total))
	require.Equal(t, groups*days, total, "种子 = 100 组 × 180 天（每小时桶一行）")

	from, to := dayA, dayA.AddDate(0, 0, days) // 对齐 180×24h 窗口
	// —— 默认模式：按组聚合 ≤100 行、daily 恒空 ——
	daily, byGroup, _, err := repos.Stats.OrgUsageByGroup(ctx, orgID, from, to, 0)
	require.NoError(t, err)
	require.Empty(t, daily, "F2：默认读面不得返回「天 × 组」全交叉（否则 = %d 行 / 2.3MB）", groups*days)
	require.LessOrEqual(t, len(byGroup), 100, "F2：默认响应行数 ≤100（按组聚合）")
	require.Len(t, byGroup, groups, "100 个真实分组都应有窗口汇总")
	for _, g := range byGroup {
		require.Equal(t, int64(days), g.Requests, "每组窗口汇总 = 180 天 × 1 请求")
		require.Equal(t, int64(days*2), g.Cost)
	}

	// —— 可选模式（?group_id=g1）：该组按天序列 ≤ 窗口日数（180），每行都是该组 ——
	target := groupIDs[0]
	groupDaily, groupAgg, _, err := repos.Stats.OrgUsageByGroup(ctx, orgID, from, to, target)
	require.NoError(t, err)
	require.LessOrEqual(t, len(groupDaily), days, "F2：group_id 模式行数 ≤ 窗口覆盖的 UTC 日数（%d）", days)
	require.Len(t, groupDaily, days, "该组 180 天每天一行")
	require.Len(t, groupAgg, 1, "group_id 模式只回该组一行汇总")
	require.Equal(t, target, groupAgg[0].GroupID)
	for _, row := range groupDaily {
		require.Equal(t, target, row.GroupID, "group_id 模式不得混入其它分组")
	}
	// 未指定/不存在的组 ⇒ 空（不扫全表）。
	emptyDaily, emptyAgg, _, err := repos.Stats.OrgUsageByGroup(ctx, orgID, from, to, 999999)
	require.NoError(t, err)
	require.Empty(t, emptyDaily)
	require.Empty(t, emptyAgg)
}

// —— 门禁 7：未分组请求的语义边界（by-group 只覆盖 group_id IS NOT NULL） ——

// TestOrgGroupHourlyExcludesUngrouped 契约事实（0020 迁移头 / openapi / 读侧注释）：
//
//   - 未分组请求（`usage_logs.group_id IS NULL`）**不进** by-group 桶；
//   - 未分组请求**仍进**组织总量与按模型（`usage_entity_stats` 的 entity_type='org'）；
//   - 写侧 `AND group_id IS NOT NULL` 是该边界的**唯一实现**；不 COALESCE 成 0
//     （0 不是真实分组，且本表 `group_id → groups(id)` 外键会拒绝 0）。
//
// 变异（删 `group_id IS NOT NULL` / 改成 COALESCE(group_id,0)）⇒ 本用例红：
// 未分组行被塞进桶 ⇒ 整轮聚合 23503/23502 回滚（AggregateRange 报错），或桶里出现
// 0 号组（断言同时覆盖两种形态）。既有 P5 桶门禁的夹具全部只造真实分组行，看不到
// 这条边界（裁决 probes §2-② 的变异证据）。
func TestOrgGroupHourlyExcludesUngrouped(t *testing.T) {
	ctx := context.Background()
	repos, pool := p5StatsDB(t)
	ensureP5SeedPartitions(t, repos, p5SeedDay)
	orgID, groupIDs := p5OrgAndGroups(t, repos, "p5-ungrouped", 1)
	groupID := groupIDs[0]
	hour := p5SeedDay.Add(10 * time.Hour)

	// 同一小时、同一组织：一行有分组（100）、一行**未分组**（group_id IS NULL，50）。
	// 两行都是组织付款（payer）⇒ 都应进组织总量；只有有分组的那行进 by-group 桶。
	insert := func(rid string, group *int64, cost int64) {
		_, err := pool.Exec(ctx, `INSERT INTO usage_logs
			(request_id, format, created_at, cost, billed, payer_kind, payer_id, group_id, model,
			 input_tokens, output_tokens, total_tokens)
			VALUES ($1, 'openai-chat', $2::timestamptz, $3, TRUE, 'org', $4, $5, 'gpt-5', 10, 1, 11)`,
			rid, hour, cost, orgID, group)
		require.NoError(t, err)
	}
	insert("p5-ungrouped-grouped", &groupID, 100)
	insert("p5-ungrouped-null", nil, 50) // group_id = NULL（未分组请求）

	from, to := p5SeedDay, p5SeedDay.AddDate(0, 0, 1)
	cube, entity, orgGroup, _, err := repos.Stats.LoadAggRange(ctx, from, to)
	require.NoError(t, err)
	// 写侧不得因未分组行报错（删 group_id IS NOT NULL 时这里会是 23503/23502 回滚）。
	require.NoError(t, repos.Stats.AggregateRange(ctx, from, to, to, cube, entity, orgGroup),
		"未分组请求不得让写侧聚合整轮回滚（group_id IS NOT NULL 的语义边界）")

	// ① by-group 桶：只有真实分组那一行（1 行 × 1 小时），没有 0 号组/未分组桶。
	rows, err := pool.Query(ctx, `SELECT group_id, request_count, cost FROM usage_org_group_hourly
		WHERE org_id = $1 ORDER BY group_id`, orgID)
	require.NoError(t, err)
	type bucketRow struct {
		groupID  int64
		requests int64
		cost     int64
	}
	var buckets []bucketRow
	for rows.Next() {
		var b bucketRow
		require.NoError(t, rows.Scan(&b.groupID, &b.requests, &b.cost))
		buckets = append(buckets, b)
	}
	require.NoError(t, rows.Err())
	rows.Close()
	require.Len(t, buckets, 1, "by-group 桶只收有分组的行（未分组请求不进）")
	require.Equal(t, groupID, buckets[0].groupID, "桶里的组 id 必须是真实分组（不 COALESCE 成 0）")
	require.Equal(t, int64(1), buckets[0].requests)
	require.Equal(t, int64(100), buckets[0].cost, "未分组的 50 不得混进该组桶")

	// ② 组织总量 / 按模型：两行都在（未分组请求不丢账）。
	daily, models, err := repos.Stats.OrgUsageByDayAndModel(ctx, orgID, from, to, "")
	require.NoError(t, err)
	require.Len(t, daily, 1)
	require.Equal(t, int64(2), daily[0].Requests, "未分组请求仍计入组织总量（1 有分组 + 1 未分组）")
	require.Equal(t, int64(150), daily[0].Cost, "100 + 50 都要进总量")
	require.Len(t, models, 1)
	require.Equal(t, int64(150), models[0].Cost, "未分组请求仍计入按模型")

	// ③ by-group 读面：默认模式只有 1 个组（未分组不出现在按分组切片里）。
	dayRows, byGroup, _, err := repos.Stats.OrgUsageByGroup(ctx, orgID, from, to, 0)
	require.NoError(t, err)
	require.Empty(t, dayRows)
	require.Len(t, byGroup, 1)
	require.Equal(t, groupID, byGroup[0].GroupID)
	require.Equal(t, int64(100), byGroup[0].Cost)
	require.NotContains(t, map[int64]struct{}{byGroup[0].GroupID: {}}, int64(0), "不存在 0 号组")
}

// —— 门禁 9：桶表维度白名单（防未来加维度爆炸） ——

// orgGroupHourlyColumnWhitelist 组织小时桶的**逐字列白名单**（顺序 = 建表列序）。
//
// K16 的维度预算是「单桶 ≤2 维 + 禁三维交叉」：本表的维度只有 org × group（+时间桶），
// 因此列集必须**恰是**这 10 列。新增任何列（尤其 `model`/`user_id`/`key_id`）都意味着
// 一次维度变更，必须经过 spec 裁决而不是「顺手加一列」——本门禁把它变成机械判据。
var orgGroupHourlyColumnWhitelist = []string{
	"org_id", "bucket_time", "group_id",
	"request_count", "error_count", "cost",
	"input_tokens", "output_tokens", "total_tokens", "updated_at",
}

// TestOrgGroupHourlyDimensionWhitelist（F5）桶表维度白名单门：
//
//  1. **bootstrap 事实源**（`usageOrgGroupHourlyColumnDefs`）逐字 == 白名单（加列即红）；
//  2. **真库列集**（information_schema，按 ordinal）逐字 == 白名单（迁移与自举任一侧
//     加列即红——0020 的 DDL 由 migrate 包逐字冻结，本门补的是「真实形状」）；
//  3. **PK 逐字** = (org_id, bucket_time, group_id)（改 PK = 改唯一键/upsert 契约）；
//  4. **不存在 `(org, model, group)` 交叉桶**：扫 public 下所有基表，任何一张表同时
//     拥有 `group_id` + `model` + 组织维度列（`org_id`/`payer_id`）即红——这是 K16-①
//     三维交叉的唯一机械判据（新增 0021 建交叉表同样会红，不止本表加列）；
//  5. 既有两套桶不得被扩维：`usage_stats` 无 org/payer 列、`usage_entity_stats` 无
//     group 列（否则「组织×分组」会被塞进既有桶）。
//
// 变异（给本表加 `model` 列）⇒ ①②③ 同时红；变异（新开一张 org×model×group 桶表）⇒
// ④ 红。这就是 perf 裁决 §4 指出的「现有门禁只钉当前形状、没有允许清单」的补丁。
func TestOrgGroupHourlyDimensionWhitelist(t *testing.T) {
	// ① 静态：bootstrap 事实源（建表输入）逐字白名单（ddlColumnNames 返回排序后的列集）。
	source := ddlColumnNames(strings.Join(usageOrgGroupHourlyColumnDefs, "\n"))
	require.ElementsMatch(t, orgGroupHourlyColumnWhitelist, source,
		"F5：组织小时桶的列集是**白名单**（K16 维度预算）——新增/改名/改序都要过 spec 裁决")
	require.Len(t, source, len(orgGroupHourlyColumnWhitelist), "F5：列数不得变（重复列也算违规）")

	// ②③ 真库：列集按 ordinal 逐字一致 + PK 逐字一致。
	ctx := context.Background()
	_, pool := p5StatsDB(t)
	rows, err := pool.Query(ctx, `SELECT column_name FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'usage_org_group_hourly'
		ORDER BY ordinal_position`)
	require.NoError(t, err)
	var dbCols []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		dbCols = append(dbCols, name)
	}
	require.NoError(t, rows.Err())
	rows.Close()
	require.Equal(t, orgGroupHourlyColumnWhitelist, dbCols,
		"F5：真实库的列集必须与白名单逐字一致（迁移/自举任一侧加列即红）")

	var pkCols string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT string_agg(a.attname, ',' ORDER BY array_position(i.indkey, a.attnum))
		   FROM pg_index i
		   JOIN pg_class c ON c.oid = i.indrelid
		   JOIN pg_namespace n ON n.oid = c.relnamespace
		   JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = ANY(i.indkey)
		  WHERE n.nspname = 'public' AND c.relname = 'usage_org_group_hourly' AND i.indisprimary`).Scan(&pkCols))
	require.Equal(t, "org_id,bucket_time,group_id", pkCols,
		"F5：PK 逐字钉死 (org_id, bucket_time, group_id)——改 PK 等于改 upsert/覆盖写契约")

	// ④ 全库扫描：不存在 `(org, model, group)` 交叉桶（K16-① 的机械判据）。
	type tableColumns struct {
		table string
		cols  []string
	}
	trow, err := pool.Query(ctx, `SELECT c.relname,
		       array_agg(a.attname ORDER BY a.attnum)::text[]
		  FROM pg_class c
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		  JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		 WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND NOT c.relispartition
		 GROUP BY c.relname
		 ORDER BY c.relname`)
	require.NoError(t, err)
	tables := make([]tableColumns, 0, 64)
	for trow.Next() {
		var tc tableColumns
		require.NoError(t, trow.Scan(&tc.table, &tc.cols))
		tables = append(tables, tc)
	}
	require.NoError(t, trow.Err())
	trow.Close()
	require.NotEmpty(t, tables, "扫描面非空（门禁不得是空话）")
	// 明细表**不是**聚合桶：K16 的维度预算约束的是「桶」（离线的、被报表读的聚合面），
	// `usage_logs` 是唯一写点承载的原始明细（payer/group/model 都是它的输入列），
	// 把它算进「交叉桶」是判据错位。除此之外**任何**表同时具备三维即红。
	detailTables := map[string]string{
		"usage_logs": "raw usage detail (write-side source; not an aggregation bucket)",
	}
	colSet := func(cols []string) map[string]bool {
		m := make(map[string]bool, len(cols))
		for _, c := range cols {
			m[c] = true
		}
		return m
	}
	for _, tc := range tables {
		if why, ok := detailTables[tc.table]; ok {
			require.NotEmpty(t, why, "豁免项必须带理由")
			continue
		}
		cols := colSet(tc.cols)
		hasOrgDim := cols["org_id"] || cols["payer_id"]
		if hasOrgDim && cols["group_id"] && cols["model"] {
			t.Fatalf("F5：表 %s 同时拥有 组织维度 + group_id + model = K16-① 禁止的 (org, model, group) 三维交叉桶（列：%v）",
				tc.table, tc.cols)
		}
	}
	// ⑤ 既有桶不得扩维（反向锚：新交叉桶也不许借道既有表）。
	byTable := map[string]map[string]bool{}
	for _, tc := range tables {
		byTable[tc.table] = colSet(tc.cols)
	}
	require.False(t, byTable["usage_stats"]["org_id"] || byTable["usage_stats"]["payer_id"],
		"F5：平台桶 usage_stats 不得引入组织维度（同桶 ≤2 维，K16-②）")
	require.False(t, byTable["usage_entity_stats"]["group_id"],
		"F5：实体桶 usage_entity_stats 不得引入 group 维度（否则 (org,group) 会借道实体轴）")
}

// —— 门禁 6：EXPLAIN（分区裁剪 + relation 集不含 usage_logs）——

// reportPlanNode EXPLAIN JSON 计划节点（只取本门断言的字段）。
type reportPlanNode struct {
	NodeType     string            `json:"Node Type"`
	RelationName string            `json:"Relation Name"`
	IndexName    string            `json:"Index Name"`
	Plans        []*reportPlanNode `json:"Plans"`
}

func walkReportPlan(n *reportPlanNode, visit func(*reportPlanNode)) {
	if n == nil {
		return
	}
	visit(n)
	for _, c := range n.Plans {
		walkReportPlan(c, visit)
	}
}

// explainRelations 跑 `EXPLAIN (FORMAT JSON) <sql>` 并返回计划里出现的 relation 名
// （排序去重）+ 原文（失败时贴给人看）。
func explainRelations(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) ([]string, string) {
	t.Helper()
	var planJSON string
	require.NoError(t, pool.QueryRow(context.Background(), `EXPLAIN (FORMAT JSON) `+sql, args...).Scan(&planJSON))
	var plan []struct {
		Plan *reportPlanNode `json:"Plan"`
	}
	require.NoError(t, json.Unmarshal([]byte(planJSON), &plan))
	require.Len(t, plan, 1)
	var rels []string
	walkReportPlan(plan[0].Plan, func(n *reportPlanNode) {
		if n.RelationName != "" {
			rels = append(rels, n.RelationName)
		}
	})
	sort.Strings(rels)
	return rels, planJSON
}

// TestOrgUsageReportPlanUsesEntityStatsPartitions 报表 SQL 的计划：
//   - 组织用量（entity 桶）relation 集只有 usage_entity_stats 的**分区**（不出现
//     usage_logs / err_logs）；窗口外的分区被裁掉（bucket_time 上下界下推到分区键）；
//   - by-group 报表 relation 集只有 `usage_org_group_hourly` 的**日分区**
//     （P5 F1 起该表按 bucket_time 按天分区；不出现 usage_logs），且窗口谓词把
//     窗口外的日分区裁掉。
func TestOrgUsageReportPlanUsesEntityStatsPartitions(t *testing.T) {
	ctx := context.Background()
	repos, pool := p5StatsDB(t)
	// 两个日分区：种子日与 +2 天（窗口只覆盖种子日 ⇒ 另一张必须被裁掉）。
	require.NoError(t, repos.EnsureUsageEntityStatsPartitioned(ctx, p5SeedDay))
	require.NoError(t, repos.EnsureUsageEntityStatsPartitioned(ctx, p5SeedDay.AddDate(0, 0, 2)))
	// usage_org_group_hourly 同日分区（F1 起按天分区）：种子日 + 窗口外两天。
	require.NoError(t, repos.EnsureUsageOrgGroupPartitioned(ctx, p5SeedDay))
	require.NoError(t, repos.EnsureUsageOrgGroupPartitions(ctx, p5SeedDay.AddDate(0, 0, 2), p5SeedDay.AddDate(0, 0, 3)))

	const orgID = int64(4242)
	from, to := p5SeedDay.Add(time.Hour), p5SeedDay.Add(2*time.Hour)
	rels, planJSON := explainRelations(t, pool, orgUsageByDayModelSQL, from, to, statEntityOrg, orgID)

	inWindow := "usage_entity_stats_" + p5SeedDay.Format("20060102")
	outWindow := "usage_entity_stats_" + p5SeedDay.AddDate(0, 0, 2).Format("20060102")
	for _, rel := range rels {
		require.NotContains(t, rel, "usage_logs",
			"K15：组织报表计划不得出现 usage_logs（计划：%s）", planJSON)
		require.NotContains(t, rel, "err_logs",
			"组织报表只读 usage_entity_stats 的 org 桶（计划：%s）", planJSON)
	}
	require.Contains(t, rels, inWindow, "窗口内的日分区必须出现在计划里（计划：%s）", planJSON)
	require.NotContains(t, rels, outWindow,
		"bucket_time 上下界必须下推到分区键：窗口外的分区不得被扫（计划：%s）", planJSON)

	// by-group 报表读的是**按天分区**的组织小时桶父表——两个读面（默认按组聚合 /
	// ?group_id= 的按日序列）的计划都只会出现窗口内的日分区（P5 F1：分区裁剪同样由
	// bucket_time 谓词承担），不出现 usage_logs。
	inWindowGroup := "usage_org_group_hourly_" + p5SeedDay.Format("20060102")
	outWindowGroup := "usage_org_group_hourly_" + p5SeedDay.AddDate(0, 0, 2).Format("20060102")
	for name, tc := range map[string]struct {
		sql  string
		args []any
	}{
		"默认按组聚合":        {sql: orgUsageByGroupAggSQL, args: []any{orgID, p5SeedDay, p5SeedDay.AddDate(0, 0, 1)}},
		"group_id 按日序列": {sql: orgUsageByGroupDaySQL, args: []any{orgID, p5SeedDay, p5SeedDay.AddDate(0, 0, 1), int64(1)}},
	} {
		groupRels, groupPlan := explainRelations(t, pool, tc.sql, tc.args...)
		require.NotEmpty(t, groupRels, "%s 的计划必须触达至少一个分区（计划：%s）", name, groupPlan)
		require.Contains(t, groupRels, inWindowGroup,
			"%s：窗口内的组织桶日分区必须出现在计划里（计划：%s）", name, groupPlan)
		for _, rel := range groupRels {
			require.True(t, strings.HasPrefix(rel, "usage_org_group_hourly"),
				"%s：by-group 报表只读 usage_org_group_hourly 的分区，got %q（计划：%s）", name, rel, groupPlan)
			require.NotContains(t, rel, "usage_logs", "K15：by-group 计划不得出现 usage_logs（计划：%s）", groupPlan)
		}
		require.NotContains(t, groupRels, outWindowGroup,
			"%s：窗口外的组织桶日分区必须被裁掉（计划：%s）", name, groupPlan)
	}

	// user key 桶：同样只读 usage_entity_stats 分区。
	keyRels, keyPlan := explainRelations(t, pool, userKeyUsageByDaySQL, from, to, statEntityKey, []int64{1, 2})
	for _, rel := range keyRels {
		require.True(t, strings.HasPrefix(rel, "usage_entity_stats"),
			"K15：key 用量报表只读 usage_entity_stats 分区，got %q（计划：%s）", rel, keyPlan)
	}
}

// 确保 domain 桶类型在编译期与写侧同形（防有人改字段后测试静默失联）。
var _ = domain.OrgGroupHourlyBucket{}
