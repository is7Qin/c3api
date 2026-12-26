// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

// 槽位会话 + 对话粘性 + SIWC 强制认领（spec platform-session-sticky-slots V2/V3/V4/
// V7 的调度器侧判据）。
//
// 分工：池内部语义（批量取用、降级、跨池共享）在 `internal/identitypool`；本文件钉的
// 是**调度器的装配选择**——哪个凭据面进会话簿、亲和键有没有喂给池、store 在什么时机
// 被调用、续期 worker 收谁。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identitypool"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/logx"
)

// slotStoreSpy 计数型槽位会话存储：记录每次批量取用/续期的键（V7 的"池构建一次批量、
// 请求路径零调用、Touch 每 tick 一批"判据）；err 非 nil 时让取用失败（降级臂）。
type slotStoreSpy struct {
	inner identitypool.SlotSessionStore
	err   error

	mu       sync.Mutex
	gets     [][]identitypool.SlotKey
	gotCtx   []bool // 每次 GetOrCreateBatch 的 ctx 是否带期限（"每个 store 调用都有预算"）
	touches  [][]identitypool.SlotKey
	touchErr error
}

func (s *slotStoreSpy) GetOrCreateBatch(ctx context.Context, keys []identitypool.SlotKey) ([]identitypool.SlotSession, error) {
	_, hasDeadline := ctx.Deadline()
	s.mu.Lock()
	s.gets = append(s.gets, append([]identitypool.SlotKey(nil), keys...))
	s.gotCtx = append(s.gotCtx, hasDeadline)
	err, inner := s.err, s.inner
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return inner.GetOrCreateBatch(ctx, keys)
}

func (s *slotStoreSpy) GetOrCreate(ctx context.Context, key identitypool.SlotKey) (identitypool.SlotSession, error) {
	got, err := s.GetOrCreateBatch(ctx, []identitypool.SlotKey{key})
	if err != nil {
		return identitypool.SlotSession{}, err
	}
	if len(got) != 1 {
		return identitypool.SlotSession{}, fmt.Errorf("spy: got %d sessions", len(got))
	}
	return got[0], nil
}

func (s *slotStoreSpy) Touch(ctx context.Context, keys []identitypool.SlotKey) (int, []identitypool.SlotKey, error) {
	s.mu.Lock()
	s.touches = append(s.touches, append([]identitypool.SlotKey(nil), keys...))
	err, inner := s.touchErr, s.inner
	s.mu.Unlock()
	if err != nil {
		return 0, nil, err
	}
	return inner.Touch(ctx, keys)
}

func (s *slotStoreSpy) getBatches() [][]identitypool.SlotKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]identitypool.SlotKey(nil), s.gets...)
}

// deadlineSeen 每次批量取用是否都落在带期限的 ctx 上（"每个 store 调用都有 ctx 预算"）。
func (s *slotStoreSpy) deadlineSeen() []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]bool(nil), s.gotCtx...)
}

func (s *slotStoreSpy) touchBatches() [][]identitypool.SlotKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]identitypool.SlotKey(nil), s.touches...)
}

// newSlotStoreSpy 进程内实现 + 计数（跨用例独立：每个池构建都要看到自己的调用）。
func newSlotStoreSpy() *slotStoreSpy {
	return &slotStoreSpy{inner: sdkbridge.NewMemorySlotSessionStore()}
}

// withSlotStore 给测试 Config 装上 store（其余字段沿用 testCfg）。
func withSlotStore(store identitypool.SlotSessionStore) Config {
	cfg := testCfg()
	cfg.SlotSessions = store
	return cfg
}

// newSchedWithStore 同 newSchedWithCfg，但注入 store 与日志器（告警观测面）。
func newSchedWithStore(t *testing.T, store identitypool.SlotSessionStore, lg *logx.Logger, m *memLoader) *Scheduler {
	t.Helper()
	cfg := testCfg()
	cfg.SlotSessions = store
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, nil, nil)
	require.NoError(t, re.Reload(context.Background()))
	s := New(cfg, m, re, nil, lg, nil, nil)
	require.NoError(t, s.reload(context.Background()))
	wireSources(s, nil, nil)
	s.compileOnce()
	return s
}

// siwcAcc 生产形态的 siwc 账号（空 base_url + 平台面 ext）：与
// `TestSelectSIWCAccount` 同一夹具，用来验证"带对话标识也不进会话簿"。
func siwcAcc(id int64, maxConc int) *domain.Account {
	t := &domain.Template{
		ID: id, Name: "siwc", BaseURL: "",
		CredentialType:   credential.TypeSIWC,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		Models:           []string{"m"},
	}
	a := acc(id, t, maxConc)
	a.Ext = &domain.AccountExt{
		AccountID: id, CredentialType: credential.TypeSIWC,
		CodexAccountID: new("ca-siwc"),
		CodexIdentity:  &domain.CodexIdentity{InstallationID: fmt.Sprintf("inst-siwc-%d", id)},
	}
	return a
}

// oauthAcc 同形态的 codex-oauth 账号（后端面 ⇒ 会话簿可用）。
func oauthAcc(id int64, maxConc int) *domain.Account {
	t := &domain.Template{
		ID: id, Name: "oauth", BaseURL: "",
		CredentialType:   credential.TypeCodexOAuth,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		Models:           []string{"m"},
	}
	a := acc(id, t, maxConc)
	a.Ext = &domain.AccountExt{
		AccountID: id, CredentialType: credential.TypeCodexOAuth,
		CodexAccountID: new("ca-oauth"),
		CodexIdentity:  &domain.CodexIdentity{InstallationID: fmt.Sprintf("inst-oauth-%d", id)},
	}
	return a
}

func TestSIWCEgressByClaimedSlot(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for range 2 {
		s := proxySched(t, newFakeEgressPool(), threeEgresses(siwcAcc(1, 6)))
		pool := s.View().static.identityPools.Lookup(1)
		require.Equal(t, 6, pool.Len())
		var bySlot [6]int64
		for range bySlot {
			sel, err := s.Select(10, resp, "m")
			require.NoError(t, err)
			i := slotIndexOf(pool, handleOf(t, sel).session)
			require.GreaterOrEqual(t, i, 0)
			bySlot[i] = *sel.ProxyID
			sel.Handle.Release()
		}
		require.Equal(t, [6]int64{7, 8, 9, 7, 8, 9}, bySlot)
		exec := Execution{HasAffinity: true, AffinityHash: 5, Conversation: true}
		first := reserveEgress(t, s, resp, "m", exec)
		second := reserveEgress(t, s, resp, "m", exec)
		require.Same(t, pool.Slot(5), handleOf(t, first).session)
		require.Same(t, pool.Slot(0), handleOf(t, second).session)
		require.Equal(t, []int64{9, 7}, []int64{*first.ProxyID, *second.ProxyID})
		first.Handle.Release()
		second.Handle.Release()
	}
}

func TestSIWCEgressIndependentCalls(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, k := range []int{0, 1} {
		s := proxySched(t, newFakeEgressPool(), threeEgresses(siwcAcc(1, k)))
		pool := s.View().static.identityPools.Lookup(1)
		require.Equal(t, k, pool.Len())
		exec := Execution{HasAffinity: true, AffinityHash: 2}
		if k == 1 {
			for range 2 {
				sel := reserveEgress(t, s, resp, "m", exec)
				require.EqualValues(t, 7, *sel.ProxyID)
				sel.Handle.Release()
			}
			// Occupy only the identity slot, without consuming an account permit.
			defer pool.Claim().Release()
		}
		for _, id := range []int64{7, 8, 9} {
			sel := reserveEgress(t, s, resp, "m", exec)
			require.Nil(t, handleOf(t, sel).pool)
			require.Equal(t, k == 1, handleOf(t, sel).session != nil)
			require.Equal(t, id, *sel.ProxyID)
			sel.Handle.Release()
		}
	}
	for _, f := range []domain.RequestFormat{domain.FormatOpenAIImages, domain.FormatOpenAISearch} {
		a := threeEgresses(oauthAcc(1, 1))
		a.Template.SupportedFormats = []domain.RequestFormat{resp, f}
		s := proxySched(t, newFakeEgressPool(), a)
		for _, id := range []int64{7, 8, 9} {
			sel := reserveEgress(t, s, f, "m", Execution{HasAffinity: true, AffinityHash: 2})
			require.Equal(t, id, *sel.ProxyID, "%s has no Responses slot affinity", f)
			sel.Handle.Release()
		}
	}
}

// TestSIWCSelectionNarrowedToSlotPath V2：SIWC + Conversation=true ⇒
// Selection.Conversation=false **且**认领槽位；codex-oauth 同输入 ⇒ true 且不认领；
// 非 codex（api_key）保持 true。
//
// 这是"能力位收窄在选号侧"的核心判据：删掉适配层豁免之后，SIWC 不进会话簿这件事
// 完全由这里保证（否则 SDK 会以 `ErrSIWCProfileUnsupported` 拒绝平台面 + 会话簿）。
func TestSIWCSelectionNarrowedToSlotPath(t *testing.T) {
	t.Run("siwc claims a slot", func(t *testing.T) {
		a := siwcAcc(1, 2)
		s, route := newConversationSched(t, a)
		pool := s.View().static.identityPools.Pools[1]
		require.NotNil(t, pool, "siwc 仍建池（槽位路径）")

		sel := reserveOnce(t, s, route, true)
		require.False(t, sel.Conversation, "siwc 计划身份带对话标识，但凭据面不能参与会话簿")
		handle := handleOf(t, sel)
		require.NotNil(t, handle.session, "Conversation=false ⇒ 必须认领槽位（否则平台面既无会话簿也无持久身份）")
		require.NotNil(t, handle.pool)
		require.True(t, handle.session.Busy(), "认领即独占")
		handle.Release()
		requirePoolIdle(t, pool)
	})

	t.Run("oauth keeps the conversation path", func(t *testing.T) {
		a := oauthAcc(2, 2)
		s, route := newConversationSched(t, a)
		pool := s.View().static.identityPools.Pools[2]
		require.NotNil(t, pool)

		sel := reserveOnce(t, s, route, true)
		require.True(t, sel.Conversation, "codex 后端面仍走会话路径")
		require.Nil(t, handleOf(t, sel).session, "会话路径不认领槽位")
		requirePoolIdle(t, pool)
		sel.Handle.Release()
	})

	t.Run("api_key keeps the plan value", func(t *testing.T) {
		a := acc(3, tpl(3, domain.FormatOpenAIResponses, []string{"m"}), 2)
		s, route := newConversationSched(t, a)
		sel := reserveOnce(t, s, route, true)
		require.True(t, sel.Conversation, "非 codex 通道保持计划原值（本切片只在 codex 通道收窄）")
		require.Nil(t, handleOf(t, sel).session, "非 codex 不认领槽位（本来就没有池）")
		sel.Handle.Release()
	})
}

// slotIndexOf 找会话在池里的位次（-1 = 不在池里）。
func slotIndexOf(pool *identitypool.Pool, s *identitypool.Session) int {
	if s == nil {
		return -1
	}
	for i := range pool.Len() {
		if pool.Slot(i) == s {
			return i
		}
	}
	return -1
}

// TestAffinityClaimsSameSlot V3：同一 affinity 串行两次（释放后）⇒ 同槽位；两个
// `hash % K` 不同的 affinity ⇒ 不同槽位。
func TestAffinityClaimsSameSlot(t *testing.T) {
	a := codexAcc(1, domain.FormatOpenAIResponses, "m", 4, "inst-1")
	s, route := newConversationSched(t, a)
	pool := s.View().static.identityPools.Pools[1]
	require.NotNil(t, pool)
	require.Equal(t, 4, pool.Len())

	reserve := func(hash uint64, has bool) *Selection {
		t.Helper()
		plan, err := s.NewAttemptPlan(AttemptPlanIdentity{RequestID: "r"}, route, Execution{AffinityHash: hash, HasAffinity: has}, Eligibility{})
		require.NoError(t, err)
		require.False(t, plan.affinitySet, "this decision has no ring; slot intent still applies")
		sel, _, err := s.ReserveAttempt(&plan)
		require.NoError(t, err)
		return sel
	}

	const h = uint64(12345)
	first := reserve(h, true)
	firstIdx := slotIndexOf(pool, handleOf(t, first).session)
	require.GreaterOrEqual(t, firstIdx, 0)
	first.Handle.Release()

	second := reserve(h, true)
	require.Equal(t, firstIdx, slotIndexOf(pool, handleOf(t, second).session),
		"同 affinity ⇒ 从同一槽位起找 ⇒ 同槽位")
	second.Handle.Release()

	// 两个起点不同的 hash（K=4：0%4=0、1%4=1）。
	h1, h2 := uint64(0), uint64(1)
	require.NotEqual(t, h1%4, h2%4)
	s1 := reserve(h1, true)
	s2 := reserve(h2, true)
	require.Equal(t, int(h1%4), slotIndexOf(pool, handleOf(t, s1).session))
	require.Equal(t, int(h2%4), slotIndexOf(pool, handleOf(t, s2).session))
	s1.Handle.Release()
	s2.Handle.Release()

	// 无亲和：走旋转游标（不保证位次，但必须认领到池内会话）。
	s3 := reserve(0, false)
	require.GreaterOrEqual(t, slotIndexOf(pool, handleOf(t, s3).session), 0)
	s3.Handle.Release()
	for range 2 {
		zero := reserve(0, true)
		require.Same(t, pool.Slot(0), handleOf(t, zero).session, "zero hash is not absent affinity")
		zero.Handle.Release()
	}
}

// TestAffinityBusyFallsBackToOtherSlot V3b：同 affinity 两请求并发 ⇒ 第二个顺延到其它
// 空闲槽位（不串槽、不失败）；K 全被同 affinity 占满后才走既有兜底。
func TestAffinityBusyFallsBackToOtherSlot(t *testing.T) {
	a := codexAcc(1, domain.FormatOpenAIResponses, "m", 2, "inst-1")
	s, route := newConversationSched(t, a)
	pool := s.View().static.identityPools.Pools[1]
	require.Equal(t, 2, pool.Len())

	const h = uint64(0)
	held := reserveOnceAffinity(t, s, route, h)
	heldIdx := slotIndexOf(pool, handleOf(t, held).session)
	require.Equal(t, 0, heldIdx, "起点 = 0")

	next := reserveOnceAffinity(t, s, route, h)
	nextIdx := slotIndexOf(pool, handleOf(t, next).session)
	require.NotEqual(t, heldIdx, nextIdx, "亲和槽位忙 ⇒ 顺延到另一空闲槽位（不串槽）")
	require.NotNil(t, handleOf(t, next).pool, "顺延仍是池内会话（不是临时身份）")

	// 注意：**不再**断言第三笔"全忙 ⇒ 临时身份"。并发门保证在途 ≤ K（= 2），所以
	// 第三笔在 predicate 阶段就被拒 ⇒ `ErrAttemptsExhausted`，槽位全忙状态在本层不可
	// 达。兜底临时身份的判据在 `TestClaimCodexSessionOnlyCodexAndFallback`（直接调
	// claimCodexSession，绕过并发门）。
	held.Handle.Release()
	next.Handle.Release()
	requirePoolIdle(t, pool)
}

// reserveOnceAffinity 带亲和键预留一次。
func reserveOnceAffinity(t *testing.T, s *Scheduler, route RouteRef, hash uint64) *Selection {
	t.Helper()
	plan, err := s.NewAttemptPlan(AttemptPlanIdentity{RequestID: "r"}, route, Execution{AffinityHash: hash, HasAffinity: true}, Eligibility{})
	require.NoError(t, err)
	sel, _, err := s.ReserveAttempt(&plan)
	require.NoError(t, err)
	return sel
}

// TestSlotSessionsBuiltOncePerReload V7：池构建走一次性批量（≤1000 键/批），请求
// 路径**零** store 调用，无关重载复用旧池不重读。
func TestSlotSessionsBuiltOncePerReload(t *testing.T) {
	spy := newSlotStoreSpy()
	a := codexAcc(1, domain.FormatOpenAIResponses, "m", 3, "inst-1")
	s := newSchedWithCfg(t, withSlotStore(spy), newMemLoader(map[int64][]*domain.Account{10: {a}}))
	route := RouteRefFor(10, string(domain.FormatOpenAIResponses), "m")
	publishAttemptDecision(s, route, &RouteDecision{Primary: ccPrimary(1)})

	batches := spy.getBatches()
	require.Len(t, batches, 1, "一次 reload 一次批量取用")
	require.Len(t, batches[0], 3, "批次覆盖全部槽位")
	require.Equal(t, identitypool.SlotKey{InstallationID: "inst-1", Slot: 0}, batches[0][0])

	// 请求路径：认领/归还/预留全部零 store 调用。
	for range 4 {
		sel, err := s.Select(10, domain.FormatOpenAIResponses, "m")
		require.NoError(t, err)
		sel.Handle.Release()
	}
	sel := reserveOnceAffinity(t, s, route, 7)
	sel.Handle.Release()
	require.Len(t, spy.getBatches(), 1, "请求路径零 store 调用（选号 100% 本地）")

	// 每个 store 调用都落在**带期限**的 ctx 上（reloadLocked 在临界区入口派生一次
	// batchStageTimeout；无预算的 Background 会把 publisher.mu 钉死）。
	for i, ok := range spy.deadlineSeen() {
		require.True(t, ok, "第 %d 次 store 调用缺 ctx 期限（§2.1 的预算纪律）", i)
	}

	// 无关重载：容量/安装/策略都没变 ⇒ 复用旧池，一条 store 调用都不发。
	require.NoError(t, s.reload(context.Background()))
	require.Len(t, spy.getBatches(), 1, "复用路径不重读 store")

	// 组级失效走另一条装配路径（invalidate_one → buildIdentityPools）：它复用批次
	// 已有的 batchStageTimeout，不再叠加新预算，但**仍然是带期限的 ctx**（需建池时才读）。
	s.cfg.RotatePolicy = identitypool.Policy{Lo: 1, Hi: 2} // 策略变化 ⇒ 全槽位重建
	s.InvalidateGroups([]int64{10})
	require.Len(t, spy.getBatches(), 2, "策略变化 ⇒ 组级路径也读一次 store")
	require.True(t, spy.deadlineSeen()[1], "组级失效路径的 store 调用同样带期限")
}

// TestSlotSessionStoreFailureWarnsPerAccount V6（装配期）：store 故障 ⇒ 请求照常
// （本地随机 session），按账号 1/min warn。
func TestSlotSessionStoreFailureWarnsPerAccount(t *testing.T) {
	spy := newSlotStoreSpy()
	spy.err = errors.New("redis down")
	lg, path := newWarnLogger(t)
	a := codexAcc(1, domain.FormatOpenAIResponses, "m", 2, "inst-1")
	s := newSchedWithStore(t, spy, lg, newMemLoader(map[int64][]*domain.Account{10: {a}}))
	route := RouteRefFor(10, string(domain.FormatOpenAIResponses), "m")
	publishAttemptDecision(s, route, &RouteDecision{Primary: ccPrimary(1)})

	sel, err := s.Select(10, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err, "构建期 store 故障不得让选号失败")
	handle := handleOf(t, sel)
	require.NotNil(t, handle.session, "降级仍认领池内会话（本地随机持久 session）")
	require.NotEmpty(t, handle.session.Key(), "降级路径连接键非空")
	sel.Handle.Release()

	// 1/min 限频：同一账号的 K 个槽位失败只记一次时间戳（表里一格）。
	s.slotWarn.mu.Lock()
	last, seen := s.slotWarn.fail[1]
	s.slotWarn.mu.Unlock()
	require.True(t, seen, "store 失败必须记账（warn 门的正控）")
	require.False(t, last.IsZero())

	// 恰好一条 WARN（K=2 个槽位失败，按账号限频），文案带账号与槽位。
	lines := warnLines(t, lg, path)
	var failLines []string
	for _, ln := range lines {
		if strings.Contains(ln, "slot session store unavailable") {
			failLines = append(failLines, ln)
		}
	}
	require.Len(t, failLines, 1, "按账号 1/min 限频：K 条槽位失败只留一条 WARN：%v", lines)
	require.Contains(t, failLines[0], `"account_id":1`)
}

// TestUnknownInstallationWarnsOnce V6 退化账号：installation 为空 ⇒ 只 warn 一次、
// 池照建、session 非空；续期 worker 不收集它（每小时 warn 是噪音）。
func TestUnknownInstallationWarnsOnce(t *testing.T) {
	spy := newSlotStoreSpy()
	lg, path := newWarnLogger(t)
	a := codexAcc(1, domain.FormatOpenAIResponses, "m", 2, "") // 无 installation
	s := newSchedWithStore(t, spy, lg, newMemLoader(map[int64][]*domain.Account{10: {a}}))

	require.Empty(t, spy.getBatches(), "空 installation ⇒ 不接 store")
	s.slotWarn.mu.Lock()
	_, warned := s.slotWarn.once[1]
	s.slotWarn.mu.Unlock()
	require.True(t, warned, "退化账号必须一次性告警")

	// 告警文案带账号（一次性语义的观测面）。
	var noInst []string
	for _, ln := range warnLines(t, lg, path) {
		if strings.Contains(ln, "no installation id") {
			noInst = append(noInst, ln)
		}
	}
	require.Len(t, noInst, 1, "退化账号只告警一次：%v", noInst)

	// 再次 reload：告警不重复（表里仍只有一格，且池仍可认领）。
	require.NoError(t, s.reload(context.Background()))
	require.Len(t, warnLines(t, lg, path), 1, "第二次 reload 不得重复告警")
	pool := s.View().static.identityPools.Pools[1]
	require.NotNil(t, pool)
	require.NotNil(t, pool.Claim(), "退化账号池照建、照常认领")
	require.Empty(t, spy.getBatches())

	w := NewSlotSessionWorker(s, spy, nil)
	require.Empty(t, w.collect(), "续期 worker 不收集空 installation 的池")
}

// TestSlotSessionWorkerTouchesEveryHour V7：续期周期是 1h 常量、`tick(ctx)` 可直调、
// 每批 ≤1000 键、只收集有 installation 的池；Touch 失败只记账不阻塞。
func TestSlotSessionWorkerTouchesEveryHour(t *testing.T) {
	require.Equal(t, time.Hour, slotSessionTouchInterval, "续期周期是 1h（相对 24h TTL 有 24 次余量）")
	require.Equal(t, 1000, slotSessionTouchBatch, "单批键上限 ≤1000")
	require.Equal(t, identitypool.SlotSessionBatch, slotSessionTouchBatch,
		"单批上限与池构建的批量取用是**同一个**常量（F6：两处各写一个数字必然漂）")

	spy := newSlotStoreSpy()
	// 两个账号：一个正常（K=2），一个退化（空 installation，K=1）。
	good := codexAcc(1, domain.FormatOpenAIResponses, "m", 2, "inst-good")
	degraded := codexAcc(2, domain.FormatOpenAIResponses, "m", 1, "")
	s := newSchedWithCfg(t, withSlotStore(spy), newMemLoader(map[int64][]*domain.Account{10: {good, degraded}}))

	w := NewSlotSessionWorker(s, spy, nil)
	w.now = func() time.Time { return time.Date(2026, 12, 16, 4, 0, 0, 0, time.UTC) }

	require.Equal(t, "slot-session-touch", w.Name())
	w.tick(context.Background())
	batches := spy.touchBatches()
	require.Len(t, batches, 1, "一次 tick 一次批量 Touch")
	require.Len(t, batches[0], 2, "只收集有 installation 的池（2 个槽位）")
	for _, k := range batches[0] {
		require.Equal(t, "inst-good", k.InstallationID, "退化账号不参与续期")
	}
	stats, ok := w.Stats().(slotSessionTouchStats)
	require.True(t, ok)
	require.True(t, stats.LastTickOk)
	require.Equal(t, int64(2), stats.TrackedKeys)
	require.Equal(t, int64(2), stats.Renewed, "首次 Touch 命中的就是刚创建的键")
	require.Zero(t, stats.Missing)

	// Touch 失败：只记账 + 不 panic，下一 tick 可重投。
	spy.mu.Lock()
	spy.touchErr = errors.New("redis down")
	spy.mu.Unlock()
	w.tick(context.Background())
	stats = w.Stats().(slotSessionTouchStats)
	require.False(t, stats.LastTickOk)
	require.Equal(t, int64(1), stats.ConsecutiveErrors)

	// 恢复：清错误态。
	spy.mu.Lock()
	spy.touchErr = nil
	spy.mu.Unlock()
	w.tick(context.Background())
	stats = w.Stats().(slotSessionTouchStats)
	require.True(t, stats.LastTickOk)
	require.Zero(t, stats.ConsecutiveErrors)
	require.Len(t, spy.touchBatches(), 3, "每 tick 恰一批")
}

// TestSlotSessionWorkerSplitsAndWarnsMissing V7/V6：大池分批（**恰两批 1000 + 24**，每批
// ≤`slotSessionTouchBatch`）；缺键按账号 1/min 限频（同一 tick 内同账号多条缺键只一条
// warn 时间戳）。
//
// 两个 spy 各管一件事：`spy` 建池（键写进它自己的内存 store），`touchSpy` 是**另一份**
// 空 store ⇒ 每个键都 missing。这样一次 tick 同时暴露"分了没分批"与"缺键告警"。
// 分批是本用例的**主判据**：`Touch` 改成一次性投全部键（单批）时这里会读到 1 批 1024 键。
func TestSlotSessionWorkerSplitsAndWarnsMissing(t *testing.T) {
	spy := newSlotStoreSpy()
	// K=1024（上界）⇒ 两批（与 identitypool.SlotSessionBatch 的分片纪律同源）。
	a := codexAcc(1, domain.FormatOpenAIResponses, "m", identitypool.MaxSlots, "inst-big")
	s := newSchedWithCfg(t, withSlotStore(spy), newMemLoader(map[int64][]*domain.Account{10: {a}}))

	touchSpy := &slotStoreSpy{inner: sdkbridge.NewMemorySlotSessionStore()}
	lg, path := newWarnLogger(t)
	// 用独立 store 造"全部键都不存在"的最坏形态：Touch 返回所有键为 missing。
	w := NewSlotSessionWorker(s, touchSpy, lg)
	require.Equal(t, identitypool.MaxSlots, len(w.collect()))
	w.now = func() time.Time { return time.Date(2026, 12, 16, 4, 0, 0, 0, time.UTC) }
	w.tick(context.Background())
	stats := w.Stats().(slotSessionTouchStats)
	require.Equal(t, int64(identitypool.MaxSlots), stats.Missing, "空 store ⇒ 全部键未命中")
	require.Equal(t, int64(identitypool.MaxSlots), stats.TrackedKeys)

	// 分批判据：K=MaxSlots(1024) ⇒ 恰 2 批，1000 + 24；每批都不超过单批上限。
	batches := touchSpy.touchBatches()
	lens := make([]int, len(batches))
	for i, b := range batches {
		lens[i] = len(b)
	}
	require.Len(t, batches, 2, "K=1024 ⇒ 恰两批（1000 + 24），单批即红（实测各批长度=%v）", lens)
	require.Len(t, batches[0], slotSessionTouchBatch, "第一批取满单批上限")
	require.Len(t, batches[1], identitypool.MaxSlots-slotSessionTouchBatch, "余数进第二批")
	seen := make(map[identitypool.SlotKey]int, identitypool.MaxSlots)
	for i, b := range batches {
		require.LessOrEqual(t, len(b), slotSessionTouchBatch, "第 %d 批超过单批上限", i)
		for _, k := range b {
			require.Equal(t, "inst-big", k.InstallationID, "退化账号不参与续期")
			seen[k]++
		}
	}
	require.Len(t, seen, identitypool.MaxSlots, "两批合起来覆盖全部槽位键")
	for k, n := range seen {
		require.Equal(t, 1, n, "键 %v 在两批里重复投递（分批边界算错了）", k)
	}

	// 1024 个 missing 键只产生**一次**账号级 warn 记账（1/min 限频，跨批共享同一张表）。
	w.mu.Lock()
	require.Len(t, w.warn, 1, "同账号的 K 条缺键在限频表里只占一格")
	w.mu.Unlock()
	lines := warnLines(t, lg, path)
	var missLines []string
	for _, ln := range lines {
		if strings.Contains(ln, "slot session key missing") {
			missLines = append(missLines, ln)
		}
	}
	require.Len(t, missLines, 1, "同账号 1024 条缺键只留一条 WARN：%d 行", len(lines))
	require.Contains(t, missLines[0], `"account_id":1`)
	require.Contains(t, missLines[0], `"installation_id":"inst-big"`)
}

// TestSlotSessionWorkerEmptyTickIsOk V7（F7）：没有可续期的池（本实例没有 codex 账号 /
// 池全是空 installation）时，tick 仍然是**成功**的——`last_tick_ok` 为 true、三个计数
// 为 0，且前一次失败态被清零。
//
// 为什么是判据而不是口味：`last_tick_ok` 是 `/ops/workers` 的红灯位。空 tick 早退而
// 不记 `lastTickA` 时，无池部署的这条会**永久红**——红灯本该表示"续期坏了"，不是
// "这里没有可续期的东西"（与 concsync 的"空 tick 也记 ok"同款）。
func TestSlotSessionWorkerEmptyTickIsOk(t *testing.T) {
	// api_key 账号不建 codex 池 ⇒ 视图里没有可续期的槽位键。
	a := acc(1, tpl(1, domain.FormatOpenAIResponses, []string{"m"}), 2)
	s := newSchedWithCfg(t, withSlotStore(newSlotStoreSpy()), newMemLoader(map[int64][]*domain.Account{10: {a}}))
	w := NewSlotSessionWorker(s, newSlotStoreSpy(), nil)
	require.Empty(t, w.collect(), "没有 codex 池 ⇒ 收集为空")
	w.now = func() time.Time { return time.Date(2026, 12, 16, 4, 0, 0, 0, time.UTC) }
	w.errs.Store(1) // 先欠一次失败态：成功语义必须把它清零

	w.tick(context.Background())
	stats := w.Stats().(slotSessionTouchStats)
	require.True(t, stats.LastTickOk, "空 tick 是成功 tick（否则无池部署在 /ops/workers 永久红灯）")
	require.Zero(t, stats.ConsecutiveErrors, "空 tick 清零连续失败")
	require.Zero(t, stats.TrackedKeys)
	require.Zero(t, stats.Renewed)
	require.Zero(t, stats.Missing)
}

// TestSlotSessionWorkerNilStoreIsNoop 未装配 store 是**合法装配**：Start 空转、tick
// no-op、Close 未 Start 也安全。
func TestSlotSessionWorkerNilStoreIsNoop(t *testing.T) {
	a := codexAcc(1, domain.FormatOpenAIResponses, "m", 2, "inst-1")
	s := newSched(t, newMemLoader(map[int64][]*domain.Account{10: {a}}))
	w := NewSlotSessionWorker(s, nil, nil)
	require.NoError(t, w.Start(context.Background()))
	require.NoError(t, w.Close(context.Background()))
	w.tick(context.Background())
	// 未装配 store = 这个 worker 没有续期义务，它连 tick 都不跑（Start 直接返回）⇒
	// 不写 lastTickA：`last_tick_ok=false` 在这里是"从未运行"的如实读数，不是红灯。
	require.False(t, w.Stats().(slotSessionTouchStats).LastTickOk)
}
