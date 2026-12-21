// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

import (
	"go/ast"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCodexFailureChainWiring 钉住失效链两个**可选当面**的生产装配（spec
// `upstream-error-attribution` §2 B4 / §9 V13）：
//
//   - `FailureDeps.Invalidator` 必须接调度器（`sched` 满足 `AccountInvalidator`）——
//     漏接时陈旧判决只是返回一个错误，调度快照停在旧视图，后续请求继续拿旧代际撞
//     同一个围栏（B1 的收敛动作消失，且**没有编译错误**）；
//   - 日志面限频门必须有**唯一一个实例**：`sdkbridge.NewWarnGate` 在组合根恰构造一次，
//     该变量同时注入 `FailureDeps.WarnGate` 与 `NewCodex(..., Options{WarnGate: …})`。
//     两处各建一个门也能编译，但那让"同账号同类事件 1/min"在失效链与适配层各算一次
//     ——判死观测与判决丢弃的限频口径当场分叉。
//   - 这两个新字段在 `FailureDeps` 字面量里的**位置**也是契约：必须排在 `Latch` 之前。
//     `internal/proxy` 的装配门按整包源码扫描钉住相邻子串
//     `, Latch: latchStore, Publisher: schedGroupPub{pub}, }`，而 `wiring_billing.go`
//     的 BPS handler 有同样形状的 `FailureDeps` 字面量（也命中同一子串）——字段一旦追加
//     到 `Publisher` 之后，codex 那一处不再匹配而子串仍被 BPS handler 匹配，装配门继续
//     绿、fence 覆盖点却静默漂到另一个消费者上。
//
// 为什么是源码门禁而不是运行期断言：组合根是 `package main`（测试里 import 不到），
// 漏接既没有编译错误也没有运行期症状，只会在"判决一直被丢弃/一直重复刷日志"这种
// 低频路径上表现。形态沿用既有 AST 先例（`siwc_login_wiring_test.go`）。
func TestCodexFailureChainWiring(t *testing.T) {
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	dir := filepath.Dir(self)

	var (
		gateCalls int
		gateName  string
		gateFile  string
		gateArgs  []ast.Expr

		depLit  *ast.CompositeLit
		depFile string

		codexCalls   int
		codexOptsLit *ast.CompositeLit
	)

	for _, name := range pkgFileNames(t) {
		_, file := parseSrcFileIn(t, dir, name)
		ast.Inspect(file, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.AssignStmt:
				// warnGate := sdkbridge.NewWarnGate(interval, now)
				if len(v.Lhs) != 1 || len(v.Rhs) != 1 {
					return true
				}
				call, isCall := v.Rhs[0].(*ast.CallExpr)
				if !isCall || !isPkgCall(call, "sdkbridge", "NewWarnGate") {
					return true
				}
				id, isIdent := v.Lhs[0].(*ast.Ident)
				require.True(t, isIdent,
					"NewWarnGate 的结果必须绑定到一个变量（%s）：否则无法证明两处注入的是同一实例", name)
				gateCalls++
				gateName, gateFile, gateArgs = id.Name, name, call.Args
			case *ast.CompositeLit:
				// sdkbridge.FailureDeps{… WarnGate: warnGate …}
				if !isPkgTypeLit(v, "sdkbridge", "FailureDeps") || litValue(v, "WarnGate") == nil {
					return true
				}
				require.Nil(t, depLit,
					"`FailureDeps.WarnGate` 只允许装配一次（第二个门 = 两套限频口径）")
				depLit, depFile = v, name
			case *ast.CallExpr:
				if !isPkgCall(v, "sdkbridge", "NewCodex") {
					return true
				}
				codexCalls++
				for _, arg := range v.Args {
					lit, isLit := arg.(*ast.CompositeLit)
					if isLit && isPkgTypeLit(lit, "sdkbridge", "Options") {
						codexOptsLit = lit
					}
				}
			}
			return true
		})
	}

	// ① 门实例恰构造一次，参数是 (time.Minute, nil)。
	require.Equal(t, 1, gateCalls, "sdkbridge.NewWarnGate 只允许在组合根构造一次")
	require.Equal(t, "wiring_codex.go", gateFile, "限频门在 codex 装配阶段构造")
	require.NotEmpty(t, gateName)
	require.Len(t, gateArgs, 2, "NewWarnGate(interval, now)")
	require.True(t, isPkgSelector(gateArgs[0], "time", "Minute"), "限频窗口是 1 分钟（与判死 WARN 的既有口径一致）")
	nowIdent, isIdent := gateArgs[1].(*ast.Ident)
	require.True(t, isIdent, "时间源显式传 nil（= time.Now，测试按实例替换时钟）")
	require.Equal(t, "nil", nowIdent.Name)

	// ② 失效链：Invalidator 接调度器，WarnGate 接同一个门变量。
	require.NotNil(t, depLit, "生产必须把 WarnGate 装配进 sdkbridge.FailureDeps")
	require.Equal(t, "wiring_codex.go", depFile, "失效链在 codex 装配阶段接线")
	invIdent, isIdent := litValue(depLit, "Invalidator").(*ast.Ident)
	require.True(t, isIdent,
		"FailureDeps.Invalidator 必须直接接调度器值（接口由 *scheduler.Scheduler 满足）")
	require.Equal(t, "sched", invIdent.Name,
		"Invalidator 必须接调度器 —— 陈旧判决要靠它失效调度快照（B1）")
	depGateIdent, isIdent := litValue(depLit, "WarnGate").(*ast.Ident)
	require.True(t, isIdent, "FailureDeps.WarnGate 必须接门实例（不是 nil / 字面量）")
	require.Equal(t, gateName, depGateIdent.Name,
		"失效链必须与适配层共享**同一个** WarnGate 实例（限频口径唯一）")

	// ③ 适配层：NewCodex 的 Options 接同一个门变量。
	require.Equal(t, 1, codexCalls, "sdkbridge.NewCodex 只允许在组合根构造一次")
	require.NotNil(t, codexOptsLit, "NewCodex 必须收到 sdkbridge.Options（否则自建第二个门）")
	codexGateIdent, isIdent := litValue(codexOptsLit, "WarnGate").(*ast.Ident)
	require.True(t, isIdent, "Options.WarnGate 必须接门实例（不是 nil / 字面量）")
	require.Equal(t, gateName, codexGateIdent.Name,
		"适配层必须与失效链共享**同一个** WarnGate 实例（判死观测与丢弃留痕同一口径）")

	src, isIdent := litValue(codexOptsLit, "InstanceSrc").(*ast.Ident)
	require.True(t, isIdent, "403 观测必须使用已有的实例来源")
	require.Equal(t, "src", src.Name)

	// ④ 字段顺序也是契约：新增的 `Invalidator`/`WarnGate` 必须落在 `Latch` **之前**，
	// 且 `Latch` 与 `Publisher` 必须**相邻**（Latch 在前）。
	//
	// 为什么连顺序都要钉：`internal/proxy` 的装配门（`TestProductionWiresFailureFenceDeps`）
	// 按**整包**源码扫描，钉的是相邻子串 `, Latch: latchStore, Publisher: schedGroupPub{pub}, }`
	// ——它要证明的是「fence 覆盖点（Latch + Publisher）落在 codex 装配这一处」。
	// 而 `wiring_billing.go` 的 BPS handler 有同样形状的 `FailureDeps` 字面量，也命中
	// 同一段子串。于是把新字段追加到 `Publisher` **之后**会得到一个最难发现的状态：
	// codex 那一处已经不再匹配，但子串仍被 BPS handler 匹配到 ⇒ 装配门继续绿，覆盖点
	// 却已经静默漂到另一个消费者上（失效链的围栏装配失去机械保护，且没有任何运行期
	// 症状）。钉住相对 `Latch` 的字段序号就堵住这条漂移路径。
	//
	// **相邻性由本字面量序号断言负责**（`pubIdx == latchIdx+1`）；proxy 那条子串门只
	// 保证"生产某处存在这段序列"，**不能区分消费者**——它被 BPS handler 满足，缺
	// `Publisher` 或把两者拆散时都看不出来。变异自测：在 `wiring_codex.go` 里把
	// `Latch`/`Publisher` 对调 ⇒ 本断言红，而 proxy 子串门仍绿（正是它不能替代本门的
	// 证据）。
	latchIdx := litKeyIndex(depLit, "Latch")
	require.GreaterOrEqual(t, latchIdx, 0, "`FailureDeps` 必须仍装配 `Latch`（fence 覆盖点）")
	for _, field := range []string{"Invalidator", "WarnGate"} {
		idx := litKeyIndex(depLit, field)
		require.GreaterOrEqual(t, idx, 0, "`FailureDeps.%s` 必须仍在字面量里（②/③ 已断言取值）", field)
		require.Less(t, idx, latchIdx,
			"`FailureDeps.%s` 必须排在 `Latch` 之前 —— 否则 fence 装配门的整包扫描会漂到 BPS handler 上", field)
	}
	pubIdx := litKeyIndex(depLit, "Publisher")
	require.GreaterOrEqual(t, pubIdx, 0, "`FailureDeps` 必须仍装配 `Publisher`（fence 覆盖点的另一半）")
	require.Equal(t, latchIdx+1, pubIdx,
		"`Latch` 与 `Publisher` 必须在**同一次**装配里相邻（Latch 在前）：散开或换序后，"+
			"`internal/proxy` 的整包子串门会由 `wiring_billing.go` 的 BPS handler 继续满足，"+
			"codex 这一处静默失去 fence 装配")
}

// litKeyIndex 取复合字面量里某个 Ident 键的**字段序号**（键缺失 ⇒ -1）。与 litValue
// 分开是因为顺序断言只关心位置，不关心取值形态（`Latch: latchStore` 是 Ident、
// `Publisher: schedGroupPub{pub}` 不是，取值形态不该影响顺序判据）。
func litKeyIndex(lit *ast.CompositeLit, key string) int {
	if lit == nil {
		return -1
	}
	for i, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if id, ok := kv.Key.(*ast.Ident); ok && id.Name == key {
			return i
		}
	}
	return -1
}

// litValue 取复合字面量里某个 Ident 键的值表达式（键缺失 ⇒ nil）。
func litValue(lit *ast.CompositeLit, key string) ast.Expr {
	if lit == nil {
		return nil
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if id, ok := kv.Key.(*ast.Ident); ok && id.Name == key {
			return kv.Value
		}
	}
	return nil
}

// isPkgTypeLit 判定复合字面量的类型是否为 pkg.Name（`sdkbridge.FailureDeps{…}`）。
func isPkgTypeLit(lit *ast.CompositeLit, pkg, name string) bool {
	return isPkgSelector(lit.Type, pkg, name)
}

// isPkgSelector 判定表达式是否为 pkg.Name（标识符/选择器两种形态都覆盖）。
func isPkgSelector(e ast.Expr, pkg, name string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == pkg
}
