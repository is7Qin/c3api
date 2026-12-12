// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// pipeline_shortcircuit_gate_test.go `EffectiveMultiplier` 的**短路形状门**
// （spec §5/§0-5/K13，P3 真库裁决 P1-2）。
//
// 冻结语义：`EffectiveMultiplier` 在整个 pipeline **只有一个调用点**，且只在
// `needMult == true` 时被调用——健康用户（无组织 / 个人余额充足 ⇒ needMult=false）
// 必须**零额外调用**（与今日 `&&` 短路等价）。
//
// 为什么用源码形状而不是行为断言：`EffectiveMultiplier` 是纯读（无副作用、无分配），
// 「多调一次」在任何响应/状态码/AllocsPerRun 上都不可观测（P3 裁决实测：把调用放回
// precheckRejects 实参位后，`go test ./internal/proxy/` 全包仍绿）。生产代码不许为
// 测试加计数钩子（热路径零新增 + 不许造测试专用分支），所以判据只能是 AST 形状：
// 调用点必须被包在 `if needMult` 的分支体内。
//
// 失败模式（本门要抓的回归）：把 `p.bill.Balances.EffectiveMultiplier(...)` 写回
// `precheckRejects(...)` 的实参位——实参先于被调函数求值，内联不改变求值时机 ⇒
// 即使 `precheckRejects` 内部短路，健康用户仍会白算一次。

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestEffectiveMultiplierOnlyWhenNeeded 源码形状门：
//  1. pipeline.go 里 `EffectiveMultiplier` 恰一个调用点（K13：调用点数量不变）；
//  2. 该调用点位于 `if needMult { … }` 分支体内（短路，健康用户零额外调用）；
//  3. `needMult` 由唯一纯函数 `precheckNeedsMultiplier` 求得（冻结判据）。
func TestEffectiveMultiplierOnlyWhenNeeded(t *testing.T) {
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	path := filepath.Join(filepath.Dir(self), "pipeline.go")
	src, err := os.ReadFile(path)
	require.NoError(t, err)
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, 0)
	require.NoError(t, err)

	// guardPipeline 函数体。
	var guard *ast.FuncDecl
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == "guardPipeline" && fn.Body != nil {
			guard = fn
			break
		}
	}
	require.NotNil(t, guard, "未找到 guardPipeline（改名/搬文件必须同步本门）")

	var (
		needMultAssigns int
		multCalls       int
		multInNeedBody  bool
	)
	ast.Inspect(guard.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			// needMult := precheckNeedsMultiplier(...)
			for i, lhs := range node.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok || id.Name != "needMult" || i >= len(node.Rhs) {
					continue
				}
				call, ok := node.Rhs[i].(*ast.CallExpr)
				if !ok {
					continue
				}
				if sel, ok := call.Fun.(*ast.Ident); ok && sel.Name == "precheckNeedsMultiplier" {
					needMultAssigns++
				}
			}
		case *ast.IfStmt:
			// if needMult { … EffectiveMultiplier … }
			cond, ok := node.Cond.(*ast.Ident)
			if !ok || cond.Name != "needMult" || node.Body == nil {
				return true
			}
			ast.Inspect(node.Body, func(inner ast.Node) bool {
				call, ok := inner.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "EffectiveMultiplier" {
					return true
				}
				multCalls++
				multInNeedBody = true
				return true
			})
		}
		return true
	})
	require.Equal(t, 1, needMultAssigns,
		"needMult 必须由唯一纯函数 precheckNeedsMultiplier 求得（spec §5 冻结判据）")
	require.Equal(t, 1, multCalls,
		"EffectiveMultiplier 在 pipeline 恰一个调用点（K13），实际 %d", multCalls)
	require.True(t, multInNeedBody,
		"EffectiveMultiplier 必须在 `if needMult` 分支体内：放进 precheckRejects 实参位会让健康用户每请求白算一次（急切求值）")
}
