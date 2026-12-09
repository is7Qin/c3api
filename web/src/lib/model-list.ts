// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 模板模型字段**候选/回填路径的唯一**文本判据层：逗号文本是唯一真值（modelsText /
// format_models[].modelsText / model_mapping[].mapped_model），候选点击与上游勾选只做
// 「并入 → 规范化 → 回写文本」，chips 只是文本的只读投影。这里只放纯文本函数，不认识
// 凭据类型、不发请求、不碰 DOM——静态通道谓词住在 `template-extensions.ts`（单向依赖：
// 那边不 import 本文件）。
//
// 「候选/回填」这个限定不能省：`pages/templates.tsx` 的 `splitList`（提交前的模型空间
// 判据）仍是**不去重**的字段拆分（重复项由服务端按集合语义容忍），那是**写面**的另一
// 件事，不属于这里；本文件的去重/规范化只服务「把候选并入用户文本」这条路径。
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
 * 逗号文本切成「已提交前缀 + 未提交片段」：**「未提交片段 = 最后一个逗号之后」这条
 * 规则只在这里**，`pendingModelTerm`（候选搜索词）与 `completeModelName`（点击替换
 * 哪一段）都从它取——两处各写一次 `lastIndexOf` 会让「搜什么」与「换掉哪一段」
 * 分叉（搜的是词 A、替换的是段 B），而且这类分叉在页面上只表现为「点了没反应」。
 *
 * `committed` 含末尾逗号（`'a, b'` → `'a,'`），拼接时既有的 `mergeModelList` 形状
 * 才不变；无逗号时前缀为空串（整串都是未提交片段）。
 */
function splitPending(text: string): { committed: string; term: string } {
  const cut = text.lastIndexOf(',') + 1
  return { committed: text.slice(0, cut), term: text.slice(cut).trim() }
}

/**
 * 未提交片段（最后一段的 trim 结果）：候选搜索的搜索词。
 *
 * 空串 = 没有正在输入的词（空文本、尾部逗号、纯空白），调用方据此不搜不发请求。
 */
export function pendingModelTerm(text: string): string {
  return splitPending(text).term
}

/**
 * 候选项被点中时的文本回写：把**正在输入的那一段**（最后一个逗号之后）替换为选中的
 * 模型名，逗号前已提交的条目原样保留。
 *
 * 为什么必须替换而不是整串 append：候选下拉搜索的是「最后一段」的词（见
 * `ModelListInput` 的 `pendingModelTerm`），用户输入 `gpt-4o, gp` 时点 `gpt-4o-mini`，
 * 整串 append 会得到 `gpt-4o, gp, gpt-4o-mini`——把**没打完的半截词**当成模型名
 * 留在字段里。已提交段与选中值仍走 `mergeModelList` 的 append 语义（保持既有条目、
 * `', '` 规范化、精确去重）：改成 `'replace'` 会清空用户已经填好的模型名。
 */
export function completeModelName(text: string, picked: string): string {
  return mergeModelList(splitPending(text).committed, [picked], 'append')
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
