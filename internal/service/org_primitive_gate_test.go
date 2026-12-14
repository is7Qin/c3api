// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 「裸原语调用点门」（P4 硬约束；spec K7′ / brief §5.0；F11 硬化版）。
//
// # 背景（P3/P4 真库裁决）
//
// 只用 `TxStore` 裸原语、绕过事务封装自拼锁序的路径，P3 实测 **132/500 事务 40P01
// 死锁**；P4 锁序裁决又给出负对照：把转账变异成 organizations-first 后
// `transfer-in × credit` 自然并发 **246/500** 40P01、确定性交错 ×settle/×credit
// 必现死锁（K7′ 钱包先行恢复后 0/500）。锁序正确性来自「事务形态 + 首语句锚」这对
// 结构事实，散落在调用点必然漂移；Go 类型层无法表达「必须先锁 X」。
//
// # 判据（F11：从「函数内出现过封装」收紧为「调用点位于封装闭包内」）
//
// 每个组织写原语调用点必须**词法位于**下列两个 FuncLit 之一内部：
//
//  1. 作为事务封装实参传入的闭包：
//     `s.orgFundWalletTx(…)` / `s.orgFundPolicyTx(…)` / `s.orgFundTransferTx(…)`
//     （含分派器 `s.orgWalletWrite`：它把闭包交给 orgFundWalletTx 执行）；
//  2. 三个封装**实现函数体内**传给 `s.store.WithTx` 的闭包（封装内部才是唯一
//     合法自拼锁序的地方——首语句锚就在那里）。
//
// 收紧前的两个 false negative（P4 锁序裁决 §3.2，均已复现）：
//   - **同函数混用**：函数里既有合法封装调用、又用 `store.WithTx` 自拼裸原语时，
//     旧判据只看「函数内出现过封装」⇒ 误判 PASS。现在按**调用点的父链闭包**判定。
//   - **接收者只匹配 `tx.`**：`store`/`Orgs` 面的同名方法（Repository 门面 → 自动提交
//     的池连接）不被扫描——那不是死锁而是**原子性破坏**（钱包已提交、流水失败 ⇒
//     半记账）。现在按接收者链**fail-closed** 归因：
//     `...store...` / `...Orgs...` 一律红；不可归因的非 service 门面接收者同样红。
//
// 合法例外（不是原语调用）：`h.svc.<同名方法>` 是 **service 方法**（内部必然走封装），
// 名字与 TxStore 原语重合但接收者是 service 门面 ⇒ 不归本门管。
//
// # 判据二：primitive ↔ wrapper **配对**（P4 设计评审 D1 的机器版）
//
// 「在任一封装闭包内」还不够：两个封装形态的首锁资源不同（policy = organizations、
// transfer/wallet = org_wallets），把原语塞进**语义不对**的闭包，编译/语义都正常，
// 只有并发下的 ABBA 会罚（P4 真库负对照：转账变异成 organizations-first ⇒
// transfer-in × credit 246/500 40P01；成员写进钱包/转账闭包 ⇒ org_members →
// organizations 下行序，与 P1 替换写反向）。因此每个原语只允许出现在
// orgWrapperAllowedPrimitives 登记的那个封闭包内（实现体闭包另表：只允许首锁锚）。
// 映射表是**故意 friction**：新增原语/封装/写入口必须同时登记，否则真实树门红。
//
// 原语实现方（internal/repository）与生成代码不在扫描范围；测试文件不扫。
// 新增原语必须登记进 orgRawPrimitiveNames。

import (
	"fmt"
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
	"LeaveOrgMember":            true,
	"InsertOrgAudit":            true,
	"PatchOrganizationAudited":  true,
	"CreateOrgInvite":           true,
	"ResendOrgInvite":           true,
	"RevokeOrgInvite":           true,
	"LockOrgInviteByToken":      true,
	"MarkOrgInviteStatus":       true,
	"AcceptOrgInviteMembership": true,
}

// orgTxWrapperNames 事务封装（见 org_funds.go 的成对封装注释）：
//   - orgFundWalletTx / orgFundPolicyTx / orgFundTransferTx 是**封装实现本身**
//     （函数体内是首语句锚 + 原语）；
//   - orgWalletWrite 是钱包类写面的**分派器**（把调用方闭包交给 orgFundWalletTx
//     执行）——它的闭包实参同样以 tx 面运行，故同列允许集合。
var orgTxWrapperNames = map[string]bool{
	"orgFundWalletTx":   true,
	"orgFundPolicyTx":   true,
	"orgFundTransferTx": true,
	"orgWalletWrite":    true,
}

// orgTxWrapperImplNames 三个**封装实现**函数名：只有它们函数体内允许 `store.WithTx`
// 的闭包直接点原语（首语句锚的落点）。分派器 orgWalletWrite 不在其中（它自己调封装）。
var orgTxWrapperImplNames = map[string]bool{
	"orgFundWalletTx":   true,
	"orgFundPolicyTx":   true,
	"orgFundTransferTx": true,
}

// orgPrimitiveCallSite 一处组织写原语调用点的归因。
type orgPrimitiveCallSite struct {
	File     string
	Line     int
	Func     string
	Prim     string
	Receiver string // 扁平化后的接收者链（"tx" / "s.store" / "h.svc" …）
	// Wrapper 该调用点所在事务闭包的归属封装名（orgTxWrapperNames 词表；
	// 空 = 不在任何事务闭包内——含 service 门面同名方法这一合法例外）。
	Wrapper string
	// InWrapperImpl true = 所在闭包是封装**实现体**内 store.WithTx 的闭包
	// （首锁锚的唯一落点：允许集合与入口闭包不同）。
	InWrapperImpl bool
	Legal         bool // 调用点位于允许的事务闭包内（或合法的 service 门面同名方法）
	// Reason 非法原因（Legal=false 时非空）。
	Reason string
}

// orgTxClosure 一个允许的事务闭包及其归属。
type orgTxClosure struct {
	wrapper string // orgTxWrapperNames 之一，或封装实现函数名（impl=true 时）
	impl    bool   // 封装实现体内 store.WithTx 的闭包（首语句锚落点）
}

// orgWrapperAllowedPrimitives **入口闭包**（写入口传给封装的那个 func）里允许出现的
// 原语：primitive ↔ wrapper 的语义对应关系（反向校验的唯一事实源）。
//
// 错配的实测后果（P4 锁序裁决）：
//   - TransferOrgFunds 进 policy 闭包 ⇒ 事务首锁 organizations（O→W），与结算/credit 的
//     W→O 反向 = 246/500 40P01（真库负对照）；
//   - 成员/邀请/审计原语进 transfer 闭包 ⇒ org_members → organizations 下行序，与 P1
//     替换写（organizations → org_members）成确定性 ABBA（50/500 量级）。
//
// 判据是「允许集合」而非「必现集合」：必现由 orgWrapperRequiredPrimitives 单独钉
// （扫描器坏掉时不能两边同时静默）。
var orgWrapperAllowedPrimitives = map[string]map[string]bool{
	// 成员/审计/邀请族：首锁 organizations（organizations 锚先行）。
	"orgFundPolicyTx": {
		"LockOrgOwner":              true,
		"LockOrgMember":             true,
		"RemoveOrgMember":           true,
		"LeaveOrgMember":            true, // S2 成员自退（成员族：organizations 锚先行）
		"InsertOrgAudit":            true,
		"PatchOrganizationAudited":  true,
		"UpdateOrgMemberFunds":      true,
		"ResetOrgMemberBudget":      true,
		"CreateOrgInvite":           true,
		"ResendOrgInvite":           true,
		"RevokeOrgInvite":           true,
		"LockOrgInviteByToken":      true,
		"MarkOrgInviteStatus":       true,
		"AcceptOrgInviteMembership": true,
	},
	// 转账：唯一原语 TransferOrgFunds（钱包先行由 repository 语句序落地）。
	"orgFundTransferTx": {"TransferOrgFunds": true},
	// 钱包族：credit/debit/write_off（首锁 org_wallets 由 repository 原语内部落地）。
	"orgFundWalletTx": {
		"CreditOrgWallet":   true,
		"DebitOrgWallet":    true,
		"WriteOffOrgWallet": true,
	},
	// 钱包分派器：把入口闭包交给 orgFundWalletTx 执行，闭包内容同钱包族。
	"orgWalletWrite": {
		"CreditOrgWallet":   true,
		"DebitOrgWallet":    true,
		"WriteOffOrgWallet": true,
	},
}

// orgWrapperImplAllowedPrimitives **封装实现体** WithTx 闭包里允许出现的原语：
// policy 只允许首语句锚 LockOrganization（resources 锚），wallet/transfer 闭合里
// 零原语——真正的锁序由 repository 原语内部落（service 层不在这里自拼）。
var orgWrapperImplAllowedPrimitives = map[string]map[string]bool{
	"orgFundPolicyTx":   {"LockOrganization": true},
	"orgFundWalletTx":   {},
	"orgFundTransferTx": {},
}

// orgWrapperRequiredPrimitives 每个封装的**入口闭包**里必须真实见到的签名原语
// （覆盖证据：没有它，允许集合写错/扫描器空转时本门是空话）。
var orgWrapperRequiredPrimitives = map[string][]string{
	"orgFundPolicyTx": {
		"LockOrgOwner", "RemoveOrgMember", "InsertOrgAudit",
		"CreateOrgInvite", "MarkOrgInviteStatus", "AcceptOrgInviteMembership",
	},
	"orgFundTransferTx": {"TransferOrgFunds"},
	"orgWalletWrite":    {"CreditOrgWallet", "DebitOrgWallet", "WriteOffOrgWallet"},
}

// orgCloneExpr 把接收者表达式扁平化成点链（调用表达式以 () 结尾，便于 fail-closed
// 归因未知形态）。
func orgCloneExpr(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return orgCloneExpr(x.X) + "." + x.Sel.Name
	case *ast.CallExpr:
		return orgCloneExpr(x.Fun) + "()"
	case *ast.ParenExpr:
		return orgCloneExpr(x.X)
	case *ast.StarExpr:
		return "*" + orgCloneExpr(x.X)
	default:
		return "?"
	}
}

// orgIsTxStoreType 判断 FuncLit 里 tx 形参的类型（生产 `repository.TxStore`；
// 自测用短名 `TX`/`TxStore` 即可——类型名不是判据，绑定关系才是）。
func orgIsTxStoreType(e ast.Expr) bool {
	if sel, ok := e.(*ast.SelectorExpr); ok {
		return sel.Sel.Name == "TxStore"
	}
	if id, ok := e.(*ast.Ident); ok {
		return id.Name == "TxStore" || id.Name == "TX"
	}
	return false
}

// orgLitTxParams 该 FuncLit 声明的 TxStore 形参名集合。
func orgLitTxParams(lit *ast.FuncLit) map[string]bool {
	out := map[string]bool{}
	if lit == nil || lit.Type == nil || lit.Type.Params == nil {
		return out
	}
	for _, field := range lit.Type.Params.List {
		if !orgIsTxStoreType(field.Type) {
			continue
		}
		for _, name := range field.Names {
			out[name.Name] = true
		}
	}
	return out
}

// orgSanctionedLits 计算文件内**允许的事务闭包**集合及其归属（封装名 + 是否实现体）：
//  1. 作为 orgTxWrapperNames 之一调用实参的 FuncLit（写入口闭包 / 分派器闭包）；
//  2. 位于三个封装实现函数体内、作为 `store.WithTx` 实参的 FuncLit（首语句锚落点）。
func orgSanctionedLits(f *ast.File) map[*ast.FuncLit]orgTxClosure {
	out := map[*ast.FuncLit]orgTxClosure{}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		implWrapper := orgTxWrapperImplNames[fn.Name.Name]
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			closure := orgTxClosure{}
			switch {
			case implWrapper && sel.Sel.Name == "WithTx":
				closure = orgTxClosure{wrapper: fn.Name.Name, impl: true}
			case orgTxWrapperNames[sel.Sel.Name]:
				closure = orgTxClosure{wrapper: sel.Sel.Name}
			default:
				return true
			}
			for _, arg := range call.Args {
				if lit, ok := arg.(*ast.FuncLit); ok {
					out[lit] = closure
				}
			}
			return true
		})
	}
	return out
}

// orgWrapperPrimitiveMismatches primitive ↔ wrapper **配对**反向校验：每个原语只许
// 出现在语义对应封装的闭包里（入口闭包看 orgWrapperAllowedPrimitives，实现体闭包看
// orgWrapperImplAllowedPrimitives）。返回人类可读的违规清单（门自测可喂合成站点）。
func orgWrapperPrimitiveMismatches(sites []orgPrimitiveCallSite) []string {
	var out []string
	for _, s := range sites {
		if s.Wrapper == "" {
			continue // 不在事务闭包内：合法性由调用点门判，配对不是它的事
		}
		if s.InWrapperImpl {
			allowed, ok := orgWrapperImplAllowedPrimitives[s.Wrapper]
			if !ok {
				out = append(out, fmt.Sprintf("%s:%d %s：未登记封装实现体 %s 的允许原语表（新增封装必须登记）",
					s.File, s.Line, s.Func, s.Wrapper))
				continue
			}
			if !allowed[s.Prim] {
				out = append(out, fmt.Sprintf("%s:%d %s：原语 %s 不得出现在 %s 实现体的 WithTx 闭包里（实现体只允许首锁锚；钱包/转账的锁序在 repository 原语内部）",
					s.File, s.Line, s.Func, s.Prim, s.Wrapper))
			}
			continue
		}
		allowed, ok := orgWrapperAllowedPrimitives[s.Wrapper]
		if !ok {
			out = append(out, fmt.Sprintf("%s:%d %s：未登记入口封装 %s 的允许原语表（新增封装必须登记）",
				s.File, s.Line, s.Func, s.Wrapper))
			continue
		}
		if !allowed[s.Prim] {
			out = append(out, fmt.Sprintf("%s:%d %s：原语 %s 与封装 %s 语义错配（该原语只许出现在语义对应形态的闭包里）",
				s.File, s.Line, s.Func, s.Prim, s.Wrapper))
		}
	}
	return out
}

// orgWrapperCoverageGaps 覆盖证据：每个封装的入口闭包里必须真实出现签名原语。
func orgWrapperCoverageGaps(sites []orgPrimitiveCallSite) []string {
	seen := map[string]map[string]bool{}
	for _, s := range sites {
		if s.Wrapper == "" || s.InWrapperImpl {
			continue
		}
		if seen[s.Wrapper] == nil {
			seen[s.Wrapper] = map[string]bool{}
		}
		seen[s.Wrapper][s.Prim] = true
	}
	var out []string
	for wrapper, prims := range orgWrapperRequiredPrimitives {
		for _, prim := range prims {
			if !seen[wrapper][prim] {
				out = append(out, fmt.Sprintf("封装 %s 的入口闭包里没见到签名原语 %s（扫描器/映射表漂移？）", wrapper, prim))
			}
		}
	}
	return out
}

// orgLegalServiceFacade 该接收者链是不是 service 门面（`h.svc.X` / `svc.X` / `s.X`）：
// 这些是与 TxStore 原语**同名**的 service 方法，方法体内必然走事务封装，不归本门管。
// 注意顺序：store/Orgs 面先判（见 collect 里的 switch）——“s.store” 含 store 段 ⇒ 红。
func orgLegalServiceFacade(recv string) bool {
	segs := strings.Split(recv, ".")
	if segs[0] == "s" || segs[0] == "svc" {
		return true
	}
	for _, seg := range segs {
		if seg == "svc" {
			return true
		}
	}
	return false
}

// orgForbiddenReceiver 接收者链是否指向 **store/Orgs 面**（自动提交的池连接 /
// Repository 门面）：这类调用不是锁序问题而是原子性破坏，一律红。
func orgForbiddenReceiver(recv string) bool {
	for _, seg := range strings.Split(recv, ".") {
		switch seg {
		case "store", "Store", "Orgs", "orgs":
			return true
		}
	}
	return false
}

// orgCollectCallsIn 深度优先遍历 node：遇到嵌套 FuncLit 时以「闭包栈」递归（闭包体内的
// 调用点因此知道自己所在的闭包链），其余节点交给 ast.Inspect；非 FuncLit 的调用点回调。
// 不能用裸 ast.Inspect + nil 回调维护栈——ast.Inspect 对**每个**节点结束都回调 nil，
// 无法区分「哪个节点结束」（F11 硬化时踩过：栈被提前弹空 ⇒ 合法闭包误判自拼锁序）。
func orgCollectCallsIn(node ast.Node, stack []*ast.FuncLit, onCall func(*ast.CallExpr, []*ast.FuncLit)) {
	if node == nil {
		return
	}
	ast.Inspect(node, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			orgCollectCallsIn(x.Body, append(stack, x), onCall)
			return false
		case *ast.CallExpr:
			onCall(x, stack)
		}
		return true
	})
}

// collectOrgPrimitiveCallSites 扫描给定源码集合，返回全部组织写原语调用点（含归因）。
// 纯函数（文件集合由调用方给）⇒ 门禁自测可以喂合成源码证明它真能抓到各类反例。
func collectOrgPrimitiveCallSites(fset *token.FileSet, files map[string]*ast.File) []orgPrimitiveCallSite {
	var out []orgPrimitiveCallSite
	for name, f := range files {
		sanctioned := orgSanctionedLits(f)
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			orgCollectCallsIn(fn.Body, nil, func(x *ast.CallExpr, stack []*ast.FuncLit) {
				sel, ok := x.Fun.(*ast.SelectorExpr)
				if !ok || !orgRawPrimitiveNames[sel.Sel.Name] {
					return
				}
				recv := orgCloneExpr(sel.X)
				site := orgPrimitiveCallSite{
					File: name, Line: fset.Position(x.Pos()).Line,
					Func: fn.Name.Name, Prim: sel.Sel.Name, Receiver: recv,
				}
				switch {
				case orgForbiddenReceiver(recv):
					site.Reason = "store/Orgs 面调用（池连接自动提交：原子性破坏，且不经任何事务封装）"
				case recv == "tx" || strings.HasSuffix(recv, ".tx"):
					// 找到绑定这个 tx 的闭包（自内向外第一个声明同名 TxStore 形参的 FuncLit）。
					var binding *ast.FuncLit
					for i := len(stack) - 1; i >= 0; i-- {
						if orgLitTxParams(stack[i])["tx"] {
							binding = stack[i]
							break
						}
					}
					closure, sanctioned := sanctioned[binding]
					switch {
					case binding == nil:
						site.Reason = "tx 原语调用点不在任何事务闭包内（自拼锁序）"
					case !sanctioned:
						site.Reason = "tx 原语调用点所在闭包不是事务封装的实参（自拼 store.WithTx/裸连接）"
					default:
						site.Legal = true
						site.Wrapper = closure.wrapper
						site.InWrapperImpl = closure.impl
					}
				case orgLegalServiceFacade(recv):
					// service 方法同名转发（方法体内走封装），不是 TxStore 原语。
					site.Legal = true
				default:
					site.Reason = "无法归因的原语接收者（fail-closed：只认事务闭包内的 tx 面）"
				}
				out = append(out, site)
			})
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

// TestOrgRawPrimitiveCallSiteGate 真树扫描：每个组织写原语调用点必须词法落在允许的
// 事务闭包内（见文件头判据），否则该路径就是自拼锁序/破坏原子性。
func TestOrgRawPrimitiveCallSiteGate(t *testing.T) {
	root := orgGateRepoRoot(t)
	fset := token.NewFileSet()
	sites := collectOrgPrimitiveCallSites(fset, orgProductionASTs(t, root, fset))
	// 正向证据：门禁必须真的扫到调用点（一条都没扫到 = 扫描器坏了，静默放行一切）。
	require.NotEmpty(t, sites, "扫描器必须能看见组织写原语的调用点（否则本门是空话）")

	var violations []string
	seenPrims := map[string]bool{}
	for _, s := range sites {
		if s.Legal {
			seenPrims[s.Prim] = true
			continue
		}
		violations = append(violations, s.File+":"+itoa(s.Line)+" "+s.Func+" → "+s.Receiver+"."+s.Prim+"（"+s.Reason+"）")
	}
	require.Empty(t, violations,
		"组织写原语只能在事务封装闭包内调用：orgFundWalletTx/orgFundPolicyTx/orgFundTransferTx/orgWalletWrite 的实参闭包，或三个封装实现内 store.WithTx 的闭包（自拼锁序 = P3 实测 132/500 死锁；organizations-first 转账变异 = 246/500 40P01）：%v",
		violations)
	// 覆盖证据：P3/P4 的关键原语确实被封装内代码使用（否则上面那条只是「没扫到」）。
	for _, prim := range []string{"LockOrganization", "CreditOrgWallet", "ResetOrgMemberBudget", "TransferOrgFunds", "CreateOrgInvite", "LockOrgOwner"} {
		require.True(t, seenPrims[prim], "关键原语 %s 应被真实调用（扫描器/封装名写错？）", prim)
	}
	// 判据二：primitive ↔ wrapper **配对**（反向校验）。允许集合之外的配对 = 语义错配
	// 的锁序形态：转账原语进 policy 闭包 ⇒ organizations-first（246/500 40P01）；
	// 成员/邀请原语进 transfer 闭包 ⇒ org_members → organizations 下行序（与 P1 替换写
	// 反向的确定性 ABBA）。这两条真库负对照正是本门存在的理由。
	require.Empty(t, orgWrapperPrimitiveMismatches(sites),
		"原语只许出现在语义对应封装的事务闭包里（primitive↔wrapper 配对；错配 = 上面两种真库 ABBA 形态）")
	require.Empty(t, orgWrapperCoverageGaps(sites),
		"每个封装的入口闭包里必须见到签名原语（扫描器/映射表漂移会让配对判据变成空话）")
}

// orgGateMustCollect 自测夹具：解析合成源码并收集调用点。
func orgGateMustCollect(t *testing.T, fileName, src string) []orgPrimitiveCallSite {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, fileName, src, 0)
	require.NoError(t, err)
	return collectOrgPrimitiveCallSites(fset, map[string]*ast.File{fileName: f})
}

// TestOrgRawPrimitiveGateDetectsBypass 门禁自测（正反例都在 AST 上）：F11 的三类形态
// 必须被区分——合法封装放行、自拼 WithTx 红、同函数混用红、store/Orgs 面红。
func TestOrgRawPrimitiveGateDetectsBypass(t *testing.T) {
	t.Run("sanctioned wrapper closure", func(t *testing.T) {
		sites := orgGateMustCollect(t, "good.go", `package service

import "context"

func (s *Service) sanctionedTransfer(ctx context.Context) error {
	return s.orgFundTransferTx(ctx, func(tx TX) error {
		_, err := tx.TransferOrgFunds(ctx, nil)
		return err
	})
}
`)
		require.Len(t, sites, 1)
		require.True(t, sites[0].Legal, "封装实参闭包内调用必须合法（否则误杀）：%s", sites[0].Reason)
	})

	t.Run("dispatcher closure", func(t *testing.T) {
		// 钱包类写面：CreditOrgWallet 的闭包交给 orgWalletWrite 分派 → 同样合法。
		sites := orgGateMustCollect(t, "wallet.go", `package service

import "context"

func (s *Service) CreditOrgWallet(ctx context.Context, orgID int64) (*W, bool, error) {
	return s.orgWalletWrite(ctx, orgID,
		func(tx TX, kind string, key, note *string, actor *int64) (*W, bool, error) {
			return tx.CreditOrgWallet(ctx, orgID, 1, kind, key, actor, note)
		}, "admin_credit", "credited")
}
`)
		require.Len(t, sites, 1)
		require.True(t, sites[0].Legal, "分派器闭包内的 tx 调用必须合法：%s", sites[0].Reason)
	})

	t.Run("wrapper implementation body", func(t *testing.T) {
		// 封装实现自身：首语句锚就在 store.WithTx 的闭包里 ⇒ 合法。
		sites := orgGateMustCollect(t, "impl.go", `package service

import "context"

func (s *Service) orgFundPolicyTx(ctx context.Context, orgID int64, fn func(tx TX) error) error {
	return s.store.WithTx(ctx, func(tx TX) error {
		if err := tx.LockOrganization(ctx, orgID); err != nil {
			return err
		}
		return fn(tx)
	})
}
`)
		require.Len(t, sites, 1)
		require.True(t, sites[0].Legal, "封装实现内 store.WithTx 闭包必须合法：%s", sites[0].Reason)
	})

	t.Run("bypass via store.WithTx", func(t *testing.T) {
		sites := orgGateMustCollect(t, "bad.go", `package service

import "context"

func (s *Service) bypass(ctx context.Context) error {
	return s.store.WithTx(ctx, func(tx TX) error {
		_, _, err := tx.DebitOrgWallet(ctx, 1, 2, "k", nil, nil, nil)
		return err
	})
}
`)
		require.Len(t, sites, 1)
		require.False(t, sites[0].Legal, "允许集合外的 store.WithTx 自拼原语必须红")
		require.Contains(t, sites[0].Reason, "不是事务封装的实参")
		require.Equal(t, "bypass", sites[0].Func)
		require.Equal(t, "DebitOrgWallet", sites[0].Prim)
	})

	t.Run("mixed same function", func(t *testing.T) {
		// F11 gap #1：同函数既调合法封装、又自拼 WithTx ⇒ 旧门假绿，新门按调用点红。
		sites := orgGateMustCollect(t, "mixed.go", `package service

import "context"

func (s *Service) mixed(ctx context.Context) error {
	if err := s.orgFundPolicyTx(ctx, 1, func(tx TX) error {
		return tx.InsertOrgAudit(ctx, nil)
	}); err != nil {
		return err
	}
	return s.store.WithTx(ctx, func(tx TX) error {
		_, err := tx.RemoveOrgMember(ctx, 1, 2, 3)
		return err
	})
}
`)
		require.Len(t, sites, 2)
		require.True(t, sites[0].Legal, "封装闭包内调用合法")
		require.False(t, sites[1].Legal, "同函数混用：自拼 WithTx 的原语调用必须红")
		require.Equal(t, "RemoveOrgMember", sites[1].Prim)
	})

	t.Run("store and Orgs receivers", func(t *testing.T) {
		// F11 gap #2：接收者只匹配 tx 会漏掉 store/Orgs 面（自动提交 ⇒ 半记账）。
		sites := orgGateMustCollect(t, "storeface.go", `package service

import "context"

type holder struct {
	store rawFace
}

type rawFace interface {
	CreditOrgWallet(context.Context, int64, int64, string, *string, *int64, *string) (*W, bool, error)
}

func (h holder) storeFace(ctx context.Context) {
	_, _, _ = h.store.CreditOrgWallet(ctx, 1, 1, "admin_credit", nil, nil, nil)
}

func (h holder) orgsFace(ctx context.Context) {
	_, _ = h.store.Orgs.TransferOrgFunds(ctx, nil)
}
`)
		require.Len(t, sites, 2)
		for _, site := range sites {
			require.False(t, site.Legal, "store/Orgs 面调用必须红：%s", site.Receiver)
			require.Contains(t, site.Reason, "store/Orgs 面")
		}
	})

	t.Run("service facade same-name method", func(t *testing.T) {
		// handler 的 h.svc.CreditOrgWallet 是 service 方法（同名巧合），不归本门管。
		sites := orgGateMustCollect(t, "handler.go", `package handler

func (h *AdminAPI) credit(ctx context.Context, id int64) {
	_, _, _ = h.svc.CreditOrgWallet(ctx, id, 1, nil, nil, 0)
}
`)
		require.Len(t, sites, 1)
		require.True(t, sites[0].Legal, "service 门面同名方法不是 TxStore 原语：%s", sites[0].Reason)
	})

	t.Run("unknown receiver fail-closed", func(t *testing.T) {
		sites := orgGateMustCollect(t, "unknown.go", `package service

func (x *weird) go1(ctx context.Context) {
	_, _ = x.repo.Orgs2.TransferOrgFunds(ctx, nil)
}
`)
		// Orgs2 不是 Orgs 面、也不是 service 门面 ⇒ fail-closed 红。
		require.Len(t, sites, 1)
		require.False(t, sites[0].Legal)
	})
}

// orgGateRepoRoot 定位仓库根（本文件在 internal/service 下）。
func orgGateRepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}

// TestOrgRawPrimitiveGateWrapperPairing 配对判据的自测（正反例都是 AST）：允许集合
// 之外的封装 × 原语组合必须被点名，语义对应的组合必须放行；实现体闭包另有一套允许
// 集合（只许首锁锚）。这是 D1「primitive↔wrapper 反例检测」的机器版。
func TestOrgRawPrimitiveGateWrapperPairing(t *testing.T) {
	t.Run("transfer inside policy closure is rejected", func(t *testing.T) {
		// 变异①的形态：转账复用 policy 形态（organizations-first）。
		sites := orgGateMustCollect(t, "evil.go", `package service

import "context"

func (s *Service) TransferOrgFunds(ctx context.Context, orgID int64) error {
	return s.orgFundPolicyTx(ctx, orgID, func(tx TX) error {
		_, err := tx.TransferOrgFunds(ctx, nil)
		return err
	})
}
`)
		require.Len(t, sites, 1)
		require.True(t, sites[0].Legal, "调用点本身在封装闭包内（配对判据独立成一层）")
		require.Equal(t, "orgFundPolicyTx", sites[0].Wrapper)
		mismatches := orgWrapperPrimitiveMismatches(sites)
		require.Len(t, mismatches, 1, "TransferOrgFunds 出现在 policy 闭包必须被点名：%v", mismatches)
		require.Contains(t, mismatches[0], "TransferOrgFunds")
		require.Contains(t, mismatches[0], "orgFundPolicyTx")
	})

	t.Run("member write inside transfer closure is rejected", func(t *testing.T) {
		// 变异②的形态：成员软删改走 transfer 形态（org_members → organizations 下行序）。
		sites := orgGateMustCollect(t, "evil.go", `package service

import "context"

func (s *Service) RemoveOrgMemberByOwner(ctx context.Context, orgID int64) error {
	return s.orgFundTransferTx(ctx, func(tx TX) error {
		_, err := tx.RemoveOrgMember(ctx, orgID, 1, 2)
		return err
	})
}
`)
		require.Len(t, sites, 1)
		require.True(t, sites[0].Legal)
		require.Equal(t, "orgFundTransferTx", sites[0].Wrapper)
		mismatches := orgWrapperPrimitiveMismatches(sites)
		require.Len(t, mismatches, 1, "RemoveOrgMember 出现在 transfer 闭包必须被点名：%v", mismatches)
		require.Contains(t, mismatches[0], "RemoveOrgMember")
	})

	t.Run("semantic pairs pass", func(t *testing.T) {
		sites := orgGateMustCollect(t, "good.go", `package service

import "context"

func (s *Service) orgFundPolicyTx(ctx context.Context, orgID int64, fn func(tx TX) error) error {
	return s.store.WithTx(ctx, func(tx TX) error {
		if err := tx.LockOrganization(ctx, orgID); err != nil {
			return err
		}
		return fn(tx)
	})
}

func (s *Service) RemoveOrgMemberByOwner(ctx context.Context, orgID int64, fn func(tx TX) error) error {
	return s.orgFundPolicyTx(ctx, orgID, func(tx TX) error {
		if err := tx.LockOrgOwner(ctx, orgID, 1); err != nil {
			return err
		}
		_, err := tx.RemoveOrgMember(ctx, orgID, 2, 1)
		return err
	})
}

func (s *Service) TransferOrgFunds(ctx context.Context) error {
	return s.orgFundTransferTx(ctx, func(tx TX) error {
		_, err := tx.TransferOrgFunds(ctx, nil)
		return err
	})
}

func (s *Service) CreditOrgWallet(ctx context.Context, orgID int64) (*W, bool, error) {
	return s.orgWalletWrite(ctx, orgID, 1, nil, nil, 0,
		func(tx TX, kind string, key, note *string, actor *int64) (*W, bool, error) {
			return tx.CreditOrgWallet(ctx, orgID, 1, kind, key, actor, note)
		}, "admin_credit", "credited")
}
`)
		require.NotEmpty(t, sites)
		require.Empty(t, orgWrapperPrimitiveMismatches(sites), "语义对应的配对必须放行（否则门只会误杀）")
	})

	t.Run("wallet primitive inside policy closure is rejected", func(t *testing.T) {
		sites := orgGateMustCollect(t, "evil.go", `package service

import "context"

func (s *Service) ResetOrgMemberBudget(ctx context.Context, orgID int64) error {
	return s.orgFundPolicyTx(ctx, orgID, func(tx TX) error {
		_, err := tx.CreditOrgWallet(ctx, orgID, 1, "admin_credit", nil, nil, nil)
		return err
	})
}
`)
		mismatches := orgWrapperPrimitiveMismatches(sites)
		require.Len(t, mismatches, 1)
		require.Contains(t, mismatches[0], "CreditOrgWallet")
	})

	t.Run("impl body only allows first-lock anchor", func(t *testing.T) {
		// 实现体闭包不是入口闭包：钱包/转账实现体里出现任何原语都是自拼锁序的起点。
		sites := orgGateMustCollect(t, "evil.go", `package service

import "context"

func (s *Service) orgFundWalletTx(ctx context.Context, fn func(tx TX) error) error {
	return s.store.WithTx(ctx, func(tx TX) error {
		_, _, err := tx.CreditOrgWallet(ctx, 1, 1, "admin_credit", nil, nil, nil)
		return err
	})
}
`)
		require.Len(t, sites, 1)
		require.True(t, sites[0].InWrapperImpl, "store.WithTx 闭包必须被归因为实现体")
		mismatches := orgWrapperPrimitiveMismatches(sites)
		require.Len(t, mismatches, 1, "钱包实现体里直接点原语必须红：%v", mismatches)
		require.Contains(t, mismatches[0], "实现体")
	})
}
