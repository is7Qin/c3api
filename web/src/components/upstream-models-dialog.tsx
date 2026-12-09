// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 上游模型目录对话框：模板模型字段的第二个来源（一次拉取、勾选多个）。
//
// 两个来源二选一：
// - 「已存账号」：编辑态且 `canFetchUpstreamModels(ct)` 为真时可用——请求只带模板 id，
//   密钥由服务端从该模板下已保存的账号里读，前端永不接触（也永不回显）；
// - 「现填 base_url + key」：新建态默认；key 是 `type="password"`、**只活在组件内存**，
//   关闭即丢（不落库、不进 URL、不进任何错误文本）。
//
// 拉取后只做**本地子串过滤**（`filterModelList`，不做第二套打分——相关性归服务端的
// `sort=relevance`），可全选/反选，目标可选 `models` 或某个 `format_models[]` 行，
// 追加/替换由 `mergeModelList` 算出**新文本**再回调；对话框不碰页面表单状态。
// 错误一律行内显示（`err.message`），不弹 toast——「上游没有 /v1/models」是常见结果，
// 不是意外。
import { useEffect, useState } from 'react'
import { useMutation } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import { CloudDownload, Loader2 } from 'lucide-react'
import { api } from '@/App'
import { ApiError } from '@/lib/api/client'
import { filterModelList, mergeModelList } from '@/lib/model-list'
import { canFetchUpstreamModels } from '@/lib/template-extensions'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'

/** 可写入的模型字段：`id` 是页面内的稳定标识（`models` / `format:0`），`value` 是当前文本。 */
export type ModelFieldTarget = {
  id: string
  label: string
  value: string
}

type ApplyMode = 'append' | 'replace'
type Source = 'stored' | 'manual'

export function UpstreamModelsDialog({
  open,
  onOpenChange,
  credentialType,
  templateId,
  targets,
  targetId,
  onTargetChange,
  onApply,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  credentialType: string
  /** 编辑态才有：已存账号来源要用它选号（新建态没有账号可选）。 */
  templateId?: number
  targets: ModelFieldTarget[]
  targetId: string
  onTargetChange: (id: string) => void
  /** 回写：`nextText` 已经是规范化后的逗号文本（追加/替换都在本组件内算完）。 */
  onApply: (id: string, nextText: string) => void
}) {
  const { t } = useTranslation()
  const storedAvailable = templateId != null && canFetchUpstreamModels(credentialType)
  const [source, setSource] = useState<Source>(storedAvailable ? 'stored' : 'manual')
  const [baseUrl, setBaseUrl] = useState('')
  // 只存组件内存：关闭即丢（见下面的 open=false 复位）。
  const [apiKey, setApiKey] = useState('')
  const [models, setModels] = useState<string[]>([])
  const [truncated, setTruncated] = useState(false)
  const [query, setQuery] = useState('')
  const [selected, setSelected] = useState<string[]>([])
  const [mode, setMode] = useState<ApplyMode>('append')

  const fetchModels = useMutation({
    mutationFn: () =>
      source === 'stored'
        ? api.fetchTemplateUpstreamModels(templateId as number)
        : api.fetchUpstreamModels({ base_url: baseUrl.trim(), api_key: apiKey }),
    onSuccess: (res) => {
      setModels(res.models)
      setTruncated(res.truncated)
      // 默认全选（常见用法是「把整个目录写进去」）；要挑几个就点反选再勾。
      setSelected(res.models)
    },
  })
  const reset = fetchModels.reset

  // 关闭即复位：现填的 key 不留在组件里，上一次的结果/错误也不带到下一次打开。
  useEffect(() => {
    if (open) return
    setApiKey('')
    setModels([])
    setTruncated(false)
    setQuery('')
    setSelected([])
    setMode('append')
    reset()
  }, [open, reset])

  // 打开时按可用性选默认来源（新建态/非静态通道只剩「现填」）。
  useEffect(() => {
    if (!open) return
    setSource(storedAvailable ? 'stored' : 'manual')
  }, [open, storedAvailable])

  const visible = filterModelList(models, query)
  const selectedSet = new Set(selected)
  const target = targets.find(x => x.id === targetId) ?? targets[0]
  const canFetch = source === 'stored' ? storedAvailable : baseUrl.trim() !== '' && apiKey.trim() !== ''

  const toggle = (model: string) => {
    setSelected(prev => (prev.includes(model) ? prev.filter(m => m !== model) : [...prev, model]))
  }
  // 全选/反选都只作用于**当前过滤后可见**的条目（过滤词是用户的选条范围）。
  const selectAll = () => setSelected(prev => [...new Set([...prev, ...visible])])
  const invert = () => {
    const next = new Set(selected)
    for (const m of visible) {
      if (next.has(m)) next.delete(m)
      else next.add(m)
    }
    setSelected([...next])
  }
  const apply = () => {
    if (!target) return
    // 顺序按上游目录（服务端已排序）而不是勾选顺序：追加结果稳定可读。
    const incoming = models.filter(m => selectedSet.has(m))
    onApply(target.id, mergeModelList(target.value, incoming, mode))
    onOpenChange(false)
  }

  const error = fetchModels.error
  const errorText = error instanceof ApiError || error instanceof Error ? error.message : error ? String(error) : ''

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="flex max-h-[85vh] flex-col gap-0 overflow-hidden p-0 sm:max-w-lg">
        <DialogHeader className="shrink-0 px-6 pt-6">
          <DialogTitle>{t('templates.modelPicker.dialogTitle')}</DialogTitle>
          <DialogDescription>{t('templates.modelPicker.dialogDesc')}</DialogDescription>
        </DialogHeader>
        <ScrollArea className="min-h-0 flex-1 px-6 py-4">
          <div className="space-y-3">
            {/* 来源二选一：已存账号（编辑态 + 静态通道）/ 现填 base_url + key */}
            <div className="space-y-1.5">
              <Label>{t('templates.modelPicker.sourceLabel')}</Label>
              <div className="flex flex-wrap gap-1.5">
                <Button
                  type="button"
                  size="sm"
                  variant={source === 'stored' ? 'default' : 'outline'}
                  aria-pressed={source === 'stored'}
                  disabled={!storedAvailable}
                  onClick={() => setSource('stored')}
                >
                  {t('templates.modelPicker.sourceStored')}
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant={source === 'manual' ? 'default' : 'outline'}
                  aria-pressed={source === 'manual'}
                  onClick={() => setSource('manual')}
                >
                  {t('templates.modelPicker.sourceManual')}
                </Button>
              </div>
              <p className="text-xs text-muted-foreground">
                {source === 'stored' ? t('templates.modelPicker.sourceStoredHint') : t('templates.modelPicker.sourceManualHint')}
              </p>
            </div>

            {source === 'manual' && (
              <div className="space-y-1.5">
                <Label htmlFor="upstream-models-base-url">{t('templates.modelPicker.baseUrlLabel')}</Label>
                <Input
                  id="upstream-models-base-url"
                  value={baseUrl}
                  placeholder="https://api.example.com/zen"
                  onChange={e => setBaseUrl(e.target.value)}
                />
                <Label htmlFor="upstream-models-api-key">{t('templates.modelPicker.apiKeyLabel')}</Label>
                <Input
                  id="upstream-models-api-key"
                  type="password"
                  autoComplete="off"
                  value={apiKey}
                  placeholder="sk-xxx"
                  onChange={e => setApiKey(e.target.value)}
                />
                <p className="text-xs text-muted-foreground">{t('templates.modelPicker.apiKeyHint')}</p>
              </div>
            )}

            <div className="flex flex-wrap items-center gap-2">
              <Button type="button" size="sm" disabled={!canFetch || fetchModels.isPending} onClick={() => fetchModels.mutate()}>
                {fetchModels.isPending ? <Loader2 className="animate-spin" /> : <CloudDownload />}
                {fetchModels.isPending ? t('templates.modelPicker.fetching') : t('templates.modelPicker.fetch')}
              </Button>
              {models.length > 0 && (
                <span className="text-xs text-muted-foreground">{t('templates.modelPicker.fetched', { count: models.length })}</span>
              )}
            </div>

            {/* 错误行内显示：上游没有目录/超时/输入非法都是可预期结果，不用 toast 顶替。 */}
            {errorText !== '' && (
              <p className="text-sm text-destructive">
                {errorText}
                {error instanceof ApiError && error.status === 502 ? ` — ${t('templates.modelPicker.noCatalogHint')}` : ''}
              </p>
            )}
            {truncated && <p className="text-xs text-muted-foreground">{t('templates.modelPicker.truncated')}</p>}

            {/* 成功但空目录（上游回 200 + `{"data":[]}`）：必须给一句反馈，否则点了「拉取」
                之后界面上什么都不变，用户会当成按钮失灵。与上面的错误行互斥——502 走错误
                行，200 空目录走这条。 */}
            {fetchModels.isSuccess && models.length === 0 && (
              <p className="text-sm text-muted-foreground">{t('templates.modelPicker.emptyCatalog')}</p>
            )}

            {models.length > 0 && (
              <>
                <div className="flex flex-wrap items-center gap-2">
                  <Input
                    className="flex-1"
                    value={query}
                    placeholder={t('templates.modelPicker.filterPlaceholder')}
                    onChange={e => setQuery(e.target.value)}
                  />
                  <Button type="button" size="sm" variant="outline" onClick={selectAll}>{t('templates.modelPicker.selectAll')}</Button>
                  <Button type="button" size="sm" variant="outline" onClick={invert}>{t('templates.modelPicker.invert')}</Button>
                  <span className="text-xs text-muted-foreground">{t('templates.modelPicker.selected', { count: selected.length })}</span>
                </div>
                <ScrollArea className="max-h-56 rounded-lg border">
                  <div className="space-y-0.5 p-1.5">
                    {visible.map(m => (
                      <label key={m} className="flex cursor-pointer items-center gap-2 rounded-md px-2 py-1 text-sm hover:bg-muted">
                        <Checkbox checked={selectedSet.has(m)} onCheckedChange={() => toggle(m)} />
                        <span className="min-w-0 flex-1 truncate font-mono">{m}</span>
                      </label>
                    ))}
                    {visible.length === 0 && (
                      <p className="px-2 py-3 text-center text-sm text-muted-foreground">{t('templates.modelPicker.filterEmpty')}</p>
                    )}
                  </div>
                </ScrollArea>
              </>
            )}

            {/* 目标 + 追加/替换：目标可以是 models，也可以是某个 format_models 行。 */}
            <div className="grid gap-2 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label>{t('templates.modelPicker.targetLabel')}</Label>
                <Select
                  value={target?.id ?? ''}
                  items={Object.fromEntries(targets.map(x => [x.id, x.label]))}
                  onValueChange={v => onTargetChange(v)}
                >
                  <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    {targets.map(x => (
                      <SelectItem key={x.id} value={x.id} label={x.label}>{x.label}</SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                {/* `format_models[f]` 的后端不变量：每个名字必须同时出现在 models 或
                    model_mapping 的键里。这里只提示（静态文案），不做校验——填进去之后
                    由页面按用户自己的输入保存，前端不给第二份判据。 */}
                {target?.id.startsWith('format:') && (
                  <p className="text-xs text-muted-foreground">{t('templates.modelPicker.formatSubsetHint')}</p>
                )}
              </div>
              <div className="space-y-1.5">
                <Label>{t('templates.modelPicker.modeLabel')}</Label>
                <Select
                  value={mode}
                  items={{ append: t('templates.modelPicker.mode.append'), replace: t('templates.modelPicker.mode.replace') }}
                  onValueChange={v => setMode(v as ApplyMode)}
                >
                  <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    <SelectItem value="append" label={t('templates.modelPicker.mode.append')}>{t('templates.modelPicker.mode.append')}</SelectItem>
                    <SelectItem value="replace" label={t('templates.modelPicker.mode.replace')}>{t('templates.modelPicker.mode.replace')}</SelectItem>
                  </SelectContent>
                </Select>
              </div>
            </div>
          </div>
        </ScrollArea>
        <DialogFooter className="mx-0 mb-0 shrink-0 rounded-b-[14px] border-t bg-muted/10 px-6 py-5">
          <Button variant="outline" onClick={() => onOpenChange(false)}>{t('common.cancel')}</Button>
          <Button onClick={apply} disabled={selected.length === 0 || !target}>{t('templates.modelPicker.apply')}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
