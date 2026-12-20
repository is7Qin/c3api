// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 管理面订阅运维页（spec subscription-console §4.3，设计 §13）。
//
// 六条契约：
//  1. 列表筛选：`user_id`（空 = 全部）/ `status` 五值 / `created_from`·`created_to`
//     **date-time**——UI 的 datetime-local 值必须过 `toRFC3339`；裸 `YYYY-MM-DD` 会被
//     服务端 400。分页是 `page/page_size`（管理面不受用户面 20 上限约束）。
//  2. 详情 = 订阅 + 套餐（可为 null：软删/行缺失）+ 周期历史 + 事件时间线 + 当前授信。
//  3. **`/cancel` 不暴露**：立即终止只调 `/revoke`（两者是同一动作的别名，少一个入口
//     就少一个「两个按钮语义相同」的困惑）。吊销 = 不退款、不追缴、未用完授信作废。
//  4. 升级 Dialog **只列 `canUpgrade` 的目标**（交叉相乘、current 用**订阅快照条款**；
//     服务端 128 位整数是权威）。D3 提示只读冻结哨兵（`downgradeHintFor`），**没有**
//     强制降级入口。
//  5. 改条款（七字段全量）与改本期（`granted_amount_usd`）是**两条命令**：前者影响后续
//     每期、后者只改这一期；混用会让「次月是否重置」不可预期。
//  6. 补发是幂等命令，结局三态（issued/already/skipped）分别提示，不是"成功/失败"。
import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { CalendarClock, Filter, RefreshCw, Repeat, ShieldOff, SlidersHorizontal, X } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { api } from '@/App'
import { useDebounced } from '@/lib/use-debounced'
import {
  MAX_GRACE_DAYS,
  SUBSCRIPTION_STATUSES,
  canSelectPlan,
  canUpgrade,
  downgradeHintFor,
  errorStatus,
  fetchPlanChoices,
  isCurrentSubscriptionRead,
  parseUSDInput,
  periodCountMax,
  periodLabel,
  sameSubscriptionCycle,
  sameSubscriptionTerms,
  statusTone,
  subscriptionErrorKey,
  subscriptionTermsForm,
  termsOfPlan,
  termsOfSubscription,
  type PeriodKind,
} from '@/lib/subscription'
import { detailPager, FIRST_DETAIL_PAGE } from '@/lib/page-numbers'
import { Pagination } from '@/components/pagination'
import { PagePagination } from '@/components/page-pagination'
import { DateTimePicker } from '@/components/ui/date-picker'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Switch } from '@/components/ui/switch'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { toast } from '@/components/ui/toast'
import { formatDateTime, fmtUSD, toRFC3339 } from '@/components/fmt'
import { cn } from '@/lib/utils'
import type { components } from '@/lib/api/schema'

type Subscription = components['schemas']['Subscription']
type SubscriptionStatus = Subscription['status']
type PatchSubscriptionRequest = components['schemas']['PatchSubscriptionRequest']
type PostSubscriptionsRequest = components['schemas']['PostSubscriptionsRequest']

const SUBSCRIPTION_QUERY_KEY = ['subscriptions'] as const
const PLANS_QUERY_KEY = ['subscription-plans'] as const
const choicesKey = [...PLANS_QUERY_KEY, 'upgrade-candidates'] as const
const ALL = '__all'
const FIRST_PAGE_SIZE = 20
// 用户 id 输入防抖（数字筛选：避免每敲一位就打一次服务端）。
const FILTER_DEBOUNCE_MS = 300

function StatusBadge({ status }: { status: SubscriptionStatus }) {
  const { t } = useTranslation()
  const tone = statusTone(status)
  const color =
    tone === 'ok' ? 'text-emerald-700 dark:text-emerald-400' : tone === 'warn' ? 'text-amber-700 dark:text-amber-400' : 'text-muted-foreground'
  const dot = tone === 'ok' ? 'bg-emerald-500' : tone === 'warn' ? 'bg-amber-500' : 'bg-muted-foreground/60'
  return (
    <Badge variant="secondary" className={cn('gap-1.5', color)}>
      <span className={cn('size-1.5 shrink-0 rounded-full', dot)} />
      {t(`subscriptions.status.${status}`)}
    </Badge>
  )
}

// 周期起止（一格两行，避免两个时间列占宽）。
function PeriodCell({ start, end }: { start: string; end: string }) {
  return (
    <div className="text-xs leading-5">
      <div>{formatDateTime(start)}</div>
      <div className="text-muted-foreground">{formatDateTime(end)}</div>
    </div>
  )
}

function PeriodLabelView({ kind, count }: { kind: PeriodKind; count: number }) {
  const { t } = useTranslation()
  const label = periodLabel(kind, count)
  return <span className="tabular-nums">{t(label.key, { count: label.count })}</span>
}

// 读面失败的唯一出口：固定文案 + 重试（**不**渲染服务端原文，spec §6/§10）。
// 本页有 4 个读面（列表 / 详情 / 套餐候选两处消费者）⇒ 收口成一个组件，别复制四份。
function LoadFailed({ onRetry }: { onRetry: () => void }) {
  const { t } = useTranslation()
  return (
    <div className="flex flex-wrap items-center gap-2">
      <p className="text-sm text-destructive">{t('subscriptions.errors.loadFailed')}</p>
      <Button variant="outline" size="sm" onClick={onRetry}>{t('subscriptions.errors.retry')}</Button>
    </div>
  )
}

// 非负整数解析（空 ⇒ null，非法 ⇒ undefined）。
function parseIntInput(raw: string): number | null | undefined {
  const s = raw.trim()
  if (s === '') return null
  const n = Number(s)
  if (!Number.isFinite(n) || !Number.isInteger(n)) return undefined
  return n
}

export default function Subscriptions() {
  const { t } = useTranslation()
  const qc = useQueryClient()

  // —— 筛选：user_id 走防抖（数字输入），状态/时间窗即时生效 ——
  const [userIdText, setUserIdText] = useState('')
  const userId = useDebounced(userIdText.trim(), FILTER_DEBOUNCE_MS)
  const [status, setStatus] = useState<typeof ALL | SubscriptionStatus>(ALL)
  const [createdFrom, setCreatedFrom] = useState('')
  const [createdTo, setCreatedTo] = useState('')
  const [page, setPage] = useState(1)
  const [pageSize, setPageSize] = useState(FIRST_PAGE_SIZE)

  // datetime-local → RFC3339：裸日期/非法值 ⇒ undefined（键缺席 = 不过滤）。
  const from = toRFC3339(createdFrom)
  const to = toRFC3339(createdTo)
  const parsedUserId = userId === '' ? undefined : Number(userId)
  const userIdFilter = parsedUserId != null && Number.isFinite(parsedUserId) && parsedUserId > 0 ? parsedUserId : undefined

  const listQ = useQuery({
    queryKey: [...SUBSCRIPTION_QUERY_KEY, 'list', { page, page_size: pageSize, user_id: userIdFilter, status, from, to }],
    queryFn: () =>
      api.listSubscriptions({
        page,
        page_size: pageSize,
        user_id: userIdFilter,
        status: status === ALL ? undefined : status,
        created_from: from,
        created_to: to,
      }),
  })
  const rows = listQ.data?.items ?? []
  const total = listQ.data?.total ?? 0

  useEffect(() => {
    if (!listQ.isLoading && !listQ.isError && rows.length === 0 && page > 1) setPage(1)
  }, [listQ.isLoading, listQ.isError, rows.length, page])

  const hasFilters = userIdFilter != null || status !== ALL || createdFrom !== '' || createdTo !== ''
  const clearFilters = () => {
    setUserIdText('')
    setStatus(ALL)
    setCreatedFrom('')
    setCreatedTo('')
    setPage(1)
  }

  // —— 详情（抽屉语义的 Dialog：处置动作要能看着信号做，做完就地刷新）——
  const [detailId, setDetailId] = useState<number | null>(null)
  const [cyclesPage, setCyclesPage] = useState(FIRST_DETAIL_PAGE)
  const [eventsPage, setEventsPage] = useState(FIRST_DETAIL_PAGE)
  const openDetail = (id: number) => {
    setCyclesPage(FIRST_DETAIL_PAGE)
    setEventsPage(FIRST_DETAIL_PAGE)
    setDetailId(id)
  }
  const detailParams = {
    cycles_limit: cyclesPage.limit, cycles_offset: cyclesPage.offset,
    events_limit: eventsPage.limit, events_offset: eventsPage.offset,
  }
  const detailQuery = {
    queryKey: [...SUBSCRIPTION_QUERY_KEY, 'detail', detailId, detailParams],
    queryFn: () => api.getSubscription(detailId as number, detailParams),
    enabled: detailId != null,
  }
  const detailQ = useQuery(detailQuery)
  const detailFailure = detailQ.isError && <LoadFailed onRetry={() => detailQ.refetch()} />
  const detail = detailQ.isSuccess && detailQ.fetchStatus === 'idle' ? detailQ.data : undefined
  const detailIsCurrent = () => isCurrentSubscriptionRead(qc.getQueryState(detailQuery.queryKey), detail)
  const sub = detail?.subscription
  const { isSuccess, fetchStatus } = detailQ
  const cyclesPager = detailPager(cyclesPage, setCyclesPage, { isSuccess, fetchStatus, data: { total: detail?.cycles_total ?? 0 } })
  const eventsPager = detailPager(eventsPage, setEventsPage, { isSuccess, fetchStatus, data: { total: detail?.events_total ?? 0 } })

  const refresh = () => {
    qc.invalidateQueries({ queryKey: SUBSCRIPTION_QUERY_KEY })
    qc.invalidateQueries({ queryKey: PLANS_QUERY_KEY })
  }

  // —— 命令 ——
  const createMut = useMutation({
    mutationFn: (b: PostSubscriptionsRequest) => api.createSubscription(b),
    onSuccess: (created) => {
      refresh()
      setCreateOpen(false)
      openDetail(created.id)
      toast.add({ title: t('subscriptions.create.done'), type: 'success' })
    },
  })
  const grantMut = useMutation({
    mutationFn: (id: number) => api.grantSubscriptionCycle(id),
    onSuccess: (res) => {
      refresh()
      setGrantFor(null)
      const key =
        res.outcome === 'issued'
          ? 'subscriptions.grant.outcomeIssued'
          : res.outcome === 'already'
            ? 'subscriptions.grant.outcomeAlready'
            : 'subscriptions.grant.outcomeSkipped'
      toast.add({ title: t(key), type: res.outcome === 'skipped' ? 'error' : 'success' })
    },
  })
  const termsMut = useMutation({
    mutationFn: (v: { id: number; body: PatchSubscriptionRequest }) => api.patchSubscription(v.id, v.body),
    onSuccess: () => {
      refresh()
      setTermsFor(null)
      toast.add({ title: t('subscriptions.patchTerms.done'), type: 'success' })
    },
  })
  const cycleMut = useMutation({
    mutationFn: (v: { id: number; index: number; grantedUsd: number }) =>
      api.patchSubscriptionCycle(v.id, v.index, { granted_amount_usd: v.grantedUsd }),
    onSuccess: () => {
      refresh()
      setEditingCycle(null)
      toast.add({ title: t('subscriptions.patchCycle.done'), type: 'success' })
    },
  })
  const revokeMut = useMutation({
    mutationFn: (id: number) => api.revokeSubscription(id),
    onSuccess: () => {
      refresh()
      setRevokeFor(null)
      toast.add({ title: t('subscriptions.revoke.done'), type: 'success' })
    },
  })
  const changeMut = useMutation({
    mutationFn: (v: { id: number; targetPlanId: number }) => api.changeSubscription(v.id, { target_plan_id: v.targetPlanId }),
    onSuccess: () => {
      refresh()
      setChangeOpen(false)
      setTargetPlanId('')
      toast.add({ title: t('subscriptions.change.done'), type: 'success' })
    },
  })

  // —— 对话框状态 ——
  const [createOpen, setCreateOpen] = useState(false)
  const [createUserId, setCreateUserId] = useState('')
  const [createPlanId, setCreatePlanId] = useState('')
  const [createStartsAt, setCreateStartsAt] = useState('')
  const [createAutoRenew, setCreateAutoRenew] = useState(true)
  const [createErr, setCreateErr] = useState<string | null>(null)
  const [grantFor, setGrantFor] = useState<Subscription | null>(null)
  // 开框快照与可编辑草稿分别保留；重试和历史纠偏不重置它们。
  const [termsFor, setTermsFor] = useState<Subscription | null>(null)
  const [termsForm, setTermsForm] = useState(subscriptionTermsForm)
  const [termsErr, setTermsErr] = useState<string | null>(null)
  const [editingCycle, setEditingCycle] = useState<components['schemas']['SubscriptionCycle'] | null>(null)
  const [cycleAmount, setCycleAmount] = useState('')
  const [cycleErr, setCycleErr] = useState<string | null>(null)
  const [revokeFor, setRevokeFor] = useState<Subscription | null>(null)
  const [changeOpen, setChangeOpen] = useState(false)
  const [targetPlanId, setTargetPlanId] = useState('')

  // 套餐候选（启用且未软删）：升级 Dialog 按 canUpgrade 过滤，后台开通 Dialog 直接选。
  const plansQ = useQuery({
    queryKey: choicesKey,
    queryFn: () => fetchPlanChoices(api.listSubscriptionPlans),
    enabled: createOpen || changeOpen,
  })
  const plans = plansQ.isEnabled ? plansQ.data ?? [] : []
  // 缓存可能已开始刷新或换了候选，而按钮还没重渲染；提交时核对当前快照。
  const choicesAreCurrent = () => {
    const entry = qc.getQueryState(choicesKey)
    return entry?.status === 'success' && entry.fetchStatus === 'idle' && entry.data === plansQ.data
  }

  // 当前未收口周期（改本期只作用于它；已收口/0 额 ⇒ 服务端 409）。
  const openCycle = detail?.open_cycle
  const termsMatch = !!termsFor && !!sub && sameSubscriptionTerms(termsFor, sub)
  const cycleMatches = !!editingCycle && !!openCycle && sameSubscriptionCycle(editingCycle, openCycle)
  const canSaveTerms = termsMatch && !termsMut.isPending
  const canSaveCycle = cycleMatches && !cycleMut.isPending

  // 开框入口一律先 `reset()`（照 pages/user/keys.tsx 先例）：mutation 的 error 会跨次保留，
  // 不 reset 就会在下一次打开时把「上一次的失败」当成这一次的结果展示。
  const openGrant = () => {
    if (!sub || !detailIsCurrent()) return
    grantMut.reset()
    setGrantFor(sub)
  }
  const openRevoke = () => {
    if (!sub || !detailIsCurrent()) return
    revokeMut.reset()
    setRevokeFor(sub)
  }
  const openTerms = () => {
    if (!sub || !detailIsCurrent()) return
    termsMut.reset()
    setTermsForm(subscriptionTermsForm(sub))
    setTermsErr(null)
    setTermsFor(sub)
  }
  const submitTerms = () => {
    if (!sub || !canSaveTerms || !detailIsCurrent()) return
    const count = parseIntInput(termsForm.period_count)
    if (count == null || count < 1 || count > periodCountMax(termsForm.period_kind)) {
      setTermsErr(t('subscriptions.plans.invalidPeriodCount'))
      return
    }
    const price = parseUSDInput(termsForm.price_usd)
    if (price == null) {
      setTermsErr(t('subscriptions.plans.invalidPrice'))
      return
    }
    const allowance = parseUSDInput(termsForm.allowance_usd)
    if (allowance == null) {
      setTermsErr(t('subscriptions.plans.invalidAllowance'))
      return
    }
    const group = parseIntInput(termsForm.group_id)
    if (group === undefined || (group != null && group < 1)) {
      setTermsErr(t('subscriptions.plans.invalidGroup'))
      return
    }
    const floor = parseIntInput(termsForm.concurrency_floor)
    if (floor == null || floor < 0) {
      setTermsErr(t('subscriptions.plans.invalidConcurrency'))
      return
    }
    const grace = parseIntInput(termsForm.grace_days)
    if (grace == null || grace < 0 || grace > MAX_GRACE_DAYS) {
      setTermsErr(t('subscriptions.plans.invalidGrace'))
      return
    }
    termsMut.mutate({
      id: sub.id,
      body: {
        period_kind: termsForm.period_kind,
        period_count: count,
        price_usd: price,
        allowance_usd: allowance,
        group_id: group,
        concurrency_floor: floor,
        grace_days: grace,
      },
    })
  }
  const openCycleEditor = () => {
    if (!openCycle || !detailIsCurrent()) return
    cycleMut.reset()
    setCycleAmount(String(openCycle.granted_amount_usd))
    setCycleErr(null)
    setEditingCycle(openCycle)
  }
  const submitCycle = () => {
    if (!sub || !openCycle || !canSaveCycle || !detailIsCurrent()) return
    const amount = parseUSDInput(cycleAmount)
    if (amount == null) {
      setCycleErr(t('subscriptions.plans.invalidAllowance'))
      return
    }
    cycleMut.mutate({ id: sub.id, index: openCycle.cycle_index, grantedUsd: amount })
  }
  const canCreate = !createMut.isPending && canSelectPlan(plansQ, plans, createPlanId)
  const submitCreate = () => {
    if (!canCreate || !choicesAreCurrent()) return
    const uid = parseIntInput(createUserId)
    const pid = parseIntInput(createPlanId)
    const startsAt = toRFC3339(createStartsAt)
    if (uid == null || uid < 1 || pid == null || pid < 1 || !startsAt) {
      setCreateErr(t('subscriptions.create.invalid'))
      return
    }
    createMut.mutate({ user_id: uid, plan_id: pid, starts_at: startsAt, auto_renew: createAutoRenew })
  }

  // 显式 `Record<string, string>`：`Object.fromEntries` 对元组数组的类型推断会退化成
  // 只含首个键的对象字面量，状态索引（`statusItems[s]`）就会报隐式 any。
  const statusItems: Record<string, string> = Object.fromEntries<string>([
    [ALL, t('subscriptions.all')],
    ...SUBSCRIPTION_STATUSES.map((s): [string, string] => [s, t(`subscriptions.status.${s}`)]),
  ])
  const planItems = Object.fromEntries(plans.map((p) => [String(p.id), p.name]))
  // 升级候选：**订阅快照**为 current（不是套餐现值），只列严格更贵的目标。
  const upgradeTargets = sub
    ? plans.filter((p) => canUpgrade(termsOfSubscription(sub), termsOfPlan(p)))
    : []
  const canChange = !changeMut.isPending && canSelectPlan(plansQ, upgradeTargets, targetPlanId)
  const changeHint = changeMut.isError ? downgradeHintFor(errorStatus(changeMut.error), changeMut.error) : null
  // 改本期的 409 = 已收口 / 0 额周期（专属文案比通用「状态冲突」有用）。
  const cycleErrorKey: 'subscriptions.patchCycle.rejected' | ReturnType<typeof subscriptionErrorKey> =
    errorStatus(cycleMut.error) === 409 ? 'subscriptions.patchCycle.rejected' : subscriptionErrorKey(errorStatus(cycleMut.error))

  return (
    <div className="space-y-6">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">{t('subscriptions.title')}</h1>
          <p className="text-sm text-muted-foreground">{t('subscriptions.subtitle')}</p>
        </div>
        <Button onClick={() => { createMut.reset(); setCreateErr(null); setCreatePlanId(''); setCreateOpen(true) }}>
          <CalendarClock /> {t('subscriptions.actions.create')}
        </Button>
      </div>

      {/* 筛选工具栏：user_id（空 = 全部）/ status（全部 + 五值）/ 创建时间窗（date-time） */}
      <div className="flex flex-wrap items-end gap-2 rounded-[14px] border border-[rgba(19,45,83,0.26)] bg-[color:var(--glass-card-light)] p-3 backdrop-blur-[var(--glass-blur)] dark:bg-[color:var(--glass-card-dark)] dark:border-[rgba(148,180,220,0.32)]">
        <div className="space-y-1">
          <Label htmlFor="sub-user-id" className="text-xs text-muted-foreground">{t('subscriptions.filterUserId')}</Label>
          <Input
            id="sub-user-id"
            type="number"
            min={1}
            className="h-9 w-32"
            value={userIdText}
            onChange={(e) => { setUserIdText(e.target.value); setPage(1) }}
          />
        </div>
        <div className="space-y-1">
          <Label className="text-xs text-muted-foreground">{t('subscriptions.filterStatus')}</Label>
          <Select
            items={statusItems}
            value={status}
            onValueChange={(v) => { setStatus(v as typeof ALL | SubscriptionStatus); setPage(1) }}
          >
            <SelectTrigger size="default" className="w-40"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem value={ALL} label={statusItems[ALL]}>{statusItems[ALL]}</SelectItem>
              {SUBSCRIPTION_STATUSES.map((s) => (
                <SelectItem key={s} value={s} label={statusItems[s]}>{statusItems[s]}</SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        <div className="space-y-1">
          <Label className="text-xs text-muted-foreground">{t('subscriptions.filterCreatedFrom')}</Label>
          <DateTimePicker value={createdFrom} onChange={(v) => { setCreatedFrom(v); setPage(1) }} />
        </div>
        <div className="space-y-1">
          <Label className="text-xs text-muted-foreground">{t('subscriptions.filterCreatedTo')}</Label>
          <DateTimePicker value={createdTo} onChange={(v) => { setCreatedTo(v); setPage(1) }} />
        </div>
        {hasFilters && (
          <Button variant="ghost" size="lg" onClick={clearFilters}><X /> {t('list.reset')}</Button>
        )}
      </div>

      {listQ.isError ? (
        <LoadFailed onRetry={() => listQ.refetch()} />
      ) : listQ.isLoading ? (
        <div className="space-y-2">{Array.from({ length: 4 }).map((_, i) => <Skeleton key={i} className="h-12" />)}</div>
      ) : rows.length === 0 ? (
        <Card className="flex flex-col items-center gap-2 py-12 text-muted-foreground">
          <Filter className="size-10" />
          <p className="font-medium">{hasFilters ? t('subscriptions.filterEmpty') : t('subscriptions.empty')}</p>
          {hasFilters && <Button className="mt-2" variant="outline" onClick={clearFilters}><X /> {t('list.reset')}</Button>}
        </Card>
      ) : (
        <>
          <ScrollArea data-od-id="table-scroll-subscriptions" className="rounded-[14px] border border-[rgba(19,45,83,0.26)] bg-[color:var(--glass-card-light)] shadow-[inset_0_1px_0_rgba(255,255,255,0.5),0_10px_36px_rgba(19,45,83,0.16)] backdrop-blur-[var(--glass-blur)] dark:bg-[color:var(--glass-card-dark)] dark:shadow-[inset_0_1px_0_rgba(255,255,255,0.07),0_10px_36px_rgba(2,6,14,0.5)] dark:border-[rgba(148,180,220,0.32)]" showHorizontal>
            <Table className="min-w-[1100px]" containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
              <TableHeader>
                <TableRow>
                  <TableHead>ID</TableHead>
                  <TableHead>{t('subscriptions.table.userId')}</TableHead>
                  <TableHead>{t('subscriptions.table.planId')}</TableHead>
                  <TableHead>{t('subscriptions.table.status')}</TableHead>
                  <TableHead>{t('subscriptions.table.period')}</TableHead>
                  <TableHead>{t('subscriptions.table.price')}</TableHead>
                  <TableHead>{t('subscriptions.table.autoRenew')}</TableHead>
                  <TableHead>{t('subscriptions.table.source')}</TableHead>
                  <TableHead>{t('subscriptions.table.createdAt')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody className="[&_td]:py-3">
                {rows.map((row) => (
                  <TableRow key={row.id} className="cursor-pointer" onClick={() => openDetail(row.id)}>
                    <TableCell className="tabular-nums">{row.id}</TableCell>
                    <TableCell className="tabular-nums">#{row.user_id}</TableCell>
                    <TableCell className="tabular-nums">#{row.plan_id}</TableCell>
                    <TableCell><StatusBadge status={row.status} /></TableCell>
                    <TableCell><PeriodCell start={row.period_start} end={row.period_end} /></TableCell>
                    <TableCell className="tabular-nums">{fmtUSD(row.price_usd)}</TableCell>
                    <TableCell className="text-xs">{row.auto_renew ? t('subscriptions.autoRenewOn') : t('subscriptions.autoRenewOff')}</TableCell>
                    <TableCell className="text-xs">{t(`subscriptions.source.${row.source}`)}</TableCell>
                    <TableCell className="text-xs">{formatDateTime(row.created_at)}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </ScrollArea>
          <PagePagination
            total={total}
            pageSize={pageSize}
            page={page}
            onPageChange={setPage}
            onPageSizeChange={(s) => { setPageSize(s); setPage(1) }}
          />
        </>
      )}

      {/* —— 详情（订阅 + 套餐 + 周期历史 + 事件 + 当前授信）—— */}
      <Dialog open={detailId != null} onOpenChange={(o) => { if (!o) setDetailId(null) }}>
        <DialogContent className="sm:max-w-4xl">
          <DialogHeader>
            <DialogTitle>{t('subscriptions.detail.title', { id: detailId ?? '' })}</DialogTitle>
            <DialogDescription>{t('subscriptions.detail.desc')}</DialogDescription>
          </DialogHeader>
          {detailFailure || (detailQ.isLoading || !detail || !sub ? (
            <div className="space-y-2">{Array.from({ length: 3 }).map((_, i) => <Skeleton key={i} className="h-10" />)}</div>
          ) : (
            <ScrollArea className="max-h-[60vh]">
              <div className="space-y-4 pr-2">
                {/* 头部事实：状态/条款/周期/授信 */}
                <div className="grid grid-cols-2 gap-3 text-sm sm:grid-cols-4">
                  <div className="space-y-0.5">
                    <p className="text-xs text-muted-foreground">{t('subscriptions.table.status')}</p>
                    <StatusBadge status={sub.status} />
                  </div>
                  <div className="space-y-0.5">
                    <p className="text-xs text-muted-foreground">{t('subscriptions.detail.terms')}</p>
                    <p className="tabular-nums">{fmtUSD(sub.price_usd)} / <PeriodLabelView kind={sub.period_kind} count={sub.period_count} /></p>
                  </div>
                  <div className="space-y-0.5">
                    <p className="text-xs text-muted-foreground">{t('subscriptions.table.period')}</p>
                    <PeriodCell start={sub.period_start} end={sub.period_end} />
                  </div>
                  <div className="space-y-0.5">
                    <p className="text-xs text-muted-foreground">{t('subscriptions.detail.grant')}</p>
                    {detail.grant ? (
                      <>
                        <p className="tabular-nums">{fmtUSD(detail.grant.amount_usd)}</p>
                        {detail.grant.expires_at && <p className="text-xs text-muted-foreground">{t('subscriptions.detail.grantExpires', { at: formatDateTime(detail.grant.expires_at) })}</p>}
                      </>
                    ) : (
                      <p className="text-xs text-muted-foreground">{t('subscriptions.detail.grantNone')}</p>
                    )}
                  </div>
                </div>
                <div className="grid grid-cols-2 gap-3 text-sm sm:grid-cols-4">
                  <div className="space-y-0.5">
                    <p className="text-xs text-muted-foreground">{t('subscriptions.table.userId')}</p>
                    <p className="tabular-nums">#{sub.user_id}</p>
                  </div>
                  <div className="space-y-0.5">
                    <p className="text-xs text-muted-foreground">{t('subscriptions.detail.plan')}</p>
                    {detail.plan ? (
                      <p className="truncate" title={detail.plan.name}>{detail.plan.name}</p>
                    ) : (
                      <p className="text-xs text-muted-foreground">{t('subscriptions.detail.planMissing')}</p>
                    )}
                  </div>
                  <div className="space-y-0.5">
                    <p className="text-xs text-muted-foreground">{t('subscriptions.table.autoRenew')}</p>
                    <p className="text-xs">{sub.auto_renew ? t('subscriptions.autoRenewOn') : t('subscriptions.autoRenewOff')}</p>
                  </div>
                  <div className="space-y-0.5">
                    <p className="text-xs text-muted-foreground">{t('subscriptions.table.source')}</p>
                    <p className="text-xs">{t(`subscriptions.source.${sub.source}`)}</p>
                  </div>
                </div>

                {/* 周期历史 */}
                <div className="space-y-1">
                  <p className="text-sm font-medium">{t('subscriptions.detail.cycles')}</p>
                  {detail.cycles.length === 0 ? (
                    <p className="text-xs text-muted-foreground">{t('subscriptions.detail.cyclesEmpty')}</p>
                  ) : (
                    <ScrollArea className="max-h-56 rounded-lg border" showHorizontal>
                      <Table containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
                        <TableHeader>
                          <TableRow>
                            <TableHead>{t('subscriptions.cycles.index')}</TableHead>
                            <TableHead>{t('subscriptions.cycles.segment')}</TableHead>
                            <TableHead>{t('subscriptions.cycles.period')}</TableHead>
                            <TableHead>{t('subscriptions.cycles.granted')}</TableHead>
                            <TableHead>{t('subscriptions.cycles.charged')}</TableHead>
                            <TableHead>{t('subscriptions.cycles.proration')}</TableHead>
                            <TableHead>{t('subscriptions.cycles.credit')}</TableHead>
                            <TableHead>{t('subscriptions.cycles.closeReason')}</TableHead>
                          </TableRow>
                        </TableHeader>
                        <TableBody className="[&_td]:py-2">
                          {detail.cycles.map((c) => (
                            <TableRow key={c.id}>
                              <TableCell className="tabular-nums">{c.cycle_index}</TableCell>
                              <TableCell className="tabular-nums">{c.segment}</TableCell>
                              <TableCell><PeriodCell start={c.period_start} end={c.period_end} /></TableCell>
                              <TableCell className="tabular-nums">{fmtUSD(c.granted_amount_usd)}</TableCell>
                              <TableCell className="tabular-nums">{fmtUSD(c.charged_amount_usd)}</TableCell>
                              <TableCell className="tabular-nums">{c.proration_bp}</TableCell>
                              <TableCell className="tabular-nums">{fmtUSD(c.credit_discount_usd)}</TableCell>
                              <TableCell className="text-xs">
                                {c.close_reason ? t(`subscriptions.closeReason.${c.close_reason}`) : t('subscriptions.cycles.open')}
                              </TableCell>
                            </TableRow>
                          ))}
                        </TableBody>
                      </Table>
                    </ScrollArea>
                  )}
                  <div className="overflow-x-auto"><Pagination {...cyclesPager} /></div>
                </div>

                {/* 事件时间线（action 是**开放词表**：原样展示，不建 i18n 词表） */}
                <div className="space-y-1">
                  <p className="text-sm font-medium">{t('subscriptions.detail.events')}</p>
                  {detail.events.length === 0 ? (
                    <p className="text-xs text-muted-foreground">{t('subscriptions.detail.eventsEmpty')}</p>
                  ) : (
                    <ScrollArea className="max-h-56 rounded-lg border" showHorizontal>
                      <Table containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
                        <TableHeader>
                          <TableRow>
                            <TableHead>{t('subscriptions.events.at')}</TableHead>
                            <TableHead>{t('subscriptions.events.action')}</TableHead>
                            <TableHead>{t('subscriptions.events.actor')}</TableHead>
                            <TableHead>{t('subscriptions.events.cycle')}</TableHead>
                            <TableHead>{t('subscriptions.events.detail')}</TableHead>
                          </TableRow>
                        </TableHeader>
                        <TableBody className="[&_td]:py-2">
                          {detail.events.map((e) => (
                            <TableRow key={e.id}>
                              <TableCell className="text-xs">{formatDateTime(e.created_at)}</TableCell>
                              <TableCell><code className="font-mono text-xs">{e.action}</code></TableCell>
                              <TableCell className="text-xs">{t(`subscriptions.actor.${e.actor_kind}`)}{e.actor_id > 0 ? ` #${e.actor_id}` : ''}</TableCell>
                              <TableCell className="tabular-nums text-xs">{e.cycle_index ?? '—'}</TableCell>
                              <TableCell className="max-w-64 text-xs">
                                {e.detail == null ? '—' : (
                                  <details>
                                    <summary className="cursor-pointer text-muted-foreground">{t('subscriptions.events.detailToggle')}</summary>
                                    <pre className="mt-1 max-w-64 overflow-x-auto whitespace-pre-wrap break-all text-[11px] text-muted-foreground">{JSON.stringify(e.detail, null, 2)}</pre>
                                  </details>
                                )}
                              </TableCell>
                            </TableRow>
                          ))}
                        </TableBody>
                      </Table>
                    </ScrollArea>
                  )}
                  <div className="overflow-x-auto"><Pagination {...eventsPager} /></div>
                </div>
              </div>
            </ScrollArea>
          ))}
          <DialogFooter className="sm:justify-between">
            <div className="flex flex-wrap gap-2">
              <Button variant="outline" size="sm" onClick={openGrant} disabled={!sub}>
                <RefreshCw /> {t('subscriptions.actions.grant')}
              </Button>
              <Button variant="outline" size="sm" onClick={openTerms} disabled={!sub}>
                <SlidersHorizontal /> {t('subscriptions.actions.patchTerms')}
              </Button>
              <Button variant="outline" size="sm" onClick={openCycleEditor} disabled={!sub || !openCycle || fetchStatus !== 'idle'}>
                <Repeat /> {t('subscriptions.actions.patchCycle')}
              </Button>
              <Button variant="outline" size="sm" disabled={!sub} onClick={() => {
                if (!detailIsCurrent()) return
                changeMut.reset(); setTargetPlanId(''); setChangeOpen(true)
              }}>
                <CalendarClock /> {t('subscriptions.actions.change')}
              </Button>
              <Button variant="destructive" size="sm" onClick={openRevoke} disabled={!sub}>
                <ShieldOff /> {t('subscriptions.actions.revoke')}
              </Button>
            </div>
            <Button variant="outline" onClick={() => setDetailId(null)}>{t('common.close')}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 后台开通（source=admin，免单；starts_at 必填，可排期到将来 ⇒ pending）—— */}
      <Dialog open={createOpen} onOpenChange={(o) => { if (!o && !createMut.isPending) setCreateOpen(false) }}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{t('subscriptions.create.title')}</DialogTitle>
            <DialogDescription>{t('subscriptions.create.desc')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1.5">
              <Label htmlFor="sub-create-user">{t('subscriptions.create.userId')}</Label>
              <Input id="sub-create-user" type="number" min={1} value={createUserId} onChange={(e) => { setCreateUserId(e.target.value); setCreateErr(null) }} />
            </div>
            <div className="space-y-1.5">
              <Label>{t('subscriptions.create.planId')}</Label>
              {plansQ.isError ? (
                <LoadFailed onRetry={() => plansQ.refetch()} />
              ) : plansQ.isPending ? (
                <Skeleton className="h-9" />
              ) : (
                <Select items={planItems} value={createPlanId} onValueChange={(v) => { setCreatePlanId(v); setCreateErr(null) }}>
                  <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    {plans.map((p) => <SelectItem key={p.id} value={String(p.id)} label={p.name}>{p.name}</SelectItem>)}
                  </SelectContent>
                </Select>
              )}
              {!plansQ.isError && !plansQ.isPending && plans.length === 0 && (
                <p className="text-xs text-muted-foreground">{t('subscriptions.create.noPlans')}</p>
              )}
            </div>
            <div className="space-y-1.5">
              <Label>{t('subscriptions.create.startsAt')}</Label>
              <DateTimePicker value={createStartsAt} onChange={(v) => { setCreateStartsAt(v); setCreateErr(null) }} />
              <p className="text-xs text-muted-foreground">{t('subscriptions.create.startsAtHint')}</p>
            </div>
            <div className="flex items-center gap-2">
              <Switch id="sub-create-renew" checked={createAutoRenew} onCheckedChange={(c) => setCreateAutoRenew(c === true)} />
              <Label htmlFor="sub-create-renew">{t('subscriptions.create.autoRenew')}</Label>
            </div>
            {createErr && <p className="text-sm text-destructive">{createErr}</p>}
            {createMut.error && <p className="text-sm text-destructive">{t(subscriptionErrorKey(errorStatus(createMut.error)))}</p>}
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setCreateOpen(false)} disabled={createMut.isPending}>{t('common.cancel')}</Button>
            <Button onClick={submitCreate} disabled={!canCreate}>{createMut.isPending ? t('common.creating') : t('common.create')}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 补发（幂等；结局三态）—— */}
      <Dialog open={grantFor != null} onOpenChange={(o) => { if (!o && !grantMut.isPending) setGrantFor(null) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('subscriptions.grant.title')}</DialogTitle>
            <DialogDescription>{t('subscriptions.grant.desc')}</DialogDescription>
          </DialogHeader>
          {grantMut.error && <p className="text-sm text-destructive">{t(subscriptionErrorKey(errorStatus(grantMut.error)))}</p>}
          <DialogFooter>
            <Button variant="outline" onClick={() => setGrantFor(null)} disabled={grantMut.isPending}>{t('common.cancel')}</Button>
            <Button onClick={() => grantFor && grantFor.id === sub?.id && detailIsCurrent() && grantMut.mutate(grantFor.id)} disabled={!sub || grantMut.isPending}>{t('subscriptions.actions.grant')}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 改条款（七字段全量替换；只影响后续每期）—— */}
      <Dialog open={termsFor != null} onOpenChange={(o) => { if (!o && !termsMut.isPending) setTermsFor(null) }}>
        <DialogContent className="sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>{t('subscriptions.patchTerms.title')}</DialogTitle>
            <DialogDescription>{t('subscriptions.patchTerms.desc')}</DialogDescription>
          </DialogHeader>
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div className="space-y-1.5">
              <Label>{t('subscriptions.plans.fields.periodKind')}</Label>
              <Select
                items={{ days: t('subscriptions.plans.fields.periodDays'), months: t('subscriptions.plans.fields.periodMonths') }}
                value={termsForm.period_kind}
                onValueChange={(v) => { setTermsForm((f) => ({ ...f, period_kind: v as PeriodKind })); setTermsErr(null) }}
              >
                <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="days" label={t('subscriptions.plans.fields.periodDays')}>{t('subscriptions.plans.fields.periodDays')}</SelectItem>
                  <SelectItem value="months" label={t('subscriptions.plans.fields.periodMonths')}>{t('subscriptions.plans.fields.periodMonths')}</SelectItem>
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="terms-count">{t('subscriptions.plans.fields.periodCount')}</Label>
              <Input id="terms-count" type="number" min={1} max={periodCountMax(termsForm.period_kind)} value={termsForm.period_count} onChange={(e) => { setTermsForm((f) => ({ ...f, period_count: e.target.value })); setTermsErr(null) }} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="terms-price">{t('subscriptions.plans.fields.priceUsd')}</Label>
              <Input id="terms-price" type="number" min={0} value={termsForm.price_usd} onChange={(e) => { setTermsForm((f) => ({ ...f, price_usd: e.target.value })); setTermsErr(null) }} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="terms-allowance">{t('subscriptions.plans.fields.allowanceUsd')}</Label>
              <Input id="terms-allowance" type="number" min={0} value={termsForm.allowance_usd} onChange={(e) => { setTermsForm((f) => ({ ...f, allowance_usd: e.target.value })); setTermsErr(null) }} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="terms-group">{t('subscriptions.plans.fields.groupId')}</Label>
              <Input id="terms-group" type="number" min={1} value={termsForm.group_id} placeholder={t('subscriptions.plans.fields.groupNone')} onChange={(e) => { setTermsForm((f) => ({ ...f, group_id: e.target.value })); setTermsErr(null) }} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="terms-floor">{t('subscriptions.plans.fields.concurrencyFloor')}</Label>
              <Input id="terms-floor" type="number" min={0} value={termsForm.concurrency_floor} onChange={(e) => { setTermsForm((f) => ({ ...f, concurrency_floor: e.target.value })); setTermsErr(null) }} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="terms-grace">{t('subscriptions.plans.fields.graceDays')}</Label>
              <Input id="terms-grace" type="number" min={0} max={MAX_GRACE_DAYS} value={termsForm.grace_days} onChange={(e) => { setTermsForm((f) => ({ ...f, grace_days: e.target.value })); setTermsErr(null) }} />
            </div>
          </div>
          <p className="text-xs text-muted-foreground">{t('subscriptions.patchTerms.notice')}</p>
          {detailFailure}
          {termsErr && <p className="text-sm text-destructive">{termsErr}</p>}
          {sub && termsFor && !termsMatch && <p className="text-sm text-destructive">{t('subscriptions.errors.conflict')}</p>}
          {termsMut.error && <p className="text-sm text-destructive">{t(subscriptionErrorKey(errorStatus(termsMut.error)))}</p>}
          <DialogFooter>
            <Button variant="outline" onClick={() => setTermsFor(null)} disabled={termsMut.isPending}>{t('common.cancel')}</Button>
            <Button onClick={submitTerms} disabled={!canSaveTerms}>{termsMut.isPending ? t('common.saving') : t('common.save')}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 改本期（只改这一期授信；下一期回到条款值）—— */}
      <Dialog open={editingCycle != null} onOpenChange={(o) => { if (!o && !cycleMut.isPending) setEditingCycle(null) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('subscriptions.patchCycle.title')}</DialogTitle>
            <DialogDescription>{t('subscriptions.patchCycle.desc')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-1.5">
            <Label htmlFor="cycle-amount">{t('subscriptions.patchCycle.amount')}</Label>
            <Input id="cycle-amount" type="number" min={0} value={cycleAmount} onChange={(e) => { setCycleAmount(e.target.value); setCycleErr(null) }} />
            <p className="text-xs text-muted-foreground">{t('subscriptions.patchCycle.amountHint')}</p>
          </div>
          {detailFailure}
          {cycleErr && <p className="text-sm text-destructive">{cycleErr}</p>}
          {detail && editingCycle && !cycleMatches && (
            <p className="text-sm text-destructive">{openCycle ? t('subscriptions.errors.conflict') : t('subscriptions.patchCycle.rejected')}</p>
          )}
          {cycleMut.error && <p className="text-sm text-destructive">{t(cycleErrorKey)}</p>}
          <DialogFooter>
            <Button variant="outline" onClick={() => setEditingCycle(null)} disabled={cycleMut.isPending}>{t('common.cancel')}</Button>
            <Button onClick={submitCycle} disabled={!canSaveCycle}>{cycleMut.isPending ? t('common.saving') : t('common.save')}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 立即终止（只调 /revoke；不退款、不追缴、未用完授信作废）—— */}
      <Dialog open={revokeFor != null} onOpenChange={(o) => { if (!o && !revokeMut.isPending) setRevokeFor(null) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('subscriptions.revoke.title')}</DialogTitle>
            <DialogDescription>{t('subscriptions.revoke.desc')}</DialogDescription>
          </DialogHeader>
          {revokeMut.error && <p className="text-sm text-destructive">{t(subscriptionErrorKey(errorStatus(revokeMut.error)))}</p>}
          <DialogFooter>
            <Button variant="outline" onClick={() => setRevokeFor(null)} disabled={revokeMut.isPending}>{t('common.cancel')}</Button>
            <Button variant="destructive" onClick={() => revokeFor && revokeFor.id === sub?.id && detailIsCurrent() && revokeMut.mutate(revokeFor.id)} disabled={!sub || revokeMut.isPending}>
              {revokeMut.isPending ? t('common.saving') : t('subscriptions.revoke.confirm')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 升级（只列 canUpgrade 目标；D3 提示两态，无强制降级入口）—— */}
      <Dialog open={changeOpen} onOpenChange={(o) => { if (!o && !changeMut.isPending) { setChangeOpen(false); changeMut.reset() } }}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{t('subscriptions.change.title')}</DialogTitle>
            <DialogDescription>{t('subscriptions.change.desc')}</DialogDescription>
          </DialogHeader>
          {/* 候选来自 plansQ：**读取失败**与「确实没有更贵的套餐」是两件事，
              失败时不能说成 noTargets（那是空列表的措辞）。 */}
          {plansQ.isError ? (
            <LoadFailed onRetry={() => plansQ.refetch()} />
          ) : plansQ.isPending ? (
            <div className="space-y-2">{Array.from({ length: 2 }).map((_, i) => <Skeleton key={i} className="h-9" />)}</div>
          ) : upgradeTargets.length === 0 ? (
            <p className="text-sm text-muted-foreground">{t('subscriptions.change.noTargets')}</p>
          ) : (
            <div className="space-y-1.5">
              <Label>{t('subscriptions.change.target')}</Label>
              <Select
                items={Object.fromEntries(upgradeTargets.map((p) => [String(p.id), `${p.name} · ${fmtUSD(p.price_usd)}`]))}
                value={targetPlanId}
                onValueChange={(v) => { setTargetPlanId(v); changeMut.reset() }}
              >
                <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {upgradeTargets.map((p) => (
                    <SelectItem key={p.id} value={String(p.id)} label={`${p.name} · ${fmtUSD(p.price_usd)}`}>
                      {p.name} · {fmtUSD(p.price_usd)}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
              <p className="text-xs text-muted-foreground">{t('subscriptions.change.targetHint')}</p>
            </div>
          )}
          {/* D3：降级 / 余额不足两态用**冻结哨兵**区分；其余错误按状态码映射固定文案。 */}
          {changeHint === 'downgrade' && <p className="text-sm text-amber-700 dark:text-amber-400">{t('subscriptions.downgradeHint')}</p>}
          {changeHint === 'insufficient' && <p className="text-sm text-destructive">{t('subscriptions.insufficientBalance')}</p>}
          {changeMut.isError && changeHint == null && (
            <p className="text-sm text-destructive">{t(subscriptionErrorKey(errorStatus(changeMut.error)))}</p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => { setChangeOpen(false); changeMut.reset() }} disabled={changeMut.isPending}>{t('common.cancel')}</Button>
            <Button
              onClick={() => detailIsCurrent() && sub && canChange && choicesAreCurrent() && changeMut.mutate({ id: sub.id, targetPlanId: Number(targetPlanId) })}
              disabled={!canChange}
            >
              {changeMut.isPending ? t('common.saving') : t('subscriptions.actions.change')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
