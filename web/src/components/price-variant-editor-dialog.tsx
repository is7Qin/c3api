// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 价格条件变体编辑器（受控弹窗）：自 web/src/pages/pricing.tsx 的 VariantsDialog
// 抽取而来，供 pricing 页（全局 variants）与分组价格覆盖弹窗（分组规则层）复用
// —— 一条规则编辑器只有这一份实现（spec group-price-override §9.2）。
//
// 数据面经 adapter 注入（不直接认识 prices/variants 或 groups/prices 端点）：
//
//	adapter.fetch()  → PriceVariant[]（服务端行，PascalCase）
//	adapter.save(rows) → 整体替换（rows 为已归一写面行；[] = 删除）
//	adapter.remove() → 删除全部
//
// 行为与抽取前逐位一致（pricing 页零回归）：本地行整体替换、seq 升序首中、效果
// 二选一（倍率 / 覆盖价）、条件折叠区、保存/清除确认；新增能力只在显式 prop
// 打开时出现（copyFromBase / header / confirmUnsavedClose）。
import { useEffect, useRef, useState } from 'react'
import type { ReactNode } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Pencil, Trash2 } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { ApiUnauthorized } from '@/lib/api/client'
import { formatPricePerMillion } from '@/components/fmt'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { toast } from '@/components/ui/toast'
import {
  DOW_KEYS,
  boolsToDowMask,
  condSummary,
  dowMaskToBools,
  effectSummary,
  isUnconditionalRow,
  upsertFromRow,
  variantRowFromAPI,
} from '@/lib/price-variant'
import type { PriceVariantUpsert } from '@/lib/price-variant'
import type { components } from '@/lib/api/schema'

type PriceEntry = components['schemas']['PriceEntry']
type PricingSource = components['schemas']['PricingSource']

export type PriceVariantEditorAdapter = {
  fetch: () => Promise<components['schemas']['PriceVariant'][]>
  save: (rows: PriceVariantUpsert[]) => Promise<unknown>
  remove: () => Promise<unknown>
}

export type PriceVariantEditorDialogProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
  /** 弹窗标题（调用方给完整 i18n 文案，往往含模型名）。 */
  title: string
  model: string | null
  mode: 'token' | 'image' | 'call'
  /** litellm 自动同步行警告（pricing 页）；分组覆盖不传。 */
  source?: PricingSource
  /** 全局基底价（倍率预览 + 「从全局价复制」取值）；缺失 = 自立价覆盖。 */
  baseEntry?: PriceEntry | null
  /** 行编辑器显示「从全局价复制」按钮（分组覆盖编辑器传 true；pricing 页不传保持零变化）。 */
  copyFromBase?: boolean
  /** 弹窗内部顶部附加区（分组覆盖：基底价参考/缺失提示）。 */
  header?: ReactNode
  /** 有未保存修改时关闭需二次确认（分组覆盖传 true；pricing 页保持原行为）。 */
  confirmUnsavedClose?: boolean
  /** 缓存作用域（全局 variants / 分组覆盖各自隔离；默认 'global'）。 */
  queryScope?: string
  adapter: PriceVariantEditorAdapter
  /** 保存/清除成功后（调用方失效自身列表缓存）。 */
  onSaved?: () => void
  savedText?: string
  clearedText?: string
  /** 清除按钮/确认对话框文案（分组覆盖传「清除覆盖」；pricing 页不传保持原文案）。 */
  clearLabel?: string
  clearTitle?: string
  clearDesc?: string
}

const TIME_RE = /^\d{2}:\d{2}$/

export function PriceVariantEditorDialog({
  open,
  onOpenChange,
  title,
  model,
  mode,
  source,
  baseEntry,
  copyFromBase,
  header,
  confirmUnsavedClose,
  queryScope = 'global',
  adapter,
  onSaved,
  savedText,
  clearedText,
  clearLabel,
  clearTitle,
  clearDesc,
}: PriceVariantEditorDialogProps) {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const queryKey = ['price-variants', model, queryScope]
  const enabled = open && !!model
  const { data, isLoading, isError, error } = useQuery({
    queryKey,
    queryFn: () => adapter.fetch(),
    enabled,
  })

  // local editable copy (whole-replace semantics)
  const [localRows, setLocalRows] = useState<PriceVariantUpsert[]>([])
  const [editingSeq, setEditingSeq] = useState<number | null>(null)
  const [seqStr, setSeqStr] = useState('')
  const [serviceTier, setServiceTier] = useState('')
  const [ctxMinStr, setCtxMinStr] = useState('')
  const [ctxMaxStr, setCtxMaxStr] = useState('')
  const [timeStart, setTimeStart] = useState('')
  const [timeEnd, setTimeEnd] = useState('')
  const [dowBools, setDowBools] = useState<boolean[]>(Array(7).fill(false))
  const [multiplierStr, setMultiplierStr] = useState('')
  const [setInputStr, setSetInputStr] = useState('')
  const [setOutputStr, setSetOutputStr] = useState('')
  const [setCacheReadStr, setSetCacheReadStr] = useState('')
  const [setCacheWriteStr, setSetCacheWriteStr] = useState('')
  const [setPricePerCallStr, setSetPricePerCallStr] = useState('')
  const [setImgInStr, setSetImgInStr] = useState('')
  const [setImgOutStr, setSetImgOutStr] = useState('')
  const [setPricePerImageStr, setSetPricePerImageStr] = useState('')
  const [rowErr, setRowErr] = useState<string | null>(null)
  const [clearConfirm, setClearConfirm] = useState(false)
  const [closeConfirm, setCloseConfirm] = useState(false)
  const [effectMode, setEffectMode] = useState<'multiplier' | 'override'>('multiplier')
  const [condOpen, setCondOpen] = useState(false)
  // 打开时的服务端行快照：用于「未保存关闭确认」判定 dirty。初值 = 空行 JSON，
  // 避免「首次加载中（data 未到）关闭」被误判为有未保存修改（code 审 M5）。
  const initialRowsRef = useRef(JSON.stringify([]))

  const resetEditor = () => {
    setSeqStr('')
    setServiceTier('')
    setCtxMinStr('')
    setCtxMaxStr('')
    setTimeStart('')
    setTimeEnd('')
    setDowBools(Array(7).fill(false))
    setCondOpen(false)
    setMultiplierStr('')
    setSetInputStr('')
    setSetOutputStr('')
    setSetCacheReadStr('')
    setSetCacheWriteStr('')
    setSetPricePerCallStr('')
    setSetImgInStr('')
    setSetImgOutStr('')
    setSetPricePerImageStr('')
    setEditingSeq(null)
    setRowErr(null)
    setEffectMode('multiplier')
  }

  // sync server rows → localRows when dialog opens / data changes
  useEffect(() => {
    if (!open) return
    if (!data) return
    const sorted = [...data]
      .sort((a, b) => a.Seq - b.Seq)
      .map(variantRowFromAPI)
    setLocalRows(sorted)
    initialRowsRef.current = JSON.stringify(sorted)
  }, [data, open])

  // clear local state on close
  useEffect(() => {
    if (!open) {
      resetEditor()
      setLocalRows([])
      setClearConfirm(false)
      setCloseConfirm(false)
      initialRowsRef.current = JSON.stringify([])
    }
  }, [open])

  const sortedLocal = [...localRows].sort((a, b) => (a.seq ?? 0) - (b.seq ?? 0))

  const validateDraft = (): string | null => {
    const seqNum = Number(seqStr)
    if (!seqStr || !Number.isInteger(seqNum) || seqNum < 1) return t('pricing.variants.errSeqMin')
    if (localRows.some(r => r.seq === seqNum && r.seq !== editingSeq)) return t('pricing.variants.seqDup', { seq: seqNum })
    if (ctxMinStr !== '' && (!Number.isInteger(Number(ctxMinStr)) || Number(ctxMinStr) < 0)) return t('pricing.variants.errNonNegInt', { field: t('pricing.variants.condCtxMin') })
    if (ctxMaxStr !== '' && (!Number.isInteger(Number(ctxMaxStr)) || Number(ctxMaxStr) < 0)) return t('pricing.variants.errNonNegInt', { field: t('pricing.variants.condCtxMax') })
    if (ctxMinStr !== '' && ctxMaxStr !== '' && Number(ctxMaxStr) <= Number(ctxMinStr)) return `${t('pricing.variants.condCtxMax')} > ${t('pricing.variants.condCtxMin')}`
    if (timeStart !== '' && !TIME_RE.test(timeStart)) return t('pricing.variants.errTimeFmt', { field: t('pricing.variants.condTimeStart') })
    if (timeEnd !== '' && !TIME_RE.test(timeEnd)) return t('pricing.variants.errTimeFmt', { field: t('pricing.variants.condTimeEnd') })
    if (effectMode === 'multiplier') {
      if (multiplierStr === '') return t('pricing.variants.effectNone')
      const n = Number(multiplierStr)
      if (!Number.isFinite(n) || n < 0 || n > 10) return t('pricing.variants.errMultRange', { field: t('pricing.variants.multiplierLabel') })
    } else {
      const isNeg = (s: string) => s !== '' && (!Number.isFinite(Number(s)) || Number(s) < 0)
      if (isNeg(setInputStr)) return t('pricing.variants.errNonNeg', { field: t('pricing.variants.setInput') })
      if (isNeg(setOutputStr)) return t('pricing.variants.errNonNeg', { field: t('pricing.variants.setOutput') })
      if (isNeg(setCacheReadStr)) return t('pricing.variants.errNonNeg', { field: t('pricing.variants.setCacheReadLabel') })
      if (isNeg(setCacheWriteStr)) return t('pricing.variants.errNonNeg', { field: t('pricing.variants.setCacheWriteLabel') })
      if (isNeg(setPricePerCallStr)) return t('pricing.variants.errNonNeg', { field: t('pricing.variants.setPricePerCallLabel') })
      if (isNeg(setImgInStr)) return t('pricing.variants.errNonNeg', { field: t('pricing.variants.setImgInTokLabel') })
      if (isNeg(setImgOutStr)) return t('pricing.variants.errNonNeg', { field: t('pricing.variants.setImgOutTokLabel') })
      if (isNeg(setPricePerImageStr)) return t('pricing.variants.errNonNeg', { field: t('pricing.variants.setPricePerImageLabel') })
      const hasAny = [setInputStr, setOutputStr, setCacheReadStr, setCacheWriteStr, setPricePerCallStr, setImgInStr, setImgOutStr, setPricePerImageStr].some(s => s !== '')
      if (!hasAny) return t('pricing.variants.effectNone')
    }
    return null
  }

  const handleSaveRow = () => {
    const err = validateDraft()
    if (err) { setRowErr(err); return }
    const seqNum = Number(seqStr)
    const dowMask = boolsToDowMask(dowBools)
    const upsert: PriceVariantUpsert = {
      seq: seqNum,
      service_tier: serviceTier || undefined,
      ctx_min: ctxMinStr !== '' ? Number(ctxMinStr) : undefined,
      ctx_max: ctxMaxStr !== '' ? Number(ctxMaxStr) : undefined,
      time_start: timeStart !== '' ? timeStart : undefined,
      time_end: timeEnd !== '' ? timeEnd : undefined,
      dow_mask: dowMask,
      multiplier: effectMode === 'multiplier' ? Number(multiplierStr) : undefined,
      set_input_per_m: effectMode === 'override' && setInputStr !== '' ? Number(setInputStr) : undefined,
      set_output_per_m: effectMode === 'override' && setOutputStr !== '' ? Number(setOutputStr) : undefined,
      set_cache_read_per_m: effectMode === 'override' && setCacheReadStr !== '' ? Number(setCacheReadStr) : undefined,
      set_cache_creation_per_m: effectMode === 'override' && setCacheWriteStr !== '' ? Number(setCacheWriteStr) : undefined,
      set_price_per_call: effectMode === 'override' && setPricePerCallStr !== '' ? Number(setPricePerCallStr) : undefined,
      set_img_in_tok_per_m: effectMode === 'override' && setImgInStr !== '' ? Number(setImgInStr) : undefined,
      set_img_out_tok_per_m: effectMode === 'override' && setImgOutStr !== '' ? Number(setImgOutStr) : undefined,
      set_price_per_image: effectMode === 'override' && setPricePerImageStr !== '' ? Number(setPricePerImageStr) : undefined,
    }
    setLocalRows(prev => {
      let next: PriceVariantUpsert[]
      if (editingSeq != null) next = prev.map(r => (r.seq === editingSeq ? upsert : r))
      else next = [...prev, upsert]
      return next.sort((a, b) => (a.seq ?? 0) - (b.seq ?? 0))
    })
    resetEditor()
  }

  const collapseCond = () => {
    setServiceTier('')
    setCtxMinStr('')
    setCtxMaxStr('')
    setTimeStart('')
    setTimeEnd('')
    setDowBools(Array(7).fill(false))
    setCondOpen(false)
  }

  const handleEditRow = (idx: number) => {
    const r = sortedLocal[idx]
    setEditingSeq(r.seq ?? null)
    setSeqStr(String(r.seq ?? ''))
    setServiceTier(r.service_tier ?? '')
    setCtxMinStr(r.ctx_min != null ? String(r.ctx_min) : '')
    setCtxMaxStr(r.ctx_max != null ? String(r.ctx_max) : '')
    setTimeStart(r.time_start ?? '')
    setTimeEnd(r.time_end ?? '')
    setDowBools(dowMaskToBools(r.dow_mask))
    const bools = dowMaskToBools(r.dow_mask)
    const hasCond = (r.service_tier ?? '') !== '' || (r.ctx_min != null ? String(r.ctx_min) : '') !== '' || (r.ctx_max != null ? String(r.ctx_max) : '') !== '' || (r.time_start ?? '') !== '' || (r.time_end ?? '') !== '' || bools.some(Boolean)
    setCondOpen(hasCond)
    if (r.multiplier != null) {
      setEffectMode('multiplier')
      setMultiplierStr(String(r.multiplier))
      setSetInputStr('')
      setSetOutputStr('')
      setSetCacheReadStr('')
      setSetCacheWriteStr('')
      setSetPricePerCallStr('')
      setSetImgInStr('')
      setSetImgOutStr('')
      setSetPricePerImageStr('')
    } else {
      setEffectMode('override')
      setMultiplierStr('')
      setSetInputStr(r.set_input_per_m != null ? String(r.set_input_per_m) : '')
      setSetOutputStr(r.set_output_per_m != null ? String(r.set_output_per_m) : '')
      setSetCacheReadStr(r.set_cache_read_per_m != null ? String(r.set_cache_read_per_m) : '')
      setSetCacheWriteStr(r.set_cache_creation_per_m != null ? String(r.set_cache_creation_per_m) : '')
      setSetPricePerCallStr(r.set_price_per_call != null ? String(r.set_price_per_call) : '')
      setSetImgInStr(r.set_img_in_tok_per_m != null ? String(r.set_img_in_tok_per_m) : '')
      setSetImgOutStr(r.set_img_out_tok_per_m != null ? String(r.set_img_out_tok_per_m) : '')
      setSetPricePerImageStr(r.set_price_per_image != null ? String(r.set_price_per_image) : '')
    }
    setRowErr(null)
  }

  const handleRemoveRow = (seqVal: number) => {
    setLocalRows(prev => prev.filter(r => r.seq !== seqVal))
    if (editingSeq === seqVal) resetEditor()
  }

  const putMut = useMutation({
    mutationFn: () => adapter.save(localRows.map(upsertFromRow)),
    onSuccess: () => {
      // 空列表保存 = 删除覆盖（服务端 §4.5②）：toast 按实际动作区分（清除 vs 保存）。
      // pricing 页不传 clearedText ⇒ 沿用既有 saved 文案（行为不变）。
      const title = localRows.length === 0
        ? (clearedText ?? t('pricing.variants.saved'))
        : (savedText ?? t('pricing.variants.saved'))
      toast.add({ title, type: 'success' })
      qc.invalidateQueries({ queryKey })
      qc.invalidateQueries({ queryKey: ['prices'] })
      onOpenChange(false)
      onSaved?.()
    },
    onError: (e: Error) => toast.add({ title: e.message, type: 'error' }),
  })
  const delMut = useMutation({
    mutationFn: () => adapter.remove(),
    onSuccess: () => {
      toast.add({ title: clearedText ?? t('pricing.variants.cleared'), type: 'success' })
      qc.invalidateQueries({ queryKey })
      qc.invalidateQueries({ queryKey: ['prices'] })
      setLocalRows([])
      setClearConfirm(false)
      onOpenChange(false)
      onSaved?.()
    },
    onError: (e: Error) => toast.add({ title: e.message, type: 'error' }),
  })

  const errMsg = (e: unknown): string | null => {
    if (e instanceof ApiUnauthorized) return null
    if (e instanceof Error) return e.message
    return null
  }

  // 编辑器草稿里是否有未写回本地行的输入（关闭确认用）。
  const draftDirty = [
    seqStr,
    serviceTier,
    ctxMinStr,
    ctxMaxStr,
    timeStart,
    timeEnd,
    multiplierStr,
    setInputStr,
    setOutputStr,
    setCacheReadStr,
    setCacheWriteStr,
    setPricePerCallStr,
    setImgInStr,
    setImgOutStr,
    setPricePerImageStr,
  ].some(v => v !== '') || dowBools.some(Boolean) || editingSeq != null || effectMode !== 'multiplier' || condOpen

  const requestClose = () => {
    if (putMut.isPending || delMut.isPending) return
    if (confirmUnsavedClose && (draftDirty || JSON.stringify(sortedLocal) !== initialRowsRef.current)) {
      setCloseConfirm(true)
      return
    }
    onOpenChange(false)
  }

  // 从全局价复制（分组覆盖用）：把基底价按 mode 写入「覆盖价」效果区。
  const copyBaseIntoDraft = () => {
    if (!baseEntry) return
    setEffectMode('override')
    setMultiplierStr('')
    const str = (v: number | null | undefined) => (v == null ? '' : String(v))
    if (mode === 'call') {
      setSetPricePerCallStr(str(baseEntry.PricePerCall))
      setSetInputStr('')
      setSetOutputStr('')
      setSetCacheReadStr('')
      setSetCacheWriteStr('')
      setSetImgInStr('')
      setSetImgOutStr('')
      setSetPricePerImageStr('')
    } else if (mode === 'image') {
      setSetImgInStr(str(baseEntry.ImgInTokPerM))
      setSetImgOutStr(str(baseEntry.ImgOutTokPerM))
      setSetPricePerImageStr(str(baseEntry.PricePerImage))
      setSetInputStr('')
      setSetOutputStr('')
      setSetCacheReadStr('')
      setSetCacheWriteStr('')
      setSetPricePerCallStr('')
    } else {
      setSetInputStr(str(baseEntry.InputPerM))
      setSetOutputStr(str(baseEntry.OutputPerM))
      setSetCacheReadStr(str(baseEntry.CacheReadPerM))
      setSetCacheWriteStr(str(baseEntry.CacheWritePerM))
      setSetPricePerCallStr('')
      setSetImgInStr('')
      setSetImgOutStr('')
      setSetPricePerImageStr('')
    }
    setRowErr(null)
  }

  // 仅以基底价演示倍率效果，不在前端解析档位价。
  const previewMultVal = Number(multiplierStr)
  const previewMultValid = multiplierStr !== '' && Number.isFinite(previewMultVal) && previewMultVal >= 0 && previewMultVal <= 10
  // 预览值是 **USD/1M tokens**（API 的 `input_per_m` 就是 USD，服务端边界用
  // `httpface.UnitsToUSD` 换算），因此按该口径格式化：手写 `toFixed(4)` 既没有 $
  // 也没有 /M，且小于 $0.0001/M 时一律显示 0.0000（新单位下小额是常态，spec
  // money-unit-scale §8 的同一类显示 bug）；`formatPricePerMillion` 是 9 位去尾零。
  const previewInput = previewMultValid && baseEntry?.InputPerM != null ? (baseEntry.InputPerM * previewMultVal) : null
  const previewOutput = previewMultValid && baseEntry?.OutputPerM != null ? (baseEntry.OutputPerM * previewMultVal) : null

  return (
    <>
      <Dialog open={open} onOpenChange={o => { if (!o) requestClose(); else onOpenChange(true) }}>
        <DialogContent className="sm:max-w-2xl max-h-[85vh] flex flex-col overflow-hidden">
          <DialogHeader className="min-w-0 pr-8">
            <DialogTitle className="truncate leading-normal" title={title}>{title}</DialogTitle>
            <DialogDescription>{t('pricing.variants.dialogDesc')}</DialogDescription>
          </DialogHeader>
          <ScrollArea className="flex-1 min-h-0">

          {source === 'litellm' && (
            <div className="rounded-md border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-sm text-amber-700 dark:text-amber-300">
              {t('pricing.variants.litellmWarn')}
            </div>
          )}

          {header}

          {/* list section */}
          <div className="space-y-2">
            <div className="flex items-center justify-between">
              <span className="text-sm font-medium">{t('pricing.variants.hint')}</span>
              <span className="text-xs text-muted-foreground">{t('pricing.variants.countLabel', { count: sortedLocal.length })}</span>
            </div>
            {isLoading ? (
              <div className="space-y-2">
                {Array.from({ length: 3 }).map((_, i) => <Skeleton key={i} className="h-10" />)}
              </div>
            ) : isError ? (
              <p className="text-sm text-destructive">{t('pricing.variants.loadFailed', { message: errMsg(error) ?? '' })}</p>
            ) : sortedLocal.length === 0 ? (
              <p className="text-sm text-muted-foreground py-2">{t('pricing.variants.empty')}</p>
            ) : (
              <Table containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
                <TableHeader>
                  <TableRow>
                    <TableHead>{t('pricing.variants.tableSeq')}</TableHead>
                    <TableHead>{t('pricing.variants.tableCond')}</TableHead>
                    <TableHead>{t('pricing.variants.tableEffect')}</TableHead>
                    <TableHead className="text-right">{t('pricing.variants.tableActions')}</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody className="[&_td]:py-2">
                  {sortedLocal.map(r => (
                    <TableRow key={r.seq}>
                      <TableCell className="font-mono text-sm">{r.seq}</TableCell>
                      <TableCell className="text-xs max-w-64 whitespace-normal" title={condSummary(t, r)}>{condSummary(t, r)}</TableCell>
                      <TableCell className="text-xs whitespace-normal">
                        {effectSummary(r)}
                        {copyFromBase && !baseEntry && isUnconditionalRow(r) && (
                          <span className="ml-2 text-[11px] text-muted-foreground">{t('pricing.variants.unconditionalBaseTag')}</span>
                        )}
                      </TableCell>
                      <TableCell className="text-right">
                        <div className="flex justify-end gap-1">
                          <Button variant="ghost" size="icon-sm" title={t('pricing.variants.editAction')} onClick={() => handleEditRow(sortedLocal.indexOf(r))}><Pencil className="size-3.5" /></Button>
                          <Button variant="ghost" size="icon-sm" className="text-destructive" title={t('pricing.variants.remove')} onClick={() => handleRemoveRow(r.seq!)}><Trash2 className="size-3.5" /></Button>
                        </div>
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
            <p className="text-xs text-muted-foreground">{t('pricing.variants.hint')}</p>
          </div>

          {/* row editor */}
          <div className="space-y-3 rounded-lg border p-3">
            <p className="text-sm font-medium">{editingSeq != null ? t('pricing.variants.edit') : t('pricing.variants.add')}</p>
            <div className="space-y-1.5">
              <Label htmlFor="var-seq">{t('pricing.variants.seqLabel')} <span className="text-destructive">*</span></Label>
              <Input id="var-seq" type="number" min={1} step={1} value={seqStr} onChange={e => { setSeqStr(e.target.value); setRowErr(null) }} placeholder="1" />
            </div>

            {/* 效果区 radio 二选一 */}
            <div className="space-y-2">
              <div className="flex items-center justify-between gap-2">
                <Label>{t('pricing.variants.effectModeLabel')}</Label>
                {copyFromBase && baseEntry && (
                  <Button variant="outline" size="sm" onClick={copyBaseIntoDraft}>{t('pricing.variants.copyFromBase')}</Button>
                )}
              </div>
              <div className="flex gap-4">
                <label className="flex items-center gap-2 text-sm cursor-pointer">
                  <input type="radio" name="var-effect" checked={effectMode === 'multiplier'} onChange={() => setEffectMode('multiplier')} className="size-4" />
                  {t('pricing.variants.effectMultiplier')}
                </label>
                <label className="flex items-center gap-2 text-sm cursor-pointer">
                  <input type="radio" name="var-effect" checked={effectMode === 'override'} onChange={() => setEffectMode('override')} className="size-4" />
                  {t('pricing.variants.effectOverride')}
                </label>
              </div>
              {copyFromBase && baseEntry && mode === 'token' && (
                <p className="text-xs text-muted-foreground">{t('pricing.variants.groupEffectHint')}</p>
              )}
              {effectMode === 'multiplier' ? (
                <div className="space-y-1.5">
                  <Label htmlFor="var-multiplier">{t('pricing.variants.multiplierLabel')}</Label>
                  <Input id="var-multiplier" type="number" min={0} max={10} step="any" value={multiplierStr} onChange={e => { setMultiplierStr(e.target.value); setRowErr(null) }} placeholder="1.5" />
                  {(previewInput != null || previewOutput != null) && previewMultValid && (
                    <p className="text-xs text-muted-foreground">
                      {t('pricing.variants.baseExample')}{' '}
                      {previewInput != null && t('pricing.variants.exampleInput', { value: formatPricePerMillion(previewInput) })}
                      {previewInput != null && previewOutput != null && ' · '}
                      {previewOutput != null && t('pricing.variants.exampleOutput', { value: formatPricePerMillion(previewOutput) })}
                    </p>
                  )}
                </div>
              ) : mode === 'call' ? (
                <div className="space-y-1.5">
                  <Label htmlFor="var-call">{t('pricing.variants.setPricePerCallLabel')}</Label>
                  <Input id="var-call" type="number" min={0} step="any" value={setPricePerCallStr} onChange={e => { setSetPricePerCallStr(e.target.value); setRowErr(null) }} placeholder="0.01" />
                </div>
              ) : mode === 'image' ? (
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <div className="space-y-1.5">
                    <Label htmlFor="var-img-in">{t('pricing.variants.setImgInTokLabel')}</Label>
                    <Input id="var-img-in" type="number" min={0} step="any" value={setImgInStr} onChange={e => { setSetImgInStr(e.target.value); setRowErr(null) }} placeholder="0.001" />
                  </div>
                  <div className="space-y-1.5">
                    <Label htmlFor="var-img-out">{t('pricing.variants.setImgOutTokLabel')}</Label>
                    <Input id="var-img-out" type="number" min={0} step="any" value={setImgOutStr} onChange={e => { setSetImgOutStr(e.target.value); setRowErr(null) }} placeholder="0.002" />
                  </div>
                  <div className="space-y-1.5">
                    <Label htmlFor="var-per-img">{t('pricing.variants.setPricePerImageLabel')}</Label>
                    <Input id="var-per-img" type="number" min={0} step="any" value={setPricePerImageStr} onChange={e => { setSetPricePerImageStr(e.target.value); setRowErr(null) }} placeholder="0.02" />
                  </div>
                </div>
              ) : (
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <div className="space-y-1.5">
                    <Label htmlFor="var-in">{t('pricing.variants.setInputLabel')}</Label>
                    <Input id="var-in" type="number" min={0} step="any" value={setInputStr} onChange={e => { setSetInputStr(e.target.value); setRowErr(null) }} placeholder="0.001" />
                  </div>
                  <div className="space-y-1.5">
                    <Label htmlFor="var-out">{t('pricing.variants.setOutputLabel')}</Label>
                    <Input id="var-out" type="number" min={0} step="any" value={setOutputStr} onChange={e => { setSetOutputStr(e.target.value); setRowErr(null) }} placeholder="0.002" />
                  </div>
                  <div className="space-y-1.5">
                    <Label htmlFor="var-cache-read">{t('pricing.variants.setCacheReadLabel')}</Label>
                    <Input id="var-cache-read" type="number" min={0} step="any" value={setCacheReadStr} onChange={e => { setSetCacheReadStr(e.target.value); setRowErr(null) }} placeholder="0.0005" />
                  </div>
                  <div className="space-y-1.5">
                    <Label htmlFor="var-cache-write">{t('pricing.variants.setCacheWriteLabel')}</Label>
                    <Input id="var-cache-write" type="number" min={0} step="any" value={setCacheWriteStr} onChange={e => { setSetCacheWriteStr(e.target.value); setRowErr(null) }} placeholder="0.001" />
                  </div>
                </div>
              )}
            </div>

            {/* 条件区收缩 */}
            {!condOpen ? (
              <div className="flex items-center justify-between rounded-md border border-dashed px-3 py-2">
                <span className="text-sm text-muted-foreground">{t('pricing.variants.condCollapsed')}</span>
                <Button variant="ghost" size="sm" onClick={() => setCondOpen(true)}>{t('pricing.variants.condConfigure')}</Button>
              </div>
            ) : (
              <div className="space-y-3">
                <div className="flex items-center justify-between">
                  <p className="text-xs text-muted-foreground">{t('pricing.variants.condRangeHint')}</p>
                  <Button variant="ghost" size="sm" onClick={collapseCond}>{t('pricing.variants.condCollapse')}</Button>
                </div>
                <div className="space-y-1.5">
                  <p className="text-xs font-medium text-muted-foreground">{t('pricing.variants.groupTier')}</p>
                  <div className="grid grid-cols-1 gap-3">
                    <div className="space-y-1.5">
                      <Label>{t('pricing.variants.tierLabel')}</Label>
                      <Select value={serviceTier || '__any'} items={{ __any: t('pricing.variants.tierWildcard'), priority: t('pricing.variants.tierPriority'), flex: t('pricing.variants.tierFlex'), fast: t('pricing.variants.tierFast'), ultrafast: t('pricing.variants.tierUltrafast') }} onValueChange={v => { setServiceTier(v === '__any' ? '' : v); setRowErr(null) }}>
                        <SelectTrigger><SelectValue placeholder={t('pricing.variants.tierWildcard')} /></SelectTrigger>
                        <SelectContent>
                          <SelectItem value="__any" label={t('pricing.variants.tierWildcard')}>{t('pricing.variants.tierWildcard')}</SelectItem>
                          <SelectItem value="priority" label={t('pricing.variants.tierPriority')}>{t('pricing.variants.tierPriority')}</SelectItem>
                          <SelectItem value="flex" label={t('pricing.variants.tierFlex')}>{t('pricing.variants.tierFlex')}</SelectItem>
                          <SelectItem value="fast" label={t('pricing.variants.tierFast')}>{t('pricing.variants.tierFast')}</SelectItem>
                          <SelectItem value="ultrafast" label={t('pricing.variants.tierUltrafast')}>{t('pricing.variants.tierUltrafast')}</SelectItem>
                        </SelectContent>
                      </Select>
                    </div>
                  </div>
                </div>
                <div className="space-y-1.5">
                  <p className="text-xs font-medium text-muted-foreground">{t('pricing.variants.groupTokenRange')}</p>
                  {mode === 'token' && <p className="text-xs text-muted-foreground">{t('pricing.variants.textRangeHint')}</p>}
                  <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                    <div className="space-y-1.5">
                      <Label htmlFor="var-ctx-min">{t('pricing.variants.ctxMinLabel')}</Label>
                      <Input id="var-ctx-min" type="number" min={0} step={1} value={ctxMinStr} onChange={e => { setCtxMinStr(e.target.value); setRowErr(null) }} placeholder="0" />
                    </div>
                    <div className="space-y-1.5">
                      <Label htmlFor="var-ctx-max">{t('pricing.variants.ctxMaxLabel')}</Label>
                      <Input id="var-ctx-max" type="number" min={0} step={1} value={ctxMaxStr} onChange={e => { setCtxMaxStr(e.target.value); setRowErr(null) }} placeholder="0" />
                    </div>
                  </div>
                </div>
                <div className="space-y-1.5">
                  <p className="text-xs font-medium text-muted-foreground">{t('pricing.variants.groupWindow')}</p>
                  <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                    <div className="space-y-1.5">
                      <Label htmlFor="var-time-start">{t('pricing.variants.timeStartLabel')}</Label>
                      <Input id="var-time-start" value={timeStart} onChange={e => { setTimeStart(e.target.value); setRowErr(null) }} placeholder="09:00" />
                    </div>
                    <div className="space-y-1.5">
                      <Label htmlFor="var-time-end">{t('pricing.variants.timeEndLabel')}</Label>
                      <Input id="var-time-end" value={timeEnd} onChange={e => { setTimeEnd(e.target.value); setRowErr(null) }} placeholder="18:00" />
                    </div>
                  </div>
                  <div className="space-y-1.5">
                    <Label>{t('pricing.variants.dowLabel')}</Label>
                    <div className="flex flex-wrap gap-2">
                      {DOW_KEYS.map((k, i) => (
                        <label key={k} className="flex items-center gap-1.5 text-sm">
                          <Checkbox checked={dowBools[i]} onCheckedChange={v => setDowBools(b => { const n = [...b]; n[i] = !!v; return n })} />
                          {t(`pricing.variants.${k}`)}
                        </label>
                      ))}
                    </div>
                  </div>
                </div>
              </div>
            )}

            {rowErr && <p className="text-sm text-destructive">{rowErr}</p>}
            <div className="flex gap-2">
              <Button variant="outline" onClick={handleSaveRow}>{editingSeq != null ? t('pricing.variants.edit') : t('pricing.variants.add')}</Button>
              {editingSeq != null && (
                <Button variant="ghost" onClick={resetEditor}>{t('pricing.variants.cancelEdit')}</Button>
              )}
            </div>
          </div>

          {putMut.isError && errMsg(putMut.error) && <p className="text-sm text-destructive">{errMsg(putMut.error)}</p>}
          </ScrollArea>

          <DialogFooter className="gap-2">
            {/* 加载失败时禁用写面：空的 localRows 不等于"没有规则"，保存会把覆盖整体删除（code 审 M10）。 */}
            <Button variant="outline" onClick={() => setClearConfirm(true)} disabled={delMut.isPending || putMut.isPending || isError} className="mr-auto">
              {clearLabel ?? t('pricing.variants.clear')}
            </Button>
            <Button variant="outline" onClick={requestClose} disabled={putMut.isPending || delMut.isPending}>{t('common.cancel')}</Button>
            <Button onClick={() => putMut.mutate()} disabled={putMut.isPending || isError}>
              {putMut.isPending ? t('pricing.variants.saving') : t('pricing.variants.saveAll')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* 清除确认（pricing 页既有 + 分组覆盖「清除覆盖」同款二次确认） */}
      <Dialog open={clearConfirm} onOpenChange={o => { if (!o && !delMut.isPending) setClearConfirm(false) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{clearTitle ?? t('pricing.variants.clearTitle')}</DialogTitle>
            <DialogDescription>{clearDesc ?? t('pricing.variants.clearConfirm', { model: model ?? '' })}</DialogDescription>
          </DialogHeader>
          {delMut.isError && errMsg(delMut.error) && <p className="text-sm text-destructive">{errMsg(delMut.error)}</p>}
          <DialogFooter>
            <Button variant="outline" onClick={() => setClearConfirm(false)} disabled={delMut.isPending}>{t('common.cancel')}</Button>
            <Button variant="destructive" onClick={() => delMut.mutate()} disabled={delMut.isPending}>
              {delMut.isPending ? t('pricing.variants.clearing') : (clearLabel ?? t('pricing.variants.clear'))}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* 未保存关闭确认（仅 confirmUnsavedClose；pricing 页不启用） */}
      {confirmUnsavedClose && (
        <Dialog open={closeConfirm} onOpenChange={setCloseConfirm}>
          <DialogContent className="sm:max-w-sm">
            <DialogHeader>
              <DialogTitle>{t('pricing.variants.unsavedTitle')}</DialogTitle>
              <DialogDescription>{t('pricing.variants.unsavedDesc')}</DialogDescription>
            </DialogHeader>
            <DialogFooter>
              <Button variant="outline" onClick={() => setCloseConfirm(false)}>{t('common.cancel')}</Button>
              <Button variant="destructive" onClick={() => { setCloseConfirm(false); onOpenChange(false) }}>
                {t('pricing.variants.unsavedConfirm')}
              </Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      )}
    </>
  )
}
