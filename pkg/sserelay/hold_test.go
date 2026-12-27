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
	"testing"

	"github.com/stretchr/testify/require"
)

// holdPrelude 测试用前导帧判据：data 以 "pre" 开头（前导帧）或 data 为空（注释帧 /
// event:-only 帧）⇒ 暂存；"cnt" 帧 ⇒ 释放。语义判据由调用方闭包提供（本层不解析
// Responses 语义），与两条 Responses 车道的 `!sawContent && !terminalSeen` 同构。
func holdPrelude(ev Event) bool {
	return len(ev.Data) == 0 || bytes.HasPrefix(ev.Data, []byte("pre"))
}

// gateReader 读边界闸门：首次 Read 时通知测试并阻塞，测试放行后返回 EOF ⇒ 外层
// io.MultiReader 切到下一段（tail）。relay 在 fill（即本 Read）之前必然先
// DrainFlush，所以闸门打开时前一批帧已全部处理完（暂存/心跳/写出都已发生）——
// 这是不靠 sleep/墙钟的中途观察点。
type gateReader struct {
	gate    chan struct{}
	release chan struct{}
	fired   bool
}

func (g *gateReader) Read([]byte) (int, error) {
	if !g.fired {
		g.fired = true
		close(g.gate)
		<-g.release
	}
	return 0, io.EOF
}

// holdResult 一次中继结束后的客户端可见字节与交付态快照（Release 之前取）。
type holdResult struct {
	body      string
	committed bool
	business  bool
}

// holdRun 用给定上游脚本跑一次 hold 中继并返回终态。
func holdRun(t *testing.T, src string, cfg Config) holdResult {
	t.Helper()
	rec := httptest.NewRecorder()
	out := NewOutput(rec, 0, OutputOptions{}) // Interval=0：只保留显式心跳，无定时器
	defer out.Release()
	cfg.Output = out
	require.NoError(t, Relay(context.Background(), rec, strings.NewReader(src), cfg))
	return holdResult{body: rec.Body.String(), committed: out.Committed(), business: out.BusinessFrameSent()}
}

// holdRunGated 在 prelude 处理完之后、tail 回放之前插入闸门：probe 观察中途状态
// （此时客户端可见字节应只含网关心跳），放行后回放 tail 至干净 EOF。
func holdRunGated(t *testing.T, prelude, tail string, cfg Config, probe func(body string, out *Output)) holdResult {
	t.Helper()
	rec := httptest.NewRecorder()
	out := NewOutput(rec, 0, OutputOptions{})
	defer out.Release()
	cfg.Output = out
	gate := &gateReader{gate: make(chan struct{}), release: make(chan struct{})}
	src := io.MultiReader(strings.NewReader(prelude), gate, strings.NewReader(tail))
	errCh := make(chan error, 1)
	go func() { errCh <- Relay(context.Background(), rec, src, cfg) }()
	<-gate.gate // happens-before：prelude 的帧已全部处理（读缓冲边界同步 drain）
	if probe != nil {
		probe(rec.Body.String(), out)
	}
	close(gate.release)
	require.NoError(t, <-errCh)
	return holdResult{body: rec.Body.String(), committed: out.Committed(), business: out.BusinessFrameSent()}
}

// TestRelayHoldPrelude pin 前导帧暂存契约（spec sse-predelivery-failover §4 / A1）：
// 前导帧不下行、首非前导帧按序释放、注释帧转网关心跳、Mapper 后字节 copy 复制、
// 超限降级、错误/干净 EOF 丢弃。
func TestRelayHoldPrelude(t *testing.T) {
	// 帧序：暂存期客户端零字节、零业务帧（不置 BusinessFrameSent）；首非前导帧
	// 到达时先按到达顺序释放暂存、再写当前帧。
	t.Run("前导帧不下行_首非前导帧按序释放", func(t *testing.T) {
		var calls int
		res := holdRunGated(t,
			"data: pre-aa\n\ndata: pre-bb\n\n", "data: cnt-xx\n\ndata: cnt-yy\n\n",
			Config{HoldPrelude: func(ev Event) bool { calls++; return holdPrelude(ev) }},
			func(body string, out *Output) {
				require.Empty(t, body, "前导帧暂存期间客户端零字节")
				require.False(t, out.Committed(), "暂存帧不写出 ⇒ 未提交")
				require.False(t, out.BusinessFrameSent(), "暂存帧不写出 ⇒ 不置 BusinessFrameSent")
			})
		require.Equal(t, 3, calls, "两帧前导 + 触发释放的当前帧各一次；释放后（cnt-yy）不再调用判据")
		require.Equal(t, "data: pre-aa\n\ndata: pre-bb\n\ndata: cnt-xx\n\ndata: cnt-yy\n\n", res.body,
			"首个非前导帧到达：先按序释放暂存，再写当前帧；此后逐帧直写")
		require.True(t, res.committed)
		require.True(t, res.business)
	})

	// Mapper 复用同一缓冲（生产形态）：暂存必须 copy 出该缓冲，否则释放时三帧
	// 全部变成最后一次 Mapper 的字节。
	t.Run("Mapper后字节复制暂存_不被后续帧覆写", func(t *testing.T) {
		var buf []byte // 复用缓冲：每帧覆写同一数组（等长输出 ⇒ 恒复用，不扩容）
		mapper := func(ev Event) ([]byte, bool) {
			buf = append(buf[:0], "MAPPED:"...)
			buf = append(buf, ev.Data...)
			buf = append(buf, '\n', '\n')
			return buf, false
		}
		res := holdRunGated(t,
			"data: pre-aa\n\ndata: pre-bb\n\n", "data: cnt-xx\n\n",
			Config{HoldPrelude: holdPrelude, Mapper: mapper},
			func(body string, out *Output) {
				require.Empty(t, body, "暂存的是 Mapper 之后字节：未释放前零下行")
			})
		require.Equal(t, "MAPPED:pre-aa\n\nMAPPED:pre-bb\n\nMAPPED:cnt-xx\n\n", res.body,
			"暂存必须 copy 出复用缓冲：否则释放时前两帧会被第三帧的 Mapper 输出覆写")
	})

	// 纯注释帧（不含 data 且不含 event）在暂存期改写为网关心跳：不暂存、不原样
	// 转发、不计业务，但置 Committed（Interval=0 也能看到 `: keepalive`）。
	t.Run("注释帧转网关心跳_不计业务", func(t *testing.T) {
		res := holdRunGated(t,
			"data: pre-aa\n\n: upstream-keepalive\n\n", "data: cnt-xx\n\n",
			Config{HoldPrelude: holdPrelude},
			func(body string, out *Output) {
				require.Equal(t, ": keepalive\n", body, "注释帧改写为网关心跳（上游注释原文不转发）")
				require.True(t, out.Committed(), "心跳置 Committed")
				require.False(t, out.BusinessFrameSent(), "心跳不计业务 ⇒ 不置 BusinessFrameSent")
			})
		require.Equal(t, ": keepalive\ndata: pre-aa\n\ndata: cnt-xx\n\n", res.body,
			"释放的暂存帧跟在已下发的心跳之后（FIFO 不被重排）")
		require.True(t, res.business)
	})

	// 负向（spec §12 N5-3）：`event: foo`（无 data）**不**被吞成心跳——仍按前导帧
	// 暂存/丢弃。判据必须用 len（切片跨帧复用），nil 判断会把它误判成注释帧。
	t.Run("event_only帧不吞成心跳", func(t *testing.T) {
		res := holdRunGated(t,
			"event: foo\n\n", "data: cnt-xx\n\n",
			Config{HoldPrelude: holdPrelude},
			func(body string, out *Output) {
				require.Empty(t, body, "event:-only 帧按前导帧暂存，不得转成网关心跳")
				require.False(t, out.Committed(), "无心跳 ⇒ 未提交")
			})
		require.Equal(t, "event: foo\n\ndata: cnt-xx\n\n", res.body, "释放后按原字节写出 event:-only 帧")
	})

	// Mapper drop 帧（out == nil）：既不暂存也不写出，也不调用判据（不占暂存预算）。
	t.Run("drop帧不暂存不写出", func(t *testing.T) {
		var calls int
		res := holdRun(t, "data: pre-aa\n\ndata: cnt-xx\n\n", Config{
			HoldPrelude: func(ev Event) bool { calls++; return holdPrelude(ev) },
			Mapper: func(ev Event) ([]byte, bool) {
				if bytes.HasPrefix(ev.Data, []byte("pre")) {
					return nil, true
				}
				return ev.Raw, false
			},
		})
		require.Equal(t, 1, calls, "drop 帧不得到达 emit：不调判据、不占暂存预算")
		require.Equal(t, "data: cnt-xx\n\n", res.body, "drop 帧不得写出字节")
		require.True(t, res.business)
	})

	// 超限（帧数）：已暂存帧按序写出、当前帧随后直写，之后永久停用暂存（判据不再
	// 被调用）——既无界增长不可能，也不重复下发前导帧。
	t.Run("超限帧数_按序释放并永久停用", func(t *testing.T) {
		var calls int
		var sb strings.Builder
		for i := range holdMaxFrames + 2 {
			fmt.Fprintf(&sb, "data: pre-%02d\n\n", i)
		}
		sb.WriteString("data: cnt-xx\n\n")
		res := holdRun(t, sb.String(), Config{
			HoldPrelude: func(ev Event) bool { calls++; return holdPrelude(ev) },
		})
		require.Equal(t, holdMaxFrames+1, calls, "超限即永久停用：此后判据不再被调用")
		require.Equal(t, sb.String(), res.body, "超限时按序写出暂存并降级为逐帧直写：不重复、不丢失")
		require.True(t, res.business)
	})

	// 超限（字节）：单帧即越过 holdMaxBytes ⇒ 直接写出 + 永久停用。
	t.Run("超限字节_按序释放并永久停用", func(t *testing.T) {
		var calls int
		src := "data: pre" + strings.Repeat("x", holdMaxBytes) + "\n\n" +
			"data: pre-zz\n\ndata: cnt-xx\n\n"
		res := holdRun(t, src, Config{
			HoldPrelude: func(ev Event) bool { calls++; return holdPrelude(ev) },
		})
		require.Equal(t, 1, calls, "首帧越字节上限 ⇒ 直接写出并停用，后续帧不再调用判据")
		require.Equal(t, src, res.body)
		require.True(t, res.business)
	})

	// 错误路径：暂存丢弃，客户端零数据字节（也不提交）。
	t.Run("错误路径丢弃暂存_客户端零数据帧", func(t *testing.T) {
		rec := httptest.NewRecorder()
		out := NewOutput(rec, 0, OutputOptions{})
		defer out.Release()
		src := io.MultiReader(strings.NewReader("data: pre-aa\n\ndata: pre-bb\n\n"),
			&errorReader{err: errors.New("boom")})
		err := Relay(context.Background(), rec, src, Config{Output: out, HoldPrelude: holdPrelude})
		require.Error(t, err)
		require.Empty(t, rec.Body.String(), "错误路径丢弃暂存：不得把前导帧写成业务帧")
		require.False(t, out.Committed(), "零字节下行 ⇒ 未提交")
		require.False(t, out.BusinessFrameSent())
	})

	// 干净 EOF 无触发帧：relay 正常返回且**不 flush 暂存**（spec R2-C1：EOF 处
	// flush 会把零交付失败写成业务帧）。末帧不带结尾空行，同走 EOF 残帧路径。
	t.Run("干净EOF无触发帧_暂存丢弃", func(t *testing.T) {
		rec := httptest.NewRecorder()
		out := NewOutput(rec, 0, OutputOptions{})
		defer out.Release()
		require.NoError(t, Relay(context.Background(), rec,
			strings.NewReader("data: pre-aa\n\ndata: pre-bb"),
			Config{Output: out, HoldPrelude: holdPrelude}))
		require.Empty(t, rec.Body.String(), "干净 EOF 无 false 帧 ⇒ 暂存丢弃，客户端零数据帧")
		require.False(t, out.Committed())
		require.False(t, out.BusinessFrameSent())
	})
}

func TestRelayHoldReuse(t *testing.T) {
	// 同一个 owner 依次经历写失败（仍有后缀）、丢弃、成功释放，不能依赖池命中。
	h := hold{on: true}
	broken := &failAfterFirstWriteWriter{err: io.ErrClosedPipe}
	failed := NewOutput(broken, 0, OutputOptions{FlushBytes: 1})
	defer failed.Release()
	for _, s := range []string{"first", "failed", "suffix"} {
		require.NoError(t, h.stage(failed, []byte(s)))
	}
	require.ErrorIs(t, h.release(failed), io.ErrClosedPipe)
	require.Equal(t, 2, broken.calls)

	sink := &safeWriter{}
	out := NewOutput(sink, 0, OutputOptions{FlushBytes: 1})
	defer out.Release()
	require.NoError(t, h.release(out)) // 失败的后缀不能再写出
	h.on = true
	require.NoError(t, h.stage(out, []byte("discard")))
	h.reset()

	h.on = true
	mapped := []byte("abc")
	require.NoError(t, h.stage(out, mapped))
	mapped[0] = 'x'
	require.NoError(t, h.stage(out, mapped[:1]))
	mapped[0] = 'y'
	require.False(t, out.Committed())
	require.NoError(t, h.release(out))
	require.NoError(t, h.release(out))
	require.Equal(t, "abcx", sink.String())
	require.Equal(t, 2, sink.WriteCalls(), "保留逐帧写边界")

	stageAndReset := func() {
		h.on = true
		for range 2 {
			if err := h.stage(out, mapped); err != nil {
				t.Fatal(err)
			}
		}
		h.reset()
	}
	stageAndReset()
	require.Zero(t, testing.AllocsPerRun(100, stageAndReset))
}

func TestRelayHoldRetention(t *testing.T) {
	// 第一条流留下两槽；第二条流只扩大首槽，容量上限仍须计入未用的尾槽。
	h := hold{on: true}
	frame := make([]byte, 40<<10)
	for range 2 {
		require.NoError(t, h.stage(nil, frame[:32<<10]))
	}
	h.reset()
	h.on = true
	require.NoError(t, h.stage(nil, frame))
	h.reset()
	var retained int
	for _, slot := range h.slots {
		retained += cap(slot)
	}
	require.LessOrEqual(t, retained, 64<<10)
}

func TestRelayHoldLimits(t *testing.T) {
	for _, tc := range []struct {
		name        string
		count, size int
	}{
		{"frames", 64, 1},
		{"bytes", 2, 128 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &safeWriter{}
			out := NewOutput(sink, 0, OutputOptions{FlushBytes: 1})
			defer out.Release()
			h := hold{on: true}
			frame := bytes.Repeat([]byte("x"), tc.size)
			for range tc.count {
				require.NoError(t, h.stage(out, frame))
			}
			require.True(t, h.on)
			require.False(t, out.Committed())
			require.NoError(t, h.stage(out, []byte("!")))
			require.False(t, h.on)
			require.NoError(t, h.release(out))
			require.Equal(t, strings.Repeat("x", tc.count*tc.size)+"!", sink.String())
			require.Equal(t, tc.count+1, sink.WriteCalls())
		})
	}
}

// holdSink 零分配 sink：只计数、不保留字节；不实现 http.Flusher，故 flush 探测
// 走 FlushWriter 的 ErrNotSupported 分支（不产生分配）。
type holdSink struct{ n int }

func (w *holdSink) Header() http.Header         { return http.Header{} }
func (w *holdSink) WriteHeader(int)             {}
func (w *holdSink) Write(p []byte) (int, error) { w.n += len(p); return len(p), nil }

// TestRelayHoldOffZeroAllocs hold 关闭（Config.HoldPrelude == nil，默认）时写出
// 热路径零额外分配（spec E2）：relay.emit 的暂存分支只多一次布尔判定。门禁直接
// 测生产函数 emit（flushFrame 的写出段），不另造替身。
func TestRelayHoldOffZeroAllocs(t *testing.T) {
	sink := &holdSink{}
	out := NewOutput(sink, 0, OutputOptions{})
	defer out.Release()
	r := &relay{out: out, hold: &hold{}} // 与 Relay 对 nil 回调的构造一致
	frame := []byte("data: {\"type\":\"response.created\"}\n\n")
	ev := Event{Raw: frame, Data: []byte(`{"type":"response.created"}`)}
	var err error
	allocs := testing.AllocsPerRun(100, func() {
		err = r.emit(ev, frame)
	})
	require.NoError(t, err)
	require.NotZero(t, sink.n, "门禁必须命中真实写出路径")
	require.Zero(t, allocs, "hold 关闭时热路径必须零分配（仅一次布尔判定）")
}
