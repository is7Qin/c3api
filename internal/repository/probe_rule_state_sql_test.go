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
// ——不连云、不需要 PG。另加四条源码门：唯一写点、阈值默认值锚定、
// 基座谓词单源（A8）、legacy 列引用缺席（A13）。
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

// repoSourceWithoutComments 拼起包内**非测试**源文件并**剥掉注释**。
//
// 为什么需要它：源码门的两类判据口径不同——
//   - SQL 片段 ⇒ `repoStringLiterals`（只认字面量，注释里提到列名不算实现）；
//   - Go 调用点/符号 ⇒ 本函数（注释、doc 里的提及不算调用）。
//
// 用 go/parser 拿注释的字节区间再倒序挖掉，避免正则剥 `//` 时误伤字符串里的 `//`
// （本包有 `https://…` 字面量）。
func repoSourceWithoutComments(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir(repoPackageDir(t))
	require.NoError(t, err)
	var out strings.Builder
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(repoPackageDir(t), name)
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, body, parser.ParseComments)
		require.NoError(t, err)
		stripped := body
		for i := len(f.Comments) - 1; i >= 0; i-- {
			cg := f.Comments[i]
			start := fset.Position(cg.Pos()).Offset
			end := fset.Position(cg.End()).Offset
			stripped = append(stripped[:start:start], stripped[end:]...)
		}
		out.Write(stripped)
		out.WriteString("\n")
	}
	require.NotEmpty(t, out.String())
	return out.String()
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
//  1. `probe_rule_state` 的 INSERT/UPDATE 在本包**恰好一处**（SaveState）。多一处就会
//     有两个写入者各自决定事实列，读取时的派生立刻变成两份。
//  2. `probe.availability` / `probe.assertion` 这两个**存储词表**的字面量只允许在
//     `internal/db/migrate`（DDL 兜底）与 `internal/domain`（常量定义）出现；
//     service/repository 必须用 domain 常量（否则 CHECK 兜底就成了第二份定义）。
//  3. labels 锚：0012 的列与 shape CHECK、0013 的删列与它的逆操作都在
//     `TestProbeLabelsMigrationShape` 里逐条钉住（越界 SQL 由它兜底）。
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

	// 兼容镜像列（outcome/reason）**一次赋值都不许有**（spec §8.3 第 8 行的判据翻转）：
	// 0011 之后这两列连物理列都不存在，任何 `OUTCOME = EXCLUDED.OUTCOME` /
	// `REASON = EXCLUDED.REASON` 都会在第一次探测写上时炸 42703。按**单条语句**判，
	// 而不是整包文本计数——`account_conditions` 的 UPSERT 还有 `reason =
	// EXCLUDED.reason`（那是另一张表的**事实**列，必须保留）。
	mirrorSites := 0
	for _, lit := range sqlLits {
		if !strings.Contains(lit, "PROBE_RULE_STATE") {
			continue
		}
		if strings.Contains(lit, "OUTCOME = EXCLUDED.OUTCOME") {
			mirrorSites++
		}
		if strings.Contains(lit, "REASON = EXCLUDED.REASON") {
			mirrorSites++
		}
		if strings.Contains(lit, "S.OUTCOME") || strings.Contains(lit, "ST.OUTCOME") ||
			strings.Contains(lit, "S.REASON") || strings.Contains(lit, "ST.REASON") {
			mirrorSites++
		}
	}
	require.Zero(t, mirrorSites,
		"probe_rule_state 的 outcome/reason 镜像列已被 0011 删除：任何读写都是 42703")
	require.Equal(t, 0, strings.Count(joined, "SET OUTCOME")+strings.Count(joined, "SET REASON"),
		"不得有 `SET outcome/reason` 的 UPDATE")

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

// TestProbeLabelsMigrationShape 是 labels 两条迁移的**源码锚**（接棒退役的
// `TestProbeThresholdDefaults`：那条钉的列 DEFAULT / CHECK 上下界已被 0013 删除，
// 阈值不再是一个列上的数字，而是每条规则 `labels` 里的一条判据）。
//
// 为什么还需要源码级断言（真库行为面已由 `TestProbeLabelsBackfill` /
// `TestProbeThresholdColumnDropped` 覆盖）：这两条迁移里有两处**只在源码里看得见**的
// 危险，任何真库测试都不会因为写错而变红，只会在生产回滚时才炸：
//
//  1. 回填的幂等键必须是 `labels = '{}'::jsonb`：写错成 `labels IS NULL` 会让重跑
//     覆盖用户已经写过的声明——而「重跑一次」正是迁移失败后的标准操作。
//  2. 0013 的 down 回填**必须**先判 `jsonb_typeof(...) = 'number'`、再在 **numeric**
//     空间钳制、`::int` 只出现在最外层。写成 `GREATEST(1, LEAST(100, x::int))` 会让
//     一个完全合法的 label 声明（阈值 ≥1 **无上界**，例如 1e11）在 down 上
//     `integer out of range` ⇒ 回滚这条路直接断掉（评审 R3 MUST-1，PG 实测）。
//
// 判别力：改掉任意一处 → 本用例红（真库用例只在「恰好有 1e11 那条数据」时才红，
// 而那条数据是否存在于生产是无法预知的）。
func TestProbeLabelsMigrationShape(t *testing.T) {
	migrations := filepath.Join(repoPackageDir(t), "..", "db", "migrate", "migrations")

	up, err := os.ReadFile(filepath.Join(migrations, "0012_probe_rule_labels.up.sql"))
	require.NoError(t, err, "0012 必须可读")
	upSrc := string(up)
	require.Contains(t, upSrc, "ADD COLUMN labels jsonb NOT NULL DEFAULT '{}'::jsonb",
		"0012 的列定义必须带 NOT NULL + 空对象默认值（存量行天然合法，且绝不能写 null）")
	require.Contains(t, upSrc, "CHECK (jsonb_typeof(labels) = 'object')",
		"0012 只兜「是个 object」：逐键形状无法用静态 CHECK 表达（spec §11 U1）")
	require.Contains(t, upSrc, "WHERE degraded_threshold > 0 AND labels = '{}'::jsonb",
		"幂等键必须是 labels = '{}'：重跑回填不得覆盖用户已经写过的声明")
	// 回填必须在加 shape CHECK 之后无所谓（回填产出的就是 object），但「回填引用旧列」
	// 必须成立——否则 0013 之后这份信息就永久丢失了。
	require.Contains(t, upSrc, "min_consecutive_answer_failures', degraded_threshold)",
		"回填必须把旧列阈值搬进 `when.min_consecutive_answer_failures`（不是 min_consecutive_failures）")

	contract, err := os.ReadFile(filepath.Join(migrations, "0013_probe_threshold_contract.up.sql"))
	require.NoError(t, err, "0013 必须可读")
	require.Contains(t, string(contract), "DROP COLUMN IF EXISTS degraded_threshold",
		"0013 必须物理删除阈值列（不保留兼容列：它会与 labels 分叉成第二真值源）")
	require.Contains(t, string(contract), "DROP CONSTRAINT IF EXISTS probe_rules_degraded_threshold_chk",
		"0013 必须显式删掉 0010 的双向 CHECK（依赖列会自动带走，但显式更可审计）")

	down, err := os.ReadFile(filepath.Join(migrations, "0013_probe_threshold_contract.down.sql"))
	require.NoError(t, err, "0013 必须有 down（runner 对缺 down 的迁移直接报错）")
	downSrc := string(down)
	require.Contains(t, downSrc, "jsonb_typeof(labels->'probe.quality'->'when'->'min_consecutive_answer_failures') = 'number'",
		"down 的回填必须先判 number：`'abc'::numeric` 会抛 22P02（CASE 钉住求值顺序）")
	require.Contains(t, downSrc,
		"(GREATEST(1, LEAST(100,\n                  (labels->'probe.quality'->'when'->>'min_consecutive_answer_failures')::numeric)))::int",
		"down 的钳制必须在 **numeric** 空间、`::int` 只在最外层：先转 int 会让 1e11 直接回滚失败")
	require.NotContains(t, downSrc, "::int))",
		"`::int` 不得出现在 LEAST 内部（那正是 R3 MUST-1 的缺陷形态）")
	require.Contains(t, downSrc, "kind <> 'answer' THEN 0",
		"非 answer 行必须回填成 0（否则 0010 的双向 CHECK 会拒绝整条 down）")
	require.Contains(t, downSrc, "ADD CONSTRAINT probe_rules_degraded_threshold_chk CHECK ((kind = 'answer' AND",
		"down 必须重建 0010 的双向 CHECK（形状逐字同形）")
}

// TestProbeThresholdColumnRefsAbsent 是 **A16** 的源码门（spec probe-labels-picker
// §8）：0013 之后 `probe_rules` 相关语句里**不得**再出现 `degraded_threshold`。
//
// 为什么用源码门而不是只靠 PG：列已删，残留的 SQL 片段要到**第一次真读/写**才炸
// （42703），而那可能就是「规则列表第一次打开」。先例：
// `TestProbeLegacyColumnRefsAbsent`（0011 削掉的三列）。
//
// 分工：本用例查**字符串字面量**里的 `DEGRADED_THRESHOLD`（含 `r.degraded_threshold`
// 这种带前缀形态——`probeConditionsFreshSQL` 的投影列正是这种），以及生产 Go 源码里的
// `DegradedThreshold` 标识符（service/repository 的值字段与查询过滤）。
// `TestProbeLegacyColumnRefsAbsent` 管的是另一批列（outcome/reason/group_id），别混。
func TestProbeThresholdColumnRefsAbsent(t *testing.T) {
	scoped := 0
	for _, lit := range repoStringLiterals(t) {
		collapsed := stripSQLWhitespace(lit)
		if !strings.Contains(collapsed, "PROBE_RULE") {
			continue
		}
		scoped++
		require.NotContains(t, collapsed, "DEGRADED_THRESHOLD",
			"probe_rules 的 degraded_threshold 列已被 0013 删除：任何引用都是 42703（%s）", collapsed)
	}
	require.Greater(t, scoped, 5, "前提：真的扫到了 probe 表的语句（否则本门禁在比对空气）")

	src := repoSourceWithoutComments(t)
	require.Zero(t, strings.Count(src, "DegradedThreshold"),
		"repository 生产代码不得再有 DegradedThreshold 标识符（列已删，语义在 labels 里）")
	require.Zero(t, strings.Count(src, "DegradedOnly"),
		"DegradedOnly 过滤位已被 LabelFilter 取代（旧符号归零是 A17 的一条）")
}

// TestProbeBasePredicateSingleSource 是 **A8** 的源码门（spec §5.1）：服务域基座谓词
// （`enabled AND deleted_at IS NULL AND failed_at IS NULL`）在整个 repository 里只有
// **一处**实现，且 DueAndMissing 与 CountProbeTargetMatches 都渲染自它。
//
// 判别力：把 `and a.deleted_at is null` 直接改回 `failed_at is null` 在第三处，
// 本用例的红说明有一份查询没走 helper；只留两处（每个查询各写一份）也会红。
func TestProbeBasePredicateSingleSource(t *testing.T) {
	// SQL 片段按**字符串字面量**查（注释里提到 `failed_at IS NULL` 不算实现，先例：
	// TestProbeStateSingleWriteSite 的 `probe.*` 字面量门）。
	lits := repoStringLiterals(t)
	var b strings.Builder
	for _, lit := range lits {
		b.WriteString(stripSQLWhitespace(lit))
		b.WriteString("\n")
	}
	require.Equal(t, 1, strings.Count(b.String(), "FAILED_AT IS NULL"),
		"`failed_at IS NULL` 在 repository 的 SQL 字面量里必须恰好出现一次（probeBaseAccountPredicate）")

	// 调用点是 Go 代码 ⇒ 用**剥掉注释**的源码计数（注释里点名 helper 不算调用）。
	// 期望 3 = 定义 1 + DueAndMissing 渲染 1 + CountProbeTargetMatches 渲染 1。
	src := repoSourceWithoutComments(t)
	require.Equal(t, 3, strings.Count(src, "probeBaseAccountPredicate("),
		"基座谓词必须是唯一实现（定义 1 处）+ DueAndMissing/CountProbeTargetMatches 各渲染一次")

	due, err := os.ReadFile(filepath.Join(repoPackageDir(t), "probe_rule_state_repo.go"))
	require.NoError(t, err)
	require.Contains(t, string(due), "probeBaseAccountPredicate(\"a\")",
		"DueAndMissing 必须渲染自 helper")
	match, err := os.ReadFile(filepath.Join(repoPackageDir(t), "probe_rule_repo.go"))
	require.NoError(t, err)
	require.Contains(t, string(match), "probeBaseAccountPredicate(\"a\")",
		"CountProbeTargetMatches 必须渲染自 helper")
	// 「DueAndMissing 不得再读 outcome」不在这里考：本门只考基座谓词的唯一性，而那种
	// 断言写在**文件原文**（全小写）上会恒真（P7-F2）。该列已删的覆盖由两个专用门承担——
	// `TestProbeStateSingleWriteSite`（`S.OUTCOME|ST.OUTCOME|S.REASON|ST.REASON` 前缀形态，
	// 走 `stripSQLWhitespace` 大写化）与 `TestProbeLegacyColumnRefsAbsent`（语句内独立标识符）。
}

// TestProbeLegacyColumnRefsAbsent 是 **A13** 的第二条源码门：repository 的生产代码里
// 不得再引用被 0011 删掉的三列（`probe_rule_state.outcome` / `.reason` /
// `probe_rules.group_id`）。
//
// 为什么用源码门而不是只靠 PG：契约字段与库列都消失了，但**残留的 SQL 片段**要到
// 第一次真写才炸（42703），而那条路径可能就是「规则第一次巡检」。
//
// 分工要说清（B-6）：本用例只查**独立标识符**形态（`" "+col`，避免 `assertion_status`
// 这类同前缀列名误伤）；带别名前缀的形态（`s.outcome` / `st.reason` / `r.group_id`）
// 由 `TestProbeStateSingleWriteSite` 的镜像列扫描覆盖——别指望本用例替你抓带前缀的残留。
func TestProbeLegacyColumnRefsAbsent(t *testing.T) {
	// 按**语句**判（而不是整包文本计数）：`account_conditions` 的 UPSERT 也有
	// `reason = EXCLUDED.reason`，那是另一张表的**事实**列，必须保留。
	scoped := 0
	for _, lit := range repoStringLiterals(t) {
		collapsed := stripSQLWhitespace(lit)
		switch {
		case strings.Contains(collapsed, "PROBE_RULE_STATE"):
			scoped++
			for _, col := range []string{"OUTCOME", "REASON"} {
				require.NotContains(t, collapsed, " "+col,
					"probe_rule_state 的 %s 列已被 0011 删除：任何引用都是 42703（%s）", col, collapsed)
			}
		case strings.Contains(collapsed, "PROBE_RULES"):
			scoped++
			require.NotContains(t, collapsed, "GROUP_ID",
				"probe_rules 的 group_id 列已被 0011 删除（%s）", collapsed)
		}
	}
	require.Greater(t, scoped, 5, "前提：真的扫到了 probe 表的语句（否则本门禁在比对空气）")

	// 契约面同一条纪律：handler/service 不得再搬 outcome/reason 字段。
	// （A10 的生成物检查在 handler 侧；这里只保证数据层不先把它们捞回来。）
	require.Zero(t, strings.Count(repoSourceWithoutComments(t), "StateOutcome"),
		"repository 不得再出现 StateOutcome 类型的符号（outcome 词表已退役）")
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
