// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/protoconv"
)

// --- A13：`setStreamAndModel` 对 mess→chat / resp→chat 字节等价 ---
//
// 转换车道的流式 body 处理从 `setModel(body, sel.Model)` 改成
// `setStreamAndModel(body, true, sel.Model)`（gemini 的 stream 在 URL 而不在
// body，必须显式注入 `"stream":true`）。既有两方向的上游体本来就带
// `"stream":true` ⇒ 走 `setStreamAndModel` 的短路分支，**必须逐字节相同**
// （含键序、无多余空格、原切片不变）。

func TestConvertedStreamBodyByteEquivalent(t *testing.T) {
	cases := []struct {
		name   string
		dir    domain.ProtocolConvert
		client string
	}{
		{
			name: "mess_to_chat",
			dir:  domain.ProtocolConvertMessToChat,
			client: `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}],` +
				`"stream":true}`,
		},
		{
			name:   "resp_to_chat",
			dir:    domain.ProtocolConvertRespToChat,
			client: `{"model":"m","input":"hi","stream":true}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conv, err := protoconv.ConvertRequest([]byte(tc.client), tc.dir)
			require.NoError(t, err)
			require.True(t, bytes.Contains(conv, []byte(`"stream":true`)),
				"前置：转换后的上游体已带 stream:true（否则本用例失去意义）：%s", conv)

			// 真打桩上游体也是这个形态（model 仍是客户端模型，需 sel.Model 改写）。
			for _, model := range []string{"m", "upstream-model"} {
				base, err := setModel(conv, model)
				require.NoError(t, err)
				got, err := setStreamAndModel(conv, true, model)
				require.NoError(t, err)
				require.Equal(t, base, got, "模型 %q：setStreamAndModel 必须与 setModel 逐字节相同", model)
			}

			// 同值路径必须返回**原切片**（零拷贝，热路径无新增分配）。
			got, err := setStreamAndModel(conv, true, "m")
			require.NoError(t, err)
			require.Equal(t, len(conv), len(got))
			if len(conv) > 0 {
				require.Same(t, &conv[0], &got[0], "stream 与 model 都已正确时不得复制 body")
			}
		})
	}
}

// TestSetStreamAndModelInjectsForGemini gemini 的上游体**没有** stream 键（URL 表达），
// 必须被注入 true——这是唯一与 `setModel` 不同的分支。
func TestSetStreamAndModelInjectsForGemini(t *testing.T) {
	body := []byte(`{"messages":[{"content":"hi","role":"user"}],"model":"m"}`)
	got, err := setStreamAndModel(body, true, "m")
	require.NoError(t, err)
	require.Contains(t, string(got), `"stream":true`)
	require.NotEqual(t, body, got)
}
