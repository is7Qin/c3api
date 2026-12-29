// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/sserelay"
)

const progressFrame = `{"type":"response.in_progress","response":{"id":"resp_t6","status":"in_progress"}}`

func progressWire(frames ...string) string {
	var wire strings.Builder
	for _, frame := range frames {
		wire.WriteString("event:" + gjson.Get(frame, "type").Str + "\ndata:" + frame + "\n\n")
	}
	return wire.String()
}

func paddedProgress(frame string, length int) string {
	prefix := frame[:len(frame)-1] + `,"padding":"`
	return prefix + strings.Repeat("x", length-len(prefix)-2) + `"}`
}

func progressTail(tail string, heartbeat bool) string {
	if !heartbeat {
		return tail
	}
	var got strings.Builder
	for line := range strings.Lines(tail) {
		if line != ": keepalive\n" {
			got.WriteString(line)
		}
	}
	return got.String()
}

func TestResponsesProgressWireTail(t *testing.T) {
	const done, ping = "data: [DONE]\n\n", ": keepalive\n"
	require.Equal(t, done, progressTail(ping+done+ping, true))
	require.Equal(t, done+ping, progressTail(done+ping, false))
	const other = done + done + "extra: keepalive\n: keepalive"
	require.Equal(t, other, progressTail(other, true))
}

// Every acknowledgement comes from the HTTP client's blank-line read, not a
// header, data line, timer, proxy callback or server-side successful Flush.
func TestResponsesProgressWire(t *testing.T) {
	const part = `{"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}`
	const item = `{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`
	for _, tc := range []struct {
		name    string
		opening []string
	}{
		{"pair", []string{t6RespCreated, progressFrame}},
		{"metadata", []string{protocolMetadataFrame, t6RespCreated, progressFrame}},
		{"timing", []string{protocolTimingFrame, t6RespCreated, progressFrame}},
		{"heartbeat", []string{protocolMetadataFrame, protocolTimingFrame, t6RespCreated, progressFrame}},
		{"decoded", []string{t6RespCreated, `{"type":"response.in_progress","response_id":"resp_\u00746","response":{"id":"resp_t6","usage":null,"error":null,"output":[]}}`}},
		{"observed_shape", []string{paddedProgress(protocolMetadataFrame, 1002), paddedProgress(t6RespCreated, 1314), paddedProgress(progressFrame, 1318)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groups := [][]string{tc.opening, {boundaryAdded}, {part}, {t6RespDelta}, {t6RespDone}}
			if tc.name == "observed_shape" {
				groups = [][]string{tc.opening, {boundaryAdded}, {item}, {part, t6RespDelta, t6RespDone}}
			}
			heartbeat := tc.name == "heartbeat"
			ack := make(chan struct{}, len(groups)+1)
			finished := make(chan string, 1)
			ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
				var stalled string
				defer func() { finished <- stalled }()
				wait := func(event string) {
					if stalled != "" {
						return
					}
					select {
					case <-ack:
					case <-time.After(3 * time.Second):
						stalled = event // release the script, but never pass the test
					}
				}
				if heartbeat {
					wait("keepalive")
				}
				for i, group := range groups {
					for _, frame := range group {
						if err := c.Write(t.Context(), websocket.MessageText, []byte(frame)); err != nil {
							t.Error(err)
							return
						}
					}
					if i+1 < len(groups) {
						wait(gjson.Get(group[len(group)-1], "type").Str)
					}
				}
			}}
			up := newCodexWSServer(t, ws)
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), "ws", 2, true)
			f.useSIWC(t)
			if heartbeat {
				f.cfg.StreamKeepaliveInterval = 20 * time.Millisecond
			}
			srv := httptest.NewServer(AIRouter(f.Proxy))
			defer srv.Close()
			resp := postResponsesWithHeaders(t, srv, retryRequest, nil)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, "ws", resp.Header.Get(headerUpstreamTransport))
			reader := bufio.NewReader(resp.Body)
			if heartbeat {
				line, err := reader.ReadString('\n')
				require.NoError(t, err)
				require.Equal(t, ": keepalive\n", line)
				ack <- struct{}{}
			}
			var got, want strings.Builder
			for i, group := range groups {
				want.WriteString(progressWire(group...))
				for range group {
					for {
						line, err := reader.ReadString('\n')
						require.NoError(t, err)
						if heartbeat && line == ": keepalive\n" {
							continue
						}
						got.WriteString(line)
						if line == "\n" {
							break
						}
					}
				}
				require.Equal(t, want.String(), got.String())
				if i+1 < len(groups) {
					ack <- struct{}{}
				}
			}
			tail, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.Equal(t, want.String()+"data: [DONE]\n\n", got.String()+progressTail(string(tail), heartbeat))
			require.Empty(t, <-finished, "upstream waited for complete SSE acknowledgement")
			require.Len(t, ws.framesSnapshot(), 1)
			require.NotNil(t, f.drain(t, 0, 200).TTFTMS)
		})
	}
}

const (
	progress503    = `{"type":"error","status":503,"error":{"type":"server_error","code":"unavailable","message":"synthetic"}}`
	progressPE     = `{"type":"response.metadata","error":{"type":"server_error","message":"no status"}}`
	progressUnsafe = `{"type":"error","error":{"code":"insufficient_quota","code":"invalid_prompt","message":"private-marker"}}`
)

// Distinct credentials identify the physical account even if a broken retry
// accidentally records the previous selection again. Only the first create fails.
func progressDispatch(t *testing.T, frames []string, rules ...domain.Rule) (*retryFixture, *codexWSUpstream) {
	t.Helper()
	ws := &codexWSUpstream{last: 200}
	ws.onCreate = func(c *websocket.Conn) {
		script := frames
		if len(ws.framesSnapshot()) > 1 {
			script = []string{responsesWSCompletedFrame}
		}
		for _, frame := range script {
			if err := c.Write(t.Context(), websocket.MessageText, []byte(frame)); err != nil {
				t.Error(err)
				return
			}
		}
		_ = c.Close(websocket.StatusInternalError, "private-marker")
	}
	up := newCodexWSServer(t, ws)
	f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), "ws", 2, true, rules...)
	for _, a := range f.accounts {
		a.Template.CredentialType = credential.TypeSIWC
		a.Ext = siwcGuardExt(a.ID, fmt.Sprint("fixture-", a.ID), "rt")
	}
	f.reload(t)
	pinWSRoute(f.Proxy, 1, 2)
	return f, ws
}

func requireProgressError(t *testing.T, wire, prefix, message string) {
	t.Helper()
	before, _, ok := strings.Cut(wire, "event: error\n")
	require.True(t, ok)
	require.Equal(t, prefix, before)
	requireResponsesFailure(t, wire, message)
	require.NotContains(t, wire, "[DONE]")
	require.NotContains(t, wire, "private-marker")
	require.NotContains(t, wire, "subscription_sharing_")
	frames := sseFrames(t, wire)
	last := frames[len(frames)-1]
	require.Equal(t, `""`, last.Get("response.id").Raw)
	require.Equal(t, "0", last.Get("sequence_number").Raw)
	require.Equal(t, "[]", last.Get("response.output").Raw)
	require.True(t, strings.HasSuffix(wire, sseData("error", frames[len(frames)-2].Raw)+sseData("response.failed", last.Raw)))
}

func TestResponsesProgressFailures(t *testing.T) {
	t.Run("previous_heartbeat_and_egress", func(t *testing.T) {
		up, ws := newCodexWSScriptUpstream(t, t6RespCreated, progressFrame, progress503)
		local := newFirstFrameGuardTransport(t, up.URL)
		tr := &retryLineTransport{post: func(r *http.Request) *http.Response {
			if r.Method == http.MethodPost {
				defer r.Body.Close()
				return reasoningReply(r, 200, preDeliveryPreludeScript)
			}
			resp, err := local.RoundTrip(r)
			require.NoError(t, err)
			return resp
		}}
		f := newRetryFixture(t, tr, "ws", 3, true) // no quality recorder; a third line is available
		first := *f.accounts[0].Template
		first.ID, first.CodexResponsesTransport = 2, "http"
		f.accounts[0].TemplateID, f.accounts[0].Template = first.ID, &first
		for i, a := range f.accounts {
			bindEgressLines(a, []*domain.Proxy{{ID: int64(i + 7), Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 7007 + i, Enabled: true}})
		}
		f.useSIWC(t)
		pinWSRoute(f.Proxy, 1, 2, 3)
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, []string{"7007", "7008"}, tr.ports)
		require.Len(t, ws.framesSnapshot(), 1)
		require.Equal(t, 200, w.Code)
		require.Equal(t, "http", w.Result().Header.Get(headerUpstreamTransport))
		requireProgressError(t, w.Body.String(), ": keepalive\n"+progressWire(t6RespCreated, progressFrame), "Upstream request failed")
		row := f.drain(t, 2, 503)
		require.EqualValues(t, 2, row.AccountID)
		requireCommitState(t, row, CommitUpstreamResponded)
		a := f.attempts.snapshot()
		require.EqualValues(t, 1, a[0].AccountID)
		require.EqualValues(t, 2, a[1].AccountID)
		f.sched.FlushRules()
		events := f.health.throttles()
		require.Len(t, events, 1)
		require.EqualValues(t, 2, events[0].accountID)
	})
	for _, tc := range []struct{ name, value string }{{"object", `{"private-marker":1}`}, {"array", `["private-marker"]`}} {
		t.Run("non_string_message/"+tc.name, func(t *testing.T) {
			failure := `{"type":"error","message":"private-marker","error":{"code":"invalid_prompt","message":` + tc.value + `}}`
			f, ws := progressDispatch(t, []string{t6RespCreated, progressFrame, failure})
			w := f.serve(contResponsesReq(retryRequest))
			require.Len(t, ws.framesSnapshot(), 1)
			require.Equal(t, 200, w.Code)
			requireProgressError(t, w.Body.String(), progressWire(t6RespCreated, progressFrame), "")
			requireInputErrorFrames(t, w.Body.String(), "invalid_prompt", "")
			require.Nil(t, f.drain(t, 1, 400).CommitState)
		})
	}
	t.Run("pending_limit", func(t *testing.T) {
		deferred := paddedProgress(`{"type":"response.metadata","usage":{"private-marker":1}}`, 256<<10)
		f, ws := progressDispatch(t, []string{t6RespCreated, progressFrame, boundaryAdded, deferred})
		q, tap := wireObserverHarness(t, f.Proxy)
		w := f.serve(contResponsesReq(retryRequest))
		require.Len(t, ws.framesSnapshot(), 1)
		require.Equal(t, 200, w.Code)
		requireProgressError(t, w.Body.String(), progressWire(t6RespCreated, progressFrame, boundaryAdded), "Upstream request failed")
		row := f.drain(t, 1, 0)
		requireCommitState(t, row, CommitUpstreamResponded)
		require.Contains(t, *row.ErrorMessage, "prelude")
		requireAttemptRow(t, f.attempts.snapshot(), domain.ErrNetwork, 1)
		require.Len(t, tap.snapshot(), 1)
		require.False(t, tap.snapshot()[0].IsCountedForQuality())
		require.Zero(t, q.GlobalInflight())
		require.Zero(t, f.sched.RuleEventsSubmitted())
	})
	target := `{"type":"error","status":400,` + reasoningRejection[1:]
	const rejected = "upstream rejected request"
	const unavailable = "Upstream request failed"
	for _, tc := range []struct {
		name, failure, public string
		status                int
		kind                  domain.ErrorType
		cooldown              time.Duration
	}{
		{"input", inputReject, "input too long", 400, domain.Err4xx, 0},
		{"sdk_400", inputStatusReject, "input too long", 400, domain.Err4xx, 0},
		{"target", target, rejected, 400, domain.Err4xx, 0},
		{"failed", rejectionFailed, rejected, 400, domain.Err4xx, 0},
		{"rate", wsRoundLimit, "rate limited", 429, domain.Err429, 30 * time.Second},
		{"custom", wsRoundLimit, "rule-message", 429, domain.Err429, 0},
		{"quota", codexWSQuotaNoStatusFrame, domain.ResponsesQuotaMessage, 429, domain.Err429, 0},
		{"unsafe", progressUnsafe, unavailable, 0, domain.ErrNetwork, 5 * time.Second},
		{"503", progress503, unavailable, 503, domain.Err5xx, 10 * time.Minute},
		{"1011", "", unavailable, 0, domain.Err5xx, 10 * time.Minute},
		{"payload", progressPE, unavailable, 0, domain.ErrNetwork, 5 * time.Second},
		{"overload", strings.Replace(progressPE, "no status", "overload", 1), unavailable, 0, domain.ErrNetwork, 0},
		{"fatal0", codexWSIneligibleFrame, unavailable, 0, domain.ErrNetwork, 0},
		{"fatal403", codexWSIneligible403Frame, rejected, 403, domain.Err4xx, 0},
	} {
		for _, phase := range []string{"pair", "added", "before", "business"} {
			t.Run(phase+"/"+tc.name, func(t *testing.T) {
				frames := []string{protocolMetadataFrame, t6RespCreated, progressFrame}
				switch phase {
				case "added":
					frames = append(frames, boundaryAdded)
				case "before":
					frames = frames[:1]
				case "business":
					frames = append(frames, boundaryAdded, t6RespDelta)
				}
				visible := progressWire(frames...)
				if tc.failure != "" {
					frames = append(frames, tc.failure)
				}
				var rules []domain.Rule
				if tc.name == "custom" {
					rules = []domain.Rule{{Name: "custom", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("429"), ErrorMessageContains: new("slow down")}, Then: domain.RuleThen{ResponseCode: new(418), CustomMessage: new("rule-message")}}}
				}
				f, ws := progressDispatch(t, frames, rules...)
				q, tap := wireObserverHarness(t, f.Proxy)
				resp, wire := postPreDelivery(t, f.Proxy, reasoningRequest(true))
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				f.sched.FlushRules()
				var accounts []int64
				creates := ws.framesSnapshot()
				require.Equal(t, len(creates), ws.upgradesN())
				for i, body := range creates {
					require.Equal(t, "response.create", gjson.Get(body, "type").Str)
					require.True(t, reasoningShape([]byte(body), i == 1 && tc.name == "target"))
					accounts = append(accounts, map[string]int64{"Bearer fixture-1": 1, "Bearer fixture-2": 2}[ws.header(i).Get("Authorization")])
				}
				want := []int64{1}
				if phase == "before" {
					switch tc.name {
					case "input", "sdk_400", "failed", "unsafe", "1011": // not eligible to retry
					case "target":
						want = append(want, 1) // revised input
					default:
						want = append(want, 2)
					}
				}
				require.Equal(t, want, accounts, "physical creates")
				require.Empty(t, resp.Header.Values("Retry-After"))
				require.Zero(t, q.GlobalInflight())
				require.Zero(t, f.observationRejected.Load())
				obs, attempts, flow := tap.snapshot(), f.attempts.snapshot(), collectFlowRows(q)
				require.Len(t, obs, len(want))
				require.Len(t, flow, len(want))
				require.EqualValues(t, len(want), snapshotQualityAttempts(q))
				for i, account := range want {
					require.NoError(t, obs[i].Validate())
					require.Equal(t, account, obs[i].AccountID)
					require.EqualValues(t, i+1, obs[i].Ordinal)
					require.Equal(t, account, flow[i].AccountID)
					require.Equal(t, i == len(want)-1, flow[i].IsTerminal)
					require.Equal(t, i == 0 && tc.name == "target" && phase == "before", obs[i].RevisedInput)
				}
				require.True(t, obs[0].IsFailed())
				if phase == "business" {
					require.Zero(t, obs[0].HTTPStatus) // existing caller-local failure encoding
					message := tc.public
					switch tc.name {
					case "rate", "custom":
						message = "slow down"
					case "unsafe", "fatal0":
						message = rejected
					case "503":
						message = "synthetic"
					case "1011":
						message = "上游在终态前结束（ws close 1011；已交付内容）"
					case "payload":
						message = "no status"
					case "overload":
						message = "overload"
					}
					require.Equal(t, 200, resp.StatusCode)
					requireProgressError(t, wire, visible, message)
					require.Empty(t, attempts)
					require.True(t, obs[0].BusinessFrameSent)
					require.Len(t, us, 1)
					require.Len(t, es, 1)
					require.Equal(t, us[0].RequestID, es[0].RequestID)
					require.Equal(t, tc.status, es[0].StatusCode)
					requireCommitState(t, es[0], CommitSentAmbiguous)
					return
				}
				require.EqualValues(t, tc.status, obs[0].HTTPStatus)
				require.Len(t, attempts, 1)
				a := attempts[0]
				require.EqualValues(t, 1, a.AccountID)
				require.EqualValues(t, 1, a.Ordinal)
				require.Equal(t, tc.status, a.StatusCode)
				require.Equal(t, string(tc.kind), a.ErrorType)
				require.False(t, obs[0].BusinessFrameSent)
				if tc.status == 0 {
					requireAttemptRow(t, attempts, tc.kind, 1)
					require.Equal(t, "network", flow[0].Outcome)
				} else {
					require.Equal(t, new("upstream_responded"), a.CommitState)
					require.Equal(t, string(tc.kind), flow[0].Outcome)
				}
				if phase == "before" {
					require.NotContains(t, wire, "codex.response.metadata")
					require.NotContains(t, wire, "private-marker")
					if len(want) == 1 {
						require.Empty(t, us)
						require.Len(t, es, 1)
						if tc.status == 0 {
							require.Equal(t, 502, resp.StatusCode)
							requireCommitState(t, es[0], CommitNotSent)
							return
						}
						require.Nil(t, es[0].CommitState)
						if tc.name == "failed" {
							require.Equal(t, 400, resp.StatusCode)
							require.Equal(t, rejectionCode, gjson.Get(wire, "error.code").Str)
						} else {
							requireInputErrorHTTP(t, resp, wire)
						}
						return
					}
					require.Equal(t, 200, resp.StatusCode)
					require.Len(t, us, 1)
					if strings.HasPrefix(tc.name, "fatal") {
						require.Len(t, es, 1) // account audit only
						require.Equal(t, 1, recorderCalls(&f.failures))
						require.Equal(t, tc.status, es[0].StatusCode)
					} else {
						require.Empty(t, es)
					}
					require.Equal(t, want[1], us[0].AccountID)
					require.Equal(t, ResultSuccess, obs[1].Result)
					require.Equal(t, progressWire(responsesWSCompletedFrame)+"data: [DONE]\n\n", wire)
					return
				}
				require.Equal(t, 200, resp.StatusCode)
				requireProgressError(t, wire, visible, tc.public)
				if tc.status == 400 {
					code := "context_length_exceeded"
					if tc.name == "target" || tc.name == "failed" {
						code = rejectionCode
					}
					requireInputErrorFrames(t, wire, code, tc.public)
				}
				require.NotNil(t, obs[0].Timing.TTFTMS)
				for _, entries := range q.Snapshot().Quality {
					for _, m := range entries {
						require.Zero(t, m.TTFTCount())
					}
				}
				require.Empty(t, us)
				fatal := strings.HasPrefix(tc.name, "fatal")
				require.Equal(t, fatal, obs[0].AccountFatal)
				calls, id, _ := f.failures.snapshot()
				if fatal {
					require.Equal(t, 1, calls)
					require.EqualValues(t, 1, id)
					require.Len(t, es, 2)
					if tc.status == 0 {
						requireCommitState(t, es[0], CommitNotSent)
					} else {
						requireCommitState(t, es[0], CommitUpstreamResponded)
					}
				} else {
					require.Zero(t, calls)
					require.Len(t, es, 1)
				}
				for _, e := range es {
					require.Equal(t, tc.status, e.StatusCode)
					require.Equal(t, tc.kind, e.ErrorType)
					require.Equal(t, a.RequestID, e.RequestID)
					require.Equal(t, a.AccountID, e.AccountID)
					require.Nil(t, e.TTFTMS)
					require.Zero(t, e.Cost)
					require.Zero(t, e.TotalTokens)
				}
				if tc.status == 400 {
					require.Nil(t, es[0].CommitState)
				} else {
					requireCommitState(t, es[len(es)-1], CommitUpstreamResponded)
				}
				events := f.health.throttles()
				if tc.cooldown == 0 {
					require.Empty(t, events)
				} else {
					require.Len(t, events, 1)
					require.Equal(t, a.AccountID, events[0].accountID)
					require.Equal(t, string(tc.kind), events[0].kind.String())
					if tc.status == 429 {
						require.True(t, events[0].action.UseReset)
					} else {
						require.Equal(t, new(tc.cooldown.Milliseconds()), events[0].action.DurationMs)
					}
				}
				if fatal || tc.name == "quota" {
					require.Zero(t, f.sched.RuleEventsSubmitted())
				}
			})
		}
	}
}

func TestResponsesProgressScope(t *testing.T) {
	// A later, perfectly valid pair cannot repair a missed opening. The 400
	// makes even a single premature byte distinguishable from normal release.
	for _, tc := range []struct {
		name   string
		prefix []string
	}{
		{"created_only", []string{t6RespCreated}},
		{"progress_only", []string{progressFrame}},
		{"reversed", []string{progressFrame, t6RespCreated}},
		{"duplicate", []string{t6RespCreated, t6RespCreated, progressFrame}},
		{"interposed", []string{t6RespCreated, protocolTimingFrame, progressFrame}},
		{"non_prefix", []string{`{"type":"response.metadata"}`}},
		{"identified_prefix", []string{`{"type":"codex.response.metadata","response_id":"resp_t6"}`}},
		{"early_done", []string{`[DONE]`}},
		{"unnamed", []string{`{"response_id":"resp_t6"}`}},
		{"escaped_selector", []string{`{"ty\u0070e":"response.created","response_id":"resp_t6"}`, progressFrame}},
		{"missing_id", []string{t6RespCreated, `{"type":"response.in_progress"}`}},
		{"blank", []string{`{"type":"response.created","response_id":" "}`, progressFrame}},
		{"different", []string{t6RespCreated, convCodexRespInProgress}},
		{"conflict", []string{t6RespCreated, `{"type":"response.in_progress","response_id":"resp_t6","response":{"id":"other"}}`}},
		{"escaped_duplicate", []string{t6RespCreated, `{"type":"response.in_progress","response":{"id":"resp_t6","\u0069d":"resp_t6"}}`}},
		{"duplicate_type", []string{t6RespCreated, `{"type":"response.in_progress","type":"response.in_progress","response_id":"resp_t6"}`}},
		{"queued", []string{t6RespCreated, `{"type":"response.in_progress","status":"queued","response_id":"resp_t6"}`}},
		{"null_error", []string{t6RespCreated, `{"type":"response.in_progress","error":null,"response_id":"resp_t6"}`}},
		{"nested_error", []string{t6RespCreated, `{"type":"response.in_progress","response":{"id":"resp_t6","error":{"code":"private"}}}`}},
		{"work", []string{t6RespCreated, `{"type":"response.in_progress","response":{"id":"resp_t6","output":[{}]}}`}},
		{"usage", []string{t6RespCreated, `{"type":"response.in_progress","response_id":"resp_t6","us\u0061ge":{}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := tc.prefix
			if !strings.HasSuffix(tc.name, "_only") {
				frames = append(frames, t6RespCreated, progressFrame)
			}
			up, ws := newCodexWSScriptUpstream(t, append(frames, inputStatusReject)...)
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), "ws", 2, true)
			f.useSIWC(t)
			w := f.serve(contResponsesReq(retryRequest))
			require.Len(t, ws.framesSnapshot(), 1)
			requireInputErrorHTTP(t, w.Result(), w.Body.String())
			f.drain(t, 1, 400)
		})
	}
	for _, tc := range []struct {
		name   string
		frames []string
	}{
		{"unknown_is_business", []string{`{"type":"future.progress"}`}},
		{"pending_then_business", []string{t6RespCreated, progressFrame, `{"type":"response.metadata","response_id":"other"}`, boundaryAdded, retryDelta}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, ws := newCodexWSScriptUpstream(t, append(tc.frames, inputStatusReject)...)
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), "ws", 2, true)
			f.useSIWC(t)
			w := f.serve(contResponsesReq(retryRequest))
			require.Len(t, ws.framesSnapshot(), 1)
			require.Equal(t, 200, w.Code)
			require.True(t, strings.HasPrefix(w.Body.String(), progressWire(tc.frames...)+"event: error\n"))
			requireInputErrorFrames(t, w.Body.String(), "context_length_exceeded", "input too long")
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Len(t, us, 1)
			require.Len(t, es, 1)
			requireCommitState(t, es[0], CommitSentAmbiguous)
			f.requireReleased(t)
		})
	}
	for _, mode := range []string{"http", "426", "siwc_426", "1009", "oversize", "static", "bps"} {
		t.Run(mode, func(t *testing.T) {
			up, ws := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
			local := newFirstFrameGuardTransport(t, up.URL)
			transport := domain.CodexResponsesTransportHTTP
			body := retryRequest
			if strings.HasSuffix(mode, "426") || mode == "1009" || mode == "oversize" {
				transport = domain.CodexResponsesTransportWS
			}
			if mode == "oversize" {
				body = strings.Replace(body, "fixture", strings.Repeat("x", 9000), 1)
			}
			calls, posts := 0, 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					posts++
					defer r.Body.Close()
					return reasoningReply(r, 200, progressWire(t6RespCreated, progressFrame, inputStatusReject)), nil
				}
				calls++
				if strings.HasSuffix(mode, "426") {
					return &http.Response{Request: r, StatusCode: 426, Header: http.Header{}, Body: http.NoBody}, nil
				}
				resp, err := local.RoundTrip(r)
				if err == nil && mode == "oversize" {
					resp.Header.Set("x-codex-websocket-max-message-bytes", "8192")
				}
				return resp, err
			})
			f := newRetryFixture(t, rt, transport, 2, true)
			switch mode {
			case "426": // only the backend profile retries the failed handshake as a POST
			case "static":
				f.staticSecond(t, rt)
				pinWSRoute(f.Proxy, 2)
			case "bps":
				account := "upstream-bps"
				_, f.accounts[1] = preDeliveryBPSAccount(2, &domain.AccountExt{AccountID: 2, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON), CodexAccountID: &account, CodexOAuthToken: new(preDeliveryBPSJWT(account)), CodexOAuthRefreshToken: new("rt-bps")})
				f.reload(t)
				_, rdb := newTestGateRedis(t)
				f.bps = sdkbridge.NewBPSWithTable(rdb, f.bpsTable, nil)
				t.Cleanup(func() { require.NoError(t, f.bps.Close()) })
				pinWSRoute(f.Proxy, 2)
			default:
				f.useSIWC(t)
			}
			before := sdkbridge.WSFallbackStatsSnapshot()
			w := f.serve(contResponsesReq(body))
			if mode == "siwc_426" {
				require.Equal(t, 1, calls)
				require.Zero(t, posts)
				require.Equal(t, before, sdkbridge.WSFallbackStatsSnapshot())
				require.Equal(t, 502, w.Code)
				f.drain(t, 1, 426)
				return
			}
			require.Equal(t, 1, posts)
			wantCalls, wantCreates := 0, 0
			switch mode {
			case "1009":
				before.Peer1009++
				wantCalls, wantCreates = 1, 1
			case "426":
				before.Upgrade426++
				wantCalls = 1
			case "oversize":
				before.LocalOversize++
				wantCalls = 1
			}
			require.Equal(t, before, sdkbridge.WSFallbackStatsSnapshot())
			require.Equal(t, wantCalls, calls)
			require.Len(t, ws.framesSnapshot(), wantCreates)
			if mode == "bps" { // BPS reports the refusal as a statusless read failure.
				require.Equal(t, 502, w.Code)
				require.NotContains(t, w.Body.String(), "resp_t6")
				row := f.drain(t, 1, 0)
				require.EqualValues(t, 2, row.AccountID)
				require.Equal(t, new("input too long"), row.ErrorMessage)
				return
			}
			requireInputErrorHTTP(t, w.Result(), w.Body.String())
			row := f.drain(t, 1, 400)
			if mode == "static" {
				require.EqualValues(t, 2, row.AccountID)
			}
		})
	}
	for _, mode := range []string{"oauth", "pat", "independent", "converted", "aggregate", "drop", "nil"} {
		t.Run(mode, func(t *testing.T) {
			frames := []string{t6RespCreated, progressFrame, inputStatusReject}
			if mode == "drop" || mode == "nil" {
				frames = append([]string{protocolMetadataFrame}, frames...)
			}
			if mode == "converted" || mode == "aggregate" {
				frames = []string{t6RespCreated, progressFrame, t6RespDelta, t6RespDone}
			}
			up, ws := newCodexWSScriptUpstream(t, frames...)
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), "ws", 1, true)
			if mode == "pat" {
				f.accounts[0].Template.CredentialType = credential.TypeCodexPAT
				f.accounts[0].Ext = codexPATExt(1, "fixture")
				f.reload(t)
			} else if mode != "oauth" {
				f.useSIWC(t)
			}
			switch mode {
			case "independent", "drop", "nil":
				sel, _ := f.hold(t, domain.FormatOpenAIResponses)
				r, w := contResponsesReq(retryRequest), httptest.NewRecorder()
				cred := sel.Handle.Credential()
				var delivery responseDelivery
				plan := codexDirectStreamPlan()
				mapped := 0
				if mode != "independent" {
					delivery.scope = &dispatchScope{}
					defer delivery.scope.write.release()
					plan.mapper = func(ev sserelay.Event) ([]byte, bool) {
						mapped++
						if mapped == 1 {
							if mode == "drop" {
								return ev.Raw, true
							}
							return nil, false
						}
						return ev.Raw, false
					}
				}
				status, _, handled, _ := f.streamCodexResponsesCore(r.Context(), w, r, "owner", 10, time.Now(), sel, "gpt-4o", &cred, []byte(retryRequest), plan, delivery)
				require.False(t, handled)
				require.Equal(t, 400, status)
				require.Empty(t, w.Body.String())
				if mode != "independent" {
					require.Equal(t, 3, mapped)
				}
			case "converted":
				w := rejectionLanes(true)[1].serve(f)
				require.Equal(t, 200, w.Code)
				require.NotContains(t, w.Body.String(), "response.created")
				require.Contains(t, w.Body.String(), `"finish_reason":"stop"`)
				f.drain(t, 0, 200)
			case "aggregate":
				w := f.serve(contResponsesReq(replayAggregate))
				require.Equal(t, 200, w.Code)
				require.Equal(t, "completed", gjson.Get(w.Body.String(), "status").Str)
				require.NotContains(t, w.Body.String(), "event:")
				f.drain(t, 0, 200)
			default:
				w := f.serve(contResponsesReq(retryRequest))
				requireInputErrorHTTP(t, w.Result(), w.Body.String())
				f.drain(t, 1, 400)
			}
			require.Len(t, ws.framesSnapshot(), 1)
		})
	}
	t.Run("native_ws", func(t *testing.T) {
		s := startWSRounds(t, credential.TypeSIWC)
		s.reply(t, t6RespCreated) // no need to wait for progress
		s.reply(t, progressFrame)
		s.reply(t, t6RespDone)
		us, es := s.finish(t, ResultSuccess)
		require.Len(t, us, 1)
		require.Empty(t, es)
	})
	for _, limit := range []int{64, 65, 4096, 256 << 10, (256 << 10) + 1} {
		t.Run(fmt.Sprint("pair_end_", limit), func(t *testing.T) {
			var frames []string
			if limit < 100 {
				for range limit - 2 {
					frames = append(frames, protocolMetadataFrame)
				}
			} else {
				padSize := limit - len(progressWire(protocolMetadataFrame, t6RespCreated, progressFrame)) + len(protocolMetadataFrame)
				frames = append(frames, paddedProgress(protocolMetadataFrame, padSize))
			}
			frames = append(frames, t6RespCreated, progressFrame)
			visible := progressWire(frames...)
			if limit >= 4096 {
				require.Len(t, visible, limit)
			}
			// A safe overflow publishes without a bound ID. Only a true pair
			// can withhold the following mismatched metadata from the client.
			const mismatch = `{"type":"response.metadata","response_id":"other"}`
			if limit == 65 || limit > 256<<10 {
				visible += progressWire(mismatch)
			}
			up, ws := newCodexWSScriptUpstream(t, append(frames, mismatch, inputStatusReject)...)
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), "ws", 2, true)
			f.useSIWC(t)
			w := f.serve(contResponsesReq(retryRequest))
			require.Len(t, ws.framesSnapshot(), 1)
			require.Equal(t, 200, w.Code)
			require.True(t, strings.HasPrefix(w.Body.String(), visible+"event: error\n"))
			requireInputErrorFrames(t, w.Body.String(), "context_length_exceeded", "input too long")
			f.drain(t, 1, 400)
		})
	}
}
