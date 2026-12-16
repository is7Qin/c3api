// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identityfence"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/aiclient"
)

// --- codex /v1/alpha/search 端点测试（spec 2026-08-13 v2） ---
// 本地 mock 上游 + 真实调度器/适配层（真实凭据 e2e 在 pg_search_endpoint_test.go）。

// search 请求/响应 fixture（对齐 codex CLI 真实形态：请求体
// {id, model, input, commands, settings, max_output_tokens}；响应体 opaque
// results/encrypted_output——网关零解析断言面）。
const (
	searchReqBody = `{"id":"req_1","model":"gpt-4o","input":[{"type":"web_search_call","request":{"queries":["codex 最新版本"]}}],"commands":[],"settings":{},"max_output_tokens":256}`
	searchRespRaw = `{"id":"req_1","output":"search results text","results":[{"type":"web_search","web_search":{"title":"t","url":"u","content":"c"}}],"encrypted_output":"enc","status":"completed"}`
)

// codexSearchStep 单次 search 上游响应步骤（status 200 → body 原样返回；
// 非 200 → 同 body 原样返回——错误信封透传断言用）。
type codexSearchStep struct {
	status int
	body   string
}

// codexSearchUpstream codex search mock 上游（双路径有意：/v1/alpha/search 为 api_key/responses-special 静态路由，
// /backend-api/codex/alpha/search 为 Codex SDK 官方固定端点 https://chatgpt.com/backend-api/codex/alpha/search；
// test transport 仅 host 重写保留官方 path）：记录路径/鉴权头/请求体/x-codex-turn-metadata；
// 步骤按序弹出（耗尽重复最后一步）。非上述双路径 → 404。
type codexSearchUpstream struct {
	mu     sync.Mutex
	calls  int
	paths  []string
	auths  []string
	turns  []string // x-codex-turn-metadata 头值（静态路径如实透传 / SDK 路径不转发断言）
	bodies [][]byte
	steps  []codexSearchStep
	last   codexSearchStep
}

func newCodexSearchUpstream(t *testing.T, steps ...codexSearchStep) (*httptest.Server, *codexSearchUpstream) {
	t.Helper()
	c := &codexSearchUpstream{last: codexSearchStep{status: 500, body: `{}`}}
	if len(steps) > 0 {
		c.steps = steps
		c.last = steps[len(steps)-1]
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/alpha/search" && r.URL.Path != "/backend-api/codex/alpha/search" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.calls++
		c.paths = append(c.paths, r.URL.Path)
		c.auths = append(c.auths, r.Header.Get("Authorization"))
		c.turns = append(c.turns, r.Header.Get("x-codex-turn-metadata"))
		c.bodies = append(c.bodies, b)
		step := c.last
		if len(c.steps) > 0 {
			step = c.steps[0]
			c.steps = c.steps[1:]
			c.last = step
		}
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(step.status)
		_, _ = w.Write([]byte(step.body))
	}))
	t.Cleanup(srv.Close)
	return srv, c
}

func (c *codexSearchUpstream) callsN() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *codexSearchUpstream) path(i int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paths[i]
}

func (c *codexSearchUpstream) auth(i int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.auths[i]
}

func (c *codexSearchUpstream) turn(i int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.turns[i]
}

func (c *codexSearchUpstream) body(i int) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bodies[i]
}

// searchTestAcct 单账号描述：模板级类型 + 账号级凭据（api_key/responses-
// special → UpstreamKey；codex 类型 → Ext）。同组多账号可混合类型（四类型分
// 派断言用）。
type searchTestAcct struct {
	id       int64
	tplID    int64
	credType credential.Type
	key      string
	ext      *domain.AccountExt
	// mapping 模板映射（identity 不变量测试；nil = 无映射——既有
	// 用例零影响）。
	mapping map[string]domain.ModelMappingEntry
	// formats / models 模板的格式面与模型面。nil = 默认（声明 responses +
	// openai-search 两种格式、`Models: {"gpt-4o"}`）。`TestSearchRouteGate` 要造
	// **只声明 responses**（siwc/BPS 形状）与**全空 blanket** 两种模板，故这两维
	// 必须可覆盖；`models: []string{}`（非 nil 空切片）就是 blanket。
	formats []domain.RequestFormat
	models  []string
}

// search 缺价也要返回 false，由生产的 applyFunctionBilling 兜底，不能让替身遮蔽缺价预检。
type fakeFunctionPriceLookup = fakePriceLookup

// newTestSearchProxy 构造 search 测试代理：每账号独立模板（同组 10——
// 声明 openai-search + openai-responses 两种格式 + gpt-4o；混合类型组 = 多模板多
// 账号）+ 装配适配层（统一失效回调走真实处理链——fakeFailureStore 落库替身 +
// 真实调度器 FailAccount 摘除）。**模板必须声明 openai-search**：HandleSearch 按
// search 自己的桶选号（`forward_search.go` 的 `selectWithPlan(..., openai-search, ...)`），
// 少这一项就一律 404、所有断言变成在测别的路径。Codex 端点固定 SDK 官方
// https://chatgpt.com/backend-api/codex/alpha/search（test transport 仅 host 重写保留官方 path）。
// bill 为计费钩子（nil = 计费全关）。
func newTestSearchProxy(t *testing.T, accts []searchTestAcct, upstream string, bill *BillingHooks, logs *captureLogStore) (*Proxy, *fakeFailureStore) {
	t.Helper()
	accs := make(map[int64][]*domain.Account, 1)
	for _, a := range accts {
		baseURL := upstream
		if a.credType.IsCodex() {
			baseURL = ""
		}
		formats := a.formats
		if formats == nil {
			formats = []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAISearch}
		}
		models := a.models
		if models == nil {
			models = []string{"gpt-4o"}
		}
		tpl := &domain.Template{
			ID: a.tplID, Name: fmt.Sprintf("t%d", a.tplID), BaseURL: baseURL,
			CredentialType:   a.credType,
			SupportedFormats: formats,
			Models:           models,
			ModelMapping:     a.mapping,
		}
		accs[10] = append(accs[10], &domain.Account{
			ID: a.id, TemplateID: tpl.ID, Template: tpl, UpstreamKey: a.key,
			Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4, Ext: a.ext,
		})
	}
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour,
		QuotaFlushInterval: time.Hour,
	}, logs, nil)
	cfg := Config{
		MaxBodySize: 1 << 20, FailoverAttempts: 2,
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
		UsageCapture:          true,
	}
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, nil, nil)
	require.NoError(t, re.Reload(context.Background()))
	// 出口池：调度器快照与 codex 适配层用**同一个**（M3 起 codex 客户端的
	// transport 取自 sel.Egress.HTTP().Transport，两者不同源就等于没接线——
	// 请求会绕过测试替身直接打真实 codex 端点）。
	egPool := testEgressPool(newEgressRewriteTransport(t, upstream))
	sched := scheduler.New(scheduler.Config{SyncInterval: time.Hour, Egress: egPool}, noopLoader{accs: accs}, re, nil, nil, nil, nil)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)

	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{
		"ck-1": activeKey(1, 1, 10),
	}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(context.Background()))
	hc := &http.Client{Transport: http.DefaultTransport}
	clients := aiclient.NewFactory(hc, aiclient.Config{
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
	})
	store := &fakeFailureStore{}
	failure := sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{Store: store, Failer: sched, Log: nil})
	codex := sdkbridge.NewCodex(failure, egPool, nil, sdkbridge.RotationDeps{})
	errlogW := usage.NewErrLogWorker(usage.ErrLogConfig{
		QueueSize: 4096, BatchSize: 100,
		FlushInterval: 20 * time.Millisecond,
	}, logs, nil)
	wctx, wcancel := context.WithCancel(context.Background())
	require.NoError(t, errlogW.Start(wctx))
	t.Cleanup(func() { wcancel(); _ = errlogW.Close(context.Background()) })
	p := New(cfg, sched, rec, clients, auth, nil, bill, errlogW, Deps{Codex: codex})
	return p, store
}

// i64ptr 测试 int64 指针 helper（FunctionPrice.PricePerCall 构造用）。
//
//go:fix inline
func i64ptr(v int64) *int64 { return new(v) }

// postSearch 向网关发 /v1/alpha/search 请求（Bearer ck-1 + 可选
// x-codex-turn-metadata——静态路径的如实透传断言面）。
func postSearch(t *testing.T, srv *httptest.Server, body string, turnMetadata string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/alpha/search", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer ck-1")
	req.Header.Set("Content-Type", "application/json")
	if turnMetadata != "" {
		req.Header.Set("x-codex-turn-metadata", turnMetadata)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

// searchBillingHooks 构造 search 计费钩子（价格快照 + 按单元价快照 + 余额快照
// + 倍率 ×1；flusher nil——captureLogStore 经 rec 捕获 applyBilling 后的行）。
// fn 为按单元价快照（nil = 空表——GetFunctionPrice 兜底路径）。
func searchBillingHooks(fn *fakeFunctionPriceLookup) *BillingHooks {
	if fn == nil {
		fn = &fakeFunctionPriceLookup{entries: map[string]*domain.PriceEntry{}}
	}
	return &BillingHooks{
		Resolver: fn,
		Balances: billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 1_000_000}}, nil),
	}
}

// --- 四类型分派 + 透传 + 计费 ---

// TestSearchStaticPassthroughBilling api_key 静态透传（分派断言 + 透传断言 +
// 计费断言）：Bearer upstream key 直连上游、URL 裸根派生 /v1/alpha/search、
// 请求体/响应体原样（opaque results 不解析）、x-codex-turn-metadata 如实透传
// （客户端头不经翻译不映射，只过全仓唯一一份 relayDeny；该键不在清单）；
// 2xx → format=openai-search + call_count=1 + price_per_call_millis（表行价
// 2500）+ cost=2500（applyBilling search 分支非 0 计费断言）。
func TestSearchStaticPassthroughBilling(t *testing.T) {
	up, upc := newCodexSearchUpstream(t, codexSearchStep{status: 200, body: searchRespRaw})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestSearchProxy(t, []searchTestAcct{{id: 10, tplID: 1, credType: credential.TypeAPIKey, key: "sk-upstream"}},
		up.URL, searchBillingHooks(&fakeFunctionPriceLookup{entries: map[string]*domain.PriceEntry{
			"codex-search": {Model: "codex-search", Mode: domain.PriceModeCall, PricePerCall: new(int64(2500)), Source: domain.PricingSourceManual},
		}}), store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postSearch(t, srv, searchReqBody, "turn-123")
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode, "body=%s", string(b))
	require.Equal(t, searchRespRaw, string(b), "响应原样透传（opaque results/encrypted_output 不解析）")

	// 静态路径 wire 断言：Bearer upstream key + 派生 URL + 请求体原样 + 客户端头如实透传
	require.Equal(t, 1, upc.callsN())
	require.Equal(t, "/v1/alpha/search", upc.path(0), "URL 裸根派生 base/v1/alpha/search")
	require.Equal(t, "Bearer sk-upstream", upc.auth(0), "api_key 静态透传——Bearer upstream key 直连")
	require.Equal(t, "turn-123", upc.turn(0), "x-codex-turn-metadata 如实透传（静态路径——不在 relayDeny）")
	require.Equal(t, searchReqBody, string(upc.body(0)), "请求体原样送达上游")

	// 2xx 计费落账断言（applyBilling search 分支——非 0 计费）
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, domain.FormatOpenAISearch, lg.Format, "format=openai-search")
	require.Equal(t, int64(1), lg.CallCount, "call_count=1（按次计费）")
	require.NotNil(t, lg.PricePerCallMillis, "price_per_call_millis 必须落账")
	require.Equal(t, int64(2500), *lg.PricePerCallMillis, "表行价快照（GetFunctionPrice 命中）")
	require.Equal(t, int64(2500), lg.Cost, "cost = 按次价 × call_count（非 0 计费断言）")
	require.Equal(t, domain.ErrNone, lg.ErrorType)
	require.Zero(t, lg.TotalTokens, "search 无 token 分量")
	require.Equal(t, "gpt-4o", lg.Model)
	ri, ok := p.sched.Runtime(10)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "成功路径必须释放并发槽")
}

func TestSearchFunctionPriceOverflowBeforeDispatch(t *testing.T) {
	up, calls := newCodexSearchUpstream(t, codexSearchStep{status: 200, body: searchRespRaw})
	store := &captureLogStore{}
	prices := &fakeFunctionPriceLookup{
		entries: map[string]*domain.PriceEntry{domain.CodexSearchModel: {
			Model: domain.CodexSearchModel, Mode: domain.PriceModeCall, PricePerCall: new(int64(5_000_000_000_000_000_000)),
		}},
		variants: map[string][]*domain.PriceVariant{domain.CodexSearchModel: {
			{ServiceTier: new("auto"), SetPricePerCall: new(int64(1))},
			{CtxMax: new(int64(1)), MultBP: new(20000)}, // search 的档位为空、prompt 确定为 0。
		}},
	}
	p, _ := newTestSearchProxy(t, []searchTestAcct{{id: 10, tplID: 1, credType: credential.TypeAPIKey, key: "fixture"}},
		up.URL, searchBillingHooks(prices), store)
	attempts := &captureAttemptSink{}
	p.SetAttemptLogs(attempts)
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postSearch(t, srv, searchReqBody, "")
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusPaymentRequired, resp.StatusCode, "upstream calls=%d", calls.callsN())
	require.Zero(t, calls.callsN())
	require.Zero(t, p.rec.Pending())
	require.NoError(t, p.rec.Close(t.Context()))
	waitStoreLogs(t, store, 1)
	require.Contains(t, string(body), errNoPrice.msg)
	require.NotContains(t, string(body), "overflow")
	require.Equal(t, []int64{10}, prices.groupIDs)
	ri, ok := p.sched.Runtime(10)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency)
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	l := store.logs[0]
	require.Equal(t, domain.FormatOpenAISearch, l.Format)
	require.Equal(t, domain.ErrBilling, l.ErrorType)
	require.Empty(t, attempts.snapshot())
	require.Nil(t, l.AttemptOrdinal)
	require.Equal(t, new(errPriceOverflow.msg), l.ErrorMessage)
	require.Zero(t, l.CallCount)
	require.Zero(t, l.Cost)
}

// TestSearchFunctionPriceDefaultFallback 仅缺价按次默认价兜底；显式 0 有效，均不做个人余额预检。
func TestSearchFunctionPriceDefaultFallback(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry *domain.PriceEntry
		want  int64
	}{
		{"missing row", nil, domain.DefaultCodexSearchPricePerCall},
		{"nil component", &domain.PriceEntry{Mode: domain.PriceModeCall}, domain.DefaultCodexSearchPricePerCall},
		{"explicit zero", &domain.PriceEntry{Mode: domain.PriceModeCall, PricePerCall: new(int64(0))}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, calls := newCodexSearchUpstream(t, codexSearchStep{status: 200, body: searchRespRaw})
			store := &captureLogStore{}
			prices := &fakeFunctionPriceLookup{entries: map[string]*domain.PriceEntry{}}
			if tc.entry != nil {
				prices.entries[domain.CodexSearchModel] = tc.entry
			}
			hooks := searchBillingHooks(prices)
			hooks.Balances = gpUnitBalances(t, nil) // 用户无余额，search 仍按次计费。
			p, _ := newTestSearchProxy(t, []searchTestAcct{{id: 10, tplID: 1, credType: credential.TypeAPIKey, key: "sk-upstream"}},
				up.URL, hooks, store)
			srv := httptest.NewServer(AIRouter(p))
			defer srv.Close()
			resp := postSearch(t, srv, searchReqBody, "")
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, 1, calls.callsN())
			require.NoError(t, p.rec.Close(t.Context()))
			store.mu.Lock()
			defer store.mu.Unlock()
			require.Len(t, store.logs, 1)
			require.Equal(t, new(tc.want), store.logs[0].PricePerCallMillis)
			require.Equal(t, tc.want, store.logs[0].Cost)
		})
	}
}

// TestProxyQuotaDeductedBySearchDefaultPrice 跨路径回归：search 端点
// quota 按最终 Cost（默认按次价 1000 毫分）经 finish 后扣——search 无 token
// 分量（TotalTokens=0），若扣减源回退 token 口径 consumed 恒 0，断言立即失败。
func TestProxyQuotaDeductedBySearchDefaultPrice(t *testing.T) {
	// Given：空价表 → 默认按次兜底行；带额度 key
	up, _ := newCodexSearchUpstream(t, codexSearchStep{status: 200, body: searchRespRaw})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestSearchProxy(t, []searchTestAcct{{id: 10, tplID: 1, credType: credential.TypeAPIKey, key: "sk-upstream"}},
		up.URL, searchBillingHooks(nil), store)
	probe := enableKeyQuota(t, p, 100000)

	// When
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postSearch(t, srv, searchReqBody, "")
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// Then
	require.Equal(t, int64(10_000_000), probe.consumed(), "search 按默认按次价 Cost 扣额度（1e7 单位）")
	require.NoError(t, p.rec.Close(context.Background()))
}

// TestSearchCodexPathPassthrough codex-oauth/codex-pat → SDK Search 分派断言：
// Auth 注入（oauth 初始 at / PAT）+ 打 /v1/alpha/search 非 /responses + 请求
// 体/响应体原样 + x-codex-turn-metadata 不转发 + 计费落账。
func TestSearchCodexPathPassthrough(t *testing.T) {
	for _, tc := range []struct {
		name    string
		credTyp credential.Type
		ext     func(int64) *domain.AccountExt
		auth    string
	}{
		{"pat", credential.TypeCodexPAT, func(id int64) *domain.AccountExt { return codexPATExt(id, "pat-10") }, "Bearer pat-10"},
		{"oauth", credential.TypeCodexOAuth, func(id int64) *domain.AccountExt { return codexOAuthExt(id, "at-10", "rt-10") }, "Bearer at-10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, upc := newCodexSearchUpstream(t, codexSearchStep{status: 200, body: searchRespRaw})
			defer up.Close()
			store := &captureLogStore{}
			p, _ := newTestSearchProxy(t, []searchTestAcct{{id: 10, tplID: 1, credType: tc.credTyp, ext: tc.ext(10)}},
				up.URL, searchBillingHooks(nil), store)

			srv := httptest.NewServer(AIRouter(p))
			defer srv.Close()
			resp := postSearch(t, srv, searchReqBody, "turn-123")
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			require.Equal(t, http.StatusOK, resp.StatusCode, "body=%s", string(b))
			require.Equal(t, searchRespRaw, string(b), "响应原样透传（SDK Search 零解析）")

			// SDK 路径 wire 断言：Auth 注入 + 固定 SDK 官方端点 https://chatgpt.com/backend-api/codex/alpha/search（test transport 仅 host 重写保留官方 path）+ 请求体原样 + 头不转发
			require.Equal(t, 1, upc.callsN())
			require.Equal(t, "/backend-api/codex/alpha/search", upc.path(0), "固定 SDK 官方端点 https://chatgpt.com/backend-api/codex/alpha/search（test transport 仅 host 重写保留官方 path）")
			require.Equal(t, tc.auth, upc.auth(0), "codex 类型凭据经适配层 Auth 注入")
			require.Equal(t, "", upc.turn(0), "x-codex-turn-metadata 不转发（SDK 路径）")
			require.Equal(t, searchReqBody, string(upc.body(0)), "请求体原样（零改写——含不做 ModelMapping）")

			require.NoError(t, p.rec.Close(context.Background()))
			store.mu.Lock()
			defer store.mu.Unlock()
			require.Len(t, store.logs, 1)
			require.Equal(t, domain.FormatOpenAISearch, store.logs[0].Format)
			require.Equal(t, int64(1), store.logs[0].CallCount)
			require.Equal(t, int64(10_000_000), store.logs[0].Cost, "默认兜底按次价（SDK 路径同样落账）")
		})
	}
}

// TestSearchResponsesSpecialStatic responses-special 类型 → 静态透传（与 api_key
// 同通道——UsesStaticKey() 直读 UpstreamKey）。
func TestSearchResponsesSpecialStatic(t *testing.T) {
	up, upc := newCodexSearchUpstream(t, codexSearchStep{status: 200, body: searchRespRaw})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestSearchProxy(t, []searchTestAcct{{id: 10, tplID: 1, credType: credential.TypeResponsesSpecial, key: "sk-special"}},
		up.URL, nil, store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postSearch(t, srv, searchReqBody, "")
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode, "body=%s", string(b))
	require.Equal(t, 1, upc.callsN())
	require.Equal(t, "/v1/alpha/search", upc.path(0))
	require.Equal(t, "Bearer sk-special", upc.auth(0), "responses-special 静态透传——Bearer upstream key")
}

// --- 4xx 透传不计费 / fatal 失效 / failover 跨类型分派 ---

// TestSearch4xxPassthroughNoBilling 4xx 确定性拒绝：透传上游状态码与原始 body、
// 不转移、不计费（cost=0——Err4xx 走 err_logs 面）；账号不冷却、并发槽释放。
func TestSearch4xxPassthroughNoBilling(t *testing.T) {
	up, upc := newCodexSearchUpstream(t, codexSearchStep{status: 403, body: `{"detail":"Forbidden"}`})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestSearchProxy(t, []searchTestAcct{{id: 10, tplID: 1, credType: credential.TypeAPIKey, key: "sk-upstream"}},
		up.URL, searchBillingHooks(nil), store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postSearch(t, srv, searchReqBody, "")
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode, "无 transmit 规则 4xx → 归一 502（泄漏修复）")
	require.Contains(t, string(b), `"upstream rejected request"`, "归一固定文案")
	require.NotContains(t, string(b), "Forbidden", "上游原始 body 不得透传")
	require.Equal(t, 1, upc.callsN(), "4xx 确定性拒绝不转移")
	ri, ok := p.sched.Runtime(10)
	require.True(t, ok)
	require.Equal(t, domain.StatusActive, ri.Status, "4xx 不 MarkResult（不冷却）")
	require.Zero(t, ri.Concurrency, "4xx 透传也必须释放并发槽")
	waitStoreLogs(t, store, 1)
	store.mu.Lock()
	defer store.mu.Unlock()
	lg := store.logs[0]
	require.Equal(t, domain.Err4xx, lg.ErrorType, "4xx 失败行走 err_logs 分表")
	require.Equal(t, http.StatusForbidden, lg.StatusCode)
	require.Zero(t, lg.CallCount, "4xx 不计费（call_count 0）")
	require.Zero(t, lg.Cost, "4xx 不计费（cost=0）")
}

// TestSearchCodexEnvelope4xxPassthrough SDK 路径 4xx 信封（translateError）：
// 同样透传不转移不计费（与静态路径同语义——错误信封分路径表述）。
func TestSearchCodexEnvelope4xxPassthrough(t *testing.T) {
	up, _ := newCodexSearchUpstream(t, codexSearchStep{status: 429, body: `{"error":{"message":"rate limited"}}`})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestSearchProxy(t, []searchTestAcct{{id: 10, tplID: 1, credType: credential.TypeCodexPAT, ext: codexPATExt(10, "pat-10")}},
		up.URL, searchBillingHooks(nil), store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postSearch(t, srv, searchReqBody, "")
	defer resp.Body.Close()
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, "信封 429 透传")
	waitStoreLogs(t, store, 1)
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Equal(t, domain.Err429, store.logs[0].ErrorType, "429 失败行走 err_logs")
	require.Zero(t, store.logs[0].Cost, "非 2xx 不计费")
}

// TestSearchFatalMarksFailed fatal（401 判死 token_invalidated）→ 统一回调上
// 报（账号失效标记 + 快照摘除）+ 不重试同账号：耗尽 502 + ErrNetwork；上游恰
// 一次接触；失效上报恰一次（account 10）。
func TestSearchFatalMarksFailed(t *testing.T) {
	up, upc := newCodexSearchUpstream(t, codexSearchStep{status: 401, body: `{"error":{"code":"token_invalidated"}}`})
	defer up.Close()
	store := &captureLogStore{}
	p, recorder := newTestSearchProxy(t, []searchTestAcct{{id: 10, tplID: 1, credType: credential.TypeCodexOAuth, ext: codexOAuthExt(10, "at-10", "rt-10")}},
		up.URL, nil, store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postSearch(t, srv, searchReqBody, "")
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode, "fatal 耗尽 → 502")
	require.Contains(t, string(b), "Upstream request failed")
	require.Equal(t, 1, upc.callsN(), "判死不重试——上游恰一次接触")
	require.Equal(t, 1, recorderCalls(recorder), "统一回调恰一次")
	_, acc, _ := recorder.snapshot()
	require.Equal(t, int64(10), acc)
	ri, ok := p.sched.Runtime(10)
	require.True(t, ok)
	require.Equal(t, domain.StatusDisabled, ri.Status, "fatal → 账号失效摘除")
	waitStoreLogs(t, store, 1)
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Equal(t, domain.ErrNetwork, store.logs[0].ErrorType, "fatal 收尾记 code 0 ErrNetwork")
	require.Zero(t, store.logs[0].Cost, "fatal 不计费")
}

// TestSearchFailoverCrossTypeDispatch failover 跨类型分派（教训回归）：
// 组内 codex-pat 账号 429（可重试类）故障 → 换 api_key 账号 → **按新类型重新
// 分派**（第二轮走静态透传路径——Bearer upstream key，而非复用旧 SDK 调用器把
// 健康 api_key 账号路由到 Ext 空凭据路径）。
func TestSearchFailoverCrossTypeDispatch(t *testing.T) {
	up, upc := newCodexSearchUpstream(t,
		codexSearchStep{status: 429, body: `{"error":{"message":"slow down"}}`},
		codexSearchStep{status: 200, body: searchRespRaw})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestSearchProxy(t, []searchTestAcct{
		{id: 10, tplID: 1, credType: credential.TypeCodexPAT, ext: codexPATExt(10, "pat-10")},
		{id: 20, tplID: 2, credType: credential.TypeAPIKey, key: "sk-upstream"},
	}, up.URL, nil, store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postSearch(t, srv, searchReqBody, "")
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode, "body=%s", string(b))
	require.Equal(t, searchRespRaw, string(b))
	require.Equal(t, 2, upc.callsN(), "429 → 转移其它账号（恰两次上游接触）")

	// 跨类型重新分派断言（教训回归）：两轮尝试分别走两种凭据路径——SDK
	// Search（Bearer pat-10）与静态透传（Bearer sk-upstream），且**第二轮按当轮
	// sel.CredentialType 重新分派**（复用旧调用器会把健康账号路由到 Ext 空凭据
	// 路径——此处第二轮用新类型凭据成功，恰证明按新类型走了新路径）。轮次顺序
	// 由调度器加权序列游标决定（组内两账号同权），断言集合而非顺序。
	require.ElementsMatch(t, []string{"/backend-api/codex/alpha/search", "/v1/alpha/search"}, []string{upc.path(0), upc.path(1)}, "双路径有意：/v1/alpha/search 为 api_key 静态路由，/backend-api/codex/alpha/search 为 Codex SDK 官方路由；跨类型分派各走各路")
	auths := []string{upc.auth(0), upc.auth(1)}
	require.ElementsMatch(t, []string{"Bearer pat-10", "Bearer sk-upstream"}, auths,
		"两次尝试 = codex SDK 路径 + api_key 静态路径各一次（跨类型换账号按新类型分派）")
	// 第二轮（成功）的账号 = 落账账号
	wantAcc := int64(20)
	if auths[1] == "Bearer pat-10" {
		wantAcc = 10
	}

	p.sched.FlushRules()
	for _, id := range []int64{10, 20} {
		ri, ok := p.sched.Runtime(id)
		require.True(t, ok)
		require.Zero(t, ri.Concurrency, "account %d 并发槽必须全部释放", id)
	}
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, domain.ErrNone, store.logs[0].ErrorType, "failover 后成功路径")
	require.Equal(t, wantAcc, store.logs[0].AccountID, "落账 = 最后一次实际尝试账号")
}

// TestSearchIndependentSelection 独立选号断言（无会话绑定）：同组两账号，
// 两次顺序请求各独立 Select。cutover 后选号确定性（Primary 序，无加权轮转），
// 故以指纹 latch 隔离首轮命中账号——第二轮必须独立重选到另一账号，证明请求
// 自包含、无会话亲和（若绑会话则第二轮仍复用首轮账号）。
func TestSearchIndependentSelection(t *testing.T) {
	up, _ := newCodexSearchUpstream(t, codexSearchStep{status: 200, body: searchRespRaw})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestSearchProxy(t, []searchTestAcct{
		{id: 10, tplID: 1, credType: credential.TypeAPIKey, key: "sk-upstream"},
		{id: 20, tplID: 2, credType: credential.TypeAPIKey, key: "sk-upstream"},
	}, up.URL, nil, store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	for i := range 2 {
		resp := postSearch(t, srv, searchReqBody, "")
		b, _ := io.ReadAll(resp.Body)
		require.Equal(t, http.StatusOK, resp.StatusCode, "body=%s", string(b))
		resp.Body.Close()
		// 首轮后隔离命中账号（Primary[0]=10），次轮独立选到账号 20。
		if i == 0 {
			loader := p.sched.Loader().(noopLoader)
			for _, a := range loader.accs[10] {
				if a.ID == 10 {
					fp, ferr := identityfence.CandidateFingerprint(a)
					require.NoError(t, ferr)
					require.True(t, p.sched.TryLatch(10, fp, a.IdentityRevision))
				}
			}
		}
	}
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 2)
	seen := map[int64]bool{}
	for _, lg := range store.logs {
		seen[lg.AccountID] = true
	}
	require.Len(t, seen, 2, "两次请求各独立选号、命中不同账号（无会话绑定）")
}

// TestSearchFailoverZeroReleasesSlot 防呆（spec 纵深，与 chat 同款）：直构
// failover_attempts=0（绕过 validate 的 >=1 下限——测试侧 p.cfg 改写等价直构）
// 新语义 normalized 1..8/default3。plan 车道下每账号至多派发一次（候选唯一、
// 无重扫），单账号组 5xx 终态 → 恰 1 次拨号后耗尽 502，lease 经正常
// 路径释放恰一次。
func TestSearchFailoverZeroReleasesSlot(t *testing.T) {
	up, upc := newCodexSearchUpstream(t, codexSearchStep{status: 500, body: `{}`})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestSearchProxy(t, []searchTestAcct{{id: 10, tplID: 1, credType: credential.TypeAPIKey, key: "sk-upstream"}},
		up.URL, nil, store)
	p.cfg.FailoverAttempts = 0 // 直构：绕过 validate 下限 → normalized 3

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postSearch(t, srv, searchReqBody, "")
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode, "body=%s", string(b))
	require.Contains(t, string(b), "Upstream request failed")
	require.Equal(t, 1, upc.callsN(), "plan 车道单账号 5xx 终态：恰 1 次拨号（候选唯一，无重扫）")
	ri, ok := p.sched.Runtime(10)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "normalized failover must release lease exactly once")
	require.Zero(t, p.rec.Pending(), "耗尽路径失败行不产生明细 pending（err_logs 承载）")
}

// TestSearchSelectFormatUnavailable404 选号失败映射：组内模板**没有**
// openai-search 能力 → ErrFormatUnavailable → 404（handleSelectError 既有语义）；
// 上游零接触。
//
// 反向夹具：`newTestProxyFormatLogs` 的模板只声明 openai-chat（**刻意保持不含
// search**）。给它补上 search 这条用例就变成 200，判据消失。
func TestSearchSelectFormatUnavailable404(t *testing.T) {
	up, upc := newCodexSearchUpstream(t, codexSearchStep{status: 200, body: searchRespRaw})
	defer up.Close()
	store := &captureLogStore{}
	// 模板只支持 openai-chat：search Select（openai-search）必然失败
	p := newTestProxyFormatLogs(t, up.URL, domain.FormatOpenAIChat, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(searchReqBody))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleSearch(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code, "body=%s", rec.Body.String())
	require.Equal(t, 0, upc.callsN(), "选号失败不触达上游")
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "Select 前无并发槽占用")
}
