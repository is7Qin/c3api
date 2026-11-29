// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package verification

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestConsumeCaptchaTokenSingleCommandGate AC-5b：一次性消费的**结构性**门禁。
//
// 为什么判据只能落在调用形状上：miniredis 把每次往返串行化 ⇒ 8 并发测试对"单命令"与
// "读后写"两种实现**同为绿**（对抗性评审用 mutation 实测：改成 Exists 后再 Set，
// `-count=20` 仍然 20/20 通过）。行为测试在这里没有判别力，只有源码形状有。
//
// 判据用**白名单**而不是禁用名单：禁用名单只挡你想得到的那几种写法（评审实测在 SetNX
// 之后再加一条 Del 仍然全绿）。白名单把未列名的方法调用变成默认拒绝，换机制必须同时改
// 这里——这个摩擦是特性。
//
// 扫**全包**：同包新增一个文件就能再造一个实现，只扫单文件等于没扫。但白名单**只作用于
// ConsumeCaptchaToken 的函数体**（不含参数/接收者），别的面（邮箱验证码）的方法名不会
// 漂移进来——这既保住了原先"不扫全包避免计数漂移"的意图，又堵住了上述旁路。
func TestConsumeCaptchaTokenSingleCommandGate(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	require.NoError(t, err)

	var decls []*ast.FuncDecl
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err, "解析 %s", name)
		ast.Inspect(f, func(n ast.Node) bool {
			if fd, ok := n.(*ast.FuncDecl); ok && fd.Recv != nil && fd.Name.Name == "ConsumeCaptchaToken" {
				decls = append(decls, fd)
			}
			return true
		})
	}
	require.Len(t, decls, 1, "captcha 一次性消费只允许 1 个实现（同包新增文件也算）")

	// 函数体内允许出现的 selector（白名单）。任何新增方法调用都会让本门禁变红。
	allowed := map[string]string{
		"client":  "取 Redis 句柄",
		"SetNX":   "单命令写：NX 判定与 EX 设值一次完成",
		"Result":  "取 SetNX 的 (bool, error)",
		"Errorf":  "fmt.Errorf 包错误",
	}
	seen := map[string]int{}
	ast.Inspect(decls[0].Body, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			seen[sel.Sel.Name]++
		}
		return true
	})
	for name, n := range seen {
		_, ok := allowed[name]
		require.True(t, ok,
			"ConsumeCaptchaToken 出现白名单外的方法 %q（%d 次）：一次性消费只允许一条 SET NX，"+
				"换机制必须同时改本门禁（allowed 表）", name, n)
	}
	require.Equal(t, 1, seen["SetNX"],
		"必须恰 1 条 SetNX（读后写会让并发全部通过）：实际 %d 次", seen["SetNX"])

	// **钉死接收者链**：SetNX 必须直接挂在 `s.client` 上。
	//
	// 只按裸方法名白名单是不够的——同包内一个名叫 `SetNX` 的**方法**就是不可见自由区：
	//   func (s *Store) SetNX(...) (bool, error) { exists := ...; if exists {...}; ... }  // Exists+Set
	//   func (s *Store) ConsumeCaptchaToken(...) { return s.SetNX(...) }                 // 全绿
	// 对抗性评审实测这条 6 行旁路能让门禁与全部行为测试同时通过（白名单看到 "SetNX" 一次，
	// 且 `client` 只是"允许"不是"必须"）。所以判据必须落在**调用链形状**上。
	var setNX *ast.CallExpr
	ast.Inspect(decls[0].Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "SetNX" {
			setNX = call
		}
		return true
	})
	require.NotNil(t, setNX, "函数体内必须有一条 SetNX 调用")
	fn, ok := setNX.Fun.(*ast.SelectorExpr)
	require.True(t, ok)
	recv, ok := fn.X.(*ast.SelectorExpr)
	require.True(t, ok, "SetNX 必须直接挂在 <Store>.client 上，不得经过第二个方法或包级 helper")
	_, recvIsIdent := recv.X.(*ast.Ident)
	require.True(t, recvIsIdent && recv.Sel.Name == "client",
		"SetNX 的接收者必须是 <Store>.client（实际 %q）", recv.Sel.Name)
	require.Equal(t, 1, seen["client"],
		"函数体必须真的碰 s.client（只允许不必须 = 可绕）：实际 %d 次", seen["client"])

	// 只查 selector 不够：**包级 helper 调用是 Ident**，`if first { sideEffect(...) }` 能躲过
	// 上面那条（它在函数体里不产生任何 SelectorExpr）。所以直接调用也白名单化——目前
	// 只允许 captchaKey（拼 key），其余一律默认拒绝。
	allowedCalls := map[string]bool{"captchaKey": true}
	ast.Inspect(decls[0].Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if ident, ok := call.Fun.(*ast.Ident); ok {
			require.True(t, allowedCalls[ident.Name],
				"ConsumeCaptchaToken 出现白名单外的直接调用 %s(...)：包级 helper 会绕开 selector 白名单，"+
					"要加就同时改 allowedCalls", ident.Name)
		}
		return true
	})
}
