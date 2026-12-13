// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { useEffect, useMemo, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { motion } from 'framer-motion'
import { Boxes, Pencil, Plus, Settings2, Trash2, X } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import type { TFunction } from 'i18next'
import { api } from '@/App'
import { ApiError, ApiUnauthorized } from '@/lib/api/client'
import type { components } from '@/lib/api/schema'
import {
  CUSTOM_PATH_FIELDS,
  assertRequestPatchSafe,
  emptyRequestPatchForm,
  extEchoBlocked as echoBlocked,
  extFormFields,
  extWriteBody,
  extWriteConfirm,
  findUnsafeIntegerPaths,
  isCodexCredentialType as isCodexCredential,
  requestPatchFromForm,
  requestPatchUnsafeIntegerPathsFromForm,
  saveTargetID,
  shouldSyncEcho,
  type FormatPatchForm,
  type PatchHeaderRow,
  type PatchSetRow,
  type RequestPatchForm,
  type TemplateRequestPatch,
} from '@/lib/template-extensions'
import { isSIWCCredentialType } from '@/lib/siwc-login'
import { BatchBar } from '@/components/batch-bar'
import { commaList, formatDateTime, truncate } from '@/components/fmt'
import { ModelListInput } from '@/components/model-list-input'
import type { ModelFieldTarget } from '@/components/upstream-models-dialog'
import { ListToolbar } from '@/components/list-toolbar'
import { Pagination } from '@/components/pagination'
import { SortableHeader, type SortOrder } from '@/components/sortable-header'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Checkbox } from '@/components/ui/checkbox'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Switch } from '@/components/ui/switch'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { toast } from '@/components/ui/toast'

type Template = components['schemas']['Template']
type TemplateCreate = components['schemas']['TemplateCreate']
type TemplatePatch = components['schemas']['TemplatePatch']
type TemplateExt = components['schemas']['TemplateExt']
// 模板格式联合 = API SupportedFormats 元素类型（扩展后为 4 值含 openai-responses-ws；
// 不用 RequestFormat 别名——usage 侧枚举保持 3 值，模板格式与其已分化）。
type TemplateFormat = components['schemas']['Template']['SupportedFormats'][number]
type TemplateCredentialType = NonNullable<Template['CredentialType']>

const FORMAT_LABELS: Record<TemplateFormat, string> = {
  'openai-chat': 'OpenAI Chat',
  'openai-responses': 'OpenAI Responses',
  'openai-responses-ws': 'OpenAI Responses (WS)',
  'openai-images': 'OpenAI Images',
  'openai-search': 'OpenAI Search (/v1/alpha/search)',
  anthropic: 'Anthropic',
  gemini: 'Gemini (/v1beta/models)',
}
const FORMATS = Object.keys(FORMAT_LABELS) as TemplateFormat[]

// 凭据类型（模板级：一个模板 = 一种号池，账号继承）
const CREDENTIAL_TYPES: TemplateCredentialType[] = ['api_key', 'responses-special', 'codex-oauth', 'codex-pat', 'bps', 'siwc', 'custom']
// Type-specific SDK formats. BPS deliberately excludes Images/Search: its login
// and data plane are Responses HTTP/WS only in this UI contract.
const ECO_CREDENTIAL_TYPES: TemplateCredentialType[] = ['responses-special', 'codex-oauth', 'codex-pat']
const ECO_FORMATS: TemplateFormat[] = ['openai-responses', 'openai-responses-ws', 'openai-images', 'openai-search']
const BPS_FORMATS: TemplateFormat[] = ['openai-responses', 'openai-responses-ws']
const isBPSCredential = (credentialType?: string | null): credentialType is 'bps' => credentialType === 'bps'
// SIWC（Sign in with ChatGPT）与 BPS 同款白名单（后端 domain.allowedFormats 的 siwc 行：
// Responses HTTP/WS 两支）；跑在 OpenAI 平台面固定端点，账号只能由 SIWC 登录创建
// （credential_type 是 loginOnly 类型 ⇒ 通用创建面 400）。
const SIWC_FORMATS: TemplateFormat[] = ['openai-responses', 'openai-responses-ws']
const isSIWCCredential = (credentialType?: string | null): boolean => isSIWCCredentialType(credentialType)
// 有 template_ext 行的类型（后端 ValidTemplateExt）：api_key 没有 ext 行，其余都有。
// 扩展配置按钮与主表单链式写都用它——BPS 也要能打开弹窗配置出站传输。
const hasTemplateExt = (credentialType?: string | null): boolean => credentialType != null && credentialType !== 'api_key'

// 路径键 / 门禁 / 写面 body 组装在 lib/template-extensions.ts（纯函数，node --test 覆盖）
const CREDENTIAL_BADGE_STYLES: Partial<Record<TemplateCredentialType, string>> = {
  'responses-special': 'bg-violet-500/10 text-violet-600 dark:bg-violet-400/10 dark:text-violet-400',
  'codex-oauth': 'bg-sky-500/10 text-sky-600 dark:bg-sky-400/10 dark:text-sky-400',
  'codex-pat': 'bg-amber-500/10 text-amber-600 dark:bg-amber-400/10 dark:text-amber-400',
  bps: 'bg-emerald-500/10 text-emerald-600 dark:bg-emerald-400/10 dark:text-emerald-400',
  // SIWC 与 BPS 同为「登录型」凭据（loginOnly），但视觉上必须能分开：
  // 两者的账号都来自登录流程，看错模板 = 选错号池。
  siwc: 'bg-rose-500/10 text-rose-600 dark:bg-rose-400/10 dark:text-rose-400',
}

type MappingMode = components['schemas']['ModelMappingEntry']['mode']
type BatchMappingMode = 'unchanged' | 'replace'
type ModelMappingEntry = components['schemas']['ModelMappingEntry']

function isMappingMode(v: string): v is MappingMode {
  return v === 'explicit' || v === 'implicit'
}
function isBatchMappingMode(v: string): v is BatchMappingMode {
  return v === 'unchanged' || v === 'replace'
}
function isModelMappingEntry(v: unknown): v is ModelMappingEntry {
  if (!v || typeof v !== 'object') return false
  const o = v as Record<string, unknown>
  return typeof o['mapped_model'] === 'string' && typeof o['mode'] === 'string' && isMappingMode(o['mode'] as string)
}

// —— 多格式表单状态（supported_formats/format_models；default_format/model_formats 已废弃） ——
interface FormatRow {
  format: TemplateFormat
  modelsText: string
}
interface MappingRow {
  alias: string
  mapped_model: string
  mode: MappingMode
}
interface FormState {
  name: string
  base_url: string
  credential_type: string // '' = 未指定（创建时后端兜底 api_key）
  supported_formats: TemplateFormat[]
  modelsText: string
  format_models: FormatRow[]
  model_mapping: MappingRow[]
  // 模板级图像 tool 剥离（生态类型；false = 未配置 = 关闭——保存时链式写 ext）
  strip_image_tools: boolean
  // custom 专用逐格式路径（键 → 路径；空串/缺键 = 用默认端点）
  upstream_paths: Record<string, string>
  // custom 专用出站请求修饰（request_patch）的行编辑器状态：全局头 + 7 格式层
  // （头/body set/delete）。回显经 extFormFields 深拷贝填充；保存时转 wire 上送。
  request_patch: RequestPatchForm
  // 回显时检测到的**不安全整数路径**（>2^53-1 的 JSON 整数）：GET 响应经
  // JSON.parse 已经被四舍五入，原值不可能从 web 复原。非空即锁定保存，提示改用
  // admin API（评审 momus I-1）。保存前还会按表单当前内容重算一次（用户改安全值/
  // 删行后必须放行）。
  requestPatchUnsafePaths: string[]
  // codex 出站传输（"" = 未配置 = 默认 http；"http" / "ws"）——编辑态经 ext 回显填充，
  // 保存时链式写 ext。表单里不提供修改入口（改它在「扩展配置」弹窗，需 409 确认流）。
  codex_responses_transport: string
}

const emptyForm = (): FormState => ({
  name: '',
  base_url: '',
  credential_type: '',
  supported_formats: [],
  modelsText: '',
  format_models: [],
  model_mapping: [],
  strip_image_tools: false,
  upstream_paths: {},
  request_patch: emptyRequestPatchForm(),
  requestPatchUnsafePaths: [],
  codex_responses_transport: '',
})

function toForm(t: Template): FormState {
  const ct = t.CredentialType ?? ''
  return {
    name: t.Name ?? '',
    base_url: isCodexCredential(ct) || isBPSCredential(ct) || isSIWCCredential(ct) ? '' : (t.BaseURL ?? ''),
    credential_type: ct,
    supported_formats: [...(t.SupportedFormats ?? [])],
    modelsText: (t.Models ?? []).join(', '),
    format_models: Object.entries(t.FormatModels ?? {}).map(([format, models]) => ({
      format: format as TemplateFormat,
      modelsText: (models ?? []).join(', '),
    })),
    model_mapping: Object.entries(t.ModelMapping ?? {}).map(([alias, entry]) => ({
      alias,
      mapped_model: entry.mapped_model,
      mode: entry.mode,
    })),
    // 编辑回显经 GET /templates/{id}/ext 拉取填充（见 dialog 挂载 effect）
    strip_image_tools: false,
    upstream_paths: {},
    request_patch: emptyRequestPatchForm(),
    requestPatchUnsafePaths: [],
    codex_responses_transport: '',
  }
}

const splitList = (s: string) => s.split(',').map(x => x.trim()).filter(Boolean)

function formatModelsOf(f: FormState): Record<string, string[]> {
  const out: Record<string, string[]> = {}
  for (const r of f.format_models) {
    const models = splitList(r.modelsText)
    if (r.format && models.length) out[r.format] = models
  }
  return out
}

function mappingOf(rows: MappingRow[]): Record<string, ModelMappingEntry> {
  const out: Record<string, ModelMappingEntry> = {}
  for (const r of rows) {
    const alias = r.alias.trim()
    const target = r.mapped_model.trim()
    out[alias] = { mapped_model: target, mode: r.mode }
  }
  return out
}

function validateMappingRows(rows: MappingRow[], tr: TFunction): string | null {
  const seen = new Set<string>()
  for (const r of rows) {
    const aliasTrim = r.alias.trim()
    const targetTrim = r.mapped_model.trim()
    if (!aliasTrim || !targetTrim) return tr('templates.modelMappingValidation.incomplete')
    if (r.alias !== aliasTrim || r.mapped_model !== targetTrim) return tr('templates.modelMappingValidation.whitespace')
    if (seen.has(aliasTrim)) return tr('templates.modelMappingValidation.duplicate', { alias: aliasTrim })
    seen.add(aliasTrim)
    if (r.mode !== 'explicit' && r.mode !== 'implicit') return tr('templates.modelMappingValidation.incomplete')
  }
  return null
}

function toBody(f: FormState): TemplateCreate {
  const format_models = formatModelsOf(f)
  const model_mapping = mappingOf(f.model_mapping)
  const ct = (f.credential_type || 'api_key') as string
  return {
    name: f.name.trim(),
    base_url: isCodexCredential(ct) || isBPSCredential(ct) || isSIWCCredential(ct) ? '' : f.base_url.trim(),
    credential_type: ct as TemplateCreate['credential_type'],
    supported_formats: f.supported_formats,
    models: splitList(f.modelsText),
    format_models: Object.keys(format_models).length ? format_models : undefined,
    model_mapping,
  }
}

// 批量更新：仅包含已填写的字段（TemplatePatch 子集）；model_mapping 由 batchMappingMode 控制
function toPatch(f: FormState, batchMappingMode: BatchMappingMode): TemplatePatch {
  const patch: TemplatePatch = {}
  if (f.name.trim()) patch.name = f.name.trim()
  if (f.base_url.trim()) patch.base_url = f.base_url.trim()
  if (f.supported_formats.length) patch.supported_formats = f.supported_formats
  const models = splitList(f.modelsText)
  if (models.length) patch.models = models
  const format_models = formatModelsOf(f)
  if (Object.keys(format_models).length) patch.format_models = format_models
  if (batchMappingMode === 'replace') {
    patch.model_mapping = mappingOf(f.model_mapping)
  }
  return patch
}

function FormatBadge({ format }: { format?: string }) {
  return <Badge variant="outline">{format ? (FORMAT_LABELS[format as TemplateFormat] ?? format) : '—'}</Badge>
}

// 凭据类型徽章：api_key 灰显；生态三类型彩色（号池走 SDK 类型化端点）
function CredentialTypeBadge({ credentialType }: { credentialType?: string }) {
  const { t } = useTranslation()
  const ct = (credentialType ?? 'api_key') as TemplateCredentialType
  const style = CREDENTIAL_BADGE_STYLES[ct]
  return style
    ? <Badge className={style}>{t(`templates.credentialType.${ct}`)}</Badge>
    : <Badge variant="outline">{t(`templates.credentialType.${ct}`)}</Badge>
}

// —— 表单区（创建/编辑与批量更新共用；batch 模式下所有字段可选） ——
function FormFields({
  form,
  setForm,
  error,
  batch = false,
  batchFixedEndpoint = false,
  batchMappingMode = 'unchanged',
  setBatchMappingMode,
  templateId,
}: {
  form: FormState
  setForm: (updater: (f: FormState) => FormState) => void
  error?: string | null
  batch?: boolean // 批量更新隐藏凭据类型（TemplatePatch 不支持类型变更）
  batchFixedEndpoint?: boolean
  batchMappingMode?: BatchMappingMode
  setBatchMappingMode?: (v: BatchMappingMode) => void
  // 编辑态模板 id（新建态与批量态为 undefined）：上游模型目录的「已存账号」来源要用它
  // 选该模板下已保存密钥的账号。取的是「表单对应的模板行」——链式写 ext 失败时行已落库，
  // 所以是 editing.ID 与 pendingTemplateID 的合并（见 saveTargetID）。
  templateId?: number
}) {
  const { t } = useTranslation()

  // 模型字段的实际凭据类型：表单未选时后端兜底 api_key（与 toBody 同一判据），
  // 否则「先建 api_key 模板、忘了点类型」会让上游入口凭空消失。
  const effectiveCt = form.credential_type || 'api_key'
  // 上游目录对话框可写入的目标：models + 每个 format_models 行（mapped_model 是单值，
  // 不在目标集里）。
  const modelTargets: ModelFieldTarget[] = [
    { id: 'models', label: t('templates.modelsLabel'), value: form.modelsText },
    ...form.format_models.map((r, i) => ({
      id: `format:${i}`,
      label: `${FORMAT_LABELS[r.format] ?? r.format} · ${t('templates.formatModelsLabel')}`,
      value: r.modelsText,
    })),
  ]
  // 对话框可以写到别的字段：一次把整个上游目录同时填进 models 与某一格式行。
  const writeModelTarget = (targetId: string, nextText: string) => {
    if (targetId === 'models') {
      setForm(f => ({ ...f, modelsText: nextText }))
      return
    }
    const rowIndex = Number(targetId.slice('format:'.length))
    if (Number.isInteger(rowIndex)) setFormatRow(rowIndex, { modelsText: nextText })
  }

  const toggleFormat = (f: TemplateFormat) => {
    setForm(prev => {
      const on = prev.supported_formats.includes(f)
      const supported_formats = on ? prev.supported_formats.filter(x => x !== f) : [...prev.supported_formats, f]
      // 取消勾选的格式同步移除其 format_models 行（后端要求 key ∈ supported_formats）
      const format_models = on ? prev.format_models.filter(r => r.format !== f) : prev.format_models
      return { ...prev, supported_formats, format_models }
    })
  }
  const setFormatRow = (i: number, patch: Partial<FormatRow>) =>
    setForm(f => ({ ...f, format_models: f.format_models.map((r, j) => (j === i ? { ...r, ...patch } : r)) }))
  const removeFormatRow = (i: number) =>
    setForm(f => ({ ...f, format_models: f.format_models.filter((_, j) => j !== i) }))
  const addFormatRow = () =>
    setForm(f => ({
      ...f,
      format_models: [...f.format_models, { format: f.supported_formats[0] ?? 'openai-chat', modelsText: '' }],
    }))
  const setMappingRow = (i: number, patch: Partial<MappingRow>) =>
    setForm(f => ({ ...f, model_mapping: f.model_mapping.map((r, j) => (j === i ? { ...r, ...patch } : r)) }))
  const removeMappingRow = (i: number) =>
    setForm(f => ({ ...f, model_mapping: f.model_mapping.filter((_, j) => j !== i) }))
  const addMappingRow = () => setForm(f => ({ ...f, model_mapping: [...f.model_mapping, { alias: '', mapped_model: '', mode: 'explicit' }] }))

  // —— custom 出站请求修饰（request_patch）行编辑器 ——
  // 行状态与 wire 形状的转换在 lib（requestPatchFromForm/requestPatchToForm）；
  // 这里只做不可变更新，保证「空行可增删、保存时才丢弃空行」。
  const patchFormat = (key: string): FormatPatchForm =>
    form.request_patch.formats[key] ?? { headers: [], set: [], delete: [] }
  const updateFormatPatch = (key: string, update: (layer: FormatPatchForm) => FormatPatchForm) =>
    setForm(f => ({
      ...f,
      request_patch: {
        ...f.request_patch,
        formats: {
          ...f.request_patch.formats,
          [key]: update(f.request_patch.formats[key] ?? { headers: [], set: [], delete: [] }),
        },
      },
    }))
  const setPatchHeader = (i: number, patch: Partial<PatchHeaderRow>) =>
    setForm(f => ({
      ...f,
      request_patch: {
        ...f.request_patch,
        headers: f.request_patch.headers.map((r, j) => (j === i ? { ...r, ...patch } : r)),
      },
    }))
  const removePatchHeader = (i: number) =>
    setForm(f => ({
      ...f,
      request_patch: { ...f.request_patch, headers: f.request_patch.headers.filter((_, j) => j !== i) },
    }))
  const addPatchHeader = () =>
    setForm(f => ({
      ...f,
      request_patch: { ...f.request_patch, headers: [...f.request_patch.headers, { name: '', value: '' }] },
    }))
  const setFormatHeader = (key: string, i: number, patch: Partial<PatchHeaderRow>) =>
    updateFormatPatch(key, l => ({ ...l, headers: l.headers.map((r, j) => (j === i ? { ...r, ...patch } : r)) }))
  const removeFormatHeader = (key: string, i: number) =>
    updateFormatPatch(key, l => ({ ...l, headers: l.headers.filter((_, j) => j !== i) }))
  const addFormatHeader = (key: string) =>
    updateFormatPatch(key, l => ({ ...l, headers: [...l.headers, { name: '', value: '' }] }))
  const setSetRow = (key: string, i: number, patch: Partial<PatchSetRow>) =>
    updateFormatPatch(key, l => ({ ...l, set: l.set.map((r, j) => (j === i ? { ...r, ...patch } : r)) }))
  const removeSetRow = (key: string, i: number) =>
    updateFormatPatch(key, l => ({ ...l, set: l.set.filter((_, j) => j !== i) }))
  const addSetRow = (key: string) =>
    updateFormatPatch(key, l => ({ ...l, set: [...l.set, { path: '', value: '' }] }))
  const setDeleteRow = (key: string, i: number, path: string) =>
    updateFormatPatch(key, l => ({ ...l, delete: l.delete.map((p, j) => (j === i ? path : p)) }))
  const removeDeleteRow = (key: string, i: number) =>
    updateFormatPatch(key, l => ({ ...l, delete: l.delete.filter((_, j) => j !== i) }))
  const addDeleteRow = (key: string) => updateFormatPatch(key, l => ({ ...l, delete: [...l.delete, ''] }))

  // 格式行下拉选项 = 已选 supported_formats
  const formatOptions: Record<string, string> = {}
  for (const f of form.supported_formats) formatOptions[f] = FORMAT_LABELS[f]

  return (
    <div className="space-y-3">
      <div className="space-y-1.5">
        <Label htmlFor="tpl-name">{t('templates.nameLabel')}</Label>
        <Input
          id="tpl-name"
          value={form.name}
          placeholder={t('templates.namePlaceholder')}
          onChange={e => setForm(f => ({ ...f, name: e.target.value }))}
        />
      </div>
      {batch ? (
        batchFixedEndpoint ? (
          <p className="text-xs text-muted-foreground">{t('templates.batchBaseUrlFixedDisabled')}</p>
        ) : (
          <div className="space-y-1.5">
            <Label htmlFor="tpl-base">BaseURL</Label>
            <Input
              id="tpl-base"
              value={form.base_url}
              placeholder="https://api.openai.com"
              onChange={e => setForm(f => ({ ...f, base_url: e.target.value }))}
            />
            <p className="text-xs text-muted-foreground">{t('templates.baseUrlOptional')}</p>
          </div>
        )
      ) : isCodexCredential(form.credential_type) || isBPSCredential(form.credential_type) || isSIWCCredential(form.credential_type) ? (
        <p className="text-xs text-muted-foreground">
          {isBPSCredential(form.credential_type)
            ? t('templates.baseUrlBPSHidden')
            : isSIWCCredential(form.credential_type)
              ? t('templates.baseUrlSIWCHidden')
              : t('templates.baseUrlCodexHidden')}
        </p>
      ) : (
        <div className="space-y-1.5">
          <Label htmlFor="tpl-base">BaseURL</Label>
          <Input
            id="tpl-base"
            value={form.base_url}
            placeholder="https://api.openai.com"
            onChange={e => setForm(f => ({ ...f, base_url: e.target.value }))}
          />
          <p className="text-xs text-muted-foreground">{t('templates.baseUrlOptional')}</p>
        </div>
      )}

      {/* credential_type：一个模板 = 一种号池（非 api_key 类型走 SDK 内置端点，base_url 忽略） */}
      {!batch && (
        <>
        <div className="space-y-1.5">
          <Label htmlFor="tpl-cred-type">{t('templates.credentialTypeLabel')}</Label>
          <Select
            items={Object.fromEntries(CREDENTIAL_TYPES.map(ct => [ct, t(`templates.credentialType.${ct}`)]))}
            value={form.credential_type || 'api_key'}
            onValueChange={v => setForm(f => {
              const isCodex = isCodexCredential(v)
              const isBPS = isBPSCredential(v)
              const isSIWC = isSIWCCredential(v)
              if (!isBPS && !isSIWC && !ECO_CREDENTIAL_TYPES.includes(v as TemplateCredentialType)) return { ...f, credential_type: v, base_url: f.base_url }
              const allowed = isBPS ? BPS_FORMATS : isSIWC ? SIWC_FORMATS : ECO_FORMATS
              const supported_formats = f.supported_formats.filter(x => allowed.includes(x))
              const format_models = f.format_models.filter(r => allowed.includes(r.format))
              return {
                ...f,
                credential_type: v,
                // SIWC 也跑固定端点（后端 validateTemplate 对 IsCodex() 拒绝非空
                // BaseURL ⇒ 一律清空，与 codex/bps 同款处理）。
                base_url: isCodex || isBPS || isSIWC ? '' : f.base_url,
                supported_formats: supported_formats.length ? supported_formats : [...allowed],
                format_models,
              }
            })}
          >
            <SelectTrigger id="tpl-cred-type" className="w-48"><SelectValue /></SelectTrigger>
            <SelectContent>
              {CREDENTIAL_TYPES.map(ct => (
                <SelectItem key={ct} value={ct} label={t(`templates.credentialType.${ct}`)}>{t(`templates.credentialType.${ct}`)}</SelectItem>
              ))}
            </SelectContent>
          </Select>
          {isBPSCredential(form.credential_type) ? (
            <p className="text-xs text-muted-foreground">{t('templates.bpsFormatHint')}</p>
          ) : isSIWCCredential(form.credential_type) ? (
            <p className="text-xs text-muted-foreground">{t('templates.siwcFormatHint')}</p>
          ) : ECO_CREDENTIAL_TYPES.includes(form.credential_type as TemplateCredentialType) && (
            <p className="text-xs text-muted-foreground">{t('templates.ecoFormatHint')}</p>
          )}
        </div>
        {/* 模板级图像 tool 剥离（生态类型；与行操作「扩展配置」弹窗同一数据源——
            此处表单内直配，保存时链式写 ext。开关两态：false = 未配置 = 关闭，
            与 null 语义等价（后端 nullable 仅区分「未配置」历史）） */}
        {ECO_CREDENTIAL_TYPES.includes(form.credential_type as TemplateCredentialType) && (
          <div className="flex items-center justify-between gap-2">
            <div className="space-y-0.5">
              <Label>{t('templates.ext.stripImageTools')}</Label>
              <p className="text-xs text-muted-foreground">{t('templates.ext.stripImageToolsHint')}</p>
            </div>
            <Switch
              checked={form.strip_image_tools === true}
              onCheckedChange={c => setForm(f => ({ ...f, strip_image_tools: c }))}
              aria-label={t('templates.ext.stripImageTools')}
            />
          </div>
        )}
        {form.credential_type === 'custom' && (
          <div className="space-y-3">
            <div className="space-y-2 rounded-md border p-3">
              <div className="space-y-0.5">
                <Label>{t('templates.ext.customPaths')}</Label>
                <p className="text-xs text-muted-foreground">{t('templates.ext.customPathsHint')}</p>
              </div>
              {CUSTOM_PATH_FIELDS.map(f => (
                <div key={f.key} className="grid grid-cols-[15rem_1fr] items-center gap-2">
                  <code className="text-xs text-muted-foreground">{f.key}</code>
                  <Input
                    value={form.upstream_paths[f.key] ?? ''}
                    placeholder={f.placeholder}
                    onChange={e => setForm(prev => ({
                      ...prev,
                      upstream_paths: { ...prev.upstream_paths, [f.key]: e.target.value },
                    }))}
                  />
                </div>
              ))}
            </div>
            {/* 出站请求修饰（request_patch）：客户端只做 JSON 语法与空值提示，
                服务端是唯一权威。值可为密钥、可含 {api_key} 占位符——GET 原样回显，
                这不是密钥保险箱，仅管理面可见。 */}
            <div className="space-y-3 rounded-md border p-3">
              <div className="space-y-0.5">
                <Label>{t('templates.ext.requestPatch')}</Label>
                <p className="text-xs text-muted-foreground">{t('templates.ext.requestPatchHint')}</p>
                <p className="text-xs text-muted-foreground">{t('templates.ext.requestPatchSecretHint')}</p>
                <p className="text-xs text-muted-foreground">{t('templates.ext.requestPatchNumericHint')}</p>
              </div>
              {form.requestPatchUnsafePaths.length > 0 && (
                <div role="alert" className="space-y-1 rounded-md border border-destructive/50 bg-destructive/10 p-2 text-destructive">
                  <p className="text-sm font-medium">{t('templates.ext.requestPatchUnsafeTitle')}</p>
                  <p className="text-xs">{t('templates.ext.requestPatchUnsafeDesc', { paths: form.requestPatchUnsafePaths.join(', ') })}</p>
                  <p className="text-xs">{t('templates.ext.requestPatchUnsafeAdminApi')}</p>
                  <p className="text-xs">{t('templates.ext.requestPatchUnsafeJsonb')}</p>
                </div>
              )}
              <div className="space-y-1.5">
                <Label className="text-xs">{t('templates.ext.requestPatchHeaders')}</Label>
                <p className="text-xs text-muted-foreground">{t('templates.ext.requestPatchHeadersHint')}</p>
                {form.request_patch.headers.map((row, i) => (
                  <div key={i} className="grid grid-cols-[1fr_1fr_auto] items-center gap-2">
                    <Input
                      value={row.name}
                      placeholder={t('templates.ext.requestPatchHeaderName')}
                      onChange={e => setPatchHeader(i, { name: e.target.value })}
                    />
                    <Input
                      value={row.value}
                      placeholder={t('templates.ext.requestPatchHeaderValue')}
                      onChange={e => setPatchHeader(i, { value: e.target.value })}
                    />
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon-sm"
                      aria-label={t('templates.ext.requestPatchRemoveRow')}
                      onClick={() => removePatchHeader(i)}
                    >
                      <X />
                    </Button>
                  </div>
                ))}
                <Button type="button" size="sm" variant="outline" onClick={addPatchHeader}>
                  <Plus />{t('templates.ext.requestPatchAddHeader')}
                </Button>
              </div>
              <div className="space-y-1.5">
                <Label className="text-xs">{t('templates.ext.requestPatchFormats')}</Label>
                <p className="text-xs text-muted-foreground">{t('templates.ext.requestPatchFormatHint')}</p>
                {CUSTOM_PATH_FIELDS.map(f => {
                  const layer = patchFormat(f.key)
                  const count = layer.headers.length + layer.set.length + layer.delete.length
                  return (
                    <details key={f.key} className="rounded-md border">
                      <summary className="cursor-pointer px-2 py-1 text-xs">
                        <code>{f.key}</code>
                        {count > 0 && <span className="ml-2 text-muted-foreground">({count})</span>}
                      </summary>
                      <div className="space-y-3 border-t p-2">
                        <div className="space-y-1.5">
                          <Label className="text-xs">{t('templates.ext.requestPatchHeaders')}</Label>
                          {layer.headers.map((row, i) => (
                            <div key={i} className="grid grid-cols-[1fr_1fr_auto] items-center gap-2">
                              <Input
                                value={row.name}
                                placeholder={t('templates.ext.requestPatchHeaderName')}
                                onChange={e => setFormatHeader(f.key, i, { name: e.target.value })}
                              />
                              <Input
                                value={row.value}
                                placeholder={t('templates.ext.requestPatchHeaderValue')}
                                onChange={e => setFormatHeader(f.key, i, { value: e.target.value })}
                              />
                              <Button
                                type="button"
                                variant="ghost"
                                size="icon-sm"
                                aria-label={t('templates.ext.requestPatchRemoveRow')}
                                onClick={() => removeFormatHeader(f.key, i)}
                              >
                                <X />
                              </Button>
                            </div>
                          ))}
                          <Button type="button" size="sm" variant="outline" onClick={() => addFormatHeader(f.key)}>
                            <Plus />{t('templates.ext.requestPatchAddHeader')}
                          </Button>
                        </div>
                        <div className="space-y-1.5">
                          <Label className="text-xs">{t('templates.ext.requestPatchSet')}</Label>
                          <p className="text-xs text-muted-foreground">{t('templates.ext.requestPatchPathHint')}</p>
                          {layer.set.map((row, i) => (
                            <div key={i} className="grid grid-cols-[1fr_1fr_auto] items-center gap-2">
                              <Input
                                value={row.path}
                                placeholder={t('templates.ext.requestPatchSetPath')}
                                onChange={e => setSetRow(f.key, i, { path: e.target.value })}
                              />
                              <Input
                                value={row.value}
                                placeholder={t('templates.ext.requestPatchSetValue')}
                                onChange={e => setSetRow(f.key, i, { value: e.target.value })}
                              />
                              <Button
                                type="button"
                                variant="ghost"
                                size="icon-sm"
                                aria-label={t('templates.ext.requestPatchRemoveRow')}
                                onClick={() => removeSetRow(f.key, i)}
                              >
                                <X />
                              </Button>
                            </div>
                          ))}
                          <Button type="button" size="sm" variant="outline" onClick={() => addSetRow(f.key)}>
                            <Plus />{t('templates.ext.requestPatchAddSet')}
                          </Button>
                        </div>
                        <div className="space-y-1.5">
                          <Label className="text-xs">{t('templates.ext.requestPatchDelete')}</Label>
                          {layer.delete.map((path, i) => (
                            <div key={i} className="grid grid-cols-[1fr_auto] items-center gap-2">
                              <Input
                                value={path}
                                placeholder={t('templates.ext.requestPatchDeletePath')}
                                onChange={e => setDeleteRow(f.key, i, e.target.value)}
                              />
                              <Button
                                type="button"
                                variant="ghost"
                                size="icon-sm"
                                aria-label={t('templates.ext.requestPatchRemoveRow')}
                                onClick={() => removeDeleteRow(f.key, i)}
                              >
                                <X />
                              </Button>
                            </div>
                          ))}
                          <Button type="button" size="sm" variant="outline" onClick={() => addDeleteRow(f.key)}>
                            <Plus />{t('templates.ext.requestPatchAddDelete')}
                          </Button>
                        </div>
                      </div>
                    </details>
                  )
                })}
              </div>
            </div>
          </div>
        )}
        </>
      )}

      {/* supported_formats：chips 多选（非空校验）；生态类型只显示白名单格式（resp / resp-ws / images / search） */}
      <div className="space-y-1.5">
        <Label>{t('templates.supportedFormatsLabel')}</Label>
        <div className="flex flex-wrap gap-1.5">
          {(isBPSCredential(form.credential_type) ? BPS_FORMATS : isSIWCCredential(form.credential_type) ? SIWC_FORMATS : ECO_CREDENTIAL_TYPES.includes(form.credential_type as TemplateCredentialType) ? ECO_FORMATS : FORMATS).map(f => {
            const on = form.supported_formats.includes(f)
            return (
              <Button
                key={f}
                type="button"
                size="sm"
                variant={on ? 'default' : 'outline'}
                aria-pressed={on}
                className={on ? 'rounded-full' : 'rounded-full border-muted-foreground/30'}
                onClick={() => toggleFormat(f)}
              >
                {FORMAT_LABELS[f]}
              </Button>
            )
          })}
        </div>
        {error && <p className="text-sm text-destructive">{error}</p>}
      </div>

      <div className="space-y-1.5">
        <Label htmlFor="tpl-models">{t('templates.modelsLabel')}</Label>
        <ModelListInput
          id="tpl-models"
          value={form.modelsText}
          onChange={next => setForm(f => ({ ...f, modelsText: next }))}
          credentialType={effectiveCt}
          templateId={templateId}
          batch={batch}
          placeholder="gpt-4o, gpt-4o-mini"
          targets={modelTargets}
          fieldId="models"
          onWriteTarget={writeModelTarget}
        />
      </div>

      {/* format_models 动态行：格式 → 模型列表（逗号分隔）；未配置的格式支持全部模型 */}
      <div className="space-y-1.5">
        <Label>{t('templates.formatModelsLabel')}</Label>
        <p className="text-xs text-muted-foreground">{t('templates.formatModelsHint')}</p>
        <div className="space-y-1.5">
          {form.format_models.map((row, i) => (
            <div key={i} className="flex items-center gap-1.5">
              <Select
                items={formatOptions}
                value={row.format}
                onValueChange={v => setFormatRow(i, { format: v as TemplateFormat })}
              >
                <SelectTrigger className="w-40"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {form.supported_formats.map(f => (
                    <SelectItem key={f} value={f} label={FORMAT_LABELS[f]}>{FORMAT_LABELS[f]}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
              <ModelListInput
                className="flex-1 space-y-1.5"
                value={row.modelsText}
                onChange={next => setFormatRow(i, { modelsText: next })}
                credentialType={effectiveCt}
                templateId={templateId}
                batch={batch}
                placeholder={t('templates.modelsListPlaceholder')}
                targets={modelTargets}
                fieldId={`format:${i}`}
                onWriteTarget={writeModelTarget}
              />
              <Button variant="ghost" size="icon-sm" title={t('templates.deleteRow')} onClick={() => removeFormatRow(i)}>
                <X />
              </Button>
            </div>
          ))}
          <Button variant="outline" size="sm" disabled={form.supported_formats.length === 0} onClick={addFormatRow}>
            <Plus /> {t('templates.addFormatRow')}
          </Button>
        </div>
      </div>

      {/* model_mapping 动态行：alias → mapped_model + mode */}
      <div className="space-y-1.5">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <Label>{t('templates.modelMappingLabel')}</Label>
          {batch && setBatchMappingMode && (
            <div className="flex flex-wrap items-center gap-1.5">
              <Label className="text-xs font-normal text-muted-foreground">{t('templates.modelMappingBatchModeLabel')}</Label>
              <Select value={batchMappingMode} items={{ unchanged: t('templates.modelMappingBatchMode.unchanged'), replace: t('templates.modelMappingBatchMode.replace') }} onValueChange={v => { if (isBatchMappingMode(v)) setBatchMappingMode(v) }}>
                <SelectTrigger className="h-7 w-32"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="unchanged" label={t('templates.modelMappingBatchMode.unchanged')}>{t('templates.modelMappingBatchMode.unchanged')}</SelectItem>
                  <SelectItem value="replace" label={t('templates.modelMappingBatchMode.replace')}>{t('templates.modelMappingBatchMode.replace')}</SelectItem>
                </SelectContent>
              </Select>
            </div>
          )}
        </div>
        {batch && batchMappingMode === 'unchanged' ? (
          <p className="text-xs text-muted-foreground">{t('templates.modelMappingBatchHint')}</p>
        ) : (
          <>
            <p className="text-xs text-muted-foreground">{batch ? t('templates.modelMappingBatchReplaceHint') : t('templates.modelMappingHint')}</p>
            <div className="space-y-1.5">
              {form.model_mapping.map((row, i) => (
                <div key={i} className="flex flex-wrap items-center gap-1.5">
                  <Input
                    className="flex-1 min-w-[110px] basis-[110px]"
                    placeholder={t('templates.clientModelPlaceholder')}
                    value={row.alias}
                    onChange={e => setMappingRow(i, { alias: e.target.value })}
                    aria-label={t('templates.clientModelPlaceholder')}
                  />
                  <span className="shrink-0 text-muted-foreground">→</span>
                  <ModelListInput
                    className="flex-1 min-w-[110px] basis-[110px] space-y-1.5"
                    single
                    value={row.mapped_model}
                    onChange={next => setMappingRow(i, { mapped_model: next })}
                    credentialType={effectiveCt}
                    templateId={templateId}
                    batch={batch}
                    placeholder={t('templates.upstreamModelPlaceholder')}
                    ariaLabel={t('templates.upstreamModelPlaceholder')}
                  />
                  <Select value={row.mode} items={{ explicit: t('templates.modelMappingMode.explicit'), implicit: t('templates.modelMappingMode.implicit') }} onValueChange={v => { if (isMappingMode(v)) setMappingRow(i, { mode: v }) }}>
                    <SelectTrigger className="w-28 shrink-0" aria-label={t('templates.modelMappingModeLabel')}><SelectValue /></SelectTrigger>
                    <SelectContent>
                      <SelectItem value="explicit" label={t('templates.modelMappingMode.explicit')}>{t('templates.modelMappingMode.explicit')}</SelectItem>
                      <SelectItem value="implicit" label={t('templates.modelMappingMode.implicit')}>{t('templates.modelMappingMode.implicit')}</SelectItem>
                    </SelectContent>
                  </Select>
                  <Button variant="ghost" size="icon-sm" title={t('templates.deleteRow')} aria-label={t('templates.deleteRow')} onClick={() => removeMappingRow(i)}>
                    <X />
                  </Button>
                </div>
              ))}
              <Button variant="outline" size="sm" onClick={addMappingRow}>
                <Plus /> {t('templates.addMapping')}
              </Button>
            </div>
          </>
        )}
      </div>
    </div>
  )
}

export default function Templates() {
  const { t: tr } = useTranslation()
  const qc = useQueryClient()

  // —— 列表状态：分页/筛选/排序 ——
  const [offset, setOffset] = useState(0)
  const [limit, setLimit] = useState(20)
  const [name, setName] = useState('')
  const [activeSort, setActiveSort] = useState<string | null>(null) // null = 无主动排序（默认 id desc）
  const [order, setOrder] = useState<SortOrder>('desc')
  const [debouncedName, setDebouncedName] = useState('')
  const [selected, setSelected] = useState<number[]>([])

  // 搜索输入防抖 300ms
  useEffect(() => {
    const timer = setTimeout(() => setDebouncedName(name), 300)
    return () => clearTimeout(timer)
  }, [name])

  const { data, isLoading, isError, error } = useQuery({
    queryKey: ['templates', { limit, offset, name: debouncedName, sort: activeSort ?? 'id', order }],
    queryFn: () => api.listTemplates({ limit, offset, name: debouncedName || undefined, sort: activeSort ?? 'id', order }),
  })
  const rows = useMemo(() => data?.rows ?? [], [data?.rows])

  // 行数据变化后清理已不存在的勾选
  useEffect(() => {
    const ids = new Set(rows.map(r => r.ID))
    setSelected(s => {
      const filtered = s.filter(id => ids.has(id))
      if (filtered.length === s.length && filtered.every((v, i) => v === s[i])) return s
      return filtered
    })
  }, [rows])

  // 筛选/排序/翻页变化 → 重置 offset 并清空选择
  const onNameChange = (v: string) => { setName(v); setOffset(0); setSelected([]) }
  // 列头三态：新列 → 降序；同列降序 → 升序；同列升序 → 取消（回默认 id desc）
  const onColumnToggle = (col: string) => {
    setOffset(0)
    setSelected([])
    if (activeSort !== col) {
      setActiveSort(col)
      setOrder('desc')
    } else if (order === 'desc') {
      setOrder('asc')
    } else {
      setActiveSort(null)
      setOrder('desc')
    }
  }
  const onOffsetChange = (o: number) => { setOffset(o); setSelected([]) }
  // 每页条数变化 → 重置 offset 并清空选择。
  const onLimitChange = (l: number) => { setLimit(l); setOffset(0); setSelected([]) }

  // —— 创建/编辑对话框 ——
  const [dialogOpen, setDialogOpen] = useState(false)
  const [editing, setEditing] = useState<Template | null>(null)
  const [form, setForm] = useState<FormState>(emptyForm())
  const [validationMsg, setValidationMsg] = useState<string | null>(null)
  // extSyncedFor 记录「表单已按哪个模板 ID 同步过 ext 回显」（custom 与 codex 保存门禁用）。
  // 门禁必须挂在表单状态上而不是查询状态上：关闭再打开同一模板时 react-query
  // 会复用同一份 data 引用（structural sharing），effect 不重跑，而 openEdit 已
  // 把 form 重置成空表——只查 isLoading 会把「刚被重置的空表单」当成已回显。
  const [extSyncedFor, setExtSyncedFor] = useState<number | null>(null)
  // pendingTemplateID 记录「表单对应的模板行已经落库、但链式写 ext 失败」的 id：
  // 此时 editing 仍为 null（新建），重试必须走 update，否则会再建一个重复模板。
  const [pendingTemplateID, setPendingTemplateID] = useState<number | null>(null)
  // SDK 固定端点类型不允许批量改写 BaseURL；stale 行 fail-closed。
  const isBatchFixedEndpoint = useMemo(() => {
    if (selected.length === 0) return false
    return selected.some(id => {
      const t = rows.find(r => r.ID === id)
      if (!t) return true
      return isCodexCredential(t.CredentialType as string) || isBPSCredential(t.CredentialType as string) || isSIWCCredential(t.CredentialType as string)
    })
  }, [selected, rows])
  useEffect(() => {
    if (isBatchFixedEndpoint && form.base_url !== '') {
      setForm(f => ({ ...f, base_url: '' }))
    }
  }, [isBatchFixedEndpoint, form.base_url])

  // —— 批量更新对话框 ——
  const [batchOpen, setBatchOpen] = useState(false)
  const [batchMappingMode, setBatchMappingMode] = useState<BatchMappingMode>('unchanged')
  const batchResolve = useRef<((r: 'cancelled' | 'submitted') => void) | null>(null)
  // —— 删除确认 ——
  const [deleting, setDeleting] = useState<Template | null>(null)

  // —— 扩展配置（生态三类型；GET 404 = 无 ext 行 → 空表单；strip_image_tools 三态：未配置/开/关） ——
  // custom 模板不在此弹窗里维护：它的 upstream_paths 属于主表单（需要 7 个格式
  // 输入框与回显门控）。本弹窗负责 strip_image_tools 与 **codex 出站传输**
  // （后者只对 codex-oauth/codex-pat 可见；入站 `openai-responses-ws` 同名不同义）。
  const [extTarget, setExtTarget] = useState<Template | null>(null)
  const [extStrip, setExtStrip] = useState<boolean | null>(null)
  // 出站传输："" = 未配置（默认 http）/ "http" / "ws"，与后端回显同一个字符串。
  const [extTransport, setExtTransport] = useState<string>('')
  // 全列替换：对话框不编辑 custom 的 upstream_paths / request_patch（它们属于主表单），
  // 但必须把回显值原样带回——漏一环 = 保存一次就把已有配置清空。
  const [extUpstreamPaths, setExtUpstreamPaths] = useState<Record<string, string>>({})
  const [extRequestPatch, setExtRequestPatch] = useState<TemplateRequestPatch>({})
  // 回显的 request_patch 里若有 >2^53-1 整数（JSON.parse 已四舍五入），对话框原样
  // 带回就会把损坏值静默写回——非空即禁止保存并提示改用 admin API（评审 momus I-1）。
  const [extUnsafePaths, setExtUnsafePaths] = useState<string[]>([])
  // 409 二次确认：只有用户点头后重发才带 confirm（禁止无条件带）。
  const [extConfirmOpen, setExtConfirmOpen] = useState(false)
  const extQ = useQuery({
    queryKey: ['template-ext', extTarget?.ID],
    queryFn: async () => {
      try {
        return await api.getTemplateExt(extTarget!.ID)
      } catch (e) {
        if (e instanceof ApiError && e.status === 404) return null // 无 ext 行 = 空表单（null 是合法数据，undefined 会触发 react-query 数据未定义错误）
        throw e
      }
    },
    enabled: !!extTarget,
  })
  const openExt = (t: Template) => {
    setExtTarget(t)
    setExtStrip(null)
    setExtTransport('')
    setExtUpstreamPaths({})
    setExtRequestPatch({})
    setExtUnsafePaths([])
    setExtConfirmOpen(false)
  }
  useEffect(() => {
    if (!extTarget || extQ.isLoading || extQ.data === null) return
    const target = extQ.data?.strip_image_tools ?? null
    setExtStrip(prev => (prev === target ? prev : target))
    // 回显是写面的前提：没读回旧值就保存＝把已生效的 ws 静默清回默认
    const transport = extQ.data?.codex_responses_transport ?? ''
    setExtTransport(prev => (prev === transport ? prev : transport))
    // 两种 custom 专有字段本弹窗不编辑，但写面是全列替换：原样带回回显值。
    setExtUpstreamPaths({ ...(extQ.data?.upstream_paths ?? {}) })
    setExtRequestPatch(extQ.data?.request_patch ?? {})
    setExtUnsafePaths(findUnsafeIntegerPaths(extQ.data?.request_patch ?? null))
  }, [extTarget?.ID, extQ.isLoading, extQ.data])
  // 扩展对话框的写面：body 走唯一的组装点（与主表单链式写同一个 helper）。
  // mutationFn 的入参就是「用户是否已在 409 弹窗里确认」——确认才带令牌。
  const extSave = useMutation({
    mutationFn: (vars: { confirmed: boolean }) => {
      const tpl = extTarget!
      // 不安全整数护栏：本对话框不编辑 request_patch、只原样带回，回显值经
      // JSON.parse 已四舍五入；保存即静默改写。执行点收在共享纯函数里（命中即
      // throw，不发 PUT）——与主表单 save 同一份语义，源码 tripwire 钉两处都调用。
      assertRequestPatchSafe(findUnsafeIntegerPaths(extRequestPatch), paths =>
        tr('templates.ext.requestPatchUnsafeDesc', { paths }),
      )
      const body: TemplateExt = extWriteBody(
        {
          strip_image_tools: extStrip,
          upstream_paths: extUpstreamPaths,
          codex_responses_transport: extTransport,
          request_patch: extRequestPatch,
        },
        tpl.CredentialType as string,
      )
      return api.putTemplateExt(tpl.ID, body, extWriteConfirm(vars.confirmed))
    },
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['templates'] })
      qc.invalidateQueries({ queryKey: ['template-ext-echo'] })
      setExtConfirmOpen(false)
      setExtTarget(null)
      toast.add({ title: tr('templates.ext.saveSuccess'), type: 'success' })
    },
    onError: e => {
      // 409 = 把已生效的 ws 改成非 ws：弹二次确认，**不自动重发**。
      if (e instanceof ApiError && e.status === 409) setExtConfirmOpen(true)
    },
  })

  const openCreate = () => {
    setEditing(null)
    setForm(emptyForm())
    setExtSyncedFor(null) // 新建无既有 ext 配置；清掉上次的同步标记
    setPendingTemplateID(null)
    setValidationMsg(null)
    setDialogOpen(true)
  }
  const openEdit = (t: Template) => {
    setEditing(t)
    setForm(toForm(t))
    // 表单刚被重置成空表：在回显 effect 重新灌入之前一律视为未同步，否则
    // 「关闭→重开→保存」会在表单尚空的瞬间把全部路径/传输写成默认。
    setExtSyncedFor(null)
    setPendingTemplateID(null)
    setValidationMsg(null)
    setDialogOpen(true)
  }
  // 编辑回显：生态类型模板拉 ext 填充 strip_image_tools（404 = 无 ext 行 → 未配置）
  const templateExtEcho = useQuery({
    queryKey: ['template-ext-echo', editing?.ID],
    queryFn: async () => {
      try {
        return await api.getTemplateExt(editing!.ID)
      } catch (e) {
        if (e instanceof ApiError && e.status === 404) return null // 无 ext 行 = 未配置
        throw e
      }
    },
    // 不按已持久化类型门控：从 api_key 切到 custom 时也要读回该模板可能残留的
    // ext 行，否则回切后输入框是空的，一次保存就把路径全清掉。
    enabled: !!editing && dialogOpen,
  })
  const editingID = editing?.ID ?? null
  useEffect(() => {
    // dialogOpen 在判据里是有意的：关掉再打开同一模板时缓存引用不变、effect 不
    // 重跑，只有把「对话框打开」也当触发条件，重置后的表单才会被重灌一次。
    if (!shouldSyncEcho({ editingId: editingID, dialogOpen, extReadOk: templateExtEcho.isSuccess })) return
    // 读取成功才回显：isSuccess 为真时 data 只能是对象（有 ext 行）或 null（无
    // ext 行 = 确实未配置 = 可以标记已同步）；未成功时传 undefined 表示「不知道」。
    const fields = extFormFields(templateExtEcho.isSuccess ? (templateExtEcho.data ?? null) : undefined)
    if (!fields) return // 没读到：保持表单原样，也不标记已同步
    // 回显即检测 >2^53-1 的整数：JSON.parse 已经把它四舍五入，web 无法无损往返，
    // 必须锁定保存并提示改用 admin API（评审 momus I-1）。
    const unsafePaths = findUnsafeIntegerPaths(templateExtEcho.data?.request_patch ?? null)
    setForm(f => ({ ...f, ...fields, requestPatchUnsafePaths: unsafePaths }))
    setExtSyncedFor(editingID)
  }, [editingID, dialogOpen, templateExtEcho.isSuccess, templateExtEcho.data])

  // custom 的路径与 codex 的传输都依赖 ext 回显：当前模板尚未同步过既有配置时
  // 不得保存（写面是全列替换，回显没走完就写＝把 ws 静默清回默认）。
  const echoGateBlocked = echoBlocked(form.credential_type, editingID, extSyncedFor)
  // BatchBar 的 onUpdate 返回 promise：对话框关闭（提交成功/取消）时 resolve。
  const closeBatchUpdate = (r: 'cancelled' | 'submitted' = 'cancelled') => {
    setBatchOpen(false)
    setValidationMsg(null)
    batchResolve.current?.(r)
    batchResolve.current = null
  }
  const openBatchUpdate = () => {
    setForm(emptyForm())
    setValidationMsg(null)
    setBatchMappingMode('unchanged')
    setBatchOpen(true)
    return new Promise<'cancelled' | 'submitted'>(resolve => {
      batchResolve.current = resolve
    })
  }

  // 生态类型与 custom 保存时链式写 ext；api_key 类型无 ext 行。
  // body 由唯一组装点产出（全列替换：三字段一起发）。
  const save = useMutation({
    mutationFn: async (f: FormState) => {
      const ct = (f.credential_type || 'api_key') as TemplateCredentialType
      // 回显门禁：路径与传输都必须建立在「已读回既有配置」之上，否则会把已有
      // 配置整体清空（custom：7 个端点回落厂商默认；codex：ws 静默降级回 http）。
      // 门禁前置到任何写之前——放在 updateTemplate 之后会变成「模板已改、却报没保存」。
      if (echoBlocked(ct, editing?.ID ?? null, extSyncedFor)) {
        throw new Error(tr('templates.ext.echoRequired'))
      }
      // request_patch 的行状态 → wire（客户端只做 JSON 语法检查；语义由服务端权威判定）。
      // 必须在任何写之前拦住非法 JSON，否则会「模板已改、ext 却写失败」。
      const requestPatch = requestPatchFromForm(f.request_patch)
      if (requestPatch.invalid) {
        throw new Error(tr('templates.ext.requestPatchInvalidJson'))
      }
      // 不安全整数护栏（第二道，与 submit 的提前 return 同源）：>2^53-1 的整数经
      // JSON.parse 已四舍五入，绝不能写回。执行点走共享纯函数（命中即 throw），
      // 任何写（模板或 ext）都不发生——与扩展对话框 extSave 同一份语义。
      assertRequestPatchSafe(requestPatchUnsafeIntegerPathsFromForm(f.request_patch), paths =>
        tr('templates.ext.requestPatchUnsafeDesc', { paths }),
      )
      let id = saveTargetID(editing?.ID ?? null, pendingTemplateID)
      if (id === null) {
        const created = await api.createTemplate(toBody(f))
        id = created.ID
        // 模板行已落库：之后的重试必须走 update（否则一次 ext 写失败会留下一个
        // 孤儿模板，重试再建一个）。
        setPendingTemplateID(id)
      } else {
        await api.updateTemplate(id, toBody(f))
      }
      if (id && hasTemplateExt(ct)) {
        const body: TemplateExt = extWriteBody(
          {
            strip_image_tools: f.strip_image_tools,
            upstream_paths: f.upstream_paths,
            codex_responses_transport: f.codex_responses_transport,
            request_patch: requestPatch.patch ?? {},
          },
          ct,
        )
        try {
          await api.putTemplateExt(id, body)
        } catch (e) {
          // 模板行已写成功：文案必须说清，否则运维会以为什么都没保存而重复操作。
          // 传输降级在这里不会发生（主表单没有传输控件，带的就是回显值，409 只可能
          // 来自并发改写）；因此没有「确认后重发」分支，异常原样折射给用户。
          throw new Error(tr('templates.ext.partialFailure', { message: errMsg(e) ?? String(e) }))
        }
      }
    },
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['templates'] })
      // 后端会把路径归一后落库（剥前导 /、裁空白），下次打开要显示归一值
      qc.invalidateQueries({ queryKey: ['template-ext-echo'] })
      setPendingTemplateID(null)
      setDialogOpen(false)
    },
  })
  const remove = useMutation({
    mutationFn: (id: number) => api.deleteTemplate(id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['templates'] })
      setDeleting(null)
      // 删除的是当前页最后一行时回退一页
      if (rows.length === 1 && offset > 0) setOffset(offset - limit)
    },
  })
  const batchDelete = useMutation({
    mutationFn: (ids: number[]) => api.deleteTemplatesBatch(ids),
    onSuccess: (_res, ids) => {
      qc.invalidateQueries({ queryKey: ['templates'] })
      setSelected([])
      // 当前页被删空时回到最后有效页
      const after = (data?.total ?? 0) - ids.length
      if (offset > 0 && offset >= after) setOffset(Math.max(0, after - (after % limit)))
    },
  })
  const batchUpdate = useMutation({
    mutationFn: ({ ids, fields }: { ids: number[]; fields: TemplatePatch }) => api.updateTemplatesBatch(ids, fields),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['templates'] })
      closeBatchUpdate('submitted')
      setSelected([])
    },
    // onError 不 resolve：对话框保持打开就地展示错误，取消时由 closeBatchUpdate resolve
  })

  const submit = () => {
    setValidationMsg(null)
    if (!form.name.trim() || form.supported_formats.length === 0) {
      setValidationMsg(tr('templates.formRequired'))
      return
    }
    if (isBPSCredential(form.credential_type) && form.supported_formats.some(f => !BPS_FORMATS.includes(f))) {
      setValidationMsg(tr('templates.bpsFormatHint'))
      return
    }
    const mappingErr = validateMappingRows(form.model_mapping, tr)
    if (mappingErr) {
      setValidationMsg(mappingErr)
      return
    }
    if (requestPatchFromForm(form.request_patch).invalid) {
      setValidationMsg(tr('templates.ext.requestPatchInvalidJson'))
      return
    }
    // 不安全整数护栏（评审 momus I-1）：按**表单当前内容**重算，用户把值改成安全
    // 范围或删掉该行后检测为空即放行；非空时禁止保存并列出路径（不发任何 PUT）。
    const unsafePaths = requestPatchUnsafeIntegerPathsFromForm(form.request_patch)
    if (unsafePaths.length > 0) {
      setForm(f => ({ ...f, requestPatchUnsafePaths: unsafePaths }))
      setValidationMsg(tr('templates.ext.requestPatchUnsafeDesc', { paths: unsafePaths.join(', ') }))
      return
    }
    save.mutate(form)
  }

  const submitBatch = () => {
    setValidationMsg(null)
    if (batchMappingMode === 'replace') {
      const mappingErr = validateMappingRows(form.model_mapping, tr)
      if (mappingErr) {
        setValidationMsg(mappingErr)
        return
      }
    }
    const fields = toPatch(form, batchMappingMode)
    if (isBatchFixedEndpoint) delete (fields as Record<string, unknown>).base_url
    if (Object.keys(fields).length === 0) {
      setValidationMsg(tr('templates.batchUpdateEmpty'))
      return
    }
    batchUpdate.mutate({ ids: selected, fields })
  }

  const errMsg = (e: unknown) => (e instanceof ApiUnauthorized ? null : (e as Error)?.message)

  const toggleRow = (id: number, on: boolean) => setSelected(s => (on ? [...s, id] : s.filter(x => x !== id)))
  const allChecked = rows.length > 0 && rows.every(r => selected.includes(r.ID))
  const someChecked = rows.some(r => selected.includes(r.ID)) && !allChecked

  return (
    <div className="space-y-6">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">{tr('templates.title')}</h1>
          <p className="text-sm text-muted-foreground">{tr('templates.subtitle')}</p>
        </div>
        <Button onClick={openCreate}><Plus /> {tr('templates.new')}</Button>
      </div>

      <ListToolbar
        name={name}
        onNameChange={onNameChange}
      />

      <BatchBar
        selected={selected}
        onClear={() => setSelected([])}
        onDelete={() => batchDelete.mutate(selected)}
        onUpdate={openBatchUpdate}
      />
      {batchDelete.isError && errMsg(batchDelete.error) && (
        <p className="text-sm text-destructive">{errMsg(batchDelete.error)}</p>
      )}
      {batchUpdate.isError && errMsg(batchUpdate.error) && (
        <p className="text-sm text-destructive">{errMsg(batchUpdate.error)}</p>
      )}

      {isError ? (
        <p className="text-sm text-destructive">{tr('common.loadFailed', { message: (error as Error).message })}</p>
      ) : isLoading ? (
        <div className="space-y-2">
          {Array.from({ length: 4 }).map((_, i) => <Skeleton key={i} className="h-12" />)}
        </div>
      ) : rows.length === 0 ? (
        <motion.div initial={{ opacity: 0, y: 12 }} animate={{ opacity: 1, y: 0 }} transition={{ duration: 0.25 }}>
          <Card className="flex flex-col items-center gap-2 py-12 text-muted-foreground">
            <Boxes className="size-10" />
            <p className="font-medium">{debouncedName ? tr('templates.noResultsTitle') : tr('templates.emptyTitle')}</p>
            <p className="text-sm">{debouncedName ? tr('templates.noResultsDesc') : tr('templates.emptyDesc')}</p>
            {debouncedName ? (
              <Button className="mt-2" variant="outline" onClick={() => onNameChange('')}>{tr('list.reset')}</Button>
            ) : (
              <Button className="mt-2" onClick={openCreate}><Plus /> {tr('templates.new')}</Button>
            )}
          </Card>
        </motion.div>
      ) : (
        <>
          <ScrollArea data-od-id="table-scroll-templates" className="rounded-[14px] border border-[rgba(19,45,83,0.26)] bg-[color:var(--glass-card-light)] shadow-[inset_0_1px_0_rgba(255,255,255,0.5),0_10px_36px_rgba(19,45,83,0.16)] backdrop-blur-[var(--glass-blur)] dark:bg-[color:var(--glass-card-dark)] dark:shadow-[inset_0_1px_0_rgba(255,255,255,0.07),0_10px_36px_rgba(2,6,14,0.5)] dark:border-[rgba(148,180,220,0.32)]" showHorizontal>
            <Table className="min-w-[1500px]" containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
              <TableHeader>
                <TableRow>
                  <TableHead className="w-10">
                    <Checkbox
                      checked={allChecked}
                      indeterminate={someChecked}
                      onCheckedChange={(c: boolean) => setSelected(c ? rows.map(r => r.ID) : [])}
                      aria-label={tr('list.selected', { count: rows.length })}
                    />
                  </TableHead>
                  <SortableHeader field="id" label="ID" active={activeSort === 'id'} order={order} onToggle={onColumnToggle} />
                  <SortableHeader field="name" label={tr('templates.table.name')} active={activeSort === 'name'} order={order} onToggle={onColumnToggle} />
                  <SortableHeader field="base_url" label="BaseURL" active={activeSort === 'base_url'} order={order} onToggle={onColumnToggle} />
                  <TableHead>{tr('templates.table.credentialType')}</TableHead>
                  <TableHead>{tr('templates.table.supportedFormats')}</TableHead>
                  <TableHead>{tr('templates.table.models')}</TableHead>
                  <TableHead>{tr('templates.table.formatModels')}</TableHead>
                  <TableHead>{tr('templates.table.modelMapping')}</TableHead>
                  <SortableHeader field="created_at" label={tr('templates.table.createdAt')} active={activeSort === 'created_at'} order={order} onToggle={onColumnToggle} />
                  <TableHead className="text-right">{tr('templates.table.actions')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody className="[&_td]:py-3">
                {rows.map(t => {
                  const models = commaList(t.Models)
                  const formats = Object.entries(t.FormatModels ?? {})
                  const mappings = Object.entries(t.ModelMapping ?? {})
                  return (
                    <TableRow key={t.ID} data-state={selected.includes(t.ID) ? 'selected' : undefined}>
                      <TableCell>
                        <Checkbox
                          checked={selected.includes(t.ID)}
                          onCheckedChange={(c: boolean) => toggleRow(t.ID, c)}
                          aria-label={t.Name ?? String(t.ID)}
                        />
                      </TableCell>
                      <TableCell className="tabular-nums">{t.ID}</TableCell>
                      <TableCell className="max-w-36 truncate" title={t.Name}>{t.Name}</TableCell>
                      <TableCell className="max-w-52 truncate font-mono text-xs" title={t.BaseURL}>{t.BaseURL}</TableCell>
                      <TableCell>
                        <CredentialTypeBadge credentialType={t.CredentialType} />
                      </TableCell>
                      <TableCell>
                        <div className="flex max-w-44 flex-wrap gap-1">
                          {(t.SupportedFormats ?? []).map(f => <FormatBadge key={f} format={f} />)}
                        </div>
                      </TableCell>
                      <TableCell className="max-w-40 truncate" title={models.full || undefined}>{models.text}</TableCell>
                      <TableCell>
                        {formats.length === 0 ? '—' : (
                          <div className="flex max-w-56 flex-wrap gap-1">
                            {formats.slice(0, 3).map(([f, ms]) => {
                              const label = FORMAT_LABELS[f as TemplateFormat] ?? f
                              const list = (ms ?? []).join(', ')
                              return (
                                <Badge key={f} variant="outline" className="font-mono text-xs" title={`${label}: ${list}`}>
                                  {truncate(label, 10)}:{truncate(list, 12)}
                                </Badge>
                              )
                            })}
                            {formats.length > 3 && <Badge variant="outline">+{formats.length - 3}</Badge>}
                          </div>
                        )}
                      </TableCell>
                      <TableCell>
                        {mappings.length === 0 ? '—' : (
                          <div className="flex max-w-64 flex-wrap gap-1">
                            {mappings.slice(0, 3).map(([k, raw]) => {
                              if (!isModelMappingEntry(raw)) return null
                              const e = raw
                              return (
                                <Badge key={k} variant="outline" className="font-mono text-xs" title={`${k} → ${e.mapped_model} (${e.mode})`}>
                                  {truncate(k, 10)}→{truncate(e.mapped_model, 10)}
                                  <span className="ml-1 rounded bg-muted px-1 text-[10px] font-sans">{tr(`templates.modelMappingMode.${e.mode}`)}</span>
                                </Badge>
                              )
                            })}
                            {mappings.length > 3 && <Badge variant="outline">+{mappings.length - 3}</Badge>}
                          </div>
                        )}
                      </TableCell>
                      <TableCell className="text-xs text-muted-foreground">{formatDateTime(t.CreatedAt)}</TableCell>
                      <TableCell className="text-right">
                        <div className="flex justify-end gap-1">
                          {hasTemplateExt(t.CredentialType as string) && (
                            <Button variant="ghost" size="icon-sm" title={tr('templates.ext.button')} aria-label={tr('templates.ext.button')} onClick={() => openExt(t)}>
                              <Settings2 />
                            </Button>
                          )}
                          <Button variant="ghost" size="icon-sm" title={tr('common.edit')} aria-label={tr('common.edit')} onClick={() => openEdit(t)}>
                            <Pencil />
                          </Button>
                          <Button
                            variant="ghost"
                            size="icon-sm"
                            className="text-destructive"
                            title={tr('common.delete')}
                            aria-label={tr('common.delete')}
                            onClick={() => setDeleting(t)}
                          >
                            <Trash2 />
                          </Button>
                        </div>
                      </TableCell>
                    </TableRow>
                  )
                })}
              </TableBody>
            </Table>
          </ScrollArea>
          <Pagination total={data?.total ?? 0} limit={limit} offset={offset} onOffsetChange={onOffsetChange} onLimitChange={onLimitChange} />
        </>
      )}

      {/* —— 创建/编辑对话框 —— */}
      <Dialog open={dialogOpen} onOpenChange={o => { setDialogOpen(o); if (!o) setValidationMsg(null) }}>
        <DialogContent className="flex max-h-[85vh] flex-col gap-0 overflow-hidden p-0 sm:max-w-lg">
          <DialogHeader className="shrink-0 px-6 pt-6">
            <DialogTitle>{editing ? tr('templates.editTitle', { id: editing.ID }) : tr('templates.newTitle')}</DialogTitle>
            <DialogDescription>{tr('templates.dialogDesc')}</DialogDescription>
          </DialogHeader>
          {/* 中间表单主体走自定义 ScrollArea（原生滚动隐藏、自绘 thumb）：Header/Footer 固定，
              内容超高时只在弹窗内部滚动（ScrollArea 需显式高度约束，由父级 flex + min-h-0 flex-1 提供） */}
          <ScrollArea className="min-h-0 flex-1 px-6 py-4">
            <div className="space-y-3">
              <FormFields form={form} setForm={setForm} error={validationMsg} templateId={saveTargetID(editing?.ID ?? null, pendingTemplateID) ?? undefined} />
              {save.isError && errMsg(save.error) && (
                <p className="text-sm text-destructive">{errMsg(save.error)}</p>
              )}
              {echoGateBlocked && (
                <p className="text-sm text-destructive">{tr('templates.ext.echoRequired')}</p>
              )}
            </div>
          </ScrollArea>
          {/* p-0 自管内边距：页脚 mx-0 mb-0 抵消 DialogFooter 默认的 -mx-4 -mb-4 */}
          <DialogFooter className="mx-0 mb-0 shrink-0 rounded-b-[14px] border-t bg-muted/10 px-6 py-5">
            <Button variant="outline" onClick={() => setDialogOpen(false)}>{tr('common.cancel')}</Button>
            <Button onClick={submit} disabled={save.isPending || echoGateBlocked}>
              {save.isPending ? tr('common.saving') : editing ? tr('common.saveChanges') : tr('common.create')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 批量更新对话框 —— */}
      <Dialog open={batchOpen} onOpenChange={o => { if (!o) closeBatchUpdate() }}>
        <DialogContent className="sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>{tr('templates.batchUpdateTitle', { count: selected.length })}</DialogTitle>
            <DialogDescription>{tr('templates.batchUpdateDesc')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <FormFields form={form} setForm={setForm} batch batchFixedEndpoint={isBatchFixedEndpoint} batchMappingMode={batchMappingMode} setBatchMappingMode={setBatchMappingMode} />
            {validationMsg && <p className="text-sm text-destructive">{validationMsg}</p>}
            {batchUpdate.isError && errMsg(batchUpdate.error) && (
              <p className="text-sm text-destructive">{errMsg(batchUpdate.error)}</p>
            )}
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => closeBatchUpdate()}>{tr('common.cancel')}</Button>
            <Button onClick={submitBatch} disabled={batchUpdate.isPending}>
              {batchUpdate.isPending ? tr('common.saving') : tr('common.saveChanges')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 扩展配置（生态三类型模板；strip_image_tools 三态：未配置/开/关；
             codex 追加「出站传输」选择——入站 openai-responses-ws 同名不同义） —— */}
      <Dialog open={!!extTarget} onOpenChange={o => { if (!o && !extSave.isPending) { setExtTarget(null); setExtConfirmOpen(false) } }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{tr('templates.ext.title', { id: extTarget?.ID ?? 0 })}</DialogTitle>
            <DialogDescription>{tr('templates.ext.desc')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1.5">
              <Label>{tr('templates.ext.credentialType')}</Label>
              {extTarget && <CredentialTypeBadge credentialType={extTarget.CredentialType} />}
            </div>
            {/* strip_image_tools 是 codex/responses-special 的合成图像开关；BPS 没有
                该语义，不渲染控件也不改它（回显值原样带回）。 */}
            {!isBPSCredential((extTarget?.CredentialType as string) ?? '') && (
              <div className="flex items-center justify-between gap-2">
                <div className="space-y-0.5">
                  <Label>{tr('templates.ext.stripImageTools')}</Label>
                  <p className="text-xs text-muted-foreground">{tr('templates.ext.stripImageToolsHint')}</p>
                </div>
                <Switch
                  checked={extStrip === true}
                  disabled={extQ.isLoading || extSave.isPending}
                  onCheckedChange={c => setExtStrip(c)}
                  aria-label={tr('templates.ext.stripImageTools')}
                />
              </div>
            )}
            {(isCodexCredential((extTarget?.CredentialType as string) ?? '') || isBPSCredential((extTarget?.CredentialType as string) ?? '')) && (
              <div className="space-y-1.5">
                <Label htmlFor="ext-transport">{tr('templates.ext.transport')}</Label>
                <Select
                  items={{
                    default: tr('templates.ext.transportDefault'),
                    http: tr('templates.ext.transportHttp'),
                    ws: tr('templates.ext.transportWs'),
                  }}
                  value={extTransport === '' ? 'default' : extTransport}
                  onValueChange={v => setExtTransport(v === 'default' ? '' : v)}
                >
                  <SelectTrigger id="ext-transport" className="w-full" disabled={extQ.isLoading || !extQ.isSuccess || extSave.isPending}>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="default" label={tr('templates.ext.transportDefault')}>{tr('templates.ext.transportDefault')}</SelectItem>
                    <SelectItem value="http" label={tr('templates.ext.transportHttp')}>{tr('templates.ext.transportHttp')}</SelectItem>
                    <SelectItem value="ws" label={tr('templates.ext.transportWs')}>{tr('templates.ext.transportWs')}</SelectItem>
                  </SelectContent>
                </Select>
                <p className="text-xs text-muted-foreground">{tr('templates.ext.transportHint')}</p>
              </div>
            )}
            {extUnsafePaths.length > 0 && (
              <div role="alert" className="space-y-1 rounded-md border border-destructive/50 bg-destructive/10 p-2 text-destructive">
                <p className="text-sm font-medium">{tr('templates.ext.requestPatchUnsafeTitle')}</p>
                <p className="text-xs">{tr('templates.ext.requestPatchUnsafeDesc', { paths: extUnsafePaths.join(', ') })}</p>
                <p className="text-xs">{tr('templates.ext.requestPatchUnsafeAdminApi')}</p>
              </div>
            )}
            {extQ.isError && (
              <p className="text-sm text-destructive">{tr('templates.ext.loadFailed', { message: (extQ.error as Error).message })}</p>
            )}
            {extSave.isError && errMsg(extSave.error) && (
              <p className="text-sm text-destructive">{errMsg(extSave.error)}</p>
            )}
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setExtTarget(null)} disabled={extSave.isPending}>{tr('common.cancel')}</Button>
            {/* 回显未成功时禁止保存：写面全列替换，没读回旧值就写＝把 ws 清回默认 */}
            <Button onClick={() => extSave.mutate({ confirmed: false })} disabled={extSave.isPending || !extQ.isSuccess || extUnsafePaths.length > 0}>
              {extSave.isPending ? tr('common.saving') : tr('common.save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 出站传输降级确认（409 二次确认）：确认后才带 ?confirm= 重发同一 body —— */}
      <Dialog open={extConfirmOpen} onOpenChange={o => { if (!o && !extSave.isPending) setExtConfirmOpen(false) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{tr('templates.ext.transportConfirmTitle')}</DialogTitle>
            <DialogDescription>{tr('templates.ext.transportConfirmDesc')}</DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setExtConfirmOpen(false)} disabled={extSave.isPending}>
              {tr('common.cancel')}
            </Button>
            <Button variant="destructive" onClick={() => extSave.mutate({ confirmed: true })} disabled={extSave.isPending}>
              {extSave.isPending ? tr('common.saving') : tr('templates.ext.transportConfirmAction')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 删除确认 —— */}
      <Dialog open={!!deleting} onOpenChange={o => { if (!o && !remove.isPending) setDeleting(null) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{tr('templates.deleteTitle')}</DialogTitle>
            <DialogDescription>
              {tr('templates.deleteDesc', { name: deleting?.Name ?? '' })}
            </DialogDescription>
          </DialogHeader>
          {remove.isError && errMsg(remove.error) && (
            <p className="text-sm text-destructive">{errMsg(remove.error)}</p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeleting(null)} disabled={remove.isPending}>{tr('common.cancel')}</Button>
            <Button variant="destructive" onClick={() => deleting && remove.mutate(deleting.ID)} disabled={remove.isPending}>
              {remove.isPending ? tr('common.deleting') : tr('common.confirmDelete')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
