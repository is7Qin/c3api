// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// gemini 原生端点的上游模拟（spec gemini-native-passthrough §5.3/§5.4 的对手面）：
// `[v1beta/]models/{model}:generateContent` / `:streamGenerateContent` /
// `:countTokens`。
//
// 为什么要这个上游：gemini 客户端面的三条车道（原生直通、chat/resp/mess → gemini
// 转换、以及 S2 的 countTokens/models）都需要一个**说 gemini** 的上游来端到端跑
// 通；`/v1/chat/completions` 之类的桩回的是别的协议，只能测出"网关怎么转换"，
// 测不出"gemini 帧/用量对不对"。
//
// 与真实 API 的取舍（刻意保留的差异都写在这里）：
//   - 路径解析在本文件完成：标准库 mux 只按前缀匹配，`{model}:{action}` 的冒号不是
//     分隔符 ⇒ 注册两个前缀（`/v1beta/models/`、`/models/`，模板可能写成任意一个），
//     再按**最后一个** `:` 切动作（模型名里允许带 `:`——与官方路径语义一致）。
//   - `:streamGenerateContent` 忠实区分两种编码：`?alt=sse` ⇒ `data: <json>` 帧；
//     缺省 ⇒ 官方 **JSON 数组**（`[{...},{...}]`）。网关恒显式追加 alt=sse，但保留
//     数组形态让"上游回数组"的场景也可构造。
//   - `:countTokens` 回 `{"totalTokens": N}`（N = 请求体 4 字节/token 的确定性估算）：
//     `CountTokensResponse` 的 discovery 里没有 required，网关只承诺 totalTokens。
//   - 用量恒为 prompt 10 / candidates 20 / total 30（与 `/v1/chat/completions` 的桩
//     同一组数字，便于跨格式对账）。
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// geminiOpts 从 main 的 flags 透传下来的出流参数（与 imagesOpts 同形态）。
type geminiOpts struct {
	latency time.Duration
	chunks  int
	f429    map[string]bool
	f500    map[string]bool
	f400    map[string]bool
}

// geminiActions 三个合法的动作后缀（唯一值域；其它后缀 = 404 google 信封）。
var geminiActions = map[string]bool{
	"generateContent":       true,
	"streamGenerateContent": true,
	"countTokens":           true,
}

// geminiHandler `[v1beta/]models/{model}:{action}` 的上游实现。
func geminiHandler(w http.ResponseWriter, r *http.Request, o geminiOpts) {
	if code := failIfInjectedGemini(w, r, o.f429, o.f500, o.f400); code != 0 {
		return
	}
	model, action, ok := parseGeminiPath(r.URL.Path)
	if !ok {
		audit.add(r, nil, http.StatusNotFound)
		writeGeminiError(w, http.StatusNotFound, "not found", "NOT_FOUND")
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		audit.add(r, nil, http.StatusBadRequest)
		writeGeminiError(w, http.StatusBadRequest, "invalid JSON payload received", "INVALID_ARGUMENT")
		return
	}
	audit.add(r, body, http.StatusOK)

	switch action {
	case "countTokens":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"totalTokens": fakeGeminiTokens(body)})
		return
	case "streamGenerateContent":
		frames := make([]map[string]any, 0, o.chunks)
		for i := range o.chunks {
			frame := map[string]any{
				"candidates": []any{map[string]any{
					"content": map[string]any{"parts": []any{map[string]any{"text": "x"}}, "role": "model"},
					"index":   0,
				}},
				"modelVersion": model,
			}
			if i == o.chunks-1 {
				// 末帧带累计用量 + finishReason（gemini 的用量只在流末出现一次）。
				frame["candidates"].([]any)[0].(map[string]any)["finishReason"] = "STOP"
				frame["usageMetadata"] = geminiUsageMetadata
			}
			frames = append(frames, frame)
		}
		if strings.Contains(r.URL.RawQuery, "alt=sse") {
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			for _, frame := range frames {
				time.Sleep(o.latency)
				data, _ := json.Marshal(frame)
				fmt.Fprintf(w, "data: %s\n\n", data)
				fl.Flush()
			}
			return
		}
		// 缺省编码 = 官方 JSON 数组（网关不追加 alt=sse 时才可能落到这里）。
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(frames)
	default: // generateContent
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []any{map[string]any{
				"content":      map[string]any{"parts": []any{map[string]any{"text": "x"}}, "role": "model"},
				"finishReason": "STOP",
				"index":        0,
			}},
			"usageMetadata": geminiUsageMetadata,
			"modelVersion":  model,
			"responseId":    "resp-1",
		})
	}
}

// geminiUsageMetadata 与 chat/responses 桩同一组数字（跨格式对账）。
var geminiUsageMetadata = map[string]any{
	"promptTokenCount":     10,
	"candidatesTokenCount": 20,
	"totalTokenCount":      30,
}

// parseGeminiPath 从 `[v1beta/]models/{model}:{action}` 取（model, action）。
// 动作取**最后一个** `:` 之后的部分（模型名可含 `:`）；未知动作/空模型 ⇒ false。
func parseGeminiPath(path string) (model, action string, ok bool) {
	rest, found := strings.CutPrefix(path, "/v1beta/models/")
	if !found {
		if rest, found = strings.CutPrefix(path, "/models/"); !found {
			return "", "", false
		}
	}
	i := strings.LastIndexByte(rest, ':')
	if i <= 0 {
		return "", "", false
	}
	model, action = rest[:i], rest[i+1:]
	if !geminiActions[action] {
		return "", "", false
	}
	return model, action, true
}

// fakeGeminiTokens `:countTokens` 的确定性估算（4 字节/token，至少 1）：同一请求体
// 永远同一答案——e2e 可以对账，又不需要真分词器。
func fakeGeminiTokens(body map[string]any) int {
	raw, err := json.Marshal(body)
	if err != nil {
		return 1
	}
	if n := len(raw) / 4; n > 0 {
		return n
	}
	return 1
}

// writeGeminiError google 错误信封（与网关 gemini 面同一形状：code/message/status）。
func writeGeminiError(w http.ResponseWriter, status int, message, statusWord string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"code": status, "message": message, "status": statusWord},
	})
}

// failIfInjectedGemini gemini 面的注入写手：判据复用 `injectedStatus`（同一份
// "哪个 key 注入哪个状态"），**形状按客户端协议给 google 信封**——注入是用来模拟
// 「上游这么答」的，google 客户端解不动 OpenAI 形状的错误体，网关的 gemini 错误面
// 也会把它当不可解析的体透传（e2e 断言会落在错的形状上）。
//
// 状态词与 google 一致：429 RESOURCE_EXHAUSTED / 500 INTERNAL / 400 INVALID_ARGUMENT。
func failIfInjectedGemini(w http.ResponseWriter, r *http.Request, f429, f500, f400 map[string]bool) int {
	code := injectedStatus(r, f429, f500, f400)
	switch code {
	case 0:
		return 0
	case http.StatusTooManyRequests:
		writeGeminiError(w, code, "injected 429", "RESOURCE_EXHAUSTED")
	case http.StatusInternalServerError:
		writeGeminiError(w, code, "injected 500", "INTERNAL")
	default:
		writeGeminiError(w, code, "injected 400", "INVALID_ARGUMENT")
	}
	return code
}
