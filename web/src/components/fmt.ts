// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 展示格式化工具（页面共享，放 components/ 以便与提交范围一致）。
// 后端 err_rate 为比率（0~1），以百分比展示。
export function formatPercent(v?: number): string {
  return v == null ? '—' : `${(v * 100).toFixed(1)}%`
}

// 分成率已经是百分点，不是比率；显式 0 也要显示。
export function formatSharePercent(value: number): string {
  return `${value.toFixed(2)}%`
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

// —— 金额（最小单位 1e-9 USD）——
//
// 后端计费以「单位」为单位：1 USD = 1,000,000,000 单位（`internal/domain/money.go`
// 的 `MoneyUnitsPerUSD`）。**这个常量是全前端唯一一份**：任何页面都不得再写
// `1e5`/`100000`/`100_000` 之类换算——旧单位是毫分（1e-5 USD），×10000 之后旧字面量
// 会静默把金额算小 10000 倍（余额 $1 显示成 $0.0001），而且不报错。
//
// 显示口径：9 位小数**去尾零**。5 位定点会把 `$6e-7`（1× 下 100 token × $0.0060/M 的
// 真值）抹成 `$0.00000`，这正是本次要修的「小额归零」在前端的一半。
const UNITS_PER_USD = 1_000_000_000
const UNIT_DECIMALS = 9

// 定点小数去尾零（整数位保留；`0.000000600` → `0.0000006`、`3.250000000` → `3.25`）。
const trimZeros = (fixed: string): string => {
  const trimmed = fixed.replace(/\.?0+$/, '')
  return trimmed === '' || trimmed === '-' ? '0' : trimmed
}

// 单位 → USD 数字串（9 位去尾零，不带 `$`）。
export function unitsToUSDText(units: number): string {
  return trimZeros((units / UNITS_PER_USD).toFixed(UNIT_DECIMALS))
}

// USD 金额 → 展示串（9 位去尾零，带 `$`）。*已经*是 USD 的量（API 边界换算过的统计面
// 值、余额变动额）走这里——不要把 USD 浮点再当单位换算一次。
export function fmtUSD(v: number): string {
  return `$${trimZeros(v.toFixed(UNIT_DECIMALS))}`
}

// 计费成本：单位 → USD 串，如 $3.25 / $0.0000006；空值或 0 显示 —（未计费路径 Cost 为
// 0/空，与真实的 $0 无法区分，直接省略）。
export function formatCost(c?: number | null): string {
  if (c == null || c <= 0) return '—'
  return fmtUSD(c / UNITS_PER_USD)
}

// USD 金额直接展示（API 已换算成 USD 的统计面值，如 /stats、/overview 的 Cost/cost_usd）：
// $3.25 / $0.0000006；空值或 0 显示 —。
export function formatUSD(c?: number | null): string {
  if (c == null || c <= 0) return '—'
  return fmtUSD(c)
}

// 单价（单位/1M token 或 单位/单元）→ USD 串：≥$0.01 四位小数，否则六位，均去尾零。
// 管理面与用户面日志页曾各写一份 `millis / 100000`（单位改成 1e-9 后会静默算小
// 10000 倍），唯一实现在这里；`$0` 恒显示为 `$0`（免费价照常展示）。
export function formatUnitPriceUSD(units: number): string {
  const usd = units / UNITS_PER_USD
  if (usd === 0) return '$0'
  return `$${trimZeros(usd >= 0.01 ? usd.toFixed(4) : usd.toFixed(6))}`
}

// 每 M token 单价（**单位**/1M）→ `$0.006/M`（口径同 `formatUnitPriceUSD`：≥$0.01 四位、
// 否则六位，均去尾零）。与 `formatPricePerMillion` 的区别只在入参域：这里收单位，那里收
// 已经是 USD 的 API 值。
export function formatPerMillionPriceUSD(units: number): string {
  return `${formatUnitPriceUSD(units)}/M`
}

// 倍率（正常值 = bp/10000）：`×1`、`×1.5`、`×0.04`、`×0`（最多 4 位小数去尾零）。
// **倍率与最小金额单位无关**——它是万分数 bp 的业务语义，别在这里乘/除 10000。
// 唯一实现：pricing 变体、分组倍率（组选项/分组表单/用户分组）、账号成本倍率、
// 路由候选表共用，避免出现 `×1.0`（把 0.04 显示成 `×0.0`）或多一份四舍五入。
export function fmtMultiplier(m: number | null | undefined): string {
  if (m == null) return ''
  if (Number.isInteger(m)) return `×${m}`
  return `×${trimZeros(m.toFixed(4))}`
}

// 倍率输入的最小非零步长 = 1bp（万分数一格）。与后端 `NormalToMultBPChecked` 同判据：
// `0 < v < 0.0001` 无法用 bp 表示，提交后被 400 拒绝——前端**直接拦**，不做「四舍五入
// 到 0」（那会把用户的 0.00004 静默变成免费）。
export const MIN_MULTIPLIER_STEP = 0.0001
export const MAX_MULTIPLIER = 10

// 倍率输入（表单文本）→ 数字；空串/非法返回 null。判据唯一：
// 允许 0（免费）与 [0.0001, 10]，其余（含 0 < v < 0.0001、>10、非数字）一律 null。
export function parseMultiplierInput(raw: string): number | null {
  const s = raw.trim()
  if (s === '') return null
  const n = Number(s)
  if (!Number.isFinite(n) || n < 0 || n > MAX_MULTIPLIER) return null
  if (n > 0 && n < MIN_MULTIPLIER_STEP) return null
  return n
}

// Key 额度（单位 int64 ↔ USD 十进制字符串）。API 恒为整数单位，UI 恒为 USD；
// 转换只走十进制字符串 + 精确整数缩放，原始输入绝不先过 Number()。

// 单位 → USD 数字串（精确整数运算，无浮点除法）：1250000000 → "1.250000000"。
function quotaUsdDigits(units: number): string {
  const m = Math.trunc(units)
  return `${Math.floor(m / UNITS_PER_USD)}.${String(m % UNITS_PER_USD).padStart(UNIT_DECIMALS, '0')}`
}

// 单位 → USD 展示串：1000000000 → "$1.000000000"、0 → "$0.000000000"（额度用量恒要
// 展示全精度，与 formatCost 的"0 显示 —"语义不同）。
export function formatQuotaMillis(units: number): string {
  return `$${quotaUsdDigits(units)}`
}

// 单位 → USD 输入框预填（去尾零）：1250000000 → "1.25"、1000000000 → "1"、0 → "0"。
export function quotaMillisToInput(units: number): string {
  return trimZeros(quotaUsdDigits(units))
}

// USD 输入 → 单位整数（int64 契约，JS 安全整数范围内）；非法返回 null（不提交）。
// 只接受非负十进制串、最多 9 位小数；指数记法/Infinity/NaN/负数/空串全拒。
// ≤9 位小数时 ×1e9 是精确整数缩放，round-half-up 退化为无损精确乘法——
// 正数不可能舍入为 0；缩放后超 Number.MAX_SAFE_INTEGER 拒绝。
export function parseQuotaUSD(raw: string): number | null {
  const m = /^(\d+)(?:\.(\d{1,9}))?$/.exec(raw.trim())
  if (!m) return null
  const units = Number(m[1] + (m[2] ?? '').padEnd(UNIT_DECIMALS, '0'))
  return Number.isSafeInteger(units) ? units : null
}

// 每百万 token 价格：USD/1M tokens 正常值直接展示（API 边界已换算，内部按 1e-9 USD
// 单位存储），如 3.5 → $3.5/M、0.006 → $0.006/M、6e-7 → $0.0000006/M。
// 口径与其它金额 formatter 一致：**9 位去尾零**（`toFixed(4)` 会把 $6e-7 抹成
// $0.0000）；空值显示 —（0 是免费价，照常展示 $0/M）。
export function formatPricePerMillion(c?: number | null): string {
  return c == null ? '—' : `$${trimZeros(c.toFixed(UNIT_DECIMALS))}/M`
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

// —— 日志耗时列的派生指标（spec logs-latency-tps-cache-hit）——
// 这两个 formatter 是**唯一实现**：判据在 `lib/log-metrics.ts`，页面不得自己 `toFixed`。
//
// 生成速率：1 位小数 + `tok/s`。**非有限/≤0 先判**（判据层已挡，这是防御性兜底）：
// `(Infinity).toFixed(1) === 'Infinity'`，范围判断写在前面会输出 `Infinity tok/s`。
// 下界标记：`0 < v < 0.05` → `<0.1 tok/s`（不显示 `0.0`；阈值取 0.05 是因为
// `toFixed(1)` 从 0.05 起已能显示 `0.1`，再低才需要下界标记，否则 `0.06` 会被误标）。
export function fmtTps(v: number): string {
  if (!Number.isFinite(v) || v <= 0) return '—'
  if (v < 0.05) return '<0.1 tok/s'
  return `${v.toFixed(1)} tok/s`
}

// 读缓存命中率：1 位小数 + `%`，入参是**百分点 0–100**（`cacheHitRate` 的输出域）。
// 与同文件的 `formatPercent` 入参域不同——那是 **0–1 比率**（内部 `×100`）；本函数收的
// 已经是百分点，**禁止**实现成 `formatPercent(v / 100)`：0–100 → 0–1 → ×100 的浮点往返
// 会改舍入（实测 `(0.85).toFixed(1) = '0.8'`，而 `((0.85/100)*100).toFixed(1) = '0.9'`），
// 与统计页 tooltip 的 `${Number(value).toFixed(1)}%` 不是同一个值。直接用 `v.toFixed(1)`。
// 分档与 `fmtTps` 对称：非有限/≤0 → `—`（先判有限性，同上）；`0 < v < 0.05` → `<0.1%`。
export function fmtHitRate(v: number): string {
  if (!Number.isFinite(v) || v <= 0) return '—'
  if (v < 0.05) return '<0.1%'
  return `${v.toFixed(1)}%`
}
