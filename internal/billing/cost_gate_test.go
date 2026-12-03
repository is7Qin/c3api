// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// legacy 包装删除门（spec 2026-12-03-cache-ttl-perf R5 AST 门 4）。
//
// `CostFromResolved` 是 `CostFromResolvedCacheTTL(...,0)` 的旧包装：保留它会让
// 新代码继续走「无 1h 维度」的入口并静默把 1h 分量压成 0（少收）。删除后
// 唯一分价实现是 CostFromResolvedCacheTTL，门禁用 AST 断言包内 Prod 源里
// 既无该 FuncDecl、也仍有 TTL 版本（正例控制）。

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCostFromResolvedWrapperDeleted AST 门 4。
func TestCostFromResolvedWrapperDeleted(t *testing.T) {
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	dir := filepath.Dir(self)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	funcs := map[string]bool{}
	sources := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		sources++
		path := filepath.Join(dir, name)
		src, err := os.ReadFile(path)
		require.NoError(t, err)
		af, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
		require.NoError(t, err, "解析 %s", path)
		for _, decl := range af.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok {
				funcs[fd.Name.Name] = true
			}
		}
	}
	require.Positive(t, sources, "internal/billing 非测试源为 0：门禁在空转")
	require.False(t, funcs["CostFromResolved"],
		"旧包装 CostFromResolved 仍存在（spec R5 L1 要求删除；调用方改 CostFromResolvedCacheTTL(...,0)）")
	require.True(t, funcs["CostFromResolvedCacheTTL"],
		"唯一分价实现 CostFromResolvedCacheTTL 缺失（正例控制失败）")
}
