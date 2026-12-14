// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 报表窗口天数的**唯一编排**（K17 收敛，spec org-member-selfservice S3.6）：
//
// 三处统计页（管理台组织用量弹窗 / 用户台 owner 用量卡 / 用户台 key 用量卡）此前各写一份
// 「caps → clamp → 每个查询错误回带 clamp」的 effect 副本，并且副本 3 的初值还写死了 30。
// 这里的 `useStatsWindow(seed, caps, ...errors)` 是唯一实现：
//   - 初值 = `seed`（三处统一传 `defaultStatsDays(0)`，= 30 且本身来自 lib/stats-days）；
//   - `caps` 到达 / 上限变化 ⇒ 按 `caps.max_days` 收敛（`clampStatsDays`）；
//   - 任一查询错误回带 `max_days`（K17 错误路径闭环）⇒ 按最紧的那个收敛。
//
// **为什么 `errors` 也接受取值函数**：查询键依赖 `days`（由本 hook 返回），而错误又要回灌
// 本 hook ⇒ 「days 必须先于 query、error 必然晚于 query」构成一个环。取值函数在 effect 内
// 求值（effect 跑在该次渲染的 queries 建立之后），既保持单次 `useStatsWindow(` 调用，也不用
// 在页面里再写一份 effect。直接传错误值（同一渲染内已可读的场景/单测）同样支持。
//
// 纯判据仍全部在 `lib/stats-days.ts`（`statsDaysOptions`/`defaultStatsDays`/`clampStatsDays`/
// `maxDaysFromError`）；本文件只做编排与「多个错误取最紧上限」的纯函数（`node --test` 覆盖，
// 见 `stats-window.test.ts`）。页面不得再直调 `maxDaysFromError(`/`clampStatsDays(`（A8 形状门）。

import { useEffect, useState } from 'react'
import { clampStatsDays, maxDaysFromError } from './stats-days.ts'

// StatsWindowCaps capabilities 的最小结构（只读 max_days；`StatsCapabilities` 结构兼容，
// 故意不 import 生成物类型：本文件要能在 node --test 下裸跑）。
export interface StatsWindowCaps {
  max_days?: number
}

// errorValue 把「错误值」与「取错误值的函数」统一成一个错误值。
// 错误本身不可能是函数（Error / ApiError / 普通对象），函数形态只可能是取值器。
const errorValue = (source: unknown): unknown =>
  typeof source === 'function' ? (source as () => unknown)() : source

// statsWindowErrorMaxDays 从一组查询错误里取**最紧**的正上限（`max_days`）。
//   - 缺失 / 非 400 / `max_days` 非法 ⇒ 跳过（不猜上限）；
//   - 多个错误各自回带时取 min（与原「按序逐个 clamp」的收敛结果一致：上限只会收紧）。
// 返回值 undefined = 没有任何错误给出上限（不收敛，错误照常由页面展示）。
export function statsWindowErrorMaxDays(errors: readonly unknown[]): number | undefined {
  let bound: number | undefined
  for (const source of errors) {
    const maxDays = maxDaysFromError(errorValue(source))
    if (maxDays === undefined) continue
    bound = bound === undefined ? maxDays : Math.min(bound, maxDays)
  }
  return bound
}

// statsWindowDays 一次收敛：先按 capabilities 的 `max_days` clamp，再按错误回带的最紧上限
// clamp。`maxDays <= 0`（caps 未到 / 保留期关闭 = 无上限）⇒ clamp 是恒等（不猜上限）。
export function statsWindowDays(
  current: number,
  maxDays: number,
  errorMaxDays: number | undefined,
): number {
  let days = clampStatsDays(current, maxDays)
  if (errorMaxDays !== undefined) days = clampStatsDays(days, errorMaxDays)
  return days
}

// useStatsWindow 共享的窗口天数状态：返回 `[days, setDays]`，与 `StatsDaysSelect` 的
// `days`/`onChange` 直接对接。
//
// **effect 不写依赖数组**（每次渲染后都收敛一次），这是把「取值函数」用在 effect 内的代价：
// 渲染期绝不能求值 `errors`（取值函数闭包引用的是本组件稍后声明的查询结果，渲染期读会
// 命中 TDZ）；effect 跑在该次渲染的 queries 建立之后，读到的就是最新错误。收敛是幂等的
// （`statsWindowDays` 只收紧、不会放大用户已选的合法档位），同值 setState 由 React 直接
// bail out，不会造成循环渲染。
export function useStatsWindow(
  seed: number,
  caps: StatsWindowCaps | undefined,
  ...errors: readonly unknown[]
): [number, (days: number) => void] {
  const [days, setDays] = useState(seed)
  const maxDays = caps?.max_days ?? 0
  useEffect(() => {
    const errorMaxDays = statsWindowErrorMaxDays(errors)
    setDays(prev => statsWindowDays(prev, maxDays, errorMaxDays))
  })
  return [days, setDays]
}
