// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// group_entitlement_sql.go 组资格（spec group-entitlement）的包内 SQL 唯一文本。
//
// 组资格判据 = 三段（可见性 / 直接授予 / 组织授予；将来 + 订阅授予）在**装载
// 期**折叠成一个 bool（`domain.KeyMeta.GroupEntitled`；请求期只读那个 bool，
// 零 DB）。本文件放折叠依赖的两条批量查询、单用户读面的共用谓词，以及发布
// 前置的只读审计 SQL：
//
//   - orgGrantActivePredicate：组织授予的活性谓词（成员 active + 组织 active
//     + 组未软删）。单用户读面 `listOrgGrantsForUserSQL` 与全量折叠
//     `loadOrgGrantPairsSQL` 共用这一份文本——改谓词只改这里，两形态同时
//     生效。单一来源由 `TestOrgGrantPredicateSingleSource` 钉住（本包非测试
//     源码里含谓词片段的字面量必须恰好一条且等于本 const；改回字面量必红）。
//   - loadDirectGrantPairsSQL：直接授予全量 `(user_id, group_id)`（每次
//     LoadKeys 恰一次查询，不在 key 分块循环内——不是 N+1）。
//   - loadOrgGrantPairsSQL：组织授予全量折叠（active 成员 × 其组织的分组授予
//     展开成 `(user_id, group_id)` 行集；行数 ∝ active 成员 × 组织授予数）。
//   - privateGroupUngrantedAuditSQL：**只读**发布前置审计——列出「绑定到非
//     public 组、且既无直接授予也无 active 组织授予」的 active key（升级即
//     403 的存量面）。无参数、只输出 key/user/group id 与名称，**不回填**；
//     结果非空 ⇒ 三种补救：补 group_assignments（直接授予）/ 把组改 public /
//     补组织授予（org_group_assignments）。这是仓库里该 SQL 的**唯一文本**
//     ——产品文档只指路到本 const 的名字，不抄 SQL。
//
// 将来订阅授予分支：新增一条 `(user_id, group_id)` 批量查询在本文件，且
// `KeyRepo.LoadKeys` 与 `service.groupEntitled` 同位置各加一段判定（两处都
// 有注释留位）。

// orgGrantActivePredicate 组织授予的活性谓词（成员 active + 组织 active + 组
// 未软删）。单用户读面与全量折叠共用（单一来源）。
const orgGrantActivePredicate = "m.status = 'active' AND o.status = 'active' AND g.deleted_at IS NULL"

// listOrgGrantsForUserSQL 单用户组织授予读面（语义 A 的唯一判据来源；见
// OrgRepo.ListOrgGrantsForUser）——与全量折叠共用 orgGrantActivePredicate。
const listOrgGrantsForUserSQL = `SELECT a.group_id, a.price_multiplier
 FROM public.org_members m
 JOIN public.organizations o ON o.id = m.org_id
 JOIN public.org_group_assignments a ON a.org_id = m.org_id
 JOIN public."groups" g ON g.id = a.group_id
 WHERE m.user_id = $1 AND ` + orgGrantActivePredicate + `
 ORDER BY a.group_id`

// loadDirectGrantPairsSQL 直接授予全量 (user_id, group_id)。
const loadDirectGrantPairsSQL = `SELECT user_id, group_id FROM public.group_assignments`

// loadOrgGrantPairsSQL 组织授予全量折叠：active 成员 × 其组织的分组授予。
const loadOrgGrantPairsSQL = `SELECT m.user_id, a.group_id
 FROM public.org_members m
 JOIN public.organizations o ON o.id = m.org_id
 JOIN public.org_group_assignments a ON a.org_id = m.org_id
 JOIN public."groups" g ON g.id = a.group_id
 WHERE ` + orgGrantActivePredicate

// privateGroupUngrantedAuditSQL 发布前置只读审计（六谓词 + 五输出列）：
//   - key 侧：`k.deleted_at IS NULL`、`k.status = 'active'`（软删/停用 key 不列）；
//   - 组侧：`g.deleted_at IS NULL`、`g.visibility <> 'public'`（public 组不需授予）；
//   - 直接授予：`NOT EXISTS group_assignments (user_id, group_id)`；
//   - 组织授予：`NOT EXISTS` active 成员 + active 组织的 `org_group_assignments`
//     （disabled 组织 / 非 active 成员都不算授予——与 LoadKeys 折叠同判据）。
//
// 输出列：k.id, k.user_id, k.group_id, g.name, k.name；排序 `user_id, id`。
// 无参数、只读（`WITH` 都不需要）——发布前手工执行（psql 也行），不进任何
// 生产请求路径。
const privateGroupUngrantedAuditSQL = `SELECT k.id, k.user_id, k.group_id, g.name, k.name
 FROM public."keys" k
 JOIN public."groups" g ON g.id = k.group_id
 WHERE k.deleted_at IS NULL
   AND k.status = 'active'
   AND g.deleted_at IS NULL
   AND g.visibility <> 'public'
   AND NOT EXISTS (
     SELECT 1 FROM public.group_assignments a
     WHERE a.user_id = k.user_id AND a.group_id = k.group_id)
   AND NOT EXISTS (
     SELECT 1 FROM public.org_members m
     JOIN public.organizations o ON o.id = m.org_id AND o.status = 'active'
     JOIN public.org_group_assignments oa ON oa.org_id = m.org_id
     WHERE m.user_id = k.user_id AND m.status = 'active' AND oa.group_id = k.group_id)
 ORDER BY k.user_id, k.id`
