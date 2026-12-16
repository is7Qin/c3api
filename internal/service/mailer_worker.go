// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.
package service

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/settingssnap"
	"github.com/is7qin/c3api/pkg/logx"
)

// MailSendTask 邮件发送任务（明文 code/token 仅瞬态内存+通道，不落日志/不落库）。
type MailSendTask struct {
	To              string
	Purpose         domain.EmailTemplatePurpose
	Code            string
	TTLMin          int
	BalanceMillis   int64
	ThresholdMillis int64
	// Token / OrgName / ExpiresDays 仅 EmailTemplateInvite 使用（P4）：邀请 token 是
	// 32 字节随机的明文，只在邮件里出现一次；org_name 是被加入的组织名。
	Token       string
	OrgName     string
	ExpiresDays int
	// PlanName / PeriodEnd / GraceDays / AmountMillis 仅
	// EmailTemplateSubscriptionRenewalFailed 使用（E3 续费提醒）：plan_name 是套餐
	// 显示名（目录缺失时 `#<plan_id>`），period_end 是**已按订阅锚点时区格式化**的
	// 当前周期上界（时区在 sweep 侧用 `subLocation()` 定，worker 不做时区推导），
	// grace_days 是宽限天数，amount 是本次续费金额——单位 **1e-9 USD**
	// （`domain.MoneyUnitsPerUSD`；`deliver` 用 `httpface.FormatUSDFromMilli` 走整数
	// 定点路径，绝不经 float）。
	PlanName     string
	PeriodEnd    string
	GraceDays    int
	AmountMillis int64
}

// BalanceWarningMailTask is the low-priority mail-worker envelope.
type BalanceWarningMailTask struct {
	Event      domain.BalanceWarningEvent
	OnComplete func(error)
}

const (
	mailQueueCap        = 256
	mailWarningQueueCap = 256
)

var (
	mailSendTimeout  = 15 * time.Second
	mailRetryBackoff = []time.Duration{2 * time.Second, 8 * time.Second}
)

// MailDeps MailWorker 构造依赖（根因重开——窄面构造，零事后回填）：
// Settings 与 Service 同源共享单个 *settingssnap.Snapshot（单指针，NOTIFY
// 只刷一处，无双快照分叉）；Templates 与 Service.store 同源。
type MailDeps struct {
	Log       *logx.Logger
	Settings  *settingssnap.Snapshot
	Templates TemplateLoader
}

// MailWorker serializes auth and warning mail through one sender. Auth work has
// strict priority until warning delivery enters SMTP, where it is non-preemptive.
type MailWorker struct {
	log       *logx.Logger
	settings  *settingssnap.Snapshot
	templates TemplateLoader
	ch        chan MailSendTask
	warningCh chan BalanceWarningMailTask

	mu            sync.Mutex
	started       bool
	closed        bool
	cancel        context.CancelFunc
	senderDone    chan struct{}
	drainStarted  bool
	drainComplete bool
	drainDone     chan struct{}
	drainErr      error

	sent    atomic.Int64
	failed  atomic.Int64
	retried atomic.Int64
	dropped atomic.Int64
	lastErr atomic.Pointer[string]

	testWarningSelected func()
	testDrainStarted    func()
}

func NewMailWorker(d MailDeps) *MailWorker {
	return &MailWorker{
		log:        d.Log,
		settings:   d.Settings,
		templates:  d.Templates,
		ch:         make(chan MailSendTask, mailQueueCap),
		warningCh:  make(chan BalanceWarningMailTask, mailWarningQueueCap),
		senderDone: make(chan struct{}),
		drainDone:  make(chan struct{}),
	}
}

// EnqueueBalanceWarning admits a warning without competing for auth capacity.
func (w *MailWorker) EnqueueBalanceWarning(event domain.BalanceWarningEvent, onComplete func(error)) error {
	if onComplete != nil {
		callback := onComplete
		var callbackOnce sync.Once
		onComplete = func(err error) {
			callbackOnce.Do(func() { callback(err) })
		}
	}
	task := BalanceWarningMailTask{Event: event, OnComplete: onComplete}
	w.mu.Lock()
	var err error
	if w.closed {
		err = ErrMailQueueFull
	} else {
		select {
		case w.warningCh <- task:
		default:
			err = ErrMailQueueFull
		}
	}
	if err != nil {
		w.dropped.Add(1)
	}
	w.mu.Unlock()
	if err != nil {
		w.completeWarning(task, err)
	}
	return err
}

// Enqueue admits auth mail independently of warning capacity.
func (w *MailWorker) Enqueue(task MailSendTask) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		w.dropped.Add(1)
		return ErrMailQueueFull
	}
	select {
	case w.ch <- task:
		return nil
	default:
		w.dropped.Add(1)
		return ErrMailQueueFull
	}
}

func (w *MailWorker) Name() string { return "email" }

type mailStats struct {
	Queued          int    `json:"queued"`
	QueueCap        int    `json:"queue_cap"`
	WarningQueued   int    `json:"warning_queued"`
	WarningQueueCap int    `json:"warning_queue_cap"`
	SentTotal       int64  `json:"sent_total"`
	FailedTotal     int64  `json:"failed_total"`
	RetryTotal      int64  `json:"retry_total"`
	DroppedTotal    int64  `json:"dropped_total"`
	LastError       string `json:"last_error"`
}

func (w *MailWorker) Stats() any {
	var last string
	if value := w.lastErr.Load(); value != nil {
		last = *value
	}
	return mailStats{
		Queued:          len(w.ch),
		QueueCap:        mailQueueCap,
		WarningQueued:   len(w.warningCh),
		WarningQueueCap: mailWarningQueueCap,
		SentTotal:       w.sent.Load(),
		FailedTotal:     w.failed.Load(),
		RetryTotal:      w.retried.Load(),
		DroppedTotal:    w.dropped.Load(),
		LastError:       last,
	}
}
