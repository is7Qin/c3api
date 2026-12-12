// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 「读缓存命中率」的唯一判据——管理台统计页与用户台统计页共用本函数，页面不得内联
// 公式（源码形状由 stats-cache.test.ts 的 tripwire 钉住，数值由同一文件的单测钉住）。
//
// 纯函数（无 React、无请求）：node --test 直接跑。
//
// 分母为什么含 cache_creation：
//   - Anthropic 语义：一次请求的总输入 = `input_tokens` + `cache_creation_input_tokens`
//     + `cache_read_input_tokens`（三者互斥、相加即总额）。
//   - OpenAI 语义：`prompt_tokens` 本身就是总额，`prompt_tokens_details.cached_tokens`
//     （= 我方 `cache_read`）与 cache write（= 我方 `cache_creation`）是它的**子集**。
//   - 我方 `InputTokens` 落库的是**净额**（不含缓存读/写），所以「总输入」必须由三者
//     相加得到：分母只写 `input + cacheRead` 会把缓存写那部分凭空丢掉，把命中率算高。
//
// 值域：`d` 就是三个非负数之和，而 `cacheRead` 只是其中一项 ⇒ `cacheRead / d ≤ 1`，
// 所以结果天然 ≤ 100，不需要再钳一次上界。
//
// 脏入参**整体**归零（不是逐参钳制）：任一入参为负或非有限数（NaN/Infinity）⇒ 0。
// 逐参 `Math.max(0, x)` 会把 `(-10, 5, 0)` 变成 100%——脏数据报「满命中」比报 0 更
// 误导用户，也不该让一个坏分量把整行静默改写成一个看似合理的数。
export function cacheHitRate(input: number, cacheRead: number, cacheCreation: number): number {
  const clean = Number.isFinite(input) && Number.isFinite(cacheRead) && Number.isFinite(cacheCreation)
    && input >= 0 && cacheRead >= 0 && cacheCreation >= 0
  if (!clean) return 0
  const d = input + cacheRead + cacheCreation
  return d <= 0 ? 0 : (cacheRead / d) * 100
}
