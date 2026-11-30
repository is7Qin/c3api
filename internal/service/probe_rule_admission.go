// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_admission.go 是探测规则 worker 的两道**进程内**准入（spec §3.0 的
// C1 / C2），以及调度抖动（§3.7）。
//
// 这一对机制不是「并发上限」，它们各自对应一条**独立**的物理约束：
//
//	byteBudget     C2 本进程内存有限 —— 按**字节**计量，不是按请求数
//	accountFlight  C1 上游按**账号**限流 —— 按账号单飞，不是全局互斥
//
// 为什么按字节而不是按槽位：一次窗口 21 的文本探测与一次带图探测的输入内存差
// 四倍（4 MiB vs 16 MiB），用同一个「槽位」计量必然要么浪费要么 OOM。自然并发
// 因此是形状的函数：全文本 512/4=128、全图片 512/16=32。**这两个数是算出来的，
// 不是常量**（见 probe_rule_admission_test.go 的 TestByteBudgetTextVsImage）。
//
// **没有等待位、没有队列、没有槽位。** 两者都非阻塞：抢不到就是 skip（§2.1b）。

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/is7qin/c3api/internal/domain"
)

const (
	// probeByteCap 是本进程允许探测在飞占用的内存上界（512 MiB）。
	//
	// 它是**进程内探测模块的**预算，不是整进程预算：生产实例同时还有代理转发、
	// 日志缓冲、DB 池。512 MiB / 4 MiB = 128 条文本探测在飞，已远超「DB 池 20 条
	// 连接能推得动」的量 ⇒ 文本场景下它几乎总是先成功，只在图片/长 prompt 场景
	// 才成为闸门。这正是它该有的行为：C2 只在内存真贵时才拦。
	probeByteCap int64 = 512 << 20
	// byteCostText 是一次文本 chat/responses 探测的内存上界（4 MiB）。
	//
	// 口径：这是**单次探测请求/响应的内存上界**（含 body 缓冲与 preview），不是
	// prompt 的文本长度。prompt 本身只有几百字节。
	byteCostText int64 = 4 << 20
	// byteCostImage 是带图片输入的一次探测的内存上界（16 MiB）。
	byteCostImage int64 = 16 << 20
)

// byteBudget 是一个**字节计量**的信号量：持有 n 字节直到 release。
type byteBudget struct {
	mu   sync.Mutex
	cap  int64
	used int64
}

// newByteBudget 构造一个上限为 cap 的字节预算。cap <= 0 ⇒ 任何非零请求都失败
// （配置错误，不是运行时错误）。
func newByteBudget(capacity int64) *byteBudget {
	return &byteBudget{cap: capacity}
}

// tryAcquire 非阻塞地预留 n 字节。
//
// 成功返回幂等的 release；失败返回 (nil,false)，调用方转 errProbeSkipBudget。
// n <= 0 或 n > cap ⇒ 恒失败（不可超发）——那是配置错误，不是运行时错误。
//
// release 用 sync.OnceFunc 包裹：**重复调用是安全的 no-op**。
// 为什么必须防：调用方在 defer 里释放，若同一条路径既 defer 又手动调一次
// （重构时极易发生），裸闭包会把 used 减两次 ⇒ used 变负 ⇒「剩余额度」虚增
// ⇒ **静默突破 C2 上界**。这是静默的，没有测试就会一路跑到 OOM。
func (b *byteBudget) tryAcquire(n int64) (release func(), ok bool) {
	if b == nil || n <= 0 || n > b.cap {
		return nil, false
	}
	b.mu.Lock()
	if b.cap-b.used < n {
		b.mu.Unlock()
		// 跳过的本次不记账；被推后的账号下一 tick 再来（§3.8），无饥饿。
		return nil, false
	}
	b.used += n
	b.mu.Unlock()
	return sync.OnceFunc(func() {
		b.mu.Lock()
		b.used -= n
		b.mu.Unlock()
	}), true
}

// usedBytes 是当前占用量（测试与观测用；并发下是瞬时快照）。
func (b *byteBudget) usedBytes() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// accountFlight 保证同一实例内、**同一账号**同一时刻只有一个探测在飞（不论来自
// 哪条规则）。抢不到就跳过本轮（不是错误）——下一个 tick 自然重试。
//
// map 键必须是 accountID：上游按账号限流，同一账号并发没有意义（两发请求打同一
// 账号的 rate limit），而不同账号之间没有理由互斥。键写成 ruleID 会让「同一规则的
// 所有账号串行、不同规则的同账号并发」——两个方向都错。
//
// 跨实例的「同一规则 tick」由 repository.AcquireRuleTickLock 保证；跨实例的
// 「同一账号」**不保证**（spec §3.4「明确的不保证」：两条规则命中同一账号本来就
// 要发两次内容不同的请求，撞车时其中一发吃 429 ⇒ reason != "" ⇒ 不推高降智）。
type accountFlight struct {
	mu   sync.Mutex
	busy map[int64]struct{}
}

// newAccountFlight 构造空的单飞表。
func newAccountFlight() *accountFlight {
	return &accountFlight{busy: make(map[int64]struct{})}
}

// tryAcquire 非阻塞占用该账号；已被占用返回 false。
func (f *accountFlight) tryAcquire(accountID int64) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.busy == nil {
		f.busy = make(map[int64]struct{})
	}
	if _, ok := f.busy[accountID]; ok {
		return false
	}
	f.busy[accountID] = struct{}{}
	return true
}

// release 释放该账号。必须与 tryAcquire 严格配对（defer 在同一函数作用域）；
// 未持有的账号上调用是无害 no-op（而不是 panic：泄漏排查不该让进程崩）。
func (f *accountFlight) release(accountID int64) {
	if f == nil {
		return
	}
	f.mu.Lock()
	delete(f.busy, accountID)
	f.mu.Unlock()
}

// inFlight 是当前在飞账号数（测试用：钉住「跑完 N 个账号后 == 0」）。
func (f *accountFlight) inFlight() int {
	if f == nil {
		return 0
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.busy)
}

// probeByteCost 是该规则一次探测的固定字节成本。
//
// 只说一件事：这条规则的 prompt 里有没有图片块。不做 MIME 嗅探、不解析凭据类型
// —— 那是 internal/probe 的事，worker 不得知道凭据类型（§3.9 的 gating test）。
//
// 形状在规则创建时就定死（prompt 是不可变的规则字段），不在每次探测时重算：
// 重算只是重复解析同一串常量。
func probeByteCost(rule domain.ProbeRule) int64 {
	if stringsContainsImageBlock(rule.Prompt) {
		return byteCostImage
	}
	return byteCostText
}

// jitter 相关的常量（spec §3.7）。
const (
	// minIntervalS 是规则间隔的下限（与迁移的 CHECK (interval_s >= 60) 同值）。
	minIntervalS = 60
	// tickPeriod / tickSeconds 是 worker 的 tick 周期，**同一个数的两种类型**。
	// tickSeconds 参与 jitter span 的下限判断（「至少抖一个 tick，否则被 tick
	// 粒度吃掉」）。
	tickPeriod  = 30 * time.Second
	tickSeconds = 30
)

// fnv1a64 是标准 FNV-1a 64 位哈希（basis/prime 与 scheduler 的
// fnvOffset64/fnvPrime64 同值）。
//
// 为什么自己写而不用现成的：scheduler 的 fnvOffset64/fnvPrime64 是**包内**常量
// （attempt_plan.go），从 internal/service 不可见。硬依赖该包是多余的耦合。
const (
	jitterFNVOffset uint64 = 0xcbf29ce484222325
	jitterFNVPrime  uint64 = 0x100000001b3
)

// fnv1a64 对两个 int64 做确定性哈希（按小端逐字节喂入，与 fmt 无关）。
func fnv1a64(a, b int64) uint64 {
	var h uint64 = jitterFNVOffset
	for _, v := range [2]int64{a, b} {
		for i := 0; i < 8; i++ {
			h ^= uint64(byte(v >> (8 * i)))
			h *= jitterFNVPrime
		}
	}
	return h
}

// jitterSeconds 返回该 (rule, account) 的确定性抖动偏移，范围 [-span, +span]。
//
// span = max(interval/5, tickSeconds)：抖动不小于一个 tick，否则会被 tick 粒度吃掉。
//
// **抖动必须有符号**：只加不减会让所有账号的下次到期挤进同一个 tick 窗口
// （§3.7 缺陷 3 的饥饿环第一步）。
//
// span 用显式比较赋值而非 max() 内建：本包不假设 go.mod 的 go 行够高
// （实际上够高，但显式写法在阅读时不需要去查版本）。
//
// **本函数不会 panic**：模数是 `2*span+1`，而 span 被钳到 ≥ tickSeconds(=30)，
// 所以模数恒 ≥ 61，与 intervalS 取值无关（含 0 与负数）。
//
// ⚠ 历史上这里还有第二道闸 `if intervalS < minIntervalS { intervalS = minIntervalS }`，
// 注释曾写「两道闸都不许删」。**那一行已删除**，因为它在本函数内不可观测：
// span 两步钳位后，interval ≤ 149 的输入一律得到 span=30，钳与不钳逐位相同
// （负值同样被 `span < tickSeconds` 接住）。实测 interval ∈ {-100,-1,0,1,4,5,59,
// 60,149,150,151,600} 全部 differ=false。当初「重叠是巧合」的判断与实测不符。
//
// 非法区间由**别处**真正拦下（这才是可观测的保护面）：
// `validateProbeRuleFields` 拒绝 interval_s < ProbeRuleMinIntervalS，
// 迁移里还有 CHECK (interval_s >= 60) ⇒ 小于 60 的规则根本建不出来。
func jitterSeconds(ruleID, accountID int64, intervalS int) int {
	// 这里**不**再钳 intervalS：span 两步钳位后，interval ≤ 149 的输入一律得到
	// span=30，钳与不钳逐位相同（含负值——负 span 也被 `span < tickSeconds` 接住）。
	// 已实测 interval ∈ {-100,-1,0,1,4,5,59,60,149,150,151,600} 全部 differ=false，
	// 所以那行兜底在本函数里不可观测，删掉不影响任何输出（momus I3）。
	//
	// 真正的闸在别处：validateProbeRuleFields 拒绝 interval_s < ProbeRuleMinIntervalS，
	// 迁移还有 CHECK (interval_s >= 60) ⇒ 非法区间到不了这里。
	span := intervalS / 5
	if span < tickSeconds {
		span = tickSeconds // 至少一个 tick，否则被 tick 粒度吃掉
	}
	h := fnv1a64(ruleID, accountID)
	return int(h%uint64(2*span+1)) - span // 有符号 [-span, +span]
}

// 规则路径的三个哨兵（spec probe-conditions §5.4）。全部「不写判定列」，但**审计
// 口径不同**——合并它们会让运维看不出「是资源不够」还是「这条规则对那个账号
// 根本不可用」：
//
//	errProbeSkipBudget    抢不到字节预算（进程内存上限，C2）
//	errProbeSkipFlight    抢不到账号单飞（上游按账号限流，C1）
//	errProbeLocalUnusable 本地不可用：账号已删/模型不适用于模板/凭据缺失
//
// 它们与 errProbeBusy（人工测试路径：准入队列满 ⇒ 返回一条 success=false 的结论）
// 是**两个**概念，不能合并：把「忙」当成 fail 会让健康账号三轮刷成降智（§2.1b）。
// targets 脏值**不走哨兵**：它由 repository.ProbeRuleRow.TargetsErr 逐条携带
// （一条规则整条跳过，不是某账号的一次跳过）。
var (
	errProbeSkipBudget    = errors.New("service: probe rule tick skipped account (byte budget)")
	errProbeSkipFlight    = errors.New("service: probe rule tick skipped account (account flight)")
	errProbeLocalUnusable = errors.New("service: probe rule target locally unusable")
)

// stringsContainsImageBlock 报告 prompt 里有没有图片块。
//
// 判据只是「有没有 image_url 这个键」——不做 MIME 嗅探、不解析结构。一条规则
// 的 prompt 形状由作者决定，这里只需要「这次探测会不会带图」这一个比特。
func stringsContainsImageBlock(prompt string) bool {
	return strings.Contains(prompt, "image_url")
}
