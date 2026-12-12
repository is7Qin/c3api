// SPDX-License-Identifier: AGPL-3.0-or-later

package repository

// **替换事务锁序门**（Y5）：两个替换写（成员/授予）的**第一条语句**必须是
// `lockOrganization`（`SELECT … FROM organizations … FOR UPDATE`）。成员替换的局部序
// `organizations → org_members → users` 是 K7′ 全序 `org_wallets → organizations(FOR KEY
// SHARE) → org_members → users` 的子序列（不动 org_wallets ⇒ 无钱包锚；`users` 永远最后；
// 权威序 = spec 2026-12-12-org-shared-balance §3 K7′）。这是把锁序变成结构性事实的锚点
// ——去掉它，不同成员集合并发替换会回到逐行加锁成环（R4 实测 238/300 次 40P01）；重试
// 兜底只能降低概率，不构成无环证明，所以本门用源码形状钉住，不靠并发用例的调度运气。
//
// 判据按函数边界定位（不按行号：注释/空行移动不让门假红）。

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// orgLockOrderFuncs 待审的两个替换写函数名。
var orgLockOrderFuncs = []string{"ReplaceOrgMembers", "ReplaceOrgGroupAssignments"}

func TestOrgReplaceLocksOrganizationFirst(t *testing.T) {
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	path := filepath.Join(filepath.Dir(self), "org_repo.go")
	src, err := os.ReadFile(path)
	require.NoError(t, err)
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, 0)
	require.NoError(t, err)

	want := map[string]bool{}
	for _, n := range orgLockOrderFuncs {
		want[n] = true
	}
	found := map[string]bool{}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || len(fn.Recv.List) == 0 || fn.Body == nil {
			continue
		}
		if !want[fn.Name.Name] {
			continue
		}
		found[fn.Name.Name] = true
		require.NotEmpty(t, fn.Body.List, "%s 必须有函数体", fn.Name.Name)

		// 第一条语句：`if err := r.lockOrganization(ctx, orgID); err != nil { … }`
		first, ok := fn.Body.List[0].(*ast.IfStmt)
		require.True(t, ok,
			"%s 的第一条语句必须是 `if err := r.lockOrganization…`（锁序首项 organizations）", fn.Name.Name)
		calls := map[string]int{}
		ast.Inspect(first, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				calls[sel.Sel.Name]++
			}
			return true
		})
		require.Equal(t, 1, calls["lockOrganization"],
			"%s 的第一条语句必须是唯一一次 lockOrganization 调用（实际 %v）", fn.Name.Name, calls)
		require.Len(t, calls, 1,
			"%s 的第一条语句只允许 lockOrganization（锁必须最先拿）实际 %v", fn.Name.Name, calls)
	}
	for _, name := range orgLockOrderFuncs {
		require.True(t, found[name], "未找到替换写函数 %s（改名/搬文件必须同步本门）", name)
	}

	// lockOrganization 的 SQL 形状：organizations + FOR UPDATE（不许退化成成员表锁）。
	sql := orgLockOrganizationSQL(t, f)
	require.Contains(t, sql, "FROM public.organizations")
	require.Contains(t, sql, "FOR UPDATE")
}

// orgLockOrganizationSQL 取 lockOrganization 函数里的 SELECT 字面量。
func orgLockOrganizationSQL(t *testing.T, f *ast.File) string {
	t.Helper()
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "lockOrganization" || fn.Body == nil {
			continue
		}
		var sql string
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING || sql != "" {
				return true
			}
			if s, err := strconv.Unquote(lit.Value); err == nil && strings.Contains(s, "SELECT") {
				sql = s
			}
			return true
		})
		return sql
	}
	t.Fatal("lockOrganization 未找到：锁序门无法定位（改名必须同步本门）")
	return ""
}
