// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package pricing

import (
	"cmp"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestParsePriceEntryBasic(t *testing.T) {
	jsonStr := `{
  "gpt-4o": {
    "input_cost_per_token": 2.5e-06,
    "output_cost_per_token": 1e-05,
    "mode": "chat",
    "litellm_provider": "openai"
  },
  "gpt-image-1": {
    "input_cost_per_image_token": 1e-05,
    "output_cost_per_image": 0.02,
    "mode": "image_generation"
  },
  "search-m": {
    "input_cost_per_query": 0.0001,
    "mode": "search"
  }
}`
	res, err := Parse([]byte(jsonStr), nil)
	require.NoError(t, err)
	require.Equal(t, 3, len(res.PriceEntries))
	require.Equal(t, 0, res.Skipped)
	byModel := map[string]*domain.PriceEntry{}
	for _, e := range res.PriceEntries {
		byModel[e.Model] = e
	}
	require.Equal(t, domain.PriceModeToken, byModel["gpt-4o"].Mode)
	require.NotNil(t, byModel["gpt-4o"].InputPerM)
	require.Equal(t, domain.PriceModeImage, byModel["gpt-image-1"].Mode)
	require.Equal(t, domain.PriceModeCall, byModel["search-m"].Mode)
}

func TestParsePriceEntryVariants(t *testing.T) {
	jsonStr := `{
  "gpt-5": {
    "input_cost_per_token": 2e-06,
    "output_cost_per_token": 8e-06,
    "input_cost_per_token_priority": 3e-06,
    "output_cost_per_token_priority": 1.2e-05,
    "mode": "chat",
    "provider_specific_entry": {"fast": 2.0}
  }
}`
	res, err := Parse([]byte(jsonStr), nil)
	require.NoError(t, err)
	require.Equal(t, 1, len(res.PriceEntries))
	require.Equal(t, 2, len(res.Variants))
	// priority and fast variants
	foundPriority := false
	foundFast := false
	for _, v := range res.Variants {
		if v.ServiceTier != nil && *v.ServiceTier == "priority" {
			foundPriority = true
		}
		if v.ServiceTier != nil && *v.ServiceTier == "fast" {
			foundFast = true
		}
	}
	require.True(t, foundPriority)
	require.True(t, foundFast)
}

// --- ultrafast 档价格解析（*_ultrafast 4 键） ---

// fixture#1（复合形态）的 priority/flex golden 值——Edge ④ 引用同一组期望，
// 不重复造断言（真实主键模型无 flex/无 provider_specific_entry，此处合成只为
// 把 4 档 + above 的顺序一起钉住）。
//
// 标度 = 单价「单位/1M tokens」：单位 = 1e-9 USD ⇒ USD/token × 1e15
// （toMilliCentsPerMillion 的系数；spec money-unit-scale §4 S1.3）。
var (
	ultrafastGoldenPriorityIn  = int64(4_000_000_000)  // 4e-06 USD/token
	ultrafastGoldenPriorityOut = int64(20_000_000_000) // 2e-05
	ultrafastGoldenFlexIn      = int64(1_000_000_000)  // 1e-06
	ultrafastGoldenFlexOut     = int64(5_000_000_000)  // 5e-06
	ultrafastGoldenTierRead    = int64(200_000_000)    // priority/flex 2e-07
	ultrafastGoldenTierWrite   = int64(5_000_000_000)  // priority/flex 5e-06
)

// requireTierVariant 按档位取变体（缺失 → Fail）。
func requireTierVariant(t *testing.T, vars []*domain.PriceVariant, tier string) *domain.PriceVariant {
	t.Helper()
	for _, v := range vars {
		if v.ServiceTier != nil && *v.ServiceTier == tier {
			return v
		}
	}
	t.Fatalf("缺少 %s 变体", tier)
	return nil
}

// requireOrderedVariants 断言变体条数 + 按 seq 升序返回 + seq 互不重复。
func requireOrderedVariants(t *testing.T, vars []*domain.PriceVariant, n int) []*domain.PriceVariant {
	t.Helper()
	require.Len(t, vars, n)
	ordered := slices.Clone(vars)
	slices.SortFunc(ordered, func(a, b *domain.PriceVariant) int { return cmp.Compare(a.Seq, b.Seq) })
	seen := make(map[int]struct{}, len(ordered))
	for _, v := range ordered {
		_, dup := seen[v.Seq]
		require.False(t, dup, "seq 互不重复: %d", v.Seq)
		seen[v.Seq] = struct{}{}
	}
	return ordered
}

// TestParsePriceEntryUltrafastVariant fixture#1 复合形态：priority/flex/
// ultrafast 三档 + above 对 + provider fast 全带。断言恰好 5 条变体、顺序为
// [priority, flex, ultrafast, above, fast]（ultrafast 必须先于通用 above）、
// 三个档位的输入、输出、缓存读写均按发布价映射（单位/1M）。
func TestParsePriceEntryUltrafastVariant(t *testing.T) {
	jsonStr := `{
  "gpt-6.2-sol": {
    "input_cost_per_token": 2e-06,
    "output_cost_per_token": 1e-05,
    "input_cost_per_token_priority": 4e-06,
    "output_cost_per_token_priority": 2e-05,
    "cache_read_input_token_cost_priority": 2e-07,
    "cache_creation_input_token_cost_priority": 5e-06,
    "input_cost_per_token_flex": 1e-06,
    "output_cost_per_token_flex": 5e-06,
    "cache_read_input_token_cost_flex": 2e-07,
    "cache_creation_input_token_cost_flex": 5e-06,
    "input_cost_per_token_ultrafast": 6e-06,
    "output_cost_per_token_ultrafast": 3e-05,
    "cache_read_input_token_cost_ultrafast": 3e-07,
    "cache_creation_input_token_cost_ultrafast": 7.5e-06,
    "input_cost_per_token_above_272k_tokens": 4e-06,
    "output_cost_per_token_above_272k_tokens": 1.5e-05,
    "mode": "chat",
    "provider_specific_entry": {"fast": 2.0}
  }
}`
	res, err := Parse([]byte(jsonStr), nil)
	require.NoError(t, err)
	require.Equal(t, 1, len(res.PriceEntries))
	ordered := requireOrderedVariants(t, res.Variants, 5)

	// 完整有序列表：priority < flex < ultrafast < above < fast
	require.Equal(t, "priority", *ordered[0].ServiceTier)
	require.Equal(t, "flex", *ordered[1].ServiceTier)
	require.Equal(t, "ultrafast", *ordered[2].ServiceTier)
	require.Nil(t, ordered[3].ServiceTier, "above 变体无 tier")
	require.Equal(t, "fast", *ordered[4].ServiceTier)
	for i := 1; i < len(ordered); i++ {
		require.Less(t, ordered[i-1].Seq, ordered[i].Seq, "seq 升序")
	}

	// priority / flex：值与缓存口径
	pri := requireTierVariant(t, res.Variants, "priority")
	require.Equal(t, ultrafastGoldenPriorityIn, *pri.SetInputPerM)
	require.Equal(t, ultrafastGoldenPriorityOut, *pri.SetOutputPerM)
	require.Equal(t, &ultrafastGoldenTierRead, pri.SetCacheReadPerM)
	require.Equal(t, &ultrafastGoldenTierWrite, pri.SetCacheCreationPerM)
	flex := requireTierVariant(t, res.Variants, "flex")
	require.Equal(t, ultrafastGoldenFlexIn, *flex.SetInputPerM)
	require.Equal(t, ultrafastGoldenFlexOut, *flex.SetOutputPerM)
	require.Equal(t, &ultrafastGoldenTierRead, flex.SetCacheReadPerM)
	require.Equal(t, &ultrafastGoldenTierWrite, flex.SetCacheCreationPerM)

	// ultrafast：4 分量全映射
	ultra := requireTierVariant(t, res.Variants, "ultrafast")
	require.Equal(t, int64(6_000_000_000), *ultra.SetInputPerM)
	require.Equal(t, int64(30_000_000_000), *ultra.SetOutputPerM)
	require.Equal(t, int64(300_000_000), *ultra.SetCacheReadPerM, "cache read 3e-07 → 3e8 单位/1M")
	require.Equal(t, int64(7_500_000_000), *ultra.SetCacheCreationPerM, "cache creation 7.5e-06 → 7.5e9 单位/1M")

	// above：阈值 + 值
	above := ordered[3]
	require.Equal(t, int64(272000), *above.CtxMin)
	require.Equal(t, int64(4_000_000_000), *above.SetInputPerM)
	require.Equal(t, int64(15_000_000_000), *above.SetOutputPerM)

	// provider fast：倍率万分数
	require.Equal(t, 20000, *ordered[4].MultBP, "fast 2.0 → MultBP 20000")
}

// TestParsePriceEntryUltrafastVariantWithoutPriorityFlex fixture#2 regional 形态
// （10/14 真实模型无 priority/flex）：恰好 2 条，ultrafast(seq1) < above(seq2)。
func TestParsePriceEntryUltrafastVariantWithoutPriorityFlex(t *testing.T) {
	jsonStr := `{
  "us.openai.gpt-6.2-astra": {
    "input_cost_per_token": 8.8e-06,
    "output_cost_per_token": 4.4e-05,
    "input_cost_per_token_ultrafast": 2.64e-05,
    "output_cost_per_token_ultrafast": 1.32e-04,
    "cache_read_input_token_cost_ultrafast": 1.2e-06,
    "cache_creation_input_token_cost_ultrafast": 3e-05,
    "input_cost_per_token_above_272k_tokens": 4e-06,
    "output_cost_per_token_above_272k_tokens": 1.5e-05,
    "mode": "chat"
  }
}`
	res, err := Parse([]byte(jsonStr), nil)
	require.NoError(t, err)
	ordered := requireOrderedVariants(t, res.Variants, 2)
	require.Equal(t, "ultrafast", *ordered[0].ServiceTier)
	require.Nil(t, ordered[1].ServiceTier, "above 变体")
	ultra := ordered[0]
	require.Equal(t, int64(26_400_000_000), *ultra.SetInputPerM)
	require.Equal(t, int64(132_000_000_000), *ultra.SetOutputPerM)
}

// TestParsePriceEntryUltrafastVariantPriorityOnly fixture#3 priority-only 真实
// 主键形态（2/14）：恰好 3 条，priority(seq1) < ultrafast(seq2) < above(seq3)。
func TestParsePriceEntryUltrafastVariantPriorityOnly(t *testing.T) {
	jsonStr := `{
  "gpt-6.2-sol": {
    "input_cost_per_token": 2e-06,
    "output_cost_per_token": 1e-05,
    "input_cost_per_token_priority": 4e-06,
    "output_cost_per_token_priority": 2e-05,
    "input_cost_per_token_ultrafast": 6e-06,
    "output_cost_per_token_ultrafast": 3e-05,
    "cache_read_input_token_cost_ultrafast": 3e-07,
    "cache_creation_input_token_cost_ultrafast": 7.5e-06,
    "input_cost_per_token_above_272k_tokens": 4e-06,
    "output_cost_per_token_above_272k_tokens": 1.5e-05,
    "mode": "chat"
  }
}`
	res, err := Parse([]byte(jsonStr), nil)
	require.NoError(t, err)
	ordered := requireOrderedVariants(t, res.Variants, 3)
	require.Equal(t, "priority", *ordered[0].ServiceTier)
	require.Equal(t, "ultrafast", *ordered[1].ServiceTier)
	require.Nil(t, ordered[2].ServiceTier, "above 变体")
}

// TestParsePriceEntryUltrafastEdgeValues 边界：①仅 cache ultra 有效 →
// cache-only 变体；②仅 input ultra 有效 → 只 SetInputPerM；③4 键全 0/负 →
// 不生成变体；④无 ultra 键 → 无 ultra 变体且 priority/flex 值与 fixture#1
// golden 一致（引用 golden，不重复造断言）。NaN/Inf 无法由 JSON 表达，不设用例。
func TestParsePriceEntryUltrafastEdgeValues(t *testing.T) {
	cases := []struct {
		name  string
		json  string
		check func(t *testing.T, vars []*domain.PriceVariant)
	}{
		{
			name: "①仅 cache ultra 有效 → cache-only 变体",
			json: `{"m": {"input_cost_per_token": 2e-06, "output_cost_per_token": 1e-05, "mode": "chat",
			  "cache_read_input_token_cost_ultrafast": 3e-07,
			  "cache_creation_input_token_cost_ultrafast": 7.5e-06}}`,
			check: func(t *testing.T, vars []*domain.PriceVariant) {
				ordered := requireOrderedVariants(t, vars, 1)
				require.Nil(t, ordered[0].SetInputPerM)
				require.Nil(t, ordered[0].SetOutputPerM)
				require.Equal(t, int64(300_000_000), *ordered[0].SetCacheReadPerM)
				require.Equal(t, int64(7_500_000_000), *ordered[0].SetCacheCreationPerM)
			},
		},
		{
			name: "②仅 input ultra 有效 → 只 SetInputPerM",
			json: `{"m": {"input_cost_per_token": 2e-06, "output_cost_per_token": 1e-05, "mode": "chat",
			  "input_cost_per_token_ultrafast": 6e-06}}`,
			check: func(t *testing.T, vars []*domain.PriceVariant) {
				ordered := requireOrderedVariants(t, vars, 1)
				require.Equal(t, int64(6_000_000_000), *ordered[0].SetInputPerM)
				require.Nil(t, ordered[0].SetOutputPerM)
				require.Nil(t, ordered[0].SetCacheReadPerM)
				require.Nil(t, ordered[0].SetCacheCreationPerM)
			},
		},
		{
			name: "③4 键全 0/负 → 不生成变体",
			json: `{"m": {"input_cost_per_token": 2e-06, "output_cost_per_token": 1e-05, "mode": "chat",
			  "input_cost_per_token_ultrafast": 0,
			  "output_cost_per_token_ultrafast": -1,
			  "cache_read_input_token_cost_ultrafast": 0,
			  "cache_creation_input_token_cost_ultrafast": -2}}`,
			check: func(t *testing.T, vars []*domain.PriceVariant) {
				require.Empty(t, vars)
			},
		},
		{
			name: "④无 ultra 键 → priority/flex golden 不变",
			json: `{"m": {"input_cost_per_token": 2e-06, "output_cost_per_token": 1e-05,
			  "input_cost_per_token_priority": 4e-06,
			  "output_cost_per_token_priority": 2e-05,
			  "cache_read_input_token_cost_priority": 2e-07,
			  "cache_creation_input_token_cost_priority": 5e-06,
			  "input_cost_per_token_flex": 1e-06,
			  "output_cost_per_token_flex": 5e-06,
			  "cache_read_input_token_cost_flex": 2e-07,
			  "cache_creation_input_token_cost_flex": 5e-06,
			  "mode": "chat"}}`,
			check: func(t *testing.T, vars []*domain.PriceVariant) {
				ordered := requireOrderedVariants(t, vars, 2)
				require.Equal(t, "priority", *ordered[0].ServiceTier)
				require.Equal(t, "flex", *ordered[1].ServiceTier, "无 ultra 键 → 无 ultra 变体")
				pri := requireTierVariant(t, vars, "priority")
				require.Equal(t, ultrafastGoldenPriorityIn, *pri.SetInputPerM)
				require.Equal(t, ultrafastGoldenPriorityOut, *pri.SetOutputPerM)
				require.Equal(t, &ultrafastGoldenTierRead, pri.SetCacheReadPerM)
				require.Equal(t, &ultrafastGoldenTierWrite, pri.SetCacheCreationPerM)
				flex := requireTierVariant(t, vars, "flex")
				require.Equal(t, ultrafastGoldenFlexIn, *flex.SetInputPerM)
				require.Equal(t, ultrafastGoldenFlexOut, *flex.SetOutputPerM)
				require.Equal(t, &ultrafastGoldenTierRead, flex.SetCacheReadPerM)
				require.Equal(t, &ultrafastGoldenTierWrite, flex.SetCacheCreationPerM)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := Parse([]byte(tc.json), nil)
			require.NoError(t, err)
			require.Equal(t, 1, len(res.PriceEntries))
			tc.check(t, res.Variants)
		})
	}
}
