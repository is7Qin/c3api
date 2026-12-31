// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

// --- codex 独立 relay 变体（codex-oauth/codex-pat 类型 resp-ws 接线） ---
// 独立文件族（用户拍板文件边界：codex 相关处理不散落现有 caller/forward 文件，
// 面现在只经 sdkbridge —— 本包不再 import codex-sdk）。与 aiclient 路径同构的编
// 排（合一骨架 relayWS + 传输适配抽 5 方法传输接口
// wsRelayTransport，见 ws_relay.go）：双向帧中继（客户端帧经 SDK 按 codex
// 形状归一）/ `round.observeWS` 经 `classifyResponsesWSData` 分类，按轮采样用量
// （`round.observeWSTerminal`）/ 关闭分类（round.classifyClose）/ 心跳（30s Ping + 10s
// pong 超时同款）——
// 差异收口在本文件：传输面 = *sdkbridge.Stream（具体薄壳，五方法纯转发，
// SDK 的 *codexsdk.Client 经此壳实现 wsRelayTransport）与每帧判死钩子
// frameHook（见 wsAttempt 调用点）；服务端 Accept 侧 = 既有
// *websocket.Conn 不动。
//
// 凭据只有一条线：快照（sel.Ext → AccountExt）→ AccountCredential 派生直供
// 适配层（不经 credentialFor 单字符串路径——复合凭据
// oauth_token+refresh_token+expires_at+pat+accountID 单字符串契约表达不了）。
// 旧的「类型 → Provider」注册表已删（它只能吐单个字符串，而 codex 没有可读的
// 单令牌数据源）；日后要支持 codex 的 HTTP 面时按 ChannelOf 加分支，别复活
// 恒等层。

// errCodexWSNotIntegrated 501：codex 适配层未装配（SetCodex 未调用——main 装
// 配缺失的显式拒绝，不让凭据缺失路径误报 502/network；与 images 路径同款）。
var errCodexWSNotIntegrated = errors.New("codex responses unavailable (adapter not wired)")

// errCodexExtMissing codex 类型选号命中但账号快照缺 account_ext 行（配置损
// 坏——codex 账号必有 ext 行）。本地配置错误按连接级错误转移（失败文本落盘，
// 耗尽 502 语义）；不上报失效（避免 account 0 无谓上报——同款）。
var errCodexExtMissing = errors.New("codex account missing account_ext snapshot (config error)")

// dialCodexWS 组装一次 codex WS Dial（凭当前请求选中账号 cred）：
//   - 凭据线：sel.Ext 快照 → AccountCredential 派生（relay 线；热路径零 DB）
//   - 端点、帧整形和握手头由 SDK 按 profile 选择，不透传客户端头（spec §12）
//   - 会话路径经 WithConversation 由会话簿逐帧合成身份；槽位路径传入
//     sel.HandleOrDetached().Thread()，由 sdkbridge 按首帧组装身份（WithFirstFrame）
//   - 只有 relayWS 主动发送心跳（每 30s Ping，等待 Pong 最多 10s）
//   - WS 读帧空闲上限由 SDK 默认值负责（300s = 上游 DEFAULT_STREAM_IDLE_TIMEOUT_MS；
//     只计"一次取帧等待里没有任何可交付帧"，Ping/Pong 不续命）。本车道不设、也不许
//     用 WithTimeout 替代——那是整段请求上限，会切断长流。代价要记住：上游 relay 走
//     pull，轮与轮之间静默超过预算时 SDK 会关掉整条会话（不可复用、不重试），客户端
//     收到 1011；这是对齐真实客户端的取舍（见 SDK TRANSPORT.md）
//
// 返回本次连接的**来源凭据句柄**（prep）：判死帧的事件回流必须带这个版本
// （`FatalPrepared`），不能按 accountID 重新取"此刻的条目"——那会毒化管理面
// 刚换上的新凭据 Auth。
//
// 错误经适配层翻译（DialError → 信封 + Refreshed；裸 fatal → 统一回调上报）。
func (p *Proxy) dialCodexWS(r *http.Request, sel *api.Selection, frame []byte, retryDeadline *time.Time) (*sdkbridge.Stream, sdkbridge.Prepared, sdkbridge.Dial403Facts, capacitySource, error) {
	var facts sdkbridge.Dial403Facts
	if p.codex == nil {
		return nil, sdkbridge.Prepared{}, facts, capacityNone, errCodexWSNotIntegrated
	}
	if sel.Ext == nil {
		return nil, sdkbridge.Prepared{}, facts, capacityNone, errCodexExtMissing
	}
	cred := sel.HandleOrDetached().Credential()
	// 只取条目句柄，不经 codexRequestPrep（§5.3）：WS 的身份与首帧绑定，下面按
	// frame 组装。
	prep, err := p.codex.Prepare(&cred)
	if err != nil {
		return nil, sdkbridge.Prepared{}, facts, capacityNone, err
	}
	// 身份判定和首次 Send 必须使用同一份首帧（已按本次 sel 改写模型）。
	call := sdkbridge.CallRequest{Thread: sel.HandleOrDetached().Thread(), Frame: frame}
	if req, ok := p.bookRequest(r.Context(), sel, prep); ok {
		call.Book = p.conversations.Call(req, frame)
	}
	// 拨号超时上限同款（黑洞上游不回 101）：超时 → SDK dialStatus(nil)=0 →
	// DialError{StatusCode:0} → handleCodexDialError 既有 default 分支连接级
	// 转移（零新分支；wrapped ctx 取消不向上传播，不落 499）。
	ctx, cancel := wsDialContext(r.Context(), retryDeadline)
	defer cancel()
	stream, err := p.codex.DialCall(ctx, prep, sel.Egress, call)
	// DialCall 将升级拒绝直接包装成信封。只在原租约仍有效时冻结 403 比对结果。
	if env, ok := err.(*sdkbridge.EnvelopeError); ok && env.Status == http.StatusForbidden {
		facts = prep.Dial403Facts(err, &cred)
	}
	var capacity capacitySource
	if err != nil {
		capacity = codexCapacityRefusal(ctx, sel, err, sdkbridge.WSDial)
	}
	return stream, prep, facts, capacity, markGatewayBudget(ctx, err)
}

// handleCodexDialError codex WS 拨号失败分类与收尾（返回
// stop=true 请求已终止，false = 原码和原因链交回 failover 循环分类）：
//   - SDK 本地拒绝（ErrInvalidRequestBody）→ 400 错误帧收尾（不分类不转移）
//   - 适配层未装配 → 501 语义本地拒绝（释放槽 + recordRejected + 错误帧）
//   - 裸 fatal（Dial 401 轮转路径 refresh 失败 / 账号停用 / 工作区停用）：
//     适配层已统一回调上报（failed_at + 快照摘除）。**账号级终止 ≠ 请求级
//     拒绝**——零业务字节 ⇒ 这条请求换个账号还能成，所以这里不写客户端、
//     不自行收尾，把分类交回循环（account-fatal 分支落这一跳的账，typed
//     retry matrix 决定换不换；hard continuation 仍不换）
//   - 信封 4xx（升级拒绝）→ 不转移，只写规则或固定文案，拨号原因只作诊断；
//     Refreshed=true（已轮转重连一次仍失败）→ 4xx 分支天然不再触达同账号，
//     网关避免双份刷新
//   - 信封 429 → Kind429 转移；信封 5xx / 裸 RefreshError / 网络（code 0）
//     → RuleKindOf(code) 转移（正常 failover）
func (p *Proxy) handleCodexDialError(r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, client *websocket.Conn, dialErr error) (stop bool, code int, callErr error) {
	// SDK 本地拒绝（§5.4）：首帧不能整形，Dial 未拨号即返回；经 translateDialError
	// 包装后仍按 errors.Is 识别。客户端错误——错误帧 + 400 记录，不分类不转移。
	if isCodexInvalidBody(dialErr) {
		p.rejectCodexWSInvalidBody(r, reqID, groupID, start, sel, reqModel, client, dialErr)
		return true, 0, nil
	}
	if errors.Is(dialErr, errCodexWSNotIntegrated) {
		sel.HandleOrDetached().Release()
		p.recordRejected(r.Context(), reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatOpenAIResponsesWS, http.StatusNotImplemented, domain.ErrBilling, 0, usageTuple{}, start, errCodexWSNotIntegrated.Error())
		wsWriteError(client, errCodexWSNotIntegrated.Error(), pendingWSRead(r.Context()) != nil)
		return true, 0, nil
	}
	code = statusOf(dialErr)
	if sdkbridge.IsFatal(dialErr) {
		return false, code, dialErr
	}
	// Keep the actual upgrade status for replay eligibility, even on 426.
	rejection := sdkbridge.ResponsesRejectionOf(dialErr)
	if safe := responsesRejectionError(rejection); safe != nil {
		if r.Context().Err() != nil {
			return false, 0, p.canceledCodexCall(r.Context(), sel, groupID, rejection)
		}
		if safe != errUnsafeResponsesFailure {
			return false, code, safe
		}
		dialErr = safe
	}
	if code < 400 || code >= 500 || code == http.StatusTooManyRequests {
		return false, code, dialErr
	}
	// 原生拨号没有可透传的上游文案。观测归 owner，冷却仍由 Classify→MarkResult 负责。
	em := domain.TruncateErrMsg(dialErr.Error())
	base := mergeDispatchBase(r.Context(), wsDispatchedBase(sel, reqModel, start))
	out := wsOutcomeForUpstreamStatus(base, code, usageTuple{}, nil)
	p.observeDispatchOutcome(r.Context(), out, nil)
	l := logWithCtx(r.Context(), p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), sel.Format, code, domain.Err4xx, usageTuple{}, start))
	l.ErrorMessage = optionalMessage(em)
	p.finish(r.Context(), start, sel, l)
	then, punish, _ := p.sched.Classify(rule.Event{AccountID: sel.AccountID, Kind: rule.Kind4xx, HTTPStatus: &code, Model: sel.Model, ErrorMessage: em})
	if punish {
		p.sched.MarkResult(sel.AccountID, rule.Kind4xx, nil, code, em, sel.Model)
	}
	msg, _ := rule.UnifiedMessage(then, "")
	wsWriteError(client, emOr(msg, "upstream rejected request"), pendingWSRead(r.Context()) != nil)
	return true, 0, nil
}

// sniffCodexWSDeath 上游帧判死嗅探（每帧一次）。
//
// **网关不持有任何码集副本**：判据（鉴权码 token_invalidated / token_revoked、
// 账号码 deactivated_workspace、字段路径、大小写纪律）全部在 SDK 的
// sdkbridge.ClassifyFatal（内部即 SDK 的 ClassifyFatalUpstream）——扩码只改 SDK，五个承载面
// 自动同步。本地只留一层零分配预筛：没有 `"error"` 的帧（绝大多数内容帧）直接
// 返回，连跨包调用都不发生。
//
// 两种承载都认（同一事实，不同外壳），所以预筛只看 `"error"` 不看 `"type"`：
//
//	WS 错误事件帧  {"type":"error","status":402,"error":{"code":"..."}}
//	错误信封体     {"error":{"code":"..."},"status":402}
func sniffCodexWSDeath(f []byte) error {
	if !bytes.Contains(f, []byte(`"error"`)) {
		return nil
	}
	return sdkbridge.ClassifyFatal(f)
}

// bufferedTransport 单帧回放：给"首帧判死预读"用。
//
// 预读必须能反悔——绝大多数上游的第一帧是正常的 response.created，读出来判一下
// 没事就得原样交回 relay 转发。只缓冲一帧（错误事件帧/created 都是小帧），不改变
// 任何既有顺序与所有权。
type bufferedTransport struct {
	wsRelayTransport
	typ        websocket.MessageType
	pending    []byte
	hasPending bool
}

func (t *bufferedTransport) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	if t.hasPending {
		t.hasPending = false
		return t.typ, t.pending, nil
	}
	return t.wsRelayTransport.Read(ctx)
}

// peekFirstFrame 预读上游第一帧：账号级终止 ⇒ 返回该致命错误（不缓冲）；
// 其余 ⇒ 缓冲原样回放，返回 nil。读失败原样返回（交给调用方按零状态归类）。
//
// 为什么必须在 relay 之前预读：判死帧一旦写给客户端，这条请求就换了号也换不
// ——客户端已经看到这一段响应。零交付是"换号重试"的硬前提。
func (t *bufferedTransport) peekFirstFrame(ctx context.Context) (error, error) {
	typ, f, err := t.wsRelayTransport.Read(ctx)
	if err != nil {
		return nil, err
	}
	if fatal := sniffCodexWSDeath(f); fatal != nil {
		return fatal, nil
	}
	t.typ, t.pending, t.hasPending = typ, f, true
	return nil, nil
}
