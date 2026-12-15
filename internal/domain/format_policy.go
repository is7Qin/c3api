// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"slices"

	"github.com/is7qin/c3api/internal/credential"
)

// allowedFormats 是格式白名单的唯一真值：凭据类型 → 允许的请求格式（规范序：
// chat / responses / responses-ws / images / search / anthropic / gemini）。
//
// gemini 只在 api_key 与 custom 两行（spec chat-to-gemini §4.2）：它是**上游
// 格式**（/v1beta/models/{model}:generateContent），需要逐模型路径与直连端点；
// 生态类型（responses-special/codex-oauth/codex-pat/siwc）的固定端点是 Responses
// 面，BPS/SIWC 的 SDK 只跑 Responses/WS，故这些行显式不含。SIWC 的画像更窄：
// 平台面（api.openai.com/v1）没有 images/search 端点语义（spec §2 非目标），所以它
// **只**有 Responses 两种格式——images/search 在选号阶段就被格式门挡掉。
//
// 一张表，两种视图——不是两份实现：
//   - 管理面（service 的 validateFormatsForType）问「这个类型允许哪些格式」，对
//     全量集合做逐成员判定（FormatsAllowedFor：表外类型 ok=false，必须拒绝）；
//   - 运行时格式门（scheduler 的 tplSupportsFormat / Template.FormatSupports）问
//     「这个格式对这个类型是否被额外禁止」，逐格判定（FormatAllowedFor：表外类型
//     放行，因为"没有政策行"等于"没有额外限制"）。
//
// 判据是**是否共享同一个数据源**：共享本表 ⇒ 视图；谁把 BPS 行换回格式字面量，
// 谁就把它变回重复实现（TestBPSFormatGateSites 抓调用点，TestFormatPolicyMatrix
// 抓每一格）。
var allowedFormats = map[credential.Type][]RequestFormat{
	credential.TypeAPIKey: {
		FormatOpenAIChat,
		FormatOpenAIResponses,
		FormatOpenAIResponsesWS,
		FormatOpenAIImages,
		FormatOpenAISearch,
		FormatAnthropic,
		// gemini 上游（spec chat-to-gemini §4.2）：静态 key 直连 v1beta 端点。
		FormatGemini,
	},
	credential.TypeCustom: {
		FormatOpenAIChat,
		FormatOpenAIResponses,
		FormatOpenAIResponsesWS,
		FormatOpenAIImages,
		FormatOpenAISearch,
		FormatAnthropic,
		// gemini 上游需要逐模型路径 + 自定义端点，只有 custom 能表达。
		FormatGemini,
	},
	credential.TypeResponsesSpecial: {
		FormatOpenAIResponses,
		FormatOpenAIResponsesWS,
		FormatOpenAIImages,
		FormatOpenAISearch,
	},
	credential.TypeCodexOAuth: {
		FormatOpenAIResponses,
		FormatOpenAIResponsesWS,
		FormatOpenAIImages,
		FormatOpenAISearch,
	},
	credential.TypeCodexPAT: {
		FormatOpenAIResponses,
		FormatOpenAIResponsesWS,
		FormatOpenAIImages,
		FormatOpenAISearch,
	},
	credential.TypeBPS: {
		FormatOpenAIResponses,
		FormatOpenAIResponsesWS,
	},
	// SIWC 走 OpenAI 平台面：只有 Responses 两种格式（images/search/usage 在平台面
	// 上没有同构端点，spec §2 非目标 ⇒ 由本表挡在选号阶段，而不是等到上游 404）。
	credential.TypeSIWC: {
		FormatOpenAIResponses,
		FormatOpenAIResponsesWS,
	},
}

// FormatsAllowedFor 返回该类型允许的格式（规范序）与「类型在表内」。
//
// 返回**副本**：调用方（管理面校验）改不动权威表。ok=false 表示类型不在表内
// （非法/未知/表外历史值），此时返回 nil。调用方必须显式处理 !ok——丢掉它把 nil
// 交给循环就是「零次迭代 = 放行任意格式」。
//
// 调用点在管理面（service 的模板校验：站点 1 逐模板、站点 2 单次），不在请求/
// 路由编译热路径。返回副本是为了让调用方改不动权威表；**不要**为了省这一次复制
// 把它引入 buildRoutes 的三层循环——那里的判定必须走 FormatAllowedFor /
// BPSFormatsOnly（直接读表行，零分配）。
func FormatsAllowedFor(t credential.Type) ([]RequestFormat, bool) {
	allowed, ok := allowedFormats[t]
	if !ok {
		return nil, false
	}
	return slices.Clone(allowed), true
}

// FormatAllowedFor reports whether type t may serve format f under the
// per-Type policy row. **表外类型（未知/未注册/模板未设）一律返回 true（放行）**。
//
// 为什么 !ok 必须放行：它是**运行时格式门**（buildRoutes 的模板过滤、
// Template.FormatSupports）的判据，问的是"这个类型是否额外禁止某个格式"。表外类型
// 没有任何已声明的政策行 ⇒ 没有可施加的额外限制 ⇒ 放行，与 BPS 门落地之前
// `IsBPS()==false` 的既有语义逐字节一致。把 !ok 写成拒绝会静默改变历史语义：
// 手工夹具与历史行里的模板可以没有 credential_type（tpl(8,…) 那类），它们此前
// 从不被格式门拒绝。**表外 ≠ 非法**在这里是被承认的状态，合法性由 credential.Type.Valid
// 与 filterCandidates 单独判定（那里拒绝非法类型，与本函数无关）。
//
// 本函数在 Template.FormatSupports 里被 buildRoutes 逐账号 × 模型 × 格式调用，故
// **直接读表行、零分配**（不许内部转调 FormatsAllowedFor——那会每次分配一份副本；
// 也不许返回切片让调用方自己 Contains：调用点会重新长出格式字面量）。
func FormatAllowedFor(t credential.Type, f RequestFormat) bool {
	allowed, ok := allowedFormats[t]
	if !ok {
		return true // 表外类型：无政策行 ⇒ 不施加额外限制（见上方注释，单测钉住）
	}
	return slices.Contains(allowed, f)
}

// BPSFormatsOnly reports the format gate for the BPS provider: BPS serves only
// the two standard Responses formats. The implementation is a subset test
// against the BPS row of allowedFormats — 不许出现格式字面量，否则它就是这张表
// 的第 N 份副本。
func BPSFormatsOnly(formats []RequestFormat) bool {
	allowed := allowedFormats[credential.TypeBPS] // 直接读表行：不复制（热路径）
	for _, f := range formats {
		if !slices.Contains(allowed, f) {
			return false
		}
	}
	return true
}

// RoutableFormats 返回 buildRoutes 建路由索引用的 7 个格式，每次返回新切片：
// 凡**能被选号**的请求格式都在本表内，一视同仁（`openai-search` 曾是唯一的例外，
// 它此前按 responses 桶选号 ⇒ 只声明 responses 的模板（siwc/BPS）会被 search 选中）。
//
// 本表只回答「哪些格式进路由索引」，**不**回答「哪类模板能服务它」：格式能力判据
// **唯一**是 domain.FormatAllowedFor（逐 Type 政策行）× 模板的 SupportedFormats，
// Template.FormatSupports（逐模型）与 tplSupportsFormat（blanket 特例）两处共用它。
// **不新增第三处判据**——siwc/BPS 的 search 正是靠政策行挡掉，而不是靠本表。
//
// gemini（spec chat-to-gemini §4.2 第 6 个）**必须**进本表：上游侧一切选号/路由/
// 账号并发都按「请求格式」分桶，gemini 上游若不可路由就永远选不到账号。
//
// gemini **同时**是客户端协议：`/v1beta/models/{model}:{action}`（spec
// gemini-client-chat T1 + gemini-native-passthrough §5.1）与本表这一项是同一个
// 格式值，所以「gemini 作客户端」的直通选号也走这里。`p.callers[FormatGemini]`
// 已有原生直通调用器，`caller.go` 的 `route.caller == nil` fail-closed 守卫仍在
// （通用防线，防将来新增格式漏注册），但**不再是** gemini 客户端的常规路径。
func RoutableFormats() []RequestFormat {
	return []RequestFormat{
		FormatOpenAIChat,
		FormatOpenAIResponses,
		FormatOpenAIResponsesWS,
		FormatOpenAIImages,
		FormatOpenAISearch,
		FormatAnthropic,
		FormatGemini,
	}
}
