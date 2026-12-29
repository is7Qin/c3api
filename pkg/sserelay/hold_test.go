// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sserelay

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func processPrelude(ev Event, state FrameState) ([]byte, FrameAction, error) {
	if state.Phase != Streaming && (len(ev.Data) == 0 || bytes.HasPrefix(ev.Data, []byte("pre"))) {
		return ev.Raw, Hold, nil
	}
	return ev.Raw, Write, nil
}

func TestRelayHoldPrelude(t *testing.T) {
	const prefix = "data: pre-aa\n\ndata: pre-bb\n\n"
	const tail = "data: cnt-xx\n\ndata: cnt-yy\n\n"
	for _, tc := range []struct {
		name, head, interim, want string
	}{
		{"release", prefix, "", prefix + tail},
		{"event_only", "event: foo\n\n", "", "event: foo\n\n" + tail},
		{"comment", prefix + ": upstream\n\n", ": keepalive\n", ": keepalive\n" + prefix + tail},
		{"empty_data", prefix + "data:\n\n", ": keepalive\n", ": keepalive\n" + prefix + tail},
		{"mapped", prefix, "", "pre-aapre-bbcnt-xxcnt-yy"},
		{"drop", prefix, "", tail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			out := NewOutput(w, 0, OutputOptions{})
			defer out.Release()
			var buf []byte
			var checked bool
			gate := relayReadFunc(func([]byte) (int, error) {
				checked = true // relay has drained the previous batch before this read
				require.Equal(t, tc.interim, w.Body.String())
				require.Equal(t, tc.interim != "", out.Committed())
				require.False(t, out.BusinessFrameSent())
				return 0, io.EOF
			})
			src := io.MultiReader(strings.NewReader(tc.head), gate, strings.NewReader(tail))
			err := Relay(t.Context(), w, src, Config{Output: out, ProcessFrame: func(ev Event, s FrameState) ([]byte, FrameAction, error) {
				frame, action, _ := processPrelude(ev, s)
				if tc.name == "mapped" {
					buf = append(buf[:0], ev.Data...) // reuse the same scratch on all four frames
					frame = buf
				} else if tc.name == "drop" && action == Hold {
					return frame, Drop, nil
				}
				require.Equal(t, string(ev.Data) == "cnt-yy", s.Phase == Streaming)
				return frame, action, nil
			}})
			require.NoError(t, err)
			require.True(t, checked)
			require.Equal(t, tc.want, w.Body.String())
			require.True(t, out.BusinessFrameSent())
		})
	}
	for _, end := range []error{io.EOF, io.ErrUnexpectedEOF} {
		t.Run(end.Error(), func(t *testing.T) {
			w := httptest.NewRecorder()
			out := NewOutput(w, 0, OutputOptions{})
			defer out.Release()
			var residuals int
			src := io.MultiReader(strings.NewReader(prefix+"data: pre-cc"), &errorReader{err: end})
			res := RelayWithResult(t.Context(), w, src, Config{Output: out, ProcessFrame: func(ev Event, s FrameState) ([]byte, FrameAction, error) {
				if s.Residual {
					residuals++
				}
				return processPrelude(ev, s)
			}})
			if end == io.EOF {
				require.NoError(t, res.Err)
				require.Equal(t, 1, residuals)
			} else {
				require.ErrorIs(t, res.Err, end)
				require.ErrorIs(t, res.ReadErr, end)
				require.Zero(t, residuals)
			}
			require.Empty(t, w.Body.String())
			require.Equal(t, DeliveryNone, out.State().Delivery)
		})
	}
}

func TestRelayPreludeActions(t *testing.T) {
	// A published prefix is not permission to flush another batch past Defer.
	for _, published := range []bool{false, true} {
		t.Run(fmt.Sprint(published), func(t *testing.T) {
			w := &safeWriter{}
			out := NewOutput(w, 0, OutputOptions{})
			defer out.Release()
			script := "data: a\n\ndata: b\n\ndata: c\n\ndata: d\n\ndata: e\n\ndata: f\n\ndata: g\n\n"
			phase, prefix := Holding, ""
			if published {
				phase, prefix = Published, "abc"
			}
			gate := relayReadFunc(func([]byte) (int, error) {
				require.Equal(t, prefix, w.String())
				require.False(t, out.BusinessFrameSent())
				return 0, io.EOF
			})
			src := io.MultiReader(strings.NewReader(script), gate, strings.NewReader("data: x\n\ndata: y\n\ndata: z\n\n"))
			res := RelayWithResult(t.Context(), w, src, Config{Output: out, ProcessFrame: func(ev Event, s FrameState) ([]byte, FrameAction, error) {
				switch string(ev.Data) {
				case "a":
					return ev.Data, Hold, nil
				case "b":
					if published {
						return ev.Data, Publish, nil
					}
					return ev.Data, Hold, nil
				case "c":
					require.Equal(t, phase, s.Phase)
					require.False(t, s.Pending)
					if published {
						require.Equal(t, "ab", w.String())
						require.Equal(t, 1, w.Flushes())
					}
					return ev.Data, Hold, nil
				case "d":
					return ev.Data, Defer, nil
				case "e":
					return ev.Data, Drop, nil
				case "f":
					return nil, WriteThrough, nil
				case "g":
					require.Equal(t, phase, s.Phase)
					require.True(t, s.Pending)
					return ev.Data, Publish, nil
				case "x":
					return ev.Data, Write, nil
				case "y":
					require.Equal(t, Streaming, s.Phase)
					require.False(t, s.Pending)
					require.Equal(t, "abcdgx", w.String())
					return ev.Data, WriteThrough, nil
				default:
					require.Equal(t, "abcdgxy", w.String())
					return ev.Data, Write, nil
				}
			}})
			require.NoError(t, res.Err)
			require.True(t, res.Through)
			require.Equal(t, "abcdgxyz", w.String())
		})
	}
	t.Run("same_batch", func(t *testing.T) {
		w := &safeWriter{}
		out := NewOutput(w, 0, OutputOptions{})
		defer out.Release()
		r := relay{out: out, hold: &hold{}}
		ev := Event{Data: []byte("data")}
		for _, step := range []struct {
			frame  string
			action FrameAction
		}{{"a", Hold}, {"b", Publish}, {"c", Hold}, {"d", Hold}, {"e", Defer}, {"f", Hold}} {
			require.NoError(t, r.emit(ev, []byte(step.frame), step.action))
		}
		require.Equal(t, "ab", w.String())
		require.Equal(t, 1, w.Flushes())
		require.NoError(t, out.WriteError([]byte("!")))
		require.Equal(t, "abcd!", w.String())
		require.Equal(t, 3, w.Flushes())
		require.Equal(t, DeliveryPrelude, out.State().Delivery)
	})
	t.Run("comments_only_with_output", func(t *testing.T) {
		w := httptest.NewRecorder()
		err := relayStream(w, ": one\n\n: two\n\n: three\n\nevent: name\n\n", Config{ProcessFrame: func(ev Event, s FrameState) ([]byte, FrameAction, error) {
			require.Equal(t, len(ev.Event) == 0, s.Comment)
			require.False(t, s.Pending)
			switch string(ev.Raw) {
			case ": one\n\n":
				return ev.Raw, Drop, nil
			case ": two\n\n":
				return nil, Hold, nil
			default:
				return ev.Raw, Defer, nil
			}
		}})
		require.NoError(t, err)
		require.Equal(t, ": keepalive\n", w.Body.String())
	})
}

func TestRelayPendingLimit(t *testing.T) {
	for _, count := range []int{64, 65, 66} {
		for _, pending := range []int{0, 1, 65} {
			t.Run(fmt.Sprintf("%d/defer_%d", count, pending), func(t *testing.T) {
				w := httptest.NewRecorder()
				out := NewOutput(w, 0, OutputOptions{})
				defer out.Release()
				n := 0
				res := RelayWithResult(t.Context(), w, strings.NewReader(strings.Repeat("data: pre\n\n", count)), Config{Output: out, ProcessFrame: func(ev Event, s FrameState) ([]byte, FrameAction, error) {
					n++
					require.Equal(t, n != 65, s.FitsPrelude(1))
					if n == pending {
						return ev.Data, Defer, nil
					}
					return ev.Data, Hold, nil
				}})
				require.Nil(t, res.ReadErr)
				require.False(t, res.Through)
				require.False(t, out.BusinessFrameSent())
				if pending != 0 && count > 64 {
					require.ErrorIs(t, res.Err, ErrPreludeLimit)
					require.True(t, res.PreludeLimit)
					require.Equal(t, 65, n)
					require.Empty(t, w.Body.String())
					return
				}
				require.False(t, res.PreludeLimit)
				require.NoError(t, res.Err)
				if count > 64 {
					require.Equal(t, strings.Repeat("pre", count), w.Body.String())
				} else {
					require.False(t, out.Committed())
				}
			})
		}
	}
	for _, from := range []string{"reader", "callback", "writer"} {
		t.Run(from, func(t *testing.T) {
			w := &segmentWriter{cut: -1}
			if from == "writer" {
				w.flushErr = ErrPreludeLimit
			}
			src := io.MultiReader(strings.NewReader("data: x\n\n"), &errorReader{err: ErrPreludeLimit})
			result := RelayWithResult(t.Context(), w, src, Config{ProcessFrame: func(ev Event, _ FrameState) ([]byte, FrameAction, error) {
				if from == "callback" {
					return ev.Raw, WriteThrough, ErrPreludeLimit
				}
				return ev.Raw, Write, nil
			}})
			require.ErrorIs(t, result.Err, ErrPreludeLimit)
			require.False(t, result.PreludeLimit)
			require.Equal(t, from == "reader", result.ReadErr != nil)
		})
	}
}

func TestRelayThrough(t *testing.T) {
	const first, terminal = "data: first\n\n", "data: end\n\n"
	t.Run("same_read_error", func(t *testing.T) {
		w := &safeWriter{}
		src := relayReadFunc(func(p []byte) (int, error) {
			return copy(p, first+terminal), io.ErrUnexpectedEOF
		})
		result := RelayWithResult(t.Context(), w, src, Config{ProcessFrame: func(ev Event, _ FrameState) ([]byte, FrameAction, error) {
			if string(ev.Data) == "end" {
				return ev.Raw, WriteThrough, nil
			}
			return ev.Raw, Write, nil
		}})
		require.ErrorIs(t, result.Err, io.ErrUnexpectedEOF)
		require.ErrorIs(t, result.ReadErr, io.ErrUnexpectedEOF)
		require.Equal(t, first+terminal, w.String())
		require.True(t, result.Through)
	})
	stop := errors.New("stop")
	for _, tc := range []struct {
		name, prefix, want string
		cut                int
		failFlush, through bool
	}{
		{"first", "", terminal, -1, false, true},
		{"forced", first, first + terminal, -1, false, true},
		{"second_delta_cut", first + first, first + first, 2 * len(first), false, false},
		{"partial", first, first + terminal[:1], len(first) + 1, false, false},
		{"flush", first, first + terminal, -1, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &segmentWriter{cut: tc.cut}
			out := NewOutput(w, 0, OutputOptions{})
			defer out.Release()
			src := strings.NewReader(tc.prefix + terminal + "data: refuse\n\n")
			result := RelayWithResult(t.Context(), w, src, Config{Output: out, ProcessFrame: func(ev Event, _ FrameState) ([]byte, FrameAction, error) {
				switch string(ev.Data) {
				case "refuse":
					return nil, Drop, stop
				case "end":
					if tc.failFlush {
						w.flushErr = io.ErrClosedPipe
					}
					return ev.Raw, WriteThrough, nil
				default:
					return ev.Raw, Write, nil
				}
			}})
			require.Equal(t, tc.want, w.String())
			require.True(t, out.BusinessFrameSent())
			require.Equal(t, tc.through, result.Through)
			require.Nil(t, result.ReadErr)
			if tc.through {
				require.ErrorIs(t, result.Err, stop)
				require.Equal(t, strings.Count(tc.want, "data:"), w.Flushes())
			} else {
				require.ErrorIs(t, result.Err, io.ErrClosedPipe)
			}
		})
	}
}

func TestRelayHoldReuse(t *testing.T) {
	var h hold
	ev := Event{Data: []byte("data")}
	broken := &segmentWriter{cut: 1}
	failed := NewOutput(broken, 0, OutputOptions{})
	defer failed.Release()
	r := relay{out: failed, hold: &h}
	for _, s := range []string{"first", "failed", "suffix"} {
		require.NoError(t, r.emit(ev, []byte(s), Hold))
	}
	require.ErrorIs(t, r.emit(ev, []byte("!"), Publish), io.ErrClosedPipe)
	require.Equal(t, "f", broken.String())
	require.NotEqual(t, Published, h.Phase)
	sink := &safeWriter{}
	r.out = NewOutput(sink, 0, OutputOptions{})
	defer r.out.Release()
	require.NoError(t, r.emit(ev, []byte("discard"), Defer))
	h.reset()
	mapped := []byte("abc")
	require.NoError(t, r.emit(ev, mapped, Hold))
	mapped[0] = 'x'
	require.NoError(t, r.emit(ev, mapped[:1], Hold))
	mapped[0] = 'y'
	require.False(t, r.out.Committed())
	require.NoError(t, r.emit(ev, []byte("!"), Write))
	require.Equal(t, "abcx!", sink.String())
	require.Equal(t, 2, sink.WriteCalls(), "one prelude segment, one business segment")
	require.Equal(t, 1, sink.Flushes())
	stageAndReset := func() {
		h.reset()
		for range 2 {
			if err := r.emit(ev, mapped, Hold); err != nil {
				t.Fatal(err)
			}
		}
	}
	require.Zero(t, testing.AllocsPerRun(100, stageAndReset))
}

func TestRelayHoldRetention(t *testing.T) {
	var h hold
	frame := make([]byte, 40<<10)
	for range 2 {
		h.stage(frame[:32<<10])
	}
	h.reset()
	require.Equal(t, 64<<10, h.capBytes, "retain exactly 64 KiB")
	h.stage(frame) // count capacity in unused tail slots too
	h.reset()
	require.Zero(t, h.capBytes)
	for _, slot := range h.slots {
		require.Nil(t, slot)
	}
}

func TestRelayHoldLimits(t *testing.T) {
	for _, size := range []int{(256 << 10) - 1, 256 << 10, (256 << 10) + 1, 1 << 20} {
		for _, action := range []FrameAction{Hold, Defer} {
			t.Run(fmt.Sprintf("mapped_%d/%d", size, action), func(t *testing.T) {
				w := &safeWriter{}
				out := NewOutput(w, 0, OutputOptions{})
				defer out.Release()
				r := relay{out: out, hold: &hold{}}
				ev := Event{Raw: []byte("data: x\n\n"), Data: []byte("x")}
				frame := bytes.Repeat([]byte("p"), size)
				require.Equal(t, size <= 256<<10, r.hold.FitsPrelude(len(frame)))
				err := r.emit(ev, frame, action)
				if size <= 256<<10 {
					require.NoError(t, err)
					require.False(t, out.Committed())
					if size < 256<<10 {
						require.NoError(t, r.emit(ev, []byte("p"), Hold))
					}
					require.False(t, r.hold.FitsPrelude(1))
					err = r.emit(ev, []byte("!"), Hold)
					frame = append(bytes.Repeat([]byte("p"), 256<<10), '!')
				} else {
					require.Empty(t, r.hold.slots, "large single frame must not grow staging")
				}
				require.Zero(t, r.hold.capBytes)
				if action == Defer {
					require.ErrorIs(t, err, ErrPreludeLimit)
					require.True(t, r.result.PreludeLimit)
					require.Empty(t, w.String())
				} else {
					require.NoError(t, err)
					require.Equal(t, string(frame), w.String())
					require.Equal(t, 1, w.Flushes())
					require.Equal(t, DeliveryPrelude, out.State().Delivery)
				}
			})
		}
	}
}

// No Flusher: this also exercises the legacy compatibility writer.
type holdSink struct{ n int }

func (w *holdSink) Header() http.Header         { return http.Header{} }
func (w *holdSink) WriteHeader(int)             {}
func (w *holdSink) Write(p []byte) (int, error) { w.n += len(p); return len(p), nil }

func TestRelayHoldOffZeroAllocs(t *testing.T) {
	sink := &holdSink{}
	out := NewOutput(sink, 0, OutputOptions{})
	defer out.Release()
	r := &relay{out: out, hold: &hold{}}
	ev := Event{Raw: []byte("data: x\n\n"), Data: []byte("x")}
	var err error
	allocs := testing.AllocsPerRun(100, func() { err = r.emit(ev, ev.Raw, Write) })
	require.NoError(t, err)
	require.NotZero(t, sink.n)
	require.Zero(t, allocs)
}
