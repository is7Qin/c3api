// SPDX-License-Identifier: AGPL-3.0-or-later

package proxy

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"strings"
	"time"
	"unsafe"

	"github.com/is7qin/c3api/internal/risk"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// An escaped byte can take up to six wire bytes. Never unquote an unbounded
// token or use parseStringValue here: routing deliberately preserves some escapes.
const riskSessionWireMax = 6*256 + 2

func (rm *reqMeta) riskSession(scratch []byte) (value, source string) {
	if rm.headerKey != 0 {
		header := sessionHeaders[rm.headerKey-1]
		value, source = firstHeaderValue(rm.ingressHeaders, header.key), header.source
	} else {
		if len(rm.convBody) == 0 || len(rm.convBody) > riskSessionWireMax {
			return "", ""
		}
		decoded, err := jsontext.AppendUnquote(scratch, rm.convBody)
		if err != nil {
			return "", ""
		}
		// Borrow the caller's private scratch just through Verify/Observe. Verify
		// copies to its digest buffer; Observe clones before enqueueing.
		value, source = unsafe.String(unsafe.SliceData(decoded), len(decoded)), frameAffinityKeys[rm.bodyKey]
	}
	if len(value) > 256 || rm.credentialEcho(value) {
		return "", ""
	}
	return value, source
}

// These headers are exclusions, never candidate identifiers. The engine also
// drops known credential prefixes. Keep trailing base64 padding distinct from
// cookie assignments and do not fall through to a lower-priority alias.
func (rm *reqMeta) credentialEcho(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || strings.Contains(strings.TrimRight(s, "="), "=") {
		return true
	}
	h := rm.ingressHeaders
	if s == strings.TrimPrefix(firstHeaderValue(h, "Authorization"), "Bearer ") || s == firstHeaderValue(h, "X-Api-Key") || s == firstHeaderValue(h, "X-Goog-Api-Key") {
		return true
	}
	for _, v := range h["Cookie"] {
		for part := range strings.SplitSeq(v, ";") {
			if _, val, ok := strings.Cut(part, "="); ok && strings.Trim(val, ` "`) == s {
				return true
			}
		}
	}
	return false
}

// Only pricing may ask for a match. A WS connection reuses its verified
// identity, never the lookup, which includes this round's start and expiry check.
func (p *Proxy) riskMatch(ctx context.Context, keyID, started int64, memo *risk.Identity) bool {
	if p.risk == nil || started <= 0 || keyID <= 0 {
		return false
	}
	rm, _ := ctx.Value(ctxKeyReqMeta{}).(*reqMeta)
	if rm == nil || !rm.HasAffinity || rm.riskObserved || rm.meta.KeyID != keyID {
		return false
	}
	q, ok := p.risk.Lookup(time.Unix(0, started), time.Now())
	if !ok {
		return false
	}
	if memo != nil && *memo != (risk.Identity{}) {
		return q.Match(keyID, *memo)
	}
	var scratch [riskSessionWireMax]byte
	value, _ := rm.riskSession(scratch[:0])
	id := risk.Verify(keyID, value)
	if memo != nil {
		*memo = id
	}
	return q.Match(keyID, id)
}

func cyberRejection(code string) bool {
	if !strings.EqualFold(code, "cyber_policy") {
		return false
	}
	status, ok := sdkbridge.UpstreamStatusFrom(code, "")
	return ok && status == http.StatusBadRequest
}

type riskOrigin uint8

const (
	riskHTTPBody riskOrigin = iota
	riskErrorFrame
	riskTerminalFrame
)

// Relay declarations also include event-only names and response.rejected.
// A terminal's response.error object owns its code, even if empty.
func riskDeclaration(raw []byte, origin riskOrigin) string {
	if !jsontext.Value(raw).IsValid() {
		return ""
	}
	if origin == riskErrorFrame {
		switch errorSelector(responseErrorObject(raw, "type"), nil) {
		case "response.failed", "response.rejected":
			origin = riskTerminalFrame
		}
	}
	if origin == riskTerminalFrame {
		s := selectResponseEnvelope(responseErrorObject(raw, "response"), false)
		if len(s.raw) != 0 && s.raw[0] == '{' {
			return s.code
		}
	}
	return selectResponseEnvelope(raw, origin != riskHTTPBody).code
}

// Only the SDK call sites supply a body. A read must have its own relay
// payload, projected WS event, or direct marker for a lazy HTTP fallback.
func (p *Proxy) riskHTTPError(ctx context.Context, accountID int64, model string, err error, body []byte) {
	if !p.risk.CanObserve() || ctx.Err() != nil {
		return
	}
	if pe, ok := err.(*sserelay.PayloadError); ok {
		p.riskHTTPCode(ctx, accountID, model, pe.Code)
		return
	}
	if statusOf(err) != http.StatusBadRequest || sdkbridge.IsFatal(err) || sdkbridge.ResponsesRetryAdvice(err).Unsent {
		return
	}
	if event, ok := err.(*responsesEventFailure); ok {
		p.riskHTTPCode(ctx, accountID, model, event.source.code)
		return
	}
	if len(body) == 0 {
		raw, fallback := sdkbridge.ResponsesReadPayload(err)
		if !fallback {
			return
		}
		body = raw
	} else if env, ok := err.(*sdkbridge.EnvelopeError); !ok || env.Err == nil || errors.Unwrap(env.Err) != nil {
		// sdkCause preserves a wrapper when the HTTP error came from a transport's history.
		return
	}
	p.riskHTTPCode(ctx, accountID, model, riskDeclaration(body, riskHTTPBody))
}

func (p *Proxy) riskHTTPCode(ctx context.Context, accountID int64, model, code string) {
	if !cyberRejection(code) || ctx.Err() != nil {
		return
	}
	rm, _ := ctx.Value(ctxKeyReqMeta{}).(*reqMeta)
	if rm != nil && !rm.riskObserved {
		rm.riskObserved = true // retries and error + failed share a single HTTP owner
		rm.observeRisk(p.risk, accountID, model, *p.risk.NewEvent())
	}
}

func (rm *reqMeta) observeRisk(e *risk.Engine, accountID int64, model string, ev risk.Event) {
	var scratch [riskSessionWireMax]byte
	session, source := rm.riskSession(scratch[:0])
	if session == "" {
		return
	}
	if len(model) > 256 || rm.credentialEcho(model) {
		model = ""
	}
	ev.UserID, ev.KeyID, ev.GroupID = rm.meta.UserID, rm.meta.KeyID, rm.meta.GroupID
	ev.AccountID, ev.Model, ev.Session, ev.Source = accountID, model, session, source
	e.Observe(ev)
}
