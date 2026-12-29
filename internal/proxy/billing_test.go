// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/aiclient"
)

// proxyPricing 测试价格行：gpt-4o 基础价 $100/$200 每 1M（1e7/2e7 毫分），
// priority 档 $200/$300，fast ×2.0。非流式上游返回 usage 3/5 tokens →
// auto 130 毫分 / priority 210 / fast 260。
func proxyPricingEntry() *domain.PriceEntry {
	return &domain.PriceEntry{
		Model: "gpt-4o", Mode: domain.PriceModeToken,
		InputPerM:  new(int64(1e7)),
		OutputPerM: new(int64(2e7)),
		Source:     domain.PricingSourceManual,
	}
}

func proxyPricingVariants() []*domain.PriceVariant {
	return []*domain.PriceVariant{
		{Seq: 1, ServiceTier: new("priority"), SetInputPerM: new(int64(2e7)), SetOutputPerM: new(int64(3e7))},
		{Seq: 2, ServiceTier: new("fast"), MultBP: new(20000)},
	}
}

// proxyPricingUltrafastVariant ultrafast 档测试变体（HTTP/WS 用例共用；seq 3
// 顺延既有夹具）：四分量齐全，3/5 tokens → 780 毫分；WS 带缓存读数见
// caller_responses_ws_test.go（722 毫分）。测试夹具的 Seq 字面量属固定数据。
func proxyPricingUltrafastVariant() *domain.PriceVariant {
	return &domain.PriceVariant{
		Seq: 3, ServiceTier: new("ultrafast"),
		SetInputPerM: new(int64(6e7)), SetOutputPerM: new(int64(1.2e8)),
		SetCacheReadPerM: new(int64(30000)), SetCacheCreationPerM: new(int64(750000)),
	}
}

// proxyPricingVariantsWithUltrafast 既有 priority/fast 夹具 + ultrafast 变体。
func proxyPricingVariantsWithUltrafast() []*domain.PriceVariant {
	return append(proxyPricingVariants(), proxyPricingUltrafastVariant())
}

//go:fix inline
func strPtr(s string) *string { return new(s) }

// 兼容旧名：proxyPricing 返回基底 entry（变体需另配 variants map）。
func proxyPricing() *domain.PriceEntry { return proxyPricingEntry() }

// fakePriceLookup 内存价格快照（proxy 计费测试用）。failFrom > 0 = 第 N 次
// 价格查询起恒失败（模拟预检后快照被删竞态）。规则走与 service 相同的 domain 解析核。
// groupIDs 记录每次调用收到的 groupID（预检/计费 groupID 传递断言面）。
type fakePriceLookup struct {
	mu       sync.Mutex
	entries  map[string]*domain.PriceEntry
	variants map[string][]*domain.PriceVariant
	override *domain.GroupPriceOverride
	call     int
	failFrom int
	groupIDs []int64
}

func (f *fakePriceLookup) lookup(groupID int64, model string) (*domain.PriceEntry, []*domain.PriceVariant, *domain.GroupPriceOverride) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call++
	f.groupIDs = append(f.groupIDs, groupID)
	if f.failFrom > 0 && f.call >= f.failFrom {
		return nil, nil, nil
	}
	ov := f.override
	if ov != nil && (ov.GroupID != groupID || ov.Model != model) {
		ov = nil
	}
	return f.entries[model], f.variants[model], ov
}

func (f *fakePriceLookup) PrecheckPricesForGroup(groupID int64, model, tier string, at time.Time, format domain.RequestFormat) domain.PriceStatus {
	entry, variants, ov := f.lookup(groupID, model)
	return domain.PrecheckEntryPricesForGroup(entry, variants, ov, tier, at, format)
}

func (f *fakePriceLookup) ResolvePricesForGroup(groupID int64, model string, promptTokens int64, tier string, at time.Time) (domain.ResolvedPrices, bool) {
	entry, variants, ov := f.lookup(groupID, model)
	return domain.ResolveEntryPricesForGroup(entry, variants, ov, tier, promptTokens, at)
}

// newTestProxyBillingLogs 构造注入计费钩子的测试代理（默认 gpt-4o 模板 + 捕获
// 日志；policy nil = 恒透传）。Balances 空快照 → 倍率默认 ×1（断言恒等，
// 无 nil 容忍：hooks 四字段齐备）。
func newTestProxyBillingLogs(t *testing.T, upstream string, prices *fakePriceLookup, policy func(billing.Tier) billing.TierPolicyMode, logs usage.LogInserter) *Proxy {
	t.Helper()
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: upstream,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"},
	}
	return newTestProxyTplTimeoutLogs(t, tpl, 1, true, 30*time.Second, logs, &BillingHooks{
		Resolver:   prices,
		Balances:   billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil),
		TierPolicy: policy,
	})
}

// TestProxyBillingNoPrice402 缺价预检：计费启用且模型无价格 → 402 + 释放并发槽
// + 无明细（源头修复：本地预用量拒绝不产生 usage_logs/pending——无 tokens
// 无 cost 的拒绝每请求一条明细即拒绝风暴无界积压源），上游一个请求都不许收到
// （先 Release 再记录）。
func TestProxyBillingNoPrice402(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(500)
	}))
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{}}, nil, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	require.Equal(t, http.StatusPaymentRequired, rec.Code, "body=%s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "no price", "402 文案说明缺价")
	require.Zero(t, hits.Load(), "缺价不得转发上游")
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "402 路径必须释放并发槽")
	require.Zero(t, p.rec.Pending(), "预用量拒绝不产生明细 pending")
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Empty(t, store.logs, "预用量拒绝不产生 usage_logs 明细")
}

func TestBillingWidePrice(t *testing.T) {
	const unit = int64(domain.MoneyUnitsPerUSD)
	t.Run("global and group multipliers", func(t *testing.T) {
		v := &domain.PriceVariant{CtxMin: new(int64(1)), MultBP: new(100000)}
		rp, ok := domain.ResolveEntryPricesForGroup(&domain.PriceEntry{
			Mode: domain.PriceModeToken, InputPerM: new(20 * unit), OutputPerM: new(20 * unit),
		}, []*domain.PriceVariant{v}, &domain.GroupPriceOverride{Rules: []*domain.PriceVariant{v}},
			"", 1_000_000, time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
		require.True(t, ok)
		cost, ok := billing.CostFromResolvedCacheTTL(rp, 1000000, 0, 0, 0, 0)
		require.True(t, ok)
		require.Equal(t, 2000*unit, cost)
	})
	t.Run("two tools at 10x", func(t *testing.T) {
		a, ok := billing.CallCostFromResolved(domain.ResolvedPrices{PricePerCall: new(50000 * unit)}, 1)
		require.True(t, ok)
		require.Equal(t, 50000*unit, a)
		cost, ok := applyMultiplier(a+a, 100000)
		require.True(t, ok)
		require.Equal(t, 1000000*unit, cost)
	})
}

func TestProxyBillingUnknownPromptPrice(t *testing.T) {
	const high = int64(5_000_000_000_000_000_000)
	short := &domain.PriceVariant{CtxMax: new(int64(1)), MultBP: new(20000)}
	long := &domain.PriceVariant{CtxMin: new(int64(1)), SetInputPerM: new(int64(1_000_000))}
	double := &domain.PriceVariant{MultBP: new(20000)}
	for _, tc := range []struct {
		name          string
		global, group []*domain.PriceVariant
		input, cost   int64
	}{
		{"unknown is not zero", []*domain.PriceVariant{short}, nil, high, 15_000_000_000_100},
		{"earlier rule shadows overflow", []*domain.PriceVariant{long, double}, nil, 1_000_000, 103},
		{"group unknown is not zero", nil, []*domain.PriceVariant{short}, high, 15_000_000_000_100},
		{"earlier group rule shadows overflow", nil, []*domain.PriceVariant{long, double}, 1_000_000, 103},
		{"global context changes group product", []*domain.PriceVariant{long}, []*domain.PriceVariant{double}, 2_000_000, 206},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := fakeOpenAI(t, "")
			defer up.Close()
			store := &captureLogStore{}
			entry := proxyPricingEntry()
			entry.InputPerM = new(high)
			prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{entry.Model: entry},
				variants: map[string][]*domain.PriceVariant{entry.Model: tc.global}}
			if tc.group != nil {
				prices.override = &domain.GroupPriceOverride{GroupID: 10, Model: entry.Model, Rules: tc.group}
			}
			p := newTestProxyBillingLogs(t, up.URL, prices, nil, store)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
			req.Header.Set("Authorization", "Bearer ck-1")
			rec := httptest.NewRecorder()
			p.HandleChat(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)
			require.NoError(t, p.rec.Close(t.Context()))
			store.mu.Lock()
			defer store.mu.Unlock()
			require.Len(t, store.logs, 1)
			l := store.logs[0]
			require.Equal(t, domain.ErrNone, l.ErrorType)
			require.Equal(t, int64(3), l.InputTokens)
			require.Equal(t, new(tc.input), l.PriceInputMillis)
			require.Equal(t, tc.cost, l.RawCost)
			require.Equal(t, tc.cost, l.Cost)
		})
	}
}

func TestProxyBillingPriceOverflow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rule   *domain.PriceVariant
		status int
	}{
		{"tier known before dispatch", &domain.PriceVariant{ServiceTier: new("fast"), MultBP: new(20000)}, 402},
		{"prompt size known after dispatch", &domain.PriceVariant{CtxMin: new(int64(1)), MultBP: new(20000)}, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := fakeOpenAI(t, "")
			defer up.Close()
			store := &captureLogStore{}
			entry := proxyPricingEntry()
			entry.InputPerM = new(int64(math.MaxInt64))
			prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{entry.Model: entry},
				variants: map[string][]*domain.PriceVariant{entry.Model: {tc.rule}}}
			p := newTestProxyBillingLogs(t, up.URL, prices, nil, store)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[],"service_tier":"fast"}`))
			req.Header.Set("Authorization", "Bearer ck-1")
			rec := httptest.NewRecorder()
			p.HandleChat(rec, req)
			require.NoError(t, p.rec.Close(context.Background()))
			require.NoError(t, p.errlog.Close(context.Background()))
			require.Equal(t, tc.status, rec.Code)
			store.mu.Lock()
			defer store.mu.Unlock()
			require.Len(t, store.logs, 1)
			l := store.logs[0]
			if tc.status == 402 {
				require.Contains(t, rec.Body.String(), "no price configured for this model")
				require.NotContains(t, rec.Body.String(), "overflow")
				require.Equal(t, 1, prices.call)
				require.Equal(t, domain.ErrBilling, l.ErrorType)
				require.NotNil(t, l.ErrorMessage)
				require.Equal(t, "billing price overflow", *l.ErrorMessage)
				return
			}
			require.Equal(t, domain.ErrNone, l.ErrorType)
			require.Equal(t, "price_overflow", l.BillingTier)
			require.Equal(t, int64(3), l.InputTokens)
			require.Equal(t, int64(5), l.OutputTokens)
			require.Zero(t, l.Cost)
			require.Zero(t, l.RawCost)
		})
	}
}

// TestProxyBillingAppliesCost finish applyBilling：成功请求按 tokens 计算毫分
// 成本（BillingTier=auto，无 service_tier）。
func TestProxyBillingAppliesCost(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, nil, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "auto", store.logs[0].BillingTier, "无 service_tier → auto")
	require.Equal(t, int64(130), store.logs[0].Cost, "3×1e7+5×2e7 → 130 毫分")
	require.False(t, store.logs[0].AboveHit)
	// 价格快照（每 M token 毫分）：基础单价直读 + 无缓存分量 → 缓存价 nil；
	// 非流式无首 token → TTFT nil
	require.Equal(t, int64(1e7), *store.logs[0].PriceInputMillis, "输入单价快照（基础价）")
	require.Equal(t, int64(2e7), *store.logs[0].PriceOutputMillis, "输出单价快照（基础价）")
	require.Nil(t, store.logs[0].PriceCacheReadMillis, "无缓存读 → nil")
	require.Nil(t, store.logs[0].PriceCacheCreationMillis, "无缓存写 → nil")
	require.Nil(t, store.logs[0].TTFTMS, "非流式 → TTFT nil")
}

func TestProxyBilledQuotaUsesFinalCost(t *testing.T) {
	// Given
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 50000}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	p := newTestProxyBillingKeys(t, map[string]domain.KeyMeta{
		"ck-1": func() domain.KeyMeta {
			meta := activeKey(1, 1, 10)
			meta.HasQuota = true
			meta.Quota = 260
			return meta
		}(),
	}, map[int64][]*domain.Account{10: {{
		ID: 1, TemplateID: 1, Template: &domain.Template{
			ID: 1, Name: "t", BaseURL: up.URL,
			CredentialType:   credential.TypeAPIKey,
			SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"},
		}, UpstreamKey: "sk-upstream", Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
	}}}, bal, store)

	// When
	for i := range 3 {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
		req.Header.Set("Authorization", "Bearer ck-1")
		rec := httptest.NewRecorder()
		p.HandleChat(rec, req)
		if i < 2 {
			require.Equal(t, http.StatusOK, rec.Code, "request %d body=%s", i+1, rec.Body.String())
			continue
		}
		require.Equal(t, http.StatusTooManyRequests, rec.Code, "request %d body=%s", i+1, rec.Body.String())
	}

	// Then
	require.NoError(t, p.rec.Close(context.Background()))
}

func TestProxyBillingDisabledSkipsKeyQuota(t *testing.T) {
	// Given
	meta := activeKey(1, 1, 10)
	meta.HasQuota = true
	meta.Quota = 1
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": meta}}, noopUserLoader{}, nil, nil, false)
	require.NoError(t, auth.Reload(context.Background()))

	// When
	got := auth.DeductQuota(meta.KeyID, 1)

	// Then
	require.Zero(t, got)
	_, ok := auth.gate.store.Load().quotas[meta.KeyID]
	require.False(t, ok)
	require.False(t, auth.QuotaExhausted(meta))
}

func TestProxyNoQuotaSkipsKeyQuotaWork(t *testing.T) {
	// Given
	meta := activeKey(1, 1, 10)
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": meta}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(context.Background()))

	// When
	got := auth.DeductQuota(meta.KeyID, 130)

	// Then
	require.Zero(t, got)
	_, ok := auth.gate.store.Load().quotas[meta.KeyID]
	require.False(t, ok)
	require.False(t, auth.QuotaExhausted(meta))
}

func TestProxyZeroCostSkipsKeyQuotaWork(t *testing.T) {
	// Given
	meta := activeKey(1, 1, 10)
	meta.HasQuota = true
	meta.Quota = 100
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": meta}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(context.Background()))

	// When
	got := auth.DeductQuota(meta.KeyID, 0)

	// Then
	require.Zero(t, got)
	require.Zero(t, auth.gate.store.Load().quotas[meta.KeyID].consumed.Load())
}

func TestProxyDeductQuotaReturnsEachDelta(t *testing.T) {
	// Given
	meta := activeKey(1, 1, 10)
	meta.HasQuota = true
	meta.Quota = 500
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": meta}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(context.Background()))

	// When
	first := auth.DeductQuota(meta.KeyID, 130)
	second := auth.DeductQuota(meta.KeyID, 130)

	// Then
	require.Equal(t, int64(130), first)
	require.Equal(t, int64(130), second)
	require.Equal(t, int64(260), auth.gate.store.Load().quotas[meta.KeyID].consumed.Load())
}

// captureQuotaWriter 记录 AddQuotaUsed 累计 delta（proxy 面 quota 回写观测）。
type captureQuotaWriter struct {
	mu    sync.Mutex
	total map[int64]int64
}

func (q *captureQuotaWriter) AddQuotaUsed(ctx context.Context, deltas map[int64]int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.total == nil {
		q.total = map[int64]int64{}
	}
	for k, d := range deltas {
		q.total[k] += d
	}
	return nil
}

// TestProxyFinishQuotaWritesBackWithoutUsageCapture 解耦：UsageCapture=false +
// BillingCapture=true——普通 usage 明细跳过落库，Key quota 仍经 finish 显式
// AddQuota 独立回写；两次 Cost=130 合计 260（Record 不再推导，无双计费）。
func TestProxyFinishQuotaWritesBackWithoutUsageCapture(t *testing.T) {
	// Given
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 50000}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	q := &captureQuotaWriter{}
	p := newTestProxyBillingKeys(t, map[string]domain.KeyMeta{
		"ck-1": func() domain.KeyMeta {
			meta := activeKey(1, 1, 10)
			meta.HasQuota = true
			meta.Quota = 100000
			return meta
		}(),
	}, map[int64][]*domain.Account{10: {{
		ID: 1, TemplateID: 1, Template: &domain.Template{
			ID: 1, Name: "t", BaseURL: up.URL,
			CredentialType:   credential.TypeAPIKey,
			SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"},
		}, UpstreamKey: "sk-upstream", Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
	}}}, bal, store, q)
	p.cfg.UsageCapture = false

	// When: 两次请求（每次最终 Cost=130）
	for i := range 2 {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
		req.Header.Set("Authorization", "Bearer ck-1")
		rec := httptest.NewRecorder()
		p.HandleChat(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "request %d body=%s", i+1, rec.Body.String())
	}
	require.NoError(t, p.rec.Close(context.Background()))

	// Then: 明细跳过、quota 独立回写且只计一次
	store.mu.Lock()
	require.Empty(t, store.logs, "UsageCapture=false → 普通 usage 明细不落库")
	store.mu.Unlock()
	q.mu.Lock()
	defer q.mu.Unlock()
	require.Equal(t, map[int64]int64{1: 260}, q.total, "quota 按最终 Cost 独立回写（130+130=260，无双计费）")
}

func TestHTTPBillableEffects(t *testing.T) {
	bal := billing.NewBalances(fakeBalanceLoader{gm: map[int64]int{10: 20000}}, nil)
	require.NoError(t, bal.Reload(t.Context()))
	sel := &api.Selection{AccountID: 1, UpstreamKey: "fixture-key",
		SupplierFinance: domain.SupplierFinance{Ready: true, UID: 100, Bp: 5000, Rev: 1}}
	for _, tc := range []struct {
		name         string
		et           domain.ErrorType
		commit       *string
		free         bool
		raw, cost    int64
		usageN, errN int
	}{
		{"not_sent", domain.ErrAbort, new("not_sent"), false, 0, 0, 0, 1},
		{"upstream_responded", domain.ErrTimeout, new("upstream_responded"), false, 0, 0, 0, 1},
		{"unknown", domain.Err4xx, nil, false, 0, 0, 0, 1},
		{"sent_ambiguous", domain.ErrNetwork, new("sent_ambiguous"), false, 130, 260, 1, 1},
		{"response_started", domain.ErrAbort, new("response_started"), false, 130, 260, 1, 1},
		{"success", domain.ErrNone, nil, false, 130, 260, 1, 0},
		{"free_only", domain.ErrNone, nil, true, 130, 0, 1, 0},
	} {
		for _, capture := range []struct{ usage, billing bool }{{true, true}, {true, false}, {false, true}, {false, false}} {
			t.Run(fmt.Sprintf("%s/usage=%t/billing=%t", tc.name, capture.usage, capture.billing), func(t *testing.T) {
				p, us, es, q, key := roundBillingProxy(t, "")
				p.cfg.UsageCapture, p.cfg.BillingCapture = capture.usage, capture.billing
				p.bill.Balances = bal
				l := &domain.UsageLog{
					RequestID: "delivery", GroupID: key.GroupID, UserID: key.UserID, KeyID: key.KeyID, AccountID: sel.AccountID,
					Format: domain.FormatOpenAIChat, Model: "gpt-4o", InputTokens: 3, OutputTokens: 5, TotalTokens: 8,
					ErrorType: tc.et, CommitState: tc.commit, FreeOnly: tc.free,
				}
				if tc.et != domain.ErrNone {
					l.ErrorMessage = new("failed: fixture-key")
				}
				p.recordAttemptLog(t.Context(), time.Time{}, sel, l)
				used, errs := drainSurface(t, p, us, es)
				wantDelta := int64(0)
				if capture.billing {
					wantDelta = tc.cost
				}
				require.Equal(t, wantDelta, (&proxyQuotaProbe{p}).consumed())
				require.Equal(t, wantDelta, roundQuotaSum(q))
				require.Equal(t, tc.cost, l.Cost)
				require.Equal(t, tc.raw, l.RawCost)
				require.EqualValues(t, 8, l.TotalTokens)
				if tc.raw == 0 {
					require.Nil(t, l.PriceInputMillis)
					require.Nil(t, l.PriceOutputMillis)
				}
				if !capture.usage {
					require.Empty(t, used)
					require.Empty(t, errs)
					require.Zero(t, l.SupplierUserID)
					require.Zero(t, l.SupplierEarnMillis)
					return
				}
				require.Len(t, used, tc.usageN)
				require.Len(t, errs, tc.errN)
				require.EqualValues(t, 100, l.SupplierUserID)
				require.Equal(t, tc.cost/2, l.SupplierEarnMillis)
				require.Equal(t, tc.cost == 0, l.SupplierCredited)
				if len(used) != 0 {
					require.Equal(t, !capture.billing, used[0].Billed)
				}
				if len(errs) != 0 {
					require.Equal(t, new("failed: [redacted]"), errs[0].ErrorMessage)
				}
			})
		}
	}
}

func TestProxyFinishBillingDisabledSkipsQuotaDeduction(t *testing.T) {
	for _, tc := range []struct {
		capture bool
		delta   int64
	}{{false, 0}, {true, 130}} {
		t.Run(fmt.Sprintf("billing=%t", tc.capture), func(t *testing.T) {
			p, us, es, q, key := roundBillingProxy(t, "")
			p.cfg.BillingCapture = tc.capture
			p.finish(t.Context(), time.Time{}, nil, &domain.UsageLog{
				KeyID: key.KeyID, UserID: key.UserID, GroupID: key.GroupID, ErrorType: domain.ErrNone,
				Format: domain.FormatOpenAIChat, Model: "gpt-4o", InputTokens: 3, OutputTokens: 5, TotalTokens: 8,
			})
			used, errs := drainSurface(t, p, us, es)
			require.Empty(t, errs)
			require.Len(t, used, 1)
			require.EqualValues(t, 130, used[0].RawCost)
			require.EqualValues(t, 130, used[0].Cost)
			require.Equal(t, tc.delta, (&proxyQuotaProbe{p}).consumed())
			require.Equal(t, tc.delta, roundQuotaSum(q))
		})
	}
}

// quotaKeyWith 构造带额度 KeyMeta（跨路径 quota 回归统一基座：quota 足够大，
// 断言点在 consumed 值而非拦截）。
func quotaKeyWith(quota int64) domain.KeyMeta {
	meta := activeKey(1, 1, 10)
	meta.HasQuota = true
	meta.Quota = quota
	return meta
}

// enableKeyQuota 测试侧开启额度门禁（等价 New 期 cfg.BillingCapture=true 装配：
// 翻转开关 + gate 策略 + 带额度 key 入快照）。
func enableKeyQuota(t *testing.T, p *Proxy, quota int64) *proxyQuotaProbe {
	t.Helper()
	p.cfg.BillingCapture = true
	p.auth.Upsert("ck-1", quotaKeyWith(quota))
	return &proxyQuotaProbe{p: p}
}

// proxyQuotaProbe gate 内 quota 观测缝（读 consumed 原子值）。
type proxyQuotaProbe struct{ p *Proxy }

func (q *proxyQuotaProbe) consumed() int64 {
	entry, ok := q.p.auth.gate.store.Load().quotas[1]
	if !ok {
		return -1 // 条目缺失（区分 0：no-op 路径应无条目或 consumed=0，调用方断言）
	}
	return entry.consumed.Load()
}

// TestProxyQuotaDeductedByImageCost 跨路径回归：images 端点 quota
// 按最终 Cost 后扣（per-image 5400 毫分 × 2 张 = 10800），非 TotalTokens=3——
// 若扣减源回退 TotalTokens，consumed 恒 3，断言立即失败。
func TestProxyQuotaDeductedByImageCost(t *testing.T) {
	// Given：2 张图 + image_tokens usage（Cost=10800 / TotalTokens=3 可区分）
	const body = `{"created":1720000000,"data":[{"b64_json":"QUJD"},{"b64_json":"REVG"}],"usage":{"input_tokens":2,"output_tokens":3,"input_tokens_details":{"image_tokens":1},"output_tokens_details":{"image_tokens":2}}}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer up.Close()
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 50000}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	store := &captureLogStore{}
	p := newTestImagesProxyWithBill(t, up.URL, &BillingHooks{
		Resolver: &fakeImagePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-image-1": perImagePriceRow("gpt-image-1")}},
		Balances: bal,
	}, store)
	probe := enableKeyQuota(t, p, 100000)

	// When
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"gpt-image-1","prompt":"a cat","n":2}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleImagesGenerations(rec, req)

	// Then
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	require.Equal(t, int64(10800), probe.consumed(), "images 按最终 Cost 扣额度（10800 ≠ TotalTokens 3）")
	require.NoError(t, p.rec.Close(context.Background()))
}

// TestProxyQuotaNoDeltaOn4xxAndExhausted 跨路径回归：4xx 透传（finish
// 带零用量行 → Cost=0 → 零 delta）与上游耗尽（recordLog 路径，不经 finish）
// 均不产生 quota 扣减。
func TestProxyQuotaNoDeltaOn4xxAndExhausted(t *testing.T) {
	t.Run("4xx_passthrough", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"injected 400"}}`))
		}))
		defer up.Close()
		bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 50000}}, nil)
		require.NoError(t, bal.Reload(context.Background()))
		p := newTestProxyBillingKeys(t, map[string]domain.KeyMeta{"ck-1": quotaKeyWith(100000)},
			map[int64][]*domain.Account{10: {{
				ID: 1, TemplateID: 1, Template: &domain.Template{
					ID: 1, Name: "t", BaseURL: up.URL,
					CredentialType:   credential.TypeAPIKey,
					SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"},
				}, UpstreamKey: "sk-upstream", Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
			}}}, bal, &captureLogStore{})
		probe := &proxyQuotaProbe{p: p}

		rec := httptest.NewRecorder()
		p.HandleChat(rec, chatReq("ck-1"))
		require.Equal(t, http.StatusBadRequest, rec.Code, "4xx 透传: body=%s", rec.Body.String())
		require.Zero(t, probe.consumed(), "4xx 路径零 quota delta（finish 零用量行 Cost=0）")
		require.NoError(t, p.rec.Close(context.Background()))
	})

	t.Run("upstream_exhausted", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer up.Close()
		bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 50000}}, nil)
		require.NoError(t, bal.Reload(context.Background()))
		p := newTestProxyBillingKeys(t, map[string]domain.KeyMeta{"ck-1": quotaKeyWith(100000)},
			map[int64][]*domain.Account{10: {{
				ID: 1, TemplateID: 1, Template: &domain.Template{
					ID: 1, Name: "t", BaseURL: up.URL,
					CredentialType:   credential.TypeAPIKey,
					SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"},
				}, UpstreamKey: "sk-upstream", Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
			}}}, bal, &captureLogStore{})
		probe := &proxyQuotaProbe{p: p}

		rec := httptest.NewRecorder()
		p.HandleChat(rec, chatReq("ck-1"))
		require.Equal(t, http.StatusBadGateway, rec.Code, "耗尽路径归一化 502（seed 规则）: body=%s", rec.Body.String())
		require.Zero(t, probe.consumed(), "耗尽路径零 quota delta（recordLog 不经 finish）")
		require.NoError(t, p.rec.Close(context.Background()))
	})
}

// TestProxyQuotaDeductedByStreamAbortCost 跨路径回归：上游流中止
// （recordStreamAbort → finish）按已收 usage 帧的最终 Cost 扣额度（190 毫分），
// 非 TotalTokens=12——abort 计费与 quota 同源同值。
func TestProxyQuotaDeductedByStreamAbortCost(t *testing.T) {
	// Given：首帧带 usage 后停滞 → UpstreamStreamTimeout(100ms) 中止
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12}}`+"\n\n")
		fl.Flush()
		<-r.Context().Done()
	}))
	defer up.Close()
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 50000}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: up.URL,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"},
	}
	store := &captureLogStore{}
	p := newTestProxyTplTimeoutLogs(t, tpl, 1, true, 100*time.Millisecond, store, &BillingHooks{
		Resolver: &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}},
		Balances: bal,
	})
	probe := enableKeyQuota(t, p, 100000)

	// When
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	// Then
	p.sched.FlushRules()
	require.Equal(t, int64(190), probe.consumed(), "abort 按最终 Cost 扣额度（5×1e7+7×2e7=190 ≠ TotalTokens 12）")
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Equal(t, domain.ErrTimeout, store.logs[0].ErrorType,
		"序 0b：网关 UpstreamStreamTimeout（sentinel）⇒ timeout（旧实现记 network/abort）")
}

// TestProxyQuotaNoDeltaOnRecordPath 跨路径回归：record 入口（WS 首
// 字节前 499 等无并发槽失败路径）即使携带 token 用量，也不产生任何 quota
// delta——gate 不动、Recorder quota map 不新增、writer 零调用。额度 delta 唯一
// 生产入口是 finish 的 DeductQuota→AddQuota。
func TestProxyQuotaNoDeltaOnRecordPath(t *testing.T) {
	// Given
	up := fakeOpenAI(t, "")
	defer up.Close()
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 50000}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	q := &captureQuotaWriter{}
	p := newTestProxyBillingKeys(t, map[string]domain.KeyMeta{"ck-1": quotaKeyWith(100000)},
		map[int64][]*domain.Account{10: {{
			ID: 1, TemplateID: 1, Template: &domain.Template{
				ID: 1, Name: "t", BaseURL: up.URL,
				CredentialType:   credential.TypeAPIKey,
				SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"},
			}, UpstreamKey: "sk-upstream", Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
		}}}, bal, &captureLogStore{}, q)
	probe := &proxyQuotaProbe{p: p}

	// When：record 携带 TotalTokens=8 的 499/abort 行（旧实现曾从 token 推导额度）
	p.record(context.Background(), "req-rec", 10, 1, "gpt-4o", "", domain.FormatOpenAIResponsesWS,
		statusClientClosedRequest, domain.ErrAbort, CommitSentAmbiguous, 0, usageTuple{it: 3, ot: 5}, time.Now())
	require.NoError(t, p.rec.Close(context.Background()))

	// Then：三面无副作用
	require.Zero(t, probe.consumed(), "record 不动 gate consumed")
	q.mu.Lock()
	defer q.mu.Unlock()
	require.Empty(t, q.total, "record 不产生 quota 回写 delta（Recorder 零推导）")
}

// TestProxyQuotaDeductsFinalCostAfterMultiplier 跨路径回归：quota
// 扣减源 = 倍率后最终 Cost（用户-组专属 ×2 → 每请求 260，非 raw 130）——
// quota=520 时两笔放行第三笔 429；若误扣 raw Cost 则 consumed=260 第三笔仍放行。
func TestProxyQuotaDeductsFinalCostAfterMultiplier(t *testing.T) {
	// Given
	up := fakeOpenAI(t, "")
	defer up.Close()
	bal := billing.NewBalances(fakeBalanceLoader{
		m:  map[int64]int64{1: 50000},
		am: map[billing.AssignmentKey]int{{UserID: 1, GroupID: 10}: 20000},
	}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	p := newTestProxyBillingKeys(t, map[string]domain.KeyMeta{"ck-1": quotaKeyWith(520)},
		map[int64][]*domain.Account{10: {{
			ID: 1, TemplateID: 1, Template: &domain.Template{
				ID: 1, Name: "t", BaseURL: up.URL,
				CredentialType:   credential.TypeAPIKey,
				SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"},
			}, UpstreamKey: "sk-upstream", Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
		}}}, bal, &captureLogStore{})
	probe := &proxyQuotaProbe{p: p}

	// When/Then：260+260 放行，第三笔 429（无复核能力 → 耗尽即拦）
	for i := range 2 {
		rec := httptest.NewRecorder()
		p.HandleChat(rec, chatReq("ck-1"))
		require.Equal(t, http.StatusOK, rec.Code, "request %d body=%s", i+1, rec.Body.String())
	}
	require.Equal(t, int64(520), probe.consumed(), "倍率后 Cost 累计（260×2，非 raw 130×2）")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, chatReq("ck-1"))
	require.Equal(t, http.StatusTooManyRequests, rec.Code, "body=%s", rec.Body.String())
	require.NoError(t, p.rec.Close(context.Background()))
}

// TestProxyBillingTierPriority service_tier=priority：BillingTier 归一化落日志，
// 成本按 priority 单价档计算（210 ≠ auto 130）。
func TestProxyBillingTierPriority(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, nil, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","service_tier":"priority","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "priority", store.logs[0].BillingTier)
	require.Equal(t, int64(210), store.logs[0].Cost, "priority 单价档：3×2e7+5×3e7 → 210 毫分")
}

// TestProxyBillingTierFast service_tier=fast：独立档位（Anthropic Fast Mode）→
// 整单 × fast_multiplier（130×2.0 = 260）。
func TestProxyBillingTierFast(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, nil, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","service_tier":"fast","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "fast", store.logs[0].BillingTier)
	require.Equal(t, int64(260), store.logs[0].Cost, "fast ×2.0：130×2 = 260 毫分")
}

// TestProxyBillingTierPolicyStrip strip 策略：转发体删除 service_tier 字段（流式
// 原始 body 直发，可观测）；剥离路径计费照常（tier 已提取 → priority 单价）。
func TestProxyBillingTierPolicyStrip(t *testing.T) {
	gotTier := make(chan bool, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(400)
			return
		}
		_, hasTier := body["service_tier"]
		gotTier <- hasTier
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":5,"total_tokens":8}}`+"\n\n")
		fl.Flush()
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}},
		func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyStrip }, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","service_tier":"priority","stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())
	require.False(t, <-gotTier, "strip 策略：上游不得收到 service_tier 字段")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "priority", store.logs[0].BillingTier, "剥离路径计费照常（tier 已提取）")
	require.Equal(t, int64(210), store.logs[0].Cost, "剥离路径按 priority 单价计费")
	require.NotNil(t, store.logs[0].TTFTMS, "流式首 chunk 到达 → TTFT 采集")
	require.GreaterOrEqual(t, *store.logs[0].TTFTMS, int64(0), "TTFT 毫秒非负")
}

// TestProxyBillingTierPolicyReject reject 策略：直接 400，不转发上游；无明细
// （源头修复：本地预用量拒绝不产生 usage_logs/pending）。
func TestProxyBillingTierPolicyReject(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(500)
	}))
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}},
		func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyReject }, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","service_tier":"priority","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
	require.Zero(t, hits.Load(), "reject 不得转发上游")
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "reject 路径并发槽必须释放（acquire defer）")
	require.Zero(t, p.rec.Pending(), "预用量拒绝不产生明细 pending")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Empty(t, store.logs, "预用量拒绝不产生 usage_logs 明细")
}

// TestProxyBillingTierFastPolicyStrip fast 档 strip 策略（回归：此前 caller
// 门控不含 TierFast → fast 恒透传，策略零效果）：转发体删 service_tier；剥离
// 路径计费照常（tier 已提取 → fast 档 ×2.0 → 260）。
func TestProxyBillingTierFastPolicyStrip(t *testing.T) {
	gotTier := make(chan bool, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(400)
			return
		}
		_, hasTier := body["service_tier"]
		gotTier <- hasTier
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":5,"total_tokens":8}}`+"\n\n")
		fl.Flush()
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}},
		func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyStrip }, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","service_tier":"fast","stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())
	require.False(t, <-gotTier, "fast strip 策略：上游不得收到 service_tier 字段")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "fast", store.logs[0].BillingTier, "剥离路径计费照常（tier 已提取）")
	require.Equal(t, int64(260), store.logs[0].Cost, "剥离路径按 fast 档计费：130×2.0 = 260")
}

// TestProxyBillingTierFastPolicyReject fast 档 reject 策略：直接 400，不转发
// 上游；无明细（源头修复）。
func TestProxyBillingTierFastPolicyReject(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(500)
	}))
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}},
		func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyReject }, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","service_tier":"fast","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
	require.Zero(t, hits.Load(), "fast reject 不得转发上游")
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "reject 路径并发槽必须释放（acquire defer）")
	require.Zero(t, p.rec.Pending(), "预用量拒绝不产生明细 pending")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Empty(t, store.logs, "预用量拒绝不产生 usage_logs 明细")
}

// TestProxyBillingTierFastPolicyPassthrough fast 档 passthrough（默认）：原样
// 转发（service_tier 保留在转发体）；计费照常 fast 档。
func TestProxyBillingTierFastPolicyPassthrough(t *testing.T) {
	gotTier := make(chan bool, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(400)
			return
		}
		_, hasTier := body["service_tier"]
		gotTier <- hasTier
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":5,"total_tokens":8}}`+"\n\n")
		fl.Flush()
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}},
		func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyPassthrough }, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","service_tier":"fast","stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())
	require.True(t, <-gotTier, "passthrough 策略：service_tier 原样保留在转发体")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "fast", store.logs[0].BillingTier)
	require.Equal(t, int64(260), store.logs[0].Cost, "passthrough 按 fast 档计费：130×2.0 = 260")
}

// ultrafastChatUpstream 假上游：记录收到的 service_tier 原值（nil = 字段缺失）
// 并返回非流式 usage 3/5——ultrafast 透传/剥离用例共用。
func ultrafastChatUpstream(t *testing.T) (*httptest.Server, <-chan any) {
	t.Helper()
	got := make(chan any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		got <- body["service_tier"]
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "c1", "object": "chat.completion", "model": body["model"],
			"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 5, "total_tokens": 8},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

// TestProxyBillingTierUltrafast service_tier=ultrafast（passthrough 默认）：
// 独立档计费（3×6e7 + 5×1.2e8 = 780 毫分 ≠ auto 130 / priority 210 / fast 260）；
// BillingTier 落 ultrafast；上游收到原字段。
func TestProxyBillingTierUltrafast(t *testing.T) {
	up, gotTier := ultrafastChatUpstream(t)
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{
		entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
		variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
	}, nil, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","service_tier":"ultrafast","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())
	require.Equal(t, "ultrafast", <-gotTier, "passthrough（默认）：上游收到原字段")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "ultrafast", store.logs[0].BillingTier, "service_tier=ultrafast → BillingTier=ultrafast 落库")
	require.Equal(t, int64(780), store.logs[0].Cost, "ultrafast 单价档：3×6e7+5×1.2e8 → 780 毫分")
}

// TestProxyBillingTierUltrafastFallback 模型无 ultrafast 变体（litellm 缺
// *_ultrafast 键的同义形态）：仍识别为 ultrafast 档、回落基础价 130——证明
// tier 未被误 alias 成 priority/fast。
func TestProxyBillingTierUltrafastFallback(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{
		entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
		variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}, // priority+fast 在、ultrafast 缺
	}, nil, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","service_tier":"ultrafast","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "ultrafast", store.logs[0].BillingTier, "无变体也仍落 ultrafast 档")
	require.Equal(t, int64(130), store.logs[0].Cost, "无 ultrafast 变体 → 回落基础价 130（非 priority 210 / fast 260）")
}

// TestProxyBillingTierUltrafastPolicyStrip ultrafast 档 strip 策略：转发体删
// service_tier；剥离路径计费照常（tier 已提取 → ultrafast 单价 780）。
func TestProxyBillingTierUltrafastPolicyStrip(t *testing.T) {
	up, gotTier := ultrafastChatUpstream(t)
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{
		entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
		variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
	}, func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyStrip }, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","service_tier":"ultrafast","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())
	require.Nil(t, <-gotTier, "strip 策略：上游不得收到 service_tier 字段")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "ultrafast", store.logs[0].BillingTier, "剥离路径计费照常（tier 已提取）")
	require.Equal(t, int64(780), store.logs[0].Cost, "剥离路径按 ultrafast 单价计费")
}

// TestProxyBillingTierUltrafastPolicyReject ultrafast 档 reject 策略：直接 400，
// 不转发上游、不占槽、无 usage_logs 明细；err_logs.billing_tier 落 ultrafast。
func TestProxyBillingTierUltrafastPolicyReject(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(500)
	}))
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{
		entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
		variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
	}, func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyReject }, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","service_tier":"ultrafast","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
	require.Zero(t, hits.Load(), "reject 不得转发上游")
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "reject 路径并发槽必须释放（acquire defer）")
	require.Zero(t, p.rec.Pending(), "预用量拒绝不产生明细 pending")

	require.NoError(t, p.rec.Close(context.Background()))
	require.NoError(t, p.errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1, "拒绝行走 err_logs（usage_logs 无明细）")
	require.Equal(t, domain.ErrBilling, store.logs[0].ErrorType)
	require.Equal(t, http.StatusBadRequest, store.logs[0].StatusCode)
	require.Equal(t, "ultrafast", store.logs[0].BillingTier, "拒绝记录带 tier（rm 已注入 ctx）")
}

// TestProxyBillingNoPriceDefenseAtFinish 运行时防御：预检通过后快照被删（竞态）→
// applyBilling Warn + BillingTier="no_price" + cost 0（不按 0 计价也不炸）。
func TestProxyBillingNoPriceDefenseAtFinish(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	// failFrom=2：预检（第 1 次）成功，finish applyBilling（第 2 次）失败。
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{
		entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}, failFrom: 2,
	}, nil, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String(), "预检通过 → 正常转发")

	// 分表路由（放行路径语义）：防御行 ErrorType=none（客户端拿到 200）→ 入
	// usage_logs（cost=0 不限——err_logs 仅失败行）；errlog 不投递。
	require.NoError(t, p.rec.Close(context.Background()))
	require.NoError(t, p.errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "no_price", store.logs[0].BillingTier, "竞态防御：no_price 审计")
	require.Zero(t, store.logs[0].Cost, "缺价防御 cost 0")
	require.Equal(t, domain.ErrNone, store.logs[0].ErrorType, "放行路径（none）入 usage_logs")
	require.Nil(t, store.logs[0].PriceInputMillis, "no_price 防御：输入单价快照保持 nil（NULL 落库）")
	require.Nil(t, store.logs[0].PriceOutputMillis, "no_price 防御：输出单价快照保持 nil")
	require.Nil(t, store.logs[0].PriceCacheReadMillis, "no_price 防御：缓存读单价快照保持 nil")
	require.Nil(t, store.logs[0].PriceCacheCreationMillis, "no_price 防御：缓存写单价快照保持 nil")
}

// TestProxyBillingPriceSnapshotCache 缓存价快照：请求有缓存读/写分量且模型有
// 缓存价 → price_cache_*_millis 落快照（基础 input/output 快照照常）；无缓存
// 分量的请求 → 缓存价保持 nil（见 TestProxyBillingAppliesCost）。
func TestProxyBillingPriceSnapshotCache(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":4,"cache_write_tokens":2}}}`+"\n\n")
		fl.Flush()
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer up.Close()
	i64 := func(v int64) *int64 { return &v }
	pr := proxyPricing()
	pr.CacheReadPerM = i64(5e6)  // $50 / 1M
	pr.CacheWritePerM = i64(1e7) // $100 / 1M
	store := &captureLogStore{}
	p := newTestProxyBillingLogs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": pr}}, nil, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, int64(4), store.logs[0].CacheReadTokens, "缓存读 token 采集")
	require.Equal(t, int64(2), store.logs[0].CacheCreationTokens, "缓存写 token 采集")
	require.Equal(t, int64(5e6), *store.logs[0].PriceCacheReadMillis, "缓存读单价快照")
	require.Equal(t, int64(1e7), *store.logs[0].PriceCacheCreationMillis, "缓存写单价快照")
	require.Equal(t, int64(1e7), *store.logs[0].PriceInputMillis, "基础输入单价快照照常")
	require.Equal(t, int64(2e7), *store.logs[0].PriceOutputMillis, "基础输出单价快照照常")
	require.NotNil(t, store.logs[0].TTFTMS, "流式 → TTFT 采集")
}

// TestProxyBillingStreamAbortCostsTokens recordStreamAbort 修复：
// 上游停滞前已收到的 usage 帧必须参与计费（此前传 nil → tokens 全 0 → 消费不扣费）。
func TestProxyBillingStreamAbortCostsTokens(t *testing.T) {
	testHealthSink.reset()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12}}`+"\n\n")
		fl.Flush()
		<-r.Context().Done() // 首帧后停滞 → UpstreamStreamTimeout 触发中止
	}))
	defer up.Close()
	store := &captureLogStore{}
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: up.URL,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"},
	}
	p := newTestProxyTplTimeoutLogs(t, tpl, 1, true, 100*time.Millisecond, store, &BillingHooks{
		Resolver: &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}},
		Balances: billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil),
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	p.sched.FlushRules() // MarkResult 异步投递：断言前排空
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Empty(t, testHealthSink.throttlesFor(1),
		"已发业务帧的 timeout 不冷却账号（§5 冷却条件：仅零业务帧才投递 KindTimeout）")
	require.Zero(t, ri.Concurrency)
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, domain.ErrTimeout, store.logs[0].ErrorType,
		"序 0b：网关 UpstreamStreamTimeout（sentinel）⇒ timeout（旧实现记 network/abort）")
	require.Equal(t, int64(5), store.logs[0].InputTokens, "中止前已累积的 usage 帧不丢")
	require.Equal(t, int64(7), store.logs[0].OutputTokens)
	require.Equal(t, int64(190), store.logs[0].Cost, "5×1e7+7×2e7 → 190 毫分（计费不丢）")
}

// TestProxyBillingStreamAbortGroupMultiplier recordStreamAbort 传
// groupID → 中止路径组倍率生效（此前硬编码 0 → 组查找恒 miss → 按 ×1 计费，
// 上浮倍率少收/折扣倍率多收）。组倍率 15000（ck-1 → groupID 10）：
// 190×15000/10000 = 285 毫分，与正常路径一致。
func TestProxyBillingStreamAbortGroupMultiplier(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12}}`+"\n\n")
		fl.Flush()
		<-r.Context().Done() // 首帧后停滞 → UpstreamStreamTimeout 触发中止
	}))
	defer up.Close()
	store := &captureLogStore{}
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: up.URL,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"},
	}
	p := newTestProxyTplTimeoutLogs(t, tpl, 1, true, 100*time.Millisecond, store, &BillingHooks{
		Resolver: &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}},
		Balances: func() *billing.Balances {
			bal := billing.NewBalances(fakeBalanceLoader{
				m: map[int64]int64{}, gm: map[int64]int{10: 15000}, // 组倍率 ×1.5（用户未设置）
			}, nil)
			require.NoError(t, bal.Reload(context.Background()), "倍率快照加载（组倍率进快照）")
			return bal
		}(),
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	p.sched.FlushRules()
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, domain.ErrTimeout, store.logs[0].ErrorType,
		"序 0b：网关 UpstreamStreamTimeout（sentinel）⇒ timeout（旧实现记 network/abort）")
	require.Equal(t, int64(285), store.logs[0].Cost, "中止路径组倍率生效：190×15000/10000 = 285 毫分")
}

// TestProxyBillingDisabledPassthrough 计费全关（bill nil）：service_tier 恒透传
// （不 402、不 reject、不剥离），BillingTier 不落日志（空 = 未计费路径）。
// 分表路由（放行路径语义）：成功行（none）入 usage_logs——cost=0 不限。
func TestProxyBillingDisabledPassthrough(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyTimeoutLogs(t, up.URL, 1, store) // bill nil

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","service_tier":"priority","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String(), "计费全关：无价格表也不 402")

	require.NoError(t, p.rec.Close(context.Background()))
	require.NoError(t, p.errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "", store.logs[0].BillingTier, "计费全关：BillingTier 空")
	require.Zero(t, store.logs[0].Cost)
}

// TestExtractTier extractTier 首帧档位：auto 兜底
// （缺失/空/未知值/null）、类型错误（非 string/null → error）、priority/flex/
// fast/ultrafast 四档归一化（大小写不敏感、去空格）。
func TestExtractTier(t *testing.T) {
	cases := []struct {
		name string
		body string
		want billing.Tier
		werr bool
	}{
		{"缺失 → auto", `{"model":"gpt-4o"}`, billing.TierAuto, false},
		{"空字符串 → auto", `{"service_tier":""}`, billing.TierAuto, false},
		{"显式 auto → auto", `{"service_tier":"auto"}`, billing.TierAuto, false},
		{"未知值 → auto", `{"service_tier":"turbo"}`, billing.TierAuto, false},
		{"null → auto", `{"service_tier":null}`, billing.TierAuto, false},
		{"fast", `{"service_tier":"fast"}`, billing.TierFast, false},
		{"priority", `{"service_tier":"priority"}`, billing.TierPriority, false},
		{"flex", `{"service_tier":"flex"}`, billing.TierFlex, false},
		{"ultrafast", `{"service_tier":"ultrafast"}`, billing.TierUltrafast, false},
		{"大小写不敏感", `{"service_tier":"FAST"}`, billing.TierFast, false},
		{"去空格", `{"service_tier":" flex "}`, billing.TierFlex, false},
		{"ultrafast 大小写+空格", `{"service_tier":" ULTRAFAST "}`, billing.TierUltrafast, false},
		{"数字 → 类型错误", `{"service_tier":123}`, billing.TierAuto, true},
		{"布尔 → 类型错误", `{"service_tier":true}`, billing.TierAuto, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var vals [6][]byte
			dup, _ := scanRequestFields([]byte(c.body), domain.FormatOpenAIResponsesWS, &vals)
			require.Empty(t, dup)
			got, err := extractTier(vals[2])
			if c.werr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}
}

// ---------------------------------------------------------------------------
// 余额预检 402 + 单写点路由（Billed 出生标记，spec §一）
// ---------------------------------------------------------------------------

// fakeBalanceLoader 钱包（余额 + 未过期授信）+ 倍率快照测试 loader（am/gm 缺省 =
// 空倍率表）。`m` 是既有余额字段；`credit` 是可选的未过期授信分量（缺省 = 无授信）。
type fakeBalanceLoader struct {
	m      map[int64]int64               // 余额（users.balance）
	credit map[int64]int64               // 未过期授信合计（temp_balances；可选）
	am     map[billing.AssignmentKey]int // 用户-组专属倍率（仅已设置行）
	gm     map[int64]int                 // 组倍率
}

// LoadWallets 一次返回两分量（与生产 SQL 的 LEFT JOIN 语义一致：条目集合由余额表
// 决定，credit 只对存在的用户生效；无授信用户 credit=0）。
func (f fakeBalanceLoader) LoadWallets(ctx context.Context) (map[int64]billing.Wallet, error) {
	out := make(map[int64]billing.Wallet, len(f.m))
	for uid, bal := range f.m {
		out[uid] = billing.Wallet{Balance: bal, Credit: f.credit[uid]}
	}
	return out, nil
}

func (f fakeBalanceLoader) LoadGroupMultipliers(ctx context.Context) (map[int64]int, error) {
	return f.gm, nil
}

func (f fakeBalanceLoader) LoadAssignmentMultipliers(ctx context.Context) (map[billing.AssignmentKey]int, error) {
	return f.am, nil
}

// LoadOrgPolicy / LoadOrgGroupMultipliers 组织政策域（P1）：proxy 的车道测试不涉
// 组织付款与组织倍率，恒返回空 —— 「无组织部署」正是这些用例的前提。
func (f fakeBalanceLoader) LoadOrgPolicy(ctx context.Context) (map[int64][]domain.OrgMembership, error) {
	return nil, nil
}

func (f fakeBalanceLoader) LoadOrgGroupMultipliers(ctx context.Context) ([]domain.OrgGroupGrant, error) {
	return nil, nil
}

// LoadOrgFunds / LoadOrgWallets 资金域（P3）：这些用例不涉及组织付款，恒返回空
// ⇒ 资金域视图 HasOrgFunds()==false / 无成员 ⇒ ResolvePayer 恒 (0,true) 个人（行为与
// P2 的「无组织部署」等价）。
func (f fakeBalanceLoader) LoadOrgFunds(ctx context.Context) ([]domain.OrgFundMember, error) {
	return nil, nil
}

func (f fakeBalanceLoader) LoadOrgWallets(ctx context.Context) (map[int64]int64, error) {
	return nil, nil
}

// newTestProxyBillingT3Logs 构造注入计费钩子（Prices+Balances）的测试代理：
// BillingCapture 开（余额预检生效）。 单写点：billable 行一律经 rec 落库
// （无 flusher 分流），rec 为调用方构造的 Recorder（落库单面可观测）。
func newTestProxyBillingT3Logs(t *testing.T, upstream string, prices *fakePriceLookup, bal *billing.Balances, rec *usage.Recorder) *Proxy {
	t.Helper()
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: upstream,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"},
	}
	p := newTestProxyTplTimeoutRec(t, tpl, 1, true, 30*time.Second, rec, &BillingHooks{
		Resolver: prices, Balances: bal,
	}, nil)
	p.cfg.BillingCapture = true
	return p
}

// TestProxyBillingInsufficientBalance402 余额预检（无槽位问题）：
// 快照 ≤0 或缺失 → 402 + 上游零命中，预检在 Acquire 前不占用并发槽；余额 >0
// 放行。 源头修复：本地预用量拒绝不产生 usage_logs 明细/pending
// （balance 烧穿后的 402 风暴与 429 同路径，明细即无界积压源）；billed
// flusher 零调用（spec 2026-08-14：请求路径零统计——拒绝路径统计计数交由
// 离线聚合 worker 兜底，不再请求路径即时聚合）。
func TestProxyBillingInsufficientBalance402(t *testing.T) {
	cases := []struct {
		name     string
		bal      *billing.Balances
		pass     bool // true = 放行（上游命中）；false = 402 + 上游零命中
		upStatus int  // 放行用例 200（单次命中完成流，failover 不重试）；拒绝用例 500（不可达）
	}{
		{"余额正放行", billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 50000}}, nil), true, http.StatusOK},
		{"余额 0 拒绝", billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 0}}, nil), false, http.StatusInternalServerError},
		{"余额负", billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: -1}}, nil), false, http.StatusInternalServerError},
		{"快照缺失", billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil), false, http.StatusInternalServerError},
		// 快照缺失 + 组倍率显式 ×1（非免费）→ 仍 402（免费放行只对
		// 有效倍率 0 生效；缺失且非免费 = 无余额记录，语义不变）。
		{"快照缺失 + 组倍率 10000", billing.NewBalances(fakeBalanceLoader{gm: map[int64]int{10: 10000}}, nil), false, http.StatusInternalServerError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var hits atomic.Int64
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if c.upStatus != http.StatusOK {
					w.WriteHeader(c.upStatus)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","created":0,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":5,"total_tokens":8}}`))
			}))
			defer up.Close()
			store := &captureLogStore{}
			rec := usage.New(usage.UsageConfig{
				BatchSize: 100, FlushInterval: time.Hour,
				QuotaFlushInterval: time.Hour,
			}, store, nil)
			require.NoError(t, c.bal.Reload(context.Background()), "快照加载（余额正 / 0 / 负 / 空表）")
			p := newTestProxyBillingT3Logs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, c.bal, rec)

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
			req.Header.Set("Authorization", "Bearer ck-1")
			recw := httptest.NewRecorder()
			p.HandleChat(recw, req)

			if c.pass {
				require.Equal(t, http.StatusOK, recw.Code, "正余额放行：不得 402，须转发上游成功响应")
				require.Equal(t, int64(1), hits.Load(), "正余额放行：必须命中上游且单次完成")
				require.NoError(t, rec.Close(context.Background()), "Recorder 手动 flush")
				return
			}
			require.Equal(t, http.StatusPaymentRequired, recw.Code, "body=%s", recw.Body.String())
			require.Contains(t, recw.Body.String(), "insufficient balance", "402 文案说明余额不足")
			require.Zero(t, hits.Load(), "预检拒绝不得转发上游")
			ri, ok := p.sched.Runtime(1)
			require.True(t, ok)
			require.Zero(t, ri.Concurrency, "预检在 Acquire 前：不占用并发槽")
			require.Zero(t, p.rec.Pending(), "预用量拒绝不产生明细 pending")

			require.NoError(t, rec.Close(context.Background()), "Recorder 手动 flush")
		})
	}
}

// TestProxyBillingSingleWritePointRecCapture 单写点路由（spec §一）：capture
// 开 + 有用户归属的 billable 行一律经 rec.Record 入队（每日志恰好一个写者由
// "唯一写点就是 rec 本身"构造性保证），入队前盖出生 Billed 标记（billable 行
// 置 false 待对账，billing worker 游标消费）；cost 按聚合毫分落行。
func TestProxyBillingSingleWritePointRecCapture(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour,
		QuotaFlushInterval: time.Hour,
	}, store, nil)
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 50000}}, nil)
	require.NoError(t, bal.Reload(context.Background()), "快照加载（余额 50000）")
	p := newTestProxyBillingT3Logs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, bal, rec)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	recw := httptest.NewRecorder()
	p.HandleChat(recw, req)
	require.Equal(t, 200, recw.Code, "body=%s", recw.Body.String())
	require.Equal(t, 1, p.rec.Pending(), "billable 行进 rec 单写点（无 flusher 分流）")

	require.NoError(t, rec.Close(context.Background())) // 手动 flush → captureLogStore
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, int64(130), lg.Cost, "3×1e7+5×2e7 → 130 毫分")
	require.Equal(t, int64(1), lg.UserID)
	require.False(t, lg.Billed, "capture on + UserID>0 → Billed=false（出生待对账）")
}

// TestProxyBillingBirthAbsorbedStamp Billed 出生标记盖章表（spec §一：billed =
// NOT BillingCapture OR UserID <= 0——计费关闭/匿名行 = 出生即结算吸收态，
// 游标零消费）：直调 routeLog 盖章面，四象限逐格锁定。
func TestProxyBillingBirthAbsorbedStamp(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	for _, c := range []struct {
		name       string
		captureOn  bool
		userID     int64
		wantBilled bool
	}{
		{"capture on + 有用户 → 待对账", true, 1, false},
		{"capture off → 出生吸收态", false, 1, true},
		{"匿名行（UserID=0）→ 出生吸收态", true, 0, true},
		{"capture off + 匿名 → 出生吸收态", false, 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := &captureLogStore{}
			rec := usage.New(usage.UsageConfig{
				BatchSize: 100, FlushInterval: time.Hour,
				QuotaFlushInterval: time.Hour,
			}, store, nil)
			p := newTestProxyBillingT3Logs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}},
				billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil), rec)
			p.cfg.BillingCapture = c.captureOn

			l := &domain.UsageLog{RequestID: "req-stamp", UserID: c.userID, ErrorType: domain.ErrNone}
			p.routeLog(l) // When：单写点路由 + 出生盖章

			require.Equal(t, 1, p.rec.Pending(), "billable 行进 rec 单写点")
			require.NoError(t, rec.Close(context.Background()))
			store.mu.Lock()
			defer store.mu.Unlock()
			require.Len(t, store.logs, 1)
			require.Equal(t, c.wantBilled, store.logs[0].Billed, "Billed 出生标记（spec §一）")
		})
	}
}

// ---------------------------------------------------------------------------
// 价格倍率（applyMultiplier 纯函数 + 按组倍率应用 + 免费放行）
// ---------------------------------------------------------------------------

// TestApplyMultiplier 倍率纯函数表驱动：×2 上浮 / ×0.5 折扣 round（奇数 cost
// 验证四舍五入）/ 0 免费 / ×10 上限 / m==10000 恒等短路。
func TestApplyMultiplier(t *testing.T) {
	cases := []struct {
		name string
		cost int64
		m    int
		want int64
	}{
		{"×2 上浮", 130, 20000, 260},
		{"×1.5 精确", 130, 15000, 195},
		{"×0.5 折扣 half-up（131×0.5=65.5 → 66）", 131, 5000, 66},
		{"×0.5 折扣 half-up（129×0.5=64.5 → 65）", 129, 5000, 65},
		{"0 免费", 130, 0, 0},
		{"×10 上限", 130, 100000, 1300},
		{"m==10000 恒等", 130, 10000, 130},
		{"0 成本 × 倍率恒 0", 0, 20000, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cost, ok := applyMultiplier(c.cost, c.m)
			require.True(t, ok)
			require.Equal(t, c.want, cost)
		})
	}
}

// TestApplyMultiplierMinimumUnit spec money-unit-scale A1：最小金额单位 = 1e-9 USD
// 后 applyMultiplier 的取值表（函数本身是纯 bp 算术，量纲由 cost 入参决定；
// 这里钉住的是**新单位下的具体数值**）。
//
// 语义不变：round-half-up，m == 10000 恒等短路。`{12,400} → 0` 是「真值
// 0.48 单位不足半个最小单位」的**必然结果，不是 bug**（$4.8e-10 无法入账到
// 1e-9 USD 的账本；spec §9-3 明确不采用 floor-at-one——那会把 $6e-9 的真值
// 按 1 单位收成 6 倍溢价）。
func TestApplyMultiplierMinimumUnit(t *testing.T) {
	cases := []struct {
		name string
		cost int64
		m    int
		want int64
	}{
		{"12 单位 ×0.04 → 0（真值 0.48 单位，不足半个最小单位）", 12, 400, 0},
		{"13 单位 ×0.04 → 1（half-up 进到最小单位）", 13, 400, 1},
		{"600 单位 ×0.04 → 24（$0.0000006 ×0.04 = $2.4e-8，精确）", 600, 400, 24},
		{"600 单位 ×0.01 → 6（$6e-9，精确）", 600, 100, 6},
		{"0 单位 ×0.04 → 0（0 成本恒 0，免费组）", 0, 400, 0},
		{"600 单位 ×1 → 600（m==10000 短路）", 600, 10000, 600},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cost, ok := applyMultiplier(c.cost, c.m)
			require.True(t, ok)
			require.Equal(t, c.want, cost)
		})
	}
}

// TestProxyBillingMinimumUnitE2E spec money-unit-scale A2/A3：端到端钉住「小额
// 不再归零」。
//
// 例子（用户实测）：缓存价 $0.0060/1M tokens、100 个 token、0.04× 的组。
//   - 原始成本 = 100 × $0.0060/1e6 = $6e-7 = **600 单位**（1 单位 = 1e-9 USD）
//   - 倍率后 = $2.4e-8 = **24 单位**
//
// 旧单位（1e-5 USD）下这两个值都是 **0**——这就是「用户看到的小额归零」。
// 0.01× 同例 ⇒ cost 6 / raw 600；0 倍率 ⇒ cost 0（免费不扣费）。
func TestProxyBillingMinimumUnitE2E(t *testing.T) {
	// 价：$0.0060 / 1M tokens。存储单位是 1e-9 USD ⇒ 0.006 × 1e9 = 6e6 单位/1M。
	const priceInputPerM = int64(6_000_000)
	const rawWant = int64(600) // 100 token × 6e6 单位/1M ÷ 1e6 = 600 单位
	cases := []struct {
		name     string
		groupBP  int
		wantCost int64
	}{
		{"0.04× 组 ⇒ cost 24（精确）", 400, 24},
		{"0.01× 组 ⇒ cost 6（精确）", 100, 6},
		{"0 倍率 ⇒ cost 0（免费）", 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			up := &capturedUpstream{usage: map[string]any{
				"prompt_tokens": 100, "completion_tokens": 0, "total_tokens": 100,
			}}
			srv := up.srv(t)
			defer srv.Close()
			store := &captureLogStore{}
			rec := usage.New(usage.UsageConfig{
				BatchSize: 100, FlushInterval: time.Hour,
				QuotaFlushInterval: time.Hour,
			}, store, nil)
			bal := billing.NewBalances(fakeBalanceLoader{
				m:  map[int64]int64{1: 10_000_000_000}, // $10
				gm: map[int64]int{10: c.groupBP},       // ck-1 → groupID 10
			}, nil)
			require.NoError(t, bal.Reload(context.Background()), "快照加载（余额 $10 + 组倍率）")
			entry := &domain.PriceEntry{
				Model: "gpt-4o", Mode: domain.PriceModeToken,
				InputPerM: new(priceInputPerM),
				Source:    domain.PricingSourceManual,
			}
			p := newTestProxyBillingT3Logs(t, srv.URL,
				&fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": entry}},
				bal, rec)

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
				strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
			req.Header.Set("Authorization", "Bearer ck-1")
			recw := httptest.NewRecorder()
			p.HandleChat(recw, req)
			require.Equal(t, 200, recw.Code, "body=%s", recw.Body.String())

			require.NoError(t, rec.Close(context.Background()))
			store.mu.Lock()
			defer store.mu.Unlock()
			require.Len(t, store.logs, 1)
			require.Equal(t, rawWant, store.logs[0].RawCost,
				"原始成本 = 600 单位（$6e-7；旧单位 1e-5 USD 下这里是 0）")
			require.Equal(t, c.wantCost, store.logs[0].Cost, "倍率后成本")
		})
	}
}

// TestProxyBillingMultiplierAssignment 用户-组专属倍率（按组挂载，
// 用户覆盖组）：(1,10) ×2 → cost 翻倍（130×2 = 260），单写点落 rec + Billed
// 出生标记照常。
func TestProxyBillingMultiplierAssignment(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour,
		QuotaFlushInterval: time.Hour,
	}, store, nil)
	bal := billing.NewBalances(fakeBalanceLoader{
		m:  map[int64]int64{1: 50000},
		am: map[billing.AssignmentKey]int{{UserID: 1, GroupID: 10}: 20000},
	}, nil)
	require.NoError(t, bal.Reload(context.Background()), "快照加载（余额 50000 + 用户-组倍率 ×2）")
	p := newTestProxyBillingT3Logs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, bal, rec)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	recw := httptest.NewRecorder()
	p.HandleChat(recw, req)
	require.Equal(t, 200, recw.Code, "body=%s", recw.Body.String())

	require.NoError(t, rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, int64(260), store.logs[0].Cost, "用户-组专属倍率 ×2：130×2 = 260 毫分")
	require.False(t, store.logs[0].Billed, "待对账出生标记不因倍率改变")
}

// newTestProxyBillingKeys 构造注入计费钩子 + 自定义 key→(user,group) 映射
// 的测试代理（多组场景：同用户不同组不同倍率；accs 必须含所有组的账号）。
func newTestProxyBillingKeys(t *testing.T, keys map[string]domain.KeyMeta, accs map[int64][]*domain.Account, bal *billing.Balances, logs usage.LogInserter, qws ...usage.QuotaWriter) *Proxy {
	t.Helper()
	cfg := Config{
		MaxBodySize: 1 << 20, FailoverAttempts: 2,
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
		UsageCapture:          true, BillingCapture: true,
	}
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, testHealthSink, nil)
	require.NoError(t, re.Reload(context.Background()))
	sched := scheduler.New(scheduler.Config{
		SyncInterval: time.Hour,
	}, noopLoader{accs: accs}, re, nil, nil, nil, nil)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)

	var qw usage.QuotaWriter
	if len(qws) > 0 {
		qw = qws[0]
	}
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour,
		QuotaFlushInterval: time.Hour,
		QuotaWriter:        qw,
	}, logs, nil)
	auth := NewAuth(noopKeyLoader{keys: keys}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(context.Background())) // 构造不再自载——测试显式首刷（快照注册表单一入口）
	hc := &http.Client{Transport: http.DefaultTransport}
	clients := aiclient.NewFactory(hc, aiclient.Config{
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
	})
	p := New(cfg, sched, rec, clients, auth, nil, &BillingHooks{
		Resolver: &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}},
		Balances: bal,
	}, nil, Deps{})
	p.cfg.BillingCapture = true
	return p
}

// TestProxyBillingMultiplierPerGroup 同用户不同组不同倍率（修正核心：
// 专属倍率按组挂载——assignment (1,10)=×2 与 (1,11)=×0.5 互不覆盖）。每组
// 独立 proxy+rec（各自单写点落同一 capture store，按 GroupID 区分断言；
// 倍率快照同一份，含两组 assignment）。
func TestProxyBillingMultiplierPerGroup(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	bal := billing.NewBalances(fakeBalanceLoader{
		m: map[int64]int64{1: 50000},
		am: map[billing.AssignmentKey]int{
			{UserID: 1, GroupID: 10}: 20000, // ck-1 → 组 10：×2
			{UserID: 1, GroupID: 11}: 5000,  // ck-2 → 组 11：×0.5
		},
	}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	acc := &domain.Account{ID: 1, TemplateID: 1, Template: &domain.Template{
		ID: 1, Name: "t", BaseURL: up.URL,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"},
	}, UpstreamKey: "sk-upstream", Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4}

	// 组 10：ck-1 → assignment ×2 → 130×2 = 260
	p1 := newTestProxyBillingKeys(t, map[string]domain.KeyMeta{
		"ck-1": activeKey(1, 1, 10),
	}, map[int64][]*domain.Account{10: {acc}}, bal, store)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	r.Header.Set("Authorization", "Bearer ck-1")
	rr := httptest.NewRecorder()
	p1.HandleChat(rr, r)
	require.Equal(t, 200, rr.Code, "body=%s", rr.Body.String())
	require.NoError(t, p1.rec.Close(context.Background()))

	// 组 11：ck-2 → assignment ×0.5 → 130×0.5 = 65（同用户不同组互不覆盖）
	p2 := newTestProxyBillingKeys(t, map[string]domain.KeyMeta{
		"ck-2": activeKey(2, 1, 11),
	}, map[int64][]*domain.Account{11: {acc}}, bal, store)
	r2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	r2.Header.Set("Authorization", "Bearer ck-2")
	rr2 := httptest.NewRecorder()
	p2.HandleChat(rr2, r2)
	require.Equal(t, 200, rr2.Code, "body=%s", rr2.Body.String())
	require.NoError(t, p2.rec.Close(context.Background()))

	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 2)
	byGroup := map[int64]int64{} // groupID → cost
	for _, lg := range store.logs {
		byGroup[lg.GroupID] = lg.Cost
	}
	require.Equal(t, int64(260), byGroup[10], "组 10 专属倍率 ×2：130×2 = 260")
	require.Equal(t, int64(65), byGroup[11], "组 11 专属倍率 ×0.5：130×0.5 = 65（同用户不同组）")
}

// TestProxyBillingMultiplierGroup 组倍率（用户未设置 → 用组倍率）：×1.5 →
// 130×15000/10000 = 195；用户未设置不落入用户覆盖分支。
func TestProxyBillingMultiplierGroup(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour,
		QuotaFlushInterval: time.Hour,
	}, store, nil)
	bal := billing.NewBalances(fakeBalanceLoader{
		m: map[int64]int64{1: 50000}, gm: map[int64]int{10: 15000}, // ck-1 → groupID 10
	}, nil)
	require.NoError(t, bal.Reload(context.Background()), "快照加载（余额 50000 + 组倍率 ×1.5）")
	p := newTestProxyBillingT3Logs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, bal, rec)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	recw := httptest.NewRecorder()
	p.HandleChat(recw, req)
	require.Equal(t, 200, recw.Code, "body=%s", recw.Body.String())

	require.NoError(t, rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, int64(195), store.logs[0].Cost, "组倍率 ×1.5：130×15000/10000 = 195 毫分")
}

// TestProxyBillingFreeUserPasses 免费用户放行：有效倍率 0 → 余额 0
// 不 402——正常转发，cost 0（单写点语义：none 行照进 rec 落 usage_logs
// cost=0 行；Billed=false 待对账，游标侧 cost=0 快速标记消化）。
func TestProxyBillingFreeUserPasses(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour,
		QuotaFlushInterval: time.Hour,
	}, store, nil)
	bal := billing.NewBalances(fakeBalanceLoader{
		m:  map[int64]int64{1: 0},
		am: map[billing.AssignmentKey]int{{UserID: 1, GroupID: 10}: 0}, // 余额 0 + 专属倍率 0（免费）
	}, nil)
	require.NoError(t, bal.Reload(context.Background()), "快照加载（余额 0 + 免费倍率）")
	p := newTestProxyBillingT3Logs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, bal, rec)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	recw := httptest.NewRecorder()
	p.HandleChat(recw, req)
	require.Equal(t, 200, recw.Code, "body=%s", recw.Body.String(), "免费用户余额 0 不 402")
	require.Equal(t, 1, p.rec.Pending(), "免费行照进 rec 单写点（不因免费丢明细）")

	require.NoError(t, rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Zero(t, store.logs[0].Cost, "免费：cost 0")
	require.Equal(t, int64(1), store.logs[0].UserID)
	require.False(t, store.logs[0].Billed, "capture on + 有用户 → 出生待对账（与 cost 无关）")
}

// TestProxyBillingFreeGroupPasses 免费组放行：组倍率 0（用户未设置）
// → 余额 0 放行；与用户免费同判定（EffectiveMultiplier 共用）。单写点语义：
// none（cost=0）行照进 rec 落明细。
func TestProxyBillingFreeGroupPasses(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour,
		QuotaFlushInterval: time.Hour,
	}, store, nil)
	bal := billing.NewBalances(fakeBalanceLoader{
		m: map[int64]int64{1: 0}, gm: map[int64]int{10: 0}, // ck-1 → groupID 10；组免费
	}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	p := newTestProxyBillingT3Logs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, bal, rec)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	recw := httptest.NewRecorder()
	p.HandleChat(recw, req)
	require.Equal(t, 200, recw.Code, "body=%s", recw.Body.String(), "免费组余额 0 不 402")

	require.NoError(t, rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Zero(t, store.logs[0].Cost, "免费组：cost 0")
}

// TestProxyBillingFreeGroupSnapshotMissing 快照缺失（Reload 滞后
// 窗口内用户无余额记录）但组免费（倍率 0）→ 放行不 402（此前只在 BalanceOf
// 命中时查倍率 → 免费组误 402）。缺失且非免费仍 402（见
// TestProxyBillingInsufficientBalance402）。
func TestProxyBillingFreeGroupSnapshotMissing(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour,
		QuotaFlushInterval: time.Hour,
	}, store, nil)
	// 余额快照为空（用户 1 不在快照）+ 组免费（ck-1 → groupID 10）。
	bal := billing.NewBalances(fakeBalanceLoader{
		m: map[int64]int64{}, gm: map[int64]int{10: 0},
	}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	p := newTestProxyBillingT3Logs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, bal, rec)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	recw := httptest.NewRecorder()
	p.HandleChat(recw, req)
	require.Equal(t, 200, recw.Code, "body=%s", recw.Body.String(), "快照缺失窗口内免费组不 402")

	require.NoError(t, rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Zero(t, store.logs[0].Cost, "免费组：cost 0")
}

// TestProxyBillingNewUserImmediatelyUsable 回归：新建用户（store 插入）
// → 全量 Reload → 立即请求 → 200（不得 402）。 前 Set 兜底补入新用户掩盖了
// 该窗口； 后 Set 仅限已存在条目（缺失忽略）——新用户必须经 Reload 进快照
// （创建路径不走 Set）。窗口显式暴露：创建前快照缺失 → 402（不用 sleep 掩盖）。
func TestProxyBillingNewUserImmediatelyUsable(t *testing.T) {
	up := fakeOpenAI(t, "")
	defer up.Close()
	store := &captureLogStore{}
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour,
		QuotaFlushInterval: time.Hour,
	}, store, nil)
	loader := &fakeBalanceLoader{m: map[int64]int64{}} // 用户 1 尚未创建
	bal := billing.NewBalances(loader, nil)
	require.NoError(t, bal.Reload(context.Background()))
	p := newTestProxyBillingT3Logs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, bal, rec)

	req := func() int {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
		r.Header.Set("Authorization", "Bearer ck-1")
		rr := httptest.NewRecorder()
		p.HandleChat(rr, r)
		return rr.Code
	}
	// 窗口显式暴露：新用户未入快照 → 402（不得 sleep 掩盖）
	require.Equal(t, http.StatusPaymentRequired, req(), "创建前快照缺失 → 402 窗口如实暴露")

	// 用户创建 → invalidate → 全量 Reload（创建路径不走 Set）
	loader.m[1] = 50000
	require.NoError(t, bal.Reload(context.Background()))

	require.Equal(t, 200, req(), "新建用户 Reload 后立即请求不得 402")
	require.NoError(t, rec.Close(context.Background()))
}
