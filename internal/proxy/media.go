// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

var (
	errMediaUnsupported = &formatError{status: http.StatusBadRequest, msg: "media input requires a compatible native route"}
	errInvalidMedia     = &formatError{status: http.StatusBadRequest, msg: "invalid or ambiguous media input"}
)

// checkWSFollowup runs before patching on the already-selected transport. An
// omitted event type does not exempt a request; opaque controls still pass through.
func (p *Proxy) checkWSFollowup(ctx context.Context, frame []byte, provider credential.Type, headers http.Header) *formatError {
	managed := p.filesEnabled()
	if !json.Valid(frame) {
		if managed && (bytes.Contains(frame, []byte("file_id")) || bytes.Contains(frame, backslashUBytes)) {
			return errInvalidMedia
		}
		return nil
	}
	media, err := inspectMedia(frame, domain.FormatOpenAIResponsesWS, managed)
	if err != nil {
		return errInvalidMedia
	}
	if len(media.files) != 0 {
		if fileHeaderOverride(headers) {
			return errFileHeaders
		}
		if e := p.checkWSFiles(ctx, media); e != nil {
			return e
		}
	} else if credential.ChannelOf(provider) == credential.ChannelStaticKey &&
		(bytes.Contains(frame, []byte("previous_response_id")) || bytes.Contains(frame, backslashUBytes)) {
		if e := p.checkWSPrevious(ctx, frame); e != nil {
			return e
		}
	}
	if !credential.SupportsMedia(provider, media.needs) {
		return errMediaUnsupported
	}
	return nil
}

type mediaInput struct {
	needs    credential.Media
	files    []string
	previous string // checked only alongside managed references, including escaped keys
}

// inspectMedia runs after JSON validation. The byte prefilter can only rule out
// media; quoted text, function schemas and payload data are never evidence.
func inspectMedia(body []byte, format domain.RequestFormat, managed bool) (mediaInput, error) {
	if format == domain.FormatOpenAIImages {
		return mediaInput{}, nil // includes multipart
	}
	if !bytes.Contains(body, []byte("audio")) && !bytes.Contains(body, []byte("video")) &&
		!bytes.Contains(body, []byte("media_user_message")) && !bytes.Contains(body, backslashUBytes) &&
		!(format == domain.FormatGemini && bytes.Contains(body, []byte("mime"))) &&
		!(managed && bytes.Contains(body, []byte("file_id"))) {
		return mediaInput{}, nil
	}
	s := mediaScan{format: format, managed: managed}
	valid, duplicate := s.walk(bytes.TrimSpace(body), mediaRoot, 0)
	if !valid || duplicate && (s.needs != 0 || len(s.files) != 0) {
		return mediaInput{}, errInvalidMedia
	}
	if len(s.files) > 0 && s.previousRaw != nil {
		var id string
		// JSON null decodes into a string without error; WS requires a string when present.
		if s.duplicatePrevious || format == domain.FormatOpenAIResponsesWS && s.previousRaw[0] != '"' || json.Unmarshal(s.previousRaw, &id) != nil {
			return mediaInput{}, errInvalidMedia
		}
		s.previous = id
	}
	return s.mediaInput, nil
}

type mediaScan struct {
	mediaInput
	previousRaw       []byte
	duplicatePrevious bool
	format            domain.RequestFormat
	managed           bool
	refs, audio       int // count occurrences: each carrier needs checking, even after a previous match
}

type mediaScope uint8

const (
	mediaSkip mediaScope = iota
	mediaRoot
	mediaItem // input, messages or contents
	mediaPart // message content or tool result array
	mediaTool
	mediaFunctionResponse // only parts, never the function's arbitrary response object
	mediaData             // Gemini inlineData / fileData
	mediaChatAudio        // Chat messages[].audio, never top-level output preferences
	mediaReplay           // video call output object
	mediaReplayPart       // output.audio or output.frames[]
	mediaSchemaOwner      // function declaration or structured output format
	mediaRejectFile       // a reference here is not a supported carrier
	mediaPrompt           // prompt variable names are arbitrary, even "metadata"
)

var mediaKeys = [...]string{
	"input", "messages", "contents", "content", "parts", "output", "role", "type",
	"tools", "additional_tools", "tool_choice", "inlineData", "fileData", "mimeType",
	"inline_data", "file_data", "mime_type", "input_audio", "audio_url", "video_url", "file_id",
	"systemInstruction", "system_instruction", "video_id", "execution", "functionResponse", "function_response",
	"frames", "audio", "call_id", "id",
}

const _ uint32 = 1 << (len(mediaKeys) - 1) // keep every key representable in seen

// Walk only the structural scopes selected below. Arrays inherit their scope.
// All raw values alias the request; only short keys, tags and IDs are decoded.
func (s *mediaScan) walk(raw []byte, scope mediaScope, depth int) (ok, duplicate bool) {
	if scope == mediaSkip || len(raw) == 0 || raw[0] != '{' && raw[0] != '[' {
		return true, false
	}
	if depth >= 16 {
		return false, false // never silently truncate an unchecked subtree
	}
	var seen uint32
	var duplicateReplay bool
	var carrier mediaCarrier
	for i := skipSpace(raw, 1); i < len(raw)-1; {
		var key string
		if raw[0] == '{' {
			k, next := parseJSONString(raw, i)
			if len(k) <= 6*32 && bytes.Contains(k, backslashUBytes) {
				// Reuse a known spelling without allocating for escaped replay keys.
				for _, name := range mediaKeys {
					if modelStringEquals(raw[i:next], name) {
						key = name
						break
					}
				}
				if key == "" && s.managed {
					key = string(decodeUnicodeEscapes(k))
				}
			} else if len(k) <= 32 {
				key = string(k)
			}
			for bit, name := range mediaKeys {
				if key == name {
					mask := uint32(1) << bit
					// The fallback Files walk searches opaque data for unauthorized
					// references; arbitrary keys there are not protocol fields.
					if seen&mask != 0 && scope != mediaRejectFile && scope != mediaPrompt && scope != mediaSchemaOwner {
						duplicate = true
					}
					seen |= mask
					break
				}
			}
			i = skipSpace(raw, skipSpace(raw, next)+1)
		}
		end := skipValue(raw, i)
		value := raw[i:end]
		child, refs, audio := scope, s.refs, s.audio
		if raw[0] == '{' {
			if s.managed && (key == "file_ids" || key == "file_id" && !s.addFile(scope, value)) {
				return false, false
			}
			child = s.field(scope, key, value)
		} else if s.managed && scope != mediaPrompt && (scope == mediaRoot || value[0] == '[') {
			child = mediaRejectFile // nested arrays cannot stand in for an item
		}
		if valid, dup := s.walk(value, child, depth+1); !valid {
			return false, false
		} else if dup {
			// Object-valued output is opaque unless its enclosing item is a
			// video replay. Its type may come after the output.
			if child == mediaReplay {
				duplicateReplay = true
			} else {
				duplicate = true
			}
		}
		if scope == mediaItem && s.format == domain.FormatOpenAIChat {
			// Role can follow the reference; both must belong to this message.
			if key == "role" && modelStringEquals(value, "assistant") {
				carrier.role = true
			}
			if child == mediaChatAudio && s.audio != audio {
				carrier.audio = carrierDirect
			}
		} else if raw[0] == '{' && (scope == mediaItem && s.responses() || scope == mediaPart && s.managed) {
			carrier.observe(key, value, s.refs != refs, s.audio != audio)
		}
		i = skipSpace(raw, end)
		if raw[i] == ',' {
			i = skipSpace(raw, i+1)
		}
	}
	if scope == mediaItem && carrier.audio != 0 {
		if s.format == domain.FormatOpenAIChat {
			if carrier.role {
				s.needs |= credential.MediaAudio
			}
		} else if !carrier.valid(scope, carrier.audio) {
			s.needs |= credential.MediaEnvelope
		}
	}
	return carrier.files == 0 || carrier.valid(scope, carrier.files), duplicate || duplicateReplay && carrier.valid(scope, carrierReplayOutput)
}

// Type and role may follow content. Check each enclosing item once, keeping
// file authorization separate from the ability to preserve nested audio.
type mediaCarrier struct {
	typ          []byte
	role         bool
	files, audio uint8
}

const (
	carrierDirect uint8 = 1 << iota
	carrierContent
	carrierToolOutput
	carrierReplayOutput
)

func (c *mediaCarrier) observe(key string, raw []byte, hasFile, hasAudio bool) {
	var field uint8
	switch key {
	case "type":
		c.typ = raw
	case "role":
		c.role = raw[0] == '"' && len(raw) > 2
	case "file_id":
		field = carrierDirect
	case "content":
		field = carrierContent
	case "output":
		if raw[0] == '[' {
			field = carrierToolOutput
		}
		if raw[0] == '{' {
			field = carrierReplayOutput
		}
	}
	if hasFile {
		c.files |= field
	}
	if hasAudio {
		c.audio |= field
	}
}

func (c mediaCarrier) valid(scope mediaScope, fields uint8) bool {
	if c.typ == nil {
		return scope == mediaItem && c.role && fields == carrierContent
	}
	if len(c.typ) > 6*32+2 {
		return false
	}
	typ, _ := parseStringValue(c.typ)
	switch string(typ) {
	case "input_file", "input_image", "input_audio", "input_video_reference":
		return fields == carrierDirect
	case "message", "media_user_message":
		return scope == mediaItem && fields == carrierContent
	case "function_call_output", "custom_tool_call_output":
		return scope == mediaItem && fields == carrierToolOutput
	case "video_metadata_call", "video_read_call":
		return scope == mediaItem && fields == carrierDirect
	case "video_metadata_call_output", "video_read_call_output":
		return scope == mediaItem && fields&^(carrierDirect|carrierReplayOutput) == 0
	}
	return false
}

func (s *mediaScan) responses() bool {
	return s.format == domain.FormatOpenAIResponses || s.format == domain.FormatOpenAIResponsesWS
}

func (s *mediaScan) field(scope mediaScope, key string, value []byte) mediaScope {
	switch scope {
	case mediaRoot:
		switch key {
		case "previous_response_id":
			if s.managed && s.responses() {
				s.duplicatePrevious = s.previousRaw != nil
				s.previousRaw = value
			}
		case "input":
			if s.responses() && (!s.managed || value[0] == '[') {
				return mediaItem
			}
		case "messages":
			if s.format == domain.FormatOpenAIChat || s.format == domain.FormatAnthropic {
				return mediaItem
			}
		case "contents", "systemInstruction", "system_instruction":
			if s.format == domain.FormatGemini {
				return mediaItem
			}
		case "tools", "tool_choice", "additional_tools":
			if s.responses() {
				return mediaTool
			}
		}
	case mediaItem, mediaPart:
		switch key {
		case "type":
			if s.format != domain.FormatGemini {
				s.noteType(scope, value)
			}
		case "content":
			if s.format != domain.FormatGemini && (!s.managed || value[0] == '[') {
				return mediaPart
			}
		case "audio":
			if scope == mediaItem && s.format == domain.FormatOpenAIChat && value[0] == '{' {
				return mediaChatAudio
			}
		case "output":
			if s.responses() && value[0] == '[' {
				return mediaPart
			}
			if scope == mediaItem && s.responses() && value[0] == '{' {
				return mediaReplay
			}
		case "tools", "additional_tools": // additional_tools input item
			if s.responses() {
				return mediaTool
			}
		case "parts":
			if s.format == domain.FormatGemini {
				return mediaPart
			}
		case "functionResponse", "function_response":
			if s.format == domain.FormatGemini && scope == mediaPart {
				return mediaFunctionResponse
			}
		case "inlineData", "inline_data", "fileData", "file_data":
			if s.format == domain.FormatGemini {
				return mediaData
			}
		}
	case mediaFunctionResponse:
		if key == "parts" {
			return mediaPart
		}
	case mediaTool:
		if key == "tools" {
			return mediaTool
		}
		if key == "type" {
			s.noteType(scope, value)
		}
	case mediaData:
		if key == "mimeType" || key == "mime_type" {
			s.needs |= mediaMIME(value)
		}
	case mediaChatAudio:
		if key == "id" && value[0] == '"' && len(value) > 2 {
			s.audio++
		}
	case mediaReplay:
		if s.managed && (key == "frames" && value[0] == '[' || key == "audio" && value[0] == '{') {
			return mediaReplayPart
		}
	case mediaPrompt:
		return mediaPrompt
	}
	if !s.managed {
		return mediaSkip
	}
	// In managed mode inspect structured references even in replay objects and
	// unsupported carriers. Never interpret quoted values or ordinary schemas.
	switch key {
	case "metadata", "client_metadata", "turn_metadata":
		return mediaSkip
	case "tools", "text", "response_format", "generationConfig", "generation_config":
		if scope == mediaRoot {
			return mediaSchemaOwner
		}
	case "function", "functionDeclarations", "function_declarations", "format":
		if scope == mediaTool || scope == mediaSchemaOwner {
			return mediaSchemaOwner
		}
	case "parameters", "input_schema", "json_schema", "schema", "responseSchema", "responseJsonSchema":
		if scope == mediaTool || scope == mediaSchemaOwner {
			return mediaSkip
		}
	case "prompt":
		return mediaPrompt
	}
	return mediaRejectFile
}

func (s *mediaScan) noteType(scope mediaScope, raw []byte) {
	if len(raw) > 6*32+2 {
		return
	}
	typ, _ := parseStringValue(raw)
	if scope == mediaTool {
		if string(typ) == "video_read" {
			s.needs |= credential.MediaVideo
		}
		return
	}
	switch string(typ) {
	case "input_audio", "audio", "audio_url":
		s.needs |= credential.MediaAudio
		s.audio++
		if scope == mediaItem && s.responses() {
			s.needs |= credential.MediaEnvelope // a standalone item, not a message part
		}
	case "input_video_reference", "video", "video_url", "input_video", "video_metadata_call", "video_metadata_call_output", "video_read_call", "video_read_call_output":
		s.needs |= credential.MediaVideo
	case "media_user_message":
		s.needs |= credential.MediaEnvelope
	}
}

func mediaMIME(raw []byte) credential.Media {
	if raw[0] != '"' {
		return 0
	}
	prefix := decodeUnicodeEscapes(raw[1:min(len(raw)-1, 1+6*6)])
	if len(prefix) < 6 || prefix[5] != '/' && !bytes.HasPrefix(prefix[5:], []byte(`\/`)) {
		return 0
	}
	switch {
	case bytes.EqualFold(prefix[:5], []byte("audio")):
		return credential.MediaAudio
	case bytes.EqualFold(prefix[:5], []byte("video")):
		return credential.MediaVideo
	}
	return 0
}

func (s *mediaScan) addFile(scope mediaScope, raw []byte) bool {
	if !s.responses() || len(raw) > 6*64+2 {
		return false
	}
	switch scope {
	case mediaItem, mediaPart, mediaReplay, mediaReplayPart:
		s.refs++
	default:
		return false
	}
	v, _ := parseStringValue(raw)
	if !domain.ValidManagedFileID(string(v)) {
		return false
	}
	if slices.Contains(s.files, string(v)) {
		return true
	}
	if len(s.files) == 16 {
		return false
	}
	s.files = append(s.files, string(v))
	return true
}
