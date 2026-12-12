// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 价格表排序判据的两半守卫：
//   - 数值：`pricingSortParams` 的三条规则（列头优先 / 默认视图 + 搜索词 → 匹配度 /
//     空词 → 既有缺省），以及「匹配度不带 order 键」这条容易回退的细节；
//   - 形状：`use-pricing-list.ts` 真的在用它——搜索词 300ms 防抖后才进查询键、请求参数
//     与查询键吃同一个防抖值、`model` 仍是输入原值（清除筛选不等 300ms）。
// 两半缺一不可：单测能证明函数判得对，证明不了列表在用它；tripwire 能证明列表在用，
// 证明不了判据本身。运行：`node --test src/lib/pricing-sort.test.ts`（或 `pnpm test`）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { pricingSortParams } from './pricing-sort.ts'

describe('pricingSortParams：选哪个排序交给服务端', () => {
  it('用户点过列头 ⇒ 完全按该列排，带用户选的方向（搜索词不参与）', () => {
    // 列头是显式意图：即使有搜索词，也不得被匹配度排序夺走。
    assert.deepEqual(pricingSortParams('updated_at', 'desc', 'gpt'),
      { sort: 'updated_at', order: 'desc' })
    // 升序同理（方向原样透传，不做「默认视图才 asc」的特判）。
    assert.deepEqual(pricingSortParams('model', 'asc', 'gpt-4o'),
      { sort: 'model', order: 'asc' })
  })

  it('默认视图 + 非空搜索词 ⇒ 按匹配度排序，且不带 order 键', () => {
    const p = pricingSortParams(null, 'desc', 'gpt-4o')
    assert.equal(p.sort, 'relevance')
    // 匹配度自带方向（最优在前）；带 order 会让调用方以为它有效。
    assert.equal(Object.hasOwn(p, 'order'), false,
      `匹配度排序不得带 order 键，实得 ${JSON.stringify(p)}（服务端对该排序值忽略 order，发出去只会误导）`)
    // 深层等价再钉一次：`order: undefined` 这种「自有键仍在」的写法也过不了。
    assert.deepEqual(p, { sort: 'relevance' })
  })

  it('默认视图 + 纯空白搜索词 ⇒ 既有缺省 model asc（不是匹配度）', () => {
    // 空白词按空词处理：服务端的匹配度排序要求词非空，白发一次必然 400。
    for (const blank of ['  \t', '   ', '\n\t ']) {
      assert.deepEqual(pricingSortParams(null, 'desc', blank), { sort: 'model', order: 'asc' },
        `纯空白词必须落到既有缺省，实得 ${JSON.stringify(pricingSortParams(null, 'desc', blank))}（词=${JSON.stringify(blank)}）`)
    }
  })

  it('默认视图 + 空搜索词 ⇒ 既有缺省 model asc（现状不变）', () => {
    assert.deepEqual(pricingSortParams(null, 'desc', ''), { sort: 'model', order: 'asc' })
  })

  it('默认视图下 order 不影响匹配度排序的结果', () => {
    // 列表状态的 order 缺省是 desc，用户可能一直没点过列头；判据必须与它无关，
    // 否则「相关性」会随一个对本排序无效的字段漂移。
    assert.deepEqual(pricingSortParams(null, 'asc', 'x'), pricingSortParams(null, 'desc', 'x'))
    assert.deepEqual(pricingSortParams(null, 'asc', 'x'), { sort: 'relevance' })
  })
})

// ============================================================================
// 源码 tripwire：列表状态机真的按防抖值查询，且排序值不在这里分叉
// ============================================================================
//
// 读源码而不是渲染：本仓没有组件测试设施（不引入 jsdom/RTL），而 `pnpm run build` 的
// `tsc -b` 只认类型——把 `queryKey` 换回 `model`（防抖失效、每键一次 `ILIKE '%x%'`，
// `model` 唯一索引服务不了前导通配）在类型上完全合法，只有钉**源码形状**才抓得住。
// 只读 `web/` 内的文件：`Dockerfile` 的 web stage 只 `COPY web/ .` 后跑 `pnpm build`
// （内含 `node --test`），读仓库别处会让 web-only 树 ENOENT 把 docker build 搞挂。
const readSource = () => readFileSync(new URL('./use-pricing-list.ts', import.meta.url), 'utf8')

/**
 * stripComments 去掉 JS 注释、**保留字符串与模板字面量内容**（本地副本：写法同
 * `lib/stats-cache.test.ts` 的字符串感知扫描器；本仓的源码形状断言不跨测试文件共享工具）。
 *
 * 为什么必须剥：下面的断言都是对源码的文本匹配，注释里的字面量同样能满足它们（注释里
 * 写一句 `pricingSortParams(` 或 `model: modelQuery` 就成了假绿）；反向也不能按 `//`
 * 粗暴切——字符串/URL 里的 `//` 会被当成行注释开头，把真正的代码整段吞掉。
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

// 取 `start` 到其后第一个 `end` 之间的片段（同一断言里只关心一个区域时用它收窄范围，
// 避免「文件里某处出现过」冒充「查询键里用的是它」）。
const region = (src: string, start: string, end: string): string => {
  const at = src.indexOf(start)
  assert.notEqual(at, -1, `未找到 \`${start}\`（改 web/src/lib/use-pricing-list.ts：${start} 被删或改名？）`)
  const stop = src.indexOf(end, at + start.length)
  assert.notEqual(stop, -1, `未找到 \`${start}\` 之后的 \`${end}\`（改 web/src/lib/use-pricing-list.ts：区域无法界定）`)
  return src.slice(at, stop)
}

describe('源码 tripwire：use-pricing-list.ts 按防抖值查询、排序判据不分叉', () => {
  it('搜索词经 useDebounced(model, 300) 后才进入查询', () => {
    const code = stripComments(readSource())
    // 300ms 与其它筛选输入的频率一致（见 lib/use-debounced.ts 注释）。
    assert.match(code, /useDebounced\(model,\s*300\)/,
      'use-pricing-list.ts 必须对搜索词做 `useDebounced(model, 300)`（否则每键一次前导通配 ILIKE）')
  })

  it('排序值由 lib/pricing-sort.ts 的唯一判据给出', () => {
    const code = stripComments(readSource())
    assert.match(code, /pricingSortParams\(/,
      'use-pricing-list.ts 必须调用 lib/pricing-sort.ts 的 pricingSortParams(...)（排序判据唯一实现）')
    assert.match(code, /from '@\/lib\/pricing-sort'|from '\.\/pricing-sort'/,
      'pricingSortParams 必须从 lib/pricing-sort.ts 导入（不许在状态机里另写一份判据）')
  })

  // 「调用了」还不够：把第三个实参换成输入原值 `model` 照样过得了上面那条，后果却是
  // 线上 400。三个实参的名字与位置一起钉住。
  it('排序判据的第三个实参是防抖值（不是输入原值），实参名与顺序都钉住', () => {
    const code = stripComments(readSource())
    const call = code.match(/pricingSortParams\([^)]*\)/)?.[0] ?? '(未找到调用)'
    // 锚到**解构赋值行**而不是「文件里出现过这三个实参」：后者挡不住「保留错误调用 +
    // 另加一条 `void pricingSortParams(activeSort, order, modelQuery)` 死调用」——死调用
    // 喂绿断言、线上仍打 400。`\s*` 与可选的尾逗号容忍格式化（折行/补尾逗号不改变语义，
    // 真实代码可能被 prettier 折成多行）。
    assert.match(code,
      /const\s*\{\s*sort\s*,\s*order:\s*ord\s*,?\s*\}\s*=\s*pricingSortParams\(\s*activeSort\s*,\s*order\s*,\s*modelQuery\s*,?\s*\)/,
      `排序判据必须由 use-pricing-list.ts 的 \`const { sort, order: ord } = pricingSortParams(activeSort, order, modelQuery)\` 一次解构得到；加了第二处调用或换了实参都算回归；实得：${call}`)
  })

  it('queryKey 用的是防抖后的 modelQuery（不是输入原值 model）', () => {
    const key = region(stripComments(readSource()), 'queryKey:', ']')
    assert.match(key, /model:\s*modelQuery/,
      `queryKey 必须以 modelQuery 参与缓存键，实得：${JSON.stringify(key)}（用 model 会让防抖失效：键逐键变化）`)
    // 反向断言：裸 `model` 作为键值即防抖被旁路（`model: modelQuery` 不算，故用词边界）。
    assert.doesNotMatch(key, /model:\s*model(?![\w])/,
      `queryKey 不得使用输入原值 model，实得：${JSON.stringify(key)}`)
    // 排序值也必须在键里：否则点列头不会触发新查询。
    assert.match(key, /sort\b/, 'queryKey 必须含 sort（排序变化要触发新查询）')
  })

  it('请求参数里的 model 同样取防抖值，order 原样透传', () => {
    const q = region(stripComments(readSource()), 'queryFn:', 'enabled')
    assert.match(q, /model:\s*modelQuery\s*\|\|\s*undefined/,
      `请求的 model 必须是 modelQuery（空词时不发该参数），实得：${JSON.stringify(q)}`)
    assert.match(q, /order:\s*ord/,
      `请求必须带上判据给出的 order（匹配度排序时它是 undefined，不入参），实得：${JSON.stringify(q)}`)
  })

  it('排序值字面量不出现在状态机里（判据只在 lib/pricing-sort.ts）', () => {
    const code = stripComments(readSource())
    const hits = (code.match(/relevance/gi) ?? []).length
    assert.equal(hits, 0,
      `use-pricing-list.ts 不得出现 relevance 字面量，实得 ${hits} 处：排序判据唯一在 web/src/lib/pricing-sort.ts 的 pricingSortParams，改那个文件`)
  })

  it('model 仍是输入原值（清除筛选即时可用），另外暴露 modelQuery', () => {
    const code = stripComments(readSource())
    // 状态类型里新增防抖值（调用方需要它判断「查询已跟上输入」时才有得读）。
    assert.match(code, /modelQuery:\s*string/,
      'PricingListState 必须声明 `modelQuery: string`（改 web/src/lib/use-pricing-list.ts）')
    const ret = code.slice(code.lastIndexOf('return {'))
    // `model` 与 `modelQuery` 双双返回：前者是输入框/`hasFilters` 的原值，后者是查询值。
    assert.match(ret, /^\s*model,\s*$/m,
      '返回对象必须仍含 `model`（输入原值——搜索框回显与 hasFilters 都读它）')
    assert.match(ret, /^\s*modelQuery,\s*$/m,
      '返回对象必须含 `modelQuery`（防抖后的查询值）')
    // 「清除筛选」按钮的可用性看原值，等 300ms 才亮等于点了没反应。
    assert.match(code, /const hasFilters = [^\n]*\bmodel\b/,
      'hasFilters 必须仍看 `model`（输入原值），不得改成 modelQuery')
  })
})
