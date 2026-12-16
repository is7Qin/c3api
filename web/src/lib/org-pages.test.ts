// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 组织两页的**源码形状**门禁（spec org-admin-completeness §9 A10 / A11 / A12）。
//
// 本仓没有 jsdom / 渲染测试：页面级判据（工具条接线、编辑窗口用的是共享件、
// owner 管理面的每个写入口都存在）只能读源码断言形状。三条验收的自动化面在这里：
//
//   A10 管理台组织页：搜索防抖 300 / 状态哨兵 / 分页 / 空态分档 / 无 alert /
//       无 `@base-ui` 直 import / 无写死天数（K17 只经 capabilities 派生）。
//   A11 编辑窗口「搜索即添加」：`FilterCombobox` **全仓恰好一份定义**（在
//       components/filter-combobox.tsx），logs 与 organizations 两页都 import 它；
//       成员/分组候选走 `useDebounced(…, ORG_SEARCH_DEBOUNCE_MS)` + `limit:
//       ORG_CANDIDATE_LIMIT`（20）；已选项是 chips。
//   A12 用户台 owner 管理面：改名/成员编辑/清零已用/移除/邀请三动作/转账/流水/审计
//       的调用点都在；转账幂等键走 `nextTransferKeyState` + 成功复位；危险操作有
//       二次确认。
//   A13 用户台 owner 面查询的 404 瞬态重试：`/org*` 的 useQuery 块（7 个主查询 +
//       TransferDialog 成员候选 targetQ）都带 `retry: ownerOrgRetry` 与
//       `retryDelay: OWNER_ORG_RETRY_DELAY`；`meQ`（/me/org 的 404 是空态）与
//       `capsQ`（/stats/capabilities 不是 org 面）不带；`ownerOrgRetry` 全仓恰一份定义。
//
// ⚠ web 的测试不得读 web/ 之外的文件（Dockerfile 的 web stage 只 COPY web/）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync, readdirSync } from 'node:fs'

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')

const ADMIN = read('../pages/organizations.tsx')
const OWNER = read('../pages/user/organization.tsx')
const LOGS = read('../pages/logs.tsx')
const SHARED = read('../components/filter-combobox.tsx')

// src 下全部 .ts/.tsx 源码（判断「全仓恰一份」这类唯一性断言必须有全仓视图）。
// 排除测试文件（本文件自己就含被搜的字符串）与生成物。
function allSources(): { rel: string; src: string }[] {
  const root = new URL('../', import.meta.url)
  const out: { rel: string; src: string }[] = []
  for (const entry of readdirSync(root, { recursive: true, encoding: 'utf8' })) {
    const rel = entry.replaceAll('\\', '/')
    if (!rel.endsWith('.ts') && !rel.endsWith('.tsx')) continue
    if (rel.endsWith('schema.d.ts') || rel.endsWith('.test.ts') || rel.endsWith('.test.tsx')) continue
    out.push({ rel, src: readFileSync(new URL(rel, root), 'utf8') })
  }
  return out
}

// window.alert 的调用形态（`role="alert"` 是无障碍属性，不是弹窗，不该被这条挡下）。
const WINDOW_ALERT = /(?:^|[^\w.])alert\s*\(/

// 剥掉注释后再做「不得出现」类断言：注释里解释「底座是 @base-ui」是合法的，
// 违规的是真 import 一行。
const stripComments = (src: string): string =>
  src.replace(/\/\*[\s\S]*?\*\//g, '').replace(/(^|[^:])\/\/.*$/gm, '$1')

describe('A10 管理台组织页（列表工具栏/状态位/无禁用形态）', () => {
  it('搜索走 useDebounced(300) 服务端搜索 + 状态哨兵 + limit/offset 分页', () => {
    assert.match(ADMIN, /useDebounced\(search, ORG_SEARCH_DEBOUNCE_MS\)/)
    assert.match(ADMIN, /orgListParams\(\{ search: debouncedSearch, status, limit, offset \}\)/)
    // 状态用显式 sentinel（`__all__`）而不是空串/placeholder
    assert.match(ADMIN, /orgStatusToSelect\(/)
    assert.match(ADMIN, /orgStatusFromSelect\(/)
    assert.match(ADMIN, /<Pagination[\s\S]{0,400}pageSizes=\{\[\.\.\.ORG_PAGE_SIZES\]\}/)
    assert.match(ADMIN, /<ListToolbar/)
  })

  it('三种状态位齐全：Skeleton / common.loadFailed / 空态 Card（有筛选走「无匹配」）', () => {
    assert.match(ADMIN, /<Skeleton/)
    assert.match(ADMIN, /t\('common\.loadFailed'/)
    assert.match(ADMIN, /orgListHasFilters\(\{ search, status \}\)/)
    assert.match(ADMIN, /hasFilters \? t\('organizations\.filterEmpty'\) : t\('organizations\.empty'\)/)
  })

  it('创建对话框：trim 校验 + loading 禁用 + 行内错误（不得 alert）', () => {
    assert.match(ADMIN, /const trimmedName = newName\.trim\(\)/)
    assert.match(ADMIN, /disabled=\{createMut\.isPending \|\| trimmedName === ''\}/)
    assert.match(ADMIN, /createMut\.isError && \(/)
    for (const [name, src] of [['organizations.tsx', ADMIN], ['user/organization.tsx', OWNER], ['logs.tsx', LOGS]] as const) {
      assert.ok(!WINDOW_ALERT.test(src), `${name} 出现 window.alert 调用（禁止：错误一律行内/toast）`)
    }
  })

  it('页面不 import @base-ui/react（底座只在 components/ui）', () => {
    for (const [name, src] of [['organizations.tsx', ADMIN], ['user/organization.tsx', OWNER]] as const) {
      assert.ok(!stripComments(src).includes("from '@base-ui/"), `${name} 直接 import 了 base-ui（违反组件层约定）`)
    }
  })

  it('K17：天数一律由 capabilities 派生，页面没有天数字面量', () => {
    for (const [name, src] of [['organizations.tsx', ADMIN], ['user/organization.tsx', OWNER]] as const) {
      // S3.6（org-member-selfservice）：三段 effect 收敛成 lib/stats-window 的 useStatsWindow；
      // 初值统一传 defaultStatsDays(0)（= 30 来自 lib/stats-days，页面里不写天数）。
      assert.match(src, /useStatsWindow\(defaultStatsDays\(0\),/, `${name} 的天数初值必须来自 lib/stats-days（经 useStatsWindow 传入）`)
      assert.match(src, /<StatsDaysSelect/, `${name} 必须用共享天数选择器`)
      // 硬编码档位表（`[1, 7, 30, 90, 180]` 之类）只允许存在于 lib/stats-days.ts
      assert.ok(!/\[\s*1\s*,\s*7\s*,\s*30\b/.test(src), `${name} 出现写死的天数档位表`)
    }
  })
})

describe('A11 编辑窗口：搜索即添加（共享 filter-combobox，全仓恰一份）', () => {
  it('FilterCombobox 全仓恰一份定义，且就在 components/filter-combobox.tsx', () => {
    const defs = allSources().filter(f => f.src.includes('export function FilterCombobox('))
    assert.deepEqual(defs.map(f => f.rel), ['components/filter-combobox.tsx'])
    // 任何文件都不得再写一份本地实现（logs 页的私有版本已抽走）
    const locals = allSources().filter(f => f.rel !== 'components/filter-combobox.tsx' && /function FilterCombobox\s*\(/.test(f.src))
    assert.deepEqual(locals.map(f => f.rel), [])
  })

  it('logs 页改为 import 共享件（行为不变：四个筛选器仍用它、候选仍 20 条）', () => {
    assert.match(LOGS, /import \{ FilterCombobox \} from '@\/components\/filter-combobox'/)
    assert.equal((LOGS.match(/<FilterCombobox/g) ?? []).length, 4, 'logs 的四个筛选器都走共享件')
    assert.match(LOGS, /limit: 20/, '候选条数语义不变（20 条）')
  })

  it('组织编辑器：owner 单选 + 成员/分组「搜索即添加」（chips + 300ms 防抖 + 候选 20）', () => {
    assert.match(ADMIN, /import \{ FilterChips, FilterCombobox \} from '@\/components\/filter-combobox'/)
    assert.ok((ADMIN.match(/<FilterCombobox/g) ?? []).length >= 3, 'owner/成员/分组三个选择器都用共享件')
    assert.match(ADMIN, /<FilterChips/)
    assert.match(ADMIN, /useDebounced\(memberTerm, ORG_SEARCH_DEBOUNCE_MS\)/)
    assert.match(ADMIN, /useDebounced\(groupTerm, ORG_SEARCH_DEBOUNCE_MS\)/)
    assert.match(ADMIN, /api\.listUsers\(\{ email: memberSearch \|\| undefined, limit: ORG_CANDIDATE_LIMIT \}\)/)
    assert.match(ADMIN, /api\.listGroups\(\{ name: groupSearch \|\| undefined, limit: ORG_CANDIDATE_LIMIT \}\)/)
    // 「搜索即添加」= 单选组件当 append 命令：成员搜索框的 value 恒空
    assert.match(ADMIN, /id="org-member-search"[\s\S]{0,200}value=""/)
  })

  it('共享件保留两条原语义：`#id` 合成项置顶 + `items`/`ComboboxItem` 同源同序', () => {
    // 合成项必须恒在首位（否则「输入裸 id + 回车」要先按方向键才生效）
    assert.match(SHARED, /const itemValues = syntheticId \? \[syntheticId, \.\.\.optionValues\] : optionValues/)
    // items 与 ComboboxItem 的 value 同源（base-ui 按 items 解析索引，错位会选到别的项）
    assert.match(SHARED, /items=\{itemValues\}/)
    assert.match(SHARED, /value=\{syntheticId\}/)
    // 未缓存 label 时回退 `#id`（不是空串/占位文案）
    assert.match(SHARED, /labelCache\.get\(v\) \?\? `#\$\{v\}`/)
    // 候选为空时给「搜索中 / 无匹配」而不是空白弹层
    assert.match(SHARED, /t\('logs\.filter\.searching'\) : t\('logs\.filter\.noMatch'\)/)
  })

  it('详情刷新暂停时不得用缓存生成提交计划，保存与确认重试都要等到读完', () => {
    const src = stripComments(ADMIN)
    assert.ok(/const refreshed = detail\.isSuccess && detail\.fetchStatus === 'idle' \? detail\.data : null/.test(src),
      'paused 时缓存仍可为 isSuccess 且非 isFetching，不能视作刷新成功')
    assert.match(src, /initial === refreshed \? planOrgSave\(draft, initial\) : null/)
    assert.equal((src.match(/disabled=\{!canSave\}/g) ?? []).length, 2, '保存与确认共用同一判据')
  })

  it('每行倍率输入走 parseMultiplierInput / MIN_MULTIPLIER_STEP（不得写 0.1）', () => {
    assert.match(ADMIN, /step=\{MIN_MULTIPLIER_STEP\}/)
    assert.match(ADMIN, /max=\{MAX_MULTIPLIER\}/)
    assert.match(ADMIN, /parseMultiplierInput\(row\.multiplier\) === null/)
    assert.ok(!/step=\{0\.1\}/.test(ADMIN), '倍率步长不得写 0.1（0.04 会被抹成 0）')
  })

  // A9（spec org-member-selfservice S3.7）：根因在**页面侧**——共享件的本地 term 已在关闭/
  // 选中时复位，但页面持有的 memberTerm/groupTerm 没有复位路径，导致「搜索即添加」一条后
  // `memberSearch` 仍是旧词、`enabled` 仍为真，再次打开弹层命中旧结果（keepPreviousData
  // 还会把旧候选贴上来）。修法只在页面侧两处 onSelect 清词，**不引入** resetSignal 之类的
  // 组件开关（logs 页四个筛选器是单值语义，组件侧清词会改它们的筛选行为）。
  it('A9 清搜索词：成员/分组选中后复位页面侧搜索词（不按旧词继续查询），owner 单值不复位', () => {
    const memberAt = ADMIN.indexOf('id="org-member-search"')
    const groupAt = ADMIN.indexOf('id="org-group-search"')
    assert.ok(memberAt > 0 && groupAt > memberAt, '成员/分组搜索框锚点必须存在（改名会让本门禁失效）')
    const memberBox = ADMIN.slice(memberAt, groupAt)
    const groupBox = ADMIN.slice(groupAt)
    // 成员：onSelect 内 append 之后清 memberTerm（恰一处），且查询 enabled 仍绑定空词判定
    assert.match(memberBox, /onSelect=\{v => \{[\s\S]*?update\(\{ memberIds: addOrgMemberId\(draft\.memberIds, id\) \}\)[\s\S]*?setMemberTerm\(''\)[\s\S]*?\}\}/,
      '成员选择器的 onSelect 必须在 append 之后 setMemberTerm(\'\')')
    assert.equal((memberBox.match(/setMemberTerm\(''\)/g) ?? []).length, 1, '成员搜索词复位只允许一个调用点')
    assert.match(memberBox, /onInputChange=\{setMemberTerm\}/, '打字路径仍要写页面侧搜索词')
    assert.match(ADMIN, /enabled: memberSearch !== ''/, '清词后必须让旧词查询失效（enabled 判据不得删）')
    // 分组：同形（onSelect 内 append 之后清 groupTerm）
    assert.match(groupBox, /onSelect=\{v => \{[\s\S]*?update\(\{ assignments: addOrgAssignment\(draft\.assignments, id\) \}\)[\s\S]*?setGroupTerm\(''\)[\s\S]*?\}\}/,
      '分组选择器的 onSelect 必须在 append 之后 setGroupTerm(\'\')')
    assert.equal((groupBox.match(/setGroupTerm\(''\)/g) ?? []).length, 1, '分组搜索词复位只允许一个调用点')
    assert.match(groupBox, /onInputChange=\{setGroupTerm\}/, '打字路径仍要写页面侧搜索词')
    assert.match(ADMIN, /enabled: groupSearch !== ''/, '清词后必须让旧词查询失效（enabled 判据不得删）')
    // owner 是单值选择（选中后输入框应显示所选 label）⇒ **不得**复位搜索词
    const ownerBox = ADMIN.slice(ADMIN.indexOf('id="org-owner"'), memberAt)
    assert.ok(ownerBox.length > 0, 'owner 选择器锚点必须存在')
    assert.ok(!ownerBox.includes("setOwnerTerm('')"), 'owner 单值选择不得清搜索词（选中后需保留 label）')
    // 共享件不新增 resetSignal 开关（页面侧修复，不动组件契约）
    assert.ok(!SHARED.includes('resetSignal'), 'filter-combobox 不得引入 resetSignal（修复点在页面侧）')
  })
})

describe('A12 用户台 owner 管理面（全部可达 + 幂等键换代接线）', () => {
  it('每个 owner 写/读入口都有调用点（缺一个 = 管理面残缺）', () => {
    const required = [
      'userApi.patchUserOrg(', // 改名
      'userApi.listUserOrgMembers(', // roster + q 搜索
      'userApi.patchUserOrgMember(', // 成员资金面（开关 + 额度）
      'userApi.removeUserOrgMember(', // 移除
      'userApi.resetUserOrgMemberBudget(', // 清零已用
      'userApi.listUserOrgInvites(', // 邀请列表
      'userApi.createUserOrgInvite(', // 新建邀请
      'userApi.revokeUserOrgInvite(', // 撤回
      'userApi.resendUserOrgInvite(', // 重发
      'userApi.createUserOrgTransfer(', // 转账
      'userApi.getUserOrgLedger(', // 流水
      'userApi.getUserOrgAudit(', // 审计
      'userApi.createMyOrganization(', // 自建组织（S1）
    ]
    for (const call of required) {
      assert.ok(OWNER.includes(call), `owner 面缺少调用点：${call}`)
    }
  })

  it('成员/邀请/审计的读面接线：q 搜索防抖、分页窗口、审计逐页', () => {
    assert.match(OWNER, /useDebounced\(q, ORG_SEARCH_DEBOUNCE_MS\)/)
    assert.match(OWNER, /clampPageWindow\(\{ limit, offset, defaultLimit: ORG_ROSTER_LIMIT_DEFAULT \}\)/)
    assert.match(OWNER, /<Pagination[\s\S]{0,400}pageSizes=\{\[\.\.\.ORG_ROSTER_PAGE_SIZES\]\}/)
    // 审计无 total：末页判据必须是「本页不满」
    assert.match(OWNER, /const lastPage = rows\.length < window\.limit/)
  })

  it('转账 Dialog：方向 Select + parseQuotaUSD 金额 + out 选 active 成员 + memo', () => {
    assert.match(OWNER, /<Select[\s\S]{0,300}items=\{directionItems\}/)
    assert.match(OWNER, /transferProblem\(draft\)/)
    assert.match(OWNER, /targetQ = useQuery\([\s\S]{0,400}userApi\.listUserOrgMembers\(\{ limit: ORG_OWNER_CANDIDATE_LIMIT/)
    assert.match(OWNER, /userApi\.createUserOrgTransfer\(body\)/)
  })

  it('★ request_key 换代：提交走 nextTransferKeyState，成功后才复位基线', () => {
    // 唯一实现：同载荷复用、载荷变更换代（判据在 lib/org-owner.ts，A12 断言在那里）
    assert.equal((OWNER.match(/nextTransferKeyState\(/g) ?? []).length, 1, '转账 key 换代只允许一个调用点')
    assert.match(OWNER, /nextTransferKeyState\(keyState, draft, \(\) => crypto\.randomUUID\(\)\)/)
    assert.match(OWNER, /setKeyState\(next\)/)
    // 成功后必须复位：否则「同样的金额再转一次」会被当成重试而静默不动账
    assert.match(OWNER, /setKeyState\(resetTransferKeyState\(\)\)/)
    // 失败**不得**复位（重试要复用同一 key）：onError 分支里不出现复位
    const onError = OWNER.slice(OWNER.indexOf('    // 失败保持 keyState'), OWNER.indexOf('  const submit = ()'))
    assert.ok(onError.length > 0 && !onError.includes('resetTransferKeyState'), '失败路径不得复位幂等键基线')
  })

  it('危险操作有二次确认：清零已用 / 移除成员 / 撤回邀请', () => {
    assert.match(OWNER, /t\('user\.organization\.members\.resetTitle'\)/)
    assert.match(OWNER, /t\('user\.organization\.members\.resetConfirm'\)/)
    assert.match(OWNER, /t\('user\.organization\.members\.removeTitle'\)/)
    assert.match(OWNER, /t\('user\.organization\.invites\.revokeTitle'\)/)
  })

  it('组织卡含改名 Dialog；非 owner 分支不渲染 owner 面（K10 可见性不变）', () => {
    assert.match(OWNER, /t\('user\.organization\.rename\.title'\)/)
    assert.match(OWNER, /\{isOwner && \(/)
    // owner 面整块只在 isOwner 下渲染（成员只见自己的卡）
    const ownerBlock = OWNER.slice(OWNER.indexOf('{isOwner && ('), OWNER.indexOf('// MemberBudgetCard'))
    assert.ok(ownerBlock.includes('<MembersSection />'), 'owner 面必须在 isOwner 分支内')
  })
})

// A11（spec org-member-selfservice S4）：成员自退入口的**源码形状**面（渲染面与「退出后
// 回空态」由 Playwright 验；web 无 jsdom，这里钉住「role==='member' 才渲染 / owner 分支
// 不存在」+ 危险操作二次确认 + 成功失效 membership/summary）。
describe('A11 成员自退：role===\'member\' 才渲染退出按钮（owner 不见）', () => {
  const CLIENT = read('../lib/api/client.ts')
  const cardStart = OWNER.indexOf('function MemberBudgetCard(')
  const cardEnd = OWNER.indexOf('// OwnerOverview')
  const card = OWNER.slice(cardStart, cardEnd)
  const gate = card.indexOf("me.role === 'member' && (")

  it('退出入口完全落在 me.role === \'member\' 分支内（owner 可见部分零退出入口）', () => {
    assert.ok(cardStart > 0 && cardEnd > cardStart, 'MemberBudgetCard / OwnerOverview 锚点必须存在（改名会让本门禁失效）')
    assert.ok(gate > 0, "退出入口必须由 me.role === 'member' 守卫（owner 不显示——服务端 409，无转让命令）")
    assert.equal((OWNER.match(/me\.role === 'member'/g) ?? []).length, 1, "me.role === 'member' 分支只允许一个（退出入口唯一）")
    // 渲染面（JSX 前缀）不得含任何退出入口——mutation 定义在组件顶部（owner 也会构造但永不触发，
    // 不渲染也不发请求），判据看的是「gate 之前渲染了什么」。
    const jsxStart = card.indexOf('  return (')
    assert.ok(jsxStart > 0 && jsxStart < gate, 'MemberBudgetCard 的 return 锚点必须在 gate 之前')
    const beforeGateJsx = card.slice(jsxStart, gate)
    assert.ok(!beforeGateJsx.includes('user.organization.leave.'), 'owner/非成员可见 JSX 不得出现退出文案')
    assert.ok(!beforeGateJsx.includes('leaveMut.mutate'), 'owner/非成员可见 JSX 不得绑定退出请求')
    const memberBlock = card.slice(gate)
    assert.match(memberBlock, /t\('user\.organization\.leave\.button'\)/, '成员分支必须渲染退出按钮')
    assert.match(memberBlock, /leaveMut\.mutate\(\)/, '成员分支的确认按钮必须接 leaveMut（端点见下方 mutationFn 断言）')
    // owner 分支不存在：既有 isOwner 块（owner 管理面）里不得有退出入口
    const ownerBlock = OWNER.slice(OWNER.indexOf('{isOwner && ('), OWNER.indexOf('// MemberBudgetCard'))
    assert.ok(!ownerBlock.includes('leaveMyOrganization') && !ownerBlock.includes('user.organization.leave.'), 'owner 分支不得存在退出入口')
  })

  it('危险操作：destructive 按钮 + 二次确认 Dialog（说明个人余额付款、历史保留）', () => {
    assert.match(card, /<Button\s+variant="destructive"\s+size="sm"[\s\S]{0,200}t\('user\.organization\.leave\.button'\)/,
      '退出触发按钮必须是 destructive')
    assert.match(card, /t\('user\.organization\.leave\.title'\)/)
    assert.match(card, /t\('user\.organization\.leave\.desc'\)/, '二次确认必须说明后果（由个人余额付款、历史保留）')
    assert.match(card, /<Dialog open=\{leaveOpen\}/, '必须有二次确认 Dialog（不是点一下就走）')
    assert.match(
      card,
      /<Button variant="destructive" data-od-id="user-org-leave-confirm" onClick=\{\(\) => leaveMut\.mutate\(\)\} disabled=\{leaveMut\.isPending\}>\s*\{leaveMut\.isPending \? t\('common\.saving'\) : t\('user\.organization\.leave\.confirm'\)\}/,
      '确认按钮必须 destructive 且走 leaveMut',
    )
    assert.match(card, /\{leaveMut\.isError && <p className="text-sm text-destructive">\{errMsg\(leaveMut\.error\)\}<\/p>\}/,
      '失败必须行内展示（409/404 的原始信息不吞）')
  })

  it('成功后失效 membership/summary 前缀键 ⇒ 页面回落到无组织空态（/me/org 404 分支仍在）', () => {
    const mutStart = card.indexOf('const leaveMut = useMutation({')
    const mutEnd = card.indexOf('\n  })\n', mutStart)
    assert.ok(mutStart > 0 && mutEnd > mutStart, 'leaveMut 锚点必须存在')
    const mut = card.slice(mutStart, mutEnd)
    assert.match(mut, /mutationFn: \(\) => userApi\.leaveMyOrganization\(\)/)
    assert.match(mut, /qc\.invalidateQueries\(\{ queryKey: \['user', 'me', 'org'\] \}\)/, '成功必须失效成员资格')
    assert.match(mut, /qc\.invalidateQueries\(\{ queryKey: \['user', 'org'\] \}\)/, '成功必须失效 owner 面前缀键')
    assert.match(mut, /t\('user\.organization\.leave\.done'\)/)
    // client 端点：POST /api/user/me/org/leave（identity-only；回执 OrgMemberRemoval）
    assert.match(CLIENT, /leaveMyOrganization = \(\) =>\s*this\.request<components\['schemas'\]\['OrgMemberRemoval'\]>\('\/me\/org\/leave', \{ method: 'POST' \}\)/)
    // 空态回落面：/me/org 404 的「未加入任何组织」分支仍是页面的空态实现（退出后即命中）
    assert.match(OWNER, /if \(isNotFound\(meQ\.error\)\)/)
    assert.match(OWNER, /t\('user\.organization\.emptyTitle'\)/)
    assert.match(OWNER, /t\('user\.organization\.create\.button'\)/)
  })
})

// A13（spec org-member-selfservice S6）：owner 面查询的 404 瞬态重试是**源码形状**判据 ——
// 修法只是给 `/org*` 的 useQuery 块挂 `retry: ownerOrgRetry` + `retryDelay:
// OWNER_ORG_RETRY_DELAY`（数值判据在 `org-owner.test.ts`；渲染面「建组织后不刷新即可见
// 组织名」由 Playwright 验）。判据按 **client 方法的路径**分面（不是按变量名硬编码清单）：
// `queryFn` 调 `/org` 开头的 client 方法才必须带重试；`/me/org`（空态）与
// `/stats/capabilities`（非 org 面）不得带。
describe('A13 owner 面 404 瞬态重试：/org* 查询挂 retry，meQ/capsQ 不挂', () => {
  const CLIENT = read('../lib/api/client.ts')

  // client 方法名 → 请求路径字面量（`getUserOrgSummary → '/org'`、`getMyOrgMembership → '/me/org'`）。
  const clientPaths = new Map<string, string>()
  for (const m of CLIENT.matchAll(/^\s*(\w+)\s*=\s*(?:\([^)]*\))?\s*=>\s*(?:\r?\n\s*)?this\.request<[^>]*>\('([^']+)'/gm)) {
    clientPaths.set(m[1], m[2])
  }

  // 从 `useQuery(` 起截到与之配对的 `)`（跳过字符串字面量里的括号），得到整个查询块。
  const queryBlock = (start: number): string => {
    let depth = 0
    let quote: string | null = null
    for (let i = start; i < OWNER.length; i++) {
      const ch = OWNER[i]
      if (quote !== null) {
        if (ch === '\\') i++
        else if (ch === quote) quote = null
        continue
      }
      if (ch === "'" || ch === '"' || ch === '`') quote = ch
      else if (ch === '(') depth++
      else if (ch === ')') {
        depth--
        if (depth === 0) return OWNER.slice(start, i + 1)
      }
    }
    throw new Error('organization.tsx 的 useQuery 块括号不配对（门禁解析失败）')
  }

  const blocks: { name: string; src: string; method: string; path: string }[] = []
  for (const m of OWNER.matchAll(/const (\w+)\s*=\s*useQuery\(/g)) {
    const start = OWNER.indexOf('useQuery(', m.index)
    const src = queryBlock(start)
    const fn = /queryFn:\s*\(\)\s*=>\s*userApi\.(\w+)\(/.exec(src)
    assert.ok(fn, `${m[1]} 的 queryFn 必须直调 userApi 方法（本门禁据其路径判是否 owner 面）`)
    const path = clientPaths.get(fn[1])
    assert.ok(path !== undefined, `client.ts 找不到 ${fn[1]} 的请求路径字面量（本门禁解析失败）`)
    blocks.push({ name: m[1], src, method: fn[1], path })
  }
  const ownerFace = blocks.filter(b => b.path.startsWith('/org'))
  const excluded = blocks.filter(b => b.name === 'meQ' || b.name === 'capsQ')

  it('/org* 的查询块恰 8 个（7 主查询 + targetQ）：每个都带 retry/retryDelay', () => {
    assert.deepEqual(
      ownerFace.map(b => b.name).sort(),
      ['auditQ', 'invitesQ', 'ledgerQ', 'membersQ', 'reconQ', 'summaryQ', 'targetQ', 'usageQ'],
      'owner 面（/org*）查询集合必须恰为 7 个主查询 + targetQ（漏挂/多挂都是错）',
    )
    for (const b of ownerFace) {
      assert.match(b.src, /retry:\s*ownerOrgRetry\b/, `${b.name}（${b.method} → ${b.path}）必须带 retry: ownerOrgRetry`)
      assert.match(b.src, /retryDelay:\s*OWNER_ORG_RETRY_DELAY\b/, `${b.name}（${b.method} → ${b.path}）必须带 retryDelay: OWNER_ORG_RETRY_DELAY`)
    }
    // TransferDialog 的成员候选：与 membersQ 同一个 client 方法，但各是独立查询块
    const target = ownerFace.find(b => b.name === 'targetQ')
    assert.equal(target?.method, 'listUserOrgMembers')
    assert.equal(target?.path, '/org/members')
  })

  it('meQ（/me/org 的 404 是空态）与 capsQ（/stats/capabilities 不是 org 面）不带重试', () => {
    assert.deepEqual(excluded.map(b => b.name).sort(), ['capsQ', 'meQ'], 'meQ/capsQ 锚点必须存在（改名会让本门禁失效）')
    for (const b of excluded) {
      assert.ok(!b.src.includes('ownerOrgRetry'), `${b.name} 不得带 ownerOrgRetry（404 空态/非 org 面不得重试）`)
      assert.ok(!b.src.includes('OWNER_ORG_RETRY_DELAY'), `${b.name} 不得带 OWNER_ORG_RETRY_DELAY`)
    }
    assert.equal(excluded.find(b => b.name === 'meQ')?.path, '/me/org', 'meQ 锚在 /me/org')
    assert.equal(excluded.find(b => b.name === 'capsQ')?.path, '/stats/capabilities', 'capsQ 锚在 /stats/capabilities')
  })

  it('ownerOrgRetry 全仓定义恰 1 处（lib/org-owner.ts），非测试源码仅在 organization.tsx 引用；常量同口径', () => {
    const sources = allSources()
    const defs = sources.filter(f => /export\s+(?:function|const)\s+ownerOrgRetry\b/.test(f.src))
    assert.deepEqual(defs.map(f => f.rel), ['lib/org-owner.ts'], 'ownerOrgRetry 只允许在 lib/org-owner.ts 定义一次')
    const refs = sources.filter(f => f.rel !== 'lib/org-owner.ts' && f.src.includes('ownerOrgRetry'))
    assert.deepEqual(refs.map(f => f.rel), ['pages/user/organization.tsx'], 'ownerOrgRetry 只允许被 user/organization.tsx 引用（/app 面不加）')
    const delayDefs = sources.filter(f => /export\s+const\s+OWNER_ORG_RETRY_DELAY\b/.test(f.src))
    assert.deepEqual(delayDefs.map(f => f.rel), ['lib/org-owner.ts'], 'OWNER_ORG_RETRY_DELAY 只允许在 lib/org-owner.ts 定义一次')
    const delayRefs = sources.filter(f => f.rel !== 'lib/org-owner.ts' && f.src.includes('OWNER_ORG_RETRY_DELAY'))
    assert.deepEqual(delayRefs.map(f => f.rel), ['pages/user/organization.tsx'], 'OWNER_ORG_RETRY_DELAY 只允许被 user/organization.tsx 引用')
    // lib 层零 `@/` 导入（node --test 解析不了路径别名）⇒ 不得 import ApiError，用鸭子类型读 status
    const lib = sources.find(f => f.rel === 'lib/org-owner.ts')
    assert.ok(lib !== undefined, 'lib/org-owner.ts 锚点必须存在')
    const libCode = stripComments(lib.src)
    assert.ok(!/from\s+['"]@\//.test(libCode), 'lib/org-owner.ts 不得 import `@/`（node --test 解析不了别名）')
    assert.ok(!libCode.includes('ApiError'), 'ownerOrgRetry 不得依赖 ApiError（鸭子类型读 status）')
  })
})
