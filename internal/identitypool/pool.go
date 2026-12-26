// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.
//
// codex 会话池（账号级 K 会话）：一个会话 = 一条上游线程的完整生命周期——
// installation / thread / window 计数 / 连接身份。身份不再是客户端的
// 构造期配置，而是**请求数据**：会话池摊开成 `Identity` 交给一次调用（spec S4 §3.1）。
//
// 并发模型沿用原槽位池：认领 = 旋转游标 + 逐槽 CAS，归还 = Store(false)——无
// channel、无 mutex、请求路径零每请求锁。会话状态字段是**普通字段**：busy 独占
// 保证租借期内只有一个读者/写者，所以不再套 atomic（§3.1）。
//
// 因此**租借之外可读的字段必须不可变**：轮换策略属于池的构造参数，`policy` 只
// 是建会话时抄下的一份只读副本；resize 不写已发布的会话（容量变化只迁移会话
// 指针，策略变化开新会话并回收旧线程）。兜底临时身份也只读池字段，不读 slot。
//
// 本包与调度器之间只有三处缝：`Spec`（构造参数）、`Pool.Claim`（领取）、
// `Reclaimer`（锁内只收集退役）。池**不知道**账号配置、出口 client、资源批次，
// 那些仍属调度器的 `poolReclaim`；池只知道"某账号某线程该退役了"。
//
// 导出面纪律（P5b 修正 4）：**不导出任何可写状态**。`Session` 的所有字段不导出，
// 对外只有生命周期方法（Step/Release）与只读派生值（Key/Thread/Policy/Busy）；
// 没有任何 `SetBusy`/`Slots()` 之类的写入口——独占协议只能经 Claim/Release，
// 调用方无法在 API 层绕过它。
package identitypool

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/is7qin/c3api/internal/sdkbridge"
)

// 槽位会话端口（spec platform-session-sticky-slots §2.1）：三个**别名**，不是新类型。
//
// 为什么在本包再起一遍名字：本包是会话生命周期的所有者，"槽位会话跨实例共享"是池的
// 事实，不是 SDK 的事实——装配面（`scheduler.Config.SlotSessions`）与池的构造参数因此
// 只说 `identitypool.SlotSessionStore`。别名不新增 import 边（identitypool → sdkbridge
// 从 P5b 起就在），也不把 SDK 的类型系统搬进调用方。
type (
	// SlotKey 槽位会话键 = 账号级 installation + 槽位下标。
	SlotKey = sdkbridge.SlotKey
	// SlotSession 一个槽位的会话取值（`SessionID` + `Created`）。
	SlotSession = sdkbridge.SlotSession
	// SlotSessionStore 槽位会话的共享存储（跨实例；`GetOrCreateBatch`/`Touch`）。
	//
	// nil = 未装配：池退回"本地随机持久 session"（与 r8 之前逐字等价），**不是**
	// 错误分支——降级路径不该在请求/装配路径上产生错误码。
	SlotSessionStore = sdkbridge.SlotSessionStore
)

// SlotSessionBatch 单次 `GetOrCreateBatch` / `Touch` 的键上限（spec §2.2：≤1000 键/批）。
//
// 为什么是常量而不是配置：它是**存储往返的分片单位**（一批一次往返），与
// `MaxSlots = 1024` 一起决定最坏情况两批；把它做成配置等于让"一次 reload 的锁内往返
// 次数"随运维旋钮变化，而那是 R10 的预算前提。
//
// 为什么**导出**（F6）：池构建（本包）与续期 worker（`internal/scheduler`）用的是
// 同一条分片纪律，两个 1000 就是两个会各自漂移的数字。worker 拿它作
// `slotSessionTouchBatch` 的取值来源——数字只有这一处。
const SlotSessionBatch = 1000

// SlotSessionFail 是存储失败的观测回调（`accountID` + 失败槽位 + 原因）。
//
// 为什么是参数而不是池字段/日志调用：本包**不 import `pkg/logx`**（importgraph 的
// allow 穷举里没有它），"失败怎么告诉人"属于调度器的可观测面。回调是构造期参数，
// 因此不落 `Pool` 布局（`Session 40 / Pool 88 / Spec 56` golden 不变）。
type SlotSessionFail func(accountID int64, slot uint32, err error)

// ThreadHandle 是线程句柄在本包的公开拼写：本包是线程生命周期的唯一所有者，句柄是它
// 交出去的间接面。它不是新类型（= SDK 桥的 ThreadHandle，同一个值）：字段构成、构造函数
// 与全部方法仍由 sdkbridge 拥有——本包只负责"谁在源码里命名它"。
// 这不算"换入口"：identitypool → sdkbridge 是 P5b 起就存在的边（importgraph 已登记），
// 本别名不新增任何边；scheduler 因此不再直接依赖 sdkbridge。
type ThreadHandle = sdkbridge.ThreadHandle

// Session 一个会话：busy 独占标志 + 线程生命周期状态（§3.1 字段表）。
//
// 租借（busy.CAS false→true）成功的一方独占全部状态字段直到 release：读写都在
// 租借期内，没有第二读者。线程状态直接持有 SDK 的纯值类型 `IdentityState`（含
// `ContextWindowID`），windowID/threadKey 是它的派生值，在开线程与 step 时一次算好，
// 组装身份时只做字段拷贝（零分配）。
//
// 槽位路径不重放、不捕获 turn-state（Sink 恒 nil、Turn.State 恒空），所以会话上
// 没有 ts 字段，也不需要随凭据 owner 对齐。
type Session struct {
	busy atomic.Bool
	// h 线程句柄（**不透明**）：协议状态由 sdkbridge.Threads 持有，本包只搬运。
	h sdkbridge.ThreadHandle
	// threadKey 连接复用键（不透明字符串）：退休时交给 retire，不解析、不拼装。
	threadKey string
	// threads 建会话时绑定的工厂（无状态，仅承载策略）。step 走它的唯一变更入口；
	// resize 永不改写它——策略真的变了就换新会话。
	threads *sdkbridge.Threads
}

// Step 推进一次完成轮（§3.2 推进）：委托 SDK 的 `Step`（窗口 span / 退休阈值是同一套
// 确定性派生，不存在第二个实现可以漂移）。窗口推进 ⇒ windowID 重算（ContextWindowID
// 由 Step 一并换新）；退休 ⇒ 返回**旧** threadKey（调用方在锁外用它退役旧线程的空闲
// 连接），并重算 windowID/threadKey。
func (s *Session) Step() string {
	retired := s.threads.Step(s.h) // 唯一状态转移入口（窗口 span / 退休阈值都在 bridge 内）
	if retired != "" {
		s.threadKey = s.threads.Key(s.h)
	}
	return retired
}

// Release 归还会话（非阻塞 Store——无 channel 锁、无容量死锁）；nil 安全。
func (s *Session) Release() {
	if s != nil {
		s.busy.Store(false)
	}
}

// Key 池缓存的连接复用键（= 建会话/退休时由句柄派生并抄下的那一份）。与
// `threads.Key(h)` 恒等，但不穿句柄读——出借期外解引用别名是并发读协议状态。
func (s *Session) Key() string { return s.threadKey }

// Thread 本会话的不透明线程句柄（值语义、可拷贝；零值 = 匿名身份）。只搬运：
// 任何状态转移都必须经 Step，否则会与持有者并发写同一份 threadState。
func (s *Session) Thread() ThreadHandle { return s.h }

// Policy 建会话时抄下的轮换策略**只读副本**（策略变化 = 换新会话，所以它恒等于
// 建会话那一刻池的策略）。抄的是本包归一后的部署策略（见 Policy），不是工厂的
// SDK 策略——本包的导出面不出现 SDK 类型。
func (s *Session) Policy() Policy { return policyOf(s.threads.Policy()) }

// Busy 会话此刻是否被租借（**只读**：独占协议唯一入口是 Claim/Release，没有 setter）。
// 观测面用：迁移/收集断言"空闲才动、在飞不碰"。
func (s *Session) Busy() bool { return s.busy.Load() }

// NewSession 开一个新会话：用 installationID + **持久 session** 开新线程（线程
// UUIDv7、WMax 按 policy 抽样、turns/window 归零）。
//
// sessionID 是跨实例的槽位会话（`SlotSessionStore` 读到/创建的那一份）；空串 =
// 本地随机持久 session（SDK 的 `NewIdentityState` 语义）——未接 store、store 故障或
// 退化账号（空 installation）都走这条降级路径，两条路径都**非空**（连接键与平台面
// 两个头因此从不缺席）。
//
// threadKey 在这里抄一份（`Session.Key` 的出借期外读点）：它是**连接复用键**，池在
// 退休/丢槽时要用它退役空闲连接，而那时会话可能已被别人持有。
//
// 调用点白名单：建池（`buildIdentityPools` 路径上的 Resize/Sync）与全忙兜底的
// 临时身份（`claimCodexSession`）——请求热路径不得在此之外新开会话（每会话 8 allocs）。
func NewSession(installationID, sessionID string, policy Policy) *Session {
	th := sdkbridge.NewThreads(policy.sdk())
	h := th.Open(installationID, sessionID)
	return &Session{h: h, threadKey: th.Key(h), threads: th}
}

// Pool 账号级会话池（无锁）：容量 K = 账号 MaxConcurrency；cursor 为认领
// 的旋转起点（round-robin 打散并发）。slots 切片发布后不再增删；逐会话状态经
// 租借独占。轮换策略是**池的不可变构造参数**（policy），会话只持有建会话时的
// 只读副本——这样"策略"没有第二个可写副本，resize 也不需要同步它。
type Pool struct {
	slots          []*Session
	cursor         atomic.Uint64
	installationID string
	accountID      int64
	// policy 本池的轮换策略（构造后不变）。所有会话按它开线程、按它推进；resize
	// 比较它与新配置决定"迁移会话指针"还是"开新会话"。存的是本包的 Policy，与
	// 会话上的只读副本**同一个类型**（比较仍是数值比较）；SDK 形态只在 NewSession
	// 的构造边界上出现一次（Policy.sdk）。
	policy Policy
	// retireThread 退役某线程的空闲 WS 连接（构造期注入；nil = 未接——测试形态）。
	// 退休与重载丢槽都走它，装配点唯一。
	retireThread func(accountID int64, threadKey string)
	// hooks 是 **test-only** 的确定性交错点与只读旁表（生产恒 nil）。
	//
	// 为什么是一个指针而不是五个平铺字段：`Pool` 的布局（88B，字段偏移见
	// testdata/layout.golden）是热路径的伪共享面，测试面不该改它——指针恰好占住
	// 原 `reserveHook` 那 8 字节，于是"零行为改动"连布局都保住了。生产路径每个注入
	// 点只剩一次 nil 判断（claim 里短路在原子读之前），claim+release 仍 0 alloc。
	hooks *hooks
}

// hooks 五个确定性注入点（位置写在各自字段注释里；生产 nil）。
type hooks struct {
	// reserve claim 内「已判空闲、尚未写 busy」处（既有 M7 屏障）。
	reserve func()
	// migrate resize 的迁移分支「CAS 成功后、Store(false) 之前」处：把 resizer 停在
	// 持有态，让旧视图请求同时 claim 同一会话，断言「仍只有一个持有者＋
	// np.slots[i]==os」——这是那段"安全性来自共享 CAS，不靠发布时机"论证唯一
	// 可执行的形式。
	migrate func(i int)
	// shrink 缩容丢槽循环「CAS 成功后、收集退役前」处：证明收集期该会话已独占、
	// 且 retire 尚未发生（只收集不执行）。
	shrink func(i int)
	// collect collectThreads「CAS 成功后、Store(false) 之前」处：证明收集期并发
	// claim 必失败（半成品不对外可见）。
	collect func(i int)
	// registry collectRetiredPools 的循环体（phase = "enter"/"exit"）：让读者在
	// 收集进行中并发 Lookup，把"发布后不可变"变成可执行判据。
	registry func(phase string)
}

// RotatePolicy 返回本池的轮换策略（**不可变构造参数**：读它不碰任何会话字段，
// 因此兜底路径/配置比较都可以在租借之外安全读）。
func (p *Pool) RotatePolicy() Policy {
	if p == nil {
		return Policy{}
	}
	return p.policy
}

// InstallationID 本池的账号级安装 ID（不可变构造参数）。兜底临时身份按它开线程。
func (p *Pool) InstallationID() string {
	if p == nil {
		return ""
	}
	return p.installationID
}

// Len 池容量 K（发布后不变；只读）。
func (p *Pool) Len() int {
	if p == nil {
		return 0
	}
	return len(p.slots)
}

// Slot 第 i 个槽位的会话（**只读**：切片本身不导出，调用方拿不到写入口；
// 槽位指针发布后不变，只有会话内部的 busy 会变）。
func (p *Pool) Slot(i int) *Session { return p.slots[i] }

// Retire 退役某条线程的空闲连接（锁外调用；nil 池/未装配 = no-op）。
func (p *Pool) Retire(threadKey string) {
	if p != nil && p.retireThread != nil && threadKey != "" {
		p.retireThread(p.accountID, threadKey)
	}
}

// Registry 账号 ID → 池 的只读注册表：**发布后不可变**（map 不增删），
// reload 用 copy-modify-store 换入（与 scheduler.go 的 view atomic.Pointer 同款
// 纪律）。请求路径 Load() 读、无每请求锁、无可变 map 竞态。
type Registry struct {
	Pools map[int64]*Pool
}

// Lookup 取账号的池（nil 注册表/账号无池 → nil）。发布后不可变 ⇒ 无锁读。
func (r *Registry) Lookup(accountID int64) *Pool {
	if r == nil {
		return nil
	}
	return r.Pools[accountID]
}

// Claim 认领一个空闲会话（无锁：旋转游标 + 逐槽 CAS）。全忙（理论不可达——gate
// 保证 ≤K 在途）返回 nil，由调用方兜底临时身份（不落池）。
func (p *Pool) Claim() *Session {
	s, _ := p.ClaimIndexed()
	return s
}

// ClaimIndexed 同 Claim，返回实际 CAS 成功的槽位；未命中返回 nil, -1。
func (p *Pool) ClaimIndexed() (*Session, int) {
	if p.Len() == 0 {
		return nil, -1
	}
	return p.claimFrom(p.cursor.Add(1))
}

// ClaimAffine 认领**亲和槽位**：从 `hash % K` 起逐槽 CAS 扫空闲槽位（同一对话的连续
// 轮次因此落在同一槽位上，会话/缓存域都稳定）。
//
// 与 Claim 的两点差异：起点由 hash 决定（不旋转游标——游标是"打散并发"的工具，亲和
// 要的是"同一 hash 总从同一个位置开始找"），并且**全忙返回 nil**（同一对话并发 >1 时
// 由调用方顺延到普通 Claim 或临时身份，R2）。
//
// 0 alloc：只读切片 + 原子 CAS（与 Claim 同款；`BenchmarkClaimRelease` 的那条判据
// 对两个入口都成立）。
func (p *Pool) ClaimAffine(hash uint64) *Session {
	s, _ := p.ClaimAffineIndexed(hash)
	return s
}

// ClaimAffineIndexed 同 ClaimAffine，顺延时也返回实际槽位；未命中返回 nil, -1。
func (p *Pool) ClaimAffineIndexed(hash uint64) (*Session, int) {
	if p.Len() == 0 {
		return nil, -1
	}
	return p.claimFrom(hash % uint64(len(p.slots)))
}

// TryClaimSlot 只试 hash % K 一次。失手返回 nil，不推进游标，调用方可接普通 Claim。
func (p *Pool) TryClaimSlot(hash uint64) *Session {
	if k := p.Len(); k != 0 {
		return p.trySlot(hash % uint64(k))
	}
	return nil
}

// claimFrom 从旋转游标或显式亲和起点绕池一周，全忙返回 nil, -1。
func (p *Pool) claimFrom(base uint64) (*Session, int) {
	k := uint64(len(p.slots))
	for i := range k {
		index := (base + i) % k
		if s := p.trySlot(index); s != nil {
			return s, int(index)
		}
	}
	return nil, -1
}

// trySlot 是三个认领入口共用的独占点。测试可在空闲判断和 CAS 之间设屏障。
func (p *Pool) trySlot(index uint64) *Session {
	s := p.slots[index]
	if h := p.hooks; h != nil && h.reserve != nil && !s.busy.Load() {
		h.reserve()
	}
	if s.busy.CompareAndSwap(false, true) {
		return s
	}
	return nil
}

// Spec 是建池的构造期参数（账号级）：容量、installation、轮换策略、线程退役
// 出口。全部来自本次 reload 生效的静态根。
type Spec struct {
	AccountID      int64
	K              int
	InstallationID string
	Policy         Policy
	Retire         func(accountID int64, threadKey string)
}

// Reclaimer 是"锁内只收集、锁外才执行"的退役汇：池侧只调用 RetireThread 收集，
// 真正 terminate 由调用方在解锁后统一执行（可能阻塞在 socket 写闸上）。
//
// 这是池与调度器之间**唯一**的回调接口：它不承担 Run、不承担配置/出口回收——
// 那些仍属调度器的 `poolReclaim`。调度器把它实现成"追加到本批次的线程清单"。
type Reclaimer interface {
	RetireThread(accountID int64, threadKey string)
}

// Resize 按 spec.K 重建池：按位次迁移旧会话至 min(old,new)。
//
// 迁移判据是**原子预留**（旧会话 busy CAS false→true）：只有取得所有权的旧会话才
// 被读写——重载不得碰在飞会话的状态（读它就是在和持有者竞争，§3.2）。预留成功的
// 位次迁移会话（沿用线程/窗口计数）；installation 或轮换策略变 ⇒ 该账号
// 全部会话重建（旧线程空闲连接退役）。缩容丢弃的位次：预留成功（=空闲）
// ⇒ 收集退役旧线程；预留失败（=在飞）⇒ **不做任何交接**，其残留 idle 由 SDK 的
// idle TTL 时间有界回收（§5.2-5）。旧池 GC。
//
// 这里**只迁移会话指针**，绝不改写已发布会话的字段（尤其 policy：它是池的不可变
// 构造参数，会话上的副本也只在构造时写入）。策略真的变了就换新会话——持旧视图
// 的请求仍在旧池/旧会话上，它们读到的策略永远与建会话时一致。
//
// 退役**只收集**：terminate 可能在 socket 写闸上等，必须由持锁方解锁后执行
// （`poolReclaim.run`，§3.2「锁外 RetireThread」）。
func Resize(old *Pool, spec Spec, r Reclaimer, ctx context.Context, store SlotSessionStore, onFail SlotSessionFail) *Pool {
	k := max(spec.K, 1)
	np := &Pool{
		installationID: spec.InstallationID,
		accountID:      spec.AccountID,
		policy:         spec.Policy,
		retireThread:   spec.Retire,
		slots:          make([]*Session, k),
	}
	var h *hooks // 迁移/丢槽的注入点取自**旧池**（resize 由它驱动）
	if old != nil {
		h = old.hooks
	}
	reusable := old != nil && old.installationID == spec.InstallationID && old.RotatePolicy() == spec.Policy
	// withStore 本批次是否真的需要向共享存储要持久 session：未装配 store 或 installation
	// 为空（退化账号，SDK 侧 fail-closed 的 ErrSlotKeyEmpty）时**一条调用都不发**，逐位
	// 建立即开新会话——分配形态与 r8 之前逐字相同（`TestPoolBuildAllocCeilings` 的
	// 66/8194 就是这条快路径的账）。
	withStore := store != nil && spec.InstallationID != ""
	// fresh 本批次**需要新开会话**的位次（= 未复用）。会话的持久 session 在循环之后
	// 一次性批量解析：一批 ≤SlotSessionBatch 键、一个 ctx 预算（同 batchStageTimeout
	// 纪律），而不是逐槽位一次往返。容量按 K 预置：growth 型 append 在 K=1024 上要
	// 十几次分配（R10 的预算前提是"每池一次往返"，不是"每池十几次扩容"）。
	var fresh []int
	if withStore {
		fresh = make([]int, 0, k)
	}
	for i := range k {
		if old != nil && i < len(old.slots) {
			os := old.slots[i]
			if os.busy.CompareAndSwap(false, true) {
				if reusable {
					// 同一 installation + 同一策略：会话字段与池参数仍然自洽，迁移指针。
					//
					// 这里的 Store(false) **不是**"没人抢得到"：旧池仍是已发布池，持旧视图
					// 的请求随时可能认领同一会话指针。安全来自 `busy` 是**会话对象上的共享
					// CAS**——旧视图认领后把 busy 置回 true，本侧（或新池侧）下一次 CAS 必败，
					// 同一会话永远只会被一个请求独占。换句话说属性由 CAS 保证，不靠发布时机。
					if h != nil && h.migrate != nil {
						h.migrate(i)
					}
					os.busy.Store(false)
					np.slots[i] = os
					continue
				}
				// installation/策略变了：旧会话的线程不再属于新配置，退役后开新会话。
				retireThreadKey(spec, r, os.threadKey)
				os.busy.Store(false)
			}
		}
		if !withStore {
			np.slots[i] = NewSession(spec.InstallationID, "", spec.Policy)
			continue
		}
		fresh = append(fresh, i)
	}
	if old != nil {
		for i := k; i < len(old.slots); i++ {
			os := old.slots[i]
			if os.busy.CompareAndSwap(false, true) {
				if h != nil && h.shrink != nil {
					h.shrink(i)
				}
				retireThreadKey(spec, r, os.threadKey)
				os.busy.Store(false)
			}
		}
	}
	if withStore {
		fillFreshSlots(np, fresh, spec, ctx, store, onFail)
	}
	return np
}

// fillFreshSlots 为新位次解析持久 session 并开新会话（下标对齐；空串 = 本地随机）。
//
// 复用位次（`np.slots[i] != nil`）一个 store 调用都不发：`Sync` 的快路径根本不进来，
// 而 `Resize` 的复用位次沿用旧会话已有的 session——这正是"池构建只在需要时读 Redis"
// 那条不变量（选号路径零 Redis）的装配面。
func fillFreshSlots(np *Pool, fresh []int, spec Spec, ctx context.Context, store SlotSessionStore, onFail SlotSessionFail) {
	if len(fresh) == 0 {
		return
	}
	sessions := slotSessionIDs(ctx, spec, fresh, store, onFail)
	for j, i := range fresh {
		np.slots[i] = NewSession(spec.InstallationID, sessions[j], spec.Policy)
	}
}

// slotSessionIDs 批量解析待建会话位次的持久 session（返回切片与 fresh 下标对齐；
// 空串 = 该位次降级为本地随机持久 session）。
//
// 三条纪律：
//   - **前置条件由调用方的门保证，本函数不再重复判**：`fillFreshSlots` 只在
//     `Resize` 的 `withStore` 为真时被调用，而 `withStore = store != nil &&
//     installationID != ""` 已经把「未装配 / 退化账号一条 store 调用都不发」挡在
//     外面（空 installation 在 SDK 侧是 fail-closed 的 `ErrSlotKeyEmpty`，"互不相关
//     的账号会被并到同一个共享键上"）。同一个判据写两遍只会让两边漂——这里只陈述
//     前置条件，守卫留在 `withStore` 一处。
//   - 每批 ≤SlotSessionBatch 键，整批共用一个 ctx 预算（调用方在临界区入口派生；
//     这里**不补** `context.Background()` 兜底：无期限的 ctx 等于把"每个 store 调用
//     都有预算"这条不变量变成可选，而它正是 R10 的前提）。
//   - 失败 = 该批**整批**降级（本地随机 session）+ 逐槽位回调；不重试、不阻塞装配。
//     `GetOrCreateBatch` 的返回值顺序与 keys 对齐，长度不符是存储契约违约 ⇒ 同样降级。
func slotSessionIDs(ctx context.Context, spec Spec, fresh []int, store SlotSessionStore, onFail SlotSessionFail) []string {
	out := make([]string, len(fresh))
	for start := 0; start < len(fresh); start += SlotSessionBatch {
		end := min(start+SlotSessionBatch, len(fresh))
		keys := make([]SlotKey, 0, end-start)
		for _, i := range fresh[start:end] {
			keys = append(keys, SlotKey{InstallationID: spec.InstallationID, Slot: uint32(i)})
		}
		got, err := store.GetOrCreateBatch(ctx, keys)
		if err == nil && len(got) != len(keys) {
			err = fmt.Errorf("identitypool: slot session store returned %d sessions for %d keys", len(got), len(keys))
		}
		if err != nil {
			if onFail != nil {
				for _, i := range fresh[start:end] {
					onFail(spec.AccountID, uint32(i), err)
				}
			}
			continue
		}
		for j := range keys {
			out[start+j] = got[j].SessionID
		}
	}
	return out
}

// retireThreadKey 收集一条线程的退役动作：锁内只入汇，terminate 由调用方在
// 解锁后执行（`poolReclaim.run`）。未装配（测试形态）⇒ 丢弃。
//
// 门槛与改前逐字一致：`spec.Retire != nil`（本池有没有退役出口）× threadKey 非空
// × 汇非 nil。前一条是**池**的事实，后一条是**批次**的事实，二者不可合并。
func retireThreadKey(spec Spec, r Reclaimer, threadKey string) {
	if spec.Retire != nil && threadKey != "" && r != nil {
		r.RetireThread(spec.AccountID, threadKey)
	}
}

// Sync 取本次 reload 生效的池：容量/安装 ID/策略均未变则**原样复用**
// （保留在途 busy 标志与会话身份，杜绝无关重载重置会话）；任一变化才重建。
//
// 复用路径**不读 store**（零 Redis）：会话（含持久 session）随旧池一起复用。这也是
// R3 的边界——构建期 Redis 故障后本地随机 session 会"粘到下次 reload"，因为下一次
// 无关重载走的就是这条快路径。
func Sync(prev *Pool, spec Spec, r Reclaimer, ctx context.Context, store SlotSessionStore, onFail SlotSessionFail) *Pool {
	if prev != nil && len(prev.slots) == spec.K && prev.installationID == spec.InstallationID && prev.RotatePolicy() == spec.Policy {
		return prev
	}
	return Resize(prev, spec, r, ctx, store, onFail)
}

// MaxSlots 是 codex 会话池容量 K 的防御性上界。K = 账号
// MaxConcurrency，而 reload 在持 publisher.mu 期间按 K **同步**分配 K 个 UUID
// （NewSession → NewIdentityState；tools/loadtest 曾配 100000）——无上界即
// 让一次 reload 的锁内分配量随配置线性放大。1024 覆盖任何合理并发会话数
// （账号默认 8，实测运维 ≤ 数十），同时把锁内 UUID 分配压在常数级。上界只在
// 装载期施加于 codex 账号（见 buildSnapshots），非 codex 账号的并发门禁不变；
// 门禁与池读同一份 acc，故二者仍恒同源。
const MaxSlots = 1024

// ThreadRetire 一条线程退役动作（账号面）。
type ThreadRetire struct {
	AccountID int64
	ThreadKey string
}

// Reclaim 是 Reclaimer 的参考实现：**锁内只收集、锁外才执行**。
//
// 为什么是批次而不是原地调用：terminate 逐条 client 调用 SDK 的 clear()，可能在
// socket 写闸上等待——放在 publisher.mu 里等于让一次 reload 被若干连接收尾拖住。
// 锁内只做内存摘表（本结构），锁外由持锁方按 `Run` 串行执行。
//
// 调度器的 `poolReclaim` 直接**嵌入**本类型（线程部分）、自己只留配置/出口那两段，
// 因此"收集"只有一份实现、一条路径。
type Reclaim struct {
	Threads []ThreadRetire
}

// RetireThread 收集一条线程的退役动作（锁内；纯内存追加，不触任何系统调用）。
func (b *Reclaim) RetireThread(accountID int64, threadKey string) {
	b.Threads = append(b.Threads, ThreadRetire{AccountID: accountID, ThreadKey: threadKey})
}

// Run 执行收集到的退役动作（必须在解锁之后调用；nil 安全）。
// retire 为 nil（本批次未装配退役出口）⇒ no-op。
func (b *Reclaim) Run(retire func(accountID int64, threadKey string)) {
	if b == nil || retire == nil {
		return
	}
	for _, t := range b.Threads {
		retire(t.AccountID, t.ThreadKey)
	}
}

// CollectRetiredPools 池注册表差分的**唯一**语义：池消失 ⇒ 退役它名下会话的线程。
//
// 池消失 ≠ 账号移除（§3.3b-4）：K 变 0、凭据类型变更、账号从路由集合退出都会让池
// 消失，但账号资源（Auth/usage/client 桶）的生命周期由**账号全集差分**决定
// （调度器的 accountConfig 资源指令 → ClientTable.ApplyBatch）。这里只回收会话/线程，
// 不冒充账号移除。
//
// 这里只**收集**，执行在锁外（`poolReclaim.run`）。r == nil（本批次无从执行）⇒
// 一条都不收集——与改前"`reclaim.retire == nil` 即返回"等价。
func CollectRetiredPools(prev, next *Registry, r Reclaimer) {
	if prev == nil || r == nil {
		return
	}
	for id, pool := range prev.Pools {
		if next != nil {
			if _, ok := next.Pools[id]; ok {
				continue
			}
		}
		pool.registryHook("enter")
		pool.CollectThreads(r)
		pool.registryHook("exit")
	}
}

// registryHook 调本池的 test-only 注册表注入点（生产 nil ⇒ 一次判断）。
func (p *Pool) registryHook(phase string) {
	if p != nil && p.hooks != nil && p.hooks.registry != nil {
		p.hooks.registry(phase)
	}
}

// CollectThreads 收集本池**空闲**会话的线程退役动作（调用方持 publisher.mu）。
// 在飞会话不动：它的连接由该请求自己收尾，残留 idle 由 SDK 的 idle TTL 时间有界
// 回收（与缩容丢槽同一条边界）。
func (p *Pool) CollectThreads(r Reclaimer) {
	if p == nil || r == nil {
		return
	}
	for i, s := range p.slots {
		if s.busy.CompareAndSwap(false, true) {
			if p.hooks != nil && p.hooks.collect != nil {
				p.hooks.collect(i)
			}
			if s.threadKey != "" {
				r.RetireThread(p.accountID, s.threadKey)
			}
			s.busy.Store(false)
		}
	}
}
