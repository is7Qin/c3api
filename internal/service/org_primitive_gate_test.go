// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 「裸原语调用点门」（P4 硬约束；spec K7′ / brief §5.0）。
//
// 背景（P3 真库裁决）：只用 `TxStore` 裸原语、绕过 P3 的事务封装自拼锁序的路径，
// 实测 **132/500 事务 40P01 死锁**。锁序正确性来自「事务形态 + 首语句锚」这对结构
// 事实，散落在调用点必然漂移；Go 类型层无法表达「必须先锁 X」。
//
// 门禁判据（词法，不靠约定）：生产代码里每个 `tx.<组织写原语>(…)` 调用点，其所在的
// **最外层函数**必须同时调用了三个事务封装之一：
//
//	s.orgFundWalletTx（钱包类首锁 org_wallets）
//	s.orgFundPolicyTx（成员/审计类首语句 LockOrganization）
//	s.orgFundTransferTx（转账：钱包先行 + organizations KEY SHARE 由原语内部落序）
//
// 违反 = 有人新开 `store.WithTx` 直接点原语（= 自己拼锁序）⇒ 本门直接红。
// 原语实现方（internal/repository）与生成代码不在扫描范围；测试文件不扫。
//
// 变异探针（报告里真跑过）：在 service 新增一个函数直接
// `s.store.WithTx(ctx, func(tx repository.TxStore) error { _, _, err := tx.CreditOrgWallet(…); return err })`
// ⇒ 本门以「未落事务封装」红。

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// orgRawPrimitiveNames 需要锁序锚的 TxStore 组织写原语（新增原语必须登记进这里）。
var orgRawPrimitiveNames = map[string]bool{
	"LockOrganization":          true,
	"CreditOrgWallet":           true,
	"DebitOrgWallet":            true,
	"WriteOffOrgWallet":         true,
	"UpdateOrgMemberFunds":      true,
	"ResetOrgMemberBudget":      true,
	"LockOrgWallet":             true,
	"LockOrganizationKeyShare":  true,
	"LockOrgOwner":              true,
	"LockOrgMember":             true,
	"TransferOrgFunds":          true,
	"RemoveOrgMember":           true,
	"InsertOrgAudit":            true,
	"PatchOrganizationAudited":  true,
	"CreateOrgInvite":           true,
	"ResendOrgInvite":           true,
	"RevokeOrgInvite":           true,
	"LockOrgInviteByToken":      true,
	"MarkOrgInviteStatus":       true,
	"AcceptOrgInviteMembership": true,
}

// orgTxWrapperNames 唯一认可的事务封装（见 org_funds.go 的成对封装注释）：
//   - orgFundPolicyTx / orgFundWalletTx / orgFundTransferTx 是**封装实现本身**
//     （函数体内就是首语句锚 + 原语，位于允许集合的根）；
//   - orgWalletWrite 是钱包类写面的**分派器**（内部调 orgFundWalletTx），
//     credit/debit/write_off 三个方法把原语闭包交给它 ⇒ 闭包所在方法与分派器都在
//     允许集合内。
var orgTxWrapperNames = map[string]bool{
	"orgFundWalletTx":   true,
	"orgFundPolicyTx":   true,
	"orgFundTransferTx": true,
	"orgWalletWrite":    true,
}

// orgPrimitiveCallSite 一处 `tx.<组织写原语>` 调用点的归因。
type orgPrimitiveCallSite struct {
	File       string
	Line       int
	Func       string
	Prim       string
	HasWrapper bool // 所在最外层函数是否调用了事务封装之一
}

// collectOrgPrimitiveCallSites 扫描给定源码集合，返回全部裸原语调用点（含归因）。
// 纯函数（文件集合由调用方给）⇒ 门禁自测可以喂合成源码证明它真能抓到反例。
func collectOrgPrimitiveCallSites(fset *token.FileSet, files map[string]*ast.File) []orgPrimitiveCallSite {
	var out []orgPrimitiveCallSite
	for name, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			hasWrapper := orgTxWrapperNames[fn.Name.Name] // 封装实现/分派器自身
			var prims []string
			var lines []int
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if orgTxWrapperNames[sel.Sel.Name] {
					hasWrapper = true
					return true
				}
				id, ok := sel.X.(*ast.Ident)
				if !ok || id.Name != "tx" || !orgRawPrimitiveNames[sel.Sel.Name] {
					return true
				}
				prims = append(prims, sel.Sel.Name)
				lines = append(lines, fset.Position(call.Pos()).Line)
				return true
			})
			for i := range prims {
				out = append(out, orgPrimitiveCallSite{
					File: name, Line: lines[i], Func: fn.Name.Name,
					Prim: prims[i], HasWrapper: hasWrapper,
				})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Line < out[j].Line
	})
	return out
}

// orgProductionASTs 解析仓库生产 Go 文件（internal + cmd；跳过原语实现方/生成代码/测试）。
func orgProductionASTs(t *testing.T, root string, fset *token.FileSet) map[string]*ast.File {
	t.Helper()
	files := map[string]*ast.File{}
	for _, dir := range []string{"internal", "cmd"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil {
				return nil
			}
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(rel, "internal/repository/") || strings.HasPrefix(rel, "internal/ent/") {
				return nil
			}
			f, perr := parser.ParseFile(fset, path, nil, 0)
			if perr != nil {
				t.Fatalf("parse %s: %v", rel, perr)
			}
			files[rel] = f
			return nil
		})
	}
	return files
}

// TestOrgRawPrimitiveCallSiteGate 真树扫描：每个 `tx.<组织写原语>` 必须落在事务封装
// 所在的函数体内（词法包含），否则该路径就是自拼锁序。
func TestOrgRawPrimitiveCallSiteGate(t *testing.T) {
	root := orgGateRepoRoot(t)
	fset := token.NewFileSet()
	sites := collectOrgPrimitiveCallSites(fset, orgProductionASTs(t, root, fset))
	// 正向证据：门禁必须真的扫到调用点（一条都没扫到 = 扫描器坏了，静默放行一切）。
	require.NotEmpty(t, sites, "扫描器必须能看见组织写原语的调用点（否则本门是空话）")

	var violations []string
	seenPrims := map[string]bool{}
	for _, s := range sites {
		seenPrims[s.Prim] = true
		if !s.HasWrapper {
			violations = append(violations, s.File+":"+itoa(s.Line)+" "+s.Func+" → tx."+s.Prim)
		}
	}
	require.Empty(t, violations,
		"组织写原语只能在 service 的 orgFundWalletTx/orgFundPolicyTx/orgFundTransferTx 闭包内调用（自拼锁序 = P3 实测 132/500 死锁）：%v",
		violations)
	// 覆盖证据：P3/P4 的关键原语确实被封装内代码使用（否则上面那条只是「没扫到」）。
	for _, prim := range []string{"LockOrganization", "CreditOrgWallet", "ResetOrgMemberBudget", "TransferOrgFunds", "CreateOrgInvite", "LockOrgOwner"} {
		require.True(t, seenPrims[prim], "关键原语 %s 应被真实调用（扫描器/封装名写错？）", prim)
	}
}

// TestOrgRawPrimitiveGateDetectsBypass 门禁自测（正反例都在 AST 上）：合法形态放行、
// 绕过封装的形态必须被抓住——否则真树扫描是「永远绿的空话」。
func TestOrgRawPrimitiveGateDetectsBypass(t *testing.T) {
	const sanctioned = `package service

import "context"

func (s *Service) sanctionedTransfer(ctx context.Context) error {
	return s.orgFundTransferTx(ctx, func(tx TX) error {
		_, err := tx.TransferOrgFunds(ctx, nil)
		return err
	})
}
`
	const bypass = `package service

import "context"

func (s *Service) bypass(ctx context.Context) error {
	return s.store.WithTx(ctx, func(tx TX) error {
		_, _, err := tx.DebitOrgWallet(ctx, 1, 2, "k", nil, nil, nil)
		return err
	})
}
`
	fset := token.NewFileSet()
	good, err := parser.ParseFile(fset, "good.go", sanctioned, 0)
	require.NoError(t, err)
	goodSites := collectOrgPrimitiveCallSites(fset, map[string]*ast.File{"good.go": good})
	require.Len(t, goodSites, 1)
	require.True(t, goodSites[0].HasWrapper, "封装内调用必须判定为合法（否则门禁误杀）")

	fset = token.NewFileSet()
	bad, err := parser.ParseFile(fset, "bad.go", bypass, 0)
	require.NoError(t, err)
	badSites := collectOrgPrimitiveCallSites(fset, map[string]*ast.File{"bad.go": bad})
	require.Len(t, badSites, 1, "绕过封装的裸原语调用必须被扫描器抓住")
	require.False(t, badSites[0].HasWrapper)
	require.Equal(t, "bypass", badSites[0].Func)
	require.Equal(t, "DebitOrgWallet", badSites[0].Prim)
}

// orgGateFset 重新解析一遍（collect 需要 fset 与 AST 同源，位置行号才正确）。
func orgGateFset(t *testing.T, root string) *token.FileSet {
	t.Helper()
	return token.NewFileSet()
}

// orgGateRepoRoot 定位仓库根（本文件在 internal/service 下）。
func orgGateRepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}
