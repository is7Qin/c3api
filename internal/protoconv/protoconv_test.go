// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestIntOr0ClampsFloatOverflow intOr0 对病态大浮点（超出 int64 范围）必须
// 钳 0，而非实现相关的垃圾值（对齐 gjsonNumInt/scanIntValueOK 的保守 0）。
func TestIntOr0ClampsFloatOverflow(t *testing.T) {
	big := math.Pow(2, 70) // > math.MaxInt64
	m := map[string]any{
		"ok":      float64(123),
		"neg":     float64(-7),
		"huge":    big,
		"hugeNeg": -big,
		"posInf":  math.Inf(1),
		"negInf":  math.Inf(-1),
		"nil":     nil,
		"str":     "12",
	}
	require.Equal(t, int64(123), intOr0(m, "ok"), "正常浮点截断")
	require.Equal(t, int64(-7), intOr0(m, "neg"), "负值")
	require.Equal(t, int64(0), intOr0(m, "huge"), "上溢 → 0（钳制）")
	require.Equal(t, int64(0), intOr0(m, "hugeNeg"), "下溢 → 0（钳制）")
	require.Equal(t, int64(0), intOr0(m, "posInf"), "+Inf → 0")
	require.Equal(t, int64(0), intOr0(m, "negInf"), "-Inf → 0")
	require.Equal(t, int64(0), intOr0(m, "nil"), "nil → 0")
	require.Equal(t, int64(0), intOr0(m, "str"), "非数字类型 → 0")
	require.Equal(t, int64(0), intOr0(m, "absent"), "缺失 → 0")
}

func obj(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

func arrOf(t *testing.T, m map[string]any, key string) []any {
	t.Helper()
	v, ok := m[key].([]any)
	require.True(t, ok, "missing array key %s", key)
	return v
}

// --- chat→resp 请求 ---

func TestConvertRequestChatToResp(t *testing.T) {
	body := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "system", "content": "you are helpful"},
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": "hello", "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "get_weather", "arguments": "{\"city\": \"x\"}"}}]},
			{"role": "tool", "tool_call_id": "call_1", "content": "{\"temp\": 20}"}
		],
		"max_completion_tokens": 200,
		"temperature": 0.5,
		"stream": true,
		"stream_options": {"include_usage": true},
		"tools": [{"type": "function", "function": {"name": "get_weather", "description": "d", "parameters": {"type": "object"}, "strict": true}}],
		"tool_choice": {"type": "function", "function": {"name": "get_weather"}},
		"stop": ["x"],
		"frequency_penalty": 0.3
	}`)
	out, err := ConvertRequest(body, domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	m := obj(t, out)
	require.Equal(t, "gpt-4o", m["model"])
	require.Equal(t, true, m["stream"], "stream 透传（模板 resp 流式 raw 路径依赖）")
	require.Equal(t, float64(200), m["max_output_tokens"], "max_completion_tokens → max_output_tokens")
	require.Equal(t, float64(0.5), m["temperature"])
	require.NotContains(t, m, "stream_options", "resp 无 stream_options，按规范丢弃")
	require.NotContains(t, m, "stop", "resp 无 stop 参数，按规范丢弃")
	require.NotContains(t, m, "frequency_penalty", "resp 无 frequency_penalty，按规范丢弃")

	input := arrOf(t, m, "input")
	require.Len(t, input, 5, "system/api/user/assistant 各一消息项 + assistant tool_calls 独立 function_call 项 + tool 消息")
	sys := input[0].(map[string]any)
	require.Equal(t, "developer", sys["role"], "system → developer")
	user := input[1].(map[string]any)
	uc := arrOf(t, user, "content")[0].(map[string]any)
	require.Equal(t, "input_text", uc["type"])
	asst := input[2].(map[string]any)
	require.Equal(t, "assistant", asst["role"])
	ac := arrOf(t, asst, "content")[0].(map[string]any)
	require.Equal(t, "output_text", ac["type"], "assistant 历史文本 → output_text（RT1）")
	require.Equal(t, []any{}, ac["annotations"], "assistant 文本附 annotations:[]")
	fc := input[3].(map[string]any)
	require.Equal(t, "function_call", fc["type"])
	require.Equal(t, "call_1", fc["call_id"])
	require.Equal(t, `{"city": "x"}`, fc["arguments"])
	fco := input[4].(map[string]any)
	require.Equal(t, "function_call_output", fco["type"])
	require.Equal(t, "call_1", fco["call_id"])

	tools := arrOf(t, m, "tools")
	require.Len(t, tools, 1)
	tl := tools[0].(map[string]any)
	require.Equal(t, "function", tl["type"])
	require.Equal(t, "get_weather", tl["name"])
	require.Equal(t, true, tl["strict"])
	tc := m["tool_choice"].(map[string]any)
	require.Equal(t, map[string]any{"type": "function", "name": "get_weather"}, tc, "嵌套 function 扁平化")
}

func TestConvertRequestChatToRespMaxTokensAndImages(t *testing.T) {
	body := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "look"}, {"type": "image_url", "image_url": {"url": "https://example.com/i.png"}}]}
		],
		"max_tokens": 100
	}`)
	out, err := ConvertRequest(body, domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	m := obj(t, out)
	require.Equal(t, float64(100), m["max_output_tokens"], "max_tokens → max_output_tokens")
	input := arrOf(t, m, "input")
	content := arrOf(t, input[0].(map[string]any), "content")
	require.Len(t, content, 2)
	require.Equal(t, "input_text", content[0].(map[string]any)["type"])
	img := content[1].(map[string]any)
	require.Equal(t, "input_image", img["type"])
	require.Equal(t, "https://example.com/i.png", img["image_url"])
}

// --- mess→resp 请求 ---

func TestConvertRequestMessToResp(t *testing.T) {
	body := []byte(`{
		"model": "claude-3-5-sonnet",
		"system": [{"type": "text", "text": "sys A"}, {"type": "text", "text": "sys B"}],
		"messages": [
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": [{"type": "text", "text": "hello"}, {"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": {"city": "x"}}]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_1", "content": "{\"temp\": 20}"}]}
		],
		"max_tokens": 500,
		"top_k": 40,
		"tools": [{"name": "get_weather", "description": "d", "input_schema": {"type": "object"}}],
		"tool_choice": {"type": "tool", "name": "get_weather"},
		"stop_sequences": ["END"]
	}`)
	out, err := ConvertRequest(body, domain.ProtocolConvertMessToResp)
	require.NoError(t, err)
	m := obj(t, out)
	require.Equal(t, "sys A\nsys B", m["instructions"], "system 块数组 → 拼接 instructions")
	require.Equal(t, "claude-3-5-sonnet", m["model"])
	require.Equal(t, float64(500), m["max_output_tokens"])
	require.NotContains(t, m, "top_k", "resp 无 top_k，按规范丢弃")
	require.NotContains(t, m, "stop_sequences", "resp 无 stop_sequences，按规范丢弃")

	input := arrOf(t, m, "input")
	require.Len(t, input, 4)
	fc := input[2].(map[string]any)
	require.Equal(t, "function_call", fc["type"])
	require.Equal(t, "toolu_1", fc["call_id"])
	require.Equal(t, `{"city":"x"}`, fc["arguments"], "input 对象 → arguments JSON 字符串")
	fco := input[3].(map[string]any)
	require.Equal(t, "function_call_output", fco["type"])
	require.Equal(t, "toolu_1", fco["call_id"])

	tools := arrOf(t, m, "tools")
	require.Len(t, tools, 1)
	tl := tools[0].(map[string]any)
	require.Equal(t, "function", tl["type"])
	require.Equal(t, map[string]any{"type": "object"}, tl["parameters"], "input_schema → parameters")
	tc := m["tool_choice"].(map[string]any)
	require.Equal(t, map[string]any{"type": "function", "name": "get_weather"}, tc, "{type:tool} → {type:function}")
}

// --- resp→mess 请求 ---

func TestConvertRequestRespToMess(t *testing.T) {
	body := []byte(`{
		"model": "gpt-4o",
		"instructions": "you are helpful",
		"input": [
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hi"}]},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "let me check"}]},
			{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "get_weather", "arguments": "{\"city\": \"x\"}"},
			{"type": "function_call_output", "call_id": "call_1", "output": "{\"temp\": 20}"}
		],
		"max_output_tokens": 300,
		"tools": [{"type": "function", "name": "get_weather", "description": "d", "parameters": {"type": "object"}}],
		"tool_choice": {"type": "function", "name": "get_weather"},
		"stream": true
	}`)
	out, err := ConvertRequest(body, domain.ProtocolConvertRespToMess)
	require.NoError(t, err)
	m := obj(t, out)
	require.Equal(t, "you are helpful", m["system"], "instructions → system")
	require.Equal(t, "gpt-4o", m["model"])
	require.Equal(t, float64(300), m["max_tokens"], "max_output_tokens → max_tokens")
	require.Equal(t, true, m["stream"])

	msgs := arrOf(t, m, "messages")
	require.Len(t, msgs, 3)
	assistant := msgs[1].(map[string]any)
	content := arrOf(t, assistant, "content")
	require.Len(t, content, 2, "function_call 追加到最近 assistant 消息")
	require.Equal(t, "text", content[0].(map[string]any)["type"])
	tu := content[1].(map[string]any)
	require.Equal(t, "tool_use", tu["type"])
	require.Equal(t, map[string]any{"city": "x"}, tu["input"], "arguments JSON 字符串 → input 对象")
	tr := msgs[2].(map[string]any)
	require.Equal(t, "user", tr["role"])
	trc := arrOf(t, tr, "content")[0].(map[string]any)
	require.Equal(t, "tool_result", trc["type"])
	require.Equal(t, "call_1", trc["tool_use_id"])

	tools := arrOf(t, m, "tools")
	require.Len(t, tools, 1)
	tl := tools[0].(map[string]any)
	require.Equal(t, map[string]any{"type": "object"}, tl["input_schema"], "parameters → input_schema")
	require.NotContains(t, tl, "type", "anthropic tool 无 type 字段")
	tc := m["tool_choice"].(map[string]any)
	require.Equal(t, map[string]any{"type": "tool", "name": "get_weather"}, tc)
}

func TestConvertRequestRespToMessSystemInputItems(t *testing.T) {
	body := []byte(`{
		"model": "gpt-4o",
		"input": [
			{"type": "message", "role": "developer", "content": [{"type": "input_text", "text": "dev rule"}]},
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hi"}]}
		]
	}`)
	out, err := ConvertRequest(body, domain.ProtocolConvertRespToMess)
	require.NoError(t, err)
	m := obj(t, out)
	require.Equal(t, "dev rule", m["system"], "developer 消息项并入 system")
	msgs := arrOf(t, m, "messages")
	require.Len(t, msgs, 1, "developer 项不产生消息")
}

// --- chat→mess 请求 ---

func TestConvertRequestChatToMess(t *testing.T) {
	body := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "system", "content": "you are helpful"},
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": "let me check", "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "get_weather", "arguments": "{\"city\": \"x\"}"}}]},
			{"role": "tool", "tool_call_id": "call_1", "content": "{\"temp\": 20}"}
		],
		"max_tokens": 200,
		"stop": ["END"],
		"tools": [{"type": "function", "function": {"name": "get_weather", "description": "d", "parameters": {"type": "object"}}}],
		"tool_choice": "required",
		"stream": true
	}`)
	out, err := ConvertRequest(body, domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	m := obj(t, out)
	require.Equal(t, "you are helpful", m["system"], "system 消息 → 顶层 system")
	require.Equal(t, "gpt-4o", m["model"])
	require.Equal(t, float64(200), m["max_tokens"], "max_tokens 同名字段")
	require.Equal(t, []any{"END"}, m["stop_sequences"], "stop → stop_sequences 数组")
	require.Equal(t, true, m["stream"])

	msgs := arrOf(t, m, "messages")
	require.Len(t, msgs, 3)
	assistant := msgs[1].(map[string]any)
	content := arrOf(t, assistant, "content")
	require.Len(t, content, 2)
	tu := content[1].(map[string]any)
	require.Equal(t, "tool_use", tu["type"])
	require.Equal(t, map[string]any{"city": "x"}, tu["input"])
	tr := msgs[2].(map[string]any)
	trc := arrOf(t, tr, "content")[0].(map[string]any)
	require.Equal(t, "tool_result", trc["type"])
	require.Equal(t, "call_1", trc["tool_use_id"])

	tools := arrOf(t, m, "tools")
	require.Len(t, tools, 1)
	tl := tools[0].(map[string]any)
	require.Equal(t, map[string]any{"type": "object"}, tl["input_schema"])
	require.Equal(t, map[string]any{"type": "any"}, m["tool_choice"], "required → {type:any}")
}

func TestConvertRequestChatToMessMaxCompletionTokens(t *testing.T) {
	out, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_completion_tokens":300}`), domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	require.Equal(t, float64(300), obj(t, out)["max_tokens"], "max_completion_tokens → max_tokens")
}

// --- 响应 JSON 转换 ---

func TestConvertResponseRespToChat(t *testing.T) {
	body := []byte(`{
		"id": "rsp_1", "object": "response", "created_at": 1750000000, "status": "completed", "model": "gpt-4o",
		"output": [
			{"id": "msg_1", "type": "message", "status": "completed", "role": "assistant",
			 "content": [{"type": "output_text", "text": "hello", "annotations": []}]},
			{"id": "fc_1", "type": "function_call", "call_id": "call_1", "name": "get_weather", "arguments": "{\"city\":\"x\"}", "status": "completed"}
		],
		"usage": {"input_tokens": 10, "output_tokens": 5, "total_tokens": 15, "input_tokens_details": {"cached_tokens": 3}}
	}`)
	out, err := ConvertResponse(body, domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	m := obj(t, out)
	require.Equal(t, "chat.completion", m["object"])
	require.Equal(t, "rsp_1", m["id"])
	require.Equal(t, float64(1750000000), m["created"])
	choices := arrOf(t, m, "choices")
	ch := choices[0].(map[string]any)
	require.Equal(t, "tool_calls", ch["finish_reason"])
	msg := ch["message"].(map[string]any)
	require.Equal(t, "hello", msg["content"])
	tcs := arrOf(t, msg, "tool_calls")
	require.Len(t, tcs, 1)
	tc := tcs[0].(map[string]any)
	require.Equal(t, "get_weather", tc["function"].(map[string]any)["name"])
	require.Equal(t, `{"city":"x"}`, tc["function"].(map[string]any)["arguments"])
	u := m["usage"].(map[string]any)
	require.Equal(t, float64(10), u["prompt_tokens"])
	require.Equal(t, float64(5), u["completion_tokens"])
	require.Equal(t, float64(15), u["total_tokens"])
	require.Equal(t, float64(3), u["prompt_tokens_details"].(map[string]any)["cached_tokens"])
}

func TestConvertResponseRespToMess(t *testing.T) {
	body := []byte(`{
		"id": "rsp_1", "object": "response", "created_at": 1750000000, "status": "completed", "model": "gpt-4o",
		"output": [
			{"id": "msg_1", "type": "message", "status": "completed", "role": "assistant",
			 "content": [{"type": "output_text", "text": "hello", "annotations": []}]},
			{"id": "fc_1", "type": "function_call", "call_id": "call_1", "name": "get_weather", "arguments": "{\"city\":\"x\"}", "status": "completed"}
		],
		"usage": {"input_tokens": 10, "output_tokens": 5, "total_tokens": 15, "input_tokens_details": {"cached_tokens": 3}}
	}`)
	out, err := ConvertResponse(body, domain.ProtocolConvertMessToResp)
	require.NoError(t, err)
	m := obj(t, out)
	require.Equal(t, "message", m["type"])
	require.Equal(t, "rsp_1", m["id"])
	require.Equal(t, "tool_use", m["stop_reason"])
	content := arrOf(t, m, "content")
	require.Len(t, content, 2)
	tu := content[1].(map[string]any)
	require.Equal(t, "tool_use", tu["type"])
	require.Equal(t, map[string]any{"city": "x"}, tu["input"], "arguments JSON 字符串 → input 对象")
	u := m["usage"].(map[string]any)
	require.Equal(t, float64(7), u["input_tokens"], "anthropic 净额 = resp gross input 10 − cached 3（口径见 protoconv.go 顶部）")
	require.Equal(t, float64(5), u["output_tokens"])
	require.Equal(t, float64(3), u["cache_read_input_tokens"], "cached_tokens → cache_read_input_tokens")
}

func TestConvertResponseMessToResp(t *testing.T) {
	body := []byte(`{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-3-5-sonnet",
		"content": [{"type": "text", "text": "hello"}, {"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": {"city": "x"}}],
		"stop_reason": "tool_use", "stop_sequence": null,
		"usage": {"input_tokens": 10, "output_tokens": 5, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 3}
	}`)
	out, err := ConvertResponse(body, domain.ProtocolConvertRespToMess)
	require.NoError(t, err)
	m := obj(t, out)
	require.Equal(t, "response", m["object"])
	require.Equal(t, "msg_1", m["id"])
	require.Equal(t, "completed", m["status"])
	output := arrOf(t, m, "output")
	require.Len(t, output, 2)
	mi := output[0].(map[string]any)
	require.Equal(t, "message", mi["type"])
	require.Equal(t, "hello", arrOf(t, mi, "content")[0].(map[string]any)["text"])
	fc := output[1].(map[string]any)
	require.Equal(t, "function_call", fc["type"])
	require.Equal(t, `{"city":"x"}`, fc["arguments"], "input 对象 → arguments JSON 字符串")
	u := m["usage"].(map[string]any)
	require.Equal(t, float64(13), u["input_tokens"])
	require.Equal(t, float64(18), u["total_tokens"])
	require.Equal(t, float64(3), u["input_tokens_details"].(map[string]any)["cached_tokens"])
}

func TestConvertResponseMessToChat(t *testing.T) {
	body := []byte(`{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-3-5-sonnet",
		"content": [{"type": "text", "text": "hello"}, {"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": {"city": "x"}}],
		"stop_reason": "tool_use", "stop_sequence": null,
		"usage": {"input_tokens": 10, "output_tokens": 5, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 3}
	}`)
	out, err := ConvertResponse(body, domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	m := obj(t, out)
	require.Equal(t, "chat.completion", m["object"])
	require.Equal(t, "msg_1", m["id"])
	choices := arrOf(t, m, "choices")
	ch := choices[0].(map[string]any)
	require.Equal(t, "tool_calls", ch["finish_reason"])
	msg := ch["message"].(map[string]any)
	require.Equal(t, "hello", msg["content"])
	tc := arrOf(t, msg, "tool_calls")[0].(map[string]any)
	require.Equal(t, `{"city":"x"}`, tc["function"].(map[string]any)["arguments"])
	u := m["usage"].(map[string]any)
	require.Equal(t, float64(13), u["prompt_tokens"])
	require.Equal(t, float64(18), u["total_tokens"])
	require.Equal(t, float64(3), u["prompt_tokens_details"].(map[string]any)["cached_tokens"])
}

// --- 流式事件映射 ---

// mapAll 依次映射一组事件（name/data 交替对），逐帧做完整 SSE 帧校验
// （后升级：帧尾空行、行 field: 前缀、data 载荷 JSON 合法或
// [DONE]——钉住帧格式，防子串断言漏网），返回全部产出帧的文本拼接。
func mapAll(t *testing.T, dir domain.ProtocolConvert, events ...string) string {
	t.Helper()
	m := NewStreamMapper(dir)
	var out []string
	for i := 0; i+1 < len(events); i += 2 {
		frame, drop := m.Map(events[i], []byte(events[i+1]))
		if drop {
			out = append(out, "[drop]")
			continue
		}
		validateFrames(t, frame)
		out = append(out, string(frame))
	}
	return strings.Join(out, "|")
}

// validateFrames 校验映射产出字节为完整合法 SSE 帧序列：以空行终止；每行
// `data: `/`event: ` 前缀；data 载荷为合法 JSON（[DONE] 终止帧例外）。
// 一次 Map 可能返回多帧（如 completed → chunk + [DONE]），按空行拆分逐帧校验。
func validateFrames(t *testing.T, frame []byte) {
	t.Helper()
	if len(frame) < 2 || frame[len(frame)-1] != '\n' || frame[len(frame)-2] != '\n' {
		t.Fatalf("帧必须以空行终止: %q", frame)
	}
	for f := range bytes.SplitSeq(frame, []byte("\n\n")) {
		if len(f) == 0 {
			continue
		}
		lines := strings.Split(string(f), "\n")
		var data []string
		for _, ln := range lines {
			if ln == "" {
				continue
			}
			if !strings.HasPrefix(ln, "data: ") && !strings.HasPrefix(ln, "event: ") {
				t.Fatalf("帧行缺少 field: 前缀: %q", f)
			}
			if strings.HasPrefix(ln, "data: ") {
				data = append(data, ln[len("data: "):])
			}
		}
		payload := strings.Join(data, "\n")
		if payload == "[DONE]" {
			continue
		}
		if !json.Valid([]byte(payload)) {
			t.Fatalf("帧 data 载荷非法 JSON: %q", f)
		}
	}
}

func TestMapRespToChatStream(t *testing.T) {
	out := mapAll(t, domain.ProtocolConvertChatToResp,
		"response.created", `{"type":"response.created","response":{"id":"rsp_1","object":"response","created_at":1750000000,"status":"in_progress","model":"gpt-4o","output":[],"usage":null}}`,
		"response.output_text.delta", `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"hel"}`,
		"response.output_text.delta", `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"lo"}`,
		"response.output_item.added", `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"get_weather","arguments":"","status":"in_progress"}}`,
		"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"{\"city\": \"x\"}"}`,
		"response.output_text.done", `{"type":"response.output_text.done","item_id":"msg_1","output_index":0,"content_index":0,"text":"hello"}`,
		"response.completed", `{"type":"response.completed","response":{"id":"rsp_1","object":"response","created_at":1750000000,"status":"completed","model":"gpt-4o","output":[{"id":"fc_1","type":"function_call","call_id":"call_1","name":"get_weather","arguments":"","status":"completed"}],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`,
		"data-ignore", `x`, // 不应出现（占位，mapAll 以 name 为事件名）
	)
	require.NotContains(t, out, "output_text.done", "非映射事件丢弃")
	require.Contains(t, out, `"delta":{"content":"","role":"assistant"}`, "角色前导 chunk")
	require.Contains(t, out, `"delta":{"content":"hel"}`, "文本 delta chunk")
	require.Contains(t, out, `"delta":{"content":"lo"}`)
	require.Contains(t, out, `"tool_calls":[{"function":{"arguments":"","name":"get_weather"},"id":"call_1","index":1,"type":"function"}]`, "tool_calls 前导 id = call_id")
	require.Contains(t, out, `"tool_calls":[{"function":{"arguments":"{\"city\": \"x\"}"},"index":1}]`, "arguments delta")
	require.Contains(t, out, `"finish_reason":"tool_calls"`, "含 function_call → tool_calls")
	require.NotContains(t, out, `"finish_reason":"tool_calls","index":0}],"created":1750000000,"id":"rsp_1","model":"gpt-4o","object":"chat.completion.chunk","usage"`, "finish 帧不含 usage")
	require.Contains(t, out, `"choices":[],"created":1750000000,"id":"rsp_1","model":"gpt-4o","object":"chat.completion.chunk","usage":{"completion_tokens":5,"prompt_tokens":3,"total_tokens":8}`, "usage 在 finish 帧之后的单独帧，choices 为空")
	require.Contains(t, out, "data: [DONE]", "收尾 [DONE]")
}

func TestMapRespToChatFailed(t *testing.T) {
	out := mapAll(t, domain.ProtocolConvertChatToResp,
		"response.created", `{"type":"response.created","response":{"id":"rsp_1","object":"response","status":"in_progress","model":"m","output":[]}}`,
		"response.failed", `{"type":"response.failed","response":{"id":"rsp_1","object":"response","status":"failed","error":{"code":"server_error","message":"boom"}}}`,
	)
	require.Contains(t, out, `data: {"error":{"message":"boom"}}`, "failed → chat 流式错误帧")
	require.Contains(t, out, "data: [DONE]", "error 帧之后有 [DONE]")
}

func TestMapRespToMessStream(t *testing.T) {
	out := mapAll(t, domain.ProtocolConvertMessToResp,
		"response.created", `{"type":"response.created","response":{"id":"rsp_1","object":"response","created_at":1750000000,"status":"in_progress","model":"gpt-4o","output":[],"usage":null}}`,
		"response.output_text.delta", `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"hi"}`,
		"response.output_item.added", `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"get_weather","arguments":"","status":"in_progress"}}`,
		"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"{\"city\": \"x\"}"}`,
		"response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":1,"delta":""}`,
		"response.completed", `{"type":"response.completed","response":{"id":"rsp_1","object":"response","created_at":1750000000,"status":"completed","model":"gpt-4o","output":[{"id":"fc_1","type":"function_call","call_id":"call_1","name":"get_weather","arguments":"","status":"completed"}],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`,
	)
	require.Contains(t, out, `event: message_start`, "message_start 首帧")
	require.Contains(t, out, `"input_tokens":0`, "usage.input_tokens 完成前不可知 → 0")
	require.Contains(t, out, `"content_block":{"text":"","type":"text"}`, "文本块惰性 start")
	require.Contains(t, out, `"delta":{"text":"hi","type":"text_delta"}`, "文本 delta")
	require.Contains(t, out, `"content_block":{"id":"call_1","input":{},"name":"get_weather","type":"tool_use"}`, "tool_use 块 id = call_id")
	require.Contains(t, out, `"delta":{"partial_json":"{\"city\": \"x\"}","type":"input_json_delta"}`, "json delta")
	require.Contains(t, out, `event: content_block_stop`+"\n"+`data: {"index":1,"type":"content_block_stop"}`, "tool_use 块 stop")
	require.Contains(t, out, `"stop_reason":"tool_use"`, "stop_reason 映射")
	require.Contains(t, out, `"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":3,"output_tokens":5}`, "message_delta 用量")
	require.Contains(t, out, `event: message_stop`, "message_stop 收尾")
}

func TestMapMessToRespStream(t *testing.T) {
	out := mapAll(t, domain.ProtocolConvertRespToMess,
		"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-3-5-sonnet","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":0,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}}}`,
		"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hel"}}`,
		"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}`,
		"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`,
		"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\": \"x\"}"}}`,
		"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":20}}`,
		"message_stop", `{"type":"message_stop"}`,
	)
	require.Contains(t, out, `event: response.created`+"\n"+`data: {"response":{"created_at":0,"id":"msg_1","model":"claude-3-5-sonnet","object":"response","output":[],"status":"in_progress","usage":null},"type":"response.created"}`, "response.created 首帧")
	require.NotContains(t, out, "parallel_tool_calls", "不发明 parallel_tool_calls")
	require.Contains(t, out, `"item_id":"msg_msg_1_0"`, "合成 item id（message 块）")
	require.Contains(t, out, `"content_index":0,"delta":"hel","item_id":"msg_msg_1_0","output_index":0,"type":"response.output_text.delta"`)
	require.Contains(t, out, `"call_id":"toolu_1","id":"fc_toolu_1","name":"get_weather","status":"in_progress","type":"function_call"`, "function_call 项")
	require.Contains(t, out, `"delta":"{\"city\": \"x\"}","item_id":"fc_toolu_1","output_index":1,"type":"response.function_call_arguments.delta"`)
	// response.completed：累积输出 + 用量
	require.Contains(t, out, `event: response.completed`)
	require.Contains(t, out, `"arguments":"{\"city\": \"x\"}"`, "arguments 累积")
	require.Contains(t, out, `"input_tokens":15,"input_tokens_details":{"cache_write_tokens":2,"cached_tokens":3},"output_tokens":20,"total_tokens":35`, "用量累积（cache_creation → cache_write_tokens）")
	require.Contains(t, out, `"status":"completed"`, "终态项")
}

func TestMapMessToChatStream(t *testing.T) {
	out := mapAll(t, domain.ProtocolConvertChatToMess,
		"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-3-5-sonnet","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":0,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}}}`,
		"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`,
		"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\": \"x\"}"}}`,
		"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":20}}`,
		"message_stop", `{"type":"message_stop"}`,
	)
	require.Contains(t, out, `"delta":{"content":"","role":"assistant"}`, "角色前导")
	require.Contains(t, out, `"delta":{"content":"hi"}`)
	require.Contains(t, out, `"tool_calls":[{"function":{"arguments":"","name":"get_weather"},"id":"toolu_1","index":1,"type":"function"}]`)
	require.Contains(t, out, `"tool_calls":[{"function":{"arguments":"{\"city\": \"x\"}"},"index":1}]`)
	require.Contains(t, out, `"finish_reason":"tool_calls"`, "tool_use → tool_calls")
	require.Contains(t, out, `"usage":{"completion_tokens":20,"prompt_tokens":15,"prompt_tokens_details":{"cache_write_tokens":2,"cached_tokens":3},"total_tokens":35}`, "用量在 finish 帧之后的单独帧（cache_creation → cache_write_tokens）")
	require.Contains(t, out, "data: [DONE]")
	require.NotContains(t, out, `"message_stop"`, "message_stop 转成 Chat 收尾，不透传源事件")
}

func TestMapMessToChatReceipt(t *testing.T) {
	const stop = `{"type":"message_stop"}`
	for _, tc := range []struct{ end, reason, finish string }{
		{"stop", "tool_use", "tool_calls"},
		{"eof", "max_tokens", "length"},
	} {
		t.Run(tc.end, func(t *testing.T) {
			m := NewStreamMapper(domain.ProtocolConvertChatToMess)
			frame, drop := m.Map("", []byte(`{"type":"message_start","message":{"id":"a","model":"m","usage":{"input_tokens":10,"cache_read_input_tokens":3}}}`))
			require.False(t, drop)
			require.Contains(t, string(frame), `"role":"assistant"`)
			for _, data := range []string{
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
				`{"type":"message_delta","delta":{"stop_reason":"` + tc.reason + `"},"usage":{"input_tokens":5,"output_tokens":4}}`,
				`{"type":"message_delta","usage":{"cache_read_input_tokens":7,"output_tokens":6}}`,
			} {
				frame, drop = m.Map("", []byte(data))
				require.Empty(t, string(frame), "delta 不得提前交付终态")
				require.True(t, drop)
				require.False(t, m.Done())
			}
			if tc.end == "stop" {
				frame, drop = m.Map("", []byte(stop))
				require.False(t, drop)
			} else {
				frame = m.FinishOnce()
			}
			validateFrames(t, frame)
			parts := strings.Split(string(frame), "\n\n")
			require.Len(t, parts, 4)
			require.Contains(t, parts[0], `"finish_reason":"`+tc.finish+`"`)
			require.NotContains(t, parts[0], `"usage"`)
			require.Contains(t, parts[1], `"choices":[]`)
			require.Contains(t, parts[1], `"usage":{"completion_tokens":6,"prompt_tokens":12,"prompt_tokens_details":{"cached_tokens":7},"total_tokens":18}`)
			require.Equal(t, "data: [DONE]", parts[2])
			require.True(t, m.Done())
			for _, late := range []string{stop, `{"type":"message_delta","usage":{"input_tokens":99}}`, `[DONE]`, `{"type":"error","error":{"message":"late"}}`} {
				frame, drop = m.Map("", []byte(late))
				require.True(t, drop)
				require.Empty(t, frame)
			}
			require.Empty(t, m.FinishOnce())
		})
	}

	t.Run("no delta", func(t *testing.T) {
		m := NewStreamMapper(domain.ProtocolConvertChatToMess)
		frame, drop := m.Map("", []byte(stop))
		require.True(t, drop)
		require.Empty(t, frame)
		require.False(t, m.Done(), "没有交付终态")
		_, _ = m.Map("message_delta", []byte(`{"usage":{"output_tokens":9}}`))
		require.Empty(t, m.FinishOnce(), "停止后才到的 delta 不会把空消息变成成功")
	})
	t.Run("error", func(t *testing.T) {
		m := NewStreamMapper(domain.ProtocolConvertChatToMess)
		frame, _ := m.Map("message_delta", []byte(`{"usage":{"output_tokens":3}}`))
		require.Empty(t, frame)
		frame, drop := m.Map("error", []byte(`{"error":{"message":"boom"}}`))
		require.False(t, drop)
		require.Equal(t, "data: {\"error\":{\"message\":\"boom\"}}\n\n", string(frame))
		frame, drop = m.Map("", []byte(stop))
		require.True(t, drop)
		require.Empty(t, frame)
		require.Empty(t, m.FinishOnce())
	})
}

// --- 缺 event: 名（data-only）帧不丢 ---

// TestMapDataOnlyFramesInferred 缺名帧带 type 字段 → 按 data.type 推断事件名，
// 与具名帧同分派（fakeupstream /v1/responses 形态：只发 data: 行，无 event: 行）。
func TestMapDataOnlyFramesInferred(t *testing.T) {
	out := mapAll(t, domain.ProtocolConvertChatToResp,
		"", `{"type":"response.created","response":{"id":"rsp_1","object":"response","status":"in_progress","model":"m","output":[]}}`,
		"", `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"hi"}`,
		"", `{"type":"response.completed","response":{"id":"rsp_1","object":"response","status":"completed","model":"m","output":[],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`,
	)
	require.Contains(t, out, `"delta":{"content":"","role":"assistant"}`, "created 推断 → 角色前导 chunk")
	require.Contains(t, out, `"delta":{"content":"hi"}`, "文本 delta 推断 → content chunk")
	require.Contains(t, out, `"choices":[],"created":0,"id":"rsp_1","model":"m","object":"chat.completion.chunk","usage":{"completion_tokens":5,"prompt_tokens":3,"total_tokens":8}`, "completed 推断 → 单独 choices:[] usage 帧")
	require.NotContains(t, out, `"finish_reason":"stop","index":0}],"created":0,"id":"rsp_1","model":"m","object":"chat.completion.chunk","usage"`, "finish 帧不含 usage")
	require.Contains(t, out, "data: [DONE]", "completed 推断 → [DONE] 收尾")
}

// TestMapDataOnlyFramesInferredMessToResp 缺名帧推断对 anthropic 模板方向同样生效
// （anthropic 帧的 type 字段亦与事件名同值）。
func TestMapDataOnlyFramesInferredMessToResp(t *testing.T) {
	out := mapAll(t, domain.ProtocolConvertRespToMess,
		"", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":0}}}`,
		"", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		"", `{"type":"message_stop"}`,
	)
	require.Contains(t, out, `event: response.created`, "message_start 推断 → response.created")
	require.Contains(t, out, `"delta":"hi"`, "text_delta 推断 → output_text.delta")
	require.Contains(t, out, `event: response.completed`, "message_stop 推断 → response.completed")
}

// TestMapDataOnlyFramesInferredFallback 缺名帧 type 非首键（帧首 `{"type":`
// 锚定不匹配）→ 回退全量解码推断（共享 sserelay.InferEventName 的回退路径在
// protoconv 侧同样生效——转换流用例零回归）。
func TestMapDataOnlyFramesInferredFallback(t *testing.T) {
	out := mapAll(t, domain.ProtocolConvertChatToResp,
		"", `{"response":{"id":"rsp_1","object":"response","status":"in_progress","model":"m","output":[]},"type":"response.created"}`,
		"", `{"type":"response.completed","response":{"id":"rsp_1","object":"response","status":"completed","model":"m","output":[],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`,
	)
	require.Contains(t, out, `"delta":{"content":"","role":"assistant"}`, "非首键 type 回退推断 → 角色前导 chunk")
	require.Contains(t, out, `"choices":[],"created":0,"id":"rsp_1","model":"m","object":"chat.completion.chunk","usage":{"completion_tokens":5,"prompt_tokens":3,"total_tokens":8}`, "completed 推断 → 单独 choices:[] usage 帧")
	require.NotContains(t, out, `"finish_reason":"stop","index":0}],"created":0,"id":"rsp_1","model":"m","object":"chat.completion.chunk","usage"`, "finish 帧不含 usage")
	require.Contains(t, out, "data: [DONE]", "completed 推断 → [DONE] 收尾")
}

// TestMapDataOnlyFramesPassthrough 缺名帧无法推断（非 JSON / 无 type 字段）
// → 原样透传 data 帧保留字节（不静默丢弃）。
func TestMapDataOnlyFramesPassthrough(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertChatToResp)

	frame, drop := m.Map("", []byte("[DONE]"))
	require.False(t, drop, "无法推断的缺名帧不得丢弃")
	require.Equal(t, "data: [DONE]\n\n", string(frame), "data 帧原样透传")

	frame, drop = m.Map("", []byte(`{"unknown":1}`))
	require.False(t, drop, "JSON 但无 type 字段 → 透传")
	require.Equal(t, "data: {\"unknown\":1}\n\n", string(frame))

	// 多行 payload 逐行重建 data: 前缀（SSE 规范连续 data: 行以 \n 连接）
	frame, drop = m.Map("", []byte("a\nb"))
	require.False(t, drop)
	require.Equal(t, "data: a\ndata: b\n\n", string(frame))

	// 空帧（连续空行）：无字节可透传，保持丢弃
	_, drop = m.Map("", nil)
	require.True(t, drop)
}

// TestMapNamedFramesBehaviorUnchanged 具名帧行为不变：已知事件正常映射，
// 具名但未映射事件（in_progress 等）仍按映射表丢弃。
func TestMapNamedFramesBehaviorUnchanged(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertChatToResp)

	_, drop := m.Map("response.in_progress", []byte(`{"type":"response.in_progress"}`))
	require.True(t, drop, "具名但未映射事件仍丢弃（行为不变）")

	frame, drop := m.Map("response.output_text.delta", []byte(`{"type":"response.output_text.delta","delta":"x"}`))
	require.False(t, drop)
	require.Contains(t, string(frame), `"delta":{"content":"x"}`, "具名事件映射不变")
}

// --- 工具调用匹配键（call_id 优先）多轮链路 ---

// respWithFC 构造含 function_call{id, call_id} 的 resp 响应 JSON（id 与 call_id
// 不同值——真实上游即如此，匹配键必须是 call_id）。
func respWithFC(id, callID string) []byte {
	return []byte(`{
		"id": "rsp_1", "object": "response", "created_at": 1750000000, "status": "completed", "model": "gpt-4o",
		"output": [
			{"id": "msg_1", "type": "message", "status": "completed", "role": "assistant",
			 "content": [{"type": "output_text", "text": "ok", "annotations": []}]},
			{"id": "` + id + `", "type": "function_call", "call_id": "` + callID + `", "name": "get_weather", "arguments": "{}", "status": "completed"}
		],
		"usage": {"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}
	}`)
}

// TestToolCallChainRespToChatRoundTrip：上游 function_call{id 与 call_id
// 不同} → 客户端侧工具 ID = call_id → 客户端回传 tool 消息 → function_call_
// output.call_id 与上游一致。两轮工具调用断言链路不随轮次断裂。
func TestToolCallChainRespToChatRoundTrip(t *testing.T) {
	for _, round := range []struct{ id, callID string }{
		{"fc_1", "call_1"},
		{"fc_2", "call_2"}, // 第二轮：再次确认匹配键稳定
	} {
		// 上游 resp 响应 → chat：tool_call id = call_id（非 item id）
		out, err := ConvertResponse(respWithFC(round.id, round.callID), domain.ProtocolConvertChatToResp)
		require.NoError(t, err)
		m := obj(t, out)
		msg := arrOf(t, m, "choices")[0].(map[string]any)["message"].(map[string]any)
		tc := arrOf(t, msg, "tool_calls")[0].(map[string]any)
		require.Equal(t, round.callID, tc["id"], "客户端工具调用 ID = call_id（匹配键）")
		require.NotEqual(t, round.id, tc["id"], "不得泄漏 item id（fc_ 格式）")

		// 客户端回传（chat tool 消息 tool_call_id = 客户端收到的 ID）→ chat→resp：
		// function_call_output.call_id 与上游 call_id 一致
		req := []byte(`{"model":"gpt-4o","messages":[
			{"role":"assistant","content":"ok","tool_calls":[{"id":"` + round.callID + `","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"` + round.callID + `","content":"{\"temp\":20}"}
		]}`)
		out2, err := ConvertRequest(req, domain.ProtocolConvertChatToResp)
		require.NoError(t, err)
		input := arrOf(t, obj(t, out2), "input")
		require.Equal(t, "message", input[0].(map[string]any)["type"], "assistant 文本消息项")
		fc := input[1].(map[string]any)
		require.Equal(t, "function_call", fc["type"])
		require.Equal(t, round.callID, fc["call_id"], "function_call 项 call_id 与上游一致")
		fco := input[2].(map[string]any)
		require.Equal(t, "function_call_output", fco["type"])
		require.Equal(t, round.callID, fco["call_id"], "function_call_output.call_id 与上游一致（链路闭合）")
	}
}

// TestToolCallChainStreamingCallID（流式）：resp output_item.added（流式）
// → chat tool_calls 前导 id = call_id；→ anthropic tool_use 块 id = call_id。
func TestToolCallChainStreamingCallID(t *testing.T) {
	item := `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"get_weather","arguments":"","status":"in_progress"}}`

	// resp → chat 流式
	out := mapAll(t, domain.ProtocolConvertChatToResp,
		"response.created", `{"type":"response.created","response":{"id":"rsp_1","object":"response","status":"in_progress","model":"m","output":[]}}`,
		"response.output_item.added", item,
	)
	require.Contains(t, out, `"id":"call_1","index":1,"type":"function"`, "chat tool_calls id = call_id")
	require.NotContains(t, out, `"id":"fc_1"`, "不泄漏 item id")

	// resp → mess 流式
	out2 := mapAll(t, domain.ProtocolConvertMessToResp,
		"response.created", `{"type":"response.created","response":{"id":"rsp_1","object":"response","status":"in_progress","model":"m","output":[]}}`,
		"response.output_item.added", item,
	)
	require.Contains(t, out2, `"content_block":{"id":"call_1","input":{},"name":"get_weather","type":"tool_use"}`, "tool_use 块 id = call_id")
}

// TestToolCallChainRespToMessRoundTrip（resp→mess）：上游 function_call →
// anthropic tool_use.id = call_id（非流式 + 请求输入方向），客户端 tool_result
// 回传 → function_call_output.call_id 与上游一致。
func TestToolCallChainRespToMessRoundTrip(t *testing.T) {
	// 非流式响应：tool_use id = call_id
	out, err := ConvertResponse(respWithFC("fc_1", "call_1"), domain.ProtocolConvertMessToResp)
	require.NoError(t, err)
	content := arrOf(t, obj(t, out), "content")
	tu := content[1].(map[string]any)
	require.Equal(t, "tool_use", tu["type"])
	require.Equal(t, "call_1", tu["id"], "tool_use.id = call_id（tool_result.tool_use_id 匹配键）")
	require.NotEqual(t, "fc_1", tu["id"])

	// 请求输入方向：resp input function_call{id≠call_id} → tool_use.id = call_id
	req := []byte(`{"model":"gpt-4o","input":[
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]},
		{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":"{\"temp\":20}"}
	]}`)
	out2, err := ConvertRequest(req, domain.ProtocolConvertRespToMess)
	require.NoError(t, err)
	msgs := arrOf(t, obj(t, out2), "messages")
	assistant := msgs[0].(map[string]any)
	tu2 := arrOf(t, assistant, "content")[1].(map[string]any)
	require.Equal(t, "call_1", tu2["id"], "请求方向 tool_use.id = call_id（多轮链闭合）")
	tr := arrOf(t, msgs[1].(map[string]any), "content")[0].(map[string]any)
	require.Equal(t, "call_1", tr["tool_use_id"], "tool_result.tool_use_id = call_id，与 tool_use.id 命中")

	// 反向：tool_use{id="toolu_1"} → mess→resp function_call.call_id = "toolu_1"（合成匹配键）
	out3, err := ConvertResponse([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"m",
		"content":[{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"x"}}],
		"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`),
		domain.ProtocolConvertRespToMess)
	require.NoError(t, err)
	fc := arrOf(t, obj(t, out3), "output")[0].(map[string]any)
	require.Equal(t, "toolu_1", fc["call_id"], "mess→resp function_call.call_id = tool_use id（匹配键保真）")
}

// TestConvertRequestChatToMessBothMaxTokens：max_completion_tokens 与
// max_tokens 同时提供时 max_completion_tokens 优先（与 chatToResp 同语义）。
func TestConvertRequestChatToMessBothMaxTokens(t *testing.T) {
	out, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":200,"max_completion_tokens":300}`),
		domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	require.Equal(t, float64(300), obj(t, out)["max_tokens"], "max_completion_tokens 优先于 max_tokens")
}

func TestConvertRequestUnsupportedDirection(t *testing.T) {
	_, err := ConvertRequest([]byte(`{}`), domain.ProtocolConvertOff)
	require.ErrorContains(t, err, "unsupported direction")
}

func TestEncodeFrame(t *testing.T) {
	f := EncodeFrame("ev", map[string]any{"a": 1})
	require.Equal(t, "event: ev\ndata: {\"a\":1}\n\n", string(f))
	f = EncodeFrame("", "x")
	require.Equal(t, "data: \"x\"\n\n", string(f))
}

// --- 评审回归（2026-08-11 protoconv-opt-review）：完整帧/纯工具/多部件/数组 content ---

// TestMapRespToChatCompleteFrames（回归）：完整帧字节断言——每帧带
// `data: ` 前缀与空行终止；completed 的 [DONE] 独立成帧（不粘连）。
func TestMapRespToChatCompleteFrames(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertChatToResp)

	frame, drop := m.Map("response.created", []byte(`{"type":"response.created","response":{"id":"rsp_1","object":"response","created_at":1750000000,"status":"in_progress","model":"gpt-4o","output":[],"usage":null}}`))
	require.False(t, drop)
	require.Equal(t, "data: {\"choices\":[{\"delta\":{\"content\":\"\",\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1750000000,\"id\":\"rsp_1\",\"model\":\"gpt-4o\",\"object\":\"chat.completion.chunk\"}\n\n", string(frame), "chunk 帧 = data: 前缀 + 载荷 + 空行终止")

	frame, drop = m.Map("response.output_text.delta", []byte(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"hel"}`))
	require.False(t, drop)
	require.Equal(t, "data: {\"choices\":[{\"delta\":{\"content\":\"hel\"},\"finish_reason\":null,\"index\":0}],\"created\":1750000000,\"id\":\"rsp_1\",\"model\":\"gpt-4o\",\"object\":\"chat.completion.chunk\"}\n\n", string(frame))

	frame, drop = m.Map("response.completed", []byte(`{"type":"response.completed","response":{"id":"rsp_1","object":"response","created_at":1750000000,"status":"completed","model":"gpt-4o","output":[{"id":"fc_1","type":"function_call","call_id":"call_1","name":"get_weather","arguments":"","status":"completed"}],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`))
	require.False(t, drop)
	require.Equal(t, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\",\"index\":0}],\"created\":1750000000,\"id\":\"rsp_1\",\"model\":\"gpt-4o\",\"object\":\"chat.completion.chunk\"}\n\ndata: {\"choices\":[],\"created\":1750000000,\"id\":\"rsp_1\",\"model\":\"gpt-4o\",\"object\":\"chat.completion.chunk\",\"usage\":{\"completion_tokens\":5,\"prompt_tokens\":3,\"total_tokens\":8}}\n\ndata: [DONE]\n\n", string(frame), "completed = finish 帧（无 usage）+ choices:[] usage 帧 + [DONE]")

	// failed → data-only 错误帧（新 mapper：completed 后 done 守卫已激活）
	m2 := NewStreamMapper(domain.ProtocolConvertChatToResp)
	frame, drop = m2.Map("response.failed", []byte(`{"type":"response.failed","response":{"id":"rsp_1","object":"response","status":"failed","error":{"code":"server_error","message":"boom"}}}`))
	require.False(t, drop)
	require.Equal(t, "data: {\"error\":{\"message\":\"boom\"}}\n\ndata: [DONE]\n\n", string(frame))
}

// TestConvertResponseRespToChatPureTool（回归）：纯工具响应（无文本
// 部件）→ content 为 JSON null。
func TestConvertResponseRespToChatPureTool(t *testing.T) {
	out, err := ConvertResponse([]byte(`{"id":"rsp_1","object":"response","status":"completed","model":"m","output":[{"id":"fc_1","type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{}","status":"completed"}]}`), domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	m := obj(t, out) // 完整 JSON 合法
	msg := arrOf(t, m, "choices")[0].(map[string]any)["message"].(map[string]any)
	require.Nil(t, msg["content"], "无文本部件 → content JSON null")
	tcs := arrOf(t, msg, "tool_calls")
	require.Len(t, tcs, 1)
	require.Equal(t, "call_1", tcs[0].(map[string]any)["id"], "tool_call id = call_id")
}

// TestConvertResponseRespToChatMultiPartText（回归）：多部件文本 →
// 拼接单字符串（含转义引号与 \uXXXX 多字节部件边界）。
func TestConvertResponseRespToChatMultiPartText(t *testing.T) {
	out, err := ConvertResponse([]byte(`{"id":"rsp_1","object":"response","status":"completed","model":"m","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hel"},{"type":"output_text","text":"lo \"world\" 世界"}]}],"usage":{"input_tokens":1,"output_tokens":2}}`), domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	m := obj(t, out)
	msg := arrOf(t, m, "choices")[0].(map[string]any)["message"].(map[string]any)
	require.Equal(t, "hello \"world\" 世界", msg["content"], "多部件文本拼接")
}

// TestConvertRequestChatToRespArrayContent（回归）：system/tool 数组
// content → 文本 \n 拼接且整体合法 JSON（含转义部件）。
func TestConvertRequestChatToRespArrayContent(t *testing.T) {
	body := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "system", "content": [{"type": "text", "text": "rule A"}, {"type": "text", "text": "rule \"B\""}]},
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": "x", "tool_calls": [{"id": "call_1", "function": {"name": "f", "arguments": "{}"}}]},
			{"role": "tool", "tool_call_id": "call_1", "content": [{"type": "text", "text": "{\"temp\": 20}"}]}
		]
	}`)
	out, err := ConvertRequest(body, domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	m := obj(t, out)
	input := arrOf(t, m, "input")
	require.Len(t, input, 5)
	dev := input[0].(map[string]any)
	require.Equal(t, "developer", dev["role"])
	dc := arrOf(t, dev, "content")[0].(map[string]any)
	require.Equal(t, "rule A\nrule \"B\"", dc["text"], "数组 content 文本以 \n 拼接")
	fco := input[4].(map[string]any)
	require.Equal(t, "{\"temp\": 20}", fco["output"], "tool 数组 content 文本")
}

// TestConvertRequestChatToRespArrayContentEmptyFirst（回归）：text 块
// 数组首部件为空字符串 → 前导 \n 分隔符仍保留（joinStrings("\n") 语义；
// 旧实现按 joined 长度判空丢分隔符）。
func TestConvertRequestChatToRespArrayContentEmptyFirst(t *testing.T) {
	out, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"system","content":[{"type":"text","text":""},{"type":"text","text":"rule"}]}]}`), domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	m := obj(t, out)
	input := arrOf(t, m, "input")
	require.Len(t, input, 1)
	dc := arrOf(t, input[0].(map[string]any), "content")[0].(map[string]any)
	require.Equal(t, "\nrule", dc["text"], "空首部件后仍保留 \n 分隔符")
}

// TestConvertRequestChatToRespNullBody（对齐）：null 体 → 空对象输出
// （与 map 版 decodeObj(null) → nil map → {} 一致）。
func TestConvertRequestChatToRespNullBody(t *testing.T) {
	out, err := ConvertRequest([]byte("null"), domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	require.Equal(t, "{}", string(out), "null 体 → 空对象")
}

// TestConvertResponseNullBody（对齐）：null 体 → 零值字段合法输出。
func TestConvertResponseNullBody(t *testing.T) {
	out, err := ConvertResponse([]byte("null"), domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	m := obj(t, out)
	require.Equal(t, "", m["id"], "null 体 → 零值字段")
	require.Equal(t, float64(0), m["created"])
}

// TestConvertRequestChatToRespToolCallOmitsItemID 请求方向**不写**
// function_call.id：该字段在 Responses 输入里可选，出现就必须以 `fc_` 开头；
// chat 的 tool_calls[].id 是 call id（`call_…`）。2026-11 实测上游 400：
// 「Invalid 'input[3].id': 'call_de647…'. Expected an ID that begins with 'fc'」。
// 配对键是 call_id，省略 id 不影响 function_call_output 的回指。
func TestConvertRequestChatToRespToolCallOmitsItemID(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"assistant","content":"ok","tool_calls":[{"id":"call_id_1","call_id":"call_9","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`)
	out, err := ConvertRequest(body, domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	input := arrOf(t, obj(t, out), "input")
	require.Len(t, input, 2)
	fc := input[1].(map[string]any)
	_, hasID := fc["id"]
	require.False(t, hasID, "不得把 chat 的 call id 塞进 Responses 项 id：%v", fc["id"])
	require.Equal(t, "call_id_1", fc["call_id"], "配对键仍取 chat tool_calls[].id")
}

// TestConvertRequestChatToRespEscapedKey（重做回归）：真实 \uXXXX
// 转义键（raw 恒比字面量长，长度前置检查会短路转义分支——此处用真实转义
// 字符构造，非明文假用例）。
func TestConvertRequestChatToRespEscapedKey(t *testing.T) {
	out, err := ConvertRequest([]byte(`{"model":"m","\u006d\u0065ssages":[{"role":"user","content":"hi"}]}`), domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	m := obj(t, out)
	input := arrOf(t, m, "input")
	require.Len(t, input, 1, "转义键 messages 仍命中")
	require.Equal(t, "user", input[0].(map[string]any)["role"])
}

// TestConvertRequestChatToRespEscapedValue（重做回归）：role 值含真实
// \uXXXX 转义 → 仍按 system 处理（产生 developer 消息项）。
func TestConvertRequestChatToRespEscapedValue(t *testing.T) {
	out, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"syst\u0065m","content":"rules"}]}`), domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	m := obj(t, out)
	input := arrOf(t, m, "input")
	require.Len(t, input, 1, "转义 role 值仍按 system 处理")
	require.Equal(t, "developer", input[0].(map[string]any)["role"])
}

// TestMapRespToChatEscapedType（重做回归，流式方向）：item.type 值含
// 真实转义 → output_item.added 仍按 function_call 产生 tool_calls 前导 chunk。
func TestMapRespToChatEscapedType(t *testing.T) {
	out := mapAll(t, domain.ProtocolConvertChatToResp,
		"response.created", `{"type":"response.created","response":{"id":"rsp_1","object":"response","status":"in_progress","model":"m","output":[]}}`,
		"response.output_item.added", `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_c\u0061ll","call_id":"call_1","name":"get_weather","arguments":"","status":"in_progress"}}`,
	)
	require.Contains(t, out, `"tool_calls":[{"function":{"arguments":"","name":"get_weather"},"id":"call_1","index":1,"type":"function"}]`, "转义 type 值仍按 function_call 处理")
}

// --- API 对齐验收（protoconv-api-alignment）---

func TestAPIAlignDeveloperRole(t *testing.T) {
	body := []byte(`{"model":"m","messages":[
		{"role":"system","content":"sys"},
		{"role":"developer","content":"dev"},
		{"role":"user","content":"hi"}
	]}`)
	out, err := ConvertRequest(body, domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	input := arrOf(t, obj(t, out), "input")
	require.GreaterOrEqual(t, len(input), 2)
	dev := input[1].(map[string]any)
	require.Equal(t, "developer", dev["role"])
	require.Equal(t, "dev", arrOf(t, dev, "content")[0].(map[string]any)["text"])

	out, err = ConvertRequest(body, domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	require.Equal(t, "sys\ndev", obj(t, out)["system"])

	interleaved := []byte(`{"model":"m","messages":[
		{"role":"developer","content":"d1"},
		{"role":"system","content":"s1"},
		{"role":"user","content":"hi"}
	]}`)
	out, err = ConvertRequest(interleaved, domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	require.Equal(t, "d1\ns1", obj(t, out)["system"])
}

func TestAPIAlignToolChoiceObject(t *testing.T) {
	for _, tc := range []struct {
		in, typ string
	}{
		{`"auto"`, "auto"},
		{`"none"`, "none"},
		{`"required"`, "any"},
	} {
		chat, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"tool_choice":`+tc.in+`}`), domain.ProtocolConvertChatToMess)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"type": tc.typ}, obj(t, chat)["tool_choice"], tc.in)
		resp, err := ConvertRequest([]byte(`{"model":"m","input":"hi","tool_choice":`+tc.in+`}`), domain.ProtocolConvertRespToMess)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"type": tc.typ}, obj(t, resp)["tool_choice"], tc.in)
	}
	named, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"tool_choice":{"type":"function","function":{"name":"get_weather"}}}`), domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"type": "tool", "name": "get_weather"}, obj(t, named)["tool_choice"])
}

func TestAPIAlignImages(t *testing.T) {
	chat := []byte(`{"model":"m","messages":[{"role":"user","content":[
		{"type":"image_url","image_url":{"url":"https://example.com/a.png","detail":"high"}},
		{"type":"image_url","image_url":"data:image/png;base64,QUJD"}
	]}]}`)
	out, err := ConvertRequest(chat, domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	msgs := arrOf(t, obj(t, out), "messages")
	require.Len(t, msgs, 1, "纯图片 user 消息不再消失")
	blocks := arrOf(t, msgs[0].(map[string]any), "content")
	require.Equal(t, map[string]any{"type": "url", "url": "https://example.com/a.png"}, blocks[0].(map[string]any)["source"])
	require.Equal(t, map[string]any{"type": "base64", "media_type": "image/png", "data": "QUJD"}, blocks[1].(map[string]any)["source"])
	require.NotContains(t, blocks[0], "detail")

	resp := []byte(`{"model":"m","input":[{"type":"message","role":"user","content":[
		{"type":"input_image","image_url":"https://example.com/a.png"},
		{"type":"input_image","file_id":"file_1"}
	]}]}`)
	out, err = ConvertRequest(resp, domain.ProtocolConvertRespToMess)
	require.NoError(t, err)
	msgs = arrOf(t, obj(t, out), "messages")
	require.Len(t, msgs, 1)
	blocks = arrOf(t, msgs[0].(map[string]any), "content")
	require.Len(t, blocks, 1, "只有 file_id 的图片丢弃")
	require.Equal(t, "image", blocks[0].(map[string]any)["type"])

	toResp, err := ConvertRequest(chat, domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	parts := arrOf(t, arrOf(t, obj(t, toResp), "input")[0].(map[string]any), "content")
	require.Equal(t, "high", parts[0].(map[string]any)["detail"])
	require.Equal(t, "https://example.com/a.png", parts[0].(map[string]any)["image_url"])
}

func TestAPIAlignOrphanFunctionCall(t *testing.T) {
	body := []byte(`{"model":"m","input":[
		{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":"ok"}
	]}`)
	out, err := ConvertRequest(body, domain.ProtocolConvertRespToMess)
	require.NoError(t, err)
	msgs := arrOf(t, obj(t, out), "messages")
	require.Len(t, msgs, 2)
	assistant := msgs[0].(map[string]any)
	require.Equal(t, "assistant", assistant["role"])
	tu := arrOf(t, assistant, "content")[0].(map[string]any)
	require.Equal(t, "tool_use", tu["type"])
	require.Equal(t, "call_1", tu["id"])
	tr := arrOf(t, msgs[1].(map[string]any), "content")[0].(map[string]any)
	require.Equal(t, "call_1", tr["tool_use_id"])
}

func TestAPIAlignAssistantStringContent(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"assistant","content":"hello"}]}`)
	out, err := ConvertRequest(body, domain.ProtocolConvertMessToResp)
	require.NoError(t, err)
	input := arrOf(t, obj(t, out), "input")
	require.Len(t, input, 1)
	part := arrOf(t, input[0].(map[string]any), "content")[0].(map[string]any)
	require.Equal(t, "output_text", part["type"])
	require.Equal(t, "hello", part["text"])

	empty, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"assistant","content":""}]}`), domain.ProtocolConvertMessToResp)
	require.NoError(t, err)
	require.Empty(t, arrOf(t, obj(t, empty), "input"))
}

// TestAPIAlignFCOutputInputText function_call_output 的数组 output 里有文本 →
// 文本被搬进 tool_result.content；但**孤儿** tool_result（没有对应 function_call）
// 按 J11 丢弃，故必须与 function_call 一起给。
func TestAPIAlignFCOutputInputText(t *testing.T) {
	body := []byte(`{"model":"m","input":[
		{"type":"function_call","call_id":"call_1","name":"f","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_text","text":"sunny"}]}
	]}`)
	out, err := ConvertRequest(body, domain.ProtocolConvertRespToMess)
	require.NoError(t, err)
	msgs := arrOf(t, obj(t, out), "messages")
	require.Len(t, msgs, 2)
	tr := arrOf(t, msgs[1].(map[string]any), "content")[0].(map[string]any)
	require.Equal(t, "sunny", tr["content"])

	// 孤儿形态（无 function_call）→ 整块不存在（§3.3 不变量 1）
	orphan := []byte(`{"model":"m","input":[
		{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_text","text":"sunny"}]}
	]}`)
	out, err = ConvertRequest(orphan, domain.ProtocolConvertRespToMess)
	require.NoError(t, err)
	require.Empty(t, arrOf(t, obj(t, out), "messages"), "孤儿 tool_result 必须丢弃")
}

func TestAPIAlignDefaultMaxTokens(t *testing.T) {
	chat, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`), domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	require.Equal(t, float64(4096), obj(t, chat)["max_tokens"])
	resp, err := ConvertRequest([]byte(`{"model":"m","input":"hi"}`), domain.ProtocolConvertRespToMess)
	require.NoError(t, err)
	require.Equal(t, float64(4096), obj(t, resp)["max_tokens"])
	given, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_completion_tokens":300}`), domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	require.Equal(t, float64(300), obj(t, given)["max_tokens"])
}

func TestAPIAlignIncompleteReason(t *testing.T) {
	body := func(reason string) []byte {
		return []byte(`{"id":"rsp_1","status":"incomplete","incomplete_details":{"reason":"` + reason + `"},"model":"m","output":[{"type":"function_call","call_id":"call_1","name":"f","arguments":"{}"}]}`)
	}
	chat, err := ConvertResponse(body("content_filter"), domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	require.Equal(t, "content_filter", arrOf(t, obj(t, chat), "choices")[0].(map[string]any)["finish_reason"])
	mess, err := ConvertResponse(body("content_filter"), domain.ProtocolConvertMessToResp)
	require.NoError(t, err)
	require.Equal(t, "refusal", obj(t, mess)["stop_reason"])

	chat, err = ConvertResponse(body("max_output_tokens"), domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	require.Equal(t, "length", arrOf(t, obj(t, chat), "choices")[0].(map[string]any)["finish_reason"])
	mess, err = ConvertResponse(body("max_output_tokens"), domain.ProtocolConvertMessToResp)
	require.NoError(t, err)
	require.Equal(t, "max_tokens", obj(t, mess)["stop_reason"])
}

func TestAPIAlignMessStopReason(t *testing.T) {
	for _, tc := range []struct{ stop, finish string }{
		{"refusal", "content_filter"},
		{"model_context_window_exceeded", "length"},
		{"pause_turn", "stop"},
		{"end_turn", "stop"},
	} {
		body := []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"x"}],"stop_reason":"` + tc.stop + `","usage":{"input_tokens":1,"output_tokens":1}}`)
		out, err := ConvertResponse(body, domain.ProtocolConvertChatToMess)
		require.NoError(t, err)
		require.Equal(t, tc.finish, arrOf(t, obj(t, out), "choices")[0].(map[string]any)["finish_reason"], tc.stop)
	}
}

func TestAPIAlignUsage(t *testing.T) {
	mess := []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"x"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":2,"cache_read_input_tokens":3}}`)
	chat, err := ConvertResponse(mess, domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	u := obj(t, chat)["usage"].(map[string]any)
	require.Equal(t, float64(15), u["prompt_tokens"])
	require.Equal(t, float64(3), u["prompt_tokens_details"].(map[string]any)["cached_tokens"])
	require.Equal(t, float64(2), u["prompt_tokens_details"].(map[string]any)["cache_write_tokens"], "cache_creation → prompt_tokens_details.cache_write_tokens")

	resp, err := ConvertResponse(mess, domain.ProtocolConvertRespToMess)
	require.NoError(t, err)
	u = obj(t, resp)["usage"].(map[string]any)
	require.Equal(t, float64(15), u["input_tokens"])
	require.Equal(t, float64(3), u["input_tokens_details"].(map[string]any)["cached_tokens"])
	require.Equal(t, float64(2), u["input_tokens_details"].(map[string]any)["cache_write_tokens"], "cache_creation → input_tokens_details.cache_write_tokens")

	fromResp := []byte(`{"id":"rsp_1","status":"completed","model":"m","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"x"}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15,"input_tokens_details":{"cached_tokens":3,"cache_write_tokens":4}}}`)
	messOut, err := ConvertResponse(fromResp, domain.ProtocolConvertMessToResp)
	require.NoError(t, err)
	mu := obj(t, messOut)["usage"].(map[string]any)
	require.Equal(t, float64(3), mu["input_tokens"], "anthropic 净额 = resp gross input 10 − cached 3 − cache_write 4（P0-1 修复）")
	require.Equal(t, float64(3), mu["cache_read_input_tokens"])
	require.Equal(t, float64(4), mu["cache_creation_input_tokens"], "cache_write_tokens → cache_creation_input_tokens")
}

// TestAPIAlignUsageRespMessRoundTrip 口径守恒/幂等（P0-1 回归）：resp(gross) →
// mess(net) → resp(gross) 的 input_tokens 必须还原（10 → 3 → 10），不得膨胀。
func TestAPIAlignUsageRespMessRoundTrip(t *testing.T) {
	resp := []byte(`{"id":"rsp_1","status":"completed","model":"m","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"x"}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15,"input_tokens_details":{"cached_tokens":3,"cache_write_tokens":4}}}`)

	mess, err := ConvertResponse(resp, domain.ProtocolConvertMessToResp)
	require.NoError(t, err)
	mu := obj(t, mess)["usage"].(map[string]any)
	require.Equal(t, float64(3), mu["input_tokens"], "resp→mess：net = gross 10 − cache_read 3 − cache_write 4")
	require.Equal(t, float64(3), mu["cache_read_input_tokens"])
	require.Equal(t, float64(4), mu["cache_creation_input_tokens"])

	back, err := ConvertResponse(mess, domain.ProtocolConvertRespToMess)
	require.NoError(t, err)
	ru := obj(t, back)["usage"].(map[string]any)
	require.Equal(t, float64(10), ru["input_tokens"], "mess→resp：gross 重建守恒（3 + 3 + 4）")
	require.Equal(t, float64(5), ru["output_tokens"])
	require.Equal(t, float64(3), ru["input_tokens_details"].(map[string]any)["cached_tokens"])
	require.Equal(t, float64(4), ru["input_tokens_details"].(map[string]any)["cache_write_tokens"])

	mess2, err := ConvertResponse(back, domain.ProtocolConvertMessToResp)
	require.NoError(t, err)
	require.Equal(t, mu, obj(t, mess2)["usage"].(map[string]any), "往返幂等（usage 不再膨胀）")
}

func TestAPIAlignRespMessStreamIndex(t *testing.T) {
	out := mapAll(t, domain.ProtocolConvertMessToResp,
		"response.created", `{"type":"response.created","response":{"id":"rsp_1","model":"m","output":[]}}`,
		"response.output_text.delta", `{"type":"response.output_text.delta","output_index":1,"delta":"a"}`,
		"response.output_text.delta", `{"type":"response.output_text.delta","output_index":1,"delta":"b"}`,
		"response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"f","arguments":""}}`,
		"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{}"}`,
	)
	require.Contains(t, out, `"index":1,"type":"content_block_start"`)
	require.Contains(t, out, `"content_block":{"text":"","type":"text"}`)
	require.Contains(t, out, `"index":1,"type":"content_block_delta"`)
	require.Contains(t, out, `"index":0,"type":"content_block_start"`)
	require.Contains(t, out, `"content_block":{"id":"call_1"`)
	require.Contains(t, out, `"index":0,"type":"content_block_delta"`)
	require.Equal(t, 1, strings.Count(out, `"index":1,"type":"content_block_start"`), "文本块只分配一次")
	require.Equal(t, 2, strings.Count(out, `"index":1,"type":"content_block_delta"`), "后续文本 delta 沿用 index 1")
	require.Equal(t, 1, strings.Count(out, `"index":0,"type":"content_block_delta"`), "函数 delta 是 index 0")
}

func TestAPIAlignMessDeltaUsage(t *testing.T) {
	out := mapAll(t, domain.ProtocolConvertMessToResp,
		"response.created", `{"type":"response.created","response":{"id":"rsp_1","model":"m","output":[],"usage":null}}`,
		"response.completed", `{"type":"response.completed","response":{"id":"rsp_1","status":"completed","model":"m","output":[],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15,"input_tokens_details":{"cached_tokens":3,"cache_write_tokens":4}}}}`,
	)
	require.Contains(t, out, `"input_tokens":0`, "message_start 仍是 0")
	require.Contains(t, out, `"usage":{"cache_creation_input_tokens":4,"cache_read_input_tokens":3,"input_tokens":3,"output_tokens":5}`, "anthropic 净额 = gross 10 − cached 3 − cache_write 4；cache_write_tokens → cache_creation_input_tokens（P0-1）")
}

// TestCacheWriteMappingRespToChat resp → chat 缓存写入映射（input_tokens_details.
// cache_write_tokens → prompt_tokens_details.cache_write_tokens，非流式 + 流式）。
func TestCacheWriteMappingRespToChat(t *testing.T) {
	resp := []byte(`{"id":"rsp_1","status":"completed","model":"m","output":[],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15,"input_tokens_details":{"cached_tokens":3,"cache_write_tokens":4}}}`)
	out, err := ConvertResponse(resp, domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	d := obj(t, out)["usage"].(map[string]any)["prompt_tokens_details"].(map[string]any)
	require.Equal(t, float64(3), d["cached_tokens"])
	require.Equal(t, float64(4), d["cache_write_tokens"])

	streamed := mapAll(t, domain.ProtocolConvertChatToResp,
		"response.completed", `{"type":"response.completed","response":{"id":"rsp_1","status":"completed","model":"m","output":[],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15,"input_tokens_details":{"cached_tokens":3,"cache_write_tokens":4}}}}`,
	)
	require.Contains(t, streamed, `"prompt_tokens_details":{"cached_tokens":3,"cache_write_tokens":4}`)
}

func TestAPIAlignPureToolContentNull(t *testing.T) {
	out, err := ConvertResponse([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"tool_use","id":"toolu_1","name":"f","input":{}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`), domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	msg := arrOf(t, obj(t, out), "choices")[0].(map[string]any)["message"].(map[string]any)
	require.Nil(t, msg["content"])

	stream := mapAll(t, domain.ProtocolConvertChatToResp,
		"response.created", `{"type":"response.created","response":{"id":"rsp_1","model":"m","output":[]}}`,
	)
	require.Contains(t, stream, `"content":""`, "流式首块仍是空字符串")
}

func TestAPIAlignFailedFrames(t *testing.T) {
	chat := mapAll(t, domain.ProtocolConvertChatToResp,
		"response.failed", `{"type":"response.failed","response":{"status":"failed","error":{"message":"boom"}}}`,
	)
	errAt := strings.Index(chat, `data: {"error":{"message":"boom"}}`)
	doneAt := strings.Index(chat, "data: [DONE]")
	require.GreaterOrEqual(t, errAt, 0)
	require.Greater(t, doneAt, errAt)

	mess := mapAll(t, domain.ProtocolConvertMessToResp,
		"response.failed", `{"type":"response.failed","response":{"status":"failed"}}`,
	)
	require.Contains(t, mess, `event: error`)
	require.Contains(t, mess, `"message":""`)
	require.Contains(t, mess, `"type":"api_error"`)
}

func TestAPIAlignChatStreamUsageFrame(t *testing.T) {
	out := mapAll(t, domain.ProtocolConvertChatToMess,
		"message_start", `{"type":"message_start","message":{"id":"msg_1","model":"m","usage":{"input_tokens":10,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}}}`,
		"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
		"message_stop", `{"type":"message_stop"}`,
	)
	finish := strings.Index(out, `"finish_reason":"stop"`)
	usage := strings.Index(out, `"choices":[]`)
	done := strings.Index(out, "data: [DONE]")
	require.GreaterOrEqual(t, finish, 0)
	require.Greater(t, usage, finish)
	require.Greater(t, done, usage)
	require.Contains(t, out, `"prompt_tokens":15`)
	require.NotContains(t, out, `"finish_reason":"stop","index":0}],"created":0,"id":"msg_1","model":"m","object":"chat.completion.chunk","usage"`)
}

func TestAPIAlignResponseFormatAndReasoning(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],
		"response_format":{"type":"json_schema","json_schema":{"name":"ans","schema":{"type":"object"},"strict":true,"description":"d"}},
		"reasoning_effort":"low"}`)
	out, err := ConvertRequest(body, domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	m := obj(t, out)
	format := m["text"].(map[string]any)["format"].(map[string]any)
	require.Equal(t, "json_schema", format["type"])
	require.Equal(t, "ans", format["name"])
	require.Equal(t, true, format["strict"])
	require.Equal(t, "d", format["description"])
	require.Equal(t, "low", m["reasoning"].(map[string]any)["effort"])

	bad, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"turbo"}`), domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	require.NotContains(t, obj(t, bad), "reasoning")
}

func TestAPIAlignDisableParallel(t *testing.T) {
	off, err := ConvertRequest([]byte(`{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`), domain.ProtocolConvertMessToResp)
	require.NoError(t, err)
	require.Equal(t, false, obj(t, off)["parallel_tool_calls"])
	on, err := ConvertRequest([]byte(`{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"tool_choice":{"type":"any"}}`), domain.ProtocolConvertMessToResp)
	require.NoError(t, err)
	require.NotContains(t, obj(t, on), "parallel_tool_calls")
}

// TestStreamMapperDoneFinish 终止态查询与按方向补发帧（codex converted 适配层流末
// 补发用）：Done() 仅在产出终态后为真；Finish() 按方向返回与目标 mapper 自产终止
// **相同形态**的帧（MessToResp → message_delta ++ message_stop；
// ChatToResp → data: [DONE]；RespToMess → response.completed；ChatToMess 空流 → nil）。
func TestStreamMapperDoneFinish(t *testing.T) {
	// ChatToResp：初始 Done=false，Finish= data: [DONE]。
	c := NewStreamMapper(domain.ProtocolConvertChatToResp)
	require.False(t, c.Done(), "completed 前 Done=false")
	require.Equal(t, "data: [DONE]\n\n", string(c.Finish()), "chat 终止帧 = data: [DONE]")
	_, _ = c.Map("response.completed", []byte(`{"type":"response.completed","response":{"id":"r","status":"completed"}}`))
	require.True(t, c.Done(), "completed 后 Done=true")

	// MessToResp：Finish = message_delta{stop_reason:"", usage:respUsageToMess(nil)} ++ message_stop。
	m := NewStreamMapper(domain.ProtocolConvertMessToResp)
	require.False(t, m.Done())
	fin := string(m.Finish())
	require.Contains(t, fin, "event: message_delta")
	require.Contains(t, fin, "event: message_stop")
	require.Contains(t, fin, `"stop_reason":""`, "stop_reason 空（与 mess_resp.go completed 收尾镜像）")
	require.Contains(t, fin, `"input_tokens":0`, "usage = respUsageToMess(nil)")
	_, _ = m.Map("response.completed", []byte(`{"type":"response.completed","response":{"id":"r","status":"completed"}}`))
	require.True(t, m.Done())

	// RespToMess：Finish = respTerminal（client=Responses 的唯一 EOF 兜底），m.done 去重。
	r := NewStreamMapper(domain.ProtocolConvertRespToMess)
	require.False(t, r.Done())
	respFin := string(r.Finish())
	require.Contains(t, respFin, "event: response.completed", "缺 message_stop 时补 Responses 终态")
	require.True(t, r.Done(), "Finish 产出终态后 Done=true")
	require.Nil(t, r.Finish(), "恰好一次（m.done 去重）")

	// ChatToMess 未见 message_delta，不补成功终态。
	require.Nil(t, NewStreamMapper(domain.ProtocolConvertChatToMess).Finish())
}
