// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 展示格式化工具（页面共享，放 components/ 以便与提交范围一致）。
// 后端 err_rate 为比率（0~1），以百分比展示。
export function formatPercent(v?: number): string {
  return v == null ? '—' : `${(v * 100).toFixed(1)}%`
}

export function formatDateTime(iso?: string): string {
  if (!iso) return '—'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return '—'
  return d.toLocaleString('zh-CN', { hour12: false })
}

// formatUTCDate 报表**日桶**的日期格式化（P5 G3：UTC 日界展示）。
//
// 语义分野（有意两套，注释钉住别再"统一"）：
//   - 既有 `/stats` 的桶是**浏览器时区**桶：请求携带 timezone，服务端按该时区聚合、
//     桶时间是绝对时刻 ⇒ 前端用 `new Date(...)` 本地渲染恰一次（见 browserTimeZone）；
//   - 组织报表的日桶是 **UTC 日历日**（后端 `bucket_time AT TIME ZONE 'UTC'` 的日期，
//     `00:00:00Z`）：它不是"某个时刻"，语义就是 UTC 那一天 ⇒ 必须按 UTC 渲染。
//     用浏览器时区格式化会让负偏移时区（如 UTC-5）把 `2026-08-24T00:00:00Z` 显示成
//     `8/23/2026 19:00`——日期错一天。所以这里只输出 `YYYY-MM-DD`（locale 无关、
//     与后端 `::date` 逐字同形），并在表格表头标注「UTC」。
export function formatUTCDate(iso?: string): string {
  if (!iso) return '—'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return '—'
  return d.toISOString().slice(0, 10)
}

// 浏览器 IANA 时区名（request-browser-timezone-stats）：全部统计/概览/账号
// 用量请求统一携带 `timezone` 参数，服务端按该时区聚合分组桶与缺省"当天"
// 日界；返回桶为本地桶起点的绝对时刻，前端用 new Date 浏览器本地渲染恰一次
// （与请求携带时区一致）。普通时刻（日志/冷却/创建时间）本就浏览器本地，
// 语义不变。resolvedOptions().timeZone 在非 IANA 环境可能为 'UTC' 或
// undefined——undefined 时省略参数，服务端回落 UTC（兼容缺省语义）。
export function browserTimeZone(): string | undefined {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || undefined
  } catch {
    return undefined
  }
}

// 冷却剩余时长（增量，2026-08-19）：untilISO → 人类可读剩余。向上取整秒、
// 最小显示 1s（避免 0s 闪烁）；分段：≥24h → "Xd Xh"（10086h → "420d 6h"）、
// ≥1h → "Xh Ym"、≥1m → "Xm Ys"、<1m → "Xs"；整除时零段省略（恰好 24h →
// "1d"）。空值/非法/已过期 → null（调用方不渲染）。不做实时倒计时——列表
// refetchInterval 轮询重算。
export function formatRemaining(untilISO?: string | null): string | null {
  if (!untilISO) return null
  const until = new Date(untilISO)
  if (Number.isNaN(until.getTime())) return null
  const ms = until.getTime() - Date.now()
  if (ms <= 0) return null
  const totalSec = Math.ceil(ms / 1000)
  const d = Math.floor(totalSec / 86400)
  const h = Math.floor((totalSec % 86400) / 3600)
  const m = Math.floor((totalSec % 3600) / 60)
  const s = totalSec % 60
  if (d > 0) return h > 0 ? `${d}d ${h}h` : `${d}d`
  if (h > 0) return m > 0 ? `${h}h ${m}m` : `${h}h`
  if (m > 0) return s > 0 ? `${m}m ${s}s` : `${m}m`
  return `${s}s`
}

// 超长文本截断（title/末尾省略），适合表格单元格。
export function truncate(s: string | undefined | null, n = 16): string {
  if (!s) return '—'
  return s.length > n ? `${s.slice(0, n)}…` : s
}

// datetime-local → RFC3339（本地时区输入 → UTC ISO），非法/空值返回 undefined。
export function toRFC3339(v: string): string | undefined {
  if (!v) return undefined
  const d = new Date(v)
  return Number.isNaN(d.getTime()) ? undefined : d.toISOString()
}

// datetime-local 本地时间补零（YYYY-MM-DDTHH:mm）。
const pad2 = (n: number) => String(n).padStart(2, '0')

// UTC 数值偏移后缀（RFC3339 形态 " UTC+08:00"/" UTC-04:00"，取行绝对时刻的
// 浏览器偏移）。DST fall-back 日同一墙钟小时出现两次（EDT 01:00 与 EST 01:00
// 是两个不同绝对桶），图表 label 必须跨桶唯一（recharts category 轴按 label
// 去重）——统计页仅对重复 label 追加本后缀，唯一 label 保持原样。
export function localOffsetSuffix(d: Date): string {
  const offMin = -d.getTimezoneOffset()
  const abs = Math.abs(offMin)
  return ` UTC${offMin < 0 ? '-' : '+'}${pad2(Math.floor(abs / 60))}:${pad2(abs % 60)}`
}

// 默认日志范围（datetime-local 本地时区字面量；调用方在组件挂载时固定一次，
// 避免渲染期时间漂移；from/to 契约必填）。
//
// 窗口整体后移 1h：`[now + 1h − 24h, now + 1h]`，**跨度恒 24h**（下界由上界派生，
// 不是"只把上界加一小时"）。上界越出此刻是有意的，两个理由：
//  ① 本函数只精确到分钟，上界若取"此刻"会被截断到当前分钟的 :00——最新 ≤60s
//     的记录落在窗口外（表现为"刚发生的那条查不到"）；
//  ② 上界与账号「用量明细」的上界同小时：那边是 [⌈now⌉h − 24h, ⌈now⌉h]，服务端
//     domain.WindowFromDuration 把 now 向上取整到整点。记 now = M + s（M = now 截到
//     分钟，0 ≤ s < 60s），则 to = M + 60min ≥ ⌈now⌉h 恒成立。
// 注意下界同时上移，**不是明细窗口的超集**：from ∈ [⌈now⌉h − 24h, +60min)，即旧形态
// 最早的那 ≤1h 不再入窗——这是整体后移的直接后果。
// 上界落在未来不产生多余行——未来没有记录；服务端 Admit 只校验 from<to，没有
// "上界不得晚于 now"的约束（KindUsageList 的 CostCap=0，跨度不设上限）。
// `nowMs` 仅供测试注入固定时钟（整点/整点+1ms/分钟末这类边界在真实时钟下不可复现）；
// 生产调用点一律不传，行为等价于 `Date.now()`。
export function defaultLogRange(nowMs: number = Date.now()): { from: string; to: string } {
  const to = new Date(nowMs + 3600 * 1000)
  const from = new Date(to.getTime() - 24 * 3600 * 1000)
  const local = (d: Date) =>
    `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}T${pad2(d.getHours())}:${pad2(d.getMinutes())}`
  return { from: local(from), to: local(to) }
}

// 逗号列表截断展示，完整内容放 title。
export function commaList(items: string[] | undefined, max = 3): { text: string; full: string } {
  const full = items?.join(', ') ?? ''
  if (!full) return { text: '—', full: '' }
  const head = items!.slice(0, max).join(', ')
  const text = items!.length > max ? `${head} +${items!.length - max}` : head
  return { text, full }
}

// 金额格式化（毫分）：后端计费以毫分为单位，1 USD = 100,000 毫分。
// 空/0 → null，调用方统一显示 —（未计费路径 Cost 为 0/空，与真实 $0.0000 无法区分，直接省略）。
const MILLI_CENTS_PER_USD = 100_000
function usdText(c?: number | null): string | null {
  if (c == null || c <= 0) return null
  return `$${(c / MILLI_CENTS_PER_USD).toFixed(5)}`
}

// 计费成本：毫分 → USD 字符串，如 $3.25000 / $0.00001（5 位保 1 毫分可见）；空值或 0 显示 —。
export function formatCost(c?: number | null): string {
  return usdText(c) ?? '—'
}

// Key 额度（毫分 int64 ↔ USD 十进制字符串）。API 恒为整数毫分，UI 恒为 USD；
// 转换只走十进制字符串 + 精确整数缩放，原始输入绝不先过 Number()。

// 毫分 → USD 数字串（精确整数运算，无浮点除法）：125000 → "1.25000"。
function quotaUsdDigits(millis: number): string {
  const m = Math.trunc(millis)
  return `${Math.floor(m / MILLI_CENTS_PER_USD)}.${String(m % MILLI_CENTS_PER_USD).padStart(5, '0')}`
}

// 毫分 → USD 展示串：100000 → "$1.00000"、0 → "$0.00000"（额度用量恒要展示，
// 与 formatCost 的"0 显示 —"语义不同）。
export function formatQuotaMillis(millis: number): string {
  return `$${quotaUsdDigits(millis)}`
}

// 毫分 → USD 输入框预填（去尾零）：125000 → "1.25"、100000 → "1"、0 → "0"。
export function quotaMillisToInput(millis: number): string {
  return quotaUsdDigits(millis).replace(/\.?0+$/, '') || '0'
}

// USD 输入 → 毫分整数（int64 契约，JS 安全整数范围内）；非法返回 null（不提交）。
// 只接受非负十进制串、最多 5 位小数；指数记法/Infinity/NaN/负数/空串全拒。
// ≤5 位小数时 ×100000 是精确整数缩放，round-half-up 退化为无损精确乘法——
// 正数不可能舍入为 0；缩放后超 Number.MAX_SAFE_INTEGER 拒绝。
export function parseQuotaUSD(raw: string): number | null {
  const m = /^(\d+)(?:\.(\d{1,5}))?$/.exec(raw.trim())
  if (!m) return null
  const millis = Number(m[1] + (m[2] ?? '').padEnd(5, '0'))
  return Number.isSafeInteger(millis) ? millis : null
}

// USD 金额直接展示（API 已换算的统计面值，如 /stats、/overview 的 Cost/cost_usd）：
// $3.25000；空值或 0 显示 —。与 formatCost（毫分语义）并存——两单位各有明确消费面。
export function formatUSD(c?: number | null): string {
  if (c == null || c <= 0) return '—'
  return `$${c.toFixed(5)}`
}

// 每百万 token 价格：USD/1M tokens 正常值直接展示（API 边界已换算，内部存储毫分），
// 如 3.5 → $3.5000/M；空值显示 —（0 = 免费价，照常展示 $0.0000/M）。
export function formatPricePerMillion(c?: number | null): string {
  return c == null ? '—' : `$${c.toFixed(4)}/M`
}

// 行内 token 紧凑格式：K/M/B 分级（1 位小数去尾零），<1000 原始值。
// 阈值留四舍五入余量（999.95K+ 升 M、999.95M+ 升 B），避免 999999 → "1000K"
// 的进位断裂；只有 K 时大数值（1000K/1234567K）会撑破单元格被裁。
// 大卡内保持千分位原始值（toLocaleString，不改）。
export function fmtTokens(n: number): string {
  const trim = (v: number) => `${v.toFixed(1).replace(/\.0$/, '')}`
  if (n >= 999.95e6) return `${trim(n / 1e9)}B`
  if (n >= 999.95e3) return `${trim(n / 1e6)}M`
  if (n >= 1e3) return `${trim(n / 1e3)}K`
  return String(n)
}

// TTFT 显示格式化：≥1000ms 转秒（2 位小数）；无样本 → '—'。
export function fmtTTFT(value: number): string {
  if (value <= 0) return '—'
  return value >= 1000 ? `${(value / 1000).toFixed(2)} s` : `${value} ms`
}
