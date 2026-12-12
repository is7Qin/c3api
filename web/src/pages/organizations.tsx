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

import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Building2, Pencil, Plus, X } from 'lucide-react'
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
import type { components } from '@/lib/api/schema'

type OrganizationPatchStatus = NonNullable<components['schemas']['OrganizationPatch']['status']>
type Organization = components['schemas']['Organization']

// assignmentDraft 授予行草稿：group_id 与倍率都按文本编辑（前端只做拆分/拼接，
// 业务校验在 service：组必须存在、倍率 0..10）。
type assignmentDraft = { groupId: string; multiplier: string }

const ORGANIZATIONS_QUERY_KEY = ['organizations'] as const

// parseIDList 逗号/空白分隔的 id 文本 → 去重后的 id 数组（空文本 = 空数组）。
const parseIDList = (text: string): number[] => {
  const out: number[] = []
  const seen = new Set<number>()
  for (const part of text.split(/[\s,]+/)) {
    if (!part) continue
    const id = Number(part)
    if (!Number.isFinite(id) || id <= 0 || seen.has(id)) continue
    seen.add(id)
    out.push(id)
  }
  return out
}

// draftFromAssignments 已持久化的授予 → 草稿（null 倍率 = 授予但不改价 → 空文本）。
const draftFromAssignments = (rows: components['schemas']['OrganizationGroupAssignment'][]): assignmentDraft[] =>
  rows.map(row => ({
    groupId: String(row.group_id),
    multiplier: row.price_multiplier === null || row.price_multiplier === undefined ? '' : String(row.price_multiplier),
  }))

// bodyFromAssignments 草稿 → 提交体：非法行（group_id 非正整数）直接丢弃（与后端
// 「非法 group_id ⇒ 400」相比这里只是避免明显的手误；权威校验仍在服务端）。
const bodyFromAssignments = (drafts: assignmentDraft[]): components['schemas']['OrganizationGroupAssignment'][] => {
  const out: components['schemas']['OrganizationGroupAssignment'][] = []
  const seen = new Set<number>()
  for (const d of drafts) {
    const id = Number(d.groupId)
    if (!Number.isFinite(id) || id <= 0 || seen.has(id)) continue
    seen.add(id)
    const trimmed = d.multiplier.trim()
    out.push({ group_id: id, price_multiplier: trimmed === '' ? null : Number(trimmed) })
  }
  return out
}

export default function Organizations() {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const [createOpen, setCreateOpen] = useState(false)
  const [newName, setNewName] = useState('')
  const [editing, setEditing] = useState<Organization | null>(null)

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
    </div>
  )
}

// OrganizationDetailDraft 编辑器状态：组织字段 + 成员/授予的**文本草稿**。
// 只有详情加载成功后才存在（null = 未就绪 ⇒ 禁止编辑/保存）。
type OrganizationDetailDraft = {
  name: string
  status: Organization['Status']
  ownerText: string
  memberText: string
  assignments: assignmentDraft[]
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
  // 后台 revalidate 都不覆盖用户编辑。draft === null 是「未就绪」的唯一判据。
  useEffect(() => {
    if (draft !== null || !detail.data) return
    const data = detail.data
    const owner = data.members.find(m => m.role === 'owner' && m.status === 'active')
    const members = data.members.filter(m => m.status === 'active').map(m => m.user_id)
    setDraft({
      name: data.organization.Name,
      status: data.organization.Status,
      ownerText: owner ? String(owner.user_id) : '',
      memberText: members.join(', '),
      assignments: draftFromAssignments(data.group_assignments),
    })
  }, [detail.data, draft])

  // 加载失败（或详情缺失）= 禁止编辑/保存：绝不用空数组兜底——那会在保存时把
  // 该组织的成员与授予整体清空（数据丢失）。
  const loadFailed = detail.isError
  const ready = draft !== null && !loadFailed

  const saveMut = useMutation({
    // 一次确认 = 三次写，但**顺序执行、失败即中止**（后端无跨端点事务）：
    // 每步失败都包上步骤名，让用户知道停在哪一步、哪些还没写。
    mutationFn: async (d: OrganizationDetailDraft) => {
      const uids = parseIDList(d.memberText)
      const owner = Number(d.ownerText)
      await runOrgSaveStep(t('organizations.stepOrganization'), () =>
        api.patchOrganization(org.ID, { name: d.name, status: d.status as OrganizationPatchStatus }),
      )
      await runOrgSaveStep(t('organizations.stepMembers'), () =>
        api.setOrganizationMembers(org.ID, { owner_user_id: owner, user_ids: uids }),
      )
      await runOrgSaveStep(t('organizations.stepAssignments'), () =>
        api.setOrganizationGroupAssignments(org.ID, { group_assignments: bodyFromAssignments(d.assignments) }),
      )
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
        ) : !ready ? (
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
            disabled={!ready || saveMut.isPending || draft.name.trim() === ''}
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

// runOrgSaveStep 给三连写的每一步加步骤名（失败即中止，错误里带「停在哪一步」）。
async function runOrgSaveStep<T>(label: string, fn: () => Promise<T>): Promise<T> {
  try {
    return await fn()
  } catch (err) {
    const message = err instanceof Error ? err.message : String(err)
    throw new Error(`${label}: ${message}`)
  }
}
