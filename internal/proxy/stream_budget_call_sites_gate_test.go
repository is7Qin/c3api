// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 流预算 ctx 调用点 AST 门禁（spec h7-budget-determinism §8 A6 / §5.2.1）。
//
// 为什么需要机械门：`(*Proxy).streamBudgetCtx` 是流式上游预算 ctx 的**唯一**
// 构造点——它同时是「生产语义唯一实现」与「测试注入预算到期事件」的缝。裸写回
// `context.WithTimeoutCause(ctx, p.cfg.UpstreamStreamTimeout, errGatewayUpstreamTimeout)`
// 会让缝**静默失效**：编译过、行为看起来一样（默认路径逐字等价），只有测试注入
// 不到、0b 出口命中退回墙钟竞速——没有任何行为用例会红。这正是本切片要消灭的
// 同类缺陷，所以判据不能只靠 grep 口头约定：
//
//  1. 全部**非测试**源里，裸 `context.WithTimeoutCause(_, p.cfg.UpstreamStreamTimeout, _)`
//     只允许出现 1 处，且必须在 `forward.go` 的 `(*Proxy).streamBudgetCtx` 方法体内
//     （测试文件可合法自建预算 ctx，不扫描）；
//  2. `p.streamBudgetCtx(` 调用点必须正好 8 处，且每个调用点落在既定的那 8 个
//     流式出口文件里（文件级 golden：少一处 ⇒ 某出口退回墙钟；多一处 ⇒ 新增出口
//     未登记）。新增/删除流式出口必须同步本门禁。
//
// 已知盲点（与既有 AST 门同类，spec §11 登记不阻断）：门禁只看实参形态，
// `d := p.cfg.UpstreamStreamTimeout; context.WithTimeoutCause(ctx, d, …)` 可绕过。

// streamBudgetCall 一次调用点（文件 / 所属函数 / 位置）。
type streamBudgetCall struct {
	file string
	fn   string
	pos  token.Position
}

// wantSeamCallSites 是 `p.streamBudgetCtx(` 调用的文件级 golden（今天 8 处，
// 一文件一处）：caller_anthropic / caller_chat / caller_responses /
// caller_converted / caller_images / caller_images_stream / caller_gemini /
// codex_responses_http。
var wantSeamCallSites = map[string]int{
	"caller_anthropic.go":     1,
	"caller_chat.go":          1,
	"caller_converted.go":     1,
	"caller_gemini.go":        1,
	"caller_images.go":        1,
	"caller_images_stream.go": 1,
	"caller_responses.go":     1,
	"codex_responses_http.go": 1,
}

// wantBareBudgetCall 是唯一允许的裸预算 ctx 构造点（方法的默认实现）。
var wantBareBudgetCall = streamBudgetCall{file: "forward.go", fn: "streamBudgetCtx"}

// TestStreamBudgetCallSitesFunnelThroughSeam 门禁主体：扫描 internal/proxy 全部
// 非测试源，两条判据 + 一个「门禁没空转」的正向锚。
func TestStreamBudgetCallSitesFunnelThroughSeam(t *testing.T) {
	files := proxySourceFiles(t)
	require.Positive(t, len(files), "internal/proxy 非测试源为 0：门禁在空转")

	var bare, seam []streamBudgetCall
	for _, path := range files {
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err, "解析 %s", path)
		b, s := collectStreamBudgetCalls(fset, af)
		bare = append(bare, b...)
		seam = append(seam, s...)
	}

	violations := checkStreamBudgetCalls(bare, seam, wantBareBudgetCall, wantSeamCallSites)
	require.Empty(t, violations, "流预算 ctx 调用点违例（共 %d 条）：%s", len(violations), strings.Join(violations, "；"))

	// 门禁没空转：既见到那 1 处默认实现，也见到 8 处 seam 调用。
	require.Len(t, bare, 1, "恰好 1 处裸预算 ctx 构造（默认实现），实际 %d 处", len(bare))
	require.Len(t, seam, wantSeamCallSiteTotal(), "seam 调用点数量漂移（实际 %d）", len(seam))

	// 正向锚（防「门禁只在小样本上绿」）：唯一那处裸构造就是默认实现本身。
	require.Equal(t, wantBareBudgetCall.file, bare[0].file)
	require.Equal(t, wantBareBudgetCall.fn, bare[0].fn)

	t.Logf("seam 调用点清单（%d 个 文件|函数）：%s", len(seam), strings.Join(streamBudgetCallNames(seam), "; "))
}

// TestStreamBudgetCallSitesGateRejectsBypass 门禁红/绿自证（机械可复验，不靠人手
// 改生产代码）：合成源码覆盖 5 个红例（另一出口裸写回、默认实现搬出
// streamBudgetCtx、seam 调用点少一处、seam 落到未登记文件、零 seam 调用点）+
// 2 个绿例（合法形态；**近似字段名** p.cfg.UpstreamTimeout 不得误伤）。两个方向
// 都要钉住：只证「该红的红」不证「该绿的绿」，门禁就会靠放宽 golden 通过。
func TestStreamBudgetCallSitesGateRejectsBypass(t *testing.T) {
	base := strings.Join([]string{
		"package proxy",
		"",
		"func (p *Proxy) streamBudgetCtx(ctx context.Context) (context.Context, context.CancelFunc) {",
		"	return context.WithTimeoutCause(ctx, p.cfg.UpstreamStreamTimeout, errGatewayUpstreamTimeout)",
		"}",
		"",
		"func (p *Proxy) a(ctx context.Context) {",
		"	ctx, cancel := p.streamBudgetCtx(ctx)",
		"	_ = cancel",
		"	_ = ctx",
		"}",
		"",
		"func (p *Proxy) b(ctx context.Context) {",
		"	ctx, cancel := p.streamBudgetCtx(ctx)",
		"	_ = cancel",
		"	_ = ctx",
		"}",
	}, "\n")

	parse := func(t *testing.T, src string) ([]streamBudgetCall, []streamBudgetCall) {
		t.Helper()
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, "synthetic.go", src, 0)
		require.NoError(t, err)
		return collectStreamBudgetCalls(fset, af)
	}
	allow := map[string]int{"synthetic.go": 2}
	wantBare := streamBudgetCall{file: "synthetic.go", fn: "streamBudgetCtx"}

	// 绿：1 处默认实现（在方法体内）+ 2 处 seam 调用。
	bare, seam := parse(t, base)
	require.Empty(t, checkStreamBudgetCalls(bare, seam, wantBare, allow), "合法形态（默认实现 + seam 调用）不得报违规")

	// 绿②：**近似字段名不得误伤**。`context.WithTimeoutCause(ctx, p.cfg.UpstreamTimeout, …)`
	// 是**非流式**上游超时（`UpstreamTimeout`），不是流预算（`UpstreamStreamTimeout`）：
	// 判据只认后者这个字面选择器，前者在任何出口都合法。这条同时证明门禁没有把
	// "所有 WithTimeoutCause" 一刀切——那种判据在真实仓库上必然红，只能靠放宽
	// golden 消肿（正是自证矩阵要防的空转）。
	nearName := strings.Replace(base, "func (p *Proxy) b(ctx context.Context) {\n",
		"func (p *Proxy) b(ctx context.Context) {\n"+
			"\tctx2, cancel2 := context.WithTimeoutCause(ctx, p.cfg.UpstreamTimeout, errGatewayUpstreamTimeout)\n"+
			"\t_ = cancel2\n\t_ = ctx2\n", 1)
	require.NotEqual(t, base, nearName, "绿例锚点必须命中（否则本绿例在空转）")
	bare, seam = parse(t, nearName)
	require.Empty(t, checkStreamBudgetCalls(bare, seam, wantBare, allow),
		"近似字段名 p.cfg.UpstreamTimeout（非流式上游超时）不得被判成流预算构造")
	require.Len(t, bare, 1, "近似字段名构造不得进入裸预算判据（只应剩 streamBudgetCtx 那 1 处）")

	// 红①：另一个出口裸写回预算 ctx（seam 静默失效的等价形态）。
	mutated := strings.Replace(base,
		"\tctx, cancel := p.streamBudgetCtx(ctx)",
		"\tctx, cancel := context.WithTimeoutCause(ctx, p.cfg.UpstreamStreamTimeout, errGatewayUpstreamTimeout)",
		1)
	bare, seam = parse(t, mutated)
	require.NotEmpty(t, checkStreamBudgetCalls(bare, seam, wantBare, allow), "第二个裸预算 ctx 构造必须红")

	// 红②：默认实现被搬出 streamBudgetCtx 方法（缝不再是唯一实现）。
	moved := strings.Replace(base, "func (p *Proxy) streamBudgetCtx(ctx context.Context) (context.Context, context.CancelFunc) {",
		"func (p *Proxy) notTheSeam(ctx context.Context) (context.Context, context.CancelFunc) {", 1)
	bare, seam = parse(t, moved)
	require.NotEmpty(t, checkStreamBudgetCalls(bare, seam, wantBare, allow), "默认实现不在 streamBudgetCtx 内必须红")

	// 红③：少一处 seam 调用点（某流式出口退回裸写/自建预算）。
	bare, seam = parse(t, strings.Replace(base,
		"\tctx, cancel := p.streamBudgetCtx(ctx)\n\t_ = cancel\n\t_ = ctx\n}\n",
		"\tctx, cancel := context.WithCancel(ctx)\n\t_ = cancel\n\t_ = ctx\n}\n", 1))
	require.NotEmpty(t, checkStreamBudgetCalls(bare, seam, wantBare, allow),
		"seam 调用少一处（golden 2 实际 1）必须红：某出口退回了自建预算 ctx")

	// 红④：seam 调用点落到未登记文件（新增出口未同步门禁）。
	require.NotEmpty(t, checkStreamBudgetCalls(nil, []streamBudgetCall{{file: "brand_new_caller.go", fn: "call"}},
		wantBare, nil), "未登记文件的 seam 调用点必须红")

	// 红⑤：一处 seam 都没有（缝被彻底旁路）。
	require.NotEmpty(t, checkStreamBudgetCalls(nil, nil, wantBare, nil), "零 seam 调用点必须红")
}

// checkStreamBudgetCalls 是唯一判据（自测矩阵与实仓扫描共用，不另写「看起来
// 等价」的规则）：返回违规描述列表（空 = 通过）。
func checkStreamBudgetCalls(bare, seam []streamBudgetCall, wantBare streamBudgetCall, wantSeam map[string]int) []string {
	var violations []string
	if len(bare) != 1 {
		violations = append(violations, "裸 context.WithTimeoutCause(_, p.cfg.UpstreamStreamTimeout, _) 实际 "+
			strconv.Itoa(len(bare))+" 处（只允许 1 处：(*Proxy).streamBudgetCtx 的默认实现）")
	}
	for _, call := range bare {
		if call.file != wantBare.file || call.fn != wantBare.fn {
			violations = append(violations, call.pos.String()+"：裸预算 ctx 构造不在 "+
				wantBare.file+" 的 "+wantBare.fn+" 内（缝被旁路，测试注入不到预算到期事件）")
		}
	}
	perFile := map[string]int{}
	for _, call := range seam {
		perFile[call.file]++
	}
	total := 0
	for file, want := range wantSeam {
		total += want
		if got := perFile[file]; got != want {
			violations = append(violations, file+"：p.streamBudgetCtx 调用点 "+strconv.Itoa(got)+" 处 != golden "+
				strconv.Itoa(want)+" 处（流式出口必须经 seam 取预算 ctx）")
		}
	}
	for file, got := range perFile {
		if _, ok := wantSeam[file]; !ok {
			violations = append(violations, file+"：新增的 p.streamBudgetCtx 调用点 "+strconv.Itoa(got)+
				" 处未登记（新增流式出口必须同步本门禁）")
		}
	}
	if total != len(seam) {
		violations = append(violations, "p.streamBudgetCtx 调用点总数 "+strconv.Itoa(len(seam))+" 处 != golden "+
			strconv.Itoa(total)+" 处")
	}
	sort.Strings(violations)
	return violations
}

// collectStreamBudgetCalls 扫一个文件的两类调用点：裸预算 ctx 构造（第二实参形如
// p.cfg.UpstreamStreamTimeout）与 p.streamBudgetCtx 调用。
func collectStreamBudgetCalls(fset *token.FileSet, af *ast.File) (bare, seam []streamBudgetCall) {
	file := filepath.Base(fset.Position(af.Pos()).Filename)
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
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "WithTimeoutCause":
				if !isPkgIdent(sel.X, "context") {
					return true
				}
				if len(call.Args) < 2 || !isStreamTimeoutField(call.Args[1]) {
					return true
				}
				bare = append(bare, streamBudgetCall{file: file, fn: fn.Name.Name, pos: fset.Position(call.Pos())})
			case "streamBudgetCtx":
				// 只认 `p.streamBudgetCtx(...)`：接收者必须是方法接收者标识 p
				// （别的名字意味着有人在别处又造了一个预算来源）。
				if !isPkgIdent(sel.X, "p") {
					return true
				}
				seam = append(seam, streamBudgetCall{file: file, fn: fn.Name.Name, pos: fset.Position(call.Pos())})
			}
			return true
		})
	}
	return bare, seam
}

// isPkgIdent 判定表达式是给定名字的裸标识符（context / p）。
func isPkgIdent(expr ast.Expr, name string) bool {
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == name
}

// isStreamTimeoutField 判定表达式是 p.cfg.UpstreamStreamTimeout（流式预算字段；
// 非流的 p.cfg.UpstreamTimeout 不命中）。
func isStreamTimeoutField(expr ast.Expr) bool {
	outer, ok := expr.(*ast.SelectorExpr)
	if !ok || outer.Sel.Name != "UpstreamStreamTimeout" {
		return false
	}
	inner, ok := outer.X.(*ast.SelectorExpr)
	if !ok || inner.Sel.Name != "cfg" {
		return false
	}
	return isPkgIdent(inner.X, "p")
}

// wantSeamCallSiteTotal 是 golden 的总调用点数（一文件一处 ⇒ 8）。
func wantSeamCallSiteTotal() int {
	total := 0
	for _, n := range wantSeamCallSites {
		total += n
	}
	return total
}

// streamBudgetCallNames 渲染「文件|函数」清单（日志用）。
func streamBudgetCallNames(calls []streamBudgetCall) []string {
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.file+"|"+c.fn)
	}
	sort.Strings(out)
	return out
}
