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
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 出站调用点 AST 门禁（spec custom-request-patch §7.1 评审 oracle I9 / momus I-D；
// §10 P5 把 probe 纳入同一门禁）。
//
// 目的：request_patch 的装饰器是**每一个**数据面出站点的必经之路。手写 call site
// 会漂（proxy 12 个 aiclient 出站调用 + 4 个 rawJSON 第 8 参 = 16 个装饰器接线位点，
// aiclient 侧含 rawJSON 内部的 RawPost 透传与 WS 的 ResponsesWSDial 拨号；probe 6 个
// factory 调用。WS 的 clientFrameHook 面另由 relayws_call_sites_gate_test.go 钉），
// 漏一个就是「配置对该上游静默失效」——没有任何行为测试会红。本门禁把「漏接线」
// 变成机械红：
//
//  1. 从 pkg/aiclient 生产代码**动态枚举**全部出站方法：Factory 上最后一个参数类型
//     是 func(*http.Request) 或 func(*websocket.DialOptions) 的导出方法（今天 6+1；
//     新增出站方法自动纳入，不改门禁即被测到）；
//  2. 扫描 **internal/proxy 与 internal/probe** 全部生产源文件（spec §7.1 的扫描集
//     写死这两个包）：这些方法的调用 + rawJSON（第 8 参装饰器）必须传够形参，且
//     **最后一个实参不是 nil**；
//  3. 显式 nil 只允许白名单（文件+函数+方法）：P4 把 WS 握手装饰器转正、P5 把 probe
//     6 个 factory 调用全部接上装饰器后**白名单为空集**——今天两个包的所有 aiclient
//     出站接线都传非 nil 装饰器；将来若某车道确需 nil，必须在此登记并写明理由；
//  4. 计数 golden：proxy 侧 aiclient 出站调用 13 处 + rawJSON 6 处、probe 侧 aiclient
//     出站调用 6 处。新增/删除调用点必须同步改门禁（spec 明确要求「不改门禁即红」）。
//     演进：gemini 原生直通接线（S1）13/5；gemini `:countTokens`（S2，spec
//     gemini-native-passthrough §5.3.2）在 `handleGeminiCountTokens` 多一个
//     `p.rawJSON` 调用点 ⇒ 13/6（方法集合仍 7 个：countTokens 复用唯一非流出栈）。
//
// P5 之前 probe 的 5 处显式 nil 是"阶段内待接"记录；接线完成后该记录与对应用例
// 成对删除——probe 从此与 proxy 同一条判据。

// outboundMethod 从 pkg/aiclient 动态枚举出来的出站方法（名字 → 形参数）。
type outboundMethod struct {
	name  string
	arity int
}

// egressCallSite 一次出站调用点（违规或统计用）。
type egressCallSite struct {
	file    string
	fn      string
	method  string
	pos     token.Position
	lastArg ast.Expr
}

// isNilIdent 判定表达式是否是字面 nil。
func isNilIdent(expr ast.Expr) bool {
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == "nil"
}

// nilAllowKey 是「显式 nil 允许」白名单键：文件名（base）+ 函数名 + 方法名。
type nilAllowKey struct {
	file   string
	fn     string
	method string
}

// egressNilAllowlist 是「显式 nil 允许」白名单（空集 = 全部接线点必须传装饰器）。
// P4 把 WS 握手装饰器接上、P5 把 probe 6 个 factory 调用接上，阶段白名单条目
// 已全部成对删除；将来若某车道确需 nil，必须在此登记 file+fn+method+**理由**
// （空理由会被门禁判红）。
var egressNilAllowlist = map[nilAllowKey]string{}

// expectedOutboundMethods 显式 pin 住今天应有的 7 个出站方法名（动态枚举之外的第二
// 道锁：枚举逻辑本身失明时，数量断言仍会红）。
var expectedOutboundMethods = []string{
	"RawPost", "ChatCompletionRaw", "ResponseRaw", "AnthMessageRaw", "SearchRaw",
	"ImagesRaw", "ResponsesWSDial",
}

// wantProxyOutboundCalls / wantProxyRawJSONCalls / wantProbeOutboundCalls 是调用点
// 计数 golden（见文件头）。probe 的 6 处 = probe.go 4（chat/responses/anthropic/
// gemini）+ content.go 2（images/search）；gemini 复用 Factory.RawPost 的
// authHeader 参数面（`x-goog-api-key`），**不新增出站方法**（spec chat-to-gemini
// §4.3/§6.2：调用点数变、方法集合不变）。
const (
	wantProxyOutboundCalls = 13
	wantProxyRawJSONCalls  = 6
	wantProbeOutboundCalls = 6
)

// The short-lived loan must be projected at each Prepare, from the same
// Selection as its final egress, never stashed on another object.
func bpsLoanSite(call *ast.CallExpr) bool {
	if len(call.Args) != 2 {
		return false
	}
	source, ok := call.Args[1].(*ast.CompositeLit)
	if !ok || !credentialSelectorSuffix(source.Type, "BPSRequestSource") {
		return false
	}
	var loan, exit bool
	for _, field := range source.Elts {
		kv, ok := field.(*ast.KeyValueExpr)
		if !ok {
			return false
		}
		if isPkgIdent(kv.Key, "Loan") {
			if projection, ok := kv.Value.(*ast.CallExpr); ok && len(projection.Args) == 1 && isPkgIdent(projection.Args[0], "sel") {
				fn, ok := projection.Fun.(*ast.SelectorExpr)
				loan = ok && isPkgIdent(fn.X, "scheduler") && fn.Sel.Name == "BPSLoanFor"
			}
		}
		if isPkgIdent(kv.Key, "Egress") {
			arg, ok := kv.Value.(*ast.SelectorExpr)
			exit = ok && isPkgIdent(arg.X, "sel") && arg.Sel.Name == "Egress"
		}
	}
	return loan && exit
}

func TestEgressCallSitesBPSLoan(t *testing.T) {
	fset, files := controlPlaneParseRepo(t)
	var sites []string
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Prepare" && credentialSelectorSuffix(sel.X, "bps") {
						pos := fset.Position(call.Pos())
						require.True(t, bpsLoanSite(call), "%s: missing original BPS loan", pos)
						sites = append(sites, filepath.Base(pos.Filename)+"|"+fn.Name.Name)
					}
				}
				return true
			})
		}
	}
	require.ElementsMatch(t, []string{"caller_responses.go|callWithDelivery", "caller_responses_ws.go|call"}, sites)
}

func TestEgressCallSitesBPSLoanRejectsBypass(t *testing.T) {
	for _, fields := range []string{"Egress: sel.Egress", "Egress: sel.Egress, Loan: nil", "Egress: sel.Egress, Loan: scheduler.BPSLoanFor(other)", "Egress: other.Egress, Loan: scheduler.BPSLoanFor(sel)"} {
		x, err := parser.ParseExpr("p.bps.Prepare(ctx, sdkbridge.BPSRequestSource{" + fields + "})")
		require.NoError(t, err)
		require.False(t, bpsLoanSite(x.(*ast.CallExpr)), fields)
	}
}

// TestEgressCallSitesDecorated 门禁主体：动态枚举 + 全量扫描（proxy + probe）+
// 白名单/计数断言。
func TestEgressCallSitesDecorated(t *testing.T) {
	methods := discoverOutboundMethods(t)
	for _, want := range expectedOutboundMethods {
		_, ok := methods[want]
		require.True(t, ok, "aiclient 出站方法 %s 不在枚举结果里：门禁枚举失明", want)
	}
	require.Len(t, methods, len(expectedOutboundMethods)+1, "出站方法集合变了（含 rawJSON）：%v", methodNames(methods))

	proxyFiles := egressPackageSourceFiles(t, ".")
	require.Positive(t, len(proxyFiles))
	probeFiles := egressPackageSourceFiles(t, repoRelDir(t, "internal/probe"))
	require.Positive(t, len(probeFiles), "internal/probe 非测试源为 0：门禁在空转")

	// Files has no decorator or inbound headers by design. Inventory these
	// separately so the decorated method and nil gates remain exact.
	fileMethods := map[string]outboundMethod{
		"FilesCreate": {arity: 8}, "FilesDelete": {arity: 5}, "FilesContent": {arity: 5},
	}
	var fileCalls []string
	seen := map[string]bool{}
	proxyOutboundCalls, proxyRawJSONCalls, probeOutboundCalls := 0, 0, 0
	scan := func(files []string, isProbe bool) {
		for _, path := range files {
			src, err := os.ReadFile(path)
			require.NoError(t, err)
			base := filepath.Base(path)
			fset := token.NewFileSet()
			af, err := parser.ParseFile(fset, path, src, parser.ParseComments)
			require.NoError(t, err)

			for _, site := range collectEgressCalls(af, fset, fileMethods) {
				require.False(t, isProbe, "%s", site.pos)
				require.NotNil(t, site.lastArg, "%s", site.pos)
				require.False(t, isNilIdent(site.lastArg), "%s", site.pos)
				fileCalls = append(fileCalls, site.file+"|"+site.fn+"|"+site.method)
			}
			for _, site := range collectEgressCalls(af, fset, methods) {
				// 计数按**调用点**（不是去重键）：同一函数里两个 ImagesRaw（流式/
				// 非流式分支）是两个接线点。
				key := site.file + "|" + site.fn + "|" + site.method
				switch {
				case site.method == "rawJSON":
					proxyRawJSONCalls++
				case isProbe:
					probeOutboundCalls++
				default:
					proxyOutboundCalls++
				}
				seen[key] = true
				require.NotNil(t, site.lastArg, "%s：调用点参数缺失（装饰器实参必须到位）", site.pos)
				if !isNilIdent(site.lastArg) {
					continue
				}
				allowKey := nilAllowKey{file: base, fn: site.fn, method: site.method}
				reason, ok := egressNilAllowlist[allowKey]
				require.True(t, ok,
					"%s：出站调用 %s 传了显式 nil——装饰器只有白名单车道允许 nil（P5 后为空集）；非白名单调用点必须传 headerDecorator(...) / probeHeaderDecorator(...) / wsHeaderDecorator(...) 闭包",
					site.pos, site.method)
				require.NotEmpty(t, reason, "%s：nil 白名单条目必须写明理由（防「随手加白名单」）", base)
			}
		}
	}
	scan(proxyFiles, false)
	scan(probeFiles, true)
	require.ElementsMatch(t, []string{
		"files.go|serveFiles|FilesCreate", "files.go|serveFiles|FilesContent",
		"files.go|serveFiles|FilesDelete", // only after an owner-pinned revoke
	}, fileCalls)

	require.Equal(t, wantProxyOutboundCalls, proxyOutboundCalls,
		"proxy 侧 aiclient 出站调用点数量变了（实际 %d）：新增/删除调用点必须同步本门禁与 spec 记账", proxyOutboundCalls)
	require.Equal(t, wantProxyRawJSONCalls, proxyRawJSONCalls,
		"rawJSON（第 8 参装饰器）调用点数量变了（实际 %d）", proxyRawJSONCalls)
	require.Equal(t, wantProbeOutboundCalls, probeOutboundCalls,
		"probe 侧 aiclient 出站调用点数量变了（实际 %d）：6 个 factory 调用必须全部接装饰器并同步本门禁", probeOutboundCalls)

	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	t.Logf("出站接线点清单（%d 个 文件|函数|方法）：%s", len(keys), strings.Join(keys, "; "))
}

// TestEgressCallSitesGateRejectsBypass 门禁红/绿自证（机械可复验，不靠人手删代码）：
// 合成源码里非白名单 nil → 违规；非 nil → 放行；形参数量不足 → 违规哨兵；probe
// 包形态（Factory 方法接收者 + 显式 nil）同样被识别。
func TestEgressCallSitesGateRejectsBypass(t *testing.T) {
	methods := map[string]outboundMethod{
		"ResponsesWSDial": {name: "ResponsesWSDial", arity: 9},
		"RawPost":         {name: "RawPost", arity: 10},
		"rawJSON":         {name: "rawJSON", arity: 8},
		"ImagesRaw":       {name: "ImagesRaw", arity: 10},
		"SearchRaw":       {name: "SearchRaw", arity: 9},
	}
	src := strings.Join([]string{
		"package proxy",
		"",
		"func nonWhitelisted(x clientIface) {",
		"	_, _, _ = x.ResponsesWSDial(a, b, c, d, e, f, g, h, nil)",
		"}",
		"",
		"func decorated(p *Proxy) {",
		"	_, _ = p.clients.RawPost(a, b, c, d, e, f, g, h, decorator)",
		"	_, _, _, _ = p.rawJSON(a, b, c, d, e, f, g, decorator)",
		"}",
	}, "\n")
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "mutation_sample.go", src, parser.ParseComments)
	require.NoError(t, err)
	sites := collectEgressCalls(af, fset, methods)
	require.Len(t, sites, 3, "合成源码里应识别出 3 个出站调用")

	nilCount, decoratedCount := 0, 0
	for _, s := range sites {
		if isNilIdent(s.lastArg) {
			nilCount++
		} else {
			decoratedCount++
		}
	}
	require.Equal(t, 1, nilCount, "非白名单函数里的 nil 实参必须可被识别（门禁不能空转）")
	require.Equal(t, 2, decoratedCount)

	// P4/P5 转正：proxy 的 WS 握手与 probe 的 6 个 factory 调用都已接非 nil 实参，
	// 阶段白名单必须清空（否则就是「白名单留着但接线已经做了」的静默漂移——门禁
	// 会继续放行假 nil）。
	require.Empty(t, egressNilAllowlist, "P5 接线完成后 aiclient 出站白名单必须为空集（proxy 16 接线位点 = 12 个 aiclient 出站调用 + 4 个 rawJSON 第 8 参、probe 6 个调用点，全部传装饰器）")
	_, ok := egressNilAllowlist[nilAllowKey{file: "forward.go", fn: "rawJSON", method: "RawPost"}]
	require.False(t, ok, "rawJSON 内部 RawPost 透传不是白名单——它必须把实参原样传下去")

	// probe 包形态：同一套判据必须扫得到 probe 的 factory 调用（P5 起两个包同一门禁）。
	probeSrc := strings.Join([]string{
		"package probe",
		"",
		"func (p *Prober) probeStaticImages(ctx context.Context, spec domain.ProbeSpec) domain.ProbeResult {",
		"	resp, _ := p.factory.ImagesRaw(ctx, 1, \"https://up\", \"/v1/x\", \"k\", \"\", body, nil, hc, nil)",
		"	_ = resp",
		"	return domain.ProbeResult{}",
		"}",
		"",
		"func (p *Prober) probeStaticSearch(ctx context.Context, spec domain.ProbeSpec) domain.ProbeResult {",
		"	resp, _ := p.factory.SearchRaw(ctx, 1, \"https://up\", \"/v1/x\", \"k\", body, nil, hc, probeHeaderDecorator(spec))",
		"	_ = resp",
		"	return domain.ProbeResult{}",
		"}",
	}, "\n")
	probeFset := token.NewFileSet()
	probeAF, err := parser.ParseFile(probeFset, "probe_sample.go", probeSrc, 0)
	require.NoError(t, err)
	probeSites := collectEgressCalls(probeAF, probeFset, methods)
	require.Len(t, probeSites, 2, "probe 形态的 factory 调用必须能被门禁识别")
	require.True(t, isNilIdent(probeSites[0].lastArg), "probe 显式 nil 必须判红（与 proxy 同一判据）")
	require.False(t, isNilIdent(probeSites[1].lastArg), "probe 非 nil 装饰器必须放行")

	// 形参不足（「删一个实参」在 AST 上的等价形态）必须可识别：lastArg=nil 哨兵。
	shortSrc := strings.Join([]string{
		"package proxy",
		"",
		"func f(p *Proxy) {",
		"	_, _ = p.clients.RawPost(a, b, c, d, e, f, g, h)",
		"}",
	}, "\n")
	shortFset := token.NewFileSet()
	shortAF, err := parser.ParseFile(shortFset, "short_sample.go", shortSrc, 0)
	require.NoError(t, err)
	shortSites := collectEgressCalls(shortAF, shortFset, methods)
	require.Len(t, shortSites, 1)
	require.Nil(t, shortSites[0].lastArg, "形参数量不足必须判红（lastArg=nil 哨兵）")
}

// egressPackageSourceFiles 列出 dir 下全部**非测试** Go 源文件（排序 ⇒ 稳定）。
// dir == "." 表示本测试文件所在包目录；其余按传入目录解析。
func egressPackageSourceFiles(t *testing.T, dir string) []string {
	t.Helper()
	if !filepath.IsAbs(dir) {
		_, self, _, ok := runtime.Caller(0)
		require.True(t, ok)
		dir = filepath.Join(filepath.Dir(self), dir)
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		names = append(names, filepath.Join(dir, name))
	}
	sort.Strings(names)
	return names
}

// discoverOutboundMethods 从 pkg/aiclient 生产源码动态枚举出站方法：
// Factory 接收者 + 导出名 + 最后一个形参类型是装饰器函数类型。返回 名字→形参数量。
func discoverOutboundMethods(t *testing.T) map[string]outboundMethod {
	t.Helper()
	dir := repoRelDir(t, "pkg/aiclient")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	out := map[string]outboundMethod{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		src, err := os.ReadFile(path)
		require.NoError(t, err)
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, path, src, 0)
		require.NoError(t, err)
		for _, decl := range af.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Type.Params == nil {
				continue
			}
			if !isFactoryReceiver(fn.Recv) || !ast.IsExported(fn.Name.Name) {
				continue
			}
			fields := fn.Type.Params.List
			if len(fields) == 0 || !isDecoratorFuncType(fields[len(fields)-1].Type) {
				continue
			}
			out[fn.Name.Name] = outboundMethod{name: fn.Name.Name, arity: fieldArity(fields)}
		}
	}
	out["rawJSON"] = outboundMethod{name: "rawJSON", arity: 8}
	return out
}

// collectEgressCalls 扫描一个文件的全部出站调用（密钥方法按 SelectorExpr 名命中，
// 不看接收者类型：漏判接收者类型会让门禁失明；同名误报可由白名单/人读兜底）。
func collectEgressCalls(af *ast.File, fset *token.FileSet, methods map[string]outboundMethod) []egressCallSite {
	var out []egressCallSite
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
			m, ok := methods[sel.Sel.Name]
			if !ok {
				return true
			}
			site := egressCallSite{
				file:   filepath.Base(fset.Position(call.Pos()).Filename),
				fn:     fn.Name.Name,
				method: sel.Sel.Name,
				pos:    fset.Position(call.Pos()),
			}
			if len(call.Args) == m.arity {
				site.lastArg = call.Args[len(call.Args)-1]
			}
			out = append(out, site)
			return true
		})
	}
	return out
}

// isFactoryReceiver 判定方法接收者类型是 Factory（值或指针）。
func isFactoryReceiver(recv *ast.FieldList) bool {
	if recv == nil || len(recv.List) == 0 {
		return false
	}
	switch typ := recv.List[0].Type.(type) {
	case *ast.StarExpr:
		id, ok := typ.X.(*ast.Ident)
		return ok && id.Name == "Factory"
	case *ast.Ident:
		return typ.Name == "Factory"
	}
	return false
}

// isDecoratorFuncType 判定形参类型是装饰器签名 func(*http.Request) 或
// func(*websocket.DialOptions)。
func isDecoratorFuncType(expr ast.Expr) bool {
	ft, ok := expr.(*ast.FuncType)
	if !ok || ft.Params == nil || len(ft.Params.List) != 1 {
		return false
	}
	star, ok := ft.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	return sel.Sel.Name == "Request" || sel.Sel.Name == "DialOptions"
}

// fieldArity 计算形参场的展开数量（a, b string 是两个形参）。
func fieldArity(fields []*ast.Field) int {
	n := 0
	for _, f := range fields {
		if len(f.Names) == 0 {
			n++
			continue
		}
		n += len(f.Names)
	}
	return n
}

func methodNames(m map[string]outboundMethod) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// repoRelDir 由测试文件位置推导仓库内目录的绝对路径。
func repoRelDir(t *testing.T, rel string) string {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	root := filepath.Dir(filepath.Dir(filepath.Dir(self))) // internal/proxy → repo root
	return filepath.Join(root, rel)
}
