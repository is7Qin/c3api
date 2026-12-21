// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// searchCapableTpl 造一枚声明了 openai-search 的可指纹化模板（api_key + 非空
// base_url）。
func searchCapableTpl(id int64, models []string) *domain.Template {
	t := tpl(id, domain.FormatOpenAISearch, models)
	t.SupportedFormats = []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAISearch}
	return t
}

// TestSearchRouteTopologyGated 钉住 search 的**路由桶存在**且由格式能力门给出。
// 本切片删掉了「search 按 responses 桶选号」的例外：`openai-search` 与其余格式走
// 同一条编译路径、同一个能力门（`tplSupportsFormat`），只声明 responses 的模板
// （siwc / BPS）因此不再承接 search。
//
// ① 桶键集 == 仓库已冻结的等价契约。**逐字引用** internal/scheduler/scheduler.go:833-834，
// 不在此另立第二份；通用性（去重/行序/随机池）的主证是
// build_routes_equiv_test.go 的化石差分 `requireRoutesEquivalent`，本用例把
// f = openai-search 这一列定住：
//
//	route(f, m) 存在  ⟺  ∃ 模板 t: t.FormatSupports(f, m) ∧ (t.Serves(m) ∨ ¬t.HasModelSpace())
//	route(f, "") 存在  ⟺  ∃ 模板 t: tplSupportsFormat(t, f) ∧ ¬t.HasModelSpace()
//
// 同文件 :836-846 的三条推论各一条子用例（每一段都被形状用例与这里的显式
// want/no 钉住）：
//   - (A) `FormatModels[f]` 已配置 ⇒ 只有其列表成员建桶（空非 nil 列表 = 该格式全禁）；
//   - (B) ¬HasModelSpace 模板贡献「全组模型并集 × {f}」**加**默认桶 `(f,"")`，展开必须
//     在累计完全组之后（正序/反序都必须成立）；
//   - (C) 键集只依赖模板事实（同事实账号共享指针 / 同内容不同指针都不改变键集）。
//
// ③ responses 桶不变（同组 siwc 仍可选 responses）；④ 组内无 search 能力模板 ⇒
// `ErrFormatUnavailable`（**回归守卫：基线已绿**——判别力来自 TestSelectSearch 的
// 手写 golden 与 proxy 的 TestSearchRouteGate）；⑤ model mapping 差分必须经
// `Execution{ApplyModelMapping:true|false}`（`Select` 恒 true，拿它断言
// 「不映射」什么也测不到）。
func TestSearchRouteTopologyGated(t *testing.T) {
	t.Run("① 桶键集 == 引用的等价契约（f=openai-search）", func(t *testing.T) {
		bpsTwin := func() (*domain.Template, *domain.Template) {
			// 唯一差别是 CredentialType：其余四维相同 ⇒ 去重键只剩 credType 能区分。
			bps := &domain.Template{
				CredentialType:   credential.TypeBPS,
				SupportedFormats: []domain.RequestFormat{domain.FormatOpenAISearch},
				Models:           []string{"x"},
			}
			apikey := &domain.Template{
				CredentialType:   credential.TypeAPIKey,
				SupportedFormats: []domain.RequestFormat{domain.FormatOpenAISearch},
				Models:           []string{"x"},
			}
			return bps, apikey
		}

		shared := searchCapableTpl(1, []string{"gpt-4o"})
		sharedDup := searchCapableTpl(1, []string{"gpt-4o"})
		formatModelsLimited := searchCapableTpl(1, []string{"gpt-4o", "gpt-4o-mini"})
		formatModelsLimited.FormatModels = map[domain.RequestFormat][]string{
			domain.FormatOpenAISearch: {"gpt-4o-mini"},
		}
		formatModelsEmpty := searchCapableTpl(1, []string{"gpt-4o"})
		formatModelsEmpty.FormatModels = map[domain.RequestFormat][]string{
			domain.FormatOpenAISearch: {},
		}
		bpsOnly, apiKeyOnly := bpsTwin()

		cases := []struct {
			name string
			tpls []*domain.Template
			want []routeKey
			no   []routeKey
		}{{
			name: "声明 search 的白名单模板建 per-model 桶、不建默认桶",
			tpls: []*domain.Template{searchCapableTpl(1, []string{"gpt-4o", "gpt-4o-mini"})},
			want: []routeKey{
				{domain.FormatOpenAISearch, "gpt-4o"},
				{domain.FormatOpenAISearch, "gpt-4o-mini"},
			},
			no: []routeKey{{domain.FormatOpenAISearch, ""}},
		}, {
			name: "只声明 responses 的模板（siwc/BPS 形状）不建任何 search 桶",
			tpls: []*domain.Template{tpl(1, domain.FormatOpenAIResponses, []string{"gpt-4o"})},
			no: []routeKey{
				{domain.FormatOpenAISearch, "gpt-4o"},
				{domain.FormatOpenAISearch, ""},
			},
		}, {
			name: "(A) FormatModels[search] 已配置 ⇒ 只有其列表成员建桶",
			tpls: []*domain.Template{formatModelsLimited},
			want: []routeKey{{domain.FormatOpenAISearch, "gpt-4o-mini"}},
			no:   []routeKey{{domain.FormatOpenAISearch, "gpt-4o"}},
		}, {
			name: "(A) FormatModels[search] 空非 nil ⇒ 该格式全禁（连默认桶都没有）",
			tpls: []*domain.Template{formatModelsEmpty},
			no: []routeKey{
				{domain.FormatOpenAISearch, "gpt-4o"},
				{domain.FormatOpenAISearch, ""},
			},
		}, {
			name: "(B) blanket search 模板贡献全组模型并集 + 默认桶",
			tpls: []*domain.Template{
				{SupportedFormats: []domain.RequestFormat{domain.FormatOpenAISearch}},
				searchCapableTpl(2, []string{"w1", "w2"}),
			},
			want: []routeKey{
				{domain.FormatOpenAISearch, ""},
				{domain.FormatOpenAISearch, "w1"},
				{domain.FormatOpenAISearch, "w2"},
			},
		}, {
			name: "(C) 同事实账号共享同一枚模板指针 ⇒ 键集不变",
			tpls: []*domain.Template{shared, shared},
			want: []routeKey{{domain.FormatOpenAISearch, "gpt-4o"}},
		}, {
			name: "(C) 同内容不同指针（生产形状）⇒ 键集不变",
			tpls: []*domain.Template{shared, sharedDup},
			want: []routeKey{{domain.FormatOpenAISearch, "gpt-4o"}},
		}, {
			name: "(C) 去重键必须含 credType：BPS 行挡掉 search、api_key 行放行",
			tpls: []*domain.Template{bpsOnly, apiKeyOnly},
			want: []routeKey{{domain.FormatOpenAISearch, "x"}},
			// BPS 行（政策表只有 responses）挡在能力门 ⇒ 键集只来自 api_key 行；
			// 下面另有该形状的定向断言。
			no: nil,
		}}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				reversed := slices.Clone(tc.tpls)
				slices.Reverse(reversed)
				orders := []struct {
					order string
					tpls  []*domain.Template
				}{{"正序", tc.tpls}, {"反序", reversed}}
				for _, o := range orders {
					pool := routePool(o.tpls...)
					// 主判据：与化石实现逐键相等（键集只依赖模板事实，行序无关）。
					requireRoutesEquivalent(t, tc.name+"（"+o.order+"）", pool)

					routes := buildRoutes(pool)
					for _, k := range tc.want {
						require.Contains(t, routes, k, "%s（%s）必须建桶 (%s,%q)", tc.name, o.order, k.format, k.model)
					}
					for _, k := range tc.no {
						require.NotContains(t, routes, k, "%s（%s）不得建桶 (%s,%q)", tc.name, o.order, k.format, k.model)
					}
				}
			})
		}

		// 同事实、不同 credType 的定向断言：只有 api_key 行贡献 search 桶。
		require.NotContains(t, buildRoutes(routePool(bpsOnly)), routeKey{domain.FormatOpenAISearch, "x"},
			"BPS 政策行不含 search：能力门必须挡在编译期，而不是等上游报错")
		require.Contains(t, buildRoutes(routePool(apiKeyOnly)), routeKey{domain.FormatOpenAISearch, "x"},
			"api_key 行放行 search：同一枚模板事实因 credType 不同而分叉，去重键必须含 credType")
	})

	t.Run("③ responses 桶不变：同组 siwc 仍可选", func(t *testing.T) {
		siwcTpl := &domain.Template{
			ID: 20, Name: "siwc", BaseURL: "",
			CredentialType:   credential.TypeSIWC,
			SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
			Models:           []string{"gpt-5"},
		}
		siwcAcc := acc(1, siwcTpl, 4)
		siwcAcc.Ext = &domain.AccountExt{
			AccountID:      1,
			CredentialType: credential.TypeSIWC,
			CodexAccountID: new("ca-siwc"),
			CodexIdentity:  &domain.CodexIdentity{InstallationID: "inst-siwc"},
		}
		searchAcc := acc(2, searchCapableTpl(21, []string{"gpt-4o"}), 4)

		s := newTestScheduler(t, []*domain.Account{siwcAcc, searchAcc})

		// responses：gpt-5 只有 siwc 服务 ⇒ 仍被选中（本切片的收窄只作用在 search）。
		sel, err := s.Select(10, domain.FormatOpenAIResponses, "gpt-5")
		require.NoError(t, err, "siwc 必须仍可被 responses 选中")
		require.Equal(t, int64(1), sel.AccountID)
		require.Equal(t, credential.TypeSIWC, sel.CredentialType)
		sel.Handle.Release()

		// search：siwc 不在候选，承接方是声明了 openai-search 的账号。
		searchSel, err := s.Select(10, domain.FormatOpenAISearch, "gpt-4o")
		require.NoError(t, err)
		require.Equal(t, int64(2), searchSel.AccountID, "search 只从声明 openai-search 的模板选号")
		require.Equal(t, domain.FormatOpenAISearch, searchSel.Format)
		searchSel.Handle.Release()

		// siwc 自己的模型在 search 上无桶 ⇒ 404，而不是落到 siwc。
		_, err = s.Select(10, domain.FormatOpenAISearch, "gpt-5")
		require.ErrorIs(t, err, api.ErrFormatUnavailable, "siwc 不得承接 search")
	})

	t.Run("④ 组内无 search 能力模板 ⇒ ErrFormatUnavailable", func(t *testing.T) {
		// 回归守卫：基线（search 不走独立桶）上也是绿的；判别力来自
		// TestSelectSearch 的手写 golden 与 proxy 的 TestSearchRouteGate。
		responsesOnly := tpl(1, domain.FormatOpenAIResponses, []string{"gpt-4o"})
		s := newTestScheduler(t, []*domain.Account{acc(1, responsesOnly, 4)})

		_, err := s.Select(10, domain.FormatOpenAISearch, "gpt-4o")
		require.ErrorIs(t, err, api.ErrFormatUnavailable,
			"只声明 responses 的模板不建 search 桶：选号 404，无回退")

		// 差别只在格式，不在账号状态：同组 responses 照旧可选。
		sel, err := s.Select(10, domain.FormatOpenAIResponses, "gpt-4o")
		require.NoError(t, err)
		require.Equal(t, int64(1), sel.AccountID)
		sel.Handle.Release()
	})

	t.Run("⑤ mapping 差分经 NewAttemptPlan", func(t *testing.T) {
		mapped := searchCapableTpl(1, []string{"gpt-4o"})
		// Explicit 模式：映射命中后 LogMappedModel 才有值（implicit 走的是
		// 「上游换名、客户端仍看原模型」，`LogMappedModel` 恒空）——用 Explicit
		// 才能把「映射生效」与「不映射」两侧都断言成非平凡值。
		mapped.ModelMapping = domain.ModelMapping{
			"gpt-4o": {MappedModel: "upstream-b", Mode: domain.ModelMappingModeExplicit},
		}
		s := newTestScheduler(t, []*domain.Account{acc(1, mapped, 4)})
		route := RouteRefFor(10, string(domain.FormatOpenAISearch), "gpt-4o")

		// 两侧都走 NewAttemptPlan：开关就是那个参数，Select 只是它恒 true 的薄包装。
		for _, tc := range []struct {
			applyMapping  bool
			wantModel     string
			wantMode      domain.ModelMappingMode
			wantMappedLog string
		}{
			{true, "upstream-b", domain.ModelMappingModeExplicit, "upstream-b"},
			{false, "gpt-4o", domain.ModelMappingModeInvalid, ""},
		} {
			plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, Execution{ApplyModelMapping: tc.applyMapping}, Eligibility{})
			require.NoError(t, err)
			sel, _, err := s.ReserveAttempt(&plan)
			require.NoError(t, err)
			require.Equalf(t, tc.wantModel, sel.Model, "ApplyModelMapping=%v", tc.applyMapping)
			require.Equalf(t, tc.wantMode, sel.ModelMappingMode, "ApplyModelMapping=%v", tc.applyMapping)
			require.Equalf(t, tc.wantMappedLog, sel.LogMappedModel("gpt-4o"), "ApplyModelMapping=%v", tc.applyMapping)
			sel.Handle.Release()
		}

		// wiring：`Select` 恒 true（本包不留恒真参数，故这里只钉这条等价）。
		sel, err := s.Select(10, domain.FormatOpenAISearch, "gpt-4o")
		require.NoError(t, err)
		require.Equal(t, "upstream-b", sel.Model, "Select ≡ Execution{ApplyModelMapping:true}")
		sel.Handle.Release()
	})
}
