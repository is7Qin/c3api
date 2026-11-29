// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/coder/websocket"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/usage"
)

// --- 分组级 service_tier 强制覆盖（proxy 数据面）夹具 ---

// forceKeyMeta 构造携带组级强制配置的鉴权快照条目（组 10 / 用户 1）。
func forceKeyMeta(converts []domain.ProtocolConvert, force domain.ServiceTierForce) domain.KeyMeta {
	meta := activeKey(1, 1, 10)
	meta.ProtocolConverts = converts
	meta.ServiceTierForce = force.Compile()
	return meta
}

// proxyPricingVariantsWithFlex flex 档测试变体（既有 priority/fast 夹具 + flex
// 真实价：输入 1.5e7 / 输出 2.5e7 毫分每 M）——上游 3/5 tokens → 170 毫分。
func proxyPricingVariantsWithFlex() []*domain.PriceVariant {
	return append(proxyPricingVariants(), &domain.PriceVariant{
		Seq: 4, ServiceTier: new("flex"),
		SetInputPerM: new(int64(1.5e7)), SetOutputPerM: new(int64(2.5e7)),
	})
}

// forceProxyOpts 强制档测试代理配置（零值 = 默认单账号 API-key 模板 + 计费关闭）。
type forceProxyOpts struct {
	upstream string
	formats  []domain.RequestFormat
	converts []domain.ProtocolConvert
	force    domain.ServiceTierForce
	// prices nil = 计费关闭（wire 注入仍生效，BillingTier 恒空）。
	prices *fakePriceLookup
	policy func(billing.Tier) billing.TierPolicyMode
	// accounts nil = 默认单账号（组 10 / 账号 1，模板 gpt-4o）。
	accounts map[int64][]*domain.Account
	// cont 续接绑定存储（nil = 未装配）。
	cont *continuation.Store
}

// newTestProxyForce 构造注入组级强制配置的测试代理（计费钩子 + errlog 捕获 +
// 自定义模板/账号）。KeyMeta 经 auth.Upsert 注入（与 enableKeyQuota 同款测试缝）。
func newTestProxyForce(t *testing.T, o forceProxyOpts) (*Proxy, *captureLogStore) {
	t.Helper()
	store := &captureLogStore{}
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: o.upstream,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: o.formats,
		Models:           []string{"gpt-4o"},
	}
	accs := o.accounts
	if accs == nil {
		accs = map[int64][]*domain.Account{10: {{
			ID: 1, TemplateID: 1, Template: tpl, UpstreamKey: "sk-upstream",
			Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
		}}}
	}
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour,
		QuotaFlushInterval: time.Hour,
	}, store, nil)
	var bill *BillingHooks
	if o.prices != nil {
		bill = &BillingHooks{
			Resolver:   o.prices,
			Balances:   billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil),
			TierPolicy: o.policy,
		}
	}
	p := newTestProxyTplAccountsRec(t, accs, true, 30*time.Second, rec, bill, errLogStoreFrom(store))
	p.auth.Upsert("ck-1", forceKeyMeta(o.converts, o.force))
	if o.cont != nil {
		p.cont = o.cont
	}
	return p, store
}

// forceUpstream 记录命中次数与原始请求体的假上游（/v1/responses、
// /v1/chat/completions、/v1/messages 非流式 JSON，usage 3/5）。原始字节保留：
// 顶层重复键用例必须断言上游实收字节（map 解码会吞重复键）。
type forceUpstream struct {
	mu   sync.Mutex
	hits int
	path string
	raw  []byte
}

func newForceUpstream(t *testing.T) (*httptest.Server, *forceUpstream) {
	t.Helper()
	u := &forceUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		u.mu.Lock()
		u.hits++
		u.path, u.raw = r.URL.Path, raw
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/responses":
			_, _ = w.Write([]byte(`{"id":"rsp_1","object":"response","created_at":1750000000,"status":"completed","model":"gpt-4o","output":[],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}`))
		case "/v1/chat/completions":
			_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":5,"total_tokens":8}}`))
		case "/v1/messages":
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":5}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, u
}

func (u *forceUpstream) hitsN() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits
}

func (u *forceUpstream) last() (string, []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.path, u.raw
}

func (u *forceUpstream) lastBody(t *testing.T) map[string]any {
	t.Helper()
	_, raw := u.last()
	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body))
	return body
}

// forcePost 向指定格式入口发请求（Bearer ck-1）。
func forcePost(t *testing.T, h http.HandlerFunc, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer ck-1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

// forceUsageLogs 排空 usage recorder 并返回落库行快照。
func forceUsageLogs(t *testing.T, p *Proxy, store *captureLogStore) []*domain.UsageLog {
	t.Helper()
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]*domain.UsageLog(nil), store.logs...)
}

// forceErrLogs 排空 errlog worker 并返回落库行快照。
func forceErrLogs(t *testing.T, p *Proxy, store *captureLogStore) []*domain.UsageLog {
	t.Helper()
	require.NoError(t, p.errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]*domain.UsageLog(nil), store.logs...)
}

// --- 决议函数（纯函数） ---

var (
	resolveForcedTierSinkTier billing.Tier
	resolveForcedTierSinkWire string
	resolveForcedTierSinkHit  bool
)

// TestResolveForcedTierNilZeroAlloc 钉住热路径零分配：nil matcher 一次判空短路；
// 未命中（map 查找）与命中（归一化 + wire 值）同样零分配。结果写包级 sink 防
// 优化掉调用。
func TestResolveForcedTierNilZeroAlloc(t *testing.T) {
	var nilMatcher *domain.ServiceTierForceMatcher
	allocs := testing.AllocsPerRun(100, func() {
		resolveForcedTierSinkTier, resolveForcedTierSinkWire, resolveForcedTierSinkHit = resolveForcedTier(nilMatcher, "gpt-4o")
	})
	require.Zero(t, allocs, "nil matcher 短路必须零分配")
	require.False(t, resolveForcedTierSinkHit)
	require.Empty(t, resolveForcedTierSinkWire)

	hit := domain.ServiceTierForce{"priority": {"gpt-4o"}}.Compile()
	allocs = testing.AllocsPerRun(100, func() {
		resolveForcedTierSinkTier, resolveForcedTierSinkWire, resolveForcedTierSinkHit = resolveForcedTier(hit, "gpt-6-astra")
	})
	require.Zero(t, allocs, "未命中必须零分配")
	require.False(t, resolveForcedTierSinkHit)

	allocs = testing.AllocsPerRun(100, func() {
		resolveForcedTierSinkTier, resolveForcedTierSinkWire, resolveForcedTierSinkHit = resolveForcedTier(hit, "gpt-4o")
	})
	require.Zero(t, allocs, "命中（map 查找 + 归一化）必须零分配")
	require.True(t, resolveForcedTierSinkHit)
	require.Equal(t, billing.TierPriority, resolveForcedTierSinkTier)
	require.Equal(t, "priority", resolveForcedTierSinkWire)
}

// TestResolveForcedTier 决议语义：三档命中、精确匹配（区分大小写）、nil/未命中 false。
func TestResolveForcedTier(t *testing.T) {
	cases := []struct {
		name  string
		force domain.ServiceTierForce
		model string
		tier  billing.Tier
		wire  string
		hit   bool
	}{
		{"priority 命中", domain.ServiceTierForce{"priority": {"gpt-4o"}}, "gpt-4o", billing.TierPriority, "priority", true},
		{"ultrafast 命中", domain.ServiceTierForce{"ultrafast": {"gpt-4o"}}, "gpt-4o", billing.TierUltrafast, "ultrafast", true},
		{"flex 命中", domain.ServiceTierForce{"flex": {"gpt-4o"}}, "gpt-4o", billing.TierFlex, "flex", true},
		{"未命中 allowlist", domain.ServiceTierForce{"priority": {"gpt-6-astra"}}, "gpt-4o", billing.TierAuto, "", false},
		{"大小写敏感", domain.ServiceTierForce{"priority": {"GPT-4O"}}, "gpt-4o", billing.TierAuto, "", false},
		{"fast 不是可强制档", domain.ServiceTierForce{"fast": {"gpt-4o"}}, "gpt-4o", billing.TierAuto, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tier, wire, hit := resolveForcedTier(c.force.Compile(), c.model)
			require.Equal(t, c.hit, hit)
			require.Equal(t, c.tier, tier)
			require.Equal(t, c.wire, wire)
		})
	}
	var nilMatcher *domain.ServiceTierForceMatcher
	tier, wire, hit := resolveForcedTier(nilMatcher, "gpt-4o")
	require.False(t, hit)
	require.Equal(t, billing.TierAuto, tier)
	require.Empty(t, wire)
}

// TestResolveForcedTierCanReachResponses 延迟判据：responses 恒真；chat/anthropic
// 仅在存在到 responses 的转换方向时真；其余格式恒假。
func TestResolveForcedTierCanReachResponses(t *testing.T) {
	chatToResp := []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}
	messToResp := []domain.ProtocolConvert{domain.ProtocolConvertMessToResp}
	respToChat := []domain.ProtocolConvert{domain.ProtocolConvertRespToChat}
	cases := []struct {
		name     string
		format   domain.RequestFormat
		converts []domain.ProtocolConvert
		want     bool
	}{
		{"responses 直连恒真", domain.FormatOpenAIResponses, nil, true},
		{"responses 有转出仍真", domain.FormatOpenAIResponses, respToChat, true},
		{"chat 有 chat_to_resp", domain.FormatOpenAIChat, chatToResp, true},
		{"chat 无转换", domain.FormatOpenAIChat, nil, false},
		{"chat 仅 chat_to_mess", domain.FormatOpenAIChat, []domain.ProtocolConvert{domain.ProtocolConvertChatToMess}, false},
		{"anthropic 有 mess_to_resp", domain.FormatAnthropic, messToResp, true},
		{"anthropic 无转换", domain.FormatAnthropic, nil, false},
		{"images 恒假", domain.FormatOpenAIImages, chatToResp, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, canReachResponses(c.format, c.converts))
		})
	}
}

// TestProxyForceServiceTierPrimitive forceServiceTier 注入原语：空 tier / 非 object
// 根原样返回；缺键补写（键序保真）；顶层重复键只改首现。
func TestProxyForceServiceTierPrimitive(t *testing.T) {
	body := []byte(`{"model":"gpt-4o","input":"hi"}`)
	require.Same(t, &body[0], &forceServiceTier(body, "")[0], "空 tier = 不注入（原切片）")
	arr := []byte(`[1,2,3]`)
	require.Same(t, &arr[0], &forceServiceTier(arr, "priority")[0], "非 JSON object 根原样返回")

	got := string(forceServiceTier(body, "ultrafast"))
	require.Equal(t, `{"model":"gpt-4o","input":"hi","service_tier":"ultrafast"}`, got, "缺键补写且键序保真")

	explicit := []byte(`{"model":"gpt-4o","service_tier":"fast","input":"hi"}`)
	require.Equal(t, `{"model":"gpt-4o","service_tier":"ultrafast","input":"hi"}`,
		string(forceServiceTier(explicit, "ultrafast")), "已有键原位覆盖")

	dup := []byte(`{"model":"gpt-4o","service_tier":"priority","service_tier":"flex"}`)
	out := string(forceServiceTier(dup, "ultrafast"))
	require.Equal(t, 1, strings.Count(out, `"service_tier":"ultrafast"`), "首现被改写")
	require.Equal(t, 1, strings.Count(out, `"service_tier":"flex"`), "次现原值保留")
	require.Less(t, strings.Index(out, "ultrafast"), strings.Index(out, "flex"), "改写落在首现位置")
}

// --- HTTP 数据面 ---

// TestProxyForceServiceTierDirectResponses responses 直连：命中 → wire 强制档、
// BillingTier 同档、Cost 按强制档单价；无 err_logs。
func TestProxyForceServiceTierDirectResponses(t *testing.T) {
	srv, up := newForceUpstream(t)
	p, store := newTestProxyForce(t, forceProxyOpts{
		upstream: srv.URL,
		formats:  []domain.RequestFormat{domain.FormatOpenAIResponses},
		force:    domain.ServiceTierForce{"ultrafast": {"gpt-4o"}},
		prices: &fakePriceLookup{
			entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
			variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
		},
	})

	rec := forcePost(t, p.HandleResponses, "/v1/responses", `{"model":"gpt-4o","input":"hi"}`)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	require.Equal(t, 1, up.hitsN(), "命中强制必须转发上游")
	path, raw := up.last()
	require.Equal(t, "/v1/responses", path)
	require.Equal(t, "ultrafast", gjson.GetBytes(raw, "service_tier").String(), "上游 wire 必须带强制档")

	logs := forceUsageLogs(t, p, store)
	require.Len(t, logs, 1)
	require.Equal(t, domain.ErrNone, logs[0].ErrorType)
	require.Equal(t, "ultrafast", logs[0].BillingTier)
	require.Equal(t, int64(780), logs[0].Cost, "3×6e7 + 5×1.2e8 → 780 毫分")
	require.Zero(t, p.errlog.Queued(), "成功路径无 err_logs")
}

// TestProxyForceServiceTierOverridesExplicitClientTier 客户端显式档位 → 强制覆盖
// wire 与计费口径。
func TestProxyForceServiceTierOverridesExplicitClientTier(t *testing.T) {
	srv, up := newForceUpstream(t)
	p, store := newTestProxyForce(t, forceProxyOpts{
		upstream: srv.URL,
		formats:  []domain.RequestFormat{domain.FormatOpenAIResponses},
		force:    domain.ServiceTierForce{"ultrafast": {"gpt-4o"}},
		prices: &fakePriceLookup{
			entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
			variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
		},
	})

	rec := forcePost(t, p.HandleResponses, "/v1/responses",
		`{"model":"gpt-4o","service_tier":"priority","input":"hi"}`)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	_, raw := up.last()
	require.Equal(t, "ultrafast", gjson.GetBytes(raw, "service_tier").String(), "客户端 priority 必须被覆盖")

	logs := forceUsageLogs(t, p, store)
	require.Len(t, logs, 1)
	require.Equal(t, "ultrafast", logs[0].BillingTier)
	require.Equal(t, int64(780), logs[0].Cost)
}

// TestProxyForceServiceTierBypassesPolicyReject 强制优先于全局 reject：无转换组
// （ProtocolConverts 为空）+ responses 模板 + 客户端显式 priority → 200 + 上游
// 命中 + wire 强制 + 无 err_logs。
func TestProxyForceServiceTierBypassesPolicyReject(t *testing.T) {
	srv, up := newForceUpstream(t)
	p, store := newTestProxyForce(t, forceProxyOpts{
		upstream: srv.URL,
		formats:  []domain.RequestFormat{domain.FormatOpenAIResponses},
		force:    domain.ServiceTierForce{"ultrafast": {"gpt-4o"}},
		prices: &fakePriceLookup{
			entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
			variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
		},
		policy: func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyReject },
	})

	rec := forcePost(t, p.HandleResponses, "/v1/responses",
		`{"model":"gpt-4o","service_tier":"priority","input":"hi"}`)
	require.Equal(t, http.StatusOK, rec.Code, "强制优先于 policy reject：body=%s", rec.Body.String())
	require.Equal(t, 1, up.hitsN())
	_, raw := up.last()
	require.Equal(t, "ultrafast", gjson.GetBytes(raw, "service_tier").String())
	require.Zero(t, p.errlog.Queued(), "命中强制不得产生 ErrBilling 拒绝行")

	logs := forceUsageLogs(t, p, store)
	require.Len(t, logs, 1)
	require.Equal(t, domain.ErrNone, logs[0].ErrorType)
	require.Equal(t, "ultrafast", logs[0].BillingTier)
}

// TestProxyForceServiceTierBypassesPolicyStrip 强制优先于全局 strip：wire 含强制值。
func TestProxyForceServiceTierBypassesPolicyStrip(t *testing.T) {
	srv, up := newForceUpstream(t)
	p, store := newTestProxyForce(t, forceProxyOpts{
		upstream: srv.URL,
		formats:  []domain.RequestFormat{domain.FormatOpenAIResponses},
		force:    domain.ServiceTierForce{"ultrafast": {"gpt-4o"}},
		prices: &fakePriceLookup{
			entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
			variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
		},
		policy: func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyStrip },
	})

	rec := forcePost(t, p.HandleResponses, "/v1/responses",
		`{"model":"gpt-4o","service_tier":"priority","input":"hi"}`)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	_, raw := up.last()
	require.Equal(t, "ultrafast", gjson.GetBytes(raw, "service_tier").String(), "强制值不得被 strip")

	logs := forceUsageLogs(t, p, store)
	require.Len(t, logs, 1)
	require.Equal(t, "ultrafast", logs[0].BillingTier, "计费口径 = 强制档")
}

// TestProxyForceServiceTierMissKeepsPolicy 未命中 → 全局 strip/reject 逐字现状。
func TestProxyForceServiceTierMissKeepsPolicy(t *testing.T) {
	t.Run("reject", func(t *testing.T) {
		srv, up := newForceUpstream(t)
		p, _ := newTestProxyForce(t, forceProxyOpts{
			upstream: srv.URL,
			formats:  []domain.RequestFormat{domain.FormatOpenAIResponses},
			force:    domain.ServiceTierForce{"ultrafast": {"gpt-6-astra"}},
			prices: &fakePriceLookup{
				entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
				variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
			},
			policy: func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyReject },
		})
		rec := forcePost(t, p.HandleResponses, "/v1/responses",
			`{"model":"gpt-4o","service_tier":"priority","input":"hi"}`)
		require.Equal(t, http.StatusBadRequest, rec.Code, "未命中 → 现行 reject：body=%s", rec.Body.String())
		require.Contains(t, rec.Body.String(), "service_tier rejected")
		require.Zero(t, up.hitsN())
		require.Zero(t, p.rec.Pending())
	})

	t.Run("strip", func(t *testing.T) {
		srv, up := newForceUpstream(t)
		p, store := newTestProxyForce(t, forceProxyOpts{
			upstream: srv.URL,
			formats:  []domain.RequestFormat{domain.FormatOpenAIResponses},
			force:    domain.ServiceTierForce{"ultrafast": {"gpt-6-astra"}},
			prices: &fakePriceLookup{
				entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
				variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
			},
			policy: func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyStrip },
		})
		rec := forcePost(t, p.HandleResponses, "/v1/responses",
			`{"model":"gpt-4o","service_tier":"priority","input":"hi"}`)
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		_, raw := up.last()
		require.False(t, gjson.GetBytes(raw, "service_tier").Exists(), "未命中 → 现行 strip 生效")
		logs := forceUsageLogs(t, p, store)
		require.Len(t, logs, 1)
		require.Equal(t, "priority", logs[0].BillingTier, "strip 路径计费仍是客户端档位")
		require.Equal(t, int64(210), logs[0].Cost)
	})
}

// TestProxyForceServiceTierDeferredPolicy 延迟 policy 三态：chat 客户端 + 组
// chat_to_resp（最终可能 responses → 延迟）+ 命中 + chat 直连成功 → 策略按客户端
// 档位落地；强制只作用于最终 responses 的上行。
func TestProxyForceServiceTierDeferredPolicy(t *testing.T) {
	const reqBody = `{"model":"gpt-4o","service_tier":"priority","messages":[{"role":"user","content":"hi"}]}`
	cases := []struct {
		name   string
		policy func(billing.Tier) billing.TierPolicyMode
		// wantStatus / wantHits / wantWire / wantCost
		wantStatus int
		wantHits   int
		wantWire   string
		wantCost   int64
	}{
		{
			name:       "passthrough",
			policy:     func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyPassthrough },
			wantStatus: http.StatusOK, wantHits: 1, wantWire: "priority", wantCost: 210,
		},
		{
			name:       "strip",
			policy:     func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyStrip },
			wantStatus: http.StatusOK, wantHits: 1, wantWire: "", wantCost: 210,
		},
		{
			name:       "reject",
			policy:     func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyReject },
			wantStatus: http.StatusBadRequest, wantHits: 0, wantWire: "", wantCost: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, up := newForceUpstream(t)
			p, store := newTestProxyForce(t, forceProxyOpts{
				upstream: srv.URL,
				formats:  []domain.RequestFormat{domain.FormatOpenAIChat, domain.FormatOpenAIResponses},
				converts: []domain.ProtocolConvert{domain.ProtocolConvertChatToResp},
				force:    domain.ServiceTierForce{"ultrafast": {"gpt-4o"}},
				prices: &fakePriceLookup{
					entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
					variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()},
				},
				policy: c.policy,
			})

			rec := forcePost(t, p.HandleChat, "/v1/chat/completions", reqBody)
			require.Equal(t, c.wantStatus, rec.Code, "body=%s", rec.Body.String())
			require.Equal(t, c.wantHits, up.hitsN(), "上游命中次数")
			if c.wantHits == 0 {
				require.Zero(t, p.rec.Pending(), "本地拒绝不产生 usage 明细")
				rows := forceErrLogs(t, p, store)
				require.Len(t, rows, 1, "reject 走 err_logs")
				require.Equal(t, domain.ErrBilling, rows[0].ErrorType)
				require.Equal(t, http.StatusBadRequest, rows[0].StatusCode)
				require.Equal(t, "priority", rows[0].BillingTier, "延迟 reject 用客户端档位记账")
				return
			}
			path, raw := up.last()
			require.Equal(t, "/v1/chat/completions", path, "chat 直连成功 → 最终非 responses")
			require.Zero(t, p.errlog.Queued(), "成功路径无 err_logs")
			if c.wantWire == "" {
				require.False(t, gjson.GetBytes(raw, "service_tier").Exists(), "延迟 strip 生效")
			} else {
				require.Equal(t, c.wantWire, gjson.GetBytes(raw, "service_tier").String(), "延迟 passthrough 保留客户端档位")
			}
			logs := forceUsageLogs(t, p, store)
			require.Len(t, logs, 1)
			require.Equal(t, "priority", logs[0].BillingTier, "最终非 responses → 计费按客户端档位")
			require.Equal(t, c.wantCost, logs[0].Cost)
		})
	}
}

// TestProxyForceServiceTierRejectAfterConversion responses 客户端 + 仅 chat 模板 +
// resp_to_chat 回退 + 全局 reject：强制命中但最终非 responses → 延迟 reject 在
// 选号/转换后落地：400、零上游、无 usage、err_logs ErrBilling + BillingTier
// 客户端档位、并发槽恢复（二次 liveness）。
func TestProxyForceServiceTierRejectAfterConversion(t *testing.T) {
	srv, up := newForceUpstream(t)
	p, store := newTestProxyForce(t, forceProxyOpts{
		upstream: srv.URL,
		formats:  []domain.RequestFormat{domain.FormatOpenAIChat},
		converts: []domain.ProtocolConvert{domain.ProtocolConvertRespToChat},
		force:    domain.ServiceTierForce{"ultrafast": {"gpt-4o"}},
		prices: &fakePriceLookup{
			entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
			variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
		},
		policy: func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyReject },
	})

	rec := forcePost(t, p.HandleResponses, "/v1/responses",
		`{"model":"gpt-4o","service_tier":"priority","input":"hi"}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "延迟 reject：body=%s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "service_tier rejected")
	require.Zero(t, up.hitsN(), "延迟 reject 零上游")
	require.Zero(t, p.rec.Pending(), "拒绝不产生 usage 明细")
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "延迟 reject 必须释放并发槽")

	rows := forceErrLogs(t, p, store)
	require.Len(t, rows, 1, "拒绝行走 err_logs")
	require.Equal(t, domain.ErrBilling, rows[0].ErrorType)
	require.Equal(t, http.StatusBadRequest, rows[0].StatusCode)
	require.Equal(t, "priority", rows[0].BillingTier, "延迟 reject 记客户端档位")
	require.Equal(t, domain.FormatOpenAIResponses, rows[0].Format,
		"err_logs.Format 记客户端格式（responses），不是转换后的 route.format（chat）")

	// 二次 liveness：无客户端档位（auto）→ 无 policy → 转换车道正常成功。
	rec2 := forcePost(t, p.HandleResponses, "/v1/responses", `{"model":"gpt-4o","input":"hi"}`)
	require.Equal(t, http.StatusOK, rec2.Code, "二次请求必须成功（槽已恢复）：body=%s", rec2.Body.String())
	require.Equal(t, 1, up.hitsN())
	path, _ := up.last()
	require.Equal(t, "/v1/chat/completions", path, "回退转换成功后最终上游格式 = chat")
}

// TestProxyForceServiceTierConvertedChatToResp chat 客户端 → chat_to_resp 回退成功
// → 最终 responses：强制注入转换后的 body + 计费按强制档。
func TestProxyForceServiceTierConvertedChatToResp(t *testing.T) {
	srv, up := newForceUpstream(t)
	p, store := newTestProxyForce(t, forceProxyOpts{
		upstream: srv.URL,
		formats:  []domain.RequestFormat{domain.FormatOpenAIResponses},
		converts: []domain.ProtocolConvert{domain.ProtocolConvertChatToResp},
		force:    domain.ServiceTierForce{"ultrafast": {"gpt-4o"}},
		prices: &fakePriceLookup{
			entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
			variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
		},
	})

	rec := forcePost(t, p.HandleChat, "/v1/chat/completions",
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, http.StatusOK, rec.Code, "转换回退成功：body=%s", rec.Body.String())
	path, raw := up.last()
	require.Equal(t, "/v1/responses", path, "回退转换后最终上游格式 = responses")
	require.Equal(t, "ultrafast", gjson.GetBytes(raw, "service_tier").String(), "强制注入落在转换后的 responses body")

	logs := forceUsageLogs(t, p, store)
	require.Len(t, logs, 1)
	require.Equal(t, "ultrafast", logs[0].BillingTier)
	require.Equal(t, int64(780), logs[0].Cost)
}

// TestProxyForceServiceTierContinuationFailKeepsForcedTier 命中 + responses 直连 +
// 过期 previous_response_id → 410；err_logs.BillingTier = 强制档（已决议档口径）。
func TestProxyForceServiceTierContinuationFailKeepsForcedTier(t *testing.T) {
	_, contStore, _ := contFixture(t)
	srv, up := newForceUpstream(t)
	p, store := newTestProxyForce(t, forceProxyOpts{
		upstream: srv.URL,
		formats:  []domain.RequestFormat{domain.FormatOpenAIResponses},
		force:    domain.ServiceTierForce{"ultrafast": {"gpt-4o"}},
		prices: &fakePriceLookup{
			entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
			variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
		},
		cont: contStore,
	})

	rec := forcePost(t, p.HandleResponses, "/v1/responses",
		`{"model":"gpt-4o","previous_response_id":"resp_missing","input":"hi"}`)
	require.Equal(t, http.StatusGone, rec.Code, "过期续接 fail-closed 410：body=%s", rec.Body.String())
	require.Zero(t, up.hitsN(), "续接解析失败零上游拨号")

	rows := forceErrLogs(t, p, store)
	require.Len(t, rows, 1)
	require.Equal(t, domain.Err4xx, rows[0].ErrorType)
	require.Equal(t, http.StatusGone, rows[0].StatusCode)
	require.Equal(t, "ultrafast", rows[0].BillingTier, "审计口径 = 已决议的强制档")
}

// TestProxyForceServiceTierFlexBilling flex 强制档：BillingTier=flex + 精确 Cost。
func TestProxyForceServiceTierFlexBilling(t *testing.T) {
	srv, up := newForceUpstream(t)
	p, store := newTestProxyForce(t, forceProxyOpts{
		upstream: srv.URL,
		formats:  []domain.RequestFormat{domain.FormatOpenAIResponses},
		force:    domain.ServiceTierForce{"flex": {"gpt-4o"}},
		prices: &fakePriceLookup{
			entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
			variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithFlex()},
		},
	})

	rec := forcePost(t, p.HandleResponses, "/v1/responses", `{"model":"gpt-4o","input":"hi"}`)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	_, raw := up.last()
	require.Equal(t, "flex", gjson.GetBytes(raw, "service_tier").String())

	logs := forceUsageLogs(t, p, store)
	require.Len(t, logs, 1)
	require.Equal(t, "flex", logs[0].BillingTier)
	require.Equal(t, int64(170), logs[0].Cost, "3×1.5e7 + 5×2.5e7 → 170 毫分")
}

// TestProxyForceServiceTierPriceVariantMissing 强制档价格变体缺失：BillingTier 记
// 强制档、价格回落基础档（不阻断、不 402、无 no_price）。
func TestProxyForceServiceTierPriceVariantMissing(t *testing.T) {
	srv, up := newForceUpstream(t)
	p, store := newTestProxyForce(t, forceProxyOpts{
		upstream: srv.URL,
		formats:  []domain.RequestFormat{domain.FormatOpenAIResponses},
		force:    domain.ServiceTierForce{"ultrafast": {"gpt-4o"}},
		prices: &fakePriceLookup{
			entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
			variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()},
		},
	})

	rec := forcePost(t, p.HandleResponses, "/v1/responses", `{"model":"gpt-4o","input":"hi"}`)
	require.Equal(t, http.StatusOK, rec.Code, "变体缺失不阻断：body=%s", rec.Body.String())
	require.Equal(t, 1, up.hitsN())

	logs := forceUsageLogs(t, p, store)
	require.Len(t, logs, 1)
	require.Equal(t, "ultrafast", logs[0].BillingTier, "BillingTier 记强制档")
	require.Equal(t, int64(130), logs[0].Cost, "价格回落基础档")
	require.NotEqual(t, "no_price", logs[0].BillingTier)
}

// TestProxyForceServiceTierBillingDisabled 计费关闭：命中仍注入 wire（注入与计费
// 解耦）；usage 行 BillingTier 空。
func TestProxyForceServiceTierBillingDisabled(t *testing.T) {
	srv, up := newForceUpstream(t)
	p, store := newTestProxyForce(t, forceProxyOpts{
		upstream: srv.URL,
		formats:  []domain.RequestFormat{domain.FormatOpenAIResponses},
		force:    domain.ServiceTierForce{"ultrafast": {"gpt-4o"}},
	})

	rec := forcePost(t, p.HandleResponses, "/v1/responses",
		`{"model":"gpt-4o","service_tier":"priority","input":"hi"}`)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	_, raw := up.last()
	require.Equal(t, "ultrafast", gjson.GetBytes(raw, "service_tier").String(), "计费关闭仍注入")

	logs := forceUsageLogs(t, p, store)
	require.Len(t, logs, 1)
	require.Empty(t, logs[0].BillingTier, "计费关闭 → BillingTier 空")
	require.Zero(t, logs[0].Cost)
}

// TestProxyForceServiceTierSelectFailure 命中 + 选号失败（零候选，无转换组）：
// 返回现有选号错误映射（非 400 policy reject）。
func TestProxyForceServiceTierSelectFailure(t *testing.T) {
	srv, up := newForceUpstream(t)
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: srv.URL,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		Models:           []string{"gpt-4o"},
	}
	p, store := newTestProxyForce(t, forceProxyOpts{
		upstream: srv.URL,
		formats:  []domain.RequestFormat{domain.FormatOpenAIResponses},
		force:    domain.ServiceTierForce{"ultrafast": {"gpt-4o"}},
		prices: &fakePriceLookup{
			entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
			variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
		},
		policy: func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyReject },
		accounts: map[int64][]*domain.Account{10: {{
			ID: 1, TemplateID: 1, Template: tpl, UpstreamKey: "sk-upstream",
			Enabled: false, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
		}}},
	})

	rec := forcePost(t, p.HandleResponses, "/v1/responses",
		`{"model":"gpt-4o","service_tier":"priority","input":"hi"}`)
	require.Equal(t, http.StatusTooManyRequests, rec.Code, "零候选 → 现有 no available account 映射：body=%s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "no available account")
	require.Zero(t, up.hitsN())
	require.Zero(t, p.rec.Pending())

	rows := forceErrLogs(t, p, store)
	require.Len(t, rows, 1)
	require.Equal(t, domain.ErrNoAccount, rows[0].ErrorType, "选号失败行（非 ErrBilling）")
	require.Equal(t, "priority", rows[0].BillingTier)
}

// TestProxyForceServiceTierDuplicateTierKey 顶层重复 service_tier：原始字节上游
// 断言首现被改、次现原值保留；BillingTier 强制档（接受项 A）。
func TestProxyForceServiceTierDuplicateTierKey(t *testing.T) {
	srv, up := newForceUpstream(t)
	p, store := newTestProxyForce(t, forceProxyOpts{
		upstream: srv.URL,
		formats:  []domain.RequestFormat{domain.FormatOpenAIResponses},
		force:    domain.ServiceTierForce{"ultrafast": {"gpt-4o"}},
		prices: &fakePriceLookup{
			entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
			variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
		},
	})

	rec := forcePost(t, p.HandleResponses, "/v1/responses",
		`{"model":"gpt-4o","service_tier":"priority","service_tier":"flex","input":"hi"}`)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	_, raw := up.last()
	out := string(raw)
	require.Equal(t, 1, strings.Count(out, `"service_tier":"ultrafast"`), "首现改为强制值")
	require.Equal(t, 1, strings.Count(out, `"service_tier":"flex"`), "次现保留原值")
	require.Less(t, strings.Index(out, "ultrafast"), strings.Index(out, "flex"))

	logs := forceUsageLogs(t, p, store)
	require.Len(t, logs, 1)
	require.Equal(t, "ultrafast", logs[0].BillingTier)
	require.Equal(t, int64(780), logs[0].Cost)
}

// --- codex HTTP 数据面 ---

// newCodexForceProxy 构造 codex resp HTTP 测试代理并注入组级强制配置（复用
// newTestCodexRespProxy 的适配层/出口池装配）。
func newCodexForceProxy(t *testing.T, upstream string, force domain.ServiceTierForce, store *captureLogStore) *Proxy {
	t.Helper()
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")}, upstream, nil,
		&BillingHooks{
			Resolver: &fakePriceLookup{
				entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
				variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
			},
			Balances: billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil),
		}, store)
	p.auth.Upsert("ck-1", forceKeyMeta(nil, force))
	return p
}

// TestProxyForceServiceTierCodexHTTP responses 直连 codex HTTP：payload 含强制档 +
// BillingTier 同档（codex-sdk 白名单保留 service_tier）。
func TestProxyForceServiceTierCodexHTTP(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}})
	defer up.Close()
	store := &captureLogStore{}
	p := newCodexForceProxy(t, up.URL, domain.ServiceTierForce{"ultrafast": {"gpt-4o"}}, store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	require.Equal(t, 1, upc.callsN())
	body := upc.body(0)
	require.Equal(t, "ultrafast", gjson.GetBytes(body, "service_tier").String(), "codex payload 必须带强制档")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "ultrafast", store.logs[0].BillingTier)
	require.Equal(t, domain.ErrNone, store.logs[0].ErrorType)
}

// TestProxyForceServiceTierCodexHTTPDuplicateTierKey codex HTTP 顶层重复
// service_tier：首现被改为强制值（SDK 取首现语义，不绕过）。
func TestProxyForceServiceTierCodexHTTPDuplicateTierKey(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}})
	defer up.Close()
	store := &captureLogStore{}
	p := newCodexForceProxy(t, up.URL, domain.ServiceTierForce{"ultrafast": {"gpt-4o"}}, store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postResponses(t, srv, `{"model":"gpt-4o","service_tier":"priority","service_tier":"flex","input":"hi"}`)
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	require.Equal(t, 1, upc.callsN())
	out := string(upc.body(0))
	// codex-sdk 整形后重复键坍缩为单值：首现（网关改写后的强制值）生效 ⇒ 不绕过。
	require.Equal(t, 1, strings.Count(out, `"service_tier":"ultrafast"`), "首现强制值生效")
	require.NotContains(t, out, `"service_tier":"flex"`, "次现被 SDK 整形丢弃")
	require.NotContains(t, out, `"service_tier":"priority"`)

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "ultrafast", store.logs[0].BillingTier)
}

// --- WS 数据面 ---

// newTestProxyForceWS 构造 typed resp-ws 计费测试代理并注入组级强制配置。
func newTestProxyForceWS(t *testing.T, upstream string, force domain.ServiceTierForce, policy func(billing.Tier) billing.TierPolicyMode, store *captureLogStore) (*Proxy, *httptest.Server) {
	t.Helper()
	p, srv := wsTestProxyBilling(t, upstream, &fakePriceLookup{
		entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
		variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
	}, policy, store)
	p.auth.Upsert("ck-1", forceKeyMeta(nil, force))
	return p, srv
}

// TestResponsesWSForceServiceTier typed API key 车道：首帧含强制值；BillingTier /
// Cost 按强制档（复用 ultrafast 夹具：722 毫分）。
func TestResponsesWSForceServiceTier(t *testing.T) {
	hooks := &fakeWSHooks{frameLimit: 1}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := newTestProxyForceWS(t, up.URL, domain.ServiceTierForce{"ultrafast": {"gpt-4o"}}, nil, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	for range 4 { // created / delta / completed / echo → 关闭
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	require.Len(t, hooks.frames, 1)
	require.Contains(t, hooks.frames[0], `"service_tier":"ultrafast"`, "typed 首帧必须带强制档")
	hooks.mu.Unlock()

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, domain.ErrNone, lg.ErrorType)
	require.Equal(t, "ultrafast", lg.BillingTier)
	require.Equal(t, int64(722), lg.Cost, "2×6e7 + 5×1.2e8 + 1×30000 + 3×750000 → 722 毫分")
}

// TestResponsesWSForceServiceTierBypassesReject 全局 reject + 命中 → 不 400、下行
// 业务帧、wire 含强制档、无 err_logs。
func TestResponsesWSForceServiceTierBypassesReject(t *testing.T) {
	hooks := &fakeWSHooks{frameLimit: 1}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := newTestProxyForceWS(t, up.URL, domain.ServiceTierForce{"ultrafast": {"gpt-4o"}},
		func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyReject }, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","service_tier":"priority","input":"hi"}`)))
	got := make([]string, 0, 4)
	for range 4 {
		got = append(got, string(readResponsesWSFrame(t, c)))
	}
	require.Contains(t, got[0], `"type":"response.created"`, "命中强制不得 400：帧序正常")
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	require.Len(t, hooks.frames, 1)
	require.Contains(t, hooks.frames[0], `"service_tier":"ultrafast"`, "强制值覆盖客户端 priority")
	require.NotContains(t, hooks.frames[0], `"service_tier":"priority"`)
	hooks.mu.Unlock()
	require.Zero(t, p.errlog.Queued(), "命中强制不得产生 ErrBilling 拒绝行")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "ultrafast", store.logs[0].BillingTier)
}

// TestResponsesWSForceServiceTierTypeInvalidStill400 命中 + service_tier 类型非法
// （计费装配）→ 400 错误帧、零上游（类型校验先于命中决议，不豁免）。
func TestResponsesWSForceServiceTierTypeInvalidStill400(t *testing.T) {
	hooks := &fakeWSHooks{}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := newTestProxyForceWS(t, up.URL, domain.ServiceTierForce{"ultrafast": {"gpt-4o"}}, nil, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","service_tier":123,"input":"hi"}`)))
	frame := readResponsesWSFrame(t, c)
	var ev struct {
		Type  string `json:"type"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(frame, &ev))
	require.Equal(t, "error", ev.Type)
	require.Equal(t, "invalid request body: service_tier must be a string", ev.Error.Message)
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	require.Empty(t, hooks.frames, "类型非法在选号前拒绝：零上游")
	hooks.mu.Unlock()
	require.Zero(t, p.rec.Pending())
}

// TestResponsesWSForceServiceTierMissPolicyReject 未命中 → 现行 reject：错误帧 +
// 零上游。
func TestResponsesWSForceServiceTierMissPolicyReject(t *testing.T) {
	hooks := &fakeWSHooks{}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := newTestProxyForceWS(t, up.URL, domain.ServiceTierForce{"ultrafast": {"gpt-6-astra"}},
		func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyReject }, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","service_tier":"priority","input":"hi"}`)))
	frame := readResponsesWSFrame(t, c)
	var ev struct {
		Type  string `json:"type"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(frame, &ev))
	require.Equal(t, "error", ev.Type)
	require.Equal(t, "service_tier rejected by gateway policy", ev.Error.Message)
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	require.Empty(t, hooks.frames, "未命中 reject 在选号前：零上游")
	hooks.mu.Unlock()

	// 拒绝行投递与错误帧写出并发：等 enqueue 落地（或已入队）再排空。
	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return len(store.logs) >= 1 || p.errlog.Queued() > 0
	}, 3*time.Second, 10*time.Millisecond, "拒绝必须投递 err_logs")
	require.NoError(t, p.errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, domain.ErrBilling, store.logs[0].ErrorType)
	require.Equal(t, "priority", store.logs[0].BillingTier)
}

// TestResponsesWSForceServiceTierCodex codex resp-ws 车道：上游首帧含强制值 +
// BillingTier 同档。
func TestResponsesWSForceServiceTierCodex(t *testing.T) {
	up, upWS := newCodexWSUpstream(t, nil, 1)
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestCodexWSProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")}, up.URL,
		&BillingHooks{
			Resolver: &fakePriceLookup{
				entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
				variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
			},
			Balances: billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil),
		}, store)
	p.auth.Upsert("ck-1", forceKeyMeta(nil, domain.ServiceTierForce{"ultrafast": {"gpt-4o"}}))

	srv := httptest.NewServer(http.HandlerFunc(p.HandleResponsesWS))
	defer srv.Close()
	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	for range 4 { // created / delta / completed / echo → 关闭
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	upWS.mu.Lock()
	require.Len(t, upWS.frames, 1)
	require.Equal(t, "ultrafast", gjson.Get(upWS.frames[0], "service_tier").String(), "codex 上游首帧必须带强制档")
	upWS.mu.Unlock()

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, "ultrafast", store.logs[0].BillingTier)
	require.Equal(t, int64(722), store.logs[0].Cost)
}

// TestPrepareWSFirstFrame 首帧唯一预处理点纯单测：applyStrip/stripTier/
// forcedTier 顺序、命中不 strip、未命中未 strip 与 wsFirstFrameForSel 逐字节一致。
func TestPrepareWSFirstFrame(t *testing.T) {
	first := []byte(`{"type":"response.create","model":"gpt-4o","service_tier":"priority","input":"hi"}`)

	// applyStrip=false：不删（codex 车道现状）。
	stNoStrip := attemptState{first: first, stripTier: true}
	got := prepareWSFirstFrame(stNoStrip, &api.Selection{}, "gpt-4o", false)
	require.Equal(t, string(first), string(got), "applyStrip=false 不删除 service_tier")

	// applyStrip=true && stripTier：删。
	got = prepareWSFirstFrame(attemptState{first: first, stripTier: true}, &api.Selection{}, "gpt-4o", true)
	require.False(t, gjson.GetBytes(got, "service_tier").Exists(), "stripTier 生效删除字段")
	require.Contains(t, string(got), `"type":"response.create"`, "其余字段原样")

	// forcedTier 覆盖已有值。
	got = prepareWSFirstFrame(attemptState{first: first, forcedTier: "ultrafast"}, &api.Selection{}, "gpt-4o", true)
	require.True(t, gjson.GetBytes(got, "service_tier").Exists(), "命中不 strip：字段保留")
	require.Equal(t, "ultrafast", gjson.GetBytes(got, "service_tier").String(), "forcedTier 覆盖客户端值")

	// forcedTier 补写缺失值。
	noTier := []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)
	got = prepareWSFirstFrame(attemptState{first: noTier, forcedTier: "flex"}, &api.Selection{}, "gpt-4o", true)
	require.Equal(t, "flex", gjson.GetBytes(got, "service_tier").String(), "forcedTier 补写缺失字段")

	// strip → force 顺序：先删后补，最终只有强制值。
	got = prepareWSFirstFrame(attemptState{first: first, stripTier: true, forcedTier: "ultrafast"}, &api.Selection{}, "gpt-4o", true)
	require.Equal(t, 1, strings.Count(string(got), "service_tier"), "strip 后补写，恰一个字段")
	require.Equal(t, "ultrafast", gjson.GetBytes(got, "service_tier").String())

	// 未命中未 strip：与 wsFirstFrameForSel 逐字节一致（模型改写语义保留）。
	mapped := prepareWSFirstFrame(attemptState{first: first}, &api.Selection{Model: "gpt-5.6"}, "gpt-4o", true)
	require.Equal(t, string(wsFirstFrameForSel(first, &api.Selection{Model: "gpt-5.6"}, "gpt-4o")), string(mapped),
		"未命中未 strip 时与 wsFirstFrameForSel 逐字节一致")
	require.Equal(t, "gpt-5.6", gjson.GetBytes(mapped, "model").String())
	require.Equal(t, "priority", gjson.GetBytes(mapped, "service_tier").String(), "未命中不注入、不 strip")
}
