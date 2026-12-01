-- 0010_probe_rule_threshold.down.sql — 回滚 0010（纯 expand 的逆序拆除）。
-- ROLLBACK DROPS: `probe_rules.degraded_threshold` 与其双向 CHECK。
--
-- 先约束后列（顺序无关紧要，但读下来是一份「逆操作清单」）。down 只还原**形状**：
-- 阈值列里的值（含 ② 那次回填的 0）随列一起丢弃，回滚后降智阈值回到代码常量 3
-- 的口径——这是本迁移唯一的可逆性缺口，属纯 expand 迁移的正常代价。
--
-- 本迁移没有新增索引，`runner.go` 对缺 down 的迁移直接报错，因此这个文件是
-- `TestBaselineRoundTrip` 逐版本回滚的前提。
SET search_path = public;

ALTER TABLE public.probe_rules DROP CONSTRAINT IF EXISTS probe_rules_degraded_threshold_chk;
ALTER TABLE public.probe_rules DROP COLUMN IF EXISTS degraded_threshold;
