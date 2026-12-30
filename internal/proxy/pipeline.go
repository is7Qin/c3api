// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/coder/websocket"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

// REST、search、Responses WS、Gemini countTokens 与 Files 共用入口准入。
// 除 Files 外还共用 failover 循环（分类 + 耗尽记录），差异点收口成两个窄接口：
//   - upstreamAttempt：单次上游尝试（chat/search/WS 各自实现——分流/拨号/
//     relay/错误文本来源/Warn 文案等差异留在各自文件，不强行统一）
//   - pipelineSink：循环收尾写出（httpSink: HTTP 信封；wsSink: WS 错误事件帧）
// 不造阶段表/配置驱动（过度抽象否决——评审 b06："抽共享阶段函数"）。

// 低余额用户级并发上限（纯函数）：原上限不限（cur==0）或大于 cap → 取 cap；
// 否则维持原值（min 语义）。cur<0 不可达（用户写面拒绝负 max_concurrency）。
func capLowBalanceUserConc(cur, cap int) int {
	if cur == 0 || cur > cap {
		return cap
	}
	return cur
}

// precheckNeedsMultiplier 预检「必须判倍率」判据（spec 2026-12-12 §5，**唯一实现**）：
//
//	!payerOK（组织拒付：任何车道都判，含 search 的 precheckBalance=false）
//	|| (precheckBalance && payerID == 0 && 个人可花缺失/非正)
//
// 抽成纯函数而不是留在 guardPipeline 内联：真值矩阵（含 search 车道、org 不可用、
// 个人可花边界）要能穷举断言，而那段的 ctx/响应写出无法在单测里铺开。调用点仍只有
// 一处（guardPipeline）。
//
// spec wallet-spendable §5：个人付款这一支的入参从**余额**改成**可花**（
// `Balances.SpendableOf` = 余额 + 未过期授信，唯一派生点）。`!haveWallet` 与今天同义
// （快照缺失 ⇒ 402，安全侧）；`spendable <= 0` 是今天 `bal <= 0` 的同义（透支余额 +
// 授信仍不抵也落这一支）。
func precheckNeedsMultiplier(payerID int64, payerOK, precheckBalance, haveWallet bool, spendable int64) bool {
	return !payerOK || (precheckBalance && payerID == 0 && (!haveWallet || spendable <= 0))
}

// precheckError 仅在需要判倍率时调用：免费放行，否则按付款决议返回对应的 402。
func precheckError(payerOK bool, mult int) *formatError {
	if mult == 0 {
		return nil
	}
	if !payerOK {
		return errOrgPayerUnavailable
	}
	return errInsufficientBalance
}

// guardPipeline 绑定 reqMeta → 鉴权 → **组资格** → quota → 余额预检/低余额钳制(可选) → 两级并发
// 门禁 → 限流；任一失败已写响应并记录，返回 ok=false（失败路径 inflight 减量
// 由内部完成——等价现状各失败分支 return 时 defer 已生效；401/403/429/402 无并发
// 槽占用，限流失败已回滚门禁）。precheckBalance=false 仅跳过个人可花预检
// （search 仍判组织拒付）；cap>0 时 search 仍读快照做低余额钳制。成功返回
// (ctx, rm, level, true)：
//   - ctx 只在入口绑定一次 rm，随准入、派发和日志传递；r 保留原始传输上下文，
//     不复制、不改写。另返回同一个 rm 供入口补 tier、移交门禁。
//   - level 兼容旧门禁调用；转发入口只 defer 可变的 rm 所有权（等待会归还再获取）：
//     defer p.inflight.Add(-1)
//     defer rm.releaseGate()
//     先释门禁后减 inflight——与现状 defer LIFO 同序；WS 场景释放延到 relay
//     会话结束——门禁覆盖整个长会话（同现状语义）。
func (p *Proxy) guardPipeline(w http.ResponseWriter, r *http.Request, format domain.RequestFormat, reqID string, start time.Time, precheckBalance bool) (ctx context.Context, owner *reqMeta, level int, accepted bool) {
	p.inflight.Add(1) // 优雅停机等在途归零（main waitForInflight 轮询 Inflight()）
	// 鉴权前提取 clientIP，确保 401 和其它拒绝行都能由 logWithCtx 盖章。
	rm := &reqMeta{clientIP: clientIP(r, p.cfg.BehindCDN), format: format}
	// 只有成功移交后才由入口 defer 释放；失败或重验 panic 不能泄漏在途名额。
	defer func() {
		if !accepted {
			rm.releaseGate()
			p.inflight.Add(-1)
		}
	}()
	ctx = context.WithValue(r.Context(), ctxKeyReqMeta{}, rm)
	meta, snap, ok := p.auth.authenticate(r, false)
	if !ok {
		writeGatewayTypeError(w, format, errInvalidKey)
		// 401 鉴权失败转 recordRejected（无效 key 洪水残留向量——
		// 401 也进 err_logs 错误审计，不再走 usage_logs 明细路径）。
		p.recordRejected(ctx, reqID, 0, 0, "", "", format, http.StatusUnauthorized, domain.ErrAuth, 0, usageTuple{}, start, errInvalidKey.msg)
		return nil, nil, 0, false
	}
	groupID := meta.GroupID
	// 原地补齐身份，后续 tier、付款决议也写回同一个 rm。
	rm.meta = projectKey(meta)

	// 组资格硬生效（鉴权后、quota 前；一次 bool 读 + 一个分支，零 DB/零分配/
	// 零锁）：KeyMeta.GroupEntitled 零值 = 拒绝（fail-closed）——未授予私有组 /
	// 组软删 / 组织授予失效 → 403 group not entitled（不泄露组名/可见性）。
	// **必须在写入身份投影之后**（err_logs 的 user_id/key_id 来自 rm.meta，
	// 提前则归属 0/0）且**在 quota 块之前**（未授权 key 无论额度耗尽与否都是
	// 403，不漏成 429；可花预检同理不漏成 402）。错误分类 domain.ErrAuth：403
	// 与 401 同属「凭据/授权」失败，proxy 无 403 先例，不新增 ErrorType 枚举
	// （那是公共契约）。
	if !meta.GroupEntitled {
		writeGatewayTypeError(w, format, errGroupNotEntitled)
		p.recordRejected(ctx, reqID, groupID, 0, "", "", format, http.StatusForbidden, domain.ErrAuth, 0, usageTuple{}, start, errGroupNotEntitled.msg)
		return nil, nil, 0, false
	}

	// quota 检查在并发 acquire 之前（评审提醒①：失败无并发槽副作用；
	// 未设置额度 key 短路零成本；预算耗尽 → gate 内 DB 复核认领后再判定）
	if p.cfg.BillingCapture && meta.HasQuota && p.auth.QuotaExhausted(meta) {
		writeGatewayTypeError(w, format, errQuotaExhausted)
		p.recordRejected(ctx, reqID, groupID, 0, "", "", format, http.StatusTooManyRequests, domain.Err429, 0, usageTuple{}, start, errQuotaExhausted.msg)
		return nil, nil, 0, false
	}
	// 可花预检 + 付款主体决议 + 低余额用户级并发钳制（计费；无槽位问题）：快照读
	// 零 DB（滞后 ≤ BalanceRefreshInterval，多实例条件扣 DB 兜底）。**单次**快照
	// 读——钳制判定与预检共用同一个 `SpendableOf` 派生值（余额 + 未过期授信），不
	// 二次读（`precheckBalance==false` 且 `capConc<=0` 时不读：search 车道 + 钳制关）。
	//
	// 顺序不可交换（spec 2026-12-12-org-shared-balance §5 冻结）：
	//  ① `ResolvePayer` 每请求**恰一次**（K4；0 个人 / orgID 组织 / ok=false 组织
	//     不可用），结果写 `rm.payerID`（K2 唯一写点；出生盖章在 logWithCtx，不改）。
	//  ② 需判倍率的两条路：组织拒付（`!payerOK`，**任何车道**都判——含 search 的
	//     `precheckBalance=false`，否则组织拒付静默退化成扣成员个人余额）与个人付款
	//     且余额不足（仅 `precheckBalance` 时判）。
	//  ③ `EffectiveMultiplier` 在整个 pipeline **只有这一处调用点**；mult==0 ⇒ 免费
	//     放行（K3 免费优先：无视组织拒付与余额不足，payer 照常盖章）。
	//  ④ payerID>0 时**不参与 402 判定**（不等于「不读个人余额」：capConc>0 的钳制
	//     仍读它）。
	//
	// 必须在 `if p.cfg.BillingCapture && p.bill != nil` 内：关计费时既无 payer 决议
	// 也无 402（ok 默认 true 等价形态）。
	capConc := p.cfg.LowBalanceConcCap
	if p.cfg.BillingCapture && p.bill != nil {
		payerID, payerOK := p.bill.Balances.ResolvePayer(meta.UserID)
		rm.payerID = payerID // K2：guardPipeline 是 reqMeta.payerID 的唯一写点
		// 条件读纪律与现状逐字一致：只有 precheckBalance 或钳制开启时才读个人可花。
		// 判据是**可花**（余额 + 未过期授信，spec wallet-spendable §5）：账上有未过期
		// 授信的用户既不因低余额被钳制，也不被 402——两处共读这**一次**读值。
		needSpendable := precheckBalance || capConc > 0
		var spendable int64
		var haveWallet bool // 快照里是否有该用户钱包条目（缺条目 = 安全侧 402）
		if needSpendable {
			spendable, haveWallet = p.bill.Balances.SpendableOf(meta.UserID)
		}
		if capConc > 0 && haveWallet && spendable < p.cfg.LowBalanceConcThresholdMilli {
			rm.clamped = true
			rm.meta.UserMaxConc = capLowBalanceUserConc(meta.UserMaxConc, capConc)
		}
		needMult := precheckNeedsMultiplier(payerID, payerOK, precheckBalance, haveWallet, spendable)
		// 必须先判再查倍率（TestEffectiveMultiplierOnlyWhenNeeded）：健康路径零额外查询。
		if needMult {
			if e := precheckError(payerOK, p.bill.Balances.EffectiveMultiplier(meta.UserID, groupID)); e != nil {
				writeGatewayTypeError(w, format, e)
				p.recordRejected(ctx, reqID, groupID, 0, "", "", format, e.status, domain.ErrBilling, 0, usageTuple{}, start, e.msg)
				return nil, nil, 0, false
			}
		}
		rm.freeOnly = needMult // 需要倍率且通过预检 ⇒ 仅限免费，不随收尾时的倍率改变。
	}
	var blocked gateSlot
	rm.held, blocked = p.auth.gate.take(snap, &rm.meta, true)
	// 写者先标记退役再检查在途数；读者抢占后再读标记，两者之间不会漏掉
	// 旧 raw 的迟到占用。跨发布必须回到原始凭据验证，不能仅以 ID 查新计数器。
	if retired := snap.quotaRetiring.Load(); retired || rm.held.user == nil {
		if retired {
			rm.releaseGate()
			blocked = gateSlot{}
		}
		e := errInvalidKey
		if retired || blocked.counter != nil {
			e = p.waitGate(ctx, r, rm, nil, 0, nil, snap, blocked)
		}
		if e != nil {
			p.rejectAdmission(ctx, w, rm, reqID, "", start, e)
			return nil, nil, 0, false
		}
	}
	return ctx, rm, rm.held.level(), true
}

// attemptState 单次尝试的格式差异输入（各格式只用自己字段，未用字段零值）。
// **按值传递**（栈拷贝零分配）——attempt/sink 均为 New 构造的无状态单例
// （同 callers map 惯例），per-request 差异状态全部经本结构流入：per-request
// 构造 attempt 结构体会逃逸堆（failoverLoop 体量超内联预算，接口转换必逃逸
// ——用户红线：热路径零新增分配）。
type attemptState struct {
	// chat（handleFormat）：
	format      domain.RequestFormat // 客户端格式（streaming-required 400 记录用）
	routeFormat domain.RequestFormat // 路由格式（images codex 分流判定）
	caller      UpstreamCaller       // 直连调用器（codex 分流复位基准）
	retained    int                  // 退避时仍持有的缓冲容量（HTTP 请求含改写前原体 + 待收尾的拒绝体）
	// resp-ws（HandleResponsesWS）：
	client   *websocket.Conn
	firstTyp websocket.MessageType
	first    []byte
	// forcedTier 命中分组级 service_tier 强制覆盖时的线上（wire）值（空 = 无）：
	// 首帧预处理点（prepareWSFirstFrame）统一注入，拨号与 relay 用同一份字节。
	forcedTier string
	// 仅退避或更正输入后分配，后续派发共用同一期限。布尔位紧排，按值传递的大小不变。
	retryDeadline  *time.Time
	end            *responseEnd // borrowed only by the final sink; never an input to a new attempt
	restrictedUsed bool         // 已用过未提交拒绝的恢复机会，包括不等待的换号
	stream         bool         // 流式标志（读请求阶段提取，恒定）
	stripTier      bool
	wsQueued       bool // 准入已启动 Reader；relay 前拒绝不再等客户端关闭握手
	wsDelayed      bool // a retry actually parked, not just a shared deadline
	writeExpired   bool // any previous or current watcher expired this HTTP wire
	// hardContinuation（Responses REST/WS）：已解析的续接绑定或受管文件引用——
	// 类型化重试矩阵对 hard 尝试恒不迁移（绑定账号失败即终态）。
	hardContinuation bool
	wireCommitted    bool // monotonic across attempts; never retain an earlier stream writer
}

// upstreamAttempt 一次上游尝试（三格式各自实现；语义与现状循环内分类输入一
// 致）：
//   - code：0=连接级/凭据错、4xx、429、5xx（WS 拨号 5xx 归原样——修复性声明）
//   - handled=true → 请求已处理完毕（成功/客户端断开/流中止已记录；本地拒绝
//     已写出无记录），流内 4xx 可用 code + callErr 回传观测证据，countTokens 传输失败
//     以 code=0 + callErr 回传出口证据。不再分类、写出或释放；false → 供骨架分类。
//   - respBody：可公开的上游拒绝内容（HTTP 原体、WS 拨号仅上游 message）或明确的协议拒绝。
//   - callErr：内部原因链，供分类和诊断，不能冒充拒绝体；Warn 由 attempt 内部代发。
//     **handled=false 且 code==0 必须带 callErr**：typed retry matrix 的网络判据就是
//     `code==0 && callErr != nil`（retryOutcomeForAttempt），缺它 = 不迁移。
type upstreamAttempt interface {
	call(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, body []byte, st attemptState) (code int, respBody []byte, hdr http.Header, handled bool, callErr error)
}

// pipelineSink 循环收尾写出（HTTP 信封 vs WS 错误事件帧）。
//
// **形状差异只由 sink 回答，骨架不再做类型断言**（spec backlog-cleanup-2 §4 S1.4）：
// 旧骨架用 `sink.(*wsSink)` 在四个耗尽分支 + 一个 4xx 分支里分派，任何新 sink
// （`geminiCountTokensSink`）都会静默落进 HTTP 分支、把自己的协议面写坏。现在每种
// 「上游事实」在接口上各有一个方法，HTTP/WS 各自实现；新增 sink 只需内嵌
// `httpSink`（拿 HTTP 语义的默认实现）并覆盖真正不同的那一两个方法。
//
// writeUpstreamMessage 只接收规则文案或固定句，不接收诊断文本。
type pipelineSink interface {
	writeQuota(w http.ResponseWriter, st attemptState, notBefore time.Time)
	// 4xx 确定性拒绝；status 是规则输出，upstream/cause 是当跳原归因。
	writeUpstreamRejection(w http.ResponseWriter, st attemptState, status int, body []byte, upstream int, cause error, key string)
	writePrecheckRejected(w http.ResponseWriter, st attemptState) // 缺价 402 本地拒绝（骨架 precheck 失败收尾；http writeErr / ws 错误帧）
	// writeUpstreamMessage 上游/规则文案（status 保留上游码：http upstream_error
	// 形状 / ws 错误帧；gemini 走 google 信封）。
	writeUpstreamMessage(w http.ResponseWriter, st attemptState, status int, msg string)
	// writeExhaustedBody 耗尽收尾：最后一跳的上游错误体（http 原样透传、
	// gemini 归一封套；ws 错误帧取体文本）。
	writeExhaustedBody(w http.ResponseWriter, st attemptState, status int, body []byte, key string)
}

// passthroughStatus 统一公式 status=ResponseCode!=nil?*ResponseCode:upstream
// 单点共用，消除 4xx/耗尽分支重复。
func passthroughStatus(then domain.RuleThen, upstream int) int {
	if then.ResponseCode != nil {
		return *then.ResponseCode
	}
	if upstream == 0 {
		return http.StatusBadGateway
	}
	return upstream
}

// 向上取整时先减再加，避免极大时长溢出。只有普通 429 会在无提示时回退到 1s。
func applyRetryHint(w http.ResponseWriter, notBefore time.Time) bool {
	if !notBefore.IsZero() {
		if left := time.Until(notBefore); left > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt(1+int64((left-1)/time.Second), 10))
			return true
		}
	}
	return false
}

func applyPassthroughHeader(w http.ResponseWriter, then domain.RuleThen, hdr http.Header, status int, notBefore time.Time) {
	if then.ResponseCode != nil || status == http.StatusTooManyRequests && applyRetryHint(w, notBefore) {
		return
	}
	if hdr != nil {
		if v := hdr.Get("Retry-After"); v != "" {
			w.Header().Set("Retry-After", v)
			return
		}
		if v := hdr.Get("X-Retry-After"); v != "" {
			w.Header().Set("Retry-After", v)
			return
		}
	}
	if status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "1")
	}
}

// failoverLoopWithPlan owns each dispatched failure: classify and decide before
// applying health, observing, recording and finally writing or advancing the plan.
// Only sel owns a live lease. lastSel identifies the last real dispatch even if
// a later reservation expires before dispatch. countTokens skips price checks.
func (p *Proxy) failoverLoopWithPlan(ctx context.Context, w http.ResponseWriter, r *http.Request, format domain.RequestFormat, reqID string, groupID int64, start time.Time, reqModel string, body []byte, sel *api.Selection, plan scheduler.AttemptPlan, attempt api.Attempt, st attemptState, upstream upstreamAttempt, sink pipelineSink, precheck bool) {
	var (
		last          attemptDisposition
		d             recoveryDecision
		capacityHop   recoveryTarget // actual plan edge, never inferred from budget or the spent bit
		lastSel       *api.Selection
		lastOrdinal   uint8
		lastStream    *domain.StreamObservation
		lastErr       error
		lastHdr       http.Header
		lastBody      []byte
		lastNotBefore time.Time
		last403       *codex403Failure
		revised       []byte // non-nil also consumes this operation's one input change
	)
	// Fold-at-source ownership: this loop is the SOLE producer. One
	// request-local stash per plan-backed dispatched request, only when the
	// quality recorder is wired; a dispatch without a canonical plan attempt
	// never arms the stash and fabricates no fact.
	// settle runs after cleanup (outer defer): the completion walk emits exactly
	// once on recorded chains, or records the Close-row signal on
	// panic/abandon/no-terminal.
	var flow *foldOwner
	if p.qualityRecorder != nil {
		flow = newFoldOwner(p.qualityRecorder, p.pipelineFlowAppend)
	}
	panicked := false
	var fallbacks []wsFallbackSample
	defer func() {
		flow.settle(panicked)
		// Synchronous logging must not precede retry decisions, cleanup or settlement.
		if !panicked && len(fallbacks) != 0 {
			p.warnWSFallbacks(reqID, format, st.routeFormat, fallbacks)
		}
	}()
	// ponytail: panic guard — any panic in attempt.call must release leased slot, otherwise concurrency leaks.
	defer func() {
		if rc := recover(); rc != nil {
			panicked = true
			if sel != nil {
				sel.HandleOrDetached().Release()
			}
			panic(rc)
		}
	}()
	// The write session can outlive observation. Keep the current dispatch
	// anchored through every exit, including a panic in the caller or final sink.
	var openDispatch *dispatchScope
	var cancelRetry context.CancelFunc
	defer func() {
		if openDispatch != nil {
			openDispatch.write.release()
		}
		if cancelRetry != nil {
			cancelRetry()
		}
		openDispatch.abandon()
	}()
	maxAttempts := p.normalizedAttempts()
	// A review deadline belongs to this attempt only. Native WS bounds the
	// opening and first round separately so the relay can outlive the check.
	dispatchCtx := ctx
	var reviewDeadline time.Time
	var reviewOpenExpired bool
	review := scheduler.QuotaCheckFor(sel)
	if review != nil && st.client == nil {
		bounded, cancel := context.WithDeadlineCause(ctx, review.Deadline(), errGatewayUpstreamTimeout)
		dispatchCtx, cancelRetry = bounded, cancel
		// Write and Flush do not observe ctx. Arm once, before the relay's
		// cancellation watcher can shorten the deadline. On handled exits
		// net/http owns the final buffered flush and connection reset.
		if http.NewResponseController(w).SetWriteDeadline(review.Deadline()) == nil {
			reviewDeadline = review.Deadline()
		}
	}
	for dispatched := 1; dispatched <= maxAttempts; dispatched++ {
		// 用量身份（规格 §3）：每轮当次选中解析——Search 走既有
		// mappedFor 推断（不触达 Selection 身份方法），其余格式直取
		// Selection.LogMappedModel（implicit 留空）。终态日志只记录 explicit
		// 非 identity 目标；价格模型由 Selection.PriceModel 独立派生。
		mapped := usageIdentity(format, sel, reqModel)
		// 缺价预检（预检按格式切换）：每轮 sel 更新后、Call 前
		// 查价——计费启用时模型无价格 → 释放并发槽 + 402（不按 0 计价），零 DB
		// （快照读）。Selection 保持模式语义：implicit 用客户端模型，explicit/
		// 无映射用上游目标。images 格式查统一价格快照 image 分量（跳过 chat
		// 价预检——纯 image 价模型无 token 行，chat 预检会先行 402 误杀，
		// "image 分量定生死"轮不到执行）；其余格式照旧。
		if precheck && review == nil && p.failoverPrecheckPrice(ctx, format, reqID, groupID, start, reqModel, mapped, sel) {
			sel.HandleOrDetached().Release()
			sel = nil
			sink.writePrecheckRejected(w, st)
			return
		}
		// Dispatch ownership: exactly one owner-created AttemptContext + observer
		// per real upstream call, begun before the call and completed exactly
		// once — by the caller (handled=true terminal) or by the loop here
		// (handled=false classification). Only a new dispatch replaces the
		// cleanup anchor; completion of an observation does not.
		if dispatched > 1 {
			if ok, local := p.retryReady(ctx, st.retryDeadline, st.wsDelayed, d.capacity); !ok {
				sel.HandleOrDetached().Release()
				sel = nil
				if local != nil {
					p.rejectRetry(ctx, w, st, reqID, reqModel, start, local)
					return
				}
				break
			}
			// Keep the review guard through reservation, pricing and admission.
			// Only this eligible successor can inherit the wire. An actual
			// watcher expiry on a committed wire already vetoed recovery.
			if !reviewDeadline.IsZero() {
				reviewOpenExpired = false // never try a failed clear again at the final sink
				if http.NewResponseController(w).SetWriteDeadline(time.Time{}) != nil {
					sel.HandleOrDetached().Release()
					plan.AbandonLastAttempt()
					sel = nil
					break
				}
				reviewDeadline, st.writeExpired = time.Time{}, false
			}
		}
		if deadline := st.retryDeadline; deadline != nil {
			if st.client != nil {
				if st.wsDelayed && p.wsConns != nil {
					p.wsConns.promote(st.client)
				}
			} else if cancelRetry == nil {
				retryCtx, cancel := context.WithDeadlineCause(ctx, *deadline, errGatewayUpstreamTimeout)
				dispatchCtx, cancelRetry = retryCtx, cancel
			}
		}
		callCtx, dispatch := p.beginDispatch(dispatchCtx, sel, attempt, flow, scheduler.SelectedPin(&plan))
		openDispatch = dispatch
		if dispatch != nil && attempt.Ordinal == 1 {
			p.noteFirstRoute(plan.FirstRouteReason(), st.hardContinuation)
		}
		// 上游耗时（attempt_logs.latency_ms）：只量真实 dispatch 的两端。成功路径
		// 只多一次 clock gettime（time.Since 留在 handled 判定之后——成功那跳连
		// 这行都不执行），零分配零写入（配对基准见 attempt_log_test.go）。
		input := body
		if revised != nil && st.acceptsInputCorrection(sel) {
			input = revised
		}
		callStart := time.Now()
		code, respBody, hdr, handled, callErr := upstream.call(callCtx, w, r, reqID, groupID, start, sel, reqModel, input, st)
		var latency time.Duration
		var advice recoveryEvidence
		var correction sdkbridge.InputCorrection
		var pressure wsPressure
		var stream streamReturn
		var observation *domain.StreamObservation
		if handled {
			fallbacks = dispatch.sampleWSFallback(fallbacks, format, sel.CredentialType)
			if callErr == nil {
				return // 普通终态：成功、断开、本地拒绝或无直接证据的读错。
			}
			if code == 0 { // countTokens writes its own terminal transport response.
				noteProxyFailure(ctx, &plan, callErr)
				return
			}
			respBody = nil // 已收尾只认本跳原始读错，不从响应体推断来源。
		} else {
			latency = time.Since(callStart)
			var recognized bool
			if dispatch != nil {
				if h := dispatch.handoff; h != nil {
					stream, pressure, recognized = h.stream, h.pressure, h.recognized
					observation = h.observation
					st.writeExpired = st.writeExpired || h.writeExpired
				}
				if review != nil && code == 0 && dispatch.write.out == nil && !reviewDeadline.IsZero() {
					reviewOpenExpired = !time.Now().Before(reviewDeadline)
				}
				// Keep a committed terminal's exclusive target even when its
				// writer was revoked. Only the joined watcher proves wire expiry.
				if (!stream.activeWrite() || stream.writeBlocked) && dispatch.write.release() {
					st.writeExpired = true
				}
			}
			last403 = nil
			if stream.route != routeLocal {
				advice = stream.evidence
				if stream.route == routeUncommitted {
					correction = stream.correction
				} else {
					st.wireCommitted = true
				}
			} else {
				// No read receipt: only the outer call-time marker can grant recovery.
				correction = currentCorrection(callErr)
				callErr, advice = unwrapRecoveryEvidence(callErr)
				last403, _ = callErr.(*codex403Failure)
				if last403 != nil {
					callErr = last403.err
				}
			}
			if q, ok := callErr.(*quotaRefusal); ok {
				// A 429 projection cannot grant replay for a terminal transport
				// status or enter the unsent turn's delay/ReservePrevious path.
				advice.veto = advice.veto || advice.unsent || code != 0 && !retryableHTTPStatus(code)
				advice.notBefore = q.notBefore
				code, respBody, hdr = http.StatusTooManyRequests, nil, nil
			}
			// The loop owns the shared HTTP budget across providers, including
			// preparation and stream opens that return only the transport error.
			if cancelRetry != nil && code == 0 && !recognized && stream.route == routeLocal && !errors.Is(callErr, errGatewayUpstreamTimeout) {
				callErr = markGatewayBudget(dispatchCtx, callErr)
			}
		}
		// 唯一观测点：未收尾仍须有上游体，且在耗时采样之后、本地分类之前。
		// 已收尾只读当跳快照标量，不能再分类、投递 attempt 或释放租约。
		if sel != nil && (handled || len(respBody) > 0) {
			p.observeUpstreamReject(reqID, format, st.routeFormat,
				sel.AccountID, sel.TemplateID, upstreamKeyOf(sel), attempt.Lane, code, input, respBody, callErr)
		}
		if handled {
			return
		}
		// Keep the real dispatch separate from the client-facing classification.
		// Only the ingress context can establish a disconnect, not the shared budget.
		final := stream.route == routeBound || stream.capacity
		clientCancel := !final && dispatchClientCancel(ctx, code)
		failure := retryOutcomeForAttempt(attempt, code, callErr, clientCancel)
		failure.localPressure = (stream.capacity || pressure.reason != "") && code == 0 && failure.IsFailed()
		last = p.classifyFailoverAttempt(sel, failure, respBody, callErr)
		if last.face == clientDisconnected && st.stream && st.client == nil {
			// Only this existing 499 verdict can add ingress evidence after
			// handoff. A disconnect before Output has no byte or terminal sample.
			var detail domain.StreamObservation
			if observation != nil {
				detail = *observation
			}
			detail.Signals |= requestSignal(r.Context())
			observation = &detail
		}
		// A joined watcher actually expired the wire. Only the unused deadline
		// of an idle review may be cleared for a real, eligible successor.
		deadWire := st.writeExpired && (st.deliveredCommitted() || reviewDeadline.IsZero())
		advice.veto = advice.veto || stream.capacity || last.face == localRejection || last.localPressure || deadWire
		if last.localPressure && pressure.reason != "" {
			last.message = pressure.diagnostic(last.message)
		}
		in := recoveryInput{
			outcome: failure, remaining: maxAttempts - dispatched, evidence: advice,
			classified: last.kind == rule.Kind429 || last.face == upstreamRejection, punish: last.punish,
			default429: last.default429, capacityHop: capacityHop,
			canRevise: correction.Available() && st.acceptsInputCorrection(sel), correctionUsed: revised != nil,
			restrictedUsed: st.restrictedUsed, committed: st.deliveredCommitted(),
			// Admission is independent of this hop's frozen attribution. A late
			// disconnect can stop recovery even on an isolated egress failure.
			bound: stream.route == routeBound, canceled: !final && ctx.Err() != nil, now: time.Now(),
		}
		if advice.capacityRefusal {
			in.evidence.capacityRefusal = last.kind == rule.Kind429 && last.quota == nil && review == nil && pressure.reason == ""
		}
		if in.canRevise || in.evidence.capacityRefusal {
			in.outcome = withCarriedUsage(failure, dispatch)
		}
		in.outcome.HardContinuation = st.hardContinuation
		d = decideRecovery(in)
		if d.first == recoveryRevised {
			revised, failure.RevisedInput = correction.Apply(body)
			failure.Terminal = !failure.RevisedInput
			st.retained += cap(revised)
		}

		// Cancellation was already classified. A first-hop proxy fault affects
		// only that egress, not the account, even if the client now disconnects.
		isolated := !last.localPressure && last.kind == rule.KindNetwork && scheduler.NoteProxyFailure(&plan, callErr, time.Now())
		if last.quota != nil {
			p.reportQuota(ctx, sel, scheduler.QuotaSource(sel), groupID, last.quota)
		} else if last.punish && !isolated && !(last.default429 && d.capacity && d.first == recoveryPrevious) {
			p.sched.MarkResult(sel.AccountID, last.kind, nil, last.status, last.message, sel.Model)
		}
		p.observeDispatchFailure(dispatch, failure, st.hardContinuation)
		p.recordFailedDispatch(ctx, failure, reqID, format, callErr, last.message, latency)

		// A fast independent review can disable the account. Sign only after
		// recording the original failure, while this dispatch owns the lease.
		if last.status == 0 && last.kind == rule.Kind5xx && !last.localPressure && !st.writeExpired &&
			dispatch.wantsSIWCReview() && callCtx.Err() == nil {
			if ticket, ok := scheduler.SIWCReviewFor(sel); ok {
				p.siwcEligibility.TrySubmit(ticket)
			}
		}
		if last.face == accountFatalAudit {
			l := p.failoverAttemptLog(ctx, reqID, groupID, sel.AccountID, reqModel, mapped, format, start, attempt.Ordinal, last)
			l.Stream = observation
			p.recordAttemptLog(ctx, start, sel, l) // Separate audit; the loop still owns the lease.
		}
		lastSel, lastOrdinal, lastStream = sel, attempt.Ordinal, observation
		lastErr, lastHdr, lastBody, lastNotBefore = callErr, hdr, respBody, advice.notBefore
		if code == 0 || failure.AccountFatal {
			lastBody = nil // private diagnostics never become public exhaustion bodies
		}
		var previous domain.EgressPin
		if d.onExhausted == recoveryPrevious || d.first == recoveryPrevious || d.first == recoveryRevised {
			previous = scheduler.DispatchedEgress(&plan)
		}
		sel = nil
		lastSel.HandleOrDetached().Release()
		if review != nil {
			review.Finish(ctx, false)
			review = nil
			if cancelRetry != nil && !stream.activeWrite() {
				cancelRetry()
				dispatchCtx, cancelRetry = ctx, nil
			}
		}
		fallbacks = dispatch.sampleWSFallback(fallbacks, format, lastSel.CredentialType)
		// A disconnect after the 499 gate stops recovery but cannot reattribute
		// an already confirmed first-hop proxy failure to the client.
		if in.canceled && !isolated && (last.face == onExhaustion || last.face == accountFatalAudit || in.canRevise) {
			p.rejectRetry(ctx, w, st, reqID, reqModel, start, errAdmissionCancelled)
			return
		}
		if d.first == recoveryStop || d.first == recoveryRevised && !failure.RevisedInput {
			break
		}
		if d.consumeRestricted {
			// Even immediate migration consumes the opportunity. During a delay
			// keep the refusal body and hint, not the original SDK error chain.
			st.restrictedUsed = true
			lastErr = nil
			st.retained += cap(lastBody)
			if charge, ok := callErr.(redactedTurnBody); ok {
				st.retained += int(charge) // lastBody was withheld; admission still counts it.
			}
		}
		nextSel, nextAttempt, local := p.reserveRetry(ctx, r, &plan, &st, reqModel, callStart, d, previous)
		if local != nil {
			p.rejectRetry(ctx, w, st, reqID, reqModel, start, local)
			return
		}
		if nextSel == nil {
			break
		}
		capacityHop = recoveryStop
		if d.capacity {
			capacityHop = recoveryNext // includes a spill that skipped Previous
			if d.first == recoveryPrevious && nextAttempt.AccountID == attempt.AccountID &&
				nextAttempt.PreviousAttemptID != nil && *nextAttempt.PreviousAttemptID == attempt.AttemptID {
				capacityHop = recoveryPrevious
			}
		}
		sel, attempt = nextSel, nextAttempt
	}
	final := st.forFinalSink(openDispatch)
	if last.face != onExhaustion && last.face != accountFatalAudit {
		// A no-op or denied Previous can end recovery without another dispatch check.
		if d.first == recoveryRevised {
			if e := p.admissionInterrupted(ctx, nil); e != nil {
				p.rejectRetry(ctx, w, st, reqID, reqModel, start, e)
				return
			}
		}
		// No successor: settle the real rejection, not the failed reservation.
		// The lease has already been returned. Never reclassify for rendering.
		l := p.failoverAttemptLog(ctx, reqID, groupID, lastSel.AccountID, reqModel, usageIdentity(format, lastSel, reqModel), format, start, lastOrdinal, last)
		l.Stream = lastStream
		p.recordAttemptLog(ctx, start, lastSel, l)
		final.boundResponseWrite(ctx, reviewDeadline)
		last.writeRejection(w, final, sink, lastHdr, lastBody, lastErr, upstreamKeyOf(lastSel))
		if last403 != nil && last.status == http.StatusForbidden {
			last403.observe(p.codex, reqID)
		}
		return
	}
	// A timeout opening the stream can leave just an elapsed pre-arm, not
	// an expired writer. Preserve the original uncommitted 502 in that case.
	if reviewOpenExpired && !last.localPressure && !st.writeExpired && !st.deliveredCommitted() && ctx.Err() == nil {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	}
	p.writeFailoverExhausted(ctx, w, format, reqID, groupID, start, reqModel, lastSel, lastOrdinal, lastStream, last, lastErr, lastHdr, lastBody, final, sink, lastNotBefore, reviewDeadline)
	if last403 != nil && last.quota != nil {
		last403.observe(p.codex, reqID)
	}
}

// A price rejection is local: no dispatch identity, observation or attempt log.
func (p *Proxy) failoverPrecheckPrice(ctx context.Context, format domain.RequestFormat, reqID string, groupID int64, start time.Time, reqModel, mapped string, sel *api.Selection) bool {
	// search 不用请求模型或映射身份计价，与 applyFunctionBilling 同为固定键、空档位。
	priceModel, tier := domain.CodexSearchModel, ""
	if format != domain.FormatOpenAISearch {
		priceModel = sel.PriceModel(reqModel)
		if rm, ok := ctx.Value(ctxKeyReqMeta{}).(*reqMeta); ok && rm.hasTier {
			tier = rm.tier.String()
		}
	}
	if err := p.precheckPrice(format, groupID, priceModel, tier); err != nil {
		p.recordRejected(ctx, reqID, groupID, sel.AccountID, reqModel, mapped, format, http.StatusPaymentRequired, domain.ErrBilling, 0, usageTuple{}, start, err.Error())
		return true
	}
	return false
}

// The disposition describes the failure, not permission to dispatch. Only
// ordinary 429 keeps the same rule verdict for health, recovery and exhaustion.
type attemptDisposition struct {
	status        int
	message       string
	then          domain.RuleThen
	kind          rule.Kind
	quota         *quotaRefusal
	punish        bool
	default429    bool
	localPressure bool
	face          failureFace
}

type failureFace uint8

const (
	onExhaustion failureFace = iota
	accountFatalAudit
	upstreamRejection
	localRejection
	clientDisconnected
)

// classifyFailoverAttempt reads the rule snapshot but never writes, records,
// marks health or releases the selection. The raw observation stays unchanged.
func (p *Proxy) classifyFailoverAttempt(sel *api.Selection, failure AttemptOutcome, respBody []byte, callErr error) attemptDisposition {
	code := int(failure.HTTPStatus)
	if q, ok := callErr.(*quotaRefusal); ok {
		return attemptDisposition{status: code, message: q.Error(), kind: rule.Kind429, quota: q}
	}
	d := attemptDisposition{status: code}
	switch {
	case failure.Result == ResultClientCancel:
		return attemptDisposition{face: clientDisconnected, status: statusClientClosedRequest,
			message: "client closed request before upstream response"}
	case sdkbridge.IsWSMessageTooLarge(callErr):
		// This is a request-level 400, not a new upstream HTTP status.
		d = attemptDisposition{face: localRejection, status: http.StatusBadRequest,
			message: "request too large", kind: rule.Kind4xx}
	case failure.AccountFatal && callErr != nil:
		// The SDK has already handled the account. Even a fatal 429 skips
		// ordinary health classification, but still gets its own audit row.
		return attemptDisposition{face: accountFatalAudit, status: code, message: diagnosticText(callErr.Error(), upstreamKeyOf(sel))}
	default:
		// Keep private diagnostics separate from the response. Immediate 4xx
		// rules match the whole body; 429 and 5xx prefer the upstream message.
		if code == 0 || code == http.StatusTooManyRequests || code >= 500 {
			d.kind = failoverRuleKind(code, callErr)
			d.message = upstreamErrMsg(respBody)
		} else {
			d.face, d.kind = upstreamRejection, rule.Kind4xx
		}
		if callErr != nil && (code == 0 || len(respBody) == 0) {
			d.message = callErr.Error()
		} else if d.message == "" {
			d.message = string(respBody)
		}
		d.message = diagnosticText(d.message, upstreamKeyOf(sel))
		if code == 0 {
			d.message = withEgressNote(d.message, sel)
		}
	}
	d.then, d.punish, d.default429 = p.failoverRule(sel, d.kind, d.status, d.message)
	if failure.localPressure {
		d.localPressure, d.punish = true, false
	}
	return d
}

func failoverRuleKind(status int, cause error) rule.Kind {
	if status == 0 {
		_, kind := zeroStatusFailureClass(cause)
		return kind
	}
	if status >= 400 && status < 500 {
		return failureFromStatus(status).Kind // includes 429
	}
	return scheduler.RuleKindOf(status)
}

func (p *Proxy) failoverRule(sel *api.Selection, kind rule.Kind, status int, message string) (then domain.RuleThen, punish bool, default429 bool) {
	ev := rule.Event{AccountID: sel.AccountID, Model: sel.Model, Kind: kind, ErrorMessage: message}
	if status != 0 {
		ev.HTTPStatus = &status
	}
	return p.sched.Classify(ev)
}

// Only immediate rejections, disconnects and the separate fatal audit get an
// attempt-level err_logs row. An ordinary rejection keeps a NULL commit state.
func (p *Proxy) failoverAttemptLog(ctx context.Context, reqID string, groupID, accountID int64, reqModel, mapped string, format domain.RequestFormat, start time.Time, ordinal uint8, d attemptDisposition) *domain.UsageLog {
	et := domain.Err4xx
	var commit *string
	switch d.face {
	case clientDisconnected:
		et, commit = domain.ErrAbort, commitStateOf(commitStateFor(false, false, true))
	case accountFatalAudit:
		if d.status >= 400 && d.status < 500 {
			commit = commitStateOf(CommitUpstreamResponded)
		} else {
			et, commit = domain.ErrNetwork, commitStateOf(CommitNotSent)
		}
	}
	l := logWithCtx(ctx, p.buildLog(reqID, groupID, accountID, reqModel, mapped, format, d.status, et, usageTuple{}, start))
	l.CommitState, l.AttemptOrdinal, l.ErrorMessage = commit, attemptOrdinalPtr(ordinal), optionalMessage(d.message)
	return l
}

func (st attemptState) ruleMessage(then domain.RuleThen, key string) (string, bool) {
	msg, custom := rule.UnifiedMessage(then, "")
	if custom && st.deliveredCommitted() {
		msg = redactPatchKey(msg, key)
	}
	return msg, custom
}

func (d attemptDisposition) writeRejection(w http.ResponseWriter, st attemptState, sink pipelineSink, hdr http.Header, body []byte, cause error, key string) {
	if d.face == clientDisconnected {
		return
	}
	if d.face == localRejection {
		body, cause = []byte(d.message), nil
	}
	status := passthroughStatus(d.then, d.status)
	if !st.deliveredCommitted() {
		applyPassthroughHeader(w, d.then, hdr, status, time.Time{})
	}
	if msg, custom := st.ruleMessage(d.then, key); custom {
		sink.writeUpstreamMessage(w, st, status, msg)
	} else {
		sink.writeUpstreamRejection(w, st, status, body, d.status, cause, key)
	}
}

// writeFailoverExhausted renders only the last real dispatch. A fresh lookup
// here is response-only: it cannot change health or the recovery action.
func (p *Proxy) writeFailoverExhausted(ctx context.Context, w http.ResponseWriter, format domain.RequestFormat, reqID string, groupID int64, start time.Time, reqModel string, lastSel *api.Selection, lastOrdinal uint8, lastStream *domain.StreamObservation, last attemptDisposition, lastErr error, lastHdr http.Header, lastBody []byte, st attemptState, sink pipelineSink, notBefore, reviewDeadline time.Time) {
	lastCode, lastErrMsg := last.status, last.message
	et := attemptErrorType(lastCode, lastErr, false)
	then := last.then
	// Local pressure already has the safe rule verdict. Its private queue
	// diagnostics must not become rule inputs.
	if last.kind != rule.Kind429 && !last.localPressure {
		kind := last.kind
		if last.face == accountFatalAudit {
			kind = failoverRuleKind(lastCode, lastErr)
		}
		then, _, _ = p.failoverRule(lastSel, kind, lastCode, lastErrMsg)
	}
	status := passthroughStatus(then, lastCode)
	// 已提交 wire（零业务帧交接后仍失败）：头/状态都不可再改，错误面归 sink
	// 的 SSE 错误组（Spec §5.4）。
	if last.quota == nil && !st.deliveredCommitted() {
		applyPassthroughHeader(w, then, lastHdr, status, notBefore)
	}
	// 耗尽时均未向下游交付业务内容，不计费。上游给了状态 ⇒ upstream_responded，
	// 否则通常记 not_sent。两者都不能证明上游未收到请求或网关未向客户端写出错误。
	//
	// 例外（spec sse-predelivery-failover §5.3）：零状态 + 前置交接形态已经把
	// wire 提交过（仅网关心跳，零业务帧）⇒ 归因与 forward.go 的已提交真值表同值
	// upstream_responded（仍不可计费：不取 sent_ambiguous）。
	commit := CommitNotSent
	if lastCode != 0 || st.deliveredCommitted() {
		commit = CommitUpstreamResponded
	}
	l := withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, lastSel.AccountID, reqModel, usageIdentity(format, lastSel, reqModel), format, lastCode, et, usageTuple{}, start)), commit)
	l.AttemptOrdinal = attemptOrdinalPtr(lastOrdinal)
	l.Stream = lastStream
	// 超时用固定结论；其余复用分类时已脱敏的诊断，保留完整的出口注解。
	if et == domain.ErrTimeout {
		l.ErrorMessage = userFacingFailureMessage(et, lastErr)
	} else {
		l.ErrorMessage = optionalMessage(lastErrMsg)
	}
	p.recordLog(l)
	if st.end != nil && st.end.out != nil {
		st.boundResponseWrite(ctx, reviewDeadline)
	} else if last.localPressure && ctx.Err() != nil {
		return
	} else if last.localPressure && !st.writeExpired {
		// Output has been released. Bound the single final sink (including
		// net/http's buffered flush), never another attempt or a dead wire.
		deadline := time.Now().Add(managedWSWriteTimeout)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		if reviewDeadline.IsZero() || deadline.Before(reviewDeadline) {
			_ = http.NewResponseController(w).SetWriteDeadline(deadline)
		}
	}
	if last.quota != nil {
		sink.writeQuota(w, st, notBefore)
		return
	}
	// 公开面只接受规则文案或本跳可公开的拒绝。兜底取原码，不读私有诊断。
	msg, custom := st.ruleMessage(then, upstreamKeyOf(lastSel))
	if !custom {
		if len(lastBody) > 0 {
			sink.writeExhaustedBody(w, st, status, lastBody, upstreamKeyOf(lastSel))
			return
		}
		msg = "upstream rejected request"
		if lastCode == 0 {
			msg = msgUpstreamRequestFailed
		}
	}
	sink.writeUpstreamMessage(w, st, status, msg)
}

// httpSink HTTP 信封收尾（chat/search/gemini countTokens 共用；无状态——w 经方法
// 参数流入）。按 `st.format` 分派（gemini → google 信封 + 上游状态码），
// 所以内嵌它的 `geminiCountTokensSink` 只会覆盖真正不同的那个方法。
//
// 已提交 wire（`st.deliveredCommitted()`，只有 Responses 流式请求可能为真）时四个
// 方法一律**不** WriteHeader、不写 JSON，改为写**一组** Responses 错误帧
// （`event: error` + `event: response.failed`，spec sse-predelivery-failover
// §5.4）：状态码在那时早已发出，再写 JSON 会与 SSE 字节混写。直连 Responses 的
// 已知输入拒绝按提交态重建；其余维持原错误面。
type httpSink struct{}

func (*httpSink) writeQuota(w http.ResponseWriter, st attemptState, notBefore time.Time) {
	if st.deliveredCommitted() {
		st.writeResponseError(w, clientStreamError{rateLimit: true})
		return
	}
	applyRetryHint(w, notBefore)
	if st.format == domain.FormatGemini {
		writeGeminiEnvelope(w, http.StatusTooManyRequests, domain.ResponsesQuotaMessage)
		return
	}
	writeJSON(w, http.StatusTooManyRequests, quotaEnvelope(st.format))
}

func (s *httpSink) writeUpstreamRejection(w http.ResponseWriter, st attemptState, status int, body []byte, upstream int, cause error, key string) {
	committed := st.deliveredCommitted()
	var e clientStreamError
	if upstream == http.StatusBadRequest && (status == upstream || committed) && st.stream && st.format == domain.FormatOpenAIResponses && st.routeFormat == st.format {
		if st.end != nil && st.end.selected {
			e = st.end.public
		} else {
			e = responsesInputError(cause, body, upstream, committed, key)
		}
	}
	if e.code == "" {
		s.writeExhaustedBody(w, st, status, body, key)
	} else if committed {
		if status != upstream {
			e.code = "" // a status override cannot reopen the outer message
		}
		st.writeResponseError(w, e)
	} else {
		writeJSON(w, status, e.inputEnvelope())
	}
}

func (s *httpSink) writePrecheckRejected(w http.ResponseWriter, st attemptState) {
	if st.deliveredCommitted() {
		// 402 预检文案与未提交面同源（errNoPrice 是唯一文案）。
		st.writeResponseError(w, clientStreamError{message: errNoPrice.msg})
		return
	}
	writePrecheckError(w, st.format)
}

// writeUpstreamMessage 上游/规则文案：非 gemini ⇒ `upstream_error` 形状，gemini ⇒
// google 信封（status 保留上游码，`writeGeminiEnvelope` 自己映射状态词）。
func (s *httpSink) writeUpstreamMessage(w http.ResponseWriter, st attemptState, status int, msg string) {
	if st.deliveredCommitted() {
		// 该路径没有上游体实参：文案即全部可交付事实（空文案由错误帧写出器兜底）。
		st.writeResponseError(w, clientStreamError{message: msg})
		return
	}
	writeUpstreamTypeError(w, st.format, status, msg)
}

// 普通 4xx 拒绝与耗尽共用。只有已提交时重建的 SSE 文案需要脱敏，不改 HTTP 原体。
func (s *httpSink) writeExhaustedBody(w http.ResponseWriter, st attemptState, status int, body []byte, key string) {
	if st.deliveredCommitted() {
		var msg string
		if st.end != nil && st.end.selected {
			msg = st.end.public.message
		} else {
			msg = responsePublicText(body, key)
		}
		st.writeResponseError(w, clientStreamError{message: msg})
		return
	}
	writePassthrough(w, st.format, status, body, "")
}

// wsSink WS 错误事件帧收尾（WS 无 HTTP 状态码，拒绝语义经事件帧承载；无状态
// ——client 经方法参数 attemptState 流入）。
type wsSink struct{}

func (*wsSink) writeQuota(_ http.ResponseWriter, st attemptState, _ time.Time) {
	_ = writeWSLocalErrorFrame(context.Background(), st.client, http.StatusTooManyRequests, quotaErrorDetail())
	wsCloseAfterError(st.client, st.wsQueued)
}

func (st attemptState) writeWSError(msg string) {
	wsWriteError(st.client, msg, st.wsQueued)
}

func (s *wsSink) writeUpstreamRejection(_ http.ResponseWriter, st attemptState, _ int, body []byte, _ int, _ error, _ string) {
	st.writeWSError(emOr(string(body), "upstream rejected request"))
}

func (s *wsSink) writePrecheckRejected(_ http.ResponseWriter, st attemptState) {
	st.writeWSError(errNoPrice.msg)
}

// writeUpstreamMessage WS 没有 HTTP 状态码：文案本身就是响应（`emOr` 语义与
// `writeUpstreamRejection` 同款——空文案回退固定上游拒绝文案）。
func (s *wsSink) writeUpstreamMessage(_ http.ResponseWriter, st attemptState, _ int, msg string) {
	st.writeWSError(emOr(msg, "upstream rejected request"))
}

// writeExhaustedBody 只接收非空的上游文案。
func (s *wsSink) writeExhaustedBody(_ http.ResponseWriter, st attemptState, _ int, body []byte, _ string) {
	st.writeWSError(string(body))
}
