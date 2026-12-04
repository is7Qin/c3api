// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_contract_test.go 覆盖探测规则的**契约与行为层**（spec probe-conditions §8）：
//
//	A6  写面校验矩阵（kind×format×regex×budget、上限、去重升序、id>0、
//	    groups:null ⇒ 归一为省略键）                → TestProbeRuleValidate
//	A7  format 透传（四格式真的到达执行器）          → TestProbeRuleFormatPassthrough
//	A18 条件读面（items 快照 + labels 现算 + 双源）  → TestAccountConditionsView
//	A19 脏值三面里的展示面与行为面                   → TestProbeRuleCorruptRead /
//	                                                 TestProbeRuleCorruptRun
//	A17 事件驱动刷新历史命中集（服务面，fake 记账）  → TestProbeRuleWriteRefreshesHistory
//	§5.1 列表页摘要一次往返 + unmatched 逐维切分    → TestProbeRuleSummarySingleRoundTrip

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// newProbeRuleFakeSvc 造一个只有探测规则面的 Service（其余 fake 面按零值空实现）。
func newProbeRuleFakeSvc(fs *fakeStore) *Service {
	return New(Deps{Store: fs, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes})
}

// TestProbeRuleValidate 是 A6：写面校验矩阵逐条。
//
// 判据全部在 validateProbeRuleInput（纯函数、不查库）：写面**不再校验引用存活**
// （U2 的裁决），因此这里没有「分组不存在」这一类。
func TestProbeRuleValidate(t *testing.T) {
	base := ProbeRuleInput{
		Name:      "rule",
		Model:     "m1",
		Prompt:    "answer 21",
		IntervalS: 60,
		Enabled:   true,
	}
	withTargets := func(mut func(*ProbeRuleInput)) ProbeRuleInput {
		in := base
		mut(&in)
		return in
	}
	ids := func(n int) []int64 {
		out := make([]int64, 0, n)
		for i := 1; i <= n; i++ {
			out = append(out, int64(i))
		}
		return out
	}

	cases := []struct {
		name    string
		in      ProbeRuleInput
		wantErr string
		// check 在成功路径上做额外断言（归一后的形态）。
		check func(t *testing.T, rule domain.ProbeRule)
	}{
		{
			name: "最小合法（默认 format/kind）",
			in:   base,
			check: func(t *testing.T, rule domain.ProbeRule) {
				require.Equal(t, domain.FormatOpenAIChat, rule.Format, "空 format ⇒ openai-chat")
				require.Equal(t, domain.ProbeKindAnswer, rule.Kind, "空 kind ⇒ answer")
				require.Zero(t, rule.LatencyBudgetMS)
				body, err := domain.MarshalTargets(rule.Targets)
				require.NoError(t, err)
				require.JSONEq(t, `{}`, string(body), "空选择器落库是 {}（不是 null）")
			},
		},
		{
			name: "四值文本格式都合法",
			in:   withTargets(func(in *ProbeRuleInput) { in.Format = domain.FormatAnthropic }),
			check: func(t *testing.T, rule domain.ProbeRule) {
				require.Equal(t, domain.FormatAnthropic, rule.Format)
			},
		},
		{
			name:    "images 不进规则面",
			in:      withTargets(func(in *ProbeRuleInput) { in.Format = domain.FormatOpenAIImages }),
			wantErr: "not a text format",
		},
		{
			name:    "search 不进规则面",
			in:      withTargets(func(in *ProbeRuleInput) { in.Format = domain.FormatOpenAISearch }),
			wantErr: "not a text format",
		},
		{
			name:    "未知格式",
			in:      withTargets(func(in *ProbeRuleInput) { in.Format = domain.RequestFormat("bogus") }),
			wantErr: "not a text format",
		},
		{
			name:    "未知 kind",
			in:      withTargets(func(in *ProbeRuleInput) { in.Kind = "bogus" }),
			wantErr: "kind \"bogus\" is unknown",
		},
		{
			name: "reachability 必须无正则",
			in: withTargets(func(in *ProbeRuleInput) {
				in.Kind = domain.ProbeKindReachability
				in.ExpectRegex = "^ok$"
			}),
			wantErr: "expect_regex must be empty",
		},
		{
			name:    "latency 必须带预算",
			in:      withTargets(func(in *ProbeRuleInput) { in.Kind = domain.ProbeKindLatency }),
			wantErr: "latency_budget_ms must be >= 1",
		},
		{
			name: "latency 带预算是合法形态",
			in: withTargets(func(in *ProbeRuleInput) {
				in.Kind = domain.ProbeKindLatency
				in.LatencyBudgetMS = 1500
			}),
			check: func(t *testing.T, rule domain.ProbeRule) {
				require.Equal(t, domain.ProbeKindLatency, rule.Kind)
				require.Equal(t, 1500, rule.LatencyBudgetMS)
			},
		},
		{
			name: "answer 不得带预算（DB CHECK 双向等价）",
			in: withTargets(func(in *ProbeRuleInput) {
				in.LatencyBudgetMS = 500
			}),
			wantErr: "latency_budget_ms must be 0",
		},
		// —— labels：服务端**不种子**（缺省 = 空），形状/语义校验唯一在 domain ——
		//
		// 逐条 400 的完整矩阵在 TestProbeRuleLabelsValidate（A5）；这里只钉住与本矩阵
		// 同族的三个「写面口径」事实：缺省为空、合法声明原样保留、非法声明转 400。
		{
			name: "labels 缺省 ⇒ 空声明（服务端不种子）",
			in:   withTargets(func(*ProbeRuleInput) {}),
			check: func(t *testing.T, rule domain.ProbeRule) {
				require.Empty(t, rule.Labels,
					"服务端不得给 answer 规则塞 `probe.quality=degraded`（那是前端的表单初值）")
			},
		},
		{
			name: "labels 显式声明 ⇒ 原样保留（含非种子 key）",
			in: withTargets(func(in *ProbeRuleInput) {
				in.Labels = domain.ProbeLabels{
					"probe.quality": {Value: "degraded", When: domain.ProbeLabelWhen{
						domain.ProbeLabelFactMinConsecutiveAnswerFailures: 7}},
					"probe.cost": {Value: "expensive", When: domain.ProbeLabelWhen{
						domain.ProbeLabelFactMinLatencyMS: 900}},
				}
			}),
			check: func(t *testing.T, rule domain.ProbeRule) {
				require.Equal(t, domain.ProbeLabels{
					"probe.quality": {Value: "degraded", When: domain.ProbeLabelWhen{
						domain.ProbeLabelFactMinConsecutiveAnswerFailures: 7}},
					"probe.cost": {Value: "expensive", When: domain.ProbeLabelWhen{
						domain.ProbeLabelFactMinLatencyMS: 900}},
				}, rule.Labels, "写面必须原样保留规则声明的 label（加 label 不需要改代码）")
			},
		},
		{
			name: "labels 非法 ⇒ 400（文案点名 label）",
			in: withTargets(func(in *ProbeRuleInput) {
				in.Labels = domain.ProbeLabels{"probe.quality": {Value: "degraded"}} // when 缺失
			}),
			// `when` 缺失经 Marshal 往返后是空对象（写面规范化），报「1..3 facts」。
			wantErr: `probe labels: "probe.quality": when must declare 1..3 facts`,
		},
		{
			name:    "空名字",
			in:      withTargets(func(in *ProbeRuleInput) { in.Name = "   " }),
			wantErr: "name is empty",
		},
		{
			name:    "空模型",
			in:      withTargets(func(in *ProbeRuleInput) { in.Model = "" }),
			wantErr: "model is empty",
		},
		{
			name:    "空 prompt",
			in:      withTargets(func(in *ProbeRuleInput) { in.Prompt = " " }),
			wantErr: "prompt is empty",
		},
		{
			name:    "坏正则",
			in:      withTargets(func(in *ProbeRuleInput) { in.ExpectRegex = "(" }),
			wantErr: "not a valid RE2",
		},
		{
			name:    "interval 低于下限",
			in:      withTargets(func(in *ProbeRuleInput) { in.IntervalS = 30 }),
			wantErr: "interval_s must be >= 60",
		},
		{
			name:    "选择器 id 必须 > 0",
			in:      withTargets(func(in *ProbeRuleInput) { in.Targets = domain.ProbeTargets{Groups: []int64{1, 0}} }),
			wantErr: "ids must be > 0",
		},
		{
			name: "选择器单维上限",
			in: withTargets(func(in *ProbeRuleInput) {
				in.Targets = domain.ProbeTargets{Groups: ids(domain.ProbeTargetsMaxPerDim + 1)}
			}),
			wantErr: "targets.groups exceeds",
		},
		{
			name: "选择器合计上限（3×200 也超 500）",
			in: withTargets(func(in *ProbeRuleInput) {
				in.Targets = domain.ProbeTargets{
					Groups:    ids(domain.ProbeTargetsMaxPerDim),
					Templates: ids(domain.ProbeTargetsMaxPerDim),
					Accounts:  ids(101),
				}
			}),
			wantErr: "targets total",
		},
		{
			name: "选择器去重升序（规范形）",
			in: withTargets(func(in *ProbeRuleInput) {
				in.Targets = domain.ProbeTargets{Groups: []int64{3, 1, 3}, Accounts: []int64{9, 2}}
			}),
			check: func(t *testing.T, rule domain.ProbeRule) {
				require.Equal(t, []int64{1, 3}, rule.Targets.Groups)
				require.Nil(t, rule.Targets.Templates, "空维度收敛成 nil（序列化时省略键）")
				require.Equal(t, []int64{2, 9}, rule.Targets.Accounts)
				body, err := domain.MarshalTargets(rule.Targets)
				require.NoError(t, err)
				require.JSONEq(t, `{"groups":[1,3],"accounts":[2,9]}`, string(body))
			},
		},
		{
			name: "groups:null（显式 null）⇒ 归一为省略键",
			in: withTargets(func(in *ProbeRuleInput) {
				// 契约上 `groups: null` 与「缺席」同义（生成的 *[]int64 都是 nil），
				// 这里钉住「nil 维度不产生任何键」——写 null 会被 0008 的 shape
				// CHECK 判 false（落库 500 而不是 400）。
				in.Targets = domain.ProbeTargets{Groups: nil, Templates: nil, Accounts: []int64{5}}
			}),
			check: func(t *testing.T, rule domain.ProbeRule) {
				body, err := domain.MarshalTargets(rule.Targets)
				require.NoError(t, err)
				require.JSONEq(t, `{"accounts":[5]}`, string(body))
				require.NotContains(t, string(body), "null")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rule, err := validateProbeRuleInput(tc.in)
			if tc.wantErr != "" {
				require.Error(t, err)
				require.ErrorIs(t, err, ErrInvalidInput)
				require.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, rule.Name)
			if tc.check != nil {
				tc.check(t, rule)
			}
		})
	}
}

// TestProbeRuleFormatPassthrough 是 A7：规则的 format 必须真的到达执行器。
//
// 判据在 fake prober 收到的 domain.ProbeSpec.Format——不是「规则里存了 format」。
// 只存不传会让四格式维度成为一个纯展示字段（用户以为换了通道，实际永远 chat）。
func TestProbeRuleFormatPassthrough(t *testing.T) {
	formats := []domain.RequestFormat{
		domain.FormatOpenAIChat,
		domain.FormatOpenAIResponses,
		domain.FormatOpenAIResponsesWS,
		domain.FormatAnthropic,
	}
	for _, format := range formats {
		t.Run(string(format), func(t *testing.T) {
			tpl := staticProbeTemplate()
			tpl.SupportedFormats = formats
			tpl.Models = []string{"m1"}
			acc := probeAccountFor(tpl)

			prober := &fakeAccountProber{result: domain.ProbeResult{Success: true, StatusCode: 200}}
			svc := newProbeSvc(&probeReadOnlyStore{acc: acc}, prober, nil)

			rule := testRule()
			rule.Model = "m1" // 模板 Models 只有 m1（格式与模型空间是两道独立判据）
			rule.Format = format
			res, err := svc.ProbeAccountForRule(context.Background(), rule, acc.ID)
			require.NoError(t, err)
			require.NotNil(t, res)
			require.Equal(t, 1, prober.calls, "格式透传不得被准入挡住")
			require.Equal(t, format, prober.spec.Format,
				"规则的 format 必须原样到达执行器（四格式不是展示字段）")
			require.Zero(t, prober.rawCalls, "规则路径不得走原文通道")
		})
	}
}

// TestProbeRuleCorruptRead 是 A19 的**展示面**：库内 targets 脏 ⇒ 200，targets={}，
// targets_corrupt=true，摘要留空（整页不 500）。
//
// 没有这个标记，客户端无法区分「空选择器 = 探全部账号」与「脏值 = 不知道探谁」。
func TestProbeRuleCorruptRead(t *testing.T) {
	good := testRule()
	good.ID = 1
	good.Targets = domain.ProbeTargets{Groups: []int64{5}}
	bad := testRule()
	bad.ID = 2
	bad.Name = "bad"

	fs := &fakeStore{
		fakeStoreProbeRules: fakeStoreProbeRules{
			probeRules:       []domain.ProbeRule{good, bad},
			probeRuleCorrupt: map[int64]bool{bad.ID: true},
			probeRuleByID:    map[int64]domain.ProbeRule{good.ID: good, bad.ID: bad},
			// 摘要查询：注入 5 未命中，验证「脏规则不进摘要，干净规则照常」。
			probeTargetMatches: map[repository.ProbeTargetRef]int64{
				{Dim: domain.ProbeTargetDimGroups, ID: 5}: 0,
			},
		},
	}
	svc := newProbeRuleFakeSvc(fs)
	ctx := context.Background()

	views, err := svc.ListProbeRules(ctx)
	require.NoError(t, err, "一条脏规则不得让整页 500")
	require.Len(t, views, 2)

	require.False(t, views[0].TargetsCorrupt)
	require.Equal(t, []int64{5}, views[0].Summary.Unmatched.Groups, "干净规则照常拿到摘要")

	require.True(t, views[1].TargetsCorrupt, "脏值必须被标注")
	require.True(t, views[1].Rule.Targets.IsZero(), "脏值时 targets 返回 {}")
	require.Equal(t, ProbeTargetSummary{}, views[1].Summary, "脏规则的摘要留空（不猜）")

	// 单条读面同口径。
	view, err := svc.GetProbeRule(ctx, bad.ID)
	require.NoError(t, err)
	require.True(t, view.TargetsCorrupt)
	require.True(t, view.Rule.Targets.IsZero())
	require.Equal(t, ProbeTargetSummary{}, view.Summary)
}

// TestProbeRuleCorruptRun 是 A19 的**行为面**：脏 targets ⇒ 400（ErrInvalidInput 语义），
// **绝不允许**把它当成空选择器求解命中集。
//
// 空选择器 = 该 owner 名下全部账号 —— 那正是 U2 要消灭的 fail-open。判据落在
// 「根本没有调用 DueAndMissing」：只断言错误码的话，一个先按空选择器查完再报错的
// 实现也能绿。
func TestProbeRuleCorruptRun(t *testing.T) {
	bad := testRule()
	bad.ID = 2
	fs := &fakeStore{
		fakeStoreProbeRules: fakeStoreProbeRules{
			probeRuleByID:    map[int64]domain.ProbeRule{bad.ID: bad},
			probeRuleCorrupt: map[int64]bool{bad.ID: true},
		},
	}
	svc := newProbeRuleFakeSvc(fs)
	ctx := context.Background()

	// ① 不带 account_id：不得退化成「取第一个候选账号」。
	_, err := svc.RunProbeRuleOnce(ctx, bad.ID, ProbeRuleRunInput{})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Contains(t, err.Error(), "targets unreadable")
	require.Zero(t, fs.probeRuleDueCalls, "脏值不得用于求解命中集（fail-closed）")

	// ② 显式指定账号：同样拒跑（成员校验走同一条 fail-closed 路径）。
	_, err = svc.RunProbeRuleOnce(ctx, bad.ID, ProbeRuleRunInput{AccountID: 7})
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Zero(t, fs.probeRuleDueCalls, "成员校验也不得用脏值查命中集")
}

// TestProbeRuleSummarySingleRoundTrip 钉住 §5.1：列表页的 target_summary 由
// Service.ListProbeRules 内部**一次往返**填充（不许 N+1），且 unmatched 是逐 id 的。
func TestProbeRuleSummarySingleRoundTrip(t *testing.T) {
	r1 := testRule()
	r1.ID = 1
	r1.Targets = domain.ProbeTargets{Groups: []int64{5, 6}, Templates: []int64{9}}
	r2 := testRule()
	r2.ID = 2
	r2.Name = "r2"
	r2.Targets = domain.ProbeTargets{Accounts: []int64{3}}

	fs := &fakeStore{
		fakeStoreProbeRules: fakeStoreProbeRules{
			probeRules: []domain.ProbeRule{r1, r2},
			probeTargetMatches: map[repository.ProbeTargetRef]int64{
				{Dim: domain.ProbeTargetDimGroups, ID: 6}:    0, // 未命中
				{Dim: domain.ProbeTargetDimTemplates, ID: 9}: 0, // 未命中
			},
		},
	}
	svc := newProbeRuleFakeSvc(fs)
	views, err := svc.ListProbeRules(context.Background())
	require.NoError(t, err)
	require.Len(t, fs.probeTargetMatchQueries, 1,
		"整页摘要必须一次往返（逐规则查 = N+1）")

	// 并集被规范化（去重升序）：groups 5,6 / templates 9 / accounts 3。
	union := fs.probeTargetMatchQueries[0]
	require.Equal(t, []int64{5, 6}, union.Groups)
	require.Equal(t, []int64{9}, union.Templates)
	require.Equal(t, []int64{3}, union.Accounts)

	require.Equal(t, []int64{5}, views[0].Summary.Groups)
	require.Equal(t, []int64{6}, views[0].Summary.Unmatched.Groups, "命中 0 的引用进 unmatched")
	require.Equal(t, []int64{9}, views[0].Summary.Unmatched.Templates)
	require.Empty(t, views[0].Summary.Unmatched.Accounts, "空维度既不命中也不未命中")
	require.Nil(t, views[0].Summary.ResolvedAccounts,
		"多维选择器的合取基数当前无法精确给出 ⇒ nil（不是 0）")

	require.Empty(t, views[1].Summary.Groups)
	require.Equal(t, []int64{3}, views[1].Summary.Accounts)
	require.NotNil(t, views[1].Summary.ResolvedAccounts)
	require.Equal(t, int64(1), *views[1].Summary.ResolvedAccounts,
		"只用了 accounts 维 ⇒ 合取退化成逐账号命中，可精确给出")
}

// TestAccountConditionsView 是 A18 的服务面：items 是快照、labels 是现算，
// 两者**允许**不一致；越域/缺失 404；DB 故障 500（不返回空列表伪装「无条件」）。
func TestAccountConditionsView(t *testing.T) {
	observed := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	transition := observed.Add(-time.Hour)
	conditions := []domain.AccountCondition{
		{
			AccountID: 7, Type: domain.ProbeConditionTypeAvailability,
			Status: domain.ProbeConditionStatusFalse, Reason: domain.ProbeErrorUpstreamAuth,
			ObservedAt: observed, LastTransitionAt: transition, ObservedGeneration: 4,
		},
	}

	t.Run("items 快照 + labels 现算（同一 fresh 判据）", func(t *testing.T) {
		fs := newFakeStore()
		fs.fakeStoreProbeRules = fakeStoreProbeRules{
			probeAccountConditions: conditions,
			// labels 现算走的是**同一 fresh 片段**（AccountConditionLabels），与 items
			// 是不同时点的同一份观测：这里故意让 fresh 行源给出 label 而 items 只有一条
			// availability 条件——「≤1 interval 的时间窗」允许这个差异。
			probeLabels: map[string]string{"probe.quality": "degraded"},
		}
		fs.accs[7] = &domain.Account{ID: 7, Name: "acc"}

		svc := newProbeRuleFakeSvc(fs)
		view, err := svc.GetAccountConditions(context.Background(), 7)
		require.NoError(t, err)
		require.Equal(t, conditions, view.Items)
		require.Equal(t, map[string]string{"probe.quality": "degraded"}, view.Labels,
			"labels 是仓储现算的结果，service 只搬运（不认识任何 label 字面量）")

		// labels 必须问**fresh 判据**（probed_at + 双向 fencing 在仓储 SQL 里），
		// 不得借道状态列表的 label 筛选——那条没有 probed_at，规则停用或 0008 遗留格
		// （probed_at IS NULL）会让 labels 与 items 永久错位（P7-F1）。
		require.Equal(t, []int64{7}, fs.probeConditionLabelIDs)
		require.Empty(t, fs.probeRuleStateQueries,
			"labels 不得再读状态列表（那里没有 fresh 判据）")
	})

	t.Run("无观测 ⇒ 空 items + 空 labels（不是 null）", func(t *testing.T) {
		fs := newFakeStore()
		fs.accs[8] = &domain.Account{ID: 8, Name: "acc2"}
		svc := newProbeRuleFakeSvc(fs)
		view, err := svc.GetAccountConditions(context.Background(), 8)
		require.NoError(t, err)
		require.Empty(t, view.Items)
		require.Empty(t, view.Labels)
	})

	t.Run("fresh 行源无 label ⇒ 空 labels（即使状态列表里还有旧 fail 格）", func(t *testing.T) {
		fs := newFakeStore()
		fs.fakeStoreProbeRules = fakeStoreProbeRules{
			probeAccountConditions: conditions,
			// 状态列表里那一格按 labels 判据会命中；但 fresh 行源（规则停用/遗留格
			// probed_at IS NULL ⇒ 非 fresh）说不命中 ⇒ labels 必须为空。
			probeRuleStates: []domain.ProbeRuleState{{
				RuleID: 1, AccountID: 7, Kind: domain.ProbeKindAnswer,
				Labels:                    qualityLabelSpec(3),
				ConsecutiveAnswerFailures: 3,
			}},
			probeLabels: nil,
		}
		fs.accs[7] = &domain.Account{ID: 7, Name: "acc"}
		svc := newProbeRuleFakeSvc(fs)
		view, err := svc.GetAccountConditions(context.Background(), 7)
		require.NoError(t, err)
		require.Empty(t, view.Labels, "labels 只认 fresh 行；旧 fail 格不得再挂 degraded")
		require.Empty(t, fs.probeRuleStateQueries, "读面不再查询状态列表")
	})

	t.Run("越域/缺失 ⇒ 404（走账号读面）", func(t *testing.T) {
		fs := newFakeStore()
		fs.fakeStoreProbeRules = fakeStoreProbeRules{probeAccountConditions: conditions}
		svc := newProbeRuleFakeSvc(fs)
		_, err := svc.GetAccountConditions(context.Background(), 7)
		require.ErrorIs(t, err, ErrNotFound, "账号读面先做作用域判断 ⇒ 越域 404（不是 200 []）")
		require.Empty(t, fs.probeAccountConditionsIDs, "404 之后不得再读条件行")
		require.Empty(t, fs.probeConditionLabelIDs, "404 之后不得再算 labels")
	})

	t.Run("条件读面 DB 故障 ⇒ 500（不伪装成无条件）", func(t *testing.T) {
		fs := newFakeStore()
		fs.fakeStoreProbeRules = fakeStoreProbeRules{
			probeAccountConditionsErr: errors.New("db down"),
		}
		fs.accs[9] = &domain.Account{ID: 9, Name: "acc9"}
		svc := newProbeRuleFakeSvc(fs)
		_, err := svc.GetAccountConditions(context.Background(), 9)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrNotFound, "读不出来不是「没有条件」")
	})

	t.Run("labels 现算读不出来 ⇒ 500（不是空标签）", func(t *testing.T) {
		fs := newFakeStore()
		fs.fakeStoreProbeRules = fakeStoreProbeRules{
			probeAccountConditions: conditions,
			probeLabelsErr:         errors.New("db down"),
		}
		fs.accs[7] = &domain.Account{ID: 7, Name: "acc"}
		svc := newProbeRuleFakeSvc(fs)
		_, err := svc.GetAccountConditions(context.Background(), 7)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrNotFound, "labels 读不出来不是「没有 label」")
	})
}

// TestProbeRuleWriteRefreshesHistory 是 A17 的服务面（fake 记账）：规则的编辑/删除
// 必须在**提交之后**重算历史命中集的账号条件；越域 id ⇒ 404 且不触发任何刷新。
func TestProbeRuleWriteRefreshesHistory(t *testing.T) {
	observed := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	in := ProbeRuleInput{
		Name: "r", Model: "m", Prompt: "p", Targets: domain.ProbeTargets{Groups: []int64{5}},
		IntervalS: 60, Enabled: true,
	}

	t.Run("Update 提交后刷新历史命中集", func(t *testing.T) {
		fs := &fakeStore{
			fakeStoreProbeRules: fakeStoreProbeRules{
				probeRuleByID: map[int64]domain.ProbeRule{1: {ID: 1, Revision: 1}},
				// 历史命中集 = 有状态行的账号（这里两个）。
				probeRuleStates: []domain.ProbeRuleState{
					{RuleID: 1, AccountID: 5, ObservedAt: observed},
					{RuleID: 1, AccountID: 6, ObservedAt: observed},
				},
				probeConditionDeleted: 2,
			},
		}
		svc := newProbeRuleFakeSvc(fs)
		_, err := svc.UpdateProbeRule(context.Background(), 1, in)
		require.NoError(t, err)
		require.Len(t, fs.probeConditionCalls, 1)
		require.Equal(t, []int64{5, 6}, fs.probeConditionCalls[0],
			"刷新必须覆盖历史命中集（不是当前目标集：掉出目标集的账号才是收缩重算要覆盖的）")
		require.Equal(t, int64(2), svc.probeRuleStats.conditionsRefreshed.Load())
		require.Equal(t, int64(2), svc.probeRuleStats.conditionsDeleted.Load())
	})

	t.Run("刷新失败不影响已提交的编辑（best-effort）", func(t *testing.T) {
		fs := &fakeStore{
			fakeStoreProbeRules: fakeStoreProbeRules{
				probeRuleByID:     map[int64]domain.ProbeRule{1: {ID: 1, Revision: 1}},
				probeRuleStates:   []domain.ProbeRuleState{{RuleID: 1, AccountID: 5}},
				probeConditionErr: errors.New("db down"),
			},
		}
		svc := newProbeRuleFakeSvc(fs)
		_, err := svc.UpdateProbeRule(context.Background(), 1, in)
		require.NoError(t, err, "派生数据重算失败不得让已提交的编辑返回 5xx")
		require.Zero(t, svc.probeRuleStats.conditionsRefreshed.Load(),
			"失败只体现为计数差额（§5.3）")
	})

	t.Run("越域/缺失规则 ⇒ 404 且零刷新", func(t *testing.T) {
		fs := &fakeStore{}
		svc := newProbeRuleFakeSvc(fs)
		_, err := svc.UpdateProbeRule(context.Background(), 42, in)
		require.ErrorIs(t, err, ErrNotFound)
		require.Zero(t, fs.probeRuleUpdateID, "越域不得进入写面")
		require.Empty(t, fs.probeConditionCalls, "越域不得触发任何条件刷新（§6）")

		err = svc.DeleteProbeRule(context.Background(), 42)
		require.ErrorIs(t, err, ErrNotFound)
		require.Zero(t, fs.probeRuleDeleteID, "越域不得进入删除写面")
		require.Empty(t, fs.probeConditionCalls, "越域不得回传命中集，因此也不刷新（§6）")
	})

	// 下面三条是 P6（A-F1/B-F1）的**服务面**锚点：删除路径必须与编辑路径同构——
	// ① 刷新失败不回流成已提交删除的错误；② 计数覆盖删除驱动的刷新；③ 客户端断连
	// 不影响刷新（同一份 WithoutCancel + 30s ctx 构造）。
	t.Run("Delete 提交后刷新删除语句回传的历史命中集", func(t *testing.T) {
		fs := &fakeStore{
			fakeStoreProbeRules: fakeStoreProbeRules{
				probeRuleByID: map[int64]domain.ProbeRule{1: {ID: 1, Revision: 1}},
				// 删除后状态行已随外键 CASCADE 消失：命中集只能由删除语句回传。
				probeRuleDeleteAccounts: []int64{5, 6, 7},
				probeConditionDeleted:   5,
			},
		}
		svc := newProbeRuleFakeSvc(fs)
		require.NoError(t, svc.DeleteProbeRule(context.Background(), 1))

		require.Equal(t, int64(1), fs.probeRuleDeleteID, "前提：删除真的发生了")
		require.Len(t, fs.probeConditionCalls, 1, "删除提交后必须刷新一次")
		require.Equal(t, []int64{5, 6, 7}, fs.probeConditionCalls[0],
			"刷新输入 = 删除语句回传的历史命中集（删除路径事后读不回状态行）")
		require.Equal(t, int64(3), svc.probeRuleStats.conditionsRefreshed.Load(),
			"conditions_refreshed 必须覆盖删除驱动的刷新，且 == 命中账号数")
		require.Equal(t, int64(5), svc.probeRuleStats.conditionsDeleted.Load())
	})

	t.Run("删除路径的刷新失败不影响已提交的删除（best-effort）", func(t *testing.T) {
		fs := &fakeStore{
			fakeStoreProbeRules: fakeStoreProbeRules{
				probeRuleByID:           map[int64]domain.ProbeRule{1: {ID: 1, Revision: 1}},
				probeRuleDeleteAccounts: []int64{5},
				probeConditionErr:       errors.New("db down"),
			},
		}
		svc := newProbeRuleFakeSvc(fs)
		err := svc.DeleteProbeRule(context.Background(), 1)
		require.NoError(t, err, "派生数据重算失败不得让已提交的删除返回 5xx（重试还会变 404）")
		require.Equal(t, int64(1), fs.probeRuleDeleteID, "规则确实已删（删除已提交）")
		require.Zero(t, svc.probeRuleStats.conditionsRefreshed.Load(),
			"失败只体现为计数差额（§5.3）")
		require.Zero(t, svc.probeRuleStats.conditionsDeleted.Load())
	})

	t.Run("请求 ctx 已取消 ⇒ 删除仍刷新（WithoutCancel + 有界）", func(t *testing.T) {
		fs := &fakeStore{
			fakeStoreProbeRules: fakeStoreProbeRules{
				probeRuleByID:           map[int64]domain.ProbeRule{1: {ID: 1, Revision: 1}},
				probeRuleDeleteAccounts: []int64{5, 6},
			},
		}
		svc := newProbeRuleFakeSvc(fs)
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // 客户端在删除提交后断连

		// 删除本身跑在请求 ctx 上（真库会因此失败），所以这条断言只能落在替身
		// 边界：替身照常提交删除，我们据此检验**刷新 ctx** 是否已脱离取消。
		require.NoError(t, svc.DeleteProbeRule(ctx, 1))
		require.Len(t, fs.probeConditionCalls, 1,
			"已取消的请求仍必须刷新（断连不该让条件停在已删规则的观测上）")
		require.Equal(t, []int64{5, 6}, fs.probeConditionCalls[0])
		require.NoError(t, fs.probeConditionCtxErr, "刷新 ctx 必须脱离请求的取消信号")
		require.True(t, fs.probeConditionHasDeadline, "刷新必须有 30s 上限（裸 WithoutCancel 无界）")
		require.Equal(t, int64(2), svc.probeRuleStats.conditionsRefreshed.Load())
	})
}

// TestProbeRuleRunVerdict 是 A14 的**服务面**：`/probe-rules/{id}/run` 的判定旁注
// 必须由同一个 domain.Observe 装配（`domain.Judge`/`ProbeVerdict` 已删除）。
//
// probe-facts-only 之后旁注只含**事实 + 计数**（没有 outcome/reason）：本用例逐支比对
// Observe 的语义（pass 归零计数、答错 assertion=false 且 answer_failures+1、上游错误
// 把固定文案写进 error_class 且 answer_failures 保持 0），并断言回执带回**规则自己声明
// 的 label 求值结果**（`res.Labels`）——旁注没有落库行，声明与 kind 只能从规则取。
func TestProbeRuleRunVerdict(t *testing.T) {
	rule := domain.ProbeRule{
		ID: 1, OwnerUID: 0, Name: "r", Model: "m1", Prompt: "answer 21",
		ExpectRegex: `^21$`, Format: domain.FormatOpenAIChat, Kind: domain.ProbeKindAnswer,
		Labels:    qualityLabelSpec(2),
		IntervalS: 60, Enabled: true, Revision: 1,
	}
	tpl := &domain.Template{
		ID: 1, Name: "tpl", BaseURL: "https://upstream.example.com",
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat},
		Models:           []string{"m1"},
	}
	acc := &domain.Account{
		ID: 2, Name: "acc", TemplateID: tpl.ID, Template: tpl,
		UpstreamKey: "sk-static", Enabled: true, IdentityRevision: 3,
	}

	cases := []struct {
		name         string
		result       domain.ProbeResult
		wantAssert   string
		wantErrClass string
		wantTotal    int
		wantAns      int
		wantLabel    map[string]string
	}{
		{
			name:       "匹配 ⇒ assertion=true 且两计数归零",
			result:     domain.ProbeResult{Success: true, OutputPreview: "21", StatusCode: 200},
			wantAssert: domain.ProbeConditionStatusTrue,
		},
		{
			name:       "答错 ⇒ assertion=false、error_class 为空、answer_failures+1",
			result:     domain.ProbeResult{Success: true, OutputPreview: "42", StatusCode: 200},
			wantAssert: domain.ProbeConditionStatusFalse,
			wantTotal:  1,
			wantAns:    1,
			wantLabel:  nil, // 1 次 < 阈值 2 ⇒ 不命中
		},
		{
			name:         "上游错误 ⇒ assertion=unknown、error_class=固定文案、答错计数不动",
			result:       domain.ProbeResult{Success: false, Error: domain.ProbeErrorUpstreamRateLimit, StatusCode: 429},
			wantAssert:   domain.ProbeConditionStatusUnknown,
			wantErrClass: domain.ProbeErrorUpstreamRateLimit,
			wantTotal:    1,
			wantAns:      0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeStore()
			fs.tpls[tpl.ID] = tpl
			fs.accs[acc.ID] = acc
			fs.probeRuleByID = map[int64]domain.ProbeRule{rule.ID: rule}
			fs.probeRuleDueRows = []repository.DueRow{{
				AccountID: acc.ID, IdentityRevision: acc.IdentityRevision, RuleRevision: rule.Revision,
			}}
			prober := &fakeAccountProber{result: tc.result}
			svc := newProbeSvc(fs, prober, nil)

			res, err := svc.RunProbeRuleOnce(context.Background(), rule.ID, ProbeRuleRunInput{})
			require.NoError(t, err)
			require.NotNil(t, res.Observation, "探过了 ⇒ 旁注非 nil（skipped 才是 nil）")
			require.Equal(t, tc.wantAssert, res.Observation.AssertionStatus)
			require.Equal(t, tc.wantErrClass, res.Observation.ErrorClass)
			require.Equal(t, tc.wantTotal, res.Observation.ConsecutiveFailures)
			require.Equal(t, tc.wantAns, res.Observation.ConsecutiveAnswerFailures)
			// label 求值随回执带回（旁注没有落库行 ⇒ 声明与 kind 只能从规则取）。
			require.Empty(t, res.Labels, "本矩阵里 answer_failures 都到不了阈值 2 ⇒ 无 label")
			if tc.wantLabel != nil {
				require.Equal(t, tc.wantLabel, res.Labels, "label 由事实 + 规则声明派生")
			}
			require.NotNil(t, res.Test, "人工路径必须原样回执")
			require.Equal(t, 1, prober.rawCalls, "规则测试走原文通道")
			require.Zero(t, prober.calls, "不得走不携带原文的 Probe 通道")
			require.Empty(t, fs.probeRuleSavedState, "规则测试**不落库、不推进状态机**")
		})
	}
}

// qualityLabelSpec 是**种子 label** 的声明（`probe.quality=degraded`，判据 = 连续答错 ≥ N）。
//
// 测试里显式构造而不是从代码取默认值：服务端**不种子**（spec §4.4），种子只存在于 0012
// 的迁移回填与前端表单初值；Go 侧没有可回落的常量——那正是本规格要消灭的全局口径。
func qualityLabelSpec(threshold int64) domain.ProbeLabels {
	return domain.ProbeLabels{
		"probe.quality": {Value: "degraded", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinConsecutiveAnswerFailures: threshold}},
	}
}
