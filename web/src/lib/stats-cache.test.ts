// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 「读缓存命中率」的两半守卫（spec stats-cache-accounting §8 A6 + A7）：
//   - A6 数值：分母 = 输入 + 缓存读 + 缓存写；脏入参（负 / NaN / Infinity）整体归零；
//     输出域 0–100；`cache_creation = 0` 时与旧内联式等价（历史行不跳变）。
//   - A7 形状：两个统计页的 `hitRate:` 右值都是**单行**裸 `cacheHitRate(...)` 调用，
//     **实参顺序为 `(input, cacheRead, cacheCreation)`**（不是「不含某个字面串」——
//     换序/换写法/多行的内联公式也必须抓住）。
// 两半缺一不可——单测能证明函数对，证明不了页面在用；tripwire 能证明页面在用，
// 证明不了数值。运行：`node --test src/lib/stats-cache.test.ts`（或 `pnpm test`）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { cacheHitRate } from './stats-cache.ts'

// 每条断言都过这个 helper：先钉「值」，再钉「值域在 0–100」——脏数据若漏出去，
// 典型症状不是算错一点点，而是给出 >100 或负值（右轴 domain=[0,100]，图会画到框外）。
const expectRate = (input: number, cacheRead: number, cacheCreation: number, expected: number) => {
  const r = cacheHitRate(input, cacheRead, cacheCreation)
  assert.ok(Number.isFinite(r), `命中率必须是有限数，实得 ${r}（入参 ${input}/${cacheRead}/${cacheCreation}）`)
  assert.ok(r >= 0 && r <= 100, `命中率必须落在 0–100，实得 ${r}（入参 ${input}/${cacheRead}/${cacheCreation}）`)
  assert.ok(Math.abs(r - expected) < 1e-3, `期望约 ${expected}，实得 ${r}（入参 ${input}/${cacheRead}/${cacheCreation}）`)
  return r
}

const expectZero = (input: number, cacheRead: number, cacheCreation: number) =>
  assert.equal(cacheHitRate(input, cacheRead, cacheCreation), 0,
    `脏/空入参必须整体归零，实得 ${cacheHitRate(input, cacheRead, cacheCreation)}（入参 ${input}/${cacheRead}/${cacheCreation}）`)

describe('cacheHitRate：分母含 cache_creation（spec §8 A6）', () => {
  it('(10,20,30) ⇒ 33.333…：缓存写计入分母（漏 cc 就得 66.7%）', () => {
    // 漏 cc = 20/(10+20) = 66.67%，正好是「命中率虚高」那类回归。
    expectRate(10, 20, 30, 33.3333)
  })

  it('(0,0,0) ⇒ 0：空分母不得产 NaN/Infinity', () => {
    expectZero(0, 0, 0)
  })

  it('(0,100,0) ⇒ 100：分母全是缓存读 = 满命中（上界可达，不额外钳）', () => {
    expectRate(0, 100, 0, 100)
  })

  it('(1,1,2) ⇒ 25：三个分量各占一份', () => {
    expectRate(1, 1, 2, 25)
  })

  it('(-10,5,0) ⇒ 0：脏入参整体归零——这里是与「逐参钳制」的分水岭', () => {
    // 逐参 `Math.max(0, x)` 会把 -10 钳成 0 ⇒ 5/(0+5)*100 = 100%（脏数据报「满命中」，
    // 比报 0 更误导）；「input + 分子分母都不钳」的写法会得 5/5*100 或负值。本函数
    // 的语义是：任一入参为负 ⇒ **整行**判脏 ⇒ 0。故此用例同时排除 100 与 -100。
    assert.notEqual(cacheHitRate(-10, 5, 0), 100, '不得把负输入钳成 0 后报满命中')
    expectZero(-10, 5, 0)
  })

  it('非有限入参（NaN / Infinity）⇒ 0：不得把 NaN 泄进图与 tooltip', () => {
    // NaN 若放过：NaN/(NaN+1)*100 = NaN ⇒ `NaN.toFixed(1)` 在 tooltip 里渲染 "NaN%"。
    expectZero(Number.NaN, 1, 0)
    expectZero(Infinity, 1, 0)
    // 三个位置各脏一次（任一位漏判都会在这里露出来）。
    expectZero(1, Number.NaN, 0)
    expectZero(1, 1, Infinity)
    // -Infinity 也属非有限数。
    expectZero(-Infinity, 1, 0)
  })

  it('cc=0 时与旧式 cacheRead/(cacheRead+input) 逐值等价：历史 anthropic 行不跳变', () => {
    // 历史行 `cache_creation_tokens = 0`（生产账号 263 恒缺该字段），新式必须与旧式同一数，
    // 否则「口径修正」会顺手改掉历史区间的曲线高度。
    for (const [input, cacheRead] of [[100, 50], [0, 0], [1, 1], [74413, 119533], [0, 7]] as const) {
      const legacy = input + cacheRead > 0 ? (cacheRead / (cacheRead + input)) * 100 : 0
      expectRate(input, cacheRead, 0, legacy)
    }
  })
})

// ============================================================================
// 源码 tripwire（spec §8 A7）：两页共用同一函数，不各写一份内联公式
// ============================================================================
//
// 读源码而不是渲染：`pnpm run check` 不扫源码，`tsc -b` 也只认类型——把内联公式写回
// 页面（`cacheRead + input > 0 ? …`）在类型上完全合法，只有钉**赋值右值的形状**才抓得住。
// 只读 `web/` 内的文件：`Dockerfile` 的 web stage 只 `COPY web/ .` 后跑 `pnpm build`
// （内含 `node --test`），读仓库别处会让 web-only 树 ENOENT 把 docker build 直接搞挂
// （web/AGENTS.md 的硬约束）。
//
// 已知局限（spec 已登记）：只钉**赋值右值形状**——`hitRate:` 那一行（同一行，多行调用
// 即红）的右值必须是裸调用、**实参顺序固定为 `(input, cacheRead, cacheCreation)`**、
// 括号外不许出现算术/三目算子——函数内部实现由上面的纯函数单测负责；把同一调用写进
// 模板字面量、或留在不再被执行消费的死代码里，这类**非执行载体**仍可能蒙过源码级断言。
const readPage = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')

/**
 * stripComments 去掉 JS 注释、**保留字符串与模板字面量内容**（本地副本：写法同
 * `lib/probe-rule-grid.test.ts` 的字符串感知扫描器；本仓的源码形状断言不跨测试文件
 * 共享工具）。
 *
 * 为什么必须剥：几条断言都是对源码的文本匹配，而**注释里的字面量同样能满足它们**——
 * 页面若在注释里写 `cacheHitRate(input, cacheRead, r.CacheCreationTokens ?? 0)`，
 * 计数断言会假绿（2 处注释 + 0 处调用也算「有」）。反向也不能按 `//` 粗暴切：
 * 字符串/URL 里的 `//` 会被当成行注释开头，把真正的代码整段吞掉 ⇒ 变成反向假绿。
 * 所以只认「不在字符串里」的 `//` 与 `/* *\/`。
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

/**
 * 扫描 `hitRate:` 右值里**括号外**的算术/三目算子（`+ - * / % ?`）。
 *
 * 判据只看括号外：命中率算式必须整体封在 `cacheHitRate(...)` 的**实参**里——实参自己可以
 * 带 `??`（如 `r.CacheCreationTokens ?? 0`）或三目，那是取数写法，不是页面在重算命中率。
 * 括号外出现任一个 ⇒ 页面拿函数结果又做了运算/分支（`cacheHitRate(...) / 100`、
 * `cacheHitRate(...) ?? 0`、`cacheHitRate(...) > 50 ? …`），即内联公式的变体。
 */
const firstUnparenthesizedOperator = (rhs: string): string | null => {
  const OPERATORS = '+-*/%?'
  let depth = 0
  for (const ch of rhs) {
    if (ch === '(') {
      depth++
    } else if (ch === ')') {
      depth = Math.max(0, depth - 1)
    } else if (depth === 0 && OPERATORS.includes(ch)) {
      return ch
    }
  }
  return null
}

const PAGES = [
  { name: '管理台统计页（pages/stats.tsx）', rel: '../pages/stats.tsx' },
  { name: '用户台统计页（pages/user/stats.tsx）', rel: '../pages/user/stats.tsx' },
] as const

describe('源码 tripwire：两个统计页共用 lib/stats-cache.ts 的 cacheHitRate（spec §8 A7）', () => {
  for (const page of PAGES) {
    it(`${page.name}：恰 1 处 cacheHitRate( 调用，且 import 自 @/lib/stats-cache`, () => {
      const raw = readPage(page.rel)
      // 形状断言在剥掉注释的代码上做：注释不是代码，证明不了页面在调用谁。
      const code = stripComments(raw)
      const calls = code.split('cacheHitRate(').length - 1
      assert.equal(calls, 1, `应恰有 1 处 cacheHitRate( 调用，实得 ${calls} 处（内联公式回归或重复调用）`)
      // 导入也必须来自唯一实现（不许在页面里另定义同名局部函数冒充）。
      assert.match(code, /from '@\/lib\/stats-cache'/,
        '页面必须从 @/lib/stats-cache 导入 cacheHitRate（唯一实现）')
    })

    it(`${page.name}：剥注释后 \`hitRate: {\` 恰 1 处（chartConfig 图例，判别器）`, () => {
      const code = stripComments(readPage(page.rel))
      // 判别器：`chartConfig` 里有一项 `hitRate: { label: …, color: … }`（图例，与 chartData
      // 的赋值无关，每页都有）。钉住它 = 钉住「这页的图表确实还声明着 hitRate 系列」，于是
      // 下面那条 `hitRate: cacheHitRate(` 命中的就只能是 chartData 的赋值；图例键被删或改名
      // 时这里先红，不让「唯一一处 hitRate:」指向说不清的目标。
      const legends = code.split('hitRate: {').length - 1
      assert.equal(legends, 1,
        `chartConfig 的 \`hitRate: {\` 图例项应恰 1 处，实得 ${legends} 处（判别器失效：图例键被删/改名，或页面结构改了）`)
    })

    it(`${page.name}：剥注释后 \`hitRate: cacheHitRate(\` 恰 1 处（chartData 的唯一赋值）`, () => {
      const code = stripComments(readPage(page.rel))
      // 钉「赋值给 hitRate 的是谁」，而不是「源码里出现过哪个字面串」：换序
      // （`input + cacheRead`）、换算子、`reduce` 这类内联写法都过不了这一条。
      const assignments = code.split('hitRate: cacheHitRate(').length - 1
      assert.equal(assignments, 1,
        `应恰有 1 处 \`hitRate: cacheHitRate(\` 赋值，实得 ${assignments} 处（内联公式回归或重复赋值）`)
    })

    it(`${page.name}：\`hitRate:\` 的右值是单行裸 cacheHitRate(input, cacheRead, ...)`, () => {
      const code = stripComments(readPage(page.rel))
      const marker = 'hitRate: cacheHitRate('
      const at = code.indexOf(marker)
      assert.notEqual(at, -1,
        '未找到 `hitRate: cacheHitRate(` 赋值（命中率被内联？应改调 cacheHitRate(input, cacheRead, cacheCreation)）')
      // 右值 = 从 `cacheHitRate(` 到这个赋值所在行的行尾（要求**单行**：函数名与
      // `hitRate:` 同行——多行调用会在这里红，见下文 `\),?$` 判据）。
      const rhsStart = at + 'hitRate: '.length
      const lineEnd = code.indexOf('\n', rhsStart)
      const rhs = code.slice(rhsStart, lineEnd === -1 ? code.length : lineEnd).trimEnd()
      assert.match(rhs, /^cacheHitRate\(.*\),?$/,
        `\`hitRate:\` 的右值必须是**单行**裸 \`cacheHitRate(...)\` 调用（形如 cacheHitRate(input, cacheRead, cacheCreation)），实得：${JSON.stringify(rhs)}`)
      // 实参顺序也是判据的一部分：`cacheHitRate(input, cc, cacheRead)` 这种换序调用
      // 语法合法、类型也合法（三个参数同为 number），只有钉住前缀才抓得到（评审 B-Nit-3）。
      assert.match(rhs, /^cacheHitRate\(input,\s*cacheRead,/,
        `\`hitRate:\` 的实参顺序必须是 (input, cacheRead, cacheCreation)——换序不会报错但会把缓存写当读命中，实得：${JSON.stringify(rhs)}`)
      // 括号外再出现算子 ⇒ 页面在函数结果上又动了手，等于内联公式的变体。
      const operator = firstUnparenthesizedOperator(rhs)
      assert.equal(operator, null,
        `\`hitRate:\` 的右值在括号外出现了 \`${operator}\`：命中率算式必须整体封在 cacheHitRate 内部（实参里的 \`??\` 不参与判据），实得：${JSON.stringify(rhs)}`)
    })
  }
})
