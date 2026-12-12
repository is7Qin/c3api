//go:build perf

// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

// **B 层性能 tripwire**（spec §11 / X18 / Y1）：只断言**比值**，绝对 ns 一律不作判据
//（本仓已有绝对 ns 假红四次；B 层设计就是「同进程参考基准 + 比值」）。
//
// 口径（Y1 修正后）：
//   - **同进程交织 A/B，≥5 轮**：每轮先测参考基准再测被测路径，下一轮换序（ABBA），
//     逐轮算比值后取中位数（单点噪声被中位数吃掉）；
//   - 唯一判据：org 命中路径 vs「一次 map 读」参考基准（noinline）**ratio ≤ 3**
//     （spec §11 S1「慢体 ≤ 参考值 × 3」的形态；实测稳定 1.77–2.27）。
//
// **noOrg 比值门已删除（Y1）**：真实指标是绝对 +0.93ns（低于本机噪声），
// `noOrg/BASE 参考实现` 在 8 次独立实测里 7 次红（1.000/1.125×4/1.127×2/1.188/1.268）
// ——该判据没有鉴别力，只会在 CI 假红。无组织路径的确定性判据仍由 A 层
// `AllocsPerRun==0`（`TestEffectiveMultiplierNoAllocs` 等）承担。
//
// 为什么参考实现要 noinline：比值的分母必须与被测路径付同样的「一次调用」成本，
// 否则测量的是内联差异而不是路径成本（A 层已单独钉调用点）。
//
// 运行方式（**不进默认遍、不进 scripts/test.sh**，见 Y1 裁决）：
//
//	go test -tags perf -p 1 -run '^TestO2OrgMultiplierPerfTripwire$' ./internal/billing

import (
	"context"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

const (
	// perfTripwireRounds 交织 A/B 轮数（≥5）：偶数轮 ref→target、奇数轮 target→ref。
	perfTripwireRounds = 5
	// perfOrgHitRatioMax 唯一门：org 命中路径 ≤ 参考一次 map 读 × 3（spec §11 S1）。
	perfOrgHitRatioMax = 3.0

	perfTripwireUserID     = int64(1)
	perfTripwireGroupID    = int64(1)
	perfTripwireOrgID      = int64(7)
	perfTripwirePolicyMult = 5000
	perfTripwireGroupMult  = 15000
)

// perfSink 防 DCE（基准体结果必须被消费）。
var perfSink int

// refOneMapRead 参考基准：一次 map 读 + 一次调用（noinline 保证分母有调用成本）。
//
//go:noinline
func refOneMapRead(m map[int64]int, groupID int64) int {
	return m[groupID]
}

// measure 跑一次 testing.Benchmark（自带 ≥1s 自标定），返回 ns/op 与分配字节数。
func measure(fn func()) (nsPerOp, allocBytes float64) {
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			fn()
		}
	})
	return float64(res.NsPerOp()), float64(res.AllocedBytesPerOp())
}

// medianOf 取中位数（交织 A/B 已消除单调漂移，中位数抗单点噪声）。
func medianOf(xs []float64) float64 {
	sort.Float64s(xs)
	n := len(xs)
	if n%2 == 1 {
		return xs[n/2]
	}
	return (xs[n/2-1] + xs[n/2]) / 2
}

// TestO2OrgMultiplierPerfTripwire 见文件头。它是 `-tags perf` 门，默认测试不跑。
func TestO2OrgMultiplierPerfTripwire(t *testing.T) {
	ctx := context.Background()
	orgHit := NewBalances(fakeBalLoader{
		m:   map[int64]int64{perfTripwireUserID: 100},
		gm:  map[int64]int{perfTripwireGroupID: perfTripwireGroupMult},
		om:  map[int64][]domain.OrgMembership{perfTripwireUserID: {{OrgID: perfTripwireOrgID, OrgActive: true}}},
		oam: []domain.OrgGroupGrant{{OrgID: perfTripwireOrgID, GroupID: perfTripwireGroupID, Mult: perfTripwirePolicyMult}},
	}, nil)
	require.NoError(t, orgHit.ReloadMultipliers(ctx))
	require.Equal(t, perfTripwirePolicyMult, orgHit.EffectiveMultiplier(perfTripwireUserID, perfTripwireGroupID))

	refMap := map[int64]int{perfTripwireGroupID: perfTripwireGroupMult}
	ratios := make([]float64, 0, perfTripwireRounds)
	allocBytes := 0.0
	for round := 0; round < perfTripwireRounds; round++ {
		var ref, target, targetAlloc float64
		// 交织 A/B（ABBA）：偶数轮 ref 先、奇数轮 target 先。
		if round%2 == 0 {
			ref, _ = measure(func() { perfSink = refOneMapRead(refMap, perfTripwireGroupID) })
			target, targetAlloc = measure(func() { perfSink = orgHit.EffectiveMultiplier(perfTripwireUserID, perfTripwireGroupID) })
		} else {
			target, targetAlloc = measure(func() { perfSink = orgHit.EffectiveMultiplier(perfTripwireUserID, perfTripwireGroupID) })
			ref, _ = measure(func() { perfSink = refOneMapRead(refMap, perfTripwireGroupID) })
		}
		ratios = append(ratios, target/ref)
		allocBytes = targetAlloc
	}
	ratio := medianOf(ratios)
	t.Logf("perf tripwire: orgHit/oneMapRead ratio=%.3f (max %.1f), samples=%v, alloc_bytes=%.0f",
		ratio, perfOrgHitRatioMax, ratios, allocBytes)
	require.LessOrEqual(t, ratio, perfOrgHitRatioMax,
		"org 命中路径相对一次 map 读参考基准 %.3f×（> %.1f）：折叠形状回退（第二张 map/额外分配）？",
		ratio, perfOrgHitRatioMax)
	require.Zero(t, allocBytes, "org 命中路径必须零分配（确定性判据，与 A 层同源）")
}
