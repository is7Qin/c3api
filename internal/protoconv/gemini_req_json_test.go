// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"
	"testing"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 本文件是 `geminiReqBuilder`（三源共用的请求发射器）的**整体 JSON 合法性**兜底。
//
// 为什么需要独立一层：构造器用手写 `append` 拼字节（省分配），每个片段都靠一个
// `first bool` 标志决定逗号——标志写错不会编译失败、也不会让任何字段级断言变红
// （字段还在，只是整体不是合法 JSON），只有在**整块 `json.Valid`（或上游解析）**
// 时才暴露。回归事件：`addToolDecl` 在 `description` 非空时手写 `"name"`、漏掉
// 逗号 ⇒ 只要工具带 description，出网请求体就是 `{"description":"x""name":…}`
// （非法）⇒ gemini 必然 400，而三源的字段级用例全绿。故：
//   - 每个手写片段都有一条 `json.Valid` 断言（组内子用例）；
//   - 三源（chat/resp/mess）各有一条「带非空 description + parameters」的端到端用例，
//     钉住 `tools[0].functionDeclarations[0]` 三键齐全且零参工具仍是 `{"type":"OBJECT"}`。

// TestGeminiToolDeclWithDescriptionAllSources 三源回归：工具**带非空 description**
// 时请求体必须整体合法，且 declaration 的 name/description/parameters 三键齐全。
// 缺一条源就等于留一条"必然 400"的路径（三源共用 `addToolDecl`，同日失效）。
func TestGeminiToolDeclWithDescriptionAllSources(t *testing.T) {
	const (
		wantDesc = "get weather for a city"
		wantName = "get_weather"
	)
	cases := []struct {
		name string
		dir  domain.ProtocolConvert
		in   string
	}{
		{
			// chat：`tools[].function.{name,description,parameters}`。
			name: "chat_to_gemini",
			dir:  domain.ProtocolConvertChatToGemini,
			in: `{"model":"m","messages":[{"role":"user","content":"q"}],"tools":[
				{"type":"function","function":{"name":"` + wantName + `","description":"` + wantDesc + `",
				 "parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}},
				{"type":"function","function":{"name":"zero"}}]}`,
		},
		{
			// resp：`tools[].{name,description,parameters}`（扁平）。
			name: "resp_to_gemini",
			dir:  respGeminiDir,
			in: `{"model":"m","input":"q","tools":[
				{"type":"function","name":"` + wantName + `","description":"` + wantDesc + `",
				 "parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}},
				{"type":"function","name":"zero"}]}`,
		},
		{
			// mess：`tools[].{name,type:"custom",description,input_schema}`。
			name: "mess_to_gemini",
			dir:  messGeminiDir,
			in: `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"q"}],"tools":[
				{"type":"custom","name":"` + wantName + `","description":"` + wantDesc + `",
				 "input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}},
				{"type":"custom","name":"zero"}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetDropCounts()
			out, err := ConvertRequest([]byte(tc.in), tc.dir)
			require.NoError(t, err)

			// ① 整体必须是合法 JSON（回归判据：修复前带 description 的 body 在这里红）。
			require.True(t, json.Valid(out), "%s: 出网请求体必须是合法 JSON\n%s", tc.name, out)

			// ② 三键齐全（字段级用例只断言了 name/parameters，漏掉的正是逗号）。
			decls := gjson.GetBytes(out, "tools.0.functionDeclarations").Array()
			require.Len(t, decls, 2, "%s: 两个函数各一条 declaration", tc.name)
			require.Equal(t, wantName, decls[0].Get("name").String(), tc.name)
			require.Equal(t, wantDesc, decls[0].Get("description").String(), tc.name)
			require.Equal(t, "OBJECT", decls[0].Get("parameters.type").String(), tc.name)
			require.Equal(t, "STRING", decls[0].Get("parameters.properties.city.type").String(), tc.name)

			// ③ errata E2 不破：零参工具仍是**大写**空对象 schema 占位。
			require.Equal(t, `{"type":"OBJECT"}`, decls[1].Get("parameters").Raw, "%s: 零参工具占位", tc.name)
			require.False(t, decls[1].Get("description").Exists(), "%s: 无 description 时不写该键", tc.name)
		})
	}
}

// TestGeminiToolDeclByteShapes declaration 的四种键组合（字节级）：
// 无 description 的形态**必须**与修复前逐字节相同（`{"name":…}` 直接开头），
// 有 description 的形态在两个键之间必须有一个逗号。
func TestGeminiToolDeclByteShapes(t *testing.T) {
	cases := []struct {
		name   string
		desc   string
		params string
		want   string
	}{
		{"desc+params", "d", `{"type":"OBJECT"}`, `{"description":"d","name":"f","parameters":{"type":"OBJECT"}}`},
		{"desc only", "d", "", `{"description":"d","name":"f"}`},
		{"no desc+params", "", `{"type":"OBJECT"}`, `{"name":"f","parameters":{"type":"OBJECT"}}`},
		// 修复前就是这个字节（本行是"不许回归"的锚）。
		{"no desc no params", "", "", `{"name":"f"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetDropCounts()
			b := newGeminiReq(respGeminiDir, "m", false)
			var params []byte
			if tc.params != "" {
				params = []byte(tc.params)
			}
			b.addToolDecl("f", tc.desc, params)
			out := b.finish()
			require.True(t, json.Valid(out), "%s: %s", tc.name, out)
			require.Contains(t, string(out), tc.want, "%s: declaration 字节形态", tc.name)
		})
	}
}

// TestGeminiReqBuilderJSONValid 共用发射器**每个**手写片段的整体合法性。
// 片段清单对应 `geminiReq.go` 里所有手写 `append` 的位置；新增片段时同步加一行
// （组内用例名即片段名，红了能直接定位到标志位/逗号/引号）。
func TestGeminiReqBuilderJSONValid(t *testing.T) {
	setCfgAll := func(b *geminiReqBuilder) {
		cfg := b.config()
		cfg.candidateCount = "2"
		cfg.frequencyPenalty = "0.5"
		cfg.maxOutputTokens = "1024"
		cfg.presencePenalty = "0.25"
		cfg.responseMimeType = `"application/json"`
		cfg.responseSchema = []byte(`{"properties":{"a":{"type":"STRING"}},"type":"OBJECT"}`)
		cfg.seed = "7"
		cfg.stop = []string{`"a"`, `"b"`}
		cfg.temperature = "0.9"
		cfg.thinkingBudget = 2048
		cfg.hasThinking = true
		cfg.topP = "0.95"
	}
	cases := []struct {
		name  string
		build func(b *geminiReqBuilder)
	}{
		{"partText escaping", func(b *geminiReqBuilder) { b.partText("he said \"hi\"\n中文\t\\") }},
		{"partTextRaw", func(b *geminiReqBuilder) { b.partTextRaw([]byte(`"raw \"q\""`)) }},
		{"partInline", func(b *geminiReqBuilder) { b.partInline("image/png", "QUJD") }},
		{"partFunctionCall", func(b *geminiReqBuilder) {
			b.partFunctionCall("f", `{"a":1,"s":"x\"y"}`)
			b.partFunctionCall("g", `{}`)
		}},
		{"partFunctionResponse", func(b *geminiReqBuilder) {
			b.partFunctionResponse("f", `{"result":"ok"}`)
			b.partFunctionResponse("g", `{"a":[1,2]}`)
		}},
		{"multiTurn trailing open", func(b *geminiReqBuilder) {
			b.turn(`"user"`)
			b.partText("a")
			b.turn(`"model"`) // turn() 自动收尾上一轮
			b.partText("b")
			b.endTurn()
			// 末尾一轮**故意**不 endTurn：finish() 必须自己收尾（防御分支）。
			// 注意 beginTurn 前置条件：上一轮已收尾（否则会拼出两个 "parts" 键）。
			b.beginTurn(`"user"`)
			b.partText("c")
		}},
		{"multiTurn closed", func(b *geminiReqBuilder) {
			b.turn(`"user"`)
			b.partText("a")
			b.endTurn()
			b.turn(`"model"`)
			b.partInline("image/jpeg", "QUJD")
		}},
		{"systemFold", func(b *geminiReqBuilder) { b.systemText("a\"b"); b.systemText("中文") }},
		{"systemLiteral", func(b *geminiReqBuilder) { b.systemTextLiteral([]byte(`"lit"`)) }},
		{"configAll", setCfgAll},
		{"configNone", func(b *geminiReqBuilder) {}},
		{"toolMode allowed", func(b *geminiReqBuilder) { b.setToolMode("ANY", "f", "g") }},
		{"toolMode bare", func(b *geminiReqBuilder) { b.setToolMode("AUTO") }},
		{"toolDecl desc+params", func(b *geminiReqBuilder) {
			b.addToolDecl("f", "d", []byte(`{"type":"OBJECT"}`))
		}},
		{"toolDecl no desc", func(b *geminiReqBuilder) { b.addToolDecl("f", "", nil) }},
		{"kitchenSink", func(b *geminiReqBuilder) {
			b.systemText("sys")
			b.turn(`"user"`)
			b.partText("q")
			b.turn(`"model"`)
			b.partFunctionCall("f", `{"a":1}`)
			b.turn(`"user"`)
			b.partFunctionResponse("f", `{"result":"ok"}`)
			b.partInline("image/png", "QUJD")
			setCfgAll(b)
			b.setToolMode("ANY", "f")
			b.addToolDecl("f", "d", []byte(`{"type":"OBJECT"}`))
			b.addToolDecl("zero", "", nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetDropCounts()
			b := newGeminiReq(respGeminiDir, "m", true)
			tc.build(b)
			out := b.finish()
			require.NotEmpty(t, out, tc.name)
			require.True(t, json.Valid(out), "%s: 发射器产物必须是合法 JSON\n%s", tc.name, out)
			require.Empty(t, DropCounts(), "%s: 构造器本身不计数（计数在映射层）", tc.name)
		})
	}
}
