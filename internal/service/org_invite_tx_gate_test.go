// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// org_invite_tx_gate_test.go 组织写事务闭包的**同连接形状门**（复验 F4）。
//
// 事务闭包（`orgFundPolicyTx` / `orgFundWalletTx` / `orgFundTransferTx` 的 fn）只许经
// `tx repository.TxStore` 面访问持久化。闭包里出现 `s.store.<X>` = 用池面另取一个
// 连接：事务已持行锁（如 organizations FOR UPDATE）时再申请第二个池连接，在
// MaxConns 打满时与等锁方互相等待——PG 死锁检测看不到它，最坏耗到 ctx 取消 /
// lock_timeout。这类缺陷单事务语义完全正确，只有并发压力或结构门才看得见。
//
// 变异锚（复验 l 同型）：把 CreateOrgInvite 里的 tx.OrgMemberEmailActive /
// tx.GetPendingOrgInvite 改回 s.store.* ⇒ 本门红。

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// orgTxWrappers 三个事务封装（service.org_funds.go）：闭包内一律只许用 tx 面。
var orgTxWrappers = map[string]bool{
	"orgFundPolicyTx":   true,
	"orgFundWalletTx":   true,
	"orgFundTransferTx": true,
}

// txClosuresIn 收集 fn 体内所有事务封装调用的函数字面量。
func txClosuresIn(fn *ast.FuncDecl) []*ast.FuncLit {
	var out []*ast.FuncLit
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !orgTxWrappers[sel.Sel.Name] || len(call.Args) == 0 {
			return true
		}
		if lit, ok := call.Args[len(call.Args)-1].(*ast.FuncLit); ok {
			out = append(out, lit)
		}
		return true
	})
	return out
}

// TestOrgTxClosuresUseSameConnectionF4 结构门：事务闭包内不得出现 s.store.<X>。
func TestOrgTxClosuresUseSameConnectionF4(t *testing.T) {
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	dir := filepath.Dir(self)

	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	require.NoError(t, err)
	var (
		closures int
		offender []string
	)
	for _, path := range files {
		base := filepath.Base(path)
		if filepath.Ext(base) != ".go" || (len(base) > 8 && base[len(base)-8:] == "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		require.NoError(t, err)
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, src, 0)
		require.NoError(t, err)
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			for _, lit := range txClosuresIn(fn) {
				closures++
				ast.Inspect(lit, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					root, ok := sel.X.(*ast.Ident)
					if ok && root.Name == "s" && sel.Sel.Name == "store" {
						offender = append(offender, fset.Position(sel.Pos()).String())
					}
					return true
				})
			}
		}
	}
	require.GreaterOrEqual(t, closures, 8, "事务闭包扫描面疑似失效（找不到足够的 orgFund*Tx 回调）")
	require.Empty(t, offender,
		"事务闭包里禁止经 s.store 另取池连接（F4：持锁等连接 = PG 检测不到的 Go 侧死锁）：%v", offender)
}

// TestCreateOrgInvitePreChecksOnTxFace 邀请创建的重复/已成员判定必须在事务闭包内
// 经 tx 面读（F4 的行为面：两条判定读的接收者必须是 tx）。
func TestCreateOrgInvitePreChecksOnTxFace(t *testing.T) {
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	path := filepath.Join(filepath.Dir(self), "org_invites.go")
	src, err := os.ReadFile(path)
	require.NoError(t, err)
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, 0)
	require.NoError(t, err)
	var create *ast.FuncDecl
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == "CreateOrgInvite" && fn.Body != nil {
			create = fn
		}
	}
	require.NotNil(t, create, "未找到 CreateOrgInvite（改名/搬文件必须同步本门）")
	closures := txClosuresIn(create)
	require.Len(t, closures, 1, "CreateOrgInvite 必须恰有一个事务闭包")

	var memberOnTx, pendingOnTx, memberOnStore, pendingOnStore bool
	ast.Inspect(closures[0], func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		root, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		switch sel.Sel.Name {
		case "OrgMemberEmailActive":
			memberOnTx = memberOnTx || root.Name == "tx"
			memberOnStore = memberOnStore || root.Name == "s"
		case "GetPendingOrgInvite":
			pendingOnTx = pendingOnTx || root.Name == "tx"
			pendingOnStore = pendingOnStore || root.Name == "s"
		}
		return true
	})
	require.True(t, memberOnTx, "CreateOrgInvite 的「已是成员」判定必须在事务闭包内用 tx.OrgMemberEmailActive")
	require.True(t, pendingOnTx, "CreateOrgInvite 的「重复 pending」判定必须在事务闭包内用 tx.GetPendingOrgInvite")
	require.False(t, memberOnStore, "不得经 s.store.OrgMemberEmailActive（另取池连接，F4）")
	require.False(t, pendingOnStore, "不得经 s.store.GetPendingOrgInvite（另取池连接，F4）")
}
