// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 订阅运营报表的前端判据（spec subscription-reports §4.5）——**纯函数、无 React、
// 无请求、无路径别名**（`node --test` 直接跑，见 subscription-reports.test.ts）。
//
// 这一层只放三类东西，页面不得各写一份：
//   - **窗口的唯一口径**：候选天数 7/30/90/365 按服务端 `max_days` 截断（上限来自
//     运行时设置 `subscription.report_max_days`，前端**禁止**写死天数——与 K17 同
//     纪律）；缺省 `min(30, max_days)`（`defaultReportDays`）；用户选择与上限变更
//     的收敛（`clampReportDays`）；**单一锚点**的窗口两端（`reportWindowAnchor`，
//     页面必须同时下发 from 与 to）；提交前预检（`validateReportWindow`）；以及
//     400 体回带的 `max_days`（`reportErrorMaxDays`）与上限合并（`tighterReportCap`）。
//     页面只做「调用 + 渲染」（形状门见 `subscription-pages.test.ts`）。
//   - **报表里的换算**：现金流合计、使用率/终止率 bp（分母 0 ⇒ 0，不是 100%/NaN）、
//     USD 展示串（null 显示 —，0 显示 $0）；
//   - **运维告警阈值**：`reclaim_backlog_rows >= 1000`、`issue_lag_seconds > 2 × sweep
//     间隔`。两个阈值是**固定常量**（spec §1.4：不是新 settings 键）；sweep 间隔由
//     调用方从 `getSettings()` 读（缺失 60）。
//
// 金额：API 边界已是 USD `number`（内部 1e-9 USD 单位只在 handler 换算）⇒ 本文件
// **不做**任何 USD↔单位换算（AGENTS.md 的金额纪律）。

// REPORT_WINDOW_CANDIDATES 窗口选择器的候选天数（顺序 = 从短到长）。
export const REPORT_WINDOW_CANDIDATES = [7, 30, 90, 365] as const

// REPORT_DEFAULT_DAYS 缺省窗口天数（与后端缺省 30 天同源；同样被 max_days 截断）。
export const REPORT_DEFAULT_DAYS = 30

// REPORT_MAX_DAYS_FALLBACK 服务端上限未知时的展示上界（= settings 的注册默认值 365）。
// 只在首帧（响应未回）使用；拿到 `window.max_days` 后一律以服务端值为准。
export const REPORT_MAX_DAYS_FALLBACK = 365

// RECLAIM_BACKLOG_ALERT_ROWS 孤儿授信回收积压的告警下限（行）。
export const RECLAIM_BACKLOG_ALERT_ROWS = 1000

// ISSUE_LAG_ALERT_FACTOR 续费积压的告警倍数：`issue_lag_seconds > factor × sweep 间隔`。
export const ISSUE_LAG_ALERT_FACTOR = 2

// REPORT_SWEEP_INTERVAL_FALLBACK 读不到设置时的 sweep 间隔（秒）——与
// `subscription.sweep_interval_seconds` 的注册默认值 60 同源。
export const REPORT_SWEEP_INTERVAL_FALLBACK = 60

// MS_PER_DAY 一天的毫秒数（窗口锚点与跨度校验共用**同一份**常量：两处各写一遍是
// 「窗口差了 1 天」的经典来源）。
export const MS_PER_DAY = 86_400_000

// 只比较已知上限；两者都未知才由页面兜底，避免把注册默认值当成硬上限。
export function tighterReportCap(a: number | null, b: number | null): number | null {
  return a === null || b === null ? a ?? b : Math.min(a, b)
}

// reportDayCap 把外部传入的上限收敛成可用的正整数天数。
//
// 非法值（NaN/0/负数）回落 `REPORT_MAX_DAYS_FALLBACK`：上限是**服务端运行时设置**，
// 前端读到脏值时宁可用注册默认值，也不能把窗口判成 0 天（那会让选择器为空、页面永
// 远 400）。
function reportDayCap(maxDays: number): number {
  return Number.isFinite(maxDays) && maxDays >= 1 ? Math.floor(maxDays) : REPORT_MAX_DAYS_FALLBACK
}

// defaultReportDays 缺省窗口天数 = `min(30, maxDays)`。
//
// 缺省请求必须**永不 400**：`report_max_days` 被配成比 30 小时，缺省窗口跟着缩小
// （与后端 `from = to − min(30d, max_days)` 同一条口径）。
export function defaultReportDays(maxDays: number): number {
  return Math.min(REPORT_DEFAULT_DAYS, reportDayCap(maxDays))
}

// clampReportDays 把「用户选择 / 缺省值」收敛到 `[1, maxDays]`。
//
// 为什么页面必须过这一层：上限来自**运行时设置**（服务端响应回显），用户在下拉里
// 选过的天数会跨越响应保留；上限被调小后旧选择必须被收敛，否则页面会拿一个服务端
// 明确拒绝的窗口去发请求。非有限值（NaN）按缺省处理，不猜用户的意图。
export function clampReportDays(days: number, maxDays: number): number {
  const cap = reportDayCap(maxDays)
  if (!Number.isFinite(days) || days < 1) return defaultReportDays(cap)
  return Math.min(Math.floor(days), cap)
}

// ReportWindow 一次请求的窗口（两个边界都必给）。
export type ReportWindow = { from: Date; to: Date }

// reportWindowAnchor 由**单一锚点**算出窗口两端：`from = to − days 天`。
//
// ⚠ 唯一锚点：`to` 与 `from` 必须来自同一次时钟读取。若分别取 `new Date()`（to）
// 与 `Date.now()`（from），跨度会比 days 多出这段往返的毫秒数——恰好选满
// `max_days` 时必然越过服务端上限（`to - from > maxDays × 24h`）⇒ 400。这是页面
// 「选最大窗口必 400」的根因，所以锚点计算只在这里做一次。
//
// `days` 非法时按缺省天数算（不产生 NaN 日期）。
export function reportWindowAnchor(to: Date, days: number): ReportWindow {
  const toMs = to.getTime()
  const span = (Number.isFinite(days) && days >= 1 ? Math.floor(days) : REPORT_DEFAULT_DAYS) * MS_PER_DAY
  return { from: new Date(toMs - span), to: new Date(toMs) }
}

// reportErrorMaxDays 从 400 错误体里取服务端回带的 `max_days`（K17 的**错误路径**
// 闭环：服务端响应还没到 / 上限刚被调小时，用户仍可能发出超限请求；400 体的
// `max_days` 是这一次请求的权威上限 ⇒ 页面据此收敛选择器）。
//
// 判据是**结构鸭子类型**（`{ maxDays?: unknown }`）而不是 import `ApiError`：本层要
// 能在 `node --test` 下裸跑（client.ts 会拉进浏览器侧的 auth store），且只认可用的
// 正整数——缺失/0/NaN/字符串一律 undefined（不猜上限、不隐藏错误）。
export function reportErrorMaxDays(err: unknown): number | undefined {
  if (err === null || typeof err !== 'object') return undefined
  const v = (err as { maxDays?: unknown }).maxDays
  return typeof v === 'number' && Number.isFinite(v) && v > 0 ? v : undefined
}

// reportWindowOptions 窗口选择器的候选值：只保留 `<= maxDays` 的项。
//
// 上限比最小候选（7）还小时返回 `[maxDays]`（否则下拉为空，用户无法发起任何查询）；
// 上限不是候选值时返回「候选 + 上限」——被截断的候选后面追加 `cap`（例如 maxDays=100
// ⇒ 7/30/90/100）。返回值为升序、去重——选择器的 `Select` 依赖它保持稳定顺序。
export function reportWindowOptions(maxDays: number): number[] {
  const cap = reportDayCap(maxDays)
  const out: number[] = REPORT_WINDOW_CANDIDATES.filter(d => d <= cap)
  if (out.length === 0) return [cap]
  if (!out.includes(cap) && cap <= REPORT_WINDOW_CANDIDATES[REPORT_WINDOW_CANDIDATES.length - 1]) {
    out.push(cap)
  }
  return out
}

// ReportWindowReject 窗口校验的拒绝原因（null = 合法）。
export type ReportWindowReject = 'order' | 'max_days'

// validateReportWindow 前端窗口校验（与后端同口径，仅用于**提交前预检**）：
//
//   - `to` 必须严格晚于 `from`（相等也拒——空窗口没有口径意义）；
//   - 跨度不得超过 `maxDays` 天（服务端上限来自运行时设置；**恰等上限合法**，
//     后端判据是严格的 `> maxDays`）。
//
// 服务端仍是权威：页面据此在发请求前拦一次，避免把注定 400 的窗口发出去；拦下时
// 不发请求（页面显示固定错误文案，不渲染服务端原文）。`reportWindowAnchor` +
// `clampReportDays` 已保证正常情况下这里恒为 null——它守的是「以后有人改动了锚点
// 计算」这类回归。
export function validateReportWindow(from: Date, to: Date, maxDays: number): ReportWindowReject | null {
  const fromMs = from.getTime()
  const toMs = to.getTime()
  if (!Number.isFinite(fromMs) || !Number.isFinite(toMs)) return 'order'
  if (toMs <= fromMs) return 'order'
  const cap = reportDayCap(maxDays)
  return toMs - fromMs > cap * MS_PER_DAY ? 'max_days' : null
}

// cashFlowTotal 现金流合计（= Σ 日桶；报表是只读快照，合计只用于卡片标题）。
// 非有限值按 0 计（服务端给了 null/NaN 时不该把总额算成 NaN 并渲染成 `$NaN`）。
export function cashFlowTotal(buckets: readonly { amount_usd?: number | null }[]): number {
  let total = 0
  for (const b of buckets) {
    const v = b.amount_usd
    if (typeof v === 'number' && Number.isFinite(v)) total += v
  }
  return total
}

// usageRatioBP 使用率的万分数（`used/granted`）：分母 <= 0 ⇒ 0（不是 100%、不是 NaN）。
// 服务端已给 `ratio_bp`；这个函数用于前端自算的校验/局部重算（数据源相同）。
export function usageRatioBP(grantedUSD: number, usedUSD: number): number {
  if (!Number.isFinite(grantedUSD) || !Number.isFinite(usedUSD) || grantedUSD <= 0 || usedUSD <= 0) {
    return 0
  }
  return Math.floor((usedUSD * 10000) / grantedUSD)
}

// churnBP 终止率的万分数：期初分母 <= 0 ⇒ 0（近似口径，见报表 disclaimer 第 4 条）。
export function churnBP(terminated: number, openingBase: number): number {
  if (!Number.isFinite(terminated) || !Number.isFinite(openingBase) || openingBase <= 0 || terminated <= 0) {
    return 0
  }
  return Math.floor((terminated * 10000) / openingBase)
}

// alertReclaimBacklog 孤儿授信积压是否需要红色告警（`>= 1000` 行）。
export function alertReclaimBacklog(rows: number): boolean {
  return Number.isFinite(rows) && rows >= RECLAIM_BACKLOG_ALERT_ROWS
}

// alertIssueLag 续费积压是否需要红色告警（`> 2 × sweep 间隔`，单位秒）。
//
// 间隔非法（<=0/NaN）时用缺省 60：把"读不到设置"当成 0 会让告警恒真（噪声告警
// 等于没有告警）。
export function alertIssueLag(seconds: number, intervalSeconds: number): boolean {
  if (!Number.isFinite(seconds) || seconds <= 0) return false
  const interval =
    Number.isFinite(intervalSeconds) && intervalSeconds > 0 ? intervalSeconds : REPORT_SWEEP_INTERVAL_FALLBACK
  return seconds > ISSUE_LAG_ALERT_FACTOR * interval
}

// sweepIntervalFromSettings 从 `GET /settings` 的行里读 sweep 间隔（秒）。
//
// 缺失/非法 ⇒ 60（spec §1.4 的兜底）。设置行是**生成的契约类型**（PascalCase
// `Key`/`Value`，值恒为字符串）——这里按结构收窄，不 import schema（本层保持可被
// `node --test` 直接跑）。
export function sweepIntervalFromSettings(
  settings: readonly { Key?: string | null; Value?: string | null }[],
): number {
  for (const s of settings) {
    if (s.Key !== 'subscription.sweep_interval_seconds') continue
    const v = Number.parseInt(String(s.Value ?? ''), 10)
    return Number.isFinite(v) && v > 0 ? v : REPORT_SWEEP_INTERVAL_FALLBACK
  }
  return REPORT_SWEEP_INTERVAL_FALLBACK
}

// SubscriptionSweepAlertState 运维页订阅 sweep 告警条的状态（两条布尔 + 原始数值）。
export type SubscriptionSweepAlertState = {
  reclaimBacklog: boolean
  issueLag: boolean
  reclaimRows: number
  issueLagSeconds: number
  intervalSeconds: number
}

// subscriptionSweepAlerts 从 `/ops/workers` 的 worker 列表算订阅 sweep 的告警状态。
//
// 只认 `subscription-sweep` 这一行（worker Name 是稳定标识）；缺行 = 全零（未装配/
// 未启动时不该误报）。stats 是契约自由 schema（unknown）⇒ 取值必须做类型收窄。
export function subscriptionSweepAlerts(
  workers: readonly { name?: string | null; stats?: unknown }[],
  intervalSeconds: number,
): SubscriptionSweepAlertState {
  const interval =
    Number.isFinite(intervalSeconds) && intervalSeconds > 0 ? intervalSeconds : REPORT_SWEEP_INTERVAL_FALLBACK
  const empty: SubscriptionSweepAlertState = {
    reclaimBacklog: false,
    issueLag: false,
    reclaimRows: 0,
    issueLagSeconds: 0,
    intervalSeconds: interval,
  }
  const wk = workers.find(w => w.name === 'subscription-sweep')
  if (!wk || typeof wk.stats !== 'object' || wk.stats === null) return empty
  const stats = wk.stats as Record<string, unknown>
  const num = (v: unknown): number => (typeof v === 'number' && Number.isFinite(v) ? v : 0)
  const reclaimRows = num(stats.reclaim_backlog_rows)
  const issueLagSeconds = num(stats.issue_lag_seconds)
  return {
    reclaimBacklog: alertReclaimBacklog(reclaimRows),
    issueLag: alertIssueLag(issueLagSeconds, interval),
    reclaimRows,
    issueLagSeconds,
    intervalSeconds: interval,
  }
}

// bp → 百分比展示串（`8000` → `80.0%`）。bp 是整数万分数；非法值显示 —。
export function bpText(bp: number | null | undefined): string {
  if (bp === null || bp === undefined || !Number.isFinite(bp)) return '—'
  return `${(bp / 100).toFixed(1)}%`
}

// usdText USD 展示串（9 位小数去尾零，带 `$`）：`0` 显示 `$0`（报表里"零收入"是
// 有意义的事实，不能像 formatUSD 那样折成 —），缺失/NaN 显示 —。
//
// 与 `components/fmt.ts` 的 `fmtUSD` 同一格式；本文件不 import 它是因为 `@/` 路径
// 别名在 `node --test` 下不可解析（本层必须保持可被 node 直接跑）。
export function usdText(v: number | null | undefined): string {
  if (v === null || v === undefined || !Number.isFinite(v)) return '—'
  const fixed = v.toFixed(9).replace(/\.?0+$/, '')
  return `$${fixed === '' || fixed === '-' ? '0' : fixed}`
}
