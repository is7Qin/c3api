// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 组织（workspace-lite）管理面：/app/organizations（spec 2026-12-12-org-shared-balance
// P1，政策轴）。只做**政策**：组织身份/成员/角色 + 组织级分组授予；payer、钱包、
// 成员额度是 P2-P4，页面不出现。
//
// 成员与授予都是**替换式**（未列出即移除/撤销，空数组 = 清空授予）——编辑器读
// GET /organizations/{id} 拿到整份列表，保存时整份写回。倍率在 UI 里是正常值
// （1.5 = ×1.5，留空 = 授予但不改价）；万分数换算只在后端 handler。
//
// 数据安全约束（X7 / O5-F1）：
//   - 详情加载失败 = **禁止编辑、禁止保存** + 显式错误（绝不用空数组兜底——那样
//     保存一次就会清空该组织的全部授予/成员）；
//   - 预填在 useEffect 里做（render 期 setState 已删），且只填一次：失败重试/后台
//     刷新不会覆盖用户正在编辑的草稿；
//   - 三个 mutation 合成**一次确认 + 顺序执行 + 失败即中止**：后端没有跨端点事务，
//     前端不许「尽力而为」地继续下一步；每步失败都带步骤名渲染错误。
//
// 上述四条数据安全判据的**纯逻辑与回归**已抽到 `@/lib/org-draft.ts` +
// `org-draft.test.ts`（node --test 进 CI）：本页面只保留 React 渲染/交互，不要再把
// 投影、就绪判据或三连写顺序写回组件（X7 的 P0 修复此前因此零自动化测试）。

import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Building2, ChartNoAxesCombined, Pencil, Plus, X } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { api } from '@/App'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { toast } from '@/components/ui/toast'
import { formatDateTime } from '@/components/fmt'
import {
  OrgUsageDailyTable,
  OrgUsageGroupDayTable,
  OrgUsageGroupTable,
  OrgUsageModelTable,
  OrgUsageSummaryCards,
  StatsDaysSelect,
  TruncationHint,
} from '@/components/org-usage'
import { clampStatsDays, maxDaysFromError } from '@/lib/stats-days'
import {
  bodyFromAssignments,
  draftFromDetail,
  isOrgDraftReady,
  parseIDList,
  runOrgSaveSequence,
  type OrganizationDetailDraft,
} from '@/lib/org-draft'
import type { components } from '@/lib/api/schema'

type OrganizationPatchStatus = NonNullable<components['schemas']['OrganizationPatch']['status']>
type Organization = components['schemas']['Organization']

const ORGANIZATIONS_QUERY_KEY = ['organizations'] as const

export default function Organizations() {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const [createOpen, setCreateOpen] = useState(false)
  const [newName, setNewName] = useState('')
  const [editing, setEditing] = useState<Organization | null>(null)
  const [usageOrg, setUsageOrg] = useState<Organization | null>(null)

  const orgs = useQuery({
    queryKey: ORGANIZATIONS_QUERY_KEY,
    queryFn: () => api.listOrganizations(),
  })

  const createMut = useMutation({
    mutationFn: (name: string) => api.createOrganization({ name }),
    onSuccess: () => {
      toast.add({ title: t('organizations.created'), type: 'success' })
      setCreateOpen(false)
      setNewName('')
      void qc.invalidateQueries({ queryKey: ORGANIZATIONS_QUERY_KEY })
    },
    onError: (err: unknown) => {
      toast.add({
        title: t('organizations.createFailed'),
        description: err instanceof Error ? err.message : String(err),
        type: 'error',
      })
    },
  })

  const rows = orgs.data ?? []

  return (
    <div className="space-y-6">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-2xl font-semibold">{t('organizations.title')}</h1>
          <p className="text-muted-foreground text-sm">{t('organizations.subtitle')}</p>
        </div>
        <Button onClick={() => setCreateOpen(true)}>
          <Plus className="mr-2 h-4 w-4" />
          {t('organizations.new')}
        </Button>
      </div>

      <Card>
        {orgs.isLoading ? (
          <div className="space-y-2 p-4">
            <Skeleton className="h-8 w-full" />
            <Skeleton className="h-8 w-full" />
          </div>
        ) : orgs.isError ? (
          <div className="space-y-2 p-6 text-sm">
            <p className="text-destructive">
              {t('common.loadFailed', { message: orgs.error instanceof Error ? orgs.error.message : String(orgs.error) })}
            </p>
            <Button variant="outline" size="sm" onClick={() => void orgs.refetch()}>
              {t('organizations.retry')}
            </Button>
          </div>
        ) : rows.length === 0 ? (
          <div className="text-muted-foreground flex flex-col items-center gap-2 p-10 text-sm">
            <Building2 className="h-8 w-8" />
            {t('organizations.empty')}
          </div>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t('organizations.table.id')}</TableHead>
                <TableHead>{t('organizations.table.name')}</TableHead>
                <TableHead>{t('organizations.table.status')}</TableHead>
                <TableHead>{t('organizations.table.createdAt')}</TableHead>
                <TableHead className="text-right">{t('organizations.table.actions')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {rows.map(org => (
                <TableRow key={org.ID}>
                  <TableCell className="font-mono text-xs">#{org.ID}</TableCell>
                  <TableCell>{org.Name}</TableCell>
                  <TableCell>
                    <Badge variant={org.Status === 'active' ? 'default' : 'secondary'}>
                      {org.Status === 'active' ? t('organizations.status.active') : t('organizations.status.disabled')}
                    </Badge>
                  </TableCell>
                  <TableCell className="text-muted-foreground text-xs">{formatDateTime(org.CreatedAt)}</TableCell>
                  <TableCell className="text-right">
                    <Button variant="ghost" size="sm" onClick={() => setUsageOrg(org)}>
                      <ChartNoAxesCombined className="mr-2 h-4 w-4" />
                      {t('orgUsage.title')}
                    </Button>
                    <Button variant="ghost" size="sm" onClick={() => setEditing(org)}>
                      <Pencil className="mr-2 h-4 w-4" />
                      {t('common.edit')}
                    </Button>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </Card>

      <Dialog open={createOpen} onOpenChange={setCreateOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{t('organizations.new')}</DialogTitle>
            <DialogDescription>{t('organizations.newHint')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-2">
            <Label htmlFor="org-name">{t('organizations.table.name')}</Label>
            <Input id="org-name" value={newName} maxLength={64} onChange={e => setNewName(e.target.value)} />
            {createMut.isError && (
              <p className="text-destructive text-sm">
                {createMut.error instanceof Error ? createMut.error.message : String(createMut.error)}
              </p>
            )}
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setCreateOpen(false)}>
              {t('common.cancel')}
            </Button>
            <Button onClick={() => createMut.mutate(newName)} disabled={createMut.isPending || newName.trim() === ''}>
              {createMut.isPending ? t('common.creating') : t('common.create')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {editing && (
        <OrganizationEditor
          org={editing}
          onClose={() => setEditing(null)}
          onSaved={() => {
            void qc.invalidateQueries({ queryKey: ORGANIZATIONS_QUERY_KEY })
          }}
        />
      )}

      {usageOrg && <OrganizationUsageDialog org={usageOrg} onClose={() => setUsageOrg(null)} />}
    </div>
  )
}

// OrganizationUsageDialog 组织用量（P5，spec §五）：读**聚合桶**的只读报表
// （admin `/organizations/{id}/usage` + `/usage/by-group`）——不读 usage_logs（K15）。
// 窗口天数由 capabilities.max_days 派生（K17：不写死天数；选项生成在 lib/stats-days）。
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
  const [days, setDays] = useState(30)
  useEffect(() => {
    if (capsQ.data) setDays(prev => clampStatsDays(prev, maxDays))
  }, [capsQ.data, maxDays])
  const usageQ = useQuery({
    queryKey: ['organizations', org.ID, 'usage', { days }],
    queryFn: () => api.getOrganizationUsage(org.ID, { days }),
    enabled: capsQ.isSuccess,
  })
  // K17 错误路径闭环：capabilities 还没到/缓存过期时仍可能发出超限请求；服务端
  // 400 回带 max_days ⇒ 据此收敛选择器（错误照常展示，不静默裁剪）。
  useEffect(() => {
    const errMaxDays = maxDaysFromError(usageQ.error)
    if (errMaxDays !== undefined) setDays(prev => clampStatsDays(prev, errMaxDays))
  }, [usageQ.error])
  // 默认模式：按组窗口汇总（≤100 行）。
  const groupQ = useQuery({
    queryKey: ['organizations', org.ID, 'usage', 'by-group', { days }],
    queryFn: () => api.getOrganizationUsageByGroup(org.ID, { days }),
    enabled: capsQ.isSuccess,
  })
  useEffect(() => {
    const errMaxDays = maxDaysFromError(groupQ.error)
    if (errMaxDays !== undefined) setDays(prev => clampStatsDays(prev, errMaxDays))
  }, [groupQ.error])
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

function OrganizationEditor({
  org,
  onClose,
  onSaved,
}: {
  org: Organization
  onClose: () => void
  onSaved: () => void
}) {
  const { t } = useTranslation()
  const detail = useQuery({
    queryKey: ['organizations', org.ID],
    queryFn: () => api.getOrganization(org.ID),
  })

  const [draft, setDraft] = useState<OrganizationDetailDraft | null>(null)
  const [confirmOpen, setConfirmOpen] = useState(false)

  // 预填只做一次（useEffect，不在 render 期写状态）：详情到手 → 草稿；失败重试或
  // 后台 revalidate 都不覆盖用户编辑。draft === null 是「未就绪」的唯一判据；
  // 投影/加载失败判据在 @/lib/org-draft（node:test 覆盖，X7）。
  useEffect(() => {
    if (draft !== null) return
    const next = draftFromDetail(detail.data)
    if (next !== null) setDraft(next)
  }, [detail.data, draft])

  // 加载失败（或详情缺失）= 禁止编辑/保存：绝不用空数组兜底——那会在保存时把
  // 该组织的成员与授予整体清空（数据丢失）。
  const loadFailed = detail.isError
  const ready = isOrgDraftReady(draft, loadFailed)

  const saveMut = useMutation({
    // 一次确认 = 三次写，但**顺序执行、失败即中止**（后端无跨端点事务）：
    // 每步失败都包上步骤名，让用户知道停在哪一步、哪些还没写。
    mutationFn: async (d: OrganizationDetailDraft) => {
      const uids = parseIDList(d.memberText)
      const owner = Number(d.ownerText)
      await runOrgSaveSequence([
        {
          label: t('organizations.stepOrganization'),
          run: () => api.patchOrganization(org.ID, { name: d.name, status: d.status as OrganizationPatchStatus }),
        },
        {
          label: t('organizations.stepMembers'),
          run: () => api.setOrganizationMembers(org.ID, { owner_user_id: owner, user_ids: uids }),
        },
        {
          label: t('organizations.stepAssignments'),
          run: () => api.setOrganizationGroupAssignments(org.ID, { group_assignments: bodyFromAssignments(d.assignments) }),
        },
      ])
    },
    onSuccess: () => {
      toast.add({ title: t('organizations.saved'), type: 'success' })
      setConfirmOpen(false)
      onSaved()
      onClose()
    },
    onError: (err: unknown) => {
      const message = err instanceof Error ? err.message : String(err)
      toast.add({ title: t('organizations.saveFailed'), description: message, type: 'error' })
    },
  })

  const update = (patch: Partial<OrganizationDetailDraft>) => {
    setDraft(prev => (prev === null ? prev : { ...prev, ...patch }))
  }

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

            <div className="space-y-2">
              <Label htmlFor="org-owner">{t('organizations.owner')}</Label>
              <Input
                id="org-owner"
                inputMode="numeric"
                value={draft.ownerText}
                onChange={e => update({ ownerText: e.target.value })}
              />
              <p className="text-muted-foreground text-xs">{t('organizations.ownerHint')}</p>
            </div>

            <div className="space-y-2">
              <Label htmlFor="org-members">{t('organizations.members')}</Label>
              <Input
                id="org-members"
                value={draft.memberText}
                onChange={e => update({ memberText: e.target.value })}
              />
              <p className="text-muted-foreground text-xs">{t('organizations.membersHint')}</p>
            </div>

            <div className="space-y-2">
              <div className="flex items-center justify-between">
                <Label>{t('organizations.assignments')}</Label>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={() => update({ assignments: [...draft.assignments, { groupId: '', multiplier: '' }] })}
                >
                  <Plus className="mr-2 h-4 w-4" />
                  {t('organizations.addAssignment')}
                </Button>
              </div>
              {draft.assignments.length === 0 ? (
                <p className="text-muted-foreground text-xs">{t('organizations.assignmentsEmpty')}</p>
              ) : (
                <div className="space-y-2">
                  {draft.assignments.map((row, idx) => (
                    <div key={`${row.groupId}-${idx}`} className="flex items-end gap-2">
                      <div className="w-32 space-y-1">
                        <Label className="text-xs">{t('organizations.groupId')}</Label>
                        <Input
                          inputMode="numeric"
                          value={row.groupId}
                          onChange={e => {
                            const next = draft.assignments.slice()
                            next[idx] = { ...row, groupId: e.target.value }
                            update({ assignments: next })
                          }}
                        />
                      </div>
                      <div className="w-32 space-y-1">
                        <Label className="text-xs">{t('organizations.multiplier')}</Label>
                        <Input
                          value={row.multiplier}
                          placeholder={t('organizations.multiplierPlaceholder')}
                          onChange={e => {
                            const next = draft.assignments.slice()
                            next[idx] = { ...row, multiplier: e.target.value }
                            update({ assignments: next })
                          }}
                        />
                      </div>
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        onClick={() => update({ assignments: draft.assignments.filter((_, i) => i !== idx) })}
                      >
                        <X className="h-4 w-4" />
                      </Button>
                    </div>
                  ))}
                </div>
              )}
              <p className="text-muted-foreground text-xs">{t('organizations.assignmentsHint')}</p>
            </div>
          </fieldset>
        )}

        {saveMut.isError && (
          <p className="text-destructive text-sm">
            {saveMut.error instanceof Error ? saveMut.error.message : String(saveMut.error)}
          </p>
        )}

        <DialogFooter>
          <Button variant="outline" onClick={onClose}>
            {t('common.cancel')}
          </Button>
          <Button
            onClick={() => setConfirmOpen(true)}
            disabled={draft === null || !ready || saveMut.isPending || draft.name.trim() === ''}
          >
            {saveMut.isPending ? t('common.saving') : t('common.saveChanges')}
          </Button>
        </DialogFooter>
      </DialogContent>

      {/* 三连写合成一次确认：明确告知「顺序执行 + 失败即中止 + 替换式语义」。 */}
      <Dialog open={confirmOpen} onOpenChange={setConfirmOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{t('organizations.saveConfirmTitle')}</DialogTitle>
            <DialogDescription>{t('organizations.saveConfirmHint')}</DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setConfirmOpen(false)} disabled={saveMut.isPending}>
              {t('common.cancel')}
            </Button>
            <Button onClick={() => draft && saveMut.mutate(draft)} disabled={saveMut.isPending}>
              {saveMut.isPending ? t('common.saving') : t('common.save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </Dialog>
  )
}

