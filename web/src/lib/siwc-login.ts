// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// SIWC（Sign in with ChatGPT）登录的**前端纯逻辑**（spec codex-siwc-login §4.2/§5.1）。
//
// 与设备码登录（lib/device-login.ts）是两种语义，刻意不合并：
// - 设备码：服务端发一次性码，用户在自己浏览器里敲码，前端再点一次让服务端轮询。
// - SIWC：两段式——先拿 `authorize_url` 开新窗口，用户在新窗口完成授权后浏览器会被
//   跳到 `http://127.0.0.1:1455/auth/callback?...`；**平台不监听 1455**（跳转失败是
//   预期行为），用户从地址栏整条复制回控制台，第二段用这条链接换码。
//
// 无服务端会话：待授权状态（`pending`，含 PKCE verifier）由浏览器持有并在 complete
// 时原样回传。**只存在于组件 state**——刷新/关窗即重新开始，不做任何浏览器持久化
// （本文件也就没有任何存储依赖：它是 node --test 直跑的零依赖纯逻辑）。
//
// 「粗校验 / 服务端唯一判定」的分工：这里只判「非空 + 以 http 开头」（用户手误立刻
// 反馈），回调 URL 的形状、state/iss 比对、换码全部由服务端判定（spec §5.1「回调
// URL 校验（服务端唯一实现）」）。前端复制一套 = 两份判据，必然分叉。

/** SIWC 凭据类型（模板级；后端 credential.TypeSIWC）。 */
export const SIWC_CREDENTIAL_TYPE = 'siwc'

/**
 * 当前凭据类型是否是 SIWC。
 *
 * 模板页的格式白名单/固定端点与账号页的只读凭据展示都以它为准——不要在页面里
 * 复制 `=== 'siwc'`（新增一个凭据类型时漏改一处不会被任何门禁发现）。
 */
export function isSIWCCredentialType(credentialType?: string | null): boolean {
  return credentialType === SIWC_CREDENTIAL_TYPE
}

// —— 回调链接的粗校验（形状判定在服务端，这里只挡明显的用户手误） ——

/** 粗校验失败原因：空输入 / 不是 http(s) 链接。 */
export type SIWCCallbackProblem = 'empty' | 'scheme'

export type SIWCCallbackCheck =
  | { ok: true; url: string }
  | { ok: false; problem: SIWCCallbackProblem }

/**
 * 回调链接的**前端粗校验**：trim 后非空、且以 `http://` / `https://` 开头。
 *
 * 其余一切都交给服务端（host 白名单 `127.0.0.1`/`localhost`/`::1`、path
 * `/auth/callback`、code/state 存在且 state 与 pending 相等、iss 比对）。前端**不得**
 * 复制这套判据：服务端口径变化时前端会静默允许非法值通过，而用户看到的是服务端 400。
 */
export function checkSIWCCallbackUrl(raw: string): SIWCCallbackCheck {
  const url = raw.trim()
  if (url === '') return { ok: false, problem: 'empty' }
  if (!/^https?:\/\//i.test(url)) return { ok: false, problem: 'scheme' }
  return { ok: true, url }
}

// —— complete 的状态分派（spec §5.1：状态走返回值，失败走 4xx/5xx 错误通道） ——

/** `status` 的分派结果：`unexpected` = 契约外的值（不猜，按失败处理）。 */
export type SIWCResultAction = 'authorized' | 'reauth' | 'denied' | 'unexpected'

export function siwcResultAction(status?: string | null): SIWCResultAction {
  if (status === 'authorized') return 'authorized'
  if (status === 'reauth_required') return 'reauth'
  if (status === 'denied') return 'denied'
  return 'unexpected'
}

type LoginSaveErrorKey = 'accounts.login.errorConflict' | 'accounts.login.errorSaveUnconfirmed'

/** 设备码与 SIWC 共用：保存冲突或结果未确认时，不能重交本次授权。发起阶段的 500 不涉及保存。 */
export function loginSaveErrorKey(status?: number | null, stage: 'start' | 'complete' = 'complete'): LoginSaveErrorKey | null {
  if (status === 409) return 'accounts.login.errorConflict'
  if (stage === 'complete' && status === 500) return 'accounts.login.errorSaveUnconfirmed'
  return null
}

/** 失败面只存固定的 i18n key，不接受服务端响应体文本。 */
export type SIWCErrorKey =
  | 'accounts.siwc.errorStart'
  | 'accounts.siwc.errorInvalidCallback'
  | LoginSaveErrorKey
  | 'accounts.siwc.errorUpstream'
  | 'accounts.siwc.errorUnavailable'
  | 'accounts.siwc.errorGeneric'

/**
 * 按登录阶段和 HTTP 状态码选择固定文案，服务端错误体可能带上游细节。
 * 发起阶段的 400 提示检查登录设置，已有 pending 时才提示修正回调链接。
 * 409 需要重新登录，502 可重试，503 表示本部署未启用 SIWC。
 */
export function siwcErrorKey(status?: number | null, stage: 'start' | 'complete' = 'complete'): SIWCErrorKey {
  if (status === 400) return stage === 'start' ? 'accounts.siwc.errorStart' : 'accounts.siwc.errorInvalidCallback'
  if (status === 502) return 'accounts.siwc.errorUpstream'
  if (status === 503) return 'accounts.siwc.errorUnavailable'
  return loginSaveErrorKey(status, stage) ?? 'accounts.siwc.errorGeneric'
}

// —— 一轮登录的组件状态（无持久化；`initialSiwcState` 是唯一的复位入口）——

/** 待授权状态（与生成物 `SIWCLoginPending` 结构一致，这里用结构化类型以免 lib 依赖 schema）。 */
export type SIWCPendingLike = {
  state: string
  nonce: string
  verifier: string
  device_id: string
  redirect_uri: string
  client_id: string
  agent_name: string
}

/** complete 响应里本模块消费的字段（与生成物 `SIWCLoginResult` 结构兼容）。 */
export type SIWCResultLike = {
  status?: string | null
  authorize_url?: string | null
  pending?: SIWCPendingLike | null
  account_name?: string | null
  email?: string | null
}

/**
 * 登录阶段：
 * - `idle` 未发起；`starting` 发起请求中；
 * - `await` 等待用户粘贴回调链接（`reauth=true` 表示这是「换码被拒后的再授权」轮）；
 * - `completing` 换码请求中；
 * - `done` / `denied` / `error` 终态；可重试的失败回到 `await` 并带 `errorKey`。
 */
export type SIWCPhase = 'idle' | 'starting' | 'await' | 'completing' | 'done' | 'denied' | 'error'

export type SIWCLoginState = {
  phase: SIWCPhase
  /** 授权页 URL（`reauth` 轮会被服务端换掉 client_id 的那一条覆盖）。 */
  authorizeUrl: string
  /** 待授权状态：**只活在这里**，complete 时原样回传。 */
  pending: SIWCPendingLike | null
  /** 用户粘贴的回调链接（文本框内容，原样持有）。 */
  callback: string
  /** 本轮是否是「换码被拒 → 再授权」的第二轮（UI 提示位，不是错误）。 */
  reauth: boolean
  /** 粗校验结论（'' = 未触发）。 */
  callbackProblem: '' | SIWCCallbackProblem
  /** 失败提示的 i18n key（'' = 无错误；**永不**存服务端响应体）。 */
  errorKey: '' | SIWCErrorKey
  /** authorized 的落库结果（只用于展示邮箱/账号名）。 */
  result: { name: string; email: string } | null
}

export function initialSiwcState(): SIWCLoginState {
  return {
    phase: 'idle',
    authorizeUrl: '',
    pending: null,
    callback: '',
    reauth: false,
    callbackProblem: '',
    errorKey: '',
    result: null,
  }
}

/** 发起成功 → 等待用户完成授权并粘贴回调链接。 */
export function siwcStarted(p: { authorizeUrl: string; pending: SIWCPendingLike }): SIWCLoginState {
  return { ...initialSiwcState(), phase: 'await', authorizeUrl: p.authorizeUrl, pending: p.pending }
}

/**
 * complete 结果 → 下一状态。
 *
 * - `authorized`：已落库，收尾（只留邮箱/账号名给提示位）；
 * - `reauth_required`：**不报错、不清表单**——沿用/替换 `pending` 与 `authorize_url`
 *   再走一轮（两轮是文档认可的常态，spec §5.1 F13）；
 * - `denied`：用户在授权页拒绝（正常结果，不是错误）；
 * - 契约外的 `status`：按通用失败处理，不猜语义。
 *
 * 换码被拒的那条回调链接**已经用掉**，所以只清 `callback`（否则「完成登录」会把同一
 * 条失效链接再提交一次）；`pending` / `authorizeUrl` / 模板 / 分组 / 代理一个都不清
 * ——这正是「不清表单」要保的东西。
 */
export function siwcCompleted(prev: SIWCLoginState, res: SIWCResultLike): SIWCLoginState {
  switch (siwcResultAction(res.status)) {
    case 'authorized':
      return {
        ...prev,
        phase: 'done',
        callback: '',
        callbackProblem: '',
        errorKey: '',
        result: { name: res.account_name ?? '', email: res.email ?? '' },
      }
    case 'reauth':
      return {
        ...prev,
        phase: 'await',
        // 服务端返回第二轮授权页（client_id 已换成签发的 oaiapp_…）；缺省则沿用上一轮，
        // 绝不把已有的这两项清空。
        authorizeUrl: res.authorize_url || prev.authorizeUrl,
        pending: res.pending ?? prev.pending,
        callback: '',
        callbackProblem: '',
        reauth: true,
        errorKey: '',
      }
    case 'denied':
      return { ...prev, phase: 'denied', callback: '', callbackProblem: '', reauth: false, errorKey: '' }
    default:
      return { ...prev, phase: 'error', errorKey: siwcErrorKey(undefined) }
  }
}

/**
 * 失败 → 下一状态（只记 i18n key，从不展示服务端响应体）。
 *
 * 保存冲突或结果未确认时清掉本轮授权。其余失败有 pending 就保留现场：400 可改链接，502 可走再授权。
 */
export function siwcFailed(prev: SIWCLoginState, status?: number | null): SIWCLoginState {
  const stage = prev.pending ? 'complete' : 'start'
  const state = loginSaveErrorKey(status, stage) ? initialSiwcState() : prev
  return {
    ...state,
    phase: state.pending ? 'await' : 'error',
    callbackProblem: '',
    errorKey: siwcErrorKey(status, stage),
  }
}
