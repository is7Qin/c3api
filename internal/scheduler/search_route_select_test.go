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

// searchDecisionIDs 收集一份路由决策上的**全部**编译候选 id（三张不可变表去重后
// 升序）——golden 比较的是「有哪些账号」，而不是它们落在哪条车道：车道分配取决于
// 质量窗口，与本切片的判据（格式能力门）无关。
func searchDecisionIDs(dec *RouteDecision) []int64 {
	ids := make([]int64, 0, len(dec.Primary)+len(dec.Explore.Ordered)+len(dec.Degraded))
	ids = append(ids, compiledAccountIDs(dec.Primary)...)
	ids = append(ids, compiledAccountIDs(dec.Explore.Ordered)...)
	ids = append(ids, compiledAccountIDs(dec.Degraded)...)
	slices.Sort(ids)
	return slices.Compact(ids)
}

// searchCandidateFactIDs 是 wiring pin 的一侧：三函数直算（与
// routing_compiler.go:121-123 同一组调用）后的账号 id。
func searchCandidateFactIDs(static *StaticView, gs *groupSnapshot, rk routeKey, op domain.OperationTag) []int64 {
	facts := filterCandidates(buildCandidateFacts(fullCandidateUnion(gs, static.facts, rk), static.facts, rk, op))
	ids := make([]int64, 0, len(facts))
	for _, f := range facts {
		ids = append(ids, f.accountID)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// TestSelectSearch 钉住 search 桶的**编译后候选**与选号语义（spec §4 V1②）。
//
// 手写 golden 是主判据：生产事故里被选中的 siwc 账号（只声明 responses，
// `allowedFormats[TypeSIWC]` 也只有 responses）与同形状的 BPS 账号**不在** search
// 候选里；codex-oauth / api_key 账号在。两个被排除的账号都**完全可路由**（siwc 有
// 生产形状的 ext；BPS 有非空 `bpsProfileDigest`）——排除只可能来自格式能力门，
// 不是 `filterCandidates` 的其它分支。
//
// wiring pin（`compileSingleRoute` == `filterCandidates(buildCandidateFacts(
// fullCandidateUnion(...)))`）**只是 change-detector**：routing_compiler.go:121-123
// 就是这三行，同一份实现写两遍不等于是独立判据，判别力全在上面的 golden。
func TestSelectSearch(t *testing.T) {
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

	// BPS 账号照 bpsAcc 的生产形状（非空 bpsProfileDigest，否则它会被
	// filterCandidates 的 BPS 分支挡掉——那样就分不清"被格式门排除"与"缺 profile"）。
	bpsTpl := tpl(21, domain.FormatOpenAIResponses, []string{"gpt-5-bps"})
	bpsTpl.BaseURL = "https://bps.example/v1"
	bpsTpl.CredentialType = credential.TypeBPS
	bpsAcc := acc(2, bpsTpl, 4)
	bpsAcc.Ext = &domain.AccountExt{
		AccountID:      2,
		CredentialType: credential.TypeBPS,
		BPSProfile:     []byte(`{"profile_id":"p","device_id":"d"}`),
	}

	oauthTpl := &domain.Template{
		ID: 22, BaseURL: "",
		CredentialType:   credential.TypeCodexOAuth,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAISearch},
		Models:           []string{"gpt-4o"},
	}
	oauthAcc := acc(3, oauthTpl, 4)
	oauthAcc.Ext = &domain.AccountExt{
		AccountID:      3,
		CredentialType: credential.TypeCodexOAuth,
		CodexAccountID: new("ca-oauth"),
		CodexIdentity:  &domain.CodexIdentity{InstallationID: "inst-oauth"},
	}

	apiAcc := acc(4, searchCapableTpl(23, []string{"gpt-4o"}), 4)

	s := newTestScheduler(t, []*domain.Account{siwcAcc, bpsAcc, oauthAcc, apiAcc})
	static := s.View().StaticView()

	t.Run("② 编译候选 == 手写 golden（siwc/BPS 不在其中）", func(t *testing.T) {
		rk := routeKey{format: domain.FormatOpenAISearch, model: "gpt-4o"}
		dec, err := NewRoutingCompiler().compileSingleRoute(CompilerInputs{Static: static}, 10, rk, domain.OpSearch)
		require.NoError(t, err)
		require.NotNil(t, dec)

		want := []int64{3, 4}
		require.Equal(t, want, searchDecisionIDs(dec),
			"search 候选 = codex-oauth(3) + api_key(4)：siwc(1)/BPS(2) 只声明 responses，政策行也只有 responses")

		// wiring pin：编译产物必须与三函数直算一致（change-detector）。
		require.Equal(t, want, searchCandidateFactIDs(static, static.groups[10], rk, domain.OpSearch),
			"compileSingleRoute 的候选必须就是 fullCandidateUnion→buildCandidateFacts→filterCandidates 的结果")
	})

	t.Run("② search 桶里没有 siwc/BPS 账号（逐账号断言）", func(t *testing.T) {
		sel, err := s.Select(10, domain.FormatOpenAISearch, "gpt-4o")
		require.NoError(t, err)
		require.Contains(t, []int64{3, 4}, sel.AccountID, "search 命中方必须来自 search 能力账号")
		sel.Handle.Release()

		// siwc 与 BPS 自己的模型在 search 上无桶 ⇒ 不会因为它们而选号成功。
		for _, model := range []string{"gpt-5", "gpt-5-bps"} {
			_, err := s.Select(10, domain.FormatOpenAISearch, model)
			require.ErrorIsf(t, err, api.ErrFormatUnavailable, "model=%q 不得由 siwc/BPS 承接", model)
		}
	})

	t.Run("对照：同组 responses 候选含 siwc/BPS（排除只可能来自格式门）", func(t *testing.T) {
		// 这条是上面 golden 的**内部对照**：同一批账号在 responses 上必须是候选，
		// 否则「search 里没有它们」就可能是因为 leaf 不可路由/BPS 缺 profile，
		// 而不是格式能力门——那样 golden 就测不到本切片的东西。
		cases := []struct {
			model string
			want  []int64
		}{
			{"gpt-5", []int64{1}},     // siwc 独有模型
			{"gpt-5-bps", []int64{2}}, // BPS 独有模型
			{"gpt-4o", []int64{3, 4}}, // 两个 search 能力账号同时也声明 responses
		}
		for _, tc := range cases {
			rk := routeKey{format: domain.FormatOpenAIResponses, model: tc.model}
			dec, err := NewRoutingCompiler().compileSingleRoute(CompilerInputs{Static: static}, 10, rk, domain.OpResponses)
			require.NoError(t, err)
			require.NotNil(t, dec)
			require.Equal(t, tc.want, searchDecisionIDs(dec),
				"responses 桶必须仍能看见这些账号（model=%q）", tc.model)
		}
	})

	t.Run("responses 仍能选 siwc（不回退）", func(t *testing.T) {
		sel, err := s.Select(10, domain.FormatOpenAIResponses, "gpt-5")
		require.NoError(t, err)
		require.Equal(t, int64(1), sel.AccountID, "siwc 仍可被 responses 选中")
		require.Equal(t, credential.TypeSIWC, sel.CredentialType)
		sel.Handle.Release()

		sel, err = s.Select(10, domain.FormatOpenAIResponses, "gpt-5-bps")
		require.NoError(t, err)
		require.Equal(t, int64(2), sel.AccountID, "BPS 仍可被 responses 选中")
		require.Equal(t, credential.TypeBPS, sel.CredentialType)
		sel.Handle.Release()
	})

	t.Run("model 未命中 + blanket search 模板 ⇒ 默认桶 (search,\"\") 承接（tier2，不是 404）", func(t *testing.T) {
		// blanket = Models / FormatModels / ModelMapping 全空（¬HasModelSpace）。
		blanketTpl := &domain.Template{
			ID: 30, BaseURL: "https://u/v1",
			CredentialType:   credential.TypeAPIKey,
			SupportedFormats: []domain.RequestFormat{domain.FormatOpenAISearch},
		}
		bs := newTestScheduler(t, []*domain.Account{acc(9, blanketTpl, 4)})

		sel, err := bs.Select(10, domain.FormatOpenAISearch, "never-listed-model")
		require.NoError(t, err, "blanket 模板 ⇒ 默认桶 (search,\"\") 承接该模型（既有 tier2 语义）")
		require.Equal(t, int64(9), sel.AccountID)
		require.Equal(t, domain.FormatOpenAISearch, sel.Format, "承接的路由格式是 search（不是 responses）")
		require.Equal(t, "never-listed-model", sel.Model, "无映射 ⇒ 保持客户端模型")
		sel.Handle.Release()
	})
}

// TestFormatSpecsCoverRoutableFormats 抗漂移门（必要非充分）：`formatSpecs` 里每个
// 有 operation 的格式都必须在 `domain.RoutableFormats()` 内——否则编译器按它的
// operation 扇出 route class，而 buildRoutes 根本不为它建桶，两边静默分叉。
//
// 反方向（表里有 operation 却不 Routable）由本用例挡；正方向（Routable 却缺
// operation）由 domain 侧的 `allRequestFormats == RoutableFormats()` 与
// `attempt_plan_reservation.go:38` 的空 `OperationTag` fail-closed 兜住。
func TestFormatSpecsCoverRoutableFormats(t *testing.T) {
	routable := domain.RoutableFormats()
	for f, spec := range formatSpecs {
		if spec.operation == "" {
			continue
		}
		require.Contains(t, routable, f,
			"%s 有 operation %q（编译车道会为它扇出 route class），却不在 RoutableFormats() 里", f, spec.operation)
	}
}
