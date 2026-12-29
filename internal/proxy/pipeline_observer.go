// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"time"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/quality"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/logx"
)

// ctxKeyDispatch carries the single owner-created dispatch observation from
// the failover loop (the dispatch owner) to the caller executing the upstream
// call. Callers complete it on handled=true terminals; the loop completes it
// on handled=false classifications; anything left open is abandoned by the
// loop's deferred owner cleanup (local reject / panic — not an attempt).
type ctxKeyDispatch struct{}

// dispatchObservation is exactly one AttemptContext + one observer created by
// the dispatch owner before the upstream call, plus the plan-canonical base
// identity the caller overlays terminal facts onto. It exists only for
// plan-backed dispatches with a valid api.Attempt — identity is the
// compiled attempt's own (canonical IDs / ordinal / lane / generation /
// lifecycle revision / previous linkage), never a placeholder.
type dispatchObservation struct {
	observer *AttemptObserver
	// Identity stays immutable. Only the uncommitted exit stages Usage and
	// Timing.TTFTMS here for the loop. The SDK callback and caller run on
	// this same dispatch goroutine, including lazy fallback during Body.Read.
	base       AttemptOutcome
	pin        domain.EgressPin // frozen for sync, queued, and every WS round
	wsFallback sdkbridge.WSFallbackEvent
	handoff    *dispatchHandoff // cold: keep the common owner in the 352-byte size class
}

// One writer and one loop on this dispatch, independent of the quality recorder.
type dispatchHandoff struct {
	pressure           wsPressure
	heartbeatCommitted bool
	writeExpired       bool
	restoredFatal      bool // statusless, direct WS rejection recovered from this read
	reviewSIWC         bool // intent only; the dispatch owner still holds the selection
}

// The stream exit, heartbeat and deferred write watcher share one cold handoff.
func ensureDispatchHandoff(ctx context.Context) *dispatchHandoff {
	d := dispatchFromContext(ctx)
	if d == nil {
		return nil
	}
	if d.handoff == nil {
		d.handoff = &dispatchHandoff{}
	}
	return d.handoff
}

func (d *dispatchObservation) abandon() {
	if d != nil {
		d.observer.Abandon()
	}
}

func dispatchFromContext(ctx context.Context) *dispatchObservation {
	d, _ := ctx.Value(ctxKeyDispatch{}).(*dispatchObservation)
	return d
}

// mergeDispatchBase re-anchors a caller-built outcome onto the dispatch
// identity (ID/ordinal/revision/chain linkage). The caller keeps authority
// over CallerCategory/OperationTag (credential-type specializations —
// images_codex / codex_http / codex_ws — and images generations-vs-edits that
// the loop cannot see) and over all terminal facts.
func mergeDispatchBase(ctx context.Context, own AttemptOutcome) AttemptOutcome {
	d := dispatchFromContext(ctx)
	if d == nil {
		return own
	}
	merged := own
	merged.ID = d.base.ID
	merged.RouteClassID = d.base.RouteClassID
	merged.QualityClassID = d.base.QualityClassID
	merged.Fingerprint = d.base.Fingerprint
	merged.TemplateID = d.base.TemplateID
	merged.AccountID = d.base.AccountID
	merged.RequestedModel = d.base.RequestedModel
	merged.MappedModel = d.base.MappedModel
	merged.Ordinal = d.base.Ordinal
	merged.IdentityRevision = d.base.IdentityRevision
	merged.Lane = d.base.Lane
	merged.Generation = d.base.Generation
	merged.PreviousAttemptID = d.base.PreviousAttemptID
	return merged
}

// observeDispatchOutcome is the single caller-side completion seam for
// handled=true terminals: it completes the owner dispatch observation (quality
// + bounded flow) exactly once and applies health marking. Client cancel is
// flow-only (no health, quality context cancelled).
//
// **拒收判据与计数各只有一份**（D2）：有 owner 观测时（`d != nil`）合法性由
// AttemptObserver.Complete/Cancel 判（D1 保证拒收也消费 pin），无 owner 观测时
// （直接调 caller、不经 loop）由 outcome.Validate 判——不新增 IsDispatched 门槛，
// MarkResult 的判据集合不变。两条腿共用**唯一**的 `if err != nil` 出口，
// MarkResult 严格排在它之后：非法 outcome 永不进观测面、永不冷却账号。
func (p *Proxy) observeDispatchOutcome(ctx context.Context, outcome AttemptOutcome, health *AttemptHealthEvent) {
	var err error
	if d := dispatchFromContext(ctx); d != nil {
		if outcome.Result == ResultClientCancel {
			err = d.observer.Cancel(outcome)
		} else {
			err = d.observer.Complete(outcome, nil)
		}
	} else {
		// 无 owner 观测时的唯一合法性判据（与出口原先的前置校验等价）。
		err = outcome.Validate()
	}
	// 控制流不变：观测被拒仍不向上传播（观测面不是请求成败的责任人）。但
	// **不得静默**——非法 outcome（如零业务帧的 sent_ambiguous +
	// BusinessFrameSent=false）或非派发结果会让这次尝试在 quality/flow 里无声
	// 消失，事后只能靠"数字对不上"猜。痕迹的唯一实现是 noteObservationRejected。
	if err != nil {
		p.noteObservationRejected(outcome, err)
		return
	}
	p.markDispatchHealth(outcome, health)
}

// markDispatchHealth 只接已校验的事实。WS 失败轮在连接还活着时就要生效；
// 不能提前 Complete 连接观测，也不能在关闭时把同一轮再投递一次。
func (p *Proxy) markDispatchHealth(outcome AttemptOutcome, health *AttemptHealthEvent) {
	if health != nil && outcome.IsCountedForQuality() && p.sched != nil {
		// 状态口径（§4）：归因状态优先，0 回落 outcome.HTTPStatus。已提交失败
		// 的 outcome 恒 0，故上游没给码时事件 HTTPStatus 为空（不带条件的规则
		// 才匹配——§3.2 的必然结果，不是缺陷）。
		status := int(outcome.HTTPStatus)
		if health.Status != 0 {
			status = health.Status
		}
		p.sched.MarkResult(outcome.AccountID, health.Kind, health.ResetAt, status, health.ErrorMessage, outcome.MappedModel)
	}
}

// noteObservationRejected 是「观测面拒收」的**唯一**实现（计数 + Warn）：一次
// 终态 attempt 在 quality/flow 记账里无声消失之前，必须留下两处可查痕迹——
// /api/admin/ops/workers 的 rejected 计数与一条 Warn（同一句文案、同一字段集）。
//
// 为什么要抽成唯一实现：拒收出口不止一个，**两条腿**都已接管，且调用点收敛为
// 三行（D2 之后 exit 不再各写前置校验）：① observeDispatchOutcome（handled=true
// 终态的收敛点：有 owner 观测走 Complete/Cancel 裁决，无 owner 观测走 Validate）；
// ② observeDispatchFailure（handled=false 分类出口的 Complete/Cancel：状态码
// 原样进来，1xx/3xx/>599 会被 Validate 拒收）。`emitCodexOutcome` /
// `emitSearchOutcome` **不再**自己 Validate——它们直接进 ①（D2），少一处复制，
// 「计数 = 观测面拒收总数」才重新是一句可验证的话；新增拒收出口必须走这里，
// 不许各抄一份计数与文案（`observation_outlet_gate_test.go` 用 AST 钉住这 3 处）。
//
// 控制流不变：调用方各自 return/继续，本函数只记事实（不返回错误、不 panic、
// 不碰 outcome 的任何字段）。logger 未装配时仍然计数（logx 的 nil 接收者安全，
// 计数在 Warn 之前——两者的可用性不互相绑定）。
func (p *Proxy) noteObservationRejected(outcome AttemptOutcome, err error) {
	p.observationRejected.Add(1)
	p.log.Warn("dispatch observation rejected outcome",
		logx.Int64("account_id", outcome.AccountID),
		logx.String("result", outcome.Result.String()),
		logx.String("commit", outcome.Commit.String()),
		logx.Error(err))
}

// dispatchObserverStats /ops/workers 观测快照（handler.StatsProvider 形态）。
// json 键清单同步义务：openapi.yaml WorkerStatus.stats description + web locales
// ops.stats.*（前端缺 key 兜底显示原始字段名）。
type dispatchObserverStats struct {
	Rejected int64 `json:"rejected"` // 观测面拒收的终态 attempt 累计（自启动）
}

// DispatchObserverStats 把派发观测面的内部不变量计数挂到运维面。
//
// 为什么需要它：观测面拒收一次终态 attempt 意味着该 attempt 在 quality/flow
// 记账里被丢弃——只可能是编程错误（非法 outcome，日志同时有一条 Warn）。正常
// 流量恒 0；非零即"数字对不上"的唯一可查痕迹。
//
// 为什么在这里：计数属于 proxy 的内部不变量，归属 proxy 自己；对外只经
// handler.StatsProvider 暴露（/api/admin/ops/workers），不掺入 /healthz
// （那是进程/传输运行时探针，见 internal/server 的 inflight/goroutines/heap）。
type DispatchObserverStats struct{ p *Proxy }

func NewDispatchObserverStats(p *Proxy) *DispatchObserverStats { return &DispatchObserverStats{p: p} }

func (s *DispatchObserverStats) Name() string { return "dispatch-observer" }

func (s *DispatchObserverStats) Stats() any {
	return dispatchObserverStats{Rejected: s.p.observationRejected.Load()}
}

func (p *Proxy) pipelineObserver(sel *api.Selection, attempt api.Attempt, appendFlow AttemptFlowAppend) (*AttemptObserver, bool) {
	if sel == nil || attempt.Validate() != nil {
		return nil, false
	}
	return p.observerFor(pipelineBase(attempt), appendFlow), true
}

// observerFor begins the quality AttemptContext at dispatch time and wires the
// flow append seam. markHealth stays nil: failover classification owns it.
// release is unwired today (observerFor passes nil); when wired, lease
// release stays the loop's/caller's single owner.
func (p *Proxy) observerFor(base AttemptOutcome, appendFlow AttemptFlowAppend) *AttemptObserver {
	var qualityContext *quality.AttemptContext
	if p.qualityRecorder != nil {
		qualityContext = p.qualityRecorder.Begin(quality.CanonicalKey(
			pipelineID(string(base.RouteClassID)),
			pipelineID(string(base.QualityClassID)),
			pipelineID(string(base.Fingerprint)),
		))
	}
	return NewAttemptObserver(qualityContext, nil, appendFlow, nil)
}

// foldOwner is the request-local fold-at-source producer owned exclusively by
// failoverLoopWithPlan. It exists only for plan-backed dispatched requests
// with a wired quality recorder: beginDispatch arms it with the real
// api.Attempt, so no synthetic fact can enter the cells. beginDispatch
// arms the current dispatch attempt; the stable seam closure (one per
// request) stashes each real dispatch outcome as a packed fact; settle emits
// the chain once through the completion walk or records the honest
// incomplete signal — exactly once per request. The stash holds minimal facts
// only (decoded IDs + §4 codes extracted at arm/append time — no Attempt, no
// token strings); facts fold directly into the owner's counter cells at
// settle.
type foldOwner struct {
	recorder *quality.Recorder
	tap      AttemptFlowAppend // observation seam (tests); nil in production
	seamFn   AttemptFlowAppend // stable per-request closure (one capture, reused by every dispatch)
	route    [32]byte          // plan-constant identity, decoded per arm
	gen      uint64            // plan-constant generation, bound per arm
	cur      packedArm         // identity of the dispatch in flight
	armed    bool
	edges    [8]packedEdge // packed stash, cap-8 (attempt 9+ counts cap-overflow)
	nedges   int
	hasLast  bool
	lastOut  uint8 // last stashed outcome code (real previous outcome)
	settled  bool
}

// packedArm is the in-flight dispatch identity: the walk inputs extracted
// from the real plan attempt at arm time (pointers dereferenced, lane coded,
// hex decoded — nothing referencing scheduler memory survives the arm).
// candidate_fingerprint 不是 flow 边身份（S2 修剪），故不打包。
type packedArm struct {
	account  int64
	prevAcct int64
	ordinal  uint8
	lane     uint8
	hasPrev  bool
}

// packedEdge is one stashed dispatch: the walk inputs only. Terminality is
// force-marked final at settle (option (a)).
type packedEdge struct {
	account int64
	prev    int64
	ordinal uint8
	lane    uint8
	outcome uint8
	flags   uint8 // bit0 terminal, bit1 hasPrev
}

const (
	foldEdgeTerminal uint8 = 1 << iota
	foldEdgeHasPrev
)

// Proxy-local §4 outcome codes (the walk consumes the token strings, so the
// stash codes map back 1:1 at settle, including code 6=`client_cancel`
// verbatim per Amendment A1 — census byte-identity requires it: the old tree
// writes client_cancel verbatim and folding it into error would corrupt
// PG/dashboards. Code 0 is the empty token, which the walk drops exactly as
// today.
const (
	foldOutEmpty uint8 = iota
	foldOutSuccess
	foldOutError
	foldOut4xx
	foldOut429
	foldOut5xx
	foldOutNetwork
	foldOutClientCancel
)

// Proxy-local §4 lane codes. Code 3 is unknown: settle emits "" so the walk
// drops the edge exactly as today (unknown lane string fails the codebook).
const (
	foldLanePrimaryCode uint8 = iota
	foldLaneExploreCode
	foldLaneDegradedCode
	foldLaneUnknownCode
)

func foldLaneCodeOf(lane api.AttemptLane) uint8 {
	if code, ok := foldLaneCodes[lane]; ok {
		return code
	}
	return foldLaneUnknownCode
}

func foldLaneTokenOf(code uint8) string { return foldLaneTokens[code] }

// foldLaneCodes maps the plan lane to the packed stash code. Unknown lanes
// fall to foldLaneUnknownCode (non-zero, so comma-ok is required — a plain
// map read would silently yield primary).
var foldLaneCodes = map[api.AttemptLane]uint8{
	api.AttemptLanePrimary:  foldLanePrimaryCode,
	api.AttemptLaneExplore:  foldLaneExploreCode,
	api.AttemptLaneDegraded: foldLaneDegradedCode,
}

// foldLaneTokens is the reverse map; unknown codes fall to "" (zero value),
// so the walk drops the edge exactly as the previous switch default.
var foldLaneTokens = map[uint8]string{
	foldLanePrimaryCode:  "primary",
	foldLaneExploreCode:  "explore",
	foldLaneDegradedCode: "degraded",
}

func foldOutcomeCodeOf(token string) uint8 { return foldOutcomeCodes[token] }

func foldOutcomeTokenOf(code uint8) string { return foldOutcomeTokens[code] }

// foldOutcomeCodes maps the canonical flow token (flowOutcomeToken stays the
// single source) to the packed stash code. Unknown tokens fall to
// foldOutEmpty (the zero value), exactly as the previous switch default.
var foldOutcomeCodes = map[string]uint8{
	"success":       foldOutSuccess,
	"error":         foldOutError,
	"client_cancel": foldOutClientCancel,
	"4xx":           foldOut4xx,
	"429":           foldOut429,
	"5xx":           foldOut5xx,
	"network":       foldOutNetwork,
}

// foldOutcomeTokens is the reverse map, built once from the forward map so
// the pairing cannot drift; unknown codes fall to "" (zero value), as before.
var foldOutcomeTokens = func() map[uint8]string {
	m := make(map[uint8]string, len(foldOutcomeCodes))
	for tok, code := range foldOutcomeCodes {
		m[code] = tok
	}
	return m
}()

func newFoldOwner(recorder *quality.Recorder, tap AttemptFlowAppend) *foldOwner {
	f := &foldOwner{recorder: recorder, tap: tap}
	f.seamFn = f.append
	return f
}

// arm binds the next dispatch's flow append to one real plan attempt: a
// plan-backed request that never begins a dispatch (e.g. price-precheck
// rejection) records no flow and is never counted incomplete. Walk inputs are
// extracted now (pointers dereferenced, lane coded, hex decoded) so the stash
// never references scheduler memory.
func (f *foldOwner) arm(attempt api.Attempt) {
	f.route = pipelineID(attempt.RouteClassID)
	f.gen = attempt.RoutingGeneration
	f.cur = packedArm{
		account: attempt.AccountID,
		ordinal: attempt.Ordinal,
		lane:    foldLaneCodeOf(attempt.Lane),
		hasPrev: attempt.PreviousAccountID != nil,
	}
	if attempt.PreviousAccountID != nil {
		f.cur.prevAcct = *attempt.PreviousAccountID
	}
	f.armed = true
}

// append is the single flow seam: plan-canonical dispatches stash one real
// edge; the observation tap (when wired) sees every completed outcome.
// Stash rejections (beyond cap-8) are counted at the same site by the
// owner's cap-overflow counter and never rewrite the last real edge.
func (f *foldOwner) append(outcome AttemptOutcome) {
	if f.armed {
		code := foldOutcomeCodeOf(flowOutcomeToken(outcome))
		if f.nedges >= len(f.edges) {
			if f.recorder != nil {
				f.recorder.FlowOwner().NoteCapOverflow()
			}
		} else {
			e := packedEdge{
				account: f.cur.account,
				prev:    f.cur.prevAcct,
				ordinal: f.cur.ordinal,
				lane:    f.cur.lane,
				outcome: code,
			}
			if outcome.Terminal {
				e.flags |= foldEdgeTerminal
			}
			if f.cur.hasPrev {
				e.flags |= foldEdgeHasPrev
			}
			f.edges[f.nedges] = e
			f.nedges++
			f.lastOut = code
			f.hasLast = true
		}
	}
	if f.tap != nil {
		f.tap(outcome)
	}
}

// settle runs once on loop exit. A chain that recorded dispatches is emitted
// through the completion walk (the last edge force-marked terminal on
// exhaustion, minute bucket minted once); an armed-but-empty, panicked, or
// terminal-less chain takes the Close rows (incomplete iff nonterminal).
// Handled success or failure always carries a terminal edge and emits.
func (f *foldOwner) settle(panicked bool) {
	if f == nil || f.settled {
		return
	}
	f.settled = true
	owner := foldRecorderOwner(f.recorder)
	if f.nedges == 0 {
		// Never recorded a dispatch: armed-but-abandoned closes as the
		// honest incomplete signal; never-armed records nothing at all.
		if f.armed && owner != nil {
			owner.NoteIncompleteChain()
		}
		return
	}
	terminal := false
	for i := 0; i < f.nedges; i++ {
		if f.edges[i].flags&foldEdgeTerminal != 0 {
			terminal = true
		}
	}
	if panicked || !f.hasLast {
		if !terminal && owner != nil {
			owner.NoteIncompleteChain()
		}
		return
	}
	if owner == nil {
		return
	}
	if !terminal {
		f.edges[f.nedges-1].flags |= foldEdgeTerminal
	}
	bucket := clockMinute()
	routeVal := domain.RouteClassIDVal(f.route)
	gen := int64(f.gen)
	owner.FoldChain(bucket, f.nedges, func(i int) (
		route domain.RouteClassIDVal,
		accountID, prevAccount, generation int64,
		ordinal uint8,
		lane, outcome, prevOutcome string,
		isTerminal, hasPrev bool,
	) {
		e := f.edges[i]
		route = routeVal
		accountID = e.account
		generation = gen
		ordinal = e.ordinal
		lane = foldLaneTokenOf(e.lane)
		outcome = foldOutcomeTokenOf(e.outcome)
		if i > 0 {
			prevOutcome = foldOutcomeTokenOf(f.edges[i-1].outcome)
		}
		isTerminal = e.flags&foldEdgeTerminal != 0
		if e.flags&foldEdgeHasPrev != 0 {
			prevAccount = e.prev
			hasPrev = true
		}
		return
	})
}

func foldRecorderOwner(recorder *quality.Recorder) *quality.FlowOwner {
	if recorder == nil {
		return nil
	}
	return recorder.FlowOwner()
}

// clockMinute mints the completion minute bucket (once per settle — every
// fact of the chain carries the identical bucket, so no cross-minute
// scatter at expansion).
func clockMinute() int64 { return time.Now().UTC().Truncate(time.Minute).Unix() }

// beginDispatch creates the one owner observation for one real upstream
// dispatch, before attempt.call. The observation exists only on the plan's
// canonical attempt identity (threaded settle value —): a dispatch
// without a valid recorded attempt gets no observation and no flow binding —
// nothing is ever recorded under a fabricated identity.
func (p *Proxy) beginDispatch(ctx context.Context, sel *api.Selection, attempt api.Attempt, flow *foldOwner, pin domain.EgressPin) (context.Context, *dispatchObservation) {
	if sel == nil {
		return ctx, nil
	}
	appendFlow := p.pipelineFlowAppend
	if flow != nil {
		appendFlow = flow.seamFn
	}
	observer, ok := p.pipelineObserver(sel, attempt, appendFlow)
	if !ok {
		return ctx, nil
	}
	if flow != nil {
		flow.arm(attempt)
	}
	d := &dispatchObservation{observer: observer, base: pipelineBase(attempt), pin: pin}
	return context.WithValue(ctx, ctxKeyDispatch{}, d), d
}

// observeDispatchFailure completes the owner observation for a handled=false
// classification. Health marking stays with the loop's Classify→MarkResult
// path (rule punish gating), so health is nil here. Caller-collected usage/TTFT
// written on the uncommitted exit (withCarriedUsage) are overlaid so a
// pre-commit stream failure keeps the partial usage it already saw (§3.7).
//
// 拒收（Validate 失败）不向上传播——观测面不是请求成败的责任人——但也**不得
// 静默**：两条出口都走 noteObservationRejected（计数 + Warn），否则「计数 =
// 观测面拒收总数」恰好在这条缝上失效。这条缝今天可达（不是理论缺口）：code 是
// 上游状态码原样进来——streamUpstreamStatus 只把 2xx-非-200 归一 502，其余
// （含 1xx/3xx）原样透传，非流式 images 站点连归一都不做——而
// AttemptOutcome.Validate 拒收 1xx/3xx/>599。
func (p *Proxy) observeDispatchFailure(d *dispatchObservation, outcome AttemptOutcome, hard bool) {
	if d == nil || d.observer == nil {
		return
	}
	outcome = withCarriedUsage(outcome, d)
	if outcome.Result == ResultClientCancel {
		if err := d.observer.Cancel(outcome); err != nil {
			p.noteObservationRejected(outcome, err)
		}
		return
	}
	// Preserve the dispatch projection, not the recovery decision. A missing
	// transport error cannot make not_sent terminal, and a hard pin removes
	// the account-fatal exception. foldOwner closes the last real edge.
	if outcome.HTTPStatus == 0 || (hard && outcome.AccountFatal) {
		outcome.Terminal = !retryableFailure(int(outcome.HTTPStatus), false)
	}
	if err := d.observer.Complete(outcome, nil); err != nil {
		p.noteObservationRejected(outcome, err)
	}
}

// withCarriedUsage overlays caller-collected usage/TTFT (written by the
// uncommitted exit helper) onto a handled=false failure outcome; nil observation
// or unwritten fields leave the outcome unchanged (zero-value overlay).
func withCarriedUsage(o AttemptOutcome, d *dispatchObservation) AttemptOutcome {
	if d == nil {
		return o
	}
	o.Usage = d.base.Usage
	o.Timing.TTFTMS = d.base.Timing.TTFTMS
	return o
}
