// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { cacheHitRate } from './stats-cache.ts'

// 日志「用量明细」耗时列的两个派生指标（spec logs-latency-tps-cache-hit §5）：
// 判据**只在这里**——两个日志页（pages/logs.tsx / pages/user/logs.tsx）只渲染
// `components/log-display.tsx` 的 `LatencyMetricsLine`，格式化只走
// `components/fmt.ts` 的 `fmtTps`/`fmtHitRate`，页面零内联公式（源码形状由
// `lib/log-metrics.test.ts` 的 tripwire 钉住）。
//
// 纯函数（无 React、无请求、无状态）：node --test 直接跑，重复调用幂等。
//
// 入参是两页共用的窄结构：`UsageLog`（管理面）与 `UserUsageLog`（用户面）的同名字段
// 语义相同（跨格式的缓存读/输入口径差异后端已归一），所以这里**不**标任何一页的 schema
// 类型——否则另一页 `tsc -b` 必红——也不做按格式分支。
export type RowFields = {
  LatencyMS?: number | null
  TTFTMS?: number | null
  OutputTokens?: number | null
  InputTokens?: number | null
  CacheReadTokens?: number | null
  CacheCreationTokens?: number | null
}

export type LatencyMetrics = { tps: number | null; hitRate: number | null }

// 生成速率 = 输出 token × 1000 ÷ (总耗时 − TTFT)。
//
// 只在**流式**行取值：`TTFTMS` 非空是唯一前提，历史行/非流式请求的 TTFTMS 为 null ⇒
// 不显示（不用端到端吞吐替代，D1）。`OutputTokens` 是后端归一的输出分量（含
// reasoning/thoughts token，与计费同源），不二次拆分。
//
// 脏值一律 null：任一入参非有限数、或解码窗口 `lat = ttft`/`lat < ttft`（乱序）⇒ 不显示。
// 有限性必须**先**判：`lat = Infinity` 时 `decodeMs` 也是 Infinity，只检查结果
// 有限性会得到 `out × 1000 / Infinity = 0` 这种「看似合理」的假值。
function tpsOf({ TTFTMS, LatencyMS, OutputTokens }: RowFields): number | null {
  if (TTFTMS == null || LatencyMS == null || OutputTokens == null) return null
  if (!Number.isFinite(TTFTMS) || !Number.isFinite(LatencyMS) || !Number.isFinite(OutputTokens)) return null
  if (!(OutputTokens > 0)) return null
  const decodeMs = LatencyMS - TTFTMS
  if (!(decodeMs > 0)) return null
  const tps = (OutputTokens * 1000) / decodeMs
  return Number.isFinite(tps) ? tps : null
}

// 读缓存命中率（**百分点 0–100**）：**复用** `stats-cache.ts` 的 `cacheHitRate`（唯一口径，
// 分母含缓存写），本函数只做「该不该显示」的门，不复制任何公式。
//
// 存在性门：`CacheReadTokens` 存在且 > 0 ∧ `InputTokens` 存在。
//   - `cr = 0`（只有缓存写）⇒ 不显示 0%（D2）；
//   - `it` 缺失**不按 0 代入**：`InputTokens` 落库是净额，按 0 代入会把分母退化成
//     `cr + cc`，`cc = 0` 的行会显示 `100.0%`——比 0% 更误导。
// 脏值门：`v > 0` 才显示。`cacheHitRate` 对脏入参（负 / NaN / Infinity）**整体归零**，
// 而 `cr > 0 ∧ 三分量非负 ⇒ 分母 d > 0 ⇒ 真实值必 > 0`，所以本路径上的 `0` 只可能来自
// 脏值，`v > 0` 就是「干净且非零」的同义词——**不另写一份有限/非负谓词**（那会与唯一
// 实现的口径分叉）。
// `CacheCreationTokens` 缺失按 0 代入是**有意例外**：该字段缺失的语义就是「本行无缓存写」。
function hitRateOf({ InputTokens, CacheReadTokens, CacheCreationTokens }: RowFields): number | null {
  if (CacheReadTokens == null || !(CacheReadTokens > 0) || InputTokens == null) return null
  const v = cacheHitRate(InputTokens, CacheReadTokens, CacheCreationTokens ?? 0)
  return v > 0 ? v : null
}

// 两段各自独立判定：一段为 null 只跳过该段，不影响另一段（命中率不得被 TTFT 门罩住
// ——非流式行同样要显示命中率）。
export function latencyMetrics(row: RowFields): LatencyMetrics {
  return { tps: tpsOf(row), hitRate: hitRateOf(row) }
}
