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
	"context"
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
	// K=8 慢 2 倍。它只拦「每会话成本 ∝ K」的超线性放大（灵敏度 ≈1 ns/元素；空转
	// `for range k {}` 只有 1.576 ⇒ **不**红，别拿那种写法当灵敏度证据）。
	//
	// 阈值 2 是三轮实测夹出来的（比值 = 每会话成本 k1024 / k8，2026-12-06，本机 16
	// 逻辑核，`-p 1` 单跑，`-count=3/-count=7`）：
	//   - **噪声上界**：无回归时基线比值 **0.895–1.088**（7 个采样，含 8 个忙循环
	//     满载那一组）⇒ 阈值 2 对噪声最大值 **1.088** 有 **84% 余量**；
	//   - **信号下界**：`-overlay` 变异「每会话多 k 次算术」的比值 **2.24–3.16**
	//     （7 次采样）⇒ 阈值 2 对信号最低值 **2.24** 仍有 **≥12% 余量**；
	//
	// ⇒ 2 落在两者之间且偏向「宁可误红」。旧阈值 3 只有 3–4/7 会转红（余下的被 k8
	// 分母的噪声吃掉），别退回去。
	buildPerfRatioMax = 2.0

	// buildPerfPerSessionCeilingNS 是**量级 tripwire**：两个 K 的每会话成本都必须 ≤6 µs。
	//
	// 6 µs 是**规则**，不是精确读数。这里**只写规则**：曾经写过一批机器相关的分档数字
	// （CI 姿态 / 满载 / 超订各一档），评审三次实测都对不上（同一条件散布 4× 以上），
	// 而它们正是「以后要不要收紧」的决策依据 ⇒ 已整段删除，别再往这里抄读数分档。
	//
	//   - **前提**：本行由 `scripts/test.sh` 以 `-p 1` **单独跑**（命令见文件头）。混进
	//     并行遍的读数作废，不能拿来跟这条天花板比；
	//   - **量级**：基线（默认 GOGC、单跑、开发机）在**亚微秒/会话**量级，所以 6 µs 是约
	//     **10× 量级**的天花板，**只拦灾难性劣化**（每会话多做一件与 K 无关的重活，或
	//     GC/分配行为整体变坏），不承诺抓小步的恒定退化（见下方「盲区」）；
	//   - **误红边界**：机器被打满（多进程级忙负载、CPU 超订）时本门**可能误红**——那是
	//     机器噪声，不是池的回归，**不得据此调阈值**（调高这门就成摆设，调低就把噪声变
	//     成常驻假红）；
	//   - **二次收紧（目标 3 µs 量级）只能按 CI 单跑的 per-session 读数**（`scripts/test.sh`
	//     那一行、`-count=1` 打印出来的数）：**不得**用本机饱和读数（那是噪声不是基线），
	//     **不得**用旧门「GC 关」基线折算（旧门是 GC 关口径——测量前 `debug.SetGCPercent(-1)`；
	//     本门在**默认 GOGC** 下测量，两种口径不可换算）。
	//
	// 观察值**至多一条**，必须带「日期 + 机器规格」，并写明是**观察、不是契约**。现存
	// 唯一一条：2026-12-06，AMD Ryzen 7 7840H（8 核 16 线程 / 32 GB / Windows / Go 1.27.4），
	// `-p 1` 单跑 `-count=1` 读到 k=8 ≈ 491 ns/session、k=1024 ≈ 478 ns/session（比值
	// 0.974）。**观察值，不是契约**——换机器、换负载就变，别拿它当天花板或收紧依据。
	buildPerfPerSessionCeilingNS = 6000.0
)

// bestOf 从已经采到的读数里取 ns/op 最小的一次（「多次取最优」：并发环境下单次读数受
// 调度/频率噪声影响大，取最优比取均值稳）。
//
// **这是一份有意复制的第二份**：`internal/protoconv/toolschema_perf_gate_test.go:24-34`
// 有一份同形实现（其余 perf 门里还有几份）。别来"去重"——perf 门是**测量**而不是
// 夹具，为了 10 行取最优循环新增一条共享测试工具边，等于让几个包的判据同步漂；
// 仓内「排空惯用法 billing 与 usage 各写一份」是同一个先例。
//
// 与 protoconv 那一份的差别只在入参形态：那一份收「采样函数」（分块采样时现取现比），
// 本包要**交错**采样（见 buildPerSessionPair），两个 K 的样本各自落列，所以这一份收
// 样本列。判据口径相同，合并两者没有收益。
func bestOf(rs []testing.BenchmarkResult) testing.BenchmarkResult {
	best := rs[0]
	for _, cur := range rs[1:] {
		if cur.NsPerOp() < best.NsPerOp() {
			best = cur
		}
	}
	return best
}

// buildOnce 跑一次 `testing.Benchmark` 建池（自带 ≥1 s 自标定）。
func buildOnce(spec Spec) testing.BenchmarkResult {
	return testing.Benchmark(func(rb *testing.B) {
		rb.ReportAllocs()
		for i := 0; i < rb.N; i++ {
			_ = Resize(nil, spec, nil, context.Background(), nil, nil)
		}
	})
}

// buildPerSessionPair 测两个 K 的**每会话**建池纳秒，交错采样后各取最优。
//
// 折算而不是比总量：K=1024 的总耗时天然是 K=8 的 ~128 倍，只有除回会话数才是与容量
// 无关的量——判据 1 就是拿这两个折算值相比。
//
// **交错采样**（判据设计）：每轮相邻测 k=8 与 k=1024，再各自取 buildPerfReps 轮的最优
// 值相除。整机的频率/负载漂移在同一轮里对两组同向作用，比值比分块采样更紧（实测交错
// 0.994–1.060，同条件分块 0.895–1.088）——阈值的噪声余量就是按这个区间算的。
func buildPerSessionPair(t *testing.T) (small, big float64) {
	t.Helper()
	specSmall, specBig := buildSpec(buildPerfSmallK), buildSpec(buildPerfMaxK)
	smallRs := make([]testing.BenchmarkResult, 0, buildPerfReps)
	bigRs := make([]testing.BenchmarkResult, 0, buildPerfReps)
	for i := 0; i < buildPerfReps; i++ {
		smallRs = append(smallRs, buildOnce(specSmall))
		bigRs = append(bigRs, buildOnce(specBig))
	}
	small = float64(bestOf(smallRs).NsPerOp()) / float64(buildPerfSmallK)
	big = float64(bestOf(bigRs).NsPerOp()) / float64(buildPerfMaxK)
	return small, big
}

// TestPoolBuildPerSessionCost 建池耗时门禁：每会话成本必须与 K 无关（比值 ≤2，交错采样
// 各取最优），并且落在量级 tripwire（≤6 µs/session）之内，失败信息同时打印两组读数与比值。
//
// **盲区（必须与本门一起读，别把它当成"耗时全兜住了"）**：**小于「天花板 ÷ 基线」的
// 恒定**每会话劣化（不对 K 放大）本门不判——默认 GOGC、单跑口径下这个倍数大约是 10×
// 量级（基线在亚微秒/会话量级、天花板 6 µs），也就是「每会话固定多几成」这类退化只有
// 涨到量级级才会被拦。要真覆盖它，需要一个与 `NewSession` 无关的机器标定单位来做乘数
// 判据，本任务按盲区登记、不做。分配型回归由默认遍兜底，
// 但两列的松量**不同**：`allocs` 是零松量（r9：k8 66、k1024 8194，多 1 次即红），
// `bytes` 保留 `468*1024 = 479232` 相对基线 468320 的 ~2.3%（≈10.7 B/会话）松量，
// 只拦量级变化——「每会话多一次分配」由 allocs 抓，「每会话多一点字节」两种口径都不抓。
//
// `-race` 下**不做时间断言**：插桩把耗时放大近一个数量级（实测 k8 4.3 µs→26 µs、
// k1024 0.55 ms→2.8 ms），读数不可比 ⇒ 用 `internal/testsupport/racetest` 跳过断言
// （该包注释明令禁止各包再写一套 `//go:build race` 文件）。这里仍照测一遍并打印读数，
// 让「池建得出来」在 race 二进制里也不空转。
//
// 不并行：仓内测试一律不并行（AGENTS.md），本门还依赖「`-p 1` 单跑」这条由脚本保证
// 的纪律——两者缺一，读数就回到"与别的包抢 CPU"的老问题上。
func TestPoolBuildPerSessionCost(t *testing.T) {
	small, big := buildPerSessionPair(t)
	ratio := big / small

	// 功能断言：两种模式下都必须成立（池真的按 K 建出来了、可认领）。
	for _, k := range []int{buildPerfSmallK, buildPerfMaxK} {
		built := Resize(nil, buildSpec(k), nil, context.Background(), nil, nil)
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
