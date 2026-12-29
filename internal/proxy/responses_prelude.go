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
)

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
	var queued bool
	if valid {
		id, queued, valid = preludeFields(ev.Data, kind)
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
	switch o.stage {
	case openingCreated:
		if named && info.Protocol && id.size == 0 {
			return sserelay.Hold
		}
		if named && kind == preludeCreated && !queued && id.size != 0 {
			o.stage, o.id = openingProgress, id
		} else {
			o.stage = openingOff
		}
	case openingProgress:
		if named && kind == preludeProgress && !queued && id.size != 0 && id == o.id {
			o.stage = openingBound
			return sserelay.Publish
		}
		*o = responsesOpening{}
	}
	return sserelay.Hold
}

// Validate the entire object once, including unknown subtrees and escaped
// duplicate keys. The following scans only project fields from that object.
func preludeFields(data []byte, kind responsePreludeKind) (id wsResponseID, queued, ok bool) {
	if !isJSONObjectRoot(data) || !jsontext.Value(data).IsValid() {
		return id, false, false
	}
	const (
		idField = iota
		status
		failure
		usage
		output
		item
		part
		response
	)
	keys := [...]string{
		idField: "response_id", status: "status", failure: "error", usage: "usage",
		output: "output", item: "item", part: "part", response: "response",
	}
	var top [len(keys)][]byte
	if scanUniqueTopLevelKeys(data, keys[:], top[:]) != "" ||
		top[failure] != nil || !preludeNull(top[usage]) || !preludeEmptyOutput(top[output]) ||
		!preludeAdded(top[item], kind == preludeItemAdded) || !preludeAdded(top[part], kind == preludePartAdded) {
		return id, false, false
	}
	queued = modelStringEquals(top[status], "queued")
	if !queued && !preludeNull(top[status]) && string(top[status]) != "200" && !modelStringEquals(top[status], "in_progress") {
		return id, false, false
	}
	var nested [response][]byte
	if raw := top[response]; raw != nil {
		keys[idField] = "id"
		if !isJSONObjectRoot(raw) || scanUniqueTopLevelKeys(raw, keys[:response], nested[:]) != "" ||
			!preludeNull(nested[failure]) || !preludeNull(nested[usage]) || !preludeEmptyOutput(nested[output]) ||
			!preludeNull(nested[item]) || !preludeNull(nested[part]) {
			return id, false, false
		}
		if s := nested[status]; s != nil && !modelStringEquals(s, "in_progress") {
			if !modelStringEquals(s, "queued") {
				return id, false, false
			}
			queued = true
		}
	}
	id, ok = wsFrameID(top[idField], nested[idField])
	return id, queued, ok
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
