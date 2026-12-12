// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// resp 客户端 → gemini 上游的**请求面**（spec resp-mess-to-gemini §4.3 / A3）。
//
// 断言纪律：逐条用**完整 JSON 字面量**比对（不只在产物里找子串）——请求侧是
// 字节级契约，"字段在不在"远不如"整个报文长什么样"有鉴别力；键序由
// gemini_req.go 的单一发射器保证字母序，字面量顺带把这条也钉住。
const respGeminiDir = domain.ProtocolConvertRespToGemini

// respDropKey 丢弃计数键（"<方向>|<面>|<字段>"，与 DropCounts 的拼法同形）。
func respDropKey(field string) string { return string(respGeminiDir) + "|req|" + field }

// TestRespToGeminiRequestText 最小体：input 字符串 + instructions + max_output_tokens
// + temperature/top_p + 文本 format。
func TestRespToGeminiRequestText(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","instructions":"sys","max_output_tokens":256,"temperature":0.5,"top_p":0.9,
		"input":"hi","text":{"format":{"type":"text"}}}`
	out, err := ConvertRequest([]byte(in), respGeminiDir)
	require.NoError(t, err)
	require.Equal(t,
		`{"contents":[{"parts":[{"text":"hi"}],"role":"user"}],"generationConfig":{"maxOutputTokens":256,"temperature":0.5,"topP":0.9},"model":"m","stream":false,"systemInstruction":{"parts":[{"text":"sys"}]}}`,
		string(out), "请求侧字节级 golden：instructions→systemInstruction、max_output_tokens→maxOutputTokens、文本 format 无载体")
	require.Empty(t, DropCounts(), "文本 format 是 resp 的缺省形态，不该产生任何丢弃计数")
}

// TestRespToGeminiRequestEmptyInput A18 正例：空 `input`（空串/空数组/缺省）不得
// panic，产出空 `contents`（gemini 对空 contents 宽容，probe/计费仍从 `model` 取
// 模型；本地不发明 400——与 `resp→chat` 的"空历史照转"同口径）。
func TestRespToGeminiRequestEmptyInput(t *testing.T) {
	for _, tc := range []struct{ name, in string }{
		{"empty string", `{"model":"m","input":""}`},
		{"empty array", `{"model":"m","input":[]}`},
		{"null", `{"model":"m","input":null}`},
		{"absent", `{"model":"m"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ResetDropCounts()
			out, err := ConvertRequest([]byte(tc.in), respGeminiDir)
			require.NoError(t, err, tc.name+"：空输入不是错误")
			require.Equal(t,
				`{"contents":[],"model":"m","stream":false}`,
				string(out), tc.name+"：空 contents 的字节级产物")
			require.Empty(t, DropCounts(), tc.name+"：空输入不产丢弃计数")
		})
	}
}

// TestRespToGeminiRequestInputItems §4.3 的 input[] 逐 item 形态：reasoning 不回放
// （计 reasoning_replay）、message 逐 part、function_call → functionCall、
// function_call_output → functionResponse（**必须与前面的调用同轮**）。
func TestRespToGeminiRequestInputItems(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","input":[
		{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"think"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"q1"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"calling"}]},
		{"type":"function_call","call_id":"c1","name":"f","arguments":"{\"a\":1}"},
		{"type":"function_call_output","call_id":"c1","output":"ok"},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"q2"}]}
	]}`
	out, err := ConvertRequest([]byte(in), respGeminiDir)
	require.NoError(t, err)
	require.Equal(t,
		`{"contents":[`+
			// reasoning 项无 gemini 载体（思考不回放）⇒ 整项丢弃；随后的 user 轮照常。
			`{"parts":[{"text":"q1"}],"role":"user"},`+
			// assistant 文本轮与 functionCall 各按其 item 成一轮（spec §4.3 按 item
			// 映射，不要求跨 item 合并；gemini 接受同角色连续轮）。
			`{"parts":[{"text":"calling"}],"role":"model"},`+
			`{"parts":[{"functionCall":{"args":{"a":1},"name":"f"}}],"role":"model"},`+
			// functionResponse 落回 **user** 轮（gemini 的约定：函数结果由 user 侧回送）。
			`{"parts":[{"functionResponse":{"name":"f","response":{"result":"ok"}}}],"role":"user"},`+
			`{"parts":[{"text":"q2"}],"role":"user"}`+
			`],"model":"m","stream":false}`,
		string(out), "input[] 逐 item 形态（reasoning 不回放、functionResponse 回 user 轮）")
	require.Equal(t, int64(1), DropCounts()[respDropKey("reasoning_replay")],
		"reasoning 项无载体：必须计 reasoning_replay 一次")
}

// TestRespToGeminiRequestFunctionArgsNonJSON arguments 不是 JSON ⇒ 空对象 +
// `tool_arguments_nonjson`（不能整请求失败：上游只要求 args 是对象）。
func TestRespToGeminiRequestFunctionArgsNonJSON(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","input":[
		{"type":"function_call","call_id":"c1","name":"f","arguments":"not-json"}
	]}`
	out, err := ConvertRequest([]byte(in), respGeminiDir)
	require.NoError(t, err)
	require.Equal(t,
		`{"contents":[{"parts":[{"functionCall":{"args":{},"name":"f"}}],"role":"model"}],"model":"m","stream":false}`,
		string(out))
	require.Equal(t, int64(1), DropCounts()[respDropKey("tool_arguments_nonjson")])
}

// TestRespToGeminiRequestTools 工具声明：零参函数必须发**大写** `OBJECT`
// （gemini 的 Type 枚举是 SCREAMING_SNAKE；发小写会被上游 400），parameters 原样
// 透传，strict/additionalProperties 无载体。
func TestRespToGeminiRequestTools(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","input":"x","tools":[
		{"type":"function","name":"zero"},
		{"type":"function","name":"one","description":"d","strict":true,
		 "parameters":{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]}}
	]}`
	out, err := ConvertRequest([]byte(in), respGeminiDir)
	require.NoError(t, err)
	decls := gjson.GetBytes(out, "tools.0.functionDeclarations").Array()
	require.Len(t, decls, 2)
	require.Equal(t, "zero", decls[0].Get("name").String())
	require.Equal(t, "one", decls[1].Get("name").String())
	require.Equal(t, "d", decls[1].Get("description").String())
	// schema 逆变换（`chatSchemaToGemini` 唯一实现）把 `type` 归一成 gemini 的
	// **大写**枚举，并丢掉无载体的 `additionalProperties`/`strict`。
	require.Equal(t, "OBJECT", decls[1].Get("parameters.type").String())
	require.Equal(t, "STRING", decls[1].Get("parameters.properties.a.type").String())
	require.Equal(t, []string{"a"}, stringSlice(out, "tools.0.functionDeclarations.1.parameters.required"))
	require.False(t, decls[1].Get("parameters.additionalProperties").Exists())
	// 零参：没有 properties 也没有 required ⇒ gemini 要求一个**大写** OBJECT 占位。
	require.Equal(t, `{"type":"OBJECT"}`, decls[0].Get("parameters").Raw,
		"零参函数必须是 {\"type\":\"OBJECT\"}（大写枚举）")
}

// TestRespToGeminiRequestToolChoice tool_choice 四形态 + parallel_tool_calls 计数。
func TestRespToGeminiRequestToolChoice(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"auto", `"auto"`, `"functionCallingConfig":{"mode":"AUTO"}`},
		{"none", `"none"`, `"functionCallingConfig":{"mode":"NONE"}`},
		{"required", `"required"`, `"functionCallingConfig":{"mode":"ANY"}`},
		{"named", `{"type":"function","name":"f"}`, `"functionCallingConfig":{"allowedFunctionNames":["f"],"mode":"ANY"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetDropCounts()
			in := `{"model":"m","input":"x","tools":[{"type":"function","name":"f"}],"tool_choice":` + tc.in + `}`
			out, err := ConvertRequest([]byte(in), respGeminiDir)
			require.NoError(t, err)
			require.Contains(t, string(out), tc.want, "tool_choice → functionCallingConfig")
		})
	}
	t.Run("parallel_tool_calls", func(t *testing.T) {
		ResetDropCounts()
		out, err := ConvertRequest([]byte(`{"model":"m","input":"x","parallel_tool_calls":false}`), respGeminiDir)
		require.NoError(t, err)
		require.NotContains(t, string(out), "parallel", "gemini 无并行开关载体")
		require.Equal(t, int64(1), DropCounts()[respDropKey("parallel_tool_calls")])
	})
}

// TestRespToGeminiRequestTextFormat 结构化输出只认 json_schema；json_object 与
// 他人无载体。
func TestRespToGeminiRequestTextFormat(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","input":"x","text":{"format":{"type":"json_schema","name":"s",
		"schema":{"type":"object","properties":{"a":{"type":"string"}}},"strict":true}}}`
	out, err := ConvertRequest([]byte(in), respGeminiDir)
	require.NoError(t, err)
	require.Contains(t, string(out), `"responseMimeType":"application/json"`)
	// schema 逆变换（`chatSchemaToGemini` 唯一实现）：白名单键保留、`type` 归一成
	// gemini 的**大写**枚举。
	require.Contains(t, string(out), `"responseSchema":{"properties":{"a":{"type":"STRING"}},"type":"OBJECT"}`)

	t.Run("json_object", func(t *testing.T) {
		ResetDropCounts()
		out, err := ConvertRequest([]byte(`{"model":"m","input":"x","text":{"format":{"type":"json_object"}}}`), respGeminiDir)
		require.NoError(t, err)
		require.Contains(t, string(out), `"responseMimeType":"application/json"`,
			"json_object 只有 mime，无 schema")
		require.NotContains(t, string(out), "responseSchema")
		require.Empty(t, DropCounts(), "json_object 是合法形态，不计数")
	})

	t.Run("unknown", func(t *testing.T) {
		ResetDropCounts()
		_, err := ConvertRequest([]byte(`{"model":"m","input":"x","text":{"format":{"type":"no_such"}}}`), respGeminiDir)
		require.NoError(t, err)
		require.Equal(t, int64(1), DropCounts()[respDropKey("text_format_invalid")])
	})
}

// TestRespToGeminiRequestRejectsStateful §4.3 的 400 面：有状态字段无载体 ⇒
// **整请求** ErrStatefulFields（不许静默丢；客户端可据此改用无状态调用）。
//
// 计数口径按 spec（errata E3）：只有 `prompt` 要在拒绝前计一次 `prompt_rejected`
// ——`previous_response_id` 等纯指针没有"内容被丢"这回事，不计数；`prompt` 的判据
// 是**存在且非 null**（对象/字符串/数组一视同仁）。
func TestRespToGeminiRequestRejectsStateful(t *testing.T) {
	for _, key := range []string{"previous_response_id", "conversation", "context_management"} {
		t.Run(key, func(t *testing.T) {
			ResetDropCounts()
			body := `{"model":"m","input":"x","` + key + `":` + map[string]string{
				"previous_response_id": `"r1"`, "conversation": `"c1"`,
				"context_management": `[{"type":"compaction"}]`,
			}[key] + `}`
			out, err := ConvertRequest([]byte(body), respGeminiDir)
			require.ErrorIs(t, err, ErrStatefulFields, "%s 必须整请求拒绝", key)
			require.Nil(t, out)
			require.Zero(t, DropCounts()[respDropKey("prompt_rejected")],
				"%s：纯指针不产内容丢弃，不计数", key)
		})
	}
	t.Run("prompt", func(t *testing.T) {
		// errata E3（A 侧评审 A-F5）：判据是「`prompt` 存在且非 null」——对象/字符串/
		// 数组一律 400 且各计一次 `prompt_rejected`（非对象形态**不再**静默放行，
		// 否则字符串/数组形态的模板请求会以「模型突然变笨」告终）。
		cases := []struct{ name, val string }{
			{"object", `{"id":"pmpl_1","variables":{"a":"b"}}`},
			{"string", `"pmpl_1"`},
			{"array", `[{"type":"message","role":"user","content":"x"}]`},
			{"empty_string", `""`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ResetDropCounts()
				body := `{"model":"m","prompt":` + tc.val + `}`
				out, err := ConvertRequest([]byte(body), respGeminiDir)
				require.ErrorIs(t, err, ErrStatefulFields, "prompt（%s 形态）必须整请求拒绝", tc.name)
				require.Nil(t, out)
				require.Equal(t, int64(1), DropCounts()[respDropKey("prompt_rejected")],
					"prompt（%s 形态）拒绝前必须留痕（模板请求对上游不可见）", tc.name)
			})
		}
		// `null` = 显式清空 ⇒ 等价于没传：放行且不计数。
		t.Run("null_allowed", func(t *testing.T) {
			ResetDropCounts()
			out, err := ConvertRequest([]byte(`{"model":"m","input":"x","prompt":null}`), respGeminiDir)
			require.NoError(t, err)
			require.NotEmpty(t, out)
			require.Zero(t, DropCounts()[respDropKey("prompt_rejected")], "null 不是模板请求")
		})
	})
}

// TestRespToGeminiRequestDrops §4.3 的「无载体」逐项：每项都必须计数，且计数键
// 是**固定字面量**（不是客户端字节）。
func TestRespToGeminiRequestDrops(t *testing.T) {
	cases := []struct {
		name string
		in   string
		key  string
	}{
		{"include", `{"model":"m","input":"x","include":["reasoning.encrypted_content"]}`, "include"},
		{"truncation", `{"model":"m","input":"x","truncation":"auto"}`, "truncation"},
		{"prompt_cache_key", `{"model":"m","input":"x","prompt_cache_key":"k"}`, "prompt_cache_key"},
		{"max_tool_calls", `{"model":"m","input":"x","max_tool_calls":3}`, "max_tool_calls"},
		{"background", `{"model":"m","input":"x","background":true}`, "background"},
		{"store", `{"model":"m","input":"x","store":true}`, "store"},
		{"metadata", `{"model":"m","input":"x","metadata":{"a":"b"}}`, "metadata"},
		{"service_tier", `{"model":"m","input":"x","service_tier":"auto"}`, "service_tier"},
		{"user", `{"model":"m","input":"x","user":"u1"}`, "user"},
		{"stream_options", `{"model":"m","input":"x","stream_options":{"include_usage":true}}`, "stream_options"},
		// 非 function 工具（web_search / custom …）在 resp 面统一归 `tool_custom` 族键
		// （§4.3；resp 没有 mess 的 server_tool_use 分型）。
		{"tool_web_search", `{"model":"m","input":"x","tools":[{"type":"web_search"}]}`, "tool_custom"},
		{"tool_custom", `{"model":"m","input":"x","tools":[{"type":"custom","name":"c"}]}`, "tool_custom"},
		{"item_unknown", `{"model":"m","input":[{"type":"no_such_item"}]}`, "item_unknown"},
		{"input_file", `{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_id":"f"}]}]}`, "input_file"},
		{"part_unknown", `{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"no_such_part","text":"t"}]}]}`, "part_type"},
		{"role_unknown", `{"model":"m","input":[{"type":"message","role":"weird","content":"x"}]}`, "role"},
		{"encrypted_content", `{"model":"m","input":[{"type":"reasoning","encrypted_content":"enc"}]}`, "encrypted_content"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetDropCounts()
			_, err := ConvertRequest([]byte(tc.in), respGeminiDir)
			require.NoError(t, err, "%s：丢弃不是错误（不许整请求失败）", tc.name)
			n := DropCounts()[respDropKey(tc.key)]
			require.GreaterOrEqual(t, n, int64(1), "%s：必须计 %q", tc.name, tc.key)
		})
	}
}

// TestRespToGeminiRequestImageInline 图片：data URL → inlineData（base64，剥掉
// mime 前缀），http(s) URL 无载体（计 image_file/URL 不可取）。
func TestRespToGeminiRequestImageInline(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","input":[{"type":"message","role":"user","content":[
		{"type":"input_text","text":"look"},
		{"type":"input_image","image_url":"data:image/jpeg;base64,QUJD"}
	]}]}`
	out, err := ConvertRequest([]byte(in), respGeminiDir)
	require.NoError(t, err)
	require.Equal(t,
		`{"contents":[{"parts":[{"text":"look"},{"inlineData":{"data":"QUJD","mimeType":"image/jpeg"}}],"role":"user"}],"model":"m","stream":false}`,
		string(out), "data URL → inlineData（mime 单列，data 去前缀）")

	t.Run("remote_url", func(t *testing.T) {
		ResetDropCounts()
		in := `{"model":"m","input":[{"type":"message","role":"user","content":[
			{"type":"input_image","image_url":"https://e.com/i.png"}]}]}`
		out, err := ConvertRequest([]byte(in), respGeminiDir)
		require.NoError(t, err)
		// 该 part 是本轮唯一的 part ⇒ 整轮不产（不开空轮，gemini 的 `parts: []`
		// 是无意义轮次，比缺一轮更容易被上游挑剔）。
		require.Equal(t, `{"contents":[],"model":"m","stream":false}`, string(out),
			"远端 URL 无载体：整 part 丢弃（不许发明 fileData）")
		require.Equal(t, int64(1), DropCounts()[respDropKey("image_url_remote")])
	})
}

// TestRespToGeminiRequestBudget A5：resp 的预算分支（effort 路径 / 表值钳制 /
// 钳到 <1024 不开启 / max_output_tokens 缺失）。
//
// resp 的思考字段只有 `reasoning.effort`（`budget_tokens` 是 Anthropic 的字段，
// 本方向不读）⇒ 直传 budget 路径属于 mess 面（见 mess 的预算用例）。
func TestRespToGeminiRequestBudget(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		want     string // "" = 不写 thinkingConfig
		wantDrop string
	}{
		// high 表值 24576 被 max-1024=15360 钳下 ⇒ 计数 thinking_budget_clamped。
		{"effort_high_clamped", `{"model":"m","input":"x","max_output_tokens":16384,"reasoning":{"effort":"high"}}`,
			`"thinkingConfig":{"includeThoughts":true,"thinkingBudget":15360}`, "thinking_budget_clamped"},
		{"effort_low_fits", `{"model":"m","input":"x","max_output_tokens":16384,"reasoning":{"effort":"low"}}`,
			`"thinkingConfig":{"includeThoughts":true,"thinkingBudget":2048}`, ""},
		{"effort_medium_fits", `{"model":"m","input":"x","max_output_tokens":16384,"reasoning":{"effort":"medium"}}`,
			`"thinkingConfig":{"includeThoughts":true,"thinkingBudget":8192}`, ""},
		// max-1024 < 1024 ⇒ 不开启（钳位后低于底线，不只是"变小"）。
		{"clamped_below_floor", `{"model":"m","input":"x","max_output_tokens":1500,"reasoning":{"effort":"high"}}`,
			``, "thinking_budget_too_small"},
		// 缺 max_output_tokens：effort 路径无法定尺寸 ⇒ 不开启（§11-13 的两义之一；
		// 直传路径在同样输入下放行，见 mess 的用例）。
		{"no_max_tokens", `{"model":"m","input":"x","reasoning":{"effort":"high"}}`,
			``, "thinking_budget_too_small"},
		{"unknown_effort", `{"model":"m","input":"x","max_output_tokens":16384,"reasoning":{"effort":"ultra"}}`,
			``, "reasoning_effort"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetDropCounts()
			out, err := ConvertRequest([]byte(tc.in), respGeminiDir)
			require.NoError(t, err)
			got := string(out)
			if tc.want == "" {
				require.NotContains(t, got, "thinkingConfig", "%s：不该开启思考", tc.name)
			} else {
				require.Contains(t, got, tc.want)
			}
			n := DropCounts()[respDropKey(tc.wantDrop)]
			if tc.wantDrop == "" {
				require.Zero(t, n, "%s：不该计 %q", tc.name, tc.wantDrop)
			} else {
				require.Equal(t, int64(1), n, "%s：必须计 %q", tc.name, tc.wantDrop)
			}
		})
	}
	// 两义计数键不混用：同一输入不得同时出现"钳制"与"太小"。
	t.Run("keys_exclusive", func(t *testing.T) {
		ResetDropCounts()
		_, err := ConvertRequest([]byte(`{"model":"m","input":"x","max_output_tokens":1500,"reasoning":{"effort":"high"}}`), respGeminiDir)
		require.NoError(t, err)
		drops := DropCounts()
		require.Equal(t, int64(1), drops[respDropKey("thinking_budget_too_small")])
		require.Zero(t, drops[respDropKey("thinking_budget_clamped")])
	})
}

// TestGeminiClampBudgetParity A5：`geminiClampBudget` 与 `thinkingBudgetFor`
// 在**同一条 effort 上必须全等**（两份表等于两个真相源；钳位公式只许一处口径）。
//
// 定义域**从 `thinkingBudgetByEffort` 本身枚举**（A 侧评审 A-F1）：硬编码档位清单
// 在表新增键（如 `xhigh`/`max`）时会静默失守——parity 断言看起来还在跑，新档位却
// 从未被比较过。`bogus` 是「表外值」的对照组，保留。
func TestGeminiClampBudgetParity(t *testing.T) {
	// parity 的定义域是 **maxTokens > 0**（effort 路径的可用区间）：`maxTokens <= 0`
	// 时两条路径**有意**分叉（§11-13 裁决，见下），不在 parity 范围内。
	efforts := make([]string, 0, len(thinkingBudgetByEffort)+1)
	for effort := range thinkingBudgetByEffort {
		efforts = append(efforts, effort)
	}
	require.Len(t, efforts, 5, "表有 5 个档位（low/medium/high/xhigh/max）——少一个说明表被改过，parity 覆盖面随之变化")
	efforts = append(efforts, "bogus") // 表外值：两条路径都必须「不开启」
	for _, effort := range efforts {
		for _, maxTokens := range []int64{1, 1023, 1024, 1025, 2048, 4096, 8192, 16384, 65536} {
			want, wantOK := thinkingBudgetFor(effort, maxTokens)
			got, gotOK := geminiClampBudget(budgetForEffort(effort), maxTokens)
			require.Equal(t, wantOK, gotOK, "effort=%s maxTokens=%d：开启判据必须一致", effort, maxTokens)
			require.Equal(t, want, got, "effort=%s maxTokens=%d：budget 值必须一致", effort, maxTokens)
		}
	}
	// 两义分叉（§11-13）：`maxTokens <= 0` 时 **direct** 路径原样放行（客户端显式
	// 给了预算，没有上限基数就不钳），而 **effort** 路径仍要求 >0（表值需要上限才
	// 能定尺寸）⇒ 两条路径在这里必须**不同**，写在这里防后人「对齐」掉。
	for _, maxTokens := range []int64{0, -1} {
		got, ok := geminiClampBudget(512, maxTokens)
		require.True(t, ok, "maxTokens=%d：direct 路径放行", maxTokens)
		require.Equal(t, int64(512), got, "maxTokens=%d：raw 原样放行", maxTokens)

		_, effortOK := thinkingBudgetFor("low", maxTokens)
		require.False(t, effortOK, "maxTokens=%d：effort 路径不开启（无上限基数）", maxTokens)
	}
	// raw <= 0：两条路径都不开（direct 路径的 raw 由客户端给，0/负数是「没预算」）。
	_, ok := geminiClampBudget(0, 16384)
	require.False(t, ok)

	t.Run("zero_alloc", func(t *testing.T) {
		allocs := testing.AllocsPerRun(100, func() {
			_, _ = geminiClampBudget(4096, 16384)
		})
		require.Zero(t, allocs, "geminiClampBudget 必须 0 alloc（A17）")
	})
}

// TestRespToGeminiRequestJSONValid 产物必须是合法 JSON 且键序字母序（共享发射器
// 的契约）。
func TestRespToGeminiRequestJSONValid(t *testing.T) {
	ResetDropCounts()
	in := `{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"x"}]}],
		"tools":[{"type":"function","name":"f","parameters":{"type":"object","properties":{}}}],
		"tool_choice":{"type":"auto"},"max_output_tokens":64,"metadata":{"a":"b"},"user":"u"}`
	out, err := ConvertRequest([]byte(in), respGeminiDir)
	require.NoError(t, err)
	require.True(t, json.Valid(out), "产物必须是合法 JSON：%s", out)
	require.True(t, strings.HasPrefix(string(out), `{"contents":`), "顶层键字母序（contents 最前）：%s", out)
	require.NotContains(t, string(out), "metadata", "无载体字段不得出现在产物里")
	require.Equal(t, "m", gjson.GetBytes(out, "model").String())
}

// TestRespToGeminiRequestNoSecondTable A15：预算 / schema 逆变换 / 图片内联都只许
// **一份**实现——本切片只许"读字段 + 调用共享入口"，不许自带第二份钳位公式、第二
// 份 schema 逆变换、第二份图白名单（grep 计数由报告承担，这里钉文件内容）。
func TestRespToGeminiRequestNoSecondTable(t *testing.T) {
	raw, err := os.ReadFile("resp_gemini_req.go")
	require.NoError(t, err)
	src := string(raw)
	for _, banned := range []string{
		"maxTokens-1024",          // 钳位公式只许在 geminiClampBudget 一处
		"func chatSchemaToGemini", // schema 逆变换只许在 gemini_req.go
		"func geminiInlineImage",  // 图内联只许在 gemini_req.go
		"func budgetForEffort",    // 预算表只许在 reasoning.go
		"geminiInlineMimes",       // mime 白名单同理
	} {
		require.NotContains(t, src, banned, "禁止第二份实现：%s", banned)
	}
	// 共享入口必须真的被调用（否则"没有第二份"只是因为它什么都没做）。
	for _, want := range []string{"chatSchemaToGemini(", "geminiInlineImage(", "setThinkingFromEffort(", "addToolDecl("} {
		require.Contains(t, src, want, "必须复用共享入口 %s", want)
	}
}

// BenchmarkRespToGeminiRequest A17：**同形态夹具**——复用 `benchRespReqBody`（与
// `BenchmarkChatToGeminiRequest` 的 `benchChatReqBody` 同构：同组 messages/工具/
// stream/采样参数）。不手写第二份体：夹具大小混杂会把 ns/op 拉偏，而 A17 的 ×1.5
// 判据正是拿这三条**同形状**输入做比。
func BenchmarkRespToGeminiRequest(b *testing.B) {
	benchReq(b, []byte(benchRespReqBody), domain.ProtocolConvertRespToGemini)
}
