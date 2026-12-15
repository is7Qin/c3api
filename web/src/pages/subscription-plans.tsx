// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 管理面套餐目录（spec subscription-console §4.2，设计 §13）。
//
// 三条契约在这里落地，改动前先读：
//  1. **上下架开关必须整行投影**：D2b 对 `SubscriptionPlanInput` 的每个 required 键
//     「在场且非 null」强制 ⇒ 只发 `{enabled}` 必 400。整行投影的唯一实现在
//     `lib/subscription.ts` 的 `planInputFromRow`（10 个 required 键 + description/
//     group_id，后者缺席会被整体替换清空）。软删行禁用开关（PUT 对软删行 400）。
//  2. **D6 确认框（必须做，不是可选）**：提交 `renew_at_current_price === true` 且
//     `shouldConfirmRenewPrice(prev, next)` 为真（新建 / 非 true → true）时，先弹三点
//     正文的确认框，确认后才 POST/PUT。true→true、true→false 不弹。
//  3. 金额只有 `components/fmt.ts` 与 `lib/subscription.ts`（`parseUSDInput`）：API 收
//     USD number，前端不做 USD→单位换算。
import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { motion } from 'framer-motion'
import { Loader2, Package, Pencil, Plus, Trash2 } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { api } from '@/App'
import { useDebounced } from '@/lib/use-debounced'
import {
  MAX_GRACE_DAYS,
  errorStatus,
  parseUSDInput,
  periodCountMax,
  periodLabel,
  planInputFromRow,
  shouldConfirmRenewPrice,
  subscriptionErrorKey,
  type PeriodKind,
} from '@/lib/subscription'
import { fmtUSD, formatDateTime } from '@/components/fmt'
import { PagePagination } from '@/components/page-pagination'
import { ListToolbar } from '@/components/list-toolbar'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Checkbox } from '@/components/ui/checkbox'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Switch } from '@/components/ui/switch'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { toast } from '@/components/ui/toast'
import { cn } from '@/lib/utils'
import type { components } from '@/lib/api/schema'

type SubscriptionPlan = components['schemas']['SubscriptionPlan']
type SubscriptionPlanInput = components['schemas']['SubscriptionPlanInput']

const PLAN_QUERY_KEY = ['subscription-plans'] as const
// 服务端 `page_size` 上限（openapi：maximum 1000）；PagePagination 的最大档恰好是 1000。
const FIRST_PAGE_SIZE = 20
const SEARCH_DEBOUNCE_MS = 300

// 错误面只映射到字面量 i18n key（不渲染服务端原文，spec §6/§10）：套餐保存的 409 是
// 「名字唯一冲突」（软删后名字仍被永久占用），比通用「状态冲突」有用得多。
type PlanMutateErrorKey =
  | 'subscriptions.plans.nameConflict'
  | 'subscriptions.errors.invalid'
  | 'subscriptions.errors.forbidden'
  | 'subscriptions.errors.notFound'
  | 'subscriptions.errors.conflict'
  | 'subscriptions.errors.disabled'
  | 'subscriptions.errors.failed'
const planMutateErrorKey = (e: unknown): PlanMutateErrorKey =>
  errorStatus(e) === 409 ? 'subscriptions.plans.nameConflict' : subscriptionErrorKey(errorStatus(e))

// 表单草稿（全部按文本存，提交前统一校验；金额与整数不在 state 里做类型转换）。
interface PlanForm {
  name: string
  description: string
  period_kind: PeriodKind
  period_count: string
  price_usd: string
  allowance_usd: string
  renew_at_current_price: boolean
  group_id: string
  concurrency_floor: string
  grace_days: string
  enabled: boolean
  sort: string
}

const emptyForm = (): PlanForm => ({
  name: '',
  description: '',
  period_kind: 'days',
  period_count: '30',
  price_usd: '',
  allowance_usd: '',
  renew_at_current_price: false,
  group_id: '',
  concurrency_floor: '0',
  grace_days: '0',
  enabled: true,
  sort: '0',
})

const formOf = (plan: SubscriptionPlan): PlanForm => ({
  name: plan.name,
  description: plan.description ?? '',
  period_kind: plan.period_kind,
  period_count: String(plan.period_count),
  price_usd: String(plan.price_usd),
  allowance_usd: String(plan.allowance_usd),
  renew_at_current_price: plan.renew_at_current_price,
  group_id: plan.group_id == null ? '' : String(plan.group_id),
  concurrency_floor: String(plan.concurrency_floor),
  grace_days: String(plan.grace_days),
  enabled: plan.enabled,
  sort: String(plan.sort),
})

// 非负整数解析：空串 ⇒ null（调用方决定是必填还是"可空"），非法 ⇒ undefined。
function parseIntInput(raw: string): number | null | undefined {
  const s = raw.trim()
  if (s === '') return null
  const n = Number(s)
  if (!Number.isFinite(n) || !Number.isInteger(n)) return undefined
  return n
}

// 表单校验失败时的**字面量** i18n key（不返回服务端文案，也不拼字符串——拼接的 key
// 逃过 tsc 与 extract 两道门，而叶子缺失时页面上会直接显示 key 原文）。
type PlanErrorKey =
  | 'subscriptions.plans.invalidName'
  | 'subscriptions.plans.invalidPeriodCount'
  | 'subscriptions.plans.invalidPrice'
  | 'subscriptions.plans.invalidAllowance'
  | 'subscriptions.plans.invalidGroup'
  | 'subscriptions.plans.invalidConcurrency'
  | 'subscriptions.plans.invalidGrace'
  | 'subscriptions.plans.invalidSort'

// 草稿 → 写模型。失败返回**字面量 i18n key**（不返回服务端文案，也不拼字符串）。
function buildPlanInput(form: PlanForm): { input: SubscriptionPlanInput } | { errorKey: PlanErrorKey } {
  const name = form.name.trim()
  if (name === '') return { errorKey: 'subscriptions.plans.invalidName' }
  const maxCount = periodCountMax(form.period_kind)
  const count = parseIntInput(form.period_count)
  if (count == null || count < 1 || count > maxCount) return { errorKey: 'subscriptions.plans.invalidPeriodCount' }
  const price = parseUSDInput(form.price_usd)
  if (price == null) return { errorKey: 'subscriptions.plans.invalidPrice' }
  const allowance = parseUSDInput(form.allowance_usd)
  if (allowance == null) return { errorKey: 'subscriptions.plans.invalidAllowance' }
  const group = parseIntInput(form.group_id)
  if (group === undefined || (group != null && group < 1)) return { errorKey: 'subscriptions.plans.invalidGroup' }
  const floor = parseIntInput(form.concurrency_floor)
  if (floor == null || floor < 0) return { errorKey: 'subscriptions.plans.invalidConcurrency' }
  const grace = parseIntInput(form.grace_days)
  if (grace == null || grace < 0 || grace > MAX_GRACE_DAYS) return { errorKey: 'subscriptions.plans.invalidGrace' }
  const sort = parseIntInput(form.sort)
  if (sort == null) return { errorKey: 'subscriptions.plans.invalidSort' }
  return {
    input: {
      name,
      description: form.description,
      period_kind: form.period_kind,
      period_count: count,
      price_usd: price,
      allowance_usd: allowance,
      renew_at_current_price: form.renew_at_current_price,
      group_id: group,
      concurrency_floor: floor,
      grace_days: grace,
      enabled: form.enabled,
      sort,
    },
  }
}

// 周期徽标：`(kind, count)` 两维，不写死「月」。
function PeriodBadge({ kind, count }: { kind: PeriodKind; count: number }) {
  const { t } = useTranslation()
  const label = periodLabel(kind, count)
  return <span className="tabular-nums">{t(label.key, { count: label.count })}</span>
}

export default function SubscriptionPlans() {
  const { t } = useTranslation()
  const qc = useQueryClient()

  const [page, setPage] = useState(1)
  const [pageSize, setPageSize] = useState(FIRST_PAGE_SIZE)
  const [search, setSearch] = useState('')
  const searchDebounced = useDebounced(search.trim(), SEARCH_DEBOUNCE_MS)
  // 管理面默认含软删行（include_deleted 缺省 true）：排错/审计要知道名字被谁占着。
  const [includeDeleted, setIncludeDeleted] = useState(true)

  const listQ = useQuery({
    queryKey: [...PLAN_QUERY_KEY, { page, page_size: pageSize, search: searchDebounced, include_deleted: includeDeleted }],
    queryFn: () =>
      api.listSubscriptionPlans({
        page,
        page_size: pageSize,
        search: searchDebounced === '' ? undefined : searchDebounced,
        include_deleted: includeDeleted,
      }),
  })
  const rows = listQ.data?.items ?? []
  const total = listQ.data?.total ?? 0

  // 末页死胡同守卫：删除/筛选把当前页清空时回第 1 页（否则空态页无返回入口）。
  useEffect(() => {
    if (!listQ.isLoading && !listQ.isError && rows.length === 0 && page > 1) setPage(1)
  }, [listQ.isLoading, listQ.isError, rows.length, page])

  const invalidatePlans = () => {
    qc.invalidateQueries({ queryKey: PLAN_QUERY_KEY })
    // 订阅页的升级候选只列 canUpgrade 的目标；套餐改了条款就要重取。
    qc.invalidateQueries({ queryKey: ['subscriptions'] })
  }

  const createMut = useMutation({
    mutationFn: (input: SubscriptionPlanInput) => api.createSubscriptionPlan(input),
    onSuccess: () => {
      invalidatePlans()
      setEditing(null)
      toast.add({ title: t('subscriptions.plans.saved'), type: 'success' })
    },
  })
  const updateMut = useMutation({
    mutationFn: (v: { id: number; input: SubscriptionPlanInput }) => api.updateSubscriptionPlan(v.id, v.input),
    onSuccess: () => {
      invalidatePlans()
      setEditing(null)
      toast.add({ title: t('subscriptions.plans.saved'), type: 'success' })
    },
  })
  const toggleMut = useMutation({
    mutationFn: (v: { plan: SubscriptionPlan; enabled: boolean }) =>
      api.updateSubscriptionPlan(v.plan.id, { ...planInputFromRow(v.plan), enabled: v.enabled }),
    onSuccess: () => invalidatePlans(),
  })
  const deleteMut = useMutation({
    mutationFn: (id: number) => api.deleteSubscriptionPlan(id),
    onSuccess: () => {
      invalidatePlans()
      setDeleting(null)
      toast.add({ title: t('subscriptions.plans.deleted'), type: 'success' })
    },
  })

  // —— 编辑/新建对话框 ——
  const [editing, setEditing] = useState<SubscriptionPlan | 'new' | null>(null)
  const [form, setForm] = useState<PlanForm>(emptyForm())
  const [formErr, setFormErr] = useState<string | null>(null)
  // 编辑器里的行是「列表快照」而不是最新行（`getSubscriptionPlan` 失败）时就地提示。
  const [editStale, setEditStale] = useState(false)
  // D6：待确认的写模型（确认框关闭前不提交）。
  const [pendingInput, setPendingInput] = useState<SubscriptionPlanInput | null>(null)
  const [deleting, setDeleting] = useState<SubscriptionPlan | null>(null)

  // 开框入口一律先 `reset()`（照 pages/user/keys.tsx 与本仓 subscriptions.tsx 先例）：
  // mutation 的 error 会跨次保留，而框内 saveError 是**无条件渲染**的 ⇒ 不 reset 就会把
  // 上一轮保存失败（名字冲突 / D6 被拒的 409）当成这一次的结果展示在对话框里。
  // 两个保存 mutation 共用同一条错误条，所以两个入口都要一起清。
  const openEditor = (row: SubscriptionPlan, stale: boolean) => {
    createMut.reset()
    updateMut.reset()
    setForm(formOf(row))
    setFormErr(null)
    setEditStale(stale)
    setEditing(row)
  }
  const openNew = () => {
    createMut.reset()
    updateMut.reset()
    setForm(emptyForm())
    setFormErr(null)
    setEditStale(false)
    setEditing('new')
  }
  // 打开编辑器先取**最新一行**：列表行是上一次列表查询的投影，上下架/改名/软删都发生在
  // 别处，`SubscriptionPlanInput` 又是整体替换 ⇒ 拿旧行保存会静默把别的字段写回去。
  // 读失败退回列表行并就地提示（编辑入口不该被一次读失败挡住）。
  const editFetch = useMutation({
    mutationFn: (plan: SubscriptionPlan) => api.getSubscriptionPlan(plan.id),
    onSuccess: (fresh) => openEditor(fresh, false),
    onError: (_err, plan) => openEditor(plan, true),
  })
  const openEdit = (plan: SubscriptionPlan) => {
    editFetch.reset()
    editFetch.mutate(plan)
  }
  const closeEditor = () => {
    if (createMut.isPending || updateMut.isPending || editFetch.isPending) return
    setEditing(null)
    setPendingInput(null)
    setFormErr(null)
    setEditStale(false)
  }
  const updateForm = (patch: Partial<PlanForm>) => {
    setForm((f) => ({ ...f, ...patch }))
    setFormErr(null)
  }
  const commit = (input: SubscriptionPlanInput) => {
    if (editing === 'new') createMut.mutate(input)
    else if (editing) updateMut.mutate({ id: editing.id, input })
  }
  // 提交入口：先校验 → 再判 D6 → 必弹则停在确认框，否则直接提交。
  const submit = () => {
    const built = buildPlanInput(form)
    if ('errorKey' in built) {
      setFormErr(t(built.errorKey))
      return
    }
    const prev = editing === 'new' || editing === null ? undefined : editing.renew_at_current_price
    if (shouldConfirmRenewPrice(prev, built.input.renew_at_current_price)) {
      setPendingInput(built.input)
      return
    }
    commit(built.input)
  }

  const periodItems = { days: t('subscriptions.plans.fields.periodDays'), months: t('subscriptions.plans.fields.periodMonths') }
  const saveError = createMut.error ?? updateMut.error
  const mutationError = saveError ?? toggleMut.error ?? deleteMut.error
  const busy = createMut.isPending || updateMut.isPending

  return (
    <div className="space-y-6">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">{t('subscriptions.plans.title')}</h1>
          <p className="text-sm text-muted-foreground">{t('subscriptions.plans.subtitle')}</p>
        </div>
        <Button onClick={openNew}><Plus /> {t('subscriptions.plans.new')}</Button>
      </div>

      <ListToolbar name={search} onNameChange={setSearch} placeholder={t('subscriptions.plans.searchPlaceholder')}>
        <label className="flex items-center gap-2 text-sm text-muted-foreground">
          <Checkbox checked={includeDeleted} onCheckedChange={(c) => { setIncludeDeleted(c === true); setPage(1) }} />
          {t('subscriptions.plans.includeDeleted')}
        </label>
      </ListToolbar>

      {mutationError && !editing && !deleting && (
        <p className="text-sm text-destructive">{t(planMutateErrorKey(mutationError))}</p>
      )}

      {listQ.isError ? (
        <div className="flex flex-wrap items-center gap-2">
          <p className="text-sm text-destructive">{t('subscriptions.errors.loadFailed')}</p>
          <Button variant="outline" size="sm" onClick={() => listQ.refetch()}>{t('subscriptions.errors.retry')}</Button>
        </div>
      ) : listQ.isLoading ? (
        <div className="space-y-2">{Array.from({ length: 4 }).map((_, i) => <Skeleton key={i} className="h-12" />)}</div>
      ) : rows.length === 0 ? (
        <motion.div initial={{ opacity: 0, y: 12 }} animate={{ opacity: 1, y: 0 }} transition={{ duration: 0.25 }}>
          <Card className="flex flex-col items-center gap-2 py-12 text-muted-foreground">
            <Package className="size-10" />
            <p className="font-medium">{searchDebounced === '' ? t('subscriptions.plans.empty') : t('subscriptions.plans.filterEmpty')}</p>
            {searchDebounced === '' && <p className="text-sm">{t('subscriptions.plans.emptyDesc')}</p>}
            <Button className="mt-2" onClick={openNew}><Plus /> {t('subscriptions.plans.new')}</Button>
          </Card>
        </motion.div>
      ) : (
        <>
          <ScrollArea data-od-id="table-scroll-subscription-plans" className="rounded-[14px] border border-[rgba(19,45,83,0.26)] bg-[color:var(--glass-card-light)] shadow-[inset_0_1px_0_rgba(255,255,255,0.5),0_10px_36px_rgba(19,45,83,0.16)] backdrop-blur-[var(--glass-blur)] dark:bg-[color:var(--glass-card-dark)] dark:shadow-[inset_0_1px_0_rgba(255,255,255,0.07),0_10px_36px_rgba(2,6,14,0.5)] dark:border-[rgba(148,180,220,0.32)]" showHorizontal>
            <Table className="min-w-[1100px]" containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
              <TableHeader>
                <TableRow>
                  <TableHead>ID</TableHead>
                  <TableHead>{t('subscriptions.plans.table.name')}</TableHead>
                  <TableHead>{t('subscriptions.plans.table.period')}</TableHead>
                  <TableHead>{t('subscriptions.plans.table.price')}</TableHead>
                  <TableHead>{t('subscriptions.plans.table.allowance')}</TableHead>
                  <TableHead>{t('subscriptions.plans.table.renew')}</TableHead>
                  <TableHead>{t('subscriptions.plans.table.enabled')}</TableHead>
                  <TableHead>{t('subscriptions.plans.table.sort')}</TableHead>
                  <TableHead>{t('subscriptions.plans.table.deletedAt')}</TableHead>
                  <TableHead className="text-right">{t('subscriptions.plans.table.actions')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody className="[&_td]:py-3">
                {rows.map((plan) => {
                  const softDeleted = plan.deleted_at != null
                  return (
                    <TableRow key={plan.id} className={cn(softDeleted && 'opacity-60')}>
                      <TableCell className="tabular-nums">{plan.id}</TableCell>
                      <TableCell>
                        <div className="font-medium">{plan.name}</div>
                        {plan.description && <div className="max-w-64 truncate text-xs text-muted-foreground" title={plan.description}>{plan.description}</div>}
                      </TableCell>
                      <TableCell><PeriodBadge kind={plan.period_kind} count={plan.period_count} /></TableCell>
                      <TableCell className="tabular-nums">{fmtUSD(plan.price_usd)}</TableCell>
                      <TableCell className="tabular-nums">{fmtUSD(plan.allowance_usd)}</TableCell>
                      <TableCell>
                        <Badge variant="secondary" className={cn('gap-1', plan.renew_at_current_price ? 'text-amber-700 dark:text-amber-400' : 'text-muted-foreground')}>
                          {plan.renew_at_current_price ? t('subscriptions.plans.renewCurrent') : t('subscriptions.plans.renewLocked')}
                        </Badge>
                      </TableCell>
                      <TableCell>
                        {/* 软删行禁用开关：PUT 对软删行 400（D2b 契约）。 */}
                        <Switch
                          checked={plan.enabled}
                          disabled={softDeleted || toggleMut.isPending}
                          onCheckedChange={(c) => toggleMut.mutate({ plan, enabled: c === true })}
                          aria-label={t('subscriptions.plans.table.enabled')}
                        />
                      </TableCell>
                      <TableCell className="tabular-nums">{plan.sort}</TableCell>
                      <TableCell className="text-xs text-muted-foreground">
                        {softDeleted ? formatDateTime(plan.deleted_at ?? undefined) : '—'}
                      </TableCell>
                      <TableCell className="text-right">
                        <div className="flex justify-end gap-1">
                          {/* 打开前要取最新一行：取数期间图标转圈（同 upstream-models-dialog 先例），
                              避免「点了没反应」。 */}
                          <Button variant="ghost" size="icon-sm" title={t('common.edit')} disabled={editFetch.isPending} onClick={() => openEdit(plan)}>
                            {editFetch.isPending ? <Loader2 className="animate-spin" /> : <Pencil />}
                          </Button>
                          <Button
                            variant="ghost"
                            size="icon-sm"
                            className="text-destructive"
                            title={t('common.delete')}
                            disabled={softDeleted || deleteMut.isPending}
                            onClick={() => { deleteMut.reset(); setDeleting(plan) }}
                          >
                            <Trash2 />
                          </Button>
                        </div>
                      </TableCell>
                    </TableRow>
                  )
                })}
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

      {/* —— 新建 / 编辑 —— */}
      <Dialog open={editing !== null} onOpenChange={(o) => { if (!o) closeEditor() }}>
        <DialogContent className="sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle>{editing === 'new' ? t('subscriptions.plans.newTitle') : t('subscriptions.plans.editTitle')}</DialogTitle>
            <DialogDescription>{t('subscriptions.plans.editDesc')}</DialogDescription>
          </DialogHeader>
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div className="space-y-1.5 sm:col-span-2">
              <Label htmlFor="plan-name">{t('subscriptions.plans.fields.name')}</Label>
              <Input id="plan-name" value={form.name} onChange={(e) => updateForm({ name: e.target.value })} />
            </div>
            <div className="space-y-1.5 sm:col-span-2">
              <Label htmlFor="plan-desc">{t('subscriptions.plans.fields.description')}</Label>
              <Input id="plan-desc" value={form.description} onChange={(e) => updateForm({ description: e.target.value })} />
            </div>
            <div className="space-y-1.5">
              <Label>{t('subscriptions.plans.fields.periodKind')}</Label>
              <Select items={periodItems} value={form.period_kind} onValueChange={(v) => updateForm({ period_kind: v as PeriodKind })}>
                <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="days" label={periodItems.days}>{periodItems.days}</SelectItem>
                  <SelectItem value="months" label={periodItems.months}>{periodItems.months}</SelectItem>
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="plan-count">{t('subscriptions.plans.fields.periodCount')}</Label>
              <Input id="plan-count" type="number" min={1} max={periodCountMax(form.period_kind)} value={form.period_count} onChange={(e) => updateForm({ period_count: e.target.value })} />
              <p className="text-xs text-muted-foreground">
                {form.period_kind === 'months' ? t('subscriptions.plans.fields.periodHintMonths') : t('subscriptions.plans.fields.periodHintDays')}
              </p>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="plan-price">{t('subscriptions.plans.fields.priceUsd')}</Label>
              <Input id="plan-price" type="number" min={0} step={0.01} value={form.price_usd} onChange={(e) => updateForm({ price_usd: e.target.value })} />
              <p className="text-xs text-muted-foreground">{t('subscriptions.plans.fields.priceHint')}</p>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="plan-allowance">{t('subscriptions.plans.fields.allowanceUsd')}</Label>
              <Input id="plan-allowance" type="number" min={0} step={0.01} value={form.allowance_usd} onChange={(e) => updateForm({ allowance_usd: e.target.value })} />
              <p className="text-xs text-muted-foreground">{t('subscriptions.plans.fields.allowanceHint')}</p>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="plan-group">{t('subscriptions.plans.fields.groupId')}</Label>
              <Input id="plan-group" type="number" min={1} value={form.group_id} placeholder={t('subscriptions.plans.fields.groupNone')} onChange={(e) => updateForm({ group_id: e.target.value })} />
              <p className="text-xs text-muted-foreground">{t('subscriptions.plans.fields.groupHint')}</p>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="plan-floor">{t('subscriptions.plans.fields.concurrencyFloor')}</Label>
              <Input id="plan-floor" type="number" min={0} value={form.concurrency_floor} onChange={(e) => updateForm({ concurrency_floor: e.target.value })} />
              <p className="text-xs text-muted-foreground">{t('subscriptions.plans.fields.concurrencyHint')}</p>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="plan-grace">{t('subscriptions.plans.fields.graceDays')}</Label>
              <Input id="plan-grace" type="number" min={0} max={MAX_GRACE_DAYS} value={form.grace_days} onChange={(e) => updateForm({ grace_days: e.target.value })} />
              <p className="text-xs text-muted-foreground">{t('subscriptions.plans.fields.graceHint')}</p>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="plan-sort">{t('subscriptions.plans.fields.sort')}</Label>
              <Input id="plan-sort" type="number" value={form.sort} onChange={(e) => updateForm({ sort: e.target.value })} />
              <p className="text-xs text-muted-foreground">{t('subscriptions.plans.fields.sortHint')}</p>
            </div>
            <div className="flex items-start gap-2 sm:col-span-2">
              <Switch id="plan-enabled" checked={form.enabled} onCheckedChange={(c) => updateForm({ enabled: c === true })} />
              <div>
                <Label htmlFor="plan-enabled">{t('subscriptions.plans.fields.enabled')}</Label>
                <p className="text-xs text-muted-foreground">{t('subscriptions.plans.fields.enabledHint')}</p>
              </div>
            </div>
            <div className="flex items-start gap-2 sm:col-span-2">
              <Switch id="plan-renew" checked={form.renew_at_current_price} onCheckedChange={(c) => updateForm({ renew_at_current_price: c === true })} />
              <div>
                <Label htmlFor="plan-renew">{t('subscriptions.plans.fields.renewAtCurrentPrice')}</Label>
                <p className="text-xs text-muted-foreground">{t('subscriptions.plans.fields.renewHint')}</p>
              </div>
            </div>
          </div>
          {editStale && <p className="text-xs text-amber-700 dark:text-amber-400">{t('subscriptions.plans.staleRow')}</p>}
          {formErr && <p className="text-sm text-destructive">{formErr}</p>}
          {saveError && <p className="text-sm text-destructive">{t(planMutateErrorKey(saveError))}</p>}
          <DialogFooter>
            <Button variant="outline" onClick={closeEditor} disabled={busy}>{t('common.cancel')}</Button>
            <Button onClick={submit} disabled={busy}>{busy ? t('common.saving') : t('common.save')}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— D6 确认框（开启「按现价续费」必弹；三点正文照设计 §13:737） —— */}
      <Dialog open={pendingInput !== null} onOpenChange={(o) => { if (!o) setPendingInput(null) }}>
        <DialogContent className="sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>{t('subscriptions.plans.renewConfirm.title')}</DialogTitle>
            <DialogDescription>{t('subscriptions.plans.renewConfirm.p1')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-2 text-sm">
            <p>{t('subscriptions.plans.renewConfirm.p2')}</p>
            <p>{t('subscriptions.plans.renewConfirm.p3')}</p>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setPendingInput(null)} disabled={busy}>{t('subscriptions.plans.renewConfirm.cancel')}</Button>
            <Button
              onClick={() => {
                const input = pendingInput
                setPendingInput(null)
                if (input) commit(input)
              }}
              disabled={busy}
            >
              {t('subscriptions.plans.renewConfirm.confirm')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 删除（软删）二次确认 —— */}
      <Dialog open={deleting !== null} onOpenChange={(o) => { if (!o && !deleteMut.isPending) setDeleting(null) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('subscriptions.plans.deleteTitle')}</DialogTitle>
            <DialogDescription>{t('subscriptions.plans.deleteDesc', { name: deleting?.name ?? '' })}</DialogDescription>
          </DialogHeader>
          {deleteMut.error && <p className="text-sm text-destructive">{t(subscriptionErrorKey(errorStatus(deleteMut.error)))}</p>}
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeleting(null)} disabled={deleteMut.isPending}>{t('common.cancel')}</Button>
            <Button variant="destructive" onClick={() => deleting && deleteMut.mutate(deleting.id)} disabled={deleteMut.isPending}>
              {deleteMut.isPending ? t('common.deleting') : t('subscriptions.plans.deleteConfirm')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
