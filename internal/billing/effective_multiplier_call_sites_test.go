// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

// **A 层调用点门**（spec §11 / X6 / X18）：`EffectiveMultiplier` 的热调用点点集
// 必须冻结为 BASE 实测的两个（`internal/proxy/forward.go` 的计费盖章与
// `internal/proxy/pipeline.go` 的 402 预检）。判据是**文件 + 函数形状**，不是行号：
// 请求里这两处会移动（本次 X5 就只是改函数体），行号门会假红。
//
// 为什么必须门在这里：`EffectiveMultiplier` 是唯一「每请求都跑」的倍率入口，
// 多一个调用点 = 多一条热路径绕过快照/多一次 map 读；spec §11 把它列为 S0 档
// 确定性判据（与 AllocsPerRun 同层，绝对 ns 不在 A 层）。
//
// 判别口径：扫描 internal/cmd/pkg 的**非测试**源码，收集 `X.EffectiveMultiplier(...)`
// 的调用点；其中主语解析到 `internal/domain` 的（展示面纯函数、billing 内部委托）
// 不算热调用点——它们的调用点由展示面测试负责，不在本门范围。测试文件不扫描
// （基准/用例自有调用）。

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	callSiteBillingPath = "github.com/is7qin/c3api/internal/billing"
	callSiteDomainPath  = "github.com/is7qin/c3api/internal/domain"
)

// 热调用点冻结集：文件 → 调用次数。BASE ee7bf4ee 与 HEAD 实测都恰好是这两行。
var effectiveMultiplierHotCallSites = map[string]int{
	"internal/proxy/forward.go":  1,
	"internal/proxy/pipeline.go": 1,
}

func TestEffectiveMultiplierCallSitesFrozen(t *testing.T) {
	root := callSiteModuleRoot(t)
	got := map[string]int{}
	scanned := 0
	for _, dir := range []string{"internal", "cmd", "pkg"} {
		base := filepath.Join(root, dir)
		if _, err := os.Stat(base); err != nil {
			continue
		}
		err := filepath.Walk(base, func(path string, info os.FileInfo, werr error) error {
			if werr != nil || info.IsDir() || !strings.HasSuffix(path, ".go") ||
				strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil {
				return nil
			}
			rel = filepath.ToSlash(rel)
			fset := token.NewFileSet()
			f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if perr != nil {
				return nil
			}
			domainLocal := callSiteImportLocal(f, callSiteDomainPath)
			scanned++
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "EffectiveMultiplier" {
					return true
				}
				// 主语是 domain 包 ⇒ 纯函数调用（展示面/内部委托），不是
				// Balances 热方法调用点。
				if id, ok := sel.X.(*ast.Ident); ok && domainLocal != "" && id.Name == domainLocal {
					return true
				}
				got[rel]++
				return true
			})
			return nil
		})
		require.NoError(t, err, "扫描 %s 失败", dir)
	}
	require.NotEmpty(t, scanned, "扫描面不得为空（路径写错会让本门恒绿）")
	require.Equal(t, effectiveMultiplierHotCallSites, got,
		"EffectiveMultiplier 热调用点变了（按文件计）：billing 方法只许出现在两个代理热路径。\n"+
			"新增调用点 = 新热路径，必须先过 spec §11（K13）评审并有意改本表；\n"+
			"`domain.EffectiveMultiplier` 的展示面调用不计入本门。")

	// 两个文件必须真实存在于模块里（防止路径改名后断言在空集合上恒绿）。
	for rel := range effectiveMultiplierHotCallSites {
		_, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
		require.NoError(t, err, "冻结的热调用点文件必须存在：%s", rel)
	}
	// 两侧都不能是 billing 包自身：热调用点只允许在代理层（防止有人把
	// "调用点" 搬进 billing 里再声明「点集未变」）。
	_, billingItself := got["internal/billing/balances.go"]
	require.False(t, billingItself, "billing 内部只许调 domain.EffectiveMultiplier，不得有第二份热实现")
}

// callSiteImportLocal 返回 f 中绑定到 path 的本地包名；没有则 ""。
func callSiteImportLocal(f *ast.File, path string) string {
	want := path[strings.LastIndex(path, "/")+1:]
	for _, spec := range f.Imports {
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil || p != path {
			continue
		}
		if spec.Name != nil {
			return spec.Name.Name
		}
		return want
	}
	return ""
}

// callSiteModuleRoot 从本文件向上找 go.mod；找不到即 FailNow（定位失败时返回空
// 路径会让后续扫描变成「扫了个空目录却全绿」）。
func callSiteModuleRoot(t *testing.T) string {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller(0) 必须可用")
	dir := filepath.Dir(self)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, parent, dir, "向上未找到 go.mod：模块根定位失败")
		dir = parent
	}
}
