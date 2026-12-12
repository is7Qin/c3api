// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestHotPathDebugLogsAreGuarded 机械钉住「热路径 debug 日志先判 `DebugEnabled()`」
// （spec `backlog-behavior-fixes` F2）。
//
// **为什么必须静态判**：`p.log.Debug(...)` 在 info 档下被 zap 丢弃 ⇒ 日志内容里
// 什么都看不见，运行时断言（`TestGeminiDebugFieldsOffByDefault`）只能证「info 档不写
// 字段」这个**结果**，证不到守卫的**存在**。本用例做过变异验证：把
// `caller_converted.go` 的 `&& p.log.DebugEnabled()` 删掉后，那条用例照旧全绿——
// 也就是说 A 的 `TestRelayHeadersCredentialGroup` 那种"变异即红"的性质在这里要靠
// AST 才有。守卫的意义是**分配**（实参在 info 档下照样求值：`logx.String`/`logx.Bool`
// 的构造与格式化），属于性能不变量，只能结构性地钉。
//
// 判据：每个 `p.log.Debug(` 调用点必须落在某个 `if … DebugEnabled() { … }` 的**花括号
// 体内**（嵌套 if/for/闭包都算，只要守卫 if 在祖先链上）。
//
// 白名单只有一处（见 `wantSites` 的 `false`）：`caller_gemini.go` 的
// `gemini countTokens unsupported`——fail-closed 的罕见路径（spec F2 只授权四个站点），
// 那一条失败即返回，不在每请求热路径上。`caller.go` 的 `service_tier forced` 不在
// 本表（该文件不属 F2 授权面），本门禁只扫三个 gemini 面文件。
//
// **接收者链允许 `p.log` 与 `x.p.log` 两种拼写**（后者的代表是
// `geminiCountTokensAttempt.call` 里的 `a.p.log.Debug`）：哨兵跳的逐跳日志
// （A/B 次要 2）就在 attempt 里，必须同样受守卫约束——否则「热路径 debug 先判
// `DebugEnabled()`」这条不变量会在 attempt 形态的站点上留一个洞。
//
// **新增/删除 debug 站点必须同步 `wantSites`**（多一条就红，逼你显式回答"它守不守"）。
func TestHotPathDebugLogsAreGuarded(t *testing.T) {
	// file → 日志文案 → 是否必须被 `if … DebugEnabled()` 包住。
	wantSites := map[string]map[string]bool{
		"gemini.go": {
			"gemini request": true,
		},
		"caller_gemini.go": {
			"gemini native call":                 true,
			"gemini request":                     true,
			"gemini countTokens unsupported hop": true,  // 哨兵跳（逐跳，attempt 形态）
			"gemini countTokens unsupported":     false, // 白名单：fail-closed 罕见路径，见上
		},
		"caller_converted.go": {
			"gemini converted call": true,
		},
	}

	for file, want := range wantSites {
		t.Run(file, func(t *testing.T) {
			got := debugLogSites(t, file)
			require.Equal(t, want, got,
				"%s 的 `p.log.Debug` 站点集合或守卫状态变了：%v", file, got)
		})
	}
}

// debugLogSites 返回 file 里每个 `p.log.Debug(<msg>, …)` 的「文案 → 是否被
// `if … DebugEnabled()` 守卫」。
func debugLogSites(t *testing.T, file string) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, parser.ParseComments)
	require.NoError(t, err, "解析 %s 失败", file)

	// 先收所有 `if … DebugEnabled()` 的**体**区间（Lbrace+1, Rbrace-1）。
	var guarded [][2]token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		ifs, ok := n.(*ast.IfStmt)
		if !ok || ifs.Body == nil || !condCallsDebugEnabled(ifs.Cond) {
			return true
		}
		guarded = append(guarded, [2]token.Pos{ifs.Body.Lbrace, ifs.Body.Rbrace})
		return true
	})

	got := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || !isProxyLogDebug(call) || len(call.Args) == 0 {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		require.True(t, ok, "%s:%d 的 `p.log.Debug` 首参必须是字面量（本门禁要按文案建表）：%s",
			file, fset.Position(call.Pos()).Line, fset.Position(call.Pos()))
		msg := lit.Value
		msg = msg[1 : len(msg)-1] // 去掉引号
		in := false
		for _, r := range guarded {
			if r[0] < call.Pos() && call.Pos() < r[1] {
				in = true
				break
			}
		}
		_, dup := got[msg]
		require.False(t, dup, "%s 里文案重复（本门禁按文案建表）：%q", file, msg)
		got[msg] = in
		return true
	})
	return got
}

// condCallsDebugEnabled 判断条件表达式里是否调用了 `DebugEnabled()`。
func condCallsDebugEnabled(cond ast.Expr) bool {
	found := false
	ast.Inspect(cond, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "DebugEnabled" {
			found = true
			return false
		}
		return true
	})
	return found
}

// isProxyLogDebug 判断是否 `<recv>.log.Debug(...)`，`<recv>` ∈ {`p`, `<x>.p`}：
// 前者是 Proxy 方法里的常见拼写，后者是 attempt/sink 之类单例结构体上的拼写
// （`a.p.log.Debug`）。两种都必须被守卫，否则门禁可以被「换个接收者」绕过。
func isProxyLogDebug(call *ast.CallExpr) bool {
	outer, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || outer.Sel.Name != "Debug" {
		return false
	}
	inner, ok := outer.X.(*ast.SelectorExpr)
	if !ok || inner.Sel.Name != "log" {
		return false
	}
	switch recv := inner.X.(type) {
	case *ast.Ident:
		return recv.Name == "p"
	case *ast.SelectorExpr:
		id, ok := recv.X.(*ast.Ident)
		return ok && recv.Sel.Name == "p" && id.Name != ""
	default:
		return false
	}
}
