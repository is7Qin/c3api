// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// 提取单测用真实上游 JSON 构造（不得用结构体 marshal 自证——
// RawJSON 路径必须经过 SDK UnmarshalJSON 才能得到原始字节）。

// —— chat 流式 usage 帧（顶层 usage.*；cached_tokens / cache_write_tokens
// 嵌套于 prompt_tokens_details） ——

func TestChatStreamUsage(t *testing.T) {
	frame := []byte(`{"id":"x","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30,"prompt_tokens_details":{"cached_tokens":5,"cache_write_tokens":3}}}`)
	u, ok := chatStreamUsage(frame)
	require.True(t, ok, "usage 存在 → ok")
	require.Equal(t, int64(2), u.it, "可计费输入 = prompt − cached − cache_write（P0-2）")
	require.Equal(t, int64(20), u.ot)
	require.Equal(t, int64(5), u.cr, "prompt_tokens_details.cached_tokens 直读")
	require.Equal(t, int64(3), u.cc, "prompt_tokens_details.cache_write_tokens")

	// 空对象 usage 仍存在（字段缺失 → 0，不阻塞采集）
	u, ok = chatStreamUsage([]byte(`{"usage":{}}`))
	require.True(t, ok)
	require.Zero(t, u.cr)
	require.Zero(t, u.cc)
	// 缺失 / 显式 null → ok=false（调用方不更新——null 帧不得清零）
	_, ok = chatStreamUsage([]byte(`{"id":"x"}`))
	require.False(t, ok)
	_, ok = chatStreamUsage([]byte(`{"usage":null}`))
	require.False(t, ok, "显式 null → 不存在")
	u, ok = chatStreamUsage([]byte(`{"usage":{"prompt_tokens_details":{"cached_tokens":null}}}`))
	require.True(t, ok)
	require.Zero(t, u.cr, "显式 null 与缺失等价")
	require.Zero(t, u.cc)

	// 预筛误命中帧（合法 JSON 内容文本转义后不可能含裸 "usage" 子串；真实
	// 误命中面 = 值字面恰为 "usage" 的字段）→ needle 命中回退全量扫描 →
	// 存在性判定兜底 ok=false 不误更新
	_, ok = chatStreamUsage([]byte(`{"model":"usage","choices":[{"delta":{"content":"hi"}}]}`))
	require.False(t, ok)
	_, ok = chatStreamUsage([]byte(`{"id":"x","usage_hint":{"v":1}}`))
	require.False(t, ok, "嵌套同名键帧同样回退安全")
}

// —— chat 非流式（SDK UnmarshalJSON → PromptTokensDetails 直读 + RawJSON gjson） ——

func TestChatUsageFromResponse(t *testing.T) {
	raw := []byte(`{"id":"x","object":"chat.completion","model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30,"prompt_tokens_details":{"cached_tokens":5,"cache_write_tokens":3}}}`)
	pt, ct, cr, cc := chatUsageFromResponse(raw)
	require.Equal(t, int64(2), pt, "可计费输入 = prompt − cached − cache_write（P0-2）")
	require.Equal(t, int64(20), ct)
	require.Equal(t, int64(5), cr, "prompt_tokens_details.cached_tokens")
	require.Equal(t, int64(3), cc, "prompt_tokens_details.cache_write_tokens")

	// 无 cache 字段 → 0
	plain := []byte(`{"id":"x","object":"chat.completion","model":"m","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`)
	_, _, cr, cc = chatUsageFromResponse(plain)
	require.Zero(t, cr)
	require.Zero(t, cc)

	// usage 缺失 / 显式 null → 全 0（不 panic、不误计费）
	pt, ct, cr, cc = chatUsageFromResponse([]byte(`{"id":"x","choices":[]}`))
	require.Zero(t, pt+ct+cr+cc)
	pt, ct, cr, cc = chatUsageFromResponse([]byte(`{"id":"x","usage":null}`))
	require.Zero(t, pt+ct+cr+cc)
}

// —— Anthropic 流式（message.usage.* 前缀） ——

// 矩阵 #1 #4 #8 start 帧定位/计数域/空对象（矩阵见
// usage_extract_perf_matrix_test.go；本用例是旧入口的迁移断言）。
func TestAnthropicStreamUsage(t *testing.T) {
	// §PERF6.1 #1 #4 #8
	start := []byte(`{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":7,"cache_creation_input_tokens":3}}}`)
	f, ok := scanAnthropicUsageFrame(start, true)
	require.True(t, ok)
	require.Equal(t, int64(10), f.it)
	require.Equal(t, int64(7), f.cr, "message.usage.cache_read_input_tokens")
	require.Equal(t, int64(3), f.cc, "message.usage.cache_creation_input_tokens")
	require.True(t, f.ccSet)
	require.Equal(t, int64(0), f.ot, "start 车道不取 ot（ot 只来自 message_delta）")

	delta := []byte(`{"type":"message_delta","usage":{"output_tokens":20}}`)
	fd, ok := scanAnthropicUsageFrame(delta, false)
	require.True(t, ok)
	require.Equal(t, int64(20), fd.ot)

	// 缺 cache 字段 → 0
	f, ok = scanAnthropicUsageFrame([]byte(`{"type":"message_start","message":{"usage":{"input_tokens":1}}}`), true)
	require.True(t, ok)
	require.Zero(t, f.cr)
	require.Zero(t, f.cc)
	// 无 message.usage / 显式 null → ok=false
	_, ok = scanAnthropicUsageFrame([]byte(`{"type":"message_start"}`), true)
	require.False(t, ok)
	_, ok = scanAnthropicUsageFrame([]byte(`{"type":"message_start","message":{"usage":null}}`), true)
	require.False(t, ok, "显式 null → 不存在")
	// message 值非对象 → false
	for _, frame := range []string{
		`{"type":"message_start","message":[]}`,
		`{"type":"message_start","message":"x"}`,
		`{"type":"message_start","message":{}}`,
	} {
		_, ok = scanAnthropicUsageFrame([]byte(frame), true)
		require.Falsef(t, ok, "message 无 usage 对象 → false: %s", frame)
	}
	// usage 对象未闭合（帧截断）→ ok=false 且全 0
	truncated := []byte(`{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":7`)
	f, ok = scanAnthropicUsageFrame(truncated, true)
	require.False(t, ok, "usage 值未闭合 → ok=false 全 0")
	require.Zero(t, f.it+f.cr+f.cc+f.ot)
	// usage 值为数字字面量 → false（非对象/数组）
	_, ok = scanAnthropicUsageFrame([]byte(`{"type":"message_start","message":{"usage":7}}`), true)
	require.False(t, ok)
}

// —— Anthropic 非流式（单遍扫描 → usageTuple） ——

func TestAnthropicUsageFromResponse(t *testing.T) {
	raw := []byte(`{"id":"x","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":7,"cache_creation_input_tokens":3}}`)
	u := anthropicUsageFromResponse(raw)
	require.Equal(t, int64(10), u.it)
	require.Equal(t, int64(20), u.ot)
	require.Equal(t, int64(7), u.cr)
	require.Equal(t, int64(3), u.cc)
	require.Zero(t, u.cc1h, "无 cache_creation 明细 → 1h 分量 0")

	// usage 缺失 / null → 全 0
	u = anthropicUsageFromResponse([]byte(`{"id":"x","content":[]}`))
	require.Zero(t, u.it+u.ot+u.cr+u.cc+u.cc1h)
	require.Zero(t, u.tools.Total())
	u = anthropicUsageFromResponse([]byte(`{"id":"x","usage":null}`))
	require.Zero(t, u.it+u.ot+u.cr+u.cc+u.cc1h)
}

// —— Responses 流式（response.usage.* 前缀） ——

func TestResponsesStreamUsage(t *testing.T) {
	completed := []byte(`{"type":"response.completed","response":{"id":"r","model":"m","usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":5}},"output":[]}}`)
	u, ok := responsesCompletedUsage(completed)
	require.True(t, ok)
	require.Equal(t, int64(5), u.it, "可计费输入 = input − cached（spec 2026-08-25）")
	require.Equal(t, int64(20), u.ot)
	require.Equal(t, int64(5), u.cr, "response.usage.input_tokens_details.cached_tokens")
	require.Zero(t, u.cc, "无 cache_write_tokens → 0")

	// 无 response / 无 usage / 显式 null → ok=false
	_, ok = responsesCompletedUsage([]byte(`{"type":"response.completed"}`))
	require.False(t, ok)
	_, ok = responsesCompletedUsage([]byte(`{"type":"response.completed","response":{"id":"r"}}`))
	require.False(t, ok, "completed 帧但 usage 缺失（error 终态形状）")
	_, ok = responsesCompletedUsage([]byte(`{"type":"response.completed","response":{"usage":null}}`))
	require.False(t, ok, "显式 null → 不存在")
}

// —— codex 合成体顶层 usage（SDK 把 response.usage 提升到合成体） ——

func TestResponsesBodyUsage(t *testing.T) {
	composite := []byte(`{"id":"resp_001","object":"response","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":4}}}`)
	u, ok := responsesBodyUsage(composite)
	require.True(t, ok)
	require.Equal(t, int64(4), u.it, "可计费输入 = input 10 − cached 2 − cache_write 4（P0-2）")
	require.Equal(t, int64(20), u.ot)
	require.Equal(t, int64(2), u.cr, "usage.input_tokens_details.cached_tokens")
	require.Equal(t, int64(4), u.cc, "input_tokens_details.cache_write_tokens")

	// 缺失 → ok=false；空对象仍存在；显式 null 字段 → 0（不阻塞采集）
	_, ok = responsesBodyUsage([]byte(`{"id":"x"}`))
	require.False(t, ok, "usage 缺失 → ok=false")
	u, ok = responsesBodyUsage([]byte(`{"usage":{}}`))
	require.True(t, ok)
	require.Zero(t, u.cr)
	require.Zero(t, u.cc)
	u, ok = responsesBodyUsage([]byte(`{"usage":{"input_tokens_details":{"cached_tokens":null}}}`))
	require.True(t, ok)
	require.Zero(t, u.cr, "显式 null 与缺失等价")
}

// responsesTerminalUsage 用裸 data 对照 completed / incomplete 的用量提取；
// 不含 failed，response.usage 缺失或为 null 时返回 false。
func responsesTerminalUsage(data []byte) (usageTuple, bool) {
	if !classifyResponsesData(data).usageTerminal() {
		return usageTuple{}, false
	}
	return responsesCompletedUsage(data)
}

func TestResponsesTerminalUsage(t *testing.T) {
	completed := []byte(`{"type":"response.completed","response":{"id":"r","object":"response","status":"completed","usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":4}}}}`)
	u, ok := responsesTerminalUsage(completed)
	require.True(t, ok, "completed 帧命中")
	require.Equal(t, int64(4), u.it, "可计费输入 = input 10 − cached 2 − cache_write 4（P0-2）")
	require.Equal(t, int64(20), u.ot)
	require.Equal(t, int64(2), u.cr)
	require.Equal(t, int64(4), u.cc)

	// **incomplete 同样命中**（S2 的核心修复）：截断轮（max_output_tokens /
	// content_filter）的 usage 是那一轮唯一的用量，漏取等于计 0。
	incomplete := []byte(`{"type":"response.incomplete","response":{"id":"r","object":"response","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10,"input_tokens_details":{"cached_tokens":1}}}}`)
	u, ok = responsesTerminalUsage(incomplete)
	require.True(t, ok, "incomplete 帧必须命中（否则整轮计 0）")
	require.Equal(t, int64(6), u.it)
	require.Equal(t, int64(3), u.ot)
	require.Equal(t, int64(1), u.cr)

	_, ok = responsesTerminalUsage([]byte(`{"type":"response.failed","response":{"id":"r","status":"failed","error":{"code":"server_error","message":"boom"},"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}}`))
	require.False(t, ok, "不得采样 failed 帧里的 response.usage")

	messageFrame := []byte(`{"type":"message","content":[{"type":"output_text","text":"say {\"type\":\"response.completed\"} please"}]}`)
	_, ok = responsesTerminalUsage(messageFrame)
	require.False(t, ok, "正文提及 response.completed 的消息帧没有用量")

	// 非 JSON 行 / 未知类型 → 不命中
	_, ok = responsesTerminalUsage([]byte(`this is not json`))
	require.False(t, ok)
	_, ok = responsesTerminalUsage([]byte(`{"type":"response.output_item.done","item":{"id":"m"}}`))
	require.False(t, ok)

	// 终态帧但 usage 缺失 → ok=false（不阻塞采集；调用方保留此前值）
	_, ok = responsesTerminalUsage([]byte(`{"type":"response.completed","response":{"id":"r"}}`))
	require.False(t, ok, "type 命中但 usage 缺失 → ok=false（统一 missing 语义）")
	_, ok = responsesTerminalUsage([]byte(`{"type":"response.incomplete","response":{"id":"r","incomplete_details":{"reason":"max_output_tokens"}}}`))
	require.False(t, ok, "incomplete 无 usage 同口径")

	// 用量只在 response.usage。顶层 usage 不是当前事件契约（response.usage 缺失 → ok=false）。
	u, ok = responsesTerminalUsage([]byte(`{"type":"response.completed","response":{"id":"r"},"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}`))
	require.False(t, ok)
	require.Zero(t, u.it, "不读顶层 usage")
	require.Zero(t, u.ot)
	require.Zero(t, u.it+u.cr+u.cc+u.ot, "无任何分量（total 由 buildLog 合成）")
}

// —— 双实现对照（改造前 gjson 版本保留为测试内对照——语义等价
// 验证） ——

// 对照实现 = 改造前生产代码原样（gjson 多遍扫描）+ deductCacheTokens 归一镜像
// （spec 2026-08-25：生产出口已施加归一，对照必须同语义——否则等价性断言失去
// 意义）+ 缓存分量 clampCacheCount 归一镜像（spec 2026-12-07-stats-cache-backlog：钳在
// 解析处、即本函数的读数处，对照不加钳就会与生产语义分叉）；ok = usage 存在性
// 判定（与原调用方 Type == gjson.JSON 前置检查同构：缺失/显式 null → Type Null
// → false）。对照仅存在于测试（生产热路径已全量迁移 scanKeyValue 族）。

func chatStreamUsageRef(data []byte) (usageTuple, bool) {
	t := usageTuple{
		it: gjson.GetBytes(data, "usage.prompt_tokens").Int(),
		ot: gjson.GetBytes(data, "usage.completion_tokens").Int(),
		cr: clampCacheCount(gjson.GetBytes(data, "usage.prompt_tokens_details.cached_tokens").Int()),
		cc: clampCacheCount(gjson.GetBytes(data, "usage.prompt_tokens_details.cache_write_tokens").Int()),
	}
	t.it = deductCacheTokens(t.it, t.cr, t.cc)
	return t, gjson.GetBytes(data, "usage").Type == gjson.JSON
}

func responsesCompletedUsageRef(data []byte) (usageTuple, bool) {
	t := usageTuple{
		it: gjson.GetBytes(data, "response.usage.input_tokens").Int(),
		ot: gjson.GetBytes(data, "response.usage.output_tokens").Int(),
		cr: clampCacheCount(gjson.GetBytes(data, "response.usage.input_tokens_details.cached_tokens").Int()),
		cc: clampCacheCount(gjson.GetBytes(data, "response.usage.input_tokens_details.cache_write_tokens").Int()),
	}
	t.it = deductCacheTokens(t.it, t.cr, t.cc)
	return t, gjson.GetBytes(data, "response.usage").Type == gjson.JSON
}

func responsesBodyUsageRef(data []byte) (usageTuple, bool) {
	t := usageTuple{
		it: gjson.GetBytes(data, "usage.input_tokens").Int(),
		ot: gjson.GetBytes(data, "usage.output_tokens").Int(),
		cr: clampCacheCount(gjson.GetBytes(data, "usage.input_tokens_details.cached_tokens").Int()),
		cc: clampCacheCount(gjson.GetBytes(data, "usage.input_tokens_details.cache_write_tokens").Int()),
	}
	t.it = deductCacheTokens(t.it, t.cr, t.cc)
	return t, gjson.GetBytes(data, "usage").Type == gjson.JSON
}

// responsesTerminalUsageRef 对照实现（gjson，**自带字面量**、不复用生产的终态
// 谓词）：终态 = response.completed 或 response.incomplete（S2），failed 不算。
func responsesTerminalUsageRef(data []byte) (usageTuple, bool) {
	switch gjson.GetBytes(data, "type").String() {
	case "response.completed", "response.incomplete":
	default:
		return usageTuple{}, false
	}
	// type 命中后沿用 usage 存在性判定：缺失/显式 null → ok=false（统一 missing
	// 语义，与生产实现一致）。
	return responsesCompletedUsageRef(data)
}

// TestUsageExtractEquivalence 语义等价双实现对照：真实上游形态用例 + 病态
// 用例（显式 null / 缺失字段 / 字符串数字 / 嵌套同名键 / 键名前缀干扰 /
// cache_write_tokens 单字段）全跑新实现与 gjson 对照（真实 JSON 构造，非结构体
// marshal 自证），输出元组与 ok 全等。已知差异方向（float / 指数 /
// 超 int64 / 字符串 \uXXXX 数字 / bool 字面——"保守 0"）不入本表，单独断言
// （TestScanIntValuePathologicalDivergence）。
func TestUsageExtractEquivalence(t *testing.T) {
	chatFrames := []string{
		`{"id":"x","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30,"prompt_tokens_details":{"cached_tokens":5,"cache_write_tokens":4}}}`,
		`{"id":"x","choices":[],"usage":{}}`,   // 空对象仍存在
		`{"id":"x","choices":[]}`,              // usage 缺失
		`{"id":"x","choices":[],"usage":null}`, // 显式 null
		`{"id":"x","choices":[],"usage":[]}`,   // usage 为数组（gjson JSON Type 含数组）
		`{"id":"x","choices":[],"usage":{"prompt_tokens":null,"completion_tokens":null,"total_tokens":null,"prompt_tokens_details":{"cached_tokens":null}}}`,
		`{"id":"x","choices":[],"usage":{"prompt_tokens":"10","completion_tokens":"20","total_tokens":"30"}}`,                                                       // 字符串数字
		`{"id":"x","choices":[],"usage":{"prompt_tokens":-5,"completion_tokens":0,"total_tokens":-5}}`,                                                              // 负数
		`{"id":"x","choices":[],"usage":{"prompt_tokens":9223372036854775807,"completion_tokens":1,"total_tokens":9223372036854775807}}`,                            // int64 边界
		`{"id":"x","choices":[],"usage":{"prompt_tokens_extra":5,"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`,                                        // 键名前缀干扰
		`{"id":"x","choices":[],"usage":{"prompt_tokens":7,"prompt_tokens_details":{"prompt_tokens":99,"cached_tokens":5},"completion_tokens":2,"total_tokens":9}}`, // 嵌套同名键（子区间内不误定位）
		`{"id":"x","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3,"prompt_tokens_details":{"cache_write_tokens":2}}}`,               // prompt_tokens_details 仅 cache_write_tokens
		`{"id":"x","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3,"prompt_tokens_details":{}}}`,
		`{"id":"x","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30,"prompt_tokens_details":{"cached_tokens":-3,"cache_write_tokens":-9}}}`, // 负缓存分量（解析处归一为 0）
	}
	for _, f := range chatFrames {
		got, ok := chatStreamUsage([]byte(f))
		want, wantOK := chatStreamUsageRef([]byte(f))
		require.Equalf(t, want, got, "chat 帧: %s", f)
		require.Equalf(t, wantOK, ok, "chat ok 帧: %s", f)
		// 预筛超集属性（核心论证钉住）：ok=true 帧必含 "usage" 子串——
		// bytes.Contains 预筛永不漏真命中帧（scanKeyValue 先剥引号取键再
		// 比较裸键，故键存在时原始字节必含引号形态 needle）
		if wantOK {
			require.Truef(t, bytes.Contains([]byte(f), []byte(`"usage"`)), "真命中帧必含 needle: %s", f)
		}
	}

	// Anthropic 的旧 gjson 对照（anthropicStartUsageRef / anthropicDeltaOutputRef）
	// 已随非流式 gjson 路径一并删除：Anthropic 两车道的接受域由 spec
	// 2026-12-03-cache-ttl-perf §4.6 表 + 一次性 oracle 差分裁决，不再保留双实现。

	responsesFrames := []string{
		`{"type":"response.completed","response":{"id":"r","model":"m","usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":5}},"output":[]}}`,
		`{"type":"response.completed","response":{"id":"r","usage":{}}}`,
		`{"type":"response.completed","response":{"id":"r"}}`, // error 终态形状（无 usage）
		`{"type":"response.completed","response":{"id":"r","usage":null}}`,
		`{"type":"response.completed"}`,
		`{"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":5,"cache_write_tokens":1}}}}`,
		`{"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":-3,"cache_write_tokens":-9}}}}`,
	}
	for _, f := range responsesFrames {
		got, ok := responsesCompletedUsage([]byte(f))
		want, wantOK := responsesCompletedUsageRef([]byte(f))
		require.Equalf(t, want, got, "responses completed 帧: %s", f)
		require.Equalf(t, wantOK, ok, "responses completed ok 帧: %s", f)
	}

	bodyFrames := []string{
		`{"id":"resp_001","object":"response","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":4}}}`,
		`{"id":"x"}`,
		`{"id":"x","usage":null}`,
		`{"usage":{}}`,
	}
	for _, f := range bodyFrames {
		got, ok := responsesBodyUsage([]byte(f))
		want, wantOK := responsesBodyUsageRef([]byte(f))
		require.Equalf(t, want, got, "合成体 usage 帧: %s", f)
		require.Equalf(t, wantOK, ok, "合成体 usage ok 帧: %s", f)
	}

	terminalFrames := []string{
		`{"type":"response.completed","response":{"id":"r","object":"response","status":"completed","usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":4}}}}`,
		`{"type":"response.completed","response":{"id":"r"}}`,
		`{"type":"response.completed","response":{"id":"r","usage":null}}`,
		// 终态第二值（S2）：两实现必须同口径命中。
		`{"type":"response.incomplete","response":{"id":"r","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}}`,
		`{"type":"response.incomplete","response":{"id":"r"}}`,
		// 非终态（failed 带 usage 也不计）：两实现必须同口径不命中。
		`{"type":"response.failed","response":{"id":"r","status":"failed","usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}}`,
		`{"type":"message","content":[{"type":"output_text","text":"say {\"type\":\"response.completed\"} please"}]}`,
		`this is not json`,
	}
	for _, f := range terminalFrames {
		sgot, sok := responsesTerminalUsage([]byte(f))
		swant, swantOK := responsesTerminalUsageRef([]byte(f))
		require.Equalf(t, swant, sgot, "终端 usage 帧: %s", f)
		require.Equalf(t, swantOK, sok, "终端 usage ok 帧: %s", f)
	}
}

// TestScanIntValuePathologicalDivergence 病态输入差异（差异方向已注释标注于
// scanIntValueOK——本实现一律"保守 0"，不做双实现相等断言）：旧 gjson 非流式
// 路径对 float/指数/超 int64/转义串/bool 有截断或 unescape 行为，本接受域一律
// 不可解析（spec §4.6 表）。
//   - float 字面：旧 gjson safeInt 截断取整（12.5 → 12）
//   - 指数 1e3：旧 gjson parseInt 取前导数字（1）
//   - 超 int64：旧 gjson parseInt 无溢出检查回绕
//   - 字符串数字含 \uXXXX 转义：旧 gjson 值 unescape 后解析（"123" → 123）
//   - bool 字面：旧 gjson true → 1 / false → 0
//
// 相等面边界同时钉住（负数 / int64 极值 / 纯字符串数字 / `+3`）。
func TestScanIntValuePathologicalDivergence(t *testing.T) {
	for _, bad := range []string{`12.5`, `1e3`, `18446744073709551616`, `true`} {
		v, ok := scanIntValueOK([]byte(bad))
		require.False(t, ok, "病态值 %s 不可解析", bad)
		require.Zero(t, v)
	}
	v, ok := scanIntValueOK([]byte("\"1\\u0032\\u0033\""))
	require.False(t, ok, "字符串 \\uXXXX 数字不可解析")
	require.Zero(t, v)
	v, ok = scanIntValueOK([]byte(`null`))
	require.False(t, ok, "null 不可解析")
	require.Zero(t, v)
	v, ok = scanIntValueOK(nil)
	require.False(t, ok, "空区间不可解析")
	require.Zero(t, v)

	v, ok = scanIntValueOK([]byte(`9223372036854775807`))
	require.True(t, ok)
	require.Equal(t, int64(math.MaxInt64), v, "int64 上界")
	v, ok = scanIntValueOK([]byte(`-9223372036854775808`))
	require.True(t, ok)
	require.Equal(t, int64(math.MinInt64), v, "int64 下界")
	v, ok = scanIntValueOK([]byte(`"123"`))
	require.True(t, ok)
	require.Equal(t, int64(123), v, "字符串数字")
	v, ok = scanIntValueOK([]byte(`-5`))
	require.True(t, ok)
	require.Equal(t, int64(-5), v, "负数")
	v, ok = scanIntValueOK([]byte(`+3`))
	require.True(t, ok, "+3 也是合法十进制整数（ParseInt 前导符号）")
	require.Equal(t, int64(3), v)
}

// TestUsageExtractZeroAlloc 零分配断言（对齐 respImageCount 先例——gjson
// GetBytes 物化 Raw 字符串分配；scanKeyValue 族纯切片零分配）：A 项全部函数
// 命中/未命中路径均钉 AllocsPerRun == 0。
func TestUsageExtractZeroAlloc(t *testing.T) {
	chat := []byte(`{"id":"x","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30,"prompt_tokens_details":{"cached_tokens":5,"cache_write_tokens":4}}}`)
	anthropic := []byte(`{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":7,"cache_creation_input_tokens":3}}}`)
	delta := []byte(`{"type":"message_delta","usage":{"output_tokens":20}}`)
	completed := []byte(`{"type":"response.completed","response":{"id":"r","model":"m","usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":5}},"output":[]}}`)
	incompleteFrame := []byte(`{"type":"response.incomplete","response":{"id":"r","model":"m","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}}`)
	body := []byte(`{"id":"resp_001","object":"response","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":4}}}`)
	miss := []byte(`{"id":"x"}`)

	require.Zero(t, testing.AllocsPerRun(100, func() { chatStreamUsage(chat) }))
	require.Zero(t, testing.AllocsPerRun(100, func() { chatStreamUsage(miss) }), "usage 缺失路径同样零分配")
	require.Zero(t, testing.AllocsPerRun(100, func() { bytes.Contains(miss, []byte(`"usage"`)) }), " 预筛 needle 零分配（inline 字面量编译器静态化）")
	// Anthropic 两条：start 帧扫描（含 merge）与 delta 帧扫描（原 anthropic 2 条）。
	require.Zero(t, testing.AllocsPerRun(100, func() {
		var st anthropicCacheState
		f, _ := scanAnthropicUsageFrame(anthropic, true)
		f.mergeCacheState(&st)
	}))
	require.Zero(t, testing.AllocsPerRun(100, func() {
		f, _ := scanAnthropicUsageFrame(delta, false)
		_ = f.ot
	}))
	require.Zero(t, testing.AllocsPerRun(100, func() { responsesCompletedUsage(completed) }))
	require.Zero(t, testing.AllocsPerRun(100, func() { responsesBodyUsage(body) }))
	require.Zero(t, testing.AllocsPerRun(100, func() { responsesTerminalUsage(completed) }))
	require.Zero(t, testing.AllocsPerRun(100, func() { responsesTerminalUsage(incompleteFrame) }), "incomplete 命中路径同样零分配")
	require.Zero(t, testing.AllocsPerRun(100, func() { responsesTerminalUsage([]byte(`{"type":"message"}`)) }), "type 未命中路径同样零分配")
	// scanIntValueOK 双分支（数字字面 / 字符串数字——string([]byte) 走编译器
	// 免分配优化路径，实测 0）
	require.Zero(t, testing.AllocsPerRun(100, func() { scanIntValueOK([]byte(`12345`)) }))
	require.Zero(t, testing.AllocsPerRun(100, func() { scanIntValueOK([]byte(`"12345"`)) }))
}

// —— Responses 非流式（直读 + RawJSON） ——

func TestResponsesUsageFromResponse(t *testing.T) {
	raw := []byte(`{"id":"r","object":"response","model":"m","status":"completed","usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":5,"cache_write_tokens":3}},"output":[]}`)
	pt, ct, cr, cc := responsesUsageFromResponse(raw)
	require.Equal(t, int64(2), pt, "可计费输入 = input − cached − cache_write（P0-2）")
	require.Equal(t, int64(20), ct)
	require.Equal(t, int64(5), cr, "input_tokens_details.cached_tokens")
	require.Equal(t, int64(3), cc, "input_tokens_details.cache_write_tokens")

	// usage 缺失 / null → 全 0
	pt, ct, cr, cc = responsesUsageFromResponse([]byte(`{"id":"r","output":[]}`))
	require.Zero(t, pt+ct+cr+cc)
	pt, ct, cr, cc = responsesUsageFromResponse([]byte(`{"id":"r","usage":null}`))
	require.Zero(t, pt+ct+cr+cc)
}

// —— deductCacheTokens 归一边界（spec 2026-08-25 + P0-2 验收） ——

func TestDeductCacheTokensBoundaries(t *testing.T) {
	require.Equal(t, int64(0), deductCacheTokens(700, 700, 0), "cr == it → 可计费输入 0（全量缓存命中）")
	require.Equal(t, int64(0), deductCacheTokens(500, 700, 0), "cr > it（病态上游）→ 钳 0 防负车道")
	require.Equal(t, int64(1000), deductCacheTokens(1000, 0, 0), "cr == 0 → 恒等")
	require.Equal(t, int64(1000), deductCacheTokens(1000, -5, 0), "负 cr 视同缺失 → 恒等（钳底由 clamp 兜底）")
	require.Equal(t, int64(300), deductCacheTokens(1000, 700, 0), "常规路径 it − cr")
	// P0-2：cache_write ⊆ input，同样扣除——避免 input 价与 cache-write 价双重计费。
	require.Equal(t, int64(500), deductCacheTokens(1000, 300, 200), "it − cr − cc")
	require.Equal(t, int64(0), deductCacheTokens(1000, 400, 600), "cr + cc == it → 0")
	require.Equal(t, int64(0), deductCacheTokens(1000, 700, 800), "cr + cc > it（病态上游）→ 钳 0")
	require.Equal(t, int64(1000), deductCacheTokens(1000, 0, -3), "负 cc 视同缺失 → 恒等")
	require.Equal(t, int64(700), deductCacheTokens(1000, -5, 300), "负 cr 归 0，仅扣 cc")

	// 流式出口级数值不变量：归一不改总输入（total 由 buildLog 按分量合成）
	frame := []byte(`{"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":5}}}`)
	u, ok := responsesBodyUsage(frame)
	require.True(t, ok)
	require.Equal(t, int64(5), u.it)
	// 组成守恒：it' + cr 还原线上 input
	require.Equal(t, int64(10), u.it+u.cr, "it' + cr == 线上 input_tokens")
	require.Equal(t, int64(30), u.it+u.cr+u.cc+u.ot, "gross 输入 + 输出 == 上游 total_tokens（buildLog 口径的等价形）")
}

// —— buildLog 接线：cr/cc → UsageLog.CacheRead/CreationTokens ——

func TestBuildLogWiresCacheTokens(t *testing.T) {
	l := (&Proxy{}).buildLog("req1", 1, 2, "m", "", domain.FormatOpenAIChat, 200, domain.ErrNone,
		usageTuple{it: 10, ot: 20, cr: 4, cc: 6}, time.Now())
	require.Equal(t, int64(4), l.CacheReadTokens)
	require.Equal(t, int64(6), l.CacheCreationTokens)

	nilU := (&Proxy{}).buildLog("req2", 1, 2, "m", "", domain.FormatOpenAIChat, 200, domain.ErrNone, usageTuple{}, time.Now())
	require.Zero(t, nilU.CacheReadTokens, "零值元组 → 0（不 panic）")
	require.Zero(t, nilU.CacheCreationTokens)
}

// —— mappedFor 判定：映射/无映射/used 空 ——

func TestMappedFor(t *testing.T) {
	require.Equal(t, "gpt-4o-upstream", mappedFor("gpt-4o", "gpt-4o-upstream"), "有映射 → 映射后模型")
	require.Equal(t, "", mappedFor("gpt-4o", "gpt-4o"), "无映射（used == 请求模型）→ 空")
	require.Equal(t, "", mappedFor("gpt-4o", ""), "used 空（Select 失败未使用任何账号）→ 空")
	require.Equal(t, "", mappedFor("", ""), "请求模型缺失（401）→ 空")
}

// —— buildLog 模型语义（mapping-mode）：Model=客户端请求模型、
// MappedModel=调用方直填用量身份（不再 mappedFor 推断）—— ——

func TestBuildLogModelSemantics(t *testing.T) {
	mapped := (&Proxy{}).buildLog("r1", 1, 2, "gpt-4o", "gpt-4o-upstream", domain.FormatOpenAIChat, 200, domain.ErrNone, usageTuple{}, time.Now())
	require.Equal(t, "gpt-4o", mapped.Model, "Model = 客户端请求模型")
	require.Equal(t, "gpt-4o-upstream", mapped.MappedModel, "MappedModel = 直填用量身份（explicit 目标）")

	plain := (&Proxy{}).buildLog("r2", 1, 2, "gpt-4o", "", domain.FormatOpenAIChat, 200, domain.ErrNone, usageTuple{}, time.Now())
	require.Equal(t, "gpt-4o", plain.Model)
	require.Equal(t, "", plain.MappedModel, "无映射/explicit identity → 调用方传空 → MappedModel 空")

	implicit := (&Proxy{}).buildLog("r3", 1, 2, "gpt-4o", "gpt-4o", domain.FormatOpenAIChat, 200, domain.ErrNone, usageTuple{}, time.Now())
	require.Equal(t, "gpt-4o", implicit.Model)
	require.Equal(t, "gpt-4o", implicit.MappedModel, "implicit 行直填客户端模型——直传不吞（无推断）")
}

// —— 负缓存计数归一（spec 2026-12-07-stats-cache-backlog §8 A2） ——

// TestExtractionClampsNegativeCacheTokens 负缓存计数在 token 解析处归一为 0——
// **四个读点各至少一条子用例**（① ② 同属流式共用的 usageFieldsFromInterval）。
//
// 两类断言**不可互相替代**，①③④⑤ 各带一对：
//   - **负值用例证明钳制**：上游确实可下发负数（`scanIntValueOK` 与 gjson 都接受
//     `-N`），修复前这些负值原样进入 `AttemptOutcome`，chat 车道与 WS 轮在
//     `buildLog` 之前就因「tokens must be >=0」丢弃整行（车道级回归见
//     total_tokens_gross_test.go 的 TestChatLaneNegativeCacheTokensStillLogs）。
//   - **正值用例证明内层键确实被读到**：负值归零与「内层 `*_tokens_details` 键
//     拼错 → 缺失 → 0」在结果上不可区分（实测：把
//     `prompt_tokens_details` 写成 `prompt_token_details`，负值用例照样 PASS）。
//     所以必须喂正数并断言 `cr`/`cc` 等于该正数。
//
// 每个子用例另带 it/ot 断言：它们只挡「整个 usage 容器/包裹形状错」这类 fixture
// 错误（错形状返回零元组，而 `cr==0 && cc==0` 对零元组恒真 ⇒ 只断言钳制会假绿），
// **挡不住**内层细节键拼错——那正是上面正值用例的职责。② 的内层键正值断言已由
// 既有 TestSniffResponsesCompletedUsage 承担（同一 `response.usage` 包裹形态，
// 断言 cr==2/cc==4），故此处不重复。
func TestExtractionClampsNegativeCacheTokens(t *testing.T) {
	// ① 流式 chat（顶层 usage）→ 读点 1/4：usageFieldsFromInterval 的 cr/cc。
	t.Run("chatStreamUsage", func(t *testing.T) {
		u, ok := chatStreamUsage([]byte(`{"id":"x","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30,"prompt_tokens_details":{"cached_tokens":-3,"cache_write_tokens":-9}}}`))
		require.True(t, ok, "usage 存在 → ok（ok=false 的零元组会让下面的断言假绿）")
		require.Equal(t, int64(10), u.it, "可计费输入 = 10 − 0 − 0（负缓存值先归零，不反向放大净输入）")
		require.Equal(t, int64(20), u.ot)
		require.Zero(t, u.cr, "负 cached_tokens → 0")
		require.Zero(t, u.cc, "负 cache_write_tokens → 0")

		// 正值 → 两个内层键确实被读到（否则钳制断言与「键拼错」无法区分）。
		pu, ok := chatStreamUsage([]byte(`{"id":"x","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30,"prompt_tokens_details":{"cached_tokens":3,"cache_write_tokens":2}}}`))
		require.True(t, ok)
		require.Equal(t, int64(5), pu.it, "净额 = 10 − 3 − 2（正值真的被扣减 ⇒ 内层键被读到）")
		require.Equal(t, int64(3), pu.cr, "prompt_tokens_details.cached_tokens 正值被读到")
		require.Equal(t, int64(2), pu.cc, "prompt_tokens_details.cache_write_tokens 正值被读到")
	})

	// ② 流式 responses completed 帧 → 同一读点；fixture **必须带 response 包裹**
	//（顶层 usage 不是当前事件契约，缺包裹即 ok=false 零元组）。
	t.Run("responsesCompletedUsage", func(t *testing.T) {
		u, ok := responsesCompletedUsage([]byte(`{"type":"response.completed","response":{"id":"r","usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":-3,"cache_write_tokens":-9}}}}`))
		require.True(t, ok, "response.usage 存在 → ok（缺 response 包裹会 ok=false）")
		require.Equal(t, int64(10), u.it, "可计费输入 = 10 − 0 − 0")
		require.Equal(t, int64(20), u.ot)
		require.Zero(t, u.cr, "负 cached_tokens → 0")
		require.Zero(t, u.cc, "负 cache_write_tokens → 0")
	})

	// ③ 非流式 anthropic → 读点 2/4：scanAnthropicUsageFrame 的
	// `case 23: // cache_read_input_tokens`。**负值**用例的 cc 恒 0 是设计——扁平的
	// 负 cache_creation 由 anthropicCacheState（mergeCacheState 只增不减 +
	// finalize 的非负明细和）吸收，不走读点钳制 ⇒ 负值判别力在 cr；**正值**用例的
	// cc 则经 finalize 保留原值（2），证明扁平键被读到。
	t.Run("anthropicUsageFromResponse", func(t *testing.T) {
		u := anthropicUsageFromResponse([]byte(`{"id":"msg_1","type":"message","role":"assistant","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":-3,"cache_creation_input_tokens":-9}}`))
		require.Equal(t, int64(10), u.it, "Anthropic 的 it 是净额、不扣缓存")
		require.Equal(t, int64(20), u.ot)
		require.Zero(t, u.cr, "负 cache_read_input_tokens → 0")
		require.Zero(t, u.cc, "负扁平 cache_creation 由 finalize 吸收为 0")

		// 正值 → `cache_read_input_tokens` 与扁平 `cache_creation_input_tokens`
		// 两个键确实被读到（负值归零与键缺失同形，正值才证明读到）。
		pu := anthropicUsageFromResponse([]byte(`{"id":"msg_1","type":"message","role":"assistant","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}}`))
		require.Equal(t, int64(10), pu.it, "Anthropic 的 it 仍是净额（cache_read ∉ input_tokens）")
		require.Equal(t, int64(20), pu.ot)
		require.Equal(t, int64(3), pu.cr, "cache_read_input_tokens 正值被读到")
		require.Equal(t, int64(2), pu.cc, "扁平 cache_creation 正值经 finalize 保留")
	})

	// ④ 非流式 chat → 读点 3/4：gjson 直读的 cr/cc 在读取处归一。
	t.Run("chatUsageFromResponse", func(t *testing.T) {
		it, ot, cr, cc := chatUsageFromResponse([]byte(`{"id":"x","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30,"prompt_tokens_details":{"cached_tokens":-3,"cache_write_tokens":-9}}}`))
		require.Equal(t, int64(10), it, "可计费输入 = 10 − 0 − 0")
		require.Equal(t, int64(20), ot)
		require.Zero(t, cr, "负 cached_tokens → 0")
		require.Zero(t, cc, "负 cache_write_tokens → 0")

		// 正值 → 两个内层键确实被读到（it 同步变成净额 5）。
		pit, pot, pcr, pcc := chatUsageFromResponse([]byte(`{"id":"x","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30,"prompt_tokens_details":{"cached_tokens":3,"cache_write_tokens":2}}}`))
		require.Equal(t, int64(5), pit, "净额 = 10 − 3 − 2")
		require.Equal(t, int64(20), pot)
		require.Equal(t, int64(3), pcr, "prompt_tokens_details.cached_tokens 正值被读到")
		require.Equal(t, int64(2), pcc, "prompt_tokens_details.cache_write_tokens 正值被读到")
	})

	// ⑤ 非流式 responses → 读点 4/4：同上（input_tokens_details 内嵌路径）。
	t.Run("responsesUsageFromResponse", func(t *testing.T) {
		it, ot, cr, cc := responsesUsageFromResponse([]byte(`{"id":"r","object":"response","model":"gpt-4o","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":-3,"cache_write_tokens":-9}}}`))
		require.Equal(t, int64(10), it, "可计费输入 = 10 − 0 − 0")
		require.Equal(t, int64(20), ot)
		require.Zero(t, cr, "负 cached_tokens → 0")
		require.Zero(t, cc, "负 cache_write_tokens → 0")

		// 正值 → `input_tokens_details` 的两个内层键确实被读到（it 变成净额 5）。
		pit, pot, pcr, pcc := responsesUsageFromResponse([]byte(`{"id":"r","object":"response","model":"gpt-4o","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":3,"cache_write_tokens":2}}}`))
		require.Equal(t, int64(5), pit, "净额 = 10 − 3 − 2")
		require.Equal(t, int64(20), pot)
		require.Equal(t, int64(3), pcr, "input_tokens_details.cached_tokens 正值被读到")
		require.Equal(t, int64(2), pcc, "input_tokens_details.cache_write_tokens 正值被读到")
	})
}
