// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// Anthropic 缓存写 TTL（5m/1h）采集面（spec 2026-12-01-cache-ttl-billing §6.1
// #1–#9 / R1.4b / R1.5 + #17 + #19）。
//
// 全部用真实上游 JSON 形态构造（不得结构体 marshal 自证）；流式路径逐帧走生产
// 入口（message_start → anthropicStartUsage，message_delta →
// anthropicUsageInterval + applyAnthropicCacheState），出口 finalize 一次——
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

// mergeAnthropicStream 按车道规则合并一串帧：start 帧走 anthropicStartUsage
// （明细在此帧入状态），其余帧按 delta 形态只并入扁平 total；返回出口 finalize
// 的 cc/cc1h（禁止帧内 finalize 的回归面）。
func mergeAnthropicStream(t *testing.T, frames ...[]byte) (cc, cc1h int64) {
	t.Helper()
	var st anthropicCacheState
	for _, f := range frames {
		if u, ok := anthropicStartUsage(f, &st); ok {
			_ = u
			continue
		}
		if raw, ok := anthropicUsageInterval(f, false); ok {
			applyAnthropicCacheState(&st, raw)
		}
	}
	return st.finalize()
}

// #1 扁平 total=700 + 明细 5m=200/1h=300 → cc=700、cc1h=300；unattributed
// （cc−cc1h=400）按 5m 价（F2 正向结论：总量 ≠ 明细和）。
func TestAnthropicCacheTTLOneHour(t *testing.T) {
	start := anthStartFrame(`{"input_tokens":10,"cache_read_input_tokens":5,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`)
	var st anthropicCacheState
	u, ok := anthropicStartUsage(start, &st)
	require.True(t, ok)
	require.Equal(t, int64(10), u.it)
	require.Equal(t, int64(5), u.cr)
	cc, cc1h := st.finalize()
	require.Equal(t, int64(700), cc, "cc = 扁平 total（> 明细和）")
	require.Equal(t, int64(300), cc1h)
	require.Equal(t, int64(400), cc-cc1h, "unattributed 部分按 5m 价（R1.3）")
}

// #2 只有明细（total 缺失）→ cc=明细和；随后 delta 首帧扁平 total=0 **不得**
// 清零（I-2 回归 / PR #32073 同型）。
func TestAnthropicCacheTTLTotalMissing(t *testing.T) {
	start := anthStartFrame(`{"input_tokens":1,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`)
	cc, cc1h := mergeAnthropicStream(t, start, anthDeltaFrame(`{"output_tokens":20,"cache_creation_input_tokens":0}`))
	require.Equal(t, int64(500), cc, "max(扁平 0, 明细和 500)")
	require.Equal(t, int64(300), cc1h, "delta 扁平 0 不得清零 1h 明细")
}

// #3 total=100 < 明细 1h=300 → cc=300（取明细和，不吞明细）、cc1h=300
// （v4 的「钳 cc1h≤total」已废）。
func TestAnthropicCacheTTLTotalLessThanDetails(t *testing.T) {
	start := anthStartFrame(`{"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":300}}`)
	cc, cc1h := mergeAnthropicStream(t, start)
	require.Equal(t, int64(300), cc)
	require.Equal(t, int64(300), cc1h)
	require.Zero(t, cc-cc1h, "total<明细和时 5m 分量 0（不吞明细）")
}

// #4 无 cache_creation 对象 → cc=扁平 total、cc1h=0。
func TestAnthropicCacheTTLAbsent(t *testing.T) {
	start := anthStartFrame(`{"input_tokens":10,"cache_creation_input_tokens":700}`)
	cc, cc1h := mergeAnthropicStream(t, start, anthDeltaFrame(`{"output_tokens":5,"cache_creation_input_tokens":700}`))
	require.Equal(t, int64(700), cc)
	require.Zero(t, cc1h)
}

// #5 明细键 null/true/{}/浮点/指数/非十进制串 → 保留旧值；扁平 total 与明细键的
// 引号十进制串都按 scanIntValue 接受域解析（"500" → 500）。
func TestAnthropicCacheTTLNonNumeric(t *testing.T) {
	start := anthStartFrame(`{"cache_creation_input_tokens":500,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`)
	var st anthropicCacheState
	require.True(t, func() bool { _, ok := anthropicStartUsage(start, &st); return ok }())

	// 重复 start（上游重发/重连）带病态明细值：presence 但不可解析 → 保留旧值；
	// 扁平 total 用引号数字 → 按接受域解析且只增不减。
	again := anthStartFrame(`{"cache_creation_input_tokens":"600","cache_creation":{"ephemeral_5m_input_tokens":null,"ephemeral_1h_input_tokens":true}}`)
	applyAnthropicCacheState(&st, mustUsageInterval(t, again, true))
	cc, cc1h := st.finalize()
	require.Equal(t, int64(600), cc, "引号数字 total 解析（scanIntValue 接受域）")
	require.Equal(t, int64(300), cc1h, "null/bool 明细不可解析 → 保留旧值")

	// 拒绝域：浮点 / 对象 / 数组 / 指数 / bool / 非十进制串形态的明细值保留旧值
	// （引号十进制串 **不** 在拒绝域——见下面的接受域子用例）。
	for _, bad := range []string{`12.5`, `{}`, `[1]`, `1e3`, `true`, `"abc"`, `"2e3"`} {
		st = anthropicCacheState{}
		require.True(t, func() bool { _, ok := anthropicStartUsage(start, &st); return ok }())
		frame := anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":` + bad + `,"ephemeral_1h_input_tokens":300}}`)
		applyAnthropicCacheState(&st, mustUsageInterval(t, frame, true))
		cc, cc1h = st.finalize()
		require.Equal(t, int64(500), cc, "明细值 %s：旧 5m 保留 + 1h 300", bad)
		require.Equal(t, int64(300), cc1h)
	}

	// 接受域：明细键与扁平 total 同源 scanIntValue ⇒ 引号十进制串按整数解析并
	// 覆盖旧值。用不同于旧 5m=200 的 "999" 才能判别「解析覆盖」（cc=999+300）
	// 与「保留旧值」（cc=200+300）。
	st = anthropicCacheState{}
	require.True(t, func() bool { _, ok := anthropicStartUsage(start, &st); return ok }())
	quoted := anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":"999","ephemeral_1h_input_tokens":300}}`)
	applyAnthropicCacheState(&st, mustUsageInterval(t, quoted, true))
	cc, cc1h = st.finalize()
	require.Equal(t, int64(1299), cc, "引号十进制明细被解析覆盖（不是保留旧值）")
	require.Equal(t, int64(300), cc1h)
}

// mustUsageInterval 取 message.usage / 顶层 usage 的原始区间（测试辅助）。
func mustUsageInterval(t *testing.T, frame []byte, inMessage bool) []byte {
	t.Helper()
	raw, ok := anthropicUsageInterval(frame, inMessage)
	require.True(t, ok, "帧必须含 usage 对象: %s", frame)
	return raw
}

// #6 跨帧 presence（I1/I2/I-2 守门）：真实 delta 形态只带扁平 total，明细保留；
// 0/递减不清零；递增只上调 cc。
func TestAnthropicCacheTTLPresenceAcrossFrames(t *testing.T) {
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

// #7 负明细不计入明细和、cc 非负；MaxInt64 双键饱和不回绕；饱和边界不吞 5m。
func TestAnthropicCacheTTLNegativeDetail(t *testing.T) {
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

// #9 重复 message_start（上游重连/重发）：明细键 presence 覆盖（last-wins）、
// 缺键保留第一帧；同一 JSON 重复键按 scanKeyValue 首现语义。
func TestAnthropicCacheTTLDuplicateStart(t *testing.T) {
	var st anthropicCacheState
	first := anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`)
	second := anthStartFrame(`{"cache_creation":{"ephemeral_5m_input_tokens":50}}`)
	require.True(t, func() bool { _, ok := anthropicStartUsage(first, &st); return ok }())
	require.True(t, func() bool { _, ok := anthropicStartUsage(second, &st); return ok }())
	cc, cc1h := st.finalize()
	require.Equal(t, int64(350), cc, "5m 被第二帧 50 覆盖，1h 缺键保留 300 → 明细和 350")
	require.Equal(t, int64(300), cc1h)

	// 同一 JSON 重复键：scanKeyValue 取首现（文档写明；形如 upstream 不应产生）。
	dup := mustUsageInterval(t, []byte(`{"usage":{"cache_creation_input_tokens":10,"cache_creation_input_tokens":99}}`), false)
	var dupSt anthropicCacheState
	applyAnthropicCacheState(&dupSt, dup)
	dupCC, _ := dupSt.finalize()
	require.Equal(t, int64(10), dupCC, "重复键取首现（scanKeyValue 语义）")
}

// #8 三态零分配（R1.5）。
func TestAnthropicCacheTTLZeroAllocs(t *testing.T) {
	withDetail := anthStartFrame(`{"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`)
	noDetail := anthStartFrame(`{"cache_creation_input_tokens":700}`)
	nonObject := anthStartFrame(`{"cache_creation_input_tokens":700,"cache_creation":null}`)
	usage := mustUsageInterval(t, withDetail, true)
	usageNoDetail := mustUsageInterval(t, noDetail, true)
	usageNonObject := mustUsageInterval(t, nonObject, true)

	require.Zero(t, testing.AllocsPerRun(100, func() {
		var st anthropicCacheState
		applyAnthropicCacheState(&st, usage)
	})) // 有明细
	require.Zero(t, testing.AllocsPerRun(100, func() {
		var st anthropicCacheState
		applyAnthropicCacheState(&st, usageNoDetail)
	})) // 无明细
	require.Zero(t, testing.AllocsPerRun(100, func() {
		var st anthropicCacheState
		applyAnthropicCacheState(&st, usageNonObject)
	})) // cache_creation 非对象
	require.Zero(t, testing.AllocsPerRun(100, func() { anthropicStartUsage(withDetail, nil) }))
	require.Zero(t, testing.AllocsPerRun(100, func() {
		var st anthropicCacheState
		applyAnthropicCacheState(&st, usage)
		st.finalize()
	}))
	require.Zero(t, testing.AllocsPerRun(100, func() { scanFieldInt64OK(usage, cacheCreationInputTokensKeyBytes) }))
}

// #9 非流式与流式同规则：it/ot/tt/cr 保持 gjson；cc/cc1h 走扫描状态机——
// null/浮点/1e3/bool/超 int64/\u 转义串 → 缺失（不截断），规范整数字符串不变。
func TestAnthropicUsageFromResponseTTL(t *testing.T) {
	body := func(usage string) []byte {
		return []byte(`{"id":"m1","type":"message","role":"assistant","content":[],"usage":` + usage + `}`)
	}

	// 规范整数 + 明细：cc/cc1h 与流式一致（total=700 > 明细和 500）。
	it, ot, tt, cr, cc, cc1h := anthropicUsageFromResponse(body(`{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":7,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`))
	require.Equal(t, int64(10), it)
	require.Equal(t, int64(20), ot)
	require.Equal(t, int64(30), tt)
	require.Equal(t, int64(7), cr)
	require.Equal(t, int64(700), cc)
	require.Equal(t, int64(300), cc1h)

	// total=null + 明细 200/300 → cc=500、cc1h=300（I1 回归：null 按缺失，不吞明细）。
	_, _, _, _, cc, cc1h = anthropicUsageFromResponse(body(`{"cache_creation_input_tokens":null,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`))
	require.Equal(t, int64(500), cc)
	require.Equal(t, int64(300), cc1h)

	// 病态 total（浮点/指数/bool/超 int64/\u 转义数字串）→ 扫描视为缺失，明细兜底。
	for _, bad := range []string{`12.5`, `1e3`, `true`, `18446744073709551616`, `"1\u0032"`} {
		_, _, _, _, cc, cc1h = anthropicUsageFromResponse(body(`{"cache_creation_input_tokens":` + bad + `,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`))
		require.Equal(t, int64(500), cc, "病态 total %s → 缺失（明细和兜底，不截断）", bad)
		require.Equal(t, int64(300), cc1h)
	}

	// 字符串整数 "500" 逐值不变（与 scanIntValue 接受域一致）。
	_, _, _, _, cc, cc1h = anthropicUsageFromResponse(body(`{"cache_creation_input_tokens":"500","cache_creation":null}`))
	require.Equal(t, int64(500), cc, "普通字符串整数仍解析")
	require.Zero(t, cc1h, "null 明细 → 0")

	// it/ot/tt/cr 维持 gjson 语义（病态截断不迁移）：total 是整数 700 以外的
	// input 保留 gjson 行为——这里只钉规范值，避免把 gjson 病态行为写成契约。
	_, _, _, cr, _, _ = anthropicUsageFromResponse(body(`{"cache_read_input_tokens":"7","cache_creation_input_tokens":1}`))
	require.Equal(t, int64(7), cr, "cr 仍 gjson（字符串数字解析）")
}

// R1.4b 跨路径等价：同一 usage 对象（流式 start 单帧 + finalize vs 非流式）的
// cc/cc1h 必须逐值相等——两车道同源的判别用例，防将来各改一边。
func TestAnthropicCacheTTLCrossPathEquivalence(t *testing.T) {
	cases := []string{
		// 规范整数
		`{"input_tokens":10,"cache_read_input_tokens":5,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`,
		// 明细缺失
		`{"input_tokens":10,"cache_creation_input_tokens":700}`,
		// total < 明细和
		`{"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":300}}`,
		// total=null + 明细
		`{"cache_creation_input_tokens":null,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`,
		// 浮点 / 1e3
		`{"cache_creation_input_tokens":12.5,"cache_creation":{"ephemeral_5m_input_tokens":1e3,"ephemeral_1h_input_tokens":300}}`,
		// 数组 / 字符串形态的 usage 子对象（外层拼装另行处理）
		`[1,2,3]`,
		`"usage-not-object"`,
	}
	for _, usage := range cases {
		start := anthStartFrame(usage)
		var st anthropicCacheState
		_, streamOK := anthropicStartUsage(start, &st)
		var streamCC, streamCC1h int64
		if streamOK {
			streamCC, streamCC1h = st.finalize()
		}
		// 非流式体：usage 在顶层（真实 Messages 响应形态）。
		body := []byte(`{"id":"m1","type":"message","usage":` + usage + `}`)
		_, _, _, _, nonStreamCC, nonStreamCC1h := anthropicUsageFromResponse(body)
		require.Equalf(t, nonStreamCC, streamCC, "跨路径 cc 必须相等: %s", usage)
		require.Equalf(t, nonStreamCC1h, streamCC1h, "跨路径 cc1h 必须相等: %s", usage)
	}
}

// #17 buildLog 只归一新列：cc1h 钳到 [0, max(u.cc,0)]；既有 CacheCreationTokens
// 落值行为（u.cc 原样）不变。
func TestBuildLogCacheTTLClamp(t *testing.T) {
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

// #19 quality Tokens 汇总不含 cc1h（cc1h ⊆ cc，加了即双计）。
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
