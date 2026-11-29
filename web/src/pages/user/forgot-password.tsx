// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.
import { useState } from 'react'
import { Link } from 'react-router-dom'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { useTranslation } from 'react-i18next'
import { Captcha } from '@/components/captcha'
import { ApiError, userApi } from '@/lib/api/client'
import { captchaGate, type CaptchaPurpose } from '@/lib/captcha-visibility'
import { captchaStatusKey } from '@/lib/http-captcha-status'
import { useCaptchaConfig } from '@/lib/use-captcha-config'

export default function ForgotPassword() {
  const { t } = useTranslation()
  const [step, setStep] = useState<'email' | 'reset'>('email')
  const [email, setEmail] = useState('')
  const [code, setCode] = useState('')
  const [newPassword, setNewPassword] = useState('')
  const [msg, setMsg] = useState('')
  const [err, setErr] = useState('')
  const [loading, setLoading] = useState(false)
  const [token, setToken] = useState('')
  const [resetKey, setResetKey] = useState(0)
  // widget 自身故障（脚本被拦/配置错误）：绝不提交——否则服务端只会回 400，在真正的
  // 故障上再盖一层「人机验证未通过」的误导文案。
  const [widgetFailed, setWidgetFailed] = useState(false)
  // 两个 step = 两个面（forgot_password / reset_password）：widget 的 action 随 step 切
  // （组件内部 remove(oldWidgetId) → 重新 render，同容器二次 render 不受支持）。
  const purpose: CaptchaPurpose = step === 'email' ? 'forgot_password' : 'reset_password'
  const { challenge, failed: configFailed, retry: retryCaptcha } = useCaptchaConfig()
  const gate = captchaGate(challenge, configFailed, purpose)
  const captcha = gate === 'on' ? challenge : undefined
  // token 一次性（服务端 Redis 单命令消费）：每次请求之后都重新挑战，切 step 时也清。
  const resetCaptcha = () => { setToken(''); setResetKey(k => k + 1) }
  // 状态码 → 文案的唯一翻译点在 lib/http-captcha-status；其余沿用服务端 error 原文。
  const errText = (e: unknown) => {
    const key = e instanceof ApiError ? captchaStatusKey(e.status, e.message) : null
    // 收到 captcha 失败、但本地判定该面没有 widget ⇒ 配置已过期（管理员中途开了这一面）。
    // 取一次新配置让 widget 出现；否则用户会困在「页面上没有控件、每次提交都 400、
    // 文案却让他重试」的死胡同里。
    if (key && gate !== 'on') void retryCaptcha()
    return key ? t(key) : e instanceof ApiError ? e.message : String(e)
  }
  const captchaBlock = (
    <>
      {captcha && (
        <Captcha
          provider={captcha.provider}
          sitekey={captcha.sitekey}
          purpose={purpose}
          resetKey={resetKey}
          // 只收本 action 的 token：切 step 的那一帧旧 widget 仍可能回调。
          onToken={(value, from) => { if (from === purpose) setToken(value) }}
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
    </>
  )
  const requestCode = async () => {
    if (!email.trim()) { setErr(t('user.forgot.emailRequired')); return }
    // 门在 action 函数**里面**（不能只靠 disabled 按钮：Enter 直提会绕过它）。
    if (gate === 'on' && widgetFailed) { setErr(t('captcha.widgetBlocked')); return }
    if (gate === 'on' && !token) { setErr(t('captcha.pending')); return }
    setLoading(true); setErr(''); setMsg('')
    try {
      await userApi.forgotPassword({ email: email.trim(), ...(gate === 'on' ? { captcha_token: token } : {}) })
      resetCaptcha()
      setStep('reset'); setMsg(t('user.forgot.codeSent'))
    } catch (e) { resetCaptcha(); setErr(errText(e)) } finally { setLoading(false) }
  }
  const reset = async () => {
    if (!code.trim() || !newPassword) { setErr(t('user.forgot.required')); return }
    if (gate === 'on' && widgetFailed) { setErr(t('captcha.widgetBlocked')); return }
    if (gate === 'on' && !token) { setErr(t('captcha.pending')); return }
    setLoading(true); setErr('')
    try {
      await userApi.resetPassword({
        email: email.trim(),
        code: code.trim(),
        new_password: newPassword,
        ...(gate === 'on' ? { captcha_token: token } : {}),
      })
      resetCaptcha()
      setMsg(t('user.forgot.resetSuccess'))
    } catch (e) { resetCaptcha(); setErr(errText(e)) } finally { setLoading(false) }
  }
  return (
    <div className="flex min-h-screen items-center justify-center bg-gradient-to-br from-muted via-background to-background">
      <Card className="w-96"><CardHeader><CardTitle>{t('user.forgot.title')}</CardTitle></CardHeader>
        <CardContent className="space-y-3">
          {step==='email' ? <>
            <Input placeholder={t('user.auth.email')} value={email} onChange={e=>setEmail(e.target.value)} />
            {captchaBlock}
            {err && <p className="text-sm text-destructive">{err}</p>}
            {msg && <p className="text-sm text-green-600">{msg}</p>}
            <Button className="w-full" disabled={loading} onClick={requestCode}>{t('user.forgot.sendCode')}</Button>
          </> : <>
            <Input placeholder={t('user.forgot.codePlaceholder')} value={code} onChange={e=>setCode(e.target.value)} />
            <Input type="password" placeholder={t('user.forgot.newPassword')} value={newPassword} onChange={e=>setNewPassword(e.target.value)} />
            {captchaBlock}
            {err && <p className="text-sm text-destructive">{err}</p>}
            {msg && <p className="text-sm text-green-600">{msg}</p>}
            <Button className="w-full" disabled={loading} onClick={reset}>{t('user.forgot.resetButton')}</Button>
            <Button variant="outline" className="w-full" onClick={()=>{ resetCaptcha(); setStep('email') }}>{t('common.back')}</Button>
          </>}
          <Link to="/user/login" className="block text-center text-sm text-muted-foreground hover:text-foreground">{t('user.auth.loginLink')}</Link>
        </CardContent>
      </Card>
    </div>
  )
}
