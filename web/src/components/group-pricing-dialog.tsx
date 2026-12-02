// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 分组价格覆盖弹窗（spec group-price-override §9.2 + A12）：组列表行「价格」按钮的
// 目标。主视图 = 复用 pricing 页列表能力（搜索/mode/source/provider/分页）的**全量
// 价表** + 「覆盖」列 + 「配置覆盖」；顶部开关切稀疏视图（GET /groups/{id}/prices
// 返回的覆盖集合，不依赖分页）；「新增模型覆盖」= 全局价表没有的模型的自立价入口。
//
// 规则编辑器复用 components/price-variant-editor-dialog（adapter 注入分组端点），
// 只有一份规则编辑实现——不复制条件/效果表单。
//
// 合成/写面语义全部在服务端（service 是唯一校验权威）：本层只做交互、客户端预检
// （立即提示）与服务端 400 原文 toast 映射。
import { useEffect, useMemo, useRef, useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Plus, SlidersHorizontal } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { api } from '@/App'
import { ApiError, ApiUnauthorized } from '@/lib/api/client'
import { PriceVariantEditorDialog } from '@/components/price-variant-editor-dialog'
import type { PriceVariantEditorAdapter } from '@/components/price-variant-editor-dialog'
import { PricingListShell, formatUsd } from '@/components/pricing-list-shell'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Switch } from '@/components/ui/switch'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { toast } from '@/components/ui/toast'
import { formatDateTime, formatPricePerMillion } from '@/components/fmt'
import { isUnconditionalRow, pinUnconditionalLast } from '@/lib/price-variant'
import type { PriceVariantUpsert } from '@/lib/price-variant'
import { usePricingList } from '@/lib/use-pricing-list'
import type { components } from '@/lib/api/schema'

type Group = components['schemas']['Group']
type PriceEntry = components['schemas']['PriceEntry']
type GroupPriceOverride = components['schemas']['GroupPriceOverride']
type PricingMode = 'token' | 'image' | 'call'

type EditorTarget = {
  model: string
  baseEntry: PriceEntry | null
  mode: PricingMode
}

// 基底价参考的取值格式化（USD 展示；perM 用统一 $x/M 口径）。
const usd = (v: number | null | undefined): string => (v == null ? '—' : `$${v}`)

export function GroupPricingDialog({
  open,
  onOpenChange,
  group,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  group: Group | null
}) {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const groupID = group?.ID ?? 0
  const [tab, setTab] = useState<PricingMode>('token')
  const [onlyOverridden, setOnlyOverridden] = useState(false)
  const [addOpen, setAddOpen] = useState(false)
  const [addModel, setAddModel] = useState('')
  const [addMode, setAddMode] = useState<PricingMode>('token')
  const [addErr, setAddErr] = useState<string | null>(null)
  const [editorTarget, setEditorTarget] = useState<EditorTarget | null>(null)

  // 每次打开/关闭/换组递增请求代际：openEditorForModel 的迟到响应按代际丢弃
  // （spec 审 M-5 / code 审 M6：关闭父弹窗后不得把编辑器挂到别组）；打开时重置视图状态。
  const reqIdRef = useRef(0)
  useEffect(() => {
    reqIdRef.current += 1
    setEditorTarget(null)
    if (!open) return
    setTab('token')
    setOnlyOverridden(false)
    setAddOpen(false)
    setAddModel('')
    setAddErr(null)
  }, [open, groupID])

  // 全量价表：三 mode 列表能力复用（仅当前 tab / 非稀疏视图时启用，避免无谓请求）。
  const tokenList = usePricingList('token', open && !onlyOverridden && tab === 'token')
  const imageList = usePricingList('image', open && !onlyOverridden && tab === 'image')
  const callList = usePricingList('call', open && !onlyOverridden && tab === 'call')

  // 覆盖数据：弹窗打开**一次** GET /groups/{id}/prices（稀疏集合，客户端按 model join）。
  const overridesQuery = useQuery({
    queryKey: ['group-price-overrides', groupID],
    queryFn: () => api.listGroupPriceOverrides(groupID),
    enabled: open && groupID > 0,
  })
  const overrideByModel = useMemo(() => {
    const m = new Map<string, GroupPriceOverride>()
    for (const row of overridesQuery.data?.Rows ?? []) m.set(row.Model, row)
    return m
  }, [overridesQuery.data])
  const overrideCount = (model: string) => overrideByModel.get(model)?.Rules.length ?? 0
  const sparseRows = useMemo(
    () => [...overrideByModel.values()].sort((a, b) => a.Model.localeCompare(b.Model)),
    [overrideByModel],
  )

  const invalidateOverrides = () => qc.invalidateQueries({ queryKey: ['group-price-overrides', groupID] })

  // 打开编辑器（新增模型覆盖 / 稀疏视图补丁行重开路径）：以 DB 权威
  // GET /prices/entry 判定基底是否存在（§4.4.8 基底事后出现 → 自动降级为补丁型，
  // 编辑器按基底存在处理、不发送 mode）。await 后校验请求代际，丢弃迟到响应
  // （spec 审 M-5 / code 审 M6）。主列表行的「配置覆盖」不走 GET（见 openEditorForEntry）。
  const openEditorForModel = async (model: string, fallbackMode: PricingMode) => {
    const trimmed = model.trim()
    if (!groupID || !trimmed) return
    const reqId = ++reqIdRef.current // 每次打开各自占一个新代际：并发打开时迟到响应不得覆盖后开的编辑器
    try {
      const entry = await api.getPriceEntry(trimmed)
      if (reqIdRef.current !== reqId) return // 父弹窗已关闭/已换组：丢弃迟到响应
      setEditorTarget({ model: trimmed, baseEntry: entry, mode: (entry.Mode ?? fallbackMode) as PricingMode })
    } catch (e) {
      if (reqIdRef.current !== reqId) return
      if (e instanceof ApiError && e.status === 404) {
        setEditorTarget({ model: trimmed, baseEntry: null, mode: fallbackMode })
        return
      }
      if (e instanceof ApiUnauthorized) return
      toastError((e as Error).message)
    }
  }
  // 主列表行「配置覆盖」：基底 = 该列表行（同源 DB 读的价格快照投影），与 GET 权威
  // 收敛（基底存在 ⇒ 编辑器不发送 mode）。
  const openEditorForEntry = (entry: PriceEntry) => {
    setEditorTarget({ model: entry.Model, baseEntry: entry, mode: (entry.Mode ?? 'token') as PricingMode })
  }
  const openEditorForOverride = (row: GroupPriceOverride) => {
    if (row.Mode) {
      // 读面 Mode 非空 = 全局基底缺失的自立价覆盖。
      setEditorTarget({ model: row.Model, baseEntry: null, mode: row.Mode as PricingMode })
      return
    }
    // 补丁型：按 DB 权威取全局基底价（mode 取基底 mode）。
    void openEditorForModel(row.Model, 'token')
  }

  const toastError = (message: string) => {
    toast.add({ title: message, type: 'error' })
  }

  // 编辑器适配器：分组端点 + 自立价保存前归一（服务端仍为唯一校验权威）。
  const editorAdapter = useMemo<PriceVariantEditorAdapter | null>(() => {
    if (!editorTarget || groupID <= 0) return null
    const { model, baseEntry, mode } = editorTarget
    return {
      fetch: async () => (await api.getGroupPriceOverride(groupID, model)).Rules ?? [],
      save: async (rows: PriceVariantUpsert[]) => {
        if (rows.length === 0) {
          // 空列表 = 删除覆盖（服务端 §4.5② 同语义；比在规则编辑器里点「清除」更直观）。
          return api.putGroupPriceOverride(groupID, model, { rules: [] })
        }
        if (baseEntry) {
          // 基底存在：不发送 mode（发送也会被写库归一为 NULL）；rules:[] = 删除。
          return api.putGroupPriceOverride(groupID, model, { rules: rows })
        }
        // 自立价：要求恰一条完整无条件规则，并自动排为最后一条 seq（§9.2）；
        // 与 service ④b–④g 同口径的客户端预检只为就地提示，最终仍以服务端 400 为准。
        const pinned = pinUnconditionalLast(rows)
        const uncond = pinned.filter(isUnconditionalRow)
        if (uncond.length !== 1) throw new Error(t('groups.pricing.requiresUnconditional'))
        const u = uncond[0]
        if (u.multiplier != null) throw new Error(t('groups.pricing.baseNoMultiplier'))
        const complete =
          mode === 'call'
            ? u.set_price_per_call != null
            : mode === 'image'
              ? u.set_img_in_tok_per_m != null || u.set_img_out_tok_per_m != null || u.set_price_per_image != null
              : u.set_input_per_m != null && u.set_output_per_m != null
        if (!complete) throw new Error(t('groups.pricing.incompleteBase'))
        return api.putGroupPriceOverride(groupID, model, { mode, rules: pinned })
      },
      remove: () => api.deleteGroupPriceOverride(groupID, model),
    }
  }, [editorTarget, groupID, t])

  const title = group ? `${group.Name} · ${t('groups.pricing.title')}` : t('groups.pricing.title')
  const multText = String(group?.PriceMultiplier ?? 1)

  // 价表行（覆盖列 + 配置覆盖动作）——三 mode 共用一段渲染，列数由各 tab header 决定。
  const overrideCell = (model: string) => {
    if (overridesQuery.isLoading) {
      // 覆盖集合加载中：骨架占位（spec 审 M-6：§9.2 要求加载骨架而非单行文字）。
      return <TableCell className="text-xs"><Skeleton className="h-4 w-10" /></TableCell>
    }
    const n = overrideCount(model)
    return <TableCell className="text-xs tabular-nums">{n > 0 ? t('groups.pricing.overrideCount', { count: n }) : '—'}</TableCell>
  }
  const actionCell = (entry: PriceEntry) => (
    <TableCell className="text-right">
      <Button variant="ghost" size="icon-sm" title={t('groups.pricing.configure')} data-od-id="group-pricing-configure" onClick={() => openEditorForEntry(entry)}>
        <SlidersHorizontal />
      </Button>
    </TableCell>
  )

  return (
    <>
      <Dialog open={open} onOpenChange={o => { if (!o) onOpenChange(false) }}>
        <DialogContent className="sm:max-w-6xl max-h-[85vh] flex flex-col overflow-hidden">
          <DialogHeader className="min-w-0 pr-8">
            <DialogTitle className="truncate leading-normal" title={title}>{title}</DialogTitle>
            <DialogDescription>{t('groups.pricing.desc', { mult: multText })}</DialogDescription>
          </DialogHeader>

          <div className="flex flex-wrap items-center gap-3">
            <label className="flex items-center gap-2 text-sm">
              <Switch checked={onlyOverridden} onCheckedChange={setOnlyOverridden} />
              {t('groups.pricing.onlyOverridden')}
            </label>
            <Button size="sm" onClick={() => { setAddModel(''); setAddErr(null); setAddMode('token'); setAddOpen(true) }}>
              <Plus /> {t('groups.pricing.newOverride')}
            </Button>
            {overridesQuery.isError && (
              <span className="text-xs text-destructive">
                {t('groups.pricing.loadOverridesFailed', { message: overridesQuery.error instanceof Error ? overridesQuery.error.message : String(overridesQuery.error) })}
              </span>
            )}
          </div>

          <ScrollArea className="flex-1 min-h-0 pr-1">
            {onlyOverridden ? (
              overridesQuery.isLoading ? (
                <div className="space-y-2 pt-2">
                  {Array.from({ length: 3 }).map((_, i) => <Skeleton key={i} className="h-10" />)}
                </div>
              ) : sparseRows.length === 0 ? (
                <p className="py-10 text-center text-sm text-muted-foreground">{t('groups.pricing.noOverrides')}</p>
              ) : (
                <Table containerClassName="overflow-x-visible">
                  <TableHeader>
                    <TableRow>
                      <TableHead>{t('groups.pricing.table.model')}</TableHead>
                      <TableHead>{t('groups.pricing.table.mode')}</TableHead>
                      <TableHead>{t('groups.pricing.table.rules')}</TableHead>
                      <TableHead className="text-right">{t('groups.pricing.table.actions')}</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {sparseRows.map(row => (
                      <TableRow key={row.Model}>
                        <TableCell className="max-w-64 truncate font-mono text-sm" title={row.Model}>{row.Model}</TableCell>
                        <TableCell className="text-xs">
                          {row.Mode ? t(`groups.pricing.mode.${row.Mode}`) : t('groups.pricing.modePatch')}
                        </TableCell>
                        <TableCell className="text-xs tabular-nums">{t('groups.pricing.overrideCount', { count: row.Rules.length })}</TableCell>
                        <TableCell className="text-right">
                          <Button variant="ghost" size="icon-sm" title={t('groups.pricing.configure')} data-od-id="group-pricing-configure" onClick={() => openEditorForOverride(row)}>
                            <SlidersHorizontal />
                          </Button>
                        </TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              )
            ) : (
              <Tabs value={tab} onValueChange={v => { if (v === 'token' || v === 'image' || v === 'call') setTab(v) }}>
                <TabsList className="w-full">
                  <TabsTrigger value="token" className="flex-1">{t('pricing.tabs.text')}</TabsTrigger>
                  <TabsTrigger value="image" className="flex-1">{t('pricing.tabs.image')}</TabsTrigger>
                  <TabsTrigger value="call" className="flex-1">{t('pricing.tabs.function')}</TabsTrigger>
                </TabsList>

                <TabsContent value="token" className="space-y-4 pt-4">
                  <PricingListShell
                    list={tokenList}
                    header={
                      <>
                        <TableHead>{t('pricing.table.model')}</TableHead>
                        <TableHead className="text-right">{t('pricing.table.prompt')}</TableHead>
                        <TableHead className="text-right">{t('pricing.table.completion')}</TableHead>
                        <TableHead className="text-right">{t('pricing.table.cacheRead')}</TableHead>
                        <TableHead className="text-right">{t('pricing.table.cacheWrite')}</TableHead>
                        <TableHead className="text-right" title="USD/1M tokens">{t('pricing.table.cacheWrite1h')}</TableHead>
                        <TableHead>{t('pricing.table.source')}</TableHead>
                        <TableHead>{t('pricing.table.provider')}</TableHead>
                        <TableHead>{t('pricing.table.updatedAt')}</TableHead>
                        <TableHead>{t('groups.pricing.table.override')}</TableHead>
                        <TableHead className="text-right">{t('groups.pricing.table.actions')}</TableHead>
                      </>
                    }
                    empty={{
                      filterEmpty: t('pricing.filterEmpty'),
                      emptyTitle: t('pricing.emptyTitle'),
                      emptyDesc: t('groups.pricing.emptyDescToken'),
                      newLabel: t('groups.pricing.newOverride'),
                      onNew: () => { setAddModel(''); setAddErr(null); setAddMode('token'); setAddOpen(true) },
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
                        <TableCell className="text-xs text-muted-foreground">{t(`pricing.source.${p.Source}`)}</TableCell>
                        <TableCell className="max-w-32 truncate" title={p.Provider ?? undefined}>{p.Provider || '—'}</TableCell>
                        <TableCell className="text-xs text-muted-foreground whitespace-nowrap">{formatDateTime(p.UpdatedAt)}</TableCell>
                        {overrideCell(p.Model)}
                        {actionCell(p)}
                      </TableRow>
                    ))}
                  </PricingListShell>
                </TabsContent>

                <TabsContent value="image" className="space-y-4 pt-4">
                  <PricingListShell
                    list={imageList}
                    header={
                      <>
                        <TableHead>{t('pricing.table.model')}</TableHead>
                        <TableHead className="text-right">{t('pricing.image.table.inputToken')}</TableHead>
                        <TableHead className="text-right">{t('pricing.image.table.outputToken')}</TableHead>
                        <TableHead className="text-right">{t('pricing.image.table.perImage')}</TableHead>
                        <TableHead>{t('pricing.table.source')}</TableHead>
                        <TableHead>{t('pricing.table.provider')}</TableHead>
                        <TableHead>{t('pricing.table.updatedAt')}</TableHead>
                        <TableHead>{t('groups.pricing.table.override')}</TableHead>
                        <TableHead className="text-right">{t('groups.pricing.table.actions')}</TableHead>
                      </>
                    }
                    empty={{
                      filterEmpty: t('pricing.image.filterEmpty'),
                      emptyTitle: t('pricing.image.emptyTitle'),
                      emptyDesc: t('groups.pricing.emptyDescImage'),
                      newLabel: t('groups.pricing.newOverride'),
                      onNew: () => { setAddModel(''); setAddErr(null); setAddMode('image'); setAddOpen(true) },
                    }}
                  >
                    {imageList.rows.map(p => (
                      <TableRow key={p.Model}>
                        <TableCell className="max-w-48 truncate font-mono text-sm" title={p.Model}>{p.Model}</TableCell>
                        <TableCell className="text-right tabular-nums">{formatUsd(p.ImgInTokPerM)}</TableCell>
                        <TableCell className="text-right tabular-nums">{formatUsd(p.ImgOutTokPerM)}</TableCell>
                        <TableCell className="text-right tabular-nums">{formatUsd(p.PricePerImage)}</TableCell>
                        <TableCell className="text-xs text-muted-foreground">{t(`pricing.source.${p.Source}`)}</TableCell>
                        <TableCell className="max-w-32 truncate" title={p.Provider ?? undefined}>{p.Provider || '—'}</TableCell>
                        <TableCell className="text-xs text-muted-foreground whitespace-nowrap">{formatDateTime(p.UpdatedAt)}</TableCell>
                        {overrideCell(p.Model)}
                        {actionCell(p)}
                      </TableRow>
                    ))}
                  </PricingListShell>
                </TabsContent>

                <TabsContent value="call" className="space-y-4 pt-4">
                  <PricingListShell
                    list={callList}
                    header={
                      <>
                        <TableHead>{t('pricing.table.model')}</TableHead>
                        <TableHead className="text-right">{t('pricing.function.table.price')}</TableHead>
                        <TableHead>{t('pricing.table.source')}</TableHead>
                        <TableHead>{t('pricing.table.provider')}</TableHead>
                        <TableHead>{t('pricing.table.updatedAt')}</TableHead>
                        <TableHead>{t('groups.pricing.table.override')}</TableHead>
                        <TableHead className="text-right">{t('groups.pricing.table.actions')}</TableHead>
                      </>
                    }
                    empty={{
                      filterEmpty: t('pricing.function.filterEmpty'),
                      emptyTitle: t('pricing.function.emptyTitle'),
                      emptyDesc: t('groups.pricing.emptyDescFunction'),
                      newLabel: t('groups.pricing.newOverride'),
                      onNew: () => { setAddModel(''); setAddErr(null); setAddMode('call'); setAddOpen(true) },
                    }}
                  >
                    {callList.rows.map(p => (
                      <TableRow key={p.Model}>
                        <TableCell className="max-w-48 truncate font-mono text-sm" title={p.Model}>{p.Model}</TableCell>
                        <TableCell className="text-right tabular-nums">{formatUsd(p.PricePerCall)}</TableCell>
                        <TableCell className="text-xs text-muted-foreground">{t(`pricing.source.${p.Source}`)}</TableCell>
                        <TableCell className="max-w-32 truncate" title={p.Provider ?? undefined}>{p.Provider || '—'}</TableCell>
                        <TableCell className="text-xs text-muted-foreground whitespace-nowrap">{formatDateTime(p.UpdatedAt)}</TableCell>
                        {overrideCell(p.Model)}
                        {actionCell(p)}
                      </TableRow>
                    ))}
                  </PricingListShell>
                </TabsContent>
              </Tabs>
            )}
          </ScrollArea>

          <DialogFooter>
            <Button variant="outline" onClick={() => onOpenChange(false)}>{t('common.close')}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* 新增模型覆盖：全局价表没有的模型 → 输入 model + 选 mode（自立价基底 mode） */}
      <Dialog open={addOpen} onOpenChange={o => { if (!o) setAddOpen(false) }}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{t('groups.pricing.newOverrideTitle')}</DialogTitle>
            <DialogDescription>{t('groups.pricing.newOverrideDesc')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1.5">
              <Label htmlFor="gpo-model">{t('groups.pricing.modelLabel')} <span className="text-destructive">*</span></Label>
              <Input id="gpo-model" value={addModel} placeholder={t('groups.pricing.modelPlaceholder')} onChange={e => { setAddModel(e.target.value); setAddErr(null) }} />
            </div>
            <div className="space-y-1.5">
              <Label>{t('groups.pricing.modeLabel')}</Label>
              <Select
                value={addMode}
                items={{ token: t('groups.pricing.mode.token'), call: t('groups.pricing.mode.call'), image: t('groups.pricing.mode.image') }}
                onValueChange={v => { if (v === 'token' || v === 'image' || v === 'call') setAddMode(v) }}
              >
                <SelectTrigger><SelectValue placeholder={t('groups.pricing.modeLabel')} /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="token" label={t('groups.pricing.mode.token')}>{t('groups.pricing.mode.token')}</SelectItem>
                  <SelectItem value="call" label={t('groups.pricing.mode.call')}>{t('groups.pricing.mode.call')}</SelectItem>
                  <SelectItem value="image" label={t('groups.pricing.mode.image')}>{t('groups.pricing.mode.image')}</SelectItem>
                </SelectContent>
              </Select>
              <p className="text-xs text-muted-foreground">{t('groups.pricing.modeHint')}</p>
            </div>
            {addErr && <p className="text-sm text-destructive">{addErr}</p>}
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setAddOpen(false)}>{t('common.cancel')}</Button>
            <Button
              onClick={() => {
                if (!addModel.trim()) { setAddErr(t('groups.pricing.modelRequired')); return }
                setAddOpen(false)
                void openEditorForModel(addModel, addMode)
              }}
            >
              {t('groups.pricing.openEditor')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* 规则编辑器（共享组件；adapter 注入分组端点） */}
      {editorTarget && editorAdapter && (
        <PriceVariantEditorDialog
          open={!!editorTarget}
          onOpenChange={o => { if (!o) setEditorTarget(null) }}
          title={t('groups.pricing.editorTitle', { model: editorTarget.model })}
          model={editorTarget.model}
          mode={editorTarget.mode}
          baseEntry={editorTarget.baseEntry}
          copyFromBase
          confirmUnsavedClose
          queryScope={`group:${groupID}:${editorTarget.model}`}
          header={
            <div className="rounded-md border px-3 py-2 text-sm">
              <p className="mb-1 font-medium">{t('groups.pricing.baseRef')}</p>
              {editorTarget.baseEntry ? (
                <div className="grid grid-cols-2 gap-x-4 gap-y-0.5 text-xs text-muted-foreground sm:grid-cols-4">
                  {editorTarget.mode === 'call' ? (
                    <span>{t('pricing.function.priceLabel')}: {usd(editorTarget.baseEntry.PricePerCall)}</span>
                  ) : editorTarget.mode === 'image' ? (
                    <>
                      <span>{t('pricing.image.inputTokenLabel')}: {formatPricePerMillion(editorTarget.baseEntry.ImgInTokPerM)}</span>
                      <span>{t('pricing.image.outputTokenLabel')}: {formatPricePerMillion(editorTarget.baseEntry.ImgOutTokPerM)}</span>
                      <span>{t('pricing.image.perImageLabel')}: {usd(editorTarget.baseEntry.PricePerImage)}</span>
                    </>
                  ) : (
                    <>
                      <span>{t('pricing.promptLabel')}: {formatPricePerMillion(editorTarget.baseEntry.InputPerM)}</span>
                      <span>{t('pricing.completionLabel')}: {formatPricePerMillion(editorTarget.baseEntry.OutputPerM)}</span>
                      <span>{t('pricing.cacheReadLabel')}: {formatPricePerMillion(editorTarget.baseEntry.CacheReadPerM)}</span>
                      <span>{t('pricing.cacheWriteLabel')}: {formatPricePerMillion(editorTarget.baseEntry.CacheWritePerM)}</span>
                      <span>{t('pricing.cacheWrite1hLabel')}: {formatPricePerMillion(editorTarget.baseEntry.CacheWrite1hPerM)}</span>
                    </>
                  )}
                </div>
              ) : (
                <p className="text-xs text-amber-700 dark:text-amber-300">{t('groups.pricing.baseMissing')}</p>
              )}
            </div>
          }
          adapter={editorAdapter}
          onSaved={invalidateOverrides}
          savedText={t('groups.pricing.saved')}
          clearedText={t('groups.pricing.cleared')}
          clearLabel={t('groups.pricing.clear')}
          clearTitle={t('groups.pricing.clearTitle')}
          clearDesc={t('groups.pricing.clearDesc', { model: editorTarget.model })}
        />
      )}
    </>
  )
}
