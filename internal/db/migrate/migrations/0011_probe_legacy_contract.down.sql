-- 0011_probe_legacy_contract.down.sql — 回滚 0011（重建被删的三列与旧索引）。
-- ROLLBACK RESTORES: `probe_rule_state.outcome` / `.reason`、`probe_rules.group_id`
-- 与部分索引 `probe_rule_state_degraded` 的**形状**。
--
-- ⚠ 两条硬约定（评审 I4，必须写在这里而不是别处）：
--
--  1. **down 不还原数据**。`group_id` 的历史值（0008 回填进 targets.groups 之后
--     已经没有任何地方能推回来）、`outcome`/`reason` 的镜像值都已丢弃：重建的列
--     在存量行上取下面的 DEFAULT（'fail' / '' / NULL）。数据面的正确性由「写面
--     不再写这两列」保证——回滚后的二进制是**旧二进制**，它自己会重写它们。
--  2. **down 不恢复列位置（attnum）**。PG 的 `ADD COLUMN` 只能追加，而
--     `catalog.go` 的指纹**刻意含 attnum**（`catalog.go` 的 Static 与
--     `testdata/0009.catalog.txt`：group_id=4、outcome=5、reason=6）⇒ 回滚后这三行
--     必然换成新 attnum。**任何 down 的形状比对都必须归一化后再比**：剥掉
--     `|attnum=\d+` 后按**行集合**（`catalog.Missing` 双向为空）比较，不得直接比
--     `Static` 字符串（行序由含 attnum 的整行文本决定），更不得声称「逐字节相等」。
--     见 `TestProbeContractDownRestoresShape` 与 `runner_pg_test.go` 的 down 链。
--
-- 顺序与 up 严格相反（列 → FK/CHECK → 索引），且只重建本迁移删掉的东西：
-- `probe_rule_state` 的其余列、`probe_rules.degraded_threshold`（0010）都不动。
SET search_path = public;

-- ③ probe_rules.group_id：列定义与 0007 逐字一致（bigint NULL + ON DELETE SET NULL）。
ALTER TABLE public.probe_rules ADD COLUMN group_id bigint NULL;
ALTER TABLE public.probe_rules ADD CONSTRAINT probe_rules_group_fk
  FOREIGN KEY (group_id) REFERENCES public."groups" (id) ON DELETE SET NULL;

-- ② probe_rule_state.outcome / .reason：还原 0007 的指纹（outcome 无 default、
-- reason 有 DEFAULT ''）。outcome 必须两步走——`ADD COLUMN … NOT NULL` 需要 DEFAULT
-- 才能在有存量行的表上成功，但倒不对「无 default」这个指纹，所以加完立刻 DROP DEFAULT。
ALTER TABLE public.probe_rule_state ADD COLUMN outcome character varying(16) NOT NULL DEFAULT 'fail';
ALTER TABLE public.probe_rule_state ALTER COLUMN outcome DROP DEFAULT;
ALTER TABLE public.probe_rule_state ADD COLUMN reason character varying(64) NOT NULL DEFAULT '';
ALTER TABLE public.probe_rule_state ADD CONSTRAINT probe_rule_state_outcome_chk
  CHECK (outcome IN ('pass', 'fail'));

-- ① 旧的部分索引（谓词里的字面量 3 随阈值下沉而失去意义；这里只还原形状）。
CREATE INDEX probe_rule_state_degraded ON public.probe_rule_state (rule_id)
	WHERE outcome = 'fail' AND consecutive_answer_failures >= 3;
