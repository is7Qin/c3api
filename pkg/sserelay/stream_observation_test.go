// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sserelay

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func requireBusinessBytes(t *testing.T, s OutputState, want int) {
	t.Helper()
	require.EqualValues(t, want, s.BusinessBytes)
	require.Equal(t, s.BusinessBytes > 0, s.Delivery == DeliveryBusiness)
}

func TestOutputBusinessBytes(t *testing.T) {
	t.Run("full_buffer_rejects_new_frame_after_partial_drain", func(t *testing.T) {
		w := &segmentWriter{cut: 3}
		o := NewOutput(w, 0, OutputOptions{FlushBytes: 8192})
		defer o.Release()
		for _, frame := range []string{"a", strings.Repeat("b", 4095), "c"} {
			ok, err := o.WriteFrame([]byte(frame))
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, "a", w.String())
			requireBusinessBytes(t, o.State(), 1)
		}
		ok, err := o.WriteFrame([]byte("d"))
		require.ErrorIs(t, err, io.ErrClosedPipe)
		require.False(t, ok)
		require.Equal(t, "abb", w.String())
		require.Equal(t, 4097, len(w.String())+o.bw.Buffered())
		for range 2 {
			o.StopTimer()
			o.Finish()
			requireBusinessBytes(t, o.State(), len(w.String()))
		}
	})

	t.Run("published_progress_and_buffered_tail", func(t *testing.T) {
		w := &segmentWriter{cut: -1}
		o := NewOutput(w, 0, OutputOptions{EmptyHeartbeat: true})
		defer o.Release()
		require.Equal(t, OutputState{}, o.State())
		require.NoError(t, o.Commit())
		_, err := o.writeBatch([][]byte{[]byte("a")}, []byte("b"), Publish)
		require.NoError(t, err)
		_, err = o.writeBatch(nil, []byte("c"), Hold)
		require.NoError(t, err)
		require.Equal(t, "ab", w.String())
		requireBusinessBytes(t, o.State(), 0)
		flushed, err := o.writeBatch([][]byte{[]byte("d")}, []byte("biz"), WriteThrough)
		require.NoError(t, err)
		require.True(t, flushed)
		require.Equal(t, "abcdbiz", w.String())
		requireBusinessBytes(t, o.State(), 3)
		_, err = o.WriteFrame([]byte("x"))
		require.NoError(t, err)
		require.NoError(t, o.Heartbeat())
		require.Equal(t, "abcdbizx\n\n", w.String())
		_, err = o.WriteFrame([]byte("]"))
		require.NoError(t, err)
		before := o.State()
		require.NoError(t, o.WriteError([]byte("!")))
		require.Equal(t, "abcdbizx\n\n]!", w.String())
		requireBusinessBytes(t, before, 4)
		requireBusinessBytes(t, o.State(), 5)
	})

	const pre = "pre"
	big := strings.Repeat("x", 8192)
	wire := pre + big
	for _, tc := range []struct {
		name              string
		cut               int
		short             bool
		flushErr, wantErr error
	}{
		{"prelude_short", 2, true, nil, io.ErrShortWrite},
		{"business_short", 6, true, nil, io.ErrShortWrite},
		{"business_flush_error", len(wire), false, io.ErrUnexpectedEOF, io.ErrUnexpectedEOF},
		{"through_then_partial_tail", len(wire) + 1, false, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &segmentWriter{cut: tc.cut, short: tc.short, flushErr: tc.flushErr}
			o := NewOutput(w, 0, OutputOptions{})
			defer o.Release()
			require.Equal(t, OutputState{}, o.State())
			flushed, err := o.writeBatch([][]byte{[]byte(pre)}, []byte(big), WriteThrough)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.wantErr == nil, flushed)
			if flushed {
				requireBusinessBytes(t, o.State(), len(big))
				_, err = o.WriteFrame([]byte("tail")) // 首刷保留阈值累计，尾帧立即刷。
				require.ErrorIs(t, err, io.ErrClosedPipe)
			}
			require.Equal(t, (wire + "tail")[:tc.cut], w.String())
			requireBusinessBytes(t, o.State(), max(0, len(w.String())-len(pre)))
			require.True(t, o.State().DownstreamIOError)
		})
	}
}

func TestOutputFailureSignals(t *testing.T) {
	for _, tc := range []struct {
		name              string
		claim             bool
		flushErr, wantErr error
	}{
		{"claimed_late_success", true, nil, context.DeadlineExceeded},
		{"claimed_real_error", true, context.DeadlineExceeded, context.DeadlineExceeded},
		{"canceled_late_success", false, nil, context.Canceled},
		{"canceled_real_error", false, io.ErrClosedPipe, io.ErrClosedPipe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := &finalFlushWriter{ResponseRecorder: httptest.NewRecorder(), expired: make(chan struct{})}
				w.flush = func() error {
					if !tc.claim {
						cancel()
					}
					select {
					case <-w.expired:
					case <-time.After(4 * time.Second):
						t.Fatal("watcher never reached the wire")
					}
					return tc.flushErr
				}
				o := NewOutput(w, 0, OutputOptions{Ctx: ctx, Cancel: cancel, WriteTimeout: time.Second})
				defer o.Release()
				require.Equal(t, OutputState{}, o.State())
				flushed, err := o.writeBatch(nil, []byte("end"), WriteThrough)
				require.ErrorIs(t, err, tc.wantErr)
				require.False(t, flushed)
				s := o.State()
				require.Equal(t, tc.claim || tc.flushErr != nil, s.WriteFailed)
				require.Equal(t, tc.claim, s.WriteBudgetClaimed)
				require.Equal(t, tc.flushErr != nil, s.DownstreamIOError)
				require.Equal(t, "end", w.Body.String())
				requireBusinessBytes(t, s, w.Body.Len())
			})
		})
	}
	t.Run("through_idle_token_revoked", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := httptest.NewRecorder()
			o := NewOutput(w, 0, OutputOptions{})
			defer o.Release()
			o.startDeadlineWatcher(ctx) // only the watcher sees cancellation
			flushed, err := o.writeBatch(nil, []byte("end"), WriteThrough)
			require.NoError(t, err)
			require.True(t, flushed)
			before := o.State()
			cancel()
			synctest.Wait()
			require.ErrorIs(t, o.Heartbeat(), context.Canceled)
			require.Equal(t, before, o.State())
			require.Equal(t, "end", w.Body.String())
		})
	})
}

func TestRelayPayloadIntercepted(t *testing.T) {
	const payload = "event: error\n"
	fake := &PayloadError{}
	for _, tc := range []struct {
		name, line               string
		enabled, stop, intercept bool
		wantRead                 error
	}{
		{"payload_before_read_error", payload, true, false, true, nil},
		{"disabled", payload, false, false, false, fake},
		{"reader_payload_error", "data: ok\n", true, false, false, fake},
		{"callback_payload_error", payload, true, true, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := io.MultiReader(strings.NewReader(tc.line), &errorReader{data: "\n", err: fake})
			w := httptest.NewRecorder()
			seen := false
			cfg := Config{FailOnErrorPayload: tc.enabled, OnEvent: func(Event) { seen = true }}
			if tc.stop {
				cfg.BeforeEvent = func(Event) error { return fake }
			}
			result := RelayWithResult(t.Context(), w, src, cfg)
			require.Equal(t, fake, result.Err)
			require.Equal(t, tc.wantRead, result.ReadErr)
			require.Equal(t, tc.intercept, result.PayloadIntercepted)
			require.Equal(t, tc.wantRead != nil, seen)
			if seen {
				require.Equal(t, tc.line+"\n", w.Body.String())
			} else {
				require.Empty(t, w.Body.String())
			}
		})
	}
}
