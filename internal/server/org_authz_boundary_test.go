// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package server

// 授权模型边界门：openapi **路径前缀 ↔ tag ↔ 生成包**（P4 设计评审 D2 的机器版；
// §7.3-②）。**不需要 PG**——纯解析 openapi.yaml + generate.go directive + 生成物。
//
// # 为什么这条门是安全边界，不是风格检查
//
// 第 6 包（tag org）的鉴权模型由 **tag** 决定：tag=org 的 op 进 org 包，整组挂
// RequireIdentity → RequireOrgOwner；tag=user 的 op 进 user 包，只有 RequireIdentity
// （JWT-only，无 owner 门）。因此「把 `/api/user/org/usage` 误标成 user」= 任何登录
// 用户可访问 owner 数据。而现有的 fence 门全部按「tag=org 的站点」筛，tag 标错时
// 它们**仍然全绿**（P4 设计评审 §2.2 的唯一真空）。本条门把 tag 的正确性变成机械判据：
//
//  1. **路径前缀规则（对全部 op，不硬编码清单）**：
//     - served path 在 `/api/user/org` 下 ⇔ tag 恰为 `org`（且只生成进 org 包）；
//     - served path 在 `/api/user/me` 下 ⇒ tag 恰为 `user`（本人面不进 owner 门）；
//     - served path 在 `/api/admin/organizations` 下 ⇔ tag 恰为 `organizations`（admin 包）。
//  2. **tag → 生成包唯一性**：从 generate.go 的 `-include-tags` / `-exclude-tags`
//     directive 文本重建「哪个 tag 进哪个包」，要求每个 tag 恰好进一个包（重复 = 一条
//     路由被注册进两个 handler，鉴权模型随匹配顺序漂移；漏掉 = 端点静默 404）。
//  3. **生成物对拍**：每个生成包的**实际注册路由集**必须等于该包的 tag 集推导出的
//     op 集（tag 误标后即使重生成也对不上；漏注册/多注册同样红）。
//
// P5 新增 owner 报表端点（`/api/user/org/usage` 等）只要 tag=org 就自动纳入本门；
// 写成 user 会被前缀规则当场拒绝——这正是 P5 开工前要先补这条门的原因。
//
// 生成包 → 挂载前缀（BaseURL）的唯一事实源是**构造点**：本门直接读构造点源码，
// 断言「表中登记的 mountPrefix」与 `BaseURL:` 字面量一致（相对路径的 spec path 只
// 能落在有 BaseURL 的包里，绝对路径只能落在无 BaseURL 的包里）。

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// orgAuthzGenPackage 一个 oapi-codegen 生成包：产物 / 构造点（BaseURL 的唯一事实源）/
// 挂载前缀（= 构造点的 BaseURL；spec 用绝对路径的包为 ""）。
//
// 新增生成包必须登记本表（TestOrgAuthzBoundaryOpenAPI 会断言「directive 产物集合 ≡
// 本表 output 集合」并给出这条提示）——它是 served path 换算的唯一输入。
type orgAuthzGenPackage struct {
	output      string // go:generate -o 的值（相对 internal/handler）
	ctor        string // 构造 HandlerWithOptions 的源文件（相对 internal/handler）
	mountPrefix string // 生成路由的挂载前缀（BaseURL；"" = spec 绝对路径）
}

// orgAuthzGenPackages 六个生成包（admin / user / supplier / payment / paymentadmin / org）。
// 前缀来源：internal/handler/handler.go:79（BaseURL="/api/admin"）与
// internal/handler/paymentadmin/handler.go:47（同前缀，挂在 admin 鉴权组）；
// 其余四个包的 spec path 一律绝对（见 generate.go 各 directive 注释）⇒ 无 BaseURL。
var orgAuthzGenPackages = []orgAuthzGenPackage{
	{output: "api.gen.go", ctor: "handler.go", mountPrefix: "/api/admin"},
	{output: "user/api.gen.go", ctor: "user/router.go", mountPrefix: ""},
	{output: "supplier/api.gen.go", ctor: "supplier_surface.go", mountPrefix: ""},
	{output: "payment/api.gen.go", ctor: "payment/handler.go", mountPrefix: ""},
	{output: "paymentadmin/api.gen.go", ctor: "paymentadmin/handler.go", mountPrefix: "/api/admin"},
	{output: "org/api.gen.go", ctor: "org/api.go", mountPrefix: ""},
}

// orgAuthzOp 一条 openapi 操作（method 大写 + spec path + 唯一 tag）。
type orgAuthzOp struct {
	method string
	path   string
	tag    string
}

// orgAuthzDirective 一条 `//go:generate` 生成 directive（tag 选择 + 产物 + 包名）。
type orgAuthzDirective struct {
	output      string
	pkg         string
	includeTags []string
	excludeTags []string
}

// includes 该 directive 是否生成 tag（include 优先；无 include 时按 exclude 取补集——
// 与 oapi-codegen 的选择语义一致）。
func (d orgAuthzDirective) includes(tag string) bool {
	if len(d.includeTags) > 0 {
		for _, t := range d.includeTags {
			if t == tag {
				return true
			}
		}
		return false
	}
	for _, t := range d.excludeTags {
		if t == tag {
			return false
		}
	}
	return true
}

// orgAuthzUnder served path 是否落在 root 之下（root 本身或 root+"/" 前缀）。
func orgAuthzUnder(served, root string) bool {
	return served == root || strings.HasPrefix(served, root+"/")
}

// orgAuthzParseSpec 解析 openapi.yaml 的 (path, method, tags)。op 必须**恰一个** tag：
// 多 tag 会被生成进多个包（同一路由两个鉴权模型），是必须显式考虑的结构变更。
func orgAuthzParseSpec(t *testing.T) []orgAuthzOp {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "openapi", "openapi.yaml"))
	require.NoError(t, err, "读取 openapi 契约")
	var doc struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc), "解析 openapi.yaml")
	var out []orgAuthzOp
	for path, item := range doc.Paths {
		for key, node := range item {
			if _, ok := openAPIMethods[key]; !ok {
				continue // path 级字段（summary/parameters/…），不是操作
			}
			var op struct {
				Tags []string `yaml:"tags"`
			}
			require.NoError(t, node.Decode(&op), "%s %s 解析失败", key, path)
			require.Len(t, op.Tags, 1,
				"%s %s 必须恰一个 tag（tag 即生成包/鉴权模型边界；多 tag = 同一路由被注册进多个 handler）", strings.ToUpper(key), path)
			out = append(out, orgAuthzOp{method: strings.ToUpper(key), path: path, tag: op.Tags[0]})
		}
	}
	require.NotEmpty(t, out, "openapi 里一个操作都没解析到（解析器坏了，本门会静默放行一切）")
	sort.Slice(out, func(i, j int) bool {
		if out[i].path != out[j].path {
			return out[i].path < out[j].path
		}
		return out[i].method < out[j].method
	})
	return out
}

// orgAuthzParseDirectives 从 internal/handler/generate.go 的 directive 文本重建生成面
// （不解析生成物、不手抄 tag 集合）：`-include-tags` / `-exclude-tags` / `-package` / `-o`。
func orgAuthzParseDirectives(t *testing.T) []orgAuthzDirective {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "handler", "generate.go"))
	require.NoError(t, err, "读取 generate.go（directive 是 tag↔包的唯一事实源）")
	var out []orgAuthzDirective
	for _, line := range strings.Split(string(raw), "\n") {
		s := strings.TrimSpace(line)
		if !strings.HasPrefix(s, "//go:generate") {
			continue
		}
		fields := strings.Fields(s)
		var d orgAuthzDirective
		for i := 0; i+1 < len(fields); i++ {
			switch fields[i] {
			case "-o":
				d.output = fields[i+1]
			case "-package":
				d.pkg = fields[i+1]
			case "-include-tags":
				d.includeTags = strings.Split(fields[i+1], ",")
			case "-exclude-tags":
				d.excludeTags = strings.Split(fields[i+1], ",")
			}
		}
		require.NotEmpty(t, d.output, "directive 缺 -o（生成物路径）：%s", s)
		require.NotEmpty(t, d.pkg, "directive 缺 -package：%s", s)
		out = append(out, d)
	}
	require.NotEmpty(t, out, "generate.go 里没有解析到 directive")
	return out
}

// orgAuthzRegistrationRe 生成物里的路由注册行：
//
//	r.Get(options.BaseURL+"/api/user/org", wrapper.GetUserOrg)
var orgAuthzRegistrationRe = regexp.MustCompile(`r\.(Get|Post|Put|Patch|Delete|Head|Options|Trace)\(options\.BaseURL\+"([^"]+)"`)

// orgAuthzParseRegistrations 解析一个生成包里**实际注册**的 "METHOD servedPath" 集合。
func orgAuthzParseRegistrations(t *testing.T, output, mountPrefix string) []string {
	t.Helper()
	path := filepath.Join("..", "handler", filepath.FromSlash(output))
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "读取生成物 %s（生成包必须存在且已提交）", output)
	var out []string
	for _, m := range orgAuthzRegistrationRe.FindAllStringSubmatch(string(raw), -1) {
		out = append(out, strings.ToUpper(m[1])+" "+mountPrefix+m[2])
	}
	sort.Strings(out)
	return out
}

// orgAuthzWantedRegistrations 该生成包**应该**注册的路由：tag 落在该包的全部 op
// （spec path + 该包 BaseURL）。tag 误标/漏注册/多注册都会让两侧对不上。
func orgAuthzWantedRegistrations(ops []orgAuthzOp, output, mountPrefix string, directives []orgAuthzDirective) []string {
	var tags []string
	for _, d := range directives {
		if d.output == output {
			tags = append(tags, d.includeTags...)
			if len(d.includeTags) == 0 {
				// exclude 形态（admin 包）：从 op 集合反推它承接的全部 tag。
				seen := map[string]bool{}
				for _, op := range ops {
					if !seen[op.tag] && d.includes(op.tag) {
						seen[op.tag] = true
						tags = append(tags, op.tag)
					}
				}
			}
		}
	}
	want := map[string]bool{}
	for _, tag := range tags {
		for _, op := range ops {
			if op.tag == tag {
				want[op.method+" "+mountPrefix+op.path] = true
			}
		}
	}
	out := make([]string, 0, len(want))
	for route := range want {
		out = append(out, route)
	}
	sort.Strings(out)
	return out
}

// TestOrgAuthzBoundaryOpenAPI 授权模型边界：路径前缀 ↔ tag ↔ 生成包（无 PG）。
func TestOrgAuthzBoundaryOpenAPI(t *testing.T) {
	ops := orgAuthzParseSpec(t)
	directives := orgAuthzParseDirectives(t)

	// ① 生成包表 ↔ directive 双向闭合：新增/删除生成包必须同步本表（否则 served path
	//    换算失去唯一事实源，前缀规则会静默漏掉新包）。
	tableOutputs := map[string]orgAuthzGenPackage{}
	for _, p := range orgAuthzGenPackages {
		tableOutputs[p.output] = p
	}
	directiveOutputs := map[string]orgAuthzDirective{}
	for _, d := range directives {
		directiveOutputs[d.output] = d
	}
	require.Equal(t, len(tableOutputs), len(orgAuthzGenPackages), "orgAuthzGenPackages 有重复 output")
	require.Len(t, directiveOutputs, len(directives), "generate.go 有重复 -o 产物")
	for output := range directiveOutputs {
		_, ok := tableOutputs[output]
		require.True(t, ok, "generate.go 新增生成包 %s 未登记 orgAuthzGenPackages（served path 前缀的唯一事实源）；登记 output+构造点+mountPrefix", output)
	}
	for output := range tableOutputs {
		_, ok := directiveOutputs[output]
		require.True(t, ok, "orgAuthzGenPackages 里的 %s 没有对应 directive（表过期）", output)
	}

	// ② tag → 生成包唯一性（从 directive 文本重建）：每个 tag 恰进一个包。
	tagPackages := map[string][]string{}
	allTags := map[string]bool{}
	for _, op := range ops {
		allTags[op.tag] = true
	}
	for _, d := range directives {
		for tag := range allTags {
			if d.includes(tag) {
				tagPackages[tag] = append(tagPackages[tag], d.output)
			}
		}
	}
	for tag := range allTags {
		require.Len(t, tagPackages[tag], 1,
			"tag %q 必须恰被一个生成包承接（重复 = 同一路由两个鉴权模型；为空 = 端点不会被注册）: %v", tag, tagPackages[tag])
	}

	// ③ 边界 tag 的 directive 形态：org 包只装 org；user 包只装 user；admin 包显式
	//    排除 org（正向 include 与补集 exclude 两种选择机制都要被钉住）。
	orgDirective := directiveOutputs["org/api.gen.go"]
	require.Equal(t, []string{"org"}, orgDirective.includeTags,
		"org 生成包必须 `-include-tags org` 且只装 org（多装 = 别的 tag 的端点也套上 owner 门/或反之）")
	require.Empty(t, orgDirective.excludeTags, "org 生成包不应同时用 -exclude-tags（选择机制唯一）")
	userDirective := directiveOutputs["user/api.gen.go"]
	require.Equal(t, []string{"user"}, userDirective.includeTags,
		"user 生成包必须 `-include-tags user`（/api/user/me/* 本人面靠它进 user 包）")
	adminDirective := directiveOutputs["api.gen.go"]
	require.Contains(t, adminDirective.excludeTags, "org",
		"admin 生成包必须 `-exclude-tags …,org`（漏了 ⇒ org 端点被生成进管理面包）")
	require.NotContains(t, adminDirective.excludeTags, "organizations",
		"admin 生成包必须承接 organizations tag（管理面组织 CRUD；排掉会让该 tag 没有承接包）")

	// ④ 构造点 ↔ mountPrefix 一致：served path 的前缀不是抄来的，是构造点的 BaseURL。
	for _, p := range orgAuthzGenPackages {
		ctor := filepath.Join("..", "handler", filepath.FromSlash(p.ctor))
		raw, err := os.ReadFile(ctor)
		require.NoError(t, err, "生成包 %s 的构造点缺失：%s", p.output, p.ctor)
		ctorSrc := string(raw)
		if p.mountPrefix == "" {
			require.NotContains(t, ctorSrc, "BaseURL:",
				"生成包 %s 登记 mountPrefix=\"\"，但构造点 %s 出现了 BaseURL: 字面量（spec 绝对路径 + BaseURL 会让 served path 翻倍）", p.output, p.ctor)
			continue
		}
		require.Contains(t, ctorSrc, `BaseURL: "`+p.mountPrefix+`"`,
			"生成包 %s 的 mountPrefix 必须与构造点 %s 的 BaseURL 字面量一致", p.output, p.ctor)
	}

	// ⑤ 路径前缀规则（不硬编码端点清单，P5 新端点自动纳入）。
	const (
		orgRoot      = "/api/user/org"            // owner-only 整组门（RequireIdentity → RequireOrgOwner）
		meRoot       = "/api/user/me"             // 本人面：JWT-only（不得进 owner 门，也不得混进 org tag）
		adminOrgRoot = "/api/admin/organizations" // 管理面组织 CRUD（adminAuth）
	)
	var orgOps, meOps, adminOrgOps int
	for _, op := range ops {
		var pkg orgAuthzGenPackage
		for _, p := range orgAuthzGenPackages {
			if p.output == tagPackages[op.tag][0] {
				pkg = p
				break
			}
		}
		require.NotEmpty(t, pkg.output, "tag %q 没有映射到任何生成包（tagPackages 推导失败）", op.tag)
		// spec path 形态与 BaseURL 形态必须互斥：绝对 spec 路径只能配无 BaseURL 的包，
		// 相对 spec 路径只能配挂载前缀包（否则 served path 与契约路径不一致）。
		if strings.HasPrefix(op.path, "/api/") {
			require.Empty(t, pkg.mountPrefix,
				"%s %s 是绝对 spec 路径，但 tag %q 的生成包 %s 带 mountPrefix %q（served path 会翻倍）",
				op.method, op.path, op.tag, pkg.output, pkg.mountPrefix)
		} else {
			require.NotEmpty(t, pkg.mountPrefix,
				"%s %s 是相对 spec 路径，但 tag %q 的生成包 %s 无 BaseURL（相对路径不可能被挂到 /api/… 下）",
				op.method, op.path, op.tag, pkg.output)
		}
		served := pkg.mountPrefix + op.path

		if orgAuthzUnder(served, orgRoot) {
			orgOps++
			require.Equal(t, "org", op.tag,
				"%s %s 落在 owner 面前缀 %s 下，tag 必须恰为 org（tag=user 会被 JWT-only 的 user handler 接住 = 任何登录用户可访问 owner 数据）",
				op.method, op.path, orgRoot)
			require.Equal(t, "org/api.gen.go", pkg.output,
				"owner 面 op 必须只生成进 org 包（整组 RequireOrgOwner）：%s %s → %s", op.method, op.path, pkg.output)
		}
		if op.tag == "org" {
			require.True(t, orgAuthzUnder(served, orgRoot),
				"tag=org 的 op %s %s（served %s）不在 owner 面前缀 %s 下——org 包只有 owner 门，挂到别处会静默 404 或越权", op.method, op.path, served, orgRoot)
		}
		if orgAuthzUnder(served, meRoot) {
			meOps++
			require.Equal(t, "user", op.tag,
				"%s %s 是本人面（%s），tag 必须恰为 user（不得套 owner 门：成员/非成员都要能读自己的行）", op.method, op.path, meRoot)
			require.Equal(t, "user/api.gen.go", pkg.output,
				"本人面 op 必须生成进 user 包：%s %s → %s", op.method, op.path, pkg.output)
		}
		if orgAuthzUnder(served, adminOrgRoot) {
			adminOrgOps++
			require.Equal(t, "organizations", op.tag,
				"%s %s 落在管理面组织前缀 %s 下，tag 必须恰为 organizations（adminAuth；tag 错 = 鉴权模型错）",
				op.method, op.path, adminOrgRoot)
			require.Equal(t, "api.gen.go", pkg.output,
				"管理面组织 op 必须生成进 admin 包：%s %s → %s", op.method, op.path, pkg.output)
		}
		if op.tag == "organizations" {
			require.True(t, orgAuthzUnder(served, adminOrgRoot),
				"tag=organizations 的 op %s %s（served %s）不在 %s 下：管理面相对路径 + admin BaseURL 才是它唯一形态",
				op.method, op.path, served, adminOrgRoot)
		}
	}
	// 正向证据：三个边界前缀都必须真的被覆盖（否则前缀规则可能因解析器读空而「全绿」）。
	require.NotZero(t, orgOps, "owner 面（%s）一个 op 都没覆盖到——openapi 解析或前缀规则坏了", orgRoot)
	require.NotZero(t, meOps, "本人面（%s）一个 op 都没覆盖到", meRoot)
	require.NotZero(t, adminOrgOps, "管理面组织（%s）一个 op 都没覆盖到", adminOrgRoot)

	// ⑥ 生成物对拍：每个包实际注册集 == 该包 tag 集推导出的 op 集。
	//    （tag 误标 + 重生成 ⇒ 归包错；漏注册/多注册 ⇒ 两侧不等。这条同时证明
	//    「owner 面路径只出现在 org 生成包」。）
	for _, p := range orgAuthzGenPackages {
		got := orgAuthzParseRegistrations(t, p.output, p.mountPrefix)
		want := orgAuthzWantedRegistrations(ops, p.output, p.mountPrefix, directives)
		require.Equal(t, want, got,
			"%s 的注册路由集必须 == openapi tag 集推导出的 op 集（挂载前缀 %q）", p.output, p.mountPrefix)
	}
}
