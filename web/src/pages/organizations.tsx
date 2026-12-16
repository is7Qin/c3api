// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 组织（workspace-lite）管理面：/app/organizations（spec 2026-12-12-org-shared-balance
// P1 政策轴 + org-admin-completeness S5 对齐用量日志页）。
//
// 只做**政策**：组织身份/成员/角色 + 组织级分组授予；payer、钱包、成员额度是 P2-P4，
// 页面不出现。
//
// 列表（S5）：工具栏 = 搜索 Input（`useDebounced(300)` 服务端搜索）+ 状态 `Select`
// （空值哨兵 `__all__`）+ 分页（limit/offset/total）；状态位 = Skeleton / `common.loadFailed`
// / 空态 Card（与 `pages/logs.tsx` / `pages/users.tsx` 同构）。参数装配的唯一实现在
// `lib/org-admin.ts`（`orgListParams`：trim、空串省略、status 哨兵映射、limit/offset
// 服务端上限镜像），页面不自己拼 query。
//
// 成员与授予都是**替换式**（未列出即移除/撤销，空数组 = 清空授予）——编辑器读
// GET /organizations/{id} 拿到整份列表，保存时整份写回。倍率在 UI 里是正常值
// （1.5 = ×1.5，留空 = 授予但不改价）；万分数换算只在后端 handler。
//
// 编辑窗口（S5 重做）：
//   - 成员/分组都是**搜索即添加**：`useDebounced(300)` 服务端搜索 + 候选 `limit: 20` +
//     chips（点按移除）+ `#id` 回退；搜索框是共享件 `@/components/filter-combobox`
//     （与 `/app/logs` 的四个筛选器同一实现，全仓恰一份——形状由
//     `lib/org-pages.test.ts` 钉住）；组合方式照 `pages/probe-rules.tsx`（单选组件 +
//     把 `onSelect` 当 append 命令）。
//   - owner 也是搜索选出来的（单选 FilterCombobox）；选中 owner 会自动加入成员集合，
//     移除成员 chip 时若移除的是 owner 则一并清空 owner——「owner 必须在成员列表里」
//     这条服务端约束在前端不制造矛盾态。
//   - 每行倍率输入走 `parseMultiplierInput` / `MIN_MULTIPLIER_STEP` / `MAX_MULTIPLIER`
//     （单位唯一实现在 `components/fmt.ts`；**不得**写 `0.1` 当步长、也不做
//     「四舍五入到 0」——`0 < v < 0.0001` 后端 400）。
//
// 数据安全约束（X7 / O5-F1，纯逻辑在 `@/lib/org-draft.ts` + `org-draft.test.ts`）：
//   - 详情加载失败 = **禁止编辑、禁止保存** + 显式错误（绝不用空数组兜底——那样
//     保存一次就会清空该组织的全部授予/成员）；
//   - 编辑值覆盖在详情之上；部分成功后刷新读面，保留未成功编辑；
//   - 只提交有变化的部分，**一次确认 + 顺序执行 + 失败即中止**：后端没有跨端点事务，
//     前端不许「尽力而为」地继续下一步；每步失败都带步骤名渲染错误（不得 alert）。

import { useEffect, useState } from 'react'
import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Building2, ChartNoAxesCombined, Filter, Pencil, Plus } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { api } from '@/App'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { toast } from '@/components/ui/toast'
import { FilterChips, FilterCombobox } from '@/components/filter-combobox'
import { ListToolbar } from '@/components/list-toolbar'
import { Pagination } from '@/components/pagination'
import { MAX_MULTIPLIER, MIN_MULTIPLIER_STEP, formatDateTime, parseMultiplierInput } from '@/components/fmt'
import {
  OrgUsageDailyTable,
  OrgUsageGroupDayTable,
  OrgUsageGroupTable,
  OrgUsageModelTable,
  OrgUsageSummaryCards,
  StatsDaysSelect,
  TruncationHint,
} from '@/components/org-usage'
import {
  ORG_CANDIDATE_LIMIT,
  ORG_PAGE_SIZES,
  ORG_SEARCH_DEBOUNCE_MS,
  orgListHasFilters,
  orgListParams,
  orgStatusFromSelect,
  orgStatusToSelect,
  type OrgStatusFilter,
} from '@/lib/org-admin'
import { defaultStatsDays } from '@/lib/stats-days'
import { useStatsWindow } from '@/lib/stats-window'
import { useDebounced } from '@/lib/use-debounced'
import {
  addOrgAssignment,
  addOrgMemberId,
  draftFromDetail,
  isOrgDraftReady,
  pendingOrgEdits,
  planOrgSave,
  removeOrgAssignment,
  removeOrgMemberId,
  runOrgSaveSequence,
  setOrgAssignmentMultiplier,
  type OrganizationDetailDraft,
  type OrgSavePlan,
  type OrgSaveStep,
} from '@/lib/org-draft'
import type { components } from '@/lib/api/schema'

type Organization = components['schemas']['Organization']

// 组织状态筛选的三档（`__all__` 哨兵 + 两个真实值）。
const ORG_STATUS_VALUES: OrgStatusFilter[] = ['', 'active', 'disabled']

export default function Organizations() {
  const { t } = useTranslation()
  const qc = useQueryClient()

  // —— 列表态：搜索（防抖 300ms 服务端搜索）+ 状态 + 分页 ——
  const [search, setSearch] = useState('')
  const [status, setStatus] = useState<OrgStatusFilter>('')
  const [limit, setLimit] = useState(20)
  const [offset, setOffset] = useState(0)
  const debouncedSearch = useDebounced(search, ORG_SEARCH_DEBOUNCE_MS)
  const listParams = orgListParams({ search: debouncedSearch, status, limit, offset })
  const orgs = useQuery({
    queryKey: ['organizations', listParams],
    queryFn: () => api.listOrganizations(listParams),
  })
  const rows = orgs.data?.items ?? []
  const hasFilters = orgListHasFilters({ search, status })

  // 筛选/搜索变化 → 回第 1 页（与 users 页 `changeEmail/changeRole` 同构）。
  const changeSearch = (v: string) => { setSearch(v); setOffset(0) }
  const changeStatus = (v: string) => { setStatus(orgStatusFromSelect(v)); setOffset(0) }
  const changeLimit = (l: number) => { setLimit(l); setOffset(0) }
  const clearFilters = () => { setSearch(''); setStatus(''); setOffset(0) }
  const statusItems = Object.fromEntries(
    ORG_STATUS_VALUES.map(s => [orgStatusToSelect(s), s === '' ? t('organizations.status.all') : t(`organizations.status.${s}`)]),
  )

  const [createOpen, setCreateOpen] = useState(false)
  const [newName, setNewName] = useState('')
  const [editing, setEditing] = useState<Organization | null>(null)
  const [usageOrg, setUsageOrg] = useState<Organization | null>(null)

  const createMut = useMutation({
    mutationFn: (name: string) => api.createOrganization({ name }),
    onSuccess: () => {
      toast.add({ title: t('organizations.created'), type: 'success' })
      setCreateOpen(false)
      setNewName('')
      void qc.invalidateQueries({ queryKey: ['organizations'] })
    },
    onError: (err: unknown) => {
      toast.add({
        title: t('organizations.createFailed'),
        description: err instanceof Error ? err.message : String(err),
        type: 'error',
      })
    },
  })

  const openCreate = () => {
    setNewName('')
    createMut.reset()
    setCreateOpen(true)
  }
  // trim 校验是创建的唯一前端判据（服务端权威校验 name 1..64）。
  const trimmedName = newName.trim()

  return (
    <div className="space-y-6">
      <div className="flex items-center justify-between gap-2">
        <div>
          <h1 className="text-2xl font-semibold">{t('organizations.title')}</h1>
          <p className="text-muted-foreground text-sm">{t('organizations.subtitle')}</p>
        </div>
        <Button onClick={openCreate}>
          <Plus className="mr-2 h-4 w-4" />
          {t('organizations.new')}
        </Button>
      </div>

      {/* 工具栏：搜索组织名 / 成员（含 owner）邮箱 + 状态筛选 */}
      <ListToolbar name={search} onNameChange={changeSearch} placeholder={t('organizations.searchPlaceholder')}>
        <Select items={statusItems} value={orgStatusToSelect(status)} onValueChange={changeStatus}>
          <SelectTrigger size="default" className="w-40 data-[size=default]:h-9" aria-label={t('organizations.filterStatus')}>
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {ORG_STATUS_VALUES.map(s => (
              <SelectItem key={orgStatusToSelect(s)} value={orgStatusToSelect(s)} label={statusItems[orgStatusToSelect(s)]}>
                {statusItems[orgStatusToSelect(s)]}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </ListToolbar>

      {orgs.isError ? (
        <p className="text-sm text-destructive">
          {t('common.loadFailed', { message: orgs.error instanceof Error ? orgs.error.message : String(orgs.error) })}
        </p>
      ) : orgs.isLoading ? (
        <Card>
          <div className="space-y-2 p-4">
            {Array.from({ length: 4 }).map((_, i) => <Skeleton key={i} className="h-10" />)}
          </div>
        </Card>
      ) : rows.length === 0 ? (
        <Card className="flex flex-col items-center gap-2 py-12 text-muted-foreground">
          <Building2 className="size-10" />
          <p className="font-medium">{hasFilters ? t('organizations.filterEmpty') : t('organizations.empty')}</p>
          <p className="text-sm">{hasFilters ? t('organizations.filterEmptyHint') : t('organizations.emptyDesc')}</p>
          {hasFilters ? (
            <Button className="mt-2" variant="outline" onClick={clearFilters}>
              <Filter /> {t('list.reset')}
            </Button>
          ) : (
            <Button className="mt-2" onClick={openCreate}>
              <Plus /> {t('organizations.new')}
            </Button>
          )}
        </Card>
      ) : (
        <>
          <ScrollArea
            className="rounded-[14px] border border-[rgba(19,45,83,0.26)] bg-[color:var(--glass-card-light)] shadow-[inset_0_1px_0_rgba(255,255,255,0.5),0_10px_36px_rgba(19,45,83,0.16)] backdrop-blur-[var(--glass-blur)] dark:bg-[color:var(--glass-card-dark)] dark:shadow-[inset_0_1px_0_rgba(255,255,255,0.07),0_10px_36px_rgba(2,6,14,0.5)] dark:border-[rgba(148,180,220,0.32)]"
            showHorizontal
          >
            <Table containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
              <TableHeader>
                <TableRow>
                  <TableHead>{t('organizations.table.id')}</TableHead>
                  <TableHead>{t('organizations.table.name')}</TableHead>
                  <TableHead>{t('organizations.table.status')}</TableHead>
                  <TableHead>{t('organizations.table.createdAt')}</TableHead>
                  <TableHead className="text-right">{t('organizations.table.actions')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody className="[&_td]:py-3">
                {rows.map(org => (
                  <TableRow key={org.ID}>
                    <TableCell className="font-mono text-xs tabular-nums">#{org.ID}</TableCell>
                    <TableCell className="max-w-64 truncate" title={org.Name}>{org.Name}</TableCell>
                    <TableCell>
                      <Badge variant={org.Status === 'active' ? 'default' : 'secondary'}>
                        {t(`organizations.status.${org.Status === 'active' ? 'active' : 'disabled'}`)}
                      </Badge>
                    </TableCell>
                    <TableCell className="text-muted-foreground text-xs whitespace-nowrap">{formatDateTime(org.CreatedAt)}</TableCell>
                    <TableCell className="text-right">
                      <div className="flex justify-end gap-1">
                        <Button variant="ghost" size="sm" onClick={() => setUsageOrg(org)}>
                          <ChartNoAxesCombined className="mr-2 h-4 w-4" />
                          {t('orgUsage.title')}
                        </Button>
                        <Button variant="ghost" size="sm" onClick={() => setEditing(org)}>
                          <Pencil className="mr-2 h-4 w-4" />
                          {t('common.edit')}
                        </Button>
                      </div>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </ScrollArea>
          <Pagination
            total={orgs.data?.total ?? 0}
            limit={limit}
            offset={offset}
            onOffsetChange={setOffset}
            onLimitChange={changeLimit}
            pageSizes={[...ORG_PAGE_SIZES]}
          />
        </>
      )}

      <Dialog open={createOpen} onOpenChange={setCreateOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{t('organizations.new')}</DialogTitle>
            <DialogDescription>{t('organizations.newHint')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-2">
            <Label htmlFor="org-name">{t('organizations.table.name')}</Label>
            <Input id="org-name" value={newName} maxLength={64} onChange={e => setNewName(e.target.value)} />
            <p className="text-muted-foreground text-xs">{t('organizations.nameHint')}</p>
            {createMut.isError && (
              <p className="text-destructive text-sm" role="alert">
                {createMut.error instanceof Error ? createMut.error.message : String(createMut.error)}
              </p>
            )}
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setCreateOpen(false)}>
              {t('common.cancel')}
            </Button>
            <Button
              onClick={() => createMut.mutate(trimmedName)}
              disabled={createMut.isPending || trimmedName === ''}
            >
              {createMut.isPending ? t('common.creating') : t('common.create')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {editing && (
        <OrganizationEditor
          org={editing}
          onClose={() => setEditing(null)}
          refresh={() => qc.invalidateQueries({ queryKey: ['organizations'] })}
        />
      )}

      {usageOrg && <OrganizationUsageDialog org={usageOrg} onClose={() => setUsageOrg(null)} />}
    </div>
  )
}

// OrganizationUsageDialog 组织用量（P5，spec §五）：读**聚合桶**的只读报表
// （admin `/organizations/{id}/usage` + `/usage/by-group`）——不读 usage_logs（K15）。
// 窗口天数由 capabilities.max_days 派生（K17：不写死天数；选项生成与缺省值都在
// lib/stats-days —— 页面里**没有**任何天数字面量）。
// by-group 是**有界读面**（F2）：默认只取「按组窗口汇总」（≤100 行）；按天明细必须
// 显式选择某个分组（`?group_id=`）才请求——绝不请求「天 × 组」全交叉。
// 空数据按空数据渲染（K18：**不提示**「自上线起」）。
function OrganizationUsageDialog({ org, onClose }: { org: Organization; onClose: () => void }) {
  const { t } = useTranslation()
  const capsQ = useQuery({
    queryKey: ['stats', 'capabilities'],
    queryFn: () => api.getStatsCapabilities(),
    staleTime: Infinity,
  })
  const maxDays = capsQ.data?.max_days ?? 0
  // K17 窗口天数（唯一实现在 `@/lib/stats-window`）：caps → clamp → **两个**查询错误各回带
  // clamp（capabilities 没到/缓存过期时服务端 400 仍要收敛选择器；错误照常展示，不静默裁剪）。
  // 查询键依赖 days、错误又回灌同一个 hook ⇒ 错误以取值函数传入（effect 内、query 建立后求值）。
  const [days, setDays] = useStatsWindow(defaultStatsDays(0), capsQ.data, () => usageQ.error, () => groupQ.error)
  const usageQ = useQuery({
    queryKey: ['organizations', org.ID, 'usage', { days }],
    queryFn: () => api.getOrganizationUsage(org.ID, { days }),
    enabled: capsQ.isSuccess,
  })
  // 默认模式：按组窗口汇总（≤100 行）。
  const groupQ = useQuery({
    queryKey: ['organizations', org.ID, 'usage', 'by-group', { days }],
    queryFn: () => api.getOrganizationUsageByGroup(org.ID, { days }),
    enabled: capsQ.isSuccess,
  })
  // 可选模式：选中分组的按天序列（`?group_id=`；行数 ≤ 窗口日数）。
  const [groupID, setGroupID] = useState(0)
  useEffect(() => {
    const gs = groupQ.data?.groups ?? []
    if (gs.length === 0) {
      if (groupID !== 0) setGroupID(0)
      return
    }
    if (!gs.some(g => g.group_id === groupID)) setGroupID(gs[0].group_id)
  }, [groupQ.data, groupID])
  const groupDayQ = useQuery({
    queryKey: ['organizations', org.ID, 'usage', 'by-group-daily', { days, groupID }],
    queryFn: () => api.getOrganizationUsageByGroup(org.ID, { days, group_id: groupID }),
    enabled: capsQ.isSuccess && groupID > 0,
  })
  const groupOptions = groupQ.data?.groups ?? []
  const groupItems = Object.fromEntries(groupOptions.map(g => [String(g.group_id), `#${g.group_id}`]))

  return (
    <Dialog open onOpenChange={open => !open && onClose()}>
      <DialogContent className="max-w-4xl">
        <DialogHeader>
          <DialogTitle>
            {t('orgUsage.titleFor', { name: org.Name })} <span className="font-mono text-xs text-muted-foreground">#{org.ID}</span>
          </DialogTitle>
          <DialogDescription className="flex flex-wrap items-center justify-between gap-2">
            <span>
              {usageQ.data
                ? t('orgUsage.windowDays', { days: usageQ.data.days })
                : t('common.loading')}
            </span>
            <StatsDaysSelect maxDays={maxDays} days={days} onChange={setDays} />
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-6">
          {usageQ.isError ? (
            <p className="text-sm text-destructive">{(usageQ.error as Error).message}</p>
          ) : usageQ.isLoading || !usageQ.data ? (
            <Skeleton className="h-40" />
          ) : (
            <>
              <OrgUsageSummaryCards report={usageQ.data} />
              <div>
                <h3 className="mb-2 text-sm font-medium">{t('orgUsage.daily')}</h3>
                <OrgUsageDailyTable daily={usageQ.data.daily} />
              </div>
              <div>
                <h3 className="mb-2 text-sm font-medium">{t('orgUsage.byModel')}</h3>
                <OrgUsageModelTable models={usageQ.data.models} />
              </div>
              <div>
                <h3 className="mb-2 text-sm font-medium">{t('orgUsage.byGroup')}</h3>
                {groupQ.isError ? (
                  <p className="text-sm text-destructive">{(groupQ.error as Error).message}</p>
                ) : groupQ.data ? (
                  <>
                    <OrgUsageGroupTable groups={groupQ.data.groups} />
                    {groupQ.data.truncated && (
                      <TruncationHint
                        message={t('orgUsage.truncatedGroups', {
                          shown: groupQ.data.groups.length,
                          total: groupQ.data.total_groups,
                        })}
                      />
                    )}
                    {groupOptions.length > 0 && (
                      <>
                        <div className="mt-4 flex items-center justify-between gap-2">
                          <h3 className="text-sm font-medium">{t('orgUsage.groupDaily')}</h3>
                          <Select
                            items={groupItems}
                            value={String(groupID)}
                            onValueChange={v => setGroupID(Number(v))}
                          >
                            <SelectTrigger size="sm" aria-label={t('orgUsage.group')}>
                              <SelectValue placeholder={t('orgUsage.group')} />
                            </SelectTrigger>
                            <SelectContent>
                              {groupOptions.map(g => (
                                <SelectItem key={g.group_id} value={String(g.group_id)} label={`#${g.group_id}`}>
                                  {`#${g.group_id}`}
                                </SelectItem>
                              ))}
                            </SelectContent>
                          </Select>
                        </div>
                        {groupDayQ.isError ? (
                          <p className="text-sm text-destructive">{(groupDayQ.error as Error).message}</p>
                        ) : groupDayQ.data ? (
                          <OrgUsageGroupDayTable report={groupDayQ.data} />
                        ) : (
                          <Skeleton className="h-20" />
                        )}
                      </>
                    )}
                  </>
                ) : (
                  <Skeleton className="h-20" />
                )}
              </div>
            </>
          )}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>
            {t('common.close')}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// IdNameCache 渲染期写入的 `id → 名称` 缓存（与 `pages/probe-rules.tsx` 同做法：
// 用 `useState` 惰性初值持有 Map，不用 `useRef`——`.current` 不得在渲染期读）。
type IdNameCache = Map<number, string>

function OrganizationEditor({
  org,
  onClose,
  refresh,
}: {
  org: Organization
  onClose: () => void
  refresh: () => Promise<void>
}) {
  const { t } = useTranslation()
  const detail = useQuery({
    queryKey: ['organizations', org.ID],
    queryFn: () => api.getOrganization(org.ID),
    select: draftFromDetail,
  })

  // 每次成功重读（包括重连、分步失败后的刷新）先按旧基准筛选编辑，再换基准。
  const refreshed = detail.isSuccess && detail.fetchStatus === 'idle' ? detail.data : null
  const [initial, setInitial] = useState(refreshed)
  const [edits, setEdits] = useState<Partial<OrganizationDetailDraft>>({})
  const [confirmOpen, setConfirmOpen] = useState(false)
  if (refreshed && refreshed !== initial) {
    setInitial(refreshed)
    if (initial) setEdits(pendingOrgEdits(edits, initial, refreshed))
  }

  // 后台刷新时保持输入框挂载；未同步到最新成功读取的详情前禁止保存。
  const draft = initial && { ...initial, ...edits }
  const loadFailed = detail.isError || (detail.isSuccess && !detail.data)
  const ready = isOrgDraftReady(draft, loadFailed)
  const plan = ready && draft && initial && initial === refreshed ? planOrgSave(draft, initial) : null
  const problem = plan && 'code' in plan ? plan : null
  const changes = plan && !('code' in plan) && (plan.patch || plan.members || plan.assignments) ? plan : null

  // —— 成员候选（服务端搜索；空搜索词不发请求；候选 20）——
  const [memberTerm, setMemberTerm] = useState('')
  const [memberOpen, setMemberOpen] = useState(false)
  const debMemberTerm = useDebounced(memberTerm, ORG_SEARCH_DEBOUNCE_MS)
  const memberSearch = debMemberTerm.trim()
  const memberCandidates = useQuery({
    queryKey: ['organizations-editor', 'users', { term: memberSearch }],
    queryFn: () => api.listUsers({ email: memberSearch || undefined, limit: ORG_CANDIDATE_LIMIT }),
    enabled: memberSearch !== '',
    placeholderData: keepPreviousData,
    staleTime: 60_000,
    select: r => r.rows.flatMap(u => (u.ID === undefined ? [] : [{ id: u.ID, label: u.Email ?? `#${u.ID}` }])),
  })

  // —— owner 候选（同一端点、独立搜索词；同一份 queryKey 形状 ⇒ 命中同一缓存）——
  const [ownerTerm, setOwnerTerm] = useState('')
  const [ownerOpen, setOwnerOpen] = useState(false)
  const debOwnerTerm = useDebounced(ownerTerm, ORG_SEARCH_DEBOUNCE_MS)
  const ownerSearch = debOwnerTerm.trim()
  const ownerCandidates = useQuery({
    queryKey: ['organizations-editor', 'users', { term: ownerSearch }],
    queryFn: () => api.listUsers({ email: ownerSearch || undefined, limit: ORG_CANDIDATE_LIMIT }),
    enabled: ownerSearch !== '',
    placeholderData: keepPreviousData,
    staleTime: 60_000,
    select: r => r.rows.flatMap(u => (u.ID === undefined ? [] : [{ id: u.ID, label: u.Email ?? `#${u.ID}` }])),
  })

  // —— 分组候选（既有 groups 列表的 name 搜索；候选 20）——
  const [groupTerm, setGroupTerm] = useState('')
  const [groupOpen, setGroupOpen] = useState(false)
  const debGroupTerm = useDebounced(groupTerm, ORG_SEARCH_DEBOUNCE_MS)
  const groupSearch = debGroupTerm.trim()
  const groupCandidates = useQuery({
    queryKey: ['organizations-editor', 'groups', { term: groupSearch }],
    queryFn: () => api.listGroups({ name: groupSearch || undefined, limit: ORG_CANDIDATE_LIMIT }),
    enabled: groupSearch !== '',
    placeholderData: keepPreviousData,
    staleTime: 60_000,
    select: r => r.rows.flatMap(g => (g.ID === undefined ? [] : [{ id: g.ID, label: g.Name || `#${g.ID}` }])),
  })

  // id → 名称缓存：候选结果写同一张表（每类一张：user 与 group 的 id 空间互相独立）。
  // 未知名字 = 中性回退 `#id`（**不得**据此说「已删除/不存在」——候选搜索不是存在性白名单）。
  const [userNames] = useState<IdNameCache>(() => new Map<number, string>())
  const [groupNames] = useState<IdNameCache>(() => new Map<number, string>())
  for (const c of memberCandidates.data ?? []) userNames.set(c.id, c.label)
  for (const c of ownerCandidates.data ?? []) userNames.set(c.id, c.label)
  for (const c of groupCandidates.data ?? []) groupNames.set(c.id, c.label)

  const saveMut = useMutation({
    mutationFn: async ({ patch, members, assignments }: OrgSavePlan) => {
      const steps: OrgSaveStep[] = []
      if (patch) steps.push({
        label: t('organizations.stepOrganization'),
        run: async () => {
          await api.patchOrganization(org.ID, patch)
          setEdits(({ name: _name, status: _status, ...pending }) => pending)
        },
      })
      if (members) steps.push({
        label: t('organizations.stepMembers'),
        run: async () => {
          await api.setOrganizationMembers(org.ID, members)
          setEdits(({ ownerText: _owner, memberIds: _ids, ...pending }) => pending)
        },
      })
      if (assignments) steps.push({
        label: t('organizations.stepAssignments'),
        run: () => api.setOrganizationGroupAssignments(org.ID, assignments),
      })
      await runOrgSaveSequence(steps)
    },
    onSuccess: () => {
      toast.add({ title: t('organizations.saved'), type: 'success' })
      setConfirmOpen(false)
      void refresh()
      onClose()
    },
    onError: (err: unknown) => {
      const message = err instanceof Error ? err.message : String(err)
      toast.add({ title: t('organizations.saveFailed'), description: message, type: 'error' })
      return refresh()
    },
  })

  const update = (patch: Partial<OrganizationDetailDraft>) => {
    if (ready && !saveMut.isPending) setEdits(prev => ({ ...prev, ...patch }))
  }
  const canSave = changes !== null && !saveMut.isPending
  const saveError = saveMut.isError && (
    <p className="text-destructive text-sm" role="alert">
      {saveMut.error instanceof Error ? saveMut.error.message : String(saveMut.error)}
    </p>
  )

  return (
    <Dialog open onOpenChange={open => !open && onClose()}>
      <DialogContent className="max-w-2xl">
        <DialogHeader>
          <DialogTitle>
            {t('organizations.editorTitle')} #{org.ID}
          </DialogTitle>
          <DialogDescription>{t('organizations.editorHint')}</DialogDescription>
        </DialogHeader>

        {loadFailed ? (
          <div className="space-y-3 py-2 text-sm">
            <p className="text-destructive">{t('organizations.loadFailed')}</p>
            <p className="text-muted-foreground text-xs">{t('organizations.loadFailedHint')}</p>
            <Button variant="outline" size="sm" onClick={() => void detail.refetch()}>
              {t('organizations.retry')}
            </Button>
          </div>
        ) : draft === null || !ready ? (
          <div className="space-y-2 py-2">
            <Skeleton className="h-8 w-full" />
            <Skeleton className="h-8 w-full" />
            <Skeleton className="h-8 w-full" />
          </div>
        ) : (
          <fieldset disabled={!ready || saveMut.isPending} className="space-y-4">
            <div className="grid grid-cols-2 gap-3">
              <div className="space-y-2">
                <Label htmlFor="org-edit-name">{t('organizations.table.name')}</Label>
                <Input
                  id="org-edit-name"
                  value={draft.name}
                  maxLength={64}
                  onChange={e => update({ name: e.target.value })}
                  aria-invalid={draft.name.trim() === ''}
                />
              </div>
              <div className="space-y-2">
                <Label>{t('organizations.table.status')}</Label>
                <Select
                  value={draft.status}
                  items={{
                    active: t('organizations.status.active'),
                    disabled: t('organizations.status.disabled'),
                  }}
                  onValueChange={value => update({ status: value as OrganizationDetailDraft['status'] })}
                >
                  <SelectTrigger>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="active" label={t('organizations.status.active')}>
                      {t('organizations.status.active')}
                    </SelectItem>
                    <SelectItem value="disabled" label={t('organizations.status.disabled')}>
                      {t('organizations.status.disabled')}
                    </SelectItem>
                  </SelectContent>
                </Select>
              </div>
            </div>

            {/* owner：搜索即选的单选（必须同时是成员——选中即自动加入成员集合） */}
            <div className="space-y-2">
              <Label htmlFor="org-owner">{t('organizations.owner')}</Label>
              <FilterCombobox
                id="org-owner"
                placeholder={t('organizations.searchUsers')}
                value={draft.ownerText}
                onSelect={v => {
                  const id = Number(v)
                  update({
                    ownerText: v,
                    memberIds: Number.isInteger(id) && id > 0 ? addOrgMemberId(draft.memberIds, id) : draft.memberIds,
                  })
                }}
                options={ownerCandidates.data ?? []}
                loading={ownerCandidates.isFetching}
                open={ownerOpen}
                onOpenChange={setOwnerOpen}
                onInputChange={setOwnerTerm}
              />
              <p className="text-muted-foreground text-xs">{t('organizations.ownerHint')}</p>
            </div>

            {/* 成员：chips（点按移除）+ 搜索即添加 */}
            <div className="space-y-2">
              <Label htmlFor="org-member-search">{t('organizations.members')}</Label>
              <FilterChips
                ids={draft.memberIds}
                names={userNames}
                onRemove={id => update({
                  memberIds: removeOrgMemberId(draft.memberIds, id),
                  // 移除的正是 owner ⇒ 一并清空（不制造「owner 不在成员里」的矛盾态）
                  ownerText: Number(draft.ownerText) === id ? '' : draft.ownerText,
                })}
                unknownTitle={t('organizations.nameUnknown')}
                removeTitle={t('organizations.removeMember')}
              />
              <FilterCombobox
                id="org-member-search"
                placeholder={t('organizations.searchUsers')}
                // 搜索即添加：value 恒空、onSelect 当 append 命令（见共享件头注释）
                value=""
                onSelect={v => {
                  const id = Number(v)
                  if (Number.isInteger(id) && id > 0) update({ memberIds: addOrgMemberId(draft.memberIds, id) })
                  // 选中即清页面侧搜索词：不按旧词继续查询（共享件的本地 term 由它在关闭时复位，
                  // 页面持有的 memberTerm 必须自己清——`enabled: memberSearch !== ''` 才会关掉）。
                  setMemberTerm('')
                }}
                options={memberCandidates.data ?? []}
                loading={memberCandidates.isFetching}
                open={memberOpen}
                onOpenChange={setMemberOpen}
                onInputChange={setMemberTerm}
              />
              <p className="text-muted-foreground text-xs">{t('organizations.membersHint')}</p>
            </div>

            {/* 分组授予：已授予组 chips 各自一行倍率；新组搜索即添加 */}
            <div className="space-y-2">
              <Label>{t('organizations.assignments')}</Label>
              {draft.assignments.length === 0 ? (
                <p className="text-muted-foreground text-xs">{t('organizations.assignmentsEmpty')}</p>
              ) : (
                <div className="space-y-2">
                  {draft.assignments.map(row => {
                    const gid = Number(row.groupId)
                    const name = groupNames.get(gid)
                    const invalidMult = row.badInput || (row.multiplier.trim() !== '' && parseMultiplierInput(row.multiplier) === null)
                    return (
                      <div key={row.groupId} className="flex flex-wrap items-end gap-2 rounded-md border px-2 py-1.5">
                        <Badge
                          variant="outline"
                          className="cursor-pointer font-mono"
                          title={name ? t('organizations.removeGroup') : t('organizations.nameUnknown')}
                          onClick={() => update({ assignments: removeOrgAssignment(draft.assignments, gid) })}
                        >
                          {name ? `${name} · #${gid}` : `#${gid}`}
                        </Badge>
                        <div className="ml-auto w-40 space-y-1">
                          <Label className="text-xs" htmlFor={`org-mult-${row.groupId}`}>{t('organizations.multiplier')}</Label>
                          <Input
                            id={`org-mult-${row.groupId}`}
                            type="number"
                            min={0}
                            max={MAX_MULTIPLIER}
                            step={MIN_MULTIPLIER_STEP}
                            value={row.multiplier}
                            placeholder={t('organizations.multiplierPlaceholder')}
                            aria-invalid={invalidMult}
                            className="h-8"
                            onInput={({ currentTarget }) => update({
                              assignments: setOrgAssignmentMultiplier(draft.assignments, gid, currentTarget.value, currentTarget.validity.badInput),
                            })}
                          />
                        </div>
                        {invalidMult && (
                          <p className="w-full text-xs text-destructive">{t('organizations.multiplierInvalid')}</p>
                        )}
                      </div>
                    )
                  })}
                </div>
              )}
              <FilterCombobox
                id="org-group-search"
                placeholder={t('organizations.searchGroups')}
                value=""
                onSelect={v => {
                  const id = Number(v)
                  if (Number.isInteger(id) && id > 0) update({ assignments: addOrgAssignment(draft.assignments, id) })
                  // 选中即清页面侧搜索词（同成员选择器）：不按旧词继续查询。
                  setGroupTerm('')
                }}
                options={groupCandidates.data ?? []}
                loading={groupCandidates.isFetching}
                open={groupOpen}
                onOpenChange={setGroupOpen}
                onInputChange={setGroupTerm}
              />
              <p className="text-muted-foreground text-xs">{t('organizations.assignmentsHint')}</p>
            </div>
          </fieldset>
        )}

        {/* 保存阻断的原因行内展示（不得 alert；与服务端 400 文案并列在同一位置） */}
        {problem && (
          <p className="text-destructive text-sm" role="alert">
            {{
              name: t('organizations.blockedName'),
              status: t('organizations.blockedStatus'),
              owner: t('organizations.blockedOwner'),
              members: t('organizations.blockedMembers'),
              assignments: t('organizations.blockedAssignments'),
              multiplier: t('organizations.blockedMultiplier', { group: `#${problem.groupId}` }),
            }[problem.code]}
          </p>
        )}
        {!confirmOpen && saveError}

        <DialogFooter>
          <Button variant="outline" onClick={onClose}>
            {t('common.cancel')}
          </Button>
          <Button
            onClick={() => setConfirmOpen(true)}
            disabled={!canSave}
          >
            {saveMut.isPending ? t('common.saving') : t('common.saveChanges')}
          </Button>
        </DialogFooter>
      </DialogContent>

      {/* 分步保存只确认一次；保留失败步骤，重试时只写仍有差异的部分。 */}
      <Dialog open={confirmOpen} onOpenChange={setConfirmOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{t('organizations.saveConfirmTitle')}</DialogTitle>
            <DialogDescription>{t('organizations.saveConfirmHint')}</DialogDescription>
          </DialogHeader>
          {saveError}
          {loadFailed && <p className="text-destructive text-sm">{t('organizations.loadFailed')}</p>}
          <DialogFooter>
            <Button variant="outline" onClick={() => setConfirmOpen(false)} disabled={saveMut.isPending}>
              {t('common.cancel')}
            </Button>
            <Button
              aria-label={t('common.save')}
              aria-busy={saveMut.isPending}
              onClick={() => changes && saveMut.mutate(changes)}
              disabled={!canSave}
            >
              {saveMut.isPending ? t('common.saving') : t('common.save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </Dialog>
  )
}
