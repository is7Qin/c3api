-- 0022_wallet_active_grant_index.down.sql — 回滚 0022（逆序；只 DROP 本迁移建的索引）。
-- ROLLBACK DROPS: tempbalance_active_grant 部分索引（temp_balances 的未过期正额
-- 覆盖索引）——只丢查询计划结构，**零事实丢失**（不改表、不改 FK、不删数据）。
--
-- 前置（runbook）：无强制前置。回滚后钱包快照装载与 FEFO 车道退化为走 0001 的
-- `(user_id, expires_at)` 索引回表过滤 `amount` / `expires_at`——功能不变，只是慢。
-- 大库上更快的替代是先建 / 后删都走带外在线（见 up 文件头的 runbook）。
SET search_path = public;

DROP INDEX IF EXISTS public.tempbalance_active_grant;
