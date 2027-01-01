// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/tidwall/sjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/logx"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// --- resp-ws relay 合一骨架（relayWS：双传输面共用的并发状态机，传输差异抽
// 到 5 方法 wsRelayTransport 接口 + 两个可选 hook（clientFrameHook/frameHook）） ---
// 双传输面差异只在传输层（上游具体类型/typ 语义/每帧判死钩子），状态机段（首帧
// 改写 → 三向 goroutine relay → 分类 → 关闭传播 → 记录）逐字同款——骨架只合一
// 逐字同款段，差异收口在 wsRelayTransport 5 方法 + 两个可选 hook（客户端帧变换
// clientFrameHook / 上游帧观测 frameHook）。

// wsRelayTransport 双向 relay 传输面抽象（传输接口，5 方法）：
// 语义与各实现逐方法对应；codex 实现（SDK 具体类型）对 typ 恒 MessageText
// （responses WS 协议全 text 帧——既有降级语义）。
// 方法签名即 relayWS 骨架调用点逐一对位；热路径每帧零新增分配（无参数装箱、
// 无回调注册——frameHook 只是可选函数指针）。
type wsRelayTransport interface {
	Write(ctx context.Context, typ websocket.MessageType, frame []byte) error // 客户端 → 上游
	Read(ctx context.Context) (websocket.MessageType, []byte, error)          // 上游 → 客户端
	Ping(ctx context.Context) error
	Close(code websocket.StatusCode, reason string) error
	CloseNow()
}

// relayWS 合一骨架：首帧由调用方预处理（模型改写见 wsFirstFrameForSel——
// ModelMapping 语义，与 setModel 同构；非 Codex 另有 stripTier / request_patch
// bodyPatch）后原样转发 → 转发首帧 → 双向事件帧 1:1 relay（流式中间帧零解析
// 零拷贝直转）→ 关闭/错误传播 → usage 记录。返回 (handled, fwErr)：handled =
// 请求已处理完毕（成功/客户端断开/流中止已记录）；false = 静态车道首帧写失败，
// fwErr 保留原始错误链。此时不确定上游是否收到，调用方否决重放；已建立的中继不迁移。
//
// 两个可选 hook（均 nil = 零开销快路径——指针比较，无参数装箱）：
//   - clientFrameHook：客户端→上游方向，**client.Read 成功后、up.Write 之前**调用；
//     返回 nil = 原样转发（帧字节不变、不复制）；非 nil = 用返回值写出。静态 key
//     车道的 request_patch 帧 hook 即挂此处（仅 response.create 帧 body patch，
//     spec §7.2；response.cancel 等控制帧原样）。codex/BPS 车道显式 nil。
//   - frameHook：上游→客户端方向，**读帧成功后、round.observeWS 按轮采样
//     与 client.Write 之前调用**。Codex 判死帧先经 FatalPrepared 上报，不受下行写失败影响。
func (p *Proxy) relayWS(client *websocket.Conn, up wsRelayTransport, clientFrameHook func([]byte) []byte, frameHook func([]byte), r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, firstTyp websocket.MessageType, first []byte) (handled bool, fwErr error) {
	// first == nil：首个客户端帧**已由调用方转发**（codex 分支的"首帧判死预读"
	// 需要先转发再预读——上游只有收到 create 才会回第一帧；见 wsAttempt）。
	if first != nil {
		if err := relayWSFirstFrame(up, r, firstTyp, first); err != nil {
			return false, err
		}
	}

	// --- 双向 relay：三个方向各自 goroutine，首退者触发取消 ---
	// 每个 goroutine 退出时把"本侧真实错误"记录到共享变量（仅当退出非取消
	// 副作用——relayCtx 存活 = 本退出是首因；首因到达 endCh → 编排取消全侧
	// → 等上游读者与心跳退出 → endMu 快照分类 → 关闭传播解除 client-loop
	// 的阻塞 Read → 等全部退出。
	//
	// 上游关闭帧与客户端活跃写帧并发竞态：上游侧
	// 错误槽 upErr 有两个并发写者——up-loop 的关闭帧（CloseError）与
	// client-loop 的写失败（net.ErrClosed，库在解码关闭帧后 c.close() 所致）
	// ——首写生效下 net.ErrClosed 可能先被记录 → 健康上游误判连接级错误
	// 冷却。修复：关闭帧记录到独立槽 upClose（仅 up-loop 写入、无取消守卫
	// ——真实帧永不丢），分类时正常关闭帧优先于一切；写失败只归因网络错误
	// 槽（无关闭帧时才判错）。upLoopDone/hbDone 保证 upClose/pingErr 先于
	// 分类读取可见（记录 happens-before 退出 happens-before close(done)）；
	// 分类读取在 endMu 下快照——client-loop 唯一可能晚于快照的写者（其 Read
	// 由分类关闭帧解除），写与快照读取同锁互斥，无数据竞争；relayCancel 先
	// 行使这类迟到写全部落入取消守卫（合成取消错误不改判）。
	//
	// 关键细节：客户端循环的阻塞 Read 用 r.Context()（非 relayCtx）——库对
	// 取消中的阻塞 Read 会直接拆连接（客户端拿不到正常关闭帧）；客户端循环
	// 的退出由编排的分类关闭帧（Close 握手）自然解除：对端回关闭帧 → Read
	// 返回关闭错误 → 退出。取消仅用于上游侧（上游已结束/失联，直拆无害）；
	// contFail 收尾无正常关闭帧可等，改写错误帧后 CloseNow 直拆解除。
	// implicit 响应身份：非空时重写上游→客户端 text 帧的模型字段（显式/无映射保持直通零扫描）
	respModel := sel.ClientResponseModel(reqModel)
	// 硬续接（WS create 面）：store 装配且非 codex 传输时，每个 response id
	// 在 Redis ACK 前不得转发客户端（ACK-before-visible）；codex/未装配 =
	// 零变化零开销。Codex 不绑定续接：contTag 为空使下方两处 contBind
	// （W6 首个 id、W7 后续新 id）对 Codex 不可达。
	contTag := ""
	if p.cont != nil && credential.ChannelOf(sel.CredentialType) == credential.ChannelStaticKey {
		contTag = contProtocolWS
	}
	var (
		contAcked   bool
		contPending []wsContFrame
		contFail    *formatError
	)
	relayCtx, relayCancel := context.WithCancel(r.Context())
	defer relayCancel()
	endCh := make(chan struct{}, 3)
	var (
		wg                        sync.WaitGroup
		upClose                   *websocket.CloseError // 上游关闭帧（分类最高权威，仅 up-loop 写入）
		upErr, clientErr, pingErr error
	)
	// cur 当前轮（§6.1 轮状态机，spec-commit-state-and-round-billing §6）。多轮
	// 车道 = 一条入站 WS 长连接上的第 index 轮；轮 1 起点 = 连接开始时刻。
	//
	// 写者纪律：只有 up-loop 写轮字段（终态帧 → 完成 → 当场结算 → 翻轮），编排在
	// `<-upLoopDone` 之后读快照（close 建 happens-before）——与旧 businessN/
	// roundCompleted 同款，故 billingSettled 用普通 bool（无跨 goroutine 结算者）。
	cur := newRound(reqID, start)
	cur.ws.origin = scheduler.QuotaSource(sel)
	creates := cur.ws.creates // 只有这份连接级证据与写者共享；轮快照回退不改它。
	creates.accountID = sel.AccountID
	endMu := &creates.mu
	// 图片检测门是**连接级**不变量（R5.2）：赋值一次，roll 只 reset 计数不清它。
	cur.counts.imgOn = respImageDetectOn(sel)
	// setErr 记录单侧退出错误（首写生效；取消副作用不记录）。dst 指针即
	// 变量地址，单 goroutine 之外只有并发写 upErr 的可能——同语义（上游侧），
	// 首写即可。
	setErr := func(dst *error, err error) {
		if err == nil || relayCtx.Err() != nil {
			return
		}
		endMu.Lock()
		if *dst == nil {
			*dst = err
		}
		endMu.Unlock()
	}
	// recordClose 记录上游关闭帧（仅 CloseError，仅上游读循环写入）。关闭帧优先级最高，
	// 不设取消守卫，确保真实关闭帧不被并发写失败覆盖。
	recordClose := func(ce websocket.CloseError) {
		endMu.Lock()
		if upClose == nil {
			upClose = &ce
		}
		endMu.Unlock()
	}
	exit := func() { // 首退触发：通知编排取消对侧
		select {
		case endCh <- struct{}{}:
		default:
		}
		relayCancel()
	}
	// relayRecover 三 goroutine 的 panic 收尾（崩溃面：任一 goroutine panic
	// 未 recover → 杀整个进程）。记录**先于 exit()**（与 setErr→exit 正常路径
	// 同序，spec 变更 2"错误槽 setErr + 取消对侧"）：编排在 <-upLoopDone 后读
	// 槽——up-loop 的退出由本 goroutine exit 的取消触发（relayCtx 取消链：
	// 记录 → exit → 取消 → up-loop 读返回 → close(upLoopDone) → 编排读取），
	// 记录须 happens-before 取消，否则 client-loop/heartbeat 的槽写入与编排
	// 读取无同步边（数据竞争）。记录不走 setErr——其 relayCtx 守卫在取消后
	// 吞掉记录；且 panic 若恰在 setErr/recordClose 临界区内（理论情形——临界
	// 区无用户代码，仅指针写），recover 后再取 endMu 即重入死锁，故直接 endMu
	// 首写（首写生效，与 setErr 同语义）。defer 注册序（LIFO）：本函数最后
	// 注册、最先执行——记录 happens-before 后续的 close(upLoopDone)/wg.Done。
	relayRecover := func(who string, dst *error) {
		if rec := recover(); rec != nil {
			err := fmt.Errorf("ws relay panic: %v", rec)
			endMu.Lock()
			if *dst == nil {
				*dst = err
			}
			endMu.Unlock()
			p.log.Error("ws relay panic",
				logx.String("request_id", reqID),
				logx.Int64("account_id", sel.AccountID),
				logx.String("goroutine", who),
				logx.Any("panic", rec),
			)
			exit()
		}
	}

	wg.Go(func() { // 客户端 → 上游（客户端帧中继；codex 面由传输适配层按 codex 形状归一；写失败 = 上游侧问题）
		defer relayRecover("client-loop", &upErr) // panic 按身份入槽：本 goroutine 故障归上游侧
		siwc := sel.CredentialType.UpstreamFace() == credential.FaceSIWCPlatform
		channel := credential.ChannelOf(sel.CredentialType)
		// 已停泊的连接先接管已有的 Reader；其余消息同步取头再读载荷。
		pending := pendingWSRead(r.Context())
		for {
			msg := pending
			if msg == nil {
				msg = &wsAdmissionRead{client: client}
				msg.header(r.Context(), p)
			} else {
				pending = nil
			}
			typ, f, err := msg.read()
			started := msg.started
			if err != nil {
				setErr(&clientErr, err)
				exit()
				return
			}
			if e := p.checkWSFollowup(relayCtx, f, sel.CredentialType, r.Header); e != nil {
				_ = writeWSLocalError(relayCtx, client, e.status, e.msg)
				continue // local refusal: no upstream write, round or health event
			}
			// 客户端帧 hook（request_patch，静态 key 面）：Write 之前调用，nil 返回
			// = 原样转发（控制帧字节不变）；只在命中 response.create 且配置存在时
			// 改写。codex/BPS 车道传 nil（快路径零开销）。
			if clientFrameHook != nil {
				if patched := clientFrameHook(f); patched != nil {
					f = patched
				}
			}
			var create bool
			if siwc {
				var msg string
				create, msg = siwcClientCreate(f, reqModel)
				if msg != "" {
					convLocalRejects.Add(1)
					_ = writeCodexInvalidBodyFrameMessage(relayCtx, client, msg)
					continue
				}
				if create {
					f = wsFirstFrameForSel(f, sel, reqModel)
				}
			} else if channel == credential.ChannelCodex {
				// OAuth/PAT can shape anything but an interrupt into a create.
				// Only a possible exemption needs the full uniqueness check.
				const interrupt = "response.interrupt"
				create = !modelStringEquals(wsClientType(f), interrupt) || !wsUniqueControl(f, interrupt)
			}
			// BPS can reuse its Session for any data message. Check before
			// classifying, so a closed lease admits only an unambiguous cancel.
			var origin *scheduler.QuotaOrigin
			allowed := true
			if create || channel == credential.ChannelBPS {
				origin, allowed = p.sched.AdmitNextRound(sel)
			}
			if allowed && channel != credential.ChannelCodex {
				clientType := wsClientType(f)
				create = modelStringEquals(clientType, "response.create")
				// A later BPS selector can turn an apparent control into an unticketed create.
				if !create && channel == credential.ChannelBPS && clientType != nil &&
					scanUniqueTopLevelKeys(f, []string{"type"}, nil) != "" {
					_ = writeWSLocalErrorFrame(relayCtx, client, http.StatusBadRequest, nil)
					continue
				}
			} else if channel == credential.ChannelBPS {
				allowed = wsUniqueControl(f, "response.cancel")
			}
			if !allowed {
				// Only Codex can already own a pending terminal refusal.
				if channel == credential.ChannelCodex {
					endMu.Lock()
					stopping := creates.refusal != nil
					endMu.Unlock()
					if stopping {
						continue
					}
				}
				_ = client.Write(relayCtx, websocket.MessageText, wsErrorFrame(selectErrorMessage(api.ErrNoAvailable)))
				continue
			}
			if create {
				err = creates.write(relayCtx, up, typ, f, started, origin)
			} else {
				err = up.Write(relayCtx, typ, f)
			}
			if err != nil {
				// SDK 本地拒绝（§5.4，仅 Codex 传输会返回）：该帧未出网，连接完好——
				// 回客户端一帧错误、丢弃该帧、会话继续；不写错误槽、不改结束分类。
				if isCodexInvalidBody(err) {
					convLocalRejects.Add(1)
					_ = writeCodexInvalidBodyFrame(relayCtx, client, codexRejectDetail(err))
					continue
				}
				if channel == credential.ChannelBPS && isBPSLocalReject(err) {
					_ = writeBPSInvalidBodyFrame(relayCtx, client, err)
					continue
				}
				setErr(&upErr, err)
				exit()
				return
			}
		}
	})

	upLoopDone := make(chan struct{})
	// downstreamWriteFailed 是真实下行写失败事实（client.Write 返回错误）：
	// commitStateFor 的 writeFailed 入参。只在 up-loop 与主 goroutine 的收尾 flushing
	// 写，读取前分别由 upLoopDone/wg 建立 happens-before。
	var downstreamWriteFailed bool
	wg.Go(func() { // 上游 → 客户端（round.observeWS 分类并按轮采样）
		defer close(upLoopDone)                   // 编排等本读者退出后再分类，保证记录可见性
		defer relayRecover("up-loop", &clientErr) // panic 按身份入槽：本 goroutine 故障归客户端侧
		resolveRaced := func(sent bool) {
			before := cur.ws.raced.before.index
			cur.resolveRaced(p, relayCtx, sel, reqModel, groupID, sent)
			if cur.index == before {
				// Withdrawal restored the checkpoint. Keep the wire bytes, not
				// the provisional round's claim on any later release or discard.
				for i, pf := range contPending {
					contPending[i] = wsContFrame{typ: pf.typ, frame: pf.frame}
				}
			}
		}
		defer func() {
			if early := cur.ws.raced; early != nil {
				relayCancel()
				resolveRaced(<-early.verdict) // 写者已取消，只等该次写的最终结果。
			}
		}()
		// The absolute opening budget extends through delivery of round one,
		// never through the lifetime of a healthy connection.
		review := scheduler.QuotaCheckFor(sel)
		var reviewTimer *time.Timer
		if review != nil {
			reviewTimer = time.AfterFunc(time.Until(review.Deadline()), func() {
				setErr(&upErr, errGatewayUpstreamTimeout)
				exit()
			})
			defer reviewTimer.Stop()
		}
		var withheld bool
		var contLastID wsResponseID
		var contPendingN int
		for {
			// ACK 前读上限：停滞上游不得无限扣住未绑定帧（无 ACKed 绑定时
			// 生效；ACK 后恢复无总体流超时的既有设计）。
			readCtx := relayCtx
			var readCancel context.CancelFunc
			if contTag != "" && !contAcked {
				readCtx, readCancel = context.WithTimeout(relayCtx, contWSAckTimeout)
			}
			var typ websocket.MessageType
			var f []byte
			var err error
			early := cur.ws.raced
			if early != nil && (early.before.state == RoundOpen || early.advanced != nil || cur.pendingWSTerminal()) {
				// 终态或替换活动轮的 created 抢在写结果前：等写会挡关闭帧，等读会
				// 推迟结算。单个临时读者按需读一帧，不预取；写结果一到即退。
				if early.read == nil {
					early.read = make(chan context.Context)
					early.reply = make(chan wsReadResult, 1)
					wg.Go(func() {
						defer close(early.reply)
						defer relayRecover("up-loop", &clientErr)
						for ctx := range early.read {
							kind, data, readErr := up.Read(ctx)
							early.reply <- wsReadResult{kind, data, readErr}
						}
					})
				}
				early.read <- readCtx
				var read wsReadResult
				var ok bool
				select {
				case sent := <-early.verdict:
					resolveRaced(sent)
					if creates.refusal != nil {
						relayCancel() // unblock the outstanding Read
					}
					read, ok = <-early.reply
				case read, ok = <-early.reply:
				}
				typ, f, err = read.typ, read.f, read.err
				if !ok {
					err = context.Canceled // Read panic，已由 relayRecover 记槽。
				}
			} else {
				typ, f, err = up.Read(readCtx)
			}
			if cur.ws.raced != nil {
				// 下一次真实写出/回复前，前一写者已发布结果，须先解开归属。
				select {
				case sent := <-early.verdict:
					resolveRaced(sent)
				default:
				}
			}
			if readCancel != nil {
				readCancel()
			}
			if early != nil && creates.refusal != nil {
				exit()
				return
			}
			if err != nil {
				// 读失败分类：关闭帧进独立槽优先级最高，其余网络错误进 upErr，槽位分离避免覆盖
				if ce, ok := errors.AsType[websocket.CloseError](err); ok {
					if withheld {
						ce.Reason = "" // a withheld declaration can be repeated on close
					}
					recordClose(ce)
				} else {
					setErr(&upErr, err)
					if contTag != "" && !contAcked && relayCtx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
						// ACK 期限到：id 帧未现，缓冲帧弃置 fail-closed
						cur.discardWSPrefix(contPending, outputCounts{})
						contFail = errContUnavailable
					}
				}
				exit()
				return
			}
			if frameHook != nil {
				frameHook(f)
			}
			// 成功终态按观测结算；静态续接的失败须先确认本轮暂存帧的交付。
			var ack *wsContObservation
			if contTag != "" {
				ack = &wsContObservation{}
			}
			decision := cur.observeWS(p, relayCtx, sel, reqModel, groupID, f, ack)
			switch decision.action {
			case wsDrop:
				withheld = true
				continue
			case wsReject:
				exit()
				return
			}
			business := decision.business
			if business {
				cur.noteFirstBusinessFrame()
			}
			out := f
			if typ == websocket.MessageText && respModel != "" {
				out = rewriteResponseModelJSON(f, respModel)
			}
			// 硬续接闸门（仅 responses 非 codex 传输）：id 帧在 Redis ACK 前
			// 不得达客户端；ACK 后新 id（多轮 response.create）同样先绑后转。
			wasAcked := contAcked
			if ack != nil {
				if !ack.checked {
					ack.probe(f)
				}
				switch {
				case ack.invalid:
					contFail = errContUnavailable
				case ack.id.size != 0 && ack.id != contLastID:
					contFail = p.bindWSID(r.Context(), contTag, ack, groupID)
					if contFail == nil {
						contAcked, contLastID = true, ack.id
					}
				case !contAcked && !ack.terminal:
					contPendingN += len(out)
					if contPendingN <= contMaxBuffer {
						contPending = append(contPending, wsContFrame{typ: typ, frame: out, business: business,
							web: uint8(ack.item.Web), file: uint8(ack.item.File), img: uint8(ack.item.Img)})
						continue
					}
					contFail = errContUnavailable
				}
				// A valid anonymous terminal releases only its ID-less prefix;
				// the next named frame must still pass the same ACK gate.
				if contFail != nil || len(contPending) != 0 {
					if contFail != nil {
						cur.discardWSPrefix(contPending, ack.item)
					} else if err = cur.flushWSPrefix(relayCtx, client, contPending, ack.item); err != nil {
						if early := cur.ws.raced; early != nil {
							early.prefixWriteFailed = true
						}
						downstreamWriteFailed = true
						setErr(&clientErr, err)
					}
					contPending, contPendingN = nil, 0
				}
				if ack.failure.ET != "" {
					cur.abortWSRound(p, relayCtx, sel, reqModel, groupID, ack.failure, downstreamWriteFailed)
				}
				if contFail != nil || downstreamWriteFailed {
					exit()
					return
				}
			}
			if err := client.Write(relayCtx, typ, out); err != nil {
				if ack != nil && !wasAcked {
					cur.discardWSPrefix(nil, ack.item)
				}
				downstreamWriteFailed = true
				setErr(&clientErr, err)
				exit()
				return
			}
			// 业务交付计数：网关生成的错误帧 / 关闭帧 / ping 不计（上方），
			// 上游错误载荷帧是失败信号而非模型产出，同样不计。
			if business {
				cur.businessN++
			}
			if review != nil && cur.state != RoundOpen {
				reviewTimer.Stop()
				review.Finish(relayCtx, decision.completed && sdkbridge.ResponsesCompletionStatusOK(f))
				review = nil
			}
		}
	})

	hbDone := make(chan struct{})
	wg.Go(func() { // 心跳：向上游周期 Ping，pong 超时视为上游失联按网络错误收尾
		defer close(hbDone)                             // 编排等本侧退出后再快照——pingErr 写入 happens-before 本关闭
		defer relayRecover("heartbeat", &pingErr)       // panic 按身份入槽：心跳失败归 pingErr
		ticker := time.NewTicker(p.wsHeartbeatInterval) // 可注入缩短以便测试
		defer ticker.Stop()
		for {
			select {
			case <-relayCtx.Done():
				return
			case <-ticker.C:
			}
			pc, pcancel := context.WithTimeout(relayCtx, responsesWSPongTimeout)
			err := up.Ping(pc)
			pcancel()
			if err != nil {
				setErr(&pingErr, err)
				exit()
				return
			}
		}
	})

	<-endCh
	// 幂等取消先行：exit 的 relayCancel 滞后于 endCh 信号——先取消，此后所有
	// 解除路径（心跳 Ping/上游读、client-loop 的 up.Write）的退出错误都落入
	// setErr 取消守卫，合成取消错误不再改判。
	relayCancel()
	// 等上游读者与心跳退出再分类：关闭帧解码与客户端写失败并发，
	// upLoopDone/hbDone 保证 upClose/pingErr 先于快照可见。
	<-upLoopDone
	<-hbDone
	// 连接收尾：Selection 租约是**连接级**的（§6.4）——release 只在收尾调一次，
	// 每轮结算（settle）永不 Release。放在分类/落盘之前，保持既有观测顺序
	// 「记录可见 ⇒ 并发槽已归还」（finish 旧实现同为先 Release 后落盘）。
	sel.HandleOrDetached().Release()

	// 分类与关闭传播（纯函数可单测）：
	// ① 上游正常关闭（1000/1001）→ 成功，已见业务帧；② 客户端断开 → abort，已见业务帧不计冷却；
	// ③ 上游错误/网络错误/心跳超时 → 失败，已见业务帧但需冷却。关闭帧优先级高于读写错误。
	// 先记录后发关闭帧：避免关闭帧先达使对端断开导致记录丢失，优雅停机需等在途归零。
	// 槽读取在 endMu 下快照：client-loop 是唯一可能未退出的写者（其 Read 由
	// 下方关闭传播解除），同锁互斥即无数据竞争。
	// 轮级用量/帧数不再在这里聚合（§6.2：每轮已在终态帧处结算）；收尾只拿
	// 当前轮快照（连接级观测 + 未完成轮的失败行）。
	// logWithCtx 不再用连接首帧时间覆盖本轮 TTFT。
	logCtx := relayCtx
	if contFail == nil && contTag != "" && !contAcked && len(contPending) > 0 {
		// 流结束而无 id 帧（无可续接身份）：缓冲字节安全放出（与 REST 闸门
		// EOF 放行同轨——pending 恒无 id，放出零绑定泄漏）。
		fctx, fcancel := context.WithTimeout(r.Context(), responsesWSCloseTimeout)
		if err := cur.flushWSPrefix(fctx, client, contPending, outputCounts{}); err != nil {
			downstreamWriteFailed = true
			endMu.Lock()
			clientErr = err
			endMu.Unlock()
		}
		fcancel()
		contPending = nil
	}
	endMu.Lock()
	uc, ue, ce, pe := upClose, upErr, clientErr, pingErr
	endMu.Unlock()
	// relayCancel + endMu 的快照封住新写入；只等已取消的 create 写者撤回或提交，
	// 不等仍在 client.Read 的循环。本轮已结算但下一个 create 没收到响应也要独立收尾。
	creates.writing.Wait()
	if contFail != nil {
		p.relayWSContFail(client, up, &wg, logCtx, contFail, contAcked, cur, sel, groupID, reqModel, start)
		return true, nil
	}
	if refusal := creates.refusal; refusal != nil {
		// Cover direct and raced settlements, including a verdict during EOF.
		// relayCtx has been cancelled to stop both relay directions.
		if refusal.QuotaReason != "" {
			_ = writeWSLocalErrorFrame(r.Context(), client, http.StatusTooManyRequests, quotaErrorDetail())
		} else {
			_ = writeWSLocalError(r.Context(), client, http.StatusBadGateway, errUnsafeResponsesFailure.Error())
		}
	}
	for pending := creates.remaining(); ; pending-- {
		if creates.refusal != nil && cur.state == RoundOpen {
			// A further pipelined write was already sent, but the refusal
			// belongs only to its predecessor. Record the cut, not another
			// account failure or an invented client cancellation.
			cur.abortWSRound(p, logCtx, sel, reqModel, groupID, streamFailure{ET: domain.ErrNetwork, Message: "upstream connection closed"}, downstreamWriteFailed)
		}
		if pending == 0 {
			break
		}
		if cur.state == RoundOpen {
			end, cause := cur.classifyClose(uc, ue, ce, pe)
			failure := streamFailure{ET: domain.ErrAbort}
			if end != relayEndClientAbort {
				failure = wsCloseFailure(cause)
			}
			cur.abortWSRound(p, logCtx, sel, reqModel, groupID, failure, downstreamWriteFailed)
		}
		cur.roll(time.Now())
		downstreamWriteFailed = false
	}
	end, endErr := cur.classifyClose(uc, ue, ce, pe)
	if creates.refusal != nil {
		end, endErr = relayEndUpstreamError, nil
	}
	p.relayWSPropagate(client, up, logCtx, sel, cur, groupID, reqModel, start, downstreamWriteFailed, end, endErr)
	wg.Wait() // client-loop 的阻塞 Read 已被上方关闭传播/直拆解除
	return true, nil
}

// endsWithBlankLine 报告 raw 是否以「空行」结束——即 relay 已把这帧完整收齐。
//
// 为什么看空行而不 json.Valid：帧体可达 MB 级，逐字节校验是 O(帧体)；空行后缀
// 只在末尾 ≤3 字节，O(1) 且零分配。契约来自 sserelay.Event.Raw（完整原始帧，
// 含结尾空行）。
//
// 只查**两个区分性后缀**（不是四个）：空行与前一行各可 LF / CRLF 收尾，组合共
// 四种，两个后缀即可全辨：
//
//	\n\n   —— 覆盖 \n\n（LF/LF）与 \r\n\n（前一行 CRLF、空行 LF）；
//	\n\r\n —— 覆盖 \n\r\n（空行 CRLF、前一行 LF）与 \r\n\r\n（CRLF/CRLF）。
//
// 再写一条 \r\n\r\n 分支是死代码：它的末三字节就是 \n\r\n，第二条先命中；多这一条
// 还会顶破内联预算（-gcflags=-m 实测 cost 99 > 80；两条后缀本机 cost 54，可内联）。
//
// 为什么必须是**两个相邻**终止符：EOF 残帧是 rb.rest() 切出的无换行残尾
// （relay.go:264-272、:446-476），其 Raw 可能只以单个 \r\n 结束（末行完整、只缺
// 终止空行），也可能连行终止符都没有。只要求「以某个终止符结尾」会把前者判成
// 完整，正是原来的 json.Valid 复核要挡的那类误判。
//
// 孤 \r 不必处理：relay 只把 \n 与 \r\n 当行终止符（relay.go:485-495），孤 \r
// 留在行内，不可能出现在空行位置。生产路径的 Raw 恒非空（relay.go:469-475、
// :484-495），空 Raw 落 false，无需回退分支。
func endsWithBlankLine(raw []byte) bool {
	n := len(raw)
	// 两个区分性后缀，顺序判定、最多看 3 字节。
	return n >= 2 && raw[n-2] == '\n' && raw[n-1] == '\n' ||
		n >= 3 && raw[n-3] == '\n' && raw[n-2] == '\r' && raw[n-1] == '\n'
}

// The SDK still validates the complete message. A first literal type alone
// cannot grant a control exemption: escaped names count as duplicates too.
func wsUniqueControl(frame []byte, control string) bool {
	var field [1][]byte
	return scanUniqueTopLevelKeys(frame, []string{"type"}, field[:]) == "" && modelStringEquals(field[0], control)
}

// siwcClientCreate 同连接只允许原客户端模型；仅显式/省略 type 的 create 复用首帧映射。
// SDK 负责完整 JSON 与控制帧校验。这里仅遍历顶层选择器，嵌套值整体跳过。
func siwcClientCreate(frame []byte, reqModel string) (create bool, reject string) {
	var fields [2][]byte
	if scanUniqueTopLevelKeys(frame, []string{"type", "model"}, fields[:]) != "" {
		return false, codexInvalidBodyMsg
	}
	typ, model := fields[0], fields[1]
	if modelStringEquals(typ, "response.interrupt") {
		return false, ""
	}
	if len(model) < 3 || model[0] != '"' {
		return false, codexInvalidBodyMsg
	}
	if !modelStringEquals(model, reqModel) {
		return false, "Reconnect to change the model."
	}
	// SDK 会将其它 type 改成 create；既不能把控制帧改写到目标，也不能让别名直接出网。
	if typ != nil && !modelStringEquals(typ, "response.create") {
		return false, codexInvalidBodyMsg
	}
	return true, ""
}

// wsFirstFrameForSel 按本次尝试的 sel 改写首帧模型：sel.Model 非空且与 reqModel
// 不同 → sjson 改写 model（改写失败/帧非合法 JSON → 原样返回，上游或 SDK 自行
// 校验）。由 wsAttempt 在拨号前调用（每次尝试一次，故障转移换号按当次 sel 重算），
// 结果原样交给 relayWS 写出；Codex 分支还把同一份字节交给拨号（WithFirstFrame）。
func wsFirstFrameForSel(first []byte, sel *api.Selection, reqModel string) []byte {
	if sel.Model != "" && sel.Model != reqModel {
		if nf, err := sjson.SetBytes(first, "model", sel.Model); err == nil {
			return nf
		}
	}
	return first
}

// prepareWSFirstFrame 是 WS 首帧唯一预处理点：模型改写 →（车道允许且策略要求时）
// stripTier →（命中分组强制覆盖时）定档。applyStrip 保留各车道现状：codex 面当前
// 无 strip 执行点（false）；BPS/typed 为 true。命中强制时 stripTier 恒 false（策略
// 被强制覆盖），两步顺序对结果无影响；未命中未改写未 strip 时返回原字节。
func prepareWSFirstFrame(st attemptState, sel *api.Selection, reqModel string, applyStrip bool) []byte {
	frame := wsFirstFrameForSel(st.first, sel, reqModel)
	if applyStrip && st.stripTier {
		if nf, err := sjson.DeleteBytes(frame, "service_tier"); err == nil {
			frame = nf
		}
	}
	if st.forcedTier != "" {
		frame = forceServiceTier(frame, st.forcedTier)
	}
	return frame
}

// relayWSFirstFrame 首帧转发（relayWS 提取）：first 已由调用方预处理（模型改写
// 见 wsFirstFrameForSel，非 Codex 分支另有 stripTier），这里原样写出；写失败 →
// CloseNow 并返回原始错误。静态车道已进入底层 Write；Codex 车道由调用方
// 先识别 SDK 本地拒绝，再按 SDK 的本次写入事实决定是否否决重放。
//
// 重复键：首帧的重复 model/stream 在**更上游**就被拒了——caller_responses_ws.go
// 读帧之后、选号与拨号之前用 duplicateTopLevelKey 校验并回错误帧（与 HTTP 入口
// caller.go 同一条规则）。
//
// 该守卫只覆盖首帧。后续帧不重新路由；仅 SIWC 的 client-loop 另校验并复用首帧映射。
func relayWSFirstFrame(up wsRelayTransport, r *http.Request, firstTyp websocket.MessageType, first []byte) error {
	if err := up.Write(r.Context(), firstTyp, first); err != nil {
		up.CloseNow()
		return err
	}
	return nil
}

// relayWSContFail 硬续接 fail-closed 收尾（relayWS 提取）：绑定权威不可用/冲突
// ——缓冲帧弃置（未绑定 id 永不达客户端），错误帧可达后收尾；已消耗用量保留计费；
// 网关侧失败不冷却账号（health=nil）。此前轮次的 ACK 成功不等于本轮已交付；
// 当前轮及所有已确认的待答 create 各按自己的交付事实结算，不重写终态轮。
func (p *Proxy) relayWSContFail(client *websocket.Conn, up wsRelayTransport, wg *sync.WaitGroup, logCtx context.Context, contFail *formatError, contAcked bool, rd *round, sel *api.Selection, groupID int64, reqModel string, start time.Time) {
	// 错误帧写出后 CloseNow 直拆：空闲客户端不回关闭握手，优雅 Close 会把
	// 收尾挂在库内握手超时上（5s）——relay 退出不得等客户端响应，主动
	// 拆连接解除 client-loop 的阻塞 Read 后 wg.Wait 全 join。
	ectx, ecancel := context.WithTimeout(context.Background(), responsesWSCloseTimeout)
	if err := client.Write(ectx, websocket.MessageText, wsErrorFrame(contFail.msg)); err != nil {
		p.log.Warn("continuation error frame write failed", logx.String("request_id", rd.requestID()), logx.Error(err))
	}
	ecancel()
	_ = client.CloseNow()
	base := mergeDispatchBase(logCtx, wsDispatchedBase(sel, reqModel, start))
	out := base
	// 归因（I9：relayWSContFail 属归因输入域，各出口不得自建第二套）：
	//   - ACK 前（帧未可见）：网关侧 fail-closed，状态 = 网关给出的 contFail.status
	//     （这是网关自己的终态码，不是上游状态，故不走 classifyStreamFailure）；
	//   - ACK 后（帧已可见）：与流中止同轨的派生归因——**不得再默认 abort**。
	var f streamFailure
	if contAcked {
		f = classifyStreamFailure(contFail)
	} else {
		out.Result = ResultFailed
		out.HTTPStatus = AttemptStatus(contFail.status)
		out.Commit = CommitUpstreamResponded
		// 硬续接 fail-closed **不换号**（Terminal 保持 true，即使 contFail.status
		// 落在可重试 5xx 集合内，如 502/503）：绑定权威只存在于当次上游响应，
		// 换号既取不到 previous_response_id，也会让客户端看到两段语义。这里
		// 无法用「零字节」判定换号权——正确判据是续接绑定本身。
		out.Terminal = true
		f = streamFailure{
			Status:  contFail.status,
			ET:      domain.Err5xx,
			Kind:    scheduler.RuleKindOf(contFail.status),
			Message: failureMessage(contFail),
		}
	}
	// 写者已经退出。仅当前轮可能交付过业务帧；错误帧不改变交付事实。
	for pending := rd.ws.creates.remaining(); ; pending-- {
		if rd.state == RoundOpen {
			rd.state = RoundAborted
			commit := commitStateFor(rd.businessN > 0, false, false)
			l := withCommit(logWithCtx(logCtx, p.buildRoundLog(rd, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatOpenAIResponsesWS, f.Status, f.ET, rd.usage)), commit)
			l.ErrorMessage = redactLogKey(f.message(), upstreamKeyOf(sel))
			rd.settle(logCtx, p, sel, l)
		}
		if pending == 0 {
			break
		}
		rd.roll(time.Now())
	}
	// 网关侧失败不冷却账号（health=nil），只提交最后一轮的连接观测。
	if contAcked {
		out = wsOutcomeForUpstreamError(base, rd.usageSnapshot(), rd.ttft)
	} else {
		out.Usage = wsUsageFromTuple(rd.usageSnapshot())
		out.Timing.TTFTMS = rd.ttft
	}
	p.observeDispatchOutcome(logCtx, out, nil)
	sel.HandleOrDetached().Release() // CAS 幂等：收尾已释放过则为 no-op
	up.CloseNow()
	wg.Wait()
}

// relayWSPropagate 关闭传播阶段（relayWS 提取）：按分类结果（relayEnd/endErr）
// 完成关闭握手/直拆 + reportWSOutcome 落盘（成功 / 客户端 abort / 上游错误三分支）。
// 关闭帧优先级与「先记录后关」的时机逐字一致。
//
// 轮归属（§6.4）：每轮已在自己的终态帧处结算；本函数只在**最后一轮仍 Open**
// （RoundAborted）时写一条失败行（§6.3），且该行的 request_id/created_at 由 rd
// 提供。release 只在连接收尾调一次。
func (p *Proxy) relayWSPropagate(client *websocket.Conn, up wsRelayTransport, logCtx context.Context, sel *api.Selection, rd *round, groupID int64, reqModel string, start time.Time, writeFailed bool, end relayEnd, endErr error) {
	base := mergeDispatchBase(logCtx, wsDispatchedBase(sel, reqModel, start))
	switch end {
	case relayEndUpstreamClosed:
		_ = up.Close(websocket.StatusNormalClosure, "") // 上游已发关闭帧，完成握手
		// 先记录后关：业务帧已见，成功落盘后再向客户端发关闭帧
		_ = p.reportWSOutcome(logCtx, wsOutcomeForSuccess(base, rd.ttft, rd.usageSnapshot()), sel, rd, groupID, reqModel, true, false, nil, nil)
		_ = client.Close(websocket.StatusNormalClosure, "")
	case relayEndClientAbort:
		_ = client.CloseNow() // 客户端已断开，免握手等待
		code := websocket.StatusGoingAway
		if isNormalWSClose(endErr) {
			code = wsCloseStatus(endErr)
		}
		// 客户端 abort：业务帧已见但不计冷却，向上游传播关闭
		_ = p.reportWSOutcome(logCtx, wsOutcomeForClientAbort(base, rd.businessN > 0, rd.usageSnapshot(), rd.ttft), sel, rd, groupID, reqModel, rd.businessN > 0, writeFailed, endErr, nil)
		_ = up.Close(code, "")
	case relayEndUpstreamError:
		// 上游错误/心跳超时：业务帧已见但连接异常，需冷却。sent/writeFailed 都是
		// relayWS 在**补写终态帧之前**快照的真实事实（businessN 计数 / 下行写
		// 失败）；reportWSOutcome 先落盘，随后才写关闭帧，故取值不随补写漂移。
		// 真实计数只进持久化（reportWSOutcome 的 sent 形参），不进 outcome 的
		// 类型层编码（见 typeLayerTerminalFailure）。
		_ = p.reportWSOutcome(logCtx, wsOutcomeForUpstreamError(base, rd.usageSnapshot(), rd.ttft), sel, rd, groupID, reqModel, rd.businessN > 0, writeFailed, endErr, nil)
		code := wsCloseStatus(endErr)
		// 流内错误载荷（spec-inband-error-truth §3-3）：上游**确实**是正常关闭
		// （发完错误帧后 1000），客户端观感不得变——关闭码保持 1000，不虚构 1011。
		if _, ok := errors.AsType[*sserelay.PayloadError](endErr); ok || rd.ws.result == ResultFailed || rd.ws.creates.refusal != nil {
			code = websocket.StatusNormalClosure
		}
		_ = client.Close(code, "")
		up.CloseNow() // 上游已失联，免握手等待
	}
	sel.HandleOrDetached().Release() // CAS 幂等（relayWS 收尾已释放；入口 d.release 重复调亦为 no-op）
}

// wsErrorFrame 网关终态错误帧（wsWriteError 共用）。contFail 收尾
// 自写帧后 CloseNow 直拆——不能复用 wsWriteError 的优雅 Close：空闲客户端
// 不回关闭握手，收尾会挂在库内 5s 握手超时上。
func wsErrorFrame(msg string) []byte {
	b, err := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]any{"message": msg},
	})
	if err != nil {
		return []byte(`{"type":"error","error":{"message":"gateway error"}}`)
	}
	return b
}
