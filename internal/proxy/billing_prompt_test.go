// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// 合成测试价（单位/百万 token），1h 写价独立于档位。
func promptPrices() *fakePriceLookup {
	return &fakePriceLookup{
		entries: map[string]*domain.PriceEntry{"gpt-4o": {
			Model: "gpt-4o", Mode: domain.PriceModeToken,
			InputPerM: new(int64(8e9)), OutputPerM: new(int64(40e9)),
			CacheReadPerM: new(int64(4e8)), CacheWritePerM: new(int64(10e9)), CacheWrite1hPerM: new(int64(60e9)),
		}},
		variants: map[string][]*domain.PriceVariant{"gpt-4o": {
			{Seq: 1, ServiceTier: new("priority"), CtxMin: new(int64(272000)),
				SetInputPerM: new(int64(32e9)), SetOutputPerM: new(int64(120e9)), SetCacheReadPerM: new(int64(1.6e9)), SetCacheCreationPerM: new(int64(40e9))},
			{Seq: 2, ServiceTier: new("priority"),
				SetInputPerM: new(int64(16e9)), SetOutputPerM: new(int64(80e9)), SetCacheReadPerM: new(int64(8e8)), SetCacheCreationPerM: new(int64(20e9))},
			{Seq: 3, CtxMin: new(int64(272000)),
				SetInputPerM: new(int64(16e9)), SetOutputPerM: new(int64(60e9)), SetCacheReadPerM: new(int64(8e8)), SetCacheCreationPerM: new(int64(20e9))},
		}},
	}
}

func requirePromptBill(t *testing.T, l *domain.UsageLog, u usageTuple, prices [4]int64, cost int64) {
	t.Helper()
	require.Equal(t, domain.ErrNone, l.ErrorType)
	require.Equal(t, u, usageTuple{it: l.InputTokens, ot: l.OutputTokens, cr: l.CacheReadTokens, cc: l.CacheCreationTokens, cc1h: l.CacheCreation1hTokens})
	require.Equal(t, cost, l.Cost)
	require.Equal(t, cost, l.RawCost)
	require.False(t, l.AboveHit)
	want := [5]*int64{&prices[0], &prices[1]}
	if u.cr > 0 {
		want[2] = &prices[2]
	}
	if u.cc > 0 {
		want[3] = &prices[3]
	}
	if u.cc1h > 0 {
		want[4] = new(int64(60e9))
	}
	require.Equal(t, want, [5]*int64{l.PriceInputMillis, l.PriceOutputMillis, l.PriceCacheReadMillis, l.PriceCacheCreationMillis, l.PriceCacheCreation1hMillis})
}

func TestPricingPromptTokens(t *testing.T) {
	l := &domain.UsageLog{InputTokens: 50000, CacheReadTokens: 221000, CacheCreationTokens: 1000, CacheCreation1hTokens: 500, OutputTokens: 1000, TotalTokens: 273000}
	var got int64
	require.Zero(t, testing.AllocsPerRun(1000, func() { got = pricingPromptTokens(l) }))
	require.Equal(t, int64(272000), got)

	// 两次加法均可能溢出，回绕后的正数也不能误选短档。
	huge := &domain.UsageLog{InputTokens: math.MaxInt64, CacheReadTokens: math.MaxInt64, CacheCreationTokens: 3}
	require.Equal(t, int64(math.MaxInt64), pricingPromptTokens(huge))
	huge.InputTokens, huge.CacheReadTokens = math.MaxInt64-3, 1
	require.Equal(t, int64(math.MaxInt64), pricingPromptTokens(huge))
	huge.CacheCreationTokens = 1
	require.Equal(t, int64(math.MaxInt64-1), pricingPromptTokens(huge))
}

func TestBillingPromptContext(t *testing.T) {
	base := [4]int64{8e9, 40e9, 4e8, 10e9}
	long := [4]int64{16e9, 60e9, 8e8, 20e9}
	half := []*domain.PriceVariant{{ServiceTier: new("priority"), MultBP: new(5000)}}
	fixed := []*domain.PriceVariant{{ServiceTier: new("priority"), SetInputPerM: new(int64(8e9)), SetOutputPerM: new(int64(40e9)), SetCacheReadPerM: new(int64(4e8)), SetCacheCreationPerM: new(int64(10e9))}}
	partial := []*domain.PriceVariant{{ServiceTier: new("priority"), SetInputPerM: new(int64(8e9))}}
	split := []*domain.PriceVariant{
		{Seq: 1, ServiceTier: new("priority"), CtxMax: new(int64(272000)), SetInputPerM: new(int64(4e9))},
		{Seq: 2, ServiceTier: new("priority"), CtxMin: new(int64(272000)), SetInputPerM: new(int64(12e9))},
	}
	for _, tc := range []struct {
		name, tier  string
		rules       []*domain.PriceVariant
		short, long [4]int64
		cost        [3]int64 // 271999、272000、272001
	}{
		{"base", "auto", nil, base, long, [3]int64{538_392_000, 1_056_800_000, 1_056_816_000}},
		{"regular", "priority", nil, [4]int64{16e9, 80e9, 8e8, 20e9}, [4]int64{32e9, 120e9, 1.6e9, 40e9}, [3]int64{1_076_784_000, 2_113_600_000, 2_113_632_000}},
		{"half", "priority", half, base, long, [3]int64{538_392_000, 1_056_800_000, 1_056_816_000}},
		{"fixed", "priority", fixed, base, base, [3]int64{538_392_000, 538_400_000, 538_408_000}},
		{"partial", "priority", partial, [4]int64{8e9, 80e9, 8e8, 20e9}, [4]int64{8e9, 120e9, 1.6e9, 40e9}, [3]int64{676_792_000, 913_600_000, 913_608_000}},
		{"split", "priority", split, [4]int64{4e9, 80e9, 8e8, 20e9}, [4]int64{12e9, 120e9, 1.6e9, 40e9}, [3]int64{476_796_000, 1_113_600_000, 1_113_612_000}},
	} {
		prices := promptPrices()
		if tc.rules != nil {
			prices.override = &domain.GroupPriceOverride{GroupID: 10, Model: "gpt-4o", Rules: tc.rules}
		}
		p := &Proxy{bill: &BillingHooks{Resolver: prices, Balances: billing.NewBalances(fakeBalanceLoader{}, nil)}}
		for i, gross := range []int64{271999, 272000, 272001} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, gross), func(t *testing.T) {
				var u usageTuple
				u.it, u.ot, u.cr, u.cc = chatUsageFromResponse(fmt.Appendf(nil, `{"usage":{"prompt_tokens":%d,"completion_tokens":1000,"prompt_tokens_details":{"cached_tokens":221000,"cache_write_tokens":1000}}}`, gross))
				l := p.buildLog("r", 10, 1, "alias", "gpt-4o", domain.FormatOpenAIChat, 200, domain.ErrNone, u, time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
				l.BillingTier = tc.tier
				p.applyBilling(t.Context(), l, 0, nil)
				want := tc.long
				if i == 0 {
					want = tc.short
				}
				requirePromptBill(t, l, usageTuple{it: gross - 222000, ot: 1000, cr: 221000, cc: 1000}, want, tc.cost[i])
			})
		}
	}
}

const (
	promptResponsesBody  = `{"id":"%s","status":"completed","usage":{"input_tokens":%d,"output_tokens":1000,"input_tokens_details":{"cached_tokens":221000,"cache_write_tokens":1000}}}`
	promptAnthropicCache = `"cache_read_input_tokens":221000,"cache_creation_input_tokens":1000,"cache_creation":{"ephemeral_5m_input_tokens":500,"ephemeral_1h_input_tokens":500}`
)

func TestBillingPromptContextProtocols(t *testing.T) {
	p := &Proxy{bill: &BillingHooks{Resolver: promptPrices(), Balances: billing.NewBalances(fakeBalanceLoader{}, nil)}}
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	check := func(format domain.RequestFormat, u, want usageTuple, prices [4]int64, cost int64) {
		t.Run(fmt.Sprintf("%s/net=%d", format, want.it), func(t *testing.T) {
			l := p.buildLog("r", 10, 1, "gpt-4o", "", format, 200, domain.ErrNone, u, start)
			l.BillingTier = "priority"
			p.applyBilling(t.Context(), l, 0, nil)
			requirePromptBill(t, l, want, prices, cost)
		})
	}
	short, long := [4]int64{16e9, 80e9, 8e8, 20e9}, [4]int64{32e9, 120e9, 1.6e9, 40e9}
	for _, tc := range []struct {
		gross, net                          int64
		prices                              [4]int64
		mixed, responses, anthropic, gemini int64
	}{
		{271999, 49999, short, 40e9, 1_076_784_000, 1_096_784_000, 1_057_584_000},
		{272000, 50000, long, 50e9, 2_113_600_000, 2_123_600_000, 2_075_200_000},
	} {
		var resp, gemini usageTuple
		resp.it, resp.ot, resp.cr, resp.cc = responsesUsageFromResponse(fmt.Appendf(nil, promptResponsesBody, "r", tc.gross))
		check(domain.FormatOpenAIResponses, resp, usageTuple{it: tc.net, ot: 1000, cr: 221000, cc: 1000}, tc.prices, tc.responses)
		gemini.it, gemini.ot, gemini.cr = geminiUsage(fmt.Appendf(nil, `{"candidates":[{"index":0}],"usageMetadata":{"promptTokenCount":%d,"cachedContentTokenCount":222000,"candidatesTokenCount":1000}}`, tc.gross)).tuple()
		check(domain.FormatGemini, gemini, usageTuple{it: tc.net, ot: 1000, cr: 222000}, tc.prices, tc.gemini)
		anthropic := anthropicUsageFromResponse(fmt.Appendf(nil, `{"usage":{"input_tokens":%d,"output_tokens":1000,`+promptAnthropicCache+`}}`, tc.net))
		prices := tc.prices
		prices[3] = tc.mixed
		check(domain.FormatAnthropic, anthropic, usageTuple{it: tc.net, ot: 1000, cr: 221000, cc: 1000, cc1h: 500}, prices, tc.anthropic)
	}
	for _, tc := range []struct {
		raw    string
		want   usageTuple
		prices [4]int64
		cost   int64
	}{
		{`{"usage":{"prompt_tokens":272000,"completion_tokens":1000,"prompt_tokens_details":{"cached_tokens":272000}}}`, usageTuple{cr: 272000, ot: 1000}, long, 555_200_000},
		{`{"usage":{"prompt_tokens":272000,"completion_tokens":1000}}`, usageTuple{it: 272000, ot: 1000}, long, 8_824_000_000},
		{`{"usage":{"prompt_tokens":271999,"completion_tokens":500000,"prompt_tokens_details":{"cached_tokens":221000,"cache_write_tokens":1000}}}`, usageTuple{it: 49999, cr: 221000, cc: 1000, ot: 500000}, short, 40_996_784_000},
	} {
		u, ok := chatStreamUsage([]byte(tc.raw))
		require.True(t, ok)
		check(domain.FormatOpenAIChat, u, tc.want, tc.prices, tc.cost)
	}
}

func TestBillingPromptContextSSE(t *testing.T) {
	for _, tc := range []struct {
		net    int64
		prices [4]int64
		cost   int64
	}{
		{49999, [4]int64{8e9, 40e9, 4e8, 35e9}, 563_392_000},
		{50000, [4]int64{16e9, 60e9, 8e8, 40e9}, 1_076_800_000},
	} {
		t.Run(fmt.Sprint(tc.net), func(t *testing.T) {
			up := anthropicSSEServer(t, [][2]string{
				{"message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"gpt-4o","content":[],"usage":{"input_tokens":%d,`+promptAnthropicCache+`}}}`, tc.net)},
				{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1000}}`},
				{"message_stop", `{"type":"message_stop"}`},
			})
			defer up.Close()
			store := &captureLogStore{}
			p := newConvertedTestProxyLogs(t, up.URL, []domain.RequestFormat{domain.FormatAnthropic}, []domain.ProtocolConvert{domain.ProtocolConvertChatToMess}, store, 30*time.Second)
			p.bill = &BillingHooks{Resolver: promptPrices(), Balances: billing.NewBalances(fakeBalanceLoader{}, nil)}
			require.Equal(t, 200, postAnthropicStream(t, p).Code)
			require.Equal(t, 200, postChatStream(t, p).Code)
			rows := drainLogs(t, p, store)
			require.Len(t, rows, 2)
			require.ElementsMatch(t, []domain.RequestFormat{domain.FormatAnthropic, domain.FormatOpenAIChat}, []domain.RequestFormat{rows[0].Format, rows[1].Format})
			for _, l := range rows {
				requirePromptBill(t, l, usageTuple{it: tc.net, ot: 1000, cr: 221000, cc: 1000, cc1h: 500}, tc.prices, tc.cost)
			}
		})
	}
}

func TestBillingPromptContextWSRounds(t *testing.T) {
	completed := func(id string, gross int64) string {
		return `{"type":"response.completed","response":` + fmt.Sprintf(promptResponsesBody, id, gross) + `}`
	}
	up, _ := fakeResponsesWSScript(t, string(roundWireCreated("r1")), completed("r1", 272000), string(roundWireCreated("r2")), completed("r2", 271999))
	store := &captureLogStore{}
	p, srv := wsTestProxyBilling(t, up.URL, promptPrices(), nil, store)
	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-4o","service_tier":"priority","input":"hi"}`)))
	for range 4 {
		readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	rows := drainLogs(t, p, store)
	require.Len(t, rows, 2)
	requirePromptBill(t, roundRowOf(t, rows, 1), usageTuple{it: 50000, ot: 1000, cr: 221000, cc: 1000}, [4]int64{32e9, 120e9, 1.6e9, 40e9}, 2_113_600_000)
	requirePromptBill(t, roundRowOf(t, rows, 2), usageTuple{it: 49999, ot: 1000, cr: 221000, cc: 1000}, [4]int64{16e9, 80e9, 8e8, 20e9}, 1_076_784_000)
}
