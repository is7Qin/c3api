// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/usage"
)

const (
	siwcEncryptedAgent = `{"type":"agent_message","encrypted_content":"private"}`
	siwcBadChoice      = `"tools":[{"type":"mcp"}],"tool_choice":"required"`
	siwcAgentChoice    = `"input":[` + siwcEncryptedAgent + `],` + siwcBadChoice
	siwcBadSearch      = `"input":[{"type":"tool_search_output","execution":"client","call_id":"c1","tools":[]}]`
	siwcStale          = `"previous_response_id":"private-id","input":[]`
	siwcUnsupported    = `{"type":"invalid_request_error","code":"unsupported_request","message":"Unsupported request content or tool choice."}`
	siwcNotFound       = `{"type":"invalid_request_error","code":"previous_response_not_found","message":"Previous response was not found."}`
)

func TestSIWCRejectBeforeDispatch(t *testing.T) {
	for _, tc := range []struct{ name, body, want, diagnostic string }{
		{"agent_and_choice", siwcAgentChoice, siwcUnsupported, "invalid request body: siwc_choice_conflict"},
		{"choice", siwcBadChoice, siwcUnsupported, "invalid request body: siwc_choice_conflict"},
		{"search", siwcBadSearch, siwcUnsupported, "invalid request body: siwc_search_history"},
		{"stale", siwcStale, siwcNotFound, "invalid request body: previous_response_not_found"},
	} {
		for _, lane := range []string{"http", "http-ws", "native"} {
			if lane != "native" && tc.name == "stale" {
				continue // HTTP 两条车道仍过滤前驱，不建立连接级基点。
			}
			t.Run(tc.name+"/"+lane, func(t *testing.T) {
				testHealthSink.reset()
				up, hooks := newSessionWSUpstream(t, "", sessionWSStep{id: "unexpected"})
				testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
				t.Cleanup(func() { testEgressRoundTripper = nil })
				accounts := map[int64]*domain.AccountExt{10: siwcGuardExt(10, "at", "rt"), 20: siwcGuardExt(20, "at2", "rt2")}
				logs := &captureLogStore{}
				var p *Proxy
				var failures *fakeFailureStore
				if lane == "native" {
					p, failures = newTestCodexWSProxy(t, credential.TypeSIWC, accounts, up.URL, nil, logs)
				} else {
					tr := domain.CodexResponsesTransportDefault
					if lane == "http-ws" {
						tr = domain.CodexResponsesTransportWS
					}
					p, failures = newTestCodexRespProxy(t, credential.TypeSIWC, accounts, up.URL, nil, nil, logs, withCodexResponsesTransport(tr))
				}
				// 改用未启动的 worker，等 handler 返回后同步排空，避免首批落袋掩盖重复记录。
				p.errlog = usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, FlushInterval: time.Hour}, logs, nil)
				attempts := &captureAttemptSink{}
				p.SetAttemptLogs(attempts)
				srv, barrier := newBarrierServer(t, AIRouter(p))
				rules, before := p.sched.RuleEventsSubmitted(), ConvLocalRejects()
				format := domain.FormatOpenAIResponses
				if lane == "native" {
					format = domain.FormatOpenAIResponsesWS
					c := dialResponsesWS(t, srv)
					defer c.CloseNow()
					require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-4o",`+tc.body+`}`)))
					require.JSONEq(t, `{"type":"error","status":400,"error":`+tc.want+`}`, string(readResponsesWSFrame(t, c)))
					readResponsesWSClose(t, c, websocket.StatusNormalClosure)
				} else {
					resp := postResponses(t, srv, fmt.Sprintf(`{"model":"gpt-4o","stream":%t,%s}`, lane == "http-ws", tc.body))
					defer resp.Body.Close()
					body, err := io.ReadAll(resp.Body)
					require.NoError(t, err)
					require.Equal(t, 400, resp.StatusCode, "%s", body)
					require.JSONEq(t, `{"error":`+tc.want+`}`, string(body))
				}
				barrier.waitHandlers(t, 1, tc.name)
				require.NoError(t, p.errlog.Close(t.Context()))
				require.Zero(t, p.errlog.Queued())
				require.Empty(t, attempts.snapshot())
				require.Empty(t, hooks.httpBodies())
				require.Empty(t, hooks.requests())
				require.Zero(t, hooks.upgradeCount())
				require.Zero(t, recorderCalls(failures))
				require.Equal(t, before+1, ConvLocalRejects())
				assertCodexLocalRejectLog(t, p, logs, rules, format, tc.diagnostic, 10, 20)
			})
		}
	}
	t.Run("upstream_400", func(t *testing.T) {
		// 同一公开错误若来自上游，仍有真实派发，不计入本地拒绝。
		const rejection = `{"error":` + siwcUnsupported + `}`
		up, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: 400, body: rejection})
		testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
		t.Cleanup(func() { testEgressRoundTripper = nil })
		p, _ := newTestCodexRespProxy(t, credential.TypeSIWC,
			map[int64]*domain.AccountExt{10: siwcGuardExt(10, "at", "rt")}, up.URL, nil, nil, &captureLogStore{})
		attempts := &captureAttemptSink{}
		p.SetAttemptLogs(attempts)
		before := ConvLocalRejects()
		resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi"}`)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		require.JSONEq(t, rejection, body)
		require.Equal(t, 1, calls.callsN())
		require.Len(t, attempts.snapshot(), 1)
		require.Equal(t, before, ConvLocalRejects())
	})
}

func TestSIWCNativeModelNoChange(t *testing.T) {
	for _, tc := range []struct{ frame, target string }{
		{`{"type":"response.create","model":"gpt-4o","input":[{"model":"nested","type":"message"}]}`, "gpt-4o"},
		{`{"model":"gpt-4o","previous_response_id":"r","input":[]}`, "gpt-4o"},
		{`{"m\u006fdel":"gpt-\u0034o","ty\u0070e":"response\u002ecreate","input":[]}`, "gpt-4o"},
		{`{"type":"response.interrupt","response_id":"r","mode":"discard_partial_items"}`, "upstream-b"},
		{`{"ty\u0070e":"response\u002einterrupt","mode":"discard_partial_items","response_id":"id"}`, "gpt-4o"},
	} {
		sel := &api.Selection{Model: tc.target}
		in := []byte(tc.frame)
		var out []byte
		var msg string
		allocs := testing.AllocsPerRun(100, func() {
			var create bool
			out = in
			if create, msg = siwcClientCreate(in, "gpt-4o"); create {
				out = wsFirstFrameForSel(in, sel, "gpt-4o")
			}
		})
		require.Empty(t, msg)
		require.Zero(t, allocs, tc.frame)
		require.Same(t, &in[0], &out[0])
		require.Equal(t, tc.frame, string(out))
	}
}

func TestSIWCNativeRejectAmbiguousType(t *testing.T) {
	for _, frame := range []string{
		`{"type":"other","model":"gpt-4o"}`,
		`{"type":null,"model":"gpt-4o"}`,
		`{"type":"response.cancel"}`,
	} {
		create, reject := siwcClientCreate([]byte(frame), "gpt-4o")
		require.False(t, create)
		require.Equal(t, "invalid request body", reject, frame)
	}
}

func TestSIWCNativeRejectAndAlias(t *testing.T) {
	// 测试线程直接驱动两端：每一步读到对端帧再推进，拒绝后由下一次合法写验证没有多发。
	peers := make(chan *websocket.Conn, 2)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := websocket.Accept(w, r, nil); err == nil {
			peers <- c
		}
	}))
	defer up.Close()
	testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
	t.Cleanup(func() { testEgressRoundTripper = nil })
	logs, errs := &captureLogStore{}, &captureLogStore{}
	p, failures := newTestCodexRespProxy(t, credential.TypeSIWC,
		map[int64]*domain.AccountExt{10: siwcGuardExt(10, "at", "rt")}, up.URL,
		map[string]domain.ModelMappingEntry{"gpt-4o": {MappedModel: "upstream-b", Mode: domain.ModelMappingModeExplicit}}, nil, logs,
		func(tpl *domain.Template, _ *domain.Account, _ *scheduler.Config) {
			tpl.SupportedFormats = []domain.RequestFormat{domain.FormatOpenAIResponsesWS}
		})
	p.errlog = usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, FlushInterval: time.Hour}, errs, nil)
	attempts := &captureAttemptSink{}
	p.SetAttemptLogs(attempts)
	srv, barrier := newBarrierServer(t, http.HandlerFunc(p.HandleResponsesWS))
	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	var peer *websocket.Conn
	write := func(conn *websocket.Conn, data string) {
		t.Helper()
		require.NoError(t, conn.Write(t.Context(), websocket.MessageText, []byte(data)))
	}
	reply := func(data string) {
		t.Helper()
		write(peer, data)
		require.JSONEq(t, data, string(readResponsesWSFrame(t, c)))
	}
	const pin = `"reasoning":{"effort":"medium","summary":"auto","context":"all_turns"},"stream_options":{"include_usage":true},"lite":true,`
	const alias = `"type":"response.create","model":"gpt-4o",`
	const low = `"input":[{"type":"configuration_update","reasoning":{"effort":"low"}}]`
	const historyID = "history"
	create := func(selector, input, prev, effort, id string) gjson.Result {
		t.Helper()
		write(c, `{`+selector+pin+input+`}`)
		if peer == nil {
			select {
			case peer = <-peers:
				conn := peer
				t.Cleanup(func() { _ = conn.CloseNow() })
			case <-time.After(5 * time.Second):
				t.Fatal("SIWC WS upstream was not dialled")
			}
		}
		got := gjson.ParseBytes(readResponsesWSFrame(t, peer))
		require.Equal(t, "upstream-b", got.Get("model").Str, got.Raw)
		require.Equal(t, "response.create", got.Get("type").Str)
		require.Equal(t, prev, got.Get("previous_response_id").Str)
		require.Equal(t, effort, got.Get("reasoning.effort").Str)
		require.Equal(t, "auto", got.Get("reasoning.summary").Str)
		require.Equal(t, "all_turns", got.Get("reasoning.context").Str)
		require.True(t, got.Get("lite").Bool() && got.Get("stream_options.include_usage").Bool())
		require.Equal(t, gjson.False, got.Get("store").Type)
		for _, f := range (sessionWSStep{id: id, usage: id == historyID}).frames() {
			reply(f)
		}
		return got
	}
	warm := create(alias, `"generate":false,"input":[]`, "", "medium", "warm")
	require.Equal(t, gjson.False, warm.Get("generate").Type)
	high := create(`"model":"gpt-4o",`, `"previous_response_id":"warm","input":[{"type":"configuration_update","reasoning":{"effort":"high"}}]`, "warm", "high", "high")
	require.Equal(t, `[]`, high.Get("input").Raw)
	create(alias, low, "", "low", "low")
	const output = `[{"type":"function_call_output","call_id":"c1","output":"ok"}]`
	tool := create(`"ty\u0070e":"response\u002ecreate","m\u006fdel":"gpt-\u0034o",`, `"previous_response_id":"low","input":`+output, "low", "low", "tool")
	require.Equal(t, output, tool.Get("input").Raw)
	_ = c.CloseNow()
	_ = peer.CloseNow()
	barrier.waitHandlers(t, 1, "first connection")
	peer = nil
	c = dialResponsesWS(t, srv)
	defer c.CloseNow()
	create(`"type":"response.create","m\u006fdel":"gpt-\u0034o",`, low, "", "low", "fresh")

	rules, before := p.sched.RuleEventsSubmitted(), ConvLocalRejects()
	for _, rejected := range []struct{ body, want string }{
		{alias + siwcStale, siwcNotFound},
		{alias + `"previous_response_id":"tool","input":[]`, siwcNotFound},
		{`"type":"response.create","input":[]`, `{"type":"invalid_request_error","message":"invalid request body"}`},
		{`"model":null,"input":[]`, `{"type":"invalid_request_error","message":"invalid request body"}`},
		{alias + siwcAgentChoice, siwcUnsupported},
		{alias + siwcBadChoice, siwcUnsupported},
		{alias + siwcBadSearch, siwcUnsupported},
		// SDK 会把非 interrupt 的其它 type 重写成 create，不能借此绕过冻结映射。
		{`"type":"other","model":"gpt-4o"`, `{"type":"invalid_request_error","message":"invalid request body"}`},
		{`"type":"other","model":"other"`, `{"type":"invalid_request_error","message":"Reconnect to change the model."}`},
		{`"type":"response.cancel"`, `{"type":"invalid_request_error","message":"invalid request body"}`},
		{`"m\u006fdel":"other","input":[]`, `{"type":"invalid_request_error","message":"Reconnect to change the model."}`},
		{`"type":"response.create","model":"upstream-b"`, `{"type":"invalid_request_error","message":"Reconnect to change the model."}`},
		{alias + `"m\u006fdel":"other"`, `{"type":"invalid_request_error","message":"invalid request body"}`},
		{alias + `"\u0074ype":"response.create"`, `{"type":"invalid_request_error","message":"invalid request body"}`},
	} {
		write(c, `{`+rejected.body+`}`)
		require.JSONEq(t, `{"type":"error","status":400,"error":`+rejected.want+`}`, string(readResponsesWSFrame(t, c)))
		before++
		require.Equal(t, before, ConvLocalRejects())
	}
	require.Equal(t, rules, p.sched.RuleEventsSubmitted())
	require.Zero(t, recorderCalls(failures))
	// 同连接全量重试成功且清掉旧 override，再验证进行中的请求能原样中断。
	write(c, `{`+alias+pin+`"input":[]}`)
	full := gjson.ParseBytes(readResponsesWSFrame(t, peer))
	require.Equal(t, "upstream-b", full.Get("model").Str)
	require.Equal(t, "medium", full.Get("reasoning.effort").Str)
	require.False(t, full.Get("previous_response_id").Exists())
	reply(`{"type":"response.created","response":{"id":"active"}}`)
	// 重叠 create 必须只拒绝自己，原请求仍可中断并继续。
	write(c, `{`+alias+`"input":[]}`)
	require.JSONEq(t, `{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"invalid request body"}}`, string(readResponsesWSFrame(t, c)))
	const interrupt = `{"type":"response.interrupt", "response_id":"active","mode":"discard_partial_items"}`
	write(c, interrupt)
	require.Equal(t, interrupt, string(readResponsesWSFrame(t, peer)))
	reply(`{"type":"response.interrupt.accepted","response_id":"active"}`)
	reply(`{"type":"response.incomplete","response":{"id":"active","incomplete_details":{"reason":"interrupted"}}}`)
	create(alias, `"previous_response_id":"active","input":[]`, "active", "medium", "after")
	// 同连接继续：密文任务只留缺失标记，无键旧 shell 删除，仍按上游终态结算。
	history := create(alias, `"previous_response_id":"after","input":[`+siwcEncryptedAgent+`,{"type":"local_shell_call"}]`, "after", "medium", historyID)
	require.JSONEq(t, `[{"type":"message","role":"user","content":[{"type":"input_text","text":"{\"type\":\"agent_message\",\"content_unavailable\":true}"}]}]`, history.Get("input").Raw)
	_ = c.CloseNow()
	_ = peer.CloseNow()
	barrier.waitHandlers(t, 2, "second connection")
	require.Equal(t, before+1, ConvLocalRejects(), "重叠 create 只拒绝一次")
	require.Zero(t, recorderCalls(failures))
	require.Empty(t, attempts.snapshot())
	rows, errRows := drainSurface(t, p, logs, errs)
	require.Empty(t, errRows)
	require.Len(t, rows, 8, "两条连接各结算四轮成功请求")
	require.Equal(t, int64(3), rows[7].InputTokens)
	require.Equal(t, int64(2), rows[7].OutputTokens)
	require.Equal(t, int64(5), rows[7].TotalTokens)
	for i, want := range []int{1, 2, 3, 4, 1, 2, 3, 4} {
		require.Equal(t, http.StatusOK, rows[i].StatusCode)
		require.Equal(t, domain.ErrNone, rows[i].ErrorType)
		require.Equal(t, want, roundIndexSuffix(rows[i].RequestID), "拒绝不占轮号")
	}
}
