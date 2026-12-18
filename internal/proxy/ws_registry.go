// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"sync"

	"github.com/coder/websocket"
)

// wsRegistry tracks hijacked WS client connections so graceful shutdown can
// CloseNow them deterministically. Register/unregister never held across I/O,
// zero contention on the frame-relay hot path.
type wsRegistry struct {
	mu    sync.Mutex
	conns map[*websocket.Conn]chan struct{} // non-nil from first park until promotion or cleanup
}

func newWSRegistry() *wsRegistry {
	return &wsRegistry{conns: make(map[*websocket.Conn]chan struct{})}
}

func (r *wsRegistry) add(c *websocket.Conn) {
	r.mu.Lock()
	r.conns[c] = nil
	r.mu.Unlock()
}

// Check stop under the snapshot lock: a socket cannot start a queued read
// after shutdown has already classified it as immediately closable.
func (r *wsRegistry) park(c *websocket.Conn, stop <-chan struct{}) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case <-stop:
		return false
	default:
	}
	if _, ok := r.conns[c]; ok {
		r.conns[c] = make(chan struct{})
	}
	return true
}

func (r *wsRegistry) promote(c *websocket.Conn) {
	r.mu.Lock()
	if done := r.conns[c]; done != nil {
		close(done)
		r.conns[c] = nil
	}
	r.mu.Unlock()
}

func (r *wsRegistry) remove(c *websocket.Conn) {
	r.mu.Lock()
	if done := r.conns[c]; done != nil {
		close(done) // handler already wrote the rejection and joined its reader
	}
	delete(r.conns, c)
	r.mu.Unlock()
}

// Close established and unqueued connections immediately. A parked handler
// keeps the socket through rechecks and error delivery, never beyond ctx.
func (r *wsRegistry) closeAll(ctx context.Context) {
	type pending struct {
		conn *websocket.Conn
		done <-chan struct{}
	}
	var queued []pending
	r.mu.Lock()
	snap := make([]*websocket.Conn, 0, len(r.conns))
	for c, done := range r.conns {
		if done != nil {
			queued = append(queued, pending{c, done})
		} else {
			snap = append(snap, c)
		}
	}
	r.mu.Unlock()
	for _, c := range snap {
		_ = c.CloseNow()
	}
	for _, q := range queued {
		select {
		case <-q.done:
		case <-ctx.Done():
		}
		_ = q.conn.CloseNow()
	}
}

func (p *Proxy) registerWS(c *websocket.Conn) {
	if p.wsConns != nil {
		p.wsConns.add(c)
	}
}

func (p *Proxy) unregisterWS(c *websocket.Conn) {
	if p.wsConns != nil {
		p.wsConns.remove(c)
	}
}
