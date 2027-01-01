// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// SIWC 登录前端逻辑回归（spec codex-siwc-login §4.2 / §5.1）。
//
// 三块：
//  1. 纯逻辑行为（回调粗校验 / status 分派 / 失败映射 / 状态迁移）；
//  2. 组件与页面接线的源码形状（SIWC 不进设备码 provider、pending 只在组件 state、
//     换码失败只显示固定文案、创建面不提供 siwc 模板、ext 写面仍只属于 oauth/pat）；
//  3. 动态 i18n key 的双语文案齐备（`t(siwc.errorKey)` 这类动态键不会被
//     `check:i18n` 的 extract 看到，必须在这里钉）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { deviceLoginProvider } from './device-login.ts'
import {
  SIWC_CREDENTIAL_TYPE,
  checkSIWCCallbackUrl,
  initialSiwcState,
  isSIWCCredentialType,
  siwcCompleted,
  siwcErrorKey,
  siwcFailed,
  siwcResultAction,
  siwcStarted,
  type SIWCLoginState,
  type SIWCPendingLike,
} from './siwc-login.ts'

const source = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')
const dialog = source('../components/codex-import/login-dialog.tsx')
const accounts = source('../pages/accounts.tsx')
const templates = source('../pages/templates.tsx')
const client = source('./api/client.ts')
const zh = source('../locales/zh.ts')
const en = source('../locales/en.ts')

const pending: SIWCPendingLike = {
  state: 'st-1',
  nonce: 'no-1',
  verifier: 've-1',
  device_id: 'dv-1',
  redirect_uri: 'http://127.0.0.1:1455/auth/callback',
  client_id: 'oaiapp_1',
  agent_name: 'c3api',
}

describe('SIWC 凭据类型判据', () => {
  it('只有字面量 siwc 为真', () => {
    assert.equal(SIWC_CREDENTIAL_TYPE, 'siwc')
    assert.equal(isSIWCCredentialType('siwc'), true)
    for (const ct of [undefined, null, '', 'SIWC', 'codex-oauth', 'codex-pat', 'bps', 'api_key', 'responses-special', 'custom']) {
      assert.equal(isSIWCCredentialType(ct), false, `ct=${JSON.stringify(ct)} 必须为假`)
    }
  })

  it('SIWC 不是设备码 provider：设备码语义（发码/敲码/轮询）不适用于两段式授权', () => {
    assert.equal(deviceLoginProvider('siwc'), null)
  })
})

describe('回调链接粗校验（形状判定在服务端）', () => {
  it('空/纯空白 ⇒ empty（不发请求）', () => {
    for (const raw of ['', '   ', '\n\t ']) {
      assert.deepEqual(checkSIWCCallbackUrl(raw), { ok: false, problem: 'empty' })
    }
  })

  it('不以 http 开头 ⇒ scheme（含用户最常犯的「只复制了 host」）', () => {
    for (const raw of ['127.0.0.1:1455/auth/callback?x=1', '//127.0.0.1:1455/x', 'javascript:alert(1)', 'ftp://127.0.0.1/x']) {
      assert.deepEqual(checkSIWCCallbackUrl(raw), { ok: false, problem: 'scheme' }, `raw=${JSON.stringify(raw)}`)
    }
  })

  it('http/https 一率放行，原样 trim 后上报（host/path/参数的合法性归服务端）', () => {
    assert.deepEqual(checkSIWCCallbackUrl('http://127.0.0.1:1455/auth/callback?state=st-1&x=1'), {
      ok: true,
      url: 'http://127.0.0.1:1455/auth/callback?state=st-1&x=1',
    })
    assert.deepEqual(checkSIWCCallbackUrl('  https://localhost:1455/auth/callback?a=b  '), {
      ok: true,
      url: 'https://localhost:1455/auth/callback?a=b',
    })
    // 前端不判 host/path：这些由服务端 400。整条原样交给服务端是**唯一**口径。
    assert.equal(checkSIWCCallbackUrl('http://example.com/whatever').ok, true)
  })
})

describe('complete 的 status 分派', () => {
  it('三个契约值各自映射，契约外一律 unexpected（不猜）', () => {
    assert.equal(siwcResultAction('authorized'), 'authorized')
    assert.equal(siwcResultAction('reauth_required'), 'reauth')
    assert.equal(siwcResultAction('denied'), 'denied')
    for (const s of [undefined, null, '', 'AUTHORIZED', 'pending', 'reauth', 'expired']) {
      assert.equal(siwcResultAction(s), 'unexpected', `status=${JSON.stringify(s)}`)
    }
  })
})

describe('失败面按阶段和状态码映射固定文案', () => {
  it('400/409/500/502/503 分开，其余通用', () => {
    assert.equal(siwcErrorKey(400, 'start'), 'accounts.siwc.errorStart')
    assert.equal(siwcErrorKey(400, 'complete'), 'accounts.siwc.errorInvalidCallback')
    assert.equal(siwcErrorKey(409), 'accounts.login.errorConflict')
    assert.equal(siwcErrorKey(409, 'start'), 'accounts.login.errorConflict')
    assert.equal(siwcErrorKey(500, 'start'), 'accounts.siwc.errorGeneric')
    assert.equal(siwcErrorKey(500, 'complete'), 'accounts.login.errorSaveUnconfirmed')
    assert.equal(siwcErrorKey(502), 'accounts.siwc.errorUpstream')
    assert.equal(siwcErrorKey(503), 'accounts.siwc.errorUnavailable')
    for (const s of [401, 403, 404, 501, 504, undefined, null, 0]) {
      assert.equal(siwcErrorKey(s), 'accounts.siwc.errorGeneric', `status=${JSON.stringify(s)}`)
    }
  })
})

describe('一轮登录的状态迁移', () => {
  it('初始态：无 pending、无授权页、无错误（复位入口只此一个）', () => {
    const s = initialSiwcState()
    assert.equal(s.phase, 'idle')
    assert.equal(s.pending, null)
    assert.equal(s.authorizeUrl, '')
    assert.equal(s.callback, '')
    assert.equal(s.reauth, false)
    assert.equal(s.callbackProblem, '')
    assert.equal(s.errorKey, '')
    assert.equal(s.result, null)
  })

  it('发起成功 ⇒ await，pending 与授权页来自服务端响应', () => {
    const s = siwcStarted({ authorizeUrl: 'https://auth.example/x', pending })
    assert.equal(s.phase, 'await')
    assert.equal(s.authorizeUrl, 'https://auth.example/x')
    assert.deepEqual(s.pending, pending)
    assert.equal(s.reauth, false)
    assert.equal(s.callback, '')
    assert.equal(s.errorKey, '')
  })

  it('authorized ⇒ done 并带回落库账号的邮箱/名字（不再保留 pending）', () => {
    const started = siwcStarted({ authorizeUrl: 'https://auth.example/x', pending })
    const s = siwcCompleted(
      { ...started, callback: 'http://127.0.0.1:1455/auth/callback?x=1' },
      { status: 'authorized', email: 'a@b.c', account_name: 'acc-1' },
    )
    assert.equal(s.phase, 'done')
    assert.deepEqual(s.result, { name: 'acc-1', email: 'a@b.c' })
    assert.equal(s.callback, '')
    assert.equal(s.errorKey, '')
  })

  it('reauth_required ⇒ 不报错、不清表单：保留 pending/模板上下文，只清已用掉的回调链接', () => {
    const started = siwcStarted({ authorizeUrl: 'https://auth.example/round1', pending })
    const next2: SIWCPendingLike = { ...pending, client_id: 'oaiapp_2' }
    const s = siwcCompleted(
      { ...started, callback: 'http://127.0.0.1:1455/auth/callback?x=1' },
      { status: 'reauth_required', authorize_url: 'https://auth.example/round2', pending: next2 },
    )
    // 不是错误：errorKey 必须为空，阶段回到「粘贴回调链接」。
    assert.equal(s.phase, 'await')
    assert.equal(s.reauth, true)
    assert.equal(s.errorKey, '')
    // 第二轮用服务端换过 client_id 的 pending 与新的授权页。
    assert.deepEqual(s.pending, next2)
    assert.equal(s.authorizeUrl, 'https://auth.example/round2')
    // 上一条回调链接已被消费：清掉，避免把同一条失效链接再提交一次。
    assert.equal(s.callback, '')
    assert.equal(s.callbackProblem, '')
  })

  it('reauth_required 缺 authorize_url/pending 时沿用上一轮（绝不把这两项清空）', () => {
    const started = siwcStarted({ authorizeUrl: 'https://auth.example/round1', pending })
    const s = siwcCompleted({ ...started, callback: 'x' }, { status: 'reauth_required' })
    assert.equal(s.phase, 'await')
    assert.equal(s.reauth, true)
    assert.equal(s.authorizeUrl, 'https://auth.example/round1')
    assert.deepEqual(s.pending, pending)
    assert.equal(s.errorKey, '')
  })

  it('denied ⇒ denied 终态（正常结果，不是错误）', () => {
    const started = siwcStarted({ authorizeUrl: 'https://auth.example/x', pending })
    const s = siwcCompleted(started, { status: 'denied' })
    assert.equal(s.phase, 'denied')
    assert.equal(s.errorKey, '')
    assert.equal(s.reauth, false)
  })

  it('契约外 status ⇒ error + 通用文案（不猜语义）', () => {
    const started = siwcStarted({ authorizeUrl: 'https://auth.example/x', pending })
    const s = siwcCompleted(started, { status: 'weird' })
    assert.equal(s.phase, 'error')
    assert.equal(s.errorKey, 'accounts.siwc.errorGeneric')
  })

  it('发起阶段的 400 提示检查登录设置，不要求修正尚未收到的回调链接', () => {
    const s = siwcFailed({ ...initialSiwcState(), phase: 'starting' }, 400)
    assert.deepEqual(s, { ...initialSiwcState(), phase: 'error', errorKey: 'accounts.siwc.errorStart' })
    for (const locale of [zh, en]) {
      const text = locale.match(/"errorStart": "([^"]+)"/)?.[1]
      assert.ok(text)
      assert.doesNotMatch(text, /callback|回调/i)
    }
  })

  it('有 pending 的失败回到 await（400 时服务端未消费授权码，改对链接可重试）', () => {
    const started = siwcStarted({ authorizeUrl: 'https://auth.example/x', pending })
    const s = siwcFailed({ ...started, callback: 'http://127.0.0.1:1455/auth/callback?bad=1' }, 400)
    assert.equal(s.phase, 'await')
    assert.equal(s.errorKey, 'accounts.siwc.errorInvalidCallback')
    // pending 保留，text 不清（用户改一行即可重试）。
    assert.deepEqual(s.pending, pending)
    assert.equal(s.callback, 'http://127.0.0.1:1455/auth/callback?bad=1')
    // The same 400 also covers a login setting that became invalid before exchange.
    for (const locale of [zh, en]) {
      const text = locale.match(/"errorInvalidCallback": "([^"]+)"/)?.[1]
      assert.ok(text)
      assert.match(text, /callback|回调/i)
      assert.match(text, /owner|归属/i)
      assert.match(text, /cancel|取消/i)
      assert.match(text, /start over|restart|重新/i)
    }
  })

  for (const [status, errorKey] of [[409, 'accounts.login.errorConflict'], [500, 'accounts.login.errorSaveUnconfirmed']] as const) {
    it(`完成阶段 ${status} 结束本轮并清掉授权，包括再授权轮`, () => {
      const started = siwcStarted({ authorizeUrl: 'https://auth.example/round1', pending })
      const reauth = siwcCompleted(started, { status: 'reauth_required', authorize_url: 'https://auth.example/round2' })
      for (const round of [started, reauth]) {
        const failed = siwcFailed({ ...round, phase: 'completing', callback: 'http://127.0.0.1:1455/auth/callback?x=1' }, status)
        assert.deepEqual(failed, { ...initialSiwcState(), phase: 'error', errorKey })
      }
    })
  }

  it('发起 500 仍是通用错误，完成 502/503 保留回调和待授权状态', () => {
    const start = siwcFailed({ ...initialSiwcState(), phase: 'starting' }, 500)
    assert.deepEqual(start, { ...initialSiwcState(), phase: 'error', errorKey: 'accounts.siwc.errorGeneric' })
    const ready = { ...siwcStarted({ authorizeUrl: 'https://auth.example/x', pending }), callback: 'http://localhost/x' }
    for (const [status, errorKey] of [[502, 'accounts.siwc.errorUpstream'], [503, 'accounts.siwc.errorUnavailable']] as const) {
      assert.deepEqual(siwcFailed({ ...ready, phase: 'completing' }, status), { ...ready, errorKey })
    }
  })

  it('没有 pending 的失败（发起阶段就挂）⇒ error 终态', () => {
    const s = siwcFailed(initialSiwcState(), 502)
    assert.equal(s.phase, 'error')
    assert.equal(s.errorKey, 'accounts.siwc.errorUpstream')
  })

  it('失败迁移从不写入服务端响应体：状态里只有 i18n key', () => {
    const started = siwcStarted({ authorizeUrl: 'https://auth.example/x', pending })
    const failed: SIWCLoginState = siwcFailed(started, 502)
    assert.equal(
      Object.values(failed).some(v => typeof v === 'string' && /invalid_grant|error_description|HTTP 5/.test(v)),
      false,
    )
  })
})

describe('登录弹窗的 SIWC 接线（源码形状）', () => {
  it('SIWC 走独立分支，两个调用各一处且都在本文件（认证面由 useScopedApi 决定）', () => {
    assert.equal(dialog.match(/api\.startCodexSIWCLogin\(/g)?.length, 1)
    assert.equal(dialog.match(/api\.completeCodexSIWCLogin\(/g)?.length, 1)
    assert.match(dialog, /const api = useScopedApi\(\)/)
    // 设备码的两个调用保持原样（SIWC 不得挤进设备码分支）。
    assert.equal(dialog.match(/api\.(?:start|complete)CodexDeviceLogin\(/g)?.length, 2)
    assert.match(dialog, /isSIWCCredentialType\(tp\.CredentialType\)/)
    assert.match(dialog, /mode: 'siwc'/)
  })

  it('pending 原样回传、回调链接整条上报（服务端不存登录会话）', () => {
    assert.match(dialog, /pending: siwc\.pending/)
    assert.match(dialog, /callback_url: check\.url/)
    assert.match(dialog, /const check = checkSIWCCallbackUrl\(siwc\.callback\)/)
    // 粗校验不过就早退，不发请求。
    assert.match(dialog, /if \(!check\.ok\) \{\n\s*setSiwc\(s => \(\{ \.\.\.s, callbackProblem: check\.problem \}\)\)\n\s*return\n\s*\}/)
  })

  it('pending 只在组件 state：没有浏览器持久化、没有轮询定时器', () => {
    assert.doesNotMatch(dialog, /\b(?:localStorage|sessionStorage|indexedDB|setInterval)\b/)
    assert.match(dialog, /const \[siwc, setSiwc\] = useState<SIWCLoginState>\(initialSiwcState\)/)
    assert.match(dialog, /setSiwc\(initialSiwcState\(\)\)/)
  })

  it('授权页用 noopener 新窗口打开，且失败/换码被拒的再授权走同一个入口', () => {
    assert.match(dialog, /const openAuthorize = \(url: string\) => \{\n\s*window\.open\(url, '_blank', 'noopener'\)/)
    assert.match(dialog, /openAuthorize\(res\.authorize_url\)/)
    assert.match(dialog, /if \(next\.phase === 'await' && next\.reauth\) openAuthorize\(next\.authorizeUrl\)/)
  })

  it('换码结果只在 siwcCompleted 处迁移状态（reauth 不清表单的唯一实现）', () => {
    assert.equal(dialog.match(/siwcCompleted\(/g)?.length, 2)
    // reauth 分支不得重置整轮状态。
    assert.doesNotMatch(dialog, /reauth[\s\S]{0,120}?initialSiwcState\(\)/)
    assert.match(dialog, /setSiwc\(next\)/)
  })

  it('失败面只经 siwcFailed 映射状态码，绝不回显服务端响应体', () => {
    assert.equal(dialog.match(/siwcFailed\(/g)?.length, 3)
    const failure = dialog.split('const completeSiwc = async')[1].split('} finally')[0].split('catch (e)')[1]
    assert.match(failure, /if \(gen !== genRef\.current\) return\s+setSiwc\(prev => siwcFailed\(prev, e instanceof ApiError \? e\.status : undefined\)\)/)
    assert.doesNotMatch(failure, /onDone\(|openAuthorize\(|message/)
    assert.doesNotMatch(dialog, /errorKey: [^\n]*message/)
    assert.doesNotMatch(dialog, /errorKey: [^\n]*\(e as Error\)/)
    // 400/502 的区分由 lib 负责，弹窗只读 key（值域是字面量并集，服务端文本进不来）。
    assert.match(dialog, /const siwcErrorText = siwc\.errorKey !== '' \? t\(siwc\.errorKey\) : ''/)
    assert.match(dialog, /siwcErrorText \|\| t\('accounts\.siwc\.errorGeneric'\)/)
  })

  it('两段式语义：SIWC 分支不显示设备码（一次性码/我已完成授权）控件', () => {
    // 设备码区块与页脚都在 !siwcMode 支内。
    assert.equal(dialog.match(/\{!siwcMode && phase === 'code' && challenge && \(/g)?.length, 1)
    assert.match(dialog, /\{siwcMode \? \(\n\s*<>/)
    assert.match(dialog, /onClick=\{startSiwc\}/)
    assert.match(dialog, /onClick=\{completeSiwc\}/)
  })
})

describe('账号页的 SIWC 边界（源码形状）', () => {
  it('isCodexCt 含 siwc（端点/凭据形态），isCodexExtCt 只含 oauth/pat（ext 写面）', () => {
    assert.match(accounts, /import \{[^}]*isCodexExtCt[^}]*\} from '@\/lib\/account-choices'/)
    assert.match(source('./account-choices.ts'), /const isCodexExtCt = \(ct\?: string \| null\) => ct === 'codex-oauth' \|\| ct === 'codex-pat'/)
    assert.match(accounts, /function isCodexCt\(ct\?: string \| null\) \{ return isCodexExtCt\(ct\) \|\| isSIWCCredentialType\(ct\) \}/)
    // 链式 ext 写只对 oauth/pat 生效：siwc 账号保存不得 PUT account_ext。
    assert.match(accounts, /if \(!\(id && isCodexExtCt\(ct\)\)\) return/)
    assert.doesNotMatch(accounts, /if \(!\(id && isCodexCt\(ct\)\)\) return/)
  })

  it('创建面不提供 siwc 模板（提交门 + 按钮 disabled 两处都拦）', () => {
    assert.match(accounts, /if \(!editing && \(isBpsCt\(ct\) \|\| isSIWCCredentialType\(ct\)\)\) return/)
    assert.match(accounts, /\(!editing && isSIWCCredentialType\(effectiveSelCt\)\) \|\|/)
    // 可创建模板数的第二个 filter（BPS 那行是既有形状哨兵，不能合并改写）。
    assert.match(accounts, /templates\.filter\(tp => !isBpsCt\(tp\.CredentialType\)\)\.filter\(tp => !isSIWCCredentialType\(tp\.CredentialType\)\)\.length/)
    // 编辑 siwc 账号时模板下拉只剩 siwc 模板（对称边界）。
    assert.match(accounts, /\.filter\(tp => isSIWCCredentialType\(tp\.CredentialType\) === isSIWCCredentialType\(editingCt\)\)/)
    // 批量换模板同理：别的账号不得被批量换到 siwc 模板（BPS 那行是既有形状哨兵）。
    assert.match(accounts, /templates\.filter\(tp => isBpsCt\(tp\.CredentialType\) === batchAllBps\)\n\s*\.filter\(tp => isSIWCCredentialType\(tp\.CredentialType\) === batchAllSiwc\)/)
  })

  it('siwc 账号的凭据区只读：徽标 + 提示，没有可编辑的凭据输入', () => {
    assert.match(accounts, /\) : isSIWCCredentialType\(effectiveSelCt\) \? \(\n\s*<div className="space-y-1\.5">/)
    assert.match(accounts, /<Badge variant="outline" className="font-mono">SIWC<\/Badge>/)
    assert.match(accounts, /editing \? t\('accounts\.siwcCredentialsHint'\) : t\('accounts\.siwcCreateHint'\)/)
  })

  it('登录入口认 siwc 模板（否则 SIWC 账号无处创建）', () => {
    assert.match(accounts, /deviceLoginProvider\(tp\.CredentialType\) !== null \|\| isSIWCCredentialType\(tp\.CredentialType\)/)
  })
})

describe('模板页的 SIWC 边界（源码形状）', () => {
  it('CREDENTIAL_TYPES 含 siwc，格式白名单 = responses + responses-ws', () => {
    assert.match(templates, /const CREDENTIAL_TYPES: TemplateCredentialType\[\] = \['api_key', 'responses-special', 'codex-oauth', 'codex-pat', 'bps', 'siwc', 'custom'\]/)
    assert.match(templates, /const SIWC_FORMATS: TemplateFormat\[\] = \['openai-responses', 'openai-responses-ws'\]/)
    assert.match(templates, /isSIWCCredential\(form\.credential_type\) \? SIWC_FORMATS/)
  })

  it('固定端点：初值/提交/隐藏提示三处都按 Responses 原生 provider 谓词判定（后端拒绝非空 BaseURL）', () => {
    assert.equal(templates.match(/isResponsesNativeCredentialType\(ct\) \? '' : /g)?.length, 2)
    assert.match(templates, /isSIWCCredential\(form\.credential_type\)\s*\n\s*\? t\('templates\.baseUrlSIWCHidden'\)/)
    assert.match(templates, /isSIWCCredential\(v\)/)
    assert.match(templates, /base_url: isResponsesNativeCredentialType\(v\) \? '' : f\.base_url/)
  })
})

describe('API 客户端（两条相对路径，两个认证面共用）', () => {
  it('start / complete 各一处，路径与生成物一致', () => {
    assert.equal(client.match(/startCodexSIWCLogin = /g)?.length, 1)
    assert.equal(client.match(/completeCodexSIWCLogin = /g)?.length, 1)
    assert.match(client, /request<components\['schemas'\]\['SIWCLoginResult'\]>\('\/accounts\/codex-siwc-login', \{ method: 'POST'/)
    assert.match(client, /request<components\['schemas'\]\['SIWCLoginResult'\]>\('\/accounts\/codex-siwc-login\/complete', \{ method: 'POST'/)
    assert.match(client, /components\['schemas'\]\['SIWCLoginStart'\]/)
    assert.match(client, /components\['schemas'\]\['SIWCLoginCompleteBody'\]/)
  })
})

describe('动态 i18n key 的双语文案（extract 看不到，必须齐备）', () => {
  const dynamicKeys = [
    'errorStart',
    'errorInvalidCallback',
    'errorUpstream',
    'errorUnavailable',
    'errorGeneric',
    'callbackEmpty',
    'callbackScheme',
  ]

  it('accounts.siwc.* 的固定/动态键在中英两份文案里都有非空字符串', () => {
    for (const key of dynamicKeys) {
      for (const [name, locale] of [['zh', zh], ['en', en]] as const) {
        const m = locale.match(new RegExp(`"${key}": "([^"]*)"`))
        assert.ok(m, `${name}.ts 缺少 accounts.siwc.${key}`)
        assert.notEqual(m[1].trim(), '', `${name}.ts 的 accounts.siwc.${key} 不能为空`)
      }
    }
  })

  it('文案不提「token / code / password / TOTP」这类凭据提示（两段式不允许用户手抄凭据）', () => {
    const siwcBlock = (locale: string) => {
      const start = locale.indexOf('"siwc": {')
      assert.ok(start > 0, '找不到 accounts.siwc 文案块')
      const end = locale.indexOf('\n    },', start)
      assert.ok(end > start)
      return locale.slice(start, end)
    }
    for (const [name, locale] of [['zh', zh], ['en', en]] as const) {
      assert.doesNotMatch(siwcBlock(locale), /\btoken\b|\bcode\b|\bpassword\b|\bTOTP\b/i, `${name} 的 siwc 文案出现了凭据提示词`)
    }
  })
})
