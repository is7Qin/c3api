// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 报表天数选择器的**纯逻辑**（P5，spec K17：「days 上限 = 运行时
// usage.stats_retention_days；前端统计页选择器从 max_days 派生选项；i18n 禁止
// 硬编码天数」）。
//
// 为什么抽成 lib：选项集合与默认值是「配置派生」而不是页面常量——把它放进页面就会
// 出现第二份天数知识（页面常量 + 后端配置），配置调小后前端仍会发超限请求。这里
// 唯一的输入是 capabilities 下发的 max_days，输出永远 ≤ max_days；纯函数可穷举
// （用例在 stats-days.test.ts，CI 的 node --test 跑）。
//
// 语义：max_days <= 0 = 保留期关闭（后端不按天数裁桶）⇒ 无上限；此时给出常用档位
// 但**不承诺**任何上限（后端不会 400）。max_days > 0 时候选项集合 = 常用档位中
// ≤ max_days 的那些 + max_days 本身（保证「最大窗口」永远可选中）。

// STATS_DAYS_PRESETS 常用档位候选（不是上限！只是 UI 希望提供的粒度；真正上限恒为
// capabilities 的 max_days）。每一个候选都必须 ≤ max_days 才会出现在选项里。
const STATS_DAYS_PRESETS = [1, 7, 30, 90, 180] as const

// statsDaysOptions 由运行时 max_days 派生可选天数（升序、去重、恒有元素）。
export function statsDaysOptions(maxDays: number): number[] {
  const out = new Set<number>()
  if (!(maxDays > 0)) {
    for (const d of STATS_DAYS_PRESETS) out.add(d)
    return [...out].sort((a, b) => a - b)
  }
  for (const d of STATS_DAYS_PRESETS) {
    if (d <= maxDays) out.add(d)
  }
  out.add(maxDays)
  return [...out].sort((a, b) => a - b)
}

// defaultStatsDays 默认窗口：30 天与上限取小（缺省请求不该 400；保留期被配成比 30
// 小时缺省跟着缩小）。
export function defaultStatsDays(maxDays: number): number {
  const opts = statsDaysOptions(maxDays)
  if (maxDays > 0 && maxDays < 30) return maxDays
  return opts.includes(30) ? 30 : opts[opts.length - 1]
}

// clampStatsDays 把任意选择收敛到合法档位（错误体回带的 max_days / 上限变更后
// 选择器不残留在非法值）。max_days <= 0 ⇒ 原值（无上限，后端不按天数拒绝）。
export function clampStatsDays(days: number, maxDays: number): number {
  if (!(maxDays > 0)) return days
  if (days > maxDays) return maxDays
  const opts = statsDaysOptions(maxDays)
  if (opts.includes(days)) return days
  return defaultStatsDays(maxDays)
}

// maxDaysFromError 从 400 错误体里取出服务端回带的 `max_days`（K17 闭环的**错误
// 路径**：capabilities 还没到 / 缓存值过期时，用户仍可能发出超限请求；服务端 400 的
// `max_days` 是这一次请求的权威上限 ⇒ 页面据此收敛选择器并把错误如实展示）。
//
// 判据用**结构鸭子类型**（`{ maxDays?: unknown }`）而不是 import `ApiError`：
// 本文件要能在 node --test 下裸跑（client.ts 会拉进浏览器侧的 auth store），
// 且只认「可用的正整数」——缺失/0/NaN 一律 undefined（不猜上限、不隐藏错误）。
export function maxDaysFromError(err: unknown): number | undefined {
  if (err === null || typeof err !== 'object') return undefined
  const v = (err as { maxDays?: unknown }).maxDays
  return typeof v === 'number' && Number.isFinite(v) && v > 0 ? v : undefined
}
