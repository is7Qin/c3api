-- 0017_org_policy.down.sql — 回滚 0017。
-- ROLLBACK DROPS: 全部组织政策配置（organizations / org_members /
-- org_group_assignments：组织身份、成员与角色、组织级分组倍率授予）。丢配置后
-- 倍率回落到「用户覆盖 / 组默认」两层，成员资格消失 ⇒ 组织授予的私有组不再可见
-- （语义 A 的可见性来源就是这三张表）。
-- 前置条件：**新版本 pod 已全部退出**后执行。新二进制 RequiredVersion=17，down
-- 之后它会把库判成 ModeReadonly（启动门），不会带着旧 schema 服务；否则倍率装载
-- 读已不存在的表（42P01）⇒ 政策快照 nil ⇒ 组织专属倍率静默失效。
SET search_path = public;

-- 逆序 DROP：org_group_assignments / org_members 都有指向 organizations 的外键，
-- PG 的 `DROP TABLE` 在父表仍被引用时会拒绝执行（2BP01
-- dependent_objects_still_exist），除非显式 CASCADE；down 不依赖 CASCADE 的隐式
-- 删除，先删子表让回滚路径在任何 PG 版本下都是同一条（注意：FK 上的
-- ON DELETE CASCADE 只作用于删**行**，不作用于删**表**）。
DROP TABLE IF EXISTS public.org_group_assignments;
DROP TABLE IF EXISTS public.org_members;
DROP TABLE IF EXISTS public.organizations;
