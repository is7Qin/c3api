// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// 组织对账（P5）的**内部门禁**：
//
//   - `TestOrgReportSQLKeepsOrgPayerFilter`：对账 SQL **形状**门——只读钱包行 + 资金
//     流水，**绝不**读 usage_logs（30d 日分区会被 retention DROP ⇒ Σcost 从结构上不
//     可对）。为什么不能只靠行为断言：对账若偷偷 `SUM(usage_logs.cost)`，在小窗口/未
//     DROP 的库上结果可能一样，只有 SQL 文本能钉住口径。
//   - `TestOrgReportQueriesCarryPerQueryTimeout`：报表查询走**查询级** deadline（不是
//     全局 statement_timeout：那会杀掉 admin 面 ScanStats 大窗口聚合）。
//
// P5 r2 起**用量报表不再有对 usage_logs 的现聚合**：组织/分组/模型/key 用量读聚合桶
// （`stat_org_query_repo.go`），其 EXPLAIN/分区裁剪门禁在
// `pg_stats_org_buckets_internal_test.go`（真库），K15 的 AST 门也在那里。

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestOrgReportSQLKeepsOrgPayerFilter 报表 SQL 的**形状**门。
func TestOrgReportSQLKeepsOrgPayerFilter(t *testing.T) {
	// 对账的三条硬约束：只读钱包行 + 资金流水，**绝不**读 usage_logs（30d 分区会被
	// DROP）；kind 三面聚合在 Go 侧由 domain 常量判定（SQL 里不抄词表）。
	recon := strings.Join(strings.Fields(orgReconciliationSQL), " ")
	require.Contains(t, recon, "org_wallets")
	require.Contains(t, recon, "org_balance_logs")
	require.NotContains(t, recon, "usage_logs",
		"对账绝不依赖 usage_logs：30 天前的分区会被 retention DROP，Σcost 从结构上不可对")
	require.Contains(t, recon, "l.kind", "流水必须按 kind 分组，三面归属由 domain 词表判定")
}

// TestOrgReportQueriesCarryPerQueryTimeout 报表查询走**查询级** deadline（不是全局
// statement_timeout：那会杀掉 admin 面 ScanStats 大窗口聚合）。
func TestOrgReportQueriesCarryPerQueryTimeout(t *testing.T) {
	require.Positive(t, int64(orgReportQueryTimeout), "报表查询级超时必须为正")
	require.LessOrEqual(t, orgReportQueryTimeout, 30*time.Second,
		"报表查询级超时不得退化成「比连接池寿命还长」的假超时")
	// 形态门：每条报表查询都在方法内包 context.WithTimeout（源码事实，不执行）。
	// 对账 1 条（org_reports_repo.go）+ 用量桶读 3 条（stat_org_query_repo.go）。
	recon := readRepoSourceFile(t, "org_reports_repo.go")
	require.Equal(t, 1, strings.Count(recon, "context.WithTimeout(ctx, orgReportQueryTimeout)"),
		"对账查询一处 deadline（GetOrgWalletFacts）")
	buckets := readRepoSourceFile(t, "stat_org_query_repo.go")
	require.Equal(t, 3, strings.Count(buckets, "context.WithTimeout(ctx, orgReportQueryTimeout)"),
		"三条用量桶读各一处 deadline：OrgUsageByDayAndModel / OrgUsageByGroup / UserKeyUsageByDayAndKey")
}

// readRepoSourceFile 读本包源文件（形态门的文本事实来源）。
func readRepoSourceFile(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(name)
	require.NoError(t, err, "读 %s", name)
	return string(raw)
}
