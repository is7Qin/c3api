// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 观测出口「单点收敛」AST 门禁（spec `dispatch-observation-release` A6 / D2）。
//
// 为什么需要机械门：`observeDispatchOutcome` 是 handled=true 终态的**唯一**收敛点
// ——「有 owner 观测 ⇒ 由 AttemptObserver.Complete/Cancel 裁决；无 owner 观测 ⇒
// 由 outcome.Validate 裁决；两条腿共用**唯一**的 `if err != nil` 出口、MarkResult
// 严格排在其后」。出口自己再写一份 `Validate` 早退（`emitCodexOutcome` /
// `emitSearchOutcome` 的历史形态）会把这个不变量拆成两份判据，而且**行为用例不
// 一定红**：`d != nil` 时出口的早退与收敛点的 Complete 拒收对同一个非法 outcome
// 会得出同一个「拒绝」，计数也照样 +1——只有 `d == nil`（直接调 caller、不经
// loop）这条腿才露馅，而那正是最不容易被 e2e 覆盖的形态。
//
// 两条判据：
//  1. `emitCodexOutcome` / `emitSearchOutcome` 的函数体内**没有** `Validate` 调用，
//     且**恰好一次** `p.observeDispatchOutcome(`（出口不判据、也不旁路收敛点）；
//  2. 全部非测试源里 `p.noteObservationRejected(` 调用**恰好 3 处**（收敛点 1 +
//     分类缝 2），且分布是 golden——多一处就是有人复制了计数点。
//
// 已知盲点（与既有 AST 门同类）：判据只看实参/选择器形态，
// `v := outcome.Validate; _ = v()` 或把逻辑搬进被测出口调用的辅助函数可绕过。
// 前者的变体在仓内从未出现（Validate 只以直接调用形态出现），后者仍是「同一个
// 函数体内没有 Validate」的字面满足——真要绕开需要刻意为之，届时行为用例
// （A2 三条腿）仍会亮，不指望本门单独兜底。

// observationOutletFuncs 是把合法性判据交给收敛点的两个出口。
var observationOutletFuncs = []string{"emitCodexOutcome", "emitSearchOutcome"}

// wantObservationOutletSeam 是出口内 `p.observeDispatchOutcome(` 的文件级 golden
// （今天两个出口各一处，一文件一处）。
var wantObservationOutletSeam = map[string]int{
	"codex_responses_http.go": 1,
	"forward_search.go":       1,
}

// wantObservationRejectSites 是 `p.noteObservationRejected(` 调用的**函数级** golden：
// 收敛点 1 处 + 分类缝 2 处（Complete / Cancel 两条出口）。计数点被复制一份 ⇒ 4 处。
var wantObservationRejectSites = map[string]int{
	"observeDispatchOutcome": 1,
	"observeDispatchFailure": 2,
}

// observationCall 一次调用点（文件 / 所属函数 / 位置）。
type observationCall struct {
	file string
	fn   string
	pos  token.Position
}

// TestObservationOutletSingleSeam 门禁主体：扫描 internal/proxy 全部非测试源，
// 两条判据 + 两个「门禁没空转」的正向锚。
func TestObservationOutletSingleSeam(t *testing.T) {
	files := proxySourceFiles(t)
	require.Positive(t, len(files), "internal/proxy 非测试源为 0：门禁在空转")

	declared := make([]string, 0, len(observationOutletFuncs))
	var validates, seams, sites []observationCall
	for _, path := range files {
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err, "解析 %s", path)
		d, v, s, r := collectObservationCalls(fset, af)
		declared = append(declared, d...)
		validates = append(validates, v...)
		seams = append(seams, s...)
		sites = append(sites, r...)
	}

	violations := checkObservationOutlets(declared, validates, seams, sites,
		wantObservationOutletSeam, wantObservationRejectSites)
	require.Empty(t, violations, "观测出口收敛违例（共 %d 条）：%s", len(violations), strings.Join(violations, "；"))

	// 门禁没空转：两个出口都被真的找到，计数点总数与 golden 相等。
	for _, name := range observationOutletFuncs {
		require.Contains(t, declared, name, "出口 %s 必须存在（改名/删除要同步本门禁）", name)
	}
	require.Len(t, validates, 0, "出口函数体内不得有 Validate 调用")
	require.Len(t, seams, wantObservationSeamTotal(), "出口 → 收敛点的调用点数量漂移（实际 %d）", len(seams))
	require.Len(t, sites, wantObservationRejectTotal(), "p.noteObservationRejected 调用点数量漂移（实际 %d）", len(sites))

	t.Logf("收敛点调用清单（%d 个 文件|函数）：%s", len(seams), strings.Join(observationCallNames(seams), "; "))
	t.Logf("拒收计数点清单（%d 个 文件|函数）：%s", len(sites), strings.Join(observationCallNames(sites), "; "))
}

// TestObservationOutletGateRejectsBypass 门禁红/绿自证（机械可复验，不靠人手改生产
// 代码）：一串 `green` 合成源码覆盖 **1 个绿例 + 3 个红例**——绿例是合法形态（出口只调
// 收敛点，`d == nil` 的 Validate 只在收敛点自身出现不算违例），红例是它的三处变异：
// 红①任一出口把 Validate 早退改回（判据重新变成两份）、红②把计数点复制一份
// （`noteObservationRejected` 4 处）、红③出口旁路收敛点（观测事实静默消失，文件级
// seam golden 不符）。两个方向都要钉住：只证「该红的红」不证「该绿的绿」，门禁就会
// 靠放宽 golden 通过。
func TestObservationOutletGateRejectsBypass(t *testing.T) {
	green := strings.Join([]string{
		"package proxy",
		"",
		"func emitCodexOutcome(ctx context.Context, p *Proxy, o AttemptOutcome) {",
		"	p.observeDispatchOutcome(ctx, o, nil)",
		"}",
		"",
		"func emitSearchOutcome(ctx context.Context, p *Proxy, o AttemptOutcome) {",
		"	p.observeDispatchOutcome(ctx, o, nil)",
		"}",
		"",
		"func (p *Proxy) observeDispatchOutcome(ctx context.Context, o AttemptOutcome) {",
		"	if err := o.Validate(); err != nil {",
		"		p.noteObservationRejected(o, err)",
		"	}",
		"}",
		"",
		"func (p *Proxy) observeDispatchFailure(ctx context.Context, d *dispatchObservation) {",
		"	p.noteObservationRejected(o, err)",
		"	p.noteObservationRejected(o, err)",
		"}",
	}, "\n")

	parse := func(t *testing.T, src string) ([]string, []observationCall, []observationCall, []observationCall) {
		t.Helper()
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, "synthetic.go", src, 0)
		require.NoError(t, err)
		return collectObservationCalls(fset, af)
	}
	seamGolden := map[string]int{"synthetic.go": 2}
	check := func(src string) []string {
		declared, v, s, r := parse(t, src)
		return checkObservationOutlets(declared, v, s, r, seamGolden, wantObservationRejectSites)
	}

	// 绿①：出口只调收敛点；`Validate` 只出现在收敛点自身（这是 d == nil 的唯一判据，
	// 不许被当成「出口早退」误伤）；计数点 1 + 2。
	require.Empty(t, check(green), "合法形态（出口不判据、收敛点 1 处 Validate、计数点 3 处）不得报违规")

	// 红①：任一出口把 Validate 早退改回（历史形态）⇒ 判据重新变成两份，必红。
	restored := strings.Replace(green,
		"func emitCodexOutcome(ctx context.Context, p *Proxy, o AttemptOutcome) {\n\tp.observeDispatchOutcome(ctx, o, nil)\n}",
		"func emitCodexOutcome(ctx context.Context, p *Proxy, o AttemptOutcome) {\n"+
			"\tif err := o.Validate(); err != nil {\n"+
			"\t\tp.noteObservationRejected(o, err)\n"+
			"\t\treturn\n"+
			"\t}\n"+
			"\tp.observeDispatchOutcome(ctx, o, nil)\n"+
			"}", 1)
	require.NotEqual(t, green, restored, "红例①锚点必须命中（否则本红例在空转）")
	require.NotEmpty(t, check(restored), "出口写回 Validate 早退必须红")

	// 红②：把计数点复制一份（收敛点里再抄一次 noteObservationRejected）⇒ 4 处。
	duplicated := strings.Replace(green,
		"\t\tp.noteObservationRejected(o, err)\n\t}\n}",
		"\t\tp.noteObservationRejected(o, err)\n\t}\n\tp.noteObservationRejected(o, err)\n}", 1)
	require.NotEqual(t, green, duplicated, "红例②锚点必须命中（否则本红例在空转）")
	require.NotEmpty(t, check(duplicated), "复制计数点必须红（「唯一计数」是一句可验证的话）")

	// 红③：出口旁路收敛点（既不 Validate 也不完成观测）⇒ 文件级 seam golden 不符。
	bypassed := strings.Replace(green,
		"func emitSearchOutcome(ctx context.Context, p *Proxy, o AttemptOutcome) {\n\tp.observeDispatchOutcome(ctx, o, nil)\n}",
		"func emitSearchOutcome(ctx context.Context, p *Proxy, o AttemptOutcome) {\n\t_ = o\n}", 1)
	require.NotEqual(t, green, bypassed, "红例③锚点必须命中")
	require.NotEmpty(t, check(bypassed), "出口旁路收敛点必须红（观测事实静默消失）")
}

// checkObservationOutlets 是唯一判据（自测矩阵与实仓扫描共用，不另写「看起来
// 等价」的规则）：返回违规描述列表（空 = 通过）。
func checkObservationOutlets(declared []string, validates, seams, sites []observationCall,
	wantSeams map[string]int, wantSites map[string]int,
) []string {
	var violations []string
	for _, name := range observationOutletFuncs {
		if !slices.Contains(declared, name) {
			violations = append(violations, "出口函数 "+name+" 不存在（改名/删除必须同步本门禁与收敛点）")
		}
	}
	for _, call := range validates {
		violations = append(violations, call.pos.String()+"：出口 "+call.fn+
			" 函数体内出现 Validate 调用（判据必须唯一在 observeDispatchOutcome）")
	}
	seamPerFile := map[string]int{}
	for _, call := range seams {
		seamPerFile[call.file]++
	}
	seamTotal := 0
	for file, want := range wantSeams {
		seamTotal += want
		if got := seamPerFile[file]; got != want {
			violations = append(violations, file+"：p.observeDispatchOutcome 调用点 "+strconv.Itoa(got)+
				" 处 != golden "+strconv.Itoa(want)+" 处（出口必须直接进收敛点）")
		}
	}
	for file, got := range seamPerFile {
		if _, ok := wantSeams[file]; !ok {
			violations = append(violations, file+"：出口里的 p.observeDispatchOutcome 调用点 "+strconv.Itoa(got)+
				" 处未登记（新增出口必须同步本门禁）")
		}
	}
	if seamTotal != len(seams) {
		violations = append(violations, "出口 → 收敛点调用点总数 "+strconv.Itoa(len(seams))+" 处 != golden "+
			strconv.Itoa(seamTotal)+" 处")
	}

	sitePerFn := map[string]int{}
	for _, call := range sites {
		sitePerFn[call.fn]++
	}
	siteTotal := 0
	for fn, want := range wantSites {
		siteTotal += want
		if got := sitePerFn[fn]; got != want {
			violations = append(violations, "函数 "+fn+" 的 p.noteObservationRejected 调用点 "+
				strconv.Itoa(got)+" 处 != golden "+strconv.Itoa(want)+" 处")
		}
	}
	for fn, got := range sitePerFn {
		if _, ok := wantSites[fn]; !ok {
			violations = append(violations, "函数 "+fn+"：新增的 p.noteObservationRejected 调用点 "+
				strconv.Itoa(got)+" 处未登记（计数点只允许收敛点 1 + 分类缝 2）")
		}
	}
	if siteTotal != len(sites) {
		violations = append(violations, "p.noteObservationRejected 调用点总数 "+strconv.Itoa(len(sites))+
			" 处 != golden "+strconv.Itoa(siteTotal)+" 处（复制计数点即红）")
	}
	sort.Strings(violations)
	return violations
}

// collectObservationCalls 扫一个文件的三类事实：出口函数的声明名、出口体内的
// Validate 调用、出口体内的 p.observeDispatchOutcome 调用，以及（任意函数体内的）
// p.noteObservationRejected 调用。
func collectObservationCalls(fset *token.FileSet, af *ast.File) (declared []string, validates, seams, sites []observationCall) {
	file := filepath.Base(fset.Position(af.Pos()).Filename)
	for _, decl := range af.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		name := fn.Name.Name
		outlet := slices.Contains(observationOutletFuncs, name)
		if outlet {
			declared = append(declared, name)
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
			pos := fset.Position(call.Pos())
			switch sel.Sel.Name {
			case "Validate":
				// 判据唯一性：出口自己判据即 Violation（收敛点里的 Validate 合法）。
				if outlet {
					validates = append(validates, observationCall{file: file, fn: name, pos: pos})
				}
			case "observeDispatchOutcome":
				if outlet && isPkgIdent(sel.X, "p") {
					seams = append(seams, observationCall{file: file, fn: name, pos: pos})
				}
			case "noteObservationRejected":
				// 计数点只认 `p.noteObservationRejected(`：接收者必须是方法接收者 p
				// （函数声明 `func (p *Proxy) noteObservationRejected(` 不是 CallExpr，
				// 天然不进本判据）。
				if isPkgIdent(sel.X, "p") {
					sites = append(sites, observationCall{file: file, fn: name, pos: pos})
				}
			}
			return true
		})
	}
	return declared, validates, seams, sites
}

// wantObservationSeamTotal 是出口 → 收敛点调用点的 golden 总数。
func wantObservationSeamTotal() int {
	total := 0
	for _, n := range wantObservationOutletSeam {
		total += n
	}
	return total
}

// wantObservationRejectTotal 是 `p.noteObservationRejected(` 计数的 golden 总数（3）。
func wantObservationRejectTotal() int {
	total := 0
	for _, n := range wantObservationRejectSites {
		total += n
	}
	return total
}

// observationCallNames 渲染「文件|函数」清单（日志用）。
func observationCallNames(calls []observationCall) []string {
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.file+"|"+c.fn)
	}
	sort.Strings(out)
	return out
}
