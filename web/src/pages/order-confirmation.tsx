// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { useCallback, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import { api } from '@/App'
import { ApiError, ApiUnauthorized } from '@/lib/api/client'
import type { components } from '@/lib/api/schema.d.ts'
import { currentRead, gatewayReceiptKey, isAdjustment, orderIntent, receiptKey, sameIntent, validId, type OrderIntent } from '@/lib/order-confirmation'
import { useDebounced } from '@/lib/use-debounced'
import { fmtUSD, formatDateTime } from '@/components/fmt'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { toast } from '@/components/ui/toast'

type Schema = components['schemas']
type Mode = Schema['ManualOrderRequest']['mode']
type Order = Schema['OrderDetail']
const limit = 20

function Pages({ total, offset, move }: { total: number; offset: number; move: (offset: number) => void }) {
  const { t } = useTranslation()
  if (total <= limit && !offset) return null
  return (
    <div className="flex flex-wrap items-center justify-between gap-2">
      <Button size="sm" variant="outline" disabled={!offset} onClick={() => move(offset - limit)}>{t('list.prev')}</Button>
      <span className="text-xs tabular-nums text-muted-foreground">{offset / limit + 1} / {Math.max(1, Math.ceil(total / limit))}</span>
      <Button size="sm" variant="outline" disabled={offset + limit >= total} onClick={() => move(offset + limit)}>{t('list.next')}</Button>
    </div>
  )
}

function Receipt({ intent }: { intent: OrderIntent }) {
  const { t } = useTranslation()
  const order = intent.action === 'manual' ? null : intent.order
  return (
    <dl className="grid gap-x-3 gap-y-1 border-y py-3 tabular-nums [overflow-wrap:anywhere] sm:grid-cols-[auto_1fr] sm:gap-y-2 [&>dt]:text-muted-foreground">
      <dt>{t('orders.manual.beneficiary')}</dt>
      <dd>{intent.action === 'manual' ? `#${intent.body.user_id} · ${intent.email}` : `#${intent.order.user_id}`}</dd>
      {order && <>
        <dt>{t('orders.table.orderNo')}</dt><dd className="font-mono">#{order.id} · {order.order_no}</dd>
        <dt>{t('orders.manual.from')}</dt><dd>{t(`orders.status.${order.status}`)} · {order.kind === 'subscription' ? t('orders.manual.subscription') : t('orders.manual.topup')}</dd>
        <dt>{t('orders.manual.price')}</dt><dd>{order.exact_amount_usd} USD</dd>
        <dt>{t('orders.manual.due')}</dt><dd>{order.pay_amount} {order.currency}</dd>
      </>}
      {intent.action === 'manual' && <>
        {intent.log && <><dt>{t('orders.manual.adjustment')}</dt><dd>#{intent.log.ID} · {formatDateTime(intent.log.CreatedAt)} · {fmtUSD(intent.log.Amount)}</dd></>}
        <dt>{t('orders.manual.amount')}</dt><dd>{intent.body.amount_usd} USD</dd>
      </>}
      {intent.action === 'close' && intent.body.force && <><dt>{t('orders.forceLabel')}</dt><dd>{t('orders.forceHint')}</dd></>}
      {intent.action !== 'close' && <>
        <dt>{t('orders.manual.effect')}</dt>
        <dd className="font-semibold">{intent.action === 'manual' && intent.body.mode === 'link_adjustment'
          ? t('orders.manual.recordOnly')
          : order?.kind === 'subscription' ? t('orders.manual.issue')
            : t('orders.manual.increase', { amount: intent.action === 'manual' ? intent.body.amount_usd : intent.order.exact_amount_usd })}</dd>
        <dt>{t('orders.manual.ref')}</dt><dd className="font-mono">{intent.body.receipt_ref}</dd>
      </>}
      {intent.body.reason && <><dt>{t('orders.manual.reason')}</dt><dd className="whitespace-pre-wrap">{intent.body.reason}</dd></>}
    </dl>
  )
}

function rejection(status: number, closing: boolean) {
  switch (status) {
    case 400: return 'orders.manual.invalid'
    case 403: return 'orders.manual.denied'
    case 404: return 'orders.manual.missing'
    case 409: return closing ? 'orders.closeConflict' : 'orders.manual.conflict'
    case 429: return 'orders.manual.limited'
    case 502: return closing ? 'orders.closeFailed' : null
    case 503: return 'orders.manual.unavailable'
    default: return null
  }
}

export function OrderConfirmationDialog({ action, order, targetId, onDismiss, onRefresh, onDone }: {
  action: OrderIntent['action']
  order?: Order
  targetId: number | null
  onDismiss: () => void
  onRefresh: () => void
  onDone: (order: Pick<Order, 'id' | 'user_id' | 'status' | 'kind'>, effect?: Schema['OrderReceipt']['effect']) => void
}) {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const [emailDraft, setEmail] = useState('')
  const email = useDebounced(emailDraft.trim(), 300)
  const [userOffset, setUserOffset] = useState(0)
  // 每次只选到当前层：换人丢弃模式及流水，换模式丢弃流水，翻页丢弃旧流水 ID。
  const [selection, select] = useState<{ userId?: number; mode?: Mode; logOffset?: number; logId?: number }>({})
  const { userId, mode, logOffset = 0, logId } = selection
  const [amount, setAmount] = useState('')
  const [receiptRef, setReceiptRef] = useState('')
  const [reason, setReason] = useState('')
  const [force, setForce] = useState(false)
  const [review, setReview] = useState<OrderIntent | null>(null)
  const [unknown, setUnknown] = useState(false)
  const [problem, setProblem] = useState<ReturnType<typeof rejection> | 'orders.manual.changed'>(null)
  const sending = useRef(false)
  const password = useRef<HTMLInputElement | null>(null)
  const attachPassword = useCallback((input: HTMLInputElement | null) => {
    if (password.current) password.current.value = ''
    password.current = input
  }, [])

  const manual = action === 'manual'
  const closing = action === 'close'
  const userParams = { email, limit, offset: userOffset }
  const usersKey = ['users', userParams]
  const usersQ = useQuery({ queryKey: usersKey, queryFn: () => api.listUsers(userParams), enabled: manual && email === emailDraft.trim() })
  const users = usersQ.data?.rows.filter(u => validId(u.ID) && u.Status === 'active' && u.Email) ?? []
  const user = users.find(u => u.ID === userId)
  const link = manual && mode === 'link_adjustment'
  const logParams = { limit, offset: logOffset }
  const logsKey = ['admin', 'balance-logs', userId, logParams]
  const logsQ = useQuery({ queryKey: logsKey, queryFn: () => api.getUsersIdBalanceLogs(userId!, logParams), enabled: link && !!user })
  const logs = logsQ.data?.rows.filter(row => isAdjustment(row, userId)) ?? []
  const log = logs.find(row => row.ID === logId)
  const readFailed = manual ? usersQ.isError || (link && logsQ.isError) : !order
  const draft = readFailed ? null : orderIntent({ action, order, force, user, mode, log, amount, receiptRef, reason })
  const current = () => manual
    ? emailDraft.trim() === email && currentRead(qc.getQueryState(usersKey), usersQ.data) && (!link || currentRead(qc.getQueryState(logsKey), logsQ.data))
    : order?.id === targetId && currentRead(qc.getQueryState(['order', targetId]), order)
  // 重查后已不在有效候选中的用户不能在下次匹配时自动复选。未知回执仍用独立的 review。
  if (userId != null && usersQ.isSuccess && !user) select({})
  const refresh = () => {
    if (manual) {
      void usersQ.refetch()
      if (link && user) void logsQ.refetch()
    }
    onRefresh()
  }

  const send = useMutation({
    retry: false, networkMode: 'always', gcTime: 0,
    // 变量是已核对的无密快照。执行时才从 DOM 读取，立即清空；不缓存服务端错误正文。
    mutationFn: async (intent: OrderIntent) => {
      const input = password.current
      const secret = input?.value ?? ''
      if (input) input.value = ''
      if (!unknown && (!current() || !sameIntent(intent, draft))) throw new ApiError(409, '')
      if ((intent.action !== 'close' || intent.body.force) && (!secret || new TextEncoder().encode(secret).length > 72)) throw new ApiError(400, '')
      try {
        if (intent.action === 'close') {
          const result = await api.closeOrder(intent.order.id, intent.body.force ? { ...intent.body, password: secret } : {})
          if (result?.order?.id !== intent.order.id || result.status !== result.order.status) throw new Error()
          const { id, user_id, kind } = intent.order
          return { order: { id, user_id, kind, status: result.status }, credited: result.credited }
        }
        const result = intent.action === 'manual'
          ? await api.createManualOrder({ ...intent.body, password: secret })
          : await api.forcePayOrder(intent.order.id, { ...intent.body, password: secret })
        if (!validId(result?.id) || !result.order_no || !result.effect || typeof result.replayed !== 'boolean') throw new Error()
        if (intent.action === 'force_pay' && (result.id !== intent.order.id || result.order_no !== intent.order.order_no)) throw new Error()
        const { id, order_no, effect, replayed } = result
        return { id, order_no, effect, replayed }
      } catch (e) {
        if (e instanceof ApiUnauthorized) throw e
        throw new ApiError(e instanceof ApiError ? e.status : 0, '')
      }
    },
    onSuccess: (result, intent) => {
      if (result.order) {
        toast.add({ type: 'success', title: t(gatewayReceiptKey('close', result.order, result.credited)) })
        onDone(result.order)
      } else {
        toast.add({ type: 'success', title: t(receiptKey(result)), description: result.order_no })
        const user_id = intent.action === 'manual' ? intent.body.user_id : intent.order.user_id
        onDone({ id: result.id, user_id, status: 'paid' }, result.effect)
      }
    },
    onError: (e, intent) => {
      if (!(e instanceof ApiError)) return // 401 交给全局 MutationCache
      const key = rejection(e.status, closing)
      setProblem(key)
      if (!key) {
        setReview(intent)
        setUnknown(true)
        refresh()
      } else if (e.status === 409 || e.status === 404 || e.status === 502) {
        setUnknown(false)
        setReview(null)
        refresh()
      }
    },
    onSettled: () => { sending.current = false },
  })

  const busy = send.isPending
  const changed = review && !unknown && !sameIntent(review, draft)
  if (changed && !busy) {
    setReview(null)
    setProblem(readFailed ? null : 'orders.manual.changed')
  }
  const ordinary = closing && !force
  const proceed = () => {
    if (sending.current || busy) return
    const intent = review ?? draft
    if (!intent || (!unknown && (!current() || !sameIntent(intent, draft)))) {
      setReview(null)
      setProblem('orders.manual.changed')
      return
    }
    setProblem(null)
    if (!review && !ordinary) { setReview(intent); return }
    sending.current = true
    send.mutate(intent)
  }
  const original = review && review.action !== 'manual' ? review.order : order
  const confirm = closing ? (force ? t('orders.manual.confirmClose') : t('orders.closeConfirm'))
    : link ? t('orders.manual.confirmLink') : original?.kind === 'subscription' ? t('orders.manual.confirmIssue') : t('orders.manual.confirmCredit')
  const dismiss = () => { if (!sending.current && !busy) onDismiss() }
  const selectable = usersQ.fetchStatus === 'idle' && email === emailDraft.trim()
  const pending = manual && (!selectable || (link && logsQ.fetchStatus !== 'idle'))

  return (
    <Dialog open onOpenChange={open => { if (!open) dismiss() }}>
      <DialogContent className="sm:max-w-lg" showCloseButton={!busy}>
        <DialogHeader className="pr-6">
          <DialogTitle>{manual ? t('orders.manual.add') : closing ? t('orders.closeTitle') : t('orders.manual.forcePay')}</DialogTitle>
          <DialogDescription>{!manual && !original ? t('orders.manual.readFailed')
            : closing && original ? t(original.kind === 'subscription' ? 'orders.closeSubscriptionDesc' : 'orders.closeDesc', { orderNo: original.order_no })
              : manual && !review ? t('orders.manual.checkOriginal') : t('orders.manual.verify')}</DialogDescription>
        </DialogHeader>
        {!closing && original?.status === 'closed' && <p role="alert" className="font-medium text-destructive">{t('orders.manual.closedWarning')}</p>}
        {review ? <>
          <Receipt intent={review} />
          {unknown && <p role="alert" className="text-destructive">{closing ? t('orders.manual.unknownClose') : t('orders.manual.unknown')}</p>}
          {!(unknown && closing) && <div className="space-y-2">
            <Label htmlFor="order-password">{t('orders.manual.password')}</Label>
            <Input id="order-password" type="password" autoComplete="off" ref={attachPassword} disabled={busy} onKeyDown={e => { if (e.key === 'Enter' && !e.nativeEvent.isComposing) proceed() }} />
          </div>}
        </> : !manual && readFailed ? (
          <Button variant="outline" onClick={refresh}>{t('orders.manual.reread')}</Button>
        ) : <>
          {manual && <>
            {usersQ.isError ? <Button variant="outline" onClick={() => usersQ.refetch()}>{t('common.retry')}</Button> : user ? (
              <div className="flex flex-wrap items-center justify-between gap-2">
                <span className="min-w-0 [overflow-wrap:anywhere]">{t('orders.manual.beneficiary')} · #{user.ID} · {user.Email}</span>
                <Button size="sm" variant="outline" onClick={() => select({})}>{t('orders.manual.change')}</Button>
              </div>
            ) : <div className="space-y-2">
              <Label htmlFor="order-email">{t('orders.manual.email')}</Label>
              <Input id="order-email" value={emailDraft} onChange={e => { setEmail(e.target.value); setUserOffset(0) }} />
              {!selectable ? <p>{t('common.loading')}</p> : <>
                <div className="max-h-44 overflow-y-auto">
                  {users.length === 0 && <p>{t('orders.manual.noUsers')}</p>}
                  {users.map(u => <Button key={u.ID} variant="ghost" className="h-auto w-full justify-start py-2 text-left whitespace-normal [overflow-wrap:anywhere]" onClick={() => select({ userId: u.ID })}>#{u.ID} · {u.Email}</Button>)}
                </div>
                <Pages total={usersQ.data?.total ?? 0} offset={userOffset} move={setUserOffset} />
              </>}
            </div>}
            {user && <>
              <fieldset className="space-y-2">
                <legend className="font-medium">{t('orders.manual.mode')}</legend>
                {(['credit', 'link_adjustment'] as const).map(value => (
                  <Label key={value} className="leading-snug">
                    <input type="radio" name="order-mode" checked={value === mode} onChange={() => select({ userId, mode: value })} />
                    {value === 'credit' ? t('orders.manual.credit') : t('orders.manual.link')}
                  </Label>
                ))}
              </fieldset>
              {link && <fieldset className="space-y-2">
                <legend className="font-medium">{t('orders.manual.adjustment')}</legend>
                <p className="text-xs text-muted-foreground">{t('orders.manual.logHint')}</p>
                {logsQ.isError ? <Button variant="outline" onClick={() => logsQ.refetch()}>{t('common.retry')}</Button> : logsQ.isLoading ? <p>{t('common.loading')}</p> : <>
                  <div className="max-h-40 overflow-y-auto">
                    {logs.length === 0 && <p>{t('orders.manual.noLogs')}</p>}
                    {logs.map(row => <Label key={row.ID} className="py-2 leading-snug tabular-nums">
                      <input type="radio" name="order-log" checked={row.ID === logId} onChange={() => select({ ...selection, logId: row.ID })} />
                      #{row.ID} · {formatDateTime(row.CreatedAt)} · {fmtUSD(row.Amount)}
                    </Label>)}
                  </div>
                  <Pages total={logsQ.data?.total ?? 0} offset={logOffset} move={offset => select({ userId, mode, logOffset: offset })} />
                </>}
              </fieldset>}
              <div className="space-y-2">
                <Label htmlFor="order-amount">{t('orders.manual.amount')}</Label>
                <Input id="order-amount" inputMode="decimal" value={amount} onChange={e => setAmount(e.target.value)} />
                <p className="text-xs text-muted-foreground">{t('orders.manual.amountHint')}</p>
              </div>
            </>}
          </>}
          {!manual && original && <div className="space-y-1 tabular-nums [overflow-wrap:anywhere]">
            <p className="font-mono">#{original.id} · {original.order_no}</p>
            <p>{t('orders.manual.beneficiary')} #{original.user_id} · {t(`orders.status.${original.status}`)} · {original.exact_amount_usd} USD</p>
            <p>{t('orders.manual.due')} · {original.pay_amount} {original.currency}</p>
          </div>}
          {closing && <div className="space-y-2">
            <Label htmlFor="orders-close-force"><Checkbox id="orders-close-force" checked={force} disabled={busy} onCheckedChange={c => setForce(c === true)} />{t('orders.forceLabel')}</Label>
            <p className="text-xs text-muted-foreground">{t('orders.forceHint')}</p>
          </div>}
          {!closing && (!manual || user) && <div className="space-y-2">
            <Label htmlFor="order-receipt">{t('orders.manual.ref')}</Label>
            <Input id="order-receipt" aria-describedby="order-receipt-hint" className="font-mono" value={receiptRef} onChange={e => setReceiptRef(e.target.value)} autoComplete="off" spellCheck={false} />
            <p id="order-receipt-hint" className="text-xs text-muted-foreground">{t('orders.manual.refHint')}</p>
          </div>}
          {!ordinary && (!manual || user) && <div className="space-y-2">
            <Label htmlFor="order-reason">{t('orders.manual.reason')}</Label>
            <Input id="order-reason" value={reason} onChange={e => setReason(e.target.value)} autoComplete="off" />
            <p className="text-xs text-muted-foreground">{t('orders.manual.reasonHint')}</p>
          </div>}
        </>}
        {problem && <p role="alert" className="text-destructive">{t(problem)}</p>}
        <DialogFooter className="sm:flex-wrap">
          <Button variant="outline" disabled={busy} onClick={dismiss}>{unknown && closing ? t('common.back') : t('common.cancel')}</Button>
          {review && !unknown && <Button variant="outline" disabled={busy} onClick={() => { setReview(null); setProblem(null) }}>{t('common.back')}</Button>}
          {!(unknown && closing) && <Button variant={closing ? 'destructive' : 'default'} className="h-auto py-1.5 whitespace-normal"
            disabled={busy || (!unknown && (pending || !draft || !!changed || !current()))} onClick={proceed}>
            {busy ? t('orders.manual.sending') : unknown ? t('orders.manual.retry') : review || ordinary ? confirm : t('orders.manual.review')}
          </Button>}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
