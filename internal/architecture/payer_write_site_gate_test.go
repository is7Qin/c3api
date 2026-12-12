// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package architecture

// 付款主体字段落值点 AST 门禁（spec 2026-12-12-org-shared-balance §3 K2/§5；
// momus M5a 缺测）。
//
// # 守什么
//
// K2 冻结契约：「`usage_logs.payer_kind/payer_id` 是**请求出生那一刻**的决定，全仓
// 只有一个出生写点（`internal/proxy/forward.go` 的 `logWithCtx`），结算侧永不重
// 解析」。P2 阶段 `reqMeta.payerID` 恒 0 ⇒ 两列恒 NULL，语义等价的第二写点（写
// nil / 写同值）**不改变任何行为**：momus M5a 在 `routeLog` 顶部插
// `l.PayerKind = nil`，`internal/proxy + internal/architecture` 全跑零红。行为门
// 只能抓「值被改成非 NULL」（M5b 四格矩阵全红），抓不到「同值/空值的重复写点」。
// 本门禁把「新增一个落值点」变成机械红。
//
// # 判据（落值形态分类，全仓精确相等）
//
// 扫描 internal/ + cmd/ + pkg/ 下**手写的生产** .go（排除 `_test.go` 与
// `// Code generated … DO NOT EDIT.` 生成物——`internal/ent/**` 是 GENERATED，手改
// 是明令禁止的 anti-pattern；ent 自己的 `_node.PayerKind = &value` 是 ORM 节点簿记，
// 不是行出生写点），收集三类落值形态：
//
//  1. `decl`：结构体字段声明 `PayerKind *string` / `PayerID *int64`（类型定义；
//     零值即 NULL，本身不是落值，但把它钉进表里可以抓「第二个 payer 字段载体」）；
//  2. `assign`：对 `.PayerKind` / `.PayerID` 的**赋值**——含 `l.PayerKind = &kind`、
//     解引用写 `*l.PayerKind = …`（会改写已盖章的值）与 `(*l.PayerID)++`；
//  3. `literal`：复合字面量的**具名键** `domain.UsageLog{PayerKind: row.PayerKind}`。
//
// 显式零值构造 `PayerKind: nil` 不算落值点（语义等同省略字段，产不出错误的组织
// 付款值），单独计数并记入日志；真正危险的是「赋非零值」与「用值覆盖已盖章行」，
// 前两类形态都已覆盖。
//
// 期望点集写死在 expectedPayerSites（6 处）：
//   - 类型定义 2 处：`internal/domain/types.go` 的 `UsageLog.PayerKind/PayerID`；
//   - **出生写点 2 处**：`internal/proxy/forward.go` 的 `logWithCtx`（K2 的唯一写点；
//     「赋值形态恰好 2 处且都在 logWithCtx」是独立子断言，比集相等先给出诊断）；
//   - 读面投影 2 处：`internal/repository/usage_repo.go` 的 `QueryUsages`——**这不是
//     付款决议**：值原样来自已落库的行（DB→domain 搬运；T3 补的读面回填，真库回填
//     锚是 `TestUsageLogPayerReadBackPG`）。把读面投影登记进表而不是从扫描里排除，
//     是为了让「全仓落值点」保持精确相等：任何新增落值点都必须让本门禁红一次。
//
// # 加/删落值点时必须同时改什么
//
// 往 expectedPayerSites 加/删一行，并同步手抄计数常量（payerTotalSites /
// payerTypeDecls / payerBirthSites / payerReadbackSites）与文件头说明。表与计数都是
// 常量：有意同时改表与代码的改动在机械上合法，但它**不可静默**——必须让这几个数在
// diff 里同时出现，评审看得见理由。这与 importgraph_test.go 的 allow 指纹是同一类
// tripwire。
//
// # 扫描口径
//
// 文件系统遍历三棵运行期树（与 sentinel 门同口径；tools/、demo/ 是开发期消费者，
// 不是数据面写点的 owner）。跳过隐藏目录与 opaqueDirNames（同 importgraph 口径，
// 不抄第二份名单）。生成物按 Go 官方的 `// Code generated … DO NOT EDIT.` 行识别：
// 若识别失效，ent 生成代码的赋值会作为表外落值点报出（不是静默放行）。
//
// 诚实边界：本门禁是**语法门**。取地址后经函数/反射写入（`reflect.Value.FieldByName`）
// 在语法上不可见；但任何直接赋值/字面量落值都必在 `assign`/`literal` 两类里，而
// 「绕开语法门写」的成本远高于直接赋值——那已经越过 anti-pattern 纪律，不是本门禁
// 的职责。门禁自身用合成源码自证（TestPayerWriteSiteGateDetectsBypass）。
//
// 本文件只读源码：不生成、不修复、不写盘，生产代码零改动。

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	// payerScanFileFloor 是防空转下限。基 commit 73b9ad75 实测：internal/cmd/pkg
	// 共 800 个非测试 .go，其中 226 个是 `Do not edit` 生成物、**574 个手写**
	// （internal 533 / cmd 23 / pkg 18）。取 450 ≈ 实测的 78%：留出合包与删文件的
	// 空间，但不允许扫描面塌掉（遍历写死成只扫一个根、跳过名单写过头吃掉整棵子树、
	// 模块根定位错位）。真正的防漏是下面三条互补断言：三个根各自扫到文件、三类形态
	// 各自非空、落值点集严格相等。
	payerScanFileFloor = 450

	// payerTotalSites 手抄常量，不写成 len(expectedPayerSites)：后者恒真，等于没有
	// 断言。2 类型定义 + 2 出生写点 + 2 读面投影。
	payerTotalSites = 6
	// payerTypeDecls / payerBirthSites / payerReadbackSites 按形态分记，三张表分别
	// 锁「字段载体」「出生写点」「读面投影」的条数。
	payerTypeDecls     = 2
	payerBirthSites    = 2
	payerReadbackSites = 2
)

// 落值形态（payerSite.form 的取值域，只有这三种）。
const (
	// payerFormDecl：结构体字段声明（类型定义）。
	payerFormDecl = "decl"
	// payerFormAssign：对字段的赋值 / 解引用写 / 自增。
	payerFormAssign = "assign"
	// payerFormLiteral：复合字面量具名键落值。
	payerFormLiteral = "literal"
)

// payerFieldNames 是本门禁看守的两个字段名。逐个写死而不是从表里推导：名字表是
// 「扫描器看什么」的输入，表是「应该在哪儿」的期望，两者拼错任何一个都要能互相发现。
var payerFieldNames = []string{"PayerKind", "PayerID"}

var payerFieldSet = func() map[string]bool {
	set := make(map[string]bool, len(payerFieldNames))
	for _, name := range payerFieldNames {
		set[name] = true
	}
	return set
}()

// payerScanRoots 是扫描面（同 sentinel 门：三棵运行期树）。
var payerScanRoots = []string{"internal", "cmd", "pkg"}

// payerGeneratedLine 是 Go 官方生成物标记（`// Code generated … DO NOT EDIT.`）。
// 生成树（internal/ent/**、handler/api.gen.go）不参与语义落值点判定。
var payerGeneratedLine = regexp.MustCompile(`(?m)^// Code generated .* DO NOT EDIT\.$`)

// payerSite 是一处落值点（或期望落值点）。
type payerSite struct {
	file  string // 相对仓库根，斜杠分隔
	fn    string // 所属函数（decl 形态 = 结构体类型名）
	field string // PayerKind / PayerID
	form  string // payerFormDecl / payerFormAssign / payerFormLiteral
	line  int    // 实际命中才有；期望行恒 0
}

// key 是「位置 + 字段 + 形态」的身份（不钉行号：行号会随任何无关编辑漂移，而
// 「谁在哪个函数里以什么形态落值」才是判据）。
func (s payerSite) key() string {
	return s.file + "|" + s.fn + "|" + s.field + "|" + s.form
}

// describe 渲染成人读形状（失败信息直接用，带 file:line）。
func (s payerSite) describe() string {
	if s.line > 0 {
		return fmt.Sprintf("%s:%d %s/%s [%s]", s.file, s.line, s.fn, s.field, s.form)
	}
	return fmt.Sprintf("%s %s/%s [%s]", s.file, s.fn, s.field, s.form)
}

// expectedPayerSites 是全仓落值点的精确期望集（见文件头）。
var expectedPayerSites = []payerSite{
	// ① 类型定义（唯一结构体载体；零值即 NULL）。
	{file: "internal/domain/types.go", fn: "UsageLog", field: "PayerKind", form: payerFormDecl},
	{file: "internal/domain/types.go", fn: "UsageLog", field: "PayerID", form: payerFormDecl},

	// ② K2 出生写点：唯一赋值点，在 logWithCtx 内（routeLog 之前同一构造面）。
	{file: "internal/proxy/forward.go", fn: "logWithCtx", field: "PayerKind", form: payerFormAssign},
	{file: "internal/proxy/forward.go", fn: "logWithCtx", field: "PayerID", form: payerFormAssign},

	// ③ 读面投影（不是付款决议：出生定态原样搬运；真库回填锚
	// TestUsageLogPayerReadBackPG）。
	{file: "internal/repository/usage_repo.go", fn: "QueryUsages", field: "PayerKind", form: payerFormLiteral},
	{file: "internal/repository/usage_repo.go", fn: "QueryUsages", field: "PayerID", form: payerFormLiteral},
}

// payerScanResult 是一次全仓扫描的产物。
type payerScanResult struct {
	sites        []payerSite // 三类落值形态的实际命中（含行号）
	zeroLiterals []payerSite // 显式 nil 构造（允许，不参与精确相等）
	files        int         // 手写非测试 .go 文件数
	generated    int         // 被跳过的生成物数（证明生成物识别没有失明）
	perRoot      map[string]int
}

// TestPayerWriteSiteGate 门禁入口：防空转 + 出生写点唯一 + 全仓精确相等。
func TestPayerWriteSiteGate(t *testing.T) {
	root := sentinelModuleRoot(t) // 复用 sentinel 门的模块根定位（向上找 go.mod，同包）
	res := payerScan(t, root)
	t.Logf("扫描：%d 个手写非测试 .go（internal %d / cmd %d / pkg %d），跳过生成物 %d，"+
		"落值点 %d 处（其中显式 nil 构造 %d 处）",
		res.files, res.perRoot["internal"], res.perRoot["cmd"], res.perRoot["pkg"],
		res.generated, len(res.sites), len(res.zeroLiterals))

	// ① 防空转：扫描面与三类形态都必须真的覆盖到，否则下面的精确相等会在空/局部
	// 集合上恒绿。
	t.Run("防空转_扫描面与三类形态都非空", func(t *testing.T) {
		require.GreaterOrEqualf(t, res.files, payerScanFileFloor,
			"只扫到 %d 个手写非测试 .go，低于下限 %d：扫描面塌了（根写错 / 跳过名单写过头 / "+
				"生成物识别把整棵树吃掉 / 模块根定位错位）。若确因重构变少，请在同一提交里"+
				"改小 payerScanFileFloor 并写明理由", res.files, payerScanFileFloor)
		for _, top := range payerScanRoots {
			require.NotZerof(t, res.perRoot[top], "扫描根 %s 一个手写非测试 .go 都没扫到", top)
		}
		require.NotZerof(t, res.generated,
			"一个生成物都没跳过：`// Code generated … DO NOT EDIT.` 识别失明（生成树的 ent 赋值会被当成表外落值点）")
		require.NotZerof(t, payerSitesWithForm(res.sites, payerFormDecl), "类型定义形态零命中：字段声明扫描失明")
		require.NotZerof(t, payerSitesWithForm(res.sites, payerFormAssign), "赋值形态零命中：赋值扫描失明")
		require.NotZerof(t, payerSitesWithForm(res.sites, payerFormLiteral), "字面量形态零命中：复合字面量扫描失明")
	})

	// ② K2 出生写点唯一：赋值形态恰好 2 处、且都在 forward.go 的 logWithCtx 内。
	// 行号不参与比较（漂移），判据是「哪个函数里的赋值」。
	t.Run("K2_出生写点恰为logWithCtx内2处赋值", func(t *testing.T) {
		require.Equal(t, payerBirthSites,
			len(payerSitesWithForm(expectedPayerSites, payerFormAssign)),
			"期望表里的出生写点行数必须与手抄常量 payerBirthSites 一致（改表必须同时改常量）")
		assigns := payerSitesWithForm(res.sites, payerFormAssign)
		require.Lenf(t, assigns, payerBirthSites,
			"payer 字段的赋值点必须恰好 %d 处（K2：唯一出生写点 = logWithCtx），实测 %d 处：\n  %s\n"+
				"任何第二处 `l.PayerKind = …` / `*l.PayerKind = …` / `(*l.PayerID)++` 都必须删掉："+
				"出生定态是请求出生那一刻的决定，结算侧与其它任何位置都不得再写",
			payerBirthSites, len(assigns), payerDescribe(assigns))
		for _, s := range assigns {
			require.Equalf(t, "internal/proxy/forward.go", s.file,
				"%s：payer 字段的赋值只许出现在 K2 的出生写点 forward.go/logWithCtx（P3 的 org 车道"+
					"复用同一写点，不得另开一处）", s.describe())
			require.Equalf(t, "logWithCtx", s.fn,
				"%s：payer 字段的赋值只许出现在 logWithCtx 内（全仓日志构造的唯一 ctx 盖章点）",
				s.describe())
		}
	})

	// ③ 全仓精确相等：三类落值点的多重集必须与期望表逐项相等（多一处 = 第二写点 /
	// 表外载体；少一处 = 写点被删 / 投影漏映射）。总数另用常量钉住，防止表被顺手
	// 改成「与实测一致」。
	t.Run("落值点集全仓精确相等", func(t *testing.T) {
		extra, missing := payerDiff(expectedPayerSites, res.sites)
		require.Emptyf(t, extra,
			"发现**表外**落值点——这就是 K2 的第二写点（同值/空值也算），或未登记的字段载体：\n  %s\n"+
				"若确属新阶段的有意改动（如 P3 读面投影），请同时改 expectedPayerSites 与手抄计数常量，"+
				"并在提交信息里说明为什么它不是第二出生写点",
			strings.Join(extra, "\n  "))
		require.Emptyf(t, missing,
			"**期望的**落值点缺失——出生写点/类型定义/读面投影被删、被搬走、或换了形态：\n  %s\n"+
				"出生写点被删 = 组织付款静默落 NULL（成员个人被扣钱）；读面投影被删 = 报表静默 nil",
			strings.Join(missing, "\n  "))
		require.Equalf(t, payerTotalSites, len(res.sites),
			"落值点总数必须恰好 %d 处（手抄常量；改期望表必须同时改它）", payerTotalSites)
	})

	// ④ 形态计数：三张分表各锁一类（诊断用——集相等的失败信息更长，这里先给出
	// 「哪一类漂了」的定位）。
	t.Run("三类形态条数与期望一致", func(t *testing.T) {
		require.Equal(t, payerTypeDecls, len(payerSitesWithForm(res.sites, payerFormDecl)),
			"类型定义条数变了（第二个 payer 字段载体？）")
		require.Equal(t, payerReadbackSites, len(payerSitesWithForm(res.sites, payerFormLiteral)),
			"读面投影（复合字面量落值）条数变了")
	})
}

// TestPayerWriteSiteGateDetectsBypass 门禁自证（机械可复验，不靠人手删生产代码）：
// 合成源码里第二出生写点（赋值）/ 解引用写 / 字面量落值 / 自增都必须被识别，
// 纯读取与显式 nil 构造必须不被误报。
func TestPayerWriteSiteGateDetectsBypass(t *testing.T) {
	src := strings.Join([]string{
		"package proxy",
		"",
		"type UsageLog struct {",
		"	PayerKind *string",
		"	PayerID   *int64",
		"}",
		"",
		"func routeLog(l *UsageLog) {",
		"	l.PayerKind = new(string) // 第二出生写点（写 nil/同值也非法）",
		"}",
		"",
		"func stampDeref(l *UsageLog) {",
		"	*l.PayerID = 7 // 解引用写：改写已盖章的值",
		"}",
		"",
		"func stampLiteral(l *UsageLog) {",
		"	_ = &UsageLog{PayerKind: new(string)}",
		"}",
		"",
		"func incDec(l *UsageLog) {",
		"	(*l.PayerID)++",
		"}",
		"",
		"func readOnly(l *UsageLog) *string {",
		"	return l.PayerKind",
		"}",
		"",
		"func zeroLiteralAllowed() *UsageLog {",
		"	return &UsageLog{PayerKind: nil, PayerID: nil}",
		"}",
	}, "\n")
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "mutation_sample.go", src, parser.ParseComments)
	require.NoError(t, err)
	res := payerScanResult{perRoot: map[string]int{}}
	payerCollect(t, ".", fset, af, &res) // root="." ⇒ 相对路径原样（本自证不落盘）

	// 三类形态都要被识别：2 字段声明 + 3 赋值形态（直接赋值/解引用/自增）+ 1 字面量。
	require.Len(t, payerSitesWithForm(res.sites, payerFormDecl), 2, "结构体字段声明必须被识别")
	assigns := payerSitesWithForm(res.sites, payerFormAssign)
	require.Len(t, assigns, 3, "直接赋值 / 解引用写 / 自增三种赋值形态都必须被识别：%s", payerDescribe(assigns))
	require.Len(t, payerSitesWithForm(res.sites, payerFormLiteral), 1, "复合字面量具名键落值必须被识别")
	require.Len(t, res.sites, 6, "合成源码共 6 处落值点（2 decl + 3 assign + 1 literal）：%s", payerDescribe(res.sites))

	// 只读引用不得误报（读取 payer 字段是 P3 消费者/报表的正常行为）。
	require.NotContainsf(t, payerDescribe(res.sites), "readOnly",
		"纯读取 `l.PayerKind` 不是落值点，不得被门禁误报")

	// 显式 nil 构造允许：不进入落值点集，但必须被单独计数（证明扫描到了字面量键）。
	require.Len(t, res.zeroLiterals, 2, "`PayerKind: nil` / `PayerID: nil` 允许，但要计数")

	// 变异哨兵：把上面 routeLog 的赋值删掉，赋值形态必须降到 2 —— 证明「恰好 N 处」
	// 的断言不是对固定合成源码的偶然成立。
	pruned := strings.Replace(src, "\tl.PayerKind = new(string) // 第二出生写点（写 nil/同值也非法）\n", "", 1)
	require.NotEqual(t, src, pruned, "自证夹具替换必须生效")
	prunedFset := token.NewFileSet()
	prunedAF, err := parser.ParseFile(prunedFset, "mutation_sample_pruned.go", pruned, parser.ParseComments)
	require.NoError(t, err)
	prunedRes := payerScanResult{perRoot: map[string]int{}}
	payerCollect(t, ".", prunedFset, prunedAF, &prunedRes)
	require.Len(t, payerSitesWithForm(prunedRes.sites, payerFormAssign), 2,
		"删掉一处赋值后赋值形态必须降到 2（扫描器不是恒返回固定集合）")
}

// ---------------------------------------------------------------------------
// 扫描器
// ---------------------------------------------------------------------------

// payerScan 遍历三棵运行期树，收集手写非测试 .go 的三类落值形态。
func payerScan(t *testing.T, root string) payerScanResult {
	t.Helper()
	fset := token.NewFileSet()
	res := payerScanResult{perRoot: make(map[string]int, len(payerScanRoots))}

	for _, top := range payerScanRoots {
		base := filepath.Join(root, filepath.FromSlash(top))
		info, err := os.Stat(base)
		require.NoErrorf(t, err, "扫描根必须存在：%s", top)
		require.Truef(t, info.IsDir(), "扫描根必须是目录：%s", top)

		walkErr := filepath.WalkDir(base, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if path == base {
					return nil // 根目录本身要进去
				}
				name := d.Name()
				if strings.HasPrefix(name, ".") {
					return fs.SkipDir
				}
				if _, opaque := opaqueDirNames[name]; opaque {
					return fs.SkipDir // 任意深度的 testdata / vendor / tmp / node_modules
				}
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			src, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			if payerGeneratedLine.Match(src) {
				res.generated++
				return nil // 生成物（ent/**、api.gen.go）：手改禁止，不参与语义落值点判定
			}
			f, parseErr := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
			if parseErr != nil {
				return fmt.Errorf("解析失败（扫描面必须全是可解析的 Go 源码）：%s：%w", path, parseErr)
			}
			res.files++
			res.perRoot[top]++
			payerCollect(t, root, fset, f, &res)
			return nil
		})
		require.NoErrorf(t, walkErr, "遍历 %s 失败", top)
	}

	sort.Slice(res.sites, func(i, j int) bool {
		if res.sites[i].file != res.sites[j].file {
			return res.sites[i].file < res.sites[j].file
		}
		return res.sites[i].line < res.sites[j].line
	})
	sort.Slice(res.zeroLiterals, func(i, j int) bool {
		if res.zeroLiterals[i].file != res.zeroLiterals[j].file {
			return res.zeroLiterals[i].file < res.zeroLiterals[j].file
		}
		return res.zeroLiterals[i].line < res.zeroLiterals[j].line
	})
	return res
}

// payerCollect 从单个文件收出三类落值形态。fn 归属按最近的 FuncDecl 名（decl 形态
// 取结构体类型名）；root 用于把绝对路径相对化成仓库内路径（自证用 "." 保持原样）。
func payerCollect(t *testing.T, root string, fset *token.FileSet, f *ast.File, res *payerScanResult) {
	t.Helper()
	filename := fset.Position(f.Pos()).Filename
	var rel string
	if root == "." || root == "" {
		rel = filepath.ToSlash(filename)
	} else {
		r, err := filepath.Rel(root, filename)
		require.NoErrorf(t, err, "无法相对化路径：%s", filename)
		rel = filepath.ToSlash(r)
	}
	add := func(n ast.Node, fn, field, form string) {
		res.sites = append(res.sites, payerSite{
			file: rel, fn: fn, field: field, form: form,
			line: fset.Position(n.Pos()).Line,
		})
	}

	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			// 类型定义：结构体里名为 PayerKind/PayerID 的字段（唯一的 payer 字段载体）。
			if d.Tok != token.TYPE {
				continue
			}
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok || st.Fields == nil {
					continue
				}
				for _, fld := range st.Fields.List {
					for _, id := range fld.Names {
						if !payerFieldSet[id.Name] {
							continue
						}
						add(id, ts.Name.Name, id.Name, payerFormDecl)
					}
				}
			}
		case *ast.FuncDecl:
			if d.Body == nil {
				continue
			}
			fnName := d.Name.Name
			ast.Inspect(d.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.AssignStmt:
					for _, lhs := range x.Lhs {
						if field, ok := payerWrittenField(lhs); ok {
							add(lhs, fnName, field, payerFormAssign)
						}
					}
				case *ast.IncDecStmt:
					if field, ok := payerWrittenField(x.X); ok {
						add(x.X, fnName, field, payerFormAssign)
					}
				case *ast.KeyValueExpr:
					key, ok := x.Key.(*ast.Ident)
					if !ok || !payerFieldSet[key.Name] {
						return true
					}
					if payerNilExpr(x.Value) {
						res.zeroLiterals = append(res.zeroLiterals, payerSite{
							file: rel, fn: fnName, field: key.Name, form: payerFormLiteral,
							line: fset.Position(x.Pos()).Line,
						})
						return true
					}
					add(x, fnName, key.Name, payerFormLiteral)
				}
				return true
			})
		}
	}
}

// payerWrittenField 判定一个赋值目标是否写到 payer 字段，返回字段名。
//   - `l.PayerKind` / `l.PayerID`（直接字段写）；
//   - `*l.PayerKind` / `*l.PayerID`（解引用写：改写已盖章的值，同样是落值点）；
//   - `(*l.PayerID)`（括号包裹的自增/赋值目标）。
func payerWrittenField(expr ast.Expr) (string, bool) {
	switch x := expr.(type) {
	case *ast.SelectorExpr:
		if payerFieldSet[x.Sel.Name] {
			return x.Sel.Name, true
		}
	case *ast.StarExpr:
		return payerWrittenField(x.X)
	case *ast.ParenExpr:
		return payerWrittenField(x.X)
	}
	return "", false
}

// payerNilExpr 判定表达式是否是字面 nil（显式零值构造）。
func payerNilExpr(expr ast.Expr) bool {
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == "nil"
}

// payerSitesWithForm 过滤某一形态的落值点。
func payerSitesWithForm(sites []payerSite, form string) []payerSite {
	out := make([]payerSite, 0, len(sites))
	for _, s := range sites {
		if s.form == form {
			out = append(out, s)
		}
	}
	return out
}

// payerDiff 返回「表外命中」与「表内缺失」（多重集语义：同一 key 出现两次而表里只有
// 一行时，多出的那次算表外命中）。失败信息带 file:line——只报计数会让人从头找，这道
// 门禁的价值一半在定位。
func payerDiff(expected, actual []payerSite) (extra, missing []string) {
	used := make([]bool, len(expected))
	for _, a := range actual {
		matched := false
		for i, w := range expected {
			if used[i] || w.key() != a.key() {
				continue
			}
			used[i] = true
			matched = true
			break
		}
		if !matched {
			extra = append(extra, a.describe())
		}
	}
	for i, w := range expected {
		if !used[i] {
			missing = append(missing, w.describe())
		}
	}
	return extra, missing
}

// payerDescribe 把落值点列表渲染成多行（失败信息用）。
func payerDescribe(sites []payerSite) string {
	if len(sites) == 0 {
		return "    （无：0 处命中）"
	}
	var b strings.Builder
	for i, s := range sites {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "    %s", s.describe())
	}
	return b.String()
}
