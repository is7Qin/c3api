// SPDX-License-Identifier: AGPL-3.0-or-later

package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

// Risk must follow the identity that actually chose the cache domain, not
// re-elect a higher priority header after admission or fall back to the body.
func TestIngressProjectionSessionSource(t *testing.T) {
	const body = `{"model":"m","prompt_cache_key":"body"}`
	headers := map[string]string{"X-Session-Id": "session", "Thread-Id": "thread"}
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}}
	r, _ := entryRequest(body, headers)
	gemini := &reqMeta{}
	_, _, _, _, ok := p.readAndParseFormatBody(r.Context(), domain.FormatGemini, formatParams{Model: "m"}, httptest.NewRecorder(), r, gemini, "req", 1, time.Time{})
	require.True(t, ok)
	require.False(t, gemini.hasConv)
	for lane, rm := range map[string]*reqMeta{"REST": parseEntry(t, body, headers), "WS": wsEntry(body, headers), "Gemini": gemini} {
		t.Run(lane, func(t *testing.T) {
			require.Equal(t, scheduler.CacheAffinityHash("session"), rm.AffinityHash)
			if lane != "Gemini" {
				require.Equal(t, "thread", rm.conversation())
			}
			rm.ingressHeaders.Set("Session-Id", "late")
			var scratch [riskSessionWireMax]byte
			value, source := rm.riskSession(scratch[:0])
			require.Equal(t, "x-session-id", source)
			require.Equal(t, "session", value)
			rm.ingressHeaders.Set("X-Api-Key", "session")
			value, source = rm.riskSession(scratch[:0])
			require.Empty(t, value)
			require.Empty(t, source)
		})
	}
}

func TestIngressProjectionWSIdentity(t *testing.T) {
	const body = `{"model":"m","\u0070rompt_cache_key":"a\/b","conversation_id":"literal","session_id":"sid"}`
	rest, ws := parseEntry(t, body, nil), wsEntry(body, nil)
	require.Equal(t, scheduler.CacheAffinityHash("literal"), rest.AffinityHash)
	require.Equal(t, scheduler.CacheAffinityHash("a/b"), ws.AffinityHash)
	require.Equal(t, `a\/b`, ws.conversation())
	require.Equal(t, `"a\/b"`, string(ws.convBody))
	var scratch [riskSessionWireMax]byte
	value, source := ws.riskSession(scratch[:0])
	require.Equal(t, "a/b", value)
	require.Equal(t, "prompt_cache_key", source)
	frame := []byte(`{"prompt_cache_key":null,"prompt_cache_key":"late","session_id":"sid"}`)
	var rm reqMeta
	n := testing.AllocsPerRun(200, func() { setWSIdentity(&rm, nil, frame) })
	require.Equal(t, scheduler.CacheAffinityHash("sid"), rm.AffinityHash)
	require.Zero(t, n, "plain WS aliases should be borrowed, not copied by independent lookups")
}

func TestIngressProjectionPrevious(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`null`, ""}, {`[]`, ""}, {`[{"previous_response_id":"nested"}]`, ""},
		{`{"input":[{"previous_response_id":"nested"}]}`, ""}, {`{"previous_response_id":null}`, ""},
		{`{"previous_\\u0072esponse_id":"other"}`, ""},
		{`{"previous_response_id":"first","previous_response_id":"second"}`, ""},
		{`{"previous_response_id":null,"previous_response_id":"second"}`, ""},
		{`{"previous_response_id":"","previous_response_id":"second"}`, ""},
		{`{"previous_response_id":false,"previous_response_id":null}`, ""},
		{`{"previous_\u0072esponse_id":"ab\/c\u0031","previous_response_id":"second"}`, ""},
		{`{"previous_\u0072esponse_id":"ab\/c\u0031"}`, "ab/c1"},
		{`{"previous_\u0072esponse_id":null,"previous_response_\u0069d":"second"}`, ""},
		{`{"previous_response_id":false}`, "false"}, {`{"previous_response_id":true}`, "true"},
		{`{"previous_response_id":1.20e+3}`, "1200"}, {`{"previous_response_id":9007199254740993}`, "9007199254740993"},
		{`{"previous_response_id": { "a":true } ,"model":"late"}`, `{ "a":true }`},
		{`{"previous_response_id":["p", 1]}`, `["p", 1]`},
	} {
		body := []byte(tc.raw)
		require.True(t, json.Valid(body), tc.raw)
		for _, format := range []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS} {
			var vals [6][]byte
			dup, hints := scanRequestFields(body, format, &vals)
			require.Empty(t, dup)
			prev := gjson.GetBytes(body, "previous_response_id")
			id, ambiguous := hints.previous.materialize(body)
			if prev.Exists() && duplicateTopLevelKey(body, []string{"previous_response_id"}) != "" {
				require.True(t, ambiguous, tc.raw)
				require.Empty(t, id, tc.raw)
			} else {
				require.False(t, ambiguous, tc.raw)
				require.Equal(t, prev.String(), id, tc.raw)
			}
			require.Equal(t, tc.want, id, tc.raw)
			require.Nil(t, hints.messages)
		}
	}
}

func TestIngressProjectionRejectedPrevious(t *testing.T) {
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}}
	for _, invalid := range []string{`"stream":42`, `"model":false`, `"service_tier":{}`} {
		raw := `{"previous_response_id":"` + strings.Repeat("x", 4<<10) + `",` + invalid + `}`
		body := []byte(raw)
		// Measure only the shared projection, not pooled JSON error encoding under -race.
		for _, format := range []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS} {
			require.Zero(t, testing.AllocsPerRun(100, func() {
				var vals [6][]byte
				scanRequestFields(body, format, &vals)
			}), "must not copy the predecessor before validation: %s %s", format, invalid)
		}
		r, _ := entryRequest(raw, nil)
		w := httptest.NewRecorder()
		_, _, _, _, ok := p.readAndParseFormatBody(r.Context(), domain.FormatOpenAIResponses, formatParams{}, w, r, &reqMeta{}, "req", 1, time.Time{})
		require.False(t, ok)
		require.Equal(t, http.StatusBadRequest, w.Code)
	}
}

func TestIngressProjectionBinding(t *testing.T) {
	const format = domain.FormatOpenAIResponses
	f := newAdmissionRoute(t, format, format)
	hold, attempt := f.hold(t, format)
	hook := f.bind(t, attempt)
	hold.Handle.Release()
	w := httptest.NewRecorder()
	f.HandleResponses(w, contResponsesReq(`{"previous_\u0072esponse_id":"resp_\u0070rev","previous_response_id":"missing","model":"gpt-4o","input":"next"}`))
	require.Equal(t, 400, w.Code, w.Body.String())
	require.Empty(t, f.calls)
	require.Zero(t, hook.n.Load())

	w = httptest.NewRecorder()
	f.HandleResponses(w, contResponsesReq(`{"previous_\u0072esponse_id":"resp_\u0070rev","model":"gpt-4o","input":"next"}`))
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Len(t, f.calls, 1)
	require.Equal(t, attempt.AccountID, f.calls[0].AccountID)
	require.EqualValues(t, 1, hook.n.Load())
}

// The selected route and the input say gpt-4o. A conversion that emits a
// different model must still be mapped on the wire, not treated as a no-op.
func TestIngressProjectionConvertedCodex(t *testing.T) {
	convert := convertRequest
	t.Cleanup(func() { convertRequest = convert })
	convertRequest = func(body []byte, dir domain.ProtocolConvert) ([]byte, error) {
		wire, err := convert(body, dir)
		if err != nil {
			return nil, err
		}
		return setModel(wire, "converted-model")
	}
	up, capture := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{
		convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, convCodexRespDone,
	}})
	defer up.Close()
	logs := &captureLogStore{}
	p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
		map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
		up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, logs)
	rec := postChatConv(t, p, riskChatNonstream, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Equal(t, "gpt-4o", gjson.GetBytes(capture.body(0), "model").String())
	require.NoError(t, p.rec.Close(t.Context()))
	require.Len(t, logs.logs, 1)
	require.Equal(t, "converted-model", logs.logs[0].Model)
}

func TestIngressProjectionStandaloneCodex(t *testing.T) {
	up, capture := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespDone}})
	defer up.Close()
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT, map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10")}, up.URL, nil, nil, &captureLogStore{})
	sel := selectCodexAccount(t, p, 10)
	r, _ := entryRequest("", nil)
	// A standalone wrapper's logging argument is not evidence of the wire model.
	code, _, _, err := p.nonstreamCodexResponses(r.Context(), httptest.NewRecorder(), r, "standalone", 10, time.Now(), sel, sel.Model,
		&domain.AccountCredential{PATKey: "pat-10"}, []byte(`{"model":null,"input":"hi"}`))
	require.NoError(t, err)
	require.Equal(t, 200, code)
	require.Equal(t, "gpt-4o", gjson.GetBytes(capture.body(0), "model").String())
}

func TestIngressProjectionWSFields(t *testing.T) {
	for _, raw := range []string{
		`{"input":[{"model":"nested"}],"m\u006fdel":"m\/x","\u0073ervice_tier":"pr\u0069ority","service_tier":42}`,
		`{"model":42,"service_tier":false,"service_tier":"flex"}`,
		`{"model":null,"service_tier":null,"service_tier":true}`,
		`{"model":"m","stream":true,"\u0073tream":false}`, `{"model":"m","m\u006fdel":"late"}`,
	} {
		body := []byte(raw)
		var vals [6][]byte
		dup, _ := scanRequestFields(body, domain.FormatOpenAIResponsesWS, &vals)
		require.Equal(t, chatCacheBaseDuplicate(t, body), dup)
		if dup != "" {
			continue
		}
		require.Equal(t, gjson.GetBytes(body, "model").String(), gjson.ParseBytes(vals[1]).String())
		tier, err := extractTier(vals[2])
		want := gjson.GetBytes(body, "service_tier")
		require.Equal(t, want.Type != gjson.Null && want.Type != gjson.String, err != nil)
		require.Equal(t, billing.NormalizeTier(want.String()), tier)
	}
}

func TestIngressProjectionDirectModel(t *testing.T) {
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}}
	for _, raw := range []string{
		`{"service_tier":"flex","tools":[{"type":"image_generation_tool"}],"input":"x","model":"gpt-4o"}`,
		`{"model":"a\/b"}`, `{"model":"a\u002fb"}`, `{"model":"a\\b"}`, `{"model":"\ud800\udf48"}`,
		`{"model":""}`, `{"model":null}`, `{}`, `null`, `[]`, `{"m\u006fdel":"m"}`,
	} {
		r, _ := entryRequest(raw, nil)
		rm := &reqMeta{format: domain.FormatOpenAIResponses}
		req, _, body, _, ok := p.readAndParseFormatBody(r.Context(), rm.format, formatParams{}, httptest.NewRecorder(), r, rm, "req", 1, time.Time{})
		require.True(t, ok)
		ctx := context.WithValue(r.Context(), ctxKeyReqMeta{}, rm)
		ctx = context.WithValue(ctx, ctxKeyDispatch{}, &dispatchObservation{base: AttemptOutcome{RequestedModel: req, MappedModel: "upstream"}})
		wires := [][]byte{body, forceServiceTier(body, "priority")}
		if req == "gpt-4o" {
			stripped, err := stripServiceTier(stripImageTools(body))
			require.NoError(t, err)
			require.NotContains(t, string(stripped), "image_generation")
			wires = append(wires, stripped)
		}
		for _, wire := range wires {
			model, validated := directRequestModel(ctx, wire)
			original := gjson.GetBytes(wire, "model")
			require.Equal(t, original.String(), model, raw)
			err := validateNonStreamBody(wire, validated)
			if original.Type != gjson.String {
				require.ErrorIs(t, err, errBodyModelString, raw)
				continue
			}
			require.NoError(t, err)
			out, err := setKnownModel(wire, model, model)
			require.NoError(t, err)
			require.Same(t, &wire[0], &out[0])
			want, err := sjson.SetBytes(wire, "model", "mapped")
			require.NoError(t, err)
			got, err := setKnownModel(wire, model, "mapped")
			require.NoError(t, err)
			require.Equal(t, want, got, raw)
		}
		if req == "gpt-4o" {
			require.Zero(t, testing.AllocsPerRun(200, func() {
				model, validated := directRequestModel(ctx, body)
				out, err := setKnownModel(body, model, "gpt-4o")
				if !validated || validateNonStreamBody(body, validated) != nil || err != nil || &body[0] != &out[0] {
					t.Fatal("validated no-op must reuse the wire body")
				}
			}))
		}
		model, validated := directRequestModel(r.Context(), body)
		require.False(t, validated, "standalone call without an ingress owner")
		require.Equal(t, gjson.GetBytes(body, "model").String(), model)
	}
}

func TestIngressProjectionStreamingChat(t *testing.T) {
	const format = domain.FormatOpenAIChat
	tpl := newImplicitTpl("http://127.0.0.1", format, domain.ModelMappingModeExplicit)
	var wire []byte
	p := newPatchProxy(t, tpl, nil, nil, nil, "", roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		var err error
		wire, err = io.ReadAll(r.Body)
		return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody}, err // stop before relay
	}))
	sel, err := p.sched.Select(10, format, "client-model")
	require.NoError(t, err)
	defer sel.Handle.Release()
	w, r := httptest.NewRecorder(), chatReq("ck-1")
	send := func(ctx context.Context, body []byte) {
		code, _, _, err := p.callers[format].Call(ctx, w, r, "req", 10, time.Time{}, sel, "", body, true)
		if err != nil || code != http.StatusBadRequest {
			t.Fatalf("unexpected upstream result: %d %v", code, err)
		}
	}
	// Standalone callers must still inject stream, even with an escaped model.
	send(r.Context(), []byte(`{"model":"a\/b"}`))
	require.Equal(t, `{"model":"upstream-model","stream":true}`, string(wire))

	const prefix = `"stream" : true ,"n":9007199254740993,"model":"`
	measure := func(model string) float64 {
		body, err := stripServiceTier([]byte(`{"service_tier":"flex",` + prefix + model + `"}`))
		require.NoError(t, err)
		ctx := context.WithValue(r.Context(), ctxKeyReqMeta{}, &reqMeta{plainModel: true})
		ctx = context.WithValue(ctx, ctxKeyDispatch{}, &dispatchObservation{base: AttemptOutcome{RequestedModel: model}})
		n := testing.AllocsPerRun(200, func() { send(ctx, body) })
		require.Equal(t, `{`+prefix+`upstream-model"}`, string(wire))
		return n
	}
	noop, mapped := measure("upstream-model"), measure("client-model")
	body := []byte(`{` + prefix + `client-model"}`)
	splice := testing.AllocsPerRun(200, func() { _, _ = sjson.SetBytes(body, "model", sel.Model) })
	require.LessOrEqual(t, mapped-noop, splice, "a validated stream only needs a model splice")
}

func BenchmarkIngressProjection(b *testing.B) {
	for _, size := range []int{4, 64} {
		for _, previous := range []bool{false, true} {
			b.Run(fmt.Sprintf("%dKiB/previous=%t", size, previous), func(b *testing.B) {
				raw := `{"input":[{"content":[{"text":"` + strings.Repeat("x", size<<10) + `"}]}],"model":"gpt-4o"`
				if previous {
					raw += `,"previous_response_id":"resp_1"`
				}
				body := []byte(raw + `}`)
				ctx := context.WithValue(b.Context(), ctxKeyReqMeta{}, &reqMeta{plainModel: true})
				ctx = context.WithValue(ctx, ctxKeyDispatch{}, &dispatchObservation{base: AttemptOutcome{RequestedModel: "gpt-4o"}})
				b.ReportAllocs()
				b.SetBytes(int64(len(body)))
				for b.Loop() {
					var vals [6][]byte
					dup, hints := scanRequestFields(body, domain.FormatOpenAIResponses, &vals)
					id, ambiguous := hints.previous.materialize(body)
					model, validated := directRequestModel(ctx, body)
					out, err := setKnownModel(body, model, "gpt-4o")
					if !json.Valid(body) || dup != "" || ambiguous || (id != "") != previous || model != "gpt-4o" || !validated || validateNonStreamBody(body, validated) != nil || err != nil || &out[0] != &body[0] {
						b.Fatal("incorrect entry or no-op rewrite")
					}
				}
			})
		}
	}
}
