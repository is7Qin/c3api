// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 日志耗时列派生指标的两半守卫（spec logs-latency-tps-cache-hit §8）：
//   - A1/A2 数值：TPS 判据（解码窗口 = 总耗时 − TTFT）与命中率判据（复用 cacheHitRate；
//     `cr > 0` 才显示、脏值不落成 0/100）。
//   - A4/A5 形状：两个日志页各**恰 1 处** `<LatencyMetricsLine`，且必须落在**用量 Tab**
//     的耗时格内（不是错误 Tab、不是格子外）；`components/log-display.tsx` 里判据/格式化/
//     i18n 三个单点调用各 1 处。
// 两半缺一不可——单测能证明判据对，证明不了页面在用；tripwire 能证明页面在用，证明不了
// 数值。运行：`node --test src/lib/log-metrics.test.ts`。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { latencyMetrics, type RowFields } from './log-metrics.ts'
import { cacheHitRate } from './stats-cache.ts'

describe('latencyMetrics：TPS 判据（spec §8 A1）', () => {
  it('(out=1000, lat=10000, ttft=2000) ⇒ 125：解码窗口 = 总耗时 − TTFT', () => {
    assert.equal(latencyMetrics({ OutputTokens: 1000, LatencyMS: 10000, TTFTMS: 2000 }).tps, 125)
  })

  it('ttft=null（非流式 / 历史行）⇒ null：不用端到端吞吐替代（D1）', () => {
    assert.equal(latencyMetrics({ OutputTokens: 1000, LatencyMS: 10000, TTFTMS: null }).tps, null)
    // 字段整个缺失（旧缓存行）同语义。
    assert.equal(latencyMetrics({ OutputTokens: 1000, LatencyMS: 10000 }).tps, null)
  })

  it('lat = ttft（解码窗口 0）与 lat < ttft（乱序）⇒ null：不得输出 Infinity 或负速率', () => {
    assert.equal(latencyMetrics({ OutputTokens: 1000, LatencyMS: 2000, TTFTMS: 2000 }).tps, null)
    assert.equal(latencyMetrics({ OutputTokens: 1000, LatencyMS: 1500, TTFTMS: 2000 }).tps, null)
  })

  it('out=0 ⇒ null；out / lat 缺失 ⇒ null', () => {
    assert.equal(latencyMetrics({ OutputTokens: 0, LatencyMS: 10000, TTFTMS: 2000 }).tps, null)
    assert.equal(latencyMetrics({ OutputTokens: -5, LatencyMS: 10000, TTFTMS: 2000 }).tps, null)
    assert.equal(latencyMetrics({ LatencyMS: 10000, TTFTMS: 2000 }).tps, null)
    assert.equal(latencyMetrics({ OutputTokens: 1000, TTFTMS: 2000 }).tps, null)
  })

  it('NaN / Infinity 入参 ⇒ null：不得落成 0 或 Infinity', () => {
    assert.equal(latencyMetrics({ OutputTokens: Number.NaN, LatencyMS: 10000, TTFTMS: 2000 }).tps, null)
    assert.equal(latencyMetrics({ OutputTokens: 1000, LatencyMS: Number.NaN, TTFTMS: 2000 }).tps, null)
    assert.equal(latencyMetrics({ OutputTokens: 1000, LatencyMS: 10000, TTFTMS: Number.NaN }).tps, null)
    // lat=Infinity 时 decodeMs 也是 Infinity：若只做「结果有限性」检查，
    // 1000 × 1000 / Infinity = 0 会静默变成「0 tok/s」这种看似合理的假值。
    assert.equal(latencyMetrics({ OutputTokens: 1000, LatencyMS: Infinity, TTFTMS: 2000 }).tps, null)
    assert.equal(latencyMetrics({ OutputTokens: Infinity, LatencyMS: 10000, TTFTMS: 2000 }).tps, null)
    assert.equal(latencyMetrics({ OutputTokens: 1000, LatencyMS: 10000, TTFTMS: -Infinity }).tps, null)
  })
})

describe('latencyMetrics：命中率判据（spec §8 A2）', () => {
  it('cr=0（含只有缓存写的行）⇒ null：不显示 0%（D2）', () => {
    assert.equal(latencyMetrics({ InputTokens: 100, CacheReadTokens: 0, CacheCreationTokens: 50 }).hitRate, null)
    assert.equal(latencyMetrics({ InputTokens: 100, CacheReadTokens: 0 }).hitRate, null)
    assert.equal(latencyMetrics({ InputTokens: 100, CacheReadTokens: null, CacheCreationTokens: 50 }).hitRate, null)
    assert.equal(latencyMetrics({ InputTokens: 100, CacheCreationTokens: 50 }).hitRate, null)
  })

  it('it=null（字段缺失）⇒ null：不按 0 代入（否则 cc=0 的行会显示 100.0% 假值）', () => {
    // cr 干净且 > 0，唯一的毛病是 it 缺失 ⇒ 只能 null。按 0 代入的实现会给
    // 100/(0+100+0) = 100% 的「满命中」，比 0% 更误导。
    assert.equal(latencyMetrics({ CacheReadTokens: 100 }).hitRate, null)
    assert.equal(latencyMetrics({ CacheReadTokens: 100, CacheCreationTokens: 0 }).hitRate, null)
  })

  it('脏入参（it<0 / cc<0 / NaN / Infinity）⇒ null：不得落 0 或 100', () => {
    // cacheHitRate 对脏入参整体归零 ⇒ v > 0 的门拦下；逐参钳制的实现会给出 100%。
    assert.equal(latencyMetrics({ InputTokens: -10, CacheReadTokens: 5, CacheCreationTokens: 0 }).hitRate, null)
    assert.equal(latencyMetrics({ InputTokens: 10, CacheReadTokens: 5, CacheCreationTokens: -1 }).hitRate, null)
    assert.equal(latencyMetrics({ InputTokens: Number.NaN, CacheReadTokens: 5 }).hitRate, null)
    assert.equal(latencyMetrics({ InputTokens: 10, CacheReadTokens: Number.NaN }).hitRate, null)
    assert.equal(latencyMetrics({ InputTokens: 10, CacheReadTokens: Infinity }).hitRate, null)
    assert.equal(latencyMetrics({ InputTokens: Infinity, CacheReadTokens: 5 }).hitRate, null)
  })

  it('有效行 ⇒ 与 cacheHitRate(it, cr, cc ?? 0) **同参同值**（不新建第二套公式）', () => {
    const rows: RowFields[] = [
      { InputTokens: 100, CacheReadTokens: 50, CacheCreationTokens: 50 },
      { InputTokens: 0, CacheReadTokens: 100, CacheCreationTokens: 0 },
      // cc 缺失 ⇒ 按 0 代入（语义即「本行无缓存写」）。
      { InputTokens: 74413, CacheReadTokens: 119533 },
    ]
    for (const row of rows) {
      const expected = cacheHitRate(row.InputTokens!, row.CacheReadTokens!, row.CacheCreationTokens ?? 0)
      const got = latencyMetrics(row).hitRate
      assert.equal(got, expected, `命中率必须与 cacheHitRate 同值：行 ${JSON.stringify(row)} 期望 ${expected}，实得 ${got}`)
      assert.ok((got ?? 0) > 0, `干净且 cr > 0 的行必须显示命中率：行 ${JSON.stringify(row)} 实得 ${got}`)
    }
  })

  it('两段各自独立：TTFT 缺失只跳过 TPS，命中率照常（命中率不被流式门罩住）', () => {
    const m = latencyMetrics({ TTFTMS: null, LatencyMS: 10000, OutputTokens: 1000, InputTokens: 100, CacheReadTokens: 50 })
    assert.equal(m.tps, null)
    assert.equal(m.hitRate, cacheHitRate(100, 50, 0))
  })
})

// ============================================================================
// 源码 tripwire（spec §8 A4 / A5）：单点位置 + 用量格锚点
// ============================================================================
//
// 读源码而不是渲染：本仓没有 jsdom/RTL，函数级单测看不见「这一行渲染在哪个格子」。
// 只读 `web/` 内的文件：`Dockerfile` 的 web stage 只 `COPY web/ .` 后跑 `pnpm build`
// （内含 `node --test`），读仓库别处会让 web-only 树 ENOENT 把 docker build 搞挂
// （web/AGENTS.md 的硬约束）。
const readSrc = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')

/**
 * stripComments 去掉 JS 注释、**保留字符串与模板字面量内容**（本地副本：写法同
 * `lib/stats-cache.test.ts` 的字符串感知扫描器；本仓的源码形状断言不跨测试文件共享工具）。
 *
 * 为什么必须剥：几条断言都是对源码的文本匹配，而**注释里的字面量同样能满足它们**——
 * 页面若在注释里写 `<LatencyMetricsLine`，计数断言会假绿（1 处注释 + 0 处渲染也算「有」）。
 * 反向也不能按 `//` 粗暴切：字符串/URL 里的 `//` 会被当成行注释开头，把真正的代码整段
 * 吞掉 ⇒ 变成反向假绿。所以只认「不在字符串里」的 `//` 与 `/* *\/`。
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
  { name: '管理台日志页（pages/logs.tsx）', rel: '../pages/logs.tsx' },
  { name: '用户台日志页（pages/user/logs.tsx）', rel: '../pages/user/logs.tsx' },
] as const

describe('源码 tripwire：两个日志页只在用量 Tab 的耗时格渲染 LatencyMetricsLine（spec §8 A4）', () => {
  for (const page of PAGES) {
    it(`${page.name}：剥注释后 \`<LatencyMetricsLine\` 恰 1 处`, () => {
      const code = stripComments(readSrc(page.rel))
      const hits = code.split('<LatencyMetricsLine').length - 1
      assert.equal(hits, 1, `应恰有 1 处 <LatencyMetricsLine，实得 ${hits} 处（错误 Tab 的耗时格不许加）`)
    })

    it(`${page.name}：import 自 @/components/log-display，且花括号内含 LatencyMetricsLine`, () => {
      const code = stripComments(readSrc(page.rel))
      assert.match(code, /import \{[^}]*\bLatencyMetricsLine\b[^}]*\} from '@\/components\/log-display'/,
        '页面必须从 @/components/log-display 导入 LatencyMetricsLine（渲染单点；不许在页面里另定义同名组件冒充）')
    })

    it(`${page.name}：渲染点落在用量格「三元收尾之后、</TableCell> 之前」`, () => {
      const code = stripComments(readSrc(page.rel))
      // 锚点：用量格 TTFT 三元起点 → 最后一段 else 的开括号（第二分支写作
      // `) : l.LatencyMS != null ? (`，不含 `) : (`）→ 三元收尾 → 单元格闭合 → 渲染点。
      const ttftStart = code.indexOf('{l.TTFTMS != null ? (')
      const elseOpen = code.indexOf(') : (', ttftStart)
      const ternClose = code.indexOf(')}', elseOpen)
      const closeCell = code.indexOf('</TableCell>', ternClose)
      const metricsAt = code.indexOf('<LatencyMetricsLine')
      // 五处锚点**各自先自检存在**：`indexOf` 落空返回 -1，只写 `a < c` 会静默通过
      // （-1 < n 恒真）——那正是「锚点改名/删段落」类回归的假绿形态。
      assert.notEqual(ttftStart, -1, `${page.name}找不到用量格 TTFT 三元起点 \`{l.TTFTMS != null ? (\``)
      assert.notEqual(elseOpen, -1, `${page.name}找不到最后一段 else 的开括号 \`) : (\``)
      assert.notEqual(ternClose, -1, `${page.name}找不到三元收尾 \`)}\``)
      assert.notEqual(closeCell, -1, `${page.name}找不到三元收尾后的 \`</TableCell>\``)
      assert.notEqual(metricsAt, -1, `${page.name}找不到 \`<LatencyMetricsLine\``)
      // 下界不可省：嵌在 TTFT 的 `<div>` 内（或在总耗时行之后、`</div>` 之前）时，命中率
      // 就被流式门罩住了——非流式行永远看不到它。**不能**拿 `</div>` 当界：该块内 `</div>`
      // 出现 3 次，`indexOf` 先命中的是内层 flex 闭合 ⇒ 假绿。
      assert.ok(metricsAt > ternClose,
        `${page.name}的 <LatencyMetricsLine> 必须在该三元表达式**收尾之后**（不许嵌在 TTFT 分支/else 分支里）`)
      // 上界不可省：错误 Tab 的耗时格在同一个文件里天然满足「三元收尾之后」，而错误行类型
      // 在 RowFields 六个字段里只有 LatencyMS ⇒ 组件恒渲染 null：交付物归零，而 tsc/vite/
      // 全量测试全绿（先例见 usage-log-call-component.test.ts:61-62 的「计数对但包错位置」）。
      assert.ok(metricsAt < closeCell,
        `${page.name}的 <LatencyMetricsLine> 必须在**同一个用量格内**（不许落在 </TableCell> 之后/错误 Tab 的耗时格里）`)
    })

    it(`${page.name}：页面零内联判据/格式化（判据/格式化/渲染各只有一处实现）`, () => {
      const code = stripComments(readSrc(page.rel))
      for (const marker of ['latencyMetrics(', 'fmtTps(', 'fmtHitRate(', 'cacheHitRate(']) {
        assert.equal(code.includes(marker), false,
          `${page.name}不得自己调用 ${marker}：判据在 lib/log-metrics.ts、格式化在 components/fmt.ts、渲染在 components/log-display.tsx`)
      }
    })
  }
})

describe('源码 tripwire：log-display.tsx 是渲染/文案单点（spec §8 A5）', () => {
  it('剥注释后 latencyMetrics( / fmtTps( / fmtHitRate( / t(\'logs.latency.hit\') 各恰 1 处', () => {
    const code = stripComments(readSrc('../components/log-display.tsx'))
    for (const marker of ['latencyMetrics(', 'fmtTps(', 'fmtHitRate(', "t('logs.latency.hit')"]) {
      const hits = code.split(marker).length - 1
      assert.equal(hits, 1, `log-display.tsx 应恰有 1 处 ${marker}，实得 ${hits} 处（单点分叉或重复渲染）`)
    }
  })
})
