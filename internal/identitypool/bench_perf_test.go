//go:build perf

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package identitypool

// 建池**耗时**门禁（原在 `TestPoolBuildAllocCeilings` 里，2026-12-06 搬到这里）。
//
// 为什么是构建标签而不是普通测试（与 `internal/protoconv/toolschema_perf_gate_test.go`
// 和 `internal/proxy/responses_frame_perf_gate_test.go` 同款理由）：
//
//   - 判据含绝对纳秒预算，而纳秒读数只在空闲机器上有意义：与其余包并行跑会读到
//     2.7× 的噪声（同一二进制单跑 0.9–1.0×）⇒ 它不应该进入默认那一遍；
//   - 原先这条判据在默认遍，于是同一份代码在 CI 上四次假红（k8 9514/17891/9125 ns、
//     k1024 1405928/1410915 ns，全是负载噪声；逐条读数与本地对照见 bench_test.go 的
//     注释）——绝对预算放并行遍是必然踩噪声，不是偶发；
//   - 所以用 `//go:build perf` 从 `go test ./...` 里摘出去（不编译即不跑），由
//     `scripts/test.sh` 末尾那一行 `-p 1` 单跑，且 `"$@"` 放在 `-p 1` 之前：
//
//     go test -tags perf -timeout 20m "$@" -p 1 -run '^TestPoolBuildPerSessionCost$' ./internal/identitypool
//
// 分配次数/字节的逐字基线上界与机器负载无关，仍留在默认遍（`TestPoolBuildAllocCeilings`）。

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/testsupport/racetest"
)

const (
	// buildPerfSmallK / buildPerfMaxK 两个采样点：账号默认并发数，与 `MaxSlots` 上界
	// （误用「每请求建池」时的成本量级也在这里）。
	buildPerfSmallK = 8
	buildPerfMaxK   = 1024

	// buildPerfReps 采样轮数：并发环境下单次读数受调度噪声影响大，取最优。
	buildPerfReps = 3

	// buildPerfRatioMax 是**主判据**：每会话建池成本必须与 K 无关，允许 K=1024 比
	// K=8 慢 3 倍。它只拦「每会话成本 ∝ K」的超线性放大（灵敏度 ≈1 ns/元素；空转
	// `for range k {}` 只有 1.576 ⇒ **不**红，别拿那种写法当灵敏度证据）。
	//
	// 余量与临界性都是实测的（2026-12-06，本机 16 逻辑核，`-p 1` 单跑）：
	//   - 无回归时比值 0.96–1.07（7 个采样，含 8 个忙循环满载那一组），阈值 3 有
	//     ~2.7× 余量 ⇒ 不会因负载假红；
	//   - `-overlay` 变异「每会话多 k 次算术」的比值是 **2.71–3.16（7 个采样：3 红
	//     4 绿）**——判据对「每会话恰多 1 次算术/元素」这个量级只是**临界灵敏度**
	//     （k8 那个分母随整机频率漂 ±20%，而 ∝K 信号的理论值是 ~3.4），每会话多
	//     ≥2 次算术/元素的回归才可靠转红。收紧阈值或拉大 K 间距属 spec 未决项，
	//     别在本文件里单方面改。
	buildPerfRatioMax = 3.0

	// buildPerfPerSessionCeilingNS 是**量级 tripwire**：两个 K 的每会话成本都必须 ≤6 µs。
	//
	// 取 6 µs 的依据（两段式：先按 6 µs 落地以证明不假红，首个 CI 全绿后按本测试
	// 自己打印的读数二次收紧到 3 µs 量级）：默认遍最差观测 2.2 µs/session（≈2.7× 余量）、
	// 本地 8 核满载 0.79 µs/session、基线 0.42–0.46 µs/session（≈13× 基线的天花板）
	// ⇒ 拦得住 ≥13× 的恒定劣化，又不会因负载假红。
	buildPerfPerSessionCeilingNS = 6000.0
)

// bestOf 跑 n 次 bench 取最优（「多次取最优」：并发环境下单次读数受调度噪声影响大）。
//
// **这是一份有意复制的第二份**：`internal/protoconv/toolschema_perf_gate_test.go:24-34`
// 有一份同形实现（其余 perf 门里还有几份）。别来"去重"——perf 门是**测量**而不是
// 夹具，为了 10 行取最优循环新增一条共享测试工具边，等于让几个包的判据同步漂；
// 仓内「排空惯用法 billing 与 usage 各写一份」是同一个先例。
func bestOf(n int, f func() testing.BenchmarkResult) testing.BenchmarkResult {
	best := f()
	for i := 1; i < n; i++ {
		cur := f()
		if cur.NsPerOp() < best.NsPerOp() {
			best = cur
		}
	}
	return best
}

// buildPerSessionNS 测一次建池，折算成**每会话**纳秒（bestOf(buildPerfReps) 取最优）。
//
// 折算而不是比总量：K=1024 的总耗时天然是 K=8 的 ~128 倍，只有除回会话数才是与容量
// 无关的量——判据 1 就是拿这两个折算值相比。
func buildPerSessionNS(t *testing.T, k int) float64 {
	t.Helper()
	spec := buildSpec(k)
	res := bestOf(buildPerfReps, func() testing.BenchmarkResult {
		return testing.Benchmark(func(rb *testing.B) {
			rb.ReportAllocs()
			for i := 0; i < rb.N; i++ {
				_ = Resize(nil, spec, nil)
			}
		})
	})
	return float64(res.NsPerOp()) / float64(k)
}

// TestPoolBuildPerSessionCost 建池耗时门禁：每会话成本必须与 K 无关（比例 ≤3），并且
// 落在量级 tripwire（≤6 µs/session）之内，失败信息同时打印两组读数与比值。
//
// **盲区（必须与本门一起读，别把它当成"耗时全兜住了"）**：小于 13× 的**恒定**每会话
// 劣化（不对 K 放大）本门不判——那需要在 6 µs 与基线 0.42 µs 之间取一个与 `NewSession`
// 无关的机器标定单位来做乘数判据，本任务按盲区登记、不做。分配型回归由默认遍兜底，
// 但两列的松量**不同**：`allocs` 是零松量（k8 58、k1024 7170，多 1 次即红），`bytes`
// 保留 `419*1024 = 429056` 相对基线 419168 的 ~2.3%（≈9.7 B/会话）松量，只拦量级
// 变化——「每会话多一次分配」由 allocs 抓，「每会话多一点字节」两种口径都不抓。
//
// `-race` 下**不做时间断言**：插桩把耗时放大近一个数量级（实测 k8 4.3 µs→26 µs、
// k1024 0.55 ms→2.8 ms），读数不可比 ⇒ 用 `internal/testsupport/racetest` 跳过断言
// （该包注释明令禁止各包再写一套 `//go:build race` 文件）。这里仍照测一遍并打印读数，
// 让「池建得出来」在 race 二进制里也不空转。
//
// 不并行：仓内测试一律不并行（AGENTS.md），本门还依赖「`-p 1` 单跑」这条由脚本保证
// 的纪律——两者缺一，读数就回到"与别的包抢 CPU"的老问题上。
func TestPoolBuildPerSessionCost(t *testing.T) {
	small := buildPerSessionNS(t, buildPerfSmallK)
	big := buildPerSessionNS(t, buildPerfMaxK)
	ratio := big / small

	// 功能断言：两种模式下都必须成立（池真的按 K 建出来了、可认领）。
	for _, k := range []int{buildPerfSmallK, buildPerfMaxK} {
		built := Resize(nil, buildSpec(k), nil)
		require.Equal(t, k, built.Len(), "建池必须给出 K 个槽位（k=%d）", k)
		require.NotNil(t, built.Claim(), "建出来的池必须可认领（k=%d）", k)
	}

	t.Logf("每会话建池成本：k=%d = %.1f ns/session，k=%d = %.1f ns/session，比值 = %.3f（race=%v）",
		buildPerfSmallK, small, buildPerfMaxK, big, ratio, racetest.Enabled)

	if racetest.Enabled {
		t.Logf("跳过时间断言：race 插桩下耗时与分配字节都不可比（见本测试注释）")
		return
	}

	// 判据 1（主）：每会话成本的 K 无关性。失败信息带两组读数与比值——比值接近 1 说明
	// 是机器整体变慢（看判据 2），远离 1 说明每会话真的多做了随 K 增长的工作。
	require.LessOrEqual(t, ratio, buildPerfRatioMax,
		"每会话建池成本必须与 K 无关：k=%d = %.1f ns/session，k=%d = %.1f ns/session，比值 %.3f > %.1f（每会话多做了随 K 增长的活？）",
		buildPerfSmallK, small, buildPerfMaxK, big, ratio, buildPerfRatioMax)

	// 判据 2（量级 tripwire）：两个 K 各自的天花板，任一超限都报出另一组的读数。
	require.LessOrEqual(t, small, buildPerfPerSessionCeilingNS,
		"k=%d 每会话建池成本 %.1f ns/session 超过 %.0f ns/session 天花板（另一组 k=%d = %.1f ns/session，比值 %.3f）",
		buildPerfSmallK, small, buildPerfPerSessionCeilingNS, buildPerfMaxK, big, ratio)
	require.LessOrEqual(t, big, buildPerfPerSessionCeilingNS,
		"k=%d 每会话建池成本 %.1f ns/session 超过 %.0f ns/session 天花板（另一组 k=%d = %.1f ns/session，比值 %.3f）",
		buildPerfMaxK, big, buildPerfPerSessionCeilingNS, buildPerfSmallK, small, ratio)
}
