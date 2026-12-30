// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"fmt"

	"github.com/is7qin/c3api/internal/api"
)

// AttemptID is a per-attempt identifier. Dispatched metadata
// (RouteClassID/QualityClassID/Fingerprint/Lane/Generation/IdentityRevision)
// is plan-canonical: it comes from the api.Attempt recorded by
// ReserveAttempt (pipelineBase), never from placeholder values.
type AttemptID string

func (a AttemptID) Validate() error {
	if a == "" {
		return fmt.Errorf("AttemptID empty")
	}
	return nil
}

type RouteClassID string

type CandidateFingerprint string

type QualityClassID string

type OperationTag string

// IdentityRevision is the account identity generation (K) carried by an
// attempt: the same K the plan attempt was compiled with. It is NOT the
// lifecycle token (C), which only fences client writes.
type IdentityRevision int64

type LaneID string

const (
	LanePrimary  LaneID = "primary"
	LaneExplore  LaneID = "explore"
	LaneDegraded LaneID = "degraded"
)

func (l LaneID) Valid() bool {
	switch l {
	case LanePrimary, LaneExplore, LaneDegraded:
		return true
	}
	return false
}

type Generation int64

type CommitState int

const (
	CommitNotSent CommitState = iota
	CommitSentAmbiguous
	CommitUpstreamResponded
	CommitResponseStarted
)

func (c CommitState) String() string {
	switch c {
	case CommitNotSent:
		return "not_sent"
	case CommitSentAmbiguous:
		return "sent_ambiguous"
	case CommitUpstreamResponded:
		return "upstream_responded"
	case CommitResponseStarted:
		return "response_started"
	default:
		return "unknown"
	}
}

func (c CommitState) Valid() bool {
	switch c {
	case CommitNotSent, CommitSentAmbiguous, CommitUpstreamResponded, CommitResponseStarted:
		return true
	}
	return false
}

type AttemptResult int

const (
	ResultUnknown AttemptResult = iota
	ResultSuccess
	ResultFailed
	ResultClientCancel
	ResultLocalReject
	ResultReservationReject
)

func (r AttemptResult) Valid() bool {
	switch r {
	case ResultSuccess, ResultFailed, ResultClientCancel, ResultLocalReject, ResultReservationReject:
		return true
	}
	return false
}

func (r AttemptResult) String() string {
	switch r {
	case ResultSuccess:
		return "success"
	case ResultFailed:
		return "failed"
	case ResultClientCancel:
		return "client_cancel"
	case ResultLocalReject:
		return "local_reject"
	case ResultReservationReject:
		return "reservation_reject"
	default:
		return "unknown"
	}
}

type AttemptStatus int

type AttemptTiming struct {
	LatencyMS int64
	TTFTMS    *int64
}

type AttemptUsage struct {
	InputTokens         int64
	OutputTokens        int64
	CacheReadTokens     int64
	CacheCreationTokens int64
	// CacheCreation1hTokens 缓存写入中 1h TTL 的子集（spec 2026-12-01-cache-ttl-billing
	// R1.6）：≤ CacheCreationTokens；非 Anthropic 车道恒 0。只用于观测/质量面结构
	// 同源，**不得**进入 quality 的 Tokens 汇总（cc1h ⊆ cc，加了即双计）。
	CacheCreation1hTokens int64
	CallCount             int64
}

type CallerCategory string

const (
	CallerChat        CallerCategory = "chat"
	CallerResponses   CallerCategory = "responses"
	CallerAnthropic   CallerCategory = "anthropic"
	CallerConverted   CallerCategory = "converted"
	CallerImages      CallerCategory = "images"
	CallerImagesCodex CallerCategory = "images_codex"
	CallerCodexHTTP   CallerCategory = "codex_http"
	CallerResponsesWS CallerCategory = "responses_ws"
	CallerCodexWS     CallerCategory = "codex_ws"
	CallerSearch      CallerCategory = "search"
)

func AllCallerCategories() []CallerCategory {
	return []CallerCategory{
		CallerChat,
		CallerResponses,
		CallerAnthropic,
		CallerConverted,
		CallerImages,
		CallerImagesCodex,
		CallerCodexHTTP,
		CallerResponsesWS,
		CallerCodexWS,
		CallerSearch,
	}
}

func (c CallerCategory) Valid() bool {
	switch c {
	case CallerChat, CallerResponses, CallerAnthropic, CallerConverted, CallerImages, CallerImagesCodex, CallerCodexHTTP, CallerResponsesWS, CallerCodexWS, CallerSearch:
		return true
	}
	return false
}

type AttemptOutcome struct {
	ID             AttemptID
	RouteClassID   RouteClassID
	QualityClassID QualityClassID
	Fingerprint    CandidateFingerprint
	TemplateID     int64
	AccountID      int64
	RequestedModel string
	MappedModel    string
	CallerCategory CallerCategory
	OperationTag   OperationTag
	// IdentityRevision carries K on dispatched outcomes (plan-canonical, copied
	// from api.Attempt). Values built by the synthetic caller/WS/retry
	// constructors are a placeholder (1): those outcomes never dispatched through
	// a plan attempt, feed only the observation/wire surface, and do not take part
	// in the continuation (I,K) comparison (admitContinuation compares the
	// plan-canonical Attempt), so the placeholder cannot affect the decision.
	IdentityRevision  IdentityRevision
	Lane              LaneID
	Generation        Generation
	Commit            CommitState
	Result            AttemptResult
	HTTPStatus        AttemptStatus
	Timing            AttemptTiming
	Usage             AttemptUsage
	PreviousAttemptID *AttemptID
	Ordinal           uint8
	Terminal          bool
	HardContinuation  bool
	BusinessFrameSent bool
	IsMalformed       bool
	// AccountFatal 这次失败是**账号级**的（凭据永久失效 / 账号停用 / 工作区停用），
	// 不是请求本身有问题：换个账号这条请求通常就能成。与 Terminal 正交——
	// 已向客户端交付过字节时它仍然终态（不能撤回已发出的响应）。
	AccountFatal bool
	// RevisedInput marks the rejected dispatch whose input was changed for
	// Previous. It never permits replay of that dispatch's original body.
	RevisedInput bool
	// The dispatch failed, but local WS pressure is not a sample of account quality.
	localPressure bool
	localDelivery bool // generated response denied locally, not an upstream 502
}

func (o AttemptOutcome) inputCorrectionSource() bool {
	return o.Result == ResultFailed && o.HTTPStatus == 400 && o.Commit == CommitUpstreamResponded &&
		!o.AccountFatal && !o.HardContinuation && !o.IsMalformed && !o.BusinessFrameSent &&
		o.Usage == (AttemptUsage{}) && o.Timing.TTFTMS == nil
}

func (o AttemptOutcome) IsDispatched() bool {
	switch o.Result {
	case ResultLocalReject, ResultReservationReject, ResultUnknown:
		return false
	}
	return true
}

func (o AttemptOutcome) IsCountedForQuality() bool {
	return o.IsDispatched() && o.Result != ResultClientCancel && !o.localPressure && !o.localDelivery
}

func (o AttemptOutcome) IsFailed() bool {
	return o.IsDispatched() && o.Result == ResultFailed
}

func (o AttemptOutcome) HasPossiblyWrittenBytes() bool {
	switch o.Commit {
	case CommitResponseStarted, CommitSentAmbiguous:
		return true
	default:
		return false
	}
}

func (o AttemptOutcome) Validate() error {
	if err := o.ID.Validate(); err != nil {
		return err
	}
	if !o.Commit.Valid() {
		return fmt.Errorf("invalid CommitState %d", o.Commit)
	}
	if !o.Result.Valid() {
		return fmt.Errorf("invalid Result %d", o.Result)
	}
	if o.Result == ResultUnknown {
		return fmt.Errorf("ResultUnknown is not valid")
	}
	if o.Terminal && o.Commit == CommitNotSent && o.Result != ResultClientCancel {
		return fmt.Errorf("terminal not_sent is invalid")
	}
	// BusinessFrameSent consistency
	if o.Commit == CommitNotSent && o.BusinessFrameSent {
		return fmt.Errorf("not_sent cannot have BusinessFrameSent")
	}
	if o.Commit == CommitResponseStarted && !o.BusinessFrameSent {
		return fmt.Errorf("response_started requires BusinessFrameSent")
	}
	if o.Commit == CommitUpstreamResponded && o.BusinessFrameSent {
		return fmt.Errorf("upstream_responded cannot have BusinessFrameSent")
	}
	if o.Commit == CommitSentAmbiguous && !o.BusinessFrameSent {
		return fmt.Errorf("sent_ambiguous requires BusinessFrameSent")
	}
	// Generation / IdentityRevision >0 for dispatched (placeholder zero rejected; canonical values from routing dispatch)
	if o.IsDispatched() {
		if o.RouteClassID == "" {
			return fmt.Errorf("RouteClassID required for dispatched attempt")
		}
		if o.QualityClassID == "" {
			return fmt.Errorf("QualityClassID required for dispatched attempt")
		}
		if o.Fingerprint == "" {
			return fmt.Errorf("Fingerprint required for dispatched attempt")
		}
		if o.TemplateID == 0 {
			return fmt.Errorf("TemplateID required for dispatched attempt")
		}
		if o.AccountID == 0 {
			return fmt.Errorf("AccountID required for dispatched attempt")
		}
		if o.RequestedModel == "" {
			return fmt.Errorf("RequestedModel required for dispatched attempt")
		}
		if o.MappedModel == "" {
			return fmt.Errorf("MappedModel required for dispatched attempt")
		}
		if !o.CallerCategory.Valid() {
			return fmt.Errorf("CallerCategory required and must be valid for dispatched attempt")
		}
		if o.OperationTag == "" {
			return fmt.Errorf("OperationTag required for dispatched attempt")
		}
		if !o.Lane.Valid() {
			return fmt.Errorf("Lane required and must be valid for dispatched attempt")
		}
		if o.Ordinal == 0 {
			return fmt.Errorf("Ordinal must be >0 for dispatched attempt")
		}
		if o.Generation <= 0 {
			return fmt.Errorf("Generation must be >0")
		}
		if o.IdentityRevision <= 0 {
			return fmt.Errorf("IdentityRevision must be >0")
		}
		if o.Ordinal == 1 && o.PreviousAttemptID != nil {
			return fmt.Errorf("PreviousAttemptID must be nil for ordinal 1")
		}
		if o.Ordinal > 1 && (o.PreviousAttemptID == nil || *o.PreviousAttemptID == "") {
			return fmt.Errorf("PreviousAttemptID required for ordinal >1")
		}
	} else {
		// non-dispatched must have no dispatch metadata and status0 not_sent
		if o.RouteClassID != "" || o.QualityClassID != "" || o.Fingerprint != "" || o.TemplateID != 0 || o.AccountID != 0 || o.RequestedModel != "" || o.MappedModel != "" || o.CallerCategory != "" || o.OperationTag != "" || o.Lane != "" || o.Generation != 0 || o.IdentityRevision != 0 || o.Ordinal != 0 || o.PreviousAttemptID != nil {
			return fmt.Errorf("non-dispatched must have no dispatch metadata")
		}
		if o.Commit != CommitNotSent {
			return fmt.Errorf("local/reservation reject must be not_sent")
		}
		if o.HTTPStatus != 0 {
			return fmt.Errorf("local/reservation reject must have status 0")
		}
		if o.BusinessFrameSent {
			return fmt.Errorf("local/reservation reject cannot have BusinessFrameSent")
		}
		if o.IsMalformed {
			return fmt.Errorf("local/reservation reject cannot be malformed")
		}
		if o.Terminal {
			return fmt.Errorf("local/reservation reject cannot be terminal")
		}
	}
	// Malformed: never retry, commit upstream_responded/response_started, never not_sent/sent_ambiguous
	if o.IsMalformed {
		if o.Result != ResultFailed {
			return fmt.Errorf("malformed must be failed")
		}
		switch o.Commit {
		case CommitUpstreamResponded, CommitResponseStarted:
		default:
			return fmt.Errorf("malformed must be upstream_responded/response_started")
		}
		if o.Result == ResultClientCancel || o.Result == ResultLocalReject || o.Result == ResultReservationReject {
			return fmt.Errorf("malformed cannot be cancel/local/reservation")
		}
	}
	// 账号级终止只能是"失败"这一档：客户端取消不是账号的判决，local/reservation
	// reject 更不是（它们连上游都没碰）。
	if o.AccountFatal && o.Result != ResultFailed {
		return fmt.Errorf("account_fatal requires ResultFailed")
	}
	if o.RevisedInput && (o.Terminal || !o.inputCorrectionSource()) {
		return fmt.Errorf("revised input requires a nonterminal input rejection")
	}
	// Timing / usage
	if o.Timing.LatencyMS < 0 {
		return fmt.Errorf("LatencyMS must be >=0")
	}
	if o.Timing.TTFTMS != nil && *o.Timing.TTFTMS < 0 {
		return fmt.Errorf("TTFTMS must be >=0")
	}
	if o.Usage.InputTokens < 0 || o.Usage.OutputTokens < 0 || o.Usage.CacheReadTokens < 0 || o.Usage.CacheCreationTokens < 0 || o.Usage.CacheCreation1hTokens < 0 || o.Usage.CallCount < 0 {
		return fmt.Errorf("usage tokens must be >=0")
	}
	// HTTP status ranges
	if o.HTTPStatus < 0 || o.HTTPStatus > 599 {
		return fmt.Errorf("HTTPStatus out of range")
	}
	if o.HTTPStatus >= 100 && o.HTTPStatus <= 199 {
		return fmt.Errorf("1xx status not allowed")
	}
	if o.HTTPStatus >= 300 && o.HTTPStatus <= 399 {
		return fmt.Errorf("3xx status not allowed")
	}
	// Exhaustive result/status/commit combinations, no empty branches
	switch o.Result {
	case ResultSuccess:
		if o.IsMalformed {
			return fmt.Errorf("success cannot be malformed")
		}
		if o.HTTPStatus < 200 || o.HTTPStatus >= 300 {
			return fmt.Errorf("success must have 2xx status")
		}
		if o.Commit != CommitResponseStarted {
			return fmt.Errorf("success must be response_started")
		}
		if !o.Terminal {
			return fmt.Errorf("success must be terminal")
		}
		if !o.BusinessFrameSent {
			return fmt.Errorf("success must have BusinessFrameSent")
		}
	case ResultFailed:
		if o.IsMalformed {
			// malformed already validated above; ensure status not negative/1xx/3xx already checked
			if o.HTTPStatus != 0 && (o.HTTPStatus < 200 || o.HTTPStatus > 599) {
				return fmt.Errorf("malformed status invalid")
			}
			if o.Terminal != true {
				return fmt.Errorf("malformed must be terminal")
			}
			break
		}
		switch {
		case o.HTTPStatus == 429:
			if o.Commit != CommitUpstreamResponded {
				return fmt.Errorf("429 must be upstream_responded")
			}
			// terminal explicit per retryability: ordinary retryable => Terminal false, hard => true
			if o.HardContinuation && !o.Terminal {
				return fmt.Errorf("hard 429 must be terminal")
			}
			if !o.HardContinuation && o.Terminal {
				return fmt.Errorf("ordinary 429 must not be terminal")
			}
		case o.HTTPStatus >= 400 && o.HTTPStatus <= 499:
			// ordinary 4xx except 429 already handled
			if o.Commit != CommitUpstreamResponded {
				return fmt.Errorf("4xx must be upstream_responded")
			}
			// 账号级终止（401 判死码 / 402 工作区停用）的零业务字节尝试允许非终态：
			// 它正是换号重试的输入——账号已被摘除，同样的请求换个账号通常就能成。
			// 普通 4xx（参数/权限/模型不对）仍是确定性拒绝：同参数换号只会把一次
			// 拒绝放大成 N 次调用，必须终态。upstream_responded 已由上面的
			// BusinessFrameSent 一致性检查钉死为「零业务字节」。
			if !o.Terminal && !o.AccountFatal && !o.RevisedInput {
				return fmt.Errorf("4xx must be terminal")
			}
		case o.HTTPStatus >= 500 && o.HTTPStatus <= 599:
			if o.Commit != CommitUpstreamResponded {
				return fmt.Errorf("5xx must be upstream_responded")
			}
			// 可重试 5xx（retry_matrix.IsRetryable5xx）的零业务字节尝试允许非终态：
			// 它正是换号重试的输入。已写字节的 5xx 仍必须终态；不在白名单里的 5xx
			// （501/505 等）也仍必须终态——类型层不给出「可以换号」的错误暗示。
			// upstream_responded 已由上面的 BusinessFrameSent 一致性检查钉死为
			// 「零业务字节」，所以这里不需要再看字节。
			if !o.Terminal && !IsRetryable5xx(o.HTTPStatus) {
				return fmt.Errorf("5xx must be terminal")
			}
		case o.HTTPStatus == 0:
			switch o.Commit {
			case CommitNotSent:
				if o.Terminal {
					return fmt.Errorf("not_sent network must not be terminal")
				}
			case CommitSentAmbiguous:
				if !o.Terminal {
					return fmt.Errorf("sent_ambiguous must be terminal")
				}
			case CommitResponseStarted:
				if !o.Terminal {
					return fmt.Errorf("response_started network must be terminal")
				}
				if !o.BusinessFrameSent {
					return fmt.Errorf("response_started requires BusinessFrameSent")
				}
			default:
				return fmt.Errorf("status0 network must be not_sent, sent_ambiguous or response_started")
			}
		case o.HTTPStatus >= 200 && o.HTTPStatus <= 299:
			return fmt.Errorf("failed cannot have 2xx status")
		default:
			// 0 already handled, 2xx handled, 4xx/5xx handled, 429 handled
			return fmt.Errorf("failed with unexpected status %d", o.HTTPStatus)
		}
	case ResultClientCancel:
		if o.IsMalformed {
			return fmt.Errorf("client_cancel cannot be malformed")
		}
		if o.HTTPStatus != 0 {
			return fmt.Errorf("client_cancel must have status 0")
		}
		// explicitly allowed states: not_sent, sent_ambiguous, response_started
		switch o.Commit {
		case CommitNotSent, CommitSentAmbiguous, CommitResponseStarted:
		default:
			return fmt.Errorf("client_cancel has invalid commit %v", o.Commit)
		}
		if !o.Terminal {
			return fmt.Errorf("client_cancel must be terminal")
		}
	case ResultLocalReject, ResultReservationReject:
		// already validated non-dispatched branch
	default:
		return fmt.Errorf("unexpected result %v", o.Result)
	}
	// Success+ambiguous invalid
	if o.Result == ResultSuccess && o.Commit == CommitSentAmbiguous {
		return fmt.Errorf("success cannot be sent_ambiguous")
	}
	if o.Result == ResultSuccess && o.Commit == CommitUpstreamResponded {
		return fmt.Errorf("success cannot be upstream_responded")
	}
	return nil
}

// outcomeParams 是 buildOutcome 的逐字段入参：只覆盖各 caller/WS/转换 outcome
// 构造器里会变化的字段；派发元数据（Ordinal/IdentityRevision/Lane/Generation）
// 由 buildOutcome 统一钉为 plan-canonical 常量（=1/Primary），杜绝逐构造器重复
// 的字面量字段（收敛为单一构造点）。行为与原实现逐字段等价。
type outcomeParams struct {
	reqID          AttemptID
	routeClassID   RouteClassID
	qualityClassID QualityClassID
	fingerprint    CandidateFingerprint
	templateID     int64
	accountID      int64
	requestedModel string
	mappedModel    string
	timing         AttemptTiming
	usage          AttemptUsage
	commit         CommitState
	result         AttemptResult
	status         AttemptStatus
	businessSent   bool
	terminal       bool
	malformed      bool
}

// buildOutcome 是所有「已派发尝试」outcome 的单一构造点：caller/op 由调用方
// 显式传入，其余字段经 outcomeParams 传递。构造器只承担各自差异字段的装箱
// （fingerprint 回退、route/quality id 派生等），派发元数据统一在此填充。
func buildOutcome(caller CallerCategory, op OperationTag, p outcomeParams) AttemptOutcome {
	return AttemptOutcome{
		ID:                p.reqID,
		RouteClassID:      p.routeClassID,
		QualityClassID:    p.qualityClassID,
		Fingerprint:       p.fingerprint,
		TemplateID:        p.templateID,
		AccountID:         p.accountID,
		RequestedModel:    p.requestedModel,
		MappedModel:       p.mappedModel,
		CallerCategory:    caller,
		OperationTag:      op,
		Ordinal:           1,
		IdentityRevision:  1,
		Lane:              LanePrimary,
		Generation:        1,
		Commit:            p.commit,
		Result:            p.result,
		HTTPStatus:        p.status,
		Timing:            p.timing,
		Usage:             p.usage,
		BusinessFrameSent: p.businessSent,
		Terminal:          p.terminal,
		IsMalformed:       p.malformed,
	}
}

// syntheticFingerprint buildOutcome 调用方的 fingerprint 装箱助手：候选取值
// 优先，缺失回退「fp-<reqID>」（复现 images/codex-images/converted 构造器原有的
// reqID 派生回退；chat/search 各自的占位回退仍由各自构造器提供）。
func syntheticFingerprint(sel *api.Selection, reqID string) CandidateFingerprint {
	fp := sel.CandidateFingerprint
	if fp == "" {
		fp = "fp-" + reqID
	}
	return CandidateFingerprint(fp)
}

// syntheticOutcome 组装 images / codex-images / images-stream / converted 四个
// caller 共用的 AttemptOutcome：四者字段装箱逐字相同、仅 CallerCategory 不同
// （原 imagesStreamOutcome 与 codexImagesOutcome 逐字重复，imagesOutcome 与
// convertedOutcome 仅差类别）。收敛为单一来源，指纹统一走 syntheticFingerprint。
func syntheticOutcome(caller CallerCategory, reqID string, sel *api.Selection, reqModel string, op OperationTag, timing AttemptTiming, usage AttemptUsage, result AttemptResult, status AttemptStatus, commit CommitState, businessSent, terminal, malformed bool) AttemptOutcome {
	return buildOutcome(caller, op, outcomeParams{
		reqID:          AttemptID(reqID),
		routeClassID:   RouteClassID("rc-" + reqID),
		qualityClassID: QualityClassID("qc-" + reqID),
		fingerprint:    syntheticFingerprint(sel, reqID),
		templateID:     sel.TemplateID,
		accountID:      sel.AccountID,
		requestedModel: reqModel,
		mappedModel:    sel.Model,
		timing:         timing,
		usage:          usage,
		commit:         commit,
		result:         result,
		status:         status,
		businessSent:   businessSent,
		terminal:       terminal,
		malformed:      malformed,
	})
}
