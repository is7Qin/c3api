// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

import (
	"bytes"
	"io"
	"net/http"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/domain"
)

type CapacityDecision = codexsdk.CapacityDecision

const (
	CapacityOrdinary = codexsdk.CapacityOrdinary
	CapacityOrdered  = codexsdk.CapacityOrdered
	CapacityVeto     = codexsdk.CapacityVeto
	CapacityUpgrade  = codexsdk.CapacityUpgrade
)

// ResponsesCapacityCall is for the immediate Codex backend RESTStream result
// with WS selected. Identify the target before checking legacy eligibility:
// a regular capacity prewarm without Unsent must veto even ordinary failover.
func ResponsesCapacityCall(err error, fallback WSFallbackEvent) CapacityDecision {
	env, ok := err.(*EnvelopeError)
	if !ok || env == nil {
		return CapacityDecision{}
	}
	he, ok := env.Err.(*codexsdk.HTTPError)
	if !ok || he == nil {
		return CapacityDecision{}
	}
	d := codexsdk.ResponsesCapacityDecision(he)
	switch d.Kind {
	case CapacityOrdered:
		if !ResponsesCapacityRefusal(env, RESTStream, domain.CodexResponsesTransportWS, fallback) {
			return CapacityDecision{Kind: CapacityVeto}
		}
	case CapacityUpgrade:
		// The SDK proved a complete, direct 5xx with an empty JSON object.
		// The host still owns status retryability and the current hop.
		if fallback != (WSFallbackEvent{}) || env.Status != he.StatusCode || he.Code != "" ||
			env.Body != string(he.Raw) || !capacityDialMatches(he) {
			return CapacityDecision{}
		}
	}
	return d
}

// ResponsesCapacityRead needs the original Read error before marking or Close.
func ResponsesCapacityRead(body io.ReadCloser, err error) CapacityDecision {
	return codexsdk.WSReadDecision(body, err)
}

// ResponsesCapacityTarget is a veto-only check for an identified failure event.
func ResponsesCapacityTarget(raw []byte) bool {
	return codexsdk.ResponsesCapacityTarget(raw)
}

// ResponsesInputPortable checks the logical Responses input before SDK shaping.
func ResponsesInputPortable(body []byte) bool {
	return codexsdk.ResponsesInputPortable(body)
}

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
		switch {
		case e.Unwrap() != nil: // Only an immediate DialError proves an upgrade rejection.
			if !directWS || event || !capacityDialMatches(e) {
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
	if q.Unsafe || q.QuotaReason != "" || len(raw) == 0 {
		return false
	}
	if entry != WSDial && env.Body != string(raw) { // translation must still agree; never parse the public copy
		return false
	}
	a := ResponsesRetryAdvice(env.Err)
	if a.Forbidden || event && !a.Unsent {
		return false
	}
	kind := codexsdk.ClassifyResponsesCapacity(raw, event)
	return kind == codexsdk.CapacityTurn && a.Unsent || kind == codexsdk.CapacityRegular && !a.Unsent
}

func capacityDialMatches(he *codexsdk.HTTPError) bool {
	dial, ok := he.Unwrap().(*codexsdk.DialError)
	return ok && dial != nil && dial.StatusCode == he.StatusCode && len(he.Raw) != 0 && bytes.Equal(dial.Body, he.Raw)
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
