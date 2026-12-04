-- 0015_usage_log_cache_ttl.up.sql — 手写迁移（**非生成物**）。
--
-- usage_logs 加两列，承载 Anthropic 缓存写入 1h 分价的**落库事实**
-- （spec 2026-12-01-cache-ttl-billing）：
--   - cache_creation_1h_tokens：本行 1h TTL 的缓存写 token。它是扁平
--     cache_creation_input_tokens 的**子集**，恒 ≤ cache_creation_tokens；
--     NOT NULL DEFAULT 0（历史行/无 1h 用量 = 0）。
--   - price_cache_creation_1h_millis：价表解析出的 1h 单价快照（毫分/1M tokens，
--     **未打折**）；NULL = 本行无 1h 用量 或 价表未发布 1h 价（成本已回退 5m 价）。
--
-- 为什么手写、为什么不重生成 0001：usage_logs 是 0001 里的**分区父表**，它的列
-- 事实源是冻结的 usageLogColumnDefs（0001 的生成器输入）；改 defs 会重写已提交的
-- 0001 ⇒ 账本 checksum 漂移 ⇒ 已发布库启动门 NotReady。0003 先例（err_logs 的
-- attempt_ordinal）就是这条路线：分区父表加列唯一合法通道 = NNNN 迁移 +
-- bootstrap-only 幂等 ALTER（partition.go），列**不进**
-- repository.PostBaselineColumns()（那是 baseline 表加列的裁列机制）。
--
-- 为什么与 0014 拆成两条：见 0014 文件头（两种互锁不能混在一条迁移里）。
--
-- 分区父表 ALTER 由 PG 自动传播到既有/未来分区（PG11+），无逐分区操作。
-- 纯 expand：旧二进制不读新列（回退无需 down）；回滚走 CLI 的 -allow-destructive。
--
-- 约定（gen 的 addColumnRE）：ADD COLUMN 必须**单行**写。
--
-- ⚠ 已应用迁移不可变；本文件一经合并即冻结（checksum 漂移会让二进制 NotReady）。
SET search_path = public;

ALTER TABLE public.usage_logs ADD COLUMN cache_creation_1h_tokens bigint NOT NULL DEFAULT 0;
ALTER TABLE public.usage_logs ADD COLUMN price_cache_creation_1h_millis bigint NULL;
