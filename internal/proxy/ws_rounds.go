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
	"github.com/is7qin/c3api/internal/risk"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// The first create (including the pre-read path) owns the initial open round.
// Only subsequent creates publish tickets. FIFO consumption needs a count, not
// a list of requests, and the client loop has at most one Write in progress.
type wsCreates struct {
	mu        sync.Mutex // relay's endMu; never held over I/O
	writing   sync.WaitGroup
	published atomic.Uint64 // two units per confirmed create; low bit = pending Write
	consumed  atomic.Uint64 // advanced only by the reader; writer checks for outstanding tickets
	verdict   chan bool
	// Latest write only. If a later create overtakes an unclaimed ticket its
	// start is no longer provable, so skip the charge rather than guess.
	pendingAt     int64 // protected by mu
	confirmedAt   atomic.Int64
	accountID     int64
	pendingOrigin *scheduler.QuotaOrigin // protected by mu, withdrawn with the intent
	origin        atomic.Pointer[scheduler.QuotaOrigin]
	older         atomic.Pointer[wsQuotaBoundary]
	refusal       *sdkbridge.QuotaRejection // reader sets once under mu to fence later writes
	// Reader-owned, like consumed. A tentative round rollback never copies or
	// restores this connection's verified identity.
	identity risk.Identity
}

// The common FIFO has one source. Only an actual change while earlier
// confirmed tickets remain needs a boundary, never an entry per create.
type wsQuotaBoundary struct {
	through uint64
	origin  *scheduler.QuotaOrigin
	older   *wsQuotaBoundary
}

// Confirmed tickets always precede an in-flight intent. Only the latter
// needs to rendezvous with the writer: the SDK may still reject it locally.
func (c *wsCreates) claim() (bool, <-chan bool, int64, *scheduler.QuotaOrigin) {
	consumed := c.consumed.Load()
	n := c.published.Load()
	if n == consumed+1 {
		c.mu.Lock()
		defer c.mu.Unlock()
		n = c.published.Load()
		if n == consumed+1 {
			c.published.Store(consumed) // reserved here; Write must not post it again
			c.verdict = make(chan bool, 1)
			return true, c.verdict, c.pendingAt, c.pendingOrigin
		}
	}
	if n == consumed {
		return false, nil, 0, nil
	}
	consumed += 2
	// The writer publishes a boundary before changing origin. Don't retire
	// the ticket until its source is frozen, even if another write overtakes it.
	origin := c.origin.Load()
	if b := c.older.Load(); b != nil {
		for prev := b; prev != nil && consumed <= prev.through; {
			origin = prev.origin
			// Only the reader traverses published links. Release a spent
			// source even when newer tickets keep the FIFO nonempty.
			next := prev.older
			if next != nil && consumed >= next.through {
				prev.older = nil
			}
			prev = next
		}
		if consumed >= b.through {
			c.older.CompareAndSwap(b, nil)
		}
	}
	c.consumed.Store(consumed)
	started := c.confirmedAt.Load()
	// A writer publishes its pending bit before changing confirmedAt. A
	// failed write may restore the count but never changes the timestamp.
	if c.published.Load() != consumed {
		started = 0
	}
	return true, nil, started, origin
}

// Only after cancellation and writing.Wait: there are no reversible intents left.
func (c *wsCreates) remaining() uint64 {
	return (c.published.Load() - c.consumed.Load()) / 2
}

func (c *wsCreates) write(ctx context.Context, up wsRelayTransport, typ websocket.MessageType, frame []byte, started int64, origin *scheduler.QuotaOrigin) error {
	// Fence registration against the final snapshot after cancellation.
	c.mu.Lock()
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	if c.refusal != nil {
		c.mu.Unlock()
		return context.Canceled
	}
	c.writing.Add(1)
	base := c.published.Load()
	c.pendingAt, c.pendingOrigin = started, origin
	c.published.Store(base + 1)
	c.mu.Unlock()
	written := false
	defer func() {
		c.mu.Lock()
		if c.verdict != nil {
			c.verdict <- written
			c.verdict = nil
		} else {
			if written {
				if prev := c.origin.Load(); prev != origin {
					if base > c.consumed.Load() && !origin.SameAuthority(prev, c.accountID) {
						c.older.Store(&wsQuotaBoundary{base, prev, c.older.Load()})
					}
					c.origin.Store(origin)
				}
				c.confirmedAt.Store(started)
				base += 2
			}
			c.published.Store(base)
		}
		c.pendingOrigin = nil
		c.mu.Unlock()
		c.writing.Done()
	}()
	err := up.Write(ctx, typ, frame)
	written = err == nil
	return err
}

// A short decoded ID fits in the digest slot itself. The tag distinguishes
// lengths (including embedded NULs), absent IDs and full SHA-256 digests.
type wsResponseID struct {
	value [sha256.Size]byte
	size  uint8 // 0 absent, 1..32 literal, 33 digest
}

// Only allocated when a reply races Write. Keep counting real delivery on the
// reader's provisional round, but delay irreversible effects until confirmation.
// The checkpoint contains no frame bytes or copied synchronization primitives.
type wsRacedRound struct {
	before                   round // immutable: an open round here means a tentative takeover
	verdict                  <-chan bool
	failure                  streamFailure
	independent              bool         // created after settlement can stand even if the Write fails
	prefixWriteFailed        bool         // only the foreground can still be releasing a pre-ACK prefix
	nextOnSend, nextOnReject bool         // which binding had ended when the successor arrived
	advanced                 *wsHeldRound // provisional round while a successor is live
	fallback                 *wsHeldRound // a reply to the still-open binding during takeover
	read                     chan context.Context
	reply                    chan wsReadResult
}

type wsHeldRound struct {
	round
	failure streamFailure
}

func (h *wsHeldRound) terminal() bool {
	return h != nil && (h.completed() || h.failure.ET != "")
}

func (r *round) pendingWSTerminal() bool {
	return r.ws.raced != nil && (r.completed() || r.ws.raced.failure.ET != "")
}

// held is the binding not represented by the foreground round. Once a
// history has taken the successor, its previous terminal no longer counts.
func (e *wsRacedRound) held() *wsHeldRound {
	if !e.nextOnReject {
		return e.fallback
	}
	if !e.nextOnSend {
		return e.advanced
	}
	return nil
}

// A distinct created cannot displace a live binding until the second Write
// succeeds. Project matching replies for the withdrawal path too; no frame is
// retained or replayed. The original counters stay frozen for a real takeover.
func (e *wsRacedRound) fallbackFor(id wsResponseID) *wsHeldRound {
	if e == nil || e.before.state != RoundOpen {
		return nil
	}
	if e.fallback == nil && (id.size == 0 || id == e.before.ws.active) {
		e.fallback = &wsHeldRound{round: e.before}
	}
	h := e.held()
	if h == nil || h.terminal() || id.size != 0 && id != h.ws.active {
		return nil
	}
	return h
}

// A successor can follow either terminal, but not replace a still-open
// binding. Freeze both eligibilities at created, not at the later verdict.
func (e *wsRacedRound) advance(r *round, id wsResponseID) {
	e.nextOnSend = r.pendingWSTerminal()
	e.nextOnReject = e.before.state != RoundOpen || e.fallback.terminal()
	e.advanced = &wsHeldRound{round: *r, failure: e.failure}
	e.advanced.ws.raced = nil
	e.failure = streamFailure{}
	r.roll(time.Now())
	r.ws.active, r.ws.created, r.ws.unsolicited = id, true, true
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
			rd.abortWSRound(p, ctx, sel, reqModel, groupID, failure, rd == r && early.prefixWriteFailed)
		}
	}
	prior := early.advanced
	if !sent && !early.independent {
		// Withdraw the provisional create. A still-open binding may itself have
		// reached a terminal while the writer was returning a local rejection.
		prev := &early.before
		if a := early.fallback; a != nil {
			prev = &a.round
			settle(prev, a.failure)
		}
		if !early.nextOnReject {
			*r = *prev
			return
		}
		r.index-- // the independent successor keeps its place, not the failed write
		r.ws.last, r.ws.siwcBase = prior.ws.last, prev.ws.siwcBase
	} else {
		if early.before.state == RoundOpen {
			early.before.abortWSRound(p, ctx, sel, reqModel, groupID, classifyStreamFailure(io.ErrUnexpectedEOF), false)
		}
		if prior != nil {
			prior.ws.unsolicited = !sent
			settle(&prior.round, prior.failure)
			if !early.nextOnSend {
				*r = prior.round
				return
			}
			r.ws.siwcBase = prior.ws.siwcBase
		} else {
			r.ws.unsolicited = !sent
		}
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
	origin       *scheduler.QuotaOrigin
	raced        *wsRacedRound
	active, last wsResponseID
	siwcBase     wsResponseID // only a confirmed create's successful lifecycle can replace it
	created      bool
	lifecycleID  bool // ID seen in created or a success, not inferred from an item or delta
	unsolicited  bool
	riskExcluded bool                   // known prior ID or triggering rejection; never change relay or SIWC ownership
	started      int64                  // ingress start for billing, not response arrival (StartedAt); zero if unknown
	result       AttemptResult          // settled failure/cancellation, never a second health event
	legacy       *sserelay.PayloadError // ambiguous, statusless third-party first-round payload
}

// wsPlainEnd only consumes a complete ASCII string with no escape or control
// characters. Everything else needs jsontext's full Unicode/escape checks.
func wsPlainEnd(f []byte, quote int) int {
	for i := quote + 1; i < len(f); i++ {
		c := f[i]
		if c == '"' {
			return i + 1
		}
		if c == '\\' || c < ' ' || c >= 0x80 {
			break
		}
	}
	return -1
}

func wsID(raw []byte) (wsResponseID, bool) {
	if raw == nil || string(raw) == "null" {
		return wsResponseID{}, true
	}
	if len(raw) >= 2 && raw[0] == '"' && wsPlainEnd(raw, 0) == len(raw) {
		return wsDecodedID(raw[1 : len(raw)-1])
	}
	var scratch [386]byte
	v, err := jsontext.AppendUnquote(scratch[:0], raw)
	if err != nil {
		return wsResponseID{}, false
	}
	return wsDecodedID(v)
}

func wsDecodedID(v []byte) (wsResponseID, bool) {
	if len(bytes.TrimSpace(v)) == 0 {
		return wsResponseID{}, false
	}
	if len(v) > sha256.Size {
		return wsResponseID{sha256.Sum256(v), sha256.Size + 1}, true
	}
	var id wsResponseID
	id.size = uint8(copy(id.value[:], v))
	return id, true
}

// Only lifecycle frames need identity. Keep the usage and output views from the
// same scan for settlement; none of these slices survives the frame.
type wsLifecycle struct {
	id                           wsResponseID
	longID                       []byte // wire token for binding a digest-sized ID; never retained
	status                       int
	failure, usage, output, item []byte
}

// Project directly into a fresh frame-local view. A fallback must overwrite
// every field, including any partial result from the compact walk.
func (e *wsLifecycle) scan(f []byte) bool {
	if len(f) > 0 && len(f) <= 4096 && f[0] == '{' && e.compactObject(f, 0, 0) == len(f) {
		return true
	}
	var ok bool
	*e, ok = wsStrictLifecycleFields(f)
	return ok
}

// compactObject already validated the token: strings are plain ASCII and
// need no second scan or unquoting. Either selector can be null or omitted.
func (e *wsLifecycle) compactID(raw []byte) bool {
	if raw[0] == 'n' {
		return true
	}
	if raw[0] != '"' {
		return false
	}
	id, ok := wsDecodedID(raw[1 : len(raw)-1])
	if !ok || e.id.size != 0 && id != e.id {
		return false
	}
	e.id = id
	if id.size > sha256.Size {
		e.longID = raw
	}
	return true
}

// compactObject accepts only plain ASCII strings, unsigned integers, literals,
// validated arrays and shallow compact objects. Any uncertainty restarts jsontext
// on the original frame. Level 0 is the envelope, 1 its response, 2+ ignored.
func (e *wsLifecycle) compactObject(f []byte, start, level int) int {
	if level > 3 {
		return -1
	}
	i := start + 1
	if i < len(f) && f[i] == '}' {
		return i + 1
	}
	var seen [4]uint64
	for i < len(f) && f[i] == '"' {
		end := wsPlainEnd(f, i)
		if end <= i+2 || end+1 >= len(f) || f[end] != ':' {
			return -1
		}
		key := f[i+1 : end-1]
		// Identical names always collide; a false positive just takes the
		// strict path. Escaped names never reach this check.
		h := key[0]*33 + key[len(key)/2] + byte(len(key))
		bit := uint64(1) << (h & 63)
		if seen[h>>6]&bit != 0 {
			return -1
		}
		seen[h>>6] |= bit
		v := end + 1
		switch f[v] {
		case '"':
			i = wsPlainEnd(f, v)
		case '{':
			next := level + 1
			if level == 0 && string(key) != "response" {
				next = 2
			}
			i = e.compactObject(f, v, next)
		case '[':
			// Arrays are opaque here. Keep duplicate-name/UTF-8 checks for
			// their entire contents without parsing the envelope again.
			i = skipValue(f, v)
			if i < 0 || !jsontext.Value(f[v:i]).IsValid() {
				return -1
			}
		case 'n', 't', 'f':
			i = skipValue(f, v)
		default:
			if f[v] < '0' || f[v] > '9' {
				return -1
			}
			i = v + 1
			if f[v] != '0' {
				for i < len(f) && f[i] >= '0' && f[i] <= '9' {
					i++
				}
			}
		}
		if i < 0 || i >= len(f) {
			return -1
		}
		if level == 0 {
			switch string(key) {
			case "response_id":
				if !e.compactID(f[v:i]) {
					return -1
				}
			case "status":
				n, _ := parseStrictIntToken(f[v:i])
				e.status = int(n)
			case "item":
				e.item = f[v:i]
			}
		} else if level == 1 {
			switch string(key) {
			case "id":
				if !e.compactID(f[v:i]) {
					return -1
				}
			case "error":
				e.failure = f[v:i]
			case "usage":
				e.usage = f[v:i]
			case "output":
				e.output = f[v:i]
			}
		}
		switch f[i] {
		case '}':
			return i + 1
		case ',':
			i++
		default:
			return -1
		}
	}
	return -1
}

func wsStrictLifecycleFields(f []byte) (wsLifecycle, bool) {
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
	return wsLifecycle{id: id, longID: wsLongID(id, top[1], nested[0]), status: int(n), failure: nested[1], usage: nested[2], output: nested[3], item: top[3]}, true
}

func wsFrameID(direct, nested []byte) (wsResponseID, bool) {
	if nested == nil {
		return wsID(direct)
	}
	if direct == nil {
		return wsID(nested)
	}
	a, valid := wsID(nested)
	b, validB := wsID(direct)
	if !valid || !validB || a.size != 0 && b.size != 0 && a != b {
		return wsResponseID{}, false
	}
	if a.size == 0 {
		a = b
	}
	return a, true
}

func wsLongID(id wsResponseID, direct, nested []byte) []byte {
	if id.size <= sha256.Size {
		return nil
	}
	if nested != nil && string(nested) != "null" {
		return nested
	}
	return direct
}

// A first delta replacing created only needs stale-ID discrimination. Skip
// content and unrelated values; do not validate the entire delta as a terminal.
func wsFirstDeltaID(f []byte) (wsResponseID, bool) {
	return wsSelectorID(f, nil)
}

func wsSelectorID(f []byte, ack *wsContObservation) (wsResponseID, bool) {
	var top [2][]byte
	if scanUniqueTopLevelKeys(f, []string{"response_id", "response"}, top[:]) != "" {
		return wsResponseID{}, false
	}
	raw := top[0]
	if top[1] != nil {
		var sub [1][]byte
		if scanUniqueTopLevelKeys(top[1], []string{"id"}, sub[:]) != "" {
			return wsResponseID{}, false
		}
		if raw == nil {
			raw = sub[0]
		} else if sub[0] != nil {
			id, ok := wsFrameID(raw, sub[0])
			if ack != nil {
				ack.longID = wsLongID(id, raw, sub[0])
			}
			return id, ok
		}
	}
	if ack != nil && len(raw) > sha256.Size+2 {
		// Decoding never lengthens the token. bindWSID only needs the
		// original bytes if the decoded value doesn't fit in the digest slot.
		ack.longID = raw
	}
	return wsID(raw)
}

// After an independent created, last may be provisional. Until Write resolves,
// neither that ID nor the checkpoint's last confirmed ID can bind the successor.
func (w *wsRounds) priorID(id wsResponseID) bool {
	return id == w.last || id == w.siwcBase || w.raced != nil && w.raced.advanced != nil && id == w.raced.advanced.ws.last
}

// A distinct created remains sufficient without a ticket. A direct success
// needs both a ticket and a new ID; failures need only the ticket.
func (r *round) acceptWS(id wsResponseID, created, success bool) bool {
	named := id.size != 0
	if r.state != RoundOpen {
		prior := named && r.ws.priorID(id) // roll replaces last with the active ID
		if success && !named || named && (id == r.ws.active || id == r.ws.siwcBase || r.ws.active.size == 0 && prior) {
			return false
		}
		ok, verdict, started, origin := r.ws.creates.claim()
		if !ok && !created {
			return false
		}
		if verdict != nil {
			r.ws.raced = &wsRacedRound{before: *r, verdict: verdict, independent: created}
		}
		r.roll(time.Now())
		r.ws.unsolicited, r.ws.riskExcluded, r.ws.started, r.ws.origin = !ok, prior, started, origin
	} else if named && (r.ws.priorID(id) || r.ws.active.size != 0 && id != r.ws.active) {
		return false
	} else if success && !named && !r.ws.created && r.index > 1 {
		return false
	}
	if named {
		r.ws.active = id
		if created || success {
			r.ws.lifecycleID = true
		}
	}
	return true
}

var wsErrorEvent = []byte("error")

// Large native declarations have already passed lifecycle validation. SSE caps
// parsing at 4 KiB; keep its no-message policy but don't lose the SDK selectors.
func wsPayloadError(f []byte) *sserelay.PayloadError {
	pe := sserelay.AsPayloadError(sserelay.Event{Event: wsErrorEvent, Data: f})
	if len(f) <= 4<<10 {
		return pe
	}
	pe.Code, pe.Type = errorPayloadSelectors(f)
	return pe
}

// Error declarations only. Skip messages of any size; no frame bytes survive.
func errorPayloadSelectors(f []byte) (code, typ string) {
	var top [3][]byte
	var inner [2][]byte
	scanUniqueTopLevelKeys(f, []string{"code", "type", "error"}, top[:])
	scanUniqueTopLevelKeys(top[2], []string{"code", "type"}, inner[:])
	return errorSelector(inner[0], top[0]), errorSelector(inner[1], top[1])
}

func errorSelector(raw, fallback []byte) string {
	if len(raw) <= 2 || raw[0] != '"' {
		raw = fallback
	}
	// At most 64 escaped ASCII bytes; never truncate a longer value into a hit.
	var scratch [6*64 + 2]byte
	if len(raw) <= 2 || raw[0] != '"' || len(raw) > len(scratch) {
		return ""
	}
	v, err := jsontext.AppendUnquote(scratch[:0], raw)
	if err != nil || len(v) > 64 {
		return ""
	}
	return string(v)
}

type wsWireAction uint8

const (
	wsPass   wsWireAction = iota
	wsDrop                // sensitive declaration, stale or awaiting the write verdict
	wsReject              // emit only the approved error during shutdown
)

type wsFrameDecision struct {
	business  bool
	action    wsWireAction
	completed bool // accepted source completion, not incomplete or a duplicate
}

// Wire safety is independent of ownership. Only an accepted round may settle
// a refusal, and only frames actually delivered count as business traffic.
func (r *round) observeWS(p *Proxy, ctx context.Context, sel *api.Selection, reqModel string, groupID int64, f []byte, ack *wsContObservation) wsFrameDecision {
	var decision wsFrameDecision
	kind := classifyResponsesWSData(f)
	early := r.ws.raced
	if kind == respFrameDelta {
		if r.state == RoundOpen {
			return wsFrameDecision{business: early == nil || early.failure.ET == ""}
		}
		c := r.ws.creates
		if early != nil || c.published.Load() == c.consumed.Load() {
			return decision
		}
		if ack != nil {
			ack.probe(f)
			return wsFrameDecision{business: !ack.invalid && r.acceptWS(ack.id, false, false)}
		}
		id, ok := wsFirstDeltaID(f)
		return wsFrameDecision{business: ok && r.acceptWS(id, false, false)}
	}
	pending := r.pendingWSTerminal()
	var pe *sserelay.PayloadError
	var declaration bool
	switch kind {
	case respFrameInterrupt:
		return decision
	case respFrameLifecycle:
		return wsFrameDecision{business: !pending && r.state == RoundOpen}
	case respFrameError, respFrameFailed, respFrameRejected:
		declaration = true
	case respFrameOther, respFrameUnparsed, respFrameOutputDone, respFrameProtocol:
		ev := sserelay.Event{Data: f}
		pe = sserelay.AsPayloadError(ev)
		declaration = pe != nil
		// The bounded payload prefilter misses spaced/large bare errors.
		// Only an untyped frame needs the same declaration hint as HTTP.
		if !declaration && kind == respFrameUnparsed && credential.ChannelOf(sel.CredentialType) == credential.ChannelCodex {
			_, declaration, _ = scanResponsesFrameType(ev)
		}
	}
	var refusal sdkbridge.QuotaRejection
	if declaration && credential.ChannelOf(sel.CredentialType) == credential.ChannelCodex {
		refusal = sdkbridge.InspectResponsesFailure(f)
		if refusal.QuotaReason != "" || refusal.Unsafe {
			decision.action = wsDrop
		}
	}
	// A protocol label must not hide a payload error or claim a create ticket.
	if kind == respFrameProtocol && !declaration {
		return decision
	}
	if (kind == respFrameOther || kind == respFrameUnparsed) && pe == nil && decision.action == wsPass {
		return wsFrameDecision{business: !pending && r.state == RoundOpen}
	}
	if ack == nil && pending && kind != respFrameCreated && early.before.state != RoundOpen {
		return decision
	}
	var event wsLifecycle
	ok := event.scan(f)
	if ack != nil {
		ack.id, ack.longID, ack.checked, ack.invalid = event.id, event.longID, true, !ok
		ack.terminal = kind.usageTerminal() || kind == respFrameFailed || kind == respFrameError || kind == respFrameCancelled || kind == respFrameRejected || pe != nil
	}
	if !ok {
		return decision
	}
	if kind == respFrameCreated {
		if pending || early != nil && early.held().terminal() {
			if event.id.size != 0 && (event.id == r.ws.active || r.ws.priorID(event.id)) {
				return decision
			}
			if early.advanced == nil {
				early.advance(r, event.id)
				return wsFrameDecision{business: true}
			}
			// A second successor exhausts the checkpoint. After backpressure,
			// recheck the recovered binding instead of unconditionally rolling it.
			select {
			case sent := <-early.verdict:
				r.resolveRaced(p, ctx, sel, reqModel, groupID, sent)
				if r.ws.creates.refusal != nil {
					return wsFrameDecision{action: wsReject}
				}
				early = nil
			case <-ctx.Done():
				return decision
			}
		}
		if !r.acceptWS(event.id, true, false) {
			// Only a confirmed second create can retire an active binding. On a
			// read-before-write race, keep both outcomes until the verdict.
			if r.state != RoundOpen || r.ws.priorID(event.id) || early != nil {
				return decision
			}
			ok, verdict, started, origin := r.ws.creates.claim()
			if !ok {
				return decision
			}
			if verdict == nil {
				r.abortWSRound(p, ctx, sel, reqModel, groupID, classifyStreamFailure(io.ErrUnexpectedEOF), false)
			} else {
				r.ws.raced = &wsRacedRound{before: *r, verdict: verdict}
			}
			r.roll(time.Now())
			r.ws.active, r.ws.lifecycleID, r.ws.started, r.ws.origin = event.id, true, started, origin
		}
		r.ws.created = true
		return wsFrameDecision{business: true}
	}
	fallback := early.fallbackFor(event.id)
	if kind.usageTerminal() {
		if fallback != nil {
			fallback.observeWSTerminal(p, &event, sel)
		}
		if pending || !r.observeWSTerminal(p, &event, sel) {
			return decision
		}
		if r.ws.raced == nil {
			p.settleRound(ctx, r, sel, reqModel, groupID)
		}
		return wsFrameDecision{business: true, completed: kind == respFrameCompleted}
	}
	if kind == respFrameItemDone || kind == respFrameOutputDone && pe == nil {
		if kind == respFrameOutputDone && event.id.size == 0 {
			return wsFrameDecision{business: !pending && r.state == RoundOpen} // 无 ID 的尾帧不足以新开一轮。
		}
		current := !pending && r.acceptWS(event.id, false, false)
		if kind == respFrameItemDone && (current || fallback != nil) {
			counts := countOutputElement(event.item, r.counts.imgOn)
			if current {
				r.counts.addItemDone(counts)
				if ack != nil {
					ack.item = counts
				}
			}
			if fallback != nil {
				fallback.counts.addItemDone(counts)
			}
		}
		return wsFrameDecision{business: current}
	}
	// Don't let a known prior ID claim a fresh ticket after an intervening
	// success. A tentative takeover may still restore the old binding.
	stale := decision.action == wsDrop && event.id.size != 0 && r.ws.priorID(event.id)
	current := !pending && !stale && r.acceptWS(event.id, false, false)
	if !current && fallback == nil {
		return decision
	}
	// Only an owned Codex declaration can supply a rejection. The SDK needs
	// the whole message, not just response.error; retain only its fixed code.
	codex := credential.ChannelOf(sel.CredentialType) == credential.ChannelCodex
	var code string
	var status int
	if codex && decision.action == wsPass && (kind == respFrameError || kind == respFrameFailed) {
		code, status = sdkbridge.ResponsesInputRejection(nil, f)
	}
	var failure streamFailure
	switch {
	case decision.action == wsDrop:
		// Keep facts, never raw frame text, in raced and held snapshots.
		if refusal.Unsafe {
			failure = failureFromStatus(502)
			failure.Message = errUnsafeResponsesFailure.Error()
		} else {
			failure.Status, failure.ET, failure.Message = 429, domain.Err429, domain.ResponsesQuotaMessage
		}
		failure.wsRefusal = new(refusal)
	case kind == respFrameCancelled:
		failure.ET = domain.ErrAbort
	case status != 0:
		failure = failureFromStatus(status)
		failure.Message = code
	default:
		if pe == nil {
			payload := f
			if len(event.failure) != 0 && event.failure[0] == '{' {
				payload = event.failure // preserve the existing health/terminal projection
			}
			pe = wsPayloadError(payload)
		}
		failure = classifyPayloadFailure(pe, event.status, pe.Error())
		if p.risk.CanObserve() && codex {
			code := pe.Code
			if kind == respFrameFailed || kind == respFrameRejected {
				// The terminal owns response.error itself, not an envelope inside it.
				code = riskDeclaration(f, riskTerminalFrame)
			} else if kind == respFrameError && event.failure != nil {
				// A plain error owns error.code (or code), not response.error.
				code = riskDeclaration(f, riskErrorFrame)
			}
			if cyberRejection(code) {
				failure.riskEvent = p.risk.NewEvent()
			}
		}
	}
	// An anonymous error can be ambiguous for the first round but terminal
	// for its provisional replacement. Decide per receiver, not per frame.
	holdLegacy := func(rd *round) bool {
		if rd.index != 1 || pe == nil || failure.Status != 0 || kind == respFrameFailed || kind == respFrameRejected || codex {
			return false
		}
		rd.ws.legacy = pe
		return true
	}
	if fallback != nil && !holdLegacy(&fallback.round) {
		fallback.failure = failure
	}
	if !current || holdLegacy(r) {
		return decision
	}
	if early := r.ws.raced; early != nil {
		early.failure = failure
		return decision
	}
	if ack != nil {
		ack.failure = failure // after the prefix is delivered or discarded, before the next Read
		return decision
	}
	r.abortWSRound(p, ctx, sel, reqModel, groupID, failure, false)
	if r.ws.creates.refusal != nil {
		decision.action = wsReject
	}
	return decision
}

func (r *round) abortWSRound(p *Proxy, ctx context.Context, sel *api.Selection, reqModel string, groupID int64, failure streamFailure, writeFailed bool) {
	// No confirmed create, including a withdrawn takeover.
	if failure.wsRefusal != nil && r.ws.unsolicited {
		return
	}
	if failure.riskEvent != nil && !r.ws.unsolicited && !r.ws.riskExcluded && !r.billingSettled {
		r.ws.riskExcluded = true // never surcharge this triggering round
		if rm, ok := ctx.Value(ctxKeyReqMeta{}).(*reqMeta); ok {
			rm.observeRisk(p.risk, sel.AccountID, reqModel, *failure.riskEvent)
		}
	}
	base := mergeDispatchBase(ctx, wsDispatchedBase(sel, reqModel, r.StartedAt))
	sent := r.businessN > 0
	var outcome AttemptOutcome
	if failure.ET == domain.ErrAbort {
		outcome = wsOutcomeForClientAbort(base, sent, r.usageSnapshot(), r.ttft)
	} else {
		outcome = wsOutcomeForUpstreamError(base, r.usageSnapshot(), r.ttft)
	}
	_ = p.reportWSOutcome(ctx, outcome, sel, r, groupID, reqModel, sent, writeFailed, nil, &failure)
}

// Keep the complete decoded legacy declaration until reportWSOutcome, just
// like an immediate failure.
func wsCloseFailure(cause error) streamFailure {
	if pe, ok := cause.(*sserelay.PayloadError); ok {
		return classifyPayloadFailure(pe, 0, pe.Error())
	}
	return classifyStreamFailure(cause)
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
