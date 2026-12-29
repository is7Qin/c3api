// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/protoconv"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// --- codex 类型 resp HTTP 分支（codex-oauth/codex-pat 类型
// openai-responses 接入——SDK 合成非流式 + Stream SSE 透传） ---
// 独立文件族（用户拍板文件边界：codex 相关处理不散落现有 caller 文件）。
// 分支插入点 = responsesCaller.Call 入口按 sel.CredentialType 分流
// （caller_responses.go）；typed 段（api_key/responses-special）零改动。与 WS
// 变体（codex_responses_ws.go）同形态编排，差异在传输面：HTTP = SDK
// HTTPClient（Responses/StreamBody——sdkbridge 扩展），WS = SDK Dial。

// errCodexResponsesNotIntegrated 501：codex 适配层未装配（SetCodex 未调用——
// main 装配缺失的显式拒绝，不让凭据缺失路径误报 502/network；与 images/WS
// 路径同款）。
var errCodexResponsesNotIntegrated = &formatError{status: http.StatusNotImplemented, msg: "codex responses unavailable (adapter not wired)"}

// headerUpstreamTransport 生效传输头（spec §6）：原生 codex responses 车道的
// 每个响应都带"网关选了什么腿"，值 = transport.Name()（http|ws）。它不是契约、
// 不进 openapi/web，是实验仪器（A/B harness 的 effective 判据）。
const headerUpstreamTransport = "x-c3api-upstream-transport"

func codexDispatchBase(sel *api.Selection, reqModel, reqID string, start time.Time, usage usageTuple, ttft *int64) AttemptOutcome {
	fp := "fp1"
	if sel != nil && sel.CandidateFingerprint != "" {
		fp = sel.CandidateFingerprint
	}
	mapped := ""
	accID := int64(0)
	tplID := int64(0)
	if sel != nil {
		mapped = sel.Model
		accID = sel.AccountID
		tplID = sel.TemplateID
	}
	lat := max(time.Since(start).Milliseconds(), 0)
	return AttemptOutcome{
		ID:               AttemptID(reqID),
		RouteClassID:     RouteClassID("rc1"),
		QualityClassID:   QualityClassID("qc1"),
		Fingerprint:      CandidateFingerprint(fp),
		TemplateID:       tplID,
		AccountID:        accID,
		RequestedModel:   reqModel,
		MappedModel:      mapped,
		CallerCategory:   CallerCodexHTTP,
		OperationTag:     OperationTag(domain.OpResponses),
		Ordinal:          1,
		IdentityRevision: IdentityRevision(1), // synthetic placeholder K; not part of the continuation (I,K) comparison (see AttemptOutcome.IdentityRevision)
		Lane:             LanePrimary,
		Generation:       Generation(1),
		Timing:           AttemptTiming{LatencyMS: lat, TTFTMS: ttft},
		Usage: AttemptUsage{
			InputTokens: usage.it, OutputTokens: usage.ot, CacheReadTokens: usage.cr, CacheCreationTokens: usage.cc, CallCount: usage.calls,
		},
		HardContinuation: false,
	}
}

// emitCodexOutcome 是 codex HTTP 车道的观测出口：只做本车道特有的 health
// 归一（客户端取消不投递健康事实），**合法性判据与拒收痕迹一律交给收敛点**
// observeDispatchOutcome（D2）。这里曾自带一份 `Validate` 早退——它与收敛点的
// 判据是同一条规则的第二份实现，而「无 owner observation」分支当时又不校验，
// 于是同一份早退既是重复又是唯一防线；现在 `d == nil` 由收敛点自己 Validate，
// 出口不再需要（也不再允许）前置校验（`observation_outlet_gate_test.go` 钉住）。
func emitCodexOutcome(ctx context.Context, p *Proxy, sel *api.Selection, o AttemptOutcome, health *AttemptHealthEvent) {
	if sel == nil {
		return
	}
	if o.Result == ResultClientCancel {
		health = nil
	}
	p.observeDispatchOutcome(ctx, o, health)
}

// callCodexResponses codex-oauth/codex-pat 类型 resp 调用：非流式 →
// 适配层 Responses（SDK 合成非流式——内部无条件 stream:true + SSE 事件聚合；
// 网关以非流式语义消费）；流式 → StreamBody（SDK 返回原始 body）→ 复用 native
// 字节级 relay（sserelay.Relay + Output）透传/转换。
//
// 预处理沿用 setModel 改写（ModelMapping 对 codex 账号生效，不静默
// 失效）；不 stripImageTools（strip 仅针对 resp/resp-ws 的
// responses-special——codex 上游自带 image 处理）。
//
// 错误分类（骨架 statusOf/upstreamBody 零改动复用）：
//   - 信封（SDK *HTTPError 包装——403 账号无权限等）→ 4xx 透传 / 429/5xx
//     failover 既有分类（failover 循环按 code 分类）
//   - fatal（errors.As 五类）→ 适配层已统一回调上报（账号失效标记 +
//     FailAccount 快照摘除——failover 不重试同账号）；code 0 → 连接级
//     MarkResult(RuleKindOf(0)) + 转移其它账号（与 images 路径同语义）
//   - RefreshError/网络 → code 0 → failover 可重试
func (p *Proxy) callCodexResponses(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, body []byte, stream bool, delivery *streamDelivery) (int, []byte, bool, error) {
	// 生效传输头（spec §6）：每个响应都带"网关选了什么腿"。写在这里是**唯一**
	// 写点——它同时覆盖下面两条早退（p.codex == nil 的 501、sel.Ext == nil 的
	// errCodexExtMissing）与流式/非流式两个入口；每次 attempt 重设，WriteHeader
	// 之后不再变 ⇒ 语义正好是"产生首字节那条腿的传输"。转换车道绕过本函数
	// （直接调 core），因此天然不写头。
	w.Header().Set(headerUpstreamTransport, sel.CodexResponsesTransport.Name())
	reqModel, _ := directRequestModel(ctx, body)
	if p.codex == nil {
		// 适配层未装配（SetCodex 未调用）：显式 501（防 nil 误走凭据缺失 502）。
		o := mergeDispatchBase(ctx, codexDispatchBase(sel, reqModel, reqID, start, usageTuple{}, nil))
		o.Result = ResultFailed
		o.HTTPStatus = AttemptStatus(http.StatusNotImplemented)
		o.Commit = CommitUpstreamResponded
		o.Terminal = true
		o.BusinessFrameSent = false
		emitCodexOutcome(ctx, p, sel, o, &AttemptHealthEvent{Kind: rule.Kind5xx, ErrorMessage: errCodexResponsesNotIntegrated.msg})
		sel.HandleOrDetached().Release()
		p.recordRejected(ctx, reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatOpenAIResponses, http.StatusNotImplemented, domain.ErrBilling, 0, usageTuple{}, start, errCodexResponsesNotIntegrated.msg)
		if delivery.isCommitted() {
			// 已提交 wire（§5.4 / §13 B1）：记录面不变，错误面只写一组 Responses 错误帧。
			writeCommittedStreamError(w, domain.FormatOpenAIResponses, errCodexResponsesNotIntegrated.msg)
			return 0, nil, true, nil
		}
		writeErr(w, errCodexResponsesNotIntegrated)
		return 0, nil, true, nil
	}
	if sel.Ext == nil {
		// 配置损坏（codex 账号必有 ext 行——快照缺 account_ext 行）：本地配置
		// 错误按连接级错误转移（失败文本落盘，耗尽 502 语义）；不上报失效（避
		// 免 account 0 无谓上报——与 WS 路径 errCodexExtMissing 同语义）。
		return 0, nil, false, errCodexExtMissing
	}
	// 凭据线：快照派生直供适配层（与 WS/images 路径同款——codex 凭据为复合
	// 结构 oauth_token+refresh_token+expires_at+pat+accountID，单字符串契约表
	// 达不了；注册表未注册 codex 类型，见 codex_responses_ws.go 注释）。
	// Codex 端点归 SDK 官方默认，网关不再派生 BaseURL。
	cred := sel.HandleOrDetached().Credential()
	if stream {
		return p.streamCodexResponses(ctx, w, r, reqID, groupID, start, sel, reqModel, &cred, body, delivery)
	}
	return p.nonstreamCodexResponses(ctx, w, r, reqID, groupID, start, sel, reqModel, &cred, body)
}

// codexRequestPrep 请求准备（§5.3）：取得条目句柄 → 构造本次尝试的 Identity。
// 错误原样上抛，由调用方按各自车道既有的错误映射收口（HTTP / stream 的状态面
// 不同，不在这里归一）。payload 是**实际发给 SDK 的体**（转换车道为转换后的体）：
// 它决定本请求是不是一轮的第一个请求（`Turn.First`）。每次尝试调用一次——跨账号
// 故障转移时按当次 sel 重算（跨缓存域时对话键随之改变）。
//
//   - 会话路径（sel.Conversation，选号时已保证 p.conversations != nil）：会话簿
//     按 (缓存域, API key, 对话标识) 合成身份；本副本命中零 Redis。
//   - 槽位路径：传入 `sel.HandleOrDetached().Thread()`，由 sdkbridge 按 payload 组装身份。
func (p *Proxy) codexRequestPrep(ctx context.Context, sel *api.Selection, cred *domain.AccountCredential, payload []byte) (sdkbridge.Prepared, sdkbridge.CallRequest, error) {
	prep, err := p.codex.Prepare(cred)
	if err != nil {
		return sdkbridge.Prepared{}, sdkbridge.CallRequest{}, err
	}
	call := sdkbridge.CallRequest{Thread: sel.HandleOrDetached().Thread(), Frame: payload}
	if req, ok := p.bookRequest(ctx, sel, prep); ok {
		call.Book = p.conversations.Call(req, payload)
	}
	return prep, call, nil
}

// bookRequest 把宿主侧原料收进会话簿请求（HTTP 与 WS 共用）。ok=false ⇒ 走槽位
// 路径：本次预留不是会话路径，或尝试 ctx 里取不到 reqMeta / 对话标识（按无对话
// 标识处理）。
//
// 与出口提示共用同一份原料和本跳 SDK 派生结果。安装号与 owner 仅在调用阶段补齐；
// 会话键的派生算法与 payload 的形状判定均留在 sdkbridge 内。
func (p *Proxy) bookRequest(ctx context.Context, sel *api.Selection, prep sdkbridge.Prepared) (sdkbridge.BookRequest, bool) {
	if !sel.Conversation || p.conversations == nil {
		return sdkbridge.BookRequest{}, false
	}
	rm, ok := ctx.Value(ctxKeyReqMeta{}).(*reqMeta)
	if !ok || !rm.hasConv {
		return sdkbridge.BookRequest{}, false
	}
	req := rm.bookIdentity(sel.CacheDomain)
	req.InstallationID, req.Owner = sel.InstallationID, prep.Owner()
	return req, true
}

// codex403Failure 只从 SDK 调用失败出口把本跳证据交给循环，和读流后的
// preDeliveryFailure 互斥。循环采完耗时即去掉这一层，分类和解包只看 err；
// 需要脱敏时仅在收尾后的受限诊断中使用 original。
type codex403Failure struct {
	err       error
	prep      sdkbridge.Prepared
	rowXID    int64
	entry     sdkbridge.ResponsesEntrypoint
	transport domain.CodexResponsesTransport
	facts     sdkbridge.Dial403Facts
	original  error
}

func (e *codex403Failure) Error() string { return e.err.Error() }
func (e *codex403Failure) Unwrap() error { return e.err }

func (e *codex403Failure) observe(c *sdkbridge.Codex, reqID string) {
	err := e.original
	if err == nil {
		err = e.err
	}
	c.ObserveResponses403(e.prep, err, reqID, e.rowXID, e.entry, e.transport, e.facts)
}

// Keep only the SDK's fixed code in newly intercepted errors. This marker is
// local to Codex, not an extension to the generic payload/status table.
type codexInputRejection struct {
	*sdkbridge.EnvelopeError
	clientStreamError
}

func newCodexInputRejection(r sdkbridge.ResponsesRejection) error {
	e := clientStreamError{code: r.Code, message: "upstream rejected request"}
	body, _ := json.Marshal(e.inputEnvelope())
	return &codexInputRejection{sdkbridge.NewEnvelopeError(r.Status, string(body), nil), e}
}

// Only the failing SDK boundary can establish event provenance. The selected
// object is for diagnostics; the envelope alone feeds rules and persistence.
type responsesEventFailure struct {
	*sdkbridge.EnvelopeError
	source responseErrorSource
	input  clientStreamError
}

func (e *responsesEventFailure) Unwrap() error { return e.EnvelopeError }

// Only an uncommitted, verified event needs to carry diagnostics alongside
// its existing envelope. An empty selection still rules out raw-body logging.
func (s responseErrorSource) withDiagnostics(err error) error {
	if env, ok := err.(*sdkbridge.EnvelopeError); ok && env.Status >= 400 && env.Status < 500 {
		return &responsesEventFailure{EnvelopeError: env, source: s}
	}
	return err
}

// Keep only the confirmed axis and accumulated wait, not an error chain or the body.
type wsPressure struct {
	reason string
	wait   time.Duration
}

func (s wsPressure) carry(ctx context.Context, committed bool) {
	if s.reason == "" && !committed {
		return
	}
	if h := ensureDispatchHandoff(ctx); h != nil {
		if s.reason != "" {
			h.pressure = s
		}
		h.heartbeatCommitted = h.heartbeatCommitted || committed
	}
}

// Only hand back a verified rejection, never a deadline observed afterwards.
func codexHandoffError(ctx context.Context, err error, wsRejected bool) error {
	if !wsRejected {
		return markGatewayBudget(ctx, err)
	}
	if h := ensureDispatchHandoff(ctx); h != nil {
		h.wsRejected = true
	}
	return err
}

// Only append to the private diagnostic after rule classification.
func (s wsPressure) diagnostic(msg string) string {
	return domain.TruncateErrMsg(fmt.Sprintf("%s (%s wait_ms=%d)", msg, s.reason, s.wait.Milliseconds()))
}

// Read advice and any correction from the direct bridge handoff before
// narrowing an event to its selected diagnostic or exposing an HTTP body.
func codexCallFailure(ctx context.Context, err error) (error, sdkbridge.RetryAdvice, sdkbridge.InputCorrection, sdkbridge.QuotaRejection) {
	if s := sdkbridge.ResponsesWSBackpressure(err); s.Reason != "" {
		wsPressure{s.Reason, s.Wait}.carry(ctx, false)
	}
	advice := sdkbridge.ResponsesRetryAdvice(err)
	if r := sdkbridge.ResponsesCallRejection(nil, err); r.Status != 0 {
		return newCodexInputRejection(r), advice, r.Correction, sdkbridge.QuotaRejection{}
	}
	// Inspect before converting a WS event to a small public envelope. An
	// unsafe prewarm still counts at its original capacity for wait admission.
	quota := sdkbridge.ResponsesRejectionOf(err)
	if quota == (sdkbridge.QuotaRejection{}) {
		err = codexCallError(ctx, err)
	}
	return err, advice, sdkbridge.InputCorrection{}, quota
}

func codexCallError(ctx context.Context, err error) error {
	raw, guardCode, selected := sdkbridge.ResponsesCallEvent(err)
	if raw == nil {
		return codexResponsesError(ctx, err, responseErrorSource{})
	}
	var source responseErrorSource
	if selected { // Aggregation already selected the bare error object.
		source = responseErrorSource{raw: raw, code: gjson.GetBytes(raw, "code").Str}
	} else {
		source = selectResponseError(raw, guardCode, true)
	}
	return source.withDiagnostics(codexResponsesError(ctx, err, source))
}

func codexReadSource(err error) responseErrorSource {
	raw, fallback := sdkbridge.ResponsesReadPayload(err)
	if raw == nil || fallback || statusOf(err) != http.StatusBadRequest {
		return responseErrorSource{}
	}
	return selectResponseError(raw, "", true)
}

func codexResponsesError(ctx context.Context, err error, source responseErrorSource) error {
	if source.code != "" {
		if input := source.inputError(statusOf(err), ""); input.code != "" {
			body, _ := json.Marshal(input.inputEnvelope())
			return &responsesEventFailure{sdkbridge.NewEnvelopeError(http.StatusBadRequest, string(body), err), source, input}
		}
	}
	// Other converted WS errors retain the existing scalar-only envelope.
	if frame := sdkbridge.ConvertedWSFrame(ctx, err); len(frame) != 0 {
		detail := map[string]string{"message": "upstream rejected request"}
		if gjson.ValidBytes(frame) {
			if msg := emOr(gjson.GetBytes(frame, "error.message").Str, gjson.GetBytes(frame, "message").Str); strings.TrimSpace(msg) != "" {
				detail["message"] = truncateRunes(msg, domain.ErrMsgMaxLen)
			}
			if code := emOr(gjson.GetBytes(frame, "error.code").Str, gjson.GetBytes(frame, "code").Str); code != "" && len(code) <= upstreamRejectCodeMaxLen {
				detail["code"] = code
			}
			if typ := gjson.GetBytes(frame, "error.type").Str; typ != "" && len(typ) <= upstreamRejectCodeMaxLen {
				detail["type"] = typ
			}
		}
		body, _ := json.Marshal(map[string]any{"error": detail})
		err = sdkbridge.NewEnvelopeError(statusOf(err), string(body), err)
	}
	return err
}

// Both dispatched lanes supply the current wire model (after conversion, if
// any). Standalone core calls can supply a logging name unrelated to the body.
func setCodexModel(ctx context.Context, body []byte, current, target string) ([]byte, error) {
	if dispatchFromContext(ctx) == nil {
		return setModel(body, target)
	}
	return setKnownModel(body, current, target)
}

// nonstreamCodexResponses 直连 codex resp 非流式（薄封装 core：注入直连 output——
// 合成体原样透传、日志口径 openai-responses）。直连路径逐字节不变。
func (p *Proxy) nonstreamCodexResponses(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, cred *domain.AccountCredential, body []byte) (int, []byte, bool, error) {
	return p.nonstreamCodexResponsesCore(ctx, r, reqID, groupID, start, sel, reqModel, cred, body, &codexDirectOutput{w: w})
}

// nonstreamCodexResponsesCore 非流式 codex resp core（渲染经注入 output——core
// 体内无转换分支）：setModel 改写（与 typed 非流式 SDK 路径 params.Model =
// sel.Model 等价；短路守卫零分配）→ 适配层 Responses → out.Body 写出（直连 =
// 合成体原样转发 application/json；转换 = responses 合成体经 protoconv 反向映射
// 回客户端协议 + 客户端模型回填）→ 合成体顶层 usage 提取（SDK 把 response.usage
// 提升到合成体顶层；无 type 字段）。turn-state：槽位路径既不带也不捕获（Sink=nil）
// ——本层不读也不回写。
// 日志 Format 由 out.LogFormat() 自报。
func (p *Proxy) nonstreamCodexResponsesCore(ctx context.Context, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, cred *domain.AccountCredential, body []byte, out codexRespBody) (int, []byte, bool, error) {
	streamBody, err := setCodexModel(ctx, body, reqModel, sel.Model)
	if err != nil {
		return 0, nil, false, err
	}
	// 非流式超时：HTTPClient.Timeout 不可用（流式/非流式四方法共享，
	// 覆盖整个响应体读取会切断长流式 SSE）——非流式方法各自包 ctx 超时；TCP
	// 黑洞读停滞 → 超时触发 → 连接级错误转移（并发槽/连接/goroutine 不无限占用，
	// failover 可转移）。
	ctx, cancel := context.WithTimeoutCause(ctx, p.cfg.UpstreamTimeout, errGatewayUpstreamTimeout)
	defer cancel()
	// 请求级身份（§3.1）：**先准备条目句柄**，再由会话给出身份——同账号并发各持
	// 不同会话 ⇒ 上游见多条独立线程。身份经 SDK 每次调用传入，不再是连接/客户端的
	// 构造期配置。
	prep, call, err := p.codexRequestPrep(ctx, sel, cred, streamBody)
	if err != nil {
		if r.Context().Err() != nil {
			return 0, nil, false, r.Context().Err()
		}
		return statusOf(err), upstreamBody(err), false, err
	}
	// 直连和转换都用本跳模板的选择；实际传输及回退由 SDK 决定。
	transport := sel.CodexResponsesTransport
	check := scheduler.QuotaCheckFor(sel)
	var confirmed *bool
	if check != nil {
		confirmed = new(bool)
	}
	raw, err := p.codex.ResponsesCall(ctx, prep, sel.Egress, call, transport, confirmed)
	if err != nil {
		if r.Context().Err() != nil {
			return 0, nil, false, p.canceledCodexCall(r.Context(), sel, groupID, sdkbridge.ResponsesRejectionOf(err))
		}
		// SDK 本地拒绝（§5.4）：客户端错误、未出网——本地 400 终止，不分类不转移。
		if isCodexInvalidBody(err) {
			p.finishCodexInvalidBody(ctx, reqID, groupID, start, sel, reqModel, out.LogFormat(), err)
			writeCodexInvalidBody(out.Writer(), err)
			return 0, nil, true, nil
		}
		// 网关预算到期（UpstreamTimeout 哨兵）⇒ 错误带标记，pipeline 零状态归类
		// 判成 timeout；客户端自己的 deadline/取消不带此标记（§3.1）。
		err, advice, correction, quota := codexCallFailure(ctx, err)
		code := statusOf(err)
		err = markGatewayBudget(ctx, err)
		if code == http.StatusForbidden {
			err = &codex403Failure{err: err, prep: prep, rowXID: api.SnapshotRowXID(sel),
				entry: sdkbridge.RESTNonstream, transport: transport, facts: prep.Dial403Facts(err, cred)}
		}
		rb, err := codexAttemptFailure(err, advice, quota)
		p.riskHTTPError(ctx, sel.AccountID, reqModel, err, rb)
		return code, rb, false, withCodexCorrection(ctx, nil, err, advice, correction)
	}
	// 写出字节：直连原样透传合成体；转换路径反向映射回客户端协议（+ 客户端模型
	// 回填）。转换失败在任何字节写出前返回，交 failover 分类（→ 500）。
	delivered, err := out.Body(raw)
	if err != nil {
		// A partial result cannot be replayed, even over HTTP (including fallback).
		forbidden := sdkbridge.ConvertedWSResponse(ctx) || gjson.GetBytes(raw, "status").Str == "incomplete"
		return http.StatusInternalServerError, nil, false, withRetryAdvice(err, sdkbridge.RetryAdvice{Forbidden: forbidden})
	}
	if check != nil && delivered {
		// A successful Write can still be sitting in net/http's buffer. A
		// failed final flush withholds completion, never authorizes a replay.
		delivered = sserelay.FlushWriter(out.Writer()) == nil
	}
	// 合成体顶层 usage：缺失/显式 null → ok=false → 恒 0。
	var it, ot, cr, cc int64
	if t, ok := responsesBodyUsage(raw); ok {
		it, ot, cr, cc = t.it, t.ot, t.cr, t.cc
		// 推进（§3.3）：SDK 的聚合臂在返回前已 Close（连接同步归还进 idle 表），
		// 所以此刻推进/退休看得见那条连接。仅"成功取到 usage"才推进。
		sel.HandleOrDetached().StepIdentity()
	}
	// 宿主工具/图片计数（非流式：合成体 output 顶层；同一 imgOn 门）。
	oc := respOutputCountsBody(raw, respImageDetectOn(sel))
	ut := usageTuple{it: it, ot: ot, cr: cr, cc: cc, calls: oc.Img, tools: oc.toolCounts()}
	o := mergeDispatchBase(ctx, codexDispatchBase(sel, reqModel, reqID, start, ut, nil))
	o.Result = ResultSuccess
	o.HTTPStatus = AttemptStatus(http.StatusOK)
	o.Commit = CommitResponseStarted
	o.BusinessFrameSent = true
	o.Terminal = true
	emitCodexOutcome(ctx, p, sel, o, &AttemptHealthEvent{Kind: rule.KindOK})
	p.finish(ctx, start, sel, withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), out.LogFormat(), http.StatusOK, domain.ErrNone, ut, start)), CommitResponseStarted))
	if check != nil {
		check.Finish(ctx, delivered && *confirmed)
	}
	return http.StatusOK, nil, true, nil
}

// streamCodexResponses 直连 codex resp 流式（薄封装 core：注入直连 plan——上游
// 原始 SSE 字节 verbatim 透传；日志口径 openai-responses）。
func (p *Proxy) streamCodexResponses(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, cred *domain.AccountCredential, body []byte, delivery *streamDelivery) (int, []byte, bool, error) {
	return p.streamCodexResponsesCore(ctx, w, r, reqID, groupID, start, sel, reqModel, cred, body, codexDirectStreamPlan(), delivery)
}

// Relay can stop at its line limit or return ctx.Err() instead of reading the
// SDK cause. A deadline observed after an explicit rejection is not such a stop.
func codexReadAdvice(ctx context.Context, body io.ReadCloser, err error) sdkbridge.RetryAdvice {
	hostReadFailure := errors.Is(err, sserelay.ErrLineTooLong) ||
		err == context.DeadlineExceeded && errors.Is(context.Cause(ctx), errGatewayUpstreamTimeout)
	return sdkbridge.ResponsesReadAdvice(body, err, hostReadFailure)
}

const managedWSWriteTimeout = 10 * time.Second

// streamCodexResponsesCore 流式 codex resp core（渲染经注入 plan——core 体内无
// 转换分支）：setModel 改写 → 适配层 StreamBody 取上游 raw body → 复用 native
// 字节级 relay（sserelay.Relay + Output：完整帧转发 / 自适应批量 flush / 静默
// 保活）：直连 verbatim（原始 SSE 字节含 event:/[DONE] 原样透传）；converted 经
// plan.mapper（protoconv.StreamMapper 适配 sserelay seam，先过滤源协议 [DONE]）
// 映射为客户端协议帧 + 客户端模型回填，流末按「目标终止帧尚未产生」补发
// （plan.finish）。日志 Format 由 plan.logFormat 自报。
//
// ProcessFrame 只分类一次：先拦截拒绝，再映射、采样源帧（含 drop）。
//
// 首帧响应头由 Output 自管（仅确写帧/Commit 时提交）。首帧前失败 → 头未提交，
// HTTP 状态可用 → (code, body, false) 交 failover 循环正常分类（4xx 透传 /
// 429/5xx 转移 / 耗尽 502）。
//
// 断开/超时/已提交错误收尾走统一出口判定 classifyStreamExit（§3.7）：客户端取消
// → 不 MarkResult（200 ErrAbort——上游已消费请求，token 取断前已收 usage）；
// 未提交读取失败 → pipeline；已提交 → 客户端协议 SSE error + recordStreamAbort。
func (p *Proxy) streamCodexResponsesCore(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, cred *domain.AccountCredential, body []byte, plan codexStreamPlan, delivery *streamDelivery) (int, []byte, bool, error) {
	ctx, cancel := p.streamBudgetCtx(ctx)
	defer cancel()
	streamBody, err := setCodexModel(ctx, body, reqModel, sel.Model)
	if err != nil {
		return 0, nil, false, err
	}
	// 请求级身份同非流式（先准备条目句柄，再取身份）。
	prep, call, err := p.codexRequestPrep(ctx, sel, cred, streamBody)
	if err != nil {
		if r.Context().Err() != nil {
			return 0, nil, false, r.Context().Err()
		}
		return streamUpstreamStatus(statusOf(err)), upstreamBody(err), false, err
	}
	transport := sel.CodexResponsesTransport
	resp, err := p.codex.StreamBodyCall(ctx, prep, sel.Egress, call, transport)
	if err != nil {
		// 客户端断开（上游响应前）优先归因。
		if r.Context().Err() != nil {
			return 0, nil, false, p.canceledCodexCall(r.Context(), sel, groupID, sdkbridge.ResponsesRejectionOf(err))
		}
		// SDK 本地拒绝（§5.4）：首帧前——本地 400 终止，不分类不转移。按本切片
		// 后的新形态，首跳可能已用网关心跳提交 wire（§13 B1）：此时不能再
		// WriteHeader/写 JSON，改只写一组 Responses 错误帧（记录面不变）。
		if isCodexInvalidBody(err) {
			p.finishCodexInvalidBody(ctx, reqID, groupID, start, sel, reqModel, plan.logFormat, err)
			if delivery.isCommitted() {
				writeCommittedStreamError(w, domain.FormatOpenAIResponses, codexInvalidBodyMsg)
				return 0, nil, true, nil
			}
			writeCodexInvalidBody(w, err)
			return 0, nil, true, nil
		}
		// 首帧前信封错误（4xx 透传 / 429/5xx failover / fatal）：未写出任何
		// 字节，HTTP 状态可用，交 failover 循环分类。SDK StreamBody 对所有非
		// 200 返 *HTTPError（含 201/204/3xx）——上游 2xx-非-200 归一 502
		// （streamUpstreamStatus），不可直接 statusOf 当 4xx 处理。
		err, advice, correction, quota := codexCallFailure(ctx, err)
		code := streamUpstreamStatus(statusOf(err))
		err = markGatewayBudget(ctx, err)
		if code == http.StatusForbidden {
			err = &codex403Failure{err: err, prep: prep, rowXID: api.SnapshotRowXID(sel),
				entry: sdkbridge.RESTStream, transport: transport, facts: prep.Dial403Facts(err, cred)}
		}
		rb, err := codexAttemptFailure(err, advice, quota)
		p.riskHTTPError(ctx, sel.AccountID, reqModel, err, rb)
		return code, rb, false, withCodexCorrection(ctx, delivery, err, advice, correction)
	}
	// A panic during setup or relay still leaves us owning the SDK's borrowed frame.
	closed := false
	defer func() {
		if !closed {
			_ = resp.Body.Close()
		}
	}()
	// SDK StreamBody 仅 200 放行；防御性再校验（上游 2xx-非-200 归一 502）。
	if resp.StatusCode != http.StatusOK {
		return streamUpstreamStatus(resp.StatusCode), readUpstreamBody(resp), false, nil
	}
	opts := sserelay.OutputOptions{Ctx: ctx, Cancel: cancel}
	// Inspect the actual stream before the first Read can switch to HTTP.
	if sdkbridge.ManagedWSBody(resp.Body) {
		opts.WriteTimeout = managedWSWriteTimeout
	}
	out := newClientStreamOutput(w, r, plan.gw, p.cfg.StreamKeepaliveInterval, opts)
	defer releaseStreamOutput(ctx, out)
	// Retain only SDK facts on failure, never the relay's pooled event bytes.
	var sample struct {
		it, ot, cr, cc int64
		ttft           *int64
		counts         respStreamCounts
		correction     *sdkbridge.InputCorrection
		quota          *sdkbridge.QuotaRejection
		verifiedReject bool // this relay event or managed read, even without a correction
		seenData       bool // includes held and mapper-dropped data, even [DONE]
		usageTaken     bool
		terminal       codexStreamTerminal // source evidence, independent of mapper.Done
		canConfirm     bool                // an earlier refusal disarms review, not delivery
		sawContent     bool
		veto           bool
	}
	check := scheduler.QuotaCheckFor(sel)
	sample.canConfirm = check != nil
	// Capture the two callback pointers, not the entire stream plan.
	mapper, terminalDone := plan.mapper, plan.terminalDone
	direct := mapper == nil
	counts := &sample.counts
	counts.imgOn = respImageDetectOn(sel)
	face := sel.CredentialType.UpstreamFace()
	backend := face == credential.FaceCodexBackend
	observeError := func(data []byte) {
		if backend {
			sample.veto = sample.veto || sdkbridge.ResponsesPayloadVeto(errorPayloadSelectors(data))
		}
		if p.risk.CanObserve() {
			p.riskHTTPCode(ctx, sel.AccountID, reqModel, riskDeclaration(data, riskErrorFrame))
		}
	}
	// 前置帧暂存（spec sse-predelivery-failover §4/§5.1）：只有直连 plan 开启，
	// 判据直接读 ProcessFrame 已维护的两个事实（不二次解析帧）——首个语义内容/终态帧
	// 之前到达的非语义帧（created/in_progress/metadata/注释）不写客户端。
	var holdPrelude func(sserelay.Event) bool
	if plan.holdPrelude {
		holdPrelude = func(sserelay.Event) bool { return !sample.sawContent && !sample.terminal.seen }
	}
	relay := sserelay.RelayWithResult(ctx, w, resp.Body, sserelay.Config{
		Output:      out,
		Terminal:    plan.finish,
		HoldPrelude: holdPrelude,
		ProcessFrame: func(ev sserelay.Event) ([]byte, bool, error) {
			pending := sample.canConfirm && !sample.terminal.seen
			info, cancelled := classifyResponsesSource(ev, pending)
			// The SSE name can independently declare cancellation, even on a delta.
			if pending && (info.FailureEvent || cancelled || string(ev.Event) == "response.cancelled") {
				sample.canConfirm = false
			}
			if info.FailureEvent {
				// Only a complete event may authorize an input correction. A valid
				// failure JSON at EOF still establishes quota without the blank line.
				if endsWithBlankLine(ev.Raw) {
					if r := sdkbridge.ResponsesStreamRejection(resp, ev.Event, ev.Data); r.Status != 0 {
						// Drain accepted frames, not the relay's still-held prelude.
						if err := out.DrainFlush(); err != nil {
							return nil, false, err
						}
						sample.verifiedReject = true
						if r.Correction.Available() {
							sample.correction = new(r.Correction)
						}
						return nil, false, newCodexInputRejection(r)
					}
				}
				if q := sdkbridge.ResponsesStreamQuota(resp, ev.Data); q.QuotaReason != "" || q.Unsafe {
					if sample.terminal.completed || direct && sample.terminal.seen || terminalDone != nil && terminalDone() {
						// A read error in this same batch skips the relay's final drain.
						return nil, true, out.DrainFlush()
					}
					if backend && info.ErrorEvent {
						sample.veto = sample.veto || sdkbridge.ResponsesPayloadVeto(errorPayloadSelectors(ev.Data))
					}
					// WriteError drains prior content after delivery has been frozen.
					sample.quota = &q
					return nil, false, errUnsafeResponsesFailure
				}
			}
			frame, drop := ev.Raw, false
			if direct {
				if pe := sserelay.AsPayloadError(ev); pe != nil {
					if len(ev.Data) > 4<<10 { // relay omits selectors on large named errors
						observeError(ev.Data)
					}
					return nil, false, pe
				}
			} else {
				frame, drop = mapper(ev)
			}
			sample.seenData = sample.seenData || len(ev.Data) != 0
			// Observe the original source after mapping, even for dropped frames.
			if info.ErrorEvent {
				if !direct {
					observeError(ev.Data)
				} else if p.risk.CanObserve() {
					p.riskHTTPCode(ctx, sel.AccountID, reqModel, riskDeclaration(ev.Data, riskErrorFrame))
				}
			} else if (info.Rejected || info.Terminal && !info.usageTerminal()) && p.risk.CanObserve() {
				// Raw source bytes survive a mapping/drop only for this callback.
				p.riskHTTPCode(ctx, sel.AccountID, reqModel, riskDeclaration(ev.Data, riskTerminalFrame))
			}
			// 宿主工具/图片计数（与 usage 嗅探解耦：每帧都过，计数入口只吃分类）。
			sample.counts.onFrame(info.Kind, ev.Data)
			if sample.terminal.observe(info) && sample.canConfirm {
				// The fast classifier accepts a type prefix and merges event and
				// data.type for billing. Only validate the winning source terminal.
				data := jsontext.Value(ev.Data)
				name := string(ev.Event)
				sample.canConfirm = !info.Incomplete && (name == "" || name == "message" || name == "response.completed") &&
					(info.Kind == respFrameCompleted || info.Kind == respFrameUnparsed) && data.Kind() == '{' && data.IsValid() &&
					sdkbridge.ResponsesStreamCompletion(resp, data)
			}
			// 交付事实（§3 D1）：车道只累积事实，不解释 kind 语义。
			if info.Content {
				sample.sawContent = true
			}
			// 唯一写出前采样 seam（含 drop 帧）：TTFT 仅对**真实 payload** 计时
			// （纯注释、[DONE] 和协议帧不计，response.created 等仍计）。
			claim := bytes.TrimSpace(ev.Data)
			if sample.ttft == nil && !info.Protocol && len(claim) != 0 && !bytes.Equal(claim, []byte("[DONE]")) {
				ms := time.Since(start).Milliseconds()
				sample.ttft = &ms
			}
			// usage 只在终态帧上取：completed 与 **incomplete** 都算终态——
			// 流式截断（response.incomplete）带的 usage 是这一轮唯一的用量，漏掉
			// 就等于计 0（spec gemini-to-resp §6.3 / backlog-behavior-fixes S2）。
			// 判定用 `info.usageTerminal()`（Completed || Incomplete；data.type 或
			// event 名，**不**吃空行门：截断末帧 token 照计，见
			// classifyResponsesFrame）。responsesCompletedUsage 只取值，不再分类。
			// 首个命中后跳过（终态事件唯一）。
			if !sample.usageTaken && info.usageTerminal() {
				if hit, ok := responsesCompletedUsage(ev.Data); ok {
					sample.it, sample.ot, sample.cr, sample.cc = hit.it, hit.ot, hit.cr, hit.cc
					sample.usageTaken = true
				}
			}
			// Codex 不写续接绑定（直连与转换车道一致）：会话连续性由 SDK
			// 会话簿承担，previous_response_id 也不再解析钉选（见
			// resolveFormatContinuation）。
			return frame, drop, nil
		},
	})
	// 客户端终态（§3.3）：直连车道累积 info.Terminal；转换车道用
	// plan.terminalDone（mapper.Done——客户端终态由 mapper 自产）。
	sawContent, terminalSeen := sample.sawContent, direct && sample.terminal.seen
	clientTerminalSeen := terminalSeen
	if terminalDone != nil {
		clientTerminalSeen = terminalDone()
	}
	// Freeze the consumed read before Close or an account callback can change
	// the budget. The relay's exit still determines the host replay veto.
	err = relay.Err
	var advice sdkbridge.RetryAdvice
	var quota sdkbridge.QuotaRejection
	var fatal error
	var wsRejected bool
	if err != nil {
		advice = codexReadAdvice(ctx, resp.Body, err)
		switch {
		case sample.quota != nil:
			quota = *sample.quota
		case sdkbridge.IsWSReadRejection(resp.Body, relay.ReadErr):
			quota = sdkbridge.ResponsesReadRejection(resp.Body, relay.ReadErr)
			if sdkbridge.IsFatal(relay.ReadErr) {
				fatal = relay.ReadErr
			}
			status := statusOf(relay.ReadErr)
			// Unsafe alone is a disclosure veto, not a refusal.
			wsRejected = fatal != nil || quota.QuotaReason != "" || status >= 400 && status < 600
			if wsRejected && err == context.DeadlineExceeded && !out.WriteFailed() && errors.Is(context.Cause(ctx), errGatewayUpstreamTimeout) {
				err = relay.ReadErr
				if status == http.StatusTooManyRequests && fatal == nil && quota == (sdkbridge.QuotaRejection{}) {
					advice.NotBefore = sdkbridge.ResponsesReadAdvice(resp.Body, err, true).NotBefore
				}
			}
		case relay.ReadErr != nil && !out.SelfCanceled():
			// Keep the ordinary HTTP and lazy POST projections on the main
			// error. Neither a hidden read nor a writer can attest to a WS event.
			quota = sdkbridge.ResponsesReadRejection(resp.Body, err)
			if sdkbridge.IsFatal(err) && !sdkbridge.ManagedWSBody(resp.Body) {
				fatal = err
			}
		}
	}
	ttft := sample.ttft
	ut := usageTuple{it: sample.it, ot: sample.ot, cr: sample.cr, cc: sample.cc, calls: counts.imageCount(), tools: counts.toolCounts()}
	classify := func() streamExitKind {
		return classifyStreamExit(ctx, out, err, wsUsageFromTuple(ut), ttft)
	}
	preDelivery := func() bool {
		return plan.holdPrelude && !sawContent && !terminalSeen && !out.BusinessFrameSent() &&
			quota == (sdkbridge.QuotaRejection{}) && upstreamStatusOf(err) == 0
	}
	// A verified refusal can yield an unused wire or a heartbeat-only wire.
	// Decide once after the heartbeat joins, before Close or account reporting
	// can expire that wire. This ends our writes, not the request's retry checks.
	var exit streamExitKind
	early := wsRejected && !clientTerminalSeen && (!out.Committed() || preDelivery())
	arrayTail := err != nil && plan.gw != nil && plan.gw.array
	if early {
		exit = classify()
		if exit == streamExitUncommitted || exit == streamExitCommitted {
			out.Finish()
		}
	} else if opts.WriteTimeout > 0 && !arrayTail && (clientTerminalSeen || !direct && err == nil) {
		// A converted array on a trailing read error still needs its guarded
		// closing bracket below; clean EOF ran finish.
		out.Finish()
	}
	closed = true // Close itself must not be retried on panic.
	_ = resp.Body.Close()
	// Read-time account errors bypass StreamBodyPrepared's translation. Use
	// the frozen Prepared generation even when cancellation wins the wire.
	if fatal != nil {
		p.codex.FatalPrepared(prep, fatal)
	}
	// 终态之后尾块读错/多垃圾：客户端已拿到终态 ⇒ 不翻失败、不追加第二条终态，
	// 按成功收口（写失败是客户端侧事实，仍走失败出口）。
	if terminalCloseOut(ctx, err, clientTerminalSeen, out.WriteFailed()) {
		err = plan.gw.closeArrayIfNeeded(out)
		if arrayTail && opts.WriteTimeout > 0 {
			out.Finish()
		}
	}
	var pressure wsPressure
	var bodyPressured bool
	if err != nil {
		// The pump can fail on the tail of an accepted event or rendering
		// error. Only transport failure or a later relay stop can use its cause.
		s := sdkbridge.ResponsesWSBodyBackpressure(resp.Body)
		bodyPressured = s.Reason != ""
		if bodyPressured && !clientTerminalSeen &&
			(sdkbridge.IsWSBackpressure(err) || errors.Is(err, context.DeadlineExceeded) || out.WriteFailed()) {
			pressure = wsPressure{s.Reason, s.Wait}
		}
	}
	// 干净 EOF 但直连流整条没有终态事件（F1）⇒ 截断按失败收口；上游把这次
	// 「过载/断流」表达成 WS 关闭（transport=ws）时同样收成截断（关闭码只进文案，
	// spec ws-close-truth §3 D2/D3）。**必须早于 StepIdentity**：否则截断仍推进
	// 身份/退休。转换子车道由 plan.finish 自己保证终态（Finish 对不支持的方向返回
	// nil，无终态即该方向既有语义）。
	var truncated *streamTruncated
	if !clientTerminalSeen && direct {
		truncated = p.truncationOf(err, sawContent)
		if truncated != nil {
			err = truncated
		}
	}
	// 推进/退休（§3.3 顺序契约）：relay 读到终态 → Close（连接同步归还进 idle 表）
	// → Step（退休此刻才看得见那条连接）→ finish。提前 Close / 取消 / 读取失败
	// **不推进不退休**；failover 重试因此不可能"先推进再失败"。
	if err == nil && sample.usageTaken {
		sel.HandleOrDetached().StepIdentity()
	}
	if err != nil {
		readErr := err
		var source responseErrorSource
		var correction sdkbridge.InputCorrection
		if sample.verifiedReject {
			if sample.correction != nil {
				correction = *sample.correction
			}
		} else if r := sdkbridge.ResponsesCallRejection(resp, err); r.Status != 0 {
			// A managed read may have consumed the event or a lazy fallback POST.
			// Neither the diagnostic observer nor the health path may see its raw error.
			sample.verifiedReject = true
			err, correction = newCodexInputRejection(r), r.Correction
			readErr = err
		} else if transport == domain.CodexResponsesTransportWS && quota == (sdkbridge.QuotaRejection{}) {
			readErr = sdkbridge.MarkWSReadError(resp.Body, err)
			source = codexReadSource(readErr)
			err = codexResponsesError(ctx, readErr, source)
			if _, ok := err.(*responsesEventFailure); ok {
				readErr = err // 投影已保留所选的原始字段，无需观测时重扫。
			}
		}
		// A projected 400 must not turn an unsafe or quota refusal into a billing marker.
		if quota == (sdkbridge.QuotaRejection{}) {
			p.riskHTTPError(ctx, sel.AccountID, reqModel, readErr, nil)
		}
		// 成功打开响应体之后只能否决重放。外部 SSE 解析器提供的字段也只交 SDK 判定。
		if payload, ok := errors.AsType[*sserelay.PayloadError](err); sample.veto || ok && backend && sdkbridge.ResponsesPayloadVeto(payload.Code, payload.Type) {
			advice.Forbidden = true
		}
		if !early {
			exit = classify()
		}
		// A derived timeout can mask a later disconnect during Close or either
		// account callback. Recheck the transport, not the frozen write decision;
		// a real failed write keeps its own cancellation/timeout precedence.
		framesSent, writeFailed := out.BusinessFrameSent(), out.WriteFailed()
		checkIngress := func() {
			if !wsRejected || writeFailed {
				return
			}
			switch r.Context().Err() {
			case context.Canceled:
				exit = streamExitClientCancel
			case context.DeadlineExceeded:
				if exit == streamExitCommitted {
					exit = streamExitWriteFailed
				}
			}
		}
		checkIngress()
		// The 1011 must be both a consumed read and the unmasked exit, not
		// a writer error or a hidden read. It never authorizes replay.
		if truncated != nil && truncated.code == 1011 && truncated.immediateClose && !truncated.content &&
			plan.holdPrelude && !terminalSeen && face == credential.FaceSIWCPlatform &&
			p.siwcEligibility != nil && advice.Forbidden && relay.ReadErr != nil && !bodyPressured &&
			!wsRejected && !sample.verifiedReject && quota == (sdkbridge.QuotaRejection{}) && check == nil &&
			(exit == streamExitUncommitted || exit == streamExitCommitted) && !framesSent && !writeFailed &&
			sdkbridge.ManagedWSBody(resp.Body) && ctx.Err() == nil {
			if h := ensureDispatchHandoff(ctx); h != nil {
				h.reviewSIWC = true
			}
		}
		// Only uncommitted failures still going to the pipeline are reported there.
		confirmed := quota.QuotaReason != ""
		if confirmed && exit != streamExitUncommitted {
			q := &quotaRefusal{reason: quota.QuotaReason, notBefore: quota.RetryNotBefore}
			p.reportQuota(ctx, sel, scheduler.QuotaSource(sel), groupID, q)
			err, readErr = q, nil
			checkIngress()
		}
		switch exit {
		case streamExitClientCancel:
			// 0a 客户端断开：上游已消费请求（成功），仍须记录用量（成功请求丢日志
			// 防线）；按 abort 收尾不 MarkResult、不投递健康事件。
			o := mergeDispatchBase(ctx, codexDispatchBase(sel, reqModel, reqID, start, ut, ttft))
			o.Result = ResultClientCancel
			o.HTTPStatus = 0
			o.Commit = CommitResponseStarted
			o.BusinessFrameSent = true
			o.Terminal = true
			emitCodexOutcome(ctx, p, sel, o, nil)
			l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), plan.logFormat, http.StatusOK, domain.ErrAbort, ut, start))
			l.TTFTMS = ttft
			p.finish(ctx, start, sel, withCommit(l, commitStateFor(framesSent, writeFailed, true)))
			return 0, nil, true, nil
		case streamExitUncommitted:
			// 转换信封不含原始诊断；只从本次读标记取回，400 已为输入投影选过对象。
			if env, ok := err.(*sdkbridge.EnvelopeError); ok && env.Status >= 400 && env.Status < 500 {
				if raw, fallback := sdkbridge.ResponsesReadPayload(readErr); raw != nil && !fallback {
					if env.Status != http.StatusBadRequest {
						source = selectResponseError(raw, "", true)
					}
					err = source.withDiagnostics(err)
				}
			}
			// 未提交读取失败 → pipeline（handled=false，可 failover/写 JSON）；缓冲残余丢弃。
			// body 保留上游拒绝内容；空体时 pipeline 从 cause 取私有诊断，不作为公开文案。
			// 网关预算到期（零帧）给错误打标记：pipeline 归类成 timeout（§3.1）。
			// Only a managed WS correction already accounts for prior messages.
			// Check after reading: a 1009 can switch this same body to HTTP.
			if sample.seenData && correction.Available() && !sdkbridge.ManagedWSBody(resp.Body) {
				correction = sdkbridge.InputCorrection{}
			}
			// Only this relay event or an SDK-managed read can establish quota.
			code := upstreamStatusOf(err)
			pressure.carry(ctx, false)
			err = codexHandoffError(ctx, err, wsRejected)
			rb, err := codexAttemptFailure(err, advice, quota)
			return code, rb, false, withCodexCorrection(ctx, delivery, err, advice, correction)
		}
		// 零业务帧交接（spec sse-predelivery-failover §5.2 分支 3）：hold 已把
		// 前导帧全部丢弃、客户端零语义交付（可能只有网关心跳）⇒ 交回 failover
		// 骨架换号，车道**不写任何客户端字节**。已知码（upstreamStatusOf != 0）与
		// 已交付形态不在此列——它们维持既有终态（分支 2/4）。
		// 与 streamExitUncommitted 同款 carry/mark，但**不合并**两条：那条的
		// body 契约（上游原文）与「未提交」语义都不同。
		if exit == streamExitCommitted && (early || !wsRejected && preDelivery()) {
			carryPreDelivery(ctx, out.Committed(), pressure, wsUsageFromTuple(ut), ttft)
			return 0, nil, false, preDeliveryFailure{err: withRetryAdvice(codexHandoffError(ctx, err, wsRejected), advice)}
		}
		var f streamFailure
		var health *AttemptHealthEvent
		redact := quota.RedactBody(err)
		if redact && !confirmed {
			// Keep the transport status, not a borrowed body, hint or cause.
			err, readErr = sdkbridge.NewEnvelopeError(upstreamStatusOf(err), "", errUnsafeResponsesFailure), nil
		}
		if !confirmed || exit == streamExitWriteFailed {
			// A gateway deadline alone can revoke write access, not change an
			// accepted rejection. A real write failure still follows 0b/0c.
			attribution := exit
			if wsRejected && !writeFailed && exit == streamExitWriteFailed && errors.Is(context.Cause(ctx), errGatewayUpstreamTimeout) {
				attribution = streamExitCommitted
			}
			f = streamFailureOf(ctx, attribution, err, upstreamKeyOf(sel))
			if f.ET == domain.ErrAbort {
				// The account action is not the abort cause, including in the warning.
				if wsRejected {
					err = ctx.Err()
					if writeFailed {
						err = out.IOErr()
					}
				}
				p.recordStreamAbort(ctx, reqID, groupID, start, sel, reqModel, plan.logFormat, ut, ttft, commitStateFor(framesSent, writeFailed, clientEnded(exit, f)), err)
				return 0, nil, true, nil
			}
		}
		// Only a direct WS read can lose attribution to an independent stalled
		// write. An accepted HTTP/SSE refusal retains its existing 429 policy.
		if confirmed && (!wsRejected || !writeFailed) {
			f = failureFromStatus(http.StatusTooManyRequests)
			f.Message = err.Error()
		} else if !wsRejected || fatal == nil || writeFailed {
			// Do not send the same credential verdict to ordinary rules, which
			// would target the current account even when K/E fences rejected it.
			health = timeoutHealth(f, framesSent)
		}
		// Quota reporting can consume the remaining budget. Do not even start
		// protocol finalization then; WriteError checks again under the lock.
		if exit == streamExitCommitted && (!wsRejected || ctx.Err() == nil) {
			if redact {
				plan.writeRejection(out, clientStreamError{message: err.Error(), rateLimit: confirmed}, geminiErrorStatus(f), clientTerminalSeen)
			} else if plan.logFormat == domain.FormatOpenAIResponses {
				writeResponsesStreamError(out, err, f.Status, clientTerminalSeen)
			} else if rejection, ok := err.(*codexInputRejection); ok && plan.logFormat == domain.FormatAnthropic {
				plan.writeRejection(out, rejection.clientStreamError, f.Status, clientTerminalSeen)
			} else if wsRejected && plan.logFormat == domain.FormatAnthropic {
				plan.writeRejection(out, clientStreamError{message: streamErrMessage(err)}, f.Status, clientTerminalSeen)
			} else {
				writeConvertedStreamError(out, plan.gw, plan.logFormat, err, f, clientTerminalSeen)
			}
		}
		o := mergeDispatchBase(ctx, codexDispatchBase(sel, reqModel, reqID, start, ut, ttft))
		o.Result = ResultFailed
		o.HTTPStatus = 0
		// 类型层占位编码统一收口（typeLayerTerminalFailure）：Validate 对
		// 「failed + status 0 + terminal」只接受 sent_ambiguous/response_started
		// 且都要求 BusinessFrameSent=true。真实交付事实由
		// commitStateFor 从 out 的写出事实另算，持久化列不读本字段——二者不得
		// 互相喂值（见 helper 注释）。
		o.Commit, o.BusinessFrameSent = typeLayerTerminalFailure()
		o.Terminal = true
		o.localPressure = pressure.reason != "" && f.Status == 0
		emitCodexOutcome(ctx, p, sel, o, health)
		if o.localPressure {
			f.Message = pressure.diagnostic(f.Message)
		}
		l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), plan.logFormat, f.Status, f.ET, ut, start))
		l.TTFTMS = ttft
		l.ErrorMessage = f.message()
		p.finish(ctx, start, sel, withCommit(l, commitStateFor(framesSent, writeFailed, clientEnded(exit, f))))
		// Only this exchange can attest the bounded scalars. A plain HTTP
		// reader can return a previous codexInputRejection verbatim.
		if rejection, ok := readErr.(*codexInputRejection); ok && sample.verifiedReject {
			readErr = &sserelay.PayloadError{Code: rejection.code, Message: rejection.message}
		}
		return f.handled(readErr)
	}
	o := mergeDispatchBase(ctx, codexDispatchBase(sel, reqModel, reqID, start, ut, ttft))
	o.Result = ResultSuccess
	o.HTTPStatus = AttemptStatus(http.StatusOK)
	o.Commit = CommitResponseStarted
	o.BusinessFrameSent = true
	o.Terminal = true
	emitCodexOutcome(ctx, p, sel, o, &AttemptHealthEvent{Kind: rule.KindOK})
	l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), plan.logFormat, http.StatusOK, domain.ErrNone, ut, start))
	l.TTFTMS = ttft
	p.finish(ctx, start, sel, withCommit(l, CommitResponseStarted))
	if check != nil {
		check.Finish(ctx, sample.terminal.completed && sample.canConfirm && out.BusinessFrameSent() && !out.WriteFailed())
	}
	return http.StatusOK, nil, true, nil
}

// --- codex responses 输出渲染 seam ---
//
// codexRespBody 渲染 codex responses 上游**非流式**响应给客户端（Body/LogFormat
// 两方法；流式已改走 sserelay raw relay，不再经此 seam 逐帧重帧）：
//   - 直连 = 合成体原样透传；
//   - 协议转换 = protoconv 反向映射回客户端协议。
//
// core 只拨号/取用量/记 outcome，渲染经此注入——core 体内无任何转换分支。
type codexRespBody interface {
	// Body 写出非流式合成体。仅「转换前置失败」（ConvertResponse 出错、字节未写出）
	// 返回 error（→ 500）；写出阶段错误按现状忽略（响应已定型）。
	Body(raw []byte) (bool, error)
	// LogFormat 日志 Format 口径（直连 = openai-responses；转换 = 客户端协议）。
	LogFormat() domain.RequestFormat
	// Writer 客户端响应写出面（本地拒绝等网关自身错误直接写，不经转换）。
	Writer() http.ResponseWriter
}

// codexDirectOutput 直连非流式渲染：合成体原样透传。
type codexDirectOutput struct{ w http.ResponseWriter }

func (o *codexDirectOutput) Body(raw []byte) (bool, error) {
	o.w.Header().Set("Content-Type", "application/json")
	o.w.WriteHeader(http.StatusOK)
	// 写出阶段错误按现状忽略：WriteHeader(200) 已定型响应，状态码/头不可再改，
	// 无 failover 可分类路径（非流式无「首帧前失败」语义）。与 caller_chat /
	// caller_responses / caller_images 非流式写路径同款（见 codexRespBody.Body 契约）。
	n, err := o.w.Write(raw)
	return n == len(raw) && err == nil, nil
}

func (o *codexDirectOutput) LogFormat() domain.RequestFormat { return domain.FormatOpenAIResponses }

func (o *codexDirectOutput) Writer() http.ResponseWriter { return o.w }

// codexConvertedOutput 协议转换非流式渲染：上游 responses 合成体经 protoconv 反向
// 映射回客户端协议；clientModel 非空 → 回填客户端模型。
type codexConvertedOutput struct {
	ws          sdkbridge.ResponsesWSAttempt
	w           http.ResponseWriter
	dir         domain.ProtocolConvert
	clientModel string
}

func newCodexConvertedOutput(w http.ResponseWriter, dir domain.ProtocolConvert, clientModel string) *codexConvertedOutput {
	return &codexConvertedOutput{w: w, dir: dir, clientModel: clientModel}
}

func (o *codexConvertedOutput) Body(raw []byte) (bool, error) {
	conv, err := protoconv.ConvertResponse(raw, o.dir)
	if err != nil {
		return false, fmt.Errorf("protocol response conversion failed: %w", err)
	}
	if o.clientModel != "" {
		conv = rewriteResponseModelJSON(conv, o.clientModel)
	}
	o.w.Header().Set("Content-Type", "application/json")
	o.w.WriteHeader(http.StatusOK)
	// 写出阶段错误按现状忽略：响应已由 WriteHeader(200) 定型，无恢复路径（转换
	// 前置失败已在入口返回 error → 500，见 codexRespBody.Body 契约）。
	n, err := o.w.Write(conv)
	return n == len(conv) && err == nil, nil
}

func (o *codexConvertedOutput) Writer() http.ResponseWriter { return o.w }

func (o *codexConvertedOutput) LogFormat() domain.RequestFormat {
	c, _ := clientAndTargetOf(o.dir)
	return c
}

// Only the first complete source terminal decides completion. Later frames,
// usage from an unterminated event and a mapper's synthetic EOF cannot revise it.
type codexStreamTerminal struct{ seen, completed bool }

func (t *codexStreamTerminal) observe(info responsesFrameInfo) bool {
	if info.Terminal && !t.seen {
		t.seen, t.completed = true, info.Completed
		return t.completed
	}
	return false
}

// codexStreamPlan 描述 codex responses 流式下行：直连 verbatim 或经协议转换适配
// 后写入 sserelay 统一 relay（完整帧转发/保活/采样）。
type codexStreamPlan struct {
	ws         *sdkbridge.ResponsesWSAttempt // conversion only; stored with the mapper
	conversion *protoconv.StreamMapper       // mapper-owned block state for committed errors
	// mapper sserelay 逐帧转换器；nil = 直连 verbatim（上游原始 SSE 字节含
	// event:/[DONE] 原样透传）。
	mapper func(sserelay.Event) ([]byte, bool)
	// finish 流末按「目标终止帧尚未产生」条件补发（converted 专用；direct = nil）。
	finish func() []byte
	// terminalDone 客户端终态是否已产出（converted 专用 = mapper.Done；direct =
	// nil）。用于（a）错误出口判断「客户端已见终态，不再追加第二条」，（b）尾随
	// 读错时不把已完成的流翻成失败。direct 车道没有 mapper，直接观察帧分类的 info.Terminal。
	terminalDone func() bool
	// holdPrelude 开启 sserelay 的前导帧暂存（spec sse-predelivery-failover §4）：
	// **只有直连 plan**（原样透传 Responses 字节、客户端协议 == 上游协议）置 true；
	// 转换 plan 恒 false（转换帧的下行时机归 mapper/finish，暂存会打乱它们的
	// 收尾顺序）。判据是**plan 身份**而不是 `mapper == nil`：原生 Responses 车道
	// 的 Mapper 可能非 nil（model_rewriter 的客户端模型回填）。
	holdPrelude bool
	// gw 与 mapper/finish 共用同一个 Gemini 客户端写出器，其余协议为 nil。
	gw *geminiFrameWriter
	// logFormat 日志 Format 口径。
	logFormat domain.RequestFormat
}

// codexDirectStreamPlan 直连 verbatim plan：无 mapper/finish（上游原始字节含
// event:/[DONE]），日志口径 openai-responses。Codex 不写续接绑定。
// holdPrelude=true：直连帧就是客户端 wire，首个语义帧之前的前导帧可以整段丢弃
// 换号（spec sse-predelivery-failover §5.2）。
func codexDirectStreamPlan() codexStreamPlan {
	return codexStreamPlan{logFormat: domain.FormatOpenAIResponses, holdPrelude: true}
}

// codexConvertedStreamPlan 协议转换 plan：经 protoconv.StreamMapper 适配
// sserelay seam（源协议 [DONE] 由适配层过滤），流末按目标终止帧条件补发。
// Codex 不写续接绑定。
func codexConvertedStreamPlan(dir domain.ProtocolConvert, clientModel string) codexStreamPlan {
	var a struct {
		convertedStreamMapper
		ws sdkbridge.ResponsesWSAttempt
	}
	a.convertedStreamMapper = convertedStreamMapper{StreamMapper: protoconv.NewStreamMapper(dir), client: dir.Client(), clientModel: clientModel}
	return codexStreamPlan{
		ws:           &a.ws,
		conversion:   a.StreamMapper,
		mapper:       a.mapCodexEvent,
		finish:       a.finish,
		terminalDone: a.Done,
		gw:           a.geminiWriter(),
		logFormat:    a.client,
	}
}

// Abort before writing a projected refusal: close only previously opened blocks,
// never synthesize a success. Gemini owns its own array and error envelope.
func (plan codexStreamPlan) writeRejection(out *sserelay.Output, e clientStreamError, status int, terminalSeen bool) {
	if plan.conversion != nil {
		stops := plan.conversion.AbortOnce()
		if plan.gw != nil {
			geminiWriteStreamError(out, plan.gw, e.message, status)
			return
		}
		if len(stops) != 0 {
			_ = out.WriteError(append(stops, buildErrorFrame(plan.logFormat, e, false)...))
			return
		}
	}
	e.writeFrame(out, plan.logFormat, terminalSeen)
}

// 仅 Codex 过滤源协议的 [DONE]；客户端终态和编码由转换车道统一处理。
func (m *convertedStreamMapper) mapCodexEvent(ev sserelay.Event) ([]byte, bool) {
	if isSourceSSEDone(ev) {
		return nil, true
	}
	return m.mapEvent(ev)
}

// isSourceSSEDone 判定帧是否为源协议 [DONE]（data 载荷命中；event 名无关）。
func isSourceSSEDone(ev sserelay.Event) bool {
	return bytes.Equal(ev.Data, []byte("[DONE]"))
}
