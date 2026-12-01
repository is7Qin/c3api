-- 0011_probe_legacy_contract.up.sql — 手写迁移（**非生成物**）；本树**第一个** *_contract 迁移。
--
-- 物理删除 probe 面在 probe-conditions 里保留的 legacy 形状（spec probe-facts-only
-- §4.1 + 用户裁决 U1/U2）：
--
--   - `probe_rule_state.outcome` / `.reason`：0008 之后它们只是「兼容镜像」（由
--     assertion_status 派生、写入期镜像），读面与写面都已改走事实列。留着它们就是
--     一个能与事实列分叉的第二真值源。
--   - `probe_rules.group_id`：0008 之后代码停止读写它（既有值已回填进 targets.groups），
--     列还在就仍然是「哪一份选择器是真的」这个问题的候选答案。
--   - `probe_rule_state_degraded`：部分索引的 WHERE 里写死了阈值字面量 3，而阈值现在
--     是**每行规则**的属性（0010）；索引谓词不可能表达 join 派生阈值，留着它只会
--     给每次探测写加一份写放大（评审 I5）。
--
-- 随列自动消失的对象（PG 语义，**不靠本文件的断言**，由 head 快照与 A2 的
-- information_schema 正向查询钉住）：
--   - 表级 CHECK `probe_rule_state_outcome_chk`（约束依赖 outcome 列）
--   - 外键 `probe_rules_group_fk`（约束依赖 group_id 列）
--   - `probe_rules.group_id` 没有独立索引（0007/0008 全文无 `probe_rules (group_id)`）。
--
-- ⚠ contract 是**不可回退**的 schema 收缩：down 只还原形状，`group_id` 的历史值与
-- `outcome`/`reason` 的镜像值随之丢弃。执行必须由人显式确认（`-allow-contract`），
-- 顺序见 deploy/helm/README.md 与 CHANGELOG：先把旧副本缩到 0 → 跑本迁移 → 起新副本。
-- `migrate.RequiredVersion` 已随之抬到 11（SaveState 不再写 outcome；留在 head=10 的
-- 库上每次探测写都会 23502）。
--
-- ⚠ 已应用迁移不可变；本文件一经合并即冻结（checksum 漂移会让二进制 NotReady）。
SET search_path = public;

-- 先索引后列：索引谓词依赖 outcome 列，列没了它也会被连带删除，但显式 DROP 让
-- down 与 up 是同一份逆操作清单，也给 catalog 一个确定的中间态。
DROP INDEX IF EXISTS public.probe_rule_state_degraded;

-- probe_rule_state 的两个兼容镜像列。
ALTER TABLE public.probe_rule_state DROP COLUMN IF EXISTS outcome;
ALTER TABLE public.probe_rule_state DROP COLUMN IF EXISTS reason;

-- probe_rules 的单组选择器（0008 起已由 targets.groups 承载）。
ALTER TABLE public.probe_rules DROP COLUMN IF EXISTS group_id;
