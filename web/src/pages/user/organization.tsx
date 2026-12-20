// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 用户端「组织」页（/user/organization）：成员面 + **owner 管理面**
// （spec 2026-12-12 §9.3 / org-admin-completeness S6）。
//
//   - **成员卡**：自己的付款开关事实 + **额度进度条**（`已用 / 上限`；`limit==0` 显示
//     unlimited；超额用危险色 + 超额量）。数据 = `GET /api/user/me/org` 的字段白名单
//     （role/use_org_balance/fallback_personal/spend_limit_millis/spend_used_millis；
//     **没有** org_id、组织余额、其它成员 —— K10）。
//   - **无组织**（/me/org 404）：空态卡 + **自建组织**入口（S1 `POST /api/user/me/org`，
//     创建者成为 owner；每人最多 1 个 —— 已有成员资格时服务端 409，前端如实展示错误）。
//   - **owner 额外**（角色 = owner，且只走 owner 面端点，非 owner 一律 404）：组织卡
//     （改名 Dialog）+ 对账 + 用量（窗口天数由 capabilities 的 max_days 派生 —— K17
//     不写死天数）+ **成员表**（`q` 搜索 + 分页 + 行操作）+ **邀请**（列表/新建/撤回/重发）
//     + **转账**（Dialog）+ **流水** + **审计**。
//   - 非 owner（成员）仍**只见自己的卡**（K10 可见性不变），并多一个**退出组织**入口
//     （S2：仅 `role==='member'` 渲染；owner 不能退出，服务端 409）；退出成功后失效成员
//     资格 ⇒ 页面回落到无组织空态。
//
// 三条容易写错的判据都在 `lib/org-owner.ts`（有 node --test 用例）：
//   ① **转账 `request_key` 换代**：同载荷重试复用、方向/金额/目标/memo 任一变更换新 key
//      （服务端对同键不同交易返回 409，memo 不参与服务端交易匹配）；
//   ② 金额/额度走 `parseQuotaUSD`（单位 int64 精确整数），非法值前端**不发**；
//   ③ ledger/transfers 是 `limit` + `offset` **真分页**（S3.1 起；响应仍是数组、不带
//      total ⇒ 「本页不满 limit」即末页，与审计/成员表同口径，不伪造页码或总数）。
//
// owner 面查询（`/org*` 的 7 个主查询 + TransferDialog 成员候选 `targetQ`）带
// `retry: ownerOrgRetry` + `retryDelay: OWNER_ORG_RETRY_DELAY`：成员资格变更后 auth 快照
// 经 invalidate 去抖 ~200ms 才重载，窗口期内的 owner 面 404 是**瞬态**（S6）。`meQ` 的
// `/me/org` 404 是「无组织」空态、`capsQ` 不是 org 面，两者**不得**带重试。
//
// 进度条形态**不复用** keys.tsx 的纯文本（用户明确要进度条）；组件用
// `components/ui/progress`（@base-ui/react 底座，已装依赖，不是新抽象）。
// 纯逻辑（三态/百分比/剩余/超额）在 `lib/org-budget.ts`，用例在 `org-budget.test.ts`。
//
// 用量面板与「按模型/按分组」表格与**管理台组织用量弹窗共用** `components/org-usage.tsx`
// （同一份数据形状、同一套天数选择器派生逻辑），页面不再各写一份表格；窗口天数状态由
// `lib/stats-window.ts` 的 `useStatsWindow` 统一编排（K17 收敛，S3.6）。
//
// 空态/加载/错误与 logs 页同构（Skeleton / `common.loadFailed` / 空态 Card）。
// **不出现**「自上线起」之类回填提示（K18）。

import { useState } from 'react'
import { useMutation, useQuery, useQueryClient, type UseQueryResult } from '@tanstack/react-query'
import { Building2, Gauge, History, LogOut, Mail, Pencil, Plus, ReceiptText, Scale, Send, Trash2, UserRoundCog, X } from 'lucide-react'
import { useTranslation } from 'react-i18next'

import { ApiError, userApi } from '@/lib/api/client'
import {
  ORG_AUDIT_LIMIT_DEFAULT,
  ORG_LEDGER_LIMIT_DEFAULT,
  ORG_LEDGER_LIMIT_OPTIONS,
  ORG_OWNER_CANDIDATE_LIMIT,
  ORG_ROSTER_LIMIT_DEFAULT,
  ORG_ROSTER_PAGE_SIZES,
  OWNER_ORG_RETRY_DELAY,
  memberFundsBody,
  memberFundsProblem,
  nextTransferKeyState,
  orgAuditActionLabelKey,
  orgLedgerLastPage,
  orgLedgerNextOffset,
  orgLedgerPrevOffset,
  orgLedgerWindow,
  ownerOrgRetry,
  resetTransferKeyState,
  transferBody,
  transferProblem,
  type MemberFundsForm,
  type OrgTransferDirection,
  type TransferDraft,
  type TransferKeyState,
} from '@/lib/org-owner'
import {
  orgBudgetOverspent,
  orgBudgetPercent,
  orgBudgetRemaining,
  orgBudgetState,
} from '@/lib/org-budget'
import { ORG_SEARCH_DEBOUNCE_MS, clampPageWindow } from '@/lib/org-admin'
import { detailPager, FIRST_DETAIL_PAGE } from '@/lib/page-numbers'
import { defaultStatsDays } from '@/lib/stats-days'
import { useStatsWindow } from '@/lib/stats-window'
import { useDebounced } from '@/lib/use-debounced'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { FilterCombobox } from '@/components/filter-combobox'
import { Pagination } from '@/components/pagination'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Progress } from '@/components/ui/progress'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Switch } from '@/components/ui/switch'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { toast } from '@/components/ui/toast'
import { formatDateTime, formatQuotaMillis, quotaMillisToInput } from '@/components/fmt'
import {
  OrgUsageDailyTable,
  OrgUsageGroupTable,
  OrgUsageModelTable,
  OrgUsageSummaryCards,
  StatsDaysSelect,
  TruncationHint,
} from '@/components/org-usage'
import type { components } from '@/lib/api/schema'

type MyOrgMembership = components['schemas']['MyOrgMembership']
type OrgRosterMember = components['schemas']['OrgRosterMember']
type OrgInvite = components['schemas']['OrgInvite']
type OrgAuditLogEntry = components['schemas']['OrgAuditLogEntry']
type OrganizationLedgerEntry = components['schemas']['OrganizationLedgerEntry']

// isNotFound 把「没有组织成员资格」从其它错误里分开（/me/org 的 404 与「不存在」同构）。
function isNotFound(err: unknown): boolean {
  return err instanceof ApiError && err.status === 404
}

// errMsg 统一的错误文本（表单内联展示与 toast 共用）。
const errMsg = (err: unknown): string => (err instanceof Error ? err.message : String(err))

export default function UserOrganization() {
  const { t } = useTranslation()
  const qc = useQueryClient()

  const meQ = useQuery({ queryKey: ['user', 'me', 'org'], queryFn: () => userApi.getMyOrgMembership() })
  const isOwner = meQ.data?.role === 'owner'
  // /me/org 不含组织 ID；复用 owner 摘要区分邀请缓存，不向邀请接口传组织标识。
  const summaryQ = useQuery({
    queryKey: ['user', 'org', 'summary'],
    queryFn: () => userApi.getUserOrgSummary(),
    enabled: meQ.isSuccess && isOwner,
    retry: ownerOrgRetry,
    retryDelay: OWNER_ORG_RETRY_DELAY,
    gcTime: 0,
  })
  const orgID = summaryQ.data?.organization.ID

  // —— 自建组织（无组织时才有入口；成功后 /me/org 与 owner 面全部失效重取）——
  const [createOpen, setCreateOpen] = useState(false)
  const [newOrgName, setNewOrgName] = useState('')
  const createMut = useMutation({
    mutationFn: (name: string) => userApi.createMyOrganization({ name }),
    onSuccess: () => {
      toast.add({ title: t('user.organization.create.created'), type: 'success' })
      setCreateOpen(false)
      setNewOrgName('')
      void qc.invalidateQueries({ queryKey: ['user', 'me', 'org'] })
      void qc.invalidateQueries({ queryKey: ['user', 'org'] })
    },
    onError: (err: unknown) => {
      // 409 = 已有 active 成员资格（每人最多 1 个组织）：服务端唯一判据，前端不预判。
      toast.add({ title: t('user.organization.create.failed'), description: errMsg(err), type: 'error' })
    },
  })
  const openCreate = () => {
    setNewOrgName('')
    createMut.reset()
    setCreateOpen(true)
  }
  const trimmedOrgName = newOrgName.trim()

  const header = (
    <div>
      <h1 className="text-2xl font-semibold tracking-tight">{t('user.organization.title')}</h1>
      <p className="text-sm text-muted-foreground">{t('user.organization.subtitle')}</p>
    </div>
  )

  if (meQ.isLoading) {
    return (
      <div className="mx-auto w-full space-y-6">
        {header}
        <Skeleton className="h-40" />
      </div>
    )
  }

  if (meQ.isError) {
    if (isNotFound(meQ.error)) {
      return (
        <div className="mx-auto w-full space-y-6">
          {header}
          <Card>
            <CardHeader>
              <CardDescription className="flex items-center gap-1.5">
                <Building2 className="size-4" /> {t('user.organization.title')}
              </CardDescription>
              <CardTitle className="text-lg">{t('user.organization.emptyTitle')}</CardTitle>
            </CardHeader>
            <CardContent className="space-y-3">
              <p className="text-sm text-muted-foreground">{t('user.organization.emptyDesc')}</p>
              <Button onClick={openCreate}>
                <Plus /> {t('user.organization.create.button')}
              </Button>
            </CardContent>
          </Card>

          <Dialog open={createOpen} onOpenChange={setCreateOpen}>
            <DialogContent>
              <DialogHeader>
                <DialogTitle>{t('user.organization.create.title')}</DialogTitle>
                <DialogDescription>{t('user.organization.create.desc')}</DialogDescription>
              </DialogHeader>
              <div className="space-y-2">
                <Label htmlFor="user-org-create-name">{t('user.organization.create.name')}</Label>
                <Input
                  id="user-org-create-name"
                  value={newOrgName}
                  maxLength={64}
                  onChange={e => setNewOrgName(e.target.value)}
                  aria-invalid={trimmedOrgName === '' && newOrgName !== ''}
                />
                <p className="text-muted-foreground text-xs">{t('user.organization.create.hint')}</p>
                {createMut.isError && (
                  <p className="text-sm text-destructive">{errMsg(createMut.error)}</p>
                )}
              </div>
              <DialogFooter>
                <Button variant="outline" onClick={() => setCreateOpen(false)} disabled={createMut.isPending}>
                  {t('common.cancel')}
                </Button>
                <Button
                  onClick={() => createMut.mutate(trimmedOrgName)}
                  disabled={createMut.isPending || trimmedOrgName === ''}
                >
                  {createMut.isPending ? t('common.creating') : t('common.create')}
                </Button>
              </DialogFooter>
            </DialogContent>
          </Dialog>
        </div>
      )
    }
    return (
      <div className="mx-auto w-full space-y-6">
        {header}
        <Alert variant="destructive">
          <AlertTitle>{t('user.common.error')}</AlertTitle>
          <AlertDescription>{errMsg(meQ.error)}</AlertDescription>
        </Alert>
      </div>
    )
  }

  const me = meQ.data
  if (!me) return null

  return (
    <div className="mx-auto w-full space-y-6">
      {header}

      {/* —— 我的成员资格 + 额度进度条（成员可见：只有自己的额度/付款开关）—— */}
      <MemberBudgetCard me={me} />

      {/* —— owner 管理面（成员看不到这些字段，K10）—— */}
      {isOwner && (
        <div className="space-y-6">
          <OwnerOverview summaryQ={summaryQ} />
          <MembersSection />
          {summaryQ.isPending && <Skeleton className="h-40" />}
          {!!orgID && <InvitesSection key={orgID} orgID={orgID} />}
          <LedgerSection />
          <AuditSection />
          <OwnerUsageAndReconciliation />
        </div>
      )}
    </div>
  )
}

// MemberBudgetCard 本人额度卡（进度条；`limit==0` = 不限）+ 普通成员的**退出组织**入口。
function MemberBudgetCard({ me }: { me: MyOrgMembership }) {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const budget = {
    limitMillis: me.spend_limit_millis ?? 0,
    usedMillis: me.spend_used_millis ?? 0,
  }
  const state = orgBudgetState(budget)
  const percent = orgBudgetPercent(budget)
  const remaining = orgBudgetRemaining(budget)

  // 成员自退（S2，identity-only）：危险操作 ⇒ 二次确认（Dialog 里说明后果）。
  // 成功 ⇒ 失效成员资格与 owner 面前缀键 ⇒ 页面回落到「未加入任何组织」空态。
  const [leaveOpen, setLeaveOpen] = useState(false)
  const leaveMut = useMutation({
    mutationFn: () => userApi.leaveMyOrganization(),
    onSuccess: () => {
      toast.add({ title: t('user.organization.leave.done'), type: 'success' })
      setLeaveOpen(false)
      void qc.invalidateQueries({ queryKey: ['user', 'me', 'org'] })
      void qc.invalidateQueries({ queryKey: ['user', 'org'] })
    },
    onError: (err: unknown) => {
      toast.add({ title: t('user.organization.leave.failed'), description: errMsg(err), type: 'error' })
    },
  })

  return (
    <Card>
      <CardHeader>
        <CardDescription className="flex items-center gap-1.5">
          <Gauge className="size-4" /> {t('user.organization.memberCard.title')}
        </CardDescription>
        <CardTitle className="flex items-center gap-2 text-lg">
          <Badge variant="outline">
            {me.role === 'owner' ? t('user.organization.role.owner') : t('user.organization.role.member')}
          </Badge>
          <span className="text-sm font-normal text-muted-foreground">
            {t('user.organization.budget')}
          </span>
        </CardTitle>
      </CardHeader>
      <CardContent className="space-y-3">
        {state === 'unlimited' ? (
          <div className="flex items-baseline gap-2">
            <span className="text-2xl font-semibold tabular-nums">
              {formatQuotaMillis(budget.usedMillis)}
            </span>
            <span className="text-sm text-muted-foreground">/ {t('user.organization.unlimited')}</span>
          </div>
        ) : (
          <>
            <div className="flex items-baseline justify-between gap-2">
              <span className="text-sm tabular-nums text-muted-foreground">
                {t('user.organization.usedOf', {
                  used: formatQuotaMillis(budget.usedMillis),
                  limit: formatQuotaMillis(budget.limitMillis),
                })}
              </span>
              <span className="text-sm tabular-nums text-muted-foreground">
                {state === 'over'
                  ? t('user.organization.overspent', {
                      amount: formatQuotaMillis(orgBudgetOverspent(budget)),
                    })
                  : t('user.organization.remaining', {
                      amount: formatQuotaMillis(remaining ?? 0),
                    })}
              </span>
            </div>
            <Progress
              value={percent ?? 0}
              aria-label={t('user.organization.budget')}
              indicatorClassName={state === 'over' ? 'bg-destructive' : undefined}
            />
            {state === 'over' && (
              <p className="text-xs text-destructive">{t('user.organization.overLimitHint')}</p>
            )}
          </>
        )}

        <div className="flex flex-wrap gap-2 pt-1">
          <Badge variant={me.use_org_balance ? 'default' : 'outline'}>
            {t('user.organization.useOrgBalance')}:{' '}
            {me.use_org_balance ? t('user.organization.on') : t('user.organization.off')}
          </Badge>
          <Badge variant={me.fallback_personal ? 'secondary' : 'outline'}>
            {t('user.organization.fallbackPersonal')}:{' '}
            {me.fallback_personal ? t('user.organization.on') : t('user.organization.off')}
          </Badge>
        </div>

        {/* 退出组织（S2）：**仅普通成员**渲染——owner 不能退出（服务端 409；所有权转让另立单）。
            危险操作 ⇒ 二次确认，文案说明「退出后由个人余额付款、历史保留」。 */}
        {me.role === 'member' && (
          <div className="space-y-2 border-t border-destructive/25 pt-3">
            <Button
              variant="destructive"
              size="sm"
              data-od-id="user-org-leave"
              onClick={() => { leaveMut.reset(); setLeaveOpen(true) }}
            >
              <LogOut /> {t('user.organization.leave.button')}
            </Button>
            <Dialog open={leaveOpen} onOpenChange={o => { if (!o && !leaveMut.isPending) setLeaveOpen(false) }}>
              <DialogContent className="sm:max-w-sm">
                <DialogHeader>
                  <DialogTitle>{t('user.organization.leave.title')}</DialogTitle>
                  <DialogDescription>{t('user.organization.leave.desc')}</DialogDescription>
                </DialogHeader>
                {leaveMut.isError && <p className="text-sm text-destructive">{errMsg(leaveMut.error)}</p>}
                <DialogFooter>
                  <Button variant="outline" onClick={() => setLeaveOpen(false)} disabled={leaveMut.isPending}>
                    {t('common.cancel')}
                  </Button>
                  <Button variant="destructive" data-od-id="user-org-leave-confirm" onClick={() => leaveMut.mutate()} disabled={leaveMut.isPending}>
                    {leaveMut.isPending ? t('common.saving') : t('user.organization.leave.confirm')}
                  </Button>
                </DialogFooter>
              </DialogContent>
            </Dialog>
          </div>
        )}
      </CardContent>
    </Card>
  )
}

// OwnerOverview 组织卡（余额/应收 + 改名 + 转账入口）与对账卡。
function OwnerOverview({ summaryQ }: { summaryQ: UseQueryResult<components['schemas']['OrgOwnerSummary'], unknown> }) {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const reconQ = useQuery({
    queryKey: ['user', 'org', 'reconciliation'],
    queryFn: () => userApi.getUserOrgReconciliation(),
    retry: ownerOrgRetry,
    retryDelay: OWNER_ORG_RETRY_DELAY,
  })

  const [renameOpen, setRenameOpen] = useState(false)
  const [transferOpen, setTransferOpen] = useState(false)
  const [name, setName] = useState('')
  const openRename = () => {
    setName(summaryQ.data?.organization.Name ?? '')
    renameMut.reset()
    setRenameOpen(true)
  }
  const renameMut = useMutation({
    mutationFn: (next: string) => userApi.patchUserOrg({ name: next }),
    onSuccess: () => {
      toast.add({ title: t('user.organization.rename.saved'), type: 'success' })
      setRenameOpen(false)
      void qc.invalidateQueries({ queryKey: ['user', 'org'] })
    },
    onError: (err: unknown) => {
      toast.add({ title: t('user.organization.rename.failed'), description: errMsg(err), type: 'error' })
    },
  })

  return (
    <div className="grid grid-cols-1 gap-5 lg:grid-cols-2">
      <Card>
        <CardHeader>
          <CardDescription className="flex items-center gap-1.5">
            <Building2 className="size-4" /> {t('user.organization.ownerCard.title')}
          </CardDescription>
          <CardTitle className="flex items-center justify-between gap-2 text-lg">
            <span className="min-w-0 truncate">{summaryQ.isError ? '—' : (summaryQ.data?.organization.Name ?? '—')}</span>
            <span className="flex shrink-0 gap-1">
              <Button variant="outline" size="sm" onClick={openRename} disabled={!summaryQ.data}>
                <Pencil /> {t('user.organization.rename.button')}
              </Button>
              <Button size="sm" onClick={() => setTransferOpen(true)} disabled={!summaryQ.data}>
                <Send /> {t('user.organization.transfer.button')}
              </Button>
            </span>
          </CardTitle>
        </CardHeader>
        <CardContent>
          {summaryQ.isError ? (
            <div className="flex flex-wrap items-center gap-2">
              <p role="alert" className="text-sm text-destructive">{errMsg(summaryQ.error)}</p>
              <Button variant="outline" size="sm" onClick={() => summaryQ.refetch()}>{t('common.retry')}</Button>
            </div>
          ) : summaryQ.isLoading ? (
            <Skeleton className="h-12" />
          ) : (
            <div className="grid grid-cols-2 gap-3 text-center">
              <div>
                <div className="text-lg font-semibold tabular-nums">
                  {formatQuotaMillis(summaryQ.data?.wallet.balance ?? 0)}
                </div>
                <div className="text-xs text-muted-foreground">{t('user.organization.balance')}</div>
              </div>
              <div>
                <div className="text-lg font-semibold tabular-nums">
                  {formatQuotaMillis(summaryQ.data?.wallet.receivables ?? 0)}
                </div>
                <div className="text-xs text-muted-foreground">{t('user.organization.receivables')}</div>
              </div>
            </div>
          )}
        </CardContent>
      </Card>

      {/* 对账（R4 恒等式：settled_cost_total == I − O − W + R + WO） */}
      <Card>
        <CardHeader>
          <CardDescription className="flex items-center gap-1.5">
            <Scale className="size-4" /> {t('user.organization.reconciliation.title')}
          </CardDescription>
          <CardTitle className="text-lg">
            {reconQ.isError ? (
              errMsg(reconQ.error)
            ) : reconQ.data ? (
              <Badge variant={reconQ.data.ok ? 'secondary' : 'destructive'}>
                {reconQ.data.ok
                  ? t('user.organization.reconciliation.ok')
                  : t('user.organization.reconciliation.broken', { delta: reconQ.data.delta })}
              </Badge>
            ) : (
              '—'
            )}
          </CardTitle>
        </CardHeader>
        <CardContent>
          {reconQ.data && !reconQ.isError && (
            <p className="text-xs text-muted-foreground">
              {t('user.organization.reconciliation.identity', {
                settled: formatQuotaMillis(reconQ.data.settled_cost_total),
                expected: formatQuotaMillis(reconQ.data.expected),
              })}
            </p>
          )}
        </CardContent>
      </Card>

      {/* 改名 Dialog（owner 只能改 name；status 是管理面 kill switch，org 面没有） */}
      <Dialog open={renameOpen} onOpenChange={setRenameOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{t('user.organization.rename.title')}</DialogTitle>
            <DialogDescription>{t('user.organization.rename.desc')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-2">
            <Label htmlFor="user-org-rename">{t('user.organization.rename.name')}</Label>
            <Input id="user-org-rename" value={name} maxLength={64} onChange={e => setName(e.target.value)} />
            {renameMut.isError && <p className="text-sm text-destructive">{errMsg(renameMut.error)}</p>}
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setRenameOpen(false)} disabled={renameMut.isPending}>
              {t('common.cancel')}
            </Button>
            <Button
              onClick={() => renameMut.mutate(name.trim())}
              disabled={renameMut.isPending || name.trim() === ''}
            >
              {renameMut.isPending ? t('common.saving') : t('common.save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {transferOpen && <TransferDialog onClose={() => setTransferOpen(false)} />}
    </div>
  )
}

// MembersSection 成员表：`q` 搜索（防抖 300ms）+ 分页 + 行操作（资金面编辑/移除）。
function MembersSection() {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const [q, setQ] = useState('')
  const debouncedQ = useDebounced(q, ORG_SEARCH_DEBOUNCE_MS)
  const [limit, setLimit] = useState(ORG_ROSTER_LIMIT_DEFAULT)
  const [offset, setOffset] = useState(0)
  const window = clampPageWindow({ limit, offset, defaultLimit: ORG_ROSTER_LIMIT_DEFAULT })
  const query = debouncedQ.trim()
  const membersQ = useQuery({
    queryKey: ['user', 'org', 'members', { ...window, q: query }],
    queryFn: () => userApi.listUserOrgMembers({ ...window, q: query || undefined }),
    retry: ownerOrgRetry,
    retryDelay: OWNER_ORG_RETRY_DELAY,
  })
  const rows = membersQ.data?.members ?? []

  const [editing, setEditing] = useState<OrgRosterMember | null>(null)
  const [removing, setRemoving] = useState<OrgRosterMember | null>(null)

  const removeMut = useMutation({
    mutationFn: (m: OrgRosterMember) => userApi.removeUserOrgMember(m.user_id),
    onSuccess: () => {
      toast.add({ title: t('user.organization.members.removed'), type: 'success' })
      setRemoving(null)
      void qc.invalidateQueries({ queryKey: ['user', 'org'] })
    },
    onError: (err: unknown) => {
      toast.add({ title: t('user.organization.members.removeFailed'), description: errMsg(err), type: 'error' })
    },
  })

  const changeQ = (v: string) => { setQ(v); setOffset(0) }

  return (
    <Card>
      <CardHeader>
        <CardDescription className="flex items-center gap-1.5">
          <UserRoundCog className="size-4" /> {t('user.organization.members.title')}
        </CardDescription>
        <CardTitle className="flex flex-wrap items-center justify-between gap-2 text-lg">
          <span className="text-sm font-normal text-muted-foreground">
            {t('user.organization.members.count', { count: membersQ.data?.total ?? 0 })}
          </span>
          <div className="flex items-center gap-2">
            <Input
              className="h-8 w-56"
              placeholder={t('user.organization.members.searchPlaceholder')}
              value={q}
              onChange={e => changeQ(e.target.value)}
              aria-label={t('user.organization.members.searchLabel')}
            />
            {q !== '' && (
              <Button variant="ghost" size="icon-sm" title={t('list.reset')} onClick={() => changeQ('')}>
                <X />
              </Button>
            )}
          </div>
        </CardTitle>
      </CardHeader>
      <CardContent className="space-y-3">
        {membersQ.isError ? (
          <p className="text-sm text-destructive">{t('common.loadFailed', { message: errMsg(membersQ.error) })}</p>
        ) : membersQ.isLoading ? (
          <div className="space-y-2">
            {Array.from({ length: 3 }).map((_, i) => <Skeleton key={i} className="h-10" />)}
          </div>
        ) : rows.length === 0 ? (
          <div className="flex flex-col items-center gap-1 py-8 text-sm text-muted-foreground">
            <Building2 className="size-8" />
            <p className="font-medium">{query === '' ? t('user.organization.members.empty') : t('user.organization.members.filterEmpty')}</p>
          </div>
        ) : (
          <>
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t('user.organization.members.col.email')}</TableHead>
                  <TableHead>{t('user.organization.members.col.role')}</TableHead>
                  <TableHead>{t('user.organization.members.col.flags')}</TableHead>
                  <TableHead className="text-right">{t('user.organization.members.col.limit')}</TableHead>
                  <TableHead className="text-right">{t('user.organization.members.col.used')}</TableHead>
                  <TableHead className="text-right">{t('user.organization.members.col.actions')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody className="[&_td]:py-2">
                {rows.map(m => (
                  <TableRow key={m.user_id}>
                    <TableCell className="max-w-56 truncate" title={m.email}>{m.email}</TableCell>
                    <TableCell>
                      <Badge variant="outline">
                        {m.role === 'owner' ? t('user.organization.role.owner') : t('user.organization.role.member')}
                      </Badge>
                    </TableCell>
                    <TableCell className="space-x-1 whitespace-nowrap text-xs">
                      <Badge variant={m.use_org_balance ? 'default' : 'secondary'}>
                        {t('user.organization.members.orgBalanceShort')}
                      </Badge>
                      <Badge variant={m.fallback_personal ? 'default' : 'secondary'}>
                        {t('user.organization.members.fallbackShort')}
                      </Badge>
                    </TableCell>
                    <TableCell className="text-right tabular-nums">
                      {m.spend_limit_millis > 0 ? formatQuotaMillis(m.spend_limit_millis) : t('user.organization.unlimited')}
                    </TableCell>
                    <TableCell className="text-right tabular-nums">{formatQuotaMillis(m.spend_used_millis)}</TableCell>
                    <TableCell className="text-right">
                      <div className="flex justify-end gap-1">
                        <Button
                          variant="ghost"
                          size="icon-sm"
                          title={t('user.organization.members.edit')}
                          onClick={() => setEditing(m)}
                        >
                          <Pencil />
                        </Button>
                        <Button
                          variant="ghost"
                          size="icon-sm"
                          title={t('user.organization.members.remove')}
                          disabled={m.role === 'owner'}
                          onClick={() => { removeMut.reset(); setRemoving(m) }}
                        >
                          <Trash2 />
                        </Button>
                      </div>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
            <Pagination
              total={membersQ.data?.total ?? 0}
              limit={window.limit}
              offset={window.offset}
              onOffsetChange={setOffset}
              onLimitChange={l => { setLimit(l); setOffset(0) }}
              pageSizes={[...ORG_ROSTER_PAGE_SIZES]}
            />
          </>
        )}

        {editing && (
          <MemberFundsDialog
            member={editing}
            onClose={() => setEditing(null)}
            onChanged={() => void qc.invalidateQueries({ queryKey: ['user', 'org'] })}
          />
        )}

        {/* 移除确认（软删：行仍在 status='removed'，历史与在途结算不丢） */}
        <Dialog open={!!removing} onOpenChange={o => { if (!o && !removeMut.isPending) setRemoving(null) }}>
          <DialogContent className="sm:max-w-sm">
            <DialogHeader>
              <DialogTitle>{t('user.organization.members.removeTitle')}</DialogTitle>
              <DialogDescription>
                {t('user.organization.members.removeDesc', { email: removing?.email ?? '' })}
              </DialogDescription>
            </DialogHeader>
            {removeMut.isError && <p className="text-sm text-destructive">{errMsg(removeMut.error)}</p>}
            <DialogFooter>
              <Button variant="outline" onClick={() => setRemoving(null)} disabled={removeMut.isPending}>
                {t('common.cancel')}
              </Button>
              <Button
                variant="destructive"
                onClick={() => removing && removeMut.mutate(removing)}
                disabled={removeMut.isPending}
              >
                {removeMut.isPending ? t('common.saving') : t('user.organization.members.remove')}
              </Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      </CardContent>
    </Card>
  )
}

// MemberFundsDialog 成员资金面：付款开关 + 额度（USD 文本 ↔ 单位 int64）+ 清零已用。
function MemberFundsDialog({
  member,
  onClose,
  onChanged,
}: {
  member: OrgRosterMember
  onClose: () => void
  onChanged: () => void
}) {
  const { t } = useTranslation()
  const [form, setForm] = useState<MemberFundsForm>(() => ({
    useOrgBalance: member.use_org_balance,
    fallbackPersonal: member.fallback_personal,
    limitText: quotaMillisToInput(member.spend_limit_millis),
  }))
  const problem = memberFundsProblem(form)

  const saveMut = useMutation({
    mutationFn: () => userApi.patchUserOrgMember(member.user_id, memberFundsBody(form)),
    onSuccess: () => {
      toast.add({ title: t('user.organization.members.saved'), type: 'success' })
      onChanged()
      onClose()
    },
    onError: (err: unknown) => {
      toast.add({ title: t('user.organization.members.saveFailed'), description: errMsg(err), type: 'error' })
    },
  })

  // 「清零已用」是**危险操作**：二次确认（服务端清 spend_used_millis 并写审计行）。
  const [resetOpen, setResetOpen] = useState(false)
  const resetMut = useMutation({
    mutationFn: () => userApi.resetUserOrgMemberBudget(member.user_id),
    onSuccess: () => {
      toast.add({ title: t('user.organization.members.resetDone'), type: 'success' })
      setResetOpen(false)
      onChanged()
      onClose()
    },
    onError: (err: unknown) => {
      toast.add({ title: t('user.organization.members.resetFailed'), description: errMsg(err), type: 'error' })
    },
  })

  return (
    <Dialog open onOpenChange={o => !o && onClose()}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{t('user.organization.members.editTitle', { email: member.email })}</DialogTitle>
          <DialogDescription>{t('user.organization.members.editDesc')}</DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          <div className="flex items-center justify-between gap-3">
            <Label htmlFor="member-use-org-balance" className="flex-1">{t('user.organization.useOrgBalance')}</Label>
            <Switch
              id="member-use-org-balance"
              checked={form.useOrgBalance}
              onCheckedChange={c => setForm(f => ({ ...f, useOrgBalance: c }))}
            />
          </div>
          <div className="flex items-center justify-between gap-3">
            <Label htmlFor="member-fallback-personal" className="flex-1">{t('user.organization.fallbackPersonal')}</Label>
            <Switch
              id="member-fallback-personal"
              checked={form.fallbackPersonal}
              onCheckedChange={c => setForm(f => ({ ...f, fallbackPersonal: c }))}
            />
          </div>
          <div className="space-y-2">
            <Label htmlFor="member-limit">{t('user.organization.members.limit')}</Label>
            <Input
              id="member-limit"
              inputMode="decimal"
              value={form.limitText}
              aria-invalid={problem !== null}
              onChange={e => setForm(f => ({ ...f, limitText: e.target.value }))}
            />
            <p className="text-muted-foreground text-xs">{t('user.organization.members.limitHint')}</p>
            {problem !== null && <p className="text-sm text-destructive">{t('user.organization.members.limitInvalid')}</p>}
          </div>
          <div className="space-y-2 rounded-md border p-3">
            <div className="flex items-center justify-between gap-2">
              <div>
                <p className="text-sm font-medium">{t('user.organization.members.reset')}</p>
                <p className="text-xs text-muted-foreground">
                  {t('user.organization.members.usedNow', { used: formatQuotaMillis(member.spend_used_millis) })}
                </p>
              </div>
              <Button variant="outline" onClick={() => { resetMut.reset(); setResetOpen(true) }}>
                {t('user.organization.members.reset')}
              </Button>
            </div>
          </div>
          {saveMut.isError && <p className="text-sm text-destructive">{errMsg(saveMut.error)}</p>}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose} disabled={saveMut.isPending}>
            {t('common.cancel')}
          </Button>
          <Button onClick={() => saveMut.mutate()} disabled={saveMut.isPending || problem !== null}>
            {saveMut.isPending ? t('common.saving') : t('common.save')}
          </Button>
        </DialogFooter>

        <Dialog open={resetOpen} onOpenChange={setResetOpen}>
          <DialogContent className="sm:max-w-sm">
            <DialogHeader>
              <DialogTitle>{t('user.organization.members.resetTitle')}</DialogTitle>
              <DialogDescription>
                {t('user.organization.members.resetDesc', { email: member.email })}
              </DialogDescription>
            </DialogHeader>
            {resetMut.isError && <p className="text-sm text-destructive">{errMsg(resetMut.error)}</p>}
            <DialogFooter>
              <Button variant="outline" onClick={() => setResetOpen(false)} disabled={resetMut.isPending}>
                {t('common.cancel')}
              </Button>
              <Button variant="destructive" onClick={() => resetMut.mutate()} disabled={resetMut.isPending}>
                {resetMut.isPending ? t('common.saving') : t('user.organization.members.resetConfirm')}
              </Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      </DialogContent>
    </Dialog>
  )
}

// InvitesSection 邀请：列表 + 新建 + 撤回（确认）+ 重发。
function InvitesSection({ orgID }: { orgID: number }) {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const [invitesPage, setInvitesPage] = useState(FIRST_DETAIL_PAGE)
  const invitesQ = useQuery({
    queryKey: ['user', 'org', 'invites', orgID, invitesPage],
    queryFn: () => userApi.listUserOrgInvites(invitesPage),
    retry: ownerOrgRetry,
    retryDelay: OWNER_ORG_RETRY_DELAY,
    gcTime: 0,
  })
  const invitesPager = detailPager(invitesPage, setInvitesPage, invitesQ)
  const rows = invitesQ.data?.invites ?? []

  const [email, setEmail] = useState('')
  const createMut = useMutation({
    mutationFn: (addr: string) => userApi.createUserOrgInvite({ email: addr }),
    onSuccess: r => {
      toast.add({
        title: r.email_sent ? t('user.organization.invites.created') : t('user.organization.invites.createdNoEmail'),
        type: r.email_sent ? 'success' : 'error',
      })
      setEmail('')
      setInvitesPage(prev => ({ ...prev, offset: 0 }))
      void qc.invalidateQueries({ queryKey: ['user', 'org'] })
    },
    onError: (err: unknown) => {
      toast.add({ title: t('user.organization.invites.createFailed'), description: errMsg(err), type: 'error' })
    },
  })

  const [revoking, setRevoking] = useState<OrgInvite | null>(null)
  const revokeMut = useMutation({
    mutationFn: (inv: OrgInvite) => userApi.revokeUserOrgInvite(inv.id),
    onSuccess: () => {
      toast.add({ title: t('user.organization.invites.revoked'), type: 'success' })
      setRevoking(null)
      void qc.invalidateQueries({ queryKey: ['user', 'org'] })
    },
    onError: (err: unknown) => {
      toast.add({ title: t('user.organization.invites.revokeFailed'), description: errMsg(err), type: 'error' })
    },
  })
  const resendMut = useMutation({
    mutationFn: (inv: OrgInvite) => userApi.resendUserOrgInvite(inv.id),
    onSuccess: r => {
      toast.add({
        title: r.email_sent ? t('user.organization.invites.resent') : t('user.organization.invites.resendNoEmail'),
        type: r.email_sent ? 'success' : 'error',
      })
      void qc.invalidateQueries({ queryKey: ['user', 'org'] })
    },
    onError: (err: unknown) => {
      toast.add({ title: t('user.organization.invites.resendFailed'), description: errMsg(err), type: 'error' })
    },
  })

  const trimmedEmail = email.trim()

  return (
    <Card>
      <CardHeader>
        <CardDescription className="flex items-center gap-1.5">
          <Mail className="size-4" /> {t('user.organization.invites.title')}
        </CardDescription>
        <CardTitle className="text-lg">
          <form
            className="flex flex-wrap items-center gap-2"
            onSubmit={e => {
              e.preventDefault()
              if (trimmedEmail !== '') createMut.mutate(trimmedEmail)
            }}
          >
            <Input
              className="h-8 w-64"
              type="email"
              placeholder={t('user.organization.invites.emailPlaceholder')}
              value={email}
              onChange={e => setEmail(e.target.value)}
              aria-label={t('user.organization.invites.emailPlaceholder')}
            />
            <Button type="submit" size="sm" disabled={createMut.isPending || trimmedEmail === ''}>
              <Plus /> {createMut.isPending ? t('common.creating') : t('user.organization.invites.new')}
            </Button>
          </form>
        </CardTitle>
      </CardHeader>
      <CardContent className="space-y-3">
        {createMut.isError && <p className="text-sm text-destructive">{errMsg(createMut.error)}</p>}
        {invitesQ.isError ? (
          <div className="flex flex-wrap items-center gap-2">
            <p role="alert" className="text-sm text-destructive">{t('common.loadFailed', { message: errMsg(invitesQ.error) })}</p>
            <Button variant="outline" size="sm" onClick={() => invitesQ.refetch()}>{t('common.retry')}</Button>
          </div>
        ) : invitesQ.isPending ? (
          <div className="space-y-2">
            {Array.from({ length: 2 }).map((_, i) => <Skeleton key={i} className="h-9" />)}
          </div>
        ) : rows.length === 0 ? (
          <p className="py-6 text-center text-sm text-muted-foreground">{t('user.organization.invites.empty')}</p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t('user.organization.invites.col.email')}</TableHead>
                <TableHead>{t('user.organization.invites.col.status')}</TableHead>
                <TableHead>{t('user.organization.invites.col.expiresAt')}</TableHead>
                <TableHead className="text-right">{t('user.organization.invites.col.actions')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody className="[&_td]:py-2">
              {rows.map(inv => {
                const pending = inv.status === 'pending'
                return (
                  <TableRow key={inv.id}>
                    <TableCell className="max-w-56 truncate" title={inv.email}>{inv.email}</TableCell>
                    <TableCell>
                      <Badge variant={inv.status === 'accepted' ? 'default' : pending ? 'secondary' : 'outline'}>
                        {t(`user.organization.invites.status.${inv.status}`)}
                      </Badge>
                    </TableCell>
                    <TableCell className="text-xs text-muted-foreground whitespace-nowrap">
                      {formatDateTime(inv.expires_at)}
                    </TableCell>
                    <TableCell className="text-right">
                      <div className="flex justify-end gap-1">
                        <Button
                          variant="ghost"
                          size="sm"
                          disabled={!pending || resendMut.isPending}
                          onClick={() => resendMut.mutate(inv)}
                        >
                          <Send /> {t('user.organization.invites.resend')}
                        </Button>
                        <Button
                          variant="ghost"
                          size="sm"
                          disabled={!pending || revokeMut.isPending}
                          onClick={() => { revokeMut.reset(); setRevoking(inv) }}
                        >
                          <X /> {t('user.organization.invites.revoke')}
                        </Button>
                      </div>
                    </TableCell>
                  </TableRow>
                )
              })}
            </TableBody>
          </Table>
        )}
        {invitesQ.isSuccess && <div className="overflow-x-auto"><Pagination {...invitesPager} /></div>}

        <Dialog open={!!revoking} onOpenChange={o => { if (!o && !revokeMut.isPending) setRevoking(null) }}>
          <DialogContent className="sm:max-w-sm">
            <DialogHeader>
              <DialogTitle>{t('user.organization.invites.revokeTitle')}</DialogTitle>
              <DialogDescription>
                {t('user.organization.invites.revokeDesc', { email: revoking?.email ?? '' })}
              </DialogDescription>
            </DialogHeader>
            {revokeMut.isError && <p className="text-sm text-destructive">{errMsg(revokeMut.error)}</p>}
            <DialogFooter>
              <Button variant="outline" onClick={() => setRevoking(null)} disabled={revokeMut.isPending}>
                {t('common.cancel')}
              </Button>
              <Button variant="destructive" onClick={() => revoking && revokeMut.mutate(revoking)} disabled={revokeMut.isPending}>
                {revokeMut.isPending ? t('common.saving') : t('user.organization.invites.revoke')}
              </Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      </CardContent>
    </Card>
  )
}

// TransferDialog 转账：方向 Select + 金额（parseQuotaUSD）+ out 选 active 成员
// （候选复用 roster 的 `q`）+ memo + **request_key 换代**（唯一判据在 lib/org-owner）。
//
// 失败重试**保持**同一个 keyState（= 复用同一 key，服务端幂等重放）；成功后复位基线
// 并关闭（同一载荷再提交是新转账，不是重试）。
function TransferDialog({ onClose }: { onClose: () => void }) {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const [draft, setDraft] = useState<TransferDraft>({
    direction: 'in',
    amountText: '',
    targetUserId: null,
    memo: '',
  })
  const [keyState, setKeyState] = useState<TransferKeyState>(null)
  const problem = transferProblem(draft)

  // out 的收款人候选：roster 的 `q` 搜索（limit 20；空词 = 首屏成员）。
  const [targetTerm, setTargetTerm] = useState('')
  const [targetOpen, setTargetOpen] = useState(false)
  const debTargetTerm = useDebounced(targetTerm, ORG_SEARCH_DEBOUNCE_MS)
  const targetSearch = debTargetTerm.trim()
  const targetQ = useQuery({
    queryKey: ['user', 'org', 'members', 'picker', { q: targetSearch }],
    queryFn: () => userApi.listUserOrgMembers({ limit: ORG_OWNER_CANDIDATE_LIMIT, q: targetSearch || undefined }),
    enabled: draft.direction === 'out',
    staleTime: 60_000,
    select: r => r.members.flatMap(m => [{ id: m.user_id, label: m.email }]),
    retry: ownerOrgRetry,
    retryDelay: OWNER_ORG_RETRY_DELAY,
  })

  const transferMut = useMutation({
    mutationFn: (body: ReturnType<typeof transferBody>) => userApi.createUserOrgTransfer(body),
    onSuccess: result => {
      toast.add({
        title: result.duplicated
          ? t('user.organization.transfer.duplicated')
          : t('user.organization.transfer.done'),
        type: result.duplicated ? 'error' : 'success',
      })
      // 成功后复位幂等键基线：同载荷再提交必须是新转账（新 key）。
      setKeyState(resetTransferKeyState())
      void qc.invalidateQueries({ queryKey: ['user', 'org'] })
      onClose()
    },
    // 失败保持 keyState：用户点「重试」提交同一载荷 ⇒ 同一 key ⇒ 服务端幂等重放。
    onError: (err: unknown) => {
      toast.add({ title: t('user.organization.transfer.failed'), description: errMsg(err), type: 'error' })
    },
  })

  const submit = () => {
    const next = nextTransferKeyState(keyState, draft, () => crypto.randomUUID())
    setKeyState(next)
    transferMut.mutate(transferBody(draft, (next as { key: string }).key))
  }

  const directionItems = {
    in: t('user.organization.transfer.directionIn'),
    out: t('user.organization.transfer.directionOut'),
  }

  return (
    <Dialog open onOpenChange={o => !o && onClose()}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{t('user.organization.transfer.title')}</DialogTitle>
          <DialogDescription>{t('user.organization.transfer.desc')}</DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          <div className="space-y-2">
            <Label>{t('user.organization.transfer.direction')}</Label>
            <Select
              items={directionItems}
              value={draft.direction}
              onValueChange={v => setDraft(d => ({
                ...d,
                direction: v as OrgTransferDirection,
                // 切到 in 时清掉收款人（in 忽略它，留着会让指纹带上无意义的目标）
                targetUserId: v === 'out' ? d.targetUserId : null,
              }))}
            >
              <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value="in" label={directionItems.in}>{directionItems.in}</SelectItem>
                <SelectItem value="out" label={directionItems.out}>{directionItems.out}</SelectItem>
              </SelectContent>
            </Select>
          </div>

          <div className="space-y-2">
            <Label htmlFor="transfer-amount">{t('user.organization.transfer.amount')}</Label>
            <Input
              id="transfer-amount"
              inputMode="decimal"
              value={draft.amountText}
              aria-invalid={problem?.code === 'amount'}
              onChange={e => setDraft(d => ({ ...d, amountText: e.target.value }))}
            />
            <p className="text-muted-foreground text-xs">{t('user.organization.transfer.amountHint')}</p>
            {problem?.code === 'amount' && (
              <p className="text-sm text-destructive">{t('user.organization.transfer.amountInvalid')}</p>
            )}
          </div>

          {draft.direction === 'out' && (
            <div className="space-y-2">
              <Label htmlFor="transfer-target">{t('user.organization.transfer.target')}</Label>
              <FilterCombobox
                id="transfer-target"
                placeholder={t('user.organization.transfer.targetPlaceholder')}
                value={draft.targetUserId ? String(draft.targetUserId) : ''}
                onSelect={v => {
                  const id = Number(v)
                  setDraft(d => ({ ...d, targetUserId: Number.isInteger(id) && id > 0 ? id : null }))
                }}
                options={targetQ.data ?? []}
                loading={targetQ.isFetching}
                open={targetOpen}
                onOpenChange={setTargetOpen}
                onInputChange={setTargetTerm}
              />
              {problem?.code === 'target' && (
                <p className="text-sm text-destructive">{t('user.organization.transfer.targetRequired')}</p>
              )}
            </div>
          )}

          <div className="space-y-2">
            <Label htmlFor="transfer-memo">{t('user.organization.transfer.memo')}</Label>
            <Input
              id="transfer-memo"
              maxLength={200}
              value={draft.memo}
              onChange={e => setDraft(d => ({ ...d, memo: e.target.value }))}
            />
          </div>

          <p className="text-xs text-muted-foreground">{t('user.organization.transfer.keyHint')}</p>
          {transferMut.isError && <p className="text-sm text-destructive">{errMsg(transferMut.error)}</p>}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose} disabled={transferMut.isPending}>
            {t('common.cancel')}
          </Button>
          <Button onClick={submit} disabled={transferMut.isPending || problem !== null}>
            {transferMut.isPending ? t('user.organization.transfer.submitting') : t('user.organization.transfer.submit')}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// LedgerSection 组织资金台账（**真分页**：S3.1 起 `/user/org/ledger` 支持 `limit` + `offset`）。
// 响应仍是数组、**不带 total** ⇒ 与审计同口径「本页不满 limit 即末页」，不伪造页码或总数；
// offset 装配与末页判据在 `lib/org-owner.ts`（A5 的 `node --test` 断言面）。
function LedgerSection() {
  const { t } = useTranslation()
  const [limit, setLimit] = useState(ORG_LEDGER_LIMIT_DEFAULT)
  const [offset, setOffset] = useState(0)
  const window = orgLedgerWindow({ limit, offset })
  const ledgerQ = useQuery({
    queryKey: ['user', 'org', 'ledger', window],
    queryFn: () => userApi.getUserOrgLedger(window),
    retry: ownerOrgRetry,
    retryDelay: OWNER_ORG_RETRY_DELAY,
  })
  const rows = ledgerQ.data?.entries ?? []
  // 末页信号：本页行数 < limit（没有 total 可用，这是服务端契约给出的唯一判据）。
  const lastPage = orgLedgerLastPage(rows.length, window.limit)
  const page = Math.floor(window.offset / window.limit) + 1
  const limitItems = Object.fromEntries(
    ORG_LEDGER_LIMIT_OPTIONS.map(n => [String(n), t('user.organization.ledger.pageSizeOption', { count: n })]),
  )
  // 类型表用**字面量键**（typed i18n 只接受已知 key 或字面量联合，动态模板会 tsc 报错）。
  const kindItems: Record<string, string> = {
    admin_credit: t('user.organization.ledger.kind.admin_credit'),
    admin_debit: t('user.organization.ledger.kind.admin_debit'),
    write_off: t('user.organization.ledger.kind.write_off'),
    transfer_in: t('user.organization.ledger.kind.transfer_in'),
    transfer_out: t('user.organization.ledger.kind.transfer_out'),
    settle_arrears: t('user.organization.ledger.kind.settle_arrears'),
    budget_reset: t('user.organization.ledger.kind.budget_reset'),
  }

  return (
    <Card>
      <CardHeader>
        <CardDescription className="flex items-center gap-1.5">
          <History className="size-4" /> {t('user.organization.ledger.title')}
        </CardDescription>
        <CardTitle className="flex flex-wrap items-center justify-between gap-2 text-lg">
          <span className="text-sm font-normal text-muted-foreground">{t('user.organization.ledger.hint')}</span>
          <Select items={limitItems} value={String(window.limit)} onValueChange={v => { setLimit(Number(v)); setOffset(0) }}>
            <SelectTrigger size="sm" aria-label={t('user.organization.ledger.pageSize')}>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {ORG_LEDGER_LIMIT_OPTIONS.map(n => (
                <SelectItem key={n} value={String(n)} label={limitItems[String(n)]}>
                  {limitItems[String(n)]}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </CardTitle>
      </CardHeader>
      <CardContent>
        {ledgerQ.isError ? (
          <p className="text-sm text-destructive">{t('common.loadFailed', { message: errMsg(ledgerQ.error) })}</p>
        ) : ledgerQ.isLoading ? (
          <div className="space-y-2">
            {Array.from({ length: 3 }).map((_, i) => <Skeleton key={i} className="h-9" />)}
          </div>
        ) : rows.length === 0 ? (
          <p className="py-6 text-center text-sm text-muted-foreground">
            {window.offset === 0 ? t('user.organization.ledger.empty') : t('user.organization.ledger.endOfList')}
          </p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t('user.organization.ledger.col.createdAt')}</TableHead>
                <TableHead>{t('user.organization.ledger.col.kind')}</TableHead>
                <TableHead className="text-right">{t('user.organization.ledger.col.amount')}</TableHead>
                <TableHead className="text-right">{t('user.organization.ledger.col.balance')}</TableHead>
                <TableHead className="text-right">{t('user.organization.ledger.col.receivables')}</TableHead>
                <TableHead>{t('user.organization.ledger.col.memo')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody className="[&_td]:py-2">
              {rows.map((e: OrganizationLedgerEntry) => (
                <TableRow key={e.id}>
                  <TableCell className="text-xs text-muted-foreground whitespace-nowrap">{formatDateTime(e.created_at)}</TableCell>
                  <TableCell><Badge variant="outline">{kindItems[e.kind] ?? e.kind}</Badge></TableCell>
                  <TableCell className="text-right tabular-nums">{formatQuotaMillis(e.amount)}</TableCell>
                  <TableCell className="text-right tabular-nums">{formatQuotaMillis(e.balance_after)}</TableCell>
                  <TableCell className="text-right tabular-nums">{formatQuotaMillis(e.receivables_after)}</TableCell>
                  <TableCell className="max-w-48 truncate text-xs" title={e.memo ?? ''}>{e.memo ?? '—'}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
        <div className="flex items-center justify-between gap-2 pt-2 text-sm text-muted-foreground">
          <span className="tabular-nums">{t('user.organization.ledger.page', { page })}</span>
          <div className="flex gap-2">
            <Button
              variant="outline"
              size="sm"
              disabled={window.offset === 0}
              onClick={() => setOffset(orgLedgerPrevOffset(window.offset, window.limit))}
            >
              {t('list.prev')}
            </Button>
            <Button
              variant="outline"
              size="sm"
              disabled={lastPage}
              onClick={() => setOffset(orgLedgerNextOffset(window.offset, window.limit))}
            >
              {t('list.next')}
            </Button>
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

// AuditSection 审计表（真分页：`limit` + `offset`；响应**不带 total** ⇒ 「本页不满 limit
// 即为末页」，翻页按钮据此禁用，不伪造总数）。
function AuditSection() {
  const { t } = useTranslation()
  const [offset, setOffset] = useState(0)
  const window = clampPageWindow({ limit: ORG_AUDIT_LIMIT_DEFAULT, offset, defaultLimit: ORG_AUDIT_LIMIT_DEFAULT })
  const auditQ = useQuery({
    queryKey: ['user', 'org', 'audit', window],
    queryFn: () => userApi.getUserOrgAudit(window),
    retry: ownerOrgRetry,
    retryDelay: OWNER_ORG_RETRY_DELAY,
  })
  const rows = auditQ.data?.entries ?? []
  // 末页信号：本页行数 < limit（没有 total 可用，这是服务端契约给出的唯一判据）。
  const lastPage = rows.length < window.limit
  const page = Math.floor(window.offset / window.limit) + 1

  return (
    <Card>
      <CardHeader>
        <CardDescription className="flex items-center gap-1.5">
          <ReceiptText className="size-4" /> {t('user.organization.audit.title')}
        </CardDescription>
        <CardTitle className="text-sm font-normal text-muted-foreground">
          {t('user.organization.audit.hint')}
        </CardTitle>
      </CardHeader>
      <CardContent>
        {auditQ.isError ? (
          <p className="text-sm text-destructive">{t('common.loadFailed', { message: errMsg(auditQ.error) })}</p>
        ) : auditQ.isLoading ? (
          <div className="space-y-2">
            {Array.from({ length: 3 }).map((_, i) => <Skeleton key={i} className="h-9" />)}
          </div>
        ) : rows.length === 0 ? (
          <p className="py-6 text-center text-sm text-muted-foreground">
            {window.offset === 0 ? t('user.organization.audit.empty') : t('user.organization.audit.endOfList')}
          </p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t('user.organization.audit.col.createdAt')}</TableHead>
                <TableHead>{t('user.organization.audit.col.action')}</TableHead>
                <TableHead>{t('user.organization.audit.col.actor')}</TableHead>
                <TableHead>{t('user.organization.audit.col.target')}</TableHead>
                <TableHead className="text-right">{t('user.organization.audit.col.prevAmount')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody className="[&_td]:py-2">
              {rows.map((e: OrgAuditLogEntry) => (
                <TableRow key={e.id}>
                  <TableCell className="text-xs text-muted-foreground whitespace-nowrap">{formatDateTime(e.created_at)}</TableCell>
                  <TableCell>
                    <Badge variant="outline">{t(orgAuditActionLabelKey(e.action))}</Badge>
                    {!isKnownAuditAction(e.action) && (
                      <span className="ml-1 font-mono text-xs text-muted-foreground">{e.action}</span>
                    )}
                  </TableCell>
                  <TableCell className="font-mono text-xs tabular-nums">#{e.actor_id}</TableCell>
                  <TableCell className="font-mono text-xs tabular-nums">
                    {e.target_user_id == null ? '—' : `#${e.target_user_id}`}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
                    {e.prev_amount == null ? '—' : formatQuotaMillis(e.prev_amount)}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
        <div className="flex items-center justify-between gap-2 pt-2 text-sm text-muted-foreground">
          <span className="tabular-nums">{t('user.organization.audit.page', { page })}</span>
          <div className="flex gap-2">
            <Button
              variant="outline"
              size="sm"
              disabled={window.offset === 0}
              onClick={() => setOffset(Math.max(0, window.offset - window.limit))}
            >
              {t('list.prev')}
            </Button>
            <Button
              variant="outline"
              size="sm"
              disabled={lastPage}
              onClick={() => setOffset(window.offset + window.limit)}
            >
              {t('list.next')}
            </Button>
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

// isKnownAuditAction 未知动作仍照常渲染（`other` + 原文），**不是错误**：词表在 Go 里，
// 未来新增动作不应让旧前端崩。
function isKnownAuditAction(action: string): boolean {
  return orgAuditActionLabelKey(action) !== 'user.organization.audit.action.other'
}

// OwnerUsageAndReconciliation 用量（聚合桶读面；窗口天数由 capabilities.max_days 派生，
// K17 不写死天数）与对账卡。
function OwnerUsageAndReconciliation() {
  const { t } = useTranslation()
  const capsQ = useQuery({
    queryKey: ['user', 'stats', 'capabilities'],
    queryFn: () => userApi.getMyStatsCapabilities(),
  })
  const maxDays = capsQ.data?.max_days ?? 0
  // K17 窗口天数（唯一实现在 `@/lib/stats-window`）：caps → clamp → 查询错误回带 clamp。
  // 查询键依赖 days、错误又回灌同一个 hook ⇒ 错误以取值函数传入（effect 内、query 建立后求值）。
  const [usageDays, setUsageDays] = useStatsWindow(defaultStatsDays(0), capsQ.data, () => usageQ.error)
  const usageQ = useQuery({
    queryKey: ['user', 'org', 'usage', { days: usageDays }],
    queryFn: () => userApi.getUserOrgUsage({ days: usageDays }),
    enabled: capsQ.isSuccess,
    retry: ownerOrgRetry,
    retryDelay: OWNER_ORG_RETRY_DELAY,
  })

  return (
    <Card>
      <CardHeader>
        <CardDescription className="flex items-center gap-1.5">
          <ReceiptText className="size-4" /> {t('orgUsage.title')}
        </CardDescription>
        <CardTitle className="flex flex-wrap items-center justify-between gap-2 text-lg">
          <span className="text-sm font-normal text-muted-foreground">
            {usageQ.isError
              ? errMsg(usageQ.error)
              : usageQ.data
                ? t('orgUsage.windowDays', { days: usageQ.data.days })
                : '—'}
          </span>
          <StatsDaysSelect maxDays={maxDays} days={usageDays} onChange={setUsageDays} />
        </CardTitle>
      </CardHeader>
      <CardContent className="space-y-5">
        {usageQ.data && !usageQ.isError && (
          <>
            <OrgUsageSummaryCards report={usageQ.data} />
            <div>
              <h3 className="mb-2 text-sm font-medium">{t('orgUsage.daily')}</h3>
              <OrgUsageDailyTable daily={usageQ.data.daily} />
            </div>
            <div className="grid grid-cols-1 gap-5 xl:grid-cols-2">
              <div>
                <h3 className="mb-2 text-sm font-medium">{t('orgUsage.byModel')}</h3>
                <OrgUsageModelTable models={usageQ.data.models} />
              </div>
              <div>
                <h3 className="mb-2 text-sm font-medium">{t('orgUsage.byGroup')}</h3>
                <OrgUsageGroupTable groups={usageQ.data.groups} />
                {usageQ.data.groups_truncated && (
                  <TruncationHint
                    message={t('orgUsage.groupsTruncated', {
                      shown: usageQ.data.groups.length,
                      total: usageQ.data.groups_total,
                    })}
                  />
                )}
              </div>
            </div>
          </>
        )}
      </CardContent>
    </Card>
  )
}
