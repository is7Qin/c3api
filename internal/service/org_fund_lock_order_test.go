// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// org_fund_lock_order_test.go 资金写事务的**锁序形状门**（K7′，P3 真库裁决；P4 设计
// 评审 D1 把它从「三个入口 + 注释」扩成「入口 → 封装 → 首锁资源」）。
//
// 全局全序：`org_wallets → organizations(FOR KEY SHARE) → org_members → users`。
// 服务层把事务锚点收敛到三个封装形态（org_funds.go）：
//
//	orgFundWalletTx   动钱包：**不**预锁 organizations（首锁钱包行；organizations 只由
//	                  org_balance_logs 的外键 KEY SHARE 在语句末尾取得）；
//	orgFundPolicyTx   动成员/审计/邀请行：**首语句** LockOrganization（organizations 锚），
//	                  然后才是 org_members / org_invites / 流水；
//	orgFundTransferTx 转账：**不**预锁 organizations——首锁 org_wallets，由
//	                  repository.TransferOrgFunds 的前两条语句落地。
//
// # 三层判据（P4 起）
//
//  1. **形状**（TestOrgFundTxLockOrderShape）：policy 首语句锚 = LockOrganization；
//     wallet/transfer 形态不得预锁 organizations；
//  2. **首锁资源**（TestOrgFundTxFirstLockAnchors）：orgTxForms 把每个形态映射到它的
//     首锁资源，并逐项用 repository 的**实际加锁调用序**证明（lockOrgWallet /
//     lockOrganization 的 SQL 确实是 `… FOR UPDATE`）——资源名不是注释类比的标签；
//  3. **入口 → 形态**（TestOrgFundEntryTxForms）：P3+P4 的**每个**写入口在
//     orgWriteEntryForms 里登记唯一合法封装；反向完整性断言要求「调用了事务封装的
//     service 函数集合 ≡ 表键集合」⇒ 新增写入口必须登记（这条就是「新增入口要改哪
//     一行」的答案，也是 P4 十个写入口在 P3 门里缺位的补丁）。
//
// primitive ↔ wrapper 的**反向校验**（原语塞错封装 = 首锁资源变成另一个，P4 真库负
// 对照 246/500 40P01）在同 package 的 org_primitive_gate_test.go：
// orgWrapperAllowedPrimitives / orgWrapperPrimitiveMismatches。
//
// 为什么用源码形状门而不是只靠并发用例：这些形态的失败模式是**事务间**的 ABBA
// （40P01），单事务内的语义完全正确——并发用例的调度运气会让回归变成偶发
// （CI 无 -race）。真库确定性交错门在 repository（TestPGOrgNoDeadlockSettleReplace /
// TestPGOrgNoDeadlockResetReplace），本门钉住「锚点形状 + 入口配对」本身。
//
// 判据按函数边界定位（不按行号：注释/空行移动不让门假红）。

import (
	"fmt"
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

// orgTxForms 事务形态 → **首锁资源**（K7′ 全序的组织域前缀）。这是 P4 的
// machine-readable 契约：注释里写「policy 先锁 organizations / transfer 与 wallet
// 先锁 org_wallets」没人能执行，表 + TestOrgFundTxFirstLockAnchors 的 AST/SQL 断言可以。
//
// 证据链（每个值都在 TestOrgFundTxFirstLockAnchors 里被证明）：
//   - organizations：service orgFundPolicyTx 的 WithTx 闭包**首语句** LockOrganization，
//     且 repository.lockOrganization 的 SQL 是 organizations 行 `FOR UPDATE`；
//   - org_wallets：repository.TransferOrgFunds 的**第一个加锁调用**是 lockOrgWallet，
//     repository credit/debit/write_off 的第一加锁调用同样是 lockOrgWallet，且
//     lockOrgWallet 的 SQL 是 org_wallets 行 `FOR UPDATE`；
//   - orgWalletWrite 是钱包分派器（自己不开事务）：把入口闭包交给 orgFundWalletTx，
//     首锁资源随之为 org_wallets。
var orgTxForms = map[string]string{
	"orgFundPolicyTx":   "organizations",
	"orgFundTransferTx": "org_wallets",
	"orgFundWalletTx":   "org_wallets",
	"orgWalletWrite":    "org_wallets",
}

// orgWriteEntryForms 每个**写入口**唯一合法的事务形态（入口 → 封装）。判据：方法体内
// **恰一次**目标封装调用 + **零次**其它形态调用。表驱动 ⇒ 「转账复用 policy 形态」
// （O-first = 246/500 40P01）与「成员软删改走 transfer 形态」（org_members →
// organizations 下行序，与 P1 替换写构成确定性 ABBA）两种最自然的错误重构都会红。
//
// 新增写入口必须登记本表（TestOrgFundEntryTxForms 的完整性断言会红）——登记时同时
// 想一遍「它动的是钱包还是成员/审计行」，这正是这张表想逼出来的那个判断。
var orgWriteEntryForms = map[string]string{
	// —— 钱包族（P3）：经分派器 orgWalletWrite → orgFundWalletTx ——
	"CreditOrgWallet":   "orgWalletWrite",
	"DebitOrgWallet":    "orgWalletWrite",
	"WriteOffOrgWallet": "orgWalletWrite",
	// 分派器本身（钱包形态的唯一转接点；不是对外入口，但必须登记否则完整性红）。
	"orgWalletWrite": "orgFundWalletTx",

	// —— 成员/审计/邀请族（P3 admin 面 + P4 owner 面）：policy 形态（organizations 锚先行）——
	"UpdateOrgMemberFunds":        "orgFundPolicyTx", // P3 admin 成员额度/开关
	"ResetOrgMemberBudget":        "orgFundPolicyTx", // P3 admin 额度重置
	"PatchOwnerOrganization":      "orgFundPolicyTx", // P4 组织改名
	"RemoveOrgMemberByOwner":      "orgFundPolicyTx", // P4 成员软删
	"UpdateOrgMemberFundsByOwner": "orgFundPolicyTx", // P4 成员开关/额度
	"ResetOrgMemberBudgetByOwner": "orgFundPolicyTx", // P4 额度重置
	"CreateOrgInvite":             "orgFundPolicyTx", // P4 邀请创建
	"ResendOrgInvite":             "orgFundPolicyTx", // P4 邀请重发
	"RevokeOrgInvite":             "orgFundPolicyTx", // P4 邀请撤销
	"AcceptInvitation":            "orgFundPolicyTx", // P4 接受邀请（落成员行）
	"DeclineInvitation":           "orgFundPolicyTx", // P4 拒绝邀请
	"expireOrgInvite":             "orgFundPolicyTx", // P4 惰性 expired 迁移（独立短事务）
	"LeaveMyOrganization":         "orgFundPolicyTx", // S2 成员自退（软删 + member_leave 审计）

	// —— 转账（P4）：transfer 形态（钱包先行；organizations 只由 repo 原语取 KEY SHARE）——
	"TransferOrgFunds": "orgFundTransferTx",
}

// orgFundLockCallNames 参与组织域锁序的调用名（首锁资源断言的取值域：
// service 侧是 `LockOrganization`，repository 侧是未导出的小写实现）。
var orgFundLockCallNames = map[string]bool{
	"LockOrganization":         true,
	"lockOrganization":         true,
	"LockOrgWallet":            true,
	"lockOrgWallet":            true,
	"LockOrganizationKeyShare": true,
	"lockOrganizationKeyShare": true,
	"LockOrgOwner":             true,
	"LockOrgMember":            true,
}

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

// serviceFuncBody 取指定文件的函数体（含方法；按文件定位的扫描器自测用）。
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

// orgServiceFuncs 解析 internal/service 下全部非测试 Go 文件的函数/方法声明。
// 写入口散在 org_funds.go / org_owner.go / org_invites.go / org_transfer.go：按文件
// 硬编码会让「搬文件」变成假红，按函数边界定位与本文件既有判据一致。
// 同名方法可能出现在不同接收者上 ⇒ 返回值允许重名，按名查找时要求恰一条。
func orgServiceFuncs(t *testing.T) map[string][]*ast.FuncDecl {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	paths, err := filepath.Glob(filepath.Join(filepath.Dir(self), "*.go"))
	require.NoError(t, err)
	out := map[string][]*ast.FuncDecl{}
	fset := token.NewFileSet()
	for _, path := range paths {
		if filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, perr := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, perr)
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			out[fn.Name.Name] = append(out[fn.Name.Name], fn)
		}
	}
	require.NotEmpty(t, out, "service 生产代码解析失败（扫描器坏了，门会静默放行一切）")
	return out
}

// orgEntryFunc 按名取唯一的函数声明（写入口/封装都不允许重名，重名即歧义 ⇒ 红）。
func orgEntryFunc(t *testing.T, decls map[string][]*ast.FuncDecl, name string) *ast.FuncDecl {
	t.Helper()
	fns := decls[name]
	require.Len(t, fns, 1, "service 包内函数 %s 必须恰一处（本门按函数名定位；改名/重名都要同步）", name)
	return fns[0]
}

// orgFirstWithTxClosure 函数体内第一个 `store.WithTx` 的闭包实参（封装实现的首语句
// 锚落点；withOrgWriteRetry 那层闭包不带 tx 形参，不是判据对象）。
func orgFirstWithTxClosure(fn *ast.FuncDecl) *ast.FuncLit {
	var out *ast.FuncLit
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if out != nil {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "WithTx" || len(call.Args) == 0 {
			return true
		}
		lit, ok := call.Args[len(call.Args)-1].(*ast.FuncLit)
		if !ok {
			return true
		}
		out = lit
		return false
	})
	return out
}

// orgFirstStmtAnchor 返回 WithTx 闭包**首语句**里的唯一调用名（`if err := tx.X(…)`
// 形态），非该形态时返回诊断原因（首语句是门钉死的事实，错形态必须可读地红）。
func orgFirstStmtAnchor(fn *ast.FuncDecl) (anchor, why string) {
	lit := orgFirstWithTxClosure(fn)
	if lit == nil || lit.Type == nil || lit.Type.Params == nil {
		return "", "函数体内没有 store.WithTx 闭包"
	}
	if len(lit.Body.List) == 0 {
		return "", "WithTx 闭包为空"
	}
	ifStmt, ok := lit.Body.List[0].(*ast.IfStmt)
	if !ok {
		return "", "首语句不是 if 语句"
	}
	calls := callsIn(ifStmt)
	if len(calls) != 1 {
		return "", fmt.Sprintf("首语句的调用不唯一（%d 个）", len(calls))
	}
	for name := range calls {
		return name, ""
	}
	return "", "首语句没有任何调用"
}

// orgRepoFuncBody 解析 repository 下的函数体（首锁资源的实现侧证据：加锁调用序 +
// SQL 里的 `FROM public.<table>` / `FOR UPDATE`）。
func orgRepoFuncBody(t *testing.T, repoRoot, file, name string) *ast.FuncDecl {
	t.Helper()
	path := filepath.Join(repoRoot, "internal", "repository", file)
	src, err := os.ReadFile(path)
	require.NoError(t, err)
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, 0)
	require.NoError(t, err)
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == name && fn.Body != nil {
			return fn
		}
	}
	t.Fatalf("internal/repository/%s 里未找到函数 %s（改名/搬文件必须同步本门）", file, name)
	return nil
}

// orgLockCallsIn 按源码顺序返回节点内的**加锁**调用名（orgFundLockCallNames 过滤）。
func orgLockCallsIn(n ast.Node) []string {
	var out []string
	ast.Inspect(n, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		var name string
		switch fun := call.Fun.(type) {
		case *ast.SelectorExpr:
			name = fun.Sel.Name
		case *ast.Ident:
			name = fun.Name
		}
		if orgFundLockCallNames[name] {
			out = append(out, name)
		}
		return true
	})
	return out
}

// orgStringLiterals 拼接节点内的全部字符串字面量（SQL 断言用：首锁资源必须能落到
// 实现里的 `FROM public.<table>` + `FOR UPDATE`，而不是只活在注释/表里）。
func orgStringLiterals(n ast.Node) string {
	var b []byte
	ast.Inspect(n, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		b = append(b, lit.Value...)
		b = append(b, '\n')
		return true
	})
	return string(b)
}

// sortedWrapperKeys 排序后的入口表键（错误信息与断言顺序确定）。
func sortedWrapperKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestOrgFundTxLockOrderShape 两个事务形态的锚点形状（P3 原判据；transfer 形态在
// P4 加入「不得预锁 organizations」）。
func TestOrgFundTxLockOrderShape(t *testing.T) {
	decls := orgServiceFuncs(t)

	// ① orgFundPolicyTx：WithTx 闭包的**第一条语句**必须是 LockOrganization。
	policy := orgEntryFunc(t, decls, "orgFundPolicyTx")
	require.NotNil(t, orgFirstWithTxClosure(policy), "orgFundPolicyTx 必须以 store.WithTx 承载事务")
	anchor, why := orgFirstStmtAnchor(policy)
	require.Equal(t, "LockOrganization", anchor,
		"orgFundPolicyTx 的事务首语句必须是 `if err := tx.LockOrganization(ctx, orgID)`（organizations 锚）：%s", why)

	// ② orgFundWalletTx：**不得**出现 LockOrganization（钱包必须先行，否则 credit × settle 成环）。
	require.Zero(t, callsIn(orgEntryFunc(t, decls, "orgFundWalletTx").Body)["LockOrganization"],
		"orgFundWalletTx 不得调用 LockOrganization——钱包事务序是 org_wallets → organizations，预锁组织是与结算/转账的 ABBA 形态")

	// ③ orgFundTransferTx：**不得**出现 LockOrganization（转账同样是钱包先行；首锁由
	//    repository.TransferOrgFunds 落地，见 TestOrgFundTxFirstLockAnchors）。
	require.Zero(t, callsIn(orgEntryFunc(t, decls, "orgFundTransferTx").Body)["LockOrganization"],
		"orgFundTransferTx 不得调用 LockOrganization——转账首锁是 org_wallets（O-first = transfer-in × credit 246/500 40P01）")
}

// TestOrgFundTxFirstLockAnchors 首锁资源的实现侧证据：orgTxForms 的每一格都必须能
// 在 service（首语句锚）与 repository（加锁调用序 + SQL）里被指认。
func TestOrgFundTxFirstLockAnchors(t *testing.T) {
	decls := orgServiceFuncs(t)
	repoRoot := orgGateRepoRoot(t)

	// ① 两张表互相闭合：新增封装必须同时登记「允许原语」（primitive gate）与
	//    「首锁资源」（本表），否则没有判据可依据。
	for wrapper := range orgTxWrapperNames {
		require.NotEmpty(t, orgTxForms[wrapper], "封装 %s 没有登记首锁资源（orgTxForms）", wrapper)
	}
	for wrapper := range orgTxForms {
		require.True(t, orgTxWrapperNames[wrapper], "orgTxForms 含非事务封装名 %s（拼错？）", wrapper)
	}

	// ② organizations 锚：service 首语句 + repository SQL 双证。
	policy := orgEntryFunc(t, decls, "orgFundPolicyTx")
	anchor, why := orgFirstStmtAnchor(policy)
	require.Equal(t, "LockOrganization", anchor, "orgFundPolicyTx 首语句锚：%s", why)
	require.Equal(t, "organizations", orgTxForms["orgFundPolicyTx"])
	lockOrg := orgRepoFuncBody(t, repoRoot, "org_repo.go", "lockOrganization")
	require.Contains(t, orgStringLiterals(lockOrg), "FROM public.organizations",
		"首锁资源「organizations」必须能在 lockOrganization 的 SQL 里指认")
	require.Contains(t, orgStringLiterals(lockOrg), "FOR UPDATE",
		"organizations 锚必须是 FOR UPDATE（不是 KEY SHARE——那是转账的第二锁）")

	// ③ org_wallets 锚（转账）：repository.TransferOrgFunds 的加锁调用序。
	transfer := orgRepoFuncBody(t, repoRoot, "org_owner_repo.go", "TransferOrgFunds")
	transferLocks := orgLockCallsIn(transfer.Body)
	require.NotEmpty(t, transferLocks, "TransferOrgFunds 必须自己持有加锁语句（首锁 = org_wallets）")
	require.Equal(t, "lockOrgWallet", transferLocks[0],
		"转账事务首锁必须是 org_wallets（K7′ 钱包先行；变异成 organizations-first = transfer-in × credit 246/500 40P01）")
	require.NotContains(t, transferLocks, "lockOrganization",
		"转账不得先锁 organizations（FOR UPDATE）——那是 policy 形态的锚")
	require.Contains(t, transferLocks, "lockOrganizationKeyShare",
		"转账第二锁必须是 organizations FOR KEY SHARE（与结算车道的 weak lock 兼容）")
	require.Equal(t, "org_wallets", orgTxForms["orgFundTransferTx"])
	lockWallet := orgRepoFuncBody(t, repoRoot, "org_funds_repo.go", "lockOrgWallet")
	require.Contains(t, orgStringLiterals(lockWallet), "FROM public.org_wallets",
		"首锁资源「org_wallets」必须能在 lockOrgWallet 的 SQL 里指认")
	require.Contains(t, orgStringLiterals(lockWallet), "FOR UPDATE")

	// ④ org_wallets 锚（钱包族）：credit/debit/write_off 的第一个加锁调用。
	for _, name := range []string{"CreditOrgWallet", "DebitOrgWallet", "WriteOffOrgWallet"} {
		fn := orgRepoFuncBody(t, repoRoot, "org_funds_repo.go", name)
		locks := orgLockCallsIn(fn.Body)
		require.NotEmpty(t, locks, "%s 的锁序由它自己落地（service 只在封装里转调）", name)
		require.Equal(t, "lockOrgWallet", locks[0], "%s 的首个加锁调用必须是 org_wallets 行（钱包先行）", name)
		require.NotContains(t, locks, "lockOrganization", "%s 不得先锁 organizations（credit × settle ABBA）", name)
	}

	// ⑤ 分派器继承钱包形态：orgWalletWrite 恰一次 orgFundWalletTx（自己不开事务）。
	require.Equal(t, 1, callsIn(orgEntryFunc(t, decls, "orgWalletWrite").Body)["orgFundWalletTx"],
		"orgWalletWrite 是钱包分派器：必须把闭包交给 orgFundWalletTx 执行（首锁资源随之为 org_wallets）")
}

// orgSingleStatementCreateEntry 组织写入口里**唯一**合法的「无事务封装」形态：
// 单条数据修改 CTE（一次往返原子完成 organizations + org_wallets + org_members +
// org_audit_log）。它不是漏登记 orgWriteEntryForms 的例外，而是**另一种结构**：
// 四个 INSERT 之间没有读-判-写依赖（owner 资格判据是部分唯一索引
// `org_members_active_user`），单语句天然原子 ⇒ 没有「首锁资源」可登记，也不参与
// K7′ 锁序族（不自取任何行锁）。
//
// spec §6 S1 把它钉成单语句（不是多语句事务），本门把这条决定变成机器判据：
// 入口里**恰零次**事务封装调用 + **恰一次** `store.CreateOrganizationForOwner`。
// 谁想改成多语句事务，必须先把该方法从本表移除并登记进 orgWriteEntryForms /
// orgRawPrimitiveNames（有意摩擦，不允许静默落地）。
var orgSingleStatementCreateEntry = "CreateMyOrganization"

// TestOrgCreateEntryStaysSingleStatement 用户自建组织（org-admin-completeness S1）
// 的写形态门：单条 CTE，不经任何事务封装。
func TestOrgCreateEntryStaysSingleStatement(t *testing.T) {
	decls := orgServiceFuncs(t)
	fn := orgEntryFunc(t, decls, orgSingleStatementCreateEntry)
	calls := callsIn(fn.Body)
	for wrapper := range orgTxWrapperNames {
		require.Zero(t, calls[wrapper],
			"%s 必须走**单条 CTE**（spec §6 S1）：不得调用事务封装 %s——改成多语句事务要先改 spec 并把原语登记进 orgRawPrimitiveNames/orgWriteEntryForms",
			orgSingleStatementCreateEntry, wrapper)
	}
	require.Equal(t, 1, calls["CreateOrganizationForOwner"],
		"%s 必须恰一次调用 store.CreateOrganizationForOwner（单条 CTE = 唯一写语句）", orgSingleStatementCreateEntry)
	// 反向：它也不得进 orgWriteEntryForms（那张表的语义是「走哪个封装」，本入口没有）。
	_, registered := orgWriteEntryForms[orgSingleStatementCreateEntry]
	require.False(t, registered,
		"%s 是单语句形态，不得登记进 orgWriteEntryForms（那张表只收走事务封装的入口）", orgSingleStatementCreateEntry)
}

// TestOrgFundEntryTxForms 入口 → 形态映射（P4 设计评审 D1）：每个写入口恰走一个
// 语义对应的封装，且**没有**未登记的封装调用点。
func TestOrgFundEntryTxForms(t *testing.T) {
	decls := orgServiceFuncs(t)

	// ① 表自身闭合：入口 → 封装 → 首锁资源三段都要能走通。
	for _, entry := range sortedWrapperKeys(orgWriteEntryForms) {
		wrapper := orgWriteEntryForms[entry]
		require.NotEmpty(t, orgTxForms[wrapper], "入口 %s → 封装 %s 没有首锁资源登记（orgTxForms）", entry, wrapper)
	}

	// ② 每个入口：恰一次目标封装 + 零次其它形态（配对错误的两种实测形态都在此红）。
	for _, entry := range sortedWrapperKeys(orgWriteEntryForms) {
		fn := orgEntryFunc(t, decls, entry)
		calls := callsIn(fn.Body)
		want := orgWriteEntryForms[entry]
		require.Equal(t, 1, calls[want],
			"写入口 %s 必须恰一次走 %s（该形态首锁资源 = %s）", entry, want, orgTxForms[want])
		for other := range orgTxWrapperNames {
			if other == want {
				continue
			}
			require.Zero(t, calls[other],
				"写入口 %s 不得调用 %s（事务形态唯一：调错形态 = 首锁资源变成 %s，与 K7′ 全序反向）",
				entry, other, orgTxForms[other])
		}
	}

	// ③ 反向完整性：service 里**所有**调用事务封装的函数都必须在表里。新增写路径若
	// 绕过登记，这里红——而不是靠人记得「加一行」（D1 的"新增入口要改哪一行"）。
	var unregistered []string
	for name, fns := range decls {
		for _, fn := range fns {
			calls := callsIn(fn.Body)
			for wrapper := range orgTxWrapperNames {
				if calls[wrapper] == 0 {
					continue
				}
				if want, ok := orgWriteEntryForms[name]; !ok || want != wrapper {
					unregistered = append(unregistered, fmt.Sprintf("%s → %s", name, wrapper))
				}
			}
		}
	}
	require.Empty(t, unregistered,
		"调用事务封装的 service 函数必须在 orgWriteEntryForms 登记唯一形态（新增写入口 = 登记一行；否则「哪个入口用什么锁序」又退回注释）：%v", unregistered)

	// ④ P4 冻结面的自证（表被误删/改错时这一层先红，不依赖表的遍历顺序）：
	//    转账 → transfer 形态；成员/邀请/改名 → policy 形态。
	for entry, want := range map[string]string{
		"TransferOrgFunds":            "orgFundTransferTx",
		"RemoveOrgMemberByOwner":      "orgFundPolicyTx",
		"PatchOwnerOrganization":      "orgFundPolicyTx",
		"UpdateOrgMemberFundsByOwner": "orgFundPolicyTx",
		"ResetOrgMemberBudgetByOwner": "orgFundPolicyTx",
		"CreateOrgInvite":             "orgFundPolicyTx",
		"ResendOrgInvite":             "orgFundPolicyTx",
		"RevokeOrgInvite":             "orgFundPolicyTx",
		"AcceptInvitation":            "orgFundPolicyTx",
		"DeclineInvitation":           "orgFundPolicyTx",
		"expireOrgInvite":             "orgFundPolicyTx",
		// S2 成员自退：动 org_members + 审计行 ⇒ 成员族形态（organizations 锚先行）。
		"LeaveMyOrganization": "orgFundPolicyTx",
		// P3 既有入口（回归护栏：表重写时不得丢）
		"CreditOrgWallet":      "orgWalletWrite",
		"UpdateOrgMemberFunds": "orgFundPolicyTx",
		"ResetOrgMemberBudget": "orgFundPolicyTx",
	} {
		require.Equal(t, want, orgWriteEntryForms[entry], "写入口 %s 的事务形态必须登记为 %s", entry, want)
	}
}
