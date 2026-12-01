// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"context"
	"fmt"
	"testing"
	"time"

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
		DegradedThreshold: domain.ProbeDefaultDegradedThreshold,
		IntervalS:         60, Enabled: true,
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
	require.True(t, got.IsDegraded(got.DegradedThreshold), "连续答错 3 次 ⇒ 降智")
}

// TestProbeRuleDegradedThresholdCHECK 是 0010 双向 CHECK 的行为锚：
// `kind='answer'` 的阈值必须 1..100，其它 kind 必须 0。
//
// 为什么必须有 DB 级兜底：阈值是 `degraded` 派生的唯一旋钮。0 会让每次探测都判降智
// （`0 >= 0`），负数或超上界则是一个「看起来配置了、实际永不生效」的假旋钮。service
// 的 400 是权威（见 validateProbeRuleFields），DB 的 CHECK 只防绕过写面的路径。
func TestProbeRuleDegradedThresholdCHECK(t *testing.T) {
	repos := newPGRepos(t)
	ctx := domain.WithAccountScope(context.Background(), domain.PlatformAccountScope())

	for _, tc := range []struct {
		name      string
		kind      string
		threshold int
	}{
		{name: "answer 阈值为 0", kind: domain.ProbeKindAnswer, threshold: 0},
		{name: "answer 阈值超上界", kind: domain.ProbeKindAnswer, threshold: domain.ProbeMaxDegradedThreshold + 1},
		{name: "reachability 阈值非 0", kind: domain.ProbeKindReachability, threshold: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
				Name: "r-" + tc.name, Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
				Kind: tc.kind, DegradedThreshold: tc.threshold,
			})
			require.Error(t, err, "非法阈值必须被 DB CHECK 挡住（否则降智会静默失效）")
			require.Contains(t, err.Error(), "probe_rules_degraded_threshold_chk",
				"错误必须点出是哪条约束（运维据此知道是写入面出错）")
		})
	}

	// 正面对照：answer + 1..100 合法，且读回的值与写入一致。
	ok, err := repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: "r-ok", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
		Kind: domain.ProbeKindAnswer, DegradedThreshold: 7,
	})
	require.NoError(t, err)
	require.Equal(t, 7, ok.DegradedThreshold, "阈值必须真的落库并读回")
}

// TestProbeRuleIntervalCHECK：DB 级 CHECK 挡住 interval_s < 60。
func TestProbeRuleIntervalCHECK(t *testing.T) {
	repos := newPGRepos(t)
	ctx := domain.WithAccountScope(context.Background(), domain.PlatformAccountScope())
	_, err := repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: "r", Model: "m", Prompt: "p", IntervalS: 4, Enabled: true,
		// 阈值必须合法，否则先撞的是 0010 的 CHECK（那条错误信息完全不同）。
		Kind: domain.ProbeKindAnswer, DegradedThreshold: domain.ProbeDefaultDegradedThreshold,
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
		DegradedThreshold: domain.ProbeDefaultDegradedThreshold,
		IntervalS:         60, Enabled: true,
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

// TestDegradedFilterMatchesDomain 是 **A6** 的锚点：`DegradedOnly` 的 SQL 过滤集合
// 必须与 Go 侧 `IsDegraded(该行规则的阈值)` 的集合**逐行相等**。
//
// 为什么必须有这一条：阈值的两处实现（SQL 的 join 派生谓词 / Go 的派生方法）分叉时
// 谁都不报错——列表说「这几格降智」而账号条件 label 说「那几格」，现场只能靠人眼
// 对账。夹具刻意让三条规则的阈值各不相同（1 / 3 / 0），且每条规则下各有一格答错计数
// 落在阈值的两侧：
//
//	A（answer, 阈值 1）: 1 次答错 ⇒ 降智；0 次 ⇒ 不降智
//	B（answer, 阈值 3）: 2 次答错 ⇒ 不降智；3 次 ⇒ 降智
//	C（reachability, 阈值 0）: 5 次 answer-失败计数（人工构造的脏行）⇒ **永不**降智
//
// C 的那一行是本判据最容易写错的一格：`5 >= 0` 恒真，判据若漏了 `threshold > 0`
// 前置项，SQL 与 Go 会**同时**把它算降智（两边一致地错），而这一格的语义是明确的
// ——非 answer 规则不产生「质量」结论。
func TestDegradedFilterMatchesDomain(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	a1 := seedPGAccount(t, repos, tpl.ID, "deg-a1")
	a2 := seedPGAccount(t, repos, tpl.ID, "deg-a2")
	b2 := seedPGAccount(t, repos, tpl.ID, "deg-b2")
	b3 := seedPGAccount(t, repos, tpl.ID, "deg-b3")
	c5 := seedPGAccount(t, repos, tpl.ID, "deg-c5")

	ruleA := seedProbeRuleSides(t, repos, "deg-rule-a", domain.ProbeKindAnswer, 1, 0)
	ruleB := seedProbeRuleSides(t, repos, "deg-rule-b", domain.ProbeKindAnswer, 3, 0)
	ruleC := seedProbeRuleSides(t, repos, "deg-rule-c", domain.ProbeKindReachability, 0, 0)

	save := func(rule domain.ProbeRule, accountID int64, answers int) {
		t.Helper()
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: rule.ID, AccountID: accountID,
			IdentityRevision: 1, RuleRevision: rule.Revision,
			ConsecutiveFailures: answers, ConsecutiveAnswerFailures: answers,
			AssertionStatus: domain.ProbeConditionStatusFalse,
			NextDueAt:       now.Add(time.Minute), ObservedAt: now, ProbedAt: &now,
		}))
	}
	save(ruleA, a1.ID, 1)
	save(ruleA, a2.ID, 0)
	save(ruleB, b2.ID, 2)
	save(ruleB, b3.ID, 3)
	save(ruleC, c5.ID, 5)

	// ① SQL 过滤集合。
	filtered, _, err := repos.ProbeRuleStates.ListProbeRuleStates(ctx,
		repository.ProbeRuleStateQuery{DegradedOnly: true, Limit: 100})
	require.NoError(t, err)
	gotSQL := make(map[[2]int64]bool, len(filtered))
	for _, row := range filtered {
		gotSQL[[2]int64{row.RuleID, row.AccountID}] = true
	}

	// ② Go 派生集合（同一批行，阈值取**行带回的**规则阈值）。
	all, _, err := repos.ProbeRuleStates.ListProbeRuleStates(ctx,
		repository.ProbeRuleStateQuery{Limit: 100})
	require.NoError(t, err)
	require.Len(t, all, 5, "前提：五格都真的落库了（否则下面是在比空集）")
	wantGo := make(map[[2]int64]bool, len(all))
	for _, row := range all {
		if row.IsDegraded(row.DegradedThreshold) {
			wantGo[[2]int64{row.RuleID, row.AccountID}] = true
		}
	}

	require.Equal(t, wantGo, gotSQL, "SQL 的 degraded 过滤必须与 Go 的派生判据逐行相等")
	require.Equal(t, map[[2]int64]bool{
		{ruleA.ID, a1.ID}: true, // 阈值 1、计数 1
		{ruleB.ID, b3.ID}: true, // 阈值 3、计数 3
	}, gotSQL, "两侧同时错成「C 也降智」时上面那条仍会绿——这里把集合本身钉死")
	// 阈值必须**随行**带回（`r.degraded_threshold` 是 join 出来的，不是包级常量）：
	// 按 ruleID 断言三条规则的**真实值**。旧版本这里是 `DegradedThreshold > 0 || true`
	// ——恒真，且它声称的「下一行断言真实值」并不存在（B-3）：把阈值的来源换成任何
	// 常数，这条断言都照绿。
	wantThreshold := map[int64]int{ruleA.ID: 1, ruleB.ID: 3, ruleC.ID: 0}
	for _, row := range all {
		// 先确认这一行真的在期望表里：map 未命中会返回 0，而 0 恰好是规则 C 的合法值
		// ⇒ 少了这条，未知 ruleID 的行会「静默通过」（N3）。
		require.Contains(t, wantThreshold, row.RuleID,
			"用例里出现了期望表之外的 ruleID：夹具与断言必须同步（map 未命中会伪装成 0）")
		require.Equal(t, wantThreshold[row.RuleID], row.DegradedThreshold,
			"规则 %d 的阈值必须随行带回（A/B 为 1/3，非 answer 的 C 为 0）", row.RuleID)
	}
	for _, row := range all {
		if row.RuleID == ruleC.ID {
			require.Zero(t, row.DegradedThreshold, "非 answer 规则的阈值必须是 0（0010 的 CHECK）")
			require.False(t, row.IsDegraded(row.DegradedThreshold),
				"非 answer 规则即使计数很高也不降智（阈值 0 ⇒ 不产生质量结论）")
		}
	}
}

// seedProbeRuleSides 建一条指定 kind/阈值/预算的规则（A6 的夹具）。
func seedProbeRuleSides(t *testing.T, repos *repository.Repository, name, kind string,
	threshold, budgetMS int) domain.ProbeRule {
	t.Helper()
	ctx := domain.WithAccountScope(context.Background(), domain.PlatformAccountScope())
	rule, err := repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: name, Model: "m", Prompt: "p", ExpectRegex: "",
		Format: domain.FormatOpenAIChat, Kind: kind,
		DegradedThreshold: threshold, LatencyBudgetMS: budgetMS,
		IntervalS: 60, Enabled: true,
	})
	require.NoError(t, err)
	require.Equal(t, threshold, rule.DegradedThreshold, "阈值必须真的落库并读回")
	return rule
}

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
		Kind: domain.ProbeKindAnswer, DegradedThreshold: domain.ProbeDefaultDegradedThreshold,
		IntervalS: 60, Enabled: true,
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
		Kind: domain.ProbeKindAnswer, DegradedThreshold: domain.ProbeDefaultDegradedThreshold,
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
