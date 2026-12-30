// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sserelay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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

// 按真实字节位置截断，不依赖 bufio 拆成了几次 Write。
type segmentWriter struct {
	safeWriter
	cut      int
	short    bool
	flushErr error
}

func (w *segmentWriter) Write(p []byte) (int, error) {
	if w.cut < 0 || w.buf.Len()+len(p) <= w.cut {
		return w.safeWriter.Write(p)
	}
	n, _ := w.safeWriter.Write(p[:w.cut-w.buf.Len()])
	if w.short {
		w.short = false
		return n, nil
	}
	return n, io.ErrClosedPipe
}

func (w *segmentWriter) FlushError() error {
	w.Flush()
	return w.flushErr
}

func TestOutputSegmentedAcceptance(t *testing.T) {
	for _, size := range []int{4095, 4096, 4097, 16384} {
		pre := strings.Repeat("p", size)
		wire := pre + "business"
		for _, tc := range []struct {
			name     string
			cut      int
			delivery Delivery
			wantErr  error
		}{
			{"none", 0, DeliveryEnvelope, io.ErrClosedPipe},
			{"one", 1, DeliveryPrelude, io.ErrClosedPipe},
			{"partial", size - 1, DeliveryPrelude, io.ErrClosedPipe},
			{"boundary", size, DeliveryPrelude, io.ErrClosedPipe},
			{"first_business_byte", size + 1, DeliveryBusiness, io.ErrClosedPipe},
			{"flush", len(wire), DeliveryBusiness, io.ErrUnexpectedEOF},
			{"short", 1, DeliveryPrelude, io.ErrShortWrite},
		} {
			t.Run(fmt.Sprintf("%d/%s", size, tc.name), func(t *testing.T) {
				w := &segmentWriter{cut: tc.cut, short: tc.name == "short"}
				if tc.name == "flush" {
					w.flushErr = tc.wantErr
				}
				out := NewOutput(w, 0, OutputOptions{})
				defer out.Release()
				require.Equal(t, OutputState{}, out.State())
				flushed, err := out.writeBatch([][]byte{[]byte(pre)}, []byte("business"), Write)
				require.ErrorIs(t, err, tc.wantErr)
				require.False(t, flushed)
				require.True(t, out.Committed())
				require.Equal(t, tc.delivery == DeliveryBusiness, out.BusinessFrameSent())
				require.Equal(t, OutputState{
					Delivery: tc.delivery, WriteFailed: true, SelfCanceled: true, IOErr: tc.wantErr,
					DownstreamIOError: true, BusinessBytes: int64(max(0, tc.cut-size)),
				}, out.State())
				require.NoError(t, out.WriteError([]byte("late")))
				require.Equal(t, wire[:tc.cut], w.String())
			})
		}
	}
	for _, op := range []string{"drain", "heartbeat", "error"} {
		t.Run(op, func(t *testing.T) {
			w := &safeWriter{}
			out := NewOutput(w, 0, OutputOptions{})
			defer out.Release()
			require.NoError(t, out.Commit())
			require.NoError(t, out.Heartbeat())
			require.Equal(t, DeliveryEnvelope, out.State().Delivery)
			flushed, err := out.writeBatch(nil, []byte("opened"), Publish)
			require.NoError(t, err)
			require.True(t, flushed)
			for _, frame := range []string{"a", "b"} {
				flushed, err = out.writeBatch(nil, []byte(frame), Hold)
				require.NoError(t, err)
				require.False(t, flushed)
			}
			require.Equal(t, heartbeatFrame+"opened", w.String())
			want := heartbeatFrame + "openedab"
			switch op {
			case "heartbeat":
				require.NoError(t, out.Heartbeat())
				want += heartbeatFrame
			case "error":
				require.NoError(t, out.WriteError([]byte("error")))
				want += "error"
			default:
				require.NoError(t, out.DrainFlush())
			}
			require.Equal(t, want, w.String())
			require.Equal(t, DeliveryPrelude, out.State().Delivery)
			require.False(t, out.BusinessFrameSent())
		})
	}
	t.Run("implicit_prelude_flush", func(t *testing.T) {
		w := &segmentWriter{cut: 1}
		out := NewOutput(w, 0, OutputOptions{})
		defer out.Release()
		flushed, err := out.writeBatch([][]byte{bytes.Repeat([]byte("p"), 4096)}, []byte("last"), Publish)
		require.ErrorIs(t, err, io.ErrClosedPipe)
		require.False(t, flushed)
		require.Equal(t, "p", w.String())
		require.Equal(t, DeliveryPrelude, out.State().Delivery)
		require.Zero(t, w.Flushes())
	})
	t.Run("progress_then_error_group", func(t *testing.T) {
		for _, cut := range []int{1, 2, 3} {
			w := &segmentWriter{cut: cut}
			out := NewOutput(w, 0, OutputOptions{})
			_, err := out.writeBatch(nil, []byte("p"), Publish)
			require.NoError(t, err)
			_, err = out.writeBatch(nil, []byte("m"), Hold)
			require.NoError(t, err)
			require.ErrorIs(t, out.WriteError(bytes.Repeat([]byte("e"), 4097)), io.ErrClosedPipe)
			require.Equal(t, "pme"[:cut], w.String())
			require.True(t, out.WriteFailed())
			require.Equal(t, DeliveryPrelude, out.State().Delivery)
			out.Release()
		}
	})
	t.Run("not_a_write", func(t *testing.T) {
		w := &safeWriter{}
		out := NewOutput(w, 0, OutputOptions{})
		defer out.Release()
		for _, action := range []FrameAction{Drop, Defer} {
			flushed, err := out.writeBatch([][]byte{[]byte("pre")}, []byte("current"), action)
			require.Error(t, err)
			require.False(t, flushed)
		}
		flushed, err := out.writeBatch(nil, nil, WriteThrough)
		require.NoError(t, err)
		require.False(t, flushed)
		require.NoError(t, out.DrainFlush())
		require.Empty(t, w.String())
		require.Equal(t, OutputState{}, out.State())
	})
	t.Run("direct_write_needs_drain", func(t *testing.T) {
		w := &safeWriter{}
		out := NewOutput(w, 0, OutputOptions{FlushBytes: 1 << 20})
		defer out.Release()
		_, err := out.WriteFrame([]byte("first"))
		require.NoError(t, err)
		_, err = out.WriteFrame(bytes.Repeat([]byte("z"), 8192))
		require.NoError(t, err)
		require.NoError(t, out.DrainFlush())
		require.NoError(t, out.DrainFlush())
		require.Equal(t, 2, w.WriteCalls())
		require.Equal(t, 2, w.Flushes())
	})
}

func TestOutputFirstBusinessAfterProgress(t *testing.T) {
	w := &safeWriter{}
	out := NewOutput(w, 0, OutputOptions{FlushBytes: 5})
	defer out.Release()
	flushed, err := out.writeBatch([][]byte{[]byte("op"), []byte("en")}, []byte("ed"), Publish)
	require.NoError(t, err)
	require.True(t, flushed)
	require.True(t, out.Committed())
	require.False(t, out.BusinessFrameSent())
	require.Equal(t, "opened", w.String())
	require.Equal(t, 1, w.WriteCalls())
	require.Equal(t, 1, w.Flushes())
	flushed, err = out.writeBatch(nil, []byte("+"), Hold)
	require.NoError(t, err)
	require.False(t, flushed)
	ok, err := out.WriteFrame([]byte("abc"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "opened+abc", w.String())
	require.True(t, out.BusinessFrameSent())
	require.Equal(t, 3, w.WriteCalls()) // 前导、业务分段排空，共用一次真实 flush。
	require.Equal(t, 2, w.Flushes())
	_, err = out.WriteFrame([]byte("d"))
	require.NoError(t, err)
	require.Equal(t, "opened+abc", w.String())
	_, err = out.WriteFrame([]byte("e"))
	require.NoError(t, err)
	require.Equal(t, "opened+abcde", w.String())
	require.Equal(t, 3, w.Flushes())
}

func TestOutputBufferedBeforeFirstBusinessCanceled(t *testing.T) {
	for _, tc := range []struct {
		name, wire string
		initial    Delivery
		writes     int
	}{
		{"envelope", "", DeliveryEnvelope, 0},
		{"prelude", "pre", DeliveryPrelude, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := &safeWriter{}
			o := NewOutput(w, 0, OutputOptions{Ctx: ctx})
			defer o.Release()
			require.NoError(t, o.Commit())
			if tc.initial == DeliveryPrelude {
				_, err := o.writeBatch(nil, []byte("pre"), Publish)
				require.NoError(t, err)
			}
			cancel()
			// The first rejected flush can leave business bytes in bufio.
			// Without a first delivery, the next frame is not a continuation.
			for _, frame := range []string{"a", "b"} {
				ok, err := o.WriteFrame([]byte(frame))
				require.Equal(t, tc.wire, w.String())
				require.Equal(t, tc.writes, w.WriteCalls())
				require.Equal(t, OutputState{Delivery: tc.initial, FrameRefused: true}, o.State())
				require.False(t, ok, "frame %q: err=%v", frame, err)
				require.ErrorIs(t, err, context.Canceled)
			}
		})
	}
}

func TestOutputBufferedBusiness(t *testing.T) {
	for _, action := range []FrameAction{Write, WriteThrough} {
		for _, tc := range []struct {
			name      string
			threshold int
			cut       int
		}{
			{"threshold", 4098, -1}, // first byte counts until the next flush
			{"drain", 8192, -1},
			{"implicit_zero", 8192, 1},
			{"implicit_one", 8192, 2},
		} {
			t.Run(fmt.Sprintf("%v/%s", action, tc.name), func(t *testing.T) {
				w := &segmentWriter{cut: tc.cut}
				o := NewOutput(w, 0, OutputOptions{FlushBytes: tc.threshold})
				defer o.Release()
				flushed, err := o.writeBatch(nil, []byte("A"), action)
				require.NoError(t, err)
				require.True(t, flushed)
				middle := strings.Repeat("b", 4095)
				for _, part := range []string{middle, "c"} {
					ok, err := o.WriteFrame([]byte(part))
					require.NoError(t, err)
					require.True(t, ok)
				}
				require.Equal(t, "A", w.String())
				require.Equal(t, 1, w.WriteCalls())
				require.Equal(t, 1, w.Flushes())
				ok, err := o.WriteFrame([]byte("d")) // implicit write of the previous 4096 bytes
				want := "A" + middle + "cd"
				if tc.cut >= 0 {
					require.ErrorIs(t, err, io.ErrClosedPipe)
					require.False(t, ok)
					require.NoError(t, o.DrainFlush())
					require.NoError(t, o.WriteError([]byte("late")))
					require.Equal(t, want[:tc.cut], w.String())
					require.Equal(t, 2, w.WriteCalls())
					require.Equal(t, 1, w.Flushes())
					require.True(t, o.BusinessFrameSent())
					require.ErrorIs(t, o.IOErr(), io.ErrClosedPipe)
					return
				}
				require.NoError(t, err)
				require.True(t, ok)
				if tc.name == "drain" {
					require.Equal(t, "A"+middle+"c", w.String())
					require.Equal(t, 1, w.Flushes())
				} else {
					require.Equal(t, want, w.String())
					require.Equal(t, 2, w.Flushes())
				}
				require.NoError(t, o.DrainFlush())
				require.Equal(t, want, w.String())
				require.Equal(t, 3, w.WriteCalls())
				require.Equal(t, 2, w.Flushes())
			})
		}
	}
}

func TestOutputThroughReceipt(t *testing.T) {
	for _, tc := range []struct {
		name              string
		initial           string
		threshold, cut    int
		flushErr, wantErr error
		want              string
		flushes           int
	}{
		{"first", "", 0, -1, nil, nil, "terminal", 1},
		{"threshold", "delta", 13, -1, nil, nil, "deltaterminal", 2},
		{"forced", "delta", 0, -1, nil, nil, "deltaterminal", 2},
		{"no_terminal_byte", "delta", 0, 5, nil, io.ErrClosedPipe, "delta", 1},
		{"partial", "delta", 0, 6, nil, io.ErrClosedPipe, "deltat", 1},
		{"flush_error", "delta", 0, -1, io.ErrClosedPipe, io.ErrClosedPipe, "deltaterminal", 2},
		{"not_supported", "", 0, -1, http.ErrNotSupported, nil, "terminal", 1},
		{"wrapped_failure", "", 0, -1, fmt.Errorf("flush: %w", http.ErrNotSupported), http.ErrNotSupported, "terminal", 1},
		{"mixed_failure", "", 0, -1, errors.Join(http.ErrNotSupported, io.ErrClosedPipe), io.ErrClosedPipe, "terminal", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &segmentWriter{cut: tc.cut}
			out := NewOutput(w, 0, OutputOptions{FlushBytes: tc.threshold})
			defer out.Release()
			if tc.initial != "" {
				_, err := out.WriteFrame([]byte(tc.initial))
				require.NoError(t, err)
			}
			w.flushErr = tc.flushErr
			flushed, err := out.writeBatch(nil, []byte("terminal"), WriteThrough)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.wantErr == nil, flushed)
			require.Equal(t, tc.want, w.String())
			require.True(t, out.BusinessFrameSent())
			require.Equal(t, tc.wantErr != nil, out.State().DownstreamIOError)
			require.NoError(t, out.DrainFlush())
			require.Equal(t, tc.flushes, w.Flushes())
			ok, err := out.WriteFrame([]byte("tail"))
			require.NoError(t, err)
			require.Equal(t, tc.wantErr == nil, ok)
		})
	}
	t.Run("cut_at_buffered_delta", func(t *testing.T) {
		w := &segmentWriter{cut: len("firstsecond")}
		out := NewOutput(w, 0, OutputOptions{})
		defer out.Release()
		for _, frame := range []string{"first", "second"} {
			_, err := out.WriteFrame([]byte(frame))
			require.NoError(t, err)
		}
		require.Equal(t, "first", w.String(), "second delta must still be buffered")
		flushed, err := out.writeBatch(nil, []byte("terminal"), WriteThrough)
		require.ErrorIs(t, err, io.ErrClosedPipe)
		require.False(t, flushed)
		require.True(t, out.BusinessFrameSent())
		require.Equal(t, "firstsecond", w.String())
		require.Equal(t, 1, w.Flushes())
	})
	t.Run("plain_writer", func(t *testing.T) {
		w := &plainWriter{}
		out := NewOutput(w, 0, OutputOptions{})
		defer out.Release()
		flushed, err := out.writeBatch(nil, []byte("terminal"), WriteThrough)
		require.NoError(t, err)
		require.True(t, flushed)
		require.Equal(t, "terminal", w.buf.String())
	})
	t.Run("panic_release", func(t *testing.T) {
		w := &finalFlushWriter{ResponseRecorder: httptest.NewRecorder(), flush: func() error { panic("flush") }}
		out := NewOutput(w, 0, OutputOptions{WriteTimeout: 10 * time.Second})
		require.Panics(t, func() { _, _ = out.writeBatch([][]byte{[]byte("pre")}, []byte("terminal"), WriteThrough) })
		require.Equal(t, "preterminal", w.Body.String())
		out.Release()
		next := NewOutput(&safeWriter{}, 0, OutputOptions{})
		defer next.Release()
		require.Equal(t, OutputState{}, next.State())
		require.NoError(t, next.DrainFlush())
		require.False(t, next.Committed())
	})
}

type batchBudgetWriter struct {
	finalFlushWriter
	before func([]byte)
}

func (w *batchBudgetWriter) Write(p []byte) (int, error) {
	w.before(p)
	return w.ResponseRecorder.Write(p)
}

func TestOutputBatchBudget(t *testing.T) {
	t.Run("no_interleaved_heartbeat", func(t *testing.T) {
		w := &batchBudgetWriter{finalFlushWriter: finalFlushWriter{ResponseRecorder: httptest.NewRecorder()}}
		out := NewOutput(w, 0, OutputOptions{})
		defer out.Release()
		requested, done := make(chan struct{}), make(chan error, 1)
		w.before = func(p []byte) {
			if string(p) == "pre" {
				go func() {
					close(requested)
					done <- out.Heartbeat()
				}()
				<-requested
			}
		}
		flushed, err := out.writeBatch([][]byte{[]byte("pre")}, []byte("business"), Write)
		require.NoError(t, err)
		require.True(t, flushed)
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("heartbeat missing after batch")
		}
		require.Equal(t, "prebusiness"+heartbeatFrame, w.Body.String())
	})
	t.Run("hold_canceled_during_implicit_write", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w := &batchBudgetWriter{finalFlushWriter: finalFlushWriter{ResponseRecorder: httptest.NewRecorder()}}
		w.before = func(p []byte) {
			if p[0] == 'm' {
				cancel()
			}
		}
		out := NewOutput(w, 0, OutputOptions{Ctx: ctx, FlushBytes: 1 << 20})
		defer out.Release()
		_, err := out.writeBatch(nil, []byte("pre"), Publish)
		require.NoError(t, err)
		_, err = out.writeBatch(nil, bytes.Repeat([]byte("m"), 4096), Hold)
		require.NoError(t, err)
		flushed, err := out.writeBatch(nil, []byte("next"), Hold)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, flushed)
		require.Equal(t, OutputState{Delivery: DeliveryPrelude}, out.State())
		require.NoError(t, out.WriteError([]byte("late")))
		require.Equal(t, "pre"+strings.Repeat("m", 4096), w.Body.String())
	})
	for _, mode := range []string{"switch", "implicit", "direct", "terminal", "flush", "cancel", "cancel_flush"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := &batchBudgetWriter{finalFlushWriter: finalFlushWriter{ResponseRecorder: httptest.NewRecorder(), expired: make(chan struct{})}}
				out := NewOutput(w, time.Hour, OutputOptions{Ctx: ctx, WriteTimeout: 10 * time.Second})
				defer out.Release()
				started := time.Now()
				waitForDeadline := func() {
					select {
					case <-w.expired:
					case <-time.After(12 * time.Second):
						t.Fatal("deadline watcher did not break the write")
					}
				}
				pre := strings.Repeat("p", 4096)
				slots := [][]byte{[]byte(pre + pre), []byte(pre)}
				if mode == "implicit" {
					slots = append(slots, []byte("next"))
				} else if mode == "direct" {
					slots = append(slots, bytes.Repeat([]byte("d"), 8192))
				}
				businessWrites, flushes := 0, 0
				w.before = func(p []byte) {
					switch {
					case p[0] == 'b':
						businessWrites++
						if mode == "terminal" {
							waitForDeadline()
						}
					case w.Body.Len() == 0:
						<-time.After(6 * time.Second) // 消耗首槽预算，第二槽不可再有 10s。
					case mode == "cancel":
						cancel()
					case mode == "switch" || mode == "implicit" || mode == "direct":
						waitForDeadline()
					}
				}
				w.flush = func() error {
					flushes++
					if mode == "flush" {
						waitForDeadline()
					}
					if mode == "cancel_flush" {
						cancel()
					}
					return nil
				}
				flushed, err := out.writeBatch(slots, []byte("business"), WriteThrough)
				out.StopTimer()
				want := pre + pre + pre
				if mode == "terminal" || mode == "flush" || mode == "cancel_flush" {
					want += "business"
					require.Equal(t, 1, businessWrites)
				} else {
					require.Zero(t, businessWrites)
				}
				require.False(t, flushed)
				require.True(t, out.nextHeartbeat.IsZero())
				require.Equal(t, mode == "flush" || mode == "cancel_flush", flushes == 1)
				if mode == "cancel" || mode == "cancel_flush" {
					require.ErrorIs(t, err, context.Canceled)
					require.False(t, out.WriteFailed(), "ctx cancellation is not a writer failure")
					require.NoError(t, out.IOErr())
				} else {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.True(t, out.WriteFailed())
					require.True(t, out.SelfCanceled())
					require.ErrorIs(t, out.IOErr(), context.DeadlineExceeded)
					require.GreaterOrEqual(t, time.Since(started), 10*time.Second)
					require.LessOrEqual(t, time.Since(started), 11*time.Second)
				}
				require.NoError(t, out.WriteError([]byte("late")))
				require.Equal(t, want, w.Body.String())
				require.Equal(t, businessWrites != 0, out.BusinessFrameSent())
			})
		})
	}
}

type stalledOutput struct {
	*deadClientWriter
	block           string
	deadlines       []time.Time
	writes, flushes int
}

func (w *stalledOutput) Write(p []byte) (int, error) {
	w.writes++
	switch w.block {
	case "write":
		return w.deadClientWriter.Write(p)
	case "late":
		_, _ = w.deadClientWriter.Write(p)
	case "self":
		return 0, io.ErrClosedPipe
	case "slow":
		<-time.After(6 * time.Second)
	}
	return len(p), nil
}

func (w *stalledOutput) FlushError() error {
	w.flushes++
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
	cancel          context.CancelFunc
	setErr          error
	onFlush         func()
}

func newPendingDeadline() *pendingDeadline {
	return &pendingDeadline{ResponseRecorder: httptest.NewRecorder(), entered: make(chan struct{}), resume: make(chan struct{})}
}

func (w *pendingDeadline) Write(p []byte) (int, error) {
	if w.cancel == nil {
		return w.ResponseRecorder.Write(p)
	}
	w.cancel()
	<-w.entered
	panic("terminal")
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

type scopedDeadlineWriter struct {
	safeWriter
	deadlines               []time.Time
	onArm, onFlush, onClear func()
	armErr, clearErr        error
	onWrite                 func()
}

func (w *scopedDeadlineWriter) SetWriteDeadline(d time.Time) error {
	w.deadlines = append(w.deadlines, d)
	if d.IsZero() {
		if w.onClear != nil {
			w.onClear()
		}
		return w.clearErr
	}
	if len(w.deadlines) == 1 && w.onArm != nil {
		w.onArm()
	}
	return w.armErr
}

func (w *scopedDeadlineWriter) Write(p []byte) (int, error) {
	if w.onWrite != nil {
		w.onWrite()
	}
	return w.safeWriter.Write(p)
}

func (w *scopedDeadlineWriter) FlushError() error {
	if w.onFlush != nil {
		w.onFlush()
	}
	w.Flush()
	return nil
}

func TestOutputWriteDeadline(t *testing.T) {
	for _, mode := range []string{"revoked", "unsupported", "returned"} {
		t.Run("heartbeat_handoff/"+mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ready := make(chan struct{})
				owner := &delayedWatchContext{Context: ctx, ready: ready}
				d := time.Now().Add(time.Minute)
				w := &scopedDeadlineWriter{}
				if mode == "unsupported" {
					w.armErr = http.ErrNotSupported
				}
				if mode != "returned" {
					w.onFlush = cancel
				}
				o := NewOutput(w, 0, OutputOptions{Ctx: owner, WriteDeadline: d, WriteTimeout: time.Minute})
				synctest.Wait() // only the watcher can have entered Done
				err := o.Heartbeat()
				cancel()
				close(ready) // observe cancellation only after the writer retired
				o.watchWG.Wait()
				state := o.State()
				require.False(t, o.ReleaseAndReportDeadline(), "no watcher interrupted a write")
				require.Equal(t, heartbeatFrame, w.String())
				require.Equal(t, 1, w.Flushes())
				require.True(t, time.Now().Before(d))
				if mode == "returned" {
					require.NoError(t, err)
					require.Equal(t, []time.Time{d, {}}, w.deadlines)
				} else {
					require.ErrorIs(t, err, context.Canceled)
					require.Equal(t, []time.Time{d}, w.deadlines)
				}
				require.False(t, state.DownstreamIOError || state.WriteDeadlineWon || state.WriteFailed || state.WriteBudgetClaimed)
				require.NoError(t, state.IOErr)
				require.Equal(t, OutputState{Delivery: DeliveryEnvelope, GuardUnreturned: mode == "revoked"}, state,
					"a retained D vetoes lending without claiming expiry or I/O failure")
			})
		})
	}
	t.Run("earlier_owner_cap", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := time.Now().Add(2 * time.Second)
			ctx, cancel := context.WithDeadline(t.Context(), d)
			defer cancel()
			w := &scopedDeadlineWriter{}
			o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteDeadline: d.Add(time.Second)})
			defer o.Release()
			require.NoError(t, o.Heartbeat())
			require.Equal(t, []time.Time{d, {}}, w.deadlines)
		})
	})
	t.Run("owner_deadline_wins_tie", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := time.Now().Add(time.Second)
			ctx, cancel := context.WithDeadline(t.Context(), d)
			defer cancel()
			w := &scopedDeadlineWriter{onFlush: func() { <-ctx.Done() }}
			o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteDeadline: d})
			defer o.Release()
			flushed, err := o.writeBatch(nil, []byte("end"), WriteThrough)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.False(t, flushed)
			require.Equal(t, OutputState{Delivery: DeliveryBusiness, BusinessBytes: 3, GuardUnreturned: true}, o.State())
			require.Equal(t, []time.Time{d}, w.deadlines)
		})
	})
	t.Run("buffered_progress", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := time.Now().Add(time.Minute)
			w := &scopedDeadlineWriter{}
			o := NewOutput(w, 0, OutputOptions{WriteDeadline: d})
			defer o.Release()
			_, err := o.writeBatch(nil, []byte("opened"), Publish)
			require.NoError(t, err)
			_, err = o.writeBatch(nil, []byte("more"), Hold)
			require.NoError(t, err)
			require.Equal(t, []time.Time{d, {}}, w.deadlines)
			require.NoError(t, o.DrainFlush())
			require.Equal(t, "openedmore", w.String())
			require.Equal(t, []time.Time{d, {}, d, {}}, w.deadlines)
		})
	})
	t.Run("physical_blocks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := time.Now().Add(time.Minute)
			w := &scopedDeadlineWriter{}
			o := NewOutput(w, 0, OutputOptions{WriteDeadline: d})
			defer o.Release()
			require.Empty(t, w.deadlines)
			require.NoError(t, o.Commit())
			_, err := o.WriteFrame([]byte("first"))
			require.NoError(t, err)
			_, err = o.WriteFrame([]byte("buffered"))
			require.NoError(t, err)
			require.Equal(t, []time.Time{d, {}, d, {}}, w.deadlines)
			require.NoError(t, o.Heartbeat()) // nested drain must not re-arm
			_, err = o.WriteFrame(make([]byte, 8193))
			require.NoError(t, err)
			_, err = o.WriteFrame([]byte("tail"))
			require.NoError(t, err)
			require.NoError(t, o.DrainFlush())
			require.NoError(t, o.WriteError([]byte("error")))
			require.Equal(t, []time.Time{d, {}, d, {}, d, {}, d, {}, d, {}, d, {}}, w.deadlines)
		})
	})
	for _, mode := range []string{"ordinary_cancel", "unsupported_cancel", "unsupported_late", "unsupported_live", "segment_late", "batch", "clear_after_disarm"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				d := time.Now().Add(time.Second)
				w := &scopedDeadlineWriter{}
				late := func() { <-time.After(time.Second) }
				stop := func() { cancel(); synctest.Wait() }
				if strings.HasPrefix(mode, "unsupported") {
					w.armErr = http.ErrNotSupported
				}
				switch mode {
				case "ordinary_cancel", "unsupported_cancel":
					w.onArm = stop
				case "unsupported_late":
					w.onArm = late
				case "segment_late":
					w.onWrite = late
				case "clear_after_disarm":
					w.onClear = stop
				}
				o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteDeadline: d})
				src := strings.NewReader("data: a\n\ndata: b\n\ndata: c\n\n")
				result := RelayWithResult(ctx, w, src, Config{Output: o, ProcessFrame: func(e Event, _ FrameState) ([]byte, FrameAction, error) {
					if string(e.Data) == "c" {
						return []byte("biz"), WriteThrough, nil
					}
					return e.Data, Hold, nil
				}})
				state := o.State()
				require.False(t, o.ReleaseAndReportDeadline())
				require.False(t, state.GuardExpiredBeforeWrite)
				require.False(t, state.DownstreamIOError)
				require.Equal(t, mode == "segment_late", state.WriteFailed)
				require.Equal(t, mode == "segment_late", state.WriteDeadlineWon)
				switch mode {
				case "ordinary_cancel", "unsupported_cancel", "unsupported_late":
					require.True(t, state.FrameRefused)
					require.False(t, result.Through)
					require.Zero(t, w.WriteCalls())
					if mode == "ordinary_cancel" {
						require.Equal(t, []time.Time{d, {}}, w.deadlines)
					} else {
						require.Equal(t, []time.Time{d}, w.deadlines)
					}
					if mode == "unsupported_late" {
						require.ErrorIs(t, result.Err, context.DeadlineExceeded)
					} else {
						require.ErrorIs(t, result.Err, context.Canceled)
					}
				case "segment_late":
					require.ErrorIs(t, result.Err, context.DeadlineExceeded)
					require.Equal(t, "ab", w.String())
					require.Zero(t, w.Flushes())
					require.Equal(t, DeliveryPrelude, state.Delivery)
					require.False(t, result.Through)
					require.Equal(t, []time.Time{d}, w.deadlines)
				default:
					require.Equal(t, "abbiz", w.String())
					require.Equal(t, 1, w.Flushes())
					require.True(t, result.Through)
					require.False(t, state.FrameRefused)
					if mode == "unsupported_live" {
						require.Equal(t, []time.Time{d}, w.deadlines)
					} else {
						require.Equal(t, []time.Time{d, {}}, w.deadlines)
					}
				}
			})
		})
	}
	for _, mode := range []string{"cancel before write", "after flush"} {
		t.Run("clear error/"+mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			d := time.Now().Add(time.Minute)
			w := &scopedDeadlineWriter{clearErr: context.DeadlineExceeded}
			if mode == "cancel before write" {
				w.onArm = cancel
			}
			o := NewOutput(w, 0, OutputOptions{Ctx: ctx, Cancel: cancel, WriteDeadline: d})
			defer o.Release()
			ok, err := o.WriteFrame([]byte("first"))
			require.Error(t, err)
			require.False(t, ok)
			ok, _ = o.WriteFrame([]byte("later"))
			require.False(t, ok)
			o.Finish()
			require.False(t, o.State().WriteDeadlineWon, "a reset error is not the guard clock")
			require.Equal(t, mode == "after flush", o.WriteFailed())
			require.Equal(t, mode == "after flush", o.BusinessFrameSent())
			require.Equal(t, mode == "cancel before write", o.State().GuardExpiredBeforeWrite)
			require.True(t, o.State().GuardUnreturned, "failed disarm never permits reuse")
			require.Equal(t, []time.Time{d, {}}, w.deadlines)
		})
	}
	for _, mode := range []string{"expired", "install", "install elapsed", "heartbeat elapsed", "flush", "late"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				now := time.Now()
				d := now.Add(time.Second)
				w := &scopedDeadlineWriter{}
				stop := func() { cancel(); synctest.Wait() }
				switch mode {
				case "expired":
					d = now
				case "install":
					w.onArm = stop
				case "install elapsed", "heartbeat elapsed":
					w.onArm = func() { <-time.After(time.Second) }
				case "flush":
					w.onFlush = stop
				case "late":
					w.onFlush = func() { <-time.After(time.Second) }
				}
				o := NewOutput(w, 0, OutputOptions{Ctx: ctx, Cancel: cancel, WriteDeadline: d, WriteTimeout: 10 * time.Second})
				defer o.Release()
				if mode == "heartbeat elapsed" {
					require.ErrorIs(t, o.Heartbeat(), context.DeadlineExceeded)
				} else {
					ok, err := o.WriteFrame([]byte("first"))
					require.Error(t, err)
					require.False(t, ok)
				}
				o.Finish()
				require.Equal(t, mode == "expired" || mode == "install" || mode == "install elapsed", o.State().FrameRefused)
				require.Equal(t, mode == "late", o.WriteFailed())
				require.False(t, o.State().DownstreamIOError)
				require.Equal(t, mode == "late", o.State().WriteDeadlineWon)
				require.Equal(t, mode == "flush" || mode == "late", o.BusinessFrameSent())
				require.Equal(t, mode == "install elapsed" || mode == "heartbeat elapsed", o.State().GuardExpiredBeforeWrite)
				require.Equal(t, mode != "expired" && mode != "install", o.State().GuardUnreturned)
				if !o.BusinessFrameSent() {
					require.False(t, o.Committed())
					require.False(t, o.BusinessFrameSent())
					require.Zero(t, w.WriteCalls())
				} else {
					require.Equal(t, 1, w.WriteCalls())
				}
				switch mode {
				case "expired":
					require.Empty(t, w.deadlines)
				case "install":
					require.Equal(t, []time.Time{d, {}}, w.deadlines, "no physical block claimed")
				case "flush":
					require.Equal(t, []time.Time{d, now}, w.deadlines, "do not undo a break")
				case "install elapsed", "heartbeat elapsed", "late":
					require.Equal(t, []time.Time{d}, w.deadlines, "do not renew an expired guard")
				}
			})
		})
	}
}

// The footer guard applies only while idle. The same watcher must still
// unblock an in-flight terminal, late frame, drain or heartbeat.
func TestRelayThroughWatch(t *testing.T) {
	for _, budget := range []time.Duration{0, 10 * time.Second} {
		for _, mode := range []string{"idle", "terminal", "tail_write", "tail_flush", "heartbeat"} {
			t.Run(mode+"/"+budget.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					w := &stalledOutput{deadClientWriter: &deadClientWriter{deadlineCh: make(chan struct{})}}
					out := NewOutput(w, 0, OutputOptions{Ctx: ctx, Cancel: cancel, WriteTimeout: budget})
					defer out.Release()
					time.AfterFunc(time.Second, cancel)
					watchdog := time.AfterFunc(5*time.Second, func() { w.deadClientWriter.SetWriteDeadline(time.Now()) })
					defer watchdog.Stop()
					start := time.Now()
					src := io.MultiReader(strings.NewReader("data: terminal\n\n"), relayReadFunc(func([]byte) (int, error) {
						switch mode {
						case "idle":
							<-ctx.Done()
							<-time.After(time.Second)
						case "heartbeat":
							w.block = "write"
							return 0, out.Heartbeat()
						case "tail_write":
							w.block = "write"
						case "tail_flush":
							w.block = "flush"
						}
						return 0, io.EOF
					}), strings.NewReader("data: tail\n\n"))
					result := RelayWithResult(ctx, w, src, Config{Output: out, ProcessFrame: func(ev Event, _ FrameState) ([]byte, FrameAction, error) {
						if string(ev.Data) == "terminal" {
							if mode == "terminal" {
								w.block = "flush"
							}
							return ev.Raw, WriteThrough, nil
						}
						return ev.Raw, Write, nil
					}})
					out.Finish()
					require.Error(t, result.Err)
					require.Equal(t, mode != "terminal", result.Through)
					if mode == "idle" {
						require.Empty(t, w.deadlines)
					} else {
						require.Equal(t, time.Second, time.Since(start))
						require.Len(t, w.deadlines, 1)
					}
				})
			})
		}
	}
}

// A deadline can unblock a Write or Flush that still reports success. Wait
// until the relay watcher actually reaches the wire before returning from it.
func TestRelayThroughLateSuccess(t *testing.T) {
	const pre, end = "data: pre\n\n", "data: terminal\n\n"
	for _, owner := range []string{"nil", "different", "same", "managed", "internal"} {
		for _, tc := range []struct {
			mode        string
			deadlineErr error
		}{
			{"prefix", nil}, {"flush", nil}, {"writer_error", nil}, {"live", nil},
			{"prefix", http.ErrNotSupported}, {"flush", http.ErrNotSupported},
		} {
			name := owner + "/" + tc.mode
			if tc.deadlineErr != nil {
				name += "_unsupported"
			}
			t.Run(name, func(t *testing.T) {
				mode := tc.mode
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := &batchBudgetWriter{finalFlushWriter: finalFlushWriter{
					ResponseRecorder: httptest.NewRecorder(), expired: make(chan struct{}), deadlineErr: tc.deadlineErr,
				}}
				expire := func() {
					cancel()
					select {
					case <-w.expired:
					case <-time.After(3 * time.Second):
						t.Fatal("relay watcher did not revoke the write")
					}
				}
				w.before = func(p []byte) {
					if mode == "prefix" && string(p) == pre {
						expire()
					}
				}
				flushes := 0
				w.flush = func() error {
					flushes++
					if mode == "flush" || mode == "writer_error" {
						expire()
					}
					if mode == "writer_error" {
						return io.ErrClosedPipe
					}
					return nil
				}
				cfg := Config{ProcessFrame: func(ev Event, _ FrameState) ([]byte, FrameAction, error) {
					if string(ev.Data) == "pre" {
						return ev.Raw, Hold, nil
					}
					return ev.Raw, WriteThrough, nil
				}}
				if owner != "internal" {
					var opts OutputOptions
					switch owner {
					case "different":
						opts.Ctx = t.Context()
					case "same", "managed":
						opts.Ctx = ctx
						if owner == "managed" {
							opts.WriteTimeout = 10 * time.Second
						}
					}
					cfg.Output = NewOutput(w, 0, opts)
				}
				result := RelayWithResult(ctx, w, strings.NewReader(pre+end), cfg)
				if out := cfg.Output; out != nil {
					state := out.State()
					if mode != "live" {
						require.NoError(t, out.WriteError([]byte("late")), "a canceled relay may not supplement even on a wire without deadline support")
					}
					require.Equal(t, mode != "live" && tc.deadlineErr == nil, out.ReleaseAndReportDeadline())
					require.Equal(t, mode == "writer_error", state.WriteFailed)
					require.Equal(t, mode != "prefix", state.Delivery == DeliveryBusiness)
				}
				require.Nil(t, result.ReadErr)
				switch mode {
				case "live":
					require.NoError(t, result.Err)
				case "writer_error":
					require.ErrorIs(t, result.Err, io.ErrClosedPipe)
				default:
					require.ErrorIs(t, result.Err, context.Canceled)
				}
				if mode == "prefix" {
					require.Equal(t, pre, w.Body.String())
					require.Zero(t, flushes)
				} else {
					require.Equal(t, pre+end, w.Body.String())
					require.Equal(t, 1, flushes)
				}
				require.Equal(t, mode == "live", result.Through)
			})
		}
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

type finalFlushWriter struct {
	*httptest.ResponseRecorder
	expired     chan struct{}
	deadlineErr error
	flush       func() error
}

func (w *finalFlushWriter) SetWriteDeadline(time.Time) error {
	close(w.expired)
	return w.deadlineErr
}

func (w *finalFlushWriter) FlushError() error {
	if w.flush != nil {
		return w.flush()
	}
	w.Flush()
	return nil
}

type guardedErrorWriter struct {
	*finalFlushWriter
	set func(time.Time) error
}

func (w *guardedErrorWriter) SetWriteDeadline(at time.Time) error { return w.set(at) }

func TestOutputBoundFinalWrite(t *testing.T) {
	group := []byte("event: error\ndata: {}\n\n")
	for _, elapsed := range []time.Duration{1400 * time.Millisecond, 1600 * time.Millisecond, 2100 * time.Millisecond} {
		t.Run("managed_prior/"+elapsed.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				w := &scopedDeadlineWriter{}
				o := NewOutput(w, 0, OutputOptions{Ctx: t.Context(), WriteTimeout: time.Second})
				synctest.Wait() // the watcher samples at 1s, 2s, ...
				require.NoError(t, o.Commit())
				<-time.After(250 * time.Millisecond)
				prior := start.Add(1500 * time.Millisecond)
				require.NoError(t, http.NewResponseController(w).SetWriteDeadline(prior))
				w.onFlush = func() {
					require.Equal(t, 250*time.Millisecond, time.Since(start))
					<-time.After(time.Until(start.Add(elapsed)))
				}
				err := o.WriteBoundedError(group, 2*time.Second, prior)
				sealed := o.finished
				state := o.State()
				expired := o.ReleaseAndReportDeadline()
				require.Equal(t, elapsed, time.Since(start))
				require.Equal(t, string(group), w.String())
				require.Equal(t, 2, w.Flushes())
				require.False(t, state.DownstreamIOError)
				require.Equal(t, elapsed > 2*time.Second, state.WriteBudgetClaimed)
				require.Equal(t, state.WriteBudgetClaimed, expired)
				if time.Now().Before(prior) {
					require.NoError(t, err)
					require.True(t, sealed)
					require.False(t, state.WriteFailed)
				} else {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.False(t, sealed)
					require.True(t, state.WriteFailed)
					require.Equal(t, !state.WriteBudgetClaimed, state.WriteDeadlineWon)
				}
				require.Equal(t, []time.Time{prior}, w.deadlines, "never extend or remove an inherited deadline")
			})
		})
	}
	t.Run("managed_prior_shortened", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := &scopedDeadlineWriter{}
			o := NewOutput(w, 0, OutputOptions{WriteTimeout: time.Second})
			defer o.Release()
			require.NoError(t, o.Commit())
			prior := time.Now().Add(3 * time.Second)
			require.NoError(t, http.NewResponseController(w).SetWriteDeadline(prior))
			limit := 1500 * time.Millisecond
			require.NoError(t, o.WriteBoundedError(group, limit, prior))
			require.Equal(t, []time.Time{prior, time.Now().Add(limit), prior}, w.deadlines)
			require.False(t, o.State().GuardUnreturned)
		})
	})
	for _, cap := range []time.Duration{time.Second, time.Minute} {
		t.Run("logical_cap/"+cap.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := &scopedDeadlineWriter{}
				now := time.Now()
				d := now.Add(cap)
				o := NewOutput(w, 0, OutputOptions{WriteDeadline: d})
				defer o.Release()
				require.NoError(t, o.Heartbeat())
				require.NoError(t, o.WriteBoundedError(group, 10*time.Second, time.Time{}))
				require.Equal(t, []time.Time{d, {}, now.Add(min(cap, 10*time.Second)), {}}, w.deadlines)
				require.Equal(t, heartbeatFrame+string(group), w.String())
			})
		})
	}
	for _, armed := range []time.Duration{-time.Second, time.Second, 4 * time.Second, time.Minute} {
		t.Run(armed.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := &stalledOutput{deadClientWriter: &deadClientWriter{deadlineCh: make(chan struct{})}}
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
				defer cancel()
				o := NewOutput(w, 0, OutputOptions{Ctx: ctx})
				defer o.Release()
				require.NoError(t, o.Heartbeat())
				start := time.Now()
				prior := start.Add(armed)
				require.NoError(t, w.SetWriteDeadline(prior))
				err := o.WriteBoundedError(group, 10*time.Second, prior)
				if armed < 0 {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				} else {
					require.NoError(t, err)
				}
				if armed <= 4*time.Second {
					require.Equal(t, []time.Time{prior}, w.deadlines)
				} else {
					require.Equal(t, []time.Time{prior, start.Add(4 * time.Second), prior}, w.deadlines)
				}
			})
		})
	}
	for _, mode := range []string{"managed", "earlier_arm", "unsupported"} {
		t.Run("last_flush_without_local_guard/"+mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := &scopedDeadlineWriter{}
				var prior time.Time
				var timeout time.Duration
				switch mode {
				case "managed":
					timeout = 10 * time.Second
				case "earlier_arm":
					prior = time.Now().Add(time.Second)
					require.NoError(t, w.SetWriteDeadline(prior))
				case "unsupported":
					w.armErr = http.ErrNotSupported
				}
				o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteTimeout: timeout})
				defer o.Release()
				require.NoError(t, o.Commit())
				w.onFlush = func() { cancel(); synctest.Wait() }
				require.NoError(t, o.WriteBoundedError(group, 10*time.Second, prior))
				require.True(t, o.finished)
				require.False(t, o.WriteFailed())
				require.Equal(t, string(group), w.String())
				require.Len(t, w.deadlines, 1, "do not return an unowned guard")
			})
		})
	}
	for _, mode := range []string{"success", "cancel on arm", "late arm", "cancel in flush", "late flush", "no flush", "restore fails"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := &guardedErrorWriter{finalFlushWriter: &finalFlushWriter{ResponseRecorder: httptest.NewRecorder()}}
				o := NewOutput(w, 0, OutputOptions{Ctx: ctx})
				defer o.Release()
				require.NoError(t, o.Commit())
				var deadlines []time.Time
				limit := time.Now().Add(2 * time.Second)
				w.set = func(at time.Time) error {
					deadlines = append(deadlines, at)
					switch mode {
					case "cancel on arm":
						cancel() // nil WriteError no-op is not proof of a flush
					case "late arm":
						<-time.After(2 * time.Second)
					}
					if at.IsZero() && mode == "restore fails" {
						return io.ErrClosedPipe
					}
					return nil
				}
				w.flush = func() error {
					require.Equal(t, []time.Time{limit}, deadlines, "guard must stay through the final flush")
					switch mode {
					case "cancel in flush":
						cancel()
					case "late flush":
						<-time.After(2 * time.Second)
					case "no flush":
						return http.ErrNotSupported
					}
					return nil
				}
				err := o.WriteBoundedError(group, 2*time.Second, time.Time{})
				want := []time.Time{limit}
				switch mode {
				case "success", "restore fails":
					want = append(want, time.Time{})
					if mode == "restore fails" {
						require.ErrorIs(t, err, io.ErrClosedPipe)
					} else {
						require.NoError(t, err)
					}
					require.NoError(t, o.WriteError(group), "the flushed group is already sealed")
				case "late arm", "late flush":
					require.ErrorIs(t, err, context.DeadlineExceeded)
				case "cancel in flush":
					require.ErrorIs(t, err, context.Canceled)
				default:
					require.NoError(t, err)
				}
				require.Equal(t, want, deadlines)
				if mode == "cancel on arm" || mode == "late arm" {
					require.Empty(t, w.Body.String())
				} else {
					require.Equal(t, string(group), w.Body.String())
				}
			})
		})
	}
}

func TestOutputFinalWriteJoins(t *testing.T) {
	group := []byte("event: error\ndata: {}\n\nevent: failed\ndata: {}\n\n")
	boom := errors.New("flush failed")
	for _, mode := range []string{"success", "uncommitted", "empty", "already_failed", "panic", "flush_error", "claimed"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := &finalFlushWriter{ResponseRecorder: httptest.NewRecorder(), expired: make(chan struct{})}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				out := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteTimeout: 10 * time.Second})
				if mode != "uncommitted" {
					require.NoError(t, out.Commit())
				}
				switch mode {
				case "success":
					require.NoError(t, out.WriteError(group))
					require.NoError(t, out.WriteError(group)) // 禁写来自终写封口，不依赖后面的 cancel。
					require.Equal(t, string(group), w.Body.String())
				case "uncommitted", "empty":
					frame := group
					if mode == "empty" {
						frame = nil
					}
					require.NoError(t, out.WriteError(frame))
					ok, err := out.WriteFrame([]byte("data: still open\n\n"))
					require.NoError(t, err)
					require.True(t, ok)
					require.Equal(t, "data: still open\n\n", w.Body.String())
				case "already_failed", "flush_error":
					w.flush = func() error { return boom }
					if mode == "already_failed" {
						require.ErrorIs(t, out.Heartbeat(), boom)
						require.NoError(t, out.WriteError(group))
						require.Equal(t, heartbeatFrame, w.Body.String())
					} else {
						require.ErrorIs(t, out.WriteError(group), boom)
					}
					require.ErrorIs(t, out.IOErr(), boom)
				case "panic":
					w.flush = func() error { panic(boom) }
					require.Panics(t, func() { _ = out.WriteError(group) })
				case "claimed":
					w.flush = func() error {
						select {
						case <-w.expired:
							return nil // The watcher won despite this late success.
						case <-time.After(12 * time.Second):
							return boom
						}
					}
					require.ErrorIs(t, out.WriteError(group), context.DeadlineExceeded)
					require.ErrorIs(t, out.IOErr(), context.DeadlineExceeded)
				}
				cancel()
				synctest.Wait()
				if mode == "success" {
					require.False(t, out.BusinessFrameSent())
					require.False(t, out.ReleaseAndReportDeadline(), "cleanup must not expire the final chunk")
				} else {
					require.False(t, out.finished, "no successful final write")
					require.Equal(t, mode == "claimed", out.ReleaseAndReportDeadline(), "only the in-flight timeout can expire the wire")
				}
			})
		})
	}
}

type delayedWatchContext struct {
	context.Context
	ready <-chan struct{}
	first atomic.Bool
}

func (c *delayedWatchContext) Done() <-chan struct{} {
	if c.first.CompareAndSwap(false, true) {
		<-c.ready // hold the watcher, not later admission checks
	}
	return c.Context.Done()
}

func TestOutputSeal(t *testing.T) {
	for _, method := range []string{"Finish", "WriteError"} {
		t.Run("sealed_while_timer_drains/"+method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := httptest.NewRecorder()
				o := NewOutput(w, time.Hour, OutputOptions{Ctx: t.Context(), WriteTimeout: time.Minute})
				want := ""
				if method == "WriteError" {
					require.NoError(t, o.Commit())
					want = "final"
				}
				// Hold the timer join open for one queued callback. Timer stop and
				// seal must already exclude both periodic and explicit heartbeats.
				o.timerWG.Add(1)
				done := make(chan struct{})
				var err error
				go func() {
					if method == "WriteError" {
						err = o.WriteError([]byte(want))
					} else {
						o.Finish()
					}
					close(done)
				}()
				synctest.Wait()
				unlocked := o.mu.TryLock()
				var heartbeatErr error
				if unlocked {
					o.mu.Unlock()
					o.fireHeartbeat()
					heartbeatErr = o.Heartbeat()
				}
				early := false
				select {
				case <-done:
					early = true
				default:
				}
				o.timerWG.Done()
				<-done
				require.False(t, o.ReleaseAndReportDeadline())
				require.True(t, unlocked, "held the writer lock across the timer join")
				require.False(t, early, "did not wait for the timer callback")
				require.NoError(t, err)
				require.NoError(t, heartbeatErr)
				require.Equal(t, want, w.Body.String())
				require.Equal(t, method == "WriteError", w.Flushed)
			})
		})
	}
	t.Run("stop_and_cancel_both_ready", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := &stalledOutput{deadClientWriter: &deadClientWriter{deadlineCh: make(chan struct{})}}
			ready, done := make(chan struct{}), make(chan struct{})
			o := NewOutput(w, 0, OutputOptions{Ctx: &delayedWatchContext{Context: ctx, ready: ready}, WriteTimeout: time.Minute})
			go func() { o.Finish(); close(done) }()
			synctest.Wait() // stop published; watcher still fetching its signal
			cancel()
			close(ready)
			<-done
			require.False(t, o.ReleaseAndReportDeadline())
			require.Empty(t, w.deadlines)
		})
	})
	t.Run("error_joins_watcher", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ready, done := make(chan struct{}), make(chan error, 1)
			w := httptest.NewRecorder()
			ctx := &delayedWatchContext{Context: t.Context(), ready: ready}
			o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteTimeout: time.Minute})
			synctest.Wait() // only the watcher can be waiting on ready
			require.NoError(t, o.Commit())
			go func() { done <- o.WriteError([]byte("error")) }()
			synctest.Wait()
			early := false
			select {
			case <-done:
				early = true
			default:
			}
			unlocked := o.mu.TryLock()
			if unlocked {
				o.mu.Unlock()
			}
			close(ready)
			if !early {
				require.NoError(t, <-done)
			}
			require.Equal(t, "error", w.Body.String())
			o.Finish()
			require.False(t, o.ReleaseAndReportDeadline())
			require.False(t, early, "WriteError returned before the watcher exited")
			require.True(t, unlocked, "WriteError waited while holding the output lock")
		})
	})
	t.Run("ordinary_error_before_cancel", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := httptest.NewRecorder()
			o := NewOutput(w, 0, OutputOptions{Ctx: ctx})
			require.NoError(t, Relay(ctx, w, strings.NewReader("data: x\n\n"), Config{Output: o}))
			require.NoError(t, o.WriteError([]byte("error")))
			joined := make(chan struct{}, 1)
			go func() { o.watchWG.Wait(); joined <- struct{}{} }()
			synctest.Wait()
			waiting := true
			select {
			case <-joined:
				waiting = false
			default:
			}
			cancel()
			if waiting {
				<-joined
			}
			require.False(t, o.ReleaseAndReportDeadline())
			require.Equal(t, "data: x\n\nerror", w.Body.String())
			require.False(t, waiting, "ordinary watcher outlived WriteError")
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
				// Hold a real Flush until the watcher is in SetWriteDeadline.
				w.onFlush = func() { cancel(); <-w.entered }
				done := make(chan error, 1)
				if tc.terminal {
					go func() { done <- o.WriteError([]byte("error")) }()
					<-w.entered
				} else {
					require.ErrorIs(t, o.Heartbeat(), context.Canceled)
					require.False(t, o.WriteFailed())
					go func() { o.Finish(); done <- nil }()
				}
				synctest.Wait()
				earlyReturn := false
				select {
				case <-done:
					earlyReturn = true
				default:
				}
				unlocked := o.mu.TryLock()
				if unlocked {
					o.mu.Unlock()
				}
				close(w.resume)
				if !earlyReturn {
					require.NoError(t, <-done)
				}
				require.Equal(t, tc.installed, o.ReleaseAndReportDeadline())
				require.False(t, earlyReturn)
				require.True(t, unlocked, "waited for setter while holding the output lock")
				if tc.terminal {
					require.Equal(t, "error", w.Body.String())
				} else {
					require.Equal(t, heartbeatFrame, w.Body.String())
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
			sealed := o.finished
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.ErrorIs(t, o.IOErr(), err)
			require.True(t, o.SelfCanceled())
			require.True(t, o.WriteFailed())
			require.False(t, o.BusinessFrameSent())
			require.GreaterOrEqual(t, time.Since(start), 10*time.Second)
			require.LessOrEqual(t, time.Since(start), 11*time.Second)
			done := make(chan struct{})
			go func() { o.Finish(); close(done) }()
			synctest.Wait()
			close(resumeCancel)
			<-done
			require.True(t, o.ReleaseAndReportDeadline(), "stop cannot revoke a claimed write")
			require.False(t, sealed)
		})
	})
	t.Run("failed_write_does_not_wait_for_claimed_cancel", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			resume := make(chan struct{})
			w := &finalFlushWriter{ResponseRecorder: httptest.NewRecorder(), expired: make(chan struct{})}
			o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteTimeout: time.Second, Cancel: func() { cancel(); <-resume }})
			require.NoError(t, o.Commit())
			w.flush = func() error { <-ctx.Done(); return io.ErrClosedPipe }
			done := make(chan error, 1)
			go func() { done <- o.WriteError([]byte("failed")) }()
			<-ctx.Done()
			synctest.Wait()
			select {
			case err := <-done:
				require.ErrorIs(t, err, io.ErrClosedPipe)
			default:
				close(resume)
				t.Fatal("failed write waited for watcher Cancel")
			}
			close(resume)
			require.True(t, o.State().WriteBudgetClaimed)
			require.True(t, o.State().DownstreamIOError)
			require.True(t, o.ReleaseAndReportDeadline())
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
			require.False(t, o.finished)
			require.False(t, o.ReleaseAndReportDeadline(), "idle cancellation must not touch the wire")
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
			require.False(t, o.finished)
			cancel()
			synctest.Wait()
			require.False(t, o.ReleaseAndReportDeadline(), "no write in flight after panic")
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
	t.Run("empty_error", func(t *testing.T) {
		w := &safeWriter{}
		o := NewOutput(w, 0, OutputOptions{})
		defer o.Release()
		require.NoError(t, o.Commit())
		require.NoError(t, o.WriteError(nil))
		require.NoError(t, o.WriteError([]byte("error")))
		require.Equal(t, "error", w.String())
		require.Equal(t, 2, w.Flushes())
	})
	t.Run("lost_guard_in_last_flush", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			d := time.Now().Add(time.Second)
			w := &scopedDeadlineWriter{}
			o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteDeadline: d, WriteTimeout: time.Minute})
			defer o.Release()
			require.NoError(t, o.Commit())
			w.onFlush = func() { <-time.After(time.Second); cancel(); synctest.Wait() }
			require.Error(t, o.WriteError([]byte("error")))
			require.False(t, o.finished)
			require.False(t, o.WriteFailed())
			require.Equal(t, []time.Time{d, {}, d}, w.deadlines)
		})
	})
	t.Run("clear_panic", func(t *testing.T) {
		w := &scopedDeadlineWriter{}
		o := NewOutput(w, 0, OutputOptions{WriteDeadline: time.Now().Add(time.Minute)})
		defer o.Release()
		require.NoError(t, o.Commit())
		w.onClear = func() { panic("clear") }
		require.PanicsWithValue(t, "clear", func() { _ = o.WriteError([]byte("error")) })
		require.False(t, o.finished)
		w.onClear = nil
		_ = o.WriteError([]byte("again"))
		require.Len(t, w.deadlines, 4, "an interrupted clear must not be retried")
		require.Equal(t, "error", w.String())
	})
	t.Run("clear_error", func(t *testing.T) {
		w := &scopedDeadlineWriter{}
		o := NewOutput(w, 0, OutputOptions{WriteDeadline: time.Now().Add(time.Minute)})
		defer o.Release()
		require.NoError(t, o.Commit())
		w.clearErr = io.ErrClosedPipe
		require.ErrorIs(t, o.WriteError([]byte("error")), w.clearErr)
		require.ErrorIs(t, o.IOErr(), w.clearErr)
		require.True(t, o.WriteFailed())
		require.False(t, o.finished)
		require.Equal(t, "error", w.String())
	})
	t.Run("old_cancel_after_reuse", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := &stalledOutput{deadClientWriter: &deadClientWriter{deadlineCh: make(chan struct{}), entered: make(chan struct{}, 1)}}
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
					w.block = "flush"
					go func() { <-w.entered; cancel() }()
					require.ErrorIs(t, o.Heartbeat(), context.Canceled)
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

func TestOutputSealBoundaries(t *testing.T) {
	t.Run("release_and_cancel_both_ready", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ready, done := make(chan struct{}), make(chan bool, 1)
			w := &stalledOutput{deadClientWriter: &deadClientWriter{deadlineCh: make(chan struct{})}}
			o := NewOutput(w, 0, OutputOptions{Ctx: &delayedWatchContext{Context: ctx, ready: ready}, WriteTimeout: time.Minute})
			go func() { done <- o.ReleaseAndReportDeadline() }()
			synctest.Wait()
			cancel()
			close(ready)
			require.False(t, <-done)
			require.Empty(t, w.deadlines)
		})
	})
	for _, timeout := range []time.Duration{0, 10 * time.Second} {
		for _, tc := range []struct {
			stage   string
			want    string
			flushes int
			err     error
		}{
			{"write", "error", 0, context.Canceled},
			{"drain", "firstsecond", 1, context.Canceled},
			{"final_flush", "error", 1, nil},
			{"flush_error", "error", 1, io.ErrClosedPipe},
		} {
			t.Run(tc.stage+"/"+timeout.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					w := &batchBudgetWriter{finalFlushWriter: finalFlushWriter{ResponseRecorder: httptest.NewRecorder(), expired: make(chan struct{})}}
					w.before = func([]byte) {}
					o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteTimeout: timeout})
					require.NoError(t, o.Commit())
					if tc.stage == "drain" {
						for _, frame := range []string{"first", "second"} {
							_, err := o.WriteFrame([]byte(frame))
							require.NoError(t, err)
						}
						require.Equal(t, "first", w.Body.String())
					}
					lose := func() {
						cancel()
						synctest.Wait()
					}
					if tc.stage == "write" {
						w.before = func([]byte) { lose() }
					}
					flushes := 0
					w.flush = func() error {
						flushes++
						lose()
						if tc.stage == "flush_error" {
							return io.ErrClosedPipe
						}
						return nil
					}
					err := o.WriteError([]byte("error"))
					require.NoError(t, o.WriteError([]byte("again")))
					state := o.State()
					require.Equal(t, timeout > 0, o.ReleaseAndReportDeadline())
					require.ErrorIs(t, err, tc.err)
					require.Equal(t, tc.stage == "flush_error", state.WriteFailed)
					require.Equal(t, tc.stage == "drain", state.Delivery == DeliveryBusiness)
					require.Equal(t, tc.want, w.Body.String())
					require.Equal(t, tc.flushes, flushes)
				})
			})
		}
	}
}

func TestOutputWriteBudgetPanicRelease(t *testing.T) {
	for _, owner := range []string{"caller", "relay", "borrowed", "managed"} {
		t.Run(owner, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newPendingDeadline()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan any, 1)
				go func() {
					defer func() { done <- recover() }()
					var out *Output
					if owner != "relay" {
						var opts OutputOptions
						if owner != "borrowed" {
							opts.Ctx = ctx
						}
						if owner == "managed" {
							opts.WriteTimeout = 10 * time.Second
						}
						out = NewOutput(w, 0, opts)
						defer out.Release()
					}
					w.cancel = cancel
					_ = Relay(ctx, w, strings.NewReader(""), Config{Output: out, Terminal: func() []byte { return []byte("end") }})
				}()
				<-w.entered
				synctest.Wait()
				select {
				case <-done:
					t.Fatal("returned while the watcher still owned the writer")
				default:
				}
				close(w.resume)
				require.Equal(t, "terminal", <-done)

				// A new lease must not inherit the cancellation or the expired wire.
				rec := httptest.NewRecorder()
				next := NewOutput(rec, 0, OutputOptions{})
				ok, err := next.WriteFrame([]byte("next"))
				require.False(t, next.ReleaseAndReportDeadline())
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, "next", rec.Body.String())
			})
		})
	}
}

func TestOutputWriteCancellationOwnership(t *testing.T) {
	for _, mode := range []string{"revoked", "live"} {
		t.Run("borrow_before_first_drain/"+mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner, stop := context.WithCancel(t.Context())
				defer stop()
				borrow, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := &stalledOutput{deadClientWriter: &deadClientWriter{entered: make(chan struct{}, 1), deadlineCh: make(chan struct{})}, block: "late"}
				o := NewOutput(w, time.Second, OutputOptions{Ctx: owner})
				<-w.entered // the timer is inside Write and owns mu before Relay starts
				now := time.Now()
				if mode == "revoked" {
					cancel() // only the new watcher can unblock the late nil Write
				} else {
					w.once.Do(func() { close(w.deadlineCh) })
				}
				watchdog := time.AfterFunc(time.Second, func() { w.deadClientWriter.SetWriteDeadline(time.Now()) })
				err := Relay(borrow, w, strings.NewReader(""), Config{Output: o})
				require.True(t, watchdog.Stop())
				state := o.State()
				expired := o.ReleaseAndReportDeadline()
				require.NoError(t, owner.Err())
				require.Equal(t, OutputState{Delivery: DeliveryEnvelope}, state)
				require.Equal(t, 1, w.writes)
				if mode == "revoked" {
					require.ErrorIs(t, err, context.Canceled)
					require.True(t, expired)
					require.Equal(t, []time.Time{now}, w.deadlines)
					require.Zero(t, w.flushes, "the borrower revoked the in-flight heartbeat before its Flush")
				} else {
					require.NoError(t, err)
					require.False(t, expired)
					require.Empty(t, w.deadlines)
					require.Equal(t, 1, w.flushes)
				}
			})
		})
	}
	t.Run("second_borrower", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			w := &stalledOutput{deadClientWriter: &deadClientWriter{entered: make(chan struct{}, 1), deadlineCh: make(chan struct{})}}
			o := NewOutput(w, 0, OutputOptions{Ctx: ctx})
			require.NoError(t, Relay(t.Context(), w, strings.NewReader("data: first\n\n"), Config{Output: o}))
			synctest.Wait()
			second, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() { <-w.entered; cancel() }()
			w.block = "flush"
			watchdog := time.AfterFunc(time.Second, func() { w.deadClientWriter.SetWriteDeadline(time.Now()) })
			defer watchdog.Stop()
			start := time.Now()
			err := Relay(second, w, strings.NewReader("data: next\n\n"), Config{Output: o})
			stop() // allow cleanup even with a stale watcher
			expired := o.ReleaseAndReportDeadline()
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, start, time.Now())
			require.True(t, expired)
			require.Equal(t, []time.Time{start}, w.deadlines)
		})
	})
	for _, mode := range []string{"owner_in_relay", "owner_after_handback", "borrower_after_handback"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner, stop := context.WithCancel(t.Context())
				defer stop()
				borrower, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := &stalledOutput{deadClientWriter: &deadClientWriter{entered: make(chan struct{}, 1), deadlineCh: make(chan struct{})}}
				o := NewOutput(w, 0, OutputOptions{Ctx: owner})
				cfg := Config{Output: o}
				if mode != "owner_in_relay" {
					require.NoError(t, Relay(borrower, w, strings.NewReader("data: x\n\n"), cfg))
				}
				w.block = "flush"
				go func() {
					<-w.entered
					if mode == "borrower_after_handback" {
						cancel()
						synctest.Wait()
						w.deadClientWriter.SetWriteDeadline(time.Now()) // release the wire, not a watcher call
					} else {
						stop()
					}
				}()
				watchdog := time.AfterFunc(time.Second, func() { w.deadClientWriter.SetWriteDeadline(time.Now()) })
				defer watchdog.Stop()
				start := time.Now()
				var err error
				if mode == "owner_in_relay" {
					err = Relay(borrower, w, strings.NewReader("data: x\n\n"), cfg)
				} else {
					err = o.Heartbeat()
				}
				expired := o.ReleaseAndReportDeadline()
				require.Equal(t, start, time.Now(), "watchdog broke the wire")
				if mode == "borrower_after_handback" {
					require.NoError(t, err)
					require.False(t, expired)
					require.Empty(t, w.deadlines)
				} else {
					require.ErrorIs(t, err, context.Canceled)
					require.True(t, expired)
					require.Equal(t, []time.Time{start}, w.deadlines)
				}
			})
		})
	}
	for _, mode := range []string{"ordinary", "managed"} {
		var limit time.Duration
		if mode == "managed" {
			limit = 10 * time.Second
		}
		t.Run(mode+"/self", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := &stalledOutput{deadClientWriter: &deadClientWriter{deadlineCh: make(chan struct{})}, block: "self"}
				o := NewOutput(w, 0, OutputOptions{Ctx: ctx, WriteTimeout: limit, Cancel: func() {
					cancel()
					synctest.Wait() // make a racing watcher see this cancellation
				}})
				err := Relay(ctx, w, strings.NewReader("data: first\n\n"), Config{Output: o})
				require.ErrorIs(t, err, io.ErrClosedPipe)
				require.ErrorIs(t, o.IOErr(), io.ErrClosedPipe)
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.True(t, o.WriteFailed())
				require.True(t, o.SelfCanceled())
				require.False(t, o.State().FrameRefused)
				require.False(t, o.ReleaseAndReportDeadline(), "the failed writer has already exited")
				require.Empty(t, w.deadlines)
			})
		})
		for _, op := range []string{"idle", "before_watcher", "buffered", "after_heartbeat", "after_through"} {
			t.Run(mode+"/"+op, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					w := &stalledOutput{deadClientWriter: &deadClientWriter{deadlineCh: make(chan struct{})}}
					o := NewOutput(w, 0, OutputOptions{Ctx: ctx, Cancel: cancel, WriteTimeout: limit})
					cfg := Config{Output: o, ProcessFrame: func(e Event, _ FrameState) ([]byte, FrameAction, error) {
						if string(e.Data) == "end" {
							cancel()
							if op != "before_watcher" {
								synctest.Wait() // watcher sees Done before the next admission
							}
						}
						if string(e.Data) == "end" || op == "after_through" {
							return e.Raw, WriteThrough, nil
						}
						return e.Raw, Write, nil
					}}
					src, want := "data: end\n\n", 0
					if op == "buffered" {
						src, want = "data: first\n\ndata: buffered\n\n"+src, 1
					}
					if op == "after_heartbeat" {
						require.NoError(t, o.Heartbeat())
						want = 1
					}
					if op == "after_through" {
						src, want = "data: first\n\n"+src, 1
					}
					res := RelayWithResult(ctx, w, strings.NewReader(src), cfg)
					require.True(t, o.State().FrameRefused, "WriteThrough is a real admission, even behind buffered data")
					_, _ = o.WriteFrame(make([]byte, 8192))
					_ = o.Heartbeat()
					_ = o.Commit()
					_ = o.DrainFlush()
					_ = o.WriteError([]byte("error"))
					o.Finish()
					require.ErrorIs(t, res.Err, context.Canceled)
					require.Empty(t, w.deadlines, "idle cancellation must not break the next owner's wire")
					require.Equal(t, want, w.writes)
					require.Equal(t, want, w.flushes)
					require.Equal(t, want > 0, o.Committed())
					require.Equal(t, want > 0 && op != "after_heartbeat", o.BusinessFrameSent())
					require.Equal(t, op == "after_through", res.Through)
					require.False(t, o.WriteFailed())
					require.False(t, o.SelfCanceled())
					require.NoError(t, o.IOErr())
					require.False(t, o.ReleaseAndReportDeadline())
					// A fresh checkout must not inherit the closed gate or breaker report.
					o = NewOutput(w, 0, OutputOptions{Ctx: t.Context()})
					require.NoError(t, Relay(t.Context(), w, strings.NewReader("data: next\n\n"), Config{Output: o}))
					require.True(t, o.BusinessFrameSent())
					require.False(t, o.State().FrameRefused)
					require.False(t, o.ReleaseAndReportDeadline())
				})
			})
		}
		for _, op := range []string{"write", "late", "flush", "heartbeat", "commit", "after_relay", "auto", "implicit_late", "drain", "gateway", "parent"} {
			t.Run(mode+"/"+op, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					gateway := errors.New("gateway budget")
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					var interval time.Duration
					w := &stalledOutput{deadClientWriter: &deadClientWriter{entered: make(chan struct{}, 1), deadlineCh: make(chan struct{})}}
					if op == "heartbeat" {
						interval, w.block = time.Second, "write"
					}
					wantCause := error(context.Canceled)
					if op == "gateway" || op == "parent" {
						wantCause = context.DeadlineExceeded
						if op == "gateway" {
							wantCause = gateway
						}
						var stop context.CancelFunc
						ctx, stop = context.WithTimeoutCause(ctx, time.Second, wantCause)
						defer stop()
					} else {
						go func() { <-w.entered; cancel() }()
					}
					start := time.Now()
					watchdog := time.AfterFunc(4*time.Second, func() { w.deadClientWriter.SetWriteDeadline(time.Now()) })
					defer watchdog.Stop()
					o := NewOutput(w, interval, OutputOptions{Ctx: ctx, Cancel: cancel, WriteTimeout: limit, FlushBytes: 1 << 20})
					var err error
					var res RelayResult
					switch op {
					case "heartbeat":
						<-ctx.Done() // a timed heartbeat already holds mu before Relay starts
						err = Relay(ctx, w, strings.NewReader(""), Config{Output: o})
					case "commit":
						require.NoError(t, Relay(ctx, w, strings.NewReader(""), Config{Output: o}))
						w.block = "flush"
						err = o.Commit()
					case "auto", "implicit_late", "drain", "after_relay":
						require.NoError(t, Relay(ctx, w, strings.NewReader("data: first\n\n"), Config{Output: o}))
						w.block = "write"
						if op == "after_relay" {
							err = o.WriteError([]byte("error"))
						} else {
							_, err = o.WriteFrame(make([]byte, 4096))
							require.NoError(t, err)
							if op == "drain" {
								err = o.DrainFlush()
							} else if op == "implicit_late" {
								w.block = "late"
								_, err = o.WriteFrame(make([]byte, 8192))
								require.Equal(t, 2, w.writes, "first frame and interrupted implicit flush only")
							} else {
								_, err = o.WriteFrame([]byte("x"))
							}
						}
					default:
						w.block = op
						if op == "gateway" || op == "parent" {
							w.block = "flush"
						}
						res = RelayWithResult(ctx, w, strings.NewReader("data: end\n\n"), Config{Output: o, ProcessFrame: func(e Event, _ FrameState) ([]byte, FrameAction, error) { return e.Raw, WriteThrough, nil }})
						err = res.Err
					}
					o.Finish()
					require.Error(t, err)
					require.ErrorIs(t, context.Cause(ctx), wantCause)
					require.Equal(t, w.block == "write", o.WriteFailed())
					require.Equal(t, w.block == "write", o.State().DownstreamIOError)
					require.False(t, o.SelfCanceled())
					require.False(t, res.Through)
					require.Equal(t, op != "heartbeat" && op != "commit" && op != "write", o.BusinessFrameSent())
					require.True(t, o.ReleaseAndReportDeadline())
					require.LessOrEqual(t, time.Since(start), time.Second, "blocked until watchdog or managed timeout")
					require.Equal(t, []time.Time{time.Now()}, w.deadlines)
					if op == "late" {
						require.Zero(t, w.flushes, "no follow-up flush after a claimed Write")
					}
				})
			})
		}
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
				require.Equal(t, op != "cancel", o.State().WriteBudgetClaimed)
				require.Equal(t, w.block == "write", o.State().DownstreamIOError)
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
			require.NoError(t, o.beginWriteLocked(nil))
			stale := o.inFlight.Load()
			o.endWriteLocked(&err, nil, false, nil)
			require.NoError(t, o.beginWriteLocked(nil))
			<-time.After(11 * time.Second)
			require.False(t, o.claimExpired(stale))
			o.endWriteLocked(&err, nil, false, nil)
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
		require.Zero(t, out.bw.Buffered())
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
// 不再计未下行（业务缓冲）。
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
	require.Equal(t, 0, o.bw.Buffered(), "部分写出的字节已过底层写边界，不再计未下行")
	require.True(t, o.BusinessFrameSent(), "部分写失败仍保留真实下行事实")
	require.True(t, canceled.Load())
}

func TestOutputLargeFrameShortNil(t *testing.T) {
	w := &partialWriteWriter{failAt: 1} // half of the first Write, nil error
	o := NewOutput(w, 0, OutputOptions{})
	defer o.Release()
	frame := bytes.Repeat([]byte("x"), 2*o.bw.Size())
	ok, err := o.WriteFrame(frame)
	require.False(t, ok)
	require.ErrorIs(t, err, io.ErrShortWrite)
	require.Equal(t, 1, w.calls)
	require.Equal(t, len(frame)/2, w.buf.Len())
	require.True(t, o.WriteFailed())
	require.True(t, o.BusinessFrameSent())
	require.Zero(t, o.bw.Buffered())
	requireBusinessBytes(t, o.State(), len(frame)/2)
}

// TestOutputBusinessBoundaryAccounting：小帧仅入缓冲（未下行）→ businessSent 不置位、
// 业务缓冲 计未下行；成功 flush 后才计真实下行并清零未下行。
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
	require.Equal(t, len(frame), o.bw.Buffered(), "小帧未下行 → 计入 业务缓冲")
	require.True(t, o.BusinessFrameSent(), "首帧已下行")
	require.NoError(t, o.DrainFlush())
	require.Equal(t, 0, o.bw.Buffered(), "成功 flush 后未下行清零")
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
// 该排空 flush 部分失败（隐式/排空 flush 只下行一半业务字节）→ 业务缓冲 扣除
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
	require.Equal(t, 0, o.bw.Buffered())
	require.True(t, o.BusinessFrameSent())
	// 第二小帧仅入缓冲（阈值巨大，未下行）。
	f2 := []byte("data: b\n\n")
	if _, err := o.WriteFrame(f2); err != nil {
		t.Fatal(err)
	}
	require.Equal(t, len(f2), o.bw.Buffered())
	// 心跳：先排空残余业务 → 排空 flush 部分失败（第 2 次底层 Write 只写一半）。
	err := o.Heartbeat()
	require.ErrorIs(t, err, boom)
	require.True(t, o.WriteFailed())
	require.ErrorIs(t, o.IOErr(), boom)
	require.Equal(t, len(f2)-len(f2)/2, o.bw.Buffered(), "已下行的业务字节须从 业务缓冲 扣除")
	require.True(t, o.BusinessFrameSent(), "部分下行的业务字节仍计真实下行")
	require.NotContains(t, fw.buf.String(), "keepalive", "排空失败即终止，心跳帧不得下行")
}

// TestOutputWriteErrorDrainPartialFailureSettlesBusiness：错误帧写前须先排空残余业务；
// 排空 flush 部分失败 → 业务缓冲 扣除已下行字节、businessSent 保留下行事实、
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
	require.Equal(t, len(f2), o.bw.Buffered())
	err := o.WriteError([]byte("event: error\ndata: {\"message\":\"x\"}\n\n"))
	require.ErrorIs(t, err, boom)
	require.True(t, o.WriteFailed())
	require.Equal(t, len(f2)-len(f2)/2, o.bw.Buffered(), "已下行的业务字节须从 业务缓冲 扣除")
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
	require.Equal(t, 4096, o.bw.Buffered(), "两帧共 4096 业务字节驻留缓冲")
	// 第三帧：缓冲满 → bufio 先隐式 flush 旧业务（第 2 次底层 Write 部分失败、n==0）。
	_, err := o.WriteFrame([]byte("data: c\n\n"))
	require.ErrorIs(t, err, boom)
	require.True(t, o.WriteFailed())
	require.True(t, o.Committed())
	require.Equal(t, 2048, o.bw.Buffered(), "隐式 flush 下行的 2048 字节须从 业务缓冲 扣除（n==0 不得跳过结算）")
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
