// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

// **A+ 层：EffectiveMultiplier 内联契约的源码形状门**（X5/X18）。
//
// 包装形态是**负载-bearing 的事实**，此前只由 balances.go 的注释 + 一次手工
// `-gcflags='-m=2'` 守着：包装一旦长出一条早退/赋值，inline cost 重新超预算
// （A 变体 145），`forward.go` 与 `pipeline.go` 两个热调用点退化为真实 CALL ⇒
// **所有请求 +1.8–2.1ns 且全套测试绿**（B 层 perf 门只测 org 路径比值，A 层调用点
// 门只冻结调用点集合，都看不见包装形状）。
//
// 本门判据是**形状**，不是 ns（绝对时间不进默认测试遍，避免编译期/机器噪声假红）：
//   - `EffectiveMultiplier` 方法体恰好 1 条语句：`return effectiveMultiplierFull(b.mult.Load(), …)`；
//   - 实参 = 快照 Load + 本方法的两个入参原样透传（早退/map 读/分支都必须留在 full）；
//   - `effectiveMultiplierFull` 定义带 `//go:noinline`（否则编译器可把它内联回包装，
//     cost 回到 A 变体）且不是一行桩（完整判定必须还在它里面）。
//
// 为什么这里是门而不是基准：inline cost 的数值随编译器版本漂移（`-m=2` 的 cost
// 不是稳定 API），而「包装只做 Load + 委托 + full 带 noinline」是四个实测变体里
// 唯一可静态判定的部分——它恰好就是那次手工 `-m=2` 检查要证明的形态。
//
// 变异验证（报告 round3）：往包装里加一行 `if userID == 0 { return 10000 }` 或
// 任何赋值 ⇒ 本门红；删 `//go:noinline` ⇒ 本门红。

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

func TestEffectiveMultiplierStaysThin(t *testing.T) {
	f := parseBalancesFile(t)

	wrapper := findMethodDecl(t, f, "EffectiveMultiplier", "Balances")
	require.NotNil(t, wrapper.Body, "EffectiveMultiplier 必须有函数体")

	// ① 包装体恰好一条语句，且是一条 return。
	require.Len(t, wrapper.Body.List, 1,
		"EffectiveMultiplier 必须是薄包装：函数体只允许 1 条语句（当前 %d 条）。\n"+
			"任何早退/map 读/赋值都会抬高 inline cost、让两个热调用点退化为真实 CALL（对所有请求 +1.8–2.1ns）。\n"+
			"完整判定请留在 //go:noinline 的 effectiveMultiplierFull 里（见 balances.go 注释 / 报告 X5）。",
		len(wrapper.Body.List))
	ret, ok := wrapper.Body.List[0].(*ast.ReturnStmt)
	require.True(t, ok, "EffectiveMultiplier 的唯一语句必须是 `return effectiveMultiplierFull(...)`")

	// ② return 恰好一个表达式：对 effectiveMultiplierFull 的一次直接调用。
	require.Len(t, ret.Results, 1, "包装只允许返回一个表达式（不得先算局部变量再返回）")
	call, ok := ret.Results[0].(*ast.CallExpr)
	require.True(t, ok, "包装的返回值必须直接是 effectiveMultiplierFull(...) 调用")
	callee, ok := call.Fun.(*ast.Ident)
	require.True(t, ok && callee.Name == "effectiveMultiplierFull",
		"包装只允许调用 effectiveMultiplierFull（子包/别名的同义调用会让 noinline 约束失守）")

	// ③ 实参形状：快照 Load + 本方法两个入参原样透传（不许多算/少算）。
	require.Len(t, call.Args, 3, "effectiveMultiplierFull 必须恰好收 (快照, userID, groupID)")
	recvName, paramNames := mustRecvAndParams(t, wrapper)
	require.Len(t, paramNames, 2)

	loadCall, ok := call.Args[0].(*ast.CallExpr)
	require.True(t, ok, "第一个实参必须是快照 Load 调用，形如 b.mult.Load()")
	loadSel, ok := loadCall.Fun.(*ast.SelectorExpr)
	require.True(t, ok && loadSel.Sel.Name == "Load", "第一个实参必须调用 .Load()")
	require.Empty(t, loadCall.Args, "快照 Load 不得带参数（atomic.Pointer.Load）")
	multSel, ok := loadSel.X.(*ast.SelectorExpr)
	require.True(t, ok, "第一个实参必须是字段选择形如 %s.mult.Load()", recvName)
	require.Equal(t, recvName, identName(multSel.X), "快照必须从方法接收者取（不得换第二份快照来源）")
	require.Equal(t, "mult", multSel.Sel.Name, "快照字段必须是 b.mult（倍率视图的唯一来源）")

	for i, want := range paramNames {
		require.Equal(t, want, identName(call.Args[i+1]),
			"第 %d 个实参必须原样透传方法入参 %s（包装不得在委托前处理它）", i+1, want)
	}

	// ④ 被包装的那一半必须带 //go:noinline 且仍有完整判定（不是一行桩）。
	full := findFuncDecl(t, f, "effectiveMultiplierFull")
	require.NotNil(t, full.Body, "effectiveMultiplierFull 必须有函数体")
	require.True(t, hasNoinlineDirective(full),
		"effectiveMultiplierFull 必须带 `//go:noinline`：允许编译器内联它，包装的 inline cost 会重新超预算，\n"+
			"两个热调用点退化为真实 CALL（A 变体实测 145）。规则与理由见 balances.go 该函数注释。")
	require.GreaterOrEqual(t, len(full.Body.List), 3,
		"effectiveMultiplierFull 不得被抽空成一行桩：完整判定（assignment 早退/组织授予/组默认）必须留在它里面")
}

// parseBalancesFile 解析生产文件 balances.go（本门只审这一个文件里的两个定义）。
func parseBalancesFile(t *testing.T) *ast.File {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller(0) 必须可用")
	path := filepath.Join(filepath.Dir(self), "balances.go")
	require.FileExists(t, path, "内联契约门定位不到 balances.go（搬迁必须同步本门）")
	src, err := os.ReadFile(path)
	require.NoError(t, err)
	f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.ParseComments)
	require.NoError(t, err)
	return f
}

// findMethodDecl 定位带接收者的方法（同文件内唯一）。
func findMethodDecl(t *testing.T, f *ast.File, name, recvType string) *ast.FuncDecl {
	t.Helper()
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || fn.Name.Name != name {
			continue
		}
		if recvTypeName(fn) == recvType {
			return fn
		}
	}
	t.Fatalf("未找到 %s.%s 的定义（改名/搬文件必须同步 TestEffectiveMultiplierStaysThin）", recvType, name)
	return nil
}

// findFuncDecl 定位同包普通函数（同文件内唯一）。
func findFuncDecl(t *testing.T, f *ast.File, name string) *ast.FuncDecl {
	t.Helper()
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Recv == nil && fn.Name.Name == name {
			return fn
		}
	}
	t.Fatalf("未找到 %s 的定义（改名/搬文件必须同步 TestEffectiveMultiplierStaysThin）", name)
	return nil
}

// recvTypeName 返回接收者类型名（去掉 * 与泛型索引）。
func recvTypeName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return ""
	}
	switch t := fn.Recv.List[0].Type.(type) {
	case *ast.StarExpr:
		if id, ok := t.X.(*ast.Ident); ok {
			return id.Name
		}
	case *ast.Ident:
		return t.Name
	}
	return ""
}

// mustRecvAndParams 返回接收者名与入参名（顺序）。
func mustRecvAndParams(t *testing.T, fn *ast.FuncDecl) (string, []string) {
	t.Helper()
	recv := ""
	if fn.Recv != nil && len(fn.Recv.List) > 0 && len(fn.Recv.List[0].Names) > 0 {
		recv = fn.Recv.List[0].Names[0].Name
	}
	require.NotEmpty(t, recv, "%s 必须有具名接收者（本门按接收者名断言快照来源）", fn.Name.Name)
	params := make([]string, 0, len(fn.Type.Params.List))
	for _, field := range fn.Type.Params.List {
		require.NotEmpty(t, field.Names, "%s 的每个参数必须命名（本门按名字断言透传）", fn.Name.Name)
		for _, name := range field.Names {
			params = append(params, name.Name)
		}
	}
	return recv, params
}

// identName 取 Ident 名（非 Ident 返回 ""）。
func identName(expr ast.Expr) string {
	if id, ok := expr.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// hasNoinlineDirective 判断函数 Doc 注释组里是否有 `//go:noinline`。
func hasNoinlineDirective(fn *ast.FuncDecl) bool {
	if fn.Doc == nil {
		return false
	}
	for _, c := range fn.Doc.List {
		if c.Text == "//go:noinline" {
			return true
		}
	}
	return false
}
