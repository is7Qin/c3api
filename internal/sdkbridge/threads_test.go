// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"testing"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/testsupport/racetest"
)

// 线程状态的**唯一**验收面（T3 从 scheduler 搬来）。
//
// 为什么必须在这里：`Turns` / `WindowN` / `NextWindowAt` / `WMax` 是 SDK 的协议状态，
// 宿主看不到也不该看到。改造前这些断言写在 scheduler 的用例里（它们读 session.st），
// 那是"测试把边界凿穿"的典型——搬进来之后，宿主的用例只能观测两件事：线程键变没变、
// 退休键交没交给池。这两件事恰好就是它们真正要保护的行为。

func testThreads(p RotatePolicy) *Threads { return NewThreads(p) }

// TestThreadOpenFieldsIdentity 新线程的四元组：session 是**持久**会话（与 thread 不同
// 且跨 step 不变）、窗口从 0 起、first 由 payload 判定、不带 turn-state。
func TestThreadOpenFieldsIdentity(t *testing.T) {
	th := testThreads(RotatePolicy{})
	h := th.Open("inst-a", "")
	require.NotEmpty(t, th.Key(h))

	payload := []byte(`{"model":"m","input":[{"role":"user","content":"hi"}]}`)
	id := h.identity(payload)
	require.Equal(t, "inst-a", id.InstallationID, "installation 取会话（账号级稳定项）")
	require.True(t, codexsdk.IsSlotSessionID(id.Session.SessionID),
		"空 session 入参 ⇒ 本地随机**持久** session（UUIDv7，非空）：%q", id.Session.SessionID)
	require.NotEqual(t, id.Session.ThreadID, id.Session.SessionID,
		"session 与 thread 是两个身份（槽位路径的根线程语义已经不成立）")
	require.NotEmpty(t, id.Session.ThreadID)
	require.Equal(t, id.Session.ThreadID+":0", id.Session.WindowID, "windowID = thread:0")
	require.Equal(t, uint64(0), id.Window.Number)
	require.NotEmpty(t, id.Window.ContextID)
	require.True(t, id.Turn.First, "首轮请求")
	require.Empty(t, id.Turn.State, "槽位路径不带 turn-state")
	require.Nil(t, id.Sink, "槽位路径不捕获 turn-state")

	// 同一线程、同一 payload ⇒ 除 Turn.First 外完全一致（字段拷贝，零重算）。
	require.Equal(t, !h.identity([]byte(`{"model":"m","input":[{"role":"user","content":"hi"},{"role":"assistant","content":"a"},{"role":"user","content":"next"}]}`)).Turn.First,
		false, "续轮不是 first")
}

// TestThreadIdentityZeroAlloc V7：`identity()` 在请求热路径上（每个出站调用一次）必须
// **0 alloc**。
//
// 为什么必须有用例：`WindowID()` = `ThreadID + ":" + FormatUint(WindowN)`（拼接 + 整数
// 转字符串，实测 window 0 时 1 alloc/请求），现算就把这条路径从 BASE 的 0 抬起来；
// r9 §2.2 因此允许
// `threadState.windowID` 预计算。用例同时钉住"预计算副本与 `st` 在三个写入点同步"
// （Open / 窗口推进 / 退休）——副本漏更新的症状是发出过期 window_id，比多 2 次分配更坏。
//
// 判据写法照 `racetest` 纪律：分配**次数**与插桩无关，两种模式都可断言；这里只有次数，
// 所以 race 下也断言（race 若真漂了，放宽点在这里显式记一笔）。
func TestThreadIdentityZeroAlloc(t *testing.T) {
	th := testThreads(RotatePolicy{WMaxLo: 2, WMaxHi: 2})
	h := th.Open("inst-alloc", "")
	payload := []byte(`{"model":"m","input":[{"role":"user","content":"hi"}]}`)

	require.Equal(t, h.s.st.WindowID(), h.identity(nil).Session.WindowID, "Open 之后副本与 st 同步")
	// 窗口推进与退休都必须刷新副本（同一线程内 window 变 ⇒ 值变；退休 ⇒ 新线程 + 窗口 0）。
	seenWindowAdvance := false
	window0 := h.identity(nil).Session.WindowID
	retired := ""
	for i := 0; i < 500 && retired == ""; i++ {
		retired = th.Step(h)
		require.Equal(t, h.s.st.WindowID(), h.identity(nil).Session.WindowID,
			"第 %d 次 step 之后 windowID 副本必须与 st 同步", i)
		if h.identity(nil).Session.WindowID != window0 {
			seenWindowAdvance = true
		}
	}
	require.True(t, seenWindowAdvance, "窗口推进必须换 windowID（否则上面的同步断言是空转）")
	require.NotEmpty(t, retired, "WMax=2 ⇒ 500 次 step 内必然退休")

	allocs := testing.AllocsPerRun(1000, func() { _ = h.identity(payload) })
	t.Logf("identity()：%v allocs/op（race=%v）", allocs, racetest.Enabled)
	require.Zero(t, allocs, "identity() 必须 0 alloc：windowID 读预计算值（现算 = 每请求 ≥1）")
}

// TestThreadOpenUsesGivenSession 注入的持久 session 是**唯一**会话源：身份与连接键都
// 读它，线程退休也不改它（r8 §2.2）。
func TestThreadOpenUsesGivenSession(t *testing.T) {
	const sid = "0192f5a1-0000-7000-8000-000000000001"
	th := testThreads(RotatePolicy{WMaxLo: 1, WMaxHi: 1})
	h := th.Open("inst-s", sid)
	require.Equal(t, sid, h.identity(nil).Session.SessionID, "身份里的 session = 注入值")
	require.Contains(t, th.Key(h), "inst-s|"+sid+"|", "连接键 = installation|session|thread")

	// 线程退休（WMax=1 ⇒ 第一步就换线程）：session 不变，只有 thread 段换新。
	oldKey := th.Key(h)
	oldThread := h.identity(nil).Session.ThreadID
	retired := ""
	for i := 0; i < 200 && retired == ""; i++ {
		retired = th.Step(h)
	}
	require.NotEmpty(t, retired, "WMax=1 ⇒ 必然退休")
	require.Equal(t, oldKey, retired, "退休返回**旧**键（用旧键退役旧线程的空闲连接）")
	require.Equal(t, sid, h.identity(nil).Session.SessionID, "session 跨线程退休不变")
	require.NotEqual(t, oldThread, h.identity(nil).Session.ThreadID, "thread 换新")
	require.NotEqual(t, oldKey, th.Key(h), "连接键随 thread 换新")
}

// TestThreadKeyMatchesSDK 连接键与 SDK 的 `ThreadKeyOf` 逐字节一致（键推导只有一份），
// 且空 session 入参也给出**非空**键（降级路径的池仍要能退休）。
func TestThreadKeyMatchesSDK(t *testing.T) {
	th := testThreads(RotatePolicy{})
	for _, sid := range []string{"", "0192f5a1-0000-7000-8000-0000000000aa"} {
		h := th.Open("inst-k", sid)
		id := h.identity(nil)
		require.Equal(t, codexsdk.ThreadKeyOf("inst-k", id.Session.SessionID, id.Session.ThreadID), th.Key(h),
			"连接键必须与 SDK 同构（宿主不复制推导）")
		require.NotEmpty(t, th.Key(h), "session 恒非空 ⇒ 连接键恒非空")
	}
	// 空 session 入参的退休臂：旧键非空（V8 的空 session 入参补充）。
	th2 := testThreads(RotatePolicy{WMaxLo: 1, WMaxHi: 1})
	h2 := th2.Open("inst-z", "")
	oldKey := th2.Key(h2)
	require.NotEmpty(t, oldKey)
	oldThread := h2.identity(nil).Session.ThreadID
	retired := ""
	for i := 0; i < 200 && retired == ""; i++ {
		retired = th2.Step(h2)
	}
	require.NotEmpty(t, retired, "WMax=1 ⇒ 必然退休")
	require.Equal(t, oldKey, retired, "空 session 入参也必须能用旧键退休")
	require.NotEqual(t, oldKey, th2.Key(h2), "退休后连接键换新")
	require.NotEqual(t, oldThread, h2.identity(nil).Session.ThreadID, "退休后线程换新")
	require.NotContains(t, th2.Key(h2), "inst-z|"+h2.identity(nil).Session.ThreadID+"|"+h2.identity(nil).Session.ThreadID,
		"installation|thread|thread 形态在 r8 下不存在")
}

// TestThreadStepAdvancesWindowWithoutRetire 窗口内 step 不换线程；跨窗口换 windowID
// 但线程键不变；达到 WMax 才退休并换线程。
func TestThreadStepAdvancesWindowWithoutRetire(t *testing.T) {
	// WMax=2：每线程活 2 个窗口。windowSpan 由 (threadID, windowIndex) 确定性派生，
	// 所以"多少次 step 跨一个窗口"可算但不必写死——用"窗口号是否变"驱动循环。
	th := testThreads(RotatePolicy{WMaxLo: 2, WMaxHi: 2})
	h := th.Open("inst-b", "")
	key0 := th.Key(h)

	window0 := h.identity(nil).Session.WindowID
	seenWindowAdvance := false
	retired := ""
	for i := 0; i < 200 && retired == ""; i++ {
		retired = th.Step(h)
		if !seenWindowAdvance && th.Key(h) == key0 && h.identity(nil).Session.WindowID != window0 {
			seenWindowAdvance = true
		}
	}
	require.True(t, seenWindowAdvance, "窗口推进必须换 windowID 但不换线程")
	require.NotEmpty(t, retired, "WMax=2 ⇒ 200 次 step 内必然退休")
	require.Equal(t, key0, retired, "退休返回的是**旧**线程键")
	require.NotEqual(t, key0, th.Key(h), "退休后线程键换新")
	require.Equal(t, h.identity(nil).Session.ThreadID+":0", h.identity(nil).Session.WindowID,
		"退休后窗口从 0 起")
	require.True(t, h.identity(nil).Turn.First, "新线程上仍然是首轮标记（由 payload 决定，与线程无关）")
}

// TestThreadNoRetireWhenWMaxZero WMaxHi=0 ⇒ 永不退休（线程不换），step 只推进窗口。
func TestThreadNoRetireWhenWMaxZero(t *testing.T) {
	th := testThreads(RotatePolicy{})
	h := th.Open("inst-c", "")
	key := th.Key(h)
	for i := 0; i < 500; i++ {
		require.Empty(t, th.Step(h), "WMaxHi=0 时不得退休")
	}
	require.Equal(t, key, th.Key(h))
}

// TestThreadHandleZeroValueIsAnonymous 零值句柄 = 匿名身份（无会话的 codex 请求）。
func TestThreadHandleZeroValueIsAnonymous(t *testing.T) {
	var h ThreadHandle
	require.Zero(t, h.identity(nil))
	require.Empty(t, testThreads(RotatePolicy{}).Key(h))
	require.Empty(t, testThreads(RotatePolicy{}).Step(h), "零值句柄 step 是 no-op")
}

// TestThreadsPolicyRoundTrip 策略是值类型：相等比较即"策略没变"（resize 判据）。
//
// 本包**不提供默认值**（P5-2b）：策略的所有者是会话池，默认值随所有权一起搬走，
// 曾在这里的那条默认值断言也随之搬到 identitypool——默认值只有一处可读，本文件
// 不再替它作证。
func TestThreadsPolicyRoundTrip(t *testing.T) {
	p := RotatePolicy{WMaxLo: 3, WMaxHi: 9}
	require.Equal(t, p, NewThreads(p).Policy())
	require.NotEqual(t, p, NewThreads(RotatePolicy{WMaxLo: 3, WMaxHi: 8}).Policy())
}
