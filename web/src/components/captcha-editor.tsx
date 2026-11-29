// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 设置页 captcha tab 的正文（spec §2.8）：**专用**编辑器，不是 SettingRow——值是一整条
// JSON（provider + 两个凭据 + 五面开关），单行 Input 会把结构吃掉（本仓刚因单行控件吃掉
// PEM 换行踩过）。形状照 custom-pages-editor.tsx：本地草稿 + 整包保存 + 自己写缓存。
//
// 保存语义：`settings.tsx` 的 invalidateQueries 在 **SettingRow.onSuccess 内**，专用编辑器
// 不会继承——必须自己 setQueryData(['settings']) + 定向失效 CAPTCHA_QUERY_KEY，否则管理员
// 保存后未登录页仍读旧配置（要等下一次刷新才生效）。
//
// 总开关用**两个按钮** + 三态文案（masterState），不用单个 Switch：显示 AnyPage() 会
// 「点一下关掉全部」，显示 AllPages() 又会在只开一面时显示「关」= 安全错觉。
import { useMemo, useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import { api } from '@/App'
import { CAPTCHA_PROVIDERS } from '@/components/captcha'
import { CAPTCHA_PURPOSES, masterState, type CaptchaPurpose } from '@/lib/captcha-visibility'
import { CAPTCHA_QUERY_KEY } from '@/lib/use-captcha-config'
import { Button } from '@/components/ui/button'
import { Card, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Switch } from '@/components/ui/switch'
import { toast } from '@/components/ui/toast'

// 设置键（settings 表里的一行，值 = JSON 字符串）。
const SETTING_KEY = 'captcha'

// 与服务端 domain.CaptchaConfig 同形。写面校验在服务端（AnyPage() 时 provider 必须已注册、
// sitekey/secret 非空，否则 400 且 body 带字段名）——这里不做第二套判定。
interface CaptchaDraft {
  provider: string
  sitekey: string
  secret_key: string
  pages: Record<CaptchaPurpose, boolean>
}

const emptyPages = (): Record<CaptchaPurpose, boolean> => ({
  register: false,
  register_code: false,
  login: false,
  forgot_password: false,
  reset_password: false,
})

// 读面宽松（与 domain.ParseCaptchaConfig 同口径）：空值/坏 JSON ⇒ 全关缺省，不让编辑器
// 空白炸掉。逐字段**显式**读取：未知字段不会从草稿里"漏"回线上。
function parseDraft(raw: string): CaptchaDraft {
  const fallback: CaptchaDraft = { provider: CAPTCHA_PROVIDERS[0], sitekey: '', secret_key: '', pages: emptyPages() }
  if (!raw) return fallback
  let parsed: unknown
  try {
    parsed = JSON.parse(raw)
  } catch {
    return fallback
  }
  if (parsed === null || typeof parsed !== 'object') return fallback
  const v = parsed as { provider?: unknown; sitekey?: unknown; secret_key?: unknown; pages?: Record<string, unknown> }
  const p = v.pages ?? {}
  return {
    provider: typeof v.provider === 'string' ? v.provider : fallback.provider,
    sitekey: typeof v.sitekey === 'string' ? v.sitekey : '',
    secret_key: typeof v.secret_key === 'string' ? v.secret_key : '',
    pages: {
      register: p.register === true,
      register_code: p.register_code === true,
      login: p.login === true,
      forgot_password: p.forgot_password === true,
      reset_password: p.reset_password === true,
    },
  }
}

// 显式列字段（不 spread 回环）：键序稳定 = 与服务端 Marshal 的形态一致，DB diff 里不会出现
// 无意义的键重排；也保证草稿里可能混入的未知字段不会被写回。
function serializeDraft(d: CaptchaDraft): string {
  return JSON.stringify({
    provider: d.provider,
    sitekey: d.sitekey,
    secret_key: d.secret_key,
    pages: {
      register: d.pages.register,
      register_code: d.pages.register_code,
      login: d.pages.login,
      forgot_password: d.pages.forgot_password,
      reset_password: d.pages.reset_password,
    },
  })
}

export function CaptchaEditor({ value }: { value: string }) {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const [draft, setDraft] = useState<CaptchaDraft>(() => parseDraft(value))
  // 外部值变化（首次挂载 / 保存成功回填）时重建草稿：用「渲染期调整」而不是 effect
  // （effect 里的同步 setState 会多跑一轮渲染）。保存失败不会改 value，草稿不会被冲掉。
  const [syncedValue, setSyncedValue] = useState(value)
  if (syncedValue !== value) {
    setSyncedValue(value)
    setDraft(parseDraft(value))
  }

  const save = useMutation({
    mutationFn: () => api.updateSetting({ key: SETTING_KEY, value: serializeDraft(draft) }),
    onSuccess: all => {
      // updateSetting 本就回全量设置：先写缓存，再**定向**失效公开配置（未登录页下次挂载
      // 即拿到新值；不得用 ['user'] 整前缀，会命中开关缓存）。
      qc.setQueryData(['settings'], all)
      void qc.invalidateQueries({ queryKey: CAPTCHA_QUERY_KEY })
      toast.add({ title: t('settings.saved'), type: 'success' })
    },
    onError: (e: Error) => toast.add({ title: e.message, type: 'error' }),
  })

  const pending = save.isPending
  const state = masterState(draft)
  const providerItems = useMemo(() => {
    const items: Record<string, string> = {}
    for (const p of CAPTCHA_PROVIDERS) items[p] = p
    // 服务端配了本构建不认识的 provider（升级/回滚混跑）时也列出来——否则 Select 没有匹配项
    // 会显示空白，管理员看不出线上到底配的是什么。
    if (draft.provider && !(draft.provider in items)) items[draft.provider] = draft.provider
    return items
  }, [draft.provider])

  const setPage = (p: CaptchaPurpose, on: boolean) => setDraft(d => ({ ...d, pages: { ...d.pages, [p]: on } }))
  const setAllPages = (on: boolean) =>
    setDraft(d => ({ ...d, pages: Object.fromEntries(CAPTCHA_PURPOSES.map(p => [p, on])) as Record<CaptchaPurpose, boolean> }))

  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('settings.captcha.title')}</CardTitle>
        <CardDescription>{t('settings.captcha.desc')}</CardDescription>
      </CardHeader>
      <div className="space-y-4 px-(--card-spacing) pb-(--card-spacing)">
        <div className="flex flex-wrap items-center gap-2">
          <Button variant="outline" size="sm" onClick={() => setAllPages(true)} disabled={pending || state === 'all'}>
            {t('settings.captcha.enableAll')}
          </Button>
          <Button variant="outline" size="sm" onClick={() => setAllPages(false)} disabled={pending || state === 'none'}>
            {t('settings.captcha.disableAll')}
          </Button>
          <span className="text-xs text-muted-foreground">{t(`settings.captcha.state.${state}`)}</span>
        </div>

        <div className="space-y-2">
          {CAPTCHA_PURPOSES.map(p => (
            <div key={p} className="flex items-center gap-2">
              <Switch
                id={`captcha-page-${p}`}
                checked={draft.pages[p]}
                onCheckedChange={c => setPage(p, c)}
                disabled={pending}
                aria-label={t(`settings.captcha.pages.${p}`)}
              />
              <Label htmlFor={`captcha-page-${p}`} className="text-sm">{t(`settings.captcha.pages.${p}`)}</Label>
              <code className="font-mono text-xs text-muted-foreground">{p}</code>
            </div>
          ))}
        </div>

        <div className="grid grid-cols-1 gap-3 lg:grid-cols-2">
          <div className="space-y-1">
            <Label htmlFor="captcha-provider" className="text-sm">{t('settings.captcha.provider')}</Label>
            <Select items={providerItems} value={draft.provider} onValueChange={v => setDraft(d => ({ ...d, provider: v }))} disabled={pending}>
              <SelectTrigger id="captcha-provider" className="w-full max-w-full lg:w-56 bg-black/[0.04] border-black/10 dark:bg-black/20 dark:border-white/10">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {Object.keys(providerItems).map(p => (
                  <SelectItem key={p} value={p} label={providerItems[p]}>{providerItems[p]}</SelectItem>
                ))}
              </SelectContent>
            </Select>
            <p className="text-xs text-muted-foreground">{t('settings.captcha.providerHint')}</p>
          </div>
          <div className="space-y-1">
            <Label htmlFor="captcha-sitekey" className="text-sm">{t('settings.captcha.sitekey')}</Label>
            <Input
              id="captcha-sitekey"
              value={draft.sitekey}
              onChange={e => setDraft(d => ({ ...d, sitekey: e.target.value }))}
              disabled={pending}
              className="bg-black/[0.04] font-mono text-xs dark:bg-black/20"
            />
          </div>
          <div className="space-y-1">
            <Label htmlFor="captcha-secret" className="text-sm">{t('settings.captcha.secretKey')}</Label>
            <Input
              id="captcha-secret"
              type="password"
              value={draft.secret_key}
              onChange={e => setDraft(d => ({ ...d, secret_key: e.target.value }))}
              disabled={pending}
              className="bg-black/[0.04] font-mono text-xs dark:bg-black/20"
            />
            <p className="text-xs text-muted-foreground">{t('settings.captcha.secretHint')}</p>
          </div>
        </div>

        <Button onClick={() => save.mutate()} disabled={pending}>
          {pending ? t('settings.captcha.saving') : t('settings.captcha.save')}
        </Button>
      </div>
    </Card>
  )
}
