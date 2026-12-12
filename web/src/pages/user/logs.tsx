// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { Fragment, useMemo, useState } from 'react'
import { ArrowDown, ArrowUp, FileText, RotateCcw } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { DateRangePicker } from '@/components/date-range-picker'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ERROR_TYPES, FORMAT_LABELS, ErrorTypeBadge, CommitStateBadge, PayerOrgBadge, isStreamBroken, fmtDuration } from '@/components/log-display'
import { ScrollArea } from '@/components/ui/scroll-area'
import { LogPagination } from '@/components/log-pagination'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { useCursorLogs } from '@/components/use-cursor-logs'
import { defaultLogRange, fmtTokens, formatCost, formatDateTime, toRFC3339 } from '@/components/fmt'
import { cacheWriteDisplay, cacheWritePriceSegments } from '@/lib/cache-write-display'
import { userApi } from '@/lib/api/client'
import type { MyErrLogParams, MyUsageLogParams } from '@/lib/api/client'
import { useDebounced } from '@/lib/use-debounced'
import { cn } from '@/lib/utils'
import type { components } from '@/lib/api/schema'

// 用户面行类型（无 AccountID/TemplateID——用户级契约不含上游拓扑）。
type UsageLog = components['schemas']['UserUsageLog']
type ErrLog = components['schemas']['UserErrLog']

// 表头样式（与管理端 logs.tsx 一致）：uppercase 小字 + sticky（位于纵向滚动容器内）。
function Th({ className, ...props }: React.ComponentProps<typeof TableHead>) {
  return (
    <TableHead
      className={cn(
        'sticky top-0 z-10 !bg-white/20 text-xs uppercase tracking-wider text-muted-foreground backdrop-blur-[var(--glass-blur)] dark:!bg-white/6',
        className
      )}
      {...props}
    />
  )
}

// 延迟健康色（管理端同款）：<1s 绿 / <5s 黄 / <15s 橙 / 以上红——色点与数字同色。
function latencyColor(ms: number): { dot: string; text: string } {
  if (ms < 1000) return { dot: 'bg-emerald-500', text: 'text-emerald-500' }
  if (ms < 5000) return { dot: 'bg-amber-500', text: 'text-amber-500' }
  if (ms < 15000) return { dot: 'bg-orange-500', text: 'text-orange-500' }
  return { dot: 'bg-red-500', text: 'text-red-500' }
}

// 单价：毫分/M → USD/M（API 边界换算 1 USD = 100,000 毫分）。
const fmtPricePerM = (millis: number): string => {
  const usd = millis / 1e5
  if (usd >= 1) return `$${usd.toFixed(4)}/M`
  if (usd >= 0.001) return `$${usd.toFixed(4)}/M`
  return `$${usd.toPrecision(2)}/M`
}

// 按次/按张单价：毫分/单元 → USD/单元（≥0.01 四位小数，否则六位，去尾零；0 = 免费，显示 $0）。
const fmtPricePerUnit = (millis: number): string => {
  const usd = millis / 100_000
  if (usd === 0) return '$0'
  return `$${(usd >= 0.01 ? usd.toFixed(4) : usd.toFixed(6)).replace(/0+$/, '').replace(/\.$/, '')}`
}

// token 四件套全 0（openai-search 恒如此；上游未报 usage 的图片行亦然）时，
// 悬停窗只呈现按次/成本/档位——外层门必须一并认按次，否则 ⓘ 不存在，按次行即死代码。
const hasTokenUsage = (l: {
  InputTokens?: number
  OutputTokens?: number
  CacheReadTokens?: number
  CacheCreationTokens?: number
}): boolean => !!(l.InputTokens || l.OutputTokens || l.CacheReadTokens || l.CacheCreationTokens)

// base-ui Select 不接受空串值，用哨兵表示「全部」。
const ERROR_ALL = '__all__'
const FORMAT_ALL = '__all__'
const STREAM_ALL = '__all__'
const STREAM_ONLY = 'stream_failures'

interface LogFilters {
  key_id: string
  group_id: string
  model: string
  format: string
  error_type: string
  status_code: string
  stream_broken: string
  from: string
  to: string
}

const emptyFilters = (): LogFilters => ({
  key_id: '', group_id: '', model: '', format: '', error_type: '', status_code: '', stream_broken: '', ...defaultLogRange(),
})

export default function UserLogs() {
  const { t } = useTranslation()
  const [tab, setTab] = useState<'usage' | 'errors'>('usage')
  const [filters, setFilters] = useState<LogFilters>(emptyFilters)
  const [limit, setLimit] = useState(20)

  // 过滤条件 / 每页条数变化 → hook 参数键变化自动重置回第 1 页（游标链自持，调用方只传派生值）。
  const set = (patch: Partial<LogFilters>) => setFilters(f => ({ ...f, ...patch }))
  const changeLimit = (v: number) => setLimit(v)
  // 纯输入防抖字段（key_id/group_id/model/status_code 逐键输入）：输入即时反映在
  // 受控框，查询参数 300ms 合并后再触发（避免每键一次后端查询——与管理端同频）。
  const debouncedKey = useDebounced(filters.key_id, 300)
  const debouncedGroup = useDebounced(filters.group_id, 300)
  const debouncedModel = useDebounced(filters.model, 300)
  const debouncedStatus = useDebounced(filters.status_code, 300)
  // Tab 切换：各自独立游标链（hook 按参数变化重置）。error_type 的 usage 面与
  // 错误面**同值域**（P0-A 之后 usage_logs 承载所有可计费错误行）⇒ 切 tab 不需要
  // 再收窄/重置筛选（旧的 none/abort 子集收窄已随语义变更删除）。
  const switchTab = (v: string) => {
    setTab(v as 'usage' | 'errors')
  }

  // 参数对象随 filter/limit/tab 派生（游标由 hook 注入）。
  // 服务端强制 user_id=当前用户，客户端不传；status_code 仅错误面契约支持。
  // key_id/group_id/model/status_code 走防抖值（useDebounced——300ms 合并逐键输入）。
  const { usageParams, errParams } = useMemo(() => {
    const base: MyUsageLogParams = {
      key_id: debouncedKey ? Number(debouncedKey) : undefined,
      group_id: debouncedGroup ? Number(debouncedGroup) : undefined,
      model: debouncedModel || undefined,
      format: filters.format || undefined,
      error_type: filters.error_type || undefined,
      from: toRFC3339(filters.from) ?? '',
      to: toRFC3339(filters.to) ?? '',
      limit,
    }
    return {
      usageParams: base,
      errParams: {
        ...base,
        // Number('e')=NaN 会以 'NaN' 字符串发送 → 服务端 400；isFinite 过滤为 undefined。
        status_code: debouncedStatus && Number.isFinite(Number(debouncedStatus)) ? Number(debouncedStatus) : undefined,
      } satisfies MyErrLogParams,
    }
  }, [debouncedKey, debouncedGroup, debouncedModel, debouncedStatus, filters, limit])

  // 游标链分页：替代 useQuery + 自计页号；fetchPage 注入（hook 不感知 API 层）。
  const { page, rows, loadedPages, hasNext, isLoading, isFetching, isError, error, goNext, goPrev, goLatest, goToPage } = useCursorLogs<UsageLog | ErrLog>(
    [tab, usageParams, errParams],
    (cursor: number | null) =>
      tab === 'errors'
        ? userApi.getMyErrLogs({ ...errParams, cursor: cursor ?? undefined })
        : userApi.getMyUsageLogs({ ...usageParams, cursor: cursor ?? undefined }),
  )

  // 「流中断」筛选（客户端派生，spec §5.2）：commit_state ∈ 已交付失败 ∧
  // error_type ≠ none；commit_state = null（未知）不算流中断。
  const visibleRows = filters.stream_broken ? rows.filter(r => isStreamBroken(r as UsageLog | ErrLog)) : rows

  return (
    <div className="space-y-6">
      <div>
        <h1 className="text-2xl font-semibold tracking-tight">{t('user.logs.title')}</h1>
        <p className="text-sm text-muted-foreground">{t('user.logs.subtitle')}</p>
      </div>

      {/* Tab 切换：用量日志 / 错误日志（两表独立游标） */}
      <Tabs value={tab} onValueChange={v => v && switchTab(v)}>
        <TabsList>
          <TabsTrigger value="usage">{t('user.logs.tab.usage')}</TabsTrigger>
          <TabsTrigger value="errors">{t('user.logs.tab.errors')}</TabsTrigger>
        </TabsList>
      </Tabs>

      {/* 过滤栏：分组/模型/错误类型（+错误面状态码）+ 时间范围（参数与管理端同构，无 user_id/account_id——用户级契约删该两参数） */}
      <Card className="p-4">
        <div className="grid grid-cols-2 gap-3 md:grid-cols-4 xl:grid-cols-8">
          <div className="space-y-1.5">
            <Label htmlFor="user-log-key">{t('user.logs.filter.keyId')}</Label>
            <Input id="user-log-key" type="number" min={0} placeholder="1" value={filters.key_id} onChange={e => set({ key_id: e.target.value })} />
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="user-log-group">{t('user.logs.filter.groupId')}</Label>
            <Input id="user-log-group" type="number" min={0} placeholder="1" value={filters.group_id} onChange={e => set({ group_id: e.target.value })} />
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="user-log-model">{t('user.logs.filter.model')}</Label>
            <Input id="user-log-model" placeholder="gpt-4o" value={filters.model} onChange={e => set({ model: e.target.value })} />
          </div>
          <div className="space-y-1.5">
            <Label>{t('user.logs.filter.format')}</Label>
            <Select
              items={Object.fromEntries([[FORMAT_ALL, t('user.logs.filter.all')], ...Object.keys(FORMAT_LABELS).map(f => [f, FORMAT_LABELS[f]])])}
              value={filters.format || FORMAT_ALL}
              onValueChange={v => set({ format: v === FORMAT_ALL ? '' : v })}
            >
              <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value={FORMAT_ALL} label={t('user.logs.filter.all')}>{t('user.logs.filter.all')}</SelectItem>
                {Object.keys(FORMAT_LABELS).map(f => <SelectItem key={f} value={f} label={FORMAT_LABELS[f]}>{FORMAT_LABELS[f]}</SelectItem>)}
              </SelectContent>
            </Select>
          </div>
          <div className="space-y-1.5">
            <Label>{t('user.logs.filter.errorType')}</Label>
            <Select
              items={Object.fromEntries([[ERROR_ALL, t('user.logs.filter.all')], ...ERROR_TYPES.map(et => [et, t(`errorType.${et}`)])])}
              value={filters.error_type || ERROR_ALL}
              onValueChange={v => set({ error_type: v === ERROR_ALL ? '' : v })}
            >
              <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value={ERROR_ALL} label={t('user.logs.filter.all')}>{t('user.logs.filter.all')}</SelectItem>
                {ERROR_TYPES.map(et => <SelectItem key={et} value={et} label={t(`errorType.${et}`)}>{t(`errorType.${et}`)}</SelectItem>)}
              </SelectContent>
            </Select>
          </div>
          {tab === 'errors' && (
            <div className="space-y-1.5">
              <Label htmlFor="user-log-status">{t('user.logs.filter.statusCode')}</Label>
              <Input id="user-log-status" type="number" min={0} placeholder="429" value={filters.status_code} onChange={e => set({ status_code: e.target.value })} />
            </div>
          )}
          <div className="space-y-1.5">
            <Label>{t('user.logs.filter.streamBroken')}</Label>
            <Select
              items={{ [STREAM_ALL]: t('user.logs.filter.all'), [STREAM_ONLY]: t('user.logs.filter.streamBroken') }}
              value={filters.stream_broken || STREAM_ALL}
              onValueChange={v => set({ stream_broken: v === STREAM_ALL ? '' : String(v) })}
            >
              <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value={STREAM_ALL} label={t('user.logs.filter.all')}>{t('user.logs.filter.all')}</SelectItem>
                <SelectItem value={STREAM_ONLY} label={t('user.logs.filter.streamBroken')}>{t('user.logs.filter.streamBroken')}</SelectItem>
              </SelectContent>
            </Select>
          </div>
          <div className="space-y-1.5">
            <Label>{t('dateRange.label')}</Label>
            <DateRangePicker value={{ from: filters.from, to: filters.to }} onChange={v => set(v)} />
          </div>
          <div className="flex items-end">
            <Button variant="outline" className="w-full" onClick={() => setFilters(emptyFilters())}>
              <RotateCcw /> {t('user.logs.filter.reset')}
            </Button>
          </div>
        </div>
      </Card>

      {isError ? (
        <p className="text-sm text-destructive">{t('common.loadFailed', { message: (error as Error).message })}</p>
      ) : isLoading ? (
        <Card>
          <div className="space-y-2 p-4">
            {Array.from({ length: 4 }).map((_, i) => <Skeleton key={i} className="h-10" />)}
          </div>
        </Card>
      ) : visibleRows.length === 0 ? (
        <Card className="flex flex-col items-center gap-2 py-12 text-muted-foreground">
          <FileText className="size-10" />
          <p className="font-medium">{t('user.logs.emptyTitle')}</p>
          <p className="text-sm">{t('user.logs.emptyDesc')}</p>
        </Card>
      ) : (
        <>
        <Card className="bg-transparent border-0 shadow-none backdrop-blur-none p-0 gap-0">
          {/* 玻璃与滚动分离：Card 透明化，玻璃与圆角由包裹表格的 ScrollArea 承载（单层边框）；
              横竖滚动均由 ScrollArea 自绘滚动条承接，Table 去自身玻璃与横向滚动依赖，
              避免 Card overflow-hidden 与 Table 横向滚动嵌套导致的裁切/贴边 */}
          <ScrollArea className="max-h-[calc(100vh-16rem)] rounded-[14px] border border-[rgba(19,45,83,0.26)] bg-[color:var(--glass-card-light)] shadow-[inset_0_1px_0_rgba(255,255,255,0.5),0_10px_36px_rgba(19,45,83,0.16)] backdrop-blur-[var(--glass-blur)] dark:border-[rgba(148,180,220,0.32)] dark:bg-[color:var(--glass-card-dark)] dark:shadow-[inset_0_1px_0_rgba(255,255,255,0.07),0_10px_36px_rgba(2,6,14,0.5)]" showHorizontal>
          <Table containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
            <TableHeader className="!bg-transparent">
              {/* 列顺序与管理端 logs.tsx 对齐：Key→model→format→statusCode(errors)→errorType→
                  errorMessage(errors)→Token(usage)→费用(usage)→耗时→计费档(errors) */}
              <TableRow>
                <Th>{t('user.logs.table.createdAt')}</Th>
                <Th className="text-right">{t('logs.table.key')}</Th>
                <Th>{t('user.logs.table.model')}</Th>
                <Th>{t('user.logs.table.format')}</Th>
                {tab === 'errors' && <Th className="text-right">{t('user.logs.table.statusCode')}</Th>}
                <Th>{t('user.logs.table.errorType')}</Th>
                <Th>{t('user.logs.table.commitState')}</Th>
                {tab === 'errors' && <Th>{t('user.logs.table.errorMessage')}</Th>}
                {tab === 'usage' && <Th className="text-right">{t('user.logs.table.tokens')}</Th>}
                {tab === 'usage' && <Th className="text-right">{t('user.logs.table.cost')}</Th>}
                <Th className="text-right">{t('user.logs.table.latency')}</Th>
                {tab === 'errors' && <Th>{t('user.logs.table.billingTier')}</Th>}
                <Th>{t('logs.table.ip')}</Th>
              </TableRow>
            </TableHeader>
            <TableBody className="[&_td]:py-3">
              {tab === 'usage'
                ? (visibleRows as UsageLog[]).map(l => {
                  // 缓存写展示口径（合计/子集/价区分支）唯一在 lib/cache-write-display——两页共用同一形状
                  const cacheWrite = cacheWriteDisplay(l.CacheCreationTokens, l.CacheCreation1hTokens)
                  const cacheWritePrices = cacheWritePriceSegments(cacheWrite, l.PriceCacheCreationMillis, l.PriceCacheCreation1hMillis)
                  return (
                <TableRow key={l.ID}>
                  <TableCell className="text-xs text-muted-foreground whitespace-nowrap">{formatDateTime(l.CreatedAt)}</TableCell>
                  {/* 鉴权归属 Key（管理端同款）：#KeyID；0 = 无鉴权 */}
                  <TableCell className="text-right tabular-nums">{l.KeyID ? `#${l.KeyID}` : '—'}</TableCell>
                  {/* 模型链式（管理端同款）：请求模型加粗 + 映射模型缩进灰（有值才显示 ↳） */}
                  <TableCell>
                    <div className="space-y-0.5 text-xs">
                      <div className="max-w-40 truncate font-medium" title={l.Model}>{l.Model ?? '—'}</div>
                      {l.MappedModel && (
                        <div className="max-w-40 truncate pl-3 text-muted-foreground" title={l.MappedModel}>↳{l.MappedModel}</div>
                      )}
                    </div>
                  </TableCell>
                  <TableCell>
                    <span className="inline-flex items-center gap-1.5">
                      {l.Format ? <Badge variant="outline">{FORMAT_LABELS[l.Format]}</Badge> : <span className="text-xs text-muted-foreground">—</span>}
                      {/* P5 组织付款徽标：只显示「组织」，不透出 org id（后端只给布尔） */}
                      <PayerOrgBadge isOrg={l.payer_is_org} />
                    </span>
                  </TableCell>
                  <TableCell><ErrorTypeBadge type={l.ErrorType} /></TableCell>
                  <TableCell><CommitStateBadge state={l.commit_state} /></TableCell>
                  {/* token 合并列（管理端同款）：↓输入 ↑输出 + cache 第二行 + ⓘ 悬停大卡 */}
                  <TableCell className="text-right font-medium tabular-nums">
                    {hasTokenUsage(l) || ((l.CallCount ?? 0) > 0 && l.PricePerCallMillis != null) ? (
                      <span className="inline-flex items-center justify-end gap-1.5">
                        {hasTokenUsage(l) && (
                        <span className="space-y-0.5 text-xs text-right">
                          <span className="inline-flex items-center gap-2 text-muted-foreground">
                            <span className="inline-flex items-center gap-0.5">
                              <ArrowDown className="size-3" />{fmtTokens(l.InputTokens ?? 0)}
                            </span>
                            <span className="inline-flex items-center gap-0.5">
                              <ArrowUp className="size-3" />{fmtTokens(l.OutputTokens ?? 0)}
                            </span>
                          </span>
                          {l.CacheReadTokens || l.CacheCreationTokens ? (
                            <div className="text-right">
                              {l.CacheReadTokens ? <span className="text-blue-500/70">{t('logs.tokens.read')} {fmtTokens(l.CacheReadTokens)}</span> : null}
                              {l.CacheReadTokens && l.CacheCreationTokens ? <span className="mx-1 text-muted-foreground/40">·</span> : null}
                              {l.CacheCreationTokens ? <span className="text-amber-500/70">{t('logs.tokens.write')} {fmtTokens(l.CacheCreationTokens)}</span> : null}
                            </div>
                          ) : null}
                        </span>
                        )}
                        <Tooltip>
                          <TooltipTrigger delay={0} render={<span className="inline-flex -m-1 size-4 shrink-0 cursor-help items-center justify-center rounded-full bg-muted p-1 text-muted-foreground text-[10px] leading-none" />}>
                            i
                          </TooltipTrigger>
                          <TooltipContent className="max-w-xs border bg-popover p-0 text-popover-foreground shadow-lg">
                            <div className="space-y-1.5 p-3 text-xs">
                              {hasTokenUsage(l) && (<>
                              <div className="flex items-center justify-between gap-6">
                                <span className="text-muted-foreground">{t('logs.tokens.input')}</span>
                                <span className="flex items-baseline gap-2">
                                  <span className="font-medium tabular-nums">{(l.InputTokens ?? 0).toLocaleString()}</span>
                                  {l.PriceInputMillis != null && <span className="text-[11px] tabular-nums text-muted-foreground">{fmtPricePerM(l.PriceInputMillis)}</span>}
                                </span>
                              </div>
                              <div className="flex items-center justify-between gap-6">
                                <span className="text-muted-foreground">{t('logs.tokens.output')}</span>
                                <span className="flex items-baseline gap-2">
                                  <span className="font-medium tabular-nums">{(l.OutputTokens ?? 0).toLocaleString()}</span>
                                  {l.PriceOutputMillis != null && <span className="text-[11px] tabular-nums text-muted-foreground">{fmtPricePerM(l.PriceOutputMillis)}</span>}
                                </span>
                              </div>
                              {l.CacheReadTokens ? (
                                <div className="flex items-center justify-between gap-6">
                                  <span className="text-muted-foreground">{t('logs.tokens.cacheRead')}</span>
                                  <span className="flex items-baseline gap-2">
                                    <span className="font-medium tabular-nums">{l.CacheReadTokens.toLocaleString()}</span>
                                    {l.PriceCacheReadMillis != null && <span className="text-[11px] tabular-nums text-muted-foreground">{fmtPricePerM(l.PriceCacheReadMillis)}</span>}
                                  </span>
                                </div>
                              ) : null}
                              {/* 缓存写：合计与其中 1h 是「整体 vs 子集」，单行分组展示，删掉旧的独立
                                  「缓存写 1h」行（两行同数字并列会被读成两笔计费）。子集/价区判定唯一在
                                  lib/cache-write-display——admin/user 两页只保留同形 JSX。 */}
                              {cacheWrite ? (
                                <>
                                  <div className="flex items-center justify-between gap-6">
                                    <span className="text-muted-foreground">{t('logs.tokens.cacheWrite')}</span>
                                    {/* flex-wrap：拆分行比纯 5m 宽（tooltip 上限 max-w-xs），挤出时按片段换行而不是溢出卡片 */}
                                    <span className="flex flex-wrap items-baseline justify-end gap-2">
                                      <span className="font-medium tabular-nums">{cacheWrite.total.toLocaleString()}</span>
                                      {cacheWrite.hasOneHour && (
                                        <span className="text-[11px] tabular-nums text-muted-foreground">
                                          {t('logs.tokens.cacheWriteBreakdown', { fiveMin: cacheWrite.fiveMin.toLocaleString(), oneHour: cacheWrite.oneHour.toLocaleString() })}
                                        </span>
                                      )}
                                      {cacheWritePrices.map((seg, i) => (
                                        <Fragment key={seg.kind}>
                                          {i > 0 && <span className="text-muted-foreground/40">·</span>}
                                          <span className="text-[11px] tabular-nums text-muted-foreground">
                                            {seg.kind === 'bare'
                                              ? fmtPricePerM(seg.millis)
                                              : seg.kind === 'avg'
                                                ? t('logs.tokens.cacheWriteAvg', { price: fmtPricePerM(seg.millis) })
                                                : seg.kind === 'fallback'
                                                  ? t('logs.tokens.cacheWriteOneHourFallback')
                                                  : t('logs.tokens.cacheWriteOneHourUnit', { price: fmtPricePerM(seg.millis) })}
                                          </span>
                                        </Fragment>
                                      ))}
                                    </span>
                                  </div>
                                  {/* 子集不重复计费 + 均价只是审计快照：整行小号灰字（非 justify 行） */}
                                  {cacheWrite.hasOneHour && (
                                    <div className="text-[11px] leading-snug text-muted-foreground">{t('logs.tokens.cacheWriteHint')}</div>
                                  )}
                                </>
                              ) : null}
                              </>)}
                              {l.CallCount != null && l.CallCount > 0 && l.PricePerCallMillis != null && (
                                <div className="flex items-center justify-between gap-6">
                                  <span className="text-muted-foreground">{t('logs.tokens.calls')}</span>
                                  <span className="font-medium tabular-nums">
                                    {l.CallCount.toLocaleString()} × {fmtPricePerUnit(l.PricePerCallMillis)}/{t(l.Format === 'openai-search' ? 'logs.tokens.unitCall' : 'logs.tokens.unitImage')}
                                  </span>
                                </div>
                              )}
                              {hasTokenUsage(l) && (
                              <div className="flex items-center justify-between gap-6 border-t pt-1.5">
                                <span className="text-muted-foreground">{t('logs.tokens.total')}</span>
                                <span className="font-semibold tabular-nums">
                                  {((l.InputTokens ?? 0) + (l.OutputTokens ?? 0) + (l.CacheReadTokens ?? 0) + (l.CacheCreationTokens ?? 0)).toLocaleString()}
                                </span>
                              </div>
                              )}
                              {/* A 原始成本（乘倍率前，毫分 → USD）；RawCost 0 = 未计费路径不显示 */}
                              {l.RawCost != null && l.RawCost > 0 && (
                                <div className="flex items-center justify-between gap-6 border-t pt-1.5">
                                  <span className="text-muted-foreground">{t('logs.tokens.rawCost')}</span>
                                  <span className="font-medium tabular-nums">{formatCost(l.RawCost)}</span>
                                </div>
                              )}
                              <div className="flex items-center justify-between gap-6 border-t pt-1.5">
                                <span className="text-muted-foreground">{t('logs.table.billingTier')}</span>
                                {l.BillingTier ? (
                                  <Badge variant="outline">{l.BillingTier}</Badge>
                                ) : (
                                  <span className="text-muted-foreground">—</span>
                                )}
                              </div>
                              {(l.AboveHit || l.Overdraft) && (
                                <div className="flex items-center justify-end gap-1">
                                  {l.AboveHit && <Badge className="bg-sky-500/10 text-sky-600 dark:bg-sky-400/10 dark:text-sky-400">{t('logs.table.aboveHit')}</Badge>}
                                  {l.Overdraft && <Badge className="bg-rose-500/10 text-rose-600 dark:bg-rose-400/10 dark:text-rose-400">{t('logs.table.overdraft')}</Badge>}
                                </div>
                              )}
                            </div>
                          </TooltipContent>
                        </Tooltip>
                      </span>
                    ) : (
                      <span className="text-xs text-muted-foreground">—</span>
                    )}
                  </TableCell>
                  {/* 计费列：Cost 毫分 → USD（0/空显示 —） */}
                  <TableCell className="text-right tabular-nums">{formatCost(l.Cost)}</TableCell>
                  {/* 耗时列（管理端同款）：上行 TTFT（色点按 ttft 着色 + ≥1000ms 用 s）+ 下行总耗时；ttft 无值只显示总耗时 */}
                  <TableCell className="text-right tabular-nums">
                    {l.TTFTMS != null ? (
                      <div className="space-y-0.5 text-right text-xs">
                        <div className="inline-flex items-center justify-end gap-1.5">
                          <span className={cn('size-2 rounded-full', latencyColor(l.TTFTMS).dot)} />
                          <span className="text-muted-foreground">{t('logs.latency.ttft')} {fmtDuration(l.TTFTMS)}</span>
                        </div>
                        <div className="text-muted-foreground/60">{t('logs.latency.total')} {l.LatencyMS != null ? fmtDuration(l.LatencyMS) : '—'}</div>
                      </div>
                    ) : l.LatencyMS != null ? (
                      <span className="text-muted-foreground">{fmtDuration(l.LatencyMS)}</span>
                    ) : (
                      <span className="text-xs text-muted-foreground">—</span>
                    )}
                  </TableCell>
                  {/* 客户端 IP（CF-Connecting-IP 优先；无则 RemoteAddr）；IPv6 超长 truncate */}
                  <TableCell className="max-w-36">
                    <span className="block truncate font-mono text-xs text-muted-foreground" title={l.ClientIP}>{l.ClientIP ?? '—'}</span>
                  </TableCell>
                </TableRow>
                )
                })
                : (visibleRows as ErrLog[]).map(l => (
                <TableRow key={l.ID}>
                  <TableCell className="text-xs text-muted-foreground whitespace-nowrap">{formatDateTime(l.CreatedAt)}</TableCell>
                  {/* 鉴权归属 Key（管理端同款）：#KeyID；0 = 无鉴权 */}
                  <TableCell className="text-right tabular-nums">{l.KeyID ? `#${l.KeyID}` : '—'}</TableCell>
                  {/* 错误面模型无映射链（ErrLog 无 MappedModel）：单行 truncate + title 悬停 */}
                  <TableCell>
                    <div className="max-w-40 truncate text-xs font-medium" title={l.Model}>{l.Model ?? '—'}</div>
                  </TableCell>
                  <TableCell>
                    {l.Format ? <Badge variant="outline">{FORMAT_LABELS[l.Format] ?? l.Format}</Badge> : <span className="text-xs text-muted-foreground">—</span>}
                  </TableCell>
                  {/* 状态码：0 = 连接级错误（无 HTTP 码）显示 — */}
                  <TableCell className="text-right tabular-nums">
                    {l.StatusCode ? <Badge variant="outline">{l.StatusCode}</Badge> : <span className="text-xs text-muted-foreground">—</span>}
                  </TableCell>
                  <TableCell><ErrorTypeBadge type={l.ErrorType} /></TableCell>
                  <TableCell><CommitStateBadge state={l.commit_state} /></TableCell>
                  {/* 错误信息：max-w truncate + title 悬停全文（域内已截断 500 字符） */}
                  <TableCell className="max-w-72">
                    {l.ErrorMessage ? (
                      <span className="block truncate text-xs text-muted-foreground" title={l.ErrorMessage}>{l.ErrorMessage}</span>
                    ) : (
                      <span className="text-xs text-muted-foreground">—</span>
                    )}
                  </TableCell>
                  {/* 延迟：错误面无 TTFT，仅总耗时（管理端同款：健康色点 + fmtDuration ≥1000ms 用 s） */}
                  <TableCell className="text-right tabular-nums">
                    {l.LatencyMS != null ? (
                      <span className="inline-flex items-center justify-end gap-1.5">
                        <span className={cn('size-2 rounded-full', latencyColor(l.LatencyMS).dot)} />
                        <span className="text-xs text-muted-foreground">{fmtDuration(l.LatencyMS)}</span>
                      </span>
                    ) : (
                      <span className="text-xs text-muted-foreground">—</span>
                    )}
                  </TableCell>
                  {/* 计费档：service_tier 归一化值；null = 未计费路径 */}
                  <TableCell>
                    {l.BillingTier ? <Badge variant="outline">{l.BillingTier}</Badge> : <span className="text-xs text-muted-foreground">—</span>}
                  </TableCell>
                  {/* 客户端 IP（CF-Connecting-IP 优先；无则 RemoteAddr）；IPv6 超长 truncate */}
                  <TableCell className="max-w-36">
                    <span className="block truncate font-mono text-xs text-muted-foreground" title={l.ClientIP}>{l.ClientIP ?? '—'}</span>
                  </TableCell>
                </TableRow>
                ))}
            </TableBody>
          </Table>
          </ScrollArea>
        </Card>
        {/* 分页底栏：游标链（无 total/offset）——条数 Select + 页码按钮组 + 跳转 + 翻页/回最新；
            isFetching（翻页/补链中）禁用全部控件，防连点重复请求 */}
        <LogPagination
          ns="user.logs.pagination"
          page={page}
          loadedPages={loadedPages}
          hasNext={hasNext}
          isFetching={isFetching}
          limit={limit}
          onChangeLimit={changeLimit}
          onGoToPage={goToPage}
          onGoPrev={goPrev}
          onGoNext={goNext}
          onGoLatest={goLatest}
        />
        </>
      )}
    </div>
  )
}

