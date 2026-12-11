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

import { useState } from 'react'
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
  const [editing, setEditing] = useState<OrganizationDetailDraft | null>(null)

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
                    <Button
                      variant="ghost"
                      size="sm"
                      onClick={() => setEditing({ id: org.ID, name: org.Name, status: org.Status, ownerText: '', memberText: '', assignments: [] })}
                    >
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
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setCreateOpen(false)}>
              {t('common.cancel')}
            </Button>
            <Button onClick={() => createMut.mutate(newName)} disabled={createMut.isPending || newName.trim() === ''}>
              {t('common.create')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {editing && (
        <OrganizationEditor
          state={editing}
          onChange={setEditing}
          onClose={() => setEditing(null)}
          onSaved={() => {
            void qc.invalidateQueries({ queryKey: ORGANIZATIONS_QUERY_KEY })
          }}
        />
      )}
    </div>
  )
}

// OrganizationDetailDraft 编辑器状态：组织字段 + 成员/授予的**文本草稿**
// （打开时由 GET /organizations/{id} 填充——替换式的读面与写面是同一份形状）。
type OrganizationDetailDraft = {
  id: number
  name: string
  status: components['schemas']['Organization']['Status']
  ownerText: string
  memberText: string
  assignments: assignmentDraft[]
}

function OrganizationEditor({
  state,
  onChange,
  onClose,
  onSaved,
}: {
  state: OrganizationDetailDraft
  onChange: (next: OrganizationDetailDraft) => void
  onClose: () => void
  onSaved: () => void
}) {
  const { t } = useTranslation()
  const detail = useQuery({
    queryKey: ['organizations', state.id],
    queryFn: () => api.getOrganization(state.id),
  })

  // 打开时用详情预填充草稿（只做一次：detail.data 变化后不再覆盖用户编辑）。
  const [prefilled, setPrefilled] = useState(false)
  if (detail.data && !prefilled) {
    const owner = detail.data.members.find(m => m.role === 'owner' && m.status === 'active')
    const members = detail.data.members.filter(m => m.status === 'active').map(m => m.user_id)
    setPrefilled(true)
    onChange({
      ...state,
      name: detail.data.organization.Name,
      status: detail.data.organization.Status,
      ownerText: owner ? String(owner.user_id) : '',
      memberText: members.join(', '),
      assignments: draftFromAssignments(detail.data.group_assignments),
    })
  }

  const saveMut = useMutation({
    mutationFn: async (draft: OrganizationDetailDraft) => {
      const uids = parseIDList(draft.memberText)
      const owner = Number(draft.ownerText)
      await api.patchOrganization(draft.id, { name: draft.name, status: draft.status as OrganizationPatchStatus })
      await api.setOrganizationMembers(draft.id, { owner_user_id: owner, user_ids: uids })
      await api.setOrganizationGroupAssignments(draft.id, { group_assignments: bodyFromAssignments(draft.assignments) })
    },
    onSuccess: () => {
      toast.add({ title: t('organizations.saved'), type: 'success' })
      onSaved()
      onClose()
    },
  })

  return (
    <Dialog open onOpenChange={open => !open && onClose()}>
      <DialogContent className="max-w-2xl">
        <DialogHeader>
          <DialogTitle>
            {t('organizations.editorTitle')} #{state.id}
          </DialogTitle>
          <DialogDescription>{t('organizations.editorHint')}</DialogDescription>
        </DialogHeader>

        <div className="space-y-4">
          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-2">
              <Label htmlFor="org-edit-name">{t('organizations.table.name')}</Label>
              <Input
                id="org-edit-name"
                value={state.name}
                maxLength={64}
                onChange={e => onChange({ ...state, name: e.target.value })}
              />
            </div>
            <div className="space-y-2">
              <Label>{t('organizations.table.status')}</Label>
              <Select
                value={state.status}
                items={{
                  active: t('organizations.status.active'),
                  disabled: t('organizations.status.disabled'),
                }}
                onValueChange={value => onChange({ ...state, status: value as OrganizationDetailDraft['status'] })}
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
              value={state.ownerText}
              onChange={e => onChange({ ...state, ownerText: e.target.value })}
            />
            <p className="text-muted-foreground text-xs">{t('organizations.ownerHint')}</p>
          </div>

          <div className="space-y-2">
            <Label htmlFor="org-members">{t('organizations.members')}</Label>
            <Input
              id="org-members"
              value={state.memberText}
              onChange={e => onChange({ ...state, memberText: e.target.value })}
            />
            <p className="text-muted-foreground text-xs">{t('organizations.membersHint')}</p>
          </div>

          <div className="space-y-2">
            <div className="flex items-center justify-between">
              <Label>{t('organizations.assignments')}</Label>
              <Button
                variant="outline"
                size="sm"
                onClick={() => onChange({ ...state, assignments: [...state.assignments, { groupId: '', multiplier: '' }] })}
              >
                <Plus className="mr-2 h-4 w-4" />
                {t('organizations.addAssignment')}
              </Button>
            </div>
            {state.assignments.length === 0 ? (
              <p className="text-muted-foreground text-xs">{t('organizations.assignmentsEmpty')}</p>
            ) : (
              <div className="space-y-2">
                {state.assignments.map((row, idx) => (
                  <div key={`${row.groupId}-${idx}`} className="flex items-end gap-2">
                    <div className="w-32 space-y-1">
                      <Label className="text-xs">{t('organizations.groupId')}</Label>
                      <Input
                        inputMode="numeric"
                        value={row.groupId}
                        onChange={e => {
                          const next = state.assignments.slice()
                          next[idx] = { ...row, groupId: e.target.value }
                          onChange({ ...state, assignments: next })
                        }}
                      />
                    </div>
                    <div className="w-32 space-y-1">
                      <Label className="text-xs">{t('organizations.multiplier')}</Label>
                      <Input
                        value={row.multiplier}
                        placeholder={t('organizations.multiplierPlaceholder')}
                        onChange={e => {
                          const next = state.assignments.slice()
                          next[idx] = { ...row, multiplier: e.target.value }
                          onChange({ ...state, assignments: next })
                        }}
                      />
                    </div>
                    <Button
                      variant="ghost"
                      size="sm"
                      onClick={() => onChange({ ...state, assignments: state.assignments.filter((_, i) => i !== idx) })}
                    >
                      <X className="h-4 w-4" />
                    </Button>
                  </div>
                ))}
              </div>
            )}
            <p className="text-muted-foreground text-xs">{t('organizations.assignmentsHint')}</p>
          </div>
        </div>

        <DialogFooter>
          <Button variant="outline" onClick={onClose}>
            {t('common.cancel')}
          </Button>
          <Button onClick={() => saveMut.mutate(state)} disabled={saveMut.isPending}>
            {t('common.saveChanges')}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
