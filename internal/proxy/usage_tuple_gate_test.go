// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// 宿主工具计数构造点门禁（spec 2026-11-29 hosted-tool-call-billing §5.1 /
// §6.1 #58）。
//
// 为什么需要：`usageTuple` 是「一次尝试的用量」的唯一载体，而 CallCount 的两个
// 分量（`calls` = 图片张数、`tools` = 宿主工具拆分）**必须同时在构造点给出**。
// 少给 `tools` 不是编译错误也不是运行错误——它只是让该车道的工具调用静默变成 0
// 次计费（线上表现为「账单少了一笔」，没有日志、没有指标）。这正是本单要修的
// 缺口类型，所以把它机械化：四个 tool-bearing 车道的**每个非零字面量**都必须
// 同时携带 `calls:` 与 `tools:`。
//
// 白名单之外（`forward.go` 的 recordStreamAbort 透传、`round.go` 的
// buildRoundLog 合并点、`caller_images*.go` 与 `forward_search.go` 的 `calls:`
// 单分量）**不检查**——它们的口径是别的计费语义（图片/按次端点），见 §5.1。
// gemini 原生直通车道（spec gemini-native-passthrough §5.1 S1）的两个文件本轮
// 纳入（B-I2 / §14-E8）：
//   - `caller_gemini.go`：流式聚合出口与非流式出口各一个构造点；
//   - `caller_chat_outcome.go`：chat 与 gemini 共用的记录体
//     `reportFormatOutcome`（B-I3 抽取）——gemini 的记录构造点搬到这里，若不纳入
//     白名单，S1 新车道就只剩两个受检构造点，收尾行的 calls/tools 可静默丢失。
var usageTupleGateFiles = map[string]bool{
	"caller_responses.go":     true,
	"caller_anthropic.go":     true,
	"caller_converted.go":     true,
	"codex_responses_http.go": true,
	"caller_gemini.go":        true,
	"caller_chat_outcome.go":  true,
}

// usageTupleTTLGateFiles 必须携带 `cc1h:` 的文件（spec 2026-12-01-cache-ttl-billing
// R1.9）：Anthropic 的两个车道（原生 + 转换）每个 usageTuple 构造点都必须给出
// 1h 子集，否则该出口会静默把 1h 变成 0（少收，与漏 calls/tools 同型风险）。
// 转换车道的 responses/chat target 无 TTL 明细信号 ⇒ 变量恒 0（显式零值），
// Anthropic target 写 finalize 后的变量。
var usageTupleTTLGateFiles = map[string]bool{
	"caller_anthropic.go": true,
	"caller_converted.go": true,
}

// usageTupleLiteralCount spec §5.1 的 13 个构造点（4 + 3 + 4 + 2）。数字本身是
// 契约的一部分：新增车道/新增终态出口都会动它，改动必须是有意识的。
// 2026-12-01 cache-ttl-billing 只给既有 7 个 Anthropic 车道构造点补 `cc1h:`
// 字段（3 + 4），不新增构造点 ⇒ 计数仍为 13。
//
// gemini 原生直通（spec gemini-native-passthrough，§14-E8 更正 spec §9 的
// 「恒 13」预测）：13 → **16** = `caller_gemini.go` 两个（流式聚合 + 非流式）+
// `caller_chat_outcome.go` 一个（chat/gemini 共用记录体）。
// 记账必须同时看「数」与「文件集合」：把构造点从 A 文件搬到 B 文件会让数量与
// 覆盖面反向漂移（数量不变、某车道失去门禁），所以两处断言都改。
const usageTupleLiteralCount = 16

// TestUsageTupleConstructorsCarryTools AST 门禁：白名单六文件的每个字段化
// `usageTuple{...}` 字面量必须同时出现 `calls:` 与 `tools:`。
//
// 零值字面量 `usageTuple{}`（本地拒绝/未消费路径，spec §5.1 的「非构造点」）
// 不受检——它语义上就是「没有任何用量」。
func TestUsageTupleConstructorsCarryTools(t *testing.T) {
	files := proxySourceFiles(t)
	require.Positive(t, len(files), "internal/proxy 非测试源文件为 0：门禁在空转")

	checked := 0
	perFile := map[string]int{}
	for _, path := range files {
		base := filepath.Base(path)
		if !usageTupleGateFiles[base] {
			continue // 白名单外不检查（§5.1）
		}
		fset := token.NewFileSet()
		src, err := os.ReadFile(path)
		require.NoError(t, err)
		af, err := parser.ParseFile(fset, path, src, 0)
		require.NoError(t, err, "解析 %s", path)

		ast.Inspect(af, func(node ast.Node) bool {
			lit, ok := node.(*ast.CompositeLit)
			if !ok {
				return true
			}
			ident, ok := lit.Type.(*ast.Ident)
			if !ok || ident.Name != "usageTuple" {
				return true
			}
			if len(lit.Elts) == 0 {
				return true // 零值字面量：无用量，不受检
			}
			keys := map[string]bool{}
			for _, elt := range lit.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if k, ok := kv.Key.(*ast.Ident); ok {
					keys[k.Name] = true
				}
			}
			require.Truef(t, keys["calls"],
				"%s：usageTuple 构造点缺 `calls:`——图片张数分量会静默丢失（§5.1 要求两个分量同时给出）",
				fset.Position(lit.Pos()))
			require.Truef(t, keys["tools"],
				"%s：usageTuple 构造点缺 `tools:`——宿主工具调用会静默变成 0 次计费（spec 2026-11-29 §5.1）",
				fset.Position(lit.Pos()))
			if usageTupleTTLGateFiles[base] {
				require.Truef(t, keys["cc1h"],
					"%s：Anthropic 车道 usageTuple 构造点缺 `cc1h:`——1h 缓存写会静默少收（spec 2026-12-01-cache-ttl-billing R1.9）",
					fset.Position(lit.Pos()))
			}
			checked++
			perFile[base]++
			return true
		})
	}

	require.Equal(t, usageTupleLiteralCount, checked,
		"白名单六文件的非零 usageTuple 构造点数变了（%v）：新增/删除构造点必须同步 spec §5.1 与本断言——"+
			"少一个构造点通常意味着某条车道漏了计数", perFile)
	require.Equal(t, 6, len(perFile), "六个 tool-bearing 文件都必须有构造点：%v", perFile)
	for base := range usageTupleGateFiles {
		require.Positive(t, perFile[base], "%s 没有任何 usageTuple 构造点——门禁对该文件在空转", base)
	}
}
