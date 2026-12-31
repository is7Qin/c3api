// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

const streamRegularCapacity = `{"type":"error","status":429,"error":{"code":"rate_limit_exceeded","type":"rate_limit_error","message":"` + capacityMessage + `"}}`

// Public shapes only: inline history and client declarations, not a captured request.
const capacityStreamInput = `{"model":"gpt-4o","stream":true,"input":[
{"type":"reasoning","id":"rs_history","summary":[],"encrypted_content":"opaque"},
{"type":"function_call","call_id":"f","name":"demo","arguments":"{}"},{"type":"function_call_output","call_id":"f","output":"ok"},
{"type":"custom_tool_call","name":"note","call_id":"c","input":"x"},{"type":"custom_tool_call_output","call_id":"c","output":"ok"},
{"type":"tool_search_call","execution":"client","call_id":"s","arguments":{"query":"demo"}},
{"type":"tool_search_output","execution":"client","call_id":"s","status":"completed","tools":[{"type":"function","name":"demo","parameters":{"type":"object"}}]},
{"type":"web_search_call","status":"completed","action":{"type":"search","query":"example"}},
{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,YQ=="},{"type":"input_text","text":"probe-only-end"}]}],
"tools":[{"type":"namespace","name":"test","tools":[{"type":"function","name":"demo","parameters":{"type":"object","properties":{"file_id":{"type":"string"}}}},
{"type":"custom","name":"note","format":{"type":"text"}}]},{"type":"tool_search","execution":"client"},{"type":"web_search"}]}`

func capacityWinner(id string) []string {
	return []string{strings.Replace(t6RespCreated, "resp_t6", id, 1), t6RespDelta, t6RespItemEv, strings.Replace(t6RespDone, "resp_t6", id, 1)}
}

// Each handshake gets its own peer, so a spurious reconnect or POST cannot
// impersonate another business send. Only the upstream is synthetic.
func capacityPeers(t *testing.T, pipe bool, peers ...*codexWSUpstream) http.RoundTripper {
	t.Helper()
	var routes []http.RoundTripper
	for _, peer := range peers {
		peer.last = 200
		up := newCodexWSServer(t, peer)
		if pipe {
			routes = append(routes, pressureUpgrade(up.Config.Handler))
		} else {
			routes = append(routes, newProxyOfficialRewriteTransportWithAssert(t, up.URL))
		}
	}
	return roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, r.Method)
		require.NotEmpty(t, routes, "unexpected extra handshake")
		rt := routes[0]
		routes = routes[1:]
		return rt.RoundTrip(r)
	})
}

func TestCapacityStreamBlocked(t *testing.T) {
	const hiddenID = `"response_id":"resp_A1"`
	created := `{"type":"response.created",` + hiddenID + `}`
	progress := `{"type":"response.in_progress",` + hiddenID + `}`
	regular := streamRegularCapacity
	ordinary := strings.Replace(regular, capacityMessage, "busy", 1)
	veto := func(header string) string {
		return strings.Replace(regular, `"status"`, `"headers":`+header+`,"status"`, 1)
	}
	rejected := strings.Replace(regular, `"type":"error"`, `"type":"response.rejected"`, 1)
	escaped := strings.Replace(regular, `"type"`, `"ty\u0070e"`, 1)
	for _, tc := range []struct {
		name   string
		lane   int
		frames []string
	}{
		{"rejected", 0, []string{rejected}},
		{"escaped error", 0, []string{escaped}},
		{"direct payload", 0, []string{strings.Replace(regular, `"type":"error"`, `"type":"response.metadata"`, 1)}},
		{"direct payload duplicate directives", 0, []string{strings.Replace(veto(`{"x-should-retry":"false","x-should-retry":"true"}`), `"type":"error"`, `"type":"response.metadata"`, 1)}},
		{"dropped rejected before ordinary refusal", 4, []string{rejected, ordinary}},
		{"dropped rejected before capacity", 3, []string{rejected, regular}},
		{"negative hint", 0, []string{veto(`{"X-Should-Retry":"false"}`)}},
		{"bad hint", 1, []string{veto(`{"Retry-After":"NaN"}`)}},
		{"conflicting hint", 1, []string{strings.Replace(veto(`{"Retry-After":30}`), `"error":{`, `"error":{"headers":{"retry-after":0},`, 1)}},
		{"hidden output text", 0, []string{`{"type":"response.created","response":{"id":"a","output_text":"hidden"}}`, regular}},
		{"hidden tool", 0, []string{`{"type":"response.created","response_id":"a","tool_calls":[{}]}`, regular}},
		{"extra status", 0, []string{`{"type":"response.created","response_id":"a","status_code":200}`, regular}},
		{"queued", 0, []string{`{"type":"response.created","response_id":"a","status":"queued"}`, regular}},
		{"wrong ID", 0, []string{created, strings.Replace(progress, "resp_A1", "b", 1), regular}},
		{"second progress", 0, []string{created, progress, progress, regular}},
		{"interleaved", 0, []string{created, protocolMetadataFrame, progress, regular}},
		{"item", 0, []string{`{"type":"response.output_item.added","item":{"type":"web_search_call"}}`, regular}},
		{"part", 0, []string{`{"type":"response.content_part.added","part":{"type":"output_text"}}`, regular}},
		{"prior directive", 1, []string{`{"type":"codex.response.metadata","headers":{"Retry-After":0}}`, regular}},
		{"drop usage", 4, []string{`{"type":"response.created","response":{"id":"a","usage":{"input_tokens":1}}}`, regular}},
		{"drop tool", 3, []string{string(frameDoneData), regular}},
		{"drop content", 4, []string{`{"type":"unrecognized.delta","delta":"hidden"}`, regular}},
		{"drop cancellation", 4, []string{`{"type":"response.cancelled"}`, regular}},
		{"drop unknown", 4, []string{`{"type":"unknown"}`, regular}},
		{"drop progress", 4, []string{progress, regular}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, ws := newCodexWSScriptUpstream(t, tc.frames...)
			synctest.Test(t, func(t *testing.T) {
				f := newRetryFixture(t, pressureUpgrade(up.Config.Handler), domain.CodexResponsesTransportWS, 2, false)
				q, flow := wireObserverHarness(t, f.Proxy)
				start := time.Now()
				w := rejectionLanes(true)[tc.lane].serve(f)
				require.Equal(t, 429, w.Code, w.Body.String())
				require.Equal(t, 1, ws.upgradesN())
				require.Len(t, ws.framesSnapshot(), 1)
				require.Zero(t, time.Since(start))
				requireCapacityFlow(t, q, flow, []int64{1})
				f.drain(t, 1, 429)
			})
		})
	}
}

func TestCapacityStreamFatal(t *testing.T) {
	for _, lane := range rejectionLanes(true)[:2] {
		for _, phase := range []string{"upgrade", "prewarm", "business", "fallback"} {
			for _, tc := range []struct {
				name, frame, fatal string
				status, public     int
			}{
				{"turn", orderedTurn, "deactivated_workspace", 429, 429},
				{"regular denied", streamRegularCapacity, "token_invalidated", 0, 502},
				{"other message", strings.Replace(streamRegularCapacity, capacityMessage, "busy", 1), "deactivated_workspace", 429, 200},
			} {
				t.Run(lane.path+"/"+phase+"/"+tc.name, func(t *testing.T) {
					frame := strings.Replace(tc.frame, `"error":{`, `"detail":{"code":"`+tc.fatal+`"},"error":{`, 1)
					if phase == "upgrade" || phase == "fallback" {
						// Only the transport knows the status.
						frame = strings.Replace(frame, `"type":"error","status":429,`, "", 1)
					} else if tc.name == "regular denied" {
						frame = `{"headers":{"x-should-retry":"false"},` + frame[1:]
					}
					a, b := &codexWSUpstream{frameScript: []string{frame}}, &codexWSUpstream{frameScript: capacityWinner("resp_B")}
					if phase == "prewarm" {
						a.prewarmScript = []string{frame}
					}
					first, next := capacityPeers(t, true, a), capacityPeers(t, true, b)
					synctest.Test(t, func(t *testing.T) {
						gets, posts := 0, 0
						rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
							if r.Method == http.MethodGet {
								gets++
								switch {
								case gets > 1:
									return next.RoundTrip(r)
								case phase == "fallback":
									return reasoningReply(r, 426, `{}`), nil
								case phase != "upgrade":
									return first.RoundTrip(r)
								}
							} else {
								posts++
								_ = r.Body.Close()
							}
							resp := capacityReply(r, frame, "")
							if tc.name == "regular denied" {
								resp.Header.Set("X-Should-Retry", "false")
							}
							return resp, nil
						})
						f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 2, true)
						q, flow := wireObserverHarness(t, f.Proxy)
						start := time.Now()
						w := lane.serve(f)
						require.Zero(t, time.Since(start))
						calls, id, _ := f.failures.snapshot()
						require.Equal(t, 1, calls)
						require.EqualValues(t, 1, id)
						rows := flow.snapshot()
						require.NotEmpty(t, rows)
						require.True(t, rows[0].AccountFatal)
						require.EqualValues(t, tc.status, rows[0].HTTPStatus)
						require.NotContains(t, w.Body.String(), tc.fatal)
						require.NotContains(t, w.Body.String(), capacityMessage)
						us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
						f.requireReleased(t)
						if tc.public == 200 {
							requireCapacityFlow(t, q, flow, []int64{1, 2})
							require.Len(t, us, 1)
						} else {
							requireCapacityFlow(t, q, flow, []int64{1})
							require.Equal(t, 1, gets)
							require.Empty(t, b.framesSnapshot())
							require.Empty(t, us)
							require.Len(t, es, 2) // fatal audit and final rejection
						}
						require.Equal(t, tc.public, w.Code)
						wantPosts, wantCreates := 0, 0
						if phase == "fallback" {
							wantPosts = 1
						}
						if phase == "business" {
							wantCreates = 1
						}
						require.Equal(t, wantPosts, posts)
						require.Len(t, a.framesSnapshot(), wantCreates)
					})
				})
			}
		}
	}
}

func TestCapacityStreamPrewarmDeclaration(t *testing.T) {
	frame := func(declaration string) string {
		return strings.Replace(streamRegularCapacity, `"type":"error"`, declaration, 1)
	}
	rejected := frame(`"type":"response.rejected","headers":{"X-Should-Retry":"false"}`)
	for _, lane := range rejectionLanes(true)[:2] {
		for _, tc := range []struct {
			name   string
			frames []string
			status int
		}{
			{"escaped", []string{frame(`"ty\u0070e":"error"`)}, 429},
			{"rejected", []string{rejected}, 429},
			{"failed", []string{frame(`"type":"response.failed"`)}, 429},
			{"other message", []string{strings.Replace(rejected, capacityMessage, "busy", 1)}, 200},
			{"unknown then close", []string{frame(`"type":"other"`)}, 200},
			{"close", []string{}, 200},
		} {
			t.Run(lane.path+"/"+tc.name, func(t *testing.T) {
				a := &codexWSUpstream{prewarmScript: tc.frames}
				b := &codexWSUpstream{frameScript: capacityWinner("resp_B")}
				rt := capacityPeers(t, true, a, b)
				synctest.Test(t, func(t *testing.T) {
					f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 2, false)
					q, flow := wireObserverHarness(t, f.Proxy)
					start := time.Now()
					w := lane.serve(f)
					require.Zero(t, time.Since(start))
					require.Len(t, a.prewarmsSnapshot(), 1)
					require.Empty(t, a.framesSnapshot())
					require.Equal(t, tc.status, w.Code)
					if tc.status == 429 {
						require.Zero(t, b.upgradesN())
						requireCapacityFlow(t, q, flow, []int64{1})
					} else {
						requireCapacityFlow(t, q, flow, []int64{1, 2})
					}
					f.drain(t, 1, tc.status)
				})
			})
		}
	}
}

func TestCapacityStreamOrderMatrix(t *testing.T) {
	for i, lane := range rejectionLanes(true) {
		for _, phase := range []string{"business", "prewarm-read", "read-prewarm", "A2 wins", "all refused", "ordinary 429"} {
			t.Run(lane.path+"/"+phase, func(t *testing.T) {
				a1 := &codexWSUpstream{frameScript: []string{protocolMetadataFrame, protocolTimingFrame, orderedTurn}}
				a2 := &codexWSUpstream{frameScript: []string{orderedWarm}}
				if i == 0 || lane.dir == domain.ProtocolConvertGeminiToResp {
					// Neither direct hold nor a Gemini drop grants permission on its own.
					a2.frameScript = []string{t6RespCreated, progressFrame, orderedWarm}
				}
				b := &codexWSUpstream{frameScript: capacityWinner("resp_B")}
				ids, peers, lower := []int64{1, 1, 2}, []*codexWSUpstream{a1, a2, b}, 6*time.Second
				status, failures := 200, 2
				switch phase {
				case "prewarm-read":
					a1.prewarmScript = []string{orderedTurn}
				case "read-prewarm":
					a2.prewarmScript = []string{orderedWarm}
				case "A2 wins":
					a2.frameScript = capacityWinner("resp_A2")
					ids, peers, lower, failures = ids[:2], peers[:2], 5*time.Second, 1
				case "all refused":
					b.frameScript = []string{streamRegularCapacity}
					status, failures = 429, 3
				case "ordinary 429":
					a1.frameScript = []string{strings.Replace(streamRegularCapacity, capacityMessage, "busy", 1)}
					ids, peers, lower, failures = []int64{1, 2}, []*codexWSUpstream{a1, b}, 0, 1
				}
				rt := capacityPeers(t, true, peers...)
				synctest.Test(t, func(t *testing.T) {
					f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 3, true)
					f.cfg.FailoverAttempts = 8
					q, flow := wireObserverHarness(t, f.Proxy)
					start := time.Now()
					w := lane.serve(f)
					elapsed := time.Since(start)
					require.Equal(t, status, w.Code, w.Body.String())
					requireCapacityFlow(t, q, flow, ids)
					require.GreaterOrEqual(t, elapsed, lower)
					require.Less(t, elapsed, lower+2*time.Second)
					for _, peer := range peers {
						require.Len(t, peer.prewarmsSnapshot(), 1)
						if peer.prewarmScript != nil {
							require.Empty(t, peer.framesSnapshot())
						} else {
							require.Len(t, peer.framesSnapshot(), 1)
						}
					}
					require.Equal(t, ids[len(ids)-1], f.drain(t, failures, status).AccountID)
					wire := w.Body.String()
					require.NotContains(t, wire, "resp_t6")
					require.NotContains(t, wire, capacityMessage)
					if status == 429 {
						require.True(t, json.Valid(w.Body.Bytes()), wire)
						require.Equal(t, 1, strings.Count(wire, "rate limited"), wire)
					} else {
						if i == 0 {
							require.Equal(t, progressWire(peers[len(peers)-1].frameScript...)+"data: [DONE]\n\n", wire)
						} else {
							require.Equal(t, 1, strings.Count(wire, "Hello"), wire)
						}
						if i == 4 {
							require.True(t, json.Valid(w.Body.Bytes()), wire)
						} else {
							require.Contains(t, wire, "data:")
						}
					}
				})
			})
		}
	}
}

func TestCapacityStreamOrderReuse(t *testing.T) {
	// Authenticate and complete one round. The next business create must be
	// read by the same peer, with neither a second handshake nor a prewarm.
	reused := make(chan string, 1)
	first := &codexWSUpstream{onCreate: func(c *websocket.Conn) {
		if c.Write(t.Context(), websocket.MessageText, []byte(t6RespDone)) != nil {
			return
		}
		_, raw, err := c.Read(t.Context())
		if err != nil {
			return
		}
		reused <- string(raw)
		if err := c.Write(t.Context(), websocket.MessageText, []byte(orderedWarm)); err != nil {
			t.Error(err)
		}
	}}
	second := &codexWSUpstream{frameScript: capacityWinner("resp_A2")}
	f := newRetryFixture(t, capacityPeers(t, false, first, second), domain.CodexResponsesTransportWS, 1, false)
	prior := f.serve(contResponsesReq(retryRequest))
	require.Equal(t, 200, prior.Code)
	require.Contains(t, prior.Body.String(), "resp_t6")
	q, flow := wireObserverHarness(t, f.Proxy)
	w := f.serve(contResponsesReq(strings.Replace(retryRequest, "fixture", "reuse-marker", 1)))
	require.Len(t, reused, 1)
	frame := <-reused
	require.Contains(t, frame, "reuse-marker")
	require.False(t, isPrewarmFrame([]byte(frame)))
	require.Len(t, first.prewarmsSnapshot(), 1)
	require.Len(t, second.framesSnapshot(), 1)
	requireCapacityFlow(t, q, flow, []int64{1, 1})
	require.Equal(t, 200, w.Code)
	require.Equal(t, progressWire(second.frameScript...)+"data: [DONE]\n\n", w.Body.String())
	us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	require.Empty(t, es)
	require.Len(t, us, 2)
	require.NotEqual(t, us[0].RequestID, us[1].RequestID)
	require.Len(t, f.attempts.snapshot(), 1)
	require.Equal(t, us[1].RequestID, f.attempts.snapshot()[0].RequestID)
	f.requireReleased(t)
}

func TestCapacityStreamBlockedInput(t *testing.T) {
	for name, body := range map[string]string{
		"file IDs":          strings.Replace(capacityStreamInput, `"format":{"type":"text"}`, `"format":{"type":"text","file_ids":null}`, 1),
		"unpaired":          strings.Replace(capacityStreamInput, `"call_id":"s","status"`, `"call_id":"other","status"`, 1),
		"previous response": strings.Replace(retryRequest, `"input":`, `"previous_response_id":"rs_previous","input":`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			up, ws := newCodexWSScriptUpstream(t, streamRegularCapacity)
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportWS, 2, false)
			q, flow := wireObserverHarness(t, f.Proxy)
			w := f.serve(contResponsesReq(body))
			require.Equal(t, 429, w.Code, w.Body.String())
			requireCapacityFlow(t, q, flow, []int64{1})
			require.Len(t, ws.framesSnapshot(), 1)
			f.drain(t, 1, 429)
		})
	}
}

func TestCapacityStreamBlockedDelivery(t *testing.T) {
	for i, lane := range rejectionLanes(true)[:3] {
		t.Run(lane.path, func(t *testing.T) {
			prefix, marker := t6RespCreated, "resp_t6"
			if i == 0 {
				prefix, marker = retryDelta, "hello"
			}
			up, ws := newCodexWSScriptUpstream(t, prefix, streamRegularCapacity)
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportWS, 2, false)
			q, flow := wireObserverHarness(t, f.Proxy)
			w := lane.serve(f)
			require.Equal(t, 200, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), marker)
			require.Len(t, ws.framesSnapshot(), 1)
			requireCapacityFlow(t, q, flow, []int64{1})
			require.True(t, flow.snapshot()[0].BusinessFrameSent)
			require.Empty(t, f.attempts.snapshot())
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Len(t, us, 1)
			require.Len(t, es, 1)
			require.Equal(t, us[0].RequestID, es[0].RequestID)
			f.requireReleased(t)
		})
	}
	t.Run("flushed heartbeat", func(t *testing.T) {
		w := &pressureFlushGate{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
		ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
			defer close(w.release)
			select {
			case <-w.first:
			case <-time.After(3 * time.Second):
				t.Error("missing heartbeat")
				return
			}
			if err := c.Write(t.Context(), websocket.MessageText, []byte(streamRegularCapacity)); err != nil {
				t.Error(err)
			}
		}}
		up := newCodexWSServer(t, ws)
		f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportWS, 2, false)
		f.cfg.StreamKeepaliveInterval = 25 * time.Millisecond
		q, flow := wireObserverHarness(t, f.Proxy)
		AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
		require.Equal(t, 200, w.Code)
		require.Contains(t, w.Body.String(), ": keepalive")
		require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.failed"))
		require.Len(t, ws.framesSnapshot(), 1)
		requireCapacityFlow(t, q, flow, []int64{1})
		requireCommitState(t, f.drain(t, 0, 429), CommitUpstreamResponded)
	})
	t.Run("masked budget", func(t *testing.T) {
		ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
			if err := c.Write(t.Context(), websocket.MessageText, []byte(streamRegularCapacity)); err != nil {
				t.Error(err)
			}
		}}
		up := newCodexWSServer(t, ws)
		base := gateReplayWrite(newFirstFrameGuardTransport(t, up.URL), true, nil)
		var gate finalReadGate
		rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			resp, err := base.RoundTrip(r)
			if err == nil {
				resp.Body.(*replayWriteBarrier).afterClose = func() error { gate.armed.Store(true); return nil }
			}
			return resp, err
		})
		f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 2, false)
		f.streamBudget = gate.budget
		q, flow := wireObserverHarness(t, f.Proxy)
		w := f.serve(contResponsesReq(retryRequest))
		require.True(t, gate.fired.Load())
		require.Equal(t, 429, w.Code)
		require.Len(t, ws.framesSnapshot(), 1)
		requireCapacityFlow(t, q, flow, []int64{1})
		f.drain(t, 1, 429)
	})
	t.Run("revoked heartbeat", func(t *testing.T) {
		rt, run := finalBlockedHeartbeat(t, streamRegularCapacity)
		run(newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 2, true))
	})
	t.Run("ingress cancellation", func(t *testing.T) {
		r := contResponsesReq(retryRequest)
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
			cancel()
			_ = c.Write(t.Context(), websocket.MessageText, []byte(streamRegularCapacity))
		}}
		up := newCodexWSServer(t, ws)
		f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportWS, 2, true)
		q, flow := wireObserverHarness(t, f.Proxy)
		w := f.serve(r.WithContext(ctx))
		require.Empty(t, w.Body.String())
		require.Len(t, ws.framesSnapshot(), 1)
		require.Len(t, flow.snapshot(), 1)
		require.Equal(t, ResultClientCancel, flow.snapshot()[0].Result)
		require.Zero(t, q.GlobalInflight())
		require.Empty(t, f.attempts.snapshot())
		us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		require.Empty(t, us)
		require.Len(t, es, 1)
		require.Equal(t, domain.ErrAbort, es[0].ErrorType)
		requireCapacityHealth(t, f)
		f.requireReleased(t)
	})
}

func TestCapacityStreamBlockedOwner(t *testing.T) {
	t.Run("HTTP fallback with large unrelated payload", func(t *testing.T) {
		rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				return reasoningReply(r, 426, `{}`), nil
			}
			_ = r.Body.Close()
			return reasoningReply(r, 200, sseData("error", strings.Replace(retryTurn, "busy", strings.Repeat("x", 4097), 1))), nil
		})
		f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 1, false)
		sel, _ := f.hold(t, domain.FormatOpenAIResponses)
		defer sel.HandleOrDetached().Release()
		_, _, handled, err := f.callCodexResponses(t.Context(), httptest.NewRecorder(), contResponsesReq(retryRequest), "owner", 10, time.Now(), sel, []byte(retryRequest), true, responseDelivery{})
		require.False(t, handled)
		require.Error(t, err)
		_, proof := unwrapRecoveryEvidence(err)
		require.Zero(t, proof, "unowned HTTP read must not acquire an outer recovery marker")
	})
	for _, tc := range []struct {
		name, frame string
		veto        bool
	}{
		{"eligible", streamRegularCapacity, true},
		{"denied", strings.Replace(streamRegularCapacity, `"status"`, `"headers":{"X-Should-Retry":"false"},"status"`, 1), true},
		{"payload", strings.Replace(streamRegularCapacity, `"type":"error"`, `"type":"response.rejected"`, 1), true},
		{"other", strings.Replace(streamRegularCapacity, capacityMessage, "busy", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, _ := newCodexWSScriptUpstream(t, tc.frame)
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportWS, 1, false)
			sel, _ := f.hold(t, domain.FormatOpenAIResponses)
			defer sel.HandleOrDetached().Release()
			code, _, handled, err := f.callCodexResponses(t.Context(), httptest.NewRecorder(), contResponsesReq(retryRequest), "owner", 10, time.Now(), sel, []byte(retryRequest), true, responseDelivery{})
			require.Equal(t, 429, code)
			require.False(t, handled)
			_, proof := unwrapRecoveryEvidence(err)
			require.Equal(t, tc.veto, proof.veto)
			require.Equal(t, capacityNone, proof.capacity)
		})
	}
}

func TestCapacityStreamBlockedPressure(t *testing.T) {
	// The pump queues the 429 and later retires. Leave the gateway budget
	// live: expiry or generic turn advice must not mask a missing pressure veto.
	for _, lane := range rejectionLanes(true)[:2] {
		t.Run(lane.path, func(t *testing.T) {
			ws := &codexWSUpstream{last: 200}
			up := newCodexWSServer(t, ws)
			synctest.Test(t, func(t *testing.T) {
				f, _ := pressureBudgetFixture(t, ws, pressureUpgrade(up.Config.Handler), "read", false, streamRegularCapacity)
				f.streamBudget = nil
				f.cfg.UpstreamStreamTimeout = 20 * time.Second
				q, flow := wireObserverHarness(t, f.Proxy)
				start := time.Now()
				w := lane.serve(f)
				require.Equal(t, 429, w.Code)
				require.Equal(t, 2*time.Second, time.Since(start))
				require.Len(t, ws.framesSnapshot(), 1)
				requireCapacityFlow(t, q, flow, []int64{1})
				f.drain(t, 1, 429)
			})
		})
	}
}

func TestCapacityStreamOrder(t *testing.T) {
	for _, phase := range []string{"business", "held-created", "ordinary"} {
		t.Run(phase, func(t *testing.T) {
			a1, a2 := &codexWSUpstream{frameScript: []string{orderedTurn}}, &codexWSUpstream{frameScript: []string{orderedTurn}}
			b := &codexWSUpstream{frameScript: capacityWinner("resp_B")}
			switch phase {
			case "held-created":
				a1.frameScript = []string{strings.Replace(t6RespCreated, "resp_t6", "resp_A1", 1), orderedWarm}
				a2.frameScript = []string{strings.Replace(t6RespCreated, "resp_t6", "resp_A2", 1), orderedTurn}
			case "ordinary":
				a1.frameScript = []string{strings.Replace(streamRegularCapacity, `"status"`, `"headers":{"Retry-After":1},"status"`, 1)}
				a2.frameScript = []string{streamRegularCapacity}
			}
			f := newRetryFixture(t, capacityPeers(t, false, a1, a2, b), domain.CodexResponsesTransportWS, 2, false)
			q, flow := wireObserverHarness(t, f.Proxy)
			start := time.Now()
			w := f.serve(contResponsesReq(capacityStreamInput))
			elapsed := time.Since(start)
			t.Logf("HTTP %d after %v; creates A1/A2/B=%d/%d/%d", w.Code, elapsed, len(a1.framesSnapshot()), len(a2.framesSnapshot()), len(b.framesSnapshot()))
			requireCapacityFlow(t, q, flow, []int64{1, 1, 2})
			require.Equal(t, 200, w.Code)
			if phase == "business" {
				require.GreaterOrEqual(t, elapsed, 5*time.Second)
			}
			last := f.drain(t, 2, 200)
			require.EqualValues(t, 2, last.AccountID)
			for i, a := range flow.snapshot() {
				require.EqualValues(t, fmt.Sprintf("%s:%d", last.RequestID, i+1), a.ID)
				require.Equal(t, phase == "held-created" || i == 2, a.Timing.TTFTMS != nil)
			}
			for i, row := range f.attempts.snapshot() {
				require.Equal(t, last.RequestID, row.RequestID)
				require.EqualValues(t, i+1, row.Ordinal)
				require.EqualValues(t, 1, row.AccountID)
				require.Equal(t, 429, row.StatusCode)
			}
			for i, peer := range []*codexWSUpstream{a1, a2, b} {
				require.Len(t, peer.prewarmsSnapshot(), 1)
				require.Len(t, peer.framesSnapshot(), 1)
				require.Equal(t, []string{"Bearer test-1", "Bearer test-1", "Bearer test-2"}[i], peer.header(0).Get("Authorization"))
				request := peer.prewarmsSnapshot()[0] + peer.framesSnapshot()[0]
				for _, marker := range []string{"opaque", "tool_search_output", "custom_tool_call_output", "web_search_call", "probe-only-end"} {
					require.Contains(t, request, marker)
				}
				require.NotContains(t, request, "resp_A")
			}
			wire := w.Body.String()
			require.NotContains(t, wire, "resp_A")
			require.NotContains(t, wire, capacityMessage)
			require.Equal(t, progressWire(b.frameScript...)+"data: [DONE]\n\n", wire)
		})
	}
}
