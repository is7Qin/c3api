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
	require.True(t, ix.built)
	require.Equal(t, 3, ix.n, "三条声明有 id（缺 id 的那条不可配对，必须不收）")
	require.Empty(t, ix.spill, "未溢出 ⇒ spill 不分配")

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

// TestToolPairIndexOverflowSpill 声明数超过内联容量：第 9 条起进 `spill` 切片，
// **全部**声明都可配对，且 `build` 之后**不再读 `messages`**。
//
// 后半条是 B 裁 I2 的结构面判据：溢出**不许**回退成"查不到就重扫 messages"——那是
// 每条工具结果重扫一遍声明（BASE 的 O(n²) 形态），实测让 k>8 比 BASE 更慢。传一个
// 零值 `gjson.Result` 仍能配对，就证明查询路径里没有第二次扫描。
func TestToolPairIndexOverflowSpill(t *testing.T) {
	var decls []string
	for i := 1; i <= toolPairInlineCap+3; i++ {
		decls = append(decls, `{"id":"c`+pairNum(i)+`","type":"function","function":{"name":"f`+pairNum(i)+`","arguments":"{}"}}`)
	}
	msgs := gjsonParse(t, `[{"role":"assistant","content":"x","tool_calls":[`+strings.Join(decls, ",")+`]}]`)

	var ix toolPairIndex
	ix.build(msgs)
	require.Equal(t, toolPairInlineCap, ix.n, "内联部分只存到容量上限")
	require.Len(t, ix.spill, 3, "第 9 条起的声明进 spill（首次溢出才分配）")

	ResetDropCounts()
	t.Cleanup(ResetDropCounts)
	// 零值 msgs：`built` 已置位 ⇒ 不再扫 messages（回退重扫已删除）。
	none := gjson.Result{}
	for i := 1; i <= len(decls); i++ {
		id := "c" + pairNum(i)
		ref, ok := ix.pairToolResult(none, domain.ProtocolConvertChatToResp, id, "")
		require.True(t, ok, "第 %d 条声明必须配对成功（内联或 spill）", i)
		require.Equal(t, "f"+pairNum(i), ref.name)
	}
	require.Empty(t, DropCounts(), "全部命中 ⇒ 一次都不计数")
}

// TestToolPairRefsOfShapes A-Minor-1 的引用抽取表：**3 种引用形状 × 3 面**同解。
//
// 三种形状 = 两种引用字段的组合（只有 `tool_call_id` / 只有 `name` / 两者都有）；
// `pairToolResult` 让 id 优先且不回退按名查，所以"两者都有"与"只有 id"同结果。
// 三面此前各判一次：gemini 无条件传两个字段，mess/resp 按 `role=="function"` 二选一
// ⇒ 混合形状（`role:"tool"` 带 name 无 id、`role:"function"` 带 id 无 name）在同一份
// 请求上三面行为不同。现在抽取只在 `toolPairRefsOf` 一处，三面必须逐格同值。
func TestToolPairRefsOfShapes(t *testing.T) {
	// 声明的 id 与函数名**故意不同**：c1 是 id、f 是函数名 —— 于是"按 id 配上"与
	// "按名配上"在输出里可区分，形状判据不会因为两者同形而互相冒充。
	decl := `{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}`

	for _, c := range []struct {
		name     string
		msg      string // 工具结果消息字面
		wantKeep bool   // 三面是否都保留结果
		wantID   string // 保留时目标面必须写**声明的**引用（mess/resp 是 id）
		wantName string // 保留时 gemini 面必须写**声明的**函数名
	}{
		{
			name:     "tool_call_id_only",
			msg:      `{"role":"tool","tool_call_id":"c1","content":"R"}`,
			wantKeep: true, wantID: "c1", wantName: "f",
		},
		{
			name:     "name_only",
			msg:      `{"role":"function","name":"f","content":"R"}`,
			wantKeep: true, wantID: "c1", wantName: "f",
		},
		{
			name:     "both_fields",
			msg:      `{"role":"tool","tool_call_id":"c1","name":"f","content":"R"}`,
			wantKeep: true, wantID: "c1", wantName: "f",
		},
		{
			// 混合形状 ①：`tool` 行只给了 `name`（没有 id）。字段是引用 ⇒ 按名配上。
			// 按角色收窄的旧实现会把它判成孤儿（计 `tool_result_orphan` 并丢弃）。
			name:     "mixed_name_on_tool_role",
			msg:      `{"role":"tool","name":"f","content":"R"}`,
			wantKeep: true, wantID: "c1", wantName: "f",
		},
		{
			// 混合形状 ②：`function` 行只给了 `tool_call_id`。同上，按 id 配上。
			name:     "mixed_id_on_function_role",
			msg:      `{"role":"function","tool_call_id":"c1","content":"R"}`,
			wantKeep: true, wantID: "c1", wantName: "f",
		},
		{
			// 对照：两种引用都**没声明过** ⇒ 三面一致丢弃 + 各计一次。
			name:     "undeclared_both_fields",
			msg:      `{"role":"tool","tool_call_id":"cX","name":"nope","content":"R"}`,
			wantKeep: false,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := toolPairBody(decl, c.msg)
			// idRaw 写成 `"c1"`（带引号）——mess 的 `tool_use_id` / resp 的 `call_id`
			// 都是原字面照写，所以断言里带引号。
			for _, dir := range []domain.ProtocolConvert{
				domain.ProtocolConvertChatToMess,
				domain.ProtocolConvertChatToResp,
				domain.ProtocolConvertChatToGemini,
			} {
				ResetDropCounts()
				out, err := ConvertRequest(body, dir)
				require.NoError(t, err)
				if !c.wantKeep {
					require.NotContains(t, string(out), `"R"`, "%s：未声明的引用必须丢弃", dir)
					require.Equal(t, int64(1), DropCounts()[toolPairKey(dir)],
						"%s：孤儿恰好计一次（方向 + 请求面 + 同一个键）", dir)
					continue
				}
				require.Contains(t, string(out), "R", "%s：已声明的工具结果不得丢失", dir)
				require.Empty(t, DropCounts(), "%s：命中就不计数", dir)
				if dir == domain.ProtocolConvertChatToGemini {
					require.Contains(t, string(out), `"functionResponse":{"name":"`+c.wantName+`"`,
						"%s：gemini 面写**声明的**函数名", dir)
					continue
				}
				require.Contains(t, string(out), c.wantID,
					"%s：目标面写**声明的** call id（不是引用原文）", dir)
			}
		})
	}
	ResetDropCounts()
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
// 三条断言：
//  1. 不高于上表（配对索引没有把分配放大）；
//  2. chat_to_resp 在 k=1..8 上**恒定**——一份工具结果再多也不多分配，证明配对
//     是"每请求一次"而不是"每条结果一次"（旧的 chat→mess 实现是每条结果重扫）；
//  3. **溢出面的分配是"存储"而不是"查询"**（B 裁 I2 的取舍记账）：k>8 时第 9 条起进
//     `spill`，每涨一次容量才多 1 次分配。`chat_to_resp` 只读借用输入后，k=1..8
//     恒为 2，k=9/16 都是 3、k=24 是 4、k=50 是 6、k=200 是 8。**只要
//     还有结果再查一次就多一次分配，这条就会红**（那是"每条结果重扫/重建"的形状）。
func TestToolPairAllocsNotAboveBase(t *testing.T) {
	const chatToRespInlineAllocs = 2.0 // 只读借用输入，精确值比历史上限少一次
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
				require.Equal(t, chatToRespInlineAllocs, allocs, "%s k=%d：分配数必须与 k=1 相同（每请求一次配对）", dir, k)
			}
		}
	}

	// 溢出面：chat_to_resp 的分配数 = 内联基线 + spill 的容量增长次数。
	// k=9/16 共用首块 cap 8，24 涨到 16，50 → 32/64，200 → 128/256。
	spillBlocks := map[int]float64{9: 3, 16: 3, 24: 4, 50: 6, 100: 7, 200: 8}
	for _, k := range []int{9, 16, 24, 50, 100, 200} {
		body := toolPairBody(strings.Join(toolPairDecls(k), ","), strings.Join(toolPairResults(k), ","))
		allocs := testing.AllocsPerRun(20, func() {
			out, err := ConvertRequest(body, domain.ProtocolConvertChatToResp)
			require.NoError(t, err)
			benchSink = out
		})
		require.Equal(t, spillBlocks[k], allocs,
			"chat_to_resp k=%d：%.1f allocs/op ≠ 内联 %.0f + spill 容量增长 %.0f",
			k, allocs, chatToRespInlineAllocs, spillBlocks[k]-chatToRespInlineAllocs)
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
