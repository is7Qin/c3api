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
		Outcome:                   domain.ProbeOutcomeFail,
		Reason:                    "",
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

// seedDegradedState 写一条「计数已达降智阈值」的状态格（outcome='fail'）。
//
// 三条判别路径的差别**只**在 `probed_at` 与 `rule_revision` 两列：其余列保持逐字
// 相同，这样「旧判据命中、fresh 判据不命中」只能是这两列造成的——fresh = probed_at
// 非空 + 双向 fencing（§5.3）。
func seedDegradedState(t *testing.T, repos *repository.Repository, rule domain.ProbeRule,
	account *domain.Account, ruleRevision int64, probedAt *time.Time) {
	t.Helper()
	threshold := domain.ProbeDegradedThreshold()
	observed := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	require.NoError(t, repos.SaveState(context.Background(), domain.ProbeRuleState{
		RuleID:                    rule.ID,
		AccountID:                 account.ID,
		IdentityRevision:          account.IdentityRevision,
		RuleRevision:              ruleRevision,
		Outcome:                   domain.ProbeOutcomeFail,
		ConsecutiveFailures:       threshold,
		ConsecutiveAnswerFailures: threshold,
		NextDueAt:                 observed.Add(time.Hour),
		ObservedAt:                observed,
		AvailabilityStatus:        domain.ProbeConditionStatusTrue,
		AssertionStatus:           domain.ProbeConditionStatusFalse,
		LatencyMS:                 42,
		StatusCode:                200,
		ProbedAt:                  probedAt,
	}))
}

// legacyDegradedHits 用**旧判据**（`ListProbeRuleStates` 的 degraded 筛选：只有
// outcome/计数，没有 fresh）数该账号的命中行。
//
// 它是这套用例的对照组：命中 1 行 ⇒「labels 若还走旧判据就会报 degraded」。没有这个
// 前提，三条断言在旧实现上也可能绿（格子里根本没有达阈值的计数）。
func legacyDegradedHits(t *testing.T, repos *repository.Repository, ctx context.Context, accountID int64) int {
	t.Helper()
	rows, _, err := repos.ListProbeRuleStates(ctx, repository.ProbeRuleStateQuery{
		AccountID: accountID, DegradedOnly: true, Limit: 1,
	})
	require.NoError(t, err)
	return len(rows)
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
		require.Equal(t, 1, legacyDegradedHits(t, repos, ownerCtx, legacyAcc.ID),
			"前提：旧判据（无 fresh）确实命中这一格——labels 若仍用它就会报 degraded")
		require.Equal(t, 1, legacyDegradedHits(t, repos, ownerCtx, fencedAcc.ID))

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
		require.Equal(t, map[string]string{probeLabelQuality: probeLabelDegraded}, got.Labels)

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
		require.Equal(t, map[string]string{probeLabelQuality: probeLabelDegraded}, before.Labels,
			"前提：停用前 labels 是 degraded")

		// 停用 = 一次编辑（revision+1）⇒ 旧格被 fencing 排除；事件驱动刷新删掉条件行。
		disabled := probeConditionsInput(acc.ID)
		disabled.Enabled = false
		_, err = svc.UpdateProbeRule(ownerCtx, rule.ID, disabled)
		require.NoError(t, err)
		require.Equal(t, 1, legacyDegradedHits(t, repos, ownerCtx, acc.ID),
			"前提：旧格仍在且旧判据照命中——停用的规则不再被巡检，旧格永远不会自己更新")

		got, err := svc.GetAccountConditions(ownerCtx, acc.ID)
		require.NoError(t, err)
		require.Empty(t, got.Items, "编辑推进 revision ⇒ 旧观测被 fencing 排除")
		require.Empty(t, got.Labels,
			"停用的规则不再产生观测 ⇒ 旧状态格不得继续撑起 degraded（P7-F1 的路径①）")
	})
}
