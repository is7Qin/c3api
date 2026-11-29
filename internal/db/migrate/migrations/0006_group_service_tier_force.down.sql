-- 0006_group_service_tier_force.down.sql — 回滚 0006。
-- ROLLBACK DROPS: groups.service_tier_force 的全部强制档位配置。丢列即强制覆盖
-- 失效（所有组回落到客户端/全局 policy 档位），只允许在「新版本 pod 已全部退出」
-- 后执行。
SET search_path = public;

ALTER TABLE public.groups DROP COLUMN IF EXISTS service_tier_force;
