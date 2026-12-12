-- 0018_usage_log_payer.down.sql — 回滚 0018。
-- ROLLBACK DROPS: usage_logs 的付款主体归属（payer_kind / payer_id 两列，及其
-- usage_logs_payer_check 约束——约束随列自动消失）。丢的是「这一行由谁付款」的
-- 出生快照；expand 语义，P2 阶段两列恒 NULL（组织付款尚不存在），所以回滚不丢任何
-- 已发生的付款归属。
-- 只允许在「旧版本 pod 已全部退出」后执行：新二进制 RequiredVersion=18，down 之后
-- 它会按启动门判 ModeReadonly；否则 head<18 即 **ent 读面 42703**——ent 的 UsageLog
-- SELECT 展开全部 schema 列（QueryUsages/计数/任何 ent 查询）。写面不是判据：
-- SetNillable(nil) 是 no-op ⇒ P2 的 INSERT **不含**这两列，在 head=17 上仍成功。
SET search_path = public;

-- 逆序拆列（约束随最后一列 DROP 自动消失；IF EXISTS 幂等）。
ALTER TABLE public.usage_logs DROP COLUMN IF EXISTS payer_id;
ALTER TABLE public.usage_logs DROP COLUMN IF EXISTS payer_kind;
