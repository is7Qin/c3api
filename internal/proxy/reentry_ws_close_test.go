// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

// The relay's sole client reader writes the refusal synchronously. Hold that
// write until the client's masked close is on the wire, then return the exact
// bytes to the reader. Capture the delivered byte stream, not Write counts.
type reentryCloseWire struct {
	net.Conn
	reader  io.Reader
	armed   atomic.Bool
	writing chan struct{}
	closing [8]byte
	sent    []byte
}

func (w *reentryCloseWire) Read(p []byte) (int, error) { return w.reader.Read(p) }

func (w *reentryCloseWire) Write(p []byte) (int, error) {
	if w.armed.Swap(false) {
		close(w.writing)
		if _, err := io.ReadFull(w.Conn, w.closing[:]); err != nil {
			return 0, err
		}
		w.reader = io.MultiReader(bytes.NewReader(w.closing[:]), w.Conn)
	}
	n, err := w.Conn.Write(p)
	if w.closing[0] != 0 {
		w.sent = append(w.sent, p[:n]...)
	}
	return n, err
}

func TestReentryWSWireCloseDuringRefusal(t *testing.T) {
	up, peers := wsRoundUpstream(t)
	_, a := preDeliveryCodexAccount(10)
	s := newReentryWS(t, newFirstFrameGuardTransport(t, up.URL), a, nil)
	_, s.flow = wireObserverHarness(t, s.p)
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	wire := &reentryCloseWire{Conn: server, reader: server, writing: make(chan struct{})}
	done := make(chan struct{})
	s.done = done
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		s.p.HandleResponsesWS(w, r)
	})}
	require.ErrorIs(t, srv.Serve(&filesPipeListener{conn: wire}), net.ErrClosed)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
	c, _, err := websocket.Dial(ctx, "ws://fixture/v1/responses", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: tr}, HTTPHeader: http.Header{"Authorization": {"Bearer ck-1"}},
	})
	require.NoError(t, err)
	s.client = c
	defer c.CloseNow()
	require.NoError(t, c.Write(ctx, websocket.MessageText, []byte(wsRoundCreate)))
	s.accept(t, peers)
	s.reply(t, string(roundWireCompleted("active", 3, 2)))
	s.stage(t, true)
	publishTestRoutes(t, s.p.sched)
	wire.armed.Store(true)
	require.NoError(t, c.Write(ctx, websocket.MessageText, []byte(wsRoundCreate)))
	select {
	case <-wire.writing:
	case <-ctx.Done():
		t.Fatal("local refusal never entered the downstream write")
	}
	s.rejectOnly(t)("")
	s.settle(t, 1, false)
	require.Equal(t, []byte{0x88, 0x82}, wire.closing[:2])
	// Only short, unmasked FIN frames are expected on this uncompressed link.
	var frames []byte
	for data := wire.sent; len(data) != 0; {
		require.GreaterOrEqual(t, len(data), 2)
		n := int(data[1])
		require.Less(t, n, 126)
		require.GreaterOrEqual(t, len(data), 2+n)
		frames = append(frames, data[0])
		switch data[0] {
		case 0x81:
			require.JSONEq(t, `{"type":"error","error":{"message":"no available account"}}`, string(data[2:2+n]))
		case 0x88:
			require.Equal(t, []byte{3, 232}, data[2:2+n]) // normal closure, 1000
		}
		data = data[2+n:]
	}
	require.Equal(t, []byte{0x81, 0x88}, frames, "expected one refusal and one close")
}
