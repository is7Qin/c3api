// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/quality"
	"github.com/is7qin/c3api/internal/rule"
)

func newObserverQualityContext(t *testing.T) *quality.AttemptContext {
	t.Helper()
	rec, err := quality.NewRecorder(32)
	require.NoError(t, err)
	key := quality.CanonicalKey([32]byte{1}, [32]byte{2}, [32]byte{3})
	ctx := rec.Begin(key)
	require.False(t, ctx.IsZero())
	t.Cleanup(func() { require.NoError(t, rec.Close()) })
	return ctx
}

func TestAttemptObserver_concurrentCompletionRecordsEachSideEffectOnce(t *testing.T) {
	ctx := newObserverQualityContext(t)
	var healthCalls atomic.Int32
	var flowCalls atomic.Int32
	var releaseCalls atomic.Int32
	observer := NewAttemptObserver(ctx,
		func(AttemptOutcome, AttemptHealthEvent) { healthCalls.Add(1) },
		func(AttemptOutcome) { flowCalls.Add(1) },
		func() { releaseCalls.Add(1) },
	)
	outcome := validBase()
	health := &AttemptHealthEvent{Kind: rule.KindOK}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			<-start
			require.NoError(t, observer.Complete(outcome, health))
		})
	}
	close(start)
	wg.Wait()

	require.Equal(t, int32(1), healthCalls.Load())
	require.Equal(t, int32(1), flowCalls.Load())
	require.Equal(t, int32(1), releaseCalls.Load())
	require.True(t, ctx.IsCompleted())
}

func TestAttemptObserver_clientCancellationCancelsQualityAndSkipsHealth(t *testing.T) {
	ctx := newObserverQualityContext(t)
	var healthCalls atomic.Int32
	var flowCalls atomic.Int32
	var releaseCalls atomic.Int32
	observer := NewAttemptObserver(ctx,
		func(AttemptOutcome, AttemptHealthEvent) { healthCalls.Add(1) },
		func(AttemptOutcome) { flowCalls.Add(1) },
		func() { releaseCalls.Add(1) },
	)
	outcome := validBase()
	outcome.Result = ResultClientCancel
	outcome.Commit = CommitResponseStarted
	outcome.HTTPStatus = 0
	outcome.Terminal = true
	require.NoError(t, outcome.Validate())

	require.NoError(t, observer.Cancel(outcome))
	require.NoError(t, observer.Cancel(outcome))
	require.Equal(t, int32(0), healthCalls.Load())
	require.Equal(t, int32(1), flowCalls.Load())
	require.Equal(t, int32(1), releaseCalls.Load())
	require.True(t, ctx.IsCompleted())
}

func TestAttemptObserver_retryableHealthUsesTypedRetryMatrix(t *testing.T) {
	ctx := newObserverQualityContext(t)
	var gotHealth AttemptHealthEvent
	var healthCalls atomic.Int32
	observer := NewAttemptObserver(ctx,
		func(_ AttemptOutcome, event AttemptHealthEvent) {
			gotHealth = event
			healthCalls.Add(1)
		},
		nil,
		nil,
	)
	outcome := dispatchedFailedBase(429, CommitUpstreamResponded, false)
	require.NoError(t, observer.Complete(outcome, &AttemptHealthEvent{Kind: rule.Kind429}))
	require.Equal(t, int32(1), healthCalls.Load())
	require.True(t, gotHealth.Retryable)
}

// TestAttemptObserver_rejectionConsumesThePinBeforeCompleting 是 spec
// `dispatch-observation-release` A1 的**反向改写**（原
// `TestAttemptObserver_rejectsInvalidFactsBeforeCompleting` 断言
// `require.False(ctx.IsCompleted())`，与 D1 的新不变量不可共存）：拒收一次即
// 收尾——pin 恰好消费一次、不 release、之后合法 `Complete` 是 no-op。
//
// 改写而不是删除：原用例的判别力（拒收要返回错误、不静默失败）仍在，只是「拒收
// 之后 pin 还悬着」这条旧事实被反转成了 D1 的不变量。
func TestAttemptObserver_rejectionConsumesThePinBeforeCompleting(t *testing.T) {
	rec, ctx := newReleaseObserverFixture(t)
	var releaseCalls atomic.Int32
	observer := NewAttemptObserver(ctx, nil, nil, func() { releaseCalls.Add(1) })
	invalid := validBase()
	invalid.Commit = CommitNotSent
	invalid.BusinessFrameSent = false
	require.Error(t, observer.Complete(invalid, nil), "非法事实仍然返回错误（控制流不变）")
	require.True(t, ctx.IsCompleted(), "D1：拒收也消费 pin")
	require.EqualValues(t, 0, rec.GlobalInflight(), "pin 归还，GlobalInflight 归零")
	require.Equal(t, int32(0), releaseCalls.Load(), "拒收不调 releaseOnce（lease 归 loop/caller）")
	// 同一次 dispatch 的终态只能有一个：pin 已被拒收消费 ⇒ 后续合法 Complete 是 no-op
	// （若仍允许它生效，pin 会被第二次归还 ⇒ GlobalInflight 变成负数）。
	require.NoError(t, observer.Complete(validBase(), nil))
	require.EqualValues(t, 0, rec.GlobalInflight(), "二次终态 no-op：pin 不会被消费两次")
	require.Equal(t, int32(0), releaseCalls.Load(), "no-op 终态同样不 release")
}
