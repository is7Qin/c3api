// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 管理台组织页参数装配的回归（spec org-admin-completeness §9 A10）：
//   - 搜索 trim / 空串省略；
//   - status 哨兵往返（`__all__` ⇄ ''）且**未知值归一成全部**（服务端对非法值是 400，
//     前端不得把未知值透传成 400）；
//   - limit/offset 的服务端上限（200）镜像与缺省回落。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'

import {
  ORG_CANDIDATE_LIMIT,
  ORG_LIMIT_DEFAULT,
  ORG_PAGE_SIZES,
  ORG_SEARCH_DEBOUNCE_MS,
  ORG_STATUS_ALL,
  PAGE_LIMIT_MAX,
  clampPageWindow,
  orgListHasFilters,
  orgListParams,
  orgStatusFromSelect,
  orgStatusToSelect,
} from './org-admin.ts'

describe('组织列表参数装配（A10）', () => {
  it('search 必 trim；空/全空白 ⇒ 省略键（不发 search=）', () => {
    assert.deepEqual(orgListParams({ search: '  acme  ', status: '', limit: 20, offset: 0 }), {
      search: 'acme',
      limit: 20,
      offset: 0,
    })
    for (const blank of ['', '   ', '\t\n']) {
      const q = orgListParams({ search: blank, status: '', limit: 20, offset: 0 })
      assert.equal('search' in q, false, `空搜索词不得出现在参数里：${JSON.stringify(blank)}`)
    }
  })

  it('status 空 = 全部 ⇒ 省略键；active/disabled 原样发送', () => {
    assert.equal('status' in orgListParams({ search: '', status: '', limit: 20, offset: 0 }), false)
    assert.equal(orgListParams({ search: '', status: 'active', limit: 20, offset: 0 }).status, 'active')
    assert.equal(orgListParams({ search: '', status: 'disabled', limit: 20, offset: 0 }).status, 'disabled')
  })

  it('status 哨兵映射往返：__all__ ⇄ ""，未知值归一成全部（服务端非法值是 400）', () => {
    assert.equal(ORG_STATUS_ALL, '__all__')
    assert.equal(orgStatusFromSelect(ORG_STATUS_ALL), '')
    assert.equal(orgStatusToSelect(''), ORG_STATUS_ALL)
    assert.equal(orgStatusFromSelect('active'), 'active')
    assert.equal(orgStatusToSelect('disabled'), 'disabled')
    // 未知/脏值不得透传（否则服务端 400，页面「以为筛了」却报错）
    for (const junk of ['', 'bogus', 'ACTIVE', '__any__']) {
      assert.equal(orgStatusFromSelect(junk), '', `未知 status 值必须归一成全部：${junk}`)
    }
  })

  it('limit/offset 镜像服务端钳制：上限 200、下限 1、offset 非负整数', () => {
    assert.deepEqual(clampPageWindow({ limit: 500, offset: 0, defaultLimit: 50 }), { limit: 200, offset: 0 })
    assert.deepEqual(clampPageWindow({ limit: 0, offset: -5, defaultLimit: 50 }), { limit: 1, offset: 0 })
    assert.deepEqual(clampPageWindow({ limit: 20.5, offset: 40, defaultLimit: 50 }), { limit: 50, offset: 40 })
    assert.deepEqual(clampPageWindow({ limit: Number.NaN, offset: Number.NaN, defaultLimit: 50 }), { limit: 50, offset: 0 })
    // 分页条候选必须全部 ≤ 服务端上限（否则选中值被裁剪，页码与总数对不上）
    for (const n of ORG_PAGE_SIZES) assert.ok(n >= 1 && n <= PAGE_LIMIT_MAX, `pageSize ${n} 超上限`)
  })

  it('常量与契约对齐：缺省 50 / 防抖 300 / 候选 20', () => {
    assert.equal(ORG_LIMIT_DEFAULT, 50)
    assert.equal(ORG_SEARCH_DEBOUNCE_MS, 300)
    assert.equal(ORG_CANDIDATE_LIMIT, 20)
    assert.equal(PAGE_LIMIT_MAX, 200)
  })

  it('空态分档：有筛选（搜索或状态）才走「无匹配」文案', () => {
    assert.equal(orgListHasFilters({ search: '', status: '' }), false)
    assert.equal(orgListHasFilters({ search: '   ', status: '' }), false)
    assert.equal(orgListHasFilters({ search: 'acme', status: '' }), true)
    assert.equal(orgListHasFilters({ search: '', status: 'disabled' }), true)
  })
})
