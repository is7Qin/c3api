// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// A second timer at the ingress instant would race it for the cancellation cause.
func dispatchBudget(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if parent, ok := ctx.Deadline(); ok && !deadline.Before(parent) {
		return ctx, nil
	}
	return context.WithDeadlineCause(ctx, deadline, errGatewayUpstreamTimeout)
}

// A dispatch owns one stream budget and, only after an upstream 200, one writer.
type dispatchWrite struct {
	out    *sserelay.Output
	cancel context.CancelFunc
}

// responseDelivery borrows only this dispatch. The envelope is a snapshot of
// earlier attempts, independent of this writer's own delivery.
type responseDelivery struct {
	scope     *dispatchScope
	committed bool
}

func (d responseDelivery) isCommitted() bool { return d.committed }

func (st attemptState) deliveredCommitted() bool { return st.wireCommitted }

// Independent calls and conversions keep lexical ownership. Never publish
// their stack slot, even when the context carries an observation.
func (d responseDelivery) beginWrite(local *dispatchWrite, cancel context.CancelFunc) *dispatchWrite {
	if d.scope != nil {
		local = &d.scope.write
	}
	local.cancel = cancel
	return local
}

// Detach before returning the writer to the pool. Only a joined watcher can
// attest a wire deadline; canceling its child budget first would race it.
func (w *dispatchWrite) release() (expired bool) {
	out, cancel := w.out, w.cancel
	if out == nil && cancel == nil {
		return false
	}
	*w = dispatchWrite{}
	if out != nil {
		expired = out.ReleaseAndReportDeadline()
	}
	if cancel != nil {
		cancel()
	}
	return expired
}

func (w *dispatchWrite) releaseLocal(ctx context.Context) {
	if w.release() {
		if d := dispatchFromContext(ctx); d != nil {
			d.ensureHandoff().writeExpired = true
		}
	}
}

// The final sink borrows this selection only after recovery has finished.
// An empty public projection is not permission to fall back to diagnostics.
type responseEnd struct {
	out               *sserelay.Output
	public            clientStreamError
	selected, blocked bool
}

// Only the final copy can carry a live target. A missing active writer is
// not an old envelope and cannot authorize a bare write.
func (st attemptState) forFinalSink(d *dispatchScope) attemptState {
	if d != nil && d.handoff != nil {
		s := &d.handoff.stream
		if s.selected || s.activeWrite() {
			st.end = &responseEnd{public: s.public, selected: s.selected}
			if s.activeWrite() {
				st.end.out = d.write.out
				st.end.blocked = d.write.out == nil
			}
		}
	}
	return st
}

// A live Output already owns its absolute caps. The other HTTP sinks produce
// one header/body block (or one bare heartbeat error); never lend them to a
// successor. Only an ordinary independent sink may discard an idle elapsed D.
func (st attemptState) finalWriter(ctx context.Context, w http.ResponseWriter, review time.Time, pressure bool) http.ResponseWriter {
	if st.client != nil {
		return w
	}
	blocked := st.writeExpired || ctx.Err() != nil
	if end := st.end; end != nil && (end.out != nil || end.blocked) {
		end.blocked = end.blocked || blocked
		return w
	}
	parent, hasParent := ctx.Deadline()
	if !pressure && review.IsZero() && !st.writeExpired && !st.deliveredCommitted() &&
		(!hasParent || time.Now().Before(parent)) {
		// Explicit cancellation during recording cannot erase the frozen
		// HTTP verdict. Actual ingress expiry still blocks it, even before Done.
		return w
	}
	now := time.Now()
	d := review
	if pressure {
		if cap := now.Add(managedWSWriteTimeout); d.IsZero() || cap.Before(d) {
			d = cap
		}
	} else if !now.Before(d) {
		d = time.Time{}
	}
	if hasParent {
		blocked = blocked || !now.Before(parent)
		if parent.Before(d) {
			d = parent
		}
	}
	if retry := st.retryDeadline; retry != nil && retry.Before(d) {
		d = *retry
	}
	if d.IsZero() && !blocked {
		return w
	}
	return &responseBlock{ResponseWriter: w, ctx: ctx, deadline: d, blocked: blocked, pressure: pressure}
}

// One physical HTTP write. Error encoders set the header separately; the
// first Write also admits an already committed heartbeat. Flush before
// returning a guard to admission/accounting.
type responseBlock struct {
	http.ResponseWriter
	ctx                       context.Context
	deadline                  time.Time
	committed, armed, blocked bool
	pressure                  bool // retain even an elapsed cap through net/http's final buffered flush
}

func (b *responseBlock) live() bool {
	return b.ctx.Err() == nil && time.Now().Before(b.deadline)
}

func (b *responseBlock) admit() bool {
	if b.blocked || b.ctx.Err() != nil {
		return false
	}
	if b.committed {
		return time.Now().Before(b.deadline)
	}
	if !b.pressure && !time.Now().Before(b.deadline) {
		return false
	}
	b.blocked = true // a failed arm or rollback must never be retried
	err := http.NewResponseController(b.ResponseWriter).SetWriteDeadline(b.deadline)
	b.armed = err == nil
	if !b.armed && !errors.Is(err, http.ErrNotSupported) {
		return false
	}
	if !b.live() {
		if b.armed && time.Now().Before(b.deadline) {
			_ = b.disarm()
		}
		return false
	}
	b.committed, b.blocked = true, false
	return true
}

func (b *responseBlock) disarm() error {
	err := http.NewResponseController(b.ResponseWriter).SetWriteDeadline(time.Time{})
	b.armed = err != nil
	return err
}

func (b *responseBlock) WriteHeader(status int) {
	if b.admit() {
		b.ResponseWriter.WriteHeader(status)
	}
}

func (b *responseBlock) Write(body []byte) (int, error) {
	headerArmed := b.armed
	if !b.admit() {
		return 0, context.DeadlineExceeded
	}
	b.blocked = true
	n, err := b.ResponseWriter.Write(body)
	if err == nil && n != len(body) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return n, err
	}
	if !b.live() {
		return n, context.DeadlineExceeded
	}
	if b.pressure && headerArmed {
		// Leave JSON buffered under its retained guard for net/http. A bare
		// SSE error after a heartbeat arms in Write and still needs a flush.
		return n, nil
	}
	if err = sserelay.FlushWriter(b.ResponseWriter); err != nil {
		return n, err
	}
	if !b.live() {
		return n, context.DeadlineExceeded
	}
	if b.armed && !b.pressure {
		err = b.disarm()
	}
	return n, err
}

// Only a live prior heartbeat without an active target uses the bare sink.
// The owner keeps the Output until after this call, including panic cleanup.
func (st attemptState) writeResponseError(w http.ResponseWriter, e clientStreamError) {
	var out *sserelay.Output
	if end := st.end; end != nil {
		out = end.out
		if out != nil {
			defer out.Finish()
		}
		if end.blocked {
			return
		}
	}
	if st.writeExpired {
		return
	}
	if e.code == "" && !e.rateLimit {
		e.message = domain.TruncateErrMsg(emOr(e.message, "upstream rejected request"))
	}
	frame := buildErrorFrame(st.format, e, true)
	if out != nil {
		_ = out.WriteBoundedError(frame, managedWSWriteTimeout, time.Time{})
		return
	}
	_, _ = w.Write(frame)
	_ = sserelay.FlushWriter(w)
}

// Local rejections occur before an Output exists, after a previous heartbeat.
func writeCommittedStreamError(w http.ResponseWriter, format domain.RequestFormat, msg string) {
	attemptState{format: format}.writeResponseError(w, clientStreamError{message: msg})
}
