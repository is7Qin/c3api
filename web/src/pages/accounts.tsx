// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useMutation, useQueries, useQuery, useQueryClient } from '@tanstack/react-query'
import { motion } from 'framer-motion'
import { Plus, Pencil, Trash2, Users, Ban, CircleCheck, Ellipsis, Filter, SlidersHorizontal, Upload, LogIn, RotateCcw } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { asPlainKey } from '@/lib/i18n'
import { useAccountSurface } from '@/lib/api/scope'
import { useFeatures } from '@/lib/use-features'
import { ApiError, ApiUnauthorized } from '@/lib/api/client'
import { parseMultiplier, validCacheDomain } from '@/lib/account-config'
import { GROUP_FILTER_ALL, groupFilterOptions, groupFilterValue } from '@/lib/account-group-filter'
import {
  PROXY_DIRECT_VALUE,
  PROXY_UNCHANGED_VALUE,
  buildBatchProxyFields,
  echoMayHideBinding,
  parseBatchProxyValue,
  parseProxySelectValue,
  proxySelectItems,
  proxySelectValue,
} from '@/lib/account-proxy'
import { isCooling } from '@/lib/account-health'
import { isSIWCCredentialType } from '@/lib/siwc-login'
import {
  assertCreate,
  defaults,
  draftToPatch,
  fromAccountView,
  mergeView,
  withField,
  withoutField,
  type AccountDraft,
  type AccountValues,
  type BatchDraft,
  type TplCtx,
} from '@/lib/account-draft'
import { BatchBar } from '@/components/batch-bar'
import { ListToolbar } from '@/components/list-toolbar'
import { Pagination } from '@/components/pagination'
import { SortableHeader, type SortOrder } from '@/components/sortable-header'
import { Badge } from '@/components/ui/badge'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Checkbox } from '@/components/ui/checkbox'
import { DateTimePicker } from '@/components/ui/date-picker'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { DropdownMenu, DropdownMenuCheckboxItem, DropdownMenuContent, DropdownMenuGroup, DropdownMenuItem, DropdownMenuLabel, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { toast } from '@/components/ui/toast'
import { browserTimeZone, fmtMultiplier, fmtTokens, formatPercent, formatDateTime, formatRemaining, formatUSD, toRFC3339, truncate } from '@/components/fmt'
import { StatsWindowNotice } from '@/components/stats-window-notice'
import { canFetchUpstreamModels } from '@/lib/template-extensions'
import { compositeMaxSpanSeconds } from '@/lib/stats-capabilities'
import {
  CONDITION_STATUS_LABEL_KEY,
  CONDITION_TYPE_LABEL_KEY,
  RELATIVE_AGE_LABEL_KEY,
  conditionStatusClass,
  labelEntries,
  relativeAge,
} from '@/lib/probe-rule-grid'
import { cn } from '@/lib/utils'
import type { components } from '@/lib/api/schema'
import { CodexImportDialog } from '@/components/codex-import/import-dialog'
import { CodexLoginDialog } from '@/components/codex-import/login-dialog'
import { deviceLoginProvider } from '@/lib/device-login'
import { SupplierPicker } from '@/components/supplier/supplier-picker'
import { AccountTestDialog } from '@/components/account-test-dialog'

type AccountView = components['schemas']['AccountView']
type AccountCreate = components['schemas']['AccountCreate']
type AccountConfigPatch = components['schemas']['AccountConfigPatch']
type AccountExt = components['schemas']['AccountExt']
type Group = components['schemas']['Group']

// 两种判据必须分开（spec codex-siwc-login §4.2）：
// - **端点/凭据形态**（isCodexCt）：codex-oauth / codex-pat / siwc 都是「凭据不在
//   account.upstream_key、BaseURL 由 SDK 拥有」的 Codex 平台面类型；
// - **account_ext 写面**（isCodexExtCt）：只有 oauth/pat 的 ext 行存凭据。SIWC 的凭据
//   只由登录流程产生，通用写面会带上 credential_type=siwc + 空 token ⇒ 后端 400，
//   因此扩展配置入口与链式 ext 写都必须按 isCodexExtCt 判，不能按 isCodexCt。
const isCodexExtCt = (ct?: string | null) => ct === 'codex-oauth' || ct === 'codex-pat'
const isCodexTemplate = (a: AccountView) => isCodexExtCt(a.Template?.CredentialType)

// —— 列设置（logs 同款模式）：可隐藏列 + localStorage 持久化；usage 列懒加载——
// 隐藏选择持久化（accounts-hidden-columns）；勾选/ID/操作恒显。
// 视口懒加载块大小 = 批量端点上限（accounts/usage ≤100/次）。
const USAGE_BLOCK_SIZE = 100
const ACCOUNTS_HIDDEN_STORAGE_KEY = 'accounts-hidden-columns'
const ACCOUNTS_HIDDENABLE_COLS = ['name', 'template', 'state', 'costMultiplier', 'cacheDomain', 'maxConcurrency', 'curConcurrency', 'errRate', 'errCount', 'lastError', 'usage'] as const

function loadHiddenCols(): Set<string> {
  try {
    const raw = localStorage.getItem(ACCOUNTS_HIDDEN_STORAGE_KEY)
    if (raw) return new Set(JSON.parse(raw) as string[])
  } catch { /* 损坏数据忽略 */ }
  return new Set()
}

function saveHiddenCols(cols: Set<string>) {
  localStorage.setItem(ACCOUNTS_HIDDEN_STORAGE_KEY, JSON.stringify([...cols]))
}

// —— 用量/额度概要列（0e77d2a accounts/usage 批量聚合）——
// A = 乘倍率前原始成本（raw_cost_usd）、U = 计费成本（cost_usd）——gateway 全账号有；
// codex 账号（upstream 非 null）追加消耗百分比条 + reset 剩余时间；upstream_error 按值
// 分档显示（四值口径：只有 `unsupported` 中性，其余三值破坏性——见 `UsageCell`）。
// 金额用 `formatUSD`（`components/fmt.ts` 唯一实现）：**9 位小数去尾零**
// （0.0042 → $0.0042、$6e-7 → $0.0000006、3.25 → $3.25）；0/null 显示 —
// （未计费 ≠ $0）。这里曾手写 `toFixed(2)/toFixed(4)` 本地实现——新单位
// （1e-9 USD）下它会把小额抹成 $0.0000，且第二条小数规则不该存在。
const pctColor = (p: number): string => (p < 60 ? 'bg-emerald-500' : p < 85 ? 'bg-amber-500' : 'bg-red-500')
// reset 剩余时长紧凑格式：≥1d → "Xd Xh"，≥1h → "Xh Xm"，否则 "Xm"。
const fmtReset = (ms: number): string => {
  const d = Math.floor(ms / 86_400_000)
  const h = Math.floor((ms % 86_400_000) / 3_600_000)
  const m = Math.floor((ms % 3_600_000) / 60_000)
  if (d > 0) return `${d}d ${h}h`
  if (h > 0) return `${h}h ${m}m`
  return `${m}m`
}

// —— 用量明细弹窗：预置时间范围（hours ≤72 → 分桶 hour 粒度，否则 day）——
const USAGE_RANGES = [
  { key: '24h', hours: 24 },
  { key: '7d', hours: 168 },
  { key: '30d', hours: 720 },
  { key: '90d', hours: 2160 },
] as const

// 与服务端 ceilHour 同一取整（毫秒精度下与进位式逐位相同）。尾窗上界要接预设的
// 生效上界，但尾窗下界是末桶起点，不能再发成 window=。
const ceilHourISO = (ms: number) => new Date(Math.ceil(ms / 3_600_000) * 3_600_000).toISOString()

// 分桶时间列按粒度截断：day → 仅日期（桶边界 08:00 的 UTC 时刻对"一天"无语义）；
// hour → 日期 + 整点（桶起点）。本地时区转换（与 formatDateTime 一致）。
const fmtBucketTime = (iso?: string, g: 'hour' | 'day' = 'day'): string => {
  if (!iso) return '—'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return '—'
  const pad = (n: number) => String(n).padStart(2, '0')
  const date = `${d.getFullYear()}/${pad(d.getMonth() + 1)}/${pad(d.getDate())}`
  return g === 'hour' ? `${date} ${pad(d.getHours())}:00` : date
}

// 汇总卡片（A 原始成本 / U 计费成本 / 请求数 / 总 tokens），口径与用量单元格一致。
function UsageSummary({ label, value }: { label: string; value: string }) {
  return (
    <div className="rounded-lg border bg-card p-3">
      <p className="text-xs text-muted-foreground">{label}</p>
      <p className="mt-1 text-lg font-semibold tabular-nums">{value}</p>
    </div>
  )
}

function UsageCell({ item }: { item?: components['schemas']['AccountUsageItem'] }) {
  const { t } = useTranslation()
  if (!item) return <span className="text-xs text-muted-foreground">—</span>
  const g = item.gateway
  const up = item.upstream
  const pct = up?.rate_limit?.used_percent
  const resetAt = up?.rate_limit?.reset_at
  // reset 剩余时长（列表 10s refetch 刷新，无需定时器）
  const leftMs = resetAt ? new Date(resetAt).getTime() - Date.now() : null
  return (
    <div className="space-y-1 text-xs">
      <div className="whitespace-nowrap tabular-nums text-muted-foreground">
        A <span className="font-medium text-foreground">{formatUSD(g?.raw_cost_usd)}</span>
        <span className="mx-1 text-muted-foreground/40">·</span>
        U <span className="font-medium text-foreground">{formatUSD(g?.cost_usd)}</span>
      </div>
      {up && pct != null && (
        <div className="flex items-center justify-center gap-1.5">
          <div className="h-1.5 w-20 overflow-hidden rounded-full bg-muted">
            <div className={cn('h-full rounded-full', pctColor(pct))} style={{ width: `${Math.min(100, Math.max(0, pct))}%` }} />
          </div>
          <span className="whitespace-nowrap tabular-nums text-muted-foreground">{pct}%</span>
          {resetAt && leftMs != null && leftMs > 0 && (
            <span className="whitespace-nowrap tabular-nums text-muted-foreground">{fmtReset(leftMs)}</span>
          )}
        </div>
      )}
      {resetAt && leftMs != null && leftMs <= 0 && <div className="whitespace-nowrap text-[11px] text-muted-foreground">{t('accounts.usage.resetSoon')}</div>}
      {item.upstream_error && (
        // 样式分档（四值口径，单点三元）：只有 unsupported（该账号**有凭据条目、但
        // 凭据类型没有上游额度面**——今天 siwc 平台面、bps 面）是中性色；其余三值
        // 都是需要运维动作的失败态，保持红色：`account_ineligible`（账号不满足订阅
        // 共享资格，上游 403、账号级终止，处置是换号/调计划，不是重新登录）、
        // auth_expired、upstream_unavailable。没有凭据条目的非 codex 账号（`api_key`
        // 等）恒为 null，根本不会渲染这一行。枚举值只进 i18n 键，不裸渲染。
        // 文案长（zh 61 / en 205 字符）：封顶 + 截断，不让这一行把 usage 列撑宽；title 挂子 div
        // 给全文——悬停该行时压掉 td 的「查看用量明细」提示（可接受：截断处必须能读
        // 全文），点击不含 handler，仍冒泡到 td 打开明细弹窗。
        <div
          className={cn('mx-auto max-w-40 truncate text-[11px]', item.upstream_error === 'unsupported' ? 'text-muted-foreground' : 'text-destructive')}
          title={t(`accounts.usage.err.${item.upstream_error}`)}
        >
          {t(`accounts.usage.err.${item.upstream_error}`)}
        </div>
      )}
    </div>
  )
}

// —— 生命周期展示（fenced 端点为唯一写面；倍率/缓存域校验见 lib/account-config）——
// 未设置 = —；其余走 fmt.ts 的 `fmtMultiplier`（`×1`/`×1.25`/`×0.04`，唯一实现）。
const fmtMult = (v?: number | null): string => (v == null ? '—' : fmtMultiplier(v))

// 生命周期状态徽章：管理面 enabled（契约恒回显；缺失按禁用展示——fail-closed）
// + 运行时失效（failed_at 置位即标红，tooltip 携带来源/时刻）
// + 冷却（health.state = open/retry_after 时标琥珀，tooltip 携带到期时刻/路由数）。
// 两个运行时轴都可经 /recover 人工清除：红 = 终态摘除（必须人工），
// 琥珀 = 自愈冷却（默认可自愈；强制恢复会 bump LifecycleRevision 并清空健康记录）。
function LifecycleBadges({ a }: { a: AccountView }) {
  const { t } = useTranslation()
  const enabled = a.Enabled === true
  // 只展示会自愈的两档：probing/ready 不改变「现在还能不能用」的判断，
  // 混进徽章列只会稀释红色终态的信号。
  const cooling = isCooling(a.health)
  return (
    <div className="flex items-center gap-1.5">
      <Badge variant="secondary" className={cn('gap-1.5', enabled ? 'text-emerald-700 dark:text-emerald-400' : 'text-muted-foreground')}>
        <span className={cn('size-1.5 shrink-0 rounded-full', enabled ? 'bg-emerald-500' : 'bg-muted-foreground/60')} />
        {t(enabled ? 'accounts.state.enabled' : 'accounts.state.disabled')}
      </Badge>
      {a.FailedAt && (
        <Tooltip>
          <TooltipTrigger render={<span className="inline-flex" />}>
            <Badge variant="secondary" className="gap-1.5 text-red-600 dark:text-red-400">
              <span className="size-1.5 shrink-0 rounded-full bg-red-500" />
              {t('accounts.state.failed')}
            </Badge>
          </TooltipTrigger>
          <TooltipContent>
            {t('accounts.state.failedTip', { source: a.FailureSource ?? '—', time: formatDateTime(a.FailedAt) })}
          </TooltipContent>
        </Tooltip>
      )}
      {cooling && a.health && (
        <Tooltip>
          <TooltipTrigger render={<span className="inline-flex" />}>
            <Badge variant="secondary" className="gap-1.5 text-amber-600 dark:text-amber-400">
              <span className="size-1.5 shrink-0 rounded-full bg-amber-500" />
              {t('accounts.state.cooldown')}
            </Badge>
          </TooltipTrigger>
          <TooltipContent>
            {t('accounts.state.cooldownTip', {
              time: formatDateTime(a.health.until ?? undefined),
              routes: a.health.routes ?? 0,
              left: formatRemaining(a.health.until) ?? '—',
            })}
          </TooltipContent>
        </Tooltip>
      )}
    </div>
  )
}

// RFC3339（API）→ datetime-local 'YYYY-MM-DDTHH:mm'（本地时区；DateTimePicker 值格式，'' = 未设置）
function toLocalDT(iso: string): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`
}
// Codex 平台面类型：凭据不在 upstream_key、BaseURL 由 SDK 拥有（oauth/pat/siwc）。
// SIWC 在这里必须为真——否则编辑一个 siwc 账号会渲染出 Upstream Key 输入框。
function isCodexCt(ct?: string | null) { return isCodexExtCt(ct) || isSIWCCredentialType(ct) }
function isBpsCt(ct?: string | null) { return ct === 'bps' }
// 只有这三类把上游 Key 存进 account.upstream_key；codex/bps 的凭据在 account_ext，
// 账号行必须保持 upstream_key 为空（BPS 非空会被 service 直接拒绝）。
// 判据本体在 lib/template-extensions.ts（模板页的模型字段来源也用它，单点）。
// 保留本地名字是因为既有源码形状哨兵（lib/account-draft.test.ts）钉的是这两处调用点。
const usesStaticKeyCt = canFetchUpstreamModels
// 单条/批量的模板上下文：'codex' / 'bps' 共用「provider 自带端点、无静态 key」语义。
// 模板未解析时 fail-closed 归到 'codex'（投影绝不发 key，BaseURL 落 null）。
function tplCtxOf(ct: string | undefined, unresolved: boolean): TplCtx {
  if (unresolved) return 'codex'
  if (isBpsCt(ct)) return 'bps'
  if (isCodexCt(ct)) return 'codex'
  return 'nonCodex'
}
// PUT 全列更新：account id 优先用表单手填值，空则回显原值防清空
const codexAccountIdBody = (val: string, cur?: string | null) => val.trim() || cur || null
// 分组多选（替换语义 UI；disabled 用于回显加载中/批量清空勾选时）。
function GroupMultiSelect({ groups, value, onChange, disabled }: {
  groups: Group[]
  value: number[]
  onChange: (v: number[]) => void
  disabled?: boolean
}) {
  const toggle = (id: number) => onChange(value.includes(id) ? value.filter(x => x !== id) : [...value, id])
  return (
    <ScrollArea className={`max-h-48 rounded-lg border p-2 ${disabled ? 'pointer-events-none opacity-50' : ''}`}>
      <div className="space-y-1">
      {groups.map(g => (
        <label key={g.ID} className="flex cursor-pointer items-center gap-2.5 rounded-md px-2 py-1.5 hover:bg-muted">
          <Checkbox checked={value.includes(g.ID!)} onCheckedChange={() => toggle(g.ID!)} />
          <span className="flex-1 truncate text-sm">{g.Name}</span>
          <span className="text-xs text-muted-foreground">#{g.ID}</span>
        </label>
      ))}
      </div>
    </ScrollArea>
  )
}

// 批量更新表单与单条共用同一套稀疏草稿（BatchDraft）：键缺席 = 不改；
// 批量没有回显基线，故没有「输入框清空 = 写 null」——清空只由勾选框显式表达。

// 作用域参数化（spec 2026-10-09 §6.1/§10）：**同一页面组件**在管理面（/app/accounts）与
// 供应商控制台（/app 之外的 /user/supplier/accounts）复用，只切 API base 前缀——
// 供应商面走 supplierApi（/api/user/supplier/*），管理面走 adminApi（/api/admin/*）。
// 作用域（kind + 客户端）取自 ApiScopeProvider 的**单一对象**，不再有独立 scope prop。
// 能力集完全一致（创建/编辑/批改/批删/启停/缓存域/倍率/ext Codex 凭据/批量导入/恢复/用量）；
// 差异仅在：供应商面 `supplier_user_id` 不展示、不可编辑（服务端恒为 JWT 本人）。
export default function Accounts() {
  const { kind, api } = useAccountSurface()
  const isSupplierScope = kind === 'supplier'
  // 供应商功能开关（加载中 / 失败按关闭）：管理面的归属字段与收益文案读它。
  const { supplier } = useFeatures()
  const { t } = useTranslation()
  const qc = useQueryClient()

  // —— 列表：筛选/分页状态归 queryKey ——
  const [name, setName] = useState('')
  const [activeSort, setActiveSort] = useState<string | null>(null) // null = 无主动排序（默认 id desc）
  const [order, setOrder] = useState<SortOrder>('desc')
  const [offset, setOffset] = useState(0)
  const [limit, setLimit] = useState(20)
  const [templateId, setTemplateId] = useState('all') // 'all' = 全部模板
  const [groupIdFilter, setGroupIdFilter] = useState(GROUP_FILTER_ALL) // 三态 sentinel：all / ungrouped / String(groupId)
  const [enabledFilter, setEnabledFilter] = useState('all') // 'all' | 'true' | 'false'（管理面启停，与失效无关）

  const { data, isLoading, isError, error } = useQuery({
    queryKey: [
      'accounts',
      { limit, offset, name, sort: activeSort ?? 'id', order, template_id: templateId === 'all' ? undefined : Number(templateId), enabled: enabledFilter === 'all' ? undefined : enabledFilter === 'true', group_id: groupFilterValue(groupIdFilter) },
    ],
    queryFn: () =>
      api.listAccounts({
        limit,
        offset,
        name: name || undefined,
        sort: activeSort ?? 'id',
        order,
        template_id: templateId === 'all' ? undefined : Number(templateId),
        enabled: enabledFilter === 'all' ? undefined : enabledFilter === 'true',
        // 三态：undefined = 缺席（不过滤）/ 0 = 未分组 / >0 = 该分组 id
        group_id: groupFilterValue(groupIdFilter),
      }),
    refetchInterval: 10_000,
  })
  const templatesQ = useQuery({ queryKey: ['templates'], queryFn: () => api.listTemplates({ limit: 100 }) })
  // 稳定引用：未加载时的 [] 不能每帧换身份（batchTplCtx 的 useMemo 依赖它）
  const templates = useMemo(() => templatesQ.data?.rows ?? [], [templatesQ.data])
  // Shared login accepts Codex OAuth / BPS device-code templates and SIWC templates
  // (SIWC 是两段式授权，但入口是同一个「登录」按钮）。
  const hasLoginTemplates = useMemo(
    () => templates.some(tp => deviceLoginProvider(tp.CredentialType) !== null || isSIWCCredentialType(tp.CredentialType)),
    [templates],
  )
  const groupsQ = useQuery({ queryKey: ['groups'], queryFn: () => api.listGroups({ limit: 100 }) })
  const groups = groupsQ.data?.rows ?? []
  // 分组筛选的选项：复用上面这一份分组查询（不新开请求）；空列表仍有「全部/未分组」。
  const groupOptions = groupFilterOptions(groups)
  const groupOptionLabels = Object.fromEntries(
    groupOptions.map(o => [o.value, o.labelKey ? t(o.labelKey) : (o.name ?? o.value)]),
  )
  const rows = useMemo(() => data?.rows ?? [], [data?.rows])

  // 行勾选（跨页保留，筛选/翻页后清空）——
  const [selected, setSelected] = useState<number[]>([])
  const pageIds = rows.map(r => r.ID!)
  const allChecked = rows.length > 0 && pageIds.every(id => selected.includes(id))
  const someChecked = pageIds.some(id => selected.includes(id))
  const toggleRow = (id: number) => setSelected(s => (s.includes(id) ? s.filter(x => x !== id) : [...s, id]))
  const toggleAll = (c: boolean) =>
    setSelected(s => (c ? Array.from(new Set([...s, ...pageIds])) : s.filter(x => !pageIds.includes(x))))

  // —— 列可见性（usage 懒加载：列隐藏 → 查询停用，轮询停）——
  const [hiddenCols, setHiddenCols] = useState<Set<string>>(() => loadHiddenCols())
  const isColVisible = (key: string) => !hiddenCols.has(key)
  const toggleCol = (key: string) =>
    setHiddenCols(prev => {
      const next = new Set(prev)
      if (next.has(key)) next.delete(key)
      else next.add(key)
      saveHiddenCols(next)
      return next
    })

  // —— 用量/额度聚合（0e77d2a）：**视口懒加载**——
  // 批量端点上限 100/次 → 块 100；滚动/缩放 rAF 节流 + 二分定位可视行；
  // useQueries 每块独立 key/缓存/轮询——块滚出视口即停轮询（数据留缓存，
  // 滚回从缓存恢复）；usage 列隐藏时 enabled=false 全停。列表格固定近 24h
  //（相对窗口，服务端自持 now；不再有「缺省 = 当天」）。
  const tableRef = useRef<HTMLTableElement>(null)
  const [visibleRange, setVisibleRange] = useState<[number, number]>([0, 0])
  // IO 观察数据行（表格在 ScrollArea viewport 内滚动——window scroll 监听接不住；
  // IO 尊重 overflow 裁剪链，滚出可视区的行自动报告离开，无需识别滚动容器）。
  useEffect(() => {
    const el = tableRef.current
    if (!el) return
    const trs = Array.from(el.querySelectorAll('tbody tr'))
    if (trs.length === 0) return
    const visible = new Set<number>()
    let raf = 0
    const flush = () => {
      raf = 0
      if (visible.size === 0) { setVisibleRange(prev => prev[0] === -1 ? prev : [-1, -1]); return }
      let first = Infinity, last = -1
      visible.forEach(i => { if (i < first) first = i; if (i > last) last = i })
      setVisibleRange(prev => (prev[0] === first && prev[1] === last) ? prev : [first, last])
    }
    const io = new IntersectionObserver(entries => {
      for (const e of entries) {
        const idx = Number((e.target as HTMLElement).dataset.idx)
        if (e.isIntersecting) visible.add(idx)
        else visible.delete(idx)
      }
      if (!raf) raf = requestAnimationFrame(flush)
    })
    trs.forEach((tr, i) => { (tr as HTMLElement).dataset.idx = String(i); io.observe(tr) })
    return () => { io.disconnect(); if (raf) cancelAnimationFrame(raf) }
  }, [data])

  // 可视行覆盖的账号块（行序 chunk 100；视口外块不请求）
  const visibleBlocks = useMemo(() => {
    const ids = new Set(rows.slice(Math.max(0, visibleRange[0]), visibleRange[1] + 1).map(r => r.ID!))
    const blocks: typeof rows[] = []
    for (let i = 0; i < rows.length; i += USAGE_BLOCK_SIZE) {
      const b = rows.slice(i, i + USAGE_BLOCK_SIZE)
      if (b.some(r => ids.has(r.ID!))) blocks.push(b)
    }
    return blocks
  }, [rows, visibleRange])

  const usageQs = useQueries({
    queries: visibleBlocks.map(b => ({
      queryKey: ['accounts-usage-block', b.map(r => r.ID).join(','), browserTimeZone()],
      // 列表格是固定近 24h 预设：发 window，不在客户端用墙钟算 from/to。
      queryFn: () => api.listAccountsUsage(b.map(r => r.ID!), { window: '24h', timezone: browserTimeZone() }),
      enabled: isColVisible('usage') && pageIds.length > 0,
      // staleTime = 轮询周期：切回页面/滚回视口时缓存新鲜（<10s）零请求直显，
      // 避免 staleTime=0 默认的切回突刺 refetch；过期后按轮询节奏刷新。
      staleTime: 10_000,
      refetchInterval: 10_000,
    })),
  })
  const usageById = useMemo(() => {
    const m = new Map<number, components['schemas']['AccountUsageItem']>()
    usageQs.forEach(q => q.data?.items?.forEach(i => { if (i.account_id != null) m.set(i.account_id, i) }))
    return m
  }, [usageQs])
  // 单元格所属块首载 pending → Skeleton 蒙版（刷新保留旧数据不清空）
  const blockLoadingById = useMemo(() => {
    const m = new Map<number, boolean>()
    visibleBlocks.forEach((b, idx) => { for (const r of b) m.set(r.ID!, usageQs[idx]?.isPending ?? false) })
    return m
  }, [visibleBlocks, usageQs])

  // —— 用量明细弹窗：三查询并行——汇总 = usage_logs 实时全窗（无聚合延迟，
  // A/U 准确、含尾窗）；分桶 = stats-agg 离线聚合（watermark 滞后 Lag，末桶为进行中的
  // 部分桶）→ 末桶被尾窗补行 [末桶起点, 预设上界) 原位替代（无双计无缺口）。
  // 预设发 window=（服务端自持 now，零平移）；尾窗的下界是末桶起点，不是预设，
  // 故仍发绝对 from/to，上界取回显的生效上界（没有回显前不查尾窗）。
  const [usageDetail, setUsageDetail] = useState<AccountView | null>(null)
  // 统计能力（本部署能查多久）：per-deployment 常量，按部署缓存（staleTime 无限）。
  // 用途 = 预置范围裁剪：弹窗三条查询（usage_agg + entity_trend + 尾窗 usage_agg）
  // 都必须成立，故取各 kind 下界——超过它的预置在任何存储上都会被拒，直接不提供
  //（spec §4.4(a) 的前端用途：证据部署 R=2 下 30d/90d 预置不可服务）。
  const capsQ = useQuery({
    queryKey: ['stats-capabilities'],
    queryFn: () => api.getStatsCapabilities(),
    staleTime: Infinity,
    // /stats/capabilities 不在供应商面路由子集内（spec §2.5/§6.1 只放行
    // accounts + groups 只读 + templates 只读 + 供应商业务面）⇒ 供应商作用域下
    // 不发该请求（否则必 404）；预置范围回落到全量 USAGE_RANGES。
    enabled: !isSupplierScope,
  })
  const maxSpanSeconds = compositeMaxSpanSeconds(capsQ.data, ['usage_agg', 'entity_trend'])
  const offeredRanges = useMemo(
    () => (maxSpanSeconds === undefined
      ? [...USAGE_RANGES]
      : USAGE_RANGES.filter(r => r.hours * 3600 <= maxSpanSeconds)),
    [maxSpanSeconds]
  )
  // 被裁掉的范围（例如能力未就绪时选了 30d、加载后发现只支持 2d）回落到最长的
  // 可服务预置——**不**保留一个必然 400 的选择。
  const [rangeKey, setRangeKey] = useState<string>('7d')
  const offeredKeys: string[] = offeredRanges.map(r => r.key)
  const activeKey = offeredKeys.includes(rangeKey) ? rangeKey : (offeredKeys[offeredKeys.length - 1] ?? USAGE_RANGES[0].key)
  const range = USAGE_RANGES.find(r => r.key === activeKey) ?? USAGE_RANGES[1]
  // 分桶粒度（≤72h → hour，否则 day）——分桶表时间列按粒度截断（day 只显示日期）
  const granularity: 'hour' | 'day' = range.hours <= 72 ? 'hour' : 'day'
  // 预设是网格整倍数时长：发 window=，由服务端持有 now 算出双界整点（零平移）。
  // 客户端不再用 new Date() 算 from/to——那会把首桶平移丢掉。
  const presetWindow = `${range.hours}h`
  const detailQ = useQuery({
    queryKey: ['account-usage-detail', usageDetail?.ID, activeKey],
    queryFn: () => api.listAccountsUsage([usageDetail!.ID!], { window: presetWindow }),
    enabled: !!usageDetail,
  })
  const statsQ = useQuery({
    // 分桶 = 按浏览器时区本地桶界聚合。恒整点无 DST 时区（含 UTC 与 +8 这类）
    // 走卷积表；仅窗口跨 DST 跳变或时区偏移非整小时（:30/:45）时服务端才
    // 回落原始明细行，那时超出保留期的窗口 → 400，弹窗表格回落错误提示。键含
    // 时区防串台。
    queryKey: ['account-stats-detail', usageDetail?.ID, activeKey, browserTimeZone()],
    queryFn: () => api.getStatsEntityTrend({ entity: 'account', id: usageDetail!.ID!, window: presetWindow, granularity, timezone: browserTimeZone() }),
    // /stats/entity-trend 不在供应商面路由子集内 ⇒ 供应商作用域关闭分桶趋势
    //（明细弹窗的汇总与尾窗走 /accounts/usage，仍可用）。
    enabled: !!usageDetail && !isSupplierScope,
  })
  // 统计桶按 BucketTime 升序（spec 钉死）：后端 day 合并按 map 迭代返回无序
  //（实测 17/18/19/16 乱序）——末桶判定/slice(0,-1) 依赖升序，必须显式排序。
  const statsBuckets = useMemo(
    () => [...(statsQ.data ?? [])].sort((a, b) => Date.parse(a.BucketTime ?? '') - Date.parse(b.BucketTime ?? '')),
    [statsQ.data],
  )
  // 切分点不假设「上一整点」——取 stats 升序数组末桶 BucketTime 为真实边界
  //（watermark 可停在任意整点）；stats 空数组 → 不查尾窗、分桶表无补行。
  // 上界与预设的生效上界同一取整（ceil 到整点），弹窗打开时固定一次：尾窗下界
  // 是末桶起点，不是时长预设，所以发绝对 from/to，而不是再发一个 window=。
  const tailTo = useMemo(() => ceilHourISO(Date.now()), [usageDetail?.ID, activeKey])
  const tailFrom = statsBuckets.length > 0 ? statsBuckets[statsBuckets.length - 1].BucketTime : undefined
  const tailQ = useQuery({
    queryKey: ['account-stats-tail', usageDetail?.ID, activeKey, tailFrom, tailTo],
    queryFn: () => api.listAccountsUsage([usageDetail!.ID!], { from: tailFrom!, to: tailTo }),
    enabled: !!usageDetail && !!tailFrom,
  })
  // 探测条件投影（spec probe-conditions §4.2）：`items` 是 `account_conditions` 的
  // **批末快照**，`labels` 由 `probe_rule_state` **现算**——两个不同数据源，允许在
  // ≤1 个探测 interval 内不一致。因此这里只并列展示，不做前端「对账」，也不把
  // 不一致渲染成错误。供应商面无该端点（spec §11 U7）⇒ 只在管理面作用域请求。
  const conditionsQ = useQuery({
    queryKey: ['account-conditions', usageDetail?.ID],
    queryFn: () => api.getAccountConditions(usageDetail!.ID!),
    enabled: !!usageDetail && !isSupplierScope,
  })
  // 尾窗补行：末桶被尾窗行原位替代（slice(0,-1)）；tailQ 失败 → 恢复完整 buckets
  //（末桶保留，防当前小时整行空缺）+ 错误行提示（复审 O 级裁决）；加载中/空 → 完整
  // buckets。isError 时置空 tailItem——错误态残留的旧缓存尾行会误隐藏末桶（实测）。
  const tailItem = tailQ.isError ? undefined : tailQ.data?.items?.[0]
  const tailFailed = tailQ.isError && statsBuckets.length > 0
  const shownBuckets = tailItem ? statsBuckets.slice(0, -1) : statsBuckets

  // rows 变化清理已不存在的勾选（templates 同款思路）：refetchInterval/操作
  // 刷新后把已删除的行移出 selected。账号页跨页勾选是既有语义（翻页不清空），
  // 故仅同视图（offset 未变）时清理到当前页可见 ID，翻页时跳过。
  const pageOffsetRef = useRef(offset)
  useEffect(() => {
    const pageChanged = pageOffsetRef.current !== offset
    pageOffsetRef.current = offset
    if (pageChanged) return
    const ids = new Set(rows.map(r => r.ID!))
    setSelected(s => s.filter(id => ids.has(id)))
  }, [rows, offset])

  // 筛选/翻页变化 → 回第一页 + 清勾选。
  const resetPage = () => {
    setOffset(0)
    setSelected([])
  }
  // 每页条数变化 → 重置 offset 并清勾选。
  const changeLimit = (l: number) => { setLimit(l); setOffset(0); setSelected([]) }
  const changeName = (v: string) => { setName(v); resetPage() }
  // 列头三态：新列 → 降序；同列降序 → 升序；同列升序 → 取消（回默认 id desc）
  const onColumnToggle = (col: string) => {
    resetPage()
    if (activeSort !== col) {
      setActiveSort(col)
      setOrder('desc')
    } else if (order === 'desc') {
      setOrder('asc')
    } else {
      setActiveSort(null)
      setOrder('desc')
    }
  }
  const changeTemplate = (v: string) => { setTemplateId(v); resetPage() }
  // 分组筛选：与搜索/模板筛选同一条纪律——切条件即回第 1 页（否则 offset 落在旧结果集里）。
  const changeGroupFilter = (v: string) => { setGroupIdFilter(v); resetPage() }
  const changeEnabled = (v: string) => { setEnabledFilter(v); resetPage() }
  const hasFilters = name !== '' || templateId !== 'all' || groupIdFilter !== GROUP_FILTER_ALL || enabledFilter !== 'all'
  const clearFilters = () => {
    setName('')
    setTemplateId('all')
    setGroupIdFilter(GROUP_FILTER_ALL)
    setEnabledFilter('all')
    resetPage()
  }

  // —— 批量删除/更新 ——
  const batchDelete = useMutation({
    mutationFn: (ids: number[]) => api.deleteAccountsBatch(ids),
    onSuccess: (_res, ids) => {
      qc.invalidateQueries({ queryKey: ['accounts'] })
      setSelected([])
      // 当前页被删空时回到最后有效页（templates 同款守卫，不再一律回第 1 页）
      const after = (data?.total ?? 0) - ids.length
      if (offset > 0 && offset >= after) setOffset(Math.max(0, after - (after % limit)))
    },
  })
  const batchUpdate = useMutation({
    mutationFn: (p: { ids: number[]; fields: AccountConfigPatch }) => api.updateAccountsBatch(p.ids, p.fields),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['accounts'] })
      setSelected([])
      closeBatchUpdate('submitted')
    },
  })
  // BatchBar 的 onUpdate 返回 promise：对话框关闭（提交成功/取消）时 resolve。
  const [batchUpdateOpen, setBatchUpdateOpen] = useState(false)
  // 批量面的稀疏草稿：与单条同一套写入原语（键缺席 = 不改）；没有回显基线。
  const [batchDraft, setBatchDraft] = useState<BatchDraft>({})
  const [batchErr, setBatchErr] = useState<string | null>(null)
  const batchResolve = useRef<((r: 'cancelled' | 'submitted') => void) | null>(null)
  const closeBatchUpdate = (r: 'cancelled' | 'submitted' = 'cancelled') => {
    setBatchUpdateOpen(false)
    batchResolve.current?.(r)
    batchResolve.current = null
  }
  const updateBatch = <K extends keyof BatchDraft>(k: K, v: Exclude<BatchDraft[K], undefined>) => setBatchDraft(d => withField(d, k, v))
  const clearBatch = (k: keyof BatchDraft) => setBatchDraft(d => withoutField(d, k))
  const resetBatch = () => setBatchDraft({})
  const openBatchUpdate = () => {
    resetBatch()
    setBatchErr(null)
    setBatchUpdateOpen(true)
  }
  // 批量有效模板四分：替换模板优先，否则按选中行（账号 Template 回退到模板列表）。
  // 与单条不同，批量会同时命中 codex 与非 codex：mixed/unresolved 下 BaseURL 一律不发。
  const batchCtOf = useCallback(
    (acc?: AccountView): string | undefined =>
      (acc?.Template?.CredentialType as string | undefined) ?? (templates.find(p => p.ID === acc?.TemplateID)?.CredentialType as string | undefined),
    [templates],
  )
  const batchTplCtx: TplCtx = useMemo(() => {
    if (batchDraft.template_id !== undefined) {
      const tpl = templates.find(p => String(p.ID) === batchDraft.template_id)
      return tplCtxOf(tpl?.CredentialType as string | undefined, tpl == null)
    }
    // 选中行可能不在当前页（翻页不清选择）：类型取不到就是 unresolved，不能
    // 落成 nonCodex —— 那会让投影把 base_url/upstream_key 发给未知行。
    const states = selected.map(id => {
      const ct = batchCtOf(rows.find(r => r.ID === id))
      return ct == null ? 'unresolved' : tplCtxOf(ct, false)
    })
    if (states.length === 0) return 'nonCodex'
    if (states.some(s => s === 'unresolved')) return 'unresolved'
    if (states.every(s => s === 'codex')) return 'codex'
    if (states.every(s => s === 'bps')) return 'bps'
    if (states.every(s => s === 'nonCodex')) return 'nonCodex'
    return 'mixed'
  }, [batchDraft.template_id, selected, rows, batchCtOf, templates])
  // 固定端点类型（codex/bps）：BaseURL 由 SDK 拥有，批量面禁用输入与清空勾选。
  const isBatchFixedEndpoint = batchTplCtx === 'codex' || batchTplCtx === 'bps'
  // 批量里只要可能命中 BPS，Upstream Key 就必须禁用：BPS 行非空会被 400。
  // 批量里只要可能命中 BPS，Upstream Key 就必须禁用：BPS 行非空会被 400。
  const batchHasBps = useMemo(
    () => batchTplCtx === 'bps' || selected.some(id => isBpsCt(batchCtOf(rows.find(r => r.ID === id)))),
    [batchTplCtx, selected, rows, batchCtOf],
  )
  // 选中行不在当前页/类型未加载：无法判断是不是 BPS，Key 同样禁用（fail-closed）。
  const batchUnresolved = batchTplCtx === 'unresolved'
  // 批量换模板同样不得跨 BPS 边界（repository 对 to/from BPS 直接 400）：
  // 只有「选中行全是 BPS」时才提供 BPS 模板，其余情况只提供非 BPS 模板。
  const batchAllBps = useMemo(
    () => selected.length > 0 && selected.every(id => isBpsCt(batchCtOf(rows.find(r => r.ID === id)))),
    [selected, rows, batchCtOf],
  )
  // SIWC 同理（spec codex-siwc-login）：siwc 账号的凭据只能由登录流程写入，
  // 把别的账号批量换到 siwc 模板会留下「模板说 siwc、ext 里还是旧 oauth/pat」的行。
  const batchAllSiwc = useMemo(
    () => selected.length > 0 && selected.every(id => isSIWCCredentialType(batchCtOf(rows.find(r => r.ID === id)))),
    [selected, rows, batchCtOf],
  )
  const batchTemplateChoices = useMemo(
    () => templates.filter(tp => isBpsCt(tp.CredentialType) === batchAllBps)
      .filter(tp => isSIWCCredentialType(tp.CredentialType) === batchAllSiwc),
    [templates, batchAllBps, batchAllSiwc],
  )
  // 「清空分组」只由 []（明确的空集合）表达；选了具体分组时勾选框必须是未勾选
  // （否则文案说「清空」、实际是替换，用户取消勾选还会把变更丢掉）。
  const clearGroupsChecked = batchDraft.group_ids !== undefined && batchDraft.group_ids.length === 0
  const submitBatchUpdate = () => {
    if (selected.length === 0) return
    // 混合/未解析 + 用户真的表态了 BaseURL（非空值或显式清空）⇒ 拒绝；
    // 纯空白投影后本来就不发，不该把用户堵在提示里。
    const baseUrlExpressed = batchDraft.base_url === null || (batchDraft.base_url?.trim() ?? '') !== ''
    if ((batchTplCtx === 'mixed' || batchTplCtx === 'unresolved') && baseUrlExpressed) {
      setBatchErr(t('accounts.batchBaseUrlBlocked'))
      return
    }
    if (batchDraft.max_concurrency !== undefined) {
      const n = Number(batchDraft.max_concurrency)
      if (!Number.isInteger(n) || n < 1) { setBatchErr(t('accounts.batchMaxInvalid')); return }
    }
    const dom = (batchDraft.cache_domain ?? '').trim()
    if (dom !== '' && !validCacheDomain(dom)) { setBatchErr(t('accounts.cacheDomain.invalid')); return }
    if (batchDraft.cost_multiplier !== undefined && parseMultiplier(batchDraft.cost_multiplier) === null) {
      setBatchErr(t('accounts.multiplier.invalid')); return
    }
    // 投影是纯函数，唯一可能抛的是「非法瞬时值」（如 max_concurrency 的 0/小数）。
    // 上面的守卫已拦；这里兜住，保证守卫将来被删时是可见错误而不是未捕获异常。
    let fields: AccountConfigPatch
    try {
      fields = draftToPatch(batchDraft, {
        tpl: batchTplCtx,
        echoProxyId: 0, // 批量不用 echo 规则（proxyFields 覆盖）
        isSupplierScope,
        proxyFields: buildBatchProxyFields(batchDraft.proxy ?? null),
      })
    } catch (e) {
      setBatchErr((e as Error).message)
      return
    }
    if (Object.keys(fields).length === 0) {
      setBatchErr(t('accounts.batchUpdateEmpty'))
      return
    }
    batchUpdate.mutate({ ids: selected, fields })
  }

  // —— 单行 创建/编辑/删除 ——
  const [dialogOpen, setDialogOpen] = useState(false)
  const [editing, setEditing] = useState<AccountView | null>(null)
  // 单条创建/编辑的**稀疏草稿**：键缺席 = 用户没表态；清空只有 null（标量）/ []（集合）。
  // 控件读派生视图 view（基线 ⊕ 草稿），写只经 update/clear/reset 三个原语——
  // 全文件仅这三处 setDraft：没有 effect 回填，也没有第二份真值。
  const [draft, setDraft] = useState<AccountDraft>({})
  // codex 凭据子状态（本对话框专用；「扩展配置」弹窗的 extForm 是另一份，不共享）。
  const [codexFields, setCodexFields] = useState({
    codex_oauth_token: '',
    codex_oauth_refresh_token: '',
    codex_oauth_expires_at: '',
    codex_pat_key: '',
    codex_email: '',
    codex_account_id: '',
  })
  const update = <K extends keyof BatchDraft>(k: K, v: Exclude<BatchDraft[K], undefined>) => setDraft(d => withField(d, k, v))
  const clear = (k: keyof BatchDraft) => setDraft(d => withoutField(d, k))
  const reset = () => setDraft({})
  const [deleting, setDeleting] = useState<AccountView | null>(null)
  const [testTarget, setTestTarget] = useState<AccountView | null>(null)
  const [importOpen, setImportOpen] = useState(false)
  const [loginOpen, setLoginOpen] = useState(false)

  // —— 生命周期编辑弹窗（倍率/缓存域；各自独立 fenced 写，打开时取行内代际）——
  const [multTarget, setMultTarget] = useState<AccountView | null>(null)
  const [multValue, setMultValue] = useState('')
  const [domainTarget, setDomainTarget] = useState<AccountView | null>(null)
  const [domainValue, setDomainValue] = useState('')
  const openMult = (a: AccountView) => {
    setMultTarget(a)
    setMultValue(String(a.UpstreamCostMultiplier ?? 1))
  }
  const openDomain = (a: AccountView) => {
    setDomainTarget(a)
    setDomainValue(a.CacheDomain ?? '')
  }

  // 编辑回显（方案 B）：对话框挂载时拉取当前分组；未到前禁用分组控件。
  // 展示**派生**自回显（`草稿 ?? 回显 ?? []`），不再回填 form。原因是 React Query
  // 的 structural sharing：重取回来内容相同时会复用**同一个引用**，于是
  // `useEffect(…, [groupsEcho.data])` 在二次打开时根本不会跑——线上表现就是
  // 「分组取到了但一个都没勾上」。展示派生就没有这个依赖。
  const groupsEcho = useQuery({
    queryKey: ['account-groups', editing?.ID],
    queryFn: () => api.getAccountGroups(editing!.ID!),
    enabled: !!editing && dialogOpen,
  })
  const groupsLoaded = !editing || (groupsEcho.data !== undefined && !groupsEcho.isError)

  // 基线 ⊕ 草稿 = 控件与校验只读的派生视图。分组回显进**基线**（不进草稿）：
  // 回显未到前控件禁用，用户勾选只会写 draft.group_ids（稀疏增量）。
  const baseline = useMemo<AccountValues>(
    () => (editing ? fromAccountView(editing, groupsEcho.data?.group_ids ?? []) : defaults()),
    [editing, groupsEcho.data],
  )
  const view = mergeView(baseline, draft)
  // 最大并发：缺席合法（创建取服务端缺省）；有值必须是 ≥1 的整数
  // （契约不接受 null/0，service.go:917）。空串/0/小数 = 非法瞬时值。
  const maxConcurrencyInvalid =
    draft.max_concurrency !== undefined && !(Number.isInteger(Number(draft.max_concurrency)) && Number(draft.max_concurrency) >= 1)

  // codex 账号编辑回显：对话框挂载时拉 ext 凭据（404 = 无 ext 行 → 空表单）；
  // 与「扩展配置」弹窗同一数据源，此处仅填充表单。
  const extEcho = useQuery({
    queryKey: ['account-ext-echo', editing?.ID],
    queryFn: async () => {
      try {
        return await api.getAccountExt(editing!.ID!)
      } catch (e) {
        if (e instanceof ApiError && e.status === 404) return null // 无 ext 行 = 空表单
        throw e
      }
    },
    enabled: dialogOpen && !!editing && isCodexTemplate(editing),
  })
  useEffect(() => {
    const d = extEcho.data
    // dialogOpen 必须进条件与依赖：二次打开时 editing / data 的引用都可能被复用，
    // 只靠 [editing, data] 会让回显 effect 一次都不跑（同一类 structural sharing 事故）。
    if (dialogOpen && editing && !extEcho.isLoading && d) {
      setCodexFields({
        codex_oauth_token: d.codex_oauth_token ?? '',
        codex_oauth_refresh_token: d.codex_oauth_refresh_token ?? '',
        codex_oauth_expires_at: d.codex_oauth_expires_at ? toLocalDT(d.codex_oauth_expires_at) : '',
        codex_pat_key: d.codex_pat_key ?? '',
        codex_email: d.codex_email ?? '',
        codex_account_id: d.codex_account_id ?? '',
      })
    }
  }, [dialogOpen, editing, extEcho.isLoading, extEcho.data])

  // 草稿生命周期：打开对话框是**唯一**重置点。不重置就会把上一个账号的增量串到
  // 下一个（「编辑 A 改个名字 → 取消 → 打开 B」保存即写错行）。
  const openCreate = () => {
    setEditing(null)
    reset()
    setCodexFields({ codex_oauth_token: '', codex_oauth_refresh_token: '', codex_oauth_expires_at: '', codex_pat_key: '', codex_email: '', codex_account_id: '' })
    setDialogOpen(true)
  }
  const openEdit = (a: AccountView) => {
    setEditing(a)
    reset()
    setCodexFields({ codex_oauth_token: '', codex_oauth_refresh_token: '', codex_oauth_expires_at: '', codex_pat_key: '', codex_email: '', codex_account_id: '' })
    setDialogOpen(true)
  }

  // 出口代理候选（spec proxy-pool §7）：管理面 = GET /proxies（全部，含平台与各供应商
  // 私池），供应商面 = GET /api/user/supplier/proxies（只有自己的）。同一批相对路径方法，
  // 切 base 即切作用域。任一打开着的账号对话框（新建/编辑/批量/导入/登录）都需要候选。
  const proxiesQ = useQuery({
    queryKey: ['proxies', kind],
    queryFn: () => api.listProxies(),
    enabled: dialogOpen || batchUpdateOpen || importOpen || loginOpen,
  })
  const proxyItems = useMemo(
    () => {
      const items = proxySelectItems(proxiesQ.data?.rows ?? [], {
        directLabel: t('accounts.proxy.direct'),
        unchangedLabel: t('accounts.proxy.unchanged'),
        // 停用代理仍可选，但选项上要能看出来（否则用户会把「账号不接流量」当 bug）
        disabledSuffix: t('accounts.proxy.disabledSuffix'),
      })
      // 回显兜底：候选列表还没到时，已绑定的值仍要能显示（否则闭合态是空白）。
      const bound = editing?.proxy_id
      if (bound != null && items[String(bound)] === undefined) {
        items[String(bound)] = editing?.proxy_name ?? `#${bound}`
      }
      return items
    },
    [proxiesQ.data, editing, t],
  )

  // 表单直填凭据：codex 类型账号本体（upstream_key 可空）+ 链式 PUT account_ext
  // （codex_oauth_* 列组 / codex_pat_key 按模板类型分流；与「扩展配置」弹窗共用写路径）。
  // 创建与编辑各一次请求落全部字段（含倍率与缓存域）：创建走 POST /accounts，
  // 编辑走 PATCH /accounts/{id}（If-Match = 读到的代际，陈旧 → 412）。
  // 失败 throw → 内联错误展示（对话框保持打开可重试）。
  const save = useMutation({
    mutationFn: async (): Promise<void> => {
      if (parseMultiplier(view.cost_multiplier) === null) throw new Error(t('accounts.multiplier.invalid'))
      const domTrim = (view.cache_domain ?? '').trim()
      if (domTrim !== '' && !validCacheDomain(domTrim)) throw new Error(t('accounts.cacheDomain.invalid'))
      // 有效凭据（未改模板时以嵌入 Template 为准；未解析 = fail-closed 视为 codex）
      const ct = effectiveSelCt
      const saveCodexExt = async (id: number) => {
        // 只有 oauth/pat 的 ext 行存凭据：SIWC 账号的凭据来自登录流程，这里必须
        // 早退（否则 PUT 会带上 credential_type=siwc + 空 token ⇒ 后端 400）。
        if (!(id && isCodexExtCt(ct))) return
        const cur = extEcho.data
        const extBody: AccountExt = {
          account_id: id,
          credential_type: ct,
          // 空串 = 未表态（回显可能未到）⇒ 回落回显；旧写法 `?.trim() ?? cur` 的回落永不
          // 触发（trim 恒非 null），会把邮箱写成空串。
          codex_email: codexFields.codex_email.trim() || cur?.codex_email || null,
          // PUT 全列更新：缺省字段按 NULL 落盘
          codex_account_id: codexAccountIdBody(codexFields.codex_account_id, cur?.codex_account_id),
          ...(ct === 'codex-oauth'
            ? {
                codex_oauth_token: codexFields.codex_oauth_token.trim() || null,
                // refresh/expires 可空：空 = 未表态，不得把已有值写没
                codex_oauth_refresh_token: codexFields.codex_oauth_refresh_token.trim() || cur?.codex_oauth_refresh_token || null,
                codex_oauth_expires_at: toRFC3339(codexFields.codex_oauth_expires_at) ?? cur?.codex_oauth_expires_at ?? null,
                codex_pat_key: null,
              }
            : {
                codex_pat_key: codexFields.codex_pat_key.trim() || null,
                codex_oauth_token: null,
                codex_oauth_refresh_token: null,
                codex_oauth_expires_at: null,
              }),
          // 身份四元组只读：回显原对象防清空（首次写入由 service 自动生成）
          ...(cur?.codex_identity ? { codex_identity: cur.codex_identity } : {}),
        }
        await api.putAccountExt(id, extBody)
      }
      // 唯一投影（创建与编辑共用）：缺席 = 不变，null/[] = 清空。codex 的 base_url
      // 约束、归属的作用域约束都只在这里施加——控件层没有第二套规则。
      const patch = draftToPatch(draft, {
        tpl: tplCtxOf(effectiveSelCt, isSelUnresolved),
        echoProxyId: editing?.proxy_id ?? null,
        isSupplierScope,
      })
      if (!editing) {
        // 创建：一次 POST 落全部字段（必填由 assertCreate 兜底；缺席 = 服务端缺省）
        assertCreate(draft)
        const created = await api.createAccount(patch as AccountCreate)
        await saveCodexExt(created.ID!)
        return
      }
      // 编辑：一次 PATCH 落全部变更（缺席 = 不变，不再与回显逐字段比较）。
      // 空补丁不发：后端 validateAccountPatch 拒绝无字段补丁（service.go:894-901），
      // 「什么都没改点保存」应是 no-op 关窗，而不是 400。只改了 codex 凭据时补丁
      // 本来就是空的——ext 照旧要写。
      if (Object.keys(patch).length > 0) {
        await api.updateAccount(editing.ID!, patch, editing.LifecycleRevision)
      }
      await saveCodexExt(editing.ID!)
    },
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['accounts'] })
      // 分组回显单独缓存：本次可能改过分组，下次打开必须先取新值（否则先显示旧分组）。
      if (editing) qc.invalidateQueries({ queryKey: ['account-groups', editing.ID] })
      setDialogOpen(false)
      toast.add({ title: t('accounts.saveSuccess'), type: 'success' })
    },
  })
  // —— 生命周期 fenced 动作（CAS：expected_revision = 读到的 LifecycleRevision；
  // 409 = 他端已变更 → 提示 + 重读列表后重试；revision 缺失 → 按钮禁用 fail-closed）——
  const lifecycleErr = (e: unknown) => {
    if (e instanceof ApiUnauthorized) return // 401 全局拦截收敛，不叠加 toast
    if (e instanceof ApiError && (e.status === 409 || e.status === 412)) {
      toast.add({ title: t('accounts.conflict'), type: 'error' })
      qc.invalidateQueries({ queryKey: ['accounts'] })
      return
    }
    toast.add({ title: (e as Error)?.message ?? String(e), type: 'error' })
  }
  // 管理面启停（PATCH 的 enabled 字段）：与运行时失效恢复（/recover）语义分离——
  // enable 不清失效。
  const setEnabled = useMutation({
    mutationFn: (a: AccountView) =>
      api.updateAccount(a.ID!, { enabled: a.Enabled !== true }, a.LifecycleRevision),
    onSuccess: (_acc, a) => {
      qc.invalidateQueries({ queryKey: ['accounts'] })
      toast.add({ title: t(a.Enabled !== true ? 'accounts.enableSuccess' : 'accounts.disableSuccess'), type: 'success' })
    },
    onError: lifecycleErr,
  })
  // 失效恢复唯一入口（/recover）：清 failed_at/last_error/failure_source + revision +1
  // → 清空健康记录（无记录 = READY，账号立即可选，不依赖探针环）。
  const recover = useMutation({
    mutationFn: (a: AccountView) => api.recoverAccount(a.ID!, { expected_revision: a.LifecycleRevision ?? 0 }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['accounts'] })
      toast.add({ title: t('accounts.recoverSuccess'), type: 'success' })
    },
    onError: lifecycleErr,
  })
  // 采购成本倍率（PATCH 的 upstream_cost_multiplier；正常值 ×0–×10，UI 边界校验镜像后端）
  const multSave = useMutation({
    mutationFn: (p: { id: number; multiplier: number; expectedRevision: number }) =>
      api.updateAccount(p.id, { upstream_cost_multiplier: p.multiplier }, p.expectedRevision),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['accounts'] })
      setMultTarget(null)
      toast.add({ title: t('accounts.multiplier.saveSuccess'), type: 'success' })
    },
    onError: lifecycleErr,
  })
  // 缓存域（PATCH 的 cache_domain；null = 清空回账号私有域）
  const domainSave = useMutation({
    mutationFn: (p: { id: number; cacheDomain: string | null; expectedRevision: number }) =>
      api.updateAccount(p.id, { cache_domain: p.cacheDomain }, p.expectedRevision),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['accounts'] })
      setDomainTarget(null)
      toast.add({ title: t('accounts.cacheDomain.saveSuccess'), type: 'success' })
    },
    onError: lifecycleErr,
  })
  const remove = useMutation({
    mutationFn: (id: number) => api.deleteAccount(id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['accounts'] })
      setDeleting(null)
      // 删除的是当前页最后一行时回退一页（templates 同款「最后有效页」守卫）
      if (rows.length === 1 && offset > 0) setOffset(offset - limit)
    },
  })

  const submit = () => {
    // 凭据必填性按模板类型分流：api_key/responses-special → upstream_key；
    // codex-oauth → codex_oauth_token；codex-pat → codex_pat_key（后端同步校验）。
    // Use effectiveSelCt (fail-closed) so delayed template query does not bypass validation
    if (!view.name.trim() || !view.template_id) return
    if (isSelUnresolved) return // fail-closed: do not submit while unresolved
    // 判据读草稿不读视图：缺席合法（创建取服务端缺省）；有值必须是 ≥1 的整数
    // （契约不接受 null/0，service.go:917）。空串/0/非法小数一律禁用保存。
    if (maxConcurrencyInvalid) return
    if (parseMultiplier(view.cost_multiplier) === null) return
    const domTrim = (view.cache_domain ?? '').trim()
    if (domTrim !== '' && !validCacheDomain(domTrim)) return
    const ct = effectiveSelCt
    if (ct === 'codex-oauth' && !codexFields.codex_oauth_token.trim()) return
    if (ct === 'codex-pat' && !codexFields.codex_pat_key.trim()) return
    // 只有静态 key 类型要求 upstream_key；codex/bps 的凭据在 account_ext，
    // 账号行必须为空（BPS 非空会被 service 拒绝）。判据与按钮完全一致。
    if (usesStaticKeyCt(ct) && !view.upstream_key.trim()) return
    // BPS / SIWC 账号只能由登录流程创建（service 拒绝通用 create）。
    if (!editing && (isBpsCt(ct) || isSIWCCredentialType(ct))) return
    save.mutate()
  }

  // —— 扩展配置（codex-oauth/codex-pat 模板；GET 404 = 无 ext 行 → 空表单，credential_type 预填模板类型） ——
  const [extTarget, setExtTarget] = useState<AccountView | null>(null)
  const [extForm, setExtForm] = useState({ codex_oauth_token: '', codex_oauth_refresh_token: '', codex_oauth_expires_at: '', codex_pat_key: '', codex_email: '', codex_account_id: '' })
  const extQ = useQuery({
    queryKey: ['account-ext', extTarget?.ID],
    queryFn: async () => {
      try {
        return await api.getAccountExt(extTarget!.ID!)
      } catch (e) {
        if (e instanceof ApiError && e.status === 404) return null // 无 ext 行 = 空表单（null 是合法数据，undefined 会触发 react-query 数据未定义错误）
        throw e
      }
    },
    enabled: !!extTarget,
  })
  const openExt = (a: AccountView) => {
    setExtTarget(a)
    setExtForm({ codex_oauth_token: '', codex_oauth_refresh_token: '', codex_oauth_expires_at: '', codex_pat_key: '', codex_email: '', codex_account_id: '' })
  }
  // 读回显填充（404/无数据 = 保持空表单）
  useEffect(() => {
    const d = extQ.data
    if (extTarget && !extQ.isLoading && d) {
      setExtForm({
        codex_oauth_token: d.codex_oauth_token ?? '',
        codex_oauth_refresh_token: d.codex_oauth_refresh_token ?? '',
        codex_oauth_expires_at: d.codex_oauth_expires_at ? toLocalDT(d.codex_oauth_expires_at) : '',
        codex_pat_key: d.codex_pat_key ?? '',
        codex_email: d.codex_email ?? '',
        codex_account_id: d.codex_account_id ?? '',
      })
    }
  }, [extTarget, extQ.isLoading, extQ.data])
  const extCredentialType: AccountExt['credential_type'] = extTarget?.Template?.CredentialType === 'codex-pat' ? 'codex-pat' : 'codex-oauth'
  const extSave = useMutation({
    mutationFn: () => {
      const a = extTarget!
      const ct: AccountExt['credential_type'] = extCredentialType
      if (ct === 'codex-oauth' && !extForm.codex_oauth_token.trim()) throw new Error(t('accounts.ext.oauthTokenRequired'))
      const cur = extQ.data
      const body: AccountExt = {
        account_id: a.ID,
        credential_type: ct,
        codex_email: extForm.codex_email.trim() || null,
        // PUT 全列更新：缺省字段按 NULL 落盘
        codex_account_id: codexAccountIdBody(extForm.codex_account_id, cur?.codex_account_id),
        // 类型-列组约束（service 校验）：oauth 只允许 codex_oauth_* 列组；pat 只允许 codex_pat_key（其余置 NULL）
        ...(ct === 'codex-oauth'
          ? {
              codex_oauth_token: extForm.codex_oauth_token.trim() || null,
              codex_oauth_refresh_token: extForm.codex_oauth_refresh_token.trim() || null,
              codex_oauth_expires_at: toRFC3339(extForm.codex_oauth_expires_at) ?? null,
              codex_pat_key: null,
            }
          : {
              codex_pat_key: extForm.codex_pat_key.trim() || null,
              codex_oauth_token: null,
              codex_oauth_refresh_token: null,
              codex_oauth_expires_at: null,
            }),
        // 身份四元组只读展示：回显原对象，防 PUT 全列更新清空（首次写入由 service 自动生成）
        ...(cur?.codex_identity ? { codex_identity: cur.codex_identity } : {}),
      }
      return api.putAccountExt(a.ID!, body)
    },
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['accounts'] })
      setExtTarget(null)
      toast.add({ title: t('accounts.ext.saveSuccess'), type: 'success' })
    },
  })

  const errMsg = (e: unknown) => (e instanceof ApiUnauthorized ? null : (e as Error)?.message)
  const templateName = (a: AccountView) => a.Template?.Name ?? (a.TemplateID ? `#${a.TemplateID}` : '—')
  const selTemplate = templates.find(tp => String(tp.ID) === view.template_id)
  // 有效凭据：编辑未改时以嵌入 Template 为准，仅 ID 变更时查替换模板，未解析时禁用
  const isEditingUnchanged = !!(editing && String(editing.TemplateID) === view.template_id)
  const effectiveSelCt: string | undefined = isEditingUnchanged
    ? (editing!.Template?.CredentialType as string | undefined)
    : (selTemplate?.CredentialType as string | undefined)
  const isSelUnresolved = !!view.template_id && effectiveSelCt == null
  const isSelCodex = isCodexCt(effectiveSelCt) || isSelUnresolved
  // 固定端点类型（codex/bps）：BaseURL 由 SDK 拥有，控件隐藏、保存落 null
  const isSelFixedEndpoint = isCodexCt(effectiveSelCt) || isBpsCt(effectiveSelCt) || isSelUnresolved
  // 模板切换不得跨 BPS / SIWC 边界：两边的账号行结构不同（凭据在 ext 或由登录
  // 流程写入、端点归 SDK），跨边界切换会留下与模板矛盾的 ext 行（批量面已同样
  // 拒绝）。新建走同一判据：BPS/SIWC 只能由登录流程创建，通用新建不提供这些模板。
  const templateChoices = useMemo(() => {
    // 编辑时以「账号真实模板」为准（列表行可能没有内嵌 Template，按 TemplateID 回查）。
    const editingCt = editing
      ? ((editing.Template?.CredentialType as string | undefined) ?? (templates.find(tp => tp.ID === editing.TemplateID)?.CredentialType as string | undefined))
      : undefined
    return templates.filter(tp => isBpsCt(tp.CredentialType) === isBpsCt(editingCt))
      .filter(tp => isSIWCCredentialType(tp.CredentialType) === isSIWCCredentialType(editingCt))
  }, [templates, editing])
  const creatableTemplateCount = useMemo(
    () => templates.filter(tp => !isBpsCt(tp.CredentialType)).filter(tp => !isSIWCCredentialType(tp.CredentialType)).length,
    [templates],
  )
  // 切模板**不碰** base_url 草稿（codex 约束在投影期施加：保存时落 null，
  // 切回非 codex 时输入框仍显示原值，用户没表态就不写）。

  return (
    <div className="space-y-6">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">{t('accounts.title')}</h1>
          <p className="text-sm text-muted-foreground">{t('accounts.subtitle')}</p>
        </div>
        <div className="flex items-center gap-2">
        <Button variant="outline" onClick={() => setLoginOpen(true)} disabled={!hasLoginTemplates} title={!hasLoginTemplates ? t('accounts.login.noTemplate') : undefined}>
          <LogIn /> {t('accounts.login.button')}
        </Button>
        <Button variant="outline" onClick={() => setImportOpen(true)} disabled={templates.length === 0} title={templates.length === 0 ? '无可用模板，请先创建 codex-oauth/pat 模板' : undefined}>
          <Upload /> {t('accounts.import.button')}
        </Button>
        <Button onClick={openCreate} disabled={creatableTemplateCount === 0} title={creatableTemplateCount === 0 ? t('accounts.noTemplate') : undefined}>
          <Plus /> {t('accounts.new')}
        </Button>
        </div>
      </div>

      {/* 必须提示（spec §6.1 L178/L838）：「未分配分组的账号不接流量」——
          新账号默认无分组；无分组账号不入任何快照、对流量是空集 no-op。
          「无需审核」≠「自动可用」：供应商若以为提交即生效会长期零收益。
          管理面在供应商功能关闭时换用不提收益的平台文案（提示本身始终展示）。 */}
      <Alert data-od-id="accounts-ungrouped-notice" className="border-amber-500/30 bg-amber-500/5">
        <AlertDescription className="text-sm">{t(!isSupplierScope && !supplier ? 'accounts.ungroupedNoticePlatform' : 'accounts.ungroupedNotice')}</AlertDescription>
      </Alert>

      <ListToolbar
        name={name}
        onNameChange={changeName}
      >
        {/* template 精确筛选 */}
        <Select
          items={Object.fromEntries([['all', t('accounts.allTemplates')], ...templates.map(tp => [String(tp.ID), tp.Name ?? `#${tp.ID}`])])}
          value={templateId}
          onValueChange={changeTemplate}
        >
          <SelectTrigger size="default" className="w-44 data-[size=default]:h-9" aria-label={t('accounts.filterTemplate')}>
            <SelectValue placeholder={t('accounts.filterTemplate')} />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all" label={t('accounts.allTemplates')}>{t('accounts.allTemplates')}</SelectItem>
            {templates.map(tp => (
              <SelectItem key={tp.ID} value={String(tp.ID)} label={tp.Name ?? `#${tp.ID}`}>{tp.Name ?? `#${tp.ID}`}</SelectItem>
            ))}
          </SelectContent>
        </Select>
        {/* 分组单选（三态：全部分组 / 未分组 / 某分组）——选项与 wire 换算都在
            lib/account-group-filter 纯函数里（sentinel ⇄ 缺席/0/id 的唯一换算点）。 */}
        <Select
          items={groupOptionLabels}
          value={groupIdFilter}
          onValueChange={changeGroupFilter}
        >
          <SelectTrigger size="default" className="w-44 data-[size=default]:h-9" aria-label={t('accounts.groupFilter.label')}>
            <SelectValue placeholder={t('accounts.groupFilter.label')} />
          </SelectTrigger>
          <SelectContent>
            {groupOptions.map(o => (
              <SelectItem key={o.value} value={o.value} label={groupOptionLabels[o.value]}>{groupOptionLabels[o.value]}</SelectItem>
            ))}
          </SelectContent>
        </Select>
        {/* 启停三态筛选（管理面 enabled；与运行时失效 failed_at 无关） */}
        <Select
          items={{ all: t('accounts.state.all'), true: t('accounts.state.enabled'), false: t('accounts.state.disabled') }}
          value={enabledFilter}
          onValueChange={changeEnabled}
        >
          <SelectTrigger size="default" className="w-36 data-[size=default]:h-9" aria-label={t('accounts.filterState')}>
            <SelectValue placeholder={t('accounts.filterState')} />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all" label={t('accounts.state.all')}>{t('accounts.state.all')}</SelectItem>
            <SelectItem value="true" label={t('accounts.state.enabled')}>{t('accounts.state.enabled')}</SelectItem>
            <SelectItem value="false" label={t('accounts.state.disabled')}>{t('accounts.state.disabled')}</SelectItem>
          </SelectContent>
        </Select>
      </ListToolbar>

      {/* 列设置（usage 列开关控制懒加载查询） */}
      <div className="flex justify-end">
        <DropdownMenu>
          <DropdownMenuTrigger render={<Button variant="outline" size="sm"><SlidersHorizontal className="size-4" />{t('accounts.columnSettings')}</Button>} />
          <DropdownMenuContent align="end" className="w-48">
            <DropdownMenuGroup>
              <DropdownMenuLabel>{t('accounts.columnSettings')}</DropdownMenuLabel>
              {ACCOUNTS_HIDDENABLE_COLS.map(key => (
                <DropdownMenuCheckboxItem key={key} checked={isColVisible(key)} onCheckedChange={() => toggleCol(key)}>
                  {t(`accounts.table.${key}`)}
                </DropdownMenuCheckboxItem>
              ))}
            </DropdownMenuGroup>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>

      <BatchBar
        selected={selected}
        onClear={() => setSelected([])}
        onDelete={async () => {
          await batchDelete.mutateAsync(selected)
        }}
        onUpdate={() => new Promise<'cancelled' | 'submitted'>(resolve => {
          batchResolve.current = resolve
          openBatchUpdate()
        })}
      />

      {isError ? (
        <p className="text-sm text-destructive">{t('common.loadFailed', { message: (error as Error).message })}</p>
      ) : isLoading ? (
        <div className="space-y-2">
          {Array.from({ length: 4 }).map((_, i) => <Skeleton key={i} className="h-12" />)}
        </div>
      ) : rows.length === 0 ? (
        <motion.div initial={{ opacity: 0, y: 12 }} animate={{ opacity: 1, y: 0 }} transition={{ duration: 0.25 }}>
          <Card className="flex flex-col items-center gap-2 py-12 text-muted-foreground">
            <Users className="size-10" />
            <p className="font-medium">{hasFilters ? t('accounts.filterEmpty') : t('accounts.emptyTitle')}</p>
            {!hasFilters && <p className="text-sm">{t('accounts.emptyDesc')}</p>}
            {hasFilters ? (
              <Button className="mt-2" variant="outline" onClick={clearFilters}><Filter /> {t('list.reset')}</Button>
            ) : (
              <Button className="mt-2" onClick={openCreate} disabled={templates.length === 0}><Plus /> {t('accounts.new')}</Button>
            )}
          </Card>
        </motion.div>
      ) : (
        <>
          <Card className="bg-transparent border-0 shadow-none backdrop-blur-none p-0 gap-0">
          <ScrollArea className="rounded-[14px] border border-[rgba(19,45,83,0.26)] bg-[color:var(--glass-card-light)] shadow-[inset_0_1px_0_rgba(255,255,255,0.5),0_10px_36px_rgba(19,45,83,0.16)] backdrop-blur-[var(--glass-blur)] dark:bg-[color:var(--glass-card-dark)] dark:shadow-[inset_0_1px_0_rgba(255,255,255,0.07),0_10px_36px_rgba(2,6,14,0.5)] dark:border-[rgba(148,180,220,0.32)]" showHorizontal>
            <Table ref={tableRef} containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none" className="min-w-[1400px]">
              <TableHeader>
                <TableRow>
                  <TableHead className="w-10">
                    <Checkbox
                      checked={allChecked}
                      indeterminate={someChecked && !allChecked}
                      onCheckedChange={c => toggleAll(c === true)}
                    />
                  </TableHead>
                  <SortableHeader field="id" label="ID" active={activeSort === 'id'} order={order} onToggle={onColumnToggle} />
                  {isColVisible('name') && <SortableHeader field="name" label={t('accounts.table.name')} active={activeSort === 'name'} order={order} onToggle={onColumnToggle} />}
                  {isColVisible('template') && <SortableHeader field="template_id" label={t('accounts.table.template')} active={activeSort === 'template_id'} order={order} onToggle={onColumnToggle} />}
                  {isColVisible('state') && <TableHead>{t('accounts.table.state')}</TableHead>}
                  {isColVisible('maxConcurrency') && <SortableHeader field="max_concurrency" label={t('accounts.table.maxConcurrency')} active={activeSort === 'max_concurrency'} order={order} onToggle={onColumnToggle} className="text-right [&_button]:justify-end" />}
                  {isColVisible('curConcurrency') && <TableHead className="text-right">{t('accounts.table.curConcurrency')}</TableHead>}
                  {isColVisible('errRate') && <TableHead className="text-right">{t('accounts.table.errRate')}</TableHead>}
                  {isColVisible('errCount') && <TableHead className="text-right">{t('accounts.table.errCount')}</TableHead>}
                  {isColVisible('costMultiplier') && <TableHead className="text-right">{t('accounts.table.costMultiplier')}</TableHead>}
                  {isColVisible('cacheDomain') && <TableHead>{t('accounts.table.cacheDomain')}</TableHead>}
                  {isColVisible('revision') && <TableHead className="text-right" title={t('accounts.table.revisionHint')}>{t('accounts.table.revision')}</TableHead>}
                  {isColVisible('lastError') && <TableHead>{t('accounts.table.lastError')}</TableHead>}
                  {isColVisible('usage') && <TableHead className="text-center">{t('accounts.table.usage')}</TableHead>}
                  <TableHead className="text-right">{t('accounts.table.actions')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody className="[&_td]:py-3">
                {rows.map(a => (
                  <TableRow key={a.ID} data-state={selected.includes(a.ID!) ? 'selected' : undefined}>
                    <TableCell>
                      <Checkbox checked={selected.includes(a.ID!)} onCheckedChange={() => toggleRow(a.ID!)} />
                    </TableCell>
                    <TableCell className="tabular-nums">{a.ID}</TableCell>
                    {isColVisible('name') && <TableCell className="max-w-32 truncate" title={a.Name}>{a.Name}</TableCell>}
                    {isColVisible('template') && <TableCell className="max-w-32 truncate" title={templateName(a)}>{templateName(a)}</TableCell>}
                    {isColVisible('state') && (
                      <TableCell>
                        <LifecycleBadges a={a} />
                      </TableCell>
                    )}
                    {isColVisible('maxConcurrency') && <TableCell className="text-right tabular-nums">{a.MaxConcurrency ?? 8}</TableCell>}
                    {isColVisible('curConcurrency') && <TableCell className="text-right tabular-nums">{a.concurrency ?? 0}</TableCell>}
                    {isColVisible('errRate') && <TableCell className="text-right tabular-nums">{formatPercent(a.err_rate)}</TableCell>}
                    {isColVisible('errCount') && <TableCell className="text-right tabular-nums">{a.err_count ?? 0}</TableCell>}
                    {isColVisible('costMultiplier') && (
                      <TableCell
                        className="cursor-pointer text-right tabular-nums"
                        title={t('accounts.multiplier.hint')}
                        onClick={() => openMult(a)}
                      >
                        {fmtMult(a.UpstreamCostMultiplier)}
                      </TableCell>
                    )}
                    {isColVisible('cacheDomain') && (
                      <TableCell
                        className="max-w-40 cursor-pointer truncate"
                        title={t('accounts.cacheDomain.hint')}
                        onClick={() => openDomain(a)}
                      >
                        {a.CacheDomain ?? <span className="text-xs text-muted-foreground">{t('accounts.cacheDomain.private')}</span>}
                      </TableCell>
                    )}
                    {isColVisible('revision') && <TableCell className="text-right tabular-nums text-muted-foreground">{a.LifecycleRevision ?? '—'}</TableCell>}
                    {isColVisible('lastError') && (
                      <TableCell className="max-w-40">
                        {a.LastError ? (
                          <Tooltip>
                            <TooltipTrigger render={<span className="block cursor-help truncate text-xs text-muted-foreground" />}>
                              {truncate(a.LastError, 20)}
                            </TooltipTrigger>
                            <TooltipContent>{a.LastError}</TooltipContent>
                          </Tooltip>
                        ) : (
                          <span className="text-xs text-muted-foreground">—</span>
                        )}
                      </TableCell>
                    )}
                    {isColVisible('usage') && (
                      <TableCell
                        className="cursor-pointer text-center"
                        title={t('accounts.usageDetail.hint')}
                        onClick={() => setUsageDetail(a)}
                      >
                        {/* 懒加载蒙版：所属块首载 pending 时 Skeleton 动画盖住，不出占位/空值 */}
                        {blockLoadingById.get(a.ID!) ? (
                          <Skeleton className="mx-auto h-10 w-24" />
                        ) : (
                          <UsageCell item={usageById.get(a.ID!)} />
                        )}
                      </TableCell>
                    )}
                    <TableCell className="text-right">
                      <div className="flex justify-end gap-1">
                        <Button
                          variant="ghost"
                          size="icon-sm"
                          title={a.Enabled === true ? t('accounts.disable') : t('accounts.enable')}
                          aria-label={a.Enabled === true ? t('accounts.disable') : t('accounts.enable')}
                          onClick={() => setEnabled.mutate(a)}
                          disabled={setEnabled.isPending || a.LifecycleRevision == null}
                        >
                          {a.Enabled === true ? <Ban /> : <CircleCheck />}
                        </Button>
                        {/* 恢复入口：终态失效或冷却中都可人工清除（enable 不清失效/冷却）。
                            /recover 会 CAS +1 并清空健康记录（无记录 = READY，账号立即
                            可选，不依赖探针环）；冷却的默认路径是到期自愈，这里是强制
                            干预（会立即重新探测上游）。 */}
                        {(a.FailedAt || isCooling(a.health)) && (
                          <Button
                            variant="ghost"
                            size="icon-sm"
                            title={t('accounts.recover')}
                            aria-label={t('accounts.recover')}
                            onClick={() => recover.mutate(a)}
                            disabled={recover.isPending || a.LifecycleRevision == null}
                          >
                            <RotateCcw />
                          </Button>
                        )}
                        <Button variant="ghost" size="icon-sm" title={t('common.edit')} aria-label={t('common.edit')} onClick={() => openEdit(a)}><Pencil /></Button>
                        <Button variant="ghost" size="icon-sm" className="text-destructive" title={t('common.delete')} aria-label={t('common.delete')} onClick={() => setDeleting(a)}><Trash2 /></Button>
                        <DropdownMenu>
                          <DropdownMenuTrigger render={<Button variant="ghost" size="icon-sm" title={t('accounts.test.menu')} aria-label={t('accounts.test.menu')} />}>
                            <Ellipsis />
                          </DropdownMenuTrigger>
                          <DropdownMenuContent align="end">
                            {/* BPS 也走同一探测入口；目标列表由模板 SupportedFormats 过滤。 */}
                            <DropdownMenuItem onClick={() => setTestTarget(a)}>{t('accounts.test.menu')}</DropdownMenuItem>
                            {isCodexTemplate(a) && <DropdownMenuItem onClick={() => openExt(a)}>{t('accounts.ext.button')}</DropdownMenuItem>}
                          </DropdownMenuContent>
                        </DropdownMenu>
                      </div>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </ScrollArea>
          </Card>
          <Pagination total={data?.total ?? 0} limit={limit} offset={offset} onOffsetChange={setOffset} onLimitChange={changeLimit} />
        </>
      )}

      {/* —— 创建/编辑对话框 —— */}
      <Dialog open={dialogOpen} onOpenChange={setDialogOpen}>
        <DialogContent className="grid-rows-[auto_minmax(0,1fr)_auto] overflow-hidden sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{editing ? t('accounts.editTitle', { id: editing.ID ?? 0 }) : t('accounts.newTitle')}</DialogTitle>
            <DialogDescription>{t('accounts.dialogDesc')}</DialogDescription>
          </DialogHeader>
          <ScrollArea className="min-h-0 gap-3 pr-2">
            <div className="space-y-1.5">
              <Label htmlFor="acc-name">{t('accounts.nameLabel')}</Label>
              <Input id="acc-name" value={view.name} placeholder={t('accounts.namePlaceholder')} onChange={e => update('name', e.target.value)} />
            </div>
            {/* 归属供应商（仅管理面作用域、且供应商功能开启）：把账号分配给供应商的唯一入口
                （spec §6.1 L834）。供应商面不展示（服务端把归属恒定为 JWT 本人）。不渲染时
                草稿里不会出现 supplier_user_id，补丁自然不带该键。 */}
            {!isSupplierScope && supplier && (
              <div className="space-y-1.5">
                <Label htmlFor="acc-owner">{t('accounts.owner.label')}</Label>
                <SupplierPicker
                  id="acc-owner"
                  value={view.supplier_user_id == null ? '' : String(view.supplier_user_id)}
                  onChange={v => (v === '' ? clear('supplier_user_id') : update('supplier_user_id', Number(v)))}
                  placeholder={t('accounts.owner.placeholder')}
                  disabled={draft.supplier_user_id === null}
                  disableInactive
                />
                <p className="text-xs text-muted-foreground">{t('accounts.owner.hint')}</p>
                {editing && (
                  <label className="flex items-center gap-2">
                    <Checkbox
                      checked={draft.supplier_user_id === null}
                      onCheckedChange={c => (c === true ? update('supplier_user_id', null) : clear('supplier_user_id'))}
                    />
                    <span className="text-sm">{t('accounts.owner.clear')}</span>
                  </label>
                )}
              </div>
            )}
            <div className="space-y-1.5">
              <Label>{t('accounts.templateLabel')}</Label>
              {/* 只写模板：base_url 草稿不随模板切换而变（codex 约束在投影期施加，切回不丢值） */}
              <Select
                items={Object.fromEntries(templateChoices.map(tp => [String(tp.ID), tp.Name ?? `#${tp.ID}`]))}
                value={view.template_id || null}
                onValueChange={v => update('template_id', String(v))}
              >
                <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {templateChoices.map(tp => <SelectItem key={tp.ID} value={String(tp.ID)} label={tp.Name ?? `#${tp.ID}`}>{tp.Name ?? `#${tp.ID}`}</SelectItem>)}
                </SelectContent>
              </Select>
              {isCodexExtCt(effectiveSelCt) && (
                <p className="text-xs text-muted-foreground">{t('accounts.ext.credHint')}</p>
              )}
            </div>
            {/* 凭据字段按模板类型分流：codex-oauth → OAuth 列组；codex-pat → PAT Key；
                api_key/responses-special → 上游 Key。codex 凭据保存时链式写入 account_ext */}
            {effectiveSelCt === 'codex-oauth' ? (
              <div className="space-y-3">
                <div className="space-y-1.5">
                  <Label htmlFor="acc-oauth-token">{t('accounts.ext.oauthToken')}</Label>
                  <Input
                    id="acc-oauth-token"
                    type="password"
                    value={codexFields.codex_oauth_token}
                    placeholder={t('accounts.ext.oauthTokenPlaceholder')}
                    onChange={e => setCodexFields(f => ({ ...f, codex_oauth_token: e.target.value }))}
                  />
                </div>
                <div className="space-y-1.5">
                  <Label htmlFor="acc-oauth-refresh">{t('accounts.ext.oauthRefreshToken')}</Label>
                  <Input
                    id="acc-oauth-refresh"
                    type="password"
                    value={codexFields.codex_oauth_refresh_token}
                    placeholder={t('accounts.ext.oauthRefreshPlaceholder')}
                    onChange={e => setCodexFields(f => ({ ...f, codex_oauth_refresh_token: e.target.value }))}
                  />
                </div>
                <div className="space-y-1.5">
                  <Label>{t('accounts.ext.oauthExpiresAt')}</Label>
                  <DateTimePicker
                    id="acc-oauth-expires"
                    value={codexFields.codex_oauth_expires_at}
                    onChange={v => setCodexFields(f => ({ ...f, codex_oauth_expires_at: v }))}
                  />
                </div>
                <div className="space-y-1.5">
                  <Label htmlFor="acc-ext-email">{t('accounts.ext.email')}</Label>
                  <Input
                    id="acc-ext-email"
                    value={codexFields.codex_email}
                    placeholder={t('accounts.ext.emailPlaceholder')}
                    onChange={e => setCodexFields(f => ({ ...f, codex_email: e.target.value }))}
                  />
                </div>
              </div>
            ) : effectiveSelCt === 'codex-pat' ? (
              <div className="space-y-3">
                <div className="space-y-1.5">
                  <Label htmlFor="acc-pat">{t('accounts.ext.patKey')}</Label>
                  <Input
                    id="acc-pat"
                    type="password"
                    value={codexFields.codex_pat_key}
                    placeholder={t('accounts.ext.patKeyPlaceholder')}
                    onChange={e => setCodexFields(f => ({ ...f, codex_pat_key: e.target.value }))}
                  />
                </div>
                <div className="space-y-1.5">
                  <Label htmlFor="acc-ext-email">{t('accounts.ext.email')}</Label>
                  <Input
                    id="acc-ext-email"
                    value={codexFields.codex_email}
                    placeholder={t('accounts.ext.emailPlaceholder')}
                    onChange={e => setCodexFields(f => ({ ...f, codex_email: e.target.value }))}
                  />
                </div>
              </div>
            ) : isSIWCCredentialType(effectiveSelCt) ? (
              <div className="space-y-1.5">
                <Label>{t('accounts.ext.credentialType')}</Label>
                <div className="flex items-center gap-2">
                  {/* 只读徽标：SIWC 凭据由「登录」流程写入账号行，表单里没有任何可编辑
                      的凭据字段（编辑时保留原值，保存不碰 account_ext）。 */}
                  <Badge variant="outline" className="font-mono">SIWC</Badge>
                  <span className="text-xs text-muted-foreground">
                    {editing ? t('accounts.siwcCredentialsHint') : t('accounts.siwcCreateHint')}
                  </span>
                </div>
              </div>
            ) : isBpsCt(effectiveSelCt) ? (
              <p className="text-xs text-muted-foreground">
                {editing ? t('accounts.bpsCredentialsHint') : t('accounts.bpsCreateHint')}
              </p>
            ) : (
              <div className="space-y-1.5">
                <Label htmlFor="acc-key">Upstream Key</Label>
                <Input id="acc-key" type="password" value={view.upstream_key} placeholder="sk-..." onChange={e => update('upstream_key', e.target.value)} />
              </div>
            )}
            {/* codex_account_id 只属于 ext 凭据行（oauth/pat 手填）；SIWC 的账号 id 由
                登录流程从 id_token 取回，不在这里手填。 */}
            {isCodexExtCt(effectiveSelCt) && (
              <div className="space-y-1.5">
                <Label htmlFor="acc-account-id">{t('accounts.ext.accountId')}</Label>
                <Input
                  id="acc-account-id"
                  value={codexFields.codex_account_id}
                  placeholder={t('accounts.ext.accountIdPlaceholder')}
                  onChange={e => setCodexFields(f => ({ ...f, codex_account_id: e.target.value }))}
                />
              </div>
            )}
            {/* Codex 不可配置 BaseURL：控件隐藏，约束在投影期施加（保存时落 null）；
                切回非 codex 时草稿仍在，用户没表态就不写 */}
            {isSelFixedEndpoint ? (
              <p className="text-xs text-muted-foreground">
                {isBpsCt(effectiveSelCt)
                  ? t('accounts.bpsBaseUrlHidden')
                  : isSIWCCredentialType(effectiveSelCt)
                    ? t('accounts.siwcBaseUrlHidden')
                    : t('accounts.baseUrlCodexHidden')}
              </p>
            ) : (
              <div className="space-y-1.5">
                <Label htmlFor="acc-base-url">Base URL</Label>
                <Input
                  id="acc-base-url"
                  value={view.base_url ?? ''}
                  placeholder="https://..."
                  onChange={e => update('base_url', e.target.value === '' ? null : e.target.value)}
                />
                <p className="text-xs text-muted-foreground">{t('accounts.baseUrlHint')}</p>
              </div>
            )}
            {/* 出口代理（spec proxy-pool §7）：选项 = 直连 + 当前调用方可见的代理列表。
                **创建态也必须可选**（proxy_id 是 AccountCreate 的字段，创建面本来就能落）；
                编辑态额外提示回显可能掩盖的绑定。
                **codex 账号同样可选**（v7 已覆盖 codex 面）——此处刻意不按凭据类型置灰。
                未改动（草稿里没有该键）⇒ 请求体不含 proxy_id（buildAccountPatch 是唯一投影）。 */}
            <div className="space-y-1.5">
              <Label>{t('accounts.proxy.label')}</Label>
              <Select
                items={proxyItems}
                value={proxySelectValue(view.proxy)}
                onValueChange={v => update('proxy', parseProxySelectValue(v))}
              >
                <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value={PROXY_DIRECT_VALUE} label={t('accounts.proxy.direct')}>{t('accounts.proxy.direct')}</SelectItem>
                  {Object.entries(proxyItems)
                    .filter(([v]) => v !== PROXY_DIRECT_VALUE && v !== PROXY_UNCHANGED_VALUE)
                    .map(([v, label]) => (
                      <SelectItem key={v} value={v} label={label}>{label}</SelectItem>
                    ))}
                </SelectContent>
              </Select>
              <p className="text-xs text-muted-foreground">{editing ? t('accounts.proxy.hint') : t('accounts.proxy.createHint')}</p>
              {editing && echoMayHideBinding(kind, editing.proxy_id) && (
                <p className="text-xs text-muted-foreground">{t('accounts.proxy.invisibleHint')}</p>
              )}
            </div>
            {/* 生命周期直配（创建/编辑表单）：倍率默认 ×1，缓存域留空 =
                账号私有域。随创建/PATCH 请求体一次落库（编辑态仅变化项才带）；
                列表行内弹窗保留（点击倍率/缓存域单元格）。 */}
            <div className="space-y-1.5 max-w-40">
              <Label htmlFor="acc-max">{t('accounts.maxLabel')}</Label>
              <Input id="acc-max" type="number" min={1} value={view.max_concurrency} onChange={e => update('max_concurrency', e.target.value)} />
              {maxConcurrencyInvalid && (
                <p className="text-sm text-destructive">{t('accounts.maxRequired')}</p>
              )}
            </div>
            <div className="space-y-1.5 max-w-40">
              <Label htmlFor="acc-form-mult">{t('accounts.multiplier.label')}</Label>
              <Input
                id="acc-form-mult"
                type="number"
                min={0}
                max={10}
                step={0.0001}
                value={view.cost_multiplier}
                onChange={e => update('cost_multiplier', e.target.value)}
              />
              <p className="text-xs text-muted-foreground">{t('accounts.multiplier.rangeHint')}</p>
              {view.cost_multiplier.trim() !== '' && parseMultiplier(view.cost_multiplier) === null && (
                <p className="text-sm text-destructive">{t('accounts.multiplier.invalid')}</p>
              )}
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="acc-form-domain">{t('accounts.cacheDomain.label')}</Label>
              <Input
                id="acc-form-domain"
                value={view.cache_domain ?? ''}
                placeholder={t('accounts.cacheDomain.placeholder')}
                onChange={e => update('cache_domain', e.target.value === '' ? null : e.target.value)}
              />
              <p className="text-xs text-muted-foreground">{(view.cache_domain ?? '').trim() === '' ? t('accounts.cacheDomain.currentPrivate') : t('accounts.cacheDomain.currentShared')}</p>
              {(view.cache_domain ?? '').trim() !== '' && !validCacheDomain((view.cache_domain ?? '').trim()) && (
                <p className="text-sm text-destructive">{t('accounts.cacheDomain.invalid')}</p>
              )}
            </div>
            <div className="space-y-1.5">
              <Label>{t('accounts.groupLabel')}</Label>
              <GroupMultiSelect
                groups={groups}
                value={view.group_ids}
                onChange={v => update('group_ids', v)}
                disabled={!!editing && !groupsLoaded}
              />
              <p className="text-xs text-muted-foreground">{t('accounts.groupHint')}</p>
              {editing && groupsEcho.isLoading && (
                <p className="text-xs text-muted-foreground">{t('accounts.groupsLoading')}</p>
              )}
              {editing && groupsEcho.isError && (
                <p className="text-sm text-destructive">{t('accounts.loadGroupsFailed')}</p>
              )}
            </div>
            {save.isError && errMsg(save.error) && (
              <p className="text-sm text-destructive">{errMsg(save.error)}</p>
            )}
          </ScrollArea>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDialogOpen(false)}>{t('common.cancel')}</Button>
            <Button
              onClick={submit}
              disabled={
                save.isPending ||
                !view.name.trim() ||
                !view.template_id ||
                isSelUnresolved ||
                // 判据读草稿：非法最大并发（空串/0/小数）；缺席合法
                maxConcurrencyInvalid ||
                parseMultiplier(view.cost_multiplier) === null ||
                ((view.cache_domain ?? '').trim() !== '' && !validCacheDomain((view.cache_domain ?? '').trim())) ||
                (effectiveSelCt === 'codex-oauth' && !codexFields.codex_oauth_token.trim()) ||
                (effectiveSelCt === 'codex-pat' && !codexFields.codex_pat_key.trim()) ||
                (usesStaticKeyCt(effectiveSelCt) && !view.upstream_key.trim()) ||
                (!editing && isBpsCt(effectiveSelCt)) ||
                // SIWC 账号也只能由登录流程创建（service 拒绝通用 create）。
                (!editing && isSIWCCredentialType(effectiveSelCt)) ||
                // 分组回显未到不再阻塞保存：写入侧「没表态 = 不发键」，不会清空。
                // codex 编辑时 ext 回显未到先禁用保存：echo 行 cur 为 undefined
                // 会使 account id 回退到 null，PUT 全列更新将清空已存值。
                (!!editing && isSelCodex && extEcho.isLoading)
              }
            >
              {save.isPending ? t('common.saving') : editing ? t('common.saveChanges') : t('common.create')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 删除确认（单行） —— */}
      <Dialog open={!!deleting} onOpenChange={o => { if (!o && !remove.isPending) setDeleting(null) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('accounts.deleteTitle')}</DialogTitle>
            <DialogDescription>
              {t('accounts.deleteDesc', { name: deleting?.Name ?? '' })}
            </DialogDescription>
          </DialogHeader>
          {remove.isError && errMsg(remove.error) && (
            <p className="text-sm text-destructive">{errMsg(remove.error)}</p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeleting(null)} disabled={remove.isPending}>{t('common.cancel')}</Button>
            <Button variant="destructive" onClick={() => deleting && remove.mutate(deleting.ID!)} disabled={remove.isPending}>
              {remove.isPending ? t('common.deleting') : t('common.confirmDelete')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 批量更新对话框：AccountConfigPatch 字段子集（缺席 = 保持原值） —— */}
      <Dialog open={batchUpdateOpen} onOpenChange={o => { if (!o) closeBatchUpdate() }}>
        <DialogContent className="grid-rows-[auto_minmax(0,1fr)_auto] overflow-hidden sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{t('accounts.batchUpdateTitle')}</DialogTitle>
            <DialogDescription>{t('accounts.batchUpdateDesc')}</DialogDescription>
          </DialogHeader>
          <ScrollArea className="min-h-0 gap-3 pr-2">
            <div className="space-y-1.5">
              <Label htmlFor="ba-name">{t('accounts.nameLabel')}</Label>
              <Input id="ba-name" value={batchDraft.name ?? ''} placeholder={t('accounts.namePlaceholder')} onChange={e => { const v = e.target.value; if (v === '') clearBatch('name'); else updateBatch('name', v) }} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="ba-key">Upstream Key</Label>
              <Input id="ba-key" type="password" value={batchDraft.upstream_key ?? ''} placeholder="sk-..." disabled={batchHasBps || batchUnresolved} onChange={e => { const v = e.target.value; if (v === '') clearBatch('upstream_key'); else updateBatch('upstream_key', v) }} />
              {(batchHasBps || batchUnresolved) && <p className="text-xs text-muted-foreground">{batchUnresolved && !batchHasBps ? t('accounts.batchUnresolvedKeyDisabled') : t('accounts.batchBpsKeyDisabled')}</p>}
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="ba-base-url">Base URL</Label>
              <Input
                id="ba-base-url"
                value={batchDraft.base_url ?? ''}
                placeholder="https://..."
                disabled={isBatchFixedEndpoint}
                onChange={e => { const v = e.target.value; if (v === '') clearBatch('base_url'); else updateBatch('base_url', v) }}
              />
              <p className="text-xs text-muted-foreground">{isBatchFixedEndpoint ? t('accounts.batchBaseUrlFixedDisabled') : t('accounts.batchBaseUrlHint')}</p>
              <label className="flex cursor-pointer items-center gap-2.5 py-0.5">
                <Checkbox checked={batchDraft.base_url === null} disabled={isBatchFixedEndpoint} onCheckedChange={c => c === true ? updateBatch('base_url', null) : clearBatch('base_url')} />
                <span className="text-sm">{t('accounts.clearBaseUrl')}</span>
              </label>
              {/* 混合/未解析：输入仍可用（草稿要有清除入口），但提交会被 gate 拒绝 */}
              {(batchTplCtx === 'mixed' || batchTplCtx === 'unresolved') && (
                <p className="text-xs text-destructive">{t('accounts.batchBaseUrlBlocked')}</p>
              )}
            </div>
            {/* 批量面携带 AccountConfigPatch 全字段（模板/并发/启停/倍率/缓存域）；
                失效恢复是逐账号 fenced 端点，不在批量面 */}
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label>{t('accounts.templateLabel')}</Label>
                <Select
                  items={Object.fromEntries([['all', t('list.unchanged')], ...batchTemplateChoices.map(tp => [String(tp.ID), tp.Name ?? `#${tp.ID}`])])}
                  value={batchDraft.template_id ?? 'all'}
                  onValueChange={v => v === 'all' ? clearBatch('template_id') : updateBatch('template_id', v)}
                >
                  <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    <SelectItem value="all" label={t('list.unchanged')}>{t('list.unchanged')}</SelectItem>
                    {templates.map(tp => <SelectItem key={tp.ID} value={String(tp.ID)} label={tp.Name ?? `#${tp.ID}`}>{tp.Name ?? `#${tp.ID}`}</SelectItem>)}
                  </SelectContent>
                </Select>
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="ba-max">{t('accounts.maxLabel')}</Label>
                <Input id="ba-max" type="number" min={1} value={batchDraft.max_concurrency ?? ''} placeholder="8" onChange={e => { const v = e.target.value; if (v === '') clearBatch('max_concurrency'); else updateBatch('max_concurrency', v) }} />
              </div>
            </div>
            <div className="space-y-1.5">
              <Label>{t('accounts.batchGroupLabel')}</Label>
              <GroupMultiSelect
                groups={groups}
                value={batchDraft.group_ids ?? []}
                onChange={v => updateBatch('group_ids', v.map(Number))}
                disabled={clearGroupsChecked}
              />
              <p className="text-xs text-muted-foreground">{t('accounts.batchGroupHint')}</p>
              <label className="flex cursor-pointer items-center gap-2.5 py-0.5">
                <Checkbox checked={clearGroupsChecked} onCheckedChange={c => c === true ? updateBatch('group_ids', []) : clearBatch('group_ids')} />
                <span className="text-sm">{t('accounts.batchClearGroups')}</span>
              </label>
            </div>
            {/* 生命周期配置（启停/倍率/缓存域）——同为批量契约字段，留空/不变 = 不修改 */}
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label>{t('accounts.enabledLabel')}</Label>
                <Select
                  items={{ all: t('list.unchanged'), true: t('accounts.state.enabled'), false: t('accounts.state.disabled') }}
                  value={batchDraft.enabled === undefined ? 'all' : String(batchDraft.enabled)}
                  onValueChange={v => v === 'all' ? clearBatch('enabled') : updateBatch('enabled', v === 'true')}
                >
                  <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    <SelectItem value="all" label={t('list.unchanged')}>{t('list.unchanged')}</SelectItem>
                    <SelectItem value="true" label={t('accounts.state.enabled')}>{t('accounts.state.enabled')}</SelectItem>
                    <SelectItem value="false" label={t('accounts.state.disabled')}>{t('accounts.state.disabled')}</SelectItem>
                  </SelectContent>
                </Select>
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="ba-mult">{t('accounts.multiplier.label')}</Label>
                <Input id="ba-mult" type="number" min={0} max={10} step="0.0001" value={batchDraft.cost_multiplier ?? ''} placeholder={t('list.unchanged')} onChange={e => { const v = e.target.value; if (v === '') clearBatch('cost_multiplier'); else updateBatch('cost_multiplier', v) }} />
              </div>
            </div>
            <div className="space-y-1.5">
              <Label>{t('accounts.proxy.label')}</Label>
              {/* 批量三态：默认「不变」（不发键）；直连 ⇒ proxy_id: null；具体代理 ⇒ 该 id。
                  不把「读面回显 null」当成要解绑（那是逐账号的语义，批量面拿不到回显）。 */}
              <Select
                items={proxyItems}
                value={batchDraft.proxy === undefined ? PROXY_UNCHANGED_VALUE : proxySelectValue(batchDraft.proxy)}
                onValueChange={v => { const sel = parseBatchProxyValue(v); if (sel === null) clearBatch('proxy'); else updateBatch('proxy', sel) }}
              >
                <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value={PROXY_UNCHANGED_VALUE} label={t('accounts.proxy.unchanged')}>{t('accounts.proxy.unchanged')}</SelectItem>
                  <SelectItem value={PROXY_DIRECT_VALUE} label={t('accounts.proxy.direct')}>{t('accounts.proxy.direct')}</SelectItem>
                  {Object.entries(proxyItems)
                    .filter(([v]) => v !== PROXY_DIRECT_VALUE && v !== PROXY_UNCHANGED_VALUE)
                    .map(([v, label]) => (
                      <SelectItem key={v} value={v} label={label}>{label}</SelectItem>
                    ))}
                </SelectContent>
              </Select>
              <p className="text-xs text-muted-foreground">{t('accounts.proxy.batchHint')}</p>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="ba-domain">{t('accounts.cacheDomain.label')}</Label>
              <Input id="ba-domain" value={batchDraft.cache_domain ?? ''} disabled={batchDraft.cache_domain === null} placeholder={t('accounts.cacheDomain.placeholder')} onChange={e => { const v = e.target.value; if (v === '') clearBatch('cache_domain'); else updateBatch('cache_domain', v) }} />
              <label className="flex cursor-pointer items-center gap-2.5 py-0.5">
                <Checkbox checked={batchDraft.cache_domain === null} onCheckedChange={c => c === true ? updateBatch('cache_domain', null) : clearBatch('cache_domain')} />
                <span className="text-sm">{t('accounts.batchClearCacheDomain')}</span>
              </label>
            </div>
            {batchErr && <p className="text-sm text-destructive">{batchErr}</p>}
            {batchUpdate.isError && errMsg(batchUpdate.error) && (
              <p className="text-sm text-destructive">{errMsg(batchUpdate.error)}</p>
            )}
          </ScrollArea>
          <DialogFooter>
            <Button variant="outline" onClick={() => closeBatchUpdate()} disabled={batchUpdate.isPending}>{t('common.cancel')}</Button>
            <Button onClick={submitBatchUpdate} disabled={batchUpdate.isPending}>
              {batchUpdate.isPending ? t('common.saving') : t('list.batchUpdate')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <AccountTestDialog account={testTarget} onOpenChange={open => { if (!open) setTestTarget(null) }} />

      {/* —— 扩展配置（codex 生态账号；credential_type 分流 codex_oauth_* 列组 / codex_pat_key；身份四元组只读） —— */}
      <Dialog open={!!extTarget} onOpenChange={o => { if (!o && !extSave.isPending) setExtTarget(null) }}>
        <DialogContent className="grid-rows-[auto_minmax(0,1fr)_auto] overflow-hidden sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{t('accounts.ext.title', { id: extTarget?.ID ?? 0 })}</DialogTitle>
            <DialogDescription>{t('accounts.ext.desc')}</DialogDescription>
          </DialogHeader>
          <ScrollArea className="min-h-0 gap-3 pr-2">
            <div className="space-y-1.5">
              <Label>{t('accounts.ext.credentialType')}</Label>
              <Badge variant="outline" className="font-mono">{extQ.data?.credential_type ?? extCredentialType}</Badge>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="acc-ext-email">{t('accounts.ext.email')}</Label>
              <Input
                id="acc-ext-email"
                value={extForm.codex_email}
                placeholder={t('accounts.ext.emailPlaceholder')}
                onChange={e => setExtForm(f => ({ ...f, codex_email: e.target.value }))}
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="acc-ext-account-id">{t('accounts.ext.accountId')}</Label>
              <Input
                id="acc-ext-account-id"
                value={extForm.codex_account_id}
                placeholder={t('accounts.ext.accountIdPlaceholder')}
                onChange={e => setExtForm(f => ({ ...f, codex_account_id: e.target.value }))}
              />
            </div>
            {extCredentialType === 'codex-oauth' ? (
              <>
                <div className="space-y-1.5">
                  <Label htmlFor="acc-ext-oauth-token">{t('accounts.ext.oauthToken')}</Label>
                  <Input
                    id="acc-ext-oauth-token"
                    type="password"
                    value={extForm.codex_oauth_token}
                    onChange={e => setExtForm(f => ({ ...f, codex_oauth_token: e.target.value }))}
                  />
                  <p className="text-xs text-muted-foreground">{t('accounts.ext.oauthTokenRequired')}</p>
                </div>
                <div className="space-y-1.5">
                  <Label htmlFor="acc-ext-oauth-refresh">{t('accounts.ext.oauthRefreshToken')}</Label>
                  <Input
                    id="acc-ext-oauth-refresh"
                    type="password"
                    value={extForm.codex_oauth_refresh_token}
                    onChange={e => setExtForm(f => ({ ...f, codex_oauth_refresh_token: e.target.value }))}
                  />
                </div>
                <div className="space-y-1.5">
                  <Label>{t('accounts.ext.oauthExpiresAt')}</Label>
                  <DateTimePicker
                    id="acc-ext-oauth-expires"
                    value={extForm.codex_oauth_expires_at}
                    onChange={v => setExtForm(f => ({ ...f, codex_oauth_expires_at: v }))}
                  />
                </div>
              </>
            ) : (
              <div className="space-y-1.5">
                <Label htmlFor="acc-ext-pat">{t('accounts.ext.patKey')}</Label>
                <Input
                  id="acc-ext-pat"
                  type="password"
                  value={extForm.codex_pat_key}
                  onChange={e => setExtForm(f => ({ ...f, codex_pat_key: e.target.value }))}
                />
              </div>
            )}
            {/* 持久身份：只读展示（首次写入自动生成——不提供编辑） */}
            <div className="space-y-1">
              <p className="text-xs text-muted-foreground">{t('accounts.ext.identityNote')}</p>
              <div className="space-y-0.5 font-mono text-xs text-muted-foreground">
                <p>{t('accounts.ext.installationId')}: {extQ.data?.codex_identity?.installation_id ?? '—'}</p>
              </div>
            </div>
            {extQ.isError && (
              <p className="text-sm text-destructive">{t('accounts.ext.loadFailed', { message: (extQ.error as Error).message })}</p>
            )}
            {extSave.isError && errMsg(extSave.error) && (
              <p className="text-sm text-destructive">{errMsg(extSave.error)}</p>
            )}
          </ScrollArea>
          <DialogFooter>
            <Button variant="outline" onClick={() => setExtTarget(null)} disabled={extSave.isPending}>{t('common.cancel')}</Button>
            <Button
              onClick={() => extSave.mutate()}
              disabled={extSave.isPending || extQ.isLoading || (extCredentialType === 'codex-oauth' && !extForm.codex_oauth_token.trim())}
            >
              {extSave.isPending ? t('common.saving') : t('common.save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 用量明细弹窗：汇总 = usage_logs 实时全窗；分桶 = stats-agg 离线
          聚合（watermark 滞后）——末桶（进行中部分桶）被「当前」尾窗补行原位替代；
          弹窗内数据不轮询（打开时点快照，切换范围手动刷新） —— */}
      <Dialog open={!!usageDetail} onOpenChange={o => { if (!o) setUsageDetail(null) }}>
        <DialogContent className="flex max-h-[85vh] w-[calc(100vw-2rem)] flex-col overflow-hidden p-0 sm:max-w-2xl">
          <DialogHeader className="shrink-0 px-6 pt-6">
            <DialogTitle>{t('accounts.usageDetail.title', { name: usageDetail?.Name ?? '—', id: usageDetail?.ID ?? 0 })}</DialogTitle>
            <DialogDescription>{t(asPlainKey(`accounts.usageDetail.range.${activeKey}`))}</DialogDescription>
          </DialogHeader>
          <ScrollArea className="min-h-0 flex-1 px-6 py-4">
            <div className="space-y-4">
            {/* —— 探测条件投影（spec probe-conditions §4.2）：两个数据源并列展示 ——
                `items` = 批末同步的条件行（每个 type 至多一行），`labels` = 现算派生
                标签。两者允许在 ≤1 个 interval 内不一致，所以不在这里做对账/告警。
                label 一律 `key=value` 渲染：这里全部是**命中态**，所以统一给高亮边框，
                没有任何 label 独占颜色或措辞。 */}
            {!isSupplierScope && (
              <div className="space-y-2 rounded-lg border p-3">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <p className="text-sm font-medium">{t('probeConditions.title')}</p>
                  <div className="flex flex-wrap items-center gap-1">
                    {labelEntries(conditionsQ.data?.labels).map(entry => (
                      <Badge
                        key={entry.key}
                        variant="outline"
                        className="border-foreground/40 font-mono text-[10px]"
                        title={`${entry.key}=${entry.value}`}
                      >
                        {entry.key}={entry.value}
                      </Badge>
                    ))}
                  </div>
                </div>
                {conditionsQ.isError ? (
                  <p className="text-xs text-destructive">{t('common.loadFailed', { message: (conditionsQ.error as Error).message })}</p>
                ) : conditionsQ.isPending ? (
                  <Skeleton className="h-10 w-full" />
                ) : (conditionsQ.data?.items ?? []).length === 0 ? (
                  <p className="text-xs text-muted-foreground">{t('probeConditions.empty')}</p>
                ) : (
                  <div className="space-y-1">
                    {(conditionsQ.data?.items ?? []).map(item => {
                      const observed = relativeAge(item.observed_at)
                      const transitioned = relativeAge(item.last_transition_at)
                      return (
                        <div key={item.type} className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs">
                          <span className="font-medium">{t(CONDITION_TYPE_LABEL_KEY[item.type])}</span>
                          <span className={cn('font-medium', conditionStatusClass(item.status))}>
                            {t(CONDITION_STATUS_LABEL_KEY[item.status])}
                          </span>
                          {item.reason && <span className="font-mono text-muted-foreground">{item.reason}</span>}
                          <span className="text-muted-foreground" title={formatDateTime(item.observed_at)}>
                            {t('probeConditions.observedAt')}: {observed ? t(RELATIVE_AGE_LABEL_KEY[observed.unit], { count: observed.count }) : t('probeConditions.never')}
                          </span>
                          <span className="text-muted-foreground" title={formatDateTime(item.last_transition_at)}>
                            {t('probeConditions.lastTransitionAt')}: {transitioned ? t(RELATIVE_AGE_LABEL_KEY[transitioned.unit], { count: transitioned.count }) : t('probeConditions.never')}
                          </span>
                        </div>
                      )
                    })}
                  </div>
                )}
                <p className="text-xs text-muted-foreground">{t('probeConditions.snapshotHint')}</p>
              </div>
            )}
            <div className="flex justify-end">
              <Select
                items={Object.fromEntries(offeredRanges.map(r => [r.key, t(`accounts.usageDetail.range.${r.key}`)]))}
                value={activeKey}
                onValueChange={setRangeKey}
              >
                <SelectTrigger size="sm" className="w-36"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {offeredRanges.map(r => (
                    <SelectItem key={r.key} value={r.key} label={t(`accounts.usageDetail.range.${r.key}`)}>
                      {t(`accounts.usageDetail.range.${r.key}`)}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            {/* 汇总卡片（A/U 金额口径与单元格一致：≥$0.01 两位、更小四位，0 → $0.00） */}
            {detailQ.isError ? (
              <div>
                <p className="text-sm text-destructive">{t('common.loadFailed', { message: (detailQ.error as Error).message })}</p>
                <StatsWindowNotice error={detailQ.error} />
              </div>
            ) : detailQ.isPending ? (
              <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
                {Array.from({ length: 4 }).map((_, i) => <Skeleton key={i} className="h-20" />)}
              </div>
            ) : (
              <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
                <UsageSummary label={t('accounts.usageDetail.rawCost')} value={formatUSD(detailQ.data?.items?.[0]?.gateway?.raw_cost_usd)} />
                <UsageSummary label={t('accounts.usageDetail.cost')} value={formatUSD(detailQ.data?.items?.[0]?.gateway?.cost_usd)} />
                <UsageSummary label={t('accounts.usageDetail.requests')} value={String(detailQ.data?.items?.[0]?.gateway?.requests ?? 0)} />
                <UsageSummary label={t('accounts.usageDetail.tokens')} value={fmtTokens(detailQ.data?.items?.[0]?.gateway?.total_tokens ?? 0)} />
              </div>
            )}
            {/* 分桶表：A 列来自 raw_cost_usd（与汇总同口径）；末桶被尾窗行原位替代；
                尾窗失败 → 恢复完整 buckets 渲染（末桶保留）+ 错误行提示（O 级裁决） */}
            {statsQ.isError ? (
              <div>
                <p className="text-sm text-destructive">{t('common.loadFailed', { message: (statsQ.error as Error).message })}</p>
                <StatsWindowNotice error={statsQ.error} />
              </div>
            ) : statsQ.isPending ? (
              <div className="space-y-2">
                {Array.from({ length: 4 }).map((_, i) => <Skeleton key={i} className="h-9" />)}
              </div>
            ) : statsBuckets.length === 0 ? (
              <p className="py-8 text-center text-sm text-muted-foreground">{t('accounts.usageDetail.empty')}</p>
            ) : (
              <ScrollArea className="max-h-80 rounded-lg border" showHorizontal>
                <Table containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none" className="min-w-[720px]">
                  <TableHeader>
                    <TableRow>
                      <TableHead>{t('accounts.usageDetail.col.time')}</TableHead>
                      <TableHead className="text-right">{t('accounts.usageDetail.rawCost')}</TableHead>
                      <TableHead className="text-right">{t('accounts.usageDetail.col.cost')}</TableHead>
                      <TableHead className="text-right">{t('accounts.usageDetail.col.requests')}</TableHead>
                      <TableHead className="text-right">{t('accounts.usageDetail.col.errors')}</TableHead>
                      <TableHead className="text-right">{t('accounts.usageDetail.col.input')}</TableHead>
                      <TableHead className="text-right">{t('accounts.usageDetail.col.output')}</TableHead>
                      <TableHead className="text-right">{t('accounts.usageDetail.col.cacheRead')}</TableHead>
                      <TableHead className="text-right">{t('accounts.usageDetail.col.cacheWrite')}</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody className="[&_td]:py-2.5">
                    {shownBuckets.map((b, i) => (
                      <TableRow key={b.BucketTime ?? i}>
                        <TableCell className="whitespace-nowrap tabular-nums">{fmtBucketTime(b.BucketTime, granularity)}</TableCell>
                        <TableCell className="text-right tabular-nums">{formatUSD(b.RawCost)}</TableCell>
                        <TableCell className="text-right tabular-nums">{formatUSD(b.Cost)}</TableCell>
                        <TableCell className="text-right tabular-nums">{b.RequestCount ?? 0}</TableCell>
                        <TableCell className="text-right tabular-nums">{b.ErrorCount ?? 0}</TableCell>
                        <TableCell className="text-right tabular-nums">{fmtTokens(b.InputTokens ?? 0)}</TableCell>
                        <TableCell className="text-right tabular-nums">{fmtTokens(b.OutputTokens ?? 0)}</TableCell>
                        <TableCell className="text-right tabular-nums">{fmtTokens(b.CacheReadTokens ?? 0)}</TableCell>
                        <TableCell className="text-right tabular-nums">{fmtTokens(b.CacheCreationTokens ?? 0)}</TableCell>
                      </TableRow>
                    ))}
                    {tailItem && (
                      <TableRow className="text-muted-foreground">
                        <TableCell className="whitespace-nowrap">{t('accounts.usageDetail.current')}</TableCell>
                        <TableCell className="text-right tabular-nums">{formatUSD(tailItem.gateway?.raw_cost_usd)}</TableCell>
                        <TableCell className="text-right tabular-nums">{formatUSD(tailItem.gateway?.cost_usd)}</TableCell>
                        <TableCell className="text-right tabular-nums">{tailItem.gateway?.requests ?? 0}</TableCell>
                        <TableCell className="text-right" colSpan={5}>—</TableCell>
                      </TableRow>
                    )}
                    {tailFailed && (
                      <TableRow>
                        <TableCell colSpan={9} className="text-sm text-destructive">
                          {t('common.loadFailed', { message: (tailQ.error as Error).message })}
                        </TableCell>
                      </TableRow>
                    )}
                  </TableBody>
                </Table>
              </ScrollArea>
            )}
            </div>
          </ScrollArea>
          {/* mx-0 mb-0：本弹窗是 p-0（自管内边距），DialogFooter 默认的 -mx-4 -mb-4 是为
              DialogContent 默认 p-4 抵消用的；不抵消会让页脚比弹窗宽 32px，被 overflow-hidden 裁掉两侧 */}
          <DialogFooter className="mx-0 mb-0 shrink-0 rounded-b-[14px] border-t bg-muted/10 px-6 py-5">
            <Button variant="outline" onClick={() => setUsageDetail(null)}>{t('common.cancel')}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
      {/* —— 采购成本倍率（账号配置唯一写面 PATCH /accounts/{id} 的 upstream_cost_multiplier；
          正常值 ×0–×10，UI 边界校验镜像后端 bp 换算；陈旧前置条件 → 提示重读重试） —— */}
      <Dialog open={!!multTarget} onOpenChange={o => { if (!o && !multSave.isPending) setMultTarget(null) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('accounts.multiplier.title', { name: multTarget?.Name ?? '—', id: multTarget?.ID ?? 0 })}</DialogTitle>
            <DialogDescription>{t('accounts.multiplier.desc')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-1.5">
            <Label htmlFor="acc-mult">{t('accounts.multiplier.label')}</Label>
            <Input
              id="acc-mult"
              type="number"
              min={0}
              max={10}
              step={0.0001}
              value={multValue}
              onChange={e => setMultValue(e.target.value)}
            />
            <p className="text-xs text-muted-foreground">{t('accounts.multiplier.rangeHint')}</p>
            {multValue.trim() !== '' && parseMultiplier(multValue) === null && (
              <p className="text-sm text-destructive">{t('accounts.multiplier.invalid')}</p>
            )}
            <p className="text-xs text-muted-foreground">{t('accounts.lifecycleRevisionNote', { revision: multTarget?.LifecycleRevision ?? '—' })}</p>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setMultTarget(null)} disabled={multSave.isPending}>{t('common.cancel')}</Button>
            <Button
              onClick={() => multTarget && multSave.mutate({ id: multTarget.ID!, multiplier: parseMultiplier(multValue)!, expectedRevision: multTarget.LifecycleRevision ?? 0 })}
              disabled={multSave.isPending || parseMultiplier(multValue) === null || multTarget?.LifecycleRevision == null}
            >
              {multSave.isPending ? t('common.saving') : t('common.save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 缓存域（账号配置唯一写面 PATCH /accounts/{id} 的 cache_domain；
          空 → null = 清空回账号私有域，不走空串） —— */}
      <Dialog open={!!domainTarget} onOpenChange={o => { if (!o && !domainSave.isPending) setDomainTarget(null) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('accounts.cacheDomain.title', { name: domainTarget?.Name ?? '—', id: domainTarget?.ID ?? 0 })}</DialogTitle>
            <DialogDescription>{t('accounts.cacheDomain.desc')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-1.5">
            <Label htmlFor="acc-domain">{t('accounts.cacheDomain.label')}</Label>
            <Input
              id="acc-domain"
              value={domainValue}
              placeholder={t('accounts.cacheDomain.placeholder')}
              onChange={e => setDomainValue(e.target.value)}
            />
            <p className="text-xs text-muted-foreground">{domainValue.trim() === '' ? t('accounts.cacheDomain.currentPrivate') : t('accounts.cacheDomain.currentShared')}</p>
            {domainValue.trim() !== '' && !validCacheDomain(domainValue.trim()) && (
              <p className="text-sm text-destructive">{t('accounts.cacheDomain.invalid')}</p>
            )}
            <p className="text-xs text-muted-foreground">{t('accounts.lifecycleRevisionNote', { revision: domainTarget?.LifecycleRevision ?? '—' })}</p>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDomainTarget(null)} disabled={domainSave.isPending}>{t('common.cancel')}</Button>
            <Button
              onClick={() => domainTarget && domainSave.mutate({ id: domainTarget.ID!, cacheDomain: domainValue.trim() || null, expectedRevision: domainTarget.LifecycleRevision ?? 0 })}
              disabled={domainSave.isPending || domainTarget?.LifecycleRevision == null || (domainValue.trim() !== '' && !validCacheDomain(domainValue.trim()))}
            >
              {domainSave.isPending ? t('common.saving') : t('common.save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
      <CodexLoginDialog
        open={loginOpen}
        onOpenChange={setLoginOpen}
        templates={templates}
        groups={groups}
        proxies={proxiesQ.data?.rows ?? []}
        onDone={() => qc.invalidateQueries({ queryKey: ['accounts'] })}
      />
      <CodexImportDialog
        open={importOpen}
        onOpenChange={setImportOpen}
        templates={templates}
        groups={groups}
        proxies={proxiesQ.data?.rows ?? []}
        onDone={() => qc.invalidateQueries({ queryKey: ['accounts'] })}
      />
    </div>
  )
}
