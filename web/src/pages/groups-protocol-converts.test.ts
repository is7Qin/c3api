// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// groups-protocol-converts.test.ts —— 协议转换方向下拉的**同源 tripwire**
// （spec resp-mess-to-gemini A2）。
//
// 为什么值得单独钉：`PROTOCOL_CONVERTS` 是一份**手写**数组，而它的权威来源是
// `domain.AllProtocolConverts()`（Go）→ `openapi.yaml` 的 `GroupProtocolConvert`
// enum → `pnpm gen:api` 生成的 TS 联合类型。TS 类型只会拦「拼错的字符串」，
// **不会**拦「少一个方向」或「顺序漂移」——少一个方向的表现是「界面上选不到」，
// 没有任何报错。项目无 jsdom（见 web/AGENTS.md），所以这一层用源码 tripwire。
//
// 钉三件事：
//   1. 数组长度与**生成物** `schema.d.ts` 的 `GroupProtocolConvert` 联合一致，且
//      同序（后端枚举顺序即展示顺序）。对照对象只能用 web/ 内的生成物：web 的
//      测试**不得读 web/ 之外的文件**（Dockerfile 的 web stage 只 `COPY web/ .`，
//      读仓库根会让 web-only 树 ENOENT 把 `docker build` 搞挂）；跨目录锚
//      （openapi vs Go 枚举）由 Go 侧 `TestProtocolConvertEnumMatchesOpenAPI` 钉。
//   2. 每个方向在 en/zh 两份 locale 的 `protocolConvert` 与 `protocolConvertShort`
//      里都有标签（漏一条 = i18n 页面上显示原始键名）；
//   3. `off` 不在数组里（空勾选表达 off，见页面注释）。

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

const groupsPage = readFileSync(new URL('../pages/groups.tsx', import.meta.url), 'utf8')
const schema = readFileSync(new URL('../lib/api/schema.d.ts', import.meta.url), 'utf8')
const en = readFileSync(new URL('../locales/en.ts', import.meta.url), 'utf8')
const zh = readFileSync(new URL('../locales/zh.ts', import.meta.url), 'utf8')

/** 从源码里取出 `const NAME: T[] = [...]` 的字符串元素（按出现序）。 */
function arrayLiteral(src: string, name: string): string[] {
  const start = src.indexOf(`const ${name}`)
  assert.notEqual(start, -1, `页面必须有 ${name} 常量`)
  // 必须锚 `= [`：类型标注里的 `GroupProtocolConvert[]` 也含 `[`，锚错就取到空数组。
  const open = src.indexOf('= [', start)
  const close = src.indexOf(']', open)
  assert.notEqual(open, -1, `${name} 缺数组字面量`)
  const bodyStart = open + '= ['.length
  assert.notEqual(close, -1, `${name} 数组没有闭合`)
  return src
    .slice(bodyStart, close)
    .split(',')
    .map((s) => s.trim().replace(/^['"]|['"]$/g, ''))
    .filter((s) => s.length > 0)
}

/** 取生成的 `schema.d.ts` 里 `GroupProtocolConvert` 联合类型（按声明序）。 */
function schemaUnion(): string[] {
  const marker = 'GroupProtocolConvert: '
  const at = schema.indexOf(marker)
  assert.notEqual(at, -1, 'schema.d.ts 缺 GroupProtocolConvert（先跑 pnpm gen:api）')
  const rest = schema.slice(at + marker.length)
  const end = rest.indexOf(';')
  assert.notEqual(end, -1, 'GroupProtocolConvert 联合类型没有闭合')
  return rest
    .slice(0, end)
    .split('|')
    .map((s) => s.trim().replace(/^["']|["']$/g, ''))
    .filter((s) => s.length > 0)
}

/** 取 locale 里 `"<key>": { ... }` 的块文本（到第一个 `},` 为止）。 */
function localeBlock(src: string, key: string): string {
  const start = src.indexOf(`"${key}": {`)
  assert.notEqual(start, -1, `locale 缺 ${key} 块`)
  const end = src.indexOf('},', start)
  assert.notEqual(end, -1, `${key} 块没有闭合`)
  return src.slice(start, end)
}

describe('PROTOCOL_CONVERTS 与后端方向全集同源', () => {
  const dirs = arrayLiteral(groupsPage, 'PROTOCOL_CONVERTS')
  const enumDirs = schemaUnion()

  it('项数与生成物 schema.d.ts 的联合类型一致', () => {
    assert.equal(dirs.length, enumDirs.length, `方向数不一致：页面 ${dirs.length} / schema.d.ts ${enumDirs.length}`)
  })

  it('顺序与 schema.d.ts 逐项一致（展示顺序 = 后端枚举顺序）', () => {
    assert.deepEqual(dirs, enumDirs)
  })

  it('含本次新增的两方向，且 off 不在数组里（空勾选表达 off）', () => {
    assert.ok(dirs.includes('resp_to_gemini'), '缺 resp_to_gemini')
    assert.ok(dirs.includes('mess_to_gemini'), '缺 mess_to_gemini')
    assert.ok(!dirs.includes('off'), 'off 不进数组')
  })

  it('没有重复项', () => {
    assert.equal(new Set(dirs).size, dirs.length)
  })

  for (const [name, src] of [['en', en], ['zh', zh]] as const) {
    it(`${name}.ts 为每个方向提供长/短两份标签`, () => {
      const long = localeBlock(src, 'protocolConvert')
      const short = localeBlock(src, 'protocolConvertShort')
      for (const dir of dirs) {
        assert.ok(long.includes(`"${dir}":`), `${name}.protocolConvert 缺 ${dir}`)
        assert.ok(short.includes(`"${dir}":`), `${name}.protocolConvertShort 缺 ${dir}`)
      }
    })
  }
})
