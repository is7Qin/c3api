// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// 实体小时卷积聚合（spec 2026-08-23 §3.2）：usage_entity_stats 只由离线聚合
// worker 写入——三实体类型（account/user/key）× 两源（usage_logs 全字段 +
// err_logs 仅 error_count）共六查询，GROUP BY hour × entity × model。实体视角
// 无 group 维（路由概念仅 cube）；无 hist 列（实体分位数走 StatsTTFTExact 的
// percentile_cont 精确路径）。

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/is7qin/c3api/internal/domain"
)

// 实体类型字面量与 entity_col 映射（聚合 WHERE/SELECT 与读取面过滤共用单一
// 事实源；entity_type 字面量恒由 Go 侧白名单绑定，禁字符串直插 SQL）。
const (
	statEntityAccount = "account"
	statEntityUser    = "user"
	statEntityKey     = "key"
	// statEntityOrg 第 4 种实体类型（P5 spec §4.1 / §12-P5）：`entity_id` = 组织 id
	// （payer_id），只承载**组织×模型**切片（桶维度 ≤2，K16）。
	//
	// **不**进 statEntityCols：那张映射表达「usage_logs 上的一个实体 id 列」，而组织
	// 维度是「payer_kind+payer_id 两列谓词」（err_logs 无 payer ⇒ 组织桶只有 usage 源）。
	// 混进映射会让通用实体读面（entity-trend/top/raw 降级）把 payer 当成 account 列。
	// 写侧 SQL 由 aggOrgEntityUsageSQL 单独承载；读侧由组织报表专用 SQL 承载。
	// 值取自 domain.PayerKindOrg（payer 词表唯一事实源），这里的字面量即该常量。
	statEntityOrg = domain.PayerKindOrg
)

// statEntityCols entityType → usage_logs/err_logs 归属列。未知类型查表失败即
// 显式报错（不 fallback、不拼接）。
var statEntityCols = map[string]string{
	statEntityAccount: "account_id",
	statEntityUser:    "user_id",
	statEntityKey:     "key_id",
}

// aggEntityDimCols 实体六查询共享维度列前缀（%[1]s = entity_col）。写侧卷积
// 桶界恒 UTC（持久化面规范时区——浏览器时区只活在读取面，见 stat_raw_read.go
// 与 StatsTrend 路由）。**WHERE 加 <entity_col> IS NOT NULL**——0 = 无主行
// （鉴权失败/无 key 等）不入卷积表，否则会伪造"ID=0 的实体"；这与 cube 的
// COALESCE(<col>,0) 有意不对称：cube 是平台总卷（无主行归 0 组保留口径完整），
// 实体表按 ID 钻取、ID=0 不是合法实体。
var aggEntityDimCols = `date_trunc('hour', created_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC',
       COALESCE(%[1]s, 0), COALESCE(model, '')`

// aggEntityUsageSQLTpl usage_logs → 实体桶（全字段同 cube 单扫描口径：
// rc=count(*)、ec=FILTER(<>'none')、测量列全量 sum；谓词 = billableSQL，
// 与写侧 forward.go:463 的 usage_logs 分支逐字对应，见 billable_sql.go）。
var aggEntityUsageSQLTpl = `SELECT ` + aggEntityDimCols + `,
	count(*), count(*) FILTER (WHERE error_type <> 'none'), sum(call_count),
	sum(input_tokens), sum(output_tokens), sum(total_tokens),
	sum(cache_read_tokens), sum(cache_creation_tokens),
	sum(cost), COALESCE(sum(raw_cost), 0),
	COALESCE(sum(ttft_ms), 0), count(ttft_ms), COALESCE(max(ttft_ms), 0)
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2 AND ` + billableSQL + `
	AND %[1]s IS NOT NULL
GROUP BY 1, 2, 3`

// aggEntityErrLogSQLTpl err_logs → 实体桶补充（仅两计数列；口径同 cube
// aggErrLogSQL：rc=count(*) 计本源行、ec=FILTER(<>'none')；谓词 =
// notBillableErrSQL，与 billableSQL 严格互补——写侧双轨下可计费错误行已由
// usage 源全字段计，本源只计未覆盖子集，防双计）。
var aggEntityErrLogSQLTpl = `SELECT ` + aggEntityDimCols + `,
	count(*), count(*) FILTER (WHERE error_type <> 'none')
FROM err_logs
WHERE created_at >= $1 AND created_at < $2 AND ` + notBillableErrSQL + `
	AND %[1]s IS NOT NULL
GROUP BY 1, 2, 3`

// aggOrgEntityUsageSQL 组织桶（entity_type='org'）的源查询：与既有三条实体 SQL
// **同形**（维度列序 3 + 同一套测量列），差异只在谓词——组织维度由
// `payer_kind=$3 AND payer_id IS NOT NULL` 表达（$3 绑定 domain.PayerKindOrg，
// 不把词表直插 SQL）。
//
// 为什么不能套 aggEntityUsageSQLTpl 的 `%[1]s`：那个模板只表达「一个实体 id 列」，
// 组织是「kind+id 两列谓词」；拼成 `payer_id` 会丢掉 kind 收窄（未来第二种 payer
// 会被静默算进组织桶）。
//
// **err 源不参与**：err_logs 没有 payer 列（0017 只给 usage_logs 加列）⇒ 组织口径的
// error_count 只覆盖 usage_logs 里的**已交付失败行**（error_type<>'none' 且
// commit_state 可计费）；纯拒绝行（notBillableErrSQL）无法归属到组织。这是契约事实，
// 不在写侧伪造。
var aggOrgEntityUsageSQL = `SELECT date_trunc('hour', created_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC',
       payer_id, COALESCE(model, ''),
	count(*), count(*) FILTER (WHERE error_type <> 'none'), sum(call_count),
	sum(input_tokens), sum(output_tokens), sum(total_tokens),
	sum(cache_read_tokens), sum(cache_creation_tokens),
	sum(cost), COALESCE(sum(raw_cost), 0),
	COALESCE(sum(ttft_ms), 0), count(ttft_ms), COALESCE(max(ttft_ms), 0)
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2 AND ` + billableSQL + `
	AND payer_kind = $3 AND payer_id IS NOT NULL
GROUP BY 1, 2, 3`

// aggOrgGroupHourlySQL usage_logs → `usage_org_group_hourly`（org×group×UTC 小时，
// K16-③「小时存、日读」）：维度恰两个（org × group），不含 model（三维交叉会爆炸）。
// 桶表达式与既有 `aggEntityDimCols`（stat_entity_agg.go 的实体维度列）
// **逐字同形**：`date_trunc('hour', created_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'`
// —— 小时桶才有「增量可重算 + 每轮成本有界」：DELETE+INSERT 范围 = 聚合窗口
// `[delFrom, delTo)`（5 分钟一轮的触发器只重算 1–2 小时窗口）；若存日桶，部分日
// 无法被覆盖 ⇒ 每轮必须重算「今天 00:00 → now」（20:00 时每轮 20 小时，
// 288 轮/天 ≈ 240× 当日数据重复扫描，round-1 评审否决的形态）。日粒度只在**读侧**
// 由 ≤24 个小时桶求和合成（`stat_org_query_repo.go`）。
//
// WHERE 谓词写在裸列 `created_at` 上（不包函数——包了列分区裁剪/索引资格全失效）。
// 谓词与组织实体桶逐字同源（billableSQL + payer_kind/payer_id 正面白名单）。
//
// **group_id 不 COALESCE 成 0**：本表有 `group_id → groups(id)` 外键（0020 的 DDL），
// 而 0/NULL 不代表任何真实分组 ⇒ `AND group_id IS NOT NULL` 只收真实分组行
// （未分组请求不出现在「按分组」切片；组织总量/按模型仍由 entity 桶全量覆盖，不丢
// 账）。groups 是软删（`deleted_at`），行恒在 ⇒ 非 NULL 的 group_id 必然满足外键
// （历史行最多停留在该分组的最后一段；硬删路径不存在）。
var aggOrgGroupHourlySQL = `SELECT date_trunc('hour', created_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC',
       payer_id, group_id,
       count(*), count(*) FILTER (WHERE error_type <> 'none'),
       sum(input_tokens), sum(output_tokens), sum(total_tokens), sum(cost)
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2 AND ` + billableSQL + `
	AND payer_kind = $3 AND payer_id IS NOT NULL AND group_id IS NOT NULL
GROUP BY 1, 2, 3
ORDER BY 1, 2, 3`

// aggEntityUsageSQLs / aggEntityErrLogSQLs 六查询 SQL 常量族（包初始化期按
// 白名单展开一次；键集 = statEntityCols 键集）。
var (
	aggEntityUsageSQLs  = map[string]string{}
	aggEntityErrLogSQLs = map[string]string{}
)

func init() {
	for et, col := range statEntityCols {
		aggEntityUsageSQLs[et] = fmt.Sprintf(aggEntityUsageSQLTpl, col)
		aggEntityErrLogSQLs[et] = fmt.Sprintf(aggEntityErrLogSQLTpl, col)
	}
}

// entityAggKey 实体桶合并键（跨源撞 key 判定：usage_logs 行与 err_logs 行同
// 维度可撞——合并累加；排序键 = 唯一索引列序）。
type entityAggKey struct {
	bucketTime time.Time
	entityType string
	entityID   int64
	model      string
}

func entityKeyOf(b *domain.EntityStatBucket) entityAggKey {
	return entityAggKey{bucketTime: b.BucketTime, entityType: b.EntityType,
		entityID: b.EntityID, model: b.Model}
}

// mergeEntityRow 跨源同 key 桶测量列累加（TTFT max 取大）。
func mergeEntityRow(dst, src *domain.EntityStatBucket) {
	dst.RequestCount += src.RequestCount
	dst.ErrorCount += src.ErrorCount
	dst.CallCount += src.CallCount
	dst.InputTokens += src.InputTokens
	dst.OutputTokens += src.OutputTokens
	dst.TotalTokens += src.TotalTokens
	dst.CacheReadTokens += src.CacheReadTokens
	dst.CacheCreationTokens += src.CacheCreationTokens
	dst.Cost += src.Cost
	dst.RawCost += src.RawCost
	dst.TTFTTotalMS += src.TTFTTotalMS
	dst.TTFTCount += src.TTFTCount
	if src.TTFTMaxMS > dst.TTFTMaxMS {
		dst.TTFTMaxMS = src.TTFTMaxMS
	}
}

// lessEntityStatBucket 桶确定性排序（排序键 = 唯一索引列序 bucket_time,
// entity_type, entity_id, model）。
func lessEntityStatBucket(a, b *domain.EntityStatBucket) bool {
	if !a.BucketTime.Equal(b.BucketTime) {
		return a.BucketTime.Before(b.BucketTime)
	}
	if a.EntityType != b.EntityType {
		return a.EntityType < b.EntityType
	}
	if a.EntityID != b.EntityID {
		return a.EntityID < b.EntityID
	}
	return a.Model < b.Model
}

// loadEntityAggRange 实体查询 + 双源合并（LoadAggRange 的 entity 半区；
// detailRows 不计实体查询——扫的是 cube 同批源行，重复计数会虚增观测口径）。
//
// P5 起多一条组织查询（第 4 种 entity_type='org'，只有 usage 源）：它是**同一重算
// 窗口**上的一次额外过滤扫描（`payer_kind='org'` 子集），不是对 usage_logs 的第二次
// 全量扫描——与既有六条查询共享窗口边界与谓词常量。组织桶与 account/user/key 同表
// 同事务写入（usage_entity_stats 以 entity_type/id 泛化，零 DDL）。
func (r *StatRepo) loadEntityAggRange(ctx context.Context, from, to time.Time) ([]*domain.EntityStatBucket, error) {
	merged := make(map[entityAggKey]*domain.EntityStatBucket)
	for _, et := range []string{statEntityAccount, statEntityUser, statEntityKey} {
		if err := r.scanEntityUsageRows(ctx, aggEntityUsageSQLs[et], et, from, to, merged); err != nil {
			return nil, err
		}
		if err := r.scanEntityErrRows(ctx, aggEntityErrLogSQLs[et], et, from, to, merged); err != nil {
			return nil, err
		}
	}
	// 组织维度：usage_logs 单源（err_logs 无 payer 列），谓词多一个 kind 参数。
	if err := r.scanEntityUsageRows(ctx, aggOrgEntityUsageSQL, statEntityOrg, from, to, merged, domain.PayerKindOrg); err != nil {
		return nil, err
	}
	out := make([]*domain.EntityStatBucket, 0, len(merged))
	for _, b := range merged {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return lessEntityStatBucket(out[i], out[j]) })
	return out, nil
}

// upsertEntity 同 key 桶合并累加（跨源撞 key：usage 行 vs errlog 行）。
func upsertEntity(merged map[entityAggKey]*domain.EntityStatBucket, b *domain.EntityStatBucket) {
	key := entityKeyOf(b)
	if m2, ok := merged[key]; ok {
		mergeEntityRow(m2, b)
	} else {
		merged[key] = b
	}
}

// scanEntityUsageRows usage 源扫描（列序 = 维度 3 + 计数 2 + call + tokens×5 +
// cost/raw + TTFT×3；pgx Scan 需逐行独立地址）。extraArgs 接在窗口两参之后
// （组织桶多一个 payer_kind 参数；既有六查询无额外参数）。
func (r *StatRepo) scanEntityUsageRows(ctx context.Context, sql, entityType string, from, to time.Time, merged map[entityAggKey]*domain.EntityStatBucket, extraArgs ...any) error {
	args := make([]any, 0, 2+len(extraArgs))
	args = append(args, from, to)
	args = append(args, extraArgs...)
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			bt                                                                    time.Time
			eid                                                                   int64
			model                                                                 string
			req, errN, call, in, out, tot, cr, cc, cost, raw, ttftS, ttftC, ttftM int64
		)
		if err := rows.Scan(&bt, &eid, &model, &req, &errN, &call, &in, &out, &tot,
			&cr, &cc, &cost, &raw, &ttftS, &ttftC, &ttftM); err != nil {
			return err
		}
		upsertEntity(merged, &domain.EntityStatBucket{
			BucketTime: bt, EntityType: entityType, EntityID: eid, Model: model,
			RequestCount: req, ErrorCount: errN, CallCount: call,
			InputTokens: in, OutputTokens: out, TotalTokens: tot,
			CacheReadTokens: cr, CacheCreationTokens: cc, Cost: cost, RawCost: raw,
			TTFTTotalMS: ttftS, TTFTCount: ttftC, TTFTMaxMS: ttftM,
		})
	}
	return rows.Err()
}

// scanEntityErrRows errlog 源扫描（仅两计数列——瘦表无测量列，恒零值入桶）。
func (r *StatRepo) scanEntityErrRows(ctx context.Context, sql, entityType string, from, to time.Time, merged map[entityAggKey]*domain.EntityStatBucket) error {
	rows, err := r.pool.Query(ctx, sql, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var bt time.Time
		var eid int64
		var model string
		var req, errN int64
		if err := rows.Scan(&bt, &eid, &model, &req, &errN); err != nil {
			return err
		}
		upsertEntity(merged, &domain.EntityStatBucket{
			BucketTime: bt, EntityType: entityType, EntityID: eid, Model: model,
			RequestCount: req, ErrorCount: errN,
		})
	}
	return rows.Err()
}

// usageEntityStatsInsertCols 实体桶 INSERT 列（与 usage_entity_stats DDL v2.1
// 列序一致；不含 id——DEFAULT nextval；无 hist 列）。
var usageEntityStatsInsertCols = []string{
	"bucket_time", "entity_type", "entity_id", "model",
	"request_count", "error_count", "call_count",
	"input_tokens", "output_tokens", "total_tokens",
	"cache_read_tokens", "cache_creation_tokens", "cost", "raw_cost",
	"ttft_total_ms", "ttft_count", "ttft_max_ms", "updated_at",
}

// insertEntityStatBuckets 参数化批量 INSERT（entity；列序 =
// usageEntityStatsInsertCols；18 列 × 500 ≈ 9k 参数，PG 上限安全）。
func insertEntityStatBuckets(ctx context.Context, tx pgx.Tx, rows []*domain.EntityStatBucket, now time.Time) error {
	argRows := make([][]any, len(rows))
	for i, b := range rows {
		argRows[i] = []any{
			b.BucketTime, b.EntityType, b.EntityID, b.Model,
			b.RequestCount, b.ErrorCount, b.CallCount,
			b.InputTokens, b.OutputTokens, b.TotalTokens,
			b.CacheReadTokens, b.CacheCreationTokens, b.Cost, b.RawCost,
			b.TTFTTotalMS, b.TTFTCount, b.TTFTMaxMS, now,
		}
	}
	return batchInsertExec(ctx, tx, "usage_entity_stats", usageEntityStatsInsertCols, argRows)
}

// —— 组织×分组×UTC 小时桶（usage_org_group_hourly，P5；K16-③ 小时存、日读） ——

// utcDay 把任意时刻折成 UTC 日历日 00:00:00Z（**读侧**日合成与测试断言的规范形；
// 持久面桶是小时桶，日只是读取面的派生根，不落库）。
func utcDay(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

// utcHour 把时刻折成 UTC 整点（写侧桶规范形；与 SQL 的 date_trunc 同义）。
func utcHour(t time.Time) time.Time { return t.UTC().Truncate(time.Hour) }

// loadOrgGroupHourlyRange 组织×分组×UTC 小时桶的源查询：重算范围与 cube/entity
// **完全同一窗口** `[from, to)`（由 worker 的 `[trunc_hour(W), trunc_hour(T)+1h)`
// 给出，默认 5 分钟一轮 ⇒ 每轮只扫 1–2 小时窗口）。**不扩窗**——日粒度只在读取面
// 由 ≤24 个小时桶合成；整日扩窗是旧日桶写法的 240× 重复扫描（round-1 评审否决）。
func (r *StatRepo) loadOrgGroupHourlyRange(ctx context.Context, from, to time.Time) ([]*domain.OrgGroupHourlyBucket, error) {
	rows, err := r.pool.Query(ctx, aggOrgGroupHourlySQL, from, to, domain.PayerKindOrg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*domain.OrgGroupHourlyBucket, 0, 64)
	for rows.Next() {
		var (
			b                     domain.OrgGroupHourlyBucket
			req, errN, in, o, tot int64
		)
		if err := rows.Scan(&b.BucketTime, &b.OrgID, &b.GroupID, &req, &errN, &in, &o, &tot, &b.Cost); err != nil {
			return nil, err
		}
		b.BucketTime = utcHour(b.BucketTime)
		b.RequestCount, b.ErrorCount = req, errN
		b.InputTokens, b.OutputTokens, b.TotalTokens = in, o, tot
		out = append(out, &b)
	}
	return out, rows.Err()
}

// orgGroupHourlyInsertCols 组织小时桶 INSERT 列（与 0020 的 usage_org_group_hourly
// DDL 列序一致；updated_at 恒由调用方 now 显式给定）。
var orgGroupHourlyInsertCols = []string{
	"org_id", "bucket_time", "group_id",
	"request_count", "error_count",
	"input_tokens", "output_tokens", "total_tokens", "cost", "updated_at",
}

// orgGroupHourlyUpsert org×小时×组唯一键上的**覆盖写**：DELETE 清掉重算窗口
// `[delFrom, delTo)` 的行后，正常路径是纯 INSERT；ON CONFLICT DO UPDATE 是幂等的
// 第二道保障（并发重放/残留行不会翻倍——`= EXCLUDED.*` 是覆盖不是累加）。
const orgGroupHourlyUpsert = ` ON CONFLICT (org_id, bucket_time, group_id) DO UPDATE SET
	request_count = EXCLUDED.request_count, error_count = EXCLUDED.error_count,
	input_tokens = EXCLUDED.input_tokens, output_tokens = EXCLUDED.output_tokens,
	total_tokens = EXCLUDED.total_tokens, cost = EXCLUDED.cost,
	updated_at = EXCLUDED.updated_at`

// insertOrgGroupHourlyBuckets 组织小时桶批量覆盖写（列序 = orgGroupHourlyInsertCols；
// 单批 ≤ statsAggBatchSize 行：10 列 × 500 = 5k 参数，PG 上限安全）。
func insertOrgGroupHourlyBuckets(ctx context.Context, tx pgx.Tx, rows []*domain.OrgGroupHourlyBucket, now time.Time) error {
	argRows := make([][]any, len(rows))
	for i, b := range rows {
		argRows[i] = []any{
			b.OrgID, b.BucketTime, b.GroupID,
			b.RequestCount, b.ErrorCount,
			b.InputTokens, b.OutputTokens, b.TotalTokens, b.Cost, now,
		}
	}
	return batchInsertExecOnConflict(ctx, tx, "usage_org_group_hourly", orgGroupHourlyInsertCols, argRows, orgGroupHourlyUpsert)
}
