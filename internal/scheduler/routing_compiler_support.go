// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"encoding/binary"
	"slices"

	"github.com/is7qin/c3api/internal/domain"
)

func qualityClassHexForWithOp(format domain.RequestFormat, model string, op domain.OperationTag) string {
	ck := callerKindForFormat(format)
	if ck == "" || op == "" {
		return ""
	}
	id, err := domain.QualityClassID(ck, format, model, op)
	if err != nil {
		return ""
	}
	return domain.QualityClassIDHex(id)
}

// formatSpec is the single per-RequestFormat dispatch record: it binds the
// canonical caller kind and the operation(s) a format maps to. One table,
// consulted by callerKindForFormat (quality class), operationTagForFormat
// (route class / RouteRef) and operationTagsForFormat (compile fan-out), so the
// three views cannot drift apart.
type formatSpec struct {
	callerKind      domain.CallerKind
	operation       domain.OperationTag   // primary op ("" = unsupported format)
	extraOperations []domain.OperationTag // additional compile ops (images edits)
}

var formatSpecs = map[domain.RequestFormat]formatSpec{
	domain.FormatOpenAIChat:        {callerKind: domain.CallerChat, operation: domain.OpChatCompletions},
	domain.FormatOpenAIResponses:   {callerKind: domain.CallerResponses, operation: domain.OpResponses},
	domain.FormatOpenAIResponsesWS: {callerKind: domain.CallerWS, operation: domain.OpResponsesWS},
	domain.FormatAnthropic:         {callerKind: domain.CallerAnthropic, operation: domain.OpAnthropicMessages},
	domain.FormatOpenAIImages:      {callerKind: domain.CallerImages, operation: domain.OpImagesGenerations, extraOperations: []domain.OperationTag{domain.OpImagesEdits}},
	domain.FormatOpenAISearch:      {callerKind: domain.CallerSearch, operation: domain.OpSearch},
	// gemini 作为**上游**目标（spec chat-to-gemini）：本表是「格式 ⇒ caller kind +
	// 上游动作」的唯一派发表，编译车道按它的 operation 扇出 route class，选号时
	// `RouteRefFor` 也按它填 OperationTag。缺这一条 ⇒ gemini 格式不编译任何路由，
	// 转换目标选号恒 ErrFormatUnavailable（404）。
	//
	// callerKind 取 CallerConverted：本表的 callerKind 同时是 `QualityClassID` 的
	// caller 输入（编译身份的一部分），**不是**「这条请求有没有直通车道」的判据。
	// gemini 有原生直通 caller（proxy 的 `geminiNativeCaller`），但 spec §5.2 冻结
	// 「不加新 CallerCategory」⇒ 直通与转换两条车道记录同一类，车道差异只经日志字段
	// `gemini_lane=native|converted` 表达（`caller_gemini.go` 的
	// `geminiNativeBaseOutcome` 与本表逐字一致，由 proxy 的
	// `TestGeminiLaneIdentityUnchanged` 遍历 12 方向钉住）。
	domain.FormatGemini: {callerKind: domain.CallerConverted, operation: domain.OpGeminiGenerate},
}

func callerKindForFormat(f domain.RequestFormat) domain.CallerKind {
	return formatSpecs[f].callerKind
}

// tplSupportsFormat 是**无模型**（blanket）桶的模板格式门：逐 Type 格式政策行 ∧
// SupportedFormats，与 Template.FormatSupports 的 ①② 两步共用同一个判据
// （domain.FormatAllowedFor），故两条路径不可能分叉。
//
// 这里此前写的是「BPS 通道谓词 ∧ 切片版政策判定」：
// blanket 分支只调本函数，于是 responses-special 的格式行在"无 model"桶上不生效
// （需要一条违反写面策略的历史行才可达，但既然发现就修）。改法是把逐 Type 判定
// 交给政策表的单格视图，判据只剩数据源一处。
func tplSupportsFormat(tpl *domain.Template, format domain.RequestFormat) bool {
	if !domain.FormatAllowedFor(tpl.CredentialType, format) {
		return false
	}
	return slices.Contains(tpl.SupportedFormats, format)
}

func candidateIdentityFingerprint(fingerprint string, accountID int64) domain.CandidateFingerprintVal {
	if fingerprint != "" {
		if v, err := domain.HexToID(fingerprint); err == nil {
			return domain.CandidateFingerprintVal(v)
		}
	}
	var b [32]byte
	binary.BigEndian.PutUint64(b[:8], uint64(accountID))
	return domain.CandidateFingerprintVal(b)
}
