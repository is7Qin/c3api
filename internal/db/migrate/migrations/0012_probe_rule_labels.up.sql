-- 0012_probe_rule_labels.up.sql — 手写迁移（**非生成物**，probe 面是 raw SQL 面）。
--
-- 把「label」从**代码常量**改成**规则声明的数据**（spec probe-labels-picker §4.1/§4.2）：
-- 一条规则用 `labels` 声明它要在账号级条件投影上打哪些标签、以及每个标签的判据。
-- `probe.quality=degraded` 因此只是**种子之一**（本迁移的回填），不再是唯一可能值：
-- 加一个 label 不需要改 Go 代码。
--
-- **纯 expand**：只加一列 + 一条 shape CHECK + 一次幂等回填，不删列、不改类型、不建索引。
--
-- ⚠ DB 只兜 `jsonb_typeof = 'object'`（spec §11 U1）：label 的**键是动态的**，逐键形状
-- （key/value 的字符集、`when` 的词表、阈值 ≥1、≤8 条）用静态 CHECK 表达不出来，写
-- `jsonb_path_exists` 之类的聪明 SQL 只会得到一条难审计、易误禁的约束。因此**全部形状与
-- 语义校验唯一在 `domain.ParseLabels`（fail-closed）+ service 400**，DB 只保证「它是个
-- object」——先例是 `template_exts.request_patch`（DB 只放物理列，形状在 domain）。
--
-- 为什么不登记进 `postBaselineUpFiles`（先例 0010/0011）：那是 baseline 表「加列」的
-- 机制（gen 的 MigrateHookForBaseline 据此从 0001 生成物裁列），probe_rules 不是
-- baseline 表。
--
-- 约定（migrations/AGENTS.md）：`ADD COLUMN` 必须**单行**写——gen 的
-- `request_patch_test.go` 用 `addColumnRE` 逐行匹配既有迁移，拆成多行会漏检。
--
-- ⚠ 已应用迁移不可变；本文件一经合并即冻结（checksum 漂移会让二进制 NotReady）。
SET search_path = public;

-- ① 形状列。DEFAULT '{}' 让存量行天然合法（空对象 = 该规则不声明任何 label，是合法状态）。
ALTER TABLE public.probe_rules ADD COLUMN labels jsonb NOT NULL DEFAULT '{}'::jsonb;

-- ② shape 兜底：只保证「是个对象」。`jsonb_each` 的两个行源（states 过滤 / conditions
-- 投影）都以 object 为前提；非 object 会让它们整页 500 而不是给出「脏值」这个可报告的状态。
ALTER TABLE public.probe_rules ADD CONSTRAINT probe_rules_labels_shape_chk CHECK (jsonb_typeof(labels) = 'object');

-- ③ 回填：把上一单的 `degraded_threshold` 就地翻译成种子 label。
--
-- 幂等键是 `labels = '{}'::jsonb`（沿用 0008 的 `targets` 回填形状）：重跑本迁移不会
-- 覆盖用户已经写过的 labels。
--
-- `degraded_threshold > 0` 恰好等价于 `kind = 'answer'`（0010 的双向 CHECK），所以非
-- answer 行保持 `{}` —— 这正是「假旋钮」在数据面的终态：它不再有列，也不再有隐含阈值。
--
-- 阈值**原样**搬进 `when.min_consecutive_answer_failures`（1..100，由 0010 的 CHECK
-- 保证在 label 契约的合法域内）：0013 的 down 会把它反向钳回 1..100。
UPDATE public.probe_rules
   SET labels = jsonb_build_object('probe.quality',
              jsonb_build_object('value', 'degraded',
                                 'when', jsonb_build_object('min_consecutive_answer_failures', degraded_threshold)))
 WHERE degraded_threshold > 0 AND labels = '{}'::jsonb;
