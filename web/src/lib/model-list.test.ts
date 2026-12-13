// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 模板模型字段的两半守卫：
//   - 判据：`lib/model-list.ts` 的纯文本函数（解析/合并/提交/删除/折叠窗口/过滤）与
//     `lib/template-extensions.ts` 的静态通道谓词——逗号文本是唯一真值，输入框只放
//     「下一个新模型」，回车/失焦/粘贴/点选都只做「并入 → 规范化 → 回写文本」；
//   - 形状：接线真的这么用——输入框只绑 `pending`、可提交性的门只在 `pendingText()`、
//     chip × 与折叠按钮拦 mousedown、`single` 不渲染折叠/清空、上游写入直接落盘、
//     候选搜索词来自 `pending`、`batch` 分支仍是整串文本。
// 两半缺一不可：单测能证明函数判得对，证明不了页面在用它；tripwire 能证明在用，
// 证明不了判据本身。运行：`node --test src/lib/model-list.test.ts`。
//
// 形状断言的写法（见 spec §8 说明）：**先切出元素/函数体再匹配**，每段自检
// `start >= 0 && end > start && end - start < 800`——marker 找不到时 `slice(-1)` ≈ 整个
// 文件，钉子会假绿；也禁止全局宽匹配（`setPending('')` 同时出现在 Enter / 清空 / 粘贴路径，
// 全局 `doesNotMatch` 必然红或被人为放宽）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync, readdirSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import {
  commitModelInput,
  filterModelList,
  mergeModelList,
  MODEL_CHIPS_LIMIT,
  parseModelList,
  removeModel,
  visibleChips,
} from './model-list.ts'
import { canFetchUpstreamModels } from './template-extensions.ts'
import en from '../locales/en.ts'
import zh from '../locales/zh.ts'

describe('parseModelList：逗号文本 → 模型名（trim/去空/保序去重）', () => {
  it('空串与纯空白/纯分隔符 ⇒ 空数组（不留空条目）', () => {
    for (const blank of ['', '   ', '\n\t', ',', ' , ,, ', ' ,  , ']) {
      assert.deepEqual(parseModelList(blank), [], `文本=${JSON.stringify(blank)} 必须解出 0 条`)
    }
  })

  it('尾部逗号与多余分隔符不产生空条目', () => {
    assert.deepEqual(parseModelList('gpt-4o, gpt-4o-mini,'), ['gpt-4o', 'gpt-4o-mini'])
    assert.deepEqual(parseModelList('gpt-4o,,claude-3-opus, ,'), ['gpt-4o', 'claude-3-opus'])
  })

  it('条目两端的空白被去掉，条目内部空白原样保留', () => {
    // 模型名里可以有空格（如带后缀的别名），内部空白不得被折叠。
    assert.deepEqual(parseModelList('  gpt-4o  ,\tclaude 3 opus\n, x'), ['gpt-4o', 'claude 3 opus', 'x'])
  })

  it('重复项只留第一次出现的位置（保序去重，不排序）', () => {
    assert.deepEqual(parseModelList('b, a, b, a, c'), ['b', 'a', 'c'])
    assert.deepEqual(parseModelList('gpt-4o,  gpt-4o ,gpt-4o'), ['gpt-4o'])
  })

  it('大小写不同的同名不合并（精确去重；搜索匹配才是大小写不敏感的）', () => {
    assert.deepEqual(parseModelList('gpt-4o, GPT-4o, gpt-4o'), ['gpt-4o', 'GPT-4o'])
  })
})

describe('mergeModelList：追加是并集、替换是覆盖，输出统一 ", " 连接', () => {
  it('append ⇒ 并集（既有在前、新值按 incoming 顺序接在后面）', () => {
    assert.equal(mergeModelList('a, b', ['b', 'c'], 'append'), 'a, b, c')
    assert.equal(mergeModelList('', ['c', 'a'], 'append'), 'c, a')
  })

  it('append 同时规范化既有文本与 incoming（trim/去空/去重）', () => {
    assert.equal(mergeModelList(' a ,, b ', [' c '], 'append'), 'a, b, c')
    assert.equal(mergeModelList('a', ['b', 'b', ' a ', ''], 'append'), 'a, b')
  })

  it('replace ⇒ 忽略既有文本，直接用 incoming（与 append 的差异在这里）', () => {
    assert.equal(mergeModelList('a, b', ['c'], 'replace'), 'c')
    assert.equal(mergeModelList('a, b', ['c'], 'append'), 'a, b, c')
    assert.equal(mergeModelList('a', [' c ', 'c', ''], 'replace'), 'c')
    assert.equal(mergeModelList('a, b', [], 'replace'), '')
  })

  it('连接符恒为 ", "（回写文本与 chips 的解析可往返）', () => {
    const text = mergeModelList(' a,b ', ['c,d'], 'append')
    assert.equal(text, 'a, b, c,d')
    assert.deepEqual(parseModelList(text), ['a', 'b', 'c', 'd'])
  })
})

// B1：输入 → 新文本（append / single / 空输入原串）
describe('commitModelInput：输入框的待提交文本并进列表文本', () => {
  it('append：既有条目在前，新条目按输入顺序接在后面（", " 规范化）', () => {
    assert.equal(commitModelInput('a, b', 'c,d', false), 'a, b, c, d')
    assert.equal(commitModelInput('', ' c , d ', false), 'c, d')
    assert.equal(commitModelInput('', 'model1,model2', false), 'model1, model2', '粘贴串一次拆成两条')
  })

  it('single：只留第一个（mapped_model 是单值，多值上 wire 就是坏数据）', () => {
    assert.equal(commitModelInput('a', 'b,c', true), 'b')
    assert.equal(commitModelInput('', 'b,c', true), 'b')
    assert.equal(commitModelInput('a', '  b  ', true), 'b')
  })

  it('空输入逐字节保留原串（不 trim、不规范化；string 的「同一引用」不可观测，故钉字节）', () => {
    assert.equal(commitModelInput(' a ,,b ', ' , ', false), ' a ,,b ')
    assert.equal(commitModelInput(' a ,,b ', '', false), ' a ,,b ')
    assert.equal(commitModelInput(' a ,,b ', '   ', false), ' a ,,b ')
    assert.equal(commitModelInput(' a ,,b ', ' , ', true), ' a ,,b ')
    assert.equal(commitModelInput('', '', true), '')
  })
})

// B12：去重幂等（精确比较）
describe('commitModelInput：重复提交不产生重复条目', () => {
  it('已在列表里（逐字符相等）⇒ 逐字节不变', () => {
    assert.equal(commitModelInput('a, b', 'b', false), 'a, b')
    assert.equal(commitModelInput('a, b', 'a,b', false), 'a, b')
  })

  it('部分新 ⇒ 只接新的，顺序按输入', () => {
    assert.equal(commitModelInput('a, b', 'b,c', false), 'a, b, c')
  })

  it('大小写不同是两个模型（与后端/价表同口径）', () => {
    assert.equal(commitModelInput('a, b', 'A', false), 'a, b, A')
    assert.equal(commitModelInput('gpt-4o', 'GPT-4o', false), 'gpt-4o, GPT-4o')
  })

  it('粘贴 a,a 只留一条；粘贴重复的既有条目也不增行', () => {
    assert.equal(commitModelInput('', 'a,a', false), 'a')
    assert.equal(commitModelInput('a', 'a, a', false), 'a')
  })
})

// B2：删一个条目
describe('removeModel：chip × 的文本回写', () => {
  it('删首/中/末项（剩余条目仍 ", " 连接）', () => {
    assert.equal(removeModel('a, b, c', 'a'), 'b, c')
    assert.equal(removeModel('a, b, c', 'b'), 'a, c')
    assert.equal(removeModel('a, b, c', 'c'), 'a, b')
  })

  it('条目不存在 ⇒ 逐字节保留原串（点错不重排文本）', () => {
    assert.equal(removeModel(' a ,,b ', 'c'), ' a ,,b ')
    assert.equal(removeModel('a, b', 'A'), 'a, b')
    assert.equal(removeModel('', 'a'), '')
  })

  it('删空 ⇒ 空串', () => {
    assert.equal(removeModel('a', 'a'), '')
    assert.equal(removeModel('a, a', 'a'), '')
  })
})

// B3：折叠窗口
describe('visibleChips：折叠窗口（默认 8 个）', () => {
  const mk = (n: number): string[] => Array.from({ length: n }, (_, i) => `m${i + 1}`)

  it('默认阈值是 8', () => {
    assert.equal(MODEL_CHIPS_LIMIT, 8)
  })

  it('0/7/8 项：全给、hidden=0、visible 是入参本身（同一引用）', () => {
    for (const n of [0, 7, 8]) {
      const list = mk(n)
      const r = visibleChips(list, false)
      assert.equal(r.hidden, 0, `${n} 项不该折叠`)
      assert.equal(r.visible, list, `${n} 项：未折叠时 visible 必须是入参本身（不拷贝）`)
    }
  })

  it('9 项：visible = 前 8、hidden = 1', () => {
    const list = mk(9)
    const r = visibleChips(list, false)
    assert.equal(r.hidden, 1)
    assert.deepEqual(r.visible, list.slice(0, 8))
  })

  it('expanded：全展开、hidden=0、同一引用', () => {
    const list = mk(20)
    const r = visibleChips(list, true)
    assert.equal(r.hidden, 0)
    assert.equal(r.visible, list)
  })

  it('limit=0：全部收进 hidden（阈值可注入；组件不传第三实参，默认由 MODEL_CHIPS_LIMIT 决定）', () => {
    const list = mk(3)
    assert.deepEqual(visibleChips(list, false, 0).visible, [])
    assert.equal(visibleChips(list, false, 0).hidden, 3)
    assert.equal(visibleChips([], false, 0).hidden, 0, '空列表没有可收起的')
    assert.equal(visibleChips(mk(8), false, 8).hidden, 0, '显式 limit=8 与缺省同口径')
  })
})

// B3b：single 永不折叠（mapped_model 没有 +N 入口 ⇒ 第 9 条起被隐藏就是「看不见却上 wire」）
describe('B3b：single 字段绕过折叠窗口', () => {
  const mk = (n: number): string[] => Array.from({ length: n }, (_, i) => `m${i + 1}`)

  it('组件精确调用 visibleChips(chips, expanded || single)', () => {
    assert.match(input, /visibleChips\(chips, expanded \|\| single\)/,
      'single 必须绕过折叠（否则 mapped_model 有 9+ 条时第 9 条起被静默隐藏、又无 +N 入口，却仍上 wire）')
  })

  it('纯函数双向：10 条 + single ⇒ 10 个 chip 全部可见', () => {
    const list = mk(10)
    // 用变量表达 `expanded || single`（写字面量 `false || true` 会触发 no-constant-binary-expression）。
    const view = (expanded: boolean, single: boolean) => visibleChips(list, expanded || single)
    const singleView = view(false, true)
    assert.equal(singleView.hidden, 0, 'single 语义下 hidden 必须为 0（没有折叠入口）')
    assert.equal(singleView.visible.length, 10, 'mapped_model 有 10 条就必须渲染 10 个 chip')
    assert.equal(visibleChips(list, false).visible.length, 8, '非 single 仍按 8 折叠（对照组）')
  })
})

describe('filterModelList：大小写不敏感子串、保序、空词原样返回', () => {
  const list = ['claude-3-opus', 'GPT-4o', 'gpt-4o-mini', 'o3']

  it('空串与纯空白查询词原样返回（同一引用，不排序不拷贝）', () => {
    assert.equal(filterModelList(list, ''), list)
    assert.equal(filterModelList(list, '   '), list)
  })

  it('大小写不敏感的子串匹配', () => {
    assert.deepEqual(filterModelList(list, 'gpt'), ['GPT-4o', 'gpt-4o-mini'])
    assert.deepEqual(filterModelList(list, 'GPT'), ['GPT-4o', 'gpt-4o-mini'])
  })

  it('保序（不重排、不打分），且查询词两端空白被忽略', () => {
    assert.deepEqual(filterModelList(list, ' 4o '), ['GPT-4o', 'gpt-4o-mini'])
    assert.deepEqual(filterModelList(['z', 'a', 'm'], 'a'), ['a'])
  })

  it('无匹配 ⇒ 空数组（不是 undefined、不是全量）', () => {
    assert.deepEqual(filterModelList(list, 'nothing-like-this'), [])
  })
})

describe('canFetchUpstreamModels：静态通道恰好三个类型', () => {
  // 与 templates.tsx 的 CREDENTIAL_TYPES 同一份七值列表（下方形状断言钉住数组本体）。
  const CREDENTIAL_TYPES = ['api_key', 'responses-special', 'codex-oauth', 'codex-pat', 'bps', 'siwc', 'custom']

  it('三真：api_key / responses-special / custom', () => {
    for (const ct of ['api_key', 'responses-special', 'custom']) {
      assert.equal(canFetchUpstreamModels(ct), true, `${ct} 走静态通道，必须为真`)
    }
  })

  it('四假：codex-oauth / codex-pat / bps / siwc（凭据在 ext 或由登录产生）', () => {
    for (const ct of ['codex-oauth', 'codex-pat', 'bps', 'siwc']) {
      assert.equal(canFetchUpstreamModels(ct), false, `${ct} 拿不到可直接请求的 bearer，必须为假`)
    }
  })

  it('七个值里恰好三个为真（多一个就说明判据集合被放宽）', () => {
    assert.deepEqual(CREDENTIAL_TYPES.filter(canFetchUpstreamModels), ['api_key', 'responses-special', 'custom'])
  })

  it('未解析/未选类型与未知类型一律 fail-closed', () => {
    for (const ct of [undefined, null, '', 'API_KEY', 'api-key', 'unknown']) {
      assert.equal(canFetchUpstreamModels(ct), false, `ct=${JSON.stringify(ct)} 必须为假`)
    }
  })
})

describe('i18n：模型候选/上游对话框的键 en/zh 对齐且无空值', () => {
  const pick = (obj: unknown): Record<string, unknown> => {
    const templates = (obj as Record<string, unknown>)?.['templates'] as Record<string, unknown> | undefined
    return (templates?.['modelPicker'] ?? {}) as Record<string, unknown>
  }
  const leafKeys = (obj: Record<string, unknown>, prefix = ''): string[] =>
    Object.entries(obj).flatMap(([k, v]) => {
      const path = prefix ? `${prefix}.${k}` : k
      return v !== null && typeof v === 'object' ? leafKeys(v as Record<string, unknown>, path) : [path]
    })
  const leafValue = (obj: Record<string, unknown>, path: string): unknown =>
    path.split('.').reduce<unknown>((acc, k) => (acc as Record<string, unknown>)?.[k], obj)

  it('键集合完全相同，且每个叶子都是非空字符串', () => {
    const enPick = pick(en)
    const zhPick = pick(zh)
    assert.deepEqual(leafKeys(enPick).sort(), leafKeys(zhPick).sort())
    const keys = leafKeys(enPick)
    assert.ok(keys.length >= 30, `模型候选/上游对话框的键太少（${keys.length}），可能有整块被删`)
    for (const path of keys) {
      for (const [lang, dict] of [['en', enPick], ['zh', zhPick]] as const) {
        const v = leafValue(dict, path)
        assert.equal(typeof v, 'string', `${lang} ${path} 必须是字符串`)
        assert.notEqual((v as string).trim(), '', `${lang} ${path} 不得为空值`)
      }
    }
  })

  it('折叠/清空的三个新键都在（B9；既有键不删靠上面的键数下界兜底）', () => {
    const keys = leafKeys(pick(en))
    for (const k of ['showMore', 'showLess', 'clearAll']) {
      assert.ok(keys.includes(k), `templates.modelPicker.${k} 缺失（en/zh 都要有）`)
    }
    // {count} 插值：两个语言都必须带占位符。
    for (const [lang, dict] of [['en', pick(en)], ['zh', pick(zh)]] as const) {
      assert.match(leafValue(dict, 'showMore') as string, /\{\{count\}\}/, `${lang} showMore 必须保留 {{count}} 插值`)
    }
  })
})

// —— 源码形状（剥注释后断言）——
//
// 读源码而不是渲染：本仓没有组件测试设施（不引入 jsdom/RTL），而 `tsc -b` 只认类型——
// 把输入框改回绑整串文本、把可提交性的门抄成两份、把 chip × 的 mousedown 拦一下删掉，
// 类型上全部合法，只有钉**源码形状**才抓得住。
// 只读 `web/` 内的文件：`Dockerfile` 的 web stage 只 `COPY web/ .` 后跑 `pnpm build`
// （内含 `node --test`），读仓库别处会让 web-only 树 ENOENT 把 docker build 搞挂。

/**
 * stripComments 去掉 JS 注释、**保留字符串与模板字面量内容**（本地副本：写法同
 * `lib/pricing-sort.test.ts` 的字符串感知扫描器；本仓的源码形状断言不跨测试文件共享工具）。
 */
const stripComments = (src: string): string => {
  let out = ''
  let quote: '"' | "'" | '`' | null = null
  for (let i = 0; i < src.length; i++) {
    const ch = src[i]
    const next = src[i + 1]
    if (quote) {
      out += ch
      if (ch === '\\') {
        out += next ?? ''
        i++
        continue
      }
      if (ch === quote) quote = null
      continue
    }
    if (ch === '"' || ch === "'" || ch === '`') {
      quote = ch
      out += ch
      continue
    }
    if (ch === '/' && next === '/') {
      while (i < src.length && src[i] !== '\n') i++
      out += '\n'
      continue
    }
    if (ch === '/' && next === '*') {
      i += 2
      while (i < src.length && !(src[i] === '*' && src[i + 1] === '/')) i++
      i++
      continue
    }
    out += ch
  }
  return out
}

const SRC_ROOT = fileURLToPath(new URL('..', import.meta.url))

const readSrc = (rel: string): string => readFileSync(`${SRC_ROOT}/${rel}`, 'utf8')
const code = (rel: string): string => stripComments(readSrc(rel))

/** src 下所有非测试 TS/TSX（生成物 schema.d.ts 排除：它是 openapi 的镜像，不是判据）。 */
const sourceFiles = (dir = SRC_ROOT, prefix = ''): string[] => {
  const out: string[] = []
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const rel = prefix ? `${prefix}/${entry.name}` : entry.name
    if (entry.isDirectory()) {
      out.push(...sourceFiles(`${dir}/${entry.name}`, rel))
      continue
    }
    if (!/\.tsx?$/.test(entry.name)) continue
    if (/\.test\.tsx?$/.test(entry.name)) continue
    if (rel === 'lib/api/schema.d.ts') continue
    out.push(rel)
  }
  return out
}

/** `src` 下**全部** TS/TSX（含测试文件；B4 的「零引用」含测试）。生成物排除。 */
const allSourceFiles = (dir = SRC_ROOT, prefix = ''): string[] => {
  const out: string[] = []
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const rel = prefix ? `${prefix}/${entry.name}` : entry.name
    if (entry.isDirectory()) {
      out.push(...allSourceFiles(`${dir}/${entry.name}`, rel))
      continue
    }
    if (!/\.tsx?$/.test(entry.name)) continue
    if (rel === 'lib/api/schema.d.ts') continue
    out.push(rel)
  }
  return out
}

/**
 * 切片 + 自检：marker 找不到返回 -1 时 `slice(-1)` ≈ 整个文件（钉子假绿），所以每段都
 * 断言 `start >= 0 && end > start && end - start < 800`。
 */
const slice = (src: string, startMarker: string, endMarker: string): string => {
  const start = src.indexOf(startMarker)
  assert.ok(start >= 0, `切片失败：找不到起点 ${JSON.stringify(startMarker)}`)
  const end = src.indexOf(endMarker, start + startMarker.length)
  assert.ok(end > start && end - start < 800, `切片失败或过宽：${JSON.stringify(startMarker)} → ${JSON.stringify(endMarker)}（${end - start}）`)
  return src.slice(start, end)
}

/** 出现次数（正则必须带 g）。 */
const count = (src: string, re: RegExp): number => (src.match(re) ?? []).length

/**
 * 切出所有 `<Name …>` 开标签：**花括号配对扫描**（属性里的 `=>`、`花括号里的翻译调用` 含 `>`，
 * 用非贪婪正则会截断在箭头函数的 `=>` 上）。
 */
const openTags = (src: string, name: string): string[] => {
  const tags: string[] = []
  let i = 0
  for (;;) {
    const start = src.indexOf(`<${name}`, i)
    if (start < 0) break
    let depth = 0
    let j = start + name.length + 1
    for (; j < src.length; j++) {
      const ch = src[j]
      if (ch === '{') depth++
      else if (ch === '}') depth--
      else if (ch === '>' && depth === 0) break
    }
    tags.push(src.slice(start, j + 1))
    i = j + 1
  }
  return tags
}

/**
 * 源码里的「字面量组」：① 纯字符串字面量数组（`['a', 'b']`）；② `===`/`!==` 比较链
 * （`x === 'a' || x === 'b'`）。返回组内字面量列表——判据是「哪几个 credential_type
 * 值被放在同一组里」，不是单纯的字符串出现次数。
 */
function literalGroups(src: string): string[][] {
  const groups: string[][] = []
  // ① 数组：方括号内只剩字符串字面量、逗号与空白（`[^\[\]]*` ⇒ 不打平嵌套）。
  for (const m of src.matchAll(/\[([^[\]]*)\]/g)) {
    const body = m[1] ?? ''
    const items = [...body.matchAll(/'([^'\\]*)'|"([^"\\]*)"/g)].map(x => x[1] ?? x[2] ?? '')
    const rest = body.replace(/'[^'\\]*'|"[^"\\]*"/g, '').replace(/[\s,]/g, '')
    if (items.length >= 2 && rest === '') groups.push(items)
  }
  // ② 比较链：比较式之间只许出现 `||` / `&&` / 空白。
  const compare = String.raw`(?:[\w$.]+\s*(?:===|!==)\s*(?:'[^'\\]*'|"[^"\\]*")|(?:'[^'\\]*'|"[^"\\]*")\s*(?:===|!==)\s*[\w$.]+)`
  for (const m of src.matchAll(new RegExp(`${compare}(?:\\s*(?:\\|\\||&&)\\s*${compare})+`, 'g'))) {
    const lits = [...m[0].matchAll(/'([^'\\]*)'|"([^"\\]*)"/g)].map(x => x[1] ?? x[2] ?? '')
    if (lits.length >= 2) groups.push(lits)
  }
  return groups
}

const STATIC_KEY_TYPES = ['api_key', 'responses-special', 'custom']
const sameSet = (a: string[], b: string[]): boolean => {
  const sa = new Set(a)
  const sb = new Set(b)
  return sa.size === sb.size && [...sa].every(x => sb.has(x))
}

const input = code('components/model-list-input.tsx')
const dialog = code('components/upstream-models-dialog.tsx')
const page = code('pages/templates.tsx')

describe('静态通道判据在生产源码里恰好一处（形状）', () => {
  it('凭据类型集合 {api_key, responses-special, custom} 只出现在 lib/template-extensions.ts', () => {
    const hits = sourceFiles().flatMap(rel =>
      literalGroups(code(rel))
        .filter(group => sameSet(group, STATIC_KEY_TYPES))
        .map(() => rel),
    )
    assert.deepEqual(hits, ['lib/template-extensions.ts'],
      `静态通道集合必须只有一处（lib/template-extensions.ts），实得 ${JSON.stringify(hits)}；` +
      '在页面里再抄一份（如账号页的私有副本）会让判据分叉：一处放宽/收紧不会被另一处发现')
  })

  it('谓词从 lib 导出，账号页只引用不复制', () => {
    assert.match(code('lib/template-extensions.ts'), /export function canFetchUpstreamModels\(/)
    // 账号页：私有实现已删，改为引用 lib 判据（本地名字保留是既有形状哨兵的要求）。
    const accounts = code('pages/accounts.tsx')
    assert.match(accounts, /const usesStaticKeyCt = canFetchUpstreamModels/)
  })

  it('templates.tsx 的七值 CREDENTIAL_TYPES 仍在此处（上面单测的七值清单依托它）', () => {
    const groups = literalGroups(page)
    const seven = groups.find(g => sameSet(g, ['api_key', 'responses-special', 'codex-oauth', 'codex-pat', 'bps', 'siwc', 'custom']))
    assert.ok(seven, 'templates.tsx 的 CREDENTIAL_TYPES 七值数组不见了（凭据类型的 UI 集合是它）')
    assert.equal(seven.length, 7)
  })
})

describe('模型字段接线（形状）', () => {
  it('三处模型字段都用 ModelListInput（models / format_models[] / mapped_model）', () => {
    const uses = [...page.matchAll(/<ModelListInput\b/g)]
    assert.equal(uses.length, 3, `templates.tsx 里 ModelListInput 必须恰好 3 处，实得 ${uses.length}`)
    // mapped_model 是单值口径：那一处必须带 single。
    assert.match(page, /<ModelListInput[\s\S]{0,200}?single[\s\S]{0,200}?mapped_model/)
    // 裸 Input 不得再绑模型文本（否则候选/回写就绕过了唯一文本函数）。
    assert.equal(/modelsText: e\.target\.value/.test(page), false,
      'modelsText 仍被裸 Input 的 onChange 直写：候选/回写会绕过 mergeModelList')
  })

  it('候选/勾选只经 lib 的文本函数回写，不引入第三套文本解析', () => {
    for (const [rel, src] of [['components/model-list-input.tsx', input], ['components/upstream-models-dialog.tsx', dialog]] as const) {
      assert.match(src, /mergeModelList\(/, `${rel} 必须用 mergeModelList 算新文本`)
      assert.equal(/\.split\(/.test(src), false, `${rel} 不得自己 split 逗号文本（第三套解析）`)
    }
    assert.match(input, /parseModelList\(value\)/, 'chips 必须是文本的只读投影')
  })

  // 旧钉子（候选点击替换「最后一段」那条）已随旧函数删除，改钉 B13 的 pickCandidate。
  it('候选点选走 commitModelInput，不清空输入框（形状见 B13 pickBody）', () => {
    const body = slice(input, 'const pickCandidate = ', '\n  }\n')
    assert.match(body, /commitModelInput\(value, model, single\)/,
      '候选点选必须走 commitModelInput（append 语义 + 单值只留第一个），' +
      '直接 mergeModelList(value, [model], …) 或 replace 会丢/改写用户已填的模型名')
  })

  // 旧钉子（候选词来自「文本最后一段」那条）已随旧函数删除，改钉 B18 的 pending 来源。
  it('候选搜索词来源 = 输入框的 pending（组件不自己切逗号文本）', () => {
    assert.match(input, /useDebounced\(pending\.trim\(\), 300\)/,
      '候选搜索词必须来自 pending（输入框里的新模型），不得回到整串 value 或「文本最后一段」')
  })

  it('候选查询：服务端搜索 + 匹配度排序 + 不带 mode + 300ms 防抖 + keepPreviousData', () => {
    assert.match(input, /api\.listPriceEntries\(\{ model: searchTerm, sort: 'relevance', page_size: 20, page: 1 \}\)/)
    assert.match(input, /placeholderData: keepPreviousData/)
    assert.match(input, /useDebounced\(pending\.trim\(\), 300\)/)
    // 匹配度排序在服务端；`mode` 是价格档位过滤，模型名在 price_entries 里唯一 ⇒ 带了只会漏候选。
    const callLine = input.slice(input.indexOf('api.listPriceEntries(')).split('\n')[0] ?? ''
    assert.equal(/[{,\s]mode\s*:/.test(callLine), false, `候选查询不得带 mode：${callLine}`)
    // 空词不发请求（匹配度排序要求词非空）。
    assert.match(input, /const canSearch = [^\n]*searchTerm !== ''/)
    // enabled / canSearch 同源：查询开关只读 canSearch（它由 pending 派生）。
    assert.match(input, /enabled: canSearch/)
  })

  it('输入框不 unmount、批量模式退化为纯文本、上游入口按静态通道收敛', () => {
    // 候选面板是输入框下方的一块 div，点候选用 mousedown 的 preventDefault 保焦点。
    assert.match(input, /onMouseDown=\{e => e\.preventDefault\(\)\}/)
    // 旧钉子（onBlur={() => setPickerOpen(false)}）已换成 flushPending 提交（见 B13 blurBody）。
    assert.match(input, /onBlur=\{\(\) => \{[\s\S]{0,200}?flushPending\(\)/)
    assert.match(input, /if \(batch\) \{/)
    assert.match(input, /const showUpstream = !batch && !disabled && canFetchUpstreamModels\(credentialType\)/)
  })

  it('上游对话框：两来源 + 密码框 + 本地过滤 + 行内错误', () => {
    assert.match(dialog, /api\.fetchTemplateUpstreamModels\(templateId as number\)/)
    assert.match(dialog, /api\.fetchUpstreamModels\(\{ base_url: baseUrl\.trim\(\), api_key: apiKey \}\)/)
    assert.match(dialog, /type="password"/)
    assert.match(dialog, /filterModelList\(models, query\)/)
    assert.match(dialog, /mergeModelList\(target\.value, incoming, mode\)/)
    // 错误行内显示：不引入 toast（`noCatalogHint` 只是 502 时的补充说明）。
    assert.equal(/toast/.test(dialog), false, '上游目录错误必须行内显示，不得用 toast 顶替')
    // key 关闭即丢。
    assert.match(dialog, /setApiKey\(''\)/)
  })
})

// B4：删除干净（含测试文件）
describe('B4：旧函数与「最后一段」切分判据已删干净', () => {
  // 刻意拼接（不是偷懒）：B4 要求 `web/src` **含测试**零引用，本文件若写下字面量，
  // 扫描会命中本测试自身的断言字符串，零引用门就自相矛盾。
  const removed = [['complete', 'Model', 'Name'].join(''), ['pending', 'Model', 'Term'].join(''), ['split', 'Pending'].join('')]
  // 同样刻意拼接：字面量会让下面的窄扫描命中本行；正则必须锚到「逗号参数形态」
  // （左括号 + 引号 + 逗号），整文件宽匹配 /lastIndexOf/ 会误伤 proxy-form.ts 里取 @ / : 的用法。
  const lastIndexOfComma = new RegExp(['last', 'IndexOf', String.raw`\(\s*',`].join(''))

  it('三个旧符号在 web/src（含测试）零引用', () => {
    const hits = allSourceFiles().flatMap(rel => {
      const src = readSrc(rel)
      return removed.filter(sym => src.includes(sym)).map(sym => `${rel}: ${sym}`)
    })
    assert.deepEqual(hits, [], `旧函数必须彻底删除，实得 ${JSON.stringify(hits)}`)
  })

  it('生产源码里没有 lastIndexOf(…,\'…\') 的「最后一段」切分', () => {
    const hits = sourceFiles().filter(rel => lastIndexOfComma.test(code(rel)))
    assert.deepEqual(hits, [], `「未提交片段 = 最后一个逗号之后」的切分必须只剩一处实现（现在为零），实得 ${JSON.stringify(hits)}`)
  })
})

// B5 / B8：输入框绑定与 batch 早返回块
const batchBody = (): string => slice(input, 'if (batch) {', '\n  }\n')

describe('B5：输入框只绑 pending；value={value} 只在 batch 早返回块内', () => {
  it('非 batch 输入框绑 pending（列表文本不进输入框）', () => {
    assert.match(input, /value=\{pending\}/, '非 batch 输入框必须绑 pending：已提交的模型不该留在输入框里')
  })

  it('value={value} 恰 1 处，且落在 if (batch) 早返回块内', () => {
    const hits = [...input.matchAll(/value=\{value\}/g)]
    assert.equal(hits.length, 1, `value={value} 必须恰 1 处（batch 早返回），实得 ${hits.length}`)
    const body = batchBody()
    const idx = hits[0].index as number
    assert.ok(input.indexOf('if (batch) {') <= idx && idx < input.indexOf('if (batch) {') + body.length,
      'value={value} 必须只在 batch 分支（非 batch 分支绑整串文本会破坏 tag 输入）')
  })
})

describe('B8：batch 仍是整串逗号文本（无 chips/候选/清空/折叠/上游）', () => {
  it('早返回块内是 <Input value={value} onChange={e => onChange(e.target.value)}>', () => {
    const body = batchBody()
    assert.match(body, /<Input/, 'batch 分支必须是裸 <Input>')
    assert.match(body, /value=\{value\}/)
    assert.match(body, /onChange=\{e => onChange\(e\.target\.value\)\}/, 'batch 分支必须把整串文本直写回 value')
  })

  it('早返回块内没有 chips/折叠/清空/候选/上游入口', () => {
    const body = batchBody()
    for (const forbidden of ['Badge', 'visibleChips', 'clearAll', 'showMore', 'pickerOpen', 'UpstreamModelsDialog']) {
      assert.equal(body.includes(forbidden), false, `batch 早返回块内不得出现 ${forbidden}（批量语义是整串覆盖）`)
    }
  })
})

// B13：点候选不清空、且不被失焦/回车误提交
describe('B13：可提交性的门只有一处（pendingText），事件接线不得绕开它', () => {
  it('gateBody：门含 !searchOnly 与 pending.trim()，并走 commitModelInput', () => {
    const body = slice(input, 'const pendingText = ', 'const flushPending = ')
    assert.match(body, /!searchOnly/, 'searchOnly 的搜索词不得被提交（裁决 8/9）')
    assert.match(body, /pending\.trim\(\)/, '空输入（纯空白/纯分隔符）不得被提交')
    assert.match(body, /commitModelInput\(/, '门后的提交必须走唯一的 commitModelInput')
  })

  it('flushBody：取门后的文本并 reset（且自己不再判一次判据）', () => {
    const body = slice(input, 'const flushPending = ', '\n')
    assert.match(body, /pendingText\(\)/, 'flushPending 必须复用一个门')
    assert.match(body, /setPending\(''\)/, '提交后输入框必须清空（已加入的不留在框里）')
    assert.match(body, /setSearchOnly\(false\)/, '提交后 searchOnly 必须复位')
    assert.equal(/commitModelInput/.test(body), false, '门只能有一套：flushPending 不得再写第二份提交判据')
  })

  it('chipBody：× 先并进未提交输入；!searchOnly 时清框、searchOnly 时保留搜索词', () => {
    const body = slice(input, 'const removeChip = ', '\n  }\n').replace(/\s+/g, ' ')
    assert.match(body, /pendingText\(\)/, '点 × 不能丢掉「打了名字没回车」的那条（裁决 2）')
    assert.match(body, /if \(!searchOnly\) \{? ?setPending\(''\)/, '正文已进列表 ⇒ !searchOnly 时清框（裁决 6）')
    assert.match(body, /removeModel\(next, model\)/, '删除必须走 removeModel（replace 语义 + 规范化）')
    assert.equal(/flushPending/.test(body), false, '× 不得用 flushPending：那会清掉搜索词，「纠错后继续勾选」失效（裁决 8）')
    assert.equal(/setSearchOnly/.test(body), false, '× 不改 searchOnly：搜索词在纠错后必须保留')
  })

  it('chip 的 × 绑定：元素切片内同时有 onMouseDown preventDefault 与 onClick → removeChip', () => {
    // 全局匹配会被候选行的 onMouseDown（保焦点那处）满足 ⇒ 必须限定在 <Badge…</Badge> 内。
    const badge = slice(input, '<Badge', '</Badge>')
    assert.match(badge, /onMouseDown=\{\s*e => e\.preventDefault\(\)\s*\}/,
      'chip 的 × 必须拦 mousedown：<Badge> 不可聚焦，不拦会先 blur 冲掉 searchOnly（裁决 8 分支不可达）')
    assert.match(badge, /onClick=\{\(\) => removeChip\([^)]*\)\}/, 'chip 的 × handler 只能是一次 removeChip 调用（不得夹带额外语句）')
  })

  it('折叠按钮绑定：元素切片内同样拦 mousedown（不抢输入框焦点）', () => {
    const fold = slice(input, '{!single && hidden > 0 && (', '</Button>')
    assert.match(fold, /onMouseDown=\{\s*e => e\.preventDefault\(\)\s*\}/, '折叠按钮必须拦 mousedown（否则先 blur 再点，pending/searchOnly 被冲掉）')
    assert.match(fold, /setExpanded\(true\)/)
  })

  it('pickBody：点候选不清空输入框，非 single 时把文本重分类为搜索词', () => {
    const body = slice(input, 'const pickCandidate = ', '\n  }\n')
    assert.match(body, /commitModelInput\(/)
    assert.match(body, /setSearchOnly\(true\)/, '非 single 时点选后文本是搜索词（不得被失焦/回车提交）')
    assert.equal(count(body, /setPending/g), 1, `setPending 必须恰 1 处（只在 single 分支清框），实得 ${count(body, /setPending/g)}`)
    const pendingLine = body.split('\n').find(line => line.includes('setPending')) ?? ''
    assert.match(pendingLine, /single/, '唯一那处 setPending 必须与 single 同分支（非 single 时输入框保持不动）')
  })

  it('typeBody：打字只更新 pending，并恢复为待提交文本', () => {
    const body = slice(input, 'onChange={e => {', '}}')
    assert.match(body, /setPending\(e\.target\.value\)/, '打字只更新输入框状态（不直接写列表）')
    assert.match(body, /setPickerOpen\(true\)/)
    assert.match(body, /setSearchOnly\(false\)/, '再次编辑输入框必须恢复为待提交文本（否则勾选过一次后手打的名字被永久吞掉）')
  })

  it('enterBody：回车提交，必须 preventDefault 且避开输入法合成', () => {
    const body = slice(input, 'onKeyDown={e => {', '}}')
    assert.match(body, /preventDefault\(\)/, '回车必须 preventDefault（否则表单/外层按钮被一并触发）')
    assert.match(body, /isComposing/, '输入法合成中的回车是「选词」，不得提交')
    assert.match(body, /const next = flushPending\(\)/)
    assert.match(body, /if \(next !== value\) onChange\(next\)/, '没有新内容时不写回（避免整页重渲染）')
  })

  it('backspaceBody：输入框为空时退格删最后一个 chip，且避开输入法合成', () => {
    const keyStart = input.indexOf('onKeyDown={e => {')
    assert.ok(keyStart >= 0, '找不到 onKeyDown handler')
    const keyEnd = input.indexOf('}}', keyStart)
    const start = input.indexOf("e.key === 'Backspace'", keyStart)
    assert.ok(start > keyStart && keyEnd > start && keyEnd - start < 800, 'backspace 切片失败或过宽')
    const body = input.slice(start, keyEnd)
    assert.match(body, /isComposing/, '输入法里的退格是删候选字，不得删 chip')
    assert.match(body, /chips\[chips\.length - 1\]/,
      '退格删的必须是**最后一个** chip（写成 chips[0] 就变成删第一个，用户看到的是列表头部消失）')
    assert.match(body, /removeModel\(value, last\)/)
  })

  it('blurBody：失焦提交（且文件里 onBlur 恰 1 处）', () => {
    assert.equal(count(input, /onBlur=\{/g), 1, `onBlur 必须恰 1 处，实得 ${count(input, /onBlur=\{/g)}`)
    const body = slice(input, 'onBlur={', '}}')
    assert.match(body, /flushPending\(\)/, '失焦也要提交（「打了模型名没按回车就点保存」不得丢输入）')
    assert.equal(/commitModelInput|setPending\(''\)/.test(body), false, '门的实现不得在失焦分支里再写一份')
    assert.match(body, /setPickerOpen\(false\)/)
  })
})

// B14：边界渲染
describe('B14：折叠/清空/单值/禁用的渲染边界', () => {
  it('折叠与清空都写成 {!single && … && (…)}，且各恰 1 处', () => {
    assert.equal(count(input, /\{!single && hidden > 0 && \(/g), 1, '折叠必须是 {!single && hidden > 0 && (…) 且只有一处')
    // 清空那条只钉 {!single && (…)：非空由外层门负责（见「空列表不渲染清空」那条）。
    assert.equal(count(input, /\{!single && \(/g), 1, '清空必须是 {!single && (…) 且只有一处（非空判据不得写在这里）')
    // single 分支里再渲染一套折叠 = 单值字段出现两个入口（变异 6）。
    assert.equal(count(input, /hidden > 0/g), 1, 'hidden > 0 只能出现在一处（single 分支不得有折叠）')
    assert.equal(count(input, /setExpanded\(true\)/g), 1, '展开动作只能有一处')
  })

  it('每个 <Button> 的 disabled 只能是 {disabled}（规则式：逐个开标签）', () => {
    const tags = openTags(input, 'Button')
    assert.ok(tags.length >= 3, `<Button 开标签太少（${tags.length}）：上游入口/折叠/清空至少三个`)
    for (const tag of tags) {
      const head = tag.replace(/\s+/g, ' ').slice(0, 160)
      assert.match(tag, /disabled=\{disabled\}/, `每个 Button 都必须 disabled={disabled}（禁用态整块不可交互）：${head}`)
      assert.equal(/disabled=(?!\{disabled\})/.test(tag), false, `Button 的 disabled 只能绑 {disabled}：${head}`)
    }
  })

  it('chip 的 × 渲染受 disabled 控制（禁用时不渲染 ×）', () => {
    const badge = slice(input, '<Badge', '</Badge>')
    assert.match(badge, /\{!disabled && <X/, '禁用态不得渲染 ×（Badge 不可聚焦，点了也无反馈）')
  })

  it('空列表不渲染清空（活门在外层 chips.length > 0；按钮自身只用 !single）', () => {
    // 清空按钮整块嵌在 `{chips.length > 0 && (…)}` 里 ⇒ 非空判据只有外层这一处。
    // 这条断言就是「删掉外层门 ⇒ 变红」的那个钉子（外层门消失 = 空列表也渲染清空）。
    assert.equal(count(input, /chips\.length > 0 &&/g), 1,
      `活的外层门 {chips.length > 0 && (…)} 必须恰 1 处（空列表不渲染列表行/清空），实得 ${count(input, /chips\.length > 0 &&/g)}`)
    assert.match(input, /\{chips\.length > 0 && \(/,
      '外层门形状必须是 {chips.length > 0 && (…)——它才是「list 为空 ⇒ 不渲染清空」的唯一判据')
    const clear = slice(input, '{!single && (', '</Button>')
    assert.match(clear, /onChange\(''\)/, '清空必须一次清掉文本')
    assert.match(clear, /disabled=\{disabled\}/)
    assert.match(clear, /setExpanded\(false\)/, '清空后折叠态复位')
    assert.match(clear, /clearAll/, '清空按钮必须有 aria-label/title = clearAll')
    // 按钮自身不得再写一份非空判据（恒真死条件；改外层时也不会有人想起它）。
    assert.equal(/chips\.length/.test(clear), false,
      `清空按钮内部不得再判非空（死条件）：${clear.replace(/\s+/g, ' ').slice(0, 160)}`)
  })

  it('removeChip 首行有 if (disabled) return（禁用态 chip 仍可点会静默删数据）', () => {
    const body = slice(input, 'const removeChip = ', '\n  }\n').replace(/\s+/g, ' ')
    assert.match(body, /if \(disabled\) return/,
      'removeChip 必须在最前面早退：disabled 时 chip 仍是可点的 <Badge>，否则一次点击静默删掉一条模型')
    assert.ok(body.indexOf('if (disabled) return') < body.indexOf('pendingText()'),
      'disabled 早退必须在任何计算/回写之前')
  })
})

// B6：折叠与清空的接线
describe('B6：折叠（+N/收起）与清空的接线', () => {
  it('parseModelList(value) 在非 batch 渲染里恰 1 处（const chips = …），后面全复用', () => {
    // 调用形状（visibleChips(chips, expanded || single)）归 B3b，本条不重复断言同一条规则。
    assert.equal(count(input, /parseModelList\(value\)/g), 1,
      `parseModelList(value) 必须只解析一次（chips/折叠/清空门/退格复用），实得 ${count(input, /parseModelList\(value\)/g)}`)
    assert.match(input, /const chips = parseModelList\(value\)/)
    assert.equal(count(input, /visibleChips\(/g), 1, 'visibleChips 只该有这一处调用')
  })

  it('+N 按钮：aria-expanded + showMore({count}) + 展开动作', () => {
    const fold = slice(input, '{!single && hidden > 0 && (', '</Button>')
    assert.match(fold, /aria-expanded=\{expanded\}/)
    assert.match(fold, /t\('templates\.modelPicker\.showMore', \{ count: hidden \}\)/, '文案必须是 showMore + {count} 插值')
    assert.match(fold, /onClick=\{\(\) => setExpanded\(true\)\}/)
  })

  it('展开后渲染「收起」（showLess + setExpanded(false)）', () => {
    const less = slice(input, '{!single && expanded && chips.length > MODEL_CHIPS_LIMIT && (', '</Button>')
    assert.match(less, /t\('templates\.modelPicker\.showLess'\)/)
    assert.match(less, /onClick=\{\(\) => setExpanded\(false\)\}/)
    assert.match(less, /aria-expanded=\{expanded\}/)
  })

  it('清空按钮：外层非空门 + onChange(\'\') + disabled + 复位', () => {
    assert.match(input, /\{chips\.length > 0 && \(/, '非空判据只在列表行的外层门一处')
    const clear = slice(input, '{!single && (', '</Button>')
    assert.equal(/chips\.length/.test(clear), false, '清空按钮自身不得再判非空')
    assert.match(clear, /onChange\(''\)/)
    assert.match(clear, /setPending\(''\)/, '清空是有意全清：pending 一并丢弃')
    assert.match(clear, /setSearchOnly\(false\)/)
    assert.match(clear, /setExpanded\(false\)/)
    assert.match(clear, /disabled=\{disabled\}/)
  })
})

// B7：single（mapped_model）
describe('B7：单值字段（single）', () => {
  it('single 只留第一个（同一个 commitModelInput 判据）', () => {
    assert.equal(parseModelList(commitModelInput('a', 'b,c', true)).length, 1)
    assert.equal(commitModelInput('a', 'b,c', true), 'b')
  })

  it('组件两处提交都把 single 传进 commitModelInput', () => {
    assert.match(input, /commitModelInput\(value, pending, single\)/, '回车/失焦这条路径必须带 single')
    assert.match(input, /commitModelInput\(value, model, single\)/, '候选点选这条路径必须带 single')
  })

  it('single 下不渲染折叠与清空（两条门都以 !single 打头）', () => {
    assert.match(input, /\{!single && hidden > 0 && \(/)
    assert.match(input, /\{!single && \(/, '清空那条只有 !single（非空由外层门负责）')
    assert.match(input, /\{single && <p className="text-xs text-muted-foreground">/, 'single 的单值提示保留')
  })
})

// B16：上游写入不得再过 commitModelInput
describe('B16：上游对话框写入直接落盘', () => {
  it('onApply 的自写分支是 onChange(nextText)，不含 commitModelInput', () => {
    const start = input.search(/onApply=\{\(?\s*targetId/)
    assert.ok(start >= 0, '找不到 onApply={(targetId …')
    const end = input.indexOf('}}', start)
    assert.ok(end > start && end - start < 800, `切片失败或过宽（${end - start}）`)
    const body = input.slice(start, end)
    assert.match(body, /onChange\(nextText\)/,
      'nextText 已由对话框合并完成（replace 只含新选集 / append 已含旧条目）⇒ 直接落盘')
    assert.equal(/commitModelInput/.test(body), false,
      '再过 commitModelInput 会把「替换」变「追加」、把「替换成空选集」变 no-op')
    assert.match(body, /onWriteTarget\?\.\(targetId, nextText\)/, '写别的字段原样透传给页面')
    assert.match(body, /setPending\(''\)/, '写入后必须清输入框（不得依赖「打开对话框前必先失焦」这个偶然事实）')
    assert.match(body, /setSearchOnly\(false\)/, '写入后 searchOnly 必须复位')
  })
})

// B17：single 粘贴多值只取第一个
describe('B17：粘贴识别', () => {
  it('粘贴 model1,model2 ⇒ 两条；single 只取第一个（无逗号）', () => {
    const pasted = parseModelList('model1,model2')
    assert.deepEqual(pasted, ['model1', 'model2'])
    const many = mergeModelList('', pasted, 'append')
    assert.equal(parseModelList(many).length, 2)
    const one = pasted[0]
    assert.equal(parseModelList(one).length, 1, 'single 字段粘贴多值必须只剩一条')
    assert.equal(one.includes(','), false, 'mapped_model 上 wire 不能出现逗号（否则存成不存在的模型名）')
  })

  it('组件粘贴分支：含逗号才接管；single 取 pasted[0]，其余 append', () => {
    const body = slice(input, 'onPaste={e => {', '}}')
    assert.match(body, /if \(!text\.includes\(','\)\) return/, '不含逗号 = 单个模型名，走浏览器默认')
    assert.match(body, /const pasted = parseModelList\(text\)/)
    assert.match(body, /if \(pasted\.length === 0\) return/, '空/纯逗号粘贴不得吞掉默认行为')
    assert.match(body, /e\.preventDefault\(\)/)
    assert.match(body, /single \? pasted\[0\] : mergeModelList\(value, pasted, 'append'\)/,
      'single 只取第一个；其余 append（全部识别进列表，含最后一段）')
    assert.match(body, /setPending\(''\)/, '粘贴后输入框清空')
    assert.match(body, /setSearchOnly\(false\)/)
  })
})

// B15：web/AGENTS.md 登记
describe('B15：web/AGENTS.md 登记了本单的五条不变量', () => {
  const agents = readFileSync(`${SRC_ROOT}/../AGENTS.md`, 'utf8')

  it('五条都有对应记号（已删函数 / searchOnly / onApply / pending / flushPending）', () => {
    // 同样刻意拼接：本文件在 `web/src` 内，写死字面量会被 B4 的零引用扫描命中（web/AGENTS.md 要求留注释）。
    assert.ok(agents.includes(['complete', 'Model', 'Name'].join('')), '第 1 条：三个旧函数已删、lastIndexOf 零容忍')
    assert.match(agents, /searchOnly/, '第 2 条：四态（value/pending/searchOnly/expanded）')
    assert.match(agents, /onApply/, '第 3 条：上游 onApply 直接 onChange，不过 commitModelInput')
    assert.match(agents, /flushPending/, '第 5 条：pending 的消费路径')
    assert.match(agents, /keepPreviousData/, '第 4 条：keepPreviousData 白名单那条还在')
  })

  it('keepPreviousData 那条的搜索词来源写成 pending（不再是「文本最后一段」）', () => {
    const line = agents.split('\n').find(l => l.trimStart().startsWith('- `keepPreviousData`')) ?? ''
    assert.match(line, /model-list-input\.tsx[^\n]*pending/, `keepPreviousData 条目必须写明 model-list-input 的搜索词来自 pending：${line}`)
    assert.equal(/末段|最后一段/.test(line), false, '搜索词来源已经不是「文本最后一段」，旧措辞不得残留')
  })
})

// —— 候选行的「已添加」标注与 toggle（spec model-candidate-toggle §8 C1–C5）——
//
// 用户裁决：已添加的模型要在候选里**标出来**（✓ + 「已添加」+ 置灰 + `aria-pressed`），
// **点它 = 从列表移除**（toggle，不是无操作）；候选**不因已添加而被过滤**（要能看见、能取消）。
// 形状钉子按 §8 的**窄切片**写：不钉 `candidates.map(` 调用点（format-fragile），
// 「候选不许过滤」由 C1 的 `addedSet` 计数单向兜住。

describe('C1：已添加判定只有一处，且是 chips 的派生量', () => {
  it('new Set(chips) 与 addedSet.has(c.model) 各恰 1 处，addedSet 全文恰 2 次（声明 + 使用）', () => {
    assert.equal(count(input, /new Set\(chips\)/g), 1,
      `「是否已在列表」必须从 chips 派生一次（不是新判据、不新增状态），实得 ${count(input, /new Set\(chips\)/g)}`)
    assert.equal(count(input, /addedSet\.has\(c\.model\)/g), 1,
      `候选行的已添加判定必须恰 1 处，实得 ${count(input, /addedSet\.has\(c\.model\)/g)}`)
    assert.equal(count(input, /addedSet/g), 2,
      `addedSet 只能出现 2 次（声明 + 使用）；第三次就是第二份判据（例如另写 chips.includes），实得 ${count(input, /addedSet/g)}`)
  })
})

describe('C2：候选行渲染（已添加 = 标出 + 点击移除）', () => {
  it('① 候选行按钮仍拦 mousedown（否则点一下输入框先失焦、搜索词被提交）', () => {
    const start = input.indexOf('<button')
    assert.ok(start >= 0, '找不到候选行 <button>')
    const end = input.indexOf('aria-pressed', start)
    assert.ok(end > start && end - start < 800, `切片失败或过宽：<button → aria-pressed（${end - start}）`)
    const body = input.slice(start, end)
    assert.match(body, /onMouseDown=\{e => e\.preventDefault\(\)\}/,
      '候选行必须拦 mousedown：不拦会先失焦，把框内搜索词提交进列表（审计路径 3）')
  })

  it('② aria-pressed={added} 全文恰 1 处（开关态由派生量 added 表达）', () => {
    assert.equal(count(input, /aria-pressed=\{added\}/g), 1,
      `已添加行的开关态必须恰 1 处 aria-pressed={added}，实得 ${count(input, /aria-pressed=\{added\}/g)}`)
  })

  it('③ 点击语义：已添加 → unpickCandidate，否则 pickCandidate（三目字面量恰 1 处）', () => {
    assert.equal(count(input, /added \? unpickCandidate\(c\.model\) : pickCandidate\(c\.model\)/g), 1,
      `候选行的点击语义必须是 added ? unpickCandidate : pickCandidate（toggle），实得 ${count(input, /added \? unpickCandidate\(c\.model\) : pickCandidate\(c\.model\)/g)}`)
  })

  it('④ 已添加行渲染 ✓ + 「已添加」文案，且以它**替换** provider（窄容器优先保住模型名）', () => {
    const start = input.indexOf('{added &&')
    assert.ok(start >= 0, '找不到已添加行的标记块 {added &&')
    const end = input.indexOf('</button>', start)
    assert.ok(end > start && end - start < 800, `切片失败或过宽：{added && → </button>（${end - start}）`)
    const tail = input.slice(start, end)
    // provider 那一行必须由 !added 门住：已添加行里不出现 c.provider（两枚 shrink-0 会把唯一可缩的模型名挤到 2–3 字符）。
    const providerAt = tail.indexOf('{!added &&')
    assert.ok(providerAt > 0, 'provider 必须由 !added 门住：已添加行不得渲染 provider（templates.tsx 的 single 行内容盒 ≈120px）')
    const addedBlock = tail.slice(0, providerAt)
    assert.match(addedBlock, /t\('templates\.modelPicker\.added'\)/, '已添加行必须写出「已添加」文案（只有图标用户读不出状态）')
    assert.match(addedBlock, /<Check /, '已添加行必须有 ✓ 图标（lucide-react 的 Check）')
    assert.equal(/c\.provider/.test(addedBlock), false,
      '已添加分支里不得出现 c.provider：此时「✓ 已添加」是更高优先信息，模型名不能被挤掉')
    assert.match(tail, /\{!added && c\.provider !== ''/, 'provider 只在未添加行渲染（未添加行照旧）')
  })

  it('⑤ 已添加行的 title 说明「再点 = 移除」（复用 chip × 文案），未添加行不挂 title', () => {
    const tags = openTags(input, 'button')
    assert.equal(tags.length, 1, `候选行必须是唯一的 <button>（chip/折叠/清空都是 <Button>），实得 ${tags.length}`)
    const tag = tags[0] ?? ''
    assert.match(tag, /title=\{added \? t\('templates\.modelPicker\.removeChip', \{ model: c\.model \}\) : undefined\}/,
      '已添加行必须用 title 说明「再点 = 移除」（置灰 + ✓ 只说明「已在列表」，说明不了能取消）；未添加行 title=undefined')
    assert.match(tag, /aria-pressed=\{added\}/, '开关态仍是 aria-pressed={added}')
  })
})

describe('C3：unpickCandidate 形状（移除后把框内文本重分类为搜索词）', () => {
  it('定义在 pickCandidate 之前，且形状固定（不借道 removeChip / pendingText）', () => {
    const startMarker = 'const unpickCandidate = (model: string) => {'
    const start = input.indexOf(startMarker)
    assert.ok(start >= 0, `找不到 ${startMarker}——它必须定义在 pickCandidate 之前（切片终点是 const pickCandidate = ）`)
    const end = input.indexOf('const pickCandidate = ', start)
    assert.ok(end > start && end - start < 400, `切片失败或过宽：unpickCandidate → pickCandidate（${end - start}）`)
    const body = input.slice(start, end).replace(/\s+/g, ' ')
    assert.match(body, /onChange\(removeModel\(value, model\)\)/,
      '移除必须走 removeModel(value, model)（replace 语义 + 规范化）')
    assert.match(body, /if \(single\) \{ ?setPending\(''\);? ?setSearchOnly\(false\);? ?\} else \{ ?setSearchOnly\(true\);? ?\}/,
      'toggle 后 searchOnly 必须重新分类：否则「打字 → 点已添加行移除 → 失焦」会把该模型加回来')
    for (const forbidden of ['removeChip', 'pendingText', 'flushPending']) {
      assert.equal(body.includes(forbidden), false,
        `unpickCandidate 不得借道 ${forbidden}：removeChip 会并进 pending 的文本/改 searchOnly，pendingText 是提交门`)
    }
  })
})

describe('C4：候选不因已添加而被过滤', () => {
  it("const candidates = candidatesQ.data ?? [] 恰 1 处，且派生段不含 .filter( / addedSet", () => {
    assert.equal(count(input, /const candidates = candidatesQ\.data \?\? \[\]/g), 1,
      `候选必须直接取查询结果，实得 ${count(input, /const candidates = candidatesQ\.data \?\? \[\]/g)}`)
    const start = input.indexOf('const candidates = ')
    assert.ok(start >= 0, '找不到 const candidates = ')
    const end = input.indexOf('const upstreamTargets', start)
    assert.ok(end > start && end - start < 800, `切片失败或过宽：const candidates = → const upstreamTargets（${end - start}）`)
    const body = input.slice(start, end)
    assert.equal(/\.filter\(/.test(body), false, '候选派生不得过滤（已添加项必须照样出现）')
    assert.equal(body.includes('addedSet'), false, '已添加派生量不得渗进候选派生（那会变成过滤/重排）')
  })

  it('select 投影仍是 r.rows.map(（服务端返回什么就展示什么）', () => {
    assert.equal(count(input, /select: r => r\.rows\.map\(/g), 1,
      `候选投影必须原样 map，实得 ${count(input, /select: r => r\.rows\.map\(/g)}`)
  })

  it('组件全文零过滤：.filter( / chips.includes( / value.includes( 一处也没有', () => {
    // 窄切片只看 `const candidates = …` 与投影，管不到**渲染处**：把渲染改成
    // `candidates.filter(c => !chips.includes(c.model)).map(…)` 既不碰 addedSet 也不碰派生段，
    // 只靠切片会静默全绿（P7 评审发现的假绿）。所以这一条按**组件全文**零计数：
    // `.filter(` = 不许过滤；`chips.includes(` / `value.includes(` = 不许另写第二份「是否已添加」判据。
    assert.equal(count(input, /\.filter\(/g), 0,
      `候选派生与渲染都不得过滤（已添加项必须照样出现，否则无法取消），实得 ${count(input, /\.filter\(/g)}`)
    assert.equal(count(input, /chips\.includes\(/g), 0,
      `不得另写 chips.includes(...)：是否已添加只有一个判据（addedSet 派生），实得 ${count(input, /chips\.includes\(/g)}`)
    assert.equal(count(input, /value\.includes\(/g), 0,
      `不得另写 value.includes(...)：是否已添加只有一个判据（addedSet 派生），实得 ${count(input, /value\.includes\(/g)}`)
  })
})

describe('C5：pickCandidate（既有勾选路径）未被 toggle 改动牵连', () => {
  it('切片仍含 setSearchOnly(true)，且不引用 unpickCandidate', () => {
    const start = input.indexOf('const pickCandidate = ')
    assert.ok(start >= 0, '找不到 const pickCandidate = ')
    const end = input.indexOf('\n  }\n', start)
    assert.ok(end > start && end - start < 800, `切片失败或过宽：pickCandidate（${end - start}）`)
    const body = input.slice(start, end)
    assert.match(body, /setSearchOnly\(true\)/, '勾选后框内文本仍是搜索词（不得被失焦/回车提交）')
    assert.equal(body.includes('unpickCandidate'), false, 'pickCandidate 不得掺进移除逻辑（两条路径各自单一）')
  })
})
