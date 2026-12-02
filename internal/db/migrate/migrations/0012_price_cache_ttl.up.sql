-- 0012_price_cache_ttl.up.sql — 手写迁移（**非生成物**）。
--
-- price_entries.cache_write_1h_per_m 是 Anthropic Messages 缓存写入按 TTL 分价
-- 的 1h 单价列（spec 2026-12-01-cache-ttl-billing）：5m 写入 = 基础输入价 ×1.25、
-- 1h 写入 = ×2，上游 usage.cache_creation 的 ephemeral_1h_input_tokens 必须按
-- 1h 价计费，不能沿用 cache_write_per_m。
--
-- 为什么手写、为什么不重生成 0001：price_entries 是 ent baseline 表。0001_baseline
-- 一旦发布即不可变（checksum 漂移 ⇒ 启动门 NotReady），所以 ent schema 新增的列
-- **不重生成 0001**，而是登记到 repository.PostBaselineColumns()（baseline 生成器
-- 据此裁列），物理列由本迁移 ADD COLUMN 建立。
--
-- 为什么与 0013 拆成两条：price_entries 是 baseline 表（列必须登记进
-- PostBaselineColumns 的裁列语义），而 0013 的 usage_logs 是 0001 里的分区父表
-- （列**不**进裁列语义，0003 先例）。合成一条会同时踩两种互锁
-- （gen/request_patch_test.go 的 postBaselineUpFiles 会让 usage_logs 两列误入裁列清单）。
--
-- 为什么是 expand：只加可空列，旧二进制不读新列（回退无需 down）；回滚走 CLI 的
-- -allow-destructive（DROP COLUMN 是破坏性动作）。
--
-- 单位与 cache_write_per_m 同口径：毫分/1M tokens（LiteLLM USD/token × 1e11）。
-- NULL = 价表未发布 1h 价（成本按 5m 价回退）；0 = 手工价显式免费（不触发回退）。
--
-- 约定（gen 的 addColumnRE）：ADD COLUMN 必须**单行**写。
--
-- ⚠ 已应用迁移不可变；本文件一经合并即冻结（checksum 漂移会让二进制 NotReady）。
SET search_path = public;

ALTER TABLE public.price_entries ADD COLUMN cache_write_1h_per_m bigint NULL;
