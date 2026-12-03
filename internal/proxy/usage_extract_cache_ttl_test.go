// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// Anthropic 缓存写 TTL（5m/1h）采集面（spec 2026-12-01-cache-ttl-billing §6.1
// #1–#9 / R1.4b / R1.5 + #17 + #19；采集实现已由 spec 2026-12-03-cache-ttl-perf
// 收敛为单遍扫描 scanAnthropicUsageFrame + mergeCacheState + finalize）。
//
// 全部用真实上游 JSON 形态构造（不得结构体 marshal 自证）；流式路径逐帧走生产
// 入口（message_start → scanAnthropicUsageFrame(...,true)，message_delta →
// scanAnthropicUsageFrame(...,false) + mergeCacheState），出口 finalize 一次——
// 与 caller_anthropic.go / caller_converted.go 的车道规则同构。

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// anthStartFrame 构造 message_start 帧（usage 为原始 JSON 值）。
func anthStartFrame(usage string) []byte {
	return []byte(`{"type":"message_start","message":{"id":"m1","usage":` + usage + `}}`)
}

// anthDeltaFrame 构造 message_delta 帧。
func anthDeltaFrame(usage string) []byte {
	return []byte(`{"type":"message_delta","usage":` + usage + `}}`)
}

// mustScanStart 扫描 start 帧并断言定位成功（测试辅助）。
func mustScanStart(t *testing.T, frame []byte) anthropicUsageFrame {
	t.Helper()
	f, ok := scanAnthropicUsageFrame(frame, true)
	require.True(t, ok, "start 帧必须能定位 message.usage: %s", frame)
	return f
}

// mergeAnthropicStream 按车道规则合并一串帧：start 帧用 inMessage=true 扫描
// （明细在此帧入状态），其余帧按 delta 顶层 usage 扫描；返回出口 finalize 的
// cc/cc1h（禁止帧内 finalize 的回归面）。
func mergeAnthropicStream(t *testing.T, frames ...[]byte) (cc, cc1h int64) {
	t.Helper()
	var st anthropicCacheState
	for _, f := range frames {
		if fr, ok := scanAnthropicUsageFrame(f, true); ok {
			fr.mergeCacheState(&st)
			continue
		}
		if fr, ok := scanAnthropicUsageFrame(f, false); ok {
			fr.mergeCacheState(&st)
		}
	}
	return st.finalize()
}

// 扁平 total=700 + 明细 5m=200/1h=300 → cc=700、cc1h=300；unattributed
// （cc−cc1h=400）按 5m 价（F2 正向结论：总量 ≠ 明细和）。
func TestAnthropicCacheTTLOneHour(t *testing.T) {
	// §PERF6.1 #18
	start := anthStartFrame(`{"input_tokens":10,"cache_read_input_tokens":5,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`)
	f := mustScanStart(t, start)
	require.Equal(t, int64(10), f.it)
	require.Equal(t, int64(5), f.cr)
	var st anthropicCacheState
	f.mergeCacheState(&st)
	cc, cc1h := st.finalize()
	require.Equal(t, int64(700), cc, "cc = 扁平 total（> 明细和）")
	require.Equal(t, int64(300), cc1h)
	require.Equal(t, int64(400), cc-cc1h, "unattributed 部分按 5m 价（R1.3）")
}

// 只有明细（total 缺失）→ cc=明细和；随后 delta 首帧扁平 total=0 **不得**
// 清零（I-2 回归 / PR #32073 同型）。
func TestAnthropicCacheTTLTotalMissing(t *testing.T) {
	// §PERF6.1 #17
	start := anthStartFrame(`{"input_tokens":1,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`)
	cc, cc1h := mergeAnthropicStream(t, start, anthDeltaFrame(`{"output_tokens":20,"cache_creation_input_tokens":0}`))
	require.Equal(t, int64(500), cc, "max(扁平 0, 明细和 500)")
	require.Equal(t, int64(300), cc1h, "delta 扁平 0 不得清零 1h 明细")
}

// total=100 < 明细 1h=300 → cc=300（取明细和，不吞明细）、cc1h=300
// （v4 的「钳 cc1h≤total」已废）。
func TestAnthropicCacheTTLTotalLessThanDetails(t *testing.T) {
	start := anthStartFrame(`{"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":300}}`)
	cc, cc1h := mergeAnthropicStream(t, start)
	require.Equal(t, int64(300), cc)
	require.Equal(t, int64(300), cc1h)
	require.Zero(t, cc-cc1h, "total<明细和时 5m 分量 0（不吞明细）")
}

// 无 cache_creation 对象 → cc=扁平 total、cc1h=0；重复 start（无明细）也
// 保持两 set=false（跨帧保留语义）。
func TestAnthropicCacheTTLAbsent(t *testing.T) {
	// §PERF6.1 #10
	start := anthStartFrame(`{"input_tokens":10,"cache_creation_input_tokens":700}`)
	cc, cc1h := mergeAnthropicStream(t, start, anthDeltaFrame(`{"output_tokens":5,"cache_creation_input_tokens":700}`))
	require.Equal(t, int64(700), cc, "扁平 total 累计（delta 同值）")
	require.Zero(t, cc1h)
}

// 明细容器非对象（null/缺失/数组/字符串）→ 两 set=false，跨帧保留旧值。
func TestAnthropicCacheTTLDetailPresence(t *testing.T) {
	// §PERF6.1 #10
	// 先建立旧值：5m=200、1h=300。
	start := anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`)
	for _, shape := range []string{`null`, `[1]`, `"x"`, `7`, `true`} {
		frame := anthStartFrame(`{"cache_creation":` + shape + `}`)
		cc, cc1h := mergeAnthropicStream(t, start, frame)
		require.Equal(t, int64(500), cc, "cache_creation=%s → 两明细缺失，保留旧值", shape)
		require.Equal(t, int64(300), cc1h)
	}
	// 单帧只有非对象容器 → 明细从未写入，cc=0。
	cc, cc1h := mergeAnthropicStream(t, anthStartFrame(`{"cache_creation":null}`))
	require.Zero(t, cc)
	require.Zero(t, cc1h)
}

// 明细值语义：显式 0 覆盖、非数字 set=false、引号十进制串接受、明细重复键
// 首现、首现失败+后现可解析（首现位已置 → 后现忽略）。
func TestAnthropicCacheTTLDetailValues(t *testing.T) {
	// §PERF6.1 #11
	base := anthStartFrame(`{"cache_creation_input_tokens":500,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`)

	// 显式 0 覆盖（presence 语义）：5m=0、1h 缺失 → 明细和 300。
	frame := anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":300}}`)
	cc, cc1h := mergeAnthropicStream(t, base, frame)
	require.Equal(t, int64(500), cc, "扁平 total 500 > 明细和 300")
	require.Equal(t, int64(300), cc1h)

	// 非数字明细（null/true/{}/浮点/指数/非十进制串）→ set=false 保留旧值。
	for _, bad := range []string{`null`, `true`, `{}`, `[1]`, `12.5`, `1e3`, `"2e3"`, `"abc"`} {
		frame := anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":` + bad + `,"ephemeral_1h_input_tokens":300}}`)
		cc, cc1h = mergeAnthropicStream(t, base, frame)
		require.Equal(t, int64(500), cc, "明细值 %s：保留旧 5m=200 + 1h=300", bad)
		require.Equal(t, int64(300), cc1h)
	}

	// 引号十进制串接受：5m="999" 覆盖旧 200 → 明细和 1299。
	quoted := anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":"999","ephemeral_1h_input_tokens":300}}`)
	cc, cc1h = mergeAnthropicStream(t, quoted)
	require.Equal(t, int64(1299), cc, "引号十进制明细被解析覆盖（不是保留旧值）")
	require.Equal(t, int64(300), cc1h)

	// 明细重复键首现：5m 200 后 50 → 200。
	dup := mustScanStart(t, anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_5m_input_tokens":50}}`))
	var st anthropicCacheState
	dup.mergeCacheState(&st)
	cc, _ = st.finalize()
	require.Equal(t, int64(200), cc, "明细重复键取首现")

	// 首现失败 + 后现可解析 → 首现位已置，后现忽略（5m 保持缺失、1h=300）。
	failThenOK := mustScanStart(t, anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":null,"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`))
	st = anthropicCacheState{}
	failThenOK.mergeCacheState(&st)
	cc, cc1h = st.finalize()
	require.Equal(t, int64(300), cc, "5m 首现解析失败 → 保持缺失，后现忽略")
	require.Equal(t, int64(300), cc1h)
}

// 负明细跨帧覆盖：start{5m=200,1h=300} + delta{cache_creation:{5m:-5}} →
// cc=300/cc1h=300（负明细不计入和，但 presence 覆盖生效）。
func TestAnthropicCacheTTLNegativeDetailAcrossFrames(t *testing.T) {
	// §PERF6.1 #13
	start := anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`)
	delta := anthDeltaFrame(`{"output_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":-5}}`)
	cc, cc1h := mergeAnthropicStream(t, start, delta)
	require.Equal(t, int64(300), cc, "负明细覆盖后只剩 1h=300")
	require.Equal(t, int64(300), cc1h)
}

// mustUsageInterval 取 message.usage / 顶层 usage 的原始区间（测试辅助——扫描器
// 内部定位与之一致，供需要直接喂值区间的断言使用）。
func mustUsageInterval(t *testing.T, frame []byte, inMessage bool) []byte {
	t.Helper()
	var (
		raw []byte
		ok  bool
	)
	if inMessage {
		start, end, mok := scanKeyValue(frame, messageKeyBytes)
		require.True(t, mok, "帧必须含 message 对象: %s", frame)
		raw, ok = usageInterval(frame[start:end], usageKeyBytes)
	} else {
		raw, ok = usageInterval(frame, usageKeyBytes)
	}
	require.True(t, ok, "帧必须含 usage 对象: %s", frame)
	return raw
}

// 跨帧 presence（I1/I2/I-2 守门）：真实 delta 形态只带扁平 total，明细保留；
// 0/递减不清零；递增只上调 cc。
func TestAnthropicCacheTTLPresenceAcrossFrames(t *testing.T) {
	// §PERF6.1 #17
	start := anthStartFrame(`{"input_tokens":1,"cache_read_input_tokens":2,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`)

	// 真实 delta 形态（只有扁平 total，无嵌套对象）→ 明细保留。
	cc, cc1h := mergeAnthropicStream(t, start,
		anthDeltaFrame(`{"output_tokens":10,"cache_read_input_tokens":2,"cache_creation_input_tokens":700}`))
	require.Equal(t, int64(700), cc)
	require.Equal(t, int64(300), cc1h, "delta 无嵌套明细 → 1h 保留")

	// delta 扁平 total=0 → 不得清零/递减。
	cc, cc1h = mergeAnthropicStream(t, start, anthDeltaFrame(`{"output_tokens":10,"cache_creation_input_tokens":0}`))
	require.Equal(t, int64(700), cc, "delta 0 不得递减")
	require.Equal(t, int64(300), cc1h)

	// delta 扁平 total < start → 保持 start 值。
	cc, cc1h = mergeAnthropicStream(t, start, anthDeltaFrame(`{"output_tokens":10,"cache_creation_input_tokens":650}`))
	require.Equal(t, int64(700), cc)
	require.Equal(t, int64(300), cc1h)

	// delta 扁平 total > start → 上调 cc，cc1h 保留。
	cc, cc1h = mergeAnthropicStream(t, start, anthDeltaFrame(`{"output_tokens":10,"cache_creation_input_tokens":800}`))
	require.Equal(t, int64(800), cc)
	require.Equal(t, int64(300), cc1h)

	// delta 无 cache 字段 → 全保留。
	cc, cc1h = mergeAnthropicStream(t, start, anthDeltaFrame(`{"output_tokens":10}`))
	require.Equal(t, int64(700), cc)
	require.Equal(t, int64(300), cc1h)

	// 完整 I-2 形态：start 只有明细无 total + delta 扁平 total=0 → cc=明细和。
	startNoTotal := anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`)
	cc, cc1h = mergeAnthropicStream(t, startNoTotal, anthDeltaFrame(`{"output_tokens":10,"cache_creation_input_tokens":0}`))
	require.Equal(t, int64(500), cc)
	require.Equal(t, int64(300), cc1h)
}

// 负明细不计入明细和、cc 非负；MaxInt64 双键饱和不回绕；饱和边界不吞 5m。
func TestAnthropicCacheTTLNegativeDetail(t *testing.T) {
	// §PERF6.1 #18
	// 负明细不计（sum 只加正数）。
	start := anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":-5,"ephemeral_1h_input_tokens":-7}}`)
	cc, cc1h := mergeAnthropicStream(t, start)
	require.Zero(t, cc, "cc 非负")
	require.Zero(t, cc1h)

	// 一负一正：只加正的。
	start = anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":-5,"ephemeral_1h_input_tokens":10}}`)
	cc, cc1h = mergeAnthropicStream(t, start)
	require.Equal(t, int64(10), cc)
	require.Equal(t, int64(10), cc1h)

	// 帧层负 cc 不更新状态（merge 只接受 cc > st.cc）。
	f := mustScanStart(t, anthStartFrame(`{"cache_creation_input_tokens":-5}`))
	var st anthropicCacheState
	f.mergeCacheState(&st)
	cc, _ = st.finalize()
	require.Zero(t, cc, "负 cc 帧层不更新状态")

	// MaxInt64 双键 → 饱和到 MaxInt64（不回绕成负/0）。
	start = anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":9223372036854775807,"ephemeral_1h_input_tokens":9223372036854775807}}`)
	cc, cc1h = mergeAnthropicStream(t, start)
	require.Equal(t, int64(math.MaxInt64), cc, "饱和加法：不回绕成负数")
	require.Equal(t, int64(math.MaxInt64), cc1h)

	// 饱和边界不吞 5m 明细：fiveMin=MaxInt64−100、oneHour=200 →
	// cc=MaxInt64、cc1h=200、cc−cc1h 仍含 5m 部分。
	start = anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":9223372036854775707,"ephemeral_1h_input_tokens":200}}`)
	cc, cc1h = mergeAnthropicStream(t, start)
	require.Equal(t, int64(math.MaxInt64), cc)
	require.Equal(t, int64(200), cc1h)
	require.Equal(t, int64(math.MaxInt64-200), cc-cc1h, "饱和不回绕也不吞 5m 明细")
}

// 重复 message_start（上游重连/重发）：明细键 presence 覆盖（last-wins）、
// 缺键保留第一帧；同一 JSON 重复键按扫描器首现语义。
func TestAnthropicCacheTTLDuplicateStart(t *testing.T) {
	// §PERF6.1 #10
	var st anthropicCacheState
	first := mustScanStart(t, anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`))
	first.mergeCacheState(&st)
	second := mustScanStart(t, anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":50}}`))
	second.mergeCacheState(&st)
	cc, cc1h := st.finalize()
	require.Equal(t, int64(350), cc, "5m 被第二帧 50 覆盖，1h 缺键保留 300 → 明细和 350")
	require.Equal(t, int64(300), cc1h)

	// 同一 JSON 重复键：扫描器取首现（文档写明；形如 upstream 不应产生）。
	dup := mustScanStart(t, anthStartFrame(`{"cache_creation_input_tokens":10,"cache_creation_input_tokens":99}`))
	var dupSt anthropicCacheState
	dup.mergeCacheState(&dupSt)
	dupCC, _ := dupSt.finalize()
	require.Equal(t, int64(10), dupCC, "重复键取首现（扫描器 seen 语义）")
}

// 三态零分配（R1.5）：扫描 + merge + finalize 全 0 alloc（硬门全集见
// usage_extract_perf_matrix_test.go 的 #29）。
func TestAnthropicCacheTTLZeroAllocs(t *testing.T) {
	withDetail := anthStartFrame(`{"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`)
	noDetail := anthStartFrame(`{"cache_creation_input_tokens":700}`)
	nonObject := anthStartFrame(`{"cache_creation_input_tokens":700,"cache_creation":null}`)

	require.Zero(t, testing.AllocsPerRun(100, func() {
		var st anthropicCacheState
		f, _ := scanAnthropicUsageFrame(withDetail, true)
		f.mergeCacheState(&st)
		st.finalize()
	})) // 有明细
	require.Zero(t, testing.AllocsPerRun(100, func() {
		var st anthropicCacheState
		f, _ := scanAnthropicUsageFrame(noDetail, true)
		f.mergeCacheState(&st)
	})) // 无明细
	require.Zero(t, testing.AllocsPerRun(100, func() {
		var st anthropicCacheState
		f, _ := scanAnthropicUsageFrame(nonObject, true)
		f.mergeCacheState(&st)
	})) // cache_creation 非对象
}

// 非流式与流式同源：it/ot/tt/cr/cc/cc1h 与流式 start+finalize 逐值一致；
// 病态数值一律按缺失（不截断），规范整数字符串不变。
func TestAnthropicUsageFromResponseTTL(t *testing.T) {
	// §PERF6.1 #20
	body := func(usage string) []byte {
		return []byte(`{"id":"m1","type":"message","role":"assistant","content":[],"usage":` + usage + `}`)
	}

	// 规范整数 + 明细：cc/cc1h 与流式一致（total=700 > 明细和 500）。
	u := anthropicUsageFromResponse(body(`{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":7,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`))
	require.Equal(t, int64(10), u.it)
	require.Equal(t, int64(20), u.ot)
	require.Equal(t, int64(30), u.tt)
	require.Equal(t, int64(7), u.cr)
	require.Equal(t, int64(700), u.cc)
	require.Equal(t, int64(300), u.cc1h)

	// total=null + 明细 200/300 → cc=500、cc1h=300（I1 回归：null 按缺失，不吞明细）。
	u = anthropicUsageFromResponse(body(`{"cache_creation_input_tokens":null,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`))
	require.Equal(t, int64(500), u.cc)
	require.Equal(t, int64(300), u.cc1h)

	// 病态 total（浮点/指数/bool/超 int64/\u 转义数字串）→ 扫描视为缺失，明细兜底。
	for _, bad := range []string{`12.5`, `1e3`, `true`, `18446744073709551616`, `"1\u0032"`} {
		u = anthropicUsageFromResponse(body(`{"cache_creation_input_tokens":` + bad + `,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`))
		require.Equal(t, int64(500), u.cc, "病态 total %s → 缺失（明细和兜底，不截断）", bad)
		require.Equal(t, int64(300), u.cc1h)
	}

	// 字符串整数 "500" 逐值不变（与 scanIntValueOK 接受域一致）。
	u = anthropicUsageFromResponse(body(`{"cache_creation_input_tokens":"500","cache_creation":null}`))
	require.Equal(t, int64(500), u.cc, "普通字符串整数仍解析")
	require.Zero(t, u.cc1h, "null 明细 → 0")

	// cr 同源扫描：字符串整数 "7" 解析为 7（不再是 gjson 专属语义）。
	u = anthropicUsageFromResponse(body(`{"cache_read_input_tokens":"7","cache_creation_input_tokens":1}`))
	require.Equal(t, int64(7), u.cr, "字符串整数 cr 解析")
}

// 跨路径等价：同一 usage 对象（流式 start 单帧 + finalize vs 非流式）逐值
// 断言 it/ot/tt/cr/cc/cc1h/tools——两车道同源的判别用例，防将来各改一边。
// 8 组 payload：①规范 ②无明细 ③total<details ④total=null+明细 ⑤浮点 ⑥1e3
// ⑦数组 ⑧字符串。
func TestAnthropicCacheTTLCrossPathEquivalence(t *testing.T) {
	// §PERF6.1 #22
	payloads := []struct {
		name  string
		usage string
	}{
		{"规范", `{"input_tokens":10,"output_tokens":4,"cache_read_input_tokens":5,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300},"server_tool_use":{"web_search_requests":3,"web_fetch_requests":2}}`},
		{"无明细", `{"input_tokens":10,"output_tokens":4,"cache_creation_input_tokens":700}`},
		{"total<details", `{"input_tokens":10,"output_tokens":4,"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":300}}`},
		{"total=null+明细", `{"input_tokens":10,"output_tokens":4,"cache_creation_input_tokens":null,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`},
		{"浮点", `{"input_tokens":10,"output_tokens":4,"cache_creation_input_tokens":12.5,"cache_creation":{"ephemeral_5m_input_tokens":1e3,"ephemeral_1h_input_tokens":300}}`},
		{"1e3", `{"input_tokens":10,"output_tokens":4,"cache_creation_input_tokens":1e3}`},
		{"数组", `[1,2,3]`},
		{"字符串", `"usage-not-object"`},
	}
	for _, p := range payloads {
		t.Run(p.name, func(t *testing.T) {
			// 流式：同一 usage 既作 message_start 帧（it/cr/cc/明细/tools 入状态）
			// 又作 message_delta 帧（ot + 扁平累计）→ 出口 finalize 一次。
			var st anthropicCacheState
			var streamTools domain.ToolCallCounts
			var streamIT, streamOT, streamCR int64
			if f, ok := scanAnthropicUsageFrame(anthStartFrame(p.usage), true); ok {
				streamIT, streamCR = f.it, f.cr
				f.mergeCacheState(&st)
				f.mergeToolUse(&streamTools)
			}
			if f, ok := scanAnthropicUsageFrame(anthDeltaFrame(p.usage), false); ok {
				streamOT = f.ot
				f.mergeCacheState(&st)
				f.mergeToolUse(&streamTools)
			}
			streamCC, streamCC1h := st.finalize()

			// 非流式体：usage 在顶层（真实 Messages 响应形态）。
			u := anthropicUsageFromResponse([]byte(`{"id":"m1","type":"message","usage":` + p.usage + `}`))
			require.Equal(t, streamIT, u.it, "跨路径 it 必须相等")
			require.Equal(t, streamOT, u.ot, "跨路径 ot 必须相等")
			require.Equal(t, u.it+u.ot, u.tt, "非流式 tt = it+ot")
			require.Equal(t, streamCR, u.cr, "跨路径 cr 必须相等")
			require.Equal(t, streamCC, u.cc, "跨路径 cc 必须相等")
			require.Equal(t, streamCC1h, u.cc1h, "跨路径 cc1h 必须相等")
			require.Equal(t, streamTools, u.tools, "跨路径 tools 必须相等")
		})
	}
}

// 保留 gold 期望不改：buildLog 只归一新列——cc1h 钳到 [0, max(u.cc,0)]；
// 既有 CacheCreationTokens 落值行为（u.cc 原样）不变。
func TestBuildLogCacheTTLClamp(t *testing.T) {
	// §PERF6.1 #25
	p := &Proxy{}
	cases := []struct {
		name     string
		cc       int64
		cc1h     int64
		wantCC   int64
		wantCC1h int64
	}{
		{"常规", 500, 300, 500, 300},
		{"cc1h > cc → 钳到 cc", 100, 300, 100, 100},
		{"cc1h 负 → 0", 500, -7, 500, 0},
		{"cc 负 → 新列 0（既有列原样）", -5, 3, -5, 0},
		{"无 1h", 500, 0, 500, 0},
		{"全零", 0, 0, 0, 0},
		{"cc1h 独立负 + cc 正常", 500, -1, 500, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := p.buildLog("r1", 1, 2, "m", "", domain.FormatAnthropic, 200, domain.ErrNone,
				usageTuple{cc: tc.cc, cc1h: tc.cc1h}, time.Now())
			require.Equal(t, tc.wantCC, l.CacheCreationTokens, "既有列落值行为不变（u.cc 原样）")
			require.Equal(t, tc.wantCC1h, l.CacheCreation1hTokens)
		})
	}
}

// quality Tokens 汇总不含 cc1h（cc1h ⊆ cc，加了即双计）。
func TestQualityAdapterTokensExcludeCacheTTL(t *testing.T) {
	o := dispatchBase("id-ttl")
	o.Commit = CommitResponseStarted
	o.Result = ResultSuccess
	o.HTTPStatus = 200
	o.Terminal = true
	o.BusinessFrameSent = true
	o.Usage = AttemptUsage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 3, CacheCreationTokens: 8, CacheCreation1hTokens: 6}
	obs, ok := AdaptOutcomeToObservation(o)
	require.True(t, ok)
	require.Equal(t, int64(10+5+3+8), obs.Tokens, "cc1h 不得进入 Tokens（双计）")
	require.Equal(t, int64(8), obs.CacheCreationTokens, "明细字段照常透出")
}
