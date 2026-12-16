// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// 列事实源锚（align 补列机制删除后保留的防漂移职责）：建表 DDL 与
// 列定义事实源（usageLogColumnDefs/errLogColumnDefs/usageStatsColumnDefs/
// usageEntityStatsColumnDefs）的列集合必须一致——任一同步点被绕过/手改立即被本
// 文件锚测试捕获（防"向静态 DDL 加列忘加事实源"漂移，含类型漂移——列定义字符
// 串整体生成）。列集合的在场/取反断言是列集合演化的自动化防线。升级策略
//：beta 全新库自举，无迁移，bootstrap 对已分区表
// no-op 预期行为非缺陷。

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/ent/errlog"
	"github.com/is7qin/c3api/internal/ent/usagelog"
)

// ddlColumnNames 提取建表 DDL 的列名（行首标识符，跳过 CREATE/PRIMARY 非列
// 行）与补列 ALTER 的列名（IF NOT EXISTS 后标识符），排序后返回。
func ddlColumnNames(ddls ...string) []string {
	lineRe := regexp.MustCompile(`^\s*([a-z_][a-z0-9_]*)\b`)
	alterRe := regexp.MustCompile(`ADD COLUMN IF NOT EXISTS ([a-z_][a-z0-9_]*)`)
	var names []string
	for _, ddl := range ddls {
		if m := alterRe.FindStringSubmatch(ddl); m != nil {
			names = append(names, m[1])
			continue
		}
		for line := range strings.SplitSeq(ddl, "\n") {
			m := lineRe.FindStringSubmatch(line)
			if m == nil || m[1] == "create" || m[1] == "primary" {
				continue
			}
			names = append(names, m[1])
		}
	}
	sort.Strings(names)
	return names
}

func TestUsageLogColumnDefsMatchCreateDDL(t *testing.T) {
	source := ddlColumnNames(strings.Join(usageLogColumnDefs, "\n"))
	create := ddlColumnNames(usageLogCreateDDL)
	require.NotEmpty(t, source, "事实源列集合非空")
	require.Equal(t, source, create, "建表 DDL 与事实源列集合一致")
	require.Contains(t, source, "price_input_millis", "锚必须覆盖 缺列（快照列）")
	// 统一计费模型（spec 2026-08-13）：删 6 加 2——新列锚 + 旧列取反断言
	//（任何同步点残留图片 6 列即红）。
	require.Contains(t, source, "call_count", "锚必须覆盖 call_count 新列")
	require.Contains(t, source, "price_per_call_millis", "锚必须覆盖 price_per_call_millis 新列")
	// raw_cost（spec 2026-08-18）：倍率前原始成本列锚（建表 DDL 事实源）。
	require.Contains(t, source, "raw_cost", "锚必须覆盖 raw_cost 新列")
	// billed（ledger-cursor，spec 2026-08-23）：扣费收敛标记列锚。
	require.Contains(t, source, "billed", "锚必须覆盖 billed 新列")
	// 供应商收益快照（spec 2026-10-09 §3.3）：三列锚（**无 supplier_share_bp**）。
	require.Contains(t, source, "supplier_user_id", "锚必须覆盖 supplier_user_id 新列")
	require.Contains(t, source, "supplier_earn_millis", "锚必须覆盖 supplier_earn_millis 新列")
	require.Contains(t, source, "supplier_credited", "锚必须覆盖 supplier_credited 新列")
	require.NotContains(t, source, "supplier_share_bp", "分成率不落列（§2.3 显式裁决）")
	for _, old := range []string{"image_input_tokens", "image_output_tokens", "image_count",
		"price_image_input_millis", "price_image_output_millis", "price_per_image_millis"} {
		require.NotContains(t, source, old, "删 6 列：%s 不得残留", old)
	}
}

// TestUsageLogCopyColumnsMatchColumnDefs COPY 列集合锚（spec 2026-08-18 gate
// 修订）：COPY 列清单（usageLogCopyColumns——COPY 事实源）与建表 DDL 数据列
// 集合一致（除 id 自增列——COPY 不写 id，序列默认生成）；列数 30→31 锚定。
// raw_cost 紧随 cost、billed 紧随 overdraft（两事实源列序同向防漂移；
// billed 为 ledger-cursor spec 2026-08-23 追加）。
func TestUsageLogCopyColumnsMatchColumnDefs(t *testing.T) {
	source := ddlColumnNames(strings.Join(usageLogColumnDefs, "\n"))
	require.Len(t, usageLogCopyColumns, 35, "COPY 列数 34→35（+commit_state 交付事实列）")
	want := make([]string, 0, len(source)-1)
	for _, s := range source {
		if s != "id" { // id 为自增列（COPY 不写，序列默认生成）
			want = append(want, s)
		}
	}
	got := append([]string(nil), usageLogCopyColumns...)
	sort.Strings(want)
	sort.Strings(got)
	require.Equal(t, want, got, "COPY 列集合 = 建表 DDL 数据列集合（除 id）")
	for i, c := range usageLogCopyColumns {
		if c == usagelog.FieldCost {
			require.Equal(t, usagelog.FieldRawCost, usageLogCopyColumns[i+1], "raw_cost 紧随 cost")
		}
		if c == usagelog.FieldOverdraft {
			require.Equal(t, usagelog.FieldBilled, usageLogCopyColumns[i+1], "billed 紧随 overdraft")
		}
		if c == usagelog.FieldBilled {
			require.Equal(t, usagelog.FieldSupplierUserID, usageLogCopyColumns[i+1], "supplier_user_id 紧随 billed")
			require.Equal(t, usagelog.FieldSupplierEarnMillis, usageLogCopyColumns[i+2], "supplier_earn_millis 次之")
			require.Equal(t, usagelog.FieldSupplierCredited, usageLogCopyColumns[i+3], "supplier_credited 次之")
		}
	}
}

// TestUsageLogUnbilledPartialIndex 计费游标部分索引锚（ledger-cursor，
// spec 2026-08-23 §一； 删除 usagelog_unbilled_created——UnbilledLag
// 改队头两步法，不再消费 created 部分索引）：usagelog_unbilled_id = (id) WHERE
// NOT billed 即计费游标本体——标记后自动退出索引，重启天然续传；谓词列序/
// 索引名漂移即红。
func TestUsageLogUnbilledPartialIndex(t *testing.T) {
	require.Len(t, usageLogIndexDDLs, 9, "6 ent 对齐索引 + 1 计费游标部分索引 + 2 供应商收益部分索引")
	var unbilled string
	for _, ddl := range usageLogIndexDDLs {
		if strings.Contains(ddl, "usagelog_unbilled_id") {
			unbilled = ddl
		}
	}
	require.NotEmpty(t, unbilled, "计费游标部分索引必须存在")
	require.Contains(t, unbilled, "CREATE INDEX usagelog_unbilled_id ON usage_logs (id)", "游标索引名与键列")
	require.Contains(t, unbilled, "WHERE NOT billed", "部分索引谓词 = 未扣子集")
	require.NotContains(t, strings.Join(usageLogIndexDDLs, "\n"),
		"usagelog_unbilled_created", " 已删除的 lag 度量索引不得残留")
}

// TestUsageLogSupplierPartialIndexes 供应商收益部分索引手写谓词断言
// （spec 2026-10-09 §3.3 / A15②；ent 侧无部分索引表达力，谓词仅存于
// usageLogIndexDDLs，故须手写断言语词逐字正确——谓词漂移即 I3 探测失去索引
// 资格、G1 关闭态零条目失效）：
//   - 消费索引键序必须为 (id)（取批 ORDER BY id LIMIT；供应商+时间索引不保证
//     有序取前 N）；
//   - 两索引均为**部分索引**（G1 落地载体）。
func TestUsageLogSupplierPartialIndexes(t *testing.T) {
	joined := strings.Join(usageLogIndexDDLs, "\n")
	require.Contains(t, joined,
		"CREATE INDEX usagelog_uncredited_earn_id ON usage_logs (id) WHERE NOT supplier_credited AND supplier_earn_millis > 0",
		"消费索引：键序 (id) + 双谓词逐字正确")
	require.Contains(t, joined,
		"CREATE INDEX usagelog_supplier_created_at ON usage_logs (supplier_user_id, created_at) WHERE supplier_user_id IS NOT NULL AND supplier_earn_millis > 0",
		"报表索引：(supplier_user_id, created_at) + 归属非空且正收益谓词逐字正确")
	// 消费索引键序必须是 (id)——(supplier_user_id, created_at) 键序不享有序取前 N。
	require.NotContains(t, joined,
		"usagelog_uncredited_earn_id ON usage_logs (supplier_user_id",
		"消费索引不得用 (supplier_user_id, created_at) 键序")
}

// TestErrLogColumnDefsMatchCreateDDL err_logs 列事实源锚（架构审查——
// errLogColumnDefs 是第二列事实源，建表 DDL 与事实源列集合一致；防"向静态
// DDL 加列忘加事实源"）。
func TestErrLogColumnDefsMatchCreateDDL(t *testing.T) {
	source := ddlColumnNames(strings.Join(errLogColumnDefs, "\n"))
	create := ddlColumnNames(errLogCreateDDL)
	require.NotEmpty(t, source, "事实源列集合非空")
	require.Equal(t, source, create, "建表 DDL 与事实源列集合一致")
	require.Contains(t, source, "error_message", "锚必须覆盖 err_logs 错误审计列")
	require.Contains(t, source, "billing_tier", "锚必须覆盖 tier 审计列")
	require.NotContains(t, source, "cost", "err_logs 瘦表无计费列")
	require.NotContains(t, source, "input_tokens", "err_logs 瘦表无 token 列")
}

// TestUsageStatsColumnDefsMatchCreateDDL usage_stats 列事实源锚 v2（
// 三表统一分区机制——usageStatsColumnDefs 第三列事实源，建表 DDL
// 与事实源列集合一致；防同型复发）→ spec 2026-08-23 v2 瘦身：删
// account_id/template_id/user_id/is_error 四列（维度 7→3），保留 ttft_hist
// （v2.2 裁决——平台级分位数草图，overview 的 ScanStatsDays 消费）；spec
// 2026-08-14 表重建遗留：删 total_latency_ms、加 call_count/ttft_* 四列 +
// bigint[] 数组列。
func TestUsageStatsColumnDefsMatchCreateDDL(t *testing.T) {
	source := ddlColumnNames(strings.Join(usageStatsColumnDefs, "\n"))
	create := ddlColumnNames(usageStatsCreateDDL)
	require.NotEmpty(t, source, "事实源列集合非空")
	require.Equal(t, source, create, "建表 DDL 与事实源列集合一致")
	require.Contains(t, source, "bucket_time", "锚必须覆盖分区键 bucket_time")
	require.Contains(t, source, "group_id", "v2 保留 group_id 维度")
	require.Contains(t, source, "model", "v2 保留 model 维度")
	require.Contains(t, source, "cost", "锚必须覆盖计费预聚合列")
	require.Contains(t, source, "call_count", "表重建必须含按次调用列")
	require.Contains(t, source, "ttft_hist", "表重建必须含 TTFT 直方图数组列（ent carve-out，v2.2 保留于 cube）")
	require.Contains(t, source, "request_count", "v2 保留 request_count 测量列")
	require.Contains(t, source, "error_count", "v2 保留 error_count 测量列")
	require.Contains(t, source, "updated_at", "v2 保留 updated_at")
	require.NotContains(t, source, "account_id", "v2 瘦身删除 account_id 维度列")
	require.NotContains(t, source, "template_id", "v2 瘦身删除 template_id 维度列")
	require.NotContains(t, source, "user_id", "v2 瘦身删除 user_id 维度列")
	require.NotContains(t, source, "is_error", "v2 瘦身删除 is_error 维度列（降为 error_count 语义）")
	require.NotContains(t, source, "total_latency_ms", "表重建删除总延迟列（TTFT 直方图替代）")
}

// TestUsageStatsIndexDDLsV2 usage_stats v2 索引锚：唯一索引 (bucket_time, group_id, model)
// 列序 = ON CONFLICT 目标列序（batched merge 依赖，注释保持）；旧 (user_id, bucket_time) 索引已删。
func TestUsageStatsIndexDDLsV2(t *testing.T) {
	require.Len(t, usageStatsIndexDDLs, 1, "v2 仅一条唯一索引，三键 (bucket_time, group_id, model)")
	require.Contains(t, usageStatsIndexDDLs[0], "usagestat_bucket_time_group_id_model", "v2 唯一索引名")
	require.Contains(t, usageStatsIndexDDLs[0], "(bucket_time, group_id, model)", "v2 唯一索引列序 = ON CONFLICT 目标列序")
	for _, ddl := range usageStatsIndexDDLs {
		require.NotContains(t, ddl, "account_id", "v2 索引不得含已删 account_id")
		require.NotContains(t, ddl, "template_id", "v2 索引不得含已删 template_id")
		require.NotContains(t, ddl, "user_id", "v2 索引不得含已删 user_id")
		require.NotContains(t, ddl, "is_error", "v2 索引不得含已删 is_error")
	}
}

// TestUsageEntityStatsColumnDefsMatchCreateDDL usage_entity_stats 列事实源锚
// （spec 2026-08-23 v2.1 新表：实体小时卷积，维度 bucket_time × entity_type
// × entity_id × model；13 测量列无 hist；分区键 bucket_time；id 走
// usage_entity_stats_id_seq。升级策略：beta 全新库自举，无迁移。）
func TestUsageEntityStatsColumnDefsMatchCreateDDL(t *testing.T) {
	source := ddlColumnNames(strings.Join(usageEntityStatsColumnDefs, "\n"))
	create := ddlColumnNames(usageEntityStatsCreateDDL)
	require.NotEmpty(t, source, "事实源列集合非空")
	require.Equal(t, source, create, "建表 DDL 与事实源列集合一致")
	require.Contains(t, source, "bucket_time", "锚必须覆盖分区键 bucket_time")
	require.Contains(t, source, "entity_type", "锚必须覆盖 entity_type 维度列")
	require.Contains(t, source, "entity_id", "锚必须覆盖 entity_id 维度列")
	require.Contains(t, source, "model", "锚必须覆盖 model 维度列")
	require.Contains(t, source, "request_count", "锚必须覆盖 request_count 测量列")
	require.Contains(t, source, "error_count", "锚必须覆盖 error_count 测量列")
	require.Contains(t, source, "call_count", "锚必须覆盖 call_count 测量列")
	require.Contains(t, source, "input_tokens", "锚必须覆盖 input_tokens")
	require.Contains(t, source, "output_tokens", "锚必须覆盖 output_tokens")
	require.Contains(t, source, "total_tokens", "锚必须覆盖 total_tokens")
	require.Contains(t, source, "cache_read_tokens", "锚必须覆盖 cache_read_tokens")
	require.Contains(t, source, "cache_creation_tokens", "锚必须覆盖 cache_creation_tokens")
	require.Contains(t, source, "cost", "锚必须覆盖 cost")
	require.Contains(t, source, "raw_cost", "锚必须覆盖 raw_cost")
	require.Contains(t, source, "ttft_total_ms", "锚必须覆盖 ttft_total_ms")
	require.Contains(t, source, "ttft_count", "锚必须覆盖 ttft_count")
	require.Contains(t, source, "ttft_max_ms", "锚必须覆盖 ttft_max_ms")
	require.Contains(t, source, "updated_at", "锚必须覆盖 updated_at")
	require.NotContains(t, source, "ttft_hist", "实体卷积表无 hist 列（v2.2 裁决，仅 cube 保留）")
	require.NotContains(t, source, "account_id", "实体表以 entity_type/id 泛化，不含 account_id 专列")
	require.NotContains(t, source, "user_id", "实体表以 entity_type/id 泛化，不含 user_id 专列")
	require.NotContains(t, source, "group_id", "实体表不含 group 维（路由概念仅 cube）")
	require.NotContains(t, source, "is_error", "实体表无 is_error 维")
}

// TestUsageEntityStatsIndexDDLs usage_entity_stats 索引锚：唯一 (bucket_time, entity_type, entity_id, model)
// 列序 = ON CONFLICT 目标列序 + 探测 (entity_type, entity_id, bucket_time)。
func TestUsageEntityStatsIndexDDLs(t *testing.T) {
	require.Len(t, usageEntityStatsIndexDDLs, 2, "实体卷积表两索引：唯一 + 探测")
	require.Contains(t, usageEntityStatsIndexDDLs[0], "usageentity_bucket_time_entity_type_entity_id_model", "唯一索引名")
	require.Contains(t, usageEntityStatsIndexDDLs[0], "(bucket_time, entity_type, entity_id, model)", "唯一索引列序 = ON CONFLICT 目标列序")
	require.Contains(t, usageEntityStatsIndexDDLs[1], "usageentity_entity_type_entity_id_bucket_time", "探测索引名")
	require.Contains(t, usageEntityStatsIndexDDLs[1], "(entity_type, entity_id, bucket_time)", "探测索引列序 (entity_type, entity_id, bucket_time)")
}

// TestStatsAggColumnAlignment usage_stats 聚合/读取列序锚（spec 2026-08-19：
// 列序四段对齐——SELECT → rows.Scan → 赋值 → INSERT，raw 恒在 cost 后；
// spec 2026-08-23 v2：cube 两源单扫描 + 实体卷积表同纪律）：
//   - statsAggInsertCols = 建表 DDL 数据列集合（除 id 自增列）+ raw_cost 紧随
//     cost（INSERT 列序与 DDL 同向）；
//   - 聚合/读取 SQL 字符串级锚 raw 紧随 cost（防 SELECT/Scan 错位）。
func TestStatsAggColumnAlignment(t *testing.T) {
	source := ddlColumnNames(strings.Join(usageStatsColumnDefs, "\n"))
	want := make([]string, 0, len(source)-1)
	for _, s := range source {
		if s != "id" { // id 自增列 INSERT 不带（DEFAULT nextval）
			want = append(want, s)
		}
	}
	got := append([]string(nil), statsAggInsertCols...)
	sort.Strings(got)
	require.Equal(t, want, got, "statsAggInsertCols 集合 = 建表 DDL 数据列集合（除 id）")
	for i, c := range statsAggInsertCols {
		if c == "cost" {
			require.Equal(t, "raw_cost", statsAggInsertCols[i+1], "INSERT 列序 raw_cost 紧随 cost")
			break
		}
	}
	// 事实源内序锚（与 INSERT 同向）：usageStatsColumnDefs 的 raw_cost 恒在 cost 后
	for i, c := range usageStatsColumnDefs {
		if strings.HasPrefix(c, "cost ") {
			require.True(t, strings.HasPrefix(usageStatsColumnDefs[i+1], "raw_cost "),
				"usageStatsColumnDefs 内序 raw_cost 紧随 cost")
			break
		}
	}
	// SELECT/Scan 列序锚（与 INSERT 同向——错位即四段对齐链断）
	require.Contains(t, aggUsageSQL, "sum(cost), COALESCE(sum(raw_cost), 0)", "cube 单扫描 SELECT raw 紧随 cost（COALESCE 空区间归零）")
	// aggErrLogSQL 恒 0 补位锚：测量恒 0 行 7 位（in/out/tot/cr/cc/cost/raw——
	// raw 补位在 cost 恒 0 位后）+ call/TTFT 恒 0 行 4 位不变
	require.Contains(t, aggErrLogSQL,
		"0::bigint, 0::bigint, 0::bigint, 0::bigint, 0::bigint, 0::bigint, 0::bigint,\n\t0::bigint, 0::bigint, 0::bigint, 0::bigint,",
		"aggErrLogSQL 恒 0 序列 7+4 位（raw 补位后）")
	// 实体卷积同纪律：usage 源 SELECT 与 INSERT 列序 raw 紧随 cost
	require.Contains(t, aggEntityUsageSQLTpl, "sum(cost), COALESCE(sum(raw_cost), 0)", "entity usage 源 SELECT raw 紧随 cost")
	for i, c := range usageEntityStatsInsertCols {
		if c == "cost" {
			require.Equal(t, "raw_cost", usageEntityStatsInsertCols[i+1], "entity INSERT 列序 raw_cost 紧随 cost")
			break
		}
	}
	// 读取面测量投影列序锚（stat_query_repo.go 三查询共享）
	require.Contains(t, statMeasureSums, "COALESCE(sum(cost), 0)::bigint,\n\tCOALESCE(sum(raw_cost), 0)::bigint", "读取面测量投影 raw 紧随 cost")
	require.Contains(t, statSummarySQL, "COALESCE(sum(cost), 0)::bigint,\n\tCOALESCE(sum(raw_cost), 0)::bigint", "summary SELECT raw 紧随 cost")
	require.Contains(t, statTrendSQL, "COALESCE(sum(cost), 0)::bigint,\n\tCOALESCE(sum(raw_cost), 0)::bigint", "trend SELECT raw 紧随 cost")
}

// TestAttemptLogColumnDefsMatchCreateDDL attempt_logs 列事实源锚（S2 新表）：
// 建表 DDL 与事实源列集合一致，且**不是计费表**——cost/token 列一旦混进来，
// 这张表就会被当成第二份账，而它的职责只是「这次尝试发生了什么」。
func TestAttemptLogColumnDefsMatchCreateDDL(t *testing.T) {
	source := ddlColumnNames(strings.Join(attemptLogColumnDefs, "\n"))
	create := ddlColumnNames(attemptLogCreateDDL)
	require.NotEmpty(t, source, "事实源列集合非空")
	require.Equal(t, source, create, "建表 DDL 与事实源列集合一致")
	// 语义列（缺一行这条尝试就无法定位/无法归类）。
	for _, want := range []string{"request_id", "attempt_ordinal", "account_id", "lane",
		"format", "status_code", "outcome", "error_type", "commit_state", "error_message",
		"latency_ms", "created_at"} {
		require.Contains(t, source, want, "锚必须覆盖 attempt_logs 语义列 %s", want)
	}
	// 非计费表：出现任何一个计费列都说明有人把它当 usage_logs 用。
	for _, banned := range []string{"cost", "raw_cost", "input_tokens", "output_tokens",
		"total_tokens", "cache_read_tokens", "cache_creation_tokens", "price_per_call_millis"} {
		require.NotContains(t, source, banned, "attempt_logs 不是计费表：%s 不得出现", banned)
	}
}

// TestAttemptLogIndexDDLs attempt_logs 索引锚：只有 2 条（request_id / account_id
// + created_at）。第三条裸 (created_at) 是**评审明确砍掉**的：分区键已经让时间窗
// 查询 pruning，保留清理走整分区退休，它只增写放大。
func TestAttemptLogIndexDDLs(t *testing.T) {
	require.Len(t, attemptLogIndexDDLs, 2, "只允许 2 条索引（(created_at) 已砍）")
	require.Contains(t, attemptLogIndexDDLs[0],
		"CREATE INDEX attemptlog_request_id_created_at ON attempt_logs (request_id, created_at)",
		"S3 链式查询的唯一入口索引（request_id + 时间窗）")
	require.Contains(t, attemptLogIndexDDLs[1],
		"CREATE INDEX attemptlog_account_id_created_at ON attempt_logs (account_id, created_at)",
		"账号视角索引（account_id + 时间窗）")
	for _, ddl := range attemptLogIndexDDLs {
		require.NotContains(t, ddl, "ON attempt_logs (created_at)",
			"裸 (created_at) 索引没有消费者，只增写放大")
	}
}

// TestPartitionedParentsPutAttemptLogsLast 父表清单的顺序是**迁移顺序**（0001
// 的六张在前，0003 的 attempt_logs、0021 的 usage_org_group_hourly 依次在后）：
// 报错时运维看到的第一张表就是最早该存在的表；顺序被打乱会让「先跑哪个迁移」
// 这件事从错误信息里消失。
func TestPartitionedParentsPutAttemptLogsLast(t *testing.T) {
	require.Len(t, partPartitionedParents, 8,
		"六张 0001 分区父表 + 0003 的 attempt_logs + 0021 的 usage_org_group_hourly")
	for i, version := range []int64{1, 1, 1, 1, 1, 1, 3, 21} {
		require.Equal(t, version, partPartitionedParents[i].since, partPartitionedParents[i].table)
	}
	last := partPartitionedParents[len(partPartitionedParents)-1]
	require.Equal(t, "usage_org_group_hourly", last.table,
		"usage_org_group_hourly 属 0021（P5 F1 起按天分区），排在最后")
	require.Equal(t, "bucket_time", last.partition)
	var seen int
	for i, p := range partPartitionedParents {
		if p.table == "usage_org_group_hourly" {
			seen++
			require.Equal(t, len(partPartitionedParents)-1, i, "usage_org_group_hourly 必须在清单末尾")
		}
	}
	require.Equal(t, 1, seen, "usage_org_group_hourly 只登记一次（重复登记会重复建分区）")
	// 迁移顺序的其余部分保留：attempt_logs（0003）仍排在 0001 六张之后。
	attempt := -1
	for i, p := range partPartitionedParents {
		if p.table == "attempt_logs" {
			attempt = i
		}
	}
	require.Equal(t, 6, attempt, "attempt_logs（0003）排在第 7 位，usage_org_group_hourly（0021）在其后")
}

// TestEnsureAllTablePartitionsSingleEntryList 启动与迁移补齐按日分区必须共用
// 一个迭代源：EnsureAllTablePartitions 逐项巡检的清单 == partPartitionedParents
// （顺序一致、每项恰好一次），外加末尾那一次静态表检查。
//
// 为什么需要它：评审的变异是「删掉 attempt_lock 常量 + 名字串错一字符」——那会让
// 预建在运行时恒失败，而**所有单元测试与 go vet / go build 仍全绿**（PG 测试才会
// 红，且是"报错不是断言"）。用 fake partitionExists 把调用序列钉死，缺失/多出/
// 顺序错都在这里先红。
//
// 「每张父表恰好一次」的证据形状：EnsureTablePartitions 对 [from,to] 每个自然日
// 探一次 partitionExists(父表_YYYYMMDD)，所以 from==to 时调用序列是
//
//	[父表, 父表_YYYYMMDD] * N + [静态表]
//
// 完全相等即证明：没有手抄的第二份清单、没有漏项、没有重复。
func TestEnsureAllTablePartitionsSingleEntryList(t *testing.T) {
	day := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	var calls []string
	repo := &PartitionRepo{existsFn: func(_ context.Context, name string) (bool, error) {
		calls = append(calls, name)
		return true, nil // 全部"已存在" ⇒ 不触发任何 DDL（fake 无需 driver）
	}}
	require.NoError(t, repo.EnsureAllTablePartitions(context.Background(), day, day))

	want := make([]string, 0, 2*len(partPartitionedParents)+1)
	for _, p := range partPartitionedParents {
		want = append(want, p.table, tablePartitionName(p.table, day))
	}
	want = append(want, staticPartitionCycleTable)
	require.Equal(t, want, calls, "巡检序列 = 登记清单（顺序）+ 每张表当日分区 + 静态表")
}

// TestAttemptLogInsertColumnsMatchColumnDefs 写面锚：attemptlog_repo 的 INSERT
// 列串必须与建表列事实源**双向**对应（除 id：id 走序列 DEFAULT），并且与
// AppendBatch 的绑定顺序逐一相同。
//
// 只断言列"不在禁止清单里"是不够的：真正会 42703/42804 的漂移是「DDL 有列但
// INSERT 漏了」（静默落默认值）与「INSERT 多列但 DDL 没有」（每次插入都失败）。
// 这里钉的是集合相等 + 顺序（顺序 = args 的绑定顺序，错位会静默写错列）。
func TestAttemptLogInsertColumnsMatchColumnDefs(t *testing.T) {
	ddl := ddlColumnNames(strings.Join(attemptLogColumnDefs, "\n"))
	want := make([]string, 0, len(ddl)-1)
	for _, c := range ddl {
		if c != "id" {
			want = append(want, c)
		}
	}
	got := strings.Split(strings.ReplaceAll(attemptLogInsertColumns, " ", ""), ",")
	require.ElementsMatch(t, want, got, "INSERT 列集合 = 建表列集合（除 id）")
	require.Len(t, got, attemptLogInsertColumnCount, "占位符编号依赖这个常量")
	// 与 insertChunk 的 args 顺序同源（同一份列序的字面量副本）。
	require.Equal(t, []string{
		"request_id", "attempt_ordinal", "account_id", "lane", "format",
		"status_code", "outcome", "error_type", "commit_state", "error_message",
		"latency_ms", "created_at",
	}, got, "写点字段投影的落库顺序")
}

// TestErrLogColumnDefsStopAtBaseline err_logs 的列事实源**冻在 0001**：
// attempt_ordinal 由 0003 的 ALTER 加（见 migrations_ddl_internal_test.go 的
// 逐字锚）。往这里追加列会让 0001 重新生成、checksum 漂移 ⇒ 已发布库启动门
// NotReady；而且「err_logs 的当前形状」会变成两个真相。
func TestErrLogColumnDefsStopAtBaseline(t *testing.T) {
	require.NotContains(t, strings.Join(errLogColumnDefs, "\n"), "attempt_ordinal",
		"0003 加的列不得回流到 0001 的生成器输入（errLogColumnDefs）")
}

// TestErrLogEntColumnsCoveredByBaselineAnd0003 方向**反**过来的那条锚：
// errlog.Columns（ent 真正写得出的列）里除 0003 新增列之外，每一列都必须在
// 0001 baseline 的 DDL 事实源里。
//
// 为什么需要它：上面几条都把 errLogColumnDefs 当成唯一真相，可「ent 能写、DDL
// 没有」这种漂移只有反方向断言能抓——写入时会静默 42703（列不存在），而所有正向
// 断言都绿。差集被钉成字面量 {attempt_ordinal}：再给 err_logs 加列必须同时改这里
// （并说明它属于哪个迁移号），不会「加了字段忘了 ALTER」。
func TestErrLogEntColumnsCoveredByBaselineAnd0003(t *testing.T) {
	baseline := ddlColumnNames(strings.Join(errLogColumnDefs, "\n"))
	require.NotEmpty(t, baseline)
	require.Subset(t, errlog.Columns, baseline,
		"0001 baseline 的每一列 ent 必须都还写得出来（列被删/改名 ⇒ 这里先红）")

	added := make([]string, 0, 2)
	for _, col := range errlog.Columns {
		if !slices.Contains(baseline, col) {
			added = append(added, col)
		}
	}
	// 0003_attempt_logs.up.sql 的 ALTER 是本清单的唯一合法来源（列的定义与迁移
	// 文本的逐字锚在 internal/db/migrate/migrations_ddl_internal_test.go）。
	require.Equal(t, []string{"attempt_ordinal"}, added,
		"ent 比 0001 baseline 多出的列必须逐条登记（每一条都要有对应的迁移）")
}

// TestIsBootstrapRaceErrorCodeSet 并发 bootstrap 容忍码集锚：撞名
// （isDuplicateObject——42P07 关系插入撞锁 / 42710 类型名预检撞隐式复合类型 /
// 23505 CREATE SEQUENCE 并发）+ 缺失（isMissingObject——42P01，stale-DROP 窗
// 口）全部容忍；其余错误码与非 pgconn 错误不误判。漏 42710/42P01 均导致
// TestUsageLogPartitionConcurrentBootstrapPG 偶发失败（2026-08-13 实测两种码
// 均现）。
func TestIsBootstrapRaceErrorCodeSet(t *testing.T) {
	pgErr := func(code string) error {
		return &pgconn.PgError{Code: code}
	}
	// 撞名集
	require.True(t, isDuplicateObject(pgErr("42P07")), "CREATE TABLE 撞关系 42P07")
	require.True(t, isDuplicateObject(pgErr("42710")), "CREATE TABLE 撞隐式复合类型 42710")
	require.True(t, isDuplicateObject(pgErr("23505")), "CREATE SEQUENCE 并发 23505")
	// 缺失集（stale-DROP 窗口）
	require.True(t, isMissingObject(pgErr("42P01")), "OWNED BY/索引/分区引用缺失的表或序列 42P01")
	require.False(t, isMissingObject(pgErr("42P07")), "撞名非缺失不得归入 42P01 集")
	// 组合判定
	require.True(t, isBootstrapRaceError(pgErr("42P07")), "撞名 → bootstrap 竞态")
	require.True(t, isBootstrapRaceError(pgErr("42710")), "类型撞名 → bootstrap 竞态")
	require.True(t, isBootstrapRaceError(pgErr("23505")), "序列并发 → bootstrap 竞态")
	require.True(t, isBootstrapRaceError(pgErr("42P01")), "窗口缺失 → bootstrap 竞态")
	require.False(t, isBootstrapRaceError(pgErr("42P02")), "其它错误码不误判")
	require.False(t, isBootstrapRaceError(errors.New("network error")), "非 pgconn 错误不误判")
}

// TestUsageLogColumnDefsStopAtBaseline usage_logs 的列事实源**冻在 0001**：0015 的
// 两列 1h 缓存写事实由迁移 + bootstrap-only 幂等 ALTER 提供（见
// internal/db/migrate 的 TestUsageLogCacheTTLAlterMatchesMigration 与
// TestUsageLogEntColumnsCoveredBy0015）。往这里追加列会让 0001 重新生成、checksum
// 漂移 ⇒ 已发布库启动门 NotReady。
func TestUsageLogColumnDefsStopAtBaseline(t *testing.T) {
	joined := strings.Join(usageLogColumnDefs, "\n")
	for _, column := range []string{"cache_creation_1h_tokens", "price_cache_creation_1h_millis"} {
		require.NotContains(t, joined, column,
			"0015 加的列不得回流到 0001 的生成器输入（usageLogColumnDefs）：%s", column)
	}
}

// TestUsageLogCopyColumnsFrozen COPY 列清单是**0001 形状的声明性锚**（35 列，
// COPY 不写 id）：它不描述 0015 之后 usage_logs 的物理形状——两列 1h 事实不在这里。
// 冻结它防两条同型风险：① 有人把 0015 的列加进来（连带 0001 生成器输入漂移）；
// ② 有人把「COPY 是生产写路径」当真而按它对齐物理列。生产写入是 ent CreateBulk
// （字段名展开），**无** COPY 路径（spec §R7.2）。
func TestUsageLogCopyColumnsFrozen(t *testing.T) {
	require.Len(t, usageLogCopyColumns, 35,
		"COPY 列数冻结在 0001 形状（34→35 是 commit_state 交付事实列）")
	joined := strings.Join(usageLogCopyColumns, "\n")
	require.NotContains(t, joined, "cache_creation_1h_tokens", "0015 的列不进 0001 形状锚")
	require.NotContains(t, joined, "price_cache_creation_1h_millis", "0015 的列不进 0001 形状锚")
}
