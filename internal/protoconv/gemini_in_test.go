// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestGeminiRequestValidationRejects A6 的负例矩阵：请求面校验必须拒掉"上游会
// 400 但我们能更早、更准地报"的每一类形态，且错误恒为 errGeminiRequest
// （proxy 据此回 400 INVALID_ARGUMENT；不得与 ErrUnsupportedDirection 混淆）。
func TestGeminiRequestValidationRejects(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"not_json", `not-json`},
		{"not_object", `[]`},
		{"no_contents", `{"model":"m"}`},
		{"empty_contents", `{"contents":[]}`},
		{"contents_not_array", `{"contents":{}}`},
		{"content_not_object", `{"contents":["x"]}`},
		{"bad_role", `{"contents":[{"parts":[{"text":"x"}],"role":"assistant"}]}`},
		{"no_parts", `{"contents":[{"role":"user"}]}`},
		{"empty_parts", `{"contents":[{"parts":[],"role":"user"}]}`},
		{"part_not_object", `{"contents":[{"parts":["x"],"role":"user"}]}`},
		{"part_empty_object", `{"contents":[{"parts":[{}],"role":"user"}]}`},
		{"part_unknown_member", `{"contents":[{"parts":[{"foo":1}],"role":"user"}]}`},
		{"text_not_string", `{"contents":[{"parts":[{"text":1}],"role":"user"}]}`},
		{"inline_missing_data", `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png"}}],"role":"user"}]}`},
		{"function_call_no_name", `{"contents":[{"parts":[{"functionCall":{"args":{}}}],"role":"model"}]}`},
		{"system_not_object", `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"systemInstruction":"sys"}`},
		{"system_no_parts", `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"systemInstruction":{"parts":[]}}`},
		{"system_part_no_text", `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"systemInstruction":{"parts":[{"inlineData":{}}]}}`},
		{"generation_config_not_object", `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"generationConfig":[]}`},
		{"temperature_not_number", `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"generationConfig":{"temperature":"hot"}}`},
		{"stop_not_array", `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"generationConfig":{"stopSequences":"x"}}`},
		{"thinking_not_object", `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"generationConfig":{"thinkingConfig":1}}`},
		{"tools_not_array", `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"tools":{}}`},
		{"safety_not_array", `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"safetySettings":{}}`},
		{"tool_config_not_object", `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"toolConfig":[]}`},
	}
	for _, tc := range cases {
		out, err := ConvertRequest([]byte(tc.body), geminiDir)
		require.Error(t, err, "用例 %s 必须被拒", tc.name)
		require.True(t, errors.Is(err, errGeminiRequest), "用例 %s 必须是请求体错误哨兵（不是方向未接线）：%v", tc.name, err)
		require.False(t, errors.Is(err, ErrUnsupportedDirection), "用例 %s 不得伪装成方向未接线", tc.name)
		require.Nil(t, out, "用例 %s 拒绝时不得返回产物", tc.name)
	}
}

// TestGeminiRequestValidationAccepts 正例：role 缺省 = user、null 字段等价缺失、
// 只有 text 的 part 是最小合法体（与官方 contract 一致）。
func TestGeminiRequestValidationAccepts(t *testing.T) {
	for name, body := range map[string]string{
		"role_default":   `{"contents":[{"parts":[{"text":"x"}]}]}`,
		"role_null":      `{"contents":[{"parts":[{"text":"x"}],"role":null}]}`,
		"null_optional":  `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"systemInstruction":null,"generationConfig":null,"tools":null,"safetySettings":null,"toolConfig":null,"cachedContent":null}`,
		"inline_and_fn":  `{"contents":[{"parts":[{"inlineData":{"data":"QUJD","mimeType":"image/png"}},{"functionResponse":{"name":"f","response":{}}}],"role":"user"}]}`,
		"cached_content": `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"cachedContent":"projects/p/cachedContents/c"}`,
	} {
		out, err := ConvertRequest([]byte(body), geminiDir)
		require.NoError(t, err, "用例 %s 必须被接受", name)
		require.NotEmpty(t, out, "用例 %s 必须有产物", name)
	}
}

// TestGeminiRequestValidationSentinelIsNotDirectionUnsupported 方向哨兵与请求体
// 哨兵严格解耦（配置错的排查路径与客户端错的排查路径不能同形）。
func TestGeminiRequestValidationSentinelIsNotDirectionUnsupported(t *testing.T) {
	_, dirErr := ConvertRequest([]byte(`{"contents":[{"parts":[{"text":"x"}],"role":"user"}]}`), domain.ProtocolConvert("no_such_direction"))
	require.ErrorIs(t, dirErr, ErrUnsupportedDirection)
	_, bodyErr := ConvertRequest([]byte(`{}`), geminiDir)
	require.ErrorIs(t, bodyErr, errGeminiRequest)
	require.False(t, errors.Is(bodyErr, ErrUnsupportedDirection))
}
