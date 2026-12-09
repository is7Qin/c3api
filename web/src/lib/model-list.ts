// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 模板模型字段**候选/回填/提交路径的唯一**文本判据层：逗号文本是唯一真值（modelsText /
// format_models[].modelsText / model_mapping[].mapped_model），候选点击、上游勾选、输入框
// 回车/失焦、chip × 都只做「并入/删除 → 规范化 → 回写文本」。这里只放纯文本函数，不认识
// 凭据类型、不发请求、不碰 DOM——静态通道谓词住在 `template-extensions.ts`（单向依赖：
// 那边不 import 本文件）。
//
// 「可提交性」的门（空输入 / 搜索词）不在这里：它是**组件交互态**（`searchOnly`），
// 唯一实现是 `model-list-input.tsx` 的 `pendingText()`。本文件只回答「这批名字并进文本后
// 是什么」。
//
// 「把候选并入/删出用户文本」这个限定不能省：`pages/templates.tsx` 的 `splitList`
// （提交前的模型空间判据）仍是**不去重**的字段拆分（重复项由服务端按集合语义容忍），
// 那是**写面**的另一件事，不属于这里；本文件的去重/规范化只服务模型字段的输入路径。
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
 * 输入框里的「待提交文本」并进列表文本 —— **唯一**的提交判据（回车 / 失焦 / chip × 共用）。
 *
 * - `single`（`model_mapping.mapped_model`）：只留第一个模型名（该字段是单值，`'a, b'`
 *   上 wire 会存成一个不存在的模型名）；没有任何模型名时落成空串。
 * - 其它：append 语义（既有条目在前、新条目按输入顺序接在后面、`', '` 规范化、精确去重）。
 * - 空输入（`''`、`'  '`、`', ,'`）：**逐字节返回原串**（不 trim、不规范化）——用户意图是
 *   放弃，且「没有可提交的新模型」不该改写已有列表。
 */
export function commitModelInput(value: string, input: string, single: boolean): string {
  const incoming = parseModelList(input)
  if (incoming.length === 0) return value
  return single ? (incoming[0] ?? '') : mergeModelList(value, incoming, 'append')
}

/**
 * 从文本里删掉一个条目（chip 的 ×）：`'replace'` 语义 + 规范化（剩余条目仍 `', '`
 * 连接）。条目不存在时**逐字节返回原串**——手抖点错不该顺手把文本重排一遍。
 */
export function removeModel(text: string, model: string): string {
  const models = parseModelList(text)
  const rest = models.filter(m => m !== model)
  if (rest.length === models.length) return text
  return rest.join(', ')
}

/** 折叠阈值：列表最多同时显示这么多个 chip，其余的收进「+N」。 */
export const MODEL_CHIPS_LIMIT = 8

/**
 * chips 的可见窗口：`expanded` 或没超过阈值时全给且 `hidden === 0`（`visible` 是入参
 * **本身**，同一引用、不拷贝）；否则给前 `limit` 个并报告剩余数量。
 *
 * `limit` 缺省 = `MODEL_CHIPS_LIMIT`；显式传值只服务测试（组件不传第三实参）。
 */
export function visibleChips(
  models: readonly string[],
  expanded: boolean,
  limit: number = MODEL_CHIPS_LIMIT,
): { visible: readonly string[]; hidden: number } {
  if (expanded || models.length <= limit) return { visible: models, hidden: 0 }
  return { visible: models.slice(0, limit), hidden: models.length - limit }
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
