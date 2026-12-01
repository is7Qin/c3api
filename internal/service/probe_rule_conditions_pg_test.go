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
		Name:              "conditions-rule",
		Targets:           domain.ProbeTargets{Accounts: []int64{accountID}},
		Model:             "m1",
		Prompt:            "answer 21",
		Format:            domain.FormatOpenAIChat,
		Kind:              domain.ProbeKindAnswer,
		DegradedThreshold: domain.ProbeDefaultDegradedThreshold,
		IntervalS:         60,
		Enabled:           true,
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

// seedDegradedState 写一条「计数已达降智阈值」的状态格（outcome='fail'）。
//
// 三条判别路径的差别**只**在 `probed_at` 与 `rule_revision` 两列：其余列保持逐字
// 相同，这样「旧判据命中、fresh 判据不命中」只能是这两列造成的——fresh = probed_at
// 非空 + 双向 fencing（§5.3）。
func seedDegradedState(t *testing.T, repos *repository.Repository, rule domain.ProbeRule,
	account *domain.Account, ruleRevision int64, probedAt *time.Time) {
	t.Helper()
	// 阈值取**该规则自己**的（spec §4.2）：种子只写计数，判定由 fresh 片段 join 出阈值。
	threshold := rule.DegradedThreshold
	require.Positive(t, threshold, "seedDegradedState 需要一条 answer 规则（阈值 > 0）")
	observed := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	require.NoError(t, repos.SaveState(context.Background(), domain.ProbeRuleState{
		RuleID:                    rule.ID,
		AccountID:                 account.ID,
		IdentityRevision:          account.IdentityRevision,
		RuleRevision:              ruleRevision,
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

	// ④ 与 ⑤ 是 **B-1 的两个杀变异子用例**：谓词里的 `f.degraded_threshold > 0` 前置项
	// 与「阈值取该行所属规则」这两条判别特征，此前在真库上零覆盖（夹具全是 answer +
	// 阈值 3）——把 SQL 改成「删掉 `>0`」或「阈值换成字面量 3」，全仓曾是绿的。
	t.Run("④ 非 answer 规则（阈值 0）的确定性失败不得降智（删掉 `>0` 前置项即红）", func(t *testing.T) {
		svc, repos := newCodexImportPG(t)
		ctx := context.Background()
		tplID := seedProbeConditionsTemplate(t, repos)
		owner := seedSupplierUserSvc(t, repos, "labels-reach-owner@example.com")
		ownerCtx := scopeCtxSvc(owner.ID)
		acc := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "labels-reach")

		in := probeConditionsInput(acc.ID)
		in.Name = "labels-reachability"
		in.Kind = domain.ProbeKindReachability
		in.ExpectRegex = ""      // kind != answer ⇒ 正则必须为空
		in.DegradedThreshold = 0 // 0010 的双向 CHECK：非 answer 恒 0
		view, err := svc.CreateProbeRule(ownerCtx, in)
		require.NoError(t, err)
		rule := view.Rule
		require.Zero(t, rule.DegradedThreshold, "前提：非 answer 规则的阈值落库为 0")

		// 生产真实形态：可达性规则确定性失败（凭据被拒）⇒ availability/assertion 都是
		// false，而 `Observe` 只对 kind=answer 推进 consecutive_answer_failures ⇒ 这一格
		// 的计数**必然**是 0。判据 `0 > 0 && 0 >= 0` = false 才是对的。
		seedFreshState(t, repos, rule, acc, 1, 0, domain.ProbeErrorUpstreamAuth, &probed)
		_, err = repos.RefreshProbeConditions(ctx, []int64{acc.ID})
		require.NoError(t, err)

		got, err := svc.GetAccountConditions(ownerCtx, acc.ID)
		require.NoError(t, err)
		require.Len(t, got.Items, 2,
			"前提：这一格确实 fresh 进了投影（否则下面的 labels 空是空集造成的，不是判据正确）")
		require.Empty(t, got.Labels,
			"阈值 0 ⇒ 永不降智：删掉 `degraded_threshold > 0` 后 `0 >= 0` 恒真 ⇒ 每条非 answer 规则都让账号永久 degraded")
	})

	t.Run("⑤ 降智按**行所属规则**的阈值（阈值 5 + 计数 3 不得降智；同账号阈值 3 才降智）", func(t *testing.T) {
		svc, repos := newCodexImportPG(t)
		ctx := context.Background()
		tplID := seedProbeConditionsTemplate(t, repos)
		owner := seedSupplierUserSvc(t, repos, "labels-threshold-owner@example.com")
		ownerCtx := scopeCtxSvc(owner.ID)
		acc := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "labels-threshold")

		inHigh := probeConditionsInput(acc.ID)
		inHigh.Name = "labels-threshold-5"
		inHigh.DegradedThreshold = 5
		viewHigh, err := svc.CreateProbeRule(ownerCtx, inHigh)
		require.NoError(t, err)

		inLow := probeConditionsInput(acc.ID)
		inLow.Name = "labels-threshold-3"
		inLow.DegradedThreshold = 3
		viewLow, err := svc.CreateProbeRule(ownerCtx, inLow)
		require.NoError(t, err)

		// 同一条计数（连续答错 3）先只落在阈值 5 的规则上 ⇒ 3 < 5，**不得**降智。
		// 把 SQL 的阈值换成字面量 3（0008..0010 时代的全局口径）⇒ 3 >= 3 ⇒ 恒降智 ⇒ 红。
		seedFreshState(t, repos, viewHigh.Rule, acc, 3, 3, "", &probed)
		_, err = repos.RefreshProbeConditions(ctx, []int64{acc.ID})
		require.NoError(t, err)

		got, err := svc.GetAccountConditions(ownerCtx, acc.ID)
		require.NoError(t, err)
		require.Len(t, got.Items, 2, "前提：这一格确实 fresh 进了投影（items 非空才说明 labels 空不是空集造成）")
		require.Empty(t, got.Labels,
			"计数 3 < 该规则阈值 5 ⇒ 不得降智；阈值写死成 3 会让这一格降智（同一账号两条规则给出同一结论）")

		// 同一账号再加一条阈值 3 的规则，同一计数 3 ⇒ 这时才降智。两条断言合起来证明
		// labels 用的是**行所属规则**的阈值，而不是任何包级默认值（spec §1 结论 1）。
		seedFreshState(t, repos, viewLow.Rule, acc, 3, 3, "", &probed)
		_, err = repos.RefreshProbeConditions(ctx, []int64{acc.ID})
		require.NoError(t, err)

		after, err := svc.GetAccountConditions(ownerCtx, acc.ID)
		require.NoError(t, err)
		require.Len(t, after.Items, 2, "account_conditions 按 (account_id, type) 聚合 ⇒ 仍是两行")
		require.Equal(t, map[string]string{probeLabelQuality: probeLabelDegraded}, after.Labels,
			"阈值 3 的那条规则达阈 ⇒ labels 才降智")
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

// TestProbeDegradedPerRuleThreshold 是 **A5** 的锚点，也是本规格第一条可验证结论
// （spec §1 结论 1）的现场复现：
//
//	**同一个账号、同一份计数（连续答错 3 次），在阈值 3 的规则下是降智、
//	在阈值 5 的规则下不是。**
//
// 全局阈值（0008..0010 时代的 `degradedThreshold = 3`）不可能产生这个结果：两行会
// 得到同一个结论。因此把任何一处（SQL 谓词 / Go 派生 / handler 投影）退回包级默认值，
// 本用例必然红。
func TestProbeDegradedPerRuleThreshold(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	tplID := seedProbeConditionsTemplate(t, repos)
	owner := seedSupplierUserSvc(t, repos, "threshold-owner@example.com")
	ownerCtx := scopeCtxSvc(owner.ID)
	acc := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "threshold-acc")

	probed := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	inLow := probeConditionsInput(acc.ID)
	inLow.Name = "threshold-3"
	inLow.DegradedThreshold = 3
	viewLow, err := svc.CreateProbeRule(ownerCtx, inLow)
	require.NoError(t, err)

	inHigh := probeConditionsInput(acc.ID)
	inHigh.Name = "threshold-5"
	inHigh.DegradedThreshold = 5
	viewHigh, err := svc.CreateProbeRule(ownerCtx, inHigh)
	require.NoError(t, err)
	require.Equal(t, 3, viewLow.Rule.DegradedThreshold, "前提：阈值真的落库并读回")
	require.Equal(t, 5, viewHigh.Rule.DegradedThreshold)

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

	require.Equal(t, 3, low.DegradedThreshold, "阈值必须随行带回（来自 r.degraded_threshold）")
	require.Equal(t, 5, high.DegradedThreshold)
	require.Equal(t, 3, low.ConsecutiveAnswerFailures)
	require.Equal(t, 3, high.ConsecutiveAnswerFailures, "前提：两格的事实完全相同")

	require.True(t, low.IsDegraded(low.DegradedThreshold), "计数 3 ≥ 阈值 3 ⇒ 降智")
	require.False(t, high.IsDegraded(high.DegradedThreshold), "计数 3 < 阈值 5 ⇒ 不降智")

	// 过滤面同源（SQL 谓词的集合必须只含阈值 3 的那一格）。
	filtered, ftotal, err := svc.ListProbeRuleStates(ownerCtx,
		ProbeRuleStateQuery{AccountID: acc.ID, DegradedOnly: true, Limit: 10})
	require.NoError(t, err)
	require.Equal(t, int64(1), ftotal)
	require.Len(t, filtered, 1)
	require.Equal(t, viewLow.Rule.ID, filtered[0].RuleID,
		"DegradedOnly 必须按**行所属规则**的阈值筛（全局阈值会把两格都算进来或都排除）")
}
