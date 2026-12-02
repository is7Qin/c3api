// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/service"
)

// TestUsageLogAPIProjectsCacheTTL 管理面 UsageLog 投影（spec 2026-12-01-cache-ttl-billing
// §6.1 #34）：1h 明细/审计价非零直通；token 列恒指针（0 也投影成 0），审计价
// nil → null（无价可判别于显式免费 0）。
func TestUsageLogAPIProjectsCacheTTL(t *testing.T) {
	price1h := int64(600_000)
	price5m := int64(510_000)
	dto := toAPIUsageLog(&domain.UsageLog{
		ID: 1, CacheCreationTokens: 500, CacheCreation1hTokens: 300,
		PriceCacheCreationMillis: &price5m, PriceCacheCreation1hMillis: &price1h,
	})
	require.NotNil(t, dto.CacheCreation1hTokens)
	require.Equal(t, int64(300), *dto.CacheCreation1hTokens)
	require.NotNil(t, dto.PriceCacheCreation1hMillis)
	require.Equal(t, int64(600_000), *dto.PriceCacheCreation1hMillis)

	// 无 1h 用量：token=0、审计价 null。
	dto = toAPIUsageLog(&domain.UsageLog{ID: 2})
	require.NotNil(t, dto.CacheCreation1hTokens, "token 列恒投影（0 是 0，不是 null）")
	require.Zero(t, *dto.CacheCreation1hTokens)
	require.Nil(t, dto.PriceCacheCreation1hMillis)
}

// TestGetUsageLogsCacheTokens /api/admin/usage_logs 响应含 cache read/creation 字段
// （toAPIUsageLog 手写映射接线）；缓存写 1h 两字段同样非零投影（spec
// 2026-12-01-cache-ttl-billing §6.1 #34）。
func TestGetUsageLogsCacheTokens(t *testing.T) {
	store := newFakeStore()
	price1h := int64(600_000)
	store.logs = []*domain.UsageLog{{
		ID: 1, RequestID: "r1", GroupID: 1, AccountID: 2, Model: "m",
		Format: domain.FormatAnthropic, StatusCode: 200, ErrorType: domain.ErrNone,
		InputTokens: 10, OutputTokens: 5, TotalTokens: 15,
		CacheReadTokens: 4, CacheCreationTokens: 5, CacheCreation1hTokens: 3,
		PriceCacheCreation1hMillis: &price1h,
		CreatedAt:                  time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC),
	}}
	svc := service.New(service.Deps{Store: store, Scheduler: fakeSched{}, Invalidate: service.NopInvalidator{}, Publisher: nil, RuleReload: nil, Auth: &fakeKeys{}, Log: nil, EmailCodeStore: store})
	h := New(svc)
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler { // admin token 中间件
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Header.Get("Authorization") != "Bearer admin-tok" {
				httpface.WriteErr(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			next.ServeHTTP(w, req)
		})
	})
	r.Mount("/", h.Router())

	req := httptest.NewRequest(http.MethodGet, "/api/admin/usage_logs?from=2026-08-07T00:00:00Z&to=2026-08-07T23:59:59Z", nil)
	req.Header.Set("Authorization", "Bearer admin-tok")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code, "logs: %s", rec.Body.String())
	var body LogsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Rows, 1)
	require.NotNil(t, body.Rows[0].CacheReadTokens, "响应含 CacheReadTokens")
	require.NotNil(t, body.Rows[0].CacheCreationTokens)
	require.Equal(t, int64(4), *body.Rows[0].CacheReadTokens)
	require.Equal(t, int64(5), *body.Rows[0].CacheCreationTokens)
	// 1h 明细/审计价非零投影（防恒 null/0 的静默漏映射）。
	require.NotNil(t, body.Rows[0].CacheCreation1hTokens)
	require.Equal(t, int64(3), *body.Rows[0].CacheCreation1hTokens)
	require.NotNil(t, body.Rows[0].PriceCacheCreation1hMillis)
	require.Equal(t, int64(600_000), *body.Rows[0].PriceCacheCreation1hMillis)
}
