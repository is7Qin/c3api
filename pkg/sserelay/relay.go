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
	Raw   []byte // 完整原始帧（含结尾空行）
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

type Config struct {
	FlushBytes int // 缓冲达到该值立即 flush；0 时默认 4096
	// BeforeEvent 在载荷检查和 Mapper 前只读查看原帧（含 EOF 残帧）。返回错误
	// 即停止，不观察或写出该帧、不释放暂存、不调 Terminal。不得保留 Event 内的切片。
	BeforeEvent func(Event) error
	// ProcessFrame 非 nil 时取代 Mapper 和 OnEvent，由调用方一次完成判定、
	// 映射与采样（含 drop 帧）。原样转发返回 e.Raw；drop 和缓冲生命周期同 Mapper。
	// err 非 nil 立即停止，不暂存或写出本帧，也不调 Terminal。
	ProcessFrame func(Event) (frame []byte, drop bool, err error)
	// OnEvent 写出前采样回调。
	OnEvent OnEvent
	// Mapper 可选的逐帧转换器（协议转换）：nil = 原样转发（热路径零开销，
	// 单帧一次 nil 判定）。非 nil 时每帧先经 Mapper 变换再写出；OnEvent 仍见
	// 原始帧（用量提取不因转换失真）。drop=true → 帧丢弃不写出（OnEvent 仍
	// 触发）。映射帧字节生命周期仅限本帧：Mapper 返回后 relay 立即写出，调用
	// 方可复用缓冲。
	Mapper func(Event) (frame []byte, drop bool)
	// HoldPrelude 可选的前导帧暂存判据（spec sse-predelivery-failover §4）：
	// 返回 true ⇒ 本帧**暂存**不写出；首个返回 false 的帧到达时**先按到达顺序
	// 释放暂存、再写当前帧**，本流此后直接转发（不再调用本回调）。nil = 关闭
	// （原行为逐字不变；热路径只多一次布尔判定、零额外分配）。
	//
	// 调用点在 OnEvent 或 ProcessFrame 之后、写缓冲之前；参数始终为原始 Event。
	// 暂存映射后的字节并复制出池化/复用缓冲（返回切片生命周期仅本帧）。
	// drop 或 nil 帧不暂存、不写出、也不调用本回调。
	//
	// 纯注释帧（不含 data 且不含 event 字段，判据见 holdComment）即使判据为 true
	// 也不暂存、不原样转发，改为调用 Output.Heartbeat()：只置 Committed、不计业务
	// 字节（不置 BusinessFrameSent）、不受 Interval<=0 限制。`event:`-only 帧不按
	// 注释处理，仍按本判据暂存。
	//
	// 释放时机**仅**首个 false 帧：读错误 / 取消 / 写失败 / 干净 EOF（无 false 帧）
	// 一律**丢弃**暂存、不写出（零语义交付的失败不得变成业务帧）。上限
	// holdMaxFrames / holdMaxBytes 超限即按序写出并**永久停用**暂存（降级为逐帧
	// 转发，不无界增长、不重复下发前导帧）。
	HoldPrelude func(Event) bool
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
	ctx        context.Context
	out        *Output // 统一下行 owner（写缓冲/保活/提交态）
	rb         *readBuf
	frame      *bytes.Buffer // 当前帧原始字节（池化复用；归属 relayBufio）
	cfg        Config
	hold       *hold // 前导帧暂存（归属 relayBufio；on=false 时热路径只多一次判定）
	readErr    error // consumed non-EOF error from src.Read
	maskedRead error // legacy projection, including displaced local read guards
	directRead bool  // a heartbeat can still mask this error in the legacy projection
}

// holdMaxFrames / holdMaxBytes 前导帧暂存的硬上限（spec sse-predelivery-failover
// §4/§5.5）。超限 = 按到达顺序写出已暂存帧 + 永久停用暂存（降级为逐帧直写）：
// 既不无界增长内存，也不重复下发前导帧；代价是放弃本流的换号资格。
const (
	holdMaxFrames = 64
	holdMaxBytes  = 256 << 10
)

// hold 由 relay goroutine 独占。每槽按需复制 Mapper 后的字节，不保留借用切片。
// 槽随 relayBufio 复用，只有 slots[:n] 属于本流，顺序即写出边界。
type hold struct {
	on       bool // 首个非前导帧或超限后永久关闭
	slots    [][]byte
	n        int
	bytes    int // 本流已暂存字节数（holdMaxBytes 判据）
	capBytes int // 所有槽的总容量，含本流未用的尾槽
}

// reset 丢弃全部暂存（错误 / 取消 / 写失败 / 干净 EOF 无触发帧，以及流结束收尾）。
func (h *hold) reset() {
	h.on, h.n, h.bytes = false, 0, 0
	if h.capBytes > 64<<10 {
		clear(h.slots)
		h.capBytes = 0
	}
}

// release 按到达顺序逐帧写出，写失败时剩余暂存同样不得再写出。
func (h *hold) release(o *Output) error {
	defer h.reset()
	for _, f := range h.slots[:h.n] {
		if _, err := o.WriteFrame(f[:len(f):len(f)]); err != nil {
			return err
		}
	}
	return nil
}

// stage 复制并暂存本帧（copy 出池化/复用缓冲）。超限 ⇒ 先按序释放暂存、永久停用
// 暂存，再直接写出本帧——降级为原有逐帧转发。
func (h *hold) stage(o *Output, out []byte) error {
	if h.n >= holdMaxFrames || len(out) > holdMaxBytes-h.bytes {
		if err := h.release(o); err != nil {
			return err
		}
		_, err := o.WriteFrame(out)
		return err
	}
	if h.n == len(h.slots) {
		h.slots = append(h.slots, nil)
	}
	buf := h.slots[h.n]
	h.slots[h.n] = append(buf[:0], out...)
	h.capBytes += cap(h.slots[h.n]) - cap(buf)
	h.n++
	h.bytes += len(out)
	return nil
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
	buf   []byte
	r     int
	w     int
	nl    int
	err   error
	src   io.Reader
	max   int // 单行上界（Config.MaxLineBytes 生效值）
	empty int // 连续 (0, nil) 读次数（防退化 reader 自旋）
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
	b.err = nil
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
// 仅当这次 src.Read 自己返回错误时返回 true，区别于本地保护。
func (b *readBuf) fill(ctx context.Context) bool {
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
			b.err = fmt.Errorf("%w (%d bytes)", ErrLineTooLong, b.max)
			return false
		}
		next := len(b.buf) * 2
		if next > b.max {
			next = b.max
		}
		nb := make([]byte, next)
		copy(nb, b.buf[:b.w])
		b.buf = nb
	}
	select {
	case <-ctx.Done():
		b.err = ctx.Err()
		return false
	default:
	}
	n, err := b.src.Read(b.buf[b.w:])
	b.w += n
	b.err = err
	if n == 0 && err == nil {
		b.empty++
		if b.empty >= 100 {
			b.err = io.ErrNoProgress // 退化 reader：与 bufio 同类保护，不空转
		}
	} else {
		b.empty = 0
	}
	return err != nil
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

// release 解除对 src 与超大缓冲的引用后归还池（watcher 已汇合，无并发复用）。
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
// 流结束解除对 src 的引用后归还——watcher goroutine 在 stopWatcher 汇合后才
// 归还，无并发复用。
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
	res, _ := relayWithResult(ctx, dst, src, cfg)
	return res.Err
}

// RelayWithReadCause preserves the legacy second return: a read-path error
// displaced by ctx.Err() or a failed heartbeat, not a direct read error.
// Use RelayWithResult to distinguish source errors from local read guards.
func RelayWithReadCause(ctx context.Context, dst http.ResponseWriter, src io.Reader, cfg Config) (error, error) {
	res, masked := relayWithResult(ctx, dst, src, cfg)
	return res.Err, masked
}

// RelayResult separates Relay's exit error from the original non-EOF error
// consumed from src.Read, even if cancellation or a heartbeat masked it.
// ReadErr is nil if processing stopped before reaching the error after data.
type RelayResult struct {
	Err, ReadErr error
}

// RelayWithResult runs Relay and reports the consumed source error separately.
func RelayWithResult(ctx context.Context, dst http.ResponseWriter, src io.Reader, cfg Config) RelayResult {
	res, _ := relayWithResult(ctx, dst, src, cfg)
	return res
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
	rb.hold.on = cfg.HoldPrelude != nil

	if out == nil {
		out = NewOutput(dst, cfg.Interval, OutputOptions{Ctx: ctx, Cancel: cfg.Cancel, FlushBytes: cfg.FlushBytes})
		defer out.Release()
	}

	r := &relay{
		ctx: ctx, cfg: cfg,
		out: out, rb: &rb.rb, frame: &rb.frame,
		hold: &rb.hold,
	}
	// 有写预算时，唯一 watcher 已由 Output 启动，且要覆盖 Relay 返回后的补写。
	if out.writeTimeout <= 0 {
		out.startDeadlineWatcher(ctx)
	}

	err := r.run()
	// 前导帧暂存**只**由首个非前导帧（flushFrame 内 emit）释放：错误 / 取消 /
	// 写失败 / 干净 EOF 无触发帧一律在此丢弃、绝不写出——EOF 处 flush 会把
	// 零交付失败写成业务帧（既失去换号资格，又让该跳从不可计费变可计费；
	// spec R2-C1）。收尾的 DrainFlush/Terminal 因此不参与暂存排序。
	r.hold.reset()
	// 读循环退出后**不得先停 deadline watcher**：在途心跳可能阻塞在下行 Write
	// 上（bw.Flush 持 out.mu、无 ctx 感知），需 watcher 仍存活——取消/超时时它
	// 设立即过期写 deadline 才能解除阻塞、完成 StopTimer 汇合；否则汇合可永久
	// 阻塞、后续 drain 失保护。watcher 活到心跳汇合与最终写全部完成。
	out.StopTimer()
	// 取消/错误路径不额外 drain（残余业务字节直接丢弃）；正常结束（EOF）且未
	// 写失败时才 flush 残余。末次 drain 的错误**必须传播**（不丢弃、不依赖是否
	// 自取消——即便 Config{} 无 Cancel 也要返回）。
	if err == nil && !out.WriteFailed() {
		if derr := out.DrainFlush(); derr != nil {
			err = derr
		}
	}
	// 正常 EOF 的协议终止帧（调用方注入）：在 deadline watcher 仍存活时写出，
	// 使阻塞写同样受取消/超时解阻（watcher 在 stopWatcher 才停止——见上）。
	if err == nil && cfg.Terminal != nil {
		if frame := cfg.Terminal(); len(frame) > 0 {
			if _, werr := out.WriteFrame(frame); werr != nil {
				err = werr
			} else if derr := out.DrainFlush(); derr != nil {
				err = derr
			}
		}
	}
	// 保存的 I/O 错优先返回（§3.8 自取消路径不折叠为 context.Canceled；正常结束
	// 但出现写/心跳失败而当前无其他错误时同样返回）。「I/O 错传播」与「是否自
	// 取消」解耦。
	if le := out.IOErr(); le != nil && (err == nil || out.SelfCanceled()) {
		if r.directRead {
			r.maskedRead = err
		}
		err = le
	}
	if out.writeTimeout <= 0 {
		out.stopWatcher()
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
	return RelayResult{Err: err, ReadErr: r.readErr}, r.maskedRead
}

func (r *relay) run() error {
	rb := r.rb
	frame := r.frame // 池化帧缓冲（每流 Reset 复用，免每次 bytes.Buffer 增长分配）

	var (
		data  []byte // 当前帧 data payload（合并）
		event []byte // 当前帧 event 字段
	)
	flushFrame := func() error {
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
				if len(raw.Data) > payloadParseMax && r.cfg.OnLargeErrorPayload != nil {
					r.cfg.OnLargeErrorPayload(raw.Data)
				}
				return pe
			}
		}
		out := raw.Raw
		var drop bool
		if r.cfg.ProcessFrame != nil {
			var err error
			out, drop, err = r.cfg.ProcessFrame(raw)
			if err != nil {
				return err
			}
		} else {
			if r.cfg.Mapper != nil {
				out, drop = r.cfg.Mapper(raw)
			}
			// 写出前采样：无论是否 drop 都触发（Mapper 之后、写缓冲之前）。
			if r.cfg.OnEvent != nil {
				r.cfg.OnEvent(raw)
			}
		}
		if !drop && out != nil {
			if err := r.emit(raw, out); err != nil {
				return err
			}
		}
		frame.Reset()
		data = data[:0]
		event = event[:0]
		return nil
	}
	var sourceErr bool
	for {
		// 切一行（不碰 socket）。切不出来 ⟹ 缓冲内已无完整行，而下一句就是从
		// 上游读——「即将阻塞等上游」在这里是事实而非预测，所以无条件先把已
		// 写入 Output 的完整帧 flush 出去（flush-on-drain）：同一读批的多帧仍
		// 合并为一次写系统调用，而「完整帧 + 尾部半截行」也不会再把已完整的帧
		// 压到上游下一次写入（滞后 = 上游静默时长，见
		// TestRelayFlushesCompletedFramesBeforeBlockingOnPartialTail）。
		line, ok := rb.next()
		if !ok {
			if rb.err != nil {
				if rb.err != io.EOF {
					// 读错误/取消：不 flush 残帧（与原语义一致——错误路径残余字节
					// 直接丢弃，不把半帧当完整帧下发）。
					// (n > 0, err) 先消费完整行；若处理提前退出，不能认领后缀错。
					if sourceErr {
						r.readErr = rb.err
					}
					return r.normalize(rb.err)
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
					r.out.StopTimer()
					if err := flushFrame(); err != nil {
						return err
					}
				}
				return nil
			}
			if err := r.out.DrainFlush(); err != nil {
				return err
			}
			sourceErr = rb.fill(r.ctx)
			continue
		}
		frame.Write(line)
		switch {
		case len(line) == 2 && line[0] == '\r' && line[1] == '\n':
			// 空行（CRLF）= 帧结束
			if err := flushFrame(); err != nil {
				return err
			}
		case len(line) == 1 && line[0] == '\n':
			// 空行（LF）= 帧结束
			if err := flushFrame(); err != nil {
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
		if err := r.checkCancel(); err != nil {
			return err
		}
	}
}

// holdComment 判定「纯注释帧」：不含 data 且不含 event 字段。暂存期内这类帧不
// 暂存、也不原样转发，改为网关心跳（`Output.Heartbeat()`）。判据**唯一在这一处**：
// `event:`-only 帧（len(Event) > 0）不算注释、仍按 HoldPrelude 决定；`id:`/
// `retry:`-only 等退化帧按本字面判据算注释（Responses 上游不产这类帧）。
// 切片跨帧复用（Event.Data/Event.Event 可能指向上帧缓冲），必须用 len 而非
// nil 判断。
func holdComment(ev Event) bool {
	return len(ev.Data) == 0 && len(ev.Event) == 0
}

// emit 写出本帧（flushFrame 的写出段）。HoldPrelude 未开启（默认 nil，
// hold.on=false）时直接 WriteFrame：热路径只多一次布尔判定、零额外分配。开启时：
//   - 判据 true + 纯注释帧（holdComment）⇒ 转网关心跳：只置 Committed、不计业务；
//   - 判据 true 其余 ⇒ 复制暂存（上限降级见 hold.stage）；
//   - 判据 false ⇒ 先按到达顺序释放暂存、再写当前帧，本流此后不再暂存（释放后
//     不再调用判据）。
//
// drop 或 nil 帧不会到此处：既不暂存也不写出。
func (r *relay) emit(raw Event, out []byte) error {
	h := r.hold
	if !h.on {
		_, err := r.out.WriteFrame(out)
		return err
	}
	if r.cfg.HoldPrelude(raw) {
		if holdComment(raw) {
			return r.out.Heartbeat()
		}
		return h.stage(r.out, out)
	}
	if err := h.release(r.out); err != nil {
		return err
	}
	_, err := r.out.WriteFrame(out)
	return err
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
		// Canceled 已在上面返回；同为 DeadlineExceeded 时旧接口也不算遮盖。
		if err != context.DeadlineExceeded || cause != context.DeadlineExceeded {
			r.maskedRead = err
		}
		return cause
	}
	r.directRead = true
	return err
}

func (r *relay) checkCancel() error {
	select {
	case <-r.ctx.Done():
		return r.ctx.Err() // 取消/超时分类同 normalize（不折叠）
	default:
		return nil
	}
}
