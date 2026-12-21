// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/domain"
)

// --- relayWS 骨架与传输解耦单测（fakeTransport 可编程上游） ---
// 端到端双路径（aiclient/codex 真实传输）由 caller_responses_ws_test.go /
// codex_responses_ws_test.go 既有用例覆盖（零回归）；本文件用假传输直测合一
// 骨架的编排面——首帧转发失败 / 分类三路径 / 记录先行 / frameHook 调用序，
// 与传输具体类型解耦。

// fakeTransport 可编程 wsRelayTransport（relayWS 骨架单测上游面）。
// 行为：Write 记录帧（writeErr 非 nil = 恒失败——首帧转发失败路径）；Read 按
// 队列弹出（耗尽且无 readBlock → io.EOF 收尾；readBlock 非 nil → 阻塞至
// ctx 取消或闸释放——客户端首退场景防止 up-loop 抢跑）；Close 记录关闭码
// （closeCalled/closeBlock 非 nil → 进入信号 + 阻塞闸——记录先行断言）。
// 注意：CloseError 必须按**值**（非指针）返回——与 coder/websocket 真实错误
// 链同形（"received close frame: %w" 包值类型 CloseError），errors.As 按目标
// 元素类型匹配，指针形态会漏匹配（recordClose/wsCloseStatus 走 1011 兜底）。
type fakeTransport struct {
	mu        sync.Mutex
	writeErr  error
	writes    [][]byte
	writeTyp  []websocket.MessageType
	readQueue []fakeRead
	readBlock chan struct{}
	// 可选：每个脚本回复都要等对应请求真正写出，避免第 2 轮 created 抢跑为独立轮。
	replyAfterWrite chan struct{}
	pingErr         error
	// panicWritesFrom 第 N 次 Write 起 panic（注入：relayWS 首帧转发 = 第 1
	// 次写——必须在 goroutine 内才被 relayRecover 接住，故从第 2 次起注入）。
	// pingPanic = Ping 恒 panic（心跳 goroutine 注入）。
	panicWritesFrom int
	writesSoFar     int
	pingPanic       bool

	closeCalled chan struct{}
	closeBlock  chan struct{}
	closeCode   websocket.StatusCode
	closeNow    atomic.Bool
}

type fakeRead struct {
	typ   websocket.MessageType
	frame []byte
	err   error
}

func (f *fakeTransport) Write(_ context.Context, typ websocket.MessageType, frame []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writesSoFar++
	if f.panicWritesFrom > 0 && f.writesSoFar >= f.panicWritesFrom {
		panic("fakeTransport: injected write panic")
	}
	f.writes = append(f.writes, append([]byte(nil), frame...))
	f.writeTyp = append(f.writeTyp, typ)
	if f.replyAfterWrite != nil && f.writeErr == nil {
		f.replyAfterWrite <- struct{}{}
	}
	return f.writeErr
}

func (f *fakeTransport) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	f.mu.Lock()
	if len(f.readQueue) > 0 {
		r := f.readQueue[0]
		f.readQueue = f.readQueue[1:]
		f.mu.Unlock()
		if f.replyAfterWrite != nil {
			select {
			case <-f.replyAfterWrite:
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		}
		return r.typ, r.frame, r.err
	}
	block := f.readBlock
	f.mu.Unlock()
	if block == nil {
		return 0, nil, io.EOF // 队列耗尽 = 上游流结束（客户端断开语义不抢跑）
	}
	select {
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	case <-block:
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.readQueue) > 0 {
			r := f.readQueue[0]
			f.readQueue = f.readQueue[1:]
			return r.typ, r.frame, r.err
		}
		return 0, nil, io.EOF
	}
}

func (f *fakeTransport) Ping(context.Context) error {
	if f.pingPanic {
		panic("fakeTransport: injected ping panic")
	}
	return f.pingErr
}

func (f *fakeTransport) Close(code websocket.StatusCode, _ string) error {
	if f.closeCalled != nil {
		close(f.closeCalled)
	}
	if f.closeBlock != nil {
		<-f.closeBlock
	}
	f.mu.Lock()
	f.closeCode = code
	f.mu.Unlock()
	return nil
}

func (f *fakeTransport) CloseNow() { f.closeNow.Store(true) }

func (f *fakeTransport) closeCodeN() websocket.StatusCode {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closeCode
}

// relayWSTestEnv relayWS 骨架单测环境：真实 client WS 对（服务端侧进骨架）+ 假
// 上游 + 测试代理。选号经 p.sched.Select 真抢并发槽（骨架 finish 的 Release 与
// 之平衡——Concurrency 断言可用）；out 收到骨架返回。
type relayWSTestEnv struct {
	p     *Proxy
	store *captureLogStore
	ft    *fakeTransport
	out   chan relayOutcome
}

type relayOutcome struct {
	handled bool
	fwMsg   string
}

func newRelayWSTest(t *testing.T, ft *fakeTransport, frameHook func([]byte), first []byte) (*relayWSTestEnv, *websocket.Conn, *httptest.Server) {
	t.Helper()
	return newRelayWSTestHBI(t, ft, frameHook, first, 0, nil)
}

// newRelayWSTestHBI 同 newRelayWSTest，但允许缩短心跳间隔（hbi > 0 生效；
// 心跳 panic 注入用例：relay 启动前改写 Proxy.wsHeartbeatInterval seam——
// 先例 TestCodexWSHeartbeatCadence）与硬续接 store 装配（store 非 nil =
// contTag 生效——必须在 dial 前接线，relayWS 启动即读 p.cont）。
func newRelayWSTestHBI(t *testing.T, ft *fakeTransport, frameHook func([]byte), first []byte, hbi time.Duration, store *continuation.Store) (*relayWSTestEnv, *websocket.Conn, *httptest.Server) {
	t.Helper()
	logs := &captureLogStore{}
	p := newTestProxyFormatLogs(t, "http://127.0.0.1:1", domain.FormatOpenAIResponsesWS, logs)
	if hbi > 0 {
		p.wsHeartbeatInterval = hbi
	}
	if store != nil {
		p.cont = store
	}
	sel, err := p.sched.Select(10, domain.FormatOpenAIResponsesWS, "gpt-4o")
	require.NoError(t, err, "Select 必须成功（真实抢槽——finish 的 Release 与之平衡）")
	reqID := newReqID()
	start := time.Now()
	out := make(chan relayOutcome, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode: websocket.CompressionContextTakeover,
		})
		if err != nil {
			out <- relayOutcome{}
			return
		}
		defer client.CloseNow()
		// clientFrameHook 显式 nil：本文件测既有骨架状态机（request_patch 帧 hook
		// 的行为面由 request_patch_ws_test.go 的真实代理由 HandleResponsesWS 端到端覆盖）。
		handled, fwErr := p.relayWS(client, ft, nil, frameHook, r, reqID, 10, start, sel, "gpt-4o", websocket.MessageText, first)
		out <- relayOutcome{handled: handled, fwMsg: relayErrText(fwErr)}
	}))
	t.Cleanup(srv.Close)
	c := dialResponsesWS(t, srv)
	t.Cleanup(func() { c.CloseNow() })
	return &relayWSTestEnv{p: p, store: logs, ft: ft, out: out}, c, srv
}

// relayErrText 首帧失败错误的截断文本（nil = ""，与改为返回 error 前的 fwMsg 同义）。
func relayErrText(err error) string {
	if err == nil {
		return ""
	}
	return domain.TruncateErrMsg(err.Error())
}

// TestRelayWSFirstFrameWriteFail 首帧转发失败 → (false, fwMsg) + CloseNow 直拆
// 上游（上游未消费请求，调用方按连接级错误转移）；不产生任何记录。
func TestRelayWSFirstFrameWriteFail(t *testing.T) {
	env, c, _ := newRelayWSTest(t, &fakeTransport{writeErr: errors.New("upstream write failed")}, nil,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))
	defer c.CloseNow()

	r := <-env.out
	require.False(t, r.handled, "首帧转发失败 = 未处理（调用方转移）")
	require.Equal(t, "upstream write failed", r.fwMsg, "fwMsg = 截断错误文本")
	require.True(t, env.ft.closeNow.Load(), "首帧转发失败必须 CloseNow 直拆上游")
	require.NoError(t, env.p.rec.Close(context.Background()))
	require.Zero(t, env.p.rec.Pending(), "首帧转发失败路径不产生记录（上游未消费请求）")
}

// TestRelayWSUpstreamNormalClose 分类路径①：上游正常关闭（1000）→ 成功——
// completed 帧原样透传客户端 + 1000 关闭帧；ErrNone 200 记录（5 计数 usage）+
// KindOK（不冷却）+ 并发槽释放；传输 Close 完成关闭握手（同码）。
func TestRelayWSUpstreamNormalClose(t *testing.T) {
	ft := &fakeTransport{readQueue: []fakeRead{
		{typ: websocket.MessageText, frame: []byte(responsesWSCompletedFrame)},
		{typ: 0, err: websocket.CloseError{Code: websocket.StatusNormalClosure}},
	}}
	env, c, _ := newRelayWSTest(t, ft, nil,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))

	require.Equal(t, responsesWSCompletedFrame, string(readResponsesWSFrame(t, c)), "completed 帧原样透传")
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	r := <-env.out
	require.True(t, r.handled)
	require.Equal(t, websocket.StatusNormalClosure, ft.closeCodeN(), "上游正常关闭 → up.Close 完成关闭握手")

	require.NoError(t, env.p.rec.Close(context.Background()))
	env.store.mu.Lock()
	require.Len(t, env.store.logs, 1)
	lg := env.store.logs[0]
	env.store.mu.Unlock()
	require.Equal(t, domain.ErrNone, lg.ErrorType)
	require.Equal(t, http.StatusOK, lg.StatusCode)
	require.Equal(t, int64(2), lg.InputTokens, "可计费输入 = 线上 input 6 − cached 1 − cache_write 3（P0-2 归一）")
	require.Equal(t, int64(5), lg.OutputTokens)
	require.Equal(t, int64(11), lg.TotalTokens)
	require.Equal(t, int64(1), lg.CacheReadTokens)
	require.Equal(t, int64(3), lg.CacheCreationTokens)
	env.p.sched.FlushRules() // MarkResult 异步投递：断言前排空
	ri, ok := env.p.sched.Runtime(1)
	require.True(t, ok)
	require.Equal(t, domain.StatusActive, ri.Status, "成功路径不冷却")
	require.Zero(t, ri.Concurrency, "成功路径必须释放并发槽")
}

// TestRelayWSClientAbort 分类路径②：客户端主动关闭（1000）→ abort——向上游
// 传播同码关闭帧；200 ErrAbort 记录（断前已嗅探 usage 不丢）；不 MarkResult
// （不冷却无辜账号）+ 并发槽释放。
func TestRelayWSClientAbort(t *testing.T) {
	// 脚本第二帧是**下一轮首帧** response.created：completed 之后的轮边界只由
	// created 触发（§6.1：一轮必以 response.created 起头）。此轮随后被客户端断开、
	// 未读到终态帧 ⇒ 归 abort；completed 之后的杂帧（delta/回声）不开轮。
	ft := &fakeTransport{
		replyAfterWrite: make(chan struct{}, 2),
		readQueue: []fakeRead{
			{typ: websocket.MessageText, frame: []byte(responsesWSCompletedFrame)},
			{typ: websocket.MessageText, frame: roundWireCreated("rsp_2")},
		},
		readBlock: make(chan struct{}), // 队列耗尽后阻塞：up-loop 不抢首退（客户端退出先发生，分类确定）
	}
	env, c, _ := newRelayWSTest(t, ft, nil,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))

	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	// 先读完 completed 帧（up-loop 的 client.Write 确定成功——客户端关闭在
	// 帧消费之后，clientErr 恒为关闭帧错误而非写失败竞态），再主动关闭
	require.Equal(t, responsesWSCompletedFrame, string(readResponsesWSFrame(t, c)))
	require.Equal(t, string(roundWireCreated("rsp_2")), string(readResponsesWSFrame(t, c)), "下一轮首帧 response.created（本轮未完成）")
	require.NoError(t, c.Close(websocket.StatusNormalClosure, "")) // 客户端主动结束会话
	r := <-env.out
	require.True(t, r.handled)
	require.Equal(t, websocket.StatusNormalClosure, ft.closeCodeN(), "客户端正常关闭 → 向上游传播同码")

	// 每轮一行（§6.2）：第 1 轮在终态帧处已结算（none + usage）；第 2 轮由终态帧
	// 之后的业务帧开出、客户端随后断开 ⇒ abort 双轨（usage_logs + err_logs）。
	require.NoError(t, env.p.rec.Close(context.Background()))
	require.NoError(t, env.p.errlog.Close(context.Background()))
	env.store.mu.Lock()
	require.Len(t, env.store.logs, 3, "第 1 轮结算行 + 第 2 轮 abort 双轨两行")
	first := roundRowOf(t, env.store.logs, 1)
	require.Equal(t, domain.ErrNone, first.ErrorType, "第 1 轮已在终态帧处完成")
	require.Equal(t, int64(2), first.InputTokens, "断开前已嗅探的 usage 不丢（可计费输入 = 6 − cached 1 − cache_write 3）")
	require.Equal(t, int64(5), first.OutputTokens)
	var lg *domain.UsageLog
	for _, l := range env.store.logs {
		if l.ErrorType == domain.ErrAbort {
			lg = l
		}
	}
	env.store.mu.Unlock()
	require.NotNil(t, lg, "abort 记录必须存在")
	require.Equal(t, http.StatusOK, lg.StatusCode)
	require.Equal(t, first.RequestID+"#r2", lg.RequestID, "abort 行的轮号 = 中止的那一轮")
	env.p.sched.FlushRules()
	ri, ok := env.p.sched.Runtime(1)
	require.True(t, ok)
	require.Equal(t, domain.StatusActive, ri.Status, "客户端断开不 MarkResult（不冷却无辜账号）")
	require.Zero(t, ri.Concurrency, "并发槽必须释放")
}

// TestRelayWSUpstreamError 分类路径③：上游网络错误（无关闭帧）→ 错误——记录
// 先行（ErrAbort + 断前 usage）+ 连接级/5xx 分流投递 typed throttle（运行时
// 状态机已随 cutover 删除，RuntimeInfo.Status 恒 active/disabled 投影）+ 客户端
// 1011 关闭 + 传输 CloseNow 直拆（上游已死免握手）。
func TestRelayWSUpstreamError(t *testing.T) {
	testHealthSink.reset()
	// 中间帧 = 下一轮首帧 response.created（轮边界只由 created 触发，§6.1）：否则
	// completed 之后的上游读失败会被归为「本轮已完成」（§3 第一行）而不是 network。
	ft := &fakeTransport{readQueue: []fakeRead{
		{typ: websocket.MessageText, frame: []byte(responsesWSCompletedFrame)},
		{typ: websocket.MessageText, frame: roundWireCreated("rsp_2")},
		{typ: 0, err: errors.New("upstream network error")},
	}}
	env, c, _ := newRelayWSTest(t, ft, nil,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))

	require.Equal(t, responsesWSCompletedFrame, string(readResponsesWSFrame(t, c)), "completed 帧原样透传")
	require.Equal(t, string(roundWireCreated("rsp_2")), string(readResponsesWSFrame(t, c)), "下一轮首帧原样透传")
	readResponsesWSClose(t, c, websocket.StatusInternalError) // 1011 内部错误传播
	r := <-env.out
	require.True(t, r.handled)
	require.True(t, ft.closeNow.Load(), "上游错误 → CloseNow 直拆（免握手等待）")

	require.NoError(t, env.p.rec.Close(context.Background()))
	require.NoError(t, env.p.errlog.Close(context.Background()))
	env.store.mu.Lock()
	first := roundRowOf(t, env.store.logs, 1)
	var lg *domain.UsageLog
	for _, l := range env.store.logs {
		if l.ErrorType != domain.ErrNone {
			lg = l
		}
	}
	env.store.mu.Unlock()
	require.NotNil(t, lg, "上游断流的失败行必须存在")
	require.Equal(t, domain.ErrNetwork, lg.ErrorType,
		"上游读失败 ⇒ network（序 5）；旧实现记 abort 是误标")
	require.Equal(t, 0, lg.StatusCode, "关闭帧/读失败无上游状态 ⇒ 0")
	require.Equal(t, int64(2), first.InputTokens, "usage 落在已完成的第 1 轮（可计费输入 = 6 − cached 1 − cache_write 3）")
	require.Equal(t, int64(5), first.OutputTokens)
	require.Zero(t, lg.InputTokens, "第 2 轮没有 usage ⇒ 0（不继承前轮）")
	env.p.sched.FlushRules()
	ri, ok := env.p.sched.Runtime(1)
	require.True(t, ok)
	require.Equal(t, domain.StatusActive, ri.Status, "运行时状态机已删：临时健康走 typed throttle，Status 恒 active 投影")
	require.Len(t, testHealthSink.throttlesFor(1), 1, "上游错误 → 连接级/5xx 分流惩罚恰一次投递")
	require.Zero(t, ri.Concurrency, "并发槽必须释放")
}

// TestRelayWSRecordFirst 记录先行语义：客户端断开分类路径中，用量记录入队
// （p.finish）必须先于关闭传播（up.Close）——传输 Close 阻塞期间记录已在
// pending（客户端"感知会话结束"与"记录入队"之间无竞态窗口，记录不丢）。
func TestRelayWSRecordFirst(t *testing.T) {
	// 完成路径的 up.Close 在 report 之前（既有顺序），观测「记录先行」必须在
	// abort 分支：故脚本停在下一轮首帧（response.created，未读到终态帧 ⇒ abort）。
	ft := &fakeTransport{
		replyAfterWrite: make(chan struct{}, 2),
		readQueue: []fakeRead{
			{typ: websocket.MessageText, frame: []byte(responsesWSCompletedFrame)},
			{typ: websocket.MessageText, frame: roundWireCreated("rsp_2")},
		},
		readBlock:   make(chan struct{}), // 同上：客户端退出先发生
		closeCalled: make(chan struct{}, 1),
		closeBlock:  make(chan struct{}), // 关闭传播阻塞闸——观测记录先行
	}
	env, c, _ := newRelayWSTest(t, ft, nil,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))

	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	require.Equal(t, responsesWSCompletedFrame, string(readResponsesWSFrame(t, c))) // 帧消费后关闭（clientErr 恒为关闭帧错误）
	require.Equal(t, string(roundWireCreated("rsp_2")), string(readResponsesWSFrame(t, c)))
	require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
	<-ft.closeCalled // 传输 Close 已进入（= 分类已完成、p.finish 已先行执行）
	require.Equal(t, 2, env.p.rec.Pending(),
		"记录先行：终态帧处的第 1 轮结算 + 收尾的第 2 轮 abort 行，都在关闭传播（up.Close）发出前已入队")
	close(ft.closeBlock) // 放行关闭传播
	r := <-env.out
	require.True(t, r.handled)
	require.NoError(t, env.p.rec.Close(context.Background()))
	require.NoError(t, env.p.errlog.Close(context.Background()))
	env.store.mu.Lock()
	require.NotEmpty(t, env.store.logs, "记录先行收尾：abort 记录不丢")
	env.store.mu.Unlock()
}

// TestRelayWSFrameHookEveryFrame frameHook 每帧调用：上游帧（读帧成功后）原样
// 到达钩子，与透传客户端帧字节一致。
func TestRelayWSFrameHookEveryFrame(t *testing.T) {
	var hookMu sync.Mutex
	var hooked [][]byte
	ft := &fakeTransport{readQueue: []fakeRead{
		{typ: websocket.MessageText, frame: []byte(responsesWSCompletedFrame)},
		{typ: 0, err: websocket.CloseError{Code: websocket.StatusNormalClosure}},
	}}
	env, c, _ := newRelayWSTest(t, ft, func(f []byte) {
		hookMu.Lock()
		hooked = append(hooked, append([]byte(nil), f...))
		hookMu.Unlock()
	}, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))

	require.Equal(t, responsesWSCompletedFrame, string(readResponsesWSFrame(t, c)))
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	r := <-env.out
	require.True(t, r.handled)
	hookMu.Lock()
	defer hookMu.Unlock()
	require.Len(t, hooked, 1, "hook 每帧一次（读帧成功后）")
	require.Equal(t, responsesWSCompletedFrame, string(hooked[0]), "hook 收到与透传一致的帧字节")
	require.NoError(t, env.p.rec.Close(context.Background()))
}

// TestRelayWSFrameHookBeforeClientWrite 调用序：hook 在 client.Write 之前——
// 客户端连接已拆（client.Write 必失败）时 hook 仍触发（判死帧不因客户端写失
// 败漏检——FatalAuth 双源去重前提；与现状 codex_responses_ws.go:339-341 先于
// 354 的调用序一致）。
func TestRelayWSFrameHookBeforeClientWrite(t *testing.T) {
	deathFrame := []byte(`{"type":"error","error":{"code":"token_invalidated","message":"x"}}`)
	hookCalled := make(chan []byte, 1)
	ft := &fakeTransport{readQueue: []fakeRead{{typ: websocket.MessageText, frame: deathFrame}}}
	env, c, _ := newRelayWSTest(t, ft, func(f []byte) {
		hookCalled <- append([]byte(nil), f...)
	}, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))

	c.CloseNow() // 客户端连接立即拆——client.Write 必失败
	select {
	case f := <-hookCalled:
		require.Equal(t, string(deathFrame), string(f), "hook 先于 client.Write 调用（写失败不阻断判死嗅探）")
	case <-time.After(3 * time.Second):
		t.Fatal("frameHook 未触发")
	}
	r := <-env.out
	require.True(t, r.handled, "客户端断开 → abort 收尾")
	require.NoError(t, env.p.rec.Close(context.Background()))
}

// --- 崩溃面：三 goroutine panic 注入 → recover 收尾不崩进程 ---
// 注入点在帧循环内（panicWritesFrom=2 的 Write / frameHook / Ping）——任何
// 路径 panic 都被 relayRecover 接住：连接按对应分类收尾、进程存活（测试能
// 走到断言即进程未崩）、defer close(upLoopDone)/wg.Done 照常执行。

// client→up goroutine panic（up.Write 第 2 次写注入；首帧转发 = 第 1 次写，
// 在 goroutine 外不可注入）→ 按身份进 upErr 槽 → 上游错误收尾：客户端 1011
// + 传输 CloseNow + 连接级/5xx 分流 冷却（与上游网络错误同分类，不误伤）。
func TestRelayWSClientLoopPanic(t *testing.T) {
	testHealthSink.reset()
	ft := &fakeTransport{panicWritesFrom: 2, readBlock: make(chan struct{})}
	env, c, _ := newRelayWSTest(t, ft, nil,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))
	defer c.CloseNow()

	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))) // 触发 client-loop 的 up.Write panic
	readResponsesWSClose(t, c, websocket.StatusInternalError) // 1011 内部错误传播
	r := <-env.out
	require.True(t, r.handled, "panic 后连接必须收尾（进程存活）")
	require.True(t, env.ft.closeNow.Load(), "上游错误 → CloseNow 直拆（免握手等待）")

	require.NoError(t, env.p.rec.Close(context.Background()))
	require.NoError(t, env.p.errlog.Close(context.Background()))
	env.p.sched.FlushRules()
	ri, ok := env.p.sched.Runtime(1)
	require.True(t, ok)
	require.Equal(t, domain.StatusActive, ri.Status, "运行时状态机已删：panic 按上游错误走 typed throttle")
	require.Len(t, testHealthSink.throttlesFor(1), 1, "panic 视为上游错误 → 连接级/5xx 分流惩罚恰一次投递")
	require.Zero(t, ri.Concurrency, "并发槽必须释放")
}

// up→client goroutine panic（frameHook 注入——读帧成功后、透传前）→ 按身份
// 进 clientErr 槽 → 客户端断开收尾：向上游传播 1001 + ErrAbort 记录 + 不
// 冷却（与客户端断开同分类）。
func TestRelayWSUpLoopPanic(t *testing.T) {
	ft := &fakeTransport{readQueue: []fakeRead{
		{typ: websocket.MessageText, frame: []byte(responsesWSCompletedFrame)},
	}}
	env, c, _ := newRelayWSTest(t, ft, func([]byte) { panic("frameHook panic") },
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))
	defer c.CloseNow()

	r := <-env.out // 先收 outcome：分类/finish 在编排内完成，之后排空才可见
	require.True(t, r.handled, "panic 后连接必须收尾（进程存活）")
	require.Equal(t, websocket.StatusGoingAway, ft.closeCodeN(), "panic 视为客户端断开 → 向上游传播 1001")

	// abort 双轨各一行（放行路径 abort + err_logs 豁免）；usage 恒 0——panic
	// 注入点在 frameHook（读帧成功后、usage 嗅探前），嗅探未及执行。
	require.NoError(t, env.p.rec.Close(context.Background()))
	require.NoError(t, env.p.errlog.Close(context.Background()))
	env.store.mu.Lock()
	var lg *domain.UsageLog
	for _, l := range env.store.logs {
		if l.ErrorType == domain.ErrAbort {
			lg = l
		}
	}
	env.store.mu.Unlock()
	require.NotNil(t, lg, "panic 视为客户端侧错误 → ErrAbort 记录照常产生")
	require.Zero(t, lg.InputTokens, "panic 先于 usage 嗅探 → 无用量可计（不丢语义不适用）")
	env.p.sched.FlushRules()
	ri, ok := env.p.sched.Runtime(1)
	require.True(t, ok)
	require.Equal(t, domain.StatusActive, ri.Status, "客户端侧分类不冷却")
	require.Zero(t, ri.Concurrency, "并发槽必须释放")
}

// 心跳 goroutine panic（Ping 注入）→ 按身份进 pingErr 槽 → 上游错误收尾：
// 客户端 1011 + 传输 CloseNow（与心跳失联同分类）。
func TestRelayWSHeartbeatPanic(t *testing.T) {
	testHealthSink.reset()
	ft := &fakeTransport{pingPanic: true, readBlock: make(chan struct{})}
	env, c, _ := newRelayWSTestHBI(t, ft, nil,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`), 50*time.Millisecond, nil)
	defer c.CloseNow()

	readResponsesWSClose(t, c, websocket.StatusInternalError) // 心跳 panic → 上游错误 → 1011
	r := <-env.out
	require.True(t, r.handled, "panic 后连接必须收尾（进程存活）")
	require.True(t, env.ft.closeNow.Load(), "上游错误 → CloseNow 直拆")
	require.NoError(t, env.p.rec.Close(context.Background()))
	require.NoError(t, env.p.errlog.Close(context.Background()))
	env.p.sched.FlushRules()
	ri, ok := env.p.sched.Runtime(1)
	require.True(t, ok)
	require.Equal(t, domain.StatusActive, ri.Status, "运行时状态机已删：心跳 panic 走 typed throttle")
	require.Len(t, testHealthSink.throttlesFor(1), 1, "心跳 panic → 连接级/5xx 分流惩罚恰一次投递")
}

// --- 同步面回归：fail-closed 收尾不得挂在空闲客户端的 Read 上 ---

// TestRelayWSContFailIdleClientNoHang 硬续接 fail-closed（绑定权威缺失 →
// errContUnavailable）+ 空闲客户端（不读帧、不回关闭握手）：relay 必须主动
// 拆客户端连接解除 client-loop 的阻塞 Read 并 join 全部 goroutine——收尾
// 不得等优雅 Close 握手的库内超时（5s）放行。回归：修复前 relayWS 挂在
// wsWriteError 的握手等待上，看门狗（2s）先到。
// 屏障：contBind 在裸请求（无 dispatch 上下文）上即时失败，无 sleep、无
// 概率窗口；out 通道 = relayWS 真实返回（含 wg.Wait 全 join）。
func TestRelayWSContFailIdleClientNoHang(t *testing.T) {
	testHealthSink.reset()
	_, s, _ := contFixture(t)
	ft := &fakeTransport{readQueue: []fakeRead{
		{typ: websocket.MessageText, frame: []byte(`{"type":"response.created","response":{"id":"rsp_gate","status":"created"}}`)},
	}}
	env, c, _ := newRelayWSTestHBI(t, ft, nil,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`), 0, s)
	defer c.CloseNow()

	select {
	case r := <-env.out:
		require.True(t, r.handled, "fail-closed 已记录 = 已处理")
	case <-time.After(2 * time.Second):
		c.CloseNow() // 解除 srv.Close 清理挂死，让失败可读
		t.Fatal("contFail 收尾挂在空闲客户端 Read：relay 必须主动拆连接解除 client-loop")
	}

	require.True(t, ft.closeNow.Load(), "fail-closed 必须 CloseNow 直拆上游")
	// 错误帧先于拆连接送达（TCP 缓冲数据在 FIN 后仍可读）；未绑定 id 永不泄漏。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typ, f, err := c.Read(ctx)
	require.NoError(t, err, "错误帧必须在主动拆连接前已写出（客户端仍可读）")
	require.Equal(t, websocket.MessageText, typ)
	require.Contains(t, string(f), `"type":"error"`, "fail-closed 终态错误帧")
	require.NotContains(t, string(f), "rsp_gate", "未绑定 id 不得泄漏")

	require.NoError(t, env.p.rec.Close(context.Background()))
	require.NoError(t, env.p.errlog.Close(context.Background()))
	env.store.mu.Lock()
	var lg *domain.UsageLog
	for _, l := range env.store.logs {
		if l.ErrorType == domain.Err5xx {
			lg = l
		}
	}
	env.store.mu.Unlock()
	require.NotNil(t, lg, "fail-closed 记录必须存在（Err5xx）")
	require.Equal(t, http.StatusServiceUnavailable, lg.StatusCode, "绑定权威缺失 → 503")
	require.NotNil(t, lg.ErrorMessage, "fail-closed 行必须带错误文本（err_logs 唯一可读原因）")
	require.Equal(t, errContUnavailable.msg, *lg.ErrorMessage,
		"文本 = 网关给出的失败原因（续接权威不可用）")
	env.p.sched.FlushRules()
	ri, ok := env.p.sched.Runtime(1)
	require.True(t, ok)
	require.Equal(t, domain.StatusActive, ri.Status, "网关侧 fail-closed 不冷却账号")
	require.Empty(t, testHealthSink.throttlesFor(1), "网关侧 fail-closed 不投递惩罚")
	require.Zero(t, ri.Concurrency, "并发槽必须释放")
}
