// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 邀请提示条的**两半门禁**（spec org-member-selfservice S4 / A10）：
//
//   ① 纯判据（node --test 可跑）：仅 `/user` 面渲染；pending 过滤（含过期判断）；
//      ≤3 条截断 +「还有 N 条」计数；请求体只发 `{id}`；失效键恰好三个前缀键。
//   ② 源码形状（web 无 jsdom，渲染无法测）：单个 `Alert`（+ `AlertAction`，来自既有
//      `components/ui/alert.tsx`，不引入 base-ui 直 import / 不新建 Banner 层）；无 pending
//      返回 null；query `enabled` 仅 user 面 + 已登录；接受成功失效三前缀键 + toast；
//      失败行内展示；挂载点在 `</header>` 之后、`app-shell-content` 之前。
//
// ⚠ web 的测试不得读 web/ 之外的文件（Dockerfile 的 web stage 只 COPY web/）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

import {
  INVITATION_ACCEPT_INVALIDATE_KEYS,
  INVITE_BANNER_LIMIT,
  MY_INVITATIONS_QUERY_KEY,
  inviteBannerView,
  invitationActionBody,
  isInvitationExpired,
  isInviteBannerPath,
  pendingInvitations,
  type InvitationView,
} from './invitations.ts'

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')

// 剥注释（字符串/模板字面量感知，本地副本，写法同 lib/stats-cache.test.ts）：
// 形状断言只在真代码上做（注释里解释「旧实现是窗口」是合法的）。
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

const BANNER = read('../components/invite-banner.tsx')
const SHELL = read('../components/app-shell.tsx')
const CLIENT = read('../lib/api/client.ts')

const NOW = Date.parse('2026-12-14T12:00:00Z')

const invite = (patch: Partial<InvitationView> & { id: number }): InvitationView => ({
  org_name: `Org ${patch.id}`,
  status: 'pending',
  expires_at: '2026-12-31T00:00:00Z',
  ...patch,
})

describe('A10 纯判据：仅 /user 面渲染', () => {
  it('`/user` 精确与 `/user/` 前缀命中；/app、/userx、/ 等一律不命中', () => {
    for (const p of ['/user', '/user/', '/user/organization', '/user/stats', '/user/supplier/accounts']) {
      assert.equal(isInviteBannerPath(p), true, `应命中：${p}`)
    }
    for (const p of ['/', '/app', '/app/organizations', '/app/users', '/userx', '/users', '/user-foo']) {
      assert.equal(isInviteBannerPath(p), false, `不得命中：${p}`)
    }
  })
})

describe('A10 纯判据：pending 过滤 + 过期判断 + ≤3 截断', () => {
  it('只留 status=pending 且未过期（过期但状态仍 pending 的行不摆成可操作）', () => {
    const rows = [
      invite({ id: 1, expires_at: '2026-12-20T00:00:00Z' }),
      invite({ id: 2, status: 'accepted' }),
      invite({ id: 3, status: 'declined' }),
      invite({ id: 4, status: 'revoked' }),
      invite({ id: 5, status: 'expired' }),
      invite({ id: 6, expires_at: '2026-12-01T00:00:00Z' }), // 已过期（状态仍 pending）
    ]
    assert.deepEqual(pendingInvitations(rows, NOW).map(r => r.id), [1])
  })

  it('过期判据：到点即过期（≤）；不可解析的时间不算过期（交给服务端判）', () => {
    assert.equal(isInvitationExpired({ expires_at: '2026-12-14T12:00:00Z' }, NOW), true)
    assert.equal(isInvitationExpired({ expires_at: '2026-12-14T11:59:59Z' }, NOW), true)
    assert.equal(isInvitationExpired({ expires_at: '2026-12-14T12:00:01Z' }, NOW), false)
    assert.equal(isInvitationExpired({ expires_at: 'not-a-date' }, NOW), false)
  })

  it('截断：≤3 条原样、>3 条只列 3 条并给出「还有 N 条」（N = 可操作 pending 数 - 3）', () => {
    assert.equal(INVITE_BANNER_LIMIT, 3)
    assert.deepEqual(inviteBannerView([], NOW), { shown: [], more: 0 })
    const three = [invite({ id: 1 }), invite({ id: 2 }), invite({ id: 3 })]
    assert.deepEqual(inviteBannerView(three, NOW), { shown: three, more: 0 })
    const five = [1, 2, 3, 4, 5].map(id => invite({ id }))
    const view = inviteBannerView(five, NOW)
    assert.deepEqual(view.shown.map(r => r.id), [1, 2, 3])
    assert.equal(view.more, 2, '还有 2 条')
  })

  it('非 pending / 已过期的行不挤占 3 条名额（more 只按可操作的 pending 计）', () => {
    const rows = [
      invite({ id: 1, status: 'declined' }),
      invite({ id: 2, expires_at: '2026-01-01T00:00:00Z' }),
      invite({ id: 3 }),
      invite({ id: 4 }),
      invite({ id: 5 }),
      invite({ id: 6 }),
    ]
    const view = inviteBannerView(rows, NOW)
    assert.deepEqual(view.shown.map(r => r.id), [3, 4, 5])
    assert.equal(view.more, 1)
  })
})

describe('A10 纯判据：请求体与失效键', () => {
  it('accept/decline 只发 `{id}`（不带 token：服务端要求 id 与 token 恰一）', () => {
    assert.deepEqual(invitationActionBody(7), { id: 7 })
    assert.deepEqual(Object.keys(invitationActionBody(7)), ['id'])
  })

  it('接受成功失效三个前缀键；不得升级成 [user] 整前缀（会命中开关缓存）', () => {
    assert.deepEqual(MY_INVITATIONS_QUERY_KEY, ['user', 'me', 'invitations'])
    assert.deepEqual(INVITATION_ACCEPT_INVALIDATE_KEYS, [
      ['user', 'me', 'org'],
      ['user', 'me', 'invitations'],
      ['user', 'org'],
    ])
    for (const key of INVITATION_ACCEPT_INVALIDATE_KEYS) {
      assert.ok(key.length >= 2, `失效键过宽（整前缀）：${JSON.stringify(key)}`)
      assert.notDeepEqual([...key], ['user'])
    }
  })
})

describe('A10 源码形状：提示条组件与挂载点', () => {
  const code = stripComments(BANNER)

  it('单个 Alert + AlertAction（既有 ui/alert），不 import base-ui、不另建 Banner 层', () => {
    assert.match(code, /import \{ Alert, AlertAction, AlertDescription, AlertTitle \} from '@\/components\/ui\/alert'/)
    // `<Alert\b`：AlertAction/AlertTitle/AlertDescription 不算第二个 Alert 根元素
    assert.equal((code.match(/<Alert\b/g) ?? []).length, 1, '提示条必须是**单个** Alert（U2）')
    assert.equal((code.match(/<AlertAction\b/g) ?? []).length, 1, 'Action 槽位只出现一次（AlertAction）')
    assert.ok(!code.includes("from '@base-ui/"), '组件不得直 import base-ui（底座只在 components/ui）')
  })

  it('仅 /user 面 + 已登录：query enabled 收敛，无 pending 返回 null', () => {
    assert.match(code, /isInviteBannerPath\(location\.pathname\)/)
    assert.match(code, /Boolean\(userAuth\.getToken\(\)\)/)
    assert.match(code, /enabled: onUserPath && loggedIn/)
    assert.match(code, /if \(!onUserPath \|\| !loggedIn\) return null/)
    assert.match(code, /if \(shown\.length === 0\) return null/, '无 pending 必须返回 null（不占位）')
    assert.match(code, /queryKey: MY_INVITATIONS_QUERY_KEY/)
    assert.match(code, /queryFn: \(\) => userApi\.listMyInvitations\(\)/)
    assert.match(code, /import \{[\s\S]*?MY_INVITATIONS_QUERY_KEY[\s\S]*?\} from '@\/lib\/invitations'/)
    assert.ok(!code.includes("['user', 'me', 'invitations']"), 'query key 单点定义在 lib/invitations.ts（不得本地另写字面量）')
  })

  it('≤3 截断经 lib/invitations 的 inviteBannerView；每条：组织名 + 过期时间 + 接受/拒绝', () => {
    assert.match(code, /inviteBannerView\(items, nowMs\)/)
    assert.match(code, /\{inv\.org_name\}/, '每条展示组织名')
    assert.match(code, /formatDateTime\(inv\.expires_at\)/, '每条展示过期时间')
    assert.match(code, /t\('inviteBanner\.expiresAt'/)
    assert.match(code, /userApi\.acceptInvitation\(invitationActionBody\(input\.id\)\)/)
    assert.match(code, /userApi\.declineInvitation\(invitationActionBody\(input\.id\)\)/)
    assert.match(code, /t\('inviteBanner\.accept'\)/)
    assert.match(code, /t\('inviteBanner\.decline'\)/)
    assert.match(code, /more > 0 && \([\s\S]*?t\('inviteBanner\.more', \{ count: more \}\)/, '>3 条显示「还有 N 条」')
  })

  it('接受成功 ⇒ 失效三前缀键 + toast；失败行内展示；拒绝 ⇒ 本地移除 + 失效列表', () => {
    assert.match(code, /for \(const queryKey of INVITATION_ACCEPT_INVALIDATE_KEYS\)\s*\{\s*void qc\.invalidateQueries\(\{ queryKey \}\)/)
    assert.match(code, /t\('inviteBanner\.accepted'\)/)
    assert.match(code, /toast\.add\(\{ title: t\('inviteBanner\.accepted'\), type: 'success' \}\)/)
    assert.match(code, /setResolved\(prev => new Set\(prev\)\.add\(input\.id\)\)/)
    assert.match(code, /actionMut\.isError && \(/, '失败必须行内展示')
    assert.match(code, /t\('inviteBanner\.actionFailed', \{ message: errMsg\(actionMut\.error\) \}\)/)
    assert.match(code, /qc\.invalidateQueries\(\{ queryKey: MY_INVITATIONS_QUERY_KEY \}\)/)
    assert.ok(!code.includes('queryKey: [\'user\']'), '不得失效 [user] 整前缀（会命中 features/custom-pages）')
    assert.ok(!code.includes('token'), '提示条不得传 token（只发 {id}）')
  })

  it('挂载点：app-shell 的 `</header>` 之后、`app-shell-content` 之前，只挂一次', () => {
    assert.match(stripComments(SHELL), /import \{ InviteBanner \} from '@\/components\/invite-banner'/)
    const at = SHELL.indexOf('<InviteBanner />')
    const headerEnd = SHELL.indexOf('</header>')
    const content = SHELL.indexOf('data-od-id="app-shell-content"')
    assert.ok(at > 0, 'app-shell 必须挂 <InviteBanner />')
    assert.ok(headerEnd > 0 && content > headerEnd, '锚点必须存在（改名会让本门禁失效）')
    assert.ok(at > headerEnd && at < content, '<InviteBanner /> 必须在 </header> 之后、app-shell-content 之前')
    assert.equal(SHELL.split('<InviteBanner />').length - 1, 1, '提示条只挂一次（单个 Alert）')
  })
})

describe('A10 源码形状：client 方法与端点', () => {
  it('client.ts 新增 listMyInvitations / acceptInvitation / declineInvitation（body=MyInvitationAction）', () => {
    const code = stripComments(CLIENT)
    assert.match(code, /listMyInvitations = \(\) => this\.request<components\['schemas'\]\['MyInvitationList'\]>\('\/me\/invitations'\)/)
    assert.match(code, /acceptInvitation = \(b: components\['schemas'\]\['MyInvitationAction'\]\)/)
    assert.match(code, /'\/me\/invitations\/accept', \{ method: 'POST', body: JSON\.stringify\(b\) \}/)
    assert.match(code, /declineInvitation = \(b: components\['schemas'\]\['MyInvitationAction'\]\)/)
    assert.match(code, /'\/me\/invitations\/decline', \{ method: 'POST', body: JSON\.stringify\(b\) \}/)
  })
})
