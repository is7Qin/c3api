-- 0021_org_reports.up.sql — 手写迁移（**非生成物**）。
--
-- 组织报表（spec 2026-12-12-org-shared-balance §4.1 / §12-P5，P5）：
--   ① 两个 `(org_id)` 普通索引（对账流水 / 组织审计的按组织过滤）；
--   ② 新表 `usage_org_group_hourly` 的**分区父表**（组织 × 分组 × UTC 小时的有界
--      卷积桶；PARTITION BY RANGE (bucket_time)，按天一分区）。
--
-- # 为什么必须是一张新表（而不是把维度塞进既有桶）
--
-- 两套既有桶都装不下「组织 × 分组」这**一个**问题：
--   - `usage_stats`（平台卷积）维度是 `(hour, group_id, model)`，**没有 payer**；
--   - `usage_entity_stats`（实体卷积）维度是 `(hour, entity_type, entity_id, model)`，
--     只有**一条**实体轴——可以把 `entity_type` 扩成第 4 个值 `'org'`（P5 已做，那是
--     「组织×模型」），但一行只能有一个实体 id，没有 `group_id` 列，无法表达
--     「组织×分组」。
-- 把 `(org, group)` 编码进 `entity_id` 是明令禁止的反模式（不可查、不可索引、破坏
-- 实体轴语义 ⇒ K16-⑤）；而给 `usage_entity_stats` 加 `group_id` 列会改**分区父表**
-- 的唯一键与冻结形状（历史桶语义断裂：旧小时 group=0 是合计、新小时是分组合计），
-- 并且三维交叉 `(org, model, group)` 正是 K16-① 要消灭的爆炸形态。
--
-- # 为什么**小时存、日读**（K16-③，round-1 修正）
--
-- 「组织切片用**日**聚合、**读时对 ≤24 个桶求和**」的落点是**读侧合成日**，不是
-- 写侧存日桶：
--   - 写侧小时桶与既有 `usage_stats` / `usage_entity_stats` **完全同形**：
--     DELETE+INSERT 范围 = 聚合窗口 `[delFrom, delTo)`（默认 5 分钟一轮的触发器
--     只重算 `[trunc_hour(W), trunc_hour(T)+1h)`），每轮成本**有界**（≈1–2 小时窗口，
--     实测日均放大 13×）、增量可重算、崩溃重放幂等；
--   - 若写侧存**日**桶：日桶一行汇总整天，部分日无法被 DELETE+INSERT 覆盖 ⇒ 每轮
--     必须把「今天 00:00 → now」整日重算。5 分钟周期下 20:00 时每轮扫 20 小时，
--     一天 288 轮 ≈ **240× 当日数据重复扫描**（round-1 评审确认这是结构问题）；
--   - 读侧合成日只有 ≤24 行/天/组，谓词写在原列 `bucket_time` 上（可下推、可走
--     PK 前缀），`date_trunc`/`::date` 只用于**输出**分组。
--
-- # 为什么**按天分区**（P5 fix round1，F1；结构性修复）
--
-- 此前本表是**非分区**普通表 + retention 有界批删（5000 行/轮 × 1 轮/小时 =
-- **12 万行/天**删除吞吐）。写入上界 = 活跃组合 × 24 行/天，约 **50 个满活跃组织**
-- （×100 组）即达删除上限；超过后无论 `usage.stats_retention_days` 调 7 还是 400，
-- 表都无界增长（且 bucket_time-only 的 DELETE 无索引可用、每轮全表扫）。
-- 改为按 `bucket_time` 按天分区后，保留 = **O(1) DROP 过期分区**（与
-- `usage_stats` / `usage_entity_stats` 同一机制：`catalog.PartitionParents` 登记，
-- retention worker 同一个 StatsRetentionDays 循环 DROP + 预建今明两天）。
-- 迁移只建**分区父表**，具体日分区由启动/迁移后的 `EnsureAllTablePartitions`
-- 预建（PG 无自动建分区；分区名 = `usage_org_group_hourly_YYYYMMDD`）。
--
-- # 基数上界（K16-④，有门禁用例）
--
-- 行数上界 = **活跃 (org,group) 组合 × 小时数**（小时数 = 保留天数 × 24）：100 组
-- 来自 `PUT /organizations/{id}/group-assignments` 的结构性上限（service 的
-- `orgMaxGroups`），行数 = 有流量的 (org,hour,group) 组合（GROUP BY 天然稀疏），
-- 不是全笛卡尔积。本表**不含** `model`（三维交叉）、不含 user/key（高基数轴，
-- K16-②）。
--
-- # 写入方（唯一）
--
-- stats-agg worker（`internal/usage/stats_agg.go`）：与 `usage_stats` /
-- `usage_entity_stats` **同一事务**写入（DELETE `[delFrom, delTo)` + INSERT ...
-- ON CONFLICT (org_id, bucket_time, group_id) DO UPDATE 覆盖），失败整体回滚
-- ⇒ watermark 不推进、重算不双计。`bucket_time` 恒为 UTC 整点
-- （`date_trunc('hour', created_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'`，与既有
-- `aggEntityDimCols` 逐字同形）。
--
-- # 语义边界（契约事实）
--
-- by-group 切片**只覆盖有分组的请求**：写侧 `WHERE group_id IS NOT NULL`（不
-- COALESCE 成 0——新表 group_id 有 `→ groups(id)` 外键，0/NULL 不是真实分组）。
-- 未分组请求仍然计入组织总量与「按模型」（`usage_entity_stats` 的
-- `entity_type='org'` 桶），只是不出现在「按分组」报表里。
--
-- # 不回填（K18）
--
-- 桶是前向聚合（watermark 只推进），上线前没有迁移行 ⇒ 组织分组统计自上线起；
-- V1 不做历史回填，UI 不得出现「自上线起」提示。
--
-- # 索引
--
--   ① `org_balance_logs_org_id`：对账报表按 org_id 聚合资金流水（I/O/WO 三面）。
--      该表此前只有 `(org_id, request_key)` 部分唯一索引（request_key 非空才入索引
--      ⇒ 普通流水行不在其中），按 org_id 聚合会退化成全表扫。
--   ② `org_audit_log_org_id`：组织审计面按 org_id 过滤（审计视图/回看）。
--      两张表的读面都是「某组织的全部行」⇒ 普通 `(org_id)` 索引不加谓词。
--      两张表是普通表（行数与 usage_logs 不在一个量级），迁移内直接建即可。
--
-- 金额单位（spec money-unit-scale）：`usage_org_group_hourly.cost` 是金额列 ⇒ 按**新单位**
-- 解读（1 USD = 1e9 单位，`domain.MoneyUnitsPerUSD`，与 `usage_logs.cost` 同口径）；
-- 本迁移只建表、无回填、无缩放。`price_multiplier` 是万分数（不是金额）⇒ 与单位无关。
---- ⚠ 已应用迁移不可变；本文件一经合并即冻结（checksum 漂移会让二进制 NotReady）。
--
-- 回滚（0021_org_reports.down.sql）：逆序 DROP 表与两个索引（幂等）。本表是**派生
-- 聚合数据**（可从 usage_logs 前向重算，但历史水位不回溯 ⇒ 回滚会丢组织分组历史），
-- 索引是纯性能结构。**DROP 分区父表会连带删掉全部分区**（其数据同属派生面）。
SET search_path = public;

CREATE INDEX IF NOT EXISTS org_balance_logs_org_id ON public.org_balance_logs (org_id);
CREATE INDEX IF NOT EXISTS org_audit_log_org_id ON public.org_audit_log (org_id);

-- 分区父表（只建父表，不建具体日分区：日分区由 EnsureAllTablePartitions 预建，
-- 与 usage_stats / usage_entity_stats 同一机制）。主键必须含分区键 bucket_time。
-- 无 `id` 列/无序列：唯一键就是业务键（本表是 raw SQL 面，无 ent 实体）。
CREATE TABLE public.usage_org_group_hourly (
	org_id bigint NOT NULL,
	bucket_time timestamptz NOT NULL,
	group_id bigint NOT NULL,
	request_count bigint NOT NULL DEFAULT 0,
	error_count bigint NOT NULL DEFAULT 0,
	cost bigint NOT NULL DEFAULT 0,
	input_tokens bigint NOT NULL DEFAULT 0,
	output_tokens bigint NOT NULL DEFAULT 0,
	total_tokens bigint NOT NULL DEFAULT 0,
	updated_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (org_id, bucket_time, group_id),
	CONSTRAINT usage_org_group_hourly_org_fk FOREIGN KEY (org_id) REFERENCES public.organizations (id),
	CONSTRAINT usage_org_group_hourly_group_fk FOREIGN KEY (group_id) REFERENCES public."groups" (id)
) PARTITION BY RANGE (bucket_time);
