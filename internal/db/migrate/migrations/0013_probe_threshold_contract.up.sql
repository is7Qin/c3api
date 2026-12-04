-- 0013_probe_threshold_contract.up.sql — 手写迁移（**非生成物**）；本树第二个 *_contract 迁移。
--
-- 物理删除 probe 面被 label 数据面取代的**规则级阈值列**（spec probe-labels-picker §4.1
-- + 用户裁决 U4：上一单刚合入的 `degraded_threshold` 现在就重做废掉，不保留兼容列）：
--
-- 阈值不再是「列」，而是每条规则 `labels` 里某条 label spec 的 `when` 判据
-- （`min_consecutive_answer_failures`）。留着这一列就是一个能与 labels 分叉的第二真值源：
-- 同一行既有「阈值 3」又有「label 判定 5」，读面无法说明哪个是真的。
--
-- 随列自动消失的对象（PG 语义，**不靠本文件的断言**，由 head 快照与 A2 的
-- information_schema 正向查询钉住）：
--   - 表级 CHECK `probe_rules_degraded_threshold_chk`（约束依赖该列）
--   - 该列没有独立索引（0010 全文无 CREATE INDEX）
--
-- ⚠ contract 是**不可回退**的 schema 收缩：down 只还原形状（重建列 + 从 labels 反推
-- 一个近似值），**不还原数据的历史值、不恢复 attnum**。执行必须由人显式确认
-- （`-allow-contract`），顺序见 deploy/helm/README.md 与 CHANGELOG：先把旧副本缩到 0 →
-- 跑本迁移 → 起新副本。
-- `migrate.RequiredVersion` 已随之抬到 13（`db_contract(13) > binary_contract(11)` 会让
-- 旧二进制**重启后** readonly；`db_head=12 < 13` 会让新二进制 readonly ⇒ contract 是
-- 强制前置）。
--
-- 为什么文件名是 `_contract` 而不是 `legacy`：被删的列是上一单（0010）**新增**的，不是
-- 从 0001 就存在的 legacy 形状。`_contract` 是**阶段判据**（`phaseOf` 按后缀判闸门），
-- 与「它是不是 legacy」无关，这个名字只在说「这是本版本的一次 schema 收缩」。
--
-- ⚠ 已应用迁移不可变；本文件一经合并即冻结（checksum 漂移会让二进制 NotReady）。
SET search_path = public;

ALTER TABLE public.probe_rules DROP CONSTRAINT IF EXISTS probe_rules_degraded_threshold_chk;
ALTER TABLE public.probe_rules DROP COLUMN IF EXISTS degraded_threshold;
