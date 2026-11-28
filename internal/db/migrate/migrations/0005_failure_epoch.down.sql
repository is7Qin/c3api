-- 0005_failure_epoch.down.sql — 回滚 0005。
-- ROLLBACK DROPS: accounts.failure_epoch 的全部判决代际。丢列即围栏失效（旧事件
-- 不再有 E 可比对），只允许在「新版本 pod 已全部退出」后执行。
SET search_path = public;

ALTER TABLE public.accounts DROP COLUMN IF EXISTS failure_epoch;
