// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bytes"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/sdkbridge"
)

// Count calls at the HTTP writer, not at the mapper or bufio boundary. A flush
// at the end of DONE only counts separately if completed was already flushed.
type progressBenchWriter struct {
	header                                          http.Header
	body                                            bytes.Buffer
	code                                            int
	terminalFlushed                                 bool
	openAt, firstAt, terminalAt, doneAt             int
	writes, flushes, opening, first, terminal, done int
}

func (w *progressBenchWriter) Header() http.Header  { return w.header }
func (w *progressBenchWriter) WriteHeader(code int) { w.code = code }
func (w *progressBenchWriter) Write(p []byte) (int, error) {
	w.writes++
	return w.body.Write(p)
}
func (w *progressBenchWriter) Flush() {
	w.flushes++
	switch w.body.Len() {
	case w.openAt:
		w.opening++
	case w.firstAt:
		w.first++
	case w.terminalAt:
		w.terminal++
		w.terminalFlushed = true
	case w.doneAt:
		if w.terminalFlushed {
			w.done++
		}
	}
}

func BenchmarkResponsesProgressWS(b *testing.B) { benchResponsesProgressWS(b, false) }

// Run separately with -benchtime=1x: first use of the SDK/connection, or
// cold pooled buffers on a warmed connection. Never GC inside the timed loop.
func BenchmarkResponsesProgressWSCold(b *testing.B) { benchResponsesProgressWS(b, true) }

// The same benchmark runs on both relay versions. Each request must submit one
// create over the official managed WS; another transport is a test failure.
func benchResponsesProgressWS(b *testing.B, cold bool) {
	const progress = `{"type":"response.in_progress","response":{"id":"resp_t6","status":"in_progress"}}`
	const metadata = `{"type":"codex.response.metadata","headers":{}}`
	const added = `{"type":"response.output_item.added","item":{"type":"message","id":"msg_1","content":[]}}`
	const part = `{"type":"response.content_part.added","part":{"type":"output_text","text":""}}`
	const refusal = `{"type":"error","status":400,"error":{"code":"context_length_exceeded","message":"input too long"}}`
	pad := func(f string, size int) string {
		return f[:len(f)-1] + `,"padding":"` + strings.Repeat("x", size-len(f)-13) + `"}`
	}
	pair := []string{t6RespCreated, progress}
	// A held prefix above 64 KiB retires staging storage on every return.
	var grow []string
	for range 32 {
		grow = append(grow, pad(metadata, 2304))
	}
	for _, tc := range []struct {
		name    string
		opening []string
	}{
		{"paired", pair},
		{"unpaired", []string{t6RespCreated, strings.Replace(progress, "resp_t6", "resp_t7", 1)}},
		{"metadata", []string{metadata, t6RespCreated, progress}},
		{"structural", pair},
		{"observed", []string{pad(metadata, 1002), pad(t6RespCreated, 1314), pad(progress, 1318)}},
		{"large", []string{pad(t6RespCreated, 32<<10), pad(progress, 24<<10)}},
		{"growth", append(grow, pair...)},
		{"long_escaped", pair},
		{"failure", pair},
		{"first_connection", pair},
		{"cold_pools", pair},
	} {
		if cold != (tc.name == "first_connection" || tc.name == "cold_pools") {
			continue
		}
		b.Run(tc.name, func(b *testing.B) {
			w := &progressBenchWriter{header: http.Header{}}
			var script [][]byte
			var wire bytes.Buffer
			add := func(frame string) {
				if tc.name == "long_escaped" {
					frame = strings.Replace(frame, "resp_t6", strings.Repeat(`\u0061`, 512), 1)
				}
				script = append(script, []byte(frame))
				fmt.Fprintf(&wire, "event:%s\ndata:%s\n\n", gjson.Get(frame, "type").Str, frame)
			}
			for _, frame := range tc.opening {
				add(frame)
			}
			w.openAt = wire.Len()
			if tc.name == "structural" {
				add(added)
				add(part)
			}
			fail := tc.name == "failure"
			if fail {
				script = append(script, []byte(refusal))
			} else {
				add(t6RespDelta)
				w.firstAt = wire.Len()
				for range 63 {
					add(t6RespDelta)
				}
				add(t6RespDone)
				w.terminalAt = wire.Len()
				wire.WriteString("data: [DONE]\n\n")
				w.doneAt = wire.Len()
			}
			w.body.Grow(wire.Len() + 1024)
			var creates atomic.Int64
			// The server fixture has already consumed the first non-prewarm
			// create. Serve the same messages on a reused connection, too.
			ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
				for {
					creates.Add(1)
					for _, msg := range script {
						if err := c.Write(b.Context(), websocket.MessageText, msg); err != nil {
							b.Error(err)
							return
						}
					}
					_, next, err := c.Read(b.Context())
					if err != nil {
						return
					}
					if isPrewarmFrame(next) || gjson.GetBytes(next, "type").Str != "response.create" {
						b.Error("unexpected message on reused socket")
						return
					}
				}
			}}
			up := newCodexWSServer(b, ws)
			local := newFirstFrameGuardTransport(b, up.URL)
			var upgrades int
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || r.URL.String() != siwcPlatformResponsesURL {
					return nil, fmt.Errorf("unexpected non-WS request: %s", r.Method)
				}
				resp, err := local.RoundTrip(r)
				if err == nil && resp.StatusCode == http.StatusSwitchingProtocols {
					upgrades++
				}
				return resp, err
			})
			before := sdkbridge.WSFallbackStatsSnapshot()
			f := newRetryFixture(b, rt, "ws", 1, true)
			f.useSIWC(b)
			router := AIRouter(f.Proxy)
			post := func() {
				clear(w.header)
				w.code, w.terminalFlushed = 200, false
				w.body.Reset()
				router.ServeHTTP(w, contResponsesReq(retryRequest))
				got := w.body.Bytes()
				if fail {
					// Baseline: HTTP 400. Published: one bound SSE failure.
					httpError := w.code == 400 && !bytes.HasPrefix(got, wire.Bytes())
					sseError := w.code == 200 && bytes.HasPrefix(got, wire.Bytes()) &&
						bytes.Count(got, []byte("event: response.failed\n")) == 1
					if !bytes.Contains(got, []byte("input too long")) || !(httpError || sseError) {
						b.Fatal("unexpected rejection")
					}
				} else if w.code != 200 || !bytes.Equal(got, wire.Bytes()) {
					b.Fatalf("expected complete %d-byte response with 64 deltas; got %d bytes, status %d", wire.Len(), len(got), w.code)
				}
			}
			warmups := 0
			if tc.name != "first_connection" {
				post()
				warmups++
				w.writes, w.flushes, w.opening, w.first, w.terminal, w.done = 0, 0, 0, 0, 0, 0
				if tc.name == "cold_pools" {
					runtime.GC()
					runtime.GC()
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				post()
			}
			require.EqualValues(b, b.N+warmups, creates.Load())
			require.Positive(b, upgrades)
			require.Equal(b, upgrades, ws.upgradesN())
			require.Equal(b, before, sdkbridge.WSFallbackStatsSnapshot())
			initial := ws.framesSnapshot()
			require.Len(b, initial, upgrades)
			for _, msg := range initial {
				require.Equal(b, "response.create", gjson.Get(msg, "type").Str)
			}
			require.NoError(b, f.rec.Close(b.Context()))
			require.NoError(b, f.errlog.Close(b.Context()))
			for unit, n := range map[string]int{
				"writes": w.writes, "flushes": w.flushes, "upgrades": upgrades - warmups,
				"opening-flush": w.opening, "first-flush": w.first,
				"terminal-flush": w.terminal, "done-only-flush": w.done,
			} {
				b.ReportMetric(float64(n)/float64(b.N), unit+"/op")
			}
		})
	}
}
