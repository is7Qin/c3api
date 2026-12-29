// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

var (
	errAdmissionCancelled = &formatError{status: statusClientClosedRequest, msg: "client disconnected"}
	errAdmissionStopped   = &formatError{status: http.StatusServiceUnavailable, msg: "gateway shutting down"}
	errAdmissionChanged   = &formatError{status: http.StatusServiceUnavailable, msg: "gateway policy changed, retry request"}
)

// user/key/account 各计实际停泊次数；admitted 按成功的等待阶段计数：读体前
// 获准与读体后最终取得账号各至多一次，不计信号、重试或中途重新取得门禁。
// durationUS 累加各阶段耗时，ops 读出时再统一换算成毫秒。
type admissionCounters struct {
	user, key, account                     atomic.Int64
	admitted, timeout, full, cancelled     atomic.Int64
	durationUS, affinityHit, affinitySpill atomic.Int64

	noAccountEmpty, noAccountStale, noAccountHealth  atomic.Int64
	noAccountSupplier, noAccountBusy, noAccountMixed atomic.Int64

	wsFirstTimeout, wsFirstContextDone, wsFirstReadError atomic.Int64
}

// Count one connection by the context state observed when the first Read failed.
func (c *admissionCounters) noteWSFirstMessageFailure(cause error) {
	switch cause {
	case errWSFirstMessageTimeout:
		c.wsFirstTimeout.Add(1)
	case nil:
		c.wsFirstReadError.Add(1)
	default:
		c.wsFirstContextDone.Add(1)
	}
}

// One counter per terminal no-account response, never per candidate or wait.
func (c *admissionCounters) noAccount(rejected scheduler.RejectionSet) {
	switch rejected {
	case scheduler.RejectEmpty:
		c.noAccountEmpty.Add(1)
	case scheduler.RejectStale:
		c.noAccountStale.Add(1)
	case scheduler.RejectHealth, scheduler.RejectEgress:
		c.noAccountHealth.Add(1)
	case scheduler.RejectSupplier:
		c.noAccountSupplier.Add(1)
	case scheduler.RejectBusy:
		c.noAccountBusy.Add(1)
	default: // multiple gates or no conclusive evidence
		c.noAccountMixed.Add(1)
	}
}

// Queue denial adds capacity evidence even if a provisional lease won the scan.
func (c *admissionCounters) busyRejection(e *formatError, rejected scheduler.RejectionSet) {
	if e == errTooMany {
		c.noAccount(rejected | scheduler.RejectBusy)
	}
}

// AdmissionStats 只读本进程的队列和计数器，不启动 worker。
type AdmissionStats struct{ p *Proxy }

func NewAdmissionStats(p *Proxy) *AdmissionStats { return &AdmissionStats{p: p} }
func (s *AdmissionStats) Name() string           { return "admission" }

func (s *AdmissionStats) Stats() any {
	var waiting, bytes int
	if q := s.p.waiting; q != nil {
		waiting, bytes = q.Depth()
	}
	c := &s.p.admission
	return map[string]int64{
		"admission_waiting":                int64(waiting),
		"admission_wait_bytes":             int64(bytes),
		"admission_wait_admitted_total":    c.admitted.Load(),
		"admission_wait_timeout_total":     c.timeout.Load(),
		"admission_queue_full_total":       c.full.Load(),
		"admission_wait_cancelled_total":   c.cancelled.Load(),
		"admission_wait_duration_ms_total": c.durationUS.Load() / time.Millisecond.Microseconds(),
		"affinity_wait_hit_total":          c.affinityHit.Load(),
		"affinity_spill_total":             c.affinitySpill.Load(),
		"user_wait_total":                  c.user.Load(),
		"key_wait_total":                   c.key.Load(),
		"account_wait_total":               c.account.Load(),
		"no_account_empty_total":           c.noAccountEmpty.Load(),
		"no_account_stale_total":           c.noAccountStale.Load(),
		"no_account_health_total":          c.noAccountHealth.Load(),
		"no_account_supplier_total":        c.noAccountSupplier.Load(),
		"no_account_busy_total":            c.noAccountBusy.Load(),
		"no_account_mixed_total":           c.noAccountMixed.Load(),

		"ws_first_message_timeout_total":      c.wsFirstTimeout.Load(),
		"ws_first_message_context_done_total": c.wsFirstContextDone.Load(),
		"ws_first_message_read_error_total":   c.wsFirstReadError.Load(),
	}
}

// StopAdmission 在 HTTP 排空前停止接收等待者并唤醒所有已停泊的请求。
func (p *Proxy) StopAdmission() {
	if p.waiting != nil {
		p.waiting.Stop()
	}
}

// admissionWait 只属于当前请求。每段从第一次容量拒绝到重新获准（含重验）计时；
// 读体/首帧在两段之间。账号→门禁的转移复用同一 deadline，绝不更换请求 ctx。
type admissionWait struct {
	p           *Proxy
	remaining   time.Duration
	deadline    time.Time
	ticket      *admission.Ticket
	grant       *admission.Signal // still owned after the ticket is refunded
	parked      bool
	finalSpill  bool // one ordinary winner at total expiry, including its binding lookup
	delayed     bool // actually parked for affinity, not just a busy scan
	preferred   bool // refreshed on every winner, including an exact re-pin
	delayedLane domain.ProtocolConvert
	ws          wsAdmissionRead
	peer        <-chan struct{}
}

// 每段最外层调用一次。门禁由 waitGate 收尾；账号由 firstDispatch 持有到最终交接，
// 预留后转换或续接换号期间不暂停、不重建 deadline。异常路径也必须退回所有名额。
func (p *Proxy) startWait(rm *reqMeta) *admissionWait {
	if rm.wait == nil {
		rm.wait = &admissionWait{p: p, remaining: p.cfg.ConcurrencyWaitTimeout}
	}
	w := rm.wait
	w.deadline = time.Now().Add(w.remaining)
	return w
}

func (w *admissionWait) finish() {
	w.closeTicket()
	w.pass()
	left := time.Until(w.deadline)
	if w.parked {
		w.p.admission.durationUS.Add((w.remaining - left).Microseconds())
	}
	w.remaining, w.deadline, w.parked, w.finalSpill = left, time.Time{}, false, false
}

func (w *admissionWait) enforceDeadline() bool {
	return w != nil && !w.deadline.IsZero() && !w.finalSpill
}

func (w *admissionWait) begin(rm *reqMeta, size int) *admission.Ticket {
	w.pass() // 换资源前先传递未使用的唤醒，不能唤到自己刚注册的下一张票。
	m := &rm.meta
	w.ticket = w.p.waiting.Begin(m.UserID, m.KeyID, m.UserMaxConc, m.KeyMaxConc, size)
	return w.ticket
}

func (w *admissionWait) closeTicket() {
	if w.ticket != nil {
		w.grant = w.ticket.Close().Signal
		w.ticket = nil
	}
}

// 同一资源已重试，无论成功或仍满都结清这次提示；不依赖下次能否入队。
func (w *admissionWait) settle() {
	if w.grant != nil {
		w.grant.Settled()
		w.grant = nil
	}
}

// 放弃、重验失败或换资源时传给下一位。
func (w *admissionWait) pass() {
	if w.grant != nil {
		w.grant.Notify()
		w.grant = nil
	}
}

func (p *Proxy) admissionInterrupted(ctx context.Context, peer <-chan struct{}) *formatError {
	select {
	case <-ctx.Done():
	case <-peer:
	default:
		if p.waiting != nil {
			select {
			case <-p.waiting.Done():
				return errAdmissionStopped
			default:
			}
		}
		return nil
	}
	p.admission.cancelled.Add(1)
	return errAdmissionCancelled
}

// grace 非零时，连同总预算一起到期也只退出偏好阶段，允许最后一次普通扫描。
func (w *admissionWait) check(ctx context.Context, peer <-chan struct{}, grace time.Time, busy *formatError) (spill bool, err *formatError) {
	if e := w.p.admissionInterrupted(ctx, peer); e != nil {
		return false, e
	}
	now := time.Now()
	if !grace.IsZero() && (!now.Before(grace) || !now.Before(w.deadline)) {
		return true, nil
	}
	if !now.Before(w.deadline) {
		w.p.admission.timeout.Add(1)
		return false, busy
	}
	return false, nil
}

// park 在订阅、复查均已完成后调用；nil/未武装票据也由这里统一归类。
// 亲和排队被拒时仍持有门禁，可立即普通扫描；真正停泊才释放门禁。
func (w *admissionWait) park(ctx context.Context, rm *reqMeta, peer <-chan struct{}, grace time.Time, busy *formatError, episodes *atomic.Int64) (spill bool, err *formatError) {
	if spill, err = w.check(ctx, peer, grace, busy); spill || err != nil {
		w.closeTicket()
		return
	}
	if w.ticket == nil || !w.ticket.Armed() {
		w.closeTicket()
		if e := w.p.admissionInterrupted(ctx, peer); e != nil {
			return false, e
		}
		w.p.admission.full.Add(1)
		if !grace.IsZero() {
			return true, nil
		}
		return false, busy
	}
	if w.ws.client != nil && w.peer == nil {
		if reg := w.p.wsConns; reg != nil && !reg.park(w.ws.client, w.p.waiting.Done()) {
			w.closeTicket()
			return false, errAdmissionStopped
		}
		w.peer = w.ws.start(ctx, w.p)
		peer = w.peer
	}
	rm.releaseGate()
	w.parked = true
	episodes.Add(1)
	until := w.deadline
	if !grace.IsZero() && grace.Before(until) {
		until = grace
	}
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
	select {
	case <-w.ticket.Ready():
	case <-w.p.waiting.Done():
	case <-ctx.Done():
	case <-peer:
	case <-timer.C:
	}
	w.closeTicket()
	return w.check(ctx, peer, grace, busy)
}

// 升级后由 WS 入口写事件帧并传 nil writer；499 永远只落一条拒绝记录。
func (p *Proxy) rejectAdmission(ctx context.Context, w http.ResponseWriter, rm *reqMeta, reqID, model string, start time.Time, e *formatError) {
	kind := domain.Err5xx
	switch e {
	case errInvalidKey, errGroupNotEntitled:
		kind = domain.ErrAuth
	case errConcurrency, errQuotaExhausted:
		kind = domain.Err429
	case errTooMany:
		kind = domain.ErrNoAccount
	case errAdmissionCancelled:
		kind = domain.ErrAbort
	}
	if w != nil && e != errAdmissionCancelled {
		if e.status == http.StatusServiceUnavailable || e == errTooMany || (e == errConcurrency && p.waiting != nil) {
			w.Header().Set("Retry-After", "1")
		}
		writeGatewayTypeError(w, rm.format, e)
	}
	p.recordRejected(ctx, reqID, rm.meta.GroupID, 0, model, "", rm.format, e.status, kind, 0, usageTuple{}, start, e.msg)
}
