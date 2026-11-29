// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 按 provider 分发（页面只认 <Captcha/>，不认具体 provider）：服务端公开配置只回
// `provider` 名字，前端按名字选组件与脚本地址。新增 provider = 加一个组件 + 这里加一行。
// 没有 `/captcha/providers`、没有 ConfigSchema（X4：表单只有 2 个字段）。
import { useTranslation } from 'react-i18next'
import type { CaptchaPurpose } from '@/lib/captcha-visibility'
import { TurnstileWidget } from './turnstile'

// 设置页 provider 下拉的候选：硬编码当前已实现的 provider（X4）。
export const CAPTCHA_PROVIDERS = ['turnstile'] as const

export interface CaptchaProps {
  provider: string
  sitekey: string
  purpose: CaptchaPurpose
  resetKey?: number
  /** token 与产出它的 action 一起回传（切 action 的那一帧可能收到旧 widget 的回调）。 */
  onToken: (token: string, purpose: CaptchaPurpose) => void
  /** 组件是否可用；`failed` ⇒ 页面不得提交（否则服务端只回 400，在故障上盖一层误导文案）。 */
  onStateChange?: (state: 'ready' | 'failed') => void
  className?: string
}

export function Captcha({ provider, ...rest }: CaptchaProps) {
  if (provider === 'turnstile') return <TurnstileWidget {...rest} />
  // 本构建还不认识这个 provider（服务端升级/前端回滚混跑）：**不能**渲染空——那会变成
  // 「永远等人机验证却没有任何控件」。给一句可操作的话，服务端仍是唯一权威。
  return <UnknownProviderNotice />
}

function UnknownProviderNotice() {
  const { t } = useTranslation()
  return <p className="text-xs text-destructive">{t('captcha.unavailable')}</p>
}
