// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package user

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
)

// TestCommitStateAPINull 用户面契约读回（H8）：commit_state 字段恒在；nil ⇒
// JSON null（未知不得展示成 not_sent/upstream_responded），有值原样透出。
func TestCommitStateAPINull(t *testing.T) {
	usageNull := toAPIUsageLog(&domain.UsageLog{ID: 1})
	require.Nil(t, usageNull.CommitState)
	b, err := json.Marshal(usageNull)
	require.NoError(t, err)
	require.Contains(t, string(b), `"commit_state":null`)
	require.NotContains(t, string(b), `"CommitState"`, "契约字段名必须是 commit_state")

	v := "sent_ambiguous"
	usageVal := toAPIUsageLog(&domain.UsageLog{ID: 2, CommitState: &v})
	require.NotNil(t, usageVal.CommitState)
	require.Equal(t, v, *usageVal.CommitState)
	b, err = json.Marshal(usageVal)
	require.NoError(t, err)
	require.Contains(t, string(b), `"commit_state":"sent_ambiguous"`)

	h := &UserAPI{}
	errNull := h.toAPIErrLog(&domain.UsageLog{ID: 3})
	b, err = json.Marshal(errNull)
	require.NoError(t, err)
	require.Contains(t, string(b), `"commit_state":null`)

	errVal := h.toAPIErrLog(&domain.UsageLog{ID: 4, CommitState: &v})
	b, err = json.Marshal(errVal)
	require.NoError(t, err)
	require.Contains(t, string(b), `"commit_state":"sent_ambiguous"`)
}

type fakeRuleStore struct {
	rules []domain.Rule
}

func (f *fakeRuleStore) ListRules(ctx context.Context, enabled *bool) ([]domain.Rule, error) {
	out := make([]domain.Rule, 0, len(f.rules))
	for _, r := range f.rules {
		if enabled != nil && r.Enabled != *enabled {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

func (f *fakeRuleStore) CreateRule(ctx context.Context, r domain.Rule) (int64, error) {
	f.rules = append(f.rules, r)
	return int64(len(f.rules)), nil
}

func (f *fakeRuleStore) CountRules(ctx context.Context) (int64, error) {
	return int64(len(f.rules)), nil
}

func (f *fakeRuleStore) UpdateRule(ctx context.Context, r domain.Rule) error { return nil }
func (f *fakeRuleStore) DeleteRule(ctx context.Context, id int64) error      { return nil }
func (f *fakeRuleStore) DeleteRulesBatch(ctx context.Context, ids []int64) error {
	return nil
}

func errRow(et domain.ErrorType, code int, msg string) *domain.UsageLog {
	return &domain.UsageLog{
		ID: 1, GroupID: 10, AccountID: 1, TemplateID: 1, UserID: 1, KeyID: 1,
		Model: "gpt-4o", StatusCode: code, ErrorType: et, ErrorMessage: &msg,
	}
}

//go:fix inline
func strPtrS(s string) *string { return new(s) }

//go:fix inline
func intPtrS(v int) *int { return new(v) }

// newTestUserAPI 规则端口注入版 UserAPI（种子表；rules 非 nil → 行级脱敏生效）。
// 端口背后是**真实**规则引擎（ruleEngineClassifier，见 rule_port_test.go）：
// 这些用例验的是"种子/透传规则真的生效"，换 fake 就变成测替身。
func newTestUserAPI(t *testing.T, rules ...domain.Rule) *UserAPI {
	t.Helper()
	st := &fakeRuleStore{}
	for _, r := range rules {
		_, err := st.CreateRule(context.Background(), r)
		require.NoError(t, err)
	}
	e := rule.New(rule.Config{}, st, nil, nil, nil)
	require.NoError(t, e.Reload(context.Background()))
	return &UserAPI{rules: ruleEngineClassifier{engine: e}}
}

// TestUserErrLogSanitize 种子规则允许实时透传时，个人日志仍不回显历史诊断。
func TestUserErrLogSanitize(t *testing.T) {
	h := newTestUserAPI(t) // 空表 → 种子规则

	cases := []struct {
		name string
		row  *domain.UsageLog
		want string
	}{
		{"401 原文行 → 固定文案", errRow(domain.Err4xx, 401, "Insufficient balance, workspace ws_1, https://example.com/billing"),
			upstreamRejectedMsg},
		{"403 原文行 → 固定文案", errRow(domain.Err4xx, 403, "forbidden upstream detail"), upstreamRejectedMsg},
		{"400 透传规则 → 固定文案", errRow(domain.Err4xx, 400, `{"error":{"message":"private detail"}}`), "upstream rejected request"},
		{"429 行 → 固定文案（seed-429）", errRow(domain.Err429, 429, "upstream 429 detail"), "rate limited"},
		{"5xx 行 → 固定文案（seed-5xx）", errRow(domain.Err5xx, 500, "upstream internal detail"), "Upstream request failed"},
		{"network 行 → 固定文案（seed-network）", errRow(domain.ErrNetwork, 0, "dial tcp: refused"), "Upstream request failed"},
		{"abort 行 → 固定文案（保守映射 5xx）", errRow(domain.ErrAbort, 499, "client closed before response"), "Upstream request failed"},
		{"ErrAuth 本地拒绝行 → 原样", errRow(domain.ErrAuth, 401, "invalid gateway key"), "invalid gateway key"},
		{"ErrBilling 本地拒绝行 → 原样", errRow(domain.ErrBilling, 402, "insufficient balance"), "insufficient balance"},
		{"ErrNoAccount 本地拒绝行 → 原样", errRow(domain.ErrNoAccount, 404, "no available account"), "no available account"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := h.toAPIErrLog(tc.row)
			require.NotNil(t, e.ErrorMessage)
			require.Equal(t, tc.want, *e.ErrorMessage)
		})
	}
	t.Run("SIWC 本地拒绝和历史诊断只向管理员显示", func(t *testing.T) {
		for _, diagnostic := range []string{
			"invalid request body: siwc_choice_conflict", "invalid request body: siwc_search_history",
			"invalid request body: previous_response_not_found", "historical rejection detail",
		} {
			row := errRow(domain.Err4xx, 400, diagnostic)
			view := h.toAPIErrLog(row)
			require.Equal(t, new("upstream rejected request"), view.ErrorMessage)
			require.Equal(t, &diagnostic, row.ErrorMessage, "不覆盖原始诊断")
		}
	})
}

// TestUserErrLogSanitizeTransmitRule 透传规则不授权读取日志原文。
func TestUserErrLogSanitizeTransmitRule(t *testing.T) {
	h := newTestUserAPI(t,
		domain.Rule{Name: "tx-401", Enabled: true, Priority: 10,
			When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: new(401)},
			Then: domain.RuleThen{}},
	)
	view := h.toAPIErrLog(errRow(domain.Err4xx, 401, "balance detail for user debugging"))
	require.NotNil(t, view.ErrorMessage)
	require.Equal(t, "upstream rejected request", *view.ErrorMessage)
}

// Quota rows are already safe at birth. User logs still apply the same public
// 429 fallback to them and to old private diagnostics, without rewriting either.
func TestUserQuotaLog(t *testing.T) {
	pass := newTestUserAPI(t, domain.Rule{Name: "pass", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("429")}})
	for _, h := range []*UserAPI{{}, pass} {
		for _, stored := range []string{domain.ResponsesQuotaMessage, "historical usage limit detail"} {
			row := errRow(domain.Err429, 429, stored)
			require.Equal(t, "rate limited", *h.toAPIErrLog(row).ErrorMessage)
			require.Equal(t, stored, *row.ErrorMessage)
		}
	}
}

// TestUserErrLogSanitizeAccountScoped 行级脱敏与响应归一同一策略：账号条件
// 规则只命中该账号行（其余账号 401 行仍归一）。
func TestUserErrLogSanitizeAccountScoped(t *testing.T) {
	aid := int64(1)
	h := newTestUserAPI(t,
		domain.Rule{Name: "acc-1", Enabled: true, Priority: 10,
			When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: new(401), AccountID: &aid},
			Then: domain.RuleThen{CustomMessage: new("temporarily unavailable")}},
	)
	// 账号 1 的 401 行 → 命中自定义文案
	e := h.toAPIErrLog(errRow(domain.Err4xx, 401, "acc1 raw"))
	require.Equal(t, "temporarily unavailable", *e.ErrorMessage)
	// 账号 2 的 401 行 → 不命中 → 归一
	row := errRow(domain.Err4xx, 401, "acc2 raw")
	row.AccountID = 2
	e = h.toAPIErrLog(row)
	require.Equal(t, upstreamRejectedMsg, *e.ErrorMessage)
}

func TestUserErrLogNoRulesNil(t *testing.T) {
	h := &UserAPI{}
	e := h.toAPIErrLog(errRow(domain.Err4xx, 401, "raw detail"))
	require.NotNil(t, e.ErrorMessage)
	require.Equal(t, "upstream rejected request", *e.ErrorMessage)
	require.Equal(t, "invalid gateway key", *h.toAPIErrLog(errRow(domain.ErrAuth, 401, "invalid gateway key")).ErrorMessage)
}

// 同一条历史诊断可用于规则匹配，但改成透传规则或缺失端口都不能恢复原文。
func TestErrLogAudience(t *testing.T) {
	const diagnostic = "transport stopped (proxy_id=23 http://proxy.example:3128)"
	for _, tc := range []struct {
		et             domain.ErrorType
		status         int
		kind, fallback string
	}{
		{domain.ErrNetwork, 0, "network", "Upstream request failed"},
		{domain.ErrTimeout, 0, "5xx", "Upstream request failed"},
		{domain.ErrAbort, 499, "5xx", "Upstream request failed"},
		{domain.Err4xx, 400, "4xx", "upstream rejected request"},
		{domain.Err429, 429, "429", "rate limited"},
		{domain.Err5xx, 503, "5xx", "Upstream request failed"},
	} {
		t.Run(string(tc.et), func(t *testing.T) {
			row := errRow(tc.et, tc.status, diagnostic)
			row.TemplateID, row.MappedModel = 2, "mapped"
			when := domain.RuleWhen{Kind: &tc.kind, Model: new("mapped"), AccountID: new(int64(1)),
				TemplateID: new(int64(2)), GroupID: new(int64(10)), ErrorMessageContains: new("proxy_id=23")}
			if tc.status > 0 {
				when.HTTPStatus = &tc.status
			}
			store := &fakeRuleStore{rules: []domain.Rule{{Name: "transport", Enabled: true, Priority: 1,
				When: when, Then: domain.RuleThen{CustomMessage: new("try again later")}}}}
			engine := rule.New(rule.Config{}, store, nil, nil, nil)
			h := &UserAPI{rules: ruleEngineClassifier{engine: engine}}
			require.NoError(t, engine.Reload(t.Context()))
			require.Equal(t, new("try again later"), h.toAPIErrLog(row).ErrorMessage)

			store.rules[0].When.ErrorMessageContains = new("missing")
			require.NoError(t, engine.Reload(t.Context()))
			require.Equal(t, new("upstream rejected request"), h.toAPIErrLog(row).ErrorMessage)

			store.rules[0].When, store.rules[0].Then = when, domain.RuleThen{}
			require.NoError(t, engine.Reload(t.Context()))
			require.Equal(t, new(tc.fallback), h.toAPIErrLog(row).ErrorMessage)
			require.Equal(t, new(tc.fallback), new(UserAPI).toAPIErrLog(row).ErrorMessage)
			require.Equal(t, new(diagnostic), row.ErrorMessage)
		})
	}
}

// TestToAPIUserGroupMirrorsGroup UserGroup（openapi allOf: Group + EffectiveMultiplier）
// 的**漂移护栏**：UserGroup 每个导出字段必须与 toAPIGroup(g) 同名字段逐值相等——Group
// 契约未来新增字段时，toAPIUserGroup 的手工复制若漏搬 → 立即失败（防静默丢字段）；
// 且 UserGroup 仅比 Group 多 EffectiveMultiplier 一个字段（无多余字段）。
func TestToAPIUserGroupMirrorsGroup(t *testing.T) {
	ts := time.Unix(1700000000, 0).UTC()
	g := &domain.Group{
		ID:              7,
		Name:            "grp",
		Description:     "desc",
		Visibility:      domain.GroupVisibilityPublic,
		PriceMultiplier: 15000,
		CreatedAt:       ts,
		UpdatedAt:       ts.Add(time.Second),
	}

	base := toAPIGroup(g)
	ug := toAPIUserGroup(g, nil)

	bt := reflect.TypeOf(base)
	bv := reflect.ValueOf(base)
	uv := reflect.ValueOf(ug)
	for i := 0; i < bt.NumField(); i++ {
		name := bt.Field(i).Name
		f := uv.FieldByName(name)
		require.True(t, f.IsValid(), "UserGroup 缺少 Group 字段 %q（契约漂移，需同步 toAPIUserGroup）", name)
		require.Equal(t, bv.Field(i).Interface(), f.Interface(), "字段 %q 未从 Group 镜像", name)
	}
	require.Nil(t, ug.EffectiveMultiplier)

	// 反向：UserGroup 字段集 = Group 字段集 ∪ {EffectiveMultiplier}，无预期外字段。
	ut := reflect.TypeOf(ug)
	extra := 0
	for i := 0; i < ut.NumField(); i++ {
		if _, ok := bt.FieldByName(ut.Field(i).Name); !ok {
			extra++
			require.Equal(t, "EffectiveMultiplier", ut.Field(i).Name, "UserGroup 出现预期外的额外字段")
		}
	}
	require.Equal(t, 1, extra, "UserGroup 应恰好多出 EffectiveMultiplier 一个字段")
}

// TestUserToAPIUsageLogCacheTTL 缓存写 1h 两字段投影（spec 2026-12-01-cache-ttl-billing
// §6.1 #34 用户面）：token 列恒非 nil（0 也投影成 0）；1h 审计价 nil → null、
// 0 → 0（显式免费可判别于无价）。
func TestUserToAPIUsageLogCacheTTL(t *testing.T) {
	price1h := int64(600_000)
	dto := toAPIUsageLog(&domain.UsageLog{ID: 1, CacheCreationTokens: 500, CacheCreation1hTokens: 300, PriceCacheCreation1hMillis: &price1h})
	require.NotNil(t, dto.CacheCreation1hTokens, "token 列恒投影（0 也是 0，不是 null）")
	require.Equal(t, int64(300), *dto.CacheCreation1hTokens)
	require.NotNil(t, dto.PriceCacheCreation1hMillis)
	require.Equal(t, int64(600_000), *dto.PriceCacheCreation1hMillis)

	// 无 1h 用量：token=0、审计价 nil。
	dto = toAPIUsageLog(&domain.UsageLog{ID: 2, CacheCreationTokens: 200})
	require.NotNil(t, dto.CacheCreation1hTokens)
	require.Zero(t, *dto.CacheCreation1hTokens)
	require.Nil(t, dto.PriceCacheCreation1hMillis)

	// 手工显式免费 0：必须投影成 0（不是 null）。
	zero := int64(0)
	dto = toAPIUsageLog(&domain.UsageLog{ID: 3, CacheCreation1hTokens: 1, PriceCacheCreation1hMillis: &zero})
	require.NotNil(t, dto.PriceCacheCreation1hMillis)
	require.Zero(t, *dto.PriceCacheCreation1hMillis)
}

// TestUserToAPIUsageLogCallComponent 按次分量投影（用户面 UserUsageLog）：CallCount /
// PricePerCallMillis 两列直通。价格 nil 必须保持 null——0 是"按次价配成 0 =
// 免费"，与"没有按次分量"语义不同，不能回落成 0。
func TestUserToAPIUsageLogCallComponent(t *testing.T) {
	price := int64(5400)
	dto := toAPIUsageLog(&domain.UsageLog{ID: 1, CallCount: 2, PricePerCallMillis: &price})
	require.NotNil(t, dto.CallCount)
	require.Equal(t, int64(2), *dto.CallCount)
	require.NotNil(t, dto.PricePerCallMillis)
	require.Equal(t, int64(5400), *dto.PricePerCallMillis)

	// PricePerCallMillis = nil → DTO 字段 nil（不是 0）
	dto = toAPIUsageLog(&domain.UsageLog{ID: 2, CallCount: 0, PricePerCallMillis: nil})
	require.NotNil(t, dto.CallCount)
	require.Equal(t, int64(0), *dto.CallCount)
	require.Nil(t, dto.PricePerCallMillis)

	// CallCount = 0 且价格非 nil → 两字段并存为 0（0 = 免费，不是缺失）
	zero := int64(0)
	dto = toAPIUsageLog(&domain.UsageLog{ID: 3, CallCount: 0, PricePerCallMillis: &zero})
	require.NotNil(t, dto.CallCount)
	require.Equal(t, int64(0), *dto.CallCount)
	require.NotNil(t, dto.PricePerCallMillis)
	require.Equal(t, int64(0), *dto.PricePerCallMillis)
}

// TestToAPIUsageLogPayerIsOrg 用户面 P5 组织付款徽标（spec §9.3）：只投影布尔
// payer_is_org，**绝不**透出 payer_id（"不泄露 org id"）；个人付款行恒 false。
func TestToAPIUsageLogPayerIsOrg(t *testing.T) {
	personal := toAPIUsageLog(&domain.UsageLog{ID: 1})
	require.NotNil(t, personal.PayerIsOrg)
	require.False(t, *personal.PayerIsOrg, "PayerKind=nil ⇒ 个人付款（false，不是缺键）")
	raw, err := json.Marshal(personal)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"payer_is_org":false`)

	kind, orgID := domain.PayerKindOrg, int64(77)
	org := toAPIUsageLog(&domain.UsageLog{ID: 2, PayerKind: &kind, PayerID: &orgID})
	require.NotNil(t, org.PayerIsOrg)
	require.True(t, *org.PayerIsOrg)
	raw, err = json.Marshal(org)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"payer_is_org":true`)
	require.NotContains(t, string(raw), "payer_id", "徽标绝不透出组织 id（只显示「组织」）")
	require.NotContains(t, string(raw), `"77"`, "组织 id 不得出现在响应字节里")
}
