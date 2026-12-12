// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

// B 裁 I2 的**验收基准**：工具声明条数 k 放大（8/50/100/200）时，请求转换的耗时
// **不得高于 BASE**（`5604d131`：chat→mess 的配对是「每条工具结果把 messages 重扫
// 一遍声明」= O(k²)）。
//
// 夹具：一条 assistant 声明 k 个 `tool_calls` + k 条 tool 结果（第 i 条的
// `tool_call_id` 指第 i 条声明）——k 条结果都必须回配到 k 条声明。
//
// **这个文件在两个副本上逐字节相同**（HEAD 与 BASE 都直接编译）：只用
// `ConvertRequest` + stdlib 字面拼接，不引用 `toolpair.go` 的任何内部符号
// （BASE 没有 `toolPairBody` 之类的测试助手，用了就没法对照）。跑法：
//
//	go test ./internal/protoconv -run '^$' -bench 'BenchmarkToolPairDeclScale' -benchmem -count=3
//
// 验收口径：三个方向 × 四个 k，**HEAD 的 ns/op ≤ BASE 的 ns/op**（B 裁实测过一版
// 「溢出后回退重扫」的修复，k>8 反而比 BASE 慢一倍——所以这条门是用数字说话，
// 不是用结构说话）。

import (
	"strconv"
	"strings"
	"testing"

	"github.com/is7qin/c3api/internal/domain"
)

// toolPairBenchBody k 条声明 + k 条结果的 chat 请求体（纯字面拼接，无 gjson）。
func toolPairBenchBody(k int) []byte {
	decls := make([]string, 0, k)
	results := make([]string, 0, k)
	for i := 1; i <= k; i++ {
		n := strconv.Itoa(i)
		decls = append(decls, `{"id":"c`+n+`","type":"function","function":{"name":"f`+n+`","arguments":"{}"}}`)
		results = append(results, `{"role":"tool","tool_call_id":"c`+n+`","content":"ok"}`)
	}
	return []byte(`{"model":"m","messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":"x","tool_calls":[` + strings.Join(decls, ",") + `]},` +
		strings.Join(results, ",") + `]}`)
}

// BenchmarkToolPairDeclScale chat→{mess,resp,gemini} 在 k=8/50/100/200 上的耗时与
// 分配面。三个方向共用同一份夹具（同一请求体、同一引用形状），差异只在目标协议
// 的写出形态。
func BenchmarkToolPairDeclScale(b *testing.B) {
	dirs := []domain.ProtocolConvert{
		domain.ProtocolConvertChatToMess,
		domain.ProtocolConvertChatToResp,
		domain.ProtocolConvertChatToGemini,
	}
	for _, k := range []int{8, 50, 100, 200} {
		body := toolPairBenchBody(k)
		for _, dir := range dirs {
			b.Run(string(dir)+"/k="+strconv.Itoa(k), func(b *testing.B) {
				b.SetBytes(int64(len(body)))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					out, err := ConvertRequest(body, dir)
					if err != nil {
						b.Fatalf("ConvertRequest(%s): %v", dir, err)
					}
					benchSink = out
				}
			})
		}
	}
}
