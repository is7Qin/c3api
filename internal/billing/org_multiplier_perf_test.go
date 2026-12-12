//go:build perf

// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

// **B 层性能 tripwire**（spec §11 / X18）：只断言**比值**，绝对 ns 一律不作判据
// （本仓已有绝对 ns 假红四次；B 层设计就是「同进程参考基准 + 比值」）。
//
// 口径与运行方式（照 identitypool/bench_perf_test.go 的既有约定）：
//   - ABBA 4 轮、每轮 `testing.Benchmark`（自带 ≥1s 自标定）、取 4 个比值的中位数；
//   - 进程必须**单跑**：`go test -tags perf -p 1 -run '^TestO2OrgMultiplierPerfTripwire$' ./internal/billing`
//     （已接进 `scripts/test.sh` 的 perf 段）；
//   - 判据两条（N 写死在测试里）：
//     ① 无组织路径：`EffectiveMultiplier`（无组织快照）vs「BASE 同形态参考实现」
//     （noinline 的一份 assignment+group 逻辑副本）**ratio ≤ 1.02**——拦「org 分支
//     泄漏到无组织热路径」这类回归（本仓实测噪声下 1.02 是兜网而非效应量门）；
//     ② 组织命中路径：vs「一次 map 读」参考基准（noinline）**ratio ≤ 3**（spec §11
//     S1「慢体 ≤ 参考值 × 3」的形态）。
//
// 为什么参考实现要 noinline：比值的分母必须与被测路径付同样的「一次调用」成本，
// 否则测量的是内联差异而不是路径成本（A 层已单独钉调用点）。参考实现是**测试内
// 副本**，不参与生产代码，也不会与生产分叉——它只用来固定比值的形态。

import (
	"context"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

const (
	perfTripwireRounds     = 4
	perfNoOrgRatioMax      = 1.02
	perfOrgHitRatioMax     = 3.0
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

// refBaseNoOrg BASE 同形态参考实现：assignment 命中早退 → 组默认 → 10000。
// 它是 spec K5 里「无组织部署 = 今天的行为」的可执行副本（noinline 同上）。
//
//go:noinline
func refBaseNoOrg(m *multipliers, userID, groupID int64) int {
	if m == nil {
		return 10000
	}
	if am, ok := m.assignments[AssignmentKey{UserID: userID, GroupID: groupID}]; ok {
		return am
	}
	if gm, ok := m.groups[groupID]; ok {
		return gm
	}
	return 10000
}

// measureNS 跑一次 testing.Benchmark（自带 ≥1s 自标定）并返回 ns/op。
func measureNS(fn func()) float64 {
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			fn()
		}
	})
	return float64(res.NsPerOp())
}

// medianOf 4 点中位数（ABBA 已消除单调漂移，取中位数抗单点噪声）。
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
	noOrg := NewBalances(fakeBalLoader{
		m:  map[int64]int64{perfTripwireUserID: 100},
		gm: map[int64]int{perfTripwireGroupID: perfTripwireGroupMult},
	}, nil)
	require.NoError(t, noOrg.ReloadMultipliers(ctx))

	orgHit := NewBalances(fakeBalLoader{
		m:   map[int64]int64{perfTripwireUserID: 100},
		gm:  map[int64]int{perfTripwireGroupID: perfTripwireGroupMult},
		om:  map[int64][]domain.OrgMembership{perfTripwireUserID: {{OrgID: perfTripwireOrgID, OrgActive: true}}},
		oam: []domain.OrgGroupGrant{{OrgID: perfTripwireOrgID, GroupID: perfTripwireGroupID, Mult: perfTripwirePolicyMult}},
	}, nil)
	require.NoError(t, orgHit.ReloadMultipliers(ctx))
	require.Equal(t, perfTripwirePolicyMult, orgHit.EffectiveMultiplier(perfTripwireUserID, perfTripwireGroupID))
	require.Equal(t, perfTripwireGroupMult, noOrg.EffectiveMultiplier(perfTripwireUserID, perfTripwireGroupID))

	refMap := map[int64]int{perfTripwireGroupID: perfTripwireGroupMult}
	noOrgSnap := noOrg.mult.Load()
	require.NotNil(t, noOrgSnap)

	noOrgRatios := make([]float64, 0, perfTripwireRounds)
	orgRatios := make([]float64, 0, perfTripwireRounds)
	for round := 0; round < perfTripwireRounds; round++ {
		var ref, noOrgNS, orgNS float64
		// ABBA：偶数轮先测参考基准，奇数轮先测被测路径。
		if round%2 == 0 {
			ref = measureNS(func() { perfSink = refOneMapRead(refMap, perfTripwireGroupID) })
			noOrgNS = measureNS(func() { perfSink = noOrg.EffectiveMultiplier(perfTripwireUserID, perfTripwireGroupID) })
			orgNS = measureNS(func() { perfSink = orgHit.EffectiveMultiplier(perfTripwireUserID, perfTripwireGroupID) })
		} else {
			noOrgNS = measureNS(func() { perfSink = noOrg.EffectiveMultiplier(perfTripwireUserID, perfTripwireGroupID) })
			orgNS = measureNS(func() { perfSink = orgHit.EffectiveMultiplier(perfTripwireUserID, perfTripwireGroupID) })
			ref = measureNS(func() { perfSink = refOneMapRead(refMap, perfTripwireGroupID) })
		}
		baseNoOrgNS := measureNS(func() { perfSink = refBaseNoOrg(noOrgSnap, perfTripwireUserID, perfTripwireGroupID) })
		noOrgRatios = append(noOrgRatios, noOrgNS/baseNoOrgNS)
		orgRatios = append(orgRatios, orgNS/ref)
	}

	noOrgRatio := medianOf(noOrgRatios)
	orgRatio := medianOf(orgRatios)
	t.Logf("perf tripwire: noOrg ratio=%.3f (max %.2f), orgHit ratio=%.3f (max %.1f), samples=%v/%v",
		noOrgRatio, perfNoOrgRatioMax, orgRatio, perfOrgHitRatioMax, noOrgRatios, orgRatios)
	require.LessOrEqual(t, noOrgRatio, perfNoOrgRatioMax,
		"无组织路径相对 BASE 同形态参考实现变慢 %0.3f×（> %0.2f）：org 分支泄漏进无组织热路径？",
		noOrgRatio, perfNoOrgRatioMax)
	require.LessOrEqual(t, orgRatio, perfOrgHitRatioMax,
		"组织命中路径相对一次 map 读参考基准 %0.3f×（> %0.1f）：折叠形状回退（第二张 map/额外分配）？",
		orgRatio, perfOrgHitRatioMax)
}
