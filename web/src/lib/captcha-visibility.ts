// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 人机验证的可见性判定（纯函数，`node --test` 覆盖）：页面与设置页共用同一份规则，
// 不各自写 if。服务端仍是唯一权威——这里只决定「渲染什么」，不决定「放行什么」。
import type { components } from '@/lib/api/schema.d.ts'

export type CaptchaChallenge = components['schemas']['CaptchaChallenge']

// 五个面 = 服务端 CaptchaPages 的五个键，顺序即页面与编辑器里的展示顺序。
export const CAPTCHA_PURPOSES = [
  'register',
  'register_code',
  'login',
  'forgot_password',
  'reset_password',
] as const
export type CaptchaPurpose = (typeof CAPTCHA_PURPOSES)[number]

// 四态、穷尽：
//   loading      —— 配置还没到（首次加载），不渲染 widget 也不报错；
//   off          —— 该面明确关闭，服务端不会要求 token；
//   on           —— 该面开启且 provider 可用，必须渲染 widget 并带 token 提交；
//   misconfigured——面开了但 provider/凭据不可用（或配置拉取失败）。**不是 off**：
//                   当成关闭会让用户提交必然固定 400，而页面上没有任何可操作控件；
//                   这一态必须给「重试」入口。
export type CaptchaGate = 'loading' | 'off' | 'on' | 'misconfigured'

export function captchaGate(
  c: CaptchaChallenge | undefined,
  failed: boolean,
  p: CaptchaPurpose,
): CaptchaGate {
  if (failed) return 'misconfigured'
  if (!c) return 'loading'
  if (c.pages[p] === false) return 'off'
  if (c.pages[p] && c.available) return 'on'
  // 面开了但 available=false（provider 未注册 / sitekey / secret 为空 / 二者相同）。
  return 'misconfigured'
}

// 设置页总开关的三态显示：两个按钮（全部开启 / 全部关闭）+ 状态文案。
// 不用单个 Switch：显示 AnyPage() 会「点一下关掉全部」，显示 AllPages() 又会在只开一面时
// 显示「关」（安全错觉）。
export function masterState(
  c: { pages: Record<CaptchaPurpose, boolean> } | undefined,
): 'all' | 'some' | 'none' {
  if (!c) return 'none'
  const on = CAPTCHA_PURPOSES.filter(p => c.pages[p] === true).length
  if (on === 0) return 'none'
  return on === CAPTCHA_PURPOSES.length ? 'all' : 'some'
}
