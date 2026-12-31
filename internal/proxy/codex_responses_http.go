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
func (p *Proxy) callCodexResponses(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, body []byte, stream bool, delivery responseDelivery) (int, []byte, bool, error) {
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
// 流式回执互斥。循环采完耗时即去掉这一层，分类和解包只看 err；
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

func (s wsPressure) carry(ctx context.Context) {
	if s.reason != "" {
		if d := dispatchFromContext(ctx); d != nil {
			d.ensureHandoff().pressure = s
		}
	}
}

// Only append to the private diagnostic after rule classification.
func (s wsPressure) diagnostic(msg string) string {
	return domain.TruncateErrMsg(fmt.Sprintf("%s (%s wait_ms=%d)", msg, s.reason, s.wait.Milliseconds()))
}

// Outside REST streams selecting WS, keep the original best-effort policy.
// Use this dispatch's synchronous fallback event, never the sampled WARN.
func codexCapacityRefusal(ctx context.Context, sel *api.Selection, err error, entry sdkbridge.ResponsesEntrypoint) capacitySource {
	if sel.CredentialType.UpstreamFace() != credential.FaceCodexBackend {
		return capacityNone
	}
	var fallback sdkbridge.WSFallbackEvent
	transport := sel.CodexResponsesTransport
	if entry == sdkbridge.WSDial {
		transport = domain.CodexResponsesTransportWS
	} else if transport == domain.CodexResponsesTransportWS {
		if d := dispatchFromContext(ctx); d != nil {
			fallback = d.wsFallback
		}
	}
	deadline, ok := ctx.Deadline()
	if !sdkbridge.ResponsesCapacityRefusal(err, entry, transport, fallback) || ctx.Err() != nil || ok && !time.Now().Before(deadline) {
		return capacityNone
	}
	return capacityLegacy
}

// Read advice and any correction from the direct bridge handoff before
// narrowing an event to its selected diagnostic or exposing an HTTP body.
func codexCallFailure(ctx context.Context, err error) (error, sdkbridge.RetryAdvice, sdkbridge.InputCorrection, sdkbridge.QuotaRejection) {
	if s := sdkbridge.ResponsesWSBackpressure(err); s.Reason != "" {
		wsPressure{s.Reason, s.Wait}.carry(ctx)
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
// sel.Model 等价；短路守卫零分配）→ 适配层 Responses → out.Render 后按准入写出（直连 =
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
		capacity := codexCapacityRefusal(ctx, sel, err, sdkbridge.RESTNonstream)
		err, advice, correction, quota := codexCallFailure(ctx, err)
		code := statusOf(err)
		err = markGatewayBudget(ctx, err)
		if code == http.StatusForbidden {
			err = &codex403Failure{err: err, prep: prep, rowXID: api.SnapshotRowXID(sel),
				entry: sdkbridge.RESTNonstream, transport: transport, facts: prep.Dial403Facts(err, cred)}
		}
		rb, err := codexAttemptFailure(err, advice, quota)
		p.riskHTTPError(ctx, sel.AccountID, reqModel, err, rb)
		return code, rb, false, withCodexRecovery(ctx, responseDelivery{}, err, advice, correction, capacity)
	}
	// Rendering owns no bytes on the wire. The same absolute review cap is
	// checked after the SDK, after rendering (including errors), and at the
	// actual header/body/flush. Once committed, preserve aggregate settlement.
	w := out.Writer()
	var block responseBlock
	var stop deliveryStop
	if check != nil {
		block = responseBlock{ResponseWriter: w, ctx: ctx, deadline: check.Deadline()}
		stop = deliveryStopped(ctx, r.Context(), block.deadline)
	}
	var data []byte
	if stop == deliveryLive {
		data, err = out.Render(raw)
		if check != nil {
			stop = deliveryStopped(ctx, r.Context(), block.deadline)
		}
	}
	if stop == deliveryLive && err != nil {
		// A partial result cannot be replayed, even over HTTP (including fallback).
		forbidden := sdkbridge.ConvertedWSResponse(ctx) || gjson.GetBytes(raw, "status").Str == "incomplete"
		return http.StatusInternalServerError, nil, false, withRetryAdvice(err, sdkbridge.RetryAdvice{Forbidden: forbidden})
	}
	var delivered bool
	if stop == deliveryLive {
		w.Header().Set("Content-Type", "application/json")
		if check == nil {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		} else if block.admit() {
			w.WriteHeader(http.StatusOK)
			_, writeErr := block.Write(data)
			delivered = writeErr == nil
		} else {
			stop = deliveryStopped(ctx, r.Context(), block.deadline)
			if stop == deliveryLive {
				stop = deliveryCanceled // setter failed, not a gateway timeout
			}
		}
	}
	// 合成体顶层 usage：缺失/显式 null → ok=false → 恒 0。
	var it, ot, cr, cc int64
	if t, ok := responsesBodyUsage(raw); ok {
		it, ot, cr, cc = t.it, t.ot, t.cr, t.cc
		// The SDK has closed the aggregate; advance only after admission.
		if stop == deliveryLive {
			sel.HandleOrDetached().StepIdentity()
		}
	}
	// 宿主工具/图片计数（非流式：合成体 output 顶层；同一 imgOn 门）。
	oc := respOutputCountsBody(raw, respImageDetectOn(sel))
	ut := usageTuple{it: it, ot: ot, cr: cr, cc: cc, calls: oc.Img, tools: oc.toolCounts()}
	base := codexDispatchBase(sel, reqModel, reqID, start, ut, nil)
	if stop != deliveryLive {
		facts := responseExitFacts{generated: true, stopped: stop}
		facts.state.GuardUnreturned = block.armed
		return p.finishDeliveryStop(ctx, w, r.Context(), groupID, start, sel, out.LogFormat(), base, ut, facts, false, nil)
	}
	o := mergeDispatchBase(ctx, base)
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
func (p *Proxy) streamCodexResponses(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, cred *domain.AccountCredential, body []byte, delivery responseDelivery) (int, []byte, bool, error) {
	return p.streamCodexResponsesCore(ctx, w, r, reqID, groupID, start, sel, reqModel, cred, body, codexDirectStreamPlan(), delivery)
}

// Relay can stop at its line limit or return ctx.Err() instead of reading the
// SDK cause. A deadline observed after an explicit rejection is not such a stop.
func codexReadAdvice(ctx context.Context, body io.ReadCloser, err error) sdkbridge.RetryAdvice {
	hostReadFailure := errors.Is(err, sserelay.ErrLineTooLong) ||
		err == context.DeadlineExceeded && errors.Is(context.Cause(ctx), errGatewayUpstreamTimeout)
	return sdkbridge.ResponsesReadAdvice(body, err, hostReadFailure)
}

// Both vetoes merge into an owned receipt. Only a capacity target must
// also stop a standalone caller when there is no receipt to deliver.
const (
	vetoTurn uint8 = 1 << iota
	vetoCapacity
)

// Retain only SDK facts on failure, never the relay's pooled event bytes.
type codexStreamSample struct {
	it, ot, cr, cc int64
	ttft           *int64
	counts         respStreamCounts
	opening        responsesOpening
	reviewable     bool  // only while the whole pre-business prefix fits the original hold
	prefixFrames   uint8 // SIWC review counts mapped bytes; backend retry counts source bytes
	prefixBytes    uint32
	inputReject    *sdkbridge.ResponsesRejection // frozen before draining the earlier business segment
	quota          *sdkbridge.QuotaRejection
	generated      bool // complete source answer, including a dropped mapping
	seenData       bool // includes held and mapper-dropped data, even [DONE]
	canOpen        bool // dispatch scope present and first non-comment event still pending
	usageTaken     bool
	terminal       codexStreamTerminal   // first nominated terminal, independent of mapper.Done
	sourceTerminal domain.StreamTerminal // diagnostics also see frames intercepted before nomination
	canConfirm     bool                  // an earlier refusal disarms review, not delivery
	veto           uint8
}

// Count the mapped prefix, not the current queue. Publication never resets
// it, and an early [DONE] consumed a slot even though it is now suppressed.
func (s *codexStreamSample) reviewPrelude(info responsesFrameInfo, state sserelay.FrameState, n int, dropped bool) {
	if !s.reviewable || state.Phase == sserelay.Streaming {
		return
	}
	if info.Content || info.Terminal {
		s.reviewable = false // even a mapper omission cannot erase source evidence
	} else if !state.Comment && !dropped {
		s.reviewable = s.addPrefix(n)
	}
}

func (s *codexStreamSample) addPrefix(n int) bool {
	if !sserelay.FitsPrelude(int(s.prefixFrames), int(s.prefixBytes), n) {
		return false
	}
	s.prefixFrames++
	s.prefixBytes += uint32(n)
	return true
}

// A mapper may consume an entire event without emitting any bytes. Inspect
// candidates before conversion; direct delivery already does so in action.
func (s *codexStreamSample) capacityPrelude(ev sserelay.Event, info responsesFrameInfo, state sserelay.FrameState, direct bool) {
	if state.Residual || state.Pending || state.Comment || s.opening.stage == retryPaired ||
		!info.Protocol && info.prelude != preludeCreated && info.prelude != preludeProgress || !s.addPrefix(len(ev.Raw)) {
		s.opening.stage = openingOff
	} else if !direct {
		s.opening.inspect(ev, info)
	}
}

func codexStreamFace(transport domain.CodexResponsesTransport, typ credential.Type) (face credential.Face, orderedWS bool) {
	face = typ.UpstreamFace()
	return face, face == credential.FaceCodexBackend && transport == domain.CodexResponsesTransportWS
}

// An in-band declaration is a veto only, never the SDK's direct read proof.
func (s *codexStreamSample) vetoCapacityPayload(transport domain.CodexResponsesTransport, typ credential.Type, body io.ReadCloser, data []byte) {
	// Recheck only on failure; capturing another flag grows every stream's callback.
	_, selected := codexStreamFace(transport, typ)
	if selected && sdkbridge.ManagedWSBody(body) && sdkbridge.ResponsesCapacityTarget(data) {
		s.veto |= vetoCapacity
	}
}

func (s *codexStreamSample) vetoTurnPayload(data []byte) {
	if s.veto == 0 && sdkbridge.ResponsesPayloadVeto(errorPayloadSelectors(data)) {
		s.veto |= vetoTurn
	}
}

func (s *codexStreamSample) observeError(ctx context.Context, p *Proxy, accountID int64, model string, backend bool, data []byte) {
	if backend {
		s.vetoTurnPayload(data)
	}
	if p.risk.CanObserve() {
		p.riskHTTPCode(ctx, accountID, model, riskDeclaration(data, riskErrorFrame))
	}
}

// A failed read's transport and callback proofs expire at Close. Keep only
// the selected cause, diagnostics, and the original provider restrictions.
type codexReadEvidence struct {
	responseExitFacts
	readErr, fatal error
	source         responseErrorSource
	advice         sdkbridge.RetryAdvice
	correction     sdkbridge.InputCorrection
	refusal        sdkbridge.QuotaRejection
	pressure       wsPressure
	quotaEvent     bool // a complete SSE declaration, not a failed SDK Read
	retrySource    capacitySource
}

func (s *codexStreamSample) freezeRead(ctx context.Context, resp *http.Response, result sserelay.RelayResult, out *sserelay.Output, delivery responseDelivery, backend, orderedWS bool) codexReadEvidence {
	e := codexReadEvidence{responseExitFacts: directResponseExit(out, result, delivery.scope)}
	if e.err == nil || e.capacity {
		return e // a local pending queue stop is never an SDK pressure or read event
	}
	body := resp.Body
	if s.inputReject != nil && (!e.state.WriteFailed || e.state.WriteDeadlineWon) {
		e.verifiedReject, e.recognized = true, true
		e.err, e.correction = newCodexInputRejection(*s.inputReject), s.inputReject.Correction
	}
	// A heartbeat can mask an already consumed rejection. A writer, an
	// unconsumed suffix or a foreign HTTP reader cannot establish one.
	readRefusal := sdkbridge.IsWSReadRejection(body, result.ReadErr)
	var status int
	if readRefusal {
		if sdkbridge.IsFatal(result.ReadErr) {
			e.fatal = result.ReadErr
		}
		e.refusal = sdkbridge.ResponsesReadRejection(body, result.ReadErr)
		// Unsafe alone vetoes disclosure. A lazy POST may establish a
		// rejection too, but only an actual WS refusal owns the read budget.
		status = statusOf(result.ReadErr)
		e.recognized = e.fatal != nil || e.refusal.QuotaReason != "" || status >= 400 && status < 600
		e.wsRefusal = e.recognized && sdkbridge.ManagedWSBody(body)
		if orderedWS && e.wsRefusal && (status == http.StatusTooManyRequests || e.fatal != nil) {
			// A direct fatal can hide the frame's 429. Resolve the original
			// read before marking it; only the SDK may refine the turn veto.
			d := sdkbridge.ResponsesCapacityRead(body, result.ReadErr)
			switch d.Kind {
			case sdkbridge.CapacityVeto:
				s.veto |= vetoCapacity
			case sdkbridge.CapacityOrdered:
				e.retrySource, e.advice.NotBefore = capacityRead, d.NotBefore
				e.advice.Forbidden = result.ReadMasked || e.state.WriteFailed || e.through || !s.opening.retryPossible() ||
					e.fatal != nil || e.refusal != (sdkbridge.QuotaRejection{}) || s.generated || s.terminal.seen() || s.usageTaken ||
					s.counts.imageCount() != 0 || s.counts.toolCounts().Total() != 0
			}
		}
	}
	if e.retrySource == capacityNone {
		e.advice = codexReadAdvice(ctx, body, e.err)
	}
	if readRefusal {
		e.err = result.ReadErr
		if e.wsRefusal {
			e.gatewayExpired = ctx.Err() != nil && errors.Is(context.Cause(ctx), errGatewayUpstreamTimeout)
		} else if result.ReadMasked && e.refusal.QuotaReason != "" {
			// A displaced lazy POST rejection proves quota and transport
			// status, not eligibility to retry, correct input or wait.
			e.advice = sdkbridge.RetryAdvice{Forbidden: true}
		}
		if r := sdkbridge.ResponsesCallRejection(resp, result.ReadErr); r.Status != 0 {
			e.verifiedReject, e.recognized = true, true
			e.err, e.correction = newCodexInputRejection(r), r.Correction
		} else if e.refusal == (sdkbridge.QuotaRejection{}) {
			e.err = sdkbridge.MarkWSReadError(body, e.err)
			e.source = codexReadSource(e.err)
			e.readErr = e.err
			e.err = codexResponsesError(ctx, e.err, e.source)
			if _, projected := e.err.(*responsesEventFailure); projected {
				e.readErr = e.err
			}
		}
		if e.retrySource == capacityNone && result.Err == context.DeadlineExceeded && status == http.StatusTooManyRequests && e.refusal == (sdkbridge.QuotaRejection{}) {
			// Restore the hint, never a grant to replay the masked failure.
			e.advice.NotBefore = sdkbridge.ResponsesReadAdvice(body, result.ReadErr, true).NotBefore
		}
	} else if s.quota != nil {
		e.refusal = *s.quota
		e.quotaEvent = true
		e.recognized = e.refusal.QuotaReason != ""
	} else if result.ReadErr != nil && !result.ReadMasked && !e.state.WriteFailed {
		var opened, borrowedFatal bool
		e.err, opened = sdkbridge.ResponsesExternalRead(resp, e.err)
		e.err, borrowedFatal = delivery.externalReadCause(e.responseExitFacts)
		if opened && borrowedFatal {
			e.advice = sdkbridge.RetryAdvice{Forbidden: true}
		}
	}
	if e.readErr == nil && e.recognized {
		e.readErr = e.err
	}
	e.quota = e.refusal.QuotaReason != ""
	if e.correction.Available() && s.seenData && !sdkbridge.ManagedWSBody(body) {
		e.correction = sdkbridge.InputCorrection{}
	}
	if pe, ok := e.err.(*sserelay.PayloadError); s.veto != 0 || ok && backend && e.recognized && sdkbridge.ResponsesPayloadVeto(pe.Code, pe.Type) {
		e.advice.Forbidden = true
	}
	if !e.recognized && !e.through && (sdkbridge.IsWSBackpressure(e.err) || errors.Is(e.err, context.DeadlineExceeded) || e.state.WriteFailed) {
		pressure := sdkbridge.ResponsesWSBodyBackpressure(body)
		e.pressure = wsPressure{pressure.Reason, pressure.Wait}
	}
	e.status = upstreamStatusOf(e.err)
	return e
}

func (e *codexReadEvidence) returnFailure(ctx context.Context, delivery responseDelivery, route responseRoute, usage AttemptUsage, ttft *int64, direct bool) (int, []byte, bool, error) {
	if env, ok := e.err.(*sdkbridge.EnvelopeError); ok && env.Status >= 400 && env.Status < 500 {
		if raw, fallback := sdkbridge.ResponsesReadPayload(e.readErr); raw != nil && !fallback {
			if env.Status != http.StatusBadRequest {
				e.source = selectResponseError(raw, "", true)
			}
			e.err = e.source.withDiagnostics(e.err)
		}
	}
	ret := e.receipt(route)
	e.advice.Forbidden = e.advice.Forbidden || ret.evidence.veto
	if e.retrySource == capacityRead {
		// A real refusal survives teardown. Permission to replace it does not
		// survive a committed, expired or otherwise unavailable writer.
		e.advice.Forbidden = e.advice.Forbidden || route != routeUncommitted || e.state.Delivery != sserelay.DeliveryNone ||
			e.state.GuardUnreturned || e.gatewayExpired || e.verifiedReject || e.correction.Available()
	}
	if !direct {
		// Conversions own their existing mapper/terminal and outer proof.
		e.pressure.carry(ctx)
		if !e.recognized {
			e.err = markGatewayBudget(ctx, e.err)
		} else if d := dispatchFromContext(ctx); d != nil && e.status == 0 {
			d.ensureHandoff().recognized = true
		}
		rb, err := codexAttemptFailure(e.err, e.advice, e.refusal)
		return e.status, rb, false, withCodexRecovery(ctx, delivery, err, e.advice, e.correction, e.retrySource)
	}
	ret.writeBlocked = ret.activeWrite() && (e.gatewayExpired || ctx.Err() != nil)
	ret.evidence = retryEvidence(e.advice)
	if e.retrySource == capacityRead {
		deadline, ok := ctx.Deadline()
		ret.evidence.capacity = capacityRead
		ret.evidence.veto = ret.evidence.veto || delivery.scope == nil || delivery.isCommitted() || ctx.Err() != nil || ok && !time.Now().Before(deadline)
	}
	if route == routeUncommitted && !delivery.isCommitted() && !e.gatewayExpired && e.advice == (sdkbridge.RetryAdvice{}) {
		ret.correction = e.correction
	}
	delivery.handoff(ret, e.recognized, e.pressure, usage, ttft)
	if route == routeHeartbeat {
		return 0, nil, false, e.err
	}
	rb, err := codexAttemptFailure(e.err, e.advice, e.refusal)
	return e.status, rb, false, err
}

// A complete SSE quota event remains a 429 even if the budget unblocked
// a heartbeat. An SDK read refusal (WS or lazy POST) reports quota
// independently of that write timeout. Neither overrides a client abort.
func (e *codexReadEvidence) localFailure(exit streamExitKind, err error, key string) (streamFailure, *AttemptHealthEvent) {
	if e.quota && (exit == streamExitCommitted || e.quotaEvent && e.gatewayExpired) {
		f := failureFromStatus(http.StatusTooManyRequests)
		f.Message = err.Error()
		return f, nil
	}
	f := streamFailureAt(exit, e.gatewayExpired && !e.ingressDeadline, err, key)
	if e.fatal != nil {
		// Only the frozen Prepared owns this action, even if its K/E is stale.
		return f, nil
	}
	return f, timeoutHealth(f, e.state.Delivery == sserelay.DeliveryBusiness)
}

const managedWSWriteTimeout = 10 * time.Second

// The first read can still replace a managed WS body with an HTTP fallback.
// Only a direct dispatch can retain the writer after publishing its opening.
func eligibleResponsesOpening(direct bool, face credential.Face, canOpen bool, body io.ReadCloser) bool {
	return direct && canOpen && face == credential.FaceSIWCPlatform && sdkbridge.ManagedWSBody(body)
}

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
func (p *Proxy) streamCodexResponsesCore(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, cred *domain.AccountCredential, body []byte, plan codexStreamPlan, delivery responseDelivery) (int, []byte, bool, error) {
	// Conversions own a local writer but still borrow this dispatch's scope.
	owner := delivery.scope
	if !plan.holdPrelude {
		owner = dispatchFromContext(ctx)
	}
	ctx, cancel := p.streamBudgetCtx(ctx)
	var local dispatchWrite
	write := delivery.beginWrite(&local, cancel)
	if delivery.scope == nil {
		defer local.releaseLocal(ctx)
	}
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
	face, orderedWS := codexStreamFace(transport, sel.CredentialType)
	single := owner != nil && owner.handoff != nil && owner.handoff.singleSubmit
	var resp *http.Response
	var fatalVeto bool
	if orderedWS {
		resp, err = p.codex.StreamBodyCallOrdered(ctx, prep, sel.Egress, call, transport, single, &fatalVeto)
	} else if single {
		resp, err = p.codex.StreamBodyCallOnce(ctx, prep, sel.Egress, call, transport)
	} else {
		resp, err = p.codex.StreamBodyCall(ctx, prep, sel.Egress, call, transport)
	}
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
		// Inspect the original direct result, before event projection or status
		// normalization. In particular a prewarm without Unsent can only veto.
		var capacity capacitySource
		var decision sdkbridge.CapacityDecision
		if fatalVeto {
			decision.Kind = sdkbridge.CapacityVeto
		} else if orderedWS {
			var fallback sdkbridge.WSFallbackEvent
			if owner != nil {
				fallback = owner.wsFallback
			}
			decision = sdkbridge.ResponsesCapacityCall(err, fallback)
		} else {
			capacity = codexCapacityRefusal(ctx, sel, err, sdkbridge.RESTStream)
		}
		err, advice, correction, quota := codexCallFailure(ctx, err)
		code := streamUpstreamStatus(statusOf(err))
		switch decision.Kind {
		case sdkbridge.CapacityVeto:
			advice.Forbidden = true
		case sdkbridge.CapacityOrdered:
			capacity, advice.NotBefore = capacityCall, decision.NotBefore
		case sdkbridge.CapacityUpgrade:
			if single && owner.attempt.Ordinal == 2 {
				capacity, advice.NotBefore = capacityUpgrade, decision.NotBefore
			}
		}
		err = markGatewayBudget(ctx, err)
		if code == http.StatusForbidden {
			err = &codex403Failure{err: err, prep: prep, rowXID: api.SnapshotRowXID(sel),
				entry: sdkbridge.RESTStream, transport: transport, facts: prep.Dial403Facts(err, cred)}
		}
		rb, err := codexAttemptFailure(err, advice, quota)
		p.riskHTTPError(ctx, sel.AccountID, reqModel, err, rb)
		return code, rb, false, withCodexRecovery(ctx, delivery, err, advice, correction, capacity)
	}
	upstream := streamBodyOwner{resp.Body}
	defer upstream.close()
	// SDK StreamBody 仅 200 放行；防御性再校验（上游 2xx-非-200 归一 502）。
	if resp.StatusCode != http.StatusOK {
		return streamUpstreamStatus(resp.StatusCode), readUpstreamBody(resp), false, nil
	}
	opts := sserelay.OutputOptions{Ctx: ctx, Cancel: cancel}
	check := scheduler.QuotaCheckFor(sel)
	if check != nil {
		opts.WriteDeadline = check.Deadline()
	}
	// Inspect the actual stream before the first Read can switch to HTTP.
	managed := sdkbridge.ManagedWSBody(resp.Body)
	if managed {
		opts.WriteTimeout = managedWSWriteTimeout
	}
	out := newClientStreamOutput(w, r, plan.gw, p.cfg.StreamKeepaliveInterval, opts)
	write.out = out
	sample := codexStreamSample{sourceTerminal: domain.StreamTerminalUnseen}
	sample.canConfirm = check != nil
	sample.canOpen = delivery.scope != nil
	// Capture the mapper and its state, not the entire stream plan.
	mapper, conversion := plan.mapper, plan.conversion
	direct := plan.holdPrelude
	counts := &sample.counts
	counts.imgOn = respImageDetectOn(sel)
	if orderedWS && managed && owner != nil && !delivery.isCommitted() {
		sample.opening.stage = retryCreated // recheck actual WS provenance on failure after any lazy fallback
	}
	sample.reviewable = p.siwcEligibility != nil && check == nil && delivery.scope != nil && face == credential.FaceSIWCPlatform
	result := sserelay.RelayWithResult(ctx, w, resp.Body, sserelay.Config{
		Output:   out,
		Terminal: plan.finish,
		ProcessFrame: func(ev sserelay.Event, state sserelay.FrameState) ([]byte, sserelay.FrameAction, error) {
			wasDone := conversion != nil && conversion.Done()
			pending := sample.canConfirm && !sample.terminal.seen()
			info, cancelled := classifyResponsesSource(ev, pending)
			if info.Terminal {
				sample.sourceTerminal = domain.StreamTerminalSeen
				sample.generated = sample.generated || info.usageTerminal()
			}
			// The SSE name can independently declare cancellation, even on a delta.
			if pending && (info.FailureEvent || cancelled || string(ev.Event) == "response.cancelled") {
				sample.canConfirm = false
			}
			if info.FailureEvent {
				sample.vetoCapacityPayload(sel.CodexResponsesTransport, sel.CredentialType, resp.Body, ev.Data)
				// Only a complete event may authorize an input correction. A valid
				// failure JSON at EOF still establishes quota without the blank line.
				if !state.Residual {
					if r := sdkbridge.ResponsesStreamRejection(resp, ev.Event, ev.Data); r.Status != 0 {
						// The SDK has consumed this rejection. A gateway denial of
						// its drain cannot replace it; a physical write failure can.
						sample.inputReject = new(r)
						if err := out.DrainFlush(); err != nil {
							return nil, sserelay.Drop, err
						}
						return nil, sserelay.Drop, errUnsafeResponsesFailure
					}
				}
				if q := sdkbridge.ResponsesStreamQuota(resp, ev.Data); q.QuotaReason != "" || q.Unsafe {
					if sample.terminal.completed() || direct && sample.terminal.seen() || wasDone {
						// Retain source precedence even for a dropped terminal.
						return nil, sserelay.Drop, out.DrainFlush()
					}
					if face == credential.FaceCodexBackend && info.ErrorEvent {
						sample.vetoTurnPayload(ev.Data)
					}
					// WriteError drains prior content after delivery has been frozen.
					sample.quota = &q
					return nil, sserelay.Drop, errUnsafeResponsesFailure
				}
			}
			frame, drop := ev.Raw, false
			if direct {
				if pe := sserelay.AsPayloadError(ev); pe != nil {
					if !info.FailureEvent {
						sample.vetoCapacityPayload(sel.CodexResponsesTransport, sel.CredentialType, resp.Body, ev.Data)
					}
					if len(ev.Data) > 4<<10 { // relay omits selectors on large named errors
						sample.observeError(ctx, p, sel.AccountID, reqModel, face == credential.FaceCodexBackend, ev.Data)
					}
					return nil, sserelay.Drop, &responseFrameFailure{pe, responsePayloadPublic(ev, pe, upstreamKeyOf(sel))}
				}
			}
			if sample.opening.retryPossible() {
				sample.capacityPrelude(ev, info, state, direct)
			}
			if mapper != nil {
				frame, drop = mapper(ev)
			}
			if !sample.seenData && !state.Comment {
				// An event-only or dropped frame consumes the opening opportunity,
				// even when it supplies no data for the input-correction veto.
				if (info.Protocol || info.prelude == preludeCreated) && eligibleResponsesOpening(direct, face, sample.canOpen, resp.Body) {
					sample.opening.stage = openingCreated
				}
				sample.canOpen = false
				sample.seenData = len(ev.Data) != 0
			}
			// Observe the original source after mapping, even for dropped frames.
			if info.ErrorEvent {
				if !direct {
					sample.observeError(ctx, p, sel.AccountID, reqModel, face == credential.FaceCodexBackend, ev.Data)
				} else if p.risk.CanObserve() {
					p.riskHTTPCode(ctx, sel.AccountID, reqModel, riskDeclaration(ev.Data, riskErrorFrame))
				}
			} else if (info.Rejected || info.Terminal && !info.usageTerminal()) && p.risk.CanObserve() {
				// Raw source bytes survive a mapping/drop only for this callback.
				p.riskHTTPCode(ctx, sel.AccountID, reqModel, riskDeclaration(ev.Data, riskTerminalFrame))
			}
			// 宿主工具/图片计数（与 usage 嗅探解耦：每帧都过，计数入口只吃分类）。
			sample.counts.onFrame(info.Kind, ev.Data)
			// 唯一写出前采样 seam（含 drop 帧）：TTFT 仅对**真实 payload** 计时
			// （纯注释、[DONE] 和协议帧不计，response.created 等仍计）。
			if sample.ttft == nil && !info.Protocol {
				if claim := bytes.TrimSpace(ev.Data); len(claim) != 0 && !bytes.Equal(claim, []byte("[DONE]")) {
					ms := time.Since(start).Milliseconds()
					sample.ttft = &ms
				}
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
			action := sserelay.Write
			if direct {
				seen := sample.terminal.seen()
				action = sample.opening.action(ev, info, state, frame, drop, info.Terminal && !seen, seen)
				if action == sserelay.Write {
					return frame, action, nil // no prefix accounting on ordinary deltas
				}
				if action != sserelay.WriteThrough {
					sample.reviewPrelude(info, state, len(frame), drop || frame == nil)
					return frame, action, nil
				}
			} else if mappedTerminal(conversion, wasDone, frame, drop) {
				action = sserelay.WriteThrough
			} else if drop {
				action = sserelay.Drop
			}
			// The first source terminal wins even if dropped. A later target or
			// a synthetic EOF footer cannot confirm that earlier completion.
			if sample.terminal.observe(info) && sample.canConfirm {
				// The fast classifier accepts a type prefix and merges event and
				// data.type for billing. Only validate the winning source terminal.
				data := jsontext.Value(ev.Data)
				name := string(ev.Event)
				sample.canConfirm = action == sserelay.WriteThrough && !info.Incomplete && (name == "" || name == "message" || name == "response.completed") &&
					(info.Kind == respFrameCompleted || info.Kind == respFrameUnparsed) && data.Kind() == '{' && data.IsValid() &&
					sdkbridge.ResponsesStreamCompletion(resp, data)
			}
			return frame, action, nil
		},
	})
	// Both lanes require a flushed terminal, including any array delimiter.
	clientTerminalSeen := result.Through
	read := sample.freezeRead(ctx, resp, result, out, delivery, face == credential.FaceCodexBackend, orderedWS)
	var closeLog truncationDiagnostic
	var reviewSIWC bool
	if direct {
		closeLog = read.normalizeResponseRead()
		// ReadErr proves consumption. The primary error must still reveal an
		// immediate close: a masking ctx.Err cannot, and normalizeResponseRead
		// skips write failures. The SDK can mark even a non-refusal close unsafe.
		reviewSIWC = closeLog.immediate && closeLog.closed.code == 1011 && !closeLog.closed.content &&
			sample.reviewable && !sample.terminal.seen() && !read.recognized && read.advice.Forbidden &&
			(read.state.Delivery != sserelay.DeliveryPrelude || sample.opening.stage == openingBound) &&
			result.ReadErr != nil && sdkbridge.ManagedWSBody(resp.Body) &&
			sdkbridge.ResponsesReadRejection(resp.Body, result.ReadErr) == (sdkbridge.QuotaRejection{}) &&
			sdkbridge.ResponsesWSBodyBackpressure(resp.Body).Reason == ""
	}
	// Finalize the writer before Close only when no eligible tail remains.
	// Leave pooling, cancellation, identity and accounting to their owners.
	denied := read.err != nil && read.stopBeforeClose(ctx, r.Context(), opts.WriteDeadline, sample.generated)
	sealed := denied || clientTerminalSeen || !direct && result.Err == nil
	if opts.WriteTimeout > 0 && !sealed {
		if direct {
			read.sampleEnd(ctx, r.Context())
			early := routeResponsesExit(read.responseExitFacts)
			sealed = read.state.WriteFailed || read.clientEnded || read.gatewayExpired || early == routeUncommitted || early == routeHeartbeat && !read.capacity
		} else {
			sealed = read.state.Delivery == sserelay.DeliveryNone
		}
	}
	if sealed {
		out.Finish()
	}
	source := sampleStreamSource(result, sample.sourceTerminal, resp.Body)
	upstream.close()
	// The pump may retire after queuing the refusal. This final fact vetoes
	// replay only: it must not replace the consumed 429 with local pressure.
	if read.retrySource == capacityRead && sdkbridge.ResponsesWSBodyBackpressure(resp.Body).Reason != "" {
		read.advice.Forbidden = true
	}
	if read.fatal != nil {
		p.codex.FatalPrepared(prep, read.fatal)
	}
	var route responseRoute
	if direct || read.stopped != deliveryLive || read.wsRefusal && read.err != nil || canSettleConvertedTail(read.through, read.err) {
		// A flushed conversion settles locally, with the same precedence for
		// write failure and ingress loss as direct delivery. Never infer a
		// direct truncation from a conversion's clean EOF.
		route = read.finishRead(ctx, r.Context())
	}
	err = read.err
	// 推进/退休（§3.3 顺序契约）：relay 读到终态 → Close（连接同步归还进 idle 表）
	// → Step（退休此刻才看得见那条连接）→ finish。提前 Close / 取消 / 读取失败
	// **不推进不退休**；failover 重试因此不可能"先推进再失败"。
	if err == nil && sample.usageTaken && read.through {
		sel.HandleOrDetached().StepIdentity()
	}
	ttft := sample.ttft
	it, ot, cr, cc := sample.it, sample.ot, sample.cr, sample.cc
	ut := usageTuple{it: it, ot: ot, cr: cr, cc: cc, calls: counts.imageCount(), tools: counts.toolCounts()}
	if err != nil {
		if denied {
			observation := source.freeze(r.Context(), ctx, read.state)
			base := codexDispatchBase(sel, reqModel, reqID, start, ut, ttft)
			return p.finishDeliveryStop(ctx, w, r.Context(), groupID, start, sel, plan.logFormat, base, ut, read.responseExitFacts, delivery.isCommitted(), observation)
		}
		usage := AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CallCount: counts.imageCount()}
		exit := read.localExit()
		if !direct && !read.wsRefusal && read.stopped == deliveryLive {
			exit = classifyStreamExit(ctx, out, err, usage, ttft)
			if exit == streamExitUncommitted {
				route = routeUncommitted
			} else if exit == streamExitWriteFailed {
				read.gatewayExpired = errors.Is(context.Cause(ctx), errGatewayUpstreamTimeout)
				if !read.state.WriteFailed && read.recognized && read.gatewayExpired {
					exit = streamExitCommitted
				}
			}
		} else if !direct && route == routeUncommitted {
			carryStreamUsage(ctx, usage, ttft)
		}
		confirmed, quota, pressure, readErr := read.quota, read.refusal, read.pressure, read.readErr
		if route == routeLocal && confirmed {
			q := &quotaRefusal{reason: quota.QuotaReason, notBefore: quota.RetryNotBefore}
			p.reportQuota(ctx, sel, scheduler.QuotaSource(sel), groupID, q)
			err, readErr = q, nil
			// A local account action still precedes final ingress attribution.
			// A bound quota report belongs to the loop, after this point.
			if read.wsRefusal {
				read.sampleEnd(ctx, r.Context())
				exit = read.localExit()
			}
		}
		// Freeze after the final ingress decision, before any synchronous
		// diagnostics or response write can change the observed contexts.
		observation := source.freeze(r.Context(), ctx, read.state)
		closeLog.debug(p.log)
		if quota == (sdkbridge.QuotaRejection{}) && readErr != nil {
			p.riskHTTPError(ctx, sel.AccountID, reqModel, readErr, nil)
		}
		if route != routeLocal {
			if reviewSIWC && ctx.Err() == nil {
				h := delivery.scope.ensureHandoff()
				h.reviewSIWC = true
				if route == routeBound {
					h.reviewDone = ctx.Done() // other routes seal and cancel before recording
				}
			}
			owner.carryStreamObservation(observation)
			if owner != nil && read.state.GuardUnreturned {
				owner.ensureHandoff().guardUnreturned = true
			}
			code, rb, handled, cause := read.returnFailure(ctx, delivery, route, usage, ttft, direct)
			if direct && owner == nil && (sample.veto&vetoCapacity != 0 || read.retrySource == capacityRead) {
				// No receipt can be delivered. Preserve the stop on the outer
				// error instead; never lend an unowned response a grant.
				cause = withRetryAdvice(cause, sdkbridge.RetryAdvice{Forbidden: true})
			}
			return code, rb, handled, cause
		}
		canWrite := !sealed && exit == streamExitCommitted && !read.gatewayExpired && (!read.wsRefusal || ctx.Err() == nil)
		if !sealed && !canWrite {
			out.Finish()
		}
		framesSent, writeFailed := read.state.Delivery == sserelay.DeliveryBusiness, read.state.WriteFailed
		if exit == streamExitClientCancel {
			// 0a 客户端断开：上游已消费请求（成功），仍须记录用量（成功请求丢日志
			// 防线）；按 abort 收尾不 MarkResult、不投递健康事件。
			// 交付事实快照：本分支不补写 error 帧，仍按统一时点先取事实。
			o := mergeDispatchBase(ctx, codexDispatchBase(sel, reqModel, reqID, start, ut, ttft))
			o.Result = ResultClientCancel
			o.HTTPStatus = 0
			o.Commit = CommitResponseStarted
			o.BusinessFrameSent = true
			o.Terminal = true
			emitCodexOutcome(ctx, p, sel, o, nil)
			l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), plan.logFormat, http.StatusOK, domain.ErrAbort, ut, start))
			l.TTFTMS = ttft
			l.Stream = observation
			p.finish(ctx, start, sel, withCommit(l, commitStateFor(framesSent, writeFailed, true)))
			return 0, nil, true, nil
		}
		redact := quota.RedactBody(err)
		if redact && !confirmed {
			// Keep the transport status, not a borrowed body, hint or cause.
			err, readErr = sdkbridge.NewEnvelopeError(upstreamStatusOf(err), "", errUnsafeResponsesFailure), nil
		}
		f, health := read.localFailure(exit, err, upstreamKeyOf(sel))
		if f.ET == domain.ErrAbort {
			p.recordStreamAbort(ctx, reqID, groupID, start, sel, reqModel, plan.logFormat, ut, ttft, commitStateFor(framesSent, writeFailed, clientEnded(exit, f)), observation)
			return 0, nil, true, nil
		}
		if canWrite {
			if redact {
				e := clientStreamError{message: err.Error(), rateLimit: confirmed}
				if direct {
					read.writeLocalResponsesFrame(out, e, clientTerminalSeen)
				} else {
					plan.writeRejection(out, e, geminiErrorStatus(f), clientTerminalSeen)
				}
			} else if plan.logFormat == domain.FormatOpenAIResponses {
				read.writeResponsesStreamError(out, f.Status, upstreamKeyOf(sel), clientTerminalSeen)
			} else if rejection, ok := err.(*codexInputRejection); ok && plan.logFormat == domain.FormatAnthropic {
				plan.writeRejection(out, rejection.clientStreamError, f.Status, clientTerminalSeen)
			} else if read.wsRefusal && plan.logFormat == domain.FormatAnthropic {
				e := clientStreamError{message: streamErrorText(err, plan.logFormat, upstreamKeyOf(sel))}
				plan.writeRejection(out, e, f.Status, clientTerminalSeen)
			} else {
				writeConvertedStreamError(out, plan.gw, plan.logFormat, err, f, clientTerminalSeen, upstreamKeyOf(sel))
			}
			out.Finish()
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
		hasWSPressure := pressure.reason != "" && f.Status == 0
		o.localPressure = read.capacity || hasWSPressure
		emitCodexOutcome(ctx, p, sel, o, health)
		if hasWSPressure {
			f.Message = pressure.diagnostic(f.Message)
		}
		l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), plan.logFormat, f.Status, f.ET, ut, start))
		l.TTFTMS = ttft
		l.Stream = observation
		l.ErrorMessage = f.message()
		p.finish(ctx, start, sel, withCommit(l, commitStateFor(framesSent, writeFailed, clientEnded(exit, f))))
		// Only this exchange can attest the bounded scalars. A plain HTTP
		// reader can return a previous codexInputRejection verbatim.
		if rejection, ok := readErr.(*codexInputRejection); ok && read.verifiedReject {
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
		check.Finish(ctx, sample.terminal.completed() && sample.canConfirm && read.through && !read.state.WriteFailed)
	}
	return http.StatusOK, nil, true, nil
}

// --- codex responses 输出渲染 seam ---
//
// codexRespBody 渲染 codex responses 上游**非流式**响应给客户端（Render/LogFormat
// 两方法；流式已改走 sserelay raw relay，不再经此 seam 逐帧重帧）：
//   - 直连 = 合成体原样透传；
//   - 协议转换 = protoconv 反向映射回客户端协议。
//
// core 只拨号/取用量/记 outcome，渲染经此注入——core 体内无任何转换分支。
type codexRespBody interface {
	// Render only converts; the caller checks admission before any headers.
	Render(raw []byte) ([]byte, error)
	// LogFormat 日志 Format 口径（直连 = openai-responses；转换 = 客户端协议）。
	LogFormat() domain.RequestFormat
	// Writer 客户端响应写出面（本地拒绝等网关自身错误直接写，不经转换）。
	Writer() http.ResponseWriter
}

// codexDirectOutput 直连非流式渲染：合成体原样透传。
type codexDirectOutput struct{ w http.ResponseWriter }

func (o *codexDirectOutput) Render(raw []byte) ([]byte, error) { return raw, nil }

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

func (o *codexConvertedOutput) Render(raw []byte) ([]byte, error) {
	conv, err := protoconv.ConvertResponse(raw, o.dir)
	if err != nil {
		return nil, fmt.Errorf("protocol response conversion failed: %w", err)
	}
	if o.clientModel != "" {
		conv = rewriteResponseModelJSON(conv, o.clientModel)
	}
	return conv, nil
}

func (o *codexConvertedOutput) Writer() http.ResponseWriter { return o.w }

func (o *codexConvertedOutput) LogFormat() domain.RequestFormat {
	c, _ := clientAndTargetOf(o.dir)
	return c
}

// Only the first complete source terminal decides completion. Later frames,
// usage from an unterminated event and a mapper's synthetic EOF cannot revise it.
type codexStreamTerminal uint8

const (
	codexTerminalUnseen codexStreamTerminal = iota
	codexTerminalOther                      // failed or incomplete
	codexTerminalCompleted
)

func (t codexStreamTerminal) seen() bool      { return t != codexTerminalUnseen }
func (t codexStreamTerminal) completed() bool { return t == codexTerminalCompleted }

func (t *codexStreamTerminal) observe(info responsesFrameInfo) bool {
	if !info.Terminal || t.seen() {
		return false
	}
	if info.Completed {
		*t = codexTerminalCompleted
	} else {
		*t = codexTerminalOther
	}
	return info.Completed
}

// codexStreamPlan 描述 codex responses 流式下行：直连 verbatim 或经协议转换适配
// 后写入 sserelay 统一 relay（完整帧转发/保活/采样）。
type codexStreamPlan struct {
	ws         *sdkbridge.ResponsesWSAttempt // conversion only; stored with the mapper
	conversion *protoconv.StreamMapper       // conversion only; owns Done and AbortOnce
	// mapper sserelay 逐帧转换器；nil = 直连 verbatim（上游原始 SSE 字节含
	// event:/[DONE] 原样透传）。
	mapper func(sserelay.Event) ([]byte, bool)
	// finish 流末按「目标终止帧尚未产生」条件补发（converted 专用；direct = nil）。
	finish func() []byte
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
// holdPrelude=true：直连前导只在未公开时可整段丢弃后重选。已公开不能重选，也不算业务。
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
		ws:         &a.ws,
		conversion: a.StreamMapper,
		mapper:     a.mapCodexEvent,
		finish:     a.finish,
		gw:         a.geminiWriter(),
		logFormat:  a.client,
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

// Codex 始终过滤源协议的 [DONE]；客户端终态和编码由转换车道统一处理。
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
