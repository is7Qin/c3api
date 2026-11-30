// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 状态码 → 文案 key 的**唯一**翻译点。三个未登录页只调这里，不各自写
// `e.status === 400 ? ...`（散落判断 = 新增一个状态码要改三处，且必然有一处漏）。
//
// 为什么 400/503 还要比对文案：`httpface.WriteServiceErr` 里 400 有**两个来源**——
//   - serviceerr.ErrInvalidInput（邮箱格式、密码长度、配置校验……，AC-8 也是 400）
//   - serviceerr.ErrCaptchaRejected（唯一文案 service: captcha verification failed）
// 只按状态码判会把「密码太短」显示成「人机验证未通过」。两个哨兵文案是服务端对客户端
// 的稳定契约（AC-2 / AC-6 逐字断言它们），故以文案为准。503 同理：serviceerr.ErrUnavailable
// 也是 503，但它不是 captcha，不该显示「人机验证暂不可用」。
import type { PlainKey } from '@/lib/i18n'

// 服务端 captcha 哨兵的逐字文案（internal/service/errors/errors.go）。
export const CAPTCHA_REJECTED_ERROR = 'service: captcha verification failed'
export const CAPTCHA_UNAVAILABLE_ERROR = 'service: captcha unavailable'

// 400 ⇒ failed（token 缺失/无效/重放）
// 429 ⇒ busy（邮箱验证码发送限频；captcha 开启时它仍可能先命中）
// 503 ⇒ unavailable（provider 未装配/凭据空/Cloudflare 不可达）
// null ⇒ 与 captcha 无关：调用方沿用服务端原文或自己的兜底文案。
export function captchaStatusKey(status: number | undefined, message: string | undefined): PlainKey | null {
  switch (status) {
    case 400:
      return message === CAPTCHA_REJECTED_ERROR ? 'captcha.failed' : null
    case 429:
      return 'captcha.busy'
    case 503:
      return message === CAPTCHA_UNAVAILABLE_ERROR ? 'captcha.unavailable' : null
    default:
      return null
  }
}
