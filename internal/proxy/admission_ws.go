// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"io"
	"time"

	"github.com/coder/websocket"

	"github.com/is7qin/c3api/internal/worker"
)

// The request owns exactly one next-message header across account and gate
// waits. The payload stays on the socket until the relay takes over. A close
// behind that message is not observable without first consuming the payload.
type wsAdmissionRead struct {
	client  *websocket.Conn
	done    chan struct{}
	typ     websocket.MessageType
	reader  io.Reader
	err     error
	started int64 // message header arrival, published with reader by closing done
}

// A successful Reader must survive promotion: cancelling it closes the socket.
// Only a read failure notifies admission; done publishes the result to the relay.
func (r *wsAdmissionRead) start(ctx context.Context, p *Proxy) <-chan struct{} {
	peer := make(chan struct{})
	r.done = make(chan struct{})
	go func() {
		defer close(r.done)
		defer func() {
			if r.err != nil {
				// Once stopped, a failed read can be our own forced close.
				// The queue's stop signal already wakes the owner with 503.
				if p.waiting != nil {
					select {
					case <-p.waiting.Done():
						return
					default:
					}
				}
				close(peer)
			}
		}()
		defer worker.CatchPanic("ws-admission-read", p.log)
		r.err = context.Canceled // fail closed even if Reader panics
		r.header(ctx, p)
	}()
	return peer
}

// Both readers timestamp the header, never the last fragment of a create.
func (r *wsAdmissionRead) header(ctx context.Context, p *Proxy) {
	r.typ, r.reader, r.err = r.client.Reader(ctx)
	if r.err == nil && p.risk != nil && p.bill != nil {
		r.started = time.Now().UnixNano()
	}
}

func (r *wsAdmissionRead) read() (websocket.MessageType, []byte, error) {
	if r.done != nil {
		<-r.done
	}
	if r.err != nil {
		return 0, nil, r.err
	}
	data, err := io.ReadAll(r.reader) // same size limit and EOF contract as client.Read
	return r.typ, data, err
}

func pendingWSRead(ctx context.Context) *wsAdmissionRead {
	rm, _ := ctx.Value(ctxKeyReqMeta{}).(*reqMeta)
	return rm.pendingWS()
}

func (rm *reqMeta) pendingWS() *wsAdmissionRead {
	if rm == nil || rm.wait == nil || rm.wait.ws.done == nil {
		return nil
	}
	return &rm.wait.ws
}

func (rm *reqMeta) closeWS(client *websocket.Conn) {
	_ = client.CloseNow() // unblock an idle header read before joining, including on early rejection
	if pending := rm.pendingWS(); pending != nil {
		<-pending.done
	}
}
