// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 「读缓存命中率」的两半守卫（spec stats-cache-accounting §8 A6 + A7）：
//   - A6 数值：分母 = 输入 + 缓存读 + 缓存写；脏入参（负 / NaN / Infinity）整体归零；
//     输出域 0–100；`cache_creation = 0` 时与旧内联式等价（历史行不跳变）。
//   - A7 形状：两个统计页都消费 `cacheHitRate`，且不再各写一份内联公式。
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
// 页面（`cacheRead + input > 0 ? …`）在类型上完全合法，只有钉字面形状才抓得住。
// 只读 `web/` 内的文件：`Dockerfile` 的 web stage 只 `COPY web/ .` 后跑 `pnpm build`
// （内含 `node --test`），读仓库别处会让 web-only 树 ENOENT 把 docker build 直接搞挂
// （web/AGENTS.md 的硬约束）。
//
// 已知局限（spec 已登记）：只钉字面形状——把同一公式换个写法（如 `input + cacheRead`
// 换序、或用 `reduce`）抓不到；数值正确性由上面的纯函数单测负责，这里只保证
// 「页面确实调用了那个唯一实现」。
const readPage = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')

/**
 * stripComments 去掉 JS 注释、**保留字符串与模板字面量内容**（本地副本：写法同
 * `lib/probe-rule-grid.test.ts` 的字符串感知扫描器；本仓的源码形状断言不跨测试文件
 * 共享工具）。
 *
 * 为什么必须剥：两条断言都是对源码的文本匹配，而**注释里的字面量同样能满足它们**——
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

    it(`${page.name}：不再出现旧内联式 \`cacheRead + input\``, () => {
      const code = stripComments(readPage(page.rel))
      // 旧式特征串：`cacheRead + input > 0 ? (cacheRead / (cacheRead + input)) * 100 : 0`。
      // 分母缺 cache_creation ⇒ 命中率虚高；这条断言就是「内联公式不许回来」的 tripwire。
      assert.equal(code.includes('cacheRead + input'), false,
        '页面内联了旧命中率公式（分母缺 cache_creation），应改调 cacheHitRate(input, cacheRead, cacheCreation)')
    })
  }
})
