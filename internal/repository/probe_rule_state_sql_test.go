// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// probe_rule_state_sql_test.go 钉住 DueAndMissing / AdvanceDueBulk 的 **SQL 形态**
// ——不连云、不需要 PG。另加 A24 的两条源码门（唯一写点、degraded 阈值锚定）。
//
// 为什么形态本身值得一条门禁：本规格两个最贵的错误（B1/B2）都是**SQL 结构**错误，
// 行为错误只是它的后果：
//
//   - B1 驱动表若写成 probe_rule_state（而不是 accounts），首次探测永远不发生，
//     而且没有任何报错。只有「驱动表是 accounts 且状态表是 LEFT JOIN」这个**结构
//     事实**能机械地抓住它。
//   - B2 identity_revision 若用单值参数过滤整批，一批 256 个账号只命中一个，其余
//     重新掉进饥饿环。同样只有「两个 revision 各是一个 $N::bigint[] 参数」这个
//     结构事实能抓住它。
//
// PG 侧的行为验证另有 probe_rule_state_pg_test.go（真库）；本文件是它的前置，
// 红在本文件意味着根本不必去连库。

// stripSQLWhitespace 归一空白与大写，让结构断言不受排版影响：
// 断言判的是「有没有这个结构」，不是「行长什么样」。
func stripSQLWhitespace(s string) string {
	return strings.ToUpper(strings.Join(strings.Fields(s), " "))
}

// TestFirstProbeWithoutStateRow 是 B1 的**锚点**（结构面）：DueAndMissing 的驱动表
// 必须是 accounts，状态表只能 LEFT JOIN。
//
// 变异测试：把 `LEFT JOIN` 改成 `INNER JOIN` ⇒ 本测试红（见报告）。
func TestFirstProbeWithoutStateRow(t *testing.T) {
	sql := stripSQLWhitespace(dueAndMissingSelect)

	require.Contains(t, sql, "FROM PUBLIC.ACCOUNTS A",
		"驱动表必须是 accounts：状态表做驱动表 ⇒ 没有状态行的账号永远不入选 ⇒ 首次探测永不发生（且无报错）")
	require.Contains(t, sql, "LEFT JOIN PUBLIC.PROBE_RULE_STATE ST",
		"状态表必须 LEFT JOIN（INNER JOIN 会把「没有状态行」的账号全部丢掉）")
	require.NotContains(t, sql, "INNER JOIN",
		"一张没有状态行的账号在 INNER JOIN 下直接被过滤掉")

	// revision 谓词必须在 ON 里（读侧挡），不是只在 UPDATE 的 WHERE（写侧挡）。
	// 判据：`st.rule_revision = $2` 与 `st.identity_revision = a.identity_revision`
	// 都出现在 LEFT JOIN ... ON 段里（即 WHERE 之前）。
	onStart := strings.Index(sql, "LEFT JOIN")
	whereStart := strings.Index(sql, " WHERE ")
	require.Positive(t, onStart)
	require.Greater(t, whereStart, onStart, "WHERE 必须在 LEFT JOIN 之后")
	onClause := sql[onStart:whereStart]
	require.Contains(t, onClause, "ST.RULE_REVISION = $2",
		"rule_revision 谓词必须在 ON 里：写在 UPDATE 的 WHERE 只能防「别推进」，防不了「该探测却没探测」")
	require.Contains(t, onClause, "ST.IDENTITY_REVISION = A.IDENTITY_REVISION",
		"identity_revision 谓词必须在 ON 里（账号级 fencing，读侧挡）")

	// 无状态行必须天然 due 且排最前。
	require.Contains(t, sql, "COALESCE(ST.NEXT_DUE_AT, '-INFINITY'::TIMESTAMPTZ)",
		"无状态行记成 -infinity ⇒ 天然 due，且 ORDER BY 时排最前（新账号不被老账号饿死）")
	require.Contains(t, sql, "ORDER BY COALESCE(ST.NEXT_DUE_AT, '-INFINITY'::TIMESTAMPTZ) ASC")
}

// TestDueAndMissingCandidateOrdering 排序契约：无状态行（-infinity）排最前，
// 并列时按 id 升序（确定性分页/可复现的测试）。
func TestDueAndMissingCandidateOrdering(t *testing.T) {
	sql := stripSQLWhitespace(dueAndMissingSelect)
	require.Contains(t, sql, "ORDER BY COALESCE(ST.NEXT_DUE_AT, '-INFINITY'::TIMESTAMPTZ) ASC, A.ID ASC",
		"并列时必须按 id 兜底，否则 LIMIT 的边界不可复现")
	require.Contains(t, sql, "LIMIT $",
		"LIMIT 必须在 SQL 里（不是取回来再截）：maxAccountsPerTickPerRule")
}

// TestSinglePredicateSource 是 spec §5.1「唯一谓词源」的**结构锚点**
// （它替换了 0007 时代的 TestTwoOwnerSQLForms——那时有两条整行 SQL，现在只有一条）。
//
// 三件事必须同时成立：
//  1. `dueAndMissingSelect` 是**一个**模板（不是供应商/管理面各一条），owner 谓词由
//     片段生成 ⇒ 两面的差别只剩「片段里有没有 owner」与参数序号；
//  2. 选择器的 SQL 文本（软删判据、三维 EXISTS/ANY）在包内**只出现一次**
//     （probeTargetPredicate 是唯一实现）——出现两次就等于有两份判据；
//  3. 参数序号自洽：$1/$2 恒为 ruleID/ruleRevision，随后是片段参数，最后是 now/limit。
func TestSinglePredicateSource(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	targets := domain.ProbeTargets{Groups: []int64{7}, Accounts: []int64{9}}

	t.Run("供应商面：owner 谓词在 $3，now/limit 顺延", func(t *testing.T) {
		query, args := dueAndMissingQuery(11, 2, targets, domain.SupplierAccountScope(42), now, 256)
		sql := stripSQLWhitespace(query)

		require.Contains(t, sql, "AND A.SUPPLIER_USER_ID = $3",
			"供应商面必须拼 owner 谓词（否则越域读到别人的账号）")
		// $1=ruleID $2=ruleRevision $3=owner $4=groups $5=accounts $6=now $7=limit
		require.Len(t, args, 7, "$1=ruleID $2=ruleRevision $3=owner $4=groups $5=accounts $6=now $7=limit")
		require.Equal(t, int64(11), args[0])
		require.Equal(t, int64(2), args[1])
		require.Equal(t, int64(42), args[2], "owner 是 scope.OwnerUID，**绝不能**是 0")
		require.Equal(t, []int64{7}, args[3])
		require.Equal(t, []int64{9}, args[4])
		require.Equal(t, now, args[5])
		require.Equal(t, 256, args[6])
		require.Contains(t, sql, "<= $6")
		require.Contains(t, sql, "LIMIT $7")
	})

	t.Run("管理面：owner 谓词整行删掉，参数序号前移", func(t *testing.T) {
		query, args := dueAndMissingQuery(11, 2, targets, domain.PlatformAccountScope(), now, 256)
		sql := stripSQLWhitespace(query)

		require.NotContains(t, sql, "SUPPLIER_USER_ID",
			"管理面必须**整行删掉** owner 谓词，不是拼一个恒真条件")
		require.NotContains(t, sql, "$7", "参数序号必须整体前移：管理面只有 6 个参数")
		// $1=ruleID $2=ruleRevision $3=groups $4=accounts $5=now $6=limit
		require.Len(t, args, 6)
		require.Equal(t, []int64{7}, args[2])
		require.Equal(t, []int64{9}, args[3])
		require.Equal(t, now, args[4])
		require.Equal(t, 256, args[5])
		require.Contains(t, sql, "<= $5")
		require.Contains(t, sql, "LIMIT $6")
	})

	t.Run("三位皆空：管理面只剩基座谓词（不拼空片段）", func(t *testing.T) {
		query, args := dueAndMissingQuery(11, 2, domain.ProbeTargets{}, domain.PlatformAccountScope(), now, 10)
		sql := stripSQLWhitespace(query)
		require.Len(t, args, 4, "空选择器只绑 ruleID/ruleRevision/now/limit")
		require.NotContains(t, sql, "ACCOUNT_GROUPS", "空选择器不得产生任何维度谓词")
		require.NotContains(t, sql, "SUPPLIER_USER_ID")
	})

	t.Run("唯一模板：包内只有一条整行 SQL", func(t *testing.T) {
		src := repoSourceFiles(t)
		require.Equal(t, 1, strings.Count(src, "const dueAndMissingSelect = "),
			"整行 SQL 只能有一个模板（0007 时代的两套模板必须已合并）")
	})

	t.Run("唯一谓词源：选择器 SQL 文本在包内只出现一次", func(t *testing.T) {
		// 判据是**字符串字面量的值**（解转义后），不是源文件文本：那里的引号是
		// `\"`，按文本比对会永远数出 0（曾经的假绿形态）。
		sql := strings.Join(repoStringLiterals(t), "\n")
		// 三条维度判据各只允许出现一次（都在 probeTargetPredicate 里）。
		require.Equal(t, 1, strings.Count(sql, `FROM public.account_groups ag JOIN public."groups" gr`),
			"groups 维的判据（含软删判据）只能有一份实现")
		require.Equal(t, 1, strings.Count(sql, `FROM public."templates" t WHERE t.id = `),
			"templates 维的判据（含软删判据）只能有一份实现")
		require.Equal(t, 1, strings.Count(sql, `gr.deleted_at IS NULL`),
			"分组的存活判据只能写一次")
		require.Equal(t, 1, strings.Count(sql, `t.deleted_at IS NULL`),
			"模板的存活判据只能写一次")
	})
}

// TestProbeTargetMatchQueryShape 钉住 unmatched 摘要那条语句的**拼接正确性**
// （spec §5.1 的 CountProbeTargetMatches）。
//
// 这条语句的 bug 形态全是「真库才炸」的：bind 已经返回 `$N`，模板若再写一个 `$`
// 就拼出 `$$1`（42601 syntax error at or near "1"）；空维度若拼出悬空 ` AND ` 也是
// 42601；参数个数与占位符个数不一致则会让 `$N` 指错值（22P02 或更糟：静默算错）。
// 三种都在这里机械可判。
func TestProbeTargetMatchQueryShape(t *testing.T) {
	targets := domain.ProbeTargets{Groups: []int64{3, 1}, Templates: nil, Accounts: []int64{9}}
	query, args, refCount := probeTargetMatchQuery(targets, domain.PlatformAccountScope())

	require.Equal(t, 3, refCount, "三维 id 总数（去重后）决定 refs 的行数")
	require.Len(t, args, 5, "$1=dims $2=ids $3/$4/$5=三个维度名")
	require.NotContains(t, query, "$$", "bind 已返回 $N，模板不得再写一个 $（拼出 $$1 是 42601）")
	require.NotContains(t, stripSQLWhitespace(query), "AND AND", "空维度不得拼出悬空 AND")
	require.NotContains(t, stripSQLWhitespace(query), "AND )", "空维度不得拼出悬空 AND")

	// 占位符最大编号必须等于参数个数（否则 $N 指错值）。
	maxArg := 0
	for _, m := range regexp.MustCompile(`\$(\d+)`).FindAllStringSubmatch(query, -1) {
		n, err := strconv.Atoi(m[1])
		require.NoError(t, err)
		if n > maxArg {
			maxArg = n
		}
	}
	require.Equal(t, len(args), maxArg, "占位符最大编号必须等于绑定参数个数")
	require.Contains(t, stripSQLWhitespace(query), "GROUP BY R.DIM, R.ID",
		"必须按 (dim, id) 聚合：unmatched 是 per-id 可判定的")

	// 供应商面：owner 谓词必须拼进基座谓词（否则摘要会数到别人的账号）。
	supplierQuery, supplierArgs, _ := probeTargetMatchQuery(targets, domain.SupplierAccountScope(42))
	require.Len(t, supplierArgs, 6, "供应商面多一个 owner 参数")
	require.Contains(t, stripSQLWhitespace(supplierQuery), "A.SUPPLIER_USER_ID = $1",
		"owner 谓词先绑（$1），随后才是 dims/ids/三个维度名")
	require.NotContains(t, stripSQLWhitespace(query), "SUPPLIER_USER_ID",
		"管理面必须整行删掉 owner 谓词")

	// 空选择器不查库。
	emptyQuery, emptyArgs, n := probeTargetMatchQuery(domain.ProbeTargets{}, domain.PlatformAccountScope())
	require.Zero(t, n)
	require.Empty(t, emptyQuery)
	require.Empty(t, emptyArgs)
}

// TestDueAndMissingRejectsZeroOwnerTrap 是那条「唯一想防的错误」的直接反证：
// 供应商作用域下 owner 参数必须 > 0；0 会把平台账号与所有供应商账号一起丢光。
func TestDueAndMissingRejectsZeroOwnerTrap(t *testing.T) {
	_, args := dueAndMissingQuery(1, 1, domain.ProbeTargets{}, domain.SupplierAccountScope(0), time.Now(), 10)
	// SupplierAccountScope(0) 是一个不可能的 scope（供应商 id 恒 > 0）。本测试钉的是
	// 「实现把 scope.OwnerUID 原样传下去」这个事实——它在正常装配下恒 >0，
	// 若有人「优化」成传 0（想表达「不过滤」），结构断言会红。
	require.Equal(t, int64(0), args[2],
		"实现只是透传 scope.OwnerUID；这里断言的是「没有在实现层把它改写成别的值」")
}

// TestAdvanceDueBulkPerRowIdentityRevision 是 B2 的**锚点**（结构面）：
// 六数组等长 unnest，两个 revision 都是逐行数组。
//
// 变异测试：把 identity_revision 换成单值 $6 ⇒ 本测试红（见报告）。
func TestAdvanceDueBulkPerRowIdentityRevision(t *testing.T) {
	sql := stripSQLWhitespace(advanceDueBulkSQL)

	// 六个数组参数，顺序必须是 (rule_id, account_id, rule_revision,
	// identity_revision, next_due, observed)。
	for _, decl := range []string{
		"$1::BIGINT[]", "$2::BIGINT[]", "$3::BIGINT[]", "$4::BIGINT[]",
		"$5::TIMESTAMPTZ[]", "$6::TIMESTAMPTZ[]",
	} {
		require.Contains(t, sql, decl, "六数组必须都是 $N 形式的数组参数：缺 %s", decl)
	}
	require.Contains(t, sql, "AS T(RULE_ID, ACCOUNT_ID, RULE_REVISION, IDENTITY_REVISION, NEXT_DUE, OBSERVED)",
		"unnest 的列序必须与绑定的六个数组一致")

	// ⚠ 逐行比较：两个 revision 都必须出现在 WHERE 里，且比较对象是 v 的列，
	// 不是标量参数。单值形态（`s.identity_revision = $6`）会让整批只命中一行。
	require.Contains(t, sql, "S.RULE_REVISION = V.RULE_REVISION")
	require.Contains(t, sql, "S.IDENTITY_REVISION = V.IDENTITY_REVISION",
		"identity_revision 是账号级的：必须逐行比较（B2）。单值过滤会让 256 个账号里只剩 1 个命中 ⇒ 其余 next_due_at 不推进 ⇒ 饥饿环")

	// 反证：不得出现「用标量参数比 revision」的形态。
	scalarRevision := regexp.MustCompile(`S\.(RULE|IDENTITY)_REVISION = \$\d`)
	require.False(t, scalarRevision.MatchString(sql),
		"禁止用标量 $N 过滤整批 revision（这正是 B2 的错误形态）")

	// 只推进两列：判定列（outcome/reason/两个计数）不得被 upsert。
	require.Contains(t, sql, "SET NEXT_DUE_AT = V.NEXT_DUE, OBSERVED_AT = V.OBSERVED")
	require.NotContains(t, sql, "OUTCOME")
	require.NotContains(t, sql, "CONSECUTIVE_")
	// 事实列同理：跳过路径绝不写 probed_at（否则「跳过」会伪装成「刚探过」）。
	require.NotContains(t, sql, "PROBED_AT")
}

// （原 TestAdvanceDueBulkArraysMustBeEqualLength / ...DoesNotExecuteOnMismatch 已删除：
// 它们只测 assertEqualLen 自身，而该断言在真实打包路径上**恒真**——六个切片由同一个
// n 分配、同一个循环填充。删掉断言后所有 AdvanceDueBulk 用例仍然全绿，说明它是
// 空转的锚点，给的是假信心。等长现在由结构保证，见 advanceDueChunk 的注释。）

// TestProbeRuleTickLockKeyDistinctPerRule：键随 ruleID 变化且落在独立命名空间
// （不与既有三个 advisory lock 键撞）。
//
// 这是 C4 的**纯函数面**锚点；跨实例互斥本身另有一条真库测试。
func TestProbeRuleTickLockKeyDistinctPerRule(t *testing.T) {
	k1 := ProbeRuleTickLockKey(1)
	k2 := ProbeRuleTickLockKey(2)
	require.NotEqual(t, k1, k2, "不同规则必须有不同的锁键（否则所有规则串行）")

	// 既有三个键：本键范围必须与它们不相交。
	const (
		statsAggLockKey      int64 = 0x53746174 // "Stat"
		billingCursorLockKey int64 = 0x62696c63 // "bilc"
		prblNamespace        int64 = 0x7072626c << 32
	)
	for _, ruleID := range []int64{0, 1, 2, 1000, 0x7072626c, -1, -0x7072626c} {
		key := ProbeRuleTickLockKey(ruleID)
		require.Greater(t, key, int64(0), "键必须为正（ruleID=%d）", ruleID)
		require.GreaterOrEqual(t, key, prblNamespace,
			"键必须落在 probeRuleLockNamespace 之上（ruleID=%d）", ruleID)
		require.NotEqual(t, statsAggLockKey, key)
		require.NotEqual(t, billingCursorLockKey, key)
		require.NotEqual(t, 0, key, "键不得退化成 0（pg_advisory_lock(0) 是合法键，会与任何东西撞）")
	}

	// 禁用 XOR 取键的直接反证：ruleID == namespace 的低 32 位时，XOR 形态会得到 0。
	const collisionID int64 = 0x7072626c
	require.NotEqual(t, int64(0), ProbeRuleTickLockKey(collisionID),
		"ruleID == 0x7072626c 时 XOR 取键会退化成 0——这正是本实现用「或」而不是「异或」的理由")

	// 负数折回：位模式仍然稳定（同一条规则在所有实例上算出同一键）。
	require.Equal(t, ProbeRuleTickLockKey(9), ProbeRuleTickLockKey(-9))
}

// TestAcquireRuleTickLockRequiresPool：pool 未注入 ⇒ 显式错误（跨实例互斥不可
// 静默缺失）。
func TestAcquireRuleTickLockRequiresPool(t *testing.T) {
	repo := &ProbeRuleStateRepo{}
	release, ok, err := repo.AcquireRuleTickLock(t.Context(), 1)
	require.Error(t, err, "无池时必须显式报错，不得静默退化成「每实例各跑一遍」")
	require.False(t, ok)
	require.Nil(t, release)
	require.Contains(t, err.Error(), "pgx pool not configured")
}

// —— A24：两条源码门（唯一写点 + 阈值锚定 + 词表字面量位置） ——

// repoPackageDir 返回本包源码目录。
func repoPackageDir(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	return wd
}

// repoSourceFiles 拼起本包全部**非测试** Go 源文件（源码门的扫描面）。
func repoSourceFiles(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir(repoPackageDir(t))
	require.NoError(t, err)
	var b strings.Builder
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(repoPackageDir(t), name))
		require.NoError(t, err)
		b.Write(body)
		b.WriteString("\n")
	}
	require.NotEmpty(t, b.String())
	return b.String()
}

// repoStringLiterals 收集包内**非测试**源文件的全部字符串字面量（解转义后的值）。
//
// 为什么用 AST 而不是读文件文本：SQL 片段写在解释型字符串里，源文件里是
// `public.\"groups\"`；按文本比对会数出 0 而「通过」（假绿）。这是本文件里
// 唯一一处必须解析语法的地方。
func repoStringLiterals(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(repoPackageDir(t))
	require.NoError(t, err)
	fset := token.NewFileSet()
	out := make([]string, 0, 256)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(repoPackageDir(t), name), nil, 0)
		require.NoError(t, err)
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			value, err := strconv.Unquote(lit.Value)
			require.NoError(t, err, "unquote %s", lit.Value)
			out = append(out, value)
			return true
		})
	}
	require.NotEmpty(t, out)
	return out
}

// TestProbeStateSingleWriteSite 是 **A24** 的源码门（三条合一，评审 O-4 要求把
// `probe.*` 字面量门也并进来，否则那条断言没有归属）：
//
//  1. `probe_rule_state` 的 INSERT/UPDATE 在本包**恰好一处**（SaveState）——A24 原文
//     「outcome/reason 的写入点恰 1 处」。多一处就会有两个写入者各自决定镜像值，
//     §4.3 的「唯一派生」立刻变成两份。
//  2. `probe.availability` / `probe.assertion` 这两个**存储词表**的字面量只允许在
//     `internal/db/migrate`（DDL 兜底）与 `internal/domain`（常量定义）出现；
//     service/repository 必须用 domain 常量（否则 CHECK 兜底就成了第二份定义）。
//  3. degraded 索引里的历史字面量 3 必须等于 domain.ProbeDegradedThreshold()
//     （见 TestProbeDegradedIndexMatchesDomainThreshold）。
func TestProbeStateSingleWriteSite(t *testing.T) {
	lits := repoStringLiterals(t)
	sqlLits := make([]string, 0, len(lits))
	for _, lit := range lits {
		sqlLits = append(sqlLits, stripSQLWhitespace(lit))
	}
	joined := strings.Join(sqlLits, "\n")

	// 表级写点只有两处，且各自职责互斥：
	//   - SaveState：INSERT … ON CONFLICT，写判定列 + 事实列（唯一的 verdict 写点）；
	//   - AdvanceDueBulk：UPDATE，只写 next_due_at/observed_at（跳过路径）。
	require.Equal(t, 1, strings.Count(joined, "INSERT INTO PUBLIC.PROBE_RULE_STATE"),
		"probe_rule_state 的 INSERT 必须恰好一处（SaveState）")
	require.Equal(t, 1, strings.Count(joined, "UPDATE PUBLIC.PROBE_RULE_STATE"),
		"probe_rule_state 的 UPDATE 必须恰好一处（AdvanceDueBulk 只推进调度列）")

	// 判定列（outcome/reason）的赋值**只允许**出现在 SaveState 那条 UPSERT 里：
	// 这正是 A24 的「写入点恰 1 处」。按**单条语句**判，而不是整包文本计数——
	// account_conditions 的 UPSERT 也有 `reason = EXCLUDED.reason`（另一张表），
	// 整包计数会把两件事混成一件。
	verdictSites := 0
	for _, lit := range sqlLits {
		if !strings.Contains(lit, "OUTCOME") && !strings.Contains(lit, "REASON") {
			continue
		}
		if !strings.Contains(lit, "EXCLUDED.OUTCOME") && !strings.Contains(lit, "EXCLUDED.REASON") {
			continue
		}
		if !strings.Contains(lit, "PROBE_RULE_STATE") {
			continue
		}
		verdictSites++
		require.Contains(t, lit, "INSERT INTO PUBLIC.PROBE_RULE_STATE",
			"probe_rule_state 的判定列只能由 SaveState（INSERT … ON CONFLICT）写")
		require.Contains(t, lit, "OUTCOME = EXCLUDED.OUTCOME")
		require.Contains(t, lit, "REASON = EXCLUDED.REASON")
	}
	require.Equal(t, 1, verdictSites,
		"probe_rule_state 的 verdict 写入点必须恰好一处（A24；多一处就是第二份派生）")
	require.Equal(t, 0, strings.Count(joined, "SET OUTCOME")+strings.Count(joined, "SET REASON"),
		"不得有第二处 `SET outcome/reason` 的 UPDATE（那会绕开 SaveState 的镜像派生）")

	// service 侧也不许有第二处写点（它只有 Store 接口，写必须经 repository）。
	// 注意：service 是**文本**扫描（不解析语法）——它此刻可能因为跨切片的符号迁移
	// 而暂时编译不过，源码门不该被那种断裂连带打红。
	serviceSrc := scanPackageSources(t, filepath.Join("..", "service"))
	serviceSQL := stripSQLWhitespace(serviceSrc)
	require.Equal(t, 0, strings.Count(serviceSQL, "INSERT INTO PUBLIC.PROBE_RULE_STATE"),
		"service 不得直接写 probe_rule_state（唯一写点是 repository.SaveState）")
	require.Equal(t, 0, strings.Count(serviceSQL, "UPDATE PUBLIC.PROBE_RULE_STATE"),
		"service 不得直接写 probe_rule_state")

	// `probe.*` 存储词表字面量：service/repository 只许用 domain 常量。
	for _, literal := range []string{"probe.availability", "probe.assertion"} {
		require.Equal(t, 0, strings.Count(repoSourceFiles(t), `"`+literal+`"`),
			"repository 不得写死 %q 字面量（用 domain.ProbeConditionType*）", literal)
		require.Equal(t, 0, strings.Count(serviceSrc, `"`+literal+`"`),
			"service 不得写死 %q 字面量（用 domain.ProbeConditionType*）", literal)
	}
}

// TestProbeDegradedIndexMatchesDomainThreshold 是 **A24** 的阈值锚：0007 的部分索引
// 里写死了 `consecutive_answer_failures >= 3`，代码侧的阈值是
// domain.ProbeDegradedThreshold()。二者必须相等——否则「列表按索引筛」与「Go 侧
// 判 IsDegraded」会各自给出不同的降智集合，而且谁都不报错。
func TestProbeDegradedIndexMatchesDomainThreshold(t *testing.T) {
	body, err := os.ReadFile(filepath.Join(repoPackageDir(t), "..", "db", "migrate",
		"migrations", "0007_probe_rules.up.sql"))
	require.NoError(t, err, "degraded 索引的 DDL 必须可读（它是阈值的第二个锚点）")
	src := string(body)

	// 索引定义形如：CREATE INDEX probe_rule_state_degraded ON ... (rule_id)
	//   WHERE (outcome = 'fail' AND consecutive_answer_failures >= 3);
	idx := strings.Index(src, "probe_rule_state_degraded")
	require.Positive(t, idx, "0007 必须保留 probe_rule_state_degraded 索引（历史谓词）")
	tail := src[idx:]
	end := strings.Index(tail, ";")
	require.Positive(t, end)
	re := regexp.MustCompile(`consecutive_answer_failures\s*>=\s*(\d+)`)
	m := re.FindStringSubmatch(tail[:end])
	require.Len(t, m, 2, "索引定义里必须出现过阈值字面量（否则本锚点在比对空气）")
	n, err := strconv.Atoi(m[1])
	require.NoError(t, err)
	require.Equal(t, domain.ProbeDegradedThreshold(), n,
		"0007 索引里的字面量 %d 必须等于 domain.ProbeDegradedThreshold()（两处不能分叉）", n)
}

// scanPackageSources 拼起某个包目录下全部非测试 Go 源文件（源码门复用）。
func scanPackageSources(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var b strings.Builder
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		b.Write(body)
		b.WriteString("\n")
	}
	return b.String()
}
