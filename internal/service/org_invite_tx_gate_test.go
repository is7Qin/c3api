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

// TestAcceptEmailCheckInsideTx F3/F2 结构门：accept 的收件人判据必须在**事务闭包内**
// 经共享 helper `orgInviteRecipient` 完成（helper 内 `tx.UsersByNormalizedEmail` 与
// FOR UPDATE 的邀请行同一连接）。
//
// 变异锚（复验 l）：把该判定挪回事务外（s.store.GetUser + emailNormalized 比较），
// 或整段删掉，本门即红——它是唯一能在「行为用例仍绿」时抓住位置回退的门。
func TestAcceptEmailCheckInsideTx(t *testing.T) {
	fset, funcs := parseOrgInvitesFile(t)
	accept := funcs["AcceptInvitation"]
	require.NotNil(t, accept, "未找到 AcceptInvitation（改名/搬文件必须同步本门）")
	closures := txClosuresIn(accept)
	require.Len(t, closures, 1, "AcceptInvitation 必须恰有一个事务闭包")

	require.True(t, orgInviteClosureCallsRecipient(closures[0]),
		"accept 的收件人判据必须在事务闭包内调 orgInviteRecipient(ctx, tx, …)（F3：与 FOR UPDATE 行同一连接）")
	require.Empty(t, orgInviteEmailChecksOutsideClosure(fset, accept, closures),
		"accept 的邮箱校验只许有一处且在事务闭包内（F3）")
}

// TestDeclineEmailCheckInsideTx N1 结构门：decline 与 accept 用**同一**收件人判据——
// 事务闭包内调 `orgInviteRecipient(ctx, tx, …)`，闭包外不得回退到
// 「GetUser + emailNormalized 折叠比较」（旧实现如此：大小写变体账号因此可以把别人
// 邮箱的邀请拒掉——decline 落终态是 griefing，不授权但影响可用性）。
func TestDeclineEmailCheckInsideTx(t *testing.T) {
	fset, funcs := parseOrgInvitesFile(t)
	decline := funcs["DeclineInvitation"]
	require.NotNil(t, decline, "未找到 DeclineInvitation（改名/搬文件必须同步本门）")
	closures := txClosuresIn(decline)
	require.Len(t, closures, 1, "DeclineInvitation 必须恰有一个事务闭包")

	require.True(t, orgInviteClosureCallsRecipient(closures[0]),
		"decline 的收件人判据必须与 accept 同一个 orgInviteRecipient(ctx, tx, …)")
	require.Empty(t, orgInviteEmailChecksOutsideClosure(fset, decline, closures),
		"decline 的收件人校验只许有一处且在事务闭包内（N1：事务外折叠比较可被大小写变体利用）")
}

// TestOrgInviteRecipientSingleImplementation 「同一套判据」是**单点实现**：全文件
// `UsersByNormalizedEmail` 读点恰 1 处（helper 内、tx 面），helper 恰被 accept /
// decline 各调一次——任一端另写一份邮箱比较（或 helper 分叉成两份）即红。
func TestOrgInviteRecipientSingleImplementation(t *testing.T) {
	_, funcs := parseOrgInvitesFile(t)

	helper := funcs["orgInviteRecipient"]
	require.NotNil(t, helper, "共享收件人判据 orgInviteRecipient 必须存在（accept/decline 唯一实现）")

	// tx 形参必须是 repository.TxStore：池面 store 会在事务外另取连接。
	var txParam bool
	for _, field := range helper.Type.Params.List {
		if orgIsTxStoreType(field.Type) {
			txParam = true
		}
	}
	require.True(t, txParam, "orgInviteRecipient 必须收 repository.TxStore（事务面才是唯一读点）")

	// 全文件唯一读点必须落在 helper 内，且接收者是 tx。
	readsInHelper, readsElsewhere, pooled := 0, 0, false
	for name, fn := range funcs {
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "UsersByNormalizedEmail" {
				return true
			}
			if name != "orgInviteRecipient" {
				readsElsewhere++
				return true
			}
			readsInHelper++
			if root, ok := sel.X.(*ast.Ident); !ok || root.Name != "tx" {
				pooled = true
			}
			return true
		})
	}
	require.Zero(t, readsElsewhere, "UsersByNormalizedEmail 只许在 orgInviteRecipient 内读（第二处 = 复制判据）")
	require.Equal(t, 1, readsInHelper, "orgInviteRecipient 必须恰有一处 UsersByNormalizedEmail 读点")
	require.False(t, pooled, "账号集读点必须是 tx 面（别的接收者 = 另一条连接）")

	// 调用点：accept/decline 各恰一处（共 2 处）。
	calls := 0
	for _, name := range []string{"AcceptInvitation", "DeclineInvitation"} {
		fn := funcs[name]
		require.NotNil(t, fn, "未找到 %s（改名/搬文件必须同步本门）", name)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "orgInviteRecipient" {
					calls++
				}
			}
			return true
		})
	}
	require.Equal(t, 2, calls, "orgInviteRecipient 必须恰被 accept/decline 各调一次（同一套判据，不复制）")
}

// parseOrgInvitesFile 解析 org_invites.go 生产源码，按函数名索引带函数体的 FuncDecl。
func parseOrgInvitesFile(t *testing.T) (*token.FileSet, map[string]*ast.FuncDecl) {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	path := filepath.Join(filepath.Dir(self), "org_invites.go")
	src, err := os.ReadFile(path)
	require.NoError(t, err)
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, 0)
	require.NoError(t, err)
	out := map[string]*ast.FuncDecl{}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Body != nil {
			out[fn.Name.Name] = fn
		}
	}
	return fset, out
}

// orgInviteClosureCallsRecipient 闭包内是否以 tx 面调共享判据
// `orgInviteRecipient(ctx, tx, …)`（tx 必须是第二个实参——池面调用不算）。
func orgInviteClosureCallsRecipient(closure *ast.FuncLit) bool {
	found := false
	ast.Inspect(closure, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		id, ok := call.Fun.(*ast.Ident)
		if !ok || id.Name != "orgInviteRecipient" || len(call.Args) < 2 {
			return true
		}
		if txArg, ok := call.Args[1].(*ast.Ident); ok && txArg.Name == "tx" {
			found = true
		}
		return true
	})
	return found
}

// orgInviteEmailChecksOutsideClosure 事务闭包之外出现的邮箱比对调用（F3 的 TOCTOU 面）。
func orgInviteEmailChecksOutsideClosure(fset *token.FileSet, fn *ast.FuncDecl, closures []*ast.FuncLit) []string {
	skip := map[ast.Node]bool{}
	for _, lit := range closures {
		skip[lit] = true
	}
	var outside []string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil || skip[n] {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.SelectorExpr:
			if fun.Sel.Name == "GetUser" || fun.Sel.Name == "UsersByNormalizedEmail" {
				outside = append(outside, fset.Position(call.Pos()).String()+" "+fun.Sel.Name)
			}
		case *ast.Ident:
			if fun.Name == "emailNormalized" {
				outside = append(outside, fset.Position(call.Pos()).String()+" emailNormalized")
			}
		}
		return true
	})
	return outside
}
