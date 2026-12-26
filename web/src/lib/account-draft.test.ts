// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 账号表单的三态模型（absent / value / clear）回归。
//
// PATCH 契约按字段类别定义状态机：缺席 = 不变、null = 清空、有值 = 落值（集合：[] = 清空）。
// 旧表单用「快照 + 与回显比较」表达「没表态」，于是「还没加载出来」被当成「用户清空」——
// c4b3e711（分组）与 0de4d56f（授予）是同一件事的两次事故。这里把投影钉成表格：
// 每个字段 × {缺席, 有值, 清空} 各一条断言，漏接线由 FIELD_KINDS 的键集合对齐兜底。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { toRFC3339 } from '../components/fmt.ts'
import {
  FIELD_KINDS,
  assertCreate,
  codexExtForSave,
  codexFieldsOf,
  draftToPatch,
  defaults,
  fromAccountView,
  mergeView,
  withField,
  withoutField,
} from './account-draft.ts'

const ctx = { tpl: 'nonCodex', echoProxyIds: [], isSupplierScope: false }

// 逐字段三态：[字段, 有值草稿, patch 期望值, 清空草稿, 清空期望]。
// clear.want = 'absent'（非法瞬时值，投影不发）/ 'throws'（投影拒绝）/ 具体值。
const rows = [
  { key: 'name', draft: { name: '  acc-1  ' }, want: 'acc-1', clear: { draft: { name: '' }, want: 'absent' } },
  { key: 'template_id', draft: { template_id: '7' }, want: 7, clear: { draft: { template_id: '' }, want: 'absent' } },
  { key: 'base_url', draft: { base_url: ' https://up.example ' }, want: 'https://up.example', clear: { draft: { base_url: null }, want: null } },
  { key: 'upstream_key', draft: { upstream_key: 'sk-x' }, want: 'sk-x', clear: { draft: { upstream_key: '' }, want: 'absent' } },
  { key: 'max_concurrency', draft: { max_concurrency: '5' }, want: 5, clear: { draft: { max_concurrency: '' }, want: 'absent' } },
  { key: 'group_ids', draft: { group_ids: [3, 4] }, want: [3, 4], clear: { draft: { group_ids: [] }, want: [] } },
  { key: 'cost_multiplier', patchKey: 'upstream_cost_multiplier', draft: { cost_multiplier: '2.5' }, want: 2.5, clear: { draft: { cost_multiplier: '' }, want: 'throws' } },
  { key: 'cache_domain', draft: { cache_domain: ' a.example.com ' }, want: 'a.example.com', clear: { draft: { cache_domain: null }, want: null } },
  { key: 'supplier_user_id', draft: { supplier_user_id: 9 }, want: 9, clear: { draft: { supplier_user_id: null }, want: null } },
  { key: 'proxy', patchKey: 'proxy_ids', draft: { proxy: [7, 8] }, want: [7, 8], ctx: { ...ctx, echoProxyIds: [3] }, clear: { draft: { proxy: [] }, want: [], ctx: { ...ctx, echoProxyIds: [5] } } },
]

describe('账号表单链式扩展写', () => {
  const opened = {
    credential_type: 'codex-oauth' as const,
    codex_oauth_token: 'open', codex_oauth_refresh_token: 'open-refresh',
    codex_oauth_expires_at: '2026-08-01T12:34:56Z',
  }
  const form = codexFieldsOf(opened)
  const echo = { ...opened, codex_oauth_expires_at: toRFC3339(form.codex_oauth_expires_at), codex_pat_key: null }
  const pat = { credential_type: 'codex-pat' as const, codex_pat_key: 'local-pat' }

  it('只换出口：分钟回显不触发 PUT，不覆盖开窗后轮转的凭据', () => {
    assert.notEqual(echo.codex_oauth_expires_at, opened.codex_oauth_expires_at)
    const server = { ...opened, codex_oauth_token: 'rotated', codex_oauth_refresh_token: 'rotated-refresh' }
    const patch = draftToPatch({ proxy: [8, 7] }, { ...ctx, tpl: 'codex', echoProxyIds: [7, 8] })
    assert.deepEqual(patch.proxy_ids, [8, 7])
    const write = codexExtForSave(opened, echo)
    if (write) Object.assign(server, write)
    assert.equal(server.codex_oauth_token, 'rotated')
    assert.equal(server.codex_oauth_refresh_token, 'rotated-refresh')
    assert.equal(server.codex_oauth_expires_at, opened.codex_oauth_expires_at)
    assert.equal(write, null)
    assert.equal(codexExtForSave(pat, { ...pat, codex_oauth_token: null }), null)
  })

  it('创建、类型切换和显式编辑仍写；未改过期时间保留原秒数', () => {
    assert.equal(codexExtForSave(null, echo), echo)
    assert.equal(codexExtForSave(opened, pat), pat)
    assert.equal(codexExtForSave(pat, echo), echo)
    assert.ok(codexExtForSave(pat, { ...pat, codex_pat_key: 'changed' }))
    for (const key of ['codex_oauth_token', 'codex_oauth_refresh_token', 'codex_email', 'codex_account_id']) {
      const write = codexExtForSave(opened, { ...echo, [key]: 'changed' })
      assert.equal(write?.codex_oauth_expires_at, opened.codex_oauth_expires_at, key)
    }
    const expiry = '2026-08-01T12:36:00Z'
    assert.equal(codexExtForSave(opened, { ...echo, codex_oauth_expires_at: expiry })?.codex_oauth_expires_at, expiry)
  })
})

describe('draftToPatch：逐字段三态', () => {
  it('草稿为空 ⇒ 空补丁（一个键都不带）', () => {
    assert.deepEqual(draftToPatch({}, ctx), {})
  })

  it('表格覆盖 FIELD_KINDS 的每个字段（加字段必须补用例）', () => {
    assert.deepEqual(rows.map(r => r.key).sort(), Object.keys(FIELD_KINDS).sort())
  })

  for (const row of rows) {
    const patchKey = row.patchKey ?? row.key
    it(`${row.key}：缺席 ⇒ 不发键`, () => {
      assert.equal(Object.hasOwn(draftToPatch({}, row.ctx ?? ctx), patchKey), false)
    })
    it(`${row.key}：有值 ⇒ 发 ${JSON.stringify(row.want)}`, () => {
      const patch = draftToPatch(row.draft, row.ctx ?? ctx)
      assert.equal(Object.hasOwn(patch, patchKey), true)
      assert.deepEqual(patch[patchKey], row.want)
    })
    it(`${row.key}：${row.clear.want === 'throws' ? '非法空串 ⇒ 投影拒绝' : `清空 ⇒ ${JSON.stringify(row.clear.want)}`}`, () => {
      const run = () => draftToPatch(row.clear.draft, row.clear.ctx ?? ctx)
      if (row.clear.want === 'throws') {
        assert.throws(run)
        return
      }
      if (row.clear.want === 'absent') {
        assert.equal(Object.hasOwn(run(), patchKey), false)
        return
      }
      assert.deepEqual(run()[patchKey], row.clear.want)
    })
  }

  it('enabled（批量专属，单条无控件）单独一条', () => {
    assert.equal(Object.hasOwn(draftToPatch({}, ctx), 'enabled'), false)
    assert.deepEqual(draftToPatch({ enabled: false }, ctx), { enabled: false })
  })

  // 契约的 max_concurrency 是 ≥1 的整数（service.go:917）；页面守卫之外再兜一层，
  // 免得将来新调用方绕过守卫把 0/小数发成 400。
  it('max_concurrency：0 / 小数 / 空白 ⇒ 投影拒绝（不是静默丢弃）', () => {
    assert.throws(() => draftToPatch({ max_concurrency: '0' }, ctx), /invalid max_concurrency/)
    assert.throws(() => draftToPatch({ max_concurrency: '8.5' }, ctx), /invalid max_concurrency/)
    assert.throws(() => draftToPatch({ max_concurrency: '  ' }, ctx), /invalid max_concurrency/)
    assert.deepEqual(draftToPatch({ max_concurrency: '8' }, ctx), { max_concurrency: 8 })
  })
})

describe('draftToPatch：codex / 模板上下文四分', () => {
  // codex 的清空只在「本次 PATCH 可能改写模板/基址」时才有意义（否则 no-op 保存
  // 会凭空产生一个 PATCH，空补丁守卫永远不成立，见 spec v9 §4.3）。
  it("tpl: 'codex' ⇒ 无模板/基址表态时保持空补丁（no-op 保存不发 PATCH）", () => {
    assert.deepEqual(draftToPatch({ name: 'a' }, { ...ctx, tpl: 'codex' }), { name: 'a' })
    assert.deepEqual(draftToPatch({}, { ...ctx, tpl: 'codex' }), {})
  })

  it("tpl: 'codex' ⇒ 本次改模板（template_id 在草稿）⇒ 强制 base_url: null", () => {
    assert.deepEqual(
      draftToPatch({ template_id: '3' }, { ...ctx, tpl: 'codex' }),
      { template_id: 3, base_url: null },
    )
  })

  it("tpl: 'codex' ⇒ 草稿里的 base_url 被 null 覆盖（不是跳过）", () => {
    assert.deepEqual(draftToPatch({ base_url: 'https://x.example' }, { ...ctx, tpl: 'codex' }), { base_url: null })
  })

  it("tpl: 'nonCodex' ⇒ 按草稿：缺席不发 / null 清空 / 有值 trim", () => {
    assert.deepEqual(draftToPatch({}, { ...ctx, tpl: 'nonCodex' }), {})
    assert.deepEqual(draftToPatch({ base_url: null }, { ...ctx, tpl: 'nonCodex' }), { base_url: null })
    assert.deepEqual(draftToPatch({ base_url: ' a.example/v1 ' }, { ...ctx, tpl: 'nonCodex' }), { base_url: 'a.example/v1' })
  })

  // 可空标量的线格式里 '' 是 400（handler.nullableScalar：清空只有一个拼法 null）。
  // 输入框只把精确 '' 映射成 null，纯空白会留在草稿里；投影必须按「未表态」丢掉它，
  // 否则 trim 后变成 '' 直接 400。
  it('纯空白的可空标量 ⇒ 不发键（不得 trim 成空串）', () => {
    const patch = draftToPatch({ base_url: '   ', cache_domain: '  ' }, { ...ctx, tpl: 'nonCodex' })
    assert.equal(Object.hasOwn(patch, 'base_url'), false)
    assert.equal(Object.hasOwn(patch, 'cache_domain'), false)
  })

  // 批量混合/未解析 ⇒ 不发 BaseURL：宁可拒绝也不误清（非 codex 行不能被写 null）
  for (const tpl of ['mixed', 'unresolved']) {
    it(`tpl: '${tpl}' ⇒ 不含 base_url`, () => {
      assert.equal(Object.hasOwn(draftToPatch({ base_url: 'https://x.example' }, { ...ctx, tpl }), 'base_url'), false)
    })
  }

  it("tpl: 'codex' ⇒ upstream_key 不投影（codex 不用它，切模板后的旧草稿不得写进去）", () => {
    assert.deepEqual(draftToPatch({ upstream_key: 'sk-x' }, { ...ctx, tpl: 'codex' }), {})
  })

  it('upstream_key 纯空白 ⇒ 未表态（不发原始空格）', () => {
    assert.deepEqual(draftToPatch({ upstream_key: '   ' }, { ...ctx, tpl: 'nonCodex' }), {})
  })
})

describe('draftToPatch：作用域与代理', () => {
  it('供应商作用域 ⇒ 永不编码 supplier_user_id（管理面照常分配）', () => {
    assert.equal(Object.hasOwn(draftToPatch({ supplier_user_id: 9 }, { ...ctx, isSupplierScope: true }), 'supplier_user_id'), false)
  })

  it('供应商：回显为空或只改其它字段不清空绑定；显式改序只提交可见集合', () => {
    const supplier = { ...ctx, isSupplierScope: true }
    assert.deepEqual(draftToPatch({ proxy: [] }, supplier), {})
    assert.deepEqual(draftToPatch({ name: 'x' }, { ...supplier, echoProxyIds: [7, 8] }), { name: 'x' })
    assert.deepEqual(draftToPatch({ proxy: [8, 7], supplier_user_id: 99 }, { ...supplier, echoProxyIds: [7, 8] }), { proxy_ids: [8, 7] })
  })

  it('新建：缺省不发键；显式选择按顺序提交', () => {
    assert.deepEqual(draftToPatch({ proxy: [] }, ctx), {})
    assert.deepEqual(draftToPatch({ proxy: [8, 7] }, ctx), { proxy_ids: [8, 7] })
  })

  it('批量清空与不变不依赖单条回显规则', () => {
    assert.deepEqual(draftToPatch({ proxy: [] }, { ...ctx, proxyFields: { proxy_ids: [] } }), { proxy_ids: [] })
    assert.deepEqual(draftToPatch({ proxy: [7] }, { ...ctx, proxyFields: {} }), {})
  })
})

describe('assertCreate：创建必填', () => {
  it('空草稿 ⇒ 抛错（name/template_id 必填）', () => {
    assert.throws(() => assertCreate({}))
  })

  it('只有空白 name ⇒ 抛错', () => {
    assert.throws(() => assertCreate({ name: '   ', template_id: '1' }))
  })

  // name 的「缺失」与「空白」是两条分支：缺失必须先被 !d.name 拦下，
  // 否则 d.name.trim() 会 TypeError（而不是抛业务错）。
  it('name 缺失（不是空串）⇒ 抛错而非 TypeError', () => {
    assert.throws(() => assertCreate({ template_id: '1' }), (e: unknown) => e instanceof Error && e.message === 'name is required')
  })

  it('template_id 缺失 ⇒ 抛错', () => {
    assert.throws(() => assertCreate({ name: 'a' }), (e: unknown) => e instanceof Error && e.message === 'template_id is required')
  })

  it('name + template_id ⇒ 通过，且投影只含这两键之外的显式字段', () => {
    const draft = { name: 'a', template_id: '1' }
    assert.doesNotThrow(() => assertCreate(draft))
    assert.deepEqual(draftToPatch(draft, ctx), { name: 'a', template_id: 1 })
  })
})

describe('withField / withoutField：纯写入原语', () => {
  it('withField 不改原对象', () => {
    const before = { name: 'a' }
    const after = withField(before, 'template_id', '2')
    assert.deepEqual(before, { name: 'a' })
    assert.deepEqual(after, { name: 'a', template_id: '2' })
  })

  it('withField 接受 null（清空编码能过类型，undefined 不能）', () => {
    assert.deepEqual(withField({}, 'base_url', null), { base_url: null })
  })

  it('withoutField 真删键（不是置 undefined）', () => {
    const after = withoutField({ name: 'a', base_url: null }, 'base_url')
    assert.equal(Object.hasOwn(after, 'base_url'), false)
    assert.deepEqual(after, { name: 'a' })
  })

  it('withoutField 不改原对象', () => {
    const before = { name: 'a', cache_domain: null }
    withoutField(before, 'cache_domain')
    assert.deepEqual(before, { name: 'a', cache_domain: null })
  })
})

describe('mergeView：基线 ⊕ 草稿', () => {
  it('undefined 不覆盖基线（洞不算表态）', () => {
    const base = defaults()
    assert.deepEqual(mergeView(base, { name: undefined }), base)
  })

  it('null 覆盖基线（展示层据此 ?? \'\'）', () => {
    const base = { ...defaults(), base_url: 'https://x.example', cache_domain: 'a.example' }
    const view = mergeView(base, { base_url: null, cache_domain: null })
    assert.equal(view.base_url, null)
    assert.equal(view.cache_domain, null)
  })

  it('不改基线对象', () => {
    const base = defaults()
    mergeView(base, { name: 'b' })
    assert.equal(base.name, '')
  })
})

describe('fromAccountView：回显 → 基线', () => {
  const view = {
    ID: 1,
    Name: 'acc-1',
    TemplateID: 2,
    Template: { CredentialType: 'api_key' },
    BaseURL: 'https://up.example',
    UpstreamKey: 'sk-x',
    MaxConcurrency: 4,
    UpstreamCostMultiplier: 2.5,
    CacheDomain: 'a.example',
    supplier_user_id: 7,
    proxy_id: 3,
  }

  it('可空字段保留契约的 null（不是 \'\'）；分组来自回显参数', () => {
    const base = fromAccountView({ ID: 1, Name: 'x', TemplateID: 2 }, [5, 6])
    assert.equal(base.base_url, null)
    assert.equal(base.cache_domain, null)
    assert.equal(base.supplier_user_id, null)
    assert.deepEqual(base.group_ids, [5, 6])
  })

  it('有值字段照抄回显；proxy 由 proxy_id 派生', () => {
    const base = fromAccountView(view, [5])
    assert.equal(base.name, 'acc-1')
    assert.equal(base.template_id, '2')
    assert.equal(base.base_url, 'https://up.example')
    assert.equal(base.upstream_key, 'sk-x')
    assert.equal(base.max_concurrency, '4')
    assert.equal(base.cost_multiplier, '2.5')
    assert.equal(base.cache_domain, 'a.example')
    assert.equal(base.supplier_user_id, 7)
    assert.deepEqual(base.proxy, [3])
    assert.deepEqual(draftToPatch({ name: 'other' }, { ...ctx, echoProxyIds: base.proxy }), { name: 'other' })
  })

  it('新数组优先于兼容标量，空数组也不回退；转属不隐式写清空', () => {
    const base = fromAccountView({ ...view, proxy_ids: [8, 7] }, [])
    assert.deepEqual(base.proxy, [8, 7])
    assert.deepEqual(fromAccountView({ ...view, proxy_ids: [] }, []).proxy, [])
    assert.deepEqual(fromAccountView({ ...view, proxy_id: null }, []).proxy, [])
    assert.deepEqual(draftToPatch({ supplier_user_id: 20 }, { ...ctx, echoProxyIds: base.proxy }), { supplier_user_id: 20 })
  })

  it('codex 模板的 base_url 恒为 null（SDK 默认端点，非空禁用）', () => {
    const base = fromAccountView({ ...view, Template: { CredentialType: 'codex-oauth' } }, [])
    assert.equal(base.base_url, null)
  })

  it('bps 模板的 base_url 同样恒为 null（BPS 端点归 SDK，账号侧不可配）', () => {
    const base = fromAccountView({ ...view, Template: { CredentialType: 'bps' } }, [])
    assert.equal(base.base_url, null)
    assert.equal(base.upstream_key, 'sk-x', '回显原值；投影期不发送')
  })

  it('不改调用方的分组数组（拷贝语义）', () => {
    const ids = [5]
    const base = fromAccountView(view, ids)
    ids.push(6)
    assert.deepEqual(base.group_ids, [5])
  })
})

// —— 源码形状（剥注释后断言）——
// 这些接线错误没有渲染测试能接住（本仓无 jsdom），只能钉源码：
// 「忘记接某个字段」「又长出第二个写入入口」「openEdit 忘了重置草稿」都会静默写坏数据。
function stripComments(src: string): string {
  let out = ''
  let i = 0
  while (i < src.length) {
    const c = src[i]
    const c2 = src[i + 1]
    if (c === '/' && c2 === '/') {
      while (i < src.length && src[i] !== '\n') i++
      continue
    }
    if (c === '/' && c2 === '*') {
      i += 2
      while (i < src.length && !(src[i] === '*' && src[i + 1] === '/')) i++
      i += 2
      continue
    }
    if (c === '"' || c === "'" || c === '`') {
      const q = c
      out += c
      i++
      while (i < src.length) {
        if (src[i] === '\\') {
          out += src[i] + (src[i + 1] ?? '')
          i += 2
          continue
        }
        out += src[i]
        if (src[i] === q) {
          i++
          break
        }
        i++
      }
      continue
    }
    out += c
    i++
  }
  return out
}

// 取 `const <name> = … => {` 的函数体（花括号配平）。注释已剥除，字符串里的括号成对。
function fnBody(src: string, decl: string): string {
  const at = src.indexOf(decl)
  assert.notEqual(at, -1, `找不到 ${decl}`)
  const start = src.indexOf('{', at)
  let depth = 0
  for (let i = start; i < src.length; i++) {
    if (src[i] === '{') depth++
    else if (src[i] === '}') {
      depth--
      if (depth === 0) return src.slice(start + 1, i)
    }
  }
  return ''
}

const page = stripComments(readFileSync(new URL('../pages/accounts.tsx', import.meta.url), 'utf8'))

describe('accounts.tsx：接线形状', () => {
  it('每个字段都有 update(\'<key>\', …) 写入点（enabled 不在页内）', () => {
    for (const key of Object.keys(FIELD_KINDS)) {
      if (key === 'enabled') continue
      assert.match(page, new RegExp(`\\bupdate\\s*\\(\\s*'${key}'\\s*,`), `${key} 没有写入点`)
    }
  })

  it('禁止变量键调用（键必须字面量，否则漏字段查不出来）', () => {
    assert.equal(/\bupdate\s*\(\s*(?!')/.test(page), false)
  })

  it('setDraft( 只有 3 处（update/clear/reset 三个封装）', () => {
    assert.equal(page.match(/setDraft\(/g)?.length, 3)
  })

  it('openCreate / openEdit 各自 reset() 一次（否则上一个账号的增量串到下一个）', () => {
    assert.equal(fnBody(page, 'const openCreate').match(/reset\(\)/g)?.length, 1)
    assert.equal(fnBody(page, 'const openEdit').match(/reset\(\)/g)?.length, 1)
  })

  it('旧的快照模型符号归零（form. / setForm( / clearOwner）', () => {
    assert.equal(/\bform\./.test(page), false)
    assert.equal(/setForm\(/.test(page), false)
    assert.equal(/clearOwner/.test(page), false)
  })

  it('投影只有 draftToPatch（创建与编辑共用）', () => {
    assert.match(page, /\bdraftToPatch\(draft,/)
    assert.equal(/toBody\(/.test(page), false)
  })

  it('分组回显进基线、不回填草稿；写入经 update(\'group_ids\')', () => {
    assert.match(page, /fromAccountView\(editing, groupsEcho\.data\?\.group_ids \?\? \[\]\)/)
    assert.equal(/group_ids:\s*\[\.\.\.\(?groupsEcho\.data/.test(page), false)
    assert.match(page, /\bupdate\('group_ids',\s*v\)/)
  })

  it('分组控件保留回显门禁（回显未到 ⇒ 禁用，防只勾几个就覆盖全部授予）', () => {
    assert.match(page, /const groupsLoaded = !editing \|\| readyGroupEcho\(groupsEcho\)/)
    assert.match(page, /<GroupMultiSelect\b[\s\S]{0,300}?disabled=\{!groupsLoaded \|\| save.isPending\}/)
  })

  // 最大并发：缺席合法（创建取服务端缺省）；有值必须是 ≥1 的整数（契约不接受 null/0）。
  // 判据读草稿本身——派生视图会把「没表态」和「清空」都显示成 ''。
  it('最大并发的非法判据读草稿（空串/0/小数），且保存按钮与 submit 共用', () => {
    assert.match(page, /const maxConcurrencyInvalid =\s*\n\s*draft\.max_concurrency !== undefined/)
    assert.match(page, /if \(maxConcurrencyInvalid\) return/)
    // 按钮的 disabled 必须也读它：只拦 submit 会让按钮「可点但没反应」。
    assert.match(page, /maxConcurrencyInvalid \|\|/)
  })

  // 只有静态 key 类型要求 upstream_key；codex/bps 的凭据在 account_ext，账号行
  // 必须为空（BPS 非空会被 service 拒绝）。按钮与 submit 同一判据、trim 后比较。
  it('upstream_key 必填判据只覆盖静态 key 类型（submit 与按钮一致）', () => {
    assert.match(page, /if \(usesStaticKeyCt\(ct\) && !view\.upstream_key\.trim\(\)\) return/)
    assert.match(page, /\(usesStaticKeyCt\(effectiveSelCt\) && !view\.upstream_key\.trim\(\)\) \|\|/)
    // 反例：不能用「非 codex 一律必填」——那会把 BPS 账号永久锁死保存按钮。
    assert.equal(/!isCodexCt\(ct\) && !view\.upstream_key/.test(page), false)
  })

  // BPS 账号的行内凭据由登录维护：编辑页不得出现 Upstream Key/BaseURL 输入，
  // 通用「新建」也必须被拦下（service 拒绝通用 create）。
  it('BPS 编辑页隐藏静态凭据输入，且通用新建被拦下', () => {
    assert.match(page, /isBpsCt\(effectiveSelCt\) \? \(\n\s*<p/)
    assert.match(page, /accounts\.bpsCredentialsHint/)
    assert.match(page, /accounts\.bpsCreateHint/)
    assert.match(page, /accounts\.bpsBaseUrlHidden/)
    assert.match(page, /!\(editing\) && isBpsCt\(effectiveSelCt\)|\(!editing && isBpsCt\(effectiveSelCt\)\)/)
  })

  // 模板选择不得跨 BPS 边界：BPS 与 Codex/静态 key 的账号行结构不同，
  // 跨边界换模板会留下与模板矛盾的 ext 行（repository 对批量 to/from BPS 直接 400）。
  it('模板选择不跨 BPS 边界（新建不提供 BPS，批量按选中行收窄）', () => {
    assert.match(page, /templates\.filter\(tp => isBpsCt\(tp\.CredentialType\) === isBpsCt\(editingCt\)\)/)
    assert.match(page, /templates\.filter\(tp => isBpsCt\(tp\.CredentialType\) === batchAllBps\)/)
    assert.match(page, /templates\.filter\(tp => !isBpsCt\(tp\.CredentialType\)\)/)
  })

  // BPS 与其它类型共用探测入口；目标列表由模板 SupportedFormats 过滤。
  it('BPS 账号也显示「测试」入口', () => {
    assert.match(page, /<DropdownMenuItem onClick=\{\(\) => setTestTarget\(a\)\}/)
    assert.doesNotMatch(page, /\{!isBpsCt\(batchCtOf\(a\)\) && <DropdownMenuItem onClick=\{\(\) => setTestTarget\(a\)\}/)
  })

  it('页面把模板上下文交给投影（单条按选中模板分流，批量四分）', () => {
    assert.match(page, /tpl: tplCtxOf\(effectiveSelCt, isSelUnresolved\),/)
    assert.match(page, /tpl: batchTplCtx,/)
  })

  // BPS 与 codex 同属「provider 自带端点、账号不持有静态 key」：投影期一律不发
  // upstream_key，BaseURL 强制 null（后端对 BPS 的非空 key/base_url 直接 400）。
  it("tpl: 'bps' ⇒ 不发 upstream_key，BaseURL 落 null", () => {
    assert.deepEqual(draftToPatch({ upstream_key: 'sk-x', base_url: 'https://evil.example' }, { ...ctx, tpl: 'bps' }), { base_url: null })
    assert.deepEqual(draftToPatch({ template_id: '7', base_url: 'x' }, { ...ctx, tpl: 'bps' }), { template_id: 7, base_url: null })
    assert.deepEqual(draftToPatch({}, { ...ctx, tpl: 'bps' }), {}, 'no-op 保存必须保持空补丁')
  })

  // codex 凭据回显是 effect 驱动的子状态（spec §3 的非目标），但它同样会被 structural
  // sharing 卡住：重开时 editing / data 的引用都可能不变，只有 dialogOpen 会变。
  it('codex 凭据回显 effect 依赖 dialogOpen（重开命中缓存也能回填）', () => {
    assert.match(page, /if \(dialogOpen && editing && !extEcho\.isLoading && d\) \{/)
    assert.match(page, /\}, \[dialogOpen, editing, extEcho\.isLoading, extEcho\.data\]\)/)
  })

  // 空串/空格不是「清空」：codex ext 的可空列必须回落回显，否则重贴 access token
  // 会把 refresh_token / email 写没。
  it('codex ext 的可空列以「空 = 未表态」回落回显（不是空串覆盖）', () => {
    const body = fnBody(page, 'const saveCodexExt')
    assert.match(body, /codex_oauth_refresh_token: codexFields\.codex_oauth_refresh_token\.trim\(\) \|\| cur\?\.codex_oauth_refresh_token \|\| null/)
    assert.match(body, /codex_email: codexFields\.codex_email\.trim\(\) \|\| cur\?\.codex_email \|\| null/)
  })

  it('账号编辑仅在扩展字段变化时 PUT；创建没有回显基线', () => {
    const body = fnBody(page, 'const saveCodexExt')
    assert.match(body, /const write = codexExtForSave\(editing \? cur : null, extBody\)\s*if \(write\) await api\.putAccountExt\(id, write\)/)
    assert.equal(body.match(/api\.putAccountExt\(/g)?.length, 1)
  })

  // 空补丁不发：后端 validateAccountPatch 拒绝无字段补丁（service.go:894-901），
  // 发出去就是 400——「什么都没改点保存」必须是 no-op，而不是报错。
  it('编辑保存守卫空补丁，且守卫在 PATCH 之前（只改 ext 时仍会写 ext）', () => {
    assert.match(page, /if \(Object\.keys\(patch\)\.length > 0\) \{/)
    const guard = page.indexOf('Object.keys(patch).length')
    const patchCall = page.indexOf('api.updateAccount(')
    assert.notEqual(guard, -1, '找不到空补丁守卫')
    assert.notEqual(patchCall, -1, '找不到 updateAccount 调用')
    assert.ok(guard < patchCall, '空补丁守卫必须在 api.updateAccount( 之前')
  })
})

// —— 批量面（Part B）：与单条共用稀疏草稿，但没有回显基线 ——
// 三个 clear 布尔 + 三值枚举 + 空串哨兵曾把同一件事编码成 5 种形式；这里钉住它们不回来。
describe('accounts.tsx：批量面接线形状', () => {
  const batch = fnBody(page, 'const submitBatchUpdate')

  it('批量草稿只有三个写入点（updateBatch / clearBatch / resetBatch）', () => {
    assert.equal(page.match(/setBatchDraft\(/g)?.length, 3)
  })

  it('打开对话框重置草稿（上一次的增量不得串到下一次）', () => {
    assert.equal(fnBody(page, 'const openBatchUpdate').match(/resetBatch\(\)/g)?.length, 1)
  })

  it('旧快照模型的 clear* 布尔与快照类型归零（批量文案键按面命名）', () => {
    const old = page.match(/clearBaseURL|clearGroups\b|clearCacheDomain\b|emptyBatchForm|\bBatchForm\b/g) ?? []
    assert.deepEqual(old, [], `旧快照符号复活：${old.join(', ')}`)
    // 分组/缓存域的「清空」文案只属于批量面 → 键名带 batch 前缀；
    // 单条与批量共用的 BaseURL 清空文案仍叫 clearBaseUrl。
    assert.match(page, /t\('accounts\.batchClearGroups'\)/)
    assert.match(page, /t\('accounts\.batchClearCacheDomain'\)/)
    assert.match(page, /t\('accounts\.clearBaseUrl'\)/)
    assert.equal(/enabled:\s*'all'/.test(page), false)
  })

  it('isBatchFixedEndpoint 只作 UI 判据（声明 + 三处控件），不再参与投影分支', () => {
    assert.equal(page.match(/\bisBatchFixedEndpoint\b/g)?.length, 4)
    assert.equal(/if \(!isBatchFixedEndpoint\)/.test(page), false)
  })

  it('上下文四分：mixed / unresolved 存在，且 BaseURL 真表态时就地拒绝', () => {
    const ctxBody = fnBody(page, 'const batchTplCtx')
    for (const s of ['codex', 'bps', 'nonCodex', 'mixed', 'unresolved']) {
      assert.match(ctxBody, new RegExp(`return '${s}'`), `batchTplCtx 缺 ${s} 分支`)
    }
    assert.match(batch, /batchTplCtx === 'mixed'/)
    assert.match(batch, /batchTplCtx === 'unresolved'/)
    // 纯空白不算表态：投影会丢弃它，gate 不能因此把用户堵在提示里。
    assert.match(batch, /const baseUrlExpressed = batchDraft\.base_url === null \|\| \(batchDraft\.base_url\?\.trim\(\) \?\? ''\) !== ''/)
    assert.match(batch, /accounts\.batchBaseUrlBlocked/)
    // 选中行不在当前页时 ct 为 undefined：必须归为 unresolved（此前写死 false 会
    // 落成 nonCodex，投影就把 base_url/upstream_key 发给未知行）。
    assert.match(ctxBody, /ct == null \? 'unresolved' : tplCtxOf\(ct, false\)/)
  })

  it('unresolved 批量投影：BaseURL 与 Upstream Key 都不发', () => {
    const p = draftToPatch(
      { upstream_key: 'sk-x', base_url: 'https://x.example' },
      { ...ctx, tpl: 'unresolved' },
    )
    assert.equal(Object.hasOwn(p, 'upstream_key'), false)
    assert.equal(Object.hasOwn(p, 'base_url'), false)
  })

  it('批量最大并发：0/小数在提交口拦下（不发 400，用批量文案）', () => {
    assert.match(batch, /const n = Number\(batchDraft\.max_concurrency\)/)
    assert.match(batch, /!Number\.isInteger\(n\) \|\| n < 1/)
    assert.match(batch, /accounts\.batchMaxInvalid/) // batch 语境不能复用「新建时留空」的文案
  })

  it('分组「清空」勾选框只认 []；勾选时多选置灰（选具体分组不得显示「清空」）', () => {
    assert.match(page, /const clearGroupsChecked = batchDraft\.group_ids !== undefined && batchDraft\.group_ids\.length === 0/)
    assert.match(page, /<Checkbox checked=\{clearGroupsChecked\}/)
    assert.match(page, /<GroupMultiSelect\b[\s\S]{0,260}?disabled=\{clearGroupsChecked \|\| batchUpdate.isPending\}/)
    assert.match(page, /v.length \? updateBatch\('group_ids', v\) : clearBatch\('group_ids'\)/)
  })

  it('提交走唯一投影 draftToPatch，且空补丁在 mutate 之前拦下', () => {
    assert.match(batch, /draftToPatch\(batchDraft,/)
    assert.match(batch, /proxyFields: buildBatchProxyFields\(batchDraft\.proxy \?\? null\)/)
    // 投影抛错（非法瞬时值）必须落到 batchErr，而不是未捕获异常。
    assert.match(batch, /try \{\s*\n\s*fields = draftToPatch\(batchDraft,/)
    assert.match(batch, /setBatchErr\(\(e as Error\)\.message\)/)
    const guard = batch.indexOf('Object.keys(fields).length')
    const mutate = batch.indexOf('batchUpdate.mutate(')
    assert.notEqual(guard, -1, '找不到空补丁守卫')
    assert.notEqual(mutate, -1, '找不到 batchUpdate.mutate')
    assert.ok(guard < mutate, '空补丁守卫必须在 batchUpdate.mutate( 之前')
  })

  it('每个批量字段都有 updateBatch 写入点（enabled 只在批量面）', () => {
    // supplier_user_id 不在批量面（归属只在单条表单里分配）。
    const keys = [...Object.keys(FIELD_KINDS), 'enabled'].filter(k => k !== 'supplier_user_id')
    for (const key of keys) {
      assert.match(page, new RegExp(`\\bupdateBatch\\s*\\(\\s*'${key}'\\s*,`), `${key} 没有批量写入点`)
    }
  })

  it('唯一模板判据 batchTplCtx 读草稿（替换模板优先于选中行）', () => {
    assert.match(page, /const batchTplCtx: TplCtx = useMemo/)
    assert.match(page, /batchDraft\.template_id !== undefined/)
  })
})
