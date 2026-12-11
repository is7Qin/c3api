// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// mess 客户端 → gemini 上游的**请求面**（spec resp-mess-to-gemini §4.4 / A4）。
const messGeminiDir = domain.ProtocolConvertMessToGemini

// messDropKey 丢弃计数键（"<方向>|<面>|<字段>"）。
func messDropKey(field string) string { return string(messGeminiDir) + "|req|" + field }

// TestMessToGeminiRequestText 最小体：system 字符串 + 一轮 user 文本 + 采样参数 +
// stop_sequences。
func TestMessToGeminiRequestText(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","system":"sys","max_tokens":128,"temperature":0.5,"top_p":0.9,
		"stop_sequences":["a","b"],"messages":[{"role":"user","content":"hi"}]}`
	out, err := ConvertRequest([]byte(in), messGeminiDir)
	require.NoError(t, err)
	require.Equal(t,
		`{"contents":[{"parts":[{"text":"hi"}],"role":"user"}],"generationConfig":{"maxOutputTokens":128,"stopSequences":["a","b"],"temperature":0.5,"topP":0.9},"model":"m","stream":false,"systemInstruction":{"parts":[{"text":"sys"}]}}`,
		string(out), "请求侧字节级 golden：system → systemInstruction、max_tokens → maxOutputTokens")
	require.Empty(t, DropCounts())
}

// TestMessToGeminiRequestSystem mess 的 `system` 两种形态：字符串与块数组（非 text
// 块 ⇒ `system_block`）。
func TestMessToGeminiRequestSystem(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","max_tokens":64,"system":[{"type":"text","text":"a"},{"type":"image"},{"type":"text","text":"b"}],
		"messages":[{"role":"user","content":"x"}]}`
	out, err := ConvertRequest([]byte(in), messGeminiDir)
	require.NoError(t, err)
	require.Equal(t, "a\nb", gjson.GetBytes(out, "systemInstruction.parts.0.text").String(),
		"system 块折叠成一段（`\\n` 分隔）")
	require.Equal(t, int64(1), DropCounts()[messDropKey("system_block")])
}

// TestMessToGeminiRequestToolResult tool_result → functionResponse：按 tool_use_id
// 回配 name，`is_error` 反映到 `response.error`，块数组里的非 text 块计
// `tool_result_block`。
func TestMessToGeminiRequestToolResult(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","max_tokens":64,"messages":[
		{"role":"user","content":"q"},
		{"role":"assistant","content":[
			{"type":"text","text":"calling"},
			{"type":"tool_use","id":"t1","name":"f","input":{"a":1}}]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"ok"},{"type":"image"}],"is_error":true}]}
	]}`
	out, err := ConvertRequest([]byte(in), messGeminiDir)
	require.NoError(t, err)
	require.Equal(t, `{"contents":[`+
		`{"parts":[{"text":"q"}],"role":"user"},`+
		`{"parts":[{"text":"calling"},{"functionCall":{"args":{"a":1},"name":"f"}}],"role":"model"},`+
		`{"parts":[{"functionResponse":{"name":"f","response":{"error":"ok"}}}],"role":"user"}`+
		`],"generationConfig":{"maxOutputTokens":64},"model":"m","stream":false}`,
		string(out), "tool_result → functionResponse（is_error ⇒ response.error；非 text 块丢弃）")
	require.Equal(t, int64(1), DropCounts()[messDropKey("tool_result_block")])
}

// TestMessToGeminiRequestToolResultOrphan 孤儿 tool_result（没有对应 tool_use）⇒
// 不发 + 计 `tool_result_orphan`。
func TestMessToGeminiRequestToolResultOrphan(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","max_tokens":64,"messages":[
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"ghost","content":"x"}]}]}`
	out, err := ConvertRequest([]byte(in), messGeminiDir)
	require.NoError(t, err)
	require.Equal(t, 0, len(gjson.GetBytes(out, "contents").Array()), "孤儿结果整条不发")
	require.Equal(t, int64(1), DropCounts()[messDropKey("tool_result_orphan")])
}

// TestMessToGeminiRequestImages 图片四形态：base64 缺 `media_type` ⇒ image/png；
// 白名单外 mime ⇒ `image_data_mime`；空 data / 空 url ⇒ `image_empty`；url/file
// 源 ⇒ `image_url_remote` / `image_file`；未知 source ⇒ `image_source`。
func TestMessToGeminiRequestImages(t *testing.T) {
	cases := []struct {
		name string
		blk  string
		want string // inlineData 的 mimeType；"" = 不发
		key  string
	}{
		{"default_png", `{"type":"image","source":{"type":"base64","data":"QUJD"}}`, "image/png", ""},
		{"explicit_jpeg", `{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"QUJD"}}`, "image/jpeg", ""},
		{"bad_mime", `{"type":"image","source":{"type":"base64","media_type":"image/gif","data":"QUJD"}}`, "", "image_data_mime"},
		{"empty_data", `{"type":"image","source":{"type":"base64","media_type":"image/png","data":""}}`, "", "image_empty"},
		{"url", `{"type":"image","source":{"type":"url","url":"https://e.com/i.png"}}`, "", "image_url_remote"},
		{"file", `{"type":"image","source":{"type":"file","file_id":"f"}}`, "", "image_file"},
		{"unknown_source", `{"type":"image","source":{"type":"weird"}}`, "", "image_source"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetDropCounts()
			in := `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":[` + tc.blk + `]}]}`
			out, err := ConvertRequest([]byte(in), messGeminiDir)
			require.NoError(t, err)
			if tc.want == "" {
				require.Equal(t, 0, len(gjson.GetBytes(out, "contents").Array()), "整 part 丢弃")
			} else {
				require.Equal(t, tc.want, gjson.GetBytes(out, "contents.0.parts.0.inlineData.mimeType").String())
				require.Equal(t, "QUJD", gjson.GetBytes(out, "contents.0.parts.0.inlineData.data").String())
			}
			if tc.key == "" {
				require.Empty(t, DropCounts(), "合法形态不计数")
			} else {
				require.Equal(t, int64(1), DropCounts()[messDropKey(tc.key)])
			}
		})
	}
}

// TestMessToGeminiRequestDocument document 只有 `source.type=="text"` 能降级为文本
// part（字段是 `source.data`，不是 `data`）；其余源计 `document`。
func TestMessToGeminiRequestDocument(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":[
		{"type":"document","source":{"type":"text","data":"doc body"}}]}]}`
	out, err := ConvertRequest([]byte(in), messGeminiDir)
	require.NoError(t, err)
	require.Equal(t, "doc body", gjson.GetBytes(out, "contents.0.parts.0.text").String())

	t.Run("url_source", func(t *testing.T) {
		ResetDropCounts()
		in := `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":[
			{"type":"document","source":{"type":"url","url":"https://e.com/d.pdf"}}]}]}`
		_, err := ConvertRequest([]byte(in), messGeminiDir)
		require.NoError(t, err)
		require.Equal(t, int64(1), DropCounts()[messDropKey("document")])
	})
}

// TestMessToGeminiRequestAssistantBlocks assistant 轮：text 保留、thinking /
// redacted_thinking 不回放、image/document/未知块丢弃，五种计数互不串。
func TestMessToGeminiRequestAssistantBlocks(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","max_tokens":64,"messages":[{"role":"assistant","content":[
		{"type":"thinking","thinking":"t","signature":"s"},
		{"type":"redacted_thinking","data":"d"},
		{"type":"text","text":"kept"},
		{"type":"image"},
		{"type":"document"},
		{"type":"no_such_block"}]}]}`
	out, err := ConvertRequest([]byte(in), messGeminiDir)
	require.NoError(t, err)
	require.Equal(t, `{"contents":[{"parts":[{"text":"kept"}],"role":"model"}],"generationConfig":{"maxOutputTokens":64},"model":"m","stream":false}`,
		string(out), "只有 text 有载体（thinking/signature 不回放）")
	drops := DropCounts()
	require.Equal(t, int64(1), drops[messDropKey("thinking_replay")])
	require.Equal(t, int64(1), drops[messDropKey("redacted_thinking")])
	require.Equal(t, int64(1), drops[messDropKey("asst_image")])
	require.Equal(t, int64(1), drops[messDropKey("document")])
	require.Equal(t, int64(1), drops[messDropKey("block_unknown")])
}

// TestMessToGeminiRequestParams 采样参数与无载体顶参：`stop_sequences` 钳 5 条 +
// `stop_truncated`、`top_k` 不写、`output_config.format` 只认 json_schema、
// 服务端字段逐个计固定键。
func TestMessToGeminiRequestParams(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","max_tokens":64,"top_k":7,"stop_sequences":["1","2","3","4","5","6"],
		"service_tier":"auto","metadata":{"a":1},"mcp_servers":[{"x":1}],"container":"c",
		"betas":["b"],"stream_options":{"include_usage":true},
		"messages":[{"role":"user","content":"x"}]}`
	out, err := ConvertRequest([]byte(in), messGeminiDir)
	require.NoError(t, err)
	require.Equal(t, `["1","2","3","4","5"]`, gjson.GetBytes(out, "generationConfig.stopSequences").Raw,
		"gemini 上限 5 条（不是 chat 的 4）")
	require.False(t, gjson.GetBytes(out, "generationConfig.topK").Exists(), "top_k 无载体")
	for _, k := range []string{"top_k", "stop_truncated", "service_tier", "metadata", "mcp_servers", "container", "betas", "stream_options"} {
		require.Equal(t, int64(1), DropCounts()[messDropKey(k)], "必须计 %q", k)
	}
}

// TestMessToGeminiRequestOutputFormat 结构化输出：json_schema 走共享逆变换（type
// 大写），其它 type 无载体 ⇒ `response_format`。
func TestMessToGeminiRequestOutputFormat(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","max_tokens":64,"output_config":{"format":{"type":"json_schema",
		"schema":{"type":"object","properties":{"a":{"type":"string"}}}}},
		"messages":[{"role":"user","content":"x"}]}`
	out, err := ConvertRequest([]byte(in), messGeminiDir)
	require.NoError(t, err)
	require.Equal(t, "application/json", gjson.GetBytes(out, "generationConfig.responseMimeType").String())
	require.Equal(t, "OBJECT", gjson.GetBytes(out, "generationConfig.responseSchema.type").String())
	require.Equal(t, "STRING", gjson.GetBytes(out, "generationConfig.responseSchema.properties.a.type").String())

	t.Run("text", func(t *testing.T) {
		ResetDropCounts()
		_, err := ConvertRequest([]byte(`{"model":"m","max_tokens":64,"output_config":{"format":{"type":"text"}},
			"messages":[{"role":"user","content":"x"}]}`), messGeminiDir)
		require.NoError(t, err)
		require.Equal(t, int64(1), DropCounts()[messDropKey("response_format")])
	})
}

// TestMessToGeminiRequestTools 工具面：custom 工具 → functionDeclarations（缺
// input_schema ⇒ 大写 OBJECT），非 custom（服务端工具）⇒ `server_tool_use`；
// tool_choice 四型 + `disable_parallel_tool_use` ⇒ `parallel_tool_calls`。
func TestMessToGeminiRequestTools(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","max_tokens":64,"tools":[
		{"type":"custom","name":"c","input_schema":{"type":"object","properties":{"a":{"type":"integer"}}}},
		{"type":"custom","name":"zero"},
		{"type":"web_search"}],
		"tool_choice":{"type":"tool","name":"c","disable_parallel_tool_use":true},
		"messages":[{"role":"user","content":"x"}]}`
	out, err := ConvertRequest([]byte(in), messGeminiDir)
	require.NoError(t, err)
	decls := gjson.GetBytes(out, "tools.0.functionDeclarations").Array()
	require.Len(t, decls, 2, "服务端工具无 declarative 载体")
	require.Equal(t, "INTEGER", decls[0].Get("parameters.properties.a.type").String())
	require.Equal(t, `{"type":"OBJECT"}`, decls[1].Get("parameters").Raw, "零参工具给大写空对象 schema")
	require.Equal(t, "ANY", gjson.GetBytes(out, "toolConfig.functionCallingConfig.mode").String())
	require.Equal(t, []string{"c"}, stringSlice(out, "toolConfig.functionCallingConfig.allowedFunctionNames"))
	drops := DropCounts()
	require.Equal(t, int64(1), drops[messDropKey("server_tool_use")])
	require.Equal(t, int64(1), drops[messDropKey("parallel_tool_calls")])

	for _, tc := range []struct{ in, mode string }{
		{`{"type":"auto"}`, "AUTO"},
		{`{"type":"any"}`, "ANY"},
		{`{"type":"none"}`, "NONE"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			ResetDropCounts()
			body := `{"model":"m","max_tokens":64,"tool_choice":` + tc.in + `,"messages":[{"role":"user","content":"x"}]}`
			out, err := ConvertRequest([]byte(body), messGeminiDir)
			require.NoError(t, err)
			require.Equal(t, tc.mode, gjson.GetBytes(out, "toolConfig.functionCallingConfig.mode").String())
			require.Empty(t, DropCounts())
		})
	}
	t.Run("unsupported", func(t *testing.T) {
		ResetDropCounts()
		_, err := ConvertRequest([]byte(`{"model":"m","max_tokens":64,"tool_choice":{"type":"weird"},
			"messages":[{"role":"user","content":"x"}]}`), messGeminiDir)
		require.NoError(t, err)
		require.Equal(t, int64(1), DropCounts()[messDropKey("tool_choice_unsupported")])
	})
}

// TestMessToGeminiRequestThinking A5 的 mess 侧三分支 + 两义：
//   - `thinkingOn` 门（`thinking.type != "enabled"` ⇒ effort 被忽略、不计数）；
//   - effort 路径（`output_config.effort` 优先于 `budget_tokens`）；
//   - 直传路径（无 effort ⇒ 原始 budget，**不经 effortOf 量化**）；
//   - 无 `max_tokens` 时直传放行、effort 不开启（§11-13 的两义拆分）。
func TestMessToGeminiRequestThinking(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		want     string // thinkingConfig 片段；"" = 不写
		wantDrop string
	}{
		{"gate_off_effort", `{"model":"m","max_tokens":16384,"output_config":{"effort":"high"}}`, "", ""},
		{"gate_off_budget", `{"model":"m","max_tokens":16384,"thinking":{"type":"disabled","budget_tokens":2048}}`, "", ""},
		{"effort_high", `{"model":"m","max_tokens":16384,"thinking":{"type":"enabled"},"output_config":{"effort":"high"}}`,
			`"thinkingConfig":{"includeThoughts":true,"thinkingBudget":15360}`, "thinking_budget_clamped"},
		{"effort_low", `{"model":"m","max_tokens":16384,"thinking":{"type":"enabled"},"output_config":{"effort":"low"}}`,
			`"thinkingConfig":{"includeThoughts":true,"thinkingBudget":2048}`, ""},
		{"unknown_effort", `{"model":"m","max_tokens":16384,"thinking":{"type":"enabled"},"output_config":{"effort":"ultra"}}`,
			"", "reasoning_effort"},
		// effort 优先：给了 effort 就**不**用 budget_tokens 的原始值（500 会被
		// effort=high 的表值覆盖）。
		{"effort_wins", `{"model":"m","max_tokens":16384,"thinking":{"type":"enabled","budget_tokens":500},"output_config":{"effort":"high"}}`,
			`"thinkingConfig":{"includeThoughts":true,"thinkingBudget":15360}`, "thinking_budget_clamped"},
		// 直传：3000 原样进 thinkingBudget。若误用 `effortOf→effortForBudget` 的量化
		// 口径，3000 会先被归成 medium 再取 8192（§11-11 的**有意分叉**）。
		{"direct_raw_budget", `{"model":"m","max_tokens":16384,"thinking":{"type":"enabled","budget_tokens":3000}}`,
			`"thinkingConfig":{"includeThoughts":true,"thinkingBudget":3000}`, ""},
		// 直传也要走 §4.5 的钳制：低于 1024 底线 ⇒ 不开启（不是"缩小一点"）。
		{"direct_below_floor", `{"model":"m","max_tokens":16384,"thinking":{"type":"enabled","budget_tokens":500}}`,
			"", "thinking_budget_too_small"},
		// 无 max_tokens：直传放行（两义之一）。
		{"direct_no_max_tokens", `{"model":"m","thinking":{"type":"enabled","budget_tokens":2048}}`,
			`"thinkingConfig":{"includeThoughts":true,"thinkingBudget":2048}`, ""},
		// 无 max_tokens + effort：effort 路径不开启（另一义）。
		{"effort_no_max_tokens", `{"model":"m","thinking":{"type":"enabled"},"output_config":{"effort":"high"}}`,
			"", "thinking_budget_too_small"},
		// 钳到 <1024 ⇒ 不开启。
		{"direct_too_small", `{"model":"m","max_tokens":1500,"thinking":{"type":"enabled","budget_tokens":2048}}`,
			"", "thinking_budget_too_small"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetDropCounts()
			body := tc.in[:len(tc.in)-1] + `,"messages":[{"role":"user","content":"x"}]}`
			out, err := ConvertRequest([]byte(body), messGeminiDir)
			require.NoError(t, err)
			got := string(out)
			if tc.want == "" {
				require.NotContains(t, got, "thinkingConfig", "%s：不该开启思考", tc.name)
			} else {
				require.Contains(t, got, tc.want)
			}
			n := DropCounts()[messDropKey(tc.wantDrop)]
			if tc.wantDrop == "" {
				require.Zero(t, n, "%s：不该计 %q", tc.name, tc.wantDrop)
			} else {
				require.Equal(t, int64(1), n, "%s：必须计 %q", tc.name, tc.wantDrop)
			}
		})
	}
}

// TestMessToGeminiRequestMessagesEmpty `messages` 缺失/空 ⇒ 空 contents + 计
// `messages_empty`（不是错误：客户端可能只发 system）。
func TestMessToGeminiRequestMessagesEmpty(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","max_tokens":64}`,
		`{"model":"m","max_tokens":64,"messages":[]}`,
	} {
		ResetDropCounts()
		out, err := ConvertRequest([]byte(body), messGeminiDir)
		require.NoError(t, err)
		require.Equal(t, `{"contents":[],"generationConfig":{"maxOutputTokens":64},"model":"m","stream":false}`, string(out))
		require.Equal(t, int64(1), DropCounts()[messDropKey("messages_empty")])
	}
}

// TestMessToGeminiRequestJSONValid 产物合法 JSON + 顶层键字母序（共享发射器契约）。
func TestMessToGeminiRequestJSONValid(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","max_tokens":64,"system":"s","tools":[{"type":"custom","name":"c"}],
		"messages":[{"role":"user","content":[{"type":"text","text":"x"}]}]}`
	out, err := ConvertRequest([]byte(in), messGeminiDir)
	require.NoError(t, err)
	require.True(t, gjson.ValidBytes(out), "产物必须是合法 JSON：%s", out)
	require.Regexp(t, `^\{"contents":.*"generationConfig":.*"model":.*"stream":.*"systemInstruction":.*"tools":.*\}$`,
		string(out), "顶层键字典序")
}

// TestMessToGeminiRequestNoSecondTable A15：mess 叶子同样只许复用共享入口。
func TestMessToGeminiRequestNoSecondTable(t *testing.T) {
	raw, err := os.ReadFile("mess_gemini_req.go")
	require.NoError(t, err)
	src := string(raw)
	// `= maxChatStop`（=4，chat 的 `StopConfiguration.maxItems`）不得被复用来截
	// gemini 的 5 条上限（§11-10）：注释里提到名字是允许的，**引用**才是错。
	for _, banned := range []string{
		"maxTokens-1024", "func chatSchemaToGemini", "func geminiInlineImage",
		"func budgetForEffort", "geminiInlineMimes", "= maxChatStop",
	} {
		require.NotContains(t, src, banned, "禁止第二份实现：%s", banned)
	}
	for _, want := range []string{"chatSchemaToGemini(", "geminiInlineImage(", "setThinkingRawBudget(", "addToolDecl("} {
		require.Contains(t, src, want, "必须复用共享入口 %s", want)
	}
	require.Contains(t, src, "const maxGeminiStop = 5", "gemini 的自有上限常量（不是 chat 的 4）")
}

// BenchmarkMessToGeminiRequest A17：同 `BenchmarkRespToGeminiRequest`，复用
// `benchMessReqBody`（与 chat 夹具同形态）。
func BenchmarkMessToGeminiRequest(b *testing.B) {
	benchReq(b, []byte(benchMessReqBody), domain.ProtocolConvertMessToGemini)
}
