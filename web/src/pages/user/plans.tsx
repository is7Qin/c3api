// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 用户面「可售套餐」（spec subscription-console §4.4）。
//
// 边界（别扩）：
//  - 只读 `GET /api/user/subscription-plans`（服务端已按 enabled + 未软删过滤）。
//  - 下单 = `POST /api/user/subscriptions/checkout`，成功只做一件事：`pay_url` 跳转
//    （空/缺失 ⇒ **不跳转**，行内报错）。跳转形态照 `pages/user/wallet.tsx`。
//  - `payment=false`（支付网关关闭）⇒ 订阅按钮禁用 + 「支付未启用」；渠道列表空/失败
//    同样禁用（宁可给说明，也不渲染一个点了必然失败的按钮）。
//  - 已有活跃订阅（pending/active/grace）⇒ 禁用（一人一活跃订阅，服务端 409 兜底）。
//  - **没有升级入口**：`/change` 只挂在 /api/admin 前缀下（普通用户 403；设计 §13 用户面 4 op）。
//  - 金额只经 `fmtUSD`（API 边界已是 USD），周期按 `(kind,count)` 渲染。
import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { motion } from 'framer-motion'
import { ArrowRight, CreditCard, Package } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { Link } from 'react-router-dom'
import { userApi } from '@/lib/api/client'
import { useFeatures } from '@/lib/use-features'
import {
  checkoutErrorKey,
  errorStatus,
  isCurrentSubscriptionRead,
  isSubscriptionActiveStatus,
  periodLabel,
  userSubscriptionListParams,
} from '@/lib/subscription'
import { detailPager, FIRST_DETAIL_PAGE } from '@/lib/page-numbers'
import { Pagination } from '@/components/pagination'
import { fmtUSD } from '@/components/fmt'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import type { components } from '@/lib/api/schema'

type SubscriptionPlan = components['schemas']['SubscriptionPlan']

const USER_PLANS_QUERY_KEY = ['user', 'subscription-plans'] as const
const PAYMENT_METHODS_QUERY_KEY = ['user', 'payment-methods'] as const

function LoadFailed({ onRetry }: { onRetry: () => void }) {
  const { t } = useTranslation()
  return (
    <div className="flex flex-wrap items-center gap-2">
      <p className="text-sm text-destructive">{t('subscriptions.errors.loadFailed')}</p>
      <Button variant="outline" size="sm" onClick={onRetry}>{t('subscriptions.errors.retry')}</Button>
    </div>
  )
}

export default function UserPlans() {
  const { t } = useTranslation()
  const qc = useQueryClient()
  // 支付开关决定「能不能买」；订阅开关由路由闸门管（到这里它一定是开着的）。
  const { payment } = useFeatures()

  const [plansPage, setPlansPage] = useState(FIRST_DETAIL_PAGE)
  const plansParams = { page: plansPage.offset / plansPage.limit + 1, page_size: plansPage.limit }
  const plansQuery = {
    queryKey: [...USER_PLANS_QUERY_KEY, plansParams],
    queryFn: () => userApi.listUserSubscriptionPlans(plansParams),
  }
  const plansQ = useQuery(plansQuery)
  const plansAreCurrent = () => isCurrentSubscriptionRead(qc.getQueryState(plansQuery.queryKey), plansQ.data)
  const plansPager = detailPager(plansPage, setPlansPage, plansQ)
  const plans = plansQ.data?.items ?? []

  // 支付渠道：支付关闭时 `enabled: false`（请求根本不发），与钱包页同款开关纪律。
  const methodsQ = useQuery({
    queryKey: PAYMENT_METHODS_QUERY_KEY,
    queryFn: () => userApi.listPaymentMethods(),
    enabled: payment,
  })
  const methodsReady = payment && methodsQ.isSuccess
  const methods = methodsReady ? methodsQ.data ?? [] : []

  // 已有活跃订阅 ⇒ 禁买（服务端 409 兜底；前端只是提前把话说清楚）。
  const meQ = useQuery({ queryKey: ['user', 'me'], queryFn: () => userApi.me(), staleTime: 60_000 })
  const userID = meQ.isSuccess ? meQ.data.ID : undefined
  const mineParams = { ...userSubscriptionListParams(1, 1), active_only: true, cycles_limit: 1 }
  const mineQuery = {
    queryKey: ['user', 'subscriptions', userID, mineParams],
    queryFn: () => userApi.listUserSubscriptions(mineParams),
    enabled: !!userID,
  }
  const mineQ = useQuery(mineQuery)
  const mineLoaded = mineQ.isSuccess && mineQ.fetchStatus === 'idle' && !!userID
  const hasActive = mineLoaded && mineQ.data.items.some((item) => isSubscriptionActiveStatus(item.subscription.status))

  const [payType, setPayType] = useState('')
  // 选中的渠道随列表收敛：未选/被移除时回落到第一个可用渠道（不在渲染期写 state）。
  const effectiveMethod = methods.find((m) => m.pay_type === payType) ?? methods[0]
  const effectivePayType = effectiveMethod?.pay_type ?? ''
  // 用户面同样**不渲染服务端错误原文**（spec §6/§10）：按状态码映射到固定文案。
  // payUrlMissing 与 checkout 错误分开：前者是「响应异常」，后者是「请求被拒」。
  const [payUrlMissing, setPayUrlMissing] = useState(false)

  const checkout = useMutation({
    mutationFn: (planId: number) => userApi.checkoutSubscription({ plan_id: planId, pay_type: effectivePayType }),
    onSuccess: (res) => {
      // pay_url 缺失（历史/异常响应）⇒ 不跳转，留在页面上报错。
      if (res.pay_url) window.location.assign(res.pay_url)
      else setPayUrlMissing(true)
    },
  })

  const methodItems = Object.fromEntries(methods.map((m) => [m.pay_type, `${m.pay_type} · ${m.currency}`]))
  // 禁用原因按优先级：支付未启用 > 无渠道 > 已有活跃订阅（三者互斥地给一条说明）。
  const blockedKey = !payment
    ? 'subscriptions.user.plans.paymentDisabled'
    : methodsQ.isSuccess && methods.length === 0
      ? 'subscriptions.user.plans.noPayTypes'
      : hasActive
        ? 'subscriptions.user.plans.alreadySubscribed'
        : null
  const canBuy = methodsReady && blockedKey == null && mineLoaded && effectivePayType !== ''
    && plansQ.fetchStatus === 'idle' && plansAreCurrent()

  return (
    <div className="space-y-6">
      <div className="flex items-start justify-between gap-4">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">{t('subscriptions.user.plans.title')}</h1>
          <p className="text-sm text-muted-foreground">{t('subscriptions.user.plans.subtitle')}</p>
        </div>
        <Button variant="outline" nativeButton={false} render={<Link to="/user/subscription" />}>
          {t('subscriptions.user.plans.mySubscription')} <ArrowRight />
        </Button>
      </div>

      {blockedKey && (
        <p className="rounded-[10px] border border-border/60 bg-black/[0.02] px-3 py-2 text-sm text-muted-foreground dark:bg-white/[0.03]">
          {t(blockedKey)}
        </p>
      )}

      {payment && methodsQ.isError && (
        <LoadFailed onRetry={() => methodsQ.refetch()} />
      )}
      {(meQ.isError || (meQ.isSuccess && !userID)) && <LoadFailed onRetry={() => meQ.refetch()} />}
      {mineQ.isError && (
        <LoadFailed onRetry={() => mineQ.refetch()} />
      )}

      {plansQ.isError ? (
        <LoadFailed onRetry={() => plansQ.refetch()} />
      ) : plansQ.isPending ? (
        <div className="grid gap-4 sm:grid-cols-2 xl:grid-cols-3">
          {Array.from({ length: 3 }).map((_, i) => <Skeleton key={i} className="h-44" />)}
        </div>
      ) : plans.length === 0 ? (
        <Card className="flex flex-col items-center gap-2 py-12 text-muted-foreground">
          <Package className="size-10" />
          <p className="font-medium">{t('subscriptions.user.plans.empty')}</p>
          <p className="text-sm">{t('subscriptions.user.plans.emptyDesc')}</p>
        </Card>
      ) : (
        <>
          {methods.length > 0 && (
            <div className="flex flex-wrap items-end gap-3">
              <div className="space-y-1">
                <Label className="text-xs text-muted-foreground">{t('subscriptions.user.plans.payType')}</Label>
                <Select items={methodItems} value={effectivePayType} onValueChange={(v) => { setPayType(v); setPayUrlMissing(false) }}>
                  <SelectTrigger className="w-56"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    {methods.map((m) => (
                      <SelectItem key={m.pay_type} value={m.pay_type} label={methodItems[m.pay_type]}>
                        {methodItems[m.pay_type]}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
              <p className="text-xs text-muted-foreground">
                {t('subscriptions.user.plans.payAmountNotice', { min: effectiveMethod?.min_usd ?? 0, max: effectiveMethod?.max_usd ?? 0 })}
              </p>
            </div>
          )}
          {payUrlMissing && <p className="text-sm text-destructive">{t('subscriptions.user.plans.noPayUrl')}</p>}
          {checkout.isError && (
            <p className="text-sm text-destructive">{t(checkoutErrorKey(errorStatus(checkout.error)))}</p>
          )}
          <div className="grid gap-4 sm:grid-cols-2 xl:grid-cols-3">
            {plans.map((plan) => (
              <PlanCard
                key={plan.id}
                plan={plan}
                disabled={!canBuy || checkout.isPending}
                pending={checkout.isPending}
                onBuy={() => {
                  if (!canBuy || checkout.isPending) return
                  if (!plansAreCurrent()) return
                  if (!isCurrentSubscriptionRead(qc.getQueryState(mineQuery.queryKey), mineQ.data)) return
                  // 渠道可能在按钮重渲染前已失败或换代；仅后台刷新、数据未变时仍可下单。
                  const entry = qc.getQueryState(PAYMENT_METHODS_QUERY_KEY)
                  if (entry?.status !== 'success' || entry.data !== methods) return
                  setPayUrlMissing(false)
                  checkout.mutate(plan.id)
                }}
              />
            ))}
          </div>
        </>
      )}
      {plansQ.isSuccess && <div className="overflow-x-auto"><Pagination {...plansPager} /></div>}
    </div>
  )
}

function PlanCard({
  plan,
  disabled,
  pending,
  onBuy,
}: {
  plan: SubscriptionPlan
  disabled: boolean
  pending: boolean
  onBuy: () => void
}) {
  const { t } = useTranslation()
  const period = periodLabel(plan.period_kind, plan.period_count)
  return (
    <motion.div initial={{ opacity: 0, y: 8 }} animate={{ opacity: 1, y: 0 }} transition={{ duration: 0.2 }}>
      <Card className="flex h-full flex-col gap-3 p-5">
        <div className="space-y-1">
          <p className="text-lg font-semibold">{plan.name}</p>
          {plan.description && <p className="text-sm text-muted-foreground">{plan.description}</p>}
        </div>
        <div className="space-y-1">
          <p className="text-2xl font-semibold tabular-nums">
            {fmtUSD(plan.price_usd)}
            <span className="ml-1 text-sm font-normal text-muted-foreground">/ {t(period.key, { count: period.count })}</span>
          </p>
          <p className="text-xs text-muted-foreground">
            {t('subscriptions.user.plans.allowanceLabel')}: <span className="tabular-nums">{fmtUSD(plan.allowance_usd)}</span>
          </p>
          {plan.concurrency_floor > 0 && (
            <p className="text-xs text-muted-foreground">{t('subscriptions.user.plans.floorLabel', { count: plan.concurrency_floor })}</p>
          )}
        </div>
        <div className="mt-auto">
          <Button className="w-full" disabled={disabled} onClick={onBuy}>
            <CreditCard /> {pending ? t('subscriptions.user.plans.creating') : t('subscriptions.user.plans.subscribe')}
          </Button>
        </div>
      </Card>
    </motion.div>
  )
}
