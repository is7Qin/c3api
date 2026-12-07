// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 总 token 单点合成（spec 2026-12-07-stats-cache-accounting §2 / §8 A2/A3/A11）：
//
//	usage_logs.total_tokens = buildLog 的 (it + ii) + cr + cc + (ot + io)
//	                        = gross 输入（净输入 + 缓存读 + 缓存写）+ 输出
//
// 三条用例分别钉住：算式含 cc（A2 定点）、anthropic native 车道的 message_start
// 缓存分量真的进 total（A3，旧实现 97.2% 行满足不了该等式）、以及上游下发的
// `total_tokens` 不再有承载面（A11 车道级——usageTuple 已无该字段）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestBuildLogTotalIsComponentSum A2：buildLog 是 TotalTokens 的**唯一**计算点。
//
// 两行定点值刻意让每个分量都非 0——cc=0 的用例对「漏 cache_creation」没有鉴别
// 力，因此第一行取生产实测量级（缓存读远大于净输入），第二行取小整数便于
// 人工复核。
func TestBuildLogTotalIsComponentSum(t *testing.T) {
	p := &Proxy{}
	start := time.Now()

	// 生产形态（anthropic facade 24h 样本量级）：任何分量漏计都会改变期望值。
	l := p.buildLog("req-total-1", 1, 2, "claude-x", "", domain.FormatAnthropic, 200, domain.ErrNone,
		usageTuple{it: 389, cr: 136704, cc: 417, ot: 79}, start)
	require.Equal(t, int64(137589), l.TotalTokens, "389 + 136704 + 417 + 79")
	require.Equal(t, int64(389), l.InputTokens, "InputTokens 仍为净额（不含缓存读/写）")
	require.Equal(t, int64(79), l.OutputTokens)

	// 小整数定点：4 个分量各自独立可见。
	l = p.buildLog("req-total-2", 1, 2, "m", "", domain.FormatOpenAIChat, 200, domain.ErrNone,
		usageTuple{it: 10, cr: 20, cc: 30, ot: 5}, start)
	require.Equal(t, int64(65), l.TotalTokens, "10 + 20 + 30 + 5")
}

// TestAnthropicUsageTotalGross A3：anthropic native 车道（流式/非流式同源）——
// message_start 的 cache_read_input_tokens + cache_creation_input_tokens 必须
// 进 total。
//
// fixture fakeAnthropicCacheTTL：it=10、cr=5、cc=700（扁平 cache_creation 大于
// 明细和 500）、ot=20 ⇒ total = 10 + 5 + 700 + 20 = 735。旧口径（it+ot = 30）
// 会把整段缓存读/写丢出 total——生产实测 97.2% 的 anthropic 行由此失真。
func TestAnthropicUsageTotalGross(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"非流式", `{"model":"gpt-4o","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`},
		{"流式", `{"model":"gpt-4o","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := fakeAnthropicCacheTTL(t)
			defer up.Close()
			store := &captureLogStore{}
			p := newTestProxyFormatLogs(t, up.URL, domain.FormatAnthropic, store)

			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer ck-1")
			rec := httptest.NewRecorder()
			p.HandleAnthropic(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

			require.NoError(t, p.rec.Close(context.Background()))
			store.mu.Lock()
			defer store.mu.Unlock()
			require.Len(t, store.logs, 1)
			l := store.logs[0]
			require.Equal(t, int64(10), l.InputTokens, "InputTokens 是净额（Anthropic 语义：cache_read ∉ input_tokens）")
			require.Equal(t, int64(5), l.CacheReadTokens)
			require.Equal(t, int64(700), l.CacheCreationTokens, "扁平 total 大于明细和 → 取扁平")
			require.Equal(t, int64(20), l.OutputTokens)
			require.Equal(t, int64(735), l.TotalTokens, "= 10 + 5 + 700 + 20（gross 输入 + 输出）")
		})
	}
}

// TestUpstreamTotalIsNotPassedThrough A11（车道级）：上游下发的 `total_tokens`
// 不再落库。
//
// fake 上游故意给 `total_tokens: 9999`——既不等于 gross+out 的 30，也不等于
// 把 cr/cc 双计得到的 35；断言拆成四条分量 + total，任一口径写错都会红：
// 保留透传 ⇒ 9999；把 net 当 gross 相加 ⇒ 28；cr/cc 双计 ⇒ 35。
func TestUpstreamTotalIsNotPassedThrough(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-1", "object": "chat.completion", "model": "gpt-4o",
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": "hi"},
			}},
			"usage": map[string]any{
				"prompt_tokens": 10, "completion_tokens": 20, "total_tokens": 9999,
				"prompt_tokens_details": map[string]any{"cached_tokens": 3, "cache_write_tokens": 2},
			},
		})
	}))
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyFormatLogs(t, up.URL, domain.FormatOpenAIChat, store)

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
	l := store.logs[0]
	require.Equal(t, int64(5), l.InputTokens, "净额 = prompt 10 − cached 3 − cache_write 2")
	require.Equal(t, int64(3), l.CacheReadTokens)
	require.Equal(t, int64(2), l.CacheCreationTokens)
	require.Equal(t, int64(20), l.OutputTokens)
	require.Equal(t, int64(30), l.TotalTokens, "= 5 + 3 + 2 + 20（不是上游 9999，也不是双计的 35）")
}

// —— 负缓存计数归一（spec 2026-12-07-stats-cache-backlog §8 A3/A4/A5） ——

// TestUpstreamNegativeCacheTokensAreClamped A3（**responses 车道**）：上游下发负的
// cached_tokens / cache_write_tokens ⇒ 落库的缓存列是 0，total 仍是 gross 输入 +
// 输出。
//
// 修复前这一行照落但列是负的（cr=-3、cc=-9 ⇒ total = 10 − 3 − 9 + 20 = 18）：
// responses 非流式的负缓存值不会丢行，只会写出脏列。钳后 cr=cc=0 ⇒ total = 30。
// 恒等式由**返回行字段**推导（不是重算字面量），任一处改写都会红。
func TestUpstreamNegativeCacheTokensAreClamped(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "resp_neg", "object": "response", "model": "gpt-4o", "status": "completed", "output": []any{},
			"usage": map[string]any{
				"input_tokens": 10, "output_tokens": 20, "total_tokens": 30,
				"input_tokens_details": map[string]any{"cached_tokens": -3, "cache_write_tokens": -9},
			},
		})
	}))
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyFormatLogs(t, up.URL, domain.FormatOpenAIResponses, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-4o","input":"hi"}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleResponses(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1, "responses 车道恰好 1 行")
	l := store.logs[0]
	require.Equal(t, int64(10), l.InputTokens, "净额 = input 10 − 0 − 0（负缓存值不反向放大净输入）")
	require.Zero(t, l.CacheReadTokens, "负 cached_tokens 在解析处归一为 0")
	require.Zero(t, l.CacheCreationTokens, "负 cache_write_tokens 在解析处归一为 0")
	require.Equal(t, int64(20), l.OutputTokens)
	require.Equal(t, int64(30), l.TotalTokens, "= 10 + 0 + 0 + 20（gross 输入 + 输出；修复前为 18）")
	require.Equal(t, l.TotalTokens, l.InputTokens+l.CacheReadTokens+l.CacheCreationTokens+l.OutputTokens,
		"恒等式由返回行字段推导")
}

// TestChatLaneNegativeCacheTokensStillLogs A4（**chat 车道**，C1 的回归锚点）：
// 同一组负缓存值不再让整行消失。
//
// 机制：`AttemptOutcome.Validate()` 要求 token 分量 ≥0，而
// `reportChatOutcome`（caller_chat_outcome.go）在 `buildLog` **之前**就
// `return err` ⇒ 修复前该请求 `rows == 0`（实测）。归一挪到解析处后
// `AttemptUsage.CacheReadTokens/CacheCreationTokens` 已非负，行照落。
// 变异（还原任一读点的钳制）⇒ `rows == 0` 红。
func TestChatLaneNegativeCacheTokensStillLogs(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-neg", "object": "chat.completion", "model": "gpt-4o",
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": "hi"},
			}},
			"usage": map[string]any{
				"prompt_tokens": 10, "completion_tokens": 20, "total_tokens": 30,
				"prompt_tokens_details": map[string]any{"cached_tokens": -3, "cache_write_tokens": -9},
			},
		})
	}))
	defer up.Close()
	store := &captureLogStore{}
	p := newTestProxyFormatLogs(t, up.URL, domain.FormatOpenAIChat, store)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1, "负缓存值不得再让 chat 车道整行不落（修复前 rows=0）")
	l := store.logs[0]
	require.Equal(t, int64(10), l.InputTokens, "行确实带着解析结果落库（不是零值占位）")
	require.Zero(t, l.CacheReadTokens, "负 cached_tokens 在解析处归一为 0")
	require.Zero(t, l.CacheCreationTokens, "负 cache_write_tokens 在解析处归一为 0")
	require.Equal(t, int64(20), l.OutputTokens)
}

// TestBuildLogAllocs A5：`buildLog` 仍只分配返回的 `*domain.UsageLog`（1 alloc）。
//
// `u` 传值（GC 削减 指针逃逸）是既有优化，不能因为任何改动多出第二次分配；本门
// 钉住「合成点没有引入装箱/中间对象」。
//
// 变异处方：在合成点引入**一次真实堆分配**（例如 `RequestID: strings.Clone(reqID)`）
// ⇒ 2 allocs 红。⚠ **不要**用「把 `&domain.UsageLog{…}` 先赋给接口/切片再返回」：
// 该形态会被 Go 的 SROA 消除、仍测得 1 alloc（评审 A-F3 / B-Info-1 两裁均实测），
// 拿它当变异会得到假的「门禁失效」结论。
func TestBuildLogAllocs(t *testing.T) {
	p := &Proxy{}
	start := time.Now()
	u := usageTuple{
		it: 10, ot: 20, cr: 3, cc: 4, cc1h: 2, calls: 1,
		tools: domain.ToolCallCounts{WebSearch: 1},
	}
	n := testing.AllocsPerRun(100, func() {
		_ = p.buildLog("req-alloc", 1, 2, "m", "mm", domain.FormatOpenAIChat, 200, domain.ErrNone, u, start)
	})
	require.Equal(t, 1.0, n, "buildLog 只分配返回的 UsageLog 指针一次")
}

// TestBuildLogPassesCacheComponentsRaw B-Important-1（A/B 双裁 P6）：`buildLog`
// **原样透传**缓存分量，包括负值。
//
// 缓存分量的非负归一唯一发生在 token 解析处（spec `2026-12-07-stats-cache-backlog`
// D9）——`buildLog` 一旦再钳一次，就会重新出现「日志面 0 / 提取面负值」的双份语义，
// 并让恒等式在「只钳 total 不钳列」的形态下静默失真。既有的
// `TestBuildLogCacheTTLClamp` 只钉住 `cc` 列（`cc=-5` 原样落库），`cr` 面此前
// **没有任何反向断言**：B 裁变异 G6b（把 `CacheReadTokens` 改成 `max(u.cr,0)`）
// 与 G6c（列原样、`TotalTokens` 改写为钳后分量之和）都能让整包全绿。
//
// 因此本用例钉两条：① cr/cc 两列都是入参原值（负值不得被钳）；② `TotalTokens`
// 必须**恰好等于同一组原样透传分量之和**（只钳 total 的形态在这里红，而不只是
// 靠某个字面量）。门禁与 `TestChatLaneNegativeCacheTokensStillLogs` 互补：后者钉
// 「提取侧确实归零」，本用例钉「合成侧确实没归零」。
func TestBuildLogPassesCacheComponentsRaw(t *testing.T) {
	p := &Proxy{}
	l := p.buildLog("req-raw-cache", 1, 2, "m", "", domain.FormatOpenAIChat, 200, domain.ErrNone,
		usageTuple{it: 10, cr: -3, cc: -5, ot: 5}, time.Now())
	require.Equal(t, int64(-3), l.CacheReadTokens,
		"buildLog 原样透传 cr（归一在提取侧；这里钳一次就是第二份语义）")
	require.Equal(t, int64(-5), l.CacheCreationTokens,
		"buildLog 原样透传 cc（归一在提取侧；既有 TestBuildLogCacheTTLClamp 只覆盖此列）")
	require.Equal(t, int64(7), l.TotalTokens, "= 10 + (-3) + (-5) + 5（total 由同样原样透传的分量合成）")
	require.Equal(t, l.InputTokens+l.CacheReadTokens+l.CacheCreationTokens+l.OutputTokens, l.TotalTokens,
		"恒等式按**返回行字段**成立：只钳 total 不钳列的形态在此红")
}
