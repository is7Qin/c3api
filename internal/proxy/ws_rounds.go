// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// The first create (including the pre-read path) owns the initial open round.
// Only subsequent creates publish tickets. FIFO consumption needs a count, not
// a list of requests, and the client loop has at most one Write in progress.
type wsCreates struct {
	mu        sync.Mutex // relay's endMu; never held over I/O
	writing   sync.WaitGroup
	published atomic.Uint64 // two units per confirmed create; low bit = pending Write
	consumed  uint64        // same units, owned by the upstream reader
	verdict   chan bool
}

// Confirmed tickets always precede an in-flight intent. Only the latter
// needs to rendezvous with the writer: the SDK may still reject it locally.
func (c *wsCreates) claim(confirm bool) (bool, <-chan bool) {
	n := c.published.Load()
	if n == c.consumed+1 {
		c.mu.Lock()
		defer c.mu.Unlock()
		n = c.published.Load()
		if n == c.consumed+1 {
			c.published.Store(c.consumed) // reserved here; Write must not post it again
			if confirm {
				c.verdict = make(chan bool, 1)
			}
			return true, c.verdict
		}
	}
	if n == c.consumed {
		return false, nil
	}
	c.consumed += 2
	return true, nil
}

func (c *wsCreates) take() bool {
	ok, _ := c.claim(false)
	return ok
}

func (c *wsCreates) write(ctx context.Context, up wsRelayTransport, typ websocket.MessageType, frame []byte) error {
	// Fence registration against the final snapshot after cancellation.
	c.mu.Lock()
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	c.writing.Add(1)
	base := c.published.Load()
	c.published.Store(base + 1)
	c.mu.Unlock()
	written := false
	defer func() {
		c.mu.Lock()
		if c.verdict != nil {
			c.verdict <- written
			c.verdict = nil
		} else if c.published.Load() != base { // intent not already claimed by created
			if written {
				base += 2
			}
			c.published.Store(base)
		}
		c.mu.Unlock()
		c.writing.Done()
	}()
	err := up.Write(ctx, typ, frame)
	written = err == nil
	return err
}

type wsResponseID [sha256.Size]byte

// Only allocated when a reply races Write. Keep counting real delivery on the
// reader's provisional round, but delay irreversible effects until confirmation.
// The checkpoint contains no frame bytes or copied synchronization primitives.
type wsRacedRound struct {
	before        round // rollback checkpoint, reused for the provisional terminal on advance
	verdict       <-chan bool
	failure       streamFailure
	advanced      bool
	beforeFailure streamFailure
	read          chan context.Context
	reply         chan wsReadResult
}

func (r *round) pendingWSTerminal() bool {
	return r.ws.raced != nil && (r.completed() || r.ws.raced.failure.ET != "")
}

// The reader resolves an overlapping Write exactly once, including when a
// distinct created has already moved the live delivery counters to its successor.
func (r *round) resolveRaced(p *Proxy, ctx context.Context, sel *api.Selection, reqModel string, groupID int64, sent bool) {
	early := r.ws.raced
	if early.read != nil {
		close(early.read)
	}
	r.ws.raced = nil
	settle := func(rd *round, failure streamFailure) {
		if rd.completed() {
			p.settleRound(ctx, rd, sel, reqModel, groupID)
		} else if failure.ET != "" {
			rd.abortWSRound(p, ctx, sel, reqModel, groupID, failure)
		}
	}
	switch {
	case early.advanced && sent:
		settle(&early.before, early.beforeFailure)
	case early.advanced:
		// A local rejection takes no ordinal, but the successor still counts.
		r.index--
		r.ws.last = early.before.ws.last
	case !sent:
		*r = early.before
		return
	}
	settle(r, early.failure)
}

type wsReadResult struct {
	typ websocket.MessageType
	f   []byte
	err error
}

type wsRounds struct {
	creates      *wsCreates
	raced        *wsRacedRound
	active, last wsResponseID
	created      bool
	result       AttemptResult          // settled failure/cancellation, never a second health event
	legacy       *sserelay.PayloadError // ambiguous, statusless third-party first-round payload
}

func wsID(raw []byte) (wsResponseID, bool) {
	if raw == nil || string(raw) == "null" {
		return wsResponseID{}, true
	}
	var scratch [386]byte
	v, err := jsontext.AppendUnquote(scratch[:0], raw)
	if err != nil || len(bytes.TrimSpace(v)) == 0 {
		return wsResponseID{}, false
	}
	return sha256.Sum256(v), true
}

// Only lifecycle frames need identity. Keep the usage and output views from the
// same scan for settlement; none of these slices survives the frame.
type wsLifecycle struct {
	id                           wsResponseID
	status                       int
	failure, usage, output, item []byte
}

func wsLifecycleFields(f []byte) (wsLifecycle, bool) {
	// 与 SDK 原生事件同口径：type 前缀不等于完整消息。截断、尾随垃圾或
	// 任意层重复键都不能绑定 ID、消费票据或计费。普通 delta 不进此路径。
	if !jsontext.Value(f).IsValid() {
		return wsLifecycle{}, false
	}
	var top, nested [4][]byte
	if scanUniqueTopLevelKeys(f, []string{"response", "response_id", "status", "item"}, top[:]) != "" ||
		scanUniqueTopLevelKeys(top[0], []string{"id", "error", "usage", "output"}, nested[:]) != "" {
		return wsLifecycle{}, false
	}
	id, ok := wsFrameID(top[1], nested[0])
	if !ok {
		return wsLifecycle{}, false
	}
	n, _ := parseStrictIntToken(top[2])
	return wsLifecycle{id: id, status: int(n), failure: nested[1], usage: nested[2], output: nested[3], item: top[3]}, true
}

func wsFrameID(direct, nested []byte) (wsResponseID, bool) {
	if nested == nil {
		return wsID(direct)
	}
	a, valid := wsID(nested)
	b, validB := wsID(direct)
	if !valid || !validB || a != (wsResponseID{}) && b != (wsResponseID{}) && a != b {
		return wsResponseID{}, false
	}
	if a == (wsResponseID{}) {
		a = b
	}
	return a, true
}

// A first delta replacing created only needs stale-ID discrimination. Skip
// content and unrelated values; do not validate the entire delta as a terminal.
func wsFirstDeltaID(f []byte) (wsResponseID, bool) {
	var top [2][]byte
	var nested [1][]byte
	if scanUniqueTopLevelKeys(f, []string{"response_id", "response"}, top[:]) != "" ||
		scanUniqueTopLevelKeys(top[1], []string{"id"}, nested[:]) != "" {
		return wsResponseID{}, false
	}
	return wsFrameID(top[0], nested[0])
}

// After an independent created, last may be provisional. Until Write resolves,
// neither that ID nor the checkpoint's last confirmed ID can bind the successor.
func (w *wsRounds) priorID(id wsResponseID) bool {
	return id == w.last || w.raced != nil && w.raced.advanced && id == w.raced.before.ws.last
}

// A distinct created remains sufficient without a ticket. A direct success
// needs both a ticket and a new ID; failures need only the ticket.
func (r *round) acceptWS(id wsResponseID, created, success bool) bool {
	named := id != (wsResponseID{})
	if r.state != RoundOpen {
		if success && !named || named && (id == r.ws.active || r.ws.active == (wsResponseID{}) && r.ws.priorID(id)) {
			return false
		}
		ok, verdict := r.ws.creates.claim(!created)
		if !ok && !created {
			return false
		}
		if verdict != nil {
			r.ws.raced = &wsRacedRound{before: *r, verdict: verdict}
		}
		r.roll(time.Now())
	} else if named && (r.ws.priorID(id) || r.ws.active != (wsResponseID{}) && id != r.ws.active) {
		return false
	} else if success && !named && !r.ws.created && r.index > 1 {
		return false
	}
	if named {
		r.ws.active = id
	}
	return true
}

var wsErrorEvent = []byte("error")

// observeWSFrame runs before the continuation ACK gate and before client.Write.
// The return value is eligibility for the actual downstream delivery count.
func (r *round) observeWSFrame(p *Proxy, ctx context.Context, sel *api.Selection, reqModel string, groupID int64, f []byte) bool {
	kind := classifyResponsesWSData(f)
	if r.pendingWSTerminal() {
		early := r.ws.raced
		if kind != respFrameCreated {
			return false
		}
		event, ok := wsLifecycleFields(f)
		if !ok || event.id != (wsResponseID{}) && (event.id == r.ws.active || r.ws.priorID(event.id)) {
			return false
		}
		if early.advanced {
			// Only a second unsolicited successor exhausts the checkpoint. Apply
			// backpressure here rather than retain a queue or guess round numbers.
			select {
			case sent := <-early.verdict:
				r.resolveRaced(p, ctx, sel, reqModel, groupID, sent)
			case <-ctx.Done():
				return false
			}
		} else {
			// A distinct created starts its own round, not proof that the SDK sent
			// the provisional one. Keep both outcomes until their ordinals are known.
			early.before, early.beforeFailure = *r, early.failure
			early.before.ws.raced = nil
			early.advanced, early.failure = true, streamFailure{}
		}
		r.roll(time.Now())
		r.ws.active, r.ws.created = event.id, true
		return true
	}
	var pe *sserelay.PayloadError
	switch kind {
	case respFrameInterrupt:
		return false
	case respFrameDelta:
		if r.state == RoundOpen {
			return true
		}
		c := r.ws.creates
		if c.published.Load() == c.consumed {
			return false
		}
		id, ok := wsFirstDeltaID(f)
		return ok && r.acceptWS(id, false, false)
	case respFrameLifecycle:
		return r.state == RoundOpen
	case respFrameOther, respFrameUnparsed, respFrameOutputDone:
		pe = sserelay.AsPayloadError(sserelay.Event{Data: f})
		if pe == nil && kind != respFrameOutputDone {
			return r.state == RoundOpen
		}
	}
	if kind.usageTerminal() {
		if !r.observeTerminal(p, f, sel) {
			return false
		}
		if r.ws.raced == nil {
			p.settleRound(ctx, r, sel, reqModel, groupID)
		}
		return true
	}
	event, ok := wsLifecycleFields(f)
	if !ok {
		return false
	}
	if kind == respFrameItemDone || kind == respFrameOutputDone && pe == nil {
		if kind == respFrameOutputDone && event.id == (wsResponseID{}) {
			return r.state == RoundOpen // 无 ID 的尾帧不足以新开一轮。
		}
		if !r.acceptWS(event.id, false, false) {
			return false
		}
		if kind == respFrameItemDone {
			r.counts.addItemDone(countOutputElement(event.item, r.counts.imgOn))
		}
		return true
	}
	created := kind == respFrameCreated
	if !r.acceptWS(event.id, created, false) {
		// Pipelined backend: the next distinct created supersedes the active
		// binding. Its missing terminal cannot be supplied by a later stale frame.
		if !created || r.state != RoundOpen || r.ws.priorID(event.id) || !r.ws.creates.take() {
			return false
		}
		r.abortWSRound(p, ctx, sel, reqModel, groupID, classifyStreamFailure(io.ErrUnexpectedEOF))
		r.roll(time.Now())
		r.ws.active = event.id
	}
	if created {
		r.ws.created = true
		return true
	}
	failure := streamFailure{ET: domain.ErrAbort}
	if kind != respFrameCancelled {
		if pe == nil {
			if len(event.failure) != 0 && event.failure[0] == '{' {
				f = event.failure // response.failed carries its declaration in response.error
			}
			pe = sserelay.AsPayloadError(sserelay.Event{Event: wsErrorEvent, Data: f})
		}
		failure = classifyPayloadFailure(pe, event.status, domain.TruncateErrMsg(pe.Error()))
		if r.index == 1 && failure.Status == 0 && kind != respFrameFailed && kind != respFrameRejected && credential.ChannelOf(sel.CredentialType) != credential.ChannelCodex {
			// A statusless third-party signal can precede the real terminal.
			r.ws.legacy = pe
			return false
		}
	}
	if early := r.ws.raced; early != nil {
		early.failure = failure
		return false
	}
	r.abortWSRound(p, ctx, sel, reqModel, groupID, failure)
	return false
}

func (r *round) abortWSRound(p *Proxy, ctx context.Context, sel *api.Selection, reqModel string, groupID int64, failure streamFailure) {
	base := mergeDispatchBase(ctx, wsDispatchedBase(sel, reqModel, r.StartedAt))
	sent := r.businessN > 0
	var outcome AttemptOutcome
	if failure.ET == domain.ErrAbort {
		outcome = wsOutcomeForClientAbort(base, sent, r.usageSnapshot(), r.ttft)
	} else {
		outcome = wsOutcomeForUpstreamError(base, r.usageSnapshot(), r.ttft)
	}
	_ = p.reportWSOutcome(ctx, outcome, sel, r, groupID, reqModel, sent, false, nil, &failure)
}

func (r *round) classifyClose(uc *websocket.CloseError, ue, ce, pe error) (relayEnd, error) {
	if r.ws.result == ResultFailed {
		return relayEndUpstreamError, nil
	}
	// response.cancelled 只声明轮结果；客户端仍在线，按真实关闭方向传播握手。
	end, cause := relayClassify(uc, ue, ce, pe, r.completed())
	if r.state == RoundOpen && end != relayEndClientAbort {
		if r.ws.legacy != nil {
			return relayEndUpstreamError, r.ws.legacy
		}
		if end == relayEndUpstreamClosed && uc != nil && (r.index > 1 || r.businessN == 0) {
			// A normal close cannot complete an unanswered create. Preserve the
			// initial delivered, done-only stream's existing close convention.
			return relayEndUpstreamError, *uc
		}
	}
	return end, cause
}
