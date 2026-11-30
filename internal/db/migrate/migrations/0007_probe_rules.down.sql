-- 0006_probe_rules.down.sql — 回滚 0006。
-- ROLLBACK DROPS: 全部探测规则（probe_rules）与其账号×规则状态格（probe_rule_state）
-- 的结论、两个连续失败计数与 next_due_at 调度位。
-- 丢状态表不影响正确性（下一次探测重新从「无记录」开始，计数归零），丢规则表则
-- 丢失用户手写的 prompt / expect_regex / interval——只允许在「新版本 pod 已全部
-- 退出」后执行（见 CHANGELOG 的 down 前置条件）。
SET search_path = public;

-- 先删状态表：它有两条外键（→ probe_rules、→ accounts），反过来删会先丢
-- probe_rules 再被状态表的外键挡住（或级联掉状态表，取决于约束方向——显式顺序
-- 让 down 在任何 PG 版本下都是同一条路径）。
DROP TABLE IF EXISTS public.probe_rule_state;
DROP TABLE IF EXISTS public.probe_rules;
