// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// stat_org_query_repo.go 组织/用户报表的**只读聚合桶**查询面（P5，K15）。
//
// # 铁律：统计面任何查询不得触达 usage_logs
//
// 本文件的五条 SQL 只读聚合桶：
//   - `usage_entity_stats` 的 `entity_type='org'` 桶（组织总量 + 组织×模型；小时桶，
//     **读时**按 UTC 日合成——K16-③「小时存、日读」，读时对 ≤24 个桶求和）；
//   - `usage_entity_stats` 的 `entity_type='key'` 桶（用户自己的 key 用量；零 DDL）；
//   - `usage_org_group_hourly`（组织×分组×UTC 小时桶；0020 新表，按天分区；日粒度
//     读时合成）——**默认读面按组聚合 ≤100 行，`?group_id=` 才读该组按日序列**；
//     永不返回「天 × 组」全交叉（F2 有界读面）。
//
// 为什么不是现聚合：实测单组织独占 300 万行时 usage_logs 走 parallel Seq Scan ×30，
// 0.88–1.08s/请求（spec K15 的裁决依据）。门禁：
// `TestStatsSurfacesIgnoreUsageLogs`（AST：报告读面文件的字符串字面量不得出现
// usage_logs）+ `TestOrgUsageReportPlanUsesEntityStatsPartitions`（EXPLAIN：计划
// relation 集只含 usage_entity_stats 分区、不含 usage_logs，且上界可下推裁剪）。
//
// # 谓词与分桶规范
//
//   - 过滤列（`bucket_time`）**不包函数**——上下界直接落在列上，
//     分区裁剪与索引资格才成立；`AT TIME ZONE 'UTC'`/`::date` 只出现在**输出**分组
//     表达式里（日粒度是**读时**由 ≤24 个小时桶求和合成的，落库只有小时桶）。
//   - 日归属固定 UTC（与写侧 bucket_time 恒 UTC 整点同源；浏览器时区只活在既有
//     /stats 的读取面，本报表不引入第二套时区口径）。
//   - 组织维度由 `entity_type='org' AND entity_id=组织 id` 收死（不把
//     `payer_kind/payer_id` 拼进 entity_id——K16-⑤ 禁编码）。
//   - 查询级 deadline（orgReportQueryTimeout，与对账共用）——不用全局
//     statement_timeout（那会杀 admin 面 ScanStats 大窗口聚合）。

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/is7qin/c3api/internal/domain"
)

// orgUsageDayModelSelect 组织用量查询的投影/分组前缀（day × model + 六测量列）。
// 与 key 查询同形（同一组测量列与同一折算语义），但分开命名以保留各自的
// 「维度 = 实体轴 × model」语义注释。
const orgUsageDayModelSelect = `SELECT (bucket_time AT TIME ZONE 'UTC')::date,
       COALESCE(model, ''),
       COALESCE(sum(request_count), 0)::bigint,
       COALESCE(sum(error_count), 0)::bigint,
       COALESCE(sum(input_tokens), 0)::bigint,
       COALESCE(sum(output_tokens), 0)::bigint,
       COALESCE(sum(total_tokens), 0)::bigint,
       COALESCE(sum(cost), 0)::bigint
FROM usage_entity_stats
WHERE bucket_time >= $1 AND bucket_time < $2
  AND entity_type = $3 AND entity_id = $4`

// orgUsageByDayModelSQL 组织用量按 UTC 日 × 模型分组（$5 = 可选 model 过滤，
// 由调用方二选一——不写 `($5 = ” OR model = $5)`，那种形态会让计划器放弃常量折叠）。
//
// 维度 = (day, model) 的**读时**组合：写侧桶是 (hour, org, model) 两维（K16-②，
// org 与 model 都不属高基数互交禁区），日折算是 ≤24 个桶求和——不新增桶、不交叉
// group（K16-①：org×model×group 永不出现）。
const orgUsageByDayModelSQL = orgUsageDayModelSelect + `
GROUP BY 1, 2
ORDER BY 1, 2`

// orgUsageByDayModelFilteredSQL 同上 + 单模型过滤（$5 = 模型名）。
const orgUsageByDayModelFilteredSQL = orgUsageDayModelSelect + ` AND model = $5
GROUP BY 1, 2
ORDER BY 1, 2`

// orgUsageByGroupAggSQL 组织×分组用量的**默认读面**：窗口内按分组聚合，
// **按组**返回（≤100 行）——不返回「天 × 组」全交叉（裁决实测 180d/100 组
// 全交叉 = 18,000 行 / 2.3MB JSON、无分页；F2 把默认读面收敛为按组汇总）。
//
// **窗口总额必须精确到 LIMIT 之前**（P5 复验 G3 addendum）：授予是替换语义 ⇒ 180 天
// 窗口内历史 group_id 可累积 >100；若把「截断后各行相加」当总额，总额会静默偏小。
// 6 个测量列用窗口函数 `SUM(SUM(x)) OVER ()` 在 **LIMIT 之前**求和、`count(*) OVER ()`
// 求分组总数——一次查询、一趟扫描、总额精确（禁止"LIMIT 后各自求和当总额"）。
//
// 行数上界 = 单组织窗口内的活跃分组数：结构性上限 100 来自
// `PUT /organizations/{id}/group-assignments`（service 的 orgMaxGroups）；防御性
// LIMIT 兜住「窗口内多次替换授予 ⇒ 历史 group_id 累积超过 100」的边角（报表是运营
// 视图，不是计费事实；按 group_id 升序截断，行为确定 + 回执显式 truncated/total_groups）。
// 谓词写在裸列 bucket_time 上（分区裁剪 + PK 前缀），不读 usage_logs（K15）。
var orgUsageByGroupAggSQL = `SELECT group_id,
       COALESCE(sum(request_count), 0)::bigint,
       COALESCE(sum(error_count), 0)::bigint,
       COALESCE(sum(input_tokens), 0)::bigint,
       COALESCE(sum(output_tokens), 0)::bigint,
       COALESCE(sum(total_tokens), 0)::bigint,
       COALESCE(sum(cost), 0)::bigint,
       COALESCE(sum(sum(request_count)) OVER (), 0)::bigint,
       COALESCE(sum(sum(error_count)) OVER (), 0)::bigint,
       COALESCE(sum(sum(input_tokens)) OVER (), 0)::bigint,
       COALESCE(sum(sum(output_tokens)) OVER (), 0)::bigint,
       COALESCE(sum(sum(total_tokens)) OVER (), 0)::bigint,
       COALESCE(sum(sum(cost)) OVER (), 0)::bigint,
       count(*) OVER ()::bigint
FROM usage_org_group_hourly
WHERE org_id = $1 AND bucket_time >= $2 AND bucket_time < $3
GROUP BY group_id
ORDER BY group_id
LIMIT ` + strconv.Itoa(domain.OrgMaxGroups)

// orgUsageByGroupDaySQL 组织×分组用量的**可选读面**（`?group_id=` 才走）：
// 只看该组的逐日序列——行数上界 = 窗口覆盖的 UTC 日历日数（窗口 = days×24h，
// 未对齐日界时最多 days+1 行），远小于「天 × 组」全交叉。
// `(bucket_time AT TIME ZONE 'UTC')::date` 把 ≤24 个小时桶折成一行（K16-③ 小时存、
// 日读）；GROUP BY 只含日 ⇒ 每行恰一个 group（$4 收死）。
var orgUsageByGroupDaySQL = `SELECT (bucket_time AT TIME ZONE 'UTC')::date,
       group_id,
       COALESCE(sum(request_count), 0)::bigint,
       COALESCE(sum(error_count), 0)::bigint,
       COALESCE(sum(input_tokens), 0)::bigint,
       COALESCE(sum(output_tokens), 0)::bigint,
       COALESCE(sum(total_tokens), 0)::bigint,
       COALESCE(sum(cost), 0)::bigint
FROM usage_org_group_hourly
WHERE org_id = $1 AND bucket_time >= $2 AND bucket_time < $3 AND group_id = $4
GROUP BY 1, 2
ORDER BY 1`

// userKeyUsageDaySelect 用户 key 用量查询的投影/分组前缀（day × key + 六测量列）。
const userKeyUsageDaySelect = `SELECT (bucket_time AT TIME ZONE 'UTC')::date, entity_id,
       COALESCE(sum(request_count), 0)::bigint,
       COALESCE(sum(error_count), 0)::bigint,
       COALESCE(sum(input_tokens), 0)::bigint,
       COALESCE(sum(output_tokens), 0)::bigint,
       COALESCE(sum(total_tokens), 0)::bigint,
       COALESCE(sum(cost), 0)::bigint
FROM usage_entity_stats
WHERE bucket_time >= $1 AND bucket_time < $2
  AND entity_type = $3 AND entity_id = ANY($4)`

// userKeyUsageByDaySQL 用户 key 用量（$5 = 可选 model 过滤，二选一）。
const userKeyUsageByDaySQL = userKeyUsageDaySelect + `
GROUP BY 1, 2
ORDER BY 1, 2`

// userKeyUsageByDayFilteredSQL 同上 + 单模型过滤（$5 = 模型名）。
const userKeyUsageByDayFilteredSQL = userKeyUsageDaySelect + ` AND model = $5
GROUP BY 1, 2
ORDER BY 1, 2`

// orgUsageRow 组织用量查询的一行（day × model，测量列已折成结构）。
type orgUsageRow struct {
	day   time.Time
	model string
	m     domain.OrgUsageMeasures
}

// scanOrgUsageRows 扫描「day, model, 六测量列」形态的行（org 与 key 两条查询同列序；
// key 查询的第二列是 entity_id 数值，调用方另扫）。day 一律规范成 UTC 日历日
// （pgx 把 date 解成 time.Time，这里再折一次防会话时区漂移）。
func (r *StatRepo) scanOrgUsageRows(ctx context.Context, sql string, args ...any) ([]orgUsageRow, error) {
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]orgUsageRow, 0, 64)
	for rows.Next() {
		var row orgUsageRow
		if err := rows.Scan(&row.day, &row.model,
			&row.m.Requests, &row.m.Errors, &row.m.InputTokens, &row.m.OutputTokens,
			&row.m.TotalTokens, &row.m.Cost); err != nil {
			return nil, err
		}
		row.day = utcDay(row.day)
		out = append(out, row)
	}
	return out, rows.Err()
}

// foldOrgUsageRows 把 (day × model) 行折成两份视图：逐日合计（daily，按日升序）与
// 按模型合计（models，按模型名升序；model 过滤时只剩一项）。折算是纯加法，与
// 读时内容等价（日行由小时桶求和合成，折算次序无关）。
func foldOrgUsageRows(rows []orgUsageRow) ([]domain.OrgUsageDay, []domain.OrgUsageModel) {
	dayIdx := make(map[time.Time]int, len(rows))
	modelIdx := make(map[string]int, len(rows))
	daily := make([]domain.OrgUsageDay, 0, len(rows))
	models := make([]domain.OrgUsageModel, 0, len(rows))
	for _, row := range rows {
		i, ok := dayIdx[row.day]
		if !ok {
			i = len(daily)
			dayIdx[row.day] = i
			daily = append(daily, domain.OrgUsageDay{Day: row.day})
		}
		daily[i].Add(row.m)
		j, ok := modelIdx[row.model]
		if !ok {
			j = len(models)
			modelIdx[row.model] = j
			models = append(models, domain.OrgUsageModel{Model: row.model})
		}
		models[j].Add(row.m)
	}
	// 行已按 (day, model) 升序 ⇒ daily 天然升序；models 显式按名排序（确定性输出）。
	sort.Slice(models, func(a, b int) bool { return models[a].Model < models[b].Model })
	return daily, models
}

// OrgUsageByDayAndModel 组织用量的读面（GET /organizations/{id}/usage 与
// GET /api/user/org/usage）：`entity_type='org'` 桶按 UTC 日折算 + 按模型汇总。
// model 非空 = 只统计该模型（SQL 参数化过滤；空 = 全模型）。
func (r *StatRepo) OrgUsageByDayAndModel(ctx context.Context, orgID int64, from, to time.Time, model string) ([]domain.OrgUsageDay, []domain.OrgUsageModel, error) {
	if r.pool == nil {
		return nil, nil, fmt.Errorf("stat repo: pgx pool not configured (repository.NewWithPG); cannot read org usage buckets")
	}
	if orgID <= 0 {
		return nil, nil, fmt.Errorf("stat repo: org usage bucket read requires org id > 0")
	}
	ctx, cancel := context.WithTimeout(ctx, orgReportQueryTimeout)
	defer cancel()
	sql := orgUsageByDayModelSQL
	args := []any{from, to, statEntityOrg, orgID}
	if model != "" {
		sql = orgUsageByDayModelFilteredSQL
		args = append(args, model)
	}
	rows, err := r.scanOrgUsageRows(ctx, sql, args...)
	if err != nil {
		return nil, nil, err
	}
	daily, models := foldOrgUsageRows(rows)
	return daily, models, nil
}

// OrgUsageByGroup 组织×分组用量的读面（GET .../usage/by-group 与 owner usage 的
// 「按分组」汇总）——**默认按组聚合（≤100 行）**；`groupID > 0` 时才读取该组的
// 逐日序列（≤ 窗口覆盖的 UTC 日数）。**永不返回「天 × 组」全交叉**（F2：裁决实测
// 180d/100 组 = 18,000 行 / 2.3MB、无分页；有界读面的唯一实现就是本函数）。
//
//   - groupID <= 0（默认模式）：只执行按组聚合 SQL，daily 返回空切片；窗口总量由
//     SQL 窗口函数给出（**LIMIT 之前**的精确总和 + 分组总数——见 orgUsageByGroupAggSQL）；
//   - groupID > 0（可选模式）：只执行该组的按日 SQL，groups 由日行折叠成**一行**
//     （窗口汇总与 daily 同源，避免第二条 SQL 的第二份快照）。
//
// 语义边界：by-group 只覆盖**有分组**的请求（写侧 `group_id IS NOT NULL`；未分组请求
// 仍在组织总量/按模型里，见 `stat_entity_agg.go` 的 aggOrgGroupHourlySQL 注释）。
func (r *StatRepo) OrgUsageByGroup(ctx context.Context, orgID int64, from, to time.Time, groupID int64) ([]domain.OrgUsageGroupDay, []domain.OrgUsageGroup, domain.OrgUsageGroupWindow, error) {
	if r.pool == nil {
		return nil, nil, domain.OrgUsageGroupWindow{}, fmt.Errorf("stat repo: pgx pool not configured (repository.NewWithPG); cannot read org group buckets")
	}
	if orgID <= 0 {
		return nil, nil, domain.OrgUsageGroupWindow{}, fmt.Errorf("stat repo: org group bucket read requires org id > 0")
	}
	if groupID < 0 {
		return nil, nil, domain.OrgUsageGroupWindow{}, fmt.Errorf("stat repo: org group bucket read requires group id >= 0 (0 = window aggregate)")
	}
	ctx, cancel := context.WithTimeout(ctx, orgReportQueryTimeout)
	defer cancel()
	if groupID == 0 {
		groups, window, err := r.orgUsageByGroupAggregate(ctx, orgID, from, to)
		if err != nil {
			return nil, nil, domain.OrgUsageGroupWindow{}, err
		}
		return []domain.OrgUsageGroupDay{}, groups, window, nil
	}
	dayRows, err := r.orgUsageByGroupDaily(ctx, orgID, from, to, groupID)
	if err != nil {
		return nil, nil, domain.OrgUsageGroupWindow{}, err
	}
	// 窗口汇总从同一份日行折叠（不跑第二条 SQL）：与 daily 同快照。
	var sum domain.OrgUsageMeasures
	for _, row := range dayRows {
		sum.Add(row.OrgUsageMeasures)
	}
	groups := make([]domain.OrgUsageGroup, 0, 1)
	window := domain.OrgUsageGroupWindow{OrgUsageMeasures: sum}
	if len(dayRows) > 0 {
		groups = append(groups, domain.OrgUsageGroup{GroupID: groupID, OrgUsageMeasures: sum})
		window.TotalGroups = 1
	}
	return dayRows, groups, window, nil
}

// orgUsageByGroupAggregate 默认模式：窗口内按组聚合（≤domain.OrgMaxGroups 行）+
// **LIMIT 之前**的精确窗口总量（orgUsageByGroupAggSQL 的窗口函数列）。
func (r *StatRepo) orgUsageByGroupAggregate(ctx context.Context, orgID int64, from, to time.Time) ([]domain.OrgUsageGroup, domain.OrgUsageGroupWindow, error) {
	rows, err := r.pool.Query(ctx, orgUsageByGroupAggSQL, orgID, from, to)
	if err != nil {
		return nil, domain.OrgUsageGroupWindow{}, err
	}
	defer rows.Close()
	groups := make([]domain.OrgUsageGroup, 0, 16)
	var window domain.OrgUsageGroupWindow
	for rows.Next() {
		var (
			g domain.OrgUsageGroup
			m domain.OrgUsageMeasures
		)
		if err := rows.Scan(&g.GroupID,
			&m.Requests, &m.Errors, &m.InputTokens, &m.OutputTokens, &m.TotalTokens, &m.Cost,
			&window.Requests, &window.Errors, &window.InputTokens, &window.OutputTokens,
			&window.TotalTokens, &window.Cost, &window.TotalGroups); err != nil {
			return nil, domain.OrgUsageGroupWindow{}, err
		}
		g.OrgUsageMeasures = m
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, domain.OrgUsageGroupWindow{}, err
	}
	return groups, window, nil
}

// orgUsageByGroupDaily 可选模式：单个分组的逐日序列（≤ 窗口覆盖的 UTC 日数）。
func (r *StatRepo) orgUsageByGroupDaily(ctx context.Context, orgID int64, from, to time.Time, groupID int64) ([]domain.OrgUsageGroupDay, error) {
	rows, err := r.pool.Query(ctx, orgUsageByGroupDaySQL, orgID, from, to, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	dayRows := make([]domain.OrgUsageGroupDay, 0, 32)
	for rows.Next() {
		var (
			row domain.OrgUsageGroupDay
			m   domain.OrgUsageMeasures
		)
		if err := rows.Scan(&row.Day, &row.GroupID,
			&m.Requests, &m.Errors, &m.InputTokens, &m.OutputTokens, &m.TotalTokens, &m.Cost); err != nil {
			return nil, err
		}
		row.Day = utcDay(row.Day)
		row.OrgUsageMeasures = m
		dayRows = append(dayRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return dayRows, nil
}

// UserKeyUsageByDayAndKey 用户自己的 key 用量（GET /api/user/stats/keys）：
// 逐日合计 + 逐 key 合计。keyIDs 必须先经服务层用**当前用户名下**的 key 元数据
// 填充（本方法只按 id 集合聚合，不做授权判定——授权由 service 的 key 列表收死：
// 用户面传入的 key id 集合永远来自 `ListKeysByUser(userID)`）。
func (r *StatRepo) UserKeyUsageByDayAndKey(ctx context.Context, keyIDs []int64, from, to time.Time, model string) ([]domain.UserKeyUsageDay, []domain.UserKeyUsage, error) {
	if r.pool == nil {
		return nil, nil, fmt.Errorf("stat repo: pgx pool not configured (repository.NewWithPG); cannot read key usage buckets")
	}
	if len(keyIDs) == 0 {
		return nil, nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, orgReportQueryTimeout)
	defer cancel()
	sql := userKeyUsageByDaySQL
	args := []any{from, to, statEntityKey, keyIDs}
	if model != "" {
		sql = userKeyUsageByDayFilteredSQL
		args = append(args, model)
	}
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	type keyDayRow struct {
		day   time.Time
		keyID int64
		m     domain.OrgUsageMeasures
	}
	scanned := make([]keyDayRow, 0, 64)
	for rows.Next() {
		var row keyDayRow
		if err := rows.Scan(&row.day, &row.keyID,
			&row.m.Requests, &row.m.Errors, &row.m.InputTokens, &row.m.OutputTokens,
			&row.m.TotalTokens, &row.m.Cost); err != nil {
			return nil, nil, err
		}
		row.day = utcDay(row.day)
		scanned = append(scanned, row)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	dayIdx := make(map[time.Time]int, 16)
	daily := make([]domain.UserKeyUsageDay, 0, 16)
	keyIdx := make(map[int64]int, len(keyIDs))
	keys := make([]domain.UserKeyUsage, 0, len(keyIDs))
	for _, row := range scanned {
		i, ok := dayIdx[row.day]
		if !ok {
			i = len(daily)
			dayIdx[row.day] = i
			daily = append(daily, domain.UserKeyUsageDay{Day: row.day})
		}
		daily[i].Add(row.m)
		j, ok := keyIdx[row.keyID]
		if !ok {
			j = len(keys)
			keyIdx[row.keyID] = j
			keys = append(keys, domain.UserKeyUsage{KeyID: row.keyID})
		}
		keys[j].Add(row.m)
	}
	return daily, keys, nil
}
