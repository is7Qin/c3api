// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// K17 窗口钩子收敛的**两半门禁**（spec org-member-selfservice S3.6 / A8）：
//
//   ① 纯判据（node --test 可跑）：`statsWindowErrorMaxDays` 取最紧上限、
//      `statsWindowDays` 的 caps → clamp → 错误回带 clamp；seed = `defaultStatsDays(0)`（= 30）。
//   ② 源码形状（web 无 jsdom，钩子行为无法渲染测）：三个统计页各**恰 1 次**
//      `useStatsWindow(`，且页面里不再直调 `maxDaysFromError(`/`clampStatsDays(`（直调只允许
//      出现在 `lib/stats-window.ts` 与定义它们的 `lib/stats-days.ts`）。
//
// ⚠ web 的测试不得读 web/ 之外的文件（Dockerfile 的 web stage 只 COPY web/）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync, readdirSync } from 'node:fs'

import { defaultStatsDays } from './stats-days.ts'
import {
  statsWindowDays,
  statsWindowErrorMaxDays,
  useStatsWindow,
} from './stats-window.ts'

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')

// 剥注释后再做「不得出现」类断言：注释里解释旧实现/旧写法是合法的，违规的是真调用。
// 字符串/模板字面量感知（本地副本，写法同 `lib/stats-cache.test.ts`）：页面注释里有
// `/api/admin/*` 这类带 `/*` 的字面量，按 `//` 粗暴切会吞掉整段真代码（假红/假绿）。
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

describe('A8 纯判据：错误回带的最紧上限', () => {
  it('多个错误取最紧（min），非统计错误与缺失/非法 max_days 一律跳过', () => {
    assert.equal(statsWindowErrorMaxDays([]), undefined)
    assert.equal(statsWindowErrorMaxDays([undefined, null, new Error('boom')]), undefined)
    assert.equal(statsWindowErrorMaxDays([{ maxDays: 30 }]), 30)
    assert.equal(statsWindowErrorMaxDays([{ maxDays: 0 }, { maxDays: -1 }, { maxDays: Number.NaN }]), undefined)
    assert.equal(statsWindowErrorMaxDays([{ maxDays: '30' }]), undefined, '只认 number，不做字符串嗅探')
    // 两个查询（usageQ + groupQ）各回带时取最紧的那个
    assert.equal(statsWindowErrorMaxDays([{ maxDays: 30 }, { maxDays: 7 }]), 7)
    assert.equal(statsWindowErrorMaxDays([{ maxDays: 180 }, new Error('other')]), 180)
  })

  it('取值函数（查询依赖 days ⇒ 错误只能在 effect 内读到）与直接值同义', () => {
    assert.equal(
      statsWindowErrorMaxDays([() => ({ maxDays: 30 }), () => undefined, () => ({ maxDays: 7 })]),
      7,
    )
    // 与直接值混用（effect 的依赖是标量 maxDays，两种形态都会收敛到同一上限）
    assert.equal(statsWindowErrorMaxDays([() => ({ maxDays: 90 }), { maxDays: 30 }]), 30)
  })
})

describe('A8 纯判据：caps → clamp → 错误回带 clamp', () => {
  it('seed 统一为 defaultStatsDays(0) = 30（无 caps / 无错误时初值不变）', () => {
    assert.equal(defaultStatsDays(0), 30)
    assert.equal(statsWindowDays(defaultStatsDays(0), 0, undefined), 30)
  })

  it('caps 上限生效：保留期调小 ⇒ 选择器收敛到上限；合法档位原样保留', () => {
    assert.equal(statsWindowDays(180, 7, undefined), 7, '上限比选择小时收敛到上限（缺省请求不该 400）')
    assert.equal(statsWindowDays(90, 30, undefined), 30)
    assert.equal(statsWindowDays(30, 180, undefined), 30, '合法档位不得被改写')
    assert.equal(statsWindowDays(90, 400, undefined), 90)
  })

  it('错误回带 max_days（K17 错误路径闭环）：caps 未到/过期时按 400 回带的上限收敛', () => {
    assert.equal(statsWindowDays(30, 0, 7), 7, 'caps 未到（maxDays=0）时错误回带仍要生效')
    assert.equal(statsWindowDays(30, 180, 7), 7, 'caps 过期（180）时以 400 回带的 7 为准')
    assert.equal(statsWindowDays(180, 0, 30), 30)
    assert.equal(statsWindowDays(90, 400, 180), 90, '错误上限内已是合法档位 ⇒ 原样保留')
  })

  it('保留期关闭（max_days=0 = 无上限）不裁剪用户选择', () => {
    assert.equal(statsWindowDays(3650, 0, undefined), 3650)
  })

  it('钩子导出存在且不直接暴露 maxDaysFromError/clampStatsDays（页面只 import 本模块）', () => {
    assert.equal(typeof useStatsWindow, 'function')
    const src = stripComments(read('./stats-window.ts'))
    assert.match(src, /export function useStatsWindow\(/)
    // 取值函数只能在 effect 内求值（渲染期读「稍后声明的查询结果」会 TDZ）⇒ 断言调用落在
    // useEffect 回调体内、且 effect 没有依赖数组（每次渲染后收敛，同值 bail out）。
    const hookBody = src.slice(src.indexOf('export function useStatsWindow('))
    assert.match(
      hookBody,
      /useEffect\(\(\) => \{\s*const errorMaxDays = statsWindowErrorMaxDays\(errors\)\s*setDays\(prev => statsWindowDays\(prev, maxDays, errorMaxDays\)\)\s*\}\)/,
      'errors 必须在 effect 内求值（不开依赖数组；渲染期求值会命中 TDZ）',
    )
    assert.ok(!/const errorMaxDays = statsWindowErrorMaxDays\(errors\)/.test(hookBody.slice(0, hookBody.indexOf('useEffect('))),
      '渲染期不得求值 errors')
  })
})

// 三个统计页：各恰 1 次 `useStatsWindow(`；错误源数量按 spec 逐页钉死（admin 弹窗两个）。
const PAGES = [
  {
    name: 'pages/organizations.tsx',
    rel: '../pages/organizations.tsx',
    // organizations.tsx 的 usageQ + groupQ 两个错误都传（spec S3.6 原文点名）
    call: 'useStatsWindow(defaultStatsDays(0), capsQ.data, () => usageQ.error, () => groupQ.error)',
  },
  {
    name: 'pages/user/organization.tsx',
    rel: '../pages/user/organization.tsx',
    call: 'useStatsWindow(defaultStatsDays(0), capsQ.data, () => usageQ.error)',
  },
  {
    name: 'pages/user/stats.tsx',
    rel: '../pages/user/stats.tsx',
    call: 'useStatsWindow(defaultStatsDays(0), capsQ.data, () => keyUsageQ.error)',
  },
] as const

// src 下全部 .ts/.tsx 源码（判断「全仓无直调」必须有全仓视图）。
// 排除测试文件（本文件自己就含被搜的字符串）与生成物。
function allSources(): { rel: string; src: string }[] {
  const root = new URL('../', import.meta.url)
  const out: { rel: string; src: string }[] = []
  for (const entry of readdirSync(root, { recursive: true, encoding: 'utf8' })) {
    const rel = entry.replaceAll('\\', '/')
    if (!rel.endsWith('.ts') && !rel.endsWith('.tsx')) continue
    if (rel.endsWith('schema.d.ts') || rel.endsWith('.test.ts') || rel.endsWith('.test.tsx')) continue
    out.push({ rel, src: readFileSync(new URL(rel, root), 'utf8') })
  }
  return out
}

describe('A8 源码形状：三处 useStatsWindow + 全仓无直调', () => {
  for (const page of PAGES) {
    it(`${page.name}：恰 1 次 useStatsWindow(，且 seed/错误都走共享钩子`, () => {
      const code = stripComments(read(page.rel))
      const calls = code.split('useStatsWindow(').length - 1
      assert.equal(calls, 1, `${page.name} 应恰有 1 次 useStatsWindow(，实得 ${calls}`)
      assert.ok(code.includes(page.call), `${page.name} 的调用形状偏离（应传 defaultStatsDays(0) 与指定错误）：${page.call}`)
      assert.match(code, /from '@\/lib\/stats-window'/, `${page.name} 必须从 @/lib/stats-window 导入 useStatsWindow`)
    })

    it(`${page.name}：不得直调 maxDaysFromError( / clampStatsDays(`, () => {
      const code = stripComments(read(page.rel))
      assert.equal(code.includes('maxDaysFromError('), false, `${page.name} 直接调用 maxDaysFromError（K17 收敛后只允许在 lib/stats-window.ts 内）`)
      assert.equal(code.includes('clampStatsDays('), false, `${page.name} 直接调用 clampStatsDays（K17 收敛后只允许在 lib/stats-window.ts 内）`)
    })
  }

  it('全仓非测试源码里，maxDaysFromError( / clampStatsDays( 只出现在 stats-window/stats-days', () => {
    const offenders = allSources()
      .filter(f => f.rel !== 'lib/stats-window.ts' && f.rel !== 'lib/stats-days.ts')
      .filter(f => {
        const code = stripComments(f.src)
        return code.includes('maxDaysFromError(') || code.includes('clampStatsDays(')
      })
      .map(f => f.rel)
      .sort()
    assert.deepEqual(offenders, [], `直调只允许在 lib/stats-window.ts（与定义它的 lib/stats-days.ts），违规：${offenders.join(', ')}`)
  })
})
