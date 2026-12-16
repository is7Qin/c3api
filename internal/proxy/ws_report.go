// SPDX-License-Identifier: AGPL-3.0-or-later
// ws_report 聚合 WS 观测：Outcome 为单次尝试的可重试与计费视图，BusinessFrameSent
// 标记业务帧是否已见，决定是否可迁移；Commit 区分 not-sent/已响应/已开始响应。

package proxy

import (
	"context"
	"time"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
)

func wsCallerCategory(sel *api.Selection) CallerCategory {
	if credential.ChannelOf(sel.CredentialType) == credential.ChannelCodex {
		return CallerCodexWS
	}
	return CallerResponsesWS
}

func wsDispatchedBase(sel *api.Selection, reqModel string, start time.Time) AttemptOutcome {
	lat := max(time.Since(start).Milliseconds(), 0)
	mapped := sel.Model
	if mapped == "" {
		mapped = reqModel
	}
	if mapped == "" {
		mapped = "unknown"
	}
	req := reqModel
	if req == "" {
		req = mapped
	}
	cat := wsCallerCategory(sel)
	fp := CandidateFingerprint(sel.CandidateFingerprint)
	if fp == "" {
		fp = CandidateFingerprint("fp-ws")
	}
	rc := RouteClassID("rc-ws")
	qc := QualityClassID("qc-ws")
	if sel.CandidateFingerprint != "" {
		if len(sel.CandidateFingerprint) > 4 {
			rc = RouteClassID("rc-" + sel.CandidateFingerprint[:4])
		} else {
			rc = RouteClassID("rc-" + sel.CandidateFingerprint)
		}
		qc = QualityClassID("qc-" + sel.CandidateFingerprint[:1])
	}
	return AttemptOutcome{
		ID:               AttemptID("attempt-ws-1"),
		RouteClassID:     rc,
		QualityClassID:   qc,
		Fingerprint:      fp,
		TemplateID:       sel.TemplateID,
		AccountID:        sel.AccountID,
		RequestedModel:   req,
		MappedModel:      mapped,
		CallerCategory:   cat,
		OperationTag:     OperationTag(string(domain.OpResponsesWS)),
		Ordinal:          1,
		IdentityRevision: 1, // synthetic placeholder K; not part of the continuation (I,K) comparison (see AttemptOutcome.IdentityRevision)
		Lane:             LanePrimary,
		Generation:       1,
		Timing:           AttemptTiming{LatencyMS: lat},
	}
}

func wsUsageFromTuple(u usageTuple) AttemptUsage {
	return AttemptUsage{
		InputTokens:           u.it,
		OutputTokens:          u.ot,
		CacheReadTokens:       u.cr,
		CacheCreationTokens:   u.cc,
		CacheCreation1hTokens: u.cc1h, // WS 车道无 TTL 明细信号（恒 0）：只保结构同源（R1.6）
		CallCount:             u.calls,
	}
}

func wsOutcomeForSuccess(base AttemptOutcome, ttft *int64, u usageTuple) AttemptOutcome {
	o := base
	o.Commit = CommitResponseStarted
	o.Result = ResultSuccess
	o.HTTPStatus = 200
	o.Terminal = true
	o.BusinessFrameSent = true // 业务帧已见，成功且不可重试
	o.Timing.TTFTMS = ttft
	o.Usage = wsUsageFromTuple(u)
	return o
}

// wsOutcomeForClientAbort 客户端侧结束的观测事实。sent = 是否真的写出过业务帧
// （relayWS 的真实下行计数）：旧实现把它写成构造常量 true，等于把「一帧都没发出
// 去」也记成已交付。
func wsOutcomeForClientAbort(base AttemptOutcome, sent bool, u usageTuple, ttft *int64) AttemptOutcome {
	o := base
	o.Result = ResultClientCancel
	o.HTTPStatus = 0
	o.Terminal = true
	// 取消态允许 not_sent（Validate 对 client_cancel 放行 not_sent + terminal）：
	// 一帧未写出就是「没发」，不必伪装成已交付。
	o.Commit = CommitResponseStarted
	if !sent {
		o.Commit = CommitNotSent
	}
	o.BusinessFrameSent = sent // 写过业务帧仍不计冷却（客户端结束）
	o.Timing.TTFTMS = ttft
	o.Usage = wsUsageFromTuple(u)
	return o
}

// typeLayerTerminalFailure 是「类型层终态失败」在 AttemptOutcome 上的**唯一**
// 编码点：Commit = sent_ambiguous、BusinessFrameSent = true（返回值即字段名，
// 调用点只做 `o.Commit, o.BusinessFrameSent = typeLayerTerminalFailure()`）。
//
// 它是**类型层编码**，不是交付事实：AttemptOutcome.Validate() 的
// 「ResultFailed + HTTPStatus == 0 + Terminal」矩阵（attempt_outcome.go 的
// failed/status0 分支）只允许 not_sent / sent_ambiguous / response_started，
// 而 terminal 下后两者都要求 BusinessFrameSent=true —— 也就是
// 「上游已响应、但一帧业务字节都没发出去」在类型层**无法表达**。矩阵不该为这条
// 观测面放宽（它同时守卫重试与计费），因此保留这条编码，并把「为什么它不是事实」
// 钉在这里。
//
// 交付事实的唯一来源是 commitStateFor 的**真实入参**（各出口在补写终态帧之前
// 快照的 framesSent / writeFailed / clientCancel，见 reportWSOutcome、
// relayWSContFail、codex 流式已提交失败出口）；持久化列不读
// outcome.BusinessFrameSent。两者不得互相喂值：本 helper 不读任何写出事实，
// 交付事实也**不得**从 outcome.Commit / outcome.BusinessFrameSent 反推。
func typeLayerTerminalFailure() (commit CommitState, businessFrameSent bool) {
	return CommitSentAmbiguous, true
}

// wsOutcomeForUpstreamError 上游侧失败的观测事实（上游错误帧、断流、心跳超时
// 同轨）。没有 sent 形参：类型层表达不了「零业务帧的终态失败」（见
// typeLayerTerminalFailure），把真实计数塞进形参只能被丢弃或被误读成事实。
// 真实交付事实由 relayWS 在补写终态帧**之前**快照（businessN > 0 / writeFailed），
// 单独交给 reportWSOutcome → commitStateFor。
func wsOutcomeForUpstreamError(base AttemptOutcome, u usageTuple, ttft *int64) AttemptOutcome {
	o := base
	o.Result = ResultFailed
	o.HTTPStatus = 0
	o.Commit, o.BusinessFrameSent = typeLayerTerminalFailure()
	o.Terminal = true
	o.Timing.TTFTMS = ttft
	o.Usage = wsUsageFromTuple(u)
	return o
}

func wsOutcomeForNotSentNetwork(base AttemptOutcome, u usageTuple) AttemptOutcome {
	o := base
	o.Result = ResultFailed
	o.HTTPStatus = 0
	o.Commit = CommitNotSent
	o.BusinessFrameSent = false // 首帧未送达未见业务帧，可重试
	o.Terminal = false
	o.Usage = wsUsageFromTuple(u)
	return o
}

func wsOutcomeForUpstreamStatus(base AttemptOutcome, status int, u usageTuple, ttft *int64) AttemptOutcome {
	o := base
	o.Usage = wsUsageFromTuple(u)
	o.Timing.TTFTMS = ttft
	if status == 429 {
		// 429 已响应未见业务帧，可重试限流
		o.Commit = CommitUpstreamResponded
		o.Result = ResultFailed
		o.HTTPStatus = 429
		o.Terminal = false
		o.BusinessFrameSent = false
		return o
	}
	if status >= 400 && status < 500 {
		// 4xx 已响应未见业务帧，确定性拒绝不重试
		o.Commit = CommitUpstreamResponded
		o.Result = ResultFailed
		o.HTTPStatus = AttemptStatus(status)
		o.Terminal = true
		o.BusinessFrameSent = false
		return o
	}
	if status >= 500 && status <= 599 {
		// 5xx 已响应未见业务帧：可重试集合内不短路换号（Terminal=false，矩阵
		// 仍会在已写字节/hard continuation 时挡住），其余 5xx（501/505 等）
		// 保持终态。冷却与换号独立：本出口不决定冷却，仍由调用方 Classify
		// → MarkResult 按 RuleKindOf(5xx) 命中 seed-5xx。
		o.Commit = CommitUpstreamResponded
		o.Result = ResultFailed
		o.HTTPStatus = AttemptStatus(status)
		o.Terminal = !IsRetryable5xx(AttemptStatus(status))
		o.BusinessFrameSent = false
		return o
	}
	o.Commit = CommitResponseStarted
	o.Result = ResultSuccess
	o.HTTPStatus = 200
	o.Terminal = true
	o.BusinessFrameSent = true
	return o
}

func (p *Proxy) reportWSOutcome(ctx context.Context, outcome AttemptOutcome, sel *api.Selection, rd *round, groupID int64, reqModel string, sent, writeFailed bool, cause error) error {
	if err := outcome.Validate(); err != nil {
		return err
	}
	status := int(outcome.HTTPStatus)
	et := domain.ErrNone
	// 归因唯一来源（I1）：入站 WS 与 chat/codex 三条路径共用同一套判定，出口不再
	// 自拼类别（旧实现把「上游发错误帧后正常关闭」记成 200+abort）。
	var health *AttemptHealthEvent
	switch outcome.Result {
	case ResultSuccess:
		status = 200
		et = domain.ErrNone
		health = &AttemptHealthEvent{Kind: rule.KindOK}
	case ResultClientCancel:
		// 客户端侧结束：200 + abort（未写出任何业务帧则 499），不投递健康事件。
		status = 200
		et = domain.ErrAbort
		if !sent {
			status = statusClientClosedRequest
		}
	case ResultFailed:
		if outcome.IsMalformed {
			// 协议形状失败（网关判定）：4xx 语义，状态取 outcome 真值（0 ⇒ 200）。
			et = domain.Err4xx
			status = int(outcome.HTTPStatus)
			if status == 0 {
				status = 200
			}
			health = &AttemptHealthEvent{Kind: rule.Kind4xx}
		} else {
			f := classifyStreamFailure(cause)
			// timeout 仅零业务帧时冷却（§5）：sent 是 relayWS 在补写终态帧之前
			// 快照的业务帧计数（businessN > 0），与 SSE 出口同一守卫。
			status, et, health = f.Status, f.ET, timeoutHealth(f, sent)
		}
		// 已完成轮门（spec upstream-error-attribution §2 A3）：**防御性冗余，
		// unreachable-by-construction**。在 `reportWSOutcome` 的三个调用点里
		// （`relayWSPropagate` 的成功 / 客户端 abort / 上游错误三支），`ResultFailed`
		// 只由 `relayEndUpstreamError` 分支构造（`wsOutcomeForUpstreamError`），而
		// `relayEndUpstreamError` 只可能来自 `relayClassify` 的 completed==false 分支
		// （或 A2 改判自带的 `!cur.completed()` 守卫）：`relayClassify` 的
		// `case completed` 恒返回 `relayEndUpstreamClosed`，上游读者此时也已退出、
		// 轮状态不再变 ⇒ 走到这里时 `rd.completed()` 恒为 false。A3 的**实际生效点**
		// 是两处更早的门：① `relayWS` 收尾改判的 `!cur.completed()`；② BASE 既有的
		// `relayClassify` completed-first。保留这条门作为防御：将来若有新出口产出
		// 「终态轮 + 失败结果」，也不得冷却已交付的那一轮。
		if rd.completed() {
			health = nil
		}
	}
	// Single owner observation (quality + bounded flow) + health marking.
	// 连接级观测**恒**发生（含本轮已完成、不再写行的情形）——它只描述连接。
	p.observeDispatchOutcome(ctx, outcome, health)
	// 轮级写行（§6.1/§6.3）：完成帧是吸收态且**已当场结算**——本轮不再写行
	// （否则同一轮出两行、两表无法按 request_id 关联）。仍为 RoundOpen ⇒
	// RoundAborted 失败行：轮号取当前轮（第 K 轮 ⇒ request_id = base#rK）。
	if rd.completed() {
		return nil
	}
	rd.state = RoundAborted
	// 交付事实 → 持久化 commit_state（唯一折算入口）：sent 是 relayWS 在**补写
	// 终态帧之前**快照的业务帧计数（businessN>0），writeFailed 是补写前的下行写
	// 失败事实（网关终态错误帧/关闭帧不计业务交付），clientCancel 来自 Result。
	// 成功行不在失败真值表内（error_type=none 恒可计费），沿用 outcome 已确认的
	// 交付态（response_started）。
	commit := outcome.Commit
	if outcome.Result != ResultSuccess {
		commit = commitStateFor(sent, writeFailed, outcome.Result == ResultClientCancel)
	}
	l := withCommit(logWithCtx(ctx, p.buildRoundLog(rd, groupID, outcome.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatOpenAIResponsesWS, status, et, rd.usage)), commit)
	// 中止/失败行必须留因（cause 为分类阶段快照的真实错误：上游关闭帧、上游流内
	// 错误载荷、读写网络错误、context.Canceled）。成功行 cause 恒 nil ⇒ NULL。
	// abort/timeout 落可读文案（§3.2：禁止库内部文本落用户可见字段）。
	if outcome.Result != ResultSuccess {
		l.ErrorMessage = userFacingFailureMessage(et, cause)
	}
	rd.settle(p, sel, l)
	return nil
}
