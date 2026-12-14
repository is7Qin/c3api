// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

// org_policy_failfast_wiring_test.go AX4 启动门：政策域首载失败必须 fail-fast。
//
// 判据分两层：
//  1. 行为：initOrgPolicy 在政策域装载失败时返回 error（装配层据此 fatalf 拒绝
//     启动）——修前这里只 WARN，空政策视图会让 ResolvePayer 判「无组织 ⇒ 个人」，
//     组织成员被静默按个人扣费（S-N2）；
//  2. 接线：Deps 装配阶段必须调 initOrgPolicy（AST 唯一性钉），且 initOrgPolicy
//     内部必须走 ReloadMultipliersStrict（运行期版本 ReloadMultipliers 在首载
//     失败时返回 nil，接线成它等于 fail-fast 失效）。

import (
	"context"
	"errors"
	"go/ast"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// failingPolicyLoader 只让政策域装载失败（其余倍率/余额路径成功）。
type failingPolicyLoader struct{}

func (failingPolicyLoader) LoadWallets(context.Context) (map[int64]billing.Wallet, error) {
	return map[int64]billing.Wallet{}, nil
}
func (failingPolicyLoader) LoadGroupMultipliers(context.Context) (map[int64]int, error) {
	return map[int64]int{}, nil
}
func (failingPolicyLoader) LoadAssignmentMultipliers(context.Context) (map[billing.AssignmentKey]int, error) {
	return map[billing.AssignmentKey]int{}, nil
}
func (failingPolicyLoader) LoadOrgPolicy(context.Context) (map[int64][]domain.OrgMembership, error) {
	return nil, errors.New("org policy load failed")
}
func (failingPolicyLoader) LoadOrgGroupMultipliers(context.Context) ([]domain.OrgGroupGrant, error) {
	return nil, nil
}
func (failingPolicyLoader) LoadOrgFunds(context.Context) ([]domain.OrgFundMember, error) {
	return nil, nil
}
func (failingPolicyLoader) LoadOrgWallets(context.Context) (map[int64]int64, error) {
	return map[int64]int64{}, nil
}

// TestInitOrgPolicyFailsOnPolicyLoad 政策域首载失败 ⇒ 返回 error（启动 fail-fast）。
func TestInitOrgPolicyFailsOnPolicyLoad(t *testing.T) {
	bal := billing.NewBalances(failingPolicyLoader{}, nil)
	err := initOrgPolicy(context.Background(), bal)
	require.Error(t, err, "政策域首载失败必须返回 error（空政策视图会静默按个人扣费）")
	require.Contains(t, err.Error(), "org policy initial load")
	require.False(t, bal.OrgFundViewLoaded(), "前置无资金域装载：本用例只验证政策域返回 error")
}

// TestOrgPolicyStartupLoadIsStrict 装配接线唯一性：启动期必须调 initOrgPolicy，
// 且 strict 版本恰好出现在该函数体内（运行期 ReloadMultipliers 不得用于首载）。
func TestOrgPolicyStartupLoadIsStrict(t *testing.T) {
	fset, pkg := parsePkgSrc(t)

	calls := map[string]int{}
	initPolicy := 0
	strict := 0
	ast.Inspect(pkg, func(n ast.Node) bool {
		ce, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fn := ce.Fun.(type) {
		case *ast.Ident:
			if fn.Name == "initOrgPolicy" {
				initPolicy++
			}
		case *ast.SelectorExpr:
			if fn.Sel.Name == "ReloadMultipliersStrict" {
				strict++
				pos := fset.Position(fn.Pos())
				t.Logf("ReloadMultipliersStrict @ %s", pos)
			}
			calls[fn.Sel.Name]++
		}
		return true
	})
	require.Equal(t, 1, initPolicy,
		"启动装配必须恰调用一次 initOrgPolicy（政策域首载 fail-fast 的唯一入口）")
	require.Equal(t, 1, strict,
		"initOrgPolicy 必须走 ReloadMultipliersStrict（运行期版本首载失败返回 nil ⇒ fail-fast 失效）")
	_ = calls
}
