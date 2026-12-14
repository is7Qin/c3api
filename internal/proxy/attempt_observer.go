// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"errors"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/quality"
	"github.com/is7qin/c3api/internal/rule"
)

var (
	ErrAttemptObserverNotDispatched = errors.New("attempt observer: outcome is not dispatched")
	ErrAttemptObserverHealthKind    = errors.New("attempt observer: invalid health kind")
)

type AttemptHealthEvent struct {
	Kind    rule.Kind
	ResetAt *time.Time
	// Status 归因状态（spec-stream-failure-truth §4）：写进规则事件 HTTPStatus 的
	// **失败分类状态**，与「客户端响应状态」（AttemptOutcome.HTTPStatus）是两个
	// 语义（I2）。0 = 回落 outcome.HTTPStatus——已提交的失败在类型上无法承载上游
	// status（AttemptOutcome.Validate 矩阵），所以归因状态只能走这条独立字段。
	Status       int
	ErrorMessage string
	Retryable    bool
	// CooldownFloor 相对冷却下限（nil = 不加下限，按规则档位冷却）。
	//
	// 载体刻意是 `time.Duration` 而不是绝对时刻：健康面只有一套时钟
	// （`scheduler.Health.Throttle(ttl)` 用它自己的 `currentMs()`），在 proxy 侧把
	// `time.Now()` 换算成 until 会造出第二套时钟（`internal/scheduler/sink.go` 的绝对
	// 时刻通道只保留既有的 `ResetAt` 一支）。只有耗尽族会带它——判据在
	// `stream_failure.go` 的 `quotaCooldownFloor`（0 = 无下限）。
	CooldownFloor time.Duration
}

type AttemptHealthMark func(AttemptOutcome, AttemptHealthEvent)
type AttemptFlowAppend func(AttemptOutcome)
type AttemptLeaseRelease func()

type AttemptObserver struct {
	quality    *quality.AttemptContext
	markHealth AttemptHealthMark
	appendFlow AttemptFlowAppend
	release    AttemptLeaseRelease
	completed  atomic.Bool
}

func NewAttemptObserver(qualityContext *quality.AttemptContext, markHealth AttemptHealthMark, appendFlow AttemptFlowAppend, release AttemptLeaseRelease) *AttemptObserver {
	return &AttemptObserver{
		quality:    qualityContext,
		markHealth: markHealth,
		appendFlow: appendFlow,
		release:    release,
	}
}

// Complete is the single terminal for a dispatched attempt: it validates the
// outcome, completes the quality attempt exactly once, marks health and
// appends the flow fact. **Every rejection branch consumes the dispatch
// AttemptContext pin before returning the error unchanged** (D1)：拒收不是
// 「什么都没发生」——pin 是派发时从 bounded inflight 借的位，拒绝不归还就
// 永远借走一个（见 abandonPin）。错误仍原样返回，调用方照旧计数/返回，控制流
// 不变（不向上传播、不 panic）。
//
// release 当前未接线（observerFor 恒传 nil）；将来接线时 lease 归 loop/caller，故拒绝路径也不调它。
func (o *AttemptObserver) Complete(outcome AttemptOutcome, health *AttemptHealthEvent) error {
	if err := outcome.Validate(); err != nil {
		o.abandonPin()
		return err
	}
	if !outcome.IsDispatched() {
		o.abandonPin()
		return ErrAttemptObserverNotDispatched
	}
	if outcome.Result != ResultClientCancel && health != nil && !validHealthKind(health.Kind) {
		o.abandonPin()
		return ErrAttemptObserverHealthKind
	}
	if !o.completed.CompareAndSwap(false, true) {
		return nil
	}
	defer o.releaseOnce()

	if outcome.Result == ResultClientCancel {
		if o.quality != nil {
			o.quality.Cancel()
		}
	} else if observation, ok := AdaptOutcomeToObservation(outcome); ok && o.quality != nil {
		o.quality.CompleteObservation(observation)
	}
	if o.markHealth != nil && health != nil && outcome.IsCountedForQuality() {
		healthCopy := *health
		healthCopy.Retryable = CanRetry(outcome.CallerCategory, outcome)
		o.markHealth(outcome, healthCopy)
	}
	if o.appendFlow != nil {
		o.appendFlow(outcome)
	}
	return nil
}

// Cancel is the client-cancel terminal; a non-cancel result is a programming
// error and is rejected like any other invalid terminal — the pin is still
// consumed (D1：拒收也收尾)，原错误原样返回。
func (o *AttemptObserver) Cancel(outcome AttemptOutcome) error {
	if outcome.Result != ResultClientCancel {
		o.abandonPin()
		return ErrAttemptObserverNotDispatched
	}
	return o.Complete(outcome, nil)
}

// Abandon is the deferred owner cleanup for a dispatch that ended without a
// terminal outcome (local reject after reservation, panic mid-call). It is not
// an observation: no quality attempt, no flow record, no health, no release —
// it only releases the AttemptContext pin taken at dispatch time so the
// recorder's bounded inflight cannot leak.
func (o *AttemptObserver) Abandon() { o.abandonPin() }

// abandonPin 是「只消费 pin、不产观测、不释放 lease」的**唯一**收尾实现：拒绝
// 分支（Complete 的三条 + Cancel 的非取消）与 Abandon 共用它，不并存两套。
//
// 为什么拒绝分支也必须收尾：pin 是 beginDispatch 从 quality.Recorder 的
// bounded inflight 借的位。拒收若不归还，GlobalInflight 单调累加，到
// EffectiveMaxInflight 后 Begin 对所有请求返回零 AttemptContext（此后所有
// attempt 的 quality 观测与 flow 静默失效，停机排空也被钉死）。这不是理论
// 缺口——handled=false 分类缝拒绝后 pipeline 会把 openDispatch 置空，deferred
// abandon 成 no-op ⇒ 无人收尾（上游 304 可达）。
//
// completed 的 CAS 保证「拒绝后再次 Complete/Abandon」是 no-op：pin 恰好消费
// 一次，GlobalInflight 不会被减成负数。
func (o *AttemptObserver) abandonPin() {
	if o == nil || !o.completed.CompareAndSwap(false, true) {
		return
	}
	if o.quality != nil {
		o.quality.Cancel()
	}
}

func (o *AttemptObserver) releaseOnce() {
	if o.release != nil {
		o.release()
	}
}

func validHealthKind(kind rule.Kind) bool {
	switch kind {
	case rule.KindOK, rule.Kind429, rule.Kind4xx, rule.Kind5xx, rule.KindNetwork:
		return true
	default:
		return false
	}
}
