// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// 管理员价格条目 PUT/GET 的 1h 缓存写价契约（spec 2026-12-01-cache-ttl-billing
// §6.1 #32）：API 边界 USD 正常值 ↔ 库内毫分（×1e5）换算、负值 400、省略字段 =
// 清空（nil，成本回退 5m 价）。用 fakeStore + 真实 service（与 group_price_test.go
// 同一构造路径）验证 handler 投影而不是重复 service 校验。

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPriceEntryManualAPICacheWrite1h(t *testing.T) {
	fs, _, do := newGroupPriceAPI(t)
	const path = "/api/admin/prices/entry?model=cache-ttl-api"

	decode := func(t *testing.T, body []byte) PriceEntry {
		t.Helper()
		var pe PriceEntry
		require.NoError(t, json.Unmarshal(body, &pe))
		return pe
	}

	// --- PUT：USD 正常值 → 单位落库，响应回显 USD ---
	rec := do(http.MethodPut, path, `{"mode":"token","input_per_m":3,"output_per_m":15,
		"cache_read_per_m":0.3,"cache_write_per_m":3.75,"cache_write_1h_per_m":6}`)
	require.Equal(t, http.StatusOK, rec.Code, "put: %s", rec.Body.String())
	pe := decode(t, rec.Body.Bytes())
	require.NotNil(t, pe.CacheWrite1hPerM)
	require.Equal(t, 6.0, *pe.CacheWrite1hPerM, "响应 = USD/1M 正常值")
	stored := fs.priceEntries["cache-ttl-api"]
	require.NotNil(t, stored)
	require.NotNil(t, stored.CacheWrite1hPerM)
	require.Equal(t, int64(6_000_000_000), *stored.CacheWrite1hPerM, "库内 = 单位/1M（USD ×1e9）")
	require.Equal(t, int64(3_750_000_000), *stored.CacheWritePerM, "5m 价与 1h 价互不串列")

	// --- GET：往返读回同一 USD 值 ---
	rec = do(http.MethodGet, path, "")
	require.Equal(t, http.StatusOK, rec.Code, "get: %s", rec.Body.String())
	pe = decode(t, rec.Body.Bytes())
	require.NotNil(t, pe.CacheWrite1hPerM)
	require.Equal(t, 6.0, *pe.CacheWrite1hPerM)

	// --- 负值：400 且库内不变 ---
	rec = do(http.MethodPut, path, `{"mode":"token","input_per_m":3,"output_per_m":15,
		"cache_write_1h_per_m":-1}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "负 1h 价必须 400: %s", rec.Body.String())
	stored = fs.priceEntries["cache-ttl-api"]
	require.NotNil(t, stored)
	require.NotNil(t, stored.CacheWrite1hPerM)
	require.Equal(t, int64(6_000_000_000), *stored.CacheWrite1hPerM, "拒绝不得落库/改库")

	// --- 省略字段 = 清空（nil；不是 0） ---
	rec = do(http.MethodPut, path, `{"mode":"token","input_per_m":3,"output_per_m":15}`)
	require.Equal(t, http.StatusOK, rec.Code, "put omit: %s", rec.Body.String())
	pe = decode(t, rec.Body.Bytes())
	require.Nil(t, pe.CacheWrite1hPerM, "省略 → null（未发布，回退 5m 价）")
	stored = fs.priceEntries["cache-ttl-api"]
	require.NotNil(t, stored)
	require.Nil(t, stored.CacheWrite1hPerM)
}
