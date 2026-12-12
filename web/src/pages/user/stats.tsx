// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { useEffect, useMemo, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { BarChart3, KeyRound } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { Area, AreaChart, Bar, BarChart, CartesianGrid, Line, XAxis, YAxis } from 'recharts'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { ChartContainer, ChartLegend, ChartLegendContent, ChartTooltip, ChartTooltipContent, type ChartConfig } from '@/components/ui/chart'
import { DateRangePicker } from '@/components/date-range-picker'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Skeleton } from '@/components/ui/skeleton'
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { browserTimeZone, fmtTTFT, formatDateTime, localOffsetSuffix, toRFC3339 } from '@/components/fmt'
import { StatsWindowNotice } from '@/components/stats-window-notice'
import {
  OrgUsageDailyTable,
  OrgUsageSummaryCards,
  StatsDaysSelect,
  TruncationHint,
  UserKeyUsageTable,
} from '@/components/org-usage'
import { compositeMaxSpanSeconds, kindCostCapSeconds } from '@/lib/stats-capabilities'
import { cacheHitRate } from '@/lib/stats-cache'
import { clampStatsDays, maxDaysFromError } from '@/lib/stats-days'
import { userApi } from '@/lib/api/client'
import { useDebounced } from '@/lib/use-debounced'

type Metric = 'requests' | 'tokens'
type Granularity = 'hour' | 'day'

function defaultRange() {
  const to = new Date()
  const from = new Date(to.getTime() - 24 * 3600 * 1000)
  const local = (d: Date) =>
    `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}T${pad2(d.getHours())}:${pad2(d.getMinutes())}`
  return { from: local(from), to: local(to) }
}

const pad2 = (n: number) => String(n).padStart(2, '0')

export default function UserStats() {
  const { t } = useTranslation()
  const [range, setRange] = useState(defaultRange)
  // true = 仍是挂载时的「近 24h」预设：趋势与 TTFT 发 window=24h。
  // 用户用选择器改成任意绝对区间后置空，改发 from+to（恰择一）。
  const [preset, setPreset] = useState(true)
  const onRange = (next: { from: string; to: string }) => {
    setPreset(false)
    setRange(next)
  }
  const [granularity, setGranularity] = useState<Granularity>('hour')
  const [metric, setMetric] = useState<Metric>('tokens')
  const [modelInput, setModelInput] = useState('')
  const debouncedModel = useDebounced(modelInput, 300)
  const [hidden, setHidden] = useState<Set<string>>(new Set())
  const toggleSeries = (key: string) => {
    setHidden(prev => {
      const next = new Set(prev)
      if (next.has(key)) next.delete(key)
      else next.add(key)
      return next
    })
  }

  // timezone = 浏览器 IANA 时区（服务端按本地桶界精确聚合；label 用 new Date
  // 本地渲染恰一次）。预设发 window=；自定义绝对区间发 from+to。两个调用
  // 分开写，避免一个对象同时带 window 和 from。
  const trendKey = { preset, from: range.from, to: range.to, granularity, model: debouncedModel }
  const { data, isLoading, isError, error } = useQuery({
    queryKey: ['user', 'stats', trendKey],
    queryFn: () => preset
      ? userApi.getMyStats({ window: '24h', granularity, model: debouncedModel || undefined, timezone: browserTimeZone() })
      : userApi.getMyStats({
          from: toRFC3339(range.from)!,
          to: toRFC3339(range.to)!,
          granularity,
          model: debouncedModel || undefined,
          timezone: browserTimeZone(),
        }),
  })
  const rows = data ?? []
  // label 跨桶唯一纪律（同管理台 stats.tsx）：recharts category 轴按 label
  // 去重；DST fall-back 重复墙钟 label（01:00 = EDT/EST 两个绝对桶）计数后
  // 仅对重复项追加数值 UTC 偏移（RFC3339 形态）消歧，唯一 label 原样。
  const labeledRows = useMemo(() => {
    const base = rows.map(r => {
      const d = r.BucketTime ? new Date(r.BucketTime) : null
      const label = d && !Number.isNaN(d.getTime())
        ? granularity === 'hour'
          ? `${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`
          : `${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}`
        : r.BucketTime ?? '—'
      return { ...r, label, time: r.BucketTime ?? '', tableLabel: formatDateTime(r.BucketTime) }
    })
    const counts = new Map<string, number>()
    for (const r of base) counts.set(r.label, (counts.get(r.label) ?? 0) + 1)
    if (![...counts.values()].some(n => n > 1)) return base
    return base.map(r => {
      if ((counts.get(r.label) ?? 0) < 2) return r
      const d = new Date(r.time)
      return Number.isNaN(d.getTime())
        ? r
        : { ...r, label: r.label + localOffsetSuffix(d), tableLabel: r.tableLabel + localOffsetSuffix(d) }
    })
  }, [rows, granularity])

  // 统计能力（本部署能查多久）：per-deployment 常量，按部署缓存（staleTime 无限）。
  // 用户面包走 /api/user/stats/capabilities——与 /api/admin/stats/capabilities 是
  // 同一份服务端投影，但普通用户拿不到 /api/admin/*（platform_admin 凭据）。
  const capsQ = useQuery({
    queryKey: ['user', 'stats-capabilities'],
    queryFn: () => userApi.getMyStatsCapabilities(),
    staleTime: Infinity,
  })
  // 我的 key 用量（P5）：窗口天数由 capabilities.max_days 派生（K17，不写死天数）。
  const keyMaxDays = capsQ.data?.max_days ?? 0
  const [keyDays, setKeyDays] = useState(30)
  useEffect(() => {
    if (capsQ.data) setKeyDays(prev => clampStatsDays(prev, keyMaxDays))
  }, [capsQ.data, keyMaxDays])
  const keyUsageQ = useQuery({
    queryKey: ['user', 'stats-keys', { days: keyDays }],
    queryFn: () => userApi.getMyStatsKeys({ days: keyDays }),
    enabled: capsQ.isSuccess,
  })
  // K17 错误路径闭环（capabilities 未到/缓存过期时的 400 仍要收敛选择器）。
  useEffect(() => {
    const errMaxDays = maxDaysFromError(keyUsageQ.error)
    if (errMaxDays !== undefined) setKeyDays(prev => clampStatsDays(prev, errMaxDays))
  }, [keyUsageQ.error])
  // 挂载时固定一次（渲染期不读时钟——与 defaultRange 同纪律）。
  const [mountedMs] = useState(() => Date.now())
  // TTFT 卡片上限 = kinds.ttft_exact 的成本上限（原先硬编码 7d——能力上移到唯一
  // 来源）。未知（能力未就绪）⇒ 不钳制：宁可由服务端按同一常量拒绝并回显原因，
  // 也不假装一个前端自有的上限。
  const ttftCapSeconds = kindCostCapSeconds(capsQ.data, 'ttft_exact')
  // 钳制后的跨度恰好等于上限（168h 整）才发 window=168h。更短的自定义区间
  // 继续发绝对 from/to——不把一段任意区间伪装成时长，也不为了钳制把下界
  // 减到一个不对齐的绝对时刻。挂载预设就是 24h，短于任何上限。
  const ttftSpanMs = new Date(range.to).getTime() - new Date(range.from).getTime()
  const ttftClamped = !preset && ttftCapSeconds !== undefined && !Number.isNaN(ttftSpanMs)
    && ttftSpanMs > ttftCapSeconds * 1000 && ttftCapSeconds % 3600 === 0
  const ttftKey = preset
    ? { window: '24h', model: debouncedModel }
    : ttftClamped
      ? { window: `${ttftCapSeconds! / 3600}h`, model: debouncedModel }
      : { from: range.from, to: range.to, model: debouncedModel }
  const ttftQ = useQuery({
    queryKey: ['user', 'stats-ttft', ttftKey],
    queryFn: () => {
      const model = debouncedModel || undefined
      if (preset) return userApi.getMyStatsTTFT({ window: '24h', model })
      if (ttftClamped) return userApi.getMyStatsTTFT({ window: `${ttftCapSeconds! / 3600}h`, model })
      return userApi.getMyStatsTTFT({ from: toRFC3339(range.from)!, to: toRFC3339(range.to)!, model })
    },
  })
  // 选择器裁剪：趋势图（entity_trend）的可服务跨度（>90d 的窗口在任何存储上都被拒）。
  const maxSpanSeconds = compositeMaxSpanSeconds(capsQ.data, ['entity_trend'])
  const minDate = maxSpanSeconds === undefined ? undefined : new Date(mountedMs - maxSpanSeconds * 1000)

  const chartConfig = {
    requests: { label: t('user.stats.metricRequests'), color: 'var(--chart-1)' },
    input: { label: t('user.stats.chart.seriesInput'), color: 'var(--chart-1)' },
    cacheRead: { label: t('user.stats.chart.seriesCacheRead'), color: 'var(--chart-2)' },
    output: { label: t('user.stats.chart.seriesOutput'), color: 'var(--chart-3)' },
    cacheWrite: { label: t('user.stats.chart.seriesCacheWrite'), color: 'var(--chart-4)' },
    hitRate: { label: t('user.stats.chart.seriesHitRate'), color: 'var(--chart-5)' },
  } satisfies ChartConfig

  const chartData = useMemo(
    () => labeledRows.map(r => {
      const cacheRead = r.CacheReadTokens ?? 0
      const input = r.InputTokens ?? 0
      return {
        label: r.label,
        requests: r.RequestCount ?? 0,
        input,
        cacheRead,
        output: r.OutputTokens ?? 0,
        cacheWrite: r.CacheCreationTokens ?? 0,
        // 命中率判据与管理台统计页同源（lib/stats-cache），不在本页内联公式。
        hitRate: cacheHitRate(input, cacheRead, r.CacheCreationTokens ?? 0),
      }
    }),
    [labeledRows]
  )

  return (
    <div className="space-y-6">
      <div>
        <h1 className="text-2xl font-semibold tracking-tight">{t('user.stats.title')}</h1>
        <p className="text-sm text-muted-foreground">{t('user.stats.subtitle')}</p>
      </div>

      <Card className="p-4">
        <div className="flex flex-nowrap items-start gap-5 overflow-x-auto">
          <div className="w-[14rem] shrink-0 space-y-1.5">
            <Label>{t('dateRange.label')}</Label>
            <DateRangePicker value={range} onChange={onRange} minDate={minDate} />
          </div>
          <div className="shrink-0 space-y-1.5">
            <Label>{t('user.stats.granularity')}</Label>
            <Tabs value={granularity} onValueChange={v => v && setGranularity(v as Granularity)}>
              <TabsList>
                <TabsTrigger value="hour">{t('user.stats.granularityHour')}</TabsTrigger>
                <TabsTrigger value="day">{t('user.stats.granularityDay')}</TabsTrigger>
              </TabsList>
            </Tabs>
          </div>
          <div className="shrink-0 space-y-1.5">
            <Label>{t('user.stats.metric')}</Label>
            <Tabs value={metric} onValueChange={v => v && setMetric(v as Metric)}>
              <TabsList>
                <TabsTrigger value="requests">{t('user.stats.metricRequests')}</TabsTrigger>
                <TabsTrigger value="tokens">{t('user.stats.metricTokens')}</TabsTrigger>
              </TabsList>
            </Tabs>
          </div>
          <div className="w-[12rem] shrink-0 space-y-1.5">
            <Label htmlFor="user-stats-model">{t('user.stats.modelLabel')}</Label>
            <Input id="user-stats-model" placeholder={t('user.stats.modelPlaceholder')} value={modelInput} onChange={e => setModelInput(e.target.value)} />
          </div>
        </div>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>{metric === 'requests' ? t('user.stats.chartRequestsTitle') : t('user.stats.chartTokensTitle')}</CardTitle>
          <CardDescription>
            {metric === 'requests' ? `${t('user.stats.chartDesc')} · ${t('user.stats.requestsNote')}` : t('user.stats.chartDesc')}
          </CardDescription>
        </CardHeader>
        <CardContent>
          {isError ? (
            <div>
              <p className="text-sm text-destructive">{t('common.loadFailed', { message: (error as Error).message })}</p>
              <StatsWindowNotice error={error} />
            </div>
          ) : isLoading ? (
            <Skeleton className="h-[320px] w-full" />
          ) : labeledRows.length === 0 ? (
            <div className="flex flex-col items-center gap-2 py-10 text-muted-foreground">
              <BarChart3 className="size-10" />
              <p className="font-medium">{t('user.stats.emptyTitle')}</p>
              <p className="text-sm">{t('user.stats.emptyDesc')}</p>
            </div>
          ) : (
            <ChartContainer config={chartConfig} className="h-[320px] w-full">
              {metric === 'requests' ? (
                <BarChart accessibilityLayer data={chartData}>
                  <defs>
                    <linearGradient id="bar-glass-fill" x1="0" y1="0" x2="0" y2="1">
                      <stop offset="0%" stopColor="var(--color-requests)" className="bar-glass-hi" />
                      <stop offset="100%" stopColor="var(--color-requests)" className="bar-glass-lo" />
                    </linearGradient>
                  </defs>
                  <CartesianGrid vertical={false} />
                  <XAxis dataKey="label" tickCount={chartData.length} tickLine={false} tickMargin={10} axisLine={false} fontSize={12} />
                  <YAxis tickLine={false} axisLine={false} tickMargin={8} fontSize={12} allowDecimals={false} />
                  <ChartTooltip content={<ChartTooltipContent />} />
                  <Bar dataKey="requests" fill="url(#bar-glass-fill)" radius={4} maxBarSize={48} />
                </BarChart>
              ) : (
                <AreaChart accessibilityLayer data={chartData} margin={{ left: 0, right: 8 }}>
                  <CartesianGrid vertical={false} />
                  <XAxis dataKey="label" tickCount={chartData.length} tickLine={false} tickMargin={10} axisLine={false} fontSize={12} />
                  <YAxis yAxisId="left" tickLine={false} axisLine={false} tickMargin={8} fontSize={12} allowDecimals={false} />
                  <YAxis
                    yAxisId="right"
                    orientation="right"
                    domain={[0, 100]}
                    tickFormatter={(v: number) => `${v}%`}
                    tickLine={false}
                    axisLine={false}
                    tickMargin={8}
                    fontSize={12}
                  />
                  <ChartTooltip
                    content={
                      <ChartTooltipContent
                        formatter={(value, name, item) => (
                          <>
                            <div
                              className="h-2.5 w-2.5 shrink-0 rounded-[2px]"
                              style={{ backgroundColor: item?.color }}
                            />
                            <div className="flex flex-1 items-center justify-between leading-none">
                              <span className="text-muted-foreground">
                                {chartConfig[String(name) as keyof typeof chartConfig]?.label ?? String(name)}
                              </span>
                              <span className="font-mono font-medium text-foreground tabular-nums">
                                {name === 'hitRate'
                                  ? `${Number(value).toFixed(1)}%`
                                  : Number(value).toLocaleString()}
                              </span>
                            </div>
                          </>
                        )}
                      />
                    }
                  />
                  <ChartLegend content={<ChartLegendContent className="flex-wrap gap-x-4 gap-y-2 [&>div]:shrink-0 [&>div]:whitespace-nowrap" onItemClick={toggleSeries} hiddenKeys={hidden} />} />
                  <Area yAxisId="left" dataKey="input" type="linear" fill="var(--color-input)" fillOpacity={0.2} stroke="var(--color-input)" strokeWidth={2} hide={hidden.has('input')} />
                  <Area yAxisId="left" dataKey="cacheRead" type="linear" fill="var(--color-cacheRead)" fillOpacity={0.2} stroke="var(--color-cacheRead)" strokeWidth={2} hide={hidden.has('cacheRead')} />
                  <Area yAxisId="left" dataKey="output" type="linear" fill="var(--color-output)" fillOpacity={0.2} stroke="var(--color-output)" strokeWidth={2} hide={hidden.has('output')} />
                  <Area yAxisId="left" dataKey="cacheWrite" type="linear" fill="var(--color-cacheWrite)" fillOpacity={0.2} stroke="var(--color-cacheWrite)" strokeWidth={2} hide={hidden.has('cacheWrite')} />
                  <Line yAxisId="right" dataKey="hitRate" type="linear" stroke="var(--color-hitRate)" strokeWidth={2} dot={false} strokeDasharray="6 3" hide={hidden.has('hitRate')} />
                </AreaChart>
              )}
            </ChartContainer>
          )}
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>{t('user.stats.ttft.title')}</CardTitle>
          <CardDescription>{t('user.stats.ttft.desc')}</CardDescription>
          {ttftClamped && ttftCapSeconds !== undefined && (
            <p className="text-xs text-muted-foreground">
              {t('user.stats.ttft.clamped', { days: Math.round(ttftCapSeconds / 86400) })}
            </p>
          )}
        </CardHeader>
        <CardContent>
          {ttftQ.isError ? (
            <div>
              <p className="text-sm text-destructive">{t('common.loadFailed', { message: (ttftQ.error as Error).message })}</p>
              <StatsWindowNotice error={ttftQ.error} />
            </div>
          ) : ttftQ.isLoading ? (
            <div className="grid grid-cols-3 gap-4">
              {Array.from({ length: 3 }).map((_, i) => <Skeleton key={i} className="h-16" />)}
            </div>
          ) : (
            <>
              <div className="grid grid-cols-3 gap-4">
                {([
                  { key: 'avg', labelKey: 'user.stats.ttft.avg', value: ttftQ.data?.AvgMS ?? 0 },
                  { key: 'p95', labelKey: 'user.stats.ttft.p95', value: ttftQ.data?.P95MS ?? 0 },
                  { key: 'p99', labelKey: 'user.stats.ttft.p99', value: ttftQ.data?.P99MS ?? 0 },
                ] as const).map(({ key, labelKey, value }) => (
                  <div key={key}>
                    <div className="text-sm text-muted-foreground">{t(labelKey)}</div>
                    <div className="text-2xl font-semibold tabular-nums">{fmtTTFT(value)}</div>
                  </div>
                ))}
              </div>
              {ttftQ.data?.Source && (
                <p className="mt-3 text-xs text-muted-foreground">{t('user.stats.ttft.source', { source: ttftQ.data.Source })}</p>
              )}
            </>
          )}
        </CardContent>
      </Card>

      <Card className="bg-transparent border-0 shadow-none backdrop-blur-none p-0">
        {isError ? (
          <div className="p-4">
            <p className="text-sm text-destructive">{t('common.loadFailed', { message: (error as Error).message })}</p>
            <StatsWindowNotice error={error} />
          </div>
        ) : (
          <ScrollArea className="max-h-[calc(100dvh-20rem)] min-h-0 rounded-[14px] border border-[rgba(19,45,83,0.26)] bg-[color:var(--glass-card-light)] shadow-[inset_0_1px_0_rgba(255,255,255,0.5),0_10px_36px_rgba(19,45,83,0.16)] backdrop-blur-[var(--glass-blur)] dark:bg-[color:var(--glass-card-dark)] dark:shadow-[inset_0_1px_0_rgba(255,255,255,0.07),0_10px_36px_rgba(2,6,14,0.5)] dark:border-[rgba(148,180,220,0.32)]" showHorizontal data-od-id="table-scroll-user-stats">
          <Table className="min-w-[1100px]" containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
            <TableHeader>
              <TableRow>
                <TableHead>{t('user.stats.table.time')}</TableHead>
                <TableHead className="text-right">{t('user.stats.table.requests')}</TableHead>
                <TableHead className="text-right">{t('user.stats.table.errors')}</TableHead>
                <TableHead className="text-right">{t('user.stats.table.calls')}</TableHead>
                <TableHead className="text-right">{t('user.stats.table.promptTokens')}</TableHead>
                <TableHead className="text-right">{t('user.stats.table.completionTokens')}</TableHead>
                <TableHead className="text-right">{t('user.stats.table.cacheReadTokens')}</TableHead>
                <TableHead className="text-right">{t('user.stats.table.cacheCreationTokens')}</TableHead>
                <TableHead className="text-right">{t('user.stats.table.totalTokens')}</TableHead>
                <TableHead className="text-right">{t('user.stats.table.cost')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody className="[&_td]:py-3">
              {isLoading
                ? Array.from({ length: 5 }).map((_, i) => (
                    <TableRow key={i}>
                      {Array.from({ length: 10 }).map((_, j) => (
                        <TableCell key={j}><Skeleton className="h-4" /></TableCell>
                      ))}
                    </TableRow>
                  ))
                : labeledRows.length === 0
                  ? (
                    <TableRow>
                      <TableCell colSpan={10} className="!py-10 text-center text-muted-foreground">{t('user.stats.emptyTitle')}</TableCell>
                    </TableRow>
                  )
                  : labeledRows.map(r => (
                    <TableRow key={r.time}>
                      <TableCell className="text-xs text-muted-foreground whitespace-nowrap tabular-nums">{r.tableLabel}</TableCell>
                      <TableCell className="text-right tabular-nums">{r.RequestCount ?? 0}</TableCell>
                      <TableCell className="text-right tabular-nums">{r.ErrorCount ?? 0}</TableCell>
                      <TableCell className="text-right tabular-nums">{r.CallCount ?? 0}</TableCell>
                      <TableCell className="text-right tabular-nums">{r.InputTokens ?? 0}</TableCell>
                      <TableCell className="text-right tabular-nums">{r.OutputTokens ?? 0}</TableCell>
                      <TableCell className="text-right tabular-nums">{r.CacheReadTokens ?? 0}</TableCell>
                      <TableCell className="text-right tabular-nums">{r.CacheCreationTokens ?? 0}</TableCell>
                      <TableCell className="text-right tabular-nums">{r.TotalTokens ?? 0}</TableCell>
                      <TableCell className="text-right tabular-nums">{`$${(r.Cost ?? 0).toFixed(4)}`}</TableCell>
                    </TableRow>
                  ))}
            </TableBody>
          </Table>
          </ScrollArea>
        )}
      </Card>

      {/* 我的 key 用量（P5）：key 集合由后端用当前用户名下的 key 收死（请求不接受
          key id 参数）；数据源 = entity_type='key' 聚合桶。窗口天数由 capabilities
          的 max_days 派生（K17：不写死天数；超限 400 由后端回带 max_days）。 */}
      <Card>
        <CardHeader>
          <CardDescription className="flex items-center gap-1.5">
            <KeyRound className="size-4" /> {t('orgUsage.myKeys.title')}
          </CardDescription>
          <CardTitle className="flex flex-wrap items-center justify-between gap-2 text-lg">
            <span className="text-sm font-normal text-muted-foreground">
              {keyUsageQ.isError
                ? (keyUsageQ.error as Error).message
                : keyUsageQ.data
                  ? t('orgUsage.windowDays', { days: keyUsageQ.data.days })
                  : '—'}
            </span>
            <StatsDaysSelect maxDays={keyMaxDays} days={keyDays} onChange={setKeyDays} />
          </CardTitle>
        </CardHeader>
        <CardContent className="space-y-5">
          {keyUsageQ.isLoading ? (
            <Skeleton className="h-24" />
          ) : keyUsageQ.data && !keyUsageQ.isError ? (
            <>
              <OrgUsageSummaryCards report={keyUsageQ.data} />
              <div>
                <h3 className="mb-2 text-sm font-medium">{t('orgUsage.byKey')}</h3>
                <UserKeyUsageTable keys={keyUsageQ.data.keys} />
                {keyUsageQ.data.keys_truncated && (
                  <TruncationHint
                    message={t('orgUsage.truncatedKeys', {
                      shown: keyUsageQ.data.keys.length,
                      total: keyUsageQ.data.keys_total,
                    })}
                  />
                )}
              </div>
              <div>
                <h3 className="mb-2 text-sm font-medium">{t('orgUsage.daily')}</h3>
                <OrgUsageDailyTable daily={keyUsageQ.data.daily} />
              </div>
            </>
          ) : null}
        </CardContent>
      </Card>
    </div>
  )
}
