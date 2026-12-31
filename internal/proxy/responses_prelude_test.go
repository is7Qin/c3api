// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/testsupport/racetest"
	"github.com/is7qin/c3api/pkg/sserelay"
)

func TestResponsesPreludeSelectors(t *testing.T) {
	progress, _ := classifyResponsesSource(dataOnlyFrame([]byte(`{"type":"response.in_progress"}`)), true)
	queued, _ := classifyResponsesSource(dataOnlyFrame([]byte(`{"type":"response.queued"}`)), true)
	require.Equal(t, respFrameLifecycle, progress.Kind)
	require.Equal(t, respFrameLifecycle, queued.Kind)
	require.NotEqual(t, progress, queued)

	seen := make(map[responsePreludeKind]string)
	for _, tc := range []struct {
		name string
		kind respFrameKind
	}{
		{"codex.response.metadata", respFrameProtocol},
		{"responsesapi.websocket_timing", respFrameProtocol},
		{"response.created", respFrameCreated},
		{"response.in_progress", respFrameLifecycle},
		{"response.queued", respFrameLifecycle},
		{"response.metadata", respFrameLifecycle},
		{"response.output_item.added", respFrameLifecycle},
		{"response.content_part.added", respFrameLifecycle},
	} {
		ev := namedFrame(tc.name, []byte(`{"type":"`+tc.name+`"}`))
		info, cancelled := classifyResponsesSource(ev, true)
		var opening responsesOpening
		require.Equal(t, sserelay.Hold, opening.inspect(ev, info), tc.name)
		require.NotZero(t, info.prelude, tc.name)
		require.Empty(t, seen[info.prelude], "indistinguishable from %s", tc.name)
		seen[info.prelude] = tc.name
		require.Equal(t, tc.kind, info.Kind)
		require.Equal(t, tc.kind == respFrameProtocol, info.Protocol)
		require.False(t, info.Terminal || info.Content || info.usageTerminal() || cancelled || info.FailureEvent)
		require.Equal(t, info, classifyResponsesFrame(dataOnlyFrame([]byte(`{"n":1, "type": "`+tc.name+`"}`))))
	}

	for _, tc := range []struct {
		data      string
		want      responsesFrameInfo
		cancelled bool
	}{
		{`{"type":"response.output_text.delta","delta":"ok"}`, responsesFrameInfo{Content: true}, false},
		{`{"type":"future"}`, responsesFrameInfo{Content: true}, false},
		{`{"type":17}`, responsesFrameInfo{Kind: respFrameUnparsed}, false},
		{`{"ty\u0070e":"response.created"}`, responsesFrameInfo{Kind: respFrameUnparsed}, false},
		{`{"type":"response.cre\u0061ted"}`, responsesFrameInfo{Content: true}, false},
		{`{"type":"response.completed"}`, responsesFrameInfo{Kind: respFrameCompleted, Completed: true, Terminal: true}, false},
		{`{"type":"response.incomplete"}`, responsesFrameInfo{Kind: respFrameIncomplete, Incomplete: true, Terminal: true}, false},
		{`{"type":"response.failed"}`, responsesFrameInfo{Kind: respFrameFailed, Terminal: true, FailureEvent: true}, false},
		{`{"type":"response.cancelled"}`, responsesFrameInfo{Content: true}, true},
		{`{"ty\u0070e":"response.canc\u0065lled"}`, responsesFrameInfo{Kind: respFrameUnparsed}, true},
	} {
		ev := dataOnlyFrame([]byte(tc.data))
		for _, pending := range []bool{false, true} {
			info, cancelled := classifyResponsesSource(ev, pending)
			require.Equal(t, tc.want, info, tc.data)
			require.Equal(t, tc.cancelled && pending, cancelled, tc.data)
		}
	}
}

func TestResponsesPreludeDisclosure(t *testing.T) {
	pad := strings.Repeat("p", 4097)
	for _, tc := range []struct {
		name       string
		ev         sserelay.Event
		wantAction sserelay.FrameAction
	}{
		{"created", dataOnlyFrame([]byte(`{"type":"response.created"}`)), sserelay.Hold},
		{"same kind with error null", dataOnlyFrame([]byte(`{"type":"response.created","error":null}`)), sserelay.Defer},
		{"default message", namedFrame("message", frameInProgressData), sserelay.Hold},
		{"exact name", namedFrame("response.queued", frameQueuedData), sserelay.Hold},
		{"other lifecycle", namedFrame("response.in_progress", frameQueuedData), sserelay.Defer},
		{"wrong case", namedFrame("Response.metadata", frameMetadataData), sserelay.Defer},
		{"protocol mismatch", namedFrame("codex.response.metadata", []byte(protocolTimingFrame)), sserelay.Defer},
		{"only event name", namedFrame("response.created", []byte(`{}`)), sserelay.Defer},
		{"escaped selector key", dataOnlyFrame([]byte(`{"ty\u0070e":"response.created"}`)), sserelay.Defer},
		{"non-object", dataOnlyFrame([]byte(`[{"type":"response.created"}]`)), sserelay.Defer},
		{"broken data", dataOnlyFrame([]byte(`{"type":"response.created"`)), sserelay.Defer},
		{"trailing object", dataOnlyFrame([]byte(`{"type":"response.created"}{}`)), sserelay.Defer},
		{"truncated SSE", truncatedFrame("response.created", frameCreatedData), sserelay.Defer},
		{"duplicate type", dataOnlyFrame([]byte(`{"type":"response.created","ty\u0070e":"response.created"}`)), sserelay.Defer},
		{"duplicate unrelated key", dataOnlyFrame([]byte(`{"type":"response.created","meta":[{"a":1,"\u0061":2}]}`)), sserelay.Defer},
		{"duplicate ID", dataOnlyFrame([]byte(`{"type":"response.created","response":{"id":"a","id":"a"}}`)), sserelay.Defer},
		{"large clean protocol", dataOnlyFrame([]byte(`{"type":"codex.response.metadata","pad":"` + pad + `"}`)), sserelay.Hold},
		{"large mixed protocol", dataOnlyFrame([]byte(`{"type":"codex.response.metadata","pad":"` + pad + `","err\u006fr":{"code":"bad"}}`)), sserelay.Defer},
		{"large late usage", dataOnlyFrame([]byte(`{"type":"response.metadata","pad":"` + pad + `","response":{"usage":{}}}`)), sserelay.Defer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opening responsesOpening
			got := opening.inspect(tc.ev, classifyResponsesFrame(tc.ev))
			require.Equal(t, tc.wantAction, got)
		})
	}

	for _, tc := range []struct {
		fields     string
		wantAction sserelay.FrameAction
	}{
		{`"error":{"code":"only"}`, sserelay.Defer},
		{`"error":{}`, sserelay.Defer},
		{`"response":{"error":null,"usage":null,"output":[ ],"item":null,"part":null}`, sserelay.Hold},
		{`"response":{"error":{"code":"only"}}`, sserelay.Defer},
		{`"response":null`, sserelay.Defer},
		{`"response":[]`, sserelay.Defer},
		{`"usage":null,"output":null,"item":null,"part":null`, sserelay.Hold},
		{`"output": [   ]`, sserelay.Hold},
		{`"output":[null]`, sserelay.Defer},
		{`"output":""`, sserelay.Defer},
		{`"response":{"output":null}`, sserelay.Hold},
		{`"response":{"output":[{}]}`, sserelay.Defer},
		{`"response":{"output":{}}`, sserelay.Defer},
		{`"usage":0`, sserelay.Defer},
		{`"respon\u0073e":{"us\u0061ge":{"input_tokens":1}}`, sserelay.Defer},
		{`"item":{"type":"message"}`, sserelay.Defer},
		{`"part":{"type":"output_text"}`, sserelay.Defer},
		{`"response":{"item":{}}`, sserelay.Defer},
		{`"response":{"part":[]}`, sserelay.Defer},
		{`"status":200`, sserelay.Hold},
		{`"status":200.0`, sserelay.Defer},
		{`"status":2e2`, sserelay.Defer},
		{`"status":"200"`, sserelay.Defer},
		{`"status":null`, sserelay.Hold},
		{`"status":"queued","response":{"status":"queued"}`, sserelay.Hold},
		{`"status":"in_progre\u0073s","response":{"status":"in_progress"}`, sserelay.Hold},
		{`"status":429`, sserelay.Defer},
		{`"status":"failed"`, sserelay.Defer},
		{`"response":{"status":null}`, sserelay.Defer},
		{`"response":{"status":200}`, sserelay.Defer},
		{`"response":{"status":"completed"}`, sserelay.Defer},
		{`"response_id":null,"response":{"id":null}`, sserelay.Hold},
		{`"response_id":"a","response":{"id":null}`, sserelay.Hold},
		{`"response_id":"a","response":{"id":"\u0061"}`, sserelay.Hold},
		{`"response_id":"a","response":{"id":"b"}`, sserelay.Defer},
		{`"response_id":""`, sserelay.Defer},
		{`"response":{"id":" \t"}`, sserelay.Defer},
		{`"response_id":7`, sserelay.Defer},
	} {
		t.Run(tc.fields, func(t *testing.T) {
			ev := dataOnlyFrame([]byte(` {` + tc.fields + `, "type":"response.metadata"} `))
			info := classifyResponsesFrame(ev)
			require.Equal(t, respFrameLifecycle, info.Kind)
			var opening responsesOpening
			got := opening.inspect(ev, info)
			require.Equal(t, tc.wantAction, got)
		})
	}

	for _, tc := range []struct {
		data       string
		wantAction sserelay.FrameAction
	}{
		{`{"type":"response.output_item.added"}`, sserelay.Hold},
		{`{"type":"response.content_part.added","part":null}`, sserelay.Hold},
		{`{"type":"response.output_item.added","item":{"type":"message","status":"in_progress","error":null,"usage":null}}`, sserelay.Hold},
		{`{"type":"response.content_part.added","part":{"type":"output_text","status":null}}`, sserelay.Hold},
		{`{"type":"response.output_item.added","item":{"type":"message","status":"queued"}}`, sserelay.Hold},
		{`{"type":"response.output_item.added","item":{"type":"web_search_call","status":"searching"}}`, sserelay.Hold},
		{`{"type":"response.output_item.added","item":{"type":"code_interpreter_call","status":"interpr\u0065ting"}}`, sserelay.Hold},
		{`{"type":"response.output_item.added","item":{"type":"image_generation_call","status":"generating"}}`, sserelay.Hold},
		{`{"type":"response.output_item.added","item":{"type":"message","status":"incomplete"}}`, sserelay.Defer},
		{`{"type":"response.content_part.added","part":{"type":"output_text","status":"unknown"}}`, sserelay.Defer},
		{`{"type":"response.output_item.added","item":{"type":"message","status":"completed"},"status":"completed"}`, sserelay.Defer},
		{`{"type":"response.output_item.added","item":{"type":"web_search_call","status":"searching"},"response":{"status":"searching"}}`, sserelay.Defer},
		{`{"type":"response.content_part.added","part":{"type":"output_text","text":""}}`, sserelay.Hold},
		{`{"type":"response.output_item.added","item":{"ty\u0070e":"function_call","status":"completed"}}`, sserelay.Hold},
		{`{"type":"response.output_item.added","part":{"type":"message"}}`, sserelay.Defer},
		{`{"type":"response.content_part.added","item":{"type":"message"}}`, sserelay.Defer},
		{`{"type":"response.output_item.added","item":{"type":"message"},"response":{"item":{"type":"message"}}}`, sserelay.Defer},
		{`{"type":"response.output_item.added","item":[]}`, sserelay.Defer},
		{`{"type":"response.content_part.added","part":{}}`, sserelay.Defer},
		{`{"type":"response.output_item.added","item":{"type":""}}`, sserelay.Defer},
		{`{"type":"response.output_item.added","item":{"type":1}}`, sserelay.Defer},
		{`{"type":"response.content_part.added","part":{"type":"output_text","error":{}}}`, sserelay.Defer},
		{`{"type":"response.content_part.added","part":{"type":"output_text","us\u0061ge":{}}}`, sserelay.Defer},
		{`{"type":"response.output_item.added","item":{"type":"message","status":"fa\u0069led"}}`, sserelay.Defer},
		{`{"type":"response.output_item.added","item":{"type":"message","status":"cancelled"}}`, sserelay.Defer},
		{`{"type":"response.content_part.added","part":{"type":"output_text","status":500}}`, sserelay.Defer},
	} {
		t.Run(tc.data, func(t *testing.T) {
			ev := dataOnlyFrame([]byte(tc.data))
			var opening responsesOpening
			got := opening.inspect(ev, classifyResponsesFrame(ev))
			require.Equal(t, tc.wantAction, got)
		})
	}
}

func TestResponsesOpeningSequence(t *testing.T) {
	created := namedFrame("response.created", []byte(`{"type":"response.created","response":{"id":"a"}}`))
	progress := namedFrame("response.in_progress", []byte(`{"type":"response.in_progress","response_id":"a"}`))
	var disabled responsesOpening
	require.Equal(t, sserelay.Hold, disabled.inspect(created, classifyResponsesFrame(created)))
	require.Equal(t, sserelay.Hold, disabled.inspect(progress, classifyResponsesFrame(progress)))

	type step struct {
		ev         sserelay.Event
		wantAction sserelay.FrameAction
	}
	c, p := step{created, sserelay.Hold}, step{progress, sserelay.Hold}
	publish := step{progress, sserelay.Publish}
	meta := step{namedFrame("codex.response.metadata", []byte(protocolMetadataFrame)), sserelay.Hold}
	timing := step{namedFrame("responsesapi.websocket_timing", []byte(`{"type":"responsesapi.websocket_timing","response_id":null}`)), sserelay.Hold}
	other := step{namedFrame("response.in_progress", []byte(`{"type":"response.in_progress","response_id":"b"}`)), sserelay.Hold}
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"pair", []step{c, publish}},
		{"any protocol prefixes", []step{meta, timing, meta, c, publish}},
		{"default event prefix", []step{{dataOnlyFrame(meta.ev.Data), sserelay.Hold}, c, p}},
		{"message prefix", []step{{namedFrame("message", meta.ev.Data), sserelay.Hold}, c, p}},
		{"prefix with ID", []step{{namedFrame("codex.response.metadata", []byte(`{"type":"codex.response.metadata","response":{"id":"a"}}`)), sserelay.Hold}, c, p}},
		{"unsafe prefix", []step{{namedFrame("codex.response.metadata", []byte(`{"type":"codex.response.metadata","error":null}`)), sserelay.Defer}, c, p}},
		{"metadata is not protocol", []step{{namedFrame("response.metadata", frameMetadataData), sserelay.Hold}, c, p}},
		{"reversed", []step{p, c, p}},
		{"repeated created", []step{c, c, p}},
		{"interposed protocol", []step{c, timing, p}},
		{"interposed added", []step{c, {namedFrame("response.output_item.added", frameOutputItemAddedData), sserelay.Hold}, p}},
		{"queued event is not progress", []step{c, {namedFrame("response.queued", []byte(`{"type":"response.queued","response_id":"a"}`)), sserelay.Hold}, p}},
		{"data-only created", []step{{dataOnlyFrame(created.Data), sserelay.Hold}, p}},
		{"message progress", []step{c, {namedFrame("message", progress.Data), sserelay.Hold}, p}},
		{"wrong explicit name", []step{c, {namedFrame("response.queued", progress.Data), sserelay.Defer}, p}},
		{"missing created ID", []step{{namedFrame("response.created", []byte(`{"type":"response.created"}`)), sserelay.Hold}, p}},
		{"null progress ID", []step{c, {namedFrame("response.in_progress", []byte(`{"type":"response.in_progress","response_id":null}`)), sserelay.Hold}, p}},
		{"other progress ID", []step{c, other, p}},
		{"conflicting progress selectors", []step{c, {namedFrame("response.in_progress", []byte(`{"type":"response.in_progress","response_id":"a","response":{"id":"b"}}`)), sserelay.Defer}, p}},
		{"queued top on created", []step{{namedFrame("response.created", []byte(`{"type":"response.created","response_id":"a","status":"queued"}`)), sserelay.Hold}, p}},
		{"queued nested on created", []step{{namedFrame("response.created", []byte(`{"type":"response.created","response":{"id":"a","status":"queued"}}`)), sserelay.Hold}, p}},
		{"queued top on progress", []step{c, {namedFrame("response.in_progress", []byte(`{"type":"response.in_progress","response_id":"a","status":"q\u0075eued"}`)), sserelay.Hold}, p}},
		{"queued nested on progress", []step{c, {namedFrame("response.in_progress", []byte(`{"type":"response.in_progress","response":{"id":"a","status":"queued"}}`)), sserelay.Hold}, p}},
		{"bound ID", []step{c, publish, p, meta,
			{dataOnlyFrame([]byte(`{"type":"response.metadata","response_id":"\u0061"}`)), sserelay.Hold},
			{dataOnlyFrame([]byte(`{"type":"response.output_item.added","response":{"id":"b"},"item":{"type":"message"}}`)), sserelay.Defer},
			{other.ev, sserelay.Defer}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opening := responsesOpening{stage: openingCreated}
			for i, step := range append(tc.steps, c, p) { // never restart after failure or publish twice
				got := opening.inspect(step.ev, classifyResponsesFrame(step.ev))
				require.Equal(t, step.wantAction, got, "step %d", i)
			}
		})
	}

	for _, n := range []int{32, 33, 512} {
		prefix := strings.Repeat("x", n-1)
		first := namedFrame("response.created", []byte(`{"type":"response.created","status":200,"response_id":null,"respon\u0073e":{"\u0069d":"`+prefix+`\u0061","status":"in_progress"}}`))
		second := namedFrame("response.in_progress", []byte(`{"response_\u0069d":"`+prefix+`a","response":{"id":"`+prefix+`\u0061","status":"in_progress"},"type":"response.in_progress"}`))
		opening := responsesOpening{stage: openingCreated}
		require.Equal(t, sserelay.Hold, opening.inspect(first, classifyResponsesFrame(first)))
		clear(first.Data)
		clear(first.Raw)
		require.Equal(t, sserelay.Publish, opening.inspect(second, classifyResponsesFrame(second)), "%d decoded bytes", n)
		changed := dataOnlyFrame([]byte(`{"type":"response.metadata","response_id":"` + prefix + `b"}`))
		require.Equal(t, sserelay.Defer, opening.inspect(changed, classifyResponsesFrame(changed)))
	}
}

func TestCapacityStreamPrelude(t *testing.T) {
	const empty = `"usage":null,"incomplete_details":null,"output":[],"tool_calls":[ ],"output_text":"","delta":null`
	const config = `"object":"response","model":"a","created_at":1,"instructions":"tool_call","tools":[{"type":"web_search"}],"tool_choice":"auto","parallel_tool_calls":true,"metadata":{"output_text":"opaque"},"temperature":1,"top_p":1,"max_output_tokens":64,"text":{},"reasoning":{},"service_tier":"auto","store":false`
	const clean = `{"type":"response.created","sequence_number":0,"event_id":"a","headers":{"x-ok":"a"},"response_id":"id","status":200,` + empty + `,"response":{"\u0069d":"i\u0064","status":"in_progress","error":null,` + empty + `,` + config + `}}`
	for _, tc := range []struct {
		fields              string
		allow, deferDisplay bool
	}{
		{`"response_id":"a"`, true, false},
		{`"response":{"id":"a","status":"queued"}`, false, false},
		{`"response":{"id":"a","response_id":"a"}`, false, false},
		{`"response":{"id":"a","headers":{}}`, false, false},
		{`"response":{"id":"a","type":"response"}`, false, false},
		{`"response":{"id":"a","event_id":"x"}`, false, false},
		{`"response_id":"a","id":"a"`, false, false},
		{`"response_id":"a","headers":null`, false, false},
		{`"response_id":"a","headers":[]`, false, false},
		{`"response_id":"a","headers":{"x":0,"ReTRY-\u0041fter":0}`, false, false},
		{`"response_id":"a","heade\u0072s":{"X-SHOULD-retRY":"true"}`, false, false},
		{`"response_id":"a","headers":{"Retry-After-Sec":1}`, true, false},
		{`"response_id":"a","error":null`, false, true},
		{`"response_id":"a","response":{"id":"b"}`, false, true},
		{`"response_id":"a","response":{"id":"a","\u0069d":"a"}`, false, true},
		{`"response_id":"a","response":{"tools":[{"x":1,"\u0078":2}]}`, false, true},
		{`"response_id":"a","output_text":"","output_\u0074ext":""`, false, true},
	} {
		ev := namedFrame("response.created", []byte(`{"type":"response.created",`+tc.fields+`}`))
		o := responsesOpening{stage: retryCreated}
		action := o.inspect(ev, classifyResponsesFrame(ev))
		want := sserelay.Hold
		if tc.deferDisplay {
			want = sserelay.Defer
		}
		require.Equal(t, want, action, tc.fields)
		require.Equal(t, tc.allow, o.retryPossible(), tc.fields)
	}
	for _, field := range []string{`"output_text":"hidden"`, `"delta":" "`, `"tool_calls":[{}]`, `"tool_calls":{}`, `"output":[1]`, `"usage":{}`, `"incomplete_details":{}`, `"status_code":200`, `"detail":null`, `"item":null`, `"part":null`, `"content":[]`, `"tool_call":null`, `"function_call":null`, `"other":1`} {
		for _, raw := range []string{`{"type":"response.created","response_id":"id",` + field + `}`, `{"type":"response.created","response":{"id":"id",` + field + `}}`} {
			ev := namedFrame("response.created", []byte(raw))
			o := responsesOpening{stage: retryCreated}
			o.inspect(ev, classifyResponsesFrame(ev))
			require.False(t, o.retryPossible(), raw)
		}
	}
	meta := namedFrame("codex.response.metadata", []byte(protocolMetadataFrame))
	created := namedFrame("response.created", []byte(clean))
	progress := namedFrame("response.in_progress", []byte(`{"type":"response.in_progress","response_id":"id"}`))
	check := func() bool {
		o := responsesOpening{stage: retryCreated}
		for _, ev := range [...]sserelay.Event{meta, created, progress} {
			if o.inspect(ev, classifyResponsesFrame(ev)) != sserelay.Hold {
				return false
			}
		}
		return o.retryPossible()
	}
	require.True(t, check())
	if !racetest.Enabled {
		require.Zero(t, testing.AllocsPerRun(1000, func() { check() }))
	}
	for _, ev := range []sserelay.Event{
		namedFrame("codex.response.metadata", []byte(`{"type":"codex.response.metadata","response":{}}`)),
		namedFrame("codex.response.metadata", []byte(`{"type":"codex.response.metadata","response_id":"a"}`)),
		namedFrame("response.created", []byte(`{"ty\u0070e":"response.created","response_id":"a"}`)),
		namedFrame("response.created", []byte(`{"type":"response.cre\u0061ted","response_id":"a"}`)),
		namedFrame("response.created", []byte(`{"type":"response.created","tools":[] ,"response_id":"a"}`)),
		namedFrame("response.created", []byte(`{"type":"response.created"}`)),
		namedFrame("response.in_progress", created.Data), dataOnlyFrame(created.Data),
		truncatedFrame("response.created", created.Data), progress, namedFrame("response.completed", []byte(t6RespDone)),
	} {
		s := codexStreamSample{opening: responsesOpening{stage: retryCreated}}
		s.capacityPrelude(ev, classifyResponsesFrame(ev), sserelay.FrameState{}, false)
		require.False(t, s.opening.retryPossible(), string(ev.Raw))
	}
	var s codexStreamSample
	s.opening.stage = retryCreated
	for i := 1; i <= 65; i++ {
		s.capacityPrelude(meta, classifyResponsesFrame(meta), sserelay.FrameState{}, false)
		require.Equal(t, i <= 64, s.opening.retryPossible())
	}
	for _, n := range []int{256 << 10, 256<<10 + 1} {
		ev := namedFrame("response.created", append(created.Data, []byte(strings.Repeat(" ", n-len(created.Raw)))...))
		require.Len(t, ev.Raw, n)
		s := codexStreamSample{opening: responsesOpening{stage: retryCreated}}
		s.capacityPrelude(ev, classifyResponsesFrame(ev), sserelay.FrameState{}, false)
		require.Equal(t, n == 256<<10, s.opening.retryPossible())
	}
}

func TestResponsesPreludeAllocs(t *testing.T) {
	events := []sserelay.Event{
		namedFrame("codex.response.metadata", []byte(protocolMetadataFrame)),
		namedFrame("responsesapi.websocket_timing", []byte(protocolTimingFrame)),
		namedFrame("response.created", []byte(`{"type":"response.created","response":{"id":"rsp_1","status":"in_progress","error":null,"usage":null,"output":[]}}`)),
		namedFrame("response.in_progress", frameInProgressData),
		namedFrame("response.output_item.added", frameOutputItemAddedData),
		namedFrame("response.content_part.added", frameContentPartAddedData),
		dataOnlyFrame([]byte(`{"type":"response.metadata","respon\u0073e_id":"rsp_\u0031"}`)),
	}
	var got [7]sserelay.FrameAction
	check := func() {
		opening := responsesOpening{stage: openingCreated}
		for i, ev := range events {
			got[i] = opening.inspect(ev, classifyResponsesFrame(ev))
		}
	}
	check()
	require.Equal(t, [7]sserelay.FrameAction{sserelay.Hold, sserelay.Hold, sserelay.Hold, sserelay.Publish, sserelay.Hold, sserelay.Hold, sserelay.Hold}, got)
	if !racetest.Enabled { // The race runtime randomly drops pooled jsontext decoders.
		require.Zero(t, testing.AllocsPerRun(1000, check))
	}
}

func BenchmarkResponsesPrelude(b *testing.B) {
	for _, tc := range []struct {
		name string
		id   string
	}{
		{"inline", "rsp_1"},
		{"digest", strings.Repeat("x", 33)},
		{"long_escaped", strings.Repeat(`\u0061`, 512)},
	} {
		ev := namedFrame("response.created", []byte(`{"type":"response.created","response":{"id":"`+tc.id+`","output":[],"status":"in_progress"}}`))
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				opening := responsesOpening{stage: openingCreated}
				if opening.inspect(ev, classifyResponsesFrame(ev)) != sserelay.Hold {
					b.Fatal("valid opening was not held")
				}
			}
		})
	}
}
