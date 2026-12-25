// SPDX-License-Identifier: AGPL-3.0-or-later
// Hard-continuation wiring for the Responses REST/WS callers. The binding
// authority is internal/continuation (single store, single key format).
//
// REST streams are no longer gated: the first valid response id frame is
// snapshotted at the write seam and enqueued to the async bind worker
// (ContBindWorker) — business frames go out immediately, binding is batched
// and best-effort, and its failures are only observable (never written back to
// the current response). A previous_response_id request resolves that binding
// and pins the dispatch to it — missing, expired, conflicting, revision-stale
// or Redis-unavailable all fail closed, and a hard-continuation request never
// migrates to another account. WS keeps its synchronous ACK-before-visible
// gate (wsContFrame/ws_relay.go), and non-streaming Responses keep the
// synchronous bind. Codex credentials never take part in continuation: no
// Codex transport (direct or protocol-converted stream, non-streaming, WS)
// writes a binding. A plan with no non-Codex candidate (pure Codex group)
// skips resolution entirely — no Redis lookup, and a continuation-store
// outage does not 503 there. Otherwise a previous_response_id is still
// resolved first (resolveContinuationBinding): a hit pins as usual (an id produced by an API
// key account pins back to it even when the first reservation is Codex); a
// miss with a Codex first reservation does not 410 — hardContinuation=false
// and the field is left to the SDK whitelist; a miss otherwise still 410s,
// and a store outage stays fail-closed 503 (an API-key-produced id cannot be
// told apart, and Codex would silently drop it). BPS never takes part either:
// when the selected account is BPS no resolution happens; the id is left in the
// request for the SDK. An unresolved predecessor excludes static candidates
// from subsequent reservations, including after a permitted Codex miss.
// Ordinary requests (no previous_response_id, non-Responses formats) issue
// zero continuation Redis commands; Redis traffic on the Codex conversation
// path comes from the SDK conversation book (design §3: zero Redis on a
// local hit, write-back batched by its worker), not from this file.

package proxy

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json/jsontext"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/domain"
)

const (
	// contProtocolREST / contProtocolWS are the protocol tags of the canonical
	// continuation tuple. REST and WS are separate continuation surfaces: an id
	// produced on one is not resolvable on the other (fail-closed on missing).
	contProtocolREST = "responses"
	contProtocolWS   = "responses-ws"
)

var (
	// contOpTimeout bounds one Redis round trip (ACK or lookup). var = test
	// seam (Redis-outage cases fail fast without sleeps).
	contOpTimeout = 2 * time.Second
	// contWSAckTimeout bounds the upstream read while a WS session still has
	// no ACKed binding (no overall WS stream timeout exists by design).
	contWSAckTimeout = 10 * time.Second
)

// contMaxBuffer caps bytes held invisible before the first response id is ACKed.
// WS pending buffer only — REST streams are ungated since ①. const: no test
// rewrites it (unlike contOpTimeout/contWSAckTimeout).
const contMaxBuffer = 1 << 20

// Fail-closed continuation errors. Messages carry no raw ids, keys or
// upstream detail (anti-pattern 7): the client learns the outcome class only.
var (
	errContAmbiguous   = &formatError{status: http.StatusBadRequest, msg: "invalid request body: duplicate previous_response_id key"}
	errContUnavailable = &formatError{status: http.StatusServiceUnavailable, msg: "continuation state unavailable"}
	errContNotFound    = &formatError{status: http.StatusGone, msg: "previous response not found"}
	errContStale       = &formatError{status: http.StatusConflict, msg: "previous response binding is stale"}
	errContConflict    = &formatError{status: http.StatusBadGateway, msg: "response binding conflict"}
)

// contBind records respID → canonical dispatched-attempt identity. The
// identity is read from the loop-owned dispatch observation (plan-canonical
// route/fingerprint/revision — never a placeholder); without it the bind fails
// closed. nil = store unwired (tests / not deployed) or respID empty → no-op.
func (p *Proxy) contBind(ctx context.Context, protocolTag, respID string, groupID int64) *formatError {
	if p.cont == nil || respID == "" {
		return nil
	}
	req, ok := dispatchBinding(ctx, protocolTag, respID, groupID)
	if !ok {
		return errContUnavailable
	}
	opCtx, cancel := context.WithTimeout(ctx, contOpTimeout)
	defer cancel()
	st, err := p.cont.Bind(opCtx, req)
	if err != nil {
		return errContUnavailable
	}
	switch st {
	case "created", "refreshed":
		return nil
	case "conflict":
		return errContConflict
	default:
		return errContUnavailable
	}
}

// contBindWired reports whether the REST streaming async bind path is wired
// (store + worker). Call sites use it to keep the unwired path zero-behaviour
// (no enqueue, no counting).
func (p *Proxy) contBindWired() bool { return p.cont != nil && p.contBinder != nil }

// contEnqueue snapshots the bindable response id at the SSE write seam and
// hands it to the async bind worker. Unwired (store or worker nil) is a no-op
// with zero behaviour change. When wired, an id that cannot be attributed (empty
// id, no loop-owned dispatch observation, no request meta, undecodable
// fingerprint) is counted on the worker and never written to Redis. The snapshot
// is taken here (values are copied) — the worker never sees the request ctx,
// dispatch or relay slices.
func (p *Proxy) contEnqueue(ctx context.Context, protocolTag, respID string, groupID int64) {
	if p.cont == nil || p.contBinder == nil {
		return
	}
	req, ok := dispatchBinding(ctx, protocolTag, respID, groupID)
	if !ok {
		p.contBinder.DropUnattributed()
		return
	}
	p.contBinder.Enqueue(req)
}

// Sync, queued and WS ACKs use the same dispatch, never a later plan or view.
func dispatchBinding(ctx context.Context, protocolTag, respID string, groupID int64) (continuation.BindRequest, bool) {
	d := dispatchFromContext(ctx)
	rm, _ := ctx.Value(ctxKeyReqMeta{}).(*reqMeta)
	if respID == "" || d == nil || rm == nil || rm.meta.UserID <= 0 {
		return continuation.BindRequest{}, false
	}
	fpBytes, err := hex.DecodeString(string(d.base.Fingerprint))
	if err != nil || len(fpBytes) != len(domain.CandidateFingerprintVal{}) {
		return continuation.BindRequest{}, false
	}
	var fp domain.CandidateFingerprintVal
	copy(fp[:], fpBytes)
	return continuation.BindRequest{
		UserID:           rm.meta.UserID,
		GroupID:          groupID,
		RouteClassID:     domain.RouteClassIDVal(pipelineID(string(d.base.RouteClassID))),
		ProtocolTag:      protocolTag,
		ContinuationID:   respID,
		AccountID:        d.base.AccountID,
		Fingerprint:      fp,
		IdentityRevision: int64(d.base.IdentityRevision),
		Egress:           d.pin,
	}, true
}

// REST and WS first frames share this check. A present but empty first value
// can hide a second ID. Only a hit needs the decoded-key duplicate scan.
func firstPreviousResponseID(body []byte) (id string, duplicate bool) {
	prev := gjson.GetBytes(body, "previous_response_id")
	if prev.Exists() && duplicateTopLevelKey(body, []string{"previous_response_id"}) != "" {
		return "", true
	}
	return prev.String(), false
}

// contResolve looks up the binding for a previous_response_id. The route class
// is the plan-canonical identity of the request (the same value contBind wrote
// — never a re-derivation that can diverge from the compiled bucket the plan
// actually resolved). An unwired store fails closed: without the binding
// authority the continuation cannot be pinned to its owning account.
//
// the settled attempt threads in (no CurrentAttempt on the hot path).
func (p *Proxy) contResolve(ctx context.Context, userID, groupID int64, protocolTag, prevID string, attempt api.Attempt) (*continuation.Binding, *formatError) {
	return p.contResolveClass(ctx, userID, groupID, protocolTag, prevID, attempt.RouteClassID)
}

// A binding-only plan can resolve the actual matched class even while all
// candidates are busy. It has no Attempt yet and must not fabricate one.
func (p *Proxy) contResolveClass(ctx context.Context, userID, groupID int64, protocolTag, prevID, class string) (*continuation.Binding, *formatError) {
	if p.cont == nil {
		return nil, errContUnavailable
	}
	rc := domain.RouteClassIDVal(pipelineID(class))
	// A provisional winner may still be in account admission. Only the lookup
	// inherits its absolute deadline, never the actual dispatch or a later bind.
	// The single final-spill winner still gets its normal bounded lookup.
	deadline := time.Now().Add(contOpTimeout)
	if rm, _ := ctx.Value(ctxKeyReqMeta{}).(*reqMeta); rm != nil && rm.wait.enforceDeadline() && rm.wait.deadline.Before(deadline) {
		deadline = rm.wait.deadline
	}
	opCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	b, ok, err := p.cont.Lookup(opCtx, userID, groupID, rc, protocolTag, prevID)
	if err != nil {
		return nil, errContUnavailable
	}
	if !ok {
		return nil, errContNotFound
	}
	return b, nil
}

func (d *dispatchObservation) matchesBinding(b continuation.Binding) bool {
	return d.base.AccountID == b.AccountID && int64(d.base.IdentityRevision) == b.IdentityRevision &&
		d.pin == b.Egress && pipelineID(string(d.base.Fingerprint)) == b.Fingerprint
}

// An established socket cannot repin. Files already check their own binding
// against both this dispatch and the predecessor, so only non-file creates enter.
func (p *Proxy) checkWSPrevious(ctx context.Context, frame []byte) *formatError {
	var fields [2][]byte
	if scanUniqueTopLevelKeys(frame, []string{"type", "previous_response_id"}, fields[:]) != "" {
		return errInvalidMedia
	}
	typ, raw := fields[0], fields[1]
	if raw == nil || typ != nil && !modelStringEquals(typ, "response.create") {
		return nil
	}
	if raw[0] != '"' {
		return errInvalidMedia
	}
	previous := gjson.ParseBytes(raw).Str
	if previous == "" {
		return nil
	}
	d := dispatchFromContext(ctx)
	rm, _ := ctx.Value(ctxKeyReqMeta{}).(*reqMeta)
	if d == nil || rm == nil {
		return errContUnavailable
	}
	b, e := p.contResolveClass(ctx, rm.meta.UserID, rm.meta.GroupID, contProtocolWS, previous, string(d.base.RouteClassID))
	if e != nil {
		return e
	}
	if !d.matchesBinding(*b) {
		return errContStale
	}
	return nil
}

// contFrameID extracts the response id a frame makes continuable: the
// response object id (created/in_progress/completed events) or the flat
// response_id (delta events). bytes.Contains prefilter keeps non-id frames
// zero-parse (hot-path discipline).
func contFrameID(frame []byte) string {
	if !bytes.Contains(frame, []byte(`"id"`)) && !bytes.Contains(frame, []byte(`"response_id"`)) {
		return ""
	}
	if id := gjson.GetBytes(frame, "response.id").String(); id != "" {
		return id
	}
	return gjson.GetBytes(frame, "response_id").String()
}

// Per-frame output for the static WS gate only. The round observer supplies
// selectors it already parsed and holds an immediate failure until release.
type wsContObservation struct {
	id                         wsResponseID
	longID                     []byte
	checked, invalid, terminal bool
	failure                    streamFailure
	item                       outputCounts
}

// Non-lifecycle frames need only the two selectors. Either spelling of an ID
// ends in id" or contains a Unicode escape. An escaped key is not absence.
func (o *wsContObservation) probe(f []byte) {
	o.checked = true
	// One search for both literal names; item_id and call_id are neither.
	// Only a miss needs the escape probe. The selector scan itself always
	// checks for duplicates, including escaped spellings of a literal match.
	for rest := f; ; {
		i := bytes.Index(rest, []byte(`id"`))
		if i < 0 {
			if !bytes.Contains(f, backslashUBytes) {
				return
			}
			break
		}
		if i > 0 && rest[i-1] == '"' || bytes.HasSuffix(rest[:i], []byte(`"response_`)) {
			break
		}
		rest = rest[i+3:]
	}
	var ok bool
	o.id, ok = wsSelectorID(f, o)
	o.invalid = !ok
}

// Materialize only a changed ID for Redis. A long token was validated by
// wsID; if it is missing or undecodable, don't pass an empty ID to contBind.
func (p *Proxy) bindWSID(ctx context.Context, tag string, o *wsContObservation, groupID int64) *formatError {
	var v []byte
	switch {
	case int(o.id.size) <= len(o.id.value):
		v = o.id.value[:o.id.size]
	case len(o.longID) > 2 && bytes.IndexByte(o.longID, '\\') < 0:
		v = o.longID[1 : len(o.longID)-1]
	default:
		var scratch [386]byte
		var err error
		v, err = jsontext.AppendUnquote(scratch[:0], o.longID)
		if err != nil {
			return errContUnavailable
		}
	}
	if len(v) == 0 {
		return errContUnavailable
	}
	return p.contBind(ctx, tag, string(v), groupID)
}

// One buffered frame can contribute at most one tool/image. Keep that fact
// in the frame's padding, not a second queue or another JSON traversal.
type wsContFrame struct {
	typ            websocket.MessageType
	frame          []byte
	business       bool
	web, file, img uint8
}

// The item triggering the first ACK is also part of this release even though
// its bytes never enter the queue. A successful terminal always absorbs all
// observed items (or its authoritative response.output override).
func (r *round) discardWSPrefix(pending []wsContFrame, item outputCounts) {
	if r.completed() {
		return
	}
	for _, missed := range pending {
		item.Web += int64(missed.web)
		item.File += int64(missed.file)
		item.Img += int64(missed.img)
	}
	r.counts.doneWeb -= item.Web
	r.counts.doneFile -= item.File
	r.counts.doneImg -= item.Img
}

func (r *round) flushWSPrefix(ctx context.Context, client *websocket.Conn, pending []wsContFrame, trigger outputCounts) error {
	for i, pf := range pending {
		if err := client.Write(ctx, pf.typ, pf.frame); err != nil {
			r.discardWSPrefix(pending[i:], trigger)
			return err
		}
		if pf.business {
			r.businessN++
		}
	}
	return nil
}
