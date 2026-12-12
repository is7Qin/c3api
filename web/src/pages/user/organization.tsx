// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 用户端「组织」页（/user/organization，P5 展示收敛，spec 2026-12-12 §9.3 + 用户裁决 E）：
//
//   - **成员卡**：自己的付款开关事实 + **额度进度条**（`已用 / 上限`；`limit==0` 显示
//     unlimited；超额用危险色 + 超额量）。数据 = `GET /api/user/me/org` 的字段白名单
//     （role/use_org_balance/fallback_personal/spend_limit_millis/spend_used_millis；
//     **没有** org_id、组织余额、其它成员 —— K10）。
//   - **owner 额外**（角色 = owner，且只走 owner 面端点，非 owner 一律 404）：
//     组织卡（名称/总余额/应收）+ 对账（R4 恒等式 ok/delta）+ 用量（逐日 / 按模型 /
//     按分组；窗口天数由 capabilities 的 max_days 派生 —— K17 不写死天数）。
//   - 非成员：空态（`/me/org` 404 与「没有自己的行」同构，前端不区分「不存在/被移除」）。
//
// 进度条形态**不复用** keys.tsx 的纯文本（用户明确要进度条）；组件用
// `components/ui/progress`（@base-ui/react 底座，已装依赖，不是新抽象）。
// 纯逻辑（三态/百分比/剩余/超额）在 `lib/org-budget.ts`，用例在 `org-budget.test.ts`。
//
// 用量面板与「按模型/按分组」表格与**管理台组织用量弹窗共用** `components/org-usage.tsx`
// （同一份数据形状、同一套天数选择器派生逻辑），页面不再各写一份表格。

import { useQuery } from '@tanstack/react-query'
import { Building2, Gauge, ReceiptText, Scale } from 'lucide-react'
import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { ApiError, userApi } from '@/lib/api/client'
import {
  orgBudgetOverspent,
  orgBudgetPercent,
  orgBudgetRemaining,
  orgBudgetState,
} from '@/lib/org-budget'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Progress } from '@/components/ui/progress'
import { Skeleton } from '@/components/ui/skeleton'
import { formatQuotaMillis } from '@/components/fmt'
import {
  OrgUsageDailyTable,
  OrgUsageGroupTable,
  OrgUsageModelTable,
  OrgUsageSummaryCards,
  StatsDaysSelect,
  TruncationHint,
} from '@/components/org-usage'
import { clampStatsDays, maxDaysFromError } from '@/lib/stats-days'

// isNotFound 把「没有组织成员资格」从其它错误里分开（/me/org 的 404 与「不存在」同构）。
function isNotFound(err: unknown): boolean {
  return err instanceof ApiError && err.status === 404
}

export default function UserOrganization() {
  const { t } = useTranslation()

  const meQ = useQuery({ queryKey: ['user', 'me', 'org'], queryFn: () => userApi.getMyOrgMembership() })
  const isOwner = meQ.data?.role === 'owner'

  // owner 面只对 owner 发请求（非 owner 必 404，不发请求避免噪音）。
  const summaryQ = useQuery({
    queryKey: ['user', 'org', 'summary'],
    queryFn: () => userApi.getUserOrgSummary(),
    enabled: isOwner,
  })
  const reconQ = useQuery({
    queryKey: ['user', 'org', 'reconciliation'],
    queryFn: () => userApi.getUserOrgReconciliation(),
    enabled: isOwner,
  })
  // 报表天数上限来自运行时配置（K17）：capabilities 的 max_days 是**唯一**来源，
  // 选项与默认值都由 lib/stats-days 派生（页面不写死天数）。
  const capsQ = useQuery({
    queryKey: ['user', 'stats', 'capabilities'],
    queryFn: () => userApi.getMyStatsCapabilities(),
    enabled: isOwner,
  })
  const maxDays = capsQ.data?.max_days ?? 0
  const [usageDays, setUsageDays] = useState(30)
  useEffect(() => {
    if (capsQ.data) setUsageDays(prev => clampStatsDays(prev, maxDays))
  }, [capsQ.data, maxDays])
  const usageQ = useQuery({
    queryKey: ['user', 'org', 'usage', { days: usageDays }],
    queryFn: () => userApi.getUserOrgUsage({ days: usageDays }),
    enabled: isOwner && capsQ.isSuccess,
  })
  // K17 错误路径闭环：400 回带 max_days ⇒ 收敛选择器（错误照常展示，不静默裁剪）。
  useEffect(() => {
    const errMaxDays = maxDaysFromError(usageQ.error)
    if (errMaxDays !== undefined) setUsageDays(prev => clampStatsDays(prev, errMaxDays))
  }, [usageQ.error])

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
            <CardContent>
              <p className="text-sm text-muted-foreground">{t('user.organization.emptyDesc')}</p>
            </CardContent>
          </Card>
        </div>
      )
    }
    return (
      <div className="mx-auto w-full space-y-6">
        {header}
        <Alert variant="destructive">
          <AlertTitle>{t('user.common.error')}</AlertTitle>
          <AlertDescription>{(meQ.error as Error).message}</AlertDescription>
        </Alert>
      </div>
    )
  }

  const me = meQ.data
  if (!me) return null
  const budget = {
    limitMillis: me.spend_limit_millis ?? 0,
    usedMillis: me.spend_used_millis ?? 0,
  }
  const state = orgBudgetState(budget)
  const percent = orgBudgetPercent(budget)
  const remaining = orgBudgetRemaining(budget)

  return (
    <div className="mx-auto w-full space-y-6">
      {header}

      {/* —— 我的成员资格 + 额度进度条（成员可见：只有自己的额度/付款开关）—— */}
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
        </CardContent>
      </Card>

      {/* —— owner 额外：组织卡 + 对账 + 用量（窗口 = 运行时 capabilities.max_days，K17；成员看不到这些字段，K10）—— */}
      {isOwner && (
        <div className="grid grid-cols-1 gap-5 lg:grid-cols-2">
          <Card>
            <CardHeader>
              <CardDescription className="flex items-center gap-1.5">
                <Building2 className="size-4" /> {t('user.organization.ownerCard.title')}
              </CardDescription>
              <CardTitle className="text-lg">
                {summaryQ.isError ? '—' : (summaryQ.data?.organization.Name ?? '—')}
              </CardTitle>
            </CardHeader>
            <CardContent>
              {summaryQ.isError ? (
                <p className="text-sm text-destructive">{(summaryQ.error as Error).message}</p>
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
                  (reconQ.error as Error).message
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

          {/* 用量（聚合桶读面；窗口天数由 capabilities.max_days 派生 —— K17。
              超上限 400 由后端拒绝并回带 max_days，这里如实展示错误、不静默裁剪。 */}
          <Card className="lg:col-span-2">
            <CardHeader>
              <CardDescription className="flex items-center gap-1.5">
                <ReceiptText className="size-4" /> {t('orgUsage.title')}
              </CardDescription>
              <CardTitle className="flex flex-wrap items-center justify-between gap-2 text-lg">
                <span className="text-sm font-normal text-muted-foreground">
                  {usageQ.isError
                    ? (usageQ.error as Error).message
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
        </div>
      )}
    </div>
  )
}

