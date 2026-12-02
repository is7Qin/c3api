// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 缓存写 TTL 车道端到端（spec 2026-12-01-cache-ttl-billing §6.1 #36–#41）：
// 真实 caller 车道（原生 Anthropic / 协议转换 Anthropic target / OpenAI 零回归）
// + 有价模型（5m/1h 非对称），断言落库行的 1h token/两快照/成本。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// cacheTTLLanePrices 有价模型：input $3/M、output $15/M、cache read $0.3/M、
// 5m write $3.75/M、1h write $6/M（毫分/1M；Claude Sonnet 4.5 口径）。
func cacheTTLLanePrices() domain.ResolvedPrices {
	return domain.ResolvedPrices{
		InputPerM:        new(int64(300_000)),
		OutputPerM:       new(int64(1_500_000)),
		CacheReadPerM:    new(int64(30_000)),
		CacheWritePerM:   new(int64(375_000)),
		CacheWrite1hPerM: new(int64(600_000)),
	}
}

// attachCacheTTLBilling 给已构造的测试代理挂计费钩子（固定 ResolvedPrices
// 快照解析器）。构造助手统一传 nil 计费钩子，这里只在需要计费的用例补挂。
func attachCacheTTLBilling(t *testing.T, p *Proxy, rp domain.ResolvedPrices) {
	t.Helper()
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	p.bill = &BillingHooks{Resolver: fixedToolPrices{"gpt-4o": rp}, Balances: bal}
}

// fakeAnthropicCacheTTL 上游 Messages（流/非流式），usage 带 TTL 明细：
// input=10、output=20、cache_read=5、扁平 cache_creation=700、
// 明细 5m=200 / 1h=300。流式 delta 用**真实形态**只带扁平 total 且故意给 0——
// 1h 若被 delta 清零即回归（PR #32073 同型）。
func fakeAnthropicCacheTTL(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(404)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			fl := w.(http.Flusher)
			fmt.Fprint(w, `event: message_start`+"\n"+`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"gpt-4o","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":0,"cache_read_input_tokens":5,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}}}`+"\n\n")
			fl.Flush()
			fmt.Fprint(w, `event: content_block_delta`+"\n"+`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`+"\n\n")
			fl.Flush()
			// 真实 message_delta：只有扁平 total（这里给 0——不得清零 1h）。
			fmt.Fprint(w, `event: message_delta`+"\n"+`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":20,"cache_creation_input_tokens":0}}`+"\n\n")
			fl.Flush()
			fmt.Fprint(w, `event: message_stop`+"\n"+`data: {"type":"message_stop"}`+"\n\n")
			fl.Flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": body["model"],
			"content": []any{map[string]any{"type": "text", "text": "hi"}},
			"usage": map[string]any{
				"input_tokens": 10, "output_tokens": 20, "cache_read_input_tokens": 5,
				"cache_creation_input_tokens": 700,
				"cache_creation":              map[string]any{"ephemeral_5m_input_tokens": 200, "ephemeral_1h_input_tokens": 300},
			},
		})
	}))
}

// assertCacheTTLLaneRow 落库行断言（成功路径）：token 明细 + 快照 + 成本。
// 期望成本（毫分）：(10×300000 + 20×1500000 + 5×30000 + 400×375000 + 300×600000
// + 5e5)/1e6 = 363；混合均价 (400×375000 + 300×600000 + 350)/700 = 471429。
func assertCacheTTLLaneRow(t *testing.T, l *domain.UsageLog) {
	t.Helper()
	require.Equal(t, domain.ErrNone, l.ErrorType)
	require.Equal(t, int64(10), l.InputTokens)
	require.Equal(t, int64(20), l.OutputTokens)
	require.Equal(t, int64(5), l.CacheReadTokens)
	require.Equal(t, int64(700), l.CacheCreationTokens, "扁平 total")
	require.Equal(t, int64(300), l.CacheCreation1hTokens, "1h 明细（delta 帧 0 不得清零）")
	require.NotNil(t, l.PriceCacheCreationMillis)
	require.Equal(t, int64(471_429), *l.PriceCacheCreationMillis, "混合生效均价")
	require.NotNil(t, l.PriceCacheCreation1hMillis)
	require.Equal(t, int64(600_000), *l.PriceCacheCreation1hMillis, "1h 审计价（未打折）")
	require.Equal(t, int64(363), l.Cost, "5m/1h 分价成本（末次一次取整）")
	require.Equal(t, int64(363), l.RawCost, "倍率 ×1 → raw == cost")
}

// #36 原生 Anthropic 流式：行 cost 含 1h 价、两 token/两快照正确。
func TestProxyAnthropicCacheTTLStream(t *testing.T) {
	up := fakeAnthropicCacheTTL(t)
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyFormatLogs(t, up.URL, domain.FormatAnthropic, store)
	attachCacheTTLBilling(t, p, cacheTTLLanePrices())

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"gpt-4o","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleAnthropic(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	assertCacheTTLLaneRow(t, store.logs[0])
}

// #37 原生 Anthropic 非流式。
func TestProxyAnthropicCacheTTLNonStream(t *testing.T) {
	up := fakeAnthropicCacheTTL(t)
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyFormatLogs(t, up.URL, domain.FormatAnthropic, store)
	attachCacheTTLBilling(t, p, cacheTTLLanePrices())

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"gpt-4o","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleAnthropic(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	assertCacheTTLLaneRow(t, store.logs[0])
}

// #38 断流/中止出口仍带 1h（失败/中止与成功共用同一状态，出口 finalize 一次）。
func TestProxyAnthropicCacheTTLStreamAbort(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		fmt.Fprint(w, `event: message_start`+"\n"+`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"gpt-4o","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":0,"cache_read_input_tokens":5,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}}}`+"\n\n")
		fl.Flush()
		<-r.Context().Done() // 首帧后停滞 → 网关 UpstreamStreamTimeout 中止（缺 delta）
	}))
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyFormatLogs(t, up.URL, domain.FormatAnthropic, store)
	p.cfg.UpstreamStreamTimeout = 100 * time.Millisecond // 停滞 100ms 触发网关流超时
	attachCacheTTLBilling(t, p, cacheTTLLanePrices())

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"gpt-4o","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleAnthropic(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "流已开始 → 200 已写出")

	p.sched.FlushRules()
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	l := store.logs[0]
	require.Equal(t, domain.ErrTimeout, l.ErrorType, "停滞超时")
	require.Equal(t, int64(700), l.CacheCreationTokens, "中止前已收 message_start 的扁平 total 不丢")
	require.Equal(t, int64(300), l.CacheCreation1hTokens, "中止出口 finalize 仍带 1h")
	require.Equal(t, int64(10), l.InputTokens)
	require.Zero(t, l.OutputTokens, "缺 delta → ot 0")
	require.NotNil(t, l.PriceCacheCreation1hMillis)
	require.Equal(t, int64(600_000), *l.PriceCacheCreation1hMillis)
	// 成本只含已见用量：(10×300000 + 5×30000 + 400×375000 + 300×600000 + 5e5)/1e6 = 333。
	require.Equal(t, int64(333), l.Cost)
}

// #39 协议转换（chat → Anthropic target）流式：与原生车道同源采集。
func TestProxyConvertedAnthropicCacheTTLStream(t *testing.T) {
	up := fakeAnthropicCacheTTL(t)
	defer up.Close()
	store := &captureLogStore{}
	p := newConvertedTestProxyLogs(t, up.URL, []domain.RequestFormat{domain.FormatAnthropic},
		[]domain.ProtocolConvert{domain.ProtocolConvertChatToMess}, store, 30*time.Second)
	attachCacheTTLBilling(t, p, cacheTTLLanePrices())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	assertCacheTTLLaneRow(t, store.logs[0])
}

// #40 协议转换（chat → Anthropic target）非流式。
func TestProxyConvertedAnthropicCacheTTLNonStream(t *testing.T) {
	up := fakeAnthropicCacheTTL(t)
	defer up.Close()
	store := &captureLogStore{}
	p := newConvertedTestProxyLogs(t, up.URL, []domain.RequestFormat{domain.FormatAnthropic},
		[]domain.ProtocolConvert{domain.ProtocolConvertChatToMess}, store, 30*time.Second)
	attachCacheTTLBilling(t, p, cacheTTLLanePrices())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	assertCacheTTLLaneRow(t, store.logs[0])
}

// #41 OpenAI 车道零回归：responses/chat 的 1h 恒 0、成本与 BASE 金标准逐值相等；
// images 车道构造形态（ii/io）同样 1h=0。
func TestProxyOpenAICacheTTLZero(t *testing.T) {
	// 1h 价存在也不得被非 Anthropic 车道使用（responses/chat 无 TTL 采集）。
	// responses 非流式：input 3 → it=2（cached 1 归一）、output 5；BASE 成本
	// (2×1e7 + 5×2e7 + 1×30000 + 5e5)/1e6 = 120。
	upR := fakeResponsesOutcome(t, "")
	defer upR.Close()
	storeR := &captureLogStore{}
	pR := newTestProxyResponses(t, upR.URL, 1, storeR)
	attachCacheTTLBilling(t, pR, domain.ResolvedPrices{
		InputPerM: new(int64(1e7)), OutputPerM: new(int64(2e7)),
		CacheReadPerM: new(int64(30000)), CacheWritePerM: new(int64(375000)),
		CacheWrite1hPerM: new(int64(600000)),
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-4o","input":"hi"}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	pR.HandleResponses(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	require.NoError(t, pR.rec.Close(context.Background()))
	storeR.mu.Lock()
	require.Len(t, storeR.logs, 1)
	lgR := storeR.logs[0]
	storeR.mu.Unlock()
	require.Zero(t, lgR.CacheCreation1hTokens, "responses 车道 1h 恒 0")
	require.Nil(t, lgR.PriceCacheCreation1hMillis, "responses 车道无 1h 用量 → 快照 NULL")
	require.Equal(t, int64(120), lgR.Cost, "responses BASE 金标准逐值不变")

	// chat 非流式：usage 3/5 → BASE 成本 (3×1e7 + 5×2e7 + 5e5)/1e6 = 130。
	upC := fakeOpenAI(t, "")
	defer upC.Close()
	storeC := &captureLogStore{}
	pC := newTestProxyTimeoutLogs(t, upC.URL, 1, storeC)
	attachCacheTTLBilling(t, pC, domain.ResolvedPrices{
		InputPerM: new(int64(1e7)), OutputPerM: new(int64(2e7)),
		CacheWritePerM: new(int64(375000)), CacheWrite1hPerM: new(int64(600000)),
	})
	reqC := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	reqC.Header.Set("Authorization", "Bearer ck-1")
	recC := httptest.NewRecorder()
	pC.HandleChat(recC, reqC)
	require.Equal(t, http.StatusOK, recC.Code, "body=%s", recC.Body.String())
	require.NoError(t, pC.rec.Close(context.Background()))
	storeC.mu.Lock()
	require.Len(t, storeC.logs, 1)
	lgC := storeC.logs[0]
	storeC.mu.Unlock()
	require.Zero(t, lgC.CacheCreation1hTokens, "chat 车道 1h 恒 0")
	require.Nil(t, lgC.PriceCacheCreation1hMillis)
	require.Equal(t, int64(130), lgC.Cost, "chat BASE 金标准逐值不变")

	// images 车道构造形态（caller_images/caller_images_stream 的 usageTuple 只有
	// ii/io/tt/calls）→ buildLog 的新列恒 0。
	l := (&Proxy{}).buildLog("img", 1, 2, "gpt-image-1", "", domain.FormatOpenAIImages, 200, domain.ErrNone,
		usageTuple{ii: 2, io: 3, tt: 5, calls: 1}, time.Now())
	require.Zero(t, l.CacheCreation1hTokens, "images 车道 1h 恒 0")
	require.Zero(t, l.CacheCreationTokens)
}
