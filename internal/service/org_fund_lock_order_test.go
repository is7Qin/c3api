// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// org_fund_lock_order_test.go 资金写事务的**锁序形状门**（K7′，P3 真库裁决）。
//
// 全局全序：`org_wallets → organizations(FOR KEY SHARE) → org_members → users`。
// 服务层把事务锚点收敛到两个唯一形态（org_funds.go）：
//
//	orgFundWalletTx  动钱包：**不**预锁 organizations（首锁钱包行；organizations 只由
//	                 org_balance_logs 的外键 KEY SHARE 在语句末尾取得）；
//	orgFundPolicyTx  动成员/审计行：**首语句** LockOrganization（organizations 锚），
//	                 然后才是 org_members / 流水。
//
// 为什么用源码形状门而不是只靠并发用例：这两种形状的失败模式是**事务间**的
// ABBA（40P01），单事务内的语义完全正确——并发用例的调度运气会让回归变成偶发。
// 真库确定性交错门在 repository（TestPGOrgNoDeadlockSettleReplace /
// TestPGOrgNoDeadlockResetReplace），本门钉住「锚点形状」本身。
//
// 判据按函数边界定位（不按行号：注释/空行移动不让门假红）。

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

// callsIn 收集节点内所有被调函数名（selector 末段 + 裸标识符）。
func callsIn(n ast.Node) map[string]int {
	calls := map[string]int{}
	ast.Inspect(n, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.SelectorExpr:
			calls[fun.Sel.Name]++
		case *ast.Ident:
			calls[fun.Name]++
		}
		return true
	})
	return calls
}

// serviceFuncBody 取 org_funds.go 里的函数体（含方法）。
func serviceFuncBody(t *testing.T, f *ast.File, name string) *ast.FuncDecl {
	t.Helper()
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != name || fn.Body == nil {
			continue
		}
		return fn
	}
	t.Fatalf("未找到函数 %s（改名/搬文件必须同步本门）", name)
	return nil
}

// TestOrgFundTxLockOrderShape 两个事务形态的锚点形状 + 各写入口用对形态。
func TestOrgFundTxLockOrderShape(t *testing.T) {
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	path := filepath.Join(filepath.Dir(self), "org_funds.go")
	src, err := os.ReadFile(path)
	require.NoError(t, err)
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, 0)
	require.NoError(t, err)

	// ① orgFundPolicyTx：WithTx 闭包的**第一条语句**必须是 LockOrganization。
	policy := serviceFuncBody(t, f, "orgFundPolicyTx")
	var (
		withTxLit    *ast.FuncLit
		firstIsLock  bool
		firstStmtErr string
	)
	ast.Inspect(policy.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || withTxLit != nil {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "WithTx" || len(call.Args) == 0 {
			return true
		}
		lit, ok := call.Args[len(call.Args)-1].(*ast.FuncLit)
		if !ok || len(lit.Body.List) == 0 {
			return true
		}
		withTxLit = lit
		ifStmt, ok := lit.Body.List[0].(*ast.IfStmt)
		if !ok {
			firstStmtErr = "第一条语句不是 if 语句"
			return true
		}
		calls := callsIn(ifStmt)
		firstIsLock = calls["LockOrganization"] == 1
		if !firstIsLock {
			firstStmtErr = "第一条语句没有唯一一次 LockOrganization 调用"
		}
		return true
	})
	require.NotNil(t, withTxLit, "orgFundPolicyTx 必须以 store.WithTx 承载事务")
	require.True(t, firstIsLock,
		"orgFundPolicyTx 的事务首语句必须是 `if err := tx.LockOrganization(ctx, orgID)`（organizations 锚）：%s", firstStmtErr)

	// ② orgFundWalletTx：**不得**出现 LockOrganization（钱包必须先行，否则 credit × settle 成环）。
	wallet := serviceFuncBody(t, f, "orgFundWalletTx")
	require.Zero(t, callsIn(wallet.Body)["LockOrganization"],
		"orgFundWalletTx 不得调用 LockOrganization——钱包事务序是 org_wallets → organizations，预锁组织是与结算/转账的 ABBA 形态")

	// ③ 入口-形态对应关系：钱包写走 wallet 形态；成员/审计写走 policy 形态。
	require.Equal(t, 1, callsIn(serviceFuncBody(t, f, "orgWalletWrite").Body)["orgFundWalletTx"],
		"credit/debit/write_off 必须走 orgFundWalletTx（钱包先行）")
	for _, name := range []string{"UpdateOrgMemberFunds", "ResetOrgMemberBudget"} {
		calls := callsIn(serviceFuncBody(t, f, name).Body)
		require.Equal(t, 1, calls["orgFundPolicyTx"],
			"%s 必须走 orgFundPolicyTx（organizations 锚先行）", name)
		require.Zero(t, calls["orgFundWalletTx"], "%s 不得走钱包形态（它动的是 org_members/审计行）", name)
	}
}
