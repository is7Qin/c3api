// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

// 本文件是**上游响应声明**的唯一判定表（spec probe-decl-classify §3 D1）。
//
// 判定的输入只有上游响应给出的结构化事实：观察到的 wire 状态、是否显式声明
// 失败、两个封闭族键（嵌套/顶层 code 与嵌套 type）、时间界存在位。没有任何
// 自由文本（message/param/表外值一起丢弃），因此分类结果是固定词表内的常量。
//
// 边：本文件只依赖 stdlib（实际上零 import）——它是 domain 里的纯判定函数，
// 不新增任何架构边，也不认识 HTTP/gjson（提取层在 internal/probe/decl.go）。

// UpstreamDecl 是一次**上游响应**对失败给出的结构化声明（不含自由文本）。
//
// 范围：只覆盖「上游响应里的声明」；service 的准入/凭据早退/输入校验不在此表。
type UpstreamDecl struct {
	// Status 观察到的 wire 状态；0 = 没拿到响应。每个 lane 必须传真实状态：
	// 有声明却填 0 会被优先级序 1 判成传输失败。
	Status int
	// Declared 上游显式声明失败（event:error / response.failed / 200 错误信封）。
	Declared bool
	// Type/Code 仅嵌套 type 与嵌套/顶层 code（**绝不取** data.type 作族判据，
	// 因为 `type:"error"` 是标记不是族）；只用于分类，永不进 Detail。
	Type, Code string
	// RetryAfter 时间界存在位（Retry-After 头或 error.headers.retry-after*）。
	RetryAfter bool
}

// UpstreamDeclClass 是声明分类（8 值，首中即定）。
type UpstreamDeclClass uint8

const (
	DeclNone        UpstreamDeclClass = iota // 200 且无声明：lane 落 NoUsableOutput / StreamFailed
	DeclTransport                            // status == 0
	DeclRedirect                             // 3xx
	DeclCredential                           // 401/403 或凭据族
	DeclNotFound                             // 404 或端点/模型族
	DeclRateLimited                          // 容量/背压族，或无族键但有时间界，或裸 429
	DeclRejected                             // 请求/策略族，或其余 4xx
	DeclUpstream                             // 端点故障族 / 裸声明 / 5xx / 2xx≠200
)

// 族表（**唯一 exact-match 清单，禁止 glob/Contains/正则**；小写 snake）。
//
// 5 张表是包级字面量：`probe_decl_test.go` 直接解析这些字面量做自检（键均为
// 小写 snake、无重复、每族至少一个键、族总数恰 5）。新增族键只能改这里。
var (
	// declCapacityCodes 容量/背压族：瞬态，重试可能成功（availability unknown）。
	//
	// `subscription_sharing_usage_limit_exceeded`（SIWC 订阅共享额度耗尽）是**实测**
	// 的配额码（spec-siwc-quota-error-semantics F2）：上游把它包在 `200 + event:error`
	// 里、自带 `type:"invalid_request_error"`，所以族序必须让它先于请求族被看到（见
	// Class 的排序约束）。它与 SDK 的配额族（`upstreamQuotaStatusCodes`）的差集由
	// usage_face_gate_test.go 双向钉住。
	declCapacityCodes = map[string]struct{}{
		"rate_limit":                                {},
		"rate_limit_exceeded":                       {},
		"rate_limit_error":                          {},
		"too_many_requests":                         {},
		"overloaded_error":                          {},
		"service_unavailable_error":                 {},
		"server_is_overloaded":                      {},
		"insufficient_quota":                        {},
		"billing_hard_limit_reached":                {},
		"usage_not_included":                        {},
		"subscription_sharing_usage_limit_exceeded": {},
	}
	// declCredentialCodes 凭据族：账号/密钥的确定性事实（availability false）。
	declCredentialCodes = map[string]struct{}{
		"authentication_error": {},
		"invalid_api_key":      {},
		"permission_error":     {},
		"permission_denied":    {},
		"account_deactivated":  {},
	}
	// declEndpointCodes 端点/模型族：base_url 或模型名的确定性事实。
	declEndpointCodes = map[string]struct{}{
		"model_not_found":     {},
		"not_found_error":     {},
		"unsupported_model":   {},
		"model_not_supported": {},
	}
	// declRequestCodes 请求/策略族：请求本身被拒（重试同样会被拒）。
	declRequestCodes = map[string]struct{}{
		"invalid_request_error":    {},
		"content_policy_violation": {},
		"request_too_large":        {},
		"invalid_prompt":           {},
		"context_length_exceeded":  {},
	}
	// declServerCodes 端点故障族：上游自身故障（availability false）。
	declServerCodes = map[string]struct{}{
		"server_error":   {},
		"api_error":      {},
		"internal_error": {},
	}
)

// Class 按固定优先级（严格按序、首中即定）给出声明分类。
//
// 四条排序约束是刻意的：
//   - **族键优先于时间界**（序 5–8 先于序 9）：`500 + model_not_found +
//     Retry-After` 仍是端点/模型事实，不被重试提示改写成限流；
//   - **状态先于族**（序 2–4 先于序 5–8）：`403 + invalid_request_error` 是凭据
//     事实，`404 + invalid_request_error` 是端点事实；
//   - **容量族先于请求族**（序 7 与序 8 的交换）：容量族的**类型**是上游自报的限流
//     事实（`rate_limit_error` 等），比泛型的 `invalid_request_error` 信息更具体；
//     而限流结论**更不严厉**（unknown 可重试，不是 false 的「请求被拒」），符合下面
//     那条「信息更少不得改写成更严厉的结论」。实测形状就是两者同时出现：
//     `{code:"subscription_sharing_usage_limit_exceeded", type:"invalid_request_error"}`
//     ——族序不前移，具体配额码永远输给泛型类型。**已知副作用**：`familyHit` 两侧都
//     认 `Type`，因此 `{code:"content_policy_violation", type:"rate_limit_error"}`
//     会从 rejected 翻成 rate-limited；本仓接受（类型是上游自报的限流事实），
//     反例断言在 `probe_decl_test.go` 的 TestUpstreamDeclClassTable 里（防止下一个人
//     误以为是无序漂移）。
//   - **族键先于 429、裸声明后于 429**（序 10 与序 11 的拆分排序）：`429 +
//     some_unknown_code` 仍是限流事实——信息更少的裸声明不得把它改写成更严厉的
//     `upstream error`/false；但 `429 + server_error` 是上游自报的端点故障，
//     已识别的族键永远先于 429（与序 5–8 同理）。
func (d UpstreamDecl) Class() UpstreamDeclClass {
	switch {
	case d.Status == 0:
		return DeclTransport
	case d.Status >= 300 && d.Status <= 399:
		return DeclRedirect
	case d.Status == 401 || d.Status == 403:
		return DeclCredential
	case d.Status == 404:
		return DeclNotFound
	case d.familyHit(declCredentialCodes):
		return DeclCredential
	case d.familyHit(declEndpointCodes):
		return DeclNotFound
	case d.familyHit(declCapacityCodes):
		return DeclRateLimited
	case d.familyHit(declRequestCodes):
		return DeclRejected
	case d.RetryAfter && (d.Declared || d.Status != 200):
		// 族键都未命中时的兜底：时间界说明「稍后再试」。成功响应（200 且无声明）
		// 上的 Retry-After 只是限流提示，不得把「无可用输出」改写成限流。
		return DeclRateLimited
	case d.familyHit(declServerCodes):
		// 序 11 的**族键**半边：已识别的端点故障族先于 429（`429 + server_error`
		// 是上游自报的端点故障，不是限流）。
		return DeclUpstream
	case d.Status == 429:
		// 序 10 先于序 11 的**裸声明**半边：429 是上游的限流事实，无族键的声明
		// 不得把它覆盖成 `upstream error`/false（信息更少 ⇒ 结论不得更严厉）。
		return DeclRateLimited
	case d.Declared:
		// 裸声明（无族键、无时间界）归端点故障族：与 5xx 同一结论（availability
		// false），这是 owner 裁决（spec §6 U6）。
		return DeclUpstream
	case d.Status >= 400 && d.Status <= 499:
		return DeclRejected
	case d.Status >= 500:
		return DeclUpstream
	case d.Status == 200:
		return DeclNone
	default:
		// 1xx 与 2xx≠200：保持 upstream error（不破「codex 新格式结论顺序」）。
		return DeclUpstream
	}
}

// familyHit 判断封闭族表是否命中：只比较 Code 与 Type 两个族键（exact match）。
func (d UpstreamDecl) familyHit(table map[string]struct{}) bool {
	if _, ok := table[d.Code]; ok {
		return true
	}
	_, ok := table[d.Type]
	return ok
}

// ProbeError 把分类投影成既有 ProbeError* 常量——这是 class → 固定文案的**唯一**
// 投影。DeclNone 返回 ""（lane 必须立刻转 NoUsableOutput / StreamFailed）：空串
// 只会出现在「200 且无声明」，绝不出现在有事实可判的失败上。
func (d UpstreamDecl) ProbeError() string {
	switch d.Class() {
	case DeclNone:
		return ""
	case DeclTransport:
		return ProbeErrorRequestFailed
	case DeclRedirect:
		return ProbeErrorUpstreamRedirect
	case DeclCredential:
		return ProbeErrorUpstreamAuth
	case DeclNotFound:
		return ProbeErrorUpstreamNotFound
	case DeclRateLimited:
		return ProbeErrorUpstreamRateLimit
	case DeclRejected:
		return ProbeErrorUpstreamRejected
	default: // DeclUpstream
		return ProbeErrorUpstream
	}
}
