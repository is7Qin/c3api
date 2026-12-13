import { useEffect, useMemo, useRef, useState } from 'react'
import { AlertTriangle, CheckCircle2, ExternalLink, Loader2 } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { copyText } from '@/components/key-box'
import { PROXY_DIRECT_VALUE, parseProxySelectValue, proxySelectItems } from '@/lib/account-proxy'
import { ApiError } from '@/lib/api/client'
import { useScopedApi } from '@/lib/api/scope'
import type { components } from '@/lib/api/schema'
import { deviceLoginProvider, type DeviceLoginProvider } from '@/lib/device-login'
import {
  checkSIWCCallbackUrl,
  initialSiwcState,
  isSIWCCredentialType,
  siwcCompleted,
  siwcFailed,
  siwcResultAction,
  siwcStarted,
  type SIWCLoginState,
} from '@/lib/siwc-login'

type Template = components['schemas']['Template']
type Group = components['schemas']['Group']
type Proxy = components['schemas']['Proxy']
type Challenge = components['schemas']['CodexDeviceLoginStart']

// 登录目标 = 共享设备码（codex-oauth/bps）**或** SIWC（两段式授权）。
// SIWC 刻意不进 DeviceLoginProvider：那里是「服务端发一次性码 + 用户敲码 + 再点
// 一次让服务端轮询」的设备码语义，与 SIWC 的「新窗口授权 + 粘贴回调链接」是两种
// 流程（spec codex-siwc-login §4.2）。`mode` 决定渲染哪条分支。
type LoginTarget =
  | { templateId: number; mode: 'device'; provider: DeviceLoginProvider; label: string }
  | { templateId: number; mode: 'siwc'; label: string }
type Phase = 'idle' | 'starting' | 'code' | 'checking' | 'done' | 'expired' | 'denied' | 'error'

// 设备码登录（ChatGPT OAuth device flow）：**状态在前端**。
//
// 发起返回 device_auth_id + user_code；用户在自己的浏览器完成授权后点「我已完成
// 授权」，前端才调用 complete —— 服务端当场轮询一次并落库。网关不保存待授权
// 会话（无 Redis/TTL/跨实例问题），浏览器关掉即自然放弃。
//
// pending = 上游还没看到授权（通常几秒传播延迟）：保留一次性码，让用户再点一次，
// 而不是前端自动定时轮询——把节奏交还给用户，也避免后台打上游。
//
// 生命周期：发起响应的 expires_in_seconds 恒为正（SDK 按真客户端 15 分钟补齐），
// 这里据此维护本地截止时间；到期即进入 expired，不再发 complete 请求。
//
// —— SIWC 登录（Sign in with ChatGPT）：同一对话框里的**独立分支** ——
//
// 平台不在 127.0.0.1:1455 起本地监听（spec §4.2）：授权页跳到那里必然「无法访问」，
// 这是预期行为。用户从浏览器地址栏整条复制回调链接粘贴回来，前端只做粗校验（非空 +
// 以 http 开头），形状/state 比对/换码全部由服务端判定。待授权状态（pending，含
// PKCE verifier）**只存在组件 state**：刷新或关窗即重新开始，不做任何浏览器持久化。
//
// complete 的状态分派在 lib/siwc-login.ts（纯函数、node --test 覆盖）：authorized
// 收尾并刷新列表；reauth_required 是**常态**（换码被拒 ⇒ 用服务端返回的第二轮
// authorize_url 再授权一次，不报错、不清 pending/模板/分组/代理）；denied 是用户
// 在授权页拒绝（正常结果）。失败只显示按状态码映射的固定文案，绝不回显响应体。
//
// 出口代理与归组同层：两者都只影响 complete 时的落库（新账号的行属性），
// 因此与 group 同生命周期（授权码还在时或才改），不需要冻结。
export function CodexLoginDialog({ open, onOpenChange, templates, groups, proxies, onDone }: { open: boolean; onOpenChange: (open: boolean) => void; templates: Template[]; groups: Group[]; proxies: Proxy[]; onDone: () => void }) {
  const api = useScopedApi()
  const { t } = useTranslation()
  const loginTargets = useMemo<LoginTarget[]>(() => templates.flatMap((tp): LoginTarget[] => {
    const provider = deviceLoginProvider(tp.CredentialType)
    if (provider) {
      const suffix = provider === 'bps' ? t('accounts.login.bpsTemplateSuffix') : t('accounts.login.codexTemplateSuffix')
      return [{ templateId: tp.ID, mode: 'device' as const, provider, label: `${tp.Name ?? `#${tp.ID}`} · ${suffix}` }]
    }
    // SIWC 模板只承载两段式授权登录（credential_type=siwc 是 loginOnly 类型，
    // 账号只能由这条流程产生 ⇒ 它是模板下拉里唯一能选到它的入口）。
    if (isSIWCCredentialType(tp.CredentialType)) {
      return [{ templateId: tp.ID, mode: 'siwc' as const, label: `${tp.Name ?? `#${tp.ID}`} · ${t('accounts.login.siwcTemplateSuffix')}` }]
    }
    return []
  }), [templates, t])
  const [templateId, setTemplateId] = useState('')
  const [target, setTarget] = useState<LoginTarget | null>(null)
  const [groupId, setGroupId] = useState('')
  // 出口代理：哨兵值 = 直连（complete 体不带 proxy_id）
  const [proxyId, setProxyId] = useState(PROXY_DIRECT_VALUE)
  const proxyItems = useMemo(
    () => proxySelectItems(proxies, { directLabel: t('accounts.proxy.direct'), disabledSuffix: t('accounts.proxy.disabledSuffix') }),
    [proxies, t],
  )
  const [challenge, setChallenge] = useState<Challenge | null>(null)
  const [phase, setPhase] = useState<Phase>('idle')
  const [error, setError] = useState('')
  const [pendingHint, setPendingHint] = useState(false)
  const [copied, setCopied] = useState(false)
  const [deadline, setDeadline] = useState<number | null>(null)
  // SIWC 一轮登录的全部本地状态：pending（含 PKCE verifier）只活在这里，
  // complete 时原样回传；reset 是唯一复位入口（不做任何浏览器持久化）。
  const [siwc, setSiwc] = useState<SIWCLoginState>(initialSiwcState)
  // 请求代次：关闭/重开/重置后，上一轮的迟到响应不得改写本轮状态。
  const genRef = useRef(0)
  const inFlight = useRef(false)

  const reset = () => {
    genRef.current++
    inFlight.current = false
    setTemplateId('')
    setGroupId('')
    setProxyId(PROXY_DIRECT_VALUE)
    setTarget(null)
    setChallenge(null)
    setPhase('idle')
    setError('')
    setPendingHint(false)
    setCopied(false)
    setDeadline(null)
    setSiwc(initialSiwcState())
  }

  useEffect(() => {
    reset()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])

  // 本地截止时间：到点直接进 expired（服务端无会话，没有别的过期来源）。
  useEffect(() => {
    if (phase !== 'code' || deadline == null) return
    const left = deadline - Date.now()
    const expire = () => {
      setChallenge(null)
      setPhase('expired')
    }
    if (left <= 0) {
      expire()
      return
    }
    const timer = window.setTimeout(expire, left)
    return () => window.clearTimeout(timer)
  }, [phase, deadline])

  const close = (next: boolean) => {
    if (!next) reset()
    onOpenChange(next)
  }

  const selectedTarget = loginTargets.find(tp => String(tp.templateId) === templateId)
  const templateOptions = target ? [target] : loginTargets

  const start = async () => {
    if (phase !== 'idle' || inFlight.current || !selectedTarget || selectedTarget.mode !== 'device') return
    const gen = ++genRef.current
    inFlight.current = true
    setTarget(selectedTarget)
    setPhase('starting')
    setError('')
    setPendingHint(false)
    try {
      const res = await api.startCodexDeviceLogin(selectedTarget.provider === 'bps' ? 'bps' : undefined)
      if (gen !== genRef.current) return
      setChallenge(res)
      setDeadline(res.expires_in_seconds > 0 ? Date.now() + res.expires_in_seconds * 1000 : null)
      setPhase('code')
    } catch (e) {
      if (gen !== genRef.current) return
      setPhase('error')
      setError((e as Error)?.message ?? '')
    } finally {
      if (gen === genRef.current) inFlight.current = false
    }
  }

  const complete = async () => {
    if (phase !== 'code' || inFlight.current || !challenge || !target || target.mode !== 'device') return
    if (deadline != null && Date.now() >= deadline) {
      setChallenge(null)
      setPhase('expired')
      return
    }
    const gen = genRef.current
    inFlight.current = true
    setPhase('checking')
    setPendingHint(false)
    setError('')
    try {
      // 代理：直连（默认）时**不发键**——后端缺省即不绑定；选具体代理才发 id。
      const proxy = parseProxySelectValue(proxyId)
      const res = await api.completeCodexDeviceLogin({
        device_auth_id: challenge.device_auth_id,
        user_code: challenge.user_code,
        template_id: target.templateId,
        group_id: groupId ? Number(groupId) : null,
        proxy_id: proxy.kind === 'bind' ? proxy.id : undefined,
        provider: target.provider,
      })
      if (res.status === 'authorized') {
        // 已落库就是事实：即使弹窗已关闭/重置也刷新列表（迟到响应不改写状态）。
        onDone()
        if (gen !== genRef.current) return
        setDeadline(null)
        setChallenge(null)
        setPhase('done')
        return
      }
      if (gen !== genRef.current) return
      if (res.status === 'pending') {
        setPhase('code')
        setPendingHint(true)
        return
      }
      setDeadline(null)
      setChallenge(null)
      setPhase(res.status)
    } catch (e) {
      // 网络/上游故障：一次性码通常仍有效，保留现场让用户重试一次。
      if (gen !== genRef.current) return
      setPhase('code')
      setError((e as Error)?.message ?? '')
    } finally {
      if (gen === genRef.current) inFlight.current = false
    }
  }

  const copyCode = async () => {
    if (!challenge?.user_code) return
    if (await copyText(challenge.user_code)) {
      setCopied(true)
      window.setTimeout(() => setCopied(false), 2000)
    }
  }

  // —— SIWC 第一段：发起（拿 authorize_url + pending，开新窗口） ——
  // window.open 在 await 之后可能被弹窗拦截，故正文里另有直链与「重新打开授权页」
  // 链接（用户手势 ⇒ 不会被拦）。pending 只写进组件 state。
  const openAuthorize = (url: string) => {
    window.open(url, '_blank', 'noopener')
  }

  const startSiwc = async () => {
    if (siwc.phase !== 'idle' || inFlight.current || !selectedTarget || selectedTarget.mode !== 'siwc') return
    const gen = ++genRef.current
    inFlight.current = true
    setTarget(selectedTarget)
    setSiwc(s => ({ ...s, phase: 'starting', errorKey: '', callbackProblem: '' }))
    try {
      const proxy = parseProxySelectValue(proxyId)
      const res = await api.startCodexSIWCLogin({
        template_id: selectedTarget.templateId,
        group_id: groupId ? Number(groupId) : null,
        proxy_id: proxy.kind === 'bind' ? proxy.id : undefined,
      })
      if (gen !== genRef.current) return
      if (!res.authorize_url || !res.pending) {
        // 契约必填项缺失：没有授权页就无从继续，按失败处理（不猜 URL、不编造 pending）。
        setSiwc(prev => siwcFailed(prev, undefined))
        return
      }
      setSiwc(siwcStarted({ authorizeUrl: res.authorize_url, pending: res.pending }))
      openAuthorize(res.authorize_url)
    } catch (e) {
      if (gen !== genRef.current) return
      setSiwc(prev => siwcFailed(prev, e instanceof ApiError ? e.status : undefined))
    } finally {
      if (gen === genRef.current) inFlight.current = false
    }
  }

  // —— SIWC 第二段：完成（把粘贴回来的回调链接交给服务端换码） ——
  // 失败只显示按状态码映射的固定文案（400 回调非法 / 502 上游 / 503 未启用），
  // 绝不展示服务端响应体原文（spec §6 凭据边界）。换码被拒（reauth_required）不是
  // 错误：用服务端返回的第二轮授权页再开一次，pending/模板/分组/代理原样保留。
  const completeSiwc = async () => {
    if (siwc.phase !== 'await' || inFlight.current || !siwc.pending || !target || target.mode !== 'siwc') return
    const check = checkSIWCCallbackUrl(siwc.callback)
    if (!check.ok) {
      setSiwc(s => ({ ...s, callbackProblem: check.problem }))
      return
    }
    const gen = genRef.current
    inFlight.current = true
    setSiwc(s => ({ ...s, phase: 'completing', callbackProblem: '', errorKey: '' }))
    try {
      const proxy = parseProxySelectValue(proxyId)
      const res = await api.completeCodexSIWCLogin({
        template_id: target.templateId,
        // pending 原样回传：服务端不存会话，state/verifier 全靠这一次请求体。
        pending: siwc.pending,
        callback_url: check.url,
        group_id: groupId ? Number(groupId) : null,
        proxy_id: proxy.kind === 'bind' ? proxy.id : undefined,
      })
      if (siwcResultAction(res.status) === 'authorized') {
        // 已落库就是事实：即使弹窗已关闭/重置也刷新列表（迟到响应不改写状态）。
        onDone()
        if (gen !== genRef.current) return
        setSiwc(prev => siwcCompleted(prev, res))
        return
      }
      if (gen !== genRef.current) return
      const next = siwcCompleted(siwc, res)
      setSiwc(next)
      if (next.phase === 'await' && next.reauth) openAuthorize(next.authorizeUrl)
    } catch (e) {
      if (gen !== genRef.current) return
      setSiwc(prev => siwcFailed(prev, e instanceof ApiError ? e.status : undefined))
    } finally {
      if (gen === genRef.current) inFlight.current = false
    }
  }

  // 重新开始一轮（只用于 error/denied 终态）：回到 idle 并解冻模板选择。
  const restartSiwc = () => {
    setSiwc(initialSiwcState())
    setTarget(null)
  }

  // Template/provider are frozen once the upstream device grant has started.
  // SIWC 一旦发起也冻结模板：pending 绑定了那一个模板的 client_id/redirect_uri。
  const mode: 'device' | 'siwc' | null = (target ?? selectedTarget)?.mode ?? null
  const siwcMode = mode === 'siwc'
  const templateEditable = siwcMode ? siwc.phase === 'idle' : phase === 'idle'
  const showPickers = siwcMode
    ? siwc.phase === 'idle' || siwc.phase === 'starting' || siwc.phase === 'await' || siwc.phase === 'completing'
    : phase === 'idle' || phase === 'starting' || phase === 'code' || phase === 'checking'
  // 分组/代理只在请求在途时禁用：它们只影响 complete 时的落库，授权期间随时可改。
  const pickersBusy = siwcMode
    ? siwc.phase === 'starting' || siwc.phase === 'completing'
    : phase === 'starting' || phase === 'checking'
  // 动态 key：值域是 lib 的 SIWCErrorKey 并集（不是服务端文本），空串 = 无错误。
  const siwcErrorText = siwc.errorKey !== '' ? t(siwc.errorKey) : ''
  const siwcCallbackProblemText = siwc.callbackProblem === 'empty'
    ? t('accounts.siwc.callbackEmpty')
    : siwc.callbackProblem === 'scheme'
      ? t('accounts.siwc.callbackScheme')
      : ''

  return (
    <Dialog open={open} onOpenChange={close}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{t('accounts.login.title')}</DialogTitle>
          <DialogDescription>{t('accounts.login.desc')}</DialogDescription>
        </DialogHeader>

        {showPickers && (
          <div className="space-y-4">
            <div className="space-y-1.5">
              <Label htmlFor="login-template">{t('accounts.login.template')}</Label>
              <Select
                items={Object.fromEntries(templateOptions.map(tp => [String(tp.templateId), tp.label]))}
                value={templateId || null}
                onValueChange={v => {
                  if (!templateEditable || inFlight.current) return
                  setTemplateId(String(v ?? ''))
                }}
                disabled={!templateEditable}
              >
                <SelectTrigger id="login-template" className="h-10 w-full">
                  <SelectValue placeholder={t('accounts.login.templatePlaceholder')} />
                </SelectTrigger>
                <SelectContent>
                  {templateOptions.map(tp => (
                    <SelectItem key={tp.templateId} value={String(tp.templateId)} label={tp.label}>{tp.label}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
              {templateOptions.length === 0 && <p className="text-xs text-destructive">{t('accounts.login.noTemplate')}</p>}
            </div>
            <div className="space-y-1.5">
              <Label>{t('accounts.login.group')}</Label>
              <Select
                items={Object.fromEntries([['__none', t('accounts.login.groupNone')], ...groups.map(g => [String(g.ID), g.Name ?? `#${g.ID}`])])}
                value={groupId || '__none'}
                onValueChange={v => setGroupId(v === '__none' ? '' : String(v ?? ''))}
                disabled={pickersBusy}
              >
                <SelectTrigger className="h-10 w-full">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="__none" label={t('accounts.login.groupNone')}>
                    {t('accounts.login.groupNone')}
                  </SelectItem>
                  {groups.map(g => (
                    <SelectItem key={g.ID} value={String(g.ID)} label={g.Name ?? `#${g.ID}`}>
                      {g.Name ?? `#${g.ID}`}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            {/* 出口代理：与 group 同层（都只影响 complete 时的落库）；默认直连 = 不绑定。 */}
            <div className="space-y-1.5">
              <Label>{t('accounts.proxy.label')}</Label>
              <Select
                items={proxyItems}
                value={proxyId}
                onValueChange={v => setProxyId(v ?? PROXY_DIRECT_VALUE)}
                disabled={pickersBusy}
              >
                <SelectTrigger className="h-10 w-full">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {Object.entries(proxyItems).map(([v, label]) => (
                    <SelectItem key={v} value={v} label={label}>
                      {label}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
              <p className="text-xs text-muted-foreground">{t('accounts.proxy.createHint')}</p>
            </div>
            <Alert>
              <AlertDescription className="text-sm">{t('accounts.login.ungroupedHint')}</AlertDescription>
            </Alert>
            {siwcMode && siwc.phase === 'idle' && (
              <p className="text-xs text-muted-foreground">{t('accounts.siwc.idleHint')}</p>
            )}
          </div>
        )}

        {/* SIWC 第二段：新窗口授权完成后，用户把地址栏整条链接粘回来。 */}
        {siwcMode && (siwc.phase === 'await' || siwc.phase === 'completing') && siwc.pending && (
          <div className="space-y-4">
            <Alert>
              <AlertDescription className="text-sm">{t('accounts.siwc.authorizeHint')}</AlertDescription>
            </Alert>
            <a
              href={siwc.authorizeUrl}
              target="_blank"
              rel="noopener noreferrer"
              className="inline-flex items-center gap-1 text-sm text-primary hover:underline"
            >
              {t('accounts.siwc.reopen')}
              <ExternalLink className="h-3 w-3" />
            </a>
            <div className="space-y-1.5">
              <Label htmlFor="siwc-callback">{t('accounts.siwc.callbackLabel')}</Label>
              <Input
                id="siwc-callback"
                value={siwc.callback}
                placeholder={t('accounts.siwc.callbackPlaceholder')}
                disabled={siwc.phase === 'completing'}
                onChange={e => setSiwc(s => ({ ...s, callback: e.target.value, callbackProblem: '' }))}
              />
              <p className="text-xs text-muted-foreground">{t('accounts.siwc.callbackHint')}</p>
              {siwcCallbackProblemText !== '' && <p className="text-sm text-destructive">{siwcCallbackProblemText}</p>}
            </div>
            {siwc.reauth && (
              <Alert>
                <AlertDescription className="text-sm">{t('accounts.siwc.reauth')}</AlertDescription>
              </Alert>
            )}
            {siwcErrorText !== '' && (
              <Alert variant="destructive">
                <AlertTriangle />
                <AlertDescription className="text-sm">{siwcErrorText}</AlertDescription>
              </Alert>
            )}
          </div>
        )}

        {siwcMode && siwc.phase === 'done' && (
          <Alert>
            <CheckCircle2 />
            <AlertDescription className="text-sm">
              {siwc.result?.email ? t('accounts.siwc.doneEmail', { email: siwc.result.email }) : t('accounts.siwc.done')}
            </AlertDescription>
          </Alert>
        )}

        {siwcMode && siwc.phase === 'denied' && (
          <Alert variant="destructive">
            <AlertTriangle />
            <AlertDescription className="text-sm">{t('accounts.siwc.denied')}</AlertDescription>
          </Alert>
        )}

        {siwcMode && siwc.phase === 'error' && (
          <Alert variant="destructive">
            <AlertTriangle />
            <AlertDescription className="text-sm">{siwcErrorText || t('accounts.siwc.errorGeneric')}</AlertDescription>
          </Alert>
        )}

        {!siwcMode && phase === 'code' && challenge && (
          <div className="space-y-4">
            <div className="rounded-lg border bg-subtle p-4 text-center">
              <p className="text-sm text-muted-foreground">{t('accounts.login.codeHint')}</p>
              <div className="mt-2 flex items-center justify-center gap-2">
                <code className="select-all rounded border bg-surface px-4 py-2 font-mono text-2xl font-bold tracking-wider">{challenge.user_code}</code>
                <Button size="sm" variant="outline" onClick={copyCode}>
                  {copied ? t('keybox.copied') : t('keybox.copy')}
                </Button>
              </div>
              <a href={challenge.verification_uri} target="_blank" rel="noopener noreferrer" className="mt-3 inline-flex items-center gap-1 text-sm text-primary hover:underline">
                {challenge.verification_uri}
                <ExternalLink className="h-3 w-3" />
              </a>
              {challenge.expires_in_seconds > 0 && (
                <p className="mt-2 text-xs text-muted-foreground">{t('accounts.login.expiresIn', { minutes: Math.max(1, Math.round(challenge.expires_in_seconds / 60)) })}</p>
              )}
            </div>
            {pendingHint && <p className="text-sm text-muted-foreground">{t('accounts.login.stillPending')}</p>}
            {error && (
              <Alert variant="destructive">
                <AlertTriangle />
                <AlertDescription className="text-sm">{error}</AlertDescription>
              </Alert>
            )}
          </div>
        )}

        {!siwcMode && phase === 'expired' && (
          <Alert variant="destructive">
            <AlertTriangle />
            <AlertDescription className="text-sm">{t('accounts.login.expired')}</AlertDescription>
          </Alert>
        )}

        {!siwcMode && phase === 'denied' && (
          <Alert variant="destructive">
            <AlertTriangle />
            <AlertDescription className="text-sm">{t('accounts.login.denied')}</AlertDescription>
          </Alert>
        )}

        {!siwcMode && phase === 'error' && (
          <Alert variant="destructive">
            <AlertTriangle />
            <AlertDescription className="text-sm">{error || t('accounts.login.unknownError')}</AlertDescription>
          </Alert>
        )}

        {!siwcMode && phase === 'done' && (
          <Alert>
            <CheckCircle2 />
            <AlertDescription className="text-sm">{t('accounts.login.done')}</AlertDescription>
          </Alert>
        )}

        <DialogFooter>
          {/* 页脚按分支分开：两条流程的可用动作不同（设备码是「我已完成授权」，
              SIWC 是「打开授权页 → 完成登录」），不复用同一组按钮文案。 */}
          {siwcMode ? (
            <>
              {(siwc.phase === 'idle' || siwc.phase === 'starting') && (
                <>
                  <Button variant="outline" onClick={() => close(false)}>
                    {t('common.cancel')}
                  </Button>
                  <Button onClick={startSiwc} disabled={!selectedTarget || siwc.phase === 'starting'}>
                    {siwc.phase === 'starting' ? <Loader2 className="h-4 w-4 animate-spin" /> : null}
                    {t('accounts.siwc.start')}
                  </Button>
                </>
              )}
              {(siwc.phase === 'await' || siwc.phase === 'completing') && (
                <>
                  <Button variant="outline" onClick={() => close(false)} disabled={siwc.phase === 'completing'}>
                    {t('common.cancel')}
                  </Button>
                  <Button onClick={completeSiwc} disabled={!siwc.pending || siwc.phase === 'completing'}>
                    {siwc.phase === 'completing' ? <Loader2 className="h-4 w-4 animate-spin" /> : null}
                    {siwc.phase === 'completing' ? t('accounts.siwc.checking') : t('accounts.siwc.completeAction')}
                  </Button>
                </>
              )}
              {siwc.phase === 'done' && <Button onClick={() => close(false)}>{t('common.close')}</Button>}
              {(siwc.phase === 'denied' || siwc.phase === 'error') && (
                <>
                  <Button variant="outline" onClick={() => close(false)}>
                    {t('common.close')}
                  </Button>
                  <Button onClick={restartSiwc}>{t('accounts.siwc.retry')}</Button>
                </>
              )}
            </>
          ) : (
            <>
              {(phase === 'idle' || phase === 'starting') && (
                <>
                  <Button variant="outline" onClick={() => close(false)}>
                    {t('common.cancel')}
                  </Button>
                  <Button onClick={start} disabled={!selectedTarget || phase === 'starting'}>
                    {phase === 'starting' ? <Loader2 className="h-4 w-4 animate-spin" /> : null}
                    {t('accounts.login.start')}
                  </Button>
                </>
              )}
              {phase === 'code' && (
                <>
                  <Button variant="outline" onClick={() => close(false)}>
                    {t('common.cancel')}
                  </Button>
                  <Button onClick={complete} disabled={!target}>
                    {t('accounts.login.completeAction')}
                  </Button>
                </>
              )}
              {phase === 'checking' && (
                <Button disabled>
                  <Loader2 className="h-4 w-4 animate-spin" />
                  {t('accounts.login.checking')}
                </Button>
              )}
              {phase === 'done' && <Button onClick={() => close(false)}>{t('common.close')}</Button>}
              {(phase === 'expired' || phase === 'denied' || phase === 'error') && (
                <>
                  <Button variant="outline" onClick={() => close(false)}>
                    {t('common.close')}
                  </Button>
                  <Button onClick={reset}>{t('accounts.login.retry')}</Button>
                </>
              )}
            </>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
