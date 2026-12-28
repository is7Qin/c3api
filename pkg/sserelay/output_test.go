// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sserelay

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// Preserve the public cleanup contract, including method values used as func().
var _ interface{ Release() } = (*Output)(nil)

// safeWriter 是并发安全的 ResponseWriter+Flusher：心跳 goroutine 与测试线程
// 并发读写（-race 下同步）。
type safeWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	flushes int
	hdr     http.Header
	writeN  int
}

func (w *safeWriter) Header() http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.hdr == nil {
		w.hdr = http.Header{}
	}
	return w.hdr
}

func (w *safeWriter) WriteHeader(int) {}

func (w *safeWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writeN++
	return w.buf.Write(p)
}

func (w *safeWriter) Flush() {
	w.mu.Lock()
	w.flushes++
	w.mu.Unlock()
}

func (w *safeWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *safeWriter) Flushes() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flushes
}

func (w *safeWriter) WriteCalls() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writeN
}

type stalledOutput struct {
	*deadClientWriter
	block     string
	deadlines []time.Time
}

func (w *stalledOutput) Write(p []byte) (int, error) {
	switch w.block {
	case "write":
		return w.deadClientWriter.Write(p)
	case "slow":
		<-time.After(6 * time.Second)
	}
	return len(p), nil
}

func (w *stalledOutput) FlushError() error {
	if w.block == "flush" || w.block == "slow" {
		_, _ = w.deadClientWriter.Write(nil)
	}
	return nil // even a late success must lose to the claimed timeout
}

func (w *stalledOutput) SetWriteDeadline(when time.Time) error {
	w.deadlines = append(w.deadlines, when)
	return w.deadClientWriter.SetWriteDeadline(when)
}

type pendingDeadline struct {
	*httptest.ResponseRecorder
	entered, resume chan struct{}
	setErr          error
	onFlush         func()
}

func newPendingDeadline() *pendingDeadline {
	return &pendingDeadline{ResponseRecorder: httptest.NewRecorder(), entered: make(chan struct{}), resume: make(chan struct{})}
}

func (w *pendingDeadline) SetWriteDeadline(time.Time) error {
	close(w.entered)
	<-w.resume
	return w.setErr
}

func (w *pendingDeadline) Flush() {
	w.ResponseRecorder.Flush()
	if w.onFlush != nil {
		w.onFlush()
	}
}

func TestOutputWriteBudgetRelayContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for _, tc := range []struct {
		name       string
		relay, out context.Context
	}{
		{"missing", ctx, nil},
		{"different", ctx, t.Context()},
		{"no_signal", context.Background(), context.Background()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			src := strings.NewReader("data: x\n\n")
			o := NewOutput(w, 0, OutputOptions{Ctx: tc.out, WriteTimeout: 10 * time.Second})
			defer o.Release()
			require.Error(t, Relay(tc.relay, w, src, Config{Output: o}))
			require.Equal(t, src.Size(), int64(src.Len()), "invalid ownership must fail before reading")
			require.Empty(t, w.Body.String())
		})
	}
	t.Run("same_signal", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wrapped := struct {
				context.Context
				_ []byte // intentionally not comparable
			}{Context: ctx}
			w := &stalledOutput{deadClientWriter: &deadClientWriter{deadlineCh: make(chan struct{})}, block: "write"}
			o := NewOutput(w, 0, OutputOptions{Ctx: wrapped, WriteTimeout: time.Minute})
			defer o.Release()
			start := time.Now()
			time.AfterFunc(100*time.Millisecond, cancel)
			require.Error(t, Relay(wrapped, w, strings.NewReader("data: x\n\n"), Config{Output: o}))
			require.Equal(t, 100*time.Millisecond, time.Since(start))
			require.True(t, o.WriteFailed())
		})
	})
}

func TestOutputWriteBudgetFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &stalledOutput{deadClientWriter: &deadClientWriter{deadlineCh: make(chan struct{})}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteTimeout: time.Minute})
		_, err := o.WriteFrame([]byte("completed"))
		require.NoError(t, err)
		o.Finish()
		cancel()
		synctest.Wait()
		require.True(t, o.BusinessFrameSent())
		require.False(t, o.ReleaseAndReportDeadline())
		require.Empty(t, w.deadlines, "a finished output must not expire the wire during cleanup")
	})
}

type delayedWatchContext struct {
	context.Context
	ready <-chan struct{}
}

func (c delayedWatchContext) Done() <-chan struct{} {
	<-c.ready
	return c.Context.Done()
}

func TestOutputSeal(t *testing.T) {
	t.Run("stop_and_cancel_both_ready", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := &stalledOutput{deadClientWriter: &deadClientWriter{deadlineCh: make(chan struct{})}}
			ready, done := make(chan struct{}), make(chan struct{})
			o := NewOutput(w, 0, OutputOptions{Ctx: delayedWatchContext{ctx, ready}, WriteTimeout: time.Minute})
			go func() { o.Finish(); close(done) }()
			synctest.Wait() // stop published; watcher still fetching its signal
			cancel()
			close(ready)
			<-done
			require.False(t, o.ReleaseAndReportDeadline())
			require.Empty(t, w.deadlines)
		})
	})
	t.Run("error_before_cancel", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := &stalledOutput{deadClientWriter: &deadClientWriter{deadlineCh: make(chan struct{})}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteTimeout: time.Minute})
			_, err := o.WriteFrame([]byte("delta"))
			require.NoError(t, err)
			require.NoError(t, o.WriteError([]byte("error")))
			cancel() // bookkeeping after the complete error group
			synctest.Wait()
			require.True(t, o.BusinessFrameSent())
			require.False(t, o.ReleaseAndReportDeadline())
			require.Empty(t, w.deadlines)
		})
	})
	for _, tc := range []struct {
		name      string
		terminal  bool
		installed bool
	}{
		{"finish_after_setter", false, true}, {"finish_unsupported", false, false},
		{"error_after_setter", true, true}, {"error_unsupported", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newPendingDeadline()
				if !tc.installed {
					w.setErr = http.ErrNotSupported
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteTimeout: time.Minute})
				require.NoError(t, o.Commit())
				// WriteError must pass its live-ctx gate first. Hold its real
				// flush until the watcher is inside the setter, then return nil.
				enterSetter := func() { cancel(); <-w.entered }
				done := make(chan error, 1)
				if tc.terminal {
					w.onFlush = enterSetter
					go func() { done <- o.WriteError([]byte("error")) }()
				} else {
					enterSetter()
					go func() { o.Finish(); done <- nil }()
				}
				synctest.Wait()
				earlyReturn := len(done) != 0
				unlocked := o.mu.TryLock()
				if unlocked {
					o.mu.Unlock()
				}
				close(w.resume)
				require.NoError(t, <-done)
				require.Equal(t, tc.installed, o.ReleaseAndReportDeadline())
				require.False(t, earlyReturn)
				require.True(t, unlocked, "waited for setter while holding the output lock")
				if tc.terminal {
					require.Equal(t, "error", w.Body.String())
				}
			})
		})
	}
	t.Run("claimed_flush_returns_nil", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := newPendingDeadline()
			close(w.resume)
			resumeCancel := make(chan struct{})
			o := NewOutput(w, time.Minute, OutputOptions{Ctx: ctx, WriteTimeout: 10 * time.Second, Cancel: func() {
				cancel()
				<-resumeCancel // claimed, but the setter has not run yet
			}})
			require.NoError(t, o.Commit())
			o.StopTimer()
			w.onFlush = func() {
				select {
				case <-ctx.Done():
				case <-time.After(13 * time.Second):
					t.Fatal("error flush not protected after StopTimer")
				}
			}
			start := time.Now()
			err := o.WriteError([]byte("error"))
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.ErrorIs(t, o.IOErr(), err)
			require.True(t, o.SelfCanceled())
			require.False(t, o.BusinessFrameSent())
			require.GreaterOrEqual(t, time.Since(start), 10*time.Second)
			require.LessOrEqual(t, time.Since(start), 11*time.Second)
			done := make(chan struct{})
			go func() { o.Finish(); close(done) }()
			synctest.Wait()
			close(resumeCancel)
			<-done
			require.True(t, o.ReleaseAndReportDeadline(), "stop cannot revoke a claimed write")
		})
	})
	t.Run("uncommitted_and_canceled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newPendingDeadline()
			close(w.resume)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteTimeout: time.Minute})
			require.NoError(t, o.WriteError([]byte("uncommitted")))
			ok, err := o.WriteFrame([]byte("delta"))
			require.NoError(t, err)
			require.True(t, ok)
			cancel()
			require.NoError(t, o.WriteError([]byte("canceled")))
			synctest.Wait()
			require.NoError(t, o.IOErr())
			require.True(t, o.ReleaseAndReportDeadline())
			require.Equal(t, "delta", w.Body.String())
		})
	})
	t.Run("panic_does_not_seal", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newPendingDeadline()
			close(w.resume)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteTimeout: time.Minute})
			require.NoError(t, o.Commit())
			w.onFlush = func() { panic("flush") }
			require.PanicsWithValue(t, "flush", func() { _ = o.WriteError([]byte("error")) })
			cancel()
			synctest.Wait()
			require.True(t, o.ReleaseAndReportDeadline())
		})
	})
	for _, stage := range []string{"write", "flush"} {
		t.Run(stage+"_error", func(t *testing.T) {
			boom := errors.New(stage)
			flush := &flushErrWriter{}
			var w http.ResponseWriter = flush
			if stage == "write" {
				w = &errorOnceWriter{err: boom}
			}
			o := NewOutput(w, 0, OutputOptions{WriteTimeout: time.Minute})
			defer o.Release()
			require.NoError(t, o.Commit())
			flush.err = boom
			require.ErrorIs(t, o.WriteError([]byte("error")), boom)
			require.NoError(t, o.WriteError([]byte("again")))
			require.ErrorIs(t, o.IOErr(), boom)
			require.True(t, o.WriteFailed())
			require.False(t, o.finished)
			require.False(t, o.BusinessFrameSent())
		})
	}
	t.Run("old_cancel_after_reuse", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := &stalledOutput{deadClientWriter: &deadClientWriter{deadlineCh: make(chan struct{})}}
			leases := make(map[*Output]context.CancelFunc)
			for range 64 { // sync.Pool may discard individual returns, especially under -race
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteTimeout: time.Minute})
				if prev := leases[o]; prev != nil {
					prev()
					synctest.Wait()
					require.Empty(t, w.deadlines)
					ok, err := o.WriteFrame([]byte("new"))
					require.NoError(t, err)
					require.True(t, ok)
					cancel()
					synctest.Wait()
					require.True(t, o.ReleaseAndReportDeadline())
					require.Len(t, w.deadlines, 1)
					return
				}
				leases[o] = cancel
				require.NoError(t, o.Commit())
				require.NoError(t, o.WriteError([]byte("error")))
				o.Release()
			}
			t.Fatal("no actual output reuse observed")
		})
	})
}

func TestOutputWriteBudgetPanicRelease(t *testing.T) {
	for _, owner := range []string{"caller", "relay"} {
		t.Run(owner, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newPendingDeadline()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan any, 1)
				go func() {
					defer func() { done <- recover() }()
					var out *Output
					if owner == "caller" {
						out = NewOutput(w, 0, OutputOptions{Ctx: ctx})
						defer out.Release()
					}
					_ = Relay(ctx, w, strings.NewReader(""), Config{Output: out, Terminal: func() []byte {
						cancel()
						<-w.entered
						panic("terminal")
					}})
				}()
				<-w.entered
				synctest.Wait()
				early := len(done) != 0
				close(w.resume)
				require.Equal(t, "terminal", <-done)
				require.False(t, early, "returned while the watcher still owned the writer")
			})
		})
	}
}

func TestOutputWriteBudget(t *testing.T) {
	for _, op := range []string{"first", "auto", "slow_then_flush", "drain", "commit", "heartbeat", "terminal", "after_relay", "cancel"} {
		t.Run(op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := &stalledOutput{deadClientWriter: &deadClientWriter{deadlineCh: make(chan struct{})}}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				interval := time.Duration(0)
				if op == "heartbeat" {
					interval, w.block = time.Second, "write"
				}
				o := NewOutput(w, interval, OutputOptions{Ctx: ctx, Cancel: cancel, FlushBytes: 1 << 20, WriteTimeout: 10 * time.Second})
				defer o.Release()
				start := time.Now().Add(interval)
				watchdog := time.AfterFunc(13*time.Second, func() { w.deadClientWriter.SetWriteDeadline(time.Now()) })
				defer watchdog.Stop()
				var err error
				switch op {
				case "auto", "drain":
					_, err = o.WriteFrame([]byte("first"))
					require.NoError(t, err)
					_, err = o.WriteFrame(make([]byte, 4096)) // exactly full, still buffered
					require.NoError(t, err)
					w.block = "write"
					if op == "auto" {
						_, err = o.WriteFrame([]byte("x"))
					} else {
						err = o.DrainFlush()
					}
				case "commit":
					w.block = "flush"
					err = o.Commit()
				case "heartbeat":
					select {
					case <-ctx.Done():
					case <-time.After(14 * time.Second):
						t.Fatal("heartbeat did not cancel upstream")
					}
					o.StopTimer()
					err = o.IOErr()
				case "terminal":
					w.block = "write"
					err = Relay(ctx, w, strings.NewReader(""), Config{Output: o, Terminal: func() []byte { return []byte("]") }})
				case "after_relay":
					require.NoError(t, Relay(ctx, w, strings.NewReader("data: a\n\n"), Config{Output: o}))
					w.block = "write"
					err = o.WriteError([]byte("error"))
				case "slow_then_flush":
					w.block = "slow"
					var ok bool
					ok, err = o.WriteFrame(make([]byte, 8192))
					require.False(t, ok)
				default:
					if op == "cancel" {
						time.AfterFunc(250*time.Millisecond, cancel)
					}
					w.block = "write"
					_, err = o.WriteFrame([]byte("first"))
				}
				synctest.Wait()
				require.Len(t, w.deadlines, 1)
				require.Equal(t, time.Now(), w.deadlines[0])
				if op == "cancel" {
					require.Equal(t, 250*time.Millisecond, time.Since(start))
				} else {
					require.GreaterOrEqual(t, time.Since(start), 10*time.Second)
					require.LessOrEqual(t, time.Since(start), 11*time.Second)
				}
				require.Error(t, err)
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.True(t, o.WriteFailed())
				require.Equal(t, op != "cancel", o.SelfCanceled())
				require.Equal(t, op == "auto" || op == "drain" || op == "slow_then_flush" || op == "after_relay", o.BusinessFrameSent())
				ok, _ := o.WriteFrame([]byte("late"))
				require.False(t, ok)
			})
		})
	}
	t.Run("stale_sample_same_tick", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// Suspend the watcher between load and CAS, cycling the writer
			// without advancing the clock, then resume with an expired sample.
			o := &Output{writeEpoch: time.Now(), writeTimeout: 10 * time.Second}
			var err error
			o.beginWriteLocked()
			stale := o.inFlight.Load()
			o.endWriteLocked(&err)
			o.beginWriteLocked()
			<-time.After(11 * time.Second)
			require.False(t, o.claimExpired(stale))
			o.endWriteLocked(&err)
			require.NoError(t, err)
			require.False(t, o.WriteFailed())
		})
	})
	t.Run("allocs", func(t *testing.T) {
		w := &holdSink{}
		o := NewOutput(w, 0, OutputOptions{WriteTimeout: 10 * time.Second})
		defer o.Release()
		frame := make([]byte, 8192)
		var err error
		n := testing.AllocsPerRun(100, func() { _, err = o.WriteFrame(frame) })
		require.NoError(t, err)
		require.NotZero(t, w.n)
		require.Zero(t, n)
	})
	t.Run("quiet_and_reuse", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			for _, limit := range []time.Duration{10 * time.Second, 0, 10 * time.Second} {
				w := &stalledOutput{deadClientWriter: &deadClientWriter{deadlineCh: make(chan struct{})}}
				o := NewOutput(w, 0, OutputOptions{WriteTimeout: limit})
				for range 2 {
					_, err := o.WriteFrame([]byte("x"))
					require.NoError(t, err)
				}
				<-time.After(20 * time.Second)
				require.NoError(t, o.DrainFlush())
				require.False(t, o.WriteFailed())
				o.Release()
				require.Empty(t, w.deadlines)
			}
		})
	})
}

// TestOutputHeartbeatShapeAndCadence：静默 ≥3 周期均发 `: keepalive\n`（单换行，
// 恒形态）；心跳置 committed 但不置 businessSent、不产业务帧。
func TestOutputHeartbeatShapeAndCadence(t *testing.T) {
	sw := &safeWriter{}
	o := NewOutput(sw, 15*time.Millisecond, OutputOptions{})
	defer o.Release()
	require.Eventually(t, func() bool {
		return strings.Count(sw.String(), heartbeatFrame) >= 3
	}, 2*time.Second, 5*time.Millisecond, "静默期必须每周期发心跳")
	body := sw.String()
	require.Equal(t, strings.Repeat(heartbeatFrame, strings.Count(body, heartbeatFrame)), body,
		"心跳字节恒为单换行形态，无额外字节日志")
	require.True(t, o.Committed(), "心跳是真实可见输出 → committed")
	require.False(t, o.BusinessFrameSent(), "心跳不算业务帧")
	require.False(t, o.WriteFailed())
}

func TestOutputEmptyHeartbeatTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sw := &safeWriter{}
		out := NewOutput(sw, time.Second, OutputOptions{EmptyHeartbeat: true})
		defer out.Release()
		<-time.After(time.Second)
		synctest.Wait()
		require.Equal(t, "\n\n", sw.String())
		require.Equal(t, 1, sw.Flushes())
		require.True(t, out.Committed())
		require.False(t, out.BusinessFrameSent())

		// 心跳不占首帧即时 flush；下一次心跳先单独排空第二帧。
		_, err := out.WriteFrame([]byte("data: A\n\n"))
		require.NoError(t, err)
		require.Equal(t, "\n\ndata: A\n\n", sw.String())
		require.True(t, out.BusinessFrameSent())
		_, err = out.WriteFrame([]byte("data: B\n\n"))
		require.NoError(t, err)
		require.Equal(t, "\n\ndata: A\n\n", sw.String())
		<-time.After(time.Second)
		synctest.Wait()
		out.Finish()
		require.NoError(t, out.Heartbeat())
		<-time.After(time.Second)
		require.Equal(t, "\n\ndata: A\n\ndata: B\n\n\n\n", sw.String())
		require.Equal(t, 4, sw.Flushes())
		require.Zero(t, out.pendingBusiness)
	})
}

func TestOutputEmptyHeartbeatFailure(t *testing.T) {
	boom := errors.New("client gone")
	for _, tc := range []struct {
		name string
		w    http.ResponseWriter
	}{
		{"write", &errorOnceWriter{err: boom}},
		{"flush", &flushErrWriter{err: boom}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				out := NewOutput(tc.w, time.Second, OutputOptions{Ctx: ctx, Cancel: cancel, EmptyHeartbeat: true})
				defer out.Release()
				<-time.After(time.Second)
				synctest.Wait()
				out.StopTimer()
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.ErrorIs(t, out.IOErr(), boom)
				require.True(t, out.SelfCanceled())
				require.True(t, out.WriteFailed())
				require.False(t, out.BusinessFrameSent())
				require.True(t, out.nextHeartbeat.IsZero())
				wrote, err := out.WriteFrame([]byte("data: late\n\n"))
				require.NoError(t, err)
				require.False(t, wrote)
			})
		})
	}
}

func TestOutputEmptyHeartbeatCheckout(t *testing.T) {
	for range 3 {
		sw := &safeWriter{}
		out := NewOutput(sw, 0, OutputOptions{EmptyHeartbeat: true})
		require.NoError(t, out.Heartbeat())
		out.Release()
		require.Equal(t, "\n\n", sw.String())

		defaultWriter := &safeWriter{}
		out = NewOutput(defaultWriter, 0, OutputOptions{})
		require.NoError(t, out.Heartbeat())
		out.Release()
		require.Equal(t, ": keepalive\n", defaultWriter.String())
	}
}

// TestOutputVisibleOutputResetsHeartbeat：成功可见输出（业务帧真实下行）重置
// 保活调度——持续下行期间无心跳。间隔取远大于逐帧写入节律（消除调度抖动），
// 窗口覆盖多个间隔周期，若未重置则必现心跳。
func TestOutputVisibleOutputResetsHeartbeat(t *testing.T) {
	sw := &safeWriter{}
	o := NewOutput(sw, 250*time.Millisecond, OutputOptions{})
	defer o.Release()
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := o.WriteFrame([]byte("data: x\n\n")); err != nil {
			t.Fatalf("WriteFrame: %v", err)
		}
		_ = o.DrainFlush() // 模拟 relay flush-on-drain：帧真实可见
		time.Sleep(2 * time.Millisecond)
	}
	require.NotContains(t, sw.String(), "keepalive", "持续可见下行必须持续重置调度")
	require.True(t, o.BusinessFrameSent())
}

// TestOutputLargeFrameAtomicNoHeartbeatInsert：>4KB 完整帧串行写出——心跳不得
// 插入帧内（同锁整帧）。
func TestOutputLargeFrameAtomicNoHeartbeatInsert(t *testing.T) {
	sw := &safeWriter{}
	o := NewOutput(sw, 15*time.Millisecond, OutputOptions{})
	defer o.Release()
	big := "data: " + strings.Repeat("x", 5000) + "\n\n"
	if _, err := o.WriteFrame([]byte(big)); err != nil {
		t.Fatal(err)
	}
	_ = o.DrainFlush()
	time.Sleep(60 * time.Millisecond) // 给心跳充分机会
	require.Contains(t, sw.String(), big, "大帧必须连续（心跳不得插帧）")
}

// TestOutputStopTimerAllowsTerminalWrite：StopTimer 汇合在途回调后仍允许终态
// 错误帧（须已提交）。
func TestOutputStopTimerAllowsTerminalWrite(t *testing.T) {
	sw := &safeWriter{}
	o := NewOutput(sw, 10*time.Millisecond, OutputOptions{})
	defer o.Release()
	require.NoError(t, o.Commit())
	o.StopTimer()
	before := strings.Count(sw.String(), heartbeatFrame)
	time.Sleep(40 * time.Millisecond)
	require.Equal(t, before, strings.Count(sw.String(), heartbeatFrame), "StopTimer 后无残留心跳")
	require.NoError(t, o.WriteError([]byte("event: error\ndata: {\"message\":\"x\"}\n\n")))
	require.Contains(t, sw.String(), "event: error", "终态错误帧在 StopTimer 后仍可写")
}

// TestOutputWriteFailureCancelsAndGates：真实写失败 → 置 writeFailed、取消上游
// ctx、禁终态补写。
func TestOutputWriteFailureCancelsAndGates(t *testing.T) {
	werr := errors.New("client gone")
	fw := &errorOnceWriter{err: werr}
	var canceled atomic.Bool
	o := NewOutput(fw, 0, OutputOptions{Cancel: func() { canceled.Store(true) }})
	defer o.Release()
	_, err := o.WriteFrame([]byte("data: x\n\n"))
	require.ErrorIs(t, err, werr)
	require.True(t, o.WriteFailed())
	require.ErrorIs(t, o.IOErr(), werr)
	require.True(t, canceled.Load(), "写失败必须取消上游 ctx")
	// 写失败后禁补写：WriteError 为 no-op，不再触发底层写。
	require.NoError(t, o.WriteError([]byte("event: error\n\n")))
	require.Equal(t, 1, fw.calls, "写失败后不得再补写")
}

// TestOutputFinishDisablesAllWrites：Finish 后禁一切写。
func TestOutputFinishDisablesAllWrites(t *testing.T) {
	sw := &safeWriter{}
	o := NewOutput(sw, 0, OutputOptions{})
	defer o.Release()
	require.NoError(t, o.Commit())
	o.Finish()
	wrote, err := o.WriteFrame([]byte("data: x\n\n"))
	require.False(t, wrote)
	require.NoError(t, err)
	require.NoError(t, o.WriteError([]byte("event: error\n\n")))
	require.NotContains(t, sw.String(), "data:")
	require.NotContains(t, sw.String(), "event: error")
}

// TestRelayOnEventFiresForDroppedFrame pin 统一写出前 seam 顺序：组帧 → Mapper
// （可 drop）→ OnEvent（原始 Event，含被 drop 的帧）→ 写出（drop 则不写）。
func TestRelayOnEventFiresForDroppedFrame(t *testing.T) {
	var datas []string
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, "data: drop-me\n\ndata: keep\n\n", Config{
		Mapper: func(e Event) ([]byte, bool) {
			if string(e.Data) == "drop-me" {
				return nil, true
			}
			return e.Raw, false
		},
		OnEvent: func(e Event) { datas = append(datas, string(e.Data)) },
	}))
	require.Equal(t, []string{"drop-me", "keep"}, datas, "被 drop 的帧也必须触发 OnEvent（写出前 seam）")
	require.Equal(t, "data: keep\n\n", rec.Body.String(), "drop 帧不得写出字节")
}

// TestOutputCommitNoEventStillCommitsAndFlushes：无事件成功也提交并 flush（images
// 零事件路径）；Output 不采 TTFT（不涉计时）。
func TestOutputCommitNoEventStillCommitsAndFlushes(t *testing.T) {
	sw := &safeWriter{}
	o := NewOutput(sw, 0, OutputOptions{})
	defer o.Release()
	require.NoError(t, o.Commit())
	require.True(t, o.Committed())
	require.False(t, o.BusinessFrameSent())
	require.Equal(t, 1, sw.Flushes(), "Commit 须 flush 一次")
	require.Equal(t, "text/event-stream", sw.Header().Get("Content-Type"))
	require.Equal(t, "no-cache", sw.Header().Get("Cache-Control"))
	require.Equal(t, "no", sw.Header().Get("X-Accel-Buffering"))
}

// TestRelayHeartbeatDuringUpstreamSilence：Relay 经 Output 在读写间隙发心跳
// （上游静默），且不打扰业务帧。
func TestRelayHeartbeatDuringUpstreamSilence(t *testing.T) {
	sw := &safeWriter{}
	src := &stagedReader{chunks: [][]byte{[]byte("data: x\n\n")}, block: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- Relay(context.Background(), sw, src, Config{Interval: 10 * time.Millisecond}) }()
	require.Eventually(t, func() bool {
		return strings.Count(sw.String(), heartbeatFrame) >= 2
	}, 2*time.Second, 5*time.Millisecond, "上游静默期必须发心跳")
	close(src.block)
	require.NoError(t, <-done)
}

// TestRelayHeartbeatOffNoTimer：Interval<=0 关闭通用定时心跳——静默不发注释。
func TestRelayHeartbeatOffNoTimer(t *testing.T) {
	sw := &safeWriter{}
	src := &stagedReader{chunks: [][]byte{[]byte("data: x\n\n")}, block: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- Relay(context.Background(), sw, src, Config{Interval: 0}) }()
	time.Sleep(50 * time.Millisecond)
	require.NotContains(t, sw.String(), "keepalive", "Interval=0 不得发通用定时心跳")
	close(src.block)
	require.NoError(t, <-done)
}

// TestOutputCallerOwnedNotReleased：调用方持有的 Output 经 Config.Output 传入时
// Relay 不 Release（可继续读状态/补写）。
func TestOutputCallerOwnedNotReleased(t *testing.T) {
	sw := &safeWriter{}
	o := NewOutput(sw, 0, OutputOptions{FlushBytes: 4096})
	defer o.Release()
	require.NoError(t, Relay(context.Background(), sw, strings.NewReader("data: x\n\n"), Config{Output: o}))
	require.Equal(t, "data: x\n\n", sw.String())
	require.True(t, o.Committed())
	require.True(t, o.BusinessFrameSent())
}

// errorOnceWriter 底层写恒失败且计数写调用。
type errorOnceWriter struct {
	err   error
	calls int
}

func (w *errorOnceWriter) Header() http.Header         { return http.Header{} }
func (w *errorOnceWriter) WriteHeader(int)             {}
func (w *errorOnceWriter) Write(p []byte) (int, error) { w.calls++; return 0, w.err }

// flushErrWriter 写成功但 flush 失败：探测链命中的是 FlushError（可返错 flush）。
type flushErrWriter struct {
	err   error
	calls int
}

func (w *flushErrWriter) Header() http.Header         { return http.Header{} }
func (w *flushErrWriter) WriteHeader(int)             {}
func (w *flushErrWriter) Write(p []byte) (int, error) { w.calls++; return len(p), nil }
func (w *flushErrWriter) FlushError() error           { return w.err }

// partialErrWriter 大帧直写时部分写出（n>0）+ 错误。
type partialErrWriter struct{ err error }

func (w *partialErrWriter) Header() http.Header { return http.Header{} }
func (w *partialErrWriter) WriteHeader(int)     {}
func (w *partialErrWriter) Write(p []byte) (int, error) {
	return len(p) / 2, w.err
}

// TestOutputFlushErrorFailsAndGates：flush 可返错——Write 成功但 FlushError 失败
// → writeFailed + 取消上游 ctx、禁写；字节虽已过底层写边界（businessSent=true）
// 但不得推进可见调度（nextHeartbeat 不更新）。
func TestOutputFlushErrorFailsAndGates(t *testing.T) {
	boom := errors.New("flush boom")
	fw := &flushErrWriter{err: boom}
	var canceled atomic.Bool
	o := NewOutput(fw, time.Hour, OutputOptions{Cancel: func() { canceled.Store(true) }})
	defer o.Release()
	_, err := o.WriteFrame([]byte("data: x\n\n"))
	require.ErrorIs(t, err, boom)
	require.True(t, o.WriteFailed())
	require.ErrorIs(t, o.IOErr(), boom)
	require.True(t, canceled.Load(), "flush 失败必须取消上游 ctx")
	require.True(t, o.BusinessFrameSent(), "字节已过底层写边界（Write 成功）→ 真实下行")
	require.True(t, o.nextHeartbeat.IsZero(), "flush 失败不得推进可见调度（nextHeartbeat）")
	wrote, err := o.WriteFrame([]byte("data: y\n\n"))
	require.False(t, wrote)
	require.NoError(t, err)
	require.Equal(t, 1, fw.calls, "失败后禁再写底层")
}

// TestOutputLargeFramePartialWriteFailure：>4KB 首帧直写底层前即置提交态；
// 部分写出（n>0 + err）的业务字节已过底层写边界 → 计入真实下行（businessSent），
// 不再计未下行（pendingBusiness）。
func TestOutputLargeFramePartialWriteFailure(t *testing.T) {
	boom := errors.New("big frame write failed")
	fw := &partialErrWriter{err: boom}
	var canceled atomic.Bool
	o := NewOutput(fw, 0, OutputOptions{Cancel: func() { canceled.Store(true) }})
	defer o.Release()
	big := []byte("data: " + strings.Repeat("x", 6000) + "\n\n")
	_, err := o.WriteFrame(big)
	require.ErrorIs(t, err, boom)
	require.True(t, o.WriteFailed())
	require.True(t, o.Committed(), "大帧直写底层前即置提交态")
	require.Equal(t, 0, o.pendingBusiness, "部分写出的字节已过底层写边界，不再计未下行")
	require.True(t, o.BusinessFrameSent(), "部分写失败仍保留真实下行事实")
	require.True(t, canceled.Load())
}

// TestOutputBusinessBoundaryAccounting：小帧仅入缓冲（未下行）→ businessSent 不置位、
// pendingBusiness 计未下行；成功 flush 后才计真实下行并清零未下行。
func TestOutputBusinessBoundaryAccounting(t *testing.T) {
	sw := &safeWriter{}
	o := NewOutput(sw, 0, OutputOptions{FlushBytes: 1 << 20})
	defer o.Release()
	frame := []byte("data: x\n\n")
	if _, err := o.WriteFrame(frame); err != nil {
		t.Fatal(err)
	}
	// 首帧即时 flush → 已下行；再写一小帧仅入缓冲（阈值远大于 pending）。
	if _, err := o.WriteFrame(frame); err != nil {
		t.Fatal(err)
	}
	require.Equal(t, len(frame), o.pendingBusiness, "小帧未下行 → 计入 pendingBusiness")
	require.True(t, o.BusinessFrameSent(), "首帧已下行")
	require.NoError(t, o.DrainFlush())
	require.Equal(t, 0, o.pendingBusiness, "成功 flush 后未下行清零")
	require.True(t, o.BusinessFrameSent())
}

// TestOutputFinishDisablesDrainFlush：首帧 flush → 缓冲小帧 → Finish →
// DrainFlush 不再写（DrainFlush 亦须检查 finished）。
func TestOutputFinishDisablesDrainFlush(t *testing.T) {
	sw := &safeWriter{}
	o := NewOutput(sw, 0, OutputOptions{FlushBytes: 1 << 20})
	defer o.Release()
	if _, err := o.WriteFrame([]byte("data: a\n\n")); err != nil {
		t.Fatal(err)
	}
	calls := sw.WriteCalls() // 首帧即时 flush 后的底层写次数
	if _, err := o.WriteFrame([]byte("data: b\n\n")); err != nil {
		t.Fatal(err)
	}
	o.Finish()
	require.NoError(t, o.DrainFlush())
	require.Equal(t, calls, sw.WriteCalls(), "Finish 后 DrainFlush 不得再写底层")
}

// TestOutputWriteErrorClosesLifecycle：错误帧写成功后关闭写生命周期——此后
// 业务帧/心跳/DrainFlush 均被拒；缓冲业务状态结算。
func TestOutputWriteErrorClosesLifecycle(t *testing.T) {
	sw := &safeWriter{}
	o := NewOutput(sw, 0, OutputOptions{})
	defer o.Release()
	require.NoError(t, o.Commit())
	require.NoError(t, o.WriteError([]byte("event: error\ndata: {\"message\":\"x\"}\n\n")))
	require.Contains(t, sw.String(), "event: error")
	before := sw.String()
	wrote, err := o.WriteFrame([]byte("data: later\n\n"))
	require.False(t, wrote)
	require.NoError(t, err)
	require.NoError(t, o.Heartbeat())
	require.NoError(t, o.DrainFlush())
	require.Equal(t, before, sw.String(), "错误帧写成功后不得再写任何字节")
}

// TestOutputReleaseIdempotent：Release 真幂等——重复调用不再二次 Put。
func TestOutputReleaseIdempotent(t *testing.T) {
	sw := &safeWriter{}
	o := NewOutput(sw, 0, OutputOptions{})
	o.Release()
	require.NotPanics(t, func() { o.Release() }, "重复 Release 不得 panic/二次入池")
	o2 := NewOutput(sw, 0, OutputOptions{})
	defer o2.Release()
	_, err := o2.WriteFrame([]byte("data: x\n\n"))
	require.NoError(t, err)
	require.True(t, o2.BusinessFrameSent(), "池复用后 Output 仍可用")
}

// partialWriteWriter 前 failAt-1 次底层 Write 全成功，第 failAt 次返回部分写出
// （n=len/2）+ 错误；FlushError 恒成功——隔离出「底层 Write 部分失败」这一阶段。
// 累积真实下行字节供断言（心跳/错误帧是否误下行）。
type partialWriteWriter struct {
	err    error
	failAt int
	calls  int
	buf    bytes.Buffer
}

func (w *partialWriteWriter) Header() http.Header { return http.Header{} }
func (w *partialWriteWriter) WriteHeader(int)     {}
func (w *partialWriteWriter) FlushError() error   { return nil }
func (w *partialWriteWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls >= w.failAt {
		n := len(p) / 2
		w.buf.Write(p[:n])
		return n, w.err
	}
	w.buf.Write(p)
	return len(p), nil
}

// TestOutputHeartbeatDrainPartialFailureSettlesBusiness：心跳写前须先排空残余业务；
// 该排空 flush 部分失败（隐式/排空 flush 只下行一半业务字节）→ pendingBusiness 扣除
// 已真实下行的字节、businessSent 反映真实下行、心跳帧不得下行。
func TestOutputHeartbeatDrainPartialFailureSettlesBusiness(t *testing.T) {
	boom := errors.New("partial write")
	fw := &partialWriteWriter{err: boom, failAt: 2}
	o := NewOutput(fw, time.Hour, OutputOptions{FlushBytes: 1 << 20})
	defer o.Release()
	// 首帧即时 flush（第 1 次底层 Write 成功）。
	if _, err := o.WriteFrame([]byte("data: a\n\n")); err != nil {
		t.Fatal(err)
	}
	require.Equal(t, 0, o.pendingBusiness)
	require.True(t, o.BusinessFrameSent())
	// 第二小帧仅入缓冲（阈值巨大，未下行）。
	f2 := []byte("data: b\n\n")
	if _, err := o.WriteFrame(f2); err != nil {
		t.Fatal(err)
	}
	require.Equal(t, len(f2), o.pendingBusiness)
	// 心跳：先排空残余业务 → 排空 flush 部分失败（第 2 次底层 Write 只写一半）。
	err := o.Heartbeat()
	require.ErrorIs(t, err, boom)
	require.True(t, o.WriteFailed())
	require.ErrorIs(t, o.IOErr(), boom)
	require.Equal(t, len(f2)-len(f2)/2, o.pendingBusiness, "已下行的业务字节须从 pendingBusiness 扣除")
	require.True(t, o.BusinessFrameSent(), "部分下行的业务字节仍计真实下行")
	require.NotContains(t, fw.buf.String(), "keepalive", "排空失败即终止，心跳帧不得下行")
}

// TestOutputWriteErrorDrainPartialFailureSettlesBusiness：错误帧写前须先排空残余业务；
// 排空 flush 部分失败 → pendingBusiness 扣除已下行字节、businessSent 保留下行事实、
// 错误帧不得下行。
func TestOutputWriteErrorDrainPartialFailureSettlesBusiness(t *testing.T) {
	boom := errors.New("partial write")
	fw := &partialWriteWriter{err: boom, failAt: 2}
	o := NewOutput(fw, 0, OutputOptions{FlushBytes: 1 << 20})
	defer o.Release()
	if _, err := o.WriteFrame([]byte("data: a\n\n")); err != nil {
		t.Fatal(err)
	}
	require.True(t, o.Committed())
	f2 := []byte("data: b\n\n")
	if _, err := o.WriteFrame(f2); err != nil {
		t.Fatal(err)
	}
	require.Equal(t, len(f2), o.pendingBusiness)
	err := o.WriteError([]byte("event: error\ndata: {\"message\":\"x\"}\n\n"))
	require.ErrorIs(t, err, boom)
	require.True(t, o.WriteFailed())
	require.Equal(t, len(f2)-len(f2)/2, o.pendingBusiness, "已下行的业务字节须从 pendingBusiness 扣除")
	require.True(t, o.BusinessFrameSent())
	require.NotContains(t, fw.buf.String(), "event: error", "排空失败即终止，错误帧不得下行")
}

// TestOutputWriteFrameFullBufferZeroAcceptPartialFailure：缓冲已满（阈值>缓冲容量，
// 业务先占满缓冲）时新帧触发隐式 flush（先冲旧业务再接受，n==0）；该隐式 flush 部分
// 失败 → 旧业务已下行字节须结算（n==0 也不得跳过），新帧未接受不得误计。
func TestOutputWriteFrameFullBufferZeroAcceptPartialFailure(t *testing.T) {
	boom := errors.New("partial write")
	fw := &partialWriteWriter{err: boom, failAt: 2}
	o := NewOutput(fw, 0, OutputOptions{FlushBytes: 1 << 20})
	defer o.Release()
	// 第一帧精确填满缓冲（首帧即时 flush；底层 Write #1 成功）。
	if _, err := o.WriteFrame(bytes.Repeat([]byte("a"), 4096)); err != nil {
		t.Fatal(err)
	}
	// 第二帧再次精确填满缓冲（未达阈值，驻留缓冲）。
	if _, err := o.WriteFrame(bytes.Repeat([]byte("b"), 4096)); err != nil {
		t.Fatal(err)
	}
	require.Equal(t, 4096, o.pendingBusiness, "两帧共 4096 业务字节驻留缓冲")
	// 第三帧：缓冲满 → bufio 先隐式 flush 旧业务（第 2 次底层 Write 部分失败、n==0）。
	_, err := o.WriteFrame([]byte("data: c\n\n"))
	require.ErrorIs(t, err, boom)
	require.True(t, o.WriteFailed())
	require.True(t, o.Committed())
	require.Equal(t, 2048, o.pendingBusiness, "隐式 flush 下行的 2048 字节须从 pendingBusiness 扣除（n==0 不得跳过结算）")
	require.True(t, o.BusinessFrameSent(), "部分下行的业务字节仍计真实下行")
	require.NotContains(t, fw.buf.String(), "data: c", "n==0 的新帧未被接受，不得下行")
}

// TestOutputClientCancelBeforeWriteFailure：客户端先取消（ctx 已取消）后写失败
// → 不计 selfCanceled（避免把客户端取消误记为写失败出口）。
func TestOutputClientCancelBeforeWriteFailure(t *testing.T) {
	bctx, bcancel := context.WithCancel(context.Background())
	bcancel() // 客户端先取消
	boom := errors.New("client gone")
	fw := &errorOnceWriter{err: boom}
	var selfCanceledCalled atomic.Bool
	o := NewOutput(fw, 0, OutputOptions{Ctx: bctx, Cancel: func() { selfCanceledCalled.Store(true) }})
	defer o.Release()
	_, err := o.WriteFrame([]byte("data: x\n\n"))
	require.ErrorIs(t, err, boom)
	require.True(t, o.WriteFailed())
	require.False(t, o.SelfCanceled(), "客户端先取消 → 不得标记 selfCanceled")
	require.True(t, selfCanceledCalled.Load(), "仍尝试取消上游（幂等 no-op）")
}
