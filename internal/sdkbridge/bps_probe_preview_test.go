// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	bpssdk "github.com/is7Qin/bps-sdk"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// TestBPSTopLevelOutputTextPrefersTopLevel bpsOutputText 的**判据**与静态
// responses lane 一致：原始 JSON 有顶层 output_text 时优先用它。
//
// 这条只在原始字节可见的层面成立。**BPS 的 SSE 聚合路径拿不到这个字段**：
// bps-sdk 的 Response 没有 output_text 字段，responseFromMap 与 Raw 重编码都会
// 把它丢掉，而 sdkbridge 无法从 SDK 侧补救（wire.Scanner 是 internal 包）。所以
// 该用例只钉 decode 判据本身，不承诺聚合路径能看到顶层字段——见下一条端到端
// 用例里的说明。
func TestBPSTopLevelOutputTextPrefersTopLevel(t *testing.T) {
	require.Equal(t, "TOP", decodeTopLevelOutputText(
		json.RawMessage(`{"output_text":"TOP","output":[{"type":"message","content":[{"type":"output_text","text":"NESTED"}]}]}`)))
	require.Empty(t, decodeTopLevelOutputText(
		json.RawMessage(`{"output":[{"type":"message","content":[{"type":"output_text","text":"NESTED"}]}]}`)))

	// 没有顶层字段时退回 output[]（与改造前行为一致）。
	var resp bpssdk.Response
	require.NoError(t, json.Unmarshal(
		[]byte(`{"output":[{"type":"message","content":[{"type":"output_text","text":"NESTED"}]}]}`), &resp))
	require.Equal(t, "NESTED", bpsOutputText(&resp))
}

// TestBPSAndResponsesPreviewAgreeWhenNoTopLevel 没有顶层字段时两条 lane 必须
// 抽出同一段文本（这是唯一能在 BPS 聚合路径上观测到的等价关系；顶层
// output_text 在聚合中被 SDK 丢弃，见上一条用例的说明）。
func TestBPSAndResponsesPreviewAgreeWhenNoTopLevel(t *testing.T) {
	const raw = `{"output":[{"type":"message","content":[{"type":"output_text","text":"NESTED"}]}]}`

	// 静态 responses lane 的判据（与 extractResponsesPreview 同形）：无顶层字段
	// ⇒ 走 output[].content[].output_text。
	require.Empty(t, gjson.Get(raw, "output_text").String(), "fixture 不得含顶层字段")
	staticPreview := gjson.Get(raw, "output.0.content.0.text").String()
	require.Equal(t, "NESTED", staticPreview)

	adapter, eg := bpsProbeFixture(t, func(*http.Request) *http.Response {
		body := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + raw + "}\n\n"
		return &http.Response{
			StatusCode: http.StatusOK, Status: "200 OK",
			Header: http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:   io.NopCloser(strings.NewReader(body)),
		}
	})
	res, err := adapter.ProbeAccount(context.Background(), BPSProbeRequest{
		Credential: bpsCredential(t), Egress: eg, Format: domain.FormatOpenAIResponses,
		RequestedModel: "gpt-5.6-sol", UpstreamModel: "gpt-5.6-sol", Input: "ping",
	})
	require.NoError(t, err)
	require.True(t, res.Success, "error=%s", res.Error)
	require.Equal(t, staticPreview, res.OutputPreview, "两条 lane 必须抽出同一段文本")
}

// TestBPSProbeSkipsReasoningOnlyOutput reasoning 项不是可展示输出（与静态
// responses lane 的 output_text 过滤一致）。
func TestBPSProbeSkipsReasoningOnlyOutput(t *testing.T) {
	adapter, eg := bpsProbeFixture(t, func(*http.Request) *http.Response {
		return bpsProbeSSE(`[{"type":"reasoning","content":[{"type":"reasoning_text","text":"hidden"}]}]`)
	})
	res, err := adapter.ProbeAccount(context.Background(), BPSProbeRequest{
		Credential: bpsCredential(t), Egress: eg, Format: domain.FormatOpenAIResponses,
		RequestedModel: "m", UpstreamModel: "m", Input: "x",
	})
	require.NoError(t, err)
	require.False(t, res.Success)
	require.Equal(t, domain.ProbeErrorNoUsableOutput, res.Error)
}
