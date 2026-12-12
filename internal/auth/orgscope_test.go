// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package auth_test

// 组织授权面（K9/K10，P4）的机械判据：
//  1. **OrgScope 零值 = 拒绝**（不是 AccountScope 的「零值=全平台」）；
//  2. RequireOrgOwner 的 404 同构（非 owner / 非成员 / 快照未装载 / provider 缺失）；
//  3. **成员本人面字段白名单**是结构事实（domain.MyOrgMembership 里没有 org_id /
//     组织余额 / 应收——不是 handler 选择性投影）；
//  4. **OrgScope 只能在本包构造**（AST：外部包不得出现 `OrgScope{` 复合字面量）。

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
)

// TestOrgScopeZeroValueRejected 零值 OrgScope 必须无效（K9：不抄 AccountScope 的
// 「零值=全平台」）——伪造/未解析的作用域一律拒绝，且 ctx 里读出来的也必须是零值。
func TestOrgScopeZeroValueRejected(t *testing.T) {
	var zero auth.OrgScope
	require.False(t, zero.Valid(), "零值 OrgScope 必须拒绝（零值 ≠ 全平台）")
	_, ok := zero.OrgID()
	require.False(t, ok)
	_, ok = zero.UserID()
	require.False(t, ok)

	_, ok = auth.OrgScopeFrom(context.Background())
	require.False(t, ok, "ctx 里没有作用域 ⇒ 读不到（fail-closed）")

	ctx := auth.WithOrgScope(context.Background(), auth.OrgScope{})
	_, ok = auth.OrgScopeFrom(ctx)
	require.False(t, ok, "非法作用域不得经 ctx 逃逸")
}

// fakeOrgMemberships auth.OrgMembershipProvider 的测试替身。
type fakeOrgMemberships map[int64]auth.OrgMembership

func (f fakeOrgMemberships) OrgMembership(userID int64) (auth.OrgMembership, bool) {
	m, ok := f[userID]
	return m, ok
}

// fakeUsers auth.UserStatusProvider 的测试替身（RequireJWT 用）。
type fakeUsers map[int64]domain.UserSnapshot

func (f fakeUsers) UserSnapshot(userID int64) (domain.UserSnapshot, bool) {
	s, ok := f[userID]
	return s, ok
}

// TestRequireOrgOwner 整组 owner-only 中间件：只有 owner 放行（并注入 OrgScope），
// 越域一律 **404**（不 403——存在性 Oracle），provider 缺失同样 404。
func TestRequireOrgOwner(t *testing.T) {
	provider := fakeOrgMemberships{
		1: {OrgID: 11, Role: domain.OrgRoleOwner},
		2: {OrgID: 11, Role: domain.OrgRoleMember},
	}
	users := fakeUsers{
		1:  {Status: domain.UserStatusActive, Role: domain.RoleUser},
		2:  {Status: domain.UserStatusActive, Role: domain.RoleUser},
		99: {Status: domain.UserStatusActive, Role: domain.RoleUser},
	}
	iss := auth.NewIssuer("org-scope-test-secret")
	token := func(userID int64) string {
		tok, err := iss.Issue(userID, "u@example.com", string(domain.RoleUser), 0)
		require.NoError(t, err)
		return tok
	}
	inner := func(w http.ResponseWriter, r *http.Request) {
		scope, ok := auth.OrgScopeFrom(r.Context())
		require.True(t, ok, "放行时必须注入可用的 OrgScope")
		orgID, _ := scope.OrgID()
		userID, _ := scope.UserID()
		require.Equal(t, int64(11), orgID)
		require.Equal(t, int64(1), userID)
		w.WriteHeader(http.StatusOK)
	}
	serve := func(h http.Handler, userID int64) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/user/org", nil)
		req.Header.Set("Authorization", "Bearer "+token(userID))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	h := auth.RequireJWT(iss, users)(auth.RequireOrgOwner(provider)(http.HandlerFunc(inner)))
	require.Equal(t, http.StatusOK, serve(h, 1).Code, "owner 放行")
	require.Equal(t, http.StatusNotFound, serve(h, 2).Code, "member 越域必须 404（不是 403）")
	require.Equal(t, http.StatusNotFound, serve(h, 99).Code, "非成员 404")

	// 快照未装载 / provider 未装配（nil）⇒ 404（fail-closed，不 panic）。
	nilProvider := auth.RequireJWT(iss, users)(auth.RequireOrgOwner(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("nil provider 不得放行")
	})))
	require.Equal(t, http.StatusNotFound, serve(nilProvider, 1).Code)
}

// TestMyOrgMembershipFieldWhitelist 成员本人面的字段白名单是**结构**事实（K10）：
// domain.MyOrgMembership 只能有 role/开关/额度五字段——没有 org_id、余额、应收、
// 其它成员。加字段（例如图省事塞 org_id）必须改动这条断言并重审信息边界。
func TestMyOrgMembershipFieldWhitelist(t *testing.T) {
	rt := reflect.TypeOf(domain.MyOrgMembership{})
	want := []string{"Role", "UseOrgBalance", "FallbackPersonal", "SpendLimitMillis", "SpendUsedMillis"}
	got := make([]string, 0, rt.NumField())
	for i := 0; i < rt.NumField(); i++ {
		got = append(got, rt.Field(i).Name)
	}
	require.Equal(t, want, got, "成员本人面字段白名单被改动：%v", got)
}

// TestOrgScopeOnlyConstructedInAuth AST 门禁：`OrgScope{` 复合字面量只许出现在
// internal/auth（resolver 唯一构造点）。字段未导出已让外部构造在类型层不可能；这条
// 门禁额外拦「外部写 auth.OrgScope{} 零值字面量当哨兵」的误用形态。
func TestOrgScopeOnlyConstructedInAuth(t *testing.T) {
	root := repoRoot(t)
	fset := token.NewFileSet()
	var offenders []string
	for _, dir := range []string{"internal", "cmd", "pkg"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, perr := parser.ParseFile(fset, path, nil, 0)
			if perr != nil {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(rel, "internal/auth/") {
				return nil
			}
			ast.Inspect(f, func(n ast.Node) bool {
				cl, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				sel, ok := cl.Type.(*ast.SelectorExpr)
				if ok && sel.Sel.Name == "OrgScope" {
					offenders = append(offenders, fset.Position(cl.Pos()).String())
				}
				return true
			})
			return nil
		})
	}
	require.Empty(t, offenders, "OrgScope 只能在 internal/auth 构造（唯一 resolver）：%v", offenders)
}

// repoRoot 定位仓库根（本文件在 internal/auth 下）。
func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}
