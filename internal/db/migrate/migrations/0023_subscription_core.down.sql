-- 0023_subscription_core.down.sql — 回滚 0023（精确逆序）。
-- ROLLBACK DROPS: 订阅制地基——四张新表（subscription_events / subscription_cycles /
-- subscriptions / subscription_plans：套餐目录、订阅、周期行、状态迁移审计）与
-- `orders` 上新增的 4 列（kind/subscription_id/cycle_index/segment）+ 它们的 CHECK/FK
-- + 一条 (kind, status, created_at) 窗口索引。
--
-- 数据后果：订阅**事实**（谁买了什么套餐、哪一期发了多少、状态迁移审计）随之消失，
-- 不是可重建的派生数据。`orders` 上的四列被删 ⇒ 已付款的订阅单退化成普通充值单形状
-- （订单本身与金额仍在，只是不再是「订阅订单」）。
--
-- 前置（runbook）：**新版本 pod 已全部退出**后执行。回滚后 head=22 < 本二进制的
-- `RequiredVersion=23` ⇒ 启动门把库判成 ModeReadonly（不会带着旧 schema 服务），
-- 否则 D2 的订阅读写会 42P01/42703。若订阅仍有生效中的用户，回滚前先导出：
-- `pg_dump -t subscription_plans -t subscriptions -t subscription_cycles
--  -t subscription_events`。
SET search_path = public;

-- 逆序第一段：先拆 orders 上加的东西（索引 → 约束 → 列）。列上的 CHECK 会随列消失，
-- 但显式 DROP CONSTRAINT 让回滚路径不依赖「隐式级联」的 PG 行为（与 0017 down 同一条纪律）。
DROP INDEX IF EXISTS public.orders_kind_status_created_at;
ALTER TABLE public.orders DROP CONSTRAINT IF EXISTS orders_subscription_fk;
ALTER TABLE public.orders DROP CONSTRAINT IF EXISTS orders_segment_check;
ALTER TABLE public.orders DROP CONSTRAINT IF EXISTS orders_cycle_index_check;
ALTER TABLE public.orders DROP CONSTRAINT IF EXISTS orders_kind_check;
ALTER TABLE public.orders DROP COLUMN IF EXISTS segment;
ALTER TABLE public.orders DROP COLUMN IF EXISTS cycle_index;
ALTER TABLE public.orders DROP COLUMN IF EXISTS subscription_id;
ALTER TABLE public.orders DROP COLUMN IF EXISTS kind;

-- 逆序第二段：按依赖倒序 DROP 四张新表（索引/唯一约束/序列随表消失）。
-- events → cycles → subscriptions → plans：前者的外键指向后者，先删子表让回滚路径
-- 在任何 PG 版本下都是同一条（FK 上的 ON DELETE CASCADE 只作用于删**行**，不作用于删表）。
DROP TABLE IF EXISTS public.subscription_events;
DROP TABLE IF EXISTS public.subscription_cycles;
DROP TABLE IF EXISTS public.subscriptions;
DROP TABLE IF EXISTS public.subscription_plans;
