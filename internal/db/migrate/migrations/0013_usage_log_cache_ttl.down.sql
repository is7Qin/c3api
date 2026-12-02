-- 0013_usage_log_cache_ttl.down.sql — 回滚 0013。
-- ROLLBACK DROPS: usage_logs 全部 1h 缓存写明细与 1h 单价快照（父表 DROP COLUMN 自动
-- 传播到全部分区）；expand 语义，回滚后旧二进制仍可服务。
-- 只允许在「旧版本 pod 已全部退出」后执行（见 CHANGELOG 的 down 前置条件）。
SET search_path = public;

ALTER TABLE public.usage_logs DROP COLUMN IF EXISTS price_cache_creation_1h_millis;
ALTER TABLE public.usage_logs DROP COLUMN IF EXISTS cache_creation_1h_tokens;
