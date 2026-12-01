// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_conditions_pg_test.go 是 A17 的**服务面**（真实 PG）：规则的编辑/删除
// 走真实 service → repository 路径，事件驱动刷新历史命中集；越域规则 id ⇒ 404 且
// **不触发任何刷新**（§6）。
//
// 为什么这条必须在 service 层再测一遍（repository 侧已有 TestConditionsRuleLifecycle）：
// 触发点②的编排（提交后刷新、历史命中集的取数、越域不写）在 **service**，repository
// 只提供两条原语。漏掉编排时 repository 用例依然全绿。
//
// 跑法：go test ./internal/service -run 'TestConditions(RuleLifecycleHTTP|DeleteRefreshCoversHistorySet)' -count=1

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// seedProbeConditionsTemplate 造一个只支持 openai-chat + 模型 m1 的静态 key 模板。
func seedProbeConditionsTemplate(t *testing.T, repos *repository.Repository) int64 {
	t.Helper()
	tpl, err := repos.Templates.CreateTemplate(context.Background(), &domain.Template{
		Name:             "probe-conditions-tpl",
		BaseURL:          "https://upstream.example.com",
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat},
		Models:           []string{"m1"},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	return tpl.ID
}

// probeConditionsInput 是「只探这一个账号」的最小规则入参。
func probeConditionsInput(accountID int64) ProbeRuleInput {
	return ProbeRuleInput{
		Name:      "conditions-rule",
		Targets:   domain.ProbeTargets{Accounts: []int64{accountID}},
		Model:     "m1",
		Prompt:    "answer 21",
		Format:    domain.FormatOpenAIChat,
		Kind:      domain.ProbeKindAnswer,
		Labels:    qualityLabelSpec(3),
		IntervalS: 60,
		Enabled:   true,
	}
}

// seedProbeObservation 写一条**真观测**状态行（probed_at 非空 ⇒ 参与条件投影）。
func seedProbeObservation(t *testing.T, repos *repository.Repository, rule domain.ProbeRule, account *domain.Account) {
	t.Helper()
	probedAt := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	require.NoError(t, repos.SaveState(context.Background(), domain.ProbeRuleState{
		RuleID:                    rule.ID,
		AccountID:                 account.ID,
		IdentityRevision:          account.IdentityRevision,
		RuleRevision:              rule.Revision,
		ConsecutiveFailures:       1,
		ConsecutiveAnswerFailures: 1,
		NextDueAt:                 probedAt.Add(time.Hour),
		ObservedAt:                probedAt,
		AvailabilityStatus:        domain.ProbeConditionStatusTrue,
		AssertionStatus:           domain.ProbeConditionStatusFalse,
		LatencyMS:                 42,
		StatusCode:                200,
		ErrorClass:                "",
		PreviewTruncated:          false,
		ProbedAt:                  &probedAt,
	}))
}

// TestConditionsRuleLifecycleHTTP 是 A17 的服务面：
//
//	① 删除规则 ⇒ 历史命中集的条件行被重算（状态行随 CASCADE 消失 ⇒ 条件行消失）；
//	② 编辑规则（revision+1）⇒ 旧状态行被 fencing 排除 ⇒ 条件行同样消失；
//	③ 越域规则 id ⇒ 404，**且不触发任何刷新**（条件行原样保留）。
func TestConditionsRuleLifecycleHTTP(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	tplID := seedProbeConditionsTemplate(t, repos)
	owner := seedSupplierUserSvc(t, repos, "conditions-owner@example.com")
	other := seedSupplierUserSvc(t, repos, "conditions-other@example.com")
	acc := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "conditions-acc")
	ownerCtx := scopeCtxSvc(owner.ID)

	// 建规则（供应商面 ⇒ owner_uid = owner）。
	view, err := svc.CreateProbeRule(ownerCtx, probeConditionsInput(acc.ID))
	require.NoError(t, err)
	rule := view.Rule
	require.Equal(t, owner.ID, rule.OwnerUID, "归属由作用域决定（请求体不携带）")
	require.Equal(t, []int64{acc.ID}, rule.Targets.Accounts)
	require.Equal(t, domain.FormatOpenAIChat, rule.Format)

	// 真观测 + 投影：availability / assertion 两行条件。
	seedProbeObservation(t, repos, rule, acc)
	_, err = repos.RefreshProbeConditions(ctx, []int64{acc.ID})
	require.NoError(t, err)
	conds, err := repos.ListAccountConditions(ownerCtx, acc.ID)
	require.NoError(t, err)
	require.Len(t, conds, 2, "一行状态格扇出两行条件（availability + assertion）")

	// ③ 越域删除 ⇒ 404 且不刷新（条件行原样保留）。
	err = svc.DeleteProbeRule(scopeCtxSvc(other.ID), rule.ID)
	require.ErrorIs(t, err, ErrNotFound, "越域规则 id 必须 404（不泄露存在性）")
	conds, err = repos.ListAccountConditions(ownerCtx, acc.ID)
	require.NoError(t, err)
	require.Len(t, conds, 2, "越域请求不得触发任何条件刷新（§6）")

	// ① 本人删除 ⇒ 状态行级联消失 + 历史命中集重算 ⇒ 条件行消失。
	require.NoError(t, svc.DeleteProbeRule(ownerCtx, rule.ID))
	conds, err = repos.ListAccountConditions(ownerCtx, acc.ID)
	require.NoError(t, err)
	require.Empty(t, conds, "删除规则后不再有 fresh 观测 ⇒ 条件行必须被删除")

	// ② 编辑规则（revision+1）：旧状态行被 fencing 排除 ⇒ 条件行消失。
	view, err = svc.CreateProbeRule(ownerCtx, probeConditionsInput(acc.ID))
	require.NoError(t, err)
	updatedRule := view.Rule
	seedProbeObservation(t, repos, updatedRule, acc)
	_, err = repos.RefreshProbeConditions(ctx, []int64{acc.ID})
	require.NoError(t, err)
	conds, err = repos.ListAccountConditions(ownerCtx, acc.ID)
	require.NoError(t, err)
	require.Len(t, conds, 2)

	in := probeConditionsInput(acc.ID)
	in.Prompt = "answer 22"
	_, err = svc.UpdateProbeRule(ownerCtx, updatedRule.ID, in)
	require.NoError(t, err)
	conds, err = repos.ListAccountConditions(ownerCtx, acc.ID)
	require.NoError(t, err)
	require.Empty(t, conds,
		"编辑推进 revision ⇒ 旧观测被 fencing 排除 ⇒ 提交后的重算必须把条件行删掉"+
			"（这正是「掉出目标集的账号永远不刷新」空洞的反面）")

	// 条件读面在真实库上的口径：账号存在但无 fresh 观测 ⇒ 空 items + 空 labels。
	accountView, err := svc.GetAccountConditions(ownerCtx, acc.ID)
	require.NoError(t, err)
	require.Empty(t, accountView.Items)
	require.Empty(t, accountView.Labels)

	// 越域读条件 ⇒ 404（走既有账号读面的作用域谓词）。
	_, err = svc.GetAccountConditions(scopeCtxSvc(other.ID), acc.ID)
	require.ErrorIs(t, err, ErrNotFound)
}

// TestConditionsDeleteRefreshCoversHistorySet 是 P6（A-F1/B-F1）的**真库**锚点：
// 删除规则的刷新必须计入 service 的八计数，并覆盖删除语句回传的整个历史命中集。
//
// 判别力：删除路径的刷新一度落在数据层门面（service 看不到它重算了哪些账号 ⇒
// `conditions_refreshed` 永远不含删除驱动）；「挪回 service 但漏计数」是同一缺陷
// 的第二种写法。两者都让读面把「已重算的账号数」报低。这里用两个账号（= 两个历史
// 命中）把「增长 == 命中账号数」钉死，同时断言条件行真的被删掉、删除返回 nil。
func TestConditionsDeleteRefreshCoversHistorySet(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	tplID := seedProbeConditionsTemplate(t, repos)
	owner := seedSupplierUserSvc(t, repos, "conditions-delete-owner@example.com")
	ownerCtx := scopeCtxSvc(owner.ID)
	a1 := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "conditions-del-1")
	a2 := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "conditions-del-2")

	view, err := svc.CreateProbeRule(ownerCtx, ProbeRuleInput{
		Name:      "conditions-delete-rule",
		Targets:   domain.ProbeTargets{Accounts: []int64{a1.ID, a2.ID}},
		Model:     "m1",
		Prompt:    "answer 21",
		Format:    domain.FormatOpenAIChat,
		Kind:      domain.ProbeKindAnswer,
		IntervalS: 60,
		Enabled:   true,
	})
	require.NoError(t, err)
	rule := view.Rule

	// 两个账号各一格真观测 + 一次投影 ⇒ 每账号两行条件。
	for _, acc := range []*domain.Account{a1, a2} {
		seedProbeObservation(t, repos, rule, acc)
	}
	_, err = repos.RefreshProbeConditions(ownerCtx, []int64{a1.ID, a2.ID})
	require.NoError(t, err)
	for _, acc := range []*domain.Account{a1, a2} {
		conds, cerr := repos.ListAccountConditions(ownerCtx, acc.ID)
		require.NoError(t, cerr)
		require.Len(t, conds, 2, "前提：每账号两行条件（availability + assertion）")
	}
	require.Zero(t, svc.probeRuleStats.conditionsRefreshed.Load(),
		"前提：直接调仓储不经过 service 计数")

	require.NoError(t, svc.DeleteProbeRule(ownerCtx, rule.ID))

	for _, acc := range []*domain.Account{a1, a2} {
		conds, cerr := repos.ListAccountConditions(ownerCtx, acc.ID)
		require.NoError(t, cerr)
		require.Empty(t, conds, "规则删了 ⇒ 历史命中账号的条件行必须被重算掉")
	}
	require.Equal(t, int64(2), svc.probeRuleStats.conditionsRefreshed.Load(),
		"删除驱动的刷新必须计入 conditions_refreshed，且 == 历史命中账号数")
	require.Equal(t, int64(4), svc.probeRuleStats.conditionsDeleted.Load(),
		"两个账号 × 两行条件 ⇒ conditions_deleted 必须记满 4")
}

// seedDegradedState 写一条「计数已达该规则声明的 label 阈值」的状态格。
//
// 三条判别路径的差别**只**在 `probed_at` 与 `rule_revision` 两列：其余列保持逐字
// 相同，这样「旧判据命中、fresh 判据不命中」只能是这两列造成的——fresh = probed_at
// 非空 + 双向 fencing（§5.3）。
func seedDegradedState(t *testing.T, repos *repository.Repository, rule domain.ProbeRule,
	account *domain.Account, ruleRevision int64, probedAt *time.Time) {
	t.Helper()
	// 阈值取**该规则自己声明的**（spec §4.2）：种子只写计数，判定由 fresh 片段 join 出
	// 声明并在这一行事实上求值（seed 的计数恰好等于阈值 ⇒ 边界 `>=` 命中）。
	threshold := qualityThresholdOf(t, rule)
	require.Positive(t, threshold, "seedDegradedState 需要一条声明了种子 label 的 answer 规则")
	count := int(threshold)
	observed := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	require.NoError(t, repos.SaveState(context.Background(), domain.ProbeRuleState{
		RuleID:                    rule.ID,
		AccountID:                 account.ID,
		IdentityRevision:          account.IdentityRevision,
		RuleRevision:              ruleRevision,
		ConsecutiveFailures:       count,
		ConsecutiveAnswerFailures: count,
		NextDueAt:                 observed.Add(time.Hour),
		ObservedAt:                observed,
		AvailabilityStatus:        domain.ProbeConditionStatusTrue,
		AssertionStatus:           domain.ProbeConditionStatusFalse,
		LatencyMS:                 42,
		StatusCode:                200,
		ProbedAt:                  probedAt,
	}))
}

// stateListLabelHits 用**不带 fresh 判据**的状态列表过滤（`label=key=value`）数该账号
// 的命中行。
//
// 它是这套用例的对照组：命中 1 行 ⇒「labels 若还走状态列表就会报 degraded」。没有这个
// 前提，三条断言在旧实现上也可能绿（格子里根本没有达阈的计数）。
func stateListLabelHits(t *testing.T, repos *repository.Repository, ctx context.Context,
	accountID int64, key, value string) int {
	t.Helper()
	rows, _, err := repos.ListProbeRuleStates(ctx, repository.ProbeRuleStateQuery{
		AccountID: accountID, LabelFilter: &domain.ProbeLabelKeyValue{Key: key, Value: value}, Limit: 1,
	})
	require.NoError(t, err)
	return len(rows)
}

// qualityThresholdOf 取规则声明的 answer-失败阈值（夹具需要「与规则声明一致」的计数）。
//
// 扫**所有** label（不写死 `probe.quality`）：阈值是每条 label 自己的判据，测试里既有
// 种子 key 也有 `probe.strict` 这类自命名的 key，取值的判据必须是「哪个 key 声明了这条
// 事实」而不是「key 叫什么」。
func qualityThresholdOf(t *testing.T, rule domain.ProbeRule) int64 {
	t.Helper()
	return answerThresholdOf(t, rule.Labels)
}

// answerThresholdOf 从**声明**里取 `min_consecutive_answer_failures` 的阈值。
func answerThresholdOf(t *testing.T, labels domain.ProbeLabels) int64 {
	t.Helper()
	for _, spec := range labels {
		if threshold, ok := spec.When[domain.ProbeLabelFactMinConsecutiveAnswerFailures]; ok {
			return threshold
		}
	}
	require.Fail(t, "夹具前提：规则必须声明一条带 min_consecutive_answer_failures 的 label（服务端不种子）")
	return 0
}

// conditionOfType 取 items 里某个 type 的条件行（缺失即失败）。
func conditionOfType(t *testing.T, items []domain.AccountCondition, condType string) domain.AccountCondition {
	t.Helper()
	for _, item := range items {
		if item.Type == condType {
			return item
		}
	}
	require.Failf(t, "condition type missing", "items 里没有 %s", condType)
	return domain.AccountCondition{}
}

// TestConditionsLabelsRequireFresh 是 P7-F1 的**真库**锚点：`labels`
// （`probe.quality=degraded`）必须与 items 用**同一 fresh 片段**判据（probed_at 非空 +
// 双向 fencing），而不是「存在一条 outcome='fail' 且计数达阈值 的状态格」。
//
// 三条判别路径（每一条在旧实现上都是确定性红，且预先用 legacyDegradedHits 证明
// 「旧判据确实命中」）：
//
//	① 非 fresh 的降智格（0008 遗留格 probed_at IS NULL / rule_revision 落后）
//	   ⇒ items 与 labels **同时**空；
//	② 真探过且降智 ⇒ labels=degraded，且 items 的 assertion=false 就是产生它的那条事实；
//	③ 规则停用（revision+1，旧格仍在）⇒ labels 不再 degraded（停用的规则不再被巡检，
//	   旧格永远不会自己更新——这正是永久错位的来源）。
func TestConditionsLabelsRequireFresh(t *testing.T) {
	probed := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	t.Run("① 非 fresh（probed_at 为空 / rule_revision 落后）⇒ items 与 labels 同时空", func(t *testing.T) {
		svc, repos := newCodexImportPG(t)
		ctx := context.Background()
		tplID := seedProbeConditionsTemplate(t, repos)
		owner := seedSupplierUserSvc(t, repos, "labels-stale-owner@example.com")
		ownerCtx := scopeCtxSvc(owner.ID)
		legacyAcc := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "labels-legacy")
		fencedAcc := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "labels-fenced")

		in := probeConditionsInput(legacyAcc.ID)
		in.Targets = domain.ProbeTargets{Accounts: []int64{legacyAcc.ID, fencedAcc.ID}}
		view, err := svc.CreateProbeRule(ownerCtx, in)
		require.NoError(t, err)
		// 推进一次 revision：下面用旧 revision 写一格「落后于规则」的状态。
		edited := in
		edited.Prompt = "answer 21 (edited)"
		view, err = svc.UpdateProbeRule(ownerCtx, view.Rule.ID, edited)
		require.NoError(t, err)
		rule := view.Rule
		require.Equal(t, int64(2), rule.Revision, "前提：规则已推进到 revision=2")

		// ①a 0008 升级后的遗留格：probed_at 为 NULL（真观测列缺失）。
		seedDegradedState(t, repos, rule, legacyAcc, rule.Revision, nil)
		// ①b 规则编辑前的旧格：rule_revision 落后 ⇒ 被 fencing 排除。
		seedDegradedState(t, repos, rule, fencedAcc, rule.Revision-1, &probed)
		require.Equal(t, 1, stateListLabelHits(t, repos, ownerCtx, legacyAcc.ID, "probe.quality", "degraded"),
			"前提：状态列表的 label 过滤（无 fresh）确实命中这一格——labels 若仍用它就会报 degraded")
		require.Equal(t, 1, stateListLabelHits(t, repos, ownerCtx, fencedAcc.ID, "probe.quality", "degraded"))

		// 投影刷新：没有 fresh 行 ⇒ items 必须为空（此前也没有可删的条件行）。
		deleted, err := repos.RefreshProbeConditions(ctx, []int64{legacyAcc.ID, fencedAcc.ID})
		require.NoError(t, err)
		require.Zero(t, deleted, "前提：两个账号都没有 fresh 过，此前不存在条件行")

		for _, acc := range []*domain.Account{legacyAcc, fencedAcc} {
			got, gerr := svc.GetAccountConditions(ownerCtx, acc.ID)
			require.NoError(t, gerr)
			require.Empty(t, got.Items, "非 fresh 观测不进投影")
			require.Empty(t, got.Labels,
				"labels 必须与 items 同时空：旧判据会让 degraded 永久挂着（P7-F1）")
		}
	})

	t.Run("② 真探过且降智 ⇒ labels=degraded（与 items 同源）", func(t *testing.T) {
		svc, repos := newCodexImportPG(t)
		ctx := context.Background()
		tplID := seedProbeConditionsTemplate(t, repos)
		owner := seedSupplierUserSvc(t, repos, "labels-fresh-owner@example.com")
		ownerCtx := scopeCtxSvc(owner.ID)
		acc := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "labels-fresh")

		view, err := svc.CreateProbeRule(ownerCtx, probeConditionsInput(acc.ID))
		require.NoError(t, err)
		rule := view.Rule

		seedDegradedState(t, repos, rule, acc, rule.Revision, &probed)
		_, err = repos.RefreshProbeConditions(ctx, []int64{acc.ID})
		require.NoError(t, err)

		got, err := svc.GetAccountConditions(ownerCtx, acc.ID)
		require.NoError(t, err)
		require.Len(t, got.Items, 2, "真观测 ⇒ 一行状态格扇出两行条件")
		require.Equal(t, map[string]string{"probe.quality": "degraded"}, got.Labels)

		// 同源证据：产生 label 的那条事实（assertion=false）就是 items 里的这一行。
		assertion := conditionOfType(t, got.Items, domain.ProbeConditionTypeAssertion)
		require.Equal(t, domain.ProbeConditionStatusFalse, assertion.Status)
	})

	t.Run("③ 规则停用（revision+1）⇒ labels 不再 degraded", func(t *testing.T) {
		svc, repos := newCodexImportPG(t)
		ctx := context.Background()
		tplID := seedProbeConditionsTemplate(t, repos)
		owner := seedSupplierUserSvc(t, repos, "labels-disable-owner@example.com")
		ownerCtx := scopeCtxSvc(owner.ID)
		acc := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "labels-disable")

		view, err := svc.CreateProbeRule(ownerCtx, probeConditionsInput(acc.ID))
		require.NoError(t, err)
		rule := view.Rule

		seedDegradedState(t, repos, rule, acc, rule.Revision, &probed)
		_, err = repos.RefreshProbeConditions(ctx, []int64{acc.ID})
		require.NoError(t, err)
		before, err := svc.GetAccountConditions(ownerCtx, acc.ID)
		require.NoError(t, err)
		require.Len(t, before.Items, 2, "前提：停用前 items 有投影")
		require.Equal(t, map[string]string{"probe.quality": "degraded"}, before.Labels,
			"前提：停用前 labels 是 degraded")

		// 停用 = 一次编辑（revision+1）⇒ 旧格被 fencing 排除；事件驱动刷新删掉条件行。
		disabled := probeConditionsInput(acc.ID)
		disabled.Enabled = false
		_, err = svc.UpdateProbeRule(ownerCtx, rule.ID, disabled)
		require.NoError(t, err)
		require.Equal(t, 1, stateListLabelHits(t, repos, ownerCtx, acc.ID, "probe.quality", "degraded"),
			"前提：旧格仍在且状态列表的 label 过滤照命中——停用的规则不再被巡检，旧格永远不会自己更新")

		got, err := svc.GetAccountConditions(ownerCtx, acc.ID)
		require.NoError(t, err)
		require.Empty(t, got.Items, "编辑推进 revision ⇒ 旧观测被 fencing 排除")
		require.Empty(t, got.Labels,
			"停用的规则不再产生观测 ⇒ 旧状态格不得继续撑起 degraded（P7-F1 的路径①）")
	})

	// ④ 的 kind 前置项与「脏 spec 的类型门」由 `TestProbeLabelsAnswerCounterNeedsAnswerKind`
	// 承担（A6 的 (c) 面 bearer）；⑤ 的「按行所属规则判定」由
	// `TestProbeLabelsPerRuleThreshold` 承担。它们从这里搬出去，是因为那两条是**杀变异**
	// 用例（删掉 SQL 的某一道门就必须红），需要自己的夹具与独立的 `-run` 名字。

	t.Run("⑤ labels 按**行所属规则声明的**阈值判定", func(t *testing.T) {
		svc, repos := newCodexImportPG(t)
		ctx := context.Background()
		tplID := seedProbeConditionsTemplate(t, repos)
		owner := seedSupplierUserSvc(t, repos, "labels-threshold-owner@example.com")
		ownerCtx := scopeCtxSvc(owner.ID)
		acc := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "labels-threshold")

		// 两条规则**声明同一个值、不同阈值**，但用不同的 label key：同一 key 会被
		// 「最小 rule_id 胜」的聚合规则吃掉一格，用不同 key 才能同时看到两条结论。
		inHigh := probeConditionsInput(acc.ID)
		inHigh.Name = "labels-threshold-5"
		inHigh.Labels = qualityLabelSpec(5)
		viewHigh, err := svc.CreateProbeRule(ownerCtx, inHigh)
		require.NoError(t, err)

		// 同一条计数（连续答错 3）先只落在阈值 5 的规则上 ⇒ 3 < 5，**不得**命中。
		// 把判据换成任何固定阈值（3）⇒ 3 >= 3 ⇒ 恒命中 ⇒ 红。
		seedFreshState(t, repos, viewHigh.Rule, acc, 3, 3, "", &probed)
		_, err = repos.RefreshProbeConditions(ctx, []int64{acc.ID})
		require.NoError(t, err)

		got, err := svc.GetAccountConditions(ownerCtx, acc.ID)
		require.NoError(t, err)
		require.Len(t, got.Items, 2,
			"前提：这一格确实 fresh 进了投影（items 非空才说明 labels 空不是空集造成）")
		require.Empty(t, got.Labels,
			"计数 3 < 该规则声明的阈值 5 ⇒ 不得命中；阈值写死成 3 会让这一格命中")

		// 同一账号再加一条阈值 3 的规则（声明另一个 key），同一计数 3 ⇒ 这时才命中。
		// 两条断言合起来证明判据用的是**行所属规则声明的**阈值，而不是任何包级默认值。
		inLow := probeConditionsInput(acc.ID)
		inLow.Name = "labels-threshold-3"
		inLow.Labels = domain.ProbeLabels{"probe.strict": {Value: "degraded", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinConsecutiveAnswerFailures: 3}}}
		viewLow, err := svc.CreateProbeRule(ownerCtx, inLow)
		require.NoError(t, err)
		seedFreshState(t, repos, viewLow.Rule, acc, 3, 3, "", &probed)
		_, err = repos.RefreshProbeConditions(ctx, []int64{acc.ID})
		require.NoError(t, err)

		after, err := svc.GetAccountConditions(ownerCtx, acc.ID)
		require.NoError(t, err)
		require.Len(t, after.Items, 2, "account_conditions 按 (account_id, type) 聚合 ⇒ 仍是两行")
		require.Equal(t, map[string]string{"probe.strict": "degraded"}, after.Labels,
			"只有阈值 3 的那条规则达阈 ⇒ 只有它的 label 出现（阈值 5 的仍不命中）")
	})
}

// seedAnswerFailures 写一条指定「连续答错次数」的真观测状态行（A5 的夹具）。
//
// 与 seedDegradedState 的差别：后者按**规则自己的阈值**造计数（用于「达阈即降智」
// 的用例），这里显式给计数，好让同一条计数落在不同阈值的两侧。
func seedAnswerFailures(t *testing.T, repos *repository.Repository, rule domain.ProbeRule,
	account *domain.Account, answers int, probedAt time.Time) {
	t.Helper()
	require.NoError(t, repos.SaveState(context.Background(), domain.ProbeRuleState{
		RuleID:                    rule.ID,
		AccountID:                 account.ID,
		IdentityRevision:          account.IdentityRevision,
		RuleRevision:              rule.Revision,
		ConsecutiveFailures:       answers,
		ConsecutiveAnswerFailures: answers,
		NextDueAt:                 probedAt.Add(time.Hour),
		ObservedAt:                probedAt,
		AvailabilityStatus:        domain.ProbeConditionStatusTrue,
		AssertionStatus:           domain.ProbeConditionStatusFalse,
		StatusCode:                200,
		ProbedAt:                  &probedAt,
	}))
}

// seedFreshState 写一条**指定两个计数**的真观测状态行（fresh：`probed_at` 非空 + 两
// 代际都和规则/账号对齐）。
//
// 与已有种子的分工：`seedDegradedState` 按规则自己的阈值造「恰好达阈」的计数；
// `seedAnswerFailures` 给同一计数落在两条 answer 规则两侧；这里额外支持**非 answer
// 规则**（阈值 0，计数本来就不会被 `Observe` 推进）与任意错误面，因为 B-1 要钉的正是
// 「阈值 0 的规则 + 确定性失败的格」与「计数落在阈值哪一侧」这两格。
//
// errorClass 决定两个事实列（与 `domain.Observe` 的两条路径一致）：空串 = 拿到上游
// 响应但答错（availability=true / assertion=false）；非空 = 确定性失败
// （availability=false；reachability 规则下 assertion 也等于 availability）。
//
// **覆盖域**（N2）：本夹具的 `assertion_status` 恒写 false，因此只支持 `Observe` 会产出
// false 的两种形态——answer + 空 error_class（正则不匹配）、以及 reachability（断言=可用
// 性，确定性失败即 false）。**answer + 非空 error_class 不在此列**：`Observe` 对「没拿到
// 答案」判 `assertion=unknown`（不能把超时/凭据错算成答错），那种格要另写夹具，不能靠
// 这里放宽断言去凑。
func seedFreshState(t *testing.T, repos *repository.Repository, rule domain.ProbeRule,
	account *domain.Account, failures, answerFailures int, errorClass string, probedAt *time.Time) {
	t.Helper()
	require.False(t, rule.Kind == domain.ProbeKindAnswer && errorClass != "",
		"answer + 非空 error_class 的 assertion 是 unknown（见 domain.Observe）：本夹具不支持这一格")
	availability := domain.ProbeConditionStatusTrue
	if errorClass != "" {
		availability = domain.ProbeErrorAvailability(errorClass)
	}
	observed := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	require.NoError(t, repos.SaveState(context.Background(), domain.ProbeRuleState{
		RuleID:                    rule.ID,
		AccountID:                 account.ID,
		IdentityRevision:          account.IdentityRevision,
		RuleRevision:              rule.Revision,
		ConsecutiveFailures:       failures,
		ConsecutiveAnswerFailures: answerFailures,
		NextDueAt:                 observed.Add(time.Hour),
		ObservedAt:                observed,
		AvailabilityStatus:        availability,
		AssertionStatus:           domain.ProbeConditionStatusFalse,
		LatencyMS:                 42,
		StatusCode:                200,
		ErrorClass:                errorClass,
		ProbedAt:                  probedAt,
	}))
}

// TestProbeLabelsPerRuleThreshold 是 **A5** 的锚点，也是本规格第一条可验证结论
// （spec §1 结论 1）的现场复现：
//
//	**同一个账号、同一份计数（连续答错 3 次），在声明阈值 3 的规则下命中 label、
//	在声明阈值 5 的规则下不命中。**
//
// 全局阈值（0008..0010 时代的 `degradedThreshold = 3`）不可能产生这个结果：两行会
// 得到同一个结论。因此把任何一处（conditions 的 LATERAL / states 的过滤谓词 /
// `Match`）退回包级默认值，本用例必然红。
//
// 两条规则声明**不同的 label key**（`probe.quality` / `probe.strict`）：同一 key 会被
// 「最小 rule_id 胜」的聚合（spec U2）吃掉一格，那样就看不到「两条规则各自独立判定」。
func TestProbeLabelsPerRuleThreshold(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	tplID := seedProbeConditionsTemplate(t, repos)
	owner := seedSupplierUserSvc(t, repos, "threshold-owner@example.com")
	ownerCtx := scopeCtxSvc(owner.ID)
	acc := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "threshold-acc")

	probed := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	inLow := probeConditionsInput(acc.ID)
	inLow.Name = "threshold-3"
	inLow.Labels = domain.ProbeLabels{"probe.strict": {Value: "degraded", When: domain.ProbeLabelWhen{
		domain.ProbeLabelFactMinConsecutiveAnswerFailures: 3}}}
	viewLow, err := svc.CreateProbeRule(ownerCtx, inLow)
	require.NoError(t, err)

	inHigh := probeConditionsInput(acc.ID)
	inHigh.Name = "threshold-5"
	inHigh.Labels = qualityLabelSpec(5)
	viewHigh, err := svc.CreateProbeRule(ownerCtx, inHigh)
	require.NoError(t, err)
	require.Equal(t, int64(3), qualityThresholdOf(t, viewLow.Rule), "前提：阈值真的落库并读回")
	require.Equal(t, int64(5), qualityThresholdOf(t, viewHigh.Rule))

	// 同一条计数（3）写进两条规则的状态格。
	seedAnswerFailures(t, repos, viewLow.Rule, acc, 3, probed)
	seedAnswerFailures(t, repos, viewHigh.Rule, acc, 3, probed)

	states, total, err := svc.ListProbeRuleStates(ownerCtx,
		ProbeRuleStateQuery{AccountID: acc.ID, Limit: 10})
	require.NoError(t, err)
	require.Equal(t, int64(2), total, "两条规则各一格")
	require.Len(t, states, 2)

	byRule := make(map[int64]domain.ProbeRuleState, len(states))
	for _, st := range states {
		byRule[st.RuleID] = st
	}
	low, ok := byRule[viewLow.Rule.ID]
	require.True(t, ok)
	high, ok := byRule[viewHigh.Rule.ID]
	require.True(t, ok)

	// 声明与 kind 必须随行带回（判据的**入参**：没有它们 Match 无从求值）。
	require.Equal(t, int64(3), qualityThresholdOfRow(t, low.Labels), "阈值必须随行带回（来自 r.labels）")
	require.Equal(t, int64(5), qualityThresholdOfRow(t, high.Labels))
	require.Equal(t, domain.ProbeKindAnswer, low.Kind)
	require.Equal(t, 3, low.ConsecutiveAnswerFailures)
	require.Equal(t, 3, high.ConsecutiveAnswerFailures, "前提：两格的事实完全相同")

	require.Equal(t, map[string]string{"probe.strict": "degraded"}, low.Labels.Match(low),
		"计数 3 ≥ 声明阈值 3 ⇒ 命中")
	require.Empty(t, high.Labels.Match(high), "计数 3 < 声明阈值 5 ⇒ 不命中")

	// 过滤面同源（SQL 谓词的集合必须只含阈值 3 的那一格）。
	filtered, ftotal, err := svc.ListProbeRuleStates(ownerCtx,
		ProbeRuleStateQuery{AccountID: acc.ID,
			LabelFilter: &domain.ProbeLabelKeyValue{Key: "probe.strict", Value: "degraded"}, Limit: 10})
	require.NoError(t, err)
	require.Equal(t, int64(1), ftotal)
	require.Len(t, filtered, 1)
	require.Equal(t, viewLow.Rule.ID, filtered[0].RuleID,
		"label 过滤必须按**行所属规则声明的**阈值筛（全局阈值会把两格都算进来或都排除）")
}

// qualityThresholdOfRow 从**行带回的**声明里取阈值（与 qualityThresholdOf 的差别：
// 后者的入参是规则，这里的状态行只有 labels 没有规则）。
func qualityThresholdOfRow(t *testing.T, labels domain.ProbeLabels) int64 {
	t.Helper()
	return answerThresholdOf(t, labels)
}
