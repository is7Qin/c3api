// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// 孤儿授信回收 worker 单测（spec temp-grant-reclaim W3 ①–⑦；**无 PG**：fake
// reclaimer 顶替仓储端口）。
//
// 同步纪律：不用 `time.Sleep` 掩盖竞态——同步一律走 channel 屏障 + watchdog
// （`awaitReclaimCalls` 只在 5s 内等不到时 FailNow，不是"等一会儿"）；读完
// 统计前用 `cancel()` + `Close()` 做**确定性收敛**（loopDone 关闭发生在本轮
// sweep 记账之后 ⇒ 发生后读 stats 无竞态）；时间相关的两条统计（成功/失败清零）
// 直接调 `sweep`（同步函数）避免 ticker 调度噪声。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/worker"
)

// reclaimResult fake 的一次调用结果（script 逐项消费；用完返回 (0,nil)）。
type reclaimResult struct {
	n   int64
	err error
}

// scriptedReclaimer 记录调用次数与 batchLimit 的 fake 端口；每次调用往 called
// 发一个 1-based 序号（屏障）。
type scriptedReclaimer struct {
	mu     sync.Mutex
	script []reclaimResult
	calls  int
	limits []int
	called chan int
}

func newScriptedReclaimer(script ...reclaimResult) *scriptedReclaimer {
	return &scriptedReclaimer{script: script, called: make(chan int, 64)}
}

func (r *scriptedReclaimer) ReclaimExpiredTempBalances(_ context.Context, batchLimit int) (int64, error) {
	r.mu.Lock()
	idx := r.calls
	r.calls++
	r.limits = append(r.limits, batchLimit)
	var res reclaimResult
	if idx < len(r.script) {
		res = r.script[idx]
	}
	r.mu.Unlock()
	r.called <- idx + 1
	return res.n, res.err
}

func (r *scriptedReclaimer) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *scriptedReclaimer) limitsSeen() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.limits...)
}

// awaitReclaimCalls 屏障等 n 次调用（超时只防死锁，不是"等一会儿"）。
func awaitReclaimCalls(t *testing.T, rec *scriptedReclaimer, n int, what string) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-rec.called:
		case <-time.After(5 * time.Second):
			require.FailNowf(t, "回收调用未发生", "%s：等第 %d 次调用超时（已收到 %d 次）", what, i+1, rec.callCount())
		}
	}
}

// startAndAwaitFirstSweep 启动 worker 并等第 n 次调用；返回 (cancel, closeFn)。
// closeFn 取消 ctx 并等 loop 退出（Close 幂等，重复调用安全）。
func startAndAwaitFirstSweep(t *testing.T, w *TempReclaimWorker, rec *scriptedReclaimer, n int, what string) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, w.Start(ctx))
	awaitReclaimCalls(t, rec, n, what)
	return func() {
		cancel()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		require.NoError(t, w.Close(closeCtx))
	}
}

func tempReclaimStatsOf(t *testing.T, w *TempReclaimWorker) TempReclaimStats {
	t.Helper()
	st, ok := w.Stats().(TempReclaimStats)
	require.True(t, ok, "Stats() 必须返回 TempReclaimStats 值类型（ops JSON 契约）")
	return st
}

// TestTempReclaimWorkerSweepLoopsUntilZero W3 ①：fake 序列 (2,nil),(1,nil),(0,nil)
// ⇒ 一轮 3 次调用、LastReclaimed==3 / TotalReclaimed==3 / Succeeded==1 / Attempts==1；
// 并覆盖 `BatchLimit <= 0 → 默认 5000` 的回退（每次调用拿到 5000）。
func TestTempReclaimWorkerSweepLoopsUntilZero(t *testing.T) {
	rec := newScriptedReclaimer(
		reclaimResult{n: 2},
		reclaimResult{n: 1},
		reclaimResult{n: 0},
	)
	w := NewTempReclaimWorker(TempReclaimConfig{Interval: time.Hour, BatchLimit: 0}, rec, nil)

	stop := startAndAwaitFirstSweep(t, w, rec, 3, "首轮循环到 n==0")
	stop() // 取消 ctx + Close：loopDone 关闭发生在 sweep 记账之后 ⇒ 读 stats 无竞态

	require.Equal(t, 3, rec.callCount(), "一轮必须循环到 n==0 为止（2,1,0 = 3 次调用）")
	for i, limit := range rec.limitsSeen() {
		require.Equal(t, defaultTempReclaimBatchLimit, limit, "BatchLimit<=0 必须回退默认 5000（第 %d 次调用）", i+1)
	}

	st := tempReclaimStatsOf(t, w)
	require.EqualValues(t, 1, st.Attempts, "Attempts = sweep 轮数")
	require.EqualValues(t, 1, st.Succeeded, "Succeeded = 成功轮数")
	require.Zero(t, st.ConsecutiveFailures)
	require.EqualValues(t, 3, st.LastReclaimed, "LastReclaimed = 本轮累计置 0 行数（2+1）")
	require.EqualValues(t, 3, st.TotalReclaimed, "TotalReclaimed = 累计置 0 行数")
	require.NotZero(t, st.LastRunUnixMs, "LastRunUnixMs 必须记录本轮时刻")
	require.NotZero(t, st.LastSuccessUnixMs, "LastSuccessUnixMs 必须记录成功时刻")
	require.Empty(t, st.LastError, "从未失败 ⇒ last_error 为空（omitempty 键缺席）")
}

// TestTempReclaimWorkerStopsRunOnError W3 ②：中途 error ⇒ 本轮停（不再调用）、
// ConsecutiveFailures==1、LastError 非空、不 panic。
func TestTempReclaimWorkerStopsRunOnError(t *testing.T) {
	boom := errors.New("reclaim expired temp balances: boom")
	rec := newScriptedReclaimer(
		reclaimResult{n: 2},
		reclaimResult{err: boom},
		reclaimResult{n: 999}, // 不得被消费到：error 之后本轮必须停
	)
	w := NewTempReclaimWorker(TempReclaimConfig{Interval: time.Hour}, rec, nil)

	stop := startAndAwaitFirstSweep(t, w, rec, 2, "错误中途停止本轮")
	stop()

	require.Equal(t, 2, rec.callCount(), "error 后本轮必须停止（第 3 个 script 项不得被消费）")
	st := tempReclaimStatsOf(t, w)
	require.EqualValues(t, 1, st.Attempts)
	require.Zero(t, st.Succeeded, "失败轮不计 Successed")
	require.EqualValues(t, 1, st.ConsecutiveFailures, "连续失败轮数必须累计")
	require.Contains(t, st.LastError, "boom", "LastError 必须携带仓储包装错误文本")
	require.EqualValues(t, 2, st.LastReclaimed, "失败轮也记已置 0 的那部分行（2 行真的被回收了）")
	require.EqualValues(t, 2, st.TotalReclaimed, "已回收行计入累计（不是成功轮才计）")
	require.Zero(t, st.LastSuccessUnixMs, "从未成功 ⇒ last_success_unix_ms = 0")
}

// TestTempReclaimWorkerStatsTransitions 统计状态机（直接调同步 sweep，无 ticker）：
// 失败 → 再失败（连续累计）→ 成功（清零 consecutive_failures、保留 LastError 供
// 事后排查、推进 LastSuccessUnixMs）。
func TestTempReclaimWorkerStatsTransitions(t *testing.T) {
	rec := newScriptedReclaimer(
		reclaimResult{err: errors.New("reclaim expired temp balances: db down")},
		reclaimResult{err: errors.New("reclaim expired temp balances: db down")},
		reclaimResult{n: 1},
		reclaimResult{n: 0},
	)
	w := NewTempReclaimWorker(TempReclaimConfig{Interval: time.Hour}, rec, nil)
	ctx := context.Background()

	w.sweep(ctx)
	st := tempReclaimStatsOf(t, w)
	require.EqualValues(t, 1, st.Attempts)
	require.EqualValues(t, 1, st.ConsecutiveFailures)
	require.Contains(t, st.LastError, "db down")

	w.sweep(ctx)
	st = tempReclaimStatsOf(t, w)
	require.EqualValues(t, 2, st.Attempts)
	require.EqualValues(t, 2, st.ConsecutiveFailures, "连续失败必须累计")
	require.Zero(t, st.Succeeded)

	w.sweep(ctx) // 成功：一次调用返回 1，再一次返回 0
	st = tempReclaimStatsOf(t, w)
	require.EqualValues(t, 3, st.Attempts)
	require.EqualValues(t, 1, st.Succeeded)
	require.Zero(t, st.ConsecutiveFailures, "成功一轮必须清零连续失败")
	require.Contains(t, st.LastError, "db down", "成功后保留最后一次失败文本（事后排查用）")
	require.EqualValues(t, 1, st.LastReclaimed)
	require.EqualValues(t, 1, st.TotalReclaimed)
	require.NotZero(t, st.LastSuccessUnixMs)
}

// cancelingReclaimer 第一批回收之后取消 ctx（模拟停机打断本轮）：第二轮调用
// 不得发生，且该轮既不计成功也不计失败。
type cancelingReclaimer struct {
	cancel context.CancelFunc
	calls  int
}

func (r *cancelingReclaimer) ReclaimExpiredTempBalances(_ context.Context, _ int) (int64, error) {
	r.calls++
	if r.calls == 1 {
		r.cancel()
		return 2, nil
	}
	return 99, nil // 不得被消费到：ctx 已取消 ⇒ 下一轮循环顶部退出
}

// TestTempReclaimWorkerCanceledSweepIsNeitherSuccessNorFailure：ctx 取消打断的一轮
// 按已回收量记账（last_reclaimed/total_reclaimed/attempts 前进），但**不计成功、
// 不计失败、不清零 consecutive_failures**（停机打断不是回收失败——否则每次关机都会
// 在运维面留一次假失败/假成功）。
func TestTempReclaimWorkerCanceledSweepIsNeitherSuccessNorFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	rec := &cancelingReclaimer{cancel: cancel}
	w := NewTempReclaimWorker(TempReclaimConfig{Interval: time.Hour}, rec, nil)

	w.sweep(ctx) // 第一批返回 (2,nil) 并取消 ctx ⇒ 循环顶部退出

	require.Equal(t, 1, rec.calls, "ctx 取消后不得再发第二批回收调用")
	st := tempReclaimStatsOf(t, w)
	require.EqualValues(t, 1, st.Attempts, "轮次照记（Attempts 含被取消中断的轮）")
	require.Zero(t, st.Succeeded, "被取消中断的轮不计成功")
	require.Zero(t, st.ConsecutiveFailures, "被取消中断的轮不计失败")
	require.Empty(t, st.LastError, "被取消中断不是失败 ⇒ last_error 不写")
	require.EqualValues(t, 2, st.LastReclaimed, "已回收的那部分照记")
	require.EqualValues(t, 2, st.TotalReclaimed, "已回收行计入累计")
	require.Zero(t, st.LastSuccessUnixMs, "被取消中断的轮不刷 last_success")
}

// inflightCancelReclaimer 模拟「ctx 打断**在途查询**」：第 1 次调用直接收敛
// （n=0，先造出一轮成功，用来证明被取消轮不动 Succeeded）；第 2 轮第 1 批真的回收
// 1 行；第 2 批一进入就取消 ctx（模拟停机）并阻塞到 ctx.Done，然后按仓储的包装形状
// 把取消当错误吐出来（`reclaim expired temp balances: %w`）。
type inflightCancelReclaimer struct {
	cancel context.CancelFunc
	calls  int
}

func (r *inflightCancelReclaimer) ReclaimExpiredTempBalances(ctx context.Context, _ int) (int64, error) {
	r.calls++
	switch r.calls {
	case 1:
		return 0, nil // 第 1 轮收敛 ⇒ 成功
	case 2:
		return 1, nil // 第 2 轮第一批：真的回收 1 行
	default:
		r.cancel()
		<-ctx.Done()
		return 0, fmt.Errorf("reclaim expired temp balances: %w", ctx.Err())
	}
}

// TestTempReclaimWorkerCanceledInFlightQueryIsNeitherSuccessNorFailure：ctx 打断
// **在途查询**（驱动把取消当错误吐出来）的那一轮：Attempts 前进，但**既不计成功
// 也不计失败**——Succeeded 不变、ConsecutiveFailures 不涨、LastError 不写、不 Warn
// 成回收故障；已回收的那批照记 LastReclaimed/TotalReclaimed；不 panic。
func TestTempReclaimWorkerCanceledInFlightQueryIsNeitherSuccessNorFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := &inflightCancelReclaimer{cancel: cancel}
	w := NewTempReclaimWorker(TempReclaimConfig{Interval: time.Hour}, rec, nil)

	w.sweep(ctx) // 第 1 轮成功（一次调用即收敛）
	first := tempReclaimStatsOf(t, w)
	require.EqualValues(t, 1, first.Succeeded, "前置：第 1 轮必须成功")
	require.NotZero(t, first.LastSuccessUnixMs)

	w.sweep(ctx) // 第 2 轮：收回 1 行后第 2 批被 ctx 打断（在途取消）
	require.Equal(t, 3, rec.calls, "被 ctx 打断的在途调用之后不得再发批次")

	st := tempReclaimStatsOf(t, w)
	require.EqualValues(t, 2, st.Attempts, "被取消中断的轮照记轮次（Attempts+1）")
	require.EqualValues(t, 1, st.Succeeded, "在途取消不是成功 ⇒ Succeeded 不变")
	require.Zero(t, st.ConsecutiveFailures, "在途取消也不是失败 ⇒ consecutive_failures 保持 0")
	require.Empty(t, st.LastError, "在途取消不写 last_error（不 Warn 成回收故障）")
	require.EqualValues(t, 1, st.LastReclaimed, "已回收的那 1 行照记")
	require.EqualValues(t, 1, st.TotalReclaimed, "已回收行计入累计")
	require.Equal(t, first.LastSuccessUnixMs, st.LastSuccessUnixMs, "被取消中断的轮不刷 last_success")
}

// blockingReclaimer 首轮调用阻塞到 release 关闭（模拟**在途**回收查询），之后返回
// (0,nil) 让本轮收敛；entered 关闭 = 已进入在途调用（channel 屏障，不是"等一会儿"）。
type blockingReclaimer struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	calls   int
}

func newBlockingReclaimer() *blockingReclaimer {
	return &blockingReclaimer{entered: make(chan struct{}), release: make(chan struct{})}
}

func (r *blockingReclaimer) ReclaimExpiredTempBalances(_ context.Context, _ int) (int64, error) {
	r.mu.Lock()
	r.calls++
	first := r.calls == 1
	r.mu.Unlock()
	if first {
		r.once.Do(func() { close(r.entered) })
		<-r.release
	}
	return 0, nil
}

func (r *blockingReclaimer) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// TestTempReclaimWorkerCloseWaitsForLoopExit W3 ③：`Close` **真的等 loop 退出**——
// loop 卡在在途回收调用时 Close 不得返回；取消 run ctx + 放行在途调用后 Close 才
// 返回，且返回时 `loopDone` 已关闭（在途轮的记账发生在 loop 退出之前 ⇒ Attempts
// 已前进 = Close 等到了它）。
func TestTempReclaimWorkerCloseWaitsForLoopExit(t *testing.T) {
	rec := newBlockingReclaimer()
	w := NewTempReclaimWorker(TempReclaimConfig{Interval: time.Hour}, rec, nil)
	loopCtx, cancelLoop := context.WithCancel(context.Background())
	defer cancelLoop()
	require.NoError(t, w.Start(loopCtx))
	<-rec.entered // 首轮已进入在途回收调用（fake 卡住）

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer closeCancel()
	closeDone := make(chan error, 1)
	go func() { closeDone <- w.Close(closeCtx) }()

	// loop 还卡在在途调用上 ⇒ Close 必须还在等：此刻返回 = 没有等待（红灯）。
	select {
	case err := <-closeDone:
		require.FailNowf(t, "Close 未等待 loop 退出", "在途回收调用未返回时 Close 就已返回：%v", err)
	case <-time.After(100 * time.Millisecond):
	}

	cancelLoop()       // 取消 run ctx：本轮记账后 loop 退出
	close(rec.release) // 放行在途调用
	require.NoError(t, <-closeDone, "loop 退出后 Close 必须在预算内返回 nil")

	select {
	case <-w.loopDone:
	default:
		require.FailNow(t, "Close 返回时 loop 必须已退出（loopDone 已关闭）")
	}
	require.EqualValues(t, 1, tempReclaimStatsOf(t, w).Attempts,
		"在途轮的记账发生在 loop 退出之前 ⇒ Close 等到了它")
	require.Equal(t, 1, rec.callCount())
}

// TestTempReclaimWorkerCloseBudgetExceededReturns W3 ③ 的预算路径（独立 worker）：
// loop 仍在跑（在途调用没回来）时用**已耗尽**的预算 Close ⇒ 有界等待后返回 nil
// （Warn 不升级为 error，不挂死）；随后放行在途调用 + 取消 run ctx 清场。
func TestTempReclaimWorkerCloseBudgetExceededReturns(t *testing.T) {
	rec := newBlockingReclaimer()
	w := NewTempReclaimWorker(TempReclaimConfig{Interval: time.Hour}, rec, nil)
	loopCtx, cancelLoop := context.WithCancel(context.Background())
	defer cancelLoop()
	require.NoError(t, w.Start(loopCtx))
	<-rec.entered // 首轮卡在在途调用 ⇒ loop 不会退出

	expired, expireCancel := context.WithCancel(context.Background())
	expireCancel()
	require.NoError(t, w.Close(expired), "预算已耗尽 ⇒ 有界等待后返回 nil（Warn 不升级为 error）")

	close(rec.release) // 清场：放行在途调用
	cancelLoop()
	select {
	case <-w.loopDone:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "取消 run ctx 后 loop 未退出")
	}
	require.NoError(t, w.Close(context.Background()), "loop 已退出后 Close 仍幂等返回 nil")
}

// TestTempReclaimWorkerCloseIdempotentAndRestartable：未 Start 安全；重复 Close
// 幂等；Close 复位 `started`（照 OrgFundLoader）⇒ Close 后可再次 Start（新 loop
// 覆盖 loopDone、首轮照跑）——**运行中**重复 Start 仍报错（见
// TestTempReclaimWorkerStartRejectsSecondCall）。
func TestTempReclaimWorkerCloseIdempotentAndRestartable(t *testing.T) {
	// 未 Start 的 worker：Close 安全（幂等）。
	unstarted := NewTempReclaimWorker(TempReclaimConfig{Interval: time.Hour}, newScriptedReclaimer(), nil)
	require.NoError(t, unstarted.Close(context.Background()), "未 Start 的 Close 必须安全返回")
	require.NoError(t, unstarted.Close(context.Background()), "未 Start 的 Close 必须幂等")

	rec := newScriptedReclaimer() // 恒返回 (0,nil)：每次 sweep 一次调用即收敛
	w := NewTempReclaimWorker(TempReclaimConfig{Interval: time.Hour}, rec, nil)
	loopCtx, cancelLoop := context.WithCancel(context.Background())
	require.NoError(t, w.Start(loopCtx))
	awaitReclaimCalls(t, rec, 1, "首轮")

	// 取消 loop ctx：loop 退出 ⇒ loopDone 关闭。
	cancelLoop()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer closeCancel()
	require.NoError(t, w.Close(closeCtx), "loop 已退出时 Close 必须在预算内返回")
	require.NoError(t, w.Close(closeCtx), "Close 必须幂等")

	// Close 复位 started ⇒ 可再次 Start：新 loop 覆盖 loopDone 并照跑首轮。
	loopCtx2, cancelLoop2 := context.WithCancel(context.Background())
	defer cancelLoop2()
	require.NoError(t, w.Start(loopCtx2), "Close 复位 started 后必须能再次 Start")
	awaitReclaimCalls(t, rec, 1, "再次 Start 后的首轮")
	secondLoopDone := w.loopDone
	cancelLoop2()
	require.NoError(t, w.Close(closeCtx), "再次 Close 仍必须在预算内返回")
	select {
	case <-secondLoopDone:
	default:
		require.FailNow(t, "再次 Start 的 loop 必须已退出（loopDone 被新 loop 覆盖且已关闭）")
	}
	require.Equal(t, 2, rec.callCount(), "两轮 loop 各跑一次首轮")
}

// TestTempReclaimWorkerStartRejectsSecondCall W3 ④：重复 Start 返回 error。
func TestTempReclaimWorkerStartRejectsSecondCall(t *testing.T) {
	rec := newScriptedReclaimer()
	w := NewTempReclaimWorker(TempReclaimConfig{Interval: time.Hour}, rec, nil)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, w.Start(ctx))
	awaitReclaimCalls(t, rec, 1, "启动首轮")

	err := w.Start(ctx)
	require.Error(t, err, "重复 Start 必须返回错误（startOnce 不复位）")
	require.Contains(t, err.Error(), "already started")

	cancel()
	require.NoError(t, w.Close(context.Background()))
}

// TestTempReclaimWorkerFirstRunImmediately W3 ⑦：Start 后首轮立即执行（不等第一个
// tick：Interval=1h，只有「首轮立即跑」才会在屏障内被观测到调用）。
func TestTempReclaimWorkerFirstRunImmediately(t *testing.T) {
	rec := newScriptedReclaimer() // 恒 (0,nil)：一次调用即结束本轮
	w := NewTempReclaimWorker(TempReclaimConfig{Interval: time.Hour}, rec, nil)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, w.Start(ctx))
	awaitReclaimCalls(t, rec, 1, "Start 后首轮必须立即执行（Interval=1h，等不到 tick）")

	cancel()
	require.NoError(t, w.Close(context.Background()))
	require.Equal(t, 1, rec.callCount(), "interval=1h 时只应有首轮的那一次调用")
}

// TestTempReclaimWorkerNameAndDefaults W3 ⑤ + 构造契约：Name="temp-reclaim"；
// 零值配置回退 10min/5000；正配置被尊重。
func TestTempReclaimWorkerNameAndDefaults(t *testing.T) {
	var _ worker.Worker = &TempReclaimWorker{} // 编译期：worker 三件套

	require.Equal(t, "temp-reclaim", (&TempReclaimWorker{}).Name(), "Name 是运维面/日志的稳定标识")

	defaults := NewTempReclaimWorker(TempReclaimConfig{}, nil, nil)
	require.Equal(t, 10*time.Minute, defaults.interval, "Interval<=0 → 默认 10 分钟（实现选择）")
	require.Equal(t, 5000, defaults.batchLimit, "BatchLimit<=0 → 默认 5000（实现选择）")

	custom := NewTempReclaimWorker(TempReclaimConfig{Interval: 3 * time.Second, BatchLimit: 7}, nil, nil)
	require.Equal(t, 3*time.Second, custom.interval, "正配置必须被尊重（测试注入用）")
	require.Equal(t, 7, custom.batchLimit)
}

// TestTempReclaimWorkerZeroValueSafe 零值安全：`&TempReclaimWorker{}` 的
// Name/Stats/Close 均不得 panic；nil receiver 的 Stats 返回零值结构。
func TestTempReclaimWorkerZeroValueSafe(t *testing.T) {
	zero := &TempReclaimWorker{}
	require.Equal(t, "temp-reclaim", zero.Name())
	require.Equal(t, TempReclaimStats{}, zero.Stats(), "零值 Stats 必须是零值结构")
	require.NoError(t, zero.Close(context.Background()), "零值 Close 不得 panic")

	var nilWorker *TempReclaimWorker
	require.Equal(t, "temp-reclaim", nilWorker.Name(), "nil receiver Name 不得 panic")
	require.Equal(t, TempReclaimStats{}, nilWorker.Stats(), "nil receiver Stats 返回零值结构")
	require.NoError(t, nilWorker.Close(context.Background()), "nil receiver Close 不得 panic")
}

// TestTempReclaimWorkerStatsJSONShape W3 ⑥：JSON 键形状——空状态 7 键（last_error
// omitempty 缺席），LastError 非空时 8 键出现 last_error。键名即 /ops/workers 契约。
func TestTempReclaimWorkerStatsJSONShape(t *testing.T) {
	emptyKeys := []string{
		"attempts",
		"succeeded",
		"consecutive_failures",
		"last_reclaimed",
		"total_reclaimed",
		"last_run_unix_ms",
		"last_success_unix_ms",
	}

	w := NewTempReclaimWorker(TempReclaimConfig{}, nil, nil)
	require.Equal(t, TempReclaimStats{}, w.Stats(), "新 worker 的 stats 为全零值（空状态）")

	raw, err := json.Marshal(w.Stats())
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	require.Len(t, got, 7, "空状态恰好 7 键（last_error omitempty 缺席）")
	for _, k := range emptyKeys {
		_, present := got[k]
		require.True(t, present, "stats 必须暴露 %q（清单见 openapi WorkerStatus.stats 注释）", k)
	}
	_, hasErr := got["last_error"]
	require.False(t, hasErr, "空 LastError 不得出现 last_error 键（omitempty）")

	raw, err = json.Marshal(TempReclaimStats{LastError: "reclaim expired temp balances: boom"})
	require.NoError(t, err)
	var withErr map[string]any
	require.NoError(t, json.Unmarshal(raw, &withErr))
	require.Len(t, withErr, 8, "LastError 非空时 8 键（含 last_error）")
	require.Equal(t, "reclaim expired temp balances: boom", withErr["last_error"])
}
