// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 全局价格页：三 mode 价表（token/image/call）+ 手动价格 CRUD + 条件变体编辑。
//
// P4 组件抽取（分组价格覆盖复用，pricing 页行为零变化）：
//   - 列表状态机 → lib/use-pricing-list.ts；列表壳 → components/pricing-list-shell.tsx
//   - 条件变体编辑器 → components/price-variant-editor-dialog.tsx（adapter 注入端点）
// 本文件只保留页面级状态（form / 对话框 / 失效）与价表行渲染。
import { useMemo, useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Layers, Pencil, Plus, RefreshCw, Trash2 } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { api } from '@/App'
import { ApiUnauthorized } from '@/lib/api/client'
import { SortableHeader } from '@/components/sortable-header'
import { PriceSourceBadge, PricingListShell, formatUsd } from '@/components/pricing-list-shell'
import { PriceVariantEditorDialog } from '@/components/price-variant-editor-dialog'
import type { PriceVariantEditorAdapter } from '@/components/price-variant-editor-dialog'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { TableCell, TableHead, TableRow } from '@/components/ui/table'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { toast } from '@/components/ui/toast'
import { formatDateTime, formatPricePerMillion } from '@/components/fmt'
import { usePricingList } from '@/lib/use-pricing-list'
import type { components } from '@/lib/api/schema'

type PriceEntry = components['schemas']['PriceEntry']
type PriceEntryUpsert = components['schemas']['PriceEntryUpsert']
type PricingSource = components['schemas']['PricingSource']

type TabKey = 'text' | 'image' | 'function'

const isNonNegNum = (v: string) => v === '' || (Number.isFinite(Number(v)) && Number(v) >= 0)

// —— token 表单（4 字段全可选）；call/image 各自对应字段
interface TokenForm {
  model: string
  inputPerM: string
  outputPerM: string
  cacheReadPerM: string
  cacheWritePerM: string
  // 1h TTL 缓存写价（spec 2026-12-01-cache-ttl-billing）：独立分量，留空 = 未发布
  // （成本回退 5m 价），0 = 显式免费。
  cacheWrite1hPerM: string
}
interface ImageForm {
  model: string
  imgInTokPerM: string
  imgOutTokPerM: string
  pricePerImage: string
}
interface CallForm {
  model: string
  pricePerCall: string
}

const emptyTokenForm = (): TokenForm => ({ model: '', inputPerM: '', outputPerM: '', cacheReadPerM: '', cacheWritePerM: '', cacheWrite1hPerM: '' })
const emptyImageForm = (): ImageForm => ({ model: '', imgInTokPerM: '', imgOutTokPerM: '', pricePerImage: '' })
const emptyCallForm = (): CallForm => ({ model: '', pricePerCall: '' })

function toTokenForm(p: PriceEntry): TokenForm {
  return {
    model: p.Model,
    inputPerM: p.InputPerM == null ? '' : String(p.InputPerM),
    outputPerM: p.OutputPerM == null ? '' : String(p.OutputPerM),
    cacheReadPerM: p.CacheReadPerM == null ? '' : String(p.CacheReadPerM),
    cacheWritePerM: p.CacheWritePerM == null ? '' : String(p.CacheWritePerM),
    cacheWrite1hPerM: p.CacheWrite1hPerM == null ? '' : String(p.CacheWrite1hPerM),
  }
}
function toImageForm(p: PriceEntry): ImageForm {
  return {
    model: p.Model,
    imgInTokPerM: p.ImgInTokPerM == null ? '' : String(p.ImgInTokPerM),
    imgOutTokPerM: p.ImgOutTokPerM == null ? '' : String(p.ImgOutTokPerM),
    pricePerImage: p.PricePerImage == null ? '' : String(p.PricePerImage),
  }
}
function toCallForm(p: PriceEntry): CallForm {
  return { model: p.Model, pricePerCall: p.PricePerCall == null ? '' : String(p.PricePerCall) }
}

function tokenBody(f: TokenForm, mode: 'token'): PriceEntryUpsert {
  const b: PriceEntryUpsert = { mode }
  if (f.inputPerM !== '') b.input_per_m = Number(f.inputPerM)
  if (f.outputPerM !== '') b.output_per_m = Number(f.outputPerM)
  if (f.cacheReadPerM !== '') b.cache_read_per_m = Number(f.cacheReadPerM)
  if (f.cacheWritePerM !== '') b.cache_write_per_m = Number(f.cacheWritePerM)
  if (f.cacheWrite1hPerM !== '') b.cache_write_1h_per_m = Number(f.cacheWrite1hPerM)
  return b
}
function imageBody(f: ImageForm): PriceEntryUpsert {
  const b: PriceEntryUpsert = { mode: 'image' }
  if (f.imgInTokPerM !== '') b.img_in_tok_per_m = Number(f.imgInTokPerM)
  if (f.imgOutTokPerM !== '') b.img_out_tok_per_m = Number(f.imgOutTokPerM)
  if (f.pricePerImage !== '') b.price_per_image = Number(f.pricePerImage)
  return b
}
function callBody(f: CallForm): PriceEntryUpsert {
  return { mode: 'call', price_per_call: Number(f.pricePerCall) }
}

export default function PricingPage() {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const [tab, setTab] = useState<TabKey>('text')

  const tokenList = usePricingList('token')
  const imageList = usePricingList('image')
  const callList = usePricingList('call')

  // —— 价格同步 ——
  const sync = useMutation({
    mutationFn: () => api.syncPricing(),
    onSuccess: res => {
      toast.add({ title: t('pricing.syncDone', { rows: res.rows, skipped: res.skipped, updated: res.updated }), type: 'success' })
      qc.invalidateQueries({ queryKey: ['prices'] })
    },
    onError: (e: Error) => toast.add({ title: e.message, type: 'error' }),
  })

  // —— 文本（token）对话框 ——
  const [dialogOpen, setDialogOpen] = useState(false)
  const [editing, setEditing] = useState<PriceEntry | null>(null)
  const [form, setForm] = useState<TokenForm>(emptyTokenForm())
  const [formErr, setFormErr] = useState<string | null>(null)
  const openCreate = () => {
    if (tab === 'image') openImageCreate()
    else if (tab === 'function') openCallCreate()
    else {
      setEditing(null); setForm(emptyTokenForm()); setFormErr(null); setDialogOpen(true)
    }
  }
  const openEdit = (p: PriceEntry) => {
    // route to correct dialog by mode
    if (p.Mode === 'image') { setImgEditing(p); setImgForm(toImageForm(p)); setImgFormErr(null); setImgDialogOpen(true) }
    else if (p.Mode === 'call') { setFnEditing(p); setFnForm(toCallForm(p)); setFnFormErr(null); setFnDialogOpen(true) }
    else { setEditing(p); setForm(toTokenForm(p)); setFormErr(null); setDialogOpen(true) }
  }
  const save = useMutation({
    mutationFn: (f: TokenForm) => api.upsertPriceEntry(editing ? editing.Model : f.model.trim(), tokenBody(f, 'token')),
    onSuccess: () => { toast.add({ title: t('pricing.saved'), type: 'success' }); qc.invalidateQueries({ queryKey: ['prices'] }); setDialogOpen(false) },
  })
  const submit = () => {
    const fm = form
    const valid = (editing || fm.model.trim() !== '') && isNonNegNum(fm.inputPerM) && isNonNegNum(fm.outputPerM) && isNonNegNum(fm.cacheReadPerM) && isNonNegNum(fm.cacheWritePerM) && isNonNegNum(fm.cacheWrite1hPerM)
    if (!valid) { setFormErr(t('pricing.formInvalid')); return }
    save.mutate(fm)
  }

  const [deleting, setDeleting] = useState<PriceEntry | null>(null)
  const del = useMutation({
    mutationFn: (p: PriceEntry) => api.deletePriceEntry(p.Model),
    onSuccess: () => { toast.add({ title: t('pricing.deleted'), type: 'success' }); qc.invalidateQueries({ queryKey: ['prices'] }); setDeleting(null) },
  })

  // —— 图片（image）对话框 ——
  const [imgDialogOpen, setImgDialogOpen] = useState(false)
  const [imgEditing, setImgEditing] = useState<PriceEntry | null>(null)
  const [imgForm, setImgForm] = useState<ImageForm>(emptyImageForm())
  const [imgFormErr, setImgFormErr] = useState<string | null>(null)
  const openImageCreate = () => { setImgEditing(null); setImgForm(emptyImageForm()); setImgFormErr(null); setImgDialogOpen(true) }
  const setImg = (k: keyof ImageForm, v: string) => { setImgForm(f => ({ ...f, [k]: v })); setImgFormErr(null) }
  const imgSave = useMutation({
    mutationFn: (f: ImageForm) => api.upsertPriceEntry(imgEditing ? imgEditing.Model : f.model.trim(), imageBody(f)),
    onSuccess: () => { toast.add({ title: t('pricing.saved'), type: 'success' }); qc.invalidateQueries({ queryKey: ['prices'] }); setImgDialogOpen(false) },
  })
  const imgSubmit = () => {
    const fm = imgForm
    const valid = (imgEditing || fm.model.trim() !== '') && (fm.imgInTokPerM !== '' || fm.imgOutTokPerM !== '' || fm.pricePerImage !== '') && isNonNegNum(fm.imgInTokPerM) && isNonNegNum(fm.imgOutTokPerM) && isNonNegNum(fm.pricePerImage)
    if (!valid) { setImgFormErr(t('pricing.image.formInvalid')); return }
    imgSave.mutate(fm)
  }
  const [imgDeleting, setImgDeleting] = useState<PriceEntry | null>(null)
  const imgDel = useMutation({
    mutationFn: (p: PriceEntry) => api.deletePriceEntry(p.Model),
    onSuccess: () => { toast.add({ title: t('pricing.deleted'), type: 'success' }); qc.invalidateQueries({ queryKey: ['prices'] }); setImgDeleting(null) },
  })

  // —— 按次（call）对话框 ——
  const [fnDialogOpen, setFnDialogOpen] = useState(false)
  const [fnEditing, setFnEditing] = useState<PriceEntry | null>(null)
  const [fnForm, setFnForm] = useState<CallForm>(emptyCallForm())
  const [fnFormErr, setFnFormErr] = useState<string | null>(null)
  const openCallCreate = () => { setFnEditing(null); setFnForm(emptyCallForm()); setFnFormErr(null); setFnDialogOpen(true) }
  const setFn = (k: keyof CallForm, v: string) => { setFnForm(f => ({ ...f, [k]: v })); setFnFormErr(null) }
  const fnSave = useMutation({
    mutationFn: (f: CallForm) => api.upsertPriceEntry(fnEditing ? fnEditing.Model : f.model.trim(), callBody(f)),
    onSuccess: () => { toast.add({ title: t('pricing.saved'), type: 'success' }); qc.invalidateQueries({ queryKey: ['prices'] }); setFnDialogOpen(false) },
  })
  const fnSubmit = () => {
    const fm = fnForm
    const v = Number(fm.pricePerCall)
    const valid = (fnEditing || fm.model.trim() !== '') && fm.pricePerCall !== '' && Number.isFinite(v) && v >= 0
    if (!valid) { setFnFormErr(t('pricing.function.formInvalid')); return }
    fnSave.mutate(fm)
  }
  const [fnDeleting, setFnDeleting] = useState<PriceEntry | null>(null)
  const fnDel = useMutation({
    mutationFn: (p: PriceEntry) => api.deletePriceEntry(p.Model),
    onSuccess: () => { toast.add({ title: t('pricing.deleted'), type: 'success' }); qc.invalidateQueries({ queryKey: ['prices'] }); setFnDeleting(null) },
  })

  const errMsg = (e: unknown): string | null => {
    if (e instanceof ApiUnauthorized) return null
    if (e instanceof Error) return e.message
    return null
  }
  const delDisabledTitle = (source: PricingSource) => source === 'litellm' ? t('pricing.deleteLitellmHint') : t('pricing.deleteTitle')

  // —— Variants dialog (single page-level, mode-agnostic) ——
  const [variantsTarget, setVariantsTarget] = useState<PriceEntry | null>(null)

  // 全局 variants 适配器（抽取后端点细节经注入面进入共享编辑器；pricing 行为不变）。
  const variantsAdapter = useMemo<PriceVariantEditorAdapter>(() => ({
    fetch: async () => (await api.listPriceVariants(variantsTarget?.Model ?? '')).rows ?? [],
    save: async rows => api.putPriceVariants(variantsTarget?.Model ?? '', { variants: rows }),
    remove: async () => api.deletePriceVariants(variantsTarget?.Model ?? ''),
  }), [variantsTarget?.Model])

  return (
    <div className="space-y-6">
      <div className="flex items-center justify-between">
        <div className="min-w-0">
          <h1 className="text-2xl font-semibold tracking-tight">{t('pricing.title')}</h1>
          <p className="text-sm text-muted-foreground break-keep">{t('pricing.subtitle')}</p>
        </div>
        <div className="flex items-center gap-2">
          <Button variant="outline" onClick={() => sync.mutate()} disabled={sync.isPending}>
            <RefreshCw className={sync.isPending ? 'animate-spin' : ''} />
            {sync.isPending ? t('pricing.syncing') : t('pricing.sync')}
          </Button>
          <Button onClick={openCreate}>
            <Plus />
            {tab === 'image' ? t('pricing.image.new') : tab === 'function' ? t('pricing.function.new') : t('pricing.new')}
          </Button>
        </div>
      </div>

      <Tabs value={tab} onValueChange={v => { if (v === 'text' || v === 'image' || v === 'function') setTab(v) }}>
        <TabsList className="w-full">
          <TabsTrigger value="text" className="flex-1">{t('pricing.tabs.text')}</TabsTrigger>
          <TabsTrigger value="image" className="flex-1">{t('pricing.tabs.image')}</TabsTrigger>
          <TabsTrigger value="function" className="flex-1">{t('pricing.tabs.function')}</TabsTrigger>
        </TabsList>

        {/* —— Tab 1：文本价格（token mode） —— */}
        <TabsContent value="text" className="space-y-6 pt-4">
          <PricingListShell
            list={tokenList}
            header={
              <>
                <SortableHeader field="model" label={t('pricing.table.model')} active={tokenList.activeSort === 'model'} order={tokenList.order} onToggle={tokenList.toggleSort} />
                <TableHead className="text-right">{t('pricing.table.prompt')}</TableHead>
                <TableHead className="text-right">{t('pricing.table.completion')}</TableHead>
                <TableHead className="text-right">{t('pricing.table.cacheRead')}</TableHead>
                <TableHead className="text-right">{t('pricing.table.cacheWrite')}</TableHead>
                <TableHead className="text-right" title="USD/1M tokens">{t('pricing.table.cacheWrite1h')}</TableHead>
                <TableHead>{t('pricing.table.source')}</TableHead>
                <TableHead>{t('pricing.table.provider')}</TableHead>
                <SortableHeader field="updated_at" label={t('pricing.table.updatedAt')} active={tokenList.activeSort === 'updated_at'} order={tokenList.order} onToggle={tokenList.toggleSort} />
                <TableHead className="text-right">{t('pricing.table.actions')}</TableHead>
              </>
            }
            empty={{
              filterEmpty: t('pricing.filterEmpty'),
              emptyTitle: t('pricing.emptyTitle'),
              emptyDesc: t('pricing.emptyDesc'),
              newLabel: t('pricing.new'),
              onNew: openCreate,
            }}
          >
            {tokenList.rows.map(p => (
              <TableRow key={p.Model}>
                <TableCell className="max-w-48 truncate font-mono text-sm" title={p.Model}>{p.Model}</TableCell>
                <TableCell className="text-right tabular-nums">{formatPricePerMillion(p.InputPerM)}</TableCell>
                <TableCell className="text-right tabular-nums">{formatPricePerMillion(p.OutputPerM)}</TableCell>
                <TableCell className="text-right tabular-nums">{formatPricePerMillion(p.CacheReadPerM)}</TableCell>
                <TableCell className="text-right tabular-nums">{formatPricePerMillion(p.CacheWritePerM)}</TableCell>
                <TableCell className="text-right tabular-nums">{formatPricePerMillion(p.CacheWrite1hPerM)}</TableCell>
                <TableCell><PriceSourceBadge source={p.Source} /></TableCell>
                <TableCell className="max-w-32 truncate" title={p.Provider ?? undefined}>{p.Provider || '—'}</TableCell>
                <TableCell className="text-xs text-muted-foreground whitespace-nowrap">{formatDateTime(p.UpdatedAt)}</TableCell>
                <TableCell className="text-right">
                  <div className="flex justify-end gap-1">
                    <Button variant="ghost" size="icon-sm" title={t('pricing.variants.title', { model: p.Model })} data-od-id="pricing-variants" onClick={() => setVariantsTarget(p)}><Layers /></Button>
                    <Button variant="ghost" size="icon-sm" title={t('common.edit')} onClick={() => openEdit(p)}><Pencil /></Button>
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      className="text-destructive"
                      title={delDisabledTitle(p.Source)}
                      onClick={() => setDeleting(p)}
                      disabled={p.Source === 'litellm' || del.isPending}
                    >
                      <Trash2 />
                    </Button>
                  </div>
                </TableCell>
              </TableRow>
            ))}
          </PricingListShell>
        </TabsContent>

        {/* —— Tab 2：图片价格（image mode） —— */}
        <TabsContent value="image" className="space-y-6 pt-4">
          <PricingListShell
            list={imageList}
            header={
              <>
                <SortableHeader field="model" label={t('pricing.table.model')} active={imageList.activeSort === 'model'} order={imageList.order} onToggle={imageList.toggleSort} />
                <TableHead className="text-right" title="USD/1M image tokens">{t('pricing.image.table.inputToken')}</TableHead>
                <TableHead className="text-right" title="USD/1M image tokens">{t('pricing.image.table.outputToken')}</TableHead>
                <TableHead className="text-right" title="USD/张">{t('pricing.image.table.perImage')}</TableHead>
                <TableHead>{t('pricing.table.source')}</TableHead>
                <TableHead>{t('pricing.table.provider')}</TableHead>
                <SortableHeader field="updated_at" label={t('pricing.table.updatedAt')} active={imageList.activeSort === 'updated_at'} order={imageList.order} onToggle={imageList.toggleSort} />
                <TableHead className="text-right">{t('pricing.table.actions')}</TableHead>
              </>
            }
            empty={{
              filterEmpty: t('pricing.image.filterEmpty'),
              emptyTitle: t('pricing.image.emptyTitle'),
              emptyDesc: t('pricing.image.emptyDesc'),
              newLabel: t('pricing.image.new'),
              onNew: openImageCreate,
            }}
          >
            {imageList.rows.map(p => (
              <TableRow key={p.Model}>
                <TableCell className="max-w-48 truncate font-mono text-sm" title={p.Model}>{p.Model}</TableCell>
                <TableCell className="text-right tabular-nums">{formatUsd(p.ImgInTokPerM)}</TableCell>
                <TableCell className="text-right tabular-nums">{formatUsd(p.ImgOutTokPerM)}</TableCell>
                <TableCell className="text-right tabular-nums">{formatUsd(p.PricePerImage)}</TableCell>
                <TableCell><PriceSourceBadge source={p.Source} /></TableCell>
                <TableCell className="max-w-32 truncate" title={p.Provider ?? undefined}>{p.Provider || '—'}</TableCell>
                <TableCell className="text-xs text-muted-foreground whitespace-nowrap">{formatDateTime(p.UpdatedAt)}</TableCell>
                <TableCell className="text-right">
                  <div className="flex justify-end gap-1">
                    <Button variant="ghost" size="icon-sm" title={t('pricing.variants.title', { model: p.Model })} data-od-id="pricing-variants" onClick={() => setVariantsTarget(p)}><Layers /></Button>
                    <Button variant="ghost" size="icon-sm" title={t('common.edit')} onClick={() => openEdit(p)}><Pencil /></Button>
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      className="text-destructive"
                      title={delDisabledTitle(p.Source)}
                      onClick={() => setImgDeleting(p)}
                      disabled={p.Source === 'litellm' || imgDel.isPending}
                    >
                      <Trash2 />
                    </Button>
                  </div>
                </TableCell>
              </TableRow>
            ))}
          </PricingListShell>
        </TabsContent>

        {/* —— Tab 3：按次价格（call mode） —— */}
        <TabsContent value="function" className="space-y-6 pt-4">
          <PricingListShell
            list={callList}
            header={
              <>
                <SortableHeader field="model" label={t('pricing.table.model')} active={callList.activeSort === 'model'} order={callList.order} onToggle={callList.toggleSort} />
                <TableHead className="text-right" title="USD/次">{t('pricing.function.table.price')}</TableHead>
                <TableHead>{t('pricing.table.source')}</TableHead>
                <TableHead>{t('pricing.table.provider')}</TableHead>
                <SortableHeader field="updated_at" label={t('pricing.table.updatedAt')} active={callList.activeSort === 'updated_at'} order={callList.order} onToggle={callList.toggleSort} />
                <TableHead className="text-right">{t('pricing.table.actions')}</TableHead>
              </>
            }
            empty={{
              filterEmpty: t('pricing.function.filterEmpty'),
              emptyTitle: t('pricing.function.emptyTitle'),
              emptyDesc: t('pricing.function.emptyDesc'),
              newLabel: t('pricing.function.new'),
              onNew: openCallCreate,
            }}
          >
            {callList.rows.map(p => (
              <TableRow key={p.Model}>
                <TableCell className="max-w-48 truncate font-mono text-sm" title={p.Model}>{p.Model}</TableCell>
                <TableCell className="text-right tabular-nums">{formatUsd(p.PricePerCall)}</TableCell>
                <TableCell><PriceSourceBadge source={p.Source} /></TableCell>
                <TableCell className="max-w-32 truncate" title={p.Provider ?? undefined}>{p.Provider || '—'}</TableCell>
                <TableCell className="text-xs text-muted-foreground whitespace-nowrap">{formatDateTime(p.UpdatedAt)}</TableCell>
                <TableCell className="text-right">
                  <div className="flex justify-end gap-1">
                    <Button variant="ghost" size="icon-sm" title={t('pricing.variants.title', { model: p.Model })} data-od-id="pricing-variants" onClick={() => setVariantsTarget(p)}><Layers /></Button>
                    <Button variant="ghost" size="icon-sm" title={t('common.edit')} onClick={() => openEdit(p)}><Pencil /></Button>
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      className="text-destructive"
                      title={delDisabledTitle(p.Source)}
                      onClick={() => setFnDeleting(p)}
                      disabled={p.Source === 'litellm' || fnDel.isPending}
                    >
                      <Trash2 />
                    </Button>
                  </div>
                </TableCell>
              </TableRow>
            ))}
          </PricingListShell>
        </TabsContent>
      </Tabs>

      {/* —— 文本价对话框 —— */}
      <Dialog open={dialogOpen} onOpenChange={o => { if (!o && !save.isPending) setDialogOpen(false) }}>
        <DialogContent className="sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>{editing ? t('pricing.editTitle', { model: editing.Model }) : t('pricing.newTitle')}</DialogTitle>
            <DialogDescription>{t('pricing.dialogDesc')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1.5">
              <Label htmlFor="pf-model">{t('pricing.modelLabel')} <span className="text-destructive">*</span></Label>
              <Input
                id="pf-model"
                value={form.model}
                placeholder={t('pricing.modelPlaceholder')}
                onChange={e => { setForm(f => ({ ...f, model: e.target.value })); setFormErr(null) }}
                disabled={!!editing}
              />
              {editing?.Source === 'litellm' && (
                <p className="text-xs text-muted-foreground">{t('pricing.takeoverHint')}</p>
              )}
            </div>
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label htmlFor="pf-input">{t('pricing.promptLabel')}</Label>
                <Input id="pf-input" type="number" min={0} step="any" value={form.inputPerM} onChange={e => { setForm(f => ({ ...f, inputPerM: e.target.value })); setFormErr(null) }} />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="pf-output">{t('pricing.completionLabel')}</Label>
                <Input id="pf-output" type="number" min={0} step="any" value={form.outputPerM} onChange={e => { setForm(f => ({ ...f, outputPerM: e.target.value })); setFormErr(null) }} />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="pf-cache-read">{t('pricing.cacheReadLabel')}</Label>
                <Input id="pf-cache-read" type="number" min={0} step="any" value={form.cacheReadPerM} onChange={e => { setForm(f => ({ ...f, cacheReadPerM: e.target.value })); setFormErr(null) }} />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="pf-cache-write">{t('pricing.cacheWriteLabel')}</Label>
                <Input id="pf-cache-write" type="number" min={0} step="any" value={form.cacheWritePerM} onChange={e => { setForm(f => ({ ...f, cacheWritePerM: e.target.value })); setFormErr(null) }} />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="pf-cache-write-1h">{t('pricing.cacheWrite1hLabel')}</Label>
                <Input id="pf-cache-write-1h" type="number" min={0} step="any" value={form.cacheWrite1hPerM} onChange={e => { setForm(f => ({ ...f, cacheWrite1hPerM: e.target.value })); setFormErr(null) }} />
                <p className="text-xs text-muted-foreground">{t('pricing.cacheWrite1hHint')}</p>
              </div>
            </div>
          </div>
          {formErr && <p className="text-sm text-destructive">{formErr}</p>}
          {save.isError && errMsg(save.error) && (
            <p className="text-sm text-destructive">{errMsg(save.error)}</p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setDialogOpen(false)} disabled={save.isPending}>{t('common.cancel')}</Button>
            <Button onClick={submit} disabled={save.isPending}>
              {save.isPending ? t('common.saving') : t('common.save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 图片价对话框 —— */}
      <Dialog open={imgDialogOpen} onOpenChange={o => { if (!o && !imgSave.isPending) setImgDialogOpen(false) }}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{imgEditing ? t('pricing.image.editTitle', { model: imgEditing.Model }) : t('pricing.image.newTitle')}</DialogTitle>
            <DialogDescription>{t('pricing.image.dialogDesc')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1.5">
              <Label htmlFor="im-model">{t('pricing.modelLabel')} <span className="text-destructive">*</span></Label>
              <Input
                id="im-model"
                value={imgForm.model}
                placeholder={t('pricing.modelPlaceholder')}
                onChange={e => setImg('model', e.target.value)}
                disabled={!!imgEditing}
              />
              {imgEditing?.Source === 'litellm' && (
                <p className="text-xs text-muted-foreground">{t('pricing.takeoverHint')}</p>
              )}
            </div>
            <div className="grid grid-cols-1 gap-3">
              <div className="space-y-1.5">
                <Label htmlFor="im-input">{t('pricing.image.inputTokenLabel')}</Label>
                <Input id="im-input" type="number" min={0} step="any" value={imgForm.imgInTokPerM} onChange={e => setImg('imgInTokPerM', e.target.value)} />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="im-output">{t('pricing.image.outputTokenLabel')}</Label>
                <Input id="im-output" type="number" min={0} step="any" value={imgForm.imgOutTokPerM} onChange={e => setImg('imgOutTokPerM', e.target.value)} />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="im-per-image">{t('pricing.image.perImageLabel')}</Label>
                <Input id="im-per-image" type="number" min={0} step="any" value={imgForm.pricePerImage} onChange={e => setImg('pricePerImage', e.target.value)} />
              </div>
            </div>
          </div>
          {imgFormErr && <p className="text-sm text-destructive">{imgFormErr}</p>}
          {imgSave.isError && errMsg(imgSave.error) && (
            <p className="text-sm text-destructive">{errMsg(imgSave.error)}</p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setImgDialogOpen(false)} disabled={imgSave.isPending}>{t('common.cancel')}</Button>
            <Button onClick={imgSubmit} disabled={imgSave.isPending}>
              {imgSave.isPending ? t('common.saving') : t('common.save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 按次价对话框 —— */}
      <Dialog open={fnDialogOpen} onOpenChange={o => { if (!o && !fnSave.isPending) setFnDialogOpen(false) }}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{fnEditing ? t('pricing.function.editTitle', { model: fnEditing.Model }) : t('pricing.function.newTitle')}</DialogTitle>
            <DialogDescription>{t('pricing.function.dialogDesc')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1.5">
              <Label htmlFor="fn-model">{t('pricing.modelLabel')} <span className="text-destructive">*</span></Label>
              <Input
                id="fn-model"
                value={fnForm.model}
                placeholder={t('pricing.modelPlaceholder')}
                onChange={e => setFn('model', e.target.value)}
                disabled={!!fnEditing}
              />
              {fnEditing?.Source === 'litellm' && (
                <p className="text-xs text-muted-foreground">{t('pricing.takeoverHint')}</p>
              )}
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="fn-price">{t('pricing.function.priceLabel')} <span className="text-destructive">*</span></Label>
              <Input id="fn-price" type="number" min={0} step="any" value={fnForm.pricePerCall} onChange={e => setFn('pricePerCall', e.target.value)} />
            </div>
          </div>
          {fnFormErr && <p className="text-sm text-destructive">{fnFormErr}</p>}
          {fnSave.isError && errMsg(fnSave.error) && (
            <p className="text-sm text-destructive">{errMsg(fnSave.error)}</p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setFnDialogOpen(false)} disabled={fnSave.isPending}>{t('common.cancel')}</Button>
            <Button onClick={fnSubmit} disabled={fnSave.isPending}>
              {fnSave.isPending ? t('common.saving') : t('common.save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 删除确认 —— */}
      <Dialog open={!!deleting} onOpenChange={o => { if (!o && !del.isPending) setDeleting(null) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('pricing.deleteTitle')}</DialogTitle>
            <DialogDescription>{t('pricing.deleteDesc', { model: deleting?.Model ?? '' })}</DialogDescription>
          </DialogHeader>
          {del.isError && errMsg(del.error) && (
            <p className="text-sm text-destructive">{errMsg(del.error)}</p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeleting(null)} disabled={del.isPending}>{t('common.cancel')}</Button>
            <Button variant="destructive" onClick={() => deleting && del.mutate(deleting)} disabled={del.isPending}>
              {del.isPending ? t('common.deleting') : t('pricing.deleteConfirm')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!imgDeleting} onOpenChange={o => { if (!o && !imgDel.isPending) setImgDeleting(null) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('pricing.deleteTitle')}</DialogTitle>
            <DialogDescription>{t('pricing.deleteDesc', { model: imgDeleting?.Model ?? '' })}</DialogDescription>
          </DialogHeader>
          {imgDel.isError && errMsg(imgDel.error) && (
            <p className="text-sm text-destructive">{errMsg(imgDel.error)}</p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setImgDeleting(null)} disabled={imgDel.isPending}>{t('common.cancel')}</Button>
            <Button variant="destructive" onClick={() => imgDeleting && imgDel.mutate(imgDeleting)} disabled={imgDel.isPending}>
              {imgDel.isPending ? t('common.deleting') : t('pricing.deleteConfirm')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!fnDeleting} onOpenChange={o => { if (!o && !fnDel.isPending) setFnDeleting(null) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('pricing.deleteTitle')}</DialogTitle>
            <DialogDescription>{t('pricing.deleteDesc', { model: fnDeleting?.Model ?? '' })}</DialogDescription>
          </DialogHeader>
          {fnDel.isError && errMsg(fnDel.error) && (
            <p className="text-sm text-destructive">{errMsg(fnDel.error)}</p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setFnDeleting(null)} disabled={fnDel.isPending}>{t('common.cancel')}</Button>
            <Button variant="destructive" onClick={() => fnDeleting && fnDel.mutate(fnDeleting)} disabled={fnDel.isPending}>
              {fnDel.isPending ? t('common.deleting') : t('pricing.deleteConfirm')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <PriceVariantEditorDialog
        open={!!variantsTarget}
        onOpenChange={o => { if (!o) setVariantsTarget(null) }}
        title={variantsTarget ? t('pricing.variants.title', { model: variantsTarget.Model }) : ''}
        model={variantsTarget?.Model ?? null}
        mode={variantsTarget?.Mode ?? 'token'}
        source={variantsTarget?.Source}
        baseEntry={variantsTarget}
        adapter={variantsAdapter}
      />
    </div>
  )
}
