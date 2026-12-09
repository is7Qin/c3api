// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 模板模型字段的两半守卫：
//   - 判据：`lib/model-list.ts` 的纯文本函数（解析/合并/补全/过滤）与
//     `lib/template-extensions.ts` 的静态通道谓词——逗号文本是唯一真值，候选/勾选只做
//     「并入 → 规范化 → 回写文本」；
//   - 形状：接线真的这么用——三处模型字段是 `ModelListInput`、候选点击替换未提交片段
//     （`completeModelName`）、候选查询不带 `mode`、两个新组件不自己 split 文本、
//     静态通道的凭据类型集合在生产源码里**恰好一处**。
// 两半缺一不可：单测能证明函数判得对，证明不了页面在用它；tripwire 能证明在用，
// 证明不了判据本身。运行：`node --test src/lib/model-list.test.ts`。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync, readdirSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { completeModelName, filterModelList, mergeModelList, parseModelList, pendingModelTerm } from './model-list.ts'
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

describe('completeModelName：候选点击替换「正在输入的片段」', () => {
  it('没有逗号时整串就是要替换的片段（含空文本）', () => {
    assert.equal(completeModelName('', 'gpt-4o'), 'gpt-4o')
    assert.equal(completeModelName('gp', 'gpt-4o'), 'gpt-4o', '半截词不得留在字段里')
  })

  it('逗号前已提交的条目原样保留，只有最后一段被替换', () => {
    assert.equal(completeModelName('gpt-4o, gp', 'gpt-4o-mini'), 'gpt-4o, gpt-4o-mini')
    assert.equal(completeModelName('a,', 'b'), 'a, b', '尾部逗号 = 空片段，接在后面即可')
  })

  it('已提交条目一个都不丢（append 语义，不是 replace）', () => {
    // 改成 mergeModelList(committed, [picked], 'replace') 会得到 'gpt-4o-mini'：用户
    // 已填的模型名被静默清空，本条即红。
    assert.equal(completeModelName('a, b, c, gp', 'd'), 'a, b, c, d')
    assert.deepEqual(parseModelList(completeModelName('a, b, gp', 'c')), ['a', 'b', 'c'])
  })

  it('重复选中已提交的模型名不产生重复条目（精确去重）', () => {
    assert.equal(completeModelName('a, b, a', 'a'), 'a, b')
  })
})

describe('pendingModelTerm：候选搜索词 = 最后一段的 trim', () => {
  it('没有逗号时整串就是未提交片段（空文本 ⇒ 空串，不搜）', () => {
    assert.equal(pendingModelTerm(''), '')
    assert.equal(pendingModelTerm('gp'), 'gp')
  })

  it('有逗号时只取最后一段（前面的条目是已提交区，不是搜索词）', () => {
    assert.equal(pendingModelTerm('a, b'), 'b')
    assert.equal(pendingModelTerm('gpt-4o, gp'), 'gp')
  })

  it('尾部逗号 / 尾随空白 = 没有正在输入的词', () => {
    assert.equal(pendingModelTerm('a, '), '')
    assert.equal(pendingModelTerm('a,'), '')
  })

  it('两端空白被去掉（搜索服务端要求词本身干净）', () => {
    assert.equal(pendingModelTerm('  b  '), 'b')
  })

  it('与 completeModelName 同源：被替换的那一段就是这里返回的搜索词', () => {
    // 两处各写一次 lastIndexOf 时最坏的后果：搜「b」却替换掉「a, b」之前的段。
    const text = 'a, b'
    assert.equal(completeModelName(text, 'c'), 'a, c')
    assert.equal(pendingModelTerm(text), 'b')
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
  // 与 templates.tsx 的 CREDENTIAL_TYPES 同一份六值列表（下方形状断言钉住数组本体）。
  const CREDENTIAL_TYPES = ['api_key', 'responses-special', 'codex-oauth', 'codex-pat', 'bps', 'custom']

  it('三真：api_key / responses-special / custom', () => {
    for (const ct of ['api_key', 'responses-special', 'custom']) {
      assert.equal(canFetchUpstreamModels(ct), true, `${ct} 走静态通道，必须为真`)
    }
  })

  it('三假：codex-oauth / codex-pat / bps（凭据在 ext，需要交换流程）', () => {
    for (const ct of ['codex-oauth', 'codex-pat', 'bps']) {
      assert.equal(canFetchUpstreamModels(ct), false, `${ct} 拿不到可直接请求的 bearer，必须为假`)
    }
  })

  it('六个值里恰好三个为真（多一个就说明判据集合被放宽）', () => {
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
})

// —— 源码形状（剥注释后断言）——
//
// 读源码而不是渲染：本仓没有组件测试设施（不引入 jsdom/RTL），而 `tsc -b` 只认类型——
// 把 `<ModelListInput>` 换回裸 `<Input>`、把 `mergeModelList` 换成手写拼接、把静态通道
// 判据在页面里再抄一份，类型上全部合法，只有钉**源码形状**才抓得住。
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

  it('templates.tsx 的六值 CREDENTIAL_TYPES 仍在此处（上面单测的六值清单依托它）', () => {
    const groups = literalGroups(code('pages/templates.tsx'))
    const six = groups.find(g => sameSet(g, ['api_key', 'responses-special', 'codex-oauth', 'codex-pat', 'bps', 'custom']))
    assert.ok(six, 'templates.tsx 的 CREDENTIAL_TYPES 六值数组不见了（凭据类型的 UI 集合是它）')
    assert.equal(six.length, 6)
  })
})

describe('模型字段接线（形状）', () => {
  const input = code('components/model-list-input.tsx')
  const dialog = code('components/upstream-models-dialog.tsx')
  const page = code('pages/templates.tsx')

  it('三处模型字段都用 ModelListInput（models / format_models[] / mapped_model）', () => {
    const uses = [...page.matchAll(/<ModelListInput\b/g)]
    assert.equal(uses.length, 3, `templates.tsx 里 ModelListInput 必须恰好 3 处，实得 ${uses.length}`)
    // mapped_model 是单值口径：那一处必须带 single。
    assert.match(page, /<ModelListInput[\s\S]{0,200}?single[\s\S]{0,200}?mapped_model/)
    // 裸 Input 不得再绑模型文本（否则候选/回写就绕过了唯一文本函数）。
    assert.equal(/modelsText: e\.target\.value/.test(page), false,
      'modelsText 仍被裸 Input 的 onChange 直写：候选/回写会绕过 mergeModelList')
  })

  it('候选/勾选只经 mergeModelList 回写，不引入第三套文本解析', () => {
    for (const [rel, src] of [['components/model-list-input.tsx', input], ['components/upstream-models-dialog.tsx', dialog]] as const) {
      assert.match(src, /mergeModelList\(/, `${rel} 必须用 mergeModelList 算新文本`)
      assert.equal(/\.split\(/.test(src), false, `${rel} 不得自己 split 逗号文本（第三套解析）`)
    }
    assert.match(input, /parseModelList\(value\)/, 'chips 必须是文本的只读投影')
  })

  it('候选点击替换未提交片段（形状）：pick 必须走 completeModelName，不得整串 append', () => {
    // 只有 completeModelName 知道「最后一段未提交」，`mergeModelList(value, …)` 会连
    // 半截词一起留下；单测证明函数判得对，这条证明组件真的在用它。
    assert.match(input, /completeModelName\(value, model\)/,
      '候选点击必须替换未提交片段（completeModelName），且 append 语义（\'replace\' 会清空已填模型名）；' +
      '直接 mergeModelList(value, [model], …) 会把用户没打完的半截词留成模型名')
  })

  it('候选词只从 lib 的 pendingModelTerm 推导（组件不自己切逗号文本）', () => {
    // 「未提交片段 = 最后一个逗号之后」是**一条**规则：搜索词与「点击替换哪一段」必须
    // 同源，否则会搜一个词、换另一段（页面上只表现为「点了没反应」）。
    assert.match(input, /pendingModelTerm\(/,
      '候选搜索词必须来自 lib/model-list.ts 的 pendingModelTerm（与 completeModelName 同源）')
    assert.equal(/lastIndexOf/.test(input), false,
      '组件里又出现 lastIndexOf：切分判据分叉成第二份，pendingModelTerm 就不再是唯一来源')
  })

  it('候选查询：服务端搜索 + 匹配度排序 + 不带 mode + 300ms 防抖 + keepPreviousData', () => {
    assert.match(input, /api\.listPriceEntries\(\{ model: searchTerm, sort: 'relevance', page_size: 20, page: 1 \}\)/)
    assert.match(input, /placeholderData: keepPreviousData/)
    assert.match(input, /useDebounced\(term, 300\)/)
    // 匹配度排序在服务端；`mode` 是价格档位过滤，模型名在 price_entries 里唯一 ⇒ 带了只会漏候选。
    const callLine = input.slice(input.indexOf('api.listPriceEntries(')).split('\n')[0] ?? ''
    assert.equal(/[{,\s]mode\s*:/.test(callLine), false, `候选查询不得带 mode：${callLine}`)
    // 空词不发请求（匹配度排序要求词非空）。
    assert.match(input, /const canSearch = [^\n]*searchTerm !== ''/)
  })

  it('输入框不 unmount、批量模式退化为纯文本、上游入口按静态通道收敛', () => {
    // 候选面板是输入框下方的一块 div，点候选用 mousedown 的 preventDefault 保焦点。
    assert.match(input, /onMouseDown=\{e => e\.preventDefault\(\)\}/)
    assert.match(input, /onBlur=\{\(\) => setPickerOpen\(false\)\}/)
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
