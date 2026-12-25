// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import type { components } from './api/schema.d.ts'
import type { SurfaceKind } from './api/scope'
import { proxyOptionLabel } from './proxy-form.ts'

type AccountConfigPatch = components['schemas']['AccountConfigPatch']
export type ProxyPickerItem = components['schemas']['Proxy']
export type ProxyEcho = Partial<Pick<components['schemas']['Account'], 'proxy_ids' | 'proxy_names' | 'proxy_id' | 'proxy_name'>>
export type ProxySelection = readonly number[]
export const MAX_ACCOUNT_PROXIES = 16

// 空数组是有效的可见集合。只有旧回显缺少数组时才读兼容标量。
export function proxySelectionOf(echo?: ProxyEcho | null): ProxySelection {
  return echo?.proxy_ids ?? (echo?.proxy_id != null && echo.proxy_id > 0 ? [echo.proxy_id] : [])
}

// 单条只比较可见集合，顺序也算变更；创建/导入/登录用 [] 作基线。
export function buildAccountPatch(initial: ProxySelection, draft: ProxySelection): Pick<AccountConfigPatch, 'proxy_ids'> {
  if (initial.length === draft.length && initial.every((id, i) => id === draft[i])) return {}
  return buildBatchProxyFields(draft)
}

// 仅批量 null 表示不变；[] 明确清空可管理集合，隐藏项由服务端保留。
export function buildBatchProxyFields(value: ProxySelection | null): Pick<AccountConfigPatch, 'proxy_ids'> {
  if (value === null) return {}
  if (value.length > MAX_ACCOUNT_PROXIES || new Set(value).size !== value.length || !value.every(validId)) {
    throw new Error('invalid proxy_ids')
  }
  return { proxy_ids: [...value] }
}

function validId(id: number) {
  return Number.isSafeInteger(id) && id > 0
}

// 下拉只负责添加。已选项独立按草稿顺序显示，缓存最多 16 行，翻页/搜索失败不改变草稿。
export function proxySelectItems(rows: readonly ProxyPickerItem[], opts: {
  kind: SurfaceKind; ownerId?: number | null; value: ProxySelection; echo?: ProxyEcho | null
  picked: readonly ProxyPickerItem[]; disabledSuffix: string
}) {
  const { kind, ownerId, value, echo, disabledSuffix } = opts
  const items: Record<string, string> = {}
  const values: string[] = []
  for (const p of rows) {
    // 供应商列表由服务端限定为本人私池；管理面私池须匹配目标账号归属。
    if (kind === 'supplier' ? p.owner_uid == null : p.owner_uid != null && p.owner_uid !== ownerId) continue
    if (value.length >= MAX_ACCOUNT_PROXIES || !validId(p.id) || value.includes(p.id)) continue
    items[p.id] = `#${p.id} ${proxyOptionLabel(p)}${p.enabled === false ? disabledSuffix : ''}`
    values.push(String(p.id))
  }
  const picked: ProxyPickerItem[] = []
  const labels = value.map(id => {
    const p = rows.find(row => row.id === id) ?? opts.picked.find(row => row.id === id)
    if (p) {
      picked.push(p)
      return `#${id} ${p.name}${p.enabled === false ? disabledSuffix : ''}`
    }
    const name = echo?.proxy_ids ? echo.proxy_names?.[echo.proxy_ids.indexOf(id)] : echo?.proxy_id === id ? echo.proxy_name : null
    return name ? `#${id} ${name}` : `#${id}`
  })
  return { items, values, picked, labels }
}
