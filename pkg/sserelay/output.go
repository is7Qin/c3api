// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sserelay

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// heartbeatFrame 是默认保活注释（单换行，避免让客户端派发空事件）。
const heartbeatFrame = ": keepalive\n"

// SetSSEHeaders 写入 SSE 响应头三件套（text/event-stream）——单一 SSE 头助手，
// Output.Commit 与 proxy 侧共用（proxy.writeSSEHeaders 委托本函数）。仅设置
// 头、不提交状态码。
func SetSSEHeaders(h http.Header) {
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
}

// FlushWriter 触发真实 wire 的 flush 并返回可诊断错误：按 FlushError →
// Flusher → Unwrap 顺序探测（与 http.ResponseController 一致；Go 1.26 的
// *http.response 实现 FlushError，故真实响应可返错）。探测链全缺（无 Flusher
// 的旧兼容 writer）→ http.ErrNotSupported，调用方按「无需 flush」的旧行为处理、
// 不算失败。零分配（仅接口类型断言）。internal/server 的 statusWriter 转发
// FlushError 复用本函数（单一探测链实现）。
func FlushWriter(w http.ResponseWriter) error {
	if fe, ok := w.(interface{ FlushError() error }); ok {
		return fe.FlushError()
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
		return nil
	}
	if u, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
		return FlushWriter(u.Unwrap())
	}
	return http.ErrNotSupported
}

// OutputOptions 构造 Output 的可选项。
type OutputOptions struct {
	// Ctx 是实际上游请求 ctx（须在请求发出前建立）。用于区分「Output 自身因
	// 写失败取消上游」与「客户端先取消」，并作为写 deadline 已失效（取消/超时）
	// 时禁补写的门禁。nil = 不联动。
	Ctx context.Context
	// Cancel 是实际上游请求 ctx 的 cancel（须在请求发出前建立）。心跳写/flush
	// 失败时 Output 调用它解除在读的上游请求。**建议必填**：为 nil 时 Output
	// 无法解除在途上游读，仅能记录 writeFailed（Relay 收尾仍按 writeFailed/
	// IOErr 传播 I/O 错，但阻塞在写的在途 goroutine 需依赖请求取消/流总超时
	// 解除）。
	Cancel context.CancelFunc
	// FlushBytes 缓冲阈值；<=0 时默认 4096。
	FlushBytes int
	// EmptyHeartbeat 用空分隔符 `\n\n` 代替默认的 `: keepalive\n` 注释。
	EmptyHeartbeat bool
	// WriteTimeout limits one continuous downstream write, not stream silence.
	// Writes are sampled once per second; cancellation is observed immediately.
	// With a positive budget, Relay requires Ctx and its own context to share
	// a non-nil Done channel. Standalone writes do not require Ctx.
	// Zero disables it. The writer must support SetWriteDeadline or Unwrap.
	WriteTimeout time.Duration
}

// Output 是统一下行 owner：持真实 wire、唯一串行锁与自有写缓冲，负责完整帧
// 的写出/批量 flush、静默保活、提交态与终态错误帧。读缓冲留在 relay（组帧仍
// 走自有读缓冲的行扫描）。所有帧级操作持 mu。
//
// StopTimer 只汇合心跳，随后仍可补写。Finish 或实际成功的 WriteError 封口后，
// owner 只能读取交付状态，最后调用一次 Release 或 ReleaseAndReportDeadline 归池。
// 未正常封口时 Release 兜底；Relay 内部自建的 Output 由 Relay 自行 Release。
type Output struct {
	w  http.ResponseWriter
	bw *bufio.Writer

	mu              sync.Mutex
	pending         int  // 累计写入字节；批量 flush/drain/结束残余后归零（首事件 flush 不归零）
	pendingBusiness int  // 已进 Output 未下行的业务字节
	firstFlushed    bool // 首帧已即时 flush
	committed       bool // 实际底层已写头/字节
	businessSent    bool // 业务帧真实下行
	writeFailed     bool // 真实 I/O 失败
	selfCanceled    bool // writeFailed 由 Output 自身取消上游 ctx 引发（非客户端先取消）
	finished        bool // 禁一切写
	released        bool // 已归还池（Release 幂等）
	emptyHeartbeat  bool // 心跳只写空分隔符
	writeExpired    bool // watcher writes; Release reads only after join
	lastErr         error

	flushBytes    int
	interval      time.Duration
	ctx           context.Context
	cancel        context.CancelFunc
	nextHeartbeat time.Time

	stopCh  chan struct{}
	timerWG sync.WaitGroup

	stopWatch    chan struct{}
	watchWG      sync.WaitGroup
	writeTimeout time.Duration
	writeTimer   *time.Timer
	writeEpoch   time.Time
	writeStamp   int64
	inFlight     atomic.Int64 // 0 = idle, positive = current write stamp, writeClaimed = watcher won
}

// outputPool 池化 Output 本体（含写缓冲与状态），使 Interval<=0 路径相对迁移前零新增
// 分配。归还前 StopTimer 已汇合、缓冲引用已解除。
var outputPool = sync.Pool{New: func() any { return &Output{bw: bufio.NewWriterSize(nil, 4096)} }}

// NewOutput 构造一个下行 Output（复用池）。w 为真实 wire；interval<=0 关闭通用
// 定时保活。未启用保活和 WriteTimeout 时不建 timer/goroutine。
func NewOutput(w http.ResponseWriter, interval time.Duration, opts OutputOptions) *Output {
	o := outputPool.Get().(*Output)
	o.w = w
	o.bw.Reset(w)
	o.pending = 0
	o.pendingBusiness = 0
	o.firstFlushed = false
	o.committed = false
	o.businessSent = false
	o.writeFailed = false
	o.selfCanceled = false
	o.finished = false
	o.released = false
	o.emptyHeartbeat = opts.EmptyHeartbeat
	o.lastErr = nil
	o.flushBytes = opts.FlushBytes
	if o.flushBytes <= 0 {
		o.flushBytes = 4096
	}
	o.interval = interval
	o.ctx = opts.Ctx
	o.cancel = opts.Cancel
	o.writeTimeout = opts.WriteTimeout
	if o.writeTimeout > 0 {
		o.writeEpoch = time.Now()
		o.startDeadlineWatcher(o.ctx)
	}
	o.nextHeartbeat = time.Time{}
	o.stopCh = nil
	if interval > 0 {
		o.stopCh = make(chan struct{})
		o.timerWG.Add(1)
		go o.heartbeatLoop(o.stopCh)
	}
	return o
}

// The ordinary relay owns this watcher until its terminal drain. With a write
// budget Output owns it until sealed or released, including writes after StopTimer.
func (o *Output) startDeadlineWatcher(ctx context.Context) {
	o.stopWatch = make(chan struct{})
	o.watchWG.Add(1)
	go o.watchDeadline(ctx)
}

func (o *Output) stopWatcher() {
	close(o.stopWatch)
	o.joinWatcher()
}

// Only the owner joins, outside mu. Keep the stop signal until the watcher exits.
func (o *Output) joinWatcher() {
	o.watchWG.Wait()
	o.stopWatch = nil
}

// Never take mu: a stalled Write or Flush holds it. After breaking the write
// leave the deadline in place through net/http's final buffered flush.
func (o *Output) watchDeadline(ctx context.Context) {
	defer o.watchWG.Done()
	var done <-chan struct{}
	if ctx != nil {
		done = ctx.Done()
	}
	var tick <-chan time.Time
	timer := o.writeTimer
	if o.writeTimeout > 0 {
		// Only pool timers on the process monotonic clock. A synctest
		// timer channel belongs to its clock and cannot cross bubbles.
		if o.writeEpoch == o.writeEpoch.Round(0) {
			timer = time.NewTimer(time.Second)
		} else if timer == nil {
			timer = time.NewTimer(time.Second)
			o.writeTimer = timer
		} else {
			timer.Reset(time.Second)
		}
		defer timer.Stop()
		tick = timer.C
	}
	for {
		select {
		case <-o.stopWatch:
			return
		case <-done:
			// Both signals may be ready. After this check, sealing must
			// wait for the setter. A claimed tick already owns that right.
			if o.writeTimeout > 0 {
				select {
				case <-o.stopWatch:
					return
				default:
				}
			}
		case <-tick:
			if !o.claimExpired(o.inFlight.Load()) {
				timer.Reset(time.Second)
				continue
			}
			// Settle the upstream cause before waking the writer: it can
			// return after the stream budget even when this timeout won.
			if o.cancel != nil {
				o.cancel()
			}
		}
		o.writeExpired = http.NewResponseController(o.w).SetWriteDeadline(time.Now()) == nil
		return
	}
}

// Stamp only the outer write. Strictly advancing even on the same clock tick
// prevents a stale sample from claiming a later write (zero is reserved).
func (o *Output) beginWriteLocked() {
	o.writeStamp = max(o.writeStamp+1, time.Since(o.writeEpoch).Nanoseconds()+1)
	o.inFlight.Store(o.writeStamp)
}

const writeClaimed = -1

func (o *Output) claimExpired(stamp int64) bool {
	return stamp > 0 && time.Since(o.writeEpoch)-time.Duration(stamp-1) >= o.writeTimeout &&
		(o.ctx == nil || o.ctx.Err() == nil) && o.inFlight.CompareAndSwap(stamp, writeClaimed)
}

func (o *Output) endWriteLocked(err *error) {
	if o.inFlight.CompareAndSwap(o.writeStamp, 0) {
		return
	}
	// A writer can report success concurrently with SetWriteDeadline.
	// Wire accounting is already settled; do not allow another write.
	if *err == nil {
		*err = context.DeadlineExceeded
		o.failLocked(*err)
	}
	o.inFlight.Store(0)
}

// heartbeatLoop 定时保活：每到点持 mu 复核（now>=nextHeartbeat 且未写失败/未
// finish）才写。stopCh 关闭即退出（StopTimer 汇合）。
func (o *Output) heartbeatLoop(stop chan struct{}) {
	defer o.timerWG.Done()
	t := time.NewTimer(o.interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			o.fireHeartbeat()
			t.Reset(o.interval)
		}
	}
}

// fireHeartbeat 到点持 mu 复核后写心跳。
func (o *Output) fireHeartbeat() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.finished || o.writeFailed {
		return
	}
	if time.Now().Before(o.nextHeartbeat) {
		return
	}
	o.writeHeartbeatLocked()
}

// WriteFrame 完整帧同步消费/复制进自有写缓冲（不必已可见）。返回是否写入及
// 错误。映射帧复用切片由 Mapper 返回前复制（见 relay）。finished/writeFailed
// 后拒绝写。
func (o *Output) WriteFrame(frame []byte) (ok bool, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.finished || o.writeFailed {
		return false, nil
	}
	if len(frame) == 0 {
		return false, nil
	}
	// 提交态在真实底层写前置位：帧超过缓冲余量时 bufio 会经底层 Write 直写
	//（首帧即隐式提交 200）。业务字节按「真正到达底层写边界」核算——不得把
	// bufio.Write 的 n 当作已下行（大帧可能直写底层，小帧仅入缓冲）。
	buffered := o.bw.Buffered()
	auto := len(frame) > o.bw.Available()
	if o.writeTimeout > 0 && (auto || !o.firstFlushed || o.pending+len(frame) >= o.flushBytes) {
		o.beginWriteLocked()
		defer func() {
			o.endWriteLocked(&err)
			ok = err == nil
		}()
	}
	if auto {
		o.committed = true
	}
	n, err := o.bw.Write(frame)
	if n > 0 {
		o.pending += n
	}
	// 任何返回路径先结算：缓冲余量不足时 bufio 会先隐式 flush 既有业务字节再接受
	// 本次字节，该隐式 flush 可能已部分下行并返错——无论 n 是否为零、err 是否非
	// nil，都须按「操作前缓冲 + 本次接受字节 − 操作后缓冲」结清真实下行业务字节。
	// 写缓冲在此调用点恒为业务字节，故 business == wire == buffered + n。
	o.settleWireLocked(buffered+n, buffered+n, o.bw.Buffered())
	if err != nil {
		o.failLocked(err)
		return false, err
	}
	if !o.firstFlushed {
		o.firstFlushed = true
		// 首事件立即 flush，保证首字节延迟；不重置 pending——首事件字节仍计入
		// 阈值，后续小事件可叠加触发一次批量 flush。
		if err := o.flushNoResetLocked(); err != nil {
			return false, err
		}
		return true, nil
	}
	if o.pending >= o.flushBytes {
		if err := o.flushLocked(); err != nil {
			return false, err
		}
	}
	return true, nil
}

// Heartbeat 按构造时的选项写保活字节；成功可见后更新 nextHeartbeat。到点外的显式
// 调用（images SDK 驱动）也走此路径。finished/writeFailed 后拒绝写。
func (o *Output) Heartbeat() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.finished || o.writeFailed {
		return nil
	}
	return o.writeHeartbeatLocked()
}

// writeHeartbeatLocked 独立心跳写：先排空残余业务（使心跳字节不与业务字节混批）
// → 写保活字节 → flush → 结算（businessBefore 恒为 0，心跳字节不计业务）→ 重置
// nextHeartbeat。flush 失败不得视为可见成功（不更新 nextHeartbeat）。须持 mu。
func (o *Output) writeHeartbeatLocked() (err error) {
	if o.writeTimeout > 0 {
		o.beginWriteLocked()
		defer o.endWriteLocked(&err)
	}
	// 心跳字节不计业务：先排空残余业务（若有），使本次心跳写入即便触发隐式 flush
	// 也不含业务字节，业务/心跳字节在结算时界限分明。
	if o.bw.Buffered() > 0 {
		if err := o.flushLocked(); err != nil {
			return err // flushLocked 内部已 failLocked
		}
	}
	// 排空后缓冲应为空；仍以实测 businessBefore（FIFO 前端）结算，防御性正确。
	businessBefore := o.bw.Buffered()
	frame := heartbeatFrame
	if o.emptyHeartbeat {
		frame = "\n\n"
	}
	n, err := o.bw.WriteString(frame)
	o.settleWireLocked(businessBefore, businessBefore+n, o.bw.Buffered())
	if err != nil {
		o.failLocked(err)
		return err
	}
	o.committed = true
	err = o.bw.Flush()
	o.settleWireLocked(businessBefore, businessBefore+n, o.bw.Buffered())
	if err != nil {
		o.failLocked(err)
		return err
	}
	if err := o.flushWireLocked(); err != nil {
		o.failLocked(err)
		return err
	}
	o.pending = 0
	o.nextHeartbeat = time.Now().Add(o.interval)
	return nil
}

// Commit 写 SSE 头三件套 + WriteHeader(200)；committed 在实际上层回调前置位；
// flush 失败即失败（不更新可见性）。
func (o *Output) Commit() (err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.finished || o.writeFailed || o.committed {
		return nil
	}
	SetSSEHeaders(o.w.Header())
	if o.writeTimeout > 0 {
		o.beginWriteLocked()
		defer o.endWriteLocked(&err)
	}
	o.committed = true
	o.w.WriteHeader(http.StatusOK)
	if err := o.flushWireLocked(); err != nil {
		o.failLocked(err)
		return err
	}
	if o.interval > 0 {
		o.nextHeartbeat = time.Now().Add(o.interval)
	}
	return nil
}

// WriteError 写终态错误帧（须已提交且未写失败/未 finish）。写成功后关闭写
// 生命周期（此后业务帧/心跳不得再写）、结算缓冲业务状态。写 deadline 已失效
// （ctx 已取消/超时）时禁补写。
func (o *Output) WriteError(frame []byte) (err error) {
	o.mu.Lock()
	flushed := false
	defer func() {
		// endWriteLocked runs first: even a successful Flush can lose
		// to a claimed timeout. Neither a no-op nor a panic sealed the wire.
		seal := flushed && err == nil
		if seal {
			o.sealLocked()
		}
		o.mu.Unlock()
		if seal && o.writeTimeout > 0 {
			o.joinWatcher()
		}
	}()
	if o.finished || o.writeFailed || !o.committed {
		return nil
	}
	if o.ctx != nil && o.ctx.Err() != nil {
		// 写 deadline 已失效（取消/总超时后 relay 设立即过期写 deadline）：
		// 不承诺 SSE error 必达，禁补写。
		return nil
	}
	if o.writeTimeout > 0 {
		o.beginWriteLocked()
		defer o.endWriteLocked(&err)
	}
	// 错误帧字节不计业务：先排空残余业务（若有），使错误帧写入即便触发隐式 flush
	// 也不含业务字节。
	if o.bw.Buffered() > 0 {
		if err := o.flushLocked(); err != nil {
			return err // flushLocked 内部已 failLocked
		}
	}
	businessBefore := o.bw.Buffered() // 排空后应为 0；防御性实测
	n, werr := o.bw.Write(frame)
	o.settleWireLocked(businessBefore, businessBefore+n, o.bw.Buffered())
	if werr != nil {
		o.failLocked(werr)
		return werr
	}
	o.committed = true
	err = o.bw.Flush()
	o.settleWireLocked(businessBefore, businessBefore+n, o.bw.Buffered())
	if err != nil {
		o.failLocked(err)
		return err
	}
	if err := o.flushWireLocked(); err != nil {
		o.failLocked(err)
		return err
	}
	o.pending = 0
	flushed = true
	return nil
}

// DrainFlush flush-on-drain：即将从上游读（可能阻塞）之前调用，flush 已写入
// 的完整帧（同一读批多帧 = 一次写系统调用）。空 pending / 已 finish / 写失败为
// no-op（禁写一致）。
func (o *Output) DrainFlush() (err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.finished || o.writeFailed {
		return nil
	}
	if o.pending <= 0 {
		return nil
	}
	if o.bw.Buffered() == 0 {
		// 字节已由首帧即时 flush 写出，仅清账不再触发空 Flush。
		o.pending = 0
		return nil
	}
	if o.writeTimeout > 0 {
		o.beginWriteLocked()
		defer o.endWriteLocked(&err)
	}
	return o.flushLocked()
}

// StopTimer 停定时器并在 mu 外汇合在途回调（幂等；之后仍允许终态写）。
func (o *Output) StopTimer() {
	o.mu.Lock()
	ch := o.stopCh
	o.stopCh = nil
	o.mu.Unlock()
	if ch == nil {
		return
	}
	close(ch)
	o.timerWG.Wait()
}

// Publish the stop with the write barrier. Relay owns the unbudgeted watcher.
func (o *Output) sealLocked() {
	o.finished = true
	if o.writeTimeout > 0 && o.stopWatch != nil {
		close(o.stopWatch)
	}
}

// Finish ends all writes without flushing. The owner may still inspect delivery
// state until Release, but cancellation can no longer expire the wire.
func (o *Output) Finish() {
	o.StopTimer()
	o.mu.Lock()
	o.sealLocked()
	o.mu.Unlock()
	if o.writeTimeout > 0 && o.stopWatch != nil {
		o.joinWatcher()
	}
}

// Release 归还 Output 到池（先 StopTimer/Finish 语义；解除 wire/缓冲引用）。
func (o *Output) Release() { o.ReleaseAndReportDeadline() }

// ReleaseAndReportDeadline 替代 Release，同时返回 watcher 是否已成功设置立即过期的
// 写期限。续用同一 wire 时不可重置。两种释放方式归池后都不得再访问该 Output。
func (o *Output) ReleaseAndReportDeadline() bool {
	o.StopTimer()
	o.mu.Lock()
	if o.released {
		o.mu.Unlock()
		return false
	}
	o.released = true
	o.finished = true
	if o.stopWatch != nil { // also a plain relay that panicked before stopWatcher
		o.mu.Unlock()
		o.stopWatcher()
		o.mu.Lock()
	}
	if o.writeTimeout > 0 {
		o.writeEpoch = time.Time{}
		o.writeStamp, o.writeTimeout = 0, 0
		o.inFlight.Store(0)
	}
	o.bw.Reset(nil)
	o.w = nil
	o.ctx = nil
	o.cancel = nil
	o.pending = 0
	o.pendingBusiness = 0
	expired := o.writeExpired
	o.writeExpired = false
	o.mu.Unlock()
	outputPool.Put(o)
	return expired
}

// Committed 报告响应头/字节是否已实际下行。
func (o *Output) Committed() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.committed
}

// BusinessFrameSent 报告业务帧是否已真实下行（心跳不计）。
func (o *Output) BusinessFrameSent() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.businessSent
}

// WriteFailed 报告是否已发生真实 I/O 失败。
func (o *Output) WriteFailed() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.writeFailed
}

// SelfCanceled 报告 writeFailed 是否由 Output 自身取消上游 ctx 引发（区别于
// 客户端先取消）。Relay 据此优先返回保存的 I/O 错、出口判定据此归写失败。
func (o *Output) SelfCanceled() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.selfCanceled
}

// IOErr 返回首个真实 I/O 错误（若有）。
func (o *Output) IOErr() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.lastErr
}

// failLocked 记录首个 I/O 错误、置 writeFailed 并取消上游 ctx。selfCanceled
// 语义不依赖 cancel 是否非 nil：只要写失败发生在 ctx 仍存活（或 ctx 未知）时，
// 即视为「Output 自身引发的写失败」（区别于客户端先取消），据此 Relay 可安全
// 优先返回保存的 I/O 错而无需等待 cancel 回灌。须持 mu。
func (o *Output) failLocked(err error) {
	if o.writeFailed {
		return
	}
	o.writeFailed = true
	if o.lastErr == nil {
		o.lastErr = err
	}
	if o.inFlight.Load() == writeClaimed {
		o.selfCanceled = true // watcher owns cancellation at the claim, not on write return
		return
	}
	if o.ctx == nil || o.ctx.Err() == nil {
		o.selfCanceled = true
	}
	if o.cancel != nil {
		o.cancel()
	}
}

// flushWireLocked 触发真实 wire flush；无 Flusher 的旧兼容 writer 的
// ErrNotSupported 视为无需 flush（不算失败）。须持 mu。
func (o *Output) flushWireLocked() error {
	err := FlushWriter(o.w)
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

// settleWireLocked 于底层写边界核算业务下行：businessBuffered 为本次 flush 前
// 缓冲内的业务字节数（缓冲恒以业务字节打头），wireBuffered 为缓冲总字节数
// （业务 + 本次追加的心跳/错误帧），after 为 flush 后剩余缓冲字节数。真正下行
// 字节 = wireBuffered − after；其中业务部分 = min(wired, businessBuffered)
// （FIFO——业务字节先于尾部的心跳/错误帧下行）。据此更新 businessSent（真实
// 下行事实，部分写失败也保留）与 pendingBusiness（未下行字节）。须持 mu。
func (o *Output) settleWireLocked(businessBuffered, wireBuffered, after int) {
	wired := wireBuffered - after
	businessWired := min(wired, businessBuffered)
	if businessWired > 0 {
		o.businessSent = true
	}
	remain := max(businessBuffered-businessWired, 0)
	o.pendingBusiness = remain
}

// flushLocked 批量 flush（阈值/drain/结束残余触发）：pending>0 时 flush +
// wire flush，按底层写边界结算业务下行并重置 nextHeartbeat。flush 失败不得
// 视为可见成功（不更新 nextHeartbeat）。
func (o *Output) flushLocked() error {
	if o.pending <= 0 {
		return nil
	}
	o.committed = true
	buffered := o.bw.Buffered()
	err := o.bw.Flush()
	o.settleWireLocked(buffered, buffered, o.bw.Buffered())
	if err != nil {
		o.failLocked(err)
		return err
	}
	if err := o.flushWireLocked(); err != nil {
		o.failLocked(err)
		return err
	}
	if o.interval > 0 {
		o.nextHeartbeat = time.Now().Add(o.interval)
	}
	o.pending = 0
	return nil
}

// flushNoResetLocked 只 flush 不重置 pending：首事件 latency flush 专用。
func (o *Output) flushNoResetLocked() error {
	o.committed = true
	buffered := o.bw.Buffered()
	err := o.bw.Flush()
	o.settleWireLocked(buffered, buffered, o.bw.Buffered())
	if err != nil {
		o.failLocked(err)
		return err
	}
	if err := o.flushWireLocked(); err != nil {
		o.failLocked(err)
		return err
	}
	if o.interval > 0 {
		o.nextHeartbeat = time.Now().Add(o.interval)
	}
	return nil
}
