// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 用户面「我的订阅」（spec subscription-console §4.4）。
//
// 边界（别扩）：
//  - 数据面只有 `GET /api/user/subscriptions`（每行 = `{subscription, cycles, grant}` ⇒
//    状态读 `item.subscription.status`）与 `POST .../{id}/auto-renew`。
//    **没有升级入口**：`/change` 只在 /api/admin 前缀下（普通用户 403；设计 §13 只有 4 op）。
//  - 分页 20 是服务端上限（每行要读周期历史与授信行，N+1 有界于 20）：参数装配只走
//    `userSubscriptionListParams`，页面只给 10/20 两档。
//  - 关自动续费 = 不再续订（≠ 吊销）：未用完授信到期作废、不退款 ⇒ **二次确认**。
//  - 不显示 events/actor/detail 等运维字段；金额只经 `fmtUSD`。
import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { motion } from 'framer-motion'
import { ChevronLeft, ChevronRight, Repeat, Wallet } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { Link } from 'react-router-dom'
import { userApi } from '@/lib/api/client'
import {
  USER_SUBSCRIPTION_PAGE_SIZES,
  errorStatus,
  periodLabel,
  statusTone,
  subscriptionErrorKey,
  userSubscriptionListParams,
} from '@/lib/subscription'
import { formatDateTime, fmtUSD } from '@/components/fmt'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Switch } from '@/components/ui/switch'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { toast } from '@/components/ui/toast'
import { cn } from '@/lib/utils'
import type { components } from '@/lib/api/schema'

type UserSubscription = components['schemas']['UserSubscription']
type SubscriptionStatus = components['schemas']['Subscription']['status']

// 查询键前缀（关/开自动续费成功后只失效这一组，不碰其它用户面缓存）。
const MY_SUBSCRIPTIONS_KEY = ['user', 'subscriptions'] as const
const DEFAULT_PAGE_SIZE = 20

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

function PeriodLabelView({ kind, count }: { kind: 'days' | 'months'; count: number }) {
  const { t } = useTranslation()
  const label = periodLabel(kind, count)
  return <span className="tabular-nums">{t(label.key, { count: label.count })}</span>
}

// 一行的订阅卡：状态/条款/周期/授信余额 + 自动续费开关 + 周期历史。
function SubscriptionCard({
  item,
  pending,
  onToggleRenew,
}: {
  item: UserSubscription
  pending: boolean
  onToggleRenew: (next: boolean) => void
}) {
  const { t } = useTranslation()
  const sub = item.subscription
  // 行结构是 `{subscription, cycles, grant}` ⇒ 状态必须读 `item.subscription.status`
  // （**不是** `item.status`：外层没有状态字段，那是空值陷阱）。
  const status = item.subscription.status
  // expired / canceled 是终态：开关没有意义（服务端 409）。
  const terminal = status === 'expired' || status === 'canceled'
  return (
    <Card className="space-y-4 p-5">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="space-y-1">
          <div className="flex items-center gap-2">
            <StatusBadge status={status} />
            <span className="text-xs text-muted-foreground">#{sub.id}</span>
          </div>
          <p className="text-lg font-semibold tabular-nums">
            {fmtUSD(sub.price_usd)}
            <span className="ml-1 text-sm font-normal text-muted-foreground">
              / <PeriodLabelView kind={sub.period_kind} count={sub.period_count} />
            </span>
          </p>
          <p className="text-xs text-muted-foreground">
            {t('subscriptions.user.subscription.period')}: {formatDateTime(sub.period_start)} → {formatDateTime(sub.period_end)}
          </p>
        </div>
        <div className="space-y-1 text-right">
          <p className="text-xs text-muted-foreground">{t('subscriptions.user.subscription.creditBalance')}</p>
          {item.grant ? (
            <>
              <p className="text-lg font-semibold tabular-nums">{fmtUSD(item.grant.amount_usd)}</p>
              {item.grant.expires_at && (
                <p className="text-xs text-muted-foreground">{t('subscriptions.user.subscription.creditExpires', { at: formatDateTime(item.grant.expires_at) })}</p>
              )}
            </>
          ) : (
            <p className="text-sm text-muted-foreground">{t('subscriptions.user.subscription.creditNone')}</p>
          )}
        </div>
      </div>

      <div className="flex flex-wrap items-center gap-3 rounded-[10px] border border-border/60 bg-black/[0.02] px-3 py-2 dark:bg-white/[0.03]">
        <Switch
          checked={sub.auto_renew}
          disabled={terminal || pending}
          onCheckedChange={(c) => onToggleRenew(c === true)}
          aria-label={t('subscriptions.user.subscription.autoRenew')}
        />
        <div>
          <p className="text-sm font-medium">{t('subscriptions.user.subscription.autoRenew')}</p>
          <p className="text-xs text-muted-foreground">
            {sub.auto_renew ? t('subscriptions.user.subscription.autoRenewOn') : t('subscriptions.user.subscription.autoRenewOff')}
          </p>
        </div>
      </div>

      <div className="space-y-1">
        <p className="text-sm font-medium">{t('subscriptions.user.subscription.cycles')}</p>
        {item.cycles.length === 0 ? (
          <p className="text-xs text-muted-foreground">{t('subscriptions.user.subscription.cyclesEmpty')}</p>
        ) : (
          <ScrollArea className="max-h-56 rounded-lg border">
            <Table containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
              <TableHeader>
                <TableRow>
                  <TableHead>{t('subscriptions.cycles.index')}</TableHead>
                  <TableHead>{t('subscriptions.cycles.period')}</TableHead>
                  <TableHead>{t('subscriptions.cycles.granted')}</TableHead>
                  <TableHead>{t('subscriptions.cycles.charged')}</TableHead>
                  <TableHead>{t('subscriptions.cycles.closeReason')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody className="[&_td]:py-2">
                {item.cycles.map((c) => (
                  <TableRow key={c.id}>
                    <TableCell className="tabular-nums">{c.cycle_index}</TableCell>
                    <TableCell className="text-xs">
                      {formatDateTime(c.period_start)}
                      <br />
                      <span className="text-muted-foreground">{formatDateTime(c.period_end)}</span>
                    </TableCell>
                    <TableCell className="tabular-nums">{fmtUSD(c.granted_amount_usd)}</TableCell>
                    <TableCell className="tabular-nums">{fmtUSD(c.charged_amount_usd)}</TableCell>
                    <TableCell className="text-xs">
                      {c.close_reason ? t(`subscriptions.closeReason.${c.close_reason}`) : t('subscriptions.cycles.open')}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </ScrollArea>
        )}
      </div>
    </Card>
  )
}

export default function UserSubscriptionPage() {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const [page, setPage] = useState(1)
  const [size, setSize] = useState(DEFAULT_PAGE_SIZE)
  // 参数装配唯一入口：size 夹到 [1,20]（服务端 >20 ⇒ 400）。
  const params = userSubscriptionListParams(page, size)

  const listQ = useQuery({
    queryKey: [...MY_SUBSCRIPTIONS_KEY, params],
    queryFn: () => userApi.listUserSubscriptions(params),
  })
  const items = listQ.data?.items ?? []
  const total = listQ.data?.total ?? 0
  const totalPages = Math.max(1, Math.ceil(total / params.page_size))

  // 末页死胡同守卫（与 subscription-plans.tsx 同款）：关自动续费/翻页把当前页清空时回
  // 第 1 页——否则停在空态页，分页器被空态分支吞掉，没有返回入口。
  useEffect(() => {
    if (!listQ.isLoading && !listQ.isError && items.length === 0 && page > 1) setPage(1)
  }, [listQ.isLoading, listQ.isError, items.length, page])

  // 关自动续费要二次确认（不再续订 = 到期作废，不可逆）。
  const [renewOffFor, setRenewOffFor] = useState<UserSubscription | null>(null)
  const renewMut = useMutation({
    mutationFn: (v: { id: number; enabled: boolean }) => userApi.setSubscriptionAutoRenew(v.id, { enabled: v.enabled }),
    onSuccess: (_data, v) => {
      qc.invalidateQueries({ queryKey: MY_SUBSCRIPTIONS_KEY })
      setRenewOffFor(null)
      toast.add({ title: v.enabled ? t('subscriptions.user.subscription.renewEnabled') : t('subscriptions.user.subscription.renewDisabled'), type: 'success' })
    },
  })
  const toggleRenew = (item: UserSubscription, next: boolean) => {
    // 开 = 立即生效；关 = 先确认（未用完授信到期作废、不退款）。
    // 每次动作前先 reset：上一次「开」的失败不能当成这一次「关」的结果展示在确认框里
    // （管理面 m3 同款；此处两个入口共用一个 mutation）。
    renewMut.reset()
    if (next) renewMut.mutate({ id: item.subscription.id, enabled: true })
    else setRenewOffFor(item)
  }

  return (
    <div className="space-y-6">
      <div className="flex items-start justify-between gap-4">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">{t('subscriptions.user.subscription.title')}</h1>
          <p className="text-sm text-muted-foreground">{t('subscriptions.user.subscription.subtitle')}</p>
        </div>
        <Button variant="outline" render={<Link to="/user/plans" />}>
          <Repeat /> {t('subscriptions.user.subscription.browse')}
        </Button>
      </div>

      {/* 开自动续费**没有确认框**：失败必须在这一层给出口（关的失败在确认框里就地显示）。
          `renewOffFor == null` 保证两处不会同时出现；`toggleRenew` 每次动作前 reset，
          所以条上与框里都不会是上一次尝试的残留。 */}
      {renewMut.error && renewOffFor == null && (
        <p className="text-sm text-destructive">{t(subscriptionErrorKey(errorStatus(renewMut.error)))}</p>
      )}

      {listQ.isError ? (
        <div className="flex flex-wrap items-center gap-2">
          <p className="text-sm text-destructive">{t('subscriptions.errors.loadFailed')}</p>
          <Button variant="outline" size="sm" onClick={() => listQ.refetch()}>{t('subscriptions.errors.retry')}</Button>
        </div>
      ) : listQ.isLoading ? (
        <div className="space-y-3">{Array.from({ length: 2 }).map((_, i) => <Skeleton key={i} className="h-48" />)}</div>
      ) : items.length === 0 ? (
        <motion.div initial={{ opacity: 0, y: 12 }} animate={{ opacity: 1, y: 0 }} transition={{ duration: 0.25 }}>
          <Card className="flex flex-col items-center gap-2 py-12 text-muted-foreground">
            <Wallet className="size-10" />
            <p className="font-medium">{t('subscriptions.user.subscription.empty')}</p>
            <p className="text-sm">{t('subscriptions.user.subscription.emptyDesc')}</p>
            <Button className="mt-2" render={<Link to="/user/plans" />}>
              {t('subscriptions.user.subscription.browse')}
            </Button>
          </Card>
        </motion.div>
      ) : (
        <>
          <div className="space-y-4">
            {items.map((item) => (
              <SubscriptionCard
                key={item.subscription.id}
                item={item}
                pending={renewMut.isPending}
                onToggleRenew={(next) => toggleRenew(item, next)}
              />
            ))}
          </div>
          {/* 分页：服务端上限 20，页面只给 10/20 两档（PagePagination 的档位含非法值，不用）。 */}
          <div className="flex flex-wrap items-center justify-between gap-3 px-2 py-2 text-sm text-muted-foreground">
            <div className="flex items-center gap-2">
              <span className="tabular-nums">{t('list.pageInfo', { page: params.page, totalPages, total })}</span>
              <Select
                items={Object.fromEntries(USER_SUBSCRIPTION_PAGE_SIZES.map((n) => [String(n), String(n)]))}
                value={String(size)}
                onValueChange={(v) => { setSize(Number(v)); setPage(1) }}
              >
                <SelectTrigger size="sm" aria-label={`${t('list.pageSize')}: ${size}`}>
                  <span className="text-xs">{t('list.pageSize')}</span>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {USER_SUBSCRIPTION_PAGE_SIZES.map((n) => (
                    <SelectItem key={n} value={String(n)} label={String(n)}>{n}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="flex items-center gap-2">
              <Button variant="outline" size="sm" disabled={params.page <= 1} onClick={() => setPage(params.page - 1)}>
                <ChevronLeft /> {t('list.prev')}
              </Button>
              <Button variant="outline" size="sm" disabled={params.page >= totalPages} onClick={() => setPage(params.page + 1)}>
                {t('list.next')} <ChevronRight />
              </Button>
            </div>
          </div>
        </>
      )}

      {/* 关自动续费二次确认（不再续订 = 到期作废；不退款） */}
      <Dialog open={renewOffFor != null} onOpenChange={(o) => { if (!o && !renewMut.isPending) setRenewOffFor(null) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('subscriptions.user.subscription.renewOffTitle')}</DialogTitle>
            <DialogDescription>{t('subscriptions.user.subscription.renewOffDesc')}</DialogDescription>
          </DialogHeader>
          {renewMut.error && <p className="text-sm text-destructive">{t(subscriptionErrorKey(errorStatus(renewMut.error)))}</p>}
          <DialogFooter>
            <Button variant="outline" onClick={() => setRenewOffFor(null)} disabled={renewMut.isPending}>{t('common.cancel')}</Button>
            <Button
              variant="destructive"
              onClick={() => renewOffFor && renewMut.mutate({ id: renewOffFor.subscription.id, enabled: false })}
              disabled={renewMut.isPending}
            >
              {renewMut.isPending ? t('common.saving') : t('subscriptions.user.subscription.renewOffConfirm')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
