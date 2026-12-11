// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/tidwall/gjson"
)

// errGeminiRequest 客户端 Gemini 请求体的**唯一**校验哨兵（spec §4.5：请求面
// 必须拒绝未知 role / 空 contents / 空 part / 非法 systemInstruction）。
// proxy 侧对它的反应是 400 INVALID_ARGUMENT（google 信封）——与"方向未接线"
// 的 ErrUnsupportedDirection 严格区分（调用方靠 errors.Is 判定，禁止字符串匹配）。
var errGeminiRequest = errors.New("invalid gemini request")

// geminiPartKinds part 联合的合法成员（AI Studio Part 的子集；未知键一律不算
// part 内容——`{}` 与 `{"foo":1}` 都会被上游拒，故按非法处理）。
//
// thought / thoughtSignature 是"同 part 上的注解键"而不是独立 part 类型：它们
// 出现在某个内容 part 旁边时，part 本身仍是合法的（值由映射层丢弃 + 计数）。
var geminiPartKinds = [...]string{
	"text", "inlineData", "fileData", "functionCall", "functionResponse",
	"executableCode", "codeExecutionResult",
}

// validateGeminiRequest 只做**校验**，不做映射：映射值的唯一来源是
// gemini_chat_req.go 的 gjson 层（同一字段两处解码必然漂移，spec §4.5）。
//
// 拒绝清单（每条都对应一个"上游会 400 但我们能更早、更准地报"的形态）：
//   - 顶层不是 JSON 对象；
//   - contents 缺失/为空数组（Gemini 要求至少一轮对话）；
//   - contents[i] 不是对象、role 不是 user/model（缺省 = user，与官方一致）；
//   - contents[i].parts 缺失/为空数组/含空对象/含非对象/含未知 part 成员；
//   - part 内已知键的类型不符（text 必须是字符串等）；
//   - systemInstruction 不是 `{"parts":[{"text":…}]}` 形态；
//   - generationConfig / tools / safetySettings / toolConfig 的类型不符。
func validateGeminiRequest(body []byte) error {
	if !json.Valid(body) {
		return fmt.Errorf("%w: body is not valid JSON", errGeminiRequest)
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return fmt.Errorf("%w: body must be a JSON object", errGeminiRequest)
	}
	contents := root.Get("contents")
	if !contents.IsArray() || len(contents.Array()) == 0 {
		return fmt.Errorf("%w: contents must be a non-empty array", errGeminiRequest)
	}
	for i, c := range contents.Array() {
		if err := validateGeminiContent(c, i); err != nil {
			return err
		}
	}
	if si := root.Get("systemInstruction"); si.Exists() && si.Type != gjson.Null {
		if err := validateGeminiSystemInstruction(si); err != nil {
			return err
		}
	}
	if gc := root.Get("generationConfig"); gc.Exists() && gc.Type != gjson.Null {
		if err := validateGeminiGenerationConfig(gc); err != nil {
			return err
		}
	}
	for _, key := range [...]string{"tools", "safetySettings"} {
		if v := root.Get(key); v.Exists() && v.Type != gjson.Null && !v.IsArray() {
			return fmt.Errorf("%w: %s must be an array", errGeminiRequest, key)
		}
	}
	if tc := root.Get("toolConfig"); tc.Exists() && tc.Type != gjson.Null && !tc.IsObject() {
		return fmt.Errorf("%w: toolConfig must be an object", errGeminiRequest)
	}
	if cc := root.Get("cachedContent"); cc.Exists() && cc.Type != gjson.Null && cc.Type != gjson.String {
		return fmt.Errorf("%w: cachedContent must be a string", errGeminiRequest)
	}
	return nil
}

// validateGeminiContent 单轮校验（role + parts）。
func validateGeminiContent(c gjson.Result, index int) error {
	if !c.IsObject() {
		return fmt.Errorf("%w: contents[%d] must be an object", errGeminiRequest, index)
	}
	if role := c.Get("role"); role.Exists() && role.Type != gjson.Null {
		if role.Type != gjson.String || (role.Str != "user" && role.Str != "model") {
			return fmt.Errorf("%w: contents[%d].role must be \"user\" or \"model\"", errGeminiRequest, index)
		}
	}
	parts := c.Get("parts")
	if !parts.IsArray() || len(parts.Array()) == 0 {
		return fmt.Errorf("%w: contents[%d].parts must be a non-empty array", errGeminiRequest, index)
	}
	for j, p := range parts.Array() {
		if err := validateGeminiPart(p, index, j); err != nil {
			return err
		}
	}
	return nil
}

// validateGeminiPart 单个 part 的联合合法性（空对象/未知成员/类型不符）。
func validateGeminiPart(p gjson.Result, contentIndex, partIndex int) error {
	if !p.IsObject() {
		return fmt.Errorf("%w: contents[%d].parts[%d] must be an object", errGeminiRequest, contentIndex, partIndex)
	}
	known := 0
	for _, kind := range geminiPartKinds {
		v := p.Get(kind)
		if !v.Exists() || v.Type == gjson.Null {
			continue
		}
		known++
		switch kind {
		case "text":
			if v.Type != gjson.String {
				return fmt.Errorf("%w: contents[%d].parts[%d].text must be a string", errGeminiRequest, contentIndex, partIndex)
			}
		case "inlineData", "fileData", "functionCall", "functionResponse", "executableCode", "codeExecutionResult":
			if !v.IsObject() {
				return fmt.Errorf("%w: contents[%d].parts[%d].%s must be an object", errGeminiRequest, contentIndex, partIndex, kind)
			}
			if kind == "inlineData" {
				if m := v.Get("mimeType"); m.Type != gjson.String {
					return fmt.Errorf("%w: contents[%d].parts[%d].inlineData.mimeType must be a string", errGeminiRequest, contentIndex, partIndex)
				}
				if d := v.Get("data"); d.Type != gjson.String {
					return fmt.Errorf("%w: contents[%d].parts[%d].inlineData.data must be a string", errGeminiRequest, contentIndex, partIndex)
				}
			}
			if kind == "functionCall" || kind == "functionResponse" {
				if n := v.Get("name"); n.Type != gjson.String {
					return fmt.Errorf("%w: contents[%d].parts[%d].%s.name must be a string", errGeminiRequest, contentIndex, partIndex, kind)
				}
			}
		}
	}
	if known == 0 {
		// 空对象（或只有未知键）：上游对 `{}` part 直接 400，本地提前拒。
		return fmt.Errorf("%w: contents[%d].parts[%d] is empty (no known part member)", errGeminiRequest, contentIndex, partIndex)
	}
	return nil
}

// validateGeminiSystemInstruction systemInstruction 是 **Content 对象**
// （`{"parts":[{"text":…}]}`），不是 message：形态错时上游报的错很难定位。
func validateGeminiSystemInstruction(si gjson.Result) error {
	if !si.IsObject() {
		return fmt.Errorf("%w: systemInstruction must be an object", errGeminiRequest)
	}
	parts := si.Get("parts")
	if !parts.IsArray() || len(parts.Array()) == 0 {
		return fmt.Errorf("%w: systemInstruction.parts must be a non-empty array", errGeminiRequest)
	}
	for j, p := range parts.Array() {
		if !p.IsObject() {
			return fmt.Errorf("%w: systemInstruction.parts[%d] must be an object", errGeminiRequest, j)
		}
		if t := p.Get("text"); t.Type != gjson.String {
			return fmt.Errorf("%w: systemInstruction.parts[%d].text must be a string", errGeminiRequest, j)
		}
	}
	return nil
}

// validateGeminiGenerationConfig 采样/上限/结构化输出/思考四组字段的类型门
// （类型错在 chat 侧会变成"上游把 42 当 temperature"的静默错配）。
func validateGeminiGenerationConfig(gc gjson.Result) error {
	if !gc.IsObject() {
		return fmt.Errorf("%w: generationConfig must be an object", errGeminiRequest)
	}
	for _, key := range [...]string{"temperature", "topP", "topK", "maxOutputTokens", "candidateCount", "seed", "presencePenalty", "frequencyPenalty"} {
		if v := gc.Get(key); v.Exists() && v.Type != gjson.Null && v.Type != gjson.Number {
			return fmt.Errorf("%w: generationConfig.%s must be a number", errGeminiRequest, key)
		}
	}
	if v := gc.Get("responseMimeType"); v.Exists() && v.Type != gjson.Null && v.Type != gjson.String {
		return fmt.Errorf("%w: generationConfig.responseMimeType must be a string", errGeminiRequest)
	}
	if v := gc.Get("responseSchema"); v.Exists() && v.Type != gjson.Null && !v.IsObject() {
		return fmt.Errorf("%w: generationConfig.responseSchema must be an object", errGeminiRequest)
	}
	if v := gc.Get("stopSequences"); v.Exists() && v.Type != gjson.Null {
		if !v.IsArray() {
			return fmt.Errorf("%w: generationConfig.stopSequences must be an array", errGeminiRequest)
		}
		for _, s := range v.Array() {
			if s.Type != gjson.String {
				return fmt.Errorf("%w: generationConfig.stopSequences must contain strings", errGeminiRequest)
			}
		}
	}
	if v := gc.Get("thinkingConfig"); v.Exists() && v.Type != gjson.Null {
		if !v.IsObject() {
			return fmt.Errorf("%w: generationConfig.thinkingConfig must be an object", errGeminiRequest)
		}
		if b := v.Get("thinkingBudget"); b.Exists() && b.Type != gjson.Null && b.Type != gjson.Number {
			return fmt.Errorf("%w: generationConfig.thinkingConfig.thinkingBudget must be a number", errGeminiRequest)
		}
		if b := v.Get("includeThoughts"); b.Exists() && b.Type != gjson.Null && b.Type != gjson.True && b.Type != gjson.False {
			return fmt.Errorf("%w: generationConfig.thinkingConfig.includeThoughts must be a boolean", errGeminiRequest)
		}
	}
	return nil
}
