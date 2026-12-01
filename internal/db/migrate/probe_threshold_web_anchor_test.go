// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// probe_threshold_web_anchor_test.go 是「降智阈值三个数字」的**跨语言锚**（P6 评审
// A-M4，复审 B-N1 决定把它放在 Go 侧）。
//
// 1 / 3 / 100 在仓库里是三份数字：`domain.ProbeDefault/MaxDegradedThreshold`、0010 的
// 列 `DEFAULT` + 双向 CHECK、前端 `web/src/lib/probe-rule-grid.ts` 的表单常量。前两份由
// `TestProbeThresholdDefaults`（repository 侧）互锚；前端那一份此前只靠「常量等于字面量」
// 自证 ⇒ 把 0010 改成 `DEFAULT 5` 或 `BETWEEN 2 AND 50`，表单会静默放行 / 误拦。
//
// **为什么锚在 Go 侧而不是 web 侧**（B-N1，阻断过镜像构建）：`Dockerfile` 的 web stage 是
// `COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml` → `pnpm install` →
// `COPY web/ .` → `pnpm build`，而 `pnpm build` 会跑 `node --test`——web-only 树里没有
// `internal/`，从 web 测试里读 0010 的 SQL 会 `ENOENT`，`docker build` 直接失败。Go stage
// 是 `COPY . .`（完整 checkout），因此只有这一侧能同时看见迁移与前端常量。
//
// 推论（别退回去）：**web 的测试不得读 `web/` 之外的文件**。前端侧的 `node --test` 只
// 允许钉 web 自己的源码形状；跨目录的锚一律放 Go 侧。
//
// 解析口径与 `TestProbeThresholdDefaults` **同源**（不引第二套 SQL 解析器）：仍把数字渲染
// 成 `DEFAULT %d` / `BETWEEN %d AND %d` 再 `require.Contains`。方向也反过来——拿**前端
// 常量**去要求 SQL 里出现同样的数字，所以任何一侧漂移都会红。
func TestProbeThresholdWebConstantsMatchMigration(t *testing.T) {
	web := readWebThresholdConstants(t)
	// 自锚：先确认这组常量本身自洽（下界 ≤ 缺省 ≤ 上界）。三个数字若被改成乱序/相同值，
	// 下面的包含断言可能刚好仍成立，而前端表单会变成「缺省值非法」。
	require.LessOrEqual(t, web.min, web.fallback,
		"前提：MIN_DEGRADED_THRESHOLD 不得大于缺省值（%+v）", web)
	require.LessOrEqual(t, web.fallback, web.max,
		"前提：缺省值不得大于 MAX_DEGRADED_THRESHOLD（%+v）", web)

	up, err := os.ReadFile(filepath.Join("migrations", "0010_probe_rule_threshold.up.sql"))
	require.NoError(t, err, "0010 必须可读（它是阈值的库侧唯一事实）")
	src := string(up)

	// 用 `strings.Contains` + 显式文案而不是 require.Contains：后者失败时会把整份迁移
	// 原文（含注释）打进报告，真正的差异反而看不见。
	require.True(t, strings.Contains(src, fmt.Sprintf("DEFAULT %d", web.fallback)),
		"0010 的列 DEFAULT 必须等于前端 DEFAULT_DEGRADED_THRESHOLD（前端当前 %d）", web.fallback)
	// 下界不是「DEFAULT 那侧」的事：CHECK 的 BETWEEN 下限单独锚。
	require.True(t, strings.Contains(src, fmt.Sprintf("BETWEEN %d AND %d", web.min, web.max)),
		"0010 的双向 CHECK 必须是 BETWEEN %d AND %d（前端 MIN/MAX_DEGRADED_THRESHOLD）", web.min, web.max)
	require.True(t, strings.Contains(src, "kind = 'answer' AND degraded_threshold BETWEEN"),
		"前提：CHECK 的形态必须是 `kind = 'answer' AND degraded_threshold BETWEEN a AND b`（前端常量锚在上面那条）")
}

// webThresholdConstants 是前端表单侧的三个阈值常量（`web/src/lib/probe-rule-grid.ts`）。
type webThresholdConstants struct {
	fallback int // DEFAULT_DEGRADED_THRESHOLD
	min      int // MIN_DEGRADED_THRESHOLD
	max      int // MAX_DEGRADED_THRESHOLD
}

// webGridSourcePath 是前端阈值常量的唯一来源（相对本包目录）。
//
// 路径写成仓库相对的三级上跳：Go 测试的 CWD 恒是包目录，且 Go 侧（本地 / CI / Docker 的
// Go stage）永远是完整 checkout——这正是本锚放在这里而不是 web 侧的原因（B-N1）。
const webGridSourcePath = "../../../web/src/lib/probe-rule-grid.ts"

// readWebThresholdConstants 从 TS 源里抓三个 `export const <NAME> = <int>` 字面量。
//
// 抓不到就硬失败（**不许** skip / 容错成默认值）：常量改名或改成表达式都意味着这条锚失去
// 了观察点，那时门禁必须红，而不是变成一条恒真的用例。
func readWebThresholdConstants(t *testing.T) webThresholdConstants {
	t.Helper()
	body, err := os.ReadFile(webGridSourcePath)
	require.NoError(t, err, "读不到 %s（本锚要求完整 checkout：Docker 的 Go stage 是 COPY . .）", webGridSourcePath)
	src := string(body)
	return webThresholdConstants{
		fallback: webIntConst(t, src, "DEFAULT_DEGRADED_THRESHOLD"),
		min:      webIntConst(t, src, "MIN_DEGRADED_THRESHOLD"),
		max:      webIntConst(t, src, "MAX_DEGRADED_THRESHOLD"),
	}
}

// webIntConst 抓 `export const <name> = <digits>`（整行、行首无缩进）。
func webIntConst(t *testing.T, src, name string) int {
	t.Helper()
	re := regexp.MustCompile(`(?m)^export const ` + regexp.QuoteMeta(name) + ` = (\d+)\s*$`)
	match := re.FindStringSubmatch(src)
	require.NotNil(t, match,
		"web/src/lib/probe-rule-grid.ts 里找不到 `export const %s = <整数>`：常量改名/改成表达式就要同步本门禁", name)
	value, err := strconv.Atoi(match[1])
	require.NoError(t, err)
	return value
}
