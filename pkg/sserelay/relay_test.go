// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sserelay

import (
	"bytes"
	"context"
	"errors"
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

// recorder+flush 的 writer：带 Flusher 的记录器。
// flushed 用 atomic：测试线程与 relay 的 flush 路径并发读写，-race 下需要同步。
type flusherRecorder struct {
	*httptest.ResponseRecorder
	flushed atomic.Int32
}

func (f *flusherRecorder) Flush() { f.flushed.Add(1); f.ResponseRecorder.Flush() }

func relayStream(w http.ResponseWriter, src string, cfg Config) error {
	return Relay(context.Background(), w, strings.NewReader(src), cfg)
}

func TestRelayBeforeEvent(t *testing.T) {
	stop := errors.New("stop")
	for _, mode := range []string{"nil", "observe", "reject"} {
		t.Run(mode, func(t *testing.T) {
			var order []string
			cfg := Config{
				FailOnErrorPayload: true,
				Mapper: func(ev Event) ([]byte, bool) {
					order = append(order, "map")
					return ev.Raw, string(ev.Data) == "drop"
				},
				OnEvent:  func(Event) { order = append(order, "observe") },
				Terminal: func() []byte { order = append(order, "finish"); return []byte("end") },
			}
			if mode != "nil" {
				cfg.BeforeEvent = func(ev Event) error {
					order = append(order, "before")
					if string(ev.Event) == "error" {
						return stop
					}
					return nil
				}
			}
			last := "data: last\n\n"
			if mode == "reject" {
				last = "event: error\ndata: {\"error\":{\"message\":\"bad\"}}\n\n"
			}
			w := httptest.NewRecorder()
			err := relayStream(w, "data: first\n\ndata: drop\n\n"+last, cfg)
			if mode == "reject" {
				require.ErrorIs(t, err, stop)
				require.Equal(t, "data: first\n\n", w.Body.String())
				require.Equal(t, []string{"before", "map", "observe", "before", "map", "observe", "before"}, order)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "data: first\n\n"+last+"end", w.Body.String())
			want := "map observe map observe map observe finish"
			if mode == "observe" {
				want = strings.ReplaceAll(want, "map", "before map")
			}
			require.Equal(t, want, strings.Join(order, " "))
		})
	}
}

func TestProcessFrameStopsBeforeWrite(t *testing.T) {
	rejected := errors.New("frame rejected")
	for _, tc := range []struct{ name, src, want string }{
		{"held", "data: pre\n\nevent: reject\ndata: private\n\ndata: later\n\n", ""},
		{"heartbeat and EOF", ": ping\n\ndata: pre\n\ndata: reject", ": keepalive\n"},
		{"after content", "data: first\n\ndata: reject\n\n", "data: first\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			var mapped, sampled, finished int
			err := relayStream(rec, tc.src, Config{
				ProcessFrame: func(e Event, s FrameState) ([]byte, FrameAction, error) {
					if string(e.Event) == "reject" || string(e.Data) == "reject" {
						return e.Raw, WriteThrough, rejected // 错误优先于返回的待写字节。
					}
					return processPrelude(e, s)
				},
				Mapper:   func(e Event) ([]byte, bool) { mapped++; return e.Raw, false },
				OnEvent:  func(Event) { sampled++ },
				Terminal: func() []byte { finished++; return []byte("data: done\n\n") },
			})
			require.ErrorIs(t, err, rejected, "wire: %q", rec.Body.String())
			require.Equal(t, tc.want, rec.Body.String())
			require.Zero(t, mapped)
			require.Zero(t, sampled)
			require.Zero(t, finished)
		})
	}
}

func TestProcessFrameAfterBeforeEvent(t *testing.T) {
	stop := errors.New("rejected before payload check")
	var processed []string
	w := httptest.NewRecorder()
	err := relayStream(w, "data: first\n\nevent: error\ndata: {\"error\":{\"message\":\"private\"}}\n\n", Config{
		BeforeEvent: func(e Event) error {
			if string(e.Event) == "error" {
				return stop
			}
			return nil
		},
		FailOnErrorPayload: true,
		ProcessFrame: func(e Event, _ FrameState) ([]byte, FrameAction, error) {
			processed = append(processed, string(e.Data))
			return []byte("data: mapped\n\n"), Write, nil
		},
	})
	require.ErrorIs(t, err, stop)
	require.Equal(t, []string{"first"}, processed)
	require.Equal(t, "data: mapped\n\n", w.Body.String())
}

func TestProcessFrameErrorPrecedence(t *testing.T) {
	stop := errors.New("before event")
	for _, reject := range []bool{false, true} {
		w := httptest.NewRecorder()
		var order []string
		err := relayStream(w, "data: held\n\nevent: error\ndata: {\"error\":{\"message\":\"private\"}}\n\n", Config{
			BeforeEvent: func(e Event) error {
				order = append(order, "before")
				if reject && string(e.Event) == "error" {
					return stop
				}
				return nil
			},
			FailOnErrorPayload: true,
			ProcessFrame: func(e Event, _ FrameState) ([]byte, FrameAction, error) {
				order = append(order, "process")
				return e.Raw, Hold, nil
			},
			Terminal: func() []byte { order = append(order, "finish"); return nil },
		})
		if reject {
			require.ErrorIs(t, err, stop)
		} else {
			var payload *PayloadError
			require.ErrorAs(t, err, &payload)
		}
		require.Equal(t, []string{"before", "process", "before"}, order)
		require.Empty(t, w.Body.String())
	}
}

func TestProcessFrameHoldAndDrop(t *testing.T) {
	var buf []byte
	var processed, held []string
	w := httptest.NewRecorder()
	err := relayStream(w, "data: pre-1\n\ndata: skip\n\ndata: pre-2\n\ndata: end", Config{
		ProcessFrame: func(e Event, s FrameState) ([]byte, FrameAction, error) {
			processed = append(processed, string(e.Data))
			require.Equal(t, string(e.Data) == "end", s.Residual)
			buf = append(buf[:0], "data: mapped-"...)
			buf = append(buf, e.Data...)
			if string(e.Data) == "skip" {
				return buf, Drop, nil
			}
			held = append(held, string(e.Data))
			_, action, _ := processPrelude(e, s)
			return append(buf, '\n', '\n'), action, nil
		},
		Terminal: func() []byte { return []byte("data: done\n\n") },
	})
	require.NoError(t, err)
	require.Equal(t, "data: mapped-pre-1\n\ndata: mapped-pre-2\n\ndata: mapped-end\n\ndata: done\n\n", w.Body.String())
	require.Equal(t, []string{"pre-1", "skip", "pre-2", "end"}, processed)
	require.Equal(t, []string{"pre-1", "pre-2", "end"}, held)
}

func TestRelayPreservesRawBytes(t *testing.T) {
	src := "event: message_start\ndata: {\"type\":\"message_start\"}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, src, Config{}))
	require.Equal(t, src, rec.Body.String())
}

func TestRelayPreservesCRLFAndComments(t *testing.T) {
	src := ": comment line\r\nevent: ping\r\ndata: x\r\n\r\n"
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, src, Config{}))
	require.Equal(t, src, rec.Body.String())
}

func TestRelayPreservesMultiLineData(t *testing.T) {
	src := "data: line1\ndata: line2\n\n"
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, src, Config{}))
	require.Equal(t, src, rec.Body.String())
}

func TestRelayVeryLongFrame(t *testing.T) {
	long := strings.Repeat("x", 1<<20) // 1 MiB 单行，超过默认 4KiB bufio buffer
	src := "data: " + long + "\n\n"
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, src, Config{}))
	require.Equal(t, src, rec.Body.String())
}

// TestRelayEOFFlushesFinalFrameWithoutBlankLine 回归：EOF 双返回
// （"数据+io.EOF"，无末尾空行的关闭风格——第三方兼容上游）时末帧必须 flush
// ——否则 OnEvent 看不到 completed 帧 → usage 提取落空 → cost=0 落账；
// 输出字节必须完整原样（EOF 中途截断按 WHATWG 视同空行派发直写）。
func TestRelayEOFFlushesFinalFrameWithoutBlankLine(t *testing.T) {
	src := "data: {\"type\":\"response.completed\",\"usage\":{\"total_tokens\":9}}\n"
	var got []Event
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, src, Config{
		OnEvent: func(e Event) { got = append(got, e) },
	}))
	require.Len(t, got, 1, "EOF 无空行帧必须派发给 OnEvent（丢帧 = 计费为零）")
	require.Equal(t, `{"type":"response.completed","usage":{"total_tokens":9}}`, string(got[0].Data))
	require.Equal(t, src, rec.Body.String(), "输出字节必须完整原样转发")
}

// TestRelayEOFFlushesLongLineWithoutNewline 顺带覆盖：ErrBufferFull
// + EOF 双返回的长行（> 8KiB bufio buffer、无末尾换行）——末帧由多段累积，
// EOF 时必须整体 flush（字节完整 + OnEvent 可见），不可丢。
func TestRelayEOFFlushesLongLineWithoutNewline(t *testing.T) {
	long := strings.Repeat("x", 1<<20) // 1 MiB 单行
	src := "data: " + long             // 无 \n
	var got []Event
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, src, Config{
		OnEvent: func(e Event) { got = append(got, e) },
	}))
	require.Len(t, got, 1, "ErrBufferFull+EOF 长行必须派发为末帧")
	require.Equal(t, long, string(got[0].Data), "长行 Data 必须全量命中（旧实现截断于首 chunk）")
	require.Equal(t, src, rec.Body.String(), "长行字节必须完整原样转发")
}

// TestRelayLongLineDataFull spec 2026-08-16 sserelay-lines >8KB 单行 data
// （响应对象 JSON：output 数组 + 尾部 usage——真实 response.completed 帧形状，
// usage 位于 8192B 截断区外）。旧实现 Data 在首 chunk 处截断 → usage 提取落空
// → 计费归零。续片内容含冒号（"usage":{...}）不得被误判为字段行（同场景）。
func TestRelayLongLineDataFull(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`{"type":"response.completed","response":{"id":"r","output":[`)
	item := `{"type":"function_call","name":"f","arguments":"aaaa"}`
	for i := range 400 {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(item)
	}
	sb.WriteString(`],"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}}`)
	payload := sb.String()
	require.Greater(t, len(payload), 8192, "usage 必须位于 8192B 截断区外")
	src := "data: " + payload + "\n\n"
	var got []Event
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, src, Config{
		OnEvent: func(e Event) { got = append(got, e) },
	}))
	require.Len(t, got, 1, "长行帧不得拆出多余空帧")
	require.Equal(t, payload, string(got[0].Data), "Data 必须全量命中（截断 = usage 提取落空 = 计费归零）")
	require.Equal(t, "response.completed", string(got[0].EventName()), "data-only 长行帧 type 推断不受续片影响")
	require.Equal(t, src, rec.Body.String(), "原始字节转发零变化")
}

// TestRelayLongLineColonInContinuation spec 续片 chunk 含冒号不得被当作
// 字段行丢弃——内容判据（按冒号/字段名解析续片）会把 "aaaa:bbb…" chunk 当
// 新字段行；state-based 判据下续片恒归 data 行。
func TestRelayLongLineColonInContinuation(t *testing.T) {
	payload := strings.Repeat("a", 8190) + ":" + strings.Repeat("b", 5000)
	src := "data: " + payload + "\n\n"
	var got []Event
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, src, Config{
		OnEvent: func(e Event) { got = append(got, e) },
	}))
	require.Len(t, got, 1)
	require.Equal(t, payload, string(got[0].Data), "续片含冒号必须原样并入 data")
	require.Equal(t, src, rec.Body.String())
}

// TestRelayCommentLinesNotInData spec 注释行回归——": c" 行（非续片状态）
// 不得出现在 Data 中（splitField 注释行返回 nil；state-based 判据不得改变）。
func TestRelayCommentLinesNotInData(t *testing.T) {
	src := ": c\n: not data\ndata: x\n\n"
	var got []Event
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, src, Config{
		OnEvent: func(e Event) { got = append(got, e) },
	}))
	require.Len(t, got, 1)
	require.Equal(t, "x", string(got[0].Data), "注释行不得进入 Data")
	require.Equal(t, src, rec.Body.String())
}

// TestRelayLongLineForkPoint8186 spec 精确分叉点——payload=8186B 时行总长
// 8193B（"data: " 6B + 8186B + "\n"）：头 8192B 恰为缓冲整数倍（4KB 读缓冲
// 分两段 ErrBufferFull、均无 \n），尾 chunk = 孤立 "\n"。孤立 \n 是续行终止符
// 而非帧分隔空行——空行 flush 必须 gating 于 !inLine，否则尾 chunk 触发一次
// 空帧 flush（flushes=2+空帧）。断言单帧 flush、Data 全量、无多余空帧。
func TestRelayLongLineForkPoint8186(t *testing.T) {
	payload := strings.Repeat("x", 8186)
	src := "data: " + payload + "\n\n"
	var got []Event
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, src, Config{
		OnEvent: func(e Event) { got = append(got, e) },
	}))
	require.Len(t, got, 1, "孤立 \n 尾 chunk 不得触发空帧 flush（gating 失效 = flushes=2+空帧）")
	require.Equal(t, payload, string(got[0].Data))
	require.Equal(t, src, rec.Body.String())
}

// TestRelayLongLineCRLF spec CRLF 长行——续片含 \r\n 尾部剥离（Data 不含
// 行终止符），CRLF 空行正常分帧。
func TestRelayLongLineCRLF(t *testing.T) {
	payload := strings.Repeat("x", 10000)
	src := "data: " + payload + "\r\n\r\n"
	var got []Event
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, src, Config{
		OnEvent: func(e Event) { got = append(got, e) },
	}))
	require.Len(t, got, 1)
	require.Equal(t, payload, string(got[0].Data), "CRLF 行终止符必须剥离")
	require.Equal(t, src, rec.Body.String())
}

// TestRelayMultiDataAndLongLineMixed spec 多 data 行 + 长行混合——\n 合并
// 语义逐位不变（"a\n" + 长行 + "\nb"），续片不得插入多余 \n 或丢失边界。
func TestRelayMultiDataAndLongLineMixed(t *testing.T) {
	long := strings.Repeat("y", 10000)
	src := "data: a\n" + "data: " + long + "\n" + "data: b\n\n"
	var got []Event
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, src, Config{
		OnEvent: func(e Event) { got = append(got, e) },
	}))
	require.Len(t, got, 1)
	require.Equal(t, "a\n"+long+"\nb", string(got[0].Data), "\n 合并语义不得被续片破坏")
	require.Equal(t, src, rec.Body.String())
}

func TestRelayOnEventReceivesTypedEvent(t *testing.T) {
	var got []Event
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, "event: message_delta\ndata: {\"usage\":{\"output_tokens\":5}}\n\n", Config{
		OnEvent: func(e Event) { got = append(got, e) },
	}))
	require.Len(t, got, 1)
	require.Equal(t, "message_delta", string(got[0].Event))
	require.Equal(t, `{"usage":{"output_tokens":5}}`, string(got[0].Data))
	require.Contains(t, string(got[0].Raw), "event: message_delta")
}

func TestRelayOnEventReceivesDone(t *testing.T) {
	var got []Event
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, "data: [DONE]\n\n", Config{
		OnEvent: func(e Event) { got = append(got, e) },
	}))
	require.Len(t, got, 1)
	require.Equal(t, "", string(got[0].Event))
	require.Equal(t, "[DONE]", string(got[0].Data))
}

func TestRelayMultiLineDataMergedInOnEvent(t *testing.T) {
	var got []Event
	rec := httptest.NewRecorder()
	require.NoError(t, relayStream(rec, "data: a\ndata: b\n\n", Config{
		OnEvent: func(e Event) { got = append(got, e) },
	}))
	require.Len(t, got, 1)
	require.Equal(t, "a\nb", string(got[0].Data)) // SSE 规范：多行 data 以 \n 连接
}

func TestEventNamePrefersEventField(t *testing.T) {
	e := Event{Event: []byte("response.completed"), Data: []byte(`{"type":"ignored"}`)}
	require.Equal(t, "response.completed", string(e.EventName()), "event: 字段优先，不依赖 data")
}

func TestEventNameInfersFromDataType(t *testing.T) {
	// 缺 event: 名的 data-only 帧（非规范上游）：data JSON 的 type 与事件名同值
	e := Event{Data: []byte(`{"type":"response.output_text.delta","delta":"x"}`)}
	require.Equal(t, "response.output_text.delta", string(e.EventName()))
}

func TestEventNameEmptyWhenUninferrable(t *testing.T) {
	require.Empty(t, Event{Data: []byte("[DONE]")}.EventName(), "非 JSON 载荷")
	require.Empty(t, Event{Data: []byte(`{"no_type":1}`)}.EventName(), "JSON 但无 type 字段")
	require.Empty(t, Event{Data: nil}.EventName(), "空载荷")
}

// TestEventNameAnchorPath 字节锚定路径（spec 2026-08-16-single-pass-parse-design
// ）：帧首 `{"type":"` 形态 → 值区间直切片（零拷贝零分配）。
func TestEventNameAnchorPath(t *testing.T) {
	e := Event{Data: []byte(`{"type":"response.output_text.delta","delta":"x"}`)}
	got := e.EventName()
	require.Equal(t, "response.output_text.delta", string(got))
	// 锚定命中：返回切片指向输入字节（零拷贝——与旧全量解码本次分配区分）
	require.Same(t, &e.Data[len(typeAnchorPrefix)], &got[0], "锚定路径零拷贝直切片")
}

// TestEventNameAnchorEmptyType 空串 type（{"type":""}）→ 空名（与旧
// t.Type=="" → nil 语义一致）。
func TestEventNameAnchorEmptyType(t *testing.T) {
	require.Empty(t, Event{Data: []byte(`{"type":""}`)}.EventName())
}

// TestEventNameAnchorFallback 锚定不匹配形态 → 回退全量解码，行为逐字节不变：
// 非首键 type / 冒号后空白 / 前导空白 / type 非字符串 / type 显式 null。
func TestEventNameAnchorFallback(t *testing.T) {
	cases := []struct {
		name string
		data string
		want string
	}{
		{"非首键type", `{"a":1,"type":"x"}`, "x"},
		{"冒号后空白", `{"type" : "x"}`, "x"},
		{"前导空白", ` {"type":"x"}`, "x"},
		{"type非字符串", `{"type":123}`, ""},
		{"type显式null", `{"type":null}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, string(Event{Data: []byte(tc.data)}.EventName()), "data=%s", tc.data)
		})
	}
}

// TestEventNameAnchorEscapedValueRawRetention 值含转义引号：锚定仍命中（\ 跳
// 过转义目标）→ 返回裸字节（转义保留）——与 eventTypeIs 逐字节比较语义一致；
// 类型值恒无转义的机器生成形态下等价（比较目标为 ASCII 常量，转义形态必
// ≠ 目标，宁漏勿错方向）。
func TestEventNameAnchorEscapedValueRawRetention(t *testing.T) {
	got := Event{Data: []byte(`{"type":"a\"b"}`)}.EventName()
	require.Equal(t, `a\"b`, string(got), "锚定命中返回裸字节（\\\" 不物化解码）")
}

// TestEventNameAnchorZeroAlloc 锚定命中路径零分配（热路径红线；回退路径允许
// 分配——AllocsPerRun 只断言锚定形态）。
func TestEventNameAnchorZeroAlloc(t *testing.T) {
	data := []byte(`{"type":"response.output_text.delta","delta":"x"}`)
	alloc := testing.AllocsPerRun(100, func() {
		_ = Event{Data: data}.EventName()
	})
	require.Zero(t, alloc, "锚定路径必须零分配（每帧调用——热路径红线）")
}

func TestRelayFirstEventFlushesImmediately(t *testing.T) {
	fr := &flusherRecorder{ResponseRecorder: httptest.NewRecorder()}
	require.NoError(t, relayStream(fr, "data: {\"a\":1}\n\n", Config{FlushBytes: 4096}))
	require.True(t, fr.Flushed, "首个事件必须触发 Flush")
	require.Equal(t, int32(1), fr.flushed.Load())
}

func TestRelayBatchesUntilThreshold(t *testing.T) {
	fr := &flusherRecorder{ResponseRecorder: httptest.NewRecorder()}
	// 3 个各 2056B 的事件，阈值 4096：首事件立即 flush（不重置累计，2056 仍计入阈值），
	// 第 2 个使累计 4112 >= 4096 触发 flush 并归零，第 3 个未达阈值，由流结束残余 flush
	var src strings.Builder
	for range 3 {
		src.WriteString("data: ")
		src.WriteString(strings.Repeat("y", 2048))
		src.WriteString("\n\n")
	}
	require.NoError(t, relayStream(fr, src.String(), Config{FlushBytes: 4096}))
	// 首事件 1 次 + 第 2 事件攒满阈值 1 次 + 流结束残余 1 次
	require.Equal(t, int32(3), fr.flushed.Load())
}

// stagedReader 依次返回 chunks，之后阻塞在 block 上：用于构造"流仍存活、
// 停在 Read 上、没有下一帧"的场景。
type stagedReader struct {
	chunks [][]byte
	block  chan struct{}
	offset int
}

func (s *stagedReader) Read(p []byte) (int, error) {
	if len(s.chunks) > 0 {
		n := copy(p, s.chunks[0][s.offset:])
		s.offset += n
		if s.offset == len(s.chunks[0]) {
			s.chunks = s.chunks[1:]
			s.offset = 0
		}
		return n, nil
	}
	<-s.block
	return 0, io.EOF
}

// 池中复用的读缓冲可能只有 1B；固定切短 Read 以避免依赖池命中或测试顺序。
func TestRelayStagedReaderShortBuffer(t *testing.T) {
	src := &stagedReader{chunks: [][]byte{[]byte("data: a\n\n"), []byte("data: b\n\n")}, block: make(chan struct{})}
	close(src.block)
	dst := httptest.NewRecorder()
	oneByte := relayReadFunc(func(p []byte) (int, error) { return src.Read(p[:1]) })
	require.NoError(t, Relay(t.Context(), dst, oneByte, Config{}))
	require.Equal(t, "data: a\n\ndata: b\n\n", dst.Body.String())
}

// TestRelayFlushedBeforeBlockingRead 钉住 flush-on-drain 语义：源在发出帧后
// 阻塞时，帧字节必须在 relay 阻塞于下一次 Read 之前就已 flush——阻塞发生在
// drain（读缓冲边界同步 flush）之后；逐帧 timer 机制已删，不存在"等一次
// timer 火才把字节推出"的路径（旧测试 TestRelayTimerFlushesWithoutNextEvent
// 钉的正是那种 timer 兜底，机制删除后该空 flush 不再存在）。
func TestRelayFlushedBeforeBlockingRead(t *testing.T) {
	fr := &flusherRecorder{ResponseRecorder: httptest.NewRecorder()}
	src := &stagedReader{chunks: [][]byte{[]byte("data: x\n\n")}, block: make(chan struct{})}
	errCh := make(chan error, 1)
	go func() {
		errCh <- Relay(context.Background(), fr, src, Config{FlushBytes: 4096})
	}()
	// 首事件即时 flush。
	require.Eventually(t, func() bool { return fr.flushed.Load() >= 1 }, time.Second, time.Millisecond)
	// 源阻塞在 Read 上：relay 未退出。
	select {
	case err := <-errCh:
		t.Fatalf("relay exited while source was still blocked: %v", err)
	default:
	}
	// 静置窗口内不得再出现任何 flush（没有 timer，也没有第二次空 flush）。
	time.Sleep(60 * time.Millisecond)
	require.Equal(t, int32(1), fr.flushed.Load(), "no flush source may fire while blocked")
	close(src.block)
	require.NoError(t, <-errCh)
}

func TestRelayReaderErrorPropagates(t *testing.T) {
	rec := httptest.NewRecorder()
	rd := &errorReader{err: errors.New("boom")}
	err := Relay(context.Background(), rec, rd, Config{})
	require.Error(t, err)
}

type relayReadFunc func([]byte) (int, error)

func (f relayReadFunc) Read(p []byte) (int, error) { return f(p) }

func TestRelayConsumedSource(t *testing.T) {
	const frame = "data: x\n\n"
	shared := errors.New("same error from source, callback or writer")
	wire := errors.New("heartbeat failed")
	for _, tc := range []struct {
		name, data, action                     string
		srcErr, wantMain, wantRead, wantMasked error
	}{
		{"direct", "", "", shared, shared, shared, nil},
		{"consumed_suffix", frame, "", shared, shared, shared, nil},
		{"callback_before_suffix", frame, "callback", shared, shared, nil, nil},
		{"write_before_suffix", frame, "write", shared, shared, nil, nil},
		{"cancel_before_suffix", frame, "cancel", shared, context.Canceled, nil, nil},
		{"eof", frame, "", io.EOF, nil, nil, nil},
		{"pre_cancel", "", "pre_cancel", shared, context.Canceled, nil, nil},
		{"source_canceled", "", "cancel", context.Canceled, context.Canceled, context.Canceled, nil},
		{"context_masks_source", "", "cancel", shared, context.Canceled, shared, shared},
		{"heartbeat_masks_source", "", "heartbeat", shared, wire, shared, shared},
		{"line_limit", "x", "", nil, ErrLineTooLong, nil, nil},
		{"context_masks_limit", "x", "cancel", nil, context.Canceled, nil, ErrLineTooLong},
		{"no_progress", "", "", nil, io.ErrNoProgress, nil, nil},
		{"heartbeat_masks_no_progress", "", "heartbeat", nil, wire, nil, io.ErrNoProgress},
		{"source_no_progress", "", "", io.ErrNoProgress, io.ErrNoProgress, io.ErrNoProgress, nil},
		{"source_line_limit", "", "", ErrLineTooLong, ErrLineTooLong, ErrLineTooLong, nil},
	} {
		for _, api := range []string{"legacy", "result"} {
			t.Run(api+"/"+tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var w http.ResponseWriter = httptest.NewRecorder()
				var cfg Config
				switch tc.action {
				case "pre_cancel":
					cancel()
				case "callback":
					cfg.BeforeEvent = func(Event) error { return shared }
				case "write":
					w = &errorOnceWriter{err: shared}
				case "heartbeat":
					w = &errorOnceWriter{err: wire}
					cfg.Output = NewOutput(w, 0, OutputOptions{})
					defer cfg.Output.Release()
					require.ErrorIs(t, cfg.Output.Heartbeat(), wire)
				}
				// 最后的空行和错误同一次 Read 返回，不依赖池中缓冲还有多大。
				last := tc.data
				calls := 0
				var src io.Reader = relayReadFunc(func(p []byte) (int, error) {
					calls++
					require.LessOrEqual(t, calls, 100, "empty reader must not spin")
					if tc.action == "cancel" {
						cancel()
					}
					return copy(p, last), tc.srcErr
				})
				switch tc.data {
				case frame:
					src = io.MultiReader(strings.NewReader("data: x\n"), src)
					last = "\n"
				case "x":
					// 不把池缓冲缩到单字节；填满上限的最后一字节仍由 src 与取消同步交付。
					cfg.MaxLineBytes = readBufInit
					src = io.MultiReader(strings.NewReader(strings.Repeat("x", cfg.MaxLineBytes-1)), src)
				}
				if api == "legacy" {
					err, masked := RelayWithReadCause(ctx, w, src, cfg)
					require.ErrorIs(t, err, tc.wantMain)
					require.ErrorIs(t, masked, tc.wantMasked)
				} else {
					result := RelayWithResult(ctx, w, src, cfg)
					require.ErrorIs(t, result.Err, tc.wantMain)
					require.Equal(t, tc.wantRead, result.ReadErr)
				}
				if tc.action == "pre_cancel" {
					require.Zero(t, calls)
				} else if tc.data == frame && tc.action == "" {
					require.Equal(t, frame, w.(*httptest.ResponseRecorder).Body.String())
				}
			})
		}
	}
}

func TestRelayTerminalDelivery(t *testing.T) {
	const first, end, next = "data: a\n\n", "data: end\n\n", "data: next\n\n"
	large := strings.Repeat("x", 8192)
	for _, tc := range []struct {
		name, raw, want string
		flushes         int32
		delivered       bool
	}{
		{"first", end, end, 1, true},
		{"fifo", first + end + next + "data: half", first + end + next, 3, true},
		{"threshold", first + end, first + end, 2, true},
		{"implicit", first + end, first + large, 2, true},
		{"heartbeat", first + end + next, first + end + heartbeatFrame, 3, true},
		{"held", end, "", 0, false},
		{"released unrelated", end + next, end + next, 1, false},
		{"drop", end + first + next, first, 1, false},
		{"nil", end + first + next, first, 1, false},
		{"empty", first + end, first, 1, false},
		{"finished", end, "", 0, false},
		{"cancel", first + end, first, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := &flusherRecorder{ResponseRecorder: httptest.NewRecorder()}
			threshold := 1 << 20
			if tc.name == "threshold" {
				threshold = len(first + end)
			}
			out := NewOutput(w, 0, OutputOptions{Ctx: ctx, FlushBytes: threshold})
			defer out.Release()
			cfg := Config{Output: out, Terminal: func() []byte { t.Fatal("must not synthesize on error"); return nil }}
			cfg.ProcessFrame = func(e Event, _ FrameState) ([]byte, FrameAction, error) {
				if string(e.Data) == "next" && tc.name == "heartbeat" {
					require.NoError(t, out.Heartbeat())
					return nil, Drop, nil
				}
				if string(e.Data) != "end" {
					return e.Raw, Write, nil
				}
				switch tc.name {
				case "implicit":
					return []byte(large), WriteThrough, nil
				case "held", "released unrelated":
					return e.Raw, Hold, nil
				case "drop":
					return e.Raw, Drop, nil
				case "nil":
					return nil, WriteThrough, nil
				case "empty":
					return e.Raw[:0], WriteThrough, nil
				case "cancel":
					cancel()
				case "finished":
					out.Finish()
				}
				return e.Raw, WriteThrough, nil
			}
			res := RelayWithResult(ctx, w, &errorReader{data: tc.raw, err: io.ErrUnexpectedEOF}, cfg)
			if tc.name == "cancel" {
				require.ErrorIs(t, res.Err, context.Canceled)
				require.NoError(t, res.ReadErr)
			} else {
				require.ErrorIs(t, res.Err, io.ErrUnexpectedEOF)
				require.ErrorIs(t, res.ReadErr, io.ErrUnexpectedEOF)
			}
			out.Finish()
			require.Equal(t, tc.delivered, res.Through)
			require.Equal(t, tc.want, w.Body.String())
			require.Equal(t, tc.flushes, w.flushed.Load())
		})
	}
	for _, from := range []string{"read", "callback"} {
		t.Run("drain failure masks only "+from, func(t *testing.T) {
			w := &partialWriteWriter{failAt: 2, err: io.ErrClosedPipe}
			out := NewOutput(w, 0, OutputOptions{})
			defer out.Release()
			cfg := Config{Output: out, ProcessFrame: func(e Event, _ FrameState) ([]byte, FrameAction, error) {
				switch string(e.Data) {
				case "end":
					return e.Raw, WriteThrough, nil
				case "next":
					if from == "callback" {
						return nil, Drop, errors.New("rejected")
					}
				}
				return e.Raw, Write, nil
			}}
			// Through itself has flushed. Drain failure now belongs to the accepted tail.
			src := &errorReader{data: end + first + next, err: io.ErrUnexpectedEOF}
			err, masked := RelayWithReadCause(t.Context(), w, src, cfg)
			require.ErrorIs(t, err, io.ErrClosedPipe)
			require.True(t, out.WriteFailed())
			require.Equal(t, 2, w.calls)
			if from == "read" {
				require.ErrorIs(t, masked, io.ErrUnexpectedEOF)
			} else {
				require.NoError(t, masked)
			}
		})
	}
	for _, mode := range []string{"borrower", "owner", "elapsed", "live"} {
		t.Run("after_final_drain/"+mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner, stop := context.WithCancel(t.Context())
				defer stop()
				borrower, cancel := context.WithCancel(t.Context())
				defer cancel()
				d := time.Now().Add(time.Second)
				w := &scopedDeadlineWriter{}
				w.onClear = func() {
					if w.Flushes() == 2 {
						switch mode {
						case "borrower":
							cancel()
						case "owner":
							stop()
						case "elapsed":
							<-time.After(time.Until(d))
						}
					}
				}
				o := NewOutput(w, 0, OutputOptions{Ctx: owner, WriteDeadline: d})
				src := &errorReader{data: end + next, err: io.EOF}
				calls := 0
				result := RelayWithResult(borrower, w, src, Config{Output: o, ProcessFrame: func(e Event, _ FrameState) ([]byte, FrameAction, error) {
					if string(e.Data) == "end" {
						return e.Raw, WriteThrough, nil
					}
					return e.Raw, Write, nil
				}, Terminal: func() []byte { calls++; return nil }})
				state := o.State()
				require.False(t, o.ReleaseAndReportDeadline())
				require.Equal(t, 1, src.reads)
				require.Equal(t, end+next, w.String())
				require.Equal(t, []time.Time{d, {}, d, {}}, w.deadlines)
				require.True(t, result.Through)
				require.NoError(t, result.ReadErr)
				require.False(t, state.WriteFailed)
				if mode == "live" {
					require.Equal(t, 1, calls)
					require.NoError(t, result.Err)
				} else {
					require.Zero(t, calls, "a nil-returning Terminal can still mutate mapper state")
					if mode == "elapsed" {
						require.ErrorIs(t, result.Err, context.DeadlineExceeded)
					} else {
						require.ErrorIs(t, result.Err, context.Canceled)
					}
				}
			})
		})
	}
	for _, mode := range []string{"canceled", "owner_canceled", "failed_heartbeat"} {
		t.Run("no_synthesis/"+mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			owner, stop := context.WithCancel(t.Context())
			defer stop()
			w := &errorOnceWriter{err: io.ErrClosedPipe}
			out := NewOutput(w, 0, OutputOptions{Ctx: owner})
			defer out.Release()
			src := &errorReader{data: "data: partial", err: io.EOF, onRead: func() {
				switch mode {
				case "canceled":
					cancel()
				case "owner_canceled":
					stop()
				case "failed_heartbeat":
					require.ErrorIs(t, out.Heartbeat(), io.ErrClosedPipe)
				}
			}}
			var residual, terminal bool
			res := RelayWithResult(ctx, w, src, Config{Output: out, ProcessFrame: func(e Event, state FrameState) ([]byte, FrameAction, error) {
				residual = state.Residual
				return nil, Drop, nil
			}, Terminal: func() []byte { terminal = true; return []byte("end") }})
			require.False(t, residual)
			require.False(t, terminal)
			require.NoError(t, res.ReadErr)
			if mode == "failed_heartbeat" {
				require.ErrorIs(t, res.Err, io.ErrClosedPipe)
				require.Equal(t, 1, w.calls)
			} else {
				require.ErrorIs(t, res.Err, context.Canceled)
				require.Zero(t, w.calls)
			}
		})
	}
}

func TestRelayHeartbeatMasksOnlyRead(t *testing.T) {
	cause := errors.New("upstream rejection")
	for _, from := range []string{"read", "processor"} {
		t.Run(from, func(t *testing.T) {
			w := &errorWriter{}
			out := NewOutput(w, 0, OutputOptions{})
			defer out.Release()
			wireErr := out.Heartbeat()
			require.Error(t, wireErr)
			var src io.Reader = &errorReader{err: cause}
			cfg := Config{Output: out}
			if from == "processor" {
				src = strings.NewReader("data: x\n\n")
				cfg.ProcessFrame = func(Event, FrameState) ([]byte, FrameAction, error) { return nil, Drop, cause }
			}
			err, masked := RelayWithReadCause(t.Context(), w, src, cfg)
			require.ErrorIs(t, err, wireErr)
			if from == "read" {
				require.ErrorIs(t, masked, cause)
			} else {
				require.NoError(t, masked)
			}
		})
	}
}

func TestRelayDeadlineBeforeReadHasNoCause(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	err, masked := RelayWithReadCause(ctx, httptest.NewRecorder(), &errorReader{err: errors.New("unread")}, Config{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, masked)
}

type errorReader struct {
	err    error
	data   string
	onRead func()
	reads  int
}

func (r *errorReader) Read(p []byte) (int, error) {
	r.reads++
	if r.onRead != nil {
		r.onRead()
	}
	return copy(p, r.data), r.err
}

func TestRelayReadEvidence(t *testing.T) {
	cause := errors.New("upstream rejection")
	const frame = "data: x\n\n"
	for _, tc := range []struct {
		name, data string
		processErr error
		consumed   bool
	}{
		{"direct", "", nil, true},
		{"frame then error", frame, nil, true},
		{"processor stops before error", frame, cause, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &errorReader{data: tc.data, err: cause}
			w := httptest.NewRecorder()
			var processed string
			res := RelayWithResult(t.Context(), w, src, Config{ProcessFrame: func(e Event, _ FrameState) ([]byte, FrameAction, error) {
				processed += string(e.Raw)
				return e.Raw, Write, tc.processErr
			}})
			require.Equal(t, 1, src.reads)
			require.Equal(t, tc.data, processed)
			require.ErrorIs(t, res.Err, cause)
			require.False(t, res.ReadMasked)
			if tc.consumed {
				require.Equal(t, tc.data, w.Body.String())
				require.ErrorIs(t, res.ReadErr, cause)
				require.Same(t, cause, res.ReadErr)
			} else {
				require.Empty(t, w.Body.String())
				require.Nil(t, res.ReadErr)
			}
		})
	}
	t.Run("legacy direct", func(t *testing.T) {
		primary, legacyDirectMasked := RelayWithReadCause(t.Context(), httptest.NewRecorder(), &errorReader{err: cause}, Config{})
		require.ErrorIs(t, primary, cause)
		require.NoError(t, legacyDirectMasked)
	})
	t.Run("terminal drain masks read", func(t *testing.T) {
		writeErr := errors.New("drain failed")
		w := &failAfterFirstWriteWriter{err: writeErr}
		out := NewOutput(w, 0, OutputOptions{})
		defer out.Release()
		src := &errorReader{data: "data: end\n\n" + frame + "data: partial", err: cause}
		result := RelayWithResult(t.Context(), w, src, Config{Output: out, ProcessFrame: func(e Event, _ FrameState) ([]byte, FrameAction, error) {
			if string(e.Data) == "end" {
				return e.Raw, WriteThrough, nil
			}
			return e.Raw, Write, nil
		}})
		require.Same(t, cause, result.ReadErr)
		require.True(t, result.ReadMasked)
		require.ErrorIs(t, result.Err, writeErr)
		require.True(t, result.Through)
		require.Equal(t, 2, w.calls)
	})
	t.Run("writer stops before error", func(t *testing.T) {
		w := &errorOnceWriter{err: cause}
		src := &errorReader{data: frame, err: cause}
		res := RelayWithResult(t.Context(), w, src, Config{})
		require.Equal(t, 1, src.reads)
		require.Equal(t, 1, w.calls)
		require.ErrorIs(t, res.Err, cause)
		require.Nil(t, res.ReadErr)
		require.False(t, res.ReadMasked)
	})
	t.Run("cancel stops before error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		src := &errorReader{data: frame, err: cause, onRead: cancel}
		w := httptest.NewRecorder()
		res := RelayWithResult(ctx, w, src, Config{})
		require.Equal(t, 1, src.reads)
		require.Empty(t, w.Body.String())
		require.ErrorIs(t, res.Err, context.Canceled)
		require.Nil(t, res.ReadErr)
		require.False(t, res.ReadMasked)
	})

	wireErr := errors.New("heartbeat failed")
	for _, tc := range []struct {
		name              string
		source            error
		heartbeat, cancel bool
		want, masked      error
		readMasked        bool
	}{
		{"cancel", cause, false, true, context.Canceled, cause, true},
		{"heartbeat", cause, true, false, wireErr, cause, true},
		{"heartbeat same error", wireErr, true, false, wireErr, wireErr, true},
		{"heartbeat and cancel", cause, true, true, wireErr, cause, true},
		{"source canceled", context.Canceled, false, true, context.Canceled, nil, false},
		{"source canceled and heartbeat", context.Canceled, true, true, wireErr, nil, true},
		{"source no progress", io.ErrNoProgress, false, false, io.ErrNoProgress, nil, false},
		{"source line limit", ErrLineTooLong, false, false, ErrLineTooLong, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, legacy := range []bool{true, false} {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := &errorOnceWriter{err: wireErr}
				out := NewOutput(w, 0, OutputOptions{Ctx: ctx})
				defer out.Release()
				src := &errorReader{err: tc.source, onRead: func() {
					if tc.heartbeat {
						require.ErrorIs(t, out.Heartbeat(), wireErr)
					}
					if tc.cancel {
						cancel()
					}
				}}
				if legacy {
					primary, masked := RelayWithReadCause(ctx, w, src, Config{Output: out})
					require.ErrorIs(t, primary, tc.want)
					require.ErrorIs(t, masked, tc.masked)
				} else {
					res := RelayWithResult(ctx, w, src, Config{Output: out})
					require.ErrorIs(t, res.Err, tc.want)
					require.ErrorIs(t, res.ReadErr, tc.source)
					require.Same(t, tc.source, res.ReadErr)
					require.Equal(t, tc.readMasked, res.ReadMasked)
				}
				require.Equal(t, 1, src.reads)
			}
		})
	}
	t.Run("cancel before read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		src := &errorReader{err: context.Canceled}
		res := RelayWithResult(ctx, httptest.NewRecorder(), src, Config{})
		require.Zero(t, src.reads)
		require.ErrorIs(t, res.Err, context.Canceled)
		require.Nil(t, res.ReadErr)
		require.False(t, res.ReadMasked)
	})
	t.Run("line limit", func(t *testing.T) {
		src := strings.NewReader(strings.Repeat("x", readBufInit+1))
		res := RelayWithResult(t.Context(), httptest.NewRecorder(), src, Config{MaxLineBytes: readBufInit})
		require.Equal(t, 1, src.Len())
		require.ErrorIs(t, res.Err, ErrLineTooLong)
		require.Nil(t, res.ReadErr)
		require.False(t, res.ReadMasked)
	})
	t.Run("empty read limit", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		src := &errorReader{}
		res := RelayWithResult(ctx, httptest.NewRecorder(), src, Config{})
		require.Equal(t, 100, src.reads)
		require.ErrorIs(t, res.Err, io.ErrNoProgress)
		require.Nil(t, res.ReadErr)
		require.False(t, res.ReadMasked)
	})
	t.Run("heartbeat masks local guard only for legacy", func(t *testing.T) {
		for _, legacy := range []bool{true, false} {
			w := &errorOnceWriter{err: wireErr}
			out := NewOutput(w, 0, OutputOptions{})
			defer out.Release()
			require.ErrorIs(t, out.Heartbeat(), wireErr)
			src := strings.NewReader(strings.Repeat("x", readBufInit+1))
			cfg := Config{Output: out, MaxLineBytes: readBufInit}
			if legacy {
				primary, masked := RelayWithReadCause(t.Context(), w, src, cfg)
				require.ErrorIs(t, primary, wireErr)
				require.ErrorIs(t, masked, ErrLineTooLong)
			} else {
				res := RelayWithResult(t.Context(), w, src, cfg)
				require.ErrorIs(t, res.Err, wireErr)
				require.Nil(t, res.ReadErr)
				require.False(t, res.ReadMasked)
			}
			require.Equal(t, 1, src.Len())
		}
	})
	t.Run("non comparable displaced by equal heartbeat", func(t *testing.T) {
		original := readErrorBytes("same")
		w := &errorOnceWriter{err: readErrorBytes("same")}
		out := NewOutput(w, 0, OutputOptions{})
		defer out.Release()
		src := &errorReader{err: original, onRead: func() { require.Equal(t, w.err, out.Heartbeat()) }}
		res := RelayWithResult(t.Context(), w, src, Config{Output: out})
		require.Equal(t, w.err, res.Err)
		require.Equal(t, original, res.ReadErr)
		require.True(t, res.ReadMasked)
	})
	t.Run("non comparable source error", func(t *testing.T) {
		original := readErrorBytes("upstream rejection")
		res := RelayWithResult(t.Context(), httptest.NewRecorder(), &errorReader{err: original}, Config{})
		require.Equal(t, original, res.Err)
		require.Equal(t, original, res.ReadErr)
		require.False(t, res.ReadMasked)
	})
	for _, tc := range []struct {
		name string
		end  error
		want []string
	}{
		{"split lines EOF", io.EOF, []string{"a\nb", "tail"}},
		{"split lines error", cause, []string{"a\nb"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tail := &errorReader{data: "ta: b\n\ndata: tail", err: tc.end}
			src := io.MultiReader(strings.NewReader("data: a\nda"), tail)
			var got []string
			w := httptest.NewRecorder()
			res := RelayWithResult(t.Context(), w, src, Config{OnEvent: func(e Event) {
				got = append(got, string(e.Data))
			}})
			require.Equal(t, 1, tail.reads)
			require.Equal(t, tc.want, got)
			require.False(t, res.ReadMasked)
			if tc.end == io.EOF {
				require.NoError(t, res.Err)
				require.Nil(t, res.ReadErr)
				require.Equal(t, "data: a\ndata: b\n\ndata: tail", w.Body.String())
			} else {
				require.ErrorIs(t, res.Err, cause)
				require.ErrorIs(t, res.ReadErr, cause)
				require.Equal(t, "data: a\ndata: b\n\n", w.Body.String())
			}
		})
	}
}

type readErrorBytes []byte

func (e readErrorBytes) Error() string { return string(e) }

func TestRelayWriterErrorPropagates(t *testing.T) {
	wr := &errorWriter{}
	err := Relay(context.Background(), wr, strings.NewReader("data: x\n\n"), Config{})
	require.Error(t, err)
}

type errorWriter struct{}

func (w *errorWriter) Header() http.Header         { return http.Header{} }
func (w *errorWriter) Write(p []byte) (int, error) { return 0, errors.New("client gone") }
func (w *errorWriter) WriteHeader(int)             {}

// failAfterFirstWriteWriter 首次 Write 成功、其后失败：构造「首帧即时 flush 成功后，
// 末次 drain flush 失败」的收尾路径。
type failAfterFirstWriteWriter struct {
	err   error
	calls int
}

func (w *failAfterFirstWriteWriter) Header() http.Header { return http.Header{} }
func (w *failAfterFirstWriteWriter) WriteHeader(int)     {}
func (w *failAfterFirstWriteWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls > 1 {
		return 0, w.err
	}
	return len(p), nil
}

// TestRelayFinalDrainErrorPropagates §3.8 解耦：Config{} 无 Cancel、首帧成功、
// EOF 残帧入缓冲、末次 drain 失败 → Relay 返回非 nil（drain 错不丢弃、不依赖
// 是否自取消）。
func TestRelayFinalDrainErrorPropagates(t *testing.T) {
	werr := errors.New("drain boom")
	wr := &failAfterFirstWriteWriter{err: werr}
	err := Relay(context.Background(), wr, strings.NewReader("data: a\n\ndata: b"), Config{})
	require.ErrorIs(t, err, werr, "末次 drain 失败必须传播（即便 Config{} 无 Cancel）")
	require.Equal(t, 2, wr.calls, "首帧写成功 + 末次 drain 写失败")
}

func TestRelayContextCancelStops(t *testing.T) {
	rec := httptest.NewRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 已取消
	rd := &blockingReader{ch: make(chan struct{})}
	errCh := make(chan error, 1)
	go func() { errCh <- Relay(ctx, rec, rd, Config{}) }()
	select {
	case err := <-errCh:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("ctx cancel 未停止 relay")
	}
}

type blockingReader struct{ ch chan struct{} }

func (r *blockingReader) Read(p []byte) (int, error) { <-r.ch; return 0, io.EOF }

// ctxBlockingReader 阻塞直到 ctx 结束或 release 关闭（readBuf.fill 只在本层
// Read 入口查 ctx，无法中断已阻塞的下层 Read——模拟"上游停滞"必须由本层
// 感知 ctx 取消）。
type ctxBlockingReader struct {
	ctx context.Context
	ch  chan struct{}
	// entered 非空时 Read 入口非阻塞投递一次（测试等它再取消的确定性屏障）。
	entered chan struct{}
}

func (r *ctxBlockingReader) Read(p []byte) (int, error) {
	if r.entered != nil {
		select {
		case r.entered <- struct{}{}:
		default:
		}
	}
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	case <-r.ch:
		return 0, io.EOF
	}
}

// TestRelayTimeoutClassifiesAsDeadlineExceeded 回归：子 ctx 超时
// （UpstreamStreamTimeout）必须分类为 context.DeadlineExceeded 而非被折叠
// 成 context.Canceled——调用方据此区分"客户端断开"与"上游停滞超时"
// （5 个 caller 的 r.Context().Err() 补丁已删，靠 normalize 的三类可区分）。
func TestRelayTimeoutClassifiesAsDeadlineExceeded(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	rd := &ctxBlockingReader{ctx: ctx, ch: make(chan struct{})}
	err := Relay(ctx, httptest.NewRecorder(), rd, Config{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, context.Canceled, "超时不得折叠为 Canceled（否则被记成 200+ErrAbort）")
}

// TestRelayCancelClassifiesAsCanceled 对称断言：父 ctx 取消（客户端
// 断开）必须分类为 context.Canceled——与超时区分开（errors.Is 断言）。
func TestRelayCancelClassifiesAsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{}, 1)
	rd := &ctxBlockingReader{ctx: ctx, ch: make(chan struct{}), entered: entered}
	errCh := make(chan error, 1)
	go func() { errCh <- Relay(ctx, httptest.NewRecorder(), rd, Config{}) }()
	select {
	case <-entered: // 确定性屏障：Relay 已进入 Read 阻塞后再取消（读侧取消路径）
	case <-time.After(5 * time.Second):
		require.FailNow(t, "relay 未进入 Read")
	}
	cancel()
	select {
	case err := <-errCh:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("取消未停止 relay")
	}
}

// deadClientWriter 模拟半开客户端（进程死亡、无 FIN/RST 收包）：Write 永久
// 阻塞，直到 SetWriteDeadline 被调用（ctx 取消联动）才失败返回——"取消 =
// 写失败 = 正常退出"的唯一路径。实现退化（deadline 无独立 watcher，永不被
// 设置）时 Write 永不返回 → Relay 挂死 → 测试超时失败（兜底抓住联动失效类
// 缺陷：阻塞写持 r.mu、无 ctx 感知）。
type deadClientWriter struct {
	entered    chan struct{} // Write 已进入阻塞（测试等它再取消）
	deadlineCh chan struct{} // SetWriteDeadline 已调用 → 放行 Write
	once       sync.Once
}

func (w *deadClientWriter) Header() http.Header { return http.Header{} }
func (w *deadClientWriter) WriteHeader(int)     {}

func (w *deadClientWriter) Write(p []byte) (int, error) {
	select {
	case w.entered <- struct{}{}:
	default:
	}
	<-w.deadlineCh
	return 0, errors.New("simulated write deadline: client not reading")
}

func (w *deadClientWriter) SetWriteDeadline(time.Time) error {
	w.once.Do(func() { close(w.deadlineCh) })
	return nil
}

// TestRelayCancelUnblocksDeadClientWrite 回归：半开客户端（写阻塞）
// → ctx 取消后必须写失败退出且无 goroutine 泄漏（run + watcher 全汇合——
// Relay 返回即已汇合普通 watcher 和全部内部 goroutine）。
func TestRelayCancelUnblocksDeadClientWrite(t *testing.T) {
	wr := &deadClientWriter{entered: make(chan struct{}, 1), deadlineCh: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	src := &stagedReader{chunks: [][]byte{[]byte("data: x\n\n")}, block: make(chan struct{})}
	errCh := make(chan error, 1)
	go func() { errCh <- Relay(ctx, wr, src, Config{}) }()
	select {
	case <-wr.entered:
	case <-time.After(time.Second):
		t.Fatal("首事件 flush 未进入底层写阻塞（测试前置失败）")
	}
	cancel()
	select {
	case err := <-errCh:
		require.Error(t, err, "取消后阻塞写必须以写错误失败退出")
	case <-time.After(2 * time.Second):
		t.Fatal("取消后写阻塞未解除：relay 未退出（deadline 联动失效——双 goroutine 泄漏）")
	}
	close(src.block)
}

// TestRelayTerminalFrameWriteProtectedByDeadlineWatcher 回归：Config.Terminal
// 注入的流末协议终止帧在 deadline watcher 停止**之前**写出——半开客户端
// （写阻塞）时取消必须解阻 Relay 退出；若补帧写在 watcher 停止之后，阻塞写
// 永久挂起（泄漏 goroutine）。空源 → 唯一写出即终止帧，隔离该路径。
func TestRelayTerminalFrameWriteProtectedByDeadlineWatcher(t *testing.T) {
	wr := &deadClientWriter{entered: make(chan struct{}, 1), deadlineCh: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- Relay(ctx, wr, strings.NewReader(""),
			Config{Terminal: func() []byte { return []byte("data: [DONE]\n\n") }})
	}()
	select {
	case <-wr.entered:
	case <-time.After(time.Second):
		t.Fatal("流末终止帧未进入底层写（测试前置失败：Terminal 未被调用或未写出）")
	}
	cancel()
	select {
	case err := <-errCh:
		require.Error(t, err, "取消后阻塞的终止帧写必须以写错误失败退出")
	case <-time.After(2 * time.Second):
		t.Fatal("终止帧阻塞写未受 watcher 解阻：Relay 未退出（补帧写在 watcher 停止之后）")
	}
}

// plainWriter 只实现 http.ResponseWriter 的 Header/Write/WriteHeader，
// 刻意不提供 Flush 方法，用于覆盖 dst 无 Flusher 的路径。
type plainWriter struct{ buf bytes.Buffer }

func (w *plainWriter) Header() http.Header         { return http.Header{} }
func (w *plainWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *plainWriter) WriteHeader(int)             {}

func TestRelayFirstWriteAuthority(t *testing.T) {
	for _, mode := range []string{"shared", "relay", "owner", "live"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			owner, stop := context.WithCancel(t.Context())
			defer stop()
			frame := "data: first\n\n"
			if mode == "shared" {
				owner = ctx
			} else if mode == "owner" {
				frame = "data: " + strings.Repeat("x", 4096) + "\n\n" // direct write
			}
			w := &safeWriter{}
			out := NewOutput(w, 0, OutputOptions{Ctx: owner})
			defer out.Release()
			result := RelayWithResult(ctx, w, strings.NewReader(frame), Config{Output: out, ProcessFrame: func(e Event, _ FrameState) ([]byte, FrameAction, error) {
				switch mode {
				case "shared", "relay":
					cancel()
				case "owner":
					stop()
				}
				return e.Raw, Write, nil
			}})
			if mode == "live" {
				require.NoError(t, result.Err)
				require.Equal(t, frame, w.String())
				require.Equal(t, DeliveryBusiness, out.State().Delivery)
				return
			}
			require.ErrorIs(t, result.Err, context.Canceled)
			require.Zero(t, w.WriteCalls())
			err := out.DrainFlush()
			require.Zero(t, w.WriteCalls(), "removing the watcher must not revive buffered bytes")
			if err != nil {
				require.ErrorIs(t, err, context.Canceled)
			}
			require.Empty(t, w.String())
			require.Equal(t, OutputState{FrameRefused: true}, out.State())
		})
	}
}

// A read suffix is consumed only after all complete frames in that read. A
// callback error instead rejects its own frame, not the preceding accepted tail.
func TestRelayThroughBufferedTail(t *testing.T) {
	const end, tail, bad = "data: end\n\n", "data: tail\n\n", "data: bad\n\n"
	refused := errors.New("refused")
	for _, tc := range []struct {
		name, suffix, want string
		primary, read      error
	}{
		{"read", "", end + tail, io.ErrUnexpectedEOF, io.ErrUnexpectedEOF},
		{"callback", bad, end + tail, refused, nil},
		{"write", "", end, io.ErrClosedPipe, io.ErrUnexpectedEOF},
		{"cancel", bad, end, context.Canceled, nil},
		{"before_through", "", end, io.ErrUnexpectedEOF, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := &segmentWriter{cut: -1}
			if tc.name == "write" {
				w.cut = len(end)
			}
			src := relayReadFunc(func(p []byte) (int, error) {
				return copy(p, end+tail+tc.suffix), io.ErrUnexpectedEOF
			})
			cfg := Config{ProcessFrame: func(e Event, _ FrameState) ([]byte, FrameAction, error) {
				switch string(e.Data) {
				case "end":
					if tc.name != "before_through" {
						return e.Raw, WriteThrough, nil
					}
				case "bad":
					if tc.name == "cancel" {
						cancel()
					}
					return e.Raw, Write, refused
				}
				return e.Raw, Write, nil
			}, Terminal: func() []byte { t.Fatal("no synthetic terminal on error"); return nil }}
			result := RelayWithResult(ctx, w, src, cfg)
			require.Equal(t, tc.name != "before_through", result.Through)
			require.ErrorIs(t, result.ReadErr, tc.read)
			require.Equal(t, tc.name == "write", result.ReadMasked)
			require.ErrorIs(t, result.Err, tc.primary)
			require.Equal(t, tc.want, w.String())
			if tc.name == "cancel" {
				require.Equal(t, 1, w.WriteCalls())
			}
			if tc.name == "write" {
				err, masked := RelayWithReadCause(ctx, &segmentWriter{cut: len(end)}, src, cfg)
				require.ErrorIs(t, err, io.ErrClosedPipe)
				require.ErrorIs(t, masked, io.ErrUnexpectedEOF)
			}
		})
	}
}

func TestRelayThroughExternalLifetime(t *testing.T) {
	const pre, end = "data: pre\n\n", "data: end\n\n"
	for _, mode := range []string{"output_cancel", "relay_cancel", "cancel_after_return", "owner_after_return", "plain"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			owner, stop := context.WithCancel(t.Context())
			defer stop()
			w := httptest.NewRecorder() // No SetWriteDeadline: cancellation still revokes the batch.
			out := NewOutput(w, time.Hour, OutputOptions{Ctx: owner})
			defer out.Release()
			canceled := mode == "output_cancel" || mode == "relay_cancel"
			if canceled {
				require.NoError(t, out.Commit()) // a supplemental error would be eligible absent cancellation
			}
			cfg := Config{Output: out}
			if mode != "plain" {
				cfg.ProcessFrame = func(e Event, _ FrameState) ([]byte, FrameAction, error) {
					if string(e.Data) == "pre" {
						return e.Raw, Hold, nil
					}
					switch mode {
					case "output_cancel":
						stop()
					case "relay_cancel":
						cancel()
					}
					return e.Raw, WriteThrough, nil
				}
			}
			result := RelayWithResult(ctx, w, strings.NewReader(pre+end), cfg)
			if canceled {
				require.ErrorIs(t, result.Err, context.Canceled)
				require.Empty(t, w.Body.String(), "neither canceled context may start the batch")
				require.NoError(t, out.WriteError([]byte("late")))
				require.Empty(t, w.Body.String(), "a canceled batch must not allow a supplemental write")
				require.False(t, result.Through)
				require.False(t, out.WriteFailed())
				return
			}
			require.NoError(t, result.Err)
			require.Equal(t, mode != "plain", result.Through)
			// The relay signal is retired; only the caller's signal still applies.
			want := pre + end
			if mode == "owner_after_return" {
				stop()
			} else {
				cancel()
				want += "trailer"
			}
			require.NoError(t, out.WriteError([]byte("trailer")))
			require.Equal(t, want, w.Body.String())
		})
	}
}

func TestRelayNoFlusherStillWrites(t *testing.T) {
	wr := &plainWriter{} // 无 Flusher：flush 路径跳过 fl.Flush，但字节仍完整写出
	require.NoError(t, relayStream(wr, "data: x\n\n", Config{}))
	require.Equal(t, "data: x\n\n", wr.buf.String())
}

func TestRelayConcurrentStreams(t *testing.T) {
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			rec := httptest.NewRecorder()
			require.NoError(t, relayStream(rec, "data: x\n\ndata: y\n\n", Config{FlushBytes: 1024}))
		})
	}
	wg.Wait()
}

// TestRelayDrainFlushCoalescesFrames 钉住 flush-on-drain 契约：同一读批的
// 多帧在缓冲耗尽时合并为至多 2 次 flush（首帧即时 flush + drain flush），
// 而非逐帧 flush；已无任何定时 flush 来源（timer 机制整体删除）。
func TestRelayDrainFlushCoalescesFrames(t *testing.T) {
	var sb strings.Builder
	const frames = 64
	for range frames {
		sb.WriteString("data: {\"i\":1}\n\n")
	}
	rec := &flusherRecorder{ResponseRecorder: httptest.NewRecorder()}
	require.NoError(t, relayStream(rec, sb.String(), Config{}))
	require.Equal(t, sb.String(), rec.Body.String())
	require.LessOrEqual(t, rec.flushed.Load(), int32(2), "batch must coalesce to <=2 flushes")
	require.GreaterOrEqual(t, rec.flushed.Load(), int32(1), "bytes must be flushed")
}

// TestRelayPooledFrameBufferDoesNotLeak 帧缓冲池化后的隔离 pin：前一条流的
// 长帧不得残留在后继短流的输出里（Reset + 池复用正确性）。
func TestRelayPooledFrameBufferDoesNotLeak(t *testing.T) {
	long := "data: " + strings.Repeat("x", 3000) + "\n\n"
	rec1 := httptest.NewRecorder()
	require.NoError(t, relayStream(rec1, long, Config{}))
	require.Equal(t, long, rec1.Body.String())

	short := "data: s\n\n"
	rec2 := httptest.NewRecorder()
	require.NoError(t, relayStream(rec2, short, Config{}))
	require.Equal(t, short, rec2.Body.String(), "pooled frame buffer must be reset per stream")
}

// flushSpy 记录「已真实下行（flush 过）的字节数」：每次 Flush 快照当前写入长度。
// 用于判定「完整帧是否在 relay 阻塞之前就可见」，与仅统计 flush 次数不同。
type flushSpy struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	flushed int
}

func (w *flushSpy) Header() http.Header { return http.Header{} }
func (w *flushSpy) WriteHeader(int)     {}
func (w *flushSpy) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(b)
}
func (w *flushSpy) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushed = w.buf.Len()
}
func (w *flushSpy) visible() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flushed
}
func (w *flushSpy) body() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// TestRelayFlushesCompletedFramesBeforeBlockingOnPartialTail 钉住 flush-on-drain
// 的阻塞预判据：同一读批 = 完整帧 + 尾部残缺行时，完整帧必须在 relay 因等残行
// 余下字节而阻塞之前下行。旧判据只看「读缓冲为空」，这种形状下完整帧会滞留在
// Output 写缓冲里，直到上游下一次写入才一起下行——滞后时长恰等于上游静默时长
// （实测：上游 2s 后才补上残行余下字节 ⇒ 前端 2s 后才看到早已完整的那一帧）。
func TestRelayFlushesCompletedFramesBeforeBlockingOnPartialTail(t *testing.T) {
	pr, pw := io.Pipe()
	spy := &flushSpy{}
	errCh := make(chan error, 1)
	go func() { errCh <- Relay(context.Background(), spy, pr, Config{}) }()

	preamble := "data: {\"pre\":1}\n\n"
	frameA := "data: {\"a\":1}\n\n"
	partial := "data: {\"b\":1}" // 残缺：结尾空行尚未产生
	_, err := pw.Write([]byte(preamble + frameA + partial))
	require.NoError(t, err)

	want := len(preamble) + len(frameA)
	require.Eventually(t, func() bool { return spy.visible() >= want }, time.Second, 5*time.Millisecond,
		"完整帧必须在阻塞等尾部残缺行之前下行")

	_, err = pw.Write([]byte("\n\n"))
	require.NoError(t, err)
	require.NoError(t, pw.Close())
	require.NoError(t, <-errCh)
	require.Equal(t, preamble+frameA+partial+"\n\n", spy.body())
}

// TestRelayLineTooLongIsRejected 钉住单行上界：超过 Config.MaxLineBytes 的
// 无换行累计字节按读错误返回（ErrLineTooLong），不得把读缓冲一路翻倍到 OOM。
func TestRelayLineTooLongIsRejected(t *testing.T) {
	src := "data: " + strings.Repeat("x", 4096) + "\n\n"
	rec := httptest.NewRecorder()
	err := Relay(context.Background(), rec, strings.NewReader(src), Config{MaxLineBytes: 1024})
	require.ErrorIs(t, err, ErrLineTooLong)
	require.Empty(t, rec.Body.String(), "上界触发在写出之前——不得有半帧下行")
}

// TestRelayLineUnderLimitPasses 同上但恰好不越界：上界是「单行累计字节」的
// 硬限制，正常大帧（数 KB 的 response.completed）不受影响。
func TestRelayLineUnderLimitPasses(t *testing.T) {
	long := strings.Repeat("y", 6000)
	src := "data: " + long + "\n\n"
	rec := httptest.NewRecorder()
	var got []Event
	require.NoError(t, Relay(context.Background(), rec, strings.NewReader(src), Config{
		MaxLineBytes: 8192,
		OnEvent:      func(e Event) { got = append(got, e) },
	}))
	require.Len(t, got, 1)
	require.Equal(t, long, string(got[0].Data))
	require.Equal(t, src, rec.Body.String())
}
