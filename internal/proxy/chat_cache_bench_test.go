// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
)

// Stop at the network boundary. Keep separate counters for the direct and
// converted callers so a failed admission or an unexpected lane cannot look fast.
type chatCacheBenchCaller struct {
	calls, bytes int
	last         []byte
}

func (c *chatCacheBenchCaller) Call(_ context.Context, _ http.ResponseWriter, _ *http.Request, _ string, _ int64,
	_ time.Time, sel *api.Selection, _ string, body []byte, _ bool) (int, []byte, bool, error) {
	c.calls++
	c.bytes += len(body)
	c.last = body
	sel.HandleOrDetached().Release()
	return http.StatusOK, nil, true, nil
}

func BenchmarkChatCachePath(b *testing.B)  { benchmarkChatCache(b, false) }
func BenchmarkChatCacheEntry(b *testing.B) { benchmarkChatCache(b, true) }

func benchmarkChatCache(b *testing.B, entry bool) {
	const start = `{"role":"user","content":"start"}`
	const tools = `,"tools":[{"type":"function","function":{"name":"count","parameters":{"type":"object","properties":{}}}}]`
	var history strings.Builder
	history.WriteString(start)
	for i := range 16 {
		fmt.Fprintf(&history, `,{"role":"assistant","tool_calls":[{"id":"call_%d","type":"function","function":{"name":"count","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_%d","content":"%s"},{"role":"user","content":"more"}`, i, i, strings.Repeat("x", 3880))
	}
	for _, tc := range []struct{ name, messages, extra string }{
		{"Short", start, ""},
		{"User1KiB", `{"role":"user","content":"` + strings.Repeat("u", 1<<10) + `"}`, ""},
		{"System16KiB", `{"role":"system","content":"` + strings.Repeat("s", 16<<10) + `"},` + start, ""},
		{"Tools64KiB", history.String(), tools},
		{"NoUser", `{"role":"developer","content":"instruction"}`, ""},
		{"Image256KiB", `{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + strings.Repeat("A", 256<<10) + `"}},{"type":"text","text":"start"}]}`, ""},
	} {
		for _, lane := range []string{"Direct", "Explicit", "Anonymous"} {
			if lane != "Anonymous" && (tc.name == "NoUser" || tc.name == "Image256KiB") {
				continue
			}
			b.Run(lane+"/"+tc.name, func(b *testing.B) {
				raw := `{"model":"gpt-4o","messages":[` + tc.messages + `]` + tc.extra
				if lane == "Explicit" {
					raw += `,"prompt_cache_key":"abc","prompt_cache_retention":"24h"`
				}
				raw += `}`
				r, rd := entryRequest(raw, map[string]string{"Authorization": "Bearer ck-1", "Content-Type": "application/json"})
				r.URL.Path = "/v1/chat/completions"
				r.RequestURI, r.ContentLength = r.URL.Path, int64(len(raw))
				w := httptest.NewRecorder()
				formats := []domain.RequestFormat{domain.FormatOpenAIResponses}
				if lane == "Direct" {
					formats = append(formats, domain.FormatOpenAIChat)
				}
				p := benchProxyFormats(b, "http://127.0.0.1", formats, []string{"gpt-4o"})
				key := activeKey(1, 1, 10)
				key.ProtocolConverts = []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}
				p.auth.Upsert("ck-1", key)
				b.ReportAllocs()
				if entry {
					var rm reqMeta
					for b.Loop() {
						_, _ = rd.Seek(0, 0)
						rm = reqMeta{meta: projectKey(key), format: domain.FormatOpenAIChat}
						model, stream, body, _, ok := p.readAndParseFormatBody(r.Context(), domain.FormatOpenAIChat, formatParams{}, w, r, &rm, "req", 10, time.Time{})
						if !ok || stream || model != "gpt-4o" || len(body) != len(raw) || rm.HasAffinity != (lane == "Explicit") {
							b.Fatal("unexpected entry result")
						}
					}
				} else {
					direct, converted := &chatCacheBenchCaller{}, &chatCacheBenchCaller{}
					p.callers[domain.FormatOpenAIChat], p.convCallers[domain.ProtocolConvertChatToResp] = direct, converted
					for b.Loop() {
						_, _ = rd.Seek(0, 0)
						p.HandleChat(w, r)
					}
					winner := converted
					if lane == "Direct" {
						winner = direct
					}
					runtime, ok := p.sched.Runtime(1)
					if !ok || runtime.Concurrency != 0 || p.Inflight() != 0 || w.Code != http.StatusOK || winner.calls != b.N || direct.calls+converted.calls != b.N || winner.bytes != b.N*len(winner.last) {
						b.Fatal("unexpected handoff or outstanding lease")
					}
					if gjson.GetBytes(winner.last, "input").IsArray() != (lane != "Direct") || gjson.GetBytes(winner.last, "messages").IsArray() != (lane == "Direct") {
						b.Fatal("wrong upstream request format")
					}
					b.ReportMetric(float64(len(winner.last)), "output-B")
					b.ReportMetric(float64(cap(winner.last)), "capacity-B")
				}
				b.ReportMetric(float64(len(raw)), "input-B")
			})
		}
	}
}
