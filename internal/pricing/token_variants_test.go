// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package pricing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

const (
	tokenBase = `{"m":{"mode":"responses",
		"input_cost_per_token":8e-6, "output_cost_per_token":40e-6,
		"cache_read_input_token_cost":4e-7, "cache_creation_input_token_cost":10e-6`
	tokenPriority = `,
		"input_cost_per_token_priority":16e-6, "output_cost_per_token_priority":80e-6,
		"cache_read_input_token_cost_priority":8e-7, "cache_creation_input_token_cost_priority":20e-6`
	tokenLong = `,
		"input_cost_per_token_above_272k_tokens":16e-6, "output_cost_per_token_above_272k_tokens":60e-6,
		"cache_read_input_token_cost_above_272k_tokens":8e-7, "cache_creation_input_token_cost_above_272k_tokens":20e-6,
		"input_cost_per_token_above_272k_tokens_priority":32e-6,
		"cache_read_input_token_cost_above_272k_tokens_priority":1.6e-6,
		"cache_creation_input_token_cost_above_272k_tokens_priority":40e-6`
	tokenLongOutput = `,"output_cost_per_token_above_272k_tokens_priority":120e-6`
	tokenMatrix     = tokenBase + tokenPriority + tokenLong + tokenLongOutput + `}}`
)

func resolveTokenQuote(t *testing.T, res *FetchResult, tier string, tokens int64) domain.ResolvedPrices {
	t.Helper()
	at := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	p, ok := domain.ResolveEntryPricesForGroup(res.PriceEntries[0], res.Variants, nil, tier, tokens, at)
	require.True(t, ok)
	return p
}

func requireTokenQuote(t *testing.T, res *FetchResult, tier string, tokens, in, out, read, write int64) {
	t.Helper()
	p := resolveTokenQuote(t, res, tier, tokens)
	require.Equal(t, [4]*int64{&in, &out, &read, &write}, [4]*int64{p.InputPerM, p.OutputPerM, p.CacheReadPerM, p.CacheWritePerM},
		"tier=%s tokens=%d", tier, tokens)
}

func TestTokenVariantMatrix(t *testing.T) {
	_, first := parseOneEntry(t, tokenMatrix)
	require.Len(t, first.Variants, 3)
	combo := first.Variants[0]
	require.Equal(t, int64(272000), *combo.CtxMin)
	require.Equal(t, "priority", *combo.ServiceTier)
	require.Equal(t, int64(32_000_000_000), *combo.SetInputPerM)
	require.Equal(t, int64(1_600_000_000), *combo.SetCacheReadPerM)
	require.Equal(t, int64(40_000_000_000), *combo.SetCacheCreationPerM)
	requireTokenQuote(t, first, "", 271999, 8_000_000_000, 40_000_000_000, 400_000_000, 10_000_000_000)
	requireTokenQuote(t, first, "priority", 271999, 16_000_000_000, 80_000_000_000, 800_000_000, 20_000_000_000)
	for _, n := range []int64{272000, 272001} {
		requireTokenQuote(t, first, "", n, 16_000_000_000, 60_000_000_000, 800_000_000, 20_000_000_000)
		requireTokenQuote(t, first, "priority", n, 32_000_000_000, 120_000_000_000, 1_600_000_000, 40_000_000_000)
	}
	_, reordered := parseOneEntry(t, tokenBase+tokenLongOutput+tokenLong+tokenPriority+`,"unrelated":true}}`)
	require.Equal(t, first.Variants, reordered.Variants)
	_, missing := parseOneEntry(t, tokenBase+tokenPriority+tokenLong+`}}`)
	partial := resolveTokenQuote(t, missing, "priority", 272000)
	require.Equal(t, int64(80_000_000_000), *partial.OutputPerM) // priority 80 优先于通用长价 60
}

func TestTokenVariantSparse(t *testing.T) {
	_, res := parseOneEntry(t, tokenBase+`,
		"input_cost_per_token_priority":11e-6,
		"cache_read_input_token_cost_flex":2.5e-7,
		"output_cost_per_token_above_10k_tokens":60e-6,
		"cache_read_input_token_cost_above_20k_tokens":8e-7,
		"output_cost_per_token_above_20k_tokens_priority":80e-6,
		"cache_read_input_token_cost_above_20k_tokens_flex":2.5e-7,
		"output_cost_per_token_above_20k_tokens_ultrafast":90e-6,
		"cache_read_input_token_cost_above_30k_tokens":1.2e-6,
		"cache_read_input_token_cost_above_40k_tokens":1.2e-6,
		"provider_specific_entry":{"fast":2}}}`)
	// flex 20k 与前一档同价但有发布；40k 重复通用读价，不应再合成三条组合行。
	want := []struct {
		tier string
		min  int64
	}{
		{"priority", 30000}, {"priority", 20000}, {"priority", 10000},
		{"flex", 20000}, {"flex", 10000}, {"ultrafast", 30000}, {"ultrafast", 20000},
		{"priority", 0}, {"flex", 0}, {"", 40000}, {"", 30000}, {"", 20000}, {"", 10000}, {"fast", 0},
	}
	require.Len(t, res.Variants, len(want))
	for i, w := range want {
		v := res.Variants[i]
		require.Equal(t, i+1, v.Seq)
		if w.tier == "" {
			require.Nil(t, v.ServiceTier)
		} else {
			require.Equal(t, &w.tier, v.ServiceTier)
		}
		if w.min == 0 {
			require.Nil(t, v.CtxMin)
		} else {
			require.Equal(t, &w.min, v.CtxMin)
		}
	}
	require.Nil(t, res.Variants[0].SetCacheCreationPerM, "只有基底发布写价")
	requireTokenQuote(t, res, "priority", 10000, 11_000_000_000, 60_000_000_000, 400_000_000, 10_000_000_000)
	requireTokenQuote(t, res, "priority", 40000, 11_000_000_000, 80_000_000_000, 1_200_000_000, 10_000_000_000)
	requireTokenQuote(t, res, "flex", 40000, 8_000_000_000, 60_000_000_000, 250_000_000, 10_000_000_000)
	requireTokenQuote(t, res, "ultrafast", 19999, 8_000_000_000, 60_000_000_000, 400_000_000, 10_000_000_000)
	requireTokenQuote(t, res, "ultrafast", 20000, 8_000_000_000, 90_000_000_000, 800_000_000, 10_000_000_000)
	requireTokenQuote(t, res, "ultrafast", 30000, 8_000_000_000, 90_000_000_000, 1_200_000_000, 10_000_000_000)
	requireTokenQuote(t, res, "fast", 40000, 8_000_000_000, 60_000_000_000, 1_200_000_000, 10_000_000_000)
}

func TestTokenVariantPublishedAtSamePrice(t *testing.T) {
	// 与基底或通用价相等仍是独立报价，不能让后续通用涨价覆盖它。
	_, res := parseOneEntry(t, tokenBase+`,
		"input_cost_per_token_priority":8e-6,
		"input_cost_per_token_above_10k_tokens":16e-6,
		"input_cost_per_token_above_10k_tokens_flex":16e-6,
		"input_cost_per_token_above_20k_tokens":24e-6,
		"cache_creation_input_token_cost_above_30k_tokens_flex":7e-16}}`)
	require.Len(t, res.Variants, 5)
	requireTokenQuote(t, res, "priority", 30000, 8_000_000_000, 40_000_000_000, 400_000_000, 10_000_000_000)
	requireTokenQuote(t, res, "flex", 20000, 16_000_000_000, 40_000_000_000, 400_000_000, 10_000_000_000)
	requireTokenQuote(t, res, "flex", 30000, 16_000_000_000, 40_000_000_000, 400_000_000, 1)
}

func TestTokenVariantKeys(t *testing.T) {
	_, res := parseOneEntry(t, tokenBase+`,
		"input_cost_per_token_priority":"0.01", "output_cost_per_token_priority":null,
		"cache_read_input_token_cost_flex":1e309, "cache_creation_input_token_cost_flex":false,
		"input_cost_per_token_ultrafast":1e-20, "output_cost_per_token_ultrafast":1e20,
		"input_cost_per_token_above_8k_tokens":0, "output_cost_per_token_above_8k_tokens":-1,
		"input_cost_per_token_above_8k_tokens_priority":{}, "cache_read_input_token_cost_above_8k_tokens_flex":1e-100,
		"cache_creation_input_token_cost_above_8k_tokens":1e308,
		"output_cost_per_token_above_8k_tokens_ultrafast":9223.372036854776,
		"output_cost_per_token_above_0k_tokens":1, "input_cost_per_token_above_01k_tokens":1,
		"input_cost_per_token_above_+1k_tokens":1, "input_cost_per_token_above_-1k_tokens":1,
		"input_cost_per_token_above_1.5k_tokens":1, "input_cost_per_token_above_k_tokens":1,
		"input_cost_per_token_above_1junkk_tokens":1, "output_cost_per_token_above_1junkk_tokens":1,
		"input_cost_per_token_above_9223372036854776k_tokens":1,
		"output_cost_per_token_above_999999999999999999999k_tokens_priority":1,
		"input_cost_per_token_above_8k_tokens_":1, "input_cost_per_token_above_8k_tokens_priority_extra":1,
		"output_cost_per_token_above_8k_tokensflex":1, "output_cost_per_token_PRIORITY":1,
		"input_cost_per_token_batches":1, "output_cost_per_token_above_8k_tokens_batches":1,
		"cache_creation_input_token_cost_above_1hr":6e-6, "cache_creation_input_token_cost_above_1hr_priority":1,
		"cache_creation_input_token_cost_above_12hr":1, "cache_creation_input_token_cost_above_12hr_flex":1,
		"cache_creation_input_token_cost_above_8k_tokens_12hr":1,
		"cache_read_input_token_cost_above_9223372036854775k_tokens":1e-15}}`)
	require.Len(t, res.Variants, 1)
	const threshold int64 = 9_223_372_036_854_775_000
	require.Equal(t, threshold, *res.Variants[0].CtxMin)
	p := resolveTokenQuote(t, res, "priority", threshold)
	require.Equal(t, int64(1), *p.CacheReadPerM)
	require.Equal(t, int64(6_000_000_000), *p.CacheWrite1hPerM)
}

func BenchmarkTokenVariantMatrix(b *testing.B) {
	data := []byte(tokenMatrix)
	for b.Loop() {
		res, err := Parse(data, nil)
		if err != nil || len(res.Variants) != 3 {
			b.Fatalf("invalid matrix import: %v, %v", res, err)
		}
	}
}
