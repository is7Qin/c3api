// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

// rewindBody 可复用的请求体（AllocsPerRun 内 Seek 回零，不新分配）。
type rewindBody struct{ *bytes.Reader }

func (rewindBody) Close() error { return nil }

// entryRequest 构造一个带指定头与体的 POST 请求。
func entryRequest(body string, hdr map[string]string) (*http.Request, *bytes.Reader) {
	rd := bytes.NewReader([]byte(body))
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	r.Body = rewindBody{rd}
	return r, rd
}

// parseEntry 跑 HTTP 入口的读体与首遍扫描，返回写好的 reqMeta。
func parseEntry(t *testing.T, body string, hdr map[string]string) *reqMeta {
	t.Helper()
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}}
	r, _ := entryRequest(body, hdr)
	rm := &reqMeta{format: domain.FormatOpenAIResponses}
	_, _, _, _, ok := p.readAndParseFormatBody(r.Context(), domain.FormatOpenAIResponses, formatParams{}, httptest.NewRecorder(), r, rm, "rid", 1, time.Time{})
	require.True(t, ok)
	return rm
}

// wsEntry 跑 WS 入口（升级头 + 首帧）的取值。
func wsEntry(frame string, hdr map[string]string) *reqMeta {
	h := http.Header{}
	for k, v := range hdr {
		h.Set(k, v)
	}
	rm := &reqMeta{format: domain.FormatOpenAIResponsesWS}
	setWSIdentity(rm, h, []byte(frame))
	return rm
}

func setWSIdentity(rm *reqMeta, h http.Header, frame []byte) {
	var vals [6][]byte
	if dup, _ := scanRequestFields(frame, domain.FormatOpenAIResponsesWS, &vals); dup != "" {
		panic("duplicate " + dup)
	}
	rm.setEntryIdentity(h, vals[3:], domain.FormatOpenAIResponsesWS)
}

// C3-1：六个来源的优先级（头 Thread-Id > Session-Id > X-Session-Id > 体
// prompt_cache_key > conversation_id > session_id），HTTP 与 WS 同一规则；空值
// 与非字符串跳过；全缺 → hasConv=false。
func TestConversationIdentifierPrecedence(t *testing.T) {
	allBody := `{"model":"m","session_id":"b-sid","conversation_id":"b-conv","prompt_cache_key":"b-pck"}`
	cases := []struct {
		name string
		hdr  map[string]string
		body string
		want string
		has  bool
	}{
		{"thread header first", map[string]string{"Thread-Id": "h-thread", "Session-Id": "h-sess", "X-Session-Id": "h-xsess"}, allBody, "h-thread", true},
		{"session header second", map[string]string{"Session-Id": "h-sess", "X-Session-Id": "h-xsess"}, allBody, "h-sess", true},
		{"x-session header third", map[string]string{"X-Session-Id": "h-xsess"}, allBody, "h-xsess", true},
		{"lower-case header key normalised by Set", map[string]string{"thread-id": "h-thread"}, allBody, "h-thread", true},
		{"empty header skipped", map[string]string{"Thread-Id": ""}, allBody, "b-pck", true},
		{"prompt_cache_key", nil, allBody, "b-pck", true},
		{"conversation_id", nil, `{"model":"m","session_id":"b-sid","conversation_id":"b-conv"}`, "b-conv", true},
		{"session_id", nil, `{"model":"m","session_id":"b-sid"}`, "b-sid", true},
		{"empty and non-string skipped", nil, `{"model":"m","prompt_cache_key":"","conversation_id":42,"session_id":"b-sid"}`, "b-sid", true},
		{"unicode escape decoded on materialise", nil, `{"model":"m","prompt_cache_key":"a\u0062c"}`, "abc", true},
		{"nested keys ignored", nil, `{"model":"m","input":{"prompt_cache_key":"x"}}`, "", false},
		{"none", nil, `{"model":"m"}`, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for lane, rm := range map[string]*reqMeta{
				"http": parseEntry(t, tc.body, tc.hdr),
				"ws":   wsEntry(tc.body, tc.hdr),
			} {
				require.Equal(t, tc.has, rm.hasConv, lane)
				require.Equal(t, tc.want, rm.conversation(), lane)
			}
		})
	}
	// 体来源只记录原始切片（引用请求体，不物化）。
	rm := parseEntry(t, `{"model":"m","conversation_id":"b-conv"}`, nil)
	require.Empty(t, rm.convHeader)
	require.Equal(t, `"b-conv"`, string(rm.convBody))
}

// C3-2：粘性键 `Session-Id > X-Session-Id > Thread-Id >` 体键；三头同发取 Session-Id；
// 只发 Thread-Id 也参与粘性（r8 新增）；无头时哈希与改动前（只看体键）相同。
// HTTP 与 WS 一致。
//
// 顺序与 SDK 对话标识 **故意不同**（那里 Thread-Id 优先）：会话级标识比线程级稳定，
// 拿它作粘性 basis 不会把缓存域按线程碎片化。两套顺序都由本用例的对照行钉住。
func TestAffinityPrefersSessionHeaders(t *testing.T) {
	body := `{"model":"m","prompt_cache_key":"b-pck","conversation_id":"b-conv"}`
	cases := []struct {
		name string
		hdr  map[string]string
		want string
	}{
		{"session header", map[string]string{"Session-Id": "h-sess", "X-Session-Id": "h-xsess"}, "h-sess"},
		{"x-session header", map[string]string{"X-Session-Id": "h-xsess"}, "h-xsess"},
		{"thread header sticks (r8)", map[string]string{"Thread-Id": "h-thread"}, "h-thread"},
		{"all three headers: session wins", map[string]string{
			"Session-Id": "h-sess", "X-Session-Id": "h-xsess", "Thread-Id": "h-thread",
		}, "h-sess"},
		{"no header = body (unchanged)", nil, "b-pck"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for lane, rm := range map[string]*reqMeta{
				"http": parseEntry(t, body, tc.hdr),
				"ws":   wsEntry(body, tc.hdr),
			} {
				require.True(t, rm.HasAffinity, lane)
				require.Equal(t, scheduler.CacheAffinityHash(tc.want), rm.AffinityHash, lane)
			}
		})
	}
	// 无头、无体键：无粘性。
	require.False(t, parseEntry(t, `{"model":"m"}`, nil).HasAffinity)
	require.False(t, wsEntry(`{"model":"m"}`, nil).HasAffinity)
}

func TestBPSReuseKeyScope(t *testing.T) {
	const empty = `{"model":"m"}`
	const all = `{"model":"m","prompt_cache_key":"shared","conversation_id":"id","session_id":"other"}`
	meta := activeKey(1, 2, 3)
	key := func(m domain.KeyMeta, body string, headers map[string]string) [32]byte {
		rm := parseEntry(t, body, headers)
		rm.meta = projectKey(m)
		return rm.bpsReuseKey()
	}
	thread := map[string]string{"Thread-Id": "id"}
	unique := map[[32]byte]bool{{}: true}
	for _, k := range [][32]byte{
		key(meta, empty, thread),
		key(activeKey(9, 2, 3), empty, thread),
		key(activeKey(1, 9, 3), empty, thread),
		key(activeKey(1, 2, 9), empty, thread),
		key(meta, empty, map[string]string{"Thread-Id": "other"}),
		key(meta, empty, map[string]string{"Session-Id": "id"}),
		key(meta, empty, map[string]string{"X-Session-Id": "id"}),
		key(meta, `{"model":"m","conversation_id":"id"}`, nil),
		key(meta, `{"model":"m","session_id":"id"}`, nil),
	} {
		require.False(t, unique[k], "missing or aliased tenant/session key")
		unique[k] = true
	}
	for _, body := range []string{
		empty,
		`{"model":"m","prompt_cache_key":"shared"}`,
		`{"model":"m","conversation_id":"","session_id":42}`,
		`{"model":"m","conversation_id":"` + "\xff" + `"}`,
		`{"model":"m","conversation_id":"\ud800"}`,
		`{"model":"m","conversation_id":"\udc00"}`,
		`{"model":"m","conversation_id":"\ud800suffix"}`,
	} {
		require.Zero(t, key(meta, body, nil))
	}
	for _, header := range []string{"Thread-Id", "Session-Id", "X-Session-Id"} {
		h := map[string]string{header: "id"}
		if header == "Thread-Id" {
			h["Session-Id"] = "other"
		}
		if header != "X-Session-Id" {
			h["X-Session-Id"] = "other"
		}
		require.Equal(t, key(meta, empty, map[string]string{header: "id"}), key(meta, all, h))
	}
	// Native WS and converted requests never need to retain an extra BPS body view.
	require.Zero(t, wsEntry(all, thread).bpsReuseKey())
	chat := reqMeta{meta: projectKey(meta), format: domain.FormatOpenAIChat}
	chat.setEntryIdentity(nil, [][]byte{[]byte(`"shared"`), []byte(`"id"`)}, chat.format)
	require.Equal(t, "shared", chat.conversation())
	require.Nil(t, chat.bpsBody)

	// A prior Codex attempt may have already materialized the cache hint.
	rm := parseEntry(t, all, nil)
	rm.meta = projectKey(meta)
	require.Equal(t, "shared", rm.conversation())
	require.Equal(t, scheduler.CacheAffinityHash("shared"), rm.AffinityHash)
	require.Equal(t, key(meta, `{"model":"m","conversation_id":"id"}`, nil), rm.bpsReuseKey())
	require.Equal(t, key(meta, `{"model":"m","session_id":"id"}`, nil), key(meta, `{"model":"m","conversation_id":null,"session_id":"id"}`, nil))
	prefix := `{"model":"m","conversation_id":"` + strings.Repeat("x", 4096)
	require.NotEqual(t, key(meta, prefix+`a"}`, nil), key(meta, prefix+`b"}`, nil))
	// JSON spelling must neither split a single ID nor alias distinct surrogate pairs.
	require.Equal(t, key(meta, all, nil), key(meta, `{"model":"m","conversation_id":"\u0069d"}`, nil))
	require.NotEqual(t, key(meta, `{"model":"m","conversation_id":"\ud800\udc00"}`, nil), key(meta, `{"model":"m","conversation_id":"\ud800\udc01"}`, nil))
}

func TestBPSReuseDecodedFieldNames(t *testing.T) {
	entry := func(body string) *reqMeta {
		rm := parseEntry(t, body, nil)
		rm.meta = projectKey(activeKey(1, 2, 3))
		return rm
	}
	a := entry(`{"model":"m","conversation\u005fid":"a","session_id":"shared"}`)
	b := entry(`{"model":"m","session_id":"shared","conversation\u005fid":"b"}`)
	require.NotEqual(t, a.bpsReuseKey(), b.bpsReuseKey(), "a shared session must not hide different conversations")
	require.Equal(t, "shared", a.conversation())
	require.Equal(t, scheduler.CacheAffinityHash("shared"), a.AffinityHash)
	for _, tc := range []struct{ literal, escaped string }{
		{`"conversation_id"`, `"conversation\u005fid"`},
		{`"session_id"`, `"session\u005fid"`},
	} {
		literal := entry(`{"model":"m",` + tc.literal + `:"a"}`)
		wire := `{"model":"m",` + tc.escaped + `:"a"}`
		escaped := entry(wire)
		input := []byte(wire)
		var vals [6][]byte
		require.Zero(t, testing.AllocsPerRun(200, func() {
			scanRequestFields(input, domain.FormatOpenAIResponses, &vals)
		}))
		require.False(t, escaped.hasConv)
		require.False(t, escaped.HasAffinity)
		require.Nil(t, escaped.convBody)
		require.NotZero(t, escaped.bpsReuseKey())
		require.Equal(t, literal.bpsReuseKey(), escaped.bpsReuseKey())
	}
	for _, body := range []string{
		`{"model":"m","conversation_id":"a","conversation_id":"b","session_id":"s"}`,
		`{"model":"m","conversation_id":"a","conversation\u005fid":"b","session_id":"s"}`,
		`{"model":"m","session\u005fid":"a","session_id":"b"}`,
		`{"model":"m","conversation\u005fid":null,"conversation_id":"b","session_id":"s"}`,
		`{"model":"m","conversation\\u005fid":"not a selector","nested":{"session_id":"s"}}`,
	} {
		require.Zero(t, entry(body).bpsReuseKey())
	}
	legacy := entry(`{"model":"m","conversation\u005fid":"a","conversation_id":"b","prompt_cache_key":"p"}`)
	require.Equal(t, "p", legacy.conversation())
	require.Equal(t, scheduler.CacheAffinityHash("p"), legacy.AffinityHash)
	require.Zero(t, legacy.bpsReuseKey())
}

type identityRetentionProbe struct {
	upstreamAttempt
	ctx               context.Context
	retained, wireCap int
	viewCap           int
}

func (p *identityRetentionProbe) call(ctx context.Context, w http.ResponseWriter, r *http.Request, id string, group int64, start time.Time, sel *api.Selection, model string, body []byte, st attemptState) (int, []byte, http.Header, bool, error) {
	p.ctx, p.retained, p.wireCap = ctx, st.retained, cap(body)
	p.viewCap = cap(ctx.Value(ctxKeyReqMeta{}).(*reqMeta).bpsBody)
	return p.upstreamAttempt.call(ctx, w, r, id, group, start, sel, model, body, st)
}

func TestBPSOnlyViewAfterRewrite(t *testing.T) {
	const field = `"conversation` + string(byte(92)) + `u005fid":"ab"`
	const payload = 64 << 10
	for _, tc := range []struct {
		name, fields string
		force, both  bool
	}{
		{"rewritten", field, true, false},
		{"same buffer", field, false, false},
		{"shared with ordinary identity", field + `,"prompt_cache_key":"cache"`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tpl := &domain.Template{ID: 1, Name: "static", BaseURL: "http://127.0.0.1", CredentialType: credential.TypeAPIKey,
				SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
			p := newPatchProxy(t, tpl, nil, nil, nil, "", roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				wire, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Equal(t, tc.force, bytes.Contains(wire, []byte(`"service_tier":"priority"`)))
				const sse = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"rsp_1\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}, nil
			}))
			meta := activeKey(1, 1, 10)
			if tc.force {
				meta.ServiceTierForce = domain.ServiceTierForce{"priority": {"gpt-4o"}}.Compile()
			}
			p.auth.Upsert("ck-1", meta)
			probe := &identityRetentionProbe{upstreamAttempt: p.chatAttempt}
			p.chatAttempt = probe
			body := `{"model":"gpt-4o","stream":true,` + tc.fields + `,"input":"` + strings.Repeat("x", payload) + `"}`
			w := httptest.NewRecorder()
			p.HandleResponses(w, contResponsesReq(body))
			require.Equal(t, 200, w.Code)
			require.Contains(t, w.Body.String(), "response.completed")
			if tc.force && !tc.both {
				require.Zero(t, probe.viewCap, "an escaped-only ID pins the old backing array during a static stream")
			} else {
				require.GreaterOrEqual(t, probe.viewCap, payload, "unchanged/shared backing must keep lazy derivation")
			}
			if tc.both {
				require.GreaterOrEqual(t, probe.retained, probe.wireCap+payload)
			} else {
				require.Equal(t, probe.wireCap, probe.retained)
			}
			// A later BPS hop must get the same tenant- and source-scoped key.
			want := parseEntry(t, `{"model":"gpt-4o","conversation_id":"ab"}`, nil)
			want.meta = projectKey(meta)
			require.Equal(t, want.bpsReuseKey(), bpsHTTPReuseKey(probe.ctx, domain.CodexResponsesTransportWS))
		})
	}
}

func TestBPSReuseKeyNoAllocs(t *testing.T) {
	long := strings.Repeat("x", 64<<10)
	for name, rm := range map[string]*reqMeta{
		"header":  parseEntry(t, `{"model":"m"}`, map[string]string{"Thread-Id": long}),
		"body":    parseEntry(t, `{"model":"m","prompt_cache_key":"public","session_id":"`+long+`"}`, nil),
		"escaped": parseEntry(t, `{"model":"m","conversation_id":"`+long+`\/x"}`, nil),
	} {
		t.Run(name, func(t *testing.T) {
			rm.meta = projectKey(activeKey(1, 2, 3))
			require.Zero(t, testing.AllocsPerRun(100, func() {
				entry := *rm
				key := entry.bpsReuseKey()
				if key == [32]byte{} || entry.bpsBody != nil || entry.bpsReuseKey() != key {
					t.Fatal("expected stable key without keeping the borrowed body view")
				}
			}))
		})
	}
}

func BenchmarkBPSReuseKey(b *testing.B) {
	for _, size := range []int{44, 64 << 10} {
		id := []byte(`"` + strings.Repeat("x", size) + `"`)
		for _, calls := range []int{1, 2} {
			b.Run(fmt.Sprintf("%dB/%d", size, calls), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					rm := reqMeta{meta: projectKey(activeKey(1, 2, 3)), format: domain.FormatOpenAIResponses}
					rm.bpsBody, rm.bpsSource = explicitBodyID(id, nil)
					for range calls {
						if rm.bpsReuseKey() == [32]byte{} {
							b.Fatal("explicit ID lost")
						}
					}
				}
			})
		}
	}
}

func TestBPSReuseEgressHint(t *testing.T) {
	const rest, ws = domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS
	const body = `{"model":"gpt-4o","prompt_cache_key":"shared","conversation_id":"conversation"}`
	headers := map[string]string{"Thread-Id": "thread", "Session-Id": "session"}
	for _, transport := range []domain.CodexResponsesTransport{domain.CodexResponsesTransportWS, domain.CodexResponsesTransportHTTP} {
		p := newEgressPathProxy(t, "http://127.0.0.1", []domain.RequestFormat{rest}, "", false)
		tpl, acc := preDeliveryBPSAccount(1, &domain.AccountExt{AccountID: 1, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON)})
		tpl.SupportedFormats = []domain.RequestFormat{rest, ws}
		tpl.CodexResponsesTransport = transport
		p.sched.Loader().(noopLoader).accs[10][0] = acc
		installTestEgresses(t, p)
		check := func(format domain.RequestFormat, rm *reqMeta) {
			t.Helper()
			rm.meta, rm.format = projectKey(activeKey(1, 1, 10)), format
			want := rm.AffinityHash
			if format == rest && transport == domain.CodexResponsesTransportWS {
				entry := *rm
				if k := entry.bpsReuseKey(); k != [32]byte{} {
					want = binary.BigEndian.Uint64(k[:8])
					require.NotEqual(t, rm.AffinityHash%3, want%3, "fixture must distinguish reuse from ordinary affinity")
				}
			}
			r := contResponsesReq(body)
			ctx := context.WithValue(r.Context(), ctxKeyReqMeta{}, rm)
			in := p.firstRoute(ctx, r, rm, "bps", "gpt-4o", 0)
			d := p.admitFirst(&in)
			defer d.release()
			require.NoError(t, d.err)
			require.True(t, p.promoteFirst(&in, &d))
			require.Equal(t, 7+int64(want%3), *d.sel.ProxyID, "%s via %s", format, transport)
		}
		check(rest, parseEntry(t, body, headers))
		check(rest, parseEntry(t, body, nil))
		check(rest, parseEntry(t, `{"model":"gpt-4o","prompt_cache_key":"shared"}`, nil))
		check(ws, wsEntry(body, headers))
	}
}

func TestBookEgressKey(t *testing.T) {
	mr := miniredis.RunT(t)
	up := newEgressFaceUpstream(t)
	p := newConvTestProxy(t, up.URL, convTestOpts{accs: []convTestAcc{{id: 1, domain: "alpha"}, {id: 2, domain: "beta"}}, book: newMiniredisBook(t, mr)})
	installTestEgresses(t, p)
	const resp = domain.FormatOpenAIResponses
	p.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(resp), "gpt-4o"), &scheduler.RouteDecision{Primary: []scheduler.CompiledCandidate{{AccountID: 1}, {AccountID: 2}}})
	before := mr.CommandCount()
	var got, want []int64
	for _, key := range []int64{1, 2, 1} {
		rm := parseEntry(t, `{"model":"gpt-4o"}`, map[string]string{"Session-Id": "session", "Thread-Id": "thread"})
		rm.meta, rm.format = projectKey(activeKey(key, 1, 10)), resp
		r := contResponsesReq(`{}`)
		ctx := context.WithValue(r.Context(), ctxKeyReqMeta{}, rm)
		in := p.firstRoute(ctx, r, rm, "book", "gpt-4o", 0)
		d := p.admitFirst(&in)
		require.NoError(t, d.err)
		require.True(t, p.promoteFirst(&in, &d))
		first := d.sel
		first.HandleOrDetached().Release()
		next, a, local := p.reserveRetry(ctx, r, &d.plan, &attemptState{}, "gpt-4o", time.Time{}, recoveryDecision{first: recoveryNext}, domain.EgressPin{})
		require.Nil(t, local)
		require.NotNil(t, next)
		next.HandleOrDetached().Release()
		require.EqualValues(t, 2, a.Ordinal)
		require.Equal(t, "alpha", first.CacheDomain)
		require.Equal(t, "beta", next.CacheDomain)
		got = append(got, *first.ProxyID, *next.ProxyID)
		for _, dom := range []string{"alpha", "beta"} {
			// SDK diagnostic path is independent of admission and knows the exact book input order.
			hexKey := strings.Split(sdkbridge.TurnRecordKey(dom, key, "thread", nil), ":")[2]
			h, err := strconv.ParseUint(hexKey[:16], 16, 64)
			require.NoError(t, err)
			book := sdkbridge.BookRequest{CacheDomain: dom, APIKeyID: key, ConversationID: "thread"}
			require.Equal(t, hexKey, fmt.Sprintf("%x", book.Key()))
			want = append(want, 7+int64(h%3))
		}
	}
	require.Equal(t, before, mr.CommandCount())
	require.Equal(t, want, got)
}

func TestBookEgressKeyMissingAtHandoff(t *testing.T) {
	p := newConvTestProxy(t, newEgressFaceUpstream(t).URL, convTestOpts{accs: []convTestAcc{{id: 1}}, book: newMiniredisBook(t, miniredis.RunT(t))})
	installTestEgresses(t, p)
	rm := &reqMeta{meta: projectKey(activeKey(1, 1, 10)), format: domain.FormatOpenAIResponses, hasConv: true}
	in := p.firstRoute(t.Context(), contResponsesReq(`{}`), rm, "missing-book", "gpt-4o", 0)
	d := p.admitFirst(&in)
	require.NoError(t, d.err)
	require.NotNil(t, d.sel)
	require.False(t, p.promoteFirst(&in, &d), "no book identity in request context")
	require.Nil(t, d.sel)
	require.NotNil(t, d.local)
	_, ok := d.plan.CurrentAttempt()
	require.False(t, ok)
	runtime, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Zero(t, runtime.Concurrency)
}

func TestBookEgressKeyDecodeOnce(t *testing.T) {
	const conv = "conversation-body-value-to-reuse-after-retry"
	rm := parseEntry(t, `{"model":"gpt-4o","conversation_id":"`+conv+`"}`, nil)
	require.Equal(t, conv, rm.conversation())
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		if rm.conversation() != conv {
			t.Fatal("lost decoded conversation on retry")
		}
	}))
}

func TestMultiEgressChoiceAllocBook(t *testing.T) {
	p := newConvTestProxy(t, newEgressFaceUpstream(t).URL, convTestOpts{accs: []convTestAcc{{id: 1}}, book: newMiniredisBook(t, miniredis.RunT(t))})
	const conv = "conversation-body-value-to-reuse-after-retry"
	body := []byte(`"` + conv + `"`)
	r := contResponsesReq(`{}`)
	var call *sdkbridge.BookCall
	measure := func() testing.BenchmarkResult {
		return testing.Benchmark(func(b *testing.B) {
			for range b.N {
				rm := &reqMeta{meta: projectKey(activeKey(1, 1, 10)), format: domain.FormatOpenAIResponses}
				rm.setEntryIdentity(nil, [][]byte{nil, body}, rm.format)
				rm.bpsBody, rm.bpsSource = explicitBodyID(body, nil)
				ctx := context.WithValue(r.Context(), ctxKeyReqMeta{}, rm)
				in := p.firstRoute(ctx, r, rm, "book", "gpt-4o", 0)
				d := p.admitFirst(&in)
				if !p.promoteFirst(&in, &d) {
					b.Fatal("promotion failed")
				}
				if p.finalizeEgress(ctx, &d.plan, d.sel) != nil {
					b.Fatal("repeated finalization must preserve the prepared key")
				}
				book, ok := p.bookRequest(ctx, d.sel, sdkbridge.Prepared{})
				if !ok || book.ConversationID != conv {
					b.Fatal("missing conversation")
				}
				call = p.conversations.Call(book, nil)
				d.release()
			}
		})
	}
	one := measure()
	installTestEgresses(t, p)
	many := measure()
	require.NotNil(t, call)
	t.Logf("%d-byte ID: one %s, multi %s", len(conv), one.MemString(), many.MemString())
	require.Equal(t, one.AllocsPerOp(), many.AllocsPerOp())
}

// C3-15 基线：改动前在 HEAD c5e4bce 上实测（计费关，readAndParseFormatBody 含
// MaxBytesReader + ReadAll 的固定开销；WS 入口当时只有 affinityIdentityFromFrame，
// 首帧带体键时 gjson.GetBytes 复制一次 Raw）。改动后带与不带对话标识都不得超过。
const (
	baseHTTPEntryAllocs      = 3
	baseWSEntryAllocsNoKey   = 0
	baseWSEntryAllocsBodyKey = 1
)

// C3-15：入口零新增分配（HTTP 与 WS，带/不带对话标识，头/体两种来源）。预留路径的
// 分配上限由 scheduler 的 TestReserveConversationNoNewAllocs 钉住
// （`<= reserveConversationBaseAllocs` = BASE 实测 5 次）。
func TestFormatEntryConversationNoNewAllocs(t *testing.T) {
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}}
	cases := []struct {
		name    string
		body    string
		hdr     map[string]string
		conv    bool
		wsLimit float64
	}{
		{"none", `{"model":"gpt-5","stream":true,"input":"hi"}`, nil, false, baseWSEntryAllocsNoKey},
		{"body key", `{"model":"gpt-5","stream":true,"prompt_cache_key":"pck-1","input":"hi"}`, nil, true, baseWSEntryAllocsBodyKey},
		{"distinct keys", `{"model":"gpt-5","prompt_cache_key":"public","conversation_id":"thread","session_id":"session"}`, nil, true, baseWSEntryAllocsBodyKey},
		{"headers", `{"model":"gpt-5","stream":true,"input":"hi"}`, map[string]string{"Thread-Id": "th-1", "Session-Id": "s-1"}, true, baseWSEntryAllocsNoKey},
		{"headers and body key", `{"model":"gpt-5","stream":true,"prompt_cache_key":"pck-1","input":"hi"}`, map[string]string{"Session-Id": "s-1"}, true, baseWSEntryAllocsBodyKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, rd := entryRequest(tc.body, tc.hdr)
			w := httptest.NewRecorder()
			rm := &reqMeta{format: domain.FormatOpenAIResponses}
			n := testing.AllocsPerRun(200, func() {
				_, _ = rd.Seek(0, 0)
				if _, _, _, _, ok := p.readAndParseFormatBody(r.Context(), domain.FormatOpenAIResponses, formatParams{}, w, r, rm, "rid", 1, time.Time{}); !ok {
					panic("entry rejected")
				}
			})
			require.LessOrEqual(t, n, float64(baseHTTPEntryAllocs))
			require.Equal(t, tc.conv, rm.hasConv)

			frame := []byte(tc.body)
			wsRM := &reqMeta{}
			ws := testing.AllocsPerRun(200, func() { setWSIdentity(wsRM, r.Header, frame) })
			require.LessOrEqual(t, ws, tc.wsLimit)
			require.Equal(t, tc.conv, wsRM.hasConv)
		})
	}
}
