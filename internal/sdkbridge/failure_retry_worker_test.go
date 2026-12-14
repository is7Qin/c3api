// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/storeerr"
)

// TestFailureRetryWorkerLifecycle verifies the retry loop runs under the
// managed worker contract: Start eagerly owns the loop, Close cancels and
// joins the worker.GoLoop completion channel before returning (bounded by
// ctx), and post-shutdown enqueues are dropped without panic.
func TestFailureRetryWorkerLifecycle(t *testing.T) {
	ResetFailureRetryForTest()
	defer ResetFailureRetryForTest()

	w := NewFailureRetryWorker(nil)
	require.Equal(t, "sdk-failure-retry", w.Name())

	require.NoError(t, w.Start(context.Background()))
	w.mu.Lock()
	q, ctxLive := w.queue, w.ctx
	w.mu.Unlock()
	require.NotNil(t, q, "Start must own the retry queue")
	require.NotNil(t, ctxLive, "Start must own the retry context")
	require.NoError(t, ctxLive.Err())

	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, w.Close(closeCtx), "Close must join the retry loop within budget")

	w.mu.Lock()
	done := w.done
	w.mu.Unlock()
	require.NotNil(t, done)
	select {
	case <-done:
	default:
		require.FailNow(t, "retry loop completion channel not joined by Close")
	}
	require.ErrorIs(t, ctxLive.Err(), context.Canceled)

	// post-shutdown enqueue must be a safe no-op
	require.NotPanics(t, func() {
		enqueueFailureRetry(FailureDeps{}, 1, "fp", 1, 1, "reason", domain.FailureSourceSDK)
	})
}

// TestFailureRetryWorkerCloseWithoutStartSafe: Close before Start and repeated
// Close must be safe (worker.Worker contract).
func TestFailureRetryWorkerCloseWithoutStartSafe(t *testing.T) {
	ResetFailureRetryForTest()
	defer ResetFailureRetryForTest()

	w := NewFailureRetryWorker(nil)
	require.NoError(t, w.Close(context.Background()))
	require.NoError(t, w.Close(context.Background()))

	require.NoError(t, w.Start(context.Background()))
	require.NoError(t, w.Close(context.Background()))
	require.NoError(t, w.Close(context.Background()))
}

// TestFailureRetryWorkerCloseJoinsBackoffGoroutine（blocker：managed lifecycle
// 的完整语义 = Close 返回 ⇒ 无存活 retry goroutine）：backoff 重投 goroutine
// 曾以裸 `go` 起、Close 只 join 主循环——脱管窗口 + 违反 worker 监督契约。
// 重投体对取消即时响应，时间差不可靠，故用 join 组本身做确定性判据：
// (1) 真实 requeueWithBackoff 必须在 join 组内登记（现实现裸 go 不登记，
// Wait 立即可过——有界 watchdog 反向断言）；
// (2) join 组未排空时 Close 必须阻塞至预算耗尽返回 ctx.Err()（现实现无视
// join 组秒回 nil）。
func TestFailureRetryWorkerCloseJoinsBackoffGoroutine(t *testing.T) {
	ResetFailureRetryForTest()
	defer ResetFailureRetryForTest()

	w := NewFailureRetryWorker(nil)
	require.NoError(t, w.Start(context.Background()))

	// 前序测试会改写全局 backoff 旋钮且不还原——本测试自钉双值（backoff 必须
	// 大于 watchdog 探测窗，max 不得把 backoff 截回去）。
	oldBackoff, oldMax := w.backoff, w.maxBackoff
	w.backoff = 300 * time.Millisecond
	w.maxBackoff = 5 * time.Second
	t.Cleanup(func() { w.backoff, w.maxBackoff = oldBackoff, oldMax })

	w.requeueWithBackoff(failureRetryTask{accountID: 1, fingerprint: "fp", identityRevision: 1,
		source: domain.FailureSourceSDK})
	waited := make(chan struct{})
	go func() { w.wg.Wait(); close(waited) }()
	select {
	case <-waited:
		require.FailNow(t, "requeueWithBackoff must track its goroutine in the join group")
	case <-time.After(100 * time.Millisecond):
	}

	// 模拟一条尚未结束的在途重投（与真实 goroutine 同一 join 组）。
	var once sync.Once
	release := func() { once.Do(w.wg.Done) }
	defer release()
	w.wg.Add(1)
	closeCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, w.Close(closeCtx), context.DeadlineExceeded,
		"Close must join in-flight backoff requeue goroutines before returning")
	release()
	require.NoError(t, w.Close(context.Background()),
		"Close must complete once the join group drains")
}

// sourceRecordingStore 记录**每次** FailAccountCAS 收到的 `failure_source`：
// 主链一次 + 重试车道一次，两处必须同值。
//
// failFirst 让第一次 CAS 以瞬时错误失败（触发入队），第二次成功并关闭 retried
// ——重试车道的推进由 channel 通知，不用墙钟等待（仓库纪律：不许 sleep 掩盖竞态）。
type sourceRecordingStore struct {
	mu        sync.Mutex
	acct      *domain.Account
	sources   []string
	failFirst bool
	retried   chan struct{}
	once      sync.Once
}

func newSourceRecordingStore(t *testing.T, acct *domain.Account) *sourceRecordingStore {
	t.Helper()
	return &sourceRecordingStore{acct: acct, failFirst: true, retried: make(chan struct{})}
}

func (s *sourceRecordingStore) GetAccount(context.Context, int64) (*domain.Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *s.acct
	return &cp, nil
}

func (s *sourceRecordingStore) GetAccountWithTemplate(context.Context, int64) (*domain.Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *s.acct
	return &cp, nil
}

func (s *sourceRecordingStore) SetAccountFailed(context.Context, int64, time.Time, string) error {
	return nil
}

func (s *sourceRecordingStore) FailAccountCAS(_ context.Context, _ int64, expected, _ int64, source string, failedAt time.Time, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sources = append(s.sources, source)
	if s.failFirst {
		s.failFirst = false
		return errors.New("transient db down")
	}
	if s.acct.IdentityRevision != expected {
		return fmt.Errorf("%w: stale", storeerr.ErrStaleIdentityRevision)
	}
	s.acct.LifecycleRevision++
	s.acct.FailedAt = &failedAt
	s.once.Do(func() { close(s.retried) })
	return nil
}

func (s *sourceRecordingStore) GetAccountGroups(context.Context, int64) ([]int64, error) {
	return nil, nil
}

func (s *sourceRecordingStore) recordedSources() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.sources))
	copy(out, s.sources)
	return out
}

// TestFailureRetryFreezesFailureSource 来源必须在**入队时冻结**并被重试车道原样回放：
// 资格类终止落库后一旦退回 `FailureSourceSDK`，额度面就会把它显示成「凭据失效」——
// 而这两类终止的运维动作相反（重登 vs 换号/调计划/人工恢复）。
//
// 判据分两段，缺一不可：
//  1. 主链 CAS 带的是**推导出来的**来源（`failureSourceOf` 投影 SDK 的类型化类别）；
//  2. 主链 CAS 瞬时失败入队后，重试执行（会重读账号行，但读不到"当时那个错误"）
//     写回的是同一个来源 —— 来源随 (K, E) 一起冻结在任务上，不是重试时重推。
func TestFailureRetryFreezesFailureSource(t *testing.T) {
	cases := []struct {
		name   string
		cause  error
		expect string
	}{
		{
			name: "资格类终止 ⇒ ineligible",
			cause: &codexsdk.AccountDisabledError{
				StatusCode: 403, Kind: codexsdk.AccountTerminalIneligible,
				Detail: "subscription_sharing_user_not_eligible",
			},
			expect: domain.FailureSourceIneligible,
		},
		{
			name:   "凭据类终止 ⇒ sdk（既有来源不变）",
			cause:  &codexsdk.AccountDisabledError{StatusCode: 402, Detail: "deactivated_workspace"},
			expect: domain.FailureSourceSDK,
		},
		{
			name:   "非类型化致命错误 ⇒ sdk（既有唯一来源，不是未知兜底）",
			cause:  errors.New("token revoked"),
			expect: domain.FailureSourceSDK,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetFailureRetryForTest()
			defer ResetFailureRetryForTest()
			oldBackoff, oldMax := defaultRetryWorker.backoff, defaultRetryWorker.maxBackoff
			defaultRetryWorker.backoff = 10 * time.Millisecond
			defaultRetryWorker.maxBackoff = 20 * time.Millisecond
			defer func() { defaultRetryWorker.backoff, defaultRetryWorker.maxBackoff = oldBackoff, oldMax }()

			acct := newCodexAccountForRetry(7, 3)
			store := newSourceRecordingStore(t, acct)
			deps := FailureDeps{Store: store, Failer: &retryFakeFailer{}, Latch: newRetryFakeLatch()}

			err := HandleFailure(context.Background(), deps, failEvent(7, 3, tc.cause))
			require.Error(t, err, "瞬时失败返回错误让调用方记日志，同时入队重试")
			require.Equal(t, []string{tc.expect}, store.recordedSources(), "主链 CAS 的来源来自错误类别的投影")

			select {
			case <-store.retried:
			case <-time.After(5 * time.Second):
				require.FailNow(t, "failure retry lane did not replay the frozen task")
			}
			require.Equal(t, []string{tc.expect, tc.expect}, store.recordedSources(),
				"重试车道必须回放冻结的来源，不得退回 FailureSourceSDK")
			require.NotNil(t, store.acct.FailedAt, "重试成功后落库失效事实")
		})
	}
}

// TestFailureSourceOf 投影的边界：只看 SDK 的**类型化类别**，不解析码字符串。
// Detail 是上游可控文本，拿它反推来源等于在宿主侧建码集副本（`boundary_gate_test.go`
// 与 `source_revision_gate_test.go` 的同族纪律禁止）。
func TestFailureSourceOf(t *testing.T) {
	require.Equal(t, domain.FailureSourceIneligible, failureSourceOf(&codexsdk.AccountDisabledError{
		StatusCode: 403, Kind: codexsdk.AccountTerminalIneligible,
	}), "类别即判据")
	require.Equal(t, domain.FailureSourceSDK, failureSourceOf(&codexsdk.AccountDisabledError{
		StatusCode: 403,
	}), "类别零值（停用）仍是既有 sdk 来源")
	require.Equal(t, domain.FailureSourceSDK, failureSourceOf(errors.New("subscription_sharing_user_not_eligible")),
		"裸字符串（哪怕逐字等于资格码）不构成类别 ⇒ 既有 sdk 来源")
	require.Equal(t, domain.FailureSourceSDK, failureSourceOf(nil))
}

// TestFailureRetryWorkerRejectsEmptySource 空来源不得落库：空串会让「SDK 判死」与
// 「规则判死」在额度面**不可区分**（`rule`/空 ⇒ null 是已定义的第三态，空串落的就是
// 这一档），而在这里缺省成 `sdk` 会把资格类终止重新拍成「凭据失效」（正是来源字段
// 要消除的静默回退）。守卫在重试车道入口 fail-closed：任务直接丢弃、不调 CAS、
// 不重投，但**必须留 Warn**（装配了 logger 的那条分支）。
func TestFailureRetryWorkerRejectsEmptySource(t *testing.T) {
	acct := newCodexAccountForRetry(7, 3)
	store := newSourceRecordingStore(t, acct)
	fp, err := canonicalFingerprint(acct)
	require.NoError(t, err)
	log, logPath := newEpochTestLogger(t)
	deps := FailureDeps{Store: store, Failer: &retryFakeFailer{}, Latch: newRetryFakeLatch(), Log: log}
	empty := failureRetryTask{
		accountID: 7, fingerprint: fp, identityRevision: acct.IdentityRevision,
		reason: "fatal", source: "", deps: deps,
	}

	require.False(t, handleRetryOnce(context.Background(), empty), "空来源任务必须被拒绝且不重投")
	require.Empty(t, store.recordedSources(), "空来源不得落库：FailAccountCAS 零调用")
	require.Nil(t, store.acct.FailedAt, "空来源不得写失效事实")
	// 丢弃必须留痕：装配了 logger 时走 Warn（`deps.Log != nil` 分支），否则"任务消失"
	// 在运维面上不可查。断言消息与账号 id 都在——没有 id 的 Warn 无法定位是哪个账号。
	logged := readEpochLog(t, logPath)
	require.Contains(t, logged, "sdk failure retry rejected", "空来源丢弃必须留 Warn")
	require.Contains(t, logged, "account_id", "Warn 必须带账号 id 字段")
	require.Contains(t, logged, `"account_id":7`, "Warn 的账号 id 必须是本任务的账号")

	// 反证：同一装配、同一任务只把来源换成合法值 ⇒ CAS 收到该来源（不是 sdk 缺省）。
	ctrlAcct := newCodexAccountForRetry(7, 3)
	ctrlStore := newSourceRecordingStore(t, ctrlAcct)
	ctrlStore.failFirst = false
	ctrlDeps := FailureDeps{Store: ctrlStore, Failer: &retryFakeFailer{}, Latch: newRetryFakeLatch()}
	valid := empty
	valid.deps = ctrlDeps
	valid.source = domain.FailureSourceIneligible
	require.False(t, handleRetryOnce(context.Background(), valid))
	require.Equal(t, []string{domain.FailureSourceIneligible}, ctrlStore.recordedSources(),
		"合法来源原样抵达 CAS；空来源守卫不是靠别处早退造成的假绿")
	require.NotNil(t, ctrlStore.acct.FailedAt, "反证路径确实落库")
}
