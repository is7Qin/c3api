// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 终态判据的**跨包一致性**（spec backlog-behavior-fixes S2 / A9）。
//
// 同一个事实（「这个 RESP 流事件是不是终态」）现在有三处读者，判据必须同源：
//   - `protoconv.RespSourceTerminal`：转换器（chat / mess 客户端的收尾路径）；
//   - `responses_frame.go` 的 `respFrameKind.terminal()` / `usageTerminal()` 与
//     `responsesFrameInfo.Terminal` / `usageTerminal()`：四个车道的计数、轮状态机
//     与 usage 门；
//   - `ws_relay.go` 的两个 oracle（`isResponsesTerminal` / `isResponsesTerminalType`）。
//
// 三者**有意不共享代码**（protoconv 与 proxy 不同包；oracle 必须自带字面量才能
// 证伪生产常量），所以用本用例逐项对照。任何一处新增/改名而其余没跟上 ⇒ 这里红。

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/protoconv"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// TestRespSourceTerminalCrossPackageParity A9 真值表：事件名 → (终态?, usage 口径
// 计费?)。三个读者必须逐项同值；usage 口径额外钉住「failed 是终态但**不**计费」。
func TestRespSourceTerminalCrossPackageParity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		terminal bool
		billed   bool // usage 口径终态 = completed|incomplete
	}{
		{"response.completed", true, true},
		{"response.incomplete", true, true},
		{"response.failed", true, false},
		// 非终态：热路径主体与结构帧
		{"response.created", false, false},
		{"response.output_text.delta", false, false},
		{"response.output_item.done", false, false},
		{"response.function_call_arguments.delta", false, false},
		{"response.in_progress", false, false},
		// 边界：精确相等，不做子串/大小写匹配
		{"Response.Completed", false, false},
		{"response.completedx", false, false},
		{"completed", false, false},
		{"", false, false},
		{"[DONE]", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// ① protoconv（转换器唯一判据）
			status := protoconv.RespSourceTerminal(tc.name)
			require.Equal(t, tc.terminal, status != protoconv.RespSourceAlive,
				"protoconv.RespSourceTerminal(%q) 的终态口径", tc.name)
			require.Equal(t, tc.billed, status == protoconv.RespSourceCompleted ||
				status == protoconv.RespSourceIncomplete,
				"protoconv 的 usage 口径（completed|incomplete，不含 failed）")

			// ② proxy 分类器：data-only 帧（WS 裸帧 / 无 event 行的 HTTP 帧）
			data := []byte(`{"type":"` + tc.name + `"}`)
			kind := classifyResponsesData(data)
			require.Equal(t, tc.terminal, kind.terminal(), "classifyResponsesData(%q).terminal()", tc.name)
			require.Equal(t, tc.billed, kind.usageTerminal(), "classifyResponsesData(%q).usageTerminal()", tc.name)

			// ③ 带 event 行的完整帧：Terminal/usageTerminal 两来源（data.type 与
			// event 名）都必须一致
			ev := sserelay.Event{
				Raw:   []byte("event: " + tc.name + "\ndata: " + string(data) + "\n\n"),
				Event: []byte(tc.name),
				Data:  data,
			}
			info := classifyResponsesFrame(ev)
			require.Equal(t, tc.terminal, info.Terminal, "classifyResponsesFrame(%q).Terminal", tc.name)
			require.Equal(t, tc.billed, info.usageTerminal(), "classifyResponsesFrame(%q).usageTerminal()", tc.name)

			// ④ ws_relay 的两个 oracle（独立字面量）
			require.Equal(t, tc.terminal, isResponsesTerminalType([]byte(tc.name)),
				"isResponsesTerminalType(%q)", tc.name)
			require.Equal(t, tc.terminal, isResponsesTerminal(ev), "isResponsesTerminal(%q)", tc.name)
		})
	}
}

// TestRespSourceTerminalParityEventNameOnly 三类帧的 event 名与 data.type **不一致**
// 时，两个读者也必须同向（事件名优先，data 兜底）：
//   - event 名说终态、data 无 type（非规范上游）⇒ 两个读者都判终态；
//   - data 说终态、无 event 行 ⇒ 两个读者都判终态；
//   - 都不说 ⇒ 都不判。
func TestRespSourceTerminalParityEventNameOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		ev   sserelay.Event
	}{
		{
			name: "event 名 completed、data 无 type",
			ev: sserelay.Event{
				Raw:   []byte("event: response.completed\ndata: {\"id\":\"r\"}\n\n"),
				Event: []byte("response.completed"),
				Data:  []byte(`{"id":"r"}`),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := classifyResponsesFrame(tc.ev)
			require.True(t, info.Terminal, "event 名是终态 ⇒ 分类器判终态")
			require.True(t, info.usageTerminal(), "completed 计费")
			require.True(t, isResponsesTerminal(tc.ev))
			require.Equal(t, protoconv.RespSourceCompleted, protoconv.RespSourceTerminal(string(tc.ev.Event)),
				"转换器按同一事件名判同一结论")
		})
	}

	// data 说终态、无 event 行（缺名帧）：分类器从 data.type 认出；转换器侧同样的
	// 推断发生在 `StreamMapper.Map`（`sserelay.InferEventName`），判据仍是同一个函数。
	data := []byte(`{"type":"response.incomplete","response":{"id":"r","status":"incomplete"}}`)
	info := classifyResponsesData(data)
	require.True(t, info.terminal(), "缺名帧按 data.type 判终态")
	require.True(t, info.usageTerminal(), "incomplete 计费")
	require.Equal(t, protoconv.RespSourceIncomplete,
		protoconv.RespSourceTerminal(string(sserelay.InferEventName(data))), "推断出的名字落到同一判据")

	// 都不说：非终态
	require.False(t, classifyResponsesData([]byte(`{"delta":"hi"}`)).terminal())
	require.Equal(t, protoconv.RespSourceAlive, protoconv.RespSourceTerminal(""))
}
