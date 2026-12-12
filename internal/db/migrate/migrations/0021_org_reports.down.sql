-- 0021_org_reports.down.sql — 回滚 0021（逆序；组织报表的派生结构与两个索引）。
-- ROLLBACK DROPS: usage_org_group_hourly 分区父表（组织×分组×UTC 小时卷积桶；
-- DROP 父表连带删掉它当前的全部分区）+ 两张 org 表的普通 (org_id) 索引。
--
-- 数据后果：usage_org_group_hourly 是**派生**数据（由 stats-agg worker 从
-- usage_logs 前向聚合），DROP 不破坏任何权威事实；但 watermark 只前向推进
-- （spec K18 不回填）⇒ 重新 up 后组织分组历史从「重新聚合的那一天」起才有数据。
-- 索引只服务查询计划，DROP 零事实丢失。
--
-- 前置（runbook）：无强制前置（本表不参与资金/结算锁序，无 CHECK/FK 被其它表引用）。
-- 若要保留报表历史，先 `pg_dump -t usage_org_group_hourly` 再回滚（父表 + 各日
-- 分区都在 dump 里）。
SET search_path = public;

-- 逆序：先删表（分区父表 DROP 会连带删掉所有日分区，其 PK/FK 随表消失），再删两个
-- 索引（IF EXISTS 幂等）。
DROP TABLE IF EXISTS public.usage_org_group_hourly;
DROP INDEX IF EXISTS public.org_audit_log_org_id;
DROP INDEX IF EXISTS public.org_balance_logs_org_id;
