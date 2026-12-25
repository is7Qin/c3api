// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import type { components } from './api/schema.d.ts'

type SupplierBalance = components['schemas']['SupplierBalance']
type BalancePatch = components['schemas']['SupplierBalancePatchBody']

// 与打开对话框时的覆盖值比较；留空恢复继承，未改字段不覆盖并发修改。
export function buildSupplierBalancePatch(initial: SupplierBalance, share: string, freeze: string): BalancePatch | 'share' | 'freeze' {
  const percent = share.trim()
  const hours = freeze.trim()
  if (percent && !/^\d+(?:\.\d{1,2})?$/.test(percent)) return 'share'
  if (hours && !/^\d+$/.test(hours)) return 'freeze'
  const shareValue = percent ? Number(percent) : null
  const freezeValue = hours ? Number(hours) : null
  if (shareValue != null && shareValue > 100) return 'share'
  if (freezeValue != null && !Number.isSafeInteger(freezeValue)) return 'freeze'

  const body: BalancePatch = {}
  if (shareValue !== initial.share_percent) body.share_percent = shareValue
  if (freezeValue !== initial.freeze_hours) body.freeze_hours = freezeValue
  return body
}
