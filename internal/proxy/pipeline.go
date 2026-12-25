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

// --- 转发管线骨架（三份内联管线合一） ---
// handleFormat / HandleSearch / HandleResponsesWS 三份内联管线（鉴权 → reqMeta
// ctx 注入 → quota → 余额预检/低余额钳制 → 两级门禁 → 限流 → 选号 → failover 循环 → 耗尽
// 记录）同构复制，骨架收敛**逐字一致段**（guard 六段 + 循环分类 + 耗尽记录）；
// 差异点收口成两个窄接口：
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

// guardPipeline 鉴权 → reqMeta ctx 注入 → **组资格** → quota → 余额预检/低余额钳制(可选) → 两级并发
// 门禁 → 限流；任一失败已写响应并记录，返回 ok=false（失败路径 inflight 减量
// 由内部完成——等价现状各失败分支 return 时 defer 已生效；401/403/429/402 无并发
// 槽占用，限流失败已回滚门禁）。precheckBalance=false 仅跳过个人可花预检
// （search 仍判组织拒付）；cap>0 时 search 仍读快照做低余额钳制。成功返回
// (r, rm, level, true)：
//   - r 已注入 reqMeta ctx（user_id/key_id 日志归属；rm 指针直接返回——chat/WS
//     后续 tier 注入用，免从 ctx 重取）
//   - level 兼容旧门禁调用；转发入口只 defer 可变的 rm 所有权（等待会归还再获取）：
//     defer p.inflight.Add(-1)
//     defer rm.releaseGate()
//     先释门禁后减 inflight——与现状 defer LIFO 同序；WS 场景释放延到 relay
//     会话结束——门禁覆盖整个长会话（同现状语义）。
func (p *Proxy) guardPipeline(w http.ResponseWriter, r *http.Request, format domain.RequestFormat, reqID string, start time.Time, precheckBalance bool) (guarded *http.Request, owner *reqMeta, level int, accepted bool) {
	p.inflight.Add(1) // 优雅停机等在途归零（main waitForInflight 轮询 Inflight()）
	// reqMeta 创建 + ctx 注入整体提前到鉴权前（方案）：401 及全部拒绝
	// 路径（401/429/402/限流）ctx 统一带 rm → recordRejected 行自动带 client_ip
	// （不变量：拒绝行恒有 client_ip）。rm 初始化只填 clientIP（clientIP 提取
	// 只读 RemoteAddr/请求头，鉴权前安全执行）；鉴权成功后原地补 meta。
	// Authenticate(r) 只读 Header 不碰 ctx，WithValue 不改 header 无干扰；成功
	// 路径分配不变（原本就有一个 rm），错误路径多一个 reqMeta 堆分配（非热
	// 路径，可接受）。
	rm := &reqMeta{clientIP: clientIP(r, p.cfg.BehindCDN), format: format}
	// 只有成功移交后才由入口 defer 释放；失败或重验 panic 不能泄漏在途名额。
	defer func() {
		if !accepted {
			rm.releaseGate()
			p.inflight.Add(-1)
		}
	}()
	r = r.WithContext(context.WithValue(r.Context(), ctxKeyReqMeta{}, rm))
	meta, snap, ok := p.auth.authenticate(r, false)
	if !ok {
		writeGatewayTypeError(w, format, errInvalidKey)
		// 401 鉴权失败转 recordRejected（无效 key 洪水残留向量——
		// 401 也进 err_logs 错误审计，不再走 usage_logs 明细路径）。
		p.recordRejected(r.Context(), reqID, 0, 0, "", "", format, http.StatusUnauthorized, domain.ErrAuth, 0, usageTuple{}, start, errInvalidKey.msg)
		return nil, nil, 0, false
	}
	groupID := meta.GroupID
	// 请求元数据入 context（user_id/key_id 日志归属；不改变 Call/buildLog 签名）。
	// 单键单值 + 指针原地补 tier（GC 削减 计费路径免第二次 WithValue+
	// WithContext；rm 指针只在请求 goroutine 内被读取/改写，logWithCtx 全程同
	// goroutine 同步访问——无跨 goroutine 竞态）。
	rm.meta = meta

	// 组资格硬生效（鉴权后、quota 前；一次 bool 读 + 一个分支，零 DB/零分配/
	// 零锁）：KeyMeta.GroupEntitled 零值 = 拒绝（fail-closed）——未授予私有组 /
	// 组软删 / 组织授予失效 → 403 group not entitled（不泄露组名/可见性）。
	// **必须在 rm.meta = meta 之后**（err_logs 的 user_id/key_id 来自 rm.meta，
	// 提前则归属 0/0）且**在 quota 块之前**（未授权 key 无论额度耗尽与否都是
	// 403，不漏成 429；可花预检同理不漏成 402）。错误分类 domain.ErrAuth：403
	// 与 401 同属「凭据/授权」失败，proxy 无 403 先例，不新增 ErrorType 枚举
	// （那是公共契约）。
	if !meta.GroupEntitled {
		writeGatewayTypeError(w, format, errGroupNotEntitled)
		p.recordRejected(r.Context(), reqID, groupID, 0, "", "", format, http.StatusForbidden, domain.ErrAuth, 0, usageTuple{}, start, errGroupNotEntitled.msg)
		return nil, nil, 0, false
	}

	// quota 检查在并发 acquire 之前（评审提醒①：失败无并发槽副作用；
	// 未设置额度 key 短路零成本；预算耗尽 → gate 内 DB 复核认领后再判定）
	if p.cfg.BillingCapture && meta.HasQuota && p.auth.QuotaExhausted(meta) {
		writeGatewayTypeError(w, format, errQuotaExhausted)
		p.recordRejected(r.Context(), reqID, groupID, 0, "", "", format, http.StatusTooManyRequests, domain.Err429, 0, usageTuple{}, start, errQuotaExhausted.msg)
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
				p.recordRejected(r.Context(), reqID, groupID, 0, "", "", format, e.status, domain.ErrBilling, 0, usageTuple{}, start, e.msg)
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
			e = p.waitGate(r, rm, nil, 0, nil, snap, blocked)
		}
		if e != nil {
			p.rejectAdmission(w, r, rm, reqID, "", start, e)
			return nil, nil, 0, false
		}
	}
	return r, rm, rm.held.level(), true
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
	// 仅退避成功后分配，后续派发共用同一期限。布尔位紧排，按值传递的大小不变。
	retryDeadline *time.Time
	turnRetryUsed bool // 已因未提交的业务轮拒绝推进过一次，含无需等待的普通换号
	stream        bool // 流式标志（读请求阶段提取，恒定）
	stripTier     bool
	wsQueued      bool // 准入已启动 Reader；relay 前拒绝不再等客户端关闭握手
	// hardContinuation（Responses REST/WS）：previous_response_id 钉选派生——
	// 类型化重试矩阵对 hard 尝试恒不迁移（绑定账号失败即终态）。
	hardContinuation bool
	// delivery 已提交 wire 的交付事实（spec sse-predelivery-failover §4）：**只**
	// 在 Responses 流式请求（format=openai-responses 且 stream）分配，其余格式/
	// WS 恒 nil（零新增分配）。committed 单调只升，由车道经 preDeliveryFailure
	// 交接置位；骨架/sink 据此选择已提交错误面（§5.4）。
	delivery *streamDelivery
}

// upstreamAttempt 一次上游尝试（三格式各自实现；语义与现状循环内分类输入一
// 致）：
//   - code：0=连接级/凭据错、4xx、429、5xx（WS 拨号 5xx 归原样——修复性声明）
//   - handled=true → 请求已处理完毕（成功/客户端断开/流中止已记录；本地拒绝
//     已写出无记录），流内 4xx 可回传观测证据，countTokens 传输失败以 code=0
//     回传出口证据。不再分类、写出或释放；false → respBody/callErr 供骨架分类
//   - respBody：4xx 透传原文（chat/search 原始 body；WS 归一错误文本——上游
//     body message，无则空——分通道）；code==0 时亦携带错误文本（WS 纯文本
//     经骨架"直取原文"回退落盘，防 gjson 提取吃空）
//   - callErr：连接级/凭据错（code==0）或 WS 拨号 4xx（dialErr 全文——分
//     通道：SDK 文本不进 respBody，帧面与落盘面解耦）时非 nil；Warn 由
//     attempt 内部代发（Warn 文案两版本保留不统一——循环不代发）。
//     **code==0 必须带 callErr**：typed retry matrix 的网络判据就是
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
// 方法面刻意**按事实**而不是按骨架里的分支切：`writeUpstreamMessage` 同时承担
// 「4xx 命中规则自定义文案」与「耗尽时最后一跳的错误文本」——这两处今天的写出
// 逐字节相同，分成两个方法只会给每个 sink 增加一份无差别的实现。
type pipelineSink interface {
	// 4xx 确定性拒绝；status 是规则输出，upstream/cause 是当跳原归因。
	writeUpstreamRejection(w http.ResponseWriter, st attemptState, status int, body []byte, upstream int, cause error)
	writePrecheckRejected(w http.ResponseWriter, st attemptState) // 缺价 402 本地拒绝（骨架 precheck 失败收尾；http writeErr / ws 错误帧）
	// writeUpstreamMessage 上游/规则文案（status 保留上游码：http upstream_error
	// 形状 / ws 错误帧；gemini 走 google 信封）。
	writeUpstreamMessage(w http.ResponseWriter, st attemptState, status int, msg string)
	// writeExhaustedBody 耗尽收尾：最后一跳的上游错误体（http 原样透传、
	// gemini 归一封套；ws 错误帧取体文本）。
	writeExhaustedBody(w http.ResponseWriter, st attemptState, status int, body []byte)
	// writeExhaustedGeneric 耗尽收尾兜底：既无上游体、也无任何错误文本。
	writeExhaustedGeneric(w http.ResponseWriter, st attemptState, status int)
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

// 只对未覆写的 429 投影本跳 SDK 提示。向上取整时先减再加，避免极大时长溢出。
func applyPassthroughHeader(w http.ResponseWriter, then domain.RuleThen, hdr http.Header, status int, notBefore time.Time) {
	if then.ResponseCode != nil {
		return
	}
	if status == http.StatusTooManyRequests && !notBefore.IsZero() {
		if left := time.Until(notBefore); left > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt(1+int64((left-1)/time.Second), 10))
			return
		}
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

// failoverLoopWithPlan 共享 failover 骨架（plan-only：入口选号必经
// admitFirst，尾部推进必经 plan.ReserveAttempt——无计划即无第二次派生）：
// precheckPrice(开关) → attempt.call → 分类（429 MarkResult / 5xx、0
// MarkResult / 4xx finish+透传）→ Release → attempted 防呆 → 尾部计划推进
// （最后一轮不预选——防并发槽泄漏）→ 耗尽记录（et 分类 + recordLog + 防呆释
// 放）→ sink.writeExhausted{Body,Generic}。任一终态（handled/4xx/499/预检失败）已收尾，
// 返回即请求结束。format 用于记录（客户端协议——WS 现状 sel.Format 与
// format 恒等，统一用 format）。precheck=false 跳过价格预检（不计费的 countTokens）。
// 记录（recordRejected/buildLog/finish/recordLog/MarkResult）参数逐字段与三份
// 原内联管线一致（行为契约：状态码/错误帧/Retry-After/固定文案逐字节不变）。
func (p *Proxy) failoverLoopWithPlan(w http.ResponseWriter, r *http.Request, format domain.RequestFormat, reqID string, groupID int64, start time.Time, reqModel string, body []byte, sel *api.Selection, plan scheduler.AttemptPlan, attempt api.Attempt, st attemptState, upstream upstreamAttempt, sink pipelineSink, precheck bool) {
	lastSel := sel
	var (
		lastCode   int
		lastErr    error  // 最后一次实际尝试的错误（耗尽路径类别/kind 判定用）
		lastErrMsg string // 最后一次实际尝试的错误文本（耗尽路径 ErrorMessage 用）
		lastHdr    http.Header
		lastBody   []byte
		advice     sdkbridge.RetryAdvice
		limit      limitDecision
		// lastOrdinal 最后一次实际尝试的序号（耗尽行的 err_logs.attempt_ordinal；
		// 0 = 一次 dispatch 都没发生——Ordinal 恒 > 0，见 api.Attempt.Validate）。
		lastOrdinal uint8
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
			if lastSel != nil && lastSel != sel {
				lastSel.HandleOrDetached().Release()
			}
			panic(rc)
		}
	}()
	// Owner cleanup: a dispatch that ends without a terminal observation
	// (local reject after reservation, panic mid-call) abandons its
	// AttemptContext pin. Completed observations abandon as a no-op (CAS).
	var openDispatch *dispatchObservation
	var cancelRetry context.CancelFunc
	defer func() {
		// The shared HTTP deadline belongs to this request. A defer inside
		// the loop would disable open-coded defers even on first-hop success.
		if cancelRetry != nil {
			cancelRetry()
		}
		openDispatch.abandon()
	}()
	// 防呆（spec：failover_attempts=0 直构绕过 validate 下限）：循环零次执行时
	// 首次 Select 已占并发槽，耗尽路径按此标志补 Release——N>=1 恒 true，不双释放。
	attempted := false
	maxAttempts := p.normalizedAttempts()
	dispatched := 0
	if sel != nil {
		dispatched = 1
	}
	dispatchCtx := r.Context()
	for dispatched <= maxAttempts && dispatched > 0 {
		attempted = true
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
		if precheck && p.failoverPrecheckPrice(w, r, format, reqID, groupID, start, reqModel, mapped, sel, st, sink) {
			return
		}
		// Dispatch ownership: exactly one owner-created AttemptContext + observer
		// per real upstream call, begun before the call and completed exactly
		// once — by the caller (handled=true terminal) or by the loop here
		// (handled=false classification). openDispatch tracks the unfinished one
		// for the deferred owner cleanup.
		if st.turnRetryUsed {
			if ok, local := p.retryReady(r.Context(), st.retryDeadline); !ok {
				sel.HandleOrDetached().Release()
				if local != nil {
					p.rejectRetry(w, r, st, reqID, reqModel, start, local)
					return
				}
				break
			}
		}
		if deadline := st.retryDeadline; deadline != nil {
			if st.client != nil {
				if p.wsConns != nil {
					p.wsConns.promote(st.client)
				}
			} else if cancelRetry == nil {
				retryCtx, cancel := context.WithDeadlineCause(r.Context(), *deadline, errGatewayUpstreamTimeout)
				dispatchCtx, cancelRetry = retryCtx, cancel
			}
		}
		lastSel = sel
		callCtx, dispatch := p.beginDispatch(dispatchCtx, sel, attempt, flow, scheduler.SelectedPin(&plan))
		openDispatch = dispatch
		// 上游耗时（attempt_logs.latency_ms）：只量真实 dispatch 的两端。成功路径
		// 只多一次 clock gettime（time.Since 留在 handled 判定之后——成功那跳连
		// 这行都不执行），零分配零写入（配对基准见 attempt_log_test.go）。
		callStart := time.Now()
		code, respBody, hdr, handled, callErr := upstream.call(callCtx, w, r, reqID, groupID, start, sel, reqModel, body, st)
		var latency time.Duration
		var evidence *codex403Failure
		if handled {
			fallbacks = dispatch.sampleWSFallback(fallbacks, format, sel.CredentialType)
			if callErr == nil {
				return // 普通终态：成功、断开、本地拒绝或无直接证据的读错。
			}
			if code == 0 { // countTokens writes its own terminal transport response.
				noteProxyFailure(r.Context(), &plan, callErr)
				return
			}
			respBody = nil // 已收尾只认本跳原始读错，不从响应体推断来源。
		} else {
			// 前置交接唯一解包点：零业务帧 + wire 已提交，后续只看原错误。
			callErr = unwrapPreDelivery(callErr, st)
			latency = time.Since(callStart)
			// 每跳独立，只剥 SDK 调用失败交接的最外一层，原错误交给全部既有处置。
			advice = sdkbridge.RetryAdvice{}
			if failure, ok := callErr.(*codexRetryFailure); ok {
				callErr, advice = failure.error, failure.advice
			}
			evidence, _ = callErr.(*codex403Failure)
			if evidence != nil {
				callErr = evidence.err
			}
			// The loop owns the shared HTTP budget across providers, including
			// preparation and stream opens that return only the transport error.
			if cancelRetry != nil && code == 0 && !errors.Is(callErr, errGatewayUpstreamTimeout) {
				callErr = markGatewayBudget(dispatchCtx, callErr)
			}
		}
		// 唯一观测点：未收尾仍须有上游体，且在耗时采样之后、本地分类之前。
		// 已收尾只读当跳快照标量，不能再分类、投递 attempt 或释放租约。
		if sel != nil && (handled || len(respBody) > 0) {
			p.observeUpstreamReject(reqID, format, st.routeFormat,
				sel.AccountID, sel.TemplateID, upstreamKeyOf(sel), attempt.Lane, code, body, respBody, callErr)
		}
		if handled {
			return
		}
		// 只走一次 SDK 判据；观测用副本投影终态，不反向影响重试和分类。
		// A shared upstream deadline is not a client disconnect. Keep the ingress
		// context as the source of cancellation for both observation and audit.
		failure := retryOutcomeForAttempt(attempt, code, callErr, r.Context())
		p.observeDispatchFailure(dispatch, failure, st.hardContinuation)
		openDispatch = nil
		lastCode, lastErr, lastHdr, lastBody, lastOrdinal = code, callErr, hdr, respBody, attempt.Ordinal
		var terminate bool
		lastErrMsg, terminate, limit = p.classifyFailoverAttempt(w, r, format, reqID, groupID, start, reqModel, mapped, sel, &plan, failure, respBody, hdr, callErr, st, sink)
		// attempt_logs 写点（唯一）：classify 之后、terminate 之前——这样落库的
		// error_message 就是 classify 写进 err_logs/耗尽行的同一条文本（单一来源），
		// 而终止分支（取消/fatal/4xx）也照样留下尝试明细。
		p.recordFailedDispatch(r.Context(), failure, reqID, format, callErr, lastErrMsg, latency, upstreamKeyOf(sel))
		if terminate {
			if evidence != nil && code == http.StatusForbidden && !failure.AccountFatal {
				p.codex.ObserveResponses403(evidence.prep, callErr, reqID, evidence.rowXID, evidence.entry, evidence.transport, evidence.facts)
			}
			fallbacks = dispatch.sampleWSFallback(fallbacks, format, sel.CredentialType)
			return
		}
		if advice.Unsent && limit.classified && !limit.punish && !st.turnRetryUsed {
			limit.previous = scheduler.DispatchedEgress(&plan)
		}
		// plan-aware retry gating: committed/ambiguous/client-cancel/hard-continuation
		// do not migrate. The typed retry matrix consumes the canonical attempt
		// identity; without a plan there is no failover lane at all.
		sel.HandleOrDetached().Release()
		fallbacks = dispatch.sampleWSFallback(fallbacks, format, sel.CredentialType)
		if !p.shouldRetryWithPlan(r.Context(), failure, st.hardContinuation) || dispatched >= maxAttempts {
			break
		}
		if advice.Unsent && limit.classified && !st.turnRetryUsed {
			// The only possible delay. A classified 429 needs its body and hint
			// on exhaustion, not the SDK error chain and its extra raw copies.
			lastErr = nil
			st.retained += cap(lastBody)
		}
		nextSel, nextAttempt, local := p.reserveRetry(r, &plan, &st, reqModel, callStart, advice, limit)
		if local != nil {
			p.rejectRetry(w, r, st, reqID, reqModel, start, local)
			return
		}
		if nextSel == nil {
			break
		}
		sel, attempt = nextSel, nextAttempt
		dispatched++
	}
	if !attempted {
		lastSel.HandleOrDetached().Release()
	}
	p.writeFailoverExhausted(w, r, format, reqID, groupID, start, reqModel, lastSel, lastOrdinal, lastCode, lastErr, lastErrMsg, lastHdr, lastBody, st, sink, limit, advice.NotBefore)
}

// failoverPrecheckPrice 缺价预检阶段（failoverLoopWithPlan 提取）：命中即
// recordRejected + sel.Release + sink.writePrecheckRejected，返回 true（调用方直接
// return）；未命中返回 false。记录/释放/写出时机与现状逐字一致。
func (p *Proxy) failoverPrecheckPrice(w http.ResponseWriter, r *http.Request, format domain.RequestFormat, reqID string, groupID int64, start time.Time, reqModel, mapped string, sel *api.Selection, st attemptState, sink pipelineSink) bool {
	// search 不用请求模型或映射身份计价，与 applyFunctionBilling 同为固定键、空档位。
	priceModel, tier := domain.CodexSearchModel, ""
	if format != domain.FormatOpenAISearch {
		priceModel = sel.PriceModel(reqModel)
		if rm, ok := r.Context().Value(ctxKeyReqMeta{}).(*reqMeta); ok && rm.hasTier {
			tier = rm.tier.String()
		}
	}
	if err := p.precheckPrice(format, groupID, priceModel, tier); err != nil {
		p.recordRejected(r.Context(), reqID, groupID, sel.AccountID, reqModel, mapped, format, http.StatusPaymentRequired, domain.ErrBilling, 0, usageTuple{}, start, err.Error())
		sel.HandleOrDetached().Release()
		sink.writePrecheckRejected(w, st)
		return true
	}
	return false
}

// The 429 health action, replay eligibility and response use one rule decision,
// even if the rule table changes during the delay.
type limitDecision struct {
	previous           domain.EgressPin // retry-only value, captured before release; not a continuation pin
	then               domain.RuleThen
	classified, punish bool
}

// classifyFailoverAttempt 单次失败分类阶段（failoverLoopWithPlan 提取）：
// 429 → TruncateErrMsg + Classify/MarkResult；5xx/0 → 分类文本 + Classify/
// MarkResult（首字节前客户端断连记 499 后 terminate）；4xx → finish + 透传 +
// Classify/MarkResult 后 terminate。返回最后的错误文本与是否终止（terminate=true
// 调用方直接 return）。错误分类/冷却/日志字段/时机逐字一致。
//
// failure 带本跳计划身份和 SDK 判定，Ordinal 给 err_logs 的 attempt_ordinal 填值
// （S3 的 (request_id, attempt_ordinal) 去重锚）。**只有本函数里的三处产出点与
// writeFailoverExhausted 填值**，其余（recordRejected / record / codex 本地拒绝 /
// caller 侧 handled=true 终态）一律 NULL——它们没有 attempt 语义。
func (p *Proxy) classifyFailoverAttempt(w http.ResponseWriter, r *http.Request, format domain.RequestFormat, reqID string, groupID int64, start time.Time, reqModel, mapped string, sel *api.Selection, plan *scheduler.AttemptPlan, failure AttemptOutcome, respBody []byte, hdr http.Header, callErr error, st attemptState, sink pipelineSink) (lastErrMsg string, terminate bool, limit limitDecision) {
	code := int(failure.HTTPStatus)
	// 首字节前客户端断连（分类正确性，用户实证：模型思考期取消常见）：
	// r.Context() 已取消 → SDK 返回 context.Canceled（statusOf=0）。这是
	// 客户端行为，非上游错误——不 failover、不 MarkResult/冷却（否则
	// 无辜账号冷却 + failover 空转 + error_type 误记 network）；记
	// 499（nginx "client closed request" 约定）+ ErrAbort，立即返回。
	// tokens 必然 0 → cost=0 不计费；客户端已断，不写 HTTP 响应。
	// 流式路径的流中止/首字节后断连由 caller 内部分类（handled=true），
	// 到不了这里——本分支只覆盖 SDK 请求阶段（首字节前）的断连。
	// WS 修复性声明（gate Minor 2c）：WS 拨号/首帧转发阶段断连同样归
	// 此分支（现状记连接级错误冷却无辜账号——统一 499 语义不冷却）。
	if code == 0 && r.Context().Err() != nil {
		// 交付事实（唯一折算入口）：首字节前客户端断连——一帧业务帧都没写、
		// 也没有写失败，clientCancel=true ⇒ not_sent（用户裁定：零业务帧不可计费）。
		l := withCommit(logWithCtx(r.Context(), p.buildLog(reqID, groupID, sel.AccountID, reqModel, mapped, format, statusClientClosedRequest, domain.ErrAbort, usageTuple{}, start)), commitStateFor(false, false, true))
		msg := "client closed request before upstream response"
		l.ErrorMessage = &msg
		l.AttemptOrdinal = attemptOrdinalPtr(failure.Ordinal)
		p.finish(sel, l)
		// 返回同一文本：调用方的 attempt_logs 行必须与这行 err_logs 同文案
		// （terminate=true 时这个返回值以前是空的，没有人读过它）。
		return msg, true, limit
	}
	// SDK WS 单帧上限拒绝（发送前拦截 / 首 text 前 close 1009）：上游给的是
	// 请求级确定性错误，不是账号/网络故障（换号、重试必然同结果）。映射为 400
	// 走下方 4xx 分支：不冷却、不换号；客户端收到 400 语义错误。上游没有 HTTP
	// 状态码，这里的 400 是请求级分类而不是上游响应码原样透传。
	if sdkbridge.IsWSMessageTooLarge(callErr) {
		code = http.StatusBadRequest
		respBody = []byte("request too large")
		callErr = nil
	}
	// 账号级终止（凭据永久失效 / 账号停用 / 工作区停用）：SDK 已在错误边界上判死，
	// 并通过统一回调把账号摘除（failed_at + failure_source + 快照 disabled）。
	//
	// 这里只落**这一跳**的账，**不写客户端**：零业务字节 ⇒ 这条请求换个账号还能
	// 成。旧实现把它当终态直接回错误帧，等于让一次账号侧死亡变成用户可见失败。
	// 换不换由 typed retry matrix 裁决（hard continuation / 已交付字节仍然终态）。
	if callErr != nil && failure.AccountFatal {
		et := domain.ErrNetwork
		commit := CommitNotSent
		if code >= 400 && code < 500 {
			et = domain.Err4xx
			commit = CommitUpstreamResponded
		}
		msg := domain.TruncateErrMsg(callErr.Error())
		l := withCommit(logWithCtx(r.Context(), p.buildLog(reqID, groupID, sel.AccountID, reqModel, mapped, format, code, et, usageTuple{}, start)), commit)
		if msg != "" {
			l.ErrorMessage = &msg
		}
		l.AttemptOrdinal = attemptOrdinalPtr(failure.Ordinal)
		p.recordAttemptLog(sel, l) // 槽由循环释放（随后可能换号）
		return msg, false, limit
	}
	if code == http.StatusTooManyRequests {
		// 429：上游 body message（既有语义；域内截断 500）。WS 拨号 429 的
		// 错误文本经 respBody 传递（可能为 SDK 纯文本）——提取为空时直取
		// 原文（与 code==0 分支同款防丢失；chat/search 上游错误体恒 JSON
		// message 键，该回退零影响）。
		lastErrMsg = domain.TruncateErrMsg(upstreamErrMsg(respBody))
		if lastErrMsg == "" && len(respBody) > 0 {
			lastErrMsg = domain.TruncateErrMsg(string(respBody))
		}
		// 429 分支统一走 Classify（规则表 = 单一决策源）：seed-429 恒命中
		// （punish=true → 恒投递，现状等价）；规则删改后按声明裁定投递。
		// Model 口径 = 最终请求模型 sel.Model（映射后，与上游实际模型一致）。
		limit.classified = true
		limit.then, limit.punish = p.sched.Classify(rule.Event{
			AccountID: sel.AccountID, Kind: rule.Kind429, HTTPStatus: &code,
			Model: sel.Model, ErrorMessage: lastErrMsg,
		})
		if limit.punish {
			// 相对冷却下限随事件走（耗尽族 ⇒ 10m，见 `quotaCooldownFloorOf`）：本分支
			// 只负责把"这次的码是什么"翻译成下限，是否真正延长冷却由规则命中后的
			// typed sink 决定（规则说不罚 ⇒ 这里也什么都没发生）。
			p.sched.MarkResultWithCooldownFloor(sel.AccountID, rule.Kind429, nil, code, lastErrMsg, sel.Model,
				cooldownFloorValue(quotaCooldownFloorOf(callErr)))
		}
	} else if code >= 500 || code == 0 {
		// 客户端取消已在函数开头拦下（code==0 && r.Context().Err() != nil）。
		// 5xx：上游 body message（既有语义）。连接级/凭据错（code==0）：
		// err.Error() 全文填 last_error 与耗尽记录（域内截断 500）——Warn
		// 由 attempt 内部代发（文案两版本保留不统一，循环不代发）。
		// code==0 时 callErr 恒非 nil（HTTP 面 caller 直接透传传输错误；WS 面
		// 拨号/首帧失败把 dialErr 回传——M3 修掉了旧的"吐成 nil"），它是
		// not_sent+network ⇒ CanRetry 的判据，也是本条 last_error 的首选文案。
		lastErrMsg = upstreamErrMsg(respBody)
		if code == 0 && callErr != nil {
			lastErrMsg = domain.TruncateErrMsg(callErr.Error())
		} else if lastErrMsg != "" {
			lastErrMsg = domain.TruncateErrMsg(lastErrMsg)
		} else if len(respBody) > 0 {
			lastErrMsg = domain.TruncateErrMsg(string(respBody))
		}
		if code == 0 {
			// 出口注解（spec §5.1）：网络级失败已经在上面按既有写法归一，这里只
			// 追加脱敏的出口标识（`proxy_id=7 socks5://h:p`）——代理链路失败
			// （拒连/握手或认证失败/CONNECT 407/目标不可达/errNilEgressClient）
			// 全部走这同一条 network 路，不新增 kind、不新增 error_type。
			// 直连（ProxyID == nil）恒为 no-op：零代理部署的 message 不变。
			lastErrMsg = withEgressNote(lastErrMsg, sel)
		}
		// 5xx/0 分支统一走 Classify（seed-5xx/seed-network/seed-timeout 按 kind
		// 命中）。防呆 b：分支不拆 ≠ 恒传 Kind5xx——事件 kind 按单点分流 helper
		// 计算（5xx → Kind5xx；code==0 → network 或 timeout，见下），否则 code==0
		// 事件不命中连接级种子 → 不投递 → 冷却整体失效。
		kind := scheduler.RuleKindOf(code)
		if code == 0 {
			// 零状态再分两类（§3 归因表）：网关预算到期 = 上游在预算内未产出
			// ⇒ timeout（seed-timeout 10m）；其余零状态 = 传输层断开 ⇒ network
			// （seed-network 5s）。旧实现一律 network，把「零产出」罚成 5s。
			_, kind = zeroStatusFailureClass(callErr)
		}
		var hp *int
		if code > 0 {
			hp = &code
		}
		_, punish := p.sched.Classify(rule.Event{
			AccountID: sel.AccountID, Kind: kind, HTTPStatus: hp,
			Model: sel.Model, ErrorMessage: lastErrMsg,
		})
		// The 499 gate above already decided cancellation. Checking the client
		// again here could turn a confirmed proxy failure into an account penalty.
		isolated := kind == rule.KindNetwork && scheduler.NoteProxyFailure(plan, callErr, time.Now())
		if punish && !isolated {
			p.sched.MarkResult(sel.AccountID, kind, nil, code, lastErrMsg, sel.Model)
		}
	} else {
		// 4xx 确定性错误（统一公式 status=ResponseCode!=nil?*ResponseCode:code, msg=CustomMessage!=nil?*CustomMessage:respBody）
		l := logWithCtx(r.Context(), p.buildLog(reqID, groupID, sel.AccountID, reqModel, mapped, format, code, domain.Err4xx, usageTuple{}, start))
		em := domain.TruncateErrMsg(string(respBody))
		if em == "" && callErr != nil {
			em = domain.TruncateErrMsg(callErr.Error())
		}
		if em != "" {
			l.ErrorMessage = &em
		}
		l.AttemptOrdinal = attemptOrdinalPtr(failure.Ordinal)
		p.finish(sel, l)
		then, punish := p.sched.Classify(rule.Event{
			AccountID: sel.AccountID, Kind: rule.Kind4xx, HTTPStatus: &code,
			Model: sel.Model, ErrorMessage: em,
		})
		status := passthroughStatus(then, code)
		// 已提交 wire 的响应头已定型（Spec §5.4）：透传 Retry-After 类头只在
		// 未提交时才有意义，已提交分支的错误面改由 sink 写 SSE 错误组。
		if !st.deliveredCommitted() {
			applyPassthroughHeader(w, then, hdr, status, time.Time{})
		}
		// 代理日志保留原文 em，响应与 sanitize 同源 via rule.UnifiedMessage。
		// 分派靠 sink 方法（不是 `sink.(*wsSink)` 断言，spec §4 S1.4）：命中自定义
		// 文案走 `writeUpstreamMessage`（HTTP upstream_error / WS 错误帧），未命中
		// 走 `writeUpstreamRejection`（HTTP 原文透传 / WS 错误帧）——两条都在 sink 里。
		if msg, isCustom := rule.UnifiedMessage(then, string(respBody)); isCustom {
			sink.writeUpstreamMessage(w, st, status, msg)
		} else {
			sink.writeUpstreamRejection(w, st, status, respBody, code, callErr)
		}
		if punish {
			p.sched.MarkResult(sel.AccountID, rule.Kind4xx, nil, code, em, sel.Model)
		}
		// 与上面 err 行同文案（以前返回空串，terminate=true 时无人读）。
		return em, true, limit
	}
	return lastErrMsg, false, limit
}

// writeFailoverExhausted 按最后一次尝试收尾。普通 429 复用本跳的规则决议，
// 其余失败在此分类。未提交且规则未覆写的 429 优先返回本跳 SDK 提示的剩余秒数，
// 向上取整。记录错误后由 sink 分流写出。
//
// lastOrdinal 是最后一次实际尝试的序号（0 = 循环一次 dispatch 都没发——
// 该情况下耗尽行的 attempt_ordinal 保持 NULL）。
func (p *Proxy) writeFailoverExhausted(w http.ResponseWriter, r *http.Request, format domain.RequestFormat, reqID string, groupID int64, start time.Time, reqModel string, lastSel *api.Selection, lastOrdinal uint8, lastCode int, lastErr error, lastErrMsg string, lastHdr http.Header, lastBody []byte, st attemptState, sink pipelineSink, limit limitDecision, notBefore time.Time) {
	et := domain.Err5xx
	// 无标签 switch：429 必须排在 4xx 之前（429 也是 4xx 区间），
	// 顺序错会把限流记成普通 4xx。
	switch {
	case lastCode == http.StatusTooManyRequests:
		et = domain.Err429
	case lastCode >= 400 && lastCode < 500:
		// fatal / BPS 账号级的 4xx 会不重试直接走到耗尽。classify 给同一跳记的是
		// Err4xx，这里若沿用默认的 Err5xx，同一个 attempt 会在 attempt_logs 与
		// err_logs 里出现两种 error_type（S3 的链会自相矛盾）。
		et = domain.Err4xx
	case lastCode == 0:
		// 零状态：网关预算到期 ⇒ timeout（上游零产出）；其余 ⇒ network（§3.1）。
		// lastErr 携带 markGatewayBudget 打的标记（非流式/未提交路径都经过它）。
		et, _ = zeroStatusFailureClass(lastErr)
	}
	// 普通 429 复用本跳分类。账号终态会提前返回，即使状态恰为 429 也仍需走原耗尽规则。
	then := limit.then
	if !limit.classified {
		kind := scheduler.RuleKindOf(lastCode)
		if lastCode == http.StatusTooManyRequests {
			kind = rule.Kind429
		} else if lastCode >= 400 && lastCode < 500 {
			kind = rule.Kind4xx
		} else if lastCode == 0 {
			// 与上面 et 同源：零状态再分 timeout / network。
			_, kind = zeroStatusFailureClass(lastErr)
		}
		var hp *int
		if lastCode != 0 {
			hp = &lastCode
		}
		then, _ = p.sched.Classify(rule.Event{AccountID: lastSel.AccountID, Kind: kind, HTTPStatus: hp, Model: lastSel.Model, ErrorMessage: lastErrMsg})
	}
	status := passthroughStatus(then, lastCode)
	// 已提交 wire（零业务帧交接后仍失败）：头/状态都不可再改，错误面归 sink
	// 的 SSE 错误组（Spec §5.4）。
	if !st.deliveredCommitted() {
		applyPassthroughHeader(w, then, lastHdr, status, notBefore)
	}
	// 交付事实：耗尽行一律发生在首字节前——上游给了状态 ⇒ upstream_responded
	// （「发了没答」）；连状态都没有（连接级失败）⇒ not_sent（「没发」）。两者都
	// 不可计费，但事故复盘含义不同（§5.2）。
	//
	// 例外（spec sse-predelivery-failover §5.3）：零状态 + 前置交接形态已经把
	// wire 提交过（仅网关心跳，零业务帧）⇒ 归因与 forward.go 的已提交真值表同值
	// upstream_responded（仍不可计费：不取 sent_ambiguous）。
	commit := CommitNotSent
	if lastCode != 0 || st.deliveredCommitted() {
		commit = CommitUpstreamResponded
	}
	l := withCommit(logWithCtx(r.Context(), p.buildLog(reqID, groupID, lastSel.AccountID, reqModel, usageIdentity(format, lastSel, reqModel), format, lastCode, et, usageTuple{}, start)), commit)
	l.AttemptOrdinal = attemptOrdinalPtr(lastOrdinal)
	// 归因文本（§3.2）：timeout 落可读结论（「上游在预算内未产出」），不把传输层
	// 内部文案写进用户可见列；其余类别沿用 lastErrMsg（network 行含出口注解）。
	if et == domain.ErrTimeout {
		l.ErrorMessage = userFacingFailureMessage(et, lastErr)
	} else if lastErrMsg != "" {
		l.ErrorMessage = &lastErrMsg
	}
	// 日志面脱敏（spec custom-request-patch §8）：耗尽行文本来自最后一次 attempt
	// 的上游/传输错误，用 lastSel 的当次 key 做精确替换（recordLog 无 sel，故在
	// 唯一构造点做；attempt_logs 行另在 recordFailedDispatch 内脱敏）。
	l.ErrorMessage = redactLogKey(l.ErrorMessage, lastSel.UpstreamKey)
	p.recordLog(l)
	// 统一写出：via rule.UnifiedMessage，同 sanitize 同源；HTTP 信封 / WS 错误帧
	// 的分派在 sink 里（spec §4 S1.4：接口方法取代 4 处 `sink.(*wsSink)` 断言）。
	// 代理日志保留原文 lastErrMsg（边界）。三分支的语义：规则自定义文案 > 最后一跳
	// 的上游错误体 > 该跳的错误文本 > 无（兜底）。前两支在 HTTP 侧形状不同
	// （upstream_error vs 原文透传），第三支与第一支同形（`writeUpstreamMessage`），
	// 第四支走 gateway_error 兜底——因此接口上正好三个方法。
	if msg, isCustom := rule.UnifiedMessage(then, string(lastBody)); isCustom {
		sink.writeUpstreamMessage(w, st, status, msg)
	} else if len(lastBody) > 0 {
		sink.writeExhaustedBody(w, st, status, lastBody)
	} else if lastErrMsg != "" {
		sink.writeUpstreamMessage(w, st, status, lastErrMsg)
	} else {
		sink.writeExhaustedGeneric(w, st, status)
	}
}

// httpSink HTTP 信封收尾（chat/search/gemini countTokens 共用；无状态——w 经方法
// 参数流入）。**三个实现都按 `st.format` 分派**（gemini → google 信封 + 上游状态码），
// 所以内嵌它的 `geminiCountTokensSink` 只会覆盖真正不同的那个方法。
//
// 已提交 wire（`st.deliveredCommitted()`，只有 Responses 流式请求可能为真）时五个
// 方法一律**不** WriteHeader、不写 JSON，改为写**一组** Responses 错误帧
// （`event: error` + `event: response.failed`，spec sse-predelivery-failover
// §5.4）：状态码在那时早已发出，再写 JSON 会与 SSE 字节混写。直连 Responses 的
// 已知输入拒绝按提交态重建；其余维持原错误面。
type httpSink struct{}

func (s *httpSink) writeUpstreamRejection(w http.ResponseWriter, st attemptState, status int, body []byte, upstream int, cause error) {
	committed := st.deliveredCommitted()
	var e clientStreamError
	if status == http.StatusBadRequest && st.stream && st.format == domain.FormatOpenAIResponses && st.routeFormat == st.format {
		e = responsesInputError(cause, body, upstream, committed)
	}
	if e.code != "" {
		if committed {
			e.writeCommitted(w, st.format)
		} else {
			writeJSON(w, status, e.inputEnvelope())
		}
		return
	}
	if committed {
		writeCommittedStreamError(w, st.format, upstreamErrMsg(body))
		return
	}
	// 4xx 原文透传的唯一 HTTP 落点（gemini 分支改 google 信封、不透 chat 原文）。
	writePassthrough(w, st.format, status, body, "")
}

func (s *httpSink) writePrecheckRejected(w http.ResponseWriter, st attemptState) {
	if st.deliveredCommitted() {
		// 402 预检文案与未提交面同源（errNoPrice 是唯一文案）。
		writeCommittedStreamError(w, st.format, errNoPrice.msg)
		return
	}
	writePrecheckError(w, st.format)
}

// writeUpstreamMessage 上游/规则文案：非 gemini ⇒ `upstream_error` 形状，gemini ⇒
// google 信封（status 保留上游码，`writeGeminiEnvelope` 自己映射状态词）。
func (s *httpSink) writeUpstreamMessage(w http.ResponseWriter, st attemptState, status int, msg string) {
	if st.deliveredCommitted() {
		// 该路径没有上游体实参：文案即全部可交付事实（空文案由错误帧写出器兜底）。
		writeCommittedStreamError(w, st.format, msg)
		return
	}
	writeUpstreamTypeError(w, st.format, status, msg)
}

// writeExhaustedBody 耗尽面的上游错误体：非 gemini 原样透传（空体兜底
// upstream_error），gemini 归一封套——与 4xx 分支同一份 `writePassthrough`。
func (s *httpSink) writeExhaustedBody(w http.ResponseWriter, st attemptState, status int, body []byte) {
	if st.deliveredCommitted() {
		// 已提交面只透文案、不透原始 JSON（§5.4）；取不到 message 用耗尽兜底文案。
		writeCommittedStreamError(w, st.format, emOr(upstreamErrMsg(body), "all upstream attempts failed"))
		return
	}
	writePassthrough(w, st.format, status, body, "")
}

// writeExhaustedGeneric 耗尽兜底（既无体也无文本）：`gateway_error` 形状（与上游
// 事实无关的网关结论，区别于 `writeUpstreamMessage` 的 upstream_error）。
func (s *httpSink) writeExhaustedGeneric(w http.ResponseWriter, st attemptState, status int) {
	if st.deliveredCommitted() {
		writeCommittedStreamError(w, st.format, "all upstream attempts failed")
		return
	}
	writeGatewayTypeError(w, st.format, &formatError{status: status, msg: "all upstream attempts failed"})
}

// wsSink WS 错误事件帧收尾（WS 无 HTTP 状态码，拒绝语义经事件帧承载；无状态
// ——client 经方法参数 attemptState 流入）。
type wsSink struct{}

func (st attemptState) writeWSError(msg string) {
	wsWriteError(st.client, msg, st.wsQueued)
}

func (s *wsSink) writeUpstreamRejection(_ http.ResponseWriter, st attemptState, _ int, body []byte, _ int, _ error) {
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

// writeExhaustedBody 耗尽面的上游错误体：WS 帧只有文本，取体文本（空体回退
// 耗尽兜底文案——调用点保证 len(body)>0，这里只是让「WS 错误帧必有文案」成立）。
func (s *wsSink) writeExhaustedBody(_ http.ResponseWriter, st attemptState, _ int, body []byte) {
	st.writeWSError(emOr(string(body), "all upstream attempts failed"))
}

func (s *wsSink) writeExhaustedGeneric(_ http.ResponseWriter, st attemptState, _ int) {
	st.writeWSError("all upstream attempts failed")
}
