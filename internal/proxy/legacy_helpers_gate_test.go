// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// Anthropic usage 单遍扫描重构的机械门禁（spec 2026-12-03-cache-ttl-perf R5
// AST 门 1/2/3）。三扇门都是 AST-only：本文件里的符号名字符串是**字面量**，
// 不会被自己扫成声明——避免「门禁文案自撞 + 改文案即假绿」。
//
// 为什么需要：本次删除 9 个多遍 helper + 2 个 gjson 参照 + 死 scanIntValue，并
// 要求「每帧恰 1 次扫描」。少删一个 / 某帧双扫描 / 非流式偷偷回到 gjson 都不会
// 编译报错，只会让性能回归或接受域再次分叉——所以机械化。

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// legacyDeletedNames spec §R5 L4/L8 的删除名单（12 个）：9 个多遍 helper +
// 死 scanIntValue + 两个旧 gjson 对照。
var legacyDeletedNames = []string{
	"anthropicStartUsage",
	"applyAnthropicCacheState",
	"anthropicDeltaOutput",
	"anthropicUsageInterval",
	"anthropicServerToolUse",
	"applyServerToolUse",
	"scanFieldInt64OK",
	"scanFieldInt64Present",
	"serverToolUse",
	"scanIntValue",
	"anthropicStartUsageRef",
	"anthropicDeltaOutputRef",
}

// legacyRetainedFuncs 新入口的保留名单（spec §R5 保留断言）。
var legacyRetainedFuncs = []string{
	"scanAnthropicUsageFrame",
	"mergeCacheState",
	"mergeToolUse",
	"parseStrictIntToken",
	"scanIntValueOK",
	"scanFieldInt64",
	"usageInterval",
	"anthropicUsageFromResponse",
}

// legacyRetainedVars 两容器两明细的键名常量必须仍在（扫描器派发依赖）。
var legacyRetainedVars = []string{
	"serverToolUseKeyBytes",
	"cacheCreationKeyBytes",
	"ephemeral5mInputTokensKeyBytes",
	"ephemeral1hInputTokensKeyBytes",
}

// proxyGateGoFiles 列出 internal/proxy 全部 `.go`（prod+test，排序 ⇒ 稳定）。
func proxyGateGoFiles(t *testing.T) []string {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	dir := filepath.Dir(self)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") {
			continue
		}
		names = append(names, filepath.Join(dir, name))
	}
	sort.Strings(names)
	require.Positive(t, len(names), "internal/proxy 的 .go 文件为 0：门禁在空转")
	return names
}

// parseProxyFile 解析单个 Go 文件（共享 helper）。
func parseProxyFile(t *testing.T, path string) (*token.FileSet, *ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	src, err := os.ReadFile(path)
	require.NoError(t, err, "读取 %s", path)
	af, err := parser.ParseFile(fset, path, src, 0)
	require.NoError(t, err, "解析 %s", path)
	return fset, af
}

// TestLegacyAnthropicHelpersDeleted AST 门 1：删除名单 12 个符号（FuncDecl/TypeSpec）
// 在 internal/proxy 全部 `go` 源（prod+test）中不存在；保留名单函数与包级变量存在。
func TestLegacyAnthropicHelpersDeleted(t *testing.T) {
	funcs := map[string]bool{}
	types := map[string]bool{}
	vars := map[string]bool{}
	for _, path := range proxyGateGoFiles(t) {
		fset, af := parseProxyFile(t, path)
		for _, decl := range af.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				funcs[d.Name.Name] = true
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						types[s.Name.Name] = true
					case *ast.ValueSpec:
						if d.Tok != token.VAR {
							continue
						}
						for _, n := range s.Names {
							vars[n.Name] = true
						}
					}
				}
			}
		}
		_ = fset
	}

	for _, name := range legacyDeletedNames {
		require.Falsef(t, funcs[name], "legacy FuncDecl %s 仍存在（spec §R5 L4/L8 要求删除）", name)
		require.Falsef(t, types[name], "legacy TypeSpec %s 仍存在（spec §R5 L4）", name)
	}
	for _, name := range legacyRetainedFuncs {
		require.Truef(t, funcs[name], "保留函数 %s 缺失（spec §R5 保留名单）", name)
	}
	for _, name := range legacyRetainedVars {
		require.Truef(t, vars[name], "保留包级变量 %s 缺失（扫描器键名常量）", name)
	}
}

// TestAnthropicUsagePathHasNoGjson AST 门 2：usage_extract.go 中 gjson 选择器
// **只**允许在 chatUsageFromResponse / responsesUsageFromResponse 函数体内；
// anthropic 前缀函数体内 0 次（R4：非流式 Anthropic 已去 gjson）。
func TestAnthropicUsagePathHasNoGjson(t *testing.T) {
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	path := filepath.Join(filepath.Dir(self), "usage_extract.go")
	_, af := parseProxyFile(t, path)

	allowed := map[string]bool{
		"chatUsageFromResponse":      true,
		"responsesUsageFromResponse": true,
	}
	seen := map[string]int{}
	totalAnthropic := 0
	for _, decl := range af.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		selectors := 0
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "gjson" {
				selectors++
			}
			return true
		})
		if selectors == 0 {
			continue
		}
		seen[fd.Name.Name] = selectors
		if strings.HasPrefix(fd.Name.Name, "anthropic") {
			totalAnthropic += selectors
		}
	}
	require.Zerof(t, totalAnthropic, "anthropic 前缀函数体内不得使用 gjson（R4 去 gjson）：%v", seen)
	for name := range seen {
		require.Truef(t, allowed[name],
			"usage_extract.go 的 %s 使用 gjson：只允许 chatUsageFromResponse/responsesUsageFromResponse（chat/responses gjson 路径不动）", name)
	}
	for name := range allowed {
		require.Positivef(t, seen[name], "%s 应保留 gjson 路径（spec R7 不动清单）", name)
	}
}

// countFuncCalls 统计 body 内对 fnName 的直接调用（ident 形态）次数。
func countFuncCalls(body ast.Node, fnName string) int {
	n := 0
	ast.Inspect(body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		if id, ok := call.Fun.(*ast.Ident); ok && id.Name == fnName {
			n++
		}
		return true
	})
	return n
}

// TestAnthropicFrameScanCallCount AST 门 3（§R5 第 5 门）：**每帧恰一次**扫描。
//   - caller_anthropic.go / caller_converted.go：字符串字面量 case
//     "message_start"/"message_delta" 的每个 case 体内 scanAnthropicUsageFrame
//     调用恰 1 次；两文件合计恰 4 次；
//   - usage_extract.go：anthropicUsageFromResponse 体内恰 1 次，且该文件非测试源
//     总调用恰 1 次；
//   - 三个文件中 anthropicUsageInterval/applyServerToolUse 调用次数为 0。
//
// 分体计数防「某帧双扫描、另一帧零扫描」的假绿。
func TestAnthropicFrameScanCallCount(t *testing.T) {
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	dir := filepath.Dir(self)

	total := 0
	for _, name := range []string{"caller_anthropic.go", "caller_converted.go"} {
		path := filepath.Join(dir, name)
		_, af := parseProxyFile(t, path)
		perFile := 0
		seenCases := 0
		for _, decl := range af.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				clause, ok := n.(*ast.CaseClause)
				if !ok || len(clause.List) != 1 {
					return true
				}
				bl, ok := clause.List[0].(*ast.BasicLit)
				if !ok || bl.Kind != token.STRING {
					return true
				}
				val, err := strconv.Unquote(bl.Value)
				require.NoError(t, err)
				if val != "message_start" && val != "message_delta" {
					return true
				}
				seenCases++
				calls := countFuncCalls(&ast.BlockStmt{List: clause.Body}, "scanAnthropicUsageFrame")
				require.Equalf(t, 1, calls,
					"%s 的 case %q 体内 scanAnthropicUsageFrame 调用数 %d（每帧恰 1 次）", name, val, calls)
				perFile += calls
				return true
			})
		}
		require.Equalf(t, 2, seenCases, "%s 必须恰有 message_start/message_delta 两个字符串字面量 case", name)
		require.Equalf(t, 2, perFile, "%s 的两帧各恰 1 次扫描", name)
		total += perFile
	}
	require.Equal(t, 4, total, "两 caller 文件合计恰 4 次扫描（每帧 1 次）")

	path := filepath.Join(dir, "usage_extract.go")
	_, af := parseProxyFile(t, path)
	fileTotal := 0
	inner := -1
	for _, decl := range af.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		n := countFuncCalls(fd.Body, "scanAnthropicUsageFrame")
		fileTotal += n
		if fd.Name.Name == "anthropicUsageFromResponse" {
			inner = n
		}
	}
	require.Equalf(t, 1, inner, "anthropicUsageFromResponse 体内 scanAnthropicUsageFrame 调用数（非流式经此函数间接扫描）")
	require.Equalf(t, 1, fileTotal, "usage_extract.go 非测试源总调用数必须恰 1")

	for _, name := range []string{"caller_anthropic.go", "caller_converted.go", "usage_extract.go"} {
		path := filepath.Join(dir, name)
		_, af := parseProxyFile(t, path)
		for _, legacy := range []string{"anthropicUsageInterval", "applyServerToolUse"} {
			calls := 0
			for _, decl := range af.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				calls += countFuncCalls(fd.Body, legacy)
			}
			require.Zerof(t, calls, "%s 仍调用已删除的 %s（应改走 scanAnthropicUsageFrame）", name, legacy)
		}
	}
}
