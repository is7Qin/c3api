// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// probe_rule_state_pg_test.go 是 B1/B2 与 C4 的**行为面**锚点（真库）。
//
// 与 probe_rule_state_sql_test.go（结构面，无库）互补：那里钉「SQL 长什么样」，
// 这里钉「跑起来是什么结果」。只红一条说明错在结构或错在接线，两条都红才说明
// 实现真的错了。
//
// 全部用例在未配置测试库时由 pgtest 自行 skip（它统一守护 DSN 的读取面）。

// seedProbeRule 建一条平台规则（owner_uid=0）。
//
// targets 是三维选择器（空 = 该 owner 名下全部账号）；group_id 列不再被读写
// （0008 已把既有值回填进 targets.groups，见 TestProbeObserverMigration）。
func seedProbeRule(t *testing.T, repos *repository.Repository, name string,
	targets domain.ProbeTargets) domain.ProbeRule {
	t.Helper()
	ctx := domain.WithAccountScope(context.Background(), domain.PlatformAccountScope())
	rule, err := repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: name, Targets: targets, Model: "m", Prompt: "answer 21",
		ExpectRegex: `^21$`, Format: domain.FormatOpenAIChat, Kind: domain.ProbeKindAnswer,
		// 种子 label（`probe.quality=degraded`）现在是**规则声明的数据**：夹具显式声明它，
		// 后端不再有「answer 规则默认带种子」的隐式口径（spec §4.4）。
		Labels:    seedQualityLabels(3),
		IntervalS: 60, Enabled: true,
	})
	require.NoError(t, err)
	return rule
}

// dueTargets 是「按规则自己的选择器查候选」的常规调用（测试里几乎总是这么用）。
func dueTargets(rule domain.ProbeRule) domain.ProbeTargets { return rule.Targets }

// TestProbeRuleFirstProbeWithoutStateRow 是 **B1 的行为锚点**（spec §8.4b）：
// 状态表**空**、账号集合有 5 个 ⇒ DueAndMissing 返回 **5 行**，全部 HasState()==false。
//
// 若驱动表是状态表（旧 GetDueBatch 形态），这里返回 0 行 ⇒ 红。这就是「一条规则
// 刚建好、命中 1000 个账号、探测永远不发生且无报错」的现场复现。
func TestProbeRuleFirstProbeWithoutStateRow(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		seedPGAccount(t, repos, tpl.ID, name)
	}
	rule := seedProbeRule(t, repos, "r1", domain.ProbeTargets{})

	rows, err := repos.ProbeRuleStates.DueAndMissing(context.Background(),
		rule.ID, rule.Revision, rule.Targets, domain.PlatformAccountScope(), time.Now(), 256)
	require.NoError(t, err)
	require.Len(t, rows, 5, "状态表为空时，5 个账号必须全部入选（B1：驱动表是 accounts）")
	for _, row := range rows {
		require.False(t, row.HasState(),
			"首次探测：状态行未命中 ⇒ HasState 为假（判据是 st.identity_revision 为空；outcome 列已被 0011 删除）")
		require.Zero(t, row.ConsecutiveFailures)
		require.Zero(t, row.ConsecutiveAnswerFailures)
	}
}

// TestProbeRuleFirstProbeOrderedFirst：状态表里 3 个账号已到期、另 2 个**无行** ⇒
// 无行的 2 个排在结果**前两位**（-infinity 排最前，新账号不被老账号饿死）。
func TestProbeRuleFirstProbeOrderedFirst(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	// 先建 3 个「老」账号并写入已到期的状态行。
	var oldIDs []int64
	for _, name := range []string{"olda", "oldb", "oldc"} {
		a := seedPGAccount(t, repos, tpl.ID, name)
		oldIDs = append(oldIDs, a.ID)
	}
	rule := seedProbeRule(t, repos, "r1", domain.ProbeTargets{})
	for _, id := range oldIDs {
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: rule.ID, AccountID: id, IdentityRevision: 1, RuleRevision: rule.Revision, NextDueAt: now.Add(-time.Minute), ObservedAt: now.Add(-time.Hour),
		}))
	}
	// 再建 2 个「新」账号（没有状态行）。
	var newIDs []int64
	for _, name := range []string{"newa", "newb"} {
		a := seedPGAccount(t, repos, tpl.ID, name)
		newIDs = append(newIDs, a.ID)
	}

	rows, err := repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, rule.Targets,
		domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Len(t, rows, 5)

	isNew := map[int64]bool{newIDs[0]: true, newIDs[1]: true}
	require.True(t, isNew[rows[0].AccountID],
		"无状态行的账号必须排最前（-infinity < 任何真实 next_due_at）")
	require.True(t, isNew[rows[1].AccountID], "两个无状态行的账号必须占前两位")
	require.False(t, rows[0].HasState())
	require.False(t, rows[1].HasState())
	for _, row := range rows[2:] {
		require.True(t, row.HasState(), "后三位是已经到期、带着旧结论的老账号")
	}
}

// TestProbeRuleRevisionMismatchBecomesFirstProbe：状态行的 rule_revision 是**旧值**
// ⇒ 该账号以「无状态」入选（outcome 为空）。
//
// 若 revision 谓词只写在 UPDATE 的 WHERE、不在 LEFT JOIN 的 ON，该行会带着**旧结论**
// 入选 ⇒ 红。这是「改完 prompt 之后旧的连续答错 3 次立刻把账号标降智」的防线。
func TestProbeRuleRevisionMismatchBecomesFirstProbe(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	a := seedPGAccount(t, repos, tpl.ID, "acc")
	rule := seedProbeRule(t, repos, "r1", domain.ProbeTargets{})
	// 写一条「已答错 3 次」的旧结论，rule_revision 是当前-1。
	require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision - 1,
		ConsecutiveFailures: 3, ConsecutiveAnswerFailures: 3,
		NextDueAt: now.Add(-time.Minute), ObservedAt: now.Add(-time.Hour),
	}))

	rows, err := repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, rule.Targets,
		domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.False(t, rows[0].HasState(), "rule_revision 不匹配的行必须视为无记录（读侧挡）")
	require.Zero(t, rows[0].ConsecutiveAnswerFailures, "旧结论的计数不得带进来")
}

// TestProbeRuleIdentityRevisionMismatchBecomesFirstProbe：账号 identity_revision
// 变了 ⇒ 旧结论作废（读侧挡）。
func TestProbeRuleIdentityRevisionMismatchBecomesFirstProbe(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	a := seedPGAccount(t, repos, tpl.ID, "acc")
	rule := seedProbeRule(t, repos, "r1", domain.ProbeTargets{})
	// 写一条 identity_revision=1 的结论；然后把账号的 K 推进到 2。
	require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision, ConsecutiveFailures: 2, ConsecutiveAnswerFailures: 2,
		NextDueAt: now.Add(-time.Minute), ObservedAt: now.Add(-time.Second),
	}))
	setAccountIdentityRevision(t, a.ID, 2)

	rows, err := repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, rule.Targets,
		domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.False(t, rows[0].HasState(), "账号 K 变了 ⇒ 旧结论作废（视为无记录）")
	require.Equal(t, int64(2), rows[0].IdentityRevision)
}

// TestProbeRuleAdvanceDueBulkPerRowIdentityRevision 是 **B2 的行为锚点**：
// 一批 3 行，identity_revision 匹配时三行**都**被推进；把其中一行的现值改掉后，
// 那一行不再被推进（逐行谓词生效）。
//
// 若用单值 $6 过滤整批：三行里至多一行命中 ⇒ 第一批就红。
func TestProbeRuleAdvanceDueBulkPerRowIdentityRevision(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	var ids []int64
	for _, name := range []string{"acc1", "acc2", "acc3"} {
		a := seedPGAccount(t, repos, tpl.ID, name)
		ids = append(ids, a.ID)
	}
	rule := seedProbeRule(t, repos, "r1", domain.ProbeTargets{})
	// 三行的 identity_revision 都写成 1（账号现值也是 1，全部匹配）。
	oldDue := now.Add(-time.Minute)
	for _, id := range ids {
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: rule.ID, AccountID: id, IdentityRevision: 1, RuleRevision: rule.Revision, NextDueAt: oldDue, ObservedAt: now.Add(-time.Hour),
		}))
	}

	newDue := now.Add(5 * time.Minute)
	rows := make([]repository.AdvanceDue, 0, 3)
	for _, id := range ids {
		rows = append(rows, repository.AdvanceDue{
			RuleID: rule.ID, AccountID: id,
			RuleRevision:     rule.Revision,
			IdentityRevision: 1, // 与三行状态格一致 ⇒ 三行都应该命中
			NextDue:          newDue, Observed: now,
		})
	}
	_, err := repos.ProbeRuleStates.AdvanceDueBulk(ctx, rows)
	require.NoError(t, err)

	// 三行都必须被推进——单值过滤只会命中其中一行。
	for _, id := range ids {
		got := loadState(t, repos, rule.ID, id)
		require.WithinDuration(t, newDue, got.NextDueAt, time.Second,
			"三行的 identity_revision 都匹配 ⇒ 都必须被推进（account %d）", id)
	}

	// 把中间那行的状态行 identity_revision 改成 99（不匹配账号现值 1），
	// 再推进一次：它必须**不被**推进。
	require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: ids[1], IdentityRevision: 99, RuleRevision: rule.Revision, NextDueAt: oldDue, ObservedAt: now.Add(-time.Hour),
	}))
	secondDue := now.Add(9 * time.Minute)
	_, err = repos.ProbeRuleStates.AdvanceDueBulk(ctx, []repository.AdvanceDue{{
		RuleID: rule.ID, AccountID: ids[1],
		RuleRevision: rule.Revision, IdentityRevision: 1, // 与状态行的 99 不符
		NextDue: secondDue, Observed: now,
	}})
	require.NoError(t, err)
	got := loadState(t, repos, rule.ID, ids[1])
	require.WithinDuration(t, oldDue, got.NextDueAt, time.Second,
		"identity_revision 不匹配 ⇒ **不得**推进（逐行谓词生效）")

	// 而匹配的那两行照常推进。
	for _, id := range []int64{ids[0], ids[2]} {
		require.WithinDuration(t, newDue, loadState(t, repos, rule.ID, id).NextDueAt, time.Second)
	}
}

// TestProbeRuleAdvanceDueBulkPerRowRevisionReallyDiffers 是 **B2 的判别力锚点**
// （momus I5）：同一批里各行的 identity_revision **互不相同**。
//
// 为什么上面那条用例不够（已实测，不是推测）：它的三行 IdentityRevision 全是 1，
// 于是「逐行比较 v.identity_revision」与任何「先聚合成一个标量再比较」的形态
// （max / min / 首元素）在**输入上同值** ⇒ 输出逐位相同。实测把
// `s.identity_revision = v.identity_revision` 换成
// `s.identity_revision = (SELECT max(x) FROM unnest($4::bigint[]) x)` 后，
// 现有两条 AdvanceDueBulk 用例仍然全绿（报告「变异 D」）。
//
// momus 说的机制（「标量形态会先被参数个数检查挡住」）**不成立**：把数组本身当
// 标量用（`= $4::bigint[]`）确实会撞 SQLSTATE 42883，但 `(SELECT max(...))` 是
// 类型正确的标量，编译得过、也跑得起来，只是把逐行谓词悄悄退化成「整批共用一个
// revision」。
//
// 判别形状：三行 revision 互不相同（11/22/33），每条批只传**其中一行**的值。
//
//	逐行实现    ⇒ 恰好命中该行
//	标量实现    ⇒ 若标量取自别的行则命中 0 行；若聚合则可能命中错的那一行
//
// 因此断言必须同时钉住「该行被推进」与「另外两行没被推进」。只断言前者会被
// 「整批都推」的实现蒙对（identity_revision 全等时），只断言后者会被「什么都不推」
// 的实现蒙对。
func TestProbeRuleAdvanceDueBulkPerRowRevisionReallyDiffers(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	var ids []int64
	for _, name := range []string{"dist-a", "dist-b", "dist-c"} {
		a := seedPGAccount(t, repos, tpl.ID, name)
		ids = append(ids, a.ID)
	}
	rule := seedProbeRule(t, repos, "r-dist", domain.ProbeTargets{})

	// 三行状态格 revision 互不相同（11/22/33），都已到期。
	oldDue := now.Add(-time.Minute)
	for i, id := range ids {
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: rule.ID, AccountID: id,
			IdentityRevision: int64((i + 1) * 11), RuleRevision: rule.Revision, NextDueAt: oldDue, ObservedAt: now.Add(-time.Hour),
		}))
	}

	// 整批三行，每行传**自己**的 revision，且 next_due 各不相同——「推进了哪一行」
	// 因此能从值本身读出来。
	newDue := [3]time.Time{now.Add(5 * time.Minute), now.Add(6 * time.Minute), now.Add(7 * time.Minute)}
	rows := make([]repository.AdvanceDue, 0, 3)
	for i, id := range ids {
		rows = append(rows, repository.AdvanceDue{
			RuleID: rule.ID, AccountID: id, RuleRevision: rule.Revision,
			IdentityRevision: int64((i + 1) * 11),
			NextDue:          newDue[i], Observed: now,
		})
	}
	affected, err := repos.ProbeRuleStates.AdvanceDueBulk(ctx, rows)
	require.NoError(t, err)
	require.Equal(t, int64(3), affected, "三行各用自己的 revision 命中 ⇒ 影响行数恰为 3")
	for i, id := range ids {
		require.WithinDuration(t, newDue[i], loadState(t, repos, rule.ID, id).NextDueAt, time.Second,
			"revision 各不相同的三行，每行都必须用自己的值命中（account %d）", id)
	}

	// 只给中间那行发一条批（传它自己的 22）：只有它被推进。
	onlyDue := now.Add(9 * time.Minute)
	affected, err = repos.ProbeRuleStates.AdvanceDueBulk(ctx, []repository.AdvanceDue{{
		RuleID: rule.ID, AccountID: ids[1], RuleRevision: rule.Revision,
		IdentityRevision: 22,
		NextDue:          onlyDue, Observed: now,
	}})
	require.NoError(t, err)
	require.Equal(t, int64(1), affected, "只有 acc2 的状态行是 22 ⇒ 影响行数恰为 1（不是 3）")
	require.WithinDuration(t, onlyDue, loadState(t, repos, rule.ID, ids[1]).NextDueAt, time.Second,
		"传入 22 与 acc2 的状态行相同 ⇒ 必须命中")
	for _, i := range []int{0, 2} {
		require.WithinDuration(t, newDue[i], loadState(t, repos, rule.ID, ids[i]).NextDueAt, time.Second,
			"account %d 的状态行 revision 不是 22 ⇒ **不得**被这条批命中", ids[i])
	}

	// 反向：传一个**任何行都没有**的 revision ⇒ 命中 0 行。这是标量聚合实现最可能
	// 蒙对的地方（max 取到 33、min 取到 11），必须有一条「谁都不匹配」钉住它。
	affected, err = repos.ProbeRuleStates.AdvanceDueBulk(ctx, []repository.AdvanceDue{{
		RuleID: rule.ID, AccountID: ids[0], RuleRevision: rule.Revision,
		IdentityRevision: 99,
		NextDue:          now.Add(30 * time.Minute), Observed: now,
	}})
	require.NoError(t, err)
	require.Zero(t, affected, "revision 与状态行不符 ⇒ 影响行数必须为 0（fencing 的本职）")
	require.WithinDuration(t, newDue[0], loadState(t, repos, rule.ID, ids[0]).NextDueAt, time.Second,
		"命中 0 行 ⇒ 到期时刻不变")
}

// TestProbeRuleAdvanceDueBulkSameRevisionHitsAll 是上一条的**对照组**：
// 三行 identity_revision **全相同**时整批都要命中。
//
// 两条合起来才夹住「逐行」：全相同 ⇒ 全命中（排除「只推一行」的实现）；
// 各不相同 ⇒ 各按自己的值命中（排除「整批共用一个标量」的实现）。单独任何一条
// 都会被某种错误实现蒙对，这就是原来那条用例判别力为零的原因。
func TestProbeRuleAdvanceDueBulkSameRevisionHitsAll(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	var ids []int64
	for _, name := range []string{"same-a", "same-b", "same-c"} {
		a := seedPGAccount(t, repos, tpl.ID, name)
		ids = append(ids, a.ID)
	}
	rule := seedProbeRule(t, repos, "r-same", domain.ProbeTargets{})

	oldDue := now.Add(-time.Minute)
	for _, id := range ids {
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: rule.ID, AccountID: id, IdentityRevision: 5, RuleRevision: rule.Revision, NextDueAt: oldDue, ObservedAt: now.Add(-time.Hour),
		}))
	}

	newDue := now.Add(4 * time.Minute)
	rows := make([]repository.AdvanceDue, 0, 3)
	for _, id := range ids {
		rows = append(rows, repository.AdvanceDue{
			RuleID: rule.ID, AccountID: id, RuleRevision: rule.Revision,
			IdentityRevision: 5, NextDue: newDue, Observed: now,
		})
	}
	affected, err := repos.ProbeRuleStates.AdvanceDueBulk(ctx, rows)
	require.NoError(t, err)
	require.Equal(t, int64(3), affected, "三行 revision 全相同 ⇒ 影响行数恰为 3（不是 1）")
	for _, id := range ids {
		require.WithinDuration(t, newDue, loadState(t, repos, rule.ID, id).NextDueAt, time.Second,
			"三行 revision 全相同 ⇒ 三行都必须命中（account %d）", id)
	}
}

// TestProbeRuleAdvanceDueBulkOnlyTouchesSchedule：批量推进**只**改 next_due_at /
// observed_at，不动判定列。
func TestProbeRuleAdvanceDueBulkOnlyTouchesSchedule(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	a := seedPGAccount(t, repos, tpl.ID, "acc")
	rule := seedProbeRule(t, repos, "r1", domain.ProbeTargets{})
	require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision, ConsecutiveFailures: 2, ConsecutiveAnswerFailures: 2,
		NextDueAt: now.Add(-time.Minute), ObservedAt: now.Add(-time.Hour),
	}))

	newDue := now.Add(10 * time.Minute)
	affected, err := repos.ProbeRuleStates.AdvanceDueBulk(ctx, []repository.AdvanceDue{{
		RuleID: rule.ID, AccountID: a.ID, RuleRevision: rule.Revision, IdentityRevision: 1,
		NextDue: newDue, Observed: now,
	}})
	require.NoError(t, err)
	require.Equal(t, int64(1), affected, "单行批命中 ⇒ 影响行数 1")

	got := loadState(t, repos, rule.ID, a.ID)
	require.WithinDuration(t, newDue, got.NextDueAt, time.Second)
	require.WithinDuration(t, now, got.ObservedAt, time.Second)
	require.Equal(t, domain.ProbeConditionStatusUnknown, got.AssertionStatus,
		"推进到期时刻不得改事实列（SaveState 才是唯一写点）")
	require.Equal(t, 2, got.ConsecutiveFailures)
	require.Equal(t, 2, got.ConsecutiveAnswerFailures)
}

// TestProbeRuleSkipAdvancesNextDue 是**饥饿环的锚点**（spec §8.3）：
// AdvanceDueBulk 让 next_due_at 真的推到未来 ⇒ 下一 tick 该账号不再入选。
func TestProbeRuleSkipAdvancesNextDue(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	a := seedPGAccount(t, repos, tpl.ID, "acc")
	rule := seedProbeRule(t, repos, "r1", domain.ProbeTargets{})
	// 先让它有一条已到期的状态行。
	require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision, NextDueAt: now.Add(-time.Minute), ObservedAt: now.Add(-time.Hour),
	}))
	before, err := repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, rule.Targets,
		domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Len(t, before, 1, "到期 ⇒ 入选")

	affected, err := repos.ProbeRuleStates.AdvanceDueBulk(ctx, []repository.AdvanceDue{{
		RuleID: rule.ID, AccountID: a.ID, RuleRevision: rule.Revision, IdentityRevision: 1,
		NextDue: now.Add(30 * time.Second), Observed: now,
	}})
	require.NoError(t, err)
	require.Equal(t, int64(1), affected, "前提：推进真的命中了一行（不是靠「什么都没发生」凑出下面的空集）")

	after, err := repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, rule.Targets,
		domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Empty(t, after, "被跳过并推进 next_due_at 之后，同 tick 不得再次入选（否则是饥饿环）")
}

// TestProbeRuleSaveStateOverwrites：状态格是**覆盖写**（只有一行，不存历史）。
func TestProbeRuleSaveStateOverwrites(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	a := seedPGAccount(t, repos, tpl.ID, "acc")
	rule := seedProbeRule(t, repos, "r1", domain.ProbeTargets{})
	for i := 1; i <= 3; i++ {
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision, ConsecutiveFailures: i, ConsecutiveAnswerFailures: i,
			NextDueAt: now.Add(time.Duration(i) * time.Minute), ObservedAt: now,
		}))
	}
	got := loadState(t, repos, rule.ID, a.ID)
	require.Equal(t, 3, got.ConsecutiveFailures, "覆盖写：只留最新结论")
	require.Equal(t, map[string]string{"probe.quality": "degraded"}, got.Labels.Match(got),
		"连续答错 3 次 ⇒ 命中规则声明的种子 label（判据由行带回的声明求值）")
}

// TestProbeRuleLabelsPersist 是 labels 在**数据层**的往返与兜底（spec §4.1 U1）。
//
// 它接棒退役的 `TestProbeRuleDegradedThresholdCHECK`：那条钉的列与双向 CHECK 已被
// 0013 物理删除，但「非法存储形状必须被挡住」这条职责**不能没有归属**——只是判据从
// 「阈值的区间」变成了「labels 是不是 object」：
//   - 写面（Create/Update）经 `domain.MarshalLabels`，永远产出 object ⇒ 合法；
//   - 绕过写面的路径（手改 SQL）只能被 0012 的 shape CHECK 挡住——逐键形状无法用
//     静态 CHECK 表达（键是动态的），那一半由 domain.ParseLabels + service 400 承担，
//     落不到库里的脏值表现为 `LabelsCorrupt`（见 TestProbeRuleLabelsCorruptRow）。
//
// 判别力：把 0012 的 CHECK 删掉 ⇒ 第二个子用例红；把 labels 从 SELECT 列里漏掉 ⇒
// 第一个子用例红（读回恒 `{}`）。
func TestProbeRuleLabelsPersist(t *testing.T) {
	repos := newPGRepos(t)
	ctx := domain.WithAccountScope(context.Background(), domain.PlatformAccountScope())

	labels := domain.ProbeLabels{
		"probe.quality": {Value: "degraded", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinConsecutiveAnswerFailures: 3}},
		"probe.slow": {Value: "slow", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinLatencyMS: 1500}},
	}
	created, err := repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: "r-labels", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
		Kind: domain.ProbeKindAnswer, Labels: labels,
	})
	require.NoError(t, err)
	require.Equal(t, labels, created.Labels, "labels 必须真的落库并读回（迁移列 + SELECT 列）")
	require.False(t, created.LabelsCorrupt)

	// 更新路径同样往返（UPDATE 显式绑定 labels 列）。
	updated, err := repos.ProbeRules.UpdateProbeRule(ctx, created.ID, domain.ProbeRule{
		Name: "r-labels", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
		Kind: domain.ProbeKindAnswer,
		Labels: domain.ProbeLabels{"probe.slow": {Value: "very-slow", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinLatencyMS: 3000}}},
	})
	require.NoError(t, err)
	require.Equal(t, domain.ProbeLabels{"probe.slow": {Value: "very-slow",
		When: domain.ProbeLabelWhen{domain.ProbeLabelFactMinLatencyMS: 3000}}}, updated.Labels,
		"UPDATE 必须改写整份声明（不是合并）")

	// DB 兜底：手改 SQL 写入非 object 必须被 0012 的 shape CHECK 拒绝。
	pool := probeRuleFixturePool(t)
	for _, bad := range []string{`'null'`, `'[]'`, `'5'`} {
		_, err = pool.Exec(ctx,
			`UPDATE public.probe_rules SET labels = `+bad+`::jsonb WHERE id = $1`, created.ID)
		require.Error(t, err, "labels 必须是 jsonb object：%s 必须被 shape CHECK 拒绝", bad)
		require.Contains(t, err.Error(), "probe_rules_labels_shape_chk")
	}
}

// TestProbeRuleLabelsCorruptRow 是**脏值可达**的证据：shape CHECK 只兜「是个 object」，
// 逐键形状（spec 为 null/数字/数组、when 非 object、未知事实、阈值 <1）无法用静态
// CHECK 表达 ⇒ 一个「顶层合法、内层脏」的行**真的能存进库**，读面必须把它变成
// `LabelsCorrupt`（而不是 500、也不是静默当成无 label）。
//
// 判别力：`scanProbeRuleRow` 若把 `ParseLabels` 的错误吞掉 ⇒ LabelsCorrupt 断言红；
// 若把 Labels 折成 `{}` 而不置位 ⇒ 行为面（保存/测试）会静默放行一条读不懂的规则。
func TestProbeRuleLabelsCorruptRow(t *testing.T) {
	repos := newPGRepos(t)
	ctx := domain.WithAccountScope(context.Background(), domain.PlatformAccountScope())

	created, err := repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: "r-dirty", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
		Kind: domain.ProbeKindAnswer, Labels: seedQualityLabels(3),
	})
	require.NoError(t, err)

	for _, dirty := range []struct {
		name string
		json string
		why  string
	}{
		{"spec 是 null", `{"probe.quality": null}`, "null spec 走 `?` 全 false ⇒ 无类型门时会命中所有行"},
		{"spec 是数字", `{"probe.quality": 3}`, "标量 spec 同上"},
		{"when 非 object", `{"probe.quality":{"value":"degraded","when":"oops"}}`,
			"(a)/(c) 两面的 jsonb_typeof(when) 门就是为它而写"},
		{"when 阈值是字符串", `{"probe.quality":{"value":"degraded","when":{"min_latency_ms":"abc"}}}`,
			"`'abc'::numeric` 是 22P02 ⇒ 没有类型门时整页 500"},
		{"未知事实键", `{"probe.quality":{"value":"degraded","when":{"min_failures":3}}}`,
			"词表封闭：未知键必须被拒绝（不是「忽略这一条」）"},
		{"阈值 0", `{"probe.quality":{"value":"degraded","when":{"min_consecutive_failures":0}}}`,
			"0 让判据恒真 ⇒ label 命中每一行"},
	} {
		t.Run(dirty.name, func(t *testing.T) {
			_, err := probeRuleFixturePool(t).Exec(ctx,
				`UPDATE public.probe_rules SET labels = $2::jsonb WHERE id = $1`, created.ID, dirty.json)
			require.NoError(t, err, "顶层是 object ⇒ shape CHECK 放行（这就是脏值可达的原因：%s）", dirty.why)

			got, err := repos.ProbeRules.GetProbeRule(ctx, created.ID)
			require.NoError(t, err, "脏 labels 不得让整次读取失败（坏规则必须能被看见、被修掉）")
			require.True(t, got.Rule.LabelsCorrupt, "解析失败必须置位 LabelsCorrupt（否则行为面静默放行）")
			require.NotNil(t, got.LabelsErr, "LabelsErr 必须随行携带（worker 据此跳过并计数）")
			require.Empty(t, got.Rule.Labels, "解析失败 ⇒ Labels 置空（Match 因此不产出任何 label）")
		})
	}
}

// TestProbeRuleIntervalCHECK：DB 级 CHECK 挡住 interval_s < 60。
func TestProbeRuleIntervalCHECK(t *testing.T) {
	repos := newPGRepos(t)
	ctx := domain.WithAccountScope(context.Background(), domain.PlatformAccountScope())
	_, err := repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: "r", Model: "m", Prompt: "p", IntervalS: 4, Enabled: true,
		// labels 必须合法，否则先撞的是别的约束（那条错误信息完全不同）。
		Kind: domain.ProbeKindAnswer,
	})
	require.Error(t, err, "interval_s < 60 必须被 DB CHECK 挡住（它是 jitter 除零的第一道闸）")
	require.Contains(t, err.Error(), "probe_rules_interval_s_min")
}

// TestProbeRuleStateCascadesOnAccountDelete：账号硬删 ⇒ 状态行一起消失。
//
// 否则状态格里留下一个永远不更新、也不报错的幽灵行。
func TestProbeRuleStateCascadesOnAccountDelete(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	a := seedPGAccount(t, repos, tpl.ID, "acc")
	rule := seedProbeRule(t, repos, "r1", domain.ProbeTargets{})
	require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision, NextDueAt: now, ObservedAt: now,
	}))
	// 软删不触发外键（行还在）；硬删才触发。
	hardDeleteAccount(t, a.ID)

	rows, _, err := repos.ProbeRuleStates.ListProbeRuleStates(ctx, repository.ProbeRuleStateQuery{Limit: 10})
	require.NoError(t, err)
	require.Empty(t, rows, "账号硬删后状态行必须级联消失")
}

// TestProbeRuleDeletesCascade：删规则 ⇒ 状态行一起消失。
func TestProbeRuleDeletesCascade(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := domain.WithAccountScope(context.Background(), domain.PlatformAccountScope())
	now := time.Now()

	a := seedPGAccount(t, repos, tpl.ID, "acc")
	rule := seedProbeRule(t, repos, "r1", domain.ProbeTargets{})
	require.NoError(t, repos.ProbeRuleStates.SaveState(context.Background(), domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision, NextDueAt: now, ObservedAt: now,
	}))
	accounts, err := repos.DeleteProbeRule(ctx, rule.ID)
	require.NoError(t, err)
	require.Equal(t, []int64{a.ID}, accounts, "删除必须回传它删除前的历史命中集")

	rows, _, err := repos.ProbeRuleStates.ListProbeRuleStates(context.Background(),
		repository.ProbeRuleStateQuery{Limit: 10})
	require.NoError(t, err)
	require.Empty(t, rows, "删规则后状态行必须级联消失")
}

// TestProbeRuleStateListProjectsNames：状态格必须带回规则名与账号名。
//
// 为什么这条不是「顺手加个字段」：状态格的用途是「一眼看出哪个账号降智」。
// 行标只有 #accountID 时，管理员还得记 id 再去账号页查——那层摩擦正是这张表
// 要消掉的东西。名字靠 JOIN 取得，JOIN 写错（或在投影里漏扫）会让它静默为空串，
// 界面照常渲染、只是每行都显示空白，没有任何报错。
func TestProbeRuleStateListProjectsNames(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	a := seedPGAccount(t, repos, tpl.ID, "named-acc")
	rule := seedProbeRule(t, repos, "named-rule", domain.ProbeTargets{})
	require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision, NextDueAt: now, ObservedAt: now,
	}))

	rows, _, err := repos.ProbeRuleStates.ListProbeRuleStates(ctx,
		repository.ProbeRuleStateQuery{Limit: 10})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "named-rule", rows[0].RuleName, "状态格必须带回规则名（JOIN probe_rules）")
	require.Equal(t, a.Name, rows[0].AccountName, "状态格必须带回账号名（LEFT JOIN accounts）")
	require.NotEmpty(t, rows[0].AccountName, "账号名不得为空串——为空时界面每行都是空白且不报错")
}

// dueAccountIDs 把候选行压成账号 id 集合（顺序无关的断言用）。
func dueAccountIDs(rows []repository.DueRow) []int64 {
	out := make([]int64, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.AccountID)
	}
	return out
}

// dueForTargetsSeq 让夹具规则名唯一（probe_rules 的 (owner_uid,name) 唯一索引）。
var dueForTargetsSeq int

// dueForTargets 用给定选择器查候选（每次临时建一条规则，规则本身不参与断言）。
func dueForTargets(t *testing.T, repos *repository.Repository, name string,
	targets domain.ProbeTargets, scope domain.AccountScope, now time.Time) []int64 {
	t.Helper()
	ctx := domain.WithAccountScope(context.Background(), scope)
	// 规则名在同一 owner 下唯一（probe_rules_owner_name），夹具里用递增后缀避开撞名。
	dueForTargetsSeq++
	rule, err := repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: fmt.Sprintf("%s-%d", name, dueForTargetsSeq), Targets: targets, Model: "m", Prompt: "p",
		ExpectRegex: `^21$`, Format: domain.FormatOpenAIChat, Kind: domain.ProbeKindAnswer,
		IntervalS: 60, Enabled: true,
	})
	require.NoError(t, err)
	rows, err := repos.ProbeRuleStates.DueAndMissing(context.Background(),
		rule.ID, rule.Revision, rule.Targets, scope, now, 256)
	require.NoError(t, err)
	return dueAccountIDs(rows)
}

// TestProbeTargetsSelection 是 **A1** 的锚点：三维选择器的 AND/OR 语义。
//
// 夹具形状（每格都为了让某条断言能区分「AND」与「OR」）：
//
//	a1: tpl1, groups{g1}      a2: tpl1, groups{g1,g2}
//	a3: tpl2, groups{}        a4: tpl1, groups{g2}
//
// 维度内 OR（a1/a2 同组、a2/a4 不同组）、维度间 AND（groups[g1] AND accounts[a2,a4]
// 只剩 a2）、三维皆空 = 全部（4 个）。任何把「维度间」写成 OR 的实现都会让
// 「groups[g1] AND accounts[a2,a4]」多出 a4 ⇒ 红。
func TestProbeTargetsSelection(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	now := time.Now()

	tpl1 := seedPGTemplate(t, repos)
	tpl2, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "t2", BaseURL: "https://u2/v1",
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	g1 := seedPGGroup(t, repos, "g1")
	g2 := seedPGGroup(t, repos, "g2")

	a1 := seedPGAccount(t, repos, tpl1.ID, "a1")
	a2 := seedPGAccount(t, repos, tpl1.ID, "a2")
	a3 := seedPGAccount(t, repos, tpl2.ID, "a3")
	a4 := seedPGAccount(t, repos, tpl1.ID, "a4")
	require.NoError(t, repos.SetAccountGroups(ctx, a1.ID, []int64{g1.ID}))
	require.NoError(t, repos.SetAccountGroups(ctx, a2.ID, []int64{g1.ID, g2.ID}))
	require.NoError(t, repos.SetAccountGroups(ctx, a4.ID, []int64{g2.ID}))

	all := []int64{a1.ID, a2.ID, a3.ID, a4.ID}
	cases := []struct {
		name    string
		targets domain.ProbeTargets
		want    []int64
	}{
		{
			name:    "三维皆空 = 该 owner 作用域内全部账号",
			targets: domain.ProbeTargets{},
			want:    all,
		},
		{
			name:    "仅 groups：维度内 OR",
			targets: domain.ProbeTargets{Groups: []int64{g1.ID, g2.ID}},
			want:    []int64{a1.ID, a2.ID, a4.ID},
		},
		{
			name:    "仅 groups（单值）",
			targets: domain.ProbeTargets{Groups: []int64{g2.ID}},
			want:    []int64{a2.ID, a4.ID},
		},
		{
			name:    "仅 templates",
			targets: domain.ProbeTargets{Templates: []int64{tpl2.ID}},
			want:    []int64{a3.ID},
		},
		{
			name:    "仅 accounts：维度内 OR",
			targets: domain.ProbeTargets{Accounts: []int64{a1.ID, a3.ID}},
			want:    []int64{a1.ID, a3.ID},
		},
		{
			name:    "groups AND accounts（维度间 AND）",
			targets: domain.ProbeTargets{Groups: []int64{g1.ID}, Accounts: []int64{a2.ID, a4.ID}},
			want:    []int64{a2.ID},
		},
		{
			name:    "templates AND accounts",
			targets: domain.ProbeTargets{Templates: []int64{tpl1.ID}, Accounts: []int64{a3.ID, a4.ID}},
			want:    []int64{a4.ID},
		},
		{
			name: "三维同时生效",
			targets: domain.ProbeTargets{
				Groups: []int64{g2.ID}, Templates: []int64{tpl1.ID}, Accounts: []int64{a3.ID, a4.ID},
			},
			want: []int64{a4.ID},
		},
		{
			name:    "交集为空 ⇒ 0 个（不是退回全部）",
			targets: domain.ProbeTargets{Groups: []int64{g1.ID}, Templates: []int64{tpl2.ID}},
			want:    nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := dueForTargets(t, repos, "r-"+tc.name, tc.targets,
				domain.PlatformAccountScope(), now)
			require.ElementsMatch(t, tc.want, got)
		})
	}

	// 选择器在库里是**规范形**（去重升序）：同一条规则读回来必须稳定。
	rule, err := repos.ProbeRules.GetProbeRule(ctx, seedProbeRule(t, repos, "canon",
		domain.ProbeTargets{Groups: []int64{g2.ID, g1.ID, g2.ID}}).ID)
	require.NoError(t, err)
	require.Equal(t, []int64{g1.ID, g2.ID}, rule.Rule.Targets.Groups, "读面必须返回规范形（去重升序）")
	require.False(t, rule.Rule.TargetsCorrupt)
	require.NoError(t, rule.TargetsErr)
}

// TestProbeTargetsSoftDeleted 是 **A2** 的 fail-closed 锚点（U2 裁决）：
// 软删的分组/模板、不存在的 id ⇒ 命中 0，**绝不**退化成「该 owner 全部账号」。
//
// 为什么这条最贵：退化会静默放大探测范围与成本（旧 worker 的行为），而界面上
// 看不出任何异常——列表照旧显示规则，只是它在探全市所有账号。
func TestProbeTargetsSoftDeleted(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	now := time.Now()

	tpl1 := seedPGTemplate(t, repos)
	tpl2, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "t2", BaseURL: "https://u2/v1",
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	g1 := seedPGGroup(t, repos, "g1")
	g2 := seedPGGroup(t, repos, "g2")
	a1 := seedPGAccount(t, repos, tpl1.ID, "a1")
	a2 := seedPGAccount(t, repos, tpl1.ID, "a2")
	a3 := seedPGAccount(t, repos, tpl2.ID, "a3")
	require.NoError(t, repos.SetAccountGroups(ctx, a1.ID, []int64{g1.ID}))
	// a2 同时在 g1 与 g2：软删 g1 之后「混合选择器」只靠 g2 命中它，用来证明
	// 坏 id 是**被忽略**而不是把整条谓词短路成 false（也不退化成「全部账号」）。
	require.NoError(t, repos.SetAccountGroups(ctx, a2.ID, []int64{g1.ID, g2.ID}))

	// 前提：软删之前 groups[g1] 命中 2 个（否则下面的「0 个」是空话）。
	require.Equal(t, []int64{a1.ID, a2.ID}, dueForTargets(t, repos, "before",
		domain.ProbeTargets{Groups: []int64{g1.ID}}, domain.PlatformAccountScope(), now))

	// —— 软删分组（业务动词 DeleteGroup 只置 deleted_at，account_groups 行仍在）——
	require.NoError(t, repos.Groups.DeleteGroup(ctx, g1.ID))
	got, err := repos.Groups.GetGroup(ctx, g1.ID)
	require.NoError(t, err)
	require.NotNil(t, got.DeletedAt, "前提：走的是软删路径")

	require.Empty(t, dueForTargets(t, repos, "after-soft-group",
		domain.ProbeTargets{Groups: []int64{g1.ID}}, domain.PlatformAccountScope(), now),
		"软删分组必须命中 0 个账号（fail-closed），绝不退化成「全部账号」")
	require.Equal(t, []int64{a2.ID},
		dueForTargets(t, repos, "after-soft-group-mixed",
			domain.ProbeTargets{Groups: []int64{g1.ID, g2.ID}}, domain.PlatformAccountScope(), now),
		"混合选择器里软删的 id 被静默忽略，仍然存活的 id 照常生效")

	// —— 软删模板 ——
	require.Equal(t, []int64{a3.ID}, dueForTargets(t, repos, "before-soft-tpl",
		domain.ProbeTargets{Templates: []int64{tpl2.ID}}, domain.PlatformAccountScope(), now))
	require.NoError(t, repos.Templates.DeleteTemplate(ctx, tpl2.ID))
	require.Empty(t, dueForTargets(t, repos, "after-soft-tpl",
		domain.ProbeTargets{Templates: []int64{tpl2.ID}}, domain.PlatformAccountScope(), now),
		"软删模板必须命中 0 个账号（account 行仍指向它）")

	// —— 不存在的 id（三个维度各一条）——
	for _, targets := range []domain.ProbeTargets{
		{Groups: []int64{987654}},
		{Templates: []int64{987654}},
		{Accounts: []int64{987654}},
	} {
		require.Empty(t, dueForTargets(t, repos, "missing", targets,
			domain.PlatformAccountScope(), now), "不存在的 id 必须命中 0（fail-closed）: %+v", targets)
	}
}

// TestProbeTargetsCrossTenant 是 **A2** 的越域锚点：供应商面的选择器只在**自己的**
// 账号集里求解。别人/平台的分组、模板、账号 id 一律「命中 0」，不泄露存在性（§6）。
func TestProbeTargetsCrossTenant(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	now := time.Now()

	tpl := seedPGTemplate(t, repos)
	g := seedPGGroup(t, repos, "shared-group")
	platform := seedPGAccount(t, repos, tpl.ID, "platform")
	mine := seedPGAccount(t, repos, tpl.ID, "mine")
	other := seedPGAccount(t, repos, tpl.ID, "other")
	setAccountSupplier(t, mine.ID, 42)
	setAccountSupplier(t, other.ID, 99)
	for _, id := range []int64{platform.ID, mine.ID, other.ID} {
		require.NoError(t, repos.SetAccountGroups(ctx, id, []int64{g.ID}))
	}
	scope := domain.SupplierAccountScope(42)

	// 三维空：供应商 42 只看自己的账号。
	require.Equal(t, []int64{mine.ID},
		dueForTargets(t, repos, "supplier-all", domain.ProbeTargets{}, scope, now))

	// 同一分组里有三个 owner 的账号：供应商面仍只看到自己的那个。
	require.Equal(t, []int64{mine.ID},
		dueForTargets(t, repos, "supplier-group", domain.ProbeTargets{Groups: []int64{g.ID}}, scope, now))

	// 模板是共享的（同模板不同 owner 的账号）：仍只看到自己的。
	require.Equal(t, []int64{mine.ID},
		dueForTargets(t, repos, "supplier-tpl", domain.ProbeTargets{Templates: []int64{tpl.ID}}, scope, now))

	// 显式点名别人的账号 / 平台账号 ⇒ 0 个（fail-closed，且不泄露存在性）。
	require.Empty(t, dueForTargets(t, repos, "supplier-other-acc",
		domain.ProbeTargets{Accounts: []int64{other.ID, platform.ID}}, scope, now),
		"供应商面点名他人/平台账号必须命中 0（不得因 id 存在而返回行）")

	// 管理面同一选择器看到全部三个（对照：上面的 0 是作用域造成的，不是谓词写漏）。
	require.ElementsMatch(t, []int64{platform.ID, mine.ID, other.ID},
		dueForTargets(t, repos, "admin-group", domain.ProbeTargets{Groups: []int64{g.ID}},
			domain.PlatformAccountScope(), now))
}

// TestLabelsSQLMatchesDomain 是 **A7** 的锚点（spec probe-labels-picker §8）：同一份
// label 判据有两种落地形态——
//
//	(a) states 列表的 `label=key=value` 过滤：SQL 谓词 `probeLabelFilterPredicate`
//	(b) states 列表的 `labels` 投影：Go 的 `domain.ProbeLabels.Match`
//	(c) `/accounts/{id}/conditions` 的 labels：fresh 行源上的 LATERAL（第三个 SQL 形态）
//
// 三者的命中集合必须**逐行相等**。分叉时谁都不报错：列表说「这几格降智」而账号条件说
// 「那几格」，现场只能靠人眼对账。
//
// 夹具刻意覆盖四类最容易写错的格（每条都对应一次真库证伪）：
//   - **kind 前置项**：ruleC 是 reachability 规则，却带着人工构造的陈旧 answer 计数 5。
//     计数在非 answer 规则上**保持前值**（domain.Observe 的初值取 prev），所以「非 answer
//     的计数器恒 0」是假的；没有 `kind='answer'` 前置项时它会命中（真库实测 t → f）。
//   - **阈值边界**：ruleA 的阈值是 1，`0 >= 1` 反例（a2）必须不命中——阈值 0 会让判据
//     恒真，那是「看起来更宽松的配置把标识变成噪声」。
//   - **AND 关系**：ruleF 同时要求两个事实，缺一格的格（f1）必须不命中。
//   - **脏 spec**：ruleDirtyNull/ruleDirtyWhen/ruleDirtyNum 的 labels 顶层是 object 但内层
//     非法（spec 为 null、when 是字符串、阈值是字符串）——它们**真的能入库**（0012 的
//     CHECK 只兜 object），四个类型门就是为它们写的；Go 侧对应 `LabelsCorrupt`（Labels
//     置空 ⇒ Match 不产出）。ruleDirtyNum 专钉 ④ `jsonb_typeof(...)='number'` 门在 `(a)`
//     面上的失效模式（**500**，不是 fail-open）：删掉那道门 ⇒ 过滤整页 22P02（P7 整支
//     评审 O-1——此前 `(a)` 面这道门**没有**任何断言能杀，删掉整包照旧绿）。
//     ⚠ 这三格必须挂在**没有竞争声明**的账号上（a2 / wDirty / wDirtyNum）：`(c)` 支路按
//     **账号聚合后的 map** 对撞，脏格若和一条合法产出同 key/value 的规则同账号，伪命中会
//     被折叠成健康值 ⇒ 只删 `(c)` 的 when 门时用例照旧绿（B 裁 I-2 实测）。
func TestLabelsSQLMatchesDomain(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	a1 := seedPGAccount(t, repos, tpl.ID, "lab-a1")    // answer caf=1 ⇒ 命中 A
	a2 := seedPGAccount(t, repos, tpl.ID, "lab-a2")    // answer caf=0 ⇒ 不命中（另挂脏 ruleDirtyNull：无竞争声明）
	b2 := seedPGAccount(t, repos, tpl.ID, "lab-b2")    // answer caf=2，B 阈值 3 ⇒ 不命中
	b3 := seedPGAccount(t, repos, tpl.ID, "lab-b3")    // answer caf=3 ⇒ 命中 B
	c5 := seedPGAccount(t, repos, tpl.ID, "lab-c5")    // reachability + 陈旧 caf=5 ⇒ **不命中**
	dOK := seedPGAccount(t, repos, tpl.ID, "lab-d-ok") // latency 1500 ⇒ 命中 slow
	dNo := seedPGAccount(t, repos, tpl.ID, "lab-d-no") // latency 1499 ⇒ 不命中
	eOK := seedPGAccount(t, repos, tpl.ID, "lab-e-ok") // failures 2 ⇒ 命中 flaky
	eNo := seedPGAccount(t, repos, tpl.ID, "lab-e-no") // failures 1 ⇒ 不命中
	fOK := seedPGAccount(t, repos, tpl.ID, "lab-f-ok") // 两个事实都成立 ⇒ 命中 both
	fNo := seedPGAccount(t, repos, tpl.ID, "lab-f-no") // 只成立一个 ⇒ 不命中
	// wDirty 只挂脏 ruleDirtyWhen 的格：(c) 面的伪命中在这里**没有**同 key 的健康声明可
	// 折叠 ⇒ 「删掉 `jsonb_typeof(l.spec->'when')='object'`」必须把它打红。
	wDirty := seedPGAccount(t, repos, tpl.ID, "lab-dirty-when")
	// wDirtyNum 只挂脏 ruleDirtyNum 的格：阈值是字符串（`min_latency_ms: "abc"`）——
	// (a) 面 ④ 号门的杀手，见下方「A6 ④(a)」注释块。
	wDirtyNum := seedPGAccount(t, repos, tpl.ID, "lab-dirty-num")

	ruleA := seedProbeRuleWithLabels(t, repos, "lab-rule-a", domain.ProbeKindAnswer,
		qualityLabels(1))
	ruleB := seedProbeRuleWithLabels(t, repos, "lab-rule-b", domain.ProbeKindAnswer,
		qualityLabels(3))
	// ruleC：kind=reachability 但**声明了 answer 类 label**（合法但永不命中，spec U3）。
	ruleC := seedProbeRuleWithLabels(t, repos, "lab-rule-c", domain.ProbeKindReachability,
		qualityLabels(3))
	ruleD := seedProbeRuleWithLabels(t, repos, "lab-rule-d", domain.ProbeKindAnswer,
		domain.ProbeLabels{"probe.slow": {Value: "slow", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinLatencyMS: 1500}}})
	ruleE := seedProbeRuleWithLabels(t, repos, "lab-rule-e", domain.ProbeKindAnswer,
		domain.ProbeLabels{"probe.failing": {Value: "flaky", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinConsecutiveFailures: 2}}})
	ruleF := seedProbeRuleWithLabels(t, repos, "lab-rule-f", domain.ProbeKindAnswer,
		domain.ProbeLabels{"probe.both": {Value: "both", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinConsecutiveFailures:       5,
			domain.ProbeLabelFactMinConsecutiveAnswerFailures: 2}}})
	ruleDirtyNull := seedProbeRuleWithLabels(t, repos, "lab-rule-dirty-null",
		domain.ProbeKindAnswer, seedQualityLabels(1))
	ruleDirtyWhen := seedProbeRuleWithLabels(t, repos, "lab-rule-dirty-when",
		domain.ProbeKindAnswer, seedQualityLabels(1))
	ruleDirtyNum := seedProbeRuleWithLabels(t, repos, "lab-rule-dirty-num",
		domain.ProbeKindAnswer, seedQualityLabels(1))

	type cell struct {
		rule              domain.ProbeRule
		account           int64
		failures, answers int
		latency           int64
	}
	save := func(c cell) {
		t.Helper()
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: c.rule.ID, AccountID: c.account,
			IdentityRevision: 1, RuleRevision: c.rule.Revision,
			ConsecutiveFailures: c.failures, ConsecutiveAnswerFailures: c.answers,
			LatencyMS: c.latency, AssertionStatus: domain.ProbeConditionStatusFalse,
			NextDueAt: now.Add(time.Minute), ObservedAt: now, ProbedAt: &now,
		}))
	}
	save(cell{ruleA, a1.ID, 1, 1, 0})
	save(cell{ruleA, a2.ID, 0, 0, 0})
	save(cell{ruleB, b2.ID, 2, 2, 0})
	save(cell{ruleB, b3.ID, 3, 3, 0})
	save(cell{ruleC, c5.ID, 5, 5, 0}) // 陈旧计数：规则已改成 reachability
	save(cell{ruleD, dOK.ID, 1, 0, 1500})
	save(cell{ruleD, dNo.ID, 1, 0, 1499})
	save(cell{ruleE, eOK.ID, 2, 0, 0})
	save(cell{ruleE, eNo.ID, 1, 0, 0})
	save(cell{ruleF, fOK.ID, 5, 2, 0})
	save(cell{ruleF, fNo.ID, 5, 1, 0})
	// 三个脏格各自挂在**没有竞争声明**的账号上：a2 的合法格（ruleA）产出空集，wDirty /
	// wDirtyNum 只挂脏规则 ⇒ `(c)` 面的伪命中没有任何健康同 key 声明可以折叠（B 裁 I-2）。
	save(cell{ruleDirtyNull, a2.ID, 9, 9, 0})
	save(cell{ruleDirtyWhen, wDirty.ID, 9, 9, 0})
	save(cell{ruleDirtyNum, wDirtyNum.ID, 9, 9, 0})

	// 脏值：顶层 object（通过 0012 的 shape CHECK）、内层非法（只有 ParseLabels 能拒绝）。
	pool := probeRuleFixturePool(t)
	_, err := pool.Exec(ctx,
		`UPDATE public.probe_rules SET labels = '{"probe.quality": null}'::jsonb WHERE id = $1`,
		ruleDirtyNull.ID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`UPDATE public.probe_rules SET labels = '{"probe.quality":{"value":"degraded","when":"oops"}}'::jsonb
		  WHERE id = $1`, ruleDirtyWhen.ID)
	require.NoError(t, err)
	// 阈值是字符串：形状是「顶层 object + when 是 object + spec 是 object」，只有
	// `::numeric` 之前那道 `jsonb_typeof(...)='number'` 能挡住它（见下方 A6 ④(a) 块）。
	_, err = pool.Exec(ctx,
		`UPDATE public.probe_rules SET labels = '{"probe.quality":{"value":"degraded","when":{"min_latency_ms":"abc"}}}'::jsonb
		  WHERE id = $1`, ruleDirtyNum.ID)
	require.NoError(t, err)

	// 全量行（不带过滤）：既是 Go 侧的输入，也是「前提：夹具真的落库了」的证据。
	all, _, err := repos.ProbeRuleStates.ListProbeRuleStates(ctx,
		repository.ProbeRuleStateQuery{Limit: 100})
	require.NoError(t, err)
	require.Len(t, all, 14, "前提：十四格都真的落库了（否则下面是在比空集）")
	// (b) 的投影：脏规则必须被标 corrupt 且 Labels 为空（Match 因此不产出）。
	corrupt := map[int64]bool{}
	for _, row := range all {
		if row.LabelsCorrupt {
			corrupt[row.RuleID] = true
		}
	}
	require.Equal(t, map[int64]bool{
		ruleDirtyNull.ID: true, ruleDirtyWhen.ID: true, ruleDirtyNum.ID: true}, corrupt,
		"三个脏规则的格子必须且只有它们被标 LabelsCorrupt（Labels 置空 ⇒ Match 不产 label）")

	// **A6 ④ `(a)` 面的杀手**（P7 整支评审 O-1）。此前 `(a)` 面的
	// `jsonb_typeof(l.spec->'when'->'min_latency_ms')='number'` 门**没有**任何断言能杀：
	// 评审独立变异实测「删掉它整包 `./internal/repository` 127s 全绿」，而真实后果不是
	// fail-open 而是 **500**——`'abc'::numeric` 抛 22P02 ⇒ states 列表整页失败，永远到不了
	// `labels_corrupt`（这正是 `internal/repository/AGENTS.md` 里 ④ 号门与 ①②③ 失效
	// 模式不同的那一格）。
	//
	// wDirtyNum 是唯一挂它的格，且它的规则**声明了** `probe.quality=degraded`（只是阈值
	// 是脏字符串）⇒ 带该 label 的过滤一定会走到这道门。断言两条：**不报错**（不 500），
	// **不命中**（脏声明不产 label，与 (b)/(c) 同一期望）。
	filteredNum, _, err := repos.ProbeRuleStates.ListProbeRuleStates(ctx,
		repository.ProbeRuleStateQuery{
			LabelFilter: &domain.ProbeLabelKeyValue{Key: "probe.quality", Value: "degraded"},
			Limit:       100,
		})
	require.NoError(t, err,
		"阈值不是数字的脏 spec 不得让过滤报错：删掉 `jsonb_typeof(...min_latency_ms)='number'` "+
			"门 ⇒ 这里是 22P02 的整页 500（不是 400，也不是空集）")
	for _, row := range filteredNum {
		require.NotEqual(t, wDirtyNum.ID, row.AccountID,
			"脏阈值（min_latency_ms=\"abc\"）不得命中任何 label：它不是「阈值很小」，是「读不懂」")
	}

	goMatches := func(key, value string) map[[2]int64]bool {
		out := map[[2]int64]bool{}
		for _, row := range all {
			if row.Labels.Match(row)[key] == value {
				out[[2]int64{row.RuleID, row.AccountID}] = true
			}
		}
		return out
	}

	for _, tc := range []struct {
		key, value string
		want       map[[2]int64]bool
		why        string
	}{
		{key: "probe.quality", value: "degraded", want: map[[2]int64]bool{
			{ruleA.ID, a1.ID}: true, // 阈值 1、计数 1（边界取等）
			{ruleB.ID, b3.ID}: true, // 阈值 3、计数 3
			// c5 **不在**：reachability 上的陈旧计数 5 不得命中 answer 类 label（kind 前置项）
			// a2/b2 不在：0<1、2<3；三个脏规则（null spec / 字符串 when / 字符串阈值）
			// 也不得命中（四道门；③ 与 ④ 的杀手分别是 c5 与 wDirtyNum）
		}, why: "kind 前置项 + 阈值边界 + 脏 spec 四道门"},
		{key: "probe.slow", value: "slow", want: map[[2]int64]bool{
			{ruleD.ID, dOK.ID}: true, // 1500 >= 1500（边界取等）
		}, why: "min_latency_ms 边界（1499 不命中）"},
		{key: "probe.failing", value: "flaky", want: map[[2]int64]bool{
			{ruleE.ID, eOK.ID}: true, // 2 >= 2
		}, why: "min_consecutive_failures 边界（1 不命中）"},
		{key: "probe.both", value: "both", want: map[[2]int64]bool{
			{ruleF.ID, fOK.ID}: true, // failures 5 + answers 2 都成立
		}, why: "when 的 AND 关系（f1 只满足 failures）"},
		{key: "probe.nobody", value: "nobody", want: map[[2]int64]bool{},
			why: "没有任何规则声明它 ⇒ 空集（不是「全部」）"},
	} {
		// (a) SQL 过滤。
		filtered, total, err := repos.ProbeRuleStates.ListProbeRuleStates(ctx,
			repository.ProbeRuleStateQuery{
				LabelFilter: &domain.ProbeLabelKeyValue{Key: tc.key, Value: tc.value}, Limit: 100})
		require.NoError(t, err)
		gotSQL := make(map[[2]int64]bool, len(filtered))
		for _, row := range filtered {
			gotSQL[[2]int64{row.RuleID, row.AccountID}] = true
		}
		require.Equal(t, int64(len(gotSQL)), total, "过滤后 total 必须等于本页行数（同一谓词）")
		require.Equal(t, goMatches(tc.key, tc.value), gotSQL,
			"(%s=%s) SQL 过滤必须与 Go Match 逐行相等（%s）", tc.key, tc.value, tc.why)
		require.Equal(t, tc.want, gotSQL,
			"(%s=%s) 两侧同时错成同一集合时上一条仍会绿——这里把集合本身钉死（%s）",
			tc.key, tc.value, tc.why)
	}

	// (c) fresh 行源上的 LATERAL（`/accounts/{id}/conditions` 的 labels）：同一份判据、
	// 换成 `f.` 前缀 + fresh 片段。逐账号与 Go Match 的「该账号全部命中 label」对撞。
	accounts := []int64{a1.ID, a2.ID, b2.ID, b3.ID, c5.ID, dOK.ID, dNo.ID, eOK.ID, eNo.ID,
		fOK.ID, fNo.ID, wDirty.ID, wDirtyNum.ID}
	for _, accountID := range accounts {
		want := map[string]string{}
		for _, row := range all {
			if row.AccountID != accountID {
				continue
			}
			for key, value := range row.Labels.Match(row) {
				want[key] = value
			}
		}
		got, err := repos.AccountConditions.AccountConditionLabels(ctx, accountID)
		require.NoError(t, err)
		require.Equal(t, want, got,
			"账号 %d：(c) 的 LATERAL 投影必须与 Go Match 同源（同一行、同一判据）", accountID)
	}

	// 脏格所在账号的 (c) 面必须**显式为空**：`(c)` 支路按账号聚合，脏格的伪命中若与一条
	// 健康声明同账号就会被折叠成健康值（B 裁 I-2 的隔离点）。
	//
	// 判别力（真库实测）：删 `(c)` 的 `jsonb_typeof(l.spec->'when')='object'` ⇒ 第二格
	// （wDirty，只挂脏规则）立刻多出 `probe.quality=degraded`，本条红。第一格（spec 为
	// null）钉的是另一件事：`?` 对 SQL NULL 求值同样是 NULL ⇒ 两道形状门对它都是纵深
	// 防御，它的价值是「同账号无竞争声明」这条隔离本身与 `LabelsCorrupt` 的读面处置。
	// 第三格（阈值是字符串）是 ④ 号门的 `(c)` 面杀手：删掉
	// `jsonb_typeof(l.spec->'when'->'min_latency_ms')='number'` ⇒ `'abc'::numeric` 让整条
	// 查询 22P02（`require.NoError` 先红，不会走到 Empty）。
	for _, dirty := range []struct {
		name      string
		accountID int64
	}{
		{"spec 为 null（两道形状门都挡它：`?` 对 NULL 求值即 NULL）", a2.ID},
		{"when 是字符串（删 `jsonb_typeof(l.spec->'when')='object'` 即红）", wDirty.ID},
		{"阈值是字符串（删 ④ 号 number 门即 22P02）", wDirtyNum.ID},
	} {
		got, err := repos.AccountConditions.AccountConditionLabels(ctx, dirty.accountID)
		require.NoError(t, err)
		require.Empty(t, got, "脏格所在账号 %d 的 labels 必须为空（%s）", dirty.accountID, dirty.name)
	}
}

// seedProbeRuleWithLabels 建一条声明了 labels 的规则（A7 的夹具）。
func seedProbeRuleWithLabels(t *testing.T, repos *repository.Repository, name, kind string,
	labels domain.ProbeLabels) domain.ProbeRule {
	t.Helper()
	ctx := domain.WithAccountScope(context.Background(), domain.PlatformAccountScope())
	rule, err := repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: name, Model: "m", Prompt: "p", Format: domain.FormatOpenAIChat, Kind: kind,
		Labels: labels, IntervalS: 60, Enabled: true,
	})
	require.NoError(t, err)
	require.Equal(t, labels, rule.Labels, "labels 必须真的落库并读回")
	return rule
}

// qualityLabels 是**种子 label** 的声明（`probe.quality=degraded`，判据 = 连续答错 ≥ N）。
//
// 测试里显式构造而不是从代码取默认值：服务端**不种子**（spec §4.4），种子只存在于 0012
// 的迁移回填与前端表单初值，Go 侧没有可回落的常量——那正是本规格要消灭的全局口径。
func qualityLabels(threshold int64) domain.ProbeLabels {
	return domain.ProbeLabels{
		"probe.quality": {Value: "degraded", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinConsecutiveAnswerFailures: threshold}},
	}
}

// seedQualityLabels 是 seedProbeRule 用的种子声明（表驱动测试里更短的写法）。
func seedQualityLabels(threshold int64) domain.ProbeLabels { return qualityLabels(threshold) }

// TestProbeTargetsFailedAccount 是 **A7** 的锚点：判死账号（`failed_at IS NOT NULL`）
// 不出现在 DueAndMissing、也不计入计数；显式选中它时落在 unmatched。
//
// 判据的唯一实现是 probeBaseAccountPredicate（A8 的源码门钉住单源性）：少了
// failed_at 这一项，worker 会继续周期探测一个路由已经不会选的账号——既浪费配额，
// 也让「恢复」看起来像探测的职责（spec §1 结论 3 / U4）。
func TestProbeTargetsFailedAccount(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	alive := seedPGAccount(t, repos, tpl.ID, "alive")
	dead := seedPGAccount(t, repos, tpl.ID, "dead")
	// 判死：账本无关，只写 failed_at（运行时判决面）。
	failed, gerr := repos.Accounts.GetAccount(ctx, dead.ID)
	require.NoError(t, gerr)
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, dead.ID,
		failed.IdentityRevision, failed.FailureEpoch, "rule", now, "dead"))

	// ① 空选择器 = 该 owner 全部**服务域内**账号 ⇒ 只剩 alive。
	require.ElementsMatch(t, []int64{alive.ID},
		dueForTargets(t, repos, "failed-base", domain.ProbeTargets{}, domain.PlatformAccountScope(), now),
		"判死账号不得进入周期探测的候选集")

	// ② 显式点名判死账号 ⇒ 候选集为空（它不在服务域内，谓词 fail-closed）。
	require.Empty(t, dueForTargets(t, repos, "failed-explicit",
		domain.ProbeTargets{Accounts: []int64{dead.ID}}, domain.PlatformAccountScope(), now),
		"显式选中判死账号必须命中 0（不是「照样探」）")

	// ③ 摘要面同源：判死账号的引用落在 unmatched（0 命中），存活的命中 1。
	ruleName := fmt.Sprintf("failed-count-%d", dueForTargetsSeq)
	dueForTargetsSeq++
	rule, cerr := repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: ruleName, Targets: domain.ProbeTargets{Accounts: []int64{alive.ID, dead.ID}},
		Model: "m", Prompt: "p", ExpectRegex: "", Format: domain.FormatOpenAIChat,
		Kind: domain.ProbeKindAnswer, IntervalS: 60, Enabled: true,
	})
	require.NoError(t, cerr)
	matches, cerr := repos.ProbeRules.CountProbeTargetMatches(ctx, rule.Targets,
		domain.PlatformAccountScope())
	require.NoError(t, cerr)
	counts := make(map[int64]int64, len(matches))
	for ref, n := range matches {
		require.Equal(t, domain.ProbeTargetDimAccounts, ref.Dim,
			"本用例的选择器只用 accounts 维（其余维度为空 ⇒ 不产生 per-ref 行）")
		counts[ref.ID] = n
	}
	require.Equal(t, int64(1), counts[alive.ID], "存活账号命中 1")
	require.Zero(t, counts[dead.ID], "判死账号必须 0 命中（读面与 worker 同源）")

	// ④ 恢复（清 failed_at）后自动重新进入目标集——判死是状态，不是删除。
	recoverable, rerr := repos.Accounts.GetAccount(ctx, dead.ID)
	require.NoError(t, rerr)
	require.NoError(t, repos.Accounts.RecoverAccountCAS(ctx, dead.ID, recoverable.LifecycleRevision))
	require.ElementsMatch(t, []int64{alive.ID, dead.ID},
		dueForTargets(t, repos, "failed-recovered", domain.ProbeTargets{}, domain.PlatformAccountScope(), now),
		"清掉 failed_at 后账号必须重新成为探测目标")
}

// TestProbeRuleOwnerScopeSupplier：供应商面只看到自己的账号（owner 谓词真的生效）。
//
// 这是「不能传 =0 代替省略」的行为面证据：平台账号（supplier_user_id IS NULL）与
// 其他供应商的账号都必须被排除。
func TestProbeRuleOwnerScopeSupplier(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	platform := seedPGAccount(t, repos, tpl.ID, "platform")
	mine := seedPGAccount(t, repos, tpl.ID, "mine")
	other := seedPGAccount(t, repos, tpl.ID, "other")
	setAccountSupplier(t, mine.ID, 42)
	setAccountSupplier(t, other.ID, 99)

	rule := seedProbeRule(t, repos, "r1", domain.ProbeTargets{})

	// 管理面：三个都看到。
	rows, err := repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, rule.Targets,
		domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Len(t, rows, 3, "管理面 = 全量")

	// 供应商 42：只有 mine。
	rows, err = repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, rule.Targets,
		domain.SupplierAccountScope(42), now, 256)
	require.NoError(t, err)
	require.Len(t, rows, 1, "供应商面只看到自己的账号（平台账号与其他供应商都排除）")
	require.Equal(t, mine.ID, rows[0].AccountID)
	require.NotEqual(t, platform.ID, rows[0].AccountID, "平台账号（supplier_user_id IS NULL）必须被排除")
	require.NotEqual(t, other.ID, rows[0].AccountID, "别人的账号必须被排除")
}

// TestProbeRuleTickLockExcludesOtherInstance 是 **C4 的锚点**（spec §8.3）：
// 两个独立连接池模拟两实例，对同一 ruleID 抢锁 ⇒ 第一个 ok=true，第二个 ok=false；
// 释放后第二个 ok=true。
//
// 若门禁是本地 mutex，第二个也是 ok=true ⇒ 红。
func TestProbeRuleTickLockExcludesOtherInstance(t *testing.T) {
	// 两个独立池指向**同一个**库（模拟两个进程连同一个 PG）。
	dsn := pgtest.Clone(t)
	first := newProbeStateRepoOn(t, dsn)
	second := newProbeStateRepoOn(t, dsn)

	ctx := context.Background()
	release, ok, err := first.AcquireRuleTickLock(ctx, 12345)
	require.NoError(t, err)
	require.True(t, ok, "第一个实例必须拿到锁")

	_, ok2, err := second.AcquireRuleTickLock(ctx, 12345)
	require.NoError(t, err)
	require.False(t, ok2,
		"第二个实例（独立池 = 独立会话）必须拿不到同一规则的锁——本地 mutex 门禁在这里会红")

	// 不同规则不受影响（按规则加锁，不是全局锁）。
	release3, ok3, err := second.AcquireRuleTickLock(ctx, 54321)
	require.NoError(t, err)
	require.True(t, ok3, "不同规则必须能同时持锁（否则所有规则串行）")
	release3()

	release()
	// 释放后第二个实例必须能拿到（证明 unlock 真的执行了）。
	release2, ok4, err := second.AcquireRuleTickLock(ctx, 12345)
	require.NoError(t, err)
	require.True(t, ok4, "释放后第二个实例必须能拿到锁")
	release2()
}

// TestProbeRuleListStatesSupplierScope：状态格列表在供应商面只返回自己规则的格子
// （owner 谓词拼在 probe_rules 上）。
func TestProbeRuleListStatesSupplierScope(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	a := seedPGAccount(t, repos, tpl.ID, "acc")

	platformRule := seedProbeRule(t, repos, "platform-rule", domain.ProbeTargets{})
	supplierCtx := domain.WithAccountScope(ctx, domain.SupplierAccountScope(42))
	supplierRule, err := repos.ProbeRules.CreateProbeRule(supplierCtx, domain.ProbeRule{
		Name: "supplier-rule", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
		Kind: domain.ProbeKindAnswer,
	})
	require.NoError(t, err)
	require.Equal(t, int64(42), supplierRule.OwnerUID, "供应商面建规则时 owner 由作用域决定")

	for _, ruleID := range []int64{platformRule.ID, supplierRule.ID} {
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: ruleID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: 1, NextDueAt: now, ObservedAt: now,
		}))
	}

	// 管理面看两条。
	rows, _, err := repos.ProbeRuleStates.ListProbeRuleStates(ctx, repository.ProbeRuleStateQuery{Limit: 10})
	require.NoError(t, err)
	require.Len(t, rows, 2)

	// 供应商 42 只看自己那条。
	rows, _, err = repos.ProbeRuleStates.ListProbeRuleStates(supplierCtx,
		repository.ProbeRuleStateQuery{Limit: 10})
	require.NoError(t, err)
	require.Len(t, rows, 1, "供应商面只能看到自己规则的格子")
	require.Equal(t, supplierRule.ID, rows[0].RuleID)
}

func TestProbeRuleGridAccountPages(t *testing.T) {
	ctx := context.Background()
	repos := newPGRepos(t)
	pool := probeRuleFixturePool(t)
	tpl := seedPGTemplate(t, repos)
	main := seedProbeRule(t, repos, "main", domain.ProbeTargets{})
	alt := seedProbeRule(t, repos, "alt", domain.ProbeTargets{})
	off := seedProbeRule(t, repos, "off", domain.ProbeTargets{})
	_, err := pool.Exec(ctx, `UPDATE probe_rules SET enabled = false WHERE id = $1`, off.ID)
	require.NoError(t, err)
	ids := map[string]int64{}
	for _, name := range []string{"mix", "healthy", "availability", "error", "old", "disabled", "deleted", "failed", "null", "paused", "unseen"} {
		ids[name] = seedPGAccount(t, repos, tpl.ID, name).ID
	}
	at := time.Date(2026, 8, 8, 0, 0, 0, 0, time.UTC)
	_, err = pool.Exec(ctx, `UPDATE accounts SET enabled = name <> 'disabled' AND name <> 'deleted',
		failed_at = $1, deleted_at = CASE WHEN name = 'deleted' THEN $1::timestamptz END
		WHERE name IN ('failed', 'disabled', 'deleted')`, at)
	require.NoError(t, err)
	save := func(name string, rule domain.ProbeRule, hour int, s domain.ProbeRuleState) {
		t.Helper()
		s.AccountID, s.RuleID = ids[name], rule.ID
		s.IdentityRevision, s.RuleRevision = max(1, s.IdentityRevision), max(rule.Revision, s.RuleRevision)
		probe := at.Add(time.Duration(hour) * time.Hour)
		if hour > 0 {
			s.ProbedAt = &probe
		}
		// A skip can advance both clocks independently of the last real probe.
		s.ObservedAt = at.Add(time.Duration(48-hour) * time.Hour)
		s.NextDueAt = s.ObservedAt.Add(time.Hour)
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, s))
	}
	save("mix", main, 2, domain.ProbeRuleState{AssertionStatus: "false"})
	save("mix", alt, 5, domain.ProbeRuleState{AssertionStatus: "true"})
	save("mix", off, 16, domain.ProbeRuleState{ErrorClass: "timeout"})
	save("healthy", main, 6, domain.ProbeRuleState{PreviewTruncated: true, ConsecutiveAnswerFailures: 3})
	save("healthy", alt, 18, domain.ProbeRuleState{RuleRevision: 2, AssertionStatus: "false"})
	save("availability", main, 5, domain.ProbeRuleState{AvailabilityStatus: "false"})
	save("error", main, 4, domain.ProbeRuleState{ErrorClass: "timeout"})
	save("old", main, 17, domain.ProbeRuleState{IdentityRevision: 2, AssertionStatus: "false"})
	save("disabled", main, 15, domain.ProbeRuleState{})
	save("deleted", main, 14, domain.ProbeRuleState{})
	save("failed", main, 19, domain.ProbeRuleState{RuleRevision: 2})
	save("null", main, 0, domain.ProbeRuleState{AssertionStatus: "false", ErrorClass: "timeout"})
	save("paused", off, 7, domain.ProbeRuleState{AssertionStatus: "false"})

	// * = historical. Each window counts accounts, not the returned cells.
	for _, tc := range []struct {
		view          string
		limit, offset int
		total         int64
		want          []string
	}{
		{"current", 2, 0, 6, []string{"healthy/main", "healthy/alt*", "availability/main"}},
		{"current", 2, 2, 6, []string{"mix/main", "mix/alt", "mix/off*", "error/main"}},
		{"current", 2, 4, 6, []string{"null/main", "failed/main*"}},
		{"current", 2, 9, 6, nil},
		{"issues", 10, 0, 4, []string{"availability/main", "mix/main", "mix/alt", "mix/off*", "error/main", "failed/main*"}},
		{"disabled", 10, 0, 1, []string{"disabled/main*"}},
		{"history", 10, 0, 7, []string{"failed/main*", "healthy/main", "healthy/alt*", "old/main*", "mix/main", "mix/alt", "mix/off*", "disabled/main*", "deleted/main*", "paused/off*"}},
		{"all", 10, 0, 10, []string{"failed/main*", "healthy/main", "healthy/alt*", "old/main*", "mix/main", "mix/alt", "mix/off*", "disabled/main*", "deleted/main*", "paused/off*", "availability/main", "error/main", "null/main"}},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.view, tc.offset), func(t *testing.T) {
			cells, total, err := repos.ProbeRuleStates.ListProbeRuleGrid(ctx, tc.view, tc.limit, tc.offset)
			require.NoError(t, err)
			require.Equal(t, tc.total, total)
			var got []string
			for _, cell := range cells {
				status := "active"
				switch cell.AccountName {
				case "failed", "disabled", "deleted":
					status = cell.AccountName
				case "null":
					require.Nil(t, cell.ProbedAt)
				}
				require.Equal(t, status, cell.AccountStatus)
				key := cell.AccountName + "/" + cell.RuleName
				if cell.Historical {
					key += "*"
				}
				got = append(got, key)
			}
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("empty tail snapshot", func(t *testing.T) {
		// 在第二条读语句前停用另一账号。若空页另查总数，就会返回空页却声称还有一行。
		db := stdlib.OpenDBFromPool(pool)
		defer db.Close()
		reads := 0
		drv := dialect.Debug(entsql.OpenDB(dialect.Postgres, db), func(...any) {
			reads++
			if reads == 2 {
				_, err := pool.Exec(ctx, `UPDATE accounts SET enabled = false WHERE id = $1`, ids["healthy"])
				require.NoError(t, err)
			}
		})
		reader, err := repository.New(drv, false)
		require.NoError(t, err)
		cells, total, err := reader.ListProbeRuleGrid(ctx, "disabled", 1, 1)
		require.NoError(t, err)
		require.Empty(t, cells)
		require.Equal(t, int64(1), total)

		cells, total, err = reader.ListProbeRuleGrid(ctx, "disabled", 1, 1)
		require.NoError(t, err)
		require.Equal(t, int64(2), total)
		require.Len(t, cells, 1)
		require.Equal(t, ids["disabled"], cells[0].AccountID)
	})
}

// ---- 本文件的小助手 ----

// loadState 读回单个状态格。
func loadState(t *testing.T, repos *repository.Repository, ruleID, accountID int64) domain.ProbeRuleState {
	t.Helper()
	rows, _, err := repos.ProbeRuleStates.ListProbeRuleStates(context.Background(),
		repository.ProbeRuleStateQuery{RuleID: ruleID, Limit: 100})
	require.NoError(t, err)
	for _, row := range rows {
		if row.AccountID == accountID {
			return row
		}
	}
	t.Fatalf("state row (rule=%d, account=%d) not found", ruleID, accountID)
	return domain.ProbeRuleState{}
}

// TestProbeStateLabelFilter 是 **A9** 的锚点：状态列表的 `label=key=value` 过滤在
// **列表语义**上的四条性质（判据本身的等价性由 A7 的 `TestLabelsSQLMatchesDomain` 钉住，
// 这里钉的是「它作为列表过滤器是否诚实」）：
//
//  1. `total` 与页行走**同一段 WHERE**（否则分页器与列表互相矛盾——这是列表接口最常见的
//     静默错值：第 2 页出现第 1 页的行，或者 total 说的是「全部」而 items 是「命中」）；
//  2. key 存在但 value 不匹配 ⇒ 0 行（不是「有这个 key 就算命中」）；
//  3. 与既有过滤参数（account_id / 作用域）是 **AND** 关系（不是覆盖）；
//  4. 供应商面只看到自己规则的行（owner 谓词与 label 谓词同时生效）。
//
// 判别力：把 label 谓词拼成 OR、或把 total 的 WHERE 去掉 label 条件 ⇒ 1/2/3 各自红；
// 把 owner 谓词从过滤分支里漏掉（只在无过滤时加）⇒ 4 红。
func TestProbeStateLabelFilter(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	mine := seedPGAccount(t, repos, tpl.ID, "filter-mine")
	other := seedPGAccount(t, repos, tpl.ID, "filter-other")
	setAccountSupplier(t, other.ID, 42)

	ruleA := seedProbeRuleWithLabels(t, repos, "filter-rule-a", domain.ProbeKindAnswer,
		qualityLabels(3))
	ruleB := seedProbeRuleWithLabels(t, repos, "filter-rule-b", domain.ProbeKindAnswer,
		domain.ProbeLabels{"probe.quality": {Value: "suspect", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinConsecutiveAnswerFailures: 3}}})
	ruleC := seedProbeRuleWithLabels(t, repos, "filter-rule-c", domain.ProbeKindAnswer,
		domain.ProbeLabels{"probe.cost": {Value: "degraded", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinConsecutiveFailures: 2}}})

	save := func(rule domain.ProbeRule, accountID int64, failures, answers int) {
		t.Helper()
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: rule.ID, AccountID: accountID,
			IdentityRevision: 1, RuleRevision: rule.Revision,
			ConsecutiveFailures: failures, ConsecutiveAnswerFailures: answers,
			AssertionStatus: domain.ProbeConditionStatusFalse,
			NextDueAt:       now.Add(time.Minute), ObservedAt: now, ProbedAt: &now,
		}))
	}
	save(ruleA, mine.ID, 3, 3)  // 命中 probe.quality=degraded
	save(ruleA, other.ID, 3, 3) // 命中同一 label（但在供应商 42 的账号上）
	save(ruleB, mine.ID, 3, 3)  // 同一 key、不同 value ⇒ 不命中 degraded
	save(ruleC, mine.ID, 2, 0)  // 同一 value、不同 key ⇒ 不命中 probe.quality

	filter := &domain.ProbeLabelKeyValue{Key: "probe.quality", Value: "degraded"}
	all, total, err := repos.ProbeRuleStates.ListProbeRuleStates(ctx,
		repository.ProbeRuleStateQuery{LabelFilter: filter, Limit: 100})
	require.NoError(t, err)
	require.Equal(t, int64(2), total, "① total 必须是**命中数**（含 label 谓词），不是全表行数")
	require.Len(t, all, 2)
	got := map[[2]int64]bool{}
	for _, row := range all {
		got[[2]int64{row.RuleID, row.AccountID}] = true
		require.Equal(t, map[string]string{"probe.quality": "degraded"}, row.Labels.Match(row),
			"命中的每一行都必须真的在其声明上成立（过滤与投影同源）")
	}
	require.Equal(t, map[[2]int64]bool{
		{ruleA.ID, mine.ID}:  true,
		{ruleA.ID, other.ID}: true,
	}, got, "② 只命中 key+value 都对上的两行（key 存在但 value 不同 / value 相同但 key 不同都不得命中）")

	// ① 分页：limit 1 + offset 1 仍返回 total=2，且第二页是另一行（不重复、不丢失）。
	page2, pageTotal, err := repos.ProbeRuleStates.ListProbeRuleStates(ctx,
		repository.ProbeRuleStateQuery{LabelFilter: filter, Limit: 1, Offset: 1})
	require.NoError(t, err)
	require.Equal(t, int64(2), pageTotal, "分页不改变 total（否则前端分页器会算出错误的页数）")
	require.Len(t, page2, 1)

	// ③ 与 account_id 是 AND：只留 mine 那一行。
	both, bothTotal, err := repos.ProbeRuleStates.ListProbeRuleStates(ctx,
		repository.ProbeRuleStateQuery{AccountID: mine.ID, LabelFilter: filter, Limit: 100})
	require.NoError(t, err)
	require.Equal(t, int64(1), bothTotal, "label 谓词必须与 account_id 合取，不得覆盖它")
	require.Len(t, both, 1)
	require.Equal(t, mine.ID, both[0].AccountID)

	// ④ 供应商作用域：owner 谓词拼在**规则**上（`r.owner_uid`），因此一条供应商自己的
	// 规则在同一过滤器下只能看到它自己的格子。这里显式造一条 supplier 42 的规则。
	supplierCtx := domain.WithAccountScope(ctx, domain.SupplierAccountScope(42))
	supplierRule, err := repos.ProbeRules.CreateProbeRule(supplierCtx, domain.ProbeRule{
		Name: "filter-rule-supplier", Model: "m", Prompt: "p", Format: domain.FormatOpenAIChat,
		Kind: domain.ProbeKindAnswer, Labels: qualityLabels(3), IntervalS: 60, Enabled: true,
	})
	require.NoError(t, err)
	require.Equal(t, int64(42), supplierRule.OwnerUID, "前提：owner 由作用域决定")
	save(supplierRule, other.ID, 3, 3)

	scoped, scopedTotal, err := repos.ProbeRuleStates.ListProbeRuleStates(supplierCtx,
		repository.ProbeRuleStateQuery{LabelFilter: filter, Limit: 100})
	require.NoError(t, err)
	require.Equal(t, int64(1), scopedTotal, "owner 谓词必须与 label 谓词同时生效")
	require.Len(t, scoped, 1)
	require.Equal(t, supplierRule.ID, scoped[0].RuleID, "供应商只能看到自己规则的行")
	require.Equal(t, other.ID, scoped[0].AccountID)

	// ⑤ 没有任何行命中 ⇒ 0 行 + total 0（不是「过滤被忽略 ⇒ 返回全部」）。
	none, noneTotal, err := repos.ProbeRuleStates.ListProbeRuleStates(ctx,
		repository.ProbeRuleStateQuery{LabelFilter: &domain.ProbeLabelKeyValue{
			Key: "probe.quality", Value: "nobody"}, Limit: 100})
	require.NoError(t, err)
	require.Zero(t, noneTotal)
	require.Empty(t, none)
	_ = ruleB
	_ = ruleC
}
