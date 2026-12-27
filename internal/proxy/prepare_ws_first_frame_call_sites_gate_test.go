// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// prepareWSFirstFrame 调用点 AST 门禁。
//
// 目的：WS 首帧预处理已收敛为**唯一函数**（模型改写 → stripTier → 强制档位
// 注入）。四处生产调用点（复核 / codex / BPS / typed）的 applyStrip 实参是车道现状的
// 机械编码：codex 面无 strip 执行点（false）；BPS/typed 为 true。漏传/传错
// applyStrip 或绕开 helper 自行拼首帧，行为测试不一定红（例如 strip 策略在
// codex 车道本就不执行）——本门禁把错位变成机械红：
//
//  1. 每次 prepareWSFirstFrame(...) 必须传满 4 个实参，前三实参是 st / sel /
//     reqModel 三个标识符（不得传别的表达式）；
//  2. 第 4 实参必须是 true/false 字面量，且 golden = codex 两处 false、
//     BPS/typed 两处 true；
//  3. 生产调用点计数 golden（HandleResponsesWS 一处复核，wsAttempt.call 三处普通派发）；
//     新增/删除调用点必须同步本门禁。
//
// 与 relayws_call_sites_gate_test.go 同款结构：实仓扫描 + 合成源码自证。

// prepareWSFirstFrameCallSite 一次生产代码里的 prepareWSFirstFrame 调用。
type prepareWSFirstFrameCallSite struct {
	file string
	fn   string
	pos  token.Position
	args []ast.Expr
}

// prepareWSFirstFrameWantArity 是 prepareWSFirstFrame 的形参数。
const prepareWSFirstFrameWantArity = 4

// prepareWSFirstFrameCallSitesGolden 生产调用点的 applyStrip golden（按源码顺序）：
// 到期复核与普通 Codex 均不 strip；BPS / typed 保持 strip。
var prepareWSFirstFrameCallSitesGolden = []struct{ fn, strip string }{
	{"HandleResponsesWS", "false"}, {"call", "false"}, {"call", "true"}, {"call", "true"},
}

// prepareWSFirstFrameWantFile 四处调用必须同住的首帧预处理文件。
const prepareWSFirstFrameWantFile = "caller_responses_ws.go"

// 自证样例使用普通派发调用点（wsAttempt.call）。
const prepareWSFirstFrameWantFn = "call"

// TestPrepareWSFirstFrameCallSites 门禁主体：实仓扫描 + 节点数/实参/车道 golden。
func TestPrepareWSFirstFrameCallSites(t *testing.T) {
	sites := collectPrepareWSFirstFrameCallSites(t)
	require.Len(t, sites, len(prepareWSFirstFrameCallSitesGolden),
		"生产代码 prepareWSFirstFrame 调用点数量漂移（实际 %d）：codex/BPS/typed 三车道必须都经唯一首帧预处理点", len(sites))

	violations := checkPrepareWSFirstFrameCallSites(sites)
	require.Empty(t, violations, "prepareWSFirstFrame 调用点违例（共 %d 条）：%s", len(violations), strings.Join(violations, "；"))

	for i, site := range sites {
		require.Equal(t, prepareWSFirstFrameWantFile, site.file, "调用点文件漂移")
		require.Equal(t, prepareWSFirstFrameCallSitesGolden[i].fn, site.fn, "调用点函数漂移")
		require.Equal(t, prepareWSFirstFrameCallSitesGolden[i].strip, site.args[3].(*ast.Ident).Name,
			"第 %d 处调用 applyStrip golden（codex=false / BPS=true / typed=true）", i+1)
	}
}

// checkPrepareWSFirstFrameCallSites 唯一判据（自测矩阵与实仓扫描共用）：返回违规
// 描述列表（空 = 通过）。
func checkPrepareWSFirstFrameCallSites(sites []prepareWSFirstFrameCallSite) []string {
	var violations []string
	for _, site := range sites {
		if len(site.args) != prepareWSFirstFrameWantArity {
			violations = append(violations, site.pos.String()+"：实参数 "+strconv.Itoa(len(site.args))+
				" != 形参数 "+strconv.Itoa(prepareWSFirstFrameWantArity)+"——首帧预处理必须传 (st, sel, reqModel, applyStrip)")
			continue
		}
		for i, want := range []string{"st", "sel", "reqModel"} {
			id, ok := site.args[i].(*ast.Ident)
			if !ok || id.Name != want {
				violations = append(violations, site.pos.String()+"：第 "+strconv.Itoa(i+1)+" 实参必须是 "+want)
			}
		}
		apply, ok := site.args[3].(*ast.Ident)
		if !ok || (apply.Name != "true" && apply.Name != "false") {
			violations = append(violations, site.pos.String()+"：第 4 实参 applyStrip 必须是 true/false 字面量")
		}
	}
	return violations
}

// collectPrepareWSFirstFrameCallSites 扫描 internal/proxy 全部**非测试**源，收集
// prepareWSFirstFrame 调用点（按函数体归属，记录文件/函数/位置/实参）。
func collectPrepareWSFirstFrameCallSites(t *testing.T) []prepareWSFirstFrameCallSite {
	t.Helper()
	var out []prepareWSFirstFrameCallSite
	for _, path := range proxySourceFiles(t) {
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err, "解析 %s", path)
		for _, decl := range af.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				id, ok := call.Fun.(*ast.Ident)
				if !ok || id.Name != "prepareWSFirstFrame" {
					return true
				}
				out = append(out, prepareWSFirstFrameCallSite{
					file: filepath.Base(fset.Position(call.Pos()).Filename),
					fn:   fn.Name.Name,
					pos:  fset.Position(call.Pos()),
					args: call.Args,
				})
				return true
			})
		}
	}
	return out
}

// TestPrepareWSFirstFrameCallSitesGateRejectsBypass 门禁红/绿自证（合成源码覆盖
// 四类违例，不靠人手删生产代码）：正例必须放行；缺参/非标识符实参/非法
// applyStrip 字面量必须红。
func TestPrepareWSFirstFrameCallSitesGateRejectsBypass(t *testing.T) {
	parse := func(t *testing.T, calls ...string) []prepareWSFirstFrameCallSite {
		t.Helper()
		var src strings.Builder
		src.WriteString("package proxy\n\nfunc synthetic(p *Proxy) {\n")
		for _, c := range calls {
			src.WriteString("\t" + c + "\n")
		}
		src.WriteString("}\n")
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, "synthetic.go", src.String(), 0)
		require.NoError(t, err)
		var out []prepareWSFirstFrameCallSite
		ast.Inspect(af, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			id, ok := call.Fun.(*ast.Ident)
			if !ok || id.Name != "prepareWSFirstFrame" {
				return true
			}
			out = append(out, prepareWSFirstFrameCallSite{
				file: prepareWSFirstFrameWantFile, fn: prepareWSFirstFrameWantFn,
				pos: fset.Position(call.Pos()), args: call.Args,
			})
			return true
		})
		return out
	}

	// 绿：三车道 golden 形态。
	valid := parse(t,
		"prepareWSFirstFrame(st, sel, reqModel, false)",
		"prepareWSFirstFrame(st, sel, reqModel, true)",
		"prepareWSFirstFrame(st, sel, reqModel, true)")
	require.Empty(t, checkPrepareWSFirstFrameCallSites(valid), "合法三车道调用不得报违规")
	require.Len(t, valid, 3)

	// 红①：缺 applyStrip 实参。
	short := parse(t, "prepareWSFirstFrame(st, sel, reqModel)")
	require.NotEmpty(t, checkPrepareWSFirstFrameCallSites(short), "缺 applyStrip 实参必须红")

	// 红②：首参不是 st（自行拼装首帧的等价形态）。
	bogusFirst := parse(t, "prepareWSFirstFrame(first, sel, reqModel, true)")
	require.NotEmpty(t, checkPrepareWSFirstFrameCallSites(bogusFirst), "首参非 st 必须红")

	// 红③：applyStrip 传变量而非字面量（车道现状必须在调用点显式）。
	nonLiteral := parse(t, "prepareWSFirstFrame(st, sel, reqModel, applyStrip)")
	require.NotEmpty(t, checkPrepareWSFirstFrameCallSites(nonLiteral), "applyStrip 非字面量必须红")

	// 红④：多传一个实参。
	long := parse(t, "prepareWSFirstFrame(st, sel, reqModel, true, extra)")
	require.NotEmpty(t, checkPrepareWSFirstFrameCallSites(long), "多余实参必须红")
}
