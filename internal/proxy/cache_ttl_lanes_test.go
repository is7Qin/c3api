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
	// ii/io/calls）→ buildLog 的新列恒 0。
	l := (&Proxy{}).buildLog("img", 1, 2, "gpt-image-1", "", domain.FormatOpenAIImages, 200, domain.ErrNone,
		usageTuple{ii: 2, io: 3, calls: 1}, time.Now())
	require.Zero(t, l.CacheCreation1hTokens, "images 车道 1h 恒 0")
	require.Zero(t, l.CacheCreationTokens)
}

// anthropicSSEServer 极简 Anthropic SSE 上游：按给定的 data 行序列写出（每帧
// event: <type>\ndata: <data>\n\n）。用于 lane 级 ot 语义回归（#26）。
func anthropicSSEServer(t *testing.T, events [][2]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		for _, ev := range events {
			fmt.Fprint(w, "event: "+ev[0]+"\n"+`data: `+ev[1]+"\n\n")
			fl.Flush()
		}
	}))
}

// runAnthropicTTLLane 跑一次原生 Anthropic 流式请求并返回落库行（#26 两测试共用）。
func runAnthropicTTLLane(t *testing.T, upURL string) *domain.UsageLog {
	t.Helper()
	store := &captureLogStore{}
	p := newTestProxyFormatLogs(t, upURL, domain.FormatAnthropic, store)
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
	return store.logs[0]
}

// message_delta 的净输入和缓存读逐字段取最后一次有效值，完整输入 715 恰好进入长档。
func TestProxyAnthropicLateInput(t *testing.T) {
	const (
		net      = `"input_tokens":10,`
		read     = `"cache_read_input_tokens":5,`
		both     = net + read
		tenZero  = net + `"cache_read_input_tokens":0,`
		fiveFive = `"input_tokens":5,` + read
		zero     = `"input_tokens":0,"cache_read_input_tokens":0,`
	)
	// 普通写 400、1h 写 300；第四列为混合均价，1h 仍按 60e9 单独计费。
	short := [4]int64{8e9, 40e9, 4e8, 31_428_571_429}
	long := [4]int64{16e9, 60e9, 8e8, 37_142_857_143}
	for _, lane := range []struct {
		format domain.RequestFormat
		post   func(*testing.T, *Proxy) *httptest.ResponseRecorder
	}{
		{domain.FormatAnthropic, postAnthropicStream},
		{domain.FormatOpenAIChat, postChatStream},
	} {
		for _, tc := range []struct {
			name, start    string
			deltas         []string
			it, cr, prompt int64
			rates          [4]int64
			cost           int64
		}{
			{"late pair", zero, []string{both}, 10, 5, 715, long, 27_364_000},
			{"repeated pair", "", []string{both, both}, 10, 5, 715, long, 27_364_000},
			{"late input", zero, []string{net}, 10, 0, 710, short, 22_880_000},
			{"late read", zero, []string{read}, 0, 5, 705, short, 22_802_000},
			{"correct after reset", both, []string{zero, "", `"input_tokens":11,"cache_read_input_tokens":6,`}, 11, 6, 717, long, 27_380_800},
			{"reduce input", both, []string{fiveFive}, 5, 5, 710, short, 22_842_000},
			{"shift to input", fiveFive, []string{tenZero}, 10, 0, 710, short, 22_880_000},
			{"shift to read", net, []string{fiveFive}, 5, 5, 710, short, 22_842_000},
			{"all read", net, []string{`"input_tokens":0,"cache_read_input_tokens":10,`}, 0, 10, 710, short, 22_804_000},
			{"fill read", net, []string{both}, 10, 5, 715, long, 27_364_000},
			{"fill input", read, []string{both}, 10, 5, 715, long, 27_364_000},
			{"only read", net, []string{read}, 10, 5, 715, long, 27_364_000},
			{"replace zero read", tenZero, []string{read}, 10, 5, 715, long, 27_364_000},
			{"only input", read, []string{net}, 10, 5, 715, long, 27_364_000},
			{"raise read", read, []string{net + `"cache_read_input_tokens":6,`}, 10, 6, 716, long, 27_364_800},
			{"clear both", both, []string{zero}, 0, 0, 700, short, 22_800_000},
			{"clear input", both, []string{fiveFive, `"cache_read_input_tokens":8,`, `"input_tokens":0,`, `"cache_read_input_tokens":null,`}, 0, 8, 708, short, 22_803_200},
			{"clear read", both, []string{`"cache_read_input_tokens":0,`, ""}, 10, 0, 710, short, 22_880_000},
			{"up one", `"input_tokens":9,` + read, []string{net}, 10, 5, 715, long, 27_364_000},
			{"down one", both, []string{`"input_tokens":9,`}, 9, 5, 714, short, 22_874_000},
			{"negative input", zero, []string{`"input_tokens":-1,` + read}, 0, 5, 705, short, 22_802_000},
			{"quoted read", both, []string{`"input_tokens":-1,"cache_read_input_tokens":"4",`}, 10, 4, 714, short, 22_881_600},
			{"quoted input", both, []string{`"input_tokens":"9","cache_read_input_tokens":-1,`}, 9, 5, 714, short, 22_874_000},
			{"null and omitted", both, []string{`"input_tokens":null,"cache_read_input_tokens":null,`, ""}, 10, 5, 715, long, 27_364_000},
			{"invalid numbers", both, []string{`"input_tokens":1.5,"cache_read_input_tokens":1e3,`, `"input_tokens":9223372036854775808,"cache_read_input_tokens":"bad",`}, 10, 5, 715, long, 27_364_000},
			{"first key wins", both, []string{`"input_tokens":null,"input_tokens":0,"cache_read_input_tokens":4,` + read}, 10, 4, 714, short, 22_881_600},
		} {
			t.Run(string(lane.format)+"/"+tc.name, func(t *testing.T) {
				events := [][2]string{
					{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"gpt-4o","content":[],"usage":{` + tc.start + `"output_tokens":0,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}}}`},
					{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`},
				}
				for _, delta := range tc.deltas {
					events = append(events, [2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{` + delta + `"output_tokens":20,"cache_creation_input_tokens":0}}`})
				}
				events = append(events, [2]string{"message_stop", `{"type":"message_stop"}`})
				up := anthropicSSEServer(t, events)
				defer up.Close()
				store := &captureLogStore{}
				p := newConvertedTestProxyLogs(t, up.URL, []domain.RequestFormat{domain.FormatAnthropic}, []domain.ProtocolConvert{domain.ProtocolConvertChatToMess}, store, 30*time.Second)
				prices := promptPrices()
				for _, v := range prices.variants["gpt-4o"] {
					if v.CtxMin != nil {
						*v.CtxMin = 715
					}
				}
				p.bill = &BillingHooks{Resolver: prices, Balances: billing.NewBalances(fakeBalanceLoader{}, nil)}
				var flow flowCapture
				p.pipelineFlowAppend = flow.append
				rec := lane.post(t, p)
				require.Equal(t, http.StatusOK, rec.Code)
				rows := drainLogs(t, p, store)
				require.Len(t, rows, 1)
				require.Equal(t, lane.format, rows[0].Format)
				require.Equal(t, 2, prices.call, "一次预检、一次结算")
				require.Equal(t, tc.prompt, pricingPromptTokens(rows[0]))
				require.Equal(t, tc.prompt+20, rows[0].TotalTokens)
				requirePromptBill(t, rows[0], usageTuple{it: tc.it, cr: tc.cr, ot: 20, cc: 700, cc1h: 300}, tc.rates, tc.cost)
				outcomes := flow.snapshot()
				require.Len(t, outcomes, 1)
				require.Equal(t, AttemptUsage{InputTokens: tc.it, CacheReadTokens: tc.cr, OutputTokens: 20, CacheCreationTokens: 700, CacheCreation1hTokens: 300}, outcomes[0].Usage)
				if lane.format == domain.FormatOpenAIChat {
					requireChatReceipt(t, rec.Body.String(), tc.prompt, 20, tc.cr, 700)
				}
			})
		}
	}
}

func requireChatReceipt(t *testing.T, body string, prompt, output, read, write int64) {
	t.Helper()
	frames := sseFrames(t, body)
	require.Len(t, frames, 4, "角色、正文、结束原因、用量各一帧")
	require.Equal(t, "assistant", frames[0].Get("choices.0.delta.role").String())
	require.Equal(t, "hi", frames[1].Get("choices.0.delta.content").String())
	require.Equal(t, "stop", frames[2].Get("choices.0.finish_reason").String())
	require.False(t, frames[2].Get("usage").Exists())
	require.Equal(t, "[]", frames[3].Get("choices").Raw)
	u := frames[3].Get("usage")
	require.Equal(t, prompt, u.Get("prompt_tokens").Int())
	require.Equal(t, output, u.Get("completion_tokens").Int())
	require.Equal(t, prompt+output, u.Get("total_tokens").Int())
	details := u.Get("prompt_tokens_details")
	require.Equal(t, write+read > 0, details.Exists())
	require.Equal(t, write+read > 0, details.Get("cached_tokens").Exists())
	require.Equal(t, read, details.Get("cached_tokens").Int())
	require.Equal(t, write > 0, details.Get("cache_write_tokens").Exists())
	require.Equal(t, write, details.Get("cache_write_tokens").Int())
	require.Equal(t, 1, strings.Count(body, "data: [DONE]"))
	require.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"))
}

// 同一条 Messages 源流：三种客户端票据、用量观察、落账和实际选档必须同源。
func TestConvertedMessReceipt(t *testing.T) {
	const (
		short = `"input_tokens":271999`
		long  = `"input_tokens":272000`
		ttl   = `"input_tokens":271300,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}`
		first = `data: {"type":"message_delta","delta":{"stop_reason":null},"usage":{"output_tokens":1000}}` + "\n\n"
		up    = `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":272000,"output_tokens":1000}}` + "\n\n"
		down  = `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":271999,"output_tokens":1000}}` + "\n\n"
		flat  = `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"cache_creation_input_tokens":0,"output_tokens":1000}}` + "\n\n"
		null  = `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":null,"cache_read_input_tokens":null,"output_tokens":1000}}` + "\n\n"
		stop  = `data: {"type":"message_stop"}` + "\n\n"
		fail  = `data: {"type":"error","error":{"type":"api_error","message":"synthetic"}}` + "\n\n"
	)
	shortUsage := AttemptUsage{InputTokens: 271999, OutputTokens: 1000}
	longUsage := AttemptUsage{InputTokens: 272000, OutputTokens: 1000}
	ttlUsage := AttemptUsage{InputTokens: 271300, OutputTokens: 1000, CacheCreationTokens: 700, CacheCreation1hTokens: 300}
	for _, dir := range []domain.ProtocolConvert{domain.ProtocolConvertChatToMess, domain.ProtocolConvertRespToMess, domain.ProtocolConvertGeminiToMess} {
		malformed := "event: message_stop\ndata: {\n\nevent: error\ndata: {\n\n"
		if dir != domain.ProtocolConvertGeminiToMess { // Gemini 对可解码的 error 事件一律收尾。
			malformed += `data: {"type":"error","error":null}` + "\n\n"
		}
		for _, tc := range []struct {
			name, start, tail string
			usage             AttemptUsage
			prompt, cost      int64
		}{
			{"up", short, first + up + stop, longUsage, 272000, 4_412_000_000},
			{"down EOF", long, first + down, shortUsage, 271999, 2_215_992_000},
			{"late garbage", short, up + stop + down + stop, longUsage, 272000, 4_412_000_000},
			{"malformed", short, first + malformed + up + stop, longUsage, 272000, 4_412_000_000},
			{"TTL", ttl, flat + stop, ttlUsage, 272000, 4_426_800_000},
			{"TTL EOF", ttl, flat, ttlUsage, 272000, 4_426_800_000},
			{"error", ttl, flat + fail, ttlUsage, 272000, 4_426_800_000},
			{"null", short + `,"cache_read_input_tokens":1`, null + stop, AttemptUsage{InputTokens: 271999, CacheReadTokens: 1, OutputTokens: 1000}, 272000, 4_411_984_800},
			{"clear output", long, first + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}` + "\n\n" + stop, AttemptUsage{InputTokens: 272000}, 272000, 4_352_000_000},
		} {
			t.Run(string(dir)+"/"+tc.name, func(t *testing.T) {
				srv := rawSSEUpstream(t,
					`data: {"type":"message_start","message":{"id":"m","model":"gpt-4o","usage":{`+tc.start+`}}}`+"\n\n",
					`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`+"\n\n", tc.tail)
				store := &captureLogStore{}
				p := newConvertedTestProxyLogs(t, srv.URL, []domain.RequestFormat{domain.FormatAnthropic}, []domain.ProtocolConvert{dir}, store, 30*time.Second)
				prices := promptPrices()
				p.bill = &BillingHooks{Resolver: prices, Balances: billing.NewBalances(fakeBalanceLoader{}, nil)}
				var flow flowCapture
				p.pipelineFlowAppend = flow.append
				var rec *httptest.ResponseRecorder
				switch dir.Client() {
				case domain.FormatOpenAIChat:
					rec = postChatStream(t, p)
				case domain.FormatOpenAIResponses:
					rec = postResponsesStream(t, p)
				case domain.FormatGemini:
					rec = httptest.NewRecorder()
					AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gpt-4o:streamGenerateContent?alt=sse", geminiBody))
				}
				body := rec.Body.String()
				require.Equal(t, http.StatusOK, rec.Code, body)
				rows := drainLogs(t, p, store)
				require.Len(t, rows, 1)
				l := rows[0]
				require.Equal(t, domain.ErrNone, l.ErrorType)
				require.Equal(t, tc.usage, AttemptUsage{InputTokens: l.InputTokens, OutputTokens: l.OutputTokens, CacheReadTokens: l.CacheReadTokens, CacheCreationTokens: l.CacheCreationTokens, CacheCreation1hTokens: l.CacheCreation1hTokens})
				require.Equal(t, tc.prompt+tc.usage.OutputTokens, l.TotalTokens)
				require.Equal(t, tc.cost, l.Cost)
				require.Equal(t, tc.cost, l.RawCost)
				require.Equal(t, 2, prices.call, "一次预检、一次结算")
				outcomes := flow.snapshot()
				require.Len(t, outcomes, 1)
				require.Equal(t, tc.usage, outcomes[0].Usage)

				failed := tc.name == "error"
				switch dir.Client() {
				case domain.FormatOpenAIChat:
					if failed {
						require.Equal(t, 1, strings.Count(body, `data: {"error":{"message":"synthetic"}}`))
						require.NotContains(t, body, `"choices":[]`)
						require.NotContains(t, body, "[DONE]")
						return
					}
					requireChatReceipt(t, body, tc.prompt, tc.usage.OutputTokens, tc.usage.CacheReadTokens, tc.usage.CacheCreationTokens)
				case domain.FormatOpenAIResponses:
					terminal := "response.completed"
					if failed {
						terminal = "response.failed"
					}
					require.Equal(t, 1, strings.Count(body, "event: response.completed")+strings.Count(body, "event: response.failed"))
					u := frameOfType(t, sseFrames(t, body), terminal).Get("response.usage")
					require.Equal(t, tc.prompt, u.Get("input_tokens").Int())
					require.Equal(t, tc.usage.OutputTokens, u.Get("output_tokens").Int())
					require.Equal(t, l.TotalTokens, u.Get("total_tokens").Int())
					require.Equal(t, tc.usage.CacheCreationTokens, u.Get("input_tokens_details.cache_write_tokens").Int())
					require.Equal(t, tc.usage.CacheReadTokens, u.Get("input_tokens_details.cached_tokens").Int())
				case domain.FormatGemini:
					if failed {
						require.Contains(t, body, `"text":"hi"`)
						require.NotContains(t, body, `"finishReason"`)
						require.NotContains(t, body, `"usageMetadata"`)
						return
					}
					frames := sseFrames(t, body)
					require.Len(t, frames, 2)
					require.Equal(t, "STOP", frames[1].Get("candidates.0.finishReason").String())
					u := frames[1].Get("usageMetadata")
					require.Equal(t, tc.prompt, u.Get("promptTokenCount").Int())
					require.Equal(t, tc.usage.OutputTokens, u.Get("candidatesTokenCount").Int())
					require.Equal(t, l.TotalTokens, u.Get("totalTokenCount").Int())
					require.Equal(t, tc.usage.CacheReadTokens > 0, u.Get("cachedContentTokenCount").Exists())
					require.Equal(t, tc.usage.CacheReadTokens, u.Get("cachedContentTokenCount").Int())
				}
			})
		}
	}
}

func TestAnthropicLateInputZeroAlloc(t *testing.T) {
	delta := []byte(`{"type":"message_delta","usage":{"input_tokens":10,"cache_read_input_tokens":5}}`)
	var it, cr int64
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		f, _ := scanAnthropicUsageFrame(delta, false)
		it, cr = f.completeInput(5, 6)
	}))
	require.Equal(t, int64(10), it)
	require.Equal(t, int64(5), cr)
}

// lane ot：message_start 的 output_tokens **不得泄漏**到出口——
// start 车道只取 it/cr（ot 只来自 message_delta）。变异「start 补 ot=f.ot」会红。
func TestProxyAnthropicStartOutputNotLeaked(t *testing.T) {
	// §PERF6.1 #26
	up := anthropicSSEServer(t, [][2]string{
		{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"gpt-4o","content":[],"usage":{"input_tokens":10,"output_tokens":99,"cache_read_input_tokens":5,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}}}`},
		{"message_stop", `{"type":"message_stop"}`},
	})
	defer up.Close()
	l := runAnthropicTTLLane(t, up.URL)
	require.Zero(t, l.OutputTokens, "start 帧的 output_tokens 不得泄漏（ot 只来自 delta）")
	require.Equal(t, int64(10), l.InputTokens)
	require.Equal(t, int64(700), l.CacheCreationTokens)
	require.Equal(t, int64(300), l.CacheCreation1hTokens, "1h 明细照常采集")
}

// lane ot：缺 usage 的 message_delta 帧把 ot 归零（§4.5 先置 0 再
// 覆盖）——上一帧 delta 的 20 不得残留。变异「删 lane ot=0」会红。
func TestProxyAnthropicDeltaMissingUsageZerosOutput(t *testing.T) {
	// §PERF6.1 #26
	up := anthropicSSEServer(t, [][2]string{
		{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"gpt-4o","content":[],"usage":{"input_tokens":10,"output_tokens":0,"cache_read_input_tokens":5,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}}}`},
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":null},"usage":{"output_tokens":20}}`},
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`},
		{"message_stop", `{"type":"message_stop"}`},
	})
	defer up.Close()
	l := runAnthropicTTLLane(t, up.URL)
	require.Zero(t, l.OutputTokens, "缺 usage 的 delta 帧必须把 ot 归零（不继承上一帧）")
	require.Equal(t, int64(10), l.InputTokens)
	require.Equal(t, int64(300), l.CacheCreation1hTokens, "cache 状态跨帧不受影响")
}
