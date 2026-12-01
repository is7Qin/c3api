// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// probe_rule_contract_test.go 是 A18 的**契约面**（handler 层）：七事实列 + 可空
// probed_at + 目标选择器/摘要/脏值标记 + 账号条件投影的搬运形状。
//
// 为什么在 handler 层再钉一遍（service 已断言值、生成物已有类型）：
//   - `probed_at` 的可空性、`targets` 的**省略键**语义、七事实列的 JSON 键名都是
//     **wire 契约**，只有编解码一次才能证明；类型层面的 required/nullable 说明不了
//     `null` 到底是 `nil` 还是零值。
//   - 「空维度省略键」是库内规范形与读面形状的对齐点：写成 `null` 或 `[]` 都会让
//     前端把「不设限」渲染成「没有任何目标」。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// decodeJSONObject 把响应体解成通用 map（判**键是否存在**，不是判结构体字段）。
func decodeJSONObject(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(body, &out), string(body))
	return out
}

// TestProbeRuleStateView 是 A18 的状态格契约快照：
// 七个事实列逐字段透传，probed_at 为 null 时是 JSON null，`labels` 由域判定派生
// （`ProbeLabels.Match`：行事实 + 行所属规则声明的 label）。
func TestProbeRuleStateView(t *testing.T) {
	observed := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	probed := observed.Add(-time.Minute)

	t.Run("七事实列 + probed_at", func(t *testing.T) {
		api, store, _ := newProbeTestHandler(t, &probeStub{})
		store.mu.Lock()
		store.probeRuleStates = []domain.ProbeRuleState{{
			RuleID: 1, AccountID: 2, RuleName: "r", AccountName: "a",
			// 行所属规则声明的种子 label + kind：判据的两个输入都由查询随行带回。
			Labels:              qualityLabelDecl(3),
			Kind:                domain.ProbeKindAnswer,
			ConsecutiveFailures: 2, ConsecutiveAnswerFailures: 0,
			ObservedAt: observed, NextDueAt: observed.Add(5 * time.Minute),
			RuleRevision: 3, IdentityRevision: 4,
			AvailabilityStatus: domain.ProbeConditionStatusFalse,
			AssertionStatus:    domain.ProbeConditionStatusUnknown,
			LatencyMS:          321,
			StatusCode:         401,
			ErrorClass:         domain.ProbeErrorUpstreamAuth,
			PreviewTruncated:   false,
			ProbedAt:           &probed,
		}}
		store.mu.Unlock()

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules/states", http.NoBody)
		api.GetProbeRuleStates(rec, req, probeRuleStateParams(nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		body := decodeJSONObject(t, rec.Body.Bytes())
		items, ok := body["items"].([]any)
		require.True(t, ok)
		require.Len(t, items, 1)
		item, ok := items[0].(map[string]any)
		require.True(t, ok)

		require.Equal(t, string(domain.ProbeConditionStatusFalse), item["availability_status"])
		require.Equal(t, string(domain.ProbeConditionStatusUnknown), item["assertion_status"])
		require.Equal(t, float64(321), item["latency_ms"])
		require.Equal(t, float64(401), item["status_code"])
		require.Equal(t, domain.ProbeErrorUpstreamAuth, item["error_class"])
		require.Equal(t, false, item["preview_truncated"])
		require.Equal(t, probed.Format(time.RFC3339), item["probed_at"],
			"probed_at 原样回显真观测时刻（跳过路径不写它）")
		require.Equal(t, map[string]any{}, item["labels"],
			"连续答错为 0 ⇒ 空对象（契约 required，`{}` = 无 label，不是 null）")
		// contract 收缩：outcome/reason 已从库与契约里消失（0011 + spec §4.3）。
		require.NotContains(t, item, "outcome", "状态格不得再有 outcome 字段")
		require.NotContains(t, item, "reason", "状态格不得再有 reason 字段")
	})

	t.Run("probed_at 为 null（遗留行）", func(t *testing.T) {
		api, store, _ := newProbeTestHandler(t, &probeStub{})
		store.mu.Lock()
		store.probeRuleStates = []domain.ProbeRuleState{{
			RuleID: 1, AccountID: 2, RuleName: "r", AccountName: "a",
			Labels: qualityLabelDecl(3), Kind: domain.ProbeKindAnswer,
			// 0008 之前的行没有真观测时刻；availability/assertion 也是空串
			// （迁移把既有行回填成 unknown 之前的形态）。
			AvailabilityStatus: "", AssertionStatus: "",
			ObservedAt: observed, NextDueAt: observed.Add(time.Minute),
		}}
		store.mu.Unlock()

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules/states", http.NoBody)
		api.GetProbeRuleStates(rec, req, probeRuleStateParams(nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		body := decodeJSONObject(t, rec.Body.Bytes())
		items := body["items"].([]any)
		item := items[0].(map[string]any)

		value, present := item["probed_at"]
		require.True(t, present, "probed_at 是 required + nullable ⇒ 键必须存在")
		require.Nil(t, value, "没有真观测 ⇒ JSON null（不是零值时间串）")

		// 空状态归一成 unknown（三态里唯一安全的默认：压成 false 会把一批账号报成坏的）。
		require.Equal(t, string(domain.ProbeConditionStatusUnknown), item["availability_status"])
		require.Equal(t, string(domain.ProbeConditionStatusUnknown), item["assertion_status"])
	})
}

// TestProbeRuleViewTargets 是 A18 的规则读面契约：
// 空维度省略键、摘要恒有三维数组、脏值标记与 targets={} 同帧返回。
func TestProbeRuleViewTargets(t *testing.T) {
	rule := domain.ProbeRule{
		ID: 1, OwnerUID: 0, Name: "r", Model: "m1", Prompt: "p",
		Targets: domain.ProbeTargets{Groups: []int64{5}, Accounts: []int64{7, 9}},
		Format:  domain.FormatAnthropic, Kind: domain.ProbeKindLatency, LatencyBudgetMS: 1200,
		IntervalS: 60, Enabled: true, Revision: 2,
		CreatedAt: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 11, 30, 10, 1, 0, 0, time.UTC),
	}
	corrupt := rule
	corrupt.ID = 2
	corrupt.Name = "bad"

	api, store, _ := newProbeTestHandler(t, &probeStub{})
	store.mu.Lock()
	store.probeRules = []domain.ProbeRule{rule, corrupt}
	store.probeRulesByID = map[int64]domain.ProbeRule{1: rule, 2: corrupt}
	store.probeRuleCorrupt = map[int64]bool{2: true}
	store.probeTargetMatches = map[repository.ProbeTargetRef]int64{
		{Dim: domain.ProbeTargetDimAccounts, ID: 9}: 0, // 9 未命中
	}
	store.mu.Unlock()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules", http.NoBody)
	api.GetProbeRules(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	body := decodeJSONObject(t, rec.Body.Bytes())
	items := body["items"].([]any)
	require.Len(t, items, 2)
	good := items[0].(map[string]any)
	bad := items[1].(map[string]any)

	// 选择器：空的 templates 维**省略键**（契约与库内规范形都要求）。
	targets := good["targets"].(map[string]any)
	require.NotContains(t, targets, "templates", "空维度必须省略键（不写 null / []）")
	require.Equal(t, []any{float64(5)}, targets["groups"])
	require.Equal(t, []any{float64(7), float64(9)}, targets["accounts"])

	// 语义参数：format/kind/budget 原样搬运（不是展示字段）。
	require.Equal(t, string(domain.FormatAnthropic), good["format"])
	require.Equal(t, string(domain.ProbeKindLatency), good["kind"])
	require.Equal(t, float64(1200), good["latency_budget_ms"])

	// 摘要：三维数组恒存在（required），unmatched 逐 id。
	summary := good["target_summary"].(map[string]any)
	require.Equal(t, []any{float64(5)}, summary["groups"])
	require.Equal(t, []any{}, summary["templates"], "空维度的摘要数组是 [] 而不是 null")
	unmatched := summary["unmatched"].(map[string]any)
	require.Equal(t, []any{float64(9)}, unmatched["accounts"], "命中 0 的引用进 unmatched")
	require.Nil(t, summary["resolved_accounts"],
		"多维选择器的合取基数当前无法精确给出 ⇒ null（不是 0）")
	require.Equal(t, false, good["targets_corrupt"])

	// 脏值行：targets={} + targets_corrupt=true（同一帧返回，缺一即不可判读）。
	require.Equal(t, map[string]any{}, bad["targets"], "脏值时 targets 是空对象")
	require.Equal(t, true, bad["targets_corrupt"])
	badSummary := bad["target_summary"].(map[string]any)
	require.Equal(t, []any{}, badSummary["groups"], "脏规则的摘要留空（不猜）")
}

// TestGetAccountsIdConditions 是 A18 的条件读面契约：items/labels 原样搬运、
// 无观测时是空数组 + 空对象（不是 null）、越域/缺失 404。
func TestGetAccountsIdConditions(t *testing.T) {
	observed := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	t.Run("items + labels", func(t *testing.T) {
		api, store, accID := newProbeTestHandler(t, &probeStub{})
		store.mu.Lock()
		store.probeAccountConditions = []domain.AccountCondition{{
			AccountID: accID, Type: domain.ProbeConditionTypeAvailability,
			Status: domain.ProbeConditionStatusFalse, Reason: domain.ProbeErrorUpstreamAuth,
			ObservedAt: observed, LastTransitionAt: observed.Add(-time.Hour), ObservedGeneration: 4,
		}}
		// labels 现算：新鲜行源给出求值结果 ⇒ 原样搬进契约。fresh（probed_at 非空 +
		// 双向 fencing）与求值是仓储 SQL 的事实，这里只验 map 被搬成「空对象不是 null」。
		store.probeLabels = map[string]string{"probe.quality": "degraded"}
		store.mu.Unlock()

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/accounts/2/conditions", http.NoBody)
		api.GetAccountsIdConditions(rec, req, accID)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		body := decodeJSONObject(t, rec.Body.Bytes())
		items := body["items"].([]any)
		require.Len(t, items, 1)
		item := items[0].(map[string]any)
		require.Equal(t, string(domain.ProbeConditionTypeAvailability), item["type"])
		require.Equal(t, string(domain.ProbeConditionStatusFalse), item["status"])
		require.Equal(t, domain.ProbeErrorUpstreamAuth, item["reason"])
		require.Equal(t, float64(4), item["observed_generation"])

		labels := body["labels"].(map[string]any)
		require.Equal(t, "degraded", labels["probe.quality"],
			"labels 现算（不是快照）：状态格达阈值 ⇒ degraded")
	})

	t.Run("无观测 ⇒ [] + {}（不是 null）", func(t *testing.T) {
		api, _, accID := newProbeTestHandler(t, &probeStub{})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/accounts/2/conditions", http.NoBody)
		api.GetAccountsIdConditions(rec, req, accID)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		body := decodeJSONObject(t, rec.Body.Bytes())
		require.Equal(t, []any{}, body["items"])
		require.Equal(t, map[string]any{}, body["labels"])
	})

	t.Run("账号缺失 ⇒ 404", func(t *testing.T) {
		api, store, _ := newProbeTestHandler(t, &probeStub{})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/accounts/999/conditions", http.NoBody)
		api.GetAccountsIdConditions(rec, req, 999)
		require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		store.mu.Lock()
		require.Empty(t, store.probeAccountConditionsIDs, "404 之后不得再读条件行")
		store.mu.Unlock()
	})
}
