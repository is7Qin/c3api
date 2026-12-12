// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package pricing

// LiteLLM 1h 缓存写价键 `cache_creation_input_token_cost_above_1hr` 的解析锚
// （spec 2026-12-01-cache-ttl-billing R2.1 / §6.1 #26）：
//
//	3e-06 USD/token × 1e11 = 300000 毫分/1M tokens
//	6e-06 USD/token × 1e11 = 600000 毫分/1M tokens
//	≤0 / NaN / Inf → nil（**未发布**；成本面回退 5m 价。0 不是免费——那是手工价的
//	语义，LiteLLM 同步的 0/负值一律视作未发布）
//
// 并钉住「1h 键不生成任何变体」：tier/above/fast 变体构造不得映射 1h（N4）。

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// parseOneEntry 解析单模型 fixture 并返回 entry + 整批结果（变体断言用）。
func parseOneEntry(t *testing.T, body string) (*domain.PriceEntry, *FetchResult) {
	t.Helper()
	res, err := Parse([]byte(body), nil)
	require.NoError(t, err)
	require.Len(t, res.PriceEntries, 1)
	return res.PriceEntries[0], res
}

func TestPricingParseCacheWrite1h(t *testing.T) {
	t.Run("3e-06 -> 300000, 6e-06 -> 600000", func(t *testing.T) {
		for _, tc := range []struct {
			value string
			want  int64
		}{
			{"3e-06", 3_000_000_000},
			{"6e-06", 6_000_000_000},
		} {
			entry, res := parseOneEntry(t, `{"m":{"mode":"chat","input_cost_per_token":3e-06,"output_cost_per_token":1.5e-05,
				"cache_creation_input_token_cost_above_1hr":`+tc.value+`}}`)
			require.NotNil(t, entry.CacheWrite1hPerM, "value=%s", tc.value)
			require.Equal(t, tc.want, *entry.CacheWrite1hPerM, "value=%s 的 1h 价", tc.value)
			require.Empty(t, res.Variants, "1h 键不生成变体（N4）")
		}
	})

	t.Run("missing key -> nil (未发布，不是 0)", func(t *testing.T) {
		entry, _ := parseOneEntry(t, `{"m":{"mode":"chat","input_cost_per_token":3e-06,"output_cost_per_token":1.5e-05,
			"cache_creation_input_token_cost":3.75e-06}}`)
		require.Nil(t, entry.CacheWrite1hPerM)
		require.NotNil(t, entry.CacheWritePerM, "5m 价照常")
		require.Equal(t, int64(3_750_000_000), *entry.CacheWritePerM)
	})

	t.Run("<=0 -> nil", func(t *testing.T) {
		for _, value := range []string{"0", "-1e-06"} {
			entry, _ := parseOneEntry(t, `{"m":{"mode":"chat","input_cost_per_token":3e-06,"output_cost_per_token":1.5e-05,
				"cache_creation_input_token_cost_above_1hr":`+value+`}}`)
			require.Nil(t, entry.CacheWrite1hPerM, "value=%s 必须视作未发布", value)
		}
	})

	t.Run("NaN/Inf -> nil (cacheCost 防御)", func(t *testing.T) {
		nan, inf, negInf := math.NaN(), math.Inf(1), math.Inf(-1)
		require.Nil(t, cacheCost(nil))
		require.Nil(t, cacheCost(&nan), "NaN 必须视作未发布")
		require.Nil(t, cacheCost(&inf), "+Inf 必须视作未发布")
		require.Nil(t, cacheCost(&negInf), "-Inf 必须视作未发布")
		zero := 0.0
		require.Nil(t, cacheCost(&zero), "0 是「未发布」不是「免费」")
	})

	t.Run("real Anthropic/Bedrock fixture with above_1hr", func(t *testing.T) {
		// 真实 LiteLLM model_prices_and_context_window.json 片段（值/key 保真，删掉
		// 无关键）：1h 写入 = 2× 基础输入价（6e-06），5m = 1.25×（3.75e-06）。
		const fixture = `{
  "claude-sonnet-4-5-20250929": {
    "litellm_provider": "anthropic",
    "mode": "chat",
    "input_cost_per_token": 3e-06,
    "output_cost_per_token": 1.5e-05,
    "cache_read_input_token_cost": 3e-07,
    "cache_creation_input_token_cost": 3.75e-06,
    "cache_creation_input_token_cost_above_1hr": 6e-06,
    "max_input_tokens": 200000,
    "max_output_tokens": 64000,
    "supports_prompt_caching": true
  },
  "bedrock/anthropic.claude-sonnet-4-5": {
    "litellm_provider": "bedrock",
    "mode": "chat",
    "input_cost_per_token": 3e-06,
    "output_cost_per_token": 1.5e-05,
    "cache_creation_input_token_cost": 3.75e-06,
    "cache_creation_input_token_cost_above_1hr": 6e-06
  }
}`
		res, err := Parse([]byte(fixture), nil)
		require.NoError(t, err)
		require.Len(t, res.PriceEntries, 2)
		require.Empty(t, res.Variants, "fixture 无 tier/above/fast 键 ⇒ 1h 键必须不生成变体（N4）")
		for _, e := range res.PriceEntries {
			require.NotNil(t, e.CacheWritePerM, "%s 5m 价", e.Model)
			require.Equal(t, int64(3_750_000_000), *e.CacheWritePerM, "%s 5m 价（1.25×基础输入）", e.Model)
			require.NotNil(t, e.CacheWrite1hPerM, "%s 1h 价", e.Model)
			require.Equal(t, int64(6_000_000_000), *e.CacheWrite1hPerM, "%s 1h 价（2×基础输入）", e.Model)
		}
	})
}
