-- 0010_probe_rule_threshold.down.sql — 回滚 0010（纯 expand 的逆序拆除）。
-- ROLLBACK DROPS: `probe_rules.degraded_threshold` 与其双向 CHECK。
--
-- 先约束后列（顺序无关紧要，但读下来是一份「逆操作清单」）。down 只还原**形状**：
-- 阈值列与其双向 CHECK 一起消失，判定退化为「无阈值列」——那个口径的列已不存在，
-- 代码侧也不再有任何包级阈值常量可回落（阈值只存在于规则行上）。列里的值（包括
-- 0010 ② 那次把非 answer 行回填成的 0）随列一起丢弃，数据面**无可还原**：这是本迁移
-- 唯一的可逆性缺口，属纯 expand 迁移的正常代价。
--
-- 本迁移没有新增索引，`runner.go` 对缺 down 的迁移直接报错，因此这个文件是
-- `TestBaselineRoundTrip` 逐版本回滚的前提。
SET search_path = public;

ALTER TABLE public.probe_rules DROP CONSTRAINT IF EXISTS probe_rules_degraded_threshold_chk;
ALTER TABLE public.probe_rules DROP COLUMN IF EXISTS degraded_threshold;
