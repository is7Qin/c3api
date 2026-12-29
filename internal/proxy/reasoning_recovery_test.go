// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/protoconv"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

const reasoningHistory = `[{"type":"reasoning","id":"rs_private-marker","summary":[],"encrypted_content":"omit-me"},{"type":"reasoning","id":"rs_keep","summary":[],"encrypted_content":"keep-me"},{"role":"user","content":"hi"}]`

func reasoningRequest(stream bool) string {
	return fmt.Sprintf(`{"model":"gpt-4o","stream":%t,"input":%s}`, stream, reasoningHistory)
}

func reasoningShape(body []byte, revised bool) bool {
	input := gjson.GetBytes(body, "input")
	target := input.Get("0.encrypted_content")
	return input.Get("#").Int() == 3 && input.Get("0.id").Str == "rs_private-marker" &&
		input.Get("0.type").Str == "reasoning" && input.Get("0.summary").IsArray() &&
		input.Get("1.id").Str == "rs_keep" && input.Get("1.encrypted_content").Str == "keep-me" &&
		input.Get("2.role").Str == "user" && ((!revised && target.Str == "omit-me") || (revised && !target.Exists()))
}

func TestReasoningRecovery(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			var posts atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := posts.Add(1)
				body := readFakeUpstreamBody(r)
				if r.Method != http.MethodPost || contentEncoding(r.Header) != "zstd" || !reasoningShape(body, n == 2) ||
					r.Header.Get("Authorization") != "Bearer test-1" || gjson.GetBytes(body, "model").Str != "gpt-5" ||
					gjson.GetBytes(body, "service_tier").Str != "priority" {
					t.Error("incorrect Responses POST")
					w.WriteHeader(400)
					return
				}
				if n == 1 {
					w.WriteHeader(400)
					_, _ = io.WriteString(w, reasoningRejection)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, sseData("", responsesWSCompletedFrame))
			}))
			defer up.Close()
			f := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), domain.CodexResponsesTransportHTTP, 2, true)
			f.waiting = nil // no ticket is available
			f.accounts[0].Template.ModelMapping = map[string]domain.ModelMappingEntry{"gpt-4o": {MappedModel: "gpt-5", Mode: domain.ModelMappingModeExplicit}}
			f.reload(t)
			pinWSRoute(f.Proxy, 1, 2)
			m := activeKey(1, 1, 10)
			m.UserMaxConc, m.KeyMaxConc, m.HasQuota, m.Quota = 1, 1, true, domain.MoneyUnitsPerUSD
			m.ServiceTierForce = domain.ServiceTierForce{"priority": {"gpt-4o"}}.Compile()
			f.auth.Upsert("ck-1", m)
			f.cfg.BillingCapture = true
			prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-5": proxyPricing()}, variants: map[string][]*domain.PriceVariant{"gpt-5": proxyPricingVariants()}}
			f.bill = &BillingHooks{Resolver: prices, Balances: reloadBalances(t, map[int64]int64{1: domain.MoneyUnitsPerUSD})}
			q, tap := wireObserverHarness(t, f.Proxy)
			w := f.serve(contResponsesReq(reasoningRequest(stream)))
			usage, errs := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			obs := tap.snapshot()
			var accounts []int64
			for _, o := range obs {
				accounts = append(accounts, o.AccountID)
			}
			sends := int(posts.Load())
			require.Equal(t, []int64{1, 1}, accounts)
			require.Equal(t, 2, sends)
			require.Equal(t, 200, w.Code)
			require.False(t, strings.Contains(w.Body.String(), "private-marker"))
			require.Len(t, usage, 1)
			require.Empty(t, errs)
			require.EqualValues(t, 11, usage[0].TotalTokens)
			require.Equal(t, "gpt-5", usage[0].MappedModel)
			require.Equal(t, "priority", usage[0].BillingTier)
			require.Positive(t, usage[0].Cost)
			require.Equal(t, usage[0].Cost, f.auth.gate.store.Load().quotas[1].consumed.Load())
			require.Equal(t, 3, prices.call) // two prechecks and a single settlement
			require.Zero(t, f.auth.InFlightUsers()[1])
			require.Zero(t, f.auth.gate.store.Load().keys[1].Load())
			require.True(t, obs[0].RevisedInput)
			require.NoError(t, obs[0].Validate())
			require.False(t, CanRetry(obs[0].CallerCategory, obs[0]))
			attempts := f.attempts.snapshot()
			require.Len(t, attempts, 1)
			require.Equal(t, usage[0].RequestID, attempts[0].RequestID)
			require.Equal(t, 400, attempts[0].StatusCode)
			require.Equal(t, "upstream_responded", *attempts[0].CommitState)
			require.EqualValues(t, 1, attempts[0].Ordinal)
			require.False(t, obs[0].Terminal || obs[0].AccountFatal)
			require.EqualValues(t, 2, obs[1].Ordinal)
			require.Equal(t, &obs[0].ID, obs[1].PreviousAttemptID)
			require.Equal(t, ResultSuccess, obs[1].Result)
			edges := collectFlowRows(q)
			require.Len(t, edges, 2)
			require.False(t, edges[0].IsTerminal)
			require.True(t, edges[1].IsTerminal)
			require.Equal(t, "retry", edges[1].TransitionReason)
			require.Equal(t, "4xx", edges[1].PreviousOutcome)
			require.Zero(t, q.GlobalInflight())
			f.sched.FlushRules()
			require.Empty(t, f.health.throttles())
		})
	}
}

func TestReasoningRecoverySIWCHistory(t *testing.T) {
	// Both originals project to the same first POST. Only the original with
	// a unique reasoning ID may be corrected after an upstream rejection.
	const marker = `{"type":"agent_message","content_unavailable":true}`
	wantFirst := fmt.Sprintf(`[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]},%s`, marker, reasoningHistory[1:])
	duplicate := `{"id":"rs_private-marker",` + siwcEncryptedAgent[1:]
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name, agent      string
			failures, status int
			accounts         []int64
		}{
			{"direct", siwcEncryptedAgent, 0, 200, []int64{1}},
			{"corrected", siwcEncryptedAgent, 1, 200, []int64{1, 1}},
			{"ambiguous", duplicate, 1, 400, []int64{1}},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				var posts atomic.Int32
				inputs := make(chan string, 2)
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
						t.Error("expected SIWC Responses POST")
						w.WriteHeader(400)
						return
					}
					n := posts.Add(1)
					if n > 2 {
						t.Error("unexpected third SIWC POST")
						w.WriteHeader(400)
						return
					}
					body := readFakeUpstreamBody(r)
					if gjson.GetBytes(body, "model").Str != "gpt-5" || gjson.GetBytes(body, "service_tier").Str != "priority" {
						t.Error("missing model mapping or forced tier")
					}
					inputs <- gjson.GetBytes(body, "input").Raw
					if n == 1 && tc.failures != 0 {
						w.WriteHeader(400)
						_, _ = io.WriteString(w, reasoningHydration)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, sseData("", responsesWSCompletedFrame))
				}))
				defer up.Close()
				f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportHTTP, 2, true)
				f.accounts[0].Template.ModelMapping = map[string]domain.ModelMappingEntry{"gpt-4o": {MappedModel: "gpt-5", Mode: domain.ModelMappingModeExplicit}}
				f.useSIWC(t)
				pinWSRoute(f.Proxy, 1, 2)
				m := activeKey(1, 1, 10)
				m.UserMaxConc, m.KeyMaxConc, m.HasQuota, m.Quota = 1, 1, true, domain.MoneyUnitsPerUSD
				m.ServiceTierForce = domain.ServiceTierForce{"priority": {"gpt-4o"}}.Compile()
				f.auth.Upsert("ck-1", m)
				f.cfg.BillingCapture = true
				prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-5": proxyPricing()}, variants: map[string][]*domain.PriceVariant{"gpt-5": proxyPricingVariants()}}
				f.bill = &BillingHooks{Resolver: prices, Balances: reloadBalances(t, map[int64]int64{1: domain.MoneyUnitsPerUSD})}
				_, tap := wireObserverHarness(t, f.Proxy)
				body := strings.Replace(reasoningRequest(stream), reasoningHistory, `[`+tc.agent+`,`+reasoningHistory[1:], 1)
				before := ConvLocalRejects()
				w := f.serve(contResponsesReq(body))
				require.Equal(t, len(tc.accounts), int(posts.Load()), "SIWC POST count (HTTP %d, local rejects +%d)", w.Code, ConvLocalRejects()-before)
				require.Equal(t, before, ConvLocalRejects())
				require.Equal(t, tc.status, w.Code)
				row := f.drain(t, tc.failures, tc.status)
				obs := tap.snapshot()
				require.Len(t, obs, len(tc.accounts))
				for i, account := range tc.accounts {
					require.Equal(t, account, obs[i].AccountID)
					require.EqualValues(t, i+1, obs[i].Ordinal)
					require.Equal(t, i == len(tc.accounts)-1, obs[i].Terminal)
					require.Equal(t, i == 0 && len(tc.accounts) == 2, obs[i].RevisedInput)
				}
				first := <-inputs
				require.True(t, first == wantFirst, "unexpected SIWC history projection")
				if len(tc.accounts) == 2 {
					second := <-inputs
					require.True(t, second == strings.Replace(first, `,"encrypted_content":"omit-me"`, "", 1), "correction must change only the targeted reasoning field")
					require.Equal(t, &obs[0].ID, obs[1].PreviousAttemptID)
				}
				if tc.failures != 0 {
					require.Equal(t, ResultFailed, obs[0].Result)
					require.EqualValues(t, 400, obs[0].HTTPStatus)
					require.Equal(t, CommitUpstreamResponded, obs[0].Commit)
					attempt := f.attempts.snapshot()[0]
					require.Equal(t, row.RequestID, attempt.RequestID)
					require.EqualValues(t, 1, attempt.Ordinal)
					require.Equal(t, 400, attempt.StatusCode)
					require.Equal(t, new("upstream_responded"), attempt.CommitState)
				}
				require.Equal(t, row.Cost, f.auth.gate.store.Load().quotas[1].consumed.Load())
				if tc.status == 200 {
					require.Equal(t, ResultSuccess, obs[len(obs)-1].Result)
					require.Positive(t, row.Cost)
					require.Equal(t, len(tc.accounts)+1, prices.call) // precheck each POST, settle once
				}
			})
		}
	}
}

func TestResponsesProtocolPrelude(t *testing.T) {
	for _, prefix := range []string{protocolMetadataFrame, protocolTimingFrame} {
		name := gjson.Get(prefix, "type").Str
		for _, tc := range []struct{ code, frame string }{
			{"context_length_exceeded", inputStatusReject},
			{rejectionCode, `{"type":"error","status":400,` + reasoningRejection[1:]},
		} {
			t.Run(name+"/"+tc.code, func(t *testing.T) {
				up, ws := newCodexWSScriptUpstream(t, prefix, tc.frame)
				f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportWS, 1, true)
				f.useSIWC(t)
				if prefix == protocolMetadataFrame && tc.code == rejectionCode {
					f.cfg.FailoverAttempts = 1 // Even a verified correction must fit the dispatch cap.
				}
				w := f.serve(contResponsesReq(reasoningRequest(true)))
				usage, errs := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				attempts := f.attempts.snapshot()
				creates := ws.framesSnapshot()
				require.Len(t, creates, 1)
				require.True(t, reasoningShape([]byte(creates[0]), false))
				require.Equal(t, 400, w.Code)
				require.Len(t, attempts, 1)
				require.Equal(t, 400, attempts[0].StatusCode)
				require.Equal(t, new("upstream_responded"), attempts[0].CommitState)
				require.Empty(t, usage)
				require.Len(t, errs, 1)
				require.Equal(t, 400, errs[0].StatusCode)
				require.Equal(t, tc.code, gjson.GetBytes(w.Body.Bytes(), "error.code").Str)
				require.NotContains(t, w.Body.String(), name)
				require.NotContains(t, w.Body.String(), "private")
			})
		}
	}
	t.Run("success", func(t *testing.T) {
		up, ws := newCodexWSScriptUpstream(t, protocolMetadataFrame, protocolTimingFrame, respTermDelta, responsesWSCompletedFrame)
		f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportWS, 1, true)
		f.useSIWC(t)
		w := f.serve(contResponsesReq(reasoningRequest(true)))
		require.Equal(t, 200, w.Code)
		require.Len(t, ws.framesSnapshot(), 1)
		require.Contains(t, w.Body.String(), "[DONE]") // the SDK's final data line has no type
		require.Equal(t, []string{"codex.response.metadata", "responsesapi.websocket_timing", "response.output_text.delta", "response.completed", ""}, sseTopLevelTypes(w.Body.String()))
		require.EqualValues(t, 11, f.drain(t, 0, 200).TotalTokens)
	})
}

func TestReasoningRecoveryProtocolPrelude(t *testing.T) {
	consumed := `{"type":"error","status":400,` + reasoningRejection[1:]
	returned := `{"type":"response.failed",` + reasoningHydration[1:]
	for _, stream := range []bool{false, true} {
		direct := rejectionLane{"", "/v1/responses", reasoningRequest(stream)}
		for _, tc := range []struct {
			name, frame string
			lane        rejectionLane
		}{
			{"consumed", consumed, direct},
			{"returned", returned, direct},
			{"converted", returned, reasoningMessages(t, stream)},
			{"repeat", consumed, direct},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				var creates atomic.Int32
				ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
					frames := []string{protocolMetadataFrame, tc.frame}
					if creates.Add(1) > 1 {
						if tc.name == "repeat" { // A different, still-present target cannot buy a third create.
							frames[1] = strings.Replace(tc.frame, "rs_private-marker", "rs_keep", 1)
						} else {
							frames = []string{responsesWSCompletedFrame}
						}
					}
					for _, frame := range frames {
						if err := c.Write(t.Context(), websocket.MessageText, []byte(frame)); err != nil {
							t.Error(err)
							return
						}
					}
				}}
				up := newCodexWSServer(t, ws)
				f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportWS, 2, true)
				f.useSIWC(t)
				f.cfg.BillingCapture = true
				prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricing()}}
				f.bill = &BillingHooks{Resolver: prices, Balances: reloadBalances(t, map[int64]int64{1: domain.MoneyUnitsPerUSD})}
				w := tc.lane.serve(f)
				require.EqualValues(t, 2, creates.Load())
				wires := ws.framesSnapshot()
				require.Len(t, wires, 2)
				for i, wire := range wires {
					require.Equal(t, "response.create", gjson.Get(wire, "type").Str)
					require.True(t, reasoningShape([]byte(wire), i == 1))
				}
				require.NotContains(t, w.Body.String(), "codex.response.metadata")
				require.NotContains(t, w.Body.String(), "private-marker")
				require.NotContains(t, w.Body.String(), "reflected-prompt")
				attempts := f.attempts.snapshot()
				if tc.name == "repeat" {
					require.Equal(t, 400, w.Code)
					require.Equal(t, rejectionCode, gjson.GetBytes(w.Body.Bytes(), "error.code").Str)
					f.drain(t, 2, 400)
					require.Equal(t, attempts[0].AccountID, attempts[1].AccountID)
					require.Equal(t, 400, attempts[1].StatusCode)
					return
				}
				require.Equal(t, 200, w.Code)
				require.Len(t, attempts, 1)
				require.Equal(t, 400, attempts[0].StatusCode)
				require.Equal(t, new("upstream_responded"), attempts[0].CommitState)
				row := f.drain(t, 1, 200)
				require.Equal(t, attempts[0].AccountID, row.AccountID)
				require.Equal(t, attempts[0].RequestID, row.RequestID)
				require.EqualValues(t, 11, row.TotalTokens)
				require.Positive(t, row.Cost)
				require.Equal(t, 3, prices.call) // two prechecks, one settlement
			})
		}
	}
	t.Run("mapper dropped prior work", func(t *testing.T) {
		up, ws := newCodexWSScriptUpstream(t, protocolMetadataFrame, convCodexRespInProgress, returned)
		f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportWS, 1, true)
		f.useSIWC(t)
		w := reasoningMessages(t, true).serve(f)
		wires := ws.framesSnapshot()
		require.Len(t, wires, 1)
		require.True(t, reasoningShape([]byte(wires[0]), false))
		require.Equal(t, 400, w.Code)
		require.NotContains(t, w.Body.String(), "private-marker")
		f.drain(t, 1, 400)
	})
}

func TestReasoningRecoveryProtocolPreludeCommitted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
	}{{"heartbeat", 1}, {"overflow", 65}} {
		t.Run(tc.name, func(t *testing.T) {
			w := &gateWriter{header: make(http.Header), first: make(chan struct{}), release: make(chan struct{})}
			close(w.release)
			ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
				for range tc.count {
					if err := c.Write(t.Context(), websocket.MessageText, []byte(protocolMetadataFrame)); err != nil {
						t.Error(err)
						return
					}
				}
				if tc.name == "heartbeat" {
					select {
					case <-w.first:
					case <-time.After(5 * time.Second):
						t.Error("no downstream heartbeat")
						return
					}
				}
				if err := c.Write(t.Context(), websocket.MessageText, []byte(`{"type":"error","status":400,`+reasoningRejection[1:])); err != nil {
					t.Error(err)
				}
			}}
			up := newCodexWSServer(t, ws)
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportWS, 2, true)
			f.useSIWC(t)
			var flow *flowCapture
			if tc.name == "heartbeat" {
				f.cfg.StreamKeepaliveInterval = 10 * time.Millisecond
			} else {
				_, flow = wireObserverHarness(t, f.Proxy)
			}
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(reasoningRequest(true)))
			wires := ws.framesSnapshot()
			require.Len(t, wires, 1)
			require.Equal(t, 200, w.status)
			requireInputErrorFrames(t, w.body.String(), rejectionCode, "upstream rejected request")
			usage, errs := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Len(t, errs, 1)
			require.Equal(t, 400, errs[0].StatusCode)
			require.Empty(t, usage)
			if tc.name == "heartbeat" {
				require.Empty(t, f.attempts.snapshot())
				require.Contains(t, w.body.String(), ": keepalive")
				require.NotContains(t, w.body.String(), "codex.response.metadata")
				requireCommitState(t, errs[0], CommitUpstreamResponded)
			} else {
				require.True(t, reasoningShape([]byte(wires[0]), false))
				require.Equal(t, 65, countType(sseTopLevelTypes(w.body.String()), "codex.response.metadata"))
				requireBoundInputFailure(t, f, flow, w.body.String(), errs[0])
			}
		})
	}
}

func TestResponsesProtocolPreludeWSDisconnect(t *testing.T) {
	for _, code := range []websocket.StatusCode{websocket.StatusInternalError, websocket.StatusMessageTooBig} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			up, ws := newCodexWSCloseUpstream(t, code, protocolMetadataFrame)
			local := newFirstFrameGuardTransport(t, up.URL)
			var posts atomic.Int32
			f := newReplayFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					posts.Add(1)
				}
				return local.RoundTrip(r)
			}))
			f.useSIWC(t)
			w := f.serve(contResponsesReq(reasoningRequest(true)))
			require.Zero(t, posts.Load())
			require.Equal(t, 502, w.Code)
			require.NotContains(t, w.Body.String(), "codex.response.metadata")
			f.replayFailure(t, ws, 0, CommitNotSent)
		})
	}
}

func TestReasoningRecoveryTransports(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name                  string
			dials, creates, posts int32
		}{
			{"sse", 0, 0, 2}, {"guard", 0, 0, 2}, {"siwc-post", 0, 0, 2},
			{"ws-error", 2, 2, 0}, {"ws-failed", 2, 2, 0}, {"426", 1, 0, 2},
			{"ws-binary-error", 1, 1, 0}, {"ws-binary-failed", 1, 1, 0},
			{"1009-post", 2, 2, 2}, {"1009-event", 2, 2, 2},
			{"sse-prelude", 0, 0, 1}, {"converted-prelude", 0, 0, 1},
			{"426-prelude", 1, 0, 1}, {"1009-prelude", 1, 1, 1},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				prefixed := strings.HasSuffix(tc.name, "-prelude")
				var dials, creates, posts atomic.Int32
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						n := posts.Add(1)
						if n > 2 || !reasoningShape(readFakeUpstreamBody(r), n == 2) {
							t.Error("unexpected POST history")
							w.WriteHeader(400)
							return
						}
						if n == 1 && (tc.name == "426" || tc.name == "1009-post" || tc.name == "siwc-post") {
							w.WriteHeader(400)
							_, _ = io.WriteString(w, reasoningHydration)
							return
						}
						w.Header().Set("Content-Type", "text/event-stream")
						raw := sseData("", responsesWSCompletedFrame)
						if n == 1 {
							raw = sseData("error", reasoningHydration)
							if prefixed {
								raw = sseData("", protocolMetadataFrame) + raw
							}
						}
						if _, err := io.WriteString(w, raw); err != nil {
							t.Error(err)
						}
						return
					}
					dials.Add(1)
					if strings.HasPrefix(tc.name, "426") {
						w.WriteHeader(426)
						return
					}
					c, err := websocket.Accept(w, r, nil)
					if err != nil {
						t.Error("upgrade failed")
						return
					}
					defer c.CloseNow()
					typ, msg, err := c.Read(r.Context())
					if err == nil && isPrewarmFrame(msg) {
						if writePrewarmResponse(c, typ) != nil {
							t.Error("prewarm failed")
							return
						}
						typ, msg, err = c.Read(r.Context())
					}
					n := creates.Add(1)
					if err != nil || n > 2 || gjson.GetBytes(msg, "type").Str != "response.create" || !reasoningShape(msg, n == 2) {
						t.Error("unexpected WS create history")
						return
					}
					if strings.HasPrefix(tc.name, "1009-") {
						_ = c.Close(websocket.StatusMessageTooBig, "")
						return
					}
					frame := responsesWSCompletedFrame
					if n == 1 {
						frame = `{"type":"error","status":400,` + reasoningRejection[1:]
						if strings.HasSuffix(tc.name, "-failed") {
							frame = `{"type":"response.failed",` + reasoningHydration[1:]
						}
						if strings.HasPrefix(tc.name, "ws-binary-") {
							typ = websocket.MessageBinary
						}
					}
					if c.Write(r.Context(), typ, []byte(frame)) != nil {
						t.Error("WS response failed")
					}
				}))
				defer up.Close()
				transport := domain.CodexResponsesTransportHTTP
				if tc.dials > 0 {
					transport = domain.CodexResponsesTransportWS
				}
				f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), transport, 1, true)
				if tc.name == "guard" || tc.name == "siwc-post" {
					f.useSIWC(t)
				}
				var fx *rejectWarnFixture
				if tc.name == "426" {
					wsFallbackGate.Delete(wsFallbackKey{1, domain.FormatOpenAIResponses, sdkbridge.WSFallbackUpgrade426})
					fx = fallbackLog(t, f.Proxy, 1, sdkbridge.WSFallbackUpgrade426)
					key := upstreamRejectGateKey{1, domain.FormatOpenAIResponses, rejectionCode}
					upstreamRejectGate.Delete(key)
					t.Cleanup(func() { upstreamRejectGate.Delete(key) })
				}
				lane := rejectionLane{"", "/v1/responses", reasoningRequest(stream)}
				if tc.name == "converted-prelude" {
					lane = reasoningMessages(t, stream) // Mapper drops metadata; HTTP still vetoes correction.
				}
				w := lane.serve(f)
				if fx != nil {
					records := fx.records(t)
					require.Len(t, records, 2)
					require.Equal(t, rejectionCode, records[0]["up_code"])
					require.Equal(t, "upstream rejected request", records[0]["up_message"])
					requireFallbackSampleAt(t, records[1], f.attempts.snapshot()[0].RequestID, "openai-responses", "upgrade_426", "codex-oauth", 1, 1, 1)
				}
				require.Equal(t, tc.dials, dials.Load())
				require.Equal(t, tc.creates, creates.Load())
				require.Equal(t, tc.posts, posts.Load())
				require.False(t, strings.Contains(w.Body.String(), "private-marker"))
				if prefixed || strings.HasPrefix(tc.name, "ws-binary-") {
					require.Equal(t, 400, w.Code)
					require.NotContains(t, w.Body.String(), "codex.response.metadata")
					require.Equal(t, rejectionCode, gjson.GetBytes(w.Body.Bytes(), "error.code").Str)
					f.drain(t, 1, 400)
					return
				}
				require.Equal(t, 200, w.Code)
				row := f.drain(t, 1, 200)
				require.EqualValues(t, 11, row.TotalTokens)
				require.Equal(t, 400, f.attempts.snapshot()[0].StatusCode)
			})
		}
	}
}

func reasoningReply(r *http.Request, status int, raw string) *http.Response {
	return &http.Response{Request: r, StatusCode: status, Header: http.Header{"Content-Type": {"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(raw)), ContentLength: int64(len(raw))}
}

func reasoningMessages(t *testing.T, stream bool) rejectionLane {
	t.Helper()
	// Replay real Messages thinking blocks generated from the prior Responses output.
	const dir = domain.ProtocolConvertMessToResp
	prior, err := protoconv.ConvertResponse([]byte(`{"status":"completed","output":`+reasoningHistory+`}`), dir)
	require.NoError(t, err)
	content := gjson.GetBytes(prior, "content").Raw
	body := fmt.Sprintf(`{"model":"gpt-4o","stream":%t,"max_tokens":16,"messages":[{"role":"assistant","content":%s},{"role":"user","content":"hi"}]}`, stream, content)
	return rejectionLane{dir, "/v1/messages", body}
}

func TestReasoningRecoveryConverted(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			posts := 0
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				posts++
				require.True(t, reasoningShape(readFakeUpstreamBody(r), posts == 2))
				if posts == 1 {
					return reasoningReply(r, 200, sseData("response.failed", reasoningHydration)), nil
				}
				return reasoningReply(r, 200, sseData("", responsesWSCompletedFrame)), nil
			}), domain.CodexResponsesTransportHTTP, 1, true)
			w := reasoningMessages(t, stream).serve(f)
			require.Equal(t, 2, posts)
			require.Equal(t, 200, w.Code)
			require.False(t, strings.Contains(w.Body.String(), "private-marker"))
			require.Equal(t, domain.FormatAnthropic, f.drain(t, 1, 200).Format)
		})
	}
}

func TestReasoningRecoveryMigration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   [3]int
		accounts [3]int64
		static   bool
	}{
		{"migrate then revise", [3]int{503, 400, 200}, [3]int64{1, 2, 2}, false},
		{"revise then migrate", [3]int{400, 503, 200}, [3]int64{1, 1, 2}, false},
		{"ordinary 429 first", [3]int{429, 400, 200}, [3]int64{1, 2, 2}, false},
		{"ordinary 429 second", [3]int{400, 429, 200}, [3]int64{1, 1, 2}, false},
		{"static keeps original", [3]int{400, 503, 200}, [3]int64{1, 1, 2}, true},
		{"new target on B", [3]int{400, 503, 400}, [3]int64{1, 1, 2}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sends := 0
				body := reasoningRequest(true)
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					i := sends
					sends++
					defer r.Body.Close()
					if i >= len(tc.status) {
						t.Error("unexpected fourth dispatch")
						return reasoningReply(r, 400, "{}"), nil
					}
					wire := readFakeUpstreamBody(r)
					if tc.static && i == 2 {
						require.True(t, string(wire) == body && r.Header.Get("Authorization") == "Bearer fixture")
					} else {
						auth := r.Header["authorization"] // SDK uses lowercase wire keys
						require.True(t, len(auth) == 1 && auth[0] == fmt.Sprintf("Bearer test-%d", tc.accounts[i]))
						require.True(t, reasoningShape(wire, i == 2 || i == 1 && tc.status[0] == 400))
					}
					switch tc.status[i] {
					case 400:
						raw := reasoningRejection
						if i == 2 {
							raw = strings.Replace(raw, "rs_private-marker", "rs_keep", 1)
						}
						return reasoningReply(r, 400, raw), nil
					case 429:
						resp := reasoningReply(r, 429, `{"error":{"code":"rate_limit_exceeded"}}`)
						resp.Header.Set("Retry-After", "3")
						return resp, nil
					case 503:
						return reasoningReply(r, 503, `{}`), nil
					default:
						return reasoningReply(r, 200, sseData("", responsesWSCompletedFrame)), nil
					}
				})
				f := newRetryFixture(t, rt, domain.CodexResponsesTransportHTTP, 2, true)
				f.cfg.FailoverAttempts = 4
				if tc.static {
					f.staticSecond(t, rt)
				}
				q, tap := wireObserverHarness(t, f.Proxy)
				start := time.Now()
				w := f.serve(contResponsesReq(body))
				require.Zero(t, time.Since(start))
				require.Equal(t, 3, sends)
				require.Equal(t, tc.status[2], w.Code)
				require.Empty(t, w.Header().Get("Retry-After"))
				failed := 2
				if tc.status[2] == 400 {
					failed++
				}
				row := f.drain(t, failed, tc.status[2])
				require.Equal(t, tc.accounts[2], row.AccountID)
				for i, a := range f.attempts.snapshot() {
					require.Equal(t, tc.status[i], a.StatusCode)
					require.Equal(t, tc.accounts[i], a.AccountID)
					require.EqualValues(t, i+1, a.Ordinal)
				}
				obs, edges := tap.snapshot(), collectFlowRows(q)
				require.Len(t, obs, 3)
				require.Len(t, edges, 3)
				for i, o := range obs {
					require.Equal(t, tc.accounts[i], o.AccountID)
					require.EqualValues(t, i+1, o.Ordinal)
					require.Equal(t, i < 2 && tc.status[i] == 400, o.RevisedInput)
					require.Equal(t, i == 2, edges[i].IsTerminal)
					if i > 0 {
						want := "failover"
						if tc.accounts[i-1] == tc.accounts[i] {
							want = "retry"
						}
						require.Equal(t, want, edges[i].TransitionReason)
						require.Equal(t, &obs[i-1].ID, o.PreviousAttemptID)
					}
				}
				require.Zero(t, q.GlobalInflight())
			})
		})
	}
}

func TestReasoningRecoverySpecialOrders(t *testing.T) {
	for _, first := range []int{400, 429} {
		for _, tc := range []struct{ stream, expire bool }{{}, {true, false}, {true, true}} {
			stream := tc.stream
			t.Run(fmt.Sprintf("first=%d/stream=%t/expiry=%t", first, stream, tc.expire), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var dials, posts int
					var deadlines []time.Time
					rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodGet {
							dials++
							d, _ := r.Context().Deadline()
							deadlines = append(deadlines, d)
							if (dials == 1 && first == 429) || (dials == 2 && first == 400) {
								return retryRefusal(r, "2"), nil
							}
							return reasoningReply(r, 426, ""), nil // actual SDK fallback, not a dispatch
						}
						posts++
						defer r.Body.Close()
						if !reasoningShape(readFakeUpstreamBody(r), posts == 2) {
							t.Error("wrong fallback history")
							return reasoningReply(r, 400, "{}"), nil
						}
						if posts == 1 {
							<-time.After(500 * time.Millisecond)
							return reasoningReply(r, 400, reasoningRejection), nil
						}
						return reasoningReply(r, 200, sseData("", responsesWSCompletedFrame)), nil
					})
					f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 1, false,
						domain.Rule{Name: "render 429", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("429")}},
						domain.Rule{Name: "render 400", Enabled: true, Priority: 2, When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: new(400)}})
					// Different slots avoid sharing 426's per-thread cooldown.
					f.accounts[0].MaxConcurrency = 3
					f.reload(t)
					q, tap := wireObserverHarness(t, f.Proxy)
					body := strings.Replace(reasoningRequest(stream), `"hi"`, `"`+strings.Repeat("a", 4096)+`"`, 1)
					start := time.Now()
					if tc.expire {
						// Consume two seconds finalizing the 400. The other action's
						// deadline cannot be extended by retrying or starting its delay.
						f.cfg.UpstreamStreamTimeout = 4 * time.Second
						f.SetAttemptLogs(retryInterrupt{&f.attempts, func() {
							attempts := f.attempts.snapshot()
							if attempts[len(attempts)-1].StatusCode == 400 {
								<-time.After(2 * time.Second)
							}
						}})
						w := f.serve(contResponsesReq(body))
						require.Equal(t, 2, dials)
						require.Equal(t, 1, posts)
						require.Equal(t, 400+429-first, w.Code)
						row := f.drain(t, 2, w.Code)
						require.EqualValues(t, 2, *row.AttemptOrdinal)
						require.Zero(t, q.GlobalInflight())
						return
					}
					result := make(chan *httptest.ResponseRecorder, 1)
					go func() { result <- f.serve(contResponsesReq(body)) }()
					<-time.After(time.Second) // inside the hinted delay, after the 500ms POST
					synctest.Wait()
					n, size := f.waiting.Depth()
					require.Equal(t, 1, n)
					if first == 400 {
						require.GreaterOrEqual(t, size, 2*len(body)-len(`,"encrypted_content":"omit-me"`))
					}
					ri, ok := f.sched.Runtime(1)
					require.True(t, ok)
					require.Zero(t, ri.Concurrency)
					require.EqualValues(t, 1, f.auth.InFlightUsers()[1])
					require.EqualValues(t, 1, f.auth.gate.store.Load().keys[1].Load())
					w := <-result
					require.Equal(t, 3, dials)
					require.Equal(t, 2, posts)
					require.Equal(t, 200, w.Code)
					require.GreaterOrEqual(t, time.Since(start), 2500*time.Millisecond)
					require.Less(t, time.Since(start), 3500*time.Millisecond)
					require.Equal(t, deadlines[0], deadlines[1])
					require.Equal(t, deadlines[0], deadlines[2])
					f.drain(t, 2, 200)
					obs := tap.snapshot()
					require.Len(t, obs, 3)
					require.EqualValues(t, first, obs[0].HTTPStatus)
					require.EqualValues(t, 400+429-first, obs[1].HTTPStatus)
					require.Equal(t, first == 400, obs[0].RevisedInput)
					require.Equal(t, first == 429, obs[1].RevisedInput)
					require.Zero(t, q.GlobalInflight())
				})
			})
		}
	}
}

func TestReasoningRecoveryVetoes(t *testing.T) {
	target := `{"type":"error","status":400,` + reasoningRejection[1:]
	event := sseData("error", reasoningRejection)
	for _, tc := range []struct {
		name, frames  string
		status, usage int
	}{
		{"code only", sseData("", rejectionErr), 400, 0},
		{"held created", sseData("", t6RespCreated) + event, 400, 0},
		{"heartbeat", ": ping\n\n" + event, 200, 0},
		{"delivered", sseData("", retryDelta) + event, 200, 1},
		{"tool", sseData("", `{"type":"response.output_item.done","item":{"type":"web_search_call","id":"call"}}`) + event, 200, 1},
		{"error usage", sseData("error", `{"usage":{},`+reasoningRejection[1:]), 400, 0},
		{"error delta", sseData("error", `{"delta":"text",`+reasoningRejection[1:]), 400, 0},
		{"failed output text", sseData("response.failed", `{"response":{"output_text":"text",`+reasoningRejection[1:]+`}`), 400, 0},
		{"failed hint", sseData("", `{"type":"response.failed","headers":{"Retry-After":2},`+reasoningRejection[1:]), 400, 0},
		{"error invalid hint", sseData("error", strings.Replace(reasoningRejection, `"code":`, `"headers":{"Retry-After":"bad"},"code":`, 1)), 400, 0},
		{"error output", sseData("response.failed", `{"response":{"output":[{"type":"function_call"}],`+reasoningRejection[1:]+`}`), 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, posts := rejectionSSE(t, tc.frames)
			w := f.serve(contResponsesReq(reasoningRequest(true)))
			require.Equal(t, 1, *posts)
			require.Equal(t, tc.status, w.Code)
			require.False(t, strings.Contains(w.Body.String(), "private-marker"))
			u, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Len(t, u, tc.usage)
			require.Len(t, es, 1)
			require.Equal(t, 400, es[0].StatusCode)
			if tc.name == "tool" {
				require.EqualValues(t, 1, u[0].CallCount)
			}
		})
	}
	for _, stream := range []bool{false, true} {
		for _, lane := range rejectionLanes(stream)[1:] {
			t.Run(fmt.Sprintf("converted/%s/stream=%t", lane.path, stream), func(t *testing.T) {
				// An unrelated field in the source cannot authorize a change to the converted input.
				lane.body = `{"input":` + reasoningHistory + `,` + lane.body[1:]
				f, posts := rejectionSSE(t, event)
				w := lane.serve(f)
				require.Equal(t, 1, *posts)
				require.Equal(t, 400, w.Code)
				require.False(t, strings.Contains(w.Body.String(), "private-marker"))
				f.drain(t, 1, 400)
			})
		}
	}
	t.Run("prior committed heartbeat", func(t *testing.T) {
		posts := 0
		f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			posts++
			_ = r.Body.Close()
			if posts == 1 {
				return reasoningReply(r, 200, ": ping\n\n"), nil
			}
			return reasoningReply(r, 400, reasoningRejection), nil
		}), domain.CodexResponsesTransportHTTP, 2, true)
		w := f.serve(contResponsesReq(reasoningRequest(true)))
		require.Equal(t, 2, posts)
		require.Equal(t, 200, w.Code)
		require.True(t, strings.Contains(w.Body.String(), "event: error") && !strings.Contains(w.Body.String(), "private-marker"))
		f.drain(t, 2, 400)
	})
	for _, mode := range []string{"hard pin", "borrowed handoff"} {
		t.Run(mode, func(t *testing.T) {
			f, posts := rejectionSSE(t, event)
			const format = domain.FormatOpenAIResponses
			start, w := time.Now(), httptest.NewRecorder()
			body := []byte(reasoningRequest(true))
			r := contResponsesReq(string(body))
			ctx, rm, _, ok := f.guardPipeline(w, r, format, "pinned", start, true)
			require.True(t, ok)
			var call upstreamAttempt = f.chatAttempt
			if mode == "borrowed handoff" {
				// A genuine correction under an unrelated wrapper must not be promoted.
				prior, _ := f.hold(t, format)
				owner := &dispatchScope{}
				code, _, handled, err := f.callCodexResponses(ctx, w, r, "prior", 10, start, prior, body, true, responseDelivery{scope: owner})
				owner.write.release()
				prior.Handle.Release()
				require.True(t, !handled && code == 400 && owner.handoff.stream.correction.Available())
				err = &attemptRetryFailure{error: err, correction: owner.handoff.stream.correction}
				call = fatalPipelineAttempt{code: code, err: fmt.Errorf("other: %w", err)}
			}
			sel, plan, attempt, err := f.selectWithPlan(10, format, "gpt-4o", api.AttemptPlanIdentity{RequestID: "pinned", UserID: 1}, scheduler.Execution{})
			require.NoError(t, err)
			st := attemptState{format: format, routeFormat: format, stream: true, caller: f.callers[format], hardContinuation: mode == "hard pin"}
			f.failoverLoopWithPlan(ctx, w, r, format, "pinned", 10, start, "gpt-4o", body, sel, plan, attempt, st, call, f.httpSink, true)
			rm.releaseGate()
			f.inflight.Add(-1)
			require.Equal(t, 1, *posts)
			require.Equal(t, 400, w.Code)
			f.drain(t, 1, 400)
		})
	}
	t.Run("native WS", func(t *testing.T) {
		up, ws := newCodexWSScriptUpstream(t, target)
		f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportWS, 2, true)
		client, done := f.openWS(t, reasoningRequest(true))
		require.True(t, string(readResponsesWSFrame(t, client)) == target)
		readResponsesWSClose(t, client, websocket.StatusNormalClosure)
		waitAdmissionWSDone(t, done)
		frames := ws.framesSnapshot()
		require.Equal(t, 1, ws.upgradesN())
		require.Equal(t, 1, len(frames))
		require.True(t, reasoningShape([]byte(frames[0]), false))
		row := f.drain(t, 0, 400)
		require.True(t, row.ErrorMessage != nil && !strings.Contains(*row.ErrorMessage, "private-marker"))
	})
}

func TestReasoningRecoveryStops(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		status, sends, prices int
	}{
		{"repeat", 400, 2, 2}, {"cap", 400, 1, 1}, {"no match", 400, 1, 1}, {"duplicate", 400, 1, 1},
		{"punitive", 400, 1, 1}, {"transfer", 400, 1, 1}, {"expiry", 400, 1, 1}, {"expiry during price", 400, 1, 2},
		{"revoked", 403, 1, 1}, {"quota", 429, 1, 1}, {"policy", 503, 1, 1}, {"cancel", 499, 1, 1},
		{"shutdown", 503, 1, 1}, {"price", 402, 1, 2}, {"cancel during price", 499, 1, 2},
		{"cancel no-op", 499, 1, 1}, {"shutdown no-op", 503, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				policy := domain.Rule{Name: "render", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: new(400)},
					Then: domain.RuleThen{ResponseCode: new(422), CustomMessage: new("custom rejection")}}
				if tc.name == "punitive" {
					policy.Then.Throttle = &domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeOpen, DurationMs: new(int64(1000))}
				}
				sends := 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					sends++
					_ = r.Body.Close()
					raw := reasoningRejection
					if sends > 1 {
						raw = strings.Replace(raw, "rs_private-marker", "rs_keep", 1) // a second real target must not buy a third POST
					}
					return reasoningReply(r, 400, raw), nil
				}), domain.CodexResponsesTransportHTTP, 2, true, policy)
				q, tap := wireObserverHarness(t, f.Proxy)
				prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricing()}}
				f.bill = &BillingHooks{Resolver: prices, Balances: reloadBalances(t, map[int64]int64{1: 10})}
				body := reasoningRequest(true)
				m := activeKey(1, 1, 10)
				m.UserMaxConc, m.KeyMaxConc = 1, 1
				switch tc.name {
				case "cap":
					f.cfg.FailoverAttempts = 1
				case "no match", "cancel no-op", "shutdown no-op":
					body = strings.Replace(body, "rs_private-marker", "rs_missing", 1)
				case "duplicate":
					body = strings.Replace(body, "rs_keep", "rs_private-marker", 1)
				case "price":
					prices.failFrom = 2
				case "quota":
					f.cfg.BillingCapture = true
					m.HasQuota, m.Quota = true, 10
					f.auth.Upsert("ck-1", m)
				case "expiry during price":
					f.bill.Resolver = retryPriceInterrupt{prices, func() { <-time.After(f.cfg.UpstreamStreamTimeout) }}
				case "cancel during price":
					f.bill.Resolver = retryPriceInterrupt{prices, cancel}
				}
				f.SetAttemptLogs(retryInterrupt{&f.attempts, func() {
					switch tc.name {
					case "transfer":
						moved := *f.accounts[0]
						moved.SupplierUserID = 12
						f.accounts[0] = &moved
						f.reload(t)
					case "revoked":
						m.GroupEntitled = false
						f.auth.Upsert("ck-1", m)
					case "quota":
						f.auth.DeductQuota(1, 10)
					case "policy":
						m.ServiceTierForce = domain.ServiceTierForce{"priority": {"gpt-4o"}}.Compile()
						f.auth.Upsert("ck-1", m)
					case "expiry":
						<-time.After(f.cfg.UpstreamStreamTimeout)
					case "cancel", "cancel no-op":
						cancel()
					case "shutdown", "shutdown no-op":
						f.StopAdmission()
					}
				}})
				w := f.serve(contResponsesReq(body).WithContext(ctx))
				require.Equal(t, tc.sends, sends)
				row := f.drain(t, sends, tc.status)
				require.Equal(t, tc.prices, prices.call) // prechecks only: no billable delivery
				if tc.status == 400 {
					require.Equal(t, 422, w.Code)
					require.True(t, strings.Contains(w.Body.String(), "custom rejection"))
					require.EqualValues(t, sends, *row.AttemptOrdinal)
					require.EqualValues(t, 1, row.AccountID)
				} else {
					require.Nil(t, row.AttemptOrdinal)
					if tc.status == 499 {
						require.Zero(t, w.Body.Len())
					} else {
						require.Equal(t, tc.status, w.Code)
					}
				}
				require.False(t, strings.Contains(w.Body.String(), "private-marker"))
				edges := collectFlowRows(q)
				require.Len(t, edges, sends)
				require.Len(t, tap.snapshot(), sends)
				for i, a := range f.attempts.snapshot() {
					require.EqualValues(t, 1, a.AccountID)
					require.EqualValues(t, i+1, a.Ordinal)
					require.Equal(t, 400, a.StatusCode)
					require.Equal(t, i == sends-1, edges[i].IsTerminal)
					require.True(t, a.ErrorMessage != nil && !strings.Contains(*a.ErrorMessage, "private-marker"))
				}
				require.Zero(t, q.GlobalInflight())
				require.Zero(t, rejectedOf(NewDispatchObserverStats(f.Proxy)))
				require.Equal(t, tc.name == "punitive", f.sched.RuleEventsSubmitted() == 1)
				f.sched.FlushRules()
				require.Equal(t, tc.name == "punitive", f.health.throttleCount() == 1)
			})
		})
	}
}
