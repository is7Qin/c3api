// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/domain"
)

// ResponsesCapacityRefusal accepts only this Responses call's immediate result
// and synchronous fallback event. It never grants replay or reads a stream.
// The caller checks the backend face and call budget before handing off the fact.
func ResponsesCapacityRefusal(err error, entry ResponsesEntrypoint, transport domain.CodexResponsesTransport, fallback WSFallbackEvent) bool {
	env, ok := err.(*EnvelopeError)
	if !ok || env == nil || env.Status != http.StatusTooManyRequests || !transport.Valid() {
		return false
	}
	ws := transport == domain.CodexResponsesTransportWS
	directWS := ws && fallback == (WSFallbackEvent{})
	var raw []byte
	var event bool
	switch e := env.Err.(type) {
	case *codexsdk.DialError:
		if e == nil || entry != WSDial || !directWS || e.StatusCode != env.Status || env.Body != "" {
			return false
		}
		raw = e.Body
	case *codexsdk.HTTPError:
		if e == nil || (entry != RESTStream && entry != RESTNonstream) || e.StatusCode != env.Status || e.Code != "" {
			return false
		}
		raw = e.Raw
		payload, selected := e.ResponsesEventPayload()
		event = payload != nil
		switch cause := e.Unwrap(); {
		case cause != nil: // Only an immediate DialError proves an upgrade rejection.
			dial, ok := cause.(*codexsdk.DialError)
			if !ok || dial == nil || !directWS || event || dial.StatusCode != env.Status || !bytes.Equal(dial.Body, raw) {
				return false
			}
		case event:
			if selected || !directWS {
				return false
			}
		case ws && !capacityPreBusinessFallback(fallback):
			return false
		}
	default:
		return false
	}
	// Only inspect the concrete producer above. The SDK marks retained prefixes
	// and unverified HTTP responses Unsafe even when the bytes form valid JSON.
	q := ResponsesRejectionOf(env.Err)
	if q.Unsafe || q.QuotaReason != "" || len(raw) == 0 || len(raw) > 256<<10 { // SDK firstFrameGuardMaxBytes
		return false
	}
	if entry != WSDial && env.Body != string(raw) { // translation must still agree; never parse the public copy
		return false
	}
	a := ResponsesRetryAdvice(env.Err)
	if a.Forbidden || event && !a.Unsent {
		return false
	}
	return matchesCapacityRefusal(raw, event, a.Unsent)
}

// A rejected POST cannot account for a preceding WS business write (peer 1009).
func capacityPreBusinessFallback(e WSFallbackEvent) bool {
	switch e.Reason {
	case WSFallbackUpgrade426:
		return e.Phase == WSFallbackHandshake
	case WSFallbackLocalOversize:
		return e.Phase == WSFallbackPrewarm || e.Phase == WSFallbackBusiness
	case WSFallbackPeer1009:
		return e.Phase == WSFallbackPrewarm
	}
	return false
}

func matchesCapacityRefusal(raw []byte, event, unsent bool) bool {
	const message = "Codex is at capacity, please try again later"
	// Only rule out definite misses. Escaped spellings still need the strict decoder.
	if !bytes.Contains(raw, []byte(message)) && bytes.IndexByte(raw, '\\') < 0 {
		return false
	}
	var v struct {
		Type       string         `json:"type"`
		Status     jsontext.Value `json:"status"`
		StatusCode jsontext.Value `json:"status_code"`
		RequestID  jsontext.Value `json:"request_id"`
		Headers    jsontext.Value `json:"headers"`
		Error      struct {
			Message string         `json:"message"`
			Code    string         `json:"code"`
			Type    string         `json:"type"`
			Param   string         `json:"param"`
			Headers jsontext.Value `json:"headers"`
		} `json:"error"`
	}
	// JSON v2 rejects duplicate names and resets explicit null strings to "".
	// The event must declare its type; a transport rejection may omit it.
	if !event {
		v.Type = "error"
	}
	if json.Unmarshal(raw, &v, json.RejectUnknownMembers(true)) != nil || v.Type != "error" || v.Error.Message != message {
		return false
	}
	if v.RequestID != nil && v.RequestID.Kind() != '"' ||
		v.Headers != nil && v.Headers.Kind() != '{' || v.Error.Headers != nil && v.Error.Headers.Kind() != '{' {
		return false
	}
	status := v.Status
	if status == nil {
		status = v.StatusCode
	} else if v.StatusCode != nil {
		return false
	}
	if (event || status != nil) && string(status) != "429" {
		return false
	}
	if turn := codexsdk.IsResponsesTurnLimit(v.Error.Code, v.Error.Type); turn || unsent {
		return turn && unsent
	}
	// Status is already proven. Check each selector independently so a known
	// code cannot mask an input or exhaustion type (or vice versa).
	for _, s := range [...]string{v.Error.Code, v.Error.Type} {
		if s == "" {
			continue
		}
		if n, ok := UpstreamStatusFrom(s, ""); !ok || n != http.StatusTooManyRequests || codexsdk.IsQuotaExhaustion(s) {
			return false
		}
	}
	return true
}
