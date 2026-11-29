// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 唯一的 provider 组件（Turnstile）。三条来自评审的硬约束：
//   1. `error-callback` **必填**——不给会抛 JS 异常中断页面（R-7）。
//   2. 切 action **必须** remove(oldWidgetId) → 重新 render：同一容器二次 render 不是受支持
//      的序列（brief §3-5）。
//   3. 没有 `retry` 参数、`response-field: false`、容器**不带** `cf-turnstile` class：
//      前端不得自动重试（X7：1:1 会退化成 N:1），隐式自动渲染会把 widget 画第二遍。
//
// 脚本地址是**本组件的常量**，不是服务端契约：服务端只说「用哪个 provider」，前端自己知道
// 去哪里取脚本（spec §2.2 删掉 ScriptURL 的同一条理由）。
import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { useTheme } from '@/components/theme-provider'
import type { CaptchaPurpose } from '@/lib/captcha-visibility'

export const TURNSTILE_SCRIPT = 'https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit'

// 官方脚本暴露的最小面（只声明本组件用到的 4 个方法）。
interface TurnstileOptions {
  sitekey: string
  action?: string
  theme?: 'auto' | 'light' | 'dark'
  language?: string
  size?: 'normal' | 'flexible' | 'compact'
  appearance?: 'always' | 'execute' | 'interaction-only'
  execution?: 'render' | 'execute'
  'response-field'?: boolean
  callback?: (token: string) => void
  'error-callback'?: (code: string) => void
  'expired-callback'?: () => void
  'timeout-callback'?: () => void
}

interface TurnstileApi {
  render: (container: HTMLElement, options: TurnstileOptions) => string | undefined
  remove: (widgetId: string) => void
  reset: (widgetId: string) => void
  ready: (callback: () => void) => void
}

declare global {
  interface Window {
    turnstile?: TurnstileApi
  }
}

// 模块级单例：整页只注入一次 <script>，并发挂载共用同一个 promise。加载失败把 promise
// 清空——下次挂载重试（CDN 抖动不该把整个会话钉死）。
let scriptPromise: Promise<void> | null = null

function loadTurnstileScript(): Promise<void> {
  if (window.turnstile) return Promise.resolve()
  if (scriptPromise) return scriptPromise
  scriptPromise = new Promise<void>((resolve, reject) => {
    const script = document.createElement('script')
    script.src = TURNSTILE_SCRIPT
    script.async = true
    script.defer = true
    script.addEventListener('load', () => resolve(), { once: true })
    script.addEventListener('error', () => {
      scriptPromise = null
      script.remove()
      reject(new Error('turnstile script load failed'))
    }, { once: true })
    document.head.appendChild(script)
  })
  return scriptPromise
}

// 6 位错误码只按家族截断（Math.floor(code/1000)）；家族之间**也不**细分句子——逐码/逐家族
// 文案都没有可靠依据，对用户只有一句可操作的话（captcha.failed）。家族值只留在
// data-turnstile-error 上供技术支持定位，不进文案。
const errorFamily = (code: string): number => {
  const n = Number(code)
  return Number.isFinite(n) ? Math.floor(n / 1000) : 0
}

export interface TurnstileWidgetProps {
  sitekey: string
  purpose: CaptchaPurpose
  /** 递增即 reset() + 清 token：页面在 token 被消费后推它，让 widget 重新挑战。 */
  resetKey?: number
  /**
   * token 与**产出它的 action** 一起回传（空串 = 已失效/出错）。调用方不得用自己当前的
   * state 给 token 贴 action：切 action 的那一帧里旧 widget 仍可能回调，错贴的 token 会在
   * 服务端 action 校验上 400（R-9）。
   */
  onToken: (token: string, purpose: CaptchaPurpose) => void
  className?: string
}

export function TurnstileWidget({ sitekey, purpose, resetKey = 0, onToken, className }: TurnstileWidgetProps) {
  const { t, i18n } = useTranslation()
  const { theme } = useTheme()
  const containerRef = useRef<HTMLDivElement | null>(null)
  const widgetIdRef = useRef<string | null>(null)
  // turnstile 会长期保存 render 时的回调闭包；组件重渲染后仍必须调到**最新**的 onToken。
  const onTokenRef = useRef(onToken)
  onTokenRef.current = onToken
  // null = 无错误；'script' = 脚本加载失败；数字 = 错误码家族。
  const [error, setError] = useState<'script' | number | null>(null)
  const lang = i18n.resolvedLanguage?.startsWith('zh') ? 'zh-cn' : 'en'
  const widgetTheme: 'auto' | 'light' | 'dark' = theme === 'dark' ? 'dark' : theme === 'light' ? 'light' : 'auto'

  // 一个 widget 对应一个 (sitekey, action, 语言, 主题)。其中任何一项变化都必须
  // **先 remove 再 render**（同容器二次 render 不受支持）。
  useEffect(() => {
    const container = containerRef.current
    if (!container) return
    let disposed = false
    setError(null)
    void loadTurnstileScript()
      .then(() => {
        if (disposed) return
        const ts = window.turnstile
        if (!ts) return
        ts.ready(() => {
          if (disposed) return
          if (widgetIdRef.current) {
            ts.remove(widgetIdRef.current)
            widgetIdRef.current = null
          }
          widgetIdRef.current = ts.render(container, {
            sitekey,
            action: purpose,
            theme: widgetTheme,
            language: lang,
            size: 'flexible',
            appearance: 'interaction-only',
            execution: 'render',
            'response-field': false,
            callback: token => onTokenRef.current(token, purpose),
            // 过期/超时 = 该次挑战作废：清空 token，门在 submit() 里会拦住提交。
            'expired-callback': () => onTokenRef.current('', purpose),
            'timeout-callback': () => onTokenRef.current('', purpose),
            // R-7：**必填**。
            'error-callback': code => {
              setError(errorFamily(code))
              onTokenRef.current('', purpose)
            },
          }) ?? null
        })
      })
      .catch(() => {
        // 脚本不可达，或 render 本身抛错：不阻塞表单（服务端仍是唯一权威），只说一句
        // 「暂不可用」；token 不会到，submit() 的门会拦住提交。
        if (!disposed) setError('script')
      })
    return () => {
      disposed = true
      if (widgetIdRef.current && window.turnstile) {
        window.turnstile.remove(widgetIdRef.current)
        widgetIdRef.current = null
      }
    }
  }, [sitekey, purpose, widgetTheme, lang])

  // resetKey 变 ⇒ reset() + 清 token（token 是一次性的：用过必须重新挑战）。
  // purpose 变化会先跑上面的 remove→render，本 effect 靠 lastResetKeyRef 早退，不会去
  // reset 一个已被移除的 widget。
  const lastResetKeyRef = useRef(resetKey)
  useEffect(() => {
    if (lastResetKeyRef.current === resetKey) return
    lastResetKeyRef.current = resetKey
    onTokenRef.current('', purpose)
    if (widgetIdRef.current && window.turnstile) window.turnstile.reset(widgetIdRef.current)
  }, [resetKey, purpose])

  return (
    <div className={className}>
      {/* 容器**不带** `cf-turnstile` class：隐式自动渲染会把 widget 再画一次。 */}
      <div ref={containerRef} className="min-h-[65px] w-full" />
      {error !== null && (
        <p className="text-xs text-destructive" data-turnstile-error={String(error)}>
          {t('captcha.failed')}
        </p>
      )}
    </div>
  )
}
