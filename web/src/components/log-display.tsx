// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { useTranslation } from 'react-i18next'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { AbortFilterUnavailable, ApiError, type ErrLogParams } from '@/lib/api/client'
import { toast } from '@/components/ui/toast'
import { fmtHitRate, fmtTps } from '@/components/fmt'
import { copyText } from '@/components/key-box'
import { latencyMetrics, type RowFields } from '@/lib/log-metrics'
import { cn } from '@/lib/utils'
import type { components } from '@/lib/api/schema'

type ErrorType = components['schemas']['ErrorType']
type RequestFormat = components['schemas']['RequestFormat']

// 后端 error_type 的**运行时**值域。openapi 的 ErrorType enum 尚未收录 timeout
// （§9 非目标：不把 error_type 扩成新 enum），故这里按真值放宽一格——否则筛选
// 下拉与徽章对 timeout 行失效（文案取自 locales 的 errorType.timeout）。
export type ErrorTypeKey = ErrorType | 'timeout'

const ERROR_TYPES: readonly ErrorTypeKey[] = ['none', '429', '4xx', '5xx', 'network', 'timeout', 'auth', 'no_account', 'abort', 'billing']
const VIEW_TYPES = {
  usage: ERROR_TYPES,
  errors: ERROR_TYPES.filter(type => type !== 'none' && type !== 'abort'),
  aborts: ['abort'],
  all: ERROR_TYPES.filter(type => type !== 'none'),
} satisfies Record<string, readonly ErrorTypeKey[]>

export type LogView = {
  kind: keyof typeof VIEW_TYPES
  types: readonly ErrorTypeKey[]
  params: Pick<ErrLogParams, 'exclude_aborts' | 'error_type'>
}

// 一次生成下拉值域和有效查询；usage 有自己的精筛，不能继承异常视图的条件。
export function logView(kind: LogView['kind'] = 'errors', type?: string): LogView {
  const types = VIEW_TYPES[kind]
  const error_type = kind === 'aborts' ? 'abort' : types.find(v => v === type)
  const params: LogView['params'] = {}
  if (kind === 'errors') params.exclude_aborts = true
  if (error_type) params.error_type = error_type
  return { kind, types, params }
}

type ViewProps = { view: LogView; onChange: (view: LogView) => void }

export function LogViews({ view, onChange }: ViewProps) {
  const { t } = useTranslation()
  if (view.kind === 'usage') return null
  // 中止视图的固定类别不是主动选择的精筛，离开时解除。
  const type = view.kind === 'aborts' ? undefined : view.params.error_type
  return (
    <div role="group" aria-label={t('logs.tab.errors')} className="flex flex-wrap gap-1.5">
      {(['errors', 'aborts', 'all'] as const).map(kind => (
        <Button key={kind} type="button" size="sm" variant={kind === view.kind ? 'default' : 'outline'}
          aria-pressed={kind === view.kind} onClick={() => onChange(logView(kind, type))}>
          {t(`logs.view.${kind}`)}
        </Button>
      ))}
    </div>
  )
}

export function LogTypeSelect({ view, onChange }: ViewProps) {
  const { t } = useTranslation()
  const all = '__all__'
  const items = Object.fromEntries([[all, t('logs.filter.all')], ...view.types.map(type => [type, t(`errorType.${type}`)])])
  return (
    <div className="space-y-1.5">
      <Label htmlFor="log-type">{t('logs.filter.errorType')}</Label>
      <Select items={items} value={view.params.error_type ?? all} disabled={view.kind === 'aborts'}
        onValueChange={v => onChange(logView(view.kind, v))}>
        <SelectTrigger id="log-type" className="w-full"><SelectValue /></SelectTrigger>
        <SelectContent>
          <SelectItem value={all} label={items[all]}>{items[all]}</SelectItem>
          {view.types.map(type => <SelectItem key={type} value={type} label={items[type]}>{items[type]}</SelectItem>)}
        </SelectContent>
      </Select>
    </div>
  )
}

// 只认窗口拒绝码；不能让未校验的 reason 进入翻译键。
const WINDOW_REJECTIONS: readonly string[] = ['raw_horizon', 'cube_horizon', 'window_too_long', 'window_invalid', 'window_ambiguous']

export function LogLoadError({ error, view, onChange }: ViewProps & { error: unknown }) {
  const { t } = useTranslation()
  const rejected = error instanceof ApiError && (error.status === 400 || error.status === 422)
  if (rejected && error.reason && WINDOW_REJECTIONS.includes(error.reason)) {
    const days = error.retentionDays
    const horizon = error.reason === 'raw_horizon' || error.reason === 'cube_horizon'
    return (
      <p role="alert" className="text-sm text-destructive">
        {t(`stats.window.reason.${error.reason}`)}
        {horizon && typeof days === 'number' && Number.isSafeInteger(days) && days > 0 && ` (${t('orgUsage.daysOption', { days })})`}
      </p>
    )
  }
  // 旧节点也可能直接拒绝参数；仅凭状态码不据此断言版本。
  const unavailable = error instanceof AbortFilterUnavailable
  if (view.params.exclude_aborts && (unavailable || rejected)) {
    return (
      <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
        {t(unavailable ? 'logs.view.unsupported' : 'logs.view.rejected')}
        <Button type="button" size="sm" variant="outline" onClick={() => onChange(logView('all'))}>
          {t('logs.view.showAll')}
        </Button>
      </div>
    )
  }
  return <p role="alert" className="text-sm text-destructive">{t('common.loadFailed', { message: (error as Error).message })}</p>
}

const ERROR_META: Record<ErrorTypeKey, string> = {
  none: 'bg-emerald-500/10 text-emerald-600 dark:bg-emerald-400/10 dark:text-emerald-400',
  '4xx': 'bg-yellow-500/10 text-yellow-600 dark:bg-yellow-400/10 dark:text-yellow-400',
  '5xx': 'bg-red-500/10 text-red-600 dark:bg-red-400/10 dark:text-red-400',
  network: 'bg-red-500/10 text-red-600 dark:bg-red-400/10 dark:text-red-400',
  timeout: 'bg-amber-500/10 text-amber-600 dark:bg-amber-400/10 dark:text-amber-400',
  abort: 'border-border bg-muted text-foreground',
  '429': 'bg-orange-500/10 text-orange-600 dark:bg-orange-400/10 dark:text-orange-400',
  auth: 'bg-muted text-muted-foreground',
  no_account: 'bg-muted text-muted-foreground',
  billing: 'bg-violet-500/10 text-violet-600 dark:bg-violet-400/10 dark:text-violet-400',
}

export function ErrorTypeBadge({ type }: { type?: ErrorTypeKey }) {
  const { t } = useTranslation()
  if (!type) return <span className="text-xs text-muted-foreground">—</span>
  return <Badge className={ERROR_META[type]}>{t(`errorType.${type}`)}</Badge>
}

// 交付状态（commit_state，spec-stream-failure-truth §5.2）。值域由后端固定；
// null = 未知（历史行/未经该路径）——必须显示为 —，不得落成任何具体状态。
export const COMMIT_STATES = ['not_sent', 'sent_ambiguous', 'upstream_responded', 'response_started'] as const
export type CommitStateValue = (typeof COMMIT_STATES)[number]
const isCommitState = (s: string): s is CommitStateValue => (COMMIT_STATES as readonly string[]).includes(s)

const COMMIT_META: Record<string, string> = {
  not_sent: 'bg-muted text-muted-foreground',
  upstream_responded: 'bg-muted text-muted-foreground',
  sent_ambiguous: 'bg-amber-500/10 text-amber-600 dark:bg-amber-400/10 dark:text-amber-400',
  response_started: 'bg-sky-500/10 text-sky-600 dark:bg-sky-400/10 dark:text-sky-400',
}

export function CommitStateBadge({ state }: { state?: string | null }) {
  const { t } = useTranslation()
  if (!state) return <span className="text-xs text-muted-foreground">—</span>
  const label = isCommitState(state) ? t(`commitState.${state}`) : state
  return <Badge className={COMMIT_META[state] ?? 'bg-muted text-muted-foreground'}>{label}</Badge>
}

// 仅本页的辅助过滤：非成功且有业务交付标记，不据此推断中止或原因。
export const STREAM_BROKEN_COMMIT_STATES: readonly string[] = ['sent_ambiguous', 'response_started']

export const isStreamBroken = (l: { commit_state?: string | null; ErrorType?: ErrorType }): boolean =>
  l.ErrorType !== 'none' && !!l.commit_state && STREAM_BROKEN_COMMIT_STATES.includes(l.commit_state)

export const FORMAT_LABELS: Readonly<Record<string, string>> = {
  'openai-chat': 'OpenAI Chat',
  'openai-responses': 'OpenAI Responses',
  'openai-responses-ws': 'OpenAI Responses (WS)',
  'openai-images': 'OpenAI Images',
  'openai-search': 'OpenAI Search',
  anthropic: 'Anthropic',
  gemini: 'Gemini',
} satisfies Record<RequestFormat, string>

export const fmtDuration = (ms: number): string => (ms >= 1000 ? `${(ms / 1000).toFixed(1)}s` : `${ms}ms`)

// LatencyMetricsLine 是「用量明细」耗时格第二行的**渲染单点**（spec
// logs-latency-tps-cache-hit §5）：判据在 `lib/log-metrics.ts`、格式化在
// `components/fmt.ts`，段序/分隔符/i18n 标签只在这里。两个日志页只写
// `<LatencyMetricsLine row={l} />`，页面零内联公式（源码形状由
// `lib/log-metrics.test.ts` 的 tripwire 钉住）。
//
// 只用在**用量 Tab** 的耗时格：错误 Tab 的行类型没有 token 字段，两个指标都不可派生，
// 放那儿组件恒渲染 null——交付物归零而 tsc/vite/测试全绿，正是形状门禁的右界要拦的错法。
//
// TPS → 命中率，` · ` 分隔；命中率段带 i18n 标签（zh `命中率 45.6%` / en `Hit rate 45.6%`），
// TPS 段只有单位无标签。两段都为 null ⇒ 返回 null（不产生空行、不占位）；一段为 null 只
// 跳过该段（非流式行照常有命中率）。容器 `tabular-nums` 承自所在单元格，不新增颜色、
// 不参与 `latencyColor` 健康色（色点仍只反映 TTFT/总耗时）。
export function LatencyMetricsLine({ row }: { row: RowFields }) {
  const { t } = useTranslation()
  const { tps, hitRate } = latencyMetrics(row)
  if (tps == null && hitRate == null) return null
  const parts: string[] = []
  if (tps != null) parts.push(fmtTps(tps))
  if (hitRate != null) parts.push(`${t('logs.latency.hit')} ${fmtHitRate(hitRate)}`)
  return <div className="mt-0.5 text-[11px] text-muted-foreground/60">{parts.join(' · ')}</div>
}

const LOG_CELL_BUTTON_CLASS = 'block max-w-full truncate rounded-sm text-xs text-muted-foreground underline-offset-2 hover:text-foreground hover:underline focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none'

export function CopyLogValue({ value, className }: { value?: string | null; className?: string }) {
  const { t } = useTranslation()
  if (!value) return <span className="text-xs text-muted-foreground">—</span>
  return (
    <button
      type="button"
      onClick={async () => {
        const copied = await copyText(value)
        toast.add(copied
          ? { title: t('keybox.copied'), type: 'success' }
          : { title: t('keybox.copyFailed'), type: 'error' })
      }}
      title={value}
      aria-label={`${t('keybox.copy')} ${value}`}
      className={cn(LOG_CELL_BUTTON_CLASS, 'text-left', className)}
    >
      {value}
    </button>
  )
}

// 分面白名单：未知值既不回显也不参与拼接翻译键；个人面不解释管理端专属信号。
const COMMON_SIGNALS = { request_canceled: true, request_deadline: true, downstream_io_error: true }
const STREAM_SIGNALS = {
  admin: {
    ...COMMON_SIGNALS, write_budget_claimed: true, sdk_read_canceled: true,
    source_read_canceled: true, gateway_budget_expired: true,
  } satisfies Record<components['schemas']['ErrLogStream']['signals'][number], boolean>,
  user: {
    ...COMMON_SIGNALS, write_interrupted: true, read_canceled: true, time_budget_expired: true,
  } satisfies Record<components['schemas']['UserErrLogStream']['signals'][number], boolean>,
}

type DetailProps =
  | { audience: 'admin'; row: components['schemas']['ErrLog'] }
  | { audience: 'user'; row: components['schemas']['UserErrLog'] }

export function LogDetails({ audience, row }: DetailProps) {
  const { t, i18n } = useTranslation()
  const { stream } = row
  const aborted = row.ErrorType === 'abort'
  if (!aborted && !stream) return <CopyLogValue value={row.ErrorMessage} />

  const signals = (Array.isArray(stream?.signals) ? stream.signals : [])
    .filter(s => typeof s === 'string' && Object.hasOwn(STREAM_SIGNALS[audience], s))
    .map(s => t(`logs.signals.${s}`)).join(' · ')
  const message = aborted
    ? signals || t('logs.stream.unconfirmed')
    : [row.ErrorMessage, signals].filter(Boolean).join('\n')
  const bytes = stream?.business_bytes
  const terminal = stream?.source_terminal_seen
  const written = typeof bytes === 'number' && Number.isSafeInteger(bytes) && bytes >= 0
    ? t('logs.stream.written', { bytes: bytes.toLocaleString(i18n.language) })
    : t('logs.stream.unmeasured')
  const state = typeof terminal !== 'boolean' ? t('logs.stream.unknown') : terminal ? t('logs.stream.seen') : t('logs.stream.unseen')
  // 可见文本、悬停、辅助名称和剪贴板共享同一串，不再从 ErrorMessage 单独取值。
  const value = [message, `${written} · ${state}`].filter(Boolean).join('\n')
  return <CopyLogValue value={value} className="w-[min(23rem,70vw)] whitespace-pre-line text-foreground tabular-nums [overflow-wrap:anywhere]" />
}

// REQUEST_ID_SHOWN_CHARS 请求 ID 的短展示长度（spec 2026-11-18 §4bis：日志页两个
// Tab 的 request_id 列都截断到约 12 字符 + title 全文）。request_id 可能带 "#rK"
// 轮次后缀，截断只影响展示——点击传出去的永远是完整值。
export const REQUEST_ID_SHOWN_CHARS = 12

// RequestIdCell 日志页的 request_id 单元格。**它是请求链的唯一入口**（ops 页不设
// 查询卡）：onOpen 缺省 = 纯文本（不可点），给了回调就是按钮。
export function RequestIdCell({ id, onOpen }: { id?: string; onOpen?: (requestID: string) => void }) {
  const { t } = useTranslation()
  if (!id) return <span className="text-xs text-muted-foreground">—</span>
  const short = id.length > REQUEST_ID_SHOWN_CHARS ? `${id.slice(0, REQUEST_ID_SHOWN_CHARS)}…` : id
  if (!onOpen) {
    return (
      <span className="block truncate font-mono text-xs text-muted-foreground" title={id}>{short}</span>
    )
  }
  return (
    <button
      type="button"
      onClick={() => onOpen(id)}
      title={id}
      aria-label={t('logs.chain.open')}
      className={cn(LOG_CELL_BUTTON_CLASS, 'font-mono')}
    >
      {short}
    </button>
  )
}

// PayerOrgBadge 组织付款徽标（P5，spec 2026-12-12 §9.3）：**只显示「组织」**。
//
// 数据只有布尔 `payer_is_org`（出生定态 payer_kind='org'）——后端**不投影 payer_id**
// （组织 id 属 owner 面隐私，日志面不泄露）。`isOrg` 假/缺省时不渲染（个人付款没有徽标，
// 与「有徽标 = 组织付款」互逆）。管理面与用户面日志页共用本组件。
export function PayerOrgBadge({ isOrg }: { isOrg?: boolean }) {
  const { t } = useTranslation()
  if (!isOrg) return null
  return (
    <Badge className="bg-violet-500/10 text-violet-600 dark:bg-violet-400/10 dark:text-violet-400">
      {t('logs.table.payerOrg')}
    </Badge>
  )
}
