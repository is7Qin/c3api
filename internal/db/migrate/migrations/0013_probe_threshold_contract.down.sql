-- 0013_probe_threshold_contract.down.sql — 回滚 0013（重建被删的阈值列与 0010 的双向 CHECK）。
-- ROLLBACK RESTORES: `probe_rules.degraded_threshold`（integer NOT NULL DEFAULT 3）与
-- CHECK `probe_rules_degraded_threshold_chk` 的**形状**。
--
-- ⚠ 两条硬约定（必须写在这里而不是别处）：
--
--  1. **down 不还原数据的历史值**。阈值列的历史值随 up 的 `DROP COLUMN` 一起丢弃，
--     重建后的值只能从**当前** labels 反推一个近似：非 answer 行 `0`、answer 行有种子
--     label 时取它的 `min_consecutive_answer_failures`、否则回落列 DEFAULT `3`
--     （= 0010 的 answer 口径）。回滚后的二进制是**旧二进制**，它自己会重写这一列。
--  2. **down 不恢复列位置（attnum）**。PG 的 `ADD COLUMN` 只能追加，而 `catalog.go` 的
--     指纹**刻意含 attnum** ⇒ 回滚后这一行必然换成新 attnum。**任何 down 的形状比对都
--     必须归一化后再比**：剥掉 `|attnum=\d+` 后按**行集合**（`catalog.Missing` 双向为空）
--     比较，不得直接比 `Static` 字符串，更不得声称「逐字节相等」。
--     见 `TestProbeContractDownRestoresShape` 与 `runner_pg_test.go` 的 down 链。
--
-- 三件事按「列 → 回填 → 约束」排序，缺一不可：
--   ① `ADD COLUMN … NOT NULL` 在有存量行的表上必须带 DEFAULT 才能成功；
--   ② 回填把非 answer 行置 0、answer 行搬回 label 里的阈值——否则 ③ 的 CHECK 会 23514
--      让整条 down 回滚（0010 的 up 有同款注释：没有回填，任何有非 answer 规则的库都过不去）；
--   ③ CHECK 与 0010 逐字同形（`pg_get_constraintdef` 会把 BETWEEN 渲染成 `>= AND <=`）。
--
-- 回填的两处精度约束（评审 M3/R3，**不得改动**）：
--   - 钳制必须在 **numeric 空间**、`::int` 只在最外层：`GREATEST(1, LEAST(100, x::numeric))::int`。
--     先转 int 再钳制会让一个合法的大阈值（例如 `1e11`，label 契约不设上界）在 down 上
--     直接 `integer out of range` ⇒ 迁移无法回滚。
--   - `jsonb_typeof(...) = 'number'` 必须先判：`CASE` 钉住求值顺序，而 `'abc'::numeric`
--     会抛 22P02（`::int` 的同款陷阱）。`::numeric` 而不是 `::int` 也是为了这个门后面的
--     大数/小数（`1.5` 会被 `LEAST` 钳成 1.5 → `::int` 舍入成 2，仍落在 1..100 域内）。
SET search_path = public;

-- ① 列定义与 0010 逐字一致（integer NOT NULL DEFAULT 3：存量 answer 行的历史口径）。
ALTER TABLE public.probe_rules ADD COLUMN degraded_threshold integer NOT NULL DEFAULT 3;

-- ② 回填：CASE 钉住求值顺序，`::numeric` 避开 22P02，GREATEST/LEAST 钳到 1..100
-- 以免撞 ③ 的 CHECK。`3` 是列 DEFAULT：answer 行没有种子 label 时回落它。
UPDATE public.probe_rules
   SET degraded_threshold = CASE
         WHEN kind <> 'answer' THEN 0
         WHEN jsonb_typeof(labels->'probe.quality'->'when'->'min_consecutive_answer_failures') = 'number'
           THEN (GREATEST(1, LEAST(100,
                  (labels->'probe.quality'->'when'->>'min_consecutive_answer_failures')::numeric)))::int
         ELSE 3
       END;

-- ③ 重建 0010 的双向 CHECK（与 0010 逐字同形）：
--     kind = 'answer'   ⇒ 1..100
--     kind <> 'answer'  ⇒ 必须 0
ALTER TABLE public.probe_rules ADD CONSTRAINT probe_rules_degraded_threshold_chk CHECK ((kind = 'answer' AND degraded_threshold BETWEEN 1 AND 100) OR (kind <> 'answer' AND degraded_threshold = 0));
