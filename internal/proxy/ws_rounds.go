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
	status                       int
	failure, usage, output, item []byte
}

func wsLifecycleFields(f []byte) (wsLifecycle, bool) {
	// Small, compact envelopes can be checked and projected in one walk. Don't
	// speculatively walk a large output that will need the general decoder.
	if len(f) > 0 && len(f) <= 4096 && f[0] == '{' {
		var event wsLifecycle
		var ids [2][]byte
		if event.compactObject(f, 0, 0, &ids) == len(f) {
			id, ok := wsFrameID(ids[0], ids[1])
			if !ok {
				return wsLifecycle{}, false
			}
			event.id = id
			return event, true
		}
	}
	return wsStrictLifecycleFields(f)
}

// compactObject accepts only plain ASCII strings, unsigned integers, literals,
// validated arrays and shallow compact objects. Any uncertainty restarts jsontext
// on the original frame. Level 0 is the envelope, 1 its response, 2+ ignored.
func (e *wsLifecycle) compactObject(f []byte, start, level int, ids *[2][]byte) int {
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
			i = e.compactObject(f, v, next, ids)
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
				ids[0] = f[v:i]
			case "status":
				n, _ := parseStrictIntToken(f[v:i])
				e.status = int(n)
			case "item":
				e.item = f[v:i]
			}
		} else if level == 1 {
			switch string(key) {
			case "id":
				ids[1] = f[v:i]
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
	return wsLifecycle{id: id, status: int(n), failure: nested[1], usage: nested[2], output: nested[3], item: top[3]}, true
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
	named := id.size != 0
	if r.state != RoundOpen {
		if success && !named || named && (id == r.ws.active || r.ws.active.size == 0 && r.ws.priorID(id)) {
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
	} else if named && (r.ws.priorID(id) || r.ws.active.size != 0 && id != r.ws.active) {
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
		if !ok || event.id.size != 0 && (event.id == r.ws.active || r.ws.priorID(event.id)) {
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
		if kind == respFrameOutputDone && event.id.size == 0 {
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
