// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.
import { useEffect, useRef, useState } from 'react'
import { Link, useNavigate } from 'react-router-dom'
import { motion } from 'framer-motion'
import { UserPlus } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { ModeToggle } from '@/components/mode-toggle'
import { Captcha } from '@/components/captcha'
import { ApiError, userApi } from '@/lib/api/client'
import { userAuth } from '@/lib/auth'
import { captchaGate, type CaptchaPurpose } from '@/lib/captcha-visibility'
import { captchaStatusKey } from '@/lib/http-captcha-status'
import { useCaptchaConfig } from '@/lib/use-captcha-config'
import { setLang, type AppLang } from '@/lib/i18n'
import { cn } from '@/lib/utils'

const LANGS: { code: AppLang; label: string }[] = [{ code: 'zh-CN', label: '中' }, { code: 'en', label: 'EN' }]

export default function UserRegister() {
  const { t, i18n } = useTranslation()
  const lang: AppLang = i18n.resolvedLanguage?.startsWith('zh') ? 'zh-CN' : 'en'
  const [email, setEmail] = useState('')
  const [password, setPassword] = useState('')
  const [confirm, setConfirm] = useState('')
  const [code, setCode] = useState('')
  const [step, setStep] = useState<'form' | 'code'>('form')
  const [countdown, setCountdown] = useState(0)
  const [err, setErr] = useState('')
  const [loading, setLoading] = useState(false)
  const nav = useNavigate()
  useEffect(() => { if (countdown <= 0) return; const id = setTimeout(() => setCountdown(c => c - 1), 1000); return () => clearTimeout(id) }, [countdown])

  // —— 人机验证（两个面：register / register_code）——
  // 本站注册流程会打两种 action 的请求：POST /auth/register（action=register）与
  // POST /auth/register-code（action=register_code）。服务端校验 action 与 purpose 一一对应，
  // 所以 widget 必须切 action（组件内部 remove(oldWidgetId) → 重新 render），token 也必须
  // 与它所属的 action 绑定存放——混用必然 400。
  const { challenge, failed: configFailed, retry: retryCaptcha } = useCaptchaConfig()
  const [action, setAction] = useState<CaptchaPurpose>('register')
  const [solved, setSolved] = useState<{ purpose: CaptchaPurpose; token: string } | null>(null)
  const [resetKey, setResetKey] = useState(0)
  // widget 自身故障（脚本被拦/配置错误）：绝不提交——否则服务端只会回 400，在真正的
  // 故障上再盖一层「人机验证未通过」的误导文案。
  const [widgetFailed, setWidgetFailed] = useState(false)
  // 发码的"一次性延迟动作"：点了发码但缺 token ⇒ 解出后自动发这一封，标记一用即清。
  // 两条发码路径（注册转 code 步 / resend 按钮）共用它，故交互一致。
  const pendingSend = useRef(false)
  const gateOf = (p: CaptchaPurpose) => captchaGate(challenge, configFailed, p)
  const tokenFor = (p: CaptchaPurpose) => (solved && solved.purpose === p ? solved.token : '')
  // token 一次性（服务端 Redis 单命令消费）：每次请求之后都重新挑战。
  const resetCaptcha = () => { pendingSend.current = false; setSolved(null); setResetKey(k => k + 1) }
  // 需要 token 且当前没有 ⇒ 把 widget 切到该 action、清旧 token，返回 true 让调用方拦下提交。
  const needToken = (p: CaptchaPurpose) => {
    if (gateOf(p) !== 'on') return false
    if (tokenFor(p)) return false
    if (action !== p) { setAction(p); resetCaptcha() }
    return true
  }
  const errText = (e: unknown, p: CaptchaPurpose) => {
    // 状态码 → 文案的唯一翻译点在 lib/http-captcha-status；其余沿用服务端 error 原文。
    const key = e instanceof ApiError ? captchaStatusKey(e.status, e.message) : null
    // 收到 captcha 失败、但该面在本地没有 widget ⇒ 配置已过期（管理员中途开了这一面）。
    // 取一次新配置让 widget 出现；否则用户会困在「没有控件、每次 400、文案让他重试」。
    if (key && gateOf(p) !== 'on') void retryCaptcha()
    return key ? t(key) : e instanceof ApiError ? e.message : t('user.auth.errorGeneric')
  }
  // 发验证码（action=register_code）：成功即开始倒计时，并把 widget 切回 register ——
  // 下一个请求是「带 code 的注册」，需要另一个 action 的 token。
  const sendCode = async (captchaToken: string) => {
    try {
      await userApi.registerCode({ email: email.trim(), ...(captchaToken ? { captcha_token: captchaToken } : {}) })
      setCountdown(60); setErr('')
      setAction('register'); resetCaptcha()
    } catch (e) {
      resetCaptcha(); setErr(errText(e, 'register_code'))
    }
  }
  const onWidgetToken = (value: string, from: CaptchaPurpose) => {
    // token 的 action 由**产出它的 widget** 决定，不能贴当前 state：切 action 的那一帧旧
    // widget 仍可能回调，错贴会在服务端 action 校验上 400（R-9）。
    if (from !== action) return
    setSolved(value ? { purpose: from, token: value } : null)
    if (!value) return
    // 「register_code 首提」：注册被拒后必须换 action 才发得出验证码，所以首码不在 catch 里
    // 当场发，而是在**新挑战解出的这一刻**发一次。标记一用即清——这不是自动重试（X7）。
    if (from === 'register_code' && pendingSend.current) {
      pendingSend.current = false
      void sendCode(value)
    }
  }
  const doRegister = async (withCode: string | undefined) => {
    const captchaToken = gateOf('register') === 'on' ? tokenFor('register') : ''
    const res = await userApi.register({
      email: email.trim(),
      password,
      ...(withCode ? { code: withCode } : {}),
      ...(captchaToken ? { captcha_token: captchaToken } : {}),
    })
    userAuth.setToken(res.token)
    userAuth.setRole(res.user.Role ?? 'user')
    nav('/user')
  }
  const submit = async () => {
    if (!email.trim() || !password || !confirm) { setErr(t('user.register.required')); return }
    if (password !== confirm) { setErr(t('user.register.passwordMismatch')); return }
    if (step === 'code' && !code.trim()) { setErr(t('user.register.codeRequired')); return }
    // 门在 submit() **里面**（不能只靠 disabled 按钮：Enter 直提会绕过它）。
    if (gateOf('register') === 'on' && widgetFailed) { setErr(t('captcha.widgetBlocked')); return }
    if (needToken('register')) { setErr(t('captcha.pending')); return }
    setErr(''); setLoading(true)
    try {
      if (step === 'code') { await doRegister(code.trim()); return }
      await doRegister(undefined)
    } catch (e) {
      // token 一次性：这次请求到过服务端就已把它用掉 ⇒ 无条件重新挑战。
      resetCaptcha()
      if (e instanceof ApiError && e.message.includes('email verification required')) {
        // 服务端要求邮箱验证码：切到 code 步，widget 换 action 到 register_code。
        setStep('code')
        setAction('register_code')
        setCountdown(0)
        const codeGate = gateOf('register_code')
        if (codeGate === 'off') await sendCode('')          // 该面没开 ⇒ 当场发码（原行为）
        else pendingSend.current = codeGate === 'on'   // 开了 ⇒ 等新挑战解出再发（一次性延迟动作）
        setErr('')
      } else if (e instanceof ApiError && e.status === 403) setErr(t('user.register.signupDisabled'))
      else if (e instanceof ApiError && e.status === 409) setErr(t('user.register.emailExists'))
      else setErr(errText(e, 'register'))
    } finally { setLoading(false) }
  }
  const resend = async () => {
    if (countdown > 0) return
    // 发送验证码是 register_code 这个面：需要 token 时把 widget 切到它（旧 action 的 token 作废），
    // 并挂上一次性延迟动作 —— 解出后自动发这一封，用户不必再点第二次。
    if (gateOf('register_code') === 'on' && widgetFailed) { setErr(t('captcha.widgetBlocked')); return }
    if (needToken('register_code')) { pendingSend.current = true; setErr(t('captcha.pending')); return }
    setErr('')
    await sendCode(gateOf('register_code') === 'on' ? tokenFor('register_code') : '')
  }
  const widgetGate = gateOf(action)
  const captcha = widgetGate === 'on' ? challenge : undefined
  return (
    <div className="flex min-h-screen items-center justify-center bg-gradient-to-br from-muted via-background to-background">
      <div className="absolute right-4 top-4 flex items-center gap-2"><ModeToggle /><div className="inline-flex items-center gap-1 rounded-md border bg-background p-0.5">{LANGS.map(({ code: c, label }) => <Button key={c} size="sm" variant="ghost" className={cn('h-7 min-w-9 px-2', lang === c && 'bg-secondary text-secondary-foreground')} onClick={() => setLang(c)}>{label}</Button>)}</div></div>
      <motion.div initial={{ opacity: 0, y: 12 }} animate={{ opacity: 1, y: 0 }} transition={{ duration: 0.3 }}>
        <Card className="w-96"><CardHeader><CardTitle className="flex items-center gap-2"><UserPlus className="h-5 w-5" /> {t('user.register.title')}</CardTitle></CardHeader>
          <CardContent className="space-y-3">
            <p className="text-sm text-muted-foreground">{t('user.register.subtitle')}</p>
            <Input type="email" placeholder={t('user.auth.email')} value={email} onChange={e => { setEmail(e.target.value); setErr('') }} disabled={step==='code'} />
            <Input type="password" placeholder={t('user.auth.password')} value={password} onChange={e => { setPassword(e.target.value); setErr('') }} disabled={step==='code'} />
            <Input type="password" placeholder={t('user.auth.confirmPassword')} value={confirm} onChange={e => { setConfirm(e.target.value); setErr('') }} disabled={step==='code'} />
            {captcha && <Captcha provider={captcha.provider} sitekey={captcha.sitekey} purpose={action} resetKey={resetKey} onToken={onWidgetToken} onStateChange={s => setWidgetFailed(s === 'failed')} />}
            {widgetGate === 'misconfigured' && (
              <p className="text-xs text-muted-foreground">
                {t('captcha.unavailable')}{' '}
                <button type="button" className="underline underline-offset-2 hover:text-foreground" onClick={() => retryCaptcha()}>{t('captcha.retry')}</button>
              </p>
            )}
            {step==='code' && <div className="flex gap-2"><Input placeholder={t('user.register.codePlaceholder')} value={code} onChange={e => setCode(e.target.value)} /><Button variant="outline" disabled={countdown>0} onClick={resend}>{countdown>0 ? `${countdown}s` : t('user.register.resend')}</Button></div>}
            {err && <p className="text-sm text-destructive">{err}</p>}
            <Button className="w-full" disabled={loading} onClick={submit}>{step==='code' ? t('user.register.verifyButton') : t('user.auth.registerButton')}</Button>
            <Link to="/user/login" className="block text-center text-sm text-muted-foreground hover:text-foreground">{t('user.auth.loginLink')}</Link>
          </CardContent>
        </Card>
      </motion.div>
    </div>
  )
}
