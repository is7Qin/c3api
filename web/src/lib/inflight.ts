// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import type { components } from './api/schema.d.ts'

type InflightStatus = components['schemas']['InflightStatus']

// A paused refresh can keep a successful result indefinitely, without an error.
export function inflightStatus(value: InflightStatus | undefined, query: { isError: boolean; isPaused: boolean }): InflightStatus {
  if (query.isError || query.isPaused) return 'unavailable'
  return value === 'complete' || value === 'partial' ? value : 'unavailable'
}

export function accountConcurrency(status: InflightStatus, value: number | undefined): number | '—' {
  if (status === 'complete') return value ?? '—'
  return status === 'partial' && value !== undefined && value > 0 ? value : '—'
}
