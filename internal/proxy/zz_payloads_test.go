// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 性能 harness 冻结 payload（spec 2026-12-03-cache-ttl-perf §6.2）。
//
// 本文件是 HEAD 与 BASE 性能对照树**逐字节相同**的共享夹具：Base 树
// （9df84c83 + 临时 bench）复制同一份。因此**只允许 import strings**——
// 价格字面量与 bench 函数留在各树自己的 bench 文件里（HEAD 永久
// usage_extract_cache_ttl_bench_test.go / BASE 临时 zz_perf_ttl_base_bench_test.go），
// 避免两树 payload 各写一份导致口径漂移。
//
// 实测冻结值（实现后复算须一致）：
//   zzStart 401B / zzStartNoDetail 316B / zzDelta 144B / zzDeltaMinimal 87B /
//   zzNonStream 452B / zzStartLarge 18400B。
//
// zzSink 是 bench 的防死代码消除汇聚点；zzp 由价格字面量集中使用。

import "strings"

var zzStart = []byte(`{"type":"message_start","message":{"id":"msg_01XyZ","type":"message","role":"assistant","model":"claude-sonnet-4-5-20250929","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1203,"output_tokens":1,"cache_creation_input_tokens":500,"cache_read_input_tokens":2048,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300},"service_tier":"standard"}}}`)

var zzStartNoDetail = []byte(`{"type":"message_start","message":{"id":"msg_01XyZ","type":"message","role":"assistant","model":"claude-sonnet-4-5-20250929","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1203,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":2048,"service_tier":"standard"}}}`)

var zzDelta = []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":421,"cache_creation_input_tokens":500}}`)

var zzDeltaMinimal = []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)

var zzNonStream = []byte(`{"id":"msg_01XyZ","type":"message","role":"assistant","model":"claude-sonnet-4-5-20250929","content":[{"type":"text","text":"hello world"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1203,"output_tokens":421,"cache_creation_input_tokens":500,"cache_read_input_tokens":2048,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300},"server_tool_use":{"web_search_requests":3,"web_fetch_requests":2}}}}`)

// zzStartLargePayload 生成 200 个 content 块（64B 文本）的 message_start 帧：
// 规模回退哨兵（usage 定位必须跳过大 content 数组）。
func zzStartLargePayload() []byte {
	var b strings.Builder
	b.WriteString(`{"type":"message_start","message":{"id":"msg_01XyZ","type":"message","role":"assistant","model":"claude-sonnet-4-5-20250929","content":[`)
	for i := 0; i < 200; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"type":"text","text":"` + strings.Repeat("a", 64) + `"}`)
	}
	b.WriteString(`],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1203,"output_tokens":1,"cache_creation_input_tokens":500,"cache_read_input_tokens":2048,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":300},"service_tier":"standard"}}}`)
	return []byte(b.String())
}

var zzStartLarge = zzStartLargePayload()

// zzSink bench 结果汇聚点（防编译器消除整个循环体）。
var zzSink int64

// zzp 价格字面量取址助手（bench 文件顶部价格表用）。
func zzp(v int64) *int64 { return &v }
