// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 模板模型字段的**唯一**文本判据层：逗号文本是唯一真值（modelsText / format_models[].
// modelsText / model_mapping[].mapped_model），候选点击与上游勾选只做「并入 → 规范化
// → 回写文本」，chips 只是文本的只读投影。这里只放纯文本函数，不认识凭据类型、不发
// 请求、不碰 DOM——静态通道谓词住在 `template-extensions.ts`（单向依赖：那边不 import
// 本文件）。
//
// 为什么必须抽成纯函数：本仓没有组件测试设施（不引入 jsdom/RTL），而解析判据错了会
// **静默改写**运营已经填好的模型名（多余空格、重复项、尾部逗号），页面级测试抓不到。
// 运行：`node --test src/lib/model-list.test.ts`。

/**
 * 模型名数组的规范化：trim、去空串、**保序去重**（第一次出现的顺序就是上游/服务端
 * 给的顺序，不做排序——价格表候选是相关度序，上游目录是升序，都不该被前端重排）。
 *
 * parseModelList 与 mergeModelList 共用这一份，避免「解析去重」与「合并去重」各写一遍
 * 而语义分歧（例如一边区分大小写、另一边不区分）。
 */
function normalizeModelNames(raw: readonly string[]): string[] {
  const out: string[] = []
  const seen = new Set<string>()
  for (const item of raw) {
    const v = item.trim()
    if (!v || seen.has(v)) continue
    seen.add(v)
    out.push(v)
  }
  return out
}

/**
 * 逗号分隔文本 → 模型名数组：trim、去空（含纯空白项与尾部逗号留下的空项）、保序去重。
 *
 * 去重按**精确**字符串比较：`gpt-4o` 与 `GPT-4o` 是两个模型（大小写不同即不同条目），
 * 只有 `filterModelList` 的搜索匹配才忽略大小写。
 */
export function parseModelList(text: string): string[] {
  return normalizeModelNames(text.split(','))
}

/**
 * 把一批模型名并入现有文本，返回规范化后的文本（统一用 `', '` 连接）。
 *
 * - `append`：并集，保序去重（既有条目在前，新条目按 incoming 顺序接在后面）；
 * - `replace`：忽略现有文本，直接用 incoming。
 *
 * 两种模式都过同一份规范化：replace 也要 trim/去重，否则「全选上游目录」会把上游
 * 响应里的重复项（解析侧已去重，但 incoming 也可能来自别处）带进文本。
 */
export function mergeModelList(text: string, incoming: readonly string[], mode: 'append' | 'replace'): string {
  const merged = mode === 'replace' ? incoming : [...parseModelList(text), ...incoming]
  return normalizeModelNames(merged).join(', ')
}

/**
 * 候选/目录的本地过滤：**大小写不敏感**子串匹配，保序（不重排、不打分——排序归服务端）。
 *
 * 空白查询词返回入参本身（同一引用，不做拷贝也无分配）：调用方据此渲染完整列表。
 */
export function filterModelList(models: readonly string[], query: string): readonly string[] {
  const term = query.trim().toLowerCase()
  if (!term) return models
  return models.filter(m => m.toLowerCase().includes(term))
}
