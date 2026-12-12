// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

// org_limits_single_source_test.go 组织规模上限的**单一定义**门（P5 复验 P2 收尾）。
//
// 背景：`PUT group-assignments` 的 100 上限曾经有两份常量——service 的 `orgMaxGroups`
// 与 repository 的 `orgReportMaxGroupRows`（by-group 读面防御性 LIMIT 用）。两份都写死
// 100 时，改一处忘另一处就会让「写面允许 100 组但读面只回 120？」这类分叉静默发生。
// 收敛后的唯一事实源是 `domain.OrgMaxGroups`：service 写面校验与 repository 读面 LIMIT
// 都引用它。
//
// 本门做两件事：
//  1. 常量值 = 100（spec K16-④ 的上界公式 `活跃 (org,group) 组合 × 24 × 天数` 由它派生）；
//  2. 扫 production 代码（internal/pkg/cmd，跳过 `_test.go`）：定义形态
//     `OrgMaxGroups = <数>` / `orgMaxGroups = <数>` / `orgReportMaxGroupRows = <数>`
//     必须全仓**恰好 1 处**，且唯一那处就在本包（domain）。出现第二份定义 ⇒ 红。
//
// 为什么在 domain 包：常量住这里，门与常量同包最不容易腐化；跨目录扫描用仓库根相对
// 路径（与 repository 的统计面 AST 门同款做法）。

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// orgMaxGroupsDefRe 匹配「定义」形态（`const X = 100` 或块内 `X = 100`），不匹配引用
// （`domain.OrgMaxGroups` 出现在表达式/注释里不算定义）。
var orgMaxGroupsDefRe = regexp.MustCompile(`(?m)^\s*(?:const\s+)?(?:OrgMaxGroups|orgMaxGroups|orgReportMaxGroupRows)\s*(?:int\s*)?=\s*[0-9]+\s*$`)

// TestOrgMaxGroupsSingleSource 见文件头。
func TestOrgMaxGroupsSingleSource(t *testing.T) {
	require.Equal(t, 100, OrgMaxGroups,
		"组织授予规模上限 = 100（spec K16-④；PUT group-assignments 的结构性上限）")

	repoRoot := filepath.Join("..", "..")
	scanDirs := []string{"internal", "pkg", "cmd"}
	var (
		scanned int
		defs    []string
	)
	for _, dir := range scanDirs {
		root := filepath.Join(repoRoot, dir)
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				// 生成物与第三方代码不参与：ent 生成目录、node_modules 等。
				if name := d.Name(); name == "node_modules" || name == ".git" {
					return fs.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			scanned++
			if orgMaxGroupsDefRe.Match(raw) {
				rel, relErr := filepath.Rel(repoRoot, path)
				if relErr != nil {
					rel = path
				}
				defs = append(defs, filepath.ToSlash(rel))
			}
			return nil
		})
		require.NoError(t, err)
	}
	require.Positive(t, scanned, "扫描面为空（门禁不得是空话）")
	require.Len(t, defs, 1,
		"组织授予上限必须**只在一处定义**（domain.OrgMaxGroups）；发现定义：%v——service 写面校验与 repository 读面 LIMIT 必须引用同一常量，不得再各写一份 100", defs)
	require.Equal(t, "internal/domain/org.go", defs[0],
		"唯一事实源必须住 internal/domain/org.go（实际：%s）", defs[0])
}
