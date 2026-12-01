-- 0010_probe_rule_threshold.up.sql — 手写迁移（**非生成物**，probe 面是 raw SQL 面）。
--
-- 把「连续答错几次算降智」从**代码常量**改成**规则级输入**（spec probe-facts-only
-- §4.1/§4.2）。判据随之变成 `kind='answer' AND consecutive_answer_failures >=
-- rule.degraded_threshold`——阈值成了每行规则自己的属性，同一账号在两条 answer 规则
-- 下可以得到两个不同的降智结论。
--
-- **纯 expand**：只加一列 + 一次回填 + 一条 CHECK，不删列、不改类型、不建索引。
--
-- 为什么**不建索引**（评审 I5）：降智查询 `s.consecutive_answer_failures >=
-- r.degraded_threshold` 的右值是 join 派生值，`(rule_id, consecutive_answer_failures)`
-- 这类索引对两条降智查询都不会被选中，只会给**每次探测写**加一份写放大。空库重建
-- 的成本由既有 PK `(rule_id, account_id)` 与 `probe_rule_state_account` 覆盖。
--
-- 为什么不登记进 `postBaselineUpFiles`（评审 M2）：那是 baseline 表「加列」的机制
-- （gen 的 MigrateHookForBaseline 据此从 0001 生成物裁列），probe_rules **不是**
-- baseline 表，登记进去会让 `probe_rules.degraded_threshold` 混进
-- `repository.PostBaselineColumns()` 的裁列语义。
--
-- 约定（migrations/AGENTS.md）：`ADD COLUMN` 必须**单行**写——gen 的
-- `request_patch_test.go` 用 `addColumnRE` 逐行匹配既有迁移，拆成多行会漏检。
--
-- ⚠ 已应用迁移不可变；本文件一经合并即冻结（checksum 漂移会让二进制 NotReady）。
SET search_path = public;

-- ① 阈值列。DEFAULT 3 让存量行天然合法（`kind='answer'` 的历史默认口径就是 3）。
ALTER TABLE public.probe_rules ADD COLUMN degraded_threshold integer NOT NULL DEFAULT 3;

-- ② 回填：非 answer 规则的阈值必须是 0。
--
-- **这一步不是可选清理**（评审 C4）：① 的 DEFAULT 把**全部**存量行填成 3，包括
-- `kind='latency'`/`kind='reachability'` 的行；而 ③ 的双向 CHECK 要求
-- `kind<>'answer' ⇒ degraded_threshold = 0`。没有这条 UPDATE，任何一棵有非 answer
-- 规则的库都会在 ③ 上吃 23514，整条 0010 回滚——升级直接失败。
--
-- 语义上也只有 0 是对的：降智只由 kind=answer 驱动（见 domain.Observe），给一条
-- 可达性规则留一个 3 是「看起来能配、实际永不生效」的假旋钮。
UPDATE public.probe_rules SET degraded_threshold = 0 WHERE kind <> 'answer';

-- ③ 双向 CHECK（与迁移 0008 的 kind×latency_budget 同款等价式）：
--     kind = 'answer'   ⇒ 1..100（0 会让每次探测都判降智，是纯配置陷阱）
--     kind <> 'answer'  ⇒ 必须 0（不是「忽略」——一个非 0 值会让读面以为它有意义）
-- 上下界与 domain.ProbeDefaultDegradedThreshold / ProbeMaxDegradedThreshold 同值；
-- DB 是兜底，Go 写面校验（service.validateProbeRuleFields）是 400 的权威。
ALTER TABLE public.probe_rules ADD CONSTRAINT probe_rules_degraded_threshold_chk CHECK ((kind = 'answer' AND degraded_threshold BETWEEN 1 AND 100) OR (kind <> 'answer' AND degraded_threshold = 0));
