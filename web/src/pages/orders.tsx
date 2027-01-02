// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 订单列表、筛选和详情只认各自 GET。人工收款和关单共用一次性确认框。
import { useEffect, useMemo, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { AlertTriangle, ArrowDownUp, CircleCheck, Filter, Lock, RefreshCw, X } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { asPlainKey } from '@/lib/i18n'
import { api } from '@/App'
import { ApiError } from '@/lib/api/client'
import { Pagination } from '@/components/pagination'
import { currentRead, gatewayReceiptKey, validId, type OrderIntent } from '@/lib/order-confirmation'
import { orderRefreshKeys } from '@/lib/wallet-mode'
import { OrderConfirmationDialog } from './order-confirmation'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { toast } from '@/components/ui/toast'
import { formatDateTime } from '@/components/fmt'
import { cn } from '@/lib/utils'
import type { components } from '@/lib/api/schema.d.ts'

type OrderDetail = components['schemas']['OrderDetail']
type OrderStatus = components['schemas']['OrderStatus']
type OrderResult = Pick<OrderDetail, 'id' | 'user_id' | 'status' | 'kind' | 'admin_actions'>
type ReceiptEffect = components['schemas']['OrderReceipt']['effect']

const STATUSES: OrderStatus[] = ['pending', 'paid', 'closed']
// 服务端上限 100（openapi /orders 的 limit maximum）——分页条必须传同一个集合，
// 否则选中 1000 时服务端钳制、本地页码与总数对不上。
const PAGE_SIZES = [10, 20, 50, 100]

// 状态徽章（与用户钱包页同款点状徽章，颜色语义一致）。
function StatusBadge({ status }: { status: OrderStatus }) {
  const { t } = useTranslation()
  const tone =
    status === 'paid'
      ? 'text-emerald-700 dark:text-emerald-400'
      : status === 'pending'
        ? 'text-amber-700 dark:text-amber-400'
        : 'text-muted-foreground'
  const dot = status === 'paid' ? 'bg-emerald-500' : status === 'pending' ? 'bg-amber-500' : 'bg-muted-foreground/60'
  return (
    <Badge variant="secondary" className={cn('gap-1.5', tone)}>
      <span className={cn('size-1.5 shrink-0 rounded-full', dot)} />
      {t(`orders.status.${status}`)}
    </Badge>
  )
}

// fail_reason 徽章：closed（已付款却收到关单/关单后成功）与 internal（网关应重试）
// 是最需要人介入的两类，单独着色；null = 无异常。
function FailReasonBadge({ reason }: { reason?: string | null }) {
  const { t } = useTranslation()
  if (!reason) return <span className="text-xs text-muted-foreground">—</span>
  const urgent = reason === 'closed' || reason === 'internal'
  return (
    <Badge
      variant="secondary"
      className={cn('gap-1', urgent ? 'text-red-700 dark:text-red-400' : 'text-amber-700 dark:text-amber-400')}
    >
      {urgent && <AlertTriangle className="size-3" />}
      {t(asPlainKey(`orders.failReason.${reason}`))}
    </Badge>
  )
}

// prettyRawJSON 把 raw_notify 折成缩进 JSON；解析失败（历史脏数据/截断前缀）原文直出。
function prettyRawJSON(raw?: string | null): string {
  if (!raw) return ''
  try {
    return JSON.stringify(JSON.parse(raw), null, 2)
  } catch {
    return raw
  }
}

function ActionHistory({ actions }: { actions: components['schemas']['OrderAdminAction'][] }) {
  const { t } = useTranslation()
  const labels = {
    force_pay: t('orders.manual.forcePay'), manual_credit: t('orders.manual.credit'),
    manual_link: t('orders.manual.link'), close: t('orders.forceLabel'),
  }
  return (
    <section className="space-y-2 border-t pt-3 text-sm [overflow-wrap:anywhere]">
      <h3 className="font-medium">{t('orders.manual.history')}</h3>
      {actions.length === 0 && <p className="text-muted-foreground">{t('orders.manual.noHistory')}</p>}
      {actions.map(a => (
        <div key={a.action} className="space-y-1 border-l-2 pl-3">
          <p className="font-medium">{labels[a.action]}</p>
          <p className="text-xs text-muted-foreground">{formatDateTime(a.created_at)} · {t('orders.manual.operator')} #{a.actor_id}</p>
          {a.from_status && <p>{t('orders.manual.from')} · {t(`orders.status.${a.from_status}`)}</p>}
          {a.receipt_ref && <p>{t('orders.manual.ref')} · <code>{a.receipt_ref}</code></p>}
          {a.balance_log_id != null && <p>{t('orders.manual.adjustment')} #{a.balance_log_id} · {formatDateTime(a.balance_log_created_at ?? undefined)}</p>}
          {a.override_used != null && <p>{a.override_used ? t('orders.manual.override') : t('orders.manual.verifiedClose')}</p>}
          <p className="whitespace-pre-wrap">{t('orders.manual.reason')} · {a.reason}</p>
        </div>
      ))}
    </section>
  )
}

export default function Orders() {
  const { t } = useTranslation()
  const qc = useQueryClient()

  // —— 过滤（状态选择立即生效，用户 ID 和订单号只在点查询或按回车时提交）——
  const [userIdDraft, setUserIdDraft] = useState('')
  const [outTradeNoDraft, setOutTradeNoDraft] = useState('')
  const [userId, setUserId] = useState<number | undefined>(undefined)
  const [outTradeNo, setOutTradeNo] = useState('')
  const [status, setStatus] = useState<'all' | OrderStatus>('all')
  const [offset, setOffset] = useState(0)
  const [limit, setLimit] = useState(20)

  const applyFilters = () => {
    const uid = userIdDraft.trim() === '' ? undefined : Number(userIdDraft)
    setUserId(uid != null && Number.isFinite(uid) ? uid : undefined)
    setOutTradeNo(outTradeNoDraft.trim())
    setOffset(0)
  }
  const resetFilters = () => {
    setUserIdDraft('')
    setOutTradeNoDraft('')
    setUserId(undefined)
    setOutTradeNo('')
    setStatus('all')
    setOffset(0)
  }
  const hasFilters = userId !== undefined || outTradeNo !== '' || status !== 'all'

  const ordersQ = useQuery({
    queryKey: ['orders', { user_id: userId, status, out_trade_no: outTradeNo, limit, offset }],
    queryFn: () =>
      api.listOrders({
        user_id: userId,
        status: status === 'all' ? undefined : status,
        out_trade_no: outTradeNo || undefined,
        limit,
        offset,
      }),
  })
  const rows = ordersQ.data?.rows ?? []
  const total = ordersQ.data?.total ?? 0

  // 末页死胡同守卫：过滤后当前页被清空 → 回到第一页（页 1 空 = 真的没有数据）
  useEffect(() => {
    if (!ordersQ.isLoading && !ordersQ.isError && rows.length === 0 && offset > 0) setOffset(0)
  }, [ordersQ.isLoading, ordersQ.isError, rows.length, offset])

  // —— 详情抽屉 ——
  const [detailId, setDetailId] = useState<number | null>(null)
  const detailQ = useQuery({
    queryKey: ['order', detailId],
    queryFn: () => api.getOrder(detailId as number),
    enabled: detailId != null,
  })
  const detail = detailQ.data
  const [action, setAction] = useState<OrderIntent['action'] | null>(null)
  const invalidateBeneficiary = ({ id, user_id: uid, status, kind, admin_actions }: OrderResult, effect?: ReceiptEffect) => {
    const linked = effect === 'existing_credit_linked' || admin_actions?.some(a => a.action === 'manual_link')
    const paid = status === 'paid' && !linked
    const subscription = effect === 'subscription_issued' || kind === 'subscription'
    if (paid) {
      void qc.invalidateQueries({ queryKey: ['users'] })
      void qc.invalidateQueries({ queryKey: ['admin', 'balance-logs', uid] })
      if (subscription) {
        void qc.invalidateQueries({ queryKey: ['admin', 'temp-balances', uid] })
        void qc.invalidateQueries({ queryKey: ['subscriptions'] })
      }
    }
    const me = qc.getQueryData<components['schemas']['User']>(['user', 'me'])
    if (!me?.ID || me.ID === uid) {
      for (const queryKey of orderRefreshKeys(status)) void qc.invalidateQueries({ queryKey })
      void qc.invalidateQueries({ queryKey: ['user', 'order', id] })
      if (paid) void qc.invalidateQueries({ queryKey: subscription ? ['user', 'subscriptions', uid] : ['user', 'redemptions'] })
    }
  }

  const refresh = async (id: number | null, receipt?: OrderResult) => {
    void qc.invalidateQueries({ queryKey: ['orders'] })
    if (id == null) return
    const queryKey = ['order', id]
    // 旧 GET 即使晚到也不能盖掉这次读；离开过的目标只更新缓存，不再打开抽屉。
    await qc.cancelQueries({ queryKey })
    await qc.invalidateQueries({ queryKey, refetchType: 'all' })
    if (receipt?.status === 'paid') return // 已按不可逆的付款回执处理
    // 关单可能未拿到回执，也可能随后被补收。首次和手动重读都取实际终态，读失败才用本次回执。
    const latest = qc.getQueryState<OrderDetail>(queryKey)
    const result = latest?.status === 'success' ? latest.data : receipt
    if (result && (receipt || result.status !== 'pending')) invalidateBeneficiary(result)
  }
  const completed = (result: OrderResult, effect?: ReceiptEffect) => {
    if (result.status === 'paid') invalidateBeneficiary(result, effect)
    void refresh(result.id, result)
  }

  const sync = useMutation({
    mutationFn: (o: Pick<OrderDetail, 'id' | 'kind'>) => api.syncOrder(o.id),
    onSuccess: (res, original) => {
      const order = { ...res.order, kind: original.kind }
      completed(order)
      toast.add({ type: 'success', title: t(gatewayReceiptKey('sync', order, res.credited)) })
    },
    onError: (_, original) => {
      refresh(original.id)
      toast.add({ title: t('orders.syncFailed'), type: 'error' })
    },
  })

  const resolve = useMutation({
    mutationFn: (id: number) => api.resolveOrder(id),
    onSuccess: res => {
      refresh(res.order.id)
      toast.add({ title: t('orders.resolved'), type: 'success' })
    },
    onError: (e, id) => {
      refresh(id)
      toast.add({ title: e instanceof ApiError && e.status === 409 ? t('orders.alreadyResolved') : t('orders.resolveFailed'), type: 'error' })
    },
  })

  const canSync = detail?.status === 'pending'
  const canClose = detail?.status === 'pending'
  const canResolve = !!detail && !detail.resolved_at && !!detail.fail_reason
  const ready = detail && validId(detail.id) && validId(detail.user_id) && detail.id === detailId && detailQ.fetchStatus === 'idle'
    && currentRead(qc.getQueryState(['order', detailId]), detail)
  const busy = !ready || sync.isPending || resolve.isPending || !!action

  const statusItems = useMemo(
    () => Object.fromEntries([['all', t('orders.all')], ...STATUSES.map(s => [s, t(`orders.status.${s}`)])]),
    [t],
  )
  const rawText = useMemo(() => prettyRawJSON(detail?.raw_notify), [detail?.raw_notify])

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">{t('orders.title')}</h1>
          <p className="text-sm text-muted-foreground">{t('orders.subtitle')}</p>
        </div>
        <Button disabled={!!action} onClick={() => setAction('manual')}>{t('orders.manual.add')}</Button>
      </div>

      {/* —— 过滤工具栏 —— */}
      <div className="flex flex-wrap items-end gap-2 rounded-lg border p-3">
        <div className="space-y-1">
          <Label htmlFor="orders-user-id" className="text-xs">{t('orders.filterUserId')}</Label>
          <Input
            id="orders-user-id"
            inputMode="numeric"
            className="w-32"
            value={userIdDraft}
            onChange={e => setUserIdDraft(e.target.value)}
            onKeyDown={e => { if (e.key === 'Enter') applyFilters() }}
          />
        </div>
        <div className="space-y-1">
          <Label className="text-xs">{t('orders.filterStatus')}</Label>
          <Select
            items={statusItems}
            value={status}
            onValueChange={v => { setStatus(v as 'all' | OrderStatus); setOffset(0) }}
          >
            <SelectTrigger size="default" className="w-40" aria-label={t('orders.filterStatus')}>
              <SelectValue placeholder={t('orders.filterStatus')} />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="all" label={t('orders.all')}>{t('orders.all')}</SelectItem>
              {STATUSES.map(s => (
                <SelectItem key={s} value={s} label={t(`orders.status.${s}`)}>{t(`orders.status.${s}`)}</SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        <div className="space-y-1">
          <Label htmlFor="orders-out-trade-no" className="text-xs">{t('orders.filterOutTradeNo')}</Label>
          <Input
            id="orders-out-trade-no"
            className="w-64 font-mono text-sm"
            value={outTradeNoDraft}
            onChange={e => setOutTradeNoDraft(e.target.value)}
            onKeyDown={e => { if (e.key === 'Enter') applyFilters() }}
            placeholder="P2026…"
            spellCheck={false}
            autoComplete="off"
          />
        </div>
        <Button onClick={applyFilters}><Filter /> {t('orders.apply')}</Button>
        {hasFilters && <Button variant="ghost" onClick={resetFilters}><X /> {t('list.reset')}</Button>}
        <Button variant="ghost" onClick={() => ordersQ.refetch()} disabled={ordersQ.isFetching}>
          <RefreshCw className={cn(ordersQ.isFetching && 'animate-spin')} /> {t('orders.refresh')}
        </Button>
      </div>

      {ordersQ.isError ? (
        <p role="alert" className="text-sm text-destructive">{t('orders.manual.listFailed')}</p>
      ) : ordersQ.isLoading ? (
        <div className="space-y-2">
          {Array.from({ length: 5 }).map((_, i) => <Skeleton key={i} className="h-12" />)}
        </div>
      ) : rows.length === 0 ? (
        <Card className="flex flex-col items-center gap-2 py-12 text-muted-foreground">
          <ArrowDownUp className="size-10" />
          <p className="font-medium">{hasFilters ? t('orders.filterEmpty') : t('orders.emptyTitle')}</p>
          {!hasFilters && <p className="text-sm">{t('orders.emptyDesc')}</p>}
        </Card>
      ) : (
        <>
          <ScrollArea
            data-od-id="table-scroll-orders"
            className="rounded-[14px] border border-[rgba(19,45,83,0.26)] bg-[color:var(--glass-card-light)] shadow-[inset_0_1px_0_rgba(255,255,255,0.5),0_10px_36px_rgba(19,45,83,0.16)] backdrop-blur-[var(--glass-blur)] dark:bg-[color:var(--glass-card-dark)] dark:shadow-[inset_0_1px_0_rgba(255,255,255,0.07),0_10px_36px_rgba(2,6,14,0.5)] dark:border-[rgba(148,180,220,0.32)]"
            showHorizontal
          >
            <Table className="min-w-[1240px]" containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
              <TableHeader>
                <TableRow>
                  <TableHead>ID</TableHead>
                  <TableHead>{t('orders.table.orderNo')}</TableHead>
                  <TableHead>{t('orders.table.userId')}</TableHead>
                  <TableHead>{t('orders.table.status')}</TableHead>
                  <TableHead>{t('orders.table.amount')}</TableHead>
                  <TableHead>{t('orders.table.payAmount')}</TableHead>
                  <TableHead>{t('orders.table.channel')}</TableHead>
                  {/* 上游账户快照（account_key）：按上游对账的索引键，也是「哪个账户收的钱」 */}
                  <TableHead>{t('orders.table.accountKey')}</TableHead>
                  <TableHead>{t('orders.table.failReason')}</TableHead>
                  <TableHead>{t('orders.table.createdAt')}</TableHead>
                  <TableHead className="text-right">{t('orders.table.actions')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody className="[&_td]:py-3">
                {rows.map(o => (
                  <TableRow key={o.id} data-state={detailId === o.id ? 'selected' : undefined}>
                    <TableCell className="tabular-nums">{o.id}</TableCell>
                    <TableCell><code className="font-mono text-sm">{o.order_no}</code></TableCell>
                    <TableCell className="tabular-nums">#{o.user_id}</TableCell>
                    <TableCell><StatusBadge status={o.status} /></TableCell>
                    <TableCell className="tabular-nums">{o.amount_usd} USD</TableCell>
                    <TableCell className="tabular-nums">{o.pay_amount} {o.currency}</TableCell>
                    <TableCell className="text-xs text-muted-foreground">{o.provider === 'manual'
                      ? <Badge variant="outline">{t('orders.manual.source')}</Badge> : `${o.pay_type} · ${o.provider}`}</TableCell>
                    <TableCell><code className="font-mono text-xs">{o.account_key}</code></TableCell>
                    <TableCell><FailReasonBadge reason={o.fail_reason} /></TableCell>
                    <TableCell>{formatDateTime(o.created_at)}</TableCell>
                    <TableCell className="text-right">
                      <Button variant="outline" size="sm" disabled={!validId(o.id) || !!action} onClick={() => setDetailId(o.id)}>
                        {t('orders.detail')}
                      </Button>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </ScrollArea>
          <Pagination
            total={total}
            limit={limit}
            offset={offset}
            onOffsetChange={setOffset}
            onLimitChange={l => { setLimit(l); setOffset(0) }}
            pageSizes={PAGE_SIZES}
          />
        </>
      )}

      {/* —— 详情抽屉（右侧整高）：运维闭环的唯一信号面 —— */}
      <Dialog open={detailId != null} onOpenChange={o => { if (!o && !action) setDetailId(null) }}>
        <DialogContent className="top-0 right-0 left-auto h-dvh max-h-dvh translate-x-0 translate-y-0 grid-rows-[auto_minmax(0,1fr)_auto] overflow-hidden rounded-none rounded-l-[14px] sm:max-w-xl">
          <DialogHeader>
            <DialogTitle>{t('orders.detailTitle')}</DialogTitle>
            <DialogDescription className="break-all font-mono">{detail?.order_no ?? ''}</DialogDescription>
          </DialogHeader>

          {detailQ.isError ? (
            <div className="space-y-3">
              <p role="alert" className="text-sm text-destructive">{t('orders.manual.readFailed')}</p>
              <Button variant="outline" disabled={detailQ.isFetching} onClick={() => refresh(detailId)}>{t('orders.manual.reread')}</Button>
            </div>
          ) : detailQ.isLoading || !detail ? (
            <div className="space-y-2">
              {Array.from({ length: 6 }).map((_, i) => <Skeleton key={i} className="h-8" />)}
            </div>
          ) : (
            <div className="min-h-0 space-y-4 overflow-y-auto pr-1 [overflow-wrap:anywhere]">
              <div className="flex flex-wrap items-center gap-2">
                <Badge variant="outline">{detail.kind === 'subscription' ? t('orders.manual.subscription') : t('orders.manual.topup')}</Badge>
                {detail.provider === 'manual' ? <Badge variant="secondary">{t('orders.manual.source')}</Badge>
                  : <span>{detail.pay_type} · {detail.provider}</span>}
              </div>
              {/* 关键信号：状态 + fail_reason + fail_count + last_notify_at + resolved_at */}
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.table.status')}</p>
                  <StatusBadge status={detail.status} />
                </div>
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.table.failReason')}</p>
                  <FailReasonBadge reason={detail.fail_reason} />
                </div>
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.field.failCount')}</p>
                  <p className="tabular-nums text-sm">{detail.fail_count}</p>
                </div>
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.field.lastNotifyAt')}</p>
                  <p className="text-sm">{detail.last_notify_at ? formatDateTime(detail.last_notify_at) : '—'}</p>
                </div>
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.field.resolvedAt')}</p>
                  <p className="text-sm">
                    {detail.resolved_at ? (
                      <span className="inline-flex items-center gap-1 text-emerald-700 dark:text-emerald-400">
                        <CircleCheck className="size-3.5" /> {formatDateTime(detail.resolved_at)}
                      </span>
                    ) : '—'}
                  </p>
                </div>
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.field.tradeNo')}</p>
                  <p className="break-all font-mono text-sm">{detail.trade_no || '—'}</p>
                </div>
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.table.userId')}</p>
                  <p className="tabular-nums text-sm">#{detail.user_id}</p>
                </div>
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.field.accountKey')}</p>
                  <p className="break-all font-mono text-sm">{detail.account_key}</p>
                </div>
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.manual.price')}</p>
                  <p className="tabular-nums text-sm">{detail.exact_amount_usd} USD</p>
                </div>
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.table.payAmount')}</p>
                  <p className="tabular-nums text-sm">{detail.pay_amount} {detail.currency}</p>
                </div>
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.field.rate')}</p>
                  <p className="tabular-nums text-sm">{detail.rate}</p>
                </div>
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.table.createdAt')}</p>
                  <p className="text-sm">{formatDateTime(detail.created_at)}</p>
                </div>
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.field.paidAt')}</p>
                  <p className="text-sm">{detail.paid_at ? formatDateTime(detail.paid_at) : '—'}</p>
                </div>
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.field.expiresAt')}</p>
                  <p className="text-sm">{formatDateTime(detail.expires_at)}</p>
                </div>
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">{t('orders.field.redemptionCodeId')}</p>
                  <p className="tabular-nums text-sm">{detail.redemption_code_id ?? '—'}</p>
                </div>
              </div>

              <ActionHistory actions={detail.admin_actions ?? []} />
              {detail.provider !== 'manual' && <section className="space-y-2 border-t pt-3">
                <h3 className="font-medium">{t('orders.manual.gateway')}</h3>
                <p className="text-xs text-muted-foreground">{t('orders.field.rawNotify')}</p>
                {rawText ? (
                  <ScrollArea className="max-h-56 rounded-lg border bg-muted/40 p-3">
                    <pre className="whitespace-pre-wrap break-all font-mono text-xs leading-5">{rawText}</pre>
                  </ScrollArea>
                ) : (
                  <p className="text-sm text-muted-foreground">{t('orders.rawNotifyEmpty')}</p>
                )}
              </section>}
            </div>
          )}

          <DialogFooter className="sm:flex-wrap sm:justify-between">
            <Button variant="outline" onClick={() => setDetailId(null)} disabled={!!action}>{t('common.close')}</Button>
            {detail && !detailQ.isError && <div className="flex flex-wrap gap-2 sm:justify-end">
              <Button variant="outline" onClick={() => sync.mutate({ id: detail.id, kind: detail.kind })} disabled={!canSync || busy} title={canSync ? undefined : t('orders.onlyPending')}>
                <RefreshCw className={cn(sync.isPending && 'animate-spin')} /> {t('orders.sync')}
              </Button>
              <Button variant="outline" onClick={() => setAction('close')} disabled={!canClose || busy} title={canClose ? undefined : t('orders.onlyPending')}>
                <Lock /> {t('orders.close')}
              </Button>
              <Button variant="outline" onClick={() => resolve.mutate(detail.id)} disabled={!canResolve || busy} title={canResolve ? undefined : t('orders.resolveHint')}>
                <CircleCheck /> {t('orders.resolve')}
              </Button>
              {detail.can_force_pay && <Button onClick={() => setAction('force_pay')} disabled={busy}>{t('orders.manual.forcePay')}</Button>}
              {canResolve && <p className="w-full text-xs text-muted-foreground">{t('orders.manual.noCredit')}</p>}
            </div>}
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {action && <OrderConfirmationDialog
        key={`${action}:${detailId}`}
        action={action}
        order={detailQ.isError ? undefined : detail}
        targetId={detailId}
        onDismiss={() => setAction(null)}
        onRefresh={() => refresh(detailId)}
        onDone={(result, effect) => {
          completed(result, effect)
          setAction(null)
          if (action === 'manual') setDetailId(result.id)
        }}
      />}

    </div>
  )
}
