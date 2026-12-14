// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// K18「不回填」文案门（spec 2026-12-12-org-shared-balance K18）：
//
//   聚合桶前向推进，上线前无 `entity_type='org'` 行 ⇒ 组织统计**自上线起**；
//   V1 不做历史回填。**UI 不得出现「自上线起/数据从某日开始」之类提示**
//   （不打扰用户，空数据就按空数据渲染）；该事实只写在代码注释与 AGENTS 里。
//
// 为什么需要这条门：K18 的另一半（空数据 ⇒ 空数组、不报错）有用例，但「禁止提示
// 数据起点」此前**只有代码注释**——往 en/zh 各加一条 `sinceLaunch` 文案，整套
// `node --test` 仍全绿（裁决 probes §2-① 的变异证据）。本文件把禁用文案写成
// **可执行的、白名单式的**判据：每一条都带「为什么禁用」，测试即文档。
//
// 扫描范围（两条，故意分开）：
//   ① 全部 i18n **叶子值**（en/zh）——所有 UI 文案的最终来源，加一条就红；
//   ② org 相关页面/组件的**源码字符串面**（剥注释后）——防有人绕过 i18n 直接
//      写死提示（注释里出现「自上线起」是合法的：K18 明确要求把该事实写在注释里）。
//
// ⚠ web 的测试不得读 web/ 之外的文件（Dockerfile 的 web stage 只 COPY web/）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

import en from './en.ts'
import zh from './zh.ts'

type Dict = Record<string, unknown>

/** 递归收集 i18n 叶子（key 路径, 文案值）。 */
function leafValues(obj: Dict, prefix: string, out: { key: string; value: string }[] = []) {
  for (const [k, v] of Object.entries(obj)) {
    const path = prefix ? `${prefix}.${k}` : k
    if (v !== null && typeof v === 'object') leafValues(v as Dict, path, out)
    else if (typeof v === 'string') out.push({ key: path, value: v })
  }
  return out
}

// K18 禁用文案表（白名单式：逐条给「为什么禁用」）。匹配对象是 UI 可见文案。
// 允许的写法：空数据渲染空态文案（orgUsage.empty）、窗口说明（windowDays 的
// `{{days}}` 占位符）。禁用的写法 = 向用户解释「数据只有从某天起才有」。
const FORBIDDEN: { pattern: RegExp; why: string }[] = [
  { pattern: /自\s*上线\s*起/, why: 'K18 明令禁止「自上线起」提示（会暴露无回填的产品事实）' },
  { pattern: /上线起/, why: '「上线起」变体（同义提示，同样暴露数据起点）' },
  { pattern: /数据从.{0,12}开始/, why: '「数据从 X 开始」= 向用户解释数据起点（K18 禁止）' },
  { pattern: /历史数据(?:从|自|仅)/, why: '「历史数据从/自/仅…」= 数据起点提示（K18 禁止）' },
  {
    pattern: /since\s+(?:launch|going\s+live|go-live|it\s+went\s+live)/i,
    why: '「since launch」类英文提示 = 数据起点提示（K18 禁止，K18 只允许注释说明）',
  },
  {
    pattern: /data\s+(?:begins|starts|is\s+only\s+available)\s+(?:from|since|at)/i,
    why: '「data begins/starts from…」类英文提示 = 数据起点提示（K18 禁止）',
  },
]

/** 剥掉 JS/TS 注释（注释里写「自上线起」是 K18 要求的事实说明，不是违规文案）。 */
function stripComments(src: string): string {
  return src
    .replace(/\/\*[\s\S]*?\*\//g, '')
    .replace(/(^|[^:])\/\/.*$/gm, '$1')
}

// org 相关 UI 源码（报表展示面；新增 org 用量页面/组件必须登记在这里，否则本门禁
// 扫不到——用 require 式的显式清单而不是 glob，改名/搬迁会当场红）。
// org-member-selfservice S4 新增的邀请提示条（组织面文案的另一个展示面）同批登记。
const ORG_UI_FILES = [
  '../components/org-usage.tsx',
  '../components/invite-banner.tsx',
  '../pages/organizations.tsx',
  '../pages/user/organization.tsx',
  '../pages/user/stats.tsx',
]

const readSrc = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')

describe('K18：UI 不得提示「自上线起/数据从某日开始」', () => {
  const localized = [
    ...leafValues(en, 'en'),
    ...leafValues(zh, 'zh'),
  ]

  it('扫描面非空（门禁不得是空话）', () => {
    assert.ok(localized.length > 500, `i18n 叶子量异常（${localized.length}）`)
    assert.ok(FORBIDDEN.length > 0, '禁用文案表不得为空')
    for (const rel of ORG_UI_FILES) {
      assert.ok(stripComments(readSrc(rel)).length > 200, `${rel} 读取异常（扫描面为空）`)
    }
  })

  it('全部 i18n 叶子值不含禁用文案', () => {
    for (const { key, value } of localized) {
      for (const { pattern, why } of FORBIDDEN) {
        assert.ok(
          !pattern.test(value),
          `i18n 文案违规：${key} = ${JSON.stringify(value)}（匹配 ${pattern}）——${why}`,
        )
      }
    }
  })

  it('org 相关页面/组件源码（剥注释后）不含禁用文案', () => {
    for (const rel of ORG_UI_FILES) {
      const src = stripComments(readSrc(rel))
      for (const { pattern, why } of FORBIDDEN) {
        assert.ok(!pattern.test(src), `${rel} 源码出现禁用文案（匹配 ${pattern}）——${why}`)
      }
    }
  })

  it('空数据文案仍按空态渲染（K18 的另一半：不提示起点、不报错）', () => {
    // 展示件在空数组时渲染空态文案；这两个 key 必须存在（en/zh 键集一致由
    // locales.test.ts 守着）。本断言只钉「空态文案存在且不含禁用文案」。
    for (const key of ['en.orgUsage.empty', 'zh.orgUsage.empty']) {
      const [lang, ...rest] = key.split('.')
      const path = rest.join('.')
      const hit = localized.find(item => item.key === `${lang}.${path}`)
      assert.ok(hit, `缺少空态文案 ${key}`)
      for (const { pattern } of FORBIDDEN) assert.ok(!pattern.test(hit.value))
    }
  })
})
