// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 边界门禁：**除了本包，任何包都不许 import codex-sdk。**
//
// 为什么不是 `rg`：文本搜索分不清 import、注释、字符串与文档；别名（`sdk "…"`）、
// 点导入、生成文件、`_test.go` 都是绕过面。这里按 `go/parser` 读 `ImportSpec.Path`
// 的**字面路径**——别名改不了路径，注释不会被当成 import。
//
// **刻意不按构建约束过滤**（第一版用了 `build.Default.MatchFile`，被 T1 评审判红）：
// 它会把非当前 GOOS/GOARCH 的文件与 `//go:build ignore` 排除在扫描面外，而那正好是
// 藏越界 import 的地方（Linux CI 看见的代码与本地扫描面不同 = 门禁形同虚设）。
// 代价是可能扫到永远不参与构建的文件——那也应当被审，不该被静默跳过。
// symlink 同样不在 WalkDir 的跟踪面上，所以一旦出现直接判错（不许用链接绕过）。
//
// 断言是**双向相等**：新增一处越界 import ⇒ 红；把某处修好而没同步收缩白名单 ⇒
// 也红（陈旧条目同样算错）。这样"允许集"永远等于"尚未迁移的清单"，而不是一张
// 只会变长的豁免表。
//
// 测试文件也走**逐文件白名单 + 双向相等**（T3 评审第 6 条：数量上限只约束个数、
// 不约束内容，换个文件塞别的越界用法照样绿）。

// sdkImportAllowlist 非测试文件里仍允许 import codex-sdk 的站点，值写"为什么还不能
// 清"。T1 快照；T2 删三行（Fatal 面）；T3 清空。
// **已清空（T3）**：非测试文件里零处 import codex-sdk。表留在这里是为了让下一个人
// 想放行时必须显式加行并写理由——空表意味着"没有豁免"。
var sdkImportAllowlist = map[string]string{}

// sdkTestImportAllowlist 仍持 SDK 的**测试文件**（不含本包），值写"为什么还需要"。
//
// 为什么不用"数量上限"：上限只约束个数，不约束**内容**——把一个文件的断言换成另一批
// 越界用法，个数不变、门禁照样绿。逐文件白名单 + 双向相等才真正锁住"哪些文件、
// 为什么"（T3 评审第 6 条）。
var sdkTestImportAllowlist = map[string]string{
	"internal/proxy/codex_local_reject_test.go":        "集成面：必须注入 SDK 的 ErrInvalidRequestBody 才能驱动'拨号前拒绝'整条链路；判据单测在 sdkbridge/fatal_test.go",
	"internal/proxy/caller_responses_ws_test.go":       "集成面：必须注入 SDK 的 ErrWSIdleTimeout 才能驱动读空闲超时的收尾分类；判据单测在 sdkbridge/fatal_test.go",
	"internal/proxy/codex_responses_ws_test.go":        "集成面：必须构造 SDK 的账号停用/凭据撤销错误与伪装身份常量才能验证判死与握手头",
	"internal/proxy/codex_session_identity_test.go":    "集成面：读握手头常量 HeaderTurnState 才能断言 turn-state 落点",
	"internal/proxy/caller_images_regression_test.go":  "集成面：必须构造 SDK 的 *HTTPError / RefreshOAuthError 才能验证生图错误翻译",
	"internal/proxy/attempt_log_test.go":               "集成面：必须注入 SDK 的 RefreshOAuthError 才能驱动 IsFatal 分支（err_logs.attempt_ordinal 的写点）；判死判据本身的门禁在 sdkbridge 侧",
	"internal/proxy/stream_failure_truncation_test.go": "集成面：必须构造 SDK 的终态前关闭事实（*WSClosedBeforeTerminal{Code,Reason}）才能驱动「关闭码只进文案、reason 只进日志」的归因门禁；取码谓词本身的单测在 sdkbridge/fatal_test.go",
	// 中立叶子包自己的**对照测试**必须看见 SDK 那份实现：TestDeriveAccountIDMatchesSDK
	// 把 codexproto.DeriveAccountID 与 codexsdk.AccountIDFromToken 逐用例对照——这就是
	// 「两份 JWT 解析实现必须一致」的机械约束。搬不走：它要证的就是两者等价。
	"internal/codexproto/codexproto_test.go": "对照用例：证明本包 JWT 解析与 codexsdk.AccountIDFromToken 语义一致（两份实现的唯一机械约束）",
}

// sdkImportPath 是被垄断的 import 路径前缀（含子包，如 .../redisstore）。
const sdkImportPath = "github.com/is7Qin/codex-sdk"

// selfPkgDir 本包目录（相对模块根）。
const selfPkgDir = "internal/sdkbridge"

// TestSDKImportsOnlyInBridge 边界门禁本体。
func TestSDKImportsOnlyInBridge(t *testing.T) {
	root := moduleRoot(t)
	var prodHits, testHits []string

	for _, f := range goFiles(t, root) {
		rel := relSlash(root, f)
		if strings.HasPrefix(rel, selfPkgDir+"/") {
			continue // 本包是这段边界的唯一所有者
		}
		importsSDK := false
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
		require.NoError(t, err, "解析 %s", rel)
		for _, spec := range af.Imports {
			p := strings.Trim(spec.Path.Value, `"`)
			if p == sdkImportPath || strings.HasPrefix(p, sdkImportPath+"/") {
				importsSDK = true
				break
			}
		}
		if !importsSDK {
			continue
		}
		if strings.HasSuffix(rel, "_test.go") {
			testHits = append(testHits, rel)
		} else {
			prodHits = append(prodHits, rel)
		}
	}
	sort.Strings(prodHits)
	sort.Strings(testHits)

	// 1) 非测试文件：实际集合 == 白名单（双向）。
	got := map[string]bool{}
	for _, f := range prodHits {
		got[f] = true
		if _, ok := sdkImportAllowlist[f]; !ok {
			t.Errorf("越界 import：%s 导入了 codex-sdk。SDK 只允许出现在 %s/ ——"+
				"要放行必须显式加进 sdkImportAllowlist 并写明理由（等同评审）", f, selfPkgDir)
		}
	}
	for f, why := range sdkImportAllowlist {
		if !got[f] {
			t.Errorf("白名单陈旧：%s 已不再 import codex-sdk（%s）。请删掉这一行——"+
				"白名单必须恒等于「尚未迁移的清单」", f, why)
		}
	}

	// 2) 测试文件：逐文件白名单，同样双向相等。
	gotTests := map[string]bool{}
	for _, f := range testHits {
		gotTests[f] = true
		if _, ok := sdkTestImportAllowlist[f]; !ok {
			t.Errorf("越界 import（测试文件）：%s。集成用例确实需要 SDK 哨兵/错误类型时，"+
				"必须显式加进 sdkTestImportAllowlist 并写明理由；能用宿主类型写的一律搬 sdkbridge", f)
		}
	}
	for f, why := range sdkTestImportAllowlist {
		if !gotTests[f] {
			t.Errorf("测试白名单陈旧：%s 已不再 import codex-sdk（%s）。请删掉这一行", f, why)
		}
	}
	t.Logf("边界快照：非测试文件 %d 处（白名单 %d 条）、测试文件 %d 个（白名单 %d 条）",
		len(prodHits), len(sdkImportAllowlist), len(testHits), len(sdkTestImportAllowlist))
}

// TestBPSImportsOnlyInBridge mirrors the Codex boundary for bps-sdk,
// including test files. Provider-specific errors and wire types belong in this
// package; proxy tests must use the provider-neutral sdkbridge contract.
func TestBPSImportsOnlyInBridge(t *testing.T) {
	root := moduleRoot(t)
	const bpsImportPath = "github.com/is7Qin/bps-sdk"
	var hits []string
	for _, f := range goFiles(t, root) {
		rel := relSlash(root, f)
		if strings.HasPrefix(rel, selfPkgDir+"/") {
			continue
		}
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
		require.NoError(t, err, "解析 %s", rel)
		for _, spec := range af.Imports {
			p := strings.Trim(spec.Path.Value, "\\\"")
			if p == bpsImportPath || strings.HasPrefix(p, bpsImportPath+"/") {
				hits = append(hits, rel)
				break
			}
		}
	}
	sort.Strings(hits)
	require.Empty(t, hits, "bps-sdk 只能由 %s 持有；proxy/service/handler 测试也必须使用 sdkbridge contract", selfPkgDir)
}

// moduleRoot 从当前测试的工作目录向上找 go.mod。
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("找不到模块根（go.mod）")
		}
		dir = parent
	}
}

// goFiles 枚举模块内**全部** .go 文件（含 _test.go、生成代码、平台专用文件、
// `//go:build ignore` 的文件）——见文件头"刻意不按构建约束过滤"。
//
// 生成目录（internal/ent）也扫：它同样不许 import SDK。
func goFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("扫描面内出现 symlink：%s。gate 不跟随符号链接 ⇒ 一段被链接进来的"+
				"源码可以整段逃过边界检查；请移除它，或把该情形一并写进本门禁", path)
		}
		if d.IsDir() {
			if path != root && skipScanDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".go") {
			out = append(out, path)
		}
		return nil
	})
	require.NoError(t, err)
	return out
}

// skipScanDir 报告某个目录是否落在扫描面之外。
//
// **点前缀目录一律跳过**：那里住的是仓库与开发机的元数据（版本库内部、构建与
// 编辑器缓存、本地笔记），不是仓库源码。第一版只按名字点名跳过几个目录，后果是
// 一次真实失败：某个点前缀目录里留着个 0 字节的 .go 文件（编辑器/工具的中途产物），
// 解析必炸，边界门禁于是在干净检出上直接红——门禁的绿红取决于"这台机器上还留着
// 什么"而不是仓库内容，这条边界就废了。
//
// 点前缀之外的跳过项仍然点名：`node_modules`/`testdata`/`bin`/`tmp` 是构建或
// 夹具产物，`web` 是前端树（无 Go 源）。这些名字一旦变体（如 `bind`、`tmp2`）
// 会被重新扫到——宁可多看，不可漏看。
func skipScanDir(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	return skippedScanDirs[name]
}

// skippedScanDirs 点前缀之外的扫描面排除项（理由见 skipScanDir）。
var skippedScanDirs = map[string]bool{
	"node_modules": true, "testdata": true,
	"bin": true, "tmp": true, "web": true,
}

// relSlash 模块内相对路径（统一 / 分隔，与白名单键一致）。
func relSlash(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(rel)
}

// TestGoFilesSkipsDotDirs 钉住扫描面的边界：点前缀目录里的 .go 残留不进扫描面；
// 点前缀之外的排除项按名字生效；其余目录里的 .go **一律**进扫描面——哪怕它解析
// 不了，也要由解析断言判红，不许被静默跳过。
//
// 为什么要有这条测试：扫描面一旦退化成"只扫我列过的那几个目录"，越界 import 就能
// 靠一个新目录名躲过去；反过来，扫描面一旦扩大到非源码目录，门禁的绿红就取决于
// "这台机器上还留着什么"——两种错都真实发生过。
func TestGoFilesSkipsDotDirs(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
	}
	write("pkg/real.go", "package pkg\n")
	write("pkg/deep/nested.go", "package deep\n")
	write(".hidden/scratch.go", "") // 0 字节：中途产物的真实形状，解析必失败
	write(".git/objects/blob.go", "")
	write(".cache/build/step.go", "")
	write("node_modules/dep/dep.go", "package dep\n")
	write("testdata/fixture.go", "package fixture\n")
	write("web/src/main.go", "package main\n")
	write("bin/tool.go", "package tool\n")

	var got []string
	for _, f := range goFiles(t, root) {
		got = append(got, relSlash(root, f))
	}
	sort.Strings(got)
	require.Equal(t, []string{"pkg/deep/nested.go", "pkg/real.go"}, got,
		"扫描面只认仓库源码：点前缀目录与产物目录不进，普通目录一个不漏")
}
