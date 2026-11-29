// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package probe

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// 本文件钉住「探测数据面」的四个分叉点：输出 token 上限、成功 ⇔ 抽到非空可展示
// 输出（chat 的 tool_calls/reasoning_content 补投影、finish_reason 语义删除）、
// 201/206 与 200 同一套抽取、codex response.incomplete 是终态、以及 preview 的
// 64 KiB 截断位只在该截断时置位。
//
// 刻意**不写**「校验面等于抽取面」的测试：改造后那是 `extract(x) != ""` 与自身
// 比较，永远绿。每个分叉点各有一条只对该分叉敏感的 fixture。

// TestProbeStaticPayloadOutputTokens 三种静态文本格式都必须请求 32000 输出 token。
// 16 个 token 会让任何需要推理的问题在推理阶段就被截断，健康账号因此被判失败。
// 断言同时比常量与字面量 16：常量被改小（含改回 16）时两条一起红。
func TestProbeStaticPayloadOutputTokens(t *testing.T) {
	cases := []struct {
		format domain.RequestFormat
		field  string
	}{
		{domain.FormatOpenAIChat, "max_tokens"},
		{domain.FormatOpenAIResponses, "max_output_tokens"},
		{domain.FormatOpenAIResponsesWS, "max_output_tokens"},
		{domain.FormatAnthropic, "max_tokens"},
	}
	for _, tc := range cases {
		t.Run(string(tc.format), func(t *testing.T) {
			payload := staticPayload(tc.format, "up-model", domain.ProbeDefaultInputText)
			require.NotEmpty(t, payload, "格式必须产出请求体")

			got := gjson.GetBytes(payload, tc.field)
			require.True(t, got.Exists(), "%s 必须是 %s 上的真实字段（不是 max_tokens 与 max_output_tokens 选错）", tc.format, tc.field)
			require.Equal(t, int64(domain.ProbeDefaultOutputTokens), got.Int(),
				"%s 必须请求 ProbeDefaultOutputTokens", tc.field)
			require.Greater(t, got.Int(), int64(16), "旧值 16 会在推理阶段截断，健康账号被判失败")
		})
	}
}

// TestProbeChatToolCallsFeedsPreview tool_calls 的 arguments 是可展示内容：
// 成功判定认可它，抽取面就必须投影它。
func TestProbeChatToolCallsFeedsPreview(t *testing.T) {
	rt := contentRT(func(*http.Request) (*http.Response, error) {
		return contentResponse(http.StatusOK,
			`{"choices":[{"message":{"tool_calls":[{"id":"c1","function":{"name":"answer","arguments":"{\"answer\":21}"}}]}}]}`), nil
	})
	res := newTestProber(t, rt).Probe(context.Background(), contentSpec(domain.FormatOpenAIChat))
	require.True(t, res.Success, "error=%s", res.Error)
	require.Contains(t, res.OutputPreview, "21", "tool_calls.arguments 必须进入 preview")
}

// TestProbeChatReasoningFeedsPreview content 为空时 reasoning_content 是唯一的
// 可读输出。
func TestProbeChatReasoningFeedsPreview(t *testing.T) {
	rt := contentRT(func(*http.Request) (*http.Response, error) {
		return contentResponse(http.StatusOK,
			`{"choices":[{"message":{"content":"","reasoning_content":"21"}}]}`), nil
	})
	res := newTestProber(t, rt).Probe(context.Background(), contentSpec(domain.FormatOpenAIChat))
	require.True(t, res.Success, "error=%s", res.Error)
	require.Contains(t, res.OutputPreview, "21", "reasoning_content 必须进入 preview")
}

// TestProbeChatFinishReasonOnlyFails 是「finish_reason 语义删除」的锚点：
// finish_reason 只说「模型停下来了」，不携带可展示内容。旧行为判成功（preview 为空，
// 规则的正则比对必然失败），此后必须判 upstream response missing usable output。
func TestProbeChatFinishReasonOnlyFails(t *testing.T) {
	rt := contentRT(func(*http.Request) (*http.Response, error) {
		return contentResponse(http.StatusOK, `{"choices":[{"message":{"content":""},"finish_reason":"stop"}]}`), nil
	})
	res := newTestProber(t, rt).Probe(context.Background(), contentSpec(domain.FormatOpenAIChat))
	require.False(t, res.Success, "只有 finish_reason 不是可用输出")
	require.Equal(t, domain.ProbeErrorNoUsableOutput, res.Error)
	require.Empty(t, res.OutputPreview)
}

// TestProbeToolCallsEmptyArgumentsIsNoOutput 模型发起了工具调用却没给参数，
// 不是可判定的内容。
func TestProbeToolCallsEmptyArgumentsIsNoOutput(t *testing.T) {
	rt := contentRT(func(*http.Request) (*http.Response, error) {
		return contentResponse(http.StatusOK,
			`{"choices":[{"message":{"tool_calls":[{"id":"c1","function":{"name":"answer","arguments":""}}]}}]}`), nil
	})
	res := newTestProber(t, rt).Probe(context.Background(), contentSpec(domain.FormatOpenAIChat))
	require.False(t, res.Success, "空 arguments 不得被当成内容")
	require.Equal(t, domain.ProbeErrorNoUsableOutput, res.Error)
	require.Empty(t, res.OutputPreview)
}

// TestProbe201HasPreview 删掉 200-only 抽取门槛：201 与 200 走同一套抽取，
// 不再出现「Success=true 但 preview 为空」的 2xx。
func TestProbe201HasPreview(t *testing.T) {
	rt := contentRT(func(*http.Request) (*http.Response, error) {
		return contentResponse(http.StatusCreated, `{"choices":[{"message":{"content":"ok"}}]}`), nil
	})
	res := newTestProber(t, rt).Probe(context.Background(), contentSpec(domain.FormatOpenAIChat))
	require.True(t, res.Success, "201 仍是 2xx")
	require.Equal(t, http.StatusCreated, res.StatusCode)
	require.Equal(t, "ok", res.OutputPreview, "201 必须与 200 一样抽取")
}

// TestProbeCodexIncompleteIsTerminal response.incomplete 是终态：上游按
// max_output_tokens 截断是「有输出但不完整」，不是流断了。缺这条分支时扫描器
// 会读到 EOF 并把错误固定成 upstream stream failed，健康账号被误判为故障。
func TestProbeCodexIncompleteIsTerminal(t *testing.T) {
	// data 里给出白名单内的 code：既验证终态分类，也验证 detail 只取允许表。
	body := "event: response.incomplete\n" +
		"data: {\"type\":\"response.incomplete\",\"response\":{\"error\":{\"code\":\"context_length_exceeded\"}}}\n\n"
	rt := contentRT(func(*http.Request) (*http.Response, error) {
		return contentResponseBytes(http.StatusOK, []byte(body),
			http.Header{"Content-Type": {"text/event-stream"}}), nil
	})
	spec := contentSpec(domain.FormatOpenAIResponses)
	spec.CredentialType = credential.TypeCodexPAT
	spec.Credential = "pat-test"

	res := newTestProber(t, rt).Probe(context.Background(), spec)
	require.False(t, res.Success)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Equal(t, domain.ProbeErrorNoUsableOutput, res.Error)
	require.NotEqual(t, domain.ProbeErrorStreamFailed, res.Error,
		"截断不是传输故障：误报 stream failed 会让健康账号被当故障账号")
	require.Equal(t, "code=context_length_exceeded", res.Detail)
}

// TestProbeCodexIncompleteByNameOnly 事件名本身也是终态信号：data 不可解析时
// 仍必须收为 incomplete，而不是退回 EOF 的 stream failed。
func TestProbeCodexIncompleteByNameOnly(t *testing.T) {
	// 无 data 行：事件名决定结论。
	body := "event: response.incomplete\n\n"
	rt := contentRT(func(*http.Request) (*http.Response, error) {
		return contentResponseBytes(http.StatusOK, []byte(body),
			http.Header{"Content-Type": {"text/event-stream"}}), nil
	})
	spec := contentSpec(domain.FormatOpenAIResponses)
	spec.CredentialType = credential.TypeCodexPAT
	spec.Credential = "pat-test"

	res := newTestProber(t, rt).Probe(context.Background(), spec)
	require.False(t, res.Success)
	require.Equal(t, domain.ProbeErrorNoUsableOutput, res.Error)
	require.Empty(t, res.Detail, "无 data ⇒ 无白名单 code")
}

// TestProbePreviewTruncatedOnlyOn64KiB 65 KiB 正文必须被截到 64 KiB 并置位
// PreviewTruncated（规则据此降级为不可判定，而不是判账号失败）。
func TestProbePreviewTruncatedOnlyOn64KiB(t *testing.T) {
	huge := strings.Repeat("y", domain.ProbePreviewMaxLen+1024)
	rt := contentRT(func(*http.Request) (*http.Response, error) {
		return contentResponse(http.StatusOK, `{"choices":[{"message":{"content":"`+huge+`"}}]}`), nil
	})
	res := newTestProber(t, rt).Probe(context.Background(), contentSpec(domain.FormatOpenAIChat))
	require.True(t, res.Success, "截断是我们主动丢数据，不是探测失败")
	require.True(t, res.PreviewTruncated, "超过 64 KiB 必须报告截断")
	require.Len(t, res.OutputPreview, domain.ProbePreviewMaxLen)
}

// TestProbePreviewTruncatedFalseWhenShort 防「恒 true」：未触顶时不得置位。
func TestProbePreviewTruncatedFalseWhenShort(t *testing.T) {
	rt := contentRT(func(*http.Request) (*http.Response, error) {
		return contentResponse(http.StatusOK, `{"choices":[{"message":{"content":"21"}}]}`), nil
	})
	res := newTestProber(t, rt).Probe(context.Background(), contentSpec(domain.FormatOpenAIChat))
	require.True(t, res.Success)
	require.Equal(t, "21", res.OutputPreview)
	require.False(t, res.PreviewTruncated, "短内容不得报告截断")
}

// TestProbeSearchCompletedWithoutTextFails validateSearch 与 extractSearchPreview
// 同一谓词：status=="completed" 但没有任何可读文本不是可判定输出。
func TestProbeSearchCompletedWithoutTextFails(t *testing.T) {
	rt := contentRT(func(*http.Request) (*http.Response, error) {
		return contentResponse(http.StatusOK, `{"status":"completed","output":"","results":[]}`), nil
	})
	res := newTestProber(t, rt).Probe(context.Background(), contentSearchSpec())
	require.False(t, res.Success, "完成了不等于有可读文本")
	require.Equal(t, domain.ProbeErrorNoUsableOutput, res.Error)
}

// TestProbeSearchResultsWithoutTextFails results 里有 url 但 title/content 皆空：
// url 永不投影，所以没有可判定内容（旧行为是成功 + 空 preview）。
func TestProbeSearchResultsWithoutTextFails(t *testing.T) {
	rt := contentRT(func(*http.Request) (*http.Response, error) {
		return contentResponse(http.StatusOK,
			`{"status":"completed","results":[{"web_search":{"url":"https://example.com/21"}}]}`), nil
	})
	res := newTestProber(t, rt).Probe(context.Background(), contentSearchSpec())
	require.False(t, res.Success, "url 不可投影 ⇒ 无可判定输出")
	require.Equal(t, domain.ProbeErrorNoUsableOutput, res.Error)
	require.Empty(t, res.OutputPreview)
}

// TestProbeCodexCompletedPreviewMatchesStaticResponses codex 与静态 responses 两条
// lane 对同一份 response 对象必须抽出同一段文本（顶层 output_text 优先）。
func TestProbeCodexCompletedPreviewMatchesStaticResponses(t *testing.T) {
	const response = `{"output_text":"TOP","output":[{"type":"message","content":[{"type":"output_text","text":"NESTED"}]}]}`

	codexRT := contentRT(func(*http.Request) (*http.Response, error) {
		return contentResponse(http.StatusOK, codexCompletedSSE(response)), nil
	})
	codexSpec := contentSpec(domain.FormatOpenAIResponses)
	codexSpec.CredentialType = credential.TypeCodexPAT
	codexSpec.Credential = "pat-test"
	codexRes := newTestProber(t, codexRT).Probe(context.Background(), codexSpec)

	staticRT := contentRT(func(*http.Request) (*http.Response, error) {
		return contentResponse(http.StatusOK, response), nil
	})
	staticRes := newTestProber(t, staticRT).Probe(context.Background(), contentSpec(domain.FormatOpenAIResponses))

	require.True(t, codexRes.Success, "error=%s", codexRes.Error)
	require.True(t, staticRes.Success, "error=%s", staticRes.Error)
	require.Equal(t, "TOP", staticRes.OutputPreview)
	require.Equal(t, staticRes.OutputPreview, codexRes.OutputPreview,
		"同一份 response 在静态与 codex 两条 lane 上必须抽出同一段文本")
}

// TestTruncateBytesReportsTruncation 截断位只在该截断时为 true，且按 UTF-8
// 边界回退（不产生半个字符）。
func TestTruncateBytesReportsTruncation(t *testing.T) {
	out, truncated := truncateBytes("short", 16)
	require.Equal(t, "short", out)
	require.False(t, truncated)

	// 「中」是 3 字节：max=4 时 s[:4] 不是合法 UTF-8，必须回退到 3 字节。
	out, truncated = truncateBytes("中中", 4)
	require.Equal(t, "中", out)
	require.True(t, truncated)
	require.True(t, bytes.Equal([]byte("中"), []byte(out)))
}
