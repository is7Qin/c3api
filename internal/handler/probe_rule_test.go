// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// probe_rule_test.go 是探测规则管理面的 **handler 层**用例。
//
// 为什么需要它：本支新增 internal/handler/probe_rule.go 231 行生产代码，
// 此前 **0 个** handler 级 Test。已证实的后果：把 probeRuleStateView 里的
// `Degraded: state.IsDegraded()` 改成 `Degraded: false`，全仓测试**不红**——
// 而前端红灯（降智标记）的唯一来源就是这个字段。
//
// 这一层只做契约搬运，因此用例全部钉「搬运动作」本身：
//
//	query 投影   参数有没有真的传到 service（未传与「筛选没命中」在响应上同形）
//	enum 校验    非法 outcome 必须 400，不能静默返回空列表（契约是 enum）
//	派生字段透传  degraded 必须来自 domain.IsDegraded，不是 handler 自己算的
//	回执形状     skipped=true 时 test/verdict 都为 null
//	作用域       供应商面只看得到自己规则的格子（handler 级，不是 repository 级）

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

// probeRuleStateParams 构造 GetProbeRuleStates 的生成型参数（指针语义保住三态）。
func probeRuleStateParams(mutate func(*GetProbeRuleStatesParams)) GetProbeRuleStatesParams {
	var p GetProbeRuleStatesParams
	if mutate != nil {
		mutate(&p)
	}
	return p
}

// TestGetProbeRuleStatesQueryProjection 钉住 query → service 的**逐字段**投影。
//
// 判别力：把任意一行赋值删掉（例如 `query.Outcome = ...`），对应用例立刻红——
// 因为断言读的是 fakeStore 收到的 repository.ProbeRuleStateQuery，而不是响应体。
// 只断言响应码的话，「参数被丢掉」与「筛选没命中」都会得到 200 + 空列表，
// 那就是一条恒真的用例。
func TestGetProbeRuleStatesQueryProjection(t *testing.T) {
	ruleID := int64(5)
	accountID := int64(9)
	outcome := GetProbeRuleStatesParamsOutcome(domain.ProbeOutcomeFail)
	degraded := true
	limit := 25
	offset := 50

	t.Run("全部字段都传到 service", func(t *testing.T) {
		api, store, _ := newProbeTestHandler(t, &probeStub{})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules/states", http.NoBody)
		api.GetProbeRuleStates(rec, req, probeRuleStateParams(func(p *GetProbeRuleStatesParams) {
			p.RuleId, p.AccountId, p.Outcome = &ruleID, &accountID, &outcome
			p.Degraded, p.Limit, p.Offset = &degraded, &limit, &offset
		}))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		store.mu.Lock()
		queries := append([]repository.ProbeRuleStateQuery(nil), store.probeRuleStateQueries...)
		store.mu.Unlock()
		require.Len(t, queries, 1, "一次请求只查一次")
		require.Equal(t, int64(5), queries[0].RuleID, "rule_id 必须透传")
		require.Equal(t, int64(9), queries[0].AccountID, "account_id 必须透传")
		require.Equal(t, domain.ProbeOutcomeFail, queries[0].Outcome, "outcome 必须透传")
		require.True(t, queries[0].DegradedOnly, "degraded=true ⇒ DegradedOnly")
		require.Equal(t, 25, queries[0].Limit, "limit 必须透传")
		require.Equal(t, 50, queries[0].Offset, "offset 必须透传")
	})

	t.Run("缺席 = 零值（不过滤）而不是误传", func(t *testing.T) {
		api, store, _ := newProbeTestHandler(t, &probeStub{})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules/states", http.NoBody)
		api.GetProbeRuleStates(rec, req, probeRuleStateParams(nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		store.mu.Lock()
		queries := append([]repository.ProbeRuleStateQuery(nil), store.probeRuleStateQueries...)
		store.mu.Unlock()
		require.Len(t, queries, 1)
		require.Equal(t, repository.ProbeRuleStateQuery{}, queries[0],
			"全部参数缺席 ⇒ 零值 query（0/0/空串/false/false），不得被填成任何过滤值")
	})

	t.Run("degraded 三态：显式 false 与缺席同义", func(t *testing.T) {
		// degraded 是 bool 指针，false 与 nil 在**这里**必须等价（都不过滤）：
		// 契约里它不是枚举而是开关，「不是降智」不是一个筛选条件。
		api, store, _ := newProbeTestHandler(t, &probeStub{})
		no := false
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules/states", http.NoBody)
		api.GetProbeRuleStates(rec, req, probeRuleStateParams(func(p *GetProbeRuleStatesParams) {
			p.Degraded = &no
		}))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		store.mu.Lock()
		queries := append([]repository.ProbeRuleStateQuery(nil), store.probeRuleStateQueries...)
		store.mu.Unlock()
		require.Len(t, queries, 1)
		require.False(t, queries[0].DegradedOnly, "degraded=false 不得被当成过滤条件")
	})
}

// TestGetProbeRuleStatesRejectsInvalidOutcome 钉住 outcome 的**枚举校验**。
//
// 缺陷现场：契约写 `enum: [pass, fail]`，但 oapi-codegen 只把 enum 生成成
// string 别名、不校验值域，于是 `outcome=bogus` 一路走到 SQL 的
// `s.outcome = $n`，命中 0 行 ⇒ **200 + 空列表**。调用方无法区分「这个结论没有
// 格子」与「你拼错了一个枚举值」，而后者本该是一个立刻可见的 400。
//
// 判别力：删掉 GetProbeRuleStates 里的 ProbeOutcomeValid 分支 ⇒ 三个非法值子用例
// 全红（拿到 200）。合法值必须仍然 200——否则「凡是 outcome 都拒」会假绿。
func TestGetProbeRuleStatesRejectsInvalidOutcome(t *testing.T) {
	for _, bad := range []string{"bogus", "", "PASS", "fail ", "no-output"} {
		t.Run("非法值 "+bad+" ⇒ 400", func(t *testing.T) {
			api, store, _ := newProbeTestHandler(t, &probeStub{})
			outcome := GetProbeRuleStatesParamsOutcome(bad)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules/states", http.NoBody)
			api.GetProbeRuleStates(rec, req, probeRuleStateParams(func(p *GetProbeRuleStatesParams) {
				p.Outcome = &outcome
			}))

			require.Equal(t, http.StatusBadRequest, rec.Code,
				"outcome=%q 不在 enum [pass, fail] 里 ⇒ 必须 400，不得静默返回空列表：%s", bad, rec.Body.String())
			var body map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			require.Contains(t, body, "error", "错误体必须是契约 ErrorResponse: %s", rec.Body.String())
			require.Contains(t, body["error"], "outcome", "文案要点出是哪个参数: %s", rec.Body.String())

			store.mu.Lock()
			n := len(store.probeRuleStateQueries)
			store.mu.Unlock()
			require.Zero(t, n, "400 之后**不得**再查库（非法枚举不该触达存储面）")
		})
	}

	// 合法值必须照常通过——否则上面的 400 可能只是「凡是 outcome 都拒」。
	for _, ok := range []string{domain.ProbeOutcomePass, domain.ProbeOutcomeFail} {
		t.Run("合法值 "+ok+" ⇒ 200", func(t *testing.T) {
			api, store, _ := newProbeTestHandler(t, &probeStub{})
			outcome := GetProbeRuleStatesParamsOutcome(ok)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules/states", http.NoBody)
			api.GetProbeRuleStates(rec, req, probeRuleStateParams(func(p *GetProbeRuleStatesParams) {
				p.Outcome = &outcome
			}))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			store.mu.Lock()
			queries := append([]repository.ProbeRuleStateQuery(nil), store.probeRuleStateQueries...)
			store.mu.Unlock()
			require.Len(t, queries, 1)
			require.Equal(t, ok, queries[0].Outcome, "合法枚举必须原样透传")
		})
	}
}

// TestProbeRuleStateViewDegradedPassthrough 钉住 degraded 的**来源**。
//
// 这是 brief 点名的现场：把 probeRuleStateView 里的
// `Degraded: state.IsDegraded()` 改成 `Degraded: false`，全仓测试曾经**不红**。
// 而前端降智红灯的唯一来源就是这个字段。
//
// 判别力：上述变异 ⇒ 本用例的「降智格」子用例红；「未达阈值」子用例保持绿
// （它本就该 false），因此本用例同时证明了它不是恒真断言。
func TestProbeRuleStateViewDegradedPassthrough(t *testing.T) {
	threshold := domain.ProbeDegradedThreshold()

	for _, tc := range []struct {
		name string
		// answerFailures 连续答错次数（决定 IsDegraded）。
		answerFailures int
		outcome        string
		want           bool
	}{
		{"达阈值 ⇒ 降智", threshold, domain.ProbeOutcomeFail, true},
		{"超阈值 ⇒ 降智", threshold + 1, domain.ProbeOutcomeFail, true},
		{"差一次 ⇒ 不降智", threshold - 1, domain.ProbeOutcomeFail, false},
		{"pass 且计数高 ⇒ 不降智（IsDegraded 还要求 outcome=fail）", threshold + 5, domain.ProbeOutcomePass, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, store, _ := newProbeTestHandler(t, &probeStub{})
			state := domain.ProbeRuleState{
				RuleID: 1, AccountID: 2, RuleName: "r", AccountName: "a",
				Outcome: tc.outcome, ConsecutiveFailures: tc.answerFailures,
				ConsecutiveAnswerFailures: tc.answerFailures,
				ObservedAt:                time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC),
				NextDueAt:                 time.Date(2026, 11, 30, 12, 5, 0, 0, time.UTC),
			}
			store.mu.Lock()
			store.probeRuleStates = []domain.ProbeRuleState{state}
			store.mu.Unlock()

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules/states", http.NoBody)
			api.GetProbeRuleStates(rec, req, probeRuleStateParams(nil))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			var body ProbeRuleStateListResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			require.Len(t, body.Items, 1)

			// 期望值直接用 domain 的判定函数算，而不是在用例里重抄一遍阈值比较：
			// 这条断言要说的是「handler 原样透传 domain 的判定」，不是「两边都算对了」。
			require.Equal(t, domain.ProbeRuleState{Outcome: tc.outcome,
				ConsecutiveAnswerFailures: tc.answerFailures}.IsDegraded(), body.Items[0].Degraded,
				"degraded 必须来自 domain.ProbeRuleState.IsDegraded（handler 不得自己算，也不得写死）")
			require.Equal(t, tc.want, body.Items[0].Degraded, "前提：本子用例覆盖的期望值")
		})
	}
}

// TestPostProbeRulesIdRunSkippedShape 钉住 skipped 回执的**形状**：
// `skipped=true` 时 `test` 与 `verdict` 都为 null（契约 required: [skipped, test]，
// 且两者都可空）。
//
// 为什么是形状而不是语义：skipped 的语义（忙/预算/空命中集 ⇒ 不是 fail）由 service
// 的 worker 用例覆盖；handler 这层唯一能弄错的是「把 nil 投影成一个非 null 的空对象」
// ——那会让前端渲染出一张「探测过、判定为空」的回执，而这正是 skipped 要否定的。
func TestPostProbeRulesIdRunSkippedShape(t *testing.T) {
	api, store, _ := newProbeTestHandler(t, &probeStub{})
	rule := domain.ProbeRule{ID: 1, Revision: 1, Name: "r", Model: "m1", Prompt: "p", IntervalS: 60, Enabled: true}
	store.mu.Lock()
	store.probeRules = []domain.ProbeRule{rule}
	store.probeRulesByID = map[int64]domain.ProbeRule{1: rule}
	// 命中集为空 ⇒ service 返回 {Skipped:true}（Test 与 Verdict 均 nil）。
	store.probeRuleDue = nil
	store.mu.Unlock()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/admin/probe-rules/1/run", http.NoBody)
	req.ContentLength = 0
	api.PostProbeRulesIdRun(rec, req, 1)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 断言原始 JSON：解码成结构体会把 null 与缺失抹平，而本用例要钉的正是 null。
	// required: [skipped, test] 要求 test 键**存在**且为 null，不是缺省。
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	require.Contains(t, raw, "skipped", "skipped 是必填键")
	require.JSONEq(t, "true", string(raw["skipped"]), "空命中集 ⇒ skipped=true")
	require.Contains(t, raw, "test", "test 是必填键（null 而不是缺省）")
	require.JSONEq(t, "null", string(raw["test"]), "skipped ⇒ test 必须是 null，不是空对象")
	if v, ok := raw["verdict"]; ok {
		require.JSONEq(t, "null", string(v), "skipped ⇒ verdict 必须是 null")
	}
}

// TestProbeRuleSupplierScopeSeesOnlyOwnRules 钉住**供应商面作用域**（handler 级）。
//
// 与 repository 的 TestProbeRuleListStatesSupplierScope 不同：那条钉 SQL 的 owner
// 谓词，这条钉「中间件注入的 scope 真的到了规则列表这条链上」。两层都不能少——
// 谓词写对了但中间件没注入，供应商会看到全平台规则。
//
// 判据：供应商 77 只拿到自己的规则，平台规则与他人规则都不出现。
func TestProbeRuleSupplierScopeSeesOnlyOwnRules(t *testing.T) {
	api, store, _ := newProbeTestHandler(t, &probeStub{})
	live := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	store.mu.Lock()
	store.probeRules = []domain.ProbeRule{
		{ID: 1, OwnerUID: 0, Name: "platform", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true, UpdatedAt: live},
		{ID: 2, OwnerUID: 77, Name: "mine", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true, UpdatedAt: live},
		{ID: 3, OwnerUID: 88, Name: "theirs", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true, UpdatedAt: live},
	}
	store.mu.Unlock()

	// 供应商 JWT（uid 77）→ 生产链路是 RequireIdentity → RequireRole →
	// SupplierScopeInject → 生成路由。这里直接打生成面并**手动注入 scope**，
	// 因为本用例要钉的是「scope 进入 handler 之后的行为」，中间件本身由
	// TestSupplierScopeInject / TestNewSupplierSurfaceGate 覆盖。
	//
	// 注意 fakeStore.ListProbeRules 按 scope 过滤（镜像真实 repo 的 owner 谓词），
	// 因此这条用例同时覆盖了「handler 没有绕开 store 自己放行」。
	req := httptest.NewRequest(http.MethodGet, SupplierSurfaceBaseURL+"/probe-rules", http.NoBody)
	req = req.WithContext(domain.WithAccountScope(req.Context(), domain.SupplierAccountScope(77)))
	rec := httptest.NewRecorder()
	supplierSurface{api: api}.GetSupplierProbeRules(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var body ProbeRuleListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	names := make([]string, 0, len(body.Items))
	for _, item := range body.Items {
		names = append(names, item.Name)
	}
	require.Equal(t, []string{"mine"}, names,
		"供应商只能看到自己的规则（平台规则与他人规则都必须被 owner 谓词挡住）")
}

// TestPostProbeRulesIdRunCarriesRawBody 钉住「规则测试确实交出上游原文」。
//
// 这条是对 I4 的**反证**：评审认为「规则测试的 response.body 恒空」，理由是
// probe_rule_exec.go 里的 `domain.ProbeRawBody{}`。但那一行在
// **ProbeAccountForRule（巡检入口）**里，而规则测试按钮走的是
// RunProbeRuleOnce → probeAccountForRuleRaw → `s.rawProber.ProbeWithRaw`——
// 两条路径不同，原文在测试路径上**是**返回的。
//
// 两个方向都必须钉住，否则任一侧被「统一」掉都会静默破坏一条纪律：
//
//	规则**测试**（本用例）      ⇒ test.response.body 必须等于探针给的原文
//	规则**巡检**（cmd/server 的 TestRulesPathNeverCallsProbeWithRaw
//	              + service 的 TestRulesPathUsesOnlyWhitelistProbe）⇒ 绝不许带原文
//
// 判别力：把 probeAccountForRuleRaw 里的 `s.rawProber.ProbeWithRaw` 换成
// `s.prober.Probe` + 空 raw（即把测试路径也「统一」成巡检通道）⇒ 本用例红。
func TestPostProbeRulesIdRunCarriesRawBody(t *testing.T) {
	const upstream = `{"id":"chatcmpl-1","choices":[{"message":{"content":"21"}}]}`
	stub := &probeStub{
		result: domain.ProbeResult{StatusCode: 200, Success: true, OutputPreview: "21"},
		raw: domain.ProbeRawBody{
			Bytes: []byte(upstream), Encoding: domain.ProbeRawEncodingUTF8,
		},
	}
	api, store, accID := newProbeTestHandler(t, stub)
	rule := domain.ProbeRule{
		ID: 1, Revision: 1, Name: "r", Model: "m1", Prompt: "p",
		ExpectRegex: "^21$", IntervalS: 60, Enabled: true,
	}
	store.mu.Lock()
	store.probeRules = []domain.ProbeRule{rule}
	store.probeRulesByID = map[int64]domain.ProbeRule{1: rule}
	store.probeRuleDue = []repository.DueRow{{AccountID: accID, IdentityRevision: 1, RuleRevision: 1}}
	store.mu.Unlock()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/admin/probe-rules/1/run", http.NoBody)
	req.ContentLength = 0
	api.PostProbeRulesIdRun(rec, req, 1)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	require.Equal(t, 1, stub.rawCalls, "规则测试必须走原文通道（ProbeWithRaw）")
	require.Zero(t, stub.calls, "规则测试不得走不携带原文的 Probe 通道")

	var body ProbeRuleRunResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotNil(t, body.Test, "探过了 ⇒ test 非 nil")
	require.Equal(t, upstream, body.Test.Response.Body,
		"test.response.body 必须是上游原文（契约承诺「同结构 + 原样交出」）")
	require.Equal(t, int64(len(upstream)), int64(body.Test.Response.Bytes),
		"bytes 是原文的字节数，不是 0")
}
