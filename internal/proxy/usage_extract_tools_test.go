// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 宿主（hosted）工具调用计数：提取器 + 流式计数状态机（spec 2026-11-29
// hosted-tool-call-billing §6.1 #1–#19）。

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// --- fixtures ---

// respToolItemsOutput 三类宿主工具 item 混排（web×2 + file×1 + image×1）：
// 每个 item 都**不含** "image" 子串以外的特判依据（web/file 完全不含 image）。
const respToolItemsOutput = `[` +
	`{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"a"}},` +
	`{"type":"web_search_call","id":"ws_2","status":"completed","action":{"type":"search","query":"b"}},` +
	`{"type":"file_search_call","id":"fs_1","status":"completed","queries":["c"]}]`

// respToolCompletedFrame completed 帧（usage 缺省不带；需要时用 withUsage 变体）。
func respToolCompletedFrame(output string) []byte {
	return []byte(`{"type":"response.completed","response":{"id":"rsp_1","status":"completed","output":` + output + `}}`)
}

func respToolItemDoneFrame(item string) []byte {
	return []byte(`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`)
}

func respToolCreatedFrame() []byte {
	return []byte(`{"type":"response.created","response":{"id":"rsp_1","model":"gpt-4o"}}`)
}

// sseEvent 构造完整帧事件（Raw 必须含结尾空行——分类器的空行门）。
func sseEvent(data []byte) sserelay.Event {
	return sserelay.Event{Raw: []byte("event: x\ndata: " + string(data) + "\n\n"), Data: data}
}

// classifyAndCount 测试用薄适配（生产四车道同款两步）：先一次分类，再把类别交给
// 计数入口。响应侧所有「帧入口」测试都必须走这条路径——onEvent 已删除（spec §4.10）。
func classifyAndCount(c *respStreamCounts, ev sserelay.Event) {
	info := classifyResponsesFrame(ev)
	c.onFrame(info.Kind, ev.Data)
}

// toolTestProxy 只装计费钩子的 Proxy（applyBilling/buildLog 纯单测用；不跑请求）。
func toolTestProxy(t *testing.T, entries map[string]*domain.PriceEntry, gm map[int64]int) *Proxy {
	t.Helper()
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}, gm: gm}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	return &Proxy{bill: &BillingHooks{
		Resolver: &fakePriceLookup{entries: entries},
		Balances: bal,
	}}
}

// toolPriceRow 按次价行（mode=call）。
func toolPriceRow(key string, perCall int64) *domain.PriceEntry {
	v := perCall
	return &domain.PriceEntry{Model: key, Mode: domain.PriceModeCall, PricePerCall: &v, Source: domain.PricingSourceManual}
}

// --- 独立扫描器：非 image item 的 type 必须被提取 ---

// TestToolCountsExtractedWithoutImageSubstring 复用 scanTools 会漏所有
// web/file search item（元素级预筛只在命中 "image" 或 `\u` 时才提键）。
func TestToolCountsExtractedWithoutImageSubstring(t *testing.T) {
	require.NotContains(t, string(respToolItemsOutput), "image", "夹具必须不含 image 子串（否则测不到预筛缺口）")
	oc := respOutputCountsCompleted(respToolCompletedFrame(respToolItemsOutput), true)
	require.Equal(t, int64(2), oc.Web, "web_search_call ×2")
	require.Equal(t, int64(1), oc.File, "file_search_call ×1")
	require.Zero(t, oc.Img)

	// 单 item done 帧同样必须提取（done 帧是流式主路径）。
	one := respItemDoneCounts(respToolItemDoneFrame(`{"type":"file_search_call","id":"fs_9","status":"completed"}`), true)
	require.Equal(t, int64(1), one.File)
	require.Zero(t, one.Web)
}

// --- status 过滤（工具）与图片不看 status ---

func TestItemStatusFilter(t *testing.T) {
	toolCases := []struct {
		name string
		out  string
		want int64
	}{
		{"failed → 不计", `[{"type":"web_search_call","id":"w","status":"failed"}]`, 0},
		{"cancelled → 不计", `[{"type":"web_search_call","id":"w","status":"cancelled"}]`, 0},
		{"canceled → 不计", `[{"type":"web_search_call","id":"w","status":"canceled"}]`, 0},
		{"incomplete → 不计", `[{"type":"web_search_call","id":"w","status":"incomplete"}]`, 0},
		{"completed → 计", `[{"type":"web_search_call","id":"w","status":"completed"}]`, 1},
		{"缺 status → 计", `[{"type":"web_search_call","id":"w"}]`, 1},
		{"status null → 计", `[{"type":"web_search_call","id":"w","status":null}]`, 1},
		{"status 非字符串 → 计", `[{"type":"web_search_call","id":"w","status":2}]`, 1},
		{"status 大写 Failed → 计（大小写敏感）", `[{"type":"web_search_call","id":"w","status":"Failed"}]`, 1},
		{"file_search failed → 不计", `[{"type":"file_search_call","id":"f","status":"failed"}]`, 0},
	}
	for _, tc := range toolCases {
		t.Run(tc.name, func(t *testing.T) {
			oc := respOutputCountsCompleted(respToolCompletedFrame(tc.out), true)
			require.Equal(t, tc.want, oc.Web+oc.File)
		})
	}

	// 图片 item **不看 status**（R5.4）：failed + result 非空照计。
	img := respOutputCountsCompleted(respToolCompletedFrame(
		`[{"type":"image_generation_call","id":"i1","status":"failed","result":"x"}]`), true)
	require.Equal(t, int64(1), img.Img, "图片口径 = result 非空，status 不参与")
	require.Zero(t, img.Web+img.File)
}

// --- 图片 result 空语义（既有口径） ---

func TestImageResultEmptiness(t *testing.T) {
	cases := []struct {
		name       string
		resultJSON string // 空 = 字段缺失
		want       int64
	}{
		{"缺失", "", 0},
		{"空串", `"result":""`, 0},
		{"null", `"result":null`, 0},
		{"空数组", `"result":[]`, 0},
		{"非空串", `"result":"x"`, 1},
		{"对象 {}", `"result":{}`, 1},
		{"数字 0", `"result":0`, 1},
		{"布尔 false", `"result":false`, 1},
		{"非空数组", `"result":[{"type":"image"}]`, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := `{"type":"image_generation_call","id":"i1"`
			if tc.resultJSON != "" {
				item += "," + tc.resultJSON
			}
			item += "}"
			oc := respOutputCountsCompleted(respToolCompletedFrame("["+item+"]"), true)
			require.Equal(t, tc.want, oc.Img)
		})
	}
}

// --- #4/#5/#6 三个提取入口的定位形态 ---

func TestRespOutputCountsBody(t *testing.T) {
	body := []byte(`{"id":"rsp_1","object":"response","output":` + respToolItemsOutput +
		`,"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}`)
	oc := respOutputCountsBody(body, true)
	require.Equal(t, int64(2), oc.Web)
	require.Equal(t, int64(1), oc.File)

	// output 缺失 / 非数组 → 零值
	require.Zero(t, respOutputCountsBody([]byte(`{"id":"rsp_1"}`), true).Web)
	require.Zero(t, respOutputCountsBody([]byte(`{"output":null}`), true).Web)
	// 形态错配：completed 帧（output 套在 response 下）→ body 入口 0
	require.Zero(t, respOutputCountsBody(respToolCompletedFrame(respToolItemsOutput), true).Web)
}

func TestRespOutputCountsCompleted(t *testing.T) {
	oc := respOutputCountsCompleted(respToolCompletedFrame(respToolItemsOutput), true)
	require.Equal(t, int64(2), oc.Web)
	// 形态错配：裸响应体（无 response 信封）→ 0
	require.Zero(t, respOutputCountsCompleted(
		[]byte(`{"id":"rsp_1","output":`+respToolItemsOutput+`}`), true).Web)
	// response 在但 output 缺失 → 0
	require.Zero(t, respOutputCountsCompleted(
		[]byte(`{"type":"response.completed","response":{"id":"rsp_1"}}`), true).Web)
}

func TestRespItemDoneCounts(t *testing.T) {
	// 顶层 item 是**单个对象**（不是数组）
	frame := respToolItemDoneFrame(`{"type":"web_search_call","id":"w1","status":"completed"}`)
	require.Equal(t, int64(1), respItemDoneCounts(frame, true).Web)
	// item 缺失 / 非对象 → 0
	require.Zero(t, respItemDoneCounts([]byte(`{"type":"response.output_item.done"}`), true).Web)
	require.Zero(t, respItemDoneCounts([]byte(`{"item":null}`), true).Web)
	// 数组形态错配（completed 帧的 output 不是 item）→ 0
	require.Zero(t, respItemDoneCounts(respToolCompletedFrame(respToolItemsOutput), true).Web)
	// 其它 item 类型不计
	require.Equal(t, int64(0), respItemDoneCounts(respToolItemDoneFrame(
		`{"type":"function_call","id":"f","name":"x","arguments":"{}"}`), true).Web)
}

// --- 单帧 id 去重 ---

func TestImageSingleFrameIDDedup(t *testing.T) {
	out := `[{"type":"image_generation_call","id":"igc_1","result":"a"},` +
		`{"type":"image_generation_call","id":"igc_1","result":"b"},` +
		`{"type":"image_generation_call","id":"igc_2","result":"c"}]`
	require.Equal(t, int64(2), respOutputCountsCompleted(respToolCompletedFrame(out), true).Img,
		"同帧同 id 只计 1，不同 id 各计 1")

	// 工具同样共用同一张去重表（三类共用 [16][]byte）
	tools := `[{"type":"web_search_call","id":"w1","status":"completed"},` +
		`{"type":"web_search_call","id":"w1","status":"completed"}]`
	require.Equal(t, int64(1), respOutputCountsCompleted(respToolCompletedFrame(tools), true).Web)

	// id 缺失 → 按出现顺序全数计入
	noID := `[{"type":"web_search_call","status":"completed"},{"type":"web_search_call","status":"completed"}]`
	require.Equal(t, int64(2), respOutputCountsCompleted(respToolCompletedFrame(noID), true).Web)
}

// --- Anthropic 两键（共享状态序列，presence 覆盖；容器形态） ---

// TestAnthropicServerToolUseCounts 矩阵 #15：server_tool_use 数字/字符串/
// 数组 → 两 set=false；缺失/null/非对象 → 保留；显式 0 覆盖；两键独立。
func TestAnthropicServerToolUseCounts(t *testing.T) {
	// §PERF6.1 #15
	var got domain.ToolCallCounts
	apply := func(inMessage bool, frame string) {
		f, ok := scanAnthropicUsageFrame([]byte(frame), inMessage)
		require.True(t, ok, "夹具必须能定位 usage：%s", frame)
		f.mergeToolUse(&got)
	}

	// message_start（message.usage）：web=2；fetch 缺失 → 不覆盖
	apply(true, `{"type":"message_start","message":{"usage":{"input_tokens":3,"server_tool_use":{"web_search_requests":2}}}}`)
	require.Equal(t, int64(2), got.WebSearch)
	require.Zero(t, got.WebFetch)

	// message_delta（顶层 usage）：fetch=1；web 缺失 → 保留 2
	apply(false, `{"type":"message_delta","usage":{"output_tokens":5,"server_tool_use":{"web_fetch_requests":1}}}`)
	require.Equal(t, int64(2), got.WebSearch, "缺失键保留旧值")
	require.Equal(t, int64(1), got.WebFetch)

	// 显式 0 覆盖（presence 语义：递减按最后值）
	apply(false, `{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":0}}}`)
	require.Zero(t, got.WebSearch, "显式 0 覆盖旧值")
	require.Equal(t, int64(1), got.WebFetch, "另一键独立不受影响")

	// server_tool_use 缺失 / null / 非对象 → 两键都不覆盖
	apply(false, `{"type":"message_delta","usage":{"output_tokens":7}}`)
	require.Zero(t, got.WebSearch)
	require.Equal(t, int64(1), got.WebFetch)
	apply(false, `{"type":"message_delta","usage":{"server_tool_use":null}}`)
	require.Equal(t, int64(1), got.WebFetch)
	apply(false, `{"type":"message_delta","usage":{"server_tool_use":7}}`)
	require.Equal(t, int64(1), got.WebFetch)
	apply(false, `{"type":"message_delta","usage":{"server_tool_use":"x"}}`)
	require.Equal(t, int64(1), got.WebFetch)
	apply(false, `{"type":"message_delta","usage":{"server_tool_use":[1]}}`)
	require.Equal(t, int64(1), got.WebFetch)

	// 非流式体 = 顶层 usage（同一条入口）
	apply(false, `{"id":"msg_1","usage":{"input_tokens":1,"output_tokens":2,"server_tool_use":{"web_search_requests":4,"web_fetch_requests":3}}}`)
	require.Equal(t, int64(4), got.WebSearch)
	require.Equal(t, int64(3), got.WebFetch)
}

// TestAnthropicServerToolUseStrictDomain 矩阵 #14 quality M-2 + Minor-3：
// presence 必须是**完整 JSON 整数 token**（parseStrictIntToken）。子键存在但形态
// 非法 ⇒ 与「缺失」同路（保留旧值），不得把已累计计数覆盖成错值；显式 `0` 是
// 合法整数 token ⇒ 覆盖为 0（递减按最后值）。
func TestAnthropicServerToolUseStrictDomain(t *testing.T) {
	// §PERF6.1 #14
	var got domain.ToolCallCounts
	apply := func(frame string) {
		f, ok := scanAnthropicUsageFrame([]byte(frame), false)
		require.True(t, ok, "夹具必须能定位 usage：%s", frame)
		f.mergeToolUse(&got)
	}

	apply(`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":2}}}`)
	require.Equal(t, int64(2), got.WebSearch)

	// 非数字形态：null/true/对象/字符串数字（首字节不是 '-' 或数字）。
	for _, frame := range []string{
		`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":null}}}`,
		`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":true}}}`,
		`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":{"n":1}}}}`,
		`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":"2"}}}`,
		`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":[3]}}}`,
	} {
		apply(frame)
		require.Equal(t, int64(2), got.WebSearch, "非数字值保留旧值：%s", frame)
	}

	// 首字节是数字/负号但**不是完整整数 token**：旧实现只验首字节，会被宽松
	// 解析成 1/12/2 且 presence=true（覆盖成错值）；严格 token 判定必须按
	// 「缺失」保留旧值（quality Minor-3 的真身）。
	for _, frame := range []string{
		`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":1e3}}}`,
		`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":12.5}}}`,
		`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":2x}}}`,
		`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":-1e3}}}`,
		`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":+3}}}`,
		`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":9223372036854775808}}}`,
	} {
		apply(frame)
		require.Equal(t, int64(2), got.WebSearch, "非完整整数 token 保留旧值：%s", frame)
	}

	// 合法整数 token 的覆盖语义：显式 0、正数、负数、前导零/负零、空白包围
	// （scanKeyValue 已裁前后空白，值区间仍是裸整数 token）。
	apply(`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":0}}}`)
	require.Zero(t, got.WebSearch, "显式 0 覆盖旧值")
	apply(`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":2}}}`)
	require.Equal(t, int64(2), got.WebSearch, "正整数 token 覆盖")
	apply(`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":-3}}}`)
	require.Equal(t, int64(-3), got.WebSearch, "负整数 token 覆盖")
	apply(`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests": 7 }}}`)
	require.Equal(t, int64(7), got.WebSearch, "空白包围的整数 token 覆盖")
	apply(`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":007}}}`)
	require.Equal(t, int64(7), got.WebSearch, "前导零 → 7")
	apply(`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":-0}}}`)
	require.Zero(t, got.WebSearch, "-0 → 0")
}

// TestAnthropicServerToolUseFirstSeenInvalid 矩阵 #16：首现解析失败后同键
// 可解析 → 首现位已置，后现整对忽略（不覆盖）；重复容器首现 null 后对象 →
// 不下钻且后续忽略。
func TestAnthropicServerToolUseFirstSeenInvalid(t *testing.T) {
	// §PERF6.1 #16
	var got domain.ToolCallCounts
	f, ok := scanAnthropicUsageFrame([]byte(
		`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":null,"web_search_requests":3}}}`), false)
	require.True(t, ok)
	f.mergeToolUse(&got)
	require.Zero(t, got.WebSearch, "首现 null 不可解析 → 后现 3 被忽略（保留旧值）")

	// 重复容器：首现 null（非对象，不下钻），后现对象被忽略。
	var got2 domain.ToolCallCounts
	f2, ok := scanAnthropicUsageFrame([]byte(
		`{"type":"message_delta","usage":{"server_tool_use":null,"server_tool_use":{"web_search_requests":9}}}`), false)
	require.True(t, ok)
	f2.mergeToolUse(&got2)
	require.Zero(t, got2.WebSearch, "容器首现 null → 不下钻且后现忽略")

	// 容器首现对象 + 两键各首现解析失败 → 后现忽略。
	var got3 domain.ToolCallCounts
	f3, ok := scanAnthropicUsageFrame([]byte(
		`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":12.5,"web_search_requests":9,"web_fetch_requests":null,"web_fetch_requests":4}}}`), false)
	require.True(t, ok)
	f3.mergeToolUse(&got3)
	require.Zero(t, got3.WebSearch)
	require.Zero(t, got3.WebFetch)
}

// --- A7 跨包类型集合一致（quality M-6）：domain.HostedToolItemTypes ↔ proxy 计费分类 ---

// TestHostedToolItemTypesMatchClassifier domain 的跨包唯一来源逐项命中 proxy 侧
// 计费分类；proxy 的零分配 []byte 常量与 domain 字面量逐字一致。新增第四类时
// 漏改 proxy 会红。
func TestHostedToolItemTypesMatchClassifier(t *testing.T) {
	// proxy 侧零分配快路径常量（顺序 = domain 切片顺序：web → file → image）。
	proxyBytes := [][]byte{webSearchCallBytes, fileSearchCallBytes, imageGenCallBytes}
	require.Len(t, domain.HostedToolItemTypes, 3)
	require.Len(t, proxyBytes, len(domain.HostedToolItemTypes))

	// image 类走 result 非空判据；工具类无 status ⇒ 计。结果 = 三类各计 1。
	item := outputItem{Result: []byte("x")}
	for i, typ := range domain.HostedToolItemTypes {
		require.Equal(t, typ, string(proxyBytes[i]),
			"proxy 侧第 %d 个类型字面量与 domain.HostedToolItemTypes 不一致", i)
		item.Type = proxyBytes[i]
		class, counted := classifyOutputItem(item)
		require.True(t, counted, "domain 类型 %q 必须被计费分类计入", typ)
		require.Equal(t, []uint8{outputClassWeb, outputClassFile, outputClassImg}[i], class,
			"domain 类型 %q 的类别映射", typ)
	}
	// 集合外类型不计数（防止 domain 来源被就地扩宽成"什么 type 都计"）。
	_, counted := classifyOutputItem(outputItem{Type: []byte("function_call")})
	require.False(t, counted)
}

// --- 四个提取入口零分配（命中/未命中两态） ---

func TestOutputCountsZeroAllocs(t *testing.T) {
	completedHit := respToolCompletedFrame(
		`[{"type":"web_search_call","id":"w","status":"completed"},` +
			`{"type":"image_generation_call","id":"i","result":"x"}]`)
	completedMiss := []byte(`{"type":"response.completed","response":{"id":"rsp_1"}}`)
	// 空数组 output：定位成功但无元素（BASE `TestRespImageCountZeroAlloc` 的形态，
	// M-3 并入）。
	completedEmptyArray := respToolCompletedFrame(`[]`)
	bodyHit := []byte(`{"id":"rsp_1","output":` + respToolItemsOutput + `}`)
	// body 入口含图（result 提取路径；BASE 零分配用例形态之一）。
	bodyImageHit := []byte(`{"id":"rsp_1","output":[{"type":"image_generation_call","id":"i1","result":"aGk="}]}`)
	bodyMiss := []byte(`{"id":"rsp_1","object":"response"}`)
	itemHit := respToolItemDoneFrame(`{"type":"file_search_call","id":"f","status":"completed"}`)
	itemMiss := []byte(`{"type":"response.output_item.done","output_index":0}`)
	usageHit := []byte(`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":2,"web_fetch_requests":1}}}`)
	usageMiss := []byte(`{"type":"message_delta","usage":{"input_tokens":3}}`)

	checks := []struct {
		name string
		f    func()
	}{
		{"respOutputCountsCompleted 命中", func() { respOutputCountsCompleted(completedHit, true) }},
		{"respOutputCountsCompleted 未命中", func() { respOutputCountsCompleted(completedMiss, true) }},
		{"respOutputCountsCompleted 空数组 output", func() { respOutputCountsCompleted(completedEmptyArray, true) }},
		{"respOutputCountsBody 命中", func() { respOutputCountsBody(bodyHit, true) }},
		{"respOutputCountsBody 含图命中", func() { respOutputCountsBody(bodyImageHit, true) }},
		{"respOutputCountsBody 未命中", func() { respOutputCountsBody(bodyMiss, true) }},
		{"respItemDoneCounts 命中", func() { respItemDoneCounts(itemHit, true) }},
		{"respItemDoneCounts 未命中", func() { respItemDoneCounts(itemMiss, true) }},
		{"scanAnthropicUsageFrame 命中（含 tools）", func() {
			f, _ := scanAnthropicUsageFrame(usageHit, false)
			var dst domain.ToolCallCounts
			f.mergeToolUse(&dst)
		}},
		{"scanAnthropicUsageFrame 未命中（无容器）", func() {
			f, _ := scanAnthropicUsageFrame(usageMiss, false)
			var dst domain.ToolCallCounts
			f.mergeToolUse(&dst)
		}},
		{"respOutputCountsCompleted imgOn=false", func() { respOutputCountsCompleted(completedHit, false) }},
	}
	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			require.Zero(t, testing.AllocsPerRun(100, tc.f),
				"提取入口必须零分配（R7.2 热路径红线）")
		})
	}
}

// --- classify+onFrame 入口级零分配（需带 Raw 含空行的完整帧） ---

func TestStreamCountsOnFrameZeroAlloc(t *testing.T) {
	done := sseEvent(respToolItemDoneFrame(`{"type":"web_search_call","id":"w1","status":"completed"}`))
	completed := sseEvent(respToolCompletedFrame(respToolItemsOutput))
	created := sseEvent(respToolCreatedFrame())
	noop := sseEvent([]byte(`{"type":"response.output_text.delta","delta":"hi"}`))
	// 截断帧（Raw 无空行）：早退路径也必须零分配
	truncated := sserelay.Event{
		Raw:  []byte(`event: x\ndata: {"type":"response.completed","response":{"id":"r","output":[]}}`),
		Data: []byte(`{"type":"response.completed","response":{"id":"r","output":[]}}`),
	}

	for _, tc := range []struct {
		name string
		ev   sserelay.Event
	}{
		{"done 命中", done},
		{"completed 命中", completed},
		{"created 未命中", created},
		{"普通帧未命中", noop},
		{"截断帧（空行门早退）", truncated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c respStreamCounts
			c.imgOn = true
			require.Zero(t, testing.AllocsPerRun(100, func() { classifyAndCount(&c, tc.ev) }),
				"classify+onFrame 必须零分配（R7.1/R7.2）")
		})
	}
}

// --- classify+onFrame 帧序列（created / done / completed） ---

func TestStreamCountsOnFrameFrames(t *testing.T) {
	c := respStreamCounts{imgOn: true}
	classifyAndCount(&c, sseEvent(respToolCreatedFrame()))
	require.Zero(t, c.toolCounts().Total(), "created 不计")
	classifyAndCount(&c, sseEvent(respToolItemDoneFrame(`{"type":"web_search_call","id":"w1","status":"completed"}`)))
	require.Equal(t, int64(1), c.toolCounts().WebSearch, "done 累加")
	classifyAndCount(&c, sseEvent(respToolCompletedFrame(
		`[{"type":"web_search_call","id":"w1","status":"completed"},{"type":"file_search_call","id":"f1","status":"completed"}]`)))
	require.Equal(t, int64(1), c.toolCounts().WebSearch, "completed 整体取代 done（不是相加）")
	require.Equal(t, int64(1), c.toolCounts().FileSearch)
}

// --- done 后 completed：取代而非相加 ---

func TestRespStreamCountsDoneThenCompleted(t *testing.T) {
	c := respStreamCounts{imgOn: true}
	c.observeItemDone(respToolItemDoneFrame(`{"type":"web_search_call","id":"w1","status":"completed"}`))
	c.observeItemDone(respToolItemDoneFrame(`{"type":"file_search_call","id":"f1","status":"completed"}`))
	require.Equal(t, int64(2), c.toolCounts().Total(), "done 两帧累加")

	c.observeTerminal(respToolCompletedFrame(
		`[{"type":"web_search_call","id":"w1","status":"completed"},{"type":"web_search_call","id":"w2","status":"completed"}]`))
	require.Equal(t, int64(2), c.toolCounts().Total(), "completed 定位成功 → 整体取代（2，不是 2+2）")
	require.Equal(t, int64(2), c.toolCounts().WebSearch)
	require.Zero(t, c.toolCounts().FileSearch)
}

// --- 只有 completed / 只有 done ---

// TestRespStreamCountsCompletedOnly spec #13：只发 completed（2 个工具 item）→ 2。
// 夹具只含工具：图片的 completed 取代语义由 #12/#55 覆盖。
func TestRespStreamCountsCompletedOnly(t *testing.T) {
	c := respStreamCounts{imgOn: true}
	c.observeTerminal(respToolCompletedFrame(
		`[{"type":"web_search_call","id":"w1","status":"completed"},` +
			`{"type":"file_search_call","id":"f1","status":"completed"}]`))
	require.Equal(t, int64(2), c.toolCounts().Total(), "只发 completed（2 个工具）→ 2")
	require.Equal(t, int64(1), c.toolCounts().WebSearch)
	require.Equal(t, int64(1), c.toolCounts().FileSearch)
}

func TestRespStreamCountsDoneOnly(t *testing.T) {
	c := respStreamCounts{imgOn: true}
	c.observeItemDone(respToolItemDoneFrame(`{"type":"web_search_call","id":"w1","status":"completed"}`))
	c.observeItemDone(respToolItemDoneFrame(`{"type":"web_search_call","id":"w2","status":"completed"}`))
	require.Equal(t, int64(2), c.toolCounts().Total(), "只发 done → 累加")
}

// --- completed 缺 output → 保留 done 累加值 ---

func TestRespStreamCountsCompletedWithoutOutputKeepsDone(t *testing.T) {
	c := respStreamCounts{imgOn: true}
	c.observeItemDone(respToolItemDoneFrame(`{"type":"web_search_call","id":"w1","status":"completed"}`))
	c.observeTerminal([]byte(`{"type":"response.completed","response":{"id":"rsp_1","status":"completed"}}`))
	require.Equal(t, int64(1), c.toolCounts().WebSearch, "output 缺失 → 不取代")
	require.False(t, c.hasCompleted, "hasCompleted 仅当 response.output 定位成功")

	// output 显式 null **不是数组** ⇒ 与「缺失」同路：不取代、不置 hasCompleted
	// （R2.2；旧实现把非数组当定位成功，会把 done 计数清零——少计方向）。
	c2 := respStreamCounts{imgOn: true}
	c2.observeItemDone(respToolItemDoneFrame(`{"type":"web_search_call","id":"w1","status":"completed"}`))
	c2.observeTerminal([]byte(`{"type":"response.completed","response":{"id":"rsp_1","output":null}}`))
	require.Equal(t, int64(1), c2.toolCounts().WebSearch, "output:null → 不取代（保留 done 的 1）")
	require.False(t, c2.hasCompleted)
}

// TestCompletedNonArrayOutputDoesNotReplace R2.2：response.output 存在但非数组
// （null / 对象 / 字符串）一律不得取代 done 累加值。HTTP 车道（respStreamCounts.
// observeTerminal）与 WS 轮（`round.observeTerminal` 转发同一个函数）共用本判据；
// 两侧的终态帧提取入口同时受影响。
func TestCompletedNonArrayOutputDoesNotReplace(t *testing.T) {
	doneItem := respToolItemDoneFrame(`{"type":"web_search_call","id":"w1","status":"completed"}`)
	for _, tc := range []struct {
		name   string
		output string
	}{
		{"null", `null`},
		{"object", `{"type":"message"}`},
		{"string", `"x"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := []byte(`{"type":"response.completed","response":{"id":"rsp_1","output":` + tc.output + `}}`)

			// HTTP/WS 共用入口：done 已计 1，completed 非数组 → 仍为 1。
			c := respStreamCounts{imgOn: true}
			c.observeItemDone(doneItem)
			c.observeTerminal(frame)
			require.Equal(t, int64(1), c.toolCounts().WebSearch, "非数组 output 不得取代 done")
			require.Zero(t, c.toolCounts().FileSearch)
			require.Equal(t, int64(0), c.imageCount())
			require.False(t, c.hasCompleted, "hasCompleted 仅当 output 是数组")

			// 静态提取入口（completed 帧形态）同样零值。
			require.Zero(t, respOutputCountsCompleted(frame, true).Web)
		})
	}

	// 空数组是数组：定位成功 → 取代为 0、hasCompleted=true（与 null 区分）。
	c := respStreamCounts{imgOn: true}
	c.observeItemDone(doneItem)
	c.observeTerminal([]byte(`{"type":"response.completed","response":{"id":"rsp_1","output":[]}}`))
	require.Zero(t, c.toolCounts().Total(), "空数组 = 定位成功 → 取代为 0")
	require.True(t, c.hasCompleted)
}

// --- created 不参与计数 ---

func TestRespStreamCountsIgnoresCreated(t *testing.T) {
	c := respStreamCounts{imgOn: true}
	classifyAndCount(&c, sseEvent(respToolCreatedFrame()))
	c.observeItemDone(respToolItemDoneFrame(`{"type":"web_search_call","id":"w1","status":"completed"}`))
	require.Equal(t, int64(1), c.toolCounts().Total(), "created 不开新计数、不清零")
}

// --- 两个 completed：最后一次取代 ---

func TestRespStreamCountsTwoCompletedLastWins(t *testing.T) {
	c := respStreamCounts{imgOn: true}
	c.observeTerminal(respToolCompletedFrame(
		`[{"type":"web_search_call","id":"w1","status":"completed"},{"type":"web_search_call","id":"w2","status":"completed"}]`))
	require.Equal(t, int64(2), c.toolCounts().Total())
	c.observeTerminal(respToolCompletedFrame(
		`[{"type":"file_search_call","id":"f1","status":"completed"}]`))
	require.Equal(t, int64(1), c.toolCounts().Total(), "最后一次 completed 取代（2 → 1）")
	require.Equal(t, int64(1), c.toolCounts().FileSearch)
}

// --- 每类钳制（经 buildLog）+ 计价 ---

// manyWebItems 生成 n 个 web_search_call item 的 output 数组字节。
func manyWebItems(n int) []byte {
	var b strings.Builder
	b.WriteByte('[')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"type":"web_search_call","id":"w`)
		b.WriteString(strconv.Itoa(i))
		b.WriteString(`","status":"completed"}`)
	}
	b.WriteByte(']')
	return []byte(b.String())
}

func TestToolCountClampPerAttempt(t *testing.T) {
	entries := map[string]*domain.PriceEntry{
		"gpt-4o":     proxyPricingEntry(),
		"web_search": toolPriceRow(domain.ToolPriceKeyWebSearch, domain.DefaultWebSearchToolCallPriceMillis),
	}
	p := toolTestProxy(t, entries, nil)

	cases := []struct {
		name  string
		tools domain.ToolCallCounts
	}{
		{name: "completed 10001 项", tools: func() domain.ToolCallCounts {
			c := respStreamCounts{imgOn: true}
			c.observeTerminal(respToolCompletedFrame(string(manyWebItems(10001))))
			return c.toolCounts()
		}()},
		{name: "循环 observeItemDone 10001 次", tools: func() domain.ToolCallCounts {
			c := respStreamCounts{imgOn: true}
			item := respToolItemDoneFrame(`{"type":"web_search_call","id":"w","status":"completed"}`)
			for range 10001 {
				c.observeItemDone(item)
			}
			return c.toolCounts()
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Greater(t, tc.tools.WebSearch, domain.MaxToolCallCountPerAttempt,
				"未钳值必须超过上限（否则测不到钳制）")
			l := p.buildLog("r1", 1, 2, "gpt-4o", "", domain.FormatOpenAIResponses, 200, domain.ErrNone,
				usageTuple{tools: tc.tools}, time.Now())
			require.Equal(t, domain.MaxToolCallCountPerAttempt, l.CallCount, "每类钳到 10_000")
			require.Equal(t, domain.MaxToolCallCountPerAttempt, l.ToolCalls.WebSearch)
			p.applyBilling(t.Context(), l, 0, nil)
			require.Equal(t, int64(1e11), l.Cost, "10_000 × 1e7 单位 = 1e11")
		})
	}
}

// --- Anthropic 计数同样钳制 ---

func TestAnthropicToolCountClamped(t *testing.T) {
	entries := map[string]*domain.PriceEntry{
		"gpt-4o":     proxyPricingEntry(),
		"web_search": toolPriceRow(domain.ToolPriceKeyWebSearch, domain.DefaultWebSearchToolCallPriceMillis),
	}
	p := toolTestProxy(t, entries, nil)
	l := p.buildLog("r1", 1, 2, "gpt-4o", "", domain.FormatAnthropic, 200, domain.ErrNone,
		usageTuple{tools: domain.ToolCallCounts{WebSearch: 1e12}}, time.Now())
	require.Equal(t, domain.MaxToolCallCountPerAttempt, l.CallCount)
	p.applyBilling(t.Context(), l, 0, nil)
	require.Equal(t, int64(1e11), l.Cost)
}

// --- reset 保留图片门 ---

func TestRoundCountResetKeepsImageGate(t *testing.T) {
	r := newRound("req-1", time.Now())
	r.counts.imgOn = true
	r.counts.observeTerminal(respToolCompletedFrame(
		`[{"type":"image_generation_call","id":"i1","result":"x"}]`))
	require.Equal(t, int64(1), r.counts.imageCount())

	r.roll(time.Now())
	require.True(t, r.counts.imgOn, "reset 不清 imgOn（连接级不变量）")
	require.Zero(t, r.counts.imageCount(), "轮级计数清零")
	require.Zero(t, r.counts.toolCounts().Total())

	// 翻轮后 completed 仍按门计数（门还在）
	r.counts.observeTerminal(respToolCompletedFrame(
		`[{"type":"image_generation_call","id":"i2","result":"x"}]`))
	require.Equal(t, int64(1), r.counts.imageCount(), "第 2 轮门仍生效")
}

// --- R7.2 提取成本基准（验收命令 go test -bench BenchmarkRespOutputCounts） ---

// BenchmarkRespOutputCounts 逐 item 提取的成本面：命中三类工具 / 未命中 /
// id 起首 / type 在 1 MiB result 之后（扫描代价）。
func BenchmarkRespOutputCounts(b *testing.B) {
	big := strings.Repeat("A", 1<<20)
	cases := []struct {
		name  string
		frame []byte
		imgOn bool
	}{
		{
			name:  "miss_function_call",
			frame: respToolCompletedFrame(`[{"type":"function_call","id":"f1","call_id":"c1","name":"x","arguments":"{}"}]`),
			imgOn: true,
		},
		{
			name: "hit_three_classes",
			frame: respToolCompletedFrame(`[{"type":"web_search_call","id":"w1","status":"completed"},` +
				`{"type":"file_search_call","id":"fs1","status":"completed"},` +
				`{"type":"image_generation_call","id":"i1","result":"aGk="}]`),
			imgOn: true,
		},
		{
			name:  "image_big_result_after_id",
			frame: respToolCompletedFrame(`[{"id":"i1","result":"` + big + `","type":"image_generation_call"}]`),
			imgOn: true,
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.frame)))
			for b.Loop() {
				oc := respOutputCountsCompleted(tc.frame, tc.imgOn)
				if oc.Web+oc.File+oc.Img == -1 { // 防死代码消除，恒 false
					b.Fatal("unreachable")
				}
			}
		})
	}
}
