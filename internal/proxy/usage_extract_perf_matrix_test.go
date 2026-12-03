// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// Anthropic 单遍扫描行为矩阵（spec 2026-12-03-cache-ttl-perf §6.1 的
// #2/#3/#5/#6/#7/#9/#12/#19/#21/#23/#24/#29；其余标签落在
// usage_extract_test.go / usage_extract_cache_ttl_test.go /
// usage_extract_tools_test.go / cache_ttl_lanes_test.go）。
//
// 本文件是矩阵 payload 字面量的集中处（§5.2）——一次性 oracle 差分（§6.5）以这里
// 的语料为准。

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// perfScanDelta 扫描 delta/非流式形态的 usage。
func perfScanDelta(t *testing.T, usage string) (anthropicUsageFrame, bool) {
	t.Helper()
	return scanAnthropicUsageFrame([]byte(`{"type":"message_delta","usage":`+usage+`}`), false)
}

// perfScanStart 扫描 start 形态的 usage。
func perfScanStart(t *testing.T, usage string) (anthropicUsageFrame, bool) {
	t.Helper()
	return scanAnthropicUsageFrame([]byte(`{"type":"message_start","message":{"usage":`+usage+`}}`), true)
}

// 矩阵 #2 delta/非流式定位：usage 缺失/null → false；`{}`→true 全 0；
// `[]`→true 全 0；数组-of-object → 全 0；usage 值后续兄弟键截断 → 已解析 usage 保留。
func TestAnthropicUsageFrameDeltaLocate(t *testing.T) {
	// §PERF6.1 #2
	// 缺失 / 显式 null → false（调用方保留此前值）。
	for _, frame := range [][]byte{
		[]byte(`{"type":"message_delta","delta":{}}`),
		[]byte(`{"type":"message_delta","usage":null}`),
		[]byte(`{"type":"message_delta"}`),
	} {
		_, ok := scanAnthropicUsageFrame(frame, false)
		require.False(t, ok, "usage 缺失/null → false: %s", frame)
	}
	for _, frame := range [][]byte{
		[]byte(`{"type":"message_delta","usage":{}}`),
		[]byte(`{"type":"message_delta","usage":[]}`),
		[]byte(`{"type":"message_delta","usage":[{"input_tokens":10}]}`),
		[]byte(`{"type":"message_delta","usage":[1,2,3]}`),
	} {
		f, ok := scanAnthropicUsageFrame(frame, false)
		require.True(t, ok, "数组/空对象 → true 零字段: %s", frame)
		require.Zero(t, f.it+f.ot+f.cr+f.cc)
	}
	// usage 值后续兄弟键截断 → 已解析 usage 保留（定位在 usage 处已闭合）。
	f, ok := scanAnthropicUsageFrame([]byte(`{"type":"message_delta","usage":{"input_tokens":10},"x":`), false)
	require.True(t, ok)
	require.Equal(t, int64(10), f.it)
}

// 矩阵 #3 帧内重复 usage 键 → 首现（scanKeyValue 语义）。
func TestAnthropicUsageFrameDuplicateUsageKey(t *testing.T) {
	// §PERF6.1 #3
	f, ok := scanAnthropicUsageFrame([]byte(
		`{"type":"message_delta","usage":{"input_tokens":10},"usage":{"input_tokens":99}}`), false)
	require.True(t, ok)
	require.Equal(t, int64(10), f.it, "重复顶层 usage 键取首现")

	// start 形态同理：message 内重复 usage 键取首现。
	fs, ok := scanAnthropicUsageFrame([]byte(
		`{"type":"message_start","message":{"usage":{"input_tokens":7},"usage":{"input_tokens":70}}}`), true)
	require.True(t, ok)
	require.Equal(t, int64(7), fs.it)
}

// 矩阵 #5 键前缀干扰/嵌套同名键不误取；`"input\u005ftokens":10` → 0
// （escaped key 按原始字节比较，不 unescape——与旧流式一致、与旧非流式 gjson
// 的 10 差异见 §4.6/oracle）。
func TestAnthropicUsageFrameKeyPrefix(t *testing.T) {
	// §PERF6.1 #5
	f, ok := perfScanDelta(t, `{"input_tokens_extra":5,"input_tokens":7,"output_tokens":2}`)
	require.True(t, ok)
	require.Equal(t, int64(7), f.it, "更长键名不误命中 input_tokens")
	require.Equal(t, int64(2), f.ot)

	// 嵌套同名键不参与顶层（容器内部才解析明细键）。
	f, ok = perfScanDelta(t, `{"input_tokens":7,"cache_creation":{"input_tokens":99,"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300},"output_tokens":2}`)
	require.True(t, ok)
	require.Equal(t, int64(7), f.it, "嵌套 input_tokens 不覆盖顶层")
	require.Equal(t, int64(200), f.fiveMin)
	require.Equal(t, int64(300), f.oneHour)

	// escaped key：原始字节比较 → 不命中。
	f, ok = perfScanDelta(t, `{"input\u005ftokens":10,"cache_read_input_tokens":7}`)
	require.True(t, ok)
	require.Zero(t, f.it, "escaped key 不展开 → input_tokens 缺失")
	require.Equal(t, int64(7), f.cr, "其余顶层键照常解析")
}

// 矩阵 #6 重复键首现：it 10→999 得 10；cc 0→500 得 0（首现位在解析前置位）。
func TestAnthropicUsageFrameDuplicateKey(t *testing.T) {
	// §PERF6.1 #6
	f, ok := perfScanDelta(t, `{"input_tokens":10,"input_tokens":999}`)
	require.True(t, ok)
	require.Equal(t, int64(10), f.it, "重复键取首现（不是末现覆盖）")

	f, ok = perfScanDelta(t, `{"cache_creation_input_tokens":0,"cache_creation_input_tokens":500}`)
	require.True(t, ok)
	require.Equal(t, int64(0), f.cc, "显式 0 首现 → 后现 500 忽略")
	require.True(t, f.ccSet, "首现解析成功 → presence 位为 true")
	var st anthropicCacheState
	f.mergeCacheState(&st)
	cc, _ := st.finalize()
	require.Zero(t, cc)

	// 明细重复键首现（交叉验证 #12 的容器内规则）。
	f, ok = perfScanDelta(t, `{"cache_creation":{"ephemeral_1h_input_tokens":300,"ephemeral_1h_input_tokens":1}}`)
	require.True(t, ok)
	require.Equal(t, int64(300), f.oneHour)
	require.True(t, f.oneHourSet)
}

// 矩阵 #7 首现解析失败 + 后现可解析：首现已占位 → 后现忽略（保守少收）。
func TestAnthropicUsageFrameFirstSeenInvalid(t *testing.T) {
	// §PERF6.1 #7
	f, ok := perfScanDelta(t, `{"input_tokens":null,"input_tokens":10}`)
	require.True(t, ok)
	require.Zero(t, f.it, "首现 null 不可解析 → 后现 10 忽略")

	f, ok = perfScanDelta(t, `{"cache_creation_input_tokens":null,"cache_creation_input_tokens":500}`)
	require.True(t, ok)
	require.False(t, f.ccSet, "首现 null → presence 位 false")
	var st anthropicCacheState
	f.mergeCacheState(&st)
	cc, cc1h := st.finalize()
	require.Zero(t, cc, "cc 保持旧值（0）")
	require.Zero(t, cc1h)

	// start 形态：message.usage 内同款首现语义。
	fs, ok := perfScanStart(t, `{"cache_read_input_tokens":null,"cache_read_input_tokens":9}`)
	require.True(t, ok)
	require.Zero(t, fs.cr)
}

// 矩阵 #9 缺逗号：`{"input_tokens":10 "output_tokens":5}` → it=10、ot=0
// （首键后保守退出）；与旧流式的差异（start cr=7→0、delta ot=5→0）见 §6.5
// oracle 期望对。
func TestAnthropicUsageFrameMissingComma(t *testing.T) {
	// §PERF6.1 #9
	f, ok := perfScanDelta(t, `{"input_tokens":10 "output_tokens":5}`)
	require.True(t, ok)
	require.Equal(t, int64(10), f.it)
	require.Zero(t, f.ot, "缺逗号后保守退出（ot 少收）")

	// start 变体：旧流式 cr=7，新扫描 cr=0。
	fs, ok := perfScanStart(t, `{"input_tokens":10 "cache_read_input_tokens":7}`)
	require.True(t, ok)
	require.Equal(t, int64(10), fs.it)
	require.Zero(t, fs.cr, "缺逗号后保守退出（cr 少收）")

	// delta 变体：旧 delta ot=5，新 delta ot=0（首字段是 input_tokens 时 ot 缺失）。
	fd, ok := perfScanDelta(t, `{"input_tokens":10 "output_tokens":5}`)
	require.True(t, ok)
	require.Zero(t, fd.ot)
}

// 矩阵 #12 容器重复键首现：null 后对象 → 缺失；对象后 null → 首现对象生效。
func TestAnthropicUsageFrameDuplicateContainer(t *testing.T) {
	// §PERF6.1 #12
	// cache_creation：null 首现（非对象，不下钻），后现对象忽略。
	f, ok := perfScanDelta(t, `{"cache_creation":null,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`)
	require.True(t, ok)
	require.False(t, f.fiveMinSet)
	require.False(t, f.oneHourSet)

	// cache_creation：对象首现生效，后现 null 忽略。
	f, ok = perfScanDelta(t, `{"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300},"cache_creation":null}`)
	require.True(t, ok)
	require.Equal(t, int64(200), f.fiveMin)
	require.Equal(t, int64(300), f.oneHour)

	// server_tool_use：null 后对象 → 两键缺失。
	f, ok = perfScanDelta(t, `{"server_tool_use":null,"server_tool_use":{"web_search_requests":3}}`)
	require.True(t, ok)
	require.False(t, f.webSet)

	// server_tool_use：对象后 null → 首现对象生效。
	f, ok = perfScanDelta(t, `{"server_tool_use":{"web_search_requests":3,"web_fetch_requests":2},"server_tool_use":null}`)
	require.True(t, ok)
	require.Equal(t, int64(3), f.web)
	require.Equal(t, int64(2), f.fetch)
}

// 矩阵 #19 mergeToolUse 跨帧显式 0 覆盖、缺失保留。
func TestAnthropicServerToolUseMerge(t *testing.T) {
	// §PERF6.1 #19
	var dst domain.ToolCallCounts
	f, ok := perfScanDelta(t, `{"server_tool_use":{"web_search_requests":2,"web_fetch_requests":1}}`)
	require.True(t, ok)
	f.mergeToolUse(&dst)
	require.Equal(t, int64(2), dst.WebSearch)
	require.Equal(t, int64(1), dst.WebFetch)

	// 显式 0 覆盖 web，fetch 缺失保留。
	f, ok = perfScanDelta(t, `{"server_tool_use":{"web_search_requests":0}}`)
	require.True(t, ok)
	f.mergeToolUse(&dst)
	require.Zero(t, dst.WebSearch, "显式 0 覆盖")
	require.Equal(t, int64(1), dst.WebFetch, "缺失保留旧值")

	// 负值覆盖（presence 语义：递减按最后值）。
	f, ok = perfScanDelta(t, `{"server_tool_use":{"web_fetch_requests":-3}}`)
	require.True(t, ok)
	f.mergeToolUse(&dst)
	require.Equal(t, int64(-3), dst.WebFetch)

	// 容器缺失/非对象 → 零变化。
	before := dst
	f, ok = perfScanDelta(t, `{"output_tokens":1}`)
	require.True(t, ok)
	f.mergeToolUse(&dst)
	require.Equal(t, before, dst)
}

// 矩阵 #21 非流式 usage 缺失/null → 全 0；`[]` → 全 0 且 tools 空；`"x"` → 全 0。
func TestAnthropicUsageFromResponseMissing(t *testing.T) {
	// §PERF6.1 #21
	for _, body := range [][]byte{
		[]byte(`{"id":"m","type":"message","content":[]}`),
		[]byte(`{"id":"m","type":"message","usage":null}`),
		[]byte(`{"id":"m","type":"message","usage":"x"}`),
		[]byte(`{"id":"m","type":"message","usage":7}`),
	} {
		u := anthropicUsageFromResponse(body)
		require.Zerof(t, u.it+u.ot+u.tt+u.cr+u.cc+u.cc1h, "usage 缺失/null/非对象 → 全 0: %s", body)
		require.Zerof(t, u.tools.Total(), "tools 空: %s", body)
	}
	u := anthropicUsageFromResponse([]byte(`{"id":"m","type":"message","usage":[]}`))
	require.Zero(t, u.it+u.ot+u.tt+u.cr+u.cc+u.cc1h)
	require.Zero(t, u.tools.Total())
}

// 矩阵 #23 接受域统一期望表（§4.6 行 → 表格测试）：规范/浮点/1e3/字符串浮点/
// 转义串/饱和溢出/bool/null+明细 → it/ot/tt/cr/cc/cc1h/tools 逐值。
func TestAnthropicUsageFromResponseAcceptanceMatrix(t *testing.T) {
	// §PERF6.1 #23
	cases := []struct {
		name  string
		usage string
		want  usageTuple
	}{
		{
			"规范",
			`{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":7,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`,
			usageTuple{it: 10, ot: 20, tt: 30, cr: 7, cc: 700, cc1h: 300},
		},
		{"浮点", `{"input_tokens":12.5,"output_tokens":1.0}`, usageTuple{}},
		{"1e3", `{"input_tokens":1e3,"output_tokens":1}`, usageTuple{ot: 1, tt: 1}},
		{"字符串浮点", `{"input_tokens":"12.5"}`, usageTuple{}},
		{"转义串", `{"input_tokens":"1\u0032"}`, usageTuple{}},
		{"饱和溢出", `{"input_tokens":9223372036854775808}`, usageTuple{}},
		{"负饱和", `{"input_tokens":-18446744073709551616}`, usageTuple{}},
		{"bool", `{"input_tokens":true,"output_tokens":false}`, usageTuple{}},
		{
			"null+明细",
			`{"input_tokens":null,"output_tokens":null,"cache_creation_input_tokens":null,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}`,
			usageTuple{cc: 500, cc1h: 300},
		},
		{"普通字符串整数", `{"input_tokens":"10","output_tokens":"20"}`, usageTuple{it: 10, ot: 20, tt: 30}},
		{"+3 接受", `{"input_tokens":+3}`, usageTuple{it: 3, tt: 3}},
		{"007/-0 接受", `{"input_tokens":007,"output_tokens":-0}`, usageTuple{it: 7, tt: 7}},
		{"escaped key", `{"input\u005ftokens":10,"cache_read_input_tokens":7}`, usageTuple{cr: 7}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := anthropicUsageFromResponse([]byte(`{"id":"m","type":"message","usage":` + tc.usage + `}`))
			require.Equal(t, tc.want, u, "非流式接受域逐值")
		})
	}
}

// 矩阵 #24 body 级容差三列小表（旧流式 / 旧非流式 gjson / 新扫描；期望写死）：
//
//	| payload | 旧流式 | 旧非流式 gjson | 新扫描 |
//	| 非法前缀 | ok=false 全 0 | Type!=JSON 全 0（tools 独立扫描=3/2） | 全采（多收方向，已裁决接受）|
//	| BOM 前缀 | 全 0 | it=10,ot=5,tt=15（gjson 容忍 BOM） | 全 0（少收方向）|
func TestAnthropicUsageFromResponseBodyTolerance(t *testing.T) {
	// §PERF6.1 #24
	// 非法前缀：扫描器不要求整包 JSON 合法 → 顶层 usage 定位成功 → 全采。
	illegalPrefix := []byte(`{"x":@@@,"usage":{"input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":700,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300},"server_tool_use":{"web_search_requests":3,"web_fetch_requests":2}}}`)
	u := anthropicUsageFromResponse(illegalPrefix)
	require.Equal(t, int64(10), u.it, "多收方向：it 采集")
	require.Equal(t, int64(5), u.ot)
	require.Equal(t, int64(15), u.tt)
	require.Zero(t, u.cr)
	require.Equal(t, int64(700), u.cc)
	require.Equal(t, int64(300), u.cc1h)
	require.Equal(t, int64(3), u.tools.WebSearch)
	require.Equal(t, int64(2), u.tools.WebFetch)

	// BOM 前缀：顶层首字节非 '{' → 无 usage → 全 0（少收方向）。
	bomPrefix := append([]byte("\xEF\xBB\xBF"), []byte(`{"usage":{"input_tokens":10,"output_tokens":5}}`)...)
	u = anthropicUsageFromResponse(bomPrefix)
	require.Zero(t, u.it+u.ot+u.tt+u.cr+u.cc+u.cc1h, "少收方向：BOM 前缀 → 全 0")
	require.Zero(t, u.tools.Total())
}

// 矩阵 #29 零分配硬门（R6 全清单）：scan start/delta/non-stream、mergeCacheState、
// mergeToolUse、cache_creation 非对象、截断帧、finalize、anthropicUsageFromResponse
// 全部 AllocsPerRun == 0。
func TestAnthropicUsageFrameZeroAlloc(t *testing.T) {
	// §PERF6.1 #29
	start := []byte(`{"type":"message_start","message":{"usage":{"input_tokens":1203,"output_tokens":1,"cache_creation_input_tokens":500,"cache_read_input_tokens":2048,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300}}}}`)
	delta := []byte(`{"type":"message_delta","usage":{"output_tokens":421,"cache_creation_input_tokens":500}}`)
	nonStream := []byte(`{"id":"m","type":"message","usage":{"input_tokens":1203,"output_tokens":421,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300},"server_tool_use":{"web_search_requests":3,"web_fetch_requests":2}}}`)
	nonObject := []byte(`{"type":"message_delta","usage":{"cache_creation":null,"server_tool_use":[1]}}`)
	truncated := []byte(`{"type":"message_delta","usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":7`)

	var (
		st  anthropicCacheState
		got domain.ToolCallCounts
	)
	require.Zero(t, testing.AllocsPerRun(100, func() {
		f, _ := scanAnthropicUsageFrame(start, true)
		f.mergeCacheState(&st)
		f.mergeToolUse(&got)
	}), "scan start + merge")
	require.Zero(t, testing.AllocsPerRun(100, func() {
		f, _ := scanAnthropicUsageFrame(delta, false)
		_ = f.ot
	}), "scan delta")
	require.Zero(t, testing.AllocsPerRun(100, func() {
		f, _ := scanAnthropicUsageFrame(nonObject, false)
		f.mergeCacheState(&st)
		f.mergeToolUse(&got)
	}), "cache_creation 非对象")
	require.Zero(t, testing.AllocsPerRun(100, func() {
		_, ok := scanAnthropicUsageFrame(truncated, false)
		if ok {
			t.Fatal("截断帧必须 ok=false")
		}
	}), "截断帧（usage 值未闭合）")
	require.Zero(t, testing.AllocsPerRun(100, func() {
		f, _ := scanAnthropicUsageFrame(start, true)
		f.mergeCacheState(&st)
		st.finalize()
	}), "mergeCacheState + finalize")
	require.Zero(t, testing.AllocsPerRun(100, func() { anthropicUsageFromResponse(nonStream) }), "非流式 anthropicUsageFromResponse")
}
