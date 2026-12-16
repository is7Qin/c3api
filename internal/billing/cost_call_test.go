// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

//go:fix inline
func int64Ptr(v int64) *int64 { return new(v) }

func TestCostWideInputs(t *testing.T) {
	const max = int64(math.MaxInt64)
	rp := domain.ResolvedPrices{InputPerM: new(max), OutputPerM: new(int64(1)), CacheReadPerM: new(int64(-1)),
		ImgInTokPerM: new(max), ImgOutTokPerM: new(max), PricePerImage: new(max), PricePerCall: new(max)}
	t.Run("token just below half", func(t *testing.T) {
		cost, ok := CostFromResolvedCacheTTL(rp, 1_000_000, 499_999, 0, 0, 0)
		require.True(t, ok)
		require.Equal(t, max, cost)
	})
	t.Run("negative inputs cannot subtract", func(t *testing.T) {
		cost, ok := CostFromResolvedCacheTTL(rp, -1, 1_000_000, 1_000_000, 0, 0)
		require.True(t, ok)
		require.Equal(t, int64(1), cost)
	})
	t.Run("image tokens round only once", func(t *testing.T) {
		cost, ok := ImageCostFromResolved(rp, 500_000, 500_000, 0)
		require.True(t, ok)
		require.Equal(t, max, cost)
	})
	t.Run("per image", func(t *testing.T) {
		cost, ok := ImageCostFromResolved(rp, max, max, 1)
		require.True(t, ok)
		require.Equal(t, max, cost)
	})
	t.Run("per call", func(t *testing.T) {
		cost, ok := CallCostFromResolved(rp, 1)
		require.True(t, ok)
		require.Equal(t, max, cost)
	})
}

func TestCostOverflow(t *testing.T) {
	const high = int64(math.MaxInt64)
	rp := domain.ResolvedPrices{InputPerM: new(high), OutputPerM: new(int64(1)), PricePerImage: new(high), PricePerCall: new(high)}
	cost, ok := CostFromResolvedCacheTTL(rp, 1_000_000, 500_000, 0, 0, 0)
	require.False(t, ok, "MaxInt64 + 0.5 rounds out of range")
	require.Zero(t, cost)
	cost, ok = CallCostFromResolved(rp, 2)
	require.False(t, ok, "unsigned quotient fits, signed does not")
	require.Zero(t, cost)
	cost, ok = ImageCostFromResolved(rp, 0, 0, 3)
	require.False(t, ok, "quotient wider than uint64")
	require.Zero(t, cost)

	// Four high² products plus 8×high = 2^128−4: rounding carries past the high word.
	// With 9×high the addition itself overflows, leaving a small but invalid residue.
	rp.OutputPerM, rp.CacheReadPerM, rp.CacheWritePerM = new(high), new(high), new(high)
	for _, n := range []int64{8, 9} {
		cost, ok = CostFromResolvedCacheTTL(rp, n, high, high, high, high)
		require.False(t, ok)
		require.Zero(t, cost)
	}
}

func TestCallCostFromResolved_ZeroPrice_NoPanic(t *testing.T) {
	rp := domain.ResolvedPrices{PricePerCall: new(int64(0))}
	require.NotPanics(t, func() {
		cost, ok := CallCostFromResolved(rp, 10)
		require.True(t, ok)
		require.Equal(t, int64(0), cost)
		cost, ok = CallCostFromResolved(rp, 0)
		require.True(t, ok)
		require.Equal(t, int64(0), cost)
		cost, ok = CallCostFromResolved(rp, 1<<60)
		require.True(t, ok)
		require.Equal(t, int64(0), cost)
	})
	// nil price also 0
	cost, ok := CallCostFromResolved(domain.ResolvedPrices{PricePerCall: nil}, 10)
	require.True(t, ok)
	require.Equal(t, int64(0), cost)
}

func TestCallCostFromResolved_NegativePrice_Defense(t *testing.T) {
	rp := domain.ResolvedPrices{PricePerCall: new(int64(-5))}
	cost, ok := CallCostFromResolved(rp, 10)
	require.True(t, ok)
	require.Equal(t, int64(0), cost)
	rp2 := domain.ResolvedPrices{PricePerCall: new(int64(-1 << 60))}
	cost, ok = CallCostFromResolved(rp2, 1<<30)
	require.True(t, ok)
	require.Equal(t, int64(0), cost)
}

func TestImageCostFromResolved_ZeroPrice_NoPanic(t *testing.T) {
	rp := domain.ResolvedPrices{PricePerImage: new(int64(0)), ImgInTokPerM: new(int64(0)), ImgOutTokPerM: new(int64(0))}
	cost, ok := ImageCostFromResolved(rp, 100, 100, 10)
	require.True(t, ok)
	require.Equal(t, int64(0), cost)
}

func TestCostFromResolved_ZeroPrice(t *testing.T) {
	zero := int64(0)
	rp := domain.ResolvedPrices{InputPerM: &zero, OutputPerM: &zero, CacheReadPerM: &zero, CacheWritePerM: &zero}
	cost, ok := CostFromResolvedCacheTTL(rp, 100, 200, 300, 400, 0)
	require.True(t, ok)
	require.Equal(t, int64(0), cost)
}

// TestCostFromResolved_CacheLanesDisjoint 计费四分量不相交（P0-2）：pt 为 net
// （uncached），缓存读/写各走独立单价——缓存部分绝不再按 input 价重复计费。
func TestCostFromResolved_CacheLanesDisjoint(t *testing.T) {
	in, out, cr, cw := int64(1e7), int64(2e7), int64(1e6), int64(3e6)
	rp := domain.ResolvedPrices{InputPerM: &in, OutputPerM: &out, CacheReadPerM: &cr, CacheWritePerM: &cw}
	// gross input 100 = uncached 0 + cache_read 40 + cache_write 60（cached/cc ⊆ input）。
	// 计费 = 0×1e7 + 10×2e7 + 40×1e6 + 60×3e6 = 420,000,000 毫分 / 1e6 = 420。
	cost, ok := CostFromResolvedCacheTTL(rp, 0, 10, 40, 60, 0)
	require.True(t, ok)
	require.Equal(t, int64(420), cost)
	// 旧的双重计费会把 gross(100) 当 pt：100×1e7 + … = 1420，故断言必须失败。
	require.NotEqual(t, int64(1420), cost, "缓存不得再按 input 价计费")
}

// TestImageCostFromResolved_PerImageWinsOverTokens 分量互斥、按张优先（用户
// 裁决）：同一行同时配了图像 token 价与按张价时，只收按张——**不再相加**。
// 旧实现是 tokenCost + count×perImage，这条断言会看到 5600 而不是 600。
func TestImageCostFromResolved_PerImageWinsOverTokens(t *testing.T) {
	in, out := int64(1_000_000), int64(2_000_000) // 毫分/1M image tokens
	per := int64(300)                             // 毫分/张
	rp := domain.ResolvedPrices{ImgInTokPerM: &in, ImgOutTokPerM: &out, PricePerImage: &per}

	// token 口径本应是 (1000×1e6 + 2000×2e6)/1e6 = 5000 毫分；按张 2 张 = 600。
	cost, ok := ImageCostFromResolved(rp, 1000, 2000, 2)
	require.True(t, ok)
	require.Equal(t, int64(600), cost, "按张优先，不得叠加 token")
	require.NotEqual(t, int64(5600), cost, "不得再相加")
}

// TestImageCostFromResolved_TokensOnly token 分量仍在没有按张价时生效。
func TestImageCostFromResolved_TokensOnly(t *testing.T) {
	in, out := int64(1_000_000), int64(2_000_000)
	rp := domain.ResolvedPrices{ImgInTokPerM: &in, ImgOutTokPerM: &out}
	cost, ok := ImageCostFromResolved(rp, 1000, 2000, 2)
	require.True(t, ok)
	require.Equal(t, int64(5000), cost)
}

// TestImageCostFromResolved_ExplicitFreeBeatsTokens 显式配按张 0（免费）同样
// 压过 token 价：判据是「列非 NULL」而不是「> 0」——否则「设成 0 免费」会被
// 静默改写成按 token 收费。
func TestImageCostFromResolved_ExplicitFreeBeatsTokens(t *testing.T) {
	in, out := int64(1_000_000), int64(2_000_000)
	zero := int64(0)
	rp := domain.ResolvedPrices{ImgInTokPerM: &in, ImgOutTokPerM: &out, PricePerImage: &zero}
	cost, ok := ImageCostFromResolved(rp, 1000, 2000, 2)
	require.True(t, ok)
	require.Equal(t, int64(0), cost, "按张 0 = 免费，不得回落 token")
}

// TestImageCostFromResolved_NoCountFallsBackToTokens 没有张数就没有按张乘数，
// 回落到图像 token（唯一有数据支撑的口径）。
func TestImageCostFromResolved_NoCountFallsBackToTokens(t *testing.T) {
	in, out := int64(1_000_000), int64(2_000_000)
	per := int64(300)
	rp := domain.ResolvedPrices{ImgInTokPerM: &in, ImgOutTokPerM: &out, PricePerImage: &per}
	cost, ok := ImageCostFromResolved(rp, 1000, 2000, 0)
	require.True(t, ok)
	require.Equal(t, int64(5000), cost)
}

// TestImageCostFromResolved_TextPathPerImageLane 文本格式的「视觉旁路」调用形
// 态（in/out 传 0，只按张数计）保持原样：只有按张分量。
func TestImageCostFromResolved_TextPathPerImageLane(t *testing.T) {
	per := int64(300)
	rp := domain.ResolvedPrices{PricePerImage: &per}
	cost, ok := ImageCostFromResolved(rp, 0, 0, 2)
	require.True(t, ok)
	require.Equal(t, int64(600), cost)
}
