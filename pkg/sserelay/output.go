// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sserelay

import (
	"bufio"
	"context"
	"errors"
	"io"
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

// Delivery 是本次输出的单调交付进度。正字节以底层 writer 接受为准，不是客户端确认。
type Delivery uint8

const (
	DeliveryNone     Delivery = iota
	DeliveryEnvelope          // 已提交或可能已隐式写头；心跳和合成错误至多到此
	DeliveryPrelude           // 至少一个前导字节
	DeliveryBusiness          // 至少一个业务字节
)

// OutputState 是同一次锁内读取的交付、写失败及取消归属。
type OutputState struct {
	Delivery                  Delivery
	WriteFailed, SelfCanceled bool
	DownstreamIOError         bool // 实际写或刷新失败，不含合成的写超时
	WriteBudgetClaimed        bool // watcher 赢得本次连续写；可与真实写错并存
	IOErr                     error
	BusinessBytes             int64 // 底层 writer 实际接受的业务段字节，不含前导和信封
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

	mu               sync.Mutex
	state            OutputState
	pending          int         // 同类阈值累计；首业务即时 flush 不清零
	segment          Delivery    // 待 wire flush 的唯一类别（含绕过 bufio 的大帧）
	finished         bool        // 禁一切写
	released         bool        // 已归还池（Release 幂等）
	emptyHeartbeat   bool        // 心跳只写空分隔符
	writeExpired     bool        // watcher writes; read only after join
	heartbeatPending bool        // 有写预算时，等 endWriteLocked 赢过 watcher 再重置保活
	through          bool        // under mu: subsequent wire calls need the idle token
	tailIdle         atomic.Bool // after WriteThrough, claimed by cancellation or the next wire call

	flushBytes    int
	interval      time.Duration
	ctx           context.Context
	relayCtx      context.Context // under mu: only a borrowed, distinct ordinary relay signal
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
	o.finished = false
	o.released = false
	o.emptyHeartbeat = opts.EmptyHeartbeat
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
// budget Output owns it through the final write (successful WriteError, Finish
// or Release), including writes after StopTimer.
func (o *Output) startDeadlineWatcher(ctx context.Context) {
	o.stopWatch = make(chan struct{})
	o.watchWG.Add(1)
	go o.watchDeadline(ctx)
}

// Only the owner joins, outside mu. Keep the stop signal until the watcher exits.
func (o *Output) joinWatcher() {
	o.watchWG.Wait()
	o.stopWatch = nil
}

// Only the ordinary watcher ends with the relay. Drop its borrowed signal at
// the final snapshot, before a caller can perform a separate final write.
func (o *Output) endRelay() OutputState {
	if o.writeTimeout <= 0 {
		close(o.stopWatch)
		o.joinWatcher()
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.writeTimeout <= 0 && (o.relayCtx != nil || o.state.Delivery == DeliveryNone) {
		// Revocation before handback is final. Removing the watcher must
		// not turn a denied first frame into a standalone write on drain.
		o.finished = o.finished || o.checkWriteLocked() != nil
		o.relayCtx = nil
	}
	return o.state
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
			// A flushed terminal still needs net/http's final chunk. Retire
			// without expiring the wire only if no tail I/O won the token.
			if o.tailIdle.CompareAndSwap(true, false) {
				return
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

// 跨写边界复核写权。外部 ctx 失效不是 I/O 错，watcher 认领则由 endWriteLocked 定案。
func (o *Output) checkWriteLocked() error {
	if o.writeTimeout > 0 && o.inFlight.Load() == writeClaimed {
		return context.DeadlineExceeded
	}
	if o.relayCtx != nil {
		if err := checkCancel(o.relayCtx); err != nil {
			return err
		}
	}
	if o.ctx != nil {
		return checkCancel(o.ctx)
	}
	return nil
}

func (o *Output) endWriteLocked(err *error) {
	if o.inFlight.CompareAndSwap(o.writeStamp, 0) {
		if *err == nil && o.heartbeatPending {
			o.nextHeartbeat = time.Now().Add(o.interval)
		}
	} else {
		// 即便 Write/Flush 晚到成功或已看到 watcher 发出的取消，也是写超时。
		// 但不能覆盖 writer 自己返回的真实错误；两种证据可并存。
		o.state.WriteBudgetClaimed = true
		if !o.state.WriteFailed {
			*err = context.DeadlineExceeded
			o.failLocked(*err, false)
		}
		o.inFlight.Store(0)
	}
	o.heartbeatPending = false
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
	if o.finished || o.state.WriteFailed {
		return
	}
	if time.Now().Before(o.nextHeartbeat) {
		return
	}
	o.writeHeartbeatLocked()
}

// WriteFrame 同步消费一个业务帧；ok 表示已接受（可能只进了自有缓冲），不是已刷新。
func (o *Output) WriteFrame(frame []byte) (ok bool, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.finished || o.state.WriteFailed || len(frame) == 0 {
		return false, nil
	}
	// A canceled first flush can leave a business segment without delivering
	// a byte. Until first delivery, every frame still needs the wire guard.
	mayWrite := o.state.Delivery < DeliveryBusiness || len(frame) > o.bw.Available() || o.pending+len(frame) >= o.flushBytes
	if !mayWrite && o.segment == DeliveryBusiness {
		_, err = o.bufferLocked(frame)
		if err != nil {
			o.failLocked(err, true)
		}
		return err == nil, err
	}
	if o.writeTimeout > 0 && mayWrite {
		o.beginWriteLocked()
		defer func() {
			o.endWriteLocked(&err)
			ok = err == nil
		}()
	}
	_, err = o.writeBusinessLocked(frame, false)
	return err == nil, err
}

// writeBatch 按序同步消费前导槽和借用的当前帧。同一把锁、同一段写预算，
// 不逐槽刷新。flushed 只确认本帧也已成功刷新，不借用之前的交付进度。
func (o *Output) writeBatch(staged [][]byte, current []byte, action FrameAction) (flushed bool, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch action {
	case Publish, Hold, Write, WriteThrough:
	default:
		return false, errors.New("sserelay: invalid write action")
	}
	if o.finished || o.state.WriteFailed || len(current) == 0 {
		return false, nil
	}
	if o.writeTimeout > 0 {
		o.beginWriteLocked()
		defer func() {
			o.endWriteLocked(&err)
			flushed = flushed && err == nil
		}()
	}
	if err := o.checkWriteLocked(); err != nil {
		return false, err
	}
	for _, frame := range staged {
		if err := o.appendLocked(frame, DeliveryPrelude); err != nil {
			return false, err
		}
	}
	if action == Write || action == WriteThrough {
		flushed, err = o.writeBusinessLocked(current, action == WriteThrough)
		if action == WriteThrough && flushed {
			o.through = true
			o.tailIdle.Store(true)
			err = o.checkWriteLocked() // cancellation may have won before publication
		}
		return flushed && err == nil, err
	}
	if err := o.appendLocked(current, DeliveryPrelude); err != nil {
		return false, err
	}
	if action == Hold && o.pending < o.flushBytes {
		return false, nil
	}
	err = o.flushLocked(false)
	return err == nil, err
}

func (o *Output) writeBusinessLocked(frame []byte, through bool) (bool, error) {
	first := o.state.Delivery < DeliveryBusiness
	if err := o.appendLocked(frame, DeliveryBusiness); err != nil {
		return false, err
	}
	if !first && !through && o.pending < o.flushBytes {
		return false, nil
	}
	err := o.flushLocked(first)
	return err == nil, err
}

// Heartbeat 按构造时的选项写保活字节；成功可见后更新 nextHeartbeat。到点外的显式
// 调用（images SDK 驱动）也走此路径。finished/writeFailed 后拒绝写。
func (o *Output) Heartbeat() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.finished || o.state.WriteFailed {
		return nil
	}
	return o.writeHeartbeatLocked()
}

// 心跳单独刷新，不占首业务即时刷新资格。
func (o *Output) writeHeartbeatLocked() (err error) {
	if o.writeTimeout > 0 {
		o.beginWriteLocked()
		defer o.endWriteLocked(&err)
	}
	if o.segment != DeliveryNone {
		if err := o.flushLocked(false); err != nil {
			return err
		}
	}
	frame := heartbeatFrame
	if o.emptyHeartbeat {
		frame = "\n\n"
	}
	o.segment = DeliveryEnvelope
	if _, err := o.bw.WriteString(frame); err != nil {
		o.failLocked(err, true)
		return err
	}
	return o.flushLocked(false)
}

// Commit 写 SSE 头三件套 + WriteHeader(200)；committed 在实际上层回调前置位；
// flush 失败即失败（不更新可见性）。
func (o *Output) Commit() (err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.finished || o.state.WriteFailed || o.state.Delivery != DeliveryNone {
		return nil
	}
	SetSSEHeaders(o.w.Header())
	if o.writeTimeout > 0 {
		o.beginWriteLocked()
		defer o.endWriteLocked(&err)
	}
	if err := o.beforeWireLocked(); err != nil {
		return err
	}
	o.w.WriteHeader(http.StatusOK)
	_, err = o.flushWireLocked(false)
	return err
}

// WriteBoundedError is the final owner's WriteError after Relay has returned.
// A live write-budget watcher keeps sole ownership. For an ordinary relay the
// watcher has joined, so install a one-write deadline unless an earlier guard
// is already armed. Legacy writers without deadline support remain unbounded.
func (o *Output) WriteBoundedError(frame []byte, limit time.Duration, armed time.Time) error {
	if len(frame) == 0 {
		return nil
	}
	installed, err := o.boundFinalWrite(limit, armed)
	if err != nil {
		return err
	}
	if !installed.IsZero() && !time.Now().Before(installed) {
		return context.DeadlineExceeded // the setter itself consumed the budget
	}
	flushed, err := o.writeError(frame)
	if err != nil || !flushed || installed.IsZero() {
		return err
	}
	// A local guard must not truncate net/http's terminating chunk during
	// later cleanup. Never revive an expired wire or remove a borrowed guard.
	if o.ctx != nil && o.ctx.Err() != nil {
		return o.ctx.Err()
	}
	if !time.Now().Before(installed) {
		return context.DeadlineExceeded
	}
	return http.NewResponseController(o.w).SetWriteDeadline(armed)
}

// A nonzero result identifies only a deadline installed by this call.
func (o *Output) boundFinalWrite(limit time.Duration, armed time.Time) (time.Time, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.finished || o.state.WriteFailed || o.state.Delivery == DeliveryNone {
		return time.Time{}, io.ErrClosedPipe
	}
	if err := o.checkWriteLocked(); err != nil {
		return time.Time{}, err
	}
	now := time.Now()
	deadline := now.Add(limit)
	if o.ctx != nil {
		if d, ok := o.ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
	}
	if !deadline.After(now) || !armed.IsZero() && !armed.After(now) {
		return time.Time{}, context.DeadlineExceeded
	}
	if o.writeTimeout > 0 {
		return time.Time{}, nil // writeExpired still belongs to the watcher
	}
	if o.writeExpired {
		return time.Time{}, context.DeadlineExceeded
	}
	if !armed.IsZero() && !deadline.Before(armed) {
		return time.Time{}, nil
	}
	err := http.NewResponseController(o.w).SetWriteDeadline(deadline)
	if err == http.ErrNotSupported || errors.Unwrap(err) == http.ErrNotSupported {
		return time.Time{}, nil
	}
	return deadline, err
}

// WriteError 写非空终态错误帧（须已提交且未写失败/未 finish）。成功后禁写并
// 汇合写预算 watcher，防止清理期间的取消截断最终分块。空帧、不可写或 ctx
// 已取消/超时时不补写，同样返回 nil。
func (o *Output) WriteError(frame []byte) error {
	_, err := o.writeError(frame)
	return err
}

func (o *Output) writeError(frame []byte) (flushed bool, err error) {
	o.mu.Lock()
	accepted := false
	defer func() {
		// endWriteLocked 先裁决 watcher 是否抢赢。空操作和 panic 都不是终写成功。
		final := accepted && err == nil
		flushed = flushed && final
		join := final && o.sealLocked()
		o.mu.Unlock()
		if join {
			o.joinWatcher()
		}
	}()
	if o.finished || o.state.WriteFailed || o.state.Delivery == DeliveryNone || len(frame) == 0 {
		return false, nil
	}
	if o.ctx != nil && o.ctx.Err() != nil {
		// 写 deadline 已失效（取消/总超时后 relay 设立即过期写 deadline）：
		// 不承诺 SSE error 必达，禁补写。
		return false, nil
	}
	if o.writeTimeout > 0 {
		o.beginWriteLocked()
		defer o.endWriteLocked(&err)
	}
	// 先将此前可交付的内容完整刷出；错误组本身不推进交付。
	if o.segment != DeliveryNone {
		if err := o.flushLocked(false); err != nil {
			return false, err
		}
	}
	if err := o.appendLocked(frame, DeliveryEnvelope); err != nil {
		return false, err
	}
	flushed, err = o.flushResultLocked(false, true)
	accepted = err == nil
	return flushed, err
}

// DrainFlush flush-on-drain：即将从上游读（可能阻塞）之前调用，flush 已写入
// 的完整帧（同一读批多帧 = 一次写系统调用）。空 pending / 已 finish / 写失败为
// no-op（禁写一致）。
func (o *Output) DrainFlush() error { return o.drainFlush(nil) }

// The first drain precedes the first Read. Borrow the ordinary watcher's
// distinct signal under this existing lock, even when a heartbeat is active.
func (o *Output) drainFlush(borrow context.Context) (err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if borrow != nil {
		o.relayCtx = borrow
	}
	if o.finished || o.state.WriteFailed {
		return nil
	}
	if o.segment == DeliveryNone {
		// 首业务即时刷新后仅有阈值累计，不再空刷。直写则仍有待刷新类别。
		o.pending = 0
		return nil
	}
	if o.writeTimeout > 0 {
		o.beginWriteLocked()
		defer o.endWriteLocked(&err)
	}
	return o.flushLocked(false)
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

// Publish stop with the write barrier and report whether the owner must join.
// Relay owns the ordinary watcher unless Release cleans up a panic exit.
func (o *Output) sealLocked() bool {
	o.finished = true
	if o.stopWatch == nil || o.writeTimeout <= 0 && !o.released {
		return false
	}
	close(o.stopWatch)
	return true
}

// Finish ends all writes without flushing. The owner may still inspect delivery
// state until Release, but cancellation can no longer expire the wire.
func (o *Output) Finish() {
	o.StopTimer()
	o.mu.Lock()
	join := o.sealLocked()
	o.mu.Unlock()
	if join {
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
	if o.sealLocked() {
		o.mu.Unlock()
		o.joinWatcher()
		o.mu.Lock()
	}
	if o.writeTimeout > 0 {
		o.writeEpoch = time.Time{}
		o.writeStamp, o.writeTimeout = 0, 0
		o.inFlight.Store(0)
	}
	o.bw.Reset(nil)
	o.w = nil
	o.ctx, o.relayCtx = nil, nil // also clear the borrowed signal on a panic exit
	o.cancel = nil
	o.pending = 0
	o.state = OutputState{}
	o.segment = DeliveryNone
	if o.through {
		o.tailIdle.Store(false)
		o.through = false
	}
	expired := o.writeExpired
	o.writeExpired = false
	o.mu.Unlock()
	outputPool.Put(o)
	return expired
}

// State 返回一个一致快照。读最终状态前须先汇合心跳，归池后不可调用。
func (o *Output) State() OutputState {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.state
}

// Committed 报告响应是否已提交（包括可能发生的隐式写头）。
func (o *Output) Committed() bool { return o.State().Delivery != DeliveryNone }

// BusinessFrameSent 报告是否已有业务正字节下行，前导和心跳不计。
func (o *Output) BusinessFrameSent() bool { return o.State().Delivery == DeliveryBusiness }

// WriteFailed 报告是否已发生写失败。
func (o *Output) WriteFailed() bool { return o.State().WriteFailed }

// SelfCanceled 区分写失败引发的取消与客户端先取消。
func (o *Output) SelfCanceled() bool { return o.State().SelfCanceled }

// IOErr 返回首个写失败（含写预算认领时合成的超期错误）。
func (o *Output) IOErr() error { return o.State().IOErr }

// failLocked 记录首个写失败、置 writeFailed 并取消上游 ctx。selfCanceled
// 语义不依赖 cancel 是否非 nil：只要写失败发生在 ctx 仍存活（或 ctx 未知）时，
// 即视为「Output 自身引发的写失败」（区别于客户端先取消），据此 Relay 可安全
// 优先返回保存的 I/O 错而无需等待 cancel 回灌。须持 mu。
func (o *Output) failLocked(err error, downstreamIO bool) {
	if o.state.WriteFailed {
		return
	}
	o.state.WriteFailed = true
	o.state.DownstreamIOError = downstreamIO
	o.state.IOErr = err
	if o.inFlight.Load() == writeClaimed {
		o.state.SelfCanceled = true // watcher owns cancellation at the claim, not on write return
		return
	}
	if o.ctx == nil || o.ctx.Err() == nil {
		o.state.SelfCanceled = true
	}
	if o.cancel != nil {
		o.cancel()
	}
}

// bufferLocked counts only bufio acceptance, not delivery to the wire.
func (o *Output) bufferLocked(frame []byte) (int, error) {
	n, err := o.bw.Write(frame)
	o.pending += n
	return n, err
}

// appendLocked 保证 bufio 始终只有一类字节。换段仅排空 bufio，前导和首业务可共用 wire flush。
func (o *Output) appendLocked(frame []byte, kind Delivery) error {
	if o.segment != DeliveryNone && o.segment != kind {
		if err := o.drainBufferLocked(); err != nil {
			return err
		}
		// 前导阻塞写即便晚到成功，也不能在已失权时启动业务。
		if err := o.checkWriteLocked(); err != nil {
			return err
		}
		o.pending = 0
	}
	o.segment = kind
	before := o.bw.Buffered()
	var n int
	var err error
	if len(frame) > o.bw.Size() {
		// 自己直写：bufio 在底层短写且未返错时会重试，不能越过写权边界。
		if err := o.drainBufferLocked(); err != nil {
			return err
		}
		before = 0
		if err := o.beforeWireLocked(); err != nil {
			return err
		}
		n, err = o.w.Write(frame)
		o.pending += n
		if n < len(frame) && err == nil {
			err = io.ErrShortWrite
		}
	} else {
		if len(frame) > o.bw.Available() {
			if err := o.beforeWireLocked(); err != nil {
				return err
			}
		}
		n, err = o.bufferLocked(frame)
	}
	return o.settleWireLocked(before+n, err)
}

// 单一类别下，真正接受量 = 操作前缓冲 + 当次接受 − 操作后缓冲。
// 隐式 flush 即使未接受新帧（n == 0）也可能已送出旧字节；先结算再处理错误。
func (o *Output) settleWireLocked(total int, err error) error {
	buffered := o.bw.Buffered()
	if total > buffered {
		if o.segment == DeliveryBusiness {
			o.state.BusinessBytes += int64(total - buffered)
		}
		if o.through {
			o.tailIdle.Store(true)
		}
		o.state.Delivery = max(o.state.Delivery, o.segment)
		if err == nil {
			return o.checkWriteLocked() // 直写或隐式写后，未必还有显式 flush。
		}
	}
	if err != nil {
		o.failLocked(err, true)
	}
	return err
}

// 只有无 watcher 的独立 WriteFrame 首写仍由 writer 返回真实成败。
// Relay 回调也可能撤销写权，首次物理写和后续写一样须在此复核。
func (o *Output) beforeWireLocked() error {
	if o.state.Delivery != DeliveryNone || o.segment != DeliveryBusiness || o.stopWatch != nil {
		if err := o.checkWriteLocked(); err != nil {
			return err
		}
	}
	if o.through && !o.tailIdle.CompareAndSwap(true, false) {
		return context.Canceled // watcher retired rather than expiring the idle wire
	}
	o.state.Delivery = max(o.state.Delivery, DeliveryEnvelope)
	return nil
}

func (o *Output) drainBufferLocked() error {
	before := o.bw.Buffered()
	if before == 0 {
		return nil
	}
	if err := o.beforeWireLocked(); err != nil {
		return err
	}
	return o.settleWireLocked(before, o.bw.Flush())
}

func (o *Output) flushLocked(keepPending bool) error {
	_, err := o.flushResultLocked(keepPending, false)
	return err
}

func (o *Output) flushResultLocked(keepPending, finalError bool) (bool, error) {
	if err := o.drainBufferLocked(); err != nil {
		return false, err
	}
	flushed, err := o.flushWireLocked(finalError)
	if err != nil {
		return false, err
	}
	o.segment = DeliveryNone
	if !keepPending {
		o.pending = 0
	}
	return flushed, nil
}

// An unsupported flush still accepts the bytes, but cannot prove that it is
// safe to retire a temporary wire deadline.
func (o *Output) flushWireLocked(finalError bool) (bool, error) {
	if err := o.beforeWireLocked(); err != nil {
		return false, err
	}
	// 只有 FlushWriter 的明确兼容哨兵可退化为接受全部字节；不能吞掉包装或联合写错。
	err := FlushWriter(o.w)
	if o.through {
		o.tailIdle.Store(true)
	}
	if err != nil && err != http.ErrNotSupported {
		o.failLocked(err, true)
		return false, err
	}
	if finalError && err == nil {
		// A completed notification needs no more I/O. External cancellation
		// cannot undo its last flush; endWriteLocked still arbitrates a claim.
		return true, nil
	}
	if err := o.checkWriteLocked(); err != nil {
		return false, err
	}
	if o.interval > 0 {
		if o.writeTimeout > 0 {
			o.heartbeatPending = true
		} else {
			o.nextHeartbeat = time.Now().Add(o.interval)
		}
	}
	return err == nil, nil
}
