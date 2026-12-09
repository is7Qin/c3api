// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 模板模型字段的输入件：**tag 输入**——列表里只放已提交的模型（`value`，逗号文本，表单
// 值与线缆的唯一真值），输入框只放「下一个新模型」（`pending`）。
//
// 四条不许破的约定：
// 1. `value` 仍是列表的唯一真值：候选点选 / 上游写入 / chip × / 回车 / 失焦都只回写文本，
//    组件不维护第二份列表状态；chips 是文本的投影，`pending` 不进列表。
// 2. **可提交性的门只有一处**（`pendingText()`）：空输入不提交、`searchOnly` 的搜索词不
//    提交。Enter / 失焦 / chip × 全走它，不许各写一份判据，也不许读渲染期的 `value`
//    （blur 与 click 的先后顺序不可依赖）。
// 3. 输入框**永不 unmount**：候选面板是输入框下方的一块 div，点候选用 `onMouseDown` 的
//    preventDefault 保住焦点（不用 Popover/Combobox——它们的输入件会重建）。chip 的 × 与
//    折叠按钮同理要拦 mousedown：`<Badge>` 是不可聚焦的 `<span>`，不拦就会先 blur 冲掉
//    `searchOnly`，「点 × 纠错后继续勾选」这个分支就永远走不到。
// 4. 批量模式（`batch`）退化为纯文本输入：批量语义是「统一覆盖」整串逗号文本、不是逐个
//    tag 编辑——该分支的 `<Input value={value}>` 是**有意**的整串绑定。
import { useState } from 'react'
import { keepPreviousData, useQuery } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import { Check, CloudDownload, Loader2, X } from 'lucide-react'
import { api } from '@/App'
import {
  commitModelInput,
  mergeModelList,
  MODEL_CHIPS_LIMIT,
  parseModelList,
  removeModel,
  visibleChips,
} from '@/lib/model-list'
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
  /** 逗号分隔文本（受控；列表的唯一真值）。 */
  value: string
  onChange: (next: string) => void
  credentialType: string
  /** 编辑态模板 id：上游对话框的「已存账号」来源要用它。 */
  templateId?: number
  /** 批量更新：退化为纯文本（无 chips / 无候选 / 无上游入口）。 */
  batch?: boolean
  placeholder?: string
  disabled?: boolean
  /** 单值字段（`model_mapping.mapped_model`）：最多 1 个 chip，候选回写只取第一个，并给行内提示。 */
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
  // 输入框里「下一个新模型」：已提交的条目**不**留在这里（用户裁决 6）。
  const [pending, setPending] = useState('')
  // 输入框文本只是**搜索词**：候选点选后不清空输入框（便于连续勾选），但这段文本不是
  // 手打的模型名 ⇒ 不得被回车/失焦提交；用户再次编辑输入框即恢复为待提交文本。
  const [searchOnly, setSearchOnly] = useState(false)
  // 折叠开关：超过 `MODEL_CHIPS_LIMIT` 个 chip 时默认收起；折叠不读也不清 `pending`。
  const [expanded, setExpanded] = useState(false)

  // 候选搜索词 = 输入框文本（`pending`）的 trim：整串 `value` 去搜索只会搜到「全都不匹配」。
  // 这里的 `pending` 与提交路径共用同一个状态（门在 `pendingText()`，不在查询条件里）。
  const debouncedTerm = useDebounced(pending.trim(), 300)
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
  // 每帧只解析一次（下面 chips/折叠/清空门/退格全复用它）；`single` 永不折叠：
  // `mapped_model` 若被折叠，第 9 条起会「看不见却仍上 wire」，而 single 又没有 +N 入口。
  const chips = parseModelList(value)
  const { visible, hidden } = visibleChips(chips, expanded || single)
  // 候选行的「已添加」判定：`chips` 的派生量（每帧一次 Set 构造），不是第二份判据、不是新状态。
  // 注意它**只**用于给候选行标出/置灰，候选查询与派生不过滤（已添加的项必须照样出现）。
  const addedSet = new Set(chips)

  // —— 提交路径：门只有一处 ——
  //
  // pendingText：把输入框里的**待提交**文本并进列表后的文本（门：空输入 / searchOnly）。
  // 唯一的门实现——其它 handler 一律用它，不得再写第二份判据，也不得读渲染期的 value
  // （blur 与 click 的先后顺序不可依赖）。searchOnly 的搜索词在这里被丢弃。
  const pendingText = (): string =>
    pending.trim() !== '' && !searchOnly ? commitModelInput(value, pending, single) : value
  // flushPending：取门后的文本并 reset 输入框（**只服务 Enter 与失焦**；清空与上游写入
  // 各自显式 reset，不从这里过）。
  const flushPending = (): string => { const next = pendingText(); setPending(''); setSearchOnly(false); return next }
  // removeChip：点 chip 的 × —— 先并进「打了名字没回车」的那条；`!searchOnly` 时清框
  // （文本已进列表，框里不该再留），`searchOnly` 时保留搜索词（纠错后还要继续勾）。
  const removeChip = (model: string) => {
    if (disabled) return
    const next = pendingText()
    if (!searchOnly) setPending('')
    onChange(removeModel(next, model))
  }
  // unpickCandidate：点「已添加」的候选行 = 从列表移除（toggle）。搜索词**留在框里**
  // （用户还在浏览），但与 pickCandidate 同一条规则：点候选行 ⇒ 框内文本重新分类为搜索词，
  // 不得再被提交（否则「移除 → 失焦」会把刚删掉的模型名重新加回去，用户看到「删了又回来」）。
  const unpickCandidate = (model: string) => {
    onChange(removeModel(value, model))
    if (single) { setPending(''); setSearchOnly(false) } else { setSearchOnly(true) }
  }
  // pickCandidate：候选点选**不清空**输入框；非 single 时把这段文本重分类为搜索词
  // （裁决 8），single 时单值字段没有连续勾选收益，直接清框。
  const pickCandidate = (model: string) => {
    onChange(commitModelInput(value, model, single))
    if (single) { setPending(''); setSearchOnly(false) } else { setSearchOnly(true) }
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
          value={pending}
          placeholder={placeholder}
          disabled={disabled}
          autoComplete="off"
          aria-label={ariaLabel}
          onChange={e => {
            setPending(e.target.value)
            setSearchOnly(false)
            setPickerOpen(true)
          }}
          onFocus={() => setPickerOpen(true)}
          onKeyDown={e => {
            if (e.nativeEvent.isComposing === true) return
            if (e.key === 'Enter') {
              e.preventDefault()
              const next = flushPending()
              if (next !== value) onChange(next)
              setPickerOpen(false)
              return
            }
            if (e.key === 'Backspace' && pending === '' && e.nativeEvent.isComposing === false) {
              const last = chips[chips.length - 1]
              if (last !== undefined) onChange(removeModel(value, last))
            }
          }}
          onPaste={e => {
            const text = e.clipboardData.getData('text')
            // 不含逗号 = 单个模型名，走浏览器默认（进输入框，等回车/失焦）。
            if (!text.includes(',')) return
            const pasted = parseModelList(text)
            if (pasted.length === 0) return
            e.preventDefault()
            onChange(single ? pasted[0] : mergeModelList(value, pasted, 'append'))
            setPending('')
            setSearchOnly(false)
          }}
          onBlur={() => {
            const next = flushPending()
            if (next !== value) onChange(next)
            setPickerOpen(false)
          }}
        />
        {showUpstream && (
          <Button type="button" size="sm" variant="outline" disabled={disabled} onClick={() => setUpstreamOpen(true)}>
            <CloudDownload />
            {t('templates.modelPicker.upstreamButton')}
          </Button>
        )}
      </div>

      {/* 列表 = 文本的投影；点 × 从文本移除该值。超过阈值折叠成「+N」，右侧一键清空。 */}
      {chips.length > 0 && (
        <div className="flex flex-wrap items-center gap-1">
          {visible.map(m => (
            <Badge
              key={m}
              variant="outline"
              className={disabled ? 'font-mono' : 'cursor-pointer font-mono'}
              title={disabled ? undefined : t('templates.modelPicker.removeChip', { model: m })}
              onMouseDown={e => e.preventDefault()}
              onClick={() => removeChip(m)}
            >
              {m}
              {!disabled && <X className="size-3" />}
            </Badge>
          ))}
          {!single && hidden > 0 && (
            <Button
              type="button"
              size="sm"
              variant="ghost"
              disabled={disabled}
              aria-expanded={expanded}
              title={t('templates.modelPicker.showMore', { count: hidden })}
              onMouseDown={e => e.preventDefault()}
              onClick={() => setExpanded(true)}
            >
              {t('templates.modelPicker.showMore', { count: hidden })}
            </Button>
          )}
          {!single && expanded && chips.length > MODEL_CHIPS_LIMIT && (
            <Button
              type="button"
              size="sm"
              variant="ghost"
              disabled={disabled}
              aria-expanded={expanded}
              title={t('templates.modelPicker.showLess')}
              onMouseDown={e => e.preventDefault()}
              onClick={() => setExpanded(false)}
            >
              {t('templates.modelPicker.showLess')}
            </Button>
          )}
          {!single && (
            <Button
              type="button"
              size="icon-sm"
              variant="ghost"
              className="ml-auto"
              disabled={disabled}
              aria-label={t('templates.modelPicker.clearAll')}
              title={t('templates.modelPicker.clearAll')}
              onClick={() => {
                onChange('')
                setPending('')
                setSearchOnly(false)
                setExpanded(false)
              }}
            >
              <X />
            </Button>
          )}
        </div>
      )}

      {single && <p className="text-xs text-muted-foreground">{t('templates.modelPicker.singleHint')}</p>}

      {/* 候选下拉：价格表（服务端按匹配度排序），前端只做空词门禁与展示。 */}
      {pickerOpen && !disabled && searchTerm !== '' && (
        <div className="rounded-lg border bg-popover text-popover-foreground shadow-sm">
          <ScrollArea className="max-h-56">
            <div className="p-1">
              {candidates.map(c => {
                const added = addedSet.has(c.model)
                return (
                  <button
                    key={c.model}
                    type="button"
                    // 保住输入框焦点：点候选是「接着输入」，不是离开输入框。
                    onMouseDown={e => e.preventDefault()}
                    onClick={() => (added ? unpickCandidate(c.model) : pickCandidate(c.model))}
                    // 已添加行的 title 说明「再点 = 移除」（复用 chip × 的同一文案）；未添加行不需要。
                    title={added ? t('templates.modelPicker.removeChip', { model: c.model }) : undefined}
                    // 已添加 = 开关态：标出 ✓ + 「已添加」+ 置灰，再点一下从列表移除。
                    aria-pressed={added}
                    className={
                      added
                        ? 'flex w-full items-center gap-2 rounded-md px-2 py-1 text-left text-sm text-muted-foreground hover:bg-accent'
                        : 'flex w-full items-center gap-2 rounded-md px-2 py-1 text-left text-sm hover:bg-accent hover:text-accent-foreground'
                    }
                  >
                    <span className="min-w-0 flex-1 truncate font-mono">{c.model}</span>
                    {added && (
                      <span className="inline-flex shrink-0 items-center gap-1 text-xs">
                        <Check className="size-3" />
                        {t('templates.modelPicker.added')}
                      </span>
                    )}
                    {/* 已添加时以「✓ 已添加」**替换** provider（两枚 shrink-0 会把模型名挤到 2–3 字符）。 */}
                    {!added && c.provider !== '' && <span className="shrink-0 text-xs text-muted-foreground">{c.provider}</span>}
                  </button>
                )
              })}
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
            // 写自己**直接落盘**：nextText 已由对话框用同一个 target.value 合并完成
            // （'replace' 只含新选集、'append' 已含旧条目），再过 commitModelInput 会把
            // 「替换」变成「追加」、把「替换成空选集」变成 no-op。写别的字段交给页面。
            if (targetId === ownTargetId) {
              onChange(nextText)
              // 显式 reset：不得依赖「打开对话框前必先失焦」这个偶然事实来清输入框。
              setPending('')
              setSearchOnly(false)
            } else onWriteTarget?.(targetId, nextText)
          }}
        />
      )}
    </div>
  )
}
