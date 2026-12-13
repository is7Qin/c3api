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

// TestSIWCWiring 钉住 SIWC 登录在组合根的**唯一**装配点（spec §8 A19）：
//
//   - `sdkbridge.NewCodexSIWCLogin()` 恰构造一次——两个实例会让协议面出现两份
//     默认配置（今天无状态所以行为相同，但"同一协议面几个实例"这种问题不该靠运气）；
//   - `service.Deps` 字面量里 `SIWCLogin` 键恰一次，且值**就是**该构造函数调用
//     ——`SIWCLogin: nil` 与"键存在但接了别的东西"都必须红：前者在运行期表现为
//     `Features()` 少一行 + 两个端点永久 503，后者是接错了实现。
//
// 为什么是源码门禁而不是运行期断言：漏接没有编译错误，只会让"SIWC 登录一用就 503"
// 在部署后才被发现（`Deps.Validate()` 只拦 typed-nil，不拦缺装配）。
func TestSIWCWiring(t *testing.T) {
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	dir := filepath.Dir(self)

	ctorCalls := 0
	var depFile string
	var depValue ast.Expr
	for _, name := range pkgFileNames(t) {
		_, file := parseSrcFileIn(t, dir, name)
		ast.Inspect(file, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.CallExpr:
				if isPkgCall(v, "sdkbridge", "NewCodexSIWCLogin") {
					ctorCalls++
				}
			case *ast.KeyValueExpr:
				if key, isIdent := v.Key.(*ast.Ident); isIdent && key.Name == "SIWCLogin" {
					depFile, depValue = name, v.Value
				}
			}
			return true
		})
	}

	require.Equal(t, 1, ctorCalls, "SIWC 登录适配器只允许在组合根构造一次")
	require.NotNil(t, depValue, "service.Deps 必须装配 SIWCLogin（漏接 ⇒ 两个端点永久 503）")
	require.Equal(t, "wiring_billing.go", depFile, "Deps 字面量在 billing 装配阶段")
	call, isCall := depValue.(*ast.CallExpr)
	require.True(t, isCall, "Deps.SIWCLogin 必须直接接构造函数调用（不是变量/nil）")
	require.True(t, isPkgCall(call, "sdkbridge", "NewCodexSIWCLogin"),
		"Deps.SIWCLogin 必须接 sdkbridge.NewCodexSIWCLogin()（协议面只在 sdkbridge）")
}
