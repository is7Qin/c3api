// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/group"
	"github.com/is7qin/c3api/internal/ent/template"
)

// StatRepo 统计仓库（spec 2026-08-14 离线聚合化 + spec 2026-08-23 v2 重构）：
// 离线聚合写入面（LoadAggRange/AggregateRange——cube 两源 + 实体六查询）、
// 读取面（stat_query_repo.go StatsTrend 族）与 overview 聚合面（SummarizeStats/
// ScanStatsDays）全部经 pgx 原生池直查直写——ent client 仅用于资源计数等非
// 统计面（usage_stats 含 bigint[] 数组列，ent 无类型，ent carve-out）。
// pool 由 NewWithPG 构造注入（生产 main.go 注入 OpenPG 池；与 ent driver 同
// DSN 共享连接上限）。usage_stats / usage_entity_stats 均为分区表（
// PG DELETE 不释放空间，保留清理必须 DROP 分区 O(1)）——清理由
// retention worker 经 PartitionRepo 执行；两表只由离线聚合 worker 写入
// （DELETE+INSERT 覆盖语义，无双写者、无 merge 累加——issue 教训）。
type StatRepo struct {
	client *ent.Client
	pool   *pgxpool.Pool
}

// —— 离线聚合写入面（spec 2026-08-14 §3；单一写者：usage_stats 只由聚合 worker 写入） ——

// statsAggBatchSize 单条批量 INSERT 的桶数（18 列 × 500 ≈ 9k 参数，PG 参数
// 上限 65535 安全；沿用 statBatchSize 纪律——离线聚合每 5 分钟一轮，冷路径）。
const statsAggBatchSize = 500

// statsAggLockKey 聚合 worker 会话级 advisory lock 键（固定魔数——多实例以
// 同一键互斥，仅一个实例执行聚合；键值任意恒定即可）。
const statsAggLockKey int64 = 0x53746174 // "Stat"

// ttftHistBounds TTFT 直方图 10 档下界（spec 2026-08-14 §1）：[0,50) [50,100)
// [100,200) [200,400) [400,800) [800,1600) [1600,3200) [3200,6400) [6400,12800)
// [12800,∞)。SQL 侧逐档 count(*) FILTER 条件（aggHistExpr）与 DDL DEFAULT 均
// 与档位钉死同步；本表仅供查询侧插值（唯一事实源 = SQL FILTER 条件）。
var ttftHistBounds = []int64{0, 50, 100, 200, 400, 800, 1600, 3200, 6400, 12800}

// ttftZeroHist 全零直方图（错误桶 TTFT 恒 0 的 INSERT 参数形态；len = 10）。
var ttftZeroHist = make([]int64, len(ttftHistBounds))

// mergeHist 直方图逐元素合并（array_agg 带回 [][]int64，Go 侧合并——加法交换
// 序无关；行数 ≤ 30 天 × 维度，数组 ≤ 24×10 元素/行，O(万级)，不违反"不拉全行
// 聚合"纪律）。
func mergeHist(dst, src []int64) {
	for i := range src {
		if i >= len(dst) {
			break
		}
		dst[i] += src[i]
	}
}

// TTFTPercentileMS 直方图桶内线性插值（spec 2026-08-14 §1 公式钉死；rewrite
// spec 2026-08-14 插值复用契约：/stats + /api/user/stats 端点经本导出函数共用——
// overview 查询与端点插值同一实现，无第二份逻辑）：
// low + (rank − cumBelow) / bucketCount × width；rank = ceil(p × N)（nearest-
// rank）；落在顶桶 [12800, ∞) → 返回下界 12800（**顶桶不可插值**——无上界，
// 注释标注；返回下界是保守下限口径）。无样本（N = 0）→ 0。
func TTFTPercentileMS(hist []int64, n int64, p float64) int64 {
	if n <= 0 {
		return 0
	}
	rank := min(max(int64(math.Ceil(p*float64(n))), 1), n)
	var cum int64
	for i, cnt := range hist {
		if i >= len(ttftHistBounds) {
			break
		}
		if cnt == 0 {
			continue
		}
		if cum+cnt >= rank {
			low := ttftHistBounds[i]
			if i == len(ttftHistBounds)-1 {
				return low // 顶桶回落（无上界不可插值）
			}
			width := ttftHistBounds[i+1] - low
			frac := float64(rank-cum) / float64(cnt)
			return low + int64(frac*float64(width))
		}
		cum += cnt
	}
	return ttftHistBounds[len(ttftHistBounds)-1] // 防御：hist 为空/全零 → 顶桶下界
}

// TTFTAvgMS TTFT 均值（查询侧 Go 除——SQL 只 sum/count/max，spec P3 措辞）；
// 无样本 → 0。除法后 math.Round 收敛整数毫秒（裸浮点
// 直出——dashboard 显示 322.96317829457365；毫秒语义整数，契约 number 不变）。
func (s *StatSummary) TTFTAvgMS() float64 {
	if s.TTFTCount <= 0 {
		return 0
	}
	return math.Round(float64(s.TTFTTotalMS) / float64(s.TTFTCount))
}

// TTFTPercentileMS p 分位（nearest-rank + 桶内线性插值；无样本 → 0）。
func (s *StatSummary) TTFTPercentileMS(p float64) int64 {
	return TTFTPercentileMS(s.TTFTHist, s.TTFTCount, p)
}

// TTFTAvgMS StatDayAgg 版（同上；日桶无样本 → 0；同款 math.Round 收敛）。
func (d *StatDayAgg) TTFTAvgMS() float64 {
	if d.TTFTCount <= 0 {
		return 0
	}
	return math.Round(float64(d.TTFTTotalMS) / float64(d.TTFTCount))
}

// TTFTPercentileMS StatDayAgg 版（同上）。
func (d *StatDayAgg) TTFTPercentileMS(p float64) int64 {
	return TTFTPercentileMS(d.TTFTHist, d.TTFTCount, p)
}

// aggDimCols cube 两查询共享维度列前缀（v2 三维：hour × group × model；重算
// 范围 [from,to) 占位 $1/$2）。usage_logs/err_logs 的 group_id 可空列 COALESCE
// 归零——GROUP BY 位置引用与 INSERT NOT NULL 一致（无主行归 0 组保留——cube
// 是平台总卷；与实体卷积表的 IS NOT NULL 丢弃语义有意不对称，见
// stat_entity_agg.go）；model 列两表均 NOT NULL，COALESCE 防御性保留（spec
// SQL 形状钉死）。小时桶 UTC 墙钟截断——持久化面规范 UTC（浏览器时区只活在
// 读取面：固定整点无 DST 时区在 cube 上 AT TIME ZONE 重组，其余走
// stat_raw_read.go 原始行精确聚合），会话 TimeZone 无关，与 usage_stats
// 分区键对齐。
var aggDimCols = `date_trunc('hour', created_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC',
       COALESCE(group_id, 0), COALESCE(model, '')`

// aggHistExpr 直方图 10 档 count(*) FILTER（PG 原生，零自定义聚合；档位边界
// 与 ttftHistBounds/DDL DEFAULT 钉死同步）。ttft_ms 可空（非流式/失败路径
// NULL），FILTER 恒 false 即不计档。
var aggHistExpr = `ARRAY[count(*) FILTER (WHERE ttft_ms < 50),
       count(*) FILTER (WHERE ttft_ms >= 50 AND ttft_ms < 100),
       count(*) FILTER (WHERE ttft_ms >= 100 AND ttft_ms < 200),
       count(*) FILTER (WHERE ttft_ms >= 200 AND ttft_ms < 400),
       count(*) FILTER (WHERE ttft_ms >= 400 AND ttft_ms < 800),
       count(*) FILTER (WHERE ttft_ms >= 800 AND ttft_ms < 1600),
       count(*) FILTER (WHERE ttft_ms >= 1600 AND ttft_ms < 3200),
       count(*) FILTER (WHERE ttft_ms >= 3200 AND ttft_ms < 6400),
       count(*) FILTER (WHERE ttft_ms >= 6400 AND ttft_ms < 12800),
       count(*) FILTER (WHERE ttft_ms >= 12800)]`

// aggUsageSQL usage_logs 单扫描 → cube 桶（v2：is_error 出键后 success/abort
// 双查询合一；spec 2026-08-23 §3.1）。
//
// 谓词 = billableSQL（与写侧 forward.go:463「进 usage_logs」分支逐字对应，见
// billable_sql.go）：成功行（error_type='none'）与已交付失败行（commit_state
// ∈ {sent_ambiguous,response_started}）同属 usage 源、全字段计
// ——写侧双轨下这两类行确实在 usage_logs 且可计费，故其 cost/tokens 必须计入，
// 且不能再被 err 源加一次。ec = FILTER (error_type <> 'none') 因此同时覆盖已交
// 付失败的请求/错误计数。
//
// 维度不再含 is_error——同维度成功行与已交付失败行合并为一桶（两行集不相交，
// 测量列可加：tokens×5/cost/raw_cost/call_count/ttft sum/count/max/hist 逐档
// FILTER 计数——合并桶 = 逐列相加）。
//
// NULL 归属由写侧路由决定（forward.go:463-472）：commit_state IS NULL 走保守
// 不计费分支——不向 usage_logs 写行、但进 err_logs；统计 err 源用
// notBillableErrSQL 与之逐字互补，并**没有**把 NULL 解释成 not_sent。历史
// NULL 行不回填、不重判。
var aggUsageSQL = `SELECT ` + aggDimCols + `,
	count(*), count(*) FILTER (WHERE error_type <> 'none'),
	sum(input_tokens), sum(output_tokens), sum(total_tokens),
	sum(cache_read_tokens), sum(cache_creation_tokens), sum(cost), COALESCE(sum(raw_cost), 0),
	sum(call_count),
	COALESCE(sum(ttft_ms), 0), count(ttft_ms), COALESCE(max(ttft_ms), 0), ` + aggHistExpr + `
FROM usage_logs WHERE created_at >= $1 AND created_at < $2 AND ` + billableSQL + `
GROUP BY 1, 2, 3`

// aggErrLogSQL err_logs → 不可计费错误行补充（count 语义；谓词 =
// notBillableErrSQL，与 billableSQL 严格互补，见 billable_sql.go）。写侧双轨
// （forward.go:463-472）：错误行既进 err_logs，可计费时又进 usage_logs；本查询
// 只计后者未覆盖的子集，防双计——已交付失败（commit_state ∈ 两值）归 usage 源，
// 其余错误行（含 NULL 经 COALESCE 落成的空串）归本源。
//
// **rc = count(*)**（本查询只见不可计费错误行，request_count 必须计入）；
// ec = FILTER (WHERE error_type <> 'none')（在本谓词下恒等于 count(*)；列序与
// 旧投影保持一致）。瘦表无 tokens/cost/call_count/TTFT 列 → 恒 0 补位（11 测量
// 列 + 全零直方图；列序对齐扫描：raw 恒在 cost 后）。
var aggErrLogSQL = `SELECT ` + aggDimCols + `,
	count(*), count(*) FILTER (WHERE error_type <> 'none'),
	0::bigint, 0::bigint, 0::bigint, 0::bigint, 0::bigint, 0::bigint, 0::bigint,
	0::bigint, 0::bigint, 0::bigint, 0::bigint,
	ARRAY[0::bigint, 0, 0, 0, 0, 0, 0, 0, 0, 0]
FROM err_logs WHERE created_at >= $1 AND created_at < $2 AND ` + notBillableErrSQL + `
GROUP BY 1, 2, 3`

// aggRowKey cube 聚合行合并键（v2 三键 = 唯一索引列序；跨源撞 key 判定：
// usage_logs 行与 err_logs 行同维度可撞——合并累加；单查询内 GROUP BY 天然
// 无重复）。
type aggRowKey struct {
	bucketTime time.Time
	groupID    int64
	model      string
}

func aggKeyOf(b *domain.StatBucket) aggRowKey {
	return aggRowKey{bucketTime: b.BucketTime, groupID: b.GroupID, model: b.Model}
}

// LoadAggRange 离线聚合结果集重建（spec 2026-08-23 §3 + P5 组织维度）：重算范围
// [from,to) 的桶全量重建——
//
//   - cube 两查询（usage_logs 可计费行全字段 + err_logs 不可计费错误行的计数补充，
//     见 aggUsageSQL/aggErrLogSQL）；
//   - 实体七查询（account/user/key 三实体 × 两源 = 六条 + P5 的
//     `entity_type='org'` 单源一条，见 stat_entity_agg.go）；
//   - 组织×分组×小时桶（usage_org_group_hourly，K16-③ 小时存、日读）：与 cube/entity
//     **同一窗口** `[from,to)` 的过滤扫描（不扩窗——日粒度只在读取面合成；整日重算
//     是日桶写法的 240× 重复扫描，round-1 评审已否决）。
//
// 合并语义：跨源同 key 测量列累加（cube：usage_logs 行 vs err_logs 行；entity
// 同理——两源谓词互斥，同一 attempt 不会两边都计）。返回：cube 桶 + entity 桶 +
// 组织小时桶（各自按键排序——确定性，重放同范围结果一致）+ 消费的明细行数
// （= cube 两查询 count(*) 合计；实体/组织查询扫的是同两表的同批行，不重复计数
// ——观测面"上轮行数"口径）。覆盖语义：SELECT 覆盖已消费行无害（DELETE 先清、
// INSERT 全量覆盖，幂等）。
func (r *StatRepo) LoadAggRange(ctx context.Context, from, to time.Time) ([]*domain.StatBucket, []*domain.EntityStatBucket, []*domain.OrgGroupHourlyBucket, int64, error) {
	if r.pool == nil {
		return nil, nil, nil, 0, fmt.Errorf("stat repo: pgx pool not configured (repository.NewWithPG); cannot aggregate offline range")
	}
	merged := make(map[aggRowKey]*domain.StatBucket)
	var detailRows int64
	for _, sql := range []string{aggUsageSQL, aggErrLogSQL} {
		rows, err := r.pool.Query(ctx, sql, from, to)
		if err != nil {
			return nil, nil, nil, 0, err
		}
		for rows.Next() {
			// 每行独立扫描目标（pgx Scan 需逐行独立地址；列序 = aggDimCols +
			// 2 计数 + 11 测量（in/out/tot/cr/cc/cost/raw——raw 恒在 cost 后——
			// call + 3 TTFT）+ 直方图）。
			var (
				bt                                                                    time.Time
				g                                                                     int64
				m                                                                     string
				req, errN, in, out, tot, cr, cc, cost, raw, call, ttftS, ttftC, ttftM int64
				hist                                                                  []int64
			)
			if err := rows.Scan(&bt, &g, &m, &req, &errN, &in,
				&out, &tot, &cr, &cc, &cost, &raw, &call, &ttftS, &ttftC, &ttftM, &hist); err != nil {
				rows.Close()
				return nil, nil, nil, 0, err
			}
			if len(hist) != len(ttftHistBounds) { // 防御：直方图档位漂移即刻显形
				rows.Close()
				return nil, nil, nil, 0, fmt.Errorf("stat repo: agg hist len %d != %d (bucket %s)", len(hist), len(ttftHistBounds), bt)
			}
			b := &domain.StatBucket{
				BucketTime: bt, GroupID: g, Model: m,
				RequestCount: req, ErrorCount: errN,
				InputTokens: in, OutputTokens: out, TotalTokens: tot,
				CacheReadTokens: cr, CacheCreationTokens: cc, Cost: cost, RawCost: raw, CallCount: call,
				TTFTTotalMS: ttftS, TTFTCount: ttftC, TTFTMaxMS: ttftM, TTFTHist: hist,
			}
			detailRows += b.RequestCount
			key := aggKeyOf(b)
			if m2, ok := merged[key]; ok {
				mergeAggRow(m2, b)
			} else {
				merged[key] = b
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, nil, 0, err
		}
		rows.Close()
	}
	cube := make([]*domain.StatBucket, 0, len(merged))
	for _, b := range merged {
		cube = append(cube, b)
	}
	sort.Slice(cube, func(i, j int) bool { return lessStatBucket(cube[i], cube[j]) })
	entity, err := r.loadEntityAggRange(ctx, from, to)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	// 组织×分组×小时桶：与 cube/entity 同一重算窗口 `[from,to)`（小时桶可增量覆盖）。
	orgGroup, err := r.loadOrgGroupHourlyRange(ctx, from, to)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	return cube, entity, orgGroup, detailRows, nil
}

// mergeAggRow 跨源同 key 桶测量列累加（cube 双源合并；TTFT max 取大）。
func mergeAggRow(dst, src *domain.StatBucket) {
	dst.RequestCount += src.RequestCount
	dst.ErrorCount += src.ErrorCount
	dst.InputTokens += src.InputTokens
	dst.OutputTokens += src.OutputTokens
	dst.TotalTokens += src.TotalTokens
	dst.CacheReadTokens += src.CacheReadTokens
	dst.CacheCreationTokens += src.CacheCreationTokens
	dst.Cost += src.Cost
	dst.RawCost += src.RawCost
	dst.CallCount += src.CallCount
	dst.TTFTTotalMS += src.TTFTTotalMS
	dst.TTFTCount += src.TTFTCount
	if src.TTFTMaxMS > dst.TTFTMaxMS {
		dst.TTFTMaxMS = src.TTFTMaxMS
	}
	if dst.TTFTHist == nil {
		dst.TTFTHist = make([]int64, len(ttftHistBounds))
	}
	mergeHist(dst.TTFTHist, src.TTFTHist)
}

// lessStatBucket 桶确定性排序（LoadAggRange 输出与重放结果一致；排序键 =
// 唯一索引列序 bucket_time, group_id, model）。
func lessStatBucket(a, b *domain.StatBucket) bool {
	if !a.BucketTime.Equal(b.BucketTime) {
		return a.BucketTime.Before(b.BucketTime)
	}
	if a.GroupID != b.GroupID {
		return a.GroupID < b.GroupID
	}
	return a.Model < b.Model
}

// statsAggInsertCols 离线聚合 INSERT 列（与 usage_stats DDL v2 列序一致；不含
// id——DEFAULT nextval，ent bigserial 同款语义；raw_cost 紧随 cost）。
var statsAggInsertCols = []string{
	"bucket_time", "group_id", "model",
	"request_count", "error_count", "input_tokens", "output_tokens", "total_tokens",
	"cache_read_tokens", "cache_creation_tokens", "cost", "raw_cost", "call_count",
	"ttft_total_ms", "ttft_count", "ttft_max_ms", "ttft_hist", "updated_at",
}

// statsAggRowArgs 单桶 → INSERT 参数（列序 = statsAggInsertCols；TTFTHist 直接
// []int64 参数化——pgx v5 原生编码 bigint[]（spec ⚠️15 已核实，无 COPY 数组
// 路径）；nil/长度漂移防御回落全零直方图）。
func statsAggRowArgs(b *domain.StatBucket, now time.Time) []any {
	hist := b.TTFTHist
	if len(hist) != len(ttftHistBounds) {
		hist = ttftZeroHist
	}
	return []any{
		b.BucketTime, b.GroupID, b.Model,
		b.RequestCount, b.ErrorCount, b.InputTokens, b.OutputTokens, b.TotalTokens,
		b.CacheReadTokens, b.CacheCreationTokens, b.Cost, b.RawCost, b.CallCount,
		b.TTFTTotalMS, b.TTFTCount, b.TTFTMaxMS, hist, now,
	}
}

// AggregateRange 单事务覆盖落盘（spec 2026-08-14 §3.3 + spec 2026-08-23 §3.3
// 双表扩展 + P5 组织小时桶）：DELETE cube [range] → INSERT cube → DELETE entity
// [range] → INSERT entity → DELETE 组织小时桶 [**同一范围**] → INSERT 组织小时桶
// （ON CONFLICT DO UPDATE 覆盖） → watermark 推进 wmTo。**同一事务**——任一步失败
// 整体回滚 → 游标不动 → 重算恢复不双计（三表原子：任何一张失败其余同回滚）；重复
// 执行同范围结果一致（覆盖语义）。**wmTo = 读窗口 T（≠ 重算范围上界 delTo）**——
// watermark 推进到 delTo 会永久跳过 [T, delTo) 的行（要防的错误形态）；两范围
// 分离由调用方 worker 执行（见 usage/stats_agg.go）。三张桶表的 DELETE 范围都是
// `[delFrom, delTo)`（组织桶也是**小时桶**：与 cube/entity 同范围 ⇒ 每轮成本有界、
// 增量可重算；日粒度只在读取面合成）。组织小时桶的 DO UPDATE 是**覆盖**
// （`= EXCLUDED.*`，不是累加），只为幂等重放。
func (r *StatRepo) AggregateRange(ctx context.Context, delFrom, delTo, wmTo time.Time, cube []*domain.StatBucket, entity []*domain.EntityStatBucket, orgGroup []*domain.OrgGroupHourlyBucket) error {
	if r.pool == nil {
		return fmt.Errorf("stat repo: pgx pool not configured (repository.NewWithPG); cannot aggregate offline range")
	}
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) // nolint:errcheck // 任一步失败整体回滚（游标不动，重算恢复不双计）
	if _, err := tx.Exec(ctx, `DELETE FROM "usage_stats" WHERE "bucket_time" >= $1 AND "bucket_time" < $2`, delFrom, delTo); err != nil {
		return err
	}
	now := time.Now()
	for start := 0; start < len(cube); start += statsAggBatchSize {
		end := min(start+statsAggBatchSize, len(cube))
		if err := insertStatBuckets(ctx, tx, cube[start:end], now); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM "usage_entity_stats" WHERE "bucket_time" >= $1 AND "bucket_time" < $2`, delFrom, delTo); err != nil {
		return err
	}
	for start := 0; start < len(entity); start += statsAggBatchSize {
		end := min(start+statsAggBatchSize, len(entity))
		if err := insertEntityStatBuckets(ctx, tx, entity[start:end], now); err != nil {
			return err
		}
	}
	// 组织×分组×小时桶：**与 cube/entity 同一范围** `[delFrom, delTo)`（小时桶可
	// 增量覆盖；删/写共界，否则删一半写一半会留下幽灵行）。
	if _, err := tx.Exec(ctx, `DELETE FROM "usage_org_group_hourly" WHERE "bucket_time" >= $1 AND "bucket_time" < $2`, delFrom, delTo); err != nil {
		return err
	}
	for start := 0; start < len(orgGroup); start += statsAggBatchSize {
		end := min(start+statsAggBatchSize, len(orgGroup))
		if err := insertOrgGroupHourlyBuckets(ctx, tx, orgGroup[start:end], now); err != nil {
			return err
		}
	}
	// watermark 推进与 DELETE+INSERT 同一事务（单行表恒 id=1；UPSERT 形态——
	// 行缺失（初始化竞态窗口）也直接落位，不依赖 InitStatsAggWatermark 先行）。
	if _, err := tx.Exec(ctx, `INSERT INTO stats_agg_watermark (id, watermark) VALUES (1, $1) ON CONFLICT (id) DO UPDATE SET watermark = EXCLUDED.watermark`, wmTo); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// batchInsertExec 单条多值参数化 INSERT（占位符按行列动态构建；调用方保证单批
// ≤ statsAggBatchSize 行——18 列 × 500 ≈ 9k 参数，PG 参数上限 65535 安全）。
func batchInsertExec(ctx context.Context, tx pgx.Tx, table string, cols []string, argRows [][]any) error {
	return batchInsertExecOnConflict(ctx, tx, table, cols, argRows, "")
}

// batchInsertExecOnConflict 同 batchInsertExec，尾部追加 conflict 子句（空串 =
// 无冲突子句）。组织×日×组桶的唯一写路径用它做 `DO UPDATE` 覆盖（P5 幂等门）。
func batchInsertExecOnConflict(ctx context.Context, tx pgx.Tx, table string, cols []string, argRows [][]any, conflict string) error {
	var b strings.Builder
	b.WriteString(`INSERT INTO "`)
	b.WriteString(table)
	b.WriteString(`" (`)
	for i, col := range cols {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(`"`)
		b.WriteString(col)
		b.WriteString(`"`)
	}
	b.WriteString(`) VALUES `)
	args := make([]any, 0, len(argRows)*len(cols))
	for i, rowArgs := range argRows {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(`(`)
		for j := range rowArgs {
			if j > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "$%d", i*len(cols)+j+1)
		}
		b.WriteString(`)`)
		args = append(args, rowArgs...)
	}
	b.WriteString(conflict)
	_, err := tx.Exec(ctx, b.String(), args...)
	return err
}

// insertStatBuckets 参数化批量 INSERT（cube；列序 = statsAggInsertCols）。
func insertStatBuckets(ctx context.Context, tx pgx.Tx, rows []*domain.StatBucket, now time.Time) error {
	argRows := make([][]any, len(rows))
	for i, row := range rows {
		argRows[i] = statsAggRowArgs(row, now)
	}
	return batchInsertExec(ctx, tx, "usage_stats", statsAggInsertCols, argRows)
}

// AcquireStatsAggLock 抢占聚合 worker 会话级 advisory lock（pg_try_advisory_
// lock；**专用连接持有到 release**——池连接复用即丢锁）。抢锁失败 →
// ok=false（本周期跳过，其他实例在聚合）。release 必须恰好调用一次（解锁 +
// 归还连接；解锁失败静默——连接归还后会话级锁随连接生命周期消失，无泄漏）。
func (r *StatRepo) AcquireStatsAggLock(ctx context.Context) (release func(), ok bool, err error) {
	if r.pool == nil {
		return nil, false, fmt.Errorf("stat repo: pgx pool not configured (repository.NewWithPG); cannot acquire stats agg lock")
	}
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return nil, false, err
	}
	var acquired bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, statsAggLockKey).Scan(&acquired); err != nil {
		conn.Release()
		return nil, false, err
	}
	if !acquired {
		conn.Release()
		return nil, false, nil
	}
	return func() {
		_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, statsAggLockKey)
		conn.Release()
	}, true, nil
}

// LoadStatsAggWatermark 读聚合 watermark（zero time = 尚未初始化——全新库由
// worker 首轮初始化 now−滞后，防首跑扫全史）。
func (r *StatRepo) LoadStatsAggWatermark(ctx context.Context) (time.Time, error) {
	if r.pool == nil {
		return time.Time{}, fmt.Errorf("stat repo: pgx pool not configured (repository.NewWithPG); cannot read stats agg watermark")
	}
	var t time.Time
	err := r.pool.QueryRow(ctx, `SELECT watermark FROM stats_agg_watermark WHERE id = 1`).Scan(&t)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	return t, err
}

// InitStatsAggWatermark 全新库 watermark 初始化 = now − 滞后（防首跑扫全史 +
// DELETE 撞 retention 已 DROP 分区）。ON CONFLICT DO NOTHING——多实例并发初始化
// 撞单行键唯一约束容忍，败者重读既有值收敛。
func (r *StatRepo) InitStatsAggWatermark(ctx context.Context, t time.Time) error {
	if r.pool == nil {
		return fmt.Errorf("stat repo: pgx pool not configured (repository.NewWithPG); cannot init stats agg watermark")
	}
	_, err := r.pool.Exec(ctx, `INSERT INTO stats_agg_watermark (id, watermark) VALUES (1, $1) ON CONFLICT (id) DO NOTHING`, t)
	return err
}

// —— /api/admin/overview 聚合面（spec 2026-08-14；SQL 侧 GROUP BY——形态：
// 服务端分组返回日桶，不拉全行客户端聚合——720 万行/30 天客户端解码不可行） ——

// StatSummary 区间聚合单行（summary"今日"区间；SQL 侧单行 sum）。TTFT 指标：
// SQL 只 sum/count/max + 直方图 array_agg；avg/分位在查询侧 Go 除/插值
// （TTFTAvgMS/TTFTPercentileMS——pN 分母口径：仅含首 token 流式请求，TTFT
// 非 nil 行；abort 行含 TTFT 也计入其桶）。
type StatSummary struct {
	Requests        int64
	Errors          int64
	InputTokens     int64
	OutputTokens    int64
	TotalTokens     int64
	CacheReadTokens int64
	Cost            int64 // 单位
	RawCost         int64 // 单位（乘倍率前原始成本）
	CallCount       int64 // 按次调用（图片生成 = 张数、search = 1）
	TTFTTotalMS     int64
	TTFTCount       int64
	TTFTMaxMS       int64
	TTFTHist        []int64 // 合并后 10 档（len = 10；array_agg + Go 逐元素合并）
}

// StatDayAgg 单日聚合行（trend 日桶；Date = 请求浏览器时区日界起点的绝对
// 时刻，读取面已 .In(zone)——序列化墙钟分量 = 请求时区日界）。TTFT 字段同
// StatSummary（日桶直方图合并 + Go 侧插值）。
type StatDayAgg struct {
	Date        time.Time
	Requests    int64
	Errors      int64
	Tokens      int64
	Cost        int64 // 单位
	RawCost     int64 // 单位（乘倍率前原始成本）
	CallCount   int64
	TTFTTotalMS int64
	TTFTCount   int64
	TTFTMaxMS   int64
	TTFTHist    []int64 // 合并后 10 档
}

// statSummarySQL 区间聚合单行（overview summary：今日区间 [from, to) 的测量列
// 全量 sum + 直方图 array_agg；groupID > 0 时追加组过滤）。sum(bigint) →
// numeric，显式 ::bigint 回落（pgx 扫描 int64 不受 numeric 精度语义干扰）；空
// 区间各列为 NULL → COALESCE 归零（summary 恒为全量结构，字段不因无数据缺席）；
// array_agg 空区间 NULL → COALESCE 空数组（pgx [][]int64 扫描）。
var statSummarySQL = `SELECT COALESCE(sum(request_count), 0)::bigint,
	COALESCE(sum(error_count), 0)::bigint,
	COALESCE(sum(input_tokens), 0)::bigint,
	COALESCE(sum(output_tokens), 0)::bigint,
	COALESCE(sum(total_tokens), 0)::bigint,
	COALESCE(sum(cache_read_tokens), 0)::bigint,
	COALESCE(sum(cost), 0)::bigint,
	COALESCE(sum(raw_cost), 0)::bigint,
	COALESCE(sum(call_count), 0)::bigint,
	COALESCE(sum(ttft_total_ms), 0)::bigint,
	COALESCE(sum(ttft_count), 0)::bigint,
	COALESCE(max(ttft_max_ms), 0)::bigint,
	COALESCE(ARRAY_AGG(ttft_hist) FILTER (WHERE ttft_hist IS NOT NULL), ARRAY[]::bigint[][])
FROM "usage_stats" WHERE "bucket_time" >= $1 AND "bucket_time" < $2`

// statTrendSQL 日桶聚合 cube 读路径（overview trend：近 N 天日桶；SQL 侧
// GROUP BY date_trunc('day', bucket_time)——usage_stats 分区键，range 毫秒级）。
// 直方图每行 array_agg 带回，Go 侧逐元素合并。请求时区名绑定 $3（UTC 时即
// 'UTC'，与旧字面量逐位等值）；WHERE 后可追加组过滤（占位 $4），GROUP BY/
// ORDER BY 尾段单独常量（statTrendTailSQL）——过滤条件必须插在 GROUP BY 之前。
// 会话 TimeZone 无关：先 AT TIME ZONE $3 取本地墙钟再截断、再转回
// timestamptz。本 SQL 只被 ScanStatsDaysCube 使用——「窗口能否由 cube 精确重组」
// 由调用方（service）经 domain.Admit 判定（本包零存储判定）；判定为否时走
// stat_raw_read.go 原始行精确聚合。
var statTrendSQL = `SELECT date_trunc('day', "bucket_time" AT TIME ZONE $3) AT TIME ZONE $3,
	COALESCE(sum(request_count), 0)::bigint,
	COALESCE(sum(error_count), 0)::bigint,
	COALESCE(sum(total_tokens), 0)::bigint,
	COALESCE(sum(cost), 0)::bigint,
	COALESCE(sum(raw_cost), 0)::bigint,
	COALESCE(sum(call_count), 0)::bigint,
	COALESCE(sum(ttft_total_ms), 0)::bigint,
	COALESCE(sum(ttft_count), 0)::bigint,
	COALESCE(max(ttft_max_ms), 0)::bigint,
	COALESCE(ARRAY_AGG(ttft_hist) FILTER (WHERE ttft_hist IS NOT NULL), ARRAY[]::bigint[][])
FROM "usage_stats" WHERE "bucket_time" >= $1 AND "bucket_time" < $2`

// statTrendTailSQL 日桶聚合尾段（GROUP BY 1 ORDER BY 1——组过滤拼接后追加）。
var statTrendTailSQL = ` GROUP BY 1 ORDER BY 1`

// SummarizeStatsCube 区间聚合单行（overview summary，cube 读路径）。调用方
// （service）已按 domain.Admit 判定 cube 小时行与本地日界严格对齐（恒整点无 DST
// 时区），故本方法不再做任何存储判定：cube 绝对区间 sum（无分组）。groupID > 0 =
// 按组过滤（0 = 全局）。pool 未注入（非 NewWithPG 构造）→ 显式错误（不静默降级）。
// zone 不参与本查询（绝对区间 sum 与时区无关）——保留参数以维持四对方法签名
// 同形（service 调用点同形 dispatch）；时区正确性由 Admit 的判定与
// ScanStatsDays 的本地日分组承载。
func (r *StatRepo) SummarizeStatsCube(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) (*StatSummary, error) {
	if r.pool == nil {
		return nil, fmt.Errorf("stat repo: pgx pool not configured (repository.NewWithPG); cannot aggregate overview summary")
	}
	sql := statSummarySQL
	args := []any{from, to}
	if groupID > 0 {
		sql += ` AND "group_id" = $3`
		args = append(args, groupID)
	}
	var rawHist [][]int64
	s := &StatSummary{}
	err := r.pool.QueryRow(ctx, sql, args...).Scan(
		&s.Requests, &s.Errors, &s.InputTokens, &s.OutputTokens,
		&s.TotalTokens, &s.CacheReadTokens, &s.Cost, &s.RawCost, &s.CallCount,
		&s.TTFTTotalMS, &s.TTFTCount, &s.TTFTMaxMS, &rawHist)
	if err != nil {
		return nil, err
	}
	s.TTFTHist = make([]int64, len(ttftHistBounds))
	for _, h := range rawHist { // array_agg 逐行直方图合并（加法交换序无关）
		mergeHist(s.TTFTHist, h)
	}
	return s, nil
}

// SummarizeStatsRaw 区间聚合单行（overview summary，原始行读路径）：调用方
// （service）已按 domain.Admit 判定 cube 小时行会被本地边界切开（DST/半小时
// 偏移），故改读 usage_logs+err_logs 绝对区间 sum（stat_raw_read.go，语义与 cube
// 写侧两查询完全一致）。zone 不参与本查询（绝对区间 sum 与时区无关）。
func (r *StatRepo) SummarizeStatsRaw(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) (*StatSummary, error) {
	if r.pool == nil {
		return nil, fmt.Errorf("stat repo: pgx pool not configured (repository.NewWithPG); cannot aggregate overview summary")
	}
	return r.rawSummary(ctx, from, to, groupID)
}

// ScanStatsDaysCube 日桶聚合（overview trend，cube 读路径——服务端分组，不拉全行
// 客户端聚合）。调用方（service）已按 domain.Admit 判定小时桶与本地日界严格对齐，
// 故本方法不再做任何存储判定：statTrendSQL 按 $3 绑定的时区名重组日桶。返回日桶
// .In(zone)：绝对时刻 = 本地日界起点，墙钟分量 = 请求时区日期。groupID > 0 =
// 按组过滤（0 = 全局）。
func (r *StatRepo) ScanStatsDaysCube(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) ([]*StatDayAgg, error) {
	if r.pool == nil {
		return nil, fmt.Errorf("stat repo: pgx pool not configured (repository.NewWithPG); cannot aggregate overview trend")
	}
	zone = locOrUTC(zone)
	sql := statTrendSQL
	args := []any{from, to, zoneName(zone)}
	if groupID > 0 {
		sql += ` AND "group_id" = $4` // 组过滤插在 GROUP BY 之前（见 statTrendTailSQL）
		args = append(args, groupID)
	}
	sql += statTrendTailSQL
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*StatDayAgg{}
	for rows.Next() {
		d := &StatDayAgg{}
		var rawHist [][]int64
		if err := rows.Scan(&d.Date, &d.Requests, &d.Errors, &d.Tokens, &d.Cost, &d.RawCost,
			&d.CallCount, &d.TTFTTotalMS, &d.TTFTCount, &d.TTFTMaxMS, &rawHist); err != nil {
			return nil, err
		}
		d.Date = d.Date.In(zone) // 桶时刻不变，墙钟分量 = 请求时区日界
		d.TTFTHist = make([]int64, len(ttftHistBounds))
		for _, h := range rawHist {
			mergeHist(d.TTFTHist, h)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ScanStatsDaysRaw 日桶聚合（overview trend，原始行读路径）：调用方（service）已按
// domain.Admit 判定 cube 日重组不精确（DST/半小时偏移），故按本地日界逐行精确
// 聚合（stat_raw_read.go）。
func (r *StatRepo) ScanStatsDaysRaw(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) ([]*StatDayAgg, error) {
	if r.pool == nil {
		return nil, fmt.Errorf("stat repo: pgx pool not configured (repository.NewWithPG); cannot aggregate overview trend")
	}
	return r.rawScanStatsDays(ctx, from, to, groupID, locOrUTC(zone))
}

// OverviewResourceCounts 资源计数（overview resources：templates/groups/users
// 冷面 count；模板/分组排除软删——与列表端点口径一致）。单方法聚合三表计数
// （overview 一站式便捷面；ent client 查询，不走 pool）。
type OverviewResourceCounts struct {
	Templates int
	Groups    int
	Users     int
}

// CountOverviewResources 三表资源计数（overview resources 段）。
func (r *StatRepo) CountOverviewResources(ctx context.Context) (*OverviewResourceCounts, error) {
	tpls, err := r.client.Template.Query().Where(template.DeletedAtIsNil()).Count(ctx)
	if err != nil {
		return nil, err
	}
	groups, err := r.client.Group.Query().Where(group.DeletedAtIsNil()).Count(ctx)
	if err != nil {
		return nil, err
	}
	users, err := r.client.User.Query().Count(ctx)
	if err != nil {
		return nil, err
	}
	return &OverviewResourceCounts{Templates: tpls, Groups: groups, Users: users}, nil
}
