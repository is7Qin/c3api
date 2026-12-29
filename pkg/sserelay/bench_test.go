// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sserelay

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 100 个 chunk 的典型高频流（对应压测 fakeupstream 100 × 20ms 的流形态）
func sseStream100() string {
	var b strings.Builder
	for range 100 {
		b.WriteString(`data: {"id":"c1","object":"chat.completion.chunk","choices":[{"delta":{"content":"x"},"index":0}]}`)
		b.WriteString("\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

func BenchmarkRelay100Chunks(b *testing.B) {
	src := sseStream100()
	var sink bytes.Buffer
	cfg := Config{FlushBytes: 4096}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		sink.Reset()
		if err := Relay(context.Background(), &benchWriter{&sink}, strings.NewReader(src), cfg); err != nil {
			b.Fatal(err)
		}
	}
}

// benchWriter 刻意不实现 http.Flusher：无 Flush syscall，衡量纯 relay 成本。
type benchWriter struct{ *bytes.Buffer }

func (w *benchWriter) Header() http.Header { return http.Header{} }
func (w *benchWriter) WriteHeader(int)     {}

// benchFlusher 实现 http.Flusher（no-op Flush）：计入 fl.Flush() 调用链与
// 首事件立即 flush 的完整开销（对齐生产 dst 形态——net/http ResponseWriter 恒
// 可 Flusher）。
type benchFlusher struct {
	buf bytes.Buffer
	hdr http.Header
}

func (w *benchFlusher) Header() http.Header         { return w.hdr }
func (w *benchFlusher) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *benchFlusher) WriteHeader(int)             {}
func (w *benchFlusher) Flush()                      {}

func TestOutputBatchAllocs(t *testing.T) {
	w := &benchFlusher{}
	out := NewOutput(w, 0, OutputOptions{Ctx: t.Context()})
	defer out.Release()
	staged := [][]byte{[]byte("first"), []byte("second")}
	current := []byte("third")
	runWarmBatch := func() {
		w.buf.Reset()
		if flushed, err := out.writeBatch(staged, current, Publish); err != nil || !flushed {
			t.Fatalf("publish: flushed=%t err=%v", flushed, err)
		}
	}
	require.Zero(t, testing.AllocsPerRun(1000, runWarmBatch))
	require.Equal(t, "firstsecondthird", w.buf.String())
	require.Equal(t, DeliveryPrelude, out.State().Delivery)
}

// Compare 500 post-first deltas that fit the buffer with 500 that cross it.
// Warm the writer and sink before measuring; both cases must keep every byte.
func BenchmarkOutputBusiness(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{{"buffered", 7}, {"mixed", 232}} {
		b.Run(tc.name, func(b *testing.B) {
			frame := bytes.Repeat([]byte{'a'}, tc.size)
			want := bytes.Repeat(frame, 500)
			w := &benchFlusher{hdr: http.Header{}}
			w.buf.Grow(len(want))
			out := NewOutput(w, 0, OutputOptions{Ctx: context.Background()})
			defer out.Release()
			ok, err := out.WriteFrame(frame)
			require.NoError(b, err)
			require.True(b, ok)
			require.NoError(b, out.DrainFlush())
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				w.buf.Reset()
				for range 500 {
					if ok, err := out.WriteFrame(frame); err != nil || !ok {
						b.Fatal(ok, err)
					}
				}
				if err := out.DrainFlush(); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			require.Equal(b, want, w.buf.Bytes())
			require.True(b, out.BusinessFrameSent())
		})
	}
}

// Keep the whole stream in one read to isolate the cost of a terminal receipt
// when a normal tail would otherwise be batched with it.
func BenchmarkRelayThrough(b *testing.B) {
	const done = "data: [DONE]\n\n"
	for _, tc := range []struct {
		name, tail string
		action     FrameAction
	}{
		{"batched", "", Write}, {"through", "", WriteThrough},
		{"batched_tail", done, Write}, {"through_tail", done, WriteThrough},
	} {
		b.Run(tc.name, func(b *testing.B) {
			src := strings.Repeat("data: x\n\n", 64) + "data: end\n\n" + tc.tail
			w := &safeWriter{}
			cfg := Config{ProcessFrame: func(e Event, _ FrameState) ([]byte, FrameAction, error) {
				if string(e.Data) == "end" {
					return e.Raw, tc.action, nil
				}
				return e.Raw, Write, nil
			}}
			b.ReportAllocs()
			for b.Loop() {
				w.buf.Reset()
				r := RelayWithResult(context.Background(), w, strings.NewReader(src), cfg)
				if r.Err != nil || r.Through != (tc.action == WriteThrough) {
					b.Fatalf("relay: %+v", r)
				}
			}
			require.Equal(b, src, w.String())
			b.ReportMetric(float64(w.Flushes())/float64(b.N), "flushes/op")
			b.ReportMetric(float64(w.WriteCalls())/float64(b.N), "writes/op")
		})
	}
}

// sseFrames 拼 n 个约 size 字节的 data 帧 + [DONE] 终止帧。
func sseFrames(n, size int) []byte {
	payload := strings.Repeat("x", size)
	var b strings.Builder
	for range n {
		b.WriteString(`data: {"id":"c1","choices":[{"delta":{"content":"`)
		b.WriteString(payload)
		b.WriteString(`"}]}]}` + "\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return []byte(b.String())
}

// BenchmarkRelayShortStream 短流形态（fakeup chunks=1 / 快速单事件流）：单帧
// 即 EOF，走首事件立即 flush 路径。衡量每流固定开销（池化读缓冲取还、
// deadline watcher、锁、首 flush 全链）。
// dst 跨迭代复用（Reset 保容量）：sink 增长分配不计入 relay 成本。
func BenchmarkRelayShortStream(b *testing.B) {
	src := sseFrames(1, 200)
	dst := &benchFlusher{hdr: http.Header{}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dst.buf.Reset()
		if err := Relay(context.Background(), dst, bytes.NewReader(src), Config{}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRelayTokenStream 生产长流形态：500 × ~230B token 帧持续到达，
// 4KB 阈值批量与 drain flush 生效区间。
func BenchmarkRelayTokenStream(b *testing.B) {
	src := sseFrames(500, 180)
	dst := &benchFlusher{hdr: http.Header{}}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		dst.buf.Reset()
		if err := Relay(context.Background(), dst, bytes.NewReader(src), Config{}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRelayBulk16K 大帧直写形态：8 × 16KB 帧，越过 4KB bufio 缓冲触发
// bufio 直写路径（绕过 bw 缓冲拷贝）。
func BenchmarkRelayBulk16K(b *testing.B) {
	src := sseFrames(8, 16000)
	dst := &benchFlusher{hdr: http.Header{}}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		dst.buf.Reset()
		if err := Relay(context.Background(), dst, bytes.NewReader(src), Config{}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRelayHeartbeatOff 保活关闭（Interval=0）生产长流形态：验证统一下行
// Output 迁移相对迁移前未使用 Output 的基线 allocs/op、B/op 无新增。工作负载
// 与 BenchmarkRelayTokenStream 相同（500 × ~180B token 帧），仅显式钉住
// Interval=0 语义。
func BenchmarkRelayHeartbeatOff(b *testing.B) {
	src := sseFrames(500, 180)
	dst := &benchFlusher{hdr: http.Header{}}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		dst.buf.Reset()
		if err := Relay(context.Background(), dst, bytes.NewReader(src), Config{Interval: 0}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkIOCopyFloor 同负载 io.Copy 下限：理想 dumb pipe 的 CPU/alloc 基线，
// 用于计算 Relay 相对裸拷贝的开销倍数（含帧解析/OnEvent 视图/drain 机制）。
func BenchmarkIOCopyFloor(b *testing.B) {
	src := sseFrames(500, 180)
	sink := &bytes.Buffer{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink.Reset()
		if _, err := io.Copy(sink, bytes.NewReader(src)); err != nil {
			b.Fatal(err)
		}
	}
}
