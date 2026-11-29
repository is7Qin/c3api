// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"context"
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
func seedProbeRule(t *testing.T, repos *repository.Repository, name string, groupID *int64) domain.ProbeRule {
	t.Helper()
	ctx := domain.WithAccountScope(context.Background(), domain.PlatformAccountScope())
	rule, err := repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: name, GroupID: groupID, Model: "m", Prompt: "answer 21",
		ExpectRegex: `^21$`, IntervalS: 60, Enabled: true,
	})
	require.NoError(t, err)
	return rule
}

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
	rule := seedProbeRule(t, repos, "r1", nil)

	rows, err := repos.ProbeRuleStates.DueAndMissing(context.Background(),
		rule.ID, rule.Revision, nil, domain.PlatformAccountScope(), time.Now(), 256)
	require.NoError(t, err)
	require.Len(t, rows, 5, "状态表为空时，5 个账号必须全部入选（B1：驱动表是 accounts）")
	for _, row := range rows {
		require.False(t, row.HasState(), "首次探测：outcome 必须为空（LEFT JOIN 未命中）")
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
	rule := seedProbeRule(t, repos, "r1", nil)
	for _, id := range oldIDs {
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: rule.ID, AccountID: id, IdentityRevision: 1, RuleRevision: rule.Revision,
			Outcome: domain.ProbeOutcomePass, NextDueAt: now.Add(-time.Minute), ObservedAt: now.Add(-time.Hour),
		}))
	}
	// 再建 2 个「新」账号（没有状态行）。
	var newIDs []int64
	for _, name := range []string{"newa", "newb"} {
		a := seedPGAccount(t, repos, tpl.ID, name)
		newIDs = append(newIDs, a.ID)
	}

	rows, err := repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, nil,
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
	rule := seedProbeRule(t, repos, "r1", nil)
	// 写一条「已答错 3 次」的旧结论，rule_revision 是当前-1。
	require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision - 1,
		Outcome: domain.ProbeOutcomeFail, Reason: "",
		ConsecutiveFailures: 3, ConsecutiveAnswerFailures: 3,
		NextDueAt: now.Add(-time.Minute), ObservedAt: now.Add(-time.Hour),
	}))

	rows, err := repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, nil,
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
	rule := seedProbeRule(t, repos, "r1", nil)
	// 写一条 identity_revision=1 的结论；然后把账号的 K 推进到 2。
	require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision,
		Outcome: domain.ProbeOutcomeFail, ConsecutiveFailures: 2, ConsecutiveAnswerFailures: 2,
		NextDueAt: now.Add(-time.Minute), ObservedAt: now.Add(-time.Second),
	}))
	setAccountIdentityRevision(t, a.ID, 2)

	rows, err := repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, nil,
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
	rule := seedProbeRule(t, repos, "r1", nil)
	// 三行的 identity_revision 都写成 1（账号现值也是 1，全部匹配）。
	oldDue := now.Add(-time.Minute)
	for _, id := range ids {
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: rule.ID, AccountID: id, IdentityRevision: 1, RuleRevision: rule.Revision,
			Outcome: domain.ProbeOutcomePass, NextDueAt: oldDue, ObservedAt: now.Add(-time.Hour),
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
		RuleID: rule.ID, AccountID: ids[1], IdentityRevision: 99, RuleRevision: rule.Revision,
		Outcome: domain.ProbeOutcomePass, NextDueAt: oldDue, ObservedAt: now.Add(-time.Hour),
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
	rule := seedProbeRule(t, repos, "r-dist", nil)

	// 三行状态格 revision 互不相同（11/22/33），都已到期。
	oldDue := now.Add(-time.Minute)
	for i, id := range ids {
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: rule.ID, AccountID: id,
			IdentityRevision: int64((i + 1) * 11), RuleRevision: rule.Revision,
			Outcome: domain.ProbeOutcomePass, NextDueAt: oldDue, ObservedAt: now.Add(-time.Hour),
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
	rule := seedProbeRule(t, repos, "r-same", nil)

	oldDue := now.Add(-time.Minute)
	for _, id := range ids {
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: rule.ID, AccountID: id, IdentityRevision: 5, RuleRevision: rule.Revision,
			Outcome: domain.ProbeOutcomePass, NextDueAt: oldDue, ObservedAt: now.Add(-time.Hour),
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
	rule := seedProbeRule(t, repos, "r1", nil)
	require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision,
		Outcome: domain.ProbeOutcomeFail, Reason: "", ConsecutiveFailures: 2, ConsecutiveAnswerFailures: 2,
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
	require.Equal(t, domain.ProbeOutcomeFail, got.Outcome, "推进到期时刻不得改判定列")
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
	rule := seedProbeRule(t, repos, "r1", nil)
	// 先让它有一条已到期的状态行。
	require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision,
		Outcome: domain.ProbeOutcomePass, NextDueAt: now.Add(-time.Minute), ObservedAt: now.Add(-time.Hour),
	}))
	before, err := repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, nil,
		domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Len(t, before, 1, "到期 ⇒ 入选")

	affected, err := repos.ProbeRuleStates.AdvanceDueBulk(ctx, []repository.AdvanceDue{{
		RuleID: rule.ID, AccountID: a.ID, RuleRevision: rule.Revision, IdentityRevision: 1,
		NextDue: now.Add(30 * time.Second), Observed: now,
	}})
	require.NoError(t, err)
	require.Equal(t, int64(1), affected, "前提：推进真的命中了一行（不是靠「什么都没发生」凑出下面的空集）")

	after, err := repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, nil,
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
	rule := seedProbeRule(t, repos, "r1", nil)
	for i := 1; i <= 3; i++ {
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision,
			Outcome: domain.ProbeOutcomeFail, ConsecutiveFailures: i, ConsecutiveAnswerFailures: i,
			NextDueAt: now.Add(time.Duration(i) * time.Minute), ObservedAt: now,
		}))
	}
	got := loadState(t, repos, rule.ID, a.ID)
	require.Equal(t, 3, got.ConsecutiveFailures, "覆盖写：只留最新结论")
	require.True(t, got.IsDegraded(), "连续答错 3 次 ⇒ 降智")
}

// TestProbeRuleOutcomeCHECK：DB 级 CHECK 挡住词表外的 outcome。
//
// 这条不是形式主义：IsDegraded() 用 == 'fail' 比较，任何脏值（'error'/'PASS'/空串）
// 都会让它**静默**返回 false ⇒ 降智永不标记。宁可写入时炸。
func TestProbeRuleOutcomeCHECK(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	a := seedPGAccount(t, repos, tpl.ID, "acc")
	rule := seedProbeRule(t, repos, "r1", nil)

	err := repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision,
		Outcome: "probe_error", NextDueAt: time.Now(), ObservedAt: time.Now(),
	})
	require.Error(t, err, "outcome 词表外的值必须被 DB CHECK 挡住（否则降智会静默失效）")
	require.Contains(t, err.Error(), "probe_rule_state_outcome_chk",
		"错误必须点出是哪条约束（运维据此知道是写入面出错）")
}

// TestProbeRuleIntervalCHECK：DB 级 CHECK 挡住 interval_s < 60。
func TestProbeRuleIntervalCHECK(t *testing.T) {
	repos := newPGRepos(t)
	ctx := domain.WithAccountScope(context.Background(), domain.PlatformAccountScope())
	_, err := repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: "r", Model: "m", Prompt: "p", IntervalS: 4, Enabled: true,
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
	rule := seedProbeRule(t, repos, "r1", nil)
	require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision,
		Outcome: domain.ProbeOutcomePass, NextDueAt: now, ObservedAt: now,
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
	rule := seedProbeRule(t, repos, "r1", nil)
	require.NoError(t, repos.ProbeRuleStates.SaveState(context.Background(), domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision,
		Outcome: domain.ProbeOutcomePass, NextDueAt: now, ObservedAt: now,
	}))
	require.NoError(t, repos.ProbeRules.DeleteProbeRule(ctx, rule.ID))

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
	rule := seedProbeRule(t, repos, "named-rule", nil)
	require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: rule.Revision,
		Outcome: domain.ProbeOutcomePass, NextDueAt: now, ObservedAt: now,
	}))

	rows, _, err := repos.ProbeRuleStates.ListProbeRuleStates(ctx,
		repository.ProbeRuleStateQuery{Limit: 10})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "named-rule", rows[0].RuleName, "状态格必须带回规则名（JOIN probe_rules）")
	require.Equal(t, a.Name, rows[0].AccountName, "状态格必须带回账号名（LEFT JOIN accounts）")
	require.NotEmpty(t, rows[0].AccountName, "账号名不得为空串——为空时界面每行都是空白且不报错")
}

// TestProbeRuleGroupFilter：group_id 三态（nil = 全部、&0 = 未分组、&n = 该分组）。
//
// ⚠ 「&0 = 未分组」是**查询参数**语义（spec §3.7，与 account_repo 的列表筛选对齐），
// 不是可存储的列值：probe_rules.group_id 是 groups(id) 的外键（spec §1.1），
// 0 不可能存在于 groups 里。所以本用例里规则的 group_id 存 NULL，只在**调用
// DueAndMissing 时**传 &0 来表达「未分组」。service 层会把入参的 0 归一成 NULL
// （见 service.validateProbeRuleInput），存储面永远只有 NULL / >0 两种形态。
func TestProbeRuleGroupFilter(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()
	now := time.Now()

	group := seedPGGroup(t, repos, "g1")
	inGroup := seedPGAccount(t, repos, tpl.ID, "in")
	outGroup := seedPGAccount(t, repos, tpl.ID, "out")
	require.NoError(t, repos.SetAccountGroups(ctx, inGroup.ID, []int64{group.ID}))

	// group_id = NULL ⇒ 两个账号都入选。
	rule := seedProbeRule(t, repos, "r-nil", nil)
	rows, err := repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, nil,
		domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Len(t, rows, 2, "group_id=NULL ⇒ 该 owner 名下全部账号")

	// group_id = &group ⇒ 只有组内那个。
	ruleIn := seedProbeRule(t, repos, "r-in", &group.ID)
	rows, err = repos.ProbeRuleStates.DueAndMissing(ctx, ruleIn.ID, ruleIn.Revision, &group.ID,
		domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, inGroup.ID, rows[0].AccountID)

	// group_id = &0（查询参数）⇒ 只有未分组的那个。
	// 规则本身存 NULL（外键面不允许 0），0 只作为调用参数出现。
	zero := int64(0)
	ruleZero := seedProbeRule(t, repos, "r-zero", nil)
	rows, err = repos.ProbeRuleStates.DueAndMissing(ctx, ruleZero.ID, ruleZero.Revision, &zero,
		domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, outGroup.ID, rows[0].AccountID, "&0 = 未分组（account_groups 里没有行）")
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

	rule := seedProbeRule(t, repos, "r1", nil)

	// 管理面：三个都看到。
	rows, err := repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, nil,
		domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Len(t, rows, 3, "管理面 = 全量")

	// 供应商 42：只有 mine。
	rows, err = repos.ProbeRuleStates.DueAndMissing(ctx, rule.ID, rule.Revision, nil,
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

	platformRule := seedProbeRule(t, repos, "platform-rule", nil)
	supplierCtx := domain.WithAccountScope(ctx, domain.SupplierAccountScope(42))
	supplierRule, err := repos.ProbeRules.CreateProbeRule(supplierCtx, domain.ProbeRule{
		Name: "supplier-rule", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
	})
	require.NoError(t, err)
	require.Equal(t, int64(42), supplierRule.OwnerUID, "供应商面建规则时 owner 由作用域决定")

	for _, ruleID := range []int64{platformRule.ID, supplierRule.ID} {
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, domain.ProbeRuleState{
			RuleID: ruleID, AccountID: a.ID, IdentityRevision: 1, RuleRevision: 1,
			Outcome: domain.ProbeOutcomePass, NextDueAt: now, ObservedAt: now,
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
