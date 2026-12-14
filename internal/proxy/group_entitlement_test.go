// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 组资格硬生效（spec group-entitlement §8 W5）：
//   - guardPipeline 的 403 在 quota（429）与可花预检（402）之前：未授权 key
//     无论额度是否耗尽 / 可花是否为 0，都是 403 group not entitled；
//   - 错误面形状：OpenAI wire `{"error":{"message","type":"gateway_error"}}`、
//     gemini google 信封 `{"error":{"code":403,"message","status":
//     "PERMISSION_DENIED"}}`；
//   - 403 行落 err_logs（status=403 / error_type=auth / message=group not
//     entitled / user_id+key_id 来自 rm.meta——分支必须在 rm.meta=meta 之后 /
//     group_id 来自 meta.GroupID）；
//   - `/v1/models` 与 gemini 发现面（`/v1beta/models*`）同判 403（否则泄露私有
//     组模型清单）；两端的 403 **不**落 err_logs（既有行为：lookupGroupModels
//     不调 recordRejected）；
//   - 已授权（GroupEntitled=true）行为不变：200/402 与既有断言一致。
//
// 真实 PG 的软删组 ⇒ GroupEntitled=false 由 repository 的
// TestPGLoadKeysGroupEntitled 与 proxy 的 TestPGModels* 承担；本文件用显式
// `GroupEntitled: false` 的夹具（fail-closed 零值）。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// unauthorisedKey activeKey 的未授权形态：组资格显式 false（零值 = 拒绝）。
func unauthorisedKey(keyID, userID, groupID int64) domain.KeyMeta {
	meta := activeKey(keyID, userID, groupID)
	meta.GroupEntitled = false
	return meta
}

// billingProxyFor 在 newTestProxy 基座上开计费（可花预检/额度门禁生效）：
// bal 为 nil ⇒ 不替换余额快照（沿用测试默认：无余额条目）。
func billingProxyFor(t *testing.T, upstream string, balance map[int64]int64) *Proxy {
	t.Helper()
	p := newTestProxy(t, upstream, 1)
	bal := billing.NewBalances(fakeBalanceLoader{m: balance}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	p.cfg.BillingCapture = true
	p.bill = &BillingHooks{
		Resolver: &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}},
		Balances: bal,
	}
	return p
}

// TestGuardPipelineGroupEntitlement403 组资格 403 的**顺序**证据：
// 未授权 key + 耗尽额度 ⇒ 403（非 429 quota）；未授权 key + 可花 0 ⇒ 403
// （非 402 余额/组织拒付）；已授权 key 的既有语义（402/200）不变。
func TestGuardPipelineGroupEntitlement403(t *testing.T) {
	t.Run("未授权+耗尽额度 → 403 非 429", func(t *testing.T) {
		up := fakeOpenAI(t, "")
		defer up.Close()
		p := billingProxyFor(t, up.URL, map[int64]int64{1: 50000})
		meta := unauthorisedKey(1, 1, 10)
		meta.HasQuota = true
		meta.Quota = 100
		meta.QuotaUsed = 100 // remaining<=0 ⇒ allocBudget 直接把门禁标 exhausted
		p.auth.Upsert("ck-1", meta)
		require.True(t, p.auth.QuotaExhausted(meta),
			"夹具前提：quota 门禁确实已耗尽（否则本用例证明不了「403 在 quota 前」）")

		rec := httptest.NewRecorder()
		p.HandleChat(rec, chatReq("ck-1"))
		require.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())
		require.Contains(t, rec.Body.String(), "group not entitled")
		require.NotContains(t, rec.Body.String(), "quota exhausted", "不得漏成 429 quota")
		// 403 不触扣减（检查在 quota 前，纯读）
		snap := p.auth.gate.store.Load()
		require.Equal(t, int64(100), snap.quotas[1].consumed.Load(), "403 零 quota 消耗")
	})

	t.Run("未授权+可花 0 → 403 非 402", func(t *testing.T) {
		up := fakeOpenAI(t, "")
		defer up.Close()
		p := billingProxyFor(t, up.URL, map[int64]int64{1: 0})
		p.auth.Upsert("ck-1", unauthorisedKey(1, 1, 10))

		rec := httptest.NewRecorder()
		p.HandleChat(rec, chatReq("ck-1"))
		require.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())
		require.Contains(t, rec.Body.String(), "group not entitled")
		require.NotContains(t, rec.Body.String(), "insufficient balance", "不得漏成 402 可花预检")
	})

	t.Run("未授权+快照缺失（无钱包条目）→ 403 非 402", func(t *testing.T) {
		up := fakeOpenAI(t, "")
		defer up.Close()
		p := billingProxyFor(t, up.URL, map[int64]int64{})
		p.auth.Upsert("ck-1", unauthorisedKey(1, 1, 10))

		rec := httptest.NewRecorder()
		p.HandleChat(rec, chatReq("ck-1"))
		require.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())
		require.NotContains(t, rec.Body.String(), "insufficient balance")
	})

	t.Run("已授权+可花 0 → 402（行为不变）", func(t *testing.T) {
		up := fakeOpenAI(t, "")
		defer up.Close()
		p := billingProxyFor(t, up.URL, map[int64]int64{1: 0})
		p.auth.Upsert("ck-1", activeKey(1, 1, 10)) // GroupEntitled=true

		rec := httptest.NewRecorder()
		p.HandleChat(rec, chatReq("ck-1"))
		require.Equal(t, http.StatusPaymentRequired, rec.Code, "body=%s", rec.Body.String())
		require.Contains(t, rec.Body.String(), "insufficient balance",
			"组资格通过后既有可花预检语义原样（402）")
	})

	t.Run("已授权+余额足 → 200 上游命中（行为不变）", func(t *testing.T) {
		up := fakeOpenAI(t, "")
		defer up.Close()
		p := billingProxyFor(t, up.URL, map[int64]int64{1: 50000})

		rec := httptest.NewRecorder()
		p.HandleChat(rec, chatReq("ck-1"))
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		require.NoError(t, p.rec.Close(context.Background()))
	})
}

// TestGroupEntitlementForbiddenOpenAIEnvelope 403 OpenAI wire 信封 + err_logs 行
// 归属（user_id/key_id 非 0 证明分支在 rm.meta=meta 之后；group_id 来自
// meta.GroupID）+ 上游零命中。
func TestGroupEntitlementForbiddenOpenAIEnvelope(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyTimeoutLogs(t, up.URL, 1, store)
	p.auth.Upsert("ck-1", unauthorisedKey(1, 1, 10))

	rec := httptest.NewRecorder()
	p.HandleChat(rec, chatReq("ck-1"))
	require.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.Equal(t, `{"error":{"message":"group not entitled","type":"gateway_error"}}`+"\n",
		rec.Body.String(), "OpenAI wire 403 信封（errBodies 预编码查表命中，逐字节）")

	require.NoError(t, p.rec.Close(context.Background()))
	require.NoError(t, p.errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1, "403 行落 err_logs（既有 recordRejected 通路）")
	l := store.logs[0]
	require.Equal(t, http.StatusForbidden, l.StatusCode)
	require.Equal(t, domain.ErrAuth, l.ErrorType, "403 与 401 同桶：凭据/授权失败")
	require.Equal(t, int64(1), l.UserID, "user_id 来自 rm.meta（403 分支在 rm.meta=meta 之后）")
	require.Equal(t, int64(1), l.KeyID, "key_id 来自 rm.meta")
	require.Equal(t, int64(10), l.GroupID, "group_id 来自 meta.GroupID")
	require.NotNil(t, l.ErrorMessage)
	require.Equal(t, "group not entitled", *l.ErrorMessage)
	require.NotContains(t, *l.ErrorMessage, "priv", "文案不泄露组名/可见性")
}

// TestGroupEntitlementForbiddenGeminiEnvelope gemini 客户端面 403 = google 信封
// （PERMISSION_DENIED；不是 OpenAI 信封，不是 401/402/404/429）。
func TestGroupEntitlementForbiddenGeminiEnvelope(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	p := newTestProxy(t, up.URL, 1)
	p.auth.Upsert("ck-1", unauthorisedKey(1, 1, 10))

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:generateContent", geminiBody))
	require.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())
	require.JSONEq(t,
		`{"error":{"code":403,"message":"group not entitled","status":"PERMISSION_DENIED"}}`,
		rec.Body.String(), "gemini 403 信封（writeGatewayTypeError 的 google 分支）")
	require.NoError(t, p.rec.Close(context.Background()))
}

// TestModelsGroupEntitlementForbidden 发现面同判：`/v1/models` 与 gemini
// `/v1beta/models`、`/v1beta/models/{model}` 对未授权 key 一律 403（否则私有组
// 模型清单会泄露）；已授权 key 照常 200（行为不变）。
func TestModelsGroupEntitlementForbidden(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	p := newTestProxy(t, up.URL, 1)
	p.auth.Upsert("ck-1", unauthorisedKey(1, 1, 10)) // 未授权
	p.auth.Upsert("ck-2", activeKey(2, 1, 10))       // 已授权（对照）
	router := AIRouter(p)

	get := func(key, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	t.Run("/v1/models 未授权 → 403 OpenAI 信封", func(t *testing.T) {
		rec := get("ck-1", "/v1/models")
		require.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())
		require.Equal(t, `{"error":{"message":"group not entitled","type":"gateway_error"}}`+"\n",
			rec.Body.String())
	})
	t.Run("/v1beta/models 未授权 → 403 google 信封", func(t *testing.T) {
		rec := get("ck-1", "/v1beta/models")
		require.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())
		require.JSONEq(t,
			`{"error":{"code":403,"message":"group not entitled","status":"PERMISSION_DENIED"}}`,
			rec.Body.String())
	})
	t.Run("/v1beta/models/{model} 未授权 → 403 google 信封", func(t *testing.T) {
		rec := get("ck-1", "/v1beta/models/gpt-4o")
		require.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())
		require.JSONEq(t,
			`{"error":{"code":403,"message":"group not entitled","status":"PERMISSION_DENIED"}}`,
			rec.Body.String())
	})
	t.Run("已授权 → 200（发现面行为不变）", func(t *testing.T) {
		rec := get("ck-2", "/v1/models")
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		require.Contains(t, rec.Body.String(), `"data":[`)
		rec = get("ck-2", "/v1beta/models")
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		require.Contains(t, rec.Body.String(), `"models":[`)
	})
}

// TestModelsGroupEntitlementForbiddenNotLogged 发现面的 403 **不**落 err_logs
// （既有行为：lookupGroupModels 不调 recordRejected——不是新漏记，是端点冷面
// 语义；热点拒绝审计在 guardPipeline 那侧）。同时上游零命中。
func TestModelsGroupEntitlementForbiddenNotLogged(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyTimeoutLogs(t, up.URL, 1, store)
	p.auth.Upsert("ck-1", unauthorisedKey(1, 1, 10))

	router := AIRouter(p)
	for _, path := range []string{"/v1/models", "/v1beta/models", "/v1beta/models/gpt-4o"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer ck-1")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s: body=%s", path, rec.Body.String())
	}
	require.NoError(t, p.rec.Close(context.Background()))
	require.NoError(t, p.errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Empty(t, store.logs, "发现面 403 不落 err_logs（lookupGroupModels 不调 recordRejected）")
}
