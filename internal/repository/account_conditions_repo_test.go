// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// account_conditions_repo_test.go 是**账号级条件投影**的真库锚点（spec §5.3 的
// A12–A17）：worst-of 选择、tie-break、observed_at、last_transition_at、fencing、
// 收缩重算与规则生命周期。
//
// 为什么这些断言必须落在真库：投影是**一条 SQL**（窗口函数 + DISTINCT ON + ON
// CONFLICT + 两条语句同事务）。把它拆成 Go 逻辑再测，测到的就不是生产路径了——
// 而这条语句的错误形态全是「跑得通、结果错一点」：tie-break 反了会让 reason 指向
// 另一条规则，observed_at 用了 clock_timestamp() 会让它永远向前，last_transition_at
// 无条件更新会让「最后一次变化」变成「最后一次刷新」。
//
// 文件名与 §10 的允许清单一致（新增 account_conditions_repo.go 的测试面）。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// conditionFixture 是投影用例的最小夹具：一个账号 + 一组规则。
type conditionFixture struct {
	repos   *repository.Repository
	account *domain.Account
	ctx     context.Context
}

// newConditionFixture 建模板 + 一个账号（identity_revision=1）。
func newConditionFixture(t *testing.T) *conditionFixture {
	t.Helper()
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	account := seedPGAccount(t, repos, tpl.ID, "cond-acc")
	return &conditionFixture{repos: repos, account: account, ctx: context.Background()}
}

// rule 建一条指定 kind/断言形态的规则（名字即身份，测试内唯一）。
func (f *conditionFixture) rule(t *testing.T, name, kind, expectRegex string, budgetMS int) domain.ProbeRule {
	t.Helper()
	ctx := domain.WithAccountScope(f.ctx, domain.PlatformAccountScope())
	// labels 是**规则声明的数据**（服务端不种子）：夹具让 answer 规则声明种子 label，
	// 这样「答错达到阈值」的用例有可判定的声明；非 answer 规则不声明任何 label
	// （它们本来就不该产生质量结论，spec §4.2 的 kind 前置项）。
	var labels domain.ProbeLabels
	if kind == domain.ProbeKindAnswer {
		labels = qualityLabels(3)
	}
	rule, err := f.repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: name, Model: "m", Prompt: "p", ExpectRegex: expectRegex,
		Format: domain.FormatOpenAIChat, Kind: kind, LatencyBudgetMS: budgetMS,
		Labels:    labels,
		IntervalS: 60, Enabled: true,
	})
	require.NoError(t, err)
	return rule
}

// save 用 domain.Observe 产出的事实写一格状态（time = 真观测时刻）。
//
// 走 Observe 而不是手写事实列：镜像与事实列的同源关系由 domain 保证，
// 本文件只验「投影怎么读它们」。
func (f *conditionFixture) save(t *testing.T, rule domain.ProbeRule, res domain.ProbeResult,
	prev domain.ProbeRuleState, probedAt time.Time) domain.ProbeRuleState {
	t.Helper()
	state := domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: f.account.ID,
		IdentityRevision: 1, RuleRevision: rule.Revision,
		NextDueAt: probedAt.Add(2 * time.Minute), ObservedAt: probedAt,
	}
	domain.Observe(rule, res, prev).ApplyTo(&state)
	at := probedAt
	state.ProbedAt = &at
	require.NoError(t, f.repos.ProbeRuleStates.SaveState(f.ctx, state))
	return state
}

// refresh 触发一次投影重算（生产路径：worker 批末 / 规则事件）。
func (f *conditionFixture) refresh(t *testing.T) int64 {
	t.Helper()
	deleted, err := f.repos.RefreshProbeConditions(f.ctx, []int64{f.account.ID})
	require.NoError(t, err)
	return deleted
}

// condition 读回某 type 的条件行（nil = 该行不存在）。
func (f *conditionFixture) condition(t *testing.T, condType string) *domain.AccountCondition {
	t.Helper()
	rows, err := f.repos.ListAccountConditions(f.ctx, f.account.ID)
	require.NoError(t, err)
	for i := range rows {
		if rows[i].Type == condType {
			return &rows[i]
		}
	}
	return nil
}

// TestRefreshConditions 是 **A12** 的锚点：worst-of（false > unknown > true）、
// 同 worst 内 rule_id 最小者的 reason、observed_at = MAX(probed_at)、
// observed_generation = 账号当前 identity_revision。
func TestRefreshConditions(t *testing.T) {
	t.Run("availability：false 胜出，reason 取该行 error_class，observed_at 取组内最新", func(t *testing.T) {
		f := newConditionFixture(t)
		r1 := f.rule(t, "r1", domain.ProbeKindReachability, "", 0)
		r2 := f.rule(t, "r2", domain.ProbeKindAnswer, `^21$`, 0)

		t1 := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Minute)
		f.save(t, r1, domain.ProbeResult{
			Success: false, Error: domain.ProbeErrorUpstreamAuth, LatencyMS: 12, StatusCode: 401,
		}, domain.ProbeRuleState{}, t1)
		f.save(t, r2, domain.ProbeResult{
			Success: true, OutputPreview: "21", LatencyMS: 34, StatusCode: 200,
		}, domain.ProbeRuleState{}, t2)

		require.Zero(t, f.refresh(t), "两个账号都有 fresh 行 ⇒ 本次不删任何条件行")

		avail := f.condition(t, domain.ProbeConditionTypeAvailability)
		require.NotNil(t, avail)
		require.Equal(t, domain.ProbeConditionStatusFalse, avail.Status,
			"worst-of：false 优先于 true（一条规则说端点不可用，就不能说账号可用）")
		require.Equal(t, domain.ProbeErrorUpstreamAuth, avail.Reason,
			"availability=false 的 reason = 该行 error_class")
		require.True(t, avail.ObservedAt.Equal(t2),
			"observed_at = 该 (账号,type) 组内 MAX(probed_at)，不是被选中那一行的时间")
		require.Equal(t, int64(1), avail.ObservedGeneration, "observed_generation = 账号当前 identity_revision")
		require.True(t, avail.LastTransitionAt.Equal(avail.ObservedAt),
			"首次写入即一次「转变」：last_transition_at = 本批 observed_at")

		assertion := f.condition(t, domain.ProbeConditionTypeAssertion)
		require.NotNil(t, assertion)
		require.Equal(t, domain.ProbeConditionStatusFalse, assertion.Status,
			"reachability 规则的 assertion 等于 availability ⇒ false 仍然最worst")
		require.Equal(t, domain.ProbeErrorUpstreamAuth, assertion.Reason)

		// 幂等：同一批重跑结果不变（§5.3「同一批重复执行结果相同」）。
		before := *avail
		require.Zero(t, f.refresh(t))
		again := f.condition(t, domain.ProbeConditionTypeAvailability)
		require.NotNil(t, again)
		require.Equal(t, before.Status, again.Status)
		require.Equal(t, before.Reason, again.Reason)
		require.True(t, before.ObservedAt.Equal(again.ObservedAt))
		require.True(t, before.LastTransitionAt.Equal(again.LastTransitionAt),
			"status 未变 ⇒ last_transition_at 不得被刷新推进")
	})

	t.Run("assertion：unknown 胜出 true（截断不能被当成断言成立）", func(t *testing.T) {
		f := newConditionFixture(t)
		truncated := f.rule(t, "truncated", domain.ProbeKindAnswer, `^21$`, 0)
		matched := f.rule(t, "matched", domain.ProbeKindAnswer, `^21$`, 0)

		t1 := time.Date(2026, 11, 30, 11, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Minute)
		f.save(t, truncated, domain.ProbeResult{
			Success: true, OutputPreview: "21", PreviewTruncated: true, StatusCode: 200,
		}, domain.ProbeRuleState{}, t1)
		f.save(t, matched, domain.ProbeResult{
			Success: true, OutputPreview: "21", StatusCode: 200,
		}, domain.ProbeRuleState{}, t2)
		require.Zero(t, f.refresh(t))

		assertion := f.condition(t, domain.ProbeConditionTypeAssertion)
		require.NotNil(t, assertion)
		require.Equal(t, domain.ProbeConditionStatusUnknown, assertion.Status,
			"worst-of：unknown 优先于 true")
		require.Equal(t, domain.ProbeReasonPreviewTruncated, assertion.Reason,
			"unknown 的 reason = error_class ?: 截断文案")
		require.True(t, assertion.ObservedAt.Equal(t2))

		avail := f.condition(t, domain.ProbeConditionTypeAvailability)
		require.NotNil(t, avail)
		require.Equal(t, domain.ProbeConditionStatusTrue, avail.Status, "两条规则的上游都可用")
		require.Empty(t, avail.Reason, "true 的 reason 恒空")
	})

	t.Run("tie-break：同 worst 取 rule_id 最小者的 reason", func(t *testing.T) {
		f := newConditionFixture(t)
		auth := f.rule(t, "auth", domain.ProbeKindReachability, "", 0)
		rejected := f.rule(t, "rejected", domain.ProbeKindReachability, "", 0)
		require.Less(t, auth.ID, rejected.ID, "前提：auth 的 rule_id 更小")

		at := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		f.save(t, auth, domain.ProbeResult{
			Success: false, Error: domain.ProbeErrorUpstreamAuth, StatusCode: 401,
		}, domain.ProbeRuleState{}, at)
		f.save(t, rejected, domain.ProbeResult{
			Success: false, Error: domain.ProbeErrorUpstreamRejected, StatusCode: 400,
		}, domain.ProbeRuleState{}, at)
		require.Zero(t, f.refresh(t))

		avail := f.condition(t, domain.ProbeConditionTypeAvailability)
		require.NotNil(t, avail)
		require.Equal(t, domain.ProbeConditionStatusFalse, avail.Status)
		require.Equal(t, domain.ProbeErrorUpstreamAuth, avail.Reason,
			"同为 false 时取 rule_id 最小者的 reason——顺序错了就是另一条规则的错误文案")
	})
}

// TestConditionsSkipKeepsProbedAt 是 **A13** 的锚点：跳过（AdvanceDueBulk）只推进
// observed_at，**不动** probed_at；因此条件投影的 observed_at 也不会被跳过推着走。
//
// 若新鲜度用了 observed_at，这条会红：跳过会把「从未真探过」的状态格伪装成刚刚
// 观测过，账号条件永远停在一条来自很久以前的观测上。
func TestConditionsSkipKeepsProbedAt(t *testing.T) {
	f := newConditionFixture(t)
	rule := f.rule(t, "r1", domain.ProbeKindReachability, "", 0)

	probedAt := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	f.save(t, rule, domain.ProbeResult{Success: true, StatusCode: 200}, domain.ProbeRuleState{}, probedAt)
	require.Zero(t, f.refresh(t))
	cond := f.condition(t, domain.ProbeConditionTypeAvailability)
	require.NotNil(t, cond)
	require.True(t, cond.ObservedAt.Equal(probedAt))

	// 跳过：只推进调度列（observed_at 进入"未来"，probed_at 保持原值）。
	skippedAt := probedAt.Add(30 * time.Minute)
	affected, err := f.repos.AdvanceDueBulk(f.ctx, []repository.AdvanceDue{{
		RuleID: rule.ID, AccountID: f.account.ID, RuleRevision: rule.Revision, IdentityRevision: 1,
		NextDue: skippedAt.Add(time.Minute), Observed: skippedAt,
	}})
	require.NoError(t, err)
	require.Equal(t, int64(1), affected, "前提：跳过真的命中了一行")

	state := loadState(t, f.repos, rule.ID, f.account.ID)
	require.NotNil(t, state.ProbedAt)
	require.True(t, state.ProbedAt.Equal(probedAt), "跳过不得改写 probed_at（它是真观测时刻）")
	require.True(t, state.ObservedAt.Equal(skippedAt), "跳过只推进 observed_at（调度面事实）")

	// 再刷新：条件的 observed_at 仍来自 probed_at，不是刚刚被推进的 observed_at。
	require.Zero(t, f.refresh(t))
	cond = f.condition(t, domain.ProbeConditionTypeAvailability)
	require.NotNil(t, cond)
	require.True(t, cond.ObservedAt.Equal(probedAt),
		"条件新鲜度只认 probed_at：跳过之后的刷新不得把 observed_at 推成跳过时刻")
}

// TestConditionsTransition 是 **A14** 的锚点：last_transition_at 只在 status **改变**
// 时被设成该批 observed_at；status 不变时保持不变（可随收缩提前）。
func TestConditionsTransition(t *testing.T) {
	f := newConditionFixture(t)
	rule := f.rule(t, "r1", domain.ProbeKindReachability, "", 0)

	t1 := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	state := f.save(t, rule, domain.ProbeResult{Success: true, StatusCode: 200}, domain.ProbeRuleState{}, t1)
	require.Zero(t, f.refresh(t))
	first := f.condition(t, domain.ProbeConditionTypeAvailability)
	require.NotNil(t, first)
	require.Equal(t, domain.ProbeConditionStatusTrue, first.Status)
	require.True(t, first.LastTransitionAt.Equal(t1))

	// 第二次：status 不变，observed_at 前进 ⇒ last_transition_at 保持 t1。
	t2 := t1.Add(5 * time.Minute)
	state = f.save(t, rule, domain.ProbeResult{Success: true, StatusCode: 200}, state, t2)
	require.Zero(t, f.refresh(t))
	second := f.condition(t, domain.ProbeConditionTypeAvailability)
	require.NotNil(t, second)
	require.Equal(t, domain.ProbeConditionStatusTrue, second.Status)
	require.True(t, second.ObservedAt.Equal(t2), "observed_at 跟随最新观测")
	require.True(t, second.LastTransitionAt.Equal(t1),
		"status 没变 ⇒ last_transition_at 不得被推进（否则「最后一次变化」= 「最后一次刷新」）")

	// 第三次：status 翻转 ⇒ last_transition_at = 本批 observed_at。
	t3 := t2.Add(5 * time.Minute)
	f.save(t, rule, domain.ProbeResult{
		Success: false, Error: domain.ProbeErrorUpstreamAuth, StatusCode: 401,
	}, state, t3)
	require.Zero(t, f.refresh(t))
	third := f.condition(t, domain.ProbeConditionTypeAvailability)
	require.NotNil(t, third)
	require.Equal(t, domain.ProbeConditionStatusFalse, third.Status)
	require.True(t, third.LastTransitionAt.Equal(t3),
		"status 改变 ⇒ last_transition_at = 本批 observed_at")
}

// TestConditionsFencing 是 **A15** 的锚点：fencing 不匹配的状态行不参与聚合；
// 本批账号没有 fresh 行 ⇒ 条件行被删除（不是留旧值）。
func TestConditionsFencing(t *testing.T) {
	t.Run("规则 revision 变了 ⇒ 旧观测被排除、条件行删除", func(t *testing.T) {
		f := newConditionFixture(t)
		rule := f.rule(t, "r1", domain.ProbeKindReachability, "", 0)
		probedAt := time.Date(2026, 11, 30, 7, 0, 0, 0, time.UTC)
		f.save(t, rule, domain.ProbeResult{Success: true, StatusCode: 200}, domain.ProbeRuleState{}, probedAt)
		require.Zero(t, f.refresh(t))
		require.NotNil(t, f.condition(t, domain.ProbeConditionTypeAvailability))

		// 编辑规则 ⇒ revision+1 ⇒ 旧状态行的 rule_revision 不再匹配。
		ctx := domain.WithAccountScope(f.ctx, domain.PlatformAccountScope())
		updated, err := f.repos.ProbeRules.UpdateProbeRule(ctx, rule.ID, domain.ProbeRule{
			Name: rule.Name, Model: "m", Prompt: "p", ExpectRegex: `^21$`,
			Format: domain.FormatOpenAIChat, Kind: domain.ProbeKindAnswer,
			// labels 随规则声明走：本用例只关心 revision 推进，声明保持不变。
			Labels:    qualityLabels(3),
			IntervalS: 60, Enabled: true,
		})
		require.NoError(t, err)
		require.Equal(t, rule.Revision+1, updated.Revision, "前提：revision 推进")

		require.Equal(t, int64(2), f.refresh(t), "本批账号已无 fresh 行 ⇒ 两条条件行都被删除")
		require.Nil(t, f.condition(t, domain.ProbeConditionTypeAvailability))
		require.Nil(t, f.condition(t, domain.ProbeConditionTypeAssertion))
	})

	t.Run("账号 identity_revision 变了 ⇒ 旧观测被排除", func(t *testing.T) {
		f := newConditionFixture(t)
		rule := f.rule(t, "r2", domain.ProbeKindReachability, "", 0)
		probedAt := time.Date(2026, 11, 30, 7, 30, 0, 0, time.UTC)
		f.save(t, rule, domain.ProbeResult{Success: true, StatusCode: 200}, domain.ProbeRuleState{}, probedAt)
		require.Zero(t, f.refresh(t))
		require.NotNil(t, f.condition(t, domain.ProbeConditionTypeAvailability))

		setAccountIdentityRevision(t, f.account.ID, 2)

		require.Equal(t, int64(2), f.refresh(t), "身份代际不匹配 ⇒ 旧观测不参与，条件行删除")
		require.Nil(t, f.condition(t, domain.ProbeConditionTypeAvailability))
	})
}

// TestConditionsContraction 是 **A16** 的锚点：删除较新的规则后，条件**回落到**仍在
// 的较旧观测（status 与 observed_at 一起回退），不是停在旧值。
//
// 这正是 v4 的单调时间戳守卫会做的事：把合法的收缩重算当成旧快照永久跳过。
func TestConditionsContraction(t *testing.T) {
	// both 建两条规则并各写一格观测：old 在 tOld 成功，new 在 tNew 失败。
	both := func(t *testing.T) (*conditionFixture, domain.ProbeRule, domain.ProbeRule, time.Time, time.Time) {
		t.Helper()
		f := newConditionFixture(t)
		old := f.rule(t, "old", domain.ProbeKindReachability, "", 0)
		newer := f.rule(t, "newer", domain.ProbeKindReachability, "", 0)
		tOld := time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC)
		tNew := tOld.Add(10 * time.Minute)
		f.save(t, old, domain.ProbeResult{Success: true, StatusCode: 200}, domain.ProbeRuleState{}, tOld)
		f.save(t, newer, domain.ProbeResult{
			Success: false, Error: domain.ProbeErrorUpstreamAuth, StatusCode: 401,
		}, domain.ProbeRuleState{}, tNew)
		require.Zero(t, f.refresh(t))
		cond := f.condition(t, domain.ProbeConditionTypeAvailability)
		require.NotNil(t, cond)
		require.Equal(t, domain.ProbeConditionStatusFalse, cond.Status, "前提：false 更差 ⇒ 胜出")
		require.True(t, cond.ObservedAt.Equal(tNew))
		return f, old, newer, tOld, tNew
	}

	t.Run("先删较新的规则 ⇒ 回落到较旧观测（status 与 observed_at 一起回退）", func(t *testing.T) {
		f, _, newer, tOld, tNew := both(t)
		ctx := domain.WithAccountScope(f.ctx, domain.PlatformAccountScope())
		deleteProbeRuleAndRefresh(t, f.repos, ctx, newer.ID)

		cond := f.condition(t, domain.ProbeConditionTypeAvailability)
		require.NotNil(t, cond, "较旧的观测仍在 ⇒ 条件行必须存在")
		require.Equal(t, domain.ProbeConditionStatusTrue, cond.Status,
			"收缩重算：条件必须回落到仍在的较旧观测（true），不得停在 false")
		require.True(t, cond.ObservedAt.Equal(tOld),
			"observed_at 必须**回退**到较旧观测时刻（允许回退是正确性的一部分）")
		require.True(t, cond.LastTransitionAt.Equal(tOld),
			"status 因收缩而改回较早观测的值 ⇒ last_transition_at 也随之提前")
		require.False(t, cond.ObservedAt.Equal(tNew), "不得停在旧值")
	})

	t.Run("先删较旧的规则 ⇒ 较新的观测继续支撑 false", func(t *testing.T) {
		f, old, _, tOld, tNew := both(t)
		ctx := domain.WithAccountScope(f.ctx, domain.PlatformAccountScope())
		deleteProbeRuleAndRefresh(t, f.repos, ctx, old.ID)

		cond := f.condition(t, domain.ProbeConditionTypeAvailability)
		require.NotNil(t, cond)
		require.Equal(t, domain.ProbeConditionStatusFalse, cond.Status)
		require.True(t, cond.ObservedAt.Equal(tNew), "较旧的观测消失不影响 observed_at（它来自较新的那行）")
		require.False(t, cond.ObservedAt.Equal(tOld))
	})
}

// deleteProbeRuleAndRefresh 复刻 **service** 的删除路径编排：删规则拿到「删除前的
// 历史命中集」，再走唯一的聚合语句刷新那些账号（spec §5.3 触发点②）。
//
// 为什么要在这里显式写第二步：数据层门面 `Repository.DeleteProbeRule` 是**纯委托**
// （刷新属于派生数据，它的 best-effort/取消免疫/八计数三条只在 service 实现）。
// 仓储用例钉的是聚合 SQL 的收缩语义，因此自查删 + 刷新两步；编排本身由
// `internal/service` 的用例覆盖。
func deleteProbeRuleAndRefresh(t *testing.T, repos *repository.Repository, ctx context.Context, ruleID int64) {
	t.Helper()
	accounts, err := repos.DeleteProbeRule(ctx, ruleID)
	require.NoError(t, err, "删除必须回传它删除前的历史命中集（否则收缩重算无从覆盖）")
	_, err = repos.RefreshProbeConditions(ctx, accounts)
	require.NoError(t, err)
}

// TestConditionsRuleLifecycle 是 **A17** 的锚点：规则删除/编辑走**真实**仓储路径时，
// 历史命中集的投影被刷新；他域规则 id ⇒ ErrNotFound 且**不触发刷新**；账号硬删 ⇒
// 条件行随 FK CASCADE 消失。
func TestConditionsRuleLifecycle(t *testing.T) {
	t.Run("删规则 ⇒ 历史命中账号的条件被重算掉", func(t *testing.T) {
		f := newConditionFixture(t)
		rule := f.rule(t, "lifecycle", domain.ProbeKindReachability, "", 0)
		probedAt := time.Date(2026, 11, 30, 5, 0, 0, 0, time.UTC)
		f.save(t, rule, domain.ProbeResult{Success: true, StatusCode: 200}, domain.ProbeRuleState{}, probedAt)
		require.Zero(t, f.refresh(t))
		require.NotNil(t, f.condition(t, domain.ProbeConditionTypeAvailability))

		ctx := domain.WithAccountScope(f.ctx, domain.PlatformAccountScope())
		deleteProbeRuleAndRefresh(t, f.repos, ctx, rule.ID)
		require.Nil(t, f.condition(t, domain.ProbeConditionTypeAvailability),
			"规则删了、也没有其它规则覆盖 ⇒ 条件行必须消失")
	})

	t.Run("他域规则 id ⇒ ErrNotFound 且不触发任何刷新", func(t *testing.T) {
		f := newConditionFixture(t)
		rule := f.rule(t, "owned", domain.ProbeKindReachability, "", 0)
		probedAt := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)
		f.save(t, rule, domain.ProbeResult{Success: true, StatusCode: 200}, domain.ProbeRuleState{}, probedAt)
		require.Zero(t, f.refresh(t))
		before := f.condition(t, domain.ProbeConditionTypeAvailability)
		require.NotNil(t, before)

		// 供应商 42 去删平台规则 ⇒ 越域，404 语义，且条件行必须原封不动。
		supplierCtx := domain.WithAccountScope(f.ctx, domain.SupplierAccountScope(42))
		accounts, err := f.repos.DeleteProbeRule(supplierCtx, rule.ID)
		require.ErrorIs(t, err, repository.ErrNotFound,
			"越域规则 id 必须 404（不区分不存在/他人，§6）")
		require.Nil(t, accounts, "越域删除不得回传任何命中集（也就不会触发任何刷新）")

		after := f.condition(t, domain.ProbeConditionTypeAvailability)
		require.NotNil(t, after, "越域删除不得触发任何写活动（包括派生数据重算）")
		require.Equal(t, before.Status, after.Status)
		require.True(t, before.ObservedAt.Equal(after.ObservedAt))
	})

	t.Run("账号硬删 ⇒ 条件行随 FK CASCADE 消失", func(t *testing.T) {
		f := newConditionFixture(t)
		rule := f.rule(t, "cascade", domain.ProbeKindReachability, "", 0)
		probedAt := time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC)
		f.save(t, rule, domain.ProbeResult{Success: true, StatusCode: 200}, domain.ProbeRuleState{}, probedAt)
		require.Zero(t, f.refresh(t))
		require.NotNil(t, f.condition(t, domain.ProbeConditionTypeAvailability))

		hardDeleteAccount(t, f.account.ID)
		require.Nil(t, f.condition(t, domain.ProbeConditionTypeAvailability),
			"账号硬删后条件行必须级联消失（否则留下永远不会更新的孤儿投影）")
	})
}

// TestRefreshConditionsEmptyBatch 钉住空批的 no-op 语义：不查库、不报错。
//
// 它值得一条断言是因为「首个 tick」与「规则没有历史命中」都会走到空批——若实现
// 把它当成 SQL 错误（ANY('{}') 在旧实现里曾拼出非法语句），整条 worker 会停摆。
func TestRefreshConditionsEmptyBatch(t *testing.T) {
	f := newConditionFixture(t)
	deleted, err := f.repos.RefreshProbeConditions(f.ctx, nil)
	require.NoError(t, err)
	require.Zero(t, deleted)
	rows, err := f.repos.ListAccountConditions(f.ctx, f.account.ID)
	require.NoError(t, err)
	require.Empty(t, rows, "空批不得凭空造出条件行")
}

// TestConditionsLabelsAggregate 是 **A8** 的锚点：账号级 labels 的三条聚合语义
// （spec §4.3(c) / §11 U2），每一条都对应一个「写错了也 200」的静默错值：
//
//  1. 同 key 同值（来自多条规则）⇒ 只出现**一条** label（对象天然去重）；
//  2. 同 key **不同**值 ⇒ 取**最小 `rule_id`** 的声明（确定性 tie-break，不是语义优劣）；
//     删掉 `ORDER BY … f.rule_id` 后这一格变成「哪一行先返回就是谁」= 不确定；
//  3. fresh 判据：规则编辑（revision+1）或账号代际变化后，旧状态行**不再**产生 label
//     （与 items 的聚合共用同一 fresh 片段——两面若分叉，labels 会永久挂着已停用规则的结论）。
//
// 判别力（各自独立）：把 `if _, taken := out[key]; taken` 换成直接赋值 ⇒ 2 红；
// 把 ORDER BY 的 `l.key` 去掉 ⇒ 2 可能随机红（顺序不再按 key 稳定）；
// 把 fresh 片段的 fencing 去掉 ⇒ 3 红。
func TestConditionsLabelsAggregate(t *testing.T) {
	f := newConditionFixture(t)
	ctx := domain.WithAccountScope(f.ctx, domain.PlatformAccountScope())
	probedAt := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

	// 三条规则：两条声明同一个 key 的**同一个**值，一条声明同一个 key 的**另一个**值。
	// 名称前缀决定 id 顺序：同值时谁占位无所谓（值相同），异值时必须是**更小 id** 的那条。
	first := f.ruleWithLabels(t, "agg-first", domain.ProbeLabels{
		"probe.quality": {Value: "suspect", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinConsecutiveAnswerFailures: 1}},
	})
	second := f.ruleWithLabels(t, "agg-second", domain.ProbeLabels{
		"probe.quality": {Value: "degraded", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinConsecutiveAnswerFailures: 1}},
	})
	third := f.ruleWithLabels(t, "agg-third", domain.ProbeLabels{
		"probe.quality": {Value: "suspect", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinConsecutiveAnswerFailures: 1}},
	})
	require.Less(t, first.ID, second.ID, "前提：夹具的 id 顺序与名字顺序一致")
	require.Less(t, second.ID, third.ID)

	// 三格都命中各自的声明（计数 1 ≥ 阈值 1），且都是 fresh。
	for _, rule := range []domain.ProbeRule{first, second, third} {
		f.save(t, rule, domain.ProbeResult{Success: true, OutputPreview: "42", StatusCode: 200},
			domain.ProbeRuleState{}, probedAt)
	}

	labels, err := f.repos.AccountConditions.AccountConditionLabels(f.ctx, f.account.ID)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"probe.quality": "suspect"}, labels,
		"同 key 多值 ⇒ 最小 rule_id 胜（suspect 来自 id 最小的规则）；同 key 同值 ⇒ 只留一条")

	// 把最小的那条规则改成「不命中」⇒ 次小的声明接棒（degraded）。
	// 这一步同时证明聚合是**按规则 id**而不是按声明内容排的。
	edited, err := f.repos.ProbeRules.UpdateProbeRule(ctx, first.ID, domain.ProbeRule{
		Name: first.Name, Model: "m", Prompt: "p", Format: domain.FormatOpenAIChat,
		Kind: domain.ProbeKindAnswer,
		Labels: domain.ProbeLabels{"probe.quality": {Value: "suspect", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinConsecutiveAnswerFailures: 5}}}, // 计数 1 < 5 ⇒ 不再命中
		IntervalS: 60, Enabled: true,
	})
	require.NoError(t, err)
	require.Equal(t, first.Revision+1, edited.Revision)

	// ③ fresh 判据：first 的旧状态行 rule_revision 已落后 ⇒ 它整条掉出 fresh 片段，
	// 于是 labels 只剩 second（degraded）与 third（suspect，但 id 更大 ⇒ 不占位）。
	f.save(t, edited, domain.ProbeResult{Success: true, OutputPreview: "42", StatusCode: 200},
		domain.ProbeRuleState{}, probedAt)
	labels, err = f.repos.AccountConditions.AccountConditionLabels(f.ctx, f.account.ID)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"probe.quality": "degraded"}, labels,
		"编辑后的规则按**新**声明求值（陈旧行不再参与）；同 key 仍取最小 id")

	// ④ 账号代际变化：所有状态行的 identity_revision 都落后 ⇒ labels 为空（不是「保留旧值」）。
	setAccountIdentityRevision(t, f.account.ID, 2)
	labels, err = f.repos.AccountConditions.AccountConditionLabels(f.ctx, f.account.ID)
	require.NoError(t, err)
	require.Empty(t, labels, "代际 fencing 失败 ⇒ 无 label（与 items 的投影同源）")
}

// ruleWithLabels 建一条声明了指定 labels 的 answer 规则（A8 的夹具）。
func (f *conditionFixture) ruleWithLabels(t *testing.T, name string, labels domain.ProbeLabels) domain.ProbeRule {
	t.Helper()
	ctx := domain.WithAccountScope(f.ctx, domain.PlatformAccountScope())
	rule, err := f.repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: name, Model: "m", Prompt: "p", ExpectRegex: `^21$`,
		Format: domain.FormatOpenAIChat, Kind: domain.ProbeKindAnswer,
		Labels: labels, IntervalS: 60, Enabled: true,
	})
	require.NoError(t, err)
	return rule
}
