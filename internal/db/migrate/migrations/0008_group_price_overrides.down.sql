-- 0008_group_price_overrides.down.sql — 回滚 0008。
-- ROLLBACK DROPS: 全部分组价格覆盖配置（group_price_overrides 与其有序规则
-- group_price_override_rules：每组的模型级价格补丁、条件、mult_bp 与 8 个 set_*
-- 分量）。丢配置后各分组回落到全局价表（price_entries/price_variants）计价，
-- 不会留下半张配置。
-- 前置条件：**新版本 pod 已全部退出**后执行。新二进制 RequiredVersion=8，down 之后
-- 它会把库判成 ModeReadonly（启动门），不会带着旧 schema 服务；否则价格装载会读
-- 已不存在的表（42P01）⇒ 快照 nil ⇒ 所有需计价模型 402。
SET search_path = public;

-- 先删子表：它有指向父表的外键；反过来删会先丢父表再被规则表的外键挡住（或级联
-- 掉子表，取决于约束方向——显式顺序让 down 在任何 PG 版本下都是同一条路径）。
DROP TABLE IF EXISTS public.group_price_override_rules;
DROP TABLE IF EXISTS public.group_price_overrides;
