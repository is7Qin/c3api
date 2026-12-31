// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"encoding/json/jsontext"

	"github.com/is7qin/c3api/pkg/sserelay"
)

// Use the classifier's literal for the explicit SSE name. Never infer a
// missing name or select data.type again while checking disclosure.
var preludeNames = [...][]byte{
	preludeCodexMetadata:   codexMetadataTypeBytes,
	preludeWebsocketTiming: websocketTimingTypeBytes,
	preludeCreated:         createdTypeBytes,
	preludeProgress:        inProgressTypeBytes,
	preludeQueued:          queuedTypeBytes,
	preludeMetadata:        metadataTypeBytes,
	preludeItemAdded:       outputItemAddedTypeBytes,
	preludePartAdded:       contentPartAddedTypeBytes,
}

type openingStage uint8

const (
	openingOff openingStage = iota
	openingCreated
	openingProgress
	openingBound

	// Codex backend only. The same anonymous prefix and ID pairing as
	// disclosure, but a verified pair remains held and can never Publish.
	retryCreated
	retryProgress
	retryPaired
)

func (o *responsesOpening) retryPossible() bool {
	return o.stage == retryCreated || o.stage == retryProgress || o.stage == retryPaired
}

// A zero opening checks disclosure only. No borrowed bytes survive inspect.
type responsesOpening struct {
	stage openingStage
	id    wsResponseID
}

// action runs after source sampling. Only a complete, mapped event may
// release the queue. After a Defer the relay owns ordering until business.
func (o *responsesOpening) action(ev sserelay.Event, info responsesFrameInfo, state sserelay.FrameState, frame []byte, drop, firstTerminal, terminalSeen bool) sserelay.FrameAction {
	if state.Residual || drop || len(frame) == 0 {
		if !state.Comment && o.stage != openingBound {
			o.stage = openingOff
		}
		return sserelay.Drop
	}
	if !terminalSeen && info.Kind == respFrameUnparsed && bytes.HasPrefix(bytes.TrimSpace(ev.Data), []byte("[DONE]")) {
		if o.stage != openingBound {
			o.stage = openingOff
		}
		return sserelay.Drop
	}
	if firstTerminal {
		return sserelay.WriteThrough
	}
	if state.Phase == sserelay.Streaming || info.Content {
		return sserelay.Write
	}
	if state.Comment || state.Pending {
		return sserelay.Hold
	}
	if o.stage != openingBound && (state.Phase == sserelay.Published || !state.FitsPrelude(len(frame))) {
		o.stage = openingOff // a safe overflow is not a matched opening
	}
	return o.inspect(ev, info)
}

func (o *responsesOpening) inspect(ev sserelay.Event, info responsesFrameInfo) sserelay.FrameAction {
	kind := info.prelude
	named := len(ev.Event) != 0 && string(ev.Event) != "message"
	valid := kind != preludeUnknown && (!named || bytes.Equal(ev.Event, preludeNames[kind]))
	var id wsResponseID
	var queued, retrySafe bool
	if valid {
		id, queued, valid, retrySafe = preludeFields(ev.Data, kind)
	}
	if o.stage == openingBound {
		if !valid || id.size != 0 && id != o.id {
			return sserelay.Defer
		}
		return sserelay.Hold
	}
	if !valid {
		*o = responsesOpening{}
		return sserelay.Defer
	}

	// A safe but non-matching frame stays displayable. It still consumes the
	// only opportunity to publish, except for a named, anonymous prefix.
	if o.retryPossible() && (!retrySafe || queued || o.stage == retryPaired) {
		o.stage = openingOff
	}
	switch o.stage {
	case openingCreated, retryCreated:
		if named && info.Protocol && id.size == 0 {
			return sserelay.Hold
		}
		if named && kind == preludeCreated && !queued && id.size != 0 {
			o.id = id
			if o.stage == retryCreated {
				o.stage = retryProgress
			} else {
				o.stage = openingProgress
			}
		} else {
			o.stage = openingOff
		}
	case openingProgress, retryProgress:
		if named && kind == preludeProgress && !queued && id.size != 0 && id == o.id {
			if o.stage == retryProgress {
				o.stage = retryPaired
				return sserelay.Hold
			}
			o.stage = openingBound
			return sserelay.Publish
		}
		*o = responsesOpening{}
	}
	return sserelay.Hold
}

// Validate the entire object once, including unknown subtrees and escaped
// duplicate keys. Disclosure and retry share one projection, never a policy.
func preludeFields(data []byte, kind responsePreludeKind) (id wsResponseID, queued, ok, retrySafe bool) {
	if !isJSONObjectRoot(data) || !jsontext.Value(data).IsValid() {
		return
	}
	var top, nested preludeLayer
	if !top.scan(data, kind, false) || top.response != nil && (!isJSONObjectRoot(top.response) || !nested.scan(top.response, kind, true)) {
		return
	}
	id, ok = wsFrameID(top.id, nested.id)
	return id, top.queued || nested.queued, ok, ok && !top.unsafe && !nested.unsafe
}

// All views are local to preludeFields. A field outside the no-result list
// only disarms retry; return false solely for the original disclosure vetoes.
type preludeLayer struct {
	id, response   []byte
	queued, unsafe bool
}

func (p *preludeLayer) scan(data []byte, kind responsePreludeKind, nested bool) bool {
	var buf [6 * len("parallel_tool_calls")]byte
	for i := skipSpace(data, skipSpace(data, 0)+1); data[i] != '}'; {
		key, v, next := preludeMember(data, i, buf[:0])
		i = next
		switch string(key) {
		case "response_id":
			p.unsafe = p.unsafe || nested
			if !nested {
				p.id = v
			}
		case "id":
			p.unsafe = p.unsafe || !nested
			if nested {
				p.id = v
			}
		case "response":
			p.unsafe = p.unsafe || nested || kind != preludeCreated && kind != preludeProgress
			if !nested {
				p.response = v
			}
		case "status":
			p.queued = modelStringEquals(v, "queued")
			if !p.queued && !modelStringEquals(v, "in_progress") && (nested || !preludeNull(v) && string(v) != "200") {
				return false
			}
		case "error":
			if !nested || !preludeNull(v) {
				return false
			}
		case "usage":
			if !preludeNull(v) {
				return false
			}
		case "output":
			if !preludeEmptyOutput(v) {
				return false
			}
		case "item", "part":
			p.unsafe = true
			if !preludeAdded(v, !nested && (string(key) == "item" && kind == preludeItemAdded || string(key) == "part" && kind == preludePartAdded)) {
				return false
			}
		case "incomplete_details":
			p.unsafe = p.unsafe || !preludeNull(v)
		case "tool_calls":
			p.unsafe = p.unsafe || !preludeEmptyOutput(v)
		case "output_text", "delta":
			p.unsafe = p.unsafe || !preludeNull(v) && string(v) != `""`
		case "headers":
			p.unsafe = p.unsafe || nested || !preludeHeadersSafe(v)
		case "type", "sequence_number", "event_id":
			p.unsafe = p.unsafe || nested
		case "object", "model", "created_at", "instructions", "tools", "tool_choice", "parallel_tool_calls", "metadata", "temperature", "top_p", "max_output_tokens", "text", "reasoning", "service_tier", "store":
			p.unsafe = p.unsafe || !nested
		default:
			p.unsafe = true
		}
	}
	return true
}

// Input is a validated object. Only short ASCII field names can match;
// unquote escaped spellings into caller-owned scratch, never into a map.
func preludeMember(data []byte, i int, buf []byte) (key, value []byte, next int) {
	key, end := parseJSONString(data, i)
	if len(key) <= cap(buf) && bytes.IndexByte(key, '\\') >= 0 {
		key, _ = jsontext.AppendUnquote(buf, data[i:end])
	}
	start := skipSpace(data, skipSpace(data, end)+1)
	end = skipValue(data, start)
	next = skipSpace(data, end)
	if data[next] == ',' {
		next = skipSpace(data, next+1)
	}
	return key, data[start:end], next
}

func preludeHeadersSafe(raw []byte) bool {
	if raw[0] != '{' {
		return false
	}
	var buf [6 * len("x-should-retry")]byte
	for i := skipSpace(raw, 1); raw[i] != '}'; {
		key, _, next := preludeMember(raw, i, buf[:0])
		if len(key) == len("retry-after") && bytes.EqualFold(key, []byte("retry-after")) ||
			len(key) == len("x-should-retry") && bytes.EqualFold(key, []byte("x-should-retry")) {
			return false
		}
		i = next
	}
	return true
}

func preludeNull(raw []byte) bool {
	return raw == nil || string(raw) == "null"
}

func preludeEmptyOutput(raw []byte) bool {
	return preludeNull(raw) || raw[0] == '[' && skipSpace(raw, 1) == len(raw)-1
}

func preludeAdded(raw []byte, allowed bool) bool {
	if preludeNull(raw) {
		return true
	}
	if !allowed || !isJSONObjectRoot(raw) {
		return false
	}
	var fields [4][]byte
	if scanUniqueTopLevelKeys(raw, []string{"type", "error", "usage", "status"}, fields[:]) != "" ||
		!nonEmptyJSONString(fields[0]) || !preludeNull(fields[1]) || !preludeNull(fields[2]) {
		return false
	}
	// Tool progress states belong only to the added object, never its envelope.
	s := fields[3]
	return preludeNull(s) || modelStringEquals(s, "in_progress") || modelStringEquals(s, "queued") || modelStringEquals(s, "completed") ||
		modelStringEquals(s, "searching") || modelStringEquals(s, "interpreting") || modelStringEquals(s, "generating")
}
