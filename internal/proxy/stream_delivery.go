// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"net/http"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/sserelay"
)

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
	armed             time.Time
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

func (st attemptState) boundResponseWrite(ctx context.Context, armed time.Time) {
	if end := st.end; end != nil && end.out != nil {
		end.armed = armed
		end.blocked = ctx.Err() != nil
	}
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
		_ = out.WriteBoundedError(frame, managedWSWriteTimeout, st.end.armed)
		return
	}
	_, _ = w.Write(frame)
	_ = sserelay.FlushWriter(w)
}

// Local rejections occur before an Output exists, after a previous heartbeat.
func writeCommittedStreamError(w http.ResponseWriter, format domain.RequestFormat, msg string) {
	attemptState{format: format}.writeResponseError(w, clientStreamError{message: msg})
}
