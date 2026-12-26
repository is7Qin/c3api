// SPDX-License-Identifier: AGPL-3.0-or-later

package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// 冻结原入口的两步语义。用标准库按出现顺序读取解码后的顶层键，保留
// 首个重复错误；取值仍由独立的 scanKeys 按裸键首现决定。
func chatCacheBaseDuplicate(t *testing.T, body []byte) string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	root, err := dec.Token()
	require.NoError(t, err)
	if root != json.Delim('{') {
		return ""
	}
	seen := map[string]bool{}
	var value json.RawMessage
	for dec.More() {
		tok, err := dec.Token()
		require.NoError(t, err)
		key := tok.(string)
		if key == "model" || key == "stream" {
			if seen[key] {
				return key
			}
			seen[key] = true
		}
		require.NoError(t, dec.Decode(&value))
	}
	return ""
}

func checkChatCacheIngress(t *testing.T, body []byte) {
	t.Helper()
	wantDup := chatCacheBaseDuplicate(t, body)
	require.Equal(t, wantDup, duplicateTopLevelKey(body, sensitiveBodyKeys))
	var want [6][]byte
	if wantDup == "" {
		scanKeys(body, [][]byte{[]byte("stream"), []byte("model"), []byte("service_tier"),
			[]byte("prompt_cache_key"), []byte("conversation_id"), []byte("session_id")}, want[:])
	}
	for _, format := range []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIChat} {
		var got [6][]byte
		for i := range got {
			got[i] = []byte("stale")
		}
		dup, hints := scanRequestFields(body, format, &got)
		require.Equal(t, wantDup, dup)
		if dup == "" {
			require.Equal(t, want, got)
		}
		if format != domain.FormatOpenAIChat {
			require.Nil(t, hints.messages)
		}
	}
}

const chatCacheSix = `{"stream":true,"model":"m","service_tier":null,"prompt_cache_key":"k","conversation_id":"c","session_id":"s"`

var chatCacheIngressCases = []string{
	`null`, `[]`, `true`, `1e999`, `"model"`, `{}`,
	`{"stream":null,"model":null,"service_tier":null,"prompt_cache_key":null,"conversation_id":null,"session_id":null}`,
	`{"session_id":42,"model":[],"stream":"true","conversation_id":{},"service_tier":false,"prompt_cache_key":[{}]}`,
	`{"extra":[{"model":"nested","stream":true,"conversation_id":"c"}],"stream":false,"model":"a\\b\"c","service_tier":"flex"}`,
	`{"\u006dodel":"ignored","\u0073tream":true,"\u0073ervice_tier":"fast","\u0073ession_id":"s","session_id":"literal"}`,
	`{"\\u006dodel":"other","model":"\u006d","雪":"雪","prompt_cache_key":"a\u0062c","service_tier":"pr\u0069ority"}`,
	`{"model":{},"\u0073tream":null,"stream":false,"\u006dodel":true}`,
	`{"\u006dodel":null,"stream":0,"m\u006fdel":[],"stream":true}`,
	`{"session_id":"first","conversation_id":1,"service_tier":"priority","prompt_cache_key":null,"session_id":"later","conversation_id":"c","prompt_cache_key":"k","service_tier":[]}`,
	chatCacheSix + `}`, chatCacheSix + `,"model":"late"}`, chatCacheSix + `,"\u006dodel":"late"}`,
	chatCacheSix + `,"stream":false}`, chatCacheSix + `,"\u0073tream":false}`,
}

func TestChatCacheIngressParity(t *testing.T) {
	for _, raw := range chatCacheIngressCases {
		require.True(t, json.Valid([]byte(raw)), raw)
		checkChatCacheIngress(t, []byte(raw))
	}
	checkChatCacheIngress(t, []byte(`{"x":`+strings.Repeat(`[`, 9000)+`{"model":1}`+strings.Repeat(`]`, 9000)+`,"model":"m"}`))
	body := []byte(`{"stream":true,"model":"m","service_tier":null,"prompt_cache_key":"k","conversation_id":"c","session_id":"s","model":"late"}`)
	var vals [6][]byte
	bad, _ := scanRequestFields(body, domain.FormatOpenAIChat, &vals)
	require.Equal(t, "model", bad)
	bad, _ = scanRequestFields([]byte(chatCacheSix+`,"session_id":"late","service_tier":"flex"}`), domain.FormatOpenAIChat, &vals)
	require.Empty(t, bad)
	require.Equal(t, [6][]byte{[]byte(`true`), []byte(`"m"`), []byte(`null`), []byte(`"k"`), []byte(`"c"`), []byte(`"s"`)}, vals)

	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}}
	for _, tc := range []struct{ raw, reason string }{
		{`{"model":1,"model":"m",`, "invalid JSON"},
		{`{"model":1,"stream":42,"model":"m"}`, "duplicate model key"},
		{`{"stream":42,"model":1,"service_tier":{}}`, "stream must be a boolean"},
		{`{"model":1,"service_tier":{}}`, "model must be a string"},
		{`{"model":"m","service_tier":{}}`, "service_tier must be a string"},
	} {
		r, _ := entryRequest(tc.raw, nil)
		w := httptest.NewRecorder()
		_, _, _, _, ok := p.readAndParseFormatBody(r.Context(), domain.FormatOpenAIChat, formatParams{}, w, r, &reqMeta{}, "rid", 1, time.Time{})
		require.False(t, ok)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), tc.reason)
	}
	p.bill = &BillingHooks{TierPolicy: func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyStrip }}
	r, _ := entryRequest(`{"service_tier":"pr\u0069ority","model":"\u006d","service_tier":false,"stream":true}`, nil)
	rm := &reqMeta{}
	model, stream, _, _, ok := p.readAndParseFormatBody(r.Context(), domain.FormatOpenAIChat, formatParams{}, httptest.NewRecorder(), r, rm, "rid", 1, time.Time{})
	require.True(t, ok)
	require.Equal(t, "m", model)
	require.True(t, stream)
	require.Equal(t, billing.TierPriority, rm.tier)
	require.Equal(t, tierStripped, rm.tierAction)
}

func FuzzChatCacheIngress(f *testing.F) {
	for _, raw := range chatCacheIngressCases {
		f.Add([]byte(raw))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		if json.Valid(body) {
			checkChatCacheIngress(t, body)
		}
	})
}

func TestChatCacheMessageBorrow(t *testing.T) {
	const msgs = `[ {"role":"user","content":"start"} ]`
	const raw = `{"model":"gpt-5","messages" : ` + msgs + ` ,"other":{"messages":[],"\u0078":1}}`
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}}
	for _, format := range []domain.RequestFormat{domain.FormatOpenAIChat, domain.FormatOpenAIResponses, domain.FormatAnthropic, domain.FormatOpenAIImages, domain.FormatGemini} {
		r, _ := entryRequest(raw, nil)
		var fp formatParams
		if format == domain.FormatGemini {
			fp.Model = "m"
		}
		_, _, body, hints, ok := p.readAndParseFormatBody(r.Context(), format, fp, httptest.NewRecorder(), r, &reqMeta{}, "rid", 1, time.Time{})
		require.True(t, ok)
		if format == domain.FormatOpenAIChat {
			require.Equal(t, msgs, string(hints.messages))
			require.Same(t, &body[strings.Index(raw, msgs)], &hints.messages[0])
		} else {
			require.Nil(t, hints.messages)
		}
	}
	var vals [6][]byte
	for _, raw := range []string{
		`{}`, `{"messages":null}`, `{"messages":"[]"}`, `{"messages":{}}`,
		`{"messages":null,"messages":[]}`, `{"messages":[],"messages":null}`, `{"messages":[],"messages":[],"messages":[]}`,
		`{"\u006dessages":[]}`, `{"\u0078":1,"messages":[]}`, `{"messages":[],"x\\y":1}`,
		`{"prompt_cache_key":null,"prompt_cache_key":"k","messages":[]}`,
		`{"conversation_id":"c","messages":[],"conversation_id":"c"}`,
		chatCacheSix + `,"messages":[],"session_id":null}`,
	} {
		dup, hints := scanRequestFields([]byte(raw), domain.FormatOpenAIChat, &vals)
		require.Empty(t, dup, raw)
		require.Nil(t, hints.messages, raw)
		checkChatCacheIngress(t, []byte(raw))
	}
	body := []byte(`{"prompt_cache_key":null,"conversation_id":"","session_id":1,"service_tier":null,"service_tier":"flex","messages":[],"x":"a\\b"}`)
	dup, hints := scanRequestFields(body, domain.FormatOpenAIChat, &vals)
	require.Empty(t, dup)
	require.Equal(t, `[]`, string(hints.messages))
	require.Zero(t, testing.AllocsPerRun(500, func() {
		scanRequestFields(body, domain.FormatOpenAIChat, &vals)
	}))
	r, rd := entryRequest(raw, nil)
	w, rm := httptest.NewRecorder(), &reqMeta{}
	n := testing.AllocsPerRun(500, func() {
		_, _ = rd.Seek(0, 0)
		_, _, _, got, ok := p.readAndParseFormatBody(r.Context(), domain.FormatOpenAIChat, formatParams{}, w, r, rm, "rid", 1, time.Time{})
		if !ok || string(got.messages) != msgs {
			t.Fatal("expected borrowed Chat messages")
		}
	})
	require.LessOrEqual(t, n, float64(baseHTTPEntryAllocs))
}

func TestChatCachePrefixVectors(t *testing.T) {
	h, ok := chatPrefixHash([]byte(`[{"role":"user","content":"start"}]`), 1, 1, "m")
	require.True(t, ok)
	require.Equal(t, uint64(0x4fea5d14f33585f8), h)
	h, ok = chatPrefixHash([]byte(`[{"content":"S","role":"system"},{"role":"user","content":[{"text":"start","type":"text"}]}]`), 1, 10, "gpt-4o")
	require.True(t, ok)
	require.Equal(t, uint64(0x5202f095cc201d10), h)

	const base = `[{"role":"developer","content":"S"},{"content":"start","role":"user"}]`
	for _, raw := range []string{
		base,
		`[ { "role" : "system", "content" : [ {"type":"text", "text":"S"}, {"type":"image_url"} ] }, {"role":"user","content":"start"} ]`,
		`[{"role":"system","content":"S"},{"metadata":{"role":"tool","content":"nested","x":1},"role":"user","content":[{"type":"text","text":"start","extra":{"text":1}},{"type":"text","text":"ignored"}]}]`,
		base[:len(base)-1] + `,{"role":"assistant","content":"` + strings.Repeat("x", 70000) + `"},{"role":"user","content":"next"}]`,
	} {
		got, valid := chatPrefixHash([]byte(raw), 1, 10, "gpt-4o")
		require.True(t, valid)
		require.Equal(t, h, got)
	}
	for _, tc := range []struct {
		key, group int64
		model, raw string
	}{
		{1 + 1<<32, 10, "gpt-4o", base}, {1, 10 + 1<<32, "gpt-4o", base}, {1, 10, "gpt-4", base},
		{1, 10, "gpt-4o", strings.Replace(base, "S", "T", 1)},
		{1, 10, "gpt-4o", strings.Replace(base, "start", "stop", 1)},
		{1, 10, "gpt-4o", strings.Replace(base, "start", "\\u0073tart", 1)},
		{1, 10, "gpt-4o", strings.Replace(base, "S", "\\u0053", 1)},
		{1, 10, "gpt-4o", `[{"role":"system","content":"Ss"},{"role":"user","content":"tart"}]`},
	} {
		got, valid := chatPrefixHash([]byte(tc.raw), tc.key, tc.group, tc.model)
		require.True(t, valid)
		require.NotEqual(t, h, got)
	}
}

// 输入为已转义的原始 JSON 文本，不再做第二次转义。
func chatCacheMessages(instruction, user string, n int) string {
	return `[` + strings.Repeat(`{"role":"system","content":"`+instruction+`"},`, n) + `{"role":"user","content":"` + user + `"}]`
}

func TestChatCachePrefixBounds(t *testing.T) {
	hash := func(raw string) uint64 {
		t.Helper()
		h, ok := chatPrefixHash([]byte(raw), 1, 1, "m")
		require.True(t, ok)
		return h
	}
	d, u := strings.Repeat("d", 64), strings.Repeat("u", 256)
	h := hash(chatCacheMessages(d, u, 4))
	require.Equal(t, h, hash(chatCacheMessages(d+"a", u+"b", 4)))
	require.NotEqual(t, h, hash(chatCacheMessages(d[:63]+"a", u, 4)))
	require.NotEqual(t, h, hash(chatCacheMessages(d, u[:255]+"b", 4)))
	// 截在首字节：你、他的首字节相同，雪的不同。不能退回到完整字符边界。
	cut := hash(chatCacheMessages(d[:63]+"你", u[:255]+"你", 1))
	require.Equal(t, cut, hash(chatCacheMessages(d[:63]+"他", u[:255]+"他", 1)))
	require.NotEqual(t, cut, hash(chatCacheMessages(d[:63]+"雪", u[:255]+"你", 1)))
	require.NotEqual(t, cut, hash(chatCacheMessages(d[:63]+"你", u[:255]+"雪", 1)))
	require.NotEqual(t, hash(chatCacheMessages("", "x", 1)), hash(chatCacheMessages("", "x", 0)))
	require.NotEqual(t, hash(chatCacheMessages("", `\t`, 0)), hash(chatCacheMessages("", `\u0009`, 0)))
	raw := chatCacheMessages("", "start", 0)
	// 只需读到首 user 的 }，数组 ] 可在窗外。
	last := raw[:len(raw)-2] + strings.Repeat(" ", 65536-(len(raw)-1)) + `}]`
	require.Equal(t, 65536, strings.IndexByte(last, '}')+1)
	require.Equal(t, hash(raw), hash(last))
	for _, invalid := range []string{
		``, `null`, `{}`, `[]`, `[null]`, `[[]]`, `[{}]`, `[`, `[{"role":"user","content":"start"`,
		`[{"role":"system","content":"x"}]`, `[{"role":"assistant","content":"x"},{"role":"user","content":"x"}]`,
		`[{"role":"system","content":null},{"role":"user","content":"x"}]`,
		`[{"content":"x"}]`, `[{"role":"user"}]`, `[{"role":null,"content":"x"}]`,
		`[{"role":"user","role":"user","content":"x"}]`, `[{"role":"user","content":"x","content":null}]`,
		strings.Replace(raw, "user", "\\u0075ser", 1), `[{"role":"user","content":"x","x\\y":1}]`,
		`[{"role":"user","content":42}]`, `[{"role":"user","content":{"text":"x"}}]`,
		`[{"role":"user","content":[]}]`, `[{"role":"user","content":["x"]}]`,
		`[{"role":"user","content":[{"type":"text"}]}]`, `[{"role":"user","content":[{"text":"x"}]}]`,
		`[{"role":"user","content":[{"type":"text","text":null}]}]`,
		`[{"role":"user","content":[{"type":"text","text":"x","text":"x"}]}]`,
		`[{"role":"user","content":[{"type":"text","text":"x","type":"text"}]}]`,
		strings.Replace(`[{"role":"user","content":[{"type":"text","text":"x"}]}]`, "text", "\\u0074ext", 1),
		`[{"role":"user","content":[{"type":"text","text":"x","x\\y":0}]}]`,
		`[{"role":"user","content":[{"type":"image_url","text":"x"},{"type":"text","text":"x"}]}]`,
		`[{"role":"user","content":[{"type":"image_url","image_url":"` + strings.Repeat("x", 1<<20) + `"}]}]`,
		chatCacheMessages("d", "u", 5), chatCacheMessages("", "", 0), chatCacheMessages("", "  ", 0),
		chatCacheMessages("", strings.Repeat(" ", 256)+"x", 0), chatCacheMessages("", strings.Repeat("x", 65536), 0),
		`[ ` + last[1:],
	} {
		_, ok := chatPrefixHash([]byte(invalid), 1, 1, "m")
		require.False(t, ok, "%.120s", invalid)
	}
	for _, tc := range []struct {
		key, group int64
		model      string
	}{
		{0, 1, "m"}, {-1, 1, "m"}, {1, 0, "m"}, {1, -1, "m"}, {1, 1, ""}, {1, 1, strings.Repeat("m", 257)},
	} {
		_, ok := chatPrefixHash([]byte(raw), tc.key, tc.group, tc.model)
		require.False(t, ok)
	}
}

func TestChatCachePrefixNoAllocs(t *testing.T) {
	model := strings.Repeat("m", 256)
	for _, tc := range []struct {
		raw   string
		valid bool
	}{
		{chatCacheMessages(strings.Repeat("d", 64), strings.Repeat("u", 256), 4), true},
		{`[{"role":"user","content":[{"type":"text","text":"abc"}]}]`, true},
		{`[{"` + strings.Repeat("k", 1024) + `":1,"role":"user","content":"x"}]`, true},
		{`[{"role":"` + strings.Repeat("r", 1024) + `","content":"x"}]`, false},
		{`[{"role":"user","content":"x","x\\y":0}]`, false},
		{chatCacheMessages("", strings.Repeat(" ", 256), 0), false},
		{chatCacheMessages("", strings.Repeat("x", 65536), 0), false},
	} {
		messages := []byte(tc.raw)
		run := func() {
			_, ok := chatPrefixHash(messages, 1, 10, model)
			if ok != tc.valid {
				t.Fatalf("valid = %v for %.120s", ok, tc.raw)
			}
		}
		require.Zero(t, testing.AllocsPerRun(500, run))
	}
}

func BenchmarkChatCachePrefix(b *testing.B) {
	for _, tc := range []struct {
		name, raw string
		valid     bool
	}{
		{"short", chatCacheMessages("", "start", 0), true},
		{"1KiB", chatCacheMessages(strings.Repeat("d", 1024), "start", 1), true},
		{"16KiB", chatCacheMessages(strings.Repeat("synthetic instruction only. ", 560), "start", 1), true},
		{"64KiB-history", `[{"role":"user","content":"start"},{"role":"assistant","content":"` + strings.Repeat("a", 65536) + `"}]`, true},
		{"image", `[{"role":"user","content":[{"type":"image_url","image_url":"` + strings.Repeat("x", 1<<20) + `"}]}]`, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			messages := []byte(tc.raw)
			b.ReportAllocs()
			for b.Loop() {
				if _, valid := chatPrefixHash(messages, 1, 10, "gpt-4o"); valid != tc.valid {
					b.Fatal("unexpected prefix validity")
				}
			}
		})
	}
}
