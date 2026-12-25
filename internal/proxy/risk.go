// SPDX-License-Identifier: AGPL-3.0-or-later

package proxy

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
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
	value, source = readConvHeaders(rm.ingressHeaders).sessionValue()
	if value == "" {
		if len(rm.convBody) == 0 || len(rm.convBody) > riskSessionWireMax {
			return "", ""
		}
		decoded, err := jsontext.AppendUnquote(scratch, rm.convBody)
		if err != nil {
			return "", ""
		}
		// Borrow the caller's private scratch just through Match/Observe. Match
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

func (rm *reqMeta) riskMatch(e *risk.Engine, started int64) bool {
	if rm == nil || !rm.HasAffinity || started <= 0 || !e.Enforcing() {
		return false
	}
	var scratch [riskSessionWireMax]byte
	value, _ := rm.riskSession(scratch[:0])
	return e.Match(rm.meta.KeyID, value, time.Unix(0, started), time.Now())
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
	riskHTTPBody  riskOrigin = iota
	riskAggregate            // SDK may return only the selected failure object
	riskBodyRead             // needs an SDK source marker or a relay PayloadError
	riskErrorFrame
	riskTerminalFrame
)

// Only inspect declared failures. A selected error object owns its code;
// siblings and the response subtree of a plain error are not alternatives.
func riskDeclaration(raw []byte, origin riskOrigin) string {
	if !jsontext.Value(raw).IsValid() {
		return ""
	}
	var top [4][]byte
	scanUniqueTopLevelKeys(raw, []string{"error", "code", "response", "type"}, top[:])
	typ := errorSelector(top[3], nil)
	if origin == riskErrorFrame && (typ == "response.failed" || typ == "response.rejected") {
		origin = riskTerminalFrame
	}
	if origin == riskTerminalFrame {
		var nested [1][]byte
		scanUniqueTopLevelKeys(top[2], []string{"error"}, nested[:])
		if len(nested[0]) > 0 && nested[0][0] == '{' {
			top[0], top[1] = nested[0], nil
		}
	}
	var inner [1][]byte
	scanUniqueTopLevelKeys(top[0], []string{"code"}, inner[:])
	if c := inner[0]; c != nil && string(c) != "null" && string(c) != `""` {
		return errorSelector(c, nil)
	}
	switch origin {
	case riskAggregate:
		// The SDK returns the same 400 for a selected failure object and a
		// POST with those exact bytes. Accept only the flat error schema.
		if top[0] != nil || top[1] == nil || top[3] != nil && typ != "error" && !strings.HasSuffix(typ, "_error") {
			return ""
		}
		var selected struct {
			Code    string         `json:"code"`
			Type    string         `json:"type"`
			Message jsontext.Value `json:"message"`
			Param   string         `json:"param"`
		}
		if json.Unmarshal(raw, &selected, json.RejectUnknownMembers(true)) != nil || len(selected.Message) != 0 && selected.Message[0] != '"' {
			return ""
		}
	case riskErrorFrame, riskTerminalFrame:
	default:
		return ""
	}
	return errorSelector(top[1], nil)
}

// SDK call errors and managed WS read errors retain their own source. An
// unrelated HTTP Body.Read error is not evidence about this exchange.
func (p *Proxy) riskHTTPError(ctx context.Context, accountID int64, model string, err error, origin riskOrigin) {
	if !p.risk.CanObserve() || ctx.Err() != nil {
		return
	}
	if pe, ok := errors.AsType[*sserelay.PayloadError](err); ok {
		p.riskHTTPCode(ctx, accountID, model, pe.Code)
		return
	}
	if statusOf(err) != http.StatusBadRequest || sdkbridge.IsFatal(err) || sdkbridge.ResponsesRetryAdvice(err).Unsent {
		return
	}
	code := sdkbridge.HTTPErrorCode(err)
	if code == "" {
		event, fallback := sdkbridge.ResponsesErrorSource(err)
		switch {
		case event || len(sdkbridge.ConvertedWSFrame(ctx, err)) != 0:
			origin = riskErrorFrame
		case fallback:
			origin = riskHTTPBody
		case origin == riskBodyRead:
			return
		}
		code = riskDeclaration(upstreamBody(err), origin)
	}
	p.riskHTTPCode(ctx, accountID, model, code)
}

func (p *Proxy) riskHTTPCode(ctx context.Context, accountID int64, model, code string) {
	if !cyberRejection(code) || ctx.Err() != nil {
		return
	}
	rm, _ := ctx.Value(ctxKeyReqMeta{}).(*reqMeta)
	if rm != nil && !rm.riskObserved {
		rm.riskObserved = true // retries and error + failed share a single HTTP owner
		rm.observeRisk(p.risk, accountID, model, time.Now())
	}
}

func (rm *reqMeta) observeRisk(e *risk.Engine, accountID int64, model string, at time.Time) {
	var scratch [riskSessionWireMax]byte
	session, source := rm.riskSession(scratch[:0])
	if session == "" {
		return
	}
	if len(model) > 256 || rm.credentialEcho(model) {
		model = ""
	}
	e.Observe(risk.Event{UserID: rm.meta.UserID, KeyID: rm.meta.KeyID, GroupID: rm.meta.GroupID,
		AccountID: accountID, Model: model, Session: session, Source: source, At: at})
}
