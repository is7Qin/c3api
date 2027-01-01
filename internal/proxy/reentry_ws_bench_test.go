// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
)

// Same real native session for every turn. No call to the scheduler's new
// admission API here: the live-session workload also runs on the old relay.
func BenchmarkReentryBPSWS(b *testing.B) {
	for _, mode := range []string{"allow", "revoked"} {
		b.Run(mode, func(b *testing.B) {
			upstream := [2][]byte{roundWireCompleted("a", 3, 2), roundWireCompleted("b", 4, 3)}
			var frames [2][]byte
			upDone := make(chan struct{})
			calls := 0
			s, lines, _ := bpsReentryWS(b, func(w http.ResponseWriter, r *http.Request) {
				defer close(upDone)
				c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"responses"}, OriginPatterns: []string{"bps.openai.com"}})
				if err != nil {
					return
				}
				defer c.CloseNow()
				for {
					typ, data, err := c.Read(r.Context())
					if err != nil || typ != websocket.MessageText || !bytes.Contains(data, []byte(`"type":"response.create"`)) {
						return
					}
					calls++
					if c.Write(r.Context(), typ, upstream[calls%2]) != nil {
						return
					}
				}
			})
			gw, gwDone := quotaPipe(b, AIRouter(s.p))
			ctx, cancel := context.WithTimeout(b.Context(), 30*time.Second)
			defer cancel()
			client, _, err := websocket.Dial(ctx, "ws://fixture/v1/responses", &websocket.DialOptions{HTTPClient: &http.Client{Transport: gw}, HTTPHeader: http.Header{"Authorization": {"Bearer ck-1"}}})
			require.NoError(b, err)
			defer client.CloseNow()
			request := []byte(wsRoundCreate)
			turn := func() []byte {
				if err := client.Write(ctx, websocket.MessageText, request); err != nil {
					b.Fatal(err)
				}
				typ, data, err := client.Read(ctx)
				if err != nil || typ != websocket.MessageText {
					b.Fatalf("unexpected response: %v", err)
				}
				return data
			}
			// BPS can rewrite the provider's wire bytes. Freeze both delivered
			// replies outside the timer; compare alternating IDs on every turn.
			for _, i := range []int{1, 0} {
				got := turn()
				require.Equal(b, "response.completed", gjson.GetBytes(got, "type").Str)
				require.Equal(b, []string{"a", "b"}[i], gjson.GetBytes(got, "response.id").Str)
				frames[i] = got
			}
			wantCalls := 2
			if mode == "revoked" {
				s.stage(b, true)
				publishTestRoutes(b, s.p.sched)
				denied := turn()
				require.Equal(b, "no available account", gjson.GetBytes(denied, "error.message").Str)
				frames = [2][]byte{denied, denied}
			}
			n := 0
			b.ReportAllocs()
			for b.Loop() {
				n++
				if !bytes.Equal(turn(), frames[n%2]) {
					b.Fatalf("wrong reply for turn %d", n)
				}
			}
			if mode == "allow" {
				wantCalls += b.N
			}
			s.capacity(b, 1)
			require.NoError(b, client.Close(websocket.StatusNormalClosure, ""))
			for _, done := range []<-chan struct{}{gwDone, upDone} {
				select {
				case <-done:
				case <-ctx.Done():
					b.Fatal(ctx.Err())
				}
			}
			s.capacity(b, 0)
			require.Equal(b, []int{1, 0}, lines.dials())
			require.Equal(b, wantCalls, calls)
			require.Equal(b, calls, s.p.rec.Pending())
			require.NoError(b, s.p.rec.Close(ctx))
			require.NoError(b, s.p.errlog.Close(ctx))
			require.Empty(b, s.errs.logs)
		})
	}
	b.Run("error encoding", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			wsErrorFrame(selectErrorMessage(api.ErrNoAvailable))
		}
	})
}
