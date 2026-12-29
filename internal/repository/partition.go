// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent/errlog"
	"github.com/is7qin/c3api/internal/ent/usagelog"
	"github.com/is7qin/c3api/internal/ent/usagestat"
)

// PartitionRepo 管理按日分区表（用户决策 2026-08-09；err_logs/
// usage_stats 分区复用同路线，用户决策 2026-08-11）：50k 并发量级 usage_logs
// 增长 ~4.3 亿行/天——逐行 DELETE 清理不可行，按月分区单分区 26 亿行仍不可行
// → PostgreSQL 原生分区表 PARTITION BY RANGE (分区键)，每日一区（usage_logs
// ~8600 万行），保留期满直接 DROP TABLE O(1)。五表：
//   - usage_logs 计费明细（分区键 created_at；默认 30 天保留）
//   - err_logs 错误审计明细（分区键 created_at；风暴背压采样后量可控，默认
//     7 天短保留，见 usage.ErrLogRetentionDays）
//   - attempt_logs 尝试明细（分区键 created_at；failover 循环里每次可见失败
//     attempt 一行，S2 重试观测的数据面；默认 7 天短保留，见
//     usage.AttemptRetentionDays）
//   - usage_stats 统计聚合（分区键 bucket_time——小时桶聚合 24 桶/日分区；
//     默认 180 天保留；PG DELETE 不释放空间，清理必须分区 DROP）
//   - usage_entity_stats 实体小时卷积（分区键 bucket_time——小时桶聚合；默认
//     180 天保留，与 usage_stats 共用 StatsRetentionDays；
//     v2.1：实体视角专属卷积表）
//   - usage_org_group_hourly 组织×分组×UTC 小时卷积（P5，0021；分区键
//     bucket_time；默认 180 天保留，与 usage_stats/usage_entity_stats 共用
//     StatsRetentionDays。父表由迁移建、分区由本文件补建——它不是 bootstrap-only
//     的边界内表，故没有 id 列/专用序列：业务键 (org_id,bucket_time,group_id)
//     即分区表主键）
//
// 主键 (id, 分区键)（分区表硬约束：主键必须含分区键）；id 由专用序列
// {table}_id_seq 生成（ent 生成的 INSERT 不带 id 列 → 走 DEFAULT nextval，
// 与普通表 bigserial 语义一致，插入自动路由到分区键所在分区）。序列 OWNED BY
// 表列 → DROP TABLE 级联回收（usage_org_group_hourly 例外：无 id 列，见上）。
//
// Ensure/Drop 均按表参数化（表名 + 分区键 + 日期）——各表共用一套实现（单一
// 实现防漂移，教训同款）；幂等语义全表通用（IF NOT EXISTS / IF EXISTS、
// 42P07/duplicate_object 容忍、并发实例安全）。升级策略：
// beta 全新库自举，无迁移，bootstrap 对已分区表 no-op 预期。
type PartitionRepo struct {
	// driver 为 raw SQL 入口（ent 无分区 DDL 能力；bootstrap/retention 均走
	// dialect.Driver.Exec/Query —— execUpdate 同构，txDriver 下同连接）。
	driver dialect.Driver
	// routingObservationDays 观测保留天数（main 经
	// SetRoutingObservationRetentionDays 装配 cfg.Routing.ObservationRetentionDays）：
	// 写面据此拒早于截止的快照（routing.go UpsertFlowSnapshot 守卫）。0 = 未装配。
	routingObservationDays int
	// existsFn 分区存在性探测的测试 seam（nil = 生产实现，见 partitionExists）。
	// 唯一目的：让「EnsureAllTablePartitions 的迭代源就是登记清单」这条锚能跑
	// ——否则要造一个能应答 pg_class 查询的假 driver，测的会是驱动而不是清单。
	// 生产构造（repository.go 的 &PartitionRepo{driver: drv}）恒不设它。
	existsFn func(ctx context.Context, name string) (bool, error)
}

// 分区名 = {table}_{YYYYMMDD}（UTC 日；分区边界按 UTC 零点对齐，避免会话
// TimeZone 干扰——分区名即日期，retention 无需查元数据）。
func tablePartitionName(table string, d time.Time) string {
	return table + "_" + d.UTC().Format("20060102")
}

// tablePartitionRe 从分区名解析日期（retention DROP 边界判定）。
func tablePartitionRe(table string) *regexp.Regexp {
	return regexp.MustCompile(`^` + regexp.QuoteMeta(table) + `_(\d{8})$`)
}

func tablePartitionDate(table, name string) (time.Time, bool) {
	// 名解析失败 = 该分区既不被计数也不被 DROP：分区名即日期是保留口径的唯一
	// 依据（DROP 按名判定过期），无日期即无法判定过期——误删的风险大于残留。
	// 此类分区只能由 RoutingFactPartitionStats 计入 UndatedCount 暴露，运维人工
	// 介入（自动 DROP 一个不知日期的分区等于丢未知数据，不可接受）。
	m := tablePartitionRe(table).FindStringSubmatch(name)
	if m == nil {
		return time.Time{}, false
	}
	t, err := time.Parse("20060102", m[1])
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// partitionedCreateDDL 分区表 DDL（由列定义事实源生成；列定义与 ent schema
// 完全一致，仅主键与 id 生成方式不同——ent migrate 主键 (id) 在分区表上不可行，
// 见 ensureTablePartitioned 注释与 migrateHookExcludesPartitioned；id 走序列
// nextval，语义同 ent bigserial）。
// partitionCol 为分区键列（usage_logs/err_logs = created_at；usage_stats =
// bucket_time——三表统一分区机制，主键必含分区键）。
func partitionedCreateDDL(table, partitionCol string, columnDefs []string) string {
	return "CREATE TABLE " + table + " (\n\t" +
		strings.Join(columnDefs, ",\n\t") + ",\n\t" +
		"PRIMARY KEY (id, " + partitionCol + ")\n" +
		") PARTITION BY RANGE (" + partitionCol + ")"
}

// usageLogColumnDefs usage_logs 分区表列定义（单一事实源，锚）：
// 建表 DDL 由本列表生成（partitionedCreateDDL）——列集合一致性由
// TestUsageLogColumnDefsMatchCreateDDL 锚定（防"向静态 DDL 加列忘加事实源"
// 漂移，含类型漂移——列定义字符串整体生成）。列定义是 **0001 的冻结形状**
// （与 0001 的 ent schema 一致，仅主键与 id 生成方式不同——见
// partitionedCreateDDL 注释）：0013 之后 usage_logs 的当前形状还多两列 1h 缓存写
// 事实（cache_creation_1h_tokens / price_cache_creation_1h_millis），它们**不得**
// 回流到本清单（加一列就是重新生成已冻结的 0001），由 bootstrap-only 的
// usageLogCacheTTLDDLs 在建表后补（同 err_logs.attempt_ordinal 判例）。
// （err_logs 分表）：usage_logs 瘦身去 2 留 1——status_code 与 error_message
// 列移除（错误审计由 err_logs 承载，见 errLogColumnDefs）。
var usageLogColumnDefs = []string{
	`id bigint NOT NULL DEFAULT nextval('usage_logs_id_seq'::regclass)`,
	`request_id varchar NOT NULL`,
	// client_ip 审计列（紧随 request_id 审计聚集）——
	// 供应商头识别 + RemoteAddr 兜底（proxy.behind_cdn 门控）；NULL 语义 =
	// Optional（与 ent schema 一致，未 Set 的列不写）。
	`client_ip text NULL`,
	`group_id bigint NULL`,
	`account_id bigint NULL`,
	`template_id bigint NULL`,
	`user_id bigint NULL`,
	`key_id bigint NULL`,
	`model varchar NOT NULL DEFAULT ''`,
	`mapped_model varchar NULL`,
	`format varchar NOT NULL`,
	`error_type varchar NOT NULL DEFAULT 'none'`,
	// commit_state 交付事实（spec-stream-failure-truth §5.2）：取值域 =
	// proxy.CommitState.String() 四值。计费资格与 error_type 解耦——本列 ∈
	// {sent_ambiguous,response_started} 即计费（已交付的失败
	// 照常计费）；NULL = 未知（历史行/未接事实路径），不回填、不重判。
	// 早期落库行可能带已退役的第五值（已并入 response_started）——本列列类型
	// 不受约束（varchar），读侧按「未知」保守处理，不做迁移/回填。
	`commit_state varchar NULL`,
	`latency_ms bigint NOT NULL DEFAULT 0`,
	`ttft_ms bigint NULL`,
	`input_tokens bigint NOT NULL DEFAULT 0`,
	`price_input_millis bigint NULL`,
	`output_tokens bigint NOT NULL DEFAULT 0`,
	`price_output_millis bigint NULL`,
	`total_tokens bigint NOT NULL DEFAULT 0`,
	`cache_read_tokens bigint NOT NULL DEFAULT 0`,
	`price_cache_read_millis bigint NULL`,
	`cache_creation_tokens bigint NOT NULL DEFAULT 0`,
	`price_cache_creation_millis bigint NULL`,
	// 统一计费模型功能调用分量（spec 2026-08-13）：call_count 功能调用计数
	// （图片生成 = 张数/data 长/completed 事件数、search = 1；不入 TotalTokens）
	// + price_per_call_millis 按单元价快照（**单位/单元**——search 每次/图片每张，
	// 例外于本表其余 price_*_millis 列的"单位/1M tokens"口径——per-call 计费
	// 不走 /1e6 除法，spec §4.2 例外说明）。原图片 6 专列已删（image token 并
	// 入 input/output_tokens——TotalTokens 口径见 buildLog，即 gross 输入 + 输出；
	// 本 DDL 只提供列，不承载口径）。
	`call_count bigint NOT NULL DEFAULT 0`,
	`price_per_call_millis bigint NULL`,
	`cost bigint NOT NULL DEFAULT 0`,
	// raw_cost（spec 2026-08-18）：乘倍率前的原始成本（单位）——免费组
	// cost=0 但 raw 有值（"实际消耗"可见）；历史行/缺省 = 0（fresh setup
	// 不迁移）。
	`raw_cost bigint NOT NULL DEFAULT 0`,
	`billing_tier varchar NULL`,
	`above_hit boolean NOT NULL DEFAULT false`,
	`overdraft boolean NOT NULL DEFAULT false`,
	// billed（ledger-cursor，spec 2026-08-23 §一/§三）：扣费收敛标记——
	// false=待对账消费（出生未扣，计费游标子集）；true=已结算（billing worker
	// 扣费事务内原子标记，或关闭计费/匿名行的出生吸收态）。
	`billed boolean NOT NULL DEFAULT false`,
	// 供应商收益快照（spec 2026-10-09 §3.3）：三列——归属 uid 快照（请求时点，
	// NULL = 平台自有/未归属）、收益额快照（单位）、记账游标（出生定态）。
	// **无 supplier_share_bp**（分成率不落列，§2.3）。新列仅全新部署（分区表
	// 首次创建）时建立——升级路径见 §3.3，已装库不补齐（beta 哲学）。
	`supplier_user_id bigint NULL`,
	`supplier_earn_millis bigint NOT NULL DEFAULT 0`,
	`supplier_credited boolean NOT NULL DEFAULT false`,
	`created_at timestamptz NOT NULL`,
}

var usageLogCreateDDL = partitionedCreateDDL("usage_logs", "created_at", usageLogColumnDefs)

// usageLogCacheTTLDDLs usage_logs 的 0015 增量列（**test/bootstrap-only**）。
//
// 它们是「当前形状 = 0001 + 0015」这条事实的运行时一半：建表输入
// usageLogColumnDefs 冻结在 0001，多出的两列由这两条语句补。文本与
// 0015_usage_log_cache_ttl.up.sql 的同名语句逐字同源（唯一差异是这里的
// IF NOT EXISTS 幂等修饰），锚在 internal/db/migrate 的
// TestUsageLogBootstrapAltersMatchMigrations。
//
// 为什么不让它们进 usageLogColumnDefs：那份清单是 0001 的**生成器输入**，加列就是
// 重新生成已冻结的 0001（账本 checksum 漂移 ⇒ 所有已发布库启动门 NotReady）。
//
// 🚨 **生产路径不得经由它们加列**：`cmd/server` 里出现 `EnsureUsageLogPartitioned`
// 会被 TestCmdServerOwnsNoBootstrapSchema（cmd/server/schema_channel_gate_test.go）
// 直接判红——生产 schema 的唯一通道是 `c3api -migrate up`（版本化 + 账本 + 版本门），
// bootstrap 只服务测试夹具与 legacy 生成器。
var usageLogCacheTTLDDLs = []string{
	"ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS cache_creation_1h_tokens bigint NOT NULL DEFAULT 0",
	"ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS price_cache_creation_1h_millis bigint NULL",
}

// usageLogPayerDDLs usage_logs 的 0018 增量列（**test/bootstrap-only**）。
//
// 同 usageLogCacheTTLDDLs 判例（0015）：冻结的 usageLogColumnDefs 是 0001 的生成器
// 输入，0018 的两列由这两条幂等 ALTER 在 bootstrap 建表后补——测试夹具会
// `DROP SCHEMA` 重建（pg_image_logcols_test 等），缺这组就是写入面 42703
// （buildUsageLogCreate 恒显式 SetNillable 两列）。文本与
// 0018_usage_log_payer.up.sql 逐字同源（唯一差异是 IF NOT EXISTS），锚在
// TestUsageLogBootstrapAltersMatchMigrations。
//
// 为什么**不带** 0018 的 CHECK 约束：约束是**迁移专属**的形状（NOT VALID 建、
// VALIDATE 在 0019）；bootstrap 只负责「建表即可写入」的列形状，否则自举库与迁移
// 库会在约束状态上分叉（convalidated 判据会被自举悄悄改变）。
var usageLogPayerDDLs = []string{
	"ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS payer_kind character varying(8) NULL",
	"ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS payer_id bigint NULL",
}

// UsageLogExpandAlterGroup 一个「迁移版本 → 该版本给 usage_logs 加列的 bootstrap-only
// 幂等 ALTER 组」。Version 让「迁移 ↔ 运行时」互锁能逐版本分组锚定（0015、0018
// 各一组），从而 P3/P4 再加列时只追加一组、只改测试里的版本清单，不再改判据形状。
type UsageLogExpandAlterGroup struct {
	Version int64
	DDLs    []string
}

// usageLogExpandAlterGroups 是 usage_logs 全部 bootstrap-only 加列组，按迁移版本序。
// 新增一组 = 新迁移 + 这里追加一行（顺序即版本序，测试按版本号配对）。
var usageLogExpandAlterGroups = []UsageLogExpandAlterGroup{
	{Version: 15, DDLs: usageLogCacheTTLDDLs},
	{Version: 18, DDLs: usageLogPayerDDLs},
}

// UsageLogExpandAlters 按版本序导出全部 bootstrap-only 加列组（深拷贝），仅供
// 「迁移 ↔ 运行时」逐字锚（internal/db/migrate）读取。生产路径不得调用——列的存在性
// 只由版本化迁移与 EnsureUsageLogPartitioned 决定。
func UsageLogExpandAlters() []UsageLogExpandAlterGroup {
	out := make([]UsageLogExpandAlterGroup, len(usageLogExpandAlterGroups))
	for i, g := range usageLogExpandAlterGroups {
		out[i] = UsageLogExpandAlterGroup{Version: g.Version, DDLs: append([]string(nil), g.DDLs...)}
	}
	return out
}

// usageLogExpandIndexDDLs usage_logs 的**迁移后置**部分索引组（0019，**test/bootstrap-only**）。
//
// 与 usageLogIndexDDLs 的分工是**通道**而不是风格：那份清单是冻结 0001 的生成器
// 输入（checksum 漂移 = 所有已发布库启动门 NotReady），0018 之后新增的列/索引一律
// 走「新迁移 + 本清单」。本组必须在 usageLogExpandAlterGroups（加列组）**之后**
// 执行——0018 补列之后谓词 `payer_kind='org'` 才可解析（先建索引后补列 = 42703）。
//
// 文本与 0019_org_funds.up.sql 的同名语句逐字同源（唯一差异是 IF NOT EXISTS 与
// `public.` 前缀），锚在 internal/db/migrate 的 TestUsageLogOrgIndexMatchesBootstrap。
var usageLogExpandIndexDDLs = []string{
	`CREATE INDEX IF NOT EXISTS usagelog_org_unbilled_id ON usage_logs (id)
	WHERE NOT billed AND payer_kind = 'org'`,
}

// UsageLogExpandIndexDDLs 按序导出迁移后置索引组（深拷贝），仅供
// 「迁移 ↔ 自举」逐字锚（internal/db/migrate 的 TestUsageLogOrgIndexMatchesBootstrap）
// 读取。生产路径不得调用——索引的存在性只由版本化迁移与 EnsureUsageLogPartitioned
// 决定。
func UsageLogExpandIndexDDLs() []string {
	return append([]string(nil), usageLogExpandIndexDDLs...)
}

// usageLogReportIndexDDLs 已删除（P5 r2，spec K15）：报表不再读 usage_logs（组织
// 用量改读聚合桶），r1 的 `usagelog_org_payer_created_at` 部分索引与它的自举通道
// 一并作废——索引只服务被作废的现聚合端点，留着只是写放大。
//
// usageLogIndexDDLs 对齐 ent schema Indexes（同名同列；分区表父表索引为
// 分区索引，子分区自动继承）。唯一索引含分区键 created_at（分区表硬约束，
// 见本文件头注释）：request_id 幂等键——COMMIT
// 歧义窗口重试撞 23505 由 flusher 按成功处理（防双扣，见
// internal/billing/flusher.go isUniqueLogConflict）。索引随 bootstrap 重建
// 路径必建（全新安装恒齐，无手动补建面）。
var usageLogIndexDDLs = []string{
	`CREATE INDEX usagelog_created_at ON usage_logs (created_at)`,
	`CREATE INDEX usagelog_group_id_created_at ON usage_logs (group_id, created_at)`,
	`CREATE INDEX usagelog_account_id_created_at ON usage_logs (account_id, created_at)`,
	`CREATE INDEX usagelog_user_id_created_at ON usage_logs (user_id, created_at)`,
	`CREATE INDEX usagelog_key_id_created_at ON usage_logs (key_id, created_at)`,
	`CREATE UNIQUE INDEX usagelog_request_id_created_at ON usage_logs (request_id, created_at)`,
	// ledger-cursor 计费游标（spec 2026-08-23 §一）：部分索引 (id) WHERE NOT
	// billed 即计费游标本体——取批只扫未扣子集，行标记 billed=true 后自动退出
	// 索引（重启天然续传，无 watermark 表）；分区表父表索引为分区索引，子分区
	// 自动继承。ent 无部分索引表达力，仅存于本事实源。
	// （spec-f2opt-wave3 §一）：usagelog_unbilled_created (created_at)
	// WHERE NOT billed 已删除——唯一消费者 UnbilledLag 的 MIN(created_at) 改队头
	// 两步法（部分 id 索引定位 + pkey 回表），marked 步索引维护 -33%。不建
	// (id) WHERE NOT billed AND cost=0——已消灭该查询类，索引是写放大负债。
	`CREATE INDEX usagelog_unbilled_id ON usage_logs (id) WHERE NOT billed`,
	// 供应商记账游标（spec 2026-10-09 §3.3①）：部分索引 (id) WHERE NOT
	// supplier_credited AND supplier_earn_millis > 0——取批 ORDER BY id LIMIT
	// 只扫未记账正收益子集。**键序必须是 (id)**（报表索引不保证有序取前 N）。
	// **部分索引是 G1 的落地载体**：关闭态下行全为 supplier_user_id IS NULL、
	// earn = 0 ⇒ 谓词恒假 ⇒ 新写入不产生条目。I3 backlog 探测须写同一组谓词
	// 才享索引资格（逻辑蕴含，非逐字一致）。
	`CREATE INDEX usagelog_uncredited_earn_id ON usage_logs (id) WHERE NOT supplier_credited AND supplier_earn_millis > 0`,
	// 供应商报表索引（spec 2026-10-09 §3.3②）：(supplier_user_id, created_at)
	// WHERE supplier_user_id IS NOT NULL AND supplier_earn_millis > 0——收益明细
	// （§6.1 earnings 唯一消费者：`WHERE supplier_user_id=$1 AND supplier_earn_millis>0
	// ORDER BY created_at DESC`）按供应商 + 时间窗口。谓词与查询**逐字对齐** ⇒ 只索引
	// **有收益**的行（cost=0 ⇒ earn=0 的供应商行不入索引），显著降低索引尺寸与 INSERT/
	// 标记写放大。**不向后兼容**：仅 bootstrap 建，存量库不自动重建（无迁移逻辑）。
	`CREATE INDEX usagelog_supplier_created_at ON usage_logs (supplier_user_id, created_at) WHERE supplier_user_id IS NOT NULL AND supplier_earn_millis > 0`,
}

// errLogColumnDefs err_logs 分区表 0001 列定义（增量列由自举 ALTER 补齐，
// 锚测试 TestErrLogColumnDefsMatchCreateDDL 断言列集合一致）：错误审计瘦表——
// 无 token/价格列；status_code/error_message（usage_logs 瘦身去掉的排障列）+
// 审计归属（group/account/template/api/user/key）+ billing_tier（tier
// reject 的 tier 维度审计保留）。
var errLogColumnDefs = []string{
	`id bigint NOT NULL DEFAULT nextval('err_logs_id_seq'::regclass)`,
	`request_id varchar NOT NULL`,
	// 2026-08-17，S-E：client_ip 审计列（紧随 request_id）——拒绝行
	// （401 鉴权失败等）也带（guardPipeline 入口鉴权前提取）；NULL = Optional。
	`client_ip text NULL`,
	`group_id bigint NULL`,
	`account_id bigint NULL`,
	`template_id bigint NULL`,
	`user_id bigint NULL`,
	`key_id bigint NULL`,
	`model varchar NOT NULL DEFAULT ''`,
	`format varchar NOT NULL`,
	`status_code integer NOT NULL DEFAULT 0`,
	`error_type varchar NOT NULL DEFAULT 'none'`,
	// commit_state 交付事实（spec-stream-failure-truth §5.4）：与 usage_logs
	// 同列同义——离线统计从 err_logs 取纯错误行时须排除已交付子集（否则已
	// 双轨的失败行会被重复计入错误数）。NULL = 未知（历史行）。
	`commit_state varchar NULL`,
	`error_message varchar NULL`,
	`latency_ms bigint NOT NULL DEFAULT 0`,
	`billing_tier varchar NULL`,
	`created_at timestamptz NOT NULL`,
}

var errLogCreateDDL = partitionedCreateDDL("err_logs", "created_at", errLogColumnDefs)

// errLogAttemptOrdinalDDL err_logs 的 0003 增量列（**test/bootstrap-only**）。
//
// 建表输入 errLogColumnDefs 冻结在 0001，序号列由本语句补。
// 文本与 0003_attempt_logs.up.sql 的同一条
// 语句逐字同源（唯一差异是这里的 IF NOT EXISTS 幂等修饰），锚在
// migrations_ddl_internal_test.go 的 TestErrLogAttemptOrdinalDDLMatchesMigration。
//
// 为什么不让它进 errLogColumnDefs：那份清单是 0001 的**生成器输入**，加一列就是
// 重新生成已冻结的 0001（账本 checksum 漂移 ⇒ 所有已发布库启动门 NotReady）。
//
// 🚨 **生产路径不得经由它加列**：`cmd/server` 里出现 `EnsureErrLogPartitioned`
// 会被 TestCmdServerOwnsNoBootstrapSchema（cmd/server/schema_channel_gate_test.go）
// 直接判红——生产 schema 的唯一通道是 `c3api -migrate up`（版本化 + 账本 + 版本门），
// bootstrap 只服务测试夹具与 legacy 生成器。
const errLogAttemptOrdinalDDL = "ALTER TABLE err_logs ADD COLUMN IF NOT EXISTS attempt_ordinal smallint NULL"

// ErrLogAttemptOrdinalAlter 导出上面那条自举 ALTER，仅供「迁移 ↔ 运行时」逐字锚
// （internal/db/migrate/migrations_ddl_internal_test.go）读取。生产路径不得调用
// ——列的存在性只由 0003 与 EnsureErrLogPartitioned 决定。
func ErrLogAttemptOrdinalAlter() string { return errLogAttemptOrdinalDDL }

// ErrLogStreamAlters 只用于测试自举及与 0026 的逐字互锁；生产只走版本迁移。
func ErrLogStreamAlters() [3]string {
	return [...]string{
		"ALTER TABLE err_logs ADD COLUMN IF NOT EXISTS stream_signals smallint NULL",
		"ALTER TABLE err_logs ADD COLUMN IF NOT EXISTS stream_business_bytes bigint NULL",
		"ALTER TABLE err_logs ADD COLUMN IF NOT EXISTS stream_source_terminal_seen boolean NULL",
	}
}

// errLogIndexDDLs 对齐 ent schema Indexes（同名同列；分区表父表索引为分区
// 索引，子分区自动继承）：created_at 时间窗口查询/清理 + (group_id/user_id,
// created_at) 查询面（架构审查——/err_logs 按用户/组过滤）。
var errLogIndexDDLs = []string{
	`CREATE INDEX errlog_created_at ON err_logs (created_at)`,
	`CREATE INDEX errlog_group_id_created_at ON err_logs (group_id, created_at)`,
	`CREATE INDEX errlog_user_id_created_at ON err_logs (user_id, created_at)`,
}

// attemptLogColumnDefs attempt_logs 分区表列定义（单一事实源，锚
// TestAttemptLogColumnDefsMatchCreateDDL；与 0003_attempt_logs.up.sql 的建表文本
// 由 migrations_ddl_internal_test.go 逐字锚定）。
//
// 本表**不是计费表**：无 token / 价格 / cost 列——它只回答「这次尝试发生了什么」
// （哪次 dispatch、哪个账号、哪个 lane、什么结局、多久）。outcome / error_type
// 复用既有投影词表（flowOutcomeToken / domain.Err*），不新增枚举。
// 语义与列序：
//   - attempt_ordinal 来自 scheduler.Attempt.Ordinal，**允许空洞**（本地拒绝、
//     402 预检不产生行）——不得假设连续，也不得用 max(ordinal) 反推尝试次数；
//   - commit_state NULL = 未知，与 usage_logs/err_logs 同义；
//   - error_message 由写点 TruncateErrMsg(500) 截断后传入（列本身不约束长度）。
var attemptLogColumnDefs = []string{
	`id bigint NOT NULL DEFAULT nextval('attempt_logs_id_seq'::regclass)`,
	`request_id varchar NOT NULL`,
	`attempt_ordinal smallint NOT NULL`,
	`account_id bigint NOT NULL`,
	`lane text NOT NULL`,
	`format text NOT NULL`,
	`status_code integer NOT NULL DEFAULT 0`,
	`outcome text NOT NULL`,
	`error_type text NOT NULL`,
	`commit_state text NULL`,
	`error_message text NULL`,
	`latency_ms bigint NOT NULL DEFAULT 0`,
	`created_at timestamptz NOT NULL`,
}

var attemptLogCreateDDL = partitionedCreateDDL("attempt_logs", "created_at", attemptLogColumnDefs)

// attemptLogIndexDDLs 只有 2 条——对 spec §3.1「三条索引」的**有意偏离**（评审
// 裁决）：分区键 created_at 已支撑时间窗 pruning，保留清理走分区退休（整分区
// DROP，不靠索引），而裸 (created_at) 只带来约 1/3 的写放大与存储、没有任何查询
// 需要它（S3 的查询恒带 request_id 或 account_id + 时间窗）。加第三条之前请先
// 找一个真的会走它的查询。
var attemptLogIndexDDLs = []string{
	`CREATE INDEX attemptlog_request_id_created_at ON attempt_logs (request_id, created_at)`,
	`CREATE INDEX attemptlog_account_id_created_at ON attempt_logs (account_id, created_at)`,
}

// MigrationAttemptLogDDLs 返回 0003_attempt_logs.up.sql 的建表事实源（单表），
// 供「迁移文本 == 运行时事实源」的逐字锚使用（migrations_ddl_internal_test.go）。
// 复用 BaselineTable 而不是第二套结构——它与 MigrationBaselineDDLs 的条目同形。
//
// **不要**把它并进 MigrationBaselineDDLs：那是 0001 的生成器输入，而 0001 已冻结
// （checksum 进账本，改一个字节就是一次启动门 NotReady）。attempt_logs 属 0003。
func MigrationAttemptLogDDLs() BaselineTable {
	return BaselineTable{
		Name:        "attempt_logs",
		Partitioned: true,
		Sequence:    "attempt_logs_id_seq",
		Create:      attemptLogCreateDDL,
		Indexes:     attemptLogIndexDDLs,
	}
}

// usageStatsColumnDefs usage_stats 分区表列定义 v2（单一事实源；spec
// 2026-08-14 离线聚合化重建 + spec 2026-08-23 v2 瘦身：删除 account_id/
// template_id/user_id/is_error 四列，维度 7→3（hour × group × model）；
// call_count（按次调用）+ TTFT 四列（ttft_total_ms/ttft_count/ttft_max_ms/
// ttft_hist bigint[10] 直方图）保留。列定义与 ent schema 一致**除 ttft_hist**
// ——PG bigint[] 数组列 ent 无类型（field.Ints 等是 JSON 语义，无法扫描 PG
// 数组），数组列 carve-out 不进 ent schema，统计读取面
// （ScanStatsDays/StatsTrend 族）走 pgx 直查扫描 []int64。分区键 bucket_time（小时桶聚合 24 桶/区）。id 走
// usage_stats_id_seq（ent bigserial 同款语义——INSERT 不带 id 列走 DEFAULT
// nextval；该表经 bootstrap 建表（表不存在则建，全新安装唯一路径），零迁移
// 逻辑。升级策略：beta 教义全新库自举，无迁移逻辑无
// 兼容路径；bootstrap 对已分区表 no-op 是预期行为非缺陷（旧形状表不在支持
// 范围内，重建全新卷即是迁移）。
var usageStatsColumnDefs = []string{
	`id bigint NOT NULL DEFAULT nextval('usage_stats_id_seq'::regclass)`,
	`bucket_time timestamptz NOT NULL`,
	`group_id bigint NOT NULL DEFAULT 0`,
	`model varchar NOT NULL DEFAULT ''`,
	`request_count bigint NOT NULL DEFAULT 0`,
	`error_count bigint NOT NULL DEFAULT 0`,
	`input_tokens bigint NOT NULL DEFAULT 0`,
	`output_tokens bigint NOT NULL DEFAULT 0`,
	`total_tokens bigint NOT NULL DEFAULT 0`,
	`cache_read_tokens bigint NOT NULL DEFAULT 0`,
	`cache_creation_tokens bigint NOT NULL DEFAULT 0`,
	`cost bigint NOT NULL DEFAULT 0`,
	// raw_cost（spec 2026-08-19）：乘倍率前的原始成本（单位）——离线聚合
	// SUM(raw_cost)（usage_logs 同源口径）；历史桶/缺省 = 0（fresh setup
	// 不迁移，重算即填）。
	`raw_cost bigint NOT NULL DEFAULT 0`,
	// 按次调用：图片生成 = 张数、search = 1；离线聚合
	// sum(call_count) 直取（usage_logs 明细已有 CallCount——图片 6 专列删后的
	// 统一计费模型分量，spec 2026-08-13）。
	`call_count bigint NOT NULL DEFAULT 0`,
	`ttft_total_ms bigint NOT NULL DEFAULT 0`,
	`ttft_count bigint NOT NULL DEFAULT 0`,
	`ttft_max_ms bigint NOT NULL DEFAULT 0`,
	// TTFT 直方图 10 档（spec 2026-08-14）：[0,50) [50,100) [100,200) [200,400)
	// [400,800) [800,1600) [1600,3200) [3200,6400) [6400,12800) [12800,∞)——
	// SQL 侧 count(*) FILTER 逐档计数（PG 原生，零自定义聚合）；查询侧 Go
	// 逐元素合并 + 桶内线性插值（顶桶回落下界 12800，见 stat_repo.go）。
	// v2.2 裁决：ttft_hist 保留于 cube（平台级分位数草图，overview 的
	// ScanStatsDays 消费）；实体卷积表无 hist 列。
	`ttft_hist bigint[] NOT NULL DEFAULT '{0,0,0,0,0,0,0,0,0,0}'`,
	`updated_at timestamptz NOT NULL`,
}

var usageStatsCreateDDL = partitionedCreateDDL("usage_stats", "bucket_time", usageStatsColumnDefs)

// usageStatsIndexDDLs 对齐 ent schema Indexes（同名同列；分区表父表索引为分区
// 索引，子分区自动继承）。唯一索引含分区键 bucket_time（分区表硬约束：唯一
// 索引必须含分区键；顺带即 Upsert 的 ON CONFLICT 目标列序——batched COPY
// 两阶段 merge 在分区表上行为不变。唯一索引列序 = ON CONFLICT 目标列序，
// 改序即破坏幂等写入契约，勿动）。v2 瘦身：三键 (bucket_time, group_id,
// model) 唯一；删除旧 (user_id, bucket_time) 索引（该表已无 user 维）。
var usageStatsIndexDDLs = []string{
	`CREATE UNIQUE INDEX usagestat_bucket_time_group_id_model ON usage_stats (bucket_time, group_id, model)`,
}

// usageEntityStatsColumnDefs usage_entity_stats 分区表列定义（单一事实源；
// spec 2026-08-23 v2.1 新表：实体小时卷积，维度 bucket_time × entity_type
// × entity_id × model；三实体类型 account|user|key 各一条 hour×entity×model
// GROUP BY。无 hist 列（实体视角走 percentile_cont 精确）。分区键
// bucket_time（小时桶聚合 24 桶/区）。id 走 usage_entity_stats_id_seq
// （ent bigserial 同款语义——INSERT 不带 id 列走 DEFAULT nextval；该表经
// bootstrap 建表，全新安装唯一路径，零迁移逻辑。升级策略同 usage_stats——
// beta 全新库自举，无迁移，bootstrap 对已分区表 no-op 预期）。
var usageEntityStatsColumnDefs = []string{
	`id bigint NOT NULL DEFAULT nextval('usage_entity_stats_id_seq'::regclass)`,
	`bucket_time timestamptz NOT NULL`,
	`entity_type varchar NOT NULL`,
	`entity_id bigint NOT NULL`,
	`model varchar NOT NULL DEFAULT ''`,
	`request_count bigint NOT NULL DEFAULT 0`,
	`error_count bigint NOT NULL DEFAULT 0`,
	`call_count bigint NOT NULL DEFAULT 0`,
	`input_tokens bigint NOT NULL DEFAULT 0`,
	`output_tokens bigint NOT NULL DEFAULT 0`,
	`total_tokens bigint NOT NULL DEFAULT 0`,
	`cache_read_tokens bigint NOT NULL DEFAULT 0`,
	`cache_creation_tokens bigint NOT NULL DEFAULT 0`,
	`cost bigint NOT NULL DEFAULT 0`,
	`raw_cost bigint NOT NULL DEFAULT 0`,
	`ttft_total_ms bigint NOT NULL DEFAULT 0`,
	`ttft_count bigint NOT NULL DEFAULT 0`,
	`ttft_max_ms bigint NOT NULL DEFAULT 0`,
	`updated_at timestamptz NOT NULL`,
}

var usageEntityStatsCreateDDL = partitionedCreateDDL("usage_entity_stats", "bucket_time", usageEntityStatsColumnDefs)

// usageEntityStatsIndexDDLs 对齐查询契约：唯一索引含分区键 bucket_time
// （分区表硬约束；唯一索引列序 = ON CONFLICT 目标列序，改序即破坏幂等
// 写入契约，勿动）+ 实体钻取索引 (entity_type, entity_id, bucket_time)。
var usageEntityStatsIndexDDLs = []string{
	`CREATE UNIQUE INDEX usageentity_bucket_time_entity_type_entity_id_model ON usage_entity_stats (bucket_time, entity_type, entity_id, model)`,
	`CREATE INDEX usageentity_entity_type_entity_id_bucket_time ON usage_entity_stats (entity_type, entity_id, bucket_time)`,
}

// usageOrgGroupHourlyColumnDefs 组织×分组×UTC 小时桶分区父表（usage_org_group_hourly，
// 0021_org_reports，P5）的列定义（单一事实源：迁移 DDL 与本表 bootstrap 共用同一份列
// 事实）。锚点：迁移侧 `TestOrgGroupHourlyTableIsPartitioned` / `Test0021UpDownSQLPinned`
// （db/migrate）；真库逐字列集/PK 见 `TestOrgGroupHourlyDimensionWhitelist` 与
// `TestStatsBucketDimensionBudget`（本包内部测试）。
//
// **无 `id` 列**：这张表不需要代理键——唯一键就是业务键
// `(org_id, bucket_time, group_id)`，且业务键已含分区键 `bucket_time`（分区表唯一
// 约束必须含分区键）。既有的四张日分区表都有 `id`+序列，是因为 ent 实体/主键契约
// 要求；本表是 raw SQL 面（无 ent 实体），多一列 id 只会增宽每行（≈152 B/行 的
// 实测口径里 id 是纯税）。
var usageOrgGroupHourlyColumnDefs = []string{
	`org_id bigint NOT NULL`,
	`bucket_time timestamptz NOT NULL`,
	`group_id bigint NOT NULL`,
	`request_count bigint NOT NULL DEFAULT 0`,
	`error_count bigint NOT NULL DEFAULT 0`,
	`cost bigint NOT NULL DEFAULT 0`,
	`input_tokens bigint NOT NULL DEFAULT 0`,
	`output_tokens bigint NOT NULL DEFAULT 0`,
	`total_tokens bigint NOT NULL DEFAULT 0`,
	`updated_at timestamptz NOT NULL DEFAULT now()`,
}

// usageOrgGroupHourlyCreateDDL 分区父表建表语句（由列事实源生成；分区键
// bucket_time ⇒ 每日一分区，保留期用 O(1) DROP 分区而不是有界 DELETE）。
//
// 两个外键保留 0021 的语义：组织/分组都是软删（行恒在）⇒ 非 NULL 的 id 必然满足
// 外键；写侧只收真实分组行（`group_id IS NOT NULL`，见 aggOrgGroupHourlySQL）。
// 表是 raw SQL 面、无 ent 实体；migrate hook 不会 diff 它（ent 不建它）。
var usageOrgGroupHourlyCreateDDL = "CREATE TABLE usage_org_group_hourly (\n\t" +
	strings.Join(usageOrgGroupHourlyColumnDefs, ",\n\t") + ",\n\t" +
	"PRIMARY KEY (org_id, bucket_time, group_id),\n\t" +
	`CONSTRAINT usage_org_group_hourly_org_fk FOREIGN KEY (org_id) REFERENCES public.organizations (id),` + "\n\t" +
	`CONSTRAINT usage_org_group_hourly_group_fk FOREIGN KEY (group_id) REFERENCES public."groups" (id)` + "\n" +
	") PARTITION BY RANGE (bucket_time)"

// usageOrgGroupHourlyIndexDDLs 本表**无二级索引**：唯一索引即 PK
// `(org_id, bucket_time, group_id)`——读侧谓词恒带 org_id + bucket_time 窗口
// （选择性收敛后走 PK 前缀），写侧 ON CONFLICT 目标也是它。分区后 DROP 分区是
// 保留期唯一路径，不需要 bucket_time 单列索引（那正是非分区方案的补丁）。
var usageOrgGroupHourlyIndexDDLs = []string{}

// IsTablePartitioned 查 pg_partitioned_table（pg_class.relkind='p'）判断指定
// 表是否已是分区表（bootstrap 幂等判定）。
func (r *PartitionRepo) IsTablePartitioned(ctx context.Context, table string) (bool, error) {
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, `SELECT COUNT(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = current_schema() AND c.relname = $1 AND c.relkind = 'p'`, []any{table}, rows); err != nil {
		return false, err
	}
	defer rows.Close()
	n, err := entsql.ScanInt(rows)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// IsUsageLogPartitioned usage_logs 是否分区表（bootstrap 幂等判定；既有 API）。
func (r *PartitionRepo) IsUsageLogPartitioned(ctx context.Context) (bool, error) {
	return r.IsTablePartitioned(ctx, "usage_logs")
}

// IsErrLogPartitioned err_logs 是否分区表（bootstrap 幂等判定）。
func (r *PartitionRepo) IsErrLogPartitioned(ctx context.Context) (bool, error) {
	return r.IsTablePartitioned(ctx, "err_logs")
}

// IsUsageStatsPartitioned usage_stats 是否分区表（bootstrap 幂等判定）。
func (r *PartitionRepo) IsUsageStatsPartitioned(ctx context.Context) (bool, error) {
	return r.IsTablePartitioned(ctx, "usage_stats")
}

// IsUsageEntityStatsPartitioned usage_entity_stats 是否分区表（bootstrap 幂等判定）。
func (r *PartitionRepo) IsUsageEntityStatsPartitioned(ctx context.Context) (bool, error) {
	return r.IsTablePartitioned(ctx, "usage_entity_stats")
}

// IsUsageOrgGroupHourlyPartitioned usage_org_group_hourly 是否分区表（P5，0021；
// bootstrap 幂等判定 + 迁移/门禁用例的「父表必须 PARTITION BY RANGE」锚）。
func (r *PartitionRepo) IsUsageOrgGroupHourlyPartitioned(ctx context.Context) (bool, error) {
	return r.IsTablePartitioned(ctx, "usage_org_group_hourly")
}

// partitionExists 分区表是否存在（幂等预建判定；pgx 下 to_regclass 错误处理
// 复杂，直接查 pg_class，任意 relkind 均可——分区子表 relkind='r'）。
func (r *PartitionRepo) partitionExists(ctx context.Context, name string) (bool, error) {
	if r.existsFn != nil { // 测试 seam（见字段注释）；生产恒 nil
		return r.existsFn(ctx, name)
	}
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, `SELECT COUNT(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = current_schema() AND c.relname = $1`, []any{name}, rows); err != nil {
		return false, err
	}
	defer rows.Close()
	n, err := entsql.ScanInt(rows)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// execDDL 执行无参数 DDL（bootstrap/retention；v 形参 *sql.Result 与
// execUpdate 同构）。
func (r *PartitionRepo) execDDL(ctx context.Context, query string) error {
	var res sql.Result
	return r.driver.Exec(ctx, query, []any{}, &res)
}

// isDuplicateObject 判断"对象已存在"类竞态错误（多实例并发 bootstrap/预建
// 分区撞名容忍；ent Conn.Exec 原样透传 pgconn 错误，无需解包）：
//   - 42P07 / 42710 duplicate_object：无 IF NOT EXISTS 的 CREATE（分区表/索引/
//     日分区）撞已存在对象——同一次撞名 PG 按时序报两种码：并发 CREATE TABLE
//     双方都通过"是否已分区"判定时，败者类型名预检落在胜者提交之后 → 撞胜者
//     隐式复合类型 → "type X already exists" 42710；预检落在胜者提交之前 →
//     关系插入撞锁后 42P07（实测并发 bootstrap 两种码均现，TestUsageLog
//     PartitionConcurrentBootstrapPG -race 复现）；
//   - 23505 unique_violation：IF NOT EXISTS 的 CREATE SEQUENCE 并发创建时
//     "检查-插入"在 pg_class 唯一索引上竞态（PG 已知行为，实测出现）——
//     仅在 bootstrap 的 CREATE 步骤使用本判定，23505 只能来自并发建对象。
func isDuplicateObject(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "42P07" || pgErr.Code == "42710" || pgErr.Code == "23505"
}

// isMissingObject 判断"目标对象不存在"竞态错误（42P01 undefined_table）：
// 并发 bootstrap 的 **stale-DROP 窗口**专用（已接受的窗口，见
// ensureTablePartitioned 注释）——实例基于过期的"未分区"判定执行 DROP TABLE
// IF EXISTS，可能误删对方刚建的表（含 OWNED BY 级联的序列）；被删侧后续步骤
// 短暂撞 42P01：OWNED BY/索引/分区引用缺失的表、CREATE TABLE 引用被级联
// 删掉的序列。容忍后由"最后执行 DROP 的实例"补建收敛（其 CREATE 必然成功且
// 无后续 DROP，表最终存在，所有权/索引/分区随之落位）。单实例下 42P01 属配
// 置错误——容忍后由后续 INSERT 显式失败兜底（与撞名容忍同哲学：不阻塞启动、
// 下游响亮失败）。
func isMissingObject(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "42P01"
}

// isBootstrapRaceError 并发 bootstrap 竞态判定（撞名 isDuplicateObject + 缺失
// isMissingObject）：任何"另一实例在途"的 DDL 结果（对象已存在或暂缺）均视为
// 成功继续，双方幂等收敛（最终状态一致，见 ensureTablePartitioned 注释）。
func isBootstrapRaceError(err error) bool {
	return isDuplicateObject(err) || isMissingObject(err)
}

// execDDLTolerateRace 执行 DDL；并发 bootstrap 竞态类错误（撞名 42P07/42710/
// 23505 + 缺失 42P01，见 isBootstrapRaceError）视为成功（另一实例在途，多实
// 例语义见 ensureTablePartitioned），其余错误原样返回。
func (r *PartitionRepo) execDDLTolerateRace(ctx context.Context, query string) error {
	if err := r.execDDL(ctx, query); err != nil {
		if isBootstrapRaceError(err) {
			return nil
		}
		return err
	}
	return nil
}

// ensureTablePartitioned bootstrap（幂等，main 装配在 ent migrate 之后调用）：
// bootstrap 即建表路径（全新安装唯一）——ent migrate 经钩子整表过滤三张分区
// 表（migrateHookExcludesPartitioned），分区表仅由本函数创建：未分区 → DROP
// TABLE（IF EXISTS 恒 no-op）+ 重建分区表/序列/索引 + 预建分区（表结构终态由
// 列事实源定义）；已是分区表 → 仅确保 当日→明日 分区存在后返回。
//
// 多实例语义：两实例同时启动时，"是否已分区"判定与 CREATE 之间
// 另一实例可能已建对象——所有 CREATE 步骤（分区表/索引/日分区）对撞名类错误
// （42P07/42710/23505）容忍后继续，双方幂等收敛。DROP 为 IF EXISTS 不报错；
// 理论窗口下并发实例的 DROP 误删对方刚建的分区表时（stale-DROP 窗口），被删
// 侧 OWNED BY/索引/分区短暂撞 42P01——同样容忍（isBootstrapRaceError 完整覆
// 盖），由"最后执行 DROP 的实例"补建，最终状态一致（对象集合收敛）。
func (r *PartitionRepo) ensureTablePartitioned(ctx context.Context, table, partitionCol string, columnDefs, indexDDLs []string, now time.Time) error {
	return r.ensurePartitionedTable(ctx, table, partitionedCreateDDL(table, partitionCol, columnDefs), table+"_id_seq", indexDDLs, now)
}

// ensurePartitionedTable 是分区父表 bootstrap 的**核心唯一实现**（幂等语义见
// ensureTablePartitioned）：createDDL 由调用方给出（列事实源生成，或本文件里的
// 具名 DDL 常量），seqName 非空时补「序列 + OWNED BY <table>.id」两步（只有带
// `id bigint DEFAULT nextval(...)` 的表需要；usage_org_group_hourly 无 id 列 ⇒
// 传空串跳过）。
func (r *PartitionRepo) ensurePartitionedTable(ctx context.Context, table, createDDL, seqName string, indexDDLs []string, now time.Time) error {
	parted, err := r.IsTablePartitioned(ctx, table)
	if err != nil {
		return err
	}
	if !parted {
		if err := r.execDDL(ctx, `DROP TABLE IF EXISTS `+table); err != nil {
			return fmt.Errorf("drop plain %s: %w", table, err)
		}
		// 序列独立于表创建（CREATE TABLE 的 DEFAULT 需先存在）；OWNED BY 使
		// DROP TABLE 级联回收（serial 同款生命周期）。IF NOT EXISTS 并发下
		// 仍可能 23505（catalog 唯一索引竞态，实测），同样容忍。全步骤走
		// execDDLTolerateRace（撞名 + stale-DROP 窗口缺失 42P01——OWNED BY 目
		// 标表/索引父表/级联删的序列都可能短暂缺失，见 isMissingObject 注释）。
		if seqName != "" {
			if err := r.execDDLTolerateRace(ctx, `CREATE SEQUENCE IF NOT EXISTS `+seqName); err != nil {
				return fmt.Errorf("create %s: %w", seqName, err)
			}
		}
		if err := r.execDDLTolerateRace(ctx, createDDL); err != nil {
			return fmt.Errorf("create partitioned %s: %w", table, err)
		}
		if seqName != "" {
			if err := r.execDDLTolerateRace(ctx, `ALTER SEQUENCE `+seqName+` OWNED BY `+table+`.id`); err != nil {
				return fmt.Errorf("own sequence: %w", err)
			}
		}
		for _, idx := range indexDDLs {
			if err := r.execDDLTolerateRace(ctx, idx); err != nil {
				return fmt.Errorf("create %s index: %w", table, err)
			}
		}
	}
	return r.EnsureTablePartitions(ctx, table, now, now.AddDate(0, 0, 1))
}

// partPartitionedParents 是「按日分区的父表」清单与顺序（spec §2.7 九组中的**八组**
// 按日分区父表；第九组是静态表 routing_flow_snapshot_state，见
// staticPartitionCycleTable）。顺序 = 迁移顺序，别按字母重排——报错时运维看到的第一张
// 表就是最早该存在的表。
//
// 与 `db/migrate/catalog.PartitionParents`（静态指纹/adopt 用）同步；漏登记会让
// 日分区进静态指纹/被 adopt 报 unexpected。
var partPartitionedParents = []struct {
	table     string
	partition string // 分区键（仅作文档与错误信息，建分区由 EnsureTablePartitions 负责）
	since     int64  // 首次建父表的迁移版本
}{
	{"usage_logs", "created_at", 1},
	{"err_logs", "created_at", 1},
	{"usage_stats", "bucket_time", 1},
	{"usage_entity_stats", "bucket_time", 1},
	{"routing_quality_fact", "bucket_minute", 1},
	{"routing_flow_fact", "terminal_minute", 1},
	{"attempt_logs", "created_at", 3},
	{"usage_org_group_hourly", "bucket_time", 21},
}

// staticPartitionCycleTable 是九组的最后一组：静态表（不分区，没有按日实例），
// 唯一建表点是 0001，这里只校验它存在（spec §2.7：运行时不得再 CREATE 它）。
const staticPartitionCycleTable = "routing_flow_snapshot_state"

// EnsureAllTablePartitions 在启动版本门通过后、写 worker 启动前补齐全部分区。
func (r *PartitionRepo) EnsureAllTablePartitions(ctx context.Context, from, to time.Time) error {
	return r.EnsurePartitionsAtVersion(ctx, 0, from, to)
}

// EnsurePartitionsAtVersion 按迁移实际到达的版本补齐 [from, to] 的日分区（0 = 全部）。
// 只跳过未来版本的父表；已到版本缺父表或 0001 静态表仍报错，不另行建表。
func (r *PartitionRepo) EnsurePartitionsAtVersion(ctx context.Context, version int64, from, to time.Time) error {
	for _, p := range partPartitionedParents {
		if version > 0 && p.since > version {
			continue
		}
		ok, err := r.partitionExists(ctx, p.table)
		if err != nil {
			return fmt.Errorf("check partition parent %s: %w", p.table, err)
		}
		if !ok {
			return fmt.Errorf("partition parent public.%s (%s) is missing: run `c3api -migrate up` (parent tables come from migrations, not from startup)",
				p.table, p.partition)
		}
		if err := r.EnsureTablePartitions(ctx, p.table, from, to); err != nil {
			return fmt.Errorf("%s partitions: %w", p.table, err)
		}
	}
	ok, err := r.partitionExists(ctx, staticPartitionCycleTable)
	if err != nil {
		return fmt.Errorf("check %s: %w", staticPartitionCycleTable, err)
	}
	if !ok {
		return fmt.Errorf("public.%s is missing: run `c3api -migrate up` (static tables come from migrations, not from startup)",
			staticPartitionCycleTable)
	}
	return nil
}

// EnsureUsageLogPartitioned usage_logs 分区 bootstrap（既有 API，见
// ensureTablePartitioned；分区键 created_at）。
//
// 🚨 **test/bootstrap-only，不是生产 schema 通道**：与 EnsureErrLogPartitioned 同一
// 警告——`cmd/server` 里出现本函数名会被 TestCmdServerOwnsNoBootstrapSchema 判红。
//
// **bootstrap 必须产出当前形状，不是 0001 的形状**：usageLogColumnDefs 冻结成 0001
// 的生成器输入，而 0013 之后 usage_logs 的当前形状 = 0001 + 两列 1h 缓存写事实
// （0015）+ 两列付款主体归属（0017）。建表后逐条补幂等 ALTER（与迁移文本逐字同源，
// 见 usageLogCacheTTLDDLs / usageLogPayerDDLs），否则写入面（buildUsageLogCreate 的
// Set/SetNillable）在自举库上直接 42703——同 err_logs.attempt_ordinal 的既有判例。
func (r *PartitionRepo) EnsureUsageLogPartitioned(ctx context.Context, now time.Time) error {
	if err := r.ensureTablePartitioned(ctx, "usage_logs", "created_at", usageLogColumnDefs, usageLogIndexDDLs, now); err != nil {
		return err
	}
	// 已建表（含迁移建好的）走 IF NOT EXISTS 无副作用；并发自举由 tolerate-race
	// 收敛（与其余 bootstrap 步骤同一语义）。按版本序执行各加列组。
	for _, group := range usageLogExpandAlterGroups {
		for _, ddl := range group.DDLs {
			if err := r.execDDLTolerateRace(ctx, ddl); err != nil {
				return fmt.Errorf("add usage_logs %04d column: %w", group.Version, err)
			}
		}
	}
	// 加列组全部落地后才建**依赖新列谓词**的部分索引（0018 之后；顺序是结构性的，
	// 见 usageLogExpandIndexDDLs 注释——先建索引后补列 = 42703）。
	for _, ddl := range usageLogExpandIndexDDLs {
		if err := r.execDDLTolerateRace(ctx, ddl); err != nil {
			return fmt.Errorf("add usage_logs expand index: %w", err)
		}
	}
	return nil
}

// EnsureErrLogPartitioned err_logs 分区 bootstrap（同路线复用：独立列事实源 +
// 独立序列 err_logs_id_seq + 独立保留期；分区键 created_at）。
//
// 🚨 **test/bootstrap-only，不是生产 schema 通道**：这是「从零自举」的测试夹具
// 与 legacy 生成器入口（`internal/db/migrate/gen/legacy.go` 用它冻结老形状）。
// 生产进程只允许 `c3api -migrate up` 建表/加列——`cmd/server` 里出现本函数名会被
// TestCmdServerOwnsNoBootstrapSchema（cmd/server/schema_channel_gate_test.go）判红。
//
// **bootstrap 必须产出当前形状，不是 0001 的形状**：建表输入 errLogColumnDefs 被
// 冻结成 0001 的生成器输入（改它 = 已发布库的 checksum 漂移），因此建表后需补
// 0003 的 attempt_ordinal 和 0026 的三列流式观测，否则 ent 查询会报 42703。
func (r *PartitionRepo) EnsureErrLogPartitioned(ctx context.Context, now time.Time) error {
	if err := r.ensureTablePartitioned(ctx, "err_logs", "created_at", errLogColumnDefs, errLogIndexDDLs, now); err != nil {
		return err
	}
	// 已建表（含迁移建好的）走 IF NOT EXISTS 无副作用；并发自举由 tolerate-race
	// 收敛（与其余 bootstrap 步骤同一语义）。
	if err := r.execDDLTolerateRace(ctx, errLogAttemptOrdinalDDL); err != nil {
		return fmt.Errorf("add err_logs.attempt_ordinal: %w", err)
	}
	for _, ddl := range ErrLogStreamAlters() {
		if err := r.execDDLTolerateRace(ctx, ddl); err != nil {
			return fmt.Errorf("add err_logs stream observation: %w", err)
		}
	}
	return nil
}

// statsAggWatermarkDDL 离线聚合 watermark 单行表（spec 2026-08-14：settings
// key-value 形态——单行恒 id=1，CHECK 约束钉死单行；worker 每周期读聚合位置、
// 推进与 DELETE+INSERT 同事务（崩溃回滚 → 游标不动 → 重算恢复不双计）。
// 全新库初始化 = now − 滞后（防首跑扫全史 + DELETE 撞 retention 已 DROP 分区），
// ON CONFLICT DO NOTHING 容忍多实例并发初始化。单行表无分区需求（恒 1 行，
// 不参与保留清理）。IF NOT EXISTS 幂等（bootstrap 重复执行无副作用）。
var statsAggWatermarkDDL = `CREATE TABLE IF NOT EXISTS stats_agg_watermark (
	id bigint NOT NULL,
	watermark timestamptz NOT NULL,
	PRIMARY KEY (id),
	CONSTRAINT stats_agg_watermark_single CHECK (id = 1)
)`

// EnsureUsageStatsPartitioned usage_stats 分区 bootstrap（
// 三表统一分区机制；分区键 bucket_time——小时桶聚合 24 桶/日分区；建表语义同
// ensureTablePartitioned）。同步骤建 stats_agg_watermark 单行表（离线聚合
// worker 的 watermark 存储；撞名类竞态容忍——多实例并发 bootstrap 收敛语义同
// ensureTablePartitioned）。
func (r *PartitionRepo) EnsureUsageStatsPartitioned(ctx context.Context, now time.Time) error {
	if err := r.execDDLTolerateRace(ctx, statsAggWatermarkDDL); err != nil {
		return fmt.Errorf("create stats_agg_watermark: %w", err)
	}
	return r.ensureTablePartitioned(ctx, "usage_stats", "bucket_time", usageStatsColumnDefs, usageStatsIndexDDLs, now)
}

// EnsureTablePartitions 确保 [trunc(now), trunc(until)] 每日分区存在
// （幂等：已存在跳过；until 早于 now → 仅 now 当日）。bootstrap 与 retention
// worker 共用——防日界竞态：分区未建时插入跨日 row 会整体失败（PG 对分区表
// 无自动建分区），必须预留未来分区。start/end 边界统一由调用方传入的 now
// 推导（不内部取 time.Now()，测试可注入任意时钟；worker 每轮
// 现取 now 传入）。
func (r *PartitionRepo) EnsureTablePartitions(ctx context.Context, table string, now, until time.Time) error {
	start := now.UTC().Truncate(24 * time.Hour)
	end := until.UTC().Truncate(24 * time.Hour)
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		name := tablePartitionName(table, d)
		ok, err := r.partitionExists(ctx, name)
		if err != nil {
			return err
		}
		if ok {
			continue
		}
		from := d.Format("2006-01-02 15:04:05-07")
		to := d.AddDate(0, 0, 1).Format("2006-01-02 15:04:05-07")
		if err := r.execDDL(ctx, fmt.Sprintf(`CREATE TABLE %s PARTITION OF %s FOR VALUES FROM ('%s') TO ('%s')`, name, table, from, to)); err != nil {
			if isMissingObject(err) {
				// stale-DROP 窗口父表暂缺：跳过本日——父表由后建者补建，其
				// 同参数分区预建覆盖本日（收敛语义见 isMissingObject；单实例
				// 配置级缺失 → 后续 INSERT 显式失败兜底）。
				continue
			}
			if isDuplicateObject(err) {
				// 并发实例已建该分区：重查确认后继续（多实例语义同上）
				ok2, err2 := r.partitionExists(ctx, name)
				if err2 != nil {
					return err2
				}
				if ok2 {
					continue
				}
				return fmt.Errorf("create partition %s: %w", name, err)
			}
			return fmt.Errorf("create partition %s: %w", name, err)
		}
	}
	return nil
}

// EnsureUsageLogPartitions usage_logs 每日分区预建（既有 API）。
func (r *PartitionRepo) EnsureUsageLogPartitions(ctx context.Context, now, until time.Time) error {
	return r.EnsureTablePartitions(ctx, "usage_logs", now, until)
}

// EnsureErrLogPartitions err_logs 每日分区预建（retention worker 共用）。
func (r *PartitionRepo) EnsureErrLogPartitions(ctx context.Context, now, until time.Time) error {
	return r.EnsureTablePartitions(ctx, "err_logs", now, until)
}

// EnsureAttemptLogPartitions attempt_logs 每日分区预建（retention worker 共用——
// 跨日不重启的实例靠它拿到明日分区；缺分区时插入整体失败，不是慢，是 500）。
func (r *PartitionRepo) EnsureAttemptLogPartitions(ctx context.Context, now, until time.Time) error {
	return r.EnsureTablePartitions(ctx, "attempt_logs", now, until)
}

// EnsureUsageStatsPartitions usage_stats 每日分区预建（retention worker 共用；
// 分区键 bucket_time——日界分区从 now 当日零点起）。
func (r *PartitionRepo) EnsureUsageStatsPartitions(ctx context.Context, now, until time.Time) error {
	return r.EnsureTablePartitions(ctx, "usage_stats", now, until)
}

// EnsureUsageEntityStatsPartitioned usage_entity_stats 分区 bootstrap（spec
// 2026-08-23 v2.1 新表：实体小时卷积，分区键 bucket_time；建表语义同
// ensureTablePartitioned，幂等；升级策略同 usage_stats——全新库自举，bootstrap
// 对已分区表 no-op 预期）。
func (r *PartitionRepo) EnsureUsageEntityStatsPartitioned(ctx context.Context, now time.Time) error {
	return r.ensureTablePartitioned(ctx, "usage_entity_stats", "bucket_time", usageEntityStatsColumnDefs, usageEntityStatsIndexDDLs, now)
}

// EnsureUsageEntityStatsPartitions usage_entity_stats 每日分区预建（retention
// worker 共用；分区键 bucket_time——日界分区从 now 当日零点起；与 usage_stats
// 同 retention 窗口 StatsRetentionDays 180d）。
func (r *PartitionRepo) EnsureUsageEntityStatsPartitions(ctx context.Context, now, until time.Time) error {
	return r.EnsureTablePartitions(ctx, "usage_entity_stats", now, until)
}

// EnsureUsageOrgGroupPartitioned usage_org_group_hourly 分区 bootstrap（P5，
// 0021）：与 usage_entity_stats 同一机制——幂等；已是分区表时只补当日→明日分区。
//
// 🚨 **test/bootstrap-only，不是生产 schema 通道**：生产建表只走
// `c3api -migrate up`（0021 建分区父表）；`cmd/server` 里出现本函数名会被
// TestCmdServerOwnsNoBootstrapSchema 判红。启动/迁移后的分区预建走
// EnsurePartitionsAtVersion（父表已在 partPartitionedParents 登记）。
//
// 与四张既有分区表不同：本表**无 id 列/无专用序列**（列事实源见
// usageOrgGroupHourlyColumnDefs），所以走 ensurePartitionedTable 的 seqName="" 分支。
func (r *PartitionRepo) EnsureUsageOrgGroupPartitioned(ctx context.Context, now time.Time) error {
	return r.ensurePartitionedTable(ctx, "usage_org_group_hourly",
		usageOrgGroupHourlyCreateDDL, "", usageOrgGroupHourlyIndexDDLs, now)
}

// EnsureUsageOrgGroupPartitions usage_org_group_hourly 每日分区预建（retention
// worker 共用；分区键 bucket_time——日界分区从 now 当日零点起；与 usage_stats /
// usage_entity_stats 同 retention 窗口 StatsRetentionDays 180d）。
func (r *PartitionRepo) EnsureUsageOrgGroupPartitions(ctx context.Context, now, until time.Time) error {
	return r.EnsureTablePartitions(ctx, "usage_org_group_hourly", now, until)
}

// DropTablePartitionsBefore DROP 指定表分区下界日期早于 cutoff 的分区（O(1)，
// 按分区名日期判定，无需查元数据）；返回删除个数。保留 >= cutoff 的分区。
func (r *PartitionRepo) DropTablePartitionsBefore(ctx context.Context, table string, cutoff time.Time) (int, error) {
	names, err := r.tablePartitionNames(ctx, table)
	if err != nil {
		return 0, err
	}
	cut := cutoff.UTC().Truncate(24 * time.Hour)
	dropped := 0
	for _, name := range names {
		d, ok := tablePartitionDate(table, name)
		if !ok {
			continue
		}
		if d.Before(cut) {
			if err := r.execDDL(ctx, `DROP TABLE IF EXISTS `+name); err != nil {
				return dropped, fmt.Errorf("drop partition %s: %w", name, err)
			}
			dropped++
		}
	}
	return dropped, nil
}

// tablePartitionNames 当前 schema 下指定父表的分区名（不含父表自身）。只读
// 元数据；DROP 与兜底观测（RoutingFactPartitionStats）共用同一取数口径。
func (r *PartitionRepo) tablePartitionNames(ctx context.Context, table string) ([]string, error) {
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, `SELECT c.relname FROM pg_class c JOIN pg_inherits i ON i.inhrelid = c.oid JOIN pg_class p ON p.oid = i.inhparent JOIN pg_namespace n ON n.oid = c.relnamespace WHERE p.relname = $1 AND n.nspname = current_schema()`, []any{table}, rows); err != nil {
		return nil, err
	}
	names := []string{}
	if err := entsql.ScanSlice(rows, &names); err != nil {
		return nil, err
	}
	return names, nil
}

// DropUsageLogPartitionsBefore usage_logs DROP 分区下界早于 cutoff 的分区
// （既有 API；O(1)）。保留 >= cutoff 的分区。
func (r *PartitionRepo) DropUsageLogPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.DropTablePartitionsBefore(ctx, "usage_logs", cutoff)
}

// retireLockTimeout 分区退休屏障内封闭迟到写入的锁等待上界（§3.11 步骤 4
// "限定锁等待"；OpenPG 的 lock_timeout=5s 只是默认兜底，这里显式 SET LOCAL）。
const retireLockTimeout = "5s"

// RetireUsageLogPartitions usage_logs 分区退休屏障（spec 2026-10-09 §3.11，
// C2）：DROP 前置检查——未确认资金事件不得随 retention 删除。
//
// 对每个候选分区（下界日期 < cutoff）：
//  1. 候选分区按分区名日期选出（同 DropTablePartitionsBefore）；
//  2. 在限定锁等待的事务内对分区取 ACCESS EXCLUSIVE（封闭迟到写入，
//     使检查与 DROP 间无新行）；
//  3. 未确认检查：用消费索引 ① 的同一组谓词 EXISTS / COUNT（NOT
//     supplier_credited AND supplier_earn_millis > 0），并保护既有未扣费事件
//     （NOT billed）；
//     3b. 源日封账核对（§3.10）：按 earn>0、uid、UTC 源日聚合 Σcost/Σearn/
//     row_count，与 supplier_reconciliation FULL JOIN 核缺键/多键/数值/状态；
//     3c. 一致 ⇒ 原子置 state='closed' + closed_revision/closed_at（影响行数 ==
//     需封账源日键数）；
//  4. 锁内复检通过（未确认为空 + 封账一致）⇒ 同事务 DROP；否则**禁止 DROP**，
//     记入 Blocked（不一致 / 仍 open 均 blocked 并持久留证）；
//  5. 不得"先查空、再任意时间 DROP"（检查、封账、锁、DROP 同一事务）。
//
// 被挡分区由调用方（retention worker）呈现为独立持久告警 + ETA（Step 5）。
func (r *PartitionRepo) RetireUsageLogPartitions(ctx context.Context, cutoff time.Time) (domain.UsageLogRetireResult, error) {
	var res domain.UsageLogRetireResult
	names, err := r.tablePartitionNames(ctx, "usage_logs")
	if err != nil {
		return res, err
	}
	cut := cutoff.UTC().Truncate(24 * time.Hour)
	for _, name := range names {
		d, ok := tablePartitionDate("usage_logs", name)
		if !ok {
			continue
		}
		if !d.Before(cut) {
			continue
		}
		blocked, dropped, err := r.retireOneUsageLogPartition(ctx, name)
		if err != nil {
			return res, err
		}
		if blocked != nil {
			res.Blocked = append(res.Blocked, *blocked)
			continue
		}
		if dropped {
			res.Dropped++
		}
	}
	return res, nil
}

// retireOneUsageLogPartition 单分区屏障判定 + DROP（见 RetireUsageLogPartitions）。
// 返回 (blocked, dropped, err)：blocked != nil ⇒ 禁止 DROP（已记阻断证据）；
// dropped=true ⇒ 已成功 DROP；分区已消失或不存在 ⇒ 均返回 (nil,false,nil)。
func (r *PartitionRepo) retireOneUsageLogPartition(ctx context.Context, name string) (*domain.BlockedPartition, bool, error) {
	tx, err := r.driver.Tx(ctx)
	if err != nil {
		return nil, false, err
	}
	// Commit 成功后 Rollback 返回 ErrTxClosed，忽略（与 settlePGX 同款）。
	defer func() { _ = tx.Rollback() }()

	var res sql.Result
	if err := tx.Exec(ctx, `SET LOCAL lock_timeout = '`+retireLockTimeout+`'`, []any{}, &res); err != nil {
		return nil, false, err
	}
	// 2. 封闭迟到写入：ACCESS EXCLUSIVE 锁分区。分区已消失（stale）⇒ 视为已退休。
	if err := tx.Exec(ctx, `LOCK TABLE `+name+` IN ACCESS EXCLUSIVE MODE`, []any{}, &res); err != nil {
		if isMissingObject(err) {
			return nil, false, nil
		}
		if isLockNotAvailable(err) {
			// 锁等待超时：无法封闭写入 ⇒ 禁止 DROP（保守），记 blocked（计数未知 -1）。
			return &domain.BlockedPartition{Name: name, UncreditedEarnRows: -1, UnbilledRows: -1}, false, nil
		}
		return nil, false, err
	}
	// 3. 未确认检查（与消费索引 ① 逻辑蕴含的同一组谓词）+ 未扣费事件保护。
	//    持锁事实由 readPendingPartitionFacts 在**同一 tx** 内读取。
	facts, err := readPendingPartitionFacts(ctx, tx, name)
	if err != nil {
		return nil, false, err
	}
	if facts.UncreditedEarnRows > 0 || facts.UnbilledRows > 0 {
		// 4. 未通过检查 ⇒ 禁止 DROP（事务仍持有锁，defer Rollback 释放）。
		bp := &domain.BlockedPartition{Name: name, UncreditedEarnRows: facts.UncreditedEarnRows, UnbilledRows: facts.UnbilledRows}
		if facts.OldestUncredited.Valid {
			ms := facts.OldestUncredited.Time.UnixMilli()
			bp.OldestUncredited = &ms
		}
		return bp, false, nil
	}
	// 3b. 源日封账核对（§3.10/§3.11）：按 earn>0、uid、UTC 源日聚合
	//     Σcost/Σearn/row_count，与 supplier_reconciliation FULL JOIN 核缺键/
	//     多键/数值。永久封账证据是本分区 DROP 前必须先对上的原始事实。
	srcKeys, mismatch, openMatched, err := reconcilePartitionAggregates(ctx, tx, name)
	if err != nil {
		return nil, false, err
	}
	if mismatch > 0 {
		// 键集合或数值不一致 ⇒ 禁止 DROP，留证（绝不静默清掉债务）。
		return &domain.BlockedPartition{Name: name, ReconSourceKeys: srcKeys, ReconMismatch: mismatch}, false, nil
	}
	// 3c. 原子封账：仅 open 的匹配行置 closed；影响行数必须 == 需封账源日键数，
	//     否则 blocked（不 DROP）。
	if openMatched > 0 {
		closed, cerr := closeReconciledSourceDays(ctx, tx, name, time.Now().UnixMilli())
		if cerr != nil {
			return nil, false, cerr
		}
		if closed != openMatched {
			return &domain.BlockedPartition{Name: name, ReconSourceKeys: srcKeys, ReconOpenKeys: openMatched - closed}, false, nil
		}
	}
	// 4. 锁内复检通过 ⇒ 同事务 DROP。
	if err := tx.Exec(ctx, `DROP TABLE IF EXISTS `+name, []any{}, &res); err != nil {
		if isMissingObject(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return nil, true, nil
}

// pendingPartitionFacts 退休屏障在**持有 ACCESS EXCLUSIVE 锁的同一 tx** 内读取的
// 判定事实（§3.11）：未确认正收益行数 + 其最早 created_at + 未扣费行数。
type pendingPartitionFacts struct {
	UncreditedEarnRows int64        // `NOT supplier_credited AND supplier_earn_millis > 0`
	OldestUncredited   sql.NullTime // 同谓词的 MIN(created_at)
	UnbilledRows       int64        // `NOT billed`
}

// readPendingPartitionFacts 持锁读取退休判定事实：同谓词的 COUNT 与 MIN(created_at)
// 合并为单查询；未扣费 COUNT 独立查询（其谓词不同，合并会改变索引计划，故保留）。
// 动态表名由受控分区名来源提供（非用户输入）。helper 与调用方复用同一 tx。
func readPendingPartitionFacts(ctx context.Context, tx dialect.Tx, name string) (pendingPartitionFacts, error) {
	var f pendingPartitionFacts
	ucRows := &entsql.Rows{}
	if err := tx.Query(ctx, `SELECT COUNT(*), MIN(created_at) FROM `+name+` WHERE NOT supplier_credited AND supplier_earn_millis > 0`, []any{}, ucRows); err != nil {
		return f, err
	}
	if ucRows.Next() {
		if err := ucRows.Scan(&f.UncreditedEarnRows, &f.OldestUncredited); err != nil {
			ucRows.Close()
			return f, err
		}
	}
	ucRows.Close()
	ubRows := &entsql.Rows{}
	if err := tx.Query(ctx, `SELECT COUNT(*) FROM `+name+` WHERE NOT billed`, []any{}, ubRows); err != nil {
		return f, err
	}
	if ubRows.Next() {
		if err := ubRows.Scan(&f.UnbilledRows); err != nil {
			ubRows.Close()
			return f, err
		}
	}
	ubRows.Close()
	return f, nil
}

// retireReconSrc 源日封账聚合 CTE（§3.10）：谓词与记账链一致（earn>0、uid、
// UTC 源日），与 supplier_reconciliation 的写入维度同源（credit 事务内按源行
// created_at 的 UTC 日 upsert）。%s = 分区名（来自 pg 分区列表，非用户输入）。
const retireReconSrc = `WITH src AS (
 SELECT supplier_user_id AS uid,
        (created_at AT TIME ZONE 'UTC')::date AS day,
        SUM(cost)::bigint AS gross,
        SUM(supplier_earn_millis)::bigint AS earned,
        COUNT(*)::bigint AS cnt
   FROM %s
  WHERE supplier_earn_millis > 0 AND supplier_user_id IS NOT NULL
  GROUP BY 1, 2
)`

// reconcilePartitionAggregates 分区源日聚合与 supplier_reconciliation 的核对
// （§3.10/§3.11）：返回 (源聚合键数, 不一致键数, 数值一致且仍 open 的键数)。
// 不一致 = 缺汇总行 / 多汇总行 / Σcost、Σearn、row_count 任一偏差。仅比对
// 本分区出现过的 source_day（外层分区锁内，源日聚合与汇总不会被并发改写）。
func reconcilePartitionAggregates(ctx context.Context, tx dialect.Tx, name string) (srcKeys, mismatch, openMatched int64, err error) {
	q := fmt.Sprintf(retireReconSrc+`
SELECT
  (SELECT count(*)::bigint FROM src),
  (SELECT count(*)::bigint
     FROM src s
     FULL OUTER JOIN (
       SELECT r.supplier_user_id AS uid, r.source_day AS day, r.gross_cost AS gross,
              r.earned AS earned, r.row_count AS cnt
         FROM supplier_reconciliation r
        WHERE r.source_day IN (SELECT day FROM src)
     ) rec ON rec.uid = s.uid AND rec.day = s.day
    WHERE s.uid IS NULL OR rec.uid IS NULL
       OR s.gross <> rec.gross OR s.earned <> rec.earned OR s.cnt <> rec.cnt),
  (SELECT count(*)::bigint
     FROM src s
     JOIN supplier_reconciliation r
       ON r.supplier_user_id = s.uid AND r.source_day = s.day
    WHERE r.state = 'open'
      AND s.gross = r.gross_cost AND s.earned = r.earned AND s.cnt = r.row_count)`, name)
	rows := &entsql.Rows{}
	if err = tx.Query(ctx, q, []any{}, rows); err != nil {
		return 0, 0, 0, err
	}
	defer rows.Close()
	if rows.Next() {
		if err = rows.Scan(&srcKeys, &mismatch, &openMatched); err != nil {
			return 0, 0, 0, err
		}
	}
	return srcKeys, mismatch, openMatched, rows.Err()
}

// closeReconciledSourceDays 原子封账本分区已核对的源日（§3.10）：仅 open 的匹配
// 行置 state='closed' + closed_revision/closed_at，返回影响行数（调用方须断言
// == 需封账源日键数）。已 closed 且数值一致的行不动（DROP 重试幂等）。
func closeReconciledSourceDays(ctx context.Context, tx dialect.Tx, name string, revision int64) (int64, error) {
	q := fmt.Sprintf(retireReconSrc+`
UPDATE supplier_reconciliation r
   SET state = 'closed', closed_revision = $1, closed_at = clock_timestamp()
  FROM src s
 WHERE r.supplier_user_id = s.uid AND r.source_day = s.day
   AND r.state = 'open'`, name)
	var res sql.Result
	if err := tx.Exec(ctx, q, []any{revision}, &res); err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// isLockNotAvailable 判断锁等待超时/锁不可用（55P03 lock_not_available；
// lock_timeout 触发即此码）。
func isLockNotAvailable(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "55P03"
}

// DropErrLogPartitionsBefore err_logs DROP 分区下界早于 cutoff 的分区（独立
// 保留期：cutoff 由 usage.ErrLogRetentionDays 推导，两表各自调度）。
func (r *PartitionRepo) DropErrLogPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.DropTablePartitionsBefore(ctx, "err_logs", cutoff)
}

// DropAttemptLogPartitionsBefore attempt_logs DROP 分区下界早于 cutoff 的分区
// （独立保留期：cutoff 由 usage.AttemptRetentionDays 推导；attempt_logs 无资金
// 语义，不需要 usage_logs 那样的退休屏障——它只是一份可丢的尝试明细）。
func (r *PartitionRepo) DropAttemptLogPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.DropTablePartitionsBefore(ctx, "attempt_logs", cutoff)
}

// DropUsageStatsPartitionsBefore usage_stats DROP 分区下界早于 cutoff 的分区
// （PG DELETE 不释放空间，180 天保留清理必须分区 DROP
// O(1)——替代逐行 DELETE 方案；cutoff 由 usage.StatsRetentionDays 推导）。
func (r *PartitionRepo) DropUsageStatsPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.DropTablePartitionsBefore(ctx, "usage_stats", cutoff)
}

// DropUsageEntityStatsPartitionsBefore usage_entity_stats DROP 分区下界早于
// cutoff 的分区（与 usage_stats 共用 StatsRetentionDays 180d，同一循环
// DROP+预建；PG DELETE 不释放空间，必须分区 DROP O(1)）。
func (r *PartitionRepo) DropUsageEntityStatsPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.DropTablePartitionsBefore(ctx, "usage_entity_stats", cutoff)
}

// DropUsageOrgGroupPartitionsBefore usage_org_group_hourly DROP 分区下界早于
// cutoff 的分区（P5 的结构性修复：非分区表的有界 DELETE 吞吐上限 = 12 万行/天，
// 约 50 个满活跃组织（×100 组）即饱和，保留期配置再调大也挡不住无界增长；
// 分区后保留 = O(1) DROP，无扫描/无删除速率问题）。cutoff 与
// usage_stats/usage_entity_stats 共用 StatsRetentionDays（同一循环、错误隔离）。
func (r *PartitionRepo) DropUsageOrgGroupPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.DropTablePartitionsBefore(ctx, "usage_org_group_hourly", cutoff)
}

// redemptionUsesDeleteBatchLimit redemption_uses 每轮批删上限（批删有界：
// 普通表无分区可 DROP，不能对齐分区表 O(1) DROP 形态——有界 DELETE 防长事务
// 持锁；低频表单轮即清，超大批多轮收敛）。
const redemptionUsesDeleteBatchLimit = 5000

// DeleteRedemptionUsesBefore redemption_uses 有界批删（retention worker
// 周期任务调用；TTL 定死 90 天，cutoff = now - 90 天由调用方推导）：
//   - 普通表无分区可 DROP → 走 DELETE 批删路径（与三张分区表 O(1) DROP 并存，
//     均为 retention worker 周期面内的清理手段）；
//   - 每轮至多删 redemptionUsesDeleteBatchLimit 行（子查询 LIMIT 有界；DELETE
//     按 id 升序取超窗行——收敛确定，无游标/页码，多轮各自重新取最小 id）；
//   - 返回本轮实际删除行数（0 = 已收敛，幂等）。
func (r *PartitionRepo) DeleteRedemptionUsesBefore(ctx context.Context, cutoff time.Time) (int, error) {
	var res sql.Result
	query := `DELETE FROM redemption_uses WHERE id IN (SELECT id FROM redemption_uses WHERE created_at < $1 ORDER BY id LIMIT ` + strconv.Itoa(redemptionUsesDeleteBatchLimit) + `)`
	if err := r.driver.Exec(ctx, query, []any{cutoff}, &res); err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// orgGroupHourlyDeleteBatchLimit / DeleteUsageOrgGroupHourlyBefore 已删除
// （P5 fix round1，F1）：非分区 + 有界 DELETE 的吞吐上限（5000 行/时 × 1/时 =
// 12 万行/天）会在约 50 个满活跃组织（×100 组）处饱和，保留期配置再调大也挡不住
// 无界增长。该表改为**按天分区**，保留期 = O(1) DROP 分区（见
// DropUsageOrgGroupPartitionsBefore / EnsureUsageOrgGroupPartitions），不再有
// 任何逐行 DELETE 路径。

// migrateHookExcludesPartitioned 让 ent migrate 跳过**有 ent 实体的 4 张分区父表**
// （`usage_logs` + `err_logs` + `usage_stats` + `usage_entity_stats`）——分区表 DDL
// 由 ensureTablePartitioned 独占管理。
//
// 注意另外 4 张按日分区父表**不在本过滤集里、也不需要**：`routing_quality_fact` /
// `routing_flow_fact` / `attempt_logs` / `usage_org_group_hourly` 都没有 ent 实体
// （前两张与 attempt_logs 是 raw SQL/手写迁移，最后一张是 0021 的 raw SQL 表），
// ent 的 Tables 里根本没有它们。所以「ent 迁移跳过的分区表」= 4 张；全仓按日分区父表
// = 8 张（见 partPartitionedParents / catalog.PartitionParents）。
// 真实 PG 实测
// 结论（2026-08-09，ent v0.14.6 + atlas v0.36.2 + PostgreSQL 18）：atlas 能
// 识别已存在的分区表（分区键属性），与 ent schema 的普通表定义 diff 时在规划
// 期直接报错 "sql/schema: partition key cannot be dropped from ..."——即任何
// "普通表 → 分区表"的 diff 都不可行，ent migrate 对分区表必然失败，且无
// migrate 选项可容忍（ent 无禁用主键/分区键 diff 的选项）。故用 schema.WithHooks
// 在 Create 前过滤这些表，ent 永不 diff/DDL 分区表；表的存在性/列结构/索引
// 完全由 bootstrap 维护（与 ent schema 列定义一致，见 partitionedCreateDDL）。
func migrateHookExcludesPartitioned() schema.MigrateOption {
	return schema.WithHooks(hookExcludesPartitionedTables())
}

// hookExcludesPartitionedTables 是分区排除的**唯一实现**：只过滤分区父表，
// 其余表对象原样透传（不克隆、不改列）。它被两个 hook 复用（spec §4.2）：
//   - migrateHookExcludesPartitioned（runtime automigrate，repository.NewWithPG）；
//   - MigrateHookForBaseline（gen-only：本 hook + PostBaselineColumns 删列）。
//
// 返回 schema.Hook 而不是 MigrateOption：MigrateHookForBaseline 需要用
// schema.WithHooks 把两个 hook 组合进同一次 Create 链，MigrateOption 是
// func(*Atlas) 无法相互组合。
func hookExcludesPartitionedTables() schema.Hook {
	return func(next schema.Creator) schema.Creator {
		return schema.CreateFunc(func(ctx context.Context, tables ...*schema.Table) error {
			kept := make([]*schema.Table, 0, len(tables))
			for _, t := range tables {
				if t.Name != usagelog.Table && t.Name != errlog.Table && t.Name != usagestat.Table && t.Name != "usage_entity_stats" {
					kept = append(kept, t)
				}
			}
			return next.Create(ctx, kept...)
		})
	}
}
