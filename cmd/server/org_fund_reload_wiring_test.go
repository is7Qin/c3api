// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

// org_fund_reload_wiring_test.go AX5 接线门：`RequestOrgFundReload` 曾经是零调用者
// 的死 API；本轮把它接到「管理面钱包写成功后 kick 一次资金域重载」（缩短充值后
// ≤10s 仍 402 的窗口）。这条链路有三段，缺一段就是死 API 复现：
//
//	service.orgWalletWrite → Service.orgFundReload.RequestOrgFundReload()
//	                       → billing.Balances.RequestOrgFundReload()（单槽非阻塞）
//	                       → OrgFundLoader loop 的 <-fundKick 分支（真装载）
//
// 后两段由 billing 的 TestRequestOrgFundReloadKicksLoaderReload 行为钉住；第一段由
// service 的 TestOrgWalletWriteKicksFundReload 钉住。本门钉**中间那段接线**：
// service.Deps 字面量必须注入 OrgFundReload，且实参经 orgFundReloader 转换
// （typed-nil 防线：billing 关闭时传 nil *Balances 装箱会让 nil 守卫失效）。

import (
	"go/ast"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOrgFundReloadWiring(t *testing.T) {
	_, pkg := parsePkgSrc(t)

	var (
		depsField   bool
		helperCalls int
		helpers     int
	)
	ast.Inspect(pkg, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncDecl:
			if x.Recv == nil && x.Name.Name == "orgFundReloader" {
				helpers++
			}
		case *ast.KeyValueExpr:
			id, ok := x.Key.(*ast.Ident)
			if !ok || id.Name != "OrgFundReload" {
				return true
			}
			depsField = true
			ce, ok := x.Value.(*ast.CallExpr)
			if !ok {
				return true
			}
			if fn, ok := ce.Fun.(*ast.Ident); ok && fn.Name == "orgFundReloader" {
				helperCalls++
			}
		}
		return true
	})

	require.True(t, depsField,
		"service.Deps 必须注入 OrgFundReload：否则管理面钱包写成功后不会 kick，RequestOrgFundReload 退回死 API")
	require.Equal(t, 1, helperCalls,
		"Deps.OrgFundReload 必须经 orgFundReloader 转换注入（nil *billing.Balances 装箱会绕过 Service 的 nil 守卫）")
	require.Equal(t, 1, helpers, "orgFundReloader 转换函数必须恰有一处实现")
}
