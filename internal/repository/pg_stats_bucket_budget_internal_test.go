// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// pg_stats_bucket_budget_internal_test.go P5 整支设计评审（2026-12-12）G2 的**结构门**：
// 「下一个人加一个维度」不再靠人记得 K16，而是被机器账单挡住。
//
// # 为什么需要它（形状 denylist 的洞）
//
// 修复轮留下的 `TestOrgGroupHourlyDimensionWhitelist` 钉的是**已发生过的爆炸形状**
// （本表列白名单 + 全库禁止 (org,model,group) 三元组）。设计评审 §1.2 的矩阵实测：
// 新开 `(org,model,key)` 桶、给 `usage_stats` 加 `user_id`、给 `usage_entity_stats`
// 加 `key_id` 这三类改动**三条既有门全绿**——因为它们的判据是具体列三元组，不是
// 「维度预算」。
//
// 本门把 K16 的一般性契约变成事实（**真库扫描 + 纯函数判定**）：
//
//  1. **桶表允许清单**：`public` 下所有桶表必须登记在 `statsBucketAllowlist`
//     （检测规则：有 `bucket_time` 列，或表名匹配 `usage_*_(stats|hourly|bucket)`）。
//     未登记 ⇒ 红——新增桶表必须走一次「登记维度预算 + 基数用例」的评审；
//  2. **维度预算（K16-①）**：每张桶表的业务维度 = 列 − 系统列（代理键/时间桶/审计
//     时刻）− 度量白名单；`entity_type+entity_id` 算**一个**复合维度；任一表业务维度
//     数 ≤ 2（时间桶不算维度）；
//  3. **高基数互交（K16-②）**：`user_id` / `key_id` / `entity_id`（含复合实体轴）
//     同表至多出现**一个**；
//  4. **基数用例注册（K16-④）**：每条登记必须有 `CardinalityTest`，且该测试函数
//     必须真实存在于本包测试源码**且源码提到本表名**（防空头登记）；
//  5. **列必须被分类**：既不在系统列、也不在度量白名单、也不在登记维度里的列 ⇒ 红
//     （新增度量列 = 往度量白名单加一行；新增维度列 = 必须先过 K16 预算）。
//
// # 设计成「新增合法切片只加登记行」
//
// - 在既有桶上新增一个读切片（报表/端点）：**零改动**（本门只管桶的形状）；
// - 新增一张合法桶表：在 `statsBucketAllowlist` 加一条（维度集 + 基数用例名），
//   并给该表写基数上界用例——两处都是显式登记，不是散落的形状断言；
// - 给既有桶加一个**度量**列：往 `statsBucketMeasureColumns` 加一行（度量开放）；
// - 加一个**维度**列：先过 spec/K16 裁决，再改登记 + 基数用例（本门会同时红掉
//   未登记与维度预算两侧）。
//
// # 反例（本文件 `TestStatsBucketDimensionBudgetMutations` 常驻证明，报告里也有
// 真库 DDL 注入的红绿输出）
//
//   - 新开 `(org, model, key)` 桶 ⇒ 未登记 + 3 维 + 高基数互交，三种违规；
//   - 给 `usage_stats` 加 `user_id` ⇒ 3 维 + 未分类列；
//   - 给 `usage_entity_stats` 加 `key_id` ⇒ 3 维 + 高基数互交（entity_id × key_id）。
//
// 与既有门的分工：本文件是**通用预算**；`TestOrgGroupHourlyDimensionWhitelist` 继续
// 钉住 `usage_org_group_hourly` 的逐字列集/PK（更严的局部冻结，二者互补不重复）。

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// statsBucketSystemColumns 非业务维度的结构列：代理键 / 时间桶（K16 明确不计入
// 维度预算）/ 审计时刻。**新增结构列要显式登记**——刻意摩擦，防止借结构列名义加维度。
var statsBucketSystemColumns = map[string]string{
	"id":          "surrogate key（代理键；不是维度）",
	"bucket_time": "time bucket（K16：时间桶不算业务维度）",
	"updated_at":  "audit timestamp（覆盖写时刻；不是维度）",
}

// statsBucketMeasureColumns 度量列白名单（**开放集**：桶的度量可以增列，但必须显式
// 登记——否则会被当成未分类维度拦下）。键 = 列名，值 = 口径说明。
var statsBucketMeasureColumns = map[string]string{
	"request_count":         "请求数",
	"error_count":           "错误数",
	"call_count":            "按次调用（图片张数 / search=1）",
	"input_tokens":          "输入 tokens",
	"output_tokens":         "输出 tokens",
	"total_tokens":          "总 tokens",
	"cache_read_tokens":     "缓存读 tokens",
	"cache_creation_tokens": "缓存写 tokens",
	"cost":                  "计费成本（毫分）",
	"raw_cost":              "乘倍率前成本（毫分）",
	"ttft_total_ms":         "TTFT 累计毫秒",
	"ttft_count":            "TTFT 样本数",
	"ttft_max_ms":           "TTFT 最大值毫秒",
	"ttft_hist":             "TTFT 10 档直方图（PG bigint[]）",
}

// statsBucketCompositeDims 复合维度：`entity_type + entity_id` 是**一个**业务维度
// （K16-① 的「实体轴」；拆成两维会把 2 维预算算成 3 维，也会把高基数互交判错）。
var statsBucketCompositeDims = map[string][]string{
	"entity_type+entity_id": {"entity_type", "entity_id"},
}

// statsBucketHighCardinalityDims 高基数维度（万级）：K16-② 禁止同表互交。
// 复合实体轴的基数是 `entity_id`（entity_type 只是它的类型标签）——所以复合维度名
// 本身也登记在高基数集里。
var statsBucketHighCardinalityDims = map[string]bool{
	"user_id":               true,
	"key_id":                true,
	"entity_id":             true,
	"entity_type+entity_id": true,
}

// statsBucketTable 一张桶表的登记项。
type statsBucketTable struct {
	// Dims 业务维度集（复合维度写 `statsBucketCompositeDims` 的键名；顺序无关）。
	Dims []string
	// CardinalityTest 断言本表基数上界的**测试函数名**（必须真实存在于本包测试源码，
	// 且源码提到本表名——K16-④ 从散文变成事实）。
	CardinalityTest string
	// Bound 基数上界口径（人读；机器判据在 CardinalityTest 里）。
	Bound string
}

// statsBucketAllowlist **桶表允许清单**（全库唯一事实源）：新增桶表必须在这里登记
// 维度集 + 基数用例，否则 TestStatsBucketDimensionBudget 红。
var statsBucketAllowlist = map[string]statsBucketTable{
	// 平台 cube：维度 = group × model（hour 不计）。v2 瘦身删掉了 user_id 等四列，
	// 正是 K16-② 的一次历史落地；本登记防它被加回来。
	"usage_stats": {
		Dims:            []string{"group_id", "model"},
		CardinalityTest: "TestOrgStatsBucketCardinalityBound",
		Bound:           "活跃 (group,model) 组合 × 24 × 天数（≤100 组 × 模型数 × 24 × stats_retention_days）",
	},
	// 实体卷积桶：维度 = 实体轴（entity_type+entity_id 复合）+ model。
	"usage_entity_stats": {
		Dims:            []string{"entity_type+entity_id", "model"},
		CardinalityTest: "TestOrgStatsBucketCardinalityBound",
		Bound:           "活跃实体数 × 模型数 × 24 × 天数（entity_type ∈ account|user|key|org）",
	},
	// P5 新桶：维度 = org × group（小时桶、按天分区；日粒度读时合成）。
	"usage_org_group_hourly": {
		Dims:            []string{"org_id", "group_id"},
		CardinalityTest: "TestOrgStatsBucketCardinalityBound",
		Bound:           "活跃 (org,group) 组合 × 24 × 天数（≤100 组/组织）",
	},
}

// statsBucketNamePattern 桶表命名契约的兜底检测：即使未来桶表换了时间列名（不是
// `bucket_time`），`usage_*_stats` / `usage_*_hourly` / `usage_*_bucket` 也必须登记。
var statsBucketNamePattern = regexp.MustCompile(`^usage_.*(_stats|_hourly|_bucket)$`)

// statsTableColumns 一张基表/分区父表的表名与列集（public schema，列按 ordinal 排序）。
type statsTableColumns struct {
	Table   string
	Columns []string
}

// colSet 列名集合（判定辅助）。
func (tc statsTableColumns) colSet() map[string]bool {
	m := make(map[string]bool, len(tc.Columns))
	for _, c := range tc.Columns {
		m[c] = true
	}
	return m
}

// bucketCandidate 本表是否属于 K16 维度预算的管辖面；返回检测依据（给人看）。
func bucketCandidate(tc statsTableColumns) (bool, string) {
	cols := tc.colSet()
	if cols["bucket_time"] {
		return true, "has bucket_time column"
	}
	if statsBucketNamePattern.MatchString(tc.Table) {
		return true, "name matches usage_*(_stats|_hourly|_bucket)"
	}
	return false, ""
}

// bucketBusinessDims 从列集派生业务维度集（已排序）与未分类列：
//
//	维度 = 列 − 系统列 − 度量白名单（复合维度的成员列折叠成复合维度名）。
//
// `unclassified` = 派生出来的维度列**不在登记维度集里**（新增维度 or 漏登记的度量）：
// 两种情况都必须显式处理——禁止靠默认通过。未登记的表不做这一步（登记缺失本身已是违规）。
func bucketBusinessDims(tc statsTableColumns, spec statsBucketTable) (dims, unclassified []string) {
	cols := tc.colSet()
	registered := make(map[string]bool, len(spec.Dims))
	for _, d := range spec.Dims {
		if parts, ok := statsBucketCompositeDims[d]; ok {
			for _, p := range parts {
				registered[p] = true
			}
			continue
		}
		registered[d] = true
	}
	consumed := map[string]bool{}
	for composite, parts := range statsBucketCompositeDims {
		present := 0
		for _, p := range parts {
			if cols[p] {
				present++
			}
		}
		if present == 0 {
			continue
		}
		if present != len(parts) {
			unclassified = append(unclassified, "partial composite dimension "+composite)
			continue
		}
		dims = append(dims, composite)
		for _, p := range parts {
			consumed[p] = true
		}
	}
	for _, col := range tc.Columns {
		if consumed[col] {
			continue
		}
		if _, ok := statsBucketSystemColumns[col]; ok {
			continue
		}
		if _, ok := statsBucketMeasureColumns[col]; ok {
			continue
		}
		dims = append(dims, col)
		if !registered[col] {
			unclassified = append(unclassified, col)
		}
	}
	sort.Strings(dims)
	sort.Strings(unclassified)
	return dims, unclassified
}

// registeredDimsSorted 登记项维度集的规范形（用于逐值比较）。
func registeredDimsSorted(spec statsBucketTable) []string {
	out := append([]string(nil), spec.Dims...)
	sort.Strings(out)
	return out
}

// statsBucketViolations **纯函数**：给定全库表列目录，返回违规清单（空 = 绿）。
//
// 故意不碰 DB：反例/变异可以用任意合成目录直接验证判据（见 Mutations 用例）。
func statsBucketViolations(tables []statsTableColumns) []string {
	var violations []string
	present := make(map[string]bool, len(tables))
	for _, tc := range tables {
		present[tc.Table] = true
		candidate, why := bucketCandidate(tc)
		if !candidate {
			continue
		}
		spec, registered := statsBucketAllowlist[tc.Table]
		if !registered {
			violations = append(violations, fmt.Sprintf(
				"桶表 %s 未登记（检测依据：%s）——新增桶表必须在 statsBucketAllowlist 登记维度预算 + 基数用例（K16-①/④）",
				tc.Table, why))
		}
		dims, unclassified := bucketBusinessDims(tc, spec)
		if registered && len(unclassified) > 0 {
			violations = append(violations, fmt.Sprintf(
				"桶表 %s 有未分类列 %v——新增度量列请登记 statsBucketMeasureColumns；新增维度列必须先过 K16 维度预算（列会被算进维度）",
				tc.Table, unclassified))
		}
		if len(dims) > 2 {
			violations = append(violations, fmt.Sprintf(
				"桶表 %s 有 %d 个业务维度 %v > 2——K16-①「单桶 ≤2 维」（时间桶不计；entity_type+entity_id 算一个复合维度）",
				tc.Table, len(dims), dims))
		}
		var high []string
		for _, d := range dims {
			if statsBucketHighCardinalityDims[d] {
				high = append(high, d)
			}
		}
		if len(high) > 1 {
			violations = append(violations, fmt.Sprintf(
				"桶表 %s 同时含高基数维度 %v——K16-②「高基数维度（user/key/entity_id）永不与另一高基数维度同桶」",
				tc.Table, high))
		}
		if !registered {
			continue
		}
		want := registeredDimsSorted(spec)
		if strings.Join(dims, ",") != strings.Join(want, ",") {
			violations = append(violations, fmt.Sprintf(
				"桶表 %s 的派生维度集 %v != 登记维度集 %v——改维度（不是改度量）必须同时改登记与基数用例，并在 spec/K16 层评审",
				tc.Table, dims, want))
		}
	}
	for table := range statsBucketAllowlist {
		if !present[table] {
			violations = append(violations, fmt.Sprintf(
				"statsBucketAllowlist 登记的桶表 %s 在 public schema 中不存在——登记项过期（删表必须同步删登记）", table))
		}
	}
	sort.Strings(violations)
	return violations
}

// scanStatsTableCatalog public schema 下所有基表/分区父表（不含分区子表）的表名与列集。
func scanStatsTableCatalog(t *testing.T, pool *pgxpool.Pool) []statsTableColumns {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT c.relname, array_agg(a.attname ORDER BY a.attnum)::text[]
		   FROM pg_class c
		   JOIN pg_namespace n ON n.oid = c.relnamespace
		   JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		  WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND NOT c.relispartition
		  GROUP BY c.relname
		  ORDER BY c.relname`)
	require.NoError(t, err)
	defer rows.Close()
	var out []statsTableColumns
	for rows.Next() {
		var tc statsTableColumns
		require.NoError(t, rows.Scan(&tc.Table, &tc.Columns))
		out = append(out, tc)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, out, "public schema 扫描面为空（门禁不得是空话）")
	return out
}

// assertionSourceForTestFunc 收集定义测试函数 fnName 的全部 `*_test.go` 源码（拼接）。
// 找不到 ⇒ 空串（调用方断言失败）。扫描包目录（测试的 cwd = 包目录）。
func assertionSourceForTestFunc(t *testing.T, fnName string) string {
	t.Helper()
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	needle := "func " + fnName + "("
	var out strings.Builder
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(e.Name())
		require.NoError(t, err, "读取 %s", e.Name())
		if strings.Contains(string(raw), needle) {
			out.WriteString(string(raw))
			out.WriteString("\n")
		}
	}
	return out.String()
}

// TestStatsBucketDimensionBudget G2 主门（真库）：允许清单 + 维度预算 + 高基数互交 +
// 列分类 + 基数用例注册，五条一起判。
func TestStatsBucketDimensionBudget(t *testing.T) {
	_, pool := p5StatsDB(t)
	tables := scanStatsTableCatalog(t, pool)
	violations := statsBucketViolations(tables)
	require.Empty(t, violations, "K16 维度预算门（G2）：\n%s", strings.Join(violations, "\n"))

	// 登记项自己的完整性：每条登记的基数用例必须真实存在，且源码提到本表名
	// （空头登记 = 把 K16-④ 退化回散文）。
	for table, spec := range statsBucketAllowlist {
		require.NotEmpty(t, spec.Dims, "桶表 %s 的登记缺维度集", table)
		require.NotEmpty(t, spec.CardinalityTest, "桶表 %s 的登记缺基數上界用例名（K16-④）", table)
		require.NotEmpty(t, spec.Bound, "桶表 %s 的登记缺基数上界口径说明", table)
		src := assertionSourceForTestFunc(t, spec.CardinalityTest)
		require.NotEmpty(t, src,
			"桶表 %s 登记的基数用例 %s 在本包测试源码里不存在——新桶表必须有用例断言行数上界（K16-④）",
			table, spec.CardinalityTest)
		require.Contains(t, src, table,
			"桶表 %s 登记的基数用例 %s 源码里没有出现本表名——空头登记不成立（K16-④ 要从散文变事实）",
			table, spec.CardinalityTest)
	}
}

// TestStatsBucketDimensionBudgetMutations G2 反例（真库 DDL 注入，常驻绿）：把设计
// 评审 §1.2 矩阵里「三条门全绿」的三个场景逐个造出来，断言**分析器必红**。
//
// 为什么用 DDL 注入而不是手改生产代码：判据的输入就是「public schema 的目录」——
// 新迁移 0021 建表 / ALTER 加列产出的目录与这里逐字节等价；注入方式让反例可以常驻
// CI（不依赖「有人记得跑变异」），同时证明红不是靠消息字符串，而是靠结构判据。
func TestStatsBucketDimensionBudgetMutations(t *testing.T) {
	ctx := context.Background()

	t.Run("新开 (org,model,key) 桶", func(t *testing.T) {
		_, pool := p5StatsDB(t)
		require.Empty(t, statsBucketViolations(scanStatsTableCatalog(t, pool)), "基线：当前 schema 必须绿")
		_, err := pool.Exec(ctx, `CREATE TABLE usage_p5_mut_org_model_key (
			bucket_time timestamptz NOT NULL,
			org_id bigint NOT NULL,
			model varchar NOT NULL DEFAULT '',
			key_id bigint NOT NULL
		) PARTITION BY RANGE (bucket_time)`)
		require.NoError(t, err)
		violations := statsBucketViolations(scanStatsTableCatalog(t, pool))
		joined := strings.Join(violations, "\n")
		require.Contains(t, joined, "usage_p5_mut_org_model_key 未登记",
			"新桶表必须被允许清单拦下（未登记 ⇒ 红）：%s", joined)
		require.Contains(t, joined, "> 2",
			"新桶表 (org,model,key) 同时违反 K16-①（3 维）：%s", joined)
	})

	t.Run("给 usage_stats 加 user_id", func(t *testing.T) {
		_, pool := p5StatsDB(t)
		require.Empty(t, statsBucketViolations(scanStatsTableCatalog(t, pool)), "基线：当前 schema 必须绿")
		_, err := pool.Exec(ctx, `ALTER TABLE usage_stats ADD COLUMN user_id bigint NOT NULL DEFAULT 0`)
		require.NoError(t, err)
		violations := statsBucketViolations(scanStatsTableCatalog(t, pool))
		joined := strings.Join(violations, "\n")
		require.Contains(t, joined, "usage_stats 有 3 个业务维度",
			"给平台 cube 加 user_id ⇒ K16-① 3 维必红：%s", joined)
		require.Contains(t, joined, "user_id",
			"未登记维度列必须被点名：%s", joined)
	})

	t.Run("给 usage_entity_stats 加 key_id", func(t *testing.T) {
		_, pool := p5StatsDB(t)
		require.Empty(t, statsBucketViolations(scanStatsTableCatalog(t, pool)), "基线：当前 schema 必须绿")
		_, err := pool.Exec(ctx, `ALTER TABLE usage_entity_stats ADD COLUMN key_id bigint NOT NULL DEFAULT 0`)
		require.NoError(t, err)
		violations := statsBucketViolations(scanStatsTableCatalog(t, pool))
		joined := strings.Join(violations, "\n")
		require.Contains(t, joined, "高基数维度",
			"实体桶加 key_id ⇒ K16-② 高基数互交（entity_id × key_id）必红：%s", joined)
		require.Contains(t, joined, "usage_entity_stats",
			"违规必须点名被改的表：%s", joined)
	})
}
