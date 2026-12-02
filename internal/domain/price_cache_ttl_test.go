// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

// 1h 缓存写价的解析核语义（spec 2026-12-01-cache-ttl-billing R2.2 / R3.2 / N4）：
//
//   - **基底复制**：ResolveEntryPrices 把 entry.CacheWrite1hPerM 原样带进
//     ResolvedPrices（变体命中时也不置 nil、不丢失）；
//   - **变体不映射**：mult/set 效果表只有 8 个分量，命中 tier/above/fast 变体时
//     1h 价必须仍等于基底（spec 的禁止项：不得「顺手」把 1h 塞进变体构造）；
//   - **组覆盖同样不映射**：组规则的 mult/set 不动 1h；
//   - **组自立价无 1h**：无全局基底时合成基底没有 1h 概念 → nil（不回退）。

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestResolvePricesCacheWrite1h 是 spec §6.1 #27。
func TestResolvePricesCacheWrite1h(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	base := &PriceEntry{
		Model: "claude-sonnet-4-5", Mode: PriceModeToken,
		InputPerM: int64PtrD(300_000), OutputPerM: int64PtrD(1_500_000),
		CacheReadPerM: int64PtrD(30_000), CacheWritePerM: int64PtrD(375_000),
		// 1h = 2 × 基础输入价（Anthropic 定价）
		CacheWrite1hPerM: int64PtrD(600_000),
	}

	t.Run("base copy", func(t *testing.T) {
		rp, ok := ResolveEntryPrices(base, nil, "", 0, at)
		require.True(t, ok)
		require.NotNil(t, rp.CacheWrite1hPerM)
		require.Equal(t, int64(600_000), *rp.CacheWrite1hPerM)
		// 5m 价与 1h 价是两条独立分量：不得互相串写。
		require.Equal(t, int64(375_000), *rp.CacheWritePerM)
	})

	t.Run("tier variant does not map 1h", func(t *testing.T) {
		st := "priority"
		vars := []*PriceVariant{{
			Model: base.Model, Seq: 1, ServiceTier: &st,
			SetInputPerM: int64PtrD(500_000), SetOutputPerM: int64PtrD(2_000_000),
			MultBP: intPtrD(20000),
		}}
		rp, ok := ResolveEntryPrices(base, vars, "priority", 0, at)
		require.True(t, ok)
		require.NotNil(t, rp.VariantSeq)
		require.Equal(t, int64(500_000), *rp.InputPerM, "前提：变体真的命中并改写了 input")
		require.NotNil(t, rp.CacheWrite1hPerM)
		require.Equal(t, int64(600_000), *rp.CacheWrite1hPerM, "tier 变体不得改写 1h 价（N4）")
	})

	t.Run("context-above variant does not map 1h", func(t *testing.T) {
		vars := []*PriceVariant{{
			Model: base.Model, Seq: 1, CtxMin: int64PtrD(256_000),
			SetInputPerM: int64PtrD(600_000), SetOutputPerM: int64PtrD(3_000_000),
		}}
		rp, ok := ResolveEntryPrices(base, vars, "", 300_000, at)
		require.True(t, ok)
		require.NotNil(t, rp.VariantSeq)
		require.Equal(t, int64(600_000), *rp.InputPerM)
		require.Equal(t, int64(600_000), *rp.CacheWrite1hPerM, "above 变体不得改写 1h 价（N4）")
	})

	t.Run("fast mult variant does not map 1h", func(t *testing.T) {
		st := "fast"
		vars := []*PriceVariant{{Model: base.Model, Seq: 1, ServiceTier: &st, MultBP: intPtrD(20000)}}
		rp, ok := ResolveEntryPrices(base, vars, "fast", 0, at)
		require.True(t, ok)
		// mult ×2 作用于 8 个分量（input 300000→600000），但 1h 不在效果表内。
		require.Equal(t, int64(600_000), *rp.InputPerM)
		require.Equal(t, int64(600_000), *rp.CacheWrite1hPerM, "fast mult 不得改写 1h 价（N4）")
	})

	t.Run("group override does not map 1h", func(t *testing.T) {
		over := &GroupPriceOverride{
			GroupID: 7, Model: base.Model,
			Rules: []*PriceVariant{{
				Model: base.Model, Seq: 1,
				MultBP:       intPtrD(5000),
				SetInputPerM: int64PtrD(111_000), SetCacheCreationPerM: int64PtrD(222_000),
			}},
		}
		rp, ok := ResolveEntryPricesForGroup(base, nil, over, "", 0, at)
		require.True(t, ok)
		require.Equal(t, int64(222_000), *rp.CacheWritePerM, "前提：组规则的 set_cache_creation 改写了 5m 价")
		require.NotNil(t, rp.CacheWrite1hPerM)
		require.Equal(t, int64(600_000), *rp.CacheWrite1hPerM, "组覆盖的 mult/set 不作用于 1h 价（N4）")
	})

	t.Run("group standalone synthetic has nil 1h", func(t *testing.T) {
		mode := PriceModeToken
		over := &GroupPriceOverride{
			GroupID: 7, Model: "group-only-model", Mode: &mode,
			Rules: []*PriceVariant{{
				Model: "group-only-model", Seq: 1,
				SetInputPerM: int64PtrD(100_000), SetOutputPerM: int64PtrD(400_000),
			}},
		}
		rp, ok := ResolveEntryPricesForGroup(nil, nil, over, "", 0, at)
		require.True(t, ok, "自立价合成基底可定价")
		require.True(t, syntheticBasePriced(&rp), "合成基底分量齐（input+output）")
		require.Nil(t, rp.CacheWrite1hPerM, "自立价没有 1h 概念（不回退）")
	})
}
