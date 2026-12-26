// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

type chatCacheFixture struct {
	p      *Proxy
	logs   *captureLogStore
	mr     *miniredis.Miniredis
	wire   chan convWire
	cached atomic.Int64
}

func newChatCacheFixture(t *testing.T, typ credential.Type, slots int, book bool) *chatCacheFixture {
	t.Helper()
	f := &chatCacheFixture{logs: &captureLogStore{}, wire: make(chan convWire, 1)}
	f.cached.Store(3072)
	path := "/v1/responses"
	if typ == credential.TypeCodexOAuth || typ == credential.TypeCodexPAT {
		path = codexOfficialRespPath
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != path {
			t.Error("unexpected upstream endpoint")
		}
		body := readFakeUpstreamBody(r)
		select {
		case f.wire <- convWire{body: body, header: r.Header.Clone()}:
		default:
			t.Error("multiple upstream requests before take")
		}
		usage := fmt.Sprintf(`{"input_tokens":4096,"output_tokens":20,"total_tokens":4116,"input_tokens_details":{"cached_tokens":%d}}`, f.cached.Load())
		w.Header().Set("X-Codex-Turn-State", "synthetic-turn")
		// SDK 可把非流请求改成上游流式；用最终报文而不是客户端参数选响应。
		if !gjson.GetBytes(body, "stream").Bool() {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp_cc","object":"response","status":"completed","model":"gpt-4o","output":[`+convCodexRespItem+`],"usage":`+usage+`}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		done := strings.Replace(convCodexRespDone, convCodexRespUsage, usage, 1)
		for _, ev := range []string{convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, done} {
			_, _ = io.WriteString(w, "event: "+gjson.Get(ev, "type").Str+"\ndata: "+ev+"\n\n")
		}
	}))
	t.Cleanup(up.Close)
	pcs := []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}
	if typ == credential.TypeAPIKey {
		f.p = newConvertedTestProxyLogs(t, up.URL, []domain.RequestFormat{domain.FormatOpenAIResponses}, pcs, f.logs, 30*time.Second)
		return f
	}
	var ext *domain.AccountExt
	switch typ {
	case credential.TypeSIWC:
		ext = siwcGuardExt(10, "at-siwc", "rt-siwc")
	case credential.TypeCodexOAuth:
		ext = codexOAuthExt(10, "at-oauth", "rt-oauth")
	case credential.TypeCodexPAT:
		ext = codexPATExt(10, convPAT(10))
	default:
		t.Fatal("unsupported credential type")
	}
	ext.CodexIdentity = &domain.CodexIdentity{InstallationID: convInstallation(10)}
	prevRT, prevBook := testEgressRoundTripper, testConversations
	t.Cleanup(func() { testEgressRoundTripper, testConversations = prevRT, prevBook })
	testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
	testConversations = nil
	if book {
		f.mr = miniredis.RunT(t)
		testConversations = newMiniredisBook(t, f.mr)
	}
	f.p, _ = newTestCodexRespProxy(t, typ, map[int64]*domain.AccountExt{10: ext}, up.URL, nil, nil, f.logs, withCodexIdentitySlots(slots))
	key := activeKey(1, 1, 10)
	key.ProtocolConverts = pcs
	f.p.auth.Upsert("ck-1", key)
	return f
}

// 网关已同步读完上游响应，缺失请求直接失败，不等待异步事件，也不打印身份。
func (f *chatCacheFixture) take(t *testing.T) ([]byte, http.Header) {
	t.Helper()
	select {
	case wire := <-f.wire:
		require.True(t, json.Valid(wire.body), "expected upstream JSON")
		return wire.body, wire.header
	default:
		t.Fatal("no upstream request")
		return nil, nil
	}
}

// Assert only counts and predicates. Failures must never print the wire or a session.
func TestChatCacheAnonymousGrowth(t *testing.T) {
	const tools = `[{"type":"function","function":{"name":"count","parameters":{"type":"object","properties":{}}}}]`
	const follow = `,{"role":"assistant","content":"Hello"},{"role":"user","content":"more"}`
	start := `{"role":"system","content":"` + strings.Repeat("synthetic instruction only. ", 560) + `"},{"role":"user","content":"start"}`
	run := func(typ credential.Type, slots int, book bool) {
		t.Run(fmt.Sprintf("%s/K%d/book=%t", typ, slots, book), func(t *testing.T) {
			f := newChatCacheFixture(t, typ, slots, book)
			if book {
				opens, commands, keys := f.p.conversations.Stats().ConvOpens, f.mr.CommandCount(), f.mr.Keys()
				defer func() {
					flushBook(t, f.p.conversations)
					require.Equal(t, opens, f.p.conversations.Stats().ConvOpens)
					require.Equal(t, commands, f.mr.CommandCount())
					require.True(t, slices.Equal(keys, f.mr.Keys()))
				}()
			}
			seen := make(map[string]bool)
			var last, inputPrefix, toolWire string
			adjacentEqual := 0
			for i := range 8 {
				stream := i%2 != 0
				raw := fmt.Sprintf(`{"model":"gpt-4o","messages":[%s%s],"tools":%s,"stream":%t}`, start, strings.Repeat(follow, i), tools, stream)
				rec := postChatConv(t, f.p, raw, nil)
				require.Equal(t, http.StatusOK, rec.Code)
				body, h := f.take(t)
				require.Zero(t, len(h.Values("X-Codex-Turn-State")))
				key := gjson.GetBytes(body, "prompt_cache_key")
				sid := key.Str
				if typ == credential.TypeAPIKey || typ == credential.TypeSIWC || slots == 0 {
					require.False(t, key.Exists())
					sid = h.Get("session_id")
				} else {
					require.True(t, sid == h.Get("Session-Id"))
				}
				if slots == 0 {
					require.True(t, sid == "" && h.Get("Session-Id") == "" && h.Get("X-Client-Request-Id") == "")
					return
				}
				seen[sid] = true
				if i != 0 && sid == last {
					adjacentEqual++
				}
				last = sid
				input, tool := gjson.GetBytes(body, "input"), gjson.GetBytes(body, "tools")
				require.True(t, input.IsArray() && input.Get("#").Int() == int64(2+2*i) && strings.HasPrefix(input.Raw, inputPrefix))
				require.True(t, tool.Get("0.name").Str == "count" && (i == 0 || tool.Raw == toolWire))
				inputPrefix, toolWire = strings.TrimSuffix(input.Raw, "]"), tool.Raw

				reply := rec.Body.String()
				require.True(t, strings.Contains(reply, "Hello"))
				u := gjson.Get(reply, "usage")
				if stream {
					chunks := 0
					for line := range strings.Lines(reply) {
						if data, ok := strings.CutPrefix(line, "data: "); ok && gjson.Get(data, "usage").IsObject() {
							chunks++
							u = gjson.Get(data, "usage")
						}
					}
					require.Equal(t, 1, chunks)
					require.Equal(t, 1, strings.Count(reply, "data: [DONE]"))
				}
				prompt, cached := u.Get("prompt_tokens").Int(), u.Get("prompt_tokens_details.cached_tokens").Int()
				require.EqualValues(t, 4096, prompt)
				require.EqualValues(t, 3072, cached)
			}
			require.NoError(t, f.p.rec.Close(context.Background()))
			rows := storeRows(f.logs)
			require.Equal(t, 8, len(rows))
			for _, row := range rows {
				require.EqualValues(t, 1024, row.InputTokens)
				require.EqualValues(t, 3072, row.CacheReadTokens)
				require.EqualValues(t, 4116, row.TotalTokens)
			}
			if typ != credential.TypeAPIKey {
				nonEmpty, unique := !seen[""], len(seen)
				require.True(t, nonEmpty && unique == 1 && adjacentEqual == 7, "unique=%d adjacentEqual=%d", unique, adjacentEqual)
			}
		})
	}
	run(credential.TypeAPIKey, 4, false)
	for _, typ := range []credential.Type{credential.TypeSIWC, credential.TypeCodexOAuth, credential.TypeCodexPAT} {
		for _, book := range []bool{false, true} {
			run(typ, 4, book)
			run(typ, 0, book)
		}
	}
}

func TestChatCacheExplicitWire(t *testing.T) {
	const fields = `,"prompt_cache_key":"client-cache","prompt_cache_retention":"24h"`
	const chat = `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]`
	const native = `{"model":"gpt-4o","input":"hi"`
	run := func(typ credential.Type, slots int, book bool) {
		t.Run(fmt.Sprintf("%s/K%d/book=%t", typ, slots, book), func(t *testing.T) {
			f := newChatCacheFixture(t, typ, slots, book)
			backend := typ == credential.TypeCodexOAuth || typ == credential.TypeCodexPAT
			// 比较实际 SDK 身份，但失败时不打印身份、报文或凭据。
			check := func(headers map[string]string, explicit bool) string {
				t.Helper()
				body, h := f.take(t)
				key := gjson.GetBytes(body, "prompt_cache_key")
				retention := gjson.GetBytes(body, "prompt_cache_retention")
				if !backend {
					require.Equal(t, explicit, key.Exists(), "explicit body key")
					if explicit {
						require.True(t, key.Str == "client-cache")
					}
				}
				if typ == credential.TypeAPIKey {
					require.True(t, retention.Str == "24h")
					require.True(t, h.Get("Session-Id") == headers["Session-Id"] && h.Get("Thread-Id") == headers["Thread-Id"])
					return ""
				}
				require.False(t, retention.Exists())
				require.False(t, strings.Contains(fmt.Sprint(h), "client-"))
				if typ == credential.TypeSIWC {
					sid := h.Get("session_id")
					require.True(t, sid == h.Get("X-Client-Request-Id"))
					require.Equal(t, slots > 0, sid != "")
					return sid
				}
				require.False(t, strings.Contains(string(body), "client-"))
				sid := h.Get("Session-Id")
				require.Equal(t, slots > 0 || book, sid != "")
				require.Equal(t, sid != "", key.Exists())
				require.True(t, key.Str == sid, "key must follow SDK session")
				return sid
			}
			pair := func(thread string, stream bool, params string) string {
				t.Helper()
				var headers map[string]string
				if thread != "" {
					headers = map[string]string{"Session-Id": "client-session", "Thread-Id": thread}
				}
				suffix := fmt.Sprintf(`,"stream":%t%s}`, stream, params)
				if backend && book {
					before := f.p.conversations.Stats()
					defer func() {
						if t.Failed() {
							after := f.p.conversations.Stats()
							t.Logf("pair deltas: ConvOpenFailures=%d ConvOneShotIdentities=%d",
								after.ConvOpenFailures-before.ConvOpenFailures, after.ConvOneShotIdentities-before.ConvOneShotIdentities)
						}
					}()
				}
				code, reply := postConv(t, f.p, "ck-1", native+suffix, headers)
				require.Equal(t, http.StatusOK, code)
				require.True(t, strings.Contains(reply, "Hello"))
				session := check(headers, params == fields)
				rec := postChatConv(t, f.p, chat+suffix, headers)
				require.Equal(t, http.StatusOK, rec.Code)
				require.True(t, strings.Contains(rec.Body.String(), "Hello"))
				require.Equal(t, stream, strings.Contains(rec.Body.String(), "data: [DONE]"))
				require.True(t, check(headers, params == fields) == session, "Chat and Responses must select the same session")
				return session
			}
			// 会话簿按 Thread-Id 区分；槽位亲和取更稳定的 Session-Id。
			a := pair("client-thread-a", false, fields)
			b := pair("client-thread-b", true, fields)
			require.Equal(t, backend && book, a != b)
			pair("", false, fields) // 仅 body key，装簿的后端即使 K=0 也有身份。
			require.True(t, a == pair("client-thread-a", true, `,"prompt_cache_retention":"24h"`))
		})
	}
	run(credential.TypeAPIKey, 4, false)
	for _, typ := range []credential.Type{credential.TypeSIWC, credential.TypeCodexOAuth, credential.TypeCodexPAT} {
		for _, slots := range []int{0, 4} {
			run(typ, slots, false)
			run(typ, slots, true)
		}
	}
	t.Run("trusted patch wins", func(t *testing.T) {
		up, requests := newPatchUpstream(t, http.StatusOK, `{"id":"resp_cc","status":"completed","output":[`+convCodexRespItem+`]}`)
		tpl := customPatchTpl(t, 1, up.URL, []domain.RequestFormat{domain.FormatOpenAIResponses},
			`{"formats":{"openai-responses":{"set":{"prompt_cache_key":"patched"},"delete":["prompt_cache_retention"]}}}`)
		p := newPatchProxy(t, tpl, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, nil, "", nil)
		require.Equal(t, http.StatusOK, postChatConv(t, p, chat+fields+`}`, nil).Code)
		body := requests.only(t).Body
		require.Equal(t, "patched", gjson.GetBytes(body, "prompt_cache_key").Str)
		require.False(t, gjson.GetBytes(body, "prompt_cache_retention").Exists())
	})
	t.Run("zero cache read", func(t *testing.T) {
		f := newChatCacheFixture(t, credential.TypeAPIKey, 4, false)
		f.cached.Store(0)
		rec := postChatConv(t, f.p, chat+`}`, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		body, _ := f.take(t)
		require.False(t, gjson.GetBytes(body, "prompt_cache_key").Exists())
		require.False(t, gjson.GetBytes(body, "prompt_cache_retention").Exists())
		require.EqualValues(t, 4096, gjson.GetBytes(rec.Body.Bytes(), "usage.prompt_tokens").Int())
		require.Zero(t, gjson.GetBytes(rec.Body.Bytes(), "usage.prompt_tokens_details.cached_tokens").Int())
		require.NoError(t, f.p.rec.Close(context.Background()))
		rows := storeRows(f.logs)
		require.Len(t, rows, 1)
		require.EqualValues(t, 4096, rows[0].InputTokens)
		require.Zero(t, rows[0].CacheReadTokens)
	})
}
