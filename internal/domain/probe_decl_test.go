// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUpstreamDeclKnownFamily(t *testing.T) {
	require.Equal(t, DeclNone, (UpstreamDecl{Status: 403}).KnownFamily())
	for _, tc := range []struct {
		code, typ string
		want      UpstreamDeclClass
	}{
		{"permission_denied", "", DeclCredential},
		{"model_not_found", "", DeclNotFound},
		{"usage_limit_reached", "invalid_request_error", DeclRateLimited},
		{"usage_not_included", "invalid_request_error", DeclNotIncluded},
		{"", "invalid_request_error", DeclRejected},
		{"server_error", "", DeclUpstream},
		{"SERVER_ERROR", "error", DeclNone},
	} {
		d := UpstreamDecl{Status: 403, Declared: true, RetryAfter: true, Code: tc.code, Type: tc.typ}
		require.Equal(t, tc.want, d.KnownFamily(), "%+v", d)
	}
	require.Equal(t, DeclCredential, (UpstreamDecl{Status: 403, Code: "server_error"}).Class())
	require.Equal(t, DeclRateLimited, (UpstreamDecl{Status: 500, Code: "server_error", RetryAfter: true}).Class())
}

// TestUpstreamDeclClassTable 逐行钉住 UpstreamDecl 的 16 条优先序（首中即定）。
//
// 每一行都对应一个「做错就静默漂一格」的具体错误：
//   - 序 5–9 被挪到序 10 之后 ⇒ A15/A16/A17 红（族键被时间界改写）；
//   - 序 10 漏掉 `Declared || Status != 200` ⇒ A9 的对照（B21）失去保护，
//     成功体上的 Retry-After 会把「无可用输出」改写成限流；
//   - 序 11 被挪到序 12 的裸声明半边之后 ⇒ A24 红（429 + 未识别声明会被改写成
//     upstream error/false）；
//   - 序 12 的族键半边被挪到序 11 之后 ⇒ A25 红（429 + server_error 被写成限流）；
//   - 序 10 被收紧成 `Status > 499` ⇒ A26 红（`400 + 时间界` 回落成 rejected/false）；
//   - 容量族被挪回请求族之后 ⇒ 两行同时红：`siwc-quota-code-beats-generic-request-type`
//     （配额码自带 `type:"invalid_request_error"` 时被泛型类型抢走）与
//     `capacity-type-beats-request-code`（D6 的反例：结论从 rejected 翻成 rate-limited
//     是**已裁决**的行为，不是漂移）；
//   - 裸声明漏进 DeclNone ⇒ A8 红（unknown 而不是 false）；
//   - `Type=="error"` 被当成族键 ⇒ A7 红。
func TestUpstreamDeclClassTable(t *testing.T) {
	cases := []struct {
		name      string
		decl      UpstreamDecl
		wantClass UpstreamDeclClass
		wantError string
		// availability 为空表示该行不出结论（DeclNone），不参与投影断言。
		availability string
	}{
		// 生产样例：200 + 流内声明过载 + retry-after。
		{"overload-envelope-with-retry-after", UpstreamDecl{Status: 200, Declared: true,
			Type: "service_unavailable_error", Code: "server_is_overloaded", RetryAfter: true},
			DeclRateLimited, ProbeErrorUpstreamRateLimit, ProbeConditionStatusUnknown},
		{"capacity-family-without-retry-after", UpstreamDecl{Status: 200, Declared: true,
			Type: "service_unavailable_error", Code: "server_is_overloaded"},
			DeclRateLimited, ProbeErrorUpstreamRateLimit, ProbeConditionStatusUnknown},
		{"time-bound-covers-5xx-without-family", UpstreamDecl{Status: 503, RetryAfter: true},
			DeclRateLimited, ProbeErrorUpstreamRateLimit, ProbeConditionStatusUnknown},
		{"bare-5xx-stays-upstream", UpstreamDecl{Status: 503},
			DeclUpstream, ProbeErrorUpstream, ProbeConditionStatusFalse},
		{"credential-family-beats-200", UpstreamDecl{Status: 200, Declared: true,
			Type: "authentication_error"},
			DeclCredential, ProbeErrorUpstreamAuth, ProbeConditionStatusFalse},
		{"top-level-code-path", UpstreamDecl{Status: 200, Declared: true, Code: "rate_limit_exceeded"},
			DeclRateLimited, ProbeErrorUpstreamRateLimit, ProbeConditionStatusUnknown},
		// 陷阱回归：Type=="error" 是标记而不是族键。
		{"type-error-is-a-marker-not-a-family", UpstreamDecl{Status: 200, Declared: true,
			Type: "error", Code: "invalid_request_error"},
			DeclRejected, ProbeErrorUpstreamRejected, ProbeConditionStatusFalse},
		{"bare-declaration-is-upstream", UpstreamDecl{Status: 200, Declared: true},
			DeclUpstream, ProbeErrorUpstream, ProbeConditionStatusFalse},
		{"200-without-declaration-is-none", UpstreamDecl{Status: 200},
			DeclNone, "", ""},
		{"status-beats-family-401", UpstreamDecl{Status: 401, Code: "invalid_api_key"},
			DeclCredential, ProbeErrorUpstreamAuth, ProbeConditionStatusFalse},
		{"429-without-family-or-time-bound", UpstreamDecl{Status: 429, RetryAfter: true},
			DeclRateLimited, ProbeErrorUpstreamRateLimit, ProbeConditionStatusUnknown},
		{"not-found-status", UpstreamDecl{Status: 404, Type: "not_found_error"},
			DeclNotFound, ProbeErrorUpstreamNotFound, ProbeConditionStatusFalse},
		{"model-family-beats-500", UpstreamDecl{Status: 500, Code: "model_not_found"},
			DeclNotFound, ProbeErrorUpstreamNotFound, ProbeConditionStatusFalse},
		{"transport-without-response", UpstreamDecl{},
			DeclTransport, ProbeErrorRequestFailed, ProbeConditionStatusUnknown},
		// 族 > 时间界：500 + 模型族 + retry-after 仍是端点事实。
		{"family-beats-time-bound", UpstreamDecl{Status: 500, Code: "model_not_found", RetryAfter: true},
			DeclNotFound, ProbeErrorUpstreamNotFound, ProbeConditionStatusFalse},
		{"status-and-credential-family-beat-time-bound", UpstreamDecl{Status: 401, Declared: true,
			Type: "authentication_error", RetryAfter: true},
			DeclCredential, ProbeErrorUpstreamAuth, ProbeConditionStatusFalse},
		{"capacity-family-beats-502", UpstreamDecl{Status: 502, Code: "service_unavailable_error", RetryAfter: true},
			DeclRateLimited, ProbeErrorUpstreamRateLimit, ProbeConditionStatusUnknown},
		{"2xx-other-than-200-never-empty", UpstreamDecl{Status: 201},
			DeclUpstream, ProbeErrorUpstream, ProbeConditionStatusFalse},
		{"quota-exhaustion-is-transient", UpstreamDecl{Status: 200, Code: "insufficient_quota"},
			DeclRateLimited, ProbeErrorUpstreamRateLimit, ProbeConditionStatusUnknown},
		// spec-siwc-quota-error-semantics F2 的**线上原文形状**：配额码 + 上游自报的
		// 泛型 `type:"invalid_request_error"` 同时出现。族序若把请求族放在容量族
		// 之前，这一行会回落成 rejected/false（把「额度耗尽」写成「请求被拒」）。
		{"siwc-quota-code-beats-generic-request-type", UpstreamDecl{Status: 200, Declared: true,
			Code: "subscription_sharing_usage_limit_exceeded", Type: "invalid_request_error"},
			DeclRateLimited, ProbeErrorUpstreamRateLimit, ProbeConditionStatusUnknown},
		// `usage_limit_reached` 是 ChatGPT 计划额度用尽：与 SDK 配额族同源，因此
		// **数据面归因 429** 与**探测归类 rate-limited/unknown** 必须两面同时成立。
		{"usage-limit-reached-is-capacity", UpstreamDecl{Status: 200, Declared: true,
			Code: "usage_limit_reached", Type: "invalid_request_error"},
			DeclRateLimited, ProbeErrorUpstreamRateLimit, ProbeConditionStatusUnknown},
		// 计划未含该模型：**独立分类**。不是限流（重试不会变，文案也不得说
		// `rate limited`），也不是「请求被拒」（上游拒的是计划，不是这一次请求）。
		// 上游实测同样把它包在泛型 `type:"invalid_request_error"` 里 ⇒ 族序必须前移。
		{"usage-not-included-is-a-plan-fact", UpstreamDecl{Status: 200, Declared: true,
			Code: "usage_not_included", Type: "invalid_request_error"},
			DeclNotIncluded, ProbeErrorUpstreamNotIncluded, ProbeConditionStatusUnknown},
		// D6 的**已知副作用留档**（反例，不是漂移）：`familyHit` 两侧都认 `Type`，
		// 容量族的 `rate_limit_error` 盖过请求族的具体内容码 ⇒ 结论从 rejected 翻成
		// rate-limited。本仓接受该方向（类型是上游自报的限流事实，且结论更不严厉）；
		// 这条断言存在是为了让「谁把它改回去了」变成红灯，而不是一次静默漂移。
		{"capacity-type-beats-request-code", UpstreamDecl{Status: 200, Declared: true,
			Code: "content_policy_violation", Type: "rate_limit_error"},
			DeclRateLimited, ProbeErrorUpstreamRateLimit, ProbeConditionStatusUnknown},
		{"redirect-projection", UpstreamDecl{Status: 302},
			DeclRedirect, ProbeErrorUpstreamRedirect, ProbeConditionStatusFalse},
		{"status-beats-request-family-403", UpstreamDecl{Status: 403, Code: "invalid_request_error"},
			DeclCredential, ProbeErrorUpstreamAuth, ProbeConditionStatusFalse},
		{"status-beats-request-family-404", UpstreamDecl{Status: 404, Code: "invalid_request_error"},
			DeclNotFound, ProbeErrorUpstreamNotFound, ProbeConditionStatusFalse},
		// 反例：有声明但 Status 缺失 ⇒ 序 1 命中；由 lane 保证不出现（每个 lane
		// 必须传观察到的 wire 状态）。
		{"declaration-without-status-is-transport", UpstreamDecl{Declared: true,
			Type: "authentication_error"},
			DeclTransport, ProbeErrorRequestFailed, ProbeConditionStatusUnknown},
		// 序 11 先于序 12 的**裸声明**半边：429 的限流事实不得被无族键的声明
		// 覆盖（信息更少的 429 body 不该得到更严厉的 upstream error/false）。
		{"429-beats-bare-declaration", UpstreamDecl{Status: 429, Declared: true, Code: "some_unknown_code"},
			DeclRateLimited, ProbeErrorUpstreamRateLimit, ProbeConditionStatusUnknown},
		// 序 12 的**族键**半边仍先于序 11：已识别的端点故障族盖过 429。
		{"server-family-beats-429", UpstreamDecl{Status: 429, Declared: true, Type: "server_error"},
			DeclUpstream, ProbeErrorUpstream, ProbeConditionStatusFalse},
		// A26：序 10 覆盖 4xx——`400 + 时间界`（无声明、无族键）是「稍后再试」，
		// 不是请求被拒。这是本表**唯一方向为放松**的回归保护：把它误收紧成
		// `Status > 499` 会让这一行回落成序 13 的 rejected/false，而 A 表其余
		// 各行全都不会红。302/401/404 仍由序 2/3/4 先命中（A20/A10/A12）。
		{"4xx-with-time-bound-is-transient", UpstreamDecl{Status: 400, RetryAfter: true},
			DeclRateLimited, ProbeErrorUpstreamRateLimit, ProbeConditionStatusUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.wantClass, tc.decl.Class(), "分类必须按 16 条优先序首中即定")
			require.Equal(t, tc.wantError, tc.decl.ProbeError(),
				"ProbeError 是 class → 固定文案的唯一投影")
			if tc.availability != "" {
				require.Equal(t, tc.availability, ProbeErrorAvailability(tc.decl.ProbeError()),
					"%q 的 availability 归属", tc.decl.ProbeError())
			}
			if tc.wantClass == DeclNone {
				require.Empty(t, tc.decl.ProbeError(),
					"空串只能出现在 DeclNone（lane 立刻转 NoUsableOutput/StreamFailed）")
			} else {
				require.NotEmpty(t, tc.decl.ProbeError(),
					"除 DeclNone 外每个分类都必须有非空固定文案")
			}
		})
	}
}

// declFamilyKeyPattern 是族键的文法：小写 snake（禁止 glob/大写/连字符）。
var declFamilyKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)

// TestUpstreamDeclFamilyTables 是**族表自检**：解析 probe_decl.go 的包级
// `map[string]struct{}` 字面量，断言族总数恰 6、每族至少一个键、键均为小写
// snake、族内与跨族都无重复。
//
// 为什么枚举源码：族表是「唯一 exact-match 清单」，行内重复会让分类依赖 map
// 之外的偶然性，跨族重复会让同一个键命中两个族（顺序一变结论就变）。手抄第二
// 份表做对照没有意义——要钉的是被上线的那个文件本身。
func TestUpstreamDeclFamilyTables(t *testing.T) {
	tables := declFamilyTables(t)
	require.Len(t, tables, 6, "族表恰 6 个（容量/凭据/端点/请求/端故障/计划未含）")

	owner := make(map[string]string, 32)
	for name, keys := range tables {
		require.NotEmpty(t, keys, "族 %s 至少一个键", name)
		seen := make(map[string]bool, len(keys))
		for _, key := range keys {
			require.Regexp(t, declFamilyKeyPattern, key, "族 %s 的键 %q 必须是小写 snake", name, key)
			require.False(t, seen[key], "族 %s 内键 %q 重复", name, key)
			seen[key] = true
			if prev, ok := owner[key]; ok {
				t.Fatalf("键 %q 同时出现在族 %s 与 %s（分类会随顺序漂移）", key, prev, name)
			}
			owner[key] = name
		}
	}

	// 全部 29 个族键的落位（spec §3 D1 的族表逐字）：这是族表的**全量** pin，
	// 任何键被搬到别的族、被删、或被改名都会在此报红。行为面（键命中后的分类）
	// 由 TestUpstreamDeclClassTable 覆盖。
	require.Len(t, owner, 29, "族键总数恰 29（11 容量 + 5 凭据 + 4 端点 + 5 请求 + 3 端故障 + 1 计划未含族）")
	for _, want := range []struct {
		key    string
		family string
	}{
		{"rate_limit", "declCapacityCodes"},
		{"rate_limit_exceeded", "declCapacityCodes"},
		{"rate_limit_error", "declCapacityCodes"},
		{"too_many_requests", "declCapacityCodes"},
		{"overloaded_error", "declCapacityCodes"},
		{"service_unavailable_error", "declCapacityCodes"},
		{"server_is_overloaded", "declCapacityCodes"},
		{"insufficient_quota", "declCapacityCodes"},
		{"billing_hard_limit_reached", "declCapacityCodes"},
		{"usage_limit_reached", "declCapacityCodes"},
		{"subscription_sharing_usage_limit_exceeded", "declCapacityCodes"},
		{"authentication_error", "declCredentialCodes"},
		{"invalid_api_key", "declCredentialCodes"},
		{"permission_error", "declCredentialCodes"},
		{"permission_denied", "declCredentialCodes"},
		{"account_deactivated", "declCredentialCodes"},
		{"model_not_found", "declEndpointCodes"},
		{"not_found_error", "declEndpointCodes"},
		{"unsupported_model", "declEndpointCodes"},
		{"model_not_supported", "declEndpointCodes"},
		{"invalid_request_error", "declRequestCodes"},
		{"content_policy_violation", "declRequestCodes"},
		{"request_too_large", "declRequestCodes"},
		{"invalid_prompt", "declRequestCodes"},
		{"context_length_exceeded", "declRequestCodes"},
		{"server_error", "declServerCodes"},
		{"api_error", "declServerCodes"},
		{"internal_error", "declServerCodes"},
		{"usage_not_included", "declNotIncludedCodes"},
	} {
		require.Equal(t, want.family, owner[want.key], "族键 %q 必须落在 %s", want.key, want.family)
	}
}

// declFamilyTables 解析 probe_decl.go 的包级 `map[string]struct{}` 字面量，
// 返回「变量名 → 键列表」。表名与键都在这里读出来，不另手写第二份词表。
func declFamilyTables(t *testing.T) map[string][]string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "probe_decl.go", nil, 0)
	require.NoError(t, err, "probe_decl.go 必须可解析（本用例与被测文件同目录）")

	tables := make(map[string][]string, 6)
	ast.Inspect(f, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if i >= len(spec.Values) {
				continue
			}
			lit, ok := spec.Values[i].(*ast.CompositeLit)
			if !ok {
				continue
			}
			// `var x = map[string]struct{}{...}` 的 ValueSpec.Type 是 nil，类型
			// 只在字面量上（显式 `var x map[string]struct{} = ...` 则相反）。
			typ := spec.Type
			if typ == nil {
				typ = lit.Type
			}
			if !isStructSetMap(typ) {
				continue
			}
			keys := make([]string, 0, len(lit.Elts))
			for _, elt := range lit.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, ok := kv.Key.(*ast.BasicLit)
				if !ok || key.Kind != token.STRING {
					continue
				}
				value, uerr := strconv.Unquote(key.Value)
				require.NoError(t, uerr, "%s 的族键必须是可解析的字符串字面量", name.Name)
				keys = append(keys, value)
			}
			tables[name.Name] = keys
		}
		return true
	})
	return tables
}

// isStructSetMap 判断类型是否是 `map[string]struct{}`（族表的唯一形态）。
func isStructSetMap(expr ast.Expr) bool {
	m, ok := expr.(*ast.MapType)
	if !ok {
		return false
	}
	key, ok := m.Key.(*ast.Ident)
	if !ok || key.Name != "string" {
		return false
	}
	value, ok := m.Value.(*ast.StructType)
	return ok && value.Fields != nil && len(value.Fields.List) == 0
}

// TestProbeDeclFeedsAvailabilityAndAssertion 钉住声明分类在规则判定面的**后果**
// （spec §4 C2a/C2c）：可达性规则的断言就是可用性，因此「凭据被拒」与「裸声明
// （端点故障族）」都会显式否证账号（false/false），而容量族只落 unknown——后者
// 是「这次没测出来」，拿它否证账号会制造一批看起来坏掉的账号。
func TestProbeDeclFeedsAvailabilityAndAssertion(t *testing.T) {
	cases := []struct {
		name             string
		errorClass       string
		wantAvailability string
	}{
		{"credential-family", ProbeErrorUpstreamAuth, ProbeConditionStatusFalse},
		{"bare-declaration-否证账号", ProbeErrorUpstream, ProbeConditionStatusFalse},
		{"capacity-family-只是没测出来", ProbeErrorUpstreamRateLimit, ProbeConditionStatusUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := Observe(ProbeRule{Kind: ProbeKindReachability},
				ProbeResult{Success: false, Error: tc.errorClass}, ProbeRuleState{})
			require.Equal(t, tc.wantAvailability, o.AvailabilityStatus)
			require.Equal(t, tc.wantAvailability, o.AssertionStatus, "可达性规则的断言就是可用性")
			require.Equal(t, tc.errorClass, o.ErrorClass, "error_class 原样落库（白名单文案）")
			require.Equal(t, 1, o.ConsecutiveFailures)
			require.Zero(t, o.ConsecutiveAnswerFailures, "非 answer 规则不推进答错计数")
		})
	}
}
