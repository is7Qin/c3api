// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/coder/websocket"
	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

const (
	capacityMessage = `"message":"Codex is at capacity, please try again later"`
	capacityBody    = `{"error":{` + capacityMessage + `}}`
	capacityEvent   = `{"type":"error","status":429,"error":{"code":"rate_limit_exceeded","type":"rate_limit_error",` + capacityMessage + `}}`
	capacityTurn    = `{"type":"error","status":429,"error":{"code":"turn_rate_limit_exceeded","type":"rate_limit_error",` + capacityMessage + `}}`
)

func capacityReply(r *http.Request, body string) *http.Response {
	if r.Body != nil {
		_ = r.Body.Close()
	}
	return &http.Response{Request: r, StatusCode: 429, Header: http.Header{}, ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body))}
}

// Exercise the actual producers, including the SDK's unexported rejection and event markers.
func capacityCall(t *testing.T, rt http.RoundTripper, entry ResponsesEntrypoint, transport domain.CodexResponsesTransport, prewarm bool) (error, WSFallbackEvent) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var event WSFallbackEvent
	a := NewCodex(nil, testEgressPool(rt), nil, RotationDeps{}, Options{WSFallbackObserver: func(_ context.Context, e WSFallbackEvent) { event = e }})
	p := mustPrepare(t, a, transportTestCred())
	call := CallRequest{Frame: []byte(`{"model":"gpt-4o","input":"fixture"}`)}
	if prewarm {
		call.Thread = NewThreads(RotatePolicy{}).Open("fixture", "")
	}
	var err error
	switch entry {
	case RESTStream:
		var resp *http.Response
		resp, err = a.StreamBodyCall(ctx, p, a.DirectEgress(), call, transport)
		if resp != nil {
			_ = resp.Body.Close()
		}
	case RESTNonstream:
		_, err = a.ResponsesCall(ctx, p, a.DirectEgress(), call, transport)
	case WSDial:
		call.Frame = []byte(`{"type":"response.create","model":"gpt-4o","input":"fixture"}`)
		_, err = a.DialCall(ctx, p, a.DirectEgress(), call)
	}
	require.Error(t, err)
	require.NoError(t, ctx.Err())
	return err, event
}

func TestResponsesCapacityRefusal(t *testing.T) {
	const outer = `,"error":{` + capacityMessage + `}}`
	const inner = `{"error":{` + capacityMessage + `,`
	atLimit := capacityBody + strings.Repeat(" ", (256<<10)-len(capacityBody))
	for _, tc := range []struct {
		name, raw string
		want      bool
	}{
		{"no selectors", capacityBody, true},
		{"ordinary rate limit", capacityEvent, true},
		{"nullable", inner + `"code":null,"type":null,"param":null}}`, true},
		{"empty", inner + `"code":"","type":"","param":"model"}}`, true},
		{"type only", inner + `"type":"RATE_LIMIT_ERROR"}}`, true},
		{"escaped", `{"error":{"message":"\u0043odex is at capacity, please try again later","code":"too_many_requests"}}`, true},
		{"ancillary", `{"status_code":429,"request_id":"r","headers":{"x":1},"error":{"headers":{"Retry-After":"3"},` + capacityMessage + `}}`, true},
		{"at limit", atLimit, true},
		{"above limit", atLimit + " ", false},
		{"turn POST forbidden", capacityTurn, false},
		{"unknown code", inner + `"code":"other","type":"rate_limit_error"}}`, false},
		{"unknown type", inner + `"code":"rate_limit","type":"other"}}`, false},
		{"input code", inner + `"code":"invalid_prompt","type":"rate_limit_error"}}`, false},
		{"input type", inner + `"type":"invalid_prompt","code":"rate_limit"}}`, false},
		{"quota code", inner + `"code":"insufficient_quota"}}`, false},
		{"quota type", inner + `"type":"usage_limit_reached"}}`, false},
		{"masked quota type", inner + `"code":"rate_limit","type":"USAGE_LIMIT_REACHED"}}`, false},
		{"object code", inner + `"code":{}}}`, false},
		{"array type", inner + `"type":[]}}`, false},
		{"boolean param", inner + `"param":false}}`, false},
		{"null request id", `{"request_id":null` + outer, false},
		{"null headers", `{"headers":null` + outer, false},
		{"bad error headers", inner + `"headers":[]}}`, false},
		{"extra punctuation", strings.Replace(capacityBody, "later", "later.", 1), false},
		{"case", strings.Replace(capacityBody, "Codex", "codex", 1), false},
		{"whitespace", strings.Replace(capacityBody, "later", "later ", 1), false},
		{"no error", `{` + capacityMessage + `}`, false},
		{"wrong source", `{"response":` + capacityBody + `}`, false},
		{"another source", `{"detail":{}` + outer, false},
		{"work", `{"output":[]` + outer, false},
		{"id", `{"response_id":"r"` + outer, false},
		{"nested usage", inner + `"usage":null}}`, false},
		{"unknown error member", inner + `"error_code":"rate_limit"}}`, false},
		{"other event", `{"type":"response.failed"` + outer, false},
		{"null event", `{"type":null` + outer, false},
		{"status conflict", `{"status":400` + outer, false},
		{"status null", `{"status_code":null` + outer, false},
		{"status string", `{"status":"429"` + outer, false},
		{"status float", `{"status":429.0` + outer, false},
		{"status aliases", `{"status":429,"status_code":429` + outer, false},
		{"duplicate escaped error", `{"\u0065rror":{}` + outer, false},
		{"duplicate escaped message", inner + `"m\u0065ssage":"other"}}`, false},
		{"duplicate header", `{"headers":{"x":1,"x":1}` + outer, false},
		{"trailing value", capacityBody + `{}`, false},
		{"truncated", capacityBody[:len(capacityBody)-1], false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) { return capacityReply(r, tc.raw), nil })
			err, fallback := capacityCall(t, rt, RESTStream, domain.CodexResponsesTransportHTTP, false)
			require.Equal(t, tc.want, ResponsesCapacityRefusal(err, RESTStream, domain.CodexResponsesTransportHTTP, fallback))
		})
	}
}

func TestResponsesCapacityOrdinaryNoAllocs(t *testing.T) {
	const busy = `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"busy"}}`
	const post = domain.CodexResponsesTransportHTTP
	rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) { return capacityReply(r, busy), nil })
	err, event := capacityCall(t, rt, RESTStream, post, false)
	require.Equal(t, 429, err.(*EnvelopeError).Status)
	var matched bool
	n := testing.AllocsPerRun(1000, func() { matched = ResponsesCapacityRefusal(err, RESTStream, post, event) })
	require.False(t, matched)
	require.Zero(t, n)
}

func TestResponsesCapacityProducer(t *testing.T) {
	const ws = domain.CodexResponsesTransportWS
	const post = domain.CodexResponsesTransportHTTP
	for _, tc := range []struct {
		name      string
		entry     ResponsesEntrypoint
		transport domain.CodexResponsesTransport
	}{
		{"native", WSDial, ws}, {"upgrade", RESTStream, ws}, {"aggregate upgrade", RESTNonstream, ws},
		{"POST", RESTStream, post}, {"default", RESTNonstream, domain.CodexResponsesTransportDefault},
	} {
		for _, scenario := range []string{"complete", "short", "read error", "redirect", "non-429", "turn", "invalid turn hint", "invalid ordinary hint"} {
			t.Run(tc.name+"/"+scenario, func(t *testing.T) {
				rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					require.Equal(t, tc.transport == ws, isWebsocketUpgrade(r))
					raw := capacityEvent
					if scenario == "turn" || scenario == "invalid turn hint" {
						raw = capacityTurn
					}
					resp := capacityReply(r, raw)
					switch scenario {
					case "short":
						resp.ContentLength++
					case "read error":
						resp.Body = io.NopCloser(io.MultiReader(resp.Body, iotest.ErrReader(io.ErrUnexpectedEOF)))
					case "redirect":
						resp.Request.Response = &http.Response{}
					case "non-429":
						resp.StatusCode = 503
					case "invalid turn hint", "invalid ordinary hint":
						resp.Header.Set("Retry-After", "invalid")
					}
					return resp, nil
				})
				err, event := capacityCall(t, rt, tc.entry, tc.transport, false)
				env, ok := err.(*EnvelopeError)
				require.True(t, ok)
				if tc.entry == WSDial {
					require.True(t, env.Body == "")
				}
				if scenario == "short" || scenario == "redirect" || scenario == "read error" {
					require.True(t, ResponsesRejectionOf(err).Unsafe)
				}
				advice := ResponsesRetryAdvice(err)
				if scenario == "invalid ordinary hint" || scenario == "invalid turn hint" {
					require.True(t, advice.InvalidHint)
					require.Equal(t, scenario == "invalid turn hint", advice.Forbidden)
				}
				want := scenario == "complete" || scenario == "invalid ordinary hint" || scenario == "turn" && tc.transport == ws
				require.Equal(t, scenario == "turn" && tc.transport == ws, advice.Unsent)
				require.Equal(t, want, ResponsesCapacityRefusal(err, tc.entry, tc.transport, event))
				if scenario == "non-429" {
					env.Status = 429 // The public envelope cannot overwrite the actual status.
					require.False(t, ResponsesCapacityRefusal(err, tc.entry, tc.transport, event))
				}
			})
		}
	}
}

func TestResponsesCapacityDirectOnly(t *testing.T) {
	const ws = domain.CodexResponsesTransportWS
	const post = domain.CodexResponsesTransportHTTP
	rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		resp := capacityReply(r, capacityBody)
		resp.Header.Set("Retry-After", "5")
		return resp, nil
	})
	for _, tc := range []struct {
		entry     ResponsesEntrypoint
		transport domain.CodexResponsesTransport
	}{{RESTStream, post}, {WSDial, ws}, {RESTNonstream, ws}} {
		t.Run(string(tc.entry), func(t *testing.T) {
			err, event := capacityCall(t, rt, tc.entry, tc.transport, false)
			env := err.(*EnvelopeError)
			require.False(t, ResponsesRetryAdvice(err).NotBefore.IsZero())
			for _, other := range []error{nil, (*EnvelopeError)(nil), struct{ *EnvelopeError }{env}, env.Err, fmt.Errorf("wrapped: %w", err), errors.Join(err),
				NewEnvelopeError(429, env.Body, (*codexsdk.DialError)(nil)), NewEnvelopeError(429, env.Body, (*codexsdk.HTTPError)(nil)),
				NewEnvelopeError(429, env.Body, nil), NewEnvelopeError(503, env.Body, env.Err), NewEnvelopeError(429, `{}`, env.Err),
				NewEnvelopeError(429, env.Body, fmt.Errorf("wrapped: %w", env.Err)), NewEnvelopeError(429, env.Body, errors.Join(env.Err))} {
				require.False(t, ResponsesCapacityRefusal(other, tc.entry, tc.transport, event))
			}
			require.False(t, ResponsesCapacityRefusal(err, "unknown", tc.transport, event))
			require.False(t, ResponsesCapacityRefusal(err, tc.entry, "unknown", event))
			wrong := WSDial
			if tc.entry == WSDial {
				wrong = RESTStream
			}
			require.False(t, ResponsesCapacityRefusal(err, wrong, tc.transport, event))
			// A transport can return a genuine previous SDK error. Its text, body and status survive translation.
			for _, prior := range []error{env.Err, fmt.Errorf("borrowed: %w", env.Err), errors.Join(env.Err, io.EOF)} {
				stale := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					if r.Body != nil {
						_ = r.Body.Close()
					}
					return nil, prior
				})
				out, fallback := capacityCall(t, stale, tc.entry, tc.transport, false)
				require.True(t, errors.Is(out, env.Err))
				require.False(t, ResponsesCapacityRefusal(out, tc.entry, tc.transport, fallback))
				if tc.entry == WSDial { // The REST SDK can wrap the old dial under a new HTTPError.
					out, fallback = capacityCall(t, stale, RESTStream, ws, false)
					require.True(t, errors.Is(out, env.Err))
					require.False(t, ResponsesCapacityRefusal(out, RESTStream, ws, fallback))
				}
			}
			require.True(t, ResponsesCapacityRefusal(err, tc.entry, tc.transport, event))
			if tc.transport == post {
				staleBody := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					_ = r.Body.Close()
					return &http.Response{Request: r, StatusCode: 200, Body: io.NopCloser(iotest.ErrReader(env.Err)), ContentLength: -1}, nil
				})
				out, fallback := capacityCall(t, staleBody, RESTNonstream, post, false)
				require.True(t, errors.Is(out, env.Err))
				require.False(t, ResponsesCapacityRefusal(out, RESTNonstream, post, fallback))
			}
			if tc.entry == RESTNonstream {
				dial := env.Err.(*codexsdk.HTTPError).Unwrap().(*codexsdk.DialError)
				dial.StatusCode = 503
				require.False(t, ResponsesCapacityRefusal(err, tc.entry, ws, event))
				dial.StatusCode, dial.Body = 429, []byte(capacityEvent)
				require.False(t, ResponsesCapacityRefusal(err, tc.entry, ws, event))
			}
		})
	}
}

func TestResponsesCapacityAggregateBody(t *testing.T) {
	const post = domain.CodexResponsesTransportHTTP
	const failed = `{"type":"response.failed","response":` + capacityEvent + `}`
	rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		resp := capacityReply(r, "data: "+failed+"\n\n")
		resp.StatusCode = 200
		resp.Header.Set("Content-Type", "text/event-stream")
		return resp, nil
	})
	err, event := capacityCall(t, rt, RESTNonstream, post, false)
	payload, _, selected := ResponsesCallEvent(err)
	require.True(t, selected && payload != nil && err.(*EnvelopeError).Status == 429)
	require.False(t, ResponsesCapacityRefusal(err, RESTNonstream, post, event))
}

func TestResponsesCapacityFallback(t *testing.T) {
	const ws = domain.CodexResponsesTransportWS
	rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if isWebsocketUpgrade(r) {
			resp := capacityReply(r, "")
			resp.StatusCode = 426
			return resp, nil
		}
		return capacityReply(r, capacityBody), nil
	})
	for _, entry := range []ResponsesEntrypoint{RESTStream, RESTNonstream} {
		err, fallback := capacityCall(t, rt, entry, ws, false)
		require.Equal(t, WSFallbackEvent{Reason: WSFallbackUpgrade426, Phase: WSFallbackHandshake}, fallback)
		for _, tc := range []struct {
			name  string
			event WSFallbackEvent
			want  bool
		}{
			{"426", fallback, true},
			{"prewarm oversize", WSFallbackEvent{Reason: WSFallbackLocalOversize, Phase: WSFallbackPrewarm}, true},
			{"business oversize", WSFallbackEvent{Reason: WSFallbackLocalOversize, Phase: WSFallbackBusiness}, true},
			{"prewarm 1009", WSFallbackEvent{Reason: WSFallbackPeer1009, Phase: WSFallbackPrewarm}, true},
			{"business 1009", WSFallbackEvent{Reason: WSFallbackPeer1009, Phase: WSFallbackBusiness}, false},
			{"missing", WSFallbackEvent{}, false},
			{"unknown reason", WSFallbackEvent{Reason: 99, Phase: WSFallbackPrewarm}, false},
			{"unknown phase", WSFallbackEvent{Reason: WSFallbackLocalOversize, Phase: 99}, false},
			{"mismatch", WSFallbackEvent{Reason: WSFallbackUpgrade426, Phase: WSFallbackBusiness}, false},
		} {
			t.Run(string(entry)+"/"+tc.name, func(t *testing.T) {
				require.Equal(t, tc.want, ResponsesCapacityRefusal(err, entry, ws, tc.event))
			})
		}
	}
}

// The same server script distinguishes an immediate prewarm refusal from the
// business body's Read. An empty reply closes that phase with 1009 instead.
type capacityWire struct {
	dials, prewarms, creates, posts atomic.Int32
	fallbacks                       []WSFallbackEvent // synchronous on the consuming goroutine
}

func capacityWS(t *testing.T, prewarm, business string) (*Codex, *capacityWire) {
	t.Helper()
	wire := &capacityWire{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isWebsocketUpgrade(r) {
			wire.posts.Add(1)
			w.WriteHeader(429)
			_, _ = io.WriteString(w, capacityEvent)
			return
		}
		wire.dials.Add(1)
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			_, frame, err := c.Read(r.Context())
			if err != nil || gjson.GetBytes(frame, "type").Str != "response.create" {
				return
			}
			warm := gjson.GetBytes(frame, "generate").Type == gjson.False
			reply := business
			if warm {
				wire.prewarms.Add(1)
				reply = prewarm
			} else {
				wire.creates.Add(1)
			}
			if reply == "" {
				_ = c.Close(websocket.StatusMessageTooBig, "")
				return
			}
			if c.Write(r.Context(), websocket.MessageText, []byte(reply)) != nil || !warm || reply != transportWSCompletedFrame {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	opt := Options{WSFallbackObserver: func(_ context.Context, e WSFallbackEvent) { wire.fallbacks = append(wire.fallbacks, e) }}
	return NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{}, opt), wire
}

func capacityRequest() CallRequest {
	return CallRequest{Frame: []byte(`{"model":"gpt-4o","input":"fixture"}`), Thread: NewThreads(RotatePolicy{}).Open("fixture", "")}
}

func TestResponsesCapacityOrdered(t *testing.T) {
	const ws = domain.CodexResponsesTransportWS
	withWait := strings.Replace(capacityTurn, `"status"`, `"headers":{"Retry-After":2},"status"`, 1)
	conflict := strings.Replace(capacityTurn, `"error":{`, `"headers":{"Retry-After":30},"error":{"headers":{"retry-after":0},`, 1)
	denied := strings.Replace(capacityEvent, `"error":{`, `"error":{"headers":{"x-should-retry":"false"},`, 1)
	for _, tc := range []struct {
		name, raw         string
		read              bool
		want              codexsdk.CapacityDisposition
		unsent, forbidden bool
	}{
		{"prewarm turn", withWait, false, CapacityOrdered, true, false},
		{"prewarm regular has no Unsent", capacityEvent, false, CapacityVeto, false, false},
		{"prewarm conflicting hints", conflict, false, CapacityVeto, true, false},
		{"business turn", withWait, true, CapacityOrdered, false, true},
		{"business regular", capacityEvent, true, CapacityOrdered, false, false},
		{"business denied", denied, true, CapacityVeto, false, false},
		{"business other message", strings.Replace(capacityEvent, "later", "now", 1), true, CapacityOrdinary, false, false},
		{"business 503", `{"type":"error","status":503,"error":{}}`, true, CapacityOrdinary, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warm := tc.raw
			if tc.read {
				warm = transportWSCompletedFrame
			}
			a, wire := capacityWS(t, warm, tc.raw)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			resp, err := a.StreamBodyCall(ctx, mustPrepare(t, a, transportTestCred()), a.DirectEgress(), capacityRequest(), ws)
			var got CapacityDecision
			if tc.read {
				require.NoError(t, err)
				_, err = io.ReadAll(resp.Body)
				require.True(t, IsWSReadRejection(resp.Body, err))
				got = ResponsesCapacityRead(resp.Body, err)
				for _, other := range []error{fmt.Errorf("wrapped: %w", err), errors.Join(err), MarkWSReadError(resp.Body, err)} {
					require.Zero(t, ResponsesCapacityRead(resp.Body, other))
				}
				require.Zero(t, ResponsesCapacityRead(http.NoBody, err))
				require.Zero(t, ResponsesCapacityCall(NewEnvelopeError(429, tc.raw, err), WSFallbackEvent{}))
				require.NoError(t, resp.Body.Close())
				require.Zero(t, ResponsesCapacityRead(resp.Body, err))
				require.Equal(t, int32(1), wire.creates.Load())
			} else {
				require.Error(t, err)
				require.Nil(t, resp)
				require.Zero(t, wire.creates.Load())
				got = ResponsesCapacityCall(err, WSFallbackEvent{})
				require.Equal(t, tc.unsent, ResponsesCapacityRefusal(err, RESTStream, ws, WSFallbackEvent{}))
			}
			require.Equal(t, int32(1), wire.dials.Load())
			require.Equal(t, int32(1), wire.prewarms.Load())
			require.Empty(t, wire.fallbacks)
			advice := ResponsesRetryAdvice(err)
			require.Equal(t, tc.unsent, advice.Unsent)
			require.Equal(t, tc.forbidden, advice.Forbidden)
			require.Equal(t, tc.want, got.Kind)
			if tc.raw == withWait {
				require.NotZero(t, got.NotBefore)
				require.Equal(t, advice.NotBefore, got.NotBefore)
			} else {
				require.Zero(t, got.NotBefore)
			}
		})
	}
	for _, tc := range []struct {
		name              string
		status            int
		raw               string
		post, deny, short bool
		want              codexsdk.CapacityDisposition
	}{
		{"upgrade 429", 429, capacityTurn, false, false, false, CapacityOrdered},
		{"upgrade 429 denied", 429, capacityEvent, false, true, false, CapacityVeto},
		{"upgrade 429 incomplete", 429, capacityEvent, false, false, true, CapacityVeto},
		{"426 then POST", 429, capacityBody, true, false, false, CapacityOrdered},
		{"426 then denied POST", 429, capacityBody, true, true, false, CapacityVeto},
		{"426 then POST 503", 503, `{}`, true, false, false, CapacityOrdinary},
		{"upgrade 503", 503, " \t{ }\r\n", false, false, false, CapacityUpgrade},
		{"upgrade 503 denied", 503, `{}`, false, true, false, CapacityOrdinary},
		{"upgrade 503 empty", 503, "", false, false, false, CapacityOrdinary},
		{"upgrade 503 incomplete", 503, `{}`, false, false, true, CapacityOrdinary},
		{"upgrade 503 nonempty", 503, `{"error":{}}`, false, false, false, CapacityOrdinary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				resp := capacityReply(r, tc.raw)
				if tc.post && isWebsocketUpgrade(r) {
					resp.StatusCode = 426
					return resp, nil
				}
				resp.StatusCode = tc.status
				resp.Header.Set("Retry-After", "3")
				if tc.deny {
					resp.Header.Set("X-Should-Retry", "false")
				}
				if tc.short {
					resp.ContentLength++
				}
				return resp, nil
			})
			err, event := capacityCall(t, rt, RESTStream, ws, false)
			require.Equal(t, tc.post, event.Reason == WSFallbackUpgrade426)
			got := ResponsesCapacityCall(err, event)
			require.Equal(t, tc.want, got.Kind)
			if tc.want != CapacityOrdered && tc.want != CapacityUpgrade {
				require.Zero(t, got.NotBefore)
				return
			}
			require.NotZero(t, got.NotBefore)
			require.Equal(t, ResponsesRetryAdvice(err).NotBefore, got.NotBefore)
			env := err.(*EnvelopeError)
			he := env.Err.(*codexsdk.HTTPError)
			copied := *he
			for _, other := range []error{nil, (*EnvelopeError)(nil), he, fmt.Errorf("wrapped: %w", err), errors.Join(err),
				NewEnvelopeError(env.Status, env.Body, &copied), NewEnvelopeError(env.Status, env.Body, fmt.Errorf("wrapped: %w", he))} {
				require.Zero(t, ResponsesCapacityCall(other, event))
			}
			noGrant := func(err error, fallback WSFallbackEvent) {
				t.Helper()
				d := ResponsesCapacityCall(err, fallback)
				require.Zero(t, d.NotBefore)
				if tc.status == 429 {
					require.Equal(t, CapacityVeto, d.Kind)
				} else {
					require.NotEqual(t, CapacityOrdered, d.Kind)
					require.NotEqual(t, CapacityUpgrade, d.Kind)
				}
			}
			he.Code = "guard"
			noGrant(err, event)
			he.Code = ""
			noGrant(err, WSFallbackEvent{Reason: WSFallbackPeer1009, Phase: WSFallbackBusiness})
			noGrant(NewEnvelopeError(env.Status+1, env.Body, he), event)
			noGrant(NewEnvelopeError(env.Status, "different", he), event)
			if tc.post {
				noGrant(err, WSFallbackEvent{})
				return
			}
			dial := he.Unwrap().(*codexsdk.DialError)
			for _, old := range []error{he, dial} {
				borrowed, fallback := capacityCall(t, roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, old }), RESTStream, ws, false)
				require.ErrorIs(t, borrowed, old)
				require.Zero(t, ResponsesCapacityCall(borrowed, fallback))
			}
			dial.StatusCode++
			noGrant(err, event)
			dial.StatusCode--
			dial.Body = []byte("different")
			noGrant(err, event)
			he.Raw, dial.Body = nil, nil
			noGrant(NewEnvelopeError(env.Status, "", he), event)
		})
	}
	require.True(t, ResponsesCapacityTarget([]byte(strings.Replace(capacityEvent, `"type"`, `"t\u0079pe"`, 1))))
	require.False(t, ResponsesCapacityTarget([]byte(capacityBody)))
	require.True(t, ResponsesInputPortable([]byte(`{"input":"file_id"}`)))
	require.False(t, ResponsesInputPortable([]byte(`{"input":"fixture","previous_response_id":"prior"}`)))
}

func TestResponsesCapacitySingleSubmit(t *testing.T) {
	const ws = domain.CodexResponsesTransportWS
	t.Run("prewarm 1009 may POST", func(t *testing.T) {
		a, wire := capacityWS(t, "", "")
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		resp, err := a.StreamBodyCallOnce(ctx, mustPrepare(t, a, transportTestCred()), a.DirectEgress(), capacityRequest(), ws)
		require.Nil(t, resp)
		require.Error(t, err)
		require.Equal(t, int32(1), wire.prewarms.Load())
		require.Zero(t, wire.creates.Load())
		require.Equal(t, int32(1), wire.posts.Load())
		require.Len(t, wire.fallbacks, 1)
		require.Equal(t, WSFallbackPrewarm, wire.fallbacks[0].Phase)
		require.Equal(t, CapacityOrdered, ResponsesCapacityCall(err, wire.fallbacks[0]).Kind)
	})
	t.Run("business 1009 only legacy may POST", func(t *testing.T) {
		a, wire := capacityWS(t, transportWSCompletedFrame, "")
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		p, call := mustPrepare(t, a, transportTestCred()), capacityRequest()
		resp, err := a.StreamBodyCallOnce(ctx, p, a.DirectEgress(), call, ws)
		require.NoError(t, err)
		_, err = io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, int32(1), wire.prewarms.Load())
		require.Equal(t, int32(1), wire.creates.Load())
		require.Zero(t, wire.posts.Load())
		require.Empty(t, wire.fallbacks)
		require.True(t, IsWSMessageTooLarge(err))
		require.True(t, ResponsesRetryAdvice(err).Forbidden)
		var size interface{ StatusCode() int }
		require.ErrorAs(t, err, &size)
		require.Equal(t, 400, size.StatusCode())

		resp, err = a.StreamBodyCall(ctx, p, a.DirectEgress(), call, ws)
		require.NoError(t, err)
		_, err = io.ReadAll(resp.Body)
		require.True(t, IsWSReadRejection(resp.Body, err))
		require.Zero(t, ResponsesCapacityRead(resp.Body, err))
		require.NoError(t, resp.Body.Close())
		require.Equal(t, int32(2), wire.creates.Load())
		require.Equal(t, int32(1), wire.posts.Load())
		require.Len(t, wire.fallbacks, 1)
		require.Equal(t, WSFallbackBusiness, wire.fallbacks[0].Phase)
	})
}

func TestResponsesCapacityWSEvent(t *testing.T) {
	const ws = domain.CodexResponsesTransportWS
	for _, tc := range []struct {
		name    string
		entry   ResponsesEntrypoint
		prewarm bool
		raw     string
		want    bool
	}{
		{"unsent", RESTStream, true, capacityTurn, true},
		{"unsent aggregate", RESTNonstream, true, capacityTurn, true},
		{"unproven prewarm", RESTStream, true, capacityEvent, false},
		{"non-target unsent", RESTStream, true, strings.Replace(capacityTurn, "later", "later.", 1), false},
		{"work in unsent event", RESTStream, true, strings.Replace(capacityTurn, `"status"`, `"output":[],"status"`, 1), false},
		{"business turn", RESTNonstream, false, capacityTurn, false},
		{"business event", RESTNonstream, false, capacityEvent, false},
		{"business 1009", RESTNonstream, false, "", false},
		{"prewarm 1009", RESTNonstream, true, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !isWebsocketUpgrade(r) {
					w.WriteHeader(429)
					_, _ = io.WriteString(w, capacityEvent)
					return
				}
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer c.CloseNow()
				if _, _, err := c.Read(r.Context()); err != nil {
					return
				}
				if tc.raw == "" {
					_ = c.Close(websocket.StatusMessageTooBig, "")
					return
				}
				_ = c.Write(r.Context(), websocket.MessageText, []byte(tc.raw))
			}))
			defer srv.Close()
			err, fallback := capacityCall(t, newOfficialRewriteTransport(t, srv.URL), tc.entry, ws, tc.prewarm)
			env, ok := err.(*EnvelopeError)
			require.True(t, ok && env.Status == 429)
			if tc.raw == "" {
				require.Equal(t, WSFallbackPeer1009, fallback.Reason)
				require.Equal(t, tc.prewarm, fallback.Phase == WSFallbackPrewarm)
			} else {
				raw, _, selected := ResponsesCallEvent(err)
				require.True(t, raw != nil && !selected)
				require.Equal(t, tc.prewarm && tc.raw != capacityEvent, ResponsesRetryAdvice(err).Unsent)
			}
			require.Equal(t, tc.want, ResponsesCapacityRefusal(err, tc.entry, ws, fallback))
		})
	}
}
