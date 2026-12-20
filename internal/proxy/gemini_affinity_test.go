// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

func TestGeminiHeaderAffinity(t *testing.T) {
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}, conversations: new(sdkbridge.Book)}
	for _, stream := range []bool{false, true} {
		fp := formatParams{Model: "gpt-4o", Stream: geminiStreamParam(stream)}
		body := fmt.Sprintf(`{"model":"wrong","stream":%t,"contents":[],"session_id":"sid","conversation_id":"cid","prompt_cache_key":"pck","cachedContent":"cachedContents/1"}`, !stream)
		for _, tc := range []struct {
			name   string
			header http.Header
			want   string
		}{
			{"session first", http.Header{"Session-Id": {"s"}, "X-Session-Id": {"x"}, "Thread-Id": {"t"}}, "s"},
			{"empty first value", http.Header{"Session-Id": {"", "s"}, "X-Session-Id": {"x"}, "Thread-Id": {"t"}}, "x"},
			{"thread only", http.Header{"Thread-Id": {"t"}}, "t"},
			{"absent", nil, ""},
			{"empty", http.Header{"Session-Id": {""}, "X-Session-Id": {""}, "Thread-Id": {""}}, ""},
		} {
			t.Run(geminiAction(stream)+"/"+tc.name, func(t *testing.T) {
				r, _ := entryRequest(body, nil)
				r.Header = tc.header
				rm := &reqMeta{meta: activeKey(1, 1, 10), format: domain.FormatGemini}
				model, gotStream, raw, ok := p.readAndParseFormatBody(domain.FormatGemini, fp, httptest.NewRecorder(), r, rm, "rid", 10, time.Time{})
				require.True(t, ok)
				require.Equal(t, fp.Model, model)
				require.Equal(t, stream, gotStream)
				require.Equal(t, body, string(raw))
				want := tc.want
				require.Equal(t, want != "", rm.HasAffinity)
				if want != "" {
					require.Equal(t, scheduler.CacheAffinityHash(want), rm.AffinityHash)
				} else {
					require.Zero(t, rm.AffinityHash)
				}
				require.False(t, rm.hasConv)
				in := p.firstRoute(r, rm, "rid", model, cap(raw))
				require.Equal(t, rm.HasAffinity, in.identity.HasAffinity)
				require.Equal(t, rm.AffinityHash, in.identity.AffinityHash)
				require.False(t, in.identity.Conversation)
			})
		}
		t.Run(geminiAction(stream)+"/malformed", func(t *testing.T) {
			r, _ := entryRequest(`{`, convHdr("s"))
			w, rm := httptest.NewRecorder(), &reqMeta{}
			_, _, _, ok := p.readAndParseFormatBody(domain.FormatGemini, fp, w, r, rm, "rid", 10, time.Time{})
			require.False(t, ok)
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.False(t, rm.HasAffinity)
			require.Zero(t, rm.AffinityHash)
			require.False(t, rm.hasConv)
		})
	}
}

func TestGeminiHeaderAffinityAllocs(t *testing.T) {
	p := &Proxy{cfg: Config{MaxBodySize: 1 << 20}}
	fp := formatParams{Model: "gpt-4o", Stream: geminiStreamParam(false)}
	for _, hdr := range []map[string]string{nil, convHdr("s")} {
		r, rd := entryRequest(geminiBody, hdr)
		w, rm := httptest.NewRecorder(), &reqMeta{}
		allocs := testing.AllocsPerRun(200, func() {
			_, _ = rd.Seek(0, 0)
			if _, _, _, ok := p.readAndParseFormatBody(domain.FormatGemini, fp, w, r, rm, "rid", 10, time.Time{}); !ok {
				panic("Gemini entry rejected")
			}
		})
		t.Logf("session header=%t: %g allocs/run", hdr != nil, allocs)
		require.LessOrEqual(t, allocs, float64(2))
	}
}

func TestGeminiAdmissionAffinity(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		upstream     domain.RequestFormat
		header       string
	}{
		{"native hit", "streamGenerateContent", domain.FormatGemini, "Session-Id"},
		{"converted hit", "generateContent", domain.FormatOpenAIChat, "X-Session-Id"},
		{"expiry", "generateContent", domain.FormatGemini, "Thread-Id"},
		{"no header", "generateContent", domain.FormatGemini, ""},
		{"count", "countTokens", domain.FormatGemini, "Session-Id"},
		{"same domain", "generateContent", domain.FormatGemini, "Session-Id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAdmissionRoute(t, tc.upstream, tc.upstream, tc.upstream)
				if tc.upstream == domain.FormatOpenAIChat {
					f.key("ck-1", 1, domain.ProtocolConvertGeminiToChat)
				}
				if tc.name == "same domain" {
					publishAdmissionAffinity(f.Proxy, tc.upstream, 1, 2, 3)
				} else {
					publishAdmissionAffinity(f.Proxy, tc.upstream, 1, 2)
				}
				a, _ := f.hold(t, tc.upstream)
				require.EqualValues(t, 1, a.AccountID)
				r := geminiPost("/v1beta/models/gpt-4o:"+tc.action, geminiBody)
				if tc.header != "" {
					r.Header.Set(tc.header, "s")
				}
				w := httptest.NewRecorder()
				start := time.Now()
				switch tc.name {
				case "native hit", "converted hit":
					go AIRouter(f.Proxy).ServeHTTP(w, r)
					f.parked(t)
					a.Handle.Release()
					f.dispatched(t, w, 1)
					require.Less(t, time.Since(start), 150*time.Millisecond)
					require.EqualValues(t, 1, f.admission.affinityHit.Load())
					require.Zero(t, f.admission.affinitySpill.Load())
				case "expiry":
					AIRouter(f.Proxy).ServeHTTP(w, r)
					f.dispatched(t, w, 2)
					require.Equal(t, 150*time.Millisecond, time.Since(start))
					require.EqualValues(t, 1, f.admission.affinitySpill.Load())
					require.Zero(t, f.admission.affinityHit.Load())
				default:
					AIRouter(f.Proxy).ServeHTTP(w, r)
					f.dispatched(t, w, 2)
					require.Zero(t, time.Since(start))
					require.Zero(t, f.admission.account.Load())
					require.Zero(t, f.admission.admitted.Load())
					require.Zero(t, f.admission.affinityHit.Load()+f.admission.affinitySpill.Load())
					if tc.action == "countTokens" {
						require.Zero(t, f.rec.Pending())
						require.Contains(t, w.Body.String(), "totalTokens")
					}
				}
				require.Zero(t, f.Inflight())
			})
		})
	}
}
