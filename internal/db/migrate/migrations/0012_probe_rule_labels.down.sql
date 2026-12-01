-- 0012_probe_rule_labels.down.sql — 回滚 0012（纯 expand 的逆序拆除）。
-- ROLLBACK DROPS: `probe_rules.labels` 与它的 shape CHECK。
--
-- 数据面**无可还原**：labels 是本迁移之后才存在的配置面，回滚把它连同用户写过的值一起
-- 丢弃（0010 的 `degraded_threshold` 同款缺口——纯 expand 迁移的正常代价）。若 0013 已经
-- 执行过（阈值列已删），回滚顺序必须先 down 0013 再 down 0012，由 runner 的单步语义保证。
--
-- 先约束后列（顺序无关紧要，但读下来是一份「逆操作清单」）。
--
-- 本迁移没有新增索引，`runner.go` 对缺 down 的迁移直接报错，因此这个文件是
-- `TestBaselineRoundTrip` 逐版本回滚的前提。
SET search_path = public;

ALTER TABLE public.probe_rules DROP CONSTRAINT IF EXISTS probe_rules_labels_shape_chk;
ALTER TABLE public.probe_rules DROP COLUMN IF EXISTS labels;
