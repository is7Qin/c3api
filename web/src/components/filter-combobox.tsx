// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 服务端搜索型筛选框（base-ui Combobox 受控封装）——**全仓唯一实现**。
//
// 原为 `pages/logs.tsx` 的文件内私有组件（2026-08-16 改造时写的）；org-admin-completeness
// S5 把组织编辑器改成「搜索即添加」时需要同一套语义，于是抽到这里供两页共用
// （`pages/logs.tsx` 的四个筛选器 + `pages/organizations.tsx` 的成员/分组选择器）。
// **不允许再复制第二份**：形状由 `lib/org-pages.test.ts` 钉住（全仓恰一份定义）。
//
// 契约（判据都在这里，页面不再各写一份）：
//   - `value` 是字符串 ID（与筛选态直存同构）；label 经 `itemToStringLabel` 查 id→label
//     缓存展示——候选刷新后已选项仍显示名称，未缓存时回退 `#id`（含直接输入的数字 ID）。
//   - `filter` 恒真：关掉本地过滤（搜索语义归服务端，与 ILIKE 模糊一致）；
//     `autoComplete="none"` 防输入时自动补全干扰。
//   - 输入框里的裸数字 ID 可直接当选项用：合法 ID 合成一项置顶，回车即生效
//     （不依赖服务端是否返回同名候选）——`#id` 回退是这一层，不是页面。
//   - 多选场景（搜索即添加）由调用方把 `value` 恒置 `''` 并把 `onSelect` 当作**命令**
//     （append 到自己的列表），选中后 base-ui 关闭弹层并清空输入框，正好是
//     「加一条、继续搜下一条」——与 `pages/probe-rules.tsx` 的目标选择器同构。

import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { Badge } from '@/components/ui/badge'
import { Combobox, ComboboxContent, ComboboxEmpty, ComboboxInput, ComboboxItem, ComboboxList } from '@/components/ui/combobox'

// 候选行：id 是数字契约（服务端实体 id），label 是展示串（名称/邮箱）。
export interface FilterOption {
  id: number
  label: string
}

// 直接输入 ID 的规范形：trim 后仅 1..n 合法（0/前导零/负数/含其它字符 → 空）。
// 模块私有（不是对外 API：`#id` 回退的判据只在组件内部用，导出会变成第二个约定面）。
const parseFilterId = (term: string): string => {
  const trimmed = term.trim()
  return /^[1-9]\d*$/.test(trimmed) ? trimmed : ''
}

export function FilterCombobox({
  id,
  placeholder,
  value,
  onSelect,
  options,
  loading,
  open,
  onOpenChange,
  onInputChange,
}: {
  id: string
  placeholder: string
  value: string
  onSelect: (v: string) => void
  options: FilterOption[]
  loading: boolean
  open: boolean
  onOpenChange: (open: boolean) => void
  onInputChange: (term: string) => void
}) {
  const { t } = useTranslation()
  // id → label 缓存（候选刷新后已选项仍能显示名称）。用 `useState` 惰性初值持有
  // 可变 Map（与 `pages/probe-rules.tsx` 的名字缓存同做法）：`useRef().current` 的
  // 渲染期访问会被 oxlint 的 `react(refs)` 判为违规，而这张表本来就是渲染期写入的
  // 纯缓存（不参与 React 的可见性判定）。
  const [labelCache] = useState(() => new Map<string, string>())
  if (options.length) for (const o of options) labelCache.set(String(o.id), o.label)
  // 输入框文本的本地镜像：合成「直接使用 ID」候选用（服务端搜索词仍走 onInputChange）
  const [term, setTerm] = useState('')
  // 直接输入的合法 ID：不在候选里时置顶合成一项（label = 使用 ID {{id}}）
  const typedId = parseFilterId(term)
  const optionValues = options.map(o => String(o.id))
  const syntheticId = typedId && !optionValues.includes(typedId) ? typedId : ''
  // items 与 ComboboxItem.value 必须同源同序（base-ui 内部按 items 解析索引）：
  // 合成项恒在首位，候选按服务端顺序跟随
  const itemValues = syntheticId ? [syntheticId, ...optionValues] : optionValues
  // 关闭（选中/失焦/回车）时 base-ui 会把输入框同步成选中项 label 或清空，
  // 本地镜像一并复位，避免合成项在下次打开时残留
  const handleOpenChange = (next: boolean) => {
    if (!next) setTerm('')
    onOpenChange(next)
  }
  return (
    <Combobox
      items={itemValues}
      filter={() => true}
      autoComplete="none"
      // 受控 API 是 value/onValueChange（selectedValue/onSelectedValueChange 已被
      // base-ui 1.7 Omit——传错名字会静默退化为非受控，回调永不触发，曾踩坑）
      value={value || null}
      onValueChange={v => {
        onSelect(v ?? '')
        // 清除按钮/清空选中：输入框被 base-ui 清空，本地镜像同步清 term
        if (v == null) setTerm('')
      }}
      itemToStringLabel={v => labelCache.get(v) ?? `#${v}`}
      open={open}
      onOpenChange={handleOpenChange}
    >
      <ComboboxInput
        id={id}
        placeholder={placeholder}
        showClear
        onChange={e => {
          setTerm(e.target.value)
          onInputChange(e.target.value)
        }}
        onKeyDown={e => {
          // 回车直用 ID：即使没有任何候选也立即生效（与点选合成项同链路）
          if (e.key !== 'Enter') return
          const directId = parseFilterId(term)
          if (!directId) return
          e.preventDefault()
          labelCache.set(directId, `#${directId}`)
          onSelect(directId)
          handleOpenChange(false)
        }}
      />
      <ComboboxContent>
        {/* base-ui Empty 的 children 由内部 filteredItems 判定（非空 → children=null
            空壳 div）——渲染条件必须与之一致：合成项也算非空（items 与渲染列表同源）；
            loading 期间 keepPreviousData 保留旧候选（options 非空）→ 不渲染 → 无空壳 */}
        {itemValues.length === 0 && (
          <ComboboxEmpty>{loading ? t('logs.filter.searching') : t('logs.filter.noMatch')}</ComboboxEmpty>
        )}
        <ComboboxList>
          {syntheticId && (
            <ComboboxItem key={`use-id-${syntheticId}`} value={syntheticId}>
              <span className="min-w-0 truncate">{t('logs.filter.useId', { id: syntheticId })}</span>
            </ComboboxItem>
          )}
          {options.map(o => (
            <ComboboxItem key={o.id} value={String(o.id)}>
              <span className="min-w-0 truncate">{o.label}</span>
            </ComboboxItem>
          ))}
        </ComboboxList>
      </ComboboxContent>
    </Combobox>
  )
}

// FilterChips 已选集合的 chips 行（点按移除）。**只**服务「搜索即添加」的多选场景
// （筛选器那种单值场景不需要 chips，UI 里已选项就在输入框里）。
//
// `names` 是页面持有的 `id → label` 缓存（候选与单查都写同一张表）；未命中时渲染
// `#id` + 中性 title——**禁止**据此说「已删除/不存在」（候选搜索不是存在性白名单）。
export function FilterChips({
  ids,
  names,
  onRemove,
  unknownTitle,
  removeTitle,
}: {
  ids: number[]
  names: Map<number, string>
  onRemove: (id: number) => void
  unknownTitle: string
  removeTitle: string
}) {
  if (ids.length === 0) return null
  return (
    <div className="flex flex-wrap gap-1">
      {ids.map(id => {
        const name = names.get(id)
        return (
          <Badge
            key={id}
            variant="outline"
            className="cursor-pointer font-mono"
            title={name ? removeTitle : unknownTitle}
            onClick={() => onRemove(id)}
          >
            {name ? `${name} · #${id}` : `#${id}`}
          </Badge>
        )
      })}
    </div>
  )
}
