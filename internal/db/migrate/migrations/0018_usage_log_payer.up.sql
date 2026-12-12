-- 0018_usage_log_payer.up.sql — 手写迁移（**非生成物**）。
--
-- 付款主体契约（spec 2026-12-12-org-shared-balance §4.3，P2）：usage_logs 加
-- payer_kind / payer_id 两列 + **一条合并的** NOT VALID CHECK。K2 冻结形状：
--   - 两列可空**成对**（NULL = 个人付款，非 NULL = 组织付款）；
--   - payer_kind 值域只有 'org'（NULL = 个人；第三个值会让本阶段的两条用户车道
--     的正面白名单永久不认它 ⇒ 行滞留未结算，所以形状 CHECK 必须现在就把值域
--     收死，而不是等结算侧发现）；
--   - payer_id 是组织 id（> 0）。
--
-- 为什么写成**一条** CHECK 而不是三条：三条约束在 ADD CONSTRAINT 时各做一次全表
-- 扫描（分区父表 × 31 分区），而它们判据完全重叠——合成一条把扫描次数从 3 降到 1。
--
-- 为什么是 `NOT VALID`（**本迁移绝不 VALIDATE**）：`ADD COLUMN` 已经在分区父表
-- 上持 ACCESS EXCLUSIVE；同一事务里 `ADD CONSTRAINT ... CHECK` 不带 NOT VALID 会
-- 立即做全表校验，锁会一直持到 COMMIT（1.2 亿行 ≈28s/条，连 SELECT 都堵）。
-- NOT VALID 只写目录、不扫表（实测 18ms），存量行天然合法（历史行两列恒 NULL）。
-- 校验（VALIDATE CONSTRAINT）在 **0019**：独立事务只持 ShareUpdateExclusive，
-- 不堵读写。⚠ 本阶段运行的验收判据就是 `convalidated = false`（见
-- internal/db/migrate 的测试），提前 VALIDATE 会直接红。
--
-- 为什么现在抬水位（RequiredVersion 17 → 18）：ent 生成的 UsageLog 实体**恒带**
-- 这两列——读面（QueryUsages / 计数 / 任何 ent UsageLog 查询）的 SELECT 展开全部
-- schema 列，head<18 的库上触达即 42703；写面 buildUsageLogCreate 也显式声明
-- SetNillable 两列（P2 值为 nil ⇒ 列不落库 = DB NULL，因此**本阶段写入**在 head<18
-- 上不会报错，但读面会）。这是请求路径真的依赖新列，必须启动门拦成 readonly。
--
-- 为什么**不建索引**：两列在 P2 没有任何消费者（用户两车道用 `payer_kind IS NULL`
-- 正面白名单，该谓词由既有的 usagelog_unbilled_id 部分索引承担）；组织车道的
-- `payer_kind = 'org'` 部分索引属于 P3（有消费者时再建，见 spec §4.4）。
--
-- 与 0015 同型：usage_logs 是 0001 里的**分区父表**，列因此还要在
-- repository/partition.go 的 bootstrap-only 幂等 ALTER 组里补一份（测试夹具
-- DROP SCHEMA 重建后必须仍是当前形状），且**不得**回流到冻结的
-- usageLogColumnDefs / usageLogCopyColumns / 0001 生成物。
--
-- ⚠ 已应用迁移不可变；本文件一经合并即冻结（checksum 漂移会让二进制 NotReady）。
SET search_path = public;

ALTER TABLE public.usage_logs ADD COLUMN payer_kind character varying(8) NULL;
ALTER TABLE public.usage_logs ADD COLUMN payer_id bigint NULL;
ALTER TABLE public.usage_logs ADD CONSTRAINT usage_logs_payer_check CHECK (
	(payer_kind IS NULL) = (payer_id IS NULL)
	AND (payer_kind IS NULL OR payer_kind = 'org')
	AND (payer_id IS NULL OR payer_id > 0)) NOT VALID;
