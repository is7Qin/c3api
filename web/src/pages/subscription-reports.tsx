// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 管理面订阅**运营报表**页（spec subscription-reports §4.5 / 设计 v14 §12）。
//
// 六组口径一图直出（现金流/MRR/套餐分布/授信使用率/收口原因/活跃·终止），页面只做
// 「搬运 + 渲染」：
//   - 窗口的**唯一口径**在 `lib/subscription-reports.ts`：候选值来自
//     `reportWindowOptions`，上限取服务端回执的 `window.max_days`（运行时设置，前端
//     禁写死天数；首帧才用 365 兜底）；缺省 `defaultReportDays`（= min(30, maxDays)）；
//     用户选择/上限变更由 `clampReportDays` 收敛；两端来自**单一锚点**
//     `reportWindowAnchor`（同时下发 from 与 to）；发请求前用 `validateReportWindow`
//     预检；400 体回带的 `max_days` 由 `reportErrorMaxDays` 解析并收敛选择器。
//   - 金额与比例一律走 `components/fmt.ts` 的 `fmtUSD`（API 已是 USD）与
//     `lib/subscription-reports.ts` 的 `bpText`/`usdText`（null 安全，图表轴/悬浮用）；
//   - 错误面只按状态码映射固定文案，**不渲染服务端原文**（spec §6）；
//   - `disclaimer` 四条由服务端下发（口径诚实声明），页面原样渲染——它是报表读数的
//     解释条件，不是可翻译的界面文案（服务端是唯一事实源）。
import { useEffect, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import { Area, AreaChart, CartesianGrid, XAxis, YAxis } from 'recharts'
import { RefreshCw } from 'lucide-react'
import { api } from '@/App'
import type { components } from '@/lib/api/schema'
import {
  REPORT_MAX_DAYS_FALLBACK,
  bpText,
  clampReportDays,
  defaultReportDays,
  reportErrorMaxDays,
  reportWindowAnchor,
  reportWindowOptions,
  tighterReportCap,
  usdText,
  validateReportWindow,
} from '@/lib/subscription-reports'
import { fmtUSD, formatDateTime } from '@/components/fmt'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { ChartContainer, ChartTooltip, ChartTooltipContent, type ChartConfig } from '@/components/ui/chart'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'

type SubscriptionReport = components['schemas']['SubscriptionReport']

// 报表查询键：窗口天数参与键（切换窗口 = 新查询），轮询 60s（运营视图，与 /ops 同频
// 的一半——报表是时点量 + 日桶，刷新更快没有额外信息量）。
const REPORT_QUERY_KEY = 'subscription-reports'
const REPORT_REFETCH_MS = 60_000

// REPORT_WINDOW_REJECTED 提交前预检拦下时的错误文案。
//
// 只用于 react-query 的错误载体——页面**不渲染**错误 message（spec §6：固定文案在
// i18n 里，服务端/内部原文不上屏）。正常情况下不可达：`clampReportDays` 已把天数
// 收敛到上限内，这里守的是「锚点/校验以后被改坏」的回归。
const REPORT_WINDOW_REJECTED = 'subscription report window rejected by precheck'

// 空态/加载/错误的统一渲染宽度（六段都按同一骨架，避免各段自己造壳）。
function EmptyHint({ text }: { text: string }) {
  return <p className="text-sm text-muted-foreground">{text}</p>
}

// LoadFailed 读面失败的唯一出口：固定文案 + 重试（**不**渲染服务端原文，spec §6）。
function LoadFailed({ onRetry }: { onRetry: () => void }) {
  const { t } = useTranslation()
  return (
    <div className="flex flex-wrap items-center gap-2">
      <p className="text-sm text-destructive">{t('subscriptions.reports.loadFailed')}</p>
      <Button variant="outline" size="sm" onClick={onRetry}>
        {t('subscriptions.reports.retry')}
      </Button>
    </div>
  )
}

// MoneyCell 金额单元格（API 已是 USD；0 显示 $0——"零收入"是有意义的事实）。
function MoneyCell({ value }: { value: number }) {
  return <span className="tabular-nums">{fmtUSD(value)}</span>
}

// RatioCell 万分数单元格（服务端 bp；分母 0 ⇒ 0）。
function RatioCell({ bp }: { bp: number }) {
  return <span className="tabular-nums">{bpText(bp)}</span>
}

export default function SubscriptionReports() {
  const { t } = useTranslation()
  // null = 未手动选择（跟随服务端上限的缺省 = min(30, max_days)）；否则 = 用户选的天数。
  const [pickedDays, setPickedDays] = useState<number | null>(null)
  // 服务端上限的两个来源，都进 state（而不是只读 `q.data`/`q.error`）：
  //   - `serverMaxDays`：成功响应回执的 `window.max_days`（运行时设置，权威值）；
  //   - `errorMaxDays`：400 体回带的 `max_days`（错误路径闭环）。
  // 为什么不直接读 `q.data`/`q.error`：窗口天数参与查询键 ⇒ 收敛后 key 变化、旧
  // query 被换掉（data/error 都清空）⇒ 上限被忘掉又退回缺省 30 天 ⇒ 再 400（循环）。
  const [serverMaxDays, setServerMaxDays] = useState<number | null>(null)
  const [errorMaxDays, setErrorMaxDays] = useState<number | null>(null)

  const maxDays = tighterReportCap(serverMaxDays, errorMaxDays) ?? REPORT_MAX_DAYS_FALLBACK
  // 实际窗口天数：用户选择（或 min(30, max_days)）再夹到上限内——**请求与选择器
  // 用同一个值**，不会出现「UI 显示 7 天、请求发 30 天」。
  const days = clampReportDays(pickedDays ?? defaultReportDays(maxDays), maxDays)
  const options = reportWindowOptions(maxDays)

  const q = useQuery({
    // 天数参与查询键：窗口是报表的输入，切换窗口 = 新查询。
    queryKey: [REPORT_QUERY_KEY, days],
    queryFn: () => {
      // 单一锚点：from 与 to 来自同一次 `new Date()`。用两个时钟读数会让跨度多出
      // 这段往返的毫秒数——恰好选满 `max_days` 时必然越过服务端上限 ⇒ 400。
      const window = reportWindowAnchor(new Date(), days)
      // 提交前预检（窗口口径的唯一实现在 lib）：合法才发请求，不把注定 400 的窗口
      // 发出去。正常恒为 null（days 已被 clampReportDays 收敛）。
      if (validateReportWindow(window.from, window.to, maxDays) !== null) {
        return Promise.reject(new Error(REPORT_WINDOW_REJECTED))
      }
      // **同时**下发 from 与 to：只发 from 时服务端用它的 now 当 to，跨度会多出
      // 请求在路上的时间（选 max_days 必然越限）。
      return api.getSubscriptionReport({
        from: window.from.toISOString(),
        to: window.to.toISOString(),
      })
    },
    refetchInterval: REPORT_REFETCH_MS,
  })

  // 切换天数时不能重放缓存里的旧成功或旧 400；重试成功即使复用同一份 data，也要解除旧限制。
  useEffect(() => {
    if (!q.isFetchedAfterMount || q.isFetching) return
    if (q.status === 'success' && q.data) {
      setServerMaxDays(q.data.window.max_days)
      setErrorMaxDays(null)
    } else if (q.status === 'error') {
      const fromError = reportErrorMaxDays(q.error)
      if (fromError !== undefined) setErrorMaxDays(prev => tighterReportCap(prev, fromError))
    }
  }, [q.isFetchedAfterMount, q.isFetching, q.status, q.data, q.error])

  const report = q.data

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">{t('subscriptions.reports.title')}</h1>
          <p className="text-sm text-pretty break-keep text-muted-foreground">{t('subscriptions.reports.subtitle')}</p>
        </div>
        <div className="flex flex-wrap items-center gap-3">
          <div className="w-40">
            <Select
              items={options.map(d => ({
                value: String(d),
                label: t('subscriptions.reports.windowDays', { days: d }),
              }))}
              value={String(days)}
              onValueChange={v => setPickedDays(Number(v))}
            >
              <SelectTrigger aria-label={t('subscriptions.reports.window')}>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {options.map(d => (
                  <SelectItem key={d} value={String(d)} label={t('subscriptions.reports.windowDays', { days: d })}>
                    {t('subscriptions.reports.windowDays', { days: d })}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          <Button variant="outline" size="sm" onClick={() => q.refetch()} disabled={q.isFetching}>
            <RefreshCw className={`size-4 ${q.isFetching ? 'animate-spin' : ''}`} />
            {t('subscriptions.reports.refresh')}
          </Button>
        </div>
      </div>

      <p className="text-xs text-muted-foreground">
        {t('subscriptions.reports.maxDays', { days: maxDays })}
        {report && (
          <>
            {' · '}
            {t('subscriptions.reports.range', {
              from: formatDateTime(report.window.from),
              to: formatDateTime(report.window.to),
            })}
            {' · '}
            {t('subscriptions.reports.asOf', { time: formatDateTime(report.as_of) })}
          </>
        )}
      </p>

      {q.isPending ? (
        <div className="grid gap-4 lg:grid-cols-2">
          {[0, 1, 2, 3, 4, 5].map(i => (
            <Skeleton key={i} className="h-56 w-full" />
          ))}
        </div>
      ) : q.isError || !report ? (
        <LoadFailed onRetry={() => q.refetch()} />
      ) : (
        <>
          <CashFlowCard report={report} />
          <div className="grid gap-4 lg:grid-cols-2">
            <MRRCard report={report} />
            <PlanDistributionCard report={report} />
            <CreditUsageCard report={report} />
            <CloseReasonsCard report={report} />
          </div>
          <LifecycleCard report={report} />
          <DisclaimerCard report={report} />
        </>
      )}

      {/* 轮询失败但有旧数据：保留上一次渲染 + 顶部警示（与 ops 页同款语义）。 */}
      {q.isRefetchError && (
        <Alert variant="destructive">
          <AlertTitle>{t('subscriptions.reports.loadFailed')}</AlertTitle>
          <AlertDescription>{t('subscriptions.reports.loadFailedDesc')}</AlertDescription>
        </Alert>
      )}
    </div>
  )
}

// CashFlowCard 现金流：UTC 日桶的面积图 + 窗口合计（唯一用图表的段——日序列是连续的；
// 其余五段是分组快照，表格比图更准）。
function CashFlowCard({ report }: { report: SubscriptionReport }) {
  const { t } = useTranslation()
  const buckets = report.cash_flow.buckets
  const chartConfig: ChartConfig = {
    amount: { label: t('subscriptions.reports.cashFlow.amount'), color: 'var(--chart-1)' },
  }
  const data = buckets.map(b => ({ date: b.date, amount: b.amount_usd }))
  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('subscriptions.reports.cashFlow.title')}</CardTitle>
        <CardDescription>{t('subscriptions.reports.cashFlow.desc')}</CardDescription>
        <p className="text-2xl font-semibold tabular-nums">{fmtUSD(report.cash_flow.total_usd)}</p>
      </CardHeader>
      <CardContent>
        {buckets.length === 0 ? (
          <EmptyHint text={t('subscriptions.reports.cashFlow.empty')} />
        ) : (
          <ChartContainer config={chartConfig} className="h-[260px] w-full">
            <AreaChart data={data} margin={{ left: 0, right: 8 }}>
              <defs>
                <linearGradient id="cash-flow-fill" x1="0" y1="0" x2="0" y2="1">
                  <stop offset="0%" stopColor="var(--color-amount)" stopOpacity={0.5} />
                  <stop offset="100%" stopColor="var(--color-amount)" stopOpacity={0.05} />
                </linearGradient>
              </defs>
              <CartesianGrid vertical={false} />
              <XAxis
                dataKey="date"
                tickLine={false}
                axisLine={false}
                fontSize={12}
                tickFormatter={(v: string) => v.slice(5)}
              />
              <YAxis tickLine={false} axisLine={false} fontSize={12} tickFormatter={(v: number) => usdText(v)} width={72} />
              <ChartTooltip content={<ChartTooltipContent />} />
              <Area
                type="monotone"
                dataKey="amount"
                stroke="var(--color-amount)"
                fill="url(#cash-flow-fill)"
                strokeWidth={2}
              />
            </AreaChart>
          </ChartContainer>
        )}
      </CardContent>
    </Card>
  )
}

// MRRCard MRR：时点量（as_of）按套餐聚合；`mrr_usd` 与 `active` 并列——零价套餐的
// MRR 是 0，但"有多少在期订阅"仍然有意义（后端保留该行）。
function MRRCard({ report }: { report: SubscriptionReport }) {
  const { t } = useTranslation()
  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('subscriptions.reports.mrr.title')}</CardTitle>
        <CardDescription>{t('subscriptions.reports.mrr.desc')}</CardDescription>
        <p className="text-2xl font-semibold tabular-nums">{fmtUSD(report.mrr.total_usd)}</p>
      </CardHeader>
      <CardContent>
        {report.mrr.plans.length === 0 ? (
          <EmptyHint text={t('subscriptions.reports.mrr.empty')} />
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t('subscriptions.reports.mrr.plan')}</TableHead>
                <TableHead className="text-right">{t('subscriptions.reports.mrr.mrr')}</TableHead>
                <TableHead className="text-right">{t('subscriptions.reports.mrr.active')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {report.mrr.plans.map(p => (
                <TableRow key={p.plan_id}>
                  <TableCell className="max-w-56 truncate">{p.name}</TableCell>
                  <TableCell className="text-right">
                    <MoneyCell value={p.mrr_usd} />
                  </TableCell>
                  <TableCell className="text-right tabular-nums">{p.active}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </CardContent>
    </Card>
  )
}

// PlanDistributionCard 套餐分布：窗口内周期行（含未收口）按套餐聚合。
function PlanDistributionCard({ report }: { report: SubscriptionReport }) {
  const { t } = useTranslation()
  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('subscriptions.reports.planDistribution.title')}</CardTitle>
        <CardDescription>{t('subscriptions.reports.planDistribution.desc')}</CardDescription>
      </CardHeader>
      <CardContent>
        {report.plan_distribution.length === 0 ? (
          <EmptyHint text={t('subscriptions.reports.planDistribution.empty')} />
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t('subscriptions.reports.planDistribution.plan')}</TableHead>
                <TableHead className="text-right">{t('subscriptions.reports.planDistribution.cycles')}</TableHead>
                <TableHead className="text-right">{t('subscriptions.reports.planDistribution.granted')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {report.plan_distribution.map(p => (
                <TableRow key={p.plan_id}>
                  <TableCell className="max-w-56 truncate">{p.name}</TableCell>
                  <TableCell className="text-right tabular-nums">{p.cycles}</TableCell>
                  <TableCell className="text-right">
                    <MoneyCell value={p.granted_usd} />
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </CardContent>
    </Card>
  )
}

// CreditUsageCard 授信使用率：**推断**口径（Σgranted − Σunused，只统计已收口周期）。
// 卡片上明说"推断"，与 disclaimer 第 1 条呼应——不写清楚会被读成"真实用量"。
function CreditUsageCard({ report }: { report: SubscriptionReport }) {
  const { t } = useTranslation()
  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('subscriptions.reports.creditUsage.title')}</CardTitle>
        <CardDescription>{t('subscriptions.reports.creditUsage.desc')}</CardDescription>
        <div className="flex flex-wrap items-baseline gap-6 pt-1">
          <div>
            <p className="text-xs text-muted-foreground">{t('subscriptions.reports.creditUsage.granted')}</p>
            <p className="text-lg font-semibold tabular-nums">{fmtUSD(report.credit_usage.granted_usd)}</p>
          </div>
          <div>
            <p className="text-xs text-muted-foreground">{t('subscriptions.reports.creditUsage.used')}</p>
            <p className="text-lg font-semibold tabular-nums">{fmtUSD(report.credit_usage.used_usd)}</p>
          </div>
          <div>
            <p className="text-xs text-muted-foreground">{t('subscriptions.reports.creditUsage.ratio')}</p>
            <p className="text-lg font-semibold tabular-nums">{bpText(report.credit_usage.ratio_bp)}</p>
          </div>
        </div>
      </CardHeader>
      <CardContent>
        {report.credit_usage.plans.length === 0 ? (
          <EmptyHint text={t('subscriptions.reports.creditUsage.empty')} />
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t('subscriptions.reports.creditUsage.plan')}</TableHead>
                <TableHead className="text-right">{t('subscriptions.reports.creditUsage.granted')}</TableHead>
                <TableHead className="text-right">{t('subscriptions.reports.creditUsage.used')}</TableHead>
                <TableHead className="text-right">{t('subscriptions.reports.creditUsage.ratio')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {report.credit_usage.plans.map(p => (
                <TableRow key={p.plan_id}>
                  <TableCell className="max-w-48 truncate">{p.name}</TableCell>
                  <TableCell className="text-right">
                    <MoneyCell value={p.granted_usd} />
                  </TableCell>
                  <TableCell className="text-right">
                    <MoneyCell value={p.used_usd} />
                  </TableCell>
                  <TableCell className="text-right">
                    <RatioCell bp={p.ratio_bp} />
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </CardContent>
    </Card>
  )
}

// CloseReasonsCard 未用/吊销/升级折抵：三个原因固定存在；升级组的 granted 与 charged
// **分列**（两者不等是折算/折抵的正常结果），其余原因只有未用额度。
function CloseReasonsCard({ report }: { report: SubscriptionReport }) {
  const { t } = useTranslation()
  const cr = report.close_reasons
  const rows = [
    {
      key: 'expire',
      label: t('subscriptions.reports.closeReasons.expire'),
      unused: cr.expire.unused_usd,
      discount: null,
      charged: null,
      granted: null,
    },
    {
      key: 'revoke',
      label: t('subscriptions.reports.closeReasons.revoke'),
      unused: cr.revoke.unused_usd,
      discount: null,
      charged: null,
      granted: null,
    },
    {
      key: 'upgrade',
      label: t('subscriptions.reports.closeReasons.upgrade'),
      unused: cr.upgrade.unused_usd,
      discount: cr.upgrade.credit_discount_usd,
      charged: cr.upgrade.charged_usd,
      granted: cr.upgrade.granted_usd,
    },
  ]
  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('subscriptions.reports.closeReasons.title')}</CardTitle>
        <CardDescription>{t('subscriptions.reports.closeReasons.desc')}</CardDescription>
      </CardHeader>
      <CardContent>
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>{t('subscriptions.reports.closeReasons.reason')}</TableHead>
              <TableHead className="text-right">{t('subscriptions.reports.closeReasons.unused')}</TableHead>
              <TableHead className="text-right">{t('subscriptions.reports.closeReasons.discount')}</TableHead>
              <TableHead className="text-right">{t('subscriptions.reports.closeReasons.charged')}</TableHead>
              <TableHead className="text-right">{t('subscriptions.reports.closeReasons.granted')}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.map(r => (
              <TableRow key={r.key}>
                <TableCell>{r.label}</TableCell>
                <TableCell className="text-right">
                  <MoneyCell value={r.unused} />
                </TableCell>
                <TableCell className="text-right">
                  {r.discount === null ? '—' : <MoneyCell value={r.discount} />}
                </TableCell>
                <TableCell className="text-right">
                  {r.charged === null ? '—' : <MoneyCell value={r.charged} />}
                </TableCell>
                <TableCell className="text-right">
                  {r.granted === null ? '—' : <MoneyCell value={r.granted} />}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </CardContent>
    </Card>
  )
}

// LifecycleCard 活跃/终止：状态计数是当前派生载体；终止率与期初分母是**近似**
// （`approximate` 恒 true，徽章 + disclaimer 第 4 条同时说明）。
function LifecycleCard({ report }: { report: SubscriptionReport }) {
  const { t } = useTranslation()
  const lc = report.lifecycle
  const tiles = [
    { key: 'active', label: t('subscriptions.reports.lifecycle.active'), value: String(lc.active) },
    { key: 'grace', label: t('subscriptions.reports.lifecycle.grace'), value: String(lc.grace) },
    { key: 'pending', label: t('subscriptions.reports.lifecycle.pending'), value: String(lc.pending) },
    { key: 'canceled', label: t('subscriptions.reports.lifecycle.canceled'), value: String(lc.canceled) },
    { key: 'terminated', label: t('subscriptions.reports.lifecycle.terminated'), value: String(lc.terminated) },
    { key: 'opening', label: t('subscriptions.reports.lifecycle.openingBase'), value: String(lc.opening_base) },
    { key: 'churn', label: t('subscriptions.reports.lifecycle.churn'), value: bpText(lc.churn_bp) },
  ]
  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex flex-wrap items-center gap-2">
          {t('subscriptions.reports.lifecycle.title')}
          {lc.approximate && (
            <Badge variant="secondary">{t('subscriptions.reports.lifecycle.approximate')}</Badge>
          )}
        </CardTitle>
        <CardDescription>{t('subscriptions.reports.lifecycle.desc')}</CardDescription>
      </CardHeader>
      <CardContent>
        {lc.active + lc.grace + lc.pending + lc.canceled + lc.terminated + lc.opening_base === 0 ? (
          <EmptyHint text={t('subscriptions.reports.lifecycle.empty')} />
        ) : (
          <div className="grid grid-cols-2 gap-4 sm:grid-cols-3 lg:grid-cols-4">
            {tiles.map(tile => (
              <div key={tile.key}>
                <p className="text-xs text-muted-foreground">{tile.label}</p>
                <p className="text-lg font-semibold tabular-nums">{tile.value}</p>
              </div>
            ))}
          </div>
        )}
      </CardContent>
    </Card>
  )
}

// DisclaimerCard 口径诚实声明（四条，服务端文案，原样渲染——顺序即契约）。
function DisclaimerCard({ report }: { report: SubscriptionReport }) {
  const { t } = useTranslation()
  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('subscriptions.reports.disclaimer.title')}</CardTitle>
        <CardDescription>{t('subscriptions.reports.disclaimer.desc')}</CardDescription>
      </CardHeader>
      <CardContent>
        <ul className="list-disc space-y-1.5 pl-5 text-sm text-muted-foreground">
          {report.disclaimer.map((line, i) => (
            <li key={i}>{line}</li>
          ))}
        </ul>
      </CardContent>
    </Card>
  )
}
