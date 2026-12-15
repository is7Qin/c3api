// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import codexsdk "github.com/is7Qin/codex-sdk"

// 线程身份（伪装四元组的来源）的**唯一持有者**。
//
// 判据：`Turns` / `WindowN` / `NextWindowAt` / `WMax` 这些量怎么变、什么时候换线程，
// 是 SDK 的 `IdentityState` 与 `Step` 定义的协议事实；网关不复制任何一条算法，也不
// 读它的字段——宿主只搬运一个**不透明句柄**，并在调用时把它交回来。
//
// 为什么不是值类型快照：`InstallationID / Session / Window / Turn` 是 `WithConversation`
// 与握手 routing-hint 的 **wire 输入**。把它们摊成宿主字段，宿主就有能力自己拼一个
// "看起来合法"的身份，而这正是这条边界要防的事。所以对外只有：
//   - ThreadHandle：拿不到任何字段（零值 = 匿名身份，等价 SDK 的零值 Identity）
//   - Threads.Step：唯一的状态转移入口
//   - Threads.Key：连接复用的线程键（宿主只当字符串用，不解析）

// RotatePolicy 轮换策略：每线程最多活几个窗口（开线程时在 [WMaxLo, WMaxHi] 内均匀抽；
// WMaxHi == 0 表示不退休）。
//
// 这是**部署策略**而不是 wire 语义：宿主有权选"线程活多久"，窗口跨度怎么算仍然在 SDK。
// 值类型可直接比较——resize 靠它判断"要不要换新会话"。
//
// 本包只把这个类型当**输入**（NewThreads 的构造参数）：策略的**所有者**是会话池
// （identitypool.Policy，含默认值），本包不提供默认值、也不替谁选号码——P5-2b 把
// 唯一的 DefaultPolicy 连同所有权一起搬过去了，所以这里没有第二个可读的默认值。
type RotatePolicy struct {
	WMaxLo uint64
	WMaxHi uint64
}

// toSDK 归一成 SDK 策略。唯一转换点。
func (p RotatePolicy) toSDK() codexsdk.RotatePolicy {
	return codexsdk.RotatePolicy{WMaxLo: p.WMaxLo, WMaxHi: p.WMaxHi}
}

// threadState 一条被租借的线程的全部协议状态。字段不导出：只有本包能读。
//
// **session 的唯一来源是 `st.SessionID`**（r8 §2.2）：没有任何字段抄 session，
// `identity()` / `Key()` / `Step()` 都读同一份 `st`——"两个来源迟早不一致"正是这条
// 边界要防的事（`threads.go` 曾把 `SessionID` 取成 `ThreadID`）。
//
// `windowID` 是**允许**的预计算（r9 §2.2）：它只由 `st.ThreadID` + `st.WindowN` 派生
// （`"{thread}:{window}"`，**不含 session**），因此不是 session 的第二个来源；而
// `WindowID()` 的字符串拼接 + `FormatUint` 每次调用都要分配，`identity()` 在每个出站
// 请求上都要它——现算就把 0 alloc 抬成 ≥1（实测 window 0 时 1 alloc/请求；窗口号更大
// 时 `FormatUint` 可能再 +1；BASE 实测 0）。写入点只有三处：
// `Open`（新线程）、`Step` 的窗口推进、`Step` 的退休（随新状态重算）。
type threadState struct {
	st codexsdk.IdentityState
	// windowID 预计算副本（= st.WindowID()），仅供 identity() 读；随 st 的写入点同步。
	windowID string
}

// ThreadHandle 线程句柄（值语义、可拷贝、不透明）。零值 = 匿名身份。
//
// **拷贝是别名，不是快照**：所有副本共享同一个 `*threadState`，任何一个副本上的
// `Step` 都会改到所有副本看到的状态（T3 评审第 3 条）。这不是缺陷而是设计——协议
// 状态只有一份，池靠租借 CAS 保证同一时刻只有一个持有者能推进它；宿主若把句柄当
// 快照存起来做比较，比较的是"此刻"，不是"当初"。
type ThreadHandle struct{ s *threadState }

// Threads 线程工厂与状态转移的唯一入口（无状态；策略是构造期参数）。
type Threads struct{ policy RotatePolicy }

// NewThreads 按策略构造工厂。所有账号的池共用同一个实例（策略是池的不可变构造参数）。
func NewThreads(p RotatePolicy) *Threads { return &Threads{policy: p} }

// Policy 本工厂的策略（值比较即可判断"策略是否变了"）。
func (t *Threads) Policy() RotatePolicy { return t.policy }

// Open 用账号级 installation + 持久 session 开一条新线程（新线程 UUIDv7、WMax 按
// 策略抽样、turns/window 归零）。
//
// sessionID 是**跨实例的槽位会话**（槽位池经 SlotSessionStore 读到/创建的那一份）：
// 空值由 SDK 的 `NewIdentityStateWithSession` 归一为本地随机持久 session——降级路径与
// "未接 store"的池都落在这里，行为等价于 r8 之前。非空则同一槽位跨实例、跨线程退休
// 共用同一个 session。
//
// **有效 session 在开线程时一次性归一**：SDK 保证 `st.SessionID` 非空（空入参在它
// 内部回退到随机 UUIDv7），所以下面每次重算都读 `st.SessionID`——不存在"空 session"
// 中间态，`installation|thread|thread` 形态也就无从出现（`ThreadKeyOf` 对空 session
// 返回 ""，那会让连接复用与退休全部失效，见 SDK 契约）。
func (t *Threads) Open(installationID, sessionID string) ThreadHandle {
	st := codexsdk.NewIdentityStateWithSession(installationID, sessionID, t.policy.toSDK())
	return ThreadHandle{s: &threadState{st: st, windowID: st.WindowID()}}
}

// Step 推进一次**完成轮**——唯一的状态转移入口。返回被退休的旧线程键（"" = 未退休）。
//
// 调用纪律由会话池保证：只在成功取到 usage、且上游调用已归还之后调用一次；
// 中途超时/断流的请求不得推进（否则窗口计数漂移）。
//
// 两个派生值与 `st` 在**同一个临界点**更新（`windowID` 见 threadState 注释）：窗口推进
// ⇒ 重算；退休 ⇒ 随新线程/新窗口重算。少更新一处，`identity()` 就会发出过期 window_id。
func (t *Threads) Step(h ThreadHandle) string {
	if h.s == nil {
		return ""
	}
	prev := h.s.st
	h.s.st = codexsdk.Step(prev, t.policy.toSDK())
	switch {
	case h.s.st.ThreadID != prev.ThreadID:
		// 退休：返回**旧**线程键（用旧键退役旧线程的空闲连接）。session 不变，
		// 所以新旧键只差 thread 段——传新键就永远摘不掉旧连接。
		h.s.windowID = h.s.st.WindowID()
		return threadKeyOf(prev.InstallationID, prev.SessionID, prev.ThreadID)
	case h.s.st.WindowN != prev.WindowN:
		h.s.windowID = h.s.st.WindowID()
	}
	return ""
}

// Key 连接复用键（installation|session|thread，与 SDK 同构）。宿主只当不透明字符串用：
// 它进 ClientTable 的 idle 索引，解析它没有意义，拼它更是错的。
func (t *Threads) Key(h ThreadHandle) string {
	if h.s == nil {
		return ""
	}
	return threadKeyOf(h.s.st.InstallationID, h.s.st.SessionID, h.s.st.ThreadID)
}

// identity 把句柄组装成一次调用的身份。payload 决定 `Turn.First`——必须是**本次真正
// 发给上游的那一份字节**（与 SDK 用同一份，所以两处判定永远一致）。
//
// 热路径判据：**0 alloc**（`TestThreadIdentityZeroAlloc`）。所以 `WindowID` 读预计算值
// （现算 = 每请求 ≥1 分配），其余字段都是值拷贝。
func (h ThreadHandle) identity(payload []byte) codexsdk.Identity {
	if h.s == nil {
		return codexsdk.Identity{}
	}
	return codexsdk.Identity{
		InstallationID: h.s.st.InstallationID,
		Session: codexsdk.Session{
			// 持久会话（跨实例、跨线程退休不变）：平台面的 `session_id` 与
			// `x-client-request-id` 两头同值，codex 面的 `prompt_cache_key` 也是它。
			SessionID: h.s.st.SessionID,
			ThreadID:  h.s.st.ThreadID,
			WindowID:  h.s.windowID,
		},
		Window: codexsdk.Window{Number: h.s.st.WindowN, ContextID: h.s.st.ContextWindowID},
		Turn:   codexsdk.Turn{First: !codexsdk.AnalyzeConversationInput(payload).FollowUp()},
	}
}

// threadKeyOf 连接复用键：**唯一实现转发**到 `codexsdk.ThreadKeyOf`
// （installation|session|thread）。宿主不复制键推导——槽位路径曾经手抄
// `installation|thread|thread`，session 持久化之后那条抄写与 SDK 的
// `installation|session|thread` 错位，`RetireThread` 永不命中（r8 §2.5）。
//
// 传的必须是**有效** session（`st.SessionID`，恒非空）：SDK 对空 session 返回 ""
// （匿名没有会话语义），那会让连接复用与退休静默失效。
func threadKeyOf(installationID, sessionID, threadID string) string {
	return codexsdk.ThreadKeyOf(installationID, sessionID, threadID)
}
