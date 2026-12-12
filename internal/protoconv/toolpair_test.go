// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

// spec backlog-behavior-fixes S4 / A6：三条 chat→X 请求路径的工具结果配对。
//
// 三条路径**共用** `toolPairIndex` + `pairToolResult`（toolpair.go）：
//   - chat→mess：`tool_use_id` 写**声明的** call id（legacy `role:"function"` 的
//     `name` 是函数名 ⇒ 按名回配）；
//   - chat→resp：`call_id` 写**声明的** call id（此前 legacy 时写的是函数名 ⇒ 上游 400）；
//   - chat→gemini：`functionResponse.name` 写**声明的**函数名。
//
// 未声明的引用（孤儿）三面一致：丢弃 + 计 `tool_result_orphan`（此前 mess 静默丢、
// resp 照发、gemini 各算各的）。

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// toolPairKey 请求面丢弃键 "<方向>|req|tool_result_orphan"。
func toolPairKey(dir domain.ProtocolConvert) string {
	return string(dir) + "|req|" + toolResultOrphanKey
}

// toolPairBody 一份带工具调用的 chat 请求体：`decl` 是 assistant 的 tool_calls[]
// 字面（含引号，"" = 不声明），`msgs` 是工具结果消息字面（逗号分隔）。
func toolPairBody(decl, msgs string) []byte {
	parts := []string{`{"role":"user","content":"hi"}`}
	if decl != "" {
		parts = append(parts, `{"role":"assistant","content":"x","tool_calls":[`+decl+`]}`)
	}
	if msgs != "" {
		parts = append(parts, msgs)
	}
	return []byte(`{"model":"m","messages":[` + strings.Join(parts, ",") + `]}`)
}

// TestToolPairIndexSemantics 索引本身的语义（三个面共用它，先把**数据**钉住）。
func TestToolPairIndexSemantics(t *testing.T) {
	msgs := gjsonParse(t, `[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":"x","tool_calls":[
			{"id":"c1","type":"function","function":{"name":"f1","arguments":"{}"}},
			{"type":"function","function":{"name":"no_id","arguments":"{}"}},
			{"id":"c3","type":"function"}
		]},
		{"role":"assistant","content":"y","tool_calls":[{"id":"c1","type":"function","function":{"name":"dup","arguments":"{}"}}]}
	]`)

	var ix toolPairIndex
	ix.build(msgs)
	require.Equal(t, 3, ix.n, "三条声明有 id（缺 id 的那条不可配对，必须不收）")
	require.False(t, ix.overflow)

	ref, ok := ix.refByID("c1")
	require.True(t, ok)
	require.Equal(t, "f1", ref.name, "同 id 重复声明取第一条")
	require.Equal(t, `"c1"`, ref.idRaw, "idRaw 保留原字面（含引号），目标侧照写")

	ref, ok = ix.refByName("no_id")
	require.False(t, ok, "没有 call id 的声明不进索引 ⇒ 按名也查不到")

	ref, ok = ix.refByID("c3")
	require.True(t, ok)
	require.Empty(t, ref.name, "声明里没有 function.name ⇒ name 为空（gemini 面无载体）")

	_, ok = ix.refByID("nope")
	require.False(t, ok)
}

// TestToolPairIndexOverflowFallback 声明数超过内联容量：内联部分仍命中，溢出的
// 部分靠**回退重扫**命中（语义与内联路径一致，只是慢一点）。
func TestToolPairIndexOverflowFallback(t *testing.T) {
	var decls []string
	for i := 1; i <= toolPairInlineCap+3; i++ {
		decls = append(decls, `{"id":"c`+pairNum(i)+`","type":"function","function":{"name":"f`+pairNum(i)+`","arguments":"{}"}}`)
	}
	msgs := gjsonParse(t, `[{"role":"assistant","content":"x","tool_calls":[`+strings.Join(decls, ",")+`]}]`)

	var ix toolPairIndex
	ix.build(msgs)
	require.True(t, ix.overflow, "声明数 %d > 内联容量 %d ⇒ 置溢出", len(decls), toolPairInlineCap)
	require.Equal(t, toolPairInlineCap, ix.n, "内联部分只存到容量上限")

	ResetDropCounts()
	t.Cleanup(ResetDropCounts)
	for i := 1; i <= len(decls); i++ {
		id := "c" + pairNum(i)
		ref, ok := ix.pairToolResult(msgs, domain.ProtocolConvertChatToResp, id, "")
		require.True(t, ok, "第 %d 条声明必须配对成功（内联或回退）", i)
		require.Equal(t, "f"+pairNum(i), ref.name)
	}
	require.Empty(t, DropCounts(), "全部命中 ⇒ 一次都不计数")
}

// TestToolPairResultBindsWholeRequest 工具结果的配对是**整请求视图**：结果出现在
// 声明**之前**也能配上（不回退成"只看前面的消息"——那会让合法请求莫名丢结果）。
func TestToolPairResultBindsWholeRequest(t *testing.T) {
	ResetDropCounts()
	t.Cleanup(ResetDropCounts)
	body := []byte(`{"model":"m","messages":[
		{"role":"tool","tool_call_id":"c1","content":"ok"},
		{"role":"assistant","content":"x","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]}
	]}`)
	out, err := ConvertRequest(body, domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	require.Contains(t, string(out), `"tool_use_id":"c1"`)
	require.Empty(t, DropCounts(), "声明在结果之后也是已声明")
}

// TestToolPairLegacyFunctionAcrossFaces A6：legacy `role:"function"`（`name` 是
// **函数名**）在三条 chat→X 路径上都按名回配到**声明的 call id / 函数名**。
func TestToolPairLegacyFunctionAcrossFaces(t *testing.T) {
	// 声明的 id 与函数名**故意不同**："g" 是 id、"f" 是函数名。
	body := toolPairBody(
		`{"id":"g","type":"function","function":{"name":"f","arguments":"{}"}}`,
		`{"role":"function","name":"f","content":"LEGACY"}`)

	ResetDropCounts()
	t.Cleanup(ResetDropCounts)

	messOut, err := ConvertRequest(body, domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	require.Contains(t, string(messOut), `{"content":"LEGACY","tool_use_id":"g","type":"tool_result"}`,
		"chat→mess：按函数名回配，写**声明的 id**")

	respOut, err := ConvertRequest(body, domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	require.Contains(t, string(respOut), `{"call_id":"g","output":"LEGACY","type":"function_call_output"}`,
		"chat→resp：同上（此前写的是函数名 f ⇒ 上游 400）")

	gemOut, err := ConvertRequest(body, domain.ProtocolConvertChatToGemini)
	require.NoError(t, err)
	require.Contains(t, string(gemOut), `"functionResponse":{"name":"f","response":{"result":"LEGACY"}}`,
		"chat→gemini：functionResponse 按**函数名**回配（gemini 侧没有 call id 载体）")

	require.Empty(t, DropCounts(), "三条面都配上了，不许计数")
}

// TestToolPairOrphanDroppedOnAllFaces A6：未声明的引用在三条面上**丢弃 + 计数**，
// 且每个面的计数恰好一次（此前 mess 静默丢、resp 照发引用、gemini 各算各的）。
func TestToolPairOrphanDroppedOnAllFaces(t *testing.T) {
	for _, c := range []struct {
		dir  domain.ProtocolConvert
		want string // 孤儿被丢弃后输出里**不该**出现的片段
	}{
		{domain.ProtocolConvertChatToMess, `tool_use_id`},
		{domain.ProtocolConvertChatToResp, `function_call_output`},
		{domain.ProtocolConvertChatToGemini, `functionResponse`},
	} {
		t.Run(string(c.dir), func(t *testing.T) {
			ResetDropCounts()
			t.Cleanup(ResetDropCounts)
			// 声明了 c1/f，两条孤儿各走一条引用路径：id 不存在（c2）、函数名不存在（nope）。
			body := toolPairBody(
				`{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}`,
				`{"role":"tool","tool_call_id":"c2","content":"ORPHAN1"},{"role":"function","name":"nope","content":"ORPHAN2"}`)
			out, err := ConvertRequest(body, c.dir)
			require.NoError(t, err)
			require.NotContains(t, string(out), "ORPHAN1", "未声明的引用必须丢弃（不合成调用）")
			require.NotContains(t, string(out), "ORPHAN2")
			require.Contains(t, DropCounts(), toolPairKey(c.dir))
			require.Equal(t, int64(2), DropCounts()[toolPairKey(c.dir)],
				"两条孤儿各计一次（方向 + 请求面 + 同一个键）")
		})
	}
}

// TestToolPairDeclaredResultKeptOnAllFaces 对照：声明到位时三条面都**保留**结果且
// 不计数（避免"孤儿丢弃"把正常路径一起关掉）。
func TestToolPairDeclaredResultKeptOnAllFaces(t *testing.T) {
	body := toolPairBody(
		`{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}`,
		`{"role":"tool","tool_call_id":"c1","content":"KEPT"}`)
	for _, dir := range []domain.ProtocolConvert{
		domain.ProtocolConvertChatToMess,
		domain.ProtocolConvertChatToResp,
		domain.ProtocolConvertChatToGemini,
	} {
		ResetDropCounts()
		out, err := ConvertRequest(body, dir)
		require.NoError(t, err)
		require.Contains(t, string(out), "KEPT", "%s：已声明的工具结果不得丢失", dir)
		require.Empty(t, DropCounts(), "%s：命中就不计数", dir)
	}
	ResetDropCounts()
}

// TestToolPairNamelessDeclarationGeminiOnly 声明了 id 却没有函数名：mess/resp 按 id
// 照常配对（它们有 id 载体），gemini 面**无载体**（functionResponse 按 name 回配）
// ⇒ 丢弃 + 计同一个键。这是三个面唯一的语义分叉，必须钉住。
func TestToolPairNamelessDeclarationGeminiOnly(t *testing.T) {
	body := toolPairBody(
		`{"id":"c1","type":"function","function":{"arguments":"{}"}}`,
		`{"role":"tool","tool_call_id":"c1","content":"NAMELESS"}`)

	for _, dir := range []domain.ProtocolConvert{domain.ProtocolConvertChatToMess, domain.ProtocolConvertChatToResp} {
		ResetDropCounts()
		out, err := ConvertRequest(body, dir)
		require.NoError(t, err)
		require.Contains(t, string(out), "NAMELESS", "%s：按 id 配对，不需要函数名", dir)
		require.Empty(t, DropCounts(), "%s：不该计数", dir)
	}

	ResetDropCounts()
	gemOut, err := ConvertRequest(body, domain.ProtocolConvertChatToGemini)
	require.NoError(t, err)
	require.NotContains(t, string(gemOut), "NAMELESS", "gemini 没有 call id 载体：无名声明无法回配")
	require.Equal(t, int64(1), DropCounts()[toolPairKey(domain.ProtocolConvertChatToGemini)])
	ResetDropCounts()
}

// TestToolPairAllocsNotAboveBase spec §4 S4 的性能验收：工具结果条数 k 从 1 涨到 8
// 时，**分配数不得高于 BASE**（`5604d131` 实测，见下表）。
//
// BASE 实测（同一份夹具、`AllocsPerRun`，改动前在 5604d131 上跑出）：
//
//	k=1 : chat_to_resp 3 / chat_to_mess 3 / chat_to_gemini 13
//	k=2 : chat_to_resp 3 / chat_to_mess 4 / chat_to_gemini 16
//	k=8 : chat_to_resp 3 / chat_to_mess 11 / chat_to_gemini 30
//
// 两条断言：
//  1. 不高于上表（配对索引没有把分配放大）；
//  2. chat_to_resp 在 k=1..8 上**恒定**——一份工具结果再多也不多分配，证明配对
//     是"每请求一次"而不是"每条结果一次"（旧的 chat→mess 实现是每条结果重扫）。
func TestToolPairAllocsNotAboveBase(t *testing.T) {
	base := map[domain.ProtocolConvert]map[int]float64{
		domain.ProtocolConvertChatToResp:   {1: 3, 2: 3, 8: 3},
		domain.ProtocolConvertChatToMess:   {1: 3, 2: 4, 8: 11},
		domain.ProtocolConvertChatToGemini: {1: 13, 2: 16, 8: 30},
	}
	for dir, byK := range base {
		for _, k := range []int{1, 2, 8} {
			body := toolPairBody(strings.Join(toolPairDecls(k), ","), strings.Join(toolPairResults(k), ","))
			allocs := testing.AllocsPerRun(50, func() {
				out, err := ConvertRequest(body, dir)
				require.NoError(t, err)
				benchSink = out
			})
			require.LessOrEqual(t, allocs, byK[k],
				"%s k=%d：%.1f allocs/op 高于 BASE 的 %.1f", dir, k, allocs, byK[k])
			if dir == domain.ProtocolConvertChatToResp {
				require.Equal(t, byK[1], allocs, "%s k=%d：分配数必须与 k=1 相同（每请求一次配对）", dir, k)
			}
		}
	}
}

// toolPairDecls k 条已声明调用的字面。
func toolPairDecls(k int) []string {
	out := make([]string, 0, k)
	for i := 1; i <= k; i++ {
		out = append(out, `{"id":"c`+pairNum(i)+`","type":"function","function":{"name":"f`+pairNum(i)+`","arguments":"{}"}}`)
	}
	return out
}

// toolPairResults 与 toolPairDecls 配对的 k 条工具结果字面。
func toolPairResults(k int) []string {
	out := make([]string, 0, k)
	for i := 1; i <= k; i++ {
		out = append(out, `{"role":"tool","tool_call_id":"c`+pairNum(i)+`","content":"ok"}`)
	}
	return out
}

// pairNum 小整数转字符串（`itoa` 已被 `toolschema_freeze_test.go` 占用；本文件
// 只需 k ≤ 32 的一位/两位形态，不引 strconv）。
func pairNum(i int) string {
	if i < 10 {
		return string(rune('0' + i))
	}
	return string(rune('0'+i/10)) + string(rune('0'+i%10))
}

// gjsonParse 测试用：解析字面量成 gjson.Result。
func gjsonParse(t *testing.T, s string) gjson.Result {
	t.Helper()
	require.True(t, json.Valid([]byte(s)), "测试夹具必须是合法 JSON：%s", s)
	return gjson.Parse(s)
}
