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
	"testing"
	"testing/iotest"
	"time"

	"github.com/coder/websocket"
	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"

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
