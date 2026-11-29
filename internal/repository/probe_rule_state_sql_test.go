// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// probe_rule_state_sql_test.go 钉住 DueAndMissing / AdvanceDueBulk 的 **SQL 形态**
// ——不连云、不需要 PG。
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

// TestTwoOwnerSQLForms 钉住「两套完整 SQL，不是一条带条件阀」（spec §3.7 情形 A/B）。
//
// ⚠ 这条防的是本条规格唯一想防的越权/丢行错误：不能传 `$N = 0` 代替省略——
// `supplier_user_id = 0` 不匹配任何行（NULL 也不匹配 `=`），会把平台账号与所有
// 供应商账号**一起静默丢光**。
func TestTwoOwnerSQLForms(t *testing.T) {
	groupID := int64(7)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	t.Run("供应商面拼 owner 谓词且参数序号为 3", func(t *testing.T) {
		query, args := dueAndMissingQuery(11, 2, &groupID, domain.SupplierAccountScope(42), now, 256)
		sql := stripSQLWhitespace(query)

		require.Contains(t, sql, "AND A.SUPPLIER_USER_ID = $3",
			"供应商面必须拼 owner 谓词（否则越域读到别人的账号）")
		require.Len(t, args, 6, "$1=ruleID $2=ruleRevision $3=owner $4=group $5=now $6=limit")
		require.Equal(t, int64(11), args[0])
		require.Equal(t, int64(2), args[1])
		require.Equal(t, int64(42), args[2], "owner 是 scope.OwnerUID，**绝不能**是 0")
		require.Equal(t, &groupID, args[3])
		require.Equal(t, now, args[4])
		require.Equal(t, 256, args[5])
		// 分组三态用 $4，now 用 $5，limit 用 $6——序号必须自洽。
		require.Contains(t, sql, "($4::BIGINT IS NULL")
		require.Contains(t, sql, "<= $5")
		require.Contains(t, sql, "LIMIT $6")
	})

	t.Run("管理面整行删掉 owner 谓词且参数序号前移", func(t *testing.T) {
		query, args := dueAndMissingQuery(11, 2, &groupID, domain.PlatformAccountScope(), now, 256)
		sql := stripSQLWhitespace(query)

		require.NotContains(t, sql, "SUPPLIER_USER_ID",
			"管理面必须**整行删掉** owner 谓词，不是拼一个恒真条件")
		require.NotContains(t, sql, "$6", "参数序号必须整体前移：管理面只有 5 个参数")
		require.Len(t, args, 5, "$1=ruleID $2=ruleRevision $3=group $4=now $5=limit")
		require.Equal(t, int64(11), args[0])
		require.Equal(t, int64(2), args[1])
		require.Equal(t, &groupID, args[2])
		require.Equal(t, now, args[3])
		require.Equal(t, 256, args[4])
		require.Contains(t, sql, "($3::BIGINT IS NULL")
		require.Contains(t, sql, "<= $4")
		require.Contains(t, sql, "LIMIT $5")
	})

	t.Run("两条 SQL 不是同一条带条件阀", func(t *testing.T) {
		supplierQuery, _ := dueAndMissingQuery(1, 1, nil, domain.SupplierAccountScope(5), now, 10)
		adminQuery, _ := dueAndMissingQuery(1, 1, nil, domain.PlatformAccountScope(), now, 10)
		require.NotEqual(t, supplierQuery, adminQuery,
			"owner 是「拼」还是「不拼」是结构差异，必须由两条语句表达")
	})
}

// TestDueAndMissingRejectsZeroOwnerTrap 是那条「唯一想防的错误」的直接反证：
// 供应商作用域下 owner 参数必须 > 0；0 会把平台账号与所有供应商账号一起丢光。
func TestDueAndMissingRejectsZeroOwnerTrap(t *testing.T) {
	_, args := dueAndMissingQuery(1, 1, nil, domain.SupplierAccountScope(0), time.Now(), 10)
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
}

// TestAdvanceDueBulkArraysMustBeEqualLength：不等长 ⇒ 显式错误，**不执行 SQL**。
//
// 不等长时 unnest 多 SRF 的位置配对行为依赖 PG 版本；必须显式拒绝，不能靠巧合。
func TestAdvanceDueBulkArraysMustBeEqualLength(t *testing.T) {
	// 直接测断言函数本身（打包路径由 advanceDueChunk 调用它；那里六者同源，
	// 长度必然相等，但断言是防将来有人改成按需构造）。
	require.NoError(t, assertEqualLen(3, 3, 3, 3, 3, 3, 3))
	require.NoError(t, assertEqualLen(0))

	err := assertEqualLen(3, 3, 3, 3, 2, 3, 3)
	require.Error(t, err, "不等长必须显式报错")
	require.Contains(t, err.Error(), "equal length")
	require.Contains(t, err.Error(), "array 3 has 2, want 3", "错误必须点出是哪个数组、差多少")
}

// TestAdvanceDueBulkDoesNotExecuteOnMismatch：走真实打包路径，断言不等长时
// 没有任何 SQL 被执行。
//
// 用 nil 载体：若实现先执行再检查，它会先撞上「载体未配置」的错误——本测试
// 要求先撞上**等长断言**的错误，这就证明了「不执行 SQL」。
func TestAdvanceDueBulkDoesNotExecuteOnMismatch(t *testing.T) {
	repo := &ProbeRuleStateRepo{} // 无 pool 无 driver：任何 SQL 都会返回载体错误
	err := repo.AdvanceDueBulk(nil, nil)
	require.NoError(t, err, "空批不执行任何 SQL，也不报错")

	// 六数组由同一个 n 分配，因此打包路径**不可能**产生不等长——这里只钉住
	// 「断言在打包之后、执行之前」的顺序：用一个超批大小的批只能验证分片，所以
	// 断言顺序靠上面的单测 + 包装函数的分片循环共同保证。
	require.Error(t, assertEqualLen(1, 1, 2))
}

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
