// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

const cacheChatStart = `{"model":"gpt-4o","messages":[{"role":"system","content":"S"},{"role":"user","content":"start"}]`

// Hand the actual entry borrow to scanFirst even in the explicit cases, to test
// its own guard independent of the earlier guard in handleFormatWith.
func chatCacheRoute(t *testing.T, p *Proxy, raw string, headers map[string]string) firstRoute {
	t.Helper()
	r, _ := entryRequest(raw, headers)
	rm := &reqMeta{meta: projectKey(activeKey(1, 1, 10)), format: domain.FormatOpenAIChat}
	model, _, body, hints, ok := p.readAndParseFormatBody(r.Context(), rm.format, formatParams{}, httptest.NewRecorder(), r, rm, "req", 10, time.Now())
	require.True(t, ok)
	in := p.firstRoute(r.Context(), r, rm, "req", model, cap(body))
	var err error
	in.media, err = inspectMedia(body, rm.format, p.filesEnabled())
	require.NoError(t, err)
	in.fallback, in.prefixMessages = domain.ProtocolConvertChatToResp, hints.messages
	return in
}

func TestChatCacheAdmissionScope(t *testing.T) {
	const chat, resp = domain.FormatOpenAIChat, domain.FormatOpenAIResponses
	for _, tc := range []struct {
		name     string
		format   domain.RequestFormat
		fallback domain.ProtocolConvert
		win      bool
	}{
		{"conversion configured but direct wins", chat, domain.ProtocolConvertChatToResp, true},
		{"other fallback", domain.FormatAnthropic, domain.ProtocolConvertChatToMess, true},
		{"missing plan", domain.FormatAnthropic, domain.ProtocolConvertChatToResp, false},
		{"no conversion", resp, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmissionRoute(t, tc.format)
			in := chatCacheRoute(t, f.Proxy, cacheChatStart+`}`, nil)
			in.fallback = tc.fallback
			var d firstDispatch
			f.scanFirst(&in, &d, false, nil, nil)
			require.Equal(t, tc.win, d.sel != nil)
			require.True(t, in.prefixMessages != nil && !in.prefixOK)
			if tc.win {
				require.True(t, d.sel.AccountID == 1 && (d.conversion == "") == (tc.format == chat))
			}
			d.release()
			d = f.admitFirst(&in)
			defer d.release()
			require.Equal(t, tc.win, d.sel != nil)
			require.True(t, in.prefixMessages == nil && !in.prefixOK)
		})
	}
	t.Run("escaped selectors keep raw values only for WS", func(t *testing.T) {
		body := []byte(`{"\u006dodel":"gpt-4o","messages":[],"\u0074ype":"response.\u0063reate"}`)
		var fields [2][]byte
		keys := []string{"model", "type"}
		require.Empty(t, scanUniqueTopLevelKeys(body, keys, fields[:]))
		require.Equal(t, `"gpt-4o"`, string(fields[0]))
		require.Equal(t, `"response.\u0063reate"`, string(fields[1]))
		var vals [6][]byte
		dup, hints := scanRequestFields(body, domain.FormatOpenAIChat, &vals)
		require.Empty(t, dup)
		require.Nil(t, vals[1])
		require.Nil(t, hints.messages)
		body = append(body[:len(body)-1], `,"model":"late"}`...)
		var partial [1][]byte
		require.Equal(t, "model", scanUniqueTopLevelKeys(body, keys, partial[:]))
		require.Equal(t, `"gpt-4o"`, string(partial[0]))
	})
	t.Run("media lookup never consumes a prefix", func(t *testing.T) {
		f := newAdmissionRoute(t, resp)
		f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
		in := chatCacheRoute(t, f.Proxy, mediaChat, nil)
		_, valid := chatPrefixHash(in.prefixMessages, 1, 10, "gpt-4o")
		require.True(t, valid)
		d := f.admitFirst(&in)
		defer d.release()
		require.Same(t, errMediaUnsupported, d.local)
		require.Nil(t, d.sel)
		require.False(t, in.prefixOK)
		require.Nil(t, in.prefixMessages)
		require.Equal(t, http.StatusBadRequest, postChatConv(t, f.Proxy, mediaChat, nil).Code)
		require.Empty(t, f.calls)
	})
	t.Run("conversion skips Files and native-only accounts", func(t *testing.T) {
		f := fileRoute(t, resp, resp, resp)
		f.replaceWithBPS(t, 2)
		in := chatCacheRoute(t, f.Proxy, cacheChatStart+`}`, nil)
		d := f.admitFirst(&in)
		defer d.release()
		require.True(t, in.prefixOK && in.prefixMessages == nil)
		require.Equal(t, domain.ProtocolConvertChatToResp, d.conversion)
		require.NotNil(t, d.sel)
		require.EqualValues(t, 3, d.sel.AccountID)
		require.EqualValues(t, 1, d.attempt.Ordinal)
		for _, id := range []int64{1, 2} {
			ri, ok := f.sched.Runtime(id)
			require.True(t, ok)
			require.Nil(t, ri.LastUsedAt)
			require.Zero(t, ri.Concurrency)
		}
	})
	t.Run("explicit or ambiguous", func(t *testing.T) {
		f := newChatCacheFixture(t, credential.TypeCodexPAT, 4, false)
		check := func(suffix string, headers map[string]string, explicit bool) {
			t.Helper()
			in := chatCacheRoute(t, f.p, cacheChatStart+suffix+`}`, headers)
			require.Equal(t, explicit, in.rm.hasConv && in.rm.HasAffinity)
			require.False(t, in.execution.Conversation)
			require.Equal(t, explicit, in.execution.HasAffinity)
			require.Equal(t, explicit, in.prefixMessages != nil)
			identity, execution := in.identity, in.execution
			var previous sdkbridge.ThreadHandle
			for i := range 2 {
				var d firstDispatch
				f.p.scanFirst(&in, &d, false, nil, nil)
				require.True(t, d.sel != nil && d.conversion == domain.ProtocolConvertChatToResp && !d.sel.Conversation)
				thread := d.sel.Handle.Thread()
				d.release()
				require.True(t, thread != (sdkbridge.ThreadHandle{}))
				if i > 0 {
					require.Equal(t, explicit, thread == previous)
				}
				previous = thread
				require.True(t, !in.prefixOK && (in.prefixMessages != nil) == explicit && in.identity == identity && in.execution == execution)
			}
		}
		for _, key := range []string{"Thread-Id", "Session-Id", "X-Session-Id"} {
			check("", map[string]string{key: "synthetic"}, true)
		}
		for _, key := range []string{"prompt_cache_key", "conversation_id", "session_id"} {
			check(`,"`+key+`":"synthetic"`, nil, true)
			check(`,"`+key+`":null,"`+key+`":null`, nil, false)
		}
		check(`,"messages":[]`, nil, false)
		check(`,"\u0070rompt_cache_key":"synthetic"`, nil, false)
		check(`,"\u0078":0`, nil, false)
	})
	for _, valid := range []bool{true, false} {
		role, replacement := "user", "tool"
		if !valid {
			role, replacement = replacement, role
		}
		t.Run("rescan/"+role, func(t *testing.T) {
			f := newAdmissionRoute(t, resp)
			_, f.accounts[0] = preDeliveryCodexAccount(1)
			f.reload(t)
			in := chatCacheRoute(t, f.Proxy, strings.Replace(cacheChatStart, "user", role, 1)+`}`, nil)
			messages, identity := in.prefixMessages, in.identity
			scan := func() firstDispatch {
				t.Helper()
				var d firstDispatch
				first := f.scanFirst(&in, &d, false, nil, nil)
				require.True(t, d.sel != nil && d.sel.AccountID == 1 && !d.sel.Conversation && d.binding == nil)
				require.False(t, first.Preferred || first.PreferredBusy || in.rm.HasAffinity || in.rm.hasConv)
				require.True(t, in.identity == identity && in.prefixMessages == nil && in.prefixOK == valid)
				return d
			}
			d := scan()
			firstThread, hash := d.sel.Handle.Thread(), in.prefixHash
			require.True(t, firstThread != (sdkbridge.ThreadHandle{}))
			if valid {
				require.True(t, hash == 0x5202f095cc201d10) // independent v1 vector
			}
			copy(messages[bytes.Index(messages, []byte(role)):], replacement)
			busy := scan()
			require.True(t, busy.sel.Handle.Thread() != firstThread)
			busy.release()
			d.release()
			again := scan()
			require.Equal(t, valid, again.sel.Handle.Thread() == firstThread)
			require.True(t, hash == in.prefixHash)
			again.release()
			require.Zero(t, f.admission.account.Load())
		})
	}
	t.Run("guard before hashing", func(t *testing.T) {
		f := newAdmissionRoute(t, resp)
		in := chatCacheRoute(t, f.Proxy, cacheChatStart+`}`, nil)
		for _, guard := range []string{"format", "pin", "continuation", "conversation", "affinity"} {
			copyIn, rm := in, *in.rm
			copyIn.rm = &rm
			switch guard {
			case "format":
				rm.format = resp
			case "pin":
				copyIn.pin = &scheduler.AdmissionPin{}
			case "continuation":
				copyIn.prevID = "prev"
			case "conversation":
				rm.hasConv = true
			case "affinity":
				rm.HasAffinity = true
			}
			copyIn.applyChatPrefix(&scheduler.AttemptPlan{})
			require.True(t, copyIn.prefixMessages != nil && !copyIn.prefixOK)
		}
	})
	t.Run("non-identity fields", func(t *testing.T) {
		f := newChatCacheFixture(t, credential.TypeCodexPAT, 4, true)
		commands := f.mr.CommandCount()
		var previous string
		for _, field := range []string{"user", "session_id", "X-Opencode-Session"} {
			raw, headers := cacheChatStart, map[string]string{}
			if field == "user" {
				raw += `,"user":"synthetic"`
			} else {
				headers[field] = "synthetic"
			}
			require.Equal(t, http.StatusOK, postChatConv(t, f.p, raw+`}`, headers).Code)
			_, h := f.take(t)
			sid := h.Get("Session-Id")
			require.True(t, sid != "" && (previous == "" || previous == sid))
			previous = sid
		}
		flushBook(t, f.p.conversations)
		require.Zero(t, f.p.conversations.Stats().ConvOpens)
		require.Equal(t, commands, f.mr.CommandCount())
	})
}

func TestChatCacheAdmissionWake(t *testing.T) {
	const chat, resp = domain.FormatOpenAIChat, domain.FormatOpenAIResponses
	const raw = cacheChatStart + `}`
	body, err := io.ReadAll(strings.NewReader(raw))
	require.NoError(t, err)
	for _, scenario := range []string{"direct", "converted", "revoke", "policy", "cancel", "explicit grace", "immediate spill", "retry"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAdmissionRoute(t, chat, resp, resp)
				f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
				publishAdmissionAffinity(f.Proxy, chat, 1)
				publishAdmissionAffinity(f.Proxy, resp, 2, 3)
				a, _ := f.hold(t, chat)
				b, _ := f.hold(t, resp)
				freeFallback := scenario == "immediate spill" || scenario == "explicit grace"
				releaseTail := func() {}
				if !freeFallback {
					c, _ := f.hold(t, resp)
					releaseTail = c.Handle.Release
					if scenario == "retry" {
						f.cfg.FailoverAttempts, f.status = 2, 500
					}
				}
				var conversions atomic.Int32 // grace can expire without a release from the test goroutine
				convert := convertRequest
				defer func() { convertRequest = convert }()
				convertRequest = func(b []byte, dir domain.ProtocolConvert) ([]byte, error) {
					conversions.Add(1)
					if scenario == "retry" {
						releaseTail() // after reservation, before dispatch
					}
					if dir != domain.ProtocolConvertChatToResp || string(b) != raw {
						t.Error("unexpected conversion input")
					}
					return convert(b, dir)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(raw))
				r.Header.Set("Authorization", "Bearer ck-1")
				if scenario == "explicit grace" {
					r.Header.Set("Session-Id", "sticky")
				}
				w, done := httptest.NewRecorder(), make(chan struct{})
				start := time.Now()
				go func() { f.HandleChat(w, r); close(done) }()
				if scenario != "immediate spill" {
					require.Equal(t, cap(body), f.parked(t))
					require.Zero(t, conversions.Load())
				}
				wantCode, wantCalls, wantConversions := 200, 1, 1
				switch scenario {
				case "direct":
					wantConversions = 0
					a.Handle.Release()
				case "converted":
					<-time.After(160 * time.Millisecond)
					require.Equal(t, cap(body), f.parked(t))
					require.EqualValues(t, 1, f.admission.account.Load())
					b.Handle.Release()
				case "revoke":
					wantCode, wantCalls, wantConversions = 401, 0, 0
					f.auth.Delete("ck-1")
					b.Handle.Release()
				case "policy":
					wantCode, wantCalls, wantConversions = 503, 0, 0
					f.key("ck-1", 1)
					b.Handle.Release()
				case "cancel":
					wantCalls, wantConversions = 0, 0
					cancel()
				case "retry":
					wantCode, wantCalls = 502, 2
					b.Handle.Release()
				}
				<-done
				releaseTail()
				a.Handle.Release()
				b.Handle.Release()
				if scenario == "cancel" {
					require.Zero(t, w.Body.Len())
					require.EqualValues(t, 1, f.admission.cancelled.Load())
				} else {
					require.Equal(t, wantCode, w.Code)
				}
				require.Equal(t, int32(wantConversions), conversions.Load())
				require.Equal(t, wantCalls, len(f.calls))
				if wantCalls != 0 {
					require.Equal(t, scenario == "direct", f.calls[0].AccountID == 1)
					require.EqualValues(t, 1, f.calls[0].Ordinal)
				}
				if scenario == "retry" {
					require.True(t, f.calls[1].AccountID != f.calls[0].AccountID && f.calls[1].Ordinal == 2)
				}
				if scenario == "explicit grace" {
					require.Equal(t, 150*time.Millisecond, time.Since(start))
					require.EqualValues(t, 1, f.admission.affinitySpill.Load())
				} else {
					require.Zero(t, f.admission.affinityHit.Load()+f.admission.affinitySpill.Load())
					if scenario == "immediate spill" {
						require.Zero(t, f.admission.account.Load())
						require.Zero(t, time.Since(start))
					}
				}
				requireGateDepth(t, f.Proxy, 0, 0)
				require.Zero(t, f.Inflight())
				require.Zero(t, f.auth.InFlightUsers()[1])
				for _, a := range f.accounts {
					ri, ok := f.sched.Runtime(a.ID)
					require.True(t, ok && ri.Concurrency == 0)
				}
			})
		})
	}
}
