// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// TestChatToGeminiResponseIDParityVsBase `chat_to_gemini` 是 T3-0 冻结方向：
// `id` 的读取路径必须与 BASE 逐字节一致（P7 评审 Important）。
//
// BASE 用 `decodeObjLoose` + `str(root,"responseId")`：**只接受字符串**（数字/布尔
// ⇒ 空 ⇒ 兜底常量 `chatcmpl-gemini`），**重复键取最后一个**（`encoding/json` 解进
// map 的语义）。改用 gjson `.String()` 会同时改掉这两件事（`123`→`"123"`、
// `true`→`"true"`、重复键取第一个）⇒ 本用例把四种形态的 BASE 期望值钉死。
func TestChatToGeminiResponseIDParityVsBase(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"string", `{"candidates":[{"content":{"parts":[{"text":"x"}]}}],"responseId":"r1"}`, "r1"},
		{"number", `{"candidates":[{"content":{"parts":[{"text":"x"}]}}],"responseId":123}`, "chatcmpl-gemini"},
		{"bool", `{"candidates":[{"content":{"parts":[{"text":"x"}]}}],"responseId":true}`, "chatcmpl-gemini"},
		{"duplicate_keys_last_wins", `{"candidates":[{"content":{"parts":[{"text":"x"}]}}],"responseId":"a","responseId":"b"}`, "b"},
		{"empty_string", `{"candidates":[{"content":[{"text":"x"}]}],"responseId":""}`, "chatcmpl-gemini"},
		{"absent", `{"candidates":[{"content":{"parts":[{"text":"x"}]}}]}`, "chatcmpl-gemini"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetDropCounts()
			out, err := ConvertResponse([]byte(tc.body), domain.ProtocolConvertChatToGemini)
			require.NoError(t, err)
			require.Equal(t, tc.want, gjson.GetBytes(out, "id").String(),
				"chat 面的 id 必须与 BASE 逐字节一致（%s 形态）", tc.name)
		})
	}
	// 新两面（本切片新增，无 BASE 契约）用 `src.responseID`：非字符串形态同样不采纳
	// （同一道类型门），落各自的兜底常量。
	t.Run("new_faces_type_gate", func(t *testing.T) {
		ResetDropCounts()
		out, err := ConvertResponse([]byte(`{"candidates":[{"content":{"parts":[{"text":"x"}]}}],"responseId":123}`),
			domain.ProtocolConvertRespToGemini)
		require.NoError(t, err)
		require.Equal(t, "resp_gemini", gjson.GetBytes(out, "id").String(),
			"resp 面：非字符串 responseId 不采纳 ⇒ 兜底 resp_gemini")

		ResetDropCounts()
		out, err = ConvertResponse([]byte(`{"candidates":[{"content":{"parts":[{"text":"x"}]}}],"responseId":123}`),
			domain.ProtocolConvertMessToGemini)
		require.NoError(t, err)
		require.Equal(t, "msg_gemini", gjson.GetBytes(out, "id").String(),
			"mess 面：非字符串 responseId 不采纳 ⇒ 兜底 msg_gemini（不得强转成 123）")
	})
}
