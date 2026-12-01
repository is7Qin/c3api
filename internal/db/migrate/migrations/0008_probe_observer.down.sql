-- 0008_probe_observer.down.sql — 回滚 0008（纯 expand 的逆序拆除）。
-- ROLLBACK DROPS: 全部账号级条件投影（account_conditions）、probe_rule_state 的
-- 七个观测事实列（availability/assertion/latency/status_code/error_class/
-- preview_truncated/probed_at）与 probe_rules 的三维选择器与语义参数
-- （targets/format/kind/latency_budget_ms）。
-- 丢这些列不影响正确性（下一次探测重新写事实列，规则回落到 group_id 语义），
-- 丢 account_conditions 的代价是投影清空、下一轮刷新重建——只允许在「新版本 pod
-- 已全部退出」后执行（旧二进制不认识这些列/表，但也不读它们：静默降级比半拆更糟）。
--
-- 顺序与 up 严格相反，且**只删本迁移建的东西**：
--   - 不碰 probe_rule_state_degraded 索引与既有 FK/CHECK；
--   - 不碰 probe_rules.group_id（它属 0007，本迁移只停止读写它）。
-- down 跑完 catalog 必须**逐字节**回到 0007 冻结快照（runner_pg_test 的锚点）。
SET search_path = public;

-- ⑤ 账号级条件投影（先删索引再删表：索引随表消失，显式 DROP 让 down 在任何 PG
-- 版本下都是同一条路径，也让「down 漏了索引」不会静默留在 shared catalog 里）。
DROP INDEX IF EXISTS public.account_conditions_type_status;
DROP TABLE IF EXISTS public.account_conditions;

-- ④ probe_rule_state：先拆约束再删列（顺序无关紧要，但保持与 up 相反，读起来是
-- 一份「逆操作清单」）。
ALTER TABLE public.probe_rule_state
  DROP CONSTRAINT IF EXISTS probe_rule_state_latency_non_negative,
  DROP CONSTRAINT IF EXISTS probe_rule_state_assertion_chk,
  DROP CONSTRAINT IF EXISTS probe_rule_state_availability_chk,
  DROP COLUMN IF EXISTS probed_at,
  DROP COLUMN IF EXISTS preview_truncated,
  DROP COLUMN IF EXISTS error_class,
  DROP COLUMN IF EXISTS status_code,
  DROP COLUMN IF EXISTS latency_ms,
  DROP COLUMN IF EXISTS assertion_status,
  DROP COLUMN IF EXISTS availability_status;

-- ③②① probe_rules：约束 → 列。回填的数据随 targets 列一起消失（幂等回填，无需反向
-- 回写 group_id——它从未被本迁移改过）。
ALTER TABLE public.probe_rules
  DROP CONSTRAINT IF EXISTS probe_rules_latency_budget_chk,
  DROP CONSTRAINT IF EXISTS probe_rules_kind_chk,
  DROP CONSTRAINT IF EXISTS probe_rules_format_chk,
  DROP CONSTRAINT IF EXISTS probe_rules_targets_shape_chk,
  DROP COLUMN IF EXISTS latency_budget_ms,
  DROP COLUMN IF EXISTS kind,
  DROP COLUMN IF EXISTS format,
  DROP COLUMN IF EXISTS targets;
