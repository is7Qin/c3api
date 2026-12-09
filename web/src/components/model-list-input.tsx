// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 模板模型字段的输入件：**受控逗号文本**（唯一真值）+ chips（文本的只读投影）+
// 价格表候选下拉 + 上游目录对话框入口。
//
// 三条不许破的约定：
// 1. 文本仍是唯一真值：候选点击/对话框回写都只是 `mergeModelList(文本, 新值, …)` →
//    `onChange(新文本)`（候选点击走 `completeModelName`，它内部就是 append 语义的
//    mergeModelList）；chips 点 × 也是一次「文本删掉该值」的回写，不维护第二份列表状态。
// 2. 输入框**永不 unmount**：候选面板是输入框下方的一块 div，点候选用 `onMouseDown`
//    的 preventDefault 保住焦点（不用 Popover/Combobox——它们的输入件会重建）。
// 3. 批量模式（`batch`）退化为纯文本输入：批量语义是「只改填了的字段」，候选与上游
//    入口都不出现。
import { useState } from 'react'
import { keepPreviousData, useQuery } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import { CloudDownload, Loader2, X } from 'lucide-react'
import { api } from '@/App'
import { completeModelName, mergeModelList, parseModelList, pendingModelTerm } from '@/lib/model-list'
import { canFetchUpstreamModels } from '@/lib/template-extensions'
import { useDebounced } from '@/lib/use-debounced'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { ScrollArea } from '@/components/ui/scroll-area'
import { UpstreamModelsDialog, type ModelFieldTarget } from '@/components/upstream-models-dialog'

export function ModelListInput({
  id,
  value,
  onChange,
  credentialType,
  templateId,
  batch = false,
  placeholder,
  disabled = false,
  single = false,
  targets,
  fieldId,
  onWriteTarget,
  className,
  ariaLabel,
}: {
  id?: string
  /** 逗号分隔文本（受控；唯一真值）。 */
  value: string
  onChange: (next: string) => void
  credentialType: string
  /** 编辑态模板 id：上游对话框的「已存账号」来源要用它。 */
  templateId?: number
  /** 批量更新：退化为纯文本（无 chips / 无候选 / 无上游入口）。 */
  batch?: boolean
  placeholder?: string
  disabled?: boolean
  /** 单值字段（`model_mapping.mapped_model`）：候选回写只取第一个，并给行内提示。 */
  single?: boolean
  /** 上游对话框可写入的目标集合（`models` 与各 `format_models[]` 行）；缺省 = 无上游来源。 */
  targets?: ModelFieldTarget[]
  /** 本字段在 `targets` 里的 id（对话框写回时用来判断「写自己」还是「写别人」）。 */
  fieldId?: string
  /** 写**别的**字段：页面负责把文本落到对应表单字段（写自己走 `onChange`）。 */
  onWriteTarget?: (id: string, nextText: string) => void
  /** 外层容器类（单值字段在 `model_mapping` 行里要参与 flex 分配）。 */
  className?: string
  ariaLabel?: string
}) {
  const { t } = useTranslation()
  const [pickerOpen, setPickerOpen] = useState(false)
  const [upstreamOpen, setUpstreamOpen] = useState(false)
  // 对话框的目标选择：默认本字段（点哪一行的入口就填哪一行），可改成别的模型字段。
  const [dialogTarget, setDialogTarget] = useState('')

  // 候选词 = 正在输入的那一段（最后一个逗号之后的 trim）：整串文本去搜索只会搜到
  // 「全都不匹配」。切分判据在 `lib/model-list.ts` 的 `pendingModelTerm`——本组件不
  // 自己再切一遍逗号文本，否则「搜什么」与「点击替换哪一段」会各算一套。
  const term = pendingModelTerm(value)
  const debouncedTerm = useDebounced(term, 300)
  const searchTerm = debouncedTerm.trim()
  // 空词不发请求（服务端的匹配度排序要求词非空），批量/禁用态也不查。
  const canSearch = !batch && !disabled && pickerOpen && searchTerm !== ''
  const candidatesQ = useQuery({
    queryKey: ['price-model-candidates', { term: searchTerm }],
    // 不带 `mode`：`price_entries.model` 唯一，跨 mode 不会产生重复行。
    queryFn: () => api.listPriceEntries({ model: searchTerm, sort: 'relevance', page_size: 20, page: 1 }),
    enabled: canSearch,
    placeholderData: keepPreviousData, // 候选搜索类下拉允许（目录页主分页不允许）
    staleTime: 60_000,
    select: r => r.rows.map(row => ({ model: row.Model, provider: row.Provider ?? '' })),
  })
  const candidates = candidatesQ.data ?? []
  const upstreamTargets = targets ?? []
  const showUpstream = !batch && !disabled && canFetchUpstreamModels(credentialType) && upstreamTargets.length > 0
  const ownTargetId = fieldId ?? upstreamTargets[0]?.id ?? ''
  const chips = parseModelList(value)

  const applyNext = (next: string) => {
    // 单值字段：并入结果只保留第一个（用户手打的多值不在这条路径上被改写）。
    onChange(single ? (parseModelList(next)[0] ?? '') : next)
  }
  const pick = (model: string) => {
    // 候选项替换的是**正在输入的那一段**（最后一个逗号之后），不是整串追加：
    // 否则 `gpt-4o, gp` 点 `gpt-4o-mini` 会把半截词 `gp` 也留成模型名。
    // 文本切分与 append 合并在 `lib/model-list.ts`（本组件不 split 逗号文本）。
    applyNext(completeModelName(value, model))
    setPickerOpen(false) // 收起候选，但输入框不 unmount（焦点留在原地）
  }
  const removeChip = (model: string) => {
    if (disabled) return
    // 删除也是「文本 → 规范化 → 文本」，不另建一份列表状态。
    applyNext(mergeModelList('', parseModelList(value).filter(m => m !== model), 'replace'))
  }

  if (batch) {
    return (
      <Input
        id={id}
        className={className}
        value={value}
        placeholder={placeholder}
        disabled={disabled}
        aria-label={ariaLabel}
        onChange={e => onChange(e.target.value)}
      />
    )
  }

  return (
    <div className={className ?? 'space-y-1.5'}>
      <div className="flex items-center gap-1.5">
        <Input
          id={id}
          value={value}
          placeholder={placeholder}
          disabled={disabled}
          autoComplete="off"
          aria-label={ariaLabel}
          onChange={e => {
            onChange(e.target.value)
            setPickerOpen(true)
          }}
          onFocus={() => setPickerOpen(true)}
          onBlur={() => setPickerOpen(false)}
        />
        {showUpstream && (
          <Button type="button" size="sm" variant="outline" disabled={disabled} onClick={() => setUpstreamOpen(true)}>
            <CloudDownload />
            {t('templates.modelPicker.upstreamButton')}
          </Button>
        )}
      </div>

      {/* chips = 文本的只读投影；点 × 从文本移除该值。 */}
      {chips.length > 0 && (
        <div className="flex flex-wrap gap-1">
          {chips.map(m => (
            <Badge
              key={m}
              variant="outline"
              className={disabled ? 'font-mono' : 'cursor-pointer font-mono'}
              title={disabled ? undefined : t('templates.modelPicker.removeChip', { model: m })}
              onClick={() => removeChip(m)}
            >
              {m}
              {!disabled && <X className="size-3" />}
            </Badge>
          ))}
        </div>
      )}

      {single && <p className="text-xs text-muted-foreground">{t('templates.modelPicker.singleHint')}</p>}

      {/* 候选下拉：价格表（服务端按匹配度排序），前端只做空词门禁与展示。 */}
      {pickerOpen && !disabled && searchTerm !== '' && (
        <div className="rounded-lg border bg-popover text-popover-foreground shadow-sm">
          <ScrollArea className="max-h-56">
            <div className="p-1">
              {candidates.map(c => (
                <button
                  key={c.model}
                  type="button"
                  // 保住输入框焦点：点候选是「接着输入」，不是离开输入框。
                  onMouseDown={e => e.preventDefault()}
                  onClick={() => pick(c.model)}
                  className="flex w-full items-center gap-2 rounded-md px-2 py-1 text-left text-sm hover:bg-accent hover:text-accent-foreground"
                >
                  <span className="min-w-0 flex-1 truncate font-mono">{c.model}</span>
                  {c.provider !== '' && <span className="shrink-0 text-xs text-muted-foreground">{c.provider}</span>}
                </button>
              ))}
              {candidates.length === 0 && (
                <p className="px-2 py-3 text-center text-sm text-muted-foreground">
                  {candidatesQ.isFetching ? (
                    <span className="inline-flex items-center gap-1.5"><Loader2 className="size-3 animate-spin" />{t('templates.modelPicker.searching')}</span>
                  ) : candidatesQ.isError ? (
                    t('templates.modelPicker.searchFailed')
                  ) : (
                    t('templates.modelPicker.noMatch')
                  )}
                </p>
              )}
            </div>
          </ScrollArea>
        </div>
      )}

      {showUpstream && (
        <UpstreamModelsDialog
          open={upstreamOpen}
          // 关闭时把目标选择复位：下次点哪一行就填哪一行，不沿用上一次的跨字段目标。
          onOpenChange={next => {
            setUpstreamOpen(next)
            if (!next) setDialogTarget('')
          }}
          credentialType={credentialType}
          templateId={templateId}
          targets={upstreamTargets}
          targetId={dialogTarget !== '' ? dialogTarget : ownTargetId}
          onTargetChange={setDialogTarget}
          onApply={(targetId, nextText) => {
            // 写自己走 onChange（受控文本），写别的字段交给页面（同一份表单状态）。
            if (targetId === ownTargetId) applyNext(nextText)
            else onWriteTarget?.(targetId, nextText)
          }}
        />
      )}
    </div>
  )
}
