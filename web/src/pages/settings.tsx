// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.
import { useEffect, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { motion } from 'framer-motion'
import { Settings as SettingsIcon } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { asPlainKey } from '@/lib/i18n'
import { api } from '@/App'
import { ApiUnauthorized } from '@/lib/api/client'
import { FEATURES_QUERY_KEY } from '@/lib/use-features'
import { Button } from '@/components/ui/button'
import { Card, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Switch } from '@/components/ui/switch'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { MailChannelTestCard } from '@/components/mail-channel-test-card'
import { CustomPagesEditor } from '@/components/custom-pages-editor'
import { CaptchaEditor } from '@/components/captcha-editor'
import { toast } from '@/components/ui/toast'
import { parseQuotaUSD, quotaMillisToInput } from '@/components/fmt'
import type { components } from '@/lib/api/schema'

type Setting = components['schemas']['Setting']
type MailTemplate = components['schemas']['MailTemplate']

const USD_KEYS = new Set(['default_user_balance', 'default_user_temp_balance'])
const TIER_KEYS = new Set(['service_tier_policy_priority', 'service_tier_policy_flex', 'service_tier_policy_fast', 'service_tier_policy_ultrafast'])
const TIER_VALUES = ['passthrough', 'strip', 'reject'] as const
const TLS_KEY = 'mail.tls'
const TLS_VALUES = ['starttls', 'implicit', 'none'] as const
// 密码类设置：只剩 SMTP 密码（商户私钥已随「账户是数据」搬到 /app/payment-accounts，
// 那里的密钥字段同样 type=password + `***` 掩码回显）。
const PASSWORD_KEYS = new Set(['mail.smtp_password'])

const GROUPS = [
  { id: 'signup', keys: ['signup_enabled'] },
  { id: 'defaults', keys: ['default_user_max_concurrency', 'default_user_balance', 'default_user_temp_balance', 'default_user_temp_balance_ttl_days'] },
  { id: 'pricingSync', keys: ['price_source_url', 'price_sync_cron'] },
  { id: 'tierPolicy', keys: ['service_tier_policy_priority', 'service_tier_policy_flex', 'service_tier_policy_fast', 'service_tier_policy_ultrafast'] },
  { id: 'mail', keys: ['mail.enabled', 'mail.register_verification', 'mail.smtp_host', 'mail.smtp_port', 'mail.smtp_username', 'mail.smtp_password', 'mail.from_address', 'mail.tls'] },
  { id: 'balanceWarning', keys: ['balance_warning.enabled'] },
  // 支付网关：v2 只剩 **4 键**（spec §5-1b / §15-7）——总开关 + 两个基址 + TTL。
  // 凭据（epay 四件套）与渠道三件套（币种/汇率/限额）已随「账户是数据」搬到
  // /app/payment-accounts（账户行 + 渠道子表），这里不得再出现。
  // 总开关同时决定控制台是否展示支付页面（见 PAYMENT_SWITCH_KEY），故本组始终展示。
  { id: 'payment', keys: [
    'payment.enabled',
    'payment.notify_base_url',
    'payment.portal_base_url',
    'payment.order_ttl_minutes',
  ] },
  // 订阅制（spec subscription-console §4.7 / 设计 §13）：**4 键**——总开关 + 续费扫描
  // 间隔 + 事件保留天数 + 报表窗口上限。总开关同时决定控制台是否展示订阅四页
  // （见 SUBSCRIPTION_SWITCH_KEY），故本组始终展示；周期/价格/授信是**数据**不是配置。
  { id: 'subscription', keys: [
    'subscription.enabled',
    'subscription.sweep_interval_seconds',
    'subscription.events_retention_days',
    'subscription.report_max_days',
  ] },
  // 内嵌页面：值是一整条 JSON 数组（顺序 = 侧栏顺序），必须走专用编辑器。放进 GROUPS
  // 即被 GROUPED_KEYS 自动排除在「其他」卡片之外——否则它会落到 SettingRow 的单行
  // Input 上，把结构吃掉（本仓刚因单行控件吃掉 PEM 换行踩过）。
  { id: 'customPages', keys: ['custom_pages'] },
  // 人机验证：值同样是一整条 JSON（provider + 两个凭据 + 五面开关），必须走专用编辑器。
  // 只放这里（GROUPED_KEYS 自动把它排除在「其他」卡片之外），否则它会落到 SettingRow 的
  // 单行 Input 上把结构吃掉。
  { id: 'captcha', keys: ['captcha'] },
] as const
const GROUPED_KEYS = new Set<string>(GROUPS.flatMap(g => g.keys))
// 支付网关总开关：也是 GET /api/user/features 的 payment。保存后让开关缓存失效，
// 侧栏与支付页闸门当场跟随（该缓存平时整页只取一次）。
const PAYMENT_SWITCH_KEY = 'payment.enabled'
// 订阅制总开关：也是 GET /api/user/features 的 subscription。与上面同款纪律：保存后
// **只**失效开关缓存那一个精确键（不得整前缀失效——那会命中 ['user'] 前缀下的所有缓存）。
const SUBSCRIPTION_SWITCH_KEY = 'subscription.enabled'

const isPlainInt = (v: string) => /^\d+$/.test(v)

function SettingRow({ setting }: { setting: Setting }) {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const key = setting.Key ?? ''
  const typ = setting.Type ?? 'string'
  const current = setting.Value ?? ''
  const isUsd = USD_KEYS.has(key)
  const isTier = TIER_KEYS.has(key)
  const isPassword = PASSWORD_KEYS.has(key)
  const isTls = key === TLS_KEY
  // 金额设置项在库里是**整数单位串**（1e-9 USD 为单位）：展示/回写都走 fmt.ts 的
  // 精确整数缩放——`Number(v)/1e9` 带浮点尾差、`Math.round(x*1e9)` 会静默改值 1 单位。
  // 非整数串（迁移有意跳过的脏值）原样回显，交给用户手改，不在这里猜。
  const toInput = (v: string) => {
    if (!isUsd) return v
    const units = Number(v)
    return Number.isFinite(units) ? quotaMillisToInput(units) : v
  }
  const [draft, setDraft] = useState(() => toInput(current))
  const pendingRef = useRef<string | null>(null)
  const queuedRef = useRef<string | null>(null)
  const draftRef = useRef(draft)
  draftRef.current = draft
  const [err, setErr] = useState<string | null>(null)
  const errMsg = (e: unknown) => (e instanceof ApiUnauthorized ? null : (e as Error)?.message)
  const save = useMutation({
    mutationFn: (value: string) => api.updateSetting({ key, value }),
    onSuccess: all => {
      qc.setQueryData(['settings'], all)
      if (key === PAYMENT_SWITCH_KEY) qc.invalidateQueries({ queryKey: FEATURES_QUERY_KEY })
      if (key === SUBSCRIPTION_SWITCH_KEY) qc.invalidateQueries({ queryKey: FEATURES_QUERY_KEY })
      if (draftRef.current === pendingRef.current) {
        setDraft(toInput(all.find(s => s.Key === key)?.Value ?? current))
      }
      pendingRef.current = null
      if (queuedRef.current !== null) {
        const v = queuedRef.current
        queuedRef.current = null
        pendingRef.current = v
        save.mutate(v)
      }
      setErr(null)
      toast.add({ title: t('settings.saved'), type: 'success' })
    },
    onError: (e: Error) => {
      if (draftRef.current === pendingRef.current) setDraft(toInput(current))
      pendingRef.current = null
      queuedRef.current = null
      const m = errMsg(e)
      if (m) setErr(m)
    },
  })
  const submitValue = (): string | null => {
    if (typ !== 'number') return draft.trim()
    if (isUsd) {
      const units = parseQuotaUSD(draft)
      if (units == null) { setErr(t('settings.invalidUsd')); return null }
      return String(units)
    }
    if (!isPlainInt(draft)) { setErr(t('settings.invalidNumber')); return null }
    return draft
  }
  const doSave = (v: string | null) => {
    if (v == null) return
    if (save.isPending) { queuedRef.current = v; return }
    if (v === current) return
    pendingRef.current = v
    save.mutate(v)
  }
  const onEnter = (e: React.KeyboardEvent<HTMLInputElement>) => {
    if (e.key !== 'Enter') return
    e.preventDefault()
    doSave(submitValue())
  }
  const controlId = `setting-${key.replace(/[^a-zA-Z0-9_-]/g, '-')}`
  const control =
    typ === 'switch' ? (
      <Switch id={controlId} checked={draft === 'true'} disabled={save.isPending} onCheckedChange={c => { setDraft(String(c)); doSave(String(c)) }} aria-label={t(asPlainKey(`settings.labels.${key}`))} />
    ) : isTier ? (
      <Select items={{ passthrough: t('settings.policies.passthrough'), strip: t('settings.policies.strip'), reject: t('settings.policies.reject') }} value={draft} onValueChange={v => { setDraft(v); doSave(v) }} disabled={save.isPending}>
        <SelectTrigger id={controlId} className="w-full max-w-full lg:w-44 bg-black/[0.04] border-black/10 dark:bg-black/20 dark:border-white/10" aria-label={t(asPlainKey(`settings.labels.${key}`))}><SelectValue /></SelectTrigger>
        <SelectContent>{TIER_VALUES.map(v => <SelectItem key={v} value={v} label={t(`settings.policies.${v}`)}>{t(`settings.policies.${v}`)}</SelectItem>)}</SelectContent>
      </Select>
    ) : isTls ? (
      <Select items={{ starttls: t('settings.tlsOptions.starttls'), implicit: t('settings.tlsOptions.implicit'), none: t('settings.tlsOptions.none') }} value={draft} onValueChange={v => { setDraft(v); doSave(v) }} disabled={save.isPending}>
        <SelectTrigger id={controlId} className="w-full max-w-full lg:w-56 bg-black/[0.04] border-black/10 dark:bg-black/20 dark:border-white/10" aria-label={t(asPlainKey(`settings.labels.${key}`))}><SelectValue /></SelectTrigger>
        <SelectContent>{TLS_VALUES.map(v => <SelectItem key={v} value={v} label={t(`settings.tlsOptions.${v}`)}>{t(`settings.tlsOptions.${v}`)}</SelectItem>)}</SelectContent>
      </Select>
    ) : typ === 'number' ? (
      <div className="flex w-full items-center justify-end gap-2 lg:w-auto">
        <Input id={controlId} type="number" min={0} step={isUsd ? 0.00001 : 1} className="w-full max-w-full lg:w-48 bg-black/[0.04] border-black/10 dark:bg-black/20 dark:border-white/10 text-right tabular-nums" value={draft} onChange={e => { setDraft(e.target.value); setErr(null) }} onBlur={() => { if (draft !== current) doSave(submitValue()) }} onKeyDown={onEnter} />
      </div>
    ) : (
      <Input id={controlId} type={isPassword ? 'password' : 'text'} className="w-full max-w-full lg:w-96 bg-black/[0.04] border-black/10 dark:bg-black/20 dark:border-white/10" value={draft} onChange={e => { setDraft(e.target.value); setErr(null) }} onBlur={() => { if (draft !== current) doSave(submitValue()) }} onKeyDown={onEnter} />
    )
  return (
    <div className="grid gap-3 border-b border-border py-3 last:border-b-0 lg:grid-cols-[minmax(0,1fr)_24rem] lg:items-start lg:gap-x-8">
      <div className="min-w-0 max-w-[72ch]">
        <div className="flex items-center gap-2"><Label htmlFor={controlId} className="text-sm font-medium">{t(asPlainKey(`settings.labels.${key}`))}</Label><code className="font-mono text-xs text-muted-foreground">{key}</code></div>
        <p className="text-xs text-muted-foreground">{t(asPlainKey(`settings.descs.${key}`))}</p>
        {isUsd && !err && <p className="text-xs text-muted-foreground"><span className="whitespace-nowrap">{t('settings.usdHint')}</span></p>}
        {err && <p className="text-xs text-destructive">{err}</p>}
      </div>
      <div className="flex w-full min-w-0 flex-wrap items-center gap-2 lg:w-auto lg:justify-self-end">{control}</div>
    </div>
  )
}

// 邮件模板卡的 purpose 联合：**`subscription_renewal_failed` 是续费失败/宽限提醒**
// （E3，后端 5 个 purpose 里的第 5 个；`invite` 在 UI 侧仍是既有缺口、不在本联合里）。
// 新增 purpose 必须同时登记下面的占位符表与 `locales/{en,zh}.ts` 的
// `settings.mailTemplate.<purpose>`（动态 key，`locales.test.ts` 的 DYNAMIC_SENTINELS
// 兜底）。
type MailTemplatePurposeKey = 'register_code' | 'reset_code' | 'balance_warning' | 'subscription_renewal_failed'

// 每个 purpose 的提示与 placeholder：**模板实际认得的变量**在这里的唯一来源。
// 缺省的 `hint` 只写 register/reset 的 {{code}}/{{ttl_minutes}}，所以任何新 purpose
// 必须显式登记——否则页面会告诉用户一组渲染不出来的占位符（E3 的续费提醒就是靠这一条
// 才显示 {{plan_name}}/{{period_end}}/{{grace_days}}/{{amount}} 而不是验证码变量）。
const MAIL_TEMPLATE_VARS: Record<MailTemplatePurposeKey, { hint: string; subject: string; body: string }> = {
  register_code: {
    hint: 'settings.mailTemplate.hint',
    subject: '{{app_name}} {{code}}',
    body: '{{code}} {{ttl_minutes}} {{app_name}}',
  },
  reset_code: {
    hint: 'settings.mailTemplate.hint',
    subject: '{{app_name}} {{code}}',
    body: '{{code}} {{ttl_minutes}} {{app_name}}',
  },
  balance_warning: {
    hint: 'settings.mailTemplate.hintBalanceWarning',
    subject: '{{app_name}} {{balance}} {{threshold}}',
    body: '{{balance}} {{threshold}} {{app_name}}',
  },
  subscription_renewal_failed: {
    hint: 'settings.mailTemplate.hintSubscriptionRenewalFailed',
    subject: '{{app_name}} {{plan_name}}',
    body: '{{plan_name}} {{period_end}} {{grace_days}} {{amount}} {{app_name}}',
  },
}

function MailTemplateCard({ purpose }: { purpose: MailTemplatePurposeKey }) {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const { data } = useQuery({ queryKey: ['mail-templates'], queryFn: () => api.getMailTemplates() })
  const tmpl = (data ?? []).find(x => x.purpose === purpose) as MailTemplate | undefined
  const [subject, setSubject] = useState('')
  const [body, setBody] = useState('')
  useEffect(() => {
    if (tmpl) {
      setSubject(tmpl.subject ?? '')
      setBody(tmpl.body_text ?? '')
    }
  }, [tmpl, purpose])
  const applyToCache = (updated: MailTemplate) => {
    qc.setQueryData<MailTemplate[]>(['mail-templates'], prev => {
      if (!prev) return [updated]
      const idx = prev.findIndex(p => p.purpose === purpose)
      if (idx === -1) return [...prev, updated]
      const next = [...prev]
      next[idx] = updated
      return next
    })
  }
  const save = useMutation({
    mutationFn: () => api.putMailTemplate(purpose, { subject, body_text: body }),
    onSuccess: (updated: MailTemplate) => {
      applyToCache(updated)
      setSubject(updated.subject ?? '')
      setBody(updated.body_text ?? '')
      toast.add({ title: t('settings.saved'), type: 'success' })
    },
    onError: (e: Error) => toast.add({ title: e.message, type: 'error' }),
  })
  const restore = useMutation({
    mutationFn: () => api.putMailTemplate(purpose, { subject: '', body_text: '' }),
    onSuccess: (returned: MailTemplate) => {
      applyToCache(returned)
      setSubject(returned.subject ?? '')
      setBody(returned.body_text ?? '')
      toast.add({ title: t('settings.restored'), type: 'success' })
    },
    onError: (e: Error) => toast.add({ title: e.message, type: 'error' }),
  })
  const busy = save.isPending || restore.isPending
  const vars = MAIL_TEMPLATE_VARS[purpose]
  const hintKey = vars.hint
  const subjectPh = vars.subject
  const bodyPh = vars.body
  const subjectId = `mail-template-${purpose}-subject`
  const bodyId = `mail-template-${purpose}-body`
  const hintId = `mail-template-${purpose}-hint`
  return (
    <Card className="p-4 space-y-3">
      <div className="font-medium">{t(`settings.mailTemplate.${purpose}`)}</div>
      <div className="space-y-1"><Label htmlFor={subjectId} className="text-sm">{t('settings.mailTemplate.subject')}</Label><Input id={subjectId} value={subject} onChange={e => setSubject(e.target.value)} placeholder={subjectPh} aria-describedby={hintId} /></div>
      <div className="space-y-1"><Label htmlFor={bodyId} className="text-sm">{t('settings.mailTemplate.body')}</Label><textarea id={bodyId} className="w-full min-h-24 rounded-md border border-input bg-black/[0.04] px-3 py-2 text-sm" value={body} onChange={e => setBody(e.target.value)} placeholder={bodyPh} aria-describedby={hintId} /></div>
      <p id={hintId} className="text-xs text-muted-foreground">{t(asPlainKey(hintKey))}</p>
      <div className="flex gap-2"><Button onClick={() => { if (busy) return; save.mutate() }} disabled={busy}>{t('common.save')}</Button><Button variant="outline" onClick={() => { if (busy) return; restore.mutate() }} disabled={busy}>{t('settings.restoreDefault')}</Button></div>
    </Card>
  )
}

export default function SettingsPage() {
  const { t } = useTranslation()
  const { data, isLoading, isError, error } = useQuery({ queryKey: ['settings'], queryFn: () => api.getSettings() })
  const byKey = new Map((data ?? []).map(s => [s.Key ?? '', s]))
  const others = (data ?? []).filter(s => s.Key && !GROUPED_KEYS.has(s.Key))
  // `@container/page` 让邮件页的分栏按**页面自身宽度**决定（`@[1400px]/page`），
  // 否则视口断点会在「页面已被 max-w-6xl 收窄」时仍然分两列，把标签压成竖排。
  // 注意：`container-type: inline-size` 后 `w-full` 是承重属性，删掉页面根会塌成 0 宽。
  return (
    <motion.div className="mx-auto w-full space-y-6 @container/page @[2000px]/main:max-w-6xl" initial={{ opacity: 0, y: 12 }} animate={{ opacity: 1, y: 0 }} transition={{ duration: 0.25 }}>
      <div><h1 className="text-2xl font-semibold tracking-tight">{t('settings.title')}</h1><p className="text-sm text-muted-foreground">{t('settings.subtitle')}</p></div>
      {isError ? <p className="text-sm text-destructive">{t('common.loadFailed', { message: (error as Error).message })}</p> : isLoading ? <div className="space-y-2">{Array.from({ length: 4 }).map((_, i) => <Skeleton key={i} className="h-12" />)}</div> : data?.length === 0 ? <Card className="flex flex-col items-center gap-2 py-12 text-muted-foreground"><SettingsIcon className="size-10" /><p className="font-medium">{t('settings.emptyTitle')}</p></Card> : (
        <Tabs defaultValue="signup">
          <ScrollArea className="max-w-full [&_[data-slot=scroll-area-scrollbar][data-orientation=vertical]]:hidden" showHorizontal>
            <TabsList className="w-max min-w-full">
              {GROUPS.map(g => <TabsTrigger key={g.id} value={g.id} className="flex-1">{t(`settings.groups.${g.id}`)}</TabsTrigger>)}
            </TabsList>
          </ScrollArea>
          {GROUPS.map(g => {
            const rows = g.keys.map(k => byKey.get(k)).filter((s): s is Setting => !!s)
            const smtpCard = rows.length > 0 && (
              <Card><CardHeader><CardTitle>{t(`settings.groups.${g.id}`)}</CardTitle></CardHeader><div className="px-(--card-spacing)">{rows.map(s => <SettingRow key={s.Key} setting={s} />)}</div></Card>
            )
            return (
              <TabsContent key={g.id} value={g.id} className="space-y-4 pt-4">
                {g.id === 'mail' ? (
                  <div className="grid grid-cols-1 items-start gap-4 @[1400px]/page:grid-cols-2">
                    {smtpCard}
                    <div className="space-y-4"><MailTemplateCard purpose="register_code" /><MailTemplateCard purpose="reset_code" /><MailTemplateCard purpose="balance_warning" /><MailTemplateCard purpose="subscription_renewal_failed" /><MailChannelTestCard /></div>
                  </div>
                ) : g.id === 'customPages' ? (
                  <CustomPagesEditor value={byKey.get('custom_pages')?.Value ?? ''} />
                ) : g.id === 'captcha' ? (
                  <CaptchaEditor value={byKey.get('captcha')?.Value ?? ''} />
                ) : smtpCard}
              </TabsContent>
            )
          })}
          {others.length > 0 && <Card><CardHeader><CardTitle>{t('settings.otherTitle')}</CardTitle><CardDescription>{t('settings.otherDesc')}</CardDescription></CardHeader><div className="px-(--card-spacing)">{others.map(s => <SettingRow key={s.Key} setting={s} />)}</div></Card>}
        </Tabs>
      )}
    </motion.div>
  )
}
