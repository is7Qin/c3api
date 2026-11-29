// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 唯一的 provider 组件（Turnstile）。硬约束：
//   1. `error-callback` **必填**——不给会抛 JS 异常中断页面（R-7）。
//   2. 切 action **必须** remove(oldWidgetId) → 重新 render：同一容器二次 render 不是受支持
//      的序列（brief §3-5）。
//   3. 没有 `retry` 参数、`response-field: false`、容器**不带** `cf-turnstile` class：
//      前端不得自动重试（X7：1:1 会退化成 N:1），隐式自动渲染会把 widget 画第二遍。
//   4. `appearance: 'always'`：官方对它的评价是「most implementations 的最佳选择，因为
//      它给出"安全校验已就位"的明确视觉反馈」。曾经用 `interaction-only`（"大多数访客
//      永远看不到 widget"），结果组件失败时页面上**只有一行红字、没有任何控件**，用户
//      根本不知道自己该操作什么。
//
// 错误分类（官方 error-codes 表的 Retry 列，
// developers.cloudflare.com/turnstile/troubleshooting/client-side-errors/error-codes）：
//   可重试：110600 挑战超时 / 110620 交互超时 / 200500 iframe 加载失败 / 300* / 600*
//   不可重试：110100 sitekey 无效 / 110110 sitekey 不存在 / 110200 域名未授权 /
//             200100 时钟或缓存 / 400020 / 400021 sitekey 区域不匹配 / 400070 已禁用
// 曾经这里对所有错误都显示 captcha.failed「验证未通过，请重试」——既把**我方组件故障**
// 说成用户验证失败，又让不可重试的配置错误永远困在"重试"里。错误码必须分类显示。
//
// 脚本地址是**本组件的常量**，不是服务端契约：服务端只说「用哪个 provider」，前端自己知道
// 去哪里取脚本（spec §2.2 删掉 ScriptURL 的同一条理由）。
import { useCallback, useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { useTheme } from '@/components/theme-provider'
import type { CaptchaPurpose } from '@/lib/captcha-visibility'

export const TURNSTILE_SCRIPT = 'https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit'

// 官方 Retry 列为 No 的错误码：重试无用，文案不得说"重试"。
const NON_RETRYABLE = new Set(['110100', '110110', '110200', '200100', '400020', '400021', '400070'])
const isRetryable = (code: string) => !NON_RETRYABLE.has(code)

type WidgetError =
  // api.js 根本没加载出来（网络被拦/广告拦截/代理/CSP）。不是"验证未通过"。
  | { kind: 'script' }
  // error-callback 给的错误码。
  | { kind: 'challenge'; code: string }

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
// 清空——下次挂载/点重试时重来（CDN 抖动不该把整个会话钉死）。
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
  /**
   * 组件自身是否可用。`failed` ⇒ 页面**不得提交**（官方 error-callback 示例的做法就是
   * 禁用提交按钮）：否则服务端只会回 400「人机验证未通过」，在真正的故障之上再盖一层
   * 误导文案。只在门为 'on'（即本组件已渲染）时才会出现这两种状态。
   */
  onStateChange?: (state: 'ready' | 'failed') => void
  className?: string
}

export function TurnstileWidget({
  sitekey,
  purpose,
  resetKey = 0,
  onToken,
  onStateChange,
  className,
}: TurnstileWidgetProps) {
  const { t, i18n } = useTranslation()
  const { theme } = useTheme()
  const containerRef = useRef<HTMLDivElement | null>(null)
  const widgetIdRef = useRef<string | null>(null)
  // turnstile 会长期保存 render 时的回调闭包；组件重渲染后仍必须调到**最新**的回调。
  const onTokenRef = useRef(onToken)
  onTokenRef.current = onToken
  const onStateChangeRef = useRef(onStateChange)
  onStateChangeRef.current = onStateChange
  const [error, setError] = useState<WidgetError | null>(null)
  // 递增即重跑渲染 effect（脚本加载失败后点「重试」走这条路）。
  const [attempt, setAttempt] = useState(0)
  const lang = i18n.resolvedLanguage?.startsWith('zh') ? 'zh-cn' : 'en'
  const widgetTheme: 'auto' | 'light' | 'dark' = theme === 'dark' ? 'dark' : theme === 'light' ? 'light' : 'auto'

  // 状态外抛：失败即让页面禁用提交。
  useEffect(() => {
    onStateChangeRef.current?.(error ? 'failed' : 'ready')
  }, [error])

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
        if (!ts) {
          setError({ kind: 'script' })
          return
        }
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
            appearance: 'always',
            execution: 'render',
            'response-field': false,
            callback: token => onTokenRef.current(token, purpose),
            // 过期/超时 = 该次挑战作废：清空 token，门在 submit() 里会拦住提交。
            'expired-callback': () => onTokenRef.current('', purpose),
            'timeout-callback': () => onTokenRef.current('', purpose),
            // R-7：**必填**。错误码分类后交给文案层（见文件头 NON_RETRYABLE）。
            'error-callback': code => {
              setError({ kind: 'challenge', code })
              onTokenRef.current('', purpose)
            },
          }) ?? null
        })
      })
      .catch(() => {
        // 脚本不可达，或 render 本身抛错：**不是**"验证未通过"，是组件没起来。
        if (!disposed) setError({ kind: 'script' })
      })
    return () => {
      disposed = true
      if (widgetIdRef.current && window.turnstile) {
        window.turnstile.remove(widgetIdRef.current)
        widgetIdRef.current = null
      }
    }
  }, [sitekey, purpose, widgetTheme, lang, attempt])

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

  // 用户点「重试」：脚本类错误重来一遍加载；挑战类错误用官方 reset()（110620 的官方
  // 处置就是 reset）。
  const retry = useCallback(() => {
    setError(null)
    onTokenRef.current('', purpose)
    if (window.turnstile && widgetIdRef.current) {
      window.turnstile.reset(widgetIdRef.current)
      return
    }
    scriptPromise = null
    setAttempt(a => a + 1)
  }, [purpose])

  const message =
    error?.kind === 'script'
      ? t('captcha.widgetScript')
      : error?.kind === 'challenge'
        ? isRetryable(error.code)
          ? t('captcha.widgetChallenge')
          : t('captcha.widgetConfig')
        : null

  return (
    <div className={className}>
      {/* 容器**不带** `cf-turnstile` class：隐式自动渲染会把 widget 再画一次。 */}
      <div ref={containerRef} className="min-h-[65px] w-full" />
      {message !== null && (
        <div className="space-y-1" data-turnstile-error={errorKind(error)}>
          <p className="text-xs text-destructive">{message}</p>
          <p className="flex items-center gap-2 text-xs text-muted-foreground">
            {/* 错误码原样给出：官方排障第一步就是看码（110200 = 域名未授权，去 Cloudflare
                后台加 Hostname；200500 = challenges.cloudflare.com 被拦）。 */}
            {error?.kind === 'challenge' && <span>error code: {error.code}</span>}
            <button type="button" className="underline underline-offset-2 hover:text-foreground" onClick={retry}>
              {t('captcha.retry')}
            </button>
          </p>
        </div>
      )}
    </div>
  )
}

// data-turnstile-error：脚本类统一记 'script'，挑战类记原始码（技术支持据此定位）。
function errorKind(error: WidgetError | null): string {
  if (!error) return ''
  return error.kind === 'script' ? 'script' : error.code
}
