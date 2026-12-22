// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestChatCacheFields(t *testing.T) {
	const both = `{"prompt_cache_key":"ab","prompt_cache_retention":"24h"}`
	const key = `{"prompt_cache_key":"ab"}`
	const retention = `{"prompt_cache_retention":"in-memory"}`
	const old = `{"messages":[{"role":"user","content":"hi"}],"model":"m","tools":[{"type":"function","function":{"name":"f"}}]}`
	const oldOut = `{"input":[{"content":[{"text":"hi","type":"input_text"}],"role":"user","type":"message"}],"model":"m","tools":[{"name":"f","type":"function"}]}`
	long := `{"prompt_cache_key":"` + strings.Repeat("a", 64<<10) + `"}`
	for _, tc := range []struct{ name, body, want string }{
		{"both", both, both},
		{"only key", key, key},
		{"only retention", retention, retention},
		{"first before tail", `{"stream":true,"prompt_cache_retention":"24h","prompt_cache_key":"ab"}`, `{"prompt_cache_key":"ab","prompt_cache_retention":"24h","stream":true}`},
		{"invalid before tail", `{"prompt_cache_key":"","prompt_cache_retention":"bad","stream":true}`, `{"stream":true}`},
		{"opaque", `{"prompt_cache_key":" \tA\"\\b "}`, `{"prompt_cache_key":" \tA\"\\b "}`},
		{"whitespace", `{"prompt_cache_key":" "}`, `{"prompt_cache_key":" "}`},
		{"long", long, long},
		{"escaped names and values", `{"\u0070rompt_cache_retention":"\u00324h","\u0070rompt_cache_key":"\u0061b"}`, `{"prompt_cache_key":"\u0061b","prompt_cache_retention":"\u00324h"}`},
		{"escaped in-memory", `{"prompt_cache_retention":"\u0069n-memory"}`, `{"prompt_cache_retention":"\u0069n-memory"}`},
		{"escaped duplicate", `{"\u0070rompt_cache_key":"x","prompt_cache_key":"y","\u0070rompt_cache_retention":"24h","prompt_cache_retention":"in-memory"}`, `{}`},
		{"order", `{"reasoning_effort":"low","prompt_cache_retention":"in-memory","prompt_cache_key":"a","parallel_tool_calls":false}`, `{"parallel_tool_calls":false,"prompt_cache_key":"a","prompt_cache_retention":"in-memory","reasoning":{"effort":"low","summary":"auto"}}`},
		{"case sensitive", `{"Prompt_cache_key":"a","Prompt_cache_retention":"24h","prompt_cache_retention":"24H"}`, `{}`},
		{"empty", `{"prompt_cache_key":"","prompt_cache_retention":""}`, `{}`},
		{"null", `{"prompt_cache_key":null,"prompt_cache_retention":null}`, `{}`},
		{"non strings", `{"prompt_cache_key":1,"prompt_cache_retention":true}`, `{}`},
		{"containers", `{"prompt_cache_key":["a"],"prompt_cache_retention":{"ttl":"24h"}}`, `{}`},
		{"bad key", `{"prompt_cache_key":false,"prompt_cache_retention":"in-memory"}`, retention},
		{"unknown retention", `{"prompt_cache_key":"ab","prompt_cache_retention":"1h"}`, key},
		{"no trimming", `{"prompt_cache_retention":" in-memory "}`, `{}`},
		{"no inference", `{"user":"u","conversation_id":"c","session_id":"s","prompt_cache_options":{"prompt_cache_key":"a","prompt_cache_retention":"24h"}}`, `{"user":"u"}`},
		{"nested independent", `{"metadata":{"prompt_cache_key":"nested"},"prompt_cache_key":"ab"}`, `{"metadata":{"prompt_cache_key":"nested"},"prompt_cache_key":"ab"}`},
		{"duplicate key", `{"prompt_cache_key":"x","prompt_cache_key":"y","prompt_cache_retention":"in-memory"}`, retention},
		{"duplicate retention", `{"prompt_cache_retention":null,"prompt_cache_key":"ab","prompt_cache_retention":"24h"}`, key},
		{"third key", `{"\u0070rompt_cache_key":null,"prompt_cache_key":"x","prompt_cache_key":"x","prompt_cache_retention":"in-memory"}`, retention},
		{"third retention", `{"\u0070rompt_cache_retention":"24h","prompt_cache_retention":"24h","prompt_cache_retention":"24h","prompt_cache_key":"ab"}`, key},
		{"max tokens last wins", `{"max_tokens":1,"max_tokens":7}`, `{"max_output_tokens":7}`},
		{"old fields last win", `{
			"messages":[{"role":"user","content":"old"}],"\u006dessages":[],
			"model":"old","\u006dodel":"m","\u006dax_tokens":1,
			"max_completion_tokens":2,"\u006dax_completion_tokens":3,
			"temperature":0,"\u0074emperature":1,
			"top_p":0,"\u0074op_p":0.5,
			"parallel_tool_calls":null,"\u0070arallel_tool_calls":false,
			"stream":false,"\u0073tream":true,
			"store":false,"\u0073tore":true,
			"user":"old","\u0075ser":null,
			"metadata":null,"\u006detadata":{"n": 1},
			"reasoning_effort":"high","\u0072easoning_effort":"none",
			"tool_choice":null,"\u0074ool_choice":"auto",
			"response_format":null,"\u0072esponse_format":{"type":"text"},
			"tools":null,"\u0074ools":[]
		}`,
			`{"input":[],"max_output_tokens":3,"metadata":{"n": 1},"model":"m","parallel_tool_calls":false,"reasoning":{"effort":"none","summary":"auto"},"store":true,"stream":true,"temperature":1,"tool_choice":"auto","text":{"format":{"type":"text"}},"tools":[],"top_p":0.5}`},
		{"old input and tools", old, oldOut},
		{"with input and tools", old[:len(old)-1] + `,` + both[1:], strings.Replace(oldOut, `,"tools":`, `,`+both[1:len(both)-1]+`,"tools":`, 1)},
		{"top null", `null`, `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ConvertRequest([]byte(tc.body), domain.ProtocolConvertChatToResp)
			require.NoError(t, err)
			require.Equal(t, len(tc.want), len(out))
			require.Equal(t, tc.want, string(out))
		})
	}
	for _, bad := range []string{`{"prompt_cache_key":"a"`, `[]`, `"not an object"`} {
		body := []byte(bad)
		out, err := ConvertRequest(body, domain.ProtocolConvertChatToResp)
		require.Error(t, err)
		require.Nil(t, out)
		msg := strings.Clone(err.Error())
		clear(body)
		require.EqualError(t, err, msg)
	}
	for _, dir := range []domain.ProtocolConvert{domain.ProtocolConvertChatToMess, domain.ProtocolConvertChatToGemini} {
		without, err := ConvertRequest([]byte(old), dir)
		require.NoError(t, err)
		with, err := ConvertRequest([]byte(old[:len(old)-1]+`,`+both[1:]), dir)
		require.NoError(t, err)
		require.Equal(t, without, with, "unrelated direction: %s", dir)
	}
}

// 只改变输入尾部空白，使缓冲刚好容纳整个输出，或只缺最后一个右花括号。
func TestChatCacheTailBoundary(t *testing.T) {
	const fields = `,"prompt_cache_key":"x","prompt_cache_retention":"24h"`
	const msg = `{"role":"user","content":"a"}`
	const item = `{"content":[{"text":"a","type":"input_text"}],"role":"user","type":"message"}`
	const src = `{"messages":[` + msg + `,` + msg + `,` + msg + `]` + fields + `,"tools":[{"type":"function","function":{"name":"f"}}]}`
	const want = `{"input":[` + item + `,` + item + `,` + item + `]` + fields + `,"tools":[{"name":"f","type":"function"}]}`
	for _, tc := range []struct {
		pad    int
		allocs float64
	}{{10, 1}, {9, 2}} {
		body := []byte(src + strings.Repeat(" ", tc.pad))
		var err error
		allocs := testing.AllocsPerRun(100, func() {
			benchSink, err = ConvertRequest(body, domain.ProtocolConvertChatToResp)
		})
		require.NoError(t, err)
		require.Equal(t, want, string(benchSink))
		require.Equal(t, len(want), cap(benchSink), "pad=%d", tc.pad)
		require.Equal(t, tc.allocs, allocs, "pad=%d", tc.pad)
	}
}

// ConvertRequest 返回后调用方可立即复用输入缓冲，包括工具配对和丢弃计数路径。
func TestChatCacheOutputOwnsBytes(t *testing.T) {
	const src = `{"model":"m","prompt_cache_key":"key","prompt_cache_retention":"24h",
		"messages":[{"role":"user","content":"hello"},
			{"role":"assistant","tool_calls":[{"id":"call1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call1","content":"ok"},
			{"role":"tool","tool_call_id":"orphan","content":"dropped"}],
		"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`
	const orphan = "chat_to_resp|req|tool_result_orphan"
	ResetDropCounts()
	t.Cleanup(ResetDropCounts)
	body := []byte(src)
	out, err := ConvertRequest(body, domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	require.Equal(t, src, string(body))
	want := string(out)
	clear(body)
	require.Equal(t, want, string(out))
	require.Contains(t, want, `"prompt_cache_key":"key","prompt_cache_retention":"24h"`)
	require.Contains(t, want, `"call_id":"call1","output":"ok"`)
	require.Contains(t, want, `"parameters":{"type":"object"}`)
	require.NotContains(t, want, "dropped")
	require.EqualValues(t, 1, DropCounts()[orphan])
}

type chatCacheCase struct {
	name, body string
	baseAllocs float64
}

func chatCacheBodies() []chatCacheCase {
	const compact = `{"model":"m","messages":[{"role":"user","content":"a"},{"role":"user","content":"a"}]`
	const fields = `,"prompt_cache_key":"abc","prompt_cache_retention":"24h"}`
	multi := compact[:len(compact)-1] + strings.Repeat(`,{"role":"assistant","content":"yes"},{"role":"user","content":"next"}`, 16) + `]`
	long := strings.Replace(fields, "abc", strings.Repeat("k", 64<<10), 1)
	// legacy function 按名配对，每条结果都会写回声明中同一份转义 id。
	legacyResults := func(idLen, keyLen, results int) string {
		id := strings.Repeat("\\u0061", idLen)
		msgs := `[{"role":"assistant","tool_calls":[{"id":"` + id + `","type":"function","function":{"name":"f","arguments":"{}"}}]}` +
			strings.Repeat(`,{"role":"function","name":"f","content":"x"}`, results) + `]`
		return `{"model":"m","messages":` + msgs + `,"prompt_cache_key":"` + strings.Repeat("k", keyLen) + `"`
	}
	legacy := func(idLen, keyLen int) string { return legacyResults(idLen, keyLen, 32) }
	schemaWithDescription := func(size int) string {
		return `,"response_format":{"type":"json_schema","json_schema":{"name":"r","schema":{"type":"string","description":"` + strings.Repeat("z", size) + `"}}}`
	}
	schema := schemaWithDescription(4096)
	tools := `,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","description":"` + strings.Repeat("z", 4096) + `"}}}]`
	// 标准工具扁平化后缩短，原缓冲已有空间，不能按原文大小推测扩容。
	msgs := `[{"role":"user","content":"a"}` + strings.Repeat(`,{"role":"user","content":"a"}`, 3) + `]`
	decls := make([]string, 20)
	for i := range decls {
		decls[i] = fmt.Sprintf(`{"type":"function","function":{"name":"f%d","description":"%s","parameters":{"type":"object"}}}`, i, strings.Repeat("z", 1024))
	}
	many := `{"model":"m","messages":` + msgs + `,"prompt_cache_key":"x","tools":[` + strings.Join(decls, ",") + `]`
	return []chatCacheCase{
		{"compact", compact + fields, 2},
		{"shrinking-tools", many + `}`, 1},
		{"shrinking-tools-schema", many + schema + `}`, 3},
		{"retention", compact + `,"prompt_cache_retention":"24h"}`, 2},
		{"long-key", compact + long, 2},
		{"absent", compact + `}`, 3},
		{"invalid", compact + `,"prompt_cache_key":null,"prompt_cache_retention":"1h"}`, 2},
		{"multi-turn", multi + fields, 5},
		{"growth-boundary", `{"model":"m","messages":[` + strings.Repeat(`{"role":"user","content":""},`, 10) + `{"role":"user","content":""}],"prompt_cache_key":"x","prompt_cache_retention":"24h"}`, 3},
		{"multi-long-key", multi + long, 2},
		{"legacy-schema", legacy(64, 14600) + schema + `}`, 8},
		// 写 input 已经扩容，随后 key 和尾部不能各自再扩一次。
		{"legacy-grown-input-user", legacy(192, 21608) + `,"user":"` + strings.Repeat("u", 8192) + `"}`, 7},
		{"legacy-grown-input-schema-17", legacyResults(128, 8192, 17) + schemaWithDescription(1377) + `}`, 9},
		{"legacy-grown-input-schema-23", legacyResults(96, 8400, 23) + schemaWithDescription(1024) + `}`, 9},
		// 输入等长，尾部空白不进入输出，两个 key 结束位置跨过扩容边界。
		{"legacy-padded-schema", legacy(128, 18000) + schema + `}` + strings.Repeat(" ", 7000), 8},
		{"legacy-padded-schema-control", legacy(128, 19500) + schema + `}` + strings.Repeat(" ", 5500), 8},
		{"legacy-schema-tools", legacy(128, 32000) + schema + tools + `}`, 8},
		// 工具本身就会触发扩容，延后写 key 会再扩一次。
		{"legacy-growing-tail", legacy(128, 12000) + tools + `}`, 6},
		{"legacy-minimal-tools", legacy(64, 14600) + `,"tools":[` + strings.Repeat(`{"function":{}},`, 256) + `{"function":{}}]}`, 6},
	}
}

func TestChatCacheConversionAllocs(t *testing.T) {
	for _, tc := range chatCacheBodies() {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			allocs := testing.AllocsPerRun(100, func() {
				var err error
				benchSink, err = ConvertRequest(body, domain.ProtocolConvertChatToResp)
				if err != nil {
					t.Fatal(err)
				}
			})
			out := benchSink
			t.Logf("input=%d output=%d capacity=%d allocs=%.0f", len(body), len(out), cap(out), allocs)
			require.LessOrEqual(t, allocs, tc.baseAllocs)
			switch tc.name {
			case "compact":
				// 旧预留 142+64=206，旧输出 179，保留两键后不可多一次扩容。
				require.Len(t, body, 142)
				require.Len(t, out, 235)
				require.Equal(t, 1.0, allocs, "借用输入后只分配一次输出缓冲")
			case "shrinking-tools":
				require.Equal(t, 22529, len(body))
				require.Equal(t, 22458, len(out))
				require.Equal(t, 1.0, allocs, "工具扁平化后输出已能放入原缓冲")
			case "legacy-schema":
				require.Equal(t, 20785, len(body))
				require.Equal(t, 33431, len(out))
			case "legacy-grown-input-user":
				require.Len(t, body, 32555)
				require.Len(t, out, 69793)
			case "legacy-grown-input-schema-17":
				require.Len(t, body, 11367)
				require.Len(t, out, 24586)
			case "legacy-grown-input-schema-23":
				require.Len(t, body, 11300)
				require.Len(t, out, 24789)
			case "legacy-padded-schema":
				require.Len(t, body, 31569)
				require.Len(t, out, 49503)
			case "legacy-padded-schema-control":
				require.Len(t, body, 31569)
				require.Len(t, out, 51003)
			case "legacy-schema-tools":
				require.Equal(t, 42767, len(body))
				require.Equal(t, 67688, len(out))
			case "legacy-minimal-tools":
				require.Equal(t, 34389, len(out))
			case "long-key", "multi-long-key":
				require.Less(t, cap(out), len(body)+4096, "长 key 已在输入长度内，不再预留一份")
			}
		})
	}
}

func BenchmarkChatCacheConvert(b *testing.B) {
	for _, tc := range chatCacheBodies() {
		b.Run(tc.name, func(b *testing.B) {
			body := []byte(tc.body)
			b.ReportAllocs()
			for b.Loop() {
				var err error
				benchSink, err = ConvertRequest(body, domain.ProtocolConvertChatToResp)
				if err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(body)), "input-B")
			b.ReportMetric(float64(len(benchSink)), "output-B")
			b.ReportMetric(float64(cap(benchSink)), "capacity-B")
		})
	}
}
