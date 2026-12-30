// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package sserelay 提供原始字节级 SSE relay：从 io.Reader 增量读取 SSE 帧，
// 经 Mapper 变换、OnEvent 采样，或由 ProcessFrame 统一处理，再写入下行 owner
// Output（原样转发/自适应批量 Flush/静默保活）。读缓冲留 relay，写缓冲下沉 Output。
package sserelay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// Event 是一次 SSE 事件的旁路视图。
// Raw/Event/Data 均指向 relay 内部复用的缓冲，仅在当前回调期间有效；
// 消费方不得跨帧保留这些切片（下一帧会复用同一批缓冲）。
type Event struct {
	Raw   []byte // 原始帧（含结尾空行；干净 EOF 的 Residual 保留原样）
	Event []byte // event: 字段值；data-only 帧为空
	Data  []byte // 合并后的 data: payload（多行以 \n 连接）
}

// typeAnchorPrefix `{"type":"` 帧首顶层锚定（data-only 帧的 data 载荷恒为该
// 形态开头——resp/messages 事件机器生成；type 值恒为无转义 ASCII——值区间
// 直接字节切片）。锚定后嵌套 `"type":"` 先出现的帧不误判（锚定要求帧首形态）。
// 与 internal/billing/image_usage.go eventTypePrefix 同款先例（包内自足常量，
// 避免跨包耦合）。
const typeAnchorPrefix = `{"type":"`

// InferEventName 从 data-only 帧的 data 载荷推断事件名（顶层 "type" 字符串
// 值）：帧首 `{"type":"` 锚定命中 → 值区间直接切片返回（零分配——OnEvent
// 每帧调用；解码器/反序列化对字符串结果必物化分配，字节直取；照
// internal/billing/image_usage.go eventTypeIs 先例；值内 \ 转义跳过并以裸
// 字节返回——类型值恒无转义 ASCII，等价比较语义）。锚定不匹配（非首键/
// 冒号后空白/前导空白/type 非字符串/null/畸形帧）→ 回退 json.Unmarshal 全量
// 解码（兼容——行为与旧 EventName 推断一致）。无 type / type 为空串 / 非
// JSON → nil。返回切片：锚定路径指向输入字节（仅调用期间有效——调用方不得
// 跨帧保留）；回退路径为本次分配。
func InferEventName(data []byte) []byte {
	if bytes.HasPrefix(data, []byte(typeAnchorPrefix)) {
		i := len(typeAnchorPrefix)
		for ; i < len(data) && data[i] != '"'; i++ {
			if data[i] == '\\' {
				i++ // 跳过转义目标（\" 等——值恒无转义，防御性）
			}
		}
		if i > len(typeAnchorPrefix) && i < len(data) {
			return data[len(typeAnchorPrefix):i]
		}
		return nil
	}
	var t struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &t) != nil || t.Type == "" {
		return nil
	}
	return []byte(t.Type)
}

// EventName 返回帧的有效事件名：event: 字段值优先；缺名（data-only）帧从
// data 的 JSON "type" 字段推断（InferEventName——resp/messages 流帧的 type
// 与事件名同值，非规范上游缺 event: 行时可用）。仍无 → 空。仅缺名帧
// 触发推断，具名帧零开销（OnEvent 每帧调用）。返回切片生命周期同 Event
// （具名帧与锚定命中推断值均指向复用缓冲，仅回调内有效；锚定未命中回退
// 全量解码的推断值为本次分配）。
func (e Event) EventName() []byte {
	if len(e.Event) > 0 {
		return e.Event
	}
	return InferEventName(e.Data)
}

// OnEvent 是**写出前**采样 seam：在帧经 Mapper 变换之后、写入 Output 写缓冲
// 之前调用；**被 Mapper drop 的帧也触发**（保真"completed 已到但下行写失败
// 时应保留的用量"）。不得阻塞 relay，不得修改待写出的字节。回调参数 Event
// 的各切片仅在回调内有效（见 Event 注释），不得跨帧保留。存在 Mapper 时
// OnEvent 始终见原始帧（转换不使用量提取失真）。
//
// 顺序：组帧 → BeforeEvent → 载荷检查 → Mapper → OnEvent → 写出。
// Mapper drop 的帧仍触发 OnEvent。配置 ProcessFrame 时由它取代 Mapper 和 OnEvent。
type OnEvent func(Event)

// FrameAction 表示当前帧的互斥处置，不代表字节已经下行。
type FrameAction uint8

const (
	Drop         FrameAction = iota // 无输出
	Hold                            // 可展示前导；已公开时可批量写出
	Defer                           // 须等待业务才能释放的前导
	Publish                         // 前导批次立即刷新
	Write                           // 普通业务
	WriteThrough                    // 业务，本帧须确认刷新
)

// PreludePhase describes ordering, not how many bytes reached the writer.
type PreludePhase uint8

const (
	Holding   PreludePhase = iota // progress can still be discarded
	Published                     // progress was flushed; subsequent frames still need a decision
	Streaming                     // business has begun; no more staging
)

// FrameState is a snapshot before processing this frame. Residual identifies
// the last unterminated event at clean EOF. Pending prevents early publication.
type FrameState struct {
	Phase                      PreludePhase
	Pending, Residual, Comment bool
	frames                     uint8
	bytes                      int
}

// FitsPrelude includes the mapped frame in both limits. A full slot set or
// an oversized frame cannot authorize disclosure of a pending prefix.
func (s FrameState) FitsPrelude(n int) bool {
	return FitsPrelude(int(s.frames), s.bytes, n)
}

// FitsPrelude reports whether one more mapped frame of n bytes fits after
// the supplied prefix, even when some of it is no longer in the relay's hold.
func FitsPrelude(frames, used, n int) bool {
	return frames >= 0 && frames < holdMaxFrames && used >= 0 && n >= 0 && n <= holdMaxBytes-used
}

type Config struct {
	FlushBytes int // 缓冲达到该值立即 flush；0 时默认 4096
	// BeforeEvent 在载荷检查和 Mapper 前只读查看原帧（含 EOF 残帧）。返回错误
	// 即停止，不观察或写出该帧、不释放暂存、不调 Terminal。不得保留 Event 内的切片。
	BeforeEvent func(Event) error
	// ProcessFrame 非 nil 时取代 Mapper 和 OnEvent，由调用方一次完成判定、
	// 映射与采样（含 Drop 帧）。原样转发返回 e.Raw, Write；缓冲生命周期同 Mapper。
	// err 非 nil 立即停止，不暂存或写出本帧，也不调 Terminal。
	ProcessFrame func(Event, FrameState) (frame []byte, action FrameAction, err error)
	// OnEvent 写出前采样回调。
	OnEvent OnEvent
	// Mapper 可选的逐帧转换器（协议转换）：nil = 原样转发（热路径零开销，
	// 单帧一次 nil 判定）。非 nil 时每帧先经 Mapper 变换再写出；OnEvent 仍见
	// 原始帧（用量提取不因转换失真）。drop=true → 帧丢弃不写出（OnEvent 仍
	// 触发）。映射帧字节生命周期仅限本帧：Mapper 返回后 relay 立即写出，调用
	// 方可复用缓冲。
	Mapper func(Event) (frame []byte, drop bool)
	// Terminal 可选：正常 EOF（读循环无错误结束）时调用一次，返回的帧（非空）
	// 在末次 drain 之后、deadline watcher 停止之前写出并 drain——用于 mapper
	// 无法自产的协议终止帧（如 converted 源 [DONE] 无 completed 时补发的目标
	// 终止帧）。放在此收尾生命周期内，阻塞写仍受取消/超时写 deadline 解阻保护。
	// 错误路径不调用；写失败以错误返回（与末次 drain 同语义）。不新增采样回调。
	Terminal func() []byte
	// Output 由调用方构造的统一下行 owner（五路 + images）。nil 时 Relay 自建
	// 一个包装 dst 的 Output（用 Interval/Cancel），结束后自行 Release。
	Output *Output
	// Interval 保活间隔（仅在 Output==nil 自建时生效）；<=0 关闭通用定时保活。
	Interval time.Duration
	// Cancel 实际上游请求 ctx 的 cancel（仅在 Output==nil 自建时生效；调用方
	// 自建 Output 时应经 OutputOptions.Cancel 注入）。
	Cancel context.CancelFunc
	// MaxLineBytes 单行（无换行结尾的累计字节）硬上界；<=0 时取
	// DefaultMaxLineBytes（64 MiB）。超限以 ErrLineTooLong 结束本流——目的是
	// 给「畸形/恶意上游发一条永不换行的行」一个上界（否则读缓冲会一直翻倍到
	// OOM），不是给正常帧留的余量：真实 SSE 帧在几十字节量级，最大的
	// response.completed（含整段 output）也在数 MB。
	MaxLineBytes int
	// FailOnErrorPayload 打开「流内错误载荷 = 本流失败」判定（默认 false = 原样
	// 转发，行为与旧版逐字一致）。打开后每个组好的帧在 ProcessFrame 或
	// Mapper/OnEvent **之前**过一遍 AsPayloadError：命中 ⇒ 不调上述回调、不写出，
	// Relay 以 *PayloadError 返回（spec-inband-error-truth §3-2）。
	//
	// 默认 false 是因为语义面按调用点逐个开关：转换子车道（protoconv 协议收尾
	// 依赖该帧产出 closeOpenBlocks + event: error）与 images 车道（error 对象可能
	// 表示"某张图失败"）本轮明确不接（§6-6 / §6-9）。
	FailOnErrorPayload bool
	// OnLargeErrorPayload observes data skipped by the message parse cap on a
	// FailOnErrorPayload hit. The bytes are valid only during the callback.
	// It does not change PayloadError or trigger Mapper or OnEvent.
	OnLargeErrorPayload func(data []byte)
}

type relay struct {
	ctx          context.Context
	out          *Output // 统一下行 owner（写缓冲/保活/提交态）
	rb           *readBuf
	frame        *bytes.Buffer // 当前帧原始字节（池化复用；归属 relayBufio）
	cfg          Config
	hold         *hold // 前导帧暂存（归属 relayBufio）
	result       RelayResult
	maskedRead   error // 旧投影：被 ctx 或心跳遮蔽的读路径错误（含本地保护）
	unmaskedRead bool  // normalize 原样返回，汇合心跳后仍可能被写错遮蔽
}

const (
	holdMaxFrames = 64
	holdMaxBytes  = 256 << 10
)

// ErrPreludeLimit is a local stop: the queued prefix cannot be published safely.
var ErrPreludeLimit = errors.New("sserelay: pending prelude limit exceeded")

// Only slots[:frames] belong to the current prefix. The relay owns their
// copies; neither an event nor a mapper's scratch buffer survives its callback.
type hold struct {
	FrameState
	slots    [][]byte
	capBytes int // includes unused slots from previous streams
}

func (h *hold) reset() {
	h.FrameState = FrameState{}
	if h.capBytes > 64<<10 {
		clear(h.slots)
		h.capBytes = 0
	}
}

// stage is called only after the mapped bytes pass FitsPrelude.
func (h *hold) stage(out []byte) {
	if int(h.frames) == len(h.slots) {
		h.slots = append(h.slots, nil)
	}
	buf := h.slots[h.frames]
	h.slots[h.frames] = append(buf[:0], out...)
	h.capBytes += cap(h.slots[h.frames]) - cap(buf)
	h.frames++
	h.bytes += len(out)
}

// readBuf 是 relay 的读侧缓冲：自有字节缓冲 + 显式 fill，把「切出一行」与
// 「从上游读」彻底分开。bufio.ReadSlice 把两者合在一次调用里（取不到行就自己
// fill），于是调用方只能「预测」这一次调用会不会阻塞——「完整帧 + 尾部半截行」
// 这种形状下预测就会失准，已完成的帧被压到上游下一次写入才下发。分开之后
// 「即将阻塞」变成事实：flush 之后紧接着就是 fill 里的那次 Read，不需要检查
// 缓冲内容、也不需要任何记账。
//
// 不变量：buf[r:w] 是未消费字节；nl 是下次搜索换行的起点（>= r），只前进不
// 后退，同一次 fill 的结果内每个字节最多被扫一次。fill 会把残留字节搬到区首
// 并可按需扩容，所以**行切片只在下次 fill 之前有效**（各消费点都在同一轮内用
// 完：frame.Write 复制、splitField 的返回值当轮 append 复制、OnEvent 见
// Event 注释）。
type readBuf struct {
	buf    []byte
	r      int
	w      int
	nl     int
	srcErr error // 只存 src.Read 的返回值；必须先处理同批字节
	src    io.Reader
	max    int // 单行上界（Config.MaxLineBytes 生效值）
	empty  int // 连续 (0, nil) 读次数（防退化 reader 自旋）
}

const readBufInit = 4096

// DefaultMaxLineBytes 单行默认上界（64 MiB）。见 Config.MaxLineBytes。
const DefaultMaxLineBytes = 64 << 20

// ErrLineTooLong 单行超过 Config.MaxLineBytes：上游字节流不含换行且累计超过
// 上界（畸形帧或恶意输入）。Relay 以读错误返回，调用方按上游读失败处理。
var ErrLineTooLong = errors.New("sserelay: single line too long")

func newReadBuf() readBuf {
	return readBuf{buf: make([]byte, readBufInit)}
}

// prepare 装配本流的单行上界，并把池内带来的过大缓冲收回上界之内（池缓冲
// 可能来自另一个配置：测试用小上界、生产用 64 MiB）。
func (b *readBuf) prepare(maxBytes int) {
	b.max = maxBytes
	// 只在上界比池内缓冲还小时才收缩（测试用小上界）；上界更大时保留容量，
	// 否则每条流都要从 4 KiB 重新长到工作集大小，白付几次扩容拷贝。
	if len(b.buf) > maxBytes {
		b.buf = make([]byte, min(readBufInit, maxBytes))
	}
}

// reset 清空状态并保容量（src 由 Relay 装配）。
func (b *readBuf) reset() {
	b.r, b.w, b.nl = 0, 0, 0
	b.srcErr = nil
	b.empty = 0
}

// next 切出下一行（含行尾 '\n'）。缓冲内没有完整行 → (nil, false)：调用方此
// 时应先 flush 已写入的完整帧，再 fill——那正是「即将阻塞等上游」的时刻。
func (b *readBuf) next() ([]byte, bool) {
	if b.nl < b.r {
		b.nl = b.r
	}
	if b.nl >= b.w {
		return nil, false
	}
	if i := bytes.IndexByte(b.buf[b.nl:b.w], '\n'); i >= 0 {
		end := b.nl + i + 1
		line := b.buf[b.r:end]
		b.r, b.nl = end, end
		return line, true
	}
	b.nl = b.w // [nl:w) 已确认无换行，下轮只扫新增字节
	return nil, false
}

// fill 把残留字节搬到区首，再从 src 读一次（可能阻塞等上游）。
// 本地保护直接返回；上游错误留在 srcErr，消费完同批数据后才生效。
func (b *readBuf) fill(ctx context.Context) error {
	if len(b.buf) == 0 { // 池内被丢弃过超大缓冲
		b.buf = make([]byte, min(readBufInit, b.max))
	}
	if b.r > 0 {
		b.w = copy(b.buf, b.buf[b.r:b.w])
		b.nl -= b.r
		if b.nl < 0 {
			b.nl = 0
		}
		b.r = 0
	}
	if b.w == len(b.buf) {
		// 整块缓冲都没有换行：需要扩容拼出完整行（不再有 ErrBufferFull 续片
		// 语义，超长 data 行天然全量可见）。扩容封顶在 max——越过即判上界，
		// 不允许畸形长行把内存一路抬上去。
		if len(b.buf) >= b.max {
			// 带上生效上界：运维看到这条日志就知道是「上游发了不换行的长行」，
			// 以及当前边界是多少，不必回头读代码。
			return fmt.Errorf("%w (%d bytes)", ErrLineTooLong, b.max)
		}
		next := len(b.buf) * 2
		if next > b.max {
			next = b.max
		}
		nb := make([]byte, next)
		copy(nb, b.buf[:b.w])
		b.buf = nb
	}
	if err := checkCancel(ctx); err != nil {
		return err
	}
	n, err := b.src.Read(b.buf[b.w:])
	b.w += n
	b.srcErr = err
	if n == 0 && err == nil {
		b.empty++
		if b.empty >= 100 {
			return io.ErrNoProgress // 退化 reader：与 bufio 同类保护，不空转
		}
	} else {
		b.empty = 0
	}
	return nil
}

// rest 返回流结束时无换行结尾的残留字节（末行），并清空读区。
func (b *readBuf) rest() []byte {
	if b.r >= b.w {
		return nil
	}
	rest := b.buf[b.r:b.w]
	b.r, b.nl = b.w, b.w
	return rest
}

// release 解除对 src 与超大缓冲的引用后归还池（读循环已结束，无并发复用）。
func (b *readBuf) release() {
	b.src = nil
	b.reset()
	if cap(b.buf) > 64<<10 {
		b.buf = nil // 单次超长行不把池容量永久抬走
	}
}

// relayBufio 池化的逐流缓冲组：读缓冲 + 帧组装缓冲 + 前导帧暂存（写侧由
// Output 自带写 bufio）。
//
// 流结束解除对 src 的引用后归还。Output 的 watcher 不持有此读缓冲。
type relayBufio struct {
	rb    readBuf
	frame bytes.Buffer
	hold  hold
}

var relayBufioPool = sync.Pool{
	New: func() any {
		return &relayBufio{rb: newReadBuf()}
	},
}

// Relay 把 src 的 SSE 流逐帧处理并转发到下行 owner。流结束 = EOF / 处理失败 /
// 读错误 / ctx 取消。cfg.Output 非 nil 时使用调用方构造的 Output（不 Release）；
// nil 时自建一个（用 cfg.Interval/Cancel）并在结束时 Release。
func Relay(ctx context.Context, dst http.ResponseWriter, src io.Reader, cfg Config) error {
	result, _ := relayWithResult(ctx, dst, src, cfg)
	return result.Err
}

// RelayWithReadCause 保留旧投影：第二值仅为被 ctx 或失败心跳遮蔽的读路径错误，
// 包括行长、无进展等本地保护；需要直接读因时使用 RelayWithResult。
func RelayWithReadCause(ctx context.Context, dst http.ResponseWriter, src io.Reader, cfg Config) (error, error) {
	result, masked := relayWithResult(ctx, dst, src, cfg)
	return result.Err, masked
}

// RelayResult 的 Err 与 Relay 返回值相同。ReadErr 只记录实际消费的 src.Read
// 非 EOF 错误，即便被遮蔽；处理同批数据时提早退出，不认领尚未消费的后缀错误。
type RelayResult struct {
	Err, ReadErr       error
	ReadMasked         bool // a consumed source error was displaced, even by an equal-valued error
	Through            bool // a WriteThrough actually flushed, even if a later event failed
	PreludeLimit       bool // only the local pending queue, not a reader or callback error
	PayloadIntercepted bool // FailOnErrorPayload actually stopped a frame
}

// RelayWithResult 与 Relay 共用同一次中继，另返回直接读因。
func RelayWithResult(ctx context.Context, dst http.ResponseWriter, src io.Reader, cfg Config) RelayResult {
	result, _ := relayWithResult(ctx, dst, src, cfg)
	return result
}

func relayWithResult(ctx context.Context, dst http.ResponseWriter, src io.Reader, cfg Config) (RelayResult, error) {
	out := cfg.Output
	if out != nil && out.writeTimeout > 0 {
		// Output owns the only watcher. A different cancellation signal
		// could leave a blocked write waiting for the entire write budget.
		if out.ctx == nil || ctx == nil || ctx.Done() == nil || ctx.Done() != out.ctx.Done() {
			return RelayResult{Err: errors.New("sserelay: WriteTimeout requires the same non-nil Done channel for Output and Relay")}, nil
		}
	}
	if cfg.FlushBytes <= 0 {
		cfg.FlushBytes = 4096
	}
	if cfg.MaxLineBytes <= 0 {
		cfg.MaxLineBytes = DefaultMaxLineBytes
	}
	rb := relayBufioPool.Get().(*relayBufio)
	rb.rb.prepare(cfg.MaxLineBytes)
	rb.rb.reset()
	rb.rb.src = src
	rb.frame.Reset()

	if out == nil {
		out = NewOutput(dst, cfg.Interval, OutputOptions{Ctx: ctx, Cancel: cfg.Cancel, FlushBytes: cfg.FlushBytes})
		defer out.Release()
	}

	r := &relay{
		ctx: ctx, cfg: cfg,
		out: out, rb: &rb.rb, frame: &rb.frame,
		hold: &rb.hold,
	}
	// Start before taking mu: a timed heartbeat may already be stuck in Write.
	// A managed owner has already started the same watcher at checkout.
	var borrow context.Context
	if out.writeTimeout <= 0 {
		out.startDeadlineWatcher(ctx)
		if cfg.Output != nil {
			if done := ctx.Done(); done != nil && (out.ctx == nil || done != out.ctx.Done()) {
				borrow = ctx // the watcher can revoke writes independently of OutputOptions.Ctx
			}
		}
	}

	err := r.run(borrow)
	// EOF, rejection and transport failures never release a still-held prefix.
	r.hold.reset()
	// 读循环退出后**不得先停 deadline watcher**：在途心跳可能阻塞在下行 Write
	// 上（bw.Flush 持 out.mu、无 ctx 感知），需 watcher 仍存活——取消/超时时它
	// 设立即过期写 deadline 才能解除阻塞、完成 StopTimer 汇合；否则汇合可永久
	// 阻塞、后续 drain 失保护。watcher 活到心跳汇合与最终写全部完成。
	out.StopTimer()
	// 错误时只保留已通过 WriteThrough 后接受的完整尾帧，不能因错误与尾帧
	// 同批到达而丢失。DrainFlush 仍受写权保护，不会释放暂存或重试失败写。
	var writeErr error
	if err == nil || r.result.Through {
		writeErr = out.drainFlush(nil, err == nil && cfg.Terminal != nil)
	}
	// 正常 EOF 的协议终止帧（调用方注入）：在 deadline watcher 仍存活时写出，
	// 使阻塞写同样受取消/超时解阻；外置 Output 的补写继续由同一 watcher 保护。
	if err == nil && writeErr == nil && cfg.Terminal != nil {
		if frame := cfg.Terminal(); len(frame) > 0 {
			if _, writeErr = out.WriteFrame(frame); writeErr == nil {
				writeErr = out.DrainFlush()
			}
		}
	}
	// 保存的 I/O 错优先返回（§3.8 自取消路径不折叠为 context.Canceled；正常结束
	// 但出现写/心跳失败而当前无其他错误时同样返回）。「I/O 错传播」与「是否自
	// 取消」解耦。
	state := out.endRelay()
	if le := state.IOErr; le != nil && (err == nil || state.SelfCanceled) {
		writeErr = le
	}
	if writeErr != nil {
		r.result.ReadMasked = r.result.ReadErr != nil
		if r.unmaskedRead {
			r.maskedRead = err
		}
		err = writeErr
	}
	// 归还池（先解除对 src 的引用，防池内残留大对象引用链）；帧缓冲
	// Reset 保容量复用，但单次超长帧（>64KB，如大 base64 图）不把池容量
	// 永久抬走——超限直接弃用该切片，池内重建小缓冲。
	rb.rb.release()
	rb.frame.Reset()
	if rb.frame.Cap() > 64<<10 {
		rb.frame = bytes.Buffer{}
	}
	relayBufioPool.Put(rb)
	r.result.Err = err
	return r.result, r.maskedRead
}

func (r *relay) run(borrow context.Context) error {
	rb := r.rb
	frame := r.frame // 池化帧缓冲（每流 Reset 复用，免每次 bytes.Buffer 增长分配）

	var (
		data  []byte // 当前帧 data payload（合并）
		event []byte // 当前帧 event 字段
	)
	flushFrame := func(residual bool) error {
		raw := Event{Raw: frame.Bytes(), Event: event, Data: data}
		if r.cfg.BeforeEvent != nil {
			if err := r.cfg.BeforeEvent(raw); err != nil {
				return err
			}
		}
		// 失败出口（spec-inband-error-truth §3-2，Mapper 之前）：
		// 上游在流内声明失败 ⇒ 本流失败。命中即返回：该帧不写出（未提交时由
		// pipeline 写真实状态码；已提交时既有 writeClientStreamError 补 SSE
		// error）、不走 Mapper、不触发 OnEvent。此处**不** frame.Reset()——
		// 错误路径的残余字节由 Relay 归还池时统一丢弃（既有语义）。
		if r.cfg.FailOnErrorPayload {
			if pe := AsPayloadError(raw); pe != nil {
				r.result.PayloadIntercepted = true
				if len(raw.Data) > payloadParseMax && r.cfg.OnLargeErrorPayload != nil {
					r.cfg.OnLargeErrorPayload(raw.Data)
				}
				return pe
			}
		}
		out, action := raw.Raw, Write
		if r.cfg.ProcessFrame != nil {
			state := r.hold.FrameState
			state.Residual, state.Comment = residual, holdComment(raw)
			var err error
			out, action, err = r.cfg.ProcessFrame(raw, state)
			if err != nil {
				return err
			}
		} else {
			if r.cfg.Mapper != nil {
				var drop bool
				out, drop = r.cfg.Mapper(raw)
				if drop {
					action = Drop
				}
			}
			// 写出前采样：无论是否 drop 都触发（Mapper 之后、写缓冲之前）。
			if r.cfg.OnEvent != nil {
				r.cfg.OnEvent(raw)
			}
		}
		if err := r.emit(raw, out, action); err != nil {
			return err
		}
		frame.Reset()
		data = data[:0]
		event = event[:0]
		return nil
	}
	for {
		// 切一行（不碰 socket）。切不出来 ⟹ 缓冲内已无完整行，而下一句就是从
		// 上游读——「即将阻塞等上游」在这里是事实而非预测，所以无条件先把已
		// 写入 Output 的完整帧 flush 出去（flush-on-drain）：同一读批的多帧仍
		// 合并为一次写系统调用，而「完整帧 + 尾部半截行」也不会再把已完整的帧
		// 压到上游下一次写入（滞后 = 上游静默时长，见
		// TestRelayFlushesCompletedFramesBeforeBlockingOnPartialTail）。
		line, ok := rb.next()
		if !ok {
			if rb.srcErr != nil {
				if rb.srcErr != io.EOF {
					// 同批完整行已处理完，才消费 Read 的错误；错误路径丢弃残帧。
					r.result.ReadErr = rb.srcErr
					return r.normalize(rb.srcErr)
				}
				// 正常 EOF。中途截断（末行无 \n 结尾）按 WHATWG 视同空行派发
				// ——否则末帧不进 OnEvent → usage 提取落空 → cost=0 落账。
				if rest := rb.rest(); len(rest) > 0 {
					frame.Write(rest)
					field, value := splitField(rest)
					switch string(field) {
					case "event":
						event = append(event[:0], value...)
					case "data":
						if len(data) > 0 {
							data = append(data, '\n')
						}
						data = append(data, value...)
					}
				}
				if frame.Len() > 0 {
					// 残帧前先停定时器，防心跳与残帧竞争；写错误必须传播。
					if err := r.out.stopTimer(true); err != nil {
						return err
					}
					if err := flushFrame(true); err != nil {
						return err
					}
				}
				return nil
			}
			if err := r.out.drainFlush(borrow, false); err != nil {
				return err
			}
			borrow = nil
			if err := rb.fill(r.ctx); err != nil {
				return r.normalize(err)
			}
			continue
		}
		frame.Write(line)
		switch {
		case len(line) == 2 && line[0] == '\r' && line[1] == '\n':
			// 空行（CRLF）= 帧结束
			if err := flushFrame(false); err != nil {
				return err
			}
		case len(line) == 1 && line[0] == '\n':
			// 空行（LF）= 帧结束
			if err := flushFrame(false); err != nil {
				return err
			}
		default:
			// 字段提取（注释行 splitField 返回 nil，不进 data）
			field, value := splitField(line)
			switch string(field) {
			case "event":
				event = append(event[:0], value...)
			case "data":
				if len(data) > 0 {
					data = append(data, '\n')
				}
				data = append(data, value...)
			}
		}
		if err := checkCancel(r.ctx); err != nil {
			return err
		}
	}
}

// holdComment 判定「纯注释帧」：不含 data 且不含 event 字段。暂存期内这类帧不
// 暂存、也不原样转发，改为网关心跳（`Output.Heartbeat()`）。判据**唯一在这一处**：
// `event:`-only 帧（len(Event) > 0）不算注释、仍按帧动作决定；`id:`/
// `retry:`-only 等退化帧按本字面判据算注释（Responses 上游不产这类帧）。
// 切片跨帧复用（Event.Data/Event.Event 可能指向上帧缓冲），必须用 len 而非
// nil 判断。
func holdComment(ev Event) bool {
	return len(ev.Data) == 0 && len(ev.Event) == 0
}

// emit is the sole ordering point. Publishing does not turn later progress
// into business, and no progress action can bypass an earlier Defer.
func (r *relay) emit(raw Event, frame []byte, action FrameAction) error {
	if action == Drop || len(frame) == 0 {
		return nil
	}
	h := r.hold
	switch action {
	case Write:
		if h.Phase != Streaming {
			if h.frames != 0 {
				break // release the staged prefix in the same batch
			}
			h.Phase = Streaming
		}
		_, err := r.out.WriteFrame(frame)
		return err
	case WriteThrough:
		// Even with no prefix this frame needs its own flush receipt.
	case Hold, Defer, Publish:
		if h.Phase == Streaming {
			return errors.New("sserelay: prelude after business")
		}
		if holdComment(raw) {
			return r.out.Heartbeat()
		}
		if action == Hold && h.Phase == Published && !h.Pending {
			_, err := r.out.writeBatch(nil, frame, Hold)
			return err
		}
		h.Pending = h.Pending || action == Defer
		if !h.FitsPrelude(len(frame)) {
			if h.Pending {
				r.result.PreludeLimit = true
				h.reset()
				return ErrPreludeLimit
			}
			action = Publish // safe overflow: borrow the triggering frame synchronously
		} else if h.Pending || action == Hold {
			h.stage(frame)
			return nil
		}
	default:
		return errors.New("sserelay: invalid frame action")
	}
	flushed, err := r.out.writeBatch(h.slots[:h.frames], frame, action)
	h.reset()
	if err != nil {
		return err
	}
	if action == Publish {
		if flushed {
			h.Phase = Published
		}
	} else {
		h.Phase = Streaming
		if action == WriteThrough && flushed {
			r.result.Through = true
		}
	}
	return nil
}

// splitField 解析 "name: value" 行；无冒号或注释行返回 ("", nil)。
func splitField(line []byte) ([]byte, []byte) {
	before, after, ok := bytes.Cut(line, []byte{':'})
	if !ok {
		return nil, nil
	}
	name := before
	if len(name) == 0 || name[0] == ':' { // 注释行
		return nil, nil
	}
	val := after
	if len(val) > 0 && val[0] == ' ' {
		val = val[1:]
	}
	// 去掉行尾 \n / \r\n
	for len(val) > 0 && (val[len(val)-1] == '\n' || val[len(val)-1] == '\r') {
		val = val[:len(val)-1]
	}
	return name, val
}

// normalize 错误分类：父 ctx 取消 → context.Canceled；子 ctx 超时
// （UpstreamStreamTimeout）→ context.DeadlineExceeded（r.ctx.Err() 原样返回，
// 不再折叠成 Canceled）；上游读错误原样透传。三类可区分——调用方无需再
// "查 r.Context().Err()" 补丁，标准 errors.Is(err, context.Canceled) 即可
// 判定客户端断开。
func (r *relay) normalize(err error) error {
	if err == context.Canceled {
		return context.Canceled
	}
	if cause := r.ctx.Err(); cause != nil {
		// The legacy API keeps identical context sentinels unmasked. Never
		// compare a source error with a second opaque dynamic error.
		if err == context.DeadlineExceeded && cause == context.DeadlineExceeded {
			return err
		}
		r.maskedRead = err
		r.result.ReadMasked = r.result.ReadErr != nil
		return cause
	}
	r.unmaskedRead = true
	return err
}

func checkCancel(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err() // 取消/超时分类同 normalize（不折叠）
	default:
		return nil
	}
}
