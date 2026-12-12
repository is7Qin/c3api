-- 0019_org_invites.down.sql — 回滚 0019（逆序）。
-- ROLLBACK DROPS: 组织邀请（org_invites）与组织审计（org_audit_log）两表。
-- 丢的是邀请生命周期与资金命令审计事实——**审计/合规事实**，不是可重建的派生数据。
-- （索引随表一起删，无需单独 DROP INDEX。）
--
-- 前置（runbook）：先确认没有未接受的邀请需要保留（导出 `org_invites` 再回滚），
-- 且旧版本 pod 已全部退出：新二进制 RequiredVersion=19，down 之后它会按启动门判
-- ModeReadonly（缺表）。`org_audit_log` 是转账/软删/重置的审计唯一载体，down 之后
-- 这些历史解释不了——回滚前应备份。
SET search_path = public;

DROP TABLE IF EXISTS public.org_audit_log;
DROP TABLE IF EXISTS public.org_invites;
