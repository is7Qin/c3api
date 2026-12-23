// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import type { SurfaceKind } from '../api/scope'
import type { components } from '../api/schema'

// undefined hides the picker and omits the field; an empty choice is the admin default.
export function creationOwnerFields(scope: SurfaceKind, enabled: boolean, id: string): components['schemas']['CodexCreationOwner'] | undefined {
  if (scope !== 'admin' || !enabled) return undefined
  return id === '' ? {} : { supplier_user_id: Number(id) }
}
