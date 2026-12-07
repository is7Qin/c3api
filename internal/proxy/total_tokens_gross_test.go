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
// 力（这正是评审 C1 指出的缺口），因此第一行取生产实测量级（缓存读远大于净
// 输入），第二行取小整数便于人工复核。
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
