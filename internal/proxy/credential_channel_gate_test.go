// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 凭据分发单通道门禁：proxy 只许经 credential.ChannelOf 分流，不许按类型判定。
//
// 背景：这里原先有 14 处 `sel.CredentialType.IsX()` 手写分发（caller.go 的
// if / else-if / else 是代表）。类型谓词散落在调用点是「同一策略多处各写一遍」的
// 入口——加一个类型时每一处都要记得改，漏一处就静默走默认分支。现在「怎么分发」只有
// 一个答案（ChannelOf），本门禁把「再写回来」变成红。
//
// 判据必须落在 SelectorExpr 上而不是 CallExpr 上：方法值形式
// `f := sel.CredentialType.IsCodex`（不带括号）在 AST 里是 SelectorExpr，按调用判会漏。
//
// 已知残余（诚实标注，不假装堵死）：
//   - reflect.Value.MethodByName("IsCodex") 一类反射可以绕过本门；那属于故意作恶，
//     只能靠 review。
//   - 白名单窗口已删除（quality M-7）：spec 2026-11-29 hosted-tool-call-billing R5.1
//     删除 respImageDetectOn 内的凭据 switch 后，该窗口再无合法用途；保留它等于
//     「再写回去不红」，正是本门禁存在的理由。**此函数不再豁免**——凭据类型常量
//     出现在任何非测试源里都会红；capability 判定日后应并入 caps 表，而不是
//     重开窗口。
var credentialPredicateNames = map[string]bool{
	"IsCodex":             true,
	"IsBPS":               true,
	"IsResponsesProvider": true,
}

// credentialTypeLiterals 是凭据类型的线上字面量：写死字符串比较等于把类型分支搬回
// 调用点（今天 proxy 非测试代码里 0 处）。值集合与 internal/credential 常量值的
// 同源一致性由 TestCredentialTypeVocabularyMatchesGate 双向钉住（不手抄信用）。
var credentialTypeLiterals = map[string]bool{
	"api_key":           true,
	"responses-special": true,
	"codex-oauth":       true,
	"codex-pat":         true,
	"custom":            true,
	"bps":               true,
	"siwc":              true,
}

// credentialTypeConstNames 是凭据类型常量：**任何非测试源都不许引用**
// （quality M-7：原 respImageDetectOn 白名单窗口已删除）。
//
// 七个类型全部在列（含 TypeAPIKey/TypeCustom——quality Minor-1：缺这两个时把被删的
// 「api_key 不计」策略用 TypeAPIKey 写回，本门禁照旧绿）。名称集合与
// internal/credential 的同源一致性由 TestCredentialTypeVocabularyMatchesGate 双向钉住：
// 凭据包新增类型常量而此处漏登记 → 红（`siwc` 就是这样在 S2a 后首跑全量时被这条
// 门禁抓出来的——补登记是门禁的既定动作，不是放宽）。
var credentialTypeConstNames = map[string]bool{
	"TypeAPIKey":           true,
	"TypeCustom":           true,
	"TypeCodexOAuth":       true,
	"TypeCodexPAT":         true,
	"TypeBPS":              true,
	"TypeResponsesSpecial": true,
	"TypeSIWC":             true,
}

const credentialImportPath = "github.com/is7qin/c3api/internal/credential"

// TestProxyHasNoCredentialBranch 四条断言（全部扫非测试源，逐文件）：
//  1. 谓词选择器零命中（含方法值形式）；2. 凭据类型字面量零命中；
//  3. string(...) 转换零命中；4. 凭据类型常量零命中（无豁免窗口——写回
//     respImageDetectOn 会红）。
//
// 另加一条前置断言：禁止点导入 internal/credential——点导入会把 `credential.TypeBPS`
// 洗成裸 Ident，上面 1/4 两条按 SelectorExpr 的判据会失明（与 sdkbridge 边界门禁
// 同款理由）。
func TestProxyHasNoCredentialBranch(t *testing.T) {
	files := proxySourceFiles(t)
	require.Positive(t, len(files), "internal/proxy 非测试源文件为 0：门禁在空转")

	for _, path := range files {
		fset := token.NewFileSet()
		src, err := os.ReadFile(path)
		require.NoError(t, err)
		af, err := parser.ParseFile(fset, path, src, parser.ParseComments)
		require.NoError(t, err, "解析 %s", path)
		require.False(t, dotImportsCredential(af), "%s：点导入 internal/credential 会绕过本门禁（改用 credential.ChannelOf 限定名）", path)

		ast.Inspect(af, func(node ast.Node) bool {
			switch x := node.(type) {
			case *ast.SelectorExpr:
				require.False(t, credentialPredicateNames[x.Sel.Name],
					"%s：直接用了凭据类型的 %s——proxy 的分发只许经 credential.ChannelOf（方法值形式同样禁止）",
					fset.Position(x.Pos()), x.Sel.Name)
				require.False(t, credentialTypeConstNames[x.Sel.Name],
					"%s：引用了凭据类型常量 %s——非测试源不许按类型分支（分发走 ChannelOf；无豁免函数）",
					fset.Position(x.Pos()), x.Sel.Name)
			case *ast.BasicLit:
				if x.Kind != token.STRING {
					return true
				}
				lit, unqErr := strconv.Unquote(x.Value)
				require.NoError(t, unqErr, "%s：解析字符串字面量", fset.Position(x.Pos()))
				require.False(t, credentialTypeLiterals[lit],
					"%s：凭据类型字面量 %q——按类型字符串分支等同于绕过 ChannelOf", fset.Position(x.Pos()), lit)
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "string" && len(x.Args) == 1 {
					require.False(t, credentialSelectorSuffix(x.Args[0], "CredentialType"),
						"%s：string(...) 把凭据类型转成了字符串——按类型字符串分支等同于绕过 ChannelOf",
						fset.Position(x.Pos()))
				}
			}
			return true
		})
	}
}

// TestCredentialTypeVocabularyMatchesGate internal/credential 的 `Type*` 字符串常量是
// 凭据类型词表的**唯一来源**；上面两个门禁集合必须与它同源（quality Minor-1）：
//
//   - 常量名集合 ⇔ credentialTypeConstNames（AST 门禁按 SelectorExpr 判名字）；
//   - 常量值集合 ⇔ credentialTypeLiterals（AST 门禁按字符串字面量判值）。
//
// 为什么在这里解析凭据包而不手抄：手抄集合会漏，而漏了**没有任何信号**——Minor-1 的
// 真身就是 6 个常量只登记 4 个，用 TypeAPIKey 把被删的「api_key 不计」分支写回
// respImageDetectOn 时门禁照旧绿。改为结构枚举后：凭据包新增 `TypeXxx` 常量而门禁
// 漏登记 → 红；反向登记了凭据包已删/改名的幽灵名或幽灵值 → 同样红。
func TestCredentialTypeVocabularyMatchesGate(t *testing.T) {
	names, values := credentialTypeConsts(t)

	require.NotEmpty(t, names, "internal/credential 中 Type* 字符串常量为 0：门禁在空转")
	// 正向：凭据包每个 Type 常量（名与值）都必须被门禁登记。
	for name, val := range names {
		require.True(t, credentialTypeConstNames[name],
			"internal/credential 的常量 %s 未登记进 credentialTypeConstNames——AST 门禁会放过按该类型写回的分支", name)
		require.True(t, credentialTypeLiterals[val],
			"internal/credential 的常量 %s 值 %q 未登记进 credentialTypeLiterals——按该字面量分支不会被发现", name, val)
	}
	// 反向：门禁集合里不许有凭据包中已不存在的名字/值（类型改名/删除后的幽灵条目）。
	require.Len(t, credentialTypeConstNames, len(names),
		"credentialTypeConstNames 与 internal/credential 的 Type* 常量集合大小不一致（多出幽灵名）")
	for name := range credentialTypeConstNames {
		_, ok := names[name]
		require.True(t, ok, "credentialTypeConstNames 的 %q 在 internal/credential 中不存在（幽灵名）", name)
	}
	require.Len(t, credentialTypeLiterals, len(values),
		"credentialTypeLiterals 与 internal/credential 的 Type* 常量值集合大小不一致（多出幽灵值）")
	for lit := range credentialTypeLiterals {
		_, ok := values[lit]
		require.True(t, ok, "credentialTypeLiterals 的 %q 不在 internal/credential 常量值集合中（幽灵值）", lit)
	}
}

// credentialTypeConsts 解析 internal/credential 包的**非测试源**，收集全部
// `const TypeXxx Type = "…"` 的（名字 → 值）映射与值集合。
//
// 用 go/parser 枚举而非 import 后的运行时反射：门禁要与词表同源，导入该包也拿不到
// 「所有导出常量名」的机器可读清单；解析源码才能把「新增类型常量」变成结构性红。
// 只认显式字符串字面量的 Type* 常量——凭据类型值恒为字符串，隐式/iota 形态一律
// 视为词表违规（否则本门禁的枚举会静默跳过）。
func credentialTypeConsts(t *testing.T) (map[string]string, map[string]struct{}) {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	dir := filepath.Join(filepath.Dir(self), "..", "credential")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err, "读取 internal/credential 目录")

	names := make(map[string]string)
	values := make(map[string]struct{})
	sources := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		sources++
		path := filepath.Join(dir, name)
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err, "解析 %s", path)
		ast.Inspect(af, func(node ast.Node) bool {
			gd, isConst := node.(*ast.GenDecl)
			if !isConst || gd.Tok != token.CONST {
				return true
			}
			for _, spec := range gd.Specs {
				vs, isValue := spec.(*ast.ValueSpec)
				if !isValue {
					continue
				}
				for i, id := range vs.Names {
					if id.Name == "Type" || !strings.HasPrefix(id.Name, "Type") {
						continue
					}
					require.Less(t, i, len(vs.Values),
						"%s：Type* 常量 %s 必须是显式字符串字面量（门禁按常量枚举类型词表）",
						fset.Position(id.Pos()), id.Name)
					bl, isLit := vs.Values[i].(*ast.BasicLit)
					require.True(t, isLit && bl.Kind == token.STRING,
						"%s：Type* 常量 %s 必须是字符串字面量（门禁按字符串枚举类型词表）",
						fset.Position(id.Pos()), id.Name)
					val, unqErr := strconv.Unquote(bl.Value)
					require.NoError(t, unqErr, "%s：解析 %s 的字符串字面量", fset.Position(bl.Pos()), id.Name)
					_, dup := names[id.Name]
					require.False(t, dup, "%s：Type* 常量 %s 重复声明", fset.Position(id.Pos()), id.Name)
					names[id.Name] = val
					values[val] = struct{}{}
				}
			}
			return true
		})
	}
	require.Positive(t, sources, "internal/credential 非测试源文件为 0：门禁在空转")
	return names, values
}

// dotImportsCredential 判断文件是否点导入 internal/credential。
func dotImportsCredential(af *ast.File) bool {
	for _, spec := range af.Imports {
		if strings.Trim(spec.Path.Value, `"`) != credentialImportPath || spec.Name == nil {
			continue
		}
		if spec.Name.Name == "." {
			return true
		}
	}
	return false
}

// credentialSelectorSuffix 判断表达式是否以 name 结尾：sel.CredentialType（SelectorExpr）
// 或点导入后的 CredentialType（裸 Ident）。
func credentialSelectorSuffix(expr ast.Expr, name string) bool {
	switch x := expr.(type) {
	case *ast.SelectorExpr:
		return x.Sel.Name == name
	case *ast.Ident:
		return x.Name == name
	}
	return false
}

// proxySourceFiles 列出 internal/proxy 全部**非测试** `.go`（排序 ⇒ 稳定）。
func proxySourceFiles(t *testing.T) []string {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	dir := filepath.Dir(self)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		names = append(names, filepath.Join(dir, name))
	}
	sort.Strings(names)
	return names
}
