// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 接线 tripwire（spec proxy-pool §9.4）：本项目没有 jsdom / 渲染测试，纯函数覆盖不到
// 「导航/路由/请求路径/账号页投影有没有按这些规则接线」。这些用例直接读源码或用纯函数
// 断言——它们不是行为测试，只守最容易静默回归的四处：
//   ① 两个导航项与两条路由存在；
//   ② 代理页调的相对路径与 schema.d.ts 的操作 id 对应得上（两套 path 互不重叠）；
//   ③ 账号编辑的 payload 投影（模块 draftToPatch）对「未触碰」不产生 proxy_ids；
//   ④ codex 类型账号不再置灰（v7 已覆盖 codex 面）；
//   ⑤ 批量探测：并发上限只有一个来源、批量路径只在全部结束后刷一次列表（M10/M11）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import * as proxyFormFns from './proxy-form.ts'
import { buildAccountPatch, buildBatchProxyFields, proxySelectItems } from './account-proxy.ts'

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')
const shell = read('../components/app-shell.tsx')
const app = read('../App.tsx')
const client = read('../lib/api/client.ts')
const schema = read('../lib/api/schema.d.ts')
const accounts = read('../pages/accounts.tsx')
const draftModule = read('./account-draft.ts')
const concurrencySrc = read('./concurrency.ts')
const proxyPage = read('../components/proxy-pool-page.tsx')
const proxyForm = read('../lib/proxy-form.ts')
const enLocale = read('../locales/en.ts')
const zhLocale = read('../locales/zh.ts')
const importDialog = read('../components/codex-import/import-dialog.tsx')
const loginDialog = read('../components/codex-import/login-dialog.tsx')

// 取 `const NAME ... = [ ... ]` 的数组字面量主体（导航项 source-text 断言的锚点）。
function navBlock(src: string, name: string): string {
  const start = src.indexOf(`const ${name}`)
  assert.notEqual(start, -1, `找不到 ${name}`)
  const end = src.indexOf('\n]', start)
  assert.notEqual(end, -1, `${name} 的数组未闭合`)
  return src.slice(start, end)
}

describe('导航与路由', () => {
  it('adminNav 含 /app/proxies（面包屑复用同一数组）', () => {
    const nav = navBlock(shell, 'adminNav')
    assert.match(nav, /to: '\/app\/proxies', key: 'nav\.proxies'/)
  })

  it('supplierNav 含 /user/supplier/proxies', () => {
    const nav = navBlock(shell, 'supplierNav')
    assert.match(nav, /to: '\/user\/supplier\/proxies', key: 'supplier\.nav\.proxies'/)
  })

  it('App.tsx 挂了两条路由，且供应商面那条在 SupplierScope 之下（base 才切得对）', () => {
    // 管理面：/app 的 children 里
    const adminStart = app.indexOf("path: 'app'")
    const supplierStart = app.indexOf("path: 'supplier'")
    assert.ok(adminStart !== -1 && supplierStart !== -1)
    const adminRoutes = app.slice(adminStart, supplierStart)
    assert.match(adminRoutes, /path: 'proxies', element: <Proxies \/>/)

    // 供应商面：SupplierScope 内（作用域 = supplierApi ⇒ /api/user/supplier/proxies）
    const scopeStart = app.indexOf('<SupplierScope />')
    assert.notEqual(scopeStart, -1)
    const scopeRoutes = app.slice(scopeStart, app.indexOf('</ApiScopeProvider>'))
    assert.match(scopeRoutes, /path: 'proxies', element: <SupplierProxies \/>/)
    assert.match(app, /import SupplierProxies from '@\/pages\/supplier\/proxies'/)
  })
})

describe('请求路径 ↔ schema 操作 id', () => {
  it('client.ts 只发相对路径，两个 base 分别落在管理面/供应商面', () => {
    assert.ok(/listProxies = \(p: \{ limit: number; offset: number; search: string \}, signal: AbortSignal\) =>\s*this\.request<[^>]+>\('\/proxies', \{ params: toQuery\(p\), signal \}\)/.test(client))
    assert.match(client, /`\/proxies\/\$\{id\}`/)
    assert.match(client, /`\/proxies\/\$\{id\}\/probe`/)
    // base 常量：管理面 /api/admin、供应商面 /api/user/supplier
    assert.match(client, /adminApi = new ApiClient\(userAuth\.getToken, '\/api\/admin'\)/)
    assert.match(client, /supplierApi = new ApiClient\(userAuth\.getToken, '\/api\/user\/supplier'\)/)
  })

  it('schema.d.ts 里两套 path 与十个操作 id 齐备（管理面 admin tag / 供应商面 supplier tag）', () => {
    for (const path of ['"/proxies"', '"/proxies/{id}"', '"/proxies/{id}/probe"',
      '"/api/user/supplier/proxies"', '"/api/user/supplier/proxies/{id}"', '"/api/user/supplier/proxies/{id}/probe"']) {
      assert.ok(schema.includes(path), `schema 缺 path ${path}`)
    }
    for (const op of ['GetProxies', 'PostProxies', 'GetProxiesId', 'PutProxiesId', 'DeleteProxiesId', 'PostProxiesIdProbe',
      'GetSupplierProxies', 'PostSupplierProxies', 'GetSupplierProxiesId', 'PutSupplierProxiesId', 'DeleteSupplierProxiesId', 'PostSupplierProxiesIdProbe']) {
      assert.ok(schema.includes(`operations["${op}"]`), `schema 缺操作 ${op}`)
    }
  })

  it('代理页不自己拼 URL（一律走 api.*），且探测不按失败处理', () => {
    assert.match(proxyPage, /useProxyWindow\(\)/)
    assert.match(read('./use-proxy-window.ts'), /api\.listProxies\(params, signal\)/)
    assert.match(proxyPage, /api\.probeProxy\(/)
    assert.match(proxyPage, /api\.createProxy\(|api\.updateProxy\(/)
    assert.match(proxyPage, /api\.deleteProxy\(/)
    assert.ok(!/\bfetch\(/.test(proxyPage + read('./use-proxy-window.ts')), '不要在页面里裸 fetch')
  })
})

describe('账号出口代理的三态投影（安全防线）', () => {
  it('改序也是变更；同序、空回显不发键；显式清空写 []', () => {
    assert.deepEqual(buildAccountPatch([7, 8], [8, 7]), { proxy_ids: [8, 7] })
    assert.deepEqual(buildAccountPatch([7, 8], [7, 8]), {})
    assert.deepEqual(buildAccountPatch([], []), {})
    assert.deepEqual(buildAccountPatch([7], []), { proxy_ids: [] })
    assert.deepEqual(buildAccountPatch([], [7]), { proxy_ids: [7] })
  })

  it('批量只有 null 是不变；投影不与可变草稿共享数组', () => {
    assert.deepEqual(buildBatchProxyFields(null), {})
    assert.deepEqual(buildBatchProxyFields([]), { proxy_ids: [] })
    const ids = [9, 4]
    const fields = buildBatchProxyFields(ids)
    ids.reverse()
    assert.deepEqual(fields, { proxy_ids: [9, 4] })
  })

  it('16 条可提交；超限、重复和非法 ID 不能变成部分替换或清空', () => {
    const ids = Array.from({ length: 16 }, (_, i) => i + 1)
    assert.deepEqual(buildAccountPatch([], ids), { proxy_ids: ids })
    for (const invalid of [[...ids, 17], [7, 7], [0], [-1], [2.5], [NaN], [Number.MAX_SAFE_INTEGER + 1]]) {
      assert.throws(() => buildAccountPatch([3], invalid), /proxy_ids/)
      assert.throws(() => buildBatchProxyFields(invalid), /proxy_ids/)
    }
  })

  const edge = { id: 31, name: 'edge', scheme: 'http', host: 'same', port: 80, enabled: false }
  const opts = { kind: 'admin', ownerId: null, value: [], disabledSuffix: ' · off', picked: [] }
  it('候选按服务器顺序区分同名同址，允许预绑停用项；已选项不能重复加入，满 16 条停止添加', () => {
    const rows = [edge, { ...edge, id: 30 }]
    const first = proxySelectItems(rows, opts)
    assert.deepEqual(first.values, ['31', '30'])
    assert.equal(first.items['31'], '#31 edge (http://same:80) · off')
    assert.notEqual(first.items['30'], first.items['31'])
    assert.deepEqual(proxySelectItems(rows, { ...opts, value: [31] }).values, ['30'])
    assert.deepEqual(proxySelectItems(rows, { ...opts, value: Array.from({ length: 16 }, (_, i) => i + 1) }).values, [])
  })

  it('翻页、刷新失败和改序不丢名称与停用状态；重取成功更新名称和状态', () => {
    const echo = { proxy_ids: [8, 9], proxy_names: ['eight', 'nine'] }
    const first = proxySelectItems([edge], { ...opts, value: [31, 8, 9], echo })
    const next = proxySelectItems([{ ...edge, id: 9, name: 'updated', enabled: true }], {
      ...opts, value: [9, 31, 8], echo, picked: first.picked,
    })
    const failed = proxySelectItems([], { ...opts, value: [31, 8, 9], echo, picked: next.picked })
    assert.deepEqual(failed.labels, ['#31 edge · off', '#8 eight', '#9 updated'])
    assert.deepEqual(failed.values, [])
    const refreshed = proxySelectItems([{ ...edge, enabled: true }], { ...opts, value: [31], picked: failed.picked })
    assert.deepEqual(refreshed.labels, ['#31 edge'])
    assert.equal(refreshed.picked.length, 1)
    assert.deepEqual(proxySelectItems([], { ...opts, value: [4, 5], echo: { proxy_id: 4, proxy_name: 'old' } }).labels, ['#4 old', '#5'])
  })

  it('转属后仅允许重新选择新属主的私池和平台代理；供应商只使用作用域内私池', () => {
    const rows = [edge, { ...edge, id: 2, owner_uid: 42 }, { ...edge, id: 3, owner_uid: 33 }]
    assert.deepEqual(proxySelectItems(rows, opts).values, ['31'])
    assert.deepEqual(proxySelectItems(rows, { ...opts, ownerId: 42 }).values, ['31', '2'])
    assert.deepEqual(proxySelectItems(rows, { ...opts, ownerId: 33 }).values, ['31', '3'])
    assert.deepEqual(proxySelectItems(rows.slice(0, 2), { ...opts, kind: 'supplier' }).values, ['2'])
  })

  it('代理窗口：删除末页后回到有效偏移，当前页选择不改变在途快照', () => {
    const { proxyPageOffset, selectedProxyIds } = proxyFormFns
    assert.equal(proxyPageOffset(41, 20, 40), 40)
    assert.equal(proxyPageOffset(40, 20, 40), 20)
    assert.equal(proxyPageOffset(0, 20, 40), 0)
    const batch = selectedProxyIds([{ id: 4 }, { id: 3 }, { id: 2 }], [2, 4, 1])
    assert.deepEqual(selectedProxyIds([{ id: 2 }], batch), [2])
    assert.deepEqual(selectedProxyIds([{ id: 1 }], batch), [])
    assert.deepEqual(batch, [4, 2])
  })

  it('代理窗口：112 行缩到 14 行时第 12 页自动回退到第 2 页，同一批 id 也必须取消选中', () => {
    const { proxyPageOffset, selectedProxyIds } = proxyFormFns
    assert.equal(proxyPageOffset(14, 10, 110), 10)
    const batch = [2, 1]
    // 新页仍含两个 id，仅靠交集无法发现翻页；必须依据窗口本身而不是翻页事件复位。
    assert.deepEqual(selectedProxyIds([{ id: 4 }, { id: 3 }, { id: 2 }, { id: 1 }], batch), [2, 1])
    assert.ok(proxyPage.includes('const windowKey = `${kind}:${limit}:${offset}:${term}`'))
    assert.ok(proxyPage.includes('const [selectedWindow, setSelectedWindow] = useState(windowKey)'))
    assert.ok(/if \(selectedWindow !== windowKey\) \{\s*setSelectedWindow\(windowKey\)\s*setSelected\(\[\]\)/.test(proxyPage))
    // 同页仅按成功返回的成员裁剪，空页也要剔除；不能因为重取就清空。
    assert.deepEqual(selectedProxyIds([], batch), [])
    assert.ok(proxyPage.includes('const selectedIds = selectedProxyIds(rows, selected)'))
    assert.ok(/else if \(q\.isSuccess && !pending && selectedIds\.length !== selected\.length\) \{\s*setSelected\(selectedIds\)/.test(proxyPage))
  })

  it('删除遇 409 显式提示先改绑，停用与删除的后果分开说明', () => {
    assert.ok(/remove\.error\.status === 409[\s\S]{0,80}proxies\.deleteConflict/.test(proxyPage))
    assert.ok(proxyPage.includes("t('proxies.disableHint')"))
    for (const locale of [enLocale, zhLocale]) {
      assert.ok(locale.includes('"deleteConflict"'))
      assert.ok(locale.includes('"disableHint"'))
    }
  })
})

describe('accounts 页面接线（源码形状）', () => {
  it('proxy 投影在 draftToPatch 内，且与归属作用域守卫平级（供应商面也要能绑自己的代理）', () => {
    // 投影已收敛到模块：页面只交草稿 + 上下文（回显 id / 作用域），不再自己组合补丁。
    assert.ok(/draftToPatch\(draft, \{[\s\S]{0,200}?echoProxyIds: baseline\.proxy,[\s\S]{0,80}?isSupplierScope,/.test(accounts))
    // proxy 赋值必须与 supplier_user_id 的守卫**平级**（同为函数体顶层语句）：
    // 写进那个分支就会让供应商永远绑不上自己的代理。缩进是最廉价的结构判据。
    const at = draftModule.indexOf('export function draftToPatch(')
    const end = draftModule.indexOf('export function assertCreate(')
    assert.ok(at !== -1 && end > at, '找不到 draftToPatch')
    const body = draftModule.slice(at, end)
    assert.match(body, /^ {2}if \(d\.supplier_user_id !== undefined && !ctx\.isSupplierScope\)/m)
    // 批量注入的 proxyFields 优先（批量清空必须发 []，不能用单条的 echo 规则），
    // 未注入时才走单条的 buildAccountPatch；两者都必须是函数体顶层语句。
    assert.match(body, /^ {2}if \(ctx\.proxyFields !== undefined\) Object\.assign\(p, ctx\.proxyFields\)/m)
    assert.ok(/^ {2}else if \(d\.proxy !== undefined\) Object\.assign\(p, buildAccountPatch\(ctx\.echoProxyIds, d\.proxy\)\)/m.test(body))
    // 先后关系：归属守卫在前、proxy 在后（不是嵌套）
    assert.ok(body.indexOf('d.supplier_user_id') < body.indexOf('buildAccountPatch('), 'proxy 投影必须在归属守卫之后执行')
  })

  it('批量编辑默认「不变」（草稿缺键 ⇒ null），投影走 buildBatchProxyFields', () => {
    assert.ok(accounts.includes('value={batchDraft.proxy ?? null}'))
    assert.ok(accounts.includes("v === null ? clearBatch('proxy') : updateBatch('proxy', v)"))
    assert.match(accounts, /buildBatchProxyFields\(batchDraft\.proxy \?\? null\)/)
    // 旧快照表单已删：任何 batchForm 引用都说明又长回了第二份真值。
    assert.equal(/\bbatchForm\b/.test(accounts), false)
  })

  it('单条编辑的出口代理 Select 不按凭据类型置灰（codex 面 v7 已覆盖）', () => {
    const anchor = accounts.indexOf('accounts.proxy.label')
    assert.notEqual(anchor, -1, '找不到出口代理的 Label')
    const block = accounts.slice(anchor, accounts.indexOf('</div>', anchor))
    assert.match(block, /dialogOpen && \([\s\S]*?<ProxyPicker[\s\S]*?echo=\{editing\}/)
    assert.match(block, /disabled=\{save\.isPending\}/, '只在保存中置灰')
    assert.ok(!/isCodex/.test(block), '出口代理选择器不得按 codex 类型分流')
  })

  it('代理池页面用的作用域来自 useAccountSurface（不硬编码 admin）', () => {
    const hook = read('./use-proxy-window.ts')
    assert.match(hook, /useAccountSurface\(\)/)
    assert.match(hook, /const queryKey = \['proxies', kind, params\]/)
    assert.match(hook, /const params = \{ limit, offset, search \}/)
    assert.match(hook, /useDebounced\(term\.trim\(\), 300\)/)
    assert.match(hook, /\[limit, setLimit\] = useState\(20\)/)
    assert.match(hook, /setTerm\(value\); setOffset\(0\)/)
    assert.match(hook, /setLimit\(value\); setOffset\(0\)/)
    assert.match(hook, /gcTime: 0/)
    assert.match(hook, /enabled: !searching/)
    assert.doesNotMatch(hook, /placeholderData|keepPreviousData|prefetchQuery/)
    assert.match(hook, /const total = q\.data\?\.total \?\? 0/)
    assert.match(hook, /proxyPageOffset\(total, limit, offset\)/)
    assert.match(proxyPage, /<Pagination\s+total=\{total\}\s+limit=\{limit\}\s+offset=\{offset\}/)
    assert.match(proxyPage, /setSelected\(c \? rows\.map\(p => p\.id\) : \[\]\)/)
    assert.match(proxyPage, /invalidateQueries\(\{ queryKey: \['proxies', kind\] \}\)/)
    assert.match(proxyPage, /pageSizes=\{\[10, 20, 50, 100, 200\]\}/)
    assert.match(proxyPage, /onChange=\{e => changeSearch\(e\.target\.value\)\}/)
    assert.match(proxyPage, /onOffsetChange=\{setOffset\}\s+onLimitChange=\{changeLimit\}/)
    assert.match(proxyPage, /q\.isError[\s\S]*?pending[\s\S]*?!q\.isError && rows\.length === 0/)
    assert.match(proxyPage, /q\.refetch\(\)/)
    for (const locale of [enLocale, zhLocale]) {
      for (const key of ['searchProxy', 'noProxyMatches', 'selectPage']) assert.ok(locale.includes(`"${key}"`))
    }
    // 供应商面差异：无归属列、无「分配给账号」动作
    assert.match(proxyPage, /\{showOwner && <TableHead className="w-28">/)
  })
})

describe('地址判据只在后端（C3：删掉前端第二套 IP 分类器）', () => {
  // 扫的是**剥掉部分注释后的源码文本**（不是语法树）：下面剥块注释与**整行**行注释
  // （注释里出现「已删 isPrivateEgressHost」是好事，不该让门禁误报）。行尾的行注释
  // （`x = 1 // 备注`）与字符串字面量仍留在文本里会被扫到——所以私网段/特殊名不要写在
  // 行尾注释或字符串里。这是一条廉价的文本门禁，不是解析器。
  const proxyFormCode = proxyForm.replace(/\/\*[\s\S]*?\*\//g, '').replace(/^\s*\/\/.*$/gm, '')

  it('proxy-form.ts 不再导出私网判定，也不再解析 IPv4/IPv6', () => {
    assert.ok(!/isPrivateEgressHost|parseIPv4|isPrivateIP/.test(proxyFormCode), '前端不得再维护 IP 分类器')
    // 私网段名单是"第二份事实"的形状特征：出现在前端**代码**里就说明有人把它加回来了。
    for (const hint of ['192.168', '172.16', '10.0.0', 'fc00::', 'fe80::', '.localhost', 'fe00']) {
      assert.ok(!proxyFormCode.includes(hint), `proxy-form.ts 不得出现私网段/特殊名 ${hint}`)
    }
  })

  it('供应商面的提示是固定说明（不随 host 输入变化），失败时透出后端 message', () => {
    // 固定说明：键与 JSX 都只有一处，且不挂在任何"私网判定"状态上。
    assert.match(proxyPage, /\{t\('proxies\.hostPolicyHint'\)\}/)
    assert.ok(!/privateHost/.test(proxyPage), '页面不得再有 privateHost 提示状态')
    // 400（内网/回环拒绝）没有字段级错误清单 ⇒ 展示后端 message。
    assert.match(proxyPage, /errMsg\(save\.error\)/)
  })

  it('i18n 两侧同批：hostPolicyHint 存在、旧的两条私网提示已删净', () => {
    for (const locale of [enLocale, zhLocale]) {
      assert.ok(locale.includes('"hostPolicyHint"'), '两侧都要有 hostPolicyHint')
      assert.ok(!locale.includes('"privateHostHint"'), '旧的 privateHostHint 必须删净')
      assert.ok(!locale.includes('"privateHostRejected"'), '旧的 privateHostRejected 必须删净')
    }
  })
})

// 批量导入（spec-proxy-import）的接线：解析、路径、文案分流各自**只有一处**实现。
describe('批量导入接线（spec-proxy-import）', () => {
  it('页面把请求交给 api.importProxies，不自己拼路径（切 base 即切作用域）', () => {
    assert.match(proxyPage, /api\.importProxies\(/)
    assert.ok(!proxyPage.includes('/proxies/import'), '页面不得自己拼路径')
    assert.match(client, /importProxies = \(rows:[\s\S]{0,120}?'\/proxies\/import'/)
  })

  it('粘贴文本的拆分只发生在 lib/proxy-form（页面不自己 split/正则）', () => {
    assert.match(proxyPage, /parseProxyImportLines\(/)
    assert.ok(!proxyPage.includes(".split('\\n')"), '文本拆分只在 lib/proxy-form 一处')
  })

  it('派生 name 复用 proxyEndpoint（与列表展示同一拼法，不另写一份）', () => {
    // 基名只有一个拼法；批次内序号是**第二遍**（assignImportNames）的事，页面不参与。
    assert.match(proxyForm, /const base = proxyEndpoint\(\{ scheme, host, port \}\)/)
    assert.match(proxyForm, /return assignImportNames\(out\)/)
  })

  it('失败行按 reason 分流：conflict 用本地化文案，其余透出后端原文', () => {
    assert.match(proxyPage, /r\.reason === 'conflict' \? t\('proxies\.nameConflict'\) : \(r\.error \?\?/)
  })

  it('上限与空态都挡住提交（不在服务端才发现超限）', () => {
    assert.match(proxyPage, /importable\.length > PROXY_IMPORT_MAX_ROWS/)
    assert.match(proxyPage, /disabled=\{importMut\.isPending \|\| importable\.length === 0 \|\| overCap\}/)
  })

  it('结果表用提交时的行快照标回原文行号（响应只有请求下标）', () => {
    assert.match(proxyPage, /const at = submitted\[r\.index\]/)
    assert.match(proxyPage, /setSubmitted\(importable\.map/)
  })

  it('i18n 两侧同批：导入文案键集在 en/zh 一致', () => {
    const keys = (src: string) => {
      const start = src.indexOf('"importTitle"')
      assert.notEqual(start, -1, '找不到 importTitle')
      const end = src.indexOf('"importErrors"', start)
      assert.notEqual(end, -1, '找不到 importErrors')
      return [...src.slice(start, end).matchAll(/"([A-Za-z]+)":/g)].map(m => m[1]).sort()
    }
    assert.deepEqual(keys(enLocale), keys(zhLocale))
    // 解析错误码也必须两侧齐全（页面按 DynamicKey 拼，缺一条就是运行时露出原始 key）。
    const errKeys = (src: string) => {
      const start = src.indexOf('"importErrors"')
      const end = src.indexOf('}', start)
      return [...src.slice(start, end).matchAll(/"([A-Za-z]+)":/g)].map(m => m[1]).sort()
    }
    assert.deepEqual(errKeys(enLocale), errKeys(zhLocale))
    assert.deepEqual(errKeys(enLocale), [
      'badHost', 'badPort', 'badScheme', 'emptyHost', 'emptyUsername', 'importErrors', 'nameTooLong', 'needPort',
    ])
  })
})

// 探测列是 last_probe_ip / last_probe_error 的**唯一渲染点**（spec-probe §3.3 三态矩阵）。
// 这里守两条最容易静默回归的接线：出口 IP 有没有被读出来，错误文本有没有又被 ok 门控起来。
describe('探测列：出口 IP 与错误文本（spec-probe §3.3）', () => {
  it('last_probe_ip 非空 ⇒ 行内显示「出口 IP」，mono + tabular-nums 且可选中', () => {
    assert.match(proxyPage, /\{p\.last_probe_ip && \(/)
    assert.match(proxyPage, /t\('proxies\.probeEgressIP'\)/)
    assert.match(proxyPage, /className="font-mono tabular-nums">\{p\.last_probe_ip\}/)
    assert.match(proxyPage, /select-text/, '出口 IP 要可复制')
  })

  it('last_probe_error 与 last_probe_ok 解耦：ok=true 时同样显示（否则取 IP 失败的原因不可见）', () => {
    // 旧形状把错误文本包在 `!p.last_probe_ok && …` 里 ⇒ ok=true + error≠'' 的三态行永远看不到原因。
    assert.ok(
      !/!\s*p\.last_probe_ok\s*&&\s*p\.last_probe_error/.test(proxyPage),
      '错误文本不得再由 last_probe_ok 门控',
    )
    assert.match(proxyPage, /\{p\.last_probe_error && \(/)
    // 既有展示口径不变：truncate 80 + title 全文。
    assert.match(proxyPage, /title=\{p\.last_probe_error\}>\{truncate\(p\.last_probe_error, 80\)\}/)
  })

  it('i18n 标签两侧同键同批（zh「出口 IP」/ en「Egress IP」）', () => {
    assert.match(zhLocale, /"probeEgressIP": "出口 IP"/)
    assert.match(enLocale, /"probeEgressIP": "Egress IP"/)
  })
})

// 批量探测（spec batch-probe §1）：前端有界并发扇出。这里守三条最容易静默回归的接线——
// 并发上限只有一个来源、批量路径只在全部结束后刷一次列表、逐条完成即回填。
describe('批量探测接线（spec batch-probe §1）', () => {
  // 跑批函数的函数体：以 `const runBatchProbe = async () => {` 起，到其**两空格缩进的收尾 `}`**
  // 为止（体内没有更浅的闭合行）。按结构锚点切片，不按行号。
  const batchRunner = (() => {
    const at = proxyPage.indexOf('const runBatchProbe = async () => {')
    assert.notEqual(at, -1, '找不到批量探测的跑批函数')
    const end = proxyPage.indexOf('\n  }\n', at)
    assert.notEqual(end, -1, '跑批函数的收尾花括号找不到（缩进变了要同步改本锚点）')
    return proxyPage.slice(at, end)
  })()

  // 单条探测的包装（页面侧上限 + 失败转 outcome）：同样的结构锚点切片。
  const probeOnce = (() => {
    const at = proxyPage.indexOf('const probeOnce = async (id: number): Promise<ProbeOutcome> => {')
    assert.notEqual(at, -1, '找不到 probeOnce')
    const end = proxyPage.indexOf('\n  }\n', at)
    assert.notEqual(end, -1, 'probeOnce 的收尾花括号找不到')
    return proxyPage.slice(at, end)
  })()

  it('★ 并发常量只定义一处：页面从 lib/proxy-form 取用，绝不写字面量（M10 靶子）', () => {
    // 定义点唯一：三份源码里 `PROBE_CONCURRENCY = <数字>` 只出现一次。
    const defs = (proxyForm + proxyPage + concurrencySrc).match(/PROBE_CONCURRENCY\s*=\s*\d/g) ?? []
    assert.equal(defs.length, 1, 'PROBE_CONCURRENCY 只能有一个定义点')
    assert.match(proxyForm, /export const PROBE_CONCURRENCY = 4/)
    // 使用点必须传常量（改常量 1 / 100 时 mapWithConcurrency 单测的峰值断言会红）。
    assert.match(batchRunner, /mapWithConcurrency\(ids, PROBE_CONCURRENCY,/)
    assert.ok(!/mapWithConcurrency\([^)]*,\s*\d+\s*,/.test(batchRunner), 'limit 必须是常量，不是字面量')
  })

  it('按钮：无选中或 running 时禁用，文案在「批量探测 (N)」与「探测中 x/N」之间切换', () => {
    const at = proxyPage.indexOf('data-od-id="proxy-batch-probe"')
    assert.notEqual(at, -1, '找不到批量探测按钮')
    const btn = proxyPage.slice(proxyPage.lastIndexOf('<Button', at), proxyPage.indexOf('</Button>', at))
    assert.match(btn, /disabled=\{running \|\| selectedIds\.length === 0\}/)
    assert.match(btn, /t\('proxies\.batchProbeRunning', \{ done: /)
    assert.match(btn, /t\('proxies\.batchProbe', \{ count: selectedIds\.length \}\)/)
  })

  it('★ 只在全部结束后 invalidate 一次（M11 靶子：改成每条都刷必红）', () => {
    assert.equal(batchRunner.match(/invalidate\(\)/g)?.length, 1, '批量路径只能有一处 invalidate')
    assert.ok(
      batchRunner.indexOf('await mapWithConcurrency') < batchRunner.indexOf('invalidate()'),
      '刷新必须在全部探测之后（逐条刷 = 每条都重载列表）',
    )
    // 单条 probe mutation 的 onSuccess 就是「每条都刷」——批量路径不得复用它。
    assert.ok(!/probe\.mutate/.test(batchRunner), '批量路径不得复用单条 probe mutation')
  })

  it('逐条完成即回填（单条失败也进结果表），不是等全部结束才显示', () => {
    assert.match(batchRunner, /setLive\(prev => applyOutcome\(prev, id, outcome\)\)/)
    // 请求失败在 probeOnce 内转成 outcome：既不 reject（否则整批提前收尾），也不丢行。
    assert.match(probeOnce, /catch \(e\) \{[\s\S]{0,160}?kind: 'requestFailed'/)
    assert.match(probeOnce, /return \{ kind: 'row', row, at: row\.last_probe_at/, '200 结论同样落成 outcome')
    // 渲染：本轮结论（含第四态）经 probeCell 交给 ProbeCell；占位只给「在跑、还没结论」的行。
    assert.match(
      proxyPage,
      /const probeCell = \(p: ProxyView\) => \{[\s\S]{0,220}?<ProbeCell p=\{probeView\(p, outcome\)\} live=\{outcome\} pending=\{running && inBatch\(p\.id\) && outcome === undefined\} \/>/,
    )
    // 归属判定走批次快照：跑批期间 rows 变化不改变「谁在跑、结果给谁」。
    assert.match(
      proxyPage,
      /const liveFor = \(id: number\): ProbeOutcome \| undefined => \(running && !inBatch\(id\) \? undefined : live\.get\(id\)\)/,
    )
  })

  it('★ 批次快照固定归属：跑批期间 rows 变化不得让在跑的行丢占位/丢结果（P1-3）', () => {
    assert.match(proxyPage, /const \[batchIds, setBatchIds\] = useState<number\[\] \| null>\(null\)/)
    assert.match(proxyPage, /const inBatch = \(id: number\) => batchSet !== null && batchSet\.has\(id\)/)
    assert.match(batchRunner, /setBatchIds\(ids\)/, '开始时把选中集固定成批次快照')
    assert.match(batchRunner, /setBatchIds\(null\)/, '结束时清快照')
    // 占位/归属都不得回退到每帧从 rows 派生的 selectedSet（那正是 P1-3 的回归形状）。
    assert.ok(!/pending=\{running && selectedSet\.has/.test(proxyPage), '占位判定不得回退到 selectedSet')
    assert.ok(!/withLiveProbe/.test(proxyPage), '结果归属不得绕过批次快照（旧的 withLiveProbe 已删除）')
  })

  it('★ 刷新失败时保留已拿到的结论：按 query error 判定，不看 promise（P1-2）', () => {
    // invalidateQueries 在 refetch 失败时**仍然 resolve** ⇒ 判据只能是 query 的 error 状态。
    assert.match(batchRunner, /const refresh = qc\.getQueryState\(queryKey\)/)
    assert.match(batchRunner, /const refreshError = refresh\?\.error/)
    assert.match(
      batchRunner,
      /if \(refresh\?\.status === 'success' && !refresh\.isInvalidated\) \{[\s\S]{0,260}?pruneForRound\(prev, myRun, runRef\.current\)/,
      '只有刷新成功才丢成功结论',
    )
    assert.ok(!/\.then\(\(\) => setLive\(/.test(batchRunner), '不得只按 promise 收尾（失败也 resolve）')
    // 刷新失败要让用户知道（复用既有 loadFailed 文案，不新造键）。
    assert.match(batchRunner, /t\('common\.loadFailed', \{ message:/)
  })

  it('★ 轮次令牌：上一轮的收尾不得清掉新一轮的结果（B）', () => {
    assert.match(proxyPage, /const runRef = useRef\(0\)/)
    assert.match(batchRunner, /const myRun = runRef\.current \+ 1\n    runRef\.current = myRun/)
    // 跨轮不生效的判定被搬进纯函数（probe-live.test.ts 有专项用例），这里守调用点。
    assert.match(batchRunner, /pruneForRound\(prev, myRun, runRef\.current\)/)
  })

  it('★ 服务端重新决定这一行 ⇒ 本地结论作废（A：单条探测 / 编辑 / 删除三处）', () => {
    // 单条探测成功：服务端已写回更新的 last_probe_*。
    assert.match(proxyPage, /onSuccess: \(_row, id\) => \{[\s\S]{0,220}?setLive\(prev => dropIds\(prev, \[id\]\)\)/)
    // 编辑保存成功：被编辑的那一行。
    assert.match(proxyPage, /if \(editing\) setLive\(prev => dropIds\(prev, \[editing\.id\]\)\)/)
    // 删除成功：整行消失。
    assert.match(proxyPage, /onSuccess: \(_res, id\) => \{[\s\S]{0,260}?setLive\(prev => dropIds\(prev, \[id\]\)\)/)
    // 刷新后服务端更晚的结论由 pickLive 的 at 比较兜住（差异语义的用例在 probe-live.test.ts）。
    assert.match(proxyPage, /pickLive\(p, liveFor\(p\.id\)\)/)
  })

  it('★ requestFailed 是第四态：不写探测列、单独分支渲染（C）', () => {
    assert.match(proxyPage, /live\?\.kind === 'requestFailed'/, '第四态必须有独立分支')
    const at = proxyPage.indexOf("live?.kind === 'requestFailed'")
    const branch = proxyPage.slice(at, proxyPage.indexOf('if (p.last_probe_at == null)', at))
    assert.ok(!/last_probe_ok/.test(branch), '第四态不得读/写 ok 列（显示「可达/不可达」就是伪造结论）')
    assert.match(branch, /t\('proxies\.batchProbeRequestFailed'/)
    // 合并只由 probeView 做（requestFailed 原样返回列表快照，见 probe-live.test.ts）。
    assert.match(proxyPage, /p=\{probeView\(p, outcome\)\}/)
  })

  it('★ 删除后不留幽灵：live 与选中集一起清；跑批期间禁止改/删（D）', () => {
    assert.match(
      proxyPage,
      /setLive\(prev => dropIds\(prev, \[id\]\)\)\n      setSelected\(s => s\.filter\(x => x !== id\)\)/,
      '删除成功要同时清掉本地结论与选中项',
    )
    assert.match(proxyPage, /title=\{t\('common\.edit'\)\} onClick=\{\(\) => openEdit\(p\)\} disabled=\{running\}/)
    assert.match(proxyPage, /title=\{t\('common\.delete'\)\} onClick=\{\(\) => setDeleting\(p\)\} disabled=\{running\}/)
  })

  it('★ 单条调用有页面侧上限：超时常量与并发上限同处、只一处（E）', () => {
    const defs = (proxyForm + proxyPage).match(/PROBE_CALL_TIMEOUT_MS\s*=\s*[\d_]+/g) ?? []
    assert.equal(defs.length, 1, 'PROBE_CALL_TIMEOUT_MS 只能有一个定义点')
    assert.match(proxyForm, /export const PROBE_CALL_TIMEOUT_MS = 30_000/)
    assert.match(probeOnce, /withTimeout\(\n?\s*api\.probeProxy\(id\),\n?\s*PROBE_CALL_TIMEOUT_MS,/)
    assert.match(probeOnce, /t\('proxies\.batchProbeTimedOut', \{ seconds: PROBE_CALL_TIMEOUT_MS \/ 1000 \}\)/)
    // 超时也是 requestFailed 结论（否则一条悬挂调用会让 running 永久为真）。
    assert.match(probeOnce, /kind: 'requestFailed'/)
  })

  it('汇总 toast 分三档 + 请求失败（§3.3：ok 且有错误 ≠ 成功）', () => {
    assert.match(batchRunner, /if \(outcome\.kind === 'requestFailed'\) requestFailed\+\+/)
    assert.match(batchRunner, /else if \(!outcome\.row\.last_probe_ok\) unreachable\+\+/)
    assert.match(batchRunner, /else if \(outcome\.row\.last_probe_error\) egressFailed\+\+/, 'TCP 通但取 IP 失败要单列')
    assert.match(batchRunner, /t\('proxies\.batchProbeOutcomes', \{ reachable, unreachable, egressFailed, requestFailed \}\)/)
    assert.match(batchRunner, /type: reachable === ids\.length \? 'success' : 'error'/)
    assert.ok(!proxyPage.includes("'proxies.batchProbeSummary'"), '旧的双档汇总键必须删净')
    for (const locale of [enLocale, zhLocale]) {
      assert.ok(locale.includes('"batchProbeOutcomes"'), '新旧键两侧都要有 batchProbeOutcomes')
      assert.ok(!locale.includes('"batchProbeSummary"'), '旧的双档汇总键必须删净')
    }
  })

  it('多选列照 accounts 页做法：表头全选 + 行内 checkbox + data-state 高亮', () => {
    assert.match(proxyPage, /const \[selected, setSelected\] = useState<number\[\]>\(\[\]\)/)
    assert.match(proxyPage, /indeterminate=\{someChecked && !allChecked\}/)
    assert.match(proxyPage, /const toggleRow = \(id: number\) => setSelected/)
    assert.match(proxyPage, /data-state=\{selectedSet\.has\(p\.id\) \? 'selected' : undefined\}/)
  })

  it('选中集跑完不清空（失败的常常要重试）', () => {
    assert.ok(!/setSelected\(\[\]\)/.test(batchRunner), '批量路径不得清空选中集')
  })
})

// 三条**创建**路径（新建 / 导入 / 设备码登录）都能在创建时选出口代理。
describe('账号创建三条路径的代理接线（源码形状）', () => {
  it('新建对话框不再把代理选择器藏在编辑态后面', () => {
    // 判据取**正向**：在代理块窗口里必须能改草稿的 proxy，且标签之前不得有
    // `{editing && (` 之类的门。只否定一种旧写法会被 `{editing ? (…) : null}` /
    // `<Field hidden={!editing}>` 绕过去；注释先剥掉，免得注释里的旧形状假红。
    const code = accounts.replace(/\/\*[\s\S]*?\*\//g, '').replace(/^\s*\/\/.*$/gm, '')
    const at = code.indexOf("t('accounts.proxy.label')")
    assert.ok(at > 0, '找不到代理块标签')
    const before = code.slice(Math.max(0, at - 320), at)
    assert.ok(!/\{editing && \(/.test(before), '代理块不得再被 editing 包裹（创建态也要能选）')
    assert.ok(!/hidden=\{!editing\}/.test(before), '代理块不得用 hidden 藏起来')
    const block = code.slice(at, code.indexOf('</div>', at))
    assert.match(block, /update\('proxy', v\)/, '创建态必须能写进草稿')
    assert.match(block, /ownerId=\{view\.supplier_user_id\}/)
    assert.match(code, /editing \? t\('accounts\.proxy\.hint'\) : t\('accounts\.proxy\.createHint'\)/)
  })

  it('转属后丢弃旧草稿，有原绑定时必须重选或主动确认直连，提交与按钮都守卫', () => {
    assert.ok(accounts.includes("clear('proxy')"))
    assert.ok(accounts.includes('if (proxyReselect) return'))
    assert.ok(accounts.includes('proxyReselect ||'))
    assert.ok(accounts.includes('reselect={proxyReselect}'))
    for (const dialog of [importDialog, loginDialog]) assert.ok(dialog.includes('ownerId={ownerFields?.supplier_user_id}'))
  })

  it('代理窗口：四处只挂载当前对话框的同一选择器，全部可翻页搜索，忙时不改值', () => {
    for (const [src, count] of [[accounts, 2], [importDialog, 1], [loginDialog, 1]] as const) {
      assert.equal(src.match(/<ProxyPicker\b/g)?.length ?? 0, count)
      assert.ok(!/listProxies\(|proxiesQ|proxySelectItems\(/.test(src))
    }
    assert.ok(/batchUpdateOpen && \(\s*<ProxyPicker\s+batch\b/.test(accounts))
    assert.ok(/open && <ProxyPicker value=\{cfgProxy\} disabled=\{isPending\}/.test(importDialog))
    assert.ok(/open && <ProxyPicker value=\{proxyIds\} disabled=\{pickersBusy\}/.test(loginDialog))
    const picker = read('../components/proxy-picker.tsx')
    assert.match(picker, /useProxyWindow\(\)/)
    assert.match(picker, /changeSearch\(e\.target\.value\)/)
    assert.match(picker, /values\.map\(/)
    assert.doesNotMatch(picker, /Object\.entries\(/)
    assert.match(picker, /!values\.includes\(next\)/)
    assert.match(picker, /setOffset\(offset - limit\)/)
    assert.match(picker, /setOffset\(offset \+ limit\)/)
    assert.match(picker, /disabled=\{disabled \|\| pending \|\| offset \+ limit >= total\}/)
    assert.match(picker, /q\.isError/)
    assert.match(picker, /q\.refetch\(\)/)
    assert.equal(/useQuery/.test(importDialog), false, '导入对话框不自建 query')
    assert.equal(/useQuery/.test(loginDialog), false, '登录对话框不自建 query')
  })

  it('添加控件与有序选中列表分离，失败时不选旧数据；供应商空态不承诺直连', () => {
    const picker = read('../components/proxy-picker.tsx')
    assert.ok(picker.includes('value={null}'))
    assert.ok(picker.includes('proxySelectItems(q.isError ? [] : rows,'))
    assert.ok(picker.includes("kind === 'supplier'"))
    for (const key of ['clearOwned', 'noOwned', 'invisibleHint', 'moveUp', 'moveDown', 'remove']) {
      assert.ok(picker.includes(`accounts.proxy.${key}`), key)
    }
  })

  it('导入与登录同用创建投影，设备码发起不带代理，SIWC 两步都带；重开清空', () => {
    assert.ok(importDialog.includes('...buildAccountPatch([], cfgProxy)'))
    // 归属切换也会清空代理；这里只检查开窗实际走到的复位路径。
    const onOpen = (src: string) => src.match(/useEffect\(\(\) => \{\n((?:    .*\n)+)  \}, \[open\]\)/)?.[1] ?? ''
    assert.match(onOpen(importDialog), /if \(!open\) return\s+.*setCfgProxy\(\[\]\)/)
    assert.match(onOpen(loginDialog), /^\s*reset\(\)/)
    const reset = loginDialog.split('const reset = () => {')[1]?.split('\n  }')[0] ?? ''
    assert.match(reset, /^\s*setProxyIds\(\[\]\)/m)
    assert.doesNotMatch(importDialog + loginDialog, /\bproxy_id\b/)
    for (const call of ['completeCodexDeviceLogin', 'startCodexSIWCLogin', 'completeCodexSIWCLogin']) {
      const request = loginDialog.split(`await api.${call}({`)[1]?.split('})')[0]
      assert.ok(request?.includes('...buildAccountPatch([], proxyIds)'), call)
    }
    assert.doesNotMatch(loginDialog.split('await api.startCodexDeviceLogin(')[1].split('\n')[0], /proxyIds/)
  })

  it('创建态提示文案两侧都有', () => {
    for (const locale of [enLocale, zhLocale]) {
      assert.ok(locale.includes('"createHint"'), 'accounts.proxy.createHint 必须两侧同时存在')
    }
  })
})
