// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 行为矩阵标签门（spec 2026-12-03-cache-ttl-perf R5 AST 门 5 / §6.1）。
//
// 矩阵 29 条里 #1–#26、#29 必须各自以 `// §PERF6.1 #n` 标签落在一个 `Test*`
// 函数体**内**（#25 落在保留 gold 测试体内；#27/#28 是流程条款，无标签）。
// 机械校验标签集完备 + 位置合法：标签漂到注释区/被删测试里都会红。

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// perfSpecLabelRe §PERF6.1 标签的编号抽取（一行可带多个：`#1 #4 #8`）。
var perfSpecLabelRe = regexp.MustCompile(`#(\d+)`)

// perfSpecLabelFiles §5.2 列出的矩阵承载文件（标签只允许出现在这些文件里）。
var perfSpecLabelFiles = []string{
	"usage_extract_perf_matrix_test.go",
	"usage_extract_cache_ttl_test.go",
	"usage_extract_test.go",
	"usage_extract_tools_test.go",
	"cache_ttl_lanes_test.go",
}

// TestSpecMatrixLabelsComplete AST 门 5：矩阵标签 {1..26,29} 全出现、全部位于
// `Test*` 函数体内、编号不越界（#27/#28 无标签）。
func TestSpecMatrixLabelsComplete(t *testing.T) {
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	dir := filepath.Dir(self)

	required := map[int]bool{}
	for n := 1; n <= 26; n++ {
		required[n] = true
	}
	required[29] = true

	found := map[int]string{} // n → 首次出现位置
	for _, name := range perfSpecLabelFiles {
		path := filepath.Join(dir, name)
		src, err := os.ReadFile(path)
		require.NoError(t, err, "矩阵文件不存在: %s", path)
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, path, src, parser.ParseComments)
		require.NoError(t, err, "解析 %s", path)

		// 收集 Test* 函数体的位置区间。
		type span struct{ start, end token.Pos }
		var tests []span
		for _, decl := range af.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil || !strings.HasPrefix(fd.Name.Name, "Test") {
				continue
			}
			tests = append(tests, span{start: fd.Body.Pos(), end: fd.Body.End()})
		}

		for _, cg := range af.Comments {
			for _, c := range cg.List {
				if !strings.Contains(c.Text, "§PERF6.1") {
					continue
				}
				inside := false
				for _, tf := range tests {
					if c.Pos() > tf.start && c.Pos() < tf.end {
						inside = true
						break
					}
				}
				require.Truef(t, inside,
					"%s:%s §PERF6.1 标签不在任何 Test* 函数体内：%q",
					name, fset.Position(c.Pos()), c.Text)
				for _, m := range perfSpecLabelRe.FindAllStringSubmatch(c.Text, -1) {
					n, err := strconv.Atoi(m[1])
					require.NoError(t, err, "%s:%s 标签编号解析", name, fset.Position(c.Pos()))
					require.Truef(t, required[n],
						"%s:%s 非法矩阵标签 #%d（只允许 1..26、29；#27/#28 为流程条款无标签）",
						name, fset.Position(c.Pos()), n)
					if _, dup := found[n]; !dup {
						found[n] = name + ":" + fset.Position(c.Pos()).String()
					}
				}
			}
		}
	}

	var missing []int
	for n := 1; n <= 26; n++ {
		if _, ok := found[n]; !ok {
			missing = append(missing, n)
		}
	}
	if _, ok := found[29]; !ok {
		missing = append(missing, 29)
	}
	require.Emptyf(t, missing, "缺失的矩阵标签 #n：%v（已见 %v）", missing, found)
}
