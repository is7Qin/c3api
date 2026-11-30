// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { useState } from 'react'
import { Link, useNavigate } from 'react-router-dom'
import { motion } from 'framer-motion'
import { LogIn } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { ModeToggle } from '@/components/mode-toggle'
import { Captcha } from '@/components/captcha'
import { ApiError, userApi } from '@/lib/api/client'
import { userAuth } from '@/lib/auth'
import { captchaGate } from '@/lib/captcha-visibility'
import { captchaStatusKey } from '@/lib/http-captcha-status'
import { useCaptchaConfig } from '@/lib/use-captcha-config'
import { setLang, type AppLang } from '@/lib/i18n'
import { cn } from '@/lib/utils'

const LANGS: { code: AppLang; label: string }[] = [
  { code: 'zh-CN', label: '中' },
  { code: 'en', label: 'EN' },
]

// 唯一登录页（原管理端 /login 已并入）：POST /user/auth/login 成功后统一进 /user；
// 角色随 token 存入同一 userAuth 槽——platform_admin 凭侧边栏管理菜单进入 /app。
export default function UserLogin() {
  const { t, i18n } = useTranslation()
  const lang: AppLang = i18n.resolvedLanguage?.startsWith('zh') ? 'zh-CN' : 'en'
  const [email, setEmail] = useState('')
  const [password, setPassword] = useState('')
  const [err, setErr] = useState('')
  const [loading, setLoading] = useState(false)
  const [token, setToken] = useState('')
  const [resetKey, setResetKey] = useState(0)
  // widget 自身故障（脚本被拦/配置错误）：绝不提交——否则服务端只会回 400
  // 「人机验证未通过」，在真正的故障上再盖一层误导文案。
  const [widgetFailed, setWidgetFailed] = useState(false)
  const nav = useNavigate()
  // captcha 配置由公开端点提供（未登录可达）。gate 四态：loading / off / on / misconfigured。
  const { challenge, failed: configFailed, retry: retryCaptcha } = useCaptchaConfig()
  const gate = captchaGate(challenge, configFailed, 'login')
  const captcha = gate === 'on' ? challenge : undefined

  const submit = async () => {
    if (!email.trim() || !password) { setErr(t('user.auth.errorGeneric')); return }
    // 门必须在 submit() **里面**：password 输入框的 onKeyDown Enter 直提会绕过 disabled
    // 按钮（brief §3-3）。'off' 面（服务端不要求 token）不受影响。
    if (gate === 'on' && widgetFailed) { setErr(t('captcha.widgetBlocked')); return }
    if (gate === 'on' && !token) { setErr(t('captcha.pending')); return }
    setErr('')
    setLoading(true)
    try {
      const res = await userApi.login({
        email: email.trim(),
        password,
        ...(gate === 'on' ? { captcha_token: token } : {}),
      })
      userAuth.setToken(res.token)
      userAuth.setRole(res.user.Role ?? 'user')
      nav('/user')
    } catch (e) {
      // token 是一次性的：请求到过服务端就已被消费（captcha 通过后才校验密码）⇒ 重新挑战。
      if (gate === 'on') { setToken(''); setResetKey(k => k + 1) }
      // 状态码 → 文案的唯一翻译点在 lib/http-captcha-status；其余沿用服务端 error 原文。
      const key = e instanceof ApiError ? captchaStatusKey(e.status, e.message) : null
      // 收到 captcha 失败、但本地没有 widget ⇒ 配置已过期（管理员中途开了这一面）。
      // 取一次新配置让 widget 出现；否则用户会困在「没有控件、每次 400、文案让他重试」。
      if (key && gate !== 'on') void retryCaptcha()
      setErr(key ? t(key) : e instanceof ApiError ? e.message : t('user.auth.errorGeneric'))
    } finally {
      setLoading(false)
    }
  }

  return (
    <div className="flex min-h-screen items-center justify-center bg-gradient-to-br from-muted via-background to-background">
      <div className="absolute right-4 top-4 flex items-center gap-2">
        <ModeToggle />
        <div className="inline-flex items-center gap-1 rounded-md border bg-background p-0.5">
          {LANGS.map(({ code, label }) => (
            <Button
              key={code}
              size="sm"
              variant="ghost"
              className={cn('h-7 min-w-9 px-2', lang === code && 'bg-secondary text-secondary-foreground')}
              onClick={() => setLang(code)}
            >
              {label}
            </Button>
          ))}
        </div>
      </div>
      <motion.div initial={{ opacity: 0, y: 12 }} animate={{ opacity: 1, y: 0 }} transition={{ duration: 0.3 }}>
        <Card className="w-96">
          <CardHeader><CardTitle className="flex items-center gap-2"><LogIn className="h-5 w-5" /> {t('user.auth.title')}</CardTitle></CardHeader>
          <CardContent className="space-y-3">
            <p className="text-sm text-muted-foreground">{t('user.auth.subtitle')}</p>
            <Input type="email" placeholder={t('user.auth.email')} value={email} onChange={e => { setEmail(e.target.value); setErr('') }} />
            <Input type="password" placeholder={t('user.auth.password')} value={password} onChange={e => { setPassword(e.target.value); setErr('') }} onKeyDown={e => { if (e.key === 'Enter') submit() }} />
            {captcha && (
              <Captcha
          provider={captcha.provider}
          sitekey={captcha.sitekey}
          purpose="login"
          resetKey={resetKey}
          onToken={setToken}
          onStateChange={s => setWidgetFailed(s === 'failed')}
        />
            )}
            {gate === 'misconfigured' && (
              <p className="text-xs text-muted-foreground">
                {t('captcha.unavailable')}{' '}
                <button type="button" className="underline underline-offset-2 hover:text-foreground" onClick={() => retryCaptcha()}>
                  {t('captcha.retry')}
                </button>
              </p>
            )}
            {err && <p className="text-sm text-destructive">{err}</p>}
            <Button className="w-full" disabled={loading} onClick={submit}>{t('user.auth.loginButton')}</Button>
            <Link to="/user/forgot-password" className="block text-center text-sm text-muted-foreground transition-colors hover:text-foreground">{t('user.auth.forgotPasswordLink')}</Link>
            <Link to="/user/register" className="block text-center text-sm text-muted-foreground transition-colors hover:text-foreground">
              {t('user.auth.registerLink')}
            </Link>
          </CardContent>
        </Card>
      </motion.div>
    </div>
  )
}
