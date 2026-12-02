-- 0012_price_cache_ttl.down.sql — 回滚 0012。
-- ROLLBACK DROPS: price_entries 全部 1h 缓存写价（LiteLLM 同步行可再拉，手工价会被清空）；
-- 回滚后成本回到「1h 写入按 5m 价计」的旧口径。
-- 只允许在「旧版本 pod 已全部退出」后执行（见 CHANGELOG 的 down 前置条件）。
SET search_path = public;

ALTER TABLE public.price_entries DROP COLUMN IF EXISTS cache_write_1h_per_m;
