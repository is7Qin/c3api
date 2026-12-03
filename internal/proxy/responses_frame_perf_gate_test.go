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
// 判据是**同 run 相对**（优化 ≤ 两条基线中更快的那条），不是绝对 ns：绝对数只贴
// 日志。基线有两份，都必须独立（见下）：
//
//   - referenceFrameInfo（responses_frame_fastpath_test.go）：**改后语义**的独立
//     实现，保守到**没有** wire 前缀快路 ⇒ 实测 ~31–32 ns/op，是「还没优化」的量级；
//   - baseMirrorFrameInfo（本文件）：**BASE 语义的逐字镜像**（`5b235fe` 的
//     classifyResponsesFrame：自带字面量 + wire 快路 + 既有 5 个长度桶 + 无条件
//     空行门）⇒ 实测 ~9–10 ns/op。
//
// 只用 referenceFrameInfo 当基线会把判据从「优化 ≤ BASE」放宽成「优化 ≤ 3.7×BASE」
// ——性能回退到 BASE 的 3 倍仍然绿，门禁对回归没有鉴别力（A-M1 / B-P2）。所以取
// min(两条基线)：谁都不得认为「比另一条慢也没关系」。镜像同样**不得**调用生产
// classifyResponsesData / respFrameKindOf / eventNameFacts。
//
// -race 下 ns 放大数倍、不可比 ⇒ 用 internal/testsupport/racetest.Enabled 跳过时间
// 断言（该包注释明令禁止在各包里各写一套 //go:build race 文件）。

import (
	"bytes"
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

// benchClassifyReference 独立参考实现（**改后语义**，无 wire 快路）。
func benchClassifyReference(b *testing.B) {
	ev := benchCorpusFrame()
	for b.Loop() {
		info := referenceFrameInfo(ev)
		if info.Kind == 0xFF {
			b.Fatal("unreachable")
		}
	}
}

// --- BASE 语义镜像（A-M1 / B-P2） ---
//
// 逐字镜像 BASE（`5b235fe`）的 classifyResponsesFrame：自带字面量 + wire 前缀快路
// + **既有 5 个长度桶** + **无条件**空行门 + Completed 门前算。BASE 里还没有
// Lifecycle / Unparsed 两个 kind（未命中的 type 一律落 Other），所以镜像也不产生它们。
//
// 独立性红线：**不得**调用生产的 classifyResponsesData / respFrameKindOf /
// eventNameFacts——镜像一旦跟着生产实现改，门禁就退化成「自己和自己比」。

var (
	baseMirrorCreatedType    = []byte("response.created")
	baseMirrorFailedType     = []byte("response.failed")
	baseMirrorCompletedType  = []byte("response.completed")
	baseMirrorIncompleteType = []byte("response.incomplete")
	baseMirrorItemDoneType   = []byte("response.output_item.done")
	// baseMirrorTypeKey 与生产 typeKeyBytes 各自独立（只作 scanKeyValue 的键）。
	baseMirrorTypeKey = []byte("type")
)

// baseMirrorWirePrefix 是 BASE 的 wire 快路前缀（`{"type":"`，9 字节）。
const baseMirrorWirePrefix = `{"type":"`

var baseMirrorWirePrefixBytes = []byte(baseMirrorWirePrefix)

// baseMirrorKindOf BASE 的 respFrameKindOf：只有 5 个长度桶。
func baseMirrorKindOf(typ []byte) respFrameKind {
	switch len(typ) {
	case len(baseMirrorCreatedType): // 16
		if bytes.Equal(typ, baseMirrorCreatedType) {
			return respFrameCreated
		}
	case len(baseMirrorFailedType): // 15
		if bytes.Equal(typ, baseMirrorFailedType) {
			return respFrameFailed
		}
	case len(baseMirrorCompletedType): // 18
		if bytes.Equal(typ, baseMirrorCompletedType) {
			return respFrameCompleted
		}
	case len(baseMirrorIncompleteType): // 19
		if bytes.Equal(typ, baseMirrorIncompleteType) {
			return respFrameIncomplete
		}
	case len(baseMirrorItemDoneType): // 25
		if bytes.Equal(typ, baseMirrorItemDoneType) {
			return respFrameItemDone
		}
	}
	return respFrameOther
}

// baseMirrorDataKind BASE 的 classifyResponsesData 逐字（快路 + scanKeyValue 回退；
// 无法解析时落 Other 而不是 Unparsed——BASE 没有这个 kind）。
func baseMirrorDataKind(data []byte) respFrameKind {
	if len(data) >= len(baseMirrorWirePrefix) && bytes.HasPrefix(data, baseMirrorWirePrefixBytes) {
		typ := data[len(baseMirrorWirePrefix):]
		if i := bytes.IndexByte(typ, '"'); i >= 0 {
			return baseMirrorKindOf(typ[:i])
		}
		return respFrameOther
	}
	start, end, ok := scanKeyValue(data, baseMirrorTypeKey)
	if !ok || start >= len(data) || data[start] != '"' {
		return respFrameOther
	}
	return baseMirrorKindOf(data[start+1 : end-1])
}

// baseMirrorFrameInfo BASE 的 classifyResponsesFrame 逐字：Completed 门前算
// （token 照计），空行门**无条件**执行（BASE 没有「门按需执行」的优化）。
// BASE 的 responsesFrameInfo 没有 Content 字段 ⇒ 这里也不填。
func baseMirrorFrameInfo(ev sserelay.Event) responsesFrameInfo {
	kind := baseMirrorDataKind(ev.Data)
	info := responsesFrameInfo{
		Kind:      kind,
		Completed: kind == respFrameCompleted || bytes.Equal(ev.Event, baseMirrorCompletedType),
		Terminal: kind.terminal() ||
			bytes.Equal(ev.Event, baseMirrorCompletedType) ||
			bytes.Equal(ev.Event, baseMirrorFailedType) ||
			bytes.Equal(ev.Event, baseMirrorIncompleteType),
	}
	if !endsWithBlankLine(ev.Raw) {
		info.Kind = respFrameOther
		info.Terminal = false
	}
	return info
}

// benchClassifyBaseMirror BASE 语义镜像（性能门禁的下界基线）。
func benchClassifyBaseMirror(b *testing.B) {
	ev := benchCorpusFrame()
	for b.Loop() {
		info := baseMirrorFrameInfo(ev)
		if info.Kind == 0xFF { // 防死代码消除
			b.Fatal("unreachable")
		}
	}
}

// benchNsPerOp 亚纳秒口径的 ns/op：`BenchmarkResult.NsPerOp()` 是
// `int64(T.Nanoseconds())/int64(N)` 的**整数**除法（向下截断），于是 opt=8.6 与
// 9.4 都印成 8，判据在整数台阶上只能看见「涨到 ≥10」的变化——以 8.6 ns 为基准，
// 有效检出下限约 **+16%**（1 ns 量化台阶），9.0–9.99 整段是盲区。本门改用
// 浮点口径判定（`T`/`N` 都是导出字段），把该盲区收成 0.01 ns 级。
func benchNsPerOp(r testing.BenchmarkResult) float64 {
	if r.N == 0 {
		return 0
	}
	return float64(r.T.Nanoseconds()) / float64(r.N)
}

// TestClassifyResponsesFrameNotSlowerThanReference A13：交错采样 perfRounds 轮
// （每轮 opt/ref/base 三个基准相邻取样），比较 bestOf(min)，断
// 「优化 ≤ min(独立参考实现, BASE 镜像)」。ns/op 用**亚纳秒**浮点口径
// （见 benchNsPerOp）：整数口径的有效检出下限约 +16%，本门在亚纳秒口径下判定。
func TestClassifyResponsesFrameNotSlowerThanReference(t *testing.T) {
	// 镜像自检（一次，不进计时）：基准语料上必须给出 BASE 的确定结论——否则镜像
	// 被改坏后会悄悄测另一套语义，门禁照样绿。
	self := baseMirrorFrameInfo(benchCorpusFrame())
	require.Equal(t, respFrameOther, self.Kind, "BASE 镜像：delta 帧落 Other")
	require.False(t, self.Completed, "BASE 镜像：delta 帧非 completed")
	require.False(t, self.Terminal, "BASE 镜像：delta 帧非终态")

	var optBest, refBest, baseBest float64
	for i := 0; i < perfRounds; i++ {
		opt := benchNsPerOp(testing.Benchmark(benchClassifyOptimized))
		ref := benchNsPerOp(testing.Benchmark(benchClassifyReference))
		base := benchNsPerOp(testing.Benchmark(benchClassifyBaseMirror))
		if optBest == 0 || opt < optBest {
			optBest = opt
		}
		if refBest == 0 || ref < refBest {
			refBest = ref
		}
		if baseBest == 0 || base < baseBest {
			baseBest = base
		}
		t.Logf("round %d: optimized=%.2f reference=%.2f baseMirror=%.2f ns/op", i+1, opt, ref, base)
	}
	t.Logf("best: optimized=%.2f reference=%.2f baseMirror=%.2f ns/op（同 run 相对判据，绝对值依 harness）",
		optBest, refBest, baseBest)

	if racetest.Enabled {
		// -race 插桩改变计时（分配影子元数据），数值不可比；语义等价已由
		// TestClassifyResponsesFrameMatchesReference 在默认那一遍钉住。
		t.Log("racetest.Enabled：跳过 ns 相对判据（-race 下计时不可比）")
		return
	}
	// BASE 镜像才是「不许变慢」的真基线：referenceFrameInfo 没有 wire 快路，
	// 拿它当唯一基线等于把判据放宽到 3.7×BASE（A-M1）。两基线取更快者，任一条
	// 变快都不放宽门禁。
	require.LessOrEqual(t, optBest, min(refBest, baseBest),
		"优化实现（%.2f ns/op）不得慢于基线中更快者（reference=%.2f, baseMirror=%.2f ns/op）",
		optBest, refBest, baseBest)
}
