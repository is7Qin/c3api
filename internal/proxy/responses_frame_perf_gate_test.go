//go:build perf

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 热路径性能门禁（spec ws-close-truth §3 D1b / §4 A13）。
//
// 为什么是构建标签而不是普通测试（与 internal/protoconv 的同名门禁同款理由）：
//   - 它用 testing.Benchmark 驱动真实计时，而 Go 不允许在 benchmark 循环内再开
//     benchmark（testing.(*B).runN 会卡在全局锁上），所以它只能是 Test；
//   - ns/op 只在空闲机器上有意义，与其余包并行跑会读到数倍噪声 ⇒ 不进默认那一遍。
//     脚本/CI 用：go test -tags perf -p 1 -run '^TestClassifyResponsesFrameNotSlowerThanReference$' ./internal/proxy
//
// 判据是**同 run 相对**（优化 ≤ 独立参考实现），不是绝对 ns：绝对数只贴日志。
// 参考实现必须独立（见 responses_frame_fastpath_test.go 的 referenceFrameInfo）。
//
// -race 下 ns 放大数倍、不可比 ⇒ 用 internal/testsupport/racetest.Enabled 跳过时间
// 断言（该包注释明令禁止在各包里各写一套 //go:build race 文件）。

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/testsupport/racetest"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// perfRounds 交错采样轮数（ref/opt 成对，取各自最优 ⇒ 单轮调度噪声被抹掉）。
const perfRounds = 5

// benchCorpusFrame 是基准语料：**具名 delta**（生产热路径主体）。
func benchCorpusFrame() sserelay.Event {
	return namedFrame("response.output_text.delta", frameDeltaData)
}

// benchClassifyOptimized 被优化的生产实现。
func benchClassifyOptimized(b *testing.B) {
	ev := benchCorpusFrame()
	for b.Loop() {
		info := classifyResponsesFrame(ev)
		if info.Kind == 0xFF { // 防死代码消除（Kind 是 uint8，恒非 0xFF）
			b.Fatal("unreachable")
		}
	}
}

// benchClassifyReference 独立参考实现（同语义、无快路）。
func benchClassifyReference(b *testing.B) {
	ev := benchCorpusFrame()
	for b.Loop() {
		info := referenceFrameInfo(ev)
		if info.Kind == 0xFF {
			b.Fatal("unreachable")
		}
	}
}

// TestClassifyResponsesFrameNotSlowerThanReference A13：交错采样 perfRounds 轮
// （每轮 ref/opt 成对），比较 bestOf(min)，断「优化 ≤ 参考」。
func TestClassifyResponsesFrameNotSlowerThanReference(t *testing.T) {
	var optBest, refBest int64
	for i := 0; i < perfRounds; i++ {
		opt := testing.Benchmark(benchClassifyOptimized).NsPerOp()
		ref := testing.Benchmark(benchClassifyReference).NsPerOp()
		if optBest == 0 || opt < optBest {
			optBest = opt
		}
		if refBest == 0 || ref < refBest {
			refBest = ref
		}
		t.Logf("round %d: optimized=%d ns/op reference=%d ns/op", i+1, opt, ref)
	}
	t.Logf("best: optimized=%d ns/op reference=%d ns/op（同 run 相对判据，绝对值依 harness）", optBest, refBest)

	if racetest.Enabled {
		// -race 插桩改变计时（分配影子元数据），数值不可比；语义等价已由
		// TestClassifyResponsesFrameMatchesReference 在默认那一遍钉住。
		t.Log("racetest.Enabled：跳过 ns 相对判据（-race 下计时不可比）")
		return
	}
	require.LessOrEqual(t, optBest, refBest,
		"优化实现（%d ns/op）不得慢于独立参考实现（%d ns/op）", optBest, refBest)
}
