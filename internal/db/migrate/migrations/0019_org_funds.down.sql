-- 0019_org_funds.down.sql — 回滚 0019（逆序）。
-- ROLLBACK DROPS: 组织资金面（org_balance_logs / org_wallets 两表、成员四列、
-- 组织车道部分索引）。丢的是组织余额/应收/流水与成员开关额度——**资金事实**，
-- 不是可重建的派生数据。
--
-- ⚠ **VALIDATE 没有逆操作**：`VALIDATE CONSTRAINT usage_logs_payer_check` 不可回滚
-- （PG 没有 un-validate；要回到 NOT VALID 只能 DROP CONSTRAINT + 按 0018 文本重建，
-- 而那不是「回滚 0019」而是重写 0018 的历史）。因此本 down **故意不碰**该约束的
-- 校验状态：回滚后 usage_logs_payer_check 仍是 convalidated=true。这在本方向上是
-- 安全的——校验只可能因为行非法而失败，而 0018 之后的两列恒满足判据；旧二进制
-- （RequiredVersion≤18）不读 convalidated，行为零差异。
--
-- 前置（spec §14 回滚前置）：所有组织 `status='disabled'` 且
-- `SELECT count(*) FROM usage_logs WHERE NOT billed AND payer_kind='org'` = 0
-- ——否则回滚后组织付款行既无车道接手、也没有钱包可扣。
--
-- 只允许在「旧版本 pod 已全部退出」后执行：新二进制 RequiredVersion=19，down 之后
-- 它会按启动门判 ModeReadonly（缺表/缺列）。
SET search_path = public;

-- 索引 → 成员四列 → 两表（逆序；IF EXISTS 幂等）。
DROP INDEX IF EXISTS public.usagelog_org_unbilled_id;
ALTER TABLE public.org_members DROP COLUMN IF EXISTS spend_used_millis;
ALTER TABLE public.org_members DROP COLUMN IF EXISTS spend_limit_millis;
ALTER TABLE public.org_members DROP COLUMN IF EXISTS fallback_personal;
ALTER TABLE public.org_members DROP COLUMN IF EXISTS use_org_balance;
DROP TABLE IF EXISTS public.org_balance_logs;
DROP TABLE IF EXISTS public.org_wallets;
