// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"net/http"
	"time"
)

type recoveryTarget uint8

const (
	recoveryStop recoveryTarget = iota
	recoveryNext
	recoveryPrevious
	recoveryRevised // Previous with a changed input, never a replay
)

// Provenance is independent of Unsent. A rejected target stays vetoed;
// it is never converted to capacityNone to try ordinary failover instead.
type capacitySource uint8

const (
	capacityNone capacitySource = iota
	capacityLegacy
	capacityCall
	capacityRead
	capacityUpgrade
)

// Only the loop knows which successor was actually dispatched. Legacy
// capacity may spill directly to Next; ordered A2 and B never can.
type capacityHop uint8

const (
	capacityIdle capacityHop = iota
	legacyPrevious
	legacyNext
	orderedA2
	orderedB
)

func (h capacityHop) ordered() bool { return h == orderedA2 || h == orderedB }

type recoveryEvidence struct {
	notBefore                 time.Time
	unsent, veto, invalidHint bool
	capacity                  capacitySource
}

type recoveryInput struct {
	outcome                        AttemptOutcome
	evidence                       recoveryEvidence
	now                            time.Time
	remaining                      int
	classified, punish, default429 bool // original rejection rule verdict
	capacityHop                    capacityHop
	restrictedUsed                 bool
	canRevise, correctionUsed      bool
	canceled, committed            bool
	bound                          bool // response bytes disclosed; distinct from an HTTP heartbeat
}

type recoveryDecision struct {
	first, onExhausted, waitBefore recoveryTarget
	consumeRestricted              bool
	hop                            capacityHop
	earliest                       time.Time // zero with a wait target selects the default delay
}

// A2 must prove a fresh qualifying failure. It cannot correct the input,
// retry a different failure, or start a second cycle. Only capacityRead can
// carry the genuine TTFT of a verified, undisclosed source prefix.
func orderedRecovery(in recoveryInput) recoveryDecision {
	o, e := &in.outcome, &in.evidence
	if in.capacityHop == orderedB || in.committed || in.canRevise || in.correctionUsed ||
		e.invalidHint || o.AccountFatal || o.localPressure || o.localDelivery ||
		o.Usage != (AttemptUsage{}) || o.Timing.TTFTMS != nil && e.capacity != capacityRead || !CanRetry(o.CallerCategory, *o) {
		return recoveryDecision{}
	}
	refused := (e.capacity == capacityCall || e.capacity == capacityRead) && o.HTTPStatus == http.StatusTooManyRequests && in.classified
	var d recoveryDecision
	switch in.capacityHop {
	case capacityIdle:
		if !refused || o.Ordinal != 1 || in.restrictedUsed || in.punish && !in.default429 {
			return recoveryDecision{}
		}
		d = recoveryDecision{first: recoveryPrevious, waitBefore: recoveryPrevious, consumeRestricted: true, hop: orderedA2}
	case orderedA2:
		upgrade := e.capacity == capacityUpgrade && IsRetryable5xx(o.HTTPStatus)
		if o.Ordinal != 2 || !in.restrictedUsed || !refused && !upgrade {
			return recoveryDecision{}
		}
		d = recoveryDecision{first: recoveryNext, hop: orderedB}
	default:
		return recoveryDecision{}
	}
	if e.notBefore.After(in.now) {
		d.waitBefore, d.earliest = d.first, e.notBefore
	}
	return d
}

func decideRecovery(in recoveryInput) recoveryDecision {
	if in.bound || in.evidence.veto || in.remaining <= 0 || in.canceled {
		return recoveryDecision{}
	}
	if in.capacityHop.ordered() || in.evidence.capacity == capacityCall || in.evidence.capacity == capacityRead {
		return orderedRecovery(in)
	}
	if in.canRevise {
		// Validate the original terminal 400. Only an actual change can
		// turn it into a nonterminal observation; never fall back to Next.
		o := in.outcome
		if !in.correctionUsed && !in.committed && in.classified && !in.punish && in.evidence == (recoveryEvidence{}) &&
			o.Terminal && o.inputCorrectionSource() && o.Validate() == nil {
			return recoveryDecision{first: recoveryRevised}
		}
		return recoveryDecision{}
	}
	if !CanRetry(in.outcome.CallerCategory, in.outcome) {
		return recoveryDecision{}
	}
	// Other entrants keep their existing best-effort preference for Previous.
	o := &in.outcome
	if in.evidence.capacity == capacityLegacy && o.HTTPStatus == http.StatusTooManyRequests && in.classified &&
		!in.committed && !in.correctionUsed && !o.AccountFatal && !o.localPressure && o.Usage == (AttemptUsage{}) && o.Timing.TTFTMS == nil {
		future := in.evidence.notBefore.After(in.now)
		switch {
		case in.capacityHop == legacyNext:
			return recoveryDecision{}
		case in.capacityHop == legacyPrevious:
			if in.evidence.invalidHint || future {
				return recoveryDecision{}
			}
			return recoveryDecision{first: recoveryNext, hop: legacyNext}
		case o.Ordinal == 1 && !in.restrictedUsed && (!in.punish || in.default429):
			if in.evidence.invalidHint {
				return recoveryDecision{}
			}
			d := recoveryDecision{first: recoveryPrevious, waitBefore: recoveryPrevious, onExhausted: recoveryNext,
				consumeRestricted: true, hop: legacyPrevious}
			if future {
				d.earliest = in.evidence.notBefore
			}
			return d
		}
	}
	d := recoveryDecision{first: recoveryNext}
	if !in.evidence.unsent {
		return d // Ordinary hints are for the final response only.
	}
	if in.outcome.HTTPStatus != http.StatusTooManyRequests || !in.classified || in.evidence.invalidHint || in.restrictedUsed {
		return recoveryDecision{}
	}
	d.consumeRestricted = true
	if !in.punish {
		d.onExhausted, d.waitBefore = recoveryPrevious, recoveryPrevious
	}
	if in.evidence.notBefore.After(in.now) {
		d.waitBefore, d.earliest = recoveryNext, in.evidence.notBefore
	}
	return d
}

// IsRetryable5xx 是 5xx 换号重试的白名单（唯一事实源）：只收明确的瞬时/
// 网关侧故障。
//
//   - 500/502/503/504：上游内部错、网关坏响应、过载/维护、超时——换号有意义。
//   - 520–527、529、530：Cloudflare 源站错误族（源站返回未知/不可达/TLS/超时/
//     连接/回源 DNS 等），换号同样有意义。
//
// 永久排除的 5xx：
//   - 501 Not Implemented：上游**不支持**该能力（端点/参数/协议面），换到任何
//     同模板账号都不会变得支持——换号只是把确定性拒绝放大成 N 次调用。
//   - 505 HTTP Version Not Supported：协议版本协商失败，与账号无关，换号无意义。
//
// 其余 5xx（506/507/508/510/511 等）同样不在集合内：语义上是确定性/资源性
// 拒绝，不做未经验证的换号。冷却（seed-5xx）与本集合是两套独立机制：白名单
// 内的 5xx 照常按 RuleKindOf 命中 seed-5xx，本集合只决定「能不能换号」。
func IsRetryable5xx(status AttemptStatus) bool {
	switch status {
	case 500, 502, 503, 504:
		return true
	case 520, 521, 522, 523, 524, 525, 526, 527, 529, 530:
		return true
	}
	return false
}

// Also used by the observation projection; foldOwner closes exhausted chains.
func retryableHTTPStatus(code int) bool {
	return code == http.StatusTooManyRequests || IsRetryable5xx(AttemptStatus(code))
}

func retryableFailure(code int, accountFatal bool) bool {
	return accountFatal || code == 0 || retryableHTTPStatus(code)
}

// CanRetry is dispatch eligibility, not permission to reserve. Validate checks
// the canonical identity and that status zero is not_sent, HTTP failures are
// upstream_responded. A revised-input 400 is never eligible for ordinary replay.
func CanRetry(cat CallerCategory, o AttemptOutcome) bool {
	return cat.Valid() && o.Result == ResultFailed && !o.Terminal && !o.IsMalformed &&
		!o.HardContinuation && !o.BusinessFrameSent && !o.HasPossiblyWrittenBytes() &&
		retryableFailure(int(o.HTTPStatus), o.AccountFatal) && o.Validate() == nil
}
