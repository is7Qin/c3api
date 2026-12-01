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
//	派生字段透传  labels 必须由 `domain.ProbeLabels.Match`（行事实 + 行带回的声明）
//	             求值，不是 handler 自己算、也不是任何包级默认值
//	回执形状     skipped=true 时 test/verdict 都为 null
//	作用域       供应商面只看得到自己规则的格子（handler 级，不是 repository 级）
//	投影覆盖率   契约结构体的**每一个**字段都必须在搬运函数体里出现（源码/AST 门，
//	             见 TestProbeRuleContractKeysAllProjected）

import (
	"encoding/json"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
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
// 判别力：把任意一行赋值删掉（例如 `query.LabelFilter = ...`），对应用例立刻红——
// 因为断言读的是 fakeStore 收到的 repository.ProbeRuleStateQuery，而不是响应体。
// 只断言响应码的话，「参数被丢掉」与「筛选没命中」都会得到 200 + 空列表，
// 那就是一条恒真的用例。
func TestGetProbeRuleStatesQueryProjection(t *testing.T) {
	ruleID := int64(5)
	accountID := int64(9)
	label := "probe.quality=degraded"
	limit := 25
	offset := 50

	t.Run("全部字段都传到 service", func(t *testing.T) {
		api, store, _ := newProbeTestHandler(t, &probeStub{})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules/states", http.NoBody)
		api.GetProbeRuleStates(rec, req, probeRuleStateParams(func(p *GetProbeRuleStatesParams) {
			p.RuleId, p.AccountId = &ruleID, &accountID
			p.Label, p.Limit, p.Offset = &label, &limit, &offset
		}))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		store.mu.Lock()
		queries := append([]repository.ProbeRuleStateQuery(nil), store.probeRuleStateQueries...)
		store.mu.Unlock()
		require.Len(t, queries, 1, "一次请求只查一次")
		require.Equal(t, int64(5), queries[0].RuleID, "rule_id 必须透传")
		require.Equal(t, int64(9), queries[0].AccountID, "account_id 必须透传")
		require.Equal(t, &domain.ProbeLabelKeyValue{Key: "probe.quality", Value: "degraded"},
			queries[0].LabelFilter, "label=key=value ⇒ LabelFilter（handler 负责解析文法）")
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
			"全部参数缺席 ⇒ 零值 query（0/0/nil/0/0），不得被填成任何过滤值")
	})

	t.Run("label 的 (key, value) 分别走到 LabelFilter", func(t *testing.T) {
		// 文法校验的唯一实现在 domain.ParseLabelKeyValue（与声明面同一份正则），
		// 因此这里只需要钉「解析结果被原样传下去」——非法的那些在
		// TestProbeRuleStatesLabelParamInvalid 里。
		api, store, _ := newProbeTestHandler(t, &probeStub{})
		raw := "probe.slow=very_slow-2"
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules/states", http.NoBody)
		api.GetProbeRuleStates(rec, req, probeRuleStateParams(func(p *GetProbeRuleStatesParams) {
			p.Label = &raw
		}))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		store.mu.Lock()
		queries := append([]repository.ProbeRuleStateQuery(nil), store.probeRuleStateQueries...)
		store.mu.Unlock()
		require.Len(t, queries, 1)
		require.Equal(t, &domain.ProbeLabelKeyValue{Key: "probe.slow", Value: "very_slow-2"},
			queries[0].LabelFilter, "value 允许 `_`/`-`（与 value 正则同源）")
	})
}

// TestProbeRuleStatesLabelParamInvalid 是 **A9** 的 handler 面：`label` 参数非法 ⇒ 400
// 且**不查库**。
//
// 为什么必须是 400 而不是「忽略这个参数」：静默忽略会让调用方把「筛选没命中」与
// 「你拼错了」混为一谈（旧 `outcome` 参数的现场教训）。
func TestProbeRuleStatesLabelParamInvalid(t *testing.T) {
	for _, raw := range []string{
		"probe.quality",          // 缺 value
		"probe.quality=",         // 空 value
		"=degraded",              // 空 key
		"quality=degraded",       // key 没有命名空间
		"probe.quality=Degraded", // value 非法（大写）
		"probe.quality=a=b",      // 两个 `=` ⇒ value 非法
	} {
		t.Run(raw, func(t *testing.T) {
			api, store, _ := newProbeTestHandler(t, &probeStub{})
			label := raw
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules/states", http.NoBody)
			api.GetProbeRuleStates(rec, req, probeRuleStateParams(func(p *GetProbeRuleStatesParams) {
				p.Label = &label
			}))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

			store.mu.Lock()
			queries := append([]repository.ProbeRuleStateQuery(nil), store.probeRuleStateQueries...)
			store.mu.Unlock()
			require.Empty(t, queries, "非法参数必须在校验处返回，不得落到查询上")
		})
	}
}

// TestGetProbeRuleStatesIgnoresLegacyOutcomeParam 是**契约收缩**的 handler 侧证据：
// 两条 states 端点都不再有 `outcome` 参数（spec §4.3）。
//
// 旧行为的现场：`enum: [pass, fail]` 由 oapi-codegen 生成成 string 别名、不校验值域，
// 于是 `outcome=bogus` 一路走到 `s.outcome = $n` 命中 0 行 ⇒ 200 + 空列表，调用方
// 无法区分「没有这种结论」与「你拼错了一个枚举值」。结论下沉之后这个参数没有意义
// （库里没有 outcome 列），因此它**整个消失**而不是换成另一套校验。
//
// 判别力：把 `outcome` 参数加回 openapi ⇒ 生成的 params 结构体重新出现 `Outcome`
// 字段 ⇒ A10 的生成物检查（`grep -c Outcome api.gen.go`）先红；本用例钉住运行时
// 那一半：带该查询参数的请求仍走默认查询（200，且不产生任何 outcome 过滤）。
func TestGetProbeRuleStatesIgnoresLegacyOutcomeParam(t *testing.T) {
	api, store, _ := newProbeTestHandler(t, &probeStub{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet,
		"/api/admin/probe-rules/states?outcome=fail", http.NoBody)
	api.GetProbeRuleStates(rec, req, probeRuleStateParams(nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	store.mu.Lock()
	queries := append([]repository.ProbeRuleStateQuery(nil), store.probeRuleStateQueries...)
	store.mu.Unlock()
	require.Len(t, queries, 1)
	require.Equal(t, repository.ProbeRuleStateQuery{}, queries[0],
		"outcome 已不在契约里：请求参数不得变成任何过滤条件（也没有字段可承接）")
}

// TestProbeRuleStateViewLabelsPassthrough 钉住 `labels` 的**来源**与**判据入参**。
//
// 这是 brief 点名的现场：把 probeRuleStateView 里的
// `Labels: state.Labels.Match(state)` 改成 `Labels: map[string]string{}`，
// 全仓测试曾经**不红**（当时那个字段叫 degraded）。而前端徽标的唯一来源就是它。
//
// 判据的两个入参都必须由**行**带回（spec §4.2/§4.3(b)）：声明（`state.Labels`）与
// kind（`state.Kind`）。同一份计数在两行上（声明阈值 3 / 阈值 5）必须给出不同结论；
// 同一份计数在 answer / reachability 两行上也必须给出不同结论——把任一个入参换成
// 包级默认值都会红。
func TestProbeRuleStateViewLabelsPassthrough(t *testing.T) {
	for _, tc := range []struct {
		name string
		// answerFailures 连续答错次数（与行带回的声明阈值一起决定 label）。
		answerFailures int
		threshold      int64
		kind           string
		want           map[string]string
	}{
		{"达阈值 ⇒ 命中", 3, 3, domain.ProbeKindAnswer, map[string]string{"probe.quality": "degraded"}},
		{"超阈值 ⇒ 命中", 4, 3, domain.ProbeKindAnswer, map[string]string{"probe.quality": "degraded"}},
		{"差一次 ⇒ 不命中", 2, 3, domain.ProbeKindAnswer, map[string]string{}},
		{"同一计数 + 更高的行声明阈值 ⇒ 不命中", 4, 6, domain.ProbeKindAnswer, map[string]string{}},
		{"非 answer 规则上的陈旧计数 ⇒ 不命中", 9, 3, domain.ProbeKindReachability, map[string]string{}},
		{"同一计数 + 非 answer 类声明 ⇒ 不命中", 9, 3, "", map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, store, _ := newProbeTestHandler(t, &probeStub{})
			state := domain.ProbeRuleState{
				RuleID: 1, AccountID: 2, RuleName: "r", AccountName: "a",
				ConsecutiveFailures:       tc.answerFailures,
				ConsecutiveAnswerFailures: tc.answerFailures,
				// 行带回的声明与 kind（SELECT 的 r.labels / r.kind）。
				Labels:     qualityLabelDecl(tc.threshold),
				Kind:       tc.kind,
				ObservedAt: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC),
				NextDueAt:  time.Date(2026, 11, 30, 12, 5, 0, 0, time.UTC),
			}
			if tc.kind == "" {
				// 零值 kind 归一成 answer（与 ProbeRule.kindOrDefault 同口径）——
				// 但本子用例要验的是「非 answer 类事实不得命中」，所以显式给 reachability。
				state.Kind = domain.ProbeKindReachability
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

			// 期望值直接用 domain 的判定函数算，而不是在用例里重抄一遍比较：
			// 这条断言要说的是「handler 原样透传 domain 的判定（含行带回的声明）」，
			// 不是「两边都算对了」。
			require.Equal(t, ProbeLabelsView(state.Labels.Match(state)), body.Items[0].Labels,
				"labels 必须来自 domain.ProbeLabels.Match（handler 不得自己算，也不得写死）")
			require.Equal(t, ProbeLabelsView(tc.want), body.Items[0].Labels,
				"前提：本子用例覆盖的期望值")
		})
	}
}

// qualityLabelDecl 是**种子 label** 的声明（`probe.quality=degraded`，判据 = 连续答错 ≥ N）。
//
// 测试里显式构造而不是从代码取默认值：服务端**不种子**（spec §4.4），种子只存在于
// 0012 的迁移回填与前端表单初值——那正是本规格要消灭的全局口径。
func qualityLabelDecl(threshold int64) domain.ProbeLabels {
	return domain.ProbeLabels{
		"probe.quality": {Value: "degraded", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinConsecutiveAnswerFailures: threshold}},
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
	rule := domain.ProbeRule{
		ID: 1, Revision: 1, Name: "r", Model: "m1", Prompt: "p", IntervalS: 60, Enabled: true,
		Kind: domain.ProbeKindAnswer, Labels: qualityLabelDecl(3),
	}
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
		Kind: domain.ProbeKindAnswer, Labels: qualityLabelDecl(3),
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

// ---- 投影覆盖率门（AST/源码）----

// contractProjectionField 是契约结构体的一对（Go 字段名、json 键）。
type contractProjectionField struct{ goName, jsonKey string }

// contractStructFields 解析生成物里的结构体，返回它**全部**字段的（Go 名、json 键）。
//
// 为什么读生成物而不是在测试里硬编码字段表：硬编码表会跟着投影一起被删/漏（正是
// C1/C2 的失效形态）；生成物是契约的唯一投影，它变了门禁自动跟着变。
func contractStructFields(t *testing.T, typeName string) []contractProjectionField {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "api.gen.go", nil, 0)
	require.NoError(t, err, "解析 api.gen.go 失败：生成物必须由 go generate 产出")
	var st *ast.StructType
	ast.Inspect(file, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name.Name != typeName {
			return true
		}
		if structType, isStruct := ts.Type.(*ast.StructType); isStruct {
			st = structType
		}
		return false
	})
	require.NotNil(t, st, "生成物里没有结构体 %s", typeName)

	out := make([]contractProjectionField, 0, len(st.Fields.List))
	for _, field := range st.Fields.List {
		require.Len(t, field.Names, 1, "%s 出现匿名字段：本门禁不支持", typeName)
		require.NotNil(t, field.Tag, "%s.%s 没有 json tag", typeName, field.Names[0].Name)
		tag, uerr := strconv.Unquote(field.Tag.Value)
		require.NoError(t, uerr)
		key := strings.Split(reflect.StructTag(tag).Get("json"), ",")[0]
		require.NotEmpty(t, key, "%s.%s 的 json tag 是空的", typeName, field.Names[0].Name)
		out = append(out, contractProjectionField{goName: field.Names[0].Name, jsonKey: key})
	}
	require.NotEmpty(t, out, "%s 解析到 0 个字段：门禁在比对空气", typeName)
	return out
}

// projectionBodySource 返回 probe_rule.go 里某个函数**体**的源码文本。
//
// `parser.ParseFile` 的 mode 传 0 ⇒ 不收集注释，`format.Node` 因此只渲染代码：
// 一句「这里本该搬 X」的注释不该骗过门禁，所以门禁只看真实赋值/读取。
func projectionBodySource(t *testing.T, funcName string) string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "probe_rule.go", nil, 0)
	require.NoError(t, err)
	var body *ast.BlockStmt
	ast.Inspect(file, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != funcName || fn.Body == nil {
			return true
		}
		body = fn.Body
		return false
	})
	require.NotNil(t, body, "probe_rule.go 里找不到函数 %s（改名就要同步本门禁）", funcName)
	var b strings.Builder
	require.NoError(t, format.Node(&b, fset, body))
	return b.String()
}

// TestProbeRuleContractKeysAllProjected 是**投影覆盖率**的机械门（P6 评审 I1 的
// tripwire）：契约结构体的每一个字段都必须在对应搬运函数的函数体里出现过。
//
// 它挡的是这一类失效（C1/C2 的成因）：字段在 openapi 里加好了、生成物零漂移、
// tsc/契约测试全绿，但 `probeRuleInputFrom` / `probeRuleView` 少搬一行 ⇒ 写面把
// 用户输入静默换成缺省值、读面返回恒假值。这类丢失在「生成物 + 字段名 grep」的
// 门禁下**结构性不可见**，只有把「契约字段集」与「搬运代码」对撞才看得见。
func TestProbeRuleContractKeysAllProjected(t *testing.T) {
	cases := []struct {
		typeName  string
		funcName  string
		minFields int
		why       string
	}{
		{"ProbeRule", "probeRuleView", 15, "读面投影（契约必填字段漏搬 ⇒ 恒假值，C2）"},
		{"ProbeRuleInput", "probeRuleInputFrom", 8, "写面投影（用户输入漏搬 ⇒ 静默缺省，C1）"},
	}
	for _, c := range cases {
		t.Run(c.typeName, func(t *testing.T) {
			fields := contractStructFields(t, c.typeName)
			// 下限只是「别在空气上比对」的锚；真正的判别力来自下面的逐字段断言。
			require.GreaterOrEqual(t, len(fields), c.minFields,
				"%s 的字段数比预期少：契约被裁剪时本门禁会跟着变弱，先确认这是有意的", c.typeName)

			keys := make([]string, 0, len(fields))
			for _, f := range fields {
				keys = append(keys, f.jsonKey)
			}
			// 自锚：本门禁必须覆盖本轮回归的那个字段本身，否则它可能刚好在覆盖域外。
			//
			// probe-labels-picker 把自锚从 `degraded_threshold` 换成了 `labels`：前者已随
			// 0013 物理删除（它作为锚会直接消失，门禁就变成恒真），而 `labels` 承接了同一
			// 个判别力——它是**必填**契约字段且由搬运函数显式投影，漏搬时读面恒 `{}`
			// （`{}` 在契约里是「这条规则不打任何 label」的合法值，静默错值比缺键更难发现）。
			require.Contains(t, keys, "labels",
				"前提：%s 必须仍带 labels（P6 的 C1/C2 的接棒者）", c.typeName)

			body := projectionBodySource(t, c.funcName)
			missing := make([]string, 0, len(fields))
			for _, f := range fields {
				// 词边界匹配 Go 字段名：`Targets` 不能靠 `TargetsCorrupt` 命中。
				re := regexp.MustCompile(`\b` + regexp.QuoteMeta(f.goName) + `\b`)
				if !re.MatchString(body) {
					missing = append(missing, f.jsonKey+"("+f.goName+")")
				}
			}
			sort.Strings(missing)
			require.Empty(t, missing,
				"%s 没有搬运这些 %s 字段：%v——%s",
				c.funcName, c.typeName, missing, c.why)
		})
	}
}
