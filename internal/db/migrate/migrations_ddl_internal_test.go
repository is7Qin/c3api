// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

// 0003_attempt_logs 的「迁移文本 == 运行时事实源」锚。
//
// 为什么需要它：attempt_logs 是**分区父表**，被 migrateHookExcludesPartitioned
// 从 ent 生成的迁移里排除，而生成器（internal/db/migrate/gen）只认 0001 那三个
// 文件名——`gen -check` 对 0003 完全无感。也就是说：「改了运行时列定义忘了改
// 迁移」与「改了迁移忘了改运行时」这两类漂移，**没有任何生成器会报**。本文件就是
// 那个唯一的守卫，所以比较必须是逐字的（改一个列名的一个字符就必须红）。

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/db/migrate/catalog"
	"github.com/is7qin/c3api/internal/ent/usagelog"
	"github.com/is7qin/c3api/internal/repository"
)

// attemptLogMigrationVersion 0003 的版本号（错误信息里点名，便于定位）。
const attemptLogMigrationVersion int64 = 3

// attemptLogOrdinalAlter 0003 对 err_logs 的唯一改动（逐字：类型与可空性都算）。
//
// err_logs 的 0003 形状 = 0001 + 这条 ALTER：`errLogColumnDefs` 是 0001 的
// 生成器输入，**不得**把它加进去（那会让已冻结的 0001 漂移、账本 checksum 对
// 不上）。可空是语义的一部分：循环不可见的 err_logs 行（本地拒绝 / 已交付失败）
// 没有序号，强制造值就是编数据——所以这里钉 NULL，不是 NOT NULL。
const attemptLogOrdinalAlter = "ALTER TABLE err_logs ADD COLUMN attempt_ordinal smallint NULL"

// attemptLogUpSQL 取内嵌的 0003 up 文本（缺失即失败：文件被删/改名）。
func attemptLogUpSQL(t *testing.T) string {
	t.Helper()
	migrations, err := loadMigrations(migrationFS)
	require.NoError(t, err)
	for _, m := range migrations {
		if m.Version == attemptLogMigrationVersion {
			require.NotEmpty(t, m.UpSQL, "0003 的 up 文件不得为空")
			return m.UpSQL
		}
	}
	require.FailNow(t, "0003_attempt_logs.up.sql is missing from the embedded migrations")
	return ""
}

// TestAttemptLogMigrationMatchesRuntimeDDL 钉住 0003 的建表文本、索引文本与运行时
// 事实源逐字一致，且分区/序列绑定齐备。
//
// 比较前只抹掉 schema 限定符 `public.`：迁移文件全量限定（与 0001 同风格，防
// search_path 被改后建到别的 schema），而事实源（partitionedCreateDDL /
// attemptLogIndexDDLs）不带限定。这是**唯一**允许的差异——抹掉之后仍是逐字比较。
func TestAttemptLogMigrationMatchesRuntimeDDL(t *testing.T) {
	up := strings.ReplaceAll(attemptLogUpSQL(t), "public.", "")
	table := repository.MigrationAttemptLogDDLs()

	require.Equal(t, "attempt_logs", table.Name)
	require.True(t, table.Partitioned, "attempt_logs 是分区父表")
	require.Equal(t, "attempt_logs_id_seq", table.Sequence, "id 走专用序列（与 ensured 分区表同款）")

	require.Contains(t, up, table.Create, "建表文本必须与运行时事实源逐字一致（列名/类型/默认值/主键/分区键）")
	require.Len(t, table.Indexes, 2, "只允许 2 条索引：裸 (created_at) 已被评审砍掉（见 0003 文件头）")
	for _, idx := range table.Indexes {
		require.Contains(t, up, idx, "索引文本必须与运行时事实源逐字一致")
	}

	// 运行时建表走 IF NOT EXISTS / execDDLTolerateRace 形态，拼不出这两个语句，
	// 而它们决定分区与序列的生命周期 ⇒ 在迁移文本上单独钉。
	require.Contains(t, up, "CREATE SEQUENCE attempt_logs_id_seq")
	require.Contains(t, up, "ALTER SEQUENCE attempt_logs_id_seq OWNED BY attempt_logs.id",
		"序列必须 OWNED BY 表列：分区父表 DROP 时序列要跟着走")
	require.Contains(t, up, ") PARTITION BY RANGE (created_at)",
		"分区键 created_at 是保留清理 O(1) 的前提")

	// 反向守卫：被砍掉的第三条索引不得以任何形式回来。
	require.NotContains(t, strings.Join(table.Indexes, "\n"), "ON attempt_logs (created_at)",
		"裸 (created_at) 索引只增写放大、没有消费者")

	// 「不多不少」也在本文件的职责里：上面全是**包含**式断言（Contains），只能发现
	// "事实源要的东西迁移里没有"；下面这组反向计数发现"迁移里多出来东西"——多一条
	// CREATE TABLE / 多一条索引 / 悄悄加个 DROP，历史锚都会全绿。
	require.Equal(t, 1, strings.Count(up, "CREATE TABLE attempt_logs ("),
		"0003 只能建一次 attempt_logs（重复建表 = 迁移在第二个库里就崩）")
	require.Equal(t, 2, strings.Count(up, "CREATE INDEX attemptlog_"),
		"0003 只能有 2 条 attempt_logs 索引（第三条已被评审砍掉）")
	require.NotContains(t, up, "ON attempt_logs (created_at)",
		"裸 (created_at) 索引不得以任何形式回来")
	require.NotContains(t, up, "DROP",
		"up 迁移只允许加对象：出现 DROP 意味着一次向前迁移在删数据")
}

// TestAttemptLogMigrationAddsErrLogOrdinal 钉住 0003 对 err_logs 的唯一改动：
// 逐字 ALTER 文本（列名 + smallint + NULL）。
//
// 「err_logs 的当前形状」是 0001 ∪ 0003 ∪ 0026 的并集，而不是某个 Go 常量——
// 常量若跟着加列，0001 的 checksum 就会漂移。列真的存在且可空由 PG 用例
// （attemptlog_repo_pg_test）钉。
func TestAttemptLogMigrationAddsErrLogOrdinal(t *testing.T) {
	up := strings.ReplaceAll(attemptLogUpSQL(t), "public.", "")
	require.Contains(t, up, attemptLogOrdinalAlter,
		"err_logs.attempt_ordinal 的类型/可空性属于契约：smallint NULL（循环不可见的行没有序号）")
	// 0003 只加这一列：不得顺手给 err_logs 造索引或改别的列（那是另一个迁移）。
	require.NotContains(t, up, "ON err_logs", "0003 不给 err_logs 加索引")
}

// TestErrLogAttemptOrdinalDDLMatchesMigration 自举路径（EnsureErrLogPartitioned）
// 补的那条 ALTER 必须与 0003 的迁移语句同源——否则「跑过迁移的库」与「从零自举
// 的库」在 err_logs 上会有两种形状，而写入面（Set attempt_ordinal）只认后者。
//
// 唯一允许的差异是自举侧的 IF NOT EXISTS 幂等修饰（bootstrap 会被重复调用）。
func TestErrLogAttemptOrdinalDDLMatchesMigration(t *testing.T) {
	up := strings.ReplaceAll(attemptLogUpSQL(t), "public.", "")
	bootstrap := repository.ErrLogAttemptOrdinalAlter()
	require.Contains(t, bootstrap, "IF NOT EXISTS", "自举语句必须幂等（bootstrap 会被重复调用）")
	require.Contains(t, up, strings.Replace(bootstrap, " IF NOT EXISTS", "", 1),
		"自举 ALTER 与 0003 的迁移语句必须同源（除 IF NOT EXISTS 修饰）")
	require.Equal(t, attemptLogOrdinalAlter, strings.Replace(bootstrap, " IF NOT EXISTS", "", 1),
		"两条路径的列名/类型/可空性必须逐字一致")
}

// attemptLogDownSQL 取内嵌的 0003 down 文本（缺失即失败：down.sql 被删了脚本
// 会「看起来」回滚成功，实际什么都没做）。
func attemptLogDownSQL(t *testing.T) string {
	t.Helper()
	migrations, err := loadMigrations(migrationFS)
	require.NoError(t, err)
	for _, m := range migrations {
		if m.Version == attemptLogMigrationVersion {
			require.NotEmpty(t, m.DownSQL, "0003 的 down 文件不得为空/缺失")
			return m.DownSQL
		}
	}
	require.FailNow(t, "0003_attempt_logs.down.sql is missing from the embedded migrations")
	return ""
}

// sqlStatements 把迁移文本切成**语句序列**（跳过注释与空行，按分号收句）。
// 用它冻结 down.sql 比按行比对稳：加一行注释不会红，多加/少加/改一条语句必红。
func sqlStatements(t *testing.T, sql string) []string {
	t.Helper()
	var out []string
	var cur []string
	for line := range strings.SplitSeq(sql, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "--") {
			continue
		}
		cur = append(cur, trimmed)
		if strings.HasSuffix(trimmed, ";") {
			out = append(out, strings.Join(cur, " "))
			cur = nil
		}
	}
	require.Empty(t, cur, "迁移文本有未以分号结束的语句")
	return out
}

// TestAttemptLogDownSQLDropsWhatUpCreates 0003 的回滚面：down.sql 的语句集合与
// 顺序逐条冻结（建了什么都得拆干净，且**只**拆这些）。
//
// 为什么要占位符+顺序两条一起断言：漏一条 ⇒ 回滚后残留对象（再 up 会撞名）；
// 多一条 ⇒ 回滚在别人的表上动手。评审的变异是「删掉 down.sql 仍全绿」——本用例
// 先随包装载文本（缺失即 FailNow），再比语句序列。
func TestAttemptLogDownSQLDropsWhatUpCreates(t *testing.T) {
	down := strings.ReplaceAll(attemptLogDownSQL(t), "public.", "")
	require.Equal(t, []string{
		"SET search_path = public;",
		"DROP TABLE IF EXISTS attempt_logs;",
		"DROP SEQUENCE IF EXISTS attempt_logs_id_seq;",
		"ALTER TABLE err_logs DROP COLUMN IF EXISTS attempt_ordinal;",
	}, sqlStatements(t, down),
		"down.sql 只允许拆 0003 建的两个对象 + 那一列，且顺序固定（先表、后序列、再列）")

	// 顺序语义：表先走（序列靠 OWNED BY 级联），列最后。
	joined := strings.Join(sqlStatements(t, down), "\n")
	require.Less(t, strings.Index(joined, "DROP TABLE IF EXISTS attempt_logs"),
		strings.Index(joined, "DROP SEQUENCE IF EXISTS attempt_logs_id_seq"),
		"表必须在序列之前 DROP（序列随表级联，倒过来会留下孤儿序列）")
	require.Less(t, strings.Index(joined, "DROP SEQUENCE IF EXISTS attempt_logs_id_seq"),
		strings.Index(joined, "ALTER TABLE err_logs DROP COLUMN IF EXISTS attempt_ordinal"),
		"列最后拆（err_logs 是 0001 的对象，必须最后动）")
}

// —— 0014/0015（cache-TTL 分价的 schema 面；spec 2026-12-01-cache-ttl-billing R5.4）——

// cacheTTLMigrationVersions 两条迁移的版本号（错误信息里点名，便于定位）。
// 原编号 12/13 与远端已发布的 0012_probe_rule_labels / 0013_probe_threshold_contract
// 撞车 ⇒ 合并时重编号为 14/15（内容不变）。
const (
	priceCacheTTLMigrationVersion    int64 = 14
	usageLogCacheTTLMigrationVersion int64 = 15
	// usageLogPayerMigrationVersion 0018（usage_logs 付款主体两列，P2）。
	usageLogPayerMigrationVersion int64 = 18
	// orgFundsMigrationVersion 0019（组织资金面：org_wallets / org_balance_logs /
	// org_members 四列 / 组织车道部分索引；P3）。
	orgFundsMigrationVersion int64 = 19
	// orgReportsMigrationVersion 0021（组织报表：usage_org_group_hourly 表 + 两张
	// org 表的普通 (org_id) 索引；P5）。**抬水位到 21**：报表端点读该表，
	// raw SQL 面无 ent 自动迁移兜底 ⇒ head<21 的库上就是 42P01。
	orgReportsMigrationVersion int64 = 21
	// walletActiveGrantMigrationVersion 0022（钱包「可花」判据的 temp_balances 未过期
	// 正额部分索引；spec wallet-spendable）。**纯 expand、不抬水位**（RequiredVersion
	// 仍 21——索引只是查询性能结构，缺了不报错）；DBHead 前进到 22。
	walletActiveGrantMigrationVersion int64 = 22
	// subscriptionCoreMigrationVersion 0023（订阅制地基：四张 raw SQL 表 + orders 的
	// kind/subscription_id/cycle_index/segment 四列；spec subscription-schema D1）。
	// **抬水位到 23**：D2 起请求路径真的读写这四表/四列，raw SQL 面无 ent 自动迁移
	// 兜底 ⇒ head<23 的库上就是 42P01/42703。
	subscriptionCoreMigrationVersion int64 = 23
	// subscriptionContractMigrationVersion 0024（契约步：temp_balances → users 外键改
	// ON DELETE CASCADE + orders 的两条部分唯一 + 一条同槽部分索引；spec
	// subscription-contract）。**不抬水位**（RequiredVersion 仍 23：只收紧约束、
	// 不加表/列）；DBContract 从 13 前进到 24。
	subscriptionContractMigrationVersion int64 = 24
)

// usageLogAddColumnsMigrations 是「给分区父表 usage_logs ADD COLUMN」的全部迁移
// （按版本序，**唯一清单**）：0015 的 1h 缓存写两列、0018 的付款主体两列。
//
// 它泛化掉原来只认 0015 的单点判据（spec 2026-12-12 §4.6-7）：usage_logs 的
// 「当前形状 = 0001 + 这些迁移的 ADD COLUMN 并集」这条事实以后每阶段只改本清单，
// 判据形状不再随每次加列重写（P3/P4 再加列时零改动）。注意它**不登记**
// postBaselineUpFiles / PostBaselineColumns——那是 baseline 表加列的机制，而
// usage_logs 是分区父表（0003/0015 判例）。
var usageLogAddColumnsMigrations = []int64{usageLogCacheTTLMigrationVersion, usageLogPayerMigrationVersion}

// migrationBody 取内嵌迁移的 up/down 正文（缺失即失败：文件被删/改名）。
func migrationBody(t *testing.T, version int64, up bool) string {
	t.Helper()
	migrations, err := loadMigrations(migrationFS)
	require.NoError(t, err)
	for _, m := range migrations {
		if m.Version != version {
			continue
		}
		if up {
			require.NotEmpty(t, m.UpSQL, "%04d 的 up 文件不得为空", version)
			return m.UpSQL
		}
		require.NotEmpty(t, m.DownSQL, "%04d 的 down 文件不得为空/缺失（down 是回滚的唯一依据）", version)
		return m.DownSQL
	}
	require.FailNow(t, fmt.Sprintf("%04d 的迁移不在内嵌迁移集里（文件被删/改名）", version))
	return ""
}

// requireRollbackMarker 钉住 down 文件**第一条 SQL 之前**的头部含真实
// `-- ROLLBACK DROPS:` 行：runner.rollbackSummary 只从 down 文本抽这一行给
// `-migrate down` 打印「刚刚丢了什么」；缺 marker 时输出只剩裸版本号，运维看不到代价
// （见 runner.go 的 rollbackSummary）。
func requireRollbackMarker(t *testing.T, down string, mentions ...string) {
	t.Helper()
	header := down
	if idx := strings.Index(down, "SET search_path"); idx >= 0 {
		header = down[:idx]
	}
	markerAt := -1
	for i, line := range strings.Split(header, "\n") {
		if strings.Contains(line, "-- ROLLBACK DROPS:") {
			markerAt = i
			break
		}
	}
	require.GreaterOrEqual(t, markerAt, 0, "down 文件头必须含真实的 `-- ROLLBACK DROPS:` marker")
	require.Less(t, markerAt, 3, "marker 必须在文件头第一段（同 0004/0010 的既有时序）")
	for _, mention := range mentions {
		require.Contains(t, header, mention, "marker 必须点名会丢的对象")
	}
}

// Test0014UpDownSQLPinned 钉住 0014（price_entries.cache_write_1h_per_m）的形状：
// 表/列/类型/可空性逐字（扩展语义：只加可空 bigint，NULL = 未发布 1h 价）与 down
// 语句集合（只拆 up 建的那一列）。
func Test0014UpDownSQLPinned(t *testing.T) {
	up := migrationBody(t, priceCacheTTLMigrationVersion, true)
	require.Equal(t, []string{
		"SET search_path = public;",
		"ALTER TABLE public.price_entries ADD COLUMN cache_write_1h_per_m bigint NULL;",
	}, sqlStatements(t, up),
		"0014 只给 baseline 表 price_entries 加一列可空 bigint（类型/可空性/默认值都在语句里）")
	for _, stmt := range sqlStatements(t, up) {
		if strings.HasPrefix(stmt, "SET ") {
			continue
		}
		require.Contains(t, stmt, "ALTER TABLE public.price_entries ",
			"0014 只允许动 price_entries（别的表属于别的迁移）")
	}

	down := migrationBody(t, priceCacheTTLMigrationVersion, false)
	require.Equal(t, []string{
		"SET search_path = public;",
		"ALTER TABLE public.price_entries DROP COLUMN IF EXISTS cache_write_1h_per_m;",
	}, sqlStatements(t, down), "down 只拆 up 建的那一列（IF EXISTS 幂等）")
	requireRollbackMarker(t, down, "price_entries", "1h")
}

// Test0015UpDownSQLPinned 钉住 0015（usage_logs 两列 1h 缓存写事实）的形状：
// token 列 `bigint NOT NULL DEFAULT 0`（历史行/无 1h 用量 = 0）、价快照列可空 bigint
// （NULL = 无 1h 用量或未发布 1h 价），以及 down 的两条 DROP（逆序、IF EXISTS）。
func Test0015UpDownSQLPinned(t *testing.T) {
	up := migrationBody(t, usageLogCacheTTLMigrationVersion, true)
	require.Equal(t, []string{
		"SET search_path = public;",
		"ALTER TABLE public.usage_logs ADD COLUMN cache_creation_1h_tokens bigint NOT NULL DEFAULT 0;",
		"ALTER TABLE public.usage_logs ADD COLUMN price_cache_creation_1h_millis bigint NULL;",
	}, sqlStatements(t, up),
		"0015 的两列：token 列 NOT NULL DEFAULT 0、价快照列可空 bigint；顺序即 up 顺序")
	for _, stmt := range sqlStatements(t, up) {
		if strings.HasPrefix(stmt, "SET ") {
			continue
		}
		require.Contains(t, stmt, "ALTER TABLE public.usage_logs ",
			"0015 只允许动 usage_logs（分区父表，ALTER 自动传播到全部分区）")
	}

	down := migrationBody(t, usageLogCacheTTLMigrationVersion, false)
	require.Equal(t, []string{
		"SET search_path = public;",
		"ALTER TABLE public.usage_logs DROP COLUMN IF EXISTS price_cache_creation_1h_millis;",
		"ALTER TABLE public.usage_logs DROP COLUMN IF EXISTS cache_creation_1h_tokens;",
	}, sqlStatements(t, down),
		"down 按 up 的逆序拆两列（IF EXISTS 幂等）；父表 DROP COLUMN 自动传播到全部分区")
	requireRollbackMarker(t, down, "usage_logs", "1h")
}

// Test0018UpDownSQLPinned 钉住 0018（usage_logs 付款主体契约）的形状：
// 两列可空（NULL 成对语义的一部分）、一条合并的 CHECK 且**必须 NOT VALID**
// （VALIDATE 属 0018——同事务 VALIDATE 会把 ACCESS EXCLUSIVE 持到 commit），
// down 只拆 up 建的两列。
func Test0018UpDownSQLPinned(t *testing.T) {
	up := migrationBody(t, usageLogPayerMigrationVersion, true)
	require.Equal(t, []string{
		"SET search_path = public;",
		"ALTER TABLE public.usage_logs ADD COLUMN payer_kind character varying(8) NULL;",
		"ALTER TABLE public.usage_logs ADD COLUMN payer_id bigint NULL;",
		"ALTER TABLE public.usage_logs ADD CONSTRAINT usage_logs_payer_check CHECK ( (payer_kind IS NULL) = (payer_id IS NULL) AND (payer_kind IS NULL OR payer_kind = 'org') AND (payer_id IS NULL OR payer_id > 0)) NOT VALID;",
	}, sqlStatements(t, up),
		"0018 = 两列可空 + 一条合并 CHECK（成对/值域/正 id 三者合一）+ NOT VALID")

	// 值域收死：'org' 是唯一非 NULL kind（第三个值会让行在两条用户车道上永久滞留）。
	require.Contains(t, up, "payer_kind = 'org'", "payer_kind 值域必须只有 'org'（K2 冻结）")
	// 判据只看 SQL 本体（剥行注释）：文件头解释「为什么 NOT VALID」时天然会提到
	// VALIDATE CONSTRAINT 这个词。
	upSQL := commentLineRE.ReplaceAllString(up, "")
	require.Contains(t, upSQL, "NOT VALID",
		"CHECK 只允许 NOT VALID：VALIDATE 属 0018（独立事务、只持 ShareUpdateExclusive）")
	require.NotContains(t, upSQL, "VALIDATE CONSTRAINT",
		"0018 绝不 VALIDATE——ADD COLUMN 已持 ACCESS EXCLUSIVE，同事务校验让三次全表扫描全在锁内")

	// 两列互不牵连：up 只允许动 usage_logs（分区父表），且只加列/加约束。
	for _, stmt := range sqlStatements(t, up) {
		if strings.HasPrefix(stmt, "SET ") {
			continue
		}
		require.Contains(t, stmt, "ALTER TABLE public.usage_logs ",
			"0018 只允许动 usage_logs（别的表属于别的迁移）")
		require.NotContains(t, stmt, "CREATE INDEX",
			"不建索引：P2 该两列无消费者，组织车道部分索引属 P3")
	}

	down := migrationBody(t, usageLogPayerMigrationVersion, false)
	require.Equal(t, []string{
		"SET search_path = public;",
		"ALTER TABLE public.usage_logs DROP COLUMN IF EXISTS payer_id;",
		"ALTER TABLE public.usage_logs DROP COLUMN IF EXISTS payer_kind;",
	}, sqlStatements(t, down),
		"down 按 up 的逆序拆两列（IF EXISTS 幂等）；约束随列自动消失")
	requireRollbackMarker(t, down, "usage_logs", "payer")
}

// Test0019UpDownSQLPinned 钉住 0019（组织资金面）的形状与**语句顺序**：
//   - 第一条语句必须是 `ALTER TABLE public.usage_logs VALIDATE CONSTRAINT
//     usage_logs_payer_check`（锁语义：VALIDATE 只持 ShareUpdateExclusive；一旦排在
//     任何已持强锁的 DDL 之后，事务内锁升级会把它拖到 COMMIT）；
//   - 0018 只对 usage_logs 做 VALIDATE + 建一个部分索引，**不得**再取 AccessExclusive
//     （不 ADD COLUMN、不 ADD CONSTRAINT）；
//   - 两表/四列/索引全部落地，且 `down` 里**不得**出现 VALIDATE（PG 没有 un-validate，
//     回滚刻意不改校验状态，见 down 文件头）。
func Test0019UpDownSQLPinned(t *testing.T) {
	up := migrationBody(t, orgFundsMigrationVersion, true)
	stmts := sqlStatements(t, up)
	require.NotEmpty(t, stmts)
	// 剥掉 SET search_path 之后的第一条语句必须是 VALIDATE。
	var first string
	for _, stmt := range stmts {
		if strings.HasPrefix(stmt, "SET ") {
			continue
		}
		first = stmt
		break
	}
	require.Contains(t, first, "ALTER TABLE public.usage_logs VALIDATE CONSTRAINT usage_logs_payer_check",
		"0018 的第一条 DDL 必须是 VALIDATE CONSTRAINT（锁语义；见迁移文件头）")

	// 0018 对 usage_logs 只允许 VALIDATE（不夺 AccessExclusive）。
	var alterUsageLogs int
	for _, stmt := range stmts {
		if strings.Contains(stmt, "CREATE INDEX") {
			continue // 部分索引不是 ALTER（锁等级不同：ShareLock，不夺 AccessExclusive）
		}
		if !strings.Contains(stmt, "ALTER TABLE public.usage_logs") {
			continue
		}
		alterUsageLogs++
		require.Contains(t, stmt, "VALIDATE CONSTRAINT",
			"0018 对 usage_logs 只做 VALIDATE：不得 ADD COLUMN/ADD CONSTRAINT（那会重新夺 AccessExclusive）")
	}
	require.Equal(t, 1, alterUsageLogs, "0018 对 usage_logs 恰一条 ALTER（VALIDATE）")

	// 结构落地（逐项断言而不是只数一次：拼错一个表名/列名，raw SQL 面要到运行期才 42P01/42703）。
	for _, frag := range []string{
		"CREATE TABLE public.org_wallets",
		"CREATE TABLE public.org_balance_logs",
		"CONSTRAINT org_wallets_balance_nonneg CHECK (balance >= 0)",
		"CONSTRAINT org_wallets_receivables_nonneg CHECK (receivables >= 0)",
		"CREATE UNIQUE INDEX org_balance_logs_request_key",
		"spend_limit_millis bigint NOT NULL DEFAULT 0",
		"spend_used_millis bigint NOT NULL DEFAULT 0",
		"use_org_balance boolean NOT NULL DEFAULT false",
		"fallback_personal boolean NOT NULL DEFAULT false",
		"INSERT INTO public.org_wallets (org_id) SELECT id FROM public.organizations ON CONFLICT DO NOTHING",
		"CREATE INDEX IF NOT EXISTS usagelog_org_unbilled_id ON public.usage_logs (id)",
		"WHERE NOT billed AND payer_kind = 'org'",
	} {
		require.Contains(t, up, frag, "0018 必须包含：%s", frag)
	}

	down := migrationBody(t, orgFundsMigrationVersion, false)
	require.NotContains(t, commentLineRE.ReplaceAllString(down, ""), "VALIDATE",
		"down 不得出现 VALIDATE：PG 没有 un-validate，回滚刻意保留 convalidated=true")
	downStmts := sqlStatements(t, down)
	var dropIdx, dropCols, dropTables int
	for _, stmt := range downStmts {
		switch {
		case strings.HasPrefix(stmt, "DROP INDEX"):
			dropIdx++
		case strings.HasPrefix(stmt, "ALTER TABLE public.org_members DROP COLUMN"):
			dropCols++
		case strings.HasPrefix(stmt, "DROP TABLE"):
			dropTables++
		}
	}
	require.Equal(t, 1, dropIdx, "down 必须删组织车道部分索引")
	require.Equal(t, 4, dropCols, "down 必须删成员四个资金列（逆序）")
	require.Equal(t, 2, dropTables, "down 必须删两表（逆序：先 org_balance_logs 后 org_wallets）")
	requireRollbackMarker(t, down, "org_wallets", "VALIDATE")
}

// TestUsageLogOrgIndexMatchesBootstrap 组织车道部分索引的「迁移 ↔ 自举」同源锚
// （与 0015 列锚同构，spec §11 显式要求的门）：迁移文本与
// repository.usageLogExpandIndexDDLs 必须逐字同源，唯一允许的差异是
// `public.` 限定与 `IF NOT EXISTS` 幂等修饰。
//
// 为什么必须单独一条：`usageLogIndexDDLs` 是**冻结 0001 的生成器输入**，P3 的新索引
// 只能走 `usageLogExpandIndexDDLs`（在补列之后执行）；两条清单一旦漂移，自举库
// （测试夹具/legacy 生成器）与迁移库就会在「组织车道有没有索引」上分叉——那是
// 查询计划退化，不是报错，没人会注意到。
func TestUsageLogOrgIndexMatchesBootstrap(t *testing.T) {
	up := migrationBody(t, orgFundsMigrationVersion, true)
	var fromMigration string
	for _, stmt := range sqlStatements(t, up) {
		if strings.Contains(stmt, "usagelog_org_unbilled_id") {
			fromMigration = stmt
			break
		}
	}
	require.NotEmpty(t, fromMigration, "0018 必须建组织车道部分索引")

	bootstrap := repository.UsageLogExpandIndexDDLs()
	require.Len(t, bootstrap, 1, "组织车道是 usageLogExpandIndexDDLs 的唯一条目（P3）")
	got := bootstrap[0]
	require.Contains(t, got, "IF NOT EXISTS", "自举语句必须幂等（bootstrap 会被重复调用）")
	require.NotContains(t, got, "public.", "自举语句与 errLogAttemptOrdinalDDL 同形：不带 schema 限定")
	// 归一化：两侧都去掉 `public.` 与 `IF NOT EXISTS`、折叠空白（迁移侧经
	// sqlStatements 已折叠；自举侧保留文件里的换行/制表）后必须逐字相等。
	norm := func(s string) string {
		s = strings.ReplaceAll(s, "public.", "")
		s = strings.ReplaceAll(s, "IF NOT EXISTS ", "")
		s = strings.TrimSuffix(strings.TrimSpace(s), ";")
		return strings.Join(strings.Fields(s), " ")
	}
	require.Equal(t, norm(fromMigration), norm(got),
		"迁移里的组织车道索引与 usageLogExpandIndexDDLs 必须逐字同源")
}

// Test0021UpDownSQLPinned 钉住 0021（组织报表，P5）的**语句集合与顺序**：
//   - 两条纯 CREATE INDEX：org_balance_logs / org_audit_log 的普通 (org_id) 索引；
//   - 一张新表 `usage_org_group_hourly` 的**分区父表**（组织×分组×UTC **小时**桶，
//     PARTITION BY RANGE (bucket_time)；K16 的唯一新结构）；
//   - 0021 **不加列、不 VALIDATE、不 DROP 既有对象**（纯 expand）；
//   - down 逆序 DROP 表与两个索引（IF EXISTS 幂等；表是派生数据，索引无事实可丢）。
//
// 为什么表 DDL 也要逐字钉住：这张表的形状直接承载 K16 的维度预算——单桶 ≤2 维、
// **写小时桶（`bucket_time timestamptz`、读时合成日，K16-③「小时存、日读」）**、
// 唯一键 (org_id, bucket_time, group_id)、**按天分区**（P5 fix round1 F1：保留期 =
// DROP 分区 O(1)，非分区的有界 DELETE 吞吐在约 50 个满活跃组织处饱和）。加一列
// model 是维度爆炸、把 bucket_time 换成日粒度列则是 round-1 评审否决的「每轮整天
// 重算 ≈240× 重复扫描」——两者行为断言（报表数字）都抓不到，只会「顺便变慢」，
// 故在此逐字冻结。
func Test0021UpDownSQLPinned(t *testing.T) {
	up := migrationBody(t, orgReportsMigrationVersion, true)
	require.Equal(t, []string{
		"SET search_path = public;",
		"CREATE INDEX IF NOT EXISTS org_balance_logs_org_id ON public.org_balance_logs (org_id);",
		"CREATE INDEX IF NOT EXISTS org_audit_log_org_id ON public.org_audit_log (org_id);",
		`CREATE TABLE public.usage_org_group_hourly ( org_id bigint NOT NULL, bucket_time timestamptz NOT NULL, group_id bigint NOT NULL, request_count bigint NOT NULL DEFAULT 0, error_count bigint NOT NULL DEFAULT 0, cost bigint NOT NULL DEFAULT 0, input_tokens bigint NOT NULL DEFAULT 0, output_tokens bigint NOT NULL DEFAULT 0, total_tokens bigint NOT NULL DEFAULT 0, updated_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY (org_id, bucket_time, group_id), CONSTRAINT usage_org_group_hourly_org_fk FOREIGN KEY (org_id) REFERENCES public.organizations (id), CONSTRAINT usage_org_group_hourly_group_fk FOREIGN KEY (group_id) REFERENCES public."groups" (id) ) PARTITION BY RANGE (bucket_time);`,
	}, sqlStatements(t, up),
		"0021 只允许两个 (org_id) 索引 + 一张组织×分组×小时桶**分区父表**（顺序即 up 顺序：两个索引、然后新表）")

	// 纯 expand：不得加列/加约束到既有表（那属于别的阶段），也不得 VALIDATE。
	upSQL := commentLineRE.ReplaceAllString(up, "")
	require.NotContains(t, upSQL, "ALTER TABLE", "0021 不给既有表加列/加约束（纯 expand + 新表）")
	require.NotContains(t, upSQL, "VALIDATE", "0021 没有可校验的约束")
	require.Contains(t, upSQL, "usage_org_group_hourly", "0021 必须建组织小时桶表")
	require.Contains(t, upSQL, "PARTITION BY RANGE (bucket_time)",
		"0021 必须建**分区父表**（P5 F1：保留期 = DROP 过期日分区 O(1)，不是有界 DELETE）")
	require.NotContains(t, upSQL, "CREATE TABLE public.usage_org_group_hourly_",
		"迁移只建父表；具体日分区由 EnsureAllTablePartitions 预建（与 usage_stats 同一机制）")
	require.NotContains(t, upSQL, "model", "组织小时桶不得含 model 维：org×model×group 三维交叉会爆炸（K16-①）")
	require.Contains(t, upSQL, "bucket_time timestamptz",
		"组织桶是**小时**桶（K16-③「小时存、日读」）；日粒度列会把写侧变成整日重算（round-1 否决）")
	require.NotContains(t, upSQL, "bucket_day", "不得回到日桶列（round-1 修复点）")
	require.NotContains(t, upSQL, "payer", "组织桶的键是 org_id（不是 usage_logs 的 payer_kind/payer_id）")

	down := migrationBody(t, orgReportsMigrationVersion, false)
	require.Equal(t, []string{
		"SET search_path = public;",
		"DROP TABLE IF EXISTS public.usage_org_group_hourly;",
		"DROP INDEX IF EXISTS public.org_audit_log_org_id;",
		"DROP INDEX IF EXISTS public.org_balance_logs_org_id;",
	}, sqlStatements(t, down),
		"down 必须按 up 的逆序拆：先表、再两个索引（IF EXISTS 幂等）")
	requireRollbackMarker(t, down, "表", "索引")
}

// Test0022UpDownSQLPinned 钉住 0022（temp_balances 未过期正额部分索引）的形状：
//   - up 只有 SET + 一条 `CREATE INDEX IF NOT EXISTS`：列 (user_id) + INCLUDE
//     (expires_at, amount) + WHERE amount > 0；
//   - 谓词只含 `amount > 0`（`now()` 不是 immutable，不能进索引谓词；过期过滤由查询
//     侧 expires_at 谓词承担）；
//   - 纯 expand：不加列/不加约束/不 VALIDATE/不删既有对象/非唯一；
//   - `CREATE INDEX CONCURRENTLY` **只**出现在注释里（正文会被 forbiddenSQLPattern
//     拒——大库 runbook 是带外在线建，照 0019 先例）；
//   - down 只 DROP 本索引（幂等）+ `-- ROLLBACK DROPS:` 头。
func Test0022UpDownSQLPinned(t *testing.T) {
	up := migrationBody(t, walletActiveGrantMigrationVersion, true)
	require.Equal(t, []string{
		"SET search_path = public;",
		"CREATE INDEX IF NOT EXISTS tempbalance_active_grant ON public.temp_balances (user_id) INCLUDE (expires_at, amount) WHERE amount > 0;",
	}, sqlStatements(t, up),
		"0022 只允许一条部分索引（顺序即 up 顺序：SET 然后 CREATE INDEX）")

	upSQL := commentLineRE.ReplaceAllString(up, "")
	require.Contains(t, upSQL, "INCLUDE (expires_at, amount)",
		"覆盖索引：装载只读 user_id/amount/expires_at 三列（免回表）")
	require.Contains(t, upSQL, "WHERE amount > 0",
		"部分索引谓词只含 amount > 0（now() 不是 immutable，不能进谓词）")
	require.NotContains(t, upSQL, "expires_at >", "过期过滤只能在查询侧谓词里，不能进索引谓词")
	require.NotContains(t, upSQL, "CONCURRENTLY",
		"正文不得出现 CONCURRENTLY（迁移事务里跑不了；forbiddenSQLPattern 会拒）")
	require.NotContains(t, upSQL, "ALTER TABLE", "纯 expand：不给既有表加列/加约束")
	require.NotContains(t, upSQL, "VALIDATE", "0022 没有可校验的约束")
	require.NotContains(t, upSQL, "DROP ", "up 不删任何既有对象（既有的 (user_id, expires_at) 索引保留）")
	require.NotContains(t, upSQL, "UNIQUE", "非唯一部分索引（唯一索引会撞 ExpandOnly 的收紧判据）")
	require.Contains(t, upSQL, "IF NOT EXISTS", "幂等：带外 CONCURRENTLY 建过之后迁移内是 no-op")

	// runbook 必须是 `--` 行注释（正文出现 CONCURRENTLY 会被 validateSQL 拒）。
	require.Contains(t, up, "CREATE INDEX CONCURRENTLY", "大库 runbook 必须写在注释里（照 0019 先例）")

	down := migrationBody(t, walletActiveGrantMigrationVersion, false)
	require.Equal(t, []string{
		"SET search_path = public;",
		"DROP INDEX IF EXISTS public.tempbalance_active_grant;",
	}, sqlStatements(t, down), "down 只拆 up 建的那一条索引（IF EXISTS 幂等）")
	requireRollbackMarker(t, down, "tempbalance_active_grant")
}

// Test0023UpDownSQLPinned 钉住 0023（订阅制地基）的**结构不变量**。
//
// 为什么不像 0021/0022 那样逐字冻结整份 SQL：0023 的 DDL 体已经被
// `testdata/0023.catalog.txt` 逐字节冻结（generator 产物，包含列/类型/默认值/CHECK/
// FK 动作/索引定义），逐字冻结文本只会把同一份事实写两遍。这里只钉**catalog 与
// 快照看不到、或必须提前拦住**的四件事：
//  1. `orders` 上**不得**出现任何 UNIQUE（两个部分唯一属 0024 的 contract 面，
//     `ExpandOnly` 会把它们判成 tightening）；
//  2. `subscription_cycles` 的两个**快照列**（group_id / grant_temp_balance_id）
//     不得带 REFERENCES（条款/审计历史不得随组或授信的生死漂移）；
//  3. up 是纯 expand：正文不得出现 DROP / TRUNCATE / VALIDATE / CONCURRENTLY；
//  4. down 的语句集合与顺序 = up 的精确逆序，且文件头带 `-- ROLLBACK DROPS:` marker
//     （CLI 靠它打印「刚刚丢了什么」）。
func Test0023UpDownSQLPinned(t *testing.T) {
	up := migrationBody(t, subscriptionCoreMigrationVersion, true)
	upSQL := commentLineRE.ReplaceAllString(up, "")
	require.Equal(t, "SET search_path = public;", sqlStatements(t, up)[0],
		"0023 的第一条语句必须是 SET search_path（防 search_path 被改后建到别的 schema）")

	// 四张表各建一次，且被引用者先建（orders 的 FK 指向 subscriptions）。
	stmts := sqlStatements(t, up)
	idxOf := func(frag string) int {
		for i, stmt := range stmts {
			if strings.Contains(stmt, frag) {
				return i
			}
		}
		require.FailNow(t, "0023 的 up 里找不到语句 "+frag)
		return -1
	}
	plansAt := idxOf("CREATE TABLE public.subscription_plans")
	subsAt := idxOf("CREATE TABLE public.subscriptions")
	cyclesAt := idxOf("CREATE TABLE public.subscription_cycles")
	eventsAt := idxOf("CREATE TABLE public.subscription_events")
	require.Less(t, plansAt, subsAt, "subscription_plans 必须先于 subscriptions 建（plan_id 外键）")
	require.Less(t, subsAt, cyclesAt, "subscriptions 必须先于 subscription_cycles 建（subscription_id 外键）")
	require.Less(t, subsAt, eventsAt, "subscriptions 必须先于 subscription_events 建（subscription_id 外键）")
	require.Less(t, eventsAt, idxOf("ALTER TABLE public.orders ADD COLUMN kind"),
		"四张表必须全部先于 orders 的新列（orders_subscription_fk 指向 subscriptions）")
	for _, table := range []string{
		"subscription_plans", "subscriptions", "subscription_cycles", "subscription_events",
	} {
		require.Equal(t, 1, strings.Count(upSQL, "CREATE TABLE public."+table+" ("),
			"%s 必须恰好建一次", table)
	}

	// 1) orders 上不得有 UNIQUE（0024 的合同面）。
	for _, stmt := range stmts {
		if !strings.Contains(stmt, "public.orders") {
			continue
		}
		require.NotContains(t, stmt, "UNIQUE",
			"0023 不得在既有表 orders 上加 UNIQUE（那是 0024 contract 的唯一性面）")
	}
	require.NotContains(t, upSQL, "CREATE UNIQUE INDEX orders_",
		"0023 不得给 orders 建唯一索引")

	// 2) 两个快照列不带 REFERENCES。
	for _, col := range []string{"group_id", "grant_temp_balance_id"} {
		re := regexp.MustCompile(`(?i)` + col + ` bigint NULL[^,\n]*REFERENCES`)
		require.NotRegexp(t, re, upSQL,
			"subscription_cycles.%s 是条款/审计快照，不得带外键", col)
	}
	require.NotRegexp(t,
		regexp.MustCompile(`(?i)CONSTRAINT\s+subscription_cycles_(group|grant_temp_balance)_fk`), upSQL,
		"subscription_cycles 的两个快照列不得有外键约束")

	// 3) 纯 expand：正文不得出现收缩/校验/在线建构造。
	for _, banned := range []string{"DROP ", "TRUNCATE", "VALIDATE", "CONCURRENTLY"} {
		require.NotContains(t, upSQL, banned,
			"0023 的 up 是纯 expand：不得出现 %s", banned)
	}

	// 4) down = up 的精确逆序。
	down := migrationBody(t, subscriptionCoreMigrationVersion, false)
	downStmts := sqlStatements(t, down)
	require.Equal(t, []string{
		"SET search_path = public;",
		"DROP INDEX IF EXISTS public.orders_kind_status_created_at;",
		"ALTER TABLE public.orders DROP CONSTRAINT IF EXISTS orders_subscription_fk;",
		"ALTER TABLE public.orders DROP CONSTRAINT IF EXISTS orders_segment_check;",
		"ALTER TABLE public.orders DROP CONSTRAINT IF EXISTS orders_cycle_index_check;",
		"ALTER TABLE public.orders DROP CONSTRAINT IF EXISTS orders_kind_check;",
		"ALTER TABLE public.orders DROP COLUMN IF EXISTS segment;",
		"ALTER TABLE public.orders DROP COLUMN IF EXISTS cycle_index;",
		"ALTER TABLE public.orders DROP COLUMN IF EXISTS subscription_id;",
		"ALTER TABLE public.orders DROP COLUMN IF EXISTS kind;",
		"DROP TABLE IF EXISTS public.subscription_events;",
		"DROP TABLE IF EXISTS public.subscription_cycles;",
		"DROP TABLE IF EXISTS public.subscriptions;",
		"DROP TABLE IF EXISTS public.subscription_plans;",
	}, downStmts,
		"down 必须按 up 的逆序拆：索引 → orders 的四条约束 → orders 的四列 → 四张表（先子后父）")
	requireRollbackMarker(t, down, "subscription_plans", "orders")
}

// Test0024UpDownSQLPinned 钉住 0024（契约步）的**结构不变量**与 down 的精确逆序。
//
// 为什么不像 0021/0022 那样只钉一条 DDL：0024 是 0013 之后的第一条 contract，它的
// 三件事各自是一条独立判据——
//   - 外键**动作**（catalog 的 constraint 行会变，但 up 文本里必须能看到 ON DELETE
//     CASCADE；只有 catalog 快照会「看起来一样」）；
//   - 两条部分唯一 + 一条部分索引的**谓词**（谓词写错 = 索引建了但拦不住双开）；
//   - contract 阶段的合法收缩面（DROP CONSTRAINT / DROP INDEX 允许，但**不得**删表/
//     删列/TRUNCATE——那是数据损失，本迁移零事实丢失）。
//
// 另加两条机械纪律：
//   - 正文不得出现 `IF NOT EXISTS`（迁移账本保证只跑一次；加它会静默跳过类型/列不匹配
//     的既有同名对象，把「索引没建成」变成绿）；
//   - `CONCURRENTLY` 只能出现在 `--` 注释里（正文会被 forbiddenSQLPattern 拒）；
//   - `DO $$`/RAISE 一律不得出现（同一个 lint），重复数据只能由运维用文件头的清理 SQL
//     先处理——本用例钉住那两条 SQL 的确在文件头（C24 的可操作性证据）。
func Test0024UpDownSQLPinned(t *testing.T) {
	up := migrationBody(t, subscriptionContractMigrationVersion, true)
	require.Equal(t, []string{
		"SET search_path = public;",
		`ALTER TABLE public.temp_balances DROP CONSTRAINT IF EXISTS "temp_balances_users_temp_balances";`,
		`ALTER TABLE public.temp_balances ADD CONSTRAINT "temp_balances_users_temp_balances" FOREIGN KEY (user_id) REFERENCES public.users (id) ON DELETE CASCADE;`,
		"CREATE UNIQUE INDEX orders_one_pending_subscription_per_user ON public.orders (user_id) WHERE kind = 'subscription' AND status = 'pending';",
		"CREATE UNIQUE INDEX orders_one_pending_segment ON public.orders (subscription_id, cycle_index, segment) WHERE subscription_id IS NOT NULL AND status = 'pending';",
		"CREATE INDEX orders_subscription_slot ON public.orders (subscription_id, cycle_index, segment, status) WHERE subscription_id IS NOT NULL;",
	}, sqlStatements(t, up),
		"0024 的 up 恰好六条语句：SET → 外键改写 → 两条部分唯一 → 一条部分索引（顺序即 up 顺序）")

	// 外键的 DROP 与 ADD 必须在**同一事务内**（迁移逐条单事务）——两步之间不得留下
	// 「只 DROP 未 ADD」的可观察中间态（那会是一段没有外键约束的窗口）。
	upSQL := commentLineRE.ReplaceAllString(up, "")
	require.Contains(t, upSQL, `DROP CONSTRAINT IF EXISTS "temp_balances_users_temp_balances"`,
		"外键名以 0001 的 catalog 为准（temp_balances_users_temp_balances）")
	require.Contains(t, upSQL, "ON DELETE CASCADE", "D9：删用户级联清授信行")
	require.Contains(t, upSQL, "REFERENCES public.users (id)")

	// 两条部分唯一 + 一条部分索引：谓词逐字（写错谓词 = 索引建了但不拦人）。
	require.Contains(t, upSQL,
		"WHERE kind = 'subscription' AND status = 'pending'",
		"一人一未决订阅单：谓词只覆盖 kind=subscription 的 pending 行（充值单/终态单不占名额）")
	require.Contains(t, upSQL,
		"WHERE subscription_id IS NOT NULL AND status = 'pending'",
		"一订阅一槽一段一未决单：subscription_id 非空且 pending")
	require.Contains(t, upSQL,
		"WHERE subscription_id IS NOT NULL",
		"第 ③ 条普通索引是部分索引（充值单的 NULL 不入索引）")
	require.Contains(t, upSQL, "CREATE UNIQUE INDEX orders_one_pending_subscription_per_user")
	require.Contains(t, upSQL, "CREATE UNIQUE INDEX orders_one_pending_segment")
	require.Contains(t, upSQL, "CREATE INDEX orders_subscription_slot")

	// contract 的收缩面**不得**越界：零事实丢失（不删表/列/数据）。
	for _, banned := range []string{"DROP TABLE", "DROP COLUMN", "TRUNCATE", "DELETE FROM", "UPDATE "} {
		require.NotContains(t, upSQL, banned,
			"0024 是「加约束 + 改外键动作」的契约步：不得出现 %s（零事实丢失）", banned)
	}
	require.NotContains(t, upSQL, "IF NOT EXISTS",
		"0024 不是幂等文本：IF NOT EXISTS 会把「索引没建成」静默变成绿（带外预建只能配新迁移）")
	require.NotContains(t, upSQL, "CONCURRENTLY",
		"正文不得出现 CONCURRENTLY（迁移事务里跑不了）")
	require.NotContains(t, upSQL, "DO $", "不得写 DO $$ 块（forbiddenSQLPattern 会拒）")
	require.NotContains(t, upSQL, "RAISE", "不得写 RAISE（只有 PL/pgSQL 才有；迁移正文禁 DO 块）")

	// 大库 runbook 与前置清理 SQL 必须写在 `--` 注释里（正文出现会被 lint 拒）。
	require.Contains(t, up, "CREATE INDEX CONCURRENTLY", "大库 runbook：三条索引的带外预建")
	require.Contains(t, up, "UPDATE public.orders o SET status = 'closed'",
		"前置清理 SQL (a)：一人多张未决订阅单 ⇒ 关单（不删行）")
	require.Contains(t, up, "AND n.subscription_id = o.subscription_id",
		"前置清理 SQL (b)：同槽多张未决单 ⇒ 关单（不删行）")
	require.Contains(t, up, "AND s.status IN ('canceled', 'expired')",
		"前置清理 SQL (c)：挂在终态订阅上的未决单 ⇒ 关单（否则用户升级后永久 409）")
	require.Contains(t, up, "**升级前必须执行**",
		"三条清理 SQL 是升级前的人工步骤（不是可选建议）")
	require.Contains(t, up, "DETAIL: Key (…) is duplicated",
		"重复数据靠 PG 的 DETAIL 报错可操作，而不是写 RAISE")
	require.Contains(t, up, "-migrate up -allow-contract",
		"不进 helm Job：执行是一次性人工步骤（文档契约写进文件头）")

	down := migrationBody(t, subscriptionContractMigrationVersion, false)
	require.Equal(t, []string{
		"SET search_path = public;",
		"DROP INDEX IF EXISTS public.orders_subscription_slot;",
		"DROP INDEX IF EXISTS public.orders_one_pending_segment;",
		"DROP INDEX IF EXISTS public.orders_one_pending_subscription_per_user;",
		`ALTER TABLE public.temp_balances DROP CONSTRAINT IF EXISTS "temp_balances_users_temp_balances";`,
		`ALTER TABLE public.temp_balances ADD CONSTRAINT "temp_balances_users_temp_balances" FOREIGN KEY (user_id) REFERENCES public.users (id) ON DELETE NO ACTION;`,
	}, sqlStatements(t, down),
		"down 是 up 的精确逆序：三条索引（逆序）→ 外键动作改回 NO ACTION")
	requireRollbackMarker(t, down, "orders_one_pending_subscription_per_user", "temp_balances")
}

// 按写序先锁住两个表，核验完成前连索引都不可拆。
func TestAccountReentryMigrationDownLocksBeforeChecks(t *testing.T) {
	down := migrationBody(t, 28, false)
	requireRollbackMarker(t, down, "accounts_live_id", "account_set_watermark", "quota_unblocked_at_delete")
	stmts := sqlStatements(t, down)
	require.GreaterOrEqual(t, len(stmts), 6)
	require.Equal(t, "SET search_path = public;", stmts[0])
	require.Equal(t, "LOCK TABLE public.accounts, public.account_set_watermark IN ACCESS EXCLUSIVE MODE;", stmts[1])
	require.Equal(t, []string{
		"END $$;",
		"DROP INDEX public.accounts_live_id;",
		"DROP TABLE public.account_set_watermark;",
		"ALTER TABLE public.accounts DROP COLUMN quota_unblocked_at_delete;",
	}, stmts[len(stmts)-4:])
}

// TestOrgGroupHourlyTableIsPartitioned 组织小时桶表**按天分区**（P5 fix round1 F1
// 的结构性修复：非分区 + 12 万行/天的有界 DELETE 吞吐在约 50 个满活跃组织处饱和，
// 保留期配置再调大也挡不住无界增长）：
//   - 迁移 DDL 必须是 `PARTITION BY RANGE (bucket_time)`，且只建父表；
//   - 必须登记 `catalog.PartitionParents`（漏登记 ⇒ 日分区进静态指纹 / adopt 报
//     unexpected；gen 侧 unregisteredPartitionParent 也会红）；
//   - 必须是 retention 的 DROP 分区路径（bounded-DELETE 函数已删除——DML 路径
//     不得复活：分区表上逐行 DELETE 既不 O(1) 也不再是保留期语义）。
func TestOrgGroupHourlyTableIsPartitioned(t *testing.T) {
	up := commentLineRE.ReplaceAllString(migrationBody(t, orgReportsMigrationVersion, true), "")
	require.Contains(t, up, "PARTITION BY RANGE (bucket_time)",
		"usage_org_group_hourly 必须按 bucket_time 按天分区（F1：保留 = O(1) DROP 分区）")

	registered := false
	for _, parent := range catalog.PartitionParents {
		if parent == "usage_org_group_hourly" {
			registered = true
			break
		}
	}
	require.True(t, registered,
		"usage_org_group_hourly 必须登记进 catalog.PartitionParents（与 usage_stats/usage_entity_stats 同一分区父表机制）")

	// 分区父表的 down 是 DROP TABLE（连带所有日分区）；不得留任何 DELETE 路径。
	down := commentLineRE.ReplaceAllString(migrationBody(t, orgReportsMigrationVersion, false), "")
	require.NotContains(t, down, "DELETE FROM usage_org_group_hourly",
		"保留期只走 DROP 分区；分区表上逐行 DELETE 不是 O(1) 且不是保留期语义")
}

// TestUsageLogBootstrapAltersMatchMigrations 自举路径（EnsureUsageLogPartitioned）
// 按版本组的每条 ALTER 必须与同名迁移的 ADD COLUMN 语句同源——否则「跑过迁移的库」
// 与「从零自举的库」在 usage_logs 上会有两种形状，而写入面（buildUsageLogCreate）
// 只认后者（同 0003/err_logs 的既有判例）。
//
// 逐版本分组锚定（0015 / 0018 各一组）：新迁移只追加一组，本判据形状不变。
// 允许且仅允许两处约定差异：迁移侧全量限定 `public.`（防 search_path 被改）、自举侧
// `IF NOT EXISTS` 幂等修饰（bootstrap 会被重复调用）。
func TestUsageLogBootstrapAltersMatchMigrations(t *testing.T) {
	groups := repository.UsageLogExpandAlters()
	require.Len(t, groups, len(usageLogAddColumnsMigrations),
		"「给 usage_logs 加列」的每个迁移恰对应一组 bootstrap-only ALTER")

	for i, version := range usageLogAddColumnsMigrations {
		require.Equal(t, version, groups[i].Version,
			"bootstrap 组必须按迁移版本序排列，并与 usageLogAddColumnsMigrations 逐一配对")

		up := migrationBody(t, version, true)
		var fromMigration []string
		for _, stmt := range sqlStatements(t, up) {
			if !strings.Contains(stmt, "ADD COLUMN") {
				continue // 0018 的 ADD CONSTRAINT 不是加列组的一部分（约束是迁移专属形状）
			}
			require.True(t, strings.HasSuffix(stmt, ";"))
			fromMigration = append(fromMigration, strings.TrimSuffix(strings.ReplaceAll(stmt, "public.", ""), ";"))
		}
		require.NotEmpty(t, fromMigration, "%04d 必须给 usage_logs 加列（否则 bootstrap 组是空话）", version)

		ddls := groups[i].DDLs
		require.Len(t, ddls, len(fromMigration), "%04d 每列恰一条 bootstrap-only ALTER", version)
		for j, ddl := range ddls {
			require.Contains(t, ddl, "IF NOT EXISTS", "自举语句必须幂等（bootstrap 会被重复调用）")
			require.NotContains(t, ddl, "public.", "自举语句与 errLogAttemptOrdinalDDL 同形：不带 schema 限定")
			require.Equal(t, fromMigration[j], strings.Replace(ddl, " IF NOT EXISTS", "", 1),
				"%04d 第 %d 条自举 ALTER 与迁移语句必须同源（除 public. 限定与 IF NOT EXISTS 幂等修饰）", version, j+1)
		}
	}
}

// usageLogAddColumnRE 与 gen 包 addColumnRE 同款：public. 限定 + 行首单行 ALTER。
var usageLogAddColumnRE = regexp.MustCompile(`(?m)^ALTER TABLE public\.usage_logs ADD COLUMN ([a-z0-9_]+) `)

// createDDLColumnNames 解析建表 DDL 的列名（行首标识符；跳过 PRIMARY KEY 行）。
// 只服务本文件的 0015↔baseline 覆盖门，**不**是第二份列事实源。
func createDDLColumnNames(t *testing.T, ddl string) []string {
	t.Helper()
	lineRE := regexp.MustCompile(`^\s*([a-z_][a-z0-9_]*)\b`)
	var names []string
	for line := range strings.SplitSeq(ddl, "\n") {
		m := lineRE.FindStringSubmatch(line)
		if m == nil || m[1] == "create" || m[1] == "primary" {
			continue
		}
		names = append(names, m[1])
	}
	sort.Strings(names)
	return names
}

// TestUsageLogEntColumnsCoveredByMigrations 是 ent ↔「迁增加列」的**双向**覆盖门
// （spec R5.4 的泛化版）。
//
// 期望集**从 usageLogAddColumnsMigrations 的 UpSQL 解析**（迁移文本是物理列的唯一
// 来源，不手写字面量）；baseline 列集经已导出入口 repository.MigrationBaselineDDLs()
// 取 usage_logs 的 Create DDL（不引用 repository 未导出的 usageLogColumnDefs）。断言：
//
//	ent usagelog.Columns − 0001 baseline 列集 == ∪(migrations.ADD COLUMN) == 四列
//
// 漏一列 = 写入面 42703（迁移没加而 ent 想写）或列静默缺失；多一列 = ent 能写但没有任何
// 迁移建它（自举库/迁移库都 42703）。两个方向都必须红，不能只断言「⊆」。
// 加新列只改 usageLogAddColumnsMigrations（判据形状不变）。
func TestUsageLogEntColumnsCoveredByMigrations(t *testing.T) {
	var fromMigration []string
	for _, version := range usageLogAddColumnsMigrations {
		up := migrationBody(t, version, true)
		for _, match := range usageLogAddColumnRE.FindAllStringSubmatch(commentLineRE.ReplaceAllString(up, ""), -1) {
			fromMigration = append(fromMigration, match[1])
		}
	}
	require.Equal(t,
		[]string{"cache_creation_1h_tokens", "price_cache_creation_1h_millis", "payer_kind", "payer_id"},
		fromMigration,
		"0001 之后给 usage_logs 加列的迁移并集就是这四列（改迁移文本必须同步这条锚）")

	var create string
	for _, table := range repository.MigrationBaselineDDLs() {
		if table.Name == "usage_logs" {
			create = table.Create
			break
		}
	}
	require.NotEmpty(t, create, "0001 baseline 必须有 usage_logs 的建表 DDL")
	baseline := createDDLColumnNames(t, create)
	require.NotEmpty(t, baseline)
	require.Subset(t, usagelog.Columns, baseline,
		"0001 baseline 的每一列 ent 必须都还写得出来（列被删/改名 ⇒ 这里先红）")

	var added []string
	for _, col := range usagelog.Columns {
		if !slices.Contains(baseline, col) {
			added = append(added, col)
		}
	}
	// added 是 ent 字段名字母序，fromMigration 是迁移文本序——两份清单的**集合**必须相等。
	require.ElementsMatch(t, fromMigration, added,
		"ent 比 0001 baseline 多出的列必须恰为全部迁移的 ADD COLUMN 集（双向覆盖：漏列 = 迁移缺列，多列 = 迁移没建却想写）")
}
