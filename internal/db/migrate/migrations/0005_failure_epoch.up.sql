-- 0005_failure_epoch.up.sql — 手写迁移（**非生成物**）。
--
-- 为什么手写、为什么不重生成 0001：accounts.failure_epoch 是失效判决的新鲜度围栏
-- （spec 2026-11-28-failure-epoch-fence §4.1）。0001_baseline 一旦发布即不可变
-- （checksum 漂移 ⇒ 启动门 NotReady），所以 ent schema 新增的列**不重生成 0001**，
-- 而是登记到 repository.PostBaselineColumns()（baseline 生成器据此裁列），物理列
-- 由本迁移 ADD COLUMN 建立。
--
-- 为什么 NOT NULL DEFAULT 1 而不是可空：E 是"判决环境第几代"，0 不是合法值——
-- 事件侧 0 表示"来源未知"（fail-closed 拒绝），库里的 0 会让 guard 恒假。默认 1 同时
-- 定义"旧行的语义 = 带外代际"（本列引入之前的判决），不得解读为"从未有过判决"。
-- PG 11+ 的 ADD COLUMN 带常量默认是元数据操作，不重写表。
--
-- 为什么是 expand：只加带默认的非空列，旧二进制不读新列（回退无需 down）；回滚走
-- CLI 的 -allow-destructive（DROP COLUMN 是破坏性动作）。
SET search_path = public;

ALTER TABLE public.accounts ADD COLUMN failure_epoch bigint NOT NULL DEFAULT 1;
